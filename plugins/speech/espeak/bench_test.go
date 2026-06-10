//go:build !espeak_real

package espeak

import (
	"io"
	"log/slog"
	"testing"

	"voicego/internal/engine"
)

// BenchmarkEspeakFirstChunk measures the time from Synthesize() to
// the first AudioChunk reaching the caller. Target per
// DESIGN_PHASE2.md §8.3: ≤ 5 ms/op after warm cache, 0 allocs/op
// steady-state once the chunk-buffer pool is warm.
//
// The stub's producer emits the first chunk almost immediately
// (single-millisecond chunkInterval at idx 0). The bench therefore
// measures the engine's plugin overhead: cmdCh send, serializer
// critical section (voice cache, setVoice, setParams, synth),
// handle handoff, consumer wakeup, first ringbuffer read, channel
// send back to caller.
func BenchmarkEspeakFirstChunk(b *testing.B) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	processEngineGuard.Store(false)
	eng, err := New(engine.EngineConfig{Name: engineName}, logger)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	e := eng.(*engineImpl)
	if err := e.Init(b.Context()); err != nil {
		b.Fatalf("Init: %v", err)
	}
	b.Cleanup(func() { _ = e.Close() })

	stub := e.backend.(*stubBackend)
	stub.mu.Lock()
	// Front-load all bytes into one chunk so the first read returns
	// fast. Smaller PCM means smaller producer cost — we are
	// measuring engine overhead, not stub work.
	stub.chunks = 1
	stub.bytesPerSynth = 512
	stub.chunkInterval = 0
	stub.postChunkEOSDur = 0
	stub.mu.Unlock()

	req := engine.SynthRequest{Text: "x", Voice: "en"}
	ctx := b.Context()

	// Warm pools.
	if ch, err := e.Synthesize(ctx, req); err != nil {
		b.Fatalf("warmup: %v", err)
	} else {
		for chunk := range ch {
			_ = chunk
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ch, err := e.Synthesize(ctx, req)
		if err != nil {
			b.Fatalf("Synthesize: %v", err)
		}
		first, ok := <-ch
		if !ok {
			b.Fatal("chan closed before first chunk")
		}
		_ = first
		// Drain remaining so the next iteration's serializer mu
		// is free.
		for chunk := range ch {
			_ = chunk
		}
	}
}
