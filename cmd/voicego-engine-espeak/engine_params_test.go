//go:build !espeak_real

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestEngineStub_ParamWaveAppliedPerRequest(t *testing.T) {
	e := newTestEngine(t)
	sb, ok := e.backend.(*stubBackend)
	if !ok {
		t.Fatalf("backend = %T, want *stubBackend", e.backend)
	}
	sink := &fakeSink{}

	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:         "Hello, WORLD!",
		Voice:        "default",
		PitchRange:   100,
		Punctuation:  "all",
		CapLetRecogn: "icon",
		UtteranceId:  "u1",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	p, c, r := sb.lastModes()
	if p != punctAll || c != 1 || r != 100 {
		t.Errorf("modes = (%d,%d,%d), want (%d,1,100)", p, c, r, punctAll)
	}
	if got := sb.lastNativeParams().Range; got != 100 {
		t.Errorf("native Range = %d, want 100", got)
	}

	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Language: "en-US", VoiceType: "female2", UtteranceId: "u2",
	}, sink); err != nil {
		t.Fatalf("Synthesize voice_type: %v", err)
	}
	lang, vt := sb.lastVoiceTypeSel()
	if vt != "female2" || lang != "en-us" {
		t.Errorf("voice type selection = (%q,%q), want (en-us,female2)", lang, vt)
	}

	// Explicit Voice wins over VoiceType (no properties call).
	beforeVoiceCalls := sb.setVoiceCalls.Load()
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Voice: "default", Language: "en-US", VoiceType: "female2", UtteranceId: "u3",
	}, sink); err != nil {
		t.Fatalf("Synthesize explicit voice: %v", err)
	}
	if sb.setVoiceCalls.Load() != beforeVoiceCalls+1 {
		t.Errorf("explicit Voice must take the named path, setVoiceCalls=%d want %d",
			sb.setVoiceCalls.Load(), beforeVoiceCalls+1)
	}

	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Voice: "default", Spelling: true, UtteranceId: "u4",
	}, sink); err != nil {
		t.Fatalf("Synthesize spelling: %v", err)
	}
	text, ssml := sb.lastSynth()
	if !ssml || !strings.Contains(text, "tts:char") || !strings.Contains(text, "&#104;") {
		t.Errorf("spelling synth text = %q ssml=%v", text, ssml)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "<speak>hi</speak>", Voice: "default", Spelling: true, Ssml: true, UtteranceId: "u5",
	}, sink); err != nil {
		t.Fatalf("Synthesize spelling SSML: %v", err)
	}
	text, ssml = sb.lastSynth()
	if !ssml || text != "<speak>hi</speak>" {
		t.Errorf("SSML spelling must be untouched: %q ssml=%v", text, ssml)
	}

	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "a", Voice: "default", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_CHAR, UtteranceId: "u6",
	}, sink); err != nil {
		t.Fatalf("Synthesize char: %v", err)
	}
	text, ssml = sb.lastSynth()
	if !ssml || !strings.Contains(text, `interpret-as="tts:char"`) {
		t.Errorf("char markup = %q ssml=%v", text, ssml)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: " ", Voice: "default", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_KEY, UtteranceId: "u7",
	}, sink); err != nil {
		t.Fatalf("Synthesize key: %v", err)
	}
	text, ssml = sb.lastSynth()
	if !ssml || !strings.Contains(text, `tts:key">space`) {
		t.Errorf("key markup = %q ssml=%v", text, ssml)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "default", Punctuation: "none", UtteranceId: "u9",
	}, sink); err != nil {
		t.Fatalf("Synthesize punct none: %v", err)
	}
	if p, _, _ := sb.lastModes(); p != punctNone {
		t.Errorf("punctuation none mapped to %d, want %d", p, punctNone)
	}
}

// TestEngineStub_CacheRetriesFailedSetters pins the S4 contract for classic
// espeak: failed punctuation/capitals/range setters leave the cached mode
// unchanged so the next request retries.
func TestEngineStub_CacheRetriesFailedSetters(t *testing.T) {
	cases := []struct {
		name  string
		mk    func(id string) *enginev1.SynthRequest
		check func(t *testing.T, sb *stubBackend, before bool)
	}{
		{
			name: "punctuation",
			mk: func(id string) *enginev1.SynthRequest {
				return &enginev1.SynthRequest{Text: "x", Punctuation: "all", UtteranceId: id}
			},
			check: func(t *testing.T, sb *stubBackend, before bool) {
				p, _, _ := sb.lastModes()
				if before && p != punctNone {
					t.Fatalf("punctuation applied despite failure: %d", p)
				}
				if !before && p != punctAll {
					t.Errorf("retry punctuation = %d, want %d", p, punctAll)
				}
			},
		},
		{
			name: "capitals",
			mk: func(id string) *enginev1.SynthRequest {
				return &enginev1.SynthRequest{Text: "x", CapLetRecogn: "icon", UtteranceId: id}
			},
			check: func(t *testing.T, sb *stubBackend, before bool) {
				_, c, _ := sb.lastModes()
				if before && c != 0 {
					t.Fatalf("capitals applied despite failure: %d", c)
				}
				if !before && c != 1 {
					t.Errorf("retry capitals = %d, want 1", c)
				}
			},
		},
		{
			name: "range",
			mk: func(id string) *enginev1.SynthRequest {
				return &enginev1.SynthRequest{Text: "x", PitchRange: 100, UtteranceId: id}
			},
			check: func(t *testing.T, sb *stubBackend, before bool) {
				_, _, r := sb.lastModes()
				if before && r != 0 {
					t.Fatalf("range applied despite failure: %d", r)
				}
				if !before && r != 100 {
					t.Errorf("retry range = %d, want 100", r)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngine(t)
			sb, ok := e.backend.(*stubBackend)
			if !ok {
				t.Fatalf("backend = %T, want *stubBackend", e.backend)
			}
			sink := &fakeSink{}
			sb.mu.Lock()
			switch tc.name {
			case "punctuation":
				sb.setPunctuationErr = errors.New("injected punctuation failure")
			case "capitals":
				sb.setCapitalsErr = errors.New("injected capitals failure")
			case "range":
				sb.setRangeErr = errors.New("injected range failure")
			}
			sb.mu.Unlock()
			if err := e.Synthesize(context.Background(), tc.mk("fail"), sink); err != nil {
				t.Fatalf("Synthesize (failed setter): %v", err)
			}
			tc.check(t, sb, true)
			sb.mu.Lock()
			sb.setPunctuationErr, sb.setCapitalsErr, sb.setRangeErr = nil, nil, nil
			sb.mu.Unlock()
			if err := e.Synthesize(context.Background(), tc.mk("retry"), sink); err != nil {
				t.Fatalf("Synthesize (retry): %v", err)
			}
			tc.check(t, sb, false)
		})
	}
}

// TestEngineStub_VoiceTypeUnresolvedFallsBack pins G5: an unresolved symbolic
// voice_type falls back to the language default instead of aborting.
func TestEngineStub_VoiceTypeUnresolvedFallsBack(t *testing.T) {
	e := newTestEngine(t)
	sb, ok := e.backend.(*stubBackend)
	if !ok {
		t.Fatalf("backend = %T, want *stubBackend", e.backend)
	}
	sink := &fakeSink{}
	before := sb.setVoiceCalls.Load()
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Language: "en-US", VoiceType: "bogus", UtteranceId: "fb1",
	}, sink); err != nil {
		t.Fatalf("Synthesize unresolved voice_type: %v", err)
	}
	if _, vt := sb.lastVoiceTypeSel(); vt != "" {
		t.Errorf("voice type selector unexpectedly applied: %q", vt)
	}
	if sb.setVoiceCalls.Load() != before+1 {
		t.Errorf("fallback setVoice calls = %d, want %d", sb.setVoiceCalls.Load()-before, 1)
	}
}
