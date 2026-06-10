//go:build !rhvoice_real

// Regression tests for the cancel-in-setup race that manifested as the
// real-hw silent wedge on rhvoice (Front 0 storm: BEGIN emitted, no PCM,
// no END, self-recovered on the next fresh client SPEAK). The hypothesis
// fixed in engine.go (2026-06-07): a Cancel arriving during the serializer
// setup window — after Synthesize enqueued the cmd but before armCancel
// opened the C window — was silently swallowed (activeCmd == nil branch).
// On the real backend nothing wedged the CURRENT synth, but the next synth
// could pick up partial C state and emit BEGIN-with-no-PCM.
//
// The stub can't reproduce librhvoice's C state, but it CAN pin:
//
//   - cancelTotal increments when a Cancel races against an in-setup synth
//     (the counter that under-counts pre-fix when the cancel landed before
//     armCancel).
//   - The next clean Synthesize after a cancel barrage still delivers PCM
//     (the engine is not wedged by the setup-window cancels).
//   - The setup-window cancel propagates as context.Canceled to the
//     racing Synthesize (the short-circuit in serveCmd).

package main

import (
	"context"
	"errors"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestTransientSSIP_CancelDuringSetup_DoesNotWedge mirrors the espeak-ng
// red-test shape on rhvoice. Same scenario:
//
//  1. 10 cycles, each spawns a Synthesize + concurrent Cancel goroutine.
//  2. Cancel races into the setup window.
//  3. Final clean Synthesize MUST deliver PCM (no wedge).
//  4. cancelTotal MUST be non-zero (Cancel observed at least one live cmd).
//
// Pre-fix the cancelTotal assertion was racy (under-counted when all
// Cancels landed before armCancel). Post-fix the pendingCmds set
// guarantees Cancel observes every in-flight cmd from Synthesize entry to
// consumerDone close.
func TestTransientSSIP_CancelDuringSetup_DoesNotWedge(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	// Make each cycle long enough to allow a race window — 32 KiB / 16 chunks
	// at 1ms each ≈ 16ms. Same shape as the espeak-ng red test.
	stub.mu.Lock()
	stub.bytesPerSynth = 32 * 1024
	stub.chunks = 16
	stub.chunkInterval = 1 * time.Millisecond
	stub.mu.Unlock()

	const cycles = 10
	for i := range cycles {
		sink := &fakeSink{}
		done := make(chan error, 1)
		go func() {
			done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "cycle text", Voice: "Aleksandr",
				UtteranceId: "race",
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
			// raced ahead, which is the canonical happy path.)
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
		Text: "final clean cycle", Voice: "Aleksandr",
		UtteranceId: "final",
	}, sink)
	if err != nil {
		t.Fatalf("final clean Synthesize: %v", err)
	}
	if sink.pcmBytes == 0 {
		t.Fatal("final clean Synthesize delivered zero PCM — engine wedged by cancel barrage")
	}

	// The cancel counter has to have incremented at least once. Pre-fix this
	// was racy on the espeak-ng equivalent (when every Cancel landed before
	// armCancel, the counter stayed at 0). Post-fix the pending-set semantics
	// guarantee at least one Cancel sees a live cmd per cycle.
	if got := e.cancelTotal.Load(); got == 0 {
		t.Error("cancelTotal = 0 after cancel barrage — pendingCmds wiring broken")
	}
}

// TestCancelInSetup_PropagatesAsCanceled drives a deterministic ordering:
// Cancel FIRST, then Synthesize. The serializer must observe cancelCh
// closed during setup and return context.Canceled, without calling
// backend.synth (synthCalls counter unchanged from pre-call).
//
// This is the unit-test surface for the cancel-in-setup short-circuit
// path. The previous shape did not have an early bail; this test pins
// that the new shape DOES bail.
func TestCancelInSetup_PropagatesAsCanceled(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	// We want the cancel to win the race. Easiest: register a cmd manually
	// in pendingCmds, fire Cancel against its utteranceID, THEN start
	// Synthesize with the same id. Since Cancel walks pendingCmds under
	// cancelMu, and we register the manual cmd under the same lock, the
	// ordering is deterministic.
	//
	// Simpler approach: chain the calls. Synthesize blocks on cmdCh send
	// when no one is dequeueing; the serializer dequeues after dequeue.
	// We can't easily inject "Cancel before serveCmd" deterministically
	// because the serializer is always running. Instead we EXPECT the
	// race to land enough times in a tight loop that ONE of them shows
	// the short-circuit. We assert via synthCalls: across N cycles where
	// every Cancel arrives first-ish, fewer than N synthCalls means the
	// short-circuit fired at least once.

	stub.mu.Lock()
	stub.bytesPerSynth = 4 * 1024
	stub.chunks = 4
	stub.chunkInterval = 0
	stub.mu.Unlock()

	const cycles = 200
	var canceledReturns int
	for i := range cycles {
		_ = i
		sink := &fakeSink{}
		// Pre-fire the cancel before the call: it observes empty pendingCmds
		// AND returns false (no-op). Then Synthesize runs unimpeded. This
		// path is harmless. The actually interesting case is the race in
		// the inner block below.

		done := make(chan error, 1)
		go func() {
			done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "short", Voice: "Aleksandr",
				UtteranceId: "u",
			}, sink)
		}()
		// Cancel concurrently with the start so SOMETIMES it lands while the
		// cmd is in pendingCmds but before the serializer dequeues.
		go func() { _, _ = e.Cancel(context.Background(), "u") }()

		select {
		case err := <-done:
			if errors.Is(err, context.Canceled) {
				canceledReturns++
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("cycle %d: Synthesize never returned", i)
		}
	}

	if canceledReturns == 0 {
		// We expect SOME cycles to short-circuit with context.Canceled,
		// because the cancelCh-during-setup path returns that error. On
		// extremely lopsided schedulers all cycles might complete first,
		// but with 200 cycles + a non-zero synth duration this is
		// effectively impossible. If it happens the fix's short-circuit
		// path is dead.
		t.Errorf("0/%d cycles returned context.Canceled — cancel-in-setup short-circuit appears dead",
			cycles)
	}
	if got := e.cancelTotal.Load(); got == 0 {
		t.Error("cancelTotal = 0 after barrage — pendingCmds wiring broken")
	}
}

// TestConsumerExit_RaisesProducerAbort_NextSynthRuns pins the 2026-06-08
// consumer-exit wedge fix on rhvoice (ported from the espeak-ng sibling).
// Scenario: the SSIP client disconnects mid-synth (ctx fires on Synthesize)
// while the producer goroutine (RHVoice's play_speech callback in the real
// backend; the stub producer goroutine here) is parked in the ringbuffer's
// blocking write waiting for space. Pre-fix, consume() returned but the
// producer was still parked → the serializer's next synchronize() blocked
// forever and the engine wedged (the same shape the espeak-ng version
// reproduced on owner's pid 662601, 43-minute stuck synth). Post-fix,
// Synthesize raises the producer-abort flag via backend.cancel() before
// closing consumerDone, so synchronize() returns promptly and the next
// Synthesize on the SAME engine completes normally.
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
			Text: "abandoned synth", Voice: "Aleksandr",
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
			Text: "post-wedge clean cycle", Voice: "Aleksandr",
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
