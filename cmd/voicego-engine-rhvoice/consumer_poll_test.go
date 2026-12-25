package main

import (
	"testing"
	"time"
)

// TestConsumerPollSubMillis pins the ringbuffer consumer poll cadence. The
// perf report (2026-12-25) measured a 1 ms poll adding ~0.4–0.5 ms median to
// espeak-ng first-chunk latency (RHVoice uses the same consumer loop); the
// fixed 100 µs poll keeps the handoff well under the synth-start budget while
// still avoiding a busy loop.
func TestConsumerPollSubMillis(t *testing.T) {
	if consumerPoll <= 0 {
		t.Fatalf("consumerPoll=%s, want > 0", consumerPoll)
	}
	if consumerPoll > 200*time.Microsecond {
		t.Fatalf("consumerPoll=%s, want <= 200µs (1 ms poll regresses first-chunk latency)", consumerPoll)
	}
}
