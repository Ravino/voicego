//go:build linux && zarya_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef ZARYA_TTS_ABI_REQUIRED
#define ZARYA_TTS_ABI_REQUIRED 1
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <zarya_tts.h>

_Static_assert(ZARYA_TTS_ABI_VERSION == ZARYA_TTS_ABI_REQUIRED,
    "zarya_tts.h ABI version does not match this plugin");

extern int goZaryaPCM(uintptr_t handle, void *samples, size_t count, uint32_t rate);

static void zarya_copy_error(char *err, size_t errlen) {
	if (err == NULL || errlen == 0) {
		return;
	}
	const char *msg = zarya_tts_last_error();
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

static int zarya_pcm_bridge(const int16_t *samples, size_t count, uint32_t rate, void *userdata) {
	return goZaryaPCM((uintptr_t)userdata, (void *)samples, count, rate);
}

static int zarya_engine_new_bridge(const char *pack_dir, zarya_tts_engine **out, char *err, size_t errlen) {
	int rc = zarya_tts_engine_new(pack_dir, out);
	if (rc != ZARYA_TTS_OK) {
		zarya_copy_error(err, errlen);
	}
	return rc;
}

static int zarya_list_voices_bridge(const char *pack_root, char **out_json, char *err, size_t errlen) {
	int rc = zarya_tts_list_voices(pack_root, out_json);
	if (rc != ZARYA_TTS_OK) {
		zarya_copy_error(err, errlen);
	}
	return rc;
}

static int zarya_stream_new_bridge(const zarya_tts_engine *engine, const zarya_tts_params *params, zarya_tts_stream **out, char *err, size_t errlen) {
	int rc = zarya_tts_stream_new(engine, params, out);
	if (rc != ZARYA_TTS_OK) {
		zarya_copy_error(err, errlen);
	}
	return rc;
}

static int zarya_stream_synthesize_bridge(zarya_tts_stream *stream, const char *text, uintptr_t handle, char *err, size_t errlen) {
	int rc = zarya_tts_stream_synthesize(stream, text, zarya_pcm_bridge, (void *)handle);
	if (rc != ZARYA_TTS_OK && rc != ZARYA_TTS_ERR_CANCELLED) {
		zarya_copy_error(err, errlen);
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
	"runtime/cgo"
	"sync"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginesdk "voicego/pkg/sdk/engine"
)

// Native backend for the real Zarya engine (build tag zarya_real, Linux,
// cgo). It links the engine's staticlib (libzarya_tts.a) through the stable C
// ABI declared in include/zarya_tts.h. Each voice pack is opened once into a
// shared read-only engine handle; each Synthesize creates its own stream,
// bridges PCM callbacks to the SDK Sink and cancels via the stream cancel flag
// on context cancellation. Error strings are read from the thread-local
// zarya_tts_last_error() inside the same C call that failed.

const (
	nativeErrBufSize = 512
	// zaryaRequiredABIVersion mirrors ZARYA_TTS_ABI_VERSION in the pinned
	// header (checked at compile time in the cgo preamble and at runtime).
	zaryaRequiredABIVersion uint32 = 1
)

type nativeBackend struct {
	mu           sync.Mutex
	engines      map[string]*C.zarya_tts_engine
	libVer       string
	closed       bool
	shutdownOnce sync.Once
}

// nativeVoiceJSON mirrors the JSON objects returned by zarya_tts_list_voices.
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
	if abi := uint32(C.zarya_tts_abi_version()); abi != zaryaRequiredABIVersion {
		return nil, fmt.Errorf("zarya: unsupported C ABI version %d (want %d)", abi, zaryaRequiredABIVersion)
	}
	ver := C.GoString(C.zarya_tts_version())
	if ver == "" {
		ver = "unknown"
	}
	return &nativeBackend{
		engines: make(map[string]*C.zarya_tts_engine),
		libVer:  "zarya-tts " + ver,
	}, nil
}

func (b *nativeBackend) libraryVersion() string { return b.libVer }

// nativeABIVersion reports the C ABI version compiled into the linked engine.
func nativeABIVersion() uint32 { return uint32(C.zarya_tts_abi_version()) }

// nativeLibraryVersion reports the linked engine version string for tests.
func nativeLibraryVersion() string { return C.GoString(C.zarya_tts_version()) }

// nativePresetNames reports the engine's comma-separated timbre preset names.
func nativePresetNames() string { return C.GoString(C.zarya_tts_preset_names()) }

// reentrant is true: the C ABI engine is shared read-only across streams (the
// pack corpus uses pread and each synthesis clones its dictionary overlay) and
// every synthesize call owns an independent stream.
func (b *nativeBackend) reentrant() bool { return true }

func (b *nativeBackend) listVoices(voicesDir string) ([]catalogEntry, error) {
	var cDir *C.char
	if voicesDir != "" {
		cDir = C.CString(voicesDir)
		defer C.free(unsafe.Pointer(cDir))
	}
	var jsonOut *C.char
	var errbuf [nativeErrBufSize]C.char
	rc := C.zarya_list_voices_bridge(cDir, &jsonOut, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.ZARYA_TTS_OK {
		return nil, errors.New(cErrorText(&errbuf, rc))
	}
	if jsonOut == nil {
		return nil, errors.New("empty voice catalog reply")
	}
	defer C.zarya_tts_string_free(jsonOut)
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

// engineFor returns the cached engine handle for one pack directory, opening
// it on first use. An empty packPath opens the engine's default pack search.
func (b *nativeBackend) engineFor(packPath string) (*C.zarya_tts_engine, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("zarya backend is shut down")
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
	var eng *C.zarya_tts_engine
	rc := C.zarya_engine_new_bridge(cPack, &eng, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.ZARYA_TTS_OK || eng == nil {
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

//export goZaryaPCM
func goZaryaPCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 0
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("zarya PCM callback panic: %v", recovered)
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
		return errors.New("zarya: nil PCM sink")
	}
	if req.VoiceID == "" {
		return errors.New("zarya: empty voice id")
	}
	engine, err := b.engineFor(req.VoicePath)
	if err != nil {
		return fmt.Errorf("zarya: %w", err)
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

	var params C.zarya_tts_params
	C.zarya_tts_params_init(&params)
	params.voice = cVoice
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
	if req.PitchSemitonesSet {
		params.pitch_semitones = C.float(req.PitchSemitones)
		params.flags |= C.ZARYA_TTS_PARAM_PITCH_SEMITONES_SET
	}
	if req.FormantSet {
		params.formant_scale = C.float(req.FormantScale)
		params.flags |= C.ZARYA_TTS_PARAM_FORMANT_SET
	}
	if req.EQLowSet {
		params.eq_low_db = C.float(req.EQLowDB)
		params.flags |= C.ZARYA_TTS_PARAM_EQ_LOW_SET
	}
	if req.EQPresenceSet {
		params.eq_presence_db = C.float(req.EQPresenceDB)
		params.flags |= C.ZARYA_TTS_PARAM_EQ_PRESENCE_SET
	}
	if req.EQHighSet {
		params.eq_high_db = C.float(req.EQHighDB)
		params.flags |= C.ZARYA_TTS_PARAM_EQ_HIGH_SET
	}
	if req.BreathSet {
		params.breath_db = C.float(req.BreathDB)
		params.flags |= C.ZARYA_TTS_PARAM_BREATH_SET
	}
	if req.PauseSet {
		params.pause_scale = C.float(req.PauseScale)
		params.flags |= C.ZARYA_TTS_PARAM_PAUSE_SET
	}
	chunk := req.ChunkSamples
	if chunk < 64 || chunk > 65536 {
		chunk = defaultChunkSamples
	}
	params.chunk_samples = C.uint32_t(chunk)

	var errbuf [nativeErrBufSize]C.char
	var stream *C.zarya_tts_stream
	rc := C.zarya_stream_new_bridge(engine, &params, &stream, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.ZARYA_TTS_OK || stream == nil {
		return fmt.Errorf("zarya: %s", cErrorText(&errbuf, rc))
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
			C.zarya_tts_stream_cancel(stream)
		case <-done:
		}
	}()
	rc = C.zarya_stream_synthesize_bridge(stream, cText, C.uintptr_t(handle), &errbuf[0], C.size_t(len(errbuf)))
	close(done)
	watcher.Wait()
	C.zarya_tts_stream_free(stream)

	if state.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return state.err
	}
	switch rc {
	case C.ZARYA_TTS_OK:
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	case C.ZARYA_TTS_ERR_CANCELLED:
		if err := ctx.Err(); err != nil {
			return err
		}
		return status.Error(codes.Canceled, "zarya: synthesis cancelled")
	default:
		return fmt.Errorf("zarya: %s", cErrorText(&errbuf, rc))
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
				C.zarya_tts_engine_free(eng)
			}
		}
	})
	return nil
}
