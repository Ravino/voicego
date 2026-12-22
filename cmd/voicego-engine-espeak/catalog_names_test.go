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
		{"russian", "russian"},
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
		{Name: "Test Voice", Language: "ru", Gender: "male"},
		{Name: "f3", Language: "ru", Variant: "f3", Gender: "female"},
	}, 22050)
	if got := cat.listVoices("ru")[0].GetName(); got != "Test_Voice" {
		t.Fatalf("base voice name = %q, want Test_Voice", got)
	}
	for _, v := range cat.listVoices("") {
		for _, r := range v.GetName() {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				t.Errorf("catalog name %q contains whitespace/control", v.GetName())
			}
		}
	}
	if !cat.hasVoice("Test_Voice") || cat.hasVoice("Test Voice") {
		t.Errorf("hasVoice must index the sanitized catalog name only")
	}
	if got := cat.nativeBaseName("Test_Voice"); got != "Test Voice" {
		t.Errorf("nativeBaseName(Test_Voice) = %q, want %q", got, "Test Voice")
	}
	if got := cat.nativeBaseName("Test Voice"); got != "Test Voice" {
		t.Errorf("nativeBaseName(raw) = %q, want %q", got, "Test Voice")
	}
	if got := cat.nativeBaseName("f3"); got != "" {
		t.Errorf("nativeBaseName(variant f3) = %q, want empty", got)
	}
}

func TestCatalogConformanceWithDuplicateBases(t *testing.T) {
	// Mirror the real classic espeak `fa` shape: two base voices share one
	// canonical language and the variant overlay set is expanded once.
	expanded := expandWithVariants(
		[]voiceInfo{
			{Name: "default", Language: "en", Gender: "male"},
			{Name: "Persian+English-UK", Language: "fa", Gender: "male"},
			{Name: "Persian+English-US", Language: "fa", Gender: "male"},
		},
		[]voiceInfo{{Name: "female2", Language: variantLangTag, Gender: "female"}},
	)
	cat := newCatalog(expanded, 22050)
	issues := enginesdk.ValidateCatalog(&enginev1.EngineInfo{
		Name:            "espeak",
		DefaultVoice:    "default",
		DefaultLanguage: "en",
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
