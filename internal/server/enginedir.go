package server

import (
	"sort"

	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
)

// EngineDirectory is the server's read-only view of the engine-plugin supervisor
// (Phase 4.4) for the SSIP catalog verbs (X-ENGINES / X-LANGUAGES / X-VOICES /
// LIST OUTPUT_MODULES / LIST SYNTHESIS_VOICES / LIST LANGUAGES) and the SET
// OUTPUT_MODULE background spawn. The server accepts this interface (not the
// concrete supervisor) so it does not import the plugin package; cmd/voicegod
// adapts the live supervisor to it.
//
// All reads are CACHED snapshots (SPEC_V2 §7.6) — no gRPC call on the SSIP
// catalog hot path. The directory is consulted at verb time (not frozen at boot)
// so a lazy engine's catalog appears after its first spawn and a DEAD engine
// stays listed with its last-known catalog (§7.6, §7.7, D-V2-5).
type EngineDirectory interface {
	// Engines returns the managed engine names, sorted (SPEC_V2 §7.2).
	Engines() []string
	// Catalog returns the cached catalog for the named engine, or ok=false for
	// an unknown engine. A never-spawned lazy engine returns a non-nil entry
	// whose Languages/Voices are empty (§7.7); a DEAD engine returns its
	// last-known catalog (§7.6).
	Catalog(name string) (cat EngineCatalogSnapshot, ok bool)
	// IsExcluded reports whether the engine is EXCLUDED (boot/first-spawn
	// validation failure) — excluded engines are absent from X-ENGINES / LIST
	// OUTPUT_MODULES (§7.2, §7.7). An unknown name is treated as not excluded
	// (it simply won't appear in Engines()).
	IsExcluded(name string) bool
	// KickSpawn triggers a NON-BLOCKING background spawn of a lazy engine
	// (SPEC_V2 §3.1) — the SET OUTPUT_MODULE 216-instant path uses this so the
	// cold start overlaps the gap before the first SPEAK. A no-op for an
	// already-spawned/terminal/unknown engine.
	KickSpawn(name string) error
}

// EngineCatalogSnapshot is the server's projection of one plugin's cached
// catalog (the enginehost.Catalog, projected to the proto types the SSIP verbs
// render). It carries no reference to the live plugin.
type EngineCatalogSnapshot struct {
	// Languages is the engine's cached language list (nil for a never-spawned
	// lazy engine, §7.7).
	Languages []*enginev1.Language
	// Voices is the engine's cached voice list (nil for a never-spawned lazy
	// engine). Each voice carries its own Language for X-VOICES filtering.
	Voices []*enginev1.Voice
	// DefaultVoice / DefaultLanguage are the plugin's per-config defaults,
	// reported in EngineInfo (v2.0.3, Bug #6). Used by enqueueSpeak's
	// catalog-aware fallback to map invalid client requests onto something the
	// plugin can actually synth, instead of forwarding garbage and getting a
	// 502 (or a NULL from a C library wrapper — the RHVoice "Russian" case
	// from real-Orca testing 2026-05-31). Empty = "no plugin override; the
	// global [defaults] section is the final source of truth".
	DefaultVoice    string
	DefaultLanguage string
	// DefaultVoiceByLang is the host-derived per-language default voice map
	// (Fix #2 hotfix, 2026-06-03). Key is a wire lang code OR its 2-letter
	// primary tag; value is the catalog Voice.name. Built host-side from the
	// Voices slice (proto stays stable). Consulted by defaultVoiceForLanguage
	// to answer "client SETs LANGUAGE=en but the catalog only has en-us /
	// en-gb" without falling through to the global DefaultVoice (the previous
	// Fix #2 substituted espeak-ng's DefaultVoice="Russian" + req_lang="ru"
	// for an English-speaking client — 5/40 SPEAKs in the params-matrix).
	DefaultVoiceByLang map[string]string

	// VoiceNameSet / VoiceLangsByName / VoiceNameToLang / LanguageSet are the
	// host-derived O(1) lookup indexes hasVoice / hasLanguage / voiceLanguage
	// consult. Built ONCE in internal/plugin at handshake (enginehost.Catalog
	// fields) and forwarded through engineDirAdapter.Catalog without copying.
	//
	// All four MAY be nil — production callers go through engineDirAdapter
	// which always forwards non-nil maps, but tests construct
	// EngineCatalogSnapshot literals directly, in which case the lookup
	// methods transparently fall back to scanning Voices / Languages. That
	// fallback is the ONLY reason these are exported as plain map fields
	// rather than wired through a constructor — keeping existing test
	// fixtures source-compatible.
	//
	// Hot-path motivation: voice_set="full" on espeak-ng = ~14 700 voices
	// (140 languages × 105 variants). gorca's lang_switch path SETs
	// SYNTHESIS_VOICE per keystroke, hitting hasVoice every time; pprof on
	// 2026-06-07 attributed 12 % cum CPU to the server-side linear scan
	// even after the plugin-side catalog.nameSet fix landed.
	//
	// Shapes:
	//   VoiceNameSet[name]    : every voice name in the catalog.
	//   VoiceLangsByName[name]: set of languages each voice name appears under.
	//   VoiceNameToLang[name] : first language seen for the name (catalogue
	//                           order — matches the legacy voiceLanguage
	//                           "first hit wins" tiebreaker).
	//   LanguageSet[code]     : every Language.Code plus every Voice.Language.
	VoiceNameSet     map[string]struct{}
	VoiceLangsByName map[string]map[string]struct{}
	VoiceNameToLang  map[string]string
	LanguageSet      map[string]struct{}

	// ProtocolMinor and Caps are the plugin's advertised EngineInfo version
	// and capability bits, projected so SPEAK-time resolution can decide
	// whether the engine itself can resolve VOICE_TYPE. Both are zero/nil for
	// a never-spawned lazy engine (and for fixtures that do not set them);
	// supportsVoiceType treats that unknown state conservatively as NOT
	// delegated (ADR-0014 §2.2/§2.4) so the host applies its fallback tier on
	// the first SPEAK until the catalog is cached.
	ProtocolMinor uint32
	Caps          *enginev1.Capabilities

	// DefaultPunctuation is the effective engine plugin's configured default
	// punctuation mode, projected from EngineInfo.default_punctuation (protocol
	// MINOR 3+) as a canonical wire token none|some|most|all. Empty means
	// unknown/unspecified (lazy uncached engine, old-minor plugin, invalid
	// token, or plugin default empty); GET PUNCTUATION then falls back to
	// "none" (ADR-0014 §2.5/§3.3).
	DefaultPunctuation string
}

// supportsVoiceType reports whether the host should leave Voice empty and let
// the plugin resolve a symbolic VOICE_TYPE itself. That requires advertised
// EngineInfo metadata (ProtocolMinor >= 2 and Capabilities.supports_voice_type).
// Unknown/lazy metadata (zero snapshot: ProtocolMinor 0, Caps nil) returns
// false conservatively: the first SPEAK to an uncached lazy engine uses the
// host language/default-voice tier while still forwarding VoiceType, and the
// next SPEAK after the catalog is cached follows the advertised capability
// (ADR-0014 §2.4). An older plugin or an engine that does not implement
// voice_type also returns false.
func (c EngineCatalogSnapshot) supportsVoiceType() bool {
	return c.ProtocolMinor >= 2 && c.GetCaps().GetSupportsVoiceType()
}

// canonicalPunctuationToken validates a punctuation token against the
// canonical wire vocabulary (none|some|most|all). It returns the canonical
// token and true when valid, or "" and false otherwise. Invalid tokens from a
// buggy plugin are ignored (GET falls back to "none"); enginetest/lint catch
// them (ADR-0014 §2.5).
func canonicalPunctuationToken(tok string) (string, bool) {
	if tok == "" {
		return "", false
	}
	p, ok := types.ParsePunctuation(tok)
	if !ok {
		return "", false
	}
	return p.String(), true
}

// GetCaps is a nil-safe accessor for the projected capability bits.
func (c EngineCatalogSnapshot) GetCaps() *enginev1.Capabilities {
	if c.Caps == nil {
		return nil
	}
	return c.Caps
}

// voicesForLanguage returns the snapshot's voices whose Language matches code
// (catalogue order preserved). Used by X-VOICES.
func (c EngineCatalogSnapshot) voicesForLanguage(code string) []*enginev1.Voice {
	if code == "" {
		return nil
	}
	out := make([]*enginev1.Voice, 0, len(c.Voices))
	for _, v := range c.Voices {
		if types.MatchLanguage(v.GetLanguage(), code) {
			out = append(out, v)
		}
	}
	return out
}

// hasVoice reports whether voice name exists in this catalog, optionally
// constrained to a specific language. lang="" matches any language. Used by
// enqueueSpeak's catalog-aware fallback (v2.0.3, Bug #5/#6) to decide whether
// to substitute the plugin's default before dispatch.
//
// O(1) when the snapshot carries the host-derived indexes (production path);
// falls back to a linear scan over Voices when constructed by a test fixture
// without indexes (the empty-snapshot literal pattern in fakes_test).
func (c EngineCatalogSnapshot) hasVoice(name, lang string) bool {
	if name == "" {
		return false
	}
	if lang == "" {
		if c.VoiceNameSet != nil {
			_, ok := c.VoiceNameSet[name]
			return ok
		}
		for _, v := range c.Voices {
			if v.GetName() == name {
				return true
			}
		}
		return false
	}
	if c.VoiceLangsByName != nil {
		langs, ok := c.VoiceLangsByName[name]
		if !ok {
			return false
		}
		// Exact-match fast path: the catalog key already matches the requested
		// tag verbatim, so no canonicalisation is needed (the result would be
		// identical to the normalised lookup below).
		if _, ok := langs[lang]; ok {
			return true
		}
		normLang := types.NormalizeLanguageTag(lang)
		if normLang == "" {
			return false
		}
		if _, ok := langs[normLang]; ok {
			return true
		}
		for catLang := range langs {
			if types.MatchLanguage(catLang, normLang) {
				return true
			}
		}
		return false
	}
	normLang := types.NormalizeLanguageTag(lang)
	if normLang == "" {
		return false
	}
	for _, v := range c.Voices {
		if v.GetName() != name {
			continue
		}
		if types.MatchLanguage(v.GetLanguage(), normLang) {
			return true
		}
	}
	return false
}

// hasLanguage reports whether the snapshot lists the wire language code (either
// in the language list or via a voice carrying it).
//
// O(1) when the host-derived LanguageSet is present (production path); falls
// back to a two-slice linear scan otherwise.
func (c EngineCatalogSnapshot) hasLanguage(code string) bool {
	if code == "" {
		return false
	}
	if c.LanguageSet != nil {
		// Exact-match fast path: avoids canonicalisation when the catalog
		// already carries the requested code verbatim.
		if _, ok := c.LanguageSet[code]; ok {
			return true
		}
		norm := types.NormalizeLanguageTag(code)
		if norm == "" {
			return false
		}
		if _, ok := c.LanguageSet[norm]; ok {
			return true
		}
		// Primary-tag fallback: "en" matches "en-US"/"en-us"; a region-less
		// catalog tag "en" matches a requested "en-US". Full normalized codes
		// with differing regions ("en-GB" vs "en-US") still miss.
		for catLang := range c.LanguageSet {
			if types.MatchLanguage(catLang, norm) {
				return true
			}
		}
		return false
	}
	norm := types.NormalizeLanguageTag(code)
	if norm == "" {
		return false
	}
	for _, l := range c.Languages {
		if types.MatchLanguage(l.GetCode(), norm) {
			return true
		}
	}
	for _, v := range c.Voices {
		if types.MatchLanguage(v.GetLanguage(), norm) {
			return true
		}
	}
	return false
}

// voiceLanguage returns the catalog language of the named voice, or "" if no
// voice with that name exists in the snapshot. Added 2026-06-03 (Fix #2) for
// the per-voice-language realignment branch in enqueueSpeak: when the client
// names a voice the catalog has but voicegod's prior lang substitution would
// have lost its language, this method lets the resolver adopt the voice's own
// catalog language so the (voice, lang) pair shipped to the plugin is
// internally consistent.
//
// Catalogue order is preserved: if the same name appears under multiple
// languages (uncommon but legal — piper voices are unique by .onnx stem, but
// espeak-ng has a few aliases), the FIRST entry wins, matching the same
// "first-scan-wins" policy as defaultVoiceForLanguage.
func (c EngineCatalogSnapshot) voiceLanguage(name string) string {
	if name == "" {
		return ""
	}
	if c.VoiceNameToLang != nil {
		if lang, ok := c.VoiceNameToLang[name]; ok {
			return types.NormalizeLanguageTag(lang)
		}
		// Index is authoritative when present — a name absent from
		// VoiceNameToLang is absent from Voices (both are populated from the
		// same handshake-time scan). Returning "" matches the legacy loop's
		// fall-through.
		return ""
	}
	for _, v := range c.Voices {
		if v.GetName() == name {
			return types.NormalizeLanguageTag(v.GetLanguage())
		}
	}
	return ""
}

// defaultVoiceForLanguage returns the catalog's per-language default voice for
// the wire language code, or "" if the catalog has no voice that can answer
// the request (neither under the exact code nor under its 2-letter primary tag
// prefix). Added 2026-06-03 (Fix #2 piper); extended 2026-06-03 (Fix #2 hotfix
// for espeak-ng regression) to consult the host-derived DefaultVoiceByLang map
// so a "client SETs LANGUAGE=en but catalog only has en-us / en-gb" request no
// longer falls through to the global DefaultVoice ("Russian" on espeak-ng).
//
// Selection policy (in order):
//  1. DefaultVoiceByLang exact-code hit (e.g. "en-US" → en_US-amy-low).
//  2. DefaultVoiceByLang prefix hit (e.g. "en" → first voice whose primary
//     tag is "en" — the host pre-indexes both codes at handshake).
//  3. Legacy Voices scan: first voice whose Language matches exactly.
//
// The map-based path is preferred (O(1) lookup, deterministic across boots —
// the host builds it in catalogue order); the legacy slice scan is the same
// behaviour the v2.0.3 cut shipped, kept as a safety net for snapshots built
// by callers that did not populate DefaultVoiceByLang (older tests, the
// noopEngineDirectory's zero-value snapshot).
//
// This is a best-effort "give the user SOMETHING in their language" — the
// plugin's global DefaultVoice still wins when no per-lang match exists at
// all (e.g. client SETs LANGUAGE=xx-XX that the catalog has no voice for).
func (c EngineCatalogSnapshot) defaultVoiceForLanguage(code string) string {
	if code == "" {
		return ""
	}
	norm := types.NormalizeLanguageTag(code)
	if norm == "" {
		return ""
	}
	if v, ok := c.DefaultVoiceByLang[norm]; ok && v != "" {
		return v
	}
	// Prefix lookup: for a region-less request ("en") the host pre-indexes the
	// primary tag, so "en" hits the first "en-*" voice in catalogue order.
	if primary := types.PrimaryLanguageSubtag(norm); primary != "" && primary != norm {
		if v, ok := c.DefaultVoiceByLang[primary]; ok && v != "" {
			return v
		}
	}
	// Fallback scan when the pre-built map is absent or lacks an entry; uses
	// the same case-insensitive/primary-tag rule as hasLanguage.
	for _, v := range c.Voices {
		if types.MatchLanguage(v.GetLanguage(), norm) {
			return v.GetName()
		}
	}
	return ""
}

// languageCodes returns the snapshot's canonical wire language codes in
// catalogue order (duplicates removed), for the X-VOICES unsupported-language
// hint.
func (c EngineCatalogSnapshot) languageCodes() []string {
	codes := make([]string, 0, len(c.Languages))
	seen := make(map[string]struct{}, len(c.Languages))
	for _, l := range c.Languages {
		code := types.NormalizeLanguageTag(l.GetCode())
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		codes = append(codes, code)
	}
	return codes
}

// noopEngineDirectory is the zero-value directory used when no supervisor is
// wired (tests that exercise only the non-catalog verbs). Every method is empty.
type noopEngineDirectory struct{}

func (noopEngineDirectory) Engines() []string { return nil }
func (noopEngineDirectory) Catalog(string) (EngineCatalogSnapshot, bool) {
	return EngineCatalogSnapshot{}, false
}
func (noopEngineDirectory) IsExcluded(string) bool { return false }
func (noopEngineDirectory) KickSpawn(string) error { return nil }

// sortedEngines returns the directory's engine names sorted (defensive copy).
func sortedEngines(d EngineDirectory) []string {
	names := d.Engines()
	out := make([]string, len(names))
	copy(out, names)
	sort.Strings(out)
	return out
}
