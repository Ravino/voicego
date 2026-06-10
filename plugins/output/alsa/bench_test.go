//go:build !alsa_real

package alsa

import (
	"io"
	"log/slog"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// BenchmarkAlsaWriteLatency measures one Sink.Write call against the
// stub backend. Target per DESIGN_PHASE2.md §8.3:
//   - ≤ 100 µs/op
//   - 0 allocs/op steady-state (cmd/done pools warm).
//
// The stub's writeFrames is in-memory and lock-light, so this measures
// the writer goroutine handoff path (cmd pool acquire, chan send, chan
// recv, cmd pool release) — i.e. the fixed cost the sink imposes per
// Write regardless of backend speed.
func BenchmarkAlsaWriteLatency(b *testing.B) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewPlugin(logger)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("bench")}
	s, ach, err := p.Open(b.Context(), cfg, sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	// Flip the stub into passthrough mode so the bench measures the
	// writer goroutine handoff cost, not the simulated playback clock.
	as := s.(*alsaSink)
	stub := as.w.handle.(*stubBackend)
	stub.mu.Lock()
	stub.passthrough = true
	stub.mu.Unlock()

	pcm := make([]byte, ach.PeriodFrames*2)
	chunk := engine.AudioChunk{PCM: pcm}
	ctx := b.Context()

	// Warm the pool so steady-state allocs/op = 0.
	if err := s.Write(ctx, chunk); err != nil {
		b.Fatalf("warmup Write: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := s.Write(ctx, chunk); err != nil {
			b.Fatalf("Write: %v", err)
		}
	}
}
