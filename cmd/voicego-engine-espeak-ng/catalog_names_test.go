package main

import (
	"testing"
	"unicode"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

func TestSanitizeVoiceName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"English (America)", "English_(America)"},
		{"Chinese (Cantonese, latin as Jyutping)", "Chinese_(Cantonese,_latin_as_Jyutping)"},
		{"Cherokee ", "Cherokee"},
		{"  leading and\ttabs\nnewlines ", "leading_and_tabs_newlines"},
		{"Russian", "Russian"},
		{"default", "default"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := sanitizeVoiceName(tc.in); got != tc.want {
			t.Errorf("sanitizeVoiceName(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if got := sanitizeVoiceName(tc.want); got != tc.want {
			t.Errorf("sanitizeVoiceName not idempotent on %q: got %q", tc.want, got)
		}
	}
}

func TestNewCatalog_SanitizesAndMapsNativeBase(t *testing.T) {
	cat := newCatalog([]voiceInfo{
		{Name: "English (America)", Language: "en-us", Gender: "male"},
		{Name: "Cherokee ", Language: "chr-US-Qaaa-x-west", Gender: "male"},
		{Name: "f3", Language: "en-us", Variant: "f3", Gender: "female"},
	}, 22050)
	vs := cat.listVoices("en-us")
	if len(vs) == 0 || vs[0].GetName() != "English_(America)" {
		t.Fatalf("base voice = %v, want sanitized English_(America)", vs)
	}
	for _, v := range cat.listVoices("") {
		for _, r := range v.GetName() {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				t.Errorf("catalog name %q contains whitespace/control", v.GetName())
			}
		}
	}
	if !cat.hasVoice("English_(America)") || cat.hasVoice("English (America)") {
		t.Errorf("hasVoice must index the sanitized catalog name only")
	}
	if got := cat.nativeBaseName("English_(America)"); got != "English (America)" {
		t.Errorf("nativeBaseName(English_(America)) = %q, want %q", got, "English (America)")
	}
	if got := cat.nativeBaseName("Cherokee"); got != "Cherokee " {
		t.Errorf("nativeBaseName(Cherokee) = %q, want raw %q", got, "Cherokee ")
	}
	if got := cat.nativeBaseName("f3"); got != "" {
		t.Errorf("nativeBaseName(variant f3) = %q, want empty", got)
	}
}

func TestCatalogConformanceWithWhitespaceAndDuplicateBases(t *testing.T) {
	// Mirror the real espeak-ng catalog findings: whitespace display names,
	// two `yue` base voices sharing one canonical language, and variant
	// expansion.
	expanded := expandWithVariants(
		[]voiceInfo{
			{Name: "English (America)", Language: "en-us", Gender: "male"},
			{Name: "Cherokee ", Language: "chr-US-Qaaa-x-west", Gender: "male"},
			{Name: "Chinese (Cantonese)", Language: "yue", Gender: "male"},
			{Name: "Chinese (Cantonese, latin as Jyutping)", Language: "yue", Gender: "male"},
		},
		[]voiceInfo{{Name: "f3", Language: variantLangTag, Gender: "female"}},
	)
	cat := newCatalog(expanded, 22050)
	issues := enginesdk.ValidateCatalog(&enginev1.EngineInfo{
		Name:            "espeak-ng",
		DefaultVoice:    "English_(America)",
		DefaultLanguage: "en-US",
	}, cat.listLanguages(), cat.listVoices(""))
	if len(issues) != 0 {
		t.Fatalf("catalog conformance issues: %v", issues)
	}
}

func TestConfigNormalizesDefaultVoice(t *testing.T) {
	p, err := (Config{DefaultVoice: "English (America)"}).normalize(map[string]bool{})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if p.defaultVoice != "English_(America)" {
		t.Errorf("defaultVoice = %q, want %q", p.defaultVoice, "English_(America)")
	}
}
