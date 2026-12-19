//go:build !espeak_ng_real

// Unit tests for classifyVoiceToken — the pure-Go routing decision that
// pins which espeak-ng selector setVoice / prepare picks for the resolved
// voice token. The composite "<bcp47-tag>+<variant>" case is the V1 fix
// target (e.g. "en-gb+Alex" used to fall through to SetVoiceByName and 502).
package main

import "testing"

func TestClassifyVoiceToken_BareBCP47(t *testing.T) {
	for _, tag := range []string{
		"en", "en-gb", "en-us", "fr-fr", "ru", "de",
		"es-419", "cmn", "en-us-nyc", "en-gb-x-gbclan", "chr-us-qaaa-x-west",
	} {
		tag := tag
		t.Run(tag, func(t *testing.T) {
			sel := classifyVoiceToken(tag)
			if !sel.byLang || sel.byNameWithDialectVariant || sel.byName {
				t.Errorf("classifyVoiceToken(%q) = %+v, want byLang only", tag, sel)
			}
		})
	}
}

func TestClassifyVoiceToken_DialectPlusVariant(t *testing.T) {
	// V1 fix target: dialect+variant tokens MUST route to the recovery
	// path, not SetVoiceByName (which would return ENS_VOICE_NOT_FOUND
	// because no on-disk voice file matches the dialect tag).
	for _, tc := range []struct {
		token   string
		base    string
		variant string
	}{
		{"en-gb+Alex", "en-gb", "Alex"},
		{"fr-fr+f3", "fr-fr", "f3"},
		{"de-de+m3", "de-de", "m3"},
		{"en-us+klatt", "en-us", "klatt"},
	} {
		tc := tc
		t.Run(tc.token, func(t *testing.T) {
			sel := classifyVoiceToken(tc.token)
			if !sel.byNameWithDialectVariant || sel.byLang || sel.byName {
				t.Errorf("classifyVoiceToken(%q) = %+v, want byNameWithDialectVariant only", tc.token, sel)
			}
			if sel.base != tc.base || sel.variant != tc.variant {
				t.Errorf("classifyVoiceToken(%q) split = (%q, %q), want (%q, %q)",
					tc.token, sel.base, sel.variant, tc.base, tc.variant)
			}
		})
	}
}

func TestClassifyVoiceToken_LangVariantNoDialect(t *testing.T) {
	// "ru+Alex" and similar bare-lang composites: the pre-+ segment is a
	// BCP-47 tag, so they take the dialect+variant recovery path TOO. The
	// recovery's first step (SetVoiceByName(token)) succeeds verbatim on
	// these — only the en-gb/fr-fr-shaped composites need the fallback.
	for _, tc := range []struct {
		token   string
		base    string
		variant string
	}{
		{"ru+Alex", "ru", "Alex"},
		{"ru+klatt", "ru", "klatt"},
		{"en+m3", "en", "m3"},
	} {
		tc := tc
		t.Run(tc.token, func(t *testing.T) {
			sel := classifyVoiceToken(tc.token)
			if !sel.byNameWithDialectVariant {
				t.Errorf("classifyVoiceToken(%q) = %+v, want byNameWithDialectVariant", tc.token, sel)
			}
			if sel.base != tc.base || sel.variant != tc.variant {
				t.Errorf("classifyVoiceToken(%q) split = (%q, %q), want (%q, %q)",
					tc.token, sel.base, sel.variant, tc.base, tc.variant)
			}
		})
	}
}

func TestClassifyVoiceToken_DisplayName(t *testing.T) {
	for _, name := range []string{"Russian", "English_(America)", "default", "russian", "gmw/en", "EN-US"} {
		name := name
		t.Run(name, func(t *testing.T) {
			sel := classifyVoiceToken(name)
			if !sel.byName || sel.byLang || sel.byNameWithDialectVariant {
				t.Errorf("classifyVoiceToken(%q) = %+v, want byName only", name, sel)
			}
		})
	}
}

func TestClassifyVoiceToken_DisplayNameWithVariant(t *testing.T) {
	// "russian+Alex" / "default+f3" must NOT take the dialect+variant
	// recovery path — the pre-+ segment is a voice file name SetVoiceByName
	// accepts directly. The recovery would issue a spurious
	// SetVoiceByProperties(languages="russian") that returns ENS_VOICE_NOT_FOUND.
	for _, name := range []string{"russian+Alex", "default+f3", "English_(America)+klatt"} {
		name := name
		t.Run(name, func(t *testing.T) {
			sel := classifyVoiceToken(name)
			if !sel.byName {
				t.Errorf("classifyVoiceToken(%q) = %+v, want byName (pre-+ is not BCP-47)", name, sel)
			}
		})
	}
}

func TestClassifyVoiceToken_Empty(t *testing.T) {
	sel := classifyVoiceToken("")
	if sel.byLang || sel.byNameWithDialectVariant || sel.byName {
		t.Errorf("classifyVoiceToken(\"\") = %+v, want zero selector", sel)
	}
}

func TestClassifyVoiceToken_PlusEdgeCases(t *testing.T) {
	// Malformed plus tokens fall through to byName — the recovery requires
	// a non-empty base before '+' AND a non-empty suffix after '+'. The
	// classifier uses IndexByte so the post-+ segment may itself contain
	// '+' (passed verbatim to espeak-ng, which is responsible for parsing
	// its own voice spec); we only assert the obvious malformed cases.
	for _, name := range []string{"+Alex", "ru+", "+"} {
		name := name
		t.Run(name, func(t *testing.T) {
			sel := classifyVoiceToken(name)
			if sel.byNameWithDialectVariant {
				t.Errorf("classifyVoiceToken(%q) = %+v, want non-recovery (malformed plus)", name, sel)
			}
		})
	}
}

func TestSelectorName(t *testing.T) {
	for _, tc := range []struct {
		sel  voiceSelector
		want string
	}{
		{voiceSelector{byLang: true}, "lang"},
		{voiceSelector{byNameWithDialectVariant: true, base: "en-gb", variant: "Alex"}, "dialect+variant"},
		{voiceSelector{byName: true}, "name"},
		{voiceSelector{}, "name"},
	} {
		if got := selectorName(tc.sel); got != tc.want {
			t.Errorf("selectorName(%+v) = %q, want %q", tc.sel, got, tc.want)
		}
	}
}
