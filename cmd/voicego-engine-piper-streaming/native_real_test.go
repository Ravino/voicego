//go:build linux && piper_streaming_real && cgo

// Real-backend tests for the piper-streaming plugin. These drive the external
// piper-streaming C ABI wrapper (libpiper_streaming_tts.a) against an
// installed/extracted split voice bundle directory.
// PIPER_STREAMING_TEST_MODELS_DIR points at the models root (holding
// piper-streaming-* or directly a bundle); tests SKIP cleanly when absent.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

func realModelsDir(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("PIPER_STREAMING_TEST_MODELS_DIR"); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
		t.Fatalf("PIPER_STREAMING_TEST_MODELS_DIR=%q is not a directory", p)
	}
	if p := os.Getenv("PIPER_STREAMING_REAL_BUNDLE"); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
		t.Fatalf("PIPER_STREAMING_REAL_BUNDLE=%q is not a directory", p)
	}
	t.Skip("piper-streaming models not found; set PIPER_STREAMING_TEST_MODELS_DIR to a models root or bundle")
	return ""
}

func newRealTestEngine(t *testing.T) *piperEngine {
	t.Helper()
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.modelsPath = realModelsDir(t)
	cfg.preloadDefault = false
	cfg.preloadVoices = []string{}
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init real piper-streaming engine: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	})
	return e
}

type realSink struct {
	start       time.Time
	firstAtNS   int64
	gotFirstFlg bool
	pcmBytes    int
	pcmCalls    int
	marks       []string
	rate        uint32
}

func (s *realSink) WritePCM(pcm []byte, rate, _ uint32, _ enginev1.PCMFormat) error {
	if !s.gotFirstFlg {
		s.gotFirstFlg = true
		s.firstAtNS = int64(time.Since(s.start))
	}
	s.pcmBytes += len(pcm)
	s.pcmCalls++
	s.rate = rate
	return nil
}

func (s *realSink) Mark(name string) error {
	s.marks = append(s.marks, name)
	return nil
}

func (s *realSink) Progress(uint32) error { return nil }

func (s *realSink) totalBytes() int { return s.pcmBytes }

func (s *realSink) firstAt() time.Duration { return time.Duration(s.firstAtNS) }

func firstRealVoice(t *testing.T, e *piperEngine) string {
	t.Helper()
	if v := os.Getenv("PIPER_STREAMING_TEST_VOICE"); v != "" {
		if !e.catalog.hasVoice(v) {
			t.Fatalf("PIPER_STREAMING_TEST_VOICE=%q not in catalogue", v)
		}
		return v
	}
	all := e.catalog.listVoices("")
	if len(all) == 0 {
		t.Fatal("empty catalogue")
	}
	return all[0].GetName()
}

// TestReal_Catalogue records the real wrapper catalogue shape.
func TestReal_Catalogue(t *testing.T) {
	e := newRealTestEngine(t)
	langs := e.catalog.listLanguages()
	voices := e.catalog.listVoices("")
	t.Logf("real catalogue: %d languages, %d voices", len(langs), len(voices))
	if len(voices) == 0 {
		t.Fatal("expected a non-empty real catalogue")
	}
	for _, v := range voices {
		t.Logf("voice: name=%q lang=%q variant=%q rate=%d", v.GetName(), v.GetLanguage(), v.GetVariant(), v.GetSampleRate())
		if v.GetLanguage() == "" {
			t.Errorf("voice %q has empty language", v.GetName())
		}
		if v.GetSampleRate() == 0 {
			t.Errorf("voice %q has zero catalogue rate", v.GetName())
		}
	}
	if e.libVersion == "" || e.libVersion == "unknown" {
		t.Errorf("libVersion = %q, want wrapped engine version", e.libVersion)
	}
	if e.resolvedModelDir == "" {
		t.Error("resolvedModelDir must be set")
	}
}

// TestReal_Synthesize exercises real streaming synthesis and logs first-chunk
// latency and reported native rate.
func TestReal_Synthesize(t *testing.T) {
	e := newRealTestEngine(t)
	voice := firstRealVoice(t, e)
	const runs = 2
	for i := 0; i < runs; i++ {
		sink := &realSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog",
			Voice:       voice,
			UtteranceId: "real-synth",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirstFlg || sink.totalBytes() == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		t.Logf("run %d (voice %q): first-chunk=%s calls=%d totalPCM=%d reportedRate=%d",
			i, voice, sink.firstAt(), sink.pcmCalls, sink.totalBytes(), sink.rate)
		if sink.rate == 0 {
			t.Error("reported native rate = 0")
		}
	}
}

// TestReal_Params exercises the -100..100 mapping at the extremes through the
// real wrapper.
func TestReal_Params(t *testing.T) {
	e := newRealTestEngine(t)
	voice := firstRealVoice(t, e)
	for _, tc := range []struct {
		name             string
		rate, pitch, vol int32
	}{
		{"min", -100, -100, -100},
		{"default", 0, 0, 0},
		{"max", 100, 100, 100},
	} {
		sink := &realSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "testing parameters", Voice: voice,
			Rate: tc.rate, Pitch: tc.pitch, Volume: tc.vol,
			UtteranceId: "real-params-" + tc.name,
		}, sink)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if sink.totalBytes() == 0 {
			t.Errorf("%s: no PCM", tc.name)
		}
	}
}

// TestReal_UnknownVoice verifies a missing voice maps to ErrModelNotFound.
func TestReal_UnknownVoice(t *testing.T) {
	e := newRealTestEngine(t)
	sink := &realSink{start: time.Now()}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        "hello",
		Voice:       "definitely-not-a-real-voice",
		UtteranceId: "real-unknown",
	}, sink)
	if err == nil {
		t.Fatal("expected error for unknown voice")
	}
	if !errors.Is(err, ErrModelNotFound) {
		t.Errorf("error = %v, want ErrModelNotFound", err)
	}
}

// TestReal_Cancel verifies context cancellation mid-synth unwinds the wrapper
// and a subsequent Synthesize succeeds.
func TestReal_Cancel(t *testing.T) {
	e := newRealTestEngine(t)
	voice := firstRealVoice(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	sink := &realSink{start: time.Now()}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{
			Text: "one two three four five six seven eight nine ten " +
				"one two three four five six seven eight nine ten",
			Voice:       voice,
			UtteranceId: "real-cancel",
		}, sink)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrSuperseded) {
			t.Fatalf("cancelled Synthesize returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled Synthesize did not return")
	}
	sink2 := &realSink{start: time.Now()}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        "post cancel clean cycle",
		Voice:       voice,
		UtteranceId: "post-cancel",
	}, sink2); err != nil {
		t.Fatalf("post-cancel Synthesize: %v", err)
	}
	if sink2.totalBytes() == 0 {
		t.Fatal("post-cancel Synthesize produced no PCM")
	}
}

// TestReal_CancelByID exercises Cancel(utterance_id).
func TestReal_CancelByID(t *testing.T) {
	e := newRealTestEngine(t)
	voice := firstRealVoice(t, e)
	sink := &realSink{start: time.Now()}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "one two three four five six seven eight nine ten " +
				"one two three four five six seven eight nine ten",
			Voice:       voice,
			UtteranceId: "real-cancel-id",
		}, sink)
	}()
	time.Sleep(20 * time.Millisecond)
	ok, err := e.Cancel(context.Background(), "real-cancel-id")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !ok {
		t.Log("utterance already finished before Cancel")
	}
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrSuperseded) {
			t.Fatalf("cancelled Synthesize returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Cancel(utterance_id) did not stop synthesis")
	}
}
