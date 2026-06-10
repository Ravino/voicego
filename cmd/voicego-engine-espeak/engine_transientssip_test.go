//go:build !espeak_real

// Regression test for the cancel-during-setup race on the classic-espeak
// plugin. Ported 2026-06-08 from the espeak-ng / rhvoice siblings (which
// landed the same fix in the prior round) — espeak vanilla still had the
// dropped-cancel-in-setup hole and matched the under-counted cancelTotal /
// silent-wedge shape on the real backend.
//
// The stub can't reproduce the real libespeak C-library race (it has no
// global state to corrupt), but it DOES exercise the Go-side wiring: cmd
// registered in pendingCmds before cmdCh send, Cancel walking pendingCmds
// closing cancelCh, serveCmd short-circuiting at each setup stage. A future
// refactor that drops the pendingCmds / cancelCh path regresses here.
package main

import (
	"context"
	"errors"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestTransientSSIP_CancelDuringSetup_DoesNotWedge races a Cancel against the
// SETUP phase of a Synthesize. Pre-port, a Cancel that arrived between
// Synthesize creating the cmd and the serializer dequeueing it was silently
// dropped (cancelTotal=0, no short-circuit), and on the real backend a
// subsequent voice swap could pick up stale C state. Post-port:
//
//   - cancelTotal MUST bump on every Cancel call (the load-bearing event for
//     real-hw bisection).
//   - The engine MUST NOT wedge across a barrage of concurrent cancels.
//   - The final clean Synthesize MUST deliver PCM (proves the engine is not
//     wedged by the cancel barrage).
func TestTransientSSIP_CancelDuringSetup_DoesNotWedge(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	// Make each cycle long enough to allow a race window — 32 KiB / 1ms cycles.
	stub.mu.Lock()
	stub.bytesPerSynth = 32 * 1024
	stub.chunks = 16
	stub.chunkInterval = 1 * time.Millisecond
	stub.mu.Unlock()

	const cycles = 10
	for i := range cycles {
		// Start a synth in the background.
		sink := &fakeSink{}
		done := make(chan error, 1)
		go func() {
			done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "cycle text", Voice: "russian", Language: "ru",
				Rate: int32(i % 50), UtteranceId: "race",
			}, sink)
		}()

		// Race a Cancel into the synth setup window.
		go func() {
			_, _ = e.Cancel(context.Background(), "race")
		}()

		select {
		case err := <-done:
			// Either error or success is acceptable for THIS cycle — what
			// matters is the next cycle isn't wedged. (Errors here mean Cancel
			// raced ahead of the synth, which is the canonical happy path.)
			_ = err
		case <-time.After(3 * time.Second):
			t.Fatalf("cycle %d: Synthesize never returned (engine wedged)", i)
		}
	}

	// Final asserting cycle: with no concurrent Cancel, the next Synthesize
	// MUST deliver PCM. If the engine is wedged from the cancel barrage, this
	// cycle goes silent or hangs.
	sink := &fakeSink{}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "final clean cycle", Voice: "russian", Language: "ru",
		UtteranceId: "final",
	}, sink)
	if err != nil {
		t.Fatalf("final clean Synthesize: %v", err)
	}
	if sink.pcmBytes == 0 {
		t.Fatal("final clean Synthesize delivered zero PCM — engine wedged by cancel barrage")
	}

	// The cancel counter has to have incremented at least once. Pre-port this
	// was the smoking-gun assertion: cancelTotal stayed at 0 because Cancel
	// observed activeCmd == nil for every cycle (the cancel arrived before
	// the serializer armed activeCmd, so the prior increment-only-on-match
	// shape never bumped).
	if got := e.cancelTotal.Load(); got == 0 {
		t.Error("cancelTotal = 0 after cancel barrage — Cancel counter wiring broken")
	}
}

// TestConsumerExit_RaisesProducerAbort_NextSynthRuns pins the 2026-06-08
// consumer-exit wedge fix on classic espeak (ported from the espeak-ng
// sibling). This is the bug behind owner's prior "vanilla cancel-from-Orca-
// settings died" symptom. Scenario: the SSIP client disconnects mid-synth
// (ctx fires on Synthesize) while the producer (classic libespeak's synth
// callback in the real backend; the stub producer goroutine here) is parked
// in the ringbuffer's blocking write waiting for space. Pre-fix, consume()
// returned but the producer was still parked → the serializer's next
// synchronize() blocked forever and the engine wedged (the same shape that
// hit espeak-ng on owner's pid 662601, 43-minute stuck synth — DISTINCT
// from the cancel-in-setup race the test above pins; that race lives
// BEFORE armCancel). Post-fix, Synthesize raises the producer-abort flag
// via backend.cancel() before closing consumerDone, so synchronize()
// returns promptly and the next Synthesize on the SAME engine completes
// normally.
//
// We exercise this with a fakeSink that blocks WritePCM on a gate. The stub
// producer fills the bounded handle and parks. We cancel the synth's ctx
// (mirrors SSIP disconnect), release the gate (any remaining writes can
// return), and then assert the engine still serves a fresh Synthesize.
func TestConsumerExit_RaisesProducerAbort_NextSynthRuns(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	// Long-running synth: many chunks with a small interval, so the producer
	// is busy when we yank ctx. bytesPerSynth > handle cap forces the
	// producer to block on backpressure when the consumer goes away.
	stub.mu.Lock()
	stub.bytesPerSynth = 64 * 1024
	stub.chunks = 32
	stub.chunkInterval = 2 * time.Millisecond
	stub.mu.Unlock()

	// First synth: consumer disconnects mid-stream.
	sink := &fakeSink{gate: make(chan struct{})}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- e.Synthesize(ctx1, &enginev1.SynthRequest{
			Text: "abandoned synth", Voice: "russian", Language: "ru",
			UtteranceId: "abandoned",
		}, sink)
	}()

	// Let one WritePCM fire so the producer has started; then jam the sink
	// (gate is unbuffered, every subsequent WritePCM blocks) and cancel ctx.
	select {
	case sink.gate <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("first WritePCM never fired — producer never started")
	}
	cancel1()

	// Drain any further blocked WritePCM calls in the background so the
	// producer can finish unwinding past its current chunk.
	go func() {
		for {
			select {
			case sink.gate <- struct{}{}:
			case <-time.After(2 * time.Second):
				return
			}
		}
	}()

	select {
	case err := <-done1:
		if err == nil {
			// Acceptable but rare — the cancel raced past consume's exit check.
			t.Logf("first Synthesize returned nil despite ctx cancel (raced past)")
		} else if !errors.Is(err, context.Canceled) {
			t.Logf("first Synthesize returned non-canceled err (acceptable): %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first Synthesize never returned after ctx cancel — engine wedged in consumer leg")
	}

	// Second synth on the SAME engine must NOT wedge. Pre-fix this hangs in
	// the serializer's synchronize() forever because the producer never
	// observed cancel. Post-fix it completes within a few hundred ms.
	stub.mu.Lock()
	stub.bytesPerSynth = 2 * 1024
	stub.chunks = 2
	stub.chunkInterval = 200 * time.Microsecond
	stub.mu.Unlock()

	sink2 := &fakeSink{}
	done2 := make(chan error, 1)
	go func() {
		done2 <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "post-wedge clean cycle", Voice: "russian", Language: "ru",
			UtteranceId: "post-wedge",
		}, sink2)
	}()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("post-wedge Synthesize returned error: %v", err)
		}
		if sink2.pcmBytes == 0 {
			t.Fatal("post-wedge Synthesize produced zero PCM — engine wedged after consumer-exit cycle")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("post-wedge Synthesize never returned — engine WEDGED (the live-bug shape)")
	}
}
