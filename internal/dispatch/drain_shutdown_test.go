package dispatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
)

func sendGate(t *testing.T, gate chan struct{}) {
	t.Helper()
	select {
	case gate <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out releasing gated synthesizer chunk")
	}
}

// TestDispatcherDrainCancelsQueuedWaitsForActive exercises Drain: queued work
// is cancelled with an event, active work finishes, new admission is refused
// with ErrShutdown, and neither Shutdown nor Drain closes sink handles.
func TestDispatcherDrainCancelsQueuedWaitsForActive(t *testing.T) {
	gate := make(chan struct{})
	f := newFixtureWithClient(t, &FakeSynthClient{
		Chunks:   dispatchtest.SilenceChunks(2, 2),
		GateChan: gate,
	}, Config{IdleTTL: time.Second})

	// msg 1 becomes active (first chunk released) and pauses before chunk 2.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue msg1: %v", err)
	}
	sendGate(t, gate)
	if ev := mustEvent(t, f.events, 2*time.Second); !(ev.Kind == "begin" && ev.MessageID == 1) {
		t.Fatalf("first event = %+v, want begin msg1", ev)
	}

	// msg 2 (same client triple) queues behind msg 1.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 2, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue msg2: %v", err)
	}

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer drainCancel()
	drainDone := make(chan error, 1)
	go func() { drainDone <- f.d.Drain(drainCtx) }()

	// Queued msg2 is cancelled promptly by Drain.
	ev := mustEvent(t, f.events, 2*time.Second)
	if ev.Kind != "cancel" || ev.MessageID != 2 {
		t.Fatalf("event during drain = %+v, want cancel msg2", ev)
	}
	// Admission is closed.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 3, types.PriorityMessage, f.events)); !errors.Is(err, ErrShutdown) {
		t.Fatalf("Enqueue during Drain = %v, want ErrShutdown", err)
	}
	select {
	case err := <-drainDone:
		t.Fatalf("Drain returned %v while msg1 active", err)
	default:
	}

	// Let msg1 finish; Drain then returns nil.
	sendGate(t, gate)
	if ev := mustEvent(t, f.events, 2*time.Second); !(ev.Kind == "end" && ev.MessageID == 1) {
		t.Fatalf("event after releasing active = %+v, want end msg1", ev)
	}
	select {
	case err := <-drainDone:
		if err != nil {
			t.Fatalf("Drain = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not return after active request completed")
	}

	// Drain must not have closed the sink handle.
	if got := f.plugin.Sink.Closed; got != 0 {
		t.Fatalf("sink closed during Drain/Shutdown: %d, want 0", got)
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	if err := f.d.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := f.plugin.Sink.Closed; got != 0 {
		t.Fatalf("sink closed by Shutdown after split: %d, want 0", got)
	}
	if err := f.d.CloseSinks(shutCtx); err != nil {
		t.Fatalf("CloseSinks: %v", err)
	}
	if got := f.plugin.Sink.Closed; got != 1 {
		t.Fatalf("sink close count = %d, want 1", got)
	}
	// Idempotent CloseSinks.
	if err := f.d.CloseSinks(shutCtx); err != nil {
		t.Fatalf("second CloseSinks: %v", err)
	}
	if got := f.plugin.Sink.Closed; got != 1 {
		t.Fatalf("sink close count after second CloseSinks = %d, want 1", got)
	}
}

// TestDispatcherDrainExpiredCtxCancelsActiveSynchronously checks an
// already-expired Drain context: it returns immediately yet still cancels the
// queued and active work.
func TestDispatcherDrainExpiredCtxCancelsActiveSynchronously(t *testing.T) {
	gate := make(chan struct{})
	f := newFixtureWithClient(t, &FakeSynthClient{
		Chunks:   dispatchtest.SilenceChunks(2, 2),
		GateChan: gate,
	}, Config{IdleTTL: time.Second})

	if err := f.d.Enqueue(t.Context(), makeReq(1, 10, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue msg1: %v", err)
	}
	sendGate(t, gate)
	if ev := mustEvent(t, f.events, 2*time.Second); !(ev.Kind == "begin" && ev.MessageID == 10) {
		t.Fatalf("first event = %+v, want begin msg10", ev)
	}
	if err := f.d.Enqueue(t.Context(), makeReq(1, 11, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue msg2: %v", err)
	}

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	start := time.Now()
	if err := f.d.Drain(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Drain(expired) = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("Drain(expired) took %s, want immediate", elapsed)
	}
	// Both the queued and the active request must have been cancelled.
	seen := map[types.MessageID]string{}
	deadline := time.After(3 * time.Second)
	for len(seen) < 2 {
		select {
		case ev := <-f.events.Ch:
			if ev.Kind == "cancel" || ev.Kind == "error" || ev.Kind == "end" {
				seen[ev.MessageID] = ev.Kind
			}
		case <-deadline:
			t.Fatalf("terminal events seen after expired Drain: %v", seen)
		}
	}
	if seen[10] != "cancel" {
		t.Errorf("active msg10 terminal = %q, want cancel", seen[10])
	}
	if seen[11] != "cancel" {
		t.Errorf("queued msg11 terminal = %q, want cancel", seen[11])
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	if err := shutdownDispatcher(f.d, shutCtx); err != nil {
		t.Fatalf("shutdownDispatcher: %v", err)
	}
}

// TestDispatcherShutdownDoesNotCloseSink covers the split contract directly:
// Shutdown joins workers but leaves arbiters/sink handles open; CloseSinks
// closes them exactly once.
func TestDispatcherShutdownDoesNotCloseSink(t *testing.T) {
	f := newFixtureWithClient(t, &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}, Config{IdleTTL: time.Second})
	if err := f.d.Enqueue(t.Context(), makeReq(1, 20, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForTerminalEvent(t, f.events, 20)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if f.plugin.Sink.Closed != 0 {
		t.Fatalf("sink closed by Shutdown: %d, want 0", f.plugin.Sink.Closed)
	}
	if err := f.d.CloseSinks(ctx); err != nil {
		t.Fatalf("CloseSinks: %v", err)
	}
	if f.plugin.Sink.Closed != 1 {
		t.Fatalf("sink close count = %d, want 1", f.plugin.Sink.Closed)
	}
}
