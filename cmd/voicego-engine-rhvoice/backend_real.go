//go:build rhvoice_real

// Real librhvoice backend, selected by the rhvoice_real build tag. Requires
// librhvoice-dev (Debian 13: librhvoice-dev + librhvoice-core10 +
// librhvoice-audio2 + librhvoice5) and at least one rhvoice-<lang> voice package
// providing the file-based data under data_path (default /usr/share/RHVoice).
//
// CGO justification: librhvoice is the only implementation of the RHVoice voice
// set; there is no pure-Go reimplementation. Its C API delivers int16 PCM
// through a per-engine play_speech callback (registered once at
// RHVoice_new_tts_engine), with per-message routing via user_data, and reports
// its synthesis rate via set_sample_rate — see callback.c. This binary links
// ONLY librhvoice (-lRHVoice), which exports no espeak_* symbols, so it never
// collides with the espeak-ng plugin.
package main

// #cgo rhvoice_real LDFLAGS: -lRHVoice
// #include <stdlib.h>
// #include <string.h>
// #include <RHVoice.h>
// #include "ringbuffer.h"
//
// // Declared in callback.c (compiled as a sibling .c TU under rhvoice_real).
// // These are the C callbacks registered in RHVoice_init_params; per-request
// // routing is via the message user_data.
// int voicego_rhvoice_set_sample_rate(int sample_rate, void *user_data);
// int voicego_rhvoice_play_speech(const short *samples, unsigned int count, void *user_data);
// int voicego_rhvoice_process_mark(const char *name, void *user_data);
//
// // voicego_rh_make_engine builds the init params with our C callbacks and
// // creates the RHVoice engine. data_path may be NULL to select the lib default.
// static RHVoice_tts_engine voicego_rh_make_engine(const char *data_path) {
//     RHVoice_init_params params;
//     memset(&params, 0, sizeof(params));
//     params.data_path = data_path;
//     params.config_path = NULL;
//     params.resource_paths = NULL;
//     params.callbacks.set_sample_rate = voicego_rhvoice_set_sample_rate;
//     params.callbacks.play_speech = voicego_rhvoice_play_speech;
//     params.callbacks.process_mark = voicego_rhvoice_process_mark;
//     // All other callbacks intentionally left NULL (memset 0) per the RHVoice
//     // API contract (set unused function pointers to 0).
//     params.options = 0;
//     return RHVoice_new_tts_engine(&params);
// }
//
// // voicego_rh_speak builds the per-message synth params, creates the message
// // with the ringbuffer ctx as user_data, speaks it (blocking), and deletes the
// // message. Returns 1 on success, 0 if the message could not be created.
// static int voicego_rh_speak(RHVoice_tts_engine eng, const char *text, size_t len,
//                             int ssml, const char *voice_profile,
//                             double rate, double pitch, double volume,
//                             int punctuation, int capitals,
//                             voicego_rhvoice_ctx *ctx) {
//     RHVoice_synth_params sp;
//     memset(&sp, 0, sizeof(sp));
//     sp.voice_profile = voice_profile; // may be NULL → RHVoice default
//     sp.absolute_rate = rate;
//     sp.absolute_pitch = pitch;
//     sp.absolute_volume = volume;
//     sp.relative_rate = 1;
//     sp.relative_pitch = 1;
//     sp.relative_volume = 1;
//     sp.punctuation_mode = (RHVoice_punctuation_mode)punctuation;
//     sp.punctuation_list = NULL;
//     sp.capitals_mode = (RHVoice_capitals_mode)capitals;
//     sp.flags = 0;
//     RHVoice_message_type mt = ssml ? RHVoice_message_ssml : RHVoice_message_text;
//     RHVoice_message msg = RHVoice_new_message(eng, text, (unsigned int)len,
//                                               mt, &sp, ctx);
//     if (msg == NULL) {
//         return 0;
//     }
//     RHVoice_speak(msg);
//     RHVoice_delete_message(msg);
//     return 1;
// }
import "C"

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

// realBackend drives librhvoice. The RHVoice engine is created once in init()
// and reused for every synth (RHVoice registers callbacks per engine, routes
// per-message via user_data). The serializer guarantees one synth at a time,
// matching our Reentrant=false stance.
type realBackend struct {
	logger *slog.Logger

	eng        C.RHVoice_tts_engine
	terminated atomic.Bool

	mu     sync.Mutex
	active *realHandle
}

func defaultBackend(logger *slog.Logger) backend {
	if logger == nil {
		logger = slog.Default()
	}
	return &realBackend{logger: logger}
}

func (b *realBackend) init(dataPath string) error {
	var cpath *C.char
	if dataPath != "" {
		cpath = C.CString(dataPath)
		defer C.free(unsafe.Pointer(cpath))
	}
	eng := C.voicego_rh_make_engine(cpath)
	if eng == nil {
		return fmt.Errorf("%w: RHVoice_new_tts_engine returned NULL (data_path=%q)",
			ErrRHVoiceInit, dataPath)
	}
	b.eng = eng
	return nil
}

func (b *realBackend) terminate() error {
	if !b.terminated.CompareAndSwap(false, true) {
		return nil
	}
	if b.eng != nil {
		C.RHVoice_delete_tts_engine(b.eng)
		b.eng = nil
	}
	return nil
}

// version returns the librhvoice version via RHVoice_get_version.
func (b *realBackend) version() string {
	cv := C.RHVoice_get_version()
	if cv == nil {
		return ""
	}
	return C.GoString(cv)
}

// listVoices enumerates RHVoice's voices via RHVoice_get_voices. RHVoice reports
// the WIRE language code, country, and gender per voice directly.
func (b *realBackend) listVoices(lang string) ([]voiceInfo, error) {
	if b.eng == nil {
		return nil, fmt.Errorf("%w: listVoices before init", ErrRHVoiceInit)
	}
	n := uint(C.RHVoice_get_number_of_voices(b.eng))
	if n == 0 {
		return nil, nil
	}
	base := C.RHVoice_get_voices(b.eng)
	if base == nil {
		return nil, nil
	}
	out := make([]voiceInfo, 0, n)
	stride := unsafe.Sizeof(C.RHVoice_voice_info{})
	for i := uint(0); i < n; i++ {
		vi := (*C.RHVoice_voice_info)(unsafe.Pointer(uintptr(unsafe.Pointer(base)) + uintptr(i)*stride))
		info := voiceInfo{
			Name:     goStr(vi.name),
			Language: goStr(vi.language),
			Country:  goStr(vi.country),
			Gender:   genderFromRHVoice(vi.gender),
		}
		if lang == "" || info.Language == lang {
			out = append(out, info)
		}
	}
	return out, nil
}

func goStr(c *C.char) string {
	if c == nil {
		return ""
	}
	return C.GoString(c)
}

func genderFromRHVoice(g C.RHVoice_voice_gender) string {
	switch g {
	case C.RHVoice_voice_gender_male:
		return "male"
	case C.RHVoice_voice_gender_female:
		return "female"
	}
	return ""
}

// realHandle is a synthHandle backed by the vendored C SPSC ringbuffer. The ctx
// + its backing byte array are C.malloc'd in synth() and C.free'd in release().
//
// WORKER-GOROUTINE MODEL: RHVoice_speak is a BLOCKING call that drives the
// play_speech callback synchronously on the calling thread. Our serializer hands
// the handle to the consumer only after synth() returns, so a fully synchronous
// RHVoice_speak on the serializer thread would fill the ringbuffer and the
// callback would block in voicego_rh_write_blocking before any consumer existed
// → deadlock. We therefore run RHVoice_speak on a dedicated, LockOSThread-pinned
// WORKER GOROUTINE spawned in synth(); synth() returns once the worker is
// running; synchronize() joins synthDone.
type realHandle struct {
	ctx     *C.voicego_rhvoice_ctx
	buf     unsafe.Pointer
	bufSize int

	synthDone chan struct{}
	speakOK   atomic.Bool
}

func (b *realBackend) synth(req synthRequest) (synthHandle, error) {
	if b.eng == nil {
		return nil, fmt.Errorf("%w: synth before init", ErrRHVoiceInit)
	}
	ctx := (*C.voicego_rhvoice_ctx)(C.malloc(C.size_t(unsafe.Sizeof(C.voicego_rhvoice_ctx{}))))
	if ctx == nil {
		return nil, errors.New("rhvoice: malloc(ctx) failed")
	}
	buf := C.malloc(C.size_t(defaultRingbufferCap))
	if buf == nil {
		C.free(unsafe.Pointer(ctx))
		return nil, errors.New("rhvoice: malloc(buf) failed")
	}
	C.voicego_rh_init(ctx, (*C.uchar)(buf), C.size_t(defaultRingbufferCap))

	h := &realHandle{
		ctx:       ctx,
		buf:       buf,
		bufSize:   defaultRingbufferCap,
		synthDone: make(chan struct{}),
	}

	b.mu.Lock()
	b.active = h
	b.mu.Unlock()

	cssml := C.int(0)
	if req.SSML {
		cssml = 1
	}

	// Worker goroutine — the RHVoice "synth thread". Owner: this synth() call.
	// Stop: RHVoice_speak returns (synthesis complete, or play_speech returned 0
	// because the ringbuffer cancel flag was set). Pinned via LockOSThread
	// because RHVoice keeps per-engine state and we keep its calls on stable
	// threads. Observation point: synthDone close. synchronize() joins it;
	// release() runs only after synchronize() returns, so ctx/buf stay live for
	// the worker's entire run.
	go func(text, voice string, rate, pitch, volume float64, punct, caps int) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(h.synthDone)
		defer C.voicego_rh_set_eos(ctx) // signal eos after RHVoice_speak returns

		ctext := C.CString(text)
		defer C.free(unsafe.Pointer(ctext))
		var cvoice *C.char
		if voice != "" {
			cvoice = C.CString(voice)
			defer C.free(unsafe.Pointer(cvoice))
		}
		ok := C.voicego_rh_speak(b.eng, ctext, C.size_t(len(text)), cssml, cvoice,
			C.double(rate), C.double(pitch), C.double(volume),
			C.int(punct), C.int(caps), ctx)
		h.speakOK.Store(ok != 0)
	}(req.Text, req.Voice, req.Rate, req.Pitch, req.Volume, req.Punctuation, req.Capitals)

	return h, nil
}

func (b *realBackend) synchronize() error {
	b.mu.Lock()
	h := b.active
	b.mu.Unlock()
	if h == nil {
		return nil
	}
	<-h.synthDone
	if !h.speakOK.Load() {
		// v2.0.3: RHVoice_new_message returns NULL when the voice profile does
		// not exist OR when the input text is unsynthesisable for this voice.
		// We can't distinguish from the C return. voicegod's catalog-aware
		// fallback (Bug #5/#6, internal/server/session.go enqueueSpeak) should
		// have caught the unknown-voice case before dispatch reached this
		// plugin; this residual path is the genuine-synth-failure case.
		return fmt.Errorf("%w: RHVoice_new_message returned NULL "+
			"(unknown voice or unsynthesisable input)", ErrRHVoiceSynth)
	}
	return nil
}

func (b *realBackend) cancel() error {
	// Cancel via the RINGBUFFER FLAG ONLY. play_speech acquire-loads the flag
	// each callback and returns 0 when it is set, so the blocking RHVoice_speak
	// unwinds promptly on the worker thread without any cross-thread RHVoice
	// mutation. release() then joins the worker before freeing memory.
	b.mu.Lock()
	h := b.active
	b.mu.Unlock()
	if h != nil && h.ctx != nil {
		C.voicego_rh_set_cancelled(h.ctx)
	}
	return nil
}

func (b *realBackend) release(h synthHandle) {
	rh, ok := h.(*realHandle)
	if !ok {
		return
	}
	b.mu.Lock()
	if b.active == rh {
		b.active = nil
	}
	b.mu.Unlock()
	// Set the cancel flag so the worker's callback breaks out of any backpressure
	// wait, then JOIN the worker before freeing ctx/buf (the worker dereferences
	// both for its entire run; freeing earlier is a use-after-free). On the
	// normal path synchronize() already joined synthDone, so this is
	// non-blocking.
	if rh.ctx != nil {
		C.voicego_rh_set_cancelled(rh.ctx)
	}
	if rh.synthDone != nil {
		<-rh.synthDone
	}
	if rh.buf != nil {
		C.free(rh.buf)
		rh.buf = nil
	}
	if rh.ctx != nil {
		C.free(unsafe.Pointer(rh.ctx))
		rh.ctx = nil
	}
}

func (h *realHandle) read(dst []byte) int {
	if h.ctx == nil || len(dst) == 0 {
		return 0
	}
	n := C.voicego_rh_read(h.ctx, (*C.uchar)(unsafe.Pointer(&dst[0])), C.size_t(len(dst)))
	return int(n)
}

func (h *realHandle) eos() bool {
	if h.ctx == nil {
		return true
	}
	return C.voicego_rh_eos(h.ctx) != 0
}

func (h *realHandle) empty() bool {
	if h.ctx == nil {
		return true
	}
	return C.voicego_rh_empty(h.ctx) != 0
}

func (h *realHandle) dropped() uint64 {
	if h.ctx == nil {
		return 0
	}
	return uint64(C.voicego_rh_dropped(h.ctx))
}

// sampleRate returns the rate RHVoice reported for this synth via the
// set_sample_rate callback (recorded into the ctx). 0 until the callback has
// fired — which RHVoice does before the first play_speech, so it is populated
// before any PCM is read.
func (h *realHandle) sampleRate() uint32 {
	if h.ctx == nil {
		return 0
	}
	r := int(C.voicego_rh_reported_rate(h.ctx))
	if r <= 0 {
		return 0
	}
	return uint32(r)
}

// popMark drains one mark from the C mark queue. The C side stamps each mark with
// the PCM bytes produced so far, so the offset is already in bytes.
func (h *realHandle) popMark() (markEvent, bool) {
	if h.ctx == nil {
		return markEvent{}, false
	}
	var cm C.voicego_rh_mark_t
	if C.voicego_rh_pop_mark(h.ctx, &cm) == 0 {
		return markEvent{}, false
	}
	name := C.GoString(&cm.name[0])
	offset := int(cm.audio_offset_bytes)
	offset &^= 1 // keep 2-byte (S16) aligned
	return markEvent{Name: name, OffsetBytes: offset}, true
}
