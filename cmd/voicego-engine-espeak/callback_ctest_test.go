//go:build espeak_real && voicego_ctest

package main

import (
	"errors"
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

// TestC_CallbackNullWavSetsEOS pins the completion contract.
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
	if rc := rb.callbackNullEvents(); rc != 0 {
		t.Fatalf("callback(events==NULL) returned %d, want 0", rc)
	}
}

// TestC_CallbackNormalPCMWrites verifies a normal PCM block is copied and does
// NOT set eos.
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
	_ = rb.callback(false, 0, "", 0, false)
	if !rb.eos() {
		t.Fatal("completion callback did not set eos")
	}
}

// TestC_CallbackCancelAbortSetsEOS pins CGT-5: every abort return (1) from the
// classic callback sets eos, so a consumer parked on (eos && empty) exits even
// if libespeak never delivers a final wav == NULL callback.
func TestC_CallbackCancelAbortSetsEOS(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()

	rb.setCancelled()
	if !rb.cancelled() {
		t.Fatal("cancelled flag not observable")
	}
	if rc := rb.callback(true, 8, "", 0, false); rc != 1 {
		t.Fatalf("cancelled callback returned %d, want 1 (abort)", rc)
	}
	if !rb.eos() {
		t.Fatal("abort return 1 did not set eos (CGT-5)")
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

	h.finishSynthStatus(0) // EE_OK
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

// TestC_SetEOS pins voicego_espeakc_set_eos, used by the Go cancel path to
// complete the consumer stream independently of a trailing callback.
func TestC_SetEOS(t *testing.T) {
	rb := ctNewRB(1024)
	defer rb.free()
	if rb.eos() {
		t.Fatal("eos set on fresh ctx")
	}
	rb.setEOS()
	if !rb.eos() {
		t.Fatal("voicego_espeakc_set_eos did not set eos")
	}
}

// TestMapEspeakErrorOpClass pins CGT-7: EE_INTERNAL_ERROR maps to
// ErrVoiceNotFound only for voice-set operations; synth failures stay
// ErrEspeakSynth.
func TestMapEspeakErrorOpClass(t *testing.T) {
	if err := mapEspeakError(0, "op", false); err != nil {
		t.Fatalf("EE_OK: err=%v, want nil", err)
	}
	if err := mapEspeakError(-1, "espeak_SetVoiceByName(x)", true); !errors.Is(err, ErrVoiceNotFound) {
		t.Fatalf("voice-set EE_INTERNAL_ERROR err=%v, want ErrVoiceNotFound", err)
	}
	if err := mapEspeakError(-1, "espeak_Synth", false); !errors.Is(err, ErrEspeakSynth) {
		t.Fatalf("synth EE_INTERNAL_ERROR err=%v, want ErrEspeakSynth", err)
	}
	if errors.Is(mapEspeakError(-1, "espeak_Synth", false), ErrVoiceNotFound) {
		t.Fatal("synth EE_INTERNAL_ERROR misclassified as ErrVoiceNotFound (CGT-7)")
	}
}

// TestC_RealHandleStatusErrMapsNonOK pins the Go-side status propagation used by
// consume(): EE_OK maps to nil, any non-OK native synth status wraps
// ErrEspeakSynth. statusDone exposes the synthDone channel the consumer waits on.
func TestC_RealHandleStatusErrMapsNonOK(t *testing.T) {
	done := make(chan struct{})
	h := &realHandle{synthDone: done}
	h.status.Store(0)
	if err := h.statusErr(); err != nil {
		t.Fatalf("statusErr(EE_OK) = %v, want nil", err)
	}
	if h.statusDone() != done {
		t.Fatal("statusDone did not return the synthDone channel")
	}
	h.status.Store(1)
	if err := h.statusErr(); !errors.Is(err, ErrEspeakSynth) {
		t.Fatalf("statusErr(non-OK) = %v, want ErrEspeakSynth", err)
	}
}

// TestC_RingbufferBackpressureCompleteness drives the C ringbuffer primitives
// directly (no libespeak synthesis).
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
// producer parked in write_blocking and accounts for the abandoned bytes.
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
