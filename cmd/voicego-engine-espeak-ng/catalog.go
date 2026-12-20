package main

import (
	"sort"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// catalog is the engine's cached, WIRE-code-keyed view of the espeak-ng voice
// catalogue. It is built ONCE in espeakEngine.init (espeak-ng can only enumerate
// its voices after espeak_ng_Initialize) and is read-only thereafter, so
// Languages / Voices / hasLanguage / hasVoice are lock-free cached reads.
//
// Wire-code mapping (the Phase-4 lesson): espeak-ng names voices with
// engine-INTERNAL identifiers (e.g. lang "ru" → voice "russian", lang "en" →
// voice "default") and reports a language tag per voice. We treat that per-voice
// language tag (already stripped of espeak-ng's leading priority byte by
// primaryLanguage) as the WIRE code clients speak. Voice.name stays the
// engine-internal name so the serializer hands it straight to
// espeak_ng_SetVoiceByName; Voice.language and Language.code carry the WIRE code.
//
// WIRE-CODE NORMALIZATION (2026-12-19): espeak-ng reports lower-case variant
// tags ("en-us", "en-gb", "es-419", "en-us-nyc"), while the canonical SSIP wire
// form emitted by voicegod is BCP-47-case ("en-US", "es-419", "en-US-nyc").
// newCatalog canonicalizes every language key with apitypes.NormalizeLanguageTag
// (idempotent), and lookups normalize the query and fall back to
// apitypes.MatchLanguage so canonical wire tags and region-less primary tags
// ("en") resolve the real voices safely.
type catalog struct {
	languages    []*enginev1.Language
	voicesByLang map[string][]*enginev1.Voice
	allVoices    []*enginev1.Voice
	// nameSet is the O(1) lookup index hasVoice consults. Indexes the same
	// allVoices set — built once in newCatalog, read-only thereafter. Without
	// it hasVoice is O(N) over allVoices, which under voice_set="full" can be
	// ~14k entries (140 languages × ~105 variants). Validate fires on every
	// SET SYNTHESIS_VOICE through voicegod, so the saving is per-keystroke
	// during Orca's voice-family dropdown navigation.
	nameSet    map[string]struct{}
	sampleRate uint32 // stamped onto each Voice.sample_rate (engine native rate)
}

// newCatalog builds a catalog from the backend's voiceInfo list at the engine's
// native sample rate. Built once; never mutated after return.
func newCatalog(infos []voiceInfo, sampleRate uint32) *catalog {
	c := &catalog{
		voicesByLang: make(map[string][]*enginev1.Voice, len(infos)),
		allVoices:    make([]*enginev1.Voice, 0, len(infos)),
		nameSet:      make(map[string]struct{}, len(infos)),
		sampleRate:   sampleRate,
	}
	seenLang := make(map[string]struct{}, len(infos))
	for _, in := range infos {
		lang := apitypes.NormalizeLanguageTag(in.Language)
		v := &enginev1.Voice{
			Name:       in.Name,
			Language:   lang, // canonical WIRE code
			Variant:    in.Variant,
			Gender:     in.Gender,
			SampleRate: sampleRate,
		}
		c.allVoices = append(c.allVoices, v)
		if in.Name != "" {
			c.nameSet[in.Name] = struct{}{}
		}
		if lang == "" {
			continue
		}
		c.voicesByLang[lang] = append(c.voicesByLang[lang], v)
		if _, dup := seenLang[lang]; !dup {
			seenLang[lang] = struct{}{}
			c.languages = append(c.languages, &enginev1.Language{Code: lang})
		}
	}
	sort.Slice(c.languages, func(i, j int) bool {
		return c.languages[i].GetCode() < c.languages[j].GetCode()
	})
	return c
}

func (c *catalog) listLanguages() []*enginev1.Language {
	if c == nil {
		return nil
	}
	return c.languages
}

// listVoices returns the voices for the given wire code; "" = all voices.
// The query is normalized and matched with apitypes.MatchLanguage: an exact
// canonical bucket wins, otherwise every matching bucket is concatenated in
// deterministic language order (e.g. "en" matches "en-US" / "en-GB").
func (c *catalog) listVoices(language string) []*enginev1.Voice {
	if c == nil {
		return nil
	}
	if language == "" {
		return c.allVoices
	}
	norm := apitypes.NormalizeLanguageTag(language)
	if norm == "" {
		return nil
	}
	if vs := c.voicesByLang[norm]; len(vs) > 0 {
		return vs
	}
	var out []*enginev1.Voice
	for _, l := range c.languages {
		key := l.GetCode()
		if key == norm || !apitypes.MatchLanguage(key, norm) {
			continue
		}
		out = append(out, c.voicesByLang[key]...)
	}
	return out
}

// hasLanguage reports whether the catalogue has any voice whose canonical
// language matches the requested wire tag (exact normalized key first, then
// apitypes.MatchLanguage, mirroring the host snapshot).
func (c *catalog) hasLanguage(language string) bool {
	if c == nil {
		return false
	}
	norm := apitypes.NormalizeLanguageTag(language)
	if norm == "" {
		return false
	}
	if _, ok := c.voicesByLang[norm]; ok {
		return true
	}
	for key := range c.voicesByLang {
		if apitypes.MatchLanguage(key, norm) {
			return true
		}
	}
	return false
}

// findVoice returns the catalogue entry named name under language, matching
// language by canonical key first and then apitypes.MatchLanguage. It lets
// resolveVoice confirm a (voice, language) pair even when the requested tag is
// canonical ("en-US") or region-less ("en") and the voice lives under a
// region-tagged catalogue key.
func (c *catalog) findVoice(language, name string) *enginev1.Voice {
	if c == nil || name == "" {
		return nil
	}
	norm := apitypes.NormalizeLanguageTag(language)
	if norm == "" {
		return nil
	}
	if vs := c.voicesByLang[norm]; vs != nil {
		for _, v := range vs {
			if v.GetName() == name {
				return v
			}
		}
	}
	for _, l := range c.languages {
		key := l.GetCode()
		if key == norm || !apitypes.MatchLanguage(key, norm) {
			continue
		}
		for _, v := range c.voicesByLang[key] {
			if v.GetName() == name {
				return v
			}
		}
	}
	return nil
}

// hasVoice reports whether the engine has the named (internal) voice. The voice
// name is searched across ALL languages — espeak-ng voice names are globally
// unique internal ids, and a request may carry a voice without its language.
// Backed by nameSet for O(1) lookup; the prior linear scan was the dominant
// cost in Validate under voice_set="full" (~14k allVoices entries).
func (c *catalog) hasVoice(voice string) bool {
	if c == nil {
		return false
	}
	_, ok := c.nameSet[voice]
	return ok
}
