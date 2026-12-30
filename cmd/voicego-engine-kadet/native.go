//go:build linux && kadet_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef KADET_TTS_ABI_REQUIRED
#define KADET_TTS_ABI_REQUIRED 1
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <kadet_tts.h>

_Static_assert(KADET_TTS_ABI_VERSION == KADET_TTS_ABI_REQUIRED,
    "kadet_tts.h ABI version does not match this plugin");

extern int goKadetPCM(uintptr_t handle, void *samples, size_t count, uint32_t rate);

static void kadet_copy_error(char *err, size_t errlen) {
	if (err == NULL || errlen == 0) {
		return;
	}
	const char *msg = kadet_tts_last_error();
	if (msg == NULL) {
		msg = "";
	}
	size_t n = strlen(msg);
	if (n >= errlen) {
		n = errlen - 1;
	}
	memcpy(err, msg, n);
	err[n] = '\0';
}

static int kadet_pcm_bridge(const int16_t *samples, size_t count, uint32_t rate, void *userdata) {
	return goKadetPCM((uintptr_t)userdata, (void *)samples, count, rate);
}

static int kadet_engine_new_bridge(const char *pack_dir, kadet_tts_engine **out, char *err, size_t errlen) {
	int rc = kadet_tts_engine_new(pack_dir, out);
	if (rc != KADET_TTS_OK) {
		kadet_copy_error(err, errlen);
	}
	return rc;
}

static int kadet_list_voices_bridge(const char *pack_root, char **out_json, char *err, size_t errlen) {
	int rc = kadet_tts_list_voices(pack_root, out_json);
	if (rc != KADET_TTS_OK) {
		kadet_copy_error(err, errlen);
	}
	return rc;
}

static int kadet_stream_new_bridge(const kadet_tts_engine *engine, const kadet_tts_params *params, kadet_tts_stream **out, char *err, size_t errlen) {
	int rc = kadet_tts_stream_new(engine, params, out);
	if (rc != KADET_TTS_OK) {
		kadet_copy_error(err, errlen);
	}
	return rc;
}

static int kadet_stream_synthesize_bridge(kadet_tts_stream *stream, const char *text, uintptr_t handle, char *err, size_t errlen) {
	int rc = kadet_tts_stream_synthesize(stream, text, kadet_pcm_bridge, (void *)handle);
	if (rc != KADET_TTS_OK && rc != KADET_TTS_ERR_CANCELLED) {
		kadet_copy_error(err, errlen);
	}
	return rc;
}
*/
import "C"

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime/cgo"
	"sync"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginesdk "voicego/pkg/sdk/engine"
)

// Native backend for the real Kadet engine (build tag kadet_real, Linux, cgo).
// It links the engine's staticlib (libkadet_tts.a) through the stable C ABI
// declared in include/kadet_tts.h. Each voice pack is opened once into a
// shared read-only engine handle; each Synthesize creates its own stream,
// bridges PCM callbacks to the SDK Sink and cancels via the thread-safe stream
// cancel on context cancellation. Error strings come from the thread-local
// kadet_tts_last_error() read inside the same C call that failed.

const (
	nativeErrBufSize = 512
	// kadetRequiredABIVersion mirrors KADET_TTS_ABI_VERSION in the pinned
	// header (checked at compile time in the cgo preamble and at runtime).
	kadetRequiredABIVersion uint32 = 1
)

type nativeBackend struct {
	mu           sync.Mutex
	engines      map[string]*C.kadet_tts_engine
	libVer       string
	closed       bool
	shutdownOnce sync.Once
}

// nativeVoiceJSON mirrors the JSON objects returned by kadet_tts_list_voices.
type nativeVoiceJSON struct {
	Name       string `json:"name"`
	Language   string `json:"language"`
	SampleRate uint32 `json:"sample_rate"`
	Version    string `json:"version"`
	Path       string `json:"path"`
}

func cErrorText(buf *[nativeErrBufSize]C.char, rc C.int) string {
	msg := C.GoString(&buf[0])
	if msg == "" {
		return fmt.Sprintf("engine returned error code %d with no error detail", int(rc))
	}
	return msg
}

func newBackend(config) (backend, error) {
	if abi := uint32(C.kadet_tts_abi_version()); abi != kadetRequiredABIVersion {
		return nil, fmt.Errorf("kadet: unsupported C ABI version %d (want %d)", abi, kadetRequiredABIVersion)
	}
	ver := C.GoString(C.kadet_tts_version())
	if ver == "" {
		ver = "unknown"
	}
	return &nativeBackend{
		engines: make(map[string]*C.kadet_tts_engine),
		libVer:  "kadet-tts " + ver,
	}, nil
}

func (b *nativeBackend) libraryVersion() string { return b.libVer }

func nativeABIVersion() uint32 { return uint32(C.kadet_tts_abi_version()) }

func nativeLibraryVersion() string { return C.GoString(C.kadet_tts_version()) }

func nativeSIMDBackend() string { return C.GoString(C.kadet_tts_simd_backend()) }

func (b *nativeBackend) reentrant() bool { return true }

func (b *nativeBackend) listVoices(voicesDir string) ([]catalogEntry, error) {
	if voicesDir != "" {
		if _, err := os.Stat(voicesDir); err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, err
		}
	}
	var cDir *C.char
	if voicesDir != "" {
		cDir = C.CString(voicesDir)
		defer C.free(unsafe.Pointer(cDir))
	}
	var jsonOut *C.char
	var errbuf [nativeErrBufSize]C.char
	rc := C.kadet_list_voices_bridge(cDir, &jsonOut, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.KADET_TTS_OK {
		return nil, errors.New(cErrorText(&errbuf, rc))
	}
	if jsonOut == nil {
		return nil, errors.New("empty voice catalog reply")
	}
	defer C.kadet_tts_string_free(jsonOut)
	data := C.GoString(jsonOut)
	var voices []nativeVoiceJSON
	if err := json.Unmarshal([]byte(data), &voices); err != nil {
		return nil, fmt.Errorf("decode voice catalog: %w", err)
	}
	out := make([]catalogEntry, 0, len(voices))
	for _, v := range voices {
		out = append(out, catalogEntry{
			ID:         v.Name,
			Name:       v.Name,
			Language:   v.Language,
			SampleRate: v.SampleRate,
			Version:    v.Version,
			Path:       v.Path,
		})
	}
	return out, nil
}

func (b *nativeBackend) engineFor(packPath string) (*C.kadet_tts_engine, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("kadet backend is shut down")
	}
	if eng, ok := b.engines[packPath]; ok {
		return eng, nil
	}
	var cPack *C.char
	if packPath != "" {
		cPack = C.CString(packPath)
		defer C.free(unsafe.Pointer(cPack))
	}
	var errbuf [nativeErrBufSize]C.char
	var eng *C.kadet_tts_engine
	rc := C.kadet_engine_new_bridge(cPack, &eng, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.KADET_TTS_OK || eng == nil {
		pack := packPath
		if pack == "" {
			pack = "<default>"
		}
		return nil, fmt.Errorf("open voice pack %s: %s", pack, cErrorText(&errbuf, rc))
	}
	b.engines[packPath] = eng
	return eng, nil
}

type nativeCallState struct {
	ctx    context.Context
	sink   enginesdk.Sink
	pcmBuf []byte
	err    error
}

//export goKadetPCM
func goKadetPCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 0
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("kadet PCM callback panic: %v", recovered)
			}
		}
	}()
	if count == 0 {
		// The engine callback contract is non-zero to continue, zero to cancel.
		return 1
	}
	if samples == nil || count > 1<<20 || rate == 0 {
		return 0
	}
	value := cgo.Handle(handle).Value()
	var ok bool
	state, ok = value.(*nativeCallState)
	if !ok || state == nil || state.sink == nil || state.ctx == nil {
		return 0
	}
	if state.err != nil {
		return 0
	}
	if err := state.ctx.Err(); err != nil {
		state.err = err
		return 0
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
		return 0
	}
	return 1
}

func (b *nativeBackend) synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if sink == nil {
		return errors.New("kadet: nil PCM sink")
	}
	if req.VoiceID == "" {
		return errors.New("kadet: empty voice id")
	}
	engine, err := b.engineFor(req.VoicePath)
	if err != nil {
		return fmt.Errorf("kadet: %w", err)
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
	cLang := C.CString(req.Lang)
	defer C.free(unsafe.Pointer(cLang))
	cVariant := C.CString(req.Variant)
	defer C.free(unsafe.Pointer(cVariant))

	var params C.kadet_tts_params
	C.kadet_tts_params_init(&params)
	params.voice = cVoice
	params.dict_path = cDict
	params.speed = C.int32_t(req.Speed)
	params.pitch = C.int32_t(req.Pitch)
	params.volume = C.int32_t(req.Volume)
	params.lang = cLang
	params.variant = cVariant
	chunk := req.ChunkSamples
	if chunk < 64 || chunk > 65536 {
		chunk = defaultChunkSamplesKadet
	}
	params.chunk_samples = C.uint32_t(chunk)
	params.dict_on = boolTriState(req.DictOn)
	params.abbreviations = boolTriState(req.Abbreviations)
	params.single_preposition = boolTriState(req.SinglePreposition)
	params.punctuation_level = C.int32_t(req.PunctuationLevel)
	params.number_size = C.int32_t(req.NumberSize)
	params.word_pause_ms = C.int32_t(req.WordPauseMs)
	params.comma_pause_ms = C.int32_t(req.CommaPauseMs)
	params.dot_pause_ms = C.int32_t(req.DotPauseMs)

	var errbuf [nativeErrBufSize]C.char
	var stream *C.kadet_tts_stream
	rc := C.kadet_stream_new_bridge(engine, &params, &stream, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.KADET_TTS_OK || stream == nil {
		return fmt.Errorf("kadet: %s", cErrorText(&errbuf, rc))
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
			C.kadet_tts_stream_cancel(stream)
		case <-done:
		}
	}()
	rc = C.kadet_stream_synthesize_bridge(stream, cText, C.uintptr_t(handle), &errbuf[0], C.size_t(len(errbuf)))
	close(done)
	watcher.Wait()
	C.kadet_tts_stream_free(stream)

	if state.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return state.err
	}
	switch rc {
	case C.KADET_TTS_OK:
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	case C.KADET_TTS_ERR_CANCELLED:
		if err := ctx.Err(); err != nil {
			return err
		}
		return status.Error(codes.Canceled, "kadet: synthesis cancelled")
	default:
		return fmt.Errorf("kadet: %s", cErrorText(&errbuf, rc))
	}
}

func boolTriState(v bool) C.int32_t {
	if v {
		return 1
	}
	return 0
}

func (b *nativeBackend) shutdown(context.Context) error {
	b.shutdownOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		engines := b.engines
		b.engines = nil
		b.mu.Unlock()
		for _, eng := range engines {
			if eng != nil {
				C.kadet_tts_engine_free(eng)
			}
		}
	})
	return nil
}
