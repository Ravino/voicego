//go:build !espeak_ng_real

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

	// 1. Punctuation / capitals / pitch range map and reach the backend.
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
	p, c := sb.lastModes()
	if p != punctAll || c != 1 {
		t.Errorf("modes = (%d,%d), want (%d,1)", p, c, punctAll)
	}
	if got := sb.lastNativeParams().Range; got != 100 {
		t.Errorf("native Range = %d, want 100", got)
	}

	// 2. VOICE_TYPE selects by properties with the espeak-native language token.
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Language: "en-US", VoiceType: "female2", UtteranceId: "u2",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize voice_type: %v", err)
	}
	sel := sb.lastSelection()
	if sel.VoiceType != "female2" || sel.Language != "en-us" || sel.Name != "" {
		t.Errorf("selection = %+v, want type female2 lang en-us", sel)
	}

	// 3. Explicit Voice wins over VoiceType.
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Voice: "default", Language: "en-US", VoiceType: "female2", UtteranceId: "u3",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize explicit voice: %v", err)
	}
	if sel := sb.lastSelection(); sel.VoiceType != "" || sel.Name == "" {
		t.Errorf("explicit voice should win: %+v", sel)
	}

	// 4. Spelling rewrites plain text to tts:char SSML (and SSML input is kept).
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Voice: "default", Spelling: true, UtteranceId: "u4",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize spelling: %v", err)
	}
	text, ssml := sb.lastSynth()
	if !ssml || !strings.Contains(text, "tts:char") || !strings.Contains(text, "&#104;") {
		t.Errorf("spelling synth text = %q ssml=%v", text, ssml)
	}
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "<speak>hi</speak>", Voice: "default", Spelling: true, Ssml: true, UtteranceId: "u5",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize spelling SSML: %v", err)
	}
	text, ssml = sb.lastSynth()
	if !ssml || text != "<speak>hi</speak>" {
		t.Errorf("SSML spelling must be untouched: %q ssml=%v", text, ssml)
	}

	// 5. G13 kinds produce upstream markup.
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "a", Voice: "default", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_CHAR, UtteranceId: "u6",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize char: %v", err)
	}
	text, ssml = sb.lastSynth()
	if !ssml || !strings.Contains(text, `interpret-as="tts:char"`) {
		t.Errorf("char markup = %q ssml=%v", text, ssml)
	}
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: " ", Voice: "default", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_KEY, UtteranceId: "u7",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize key: %v", err)
	}
	text, ssml = sb.lastSynth()
	if !ssml || !strings.Contains(text, `tts:key">space`) {
		t.Errorf("key markup = %q ssml=%v", text, ssml)
	}
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "bell", Voice: "default", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON, UtteranceId: "u8",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize icon: %v", err)
	}
	text, ssml = sb.lastSynth()
	if ssml || text != "bell" {
		t.Errorf("icon without dir = %q ssml=%v, want plain bell", text, ssml)
	}

	// 6. Explicit "none" punctuation overrides the plugin config default.
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "default", Punctuation: "none", UtteranceId: "u9",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize punct none: %v", err)
	}
	if p, _ := sb.lastModes(); p != punctNone {
		t.Errorf("punctuation none mapped to %d, want %d", p, punctNone)
	}
}

// TestEngineStub_CacheRetriesFailedSetters pins the S4 contract: a failed
// SetParameter call must not advance the plugin's cached mode, so the next
// request for the same mode retries the setter instead of skipping it.
func TestEngineStub_CacheRetriesFailedSetters(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, e *espeakEngine, sb *stubBackend, sink *fakeSink, inject func(error), clear func())
	}{
		{
			name: "punctuation",
			run: func(t *testing.T, e *espeakEngine, sb *stubBackend, sink *fakeSink, inject func(error), clear func()) {
				inject(errors.New("injected punctuation failure"))
				if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
					Text: "x", Punctuation: "all", UtteranceId: "p1",
				}, sink); err != nil {
					t.Fatalf("Synthesize (failed setter): %v", err)
				}
				if p, _ := sb.lastModes(); p != punctNone {
					t.Fatalf("punctuation applied despite injected failure: %d", p)
				}
				clear()
				if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
					Text: "x", Punctuation: "all", UtteranceId: "p2",
				}, sink); err != nil {
					t.Fatalf("Synthesize (retry): %v", err)
				}
				if p, _ := sb.lastModes(); p != punctAll {
					t.Errorf("retry did not apply punctuation: got %d want %d", p, punctAll)
				}
			},
		},
		{
			name: "capitals",
			run: func(t *testing.T, e *espeakEngine, sb *stubBackend, sink *fakeSink, inject func(error), clear func()) {
				inject(errors.New("injected capitals failure"))
				if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
					Text: "x", CapLetRecogn: "icon", UtteranceId: "c1",
				}, sink); err != nil {
					t.Fatalf("Synthesize (failed setter): %v", err)
				}
				if _, c := sb.lastModes(); c != 0 {
					t.Fatalf("capitals applied despite injected failure: %d", c)
				}
				clear()
				if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
					Text: "x", CapLetRecogn: "icon", UtteranceId: "c2",
				}, sink); err != nil {
					t.Fatalf("Synthesize (retry): %v", err)
				}
				if _, c := sb.lastModes(); c != 1 {
					t.Errorf("retry did not apply capitals: got %d want 1", c)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngine(t)
			sb, ok := e.backend.(*stubBackend)
			if !ok {
				t.Fatalf("backend = %T, want *stubBackend", e.backend)
			}
			sink := &fakeSink{}
			inject := func(err error) {
				sb.mu.Lock()
				switch tc.name {
				case "punctuation":
					sb.setPunctuationErr = err
				case "capitals":
					sb.setCapitalsErr = err
				}
				sb.mu.Unlock()
			}
			clear := func() { inject(nil) }
			tc.run(t, e, sb, sink, inject, clear)
		})
	}
}

// TestEngineStub_VoiceTypeUnresolvedFallsBack pins G5: an unresolved symbolic
// voice_type falls back to the language default rather than aborting.
func TestEngineStub_VoiceTypeUnresolvedFallsBack(t *testing.T) {
	e := newTestEngine(t)
	sb, ok := e.backend.(*stubBackend)
	if !ok {
		t.Fatalf("backend = %T, want *stubBackend", e.backend)
	}
	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hi", Language: "en-US", VoiceType: "bogus", UtteranceId: "fb1",
	}, sink); err != nil {
		t.Fatalf("Synthesize unresolved voice_type: %v", err)
	}
	if sel := sb.lastSelection(); sel.Name != "en-us" || sel.VoiceType != "" {
		t.Errorf("fallback selection = %+v, want language default en-us", sel)
	}
}
