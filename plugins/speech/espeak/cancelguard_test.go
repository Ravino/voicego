//go:build !espeak_real

package espeak

import (
	"context"
	"runtime"
	"testing"
	"time"

	"voicego/internal/engine"
)

// TestCancelGuard_NoStaleCancelAfterWindow reproduces the Go-level
// shape of the real-hardware heap-corruption crash WITHOUT real
// espeak. The dispatcher cancels every request's ctx the instant the
// request completes (triple.go process() defer cancel()), so
// cmd.ctx.Done fires on EVERY normal completion. Before the
// generation guard, the watchdog's non-deterministic select could
// then call backend.cancel AFTER its request's synth window had
// closed — concurrently with the NEXT request's setVoice/setParams/
// synth — corrupting espeak's process-global state.
//
// Here the stub records, under the engine's cancelMu, whether each
// cancel() landed inside an open synth window. A correct engine keeps
// cancelOutsideWindow == 0. Run under -race to catch any Go-level
// data race between the watchdog and the serializer.
func TestCancelGuard_NoStaleCancelAfterWindow(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)

	// Tiny, fast utterances so we can churn many request cycles. This
	// maximises the chance the watchdog's ctx.Done branch races the
	// next request's serializer setup — exactly the crash window.
	stub.mu.Lock()
	stub.chunks = 2
	stub.bytesPerSynth = 256
	stub.chunkInterval = 0
	stub.postChunkEOSDur = 0
	stub.mu.Unlock()

	baseline := runtime.NumGoroutine()

	const reqs = 300
	for i := 0; i < reqs; i++ {
		// Mirror the dispatcher: a per-request ctx that we cancel the
		// instant the out chan closes (request complete).
		reqCtx, cancel := context.WithCancel(t.Context())
		ch, err := e.Synthesize(reqCtx, engine.SynthRequest{
			Text: "x", Voice: "en",
		})
		if err != nil {
			cancel()
			t.Fatalf("Synthesize[%d]: %v", i, err)
		}
		for range ch {
		}
		// Request done — cancel reqCtx exactly like triple.go's defer.
		// This fires cmd.ctx.Done for a request whose synth window has
		// already closed; the guard must stop the watchdog from
		// calling backend.cancel here.
		cancel()
	}

	if n := stub.cancelOutsideWindow.Load(); n != 0 {
		t.Fatalf("stub observed %d cancel() calls AFTER the synth window closed; "+
			"the generation guard failed (this is the espeak heap-corruption bug)", n)
	}

	// No goroutine leak: serializer + test goroutine only.
	waitForGoroutines(t, baseline+1)
}

// TestCancelGuard_StressRace is the -race hammer: many concurrent
// goroutines each churn request cycles whose ctx is cancelled right
// after completion. It stresses the watchdog/serializer/cancelMu
// interaction far harder than the sequential test and asserts the
// same window invariant plus no goroutine leak. The serializer
// guarantees engine-level parallelism = 1, so this is really N
// independent request producers contending on cmdCh.
func TestCancelGuard_StressRace(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)
	stub.mu.Lock()
	stub.chunks = 2
	stub.bytesPerSynth = 256
	stub.chunkInterval = 0
	stub.postChunkEOSDur = 0
	stub.mu.Unlock()

	baseline := runtime.NumGoroutine()

	const producers = 8
	const perProducer = 60
	done := make(chan struct{}, producers)
	for p := 0; p < producers; p++ {
		// Owner: this test. Stop: signals done after perProducer
		// cycles. Observation point: the for loop below.
		go func() {
			defer func() { done <- struct{}{} }()
			for i := 0; i < perProducer; i++ {
				reqCtx, cancel := context.WithCancel(t.Context())
				ch, err := e.Synthesize(reqCtx, engine.SynthRequest{
					Text: "x", Voice: "en",
				})
				if err != nil {
					cancel()
					continue
				}
				for range ch {
				}
				cancel()
			}
		}()
	}
	for p := 0; p < producers; p++ {
		<-done
	}

	if n := stub.cancelOutsideWindow.Load(); n != 0 {
		t.Fatalf("stress: %d stale cancel() calls after window close; guard failed", n)
	}
	waitForGoroutines(t, baseline+1)
}

// TestCancelGuard_LegitimateMidSynthCancel verifies the guard does NOT
// neuter a genuine client cancel. With the synth stretched over wall
// time, we cancel ctx WHILE the synth window is open; the watchdog
// must observe activeCmd == cmd and call backend.cancel exactly once,
// landing INSIDE the window (cancelOutsideWindow stays 0), the out
// chan closes promptly, and the watchdog exits (no goroutine leak).
func TestCancelGuard_LegitimateMidSynthCancel(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)

	// Stretch emission so the synth is genuinely in flight when we
	// cancel.
	stub.mu.Lock()
	stub.chunks = 50
	stub.chunkInterval = 10 * time.Millisecond
	stub.bytesPerSynth = 50 * 1024
	stub.mu.Unlock()

	baseline := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(t.Context())
	ch, err := e.Synthesize(ctx, engine.SynthRequest{Text: "long", Voice: "en"})
	if err != nil {
		cancel()
		t.Fatalf("Synthesize: %v", err)
	}

	prevCancel := stub.cancelCalls.Load()

	// Drain a couple of chunks so we are unambiguously mid-synth, then
	// cancel.
	got := 0
	for range ch {
		got++
		if got >= 2 {
			break
		}
	}
	cancel()

	// Out chan must close promptly after the cancel.
	closeDeadline := time.After(500 * time.Millisecond)
drain:
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				break drain
			}
		case <-closeDeadline:
			t.Fatal("out chan did not close within 500ms of mid-synth cancel")
		}
	}

	// The watchdog must have fired backend.cancel exactly once for this
	// genuine mid-synth cancel.
	cancelDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(cancelDeadline) {
		if stub.cancelCalls.Load() > prevCancel {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := stub.cancelCalls.Load(); got != prevCancel+1 {
		t.Fatalf("cancelCalls=%d want %d (exactly one mid-synth cancel)", got, prevCancel+1)
	}

	// The legitimate cancel landed inside the window.
	if n := stub.cancelOutsideWindow.Load(); n != 0 {
		t.Fatalf("legitimate mid-synth cancel was recorded OUTSIDE the window (n=%d); "+
			"window boundary wrong", n)
	}

	// Watchdog + consumer exit; only serializer + test remain.
	waitForGoroutines(t, baseline+1)
}

// TestCancelGuard_CompletedRequestNeverCancelsOutOfWindow is the
// focused regression: a request completes, its ctx is cancelled (the
// dispatcher pattern), then a SECOND request runs. The guard must
// ensure the first request's late ctx cancel never lands on espeak's
// global state while the second request owns the synth window — that
// cross-request collision is the heap-corruption bug.
//
// Note the subtlety this test encodes: draining the out chan to close
// does NOT prove the synth window is shut. The consumer closes out on
// (eos && empty), which races the serializer's disarmCancel (which
// runs only after synchronize() returns). So a backend.cancel firing
// in the brief overlap right after out closes is LEGITIMATE — espeak
// is still inside THIS request's window. The bug-detecting invariant
// is therefore cancelOutsideWindow == 0, not "cancelCalls unchanged".
func TestCancelGuard_CompletedRequestNeverCancelsOutOfWindow(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)
	stub.mu.Lock()
	stub.chunks = 1
	stub.bytesPerSynth = 128
	stub.chunkInterval = 0
	stub.postChunkEOSDur = 0
	stub.mu.Unlock()

	// First request: complete it, then cancel its ctx late.
	ctx1, cancel1 := context.WithCancel(t.Context())
	ch1, err := e.Synthesize(ctx1, engine.SynthRequest{Text: "x", Voice: "en"})
	if err != nil {
		cancel1()
		t.Fatalf("Synthesize#1: %v", err)
	}
	for range ch1 {
	}
	cancel1() // late cancel — the dispatcher's defer pattern.

	// Second request, run to completion. If the first request's late
	// cancel were able to fire while THIS request holds the window,
	// the stub would record cancelOutsideWindow OR a cross-window
	// cancel. The guard makes that impossible.
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	ch2, err := e.Synthesize(ctx2, engine.SynthRequest{Text: "y", Voice: "ru"})
	if err != nil {
		t.Fatalf("Synthesize#2: %v", err)
	}
	for range ch2 {
	}

	// Give the first watchdog ample time to (wrongly) fire if broken.
	time.Sleep(50 * time.Millisecond)

	if n := stub.cancelOutsideWindow.Load(); n != 0 {
		t.Fatalf("backend.cancel landed outside any synth window %d time(s); "+
			"stale cross-request cancel — the heap-corruption bug", n)
	}
}
