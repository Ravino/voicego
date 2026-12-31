//go:build linux && tremola_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef TREMOLA_TTS_ABI_REQUIRED
#define TREMOLA_TTS_ABI_REQUIRED 1
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <tremola_tts.h>

_Static_assert(TREMOLA_TTS_ABI_VERSION == TREMOLA_TTS_ABI_REQUIRED,
    "tremola_tts.h ABI version does not match this plugin");

extern int goTremolaPCM(uintptr_t handle, void *samples, size_t count, uint32_t rate);

static void tremola_copy_error(char *err, size_t errlen) {
	if (err == NULL || errlen == 0) {
		return;
	}
	const char *msg = tremola_tts_last_error();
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

static int tremola_pcm_bridge(const int16_t *samples, size_t count, uint32_t rate, void *userdata) {
	return goTremolaPCM((uintptr_t)userdata, (void *)samples, count, rate);
}

static int tremola_engine_new_bridge(const char *pack_dir, tremola_tts_engine **out, char *err, size_t errlen) {
	int rc = tremola_tts_engine_new(pack_dir, out);
	if (rc != TREMOLA_TTS_OK) {
		tremola_copy_error(err, errlen);
	}
	return rc;
}

static int tremola_list_voices_bridge(const char *pack_root, char **out_json, char *err, size_t errlen) {
	int rc = tremola_tts_list_voices(pack_root, out_json);
	if (rc != TREMOLA_TTS_OK) {
		tremola_copy_error(err, errlen);
	}
	return rc;
}

static int tremola_stream_new_bridge(const tremola_tts_engine *engine, const tremola_tts_params *params, tremola_tts_stream **out, char *err, size_t errlen) {
	int rc = tremola_tts_stream_new(engine, params, out);
	if (rc != TREMOLA_TTS_OK) {
		tremola_copy_error(err, errlen);
	}
	return rc;
}

static int tremola_stream_synthesize_bridge(tremola_tts_stream *stream, const char *text, uintptr_t handle, char *err, size_t errlen) {
	int rc = tremola_tts_stream_synthesize(stream, text, tremola_pcm_bridge, (void *)handle);
	if (rc != TREMOLA_TTS_OK && rc != TREMOLA_TTS_ERR_CANCELLED) {
		tremola_copy_error(err, errlen);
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

// Native backend for the real Tremola engine (build tag tremola_real, Linux,
// cgo). It links the engine's staticlib (libtremola_tts.a) through the stable C
// ABI declared in include/tremola_tts.h. Each voice pack directory is opened
// once into a shared read-only engine handle; each Synthesize creates its own
// stream, bridges clause-incremental PCM callbacks to the SDK Sink and cancels
// via the thread-safe stream cancel on context cancellation. Error strings
// come from the thread-local tremola_tts_last_error() read inside the same C
// call that failed.

const (
	nativeErrBufSize = 512
	// tremolaRequiredABIVersion mirrors TREMOLA_TTS_ABI_VERSION in the pinned
	// header (checked at compile time in the cgo preamble and at runtime).
	tremolaRequiredABIVersion uint32 = 1
)

type nativeBackend struct {
	mu           sync.Mutex
	engines      map[string]*C.tremola_tts_engine
	libVer       string
	closed       bool
	shutdownOnce sync.Once
}

// nativeVoiceJSON mirrors the JSON objects returned by tremola_tts_list_voices.
type nativeVoiceJSON struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Engine  string   `json:"engine"`
	Timbre  int32    `json:"timbre"`
	Speed   int32    `json:"speed"`
	Default bool     `json:"default"`
	Aliases []string `json:"aliases"`
}

func cErrorText(buf *[nativeErrBufSize]C.char, rc C.int) string {
	msg := C.GoString(&buf[0])
	if msg == "" {
		return fmt.Sprintf("engine returned error code %d with no error detail", int(rc))
	}
	return msg
}

func newBackend(config) (backend, error) {
	if abi := uint32(C.tremola_tts_abi_version()); abi != tremolaRequiredABIVersion {
		return nil, fmt.Errorf("tremola: unsupported C ABI version %d (want %d)", abi, tremolaRequiredABIVersion)
	}
	ver := C.GoString(C.tremola_tts_version())
	if ver == "" {
		ver = "unknown"
	}
	return &nativeBackend{
		engines: make(map[string]*C.tremola_tts_engine),
		libVer:  "tremola-tts " + ver,
	}, nil
}

func (b *nativeBackend) libraryVersion() string { return b.libVer }

func nativeABIVersion() uint32 { return uint32(C.tremola_tts_abi_version()) }

func nativeLibraryVersion() string { return C.GoString(C.tremola_tts_version()) }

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
	packDirs := tremolaPackDirs(voicesDir)
	var out []catalogEntry
	for _, packDir := range packDirs {
		voices, err := b.listPackVoices(packDir)
		if err != nil {
			return nil, err
		}
		out = append(out, voices...)
	}
	return out, nil
}

func (b *nativeBackend) listPackVoices(packDir string) ([]catalogEntry, error) {
	cDir := C.CString(packDir)
	defer C.free(unsafe.Pointer(cDir))
	var jsonOut *C.char
	var errbuf [nativeErrBufSize]C.char
	rc := C.tremola_list_voices_bridge(cDir, &jsonOut, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.TREMOLA_TTS_OK {
		return nil, errors.New(cErrorText(&errbuf, rc))
	}
	if jsonOut == nil {
		return nil, errors.New("empty voice catalog reply")
	}
	defer C.tremola_tts_string_free(jsonOut)
	data := C.GoString(jsonOut)
	var voices []nativeVoiceJSON
	if err := json.Unmarshal([]byte(data), &voices); err != nil {
		return nil, fmt.Errorf("decode voice catalog: %w", err)
	}
	engine, err := b.engineFor(packDir)
	if err != nil {
		return nil, err
	}
	rate := uint32(C.tremola_tts_engine_sample_rate(engine))
	version := ""
	if v := C.tremola_tts_engine_pack_version(engine); v != nil {
		version = C.GoString(v)
	}
	out := make([]catalogEntry, 0, len(voices))
	for _, v := range voices {
		out = append(out, catalogEntry{
			ID:         v.ID,
			Name:       v.Name,
			Language:   languageCode,
			SampleRate: rate,
			Version:    version,
			Path:       packDir,
			Aliases:    v.Aliases,
			Default:    v.Default,
			Preset:     v.Engine,
			Timbre:     v.Timbre,
			SpeedVal:   v.Speed,
		})
	}
	return out, nil
}

func (b *nativeBackend) engineFor(packPath string) (*C.tremola_tts_engine, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("tremola backend is shut down")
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
	var eng *C.tremola_tts_engine
	rc := C.tremola_engine_new_bridge(cPack, &eng, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.TREMOLA_TTS_OK || eng == nil {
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

//export goTremolaPCM
func goTremolaPCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 0
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("tremola PCM callback panic: %v", recovered)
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
		return errors.New("tremola: nil PCM sink")
	}
	if req.VoiceID == "" {
		return errors.New("tremola: empty voice id")
	}
	engine, err := b.engineFor(req.VoicePath)
	if err != nil {
		return fmt.Errorf("tremola: %w", err)
	}
	cVoice := C.CString(req.VoiceID)
	defer C.free(unsafe.Pointer(cVoice))
	cText := C.CString(req.Text)
	defer C.free(unsafe.Pointer(cText))
	var cDict *C.char
	if req.DictOn && req.DictPath != "" {
		cDict = C.CString(req.DictPath)
		defer C.free(unsafe.Pointer(cDict))
	}
	engineName := req.Engine
	if engineName == "" {
		engineName = "auto"
	}
	cEngine := C.CString(engineName)
	defer C.free(unsafe.Pointer(cEngine))

	var params C.tremola_tts_params
	C.tremola_tts_params_init(&params)
	params.voice = cVoice
	params.dict_path = cDict
	params.timbre = C.int32_t(req.Timbre)
	params.speed = -1
	rate := req.Rate
	if rate <= 0 {
		rate = 1.0
	}
	params.rate = C.float(rate)
	params.pitch = C.int32_t(req.Pitch)
	params.volume = C.int32_t(req.Volume)
	params.engine = cEngine
	chunk := req.ChunkSamples
	if chunk < 64 || chunk > 65536 {
		chunk = defaultChunkSamplesTremola
	}
	params.chunk_samples = C.uint32_t(chunk)

	var errbuf [nativeErrBufSize]C.char
	var stream *C.tremola_tts_stream
	rc := C.tremola_stream_new_bridge(engine, &params, &stream, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.TREMOLA_TTS_OK || stream == nil {
		return fmt.Errorf("tremola: %s", cErrorText(&errbuf, rc))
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
			C.tremola_tts_stream_cancel(stream)
		case <-done:
		}
	}()
	rc = C.tremola_stream_synthesize_bridge(stream, cText, C.uintptr_t(handle), &errbuf[0], C.size_t(len(errbuf)))
	close(done)
	watcher.Wait()
	C.tremola_tts_stream_free(stream)

	if state.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return state.err
	}
	switch rc {
	case C.TREMOLA_TTS_OK:
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	case C.TREMOLA_TTS_ERR_CANCELLED:
		if err := ctx.Err(); err != nil {
			return err
		}
		return status.Error(codes.Canceled, "tremola: synthesis cancelled")
	default:
		return fmt.Errorf("tremola: %s", cErrorText(&errbuf, rc))
	}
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
				C.tremola_tts_engine_free(eng)
			}
		}
	})
	return nil
}
