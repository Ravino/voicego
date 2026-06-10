package enginehost

import (
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestBuildDefaultVoiceByLang_PrefixIndexing pins the host-derived map's
// catalogue-order + primary-tag-prefix policy (see Catalog.DefaultVoiceByLang
// docs). The espeak-ng catalog only has region-tagged English voices
// ("en-us", "en-gb"); the bare 2-letter "en" key MUST still answer with the
// first English voice in catalogue order so the session cascade does not
// fall through to the global DefaultVoice on a client request that uses
// LANGUAGE=en (the Fix #2 hotfix regression, 2026-06-03).
func TestBuildDefaultVoiceByLang_PrefixIndexing(t *testing.T) {
	voices := []*enginev1.Voice{
		{Name: "Russian", Language: "ru"},
		{Name: "English_(America)", Language: "en-us"},
		{Name: "English_(Great_Britain)", Language: "en-gb"},
	}
	got := buildDefaultVoiceByLang(voices)

	cases := map[string]string{
		"ru":    "Russian",
		"en-us": "English_(America)",
		"en-gb": "English_(Great_Britain)",
		"en":    "English_(America)", // primary-tag prefix, first English voice wins
	}
	for lang, want := range cases {
		if got[lang] != want {
			t.Errorf("DefaultVoiceByLang[%q]=%q; want %q", lang, got[lang], want)
		}
	}
	// A primary tag is not synthesised when the exact code already covers it.
	if got["ru"] != "Russian" {
		t.Errorf("DefaultVoiceByLang[\"ru\"]=%q; want %q", got["ru"], "Russian")
	}
}

// TestBuildDefaultVoiceByLang_ExactBeatsPrefix asserts that an exact-code hit
// is not clobbered by a later voice that would have provided the same primary
// tag. A catalog containing both "en" (an imaginary umbrella voice) and "en-us"
// must keep "en" → the umbrella voice, not the "en-us" voice — primary-tag
// indexing is a backstop, not an override.
func TestBuildDefaultVoiceByLang_ExactBeatsPrefix(t *testing.T) {
	voices := []*enginev1.Voice{
		{Name: "EnglishGeneric", Language: "en"},
		{Name: "EnglishUS", Language: "en-us"},
	}
	got := buildDefaultVoiceByLang(voices)
	if got["en"] != "EnglishGeneric" {
		t.Errorf("DefaultVoiceByLang[\"en\"]=%q; want %q (exact match must win)",
			got["en"], "EnglishGeneric")
	}
	if got["en-us"] != "EnglishUS" {
		t.Errorf("DefaultVoiceByLang[\"en-us\"]=%q; want %q",
			got["en-us"], "EnglishUS")
	}
}

// TestBuildDefaultVoiceByLang_PiperShape mirrors the piper-shaped catalog the
// pre-hotfix Fix #2 needed: lang codes are "en-US" / "ru-RU", and the bare
// 2-letter primary tag is what Orca sends. The map must answer "en" and "ru"
// with the right voice without the session cascade having to scan Voices.
func TestBuildDefaultVoiceByLang_PiperShape(t *testing.T) {
	voices := []*enginev1.Voice{
		{Name: "en_US-amy-low", Language: "en-US"},
		{Name: "ru_RU-denis-medium", Language: "ru-RU"},
	}
	got := buildDefaultVoiceByLang(voices)
	if got["en-US"] != "en_US-amy-low" {
		t.Errorf("DefaultVoiceByLang[\"en-US\"]=%q; want %q",
			got["en-US"], "en_US-amy-low")
	}
	if got["ru-RU"] != "ru_RU-denis-medium" {
		t.Errorf("DefaultVoiceByLang[\"ru-RU\"]=%q; want %q",
			got["ru-RU"], "ru_RU-denis-medium")
	}
	if got["en"] != "en_US-amy-low" {
		t.Errorf("DefaultVoiceByLang[\"en\"]=%q; want %q",
			got["en"], "en_US-amy-low")
	}
	if got["ru"] != "ru_RU-denis-medium" {
		t.Errorf("DefaultVoiceByLang[\"ru\"]=%q; want %q",
			got["ru"], "ru_RU-denis-medium")
	}
}

// TestBuildDefaultVoiceByLang_EmptyAndNil asserts the function returns a
// non-nil, empty map for empty / nil input so callers can index without a
// nil check.
func TestBuildDefaultVoiceByLang_EmptyAndNil(t *testing.T) {
	for _, in := range [][]*enginev1.Voice{nil, {}} {
		got := buildDefaultVoiceByLang(in)
		if got == nil {
			t.Errorf("buildDefaultVoiceByLang(%v)=nil; want non-nil empty map", in)
		}
		if len(got) != 0 {
			t.Errorf("buildDefaultVoiceByLang(%v)=%v; want empty", in, got)
		}
	}
}

// TestPrimaryLangTag pins the wire-tag → primary-tag normaliser used by
// buildDefaultVoiceByLang's prefix scan.
func TestPrimaryLangTag(t *testing.T) {
	cases := map[string]string{
		"":       "",
		"en":     "en",
		"en-US":  "en",
		"en-us":  "en",
		"EN-US":  "en",
		"ru-RU":  "ru",
		"zh-cmn": "zh",
		"gmw/en": "gmw/en", // no '-' separator → returned lowercased
	}
	for in, want := range cases {
		if got := primaryLangTag(in); got != want {
			t.Errorf("primaryLangTag(%q)=%q; want %q", in, got, want)
		}
	}
}
