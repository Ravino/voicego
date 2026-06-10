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
