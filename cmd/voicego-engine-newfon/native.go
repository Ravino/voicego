//go:build linux && newfon_real && cgo

package main

/*
// Include path and static library come from CGO_CFLAGS/CGO_LDFLAGS (set by
// build_native.sh and build_bundle.py); no in-tree or absolute paths live here.
#cgo linux LDFLAGS: -lpthread -ldl -lm
#undef NEWFON_TTS_ABI_REQUIRED
#define NEWFON_TTS_ABI_REQUIRED 1
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <newfon_tts.h>

_Static_assert(NEWFON_TTS_ABI_VERSION == NEWFON_TTS_ABI_REQUIRED,
    "newfon_tts.h ABI version does not match this plugin");

extern int goNewfonPCM(uintptr_t handle, int16_t *samples, size_t count, uint32_t rate);

static void newfon_copy_error(char *err, size_t errlen) {
	if (err == NULL || errlen == 0) {
		return;
	}
	const char *msg = newfon_tts_last_error();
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

static int newfon_pcm_bridge(const int16_t *samples, size_t count, uint32_t rate, void *userdata) {
	return goNewfonPCM((uintptr_t)userdata, (int16_t *)samples, count, rate);
}

static int newfon_engine_new_bridge(const newfon_tts_config *config, newfon_tts_engine **out, char *err, size_t errlen) {
	int rc = newfon_tts_engine_new(config, out);
	if (rc != NEWFON_TTS_OK) {
		newfon_copy_error(err, errlen);
	}
	return rc;
}

static int newfon_stream_new_bridge(const newfon_tts_engine *engine, const newfon_tts_params *params, newfon_tts_stream **out, char *err, size_t errlen) {
	int rc = newfon_tts_stream_new(engine, params, out);
	if (rc != NEWFON_TTS_OK) {
		newfon_copy_error(err, errlen);
	}
	return rc;
}

static int newfon_stream_synthesize_bridge(newfon_tts_stream *stream, const char *text, uintptr_t handle, char *err, size_t errlen) {
	int rc = newfon_tts_stream_synthesize(stream, text, newfon_pcm_bridge, (void *)handle);
	if (rc != NEWFON_TTS_OK && rc != NEWFON_TTS_ERR_CANCELLED) {
		newfon_copy_error(err, errlen);
	}
	return rc;
}

static int newfon_encode_segments_bridge(const newfon_tts_engine *engine, const char *text, const newfon_tts_params *params, char **out_json, char *err, size_t errlen) {
	int rc = newfon_tts_engine_encode_segments(engine, text, params, out_json);
	if (rc != NEWFON_TTS_OK) {
		newfon_copy_error(err, errlen);
	}
	return rc;
}

static int newfon_set_characters_bridge(newfon_tts_engine *engine, char **keys, char **vals, size_t count, char *err, size_t errlen) {
	int rc = newfon_tts_engine_set_characters(engine, (const char *const *)keys, (const char *const *)vals, count);
	if (rc != NEWFON_TTS_OK) {
		newfon_copy_error(err, errlen);
	}
	return rc;
}

static int newfon_set_single_characters_bridge(newfon_tts_engine *engine, char **keys, char **vals, size_t count, char *err, size_t errlen) {
	int rc = newfon_tts_engine_set_single_characters(engine, (const char *const *)keys, (const char *const *)vals, count);
	if (rc != NEWFON_TTS_OK) {
		newfon_copy_error(err, errlen);
	}
	return rc;
}

static int newfon_set_dictionary_bridge(newfon_tts_engine *engine, char **keys, char **vals, size_t count, char *err, size_t errlen) {
	int rc = newfon_tts_engine_set_dictionary(engine, (const char *const *)keys, (const char *const *)vals, count);
	if (rc != NEWFON_TTS_OK) {
		newfon_copy_error(err, errlen);
	}
	return rc;
}
*/
import "C"

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime/cgo"
	"sort"
	"sync"
	"unsafe"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

const (
	newfonNativeErrBufSize = 512
	newfonRequiredABI      = 1
)

// nativeCallState is carried through the C PCM callback as a cgo handle.
// Callbacks execute synchronously on the synthesis thread; the fields are
// read again only after the C call returns, so no lock is required.
type nativeCallState struct {
	ctx   context.Context
	sink  enginesdk.Sink
	rate  uint32
	pcm   []byte
	err   error
	calls int
}

func newfonErrorText(buf *[newfonNativeErrBufSize]C.char, rc C.int) string {
	msg := C.GoString(&buf[0])
	if msg == "" {
		return fmt.Sprintf("engine returned error code %d with no error detail", int(rc))
	}
	return msg
}

func newfonNativeABIVersion() uint32 { return uint32(C.newfon_tts_abi_version()) }
func newfonNativeVersion() string    { return C.GoString(C.newfon_tts_version()) }
func newfonNativeCoreVersion() string {
	return C.GoString(C.newfon_tts_core_version())
}

func newfonNativeVoiceNames() []string {
	n := int(C.newfon_tts_voice_count())
	names := make([]string, 0, n)
	for i := 0; i < n; i++ {
		name := C.newfon_tts_voice_name(C.uint32_t(i))
		if name != nil {
			names = append(names, C.GoString(name))
		}
	}
	return names
}

// nativeBackend owns the single C engine handle shared by all streams.
type nativeBackend struct {
	cfg     config
	eng     *C.newfon_tts_engine
	libVer  string
	initErr error

	shutdownOnce sync.Once
	shutdownErr  error
}

func newNativeBackend(cfg config) *nativeBackend {
	b := &nativeBackend{
		cfg:    cfg,
		libVer: newfonNativeCoreVersion(),
	}
	if b.libVer == "" {
		b.libVer = "Newfon_core unknown"
	}
	if abi := newfonNativeABIVersion(); abi != newfonRequiredABI {
		b.initErr = fmt.Errorf("newfon: unsupported C ABI version %d (want %d)", abi, newfonRequiredABI)
		return b
	}
	var ccfg C.newfon_tts_config
	C.newfon_tts_config_init(&ccfg)
	if cfg.UseRulex {
		ccfg.use_rulex = 1
	}
	var cDataPath, cDict *C.char
	if cfg.DataPath != "" {
		cDataPath = C.CString(cfg.DataPath)
		defer C.free(unsafe.Pointer(cDataPath))
		ccfg.data_path = cDataPath
	}
	if explicit := normalizeRulexDictionary(cfg.RulexDictionary); explicit != "" {
		cDict = C.CString(explicit)
		defer C.free(unsafe.Pointer(cDict))
		ccfg.rulex_dictionary = cDict
	}
	var out *C.newfon_tts_engine
	var errbuf [newfonNativeErrBufSize]C.char
	rc := C.newfon_engine_new_bridge(&ccfg, &out, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.NEWFON_TTS_OK {
		b.initErr = errors.New(newfonErrorText(&errbuf, rc))
		return b
	}
	b.eng = out
	if err := b.applyTables(cfg); err != nil {
		b.initErr = err
		C.newfon_tts_engine_free(b.eng)
		b.eng = nil
		return b
	}
	if cfg.UseRulex && C.newfon_tts_engine_rulex_available(b.eng) == 0 {
		fmt.Fprintf(os.Stderr, "voicego-engine-newfon: Rulex disabled (no readable dictionary at %s)\n", cfg.rulexDictionaryPath())
	}
	return b
}

func (b *nativeBackend) applyTables(cfg config) error {
	if err := setTable(b.eng, cfg.Characters, "characters"); err != nil {
		return err
	}
	if err := setTable(b.eng, cfg.SingleCharacters, "single_characters"); err != nil {
		return err
	}
	if err := setTable(b.eng, cfg.Dictionary, "dictionary"); err != nil {
		return err
	}
	return nil
}

func setTable(engine *C.newfon_tts_engine, table map[string]string, name string) error {
	if len(table) == 0 {
		return nil
	}
	keys := make([]string, 0, len(table))
	for key := range table {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	cKeys := make([]*C.char, len(keys))
	cVals := make([]*C.char, len(keys))
	for i, key := range keys {
		cKeys[i] = C.CString(key)
		cVals[i] = C.CString(table[key])
	}
	defer func() {
		for i := range cKeys {
			C.free(unsafe.Pointer(cKeys[i]))
			C.free(unsafe.Pointer(cVals[i]))
		}
	}()
	var errbuf [newfonNativeErrBufSize]C.char
	var rc C.int
	switch name {
	case "characters":
		rc = C.newfon_set_characters_bridge(engine, &cKeys[0], &cVals[0], C.size_t(len(keys)), &errbuf[0], C.size_t(len(errbuf)))
	case "single_characters":
		rc = C.newfon_set_single_characters_bridge(engine, &cKeys[0], &cVals[0], C.size_t(len(keys)), &errbuf[0], C.size_t(len(errbuf)))
	case "dictionary":
		rc = C.newfon_set_dictionary_bridge(engine, &cKeys[0], &cVals[0], C.size_t(len(keys)), &errbuf[0], C.size_t(len(errbuf)))
	default:
		return fmt.Errorf("newfon: unknown table %q", name)
	}
	if rc != C.NEWFON_TTS_OK {
		return fmt.Errorf("newfon: %s table: %s", name, newfonErrorText(&errbuf, rc))
	}
	return nil
}

func (b *nativeBackend) libraryVersion() string { return b.libVer }
func (b *nativeBackend) reentrant() bool        { return true }

func (b *nativeBackend) rulexAvailable() bool {
	if b == nil || b.eng == nil {
		return false
	}
	return C.newfon_tts_engine_rulex_available(b.eng) != 0
}

func newfonParams(cfg config, voice int, req *enginev1.SynthRequest) C.newfon_tts_params {
	var p C.newfon_tts_params
	C.newfon_tts_params_init(&p)
	p.sample_rate = C.uint32_t(cfg.outputRate())
	p.rate = C.int32_t(cfg.Rate)
	p.pitch = C.int32_t(cfg.Pitch)
	p.inflection = C.int32_t(cfg.Inflection)
	p.acceleration = C.int32_t(cfg.Acceleration)
	p.interclause_pause = C.int32_t(cfg.InterclausePause)
	p.zero_count_min = C.int32_t(cfg.ZeroCountMin)
	if req != nil {
		p.wire_rate = C.int32_t(req.GetRate())
		p.wire_pitch = C.int32_t(req.GetPitch())
		p.wire_pitch_range = C.int32_t(req.GetPitchRange())
		p.volume = C.int32_t(req.GetVolume())
		if req.GetSpelling() || req.GetKind() == enginev1.UtteranceKind_UTTERANCE_KIND_CHAR {
			p.spelling = 1
		}
	}
	var flags C.uint32_t
	if cfg.LegacyRateAlgorithm {
		flags |= C.NEWFON_TTS_FLAG_LEGACY_RATE_ALGORITHM
	}
	if cfg.DecimalPoint {
		flags |= C.NEWFON_TTS_FLAG_DECIMAL_POINT
	}
	if cfg.DecimalComma {
		flags |= C.NEWFON_TTS_FLAG_DECIMAL_COMMA
	}
	p.flags = flags
	return p
}

func (b *nativeBackend) synthesize(ctx context.Context, cfg config, voice int, text string, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if b == nil || b.initErr != nil {
		if b != nil && b.initErr != nil {
			return b.initErr
		}
		return errors.New("newfon: native backend is not initialized")
	}
	if b.eng == nil {
		return errors.New("newfon: native engine is closed")
	}
	if sink == nil {
		return errors.New("newfon: nil PCM sink")
	}
	if req == nil {
		req = &enginev1.SynthRequest{}
	}
	for req.GetRate() < -100 || req.GetRate() > 100 ||
		req.GetPitch() < -100 || req.GetPitch() > 100 ||
		req.GetPitchRange() < -100 || req.GetPitchRange() > 100 ||
		req.GetVolume() < -100 || req.GetVolume() > 100 {
		// The C ABI clamps wire controls; mirror that clamp for clarity.
		req = clampSynthRequest(req)
		break
	}

	cText := C.CString(text)
	defer C.free(unsafe.Pointer(cText))
	cVoice := C.CString(voices[voice].name)
	defer C.free(unsafe.Pointer(cVoice))
	params := newfonParams(cfg, voice, req)
	params.voice = cVoice

	var stream *C.newfon_tts_stream
	var errbuf [newfonNativeErrBufSize]C.char
	rc := C.newfon_stream_new_bridge(b.eng, &params, &stream, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.NEWFON_TTS_OK {
		return errors.New(newfonErrorText(&errbuf, rc))
	}
	defer C.newfon_tts_stream_free(stream)

	state := &nativeCallState{ctx: ctx, sink: sink, rate: cfg.outputRate()}
	handle := cgo.NewHandle(state)
	defer handle.Delete()

	stop := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			C.newfon_tts_stream_cancel(stream)
		case <-stop:
		}
	}()

	rc = C.newfon_stream_synthesize_bridge(stream, cText, C.uintptr_t(handle), &errbuf[0], C.size_t(len(errbuf)))
	close(stop)
	<-watcherDone

	if state.err != nil {
		return state.err
	}
	if rc == C.NEWFON_TTS_ERR_CANCELLED {
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	}
	if rc != C.NEWFON_TTS_OK {
		return errors.New(newfonErrorText(&errbuf, rc))
	}
	return ctx.Err()
}

func clampSynthRequest(req *enginev1.SynthRequest) *enginev1.SynthRequest {
	clamp := func(v int32) int32 {
		if v < -100 {
			return -100
		}
		if v > 100 {
			return 100
		}
		return v
	}
	return &enginev1.SynthRequest{
		Text:         req.GetText(),
		Voice:        req.GetVoice(),
		Language:     req.GetLanguage(),
		Rate:         clamp(req.GetRate()),
		Pitch:        clamp(req.GetPitch()),
		Volume:       clamp(req.GetVolume()),
		Ssml:         req.GetSsml(),
		UtteranceId:  req.GetUtteranceId(),
		Punctuation:  req.GetPunctuation(),
		Spelling:     req.GetSpelling(),
		PitchRange:   clamp(req.GetPitchRange()),
		CapLetRecogn: req.GetCapLetRecogn(),
		VoiceType:    req.GetVoiceType(),
		Kind:         req.GetKind(),
	}
}

//export goNewfonPCM
func goNewfonPCM(handle C.uintptr_t, samples *C.int16_t, count C.size_t, rate C.uint32_t) (rc C.int) {
	state := (*nativeCallState)(nil)
	defer func() {
		if recovered := recover(); recovered != nil {
			rc = 1
			if state != nil && state.err == nil {
				state.err = fmt.Errorf("newfon PCM callback panic: %v", recovered)
			}
		}
	}()
	if count == 0 {
		return 0
	}
	if samples == nil {
		return 1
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
	if err := state.ctx.Err(); err != nil {
		state.err = err
		return 1
	}
	n := int(count)
	need := n * 2
	if cap(state.pcm) < need {
		state.pcm = make([]byte, need)
	} else {
		state.pcm = state.pcm[:need]
	}
	src := unsafe.Slice(samples, n)
	for i, sample := range src {
		binary.LittleEndian.PutUint16(state.pcm[2*i:], uint16(sample))
	}
	state.calls++
	if err := state.sink.WritePCM(state.pcm, uint32(rate), 1, pcmFormat); err != nil {
		state.err = err
		return 1
	}
	return 0
}

func (b *nativeBackend) encodeSegments(text string, cfg config, voice int, req *enginev1.SynthRequest) (string, error) {
	if b == nil || b.initErr != nil {
		if b != nil && b.initErr != nil {
			return "", b.initErr
		}
		return "", errors.New("newfon: native backend is not initialized")
	}
	if b.eng == nil {
		return "", errors.New("newfon: native engine is closed")
	}
	cText := C.CString(text)
	defer C.free(unsafe.Pointer(cText))
	cVoice := C.CString(voices[voice].name)
	defer C.free(unsafe.Pointer(cVoice))
	params := newfonParams(cfg, voice, req)
	params.voice = cVoice
	var cJSON *C.char
	var errbuf [newfonNativeErrBufSize]C.char
	rc := C.newfon_encode_segments_bridge(b.eng, cText, &params, &cJSON, &errbuf[0], C.size_t(len(errbuf)))
	if rc != C.NEWFON_TTS_OK {
		return "", errors.New(newfonErrorText(&errbuf, rc))
	}
	if cJSON == nil {
		return "", errors.New("newfon: empty encode_segments reply")
	}
	defer C.newfon_tts_string_free(cJSON)
	return C.GoString(cJSON), nil
}

func (b *nativeBackend) shutdown(context.Context) error {
	if b == nil {
		return nil
	}
	b.shutdownOnce.Do(func() {
		if b.eng != nil {
			C.newfon_tts_engine_free(b.eng)
			b.eng = nil
		}
	})
	return b.shutdownErr
}
