//go:build jack_real

package jack2

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/sink"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// Headless jack_real tests: every test injects a fake jackHandle through
// Plugin.openBackend (or drives the writer directly). None connects to a JACK
// server — not even libjack's client-open path — so they are safe beside the
// owner's live PipeWire/JACK stack. Tests that need a real server live in
// jack2_real_test.go and require an explicitly isolated dummy server.

func headlessLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func headlessAPICfg() apisink.Config {
	return apisink.Config{
		Name: "jack2",
		Format: types.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: types.FormatS16LE,
		},
		Extra: map[string]any{
			"ring_periods":     512,
			"max_chunk_frames": 4096,
			"drain_fudge_ms":   1,
		},
	}
}

func headlessChunk(nFrames, rate int) apisink.AudioChunk {
	pcm := make([]byte, nFrames*2)
	for i := 0; i < nFrames; i++ {
		v := int16((i % 64) * 200)
		pcm[2*i] = byte(v)
		pcm[2*i+1] = byte(v >> 8)
	}
	return apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

// headlessHandle wraps the tagless safetyFakeHandle (an in-process RT consumer)
// and adds injectable device-loss / sample-rate-reset status or a close error.
type headlessHandle struct {
	*safetyFakeHandle

	lost     atomic.Bool
	resync   atomic.Bool
	status   atomic.Int32
	newRate  atomic.Int32
	closeErr error
}

func newHeadlessHandle(period, rate int) *headlessHandle {
	return &headlessHandle{safetyFakeHandle: newSafetyFakeHandle(period, rate)}
}

func (h *headlessHandle) injectLoss(code int) {
	h.status.Store(int32(code))
	h.lost.Store(true)
}

func (h *headlessHandle) injectResync(rate int) {
	h.newRate.Store(int32(rate))
	h.resync.Store(true)
}

func (h *headlessHandle) deviceStatus() (bool, bool, int) {
	return h.lost.Load(), h.resync.Load(), int(h.status.Load())
}

func (h *headlessHandle) resetSampleRate() int {
	if !h.resync.Load() {
		return 0
	}
	return int(h.newRate.Load())
}

func (h *headlessHandle) close() error {
	return errors.Join(h.safetyFakeHandle.close(), h.closeErr)
}

func openHeadlessAPIPlugin(t *testing.T, h jackHandle, r resampler) *APIPlugin {
	t.Helper()
	p := NewAPIPlugin(headlessLogger())
	p.inner.openBackend = func(context.Context, extraConfig, sink.PCMFormat, *slog.Logger) (jackHandle, resampler, error) {
		return h, r, nil
	}
	if err := p.Open(t.Context(), headlessAPICfg()); err != nil {
		t.Fatalf("Open(injected handle): %v", err)
	}
	return p
}

func waitHeadlessEvent(t *testing.T, ch <-chan Event, timeout time.Duration) Event {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for device event", timeout)
		return Event{}
	}
}

func assertNoHeadlessEvent(t *testing.T, ch <-chan Event, wait time.Duration) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("unexpected duplicate event: %+v", ev)
	case <-time.After(wait):
	}
}

// TestRealAPIPluginInjectedLossAndResync covers the monitor's shutdown /
// sample-rate callbacks (injected through the fake handle) under jack_real:
// one EventDeviceLost, one EventDeviceReset, fail-fast Write/Drain/Cancel,
// Close error propagation, channel close and Open-after-Close rejection.
func TestRealAPIPluginInjectedLossAndResync(t *testing.T) {
	h := newHeadlessHandle(1024, 48000)
	h.closeErr = errors.New("injected close failure")
	p := openHeadlessAPIPlugin(t, h, &safetyFakeResampler{})
	events := p.Events()

	h.injectLoss(0x20) // JackServerError
	ev := waitHeadlessEvent(t, events, 2*devicePollInterval+500*time.Millisecond)
	if ev.Kind != EventDeviceLost {
		t.Fatalf("event kind=%v want EventDeviceLost", ev.Kind)
	}
	if !strings.Contains(ev.Reason, "0x20") {
		t.Fatalf("event reason=%q want status 0x20", ev.Reason)
	}
	assertNoHeadlessEvent(t, events, 3*devicePollInterval)

	h.injectResync(44100)
	ev = waitHeadlessEvent(t, events, 2*devicePollInterval+500*time.Millisecond)
	if ev.Kind != EventDeviceReset {
		t.Fatalf("event kind=%v want EventDeviceReset", ev.Kind)
	}
	if ev.SampleRate != 44100 {
		t.Fatalf("SampleRate=%d want 44100", ev.SampleRate)
	}
	if !strings.Contains(ev.Reason, "44100") {
		t.Fatalf("Reason=%q want mention 44100", ev.Reason)
	}
	assertNoHeadlessEvent(t, events, 3*devicePollInterval)

	if err := p.Write(t.Context(), headlessChunk(256, 22050)); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Write err=%v want ErrDeviceLost", err)
	}
	if err := p.Drain(t.Context()); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Drain err=%v want ErrDeviceLost", err)
	}
	if err := p.Cancel(t.Context()); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Cancel err=%v want ErrDeviceLost", err)
	}

	done := make(chan error, 1)
	go func() { done <- p.Close() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "injected close failure") {
			t.Fatalf("Close err=%v want injected close failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung after injected device loss")
	}
	if _, ok := <-events; ok {
		t.Fatal("events channel still open after Close")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close err=%v want nil", err)
	}
	if err := p.Open(t.Context(), headlessAPICfg()); err == nil || !strings.Contains(err.Error(), "Open after Close") {
		t.Fatalf("Open after Close err=%v want Open after Close rejection", err)
	}
}

// TestRealAPIPluginInjectedResyncOnly verifies a sample-rate change alone
// maps to EventDeviceReset and fails subsequent operations fast.
func TestRealAPIPluginInjectedResyncOnly(t *testing.T) {
	h := newHeadlessHandle(480, 48000)
	p := openHeadlessAPIPlugin(t, h, &safetyFakeResampler{})
	events := p.Events()
	defer p.Close()

	h.injectResync(96000)
	ev := waitHeadlessEvent(t, events, 2*devicePollInterval+500*time.Millisecond)
	if ev.Kind != EventDeviceReset || ev.SampleRate != 96000 {
		t.Fatalf("event=%+v want EventDeviceReset/96000", ev)
	}
	if err := p.Write(t.Context(), headlessChunk(128, 22050)); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Write after resync err=%v want ErrDeviceLost", err)
	}
}

// TestRealWriterRealSRCEdgeRates drives the writer goroutine with the REAL
// libsamplerate resampler and an injected in-process handle: every edge rate
// (8k floor, 16k, 22.05k, 48k) and a repeated same-rate utterance (EOF-latch
// reset) must write and drain cleanly.
func TestRealWriterRealSRCEdgeRates(t *testing.T) {
	const dstRate = 48000
	const maxChunk = 4096
	h := newSafetyFakeHandle(480, dstRate)
	r, err := newSRCResampler(22050, dstRate, maxChunk)
	if err != nil {
		t.Fatalf("newSRCResampler: %v", err)
	}
	w := newWriter(h, r, headlessLogger(), 22050, maxChunk, 0)
	w.start()
	defer func() { _ = w.stop() }()

	submit := func(ctx context.Context, cmd *writeCmd) error {
		if cmd.done == nil {
			cmd.done = make(chan error, 1)
		}
		return w.submit(ctx, cmd)
	}

	rates := []int{22050, 8000, 16000, 48000, 22050}
	prevBytes := w.bytesIn.Load()
	for i, rate := range rates {
		ctx := context.Background()
		if err := submit(ctx, &writeCmd{kind: cmdKindSetRate, ctx: ctx, rate: rate}); err != nil {
			t.Fatalf("utterance %d SetRate(%d): %v", i, rate, err)
		}
		frames := 800
		if err := submit(ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: make([]byte, frames*2)}); err != nil {
			t.Fatalf("utterance %d (%d Hz) Write: %v", i, rate, err)
		}
		start := time.Now()
		if err := submit(ctx, &writeCmd{kind: cmdKindDrain, ctx: ctx}); err != nil {
			t.Fatalf("utterance %d (%d Hz) Drain: %v", i, rate, err)
		}
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("utterance %d (%d Hz) Drain took %s", i, rate, elapsed)
		}
		if rs := h.readSpace(); rs != 0 {
			t.Fatalf("utterance %d (%d Hz): readSpace=%d after Drain", i, rate, rs)
		}
		gotBytes := w.bytesIn.Load()
		if gotBytes <= prevBytes {
			t.Fatalf("utterance %d (%d Hz): bytesIn did not grow (%d -> %d)", i, rate, prevBytes, gotBytes)
		}
		prevBytes = gotBytes
		if snap := w.Snapshot(); snap.Streaming {
			t.Fatalf("utterance %d (%d Hz): snapshot still Streaming after Drain", i, rate)
		}
	}
}

// TestRealWriterRealSRCCancel exercises serveCancel's active-gate discard
// barrier with the real SRC resampler and then reuses the writer.
func TestRealWriterRealSRCCancel(t *testing.T) {
	h := newSafetyFakeHandle(480, 48000)
	r, err := newSRCResampler(22050, 48000, 4096)
	if err != nil {
		t.Fatalf("newSRCResampler: %v", err)
	}
	w := newWriter(h, r, headlessLogger(), 22050, 4096, 0)
	w.start()
	defer func() { _ = w.stop() }()

	ctx := context.Background()
	submit := func(cmd *writeCmd) error {
		cmd.ctx = ctx
		cmd.done = make(chan error, 1)
		return w.submit(ctx, cmd)
	}
	if err := submit(&writeCmd{kind: cmdKindWrite, pcm: make([]byte, 1600*2)}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := submit(&writeCmd{kind: cmdKindCancel}); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if w.streaming.Load() {
		t.Fatal("streaming still true after Cancel")
	}
	if h.active.Load() {
		t.Fatal("handle active still true after Cancel")
	}
	if err := submit(&writeCmd{kind: cmdKindWrite, pcm: make([]byte, 400*2)}); err != nil {
		t.Fatalf("Write after Cancel: %v", err)
	}
	if err := submit(&writeCmd{kind: cmdKindDrain}); err != nil {
		t.Fatalf("Drain after Cancel: %v", err)
	}
}

// stalledHandle models a wedged RT consumer: readSpace never empties.
type stalledHandle struct {
	*safetyFakeHandle
}

func (s *stalledHandle) readSpace() int { return 1024 }

// blockedHandle models a full ringbuffer whose RT consumer accepts nothing.
type blockedHandle struct {
	*safetyFakeHandle
}

func (b *blockedHandle) writeStereo([]byte) int { return 0 }
func (b *blockedHandle) writeSpace() int        { return 0 }
func (b *blockedHandle) readSpace() int         { return 0 }

// TestRealWriterTimeoutBackpressureAndLoss covers the writer error paths with
// the real resampler: drain deadline (ErrDrainTimeout), context cancellation
// during ringbuffer backpressure, cancel-context during Drain, and device loss
// fail-fast via the C-status-equivalent handle callbacks.
func TestRealWriterTimeoutBackpressureAndLoss(t *testing.T) {
	t.Run("drain-timeout", func(t *testing.T) {
		h := &stalledHandle{newSafetyFakeHandle(480, 48000)}
		r, err := newSRCResampler(22050, 48000, 1024)
		if err != nil {
			t.Fatalf("newSRCResampler: %v", err)
		}
		w := newWriter(h, r, headlessLogger(), 22050, 1024, 30*time.Millisecond)
		w.start()
		defer func() { _ = w.stop() }()
		ctx := context.Background()
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: make([]byte, 256*2)}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		start := time.Now()
		err = submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindDrain, ctx: ctx})
		if !errors.Is(err, ErrDrainTimeout) {
			t.Fatalf("Drain err=%v want ErrDrainTimeout", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("bounded Drain took %s", elapsed)
		}
	})

	t.Run("backpressure-ctx", func(t *testing.T) {
		h := &blockedHandle{newSafetyFakeHandle(480, 48000)}
		r, err := newSRCResampler(22050, 48000, 1024)
		if err != nil {
			t.Fatalf("newSRCResampler: %v", err)
		}
		w := newWriter(h, r, headlessLogger(), 22050, 1024, 0)
		w.start()
		defer func() { _ = w.stop() }()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		err = submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: make([]byte, 256*2)})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Write under full ring err=%v want context.DeadlineExceeded", err)
		}
	})

	t.Run("drain-ctx-cancel", func(t *testing.T) {
		h := &stalledHandle{newSafetyFakeHandle(480, 48000)}
		r, err := newSRCResampler(22050, 48000, 1024)
		if err != nil {
			t.Fatalf("newSRCResampler: %v", err)
		}
		w := newWriter(h, r, headlessLogger(), 22050, 1024, 0)
		w.start()
		defer func() { _ = w.stop() }()
		ctx := context.Background()
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: make([]byte, 256*2)}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		err = submitSafetyCmd(w, dctx, &writeCmd{kind: cmdKindDrain, ctx: dctx})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cancelled Drain err=%v want context.DeadlineExceeded", err)
		}
	})

	t.Run("device-loss-fail-fast", func(t *testing.T) {
		h := newHeadlessHandle(480, 48000)
		r, err := newSRCResampler(22050, 48000, 1024)
		if err != nil {
			t.Fatalf("newSRCResampler: %v", err)
		}
		w := newWriter(h, r, headlessLogger(), 22050, 1024, 0)
		w.start()
		defer func() { _ = w.stop() }()
		h.injectLoss(0x20)
		ctx := context.Background()
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindWrite, ctx: ctx, pcm: make([]byte, 128*2)}); !errors.Is(err, ErrDeviceLost) {
			t.Fatalf("Write after loss err=%v want ErrDeviceLost", err)
		}
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindDrain, ctx: ctx}); !errors.Is(err, ErrDeviceLost) {
			t.Fatalf("Drain after loss err=%v want ErrDeviceLost", err)
		}
		if err := submitSafetyCmd(w, ctx, &writeCmd{kind: cmdKindCancel, ctx: ctx}); !errors.Is(err, ErrDeviceLost) {
			t.Fatalf("Cancel after loss err=%v want ErrDeviceLost", err)
		}
	})
}

// TestRealAPIPluginFormatValidationNoServer guards the real-tag Open
// validation paths without calling defaultOpenBackend.
func TestRealAPIPluginFormatValidationNoServer(t *testing.T) {
	p := NewAPIPlugin(headlessLogger())
	bad := []apisink.Config{
		{Name: "jack2", Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.SampleFormat(99)}},
		{Name: "jack2", Format: types.PCMFormat{SampleRate: 22050, Channels: 2, SampleFormat: types.FormatS16LE}},
		{Name: "jack2", Format: types.PCMFormat{SampleRate: 0, Channels: 1, SampleFormat: types.FormatS16LE}},
		{Name: "jack2", Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE}, Extra: map[string]any{"ports": []any{"only_one"}}},
		{Name: "jack2", Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE}, Extra: map[string]any{"ring_periods": 1}},
		{Name: "jack2", Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE}, Extra: map[string]any{"max_chunk_frames": 0}},
	}
	for i, cfg := range bad {
		if err := p.Open(t.Context(), cfg); err == nil {
			t.Fatalf("case %d: Open succeeded; want validation error", i)
		}
	}
}
