package main

import (
	"sort"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// catalog is the engine's cached, WIRE-code-keyed view of the RHVoice voice
// catalogue. It is built ONCE in rhvoiceEngine.init (RHVoice can only enumerate
// its voices after RHVoice_new_tts_engine) and is read-only thereafter, so
// Languages / Voices / hasLanguage / hasVoice are lock-free cached reads.
//
// Wire-code mapping: RHVoice reports the WIRE language code per voice directly
// ("ru", "en") via RHVoice_voice_info.language, plus a country code ("RU",
// "US"). We use that language tag as the wire code clients speak and carry the
// country into Language.name (human label). Voice.name stays the RHVoice
// voice-profile name (e.g. "Aleksandr") so the serializer hands it straight to
// RHVoice_synth_params.voice_profile; Voice.language carries the wire code.
//
// defaultSampleRate is the catalogue-advertised per-voice rate (the EngineInfo
// default-format rate). It is the rate the AudioChunk uses BEFORE RHVoice's
// set_sample_rate callback has reported the real per-synth rate; the wire is
// authoritative per chunk (§2.1), so the value RHVoice reports at synth time —
// surfaced via synthHandle.sampleRate — overrides this on every PCM chunk.
// voiceInfo is the backend-shape view of one RHVoice voice. Name is the RHVoice
// voice-profile name (handed straight to RHVoice_synth_params.voice_profile);
// Language is the WIRE code RHVoice reports directly ("ru", "en"); Country is
// the optional region code ("RU", "US").
type voiceInfo struct {
	Name     string
	Language string
	Country  string
	Gender   string
}

type catalog struct {
	languages         []*enginev1.Language
	voicesByLang      map[string][]*enginev1.Voice
	allVoices         []*enginev1.Voice
	defaultSampleRate uint32
}

// newCatalog builds a catalog from the backend's voiceInfo list at the engine's
// advertised default sample rate. Built once; never mutated after return.
func newCatalog(infos []voiceInfo, defaultSampleRate uint32) *catalog {
	c := &catalog{
		voicesByLang:      make(map[string][]*enginev1.Voice, len(infos)),
		allVoices:         make([]*enginev1.Voice, 0, len(infos)),
		defaultSampleRate: defaultSampleRate,
	}
	seenLang := make(map[string]struct{}, len(infos))
	for _, in := range infos {
		lang := apitypes.NormalizeLanguageTag(in.Language)
		v := &enginev1.Voice{
			Name:       in.Name,
			Language:   lang,       // canonical WIRE code
			Variant:    in.Country, // RHVoice region code as the sub-voice tag
			Gender:     in.Gender,
			SampleRate: defaultSampleRate,
		}
		c.allVoices = append(c.allVoices, v)
		if lang == "" {
			continue
		}
		c.voicesByLang[lang] = append(c.voicesByLang[lang], v)
		if _, dup := seenLang[lang]; !dup {
			seenLang[lang] = struct{}{}
			c.languages = append(c.languages, &enginev1.Language{Code: lang, Name: in.Country})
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

// hasVoice reports whether the engine has the named RHVoice profile. The voice
// name is searched across ALL languages — RHVoice profile names are globally
// unique ids, and a request may carry a voice without its language.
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
