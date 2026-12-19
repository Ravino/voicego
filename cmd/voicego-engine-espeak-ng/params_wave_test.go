package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestMapPitchRange(t *testing.T) {
	cases := []struct {
		wire     int32
		baseline int
		want     int
	}{
		{-100, 50, 0},
		{0, 50, 50},
		{100, 50, 100},
		{-50, 50, 25},
		{50, 50, 75},
		{-100, 80, 0},
		{0, 80, 80},
		{100, 80, 100},
		{-1000, 50, 0},
		{1000, 50, 100},
		{0, 0, 0},
		{0, 100, 100},
	}
	for _, tc := range cases {
		if got := mapPitchRange(tc.wire, tc.baseline); got != tc.want {
			t.Errorf("mapPitchRange(%d,%d) = %d, want %d", tc.wire, tc.baseline, got, tc.want)
		}
	}
	if got := mapParamsForRequest(0, 0, 0, 100, defaultRateAxis, 50).Range; got != 100 {
		t.Errorf("mapParamsForRequest range = %d, want 100", got)
	}
	if got := mapParamsForRequest(0, 0, 0, 0, defaultRateAxis, 50).Range; got != 50 {
		t.Errorf("default range = %d, want 50", got)
	}
}

func TestMapPunctuationAndCapitals(t *testing.T) {
	for _, tc := range []struct {
		in   string
		cfg  int
		want int
	}{
		{"", punctSome, punctSome},
		{"none", punctSome, punctNone},
		{"some", punctNone, punctSome},
		{"most", punctNone, punctSome},
		{"all", punctNone, punctAll},
		{"bogus", punctAll, punctAll},
	} {
		if got := mapPunctuation(tc.in, tc.cfg); got != tc.want {
			t.Errorf("mapPunctuation(%q,%d)=%d want %d", tc.in, tc.cfg, got, tc.want)
		}
	}
	for _, tc := range []struct {
		token     string
		cfg       int
		pitchRise int
		want      int
	}{
		{"none", 0, 800, 800},
		{"none", 0, 1, 0},
		{"none", 0, 2, 0},
		{"spell", 0, 800, 2},
		{"icon", 0, 800, 1},
		{"", 7, 800, 7},
	} {
		if got := mapCapLetRecogn(tc.token, tc.cfg, tc.pitchRise); got != tc.want {
			t.Errorf("mapCapLetRecogn(%q,%d,%d) = %d, want %d",
				tc.token, tc.cfg, tc.pitchRise, got, tc.want)
		}
	}
}

func TestMapVoiceType(t *testing.T) {
	cases := []struct {
		token           string
		gender, variant int
		age             int
		ok              bool
	}{
		{"male1", 1, 0, 0, true},
		{"male2", 1, 1, 0, true},
		{"male3", 1, 2, 0, true},
		{"female1", 2, 0, 0, true},
		{"female2", 2, 1, 0, true},
		{"female3", 2, 2, 0, true},
		{"child_male", 1, 0, 10, true},
		{"child_female", 2, 0, 10, true},
		{"bogus", 0, 0, 0, false},
	}
	for _, tc := range cases {
		g, v, a, ok := mapVoiceType(tc.token)
		if g != tc.gender || v != tc.variant || a != tc.age || ok != tc.ok {
			t.Errorf("mapVoiceType(%q) = (%d,%d,%d,%v), want (%d,%d,%d,%v)",
				tc.token, g, v, a, ok, tc.gender, tc.variant, tc.age, tc.ok)
		}
	}
}

func TestMarkupHelpers(t *testing.T) {
	if got := charMarkup("A"); got != `<say-as interpret-as="tts:char">&#65;</say-as>` {
		t.Errorf("charMarkup(A) = %s", got)
	}
	if got := keyMarkup(" "); got != `<say-as interpret-as="tts:key">space</say-as>` {
		t.Errorf("keyMarkup(space) = %s", got)
	}
	if got := keyMarkup(`"`); got != `<say-as interpret-as="tts:key">double-quote</say-as>` {
		t.Errorf("keyMarkup quote = %s", got)
	}
	if got := keyMarkup("<"); got != `<say-as interpret-as="tts:key">&lt;</say-as>` {
		t.Errorf("keyMarkup escaping = %s", got)
	}
	sp := spellMarkup("a b")
	want := `<say-as interpret-as="tts:char">&#97;</say-as> <say-as interpret-as="tts:char">&#98;</say-as>`
	if sp != want {
		t.Errorf("spellMarkup = %q, want %q", sp, want)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bell.wav"), []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	txt, ssml := prepareUtteranceText("bell", false, false, enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON, dir)
	if !ssml || !strings.Contains(txt, `<audio src="`) || !strings.Contains(txt, ">bell</audio>") {
		t.Errorf("SOUND_ICON audio markup = %q ssml=%v", txt, ssml)
	}
	txt, ssml = prepareUtteranceText("missing", false, false, enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON, dir)
	if ssml || txt != "missing" {
		t.Errorf("SOUND_ICON fallback = %q ssml=%v, want plain name", txt, ssml)
	}
	// Spelling applies to plain text and is skipped for SSML.
	txt, ssml = prepareUtteranceText("hi", false, true, enginev1.UtteranceKind_UTTERANCE_KIND_TEXT, "")
	if !ssml || !strings.Contains(txt, "tts:char") {
		t.Errorf("spelling plain = %q ssml=%v", txt, ssml)
	}
	txt, ssml = prepareUtteranceText("<speak>hi</speak>", true, true, enginev1.UtteranceKind_UTTERANCE_KIND_TEXT, "")
	if !ssml || txt != "<speak>hi</speak>" {
		t.Errorf("spelling SSML must be untouched, got %q ssml=%v", txt, ssml)
	}
}

func TestConfigParamDefaults(t *testing.T) {
	p, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.capitalPitchRise != defaultCapitalPitchRise {
		t.Errorf("capitalPitchRise default = %d, want %d", p.capitalPitchRise, defaultCapitalPitchRise)
	}
	if p.pitchRangeBaseline != defaultPitchRangeBaseline {
		t.Errorf("pitchRangeBaseline default = %d, want %d", p.pitchRangeBaseline, defaultPitchRangeBaseline)
	}
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte("capital_pitch_rise = 2\npitch_range_baseline = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err = loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig custom: %v", err)
	}
	if p.capitalPitchRise != 0 {
		t.Errorf("capital_pitch_rise 1/2 must coerce to 0, got %d", p.capitalPitchRise)
	}
	if p.pitchRangeBaseline != 0 {
		t.Errorf("explicit baseline 0 must be preserved, got %d", p.pitchRangeBaseline)
	}
}
