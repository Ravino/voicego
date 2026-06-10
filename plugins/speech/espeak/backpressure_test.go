//go:build !espeak_real

package espeak

import (
	"context"
	"runtime"
	"testing"
	"time"

	"voicego/internal/engine"
)

// TestBackpressureNoTruncation is the END-TO-END regression guard for
// the audio truncation bug: the producer (espeak's faster-than-realtime
// worker, modelled by the stub) "synthesizes" a stream FAR larger than
// the ringbuffer while the engine consumer is driven by a rate-limited
// (realtime-like) receiver. With the old drop-on-full ringbuffer only
// the first ~8 KiB survived; with backpressure the receiver MUST get the
// ENTIRE stream and the handle MUST report dropped == 0.
//
// The chain that creates backpressure: the test reads cmd.out slowly →
// the unbuffered cmd.out blocks the engine consumer → the consumer stops
// reading the handle → the small (8 KiB) bounded buffer fills → the stub
// producer blocks in push() (the mirror of voicego_rb_write_blocking).
//
// This test asserts COMPLETENESS (total bytes + dropped==0). It does NOT
// inspect chunk bytes: the engine reuses one pooled chunk buffer across
// consumer iterations and the consumer overwrites it on its next read
// concurrently with the receiver, so reading chunk.PCM contents here
// would race the consumer (a property of the production pooled-buffer
// design, out of scope to change). Byte-for-byte exactness under
// backpressure is proven race-free by TestBackpressureStubHandleByteExact
// (stub handle, default build) and TestRingbufferBackpressureCompleteness
// (C ring, espeak_real).
func TestBackpressureNoTruncation(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)

	const total = 2 * 1024 * 1024 // 2 MiB — vastly exceeds the 8 KiB ring
	stub.mu.Lock()
	stub.bytesPerSynth = total
	stub.ringCap = defaultRingbufferCap // 8 KiB fixed ring, like the real C side
	stub.chunks = 512                   // many small chunks → frequent full-ring waits
	stub.chunkInterval = 0              // producer bursts as fast as backpressure allows
	stub.postChunkEOSDur = 0
	stub.mu.Unlock()

	baseline := runtime.NumGoroutine()

	ch, err := e.Synthesize(t.Context(), engine.SynthRequest{Text: "long", Voice: "en"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	// Rate-limited receiver: receive every chunk but pause periodically
	// to simulate the sink consuming at realtime. The full stream must
	// arrive complete regardless of how slowly we read.
	got := 0
	var nextSlow int
	for chunk := range ch {
		got += len(chunk.PCM)
		if got >= nextSlow {
			nextSlow = got + 64*1024
			time.Sleep(200 * time.Microsecond)
		}
	}

	if got != total {
		t.Fatalf("received %d bytes, want %d — TRUNCATION (the bug)", got, total)
	}
	if d := stub.lastDropped.Load(); d != 0 {
		t.Fatalf("dropped=%d, want 0 — backpressure must not drop on the normal path", d)
	}

	waitForGoroutines(t, baseline+1) // +1 serializer
}

// TestBackpressureStubHandleByteExact proves byte-for-byte completeness
// of the backpressure SPSC directly at the stub handle — the
// default-build analogue of TestRingbufferBackpressureCompleteness. A
// producer goroutine pushes a continuous byte counter far larger than
// the bounded buffer while a rate-limited consumer goroutine drains;
// because the consumer owns its own dst slice (no shared pooled buffer)
// the byte verification is race-free. Asserts every byte arrives in
// order and dropped == 0.
func TestBackpressureStubHandleByteExact(t *testing.T) {
	const cap = defaultRingbufferCap
	const total = 1 * 1024 * 1024 // 1 MiB >> 8 KiB cap

	h := newStubHandle(cap)

	// Producer: push the whole stream in modest slices so the buffer
	// fills repeatedly and push() blocks on backpressure.
	go func() {
		const slice = 1500
		off := 0
		for off < total {
			end := off + slice
			if end > total {
				end = total
			}
			buf := make([]byte, end-off)
			for i := range buf {
				buf[i] = byte((off + i) & 0xff)
			}
			h.push(buf)
			off = end
		}
		h.markEOS()
	}()

	// Consumer: rate-limited drain into a private slice, verifying order.
	dst := make([]byte, 4096)
	got := 0
	for {
		n := h.read(dst)
		for i := 0; i < n; i++ {
			if dst[i] != byte((got+i)&0xff) {
				t.Fatalf("byte %d = 0x%02x want 0x%02x", got+i, dst[i], byte((got+i)&0xff))
			}
		}
		got += n
		if h.eos() && h.empty() {
			break
		}
		if n == 0 {
			time.Sleep(50 * time.Microsecond)
		}
	}

	if got != total {
		t.Fatalf("bytes out=%d want %d (TRUNCATION)", got, total)
	}
	if d := h.dropped(); d != 0 {
		t.Fatalf("dropped=%d want 0", d)
	}
}

// TestBackpressureByteCompleteness is the focused "bytes in == bytes out"
// unit assertion: with a stream >> ring cap and a slow consumer, the sum
// of bytes the consumer receives equals exactly bytesPerSynth and the
// per-handle dropped counter is 0. This pins the SPSC backpressure
// invariant independent of the byte pattern check above.
func TestBackpressureByteCompleteness(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)

	const total = 512 * 1024 // 512 KiB >> 8 KiB ring
	stub.mu.Lock()
	stub.bytesPerSynth = total
	stub.ringCap = defaultRingbufferCap
	stub.chunks = 200
	stub.chunkInterval = 0
	stub.postChunkEOSDur = 0
	stub.mu.Unlock()

	ch, err := e.Synthesize(t.Context(), engine.SynthRequest{Text: "stream", Voice: "en"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	got := 0
	for chunk := range ch {
		got += len(chunk.PCM)
		time.Sleep(50 * time.Microsecond) // slow consumer → forces the ring full
	}
	if got != total {
		t.Fatalf("bytes out=%d, bytes in=%d (must be equal)", got, total)
	}
	if d := stub.lastDropped.Load(); d != 0 {
		t.Fatalf("dropped=%d want 0", d)
	}
}

// TestBackpressureCancelBreaksOut verifies the deadlock-freedom
// guarantee: a long synth whose consumer is paused (so the producer is
// BLOCKED in push() applying backpressure) is cancelled mid-stream. The
// cancel flag (the stub mirror of voicego_rb_set_cancelled) must break
// the blocked producer out, the out chan must close within a deadline,
// and neither goroutines nor the producer must leak. Run under -race.
func TestBackpressureCancelBreaksOut(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)

	const total = 4 * 1024 * 1024 // 4 MiB — producer cannot finish before cancel
	stub.mu.Lock()
	stub.bytesPerSynth = total
	stub.ringCap = defaultRingbufferCap
	stub.chunks = 1024
	stub.chunkInterval = 0
	stub.postChunkEOSDur = 0
	stub.mu.Unlock()

	baseline := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(t.Context())
	ch, err := e.Synthesize(ctx, engine.SynthRequest{Text: "very long", Voice: "en"})
	if err != nil {
		cancel()
		t.Fatalf("Synthesize: %v", err)
	}
	prevCancel := stub.cancelCalls.Load()

	// Read a couple of chunks to ensure synthesis is genuinely in
	// flight, then STOP reading — the producer will fill the ring and
	// block in push(). Then cancel: the cancel flag must break it out.
	got := 0
	for chunk := range ch {
		got += len(chunk.PCM)
		if got >= 16*1024 {
			break
		}
	}
	// Give the producer a moment to fill the ring and block on
	// backpressure (consumer is now parked because cmd.out is unbuffered
	// and we stopped receiving). Then cancel.
	time.Sleep(5 * time.Millisecond)
	cancel()

	// The out chan must close promptly once the cancel propagates.
	deadline := time.After(2 * time.Second)
drain:
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				break drain
			}
		case <-deadline:
			t.Fatal("out chan did not close within 2s of cancel — blocked producer did not break out (DEADLOCK)")
		}
	}

	// The watchdog must have fired backend.cancel for this genuine
	// mid-synth cancel (which is what sets the cancel flag).
	cancelDeadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(cancelDeadline) {
		if stub.cancelCalls.Load() > prevCancel {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if stub.cancelCalls.Load() <= prevCancel {
		t.Fatalf("backend.cancel was not called after mid-synth cancel")
	}

	// No goroutine/producer leak: only serializer + test remain.
	waitForGoroutines(t, baseline+1)
}
