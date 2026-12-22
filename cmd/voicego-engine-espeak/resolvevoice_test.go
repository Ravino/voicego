//go:build !espeak_real

// Unit tests for the resolveVoice algorithm ported 1:1 from the espeak-ng
// sibling. The five cases mirror the doc-comment decision tree on engine.go.
//
// REAL-HW MOTIVATION (params-matrix run 2026-06): owner reported that classic
// libespeak 1.48 on Debian 13 produces audible-but-English-sounding output for
// SET LANGUAGE ru + SYNTHESIS_VOICE Russian + SPEAK Russian-text, and that
// `espeak -v Russian "тест"` on the CLI reproduces the same wrong-language
// audio while `espeak -v ru "тест"` is correct. This test pins the catalog-
// driven BCP-47-wins fallback so a future refactor cannot regress that path
// silently.
package main

import "testing"

// makeResolveTestEngine builds a minimal espeakEngine with a hand-built catalog
// + a known cfg.defaultVoice, sufficient to exercise every branch of
// resolveVoice without needing a backend or serializer.
func makeResolveTestEngine(t *testing.T, defaultVoice string) *espeakEngine {
	t.Helper()
	infos := []voiceInfo{
		// Mirror the classic espeak catalog shape: internal voice names distinct
		// from wire codes. "russian" is the classic espeak display name; "ru" is
		// the BCP-47 lang code; both refer to the same voice. The bug owner
		// reported is that `-v russian` (display name) routes through libespeak
		// 1.48's English variant table and produces wrong-language audio.
		{Name: "default", Language: "en"},
		{Name: "en-us", Language: "en-us"},
		{Name: "russian", Language: "ru"},
		{Name: "german", Language: "de"},
	}
	cat := newCatalog(infos, 22050)
	return &espeakEngine{
		cfg:     &parsedConfig{defaultVoice: defaultVoice},
		catalog: cat,
	}
}

func TestResolveVoice_BothEmptyReturnsDefault(t *testing.T) {
	e := makeResolveTestEngine(t, "default")
	got := e.resolveVoice("", "")
	if got != "default" {
		t.Errorf("resolveVoice(\"\",\"\") = %q, want %q (cfg.defaultVoice)", got, "default")
	}
}

func TestResolveVoice_BothEmptyEmptyDefault(t *testing.T) {
	e := makeResolveTestEngine(t, "")
	got := e.resolveVoice("", "")
	if got != "" {
		t.Errorf("resolveVoice(\"\",\"\") = %q, want \"\" (empty default)", got)
	}
}

func TestResolveVoice_VoiceEmptyReturnsLang(t *testing.T) {
	e := makeResolveTestEngine(t, "default")
	got := e.resolveVoice("", "fr")
	if got != "fr" {
		t.Errorf("resolveVoice(\"\",\"fr\") = %q, want %q", got, "fr")
	}
}

func TestResolveVoice_DisplayNameWithLangPrefersLang(t *testing.T) {
	// The owner-reported bug case: SET LANGUAGE ru + SYNTHESIS_VOICE Russian.
	// The catalog has voice "russian" with language "ru"; resolveVoice must
	// return "ru" so SetVoiceByName hits the BCP-47 path.
	e := makeResolveTestEngine(t, "default")
	got := e.resolveVoice("russian", "ru")
	if got != "ru" {
		t.Errorf("resolveVoice(\"russian\",\"ru\") = %q, want %q (catalog confirms; BCP-47 wins)", got, "ru")
	}
}

func TestResolveVoice_DisplayNameUnknownLangFallsThroughVerbatim(t *testing.T) {
	// Catalog has no voice named "klingon" under any lang. Legacy fallback
	// passes the voice through verbatim (path 5) — libespeak will return
	// EE_INTERNAL_ERROR which propagates as a 502 to the SSIP client.
	e := makeResolveTestEngine(t, "default")
	got := e.resolveVoice("klingon", "ru")
	if got != "klingon" {
		t.Errorf("resolveVoice(\"klingon\",\"ru\") = %q, want %q (legacy fallback)", got, "klingon")
	}
}

func TestResolveVoice_BCP47VoiceLangEmptyPassesThrough(t *testing.T) {
	// SET SYNTHESIS_VOICE en-us with no LANGUAGE: voice already in the safe
	// BCP-47 shape; pass through verbatim (path 4).
	e := makeResolveTestEngine(t, "default")
	got := e.resolveVoice("en-us", "")
	if got != "en-us" {
		t.Errorf("resolveVoice(\"en-us\",\"\") = %q, want %q (bcp47Like passthrough)", got, "en-us")
	}
}

func TestResolveVoice_DisplayNameLangEmptyFallsThroughVerbatim(t *testing.T) {
	// SET SYNTHESIS_VOICE russian with no LANGUAGE: no BCP-47 form to substitute,
	// no catalog confirmation possible. Pass through verbatim (path 5). This is
	// the BEHAVIOUR-UNCHANGED branch — callers on builds where display names
	// synthesise correctly are unaffected.
	e := makeResolveTestEngine(t, "default")
	got := e.resolveVoice("russian", "")
	if got != "russian" {
		t.Errorf("resolveVoice(\"russian\",\"\") = %q, want %q (legacy passthrough)", got, "russian")
	}
}

func TestResolveVoice_DisplayNameNotInCatalogForLang(t *testing.T) {
	// Catalog has "german" under "de" but NOT under "fr"; the lang+voice
	// combination doesn't reconcile, so we don't return lang — fall through to
	// path 5 and pass voice through verbatim. (Stops resolveVoice from masking
	// genuine client errors with a silent lang substitution.)
	e := makeResolveTestEngine(t, "default")
	got := e.resolveVoice("german", "fr")
	if got != "german" {
		t.Errorf("resolveVoice(\"german\",\"fr\") = %q, want %q (no catalog match → legacy passthrough)", got, "german")
	}
}

func TestResolveVoice_VariantUnderLangReturnsLangPlusVariant(t *testing.T) {
	// Clean-name contract (2026-06-07): when the catalog confirms (voice, lang)
	// resolves to a variant entry (Variant != ""), resolveVoice reconstructs
	// the espeak-native "<lang>+<variant>" form for espeak_SetVoiceByName.
	// SET LANGUAGE ru + SET SYNTHESIS_VOICE f3 must produce "ru+f3" — the
	// only wire form that synthesizes the f3 timbre under Russian phonetics
	// on libespeak 1.48 without triggering the display-name wrong-language
	// hazard.
	t.Helper()
	infos := []voiceInfo{
		{Name: "russian", Language: "ru"},
		{Name: "default", Language: "en"},
		{Name: "f3", Language: "ru", Variant: "f3"},
		{Name: "klatt", Language: "en", Variant: "klatt"},
	}
	cat := newCatalog(infos, 22050)
	e := &espeakEngine{cfg: &parsedConfig{defaultVoice: "default"}, catalog: cat}

	if got := e.resolveVoice("f3", "ru"); got != "ru+f3" {
		t.Errorf("resolveVoice(\"f3\",\"ru\") = %q, want %q", got, "ru+f3")
	}
	if got := e.resolveVoice("klatt", "en"); got != "en+klatt" {
		t.Errorf("resolveVoice(\"klatt\",\"en\") = %q, want %q", got, "en+klatt")
	}
	// Base voice (no variant) still returns the bare lang — no spurious "+".
	if got := e.resolveVoice("russian", "ru"); got != "ru" {
		t.Errorf("resolveVoice(\"russian\",\"ru\") = %q, want %q (base voice)", got, "ru")
	}
}

func TestBCP47Like(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"en", true},
		{"ru", true},
		{"en-us", true},
		{"es-419", true},
		{"en-gb", true},
		{"en-us-nyc", true},
		{"cmn", true},
		{"cmn-latn-pinyin", true},
		{"Russian", false}, // capitalised display name — MUST NOT match
		{"russian", false}, // classic espeak lowercase display name
		{"English", false},
		{"", false},
		{"e", false},     // too short
		{"en-", false},   // dangling separator
		{"EN-US", false}, // uppercase — strict lowercase
	}
	for _, tc := range cases {
		got := bcp47Like.MatchString(tc.in)
		if got != tc.want {
			t.Errorf("bcp47Like(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestResolveVoice_CanonicalWireTags_LowercaseFixture pins MF-1 for the classic
// espeak plugin: the backend reports lower-case language keys ("en-us") while
// voicegod forwards canonical BCP-47 tags ("en-US"). resolveVoice must resolve
// the real voice and emit the lower-case espeak-native token (preserving the
// "<lang>+<variant>" form for variants).
func TestResolveVoice_CanonicalWireTags_LowercaseFixture(t *testing.T) {
	infos := []voiceInfo{
		{Name: "default", Language: "en"},
		{Name: "English_(America)", Language: "en-us"},
		{Name: "English_(America,_New_York_City)", Language: "en-us-nyc"},
		{Name: "Spanish_(Latin_America)", Language: "es-419"},
		{Name: "russian", Language: "ru"},
		{Name: "f3", Language: "ru", Variant: "f3"},
		{Name: "klatt", Language: "en-us", Variant: "klatt"},
	}
	cat := newCatalog(infos, 22050)
	if !cat.hasLanguage("en-US") || !cat.hasLanguage("EN_us") {
		t.Error("catalog does not accept canonical en-US")
	}
	if !cat.hasLanguage("es-419") || cat.hasLanguage("es-ES") {
		t.Error("es-419 catalog matching wrong")
	}
	e := &espeakEngine{cfg: &parsedConfig{defaultVoice: "default"}, catalog: cat}
	for _, tc := range []struct {
		voice, lang, want string
	}{
		{"English_(America)", "en-US", "en-us"},
		{"English_(America)", "en", "en-us"},
		{"English_(America,_New_York_City)", "en-US-nyc", "en-us-nyc"},
		{"Spanish_(Latin_America)", "es-419", "es-419"},
		{"klatt", "en-US", "en-us+klatt"},
		{"russian", "RU", "ru"},
		{"f3", "ru", "ru+f3"},
		{"", "en-US", "en-us"},
		{"en-US", "", "en-us"},
		{"en-US-nyc", "", "en-us-nyc"},
	} {
		if got := e.resolveVoice(tc.voice, tc.lang); got != tc.want {
			t.Errorf("resolveVoice(%q,%q) = %q, want %q", tc.voice, tc.lang, got, tc.want)
		}
	}
}

func TestResolveVoice_SanitizedBaseMapsToNativeWithoutLang(t *testing.T) {
	// Shared sanitization contract: catalog names carry no whitespace/control;
	// language-less base selection restores the raw C display name while a
	// language-scoped selection resolves to the safe BCP-47 token.
	cat := newCatalog([]voiceInfo{{Name: "Test Voice", Language: "ru"}}, 22050)
	vs := cat.listVoices("ru")
	if len(vs) != 1 || vs[0].GetName() != "Test_Voice" {
		t.Fatalf("catalog voices = %v, want sanitized Test_Voice", vs)
	}
	e := &espeakEngine{
		cfg:     &parsedConfig{defaultVoice: "Test_Voice"},
		catalog: cat,
	}
	if got := e.resolveVoice("Test_Voice", ""); got != "Test Voice" {
		t.Errorf("resolveVoice sanitized base, no lang = %q, want native %q", got, "Test Voice")
	}
	if got := e.resolveVoice("", ""); got != "Test Voice" {
		t.Errorf("resolveVoice default sanitized base = %q, want native %q", got, "Test Voice")
	}
	if got := e.resolveVoice("Test_Voice", "ru"); got != "ru" {
		t.Errorf("resolveVoice sanitized base with lang = %q, want %q", got, "ru")
	}
}
