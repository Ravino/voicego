//go:build !rhvoice_real

// Stub-backend unit tests for the RHVoice plugin. These reach into the
// in-repo stubBackend and therefore only build without the rhvoice_real tag.

package main

import (
	"context"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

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
