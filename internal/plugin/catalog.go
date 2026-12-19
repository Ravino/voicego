package enginehost

import (
	"strings"

	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
)

// Catalog is the immutable per-plugin snapshot the supervisor caches at
// handshake (SPEC_V2 §7.6). X-/LIST verbs read these snapshots — no gRPC call on
// the SSIP catalog hot path. On restart the snapshot is replaced atomically; on
// DEAD the last-known snapshot stays visible (D-V2-5, §7.6). A REGISTERED lazy
// engine has a nil Catalog until first spawn (§7.7).
type Catalog struct {
	// Info is the cached EngineInfo (identity, caps, default format) (§7.1.1).
	Info *enginev1.EngineInfo
	// Languages is the cached language list (§7.1.2).
	Languages []*enginev1.Language
	// Voices is the cached voice list (§7.1.3).
	Voices []*enginev1.Voice
	// Validation is the cascade Validate result (§7.1.4).
	Validation *enginev1.ValidationResult

	// DefaultVoiceByLang is the host-derived per-language default voice id.
	// Computed at handshake from Voices (NOT carried on the wire — proto stays
	// stable at v1 MINOR per §4.4). Key is the BCP-47-ish wire code; value is
	// the catalog Voice.name to use when the client's requested voice is not
	// in the catalog but their requested language IS (or a 2-letter primary
	// tag prefix matches a region-tagged catalog lang).
	//
	// Population policy (catalogue order preserves determinism):
	//   1. First voice with a non-empty Language seen for each EXACT code wins.
	//   2. The 2-letter primary tag prefix is ALSO indexed when not already
	//      bound by an exact match — so a catalog with only "en-US" / "en-GB"
	//      voices still answers "en" with the first English voice seen. This
	//      is the espeak-ng regression fix (catalog has "en-us"/"en-gb"/...,
	//      but Orca SETs LANGUAGE=en bare).
	//
	// The map is read-only after dispenseAndCatalog publishes the snapshot;
	// the cascade in session.go consults it via the EngineCatalogSnapshot
	// projection's defaultVoiceForLanguage helper.
	DefaultVoiceByLang map[string]string

	// VoiceNameSet is the host-derived O(1) index of every Voices[i].Name.
	// Built at handshake; read-only thereafter. Backs the snapshot's
	// hasVoice(name, "") fast path — without it the prior linear scan over
	// Voices was the dominant cost in the session.go cascade under
	// voice_set="full" on espeak-ng (~14k entries). The pprof on
	// gorca's lang_switch hot path attributed 12 % cum CPU to that scan
	// (2026-06-07), even after the plugin-side catalog.nameSet fix —
	// the cost was on the SERVER side, not the plugin side.
	VoiceNameSet map[string]struct{}
	// VoiceLangsByName indexes Voice.Name → set of Voice.Language strings
	// (a nested-map shape, NOT a composite key — keeps the type local to
	// stdlib map types so the server-side snapshot can forward the index by
	// reference without naming a cross-package key struct). Backs the
	// snapshot's hasVoice(name, lang) fast path with a non-empty lang. Same
	// lifecycle as VoiceNameSet.
	VoiceLangsByName map[string]map[string]struct{}
	// VoiceNameToLang maps Voice.Name → the FIRST Voice.Language seen for
	// that name (catalogue order preserves determinism — matches the prior
	// linear-scan "first hit wins" semantics in voiceLanguage). Backs the
	// snapshot's voiceLanguage fast path.
	VoiceNameToLang map[string]string
	// LanguageSet indexes every Language.Code AND every Voices[i].Language,
	// matching the snapshot's hasLanguage semantics (lang exists if the
	// catalog lists it directly OR carries a voice that speaks it).
	LanguageSet map[string]struct{}
}

// buildDefaultVoiceByLang derives the per-language default voice map from the
// catalog's Voices (host-side, see Catalog.DefaultVoiceByLang docs for the
// population policy). Returns a non-nil empty map when voices is empty so the
// snapshot is always safe to index without a nil check.
func buildDefaultVoiceByLang(voices []*enginev1.Voice) map[string]string {
	out := make(map[string]string, len(voices))
	for _, v := range voices {
		name := v.GetName()
		lang := v.GetLanguage()
		if name == "" || lang == "" {
			continue
		}
		norm := types.NormalizeLanguageTag(lang)
		if norm == "" {
			continue
		}
		if _, ok := out[norm]; !ok {
			out[norm] = name
		}
	}
	// Second pass: index the primary 2-letter tag (the part before '-') when
	// no exact entry exists for that tag. We scan in catalogue order so the
	// first voice carrying a given primary tag wins. The primary-tag scan is
	// SEPARATE from the exact-code scan above so an exact match always wins
	// over a prefix match (the espeak-ng "en-us" voice does NOT clobber an
	// existing "en" entry from a different engine — though espeak-ng itself
	// has no "en" voice, so in practice the prefix entry IS what gets used).
	for _, v := range voices {
		name := v.GetName()
		lang := v.GetLanguage()
		if name == "" || lang == "" {
			continue
		}
		norm := types.NormalizeLanguageTag(lang)
		primary := primaryLangTag(norm)
		if primary == "" || primary == norm {
			continue
		}
		if _, ok := out[primary]; !ok {
			out[primary] = name
		}
	}
	return out
}

// buildCatalogIndexes derives the O(1) lookup indexes the SSIP session cascade
// consults on every SET SYNTHESIS_VOICE / SPEAK. Built ONCE at handshake from
// the immutable Languages + Voices slices; never mutated after publish.
//
// All four return maps are non-nil (even when inputs are empty) so callers may
// index them without a nil guard. Catalogue order is preserved for ambiguous
// keys (VoiceNameToLang: first language seen for a duplicated voice name wins),
// matching the legacy linear-scan tiebreakers in EngineCatalogSnapshot.
func buildCatalogIndexes(languages []*enginev1.Language, voices []*enginev1.Voice) (
	nameSet map[string]struct{},
	langsByName map[string]map[string]struct{},
	nameToLang map[string]string,
	langSet map[string]struct{},
) {
	nameSet = make(map[string]struct{}, len(voices))
	langsByName = make(map[string]map[string]struct{}, len(voices))
	nameToLang = make(map[string]string, len(voices))
	langSet = make(map[string]struct{}, len(languages)+len(voices))
	for _, l := range languages {
		if code := types.NormalizeLanguageTag(l.GetCode()); code != "" {
			langSet[code] = struct{}{}
		}
	}
	for _, v := range voices {
		name := v.GetName()
		lang := types.NormalizeLanguageTag(v.GetLanguage())
		if name != "" {
			nameSet[name] = struct{}{}
			if _, ok := nameToLang[name]; !ok {
				// first-scan-wins: matches the prior voiceLanguage loop's
				// "return on the first matching name" tiebreaker.
				nameToLang[name] = lang
			}
		}
		if name != "" && lang != "" {
			langs, ok := langsByName[name]
			if !ok {
				langs = make(map[string]struct{}, 1)
				langsByName[name] = langs
			}
			langs[lang] = struct{}{}
		}
		if lang != "" {
			langSet[lang] = struct{}{}
		}
	}
	return nameSet, langsByName, nameToLang, langSet
}

// primaryLangTag returns the substring of code before the first '-', lowercased.
// "en-US" → "en", "ru-RU" → "ru", "en" → "en", "" → "".
func primaryLangTag(code string) string {
	if code == "" {
		return ""
	}
	if idx := strings.IndexByte(code, '-'); idx > 0 {
		return strings.ToLower(code[:idx])
	}
	return strings.ToLower(code)
}
