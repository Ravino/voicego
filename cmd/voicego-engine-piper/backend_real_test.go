//go:build linux && piper_real && cgo

// Real-backend tests for the piper plugin. These drive the external piper C ABI
// wrapper (libpiper_tts.a) against an installed/extracted model directory.
// PIPER_TEST_MODELS_DIR points at the models root (holding vits-piper-* or
// directly a bundle); tests SKIP cleanly when absent.
package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	"voicego/pkg/sdk/engine/enginetest"
)

func realModelsDir(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("PIPER_TEST_MODELS_DIR"); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
		t.Fatalf("PIPER_TEST_MODELS_DIR=%q is not a directory", p)
	}
	candidates := []string{"/usr/share/voicego/piper-models", "/usr/local/share/voicego/piper-models", "/tmp/sherpapiper"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append([]string{home + "/.local/share/voicego/models"}, candidates...)
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	t.Skip("piper models not found; set PIPER_TEST_MODELS_DIR to a models root or bundle")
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
		t.Fatalf("init real piper engine: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	})
	return e
}

func TestEngineConformance(t *testing.T) {
	enginetest.CheckEngine(t, newRealTestEngine(t))
}

type realSink struct {
	start       time.Time
	firstAtNS   atomic.Int64
	gotFirstFlg atomic.Bool

	mu       sync.Mutex
	pcmBytes int
	pcmCalls int
	marks    []string
	rate     uint32
}

func (s *realSink) WritePCM(pcm []byte, rate, _ uint32, _ enginev1.PCMFormat) error {
	if s.gotFirstFlg.CompareAndSwap(false, true) {
		s.firstAtNS.Store(int64(time.Since(s.start)))
	}
	s.mu.Lock()
	s.pcmBytes += len(pcm)
	s.pcmCalls++
	s.rate = rate
	s.mu.Unlock()
	return nil
}

func (s *realSink) Mark(name string) error {
	s.mu.Lock()
	s.marks = append(s.marks, name)
	s.mu.Unlock()
	return nil
}

func (s *realSink) Progress(uint32) error { return nil }

func (s *realSink) totalBytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pcmBytes
}

func (s *realSink) firstAt() time.Duration { return time.Duration(s.firstAtNS.Load()) }

func (s *realSink) reportedRate() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rate
}

func realVoiceNames(vs []*enginev1.Voice) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.GetName())
	}
	return out
}

func firstRealVoice(t *testing.T, e *piperEngine) string {
	t.Helper()
	if v := os.Getenv("PIPER_TEST_VOICE"); v != "" {
		if !e.catalog.hasVoice(v) {
			t.Fatalf("PIPER_TEST_VOICE=%q not in catalogue", v)
		}
		return v
	}
	all := e.catalog.listVoices("")
	if len(all) == 0 {
		t.Fatal("empty catalogue")
	}
	return all[0].GetName()
}

// TestReal_Catalogue records the REAL wrapper catalogue shape.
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
		t.Errorf("libVersion = %q, want wrapped sherpa-onnx version", e.libVersion)
	}
	if e.resolvedModelDir == "" {
		t.Error("resolvedModelDir must be set")
	}
}

// TestReal_Synthesize exercises a real synthesis per run and logs the
// first-chunk latency and reported native rate.
func TestReal_Synthesize(t *testing.T) {
	e := newRealTestEngine(t)
	voice := firstRealVoice(t, e)
	const runs = 3
	best := time.Hour
	var lastRate uint32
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
		if !sink.gotFirstFlg.Load() || sink.totalBytes() == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		t.Logf("run %d (voice %q): first-chunk=%s totalPCM=%d bytes reportedRate=%d",
			i, voice, sink.firstAt(), sink.totalBytes(), sink.reportedRate())
		if fc := sink.firstAt(); fc < best {
			best = fc
		}
		lastRate = sink.reportedRate()
	}
	t.Logf("REAL piper first-chunk best of %d: %s; reported native rate: %d Hz", runs, best, lastRate)
	if lastRate == 0 {
		t.Error("reported native rate = 0")
	}
}

// TestReal_AllVoices synthesizes a short utterance through every catalogue
// voice.
func TestReal_AllVoices(t *testing.T) {
	if os.Getenv("PIPER_TEST_ALL_VOICES") != "1" {
		t.Skip("PIPER_TEST_ALL_VOICES=1 not set; skipping full catalogue sweep")
	}
	e := newRealTestEngine(t)
	names := realVoiceNames(e.catalog.listVoices(""))
	sort.Strings(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			sink := &realSink{start: time.Now()}
			err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text:        "Hello",
				Voice:       name,
				UtteranceId: "real-all-" + name,
			}, sink)
			if err != nil {
				t.Fatalf("Synthesize voice %q: %v", name, err)
			}
			if sink.totalBytes() == 0 {
				t.Fatalf("voice %q produced no PCM", name)
			}
		})
	}
}

// TestReal_Params exercises the -100..100 → native mapping at the extremes
// through the real wrapper.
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

// TestReal_Kind exercises CHAR/KEY/SOUND_ICON utterance kind mapping.
func TestReal_Kind(t *testing.T) {
	e := newRealTestEngine(t)
	voice := firstRealVoice(t, e)
	cases := []struct {
		name string
		req  *enginev1.SynthRequest
	}{
		{"char", &enginev1.SynthRequest{Text: "a", Voice: voice, Kind: enginev1.UtteranceKind_UTTERANCE_KIND_CHAR}},
		{"key-space", &enginev1.SynthRequest{Text: " ", Voice: voice, Kind: enginev1.UtteranceKind_UTTERANCE_KIND_KEY}},
		{"sound-icon", &enginev1.SynthRequest{Text: "bell", Voice: voice, Kind: enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.UtteranceId = "real-kind-" + tc.name
			sink := &realSink{start: time.Now()}
			if err := e.Synthesize(context.Background(), tc.req, sink); err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			if sink.totalBytes() == 0 {
				t.Fatal("produced no PCM")
			}
		})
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
	if !errorsIs(err, ErrModelNotFound) {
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
		if err != nil && !errorsIs(err, context.Canceled) && !errorsIs(err, ErrSuperseded) {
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
		if err != nil && !errorsIs(err, context.Canceled) && !errorsIs(err, ErrSuperseded) {
			t.Fatalf("cancelled Synthesize returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled Synthesize did not return")
	}
}

// TestReal_ModelDirPreload exercises the default preload path (config omitted)
// by opening an engine with preloadDefault and checking the catalogue.
func TestReal_ModelDirPreload(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.modelsPath = realModelsDir(t)
	cfg.voiceLRUCap = 2
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	})
	sink := &realSink{start: time.Now()}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        "preloaded voice check",
		UtteranceId: "real-preload",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sink.totalBytes() == 0 {
		t.Fatal("no PCM")
	}
	if filepath.Base(e.resolvedModelDir) == "" {
		t.Fatal("resolved model dir missing")
	}
}

func errorsIs(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
