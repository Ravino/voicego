//go:build espeak_real

// Real CLASSIC libespeak backend, selected by the espeak_real build tag.
// Requires libespeak-dev (Debian 13: libespeak-dev + libespeak1 + espeak-data).
// The runtime DSO is /lib/x86_64-linux-gnu/libespeak.so.1 — classic espeak, NOT
// espeak-ng (libespeak-ng.so.1). A mislink to -ng would be the symbol-collision
// problem sneaking back; `make verify-ldd` guards it.
//
// CGO justification: classic libespeak is a C TTS implementation; there is no
// pure-Go reimplementation. Its native API is process-global (espeak_Initialize
// / espeak_Terminate), so this backend imposes one-instance-per-process —
// enforced by the engine's single serializer goroutine + processInitOnce.
//
// This binary links ONLY classic libespeak (never espeak-ng), so the espeak_*
// symbols resolve to classic espeak's own implementations — no cross-library
// collision (that existed only in the old monolith linking both; subprocess
// isolation dissolves it).
package main

// #cgo espeak_real LDFLAGS: -lespeak
// #include <stdlib.h>
// #include <string.h>
// #include <espeak/speak_lib.h>
// #include "ringbuffer.h"
//
// // Declared in callback.c (compiled as a sibling .c TU under espeak_real).
// int voicego_espeakc_callback(short *wav, int numsamples, espeak_EVENT *events);
//
// // Wrapper so Go does not cast function pointers.
// static void voicego_espeakc_set_callback(void) {
//     espeak_SetSynthCallback(voicego_espeakc_callback);
// }
//
// // Drive synthesis through the legacy espeak_Synth. user_data (our
// // voicego_espeakc_ctx) is delivered into the callback via events[0].user_data.
// // Per speak_lib.h: espeak_Synth(text, size, position, position_type,
// //                               end_position, flags, unique_identifier,
// //                               user_data).
// static espeak_ERROR voicego_espeakc_synth(const char *text, size_t sz, int ssml,
//                                            voicego_espeakc_ctx *ctx) {
//     unsigned int flags = espeakCHARS_UTF8;
//     if (ssml) { flags |= espeakSSML; }
//     return espeak_Synth(text, sz, 0, POS_CHARACTER, 0, flags, NULL, ctx);
// }
//
// // voicego_espeakc_set_voice_by_properties implements the SSIP symbolic
// // VOICE_TYPE selector: gender (1 male, 2 female), variant index (0/1/2) and
// // age (child=10). lang may be NULL.
// static espeak_ERROR voicego_espeakc_set_voice_by_properties(const char *lang,
//                                                            int gender, int variant,
//                                                            int age) {
//     espeak_VOICE spec;
//     memset(&spec, 0, sizeof(spec));
//     spec.languages = lang;
//     spec.gender = (unsigned char)gender;
//     spec.variant = (unsigned char)variant;
//     spec.age = (unsigned char)age;
//     return espeak_SetVoiceByProperties(&spec);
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

// engineSampleRate is the PCM rate classic espeak emits. espeak_Initialize
// returns it; we validate against this constant.
const engineSampleRate = 22050

// ── 4.9 LATENCY INVARIANTS (recorded once, here, so future readers do not
// re-investigate them) ─────────────────────────────────────────────────────────
//
// PARALLELISM=1 IS CORRECT, NOT A DEFECT. classic libespeak is process-global
// and Reentrant=false (SharingShared). The engine wraps a single serializer
// goroutine that holds engine.mu across the entire per-utterance critical
// section — setVoice, setParams (the SSML-prosody record), espeak_Synth,
// consumer-drain, espeak_Synchronize, release. Back-to-back without cancel,
// utterance N+1's serveCmd therefore BLOCKS on the cmdCh send until utterance N
// has fully drained. Empirically, back-to-back utterance N+1's first-chunk is
// ~30-34 ms steady-state on Debian 13 libespeak 1.48 (per-run distribution
// logged by TestReal_FirstChunkTiming). That cost is INTRINSIC to libespeak's
// per-reuse behaviour, NOT the v2 plugin serializer — proven by siblings on
// the SAME serializer architecture: espeak-ng first-chunk flat ~2 ms
// steady-state (TestReal_FirstChunkTiming_PerRun in cmd/voicego-engine-espeak-ng);
// rhvoice flat ~3-5 ms steady-state (TestReal_FirstChunkTiming_PerRun in
// cmd/voicego-engine-rhvoice). All under SPEC §13's 50 ms p99 ceiling. Classic
// is the legacy opt-in engine; espeak-ng is the default representative.
//
// CANCEL-THEN-SPEAK DOES NOT MEANINGFULLY HELP ON CLASSIC. Earlier the doc
// claimed cancel pulled utterance N+1 first-chunk under a ≤20 ms Orca SLO —
// that hypothesis was REFUTED by data. TestReal_CancelThenSpeak_FirstChunk
// measured 19-32 ms per iteration, overlapping the back-to-back distribution
// above. Cancel unblocks the worker via the per-utterance C ringbuffer flag
// (the callback returns 1 to abort synthesis; espeak_Cancel is deliberately
// not used — see realBackend.cancel), but the cancel-cleanup path (espeak
// unwind + synchronize + consumerDone + release) holds the serializer for a
// similar duration to the synth itself. The test is KEPT as a regression guard
// at <50 ms — it does NOT prove cancel is fast; it documents that it isn't
// materially worse than the back-to-back path. Do not re-introduce a sub-20 ms
// claim here.
//
// "BEST OF N" IS A TIMING ANTI-PATTERN. The Phase-2 multi-utterance lesson
// (KEY INVARIANT: ≥3 sequential utterances on ONE cached sink) recurred at 4.9
// — the original TestReal_FirstChunkTiming logged best-of-3 which read the
// warm first run and silently masked runs 2+ at the steady-state head-of-line
// cost. The replacement test logs per-run + median/max for all 5 runs and
// asserts only the per-run CI margin (<50 ms). Future timing tests MUST log
// per-run / median / max distributions; NEVER best-of-N.
//
// SSML <prosody> NOT SetParameter. See realBackend.curParams below.
// ──────────────────────────────────────────────────────────────────────────────

// realBackend drives classic libespeak. All espeak_* calls route through here.
type realBackend struct {
	logger *slog.Logger

	mu         sync.Mutex
	terminated atomic.Bool
	sampleRate int

	// curParams holds the per-request rate/pitch/volume LAST handed to setParams.
	// CLASSIC-ESPEAK PERF FINDING (4.9, verified on Debian 13 libespeak 1.48.15):
	// every espeak_SetParameter call BLOCKS ~50ms (the synth-thread command-queue
	// idle poll), so applying rate+pitch+volume via SetParameter would add ~150ms
	// per utterance — far over the ≤20ms first-chunk budget (esp. for gorca, where
	// each keypress may change rate). espeak-ng's SetParameter has no such delay,
	// which is why the ng plugin uses it directly. The classic fix (the same one
	// speech-dispatcher's espeak module uses) is to apply rate/pitch/volume via an
	// SSML <prosody> wrapper around the synth text — measured first PCM ~0.9ms.
	// So setParams only RECORDS the values; synth() injects the prosody. Only
	// fields espeak's <prosody> accepts go here; range stays at the espeak default.
	curParams nativeParams

	active *realHandle // in-flight handle (if any); cancel() looks it up
}

func defaultBackend(logger *slog.Logger) backend {
	if logger == nil {
		logger = slog.Default()
	}
	return &realBackend{logger: logger}
}

// processInitOnce/processInitErr/processRate capture the first init for the
// process. Subsequent attempts return the same result without re-entering espeak
// (the API is process-global).
var (
	processInitOnce sync.Once
	processInitErr  error
	processRate     int
)

func (b *realBackend) init(buflenMS int, voiceDataPath string) (int, error) {
	processInitOnce.Do(func() {
		var cpath *C.char
		if voiceDataPath != "" {
			cpath = C.CString(voiceDataPath)
		}
		// AUDIO_OUTPUT_RETRIEVAL: PCM buffers are delivered to the synth callback
		// rather than to an audio device. buflength=buflenMS (0 → espeak default).
		// options=0. Returns the native sample rate, or -1 on failure.
		rate := C.espeak_Initialize(C.AUDIO_OUTPUT_RETRIEVAL, C.int(buflenMS), cpath, 0)
		if cpath != nil {
			C.free(unsafe.Pointer(cpath))
		}
		if rate < 0 {
			processInitErr = fmt.Errorf("%w: espeak_Initialize returned %d", ErrEspeakInit, int(rate))
			return
		}
		if int(rate) != engineSampleRate {
			processInitErr = fmt.Errorf("%w: espeak_Initialize returned rate %d, want %d",
				ErrEspeakInit, int(rate), engineSampleRate)
			return
		}
		processRate = int(rate)
		C.voicego_espeakc_set_callback()
	})
	if processInitErr != nil {
		return 0, processInitErr
	}
	b.mu.Lock()
	b.sampleRate = processRate
	b.mu.Unlock()
	return processRate, nil
}

func (b *realBackend) terminate() error {
	if !b.terminated.CompareAndSwap(false, true) {
		return nil
	}
	// No defensive espeak_Cancel: cancellation in this backend is ringbuffer-
	// only, Shutdown stops the serializer before terminate on the normal path,
	// and espeak_Terminate tears down the FIFO worker itself. Reintroducing
	// espeak_Cancel here would revive the global FIFO-semaphore deadlock hazard
	// for no benefit.
	if rc := C.espeak_Terminate(); rc != C.EE_OK {
		return fmt.Errorf("espeak: espeak_Terminate returned %d", int(rc))
	}
	return nil
}

// version returns the classic libespeak version via espeak_Info. classic
// espeak's espeak_Info returns `const char *` (espeak-ng changed it to `int`).
func (b *realBackend) version() string {
	cv := C.espeak_Info(nil)
	if cv == nil {
		return ""
	}
	return C.GoString(cv)
}

func (b *realBackend) listVoices(lang string) ([]voiceInfo, error) {
	// espeak_ListVoices(NULL) returns the language catalogue (one entry per
	// phonetics file) terminated by a NULL pointer. Variants under !v/ are
	// NOT in that list — they are returned only by a filtered call with
	// languages="variant" (the pseudo-language espeak stamps on every !v/
	// entry). expandWithVariants below cross-multiplies bases × variants
	// into the "<base>+<variant>" SetVoiceByName form so the user-facing
	// Voice Family dropdown lists every timbre overlay per language, not
	// just the language's default voice.
	bases := readVoiceList(C.espeak_ListVoices(nil))

	var filter C.espeak_VOICE
	ctag := C.CString(variantLangTag)
	filter.languages = ctag
	variants := readVoiceList(C.espeak_ListVoices(&filter))
	C.free(unsafe.Pointer(ctag))

	expanded := expandWithVariants(bases, variants)
	if lang == "" {
		return expanded, nil
	}
	out := make([]voiceInfo, 0, len(expanded))
	for _, v := range expanded {
		if v.Language == lang {
			out = append(out, v)
		}
	}
	return out, nil
}

// readVoiceList walks the NULL-terminated array returned by espeak_ListVoices
// and copies each entry into a voiceInfo. Returns nil if pp is NULL.
func readVoiceList(pp **C.espeak_VOICE) []voiceInfo {
	if pp == nil {
		return nil
	}
	var out []voiceInfo
	for i := 0; ; i++ {
		v := (**C.espeak_VOICE)(unsafe.Pointer(uintptr(unsafe.Pointer(pp)) + uintptr(i)*unsafe.Sizeof(uintptr(0))))
		if *v == nil {
			break
		}
		entry := *v
		out = append(out, voiceInfo{
			Name:     C.GoString(entry.name),
			Language: primaryLanguage(C.GoString(entry.languages)),
			Gender:   genderFromESpeak(int(entry.gender)),
		})
	}
	return out
}

// primaryLanguage extracts the primary BCP-47 tag from classic espeak's
// `languages` field. espeak encodes that field as a sequence of (priority byte,
// NUL-terminated name) pairs; a C.GoString of the field yields e.g. "\x05en" — a
// leading priority byte (0–7, lower = better) then the tag. We strip any leading
// control byte and return the clean tag. (The Phase-2 primaryLanguage bug: the
// raw field is "\x05en", NOT "en".)
func primaryLanguage(raw string) string {
	for len(raw) > 0 && raw[0] < 0x20 {
		raw = raw[1:]
	}
	return raw
}

// genderFromESpeak maps classic espeak's numeric gender to a string. 1=male,
// 2=female.
func genderFromESpeak(g int) string {
	switch g {
	case 1:
		return "male"
	case 2:
		return "female"
	}
	return ""
}

func (b *realBackend) setVoice(name string) error {
	if name == "" {
		return nil
	}
	// PART 0 breadcrumb (Layer 3): the literal string handed to
	// espeak_SetVoiceByName. Pairs with the Layer 1/2 lines: voicegod's
	// resolution → plugin's received voice → C-library argument.
	b.logger.Debug("espeak: setVoice → C library", "name", name)
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	rc := C.espeak_SetVoiceByName(cname)
	return mapEspeakError(int(rc), "espeak_SetVoiceByName("+name+")", true)
}

// setParams RECORDS the per-request rate/pitch/volume for synth() to inject as an
// SSML <prosody> wrapper. It does NOT call espeak_SetParameter (each such call
// blocks ~50ms — see curParams). The recorded values are in espeak-native units
// (rate wpm, pitch 0..100, volume 0..200), exactly what espeak's <prosody>
// attributes accept. No C call, so this never blocks.
func (b *realBackend) setParams(p nativeParams) error {
	b.mu.Lock()
	b.curParams = p
	b.mu.Unlock()
	return nil
}

// setVoiceByType selects a voice via espeak_SetVoiceByProperties using the
// upstream symbolic VOICE_TYPE mapping.
func (b *realBackend) setVoiceByType(lang, voiceType string) error {
	gender, variant, age, ok := mapVoiceType(voiceType)
	if !ok {
		return fmt.Errorf("espeak: unknown voice_type %q: %w", voiceType, ErrVoiceNotFound)
	}
	b.logger.Debug("espeak: setVoice → C library",
		"voice_type", voiceType, "language", lang, "selector", "properties")
	var clang *C.char
	if lang != "" {
		clang = C.CString(lang)
		defer C.free(unsafe.Pointer(clang))
	}
	rc := C.voicego_espeakc_set_voice_by_properties(clang, C.int(gender), C.int(variant), C.int(age))
	return mapEspeakError(int(rc), "espeak_SetVoiceByProperties(type="+voiceType+",lang="+lang+")", true)
}

// setRange applies espeakRANGE via SetParameter. Caller (the engine) caches
// the mapped value and calls only when it changes to avoid the ~50 ms cost.
func (b *realBackend) setRange(mode int) error {
	if rc := C.espeak_SetParameter(C.espeakRANGE, C.int(mode), 0); rc != C.EE_OK {
		return fmt.Errorf("espeak: SetParameter(RANGE,%d) = %d", mode, int(rc))
	}
	return nil
}

func (b *realBackend) setGap(gap10ms int) error {
	if rc := C.espeak_SetParameter(C.espeakWORDGAP, C.int(gap10ms), 0); rc != C.EE_OK {
		return fmt.Errorf("espeak: SetParameter(WORDGAP,%d) = %d", gap10ms, int(rc))
	}
	return nil
}

// setPunctuation / setCapitals: classic espeak (libespeak 1.48 on Debian 13)
// accepts both espeak_SetParameter(espeakPUNCTUATION|espeakCAPITALS, ...) and
// returns EE_OK. (espeak-ng 1.52 returns non-OK yet still applies the value —
// see the sibling plugin's re-verified note.) The engine calls these only when
// the effective per-request mode changes because each classic SetParameter
// blocks ~50 ms; mode 0 is a valid call here.
func (b *realBackend) setPunctuation(mode int) error {
	if rc := C.espeak_SetParameter(C.espeakPUNCTUATION, C.int(mode), 0); rc != C.EE_OK {
		return fmt.Errorf("espeak: SetParameter(PUNCTUATION,%d) = %d", mode, int(rc))
	}
	return nil
}

func (b *realBackend) setCapitals(mode int) error {
	// Upstream speech-dispatcher passes relative=1 for CAPITALS; on espeak the
	// mode lands as the absolute value (0 none, 1 icon, 2 spell, >2 pitch Hz).
	if rc := C.espeak_SetParameter(C.espeakCAPITALS, C.int(mode), 1); rc != C.EE_OK {
		return fmt.Errorf("espeak: SetParameter(CAPITALS,%d) = %d", mode, int(rc))
	}
	return nil
}

// mapEspeakError translates a classic espeak_ERROR into a Go error. EE_OK → nil.
// A voiceSet failure is classified as ErrVoiceNotFound for both the generic
// EE_INTERNAL_ERROR (-1) and the legacy EE_NOT_FOUND (2) returned by
// espeak_SetVoiceByProperties; synth/Synchronize failures wrap ErrEspeakSynth.
func mapEspeakError(code int, op string, voiceSet bool) error {
	switch code {
	case int(C.EE_OK):
		return nil
	case int(C.EE_INTERNAL_ERROR), 2: // -1 generic failure; 2 = legacy EE_NOT_FOUND
		if voiceSet {
			return fmt.Errorf("%s: %w", op, ErrVoiceNotFound)
		}
		return fmt.Errorf("%s: %w (code=%d)", op, ErrEspeakSynth, code)
	default:
		return fmt.Errorf("%s: %w (code=%d)", op, ErrEspeakSynth, code)
	}
}

// realHandle is a synthHandle backed by the vendored C SPSC ringbuffer. The ctx
// + its backing byte array are C.malloc'd in synth() and C.free'd in release().
//
// WORKER-GOROUTINE MODEL (the proven espeak-ng topology, applied to classic): in
// AUDIO_OUTPUT_RETRIEVAL mode classic espeak may run the synth callback
// SYNCHRONOUSLY on the calling thread inside espeak_Synth (verified on Debian 13:
// a single-threaded espeak_Synth runs every callback before returning). Our
// serializer/consumer topology requires synth() to return BEFORE the consumer
// drains (the handle is handed to the consumer only after synth() returns) — a
// fully synchronous synth would fill the ringbuffer and the callback would block
// in voicego_espeakc_write_blocking before any consumer existed → deadlock. So we
// run espeak_Synth on a dedicated LockOSThread-pinned WORKER GOROUTINE; synth()
// returns once the worker is running; synchronize() joins synthDone (then verifies
// espeak_Synchronize for good measure).
type realHandle struct {
	ctx     *C.voicego_espeakc_ctx
	buf     unsafe.Pointer
	bufSize int

	synthDone chan struct{}
	status    atomic.Int32
}

func (b *realBackend) synth(text string, ssml bool) (synthHandle, error) {
	ctx := (*C.voicego_espeakc_ctx)(C.malloc(C.size_t(unsafe.Sizeof(C.voicego_espeakc_ctx{}))))
	if ctx == nil {
		return nil, errors.New("espeak: malloc(ctx) failed")
	}
	buf := C.malloc(C.size_t(defaultRingbufferCap))
	if buf == nil {
		C.free(unsafe.Pointer(ctx))
		return nil, errors.New("espeak: malloc(buf) failed")
	}
	C.voicego_espeakc_init(ctx, (*C.uchar)(buf), C.size_t(defaultRingbufferCap))

	h := &realHandle{
		ctx:       ctx,
		buf:       buf,
		bufSize:   defaultRingbufferCap,
		synthDone: make(chan struct{}),
	}

	b.mu.Lock()
	p := b.curParams
	b.active = h
	b.mu.Unlock()

	// Apply rate/pitch/volume via an SSML <prosody> wrapper (NOT espeak_SetParameter
	// — see realBackend.curParams for why). Wrapping forces SSML mode; if the
	// request text was plain, XML-escape it first so '<', '&', '>' in the user's
	// text are not parsed as markup. If the request was ALREADY SSML, the text is
	// well-formed markup and we wrap it verbatim (prosody nests around it).
	body := text
	if !ssml {
		body = xmlEscape(text)
	}
	wrapped := prosodyWrap(body, p)
	// Forcing SSML always: the <prosody> wrapper IS SSML.
	cssml := C.int(1)

	// Worker goroutine — the espeak "synth thread". Owner: this synth() call.
	// Stop: espeak_Synth returns (synthesis complete, or every
	// voicego_espeakc_write_blocking returns early because the cancel flag was
	// set). Pinned via LockOSThread because espeak keeps TLS state on the synth
	// thread. Observation point: synthDone close. synchronize() joins it;
	// release() runs only after synchronize() returns, so ctx/buf stay live for
	// the worker's entire run.
	go func(ctext string) {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(h.synthDone)
		cstr := C.CString(ctext)
		defer C.free(unsafe.Pointer(cstr))
		// +1 on size to include espeak's expected NUL terminator.
		rc := C.voicego_espeakc_synth(cstr, C.size_t(len(ctext)+1), cssml, ctx)
		h.status.Store(int32(rc))
		h.finishSynthStatus(int(rc))
	}(wrapped)

	return h, nil
}

// finishSynthStatus signals ringbuffer completion when the synchronous native
// espeak_Synth call returns a non-OK status. A rejected synth can return non-OK
// WITHOUT ever invoking the synth callback (so no wav==NULL completion
// arrives); without setting eos here the consumer would poll (eos && empty)
// until the dispatcher's wedge timer fires. Setting cancelled too matches the
// other failure paths and unblocks any producer parked in
// voicego_espeakc_write_blocking. OK status is a no-op: the callback owns eos.
func (h *realHandle) finishSynthStatus(st int) {
	if st == int(C.EE_OK) || h.ctx == nil {
		return
	}
	C.voicego_espeakc_set_cancelled(h.ctx)
	C.voicego_espeakc_set_eos(h.ctx)
}

// statusErr maps the recorded native synth status to a Go error (nil on
// EE_OK). The worker stores status before finishSynthStatus publishes eos, so
// a consumer that observed eos sees the final status. synchronize() returns the
// same error for the serializer-side diagnostic.
func (h *realHandle) statusErr() error {
	rc := int(h.status.Load())
	if rc == int(C.EE_OK) {
		return nil
	}
	return mapEspeakError(rc, "espeak_Synth", false)
}

func (h *realHandle) statusDone() <-chan struct{} { return h.synthDone }

func (b *realBackend) synchronize() error {
	b.mu.Lock()
	h := b.active
	b.mu.Unlock()
	if h == nil {
		return nil
	}
	<-h.synthDone
	if err := h.statusErr(); err != nil {
		return err
	}
	// 2026-06-07 — load-bearing call to espeak_Synchronize, restored after a
	// failed Synchronize-removal experiment:
	//
	//   First try: dropped this call because a stack capture showed it hangs in
	//   C on the cancel path (libespeak 1.48 worker doesn't unwind cleanly under
	//   espeak_Cancel; bounded-Recv mis-reports a "wedge" and bounces the
	//   plugin). On the surface the flat-review storm went from 3 wedges/240 s
	//   to 0 wedges/240 s. But a sequential SPEAK+CANCEL+SPEAK PCM-capture probe
	//   on snd-aloop showed the SECOND SPEAK auto-cancelled within ~50 ms
	//   (701 BEGIN immediately followed by 703 CANCELED at t+2.60 s with zero
	//   audio in the loopback recording) — silently and permanently broken
	//   subsequent synthesis until the plugin re-spawns. Silent-fail is WORSE
	//   than wedge for live use: wedge recovers via supervisor respawn in ~1 s
	//   (an audible hiccup the owner explicitly accepts as the floor); silent-
	//   fail strands the user without recourse.
	//
	//   Root cause of the regression: espeak_Synchronize on the classic-libespeak
	//   path performs TWO jobs — drain the queue (the blocking part) AND clear
	//   libespeak's internal "cancelled" flag set by espeak_Cancel. There is no
	//   separate API to clear that flag, so dropping the call leaves espeak
	//   refusing to start a new synthesis. speech-dispatcher's espeak module
	//   avoids both problems by running in AUDIO_OUTPUT_SYNCHRONOUS mode (no
	//   worker thread, no separate Synchronize needed) — restructuring to that
	//   model is the proper fix and is out of scope here.
	//
	// Plan: the proper fix per owner instruction is fork-per-utterance (sd_generic
	// pattern) — espeak runs in a one-shot child process, SIGKILL on cancel,
	// OS guarantees teardown, no shared internal cancel state. That refactor is
	// queued. Until then this call stays so subsequent SPEAKs work; wedge under
	// the cancel storm is caught by the existing supervisor respawn (the
	// dispatcher floor).
	if rc := C.espeak_Synchronize(); rc != C.EE_OK {
		return fmt.Errorf("espeak: espeak_Synchronize = %d", int(rc))
	}
	return nil
}

func (b *realBackend) cancel() error {
	// Break the worker out of any backpressure wait via the ringbuffer flag
	// (deadlock-freedom: the consumer has stopped draining, so a callback blocked
	// in voicego_espeakc_write_blocking would hang espeak's worker forever).
	//
	// Cancel is deliberately ringbuffer-only: we do NOT call C.espeak_Cancel().
	// The callback observes `cancelled` on its next invocation and returns 1,
	// which is libespeak's documented abort-synthesis contract (the same
	// pattern speech-dispatcher uses). Calling C.espeak_Cancel() here is unsafe:
	// Cancel and Synthesize's consumer-abort path can both invoke backend.cancel
	// concurrently, and classic libespeak 1.48's espeak_Cancel (fifo_stop +
	// event_clear_all) waits on an internal semaphore that a second concurrent
	// caller can miss, hanging forever in C. It also mutates process-global
	// cancellation state that races with espeak_Synchronize on the serializer
	// thread. The ringbuffer flags are per-utterance and atomic, so repeated or
	// concurrent cancel() calls are idempotent and safe.
	b.mu.Lock()
	h := b.active
	b.mu.Unlock()
	if h != nil && h.ctx != nil {
		C.voicego_espeakc_set_cancelled(h.ctx)
		C.voicego_espeakc_set_eos(h.ctx)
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
	// both for its entire run; freeing earlier is a use-after-free). On the normal
	// path synchronize() already joined synthDone, so this is non-blocking.
	if rh.ctx != nil {
		C.voicego_espeakc_set_cancelled(rh.ctx)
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
	n := C.voicego_espeakc_read(h.ctx, (*C.uchar)(unsafe.Pointer(&dst[0])), C.size_t(len(dst)))
	return int(n)
}

func (h *realHandle) eos() bool {
	if h.ctx == nil {
		return true
	}
	return C.voicego_espeakc_eos(h.ctx) != 0
}

func (h *realHandle) empty() bool {
	if h.ctx == nil {
		return true
	}
	return C.voicego_espeakc_empty(h.ctx) != 0
}

func (h *realHandle) dropped() uint64 {
	if h.ctx == nil {
		return 0
	}
	return uint64(C.voicego_espeakc_dropped(h.ctx))
}

// popMark drains one mark, converting classic espeak's ms audio_position to a PCM
// byte offset within the utterance at the engine sample rate.
func (h *realHandle) popMark() (markEvent, bool) {
	if h.ctx == nil {
		return markEvent{}, false
	}
	var cm C.voicego_mark_t
	if C.voicego_espeakc_pop_mark(h.ctx, &cm) == 0 {
		return markEvent{}, false
	}
	name := C.GoString(&cm.name[0])
	ms := int(cm.audio_position_ms)
	// bytes/sec = rate × 2 (S16 mono). offset = ms × bytes/sec / 1000, 2-aligned.
	bytesPerSecond := processRate * 2
	offset := ms * bytesPerSecond / 1000
	offset &^= 1
	return markEvent{Name: name, OffsetBytes: offset}, true
}
