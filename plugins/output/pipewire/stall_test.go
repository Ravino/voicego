package pipewire

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func setTestStallGrace(p *APIPlugin, d time.Duration) {
	p.mu.Lock()
	p.sink.w.stallGrace = d
	p.mu.Unlock()
}

func waitStallEvent(t *testing.T, ch <-chan Event, timeout time.Duration) (Event, time.Duration) {
	t.Helper()
	start := time.Now()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("events channel closed while waiting")
		}
		return ev, time.Since(start)
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for event", timeout)
		return Event{}, 0
	}
}

func assertNoStallEvent(t *testing.T, ch <-chan Event, wait time.Duration) {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("events channel closed unexpectedly")
		}
		t.Fatalf("unexpected event: %+v", ev)
	case <-time.After(wait):
	}
}

// TestFullRingWithSlowRTProgressIsNotDeviceLost reproduces the real-session
// false-loss shape: the writer's ring stays full while the RT consumer advances
// only once per (larger) graph quantum, slower than the writer's configured
// period. That is normal backpressure, not device loss; no EventDeviceLost may
// be emitted while RT progress continues inside the stall grace window.
func TestFullRingWithSlowRTProgressIsNotDeviceLost(t *testing.T) {
	h := newTestFakeHandle(480, 48000, 8)
	p := openFakeAPIPlugin(t, h)
	defer p.Close()
	setTestStallGrace(p, 250*time.Millisecond)
	ch := p.Events()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writeDone := make(chan error, 1)
	// 30000 input frames at 48 kHz -> 240000 stereo f32 bytes (> ring cap 30720).
	go func() { writeDone <- p.Write(ctx, makeMonoChunk(30000, 48000)) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && h.readSpace() < h.capBytes {
		time.Sleep(time.Millisecond)
	}
	if h.readSpace() < h.capBytes {
		t.Fatalf("writer never filled the ring: pending=%d cap=%d", h.readSpace(), h.capBytes)
	}

	// Simulate one large PipeWire quantum callback every 120 ms: the consumer
	// drains a whole ring and signals RT progress, slower than the writer's
	// 10 ms period but well inside the 250 ms grace.
	stopConsumer := make(chan struct{})
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		tick := time.NewTicker(120 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopConsumer:
				return
			case <-tick.C:
				h.consume(h.readSpace())
				h.progress.Add(1)
			}
		}
	}()

	// Observe events across multiple old (40 ms / 20 ms) stall windows and
	// several monitor health polls.
	assertNoStallEvent(t, ch, 450*time.Millisecond)

	close(stopConsumer)
	<-consumerDone
	cancel()
	select {
	case <-writeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not return after cancel")
	}
}

// TestWedgedRTStallEmitsDeviceLostAfterGrace verifies the fallback still
// detects a genuinely wedged RT consumer (full ring, zero progress), only
// after the grace window and with a distinct reason.
func TestWedgedRTStallEmitsDeviceLostAfterGrace(t *testing.T) {
	h := newTestFakeHandle(480, 48000, 8)
	p := openFakeAPIPlugin(t, h)
	setTestStallGrace(p, 80*time.Millisecond)
	ch := p.Events()

	ctx, cancel := context.WithCancel(context.Background())
	writeDone := make(chan error, 1)
	go func() { writeDone <- p.Write(ctx, makeMonoChunk(30000, 48000)) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && h.readSpace() < h.capBytes {
		time.Sleep(time.Millisecond)
	}
	if h.readSpace() < h.capBytes {
		t.Fatalf("writer never filled the ring: pending=%d cap=%d", h.readSpace(), h.capBytes)
	}

	ev, elapsed := waitStallEvent(t, ch, 2*time.Second)
	if ev.Kind != EventDeviceLost {
		t.Fatalf("kind=%v want EventDeviceLost", ev.Kind)
	}
	if !strings.Contains(ev.Reason, "stalled") {
		t.Fatalf("reason=%q want stalled fallback reason", ev.Reason)
	}
	if elapsed < 60*time.Millisecond {
		t.Fatalf("stall event fired after %s, before grace window", elapsed)
	}

	cancel()
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("Write returned nil after cancel/Close")
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrSinkClosed) {
			t.Fatalf("Write err=%v want context.Canceled or ErrSinkClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not return after cancel/Close")
	}
}

func waitCond(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

func fillFakeRingAndWaitStall(t *testing.T, p *APIPlugin, h *testFakeHandle) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	writeDone := make(chan error, 1)
	go func() { writeDone <- p.Write(ctx, makeMonoChunk(30000, 48000)) }()
	waitCond(t, "full fake ring", 2*time.Second, func() bool { return h.readSpace() >= h.capBytes })
	waitCond(t, "rtStalled latch", 2*time.Second, func() bool { return p.sink.w.rtStalled.Load() })
	return cancel, writeDone
}

// TestRtStalledRecoveryClearsAndDoesNotEmit covers the stale-latch race: the
// writer marks rtStalled after the grace window, then RT progress resumes
// before the monitor can confirm loss. The latch must clear and no event may
// be emitted, including across later health polls.
func TestRtStalledRecoveryClearsAndDoesNotEmit(t *testing.T) {
	h := newTestFakeHandle(480, 48000, 8)
	p := openFakeAPIPlugin(t, h)
	defer p.Close()
	setTestStallGrace(p, 30*time.Millisecond)
	ch := p.Events()

	cancel, writeDone := fillFakeRingAndWaitStall(t, p, h)
	defer cancel()
	// Recover: consume queued bytes and advance RT progress so the writer
	// clears the latch before the first monitor poll, then keep draining until
	// the Write finishes.
	stop := make(chan struct{})
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				if n := h.readSpace(); n > 0 {
					h.consume(n)
					h.progress.Add(1)
				}
			}
		}
	}()
	waitCond(t, "rtStalled clear after recovery", 500*time.Millisecond, func() bool {
		return !p.sink.w.rtStalled.Load()
	})
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("Write after recovery: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not complete after recovery")
	}
	close(stop)
	<-consumerDone

	assertNoStallEvent(t, ch, 350*time.Millisecond)
}

// TestRtStalledClearedOnCancelCloseAndDrainExit verifies stale marks are
// dropped on every lifecycle exit so the monitor cannot turn them into a false
// EventDeviceLost later.
func TestRtStalledClearedOnCancelCloseAndDrainExit(t *testing.T) {
	t.Run("cancel-path", func(t *testing.T) {
		h := newTestFakeHandle(480, 48000, 8)
		p := openFakeAPIPlugin(t, h)
		setTestStallGrace(p, 30*time.Millisecond)
		ch := p.Events()
		cancel, writeDone := fillFakeRingAndWaitStall(t, p, h)
		cancel()
		select {
		case err := <-writeDone:
			if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrSinkClosed) {
				t.Fatalf("Write err=%v want context.Canceled/ErrSinkClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Write did not return after ctx cancel")
		}
		waitCond(t, "rtStalled clear after cancel", 500*time.Millisecond, func() bool {
			return !p.sink.w.rtStalled.Load()
		})
		assertNoStallEvent(t, ch, 300*time.Millisecond)
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("close-path", func(t *testing.T) {
		h := newTestFakeHandle(480, 48000, 8)
		p := openFakeAPIPlugin(t, h)
		setTestStallGrace(p, 30*time.Millisecond)
		ch := p.Events()
		w := p.sink.w
		cancel, writeDone := fillFakeRingAndWaitStall(t, p, h)
		defer cancel()
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if w.rtStalled.Load() {
			t.Fatal("rtStalled still set after Close")
		}
		select {
		case <-writeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Write did not return after Close")
		}
		select {
		case ev, ok := <-ch:
			if ok {
				t.Fatalf("unexpected event after Close: %+v", ev)
			}
		default:
		}
	})

	t.Run("drain-exit", func(t *testing.T) {
		h := newTestFakeHandle(480, 48000, 8)
		p := openFakeAPIPlugin(t, h)
		setTestStallGrace(p, 30*time.Millisecond)
		ch := p.Events()
		// Start a short utterance, then fill the fake ring to capacity with no
		// RT consumer so Drain stays in its full-ring wait until stall.
		if err := p.Write(t.Context(), makeMonoChunk(480, 22050)); err != nil {
			t.Fatalf("seed Write: %v", err)
		}
		h.mu.Lock()
		if free := h.capBytes - len(h.pending); free > 0 {
			h.pending = append(h.pending, make([]byte, free)...)
		}
		h.mu.Unlock()
		if h.writeSpace() != 0 {
			t.Fatalf("writeSpace=%d want 0 after fill", h.writeSpace())
		}
		dctx, dcancel := context.WithCancel(context.Background())
		drainDone := make(chan error, 1)
		go func() { drainDone <- p.Drain(dctx) }()
		waitCond(t, "serveDrain rtStalled latch", 2*time.Second, func() bool {
			return p.sink.w.rtStalled.Load()
		})
		dcancel()
		select {
		case err := <-drainDone:
			if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrDrainTimeout) {
				t.Fatalf("Drain err=%v want context.Canceled or ErrDrainTimeout", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Drain did not return after cancel")
		}
		waitCond(t, "rtStalled clear after Drain exit", 500*time.Millisecond, func() bool {
			return !p.sink.w.rtStalled.Load()
		})
		if h.active.Load() {
			t.Fatal("active gate still set after Drain exit")
		}
		if h.draining.Load() {
			t.Fatal("draining flag still set after Drain exit")
		}
		assertNoStallEvent(t, ch, 300*time.Millisecond)
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

// TestMonitorStallRequiresConsecutivePolls checks the monitor state machine
// directly: one stalled poll only arms a candidate; recovery (progress or
// read-space change / latch clear) between polls suppresses the event; a
// genuinely wedged ring emits on the second consecutive poll.
func TestMonitorStallRequiresConsecutivePolls(t *testing.T) {
	h := newTestFakeHandle(480, 48000, 8)
	if n := h.writePCM(make([]byte, 16)); n != 16 {
		t.Fatalf("writePCM accepted %d want 16", n)
	}
	events := make(chan Event, 1)
	stalled := true
	m := newMonitor(h, nil, "test", events, func() bool { return stalled })

	m.checkHealth() // poll 1: arm candidate only
	select {
	case ev := <-events:
		t.Fatalf("single poll emitted event: %+v", ev)
	default:
	}

	// Change read space between polls (recovery/consumption): no event, and
	// the candidate restarts from the new observation.
	h.consume(4)
	m.checkHealth()
	select {
	case ev := <-events:
		t.Fatalf("continuous progress emitted event: %+v", ev)
	default:
	}
	// Same progress and read space on the next poll: now confirmed stalled.
	m.checkHealth()
	ev, elapsed := waitStallEvent(t, events, 200*time.Millisecond)
	if ev.Kind != EventDeviceLost || !strings.Contains(ev.Reason, "stalled") {
		t.Fatalf("event=%+v want stalled device lost", ev)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("event delayed %s after confirmation", elapsed)
	}

	// Recovery by clearing the latch between polls must cancel a candidate.
	h2 := newTestFakeHandle(480, 48000, 8)
	if n := h2.writePCM(make([]byte, 16)); n != 16 {
		t.Fatalf("writePCM h2 accepted %d want 16", n)
	}
	events2 := make(chan Event, 1)
	stalled2 := true
	m2 := newMonitor(h2, nil, "test2", events2, func() bool { return stalled2 })
	m2.checkHealth()
	stalled2 = false
	m2.checkHealth()
	m2.checkHealth()
	select {
	case ev := <-events2:
		t.Fatalf("cleared latch emitted event: %+v", ev)
	default:
	}

	// Progress changing between polls but latch erroneously left set must not
	// emit on the second poll.
	h3 := newTestFakeHandle(480, 48000, 8)
	if n := h3.writePCM(make([]byte, 16)); n != 16 {
		t.Fatalf("writePCM h3 accepted %d want 16", n)
	}
	events3 := make(chan Event, 1)
	m3 := newMonitor(h3, nil, "test3", events3, func() bool { return true })
	m3.checkHealth()
	h3.progress.Add(1)
	m3.checkHealth()
	select {
	case ev := <-events3:
		t.Fatalf("progress between polls emitted event: %+v", ev)
	default:
	}
}
