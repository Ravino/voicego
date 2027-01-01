//go:build linux && piper_streaming_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef PIPER_STREAMING_TTS_ABI_REQUIRED
#define PIPER_STREAMING_TTS_ABI_REQUIRED 1u
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <piper_streaming_tts.h>

_Static_assert(PIPER_STREAMING_TTS_ABI_VERSION == PIPER_STREAMING_TTS_ABI_REQUIRED,
    "piper_streaming_tts.h ABI version does not match this plugin");

extern int goPiperStreamingPCM(uintptr_t handle, void *samples, size_t count, uint32_t rate);

static void piper_streaming_copy_last_error(char *err, size_t errlen) {
	if (err == NULL || errlen == 0) return;
	const char *msg = piper_streaming_tts_last_error();
	if (msg == NULL) msg = "";
	size_t n = strlen(msg);
	if (n >= errlen) n = errlen - 1;
	memcpy(err, msg, n);
	err[n] = '\0';
}

static int piper_streaming_engine_new_bridge(const piper_streaming_tts_config *cfg,
                                             piper_streaming_tts_engine **out,
                                             char *err, size_t errlen) {
	if (err != NULL && errlen > 0) err[0] = '\0';
	int rc = piper_streaming_tts_engine_new(cfg, out);
	if (rc != PIPER_STREAMING_TTS_OK) piper_streaming_copy_last_error(err, errlen);
	return rc;
}

static int piper_streaming_pcm_callback_bridge(const int16_t *samples, size_t count,
                                               uint32_t rate, void *userdata) {
	return goPiperStreamingPCM((uintptr_t)userdata, (void *)samples, count, rate);
}

static int piper_streaming_stream_new_bridge(const piper_streaming_tts_engine *engine,
                                             const piper_streaming_tts_params *params,
                                             piper_streaming_tts_stream **out,
                                             char *err, size_t errlen) {
	if (err != NULL && errlen > 0) err[0] = '\0';
	int rc = piper_streaming_tts_stream_new(engine, params, out);
	if (rc != PIPER_STREAMING_TTS_OK) piper_streaming_copy_last_error(err, errlen);
	return rc;
}

static int piper_streaming_stream_synth_bridge(piper_streaming_tts_stream *stream,
                                               const char *text, uintptr_t handle,
                                               char *err, size_t errlen) {
	if (err != NULL && errlen > 0) err[0] = '\0';
	int rc = piper_streaming_tts_stream_synthesize(stream, text,
		piper_streaming_pcm_callback_bridge, (void *)handle);
	if (rc != PIPER_STREAMING_TTS_OK) piper_streaming_copy_last_error(err, errlen);
	return rc;
}
*/
import "C"

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"runtime/cgo"
	"strings"
	"sync"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// Native backend for piper-streaming (build tag piper_streaming_real, Linux,
// cgo). It links the engine repository's static library
// libpiper_streaming_tts.a through the stable C ABI in
// include/piper_streaming_tts.h. The wrapper owns model discovery, catalogue,
// LRU/preload, sanitizer, SSIP-wire parameter mapping, cold-load grace,
// hybrid streaming decode and cancellation; this file bridges config,
// catalogue JSON, params and PCM to the SDK Sink.

const (
	nativeErrBufSize = 512

	// ABI v1 result codes from piper_streaming_tts.h.
	nativeOK             = 0
	nativeErrInvalid     = -1
	nativeErrIO          = -2
	nativeErrSynth       = -3
	nativeErrCancelled   = -4
	nativeErrBusy        = -5
	nativeErrPanic       = -6
	nativeRequiredABIVer = 1
)

type nativeBackend struct {
	cfg    *parsedConfig
	logger *slog.Logger

	engine       *C.piper_streaming_tts_engine
	libVer       string
	resolvedDir  string
	cat          *catalog
	shutdownOnce sync.Once
}

func nativeErrorText(buf *[nativeErrBufSize]C.char, rc int) string {
	msg := C.GoString(&buf[0])
	if msg == "" {
		return fmt.Sprintf("engine returned error code %d with no error detail", rc)
	}
	return msg
}

func nativeStatusError(rc int, detail string) error {
	msg := detail
	if msg == "" {
		msg = fmt.Sprintf("engine returned error code %d with no error detail", rc)
	}
	if rc == nativeErrInvalid && strings.Contains(msg, "model not found:") {
		return fmt.Errorf("%w: %s", ErrModelNotFound, msg)
	}
	code := codes.Internal
	switch rc {
	case nativeErrInvalid:
		code = codes.InvalidArgument
	case nativeErrIO:
		code = codes.FailedPrecondition
	case nativeErrBusy:
		code = codes.FailedPrecondition
	case nativeErrCancelled:
		code = codes.Canceled
	}
	return status.Errorf(code, "piper-streaming: %s", msg)
}

func optCString(s string) *C.char {
	if s == "" {
		return nil
	}
	return C.CString(s)
}

func cGoString(p *C.char) string {
	if p == nil {
		return ""
	}
	return C.GoString(p)
}

func init() {
	defaultBackendCtor = func(cfg *parsedConfig, logger *slog.Logger) backend {
		return newNativeBackend(cfg, logger)
	}
}

func newNativeBackend(cfg *parsedConfig, logger *slog.Logger) *nativeBackend {
	if logger == nil {
		logger = slog.Default()
	}
	return &nativeBackend{cfg: cfg, logger: logger}
}

func (b *nativeBackend) freeEngine() {
	if b.engine != nil {
		C.piper_streaming_tts_engine_free(b.engine)
		b.engine = nil
	}
}

func (b *nativeBackend) init() error {
	if b.cfg == nil {
		return fmt.Errorf("%w: nil config", ErrPluginInit)
	}
	if abi := uint32(C.piper_streaming_tts_abi_version()); abi != nativeRequiredABIVer {
		return fmt.Errorf("%w: unsupported C ABI version %d (want %d)", ErrPluginInit, abi, nativeRequiredABIVer)
	}

	var cModels, cDefVoice, cDefLang, cLoad *C.char
	if cModels = optCString(b.cfg.modelsPath); cModels != nil {
		defer C.free(unsafe.Pointer(cModels))
	}
	if cDefVoice = optCString(b.cfg.defaultVoice); cDefVoice != nil {
		defer C.free(unsafe.Pointer(cDefVoice))
	}
	if cDefLang = optCString(b.cfg.defaultLanguage); cDefLang != nil {
		defer C.free(unsafe.Pointer(cDefLang))
	}
	if cLoad = optCString(b.cfg.load); cLoad != nil {
		defer C.free(unsafe.Pointer(cLoad))
	}

	var cPreload **C.char
	var preloadArr unsafe.Pointer
	var preloadVocals []*C.char
	if !b.cfg.preloadDefault {
		n := len(b.cfg.preloadVoices)
		allocN := n
		if allocN == 0 {
			allocN = 1 // non-NULL array with preload_count 0 = strictly lazy
		}
		preloadArr = C.calloc(C.size_t(allocN), C.size_t(unsafe.Sizeof(uintptr(0))))
		if preloadArr == nil {
			return fmt.Errorf("%w: out of memory allocating preload list", ErrPluginInit)
		}
		cPreload = (**C.char)(preloadArr)
		if n > 0 {
			arr := unsafe.Slice(cPreload, n)
			preloadVocals = make([]*C.char, n)
			for i, v := range b.cfg.preloadVoices {
				preloadVocals[i] = C.CString(v)
				arr[i] = preloadVocals[i]
			}
		}
		defer func() {
			for _, p := range preloadVocals {
				C.free(unsafe.Pointer(p))
			}
			C.free(preloadArr)
		}()
	}

	var ccfg C.piper_streaming_tts_config
	C.piper_streaming_tts_config_init(&ccfg)
	ccfg.models_path = cModels
	ccfg.default_voice = cDefVoice
	ccfg.default_language = cDefLang
	ccfg.num_threads = C.int32_t(b.cfg.numThreads)
	ccfg.load = cLoad
	ccfg.preload_voices = cPreload
	ccfg.preload_count = C.size_t(len(b.cfg.preloadVoices))

	var errbuf [nativeErrBufSize]C.char
	var eng *C.piper_streaming_tts_engine
	rc := C.piper_streaming_engine_new_bridge(&ccfg, &eng, &errbuf[0], C.size_t(len(errbuf)))
	if int(rc) != nativeOK || eng == nil {
		return fmt.Errorf("%w: %s", ErrPluginInit, nativeErrorText(&errbuf, int(rc)))
	}
	b.engine = eng

	b.libVer = cGoString(C.piper_streaming_tts_engine_library_version(eng))
	b.resolvedDir = cGoString(C.piper_streaming_tts_engine_models_path(eng))

	rawVoices := cGoString(C.piper_streaming_tts_engine_voices_json(eng))
	if rawVoices == "" {
		b.freeEngine()
		return fmt.Errorf("%w: wrapper returned an empty voice catalogue (models_path %q)", ErrPluginInit, b.resolvedDir)
	}
	cat, err := newCatalogFromWrapperJSON([]byte(rawVoices))
	if err != nil {
		b.freeEngine()
		return fmt.Errorf("%w: %v", ErrPluginInit, err)
	}
	if len(cat.listVoices("")) == 0 {
		b.freeEngine()
		return fmt.Errorf("%w: empty voice catalogue (models_path %q)", ErrPluginInit, b.resolvedDir)
	}
	if b.cfg.defaultVoice != "" && !cat.hasVoice(b.cfg.defaultVoice) {
		b.freeEngine()
		return fmt.Errorf("%w: default_voice %q not in catalogue from models_path %q",
			ErrPluginInit, b.cfg.defaultVoice, b.resolvedDir)
	}
	b.cat = cat
	return nil
}

func (b *nativeBackend) version() string {
	return b.libVer
}

func (b *nativeBackend) modelsDir() string {
	return b.resolvedDir
}

func (b *nativeBackend) catalog() *catalog {
	return b.cat
}

func nativeKindValue(k enginev1.UtteranceKind) C.uint32_t {
	switch k {
	case enginev1.UtteranceKind_UTTERANCE_KIND_CHAR:
		return 1 // PIPER_STREAMING_TTS_KIND_CHAR
	case enginev1.UtteranceKind_UTTERANCE_KIND_KEY:
		return 2 // PIPER_STREAMING_TTS_KIND_KEY
	case enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON:
		return 3 // PIPER_STREAMING_TTS_KIND_SOUND_ICON
	default:
		return 0 // PIPER_STREAMING_TTS_KIND_TEXT
	}
}

const (
	// nativeCallbackMaxSamples is a sanity bound on the per-callback sample
	// count (about 13 hours at 22.05 kHz). Converting in chunks below keeps
	// memory bounded for long utterances without rejecting them.
	nativeCallbackMaxSamples   = 1 << 30
	nativeCallbackChunkSamples = 32 << 10
)

type nativeCallState struct {
	ctx        context.Context
	sink       enginesdk.Sink
	logger     *slog.Logger
	trace      *traceCtx
	firstPCM   bool
	firstWrite bool
	pcmBuf     []byte
	err        error
}

//export goPiperStreamingPCM
func goPiperStreamingPCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 1
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("piper-streaming PCM callback panic: %v", recovered)
			}
		}
	}()
	if count == 0 {
		return 0
	}
	value := cgo.Handle(handle).Value()
	var ok bool
	state, ok = value.(*nativeCallState)
	if !ok || state == nil || state.sink == nil {
		return 1
	}
	if state.err != nil {
		return 1
	}
	if samples == nil || uint64(count) > nativeCallbackMaxSamples || rate == 0 {
		if state.err == nil {
			state.err = fmt.Errorf("piper-streaming: invalid PCM callback args (samples_nil=%v count=%d rate=%d)",
				samples == nil, uint64(count), uint32(rate))
		}
		return 1
	}
	total := int(count)
	src := unsafe.Slice((*int16)(samples), total)
	if !state.firstPCM && state.trace != nil {
		state.firstPCM = true
		state.trace.stageBytes(state.logger, "first_pcm_callback", total*2)
	}
	for offset := 0; offset < total; offset += nativeCallbackChunkSamples {
		end := offset + nativeCallbackChunkSamples
		if end > total {
			end = total
		}
		chunk := src[offset:end]
		need := len(chunk) * 2
		if cap(state.pcmBuf) < need {
			state.pcmBuf = make([]byte, need)
		} else {
			state.pcmBuf = state.pcmBuf[:need]
		}
		for i, sample := range chunk {
			binary.LittleEndian.PutUint16(state.pcmBuf[2*i:], uint16(sample))
		}
		if err := state.sink.WritePCM(state.pcmBuf, uint32(rate), 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			state.err = err
			return 1
		}
		if !state.firstWrite && state.trace != nil {
			state.firstWrite = true
			state.trace.stageBytes(state.logger, "first_write_pcm", len(state.pcmBuf))
		}
	}
	return 0
}

func (b *nativeBackend) synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if sink == nil {
		return errors.New("piper-streaming: nil PCM sink")
	}
	if b.engine == nil {
		return ErrClosed
	}
	if req == nil {
		req = &enginev1.SynthRequest{}
	}

	cVoice := C.CString(req.GetVoice())
	defer C.free(unsafe.Pointer(cVoice))
	cLanguage := C.CString(req.GetLanguage())
	defer C.free(unsafe.Pointer(cLanguage))
	cPunct := optCString(req.GetPunctuation())
	if cPunct != nil {
		defer C.free(unsafe.Pointer(cPunct))
	}
	cCapLet := optCString(req.GetCapLetRecogn())
	if cCapLet != nil {
		defer C.free(unsafe.Pointer(cCapLet))
	}
	cVoiceType := optCString(req.GetVoiceType())
	if cVoiceType != nil {
		defer C.free(unsafe.Pointer(cVoiceType))
	}

	var params C.piper_streaming_tts_params
	C.piper_streaming_tts_params_init(&params)
	params.voice = cVoice
	params.language = cLanguage
	params.wire_rate = C.int32_t(req.GetRate())
	params.wire_pitch = C.int32_t(req.GetPitch())
	params.wire_volume = C.int32_t(req.GetVolume())
	params.utterance_kind = nativeKindValue(req.GetKind())
	if req.GetSsml() {
		params.ssml = 1
	}
	params.punctuation_token = cPunct
	params.cap_let_recogn_token = cCapLet
	params.wire_pitch_range = C.int32_t(req.GetPitchRange())
	params.voice_type_token = cVoiceType
	if req.GetSpelling() {
		params.spelling = 1
	}

	state := &nativeCallState{ctx: ctx, sink: sink, logger: b.logger, trace: tr}
	handle := cgo.NewHandle(state)
	defer handle.Delete()

	var errbuf [nativeErrBufSize]C.char
	var stream *C.piper_streaming_tts_stream
	rc := C.piper_streaming_stream_new_bridge(b.engine, &params, &stream,
		&errbuf[0], C.size_t(len(errbuf)))
	if int(rc) != nativeOK || stream == nil {
		return nativeStatusError(int(rc), nativeErrorText(&errbuf, int(rc)))
	}

	// Cancel the native stream promptly when the context is cancelled (host
	// STOP/CANCEL or client disconnect). The wrapper applies the cold-load
	// grace/supersession rules itself. The watcher must finish before the
	// stream handle is freed.
	done := make(chan struct{})
	var watcher sync.WaitGroup
	watcher.Add(1)
	go func() {
		defer watcher.Done()
		select {
		case <-ctx.Done():
			C.piper_streaming_tts_stream_cancel(stream)
		case <-done:
		}
	}()

	tr.stage(b.logger, "generate_start")
	cText := C.CString(req.GetText())
	rc = C.piper_streaming_stream_synth_bridge(stream, cText, C.uintptr_t(handle),
		&errbuf[0], C.size_t(len(errbuf)))
	C.free(unsafe.Pointer(cText))
	close(done)
	watcher.Wait()
	C.piper_streaming_tts_stream_free(stream)

	if state.err != nil {
		return state.err
	}
	switch int(rc) {
	case nativeOK:
		return nil
	case nativeErrCancelled:
		detail := nativeErrorText(&errbuf, int(rc))
		if strings.Contains(detail, "superseded") {
			return ErrSuperseded
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	default:
		return nativeStatusError(int(rc), nativeErrorText(&errbuf, int(rc)))
	}
}

func (b *nativeBackend) shutdown(context.Context) error {
	b.shutdownOnce.Do(func() {
		b.freeEngine()
	})
	return nil
}
