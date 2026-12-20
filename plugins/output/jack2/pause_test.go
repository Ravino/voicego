//go:build !jack_real

package jack2

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func newPausePlugin(t *testing.T) (*APIPlugin, *stubBackend) {
	t.Helper()
	p := NewAPIPlugin(discardLogger())
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p, stubFromAPISink(t, p)
}

func TestAPIPluginPauseInterfaceAndCaps(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	if !p.Info().Caps.Pausable {
		t.Fatal("Info().Caps.Pausable=false before Open, want true")
	}
	if _, ok := any(p).(interface {
		Pause(context.Context) error
		Resume(context.Context) error
	}); !ok {
		t.Fatal("JACK APIPlugin does not implement PauseController")
	}
	if err := p.Pause(context.Background()); err == nil {
		t.Fatal("Pause before Open returned nil")
	}
	if err := p.Resume(context.Background()); err == nil {
		t.Fatal("Resume before Open returned nil")
	}
}

func TestAPIPluginPauseClosedAndNilCtx(t *testing.T) {
	p, _ := newPausePlugin(t)
	if err := p.Pause(nil); err == nil {
		t.Fatal("Pause(nil) returned nil")
	}
	if err := p.Resume(nil); err == nil {
		t.Fatal("Resume(nil) returned nil")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Pause(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pause(cancelled) err=%v, want context.Canceled", err)
	}
	if err := p.Resume(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Resume(cancelled) err=%v, want context.Canceled", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, err := range []error{p.Pause(context.Background()), p.Resume(context.Background())} {
		if !errors.Is(err, ErrSinkClosed) {
			t.Fatalf("after Close err=%v, want ErrSinkClosed", err)
		}
	}
}

func TestAPIPluginPauseNoStreamAndIdempotence(t *testing.T) {
	p, stub := newPausePlugin(t)
	w := p.sink.w
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause idle: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume idle: %v", err)
	}
	if w.paused || getStubPaused(stub) {
		t.Fatal("idle Pause changed paused gate")
	}

	if err := p.Write(t.Context(), rampChunk(441, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause twice: %v", err)
	}
	if !w.paused || !getStubPaused(stub) {
		t.Fatal("after double Pause, writer/stub not paused")
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume twice: %v", err)
	}
	if w.paused || getStubPaused(stub) {
		t.Fatal("after double Resume, writer/stub still paused")
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
}

// TestAPIPluginPauseFreezesRingNoUnderrunAndResumeExact covers the RT paused
// gate on the stub: queued bytes and the read pointer freeze while paused,
// no underrun is counted, and Pause/Resume do not reset resampler or stream
// state.
func TestAPIPluginPauseFreezesRingNoUnderrunAndResumeExact(t *testing.T) {
	p, stub := newPausePlugin(t)
	w := p.sink.w
	r := w.resampler.(*goLinearResampler)

	if err := p.Write(t.Context(), rampChunk(2205, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !w.streaming.Load() || !getStubActive(stub) {
		t.Fatalf("precondition: streaming=%v active=%v", w.streaming.Load(), getStubActive(stub))
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !w.paused || !getStubPaused(stub) {
		t.Fatal("not paused after Pause")
	}

	stub.mu.Lock()
	pendingBefore := stub.pending
	tailBefore := stub.tail
	ringAtTail := append([]byte(nil), stub.ring[tailBefore:min(tailBefore+32, len(stub.ring))]...)
	stub.mu.Unlock()
	if pendingBefore == 0 {
		t.Fatal("test precondition: empty ring after Write")
	}
	uttBefore := w.utterFrames
	if uttBefore == 0 {
		t.Fatal("test precondition: utterFrames=0")
	}
	phaseBefore, lastBefore, hasLastBefore, eofBefore := r.phase, r.last, r.hasLast, r.eof
	readBefore := stub.readSpace()

	// Several JACK periods pass while paused.
	time.Sleep(80 * time.Millisecond)

	stub.mu.Lock()
	pendingAfter := stub.pending
	tailAfter := stub.tail
	ringAtTailAfter := append([]byte(nil), stub.ring[tailAfter:min(tailAfter+32, len(stub.ring))]...)
	stub.mu.Unlock()
	if pendingAfter != pendingBefore {
		t.Fatalf("pending changed while paused: %d → %d", pendingBefore, pendingAfter)
	}
	if tailAfter != tailBefore {
		t.Fatalf("read pointer moved while paused: %d → %d", tailBefore, tailAfter)
	}
	if string(ringAtTailAfter) != string(ringAtTail) {
		t.Fatal("ring content at read pointer changed while paused")
	}
	if stub.readSpace() != readBefore {
		t.Fatal("readSpace changed while paused")
	}
	if got := stub.underruns.Load(); got != 0 {
		t.Fatalf("stub counted %d underruns while paused, want 0", got)
	}
	if got := getStubIdleDiscards(stub); got != 0 {
		t.Fatalf("idle discard branch fired %d times while paused (active must stay set)", got)
	}
	if w.streaming.Load() != true {
		t.Fatal("streaming cleared by Pause")
	}
	if r.phase != phaseBefore || r.last != lastBefore || r.hasLast != hasLastBefore || r.eof != eofBefore {
		t.Fatal("Pause modified resampler state")
	}
	if w.utterFrames != uttBefore {
		t.Fatalf("Pause modified utterFrames: %d → %d", uttBefore, w.utterFrames)
	}

	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if w.paused || getStubPaused(stub) {
		t.Fatal("still paused after Resume")
	}
	if !w.streaming.Load() || !getStubActive(stub) {
		t.Fatal("Resume disturbed streaming/active")
	}
	if r.phase != phaseBefore || r.last != lastBefore || r.hasLast != hasLastBefore || r.eof != eofBefore {
		t.Fatal("Resume reset resampler state")
	}
	if w.utterFrames != uttBefore {
		t.Fatalf("Resume modified utterFrames: %d → %d", uttBefore, w.utterFrames)
	}

	// After Resume the RT stub consumes from the same read pointer; the first
	// consumed period is the data that was frozen at the tail.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		stub.mu.Lock()
		tail := stub.tail
		stub.mu.Unlock()
		if tail != tailBefore {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	stub.mu.Lock()
	tailConsumed := stub.tail
	stub.mu.Unlock()
	if tailConsumed == tailBefore {
		t.Fatal("ring read pointer did not advance after Resume")
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
}

func TestAPIPluginDrainWhilePaused(t *testing.T) {
	p, stub := newPausePlugin(t)
	w := p.sink.w
	if err := p.Write(t.Context(), rampChunk(2205, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if stubPending(stub) == 0 {
		t.Fatal("test precondition: empty ring before Drain")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := p.Drain(ctx); err != nil {
		t.Fatalf("Drain while paused: %v", err)
	}
	if w.paused || getStubPaused(stub) {
		t.Fatal("Drain left paused gate set")
	}
	if w.streaming.Load() || getStubActive(stub) {
		t.Fatal("Drain left streaming/active set")
	}
	if got := stubPending(stub); got != 0 {
		t.Fatalf("Drain left %d bytes in ring", got)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume after Drain: %v", err)
	}
	if w.paused || getStubPaused(stub) {
		t.Fatal("Resume after Drain changed paused gate")
	}
}

func TestAPIPluginCancelWhilePaused(t *testing.T) {
	p, stub := newPausePlugin(t)
	w := p.sink.w
	if err := p.Write(t.Context(), rampChunk(2205, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := p.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel while paused: %v", err)
	}
	if w.paused || getStubPaused(stub) {
		t.Fatal("Cancel left paused gate set")
	}
	if w.streaming.Load() || getStubActive(stub) {
		t.Fatal("Cancel left streaming/active set")
	}
	if got := stubPending(stub); got != 0 {
		t.Fatalf("Cancel left %d bytes in ring", got)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume after Cancel: %v", err)
	}
	// Next Write starts a fresh stream cleanly.
	if err := p.Write(t.Context(), rampChunk(441, 22050)); err != nil {
		t.Fatalf("Write after Cancel: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain after Cancel: %v", err)
	}
	// Pause after Cancel/Resume works again.
	if err := p.Write(t.Context(), rampChunk(441, 22050)); err != nil {
		t.Fatalf("Write2: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause2: %v", err)
	}
	if !w.paused || !getStubPaused(stub) {
		t.Fatal("Pause after reused stream failed")
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume2: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain2: %v", err)
	}
}

func TestAPIPluginCloseWhilePaused(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	stub := stubFromAPISink(t, p)
	if err := p.Write(t.Context(), rampChunk(441, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !getStubPaused(stub) {
		t.Fatal("stub not paused before Close")
	}
	done := make(chan error, 1)
	go func() { done <- p.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close while paused: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close while paused hung")
	}
	if getStubPaused(stub) {
		t.Fatal("Close left RT paused gate set")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestAPIPluginPauseDeviceLostErrors(t *testing.T) {
	h := newFakeEventHandle()
	p := openAPIPluginWithHandle(t, h)
	defer p.Close()
	if err := p.Write(t.Context(), rampChunk(441, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	h.injectLoss(0x20)
	if err := p.Resume(t.Context()); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Resume after loss err=%v, want ErrDeviceLost", err)
	}
	if err := p.Pause(t.Context()); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Pause after loss err=%v, want ErrDeviceLost", err)
	}
}

// TestAPIPluginPauseRace exercises Pause/Resume alongside Write/Drain/Cancel
// and Close under the race detector.
func TestAPIPluginPauseRace(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		p := NewAPIPlugin(discardLogger())
		if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
			t.Fatalf("iter %d Open: %v", i, err)
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = p.Write(ctx, rampChunk(64, 22050))
				if j%3 == 0 {
					_ = p.Pause(ctx)
					_ = p.Pause(ctx)
					_ = p.Resume(ctx)
				}
				if j%10 == 0 {
					_ = p.Drain(ctx)
					_ = p.Cancel(ctx)
				}
			}
		}()
		time.Sleep(time.Millisecond)
		_ = p.Close()
		close(stop)
		wg.Wait()
		if err := p.Close(); err != nil {
			t.Fatalf("iter %d second Close: %v", i, err)
		}
	}
}

func TestAPIPluginPauseBeforeOpenMentionsMethod(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	err := p.Pause(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Pause before Open") {
		t.Fatalf("Pause before Open err=%v, want Pause before Open", err)
	}
}
