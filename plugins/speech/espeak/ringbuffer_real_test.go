//go:build espeak_real

package espeak

import (
	"sync"
	"testing"
	"time"
)

// TestRingbufferBackpressureCompleteness drives the C SPSC ringbuffer's
// backpressure primitives DIRECTLY (no libespeak synthesis): a producer
// goroutine writes a stream far larger than the ring via
// voicego_rb_write_blocking while a rate-limited consumer goroutine
// drains via voicego_rb_read. The consumer MUST receive every byte in
// order and the dropped counter MUST stay 0 — the C-level proof that
// backpressure never truncates.
//
// This is the lower-level companion to the stub TestBackpressure* tests:
// it exercises the exact C functions espeak's worker thread calls,
// including the nanosleep/sched_yield wait loop and the head/tail
// acquire/release pairing.
func TestRingbufferBackpressureCompleteness(t *testing.T) {
	const cap = 8 * 1024
	const total = 1 * 1024 * 1024 // 1 MiB >> 8 KiB ring

	rb := newRBTestCtx(cap)
	defer rb.free()

	src := make([]byte, total)
	for i := range src {
		src[i] = byte(i & 0xff)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Write in modest slices so the ring fills repeatedly and the
		// blocking path's wait loop is genuinely exercised.
		const slice = 1500
		for off := 0; off < total; off += slice {
			end := off + slice
			if end > total {
				end = total
			}
			if n := rb.writeBlocking(src[off:end]); n != end-off {
				t.Errorf("write_blocking wrote %d want %d", n, end-off)
				return
			}
		}
	}()

	dst := make([]byte, 4096)
	got := 0
	for {
		n := rb.read(dst)
		if n > 0 {
			for i := 0; i < n; i++ {
				if dst[i] != byte((got+i)&0xff) {
					t.Fatalf("byte %d = 0x%02x want 0x%02x", got+i, dst[i], byte((got+i)&0xff))
				}
			}
			got += n
		}
		if got >= total && rb.empty() {
			break
		}
		if n == 0 {
			time.Sleep(50 * time.Microsecond) // realtime-ish pacing
		}
	}
	wg.Wait()

	if got != total {
		t.Fatalf("bytes out=%d want %d (TRUNCATION)", got, total)
	}
	if d := rb.dropped(); d != 0 {
		t.Fatalf("dropped=%d want 0", d)
	}
}

// TestRingbufferCancelBreaksBlockedWriter proves the cancel flag breaks
// a producer blocked in voicego_rb_write_blocking out promptly: fill the
// ring, never drain, set cancelled, and assert the blocking write
// returns within a deadline writing fewer than n bytes and counting the
// remainder as dropped.
func TestRingbufferCancelBreaksBlockedWriter(t *testing.T) {
	const cap = 8 * 1024
	const total = 64 * 1024 // far larger than the ring; consumer never drains

	rb := newRBTestCtx(cap)
	defer rb.free()

	src := make([]byte, total)
	done := make(chan int, 1)
	go func() {
		done <- rb.writeBlocking(src)
	}()

	// The writer fills the ring (cap bytes) then blocks. Give it a beat
	// to park in the wait loop, then cancel.
	time.Sleep(5 * time.Millisecond)
	rb.setCancelled()

	select {
	case n := <-done:
		if n >= total {
			t.Fatalf("write_blocking wrote everything (%d) despite cancel + no drain", n)
		}
		d := rb.dropped()
		if d == 0 {
			t.Fatalf("cancelled write: dropped=0, want >0 (abandoned bytes uncounted)")
		}
		if uint64(n)+d != total {
			t.Fatalf("written(%d)+dropped(%d) != total(%d)", n, d, total)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("write_blocking did not return within 2s of cancel — DEADLOCK")
	}
}
