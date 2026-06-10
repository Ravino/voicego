//go:build !jack_real

package jack2

import (
	"io"
	"log/slog"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// BenchmarkJackWriteToRingbuffer measures the full Sink.Write path:
// cmd pool acquire → cmdCh send → writer goroutine recv → serveWrite
// (SRC + interleave + ringbuffer push) → cmd.done signal → caller
// recv → cmd pool release. Reports allocs/op to catch hot-path
// regressions.
//
// HONEST CAVEAT: the stub's simulated RT thread holds the same Go
// mutex the writer's writeStereo path locks, so this bench is
// rate-limited to roughly "writes per drainer tick" (~21 ms per
// 1024-stereo-frame tick). The ns/op number reflects that scheduling
// artifact, NOT the real writer compute cost. For the latter see
// BenchmarkJackWriterHotPath. We use a fixed N below (ignoring the
// dynamic b.Loop adapter) so the bench finishes in reasonable wall
// time even on the rate-limited path.
func BenchmarkJackWriteToRingbuffer(b *testing.B) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewPlugin(logger)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ringbuffer_periods": 64,
		"max_chunk_frames":   8192,
	}}
	s, _, err := p.Open(b.Context(), cfg, sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	stub := s.(*jack2Sink).w.handle.(*stubBackend)
	stub.mu.Lock()
	stub.ring = make([]byte, 8<<20)
	stub.ringCap = len(stub.ring)
	stub.pending = 0
	stub.head, stub.tail = 0, 0
	stub.mu.Unlock()

	pcm := makeSilenceS16(22) // 1 ms @ 22050
	chunk := engine.AudioChunk{PCM: pcm}
	ctx := b.Context()

	// Warm the pools.
	if err := s.Write(ctx, chunk); err != nil {
		b.Fatalf("warmup Write: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Write(ctx, chunk); err != nil {
			b.Fatalf("Write: %v", err)
		}
	}
}

// BenchmarkJackWriterHotPath measures the writer's SRC + mono→stereo
// fan-out + ringbuffer push WITHOUT the goroutine handoff (cmd pool,
// chan send, chan recv). This isolates the per-utterance compute cost
// that scales with frames, vs the fixed handoff cost in
// BenchmarkJackWriteToRingbuffer.
//
// Steady-state target: 0 allocs/op; latency dominated by SRC.
func BenchmarkJackWriterHotPath(b *testing.B) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewPlugin(logger)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ringbuffer_periods": 64,
		"max_chunk_frames":   8192,
	}}
	s, _, err := p.Open(b.Context(), cfg, sink.PCMFormat{
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })

	w := s.(*jack2Sink).w
	stub := w.handle.(*stubBackend)
	// Huge ring + pinned drainer so writeStereo never blocks; we keep
	// resetting head/tail manually each iteration to avoid the buffer
	// growing without bound during the bench.
	stub.mu.Lock()
	stub.ring = make([]byte, 8<<20)
	stub.ringCap = len(stub.ring)
	stub.pending = 0
	stub.pinned = true
	stub.mu.Unlock()

	pcm := makeSilenceS16(220) // 10 ms @ 22050
	ctx := b.Context()

	// Warm.
	if err := w.serveWrite(ctx, pcm); err != nil {
		b.Fatalf("warmup: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// Reset the ringbuffer between iterations so we don't run out
		// of space (drainer is pinned).
		stub.mu.Lock()
		stub.pending = 0
		stub.head, stub.tail = 0, 0
		stub.mu.Unlock()
		if err := w.serveWrite(ctx, pcm); err != nil {
			b.Fatalf("serveWrite: %v", err)
		}
	}
}

// BenchmarkJackProcessCallback is a TODO under the stub build: the
// pure-C process callback only exists under `-tags jack_real`. The
// brief permits Skip + TODO when the harness is not feasible without
// real linking; we take that out under the default build.
//
// Once Phase 2C / a future engineer wires the real harness, this
// bench will C-call voicego_jack_process directly with a prefilled
// ringbuffer and measure the per-period RT cost (target ≤ 10 µs).
// The brief sketches one approach; another is to instrument the
// callback with clock_gettime + emit a counter (see DESIGN_PHASE2 §8.3).
func BenchmarkJackProcessCallback(b *testing.B) {
	b.Skip("BenchmarkJackProcessCallback requires -tags jack_real for the libjack process callback; see TODO in bench_test.go")
}
