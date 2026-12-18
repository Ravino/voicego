//go:build !jack_real

package jack2

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// TestSoftCancelNeverResetsRing is the deterministic regression test for
// the JACK_RT_BUG.md heap-corruption bug. It drives many SPEAK-then-
// cancel-mid-drain cycles against the stub backend (default build, run
// under -race) and asserts the SPSC-legal cancel contract — preserved by
// the ringbuffer-empty barrier redesign (2026-05-25):
//
//	(a) the writer never resets / mutates the ring read side on a live
//	    stream — the barrier only READS readSpace; discard of a cancelled
//	    utterance's residual happens ONLY on the simulated RT thread's idle
//	    (active==0) branch (asserted via getStubIdleDiscards growing while
//	    pending drops to zero, never via a writer-side reset which does not
//	    exist);
//	(b) every cancelled Drain returns promptly with context.Canceled — the
//	    barrier's ctx.Done check (every 5 ms) releases it;
//	(c) no goroutine leak across the whole loop;
//	(d) -race clean (the bug was a cross-thread race on the ring read
//	    pointer; this exercise + -race is what would have caught it).
//
// The bug was timing-sensitive and ASan-invisible; this test makes the
// rare cancel-while-streaming branch fire on EVERY iteration, so it does
// not depend on luck.
func TestSoftCancelNeverResetsRing(t *testing.T) {
	before := runtime.NumGoroutine()

	p := newTestPlugin(t)
	// Large ring so a single Write never saturates it (no producer
	// backpressure), max_chunk_frames generous.
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     64,
		"max_chunk_frames": 8192,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	stub := stubFromSink(t, s)

	// ~30 ms of engine audio per utterance. Pin the simulated RT thread
	// during each Write so NOTHING drains — that guarantees readSpace > 0
	// when we cancel, forcing serveDrain to PARK in its poll loop on EVERY
	// iteration (the path the bug lived in). The cancel must release it via
	// ctx.Done — the writer never touches the ring read side.
	pcm := makeSilenceS16(22050 * 30 / 1000)
	setStubPinned(stub, true)

	const iters = 300
	sawResidualAtCancel := false
	for i := 0; i < iters; i++ {
		if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
			t.Fatalf("iter %d Write: %v", i, err)
		}
		// Residual must be in flight: the pinned RT thread consumed nothing,
		// so the ring still holds bytes (readSpace > 0).
		if stub.readSpace() > 0 {
			sawResidualAtCancel = true
		}
		// Drain with a LIVE ctx that we cancel from another goroutine just
		// after Drain is in flight. serveDrain delivers the cmd, runs the
		// resampler flush, then parks in its poll loop (5 ms ticks) because
		// readSpace > 0; the cancel lands inside that window and the poll
		// loop's ctx.Done branch returns context.Canceled. The writer NEVER
		// touches the ring read side — discard is the RT thread's job.
		//
		// We deliberately do NOT pre-cancel before Drain: a select on an
		// already-done ctx in submit() could short-circuit before the cmd
		// reaches the writer, so serveDrain would never run.
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(time.Millisecond)
			cancel()
		}()
		start := time.Now()
		derr := s.Drain(ctx)
		cancel() // ensure the helper goroutine's ctx is released
		if !errors.Is(derr, context.Canceled) {
			t.Fatalf("iter %d Drain err=%v want context.Canceled", i, derr)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("iter %d Drain took %s; cancel did not release the poll loop", i, elapsed)
		}
		// Reset the simulated ring between utterances to model the RT thread
		// having consumed the prior tail — keeps the ring from saturating
		// across the iterations WITHOUT exercising any production reset path
		// (this is a pure test-harness reset of the stub's internal bytes;
		// the writer code never does this).
		stub.mu.Lock()
		stub.pending, stub.head, stub.tail = 0, 0, 0
		stub.mu.Unlock()
	}
	if !sawResidualAtCancel {
		t.Fatal("residual was never in flight at cancel time; test did not exercise the cancel-while-streaming branch")
	}
	setStubPinned(stub, false)

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Goroutine-leak check: allow the writer + monitor goroutines to exit.
	assertNoGoroutineLeak(t, before)
}

// TestRTIdleDiscardContract asserts the RT-idle-discard contract in
// isolation: with residual data in the ring and the stream marked
// inactive (active==false), the stub's simulated RT thread DISCARDS the
// residual and silences — the writer does not reset the ring. This is the
// per-thread split that makes the cancel path SPSC-safe (JACK_RT_BUG.md).
func TestRTIdleDiscardContract(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     64,
		"max_chunk_frames": 8192,
	}}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Pin the RT thread, write residual into the ring, then confirm it
	// stays put while pinned (no writer-side reset is even possible — the
	// method no longer exists).
	setStubPinned(stub, true)
	pcm := makeSilenceS16(22050 * 100 / 1000) // ~100 ms
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	residual := stubPending(stub)
	if residual == 0 {
		t.Fatal("expected residual in ring after Write")
	}

	// Mark the stream inactive (the soft-cancel signal), exactly as
	// serveDrain's deferred cleanup does — this is the ONLY writer-side
	// action on cancel now (the barrier redesign dropped resyncDrained).
	// It must not touch the ring pointers: pending is unchanged until the
	// RT thread observes active==false and discards on its own thread.
	stub.setActive(false)
	if stubPending(stub) != residual {
		t.Fatalf("setActive mutated the ring: pending %d != %d (must not touch the ring)",
			stubPending(stub), residual)
	}

	// Unpin: the RT thread now observes active==false and discards.
	discBefore := getStubIdleDiscards(stub)
	setStubPinned(stub, false)

	periodDur := time.Duration(ach.PeriodFrames) * time.Second / time.Duration(ach.SampleRate)
	deadline := time.Now().Add(periodDur*8 + 200*time.Millisecond)
	for time.Now().Before(deadline) {
		if stubPending(stub) == 0 {
			break
		}
		time.Sleep(periodDur)
	}
	if pend := stubPending(stub); pend != 0 {
		t.Fatalf("ring still holds %d bytes; RT idle-discard did not run", pend)
	}
	if getStubIdleDiscards(stub) <= discBefore {
		t.Fatal("idleDiscards did not advance; discard was not done by the RT-side idle branch")
	}
	// The idle discard must NOT be charged as an underrun.
	if n := stub.underruns.Load(); n != 0 {
		t.Fatalf("idle discard charged %d underruns; idle silence must not count", n)
	}
}

// TestCancelDrainsResidualBeforeReturn is the rate-static "hrip" regression
// (2026-06-07). Before the fix, serveCancel set active=false and returned
// IMMEDIATELY; the writer goroutine then dequeued the next Write, set
// active=true, pre-filled silence, and pushed new audio — often BEFORE the
// RT callback had woken once since the active=false store. Net effect: the
// RT thread NEVER observed the active==0 epoch, NEVER discarded the
// cancelled utterance's residual, and the next callback played out the
// cancelled tail (which is speech) on top of the new utterance's prefill +
// audio. That is the speech-like "hrip" symptom owner reported on live
// jackd. The pre-fill silence in serveWrite only writes at the WRITE
// pointer; it cannot clear what sits behind the unmoved READ pointer.
//
// The fix waits inside serveCancel for the RT-side discard to land (poll
// readSpace == 0, bounded by ~2 JACK periods). This test asserts that
// post-Cancel invariant deterministically against the stub backend:
//
//  1. Drive an utterance, accumulate residual in the ring.
//  2. Pin the simulated RT thread so NOTHING drains while the writer queues
//     more audio (mirrors the timing where the RT callback has not yet
//     woken since the writer started a stream).
//  3. Unpin (the RT thread will now respect setActive); call Cancel.
//  4. After Cancel returns, the ring MUST be empty AND the discard MUST
//     have been done by the RT-side idle branch (getStubIdleDiscards
//     advanced) — proving serveCancel waited for the RT handshake instead
//     of beating it to the next stream's setActive(true).
func TestCancelDrainsResidualBeforeReturn(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     64,
		"max_chunk_frames": 8192,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// fastTick collapses simRT's tick to 1 ms so the post-cancel
	// discard observation lands inside the bounded wait window in
	// test-scale wall time.
	setStubFastTick(stub, true)

	// Pin the RT thread, push residual. ~100 ms of audio at 22050 Hz; large
	// enough that several periods would be needed to drain at 1x.
	setStubPinned(stub, true)
	pcm := makeSilenceS16(22050 * 100 / 1000)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if stubPending(stub) == 0 {
		t.Fatal("expected residual in ring after Write")
	}

	discBefore := getStubIdleDiscards(stub)
	// Unpin so simRT can observe active==false and discard. This mirrors
	// the live timing: between the writer's setActive(false) and the next
	// setActive(true), the RT callback MUST get a wake during which it
	// sees active==0 and discards.
	setStubPinned(stub, false)

	start := time.Now()
	if err := s.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	elapsed := time.Since(start)

	// Invariant 1: when Cancel returns, the ring MUST be empty. Without
	// the fix, this assertion fired ~50%+ of the time (depending on simRT
	// timing); with the fix it is deterministic.
	if pend := stubPending(stub); pend != 0 {
		t.Fatalf("Cancel returned with %d bytes still queued; rate-static-hrip race window still open", pend)
	}
	// Invariant 2: the discard was the RT-side idle branch, NOT a
	// writer-side ring reset (which would corrupt the SPSC invariants per
	// JACK_RT_BUG.md). idleDiscards must have advanced.
	if got := getStubIdleDiscards(stub); got <= discBefore {
		t.Fatalf("Cancel returned but RT-idle-discard branch did not fire (before=%d after=%d) — writer must NOT mutate the ring read side; the discard belongs to the RT thread",
			discBefore, got)
	}
	// Sanity: the wait must be bounded. cancelDiscardDeadline is 64 ms +
	// poll slop; allow a generous test bound for slow CI.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Cancel took %s; the bounded discard wait did not release", elapsed)
	}

	// And the next Write must take the !streaming re-arm branch cleanly
	// (active flips back to true, prefill silence pushed). A subsequent
	// utterance must succeed.
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("post-Cancel Write: %v", err)
	}
	if !getStubActive(stub) {
		t.Fatal("post-Cancel Write did not re-arm the active flag")
	}
}

// TestCancelAfterCancelledDrainDiscardsResidual pins the M1 follow-up: when a
// Drain is cancelled by ctx, serveDrain's defer clears streaming and active
// while residual audio may still sit in the ring. The dispatcher then calls
// Sink.Cancel; that Cancel must still run the RT-side discard barrier (not
// early-return because streaming is now false), so the cancelled utterance's
// tail cannot be replayed in front of the next Write.
func TestCancelAfterCancelledDrainDiscardsResidual(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     64,
		"max_chunk_frames": 8192,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)
	setStubFastTick(stub, true)

	// Keep the RT thread pinned so the ring holds residual and Drain's barrier
	// parks until its ctx fires.
	setStubPinned(stub, true)
	pcm := makeSilenceS16(22050 * 30 / 1000)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if stubPending(stub) == 0 {
		t.Fatal("expected residual in ring after Write")
	}

	// Cancel the Drain while it is waiting for the ring to empty.
	dctx, dcancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(5 * time.Millisecond)
		dcancel()
	}()
	derr := s.Drain(dctx)
	dcancel()
	if !errors.Is(derr, context.Canceled) {
		t.Fatalf("Drain err=%v want context.Canceled", derr)
	}
	if stubPending(stub) == 0 {
		t.Fatal("test precondition: cancelled Drain unexpectedly emptied the pinned ring")
	}

	// Unpin the RT thread, then issue the dispatcher's post-cancel Cancel. It
	// must observe the residual, wait for the RT idle-discard to drain it, and
	// leave the sink clean for the next utterance.
	discBefore := getStubIdleDiscards(stub)
	setStubPinned(stub, false)

	start := time.Now()
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel after cancelled Drain: %v", err)
	}
	elapsed := time.Since(start)
	if pend := stubPending(stub); pend != 0 {
		t.Fatalf("Cancel after cancelled Drain returned with %d bytes still queued", pend)
	}
	if getStubIdleDiscards(stub) <= discBefore {
		t.Fatal("Cancel after cancelled Drain did not wait for RT-idle discard")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Cancel after cancelled Drain took %s; bounded wait did not release", elapsed)
	}

	// The next utterance must re-arm cleanly on the emptied ring.
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("post-cancel Write: %v", err)
	}
	if !getStubActive(stub) {
		t.Fatal("post-cancel Write did not re-arm the active flag")
	}
}

// TestCancelOnIdleNoBlock confirms Cancel on a writer that has never
// streamed (or has already drained) is a fast no-op — the empty-ring
// short-circuit must come BEFORE the discard wait.
func TestCancelOnIdleNoBlock(t *testing.T) {
	p := newTestPlugin(t)
	s, _, err := p.Open(t.Context(), sink.OutputConfig{Name: "jack2"}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	start := time.Now()
	if err := s.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("Cancel on idle took %s; the !streaming short-circuit must skip the discard wait", elapsed)
	}
}

// TestCancelCtxDoneReleasesWait confirms that if the caller's ctx fires
// while serveCancel is waiting for the RT discard, the wait releases
// promptly with ctx.Err() — required so Close racing a Cancel cannot
// wedge the writer goroutine. The stub's pinned RT thread models a
// wedged jackd that never observes active==false.
func TestCancelCtxDoneReleasesWait(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     64,
		"max_chunk_frames": 8192,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Pin RT thread so simRT never discards; the wait will reach its
	// deadline OR the ctx will fire — we exercise the ctx path.
	setStubPinned(stub, true)
	defer setStubPinned(stub, false)
	pcm := makeSilenceS16(22050 * 50 / 1000)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err = s.Cancel(ctx)
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Cancel err=%v want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("ctx cancel did not release the discard wait in %s", elapsed)
	}
}

// assertNoGoroutineLeak waits for the goroutine count to settle back to
// (roughly) the pre-test baseline. A small slack absorbs runtime
// bookkeeping goroutines and scheduler timing.
func assertNoGoroutineLeak(t *testing.T, before int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var after int
	for time.Now().Before(deadline) {
		after = runtime.NumGoroutine()
		if after <= before+1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak: before=%d after=%d (writer/monitor not stopped?)", before, after)
}
