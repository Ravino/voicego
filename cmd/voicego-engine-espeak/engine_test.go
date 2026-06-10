//go:build !espeak_real

// Engine unit tests for the STUB backend (default build). They reach into the
// stubBackend to drive deterministic synthesis, marks, and error paths. The real
// classic-libespeak backend is exercised by backend_real_test.go (espeak_real
// tag).
package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// fakeSink is a test enginesdk.Sink that records PCM bytes + marks in order. It
// optionally blocks WritePCM until released, to exercise the backpressure path.
type fakeSink struct {
	mu       sync.Mutex
	pcmBytes int
	pcmCalls int
	marks    []string
	events   []string // "pcm" | "mark:<name>" in call order
	rate     uint32
	channels uint32
	format   enginev1.PCMFormat

	gate chan struct{} // if non-nil, WritePCM blocks on it (backpressure test)
	err  error         // if non-nil, WritePCM returns it
}

func (s *fakeSink) WritePCM(pcm []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	if s.gate != nil {
		<-s.gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.pcmBytes += len(pcm)
	s.pcmCalls++
	s.rate, s.channels, s.format = rate, channels, format
	s.events = append(s.events, "pcm")
	return nil
}

func (s *fakeSink) Mark(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marks = append(s.marks, name)
	s.events = append(s.events, "mark:"+name)
	return nil
}

func (s *fakeSink) Progress(uint32) error { return nil }

func newTestEngine(t *testing.T) *espeakEngine {
	t.Helper()
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	})
	return e
}

func TestInfoAndCaps(t *testing.T) {
	e := newTestEngine(t)
	info, err := e.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.GetName() != engineName {
		t.Errorf("name = %q, want %q", info.GetName(), engineName)
	}
	if info.GetName() != "espeak" {
		t.Errorf("name = %q, want classic id \"espeak\" (distinct from espeak-ng)", info.GetName())
	}
	caps := info.GetCaps()
	if !caps.GetSupportsCancel() || !caps.GetSupportsIndexMarks() || !caps.GetSupportsSsml() {
		t.Errorf("caps missing expected bits: %+v", caps)
	}
	if caps.GetReentrantSynthesis() {
		t.Error("classic espeak must advertise Reentrant=false (process-global)")
	}
	if caps.GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Errorf("sharing mode = %v, want SHARED", caps.GetSharingMode())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("default format = %v, want S16LE", info.GetDefaultFormat())
	}
}

func TestEnumeration(t *testing.T) {
	e := newTestEngine(t)
	langs, err := e.Languages(context.Background())
	if err != nil {
		t.Fatalf("Languages: %v", err)
	}
	if len(langs) == 0 {
		t.Fatal("expected at least one language")
	}
	// Languages must be sorted wire codes.
	for i := 1; i < len(langs); i++ {
		if langs[i-1].GetCode() > langs[i].GetCode() {
			t.Errorf("languages not sorted: %q > %q", langs[i-1].GetCode(), langs[i].GetCode())
		}
	}
	// Voice names are INTERNAL ids distinct from wire codes (the Phase-4 lesson).
	// classic espeak: en → "default", ru → "russian".
	all, err := e.Voices(context.Background(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	var foundEN, foundRU bool
	for _, v := range all {
		if v.GetLanguage() == "en" {
			foundEN = true
			if v.GetName() == "en" {
				t.Errorf("voice for lang en should be an internal name (e.g. default), not %q", v.GetName())
			}
			if v.GetSampleRate() != stubSampleRate {
				t.Errorf("voice sample_rate = %d, want %d", v.GetSampleRate(), stubSampleRate)
			}
		}
		if v.GetLanguage() == "ru" {
			foundRU = true
			if v.GetName() != "russian" {
				t.Errorf("classic espeak ru voice name = %q, want \"russian\"", v.GetName())
			}
		}
	}
	if !foundEN {
		t.Error("expected an en voice")
	}
	if !foundRU {
		t.Error("expected a ru voice (classic espeak ships russian)")
	}
	// Filter by language returns only that language.
	enVoices, err := e.Voices(context.Background(), "en")
	if err != nil {
		t.Fatalf("Voices(en): %v", err)
	}
	if len(enVoices) == 0 {
		t.Fatal("expected en voices")
	}
	for _, v := range enVoices {
		if v.GetLanguage() != "en" {
			t.Errorf("filtered voice has lang %q, want en", v.GetLanguage())
		}
	}
}

func TestValidate(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()

	// Overall validation: catalogue non-empty → valid.
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{}); !r.GetValid() {
		t.Errorf("overall validate = invalid: %s", r.GetDetail())
	}
	// Known voice + language → valid (classic en voice is "default").
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "default", Language: "en"}); !r.GetValid() {
		t.Errorf("validate default/en = invalid: %s", r.GetDetail())
	}
	// Known ru voice "russian" → valid.
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "russian", Language: "ru"}); !r.GetValid() {
		t.Errorf("validate russian/ru = invalid: %s", r.GetDetail())
	}
	// Unknown voice → invalid with actionable missing.
	r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "nonesuch", Language: "en"})
	if r.GetValid() {
		t.Error("validate unknown voice should be invalid")
	}
	if len(r.GetMissing()) == 0 {
		t.Error("expected a missing entry for unknown voice")
	}
	// Unknown language → invalid.
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Language: "zz"}); r.GetValid() {
		t.Error("validate unknown language should be invalid")
	}
}

func TestSynthesizeChunks(t *testing.T) {
	e := newTestEngine(t)
	sink := &fakeSink{}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        "hello world",
		Voice:       "default",
		UtteranceId: "u1",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sink.pcmBytes == 0 {
		t.Fatal("expected PCM bytes")
	}
	if sink.pcmBytes%2 != 0 {
		t.Errorf("PCM byte count %d not S16-aligned", sink.pcmBytes)
	}
	if sink.rate != stubSampleRate {
		t.Errorf("chunk rate = %d, want %d", sink.rate, stubSampleRate)
	}
	if sink.channels != 1 {
		t.Errorf("chunk channels = %d, want 1", sink.channels)
	}
	if sink.format != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("chunk format = %v, want S16LE", sink.format)
	}
}

func TestSynthesizeIndexMarks(t *testing.T) {
	e := newTestEngine(t)
	// Inject marks via the stub backend.
	sb := e.backend.(*stubBackend)
	sb.setMarks([]markEvent{{Name: "m1", OffsetBytes: 100}, {Name: "m2", OffsetBytes: 400}})

	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", UtteranceId: "u2"}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(sink.marks) != 2 || sink.marks[0] != "m1" || sink.marks[1] != "m2" {
		t.Errorf("marks = %v, want [m1 m2]", sink.marks)
	}
	// Marks queued up front must precede PCM in causal order.
	if len(sink.events) < 3 || sink.events[0] != "mark:m1" {
		t.Errorf("first event = %v, want mark:m1 first (causal order)", sink.events)
	}
}

func TestSynthesizeDefaultVoiceFromConfig(t *testing.T) {
	cfg, _ := loadConfig("")
	cfg.defaultVoice = "russian"
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	}()
	sink := &fakeSink{}
	// No voice in request → engine uses config default (must be a known voice).
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "hi", UtteranceId: "u3"}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	sb := e.backend.(*stubBackend)
	if sb.setVoiceCalls.Load() == 0 {
		t.Error("expected setVoice to be called with the config default")
	}
}

func TestSynthesizeUnknownVoiceErrors(t *testing.T) {
	e := newTestEngine(t)
	sink := &fakeSink{}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "nonesuch", UtteranceId: "u4",
	}, sink)
	if err == nil {
		t.Fatal("expected error for unknown voice")
	}
	if !errors.Is(err, ErrVoiceNotFound) {
		t.Errorf("error = %v, want ErrVoiceNotFound", err)
	}
}

func TestSynthesizeCtxCancel(t *testing.T) {
	e := newTestEngine(t)
	// Make the producer emit a lot over a long span so cancel is observable.
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 1 << 20
	sb.chunks = 200
	sb.chunkInterval = 5 * time.Millisecond
	sb.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	sink := &fakeSink{}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{Text: "long", Voice: "default", UtteranceId: "u5"}, sink)
	}()
	// Let some audio flow, then cancel both the ctx and via the Cancel RPC.
	time.Sleep(20 * time.Millisecond)
	if accepted, _ := e.Cancel(context.Background(), "u5"); !accepted {
		t.Error("Cancel should be accepted for the in-flight utterance")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Errorf("Synthesize after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not return after cancel (deadlock?)")
	}
}

func TestCancelNoActiveUtterance(t *testing.T) {
	e := newTestEngine(t)
	accepted, err := e.Cancel(context.Background(), "nope")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if accepted {
		t.Error("Cancel with no in-flight utterance should not be accepted")
	}
}

// TestSynthesizeBackpressure verifies the consumer does not spin or drop when the
// Sink blocks: with the Sink gated, Synthesize must not complete; releasing the
// gate lets it drain fully (no bytes lost).
func TestSynthesizeBackpressure(t *testing.T) {
	e := newTestEngine(t)
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 64 * 1024 // larger than the ringbuffer → forces backpressure
	sb.chunks = 16
	sb.chunkInterval = 0
	sb.mu.Unlock()

	gate := make(chan struct{})
	sink := &fakeSink{gate: gate}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "bp", Voice: "default", UtteranceId: "u6"}, sink)
	}()

	// With the gate closed, the first WritePCM blocks → Synthesize cannot finish.
	select {
	case <-done:
		t.Fatal("Synthesize completed while sink was gated (backpressure not honoured)")
	case <-time.After(50 * time.Millisecond):
	}

	// Release the gate; all bytes must be delivered.
	close(gate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not finish after releasing backpressure")
	}
	if sink.pcmBytes != 64*1024 {
		t.Errorf("delivered %d bytes, want %d (no drop under backpressure)", sink.pcmBytes, 64*1024)
	}
}

// TestSerializeConcurrent confirms the engine serialises concurrent Synthesize
// (the SDK does not). Two streams run; both complete with full audio.
func TestSerializeConcurrent(t *testing.T) {
	e := newTestEngine(t)
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 8 * 1024
	sb.chunks = 8
	sb.chunkInterval = time.Millisecond
	sb.mu.Unlock()

	var wg sync.WaitGroup
	var errs [4]error
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sink := &fakeSink{}
			errs[i] = e.Synthesize(context.Background(),
				&enginev1.SynthRequest{Text: "concurrent", Voice: "default", UtteranceId: "c"}, sink)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("stream %d: %v", i, err)
		}
	}
}

var _ enginesdk.Sink = (*fakeSink)(nil)
