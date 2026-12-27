//go:build linux && lumen_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo CFLAGS: -I${SRCDIR}
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef LUMEN_TTS_ABI_REQUIRED
#define LUMEN_TTS_ABI_REQUIRED 1
#include <stdint.h>
#include <stdlib.h>
#include <lumen_tts.h>
#include "lumen_bridge.h"

_Static_assert(LUMEN_TTS_ABI_VERSION == LUMEN_TTS_ABI_REQUIRED,
    "lumen_tts.h ABI version does not match this plugin");
*/
import "C"

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/cgo"
	"sync"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginesdk "voicego/pkg/sdk/engine"
)

// Native backend for the real lumen engine (build tag lumen_real,
// Linux, cgo). It links the engine's staticlib (liblumen_tts.a) through
// the stable C ABI declared in include/lumen_tts.h. The engine handle is
// shared read-only across streams; each Synthesize creates its own stream,
// bridges PCM callbacks (from the separate C trampoline in
// lumen_bridge.c) to the SDK Sink and cancels via the stream cancel flag
// on context cancellation.

const (
	nativeErrBufSize = 512
	// lumenRequiredABIVersion mirrors LUMEN_TTS_ABI_VERSION in the pinned
	// header (checked at compile time in the cgo preamble and at runtime).
	lumenRequiredABIVersion uint32 = 1
)

type nativeBackend struct {
	engine       *C.lumen_tts_engine
	libVer       string
	shutdownOnce sync.Once
}

// nativeVoiceJSON mirrors the JSON objects returned by
// lumen_tts_list_voices.
type nativeVoiceJSON struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name"`
	Language    string   `json:"language"`
	Locale      string   `json:"locale"`
	SampleRate  uint32   `json:"sample_rate"`
	OutputRates []uint32 `json:"output_rates"`
	Frontend    string   `json:"frontend"`
	License     string   `json:"license"`
	Provenance  string   `json:"provenance"`
	Dir         string   `json:"dir"`
}

func cErrorText(buf *[nativeErrBufSize]C.char) string {
	msg := C.GoString(&buf[0])
	if msg == "" {
		return "engine returned no error detail"
	}
	return msg
}

func newBackend(cfg config) (backend, error) {
	if abi := uint32(C.lumen_tts_abi_version()); abi != lumenRequiredABIVersion {
		return nil, fmt.Errorf("lumen: unsupported C ABI version %d (want %d)", abi, lumenRequiredABIVersion)
	}
	var cVoices *C.char
	if cfg.VoicesDir != "" {
		cVoices = C.CString(cfg.VoicesDir)
		defer C.free(unsafe.Pointer(cVoices))
	}
	var cDict *C.char
	if dictDir := cfg.effectiveDictDir(); dictDir != "" {
		cDict = C.CString(dictDir)
		defer C.free(unsafe.Pointer(cDict))
	}
	var errbuf [nativeErrBufSize]C.char
	eng := C.lumen_tts_engine_new(cVoices, cDict, &errbuf[0], C.size_t(len(errbuf)))
	if eng == nil {
		return nil, fmt.Errorf("lumen: initialise engine: %s", cErrorText(&errbuf))
	}
	ver := C.GoString(C.lumen_tts_version())
	if ver == "" {
		ver = "unknown"
	}
	return &nativeBackend{
		engine: eng,
		libVer: "lumen-tts " + ver,
	}, nil
}

func (b *nativeBackend) libraryVersion() string { return b.libVer }

// nativeABIVersion reports the C ABI version compiled into the linked engine.
func nativeABIVersion() uint32 { return uint32(C.lumen_tts_abi_version()) }

// nativeLibraryVersion reports the linked engine version string for tests.
func nativeLibraryVersion() string { return C.GoString(C.lumen_tts_version()) }

// nativePresetNames reports the engine's comma-separated timbre preset names.
func nativePresetNames() string { return C.GoString(C.lumen_tts_preset_names()) }

// reentrant is true: the C ABI engine is shared read-only with mutex-guarded
// caches and every synthesize call owns an independent stream.
func (b *nativeBackend) reentrant() bool { return true }

func (b *nativeBackend) listVoices(voicesDir string) ([]catalogEntry, error) {
	var cDir *C.char
	if voicesDir != "" {
		cDir = C.CString(voicesDir)
		defer C.free(unsafe.Pointer(cDir))
	}
	var jsonOut *C.char
	var errbuf [nativeErrBufSize]C.char
	rc := C.lumen_tts_list_voices(cDir, &jsonOut, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.LUMEN_TTS_OK {
		return nil, errors.New(cErrorText(&errbuf))
	}
	if jsonOut == nil {
		return nil, errors.New("empty voice catalog reply")
	}
	defer C.lumen_tts_string_free(jsonOut)
	data := C.GoString(jsonOut)
	var voices []nativeVoiceJSON
	if err := json.Unmarshal([]byte(data), &voices); err != nil {
		return nil, fmt.Errorf("decode voice catalog: %w", err)
	}
	out := make([]catalogEntry, 0, len(voices))
	for _, v := range voices {
		name := v.Name
		if v.DisplayName != "" {
			name = v.DisplayName
		}
		out = append(out, catalogEntry{
			ID:          v.ID,
			Name:        name,
			DisplayName: v.DisplayName,
			Language:    v.Language,
			Locale:      v.Locale,
			SampleRate:  v.SampleRate,
			OutputRates: append([]uint32(nil), v.OutputRates...),
			Frontend:    v.Frontend,
			License:     v.License,
			Provenance:  v.Provenance,
			Dir:         v.Dir,
		})
	}
	return out, nil
}

type nativeCallState struct {
	ctx    context.Context
	sink   enginesdk.Sink
	pcmBuf []byte
	err    error
}

//export goLumenPCM
func goLumenPCM(handle C.uintptr_t, samples *C.int16_t, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 1
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("lumen PCM callback panic: %v", recovered)
			}
		}
	}()
	if count == 0 {
		return 0
	}
	if samples == nil || count > 1<<20 || rate == 0 {
		return 1
	}
	value := cgo.Handle(handle).Value()
	var ok bool
	state, ok = value.(*nativeCallState)
	if !ok || state == nil || state.sink == nil || state.ctx == nil {
		return 1
	}
	if state.err != nil {
		return 1
	}
	if err := state.ctx.Err(); err != nil {
		state.err = err
		return 1
	}
	src := unsafe.Slice((*int16)(unsafe.Pointer(samples)), int(count))
	need := len(src) * 2
	if cap(state.pcmBuf) < need {
		state.pcmBuf = make([]byte, need)
	} else {
		state.pcmBuf = state.pcmBuf[:need]
	}
	for i, sample := range src {
		binary.LittleEndian.PutUint16(state.pcmBuf[2*i:], uint16(sample))
	}
	if err := state.sink.WritePCM(state.pcmBuf, uint32(rate), 1, pcmFormat); err != nil {
		state.err = err
		return 1
	}
	return 0
}

func (b *nativeBackend) synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if sink == nil {
		return errors.New("lumen: nil PCM sink")
	}
	if req.VoiceID == "" {
		return errors.New("lumen: empty voice id")
	}
	cVoice := C.CString(req.VoiceID)
	defer C.free(unsafe.Pointer(cVoice))
	cText := C.CString(req.Text)
	defer C.free(unsafe.Pointer(cText))
	var cPreset *C.char
	if req.Preset != "" {
		cPreset = C.CString(req.Preset)
		defer C.free(unsafe.Pointer(cPreset))
	}
	var cDict *C.char
	if req.DictDir != "" {
		cDict = C.CString(req.DictDir)
		defer C.free(unsafe.Pointer(cDict))
	}

	var params C.lumen_tts_params
	C.lumen_tts_params_init(&params)
	params.voice = cVoice
	params.text = cText
	params.dict_dir = cDict
	params.preset = cPreset
	params.rate = C.float(req.Rate)
	params.pitch_semitones = C.float(req.Pitch)
	params.tone = C.float(req.Tone)
	params.volume = C.float(req.Volume)
	if req.VolumeSet {
		params.flags |= C.LUMEN_TTS_PARAM_VOLUME_SET
	}
	if req.Normalize {
		params.flags |= C.LUMEN_TTS_PARAM_NORMALIZE
	}
	if req.EarlyStream {
		params.flags |= C.LUMEN_TTS_PARAM_EARLY_STREAM
	}
	if req.FormantSet {
		params.formant_shift = C.float(req.FormantShift)
		params.flags |= C.LUMEN_TTS_PARAM_FORMANT_SET
	}
	if req.BrightnessSet {
		params.brightness_db = C.float(req.BrightnessDB)
		params.flags |= C.LUMEN_TTS_PARAM_BRIGHTNESS_SET
	}
	if req.WarmthSet {
		params.warmth_db = C.float(req.WarmthDB)
		params.flags |= C.LUMEN_TTS_PARAM_WARMTH_SET
	}
	if req.ResonanceSet {
		params.resonance_db = C.float(req.ResonanceDB)
		params.flags |= C.LUMEN_TTS_PARAM_RESONANCE_SET
	}
	if req.BreathSet {
		params.breathiness = C.float(req.Breathiness)
		params.flags |= C.LUMEN_TTS_PARAM_BREATH_SET
	}
	params.dsp_smooth = C.float(req.DSPSmooth)
	params.duration_scale = C.float(req.DurationScale)
	if req.OutputRate != 0 {
		params.output_rate = C.uint32_t(req.OutputRate)
	}
	params.chunk_samples = C.uint32_t(req.ChunkSamples)
	params.threads = C.uint32_t(req.Threads)
	params.beam_width = C.uint32_t(req.BeamWidth)
	params.top_k = C.uint32_t(req.TopK)
	params.crossfade_samples = C.uint32_t(req.CrossfadeSamples)

	var errbuf [nativeErrBufSize]C.char
	stream := C.lumen_tts_stream_new(b.engine, &params, &errbuf[0], C.size_t(len(errbuf)))
	if stream == nil {
		return fmt.Errorf("lumen: %s", cErrorText(&errbuf))
	}

	state := &nativeCallState{ctx: ctx, sink: sink}
	handle := cgo.NewHandle(state)
	defer handle.Delete()

	// Cancel the native stream promptly when the context is cancelled (host
	// STOP/CANCEL or client disconnect), even between PCM callbacks. The
	// watcher must finish before the stream handle is freed.
	done := make(chan struct{})
	var watcher sync.WaitGroup
	watcher.Add(1)
	go func() {
		defer watcher.Done()
		select {
		case <-ctx.Done():
			C.lumen_tts_stream_cancel(stream)
		case <-done:
		}
	}()
	rc := C.lumen_stream_run_bridge(stream, C.uintptr_t(handle), &errbuf[0], C.size_t(len(errbuf)))
	close(done)
	watcher.Wait()
	C.lumen_tts_stream_free(stream)

	if state.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return state.err
	}
	switch rc {
	case C.LUMEN_TTS_OK:
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	case C.LUMEN_TTS_CANCELLED:
		if err := ctx.Err(); err != nil {
			return err
		}
		return status.Error(codes.Canceled, "lumen: synthesis cancelled")
	default:
		return fmt.Errorf("lumen: %s", cErrorText(&errbuf))
	}
}

func (b *nativeBackend) shutdown(context.Context) error {
	b.shutdownOnce.Do(func() {
		if b.engine != nil {
			C.lumen_tts_engine_free(b.engine)
			b.engine = nil
		}
	})
	return nil
}
