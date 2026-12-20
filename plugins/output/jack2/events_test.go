//go:build !jack_real

package jack2

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/sink"
)

// fakeEventHandle is a minimal jackHandle injected through Plugin.openBackend
// for supervision tests that need controllable loss/reset/close behaviour
// without the stub's simulated RT goroutine.
type fakeEventHandle struct {
	ach sink.AchievedParams

	lost   atomic.Bool
	status atomic.Int32
	resync atomic.Bool
	rate   atomic.Int32

	closeErr error
	closeOne sync.Once
	closed   atomic.Bool
}

func newFakeEventHandle() *fakeEventHandle {
	return &fakeEventHandle{
		ach: sink.AchievedParams{
			PeriodFrames: 1024,
			BufferFrames: 3072,
			SampleRate:   48000,
			Channels:     2,
		},
	}
}

func (f *fakeEventHandle) injectLoss(code int) {
	f.status.Store(int32(code))
	f.lost.Store(true)
}

func (f *fakeEventHandle) injectResync(rate int) {
	f.rate.Store(int32(rate))
	f.resync.Store(true)
}

func (f *fakeEventHandle) writeStereo(stereo []byte) int { return len(stereo) }
func (f *fakeEventHandle) writeSpace() int               { return 1 << 20 }
func (f *fakeEventHandle) readSpace() int                { return 0 }
func (f *fakeEventHandle) periodSleep() int64            { return int64(time.Millisecond) }
func (f *fakeEventHandle) setActive(bool)                {}
func (f *fakeEventHandle) setPaused(bool)                {}
func (f *fakeEventHandle) prefillSilence(frames int) int { return frames }
func (f *fakeEventHandle) readUnderruns() uint64         { return 0 }
func (f *fakeEventHandle) achieved() sink.AchievedParams { return f.ach }
func (f *fakeEventHandle) deviceStatus() (bool, bool, int) {
	return f.lost.Load(), f.resync.Load(), int(f.status.Load())
}
func (f *fakeEventHandle) resetSampleRate() int {
	if !f.resync.Load() {
		return 0
	}
	return int(f.rate.Load())
}
func (f *fakeEventHandle) close() error {
	f.closeOne.Do(func() { f.closed.Store(true) })
	return f.closeErr
}

func openAPIPluginWithHandle(t *testing.T, h jackHandle) *APIPlugin {
	t.Helper()
	p := NewAPIPlugin(discardLogger())
	p.inner.openBackend = func(context.Context, extraConfig, sink.PCMFormat, *slog.Logger) (jackHandle, resampler, error) {
		return h, &safetyFakeResampler{}, nil
	}
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	return p
}

func waitEvent(t *testing.T, ch <-chan Event, timeout time.Duration) Event {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for device event", timeout)
		return Event{}
	}
}

func assertNoEvent(t *testing.T, ch <-chan Event, wait time.Duration) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("unexpected duplicate event: %+v", ev)
	case <-time.After(wait):
	}
}

// TestMonitorEmitsDeviceLostOnceAndWriterFailsFast covers the fake-handle
// path (Plugin.openBackend seam): loss emits exactly one EventDeviceLost
// within the health-poll window, Write/Drain fail fast with ErrDeviceLost,
// and Close stays idempotent even when backend close returns an error.
func TestMonitorEmitsDeviceLostOnceAndWriterFailsFast(t *testing.T) {
	h := newFakeEventHandle()
	p := openAPIPluginWithHandle(t, h)
	events := p.Events()

	h.injectLoss(0x20) // JackServerError
	ev := waitEvent(t, events, 2*devicePollInterval+400*time.Millisecond)
	if ev.Kind != EventDeviceLost {
		t.Fatalf("event kind=%v want EventDeviceLost", ev.Kind)
	}
	if !strings.Contains(ev.Reason, "0x20") {
		t.Fatalf("event reason=%q want status 0x20", ev.Reason)
	}
	// Sticky lost flag must not re-emit on later health ticks.
	assertNoEvent(t, events, 3*devicePollInterval)

	if err := p.Write(t.Context(), rampChunk(256, 22050)); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Write err=%v want ErrDeviceLost", err)
	}
	if err := p.Drain(t.Context()); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Drain err=%v want ErrDeviceLost", err)
	}
	if err := p.Cancel(t.Context()); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Cancel err=%v want ErrDeviceLost", err)
	}

	// Close after loss with a backend close error: must not hang, must still
	// close the event channel, and a second Close is a nil-error no-op.
	h.closeErr = errors.New("deactivate failed after loss")
	done := make(chan error, 1)
	go func() { done <- p.Close() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("first Close returned nil; want backend close error propagated")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung after device loss")
	}
	if _, ok := <-events; ok {
		t.Fatal("events channel still open after Close")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close err=%v want nil", err)
	}
	p2 := NewAPIPlugin(discardLogger())
	_ = p2.Close() // Close before Open closes events idempotently
}

// TestMonitorEmitsSampleRateResetOnce verifies the sample-rate callback
// translates into one EventDeviceReset carrying the new rate.
func TestMonitorEmitsSampleRateResetOnce(t *testing.T) {
	h := newFakeEventHandle()
	p := openAPIPluginWithHandle(t, h)
	events := p.Events()
	defer p.Close()

	h.injectResync(44100)
	ev := waitEvent(t, events, 2*devicePollInterval+400*time.Millisecond)
	if ev.Kind != EventDeviceReset {
		t.Fatalf("event kind=%v want EventDeviceReset", ev.Kind)
	}
	if ev.SampleRate != 44100 {
		t.Fatalf("SampleRate=%d want 44100", ev.SampleRate)
	}
	if !strings.Contains(ev.Reason, "44100") {
		t.Fatalf("Reason=%q want mention 44100", ev.Reason)
	}
	assertNoEvent(t, events, 3*devicePollInterval)

	if err := p.Write(t.Context(), rampChunk(256, 22050)); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Write after rate reset err=%v want ErrDeviceLost", err)
	}
}

// TestStubInjectDeviceLossAndRateChange exercises the default-tag stub hooks
// end-to-end through APIPlugin: loss and rate-change events, sticky status,
// APIPlugin Events channel identity and Close ordering.
func TestStubInjectDeviceLossAndRateChange(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	eventsBefore := p.Events()
	if eventsBefore == nil {
		t.Fatal("Events() returned nil before Open")
	}
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if p.Events() != eventsBefore {
		t.Fatal("Events() channel changed across Open")
	}
	stub := stubFromAPISink(t, p)

	stub.injectRateChange(96000)
	ev := waitEvent(t, eventsBefore, 2*devicePollInterval+400*time.Millisecond)
	if ev.Kind != EventDeviceReset || ev.SampleRate != 96000 {
		t.Fatalf("rate event=%+v want EventDeviceReset/96000", ev)
	}

	stub.injectDeviceLoss(0x20)
	ev = waitEvent(t, eventsBefore, 2*devicePollInterval+400*time.Millisecond)
	if ev.Kind != EventDeviceLost || !strings.Contains(ev.Reason, "0x20") {
		t.Fatalf("loss event=%+v want EventDeviceLost/0x20", ev)
	}
	assertNoEvent(t, eventsBefore, 3*devicePollInterval)

	// Close must stop monitor/writer and close events once; stub close errors
	// are suppressed after device loss.
	stub.setCloseErr(errors.New("ignored after loss"))
	done := make(chan error, 1)
	go func() { done <- p.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close err=%v want nil after loss", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung after stub device loss")
	}
	if _, ok := <-eventsBefore; ok {
		t.Fatal("events channel still open after Close")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close err=%v want nil", err)
	}
}

// TestStubLossDuringDrainFailsFast injects loss while Drain is parked in the
// ringbuffer-empty barrier; Drain must return ErrDeviceLost promptly instead
// of waiting out the multi-second drain deadline.
func TestStubLossDuringDrainFailsFast(t *testing.T) {
	p := NewAPIPlugin(discardLogger())
	if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)
	setStubPinned(stub, true)

	if err := p.Write(t.Context(), rampChunk(4000, 22050)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- p.Drain(t.Context()) }()
	time.Sleep(20 * time.Millisecond)
	stub.injectDeviceLoss(0x20)

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrDeviceLost) {
			t.Fatalf("Drain err=%v want ErrDeviceLost", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Drain did not fail fast after device loss")
	}
}

// TestStubLossDuringWriteFailsFast injects loss while Write is parked on a
// full ringbuffer; pushToRing must observe the loss and return promptly.
func TestStubLossDuringWriteFailsFast(t *testing.T) {
	cfg := apiDefaultCfg()
	cfg.Extra["ring_periods"] = 2
	p := NewAPIPlugin(discardLogger())
	if err := p.Open(t.Context(), cfg); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)
	setStubPinned(stub, true)

	errCh := make(chan error, 1)
	go func() { errCh <- p.Write(t.Context(), rampChunk(4000, 22050)) }()
	time.Sleep(20 * time.Millisecond)
	stub.injectDeviceLoss(0x20)

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrDeviceLost) {
			t.Fatalf("Write err=%v want ErrDeviceLost", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Write did not fail fast after device loss")
	}
}

// TestAPIPluginEventsCloseConcurrentRace hammers inject+Close so -race and
// the close ordering (monitor Done before events close) are exercised.
func TestAPIPluginEventsCloseConcurrentRace(t *testing.T) {
	for i := 0; i < 20; i++ {
		p := NewAPIPlugin(discardLogger())
		ev := p.Events()
		if err := p.Open(t.Context(), apiDefaultCfg()); err != nil {
			t.Fatalf("iter %d Open: %v", i, err)
		}
		stub := stubFromAPISink(t, p)
		stub.injectDeviceLoss(0x20)
		// Drain whatever event arrives if any, then close; closing while the
		// monitor may be about to send must not race.
		done := make(chan error, 1)
		go func() { done <- p.Close() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("iter %d Close err=%v", i, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d Close hung", i)
		}
		// Channel is now closed; any buffered event is consumed, then zero.
		for range ev {
		}
	}
}
