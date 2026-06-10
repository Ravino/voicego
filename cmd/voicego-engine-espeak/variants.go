package main

// expandWithVariants returns the classic espeak catalogue cross-multiplied by
// the engine's !v/ variant overlays.
//
// Why this exists: classic espeak (libespeak.so.1) is a FORMANT synthesizer.
// The base catalogue (`espeak_ListVoices(NULL)`) reports one default voice per
// language phonetics file (russian, default for English, german, ...). The
// !v/ directory holds ~19 timbre/pitch overlays (m1..m7, f1..f5, klatt*,
// whisper, croak) that the espeak C API will combine with ANY base voice via
// the "<lang>+<variant>" SetVoiceByName syntax.
//
// CLEAN-NAME CONTRACT (2026-06-07): the voiceInfo emitted for a variant entry
// carries the CLEAN, USER-FACING variant name in BOTH Name and Variant fields
// (e.g. {Name:"f3", Variant:"f3", Language:"ru"}). The Variant field is
// load-bearing — it is what the engine's resolveVoice consults to reconstruct
// the espeak-native "<lang>+<variant>" form at SetVoiceByName time. This
// replaces the prior {Name:"russian+f3", ...} encoding, which leaked the
// concatenation into Orca's Voice Family dropdown as redundant garbage like
// "russian+f3". The base voice (one per language) still appears with its
// internal name (e.g. "russian") and Variant="" — it is the language default.
// Wire format unchanged: dispatcher sends SET LANGUAGE ru + SET
// SYNTHESIS_VOICE f3; the plugin's resolveVoice maps that to "ru+f3" for
// espeak_SetVoiceByName via the catalog-confirmed Variant field on the matched
// voice.
//
// Ordering: bases come first, then base×variant pairs in (base, variant)
// order. Returned slice is freshly allocated so callers own it.
//
// Empty inputs: a nil/empty variants slice yields the bases unchanged.
func expandWithVariants(bases, variants []voiceInfo) []voiceInfo {
	if len(variants) == 0 {
		out := make([]voiceInfo, len(bases))
		copy(out, bases)
		return out
	}
	out := make([]voiceInfo, 0, len(bases)*(1+len(variants)))
	out = append(out, bases...)
	for _, b := range bases {
		if b.Language == "" || b.Language == variantLangTag {
			continue
		}
		for _, v := range variants {
			out = append(out, voiceInfo{
				Name:     v.Name, // CLEAN variant name (e.g. "f3", "klatt").
				Language: b.Language,
				Variant:  v.Name, // load-bearing: resolveVoice reconstructs "<lang>+<variant>".
				Gender:   v.Gender,
			})
		}
	}
	return out
}

// variantLangTag is the pseudo-language classic espeak reports for entries
// under voices/!v/. Used to recognise and skip them in expandWithVariants's
// base set.
const variantLangTag = "variant"
