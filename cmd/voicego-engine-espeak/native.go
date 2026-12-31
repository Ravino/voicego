//go:build linux && espeak_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef ESPEAK_TTS_ABI_REQUIRED
#define ESPEAK_TTS_ABI_REQUIRED 1u
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <espeak_tts.h>

_Static_assert(ESPEAK_TTS_ABI_VERSION == ESPEAK_TTS_ABI_REQUIRED,
    "espeak_tts.h ABI version does not match this plugin");

extern int goEspeakPCM(uintptr_t handle, void *samples, size_t count, uint32_t rate);
extern void goEspeakMark(uintptr_t handle, void *name, uint64_t offset);

static void espeak_copy_last_error(char *err, size_t errlen) {
	if (err == NULL || errlen == 0) return;
	const char *msg = espeak_tts_last_error();
	if (msg == NULL) msg = "";
	size_t n = strlen(msg);
	if (n >= errlen) n = errlen - 1;
	memcpy(err, msg, n);
	err[n] = '\0';
}

static int espeak_engine_new_bridge(const espeak_tts_config *cfg, espeak_tts_engine **out,
                                    char *err, size_t errlen) {
	if (err != NULL && errlen > 0) err[0] = '\0';
	int rc = espeak_tts_engine_new(cfg, out);
	if (rc != ESPEAK_TTS_OK) espeak_copy_last_error(err, errlen);
	return rc;
}

static int espeak_pcm_callback_bridge(const int16_t *samples, size_t count, uint32_t rate,
                                      void *userdata) {
	return goEspeakPCM((uintptr_t)userdata, (void *)samples, count, rate);
}

static void espeak_mark_callback_bridge(const char *name, uint64_t offset, void *userdata) {
	goEspeakMark((uintptr_t)userdata, (void *)name, offset);
}

static int espeak_stream_new_bridge(const espeak_tts_engine *engine,
                                    const espeak_tts_params *params,
                                    uintptr_t mark_handle, espeak_tts_stream **out,
                                    char *err, size_t errlen) {
	if (err != NULL && errlen > 0) err[0] = '\0';
	if (params == NULL) {
		int rc = espeak_tts_stream_new(engine, params, out);
		if (rc != ESPEAK_TTS_OK) espeak_copy_last_error(err, errlen);
		return rc;
	}
	espeak_tts_params p = *params;
	p.mark_callback = espeak_mark_callback_bridge;
	p.mark_userdata = (void *)mark_handle;
	int rc = espeak_tts_stream_new(engine, &p, out);
	if (rc != ESPEAK_TTS_OK) espeak_copy_last_error(err, errlen);
	return rc;
}

static int espeak_stream_synth_bridge(espeak_tts_stream *stream, const char *text,
                                      uintptr_t handle, char *err, size_t errlen) {
	if (err != NULL && errlen > 0) err[0] = '\0';
	int rc = espeak_tts_stream_synthesize(stream, text, espeak_pcm_callback_bridge,
	                                      (void *)handle);
	if (rc != ESPEAK_TTS_OK) espeak_copy_last_error(err, errlen);
	return rc;
}
*/
import "C"

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime/cgo"
	"sync"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// Native backend for the classic espeak engine (build tag espeak_real, Linux,
// cgo). It links the engine repository's static library libespeak_tts.a through
// the stable C ABI in include/espeak_tts.h. The wrapper owns voice resolution,
// SSIP parameter mapping, SSML/prosody/markup rewriting, the per-utterance
// ringbuffer and cancellation; this file only bridges config/params, PCM and
// index marks to the SDK Sink.

const (
	nativeErrBufSize = 512

	// ABI v1 result codes from espeak_tts.h.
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
	engine       *C.espeak_tts_engine
	libVer       string
	sampleRate   uint32
	catalog      *catalog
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
	code := codes.Internal
	switch rc {
	case nativeErrInvalid:
		code = codes.InvalidArgument
	case nativeErrBusy:
		code = codes.FailedPrecondition
	case nativeErrCancelled:
		code = codes.Canceled
	}
	return status.Errorf(code, "espeak: %s", msg)
}

func optCString(s string) *C.char {
	if s == "" {
		return nil
	}
	return C.CString(s)
}

func newNativeBackend(cfg *parsedConfig) (*nativeBackend, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", ErrEspeakInit)
	}
	if abi := uint32(C.espeak_tts_abi_version()); abi != nativeRequiredABIVer {
		return nil, fmt.Errorf("%w: unsupported C ABI version %d (want %d)", ErrEspeakInit, abi, nativeRequiredABIVer)
	}

	var cPath, cIcons, cDefVoice, cDefLang *C.char
	if cPath = optCString(cfg.voiceDataPath); cPath != nil {
		defer C.free(unsafe.Pointer(cPath))
	}
	if cIcons = optCString(cfg.soundIconsDir); cIcons != nil {
		defer C.free(unsafe.Pointer(cIcons))
	}
	if cDefVoice = optCString(cfg.defaultVoice); cDefVoice != nil {
		defer C.free(unsafe.Pointer(cDefVoice))
	}
	if cDefLang = optCString(cfg.defaultLanguage); cDefLang != nil {
		defer C.free(unsafe.Pointer(cDefLang))
	}

	var ccfg C.espeak_tts_config
	C.espeak_tts_config_init(&ccfg)
	ccfg.voice_data_path = cPath
	ccfg.sound_icons_dir = cIcons
	ccfg.default_voice = cDefVoice
	ccfg.default_language = cDefLang
	ccfg.buflen_ms = C.int32_t(cfg.buflenMS)
	ccfg.word_gap = C.int32_t(cfg.wordGap)
	ccfg.punctuation = C.int32_t(cfg.punctuation)
	ccfg.capitals = C.int32_t(cfg.capitals)
	ccfg.capital_pitch_rise = C.int32_t(cfg.capitalPitchRise)
	ccfg.pitch_range_baseline = C.int32_t(cfg.pitchRangeBaseline)
	ccfg.rate_min = C.int32_t(cfg.rateAxis.min)
	ccfg.rate_normal = C.int32_t(cfg.rateAxis.normal)
	ccfg.rate_max = C.int32_t(cfg.rateAxis.max)

	var errbuf [nativeErrBufSize]C.char
	var eng *C.espeak_tts_engine
	rc := C.espeak_engine_new_bridge(&ccfg, &eng, &errbuf[0], C.size_t(len(errbuf)))
	if int(rc) != nativeOK || eng == nil {
		return nil, fmt.Errorf("%w: %s", ErrEspeakInit, nativeErrorText(&errbuf, int(rc)))
	}

	b := &nativeBackend{engine: eng}
	if v := C.GoString(C.espeak_tts_engine_library_version(eng)); v != "" {
		b.libVer = v
	}
	b.sampleRate = uint32(C.espeak_tts_engine_sample_rate(eng))
	if b.sampleRate == 0 {
		C.espeak_tts_engine_free(eng)
		return nil, fmt.Errorf("%w: engine reported non-positive sample rate", ErrEspeakInit)
	}

	count := uint32(C.espeak_tts_engine_voice_count(eng))
	infos := make([]voiceInfo, 0, count)
	for i := uint32(0); i < count; i++ {
		infos = append(infos, voiceInfo{
			Name:     C.GoString(C.espeak_tts_engine_voice_name(eng, C.uint32_t(i))),
			Language: C.GoString(C.espeak_tts_engine_voice_language(eng, C.uint32_t(i))),
			Variant:  C.GoString(C.espeak_tts_engine_voice_variant(eng, C.uint32_t(i))),
			Gender:   C.GoString(C.espeak_tts_engine_voice_gender(eng, C.uint32_t(i))),
		})
	}
	b.catalog = newCatalog(infos, b.sampleRate)
	return b, nil
}

func nativeKindValue(k enginev1.UtteranceKind) C.uint32_t {
	switch k {
	case enginev1.UtteranceKind_UTTERANCE_KIND_CHAR:
		return 1
	case enginev1.UtteranceKind_UTTERANCE_KIND_KEY:
		return 2
	case enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON:
		return 3
	default:
		return 0
	}
}

type nativeCallState struct {
	ctx    context.Context
	sink   enginesdk.Sink
	pcmBuf []byte
	err    error
}

//export goEspeakPCM
func goEspeakPCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t, rate C.uint32_t) (rc C.int) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 1
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("espeak PCM callback panic: %v", recovered)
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
	if err := state.sink.WritePCM(state.pcmBuf, uint32(rate), 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
		state.err = err
		return 1
	}
	return 0
}

//export goEspeakMark
func goEspeakMark(handle C.uintptr_t, name unsafe.Pointer, _ C.uint64_t) {
	var state *nativeCallState
	defer func() {
		if recovered := recover(); recovered != nil && state != nil && state.err == nil {
			state.err = fmt.Errorf("espeak mark callback panic: %v", recovered)
		}
	}()
	value := cgo.Handle(handle).Value()
	var ok bool
	state, ok = value.(*nativeCallState)
	if !ok || state == nil || state.sink == nil || state.ctx == nil {
		return
	}
	if state.err != nil || state.ctx.Err() != nil || name == nil {
		return
	}
	if err := state.sink.Mark(C.GoString((*C.char)(name))); err != nil {
		state.err = err
	}
}

func (b *nativeBackend) synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if sink == nil {
		return errors.New("espeak: nil PCM sink")
	}
	if b.engine == nil {
		return errors.New("espeak backend is shut down")
	}
	if req == nil {
		req = &enginev1.SynthRequest{}
	}

	cVoice := C.CString(req.GetVoice())
	defer C.free(unsafe.Pointer(cVoice))
	cLanguage := C.CString(req.GetLanguage())
	defer C.free(unsafe.Pointer(cLanguage))
	cVoiceType := C.CString(req.GetVoiceType())
	defer C.free(unsafe.Pointer(cVoiceType))
	// Non-NULL token pointers select token mode; "" means "config default".
	cPunct := C.CString(req.GetPunctuation())
	defer C.free(unsafe.Pointer(cPunct))
	cCap := C.CString(req.GetCapLetRecogn())
	defer C.free(unsafe.Pointer(cCap))

	var params C.espeak_tts_params
	C.espeak_tts_params_init(&params)
	params.voice = cVoice
	params.language = cLanguage
	params.voice_type = cVoiceType
	params.wire_rate = C.int32_t(req.GetRate())
	params.wire_pitch = C.int32_t(req.GetPitch())
	params.wire_pitch_range = C.int32_t(req.GetPitchRange())
	params.wire_volume = C.int32_t(req.GetVolume())
	params.punctuation_token = cPunct
	params.capitals_token = cCap
	params.word_gap = -1
	params.ssml = boolToU32(req.GetSsml())
	params.spelling = boolToU32(req.GetSpelling())
	params.utterance_kind = nativeKindValue(req.GetKind())

	state := &nativeCallState{ctx: ctx, sink: sink}
	handle := cgo.NewHandle(state)
	defer handle.Delete()

	var errbuf [nativeErrBufSize]C.char
	var stream *C.espeak_tts_stream
	rc := C.espeak_stream_new_bridge(b.engine, &params, C.uintptr_t(handle), &stream,
		&errbuf[0], C.size_t(len(errbuf)))
	if int(rc) != nativeOK || stream == nil {
		return nativeStatusError(int(rc), nativeErrorText(&errbuf, int(rc)))
	}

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
			C.espeak_tts_stream_cancel(stream)
		case <-done:
		}
	}()

	cText := C.CString(req.GetText())
	rc = C.espeak_stream_synth_bridge(stream, cText, C.uintptr_t(handle),
		&errbuf[0], C.size_t(len(errbuf)))
	C.free(unsafe.Pointer(cText))
	close(done)
	watcher.Wait()
	C.espeak_tts_stream_free(stream)

	if state.err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return state.err
	}
	switch int(rc) {
	case nativeOK:
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	case nativeErrCancelled:
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	default:
		return nativeStatusError(int(rc), nativeErrorText(&errbuf, int(rc)))
	}
}

func boolToU32(v bool) C.uint32_t {
	if v {
		return 1
	}
	return 0
}

func (b *nativeBackend) shutdown(context.Context) error {
	b.shutdownOnce.Do(func() {
		if b.engine != nil {
			C.espeak_tts_engine_free(b.engine)
			b.engine = nil
		}
	})
	return nil
}
