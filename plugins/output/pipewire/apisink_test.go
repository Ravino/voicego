//go:build !pipewire_real

package pipewire

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

func TestInfoBeforeOpen(t *testing.T) {
	p := NewAPIPlugin(testLogger())
	info := p.Info()
	if info.Name != "pipewire" {
		t.Errorf("Name=%q want pipewire", info.Name)
	}
	if !info.Caps.StreamConfigurable || !info.Caps.EventSource || !info.Caps.Pausable {
		t.Errorf("Caps=%+v want all true", info.Caps)
	}
	if info.Achieved != (apisink.AchievedParams{}) {
		t.Errorf("Achieved before Open=%+v want zero", info.Achieved)
	}
	if !p.SupportsStreamConfigurable() {
		t.Error("SupportsStreamConfigurable()=false want true")
	}
}

func TestOpenStubAchieved(t *testing.T) {
	p, _ := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	ach := p.Info().Achieved
	if ach.SampleRate != 48000 {
		t.Errorf("SampleRate=%d want 48000", ach.SampleRate)
	}
	if ach.PeriodFrames != 480 {
		t.Errorf("PeriodFrames=%d want 480", ach.PeriodFrames)
	}
	if ach.BufferFrames != 480*8 {
		t.Errorf("BufferFrames=%d want %d", ach.BufferFrames, 480*8)
	}
	if ach.Channels != 2 {
		t.Errorf("Channels=%d want 2", ach.Channels)
	}
	if ach.BackendResample {
		t.Error("BackendResample=true want false")
	}
}

func TestOpenHonoursCancelledContext(t *testing.T) {
	p := NewAPIPlugin(testLogger())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := p.Open(ctx, stubAPIConfig(nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(cancelled)=%v want context.Canceled", err)
	}
}

func TestOpenConfigErrors(t *testing.T) {
	p := NewAPIPlugin(testLogger())
	cfg := stubAPIConfig(map[string]any{"latency_ms": 0})
	if err := p.Open(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "latency_ms") {
		t.Fatalf("Open(bad latency)=%v want latency error", err)
	}
	// Failed Open did not arm the plugin; a valid Open still works.
	if err := p.Open(t.Context(), stubAPIConfig(nil)); err != nil {
		t.Fatalf("Open(valid after bad config): %v", err)
	}
	defer p.Close()
}

func TestOpenFormatValidation(t *testing.T) {
	cases := []struct {
		name string
		fmt  types.PCMFormat
	}{
		{"unknown-format", types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.SampleFormat(99)}},
		{"stereo", types.PCMFormat{SampleRate: 22050, Channels: 2, SampleFormat: types.FormatS16LE}},
		{"zero-rate", types.PCMFormat{SampleRate: 0, Channels: 1, SampleFormat: types.FormatS16LE}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewAPIPlugin(testLogger())
			cfg := stubAPIConfig(nil)
			cfg.Format = tc.fmt
			err := p.Open(t.Context(), cfg)
			if err == nil || !errors.Is(err, ErrFormatMismatch) {
				t.Fatalf("Open=%v want ErrFormatMismatch", err)
			}
		})
	}
}

func TestOpenTwiceAndAfterClose(t *testing.T) {
	p, _ := openStubAPIPlugin(t, stubAPIConfig(nil))
	if err := p.Open(t.Context(), stubAPIConfig(nil)); err == nil || !strings.Contains(err.Error(), "called twice") {
		t.Fatalf("second Open=%v want called twice", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Open(t.Context(), stubAPIConfig(nil)); err == nil || !strings.Contains(err.Error(), "Open after Close") {
		t.Fatalf("Open after Close=%v want rejection", err)
	}
}

func TestOperationsBeforeOpen(t *testing.T) {
	p := NewAPIPlugin(testLogger())
	ctx := context.Background()
	if err := p.Write(ctx, s16Chunk(10, 22050, 1)); err == nil {
		t.Error("Write before Open succeeded")
	}
	if err := p.Drain(ctx); err == nil {
		t.Error("Drain before Open succeeded")
	}
	if err := p.Cancel(ctx); err == nil {
		t.Error("Cancel before Open succeeded")
	}
	if err := p.Pause(ctx); err == nil {
		t.Error("Pause before Open succeeded")
	}
	if err := p.Resume(ctx); err == nil {
		t.Error("Resume before Open succeeded")
	}
}

func TestWriteEmptyChunkIsNoOp(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	sb.setPinned(true)
	if err := p.Write(t.Context(), apisink.AudioChunk{}); err != nil {
		t.Fatalf("Write(empty): %v", err)
	}
	if sb.pendingBytes() != 0 || sb.activeFlag() {
		t.Fatalf("empty chunk changed stream state: pending=%d active=%v", sb.pendingBytes(), sb.activeFlag())
	}
}

func TestWriteFormatMismatchChunk(t *testing.T) {
	p, _ := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	bad := apisink.AudioChunk{
		PCM:    []byte{1, 2, 3},
		Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE},
	}
	if err := p.Write(t.Context(), bad); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("Write(unaligned)=%v want ErrFormatMismatch", err)
	}
	badFormat := apisink.AudioChunk{
		PCM:    []byte{1, 2},
		Format: types.PCMFormat{SampleRate: 22050, Channels: 2, SampleFormat: types.FormatS16LE},
	}
	if err := p.Write(t.Context(), badFormat); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("Write(stereo)=%v want ErrFormatMismatch", err)
	}
}

func TestWriteEncodeF32LE(t *testing.T) {
	cfg := stubAPIConfig(map[string]any{"format": "f32le"})
	cfg.Format.SampleRate = 48000
	p, sb := openStubAPIPlugin(t, cfg)
	defer p.Close()
	sb.setPinned(true)

	if err := p.Write(t.Context(), s16Chunk(480, 48000, 16384)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := sb.snapshotPending()
	frameBytes := 8
	period := 480
	if len(got) != (period+480)*frameBytes {
		t.Fatalf("pending bytes=%d want %d", len(got), (period+480)*frameBytes)
	}
	// Skip the one-period prefill silence.
	body := got[period*frameBytes:]
	sample := binary.LittleEndian.Uint32(body[0:4])
	want := math.Float32bits(float32(16384) / 32768.0)
	if sample != want {
		t.Errorf("frame0 L=%08x want %08x", sample, want)
	}
	if binary.LittleEndian.Uint32(body[4:8]) != sample {
		t.Errorf("frame0 R != L: %08x vs %08x", binary.LittleEndian.Uint32(body[4:8]), sample)
	}
}

func TestWriteEncodeS16LE(t *testing.T) {
	cfg := stubAPIConfig(map[string]any{"format": "s16le"})
	cfg.Format.SampleRate = 48000
	p, sb := openStubAPIPlugin(t, cfg)
	defer p.Close()
	sb.setPinned(true)

	if err := p.Write(t.Context(), s16Chunk(480, 48000, 16384)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := sb.snapshotPending()
	frameBytes := 4
	period := 480
	if len(got) != (period+480)*frameBytes {
		t.Fatalf("pending bytes=%d want %d", len(got), (period+480)*frameBytes)
	}
	body := got[period*frameBytes:]
	if got16 := int16(binary.LittleEndian.Uint16(body[0:2])); got16 != 16384 {
		t.Errorf("frame0 L=%d want 16384", got16)
	}
	if got16 := int16(binary.LittleEndian.Uint16(body[2:4])); got16 != 16384 {
		t.Errorf("frame0 R=%d want 16384", got16)
	}
}

func TestWriteNormalizesF32LEInput(t *testing.T) {
	cfg := stubAPIConfig(map[string]any{"format": "f32le"})
	cfg.Format.SampleRate = 48000
	p, sb := openStubAPIPlugin(t, cfg)
	defer p.Close()
	sb.setPinned(true)

	if err := p.Write(t.Context(), f32Chunk(480, 48000, 0.25)); err != nil {
		t.Fatalf("Write(F32LE input): %v", err)
	}
	got := sb.snapshotPending()
	body := got[480*8:]
	v := math.Float32frombits(binary.LittleEndian.Uint32(body[0:4]))
	if math.Abs(float64(v-0.25)) > 0.001 {
		t.Errorf("encoded sample=%v want ~0.25", v)
	}
}

func TestWriteResamplesPerUtteranceRate(t *testing.T) {
	for _, format := range []string{"f32le", "s16le"} {
		t.Run(format, func(t *testing.T) {
			cfg := stubAPIConfig(map[string]any{"format": format})
			cfg.Format.SampleRate = 22050 // initial armed rate
			p, sb := openStubAPIPlugin(t, cfg)
			defer p.Close()
			sb.setPinned(true)

			// Utterance at 24 kHz -> 48 kHz device = 2x frames.
			if err := p.Write(t.Context(), s16Chunk(480, 24000, 4096)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			ec := stubConfigExtra(map[string]any{"format": format})
			got := len(sb.snapshotPending())
			period := ec.periodFrames()
			frameBytes := ec.Format.FrameBytes()
			expectBody := (period + 960) * frameBytes
			if got != expectBody {
				t.Fatalf("pending bytes=%d want %d (period=%d frameBytes=%d)", got, expectBody, period, frameBytes)
			}
		})
	}
}

func TestWriteBackpressureHonoursContext(t *testing.T) {
	cfg := stubAPIConfig(map[string]any{"format": "f32le", "ring_periods": 2, "latency_ms": 10})
	cfg.Format.SampleRate = 48000
	p, sb := openStubAPIPlugin(t, cfg)
	defer p.Close()
	sb.setPinned(true) // RT never consumes: ring fills, push loop retries.

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err := p.Write(ctx, s16Chunk(4096, 48000, 1000))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Write under full ring=%v want context.DeadlineExceeded", err)
	}
}

func TestDrainAndReuseAcrossUtterances(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	defer p.Close()
	sb.setFastTick(true)

	for i, rate := range []int{22050, 24000, 16000} {
		if err := p.Write(t.Context(), s16Chunk(200, rate, int16(1000+i))); err != nil {
			t.Fatalf("utterance %d Write(rate=%d): %v", i, rate, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := p.Drain(ctx)
		cancel()
		if err != nil {
			t.Fatalf("utterance %d Drain: %v", i, err)
		}
		if sb.pendingBytes() != 0 {
			t.Fatalf("utterance %d: pending=%d after Drain", i, sb.pendingBytes())
		}
	}
}

func TestCancelDiscardsResidualAndReuses(t *testing.T) {
	cfg := stubAPIConfig(map[string]any{"format": "s16le"})
	cfg.Format.SampleRate = 48000
	p, sb := openStubAPIPlugin(t, cfg)
	defer p.Close()

	if err := p.Write(t.Context(), s16Chunk(960, 48000, 5000)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && sb.pendingBytes() != 0 {
		time.Sleep(2 * time.Millisecond)
	}
	if sb.pendingBytes() != 0 {
		t.Fatalf("pending=%d after Cancel discard, want 0", sb.pendingBytes())
	}
	if sb.idleDiscardCount() == 0 {
		t.Fatal("expected RT read-side discard on active==0")
	}
	// Next utterance starts cleanly.
	if err := p.Write(t.Context(), s16Chunk(100, 48000, 100)); err != nil {
		t.Fatalf("Write after Cancel: %v", err)
	}
	if err := p.Cancel(t.Context()); err != nil {
		t.Fatalf("second Cancel: %v", err)
	}
	// Cancel on idle is a no-op.
	if err := p.Cancel(t.Context()); err != nil {
		t.Fatalf("idle Cancel: %v", err)
	}
}

func TestCloseIdempotentAndPostCloseErrors(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	sb.setUnderruns(4)
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got := p.Underruns(); got != 4 {
		t.Errorf("post-Close Underruns=%d want 4", got)
	}
	if _, ok := <-p.Events(); ok {
		t.Error("events channel still open after Close")
	}
	for name, err := range map[string]error{
		"Write":  p.Write(context.Background(), s16Chunk(10, 22050, 1)),
		"Drain":  p.Drain(context.Background()),
		"Cancel": p.Cancel(context.Background()),
		"Pause":  p.Pause(context.Background()),
		"Resume": p.Resume(context.Background()),
	} {
		if !errors.Is(err, ErrSinkClosed) {
			t.Errorf("%s after Close=%v want ErrSinkClosed", name, err)
		}
	}
}

func TestConcurrentCloseWaitsForTeardown(t *testing.T) {
	p, sb := openStubAPIPlugin(t, stubAPIConfig(nil))
	closeErr := errors.New("injected close failure")
	sb.setCloseErr(closeErr)

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = p.Close()
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent Close hung")
	}
	// Exactly one caller observes the backend close error; others get nil
	// after waiting for teardown.
	sawErr := 0
	for _, err := range errs {
		if err != nil {
			sawErr++
			if !errors.Is(err, closeErr) {
				t.Errorf("Close err=%v want injected close error", err)
			}
		}
	}
	if sawErr != 1 {
		t.Errorf("Close error observed %d times, want 1 (errs=%v)", sawErr, errs)
	}
	if _, ok := <-p.Events(); ok {
		t.Error("events channel open after concurrent Close")
	}
}

func TestProbeStubReturnsUnavailable(t *testing.T) {
	p := NewAPIPlugin(testLogger())
	err := p.Probe(t.Context())
	if !errors.Is(err, apisink.ErrUnavailable) {
		t.Fatalf("Probe(stub)=%v want ErrUnavailable", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Probe(cancelled)=%v want context.Canceled", err)
	}
}

func TestProbeSeam(t *testing.T) {
	p := NewAPIPlugin(testLogger())
	var gotCtx context.Context
	p.inner.probeFn = func(ctx context.Context) error {
		gotCtx = ctx
		return nil
	}
	if err := p.Probe(t.Context()); err != nil {
		t.Fatalf("Probe(seam nil): %v", err)
	}
	if gotCtx == nil {
		t.Fatal("probeFn did not receive a context")
	}
	wantErr := errors.New("probe failed")
	p.inner.probeFn = func(context.Context) error { return wantErr }
	if err := p.Probe(t.Context()); !errors.Is(err, wantErr) {
		t.Fatalf("Probe(seam err)=%v want %v", err, wantErr)
	}
	var nilP *APIPlugin
	if err := nilP.Probe(t.Context()); err == nil {
		t.Fatal("nil plugin Probe succeeded")
	}
}
