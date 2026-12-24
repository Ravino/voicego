package main

import (
	"context"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// stalledSink blocks the serializer inside WritePCM until released, emulating
// a stalled host sink during shutdown.
type stalledSink struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newStalledSink() *stalledSink {
	return &stalledSink{entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (s *stalledSink) unblock() {
	s.once.Do(func() { close(s.release) })
}

func (s *stalledSink) WritePCM([]byte, uint32, uint32, enginev1.PCMFormat) error {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return nil
}

func (s *stalledSink) Mark(string) error     { return nil }
func (s *stalledSink) Progress(uint32) error { return nil }

// TestEngineShutdownDoesNotHangOnStalledSink verifies that Shutdown returns
// after shutdownWait even when the serializer is stuck inside a sink
// WritePCM holding e.mu, instead of blocking forever on e.mu.Lock().
func TestEngineShutdownDoesNotHangOnStalledSink(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e, fb, _ := newTestEngine(t, dir, nil)
	// Warm the voice so the stalled utterance takes the warm path and is not
	// terminated by the 3 s cold-load grace deadline while the sink blocks.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "warm", Voice: "en_US-test", UtteranceId: "warm-1",
	}, newRecordingSink()); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	fb.set(func(b *fakeBackend) { b.chunk = 128; b.total = 2048 })

	sink := newStalledSink()
	t.Cleanup(sink.unblock)
	synthDone := make(chan error, 1)
	go func() {
		synthDone <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "stalled sink utterance", Voice: "en_US-test", UtteranceId: "stalled-1",
		}, sink)
	}()
	select {
	case <-sink.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Synthesize to enter stalled WritePCM")
	}

	start := time.Now()
	shutDone := make(chan error, 1)
	go func() { shutDone <- e.Shutdown(context.Background()) }()
	select {
	case err := <-shutDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		elapsed := time.Since(start)
		if elapsed < shutdownWait-100*time.Millisecond {
			t.Fatalf("Shutdown returned after %s, want it to wait up to %s for serializer", elapsed, shutdownWait)
		}
		if elapsed > shutdownWait+2*time.Second {
			t.Fatalf("Shutdown took %s, want bounded near %s", elapsed, shutdownWait)
		}
		t.Logf("Shutdown returned after %s with sink still stalled", elapsed)
	case <-time.After(shutdownWait + 2*time.Second):
		t.Fatal("Shutdown hung on stalled sink past shutdownWait+2s")
	}

	// Releasing the sink lets the serializer finish the in-flight command and
	// exit; no shutdown path may write again after that.
	sink.unblock()
	select {
	case err := <-synthDone:
		if err != nil {
			t.Fatalf("Synthesize after release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serializer did not finish after sink released")
	}
}
