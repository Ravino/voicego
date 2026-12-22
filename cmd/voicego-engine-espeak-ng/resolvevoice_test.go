//go:build !espeak_ng_real

// Unit tests for the resolveVoice algorithm — pin the catalog-driven BCP-47
// substitution chain (Debian 13 / espeak-ng 1.52 silent-synth hazard) and the
// clean-name variant contract (variant entries reconstructed to
// "<lang>+<variant>" at SetVoiceByName time).
package main

import "testing"

func makeResolveTestEngine(t *testing.T, defaultVoice string) *espeakEngine {
	t.Helper()
	infos := []voiceInfo{
		{Name: "Russian", Language: "ru"},
		{Name: "English_(America)", Language: "en-us"},
		{Name: "German", Language: "de"},
		// Variant entries: clean Name + load-bearing Variant. resolveVoice
		// reconstructs "<lang>+<variant>" for SetVoiceByName.
		{Name: "Alex", Language: "ru", Variant: "Alex"},
		{Name: "f3", Language: "ru", Variant: "f3"},
		{Name: "klatt", Language: "en-us", Variant: "klatt"},
	}
	cat := newCatalog(infos, 22050)
	return &espeakEngine{
		cfg:     &parsedConfig{defaultVoice: defaultVoice},
		catalog: cat,
	}
}

func TestResolveVoice_BothEmptyReturnsDefault(t *testing.T) {
	e := makeResolveTestEngine(t, "Russian")
	if got := e.resolveVoice("", ""); got != "Russian" {
		t.Errorf("resolveVoice(\"\",\"\") = %q, want %q (cfg.defaultVoice)", got, "Russian")
	}
}

func TestResolveVoice_VoiceEmptyReturnsLang(t *testing.T) {
	e := makeResolveTestEngine(t, "Russian")
	if got := e.resolveVoice("", "ru"); got != "ru" {
		t.Errorf("resolveVoice(\"\",\"ru\") = %q, want %q", got, "ru")
	}
}

func TestResolveVoice_DisplayNameWithLangPrefersLang(t *testing.T) {
	// Owner-reported bug case: SET LANGUAGE ru + SYNTHESIS_VOICE Russian.
	// Catalog confirms the pair; return bare lang ("ru") — the only token
	// that reliably synthesizes on this platform.
	e := makeResolveTestEngine(t, "Russian")
	if got := e.resolveVoice("Russian", "ru"); got != "ru" {
		t.Errorf("resolveVoice(\"Russian\",\"ru\") = %q, want %q (BCP-47 win)", got, "ru")
	}
}

func TestResolveVoice_VariantUnderLangReturnsLangPlusVariant(t *testing.T) {
	// Clean-name contract (2026-06-07): when the catalog confirms (voice,
	// lang) resolves to a variant entry (Variant != ""), resolveVoice
	// reconstructs the espeak-ng-native "<lang>+<variant>" form.
	// SET LANGUAGE ru + SET SYNTHESIS_VOICE Alex produces "ru+Alex" — the
	// only wire form that hits the Russian phonetics × Alex timbre overlay
	// without triggering the silent-synth display-name hazard.
	e := makeResolveTestEngine(t, "Russian")
	if got := e.resolveVoice("Alex", "ru"); got != "ru+Alex" {
		t.Errorf("resolveVoice(\"Alex\",\"ru\") = %q, want %q", got, "ru+Alex")
	}
	if got := e.resolveVoice("f3", "ru"); got != "ru+f3" {
		t.Errorf("resolveVoice(\"f3\",\"ru\") = %q, want %q", got, "ru+f3")
	}
	if got := e.resolveVoice("klatt", "en-us"); got != "en-us+klatt" {
		t.Errorf("resolveVoice(\"klatt\",\"en-us\") = %q, want %q", got, "en-us+klatt")
	}
}

func TestResolveVoice_BaseVoiceNotConcatenated(t *testing.T) {
	// A base voice (Variant=="") under its language returns bare lang — never
	// "lang+<voice>". Regression guard against an accidental concatenation
	// for the language-default voice.
	e := makeResolveTestEngine(t, "Russian")
	if got := e.resolveVoice("Russian", "ru"); got != "ru" {
		t.Errorf("resolveVoice(\"Russian\",\"ru\") = %q, want %q (base voice; no '+')", got, "ru")
	}
	if got := e.resolveVoice("English_(America)", "en-us"); got != "en-us" {
		t.Errorf("resolveVoice base = %q, want %q", got, "en-us")
	}
}

func TestResolveVoice_BCP47VoiceLangEmptyPassesThrough(t *testing.T) {
	e := makeResolveTestEngine(t, "Russian")
	if got := e.resolveVoice("en-us", ""); got != "en-us" {
		t.Errorf("resolveVoice(\"en-us\",\"\") = %q, want %q (bcp47Like passthrough)", got, "en-us")
	}
}

func TestResolveVoice_UnknownVoiceFallsThroughVerbatim(t *testing.T) {
	e := makeResolveTestEngine(t, "Russian")
	if got := e.resolveVoice("klingon", "ru"); got != "klingon" {
		t.Errorf("resolveVoice(\"klingon\",\"ru\") = %q, want %q (legacy fallback)", got, "klingon")
	}
}

// TestCatalogCanonicalWireTags_LowercaseFixture mirrors the REAL espeak-ng
// catalogue shape: the C library reports lower-case tags ("en-us", "en-gb",
// "es-419", "en-us-nyc", "cmn"), while voicegod now forwards canonical BCP-47
// tags ("en-US", "es-419", "en-US-nyc", "cmn"). The catalogue must canonicalize
// its keys and resolveVoice must emit the lower-case espeak-native token so the
// real backend takes the SetVoiceByProperties / dialect+variant path instead of
// falling through to a display name (the silent-synth hazard).
func TestCatalogCanonicalWireTags_LowercaseFixture(t *testing.T) {
	infos := []voiceInfo{
		{Name: "English_(America)", Language: "en-us"},
		{Name: "English_(Great_Britain)", Language: "en-gb"},
		{Name: "English_(America,_New_York_City)", Language: "en-us-nyc"},
		{Name: "Spanish_(Latin_America)", Language: "es-419"},
		{Name: "Mandarin", Language: "cmn"},
		{Name: "klatt", Language: "en-us", Variant: "klatt"},
		{Name: "Alex", Language: "es-419", Variant: "Alex"},
	}
	cat := newCatalog(infos, 22050)

	// Canonical catalogue keys (what the host snapshot receives).
	gotLangs := make(map[string]bool)
	for _, l := range cat.listLanguages() {
		gotLangs[l.GetCode()] = true
	}
	for _, want := range []string{"cmn", "en-GB", "en-US", "en-US-nyc", "es-419"} {
		if !gotLangs[want] {
			t.Errorf("Language.Code %q missing; got %v", want, gotLangs)
		}
	}
	// Canonical and lower-case queries resolve the same bucket.
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"en-US", "English_(America)"},
		{"en-us", "English_(America)"},
		{"EN_us", "English_(America)"},
		{"en-US-nyc", "English_(America,_New_York_City)"},
		{"es-419", "Spanish_(Latin_America)"},
		{"cmn", "Mandarin"},
	} {
		vs := cat.listVoices(tc.query)
		if len(vs) == 0 || vs[0].GetName() != tc.want {
			t.Errorf("listVoices(%q) = %d voices (first %v), want base voice %q first", tc.query, len(vs), vs, tc.want)
		}
		if !cat.hasLanguage(tc.query) {
			t.Errorf("hasLanguage(%q) = false", tc.query)
		}
	}
	if cat.hasLanguage("es-ES") {
		t.Error("hasLanguage(es-ES) = true; es-419 must not match es-ES")
	}
	if cat.hasLanguage("en-GB-extra") {
		t.Error("hasLanguage(en-GB-extra) = true")
	}
	// Region-less primary tag matches every matching bucket.
	if got := len(cat.listVoices("en")); got != 4 { // en-US base+variant, en-GB, en-US-nyc
		t.Errorf("listVoices(en) = %d voices, want 4 (all English buckets)", got)
	}

	e := &espeakEngine{cfg: &parsedConfig{defaultVoice: "English_(America)"}, catalog: cat}
	for _, tc := range []struct {
		voice, lang, want string
	}{
		{"English_(America)", "en-US", "en-us"},
		{"English_(America)", "en-us", "en-us"},
		{"English_(America)", "en", "en-us"},
		{"English_(America)", "EN_us", "en-us"},
		{"klatt", "en-US", "en-us+klatt"},
		{"English_(America,_New_York_City)", "en-US-nyc", "en-us-nyc"},
		{"Spanish_(Latin_America)", "es-419", "es-419"},
		{"Alex", "es-419", "es-419+Alex"},
		{"Mandarin", "cmn", "cmn"},
		{"", "en-US", "en-us"},
		{"", "es-419", "es-419"},
		{"en-US", "", "en-us"},
		{"es-419", "", "es-419"},
	} {
		if got := e.resolveVoice(tc.voice, tc.lang); got != tc.want {
			t.Errorf("resolveVoice(%q,%q) = %q, want %q", tc.voice, tc.lang, got, tc.want)
		}
	}
}

func TestValidate_CanonicalLanguage(t *testing.T) {
	infos := []voiceInfo{
		{Name: "English_(America)", Language: "en-us"},
		{Name: "Russian", Language: "ru"},
	}
	cat := newCatalog(infos, 22050)
	if !cat.hasLanguage("en-US") || !cat.hasLanguage("en-US") {
		t.Error("catalog does not accept canonical en-US")
	}
	if cat.hasLanguage("fr-FR") {
		t.Error("catalog accepts unknown fr-FR")
	}
}

func TestResolveVoice_SanitizedBaseMapsToNativeWithoutLang(t *testing.T) {
	// Real espeak-ng catalog names such as "English (America)" are sanitized
	// to "English_(America)" for the catalog contract. Language-less base
	// selection restores the native display name (which SetVoiceByName accepts)
	// while language-scoped selection keeps the safe BCP-47 token.
	cat := newCatalog([]voiceInfo{{Name: "English (America)", Language: "en-us"}}, 22050)
	vs := cat.listVoices("en-us")
	if len(vs) != 1 || vs[0].GetName() != "English_(America)" {
		t.Fatalf("catalog voices = %v, want sanitized English_(America)", vs)
	}
	e := &espeakEngine{
		cfg:     &parsedConfig{defaultVoice: "English_(America)"},
		catalog: cat,
	}
	if got := e.resolveVoice("English_(America)", ""); got != "English (America)" {
		t.Errorf("resolveVoice sanitized base, no lang = %q, want native %q", got, "English (America)")
	}
	if got := e.resolveVoice("English (America)", ""); got != "English (America)" {
		t.Errorf("resolveVoice raw base, no lang = %q, want native %q", got, "English (America)")
	}
	if got := e.resolveVoice("", ""); got != "English (America)" {
		t.Errorf("resolveVoice default sanitized base = %q, want native %q", got, "English (America)")
	}
	if got := e.resolveVoice("English_(America)", "en-US"); got != "en-us" {
		t.Errorf("resolveVoice sanitized base with lang = %q, want %q", got, "en-us")
	}
}
