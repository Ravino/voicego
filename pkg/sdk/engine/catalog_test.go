package engine

import (
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func validCatalog() (*enginev1.EngineInfo, []*enginev1.Language, []*enginev1.Voice) {
	info := &enginev1.EngineInfo{
		Name:               "my-engine",
		PluginVersion:      "1.0.0",
		ProtocolVersion:    enginev1.ProtocolVersion,
		ProtocolMinor:      enginev1.ProtocolMinor,
		DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:       "voice-en",
		DefaultLanguage:    "en-US",
		DefaultPunctuation: "none",
	}
	langs := []*enginev1.Language{
		{Code: "en-US", Name: "English (US)"},
		{Code: "ru", Name: "Russian"},
	}
	voices := []*enginev1.Voice{
		{Name: "voice-en", Language: "en-US", Gender: "female", SampleRate: 22050},
		{Name: "voice-ru", Language: "ru", Variant: "variant-1", Gender: "male", SampleRate: 24000},
	}
	return info, langs, voices
}

func TestValidateCatalogValid(t *testing.T) {
	info, langs, voices := validCatalog()
	if issues := ValidateCatalog(info, langs, voices); len(issues) != 0 {
		t.Fatalf("valid catalog reported issues: %v", issues)
	}

	// Empty defaults and default_punctuation are valid; three-digit region
	// subtag / script tags are canonical.
	info2 := &enginev1.EngineInfo{Name: "A", DefaultPunctuation: ""}
	langs2 := []*enginev1.Language{{Code: "zh-Hans-CN"}, {Code: "es-419"}}
	voices2 := []*enginev1.Voice{{Name: "v1", Language: "zh-Hans-CN"}, {Name: "v2", Language: "es-419", Gender: "female"}}
	if issues := ValidateCatalog(info2, langs2, voices2); len(issues) != 0 {
		t.Fatalf("valid minimal catalog reported issues: %v", issues)
	}
	for _, token := range []string{"none", "some", "most", "all"} {
		info3, l3, v3 := validCatalog()
		info3.DefaultPunctuation = token
		if issues := ValidateCatalog(info3, l3, v3); len(issues) != 0 {
			t.Errorf("default_punctuation %q reported issues: %v", token, issues)
		}
	}

	// The same exact voice name in a different canonical language is valid.
	info4, l4, v4 := validCatalog()
	v4 = append(v4, &enginev1.Voice{Name: "voice-en", Language: "ru"})
	if issues := ValidateCatalog(info4, l4, v4); len(issues) != 0 {
		t.Fatalf("cross-language duplicate voice name reported issues: %v", issues)
	}
}

func TestValidateCatalogVoiceNameUniqueness(t *testing.T) {
	newInfo := func() *enginev1.EngineInfo {
		return &enginev1.EngineInfo{
			Name:               "my-engine",
			DefaultVoice:       "f3",
			DefaultLanguage:    "en-US",
			DefaultPunctuation: "none",
		}
	}
	cases := []struct {
		name string
		// langs and voices form the catalog under test.
		langs []*enginev1.Language
		// voices holds at least one catalog entry.
		voices []*enginev1.Voice
		// wantField is the duplicate issue field; empty means no issues.
		wantField string
		// wantSubs must all appear in the duplicate issue's Error() text.
		wantSubs []string
	}{
		{
			name: "cross-language same name valid",
			langs: []*enginev1.Language{
				{Code: "ru", Name: "Russian"},
				{Code: "en-US", Name: "English (US)"},
			},
			voices: []*enginev1.Voice{
				{Name: "f3", Language: "ru", Variant: "f3", SampleRate: 22050},
				{Name: "f3", Language: "en-US", Variant: "f3", SampleRate: 22050},
			},
		},
		{
			name: "primary and region tags with same name valid",
			langs: []*enginev1.Language{
				{Code: "en", Name: "English"},
				{Code: "en-US", Name: "English (US)"},
			},
			voices: []*enginev1.Voice{
				{Name: "f3", Language: "en", SampleRate: 22050},
				{Name: "f3", Language: "en-US", SampleRate: 22050},
			},
		},
		{
			name:  "exact name case-sensitive",
			langs: []*enginev1.Language{{Code: "en-US", Name: "English (US)"}},
			voices: []*enginev1.Voice{
				{Name: "f3", Language: "en-US", SampleRate: 22050},
				{Name: "F3", Language: "en-US", SampleRate: 22050},
			},
		},
		{
			name:  "same language different variants duplicate",
			langs: []*enginev1.Language{{Code: "en-US", Name: "English (US)"}},
			voices: []*enginev1.Voice{
				{Name: "f3", Language: "en-US", Variant: "a", SampleRate: 22050},
				{Name: "f3", Language: "en-US", Variant: "b", SampleRate: 22050},
			},
			wantField: "voices[1].name",
			wantSubs: []string{
				`duplicate voice name "f3"`,
				`for language "en-US"`,
				"already declared at voices[0]",
			},
		},
		{
			name:  "base and variant with same name duplicate",
			langs: []*enginev1.Language{{Code: "en-US", Name: "English (US)"}},
			voices: []*enginev1.Voice{
				{Name: "f3", Language: "en-US", SampleRate: 22050},
				{Name: "f3", Language: "en-US", Variant: "f3", SampleRate: 22050},
			},
			wantField: "voices[1].name",
			wantSubs: []string{
				`duplicate voice name "f3"`,
				`for language "en-US"`,
				"already declared at voices[0]",
			},
		},
		{
			name:  "normalized language collision duplicate",
			langs: []*enginev1.Language{{Code: "en-US", Name: "English (US)"}},
			voices: []*enginev1.Voice{
				{Name: "f3", Language: "en-US", SampleRate: 22050},
				{Name: "f3", Language: "en-us", SampleRate: 22050},
			},
			wantField: "voices[1].name",
			wantSubs: []string{
				`duplicate voice name "f3"`,
				`for language "en-US"`,
				"already declared at voices[0]",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := ValidateCatalog(newInfo(), tc.langs, tc.voices)
			if tc.wantField == "" {
				if len(issues) != 0 {
					t.Fatalf("valid catalog reported issues: %v", issues)
				}
				return
			}
			for _, is := range issues {
				if is.Field != tc.wantField {
					continue
				}
				got := is.Error()
				for _, sub := range tc.wantSubs {
					if !strings.Contains(got, sub) {
						t.Errorf("duplicate issue %q missing %q", got, sub)
					}
				}
				return
			}
			t.Errorf("issues = %v, want duplicate issue on %s", issues, tc.wantField)
		})
	}
}

func TestValidateCatalogNilInfo(t *testing.T) {
	issues := ValidateCatalog(nil, []*enginev1.Language{{Code: "en-US"}}, []*enginev1.Voice{{Name: "v", Language: "en-US"}})
	if len(issues) != 1 || issues[0].Field != "info" || !strings.Contains(issues[0].Message, "nil") {
		t.Fatalf("ValidateCatalog(nil, valid catalogs) = %v, want single info-nil issue", issues)
	}
}

func TestValidateCatalogViolations(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*enginev1.EngineInfo, *[]*enginev1.Language, *[]*enginev1.Voice)
		field   string
		wantSub string
	}{
		{
			name: "empty name",
			mutate: func(info *enginev1.EngineInfo, _ *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				info.Name = ""
			},
			field:   "info.name",
			wantSub: "empty",
		},
		{
			name: "bad name syntax",
			mutate: func(info *enginev1.EngineInfo, _ *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				info.Name = "-bad name"
			},
			field:   "info.name",
			wantSub: "invalid",
		},
		{
			name: "name too long",
			mutate: func(info *enginev1.EngineInfo, _ *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				info.Name = strings.Repeat("a", 65)
			},
			field:   "info.name",
			wantSub: "64 bytes",
		},
		{
			name: "no languages",
			mutate: func(_ *enginev1.EngineInfo, langs *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				*langs = nil
			},
			field:   "languages",
			wantSub: "at least one language",
		},
		{
			name: "nil language entry",
			mutate: func(_ *enginev1.EngineInfo, langs *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				(*langs)[1] = nil
			},
			field:   "languages[1]",
			wantSub: "nil",
		},
		{
			name: "empty language code",
			mutate: func(_ *enginev1.EngineInfo, langs *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				(*langs)[1].Code = ""
			},
			field:   "languages[1].code",
			wantSub: "empty",
		},
		{
			name: "noncanonical language code",
			mutate: func(_ *enginev1.EngineInfo, langs *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				(*langs)[1].Code = "en_us"
			},
			field:   "languages[1].code",
			wantSub: "canonical",
		},
		{
			name: "duplicate language after normalization",
			mutate: func(_ *enginev1.EngineInfo, langs *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				(*langs)[1].Code = "en-us"
			},
			field:   "languages[1].code",
			wantSub: "duplicate",
		},
		{
			name: "no voices",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				*voices = nil
			},
			field:   "voices",
			wantSub: "at least one voice",
		},
		{
			name: "nil voice entry",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[1] = nil
			},
			field:   "voices[1]",
			wantSub: "nil",
		},
		{
			name: "empty voice name",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[0].Name = ""
			},
			field:   "voices[0].name",
			wantSub: "empty",
		},
		{
			name: "voice name whitespace",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[0].Name = "bad voice"
			},
			field:   "voices[0].name",
			wantSub: "whitespace",
		},
		{
			name: "voice name control",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[0].Name = "bad\tvoice"
			},
			field:   "voices[0].name",
			wantSub: "control",
		},
		{
			name: "duplicate voice name in same language",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[1].Name = (*voices)[0].Name
				(*voices)[1].Language = (*voices)[0].Language
			},
			field:   "voices[1].name",
			wantSub: "duplicate",
		},
		{
			name: "duplicate voice name after language normalization",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[1].Name = (*voices)[0].Name
				(*voices)[1].Language = "en-us"
			},
			field:   "voices[1].name",
			wantSub: "duplicate",
		},
		{
			name: "voice empty language",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[0].Language = ""
			},
			field:   "voices[0].language",
			wantSub: "empty",
		},
		{
			name: "voice noncanonical language",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[0].Language = "en_US"
			},
			field:   "voices[0].language",
			wantSub: "canonical",
		},
		{
			name: "voice undeclared language",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[0].Language = "fr-FR"
			},
			field:   "voices[0].language",
			wantSub: "not declared",
		},
		{
			name: "voice variant control",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[1].Variant = "a\nb"
			},
			field:   "voices[1].variant",
			wantSub: "control",
		},
		{
			name: "voice bad gender",
			mutate: func(_ *enginev1.EngineInfo, _ *[]*enginev1.Language, voices *[]*enginev1.Voice) {
				(*voices)[0].Gender = "robot"
			},
			field:   "voices[0].gender",
			wantSub: "robot",
		},
		{
			name: "default voice missing",
			mutate: func(info *enginev1.EngineInfo, _ *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				info.DefaultVoice = "missing"
			},
			field:   "info.default_voice",
			wantSub: "not in the voice catalog",
		},
		{
			name: "default language missing",
			mutate: func(info *enginev1.EngineInfo, _ *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				info.DefaultLanguage = "fr-FR"
			},
			field:   "info.default_language",
			wantSub: "not declared",
		},
		{
			name: "bad default punctuation",
			mutate: func(info *enginev1.EngineInfo, _ *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				info.DefaultPunctuation = "loud"
			},
			field:   "info.default_punctuation",
			wantSub: "none|some|most|all",
		},
		{
			name: "bad default punctuation case",
			mutate: func(info *enginev1.EngineInfo, _ *[]*enginev1.Language, _ *[]*enginev1.Voice) {
				info.DefaultPunctuation = "SOME"
			},
			field:   "info.default_punctuation",
			wantSub: "SOME",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, langs, voices := validCatalog()
			tc.mutate(info, &langs, &voices)
			issues := ValidateCatalog(info, langs, voices)
			if len(issues) == 0 {
				t.Fatalf("expected issue for %s", tc.name)
			}
			found := false
			for _, is := range issues {
				if is.Field != tc.field || !strings.Contains(is.Message, tc.wantSub) {
					continue
				}
				if got := is.Error(); !strings.HasPrefix(got, tc.field+": ") {
					t.Errorf("CatalogIssue.Error() = %q, want %q prefix", got, tc.field+": ")
				}
				found = true
			}
			if !found {
				t.Errorf("issues for %s = %v, want field %q containing %q", tc.name, issues, tc.field, tc.wantSub)
			}
		})
	}
}
