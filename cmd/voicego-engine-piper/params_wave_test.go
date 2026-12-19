//go:build !piper_real

package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestPiperParamWarnerOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	var w unsupportedKnobWarner
	// Defaults / explicit none must not warn.
	w.warnRequestParams(logger, "", "", 0, "", false)
	w.warnRequestParams(logger, "none", "none", 0, "", false)
	if buf.Len() != 0 {
		t.Fatalf("defaults warned unexpectedly: %s", buf.String())
	}
	// Non-default values warn once per feature even when repeated.
	for i := 0; i < 2; i++ {
		w.warnRequestParams(logger, "all", "spell", 40, "female2", true)
	}
	logs := buf.String()
	for _, want := range []string{"PUNCTUATION", "CAP_LET_RECOGN", "PITCH_RANGE", "VOICE_TYPE", "SPELLING"} {
		if n := strings.Count(logs, want+" is not supported"); n != 1 {
			t.Errorf("%s warnings = %d, want 1; logs=%s", want, n, logs)
		}
	}
}

func TestPiperEngineStub_DegradesGracefullyAndSpeaksKindTokens(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	caps := e.Info
	info, err := caps(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if c := info.GetCaps(); c.GetSupportsPunctuation() || c.GetSupportsCapLetRecogn() ||
		c.GetSupportsPitchRange() || c.GetSupportsVoiceType() || c.GetSupportsSpelling() {
		t.Errorf("piper must advertise param wave unsupported: %+v", c)
	}

	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: " ", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_KEY,
		Punctuation: "all", CapLetRecogn: "icon", PitchRange: 50,
		VoiceType: "female1", Spelling: true, UtteranceId: "u1",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if got := sb.lastGenTextGet(); got != "space" {
		t.Errorf("KEY space text = %q, want space", got)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "bell", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON, UtteranceId: "u2",
	}, sink); err != nil {
		t.Fatalf("Synthesize icon: %v", err)
	}
	if got := sb.lastGenTextGet(); got != "bell" {
		t.Errorf("SOUND_ICON text = %q, want bell", got)
	}
}

func writeWavePiperVoice(t *testing.T, root, name, code string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Join(dir, "espeak-ng-data"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{name + ".onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sidecar := fmt.Sprintf(`{"audio":{"sample_rate":16000},"language":{"code":%q,"region":"US"}}`, code)
	if err := os.WriteFile(filepath.Join(dir, name+".onnx.json"), []byte(sidecar), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestPiperVoiceTypeFallsBackToLanguageDefault pins the G5 tier ordering:
// piper does not support voice_type, so an empty Voice + LANGUAGE must select
// the catalogue's per-language voice rather than the plugin's configured
// default (which may be English).
func TestPiperVoiceTypeFallsBackToLanguageDefault(t *testing.T) {
	root := t.TempDir()
	writeWavePiperVoice(t, root, "en_US-amy-low", "en_US")
	writeWavePiperVoice(t, root, "ru_RU-irina-medium", "ru_RU")
	e := newTestEngine(t, root)
	e.cfg.defaultVoice = "en_US-amy-low"
	sb := e.backend.(*stubBackend)
	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Language: "ru-RU", VoiceType: "female2", UtteranceId: "vt-lang",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if got := sb.getLastSpec().VoiceName; got != "ru_RU-irina-medium" {
		t.Errorf("language-default voice = %q, want ru_RU-irina-medium", got)
	}
}
