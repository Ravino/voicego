//go:build linux && vesper_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo CFLAGS: -I${SRCDIR}
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef VESPER_TTS_ABI_REQUIRED
#define VESPER_TTS_ABI_REQUIRED 1
#include <stdint.h>
#include <stdlib.h>
#include <vesper_tts.h>
#include "vesper_bridge.h"

_Static_assert(VESPER_TTS_ABI_VERSION == VESPER_TTS_ABI_REQUIRED,
    "vesper_tts.h ABI version does not match this plugin");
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

// Native backend for the real vesper engine (build tag vesper_real, Linux,
// cgo). It links the engine's staticlib (libvesper_tts.a) through the stable C
// ABI declared in include/vesper_tts.h. The engine handle is shared read-only
// across streams; each Synthesize creates its own stream, bridges PCM
// callbacks (from the separate C trampoline in vesper_bridge.c) to the SDK
// Sink and cancels via the stream cancel flag on context cancellation.

const (
	nativeErrBufSize = 512
	// vesperRequiredABIVersion mirrors VESPER_TTS_ABI_VERSION in the pinned
	// header (checked at compile time in the cgo preamble and at runtime).
	vesperRequiredABIVersion uint32 = 1
)

type nativeBackend struct {
	engine       *C.vesper_tts_engine
	libVer       string
	shutdownOnce sync.Once
}

// nativeVoiceJSON mirrors the JSON objects returned by vesper_tts_list_voices.
type nativeVoiceJSON struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Language   string `json:"language"`
	SampleRate uint32 `json:"sample_rate"`
	Format     string `json:"format"`
	Path       string `json:"path"`
}

func cErrorText(buf *[nativeErrBufSize]C.char) string {
	msg := C.GoString(&buf[0])
	if msg == "" {
		return "engine returned no error detail"
	}
	return msg
}

func newBackend(cfg config) (backend, error) {
	if abi := uint32(C.vesper_tts_abi_version()); abi != vesperRequiredABIVersion {
		return nil, fmt.Errorf("vesper: unsupported C ABI version %d (want %d)", abi, vesperRequiredABIVersion)
	}
	var cVoices *C.char
	if cfg.VoicesDir != "" {
		cVoices = C.CString(cfg.VoicesDir)
		defer C.free(unsafe.Pointer(cVoices))
	}
	var errbuf [nativeErrBufSize]C.char
	eng := C.vesper_tts_engine_new(cVoices, &errbuf[0], C.size_t(len(errbuf)))
	if eng == nil {
		return nil, fmt.Errorf("vesper: initialise engine: %s", cErrorText(&errbuf))
	}
	ver := C.GoString(C.vesper_tts_version())
	if ver == "" {
		ver = "unknown"
	}
	return &nativeBackend{
		engine: eng,
		libVer: "vesper-tts " + ver,
	}, nil
}

func (b *nativeBackend) libraryVersion() string { return b.libVer }

// nativeABIVersion reports the C ABI version compiled into the linked engine.
func nativeABIVersion() uint32 { return uint32(C.vesper_tts_abi_version()) }

// nativeLibraryVersion reports the linked engine version string for tests.
func nativeLibraryVersion() string { return C.GoString(C.vesper_tts_version()) }

// nativeBackendNames reports the engine's comma-separated backend names.
func nativeBackendNames() string { return C.GoString(C.vesper_tts_backend_names()) }

// nativePersonaNames reports the engine's comma-separated canonical persona
// names (a native test checks they stay identical to personaNames).
func nativePersonaNames() string { return C.GoString(C.vesper_tts_persona_names()) }

// reentrant is true: the C ABI engine is shared read-only with a mutex-guarded
// bank cache and every synthesize call owns an independent stream.
func (b *nativeBackend) reentrant() bool { return true }

func (b *nativeBackend) listVoices(voicesDir string) ([]catalogEntry, error) {
	var cDir *C.char
	if voicesDir != "" {
		cDir = C.CString(voicesDir)
		defer C.free(unsafe.Pointer(cDir))
	}
	var jsonOut *C.char
	var errbuf [nativeErrBufSize]C.char
	rc := C.vesper_tts_list_voices(cDir, &jsonOut, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.VESPER_TTS_OK {
		return nil, errors.New(cErrorText(&errbuf))
	}
	if jsonOut == nil {
		return nil, errors.New("empty voice catalog reply")
	}
	defer C.vesper_tts_string_free(jsonOut)
	data := C.GoString(jsonOut)
	var voices []nativeVoiceJSON
	if err := json.Unmarshal([]byte(data), &voices); err != nil {
		return nil, fmt.Errorf("decode voice catalog: %w", err)
	}
	out := make([]catalogEntry, 0, len(voices))
	for _, v := range voices {
		out = append(out, catalogEntry{
			ID:         v.ID,
			Name:       v.Name,
			Language:   v.Language,
			SampleRate: v.SampleRate,
			Format:     v.Format,
			Path:       v.Path,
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

//export goVesperPCM
func goVesperPCM(handle C.uintptr_t, samples *C.int16_t, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 1
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("vesper PCM callback panic: %v", recovered)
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
		return errors.New("vesper: nil PCM sink")
	}
	if req.VoiceID == "" {
		return errors.New("vesper: empty voice id")
	}
	cVoice := C.CString(req.VoiceID)
	defer C.free(unsafe.Pointer(cVoice))
	cText := C.CString(req.Text)
	defer C.free(unsafe.Pointer(cText))
	var cBackend *C.char
	if req.Backend != "" {
		cBackend = C.CString(req.Backend)
		defer C.free(unsafe.Pointer(cBackend))
	}
	var cDictDir *C.char
	if req.DictDir != "" {
		cDictDir = C.CString(req.DictDir)
		defer C.free(unsafe.Pointer(cDictDir))
	}
	var cDictPath *C.char
	if req.DictPath != "" {
		cDictPath = C.CString(req.DictPath)
		defer C.free(unsafe.Pointer(cDictPath))
	}
	var cPersona *C.char
	if req.Persona != "" {
		cPersona = C.CString(req.Persona)
		defer C.free(unsafe.Pointer(cPersona))
	}

	var params C.vesper_tts_params
	C.vesper_tts_params_init(&params)
	params.voice = cVoice
	params.text = cText
	params.backend = cBackend
	params.rate = C.float(req.Rate)
	params.pitch = C.float(req.Pitch)
	params.tone = C.float(req.Tone)
	params.persona = cPersona
	params.breath = C.float(req.Breath)
	params.formant_scale = C.float(req.FormantScale)
	params.volume = C.float(req.Volume)
	params.dict_dir = cDictDir
	params.dict_path = cDictPath
	params.flags |= C.VESPER_TTS_PARAM_VOLUME_SET
	params.output_rate = C.uint32_t(defaultSampleRate)
	params.chunk_samples = C.uint32_t(defaultChunkSamples)

	var errbuf [nativeErrBufSize]C.char
	stream := C.vesper_tts_stream_new(b.engine, &params, &errbuf[0], C.size_t(len(errbuf)))
	if stream == nil {
		return fmt.Errorf("vesper: %s", cErrorText(&errbuf))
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
			C.vesper_tts_stream_cancel(stream)
		case <-done:
		}
	}()
	rc := C.vesper_stream_run_bridge(stream, C.uintptr_t(handle), &errbuf[0], C.size_t(len(errbuf)))
	close(done)
	watcher.Wait()
	C.vesper_tts_stream_free(stream)

	if state.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return state.err
	}
	switch rc {
	case C.VESPER_TTS_OK:
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	case C.VESPER_TTS_CANCELLED:
		if err := ctx.Err(); err != nil {
			return err
		}
		return status.Error(codes.Canceled, "vesper: synthesis cancelled")
	default:
		return fmt.Errorf("vesper: %s", cErrorText(&errbuf))
	}
}

func (b *nativeBackend) shutdown(context.Context) error {
	b.shutdownOnce.Do(func() {
		if b.engine != nil {
			C.vesper_tts_engine_free(b.engine)
			b.engine = nil
		}
	})
	return nil
}
