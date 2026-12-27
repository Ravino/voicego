//go:build linux && granit_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef GRANIT_TTS_ABI_REQUIRED
#define GRANIT_TTS_ABI_REQUIRED 1
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <granit_tts.h>

_Static_assert(GRANIT_TTS_ABI_VERSION == GRANIT_TTS_ABI_REQUIRED,
    "granit_tts.h ABI version does not match this plugin");

extern int granitPCM(uintptr_t handle, void *samples, size_t count, uint32_t rate);

static int granit_pcm_bridge(void *userdata, const int16_t *samples, size_t count, uint32_t rate) {
	return granitPCM((uintptr_t)userdata, (void *)samples, count, rate);
}

static granit_tts_status granit_stream_run(granit_tts_stream *stream, uintptr_t handle, char *err, size_t errlen) {
	return granit_tts_stream_run(stream, granit_pcm_bridge, (void *)handle, err, errlen);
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

// Native backend for the real Granit engine (build tag granit_real, Linux,
// cgo). It links the engine's staticlib (libgranit_tts.a) through the stable C
// ABI declared in include/granit_tts.h. The engine handle is shared read-only
// across streams; each Synthesize creates its own stream, bridges PCM
// callbacks to the SDK Sink (bounded chunker -> gRPC backpressure) and cancels
// via the stream cancel flag on context cancellation.

const (
	nativeErrBufSize = 512
	// granitRequiredABIVersion mirrors GRANIT_TTS_ABI_VERSION in the pinned
	// header (checked at compile time in the cgo preamble and at runtime).
	granitRequiredABIVersion uint32 = 1
)

type nativeBackend struct {
	engine       *C.granit_tts_engine
	libVer       string
	shutdownOnce sync.Once
}

// nativeVoiceJSON mirrors the JSON objects returned by granit_tts_list_voices.
type nativeVoiceJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Language    string `json:"language"`
	SampleRate  uint32 `json:"sample_rate"`
	Version     string `json:"version"`
	License     string `json:"license"`
	Description string `json:"description"`
}

func cErrorText(buf *[nativeErrBufSize]C.char) string {
	msg := C.GoString(&buf[0])
	if msg == "" {
		return "engine returned no error detail"
	}
	return msg
}

func newBackend(cfg config) (backend, error) {
	if abi := uint32(C.granit_tts_abi_version()); abi != granitRequiredABIVersion {
		return nil, fmt.Errorf("granit: unsupported C ABI version %d (want %d)", abi, granitRequiredABIVersion)
	}
	var cVoices *C.char
	if cfg.VoicesDir != "" {
		cVoices = C.CString(cfg.VoicesDir)
		defer C.free(unsafe.Pointer(cVoices))
	}
	var cDict *C.char
	if cfg.DictDir != "" {
		cDict = C.CString(cfg.DictDir)
		defer C.free(unsafe.Pointer(cDict))
	}
	var errbuf [nativeErrBufSize]C.char
	eng := C.granit_tts_engine_new(cVoices, cDict, &errbuf[0], C.size_t(len(errbuf)))
	if eng == nil {
		return nil, fmt.Errorf("granit: initialise engine: %s", cErrorText(&errbuf))
	}
	ver := C.GoString(C.granit_tts_version())
	if ver == "" {
		ver = "unknown"
	}
	return &nativeBackend{
		engine: eng,
		libVer: "granit-core " + ver,
	}, nil
}

func (b *nativeBackend) libraryVersion() string { return b.libVer }

// nativeABIVersion reports the C ABI version compiled into the linked engine.
func nativeABIVersion() uint32 { return uint32(C.granit_tts_abi_version()) }

// nativePresetNames reports the engine's comma-separated timbre preset names.
func nativePresetNames() string { return C.GoString(C.granit_tts_preset_names()) }

// reentrant is true: the C ABI engine is shared read-only with mutex-guarded
// voice/dictionary caches and every synthesize call owns an independent stream.
func (b *nativeBackend) reentrant() bool { return true }

func (b *nativeBackend) listVoices(voicesDir string) ([]catalogEntry, error) {
	var cDir *C.char
	if voicesDir != "" {
		cDir = C.CString(voicesDir)
		defer C.free(unsafe.Pointer(cDir))
	}
	var jsonOut *C.char
	var errbuf [nativeErrBufSize]C.char
	rc := C.granit_tts_list_voices(cDir, &jsonOut, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.GRANIT_TTS_OK {
		return nil, errors.New(cErrorText(&errbuf))
	}
	if jsonOut == nil {
		return nil, errors.New("empty voice catalog reply")
	}
	defer C.granit_tts_string_free(jsonOut)
	data := C.GoString(jsonOut)
	var voices []nativeVoiceJSON
	if err := json.Unmarshal([]byte(data), &voices); err != nil {
		return nil, fmt.Errorf("decode voice catalog: %w", err)
	}
	out := make([]catalogEntry, 0, len(voices))
	for _, v := range voices {
		out = append(out, catalogEntry{
			ID:          v.ID,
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

//export granitPCM
func granitPCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 1
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("granit PCM callback panic: %v", recovered)
			}
		}
	}()
	if count == 0 {
		return 0
	}
	if samples == nil || count > 1<<20 {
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
		return errors.New("granit: nil PCM sink")
	}
	if req.VoiceID == "" {
		return errors.New("granit: empty voice id")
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

	var params C.granit_tts_params
	C.granit_tts_params_init(&params)
	params.voice = cVoice
	params.text = cText
	params.preset = cPreset
	params.dict_dir = cDict
	params.rate = C.float(req.Rate)
	if req.PitchSet {
		params.pitch = C.float(req.Pitch)
		params.flags |= C.GRANIT_TTS_PARAM_PITCH_RELATIVE
	}
	params.volume = C.float(req.Gain)
	params.flags |= C.GRANIT_TTS_PARAM_VOLUME_SET
	params.chunk_samples = C.uint32_t(defaultChunkSamples)

	var errbuf [nativeErrBufSize]C.char
	stream := C.granit_tts_stream_new(b.engine, &params, &errbuf[0], C.size_t(len(errbuf)))
	if stream == nil {
		return fmt.Errorf("granit: %s", cErrorText(&errbuf))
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
			C.granit_tts_stream_cancel(stream)
		case <-done:
		}
	}()
	rc := C.granit_stream_run(stream, C.uintptr_t(handle), &errbuf[0], C.size_t(len(errbuf)))
	close(done)
	watcher.Wait()
	C.granit_tts_stream_free(stream)

	if state.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return state.err
	}
	switch rc {
	case C.GRANIT_TTS_OK:
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	case C.GRANIT_TTS_CANCELLED:
		if err := ctx.Err(); err != nil {
			return err
		}
		return status.Error(codes.Canceled, "granit: synthesis cancelled")
	default:
		return fmt.Errorf("granit: %s", cErrorText(&errbuf))
	}
}

func (b *nativeBackend) shutdown(context.Context) error {
	b.shutdownOnce.Do(func() {
		if b.engine != nil {
			C.granit_tts_engine_free(b.engine)
			b.engine = nil
		}
	})
	return nil
}
