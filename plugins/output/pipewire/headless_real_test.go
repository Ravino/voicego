//go:build pipewire_real

package pipewire

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	intsink "voicego/internal/sink"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// Headless pipewire_real tests: none connects to a PipeWire daemon. They
// exercise the real-tag build's API adapter/writer/monitor via an injected
// fake handle, or verify the missing-library degradation path via
// VOICEGO_PIPEWIRE_LIBRARY (dlopen fails before any daemon contact).

func headlessLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func headlessAPIConfig(extra map[string]any) apisink.Config {
	m := map[string]any{
		"rate":             48000,
		"latency_ms":       10,
		"ring_periods":     8,
		"max_chunk_frames": 4096,
		"drain_fudge_ms":   0,
		"format":           "f32le",
	}
	for k, v := range extra {
		m[k] = v
	}
	return apisink.Config{
		Name: "pipewire",
		Format: types.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: types.FormatS16LE,
		},
		Extra: m,
	}
}

func headlessS16Chunk(frames, rate int, sample int16) apisink.AudioChunk {
	pcm := make([]byte, frames*2)
	for i := 0; i < frames; i++ {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	return apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

func openHeadlessAPIPlugin(t *testing.T, h *testFakeHandle, cfg apisink.Config) *APIPlugin {
	t.Helper()
	p := NewAPIPlugin(headlessLogger())
	p.inner.openBackend = func(ctx context.Context, ec extraConfig, pcm intsink.PCMFormat, logger *slog.Logger) (pipewireHandle, resampler, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		r, err := newResampler(pcm.SampleRate, ec.Rate, ec.MaxChunkFrames)
		if err != nil {
			return nil, nil, err
		}
		return h, r, nil
	}
	if err := p.Open(t.Context(), cfg); err != nil {
		t.Fatalf("Open(injected fake): %v", err)
	}
	return p
}

func waitHeadlessEvent(t *testing.T, ch <-chan Event, timeout time.Duration) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("events channel closed while waiting")
		}
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for event", timeout)
		return Event{}
	}
}

func TestRealProbeMissingLibraryDegrades(t *testing.T) {
	t.Setenv("VOICEGO_PIPEWIRE_LIBRARY", "/nonexistent/voicego-libpipewire-missing.so.0")
	p := NewAPIPlugin(headlessLogger())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Probe(cancelled)=%v want context.Canceled", err)
	}

	err := p.Probe(t.Context())
	if err == nil {
		t.Fatal("Probe with missing library returned nil")
	}
	if !errors.Is(err, apisink.ErrUnavailable) {
		t.Errorf("Probe err=%v does not wrap sink.ErrUnavailable", err)
	}
	if !errors.Is(err, ErrLibraryUnavailable) {
		t.Errorf("Probe err=%v does not wrap ErrLibraryUnavailable", err)
	}

	oerr := p.Open(t.Context(), headlessAPIConfig(nil))
	if oerr == nil {
		t.Fatal("Open with missing library returned nil")
	}
	if !errors.Is(oerr, ErrOpenFailed) || !errors.Is(oerr, apisink.ErrUnavailable) || !errors.Is(oerr, ErrLibraryUnavailable) {
		t.Fatalf("Open err=%v want ErrOpenFailed+ErrUnavailable+ErrLibraryUnavailable", oerr)
	}
}

func TestRealHeadlessAPILifecyclePauseEvents(t *testing.T) {
	h := newTestFakeHandle(480, 48000, 8)
	h.closeErr = errors.New("injected close failure")
	p := openHeadlessAPIPlugin(t, h, headlessAPIConfig(nil))
	ch := p.Events()

	ach := p.Info().Achieved
	if ach.SampleRate != 48000 || ach.PeriodFrames != 480 || ach.Channels != 2 || ach.BackendResample {
		t.Fatalf("Achieved=%+v", ach)
	}
	if p.Info().Name != "pipewire" || !p.Info().Caps.EventSource || !p.Info().Caps.Pausable || !p.Info().Caps.StreamConfigurable {
		t.Fatalf("Info=%+v", p.Info())
	}

	if err := p.Write(t.Context(), headlessS16Chunk(480, 48000, 4096)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !h.active.Load() {
		t.Fatal("fake handle active=false after Write")
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !h.paused.Load() {
		t.Fatal("pause did not set RT paused gate")
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("second Pause: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if h.paused.Load() {
		t.Fatal("resume did not clear paused gate")
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("second Resume: %v", err)
	}

	// Drain while the fake RT never consumes must honour ctx.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	err := p.Drain(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Drain with stalled fake=%v want DeadlineExceeded", err)
	}
	if err := p.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if h.active.Load() || h.paused.Load() {
		t.Fatalf("after Cancel active=%v paused=%v want false/false", h.active.Load(), h.paused.Load())
	}

	// Device loss event + fail-fast writer.
	h.injectLoss(0x20)
	ev := waitHeadlessEvent(t, ch, 2*devicePollInterval+500*time.Millisecond)
	if ev.Kind != EventDeviceLost || !strings.Contains(ev.Reason, "0x20") {
		t.Fatalf("event=%+v want DeviceLost with 0x20", ev)
	}
	if err := p.Write(t.Context(), headlessS16Chunk(32, 22050, 100)); !errors.Is(err, ErrDeviceLost) {
		t.Fatalf("Write after loss=%v want ErrDeviceLost", err)
	}

	// Device reset event.
	h.injectResync(44100)
	ev = waitHeadlessEvent(t, ch, 2*devicePollInterval+500*time.Millisecond)
	if ev.Kind != EventDeviceReset || ev.SampleRate != 44100 {
		t.Fatalf("event=%+v want DeviceReset 44100", ev)
	}

	// Underrun diagnostics: monitor drains live and Close flushes final.
	h.underruns.Add(3)
	deadline := time.Now().Add(monitorInterval + time.Second)
	for time.Now().Before(deadline) && p.Underruns() != 3 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := p.Underruns(); got != 3 {
		t.Fatalf("Underruns=%d want 3", got)
	}
	h.underruns.Add(2)

	if err := p.Close(); err == nil || !strings.Contains(err.Error(), "injected close failure") {
		t.Fatalf("Close=%v want injected close failure", err)
	}
	if got := p.Underruns(); got != 5 {
		t.Fatalf("post-Close Underruns=%d want 5", got)
	}
	if _, ok := <-ch; ok {
		t.Fatal("events channel still open after Close")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close=%v want nil", err)
	}
	if err := p.Open(t.Context(), headlessAPIConfig(nil)); err == nil || !strings.Contains(err.Error(), "Open after Close") {
		t.Fatalf("Open after Close=%v want rejection", err)
	}
}

func TestRealProbeSeamNoDaemon(t *testing.T) {
	p := NewAPIPlugin(headlessLogger())
	var gotCtx context.Context
	p.inner.probeFn = func(ctx context.Context) error {
		gotCtx = ctx
		return nil
	}
	if err := p.Probe(t.Context()); err != nil {
		t.Fatalf("Probe(seam)=%v want nil", err)
	}
	if gotCtx == nil {
		t.Fatal("probeFn did not receive a context")
	}
	wantErr := errors.New("injected probe failure")
	p.inner.probeFn = func(context.Context) error { return wantErr }
	if err := p.Probe(t.Context()); !errors.Is(err, wantErr) {
		t.Fatalf("Probe(seam err)=%v want %v", err, wantErr)
	}
}

func TestRealHeadlessEmptyChunkAndFormatValidation(t *testing.T) {
	h := newTestFakeHandle(480, 48000, 4)
	p := openHeadlessAPIPlugin(t, h, headlessAPIConfig(map[string]any{"format": "s16le"}))
	defer p.Close()

	if err := p.Write(t.Context(), apisink.AudioChunk{}); err != nil {
		t.Fatalf("Write(empty): %v", err)
	}
	if h.pendingBytes() != 0 || h.active.Load() {
		t.Fatalf("empty chunk armed stream: pending=%d active=%v", h.pendingBytes(), h.active.Load())
	}
	bad := apisink.AudioChunk{
		PCM:    []byte{1, 2, 3},
		Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE},
	}
	if err := p.Write(t.Context(), bad); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("Write(unaligned)=%v want ErrFormatMismatch", err)
	}
}
