package main

import (
	"sort"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// catalog is the engine's cached, WIRE-code-keyed view of the classic espeak
// voice catalogue. It is built ONCE in espeakEngine.init (classic espeak can
// only enumerate its voices after espeak_Initialize) and is read-only
// thereafter, so Languages / Voices / hasLanguage / hasVoice are lock-free
// cached reads.
//
// Wire-code mapping (the Phase-4 lesson): classic espeak names voices with
// engine-INTERNAL identifiers (e.g. lang "ru" → voice "russian", lang "en" →
// voice "default") and reports a language tag per voice. We treat that per-voice
// language tag (already stripped of espeak's leading priority byte by
// primaryLanguage) as the WIRE code clients speak. Voice.name stays the
// engine-internal name so the serializer hands it straight to
// espeak_SetVoiceByName; Voice.language and Language.code carry the wire code.
//
// WIRE-CODE NORMALIZATION (2026-12-19): the C library reports lower-case tags
// ("en-us"), while voicegod forwards canonical BCP-47 tags ("en-US"). Keys are
// canonicalized with apitypes.NormalizeLanguageTag and lookups normalize + fall
// back to apitypes.MatchLanguage.
type catalog struct {
	languages    []*enginev1.Language
	voicesByLang map[string][]*enginev1.Voice
	allVoices    []*enginev1.Voice
	sampleRate   uint32 // stamped onto each Voice.sample_rate (engine native rate)
}

// newCatalog builds a catalog from the backend's voiceInfo list at the engine's
// native sample rate. Built once; never mutated after return.
func newCatalog(infos []voiceInfo, sampleRate uint32) *catalog {
	c := &catalog{
		voicesByLang: make(map[string][]*enginev1.Voice, len(infos)),
		allVoices:    make([]*enginev1.Voice, 0, len(infos)),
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
// Exact canonical bucket wins; otherwise every apitypes.MatchLanguage bucket is
// concatenated in deterministic language order.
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

// findVoice returns the catalogue entry named name under language (canonical
// key first, then apitypes.MatchLanguage).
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
// name is searched across ALL languages — classic espeak voice names are
// globally unique internal ids, and a request may carry a voice without its
// language.
func (c *catalog) hasVoice(voice string) bool {
	if c == nil {
		return false
	}
	for _, v := range c.allVoices {
		if v.GetName() == voice {
			return true
		}
	}
	return false
}
