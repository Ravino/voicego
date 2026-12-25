package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestMapParamWaveRHVoice(t *testing.T) {
	for _, tc := range []struct {
		in   string
		cfg  int
		want int
	}{
		{"", punctAll, punctAll},
		{"none", punctDefault, punctNone},
		{"some", punctDefault, punctSome},
		{"most", punctDefault, punctSome},
		{"all", punctDefault, punctAll},
	} {
		if got := mapPunctuation(tc.in, tc.cfg); got != tc.want {
			t.Errorf("mapPunctuation(%q,%d)=%d want %d", tc.in, tc.cfg, got, tc.want)
		}
	}
	for _, tc := range []struct {
		in   string
		cfg  int
		want int
	}{
		{"", capsPitch, capsPitch},
		{"none", capsDefault, capsOff},
		{"spell", capsDefault, capsWord},
		{"icon", capsDefault, capsSound},
	} {
		if got := mapCapLetRecogn(tc.in, tc.cfg); got != tc.want {
			t.Errorf("mapCapLetRecogn(%q,%d)=%d want %d", tc.in, tc.cfg, got, tc.want)
		}
	}
	if g, o, child, ok := mapVoiceType("male2"); !ok || g != "male" || o != 1 || child {
		t.Errorf("mapVoiceType(male2) = (%q,%d,%v,%v)", g, o, child, ok)
	}
	if g, _, child, ok := mapVoiceType("child_female"); !ok || g != "female" || !child {
		t.Errorf("mapVoiceType(child_female) = (%q,%v,%v)", g, child, ok)
	}
	if got := expandSpellingText("ab c"); got != "a b  c " {
		t.Errorf("expandSpellingText = %q, want %q", got, "a b  c ")
	}
}

func TestRHVoiceWarnerOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	var w unsupportedKnobWarner
	w.warnPitchRange(logger, 50)
	w.warnPitchRange(logger, 80)
	w.warnChildAge(logger, "child_male")
	w.warnChildAge(logger, "child_female")
	w.warnVoiceTypeUnresolved(logger, "ru", "female3")
	w.warnVoiceTypeUnresolved(logger, "ru", "male3")
	logs := buf.String()
	if n := strings.Count(logs, "PITCH_RANGE is not supported"); n != 1 {
		t.Errorf("pitch range warnings = %d, want 1", n)
	}
	if n := strings.Count(logs, "child voice types"); n != 1 {
		t.Errorf("child warnings = %d, want 1", n)
	}
	if n := strings.Count(logs, "no catalogue voice matched"); n != 1 {
		t.Errorf("unresolved warnings = %d, want 1", n)
	}
}

// TestRHVoiceVoiceTypeFallsBackToLanguageDefault pins the G5 language-default
// tier when a VOICE_TYPE has no matching-gender voice in the requested
// language (and the absence of cross-language candidates).
func TestRHVoiceVoiceTypeFallsBackToLanguageDefault(t *testing.T) {
	cat := newCatalog([]voiceInfo{
		{Name: "Hans", Language: "de", Country: "DE", Gender: "male"},
		{Name: "Irina", Language: "ru", Country: "RU", Gender: "female"},
	}, 24000)
	e := &rhvoiceEngine{catalog: cat}
	if got := e.selectVoiceForType("de", "female1"); got != "Hans" {
		t.Errorf("de female1 unresolved = %q, want language default Hans", got)
	}
	if got := e.selectVoiceForType("ru", "male1"); got != "Irina" {
		t.Errorf("ru male1 unresolved = %q, want language default Irina", got)
	}
	if got := e.selectVoiceForType("zz", "female1"); got != "" {
		t.Errorf("absent language = %q, want empty (plugin default fallback)", got)
	}
}
