package main

import apitypes "voicego/pkg/api/types"

// curatedVariants is the default allowlist of !v/ overlays surfaced through
// X-VOICES when voice_set="curated" (Config default). Hand-picked from the
// espeak-ng-data/voices/!v/ tree (104 entries on Debian 13) for the timbre
// coverage that materially helps a screen-reader user without flooding Orca's
// GTK ComboBox:
//
//   - the seven masculine "m" timbres + five feminine "f" timbres — the
//     speech-quality slider's two ends, plus everything between;
//   - the four Klatt formant voices (vintage DECtalk-adjacent, popular with
//     long-time speech users for distinct phoneme texture);
//   - whisper / whisperf (whispered male+female; the only voice family that
//     drops below typical speech amplitude — useful for ambient cues);
//   - Storm (the showy "weather" variant; included so a curious user trying
//     timbres immediately finds one that is obviously different).
//
// COUNT (intentional): 19 entries. The base voice is still emitted ALONGSIDE
// these — so X-VOICES en-us under curated returns 1 base + 19 variants = 20
// entries per language. The owner's directive read "~20"; 20 is on target.
//
// Update procedure: add or remove names here (the SET is the contract — the
// filter does a map lookup). Tests in variants_test.go pin the size + a
// sample of the membership so an accidental change shows up in CI.
var curatedVariants = map[string]struct{}{
	"m1":       {},
	"m2":       {},
	"m3":       {},
	"m4":       {},
	"m5":       {},
	"m6":       {},
	"m7":       {},
	"f1":       {},
	"f2":       {},
	"f3":       {},
	"f4":       {},
	"f5":       {},
	"klatt":    {},
	"klatt2":   {},
	"klatt3":   {},
	"klatt4":   {},
	"whisper":  {},
	"whisperf": {},
	"Storm":    {},
}

// filterCuratedVariants returns variants whose Name is in the curated allowlist,
// preserving order. The full input is returned unchanged when curated==false so
// the "full" voice_set path is a one-branch pass-through.
func filterCuratedVariants(variants []voiceInfo, curated bool) []voiceInfo {
	if !curated || len(variants) == 0 {
		return variants
	}
	out := make([]voiceInfo, 0, len(curatedVariants))
	for _, v := range variants {
		if _, ok := curatedVariants[v.Name]; ok {
			out = append(out, v)
		}
	}
	return out
}

// expandWithVariants returns the espeak-ng catalogue cross-multiplied by the
// engine's !v/ variant overlays.
//
// Why this exists: espeak-ng (and classic espeak) are FORMANT synthesizers. The
// base catalogue (`espeak_ListVoices(NULL)`) reports one default voice per
// language phonetics file (Russian, English_(America), German, ...). The !v/
// directory holds ~100 timbre/pitch overlays (m1..m7, f1..f5, klatt, Storm,
// Linda, Alex, ...) that the espeak C API will combine with ANY base voice via
// the "<lang>+<variant>" SetVoiceByName syntax — verified empirically with
// `espeak-ng -v ru+Alex` / `-v en-us+f3` etc.
//
// CLEAN-NAME CONTRACT (2026-06-07): the voiceInfo emitted for a variant entry
// carries the CLEAN, USER-FACING variant name in BOTH Name and Variant fields
// (e.g. {Name:"Alex", Variant:"Alex", Language:"ru"}). The Variant field is
// load-bearing — it is what the engine's resolveVoice consults to reconstruct
// the espeak-ng-native "<lang>+<variant>" form at SetVoiceByName time. This
// replaces the prior {Name:"Russian+Alex", ...} encoding, which leaked the
// concatenation into Orca's Voice Family dropdown as redundant garbage like
// "russian+Alex" / "English (America)+Adam". The base voice (one per language)
// still appears with its display name (e.g. "Russian") and Variant="" — it is
// the language default. Wire format unchanged: dispatcher sends SET LANGUAGE
// ru + SET SYNTHESIS_VOICE Alex; the plugin's resolveVoice maps that to
// "ru+Alex" for espeak_ng_SetVoiceByName via the catalog-confirmed Variant
// field on the matched voice.
//
// Ordering: bases come first (so the language's default remains voices[0] for
// any caller that just picks the first match), then base×variant pairs in
// (base, variant) order. The returned slice is freshly allocated so callers
// own it.
//
// Empty inputs: a nil/empty variants slice yields the bases unchanged — the
// pre-fix behaviour, preserved for the case where the C library returns no
// variant entries (data directory without !v/ overlays).
func expandWithVariants(bases, variants []voiceInfo) []voiceInfo {
	if len(variants) == 0 {
		out := make([]voiceInfo, len(bases))
		copy(out, bases)
		return out
	}
	out := make([]voiceInfo, 0, len(bases)*(1+len(variants)))
	out = append(out, bases...)
	// Emit each variant set once per CANONICAL language, not once per base
	// entry. Two base voices may share one language: classic espeak has
	// Persian+English-UK and Persian+English-US under `fa`; espeak-ng has
	// Chinese (Cantonese) and Chinese (Cantonese, latin as Jyutping) under
	// `yue`. Cross-multiplying per base emitted every variant twice under
	// that language, violating ADR-0018's same-language uniqueness rule.
	// The first base for a language supplies the emitted Language tag; all
	// bases remain in the catalog as distinct base entries.
	seenLang := make(map[string]struct{}, len(bases))
	for _, b := range bases {
		// Skip bases with no language tag — espeak-ng's "variant"-tagged voices
		// would be among these (their Language == "variant"), and we do NOT
		// want to cross variants with variants.
		if b.Language == "" || b.Language == variantLangTag {
			continue
		}
		key := apitypes.NormalizeLanguageTag(b.Language)
		if key == "" {
			key = b.Language
		}
		if _, dup := seenLang[key]; dup {
			continue
		}
		seenLang[key] = struct{}{}
		for _, v := range variants {
			out = append(out, voiceInfo{
				Name:     v.Name, // CLEAN variant name (e.g. "Alex", "f3").
				Language: b.Language,
				Variant:  v.Name, // load-bearing: resolveVoice reconstructs "<lang>+<variant>".
				Gender:   v.Gender,
			})
		}
	}
	return out
}

// variantLangTag is the pseudo-language espeak-ng reports for entries under
// voices/!v/. Used to recognise and skip them in expandWithVariants's base set.
const variantLangTag = "variant"
