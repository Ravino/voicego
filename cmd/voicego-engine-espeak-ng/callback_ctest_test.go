//go:build espeak_ng_real && voicego_ctest

package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestC_CallbackZeroSamplesIsNotEOS pins the speak_lib.h contract (CGT-1):
// a non-NULL wav with numsamples == 0 is an event-only block, NOT end of
// synthesis; it must emit marks and leave eos unset.
func TestC_CallbackZeroSamplesIsNotEOS(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	for _, n := range []int{0, -1} {
		rc := rb.callback(true, n, "m1", 42, true)
		if rc != 0 {
			t.Fatalf("numsamples=%d: callback returned %d, want 0", n, rc)
		}
		if rb.eos() {
			t.Fatalf("numsamples=%d: callback set eos; zero/negative samples must not signal completion", n)
		}
		name, pos, ok := rb.popMark()
		if !ok || name != "m1" || pos != 42 {
			t.Fatalf("numsamples=%d: mark=(%q,%d,%v), want (m1,42,true)", n, name, pos, ok)
		}
		if !rb.empty() {
			t.Fatalf("numsamples=%d: ring not empty after event-only callback", n)
		}
	}
}

// TestC_CallbackNullWavSetsEOS pins the completion contract: wav == NULL sets
// eos (and still drains any marks carried on the final event list).
func TestC_CallbackNullWavSetsEOS(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	if rb.eos() {
		t.Fatal("eos set before any callback")
	}
	if rc := rb.callback(false, 0, "last", 77, true); rc != 0 {
		t.Fatalf("callback returned %d, want 0", rc)
	}
	if !rb.eos() {
		t.Fatal("wav==NULL did not set eos")
	}
	name, pos, ok := rb.popMark()
	if !ok || name != "last" || pos != 77 {
		t.Fatalf("final-callback mark=(%q,%d,%v), want (last,77,true)", name, pos, ok)
	}
	// events==NULL must be a harmless no-op (cannot locate ctx).
	if rc := rb.callbackNullEvents(); rc != 0 {
		t.Fatalf("callback(events==NULL) returned %d, want 0", rc)
	}
}

// TestC_CallbackNormalPCMWrites verifies a normal PCM block is copied into the
// ringbuffer and does NOT set eos.
func TestC_CallbackNormalPCMWrites(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	if rc := rb.callback(true, 8, "", 0, false); rc != 0 {
		t.Fatalf("callback returned %d, want 0", rc)
	}
	if rb.eos() {
		t.Fatal("normal PCM callback set eos")
	}
	dst := make([]byte, 32)
	if n := rb.read(dst); n != 16 {
		t.Fatalf("read %d bytes, want 16", n)
	}
	if !rb.empty() {
		t.Fatal("ring not empty after draining callback PCM")
	}
	// Completion after PCM sets eos.
	_ = rb.callback(false, 0, "", 0, false)
	if !rb.eos() {
		t.Fatal("completion callback did not set eos")
	}
}

// TestC_CallbackCancelledOnlyPath pins the PRODUCTION cancel path: realBackend's
// cancel() raises only the ringbuffer `cancelled` flag (never cancel_sidecar).
// With only that flag set the callback must NOT abort via return 1; instead the
// blocking write drops the chunk and returns promptly, and eos stays unset until
// wav == NULL (the synth completes cooperatively).
func TestC_CallbackCancelledOnlyPath(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	rb.setCancelled()
	if !rb.cancelled() {
		t.Fatal("cancelled flag not observable")
	}
	if rb.cancelSidecar() {
		t.Fatal("cancel_sidecar set; production path must only raise cancelled")
	}
	if rc := rb.callback(true, 8, "", 0, false); rc != 0 {
		t.Fatalf("cancelled-only callback returned %d, want 0 (cooperative cancel, no abort)", rc)
	}
	if !rb.empty() {
		t.Fatal("cancelled callback wrote PCM into the ring")
	}
	if rb.dropped() == 0 {
		t.Fatal("cancelled write_blocking dropped=0, want >0")
	}
	if rb.eos() {
		t.Fatal("cancelled-only callback set eos before wav==NULL")
	}
	_ = rb.callback(false, 0, "", 0, false)
	if !rb.eos() {
		t.Fatal("completion callback after cooperative cancel did not set eos")
	}
}

// TestC_CallbackCancelSidecarAbortSetsEOS verifies the cooperative sidecar
// branch returns 1 (abort synthesis) and marks eos.
func TestC_CallbackCancelSidecarAbortSetsEOS(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	rb.setCancelSidecar()
	if rc := rb.callback(true, 8, "", 0, false); rc != 1 {
		t.Fatalf("sidecar-cancelled callback returned %d, want 1 (abort)", rc)
	}
	if !rb.eos() {
		t.Fatal("abort return 1 did not set eos")
	}
	if !rb.empty() {
		t.Fatal("aborted callback wrote PCM into the ring")
	}
}

// TestC_NonOKSynthStatusSetsEOSAndWakesConsumer pins the S1 fix: a synchronous
// native synth call that returns a non-OK status without invoking the callback
// must still mark the ringbuffer complete (cancelled + eos), so a consumer
// parked on (eos && empty) wakes promptly instead of waiting for the wedge
// timer. An OK status must leave eos untouched (the callback owns completion).
func TestC_NonOKSynthStatusSetsEOSAndWakesConsumer(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()
	h := &realHandle{ctx: rb.ctx}

	h.finishSynthStatus(0) // ENS_OK
	if rb.eos() {
		t.Fatal("finishSynthStatus(OK) set eos; callback must own completion on the OK path")
	}

	woke := make(chan struct{})
	go func() {
		deadline := time.After(2 * time.Second)
		for {
			if rb.eos() && rb.empty() {
				close(woke)
				return
			}
			select {
			case <-deadline:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()

	start := time.Now()
	h.finishSynthStatus(1) // non-OK status without a callback
	select {
	case <-woke:
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("consumer woke only after %s; want prompt wake", elapsed)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("consumer parked on (eos && empty) did not wake after non-OK synth status")
	}
	if !rb.eos() {
		t.Fatal("non-OK synth status did not set eos")
	}
	if !rb.cancelled() {
		t.Fatal("non-OK synth status did not set cancelled")
	}
	if !rb.empty() {
		t.Fatal("ring not empty after non-OK synth status")
	}
}

// TestC_SetEOSWakesConsumer pins voicego_rb_set_eos: the submit-error path in
// backend_real.go needs a way to set eos without any callback having run.
func TestC_SetEOSWakesConsumer(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	if rb.eos() {
		t.Fatal("eos set on fresh ctx")
	}
	rb.setEOS()
	if !rb.eos() {
		t.Fatal("voicego_rb_set_eos did not set eos")
	}
	if !rb.empty() {
		t.Fatal("fresh ring not empty")
	}
}

// TestC_RealHandleStatusErrMapsNonOK pins the Go-side status propagation used by
// consume(): ENS_OK maps to nil, any non-OK native synth status wraps
// ErrEspeakSynth. statusDone exposes the synthDone channel the consumer waits on.
func TestC_RealHandleStatusErrMapsNonOK(t *testing.T) {
	done := make(chan struct{})
	h := &realHandle{synthDone: done}
	h.status.Store(0)
	if err := h.statusErr(); err != nil {
		t.Fatalf("statusErr(ENS_OK) = %v, want nil", err)
	}
	if h.statusDone() != done {
		t.Fatal("statusDone did not return the synthDone channel")
	}
	h.status.Store(1)
	if err := h.statusErr(); !errors.Is(err, ErrEspeakSynth) {
		t.Fatalf("statusErr(non-OK) = %v, want ErrEspeakSynth", err)
	}
}

// TestC_RingbufferBackpressureCompleteness drives the C ringbuffer's blocking
// write/read primitives directly (no libespeak-ng synthesis): a producer
// writing far more than the ring via write_blocking while a rate-limited
// consumer drains must transfer every byte in order with dropped == 0.
func TestC_RingbufferBackpressureCompleteness(t *testing.T) {
	const cap = 8 * 1024
	const total = 1 * 1024 * 1024

	rb := ctNewRB(cap)
	defer rb.free()

	src := make([]byte, total)
	for i := range src {
		src[i] = byte(i & 0xff)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		const slice = 1500
		for off := 0; off < total; off += slice {
			end := off + slice
			if end > total {
				end = total
			}
			if n := rb.writeBlocking(src[off:end]); n != end-off {
				t.Errorf("write_blocking wrote %d, want %d", n, end-off)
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
					t.Fatalf("byte %d = 0x%02x, want 0x%02x", got+i, dst[i], byte((got+i)&0xff))
				}
			}
			got += n
		}
		if got >= total && rb.empty() {
			break
		}
		if n == 0 {
			time.Sleep(50 * time.Microsecond)
		}
	}
	wg.Wait()

	if got != total {
		t.Fatalf("bytes out=%d, want %d (truncation)", got, total)
	}
	if d := rb.dropped(); d != 0 {
		t.Fatalf("dropped=%d, want 0", d)
	}
}

// TestC_RingbufferCancelBreaksBlockedWriter proves the cancel flag breaks a
// producer parked in write_blocking, and accounts for the remainder in
// `dropped`.
func TestC_RingbufferCancelBreaksBlockedWriter(t *testing.T) {
	const cap = 8 * 1024
	const total = 64 * 1024

	rb := ctNewRB(cap)
	defer rb.free()

	src := make([]byte, total)
	done := make(chan int, 1)
	go func() { done <- rb.writeBlocking(src) }()

	time.Sleep(5 * time.Millisecond)
	rb.setCancelled()

	select {
	case n := <-done:
		if n >= total {
			t.Fatalf("write_blocking wrote all %d bytes despite cancel + no drain", n)
		}
		d := rb.dropped()
		if d == 0 {
			t.Fatal("cancelled write: dropped=0, want >0")
		}
		if uint64(n)+d != total {
			t.Fatalf("written(%d)+dropped(%d) != total(%d)", n, d, total)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("write_blocking did not return within 2s of cancel")
	}
}

// TestC_CallbackMarkQueueOverflowFIFO pins the bounded SPSC mark queue
// (VOICEGO_MARK_QUEUE_CAP=64): once full, extra marks are dropped (counted in
// marks_dropped) while the first 64 stay FIFO; after draining, new marks work.
func TestC_CallbackMarkQueueOverflowFIFO(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	const total = 70
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("m%02d", i)
		if rc := rb.callback(true, 0, name, i*10, true); rc != 0 {
			t.Fatalf("mark %d callback returned %d, want 0", i, rc)
		}
		if rb.eos() {
			t.Fatalf("mark %d event-only callback set eos", i)
		}
	}
	if got := rb.marksDropped(); got != total-64 {
		t.Fatalf("marksDropped=%d, want %d", got, total-64)
	}
	for i := 0; i < 64; i++ {
		name, pos, ok := rb.popMark()
		want := fmt.Sprintf("m%02d", i)
		if !ok || name != want || pos != i*10 {
			t.Fatalf("pop %d=(%q,%d,%v), want (%q,%d,true)", i, name, pos, ok, want, i*10)
		}
	}
	if name, pos, ok := rb.popMark(); ok {
		t.Fatalf("unexpected extra mark (%q,%d) after draining 64", name, pos)
	}
	if got := rb.marksDropped(); got != total-64 {
		t.Fatalf("marksDropped changed to %d after pops", got)
	}
	// After draining, the queue accepts new marks again.
	if rc := rb.callback(true, 0, "after", 999, true); rc != 0 {
		t.Fatalf("post-drain callback returned %d", rc)
	}
	if name, pos, ok := rb.popMark(); !ok || name != "after" || pos != 999 {
		t.Fatalf("post-drain mark=(%q,%d,%v), want (after,999,true)", name, pos, ok)
	}
}

// TestC_CallbackMarkNameTruncation pins VOICEGO_MARK_NAME_MAX-1 truncation of
// overlong mark names (the struct field is fixed 64 bytes).
func TestC_CallbackMarkNameTruncation(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	long := strings.Repeat("x", 100)
	if rc := rb.callback(true, 0, long, 7, true); rc != 0 {
		t.Fatalf("callback returned %d", rc)
	}
	name, pos, ok := rb.popMark()
	if !ok || pos != 7 {
		t.Fatalf("popMark=(%q,%d,%v), want ok/pos 7", name, pos, ok)
	}
	if len(name) != 63 || name != strings.Repeat("x", 63) {
		t.Fatalf("mark name len=%d, want truncated 63", len(name))
	}
	if got := rb.marksDropped(); got != 0 {
		t.Fatalf("marksDropped=%d, want 0", got)
	}
}

// TestC_PushMarkDirectFIFO covers the direct push helper's FIFO ordering.
func TestC_PushMarkDirectFIFO(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	rb.pushMark("a", 1)
	rb.pushMark("b", 2)
	for i, want := range []struct {
		name string
		pos  int
	}{{"a", 1}, {"b", 2}} {
		name, pos, ok := rb.popMark()
		if !ok || name != want.name || pos != want.pos {
			t.Fatalf("pop %d=(%q,%d,%v), want (%q,%d,true)", i, name, pos, ok, want.name, want.pos)
		}
	}
}
