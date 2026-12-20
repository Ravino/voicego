package pipewire

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	intsink "voicego/internal/sink"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

func lifecycleConfig() apisink.Config {
	return apisink.Config{
		Name: "pipewire",
		Format: types.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: types.FormatS16LE,
		},
		Extra: map[string]any{
			"rate":             48000,
			"latency_ms":       10,
			"ring_periods":     8,
			"max_chunk_frames": 65536,
			"drain_fudge_ms":   0,
			"format":           "f32le",
		},
	}
}

func openFakeAPIPlugin(t *testing.T, h pipewireHandle) *APIPlugin {
	t.Helper()
	p := NewAPIPlugin(slog.New(slog.DiscardHandler))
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
	if err := p.Open(t.Context(), lifecycleConfig()); err != nil {
		t.Fatalf("Open(fake): %v", err)
	}
	return p
}

func makeMonoChunk(frames, rate int) apisink.AudioChunk {
	pcm := make([]byte, frames*2)
	for i := 0; i < frames; i++ {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(1000))
	}
	return apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

// TestCloseUnblocksStalledWrite verifies that Close does not hang when a
// non-cancelled Write is blocked on a full ring (the writer must observe
// shutdownCh in its backpressure wait).
func TestCloseUnblocksStalledWrite(t *testing.T) {
	h := newTestFakeHandle(480, 48000, 8)
	p := openFakeAPIPlugin(t, h)

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- p.Write(context.Background(), makeMonoChunk(6000, 48000))
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && h.readSpace() < h.capBytes {
		time.Sleep(time.Millisecond)
	}
	if h.readSpace() < h.capBytes {
		t.Fatalf("writer never filled the fake ring: pending=%d cap=%d", h.readSpace(), h.capBytes)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung with a stalled Write in flight")
	}
	select {
	case err := <-writeDone:
		if !errors.Is(err, ErrSinkClosed) {
			t.Fatalf("stalled Write=%v want ErrSinkClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stalled Write did not return after Close")
	}
}

// TestLowRateChunkOverflowMatchesRealBehavior verifies the stub and real
// resamplers both reject an output-buffer overflow (input rate below the
// supported floor with a full-size chunk) instead of silently truncating.
func TestLowRateChunkOverflowMatchesRealBehavior(t *testing.T) {
	h := newTestFakeHandle(480, 48000, 8)
	p := openFakeAPIPlugin(t, h)
	err := p.Write(t.Context(), makeMonoChunk(65536, 4000))
	if !errors.Is(err, ErrSRCProcessFailed) {
		t.Fatalf("Write(4000 Hz full chunk)=%v want ErrSRCProcessFailed", err)
	}
	if cerr := p.Close(); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}
}

// TestSnapshotConcurrentWithClose exercises Snapshot racing Close under -race:
// Snapshot must not read the backend after teardown frees it.
func TestSnapshotConcurrentWithClose(t *testing.T) {
	for iter := 0; iter < 5; iter++ {
		h := newTestFakeHandle(480, 48000, 8)
		p := openFakeAPIPlugin(t, h)
		if err := p.Write(t.Context(), makeMonoChunk(480, 48000)); err != nil {
			t.Fatalf("Write: %v", err)
		}

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						_ = p.Snapshot()
					}
				}
			}()
		}
		closeErr := p.Close()
		close(stop)
		wg.Wait()
		if closeErr != nil {
			t.Fatalf("Close: %v", closeErr)
		}
		if got := p.Snapshot(); got != (WriterSnapshot{}) {
			t.Fatalf("post-Close Snapshot=%+v want zero", got)
		}
	}
}
