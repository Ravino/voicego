//go:build espeak_ng_real

// Real libespeak-ng backend, selected by the espeak_ng_real build tag. Requires
// libespeak-ng-dev (Debian 13: libespeak-ng-dev + libespeak-ng1 +
// espeak-ng-data). The runtime DSO is /lib/x86_64-linux-gnu/libespeak-ng.so.1.
//
// CGO justification: libespeak-ng is the canonical C TTS implementation for the
// espeak-ng voice set; there is no pure-Go reimplementation. Its native API is
// process-global (espeak_ng_Initialize / espeak_ng_Terminate), so this backend
// imposes one-instance-per-process — enforced by the engine's single serializer
// goroutine + processInitOnce.
//
// This binary links ONLY libespeak-ng (never classic libespeak), so the legacy
// espeak_* symbols (espeak_SetSynthCallback, espeak_ListVoices, espeak_Info)
// resolve to espeak-ng's own implementations — no cross-library collision (that
// problem existed only in the old monolith linking both; subprocess isolation
// dissolves it).
package main

// #cgo espeak_ng_real LDFLAGS: -lespeak-ng
// #include <stdlib.h>
// #include <string.h>
// #include <espeak-ng/espeak_ng.h>
// #include <espeak-ng/speak_lib.h>
// #include "ringbuffer.h"
//
// // Declared in callback.c (compiled as a sibling .c TU under espeak_ng_real).
// int voicego_espeak_ng_callback(short *wav, int numsamples, espeak_EVENT *events);
//
// // Wrapper so Go does not cast function pointers. espeak-ng has no native
// // espeak_ng_SetSynthCallback; the legacy registrar is the only option.
// static void voicego_ng_set_callback(void) {
//     espeak_SetSynthCallback(voicego_espeak_ng_callback);
// }
//
// // Drive synthesis through the NATIVE espeak_ng_Synthesize. user_data (our
// // voicego_espeak_ctx) is delivered into the callback via events[0].user_data.
// static espeak_ng_STATUS voicego_ng_synth(const char *text, size_t sz, int ssml,
//                                           voicego_espeak_ctx *ctx) {
//     unsigned int flags = espeakCHARS_UTF8;
//     if (ssml) { flags |= espeakSSML; }
//     return espeak_ng_Synthesize(text, sz, 0, POS_CHARACTER, 0, flags, NULL, ctx);
// }
//
// // Voice selection by BCP-47 language tag. SetVoiceByName matches the voice
// // file path (case-sensitive) and does NOT consider language, so wire tags like
// // "en-gb" / "fr-fr" — which espeak-ng announces as the Language column of
// // ListVoices but for which no on-disk voice file exists — fail with
// // ENS_VOICE_NOT_FOUND. SetVoiceByProperties(languages=tag) is the documented
// // language-priority resolver in espeak-ng and handles every wire tag the
// // catalogue can emit (verified 2026-06-07: en, en-gb, en-GB, en-us, fr, fr-fr,
// // fr-FR, de-de, ru all return EE_OK and pick the highest-priority voice for
// // the requested tag). The helper builds the espeak_VOICE selector on the C
// // stack so the lifetime of `lang` is bounded by the call and the Go caller
// // only manages a single CString.
// static espeak_ERROR voicego_ng_set_voice_by_language(const char *lang) {
//     espeak_VOICE spec;
//     memset(&spec, 0, sizeof(spec));
//     spec.languages = lang;
//     return espeak_SetVoiceByProperties(&spec);
// }
//
// // voicego_ng_set_voice_by_properties selects a voice by symbolic SSIP
// // VOICE_TYPE criteria (upstream espeak_set_language_and_voice): gender (1 male,
// // 2 female), variant index (0/1/2) and age (child=10). lang may be NULL.
// static espeak_ERROR voicego_ng_set_voice_by_properties(const char *lang,
//                                                        int gender, int variant,
//                                                        int age) {
//     espeak_VOICE spec;
//     memset(&spec, 0, sizeof(spec));
//     spec.languages = lang;
//     spec.gender = (unsigned char)gender;
//     spec.variant = (unsigned char)variant;
//     spec.age = (unsigned char)age;
//     return espeak_SetVoiceByProperties(&spec);
// }
//
// // voicego_ng_set_voice_dialect_variant resolves the wire form
// // "<bcp47-dialect>+<variant>" (e.g. "en-gb+Alex") that espeak-ng's
// // SetVoiceByName CANNOT load on its own: when the dialect tag has no
// // matching voice file on disk (verified 2026-06-08 for en-gb, fr-fr,
// // de-de), SetVoiceByName("<dialect>+<variant>") returns
// // ENS_VOICE_NOT_FOUND. The two-step recovery is:
// //
// //   1. SetVoiceByProperties(languages=<dialect>) — uses espeak-ng's
// //      language-priority resolver to load the correct base voice
// //      (e.g. en-gb → gmw/en + en-gb dialect qualifier).
// //   2. Read espeak_GetCurrentVoice()->identifier (e.g. "gmw/en") and
// //      call SetVoiceByName("<identifier>+<variant>") to apply the !v/
// //      overlay onto the now-loaded base. SetVoiceByName treats the
// //      pre-+ segment as the voice file path, so the identifier (which
// //      IS a path within espeak-ng-data/voices) composes with the
// //      variant exactly the same way "ru+Alex" does.
// //
// // Returns the espeak_ERROR from whichever step failed first (so the
// // caller can map ENS_VOICE_NOT_FOUND from step 1 onto a fully missing
// // dialect, and a step-2 failure onto a missing variant). lang_c and
// // variant_c are NUL-terminated UTF-8 strings owned by the caller; we
// // build a small composed buffer on the C stack — no Go-side
// // intermediate.
// static espeak_ERROR voicego_ng_set_voice_dialect_variant(const char *lang_c,
//                                                            const char *variant_c) {
//     espeak_VOICE spec;
//     memset(&spec, 0, sizeof(spec));
//     spec.languages = lang_c;
//     espeak_ERROR st = espeak_SetVoiceByProperties(&spec);
//     if (st != EE_OK) {
//         return st;
//     }
//     espeak_VOICE *cur = espeak_GetCurrentVoice();
//     if (cur == NULL || cur->identifier == NULL) {
//         return EE_INTERNAL_ERROR;
//     }
//     // Composed name: "<identifier>+<variant>". Bounded buffer — espeak-ng
//     // voice identifiers are short paths ("gmw/en", "roa/fr"), and variants
//     // are short labels ("Alex", "klatt", "m3"). 256 bytes is generous.
//     char composed[256];
//     size_t id_len = strlen(cur->identifier);
//     size_t var_len = strlen(variant_c);
//     if (id_len + 1 + var_len + 1 > sizeof(composed)) {
//         return EE_INTERNAL_ERROR;
//     }
//     memcpy(composed, cur->identifier, id_len);
//     composed[id_len] = '+';
//     memcpy(composed + id_len + 1, variant_c, var_len);
//     composed[id_len + 1 + var_len] = '\0';
//     return espeak_SetVoiceByName(composed);
// }
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	enginesdk "voicego/pkg/sdk/engine"
)

// realBackend drives libespeak-ng. Every C call is routed through a single
// long-lived CGoExecutor (one LockOSThread'd goroutine for the engine's
// entire lifetime), because libespeak-ng 1.52 keeps part of its voice and
// parameter state in OS-thread TLS — verified by a standalone C repro that
// reproduces stable amplitudes for 200+ iterations on a single thread but
// drifts to silence when the calls fan out across goroutine-pinned threads.
type realBackend struct {
	logger *slog.Logger

	exec *enginesdk.CGoExecutor

	mu         sync.Mutex
	terminated atomic.Bool
	sampleRate int

	// curatedVariantSet: when true, listVoices filters the !v/ overlays to
	// the curatedVariants allowlist before expandWithVariants's cross-product.
	// Set from cfg.voiceSet by setVariantPolicy before init runs. Read-only
	// thereafter; safe to read without mu from listVoices because the
	// engine's init holds exclusive access (no serializer running yet).
	curatedVariantSet bool

	active *realHandle // in-flight handle (if any); cancel() looks it up
}

func defaultBackend(logger *slog.Logger) backend {
	if logger == nil {
		logger = slog.Default()
	}
	return &realBackend{logger: logger}
}

// submitVoid is the canonical wrapper around exec.Submit used by every
// libespeak-ng C call on the real backend. context.Background() is correct
// here: the inner C call is a single SetParameter / SetVoiceByName /
// Initialize / Terminate that returns in microseconds; cancelling it via
// ctx serves no purpose. The serializer goroutine upstream already holds
// e.mu across the whole synth lifecycle, so concurrent Submits are
// naturally bounded.
func (b *realBackend) submitVoid(fn func() error) error {
	return b.exec.Submit(context.Background(), fn)
}

// processInitOnce/processInitErr/processRate capture the first init for the
// process. Subsequent attempts return the same result without re-entering
// espeak-ng (the API is process-global).
var (
	processInitOnce sync.Once
	processInitErr  error
	processRate     int
)

func (b *realBackend) init(buflenMS int, voiceDataPath string) (int, error) {
	// Lazy-start the executor on first init so a test that constructs a
	// realBackend by hand (without an init) does not leak a goroutine.
	b.mu.Lock()
	if b.exec == nil {
		b.exec = enginesdk.NewCGoExecutor()
		if err := b.exec.Start(); err != nil {
			b.mu.Unlock()
			return 0, fmt.Errorf("%w: start executor: %w", ErrEspeakInit, err)
		}
	}
	b.mu.Unlock()

	// Confine the entire one-shot initialization to the executor thread.
	// Subsequent libespeak-ng calls inherit the same TLS state from this
	// thread; that is the whole point of the executor.
	err := b.submitVoid(func() error {
		var doErr error
		processInitOnce.Do(func() {
			var cpath *C.char
			if voiceDataPath != "" {
				cpath = C.CString(voiceDataPath)
			}
			C.espeak_ng_InitializePath(cpath)
			if cpath != nil {
				C.free(unsafe.Pointer(cpath))
			}

			if st := C.espeak_ng_Initialize(nil); st != C.ENS_OK {
				processInitErr = fmt.Errorf("%w: espeak_ng_Initialize status %d", ErrEspeakInit, int(st))
				return
			}
			// SYNCHRONOUS: PCM buffers are delivered to the synth callback on
			// espeak-ng's worker thread. buffer_length buflenMS (0 → espeak-ng
			// default).
			if st := C.espeak_ng_InitializeOutput(C.ENOUTPUT_MODE_SYNCHRONOUS, C.int(buflenMS), nil); st != C.ENS_OK {
				processInitErr = fmt.Errorf("%w: espeak_ng_InitializeOutput status %d", ErrEspeakInit, int(st))
				return
			}
			processRate = int(C.espeak_ng_GetSampleRate())
			if processRate <= 0 {
				processInitErr = fmt.Errorf("%w: espeak_ng_GetSampleRate returned %d", ErrEspeakInit, processRate)
				return
			}
			C.voicego_ng_set_callback()
		})
		doErr = processInitErr
		return doErr
	})
	if err != nil {
		return 0, err
	}
	b.mu.Lock()
	b.sampleRate = processRate
	b.mu.Unlock()
	return processRate, nil
}

func (b *realBackend) setVariantPolicy(curated bool) {
	b.curatedVariantSet = curated
}

func (b *realBackend) terminate() error {
	if !b.terminated.CompareAndSwap(false, true) {
		return nil
	}
	if b.exec == nil {
		return nil
	}
	// Run espeak_ng_Cancel + espeak_ng_Terminate on the executor thread so
	// TLS state is in the same coherence domain it was created in.
	terminateErr := b.submitVoid(func() error {
		C.espeak_ng_Cancel() // defensive in case a cancel raced us
		if st := C.espeak_ng_Terminate(); st != C.ENS_OK {
			return fmt.Errorf("espeak-ng: espeak_ng_Terminate status %d", int(st))
		}
		return nil
	})
	// Stop the executor regardless; surface the terminate error first.
	if stopErr := b.exec.Stop(); stopErr != nil && terminateErr == nil {
		terminateErr = fmt.Errorf("espeak-ng: stop executor: %w", stopErr)
	}
	return terminateErr
}

// version returns the libespeak-ng version via espeak_Info (a read-only legacy
// symbol espeak-ng also exports; within THIS library it resolves to ng's own).
// Even though espeak_Info reads no TLS-backed state, route it through the
// executor for consistency — every libespeak-ng symbol crosses the same seam.
func (b *realBackend) version() string {
	if b.exec == nil {
		return ""
	}
	var out string
	_ = b.submitVoid(func() error {
		cv := C.espeak_Info(nil)
		if cv != nil {
			out = C.GoString(cv)
		}
		return nil
	})
	return out
}

func (b *realBackend) listVoices(lang string) ([]voiceInfo, error) {
	if b.exec == nil {
		return nil, errors.New("espeak-ng: listVoices before init")
	}
	var bases, variants []voiceInfo
	err := b.submitVoid(func() error {
		// espeak_ListVoices(NULL) returns the full catalogue (one entry per
		// language phonetics file) terminated by a NULL pointer; espeak-ng
		// has no native espeak_ng_ListVoices. The returned pointer is valid
		// until the next libespeak-ng state change, so we copy strings out
		// here under the executor thread.
		bases = readVoiceList(C.espeak_ListVoices(nil))

		// SECOND pass: enumerate the !v/ variant overlays by filtering with
		// languages="variant" (the pseudo-language espeak-ng stamps on every
		// !v/ entry). Per espeak_VOICE's "Voice Selection" comment, a filter
		// spec's languages field is a plain UTF-8 string with no priority
		// byte. expandWithVariants below cross-multiplies bases × variants
		// into the "<base>+<variant>" SetVoiceByName form so the user-facing
		// Voice Family dropdown lists every timbre overlay per language, not
		// just the language's default voice.
		var filter C.espeak_VOICE
		ctag := C.CString(variantLangTag)
		filter.languages = ctag
		variants = readVoiceList(C.espeak_ListVoices(&filter))
		C.free(unsafe.Pointer(ctag))
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Trim variants to the curated allowlist before the cross-product when
	// voice_set="curated". The base voices are always preserved (one per
	// language); only the timbre overlays multiplied per-language are filtered.
	variants = filterCuratedVariants(variants, b.curatedVariantSet)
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
// and copies each entry into a voiceInfo. MUST be called from the executor
// thread because the C pointers it dereferences (entry.name, entry.languages)
// share espeak-ng's TLS-backed lifetime. Returns nil if pp is NULL.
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

// primaryLanguage extracts the primary BCP-47 tag from espeak-ng's `languages`
// field. espeak-ng encodes that field as a sequence of (priority byte,
// NUL-terminated name) pairs; a C.GoString of the field yields e.g. "\x05en" —
// a leading priority byte (0–7, lower = better) then the tag. We strip any
// leading control byte and return the clean tag.
func primaryLanguage(raw string) string {
	for len(raw) > 0 && raw[0] < 0x20 {
		raw = raw[1:]
	}
	return raw
}

// genderFromESpeak maps espeak-ng's numeric gender to a string. 1=male, 2=female.
func genderFromESpeak(g int) string {
	switch g {
	case 1:
		return "male"
	case 2:
		return "female"
	}
	return ""
}

// applyVoiceLocked invokes the chosen espeak-ng selector. MUST run on the
// executor thread (caller's responsibility — every call site is already
// inside a submitVoid body). Logs the literal token and selector before
// dispatch so the Layer-3 breadcrumb is consistent across setVoice + prepare.
func applyVoiceLocked(name string, sel voiceSelector) error {
	switch {
	case sel.byLang:
		cname := C.CString(name)
		defer C.free(unsafe.Pointer(cname))
		st := C.voicego_ng_set_voice_by_language(cname)
		return mapEspeakNgError(int(st), "espeak_ng_SetVoiceByProperties(languages="+name+")")
	case sel.byNameWithDialectVariant:
		// Try SetVoiceByName(token) verbatim first: cheap, covers the
		// case where espeak-ng's voices_list happens to expose the pre-+
		// segment as a voice id (e.g. "ru+klatt" — ru's voice file is
		// directly addressable). When the pre-+ segment is a dialect tag
		// with no on-disk match (en-gb/fr-fr/de-de on Debian 13 /
		// espeak-ng 1.52), this returns ENS_VOICE_NOT_FOUND and the two-
		// step recovery runs below.
		cname := C.CString(name)
		st := C.espeak_ng_SetVoiceByName(cname)
		C.free(unsafe.Pointer(cname))
		if st == C.ENS_OK {
			return nil
		}
		if st != C.ENS_VOICE_NOT_FOUND {
			return mapEspeakNgError(int(st), "espeak_ng_SetVoiceByName("+name+")")
		}
		// ENS_VOICE_NOT_FOUND: two-step recovery. SetVoiceByProperties
		// resolves the dialect (en-gb → gmw/en via espeak-ng's language-
		// priority resolver), then SetVoiceByName composes the loaded
		// identifier with the variant ("gmw/en+Alex") so the !v/ overlay
		// applies. See voicego_ng_set_voice_dialect_variant in the cgo
		// preamble for the C-side details.
		cbase := C.CString(sel.base)
		defer C.free(unsafe.Pointer(cbase))
		cvar := C.CString(sel.variant)
		defer C.free(unsafe.Pointer(cvar))
		st2 := C.voicego_ng_set_voice_dialect_variant(cbase, cvar)
		return mapEspeakNgError(int(st2),
			"espeak_ng_SetVoice(dialect+variant: "+sel.base+"+"+sel.variant+")")
	default:
		cname := C.CString(name)
		defer C.free(unsafe.Pointer(cname))
		st := C.espeak_ng_SetVoiceByName(cname)
		return mapEspeakNgError(int(st), "espeak_ng_SetVoiceByName("+name+")")
	}
}

func (b *realBackend) setVoice(name string) error {
	if name == "" {
		return nil
	}
	// PART 0 breadcrumb (Layer 3): the literal string handed to the C library +
	// which selector was used. The companion Layer 1 + Layer 2 lines show what
	// voicegod resolved and what the plugin received.
	sel := classifyVoiceToken(name)
	b.logger.Debug("espeak-ng: setVoice → C library",
		"name", name,
		"selector", selectorName(sel))
	return b.submitVoid(func() error {
		return applyVoiceLocked(name, sel)
	})
}

func (b *realBackend) setParams(p nativeParams) error {
	return b.submitVoid(func() error {
		return applyParamsLocked(p)
	})
}

// applyParamsLocked is the inline body of setParams's Submit. Shared between
// setParams (separate Submit per call) and prepare (one Submit for voice+params).
// MUST be called from the executor thread; the func() error captured by Submit
// is the synchronisation barrier.
func applyParamsLocked(p nativeParams) error {
	if st := C.espeak_ng_SetParameter(C.espeakRATE, C.int(p.Rate), 0); st != C.ENS_OK {
		return fmt.Errorf("espeak-ng: SetParameter(RATE,%d) status %d", p.Rate, int(st))
	}
	if st := C.espeak_ng_SetParameter(C.espeakPITCH, C.int(p.Pitch), 0); st != C.ENS_OK {
		return fmt.Errorf("espeak-ng: SetParameter(PITCH,%d) status %d", p.Pitch, int(st))
	}
	if st := C.espeak_ng_SetParameter(C.espeakVOLUME, C.int(p.Volume), 0); st != C.ENS_OK {
		return fmt.Errorf("espeak-ng: SetParameter(VOLUME,%d) status %d", p.Volume, int(st))
	}
	if st := C.espeak_ng_SetParameter(C.espeakRANGE, C.int(p.Range), 0); st != C.ENS_OK {
		return fmt.Errorf("espeak-ng: SetParameter(RANGE,%d) status %d", p.Range, int(st))
	}
	return nil
}

// prepare batches setVoice + setParams into ONE CGoExecutor Submit so the voice
// load and parameter updates run as a single indivisible task on the executor's
// pinned thread. Fix #3 hypothesis (a) target: the inter-Submit gap is the
// hypothesised root cause of params-matrix silence under transient SSIP +
// varying RATE/PITCH/VOLUME, where the executor goroutine briefly yields between
// the voice and params Submits and a Cancel from a just-closed SSIP session
// races with the new synth's setup. Running both in one Submit closes that
// gap. setVoice/setParams individually remain on the interface so the stub's
// per-hook TID-capture tests still bind their existing seams.
func (b *realBackend) prepare(sel voiceSelection, p nativeParams) error {
	var tok voiceSelector
	if sel.Name != "" {
		tok = classifyVoiceToken(sel.Name)
		// PART 0 breadcrumb (Layer 3): the literal string handed to the C library
		// + which selector path the batched submit will take.
		b.logger.Debug("espeak-ng: setVoice → C library",
			"name", sel.Name,
			"selector", selectorName(tok))
	} else if sel.VoiceType != "" {
		b.logger.Debug("espeak-ng: setVoice → C library",
			"voice_type", sel.VoiceType,
			"language", sel.Language,
			"selector", "properties")
	}
	return b.submitVoid(func() error {
		if sel.Name != "" {
			if err := applyVoiceLocked(sel.Name, tok); err != nil {
				return err
			}
		} else if sel.VoiceType != "" {
			if err := applyVoiceSelectionLocked(sel); err != nil {
				return err
			}
		}
		return applyParamsLocked(p)
	})
}

// applyVoiceSelectionLocked resolves a symbolic VOICE_TYPE selection via
// espeak_SetVoiceByProperties. MUST run on the executor thread.
func applyVoiceSelectionLocked(sel voiceSelection) error {
	gender, variant, age, ok := mapVoiceType(sel.VoiceType)
	if !ok {
		return fmt.Errorf("espeak-ng: unknown voice_type %q: %w", sel.VoiceType, ErrVoiceNotFound)
	}
	var clang *C.char
	if sel.Language != "" {
		clang = C.CString(sel.Language)
		defer C.free(unsafe.Pointer(clang))
	}
	st := C.voicego_ng_set_voice_by_properties(clang, C.int(gender), C.int(variant), C.int(age))
	return mapEspeakNgError(int(st), "espeak_ng_SetVoiceByProperties(type="+sel.VoiceType+",lang="+sel.Language+")")
}

func (b *realBackend) setGap(gap10ms int) error {
	return b.submitVoid(func() error {
		if st := C.espeak_ng_SetParameter(C.espeakWORDGAP, C.int(gap10ms), 0); st != C.ENS_OK {
			return fmt.Errorf("espeak-ng: SetParameter(WORDGAP,%d) status %d", gap10ms, int(st))
		}
		return nil
	})
}

// setPunctuation / setCapitals apply espeakPUNCTUATION / espeakCAPITALS in
// process-global state. RE-VERIFIED 2026-12-19 on Debian 13 / espeak-ng 1.52:
// both the legacy espeak_SetParameter and espeak_ng_SetParameter return a
// non-OK status (-1 / ENS_GROUP_ERRNO|EINVAL) for PUNCTUATION/CAPITALS, yet the
// value IS applied — espeak_GetParameter(..., current=1) reports the new mode
// and synthesised PCM changes (punctuation-all emits ~58% more samples;
// capitals spell/icon/pitch-rise all change output). Upstream speech-dispatcher
// relies on the same legacy call sequence; we apply with espeak_SetParameter
// and verify via espeak_GetParameter, logging on a genuine mismatch rather than
// failing synthesis.
func (b *realBackend) setPunctuation(mode int) error {
	return b.submitVoid(func() error {
		_ = C.espeak_SetParameter(C.espeakPUNCTUATION, C.int(mode), 0)
		if cur := int(C.espeak_GetParameter(C.espeakPUNCTUATION, 1)); cur != mode {
			b.logger.Warn("espeak-ng: SetParameter(PUNCTUATION) did not apply on this build",
				"want", mode, "got", cur)
		}
		return nil
	})
}

func (b *realBackend) setCapitals(mode int) error {
	return b.submitVoid(func() error {
		// Upstream passes relative=1 for capitals. Empirically the value lands
		// as the absolute mode (0 none, 1 icon, 2 spell, >2 pitch rise Hz).
		_ = C.espeak_SetParameter(C.espeakCAPITALS, C.int(mode), 1)
		if cur := int(C.espeak_GetParameter(C.espeakCAPITALS, 1)); cur != mode {
			b.logger.Warn("espeak-ng: SetParameter(CAPITALS) did not apply on this build",
				"want", mode, "got", cur)
		}
		return nil
	})
}

// mapEspeakNgError translates an espeak_ng_STATUS or legacy espeak_ERROR into
// a Go error. ENS_OK → nil; ENS_VOICE_NOT_FOUND and the legacy EE_NOT_FOUND
// (2, returned by the espeak_SetVoiceByProperties compatibility helpers) →
// ErrVoiceNotFound; else wraps ErrEspeakSynth with the op + code.
func mapEspeakNgError(code int, op string) error {
	switch code {
	case int(C.ENS_OK):
		return nil
	case int(C.ENS_VOICE_NOT_FOUND), int(C.EE_NOT_FOUND):
		return fmt.Errorf("%s: %w", op, ErrVoiceNotFound)
	default:
		return fmt.Errorf("%s: %w (status=0x%x)", op, ErrEspeakSynth, code)
	}
}

// realHandle is a synthHandle backed by the vendored C SPSC ringbuffer. The ctx
// + its backing byte array are C.malloc'd in synth() and C.free'd in release().
//
// EXECUTOR-DISPATCH MODEL (post-threadfix): espeak_ng_Synthesize in SYNCHRONOUS
// mode runs the callback SYNCHRONOUSLY on the calling thread (it does not return
// until every callback fired). Our serializer/consumer topology requires synth()
// to return BEFORE the consumer drains — a fully synchronous synth in-place
// would fill the ringbuffer and the callback would block in
// voicego_rb_write_blocking before any consumer existed → deadlock. AND the
// synth MUST run on the executor's pinned thread (libespeak-ng-1.52 TLS
// invariant) so it cannot run on a fresh per-synth LockOSThread'd goroutine the
// way it did pre-threadfix.
//
// The fix: a short-lived DISPATCHER GOROUTINE that calls exec.Submit; the
// Submit body runs the synth on the executor thread. synth() returns once
// the dispatcher has been spawned (so the consumer can drain in parallel);
// synchronize() joins synthDone (closed by the dispatcher when Submit
// returns).
type realHandle struct {
	ctx     *C.voicego_espeak_ctx
	buf     unsafe.Pointer
	bufSize int

	synthDone chan struct{}
	status    atomic.Int32
}

// synthTrace is the diagnostic-instrumented variant of synth: same behaviour
// but stamps the "exec_submit_running" and "first_pcm_callback" trace
// milestones via the supplied traceCtx + logger. When tr is nil (trace env
// off) the helper calls degrade to atomic-bool checks and emit nothing.
func (b *realBackend) synthTrace(text string, ssml bool, tr *traceCtx, log *slog.Logger) (synthHandle, error) {
	return b.synthInternal(text, ssml, tr, log)
}

func (b *realBackend) synth(text string, ssml bool) (synthHandle, error) {
	return b.synthInternal(text, ssml, nil, nil)
}

func (b *realBackend) synthInternal(text string, ssml bool, tr *traceCtx, log *slog.Logger) (synthHandle, error) {
	if b.exec == nil {
		return nil, errors.New("espeak-ng: synth before init")
	}
	ctx := (*C.voicego_espeak_ctx)(C.malloc(C.size_t(unsafe.Sizeof(C.voicego_espeak_ctx{}))))
	if ctx == nil {
		return nil, errors.New("espeak-ng: malloc(ctx) failed")
	}
	buf := C.malloc(C.size_t(defaultRingbufferCap))
	if buf == nil {
		C.free(unsafe.Pointer(ctx))
		return nil, errors.New("espeak-ng: malloc(buf) failed")
	}
	C.voicego_rb_init(ctx, (*C.uchar)(buf), C.size_t(defaultRingbufferCap))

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
	if ssml {
		cssml = 1
	}

	// Dispatcher goroutine. Owner: this synth() call. Does NOT call libespeak-ng
	// directly; it only waits for the executor's Submit to return. Stop: Submit
	// returns (synth completes, the callback aborts via cancel_sidecar, or the
	// executor stops). Observation point: synthDone close. synchronize() joins
	// it; release() runs only after synchronize() returns, so ctx/buf stay live
	// for the executor's entire run on this synth.
	go func(ctext string) {
		defer close(h.synthDone)
		err := b.exec.Submit(context.Background(), func() error {
			tr.stage1(log, "exec_submit_running")
			cstr := C.CString(ctext)
			defer C.free(unsafe.Pointer(cstr))
			// +1 on size to include espeak-ng's expected NUL terminator.
			st := C.voicego_ng_synth(cstr, C.size_t(len(ctext)+1), cssml, ctx)
			h.status.Store(int32(st))
			h.finishSynthStatus(int(st))
			// DIAGNOSTIC: after espeak_ng_Synthesize returns (synchronous
			// callback model), the C ringbuffer ctx carries the wall-clock
			// nanoseconds of the first PCM write. Compute the delta from the
			// trace's t0 and emit a stage line so the journal carries the
			// "in-C first PCM" timestamp even though the producer side
			// cannot reach Go directly.
			if tr != nil && log != nil {
				if ns := uint64(C.voicego_rb_first_write_ns(ctx)); ns != 0 {
					firstAt := time.Unix(0, int64(ns))
					dt := firstAt.Sub(tr.t0)
					log.Info("trace.firstchunk",
						"id", tr.id,
						"stage", "first_pcm_callback",
						"dt_us", dt.Microseconds(),
						"note", "C-side wall-clock; emitted after synth returned",
					)
				}
			}
			return nil
		})
		if err != nil {
			// Executor stopped before/during dispatch — surface as failure.
			// ENS_OK is 0; -1 is outside the espeak_ng_STATUS enum and is
			// mapped by mapEspeakNgError into ErrEspeakSynth.
			h.status.Store(-1)
			// Mark both cancelled (wakes a producer parked in
			// voicego_rb_write_blocking) and eos (wakes a consumer parked on
			// eos && empty). Without eos the consumer polls forever because
			// no synth callback ever ran to publish completion.
			h.finishSynthStatus(-1)
		}
	}(text)

	return h, nil
}

// finishSynthStatus signals ringbuffer completion when the synchronous native
// espeak_ng_Synthesize call returns a non-OK status. A rejected synth can
// return non-OK WITHOUT ever invoking the synth callback (so no wav==NULL
// completion arrives); without setting eos here the consumer would poll
// (eos && empty) until the dispatcher's wedge timer fires. Setting cancelled
// too matches the submit-error path and unblocks any producer parked in
// voicego_rb_write_blocking. OK status is a no-op: the callback owns eos.
func (h *realHandle) finishSynthStatus(st int) {
	if st == int(C.ENS_OK) || h.ctx == nil {
		return
	}
	C.voicego_rb_set_cancelled(h.ctx)
	C.voicego_rb_set_eos(h.ctx)
}

// statusErr maps the recorded native synth status to a Go error (nil on
// ENS_OK). The executor body stores status before finishSynthStatus publishes
// eos, so a consumer that observed eos sees the final status. synchronize()
// returns the same error for the serializer-side diagnostic.
func (h *realHandle) statusErr() error {
	st := int(h.status.Load())
	if st == int(C.ENS_OK) {
		return nil
	}
	return mapEspeakNgError(st, "espeak_ng_Synthesize")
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
	return h.statusErr()
}

func (b *realBackend) cancel() error {
	// COOPERATIVE CANCEL via the ringbuffer flag ONLY. Returning 1 from
	// the synth callback (the cancel_sidecar path) was tried and empirically
	// regresses the stateful-stress harness: under 40% CANCEL ratio + voice
	// alternation, libespeak-ng-1.52 enters a zero-amplitude band for
	// hundreds of cycles before recovering. The ringbuffer-flag path
	// (pre-threadfix behaviour) keeps the run silence-free across 500
	// cycles. The synth still completes naturally — every subsequent
	// voicego_rb_write_blocking inside the callback returns immediately
	// because the cancelled flag is set, so the callback drains its
	// remaining work without blocking. No espeak_ng_Cancel is called from
	// outside the executor thread.
	b.mu.Lock()
	h := b.active
	b.mu.Unlock()
	if h != nil && h.ctx != nil {
		C.voicego_rb_set_cancelled(h.ctx)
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
	// Raise the ringbuffer cancel flag so any callback parked on a
	// voicego_rb_write_blocking observes shutdown and returns immediately,
	// then JOIN the dispatcher before freeing ctx/buf (the executor's synth
	// call dereferences both for its entire run; freeing earlier is a
	// use-after-free). On the normal path synchronize() already joined
	// synthDone, so the channel-receive is non-blocking. We deliberately do
	// NOT raise cancel_sidecar — the sidecar callback-abort path empirically
	// corrupts libespeak-ng-1.52 state across cycles (see cancel()).
	if rh.ctx != nil {
		C.voicego_rb_set_cancelled(rh.ctx)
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
	n := C.voicego_rb_read(h.ctx, (*C.uchar)(unsafe.Pointer(&dst[0])), C.size_t(len(dst)))
	return int(n)
}

func (h *realHandle) eos() bool {
	if h.ctx == nil {
		return true
	}
	return C.voicego_rb_eos(h.ctx) != 0
}

func (h *realHandle) empty() bool {
	if h.ctx == nil {
		return true
	}
	return C.voicego_rb_empty(h.ctx) != 0
}

func (h *realHandle) dropped() uint64 {
	if h.ctx == nil {
		return 0
	}
	return uint64(C.voicego_rb_dropped(h.ctx))
}

// popMark drains one mark, converting espeak-ng's ms audio_position to a PCM byte
// offset within the utterance at the engine sample rate.
func (h *realHandle) popMark() (markEvent, bool) {
	if h.ctx == nil {
		return markEvent{}, false
	}
	var cm C.voicego_mark_t
	if C.voicego_rb_pop_mark(h.ctx, &cm) == 0 {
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
