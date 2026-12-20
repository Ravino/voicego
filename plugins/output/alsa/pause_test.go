//go:build !alsa_real

package alsa

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func newPausePlugin(t *testing.T, device string) (*APIPlugin, *stubBackend) {
	t.Helper()
	p := NewAPIPlugin(discardAPILogger())
	if err := p.Open(t.Context(), apiCfg(device, 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p, stubFromAPISink(t, p)
}

// TestAPIPluginPauseInterfaceAndCaps pins the optional PauseController
// implementation and advertised Caps.Pausable metadata.
func TestAPIPluginPauseInterfaceAndCaps(t *testing.T) {
	p := NewAPIPlugin(discardAPILogger())
	if !p.Info().Caps.Pausable {
		t.Fatal("Info().Caps.Pausable=false before Open, want true")
	}
	if _, ok := any(p).(interface {
		Pause(context.Context) error
		Resume(context.Context) error
	}); !ok {
		t.Fatal("ALSA APIPlugin does not implement PauseController")
	}
	// Before Open both return an explicit error (consistent with Write).
	if err := p.Pause(context.Background()); err == nil {
		t.Fatal("Pause before Open returned nil")
	}
	if err := p.Resume(context.Background()); err == nil {
		t.Fatal("Resume before Open returned nil")
	}
}

func TestAPIPluginPauseClosedAndNilCtx(t *testing.T) {
	p, _ := newPausePlugin(t, "apitest-pause-closed")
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

func TestAPIPluginPauseNoActiveStreamAndIdempotence(t *testing.T) {
	p, stub := newPausePlugin(t, "apitest-pause-idle")
	w := p.sink.w

	// No active stream: Pause/Resume are no-ops.
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause idle: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume idle: %v", err)
	}
	if w.paused || stubPaused(stub) {
		t.Fatal("idle Pause changed paused state")
	}

	if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause twice: %v", err)
	}
	if !w.paused || !w.hwPaused || !stubPaused(stub) {
		t.Fatalf("after double Pause: writer.paused=%v hw=%v stub=%v", w.paused, w.hwPaused, stubPaused(stub))
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume twice: %v", err)
	}
	if w.paused || w.hwPaused || stubPaused(stub) {
		t.Fatal("after double Resume writer/stub still paused")
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
}

// TestAPIPluginPauseHardwarePreservesStateAndFreezesClock covers the
// snd_pcm_pause success path: pending frames/position and writer stream state
// are preserved, paused silence consumes nothing and fabricates no underrun,
// and Resume continues from the same position.
func TestAPIPluginPauseHardwarePreservesStateAndFreezesClock(t *testing.T) {
	p, stub := newPausePlugin(t, "apitest-pause-hw")
	w := p.sink.w

	if err := p.Write(t.Context(), apiChunk(800, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	uttBefore := w.uttFrames
	armedBefore := w.armedRate
	if uttBefore == 0 {
		t.Fatal("test precondition: uttFrames=0 after Write")
	}

	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !w.paused || !w.hwPaused || !stubPaused(stub) {
		t.Fatalf("after Pause: writer=%v hw=%v stub=%v", w.paused, w.hwPaused, stubPaused(stub))
	}
	if !w.streamArmed || w.needsPrepare {
		t.Fatalf("hardware pause changed stream state: streamArmed=%v needsPrepare=%v", w.streamArmed, w.needsPrepare)
	}
	if w.armedRate != armedBefore || w.uttFrames != uttBefore {
		t.Fatalf("hardware pause changed armedRate/uttFrames: %d/%d → %d/%d",
			armedBefore, uttBefore, w.armedRate, w.uttFrames)
	}
	pendingBefore := stubPending(stub)
	if pendingBefore <= 0 {
		t.Fatal("test precondition: no pending frames to freeze")
	}

	// Several simulated playback periods pass while paused: the clock must be
	// frozen (no consumption, no underrun).
	time.Sleep(40 * time.Millisecond)
	if got := stubPending(stub); got != pendingBefore {
		t.Fatalf("pending changed while paused: %d → %d", pendingBefore, got)
	}
	if got := stub.underruns.Load(); got != 0 {
		t.Fatalf("underruns while paused = %d, want 0", got)
	}
	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns while paused = %d, want 0", got)
	}

	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if w.paused || w.hwPaused || stubPaused(stub) {
		t.Fatal("still paused after Resume")
	}
	if !w.streamArmed || w.needsPrepare || w.armedRate != armedBefore || w.uttFrames != uttBefore {
		t.Fatalf("Resume changed preserved stream state: streamArmed=%v needsPrepare=%v armed=%d utt=%d",
			w.streamArmed, w.needsPrepare, w.armedRate, w.uttFrames)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
}

// TestAPIPluginPauseFallbackDropReArm covers the unsupported-hardware-pause
// path: drop + resampler reset + needsPrepare, preserving armedRate/uttFrames,
// and continuation on the next Write after Resume.
func TestAPIPluginPauseFallbackDropReArm(t *testing.T) {
	p, stub := newPausePlugin(t, "apitest-pause-fallback")
	w := p.sink.w
	setStubPauseErr(stub, errors.New("pause unsupported"))

	if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	uttBefore := w.uttFrames
	armedBefore := w.armedRate
	if uttBefore == 0 {
		t.Fatal("test precondition: uttFrames=0 after Write")
	}

	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause fallback: %v", err)
	}
	if !w.paused || w.hwPaused {
		t.Fatalf("after fallback Pause: writer=%v hw=%v, want true/false", w.paused, w.hwPaused)
	}
	if !w.needsPrepare {
		t.Fatal("fallback Pause did not set needsPrepare")
	}
	if !w.streamArmed {
		t.Fatal("fallback Pause cleared streamArmed; continuation must stay armed")
	}
	if w.armedRate != armedBefore || w.uttFrames != uttBefore {
		t.Fatalf("fallback Pause changed armedRate/uttFrames: %d/%d → %d/%d",
			armedBefore, uttBefore, w.armedRate, w.uttFrames)
	}
	if got := stubPending(stub); got != 0 {
		t.Fatalf("fallback drop left %d pending frames", got)
	}
	if stubPaused(stub) {
		t.Fatal("stub hardware pause flag set on fallback path")
	}

	// Pause twice is a no-op.
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause twice: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume soft: %v", err)
	}
	if w.paused || w.hwPaused {
		t.Fatal("soft Resume did not clear paused")
	}
	if !w.needsPrepare {
		t.Fatal("soft Resume cleared needsPrepare before next Write")
	}

	// The next Write after Resume prepares the PCM (needsPrepare) and continues
	// at the preserved armedRate.
	if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
		t.Fatalf("Write after soft Resume: %v", err)
	}
	if w.needsPrepare {
		t.Fatal("needsPrepare still true after continuation Write")
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain after soft Resume: %v", err)
	}
}

func TestAPIPluginPauseFailureLeavesUnpaused(t *testing.T) {
	p, stub := newPausePlugin(t, "apitest-pause-fail")
	w := p.sink.w
	if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	errDrop := errors.New("drop failed")
	setStubPauseErr(stub, errors.New("pause unsupported"))
	setStubDropErr(stub, errDrop)

	err := p.Pause(t.Context())
	if err == nil {
		t.Fatal("Pause succeeded although pause and drop both failed")
	}
	if !errors.Is(err, errDrop) {
		t.Fatalf("Pause err=%v does not wrap drop error", err)
	}
	if w.paused || w.hwPaused || stubPaused(stub) {
		t.Fatal("failed Pause left paused state set")
	}
	if stubPending(stub) == 0 {
		t.Fatal("failed drop discarded pending frames")
	}

	// Clearing the failure allows a subsequent Pause to succeed.
	setStubPauseErr(stub, nil)
	setStubDropErr(stub, nil)
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause after clearing error: %v", err)
	}
	if !w.paused || !w.hwPaused {
		t.Fatal("subsequent Pause did not pause")
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
}

func TestAPIPluginResumeHardwareFailureFallback(t *testing.T) {
	p, stub := newPausePlugin(t, "apitest-resume-fail")
	w := p.sink.w
	if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	setStubResumeErr(stub, errors.New("resume unsupported"))
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume fallback: %v", err)
	}
	if w.paused || w.hwPaused || stubPaused(stub) {
		t.Fatal("resume fallback left paused state")
	}
	if !w.needsPrepare {
		t.Fatal("resume fallback did not set needsPrepare")
	}
	if stubPending(stub) != 0 {
		t.Fatal("resume fallback drop did not discard hardware buffer")
	}
	if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
		t.Fatalf("Write after resume fallback: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain after resume fallback: %v", err)
	}
}

func TestAPIPluginResumeFallbackFailureStaysPaused(t *testing.T) {
	p, stub := newPausePlugin(t, "apitest-resume-fail2")
	w := p.sink.w
	if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	errDrop := errors.New("drop failed")
	setStubResumeErr(stub, errors.New("resume unsupported"))
	setStubDropErr(stub, errDrop)
	err := p.Resume(t.Context())
	if err == nil || !errors.Is(err, errDrop) {
		t.Fatalf("Resume err=%v, want drop error", err)
	}
	if !w.paused || !w.hwPaused || !stubPaused(stub) {
		t.Fatal("failed Resume cleared paused state")
	}
	setStubResumeErr(stub, nil)
	setStubDropErr(stub, nil)
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume retry: %v", err)
	}
	if w.paused || w.hwPaused || stubPaused(stub) {
		t.Fatal("Resume retry did not unpause")
	}
}

func TestAPIPluginDrainWhilePaused(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fallback  bool
		device    string
		sleepTest bool
	}{
		{name: "hardware", fallback: false, device: "apitest-drain-pause-hw"},
		{name: "fallback", fallback: true, device: "apitest-drain-pause-soft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, stub := newPausePlugin(t, tc.device)
			w := p.sink.w
			if tc.fallback {
				setStubPauseErr(stub, errors.New("pause unsupported"))
			}
			if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := p.Pause(t.Context()); err != nil {
				t.Fatalf("Pause: %v", err)
			}
			if !w.paused {
				t.Fatal("not paused before Drain")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := p.Drain(ctx); err != nil {
				t.Fatalf("Drain while paused: %v", err)
			}
			if w.paused || w.hwPaused || stubPaused(stub) {
				t.Fatal("Drain left paused state set")
			}
			if w.streamArmed {
				t.Fatal("Drain did not end the stream")
			}
			if stubPending(stub) != 0 {
				t.Fatalf("Drain left %d pending frames", stubPending(stub))
			}
			if got := p.Underruns(); got != 0 {
				t.Fatalf("Underruns after Drain while paused = %d, want 0", got)
			}
			// Pause after Drain is an idle no-op.
			if err := p.Pause(t.Context()); err != nil {
				t.Fatalf("Pause after Drain: %v", err)
			}
			if w.paused || stubPaused(stub) {
				t.Fatal("Pause after Drain changed paused state")
			}
		})
	}
}

func TestAPIPluginCancelWhilePaused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fallback bool
		device   string
	}{
		{name: "hardware", fallback: false, device: "apitest-cancel-pause-hw"},
		{name: "fallback", fallback: true, device: "apitest-cancel-pause-soft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, stub := newPausePlugin(t, tc.device)
			w := p.sink.w
			if tc.fallback {
				setStubPauseErr(stub, errors.New("pause unsupported"))
			}
			if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := p.Pause(t.Context()); err != nil {
				t.Fatalf("Pause: %v", err)
			}
			if err := p.Cancel(t.Context()); err != nil {
				t.Fatalf("Cancel while paused: %v", err)
			}
			if w.paused || w.hwPaused || stubPaused(stub) {
				t.Fatal("Cancel left paused state set")
			}
			if w.streamArmed {
				t.Fatal("Cancel left stream armed")
			}
			if stubPending(stub) != 0 {
				t.Fatalf("Cancel left %d pending frames", stubPending(stub))
			}
			// Resume after Cancel is a no-op; next Write starts fresh.
			if err := p.Resume(t.Context()); err != nil {
				t.Fatalf("Resume after Cancel: %v", err)
			}
			setStubPauseErr(stub, nil)
			if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
				t.Fatalf("Write after Cancel: %v", err)
			}
			if err := p.Drain(t.Context()); err != nil {
				t.Fatalf("Drain after Cancel: %v", err)
			}
		})
	}
}

func TestAPIPluginCloseWhilePaused(t *testing.T) {
	p := NewAPIPlugin(discardAPILogger())
	if err := p.Open(t.Context(), apiCfg("apitest-close-pause", 22050)); err != nil {
		t.Fatalf("Open: %v", err)
	}
	stub := stubFromAPISink(t, p)
	if err := p.Write(t.Context(), apiChunk(400, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !stubPaused(stub) {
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
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestAPIPluginPauseRace exercises Pause/Resume alongside Write/Drain/Cancel
// and Close under the race detector. Errors from racing Close are ignored;
// the test asserts no data race and a clean final Close.
func TestAPIPluginPauseRace(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		p := NewAPIPlugin(discardAPILogger())
		device := "apitest-pause-race-" + string(rune('a'+i))
		if err := p.Open(t.Context(), apiCfg(device, 22050)); err != nil {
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
				_ = p.Write(ctx, apiChunk(64, 22050))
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
	p := NewAPIPlugin(discardAPILogger())
	err := p.Pause(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Pause before Open") {
		t.Fatalf("Pause before Open err=%v, want Pause before Open", err)
	}
}
