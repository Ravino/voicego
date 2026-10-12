//go:build !espeak_ng_real

// Regression suite for the silent-synth guard. The "silent EOF" failure
// mode was observed live on Debian 13 / espeak-ng 1.52: when
// SetVoiceByName accepts a voice token (display name OR BCP-47 lang code)
// but the subsequent Synthesize emits zero PCM bytes, the consumer used
// to return a clean nil — so voicegod surfaced the synth as "successful"
// while the client heard silence. The guard converts that into
// ErrSilentSynth so it bubbles up as a loud gRPC error → SSIP 502
// → user-visible failure instead of a phantom OK.
//
// The stub backend has a single-shot `produceZeroFramesNext` knob that
// makes the next synth's producer emit zero bytes and immediately mark
// EOS. With that knob set + non-empty request text, Synthesize MUST:
//
//   1. Return an error wrapping ErrSilentSynth.
//   2. Never call WritePCM on the Sink (no bytes were available).
//
// The empty-text path is the negation: zero bytes for empty input is a
// LEGITIMATE no-op, not a guard violation. The normal path is the happy
// case that demonstrates a non-zero synth still returns nil + drives at
// least one WritePCM.
//
// Tests are race-clean: the mock sink uses sync.Mutex for the counters
// and helpers are marked with t.Helper() so failure lines point into the
// caller.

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

// mockSink is the minimal enginesdk.Sink for these tests. The existing
// fakeSink in engine_test.go is heavier (records every event for the
// causal-order tests); the guard tests only need thread-safe call
// counters.
//
// All fields are guarded by mu so the counters survive `go test -race`
// even with the consume goroutine writing while the test reads.
type mockSink struct {
	mu        sync.Mutex
	pcmCalls  int
	pcmBytes  int
	markCalls int
	progress  int
}

func (m *mockSink) WritePCM(pcm []byte, _, _ uint32, _ enginev1.PCMFormat) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pcmCalls++
	m.pcmBytes += len(pcm)
	return nil
}

func (m *mockSink) Mark(_ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.markCalls++
	return nil
}

func (m *mockSink) Progress(_ uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.progress++
	return nil
}

func (m *mockSink) snapshot() (pcmCalls, pcmBytes, markCalls int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pcmCalls, m.pcmBytes, m.markCalls
}

var _ enginesdk.Sink = (*mockSink)(nil)

// newSilentSynthEngine constructs a stub-backed engine with the
// produceZeroFramesNext knob ARMED. The caller decides what Text to feed
// Synthesize.
func newSilentSynthEngine(t *testing.T) *espeakEngine {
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

// TestSilentSynthGuard_NonEmptyText_ZeroFrames_ReturnsError is the
// release-gate test. With the silent-synth knob armed + non-empty
// request text, Synthesize MUST fail with an error wrapping
// ErrSilentSynth and MUST NOT have driven any PCM to the Sink. This is
// the test that was added BEFORE the guard wiring landed, so it pins
// the contract — if it fails after the engineer's commit, the wiring is
// wrong (or missing).
func TestSilentSynthGuard_NonEmptyText_ZeroFrames_ReturnsError(t *testing.T) {
	e := newSilentSynthEngine(t)
	sb := e.backend.(*stubBackend)
	sb.produceZeroFramesNext.Store(true)

	sink := &mockSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := e.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "non-empty test",
		Voice:       "russian",
		Language:    "ru",
		UtteranceId: "guard-1",
	}, sink)

	if err == nil {
		t.Fatal("Synthesize returned nil; expected an error wrapping ErrSilentSynth")
	}
	if !errors.Is(err, ErrSilentSynth) {
		t.Fatalf("Synthesize err = %v, want errors.Is(..., ErrSilentSynth) true", err)
	}

	pcmCalls, pcmBytes, _ := sink.snapshot()
	if pcmCalls != 0 {
		t.Errorf("mockSink.WritePCM call count = %d, want 0 (no audio should escape on the silent path)", pcmCalls)
	}
	if pcmBytes != 0 {
		t.Errorf("mockSink delivered %d PCM bytes, want 0", pcmBytes)
	}
}

// TestSilentSynthGuard_EmptyText_NoFramesIsOK is the negation. The guard
// must distinguish "zero frames for empty text" (legitimate no-op) from
// "zero frames for non-empty text" (the silent-synth bug). An empty
// SPEAK is a real SSIP shape — clients use it as a no-op heartbeat.
func TestSilentSynthGuard_EmptyText_NoFramesIsOK(t *testing.T) {
	e := newSilentSynthEngine(t)
	sb := e.backend.(*stubBackend)
	sb.produceZeroFramesNext.Store(true)

	sink := &mockSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := e.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "",
		Voice:       "russian",
		Language:    "ru",
		UtteranceId: "guard-2-empty",
	}, sink)

	if err != nil {
		t.Fatalf("Synthesize with empty text returned %v, want nil", err)
	}
	pcmCalls, _, _ := sink.snapshot()
	if pcmCalls != 0 {
		t.Errorf("mockSink.WritePCM call count = %d, want 0 for empty-text no-op", pcmCalls)
	}
}

// TestSilentSynthGuard_NonEmptyText_SilentFrames_ReturnsError pins the
// zero-AMPLITUDE shape: producer emits a substantive number of PCM bytes
// but every S16 sample is zero. This models the libespeak-ng-1.52
// stateful-corruption mode where ~50 voice swaps wedge the engine into
// producing real-length-but-silent WAV. The hardened guard MUST convert
// that into ErrSilentSynth — the byte-count guard alone never would have.
func TestSilentSynthGuard_NonEmptyText_SilentFrames_ReturnsError(t *testing.T) {
	e := newSilentSynthEngine(t)
	sb := e.backend.(*stubBackend)
	// Make sure the producer emits comfortably above silenceMinBytes so the
	// guard exercises the amplitude path, not the byte-count path.
	sb.mu.Lock()
	sb.bytesPerSynth = 8 * 1024
	sb.chunks = 4
	sb.chunkInterval = 0
	sb.mu.Unlock()
	sb.produceSilentFramesNext.Store(true)

	sink := &mockSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := e.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "non-empty test",
		Voice:       "russian",
		Language:    "ru",
		UtteranceId: "guard-silent-1",
	}, sink)

	if err == nil {
		t.Fatal("Synthesize returned nil; expected an error wrapping ErrSilentSynth (zero amplitude)")
	}
	if !errors.Is(err, ErrSilentSynth) {
		t.Fatalf("Synthesize err = %v, want errors.Is(..., ErrSilentSynth) true", err)
	}
	// Note: WritePCM IS called on this path — the guard fires AT EOS, after
	// the silent bytes have been delivered. We only assert the error here;
	// the goal is "loud failure", not "byte-tight silence".
}

// TestSilentSynthGuard_NormalSynth_ReturnsNil is the happy path. With
// the knob NOT armed, the stub backend emits its default 4 KiB sine
// across 4 chunks. Synthesize must return nil and the Sink must have
// received at least one WritePCM with non-zero bytes. This pins that
// the guard does not over-fire on valid synth output.
func TestSilentSynthGuard_NormalSynth_ReturnsNil(t *testing.T) {
	e := newSilentSynthEngine(t)
	// Keep the producer small + fast so the test is snappy.
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 2 * 1024
	sb.chunks = 1
	sb.chunkInterval = 0
	sb.mu.Unlock()

	sink := &mockSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := e.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "hello",
		Voice:       "russian",
		Language:    "ru",
		UtteranceId: "guard-3-normal",
	}, sink)

	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	pcmCalls, pcmBytes, _ := sink.snapshot()
	if pcmCalls < 1 {
		t.Errorf("mockSink.WritePCM call count = %d, want >= 1 on normal synth", pcmCalls)
	}
	if pcmBytes == 0 {
		t.Errorf("mockSink received 0 PCM bytes on normal synth; expected > 0")
	}
}

// TestSilentSynthGuard_VolumeMinimumIsNotAnError pins that SET VOLUME -100
// (native volume 0) is legal silence: the zero-amplitude audio it produces
// must not be turned into ErrSilentSynth (which reached clients as a bare 502
// after BEGIN).
func TestSilentSynthGuard_VolumeMinimumIsNotAnError(t *testing.T) {
	e := newSilentSynthEngine(t)
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 8 * 1024
	sb.chunks = 4
	sb.chunkInterval = 0
	sb.mu.Unlock()
	sb.produceSilentFramesNext.Store(true)

	sink := &mockSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := e.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "non-empty test",
		Voice:       "russian",
		Language:    "ru",
		Volume:      -100,
		UtteranceId: "guard-volume-min",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize at volume -100 returned %v, want nil (silence was requested)", err)
	}
}
