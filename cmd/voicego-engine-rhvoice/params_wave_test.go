package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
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

func TestRHVoiceEngineStub_ParamWave(t *testing.T) {
	e := newTestEngine(t)
	sb, ok := e.backend.(*stubBackend)
	if !ok {
		t.Fatalf("backend = %T, want *stubBackend", e.backend)
	}
	sink := &fakeSink{}

	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:         "hello",
		Language:     "ru",
		VoiceType:    "female2",
		Punctuation:  "all",
		CapLetRecogn: "spell",
		UtteranceId:  "u1",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	got := sb.lastSynthRequest()
	if got.Punctuation != punctAll || got.Capitals != capsWord {
		t.Errorf("punct/caps = (%d,%d), want (%d,%d)", got.Punctuation, got.Capitals, punctAll, capsWord)
	}
	// ru females in the stub catalogue: Anna, Elena, Irina → female2 = Elena.
	if got.Voice != "Elena" {
		t.Errorf("voice_type female2 selected %q, want Elena", got.Voice)
	}

	// Explicit Voice beats VoiceType.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Language: "ru", Voice: "Anna", VoiceType: "male1", UtteranceId: "u2",
	}, sink); err != nil {
		t.Fatalf("Synthesize explicit voice: %v", err)
	}
	if got := sb.lastSynthRequest(); got.Voice != "Anna" {
		t.Errorf("explicit voice = %q, want Anna", got.Voice)
	}

	// Spelling pre-expands plain text; SSML is left untouched.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "abc", Language: "ru", Voice: "Irina", Spelling: true, UtteranceId: "u3",
	}, sink); err != nil {
		t.Fatalf("Synthesize spelling: %v", err)
	}
	if got := sb.lastSynthRequest(); got.Text != "a b c " || got.SSML {
		t.Errorf("spelling text = %q ssml=%v", got.Text, got.SSML)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "<speak>abc</speak>", Language: "ru", Voice: "Irina", Spelling: true, Ssml: true, UtteranceId: "u4",
	}, sink); err != nil {
		t.Fatalf("Synthesize spelling SSML: %v", err)
	}
	if got := sb.lastSynthRequest(); got.Text != "<speak>abc</speak>" || !got.SSML {
		t.Errorf("SSML spelling must be untouched: %q ssml=%v", got.Text, got.SSML)
	}

	// CHAR/KEY space maps back to speakable "space"; SOUND_ICON speaks its name.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: " ", Language: "ru", Voice: "Irina",
		Kind: enginev1.UtteranceKind_UTTERANCE_KIND_KEY, UtteranceId: "u5",
	}, sink); err != nil {
		t.Fatalf("Synthesize key: %v", err)
	}
	if got := sb.lastSynthRequest(); got.Text != "space" {
		t.Errorf("KEY space text = %q, want space", got.Text)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "bell", Language: "ru", Voice: "Irina",
		Kind: enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON, UtteranceId: "u6",
	}, sink); err != nil {
		t.Fatalf("Synthesize icon: %v", err)
	}
	if got := sb.lastSynthRequest(); got.Text != "bell" {
		t.Errorf("SOUND_ICON text = %q, want bell", got.Text)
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
