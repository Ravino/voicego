//go:build linux && largo_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef LARGO_TTS_ABI_REQUIRED
#define LARGO_TTS_ABI_REQUIRED 1
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <largo_tts.h>

_Static_assert(LARGO_TTS_ABI_VERSION == LARGO_TTS_ABI_REQUIRED,
    "largo_tts.h ABI version does not match this plugin");

extern int goLargoPCM(uintptr_t handle, void *samples, size_t count, uint32_t rate);

static int largo_pcm_bridge(void *userdata, const int16_t *samples, size_t count, uint32_t rate) {
	return goLargoPCM((uintptr_t)userdata, (void *)samples, count, rate);
}

static largo_tts_status largo_stream_run_bridge(largo_tts_stream *stream, uintptr_t handle, char *err, size_t errlen) {
	return largo_tts_stream_run(stream, largo_pcm_bridge, (void *)handle, err, errlen);
}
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

// Native backend for the real Largo engine (build tag largo_real, Linux,
// cgo). It links the engine's staticlib (liblargo_tts.a) through the stable C
// ABI declared in include/largo_tts.h. The engine handle is shared read-only
// across streams (its internal voice cache is mutex-protected); each
// Synthesize creates its own stream, bridges PCM callbacks to the SDK Sink
// (bounded chunker -> gRPC backpressure) and cancels via the stream cancel
// flag on context cancellation. Error strings are read from the caller error
// buffer of the C call that failed.

const (
	nativeErrBufSize = 512
	// largoRequiredABIVersion mirrors LARGO_TTS_ABI_VERSION in the pinned
	// header (checked at compile time in the cgo preamble and at runtime).
	largoRequiredABIVersion uint32 = 1
)

type nativeBackend struct {
	engine       *C.largo_tts_engine
	libVer       string
	shutdownOnce sync.Once
}

// nativeVoiceJSON mirrors the JSON objects returned by largo_tts_list_voices.
type nativeVoiceJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Language    string `json:"language"`
	SampleRate  uint32 `json:"sample_rate"`
	Version     string `json:"version"`
	License     string `json:"license"`
	Description string `json:"description"`
}

func cErrorText(buf *[nativeErrBufSize]C.char, rc int) string {
	msg := C.GoString(&buf[0])
	if msg == "" {
		return fmt.Sprintf("engine returned error code %d with no error detail", rc)
	}
	return msg
}

func newBackend(cfg config) (backend, error) {
	if abi := uint32(C.largo_tts_abi_version()); abi != largoRequiredABIVersion {
		return nil, fmt.Errorf("largo: unsupported C ABI version %d (want %d)", abi, largoRequiredABIVersion)
	}
	var cVoices *C.char
	if cfg.VoicesDir != "" {
		cVoices = C.CString(cfg.VoicesDir)
		defer C.free(unsafe.Pointer(cVoices))
	}
	var errbuf [nativeErrBufSize]C.char
	eng := C.largo_tts_engine_new(cVoices, &errbuf[0], C.size_t(len(errbuf)))
	if eng == nil {
		return nil, fmt.Errorf("largo: initialise engine: %s", cErrorText(&errbuf, int(C.LARGO_TTS_ERR)))
	}
	ver := C.GoString(C.largo_tts_version())
	if ver == "" {
		ver = "unknown"
	}
	return &nativeBackend{
		engine: eng,
		libVer: "largo-tts " + ver,
	}, nil
}

func (b *nativeBackend) libraryVersion() string { return b.libVer }

// nativeABIVersion reports the C ABI version compiled into the linked engine.
func nativeABIVersion() uint32 { return uint32(C.largo_tts_abi_version()) }

// nativeLibraryVersion reports the linked engine version string for tests.
func nativeLibraryVersion() string { return C.GoString(C.largo_tts_version()) }

// nativePresetNames reports the engine's comma-separated timbre preset names.
func nativePresetNames() string { return C.GoString(C.largo_tts_preset_names()) }

// reentrant is true: the C ABI engine is shared read-only across streams (its
// internal voice cache is mutex-protected) and every synthesize call owns an
// independent stream.
func (b *nativeBackend) reentrant() bool { return true }

func (b *nativeBackend) listVoices(voicesDir string) ([]catalogEntry, error) {
	var cDir *C.char
	if voicesDir != "" {
		cDir = C.CString(voicesDir)
		defer C.free(unsafe.Pointer(cDir))
	}
	var jsonOut *C.char
	var errbuf [nativeErrBufSize]C.char
	rc := C.largo_tts_list_voices(cDir, &jsonOut, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.LARGO_TTS_OK {
		return nil, errors.New(cErrorText(&errbuf, int(rc)))
	}
	if jsonOut == nil {
		return nil, errors.New("empty voice catalog reply")
	}
	defer C.largo_tts_string_free(jsonOut)
	data := C.GoString(jsonOut)
	var voices []nativeVoiceJSON
	if err := json.Unmarshal([]byte(data), &voices); err != nil {
		return nil, fmt.Errorf("decode voice catalog: %w", err)
	}
	out := make([]catalogEntry, 0, len(voices))
	for _, v := range voices {
		id := v.ID
		if id == "" {
			id = v.Name
		}
		out = append(out, catalogEntry{
			ID:          id,
			Name:        v.Name,
			Language:    v.Language,
			SampleRate:  v.SampleRate,
			Version:     v.Version,
			License:     v.License,
			Description: v.Description,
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

//export goLargoPCM
func goLargoPCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 1
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("largo PCM callback panic: %v", recovered)
			}
		}
	}()
	// The engine callback contract is 0 to continue, non-zero to stop.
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
	src := unsafe.Slice((*int16)(samples), int(count))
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
		return errors.New("largo: nil PCM sink")
	}
	if req.VoiceID == "" {
		return errors.New("largo: empty voice id")
	}
	if b.engine == nil {
		return errors.New("largo backend is shut down")
	}
	cVoice := C.CString(req.VoiceID)
	defer C.free(unsafe.Pointer(cVoice))
	cText := C.CString(req.Text)
	defer C.free(unsafe.Pointer(cText))
	var cDict *C.char
	if req.DictPath != "" {
		cDict = C.CString(req.DictPath)
		defer C.free(unsafe.Pointer(cDict))
	}
	var cPreset *C.char
	if req.Preset != "" {
		cPreset = C.CString(req.Preset)
		defer C.free(unsafe.Pointer(cPreset))
	}

	var params C.largo_tts_params
	C.largo_tts_params_init(&params)
	params.voice = cVoice
	params.text = cText
	params.dict_path = cDict
	params.preset = cPreset
	params.rate = C.float(req.Rate)
	pitch := req.Pitch
	if !req.PitchSet || !(pitch > 0) {
		pitch = 1
	}
	params.pitch = C.float(pitch)
	params.tone = C.float(req.Tone)
	params.volume = C.float(req.Volume)
	params.flags |= C.LARGO_TTS_PARAM_VOLUME_SET
	if req.PitchSemitonesSet {
		params.pitch_semitones = C.float(req.PitchSemitones)
		params.flags |= C.LARGO_TTS_PARAM_PITCH_SEMITONES_SET
	}
	if req.FormantSet {
		params.formant_scale = C.float(req.FormantScale)
		params.flags |= C.LARGO_TTS_PARAM_FORMANT_SET
	}
	if req.EQLowSet {
		params.eq_low_db = C.float(req.EQLowDB)
		params.flags |= C.LARGO_TTS_PARAM_EQ_LOW_SET
	}
	if req.EQPresenceSet {
		params.eq_presence_db = C.float(req.EQPresenceDB)
		params.flags |= C.LARGO_TTS_PARAM_EQ_PRESENCE_SET
	}
	if req.EQHighSet {
		params.eq_high_db = C.float(req.EQHighDB)
		params.flags |= C.LARGO_TTS_PARAM_EQ_HIGH_SET
	}
	if req.BreathSet {
		params.breath_db = C.float(req.BreathDB)
		params.flags |= C.LARGO_TTS_PARAM_BREATH_SET
	}
	if req.PauseSet {
		params.pause_scale = C.float(req.PauseScale)
		params.flags |= C.LARGO_TTS_PARAM_PAUSE_SET
	}
	chunk := req.ChunkSamples
	if chunk < 64 || chunk > 65536 {
		chunk = defaultChunkSamples
	}
	params.chunk_samples = C.uint32_t(chunk)

	var errbuf [nativeErrBufSize]C.char
	stream := C.largo_tts_stream_new(b.engine, &params, &errbuf[0], C.size_t(len(errbuf)))
	if stream == nil {
		return fmt.Errorf("largo: %s", cErrorText(&errbuf, int(C.LARGO_TTS_ERR)))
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
			C.largo_tts_stream_cancel(stream)
		case <-done:
		}
	}()
	rc := C.largo_stream_run_bridge(stream, C.uintptr_t(handle), &errbuf[0], C.size_t(len(errbuf)))
	close(done)
	watcher.Wait()
	C.largo_tts_stream_free(stream)

	if state.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return state.err
	}
	switch rc {
	case C.LARGO_TTS_OK:
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	case C.LARGO_TTS_CANCELLED:
		if err := ctx.Err(); err != nil {
			return err
		}
		return status.Error(codes.Canceled, "largo: synthesis cancelled")
	default:
		return fmt.Errorf("largo: %s", cErrorText(&errbuf, int(rc)))
	}
}

func (b *nativeBackend) shutdown(context.Context) error {
	b.shutdownOnce.Do(func() {
		if b.engine != nil {
			C.largo_tts_engine_free(b.engine)
			b.engine = nil
		}
	})
	return nil
}
