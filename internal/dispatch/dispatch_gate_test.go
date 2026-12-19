package dispatch

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	apisink "voicego/pkg/api/sink"
)

// TestEngineGateMultiClientGuard pins the prev.ctx.Err()-only-fire guard
// inside acquireEngineGate (dispatch.go ~L578). Two healthy concurrent
// SPEAKs from different clients on the same engine MUST both complete —
// the second acquirer must NOT cancel the first one's live context just
// because it arrived behind the gate's mu.
//
// Audit-mandated test: the v6 guard was the fix for the multi-client
// regression where the original cancel-prev killed every parallel SPEAK
// on the same engine before its 701 BEGIN flushed. Without this guard,
// any concurrent second SPEAK against an in-flight engine cancels the
// in-flight one — exactly the bug the guard prevents.
func TestEngineGateMultiClientGuard(t *testing.T) {
	t.Parallel()

	// White-box harness: acquireEngineGate is a private method on
	// Dispatcher so we drive it directly from a same-package test. We
	// build a minimal Dispatcher via New + immediately Shutdown so the
	// engineGates map is populated and the rest of the lifecycle is sane,
	// but we never Enqueue — the gate is what's under test.
	d := newGateTestDispatcher(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	const engine = "fake"

	t.Run("healthy_prev_not_cancelled", func(t *testing.T) {
		// Client A acquires the gate with a LIVE context.
		ctxA, cancelA := context.WithCancel(context.Background())
		defer cancelA()
		aCancelCalls := new(atomic.Int32)
		instrumentedCancelA := func() {
			aCancelCalls.Add(1)
			cancelA()
		}
		releaseA := d.acquireEngineGate(engine, ctxA, instrumentedCancelA)

		// Client B tries to acquire from a goroutine. Its acquire blocks
		// on the gate's mu until A releases. The critical assertion is
		// that the inspect-prev step (BEFORE B blocks on mu) does NOT
		// fire A's cancel — because A's ctx.Err() == nil.
		ctxB, cancelB := context.WithCancel(context.Background())
		defer cancelB()
		bCancelCalls := new(atomic.Int32)
		instrumentedCancelB := func() {
			bCancelCalls.Add(1)
			cancelB()
		}

		bAcquired := make(chan func(), 1)
		go func() {
			rel := d.acquireEngineGate(engine, ctxB, instrumentedCancelB)
			bAcquired <- rel
		}()

		// Give B's goroutine plenty of time to enter inspect-prev and
		// block on mu. Use synchronous polling rather than a fixed sleep:
		// observe that ctxA is still LIVE (the guard's correctness
		// invariant) for a sustained window.
		deadline := time.Now().Add(150 * time.Millisecond)
		for time.Now().Before(deadline) {
			if ctxA.Err() != nil {
				t.Fatalf("guard violated: ctxA cancelled while B waited on gate; "+
					"cancel count=%d (want 0)", aCancelCalls.Load())
			}
			if got := aCancelCalls.Load(); got != 0 {
				t.Fatalf("guard violated: A.cancel fired %d times while ctxA live "+
					"(prev.ctx.Err()==nil case)", got)
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Sanity: B has NOT acquired yet (A still holds the gate).
		select {
		case <-bAcquired:
			t.Fatal("B acquired the gate before A released — serialisation broken")
		default:
		}

		// Release A. B now unblocks and acquires.
		releaseA()
		var releaseB func()
		select {
		case releaseB = <-bAcquired:
		case <-time.After(time.Second):
			t.Fatal("B did not acquire within 1s after A released")
		}

		// Post-release invariants:
		//  - A.cancel was never called (live throughout).
		//  - B.cancel was never called (live; first acquirer for empty prev).
		//  - both ctxs still LIVE.
		if got := aCancelCalls.Load(); got != 0 {
			t.Errorf("A.cancel called %d times — want 0 (healthy prev guard)", got)
		}
		if got := bCancelCalls.Load(); got != 0 {
			t.Errorf("B.cancel called %d times — want 0 (B is fresh acquirer)", got)
		}
		if ctxA.Err() != nil {
			t.Errorf("ctxA ended with err=%v — want live throughout", ctxA.Err())
		}
		if ctxB.Err() != nil {
			t.Errorf("ctxB ended with err=%v — want live throughout", ctxB.Err())
		}

		releaseB()
	})

	t.Run("dead_prev_is_cancelled", func(t *testing.T) {
		// Negative case: prev's ctx is ALREADY done when B tries to acquire.
		// The guard MUST fire prev.cancel — this is the wedge-unblock path
		// (workers stuck in stream.Recv waiting on a parked plugin backend).
		ctxA, cancelA := context.WithCancel(context.Background())
		aCancelCalls := new(atomic.Int32)
		instrumentedCancelA := func() {
			aCancelCalls.Add(1)
			cancelA()
		}
		releaseA := d.acquireEngineGate(engine, ctxA, instrumentedCancelA)

		// Simulate the wedged-after-cancel scenario: A's ctx is dead
		// (client disconnected / request was superseded) but A has not
		// released the gate yet (worker is stuck on a hung Recv).
		cancelA()

		// B comes in.
		ctxB, cancelB := context.WithCancel(context.Background())
		defer cancelB()
		instrumentedCancelB := func() { cancelB() }

		bAcquired := make(chan func(), 1)
		go func() {
			rel := d.acquireEngineGate(engine, ctxB, instrumentedCancelB)
			bAcquired <- rel
		}()

		// Poll until B's inspect-prev step has fired A.cancel.
		// (The inspect-prev step runs BEFORE B blocks on mu, so it
		// happens promptly. We poll instead of sleep to avoid flakes.)
		fired := false
		for i := 0; i < 200; i++ {
			if aCancelCalls.Load() >= 1 {
				fired = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !fired {
			t.Fatalf("guard violated: A.cancel never fired after B acquired with ctxA dead "+
				"(prev.ctx.Err()=%v); want ≥1 invocation", ctxA.Err())
		}

		// B is still blocked on mu (A hasn't released).
		select {
		case <-bAcquired:
			t.Fatal("B acquired before A released — serialisation broken")
		default:
		}

		// Release A → B unblocks.
		releaseA()
		select {
		case rel := <-bAcquired:
			rel()
		case <-time.After(time.Second):
			t.Fatal("B did not acquire within 1s after A released (dead-prev path)")
		}
	})
}

// TestEngineGateConcurrentManyClients exercises the guard under load —
// N concurrent acquirers on the same engine, all with LIVE contexts.
// Every acquirer must complete and no acquirer's cancel func may fire.
// Runs cleanly under -race.
func TestEngineGateConcurrentManyClients(t *testing.T) {
	t.Parallel()

	d := newGateTestDispatcher(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	const (
		engine = "fake"
		n      = 16
	)

	cancelCalls := new(atomic.Int32)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			instrumented := func() {
				cancelCalls.Add(1)
				cancel()
			}
			<-start
			release := d.acquireEngineGate(engine, ctx, instrumented)
			// Hold the gate briefly to force real contention.
			time.Sleep(2 * time.Millisecond)
			if ctx.Err() != nil {
				t.Errorf("ctx was cancelled while owning the gate — guard violated")
			}
			release()
		}()
	}
	close(start)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("gate acquirers did not all complete within 5s")
	}

	if got := cancelCalls.Load(); got != 0 {
		t.Errorf("cancel func invoked %d times across %d live acquirers — guard violated "+
			"(want 0; every prev.ctx.Err()==nil should leave prev untouched)", got, n)
	}
}

// newGateTestDispatcher builds a minimal Dispatcher just so its private
// fields (engineGatesMu, engineGates, arbiters, etc.) are initialised
// and acquireEngineGate is callable. It uses the package-private
// FakeRouter / dispatchtest.CountingPlugin already in this test binary.
func newGateTestDispatcher(t *testing.T) *Dispatcher {
	t.Helper()
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	router := NewFakeRouter().AddEngine("fake", &FakeSynthClient{
		Chunks: dispatchtest.SilenceChunks(1, 2),
	})
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: "fake", OutputModule: testSinkName},
		Config{},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}
