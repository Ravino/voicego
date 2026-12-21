//go:build !pipewire_real

package pipewire

import (
	"context"
	"testing"
	"time"

	"voicego/internal/engine"
	intsink "voicego/internal/sink"
)

func newStubForTest(t *testing.T, ec extraConfig, inputRate int) (*stubBackend, resampler) {
	t.Helper()
	h, r, err := defaultOpenBackend(context.Background(), ec, intsink.PCMFormat{
		SampleRate: inputRate, Channels: 1, SampleFormat: engine.FormatS16LE,
	}, testLogger())
	if err != nil {
		t.Fatalf("defaultOpenBackend: %v", err)
	}
	sb, ok := h.(*stubBackend)
	if !ok {
		t.Fatalf("handle is %T not *stubBackend", h)
	}
	t.Cleanup(func() {
		r.close()
		_ = sb.close()
	})
	return sb, r
}

func TestStubProbeUnavailable(t *testing.T) {
	if err := probeBackend(context.Background()); err == nil {
		t.Fatal("stub probeBackend returned nil")
	}
}

func TestStubRingBackpressureAndClose(t *testing.T) {
	ec := stubConfigExtra(map[string]any{"format": "s16le", "ring_periods": 2, "latency_ms": 10})
	sb, _ := newStubForTest(t, ec, 48000)
	capBytes := ec.ringBytes()
	if sb.writeSpace() != capBytes {
		t.Fatalf("writeSpace=%d want %d", sb.writeSpace(), capBytes)
	}
	a := make([]byte, capBytes-8)
	for i := range a {
		a[i] = byte(i)
	}
	if n := sb.writePCM(a); n != len(a) {
		t.Fatalf("write a=%d want %d", n, len(a))
	}
	if n := sb.writePCM(make([]byte, 8)); n != 8 {
		t.Fatalf("write in free 8 bytes accepted %d want 8", n)
	}
	if n := sb.writePCM([]byte{1, 2, 3, 4}); n != 0 {
		t.Fatalf("write into full ring accepted %d", n)
	}
	if sb.readSpace() != capBytes {
		t.Fatalf("readSpace=%d want %d", sb.readSpace(), capBytes)
	}
	if err := sb.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := sb.close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if n := sb.writePCM([]byte{9, 9, 9, 9}); n != 0 {
		t.Fatalf("write after close accepted %d", n)
	}
}

func TestStubStartStreamPrefillsAndActivates(t *testing.T) {
	ec := stubConfigExtra(map[string]any{"format": "s16le", "latency_ms": 10, "ring_periods": 4})
	sb, _ := newStubForTest(t, ec, 48000)
	sb.setPinned(true)
	if n := sb.startStream(ec.periodFrames()); n != ec.periodFrames() {
		t.Fatalf("startStream=%d want %d", n, ec.periodFrames())
	}
	if !sb.activeFlag() {
		t.Fatal("startStream did not activate the stream")
	}
	if got := sb.pendingBytes(); got != ec.periodFrames()*ec.Format.FrameBytes() {
		t.Fatalf("pending after startStream=%d want %d", got, ec.periodFrames()*ec.Format.FrameBytes())
	}
}

func TestStubSimRTGates(t *testing.T) {
	ec := stubConfigExtra(map[string]any{"format": "s16le", "latency_ms": 10, "ring_periods": 4})
	sb, _ := newStubForTest(t, ec, 48000)
	sb.setPinned(true)

	if n := sb.prefillSilence(ec.periodFrames()); n != ec.periodFrames() {
		t.Fatalf("prefill=%d want %d", n, ec.periodFrames())
	}
	pending := sb.pendingBytes()
	sb.setActive(true)
	sb.setPaused(true)
	sb.setPinned(false)
	sb.setFastTick(true)
	time.Sleep(20 * time.Millisecond)
	if got := sb.pendingBytes(); got != pending {
		t.Fatalf("paused simRT consumed ring: pending=%d want %d", got, pending)
	}
	if got := sb.readUnderruns(); got != 0 {
		t.Fatalf("paused simRT underruns=%d want 0", got)
	}

	// Resume with an empty ring while active => short reads count underruns.
	sb.setPaused(false)
	time.Sleep(20 * time.Millisecond)
	sb.setActive(false)
	if got := sb.readUnderruns(); got == 0 {
		t.Fatal("active short reads did not count an underrun")
	}

	// active=false discards residual on the read side without counting an
	// underrun.
	sb.setPinned(true)
	sb.prefillSilence(4)
	sb.setPinned(false)
	before := sb.readUnderruns()
	time.Sleep(15 * time.Millisecond)
	if got := sb.pendingBytes(); got != 0 {
		t.Fatalf("active=false left pending=%d", got)
	}
	if got := sb.idleDiscardCount(); got == 0 {
		t.Fatal("active=false did not take the RT discard path")
	}
	if got := sb.readUnderruns(); got != before {
		t.Fatalf("idle discard added underruns: %d -> %d", before, got)
	}
}

func TestStubRTProgressCountsConsumedBytesAndDraining(t *testing.T) {
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	ec := stubConfigExtra(map[string]any{"format": "s16le", "latency_ms": 10, "ring_periods": 4})
	sb, _ := newStubForTest(t, ec, 48000)
	sb.setPinned(true)
	if got := sb.rtProgress(); got != 0 {
		t.Fatalf("initial rtProgress=%d want 0", got)
	}

	// Gate 0 (inactive) consumes/discards queued bytes but must not advance
	// rtProgress or count underruns.
	if n := sb.prefillSilence(ec.periodFrames()); n != ec.periodFrames() {
		t.Fatalf("prefill=%d want %d", n, ec.periodFrames())
	}
	sb.setFastTick(true)
	sb.setPinned(false)
	waitFor("idle discard", func() bool { return sb.pendingBytes() == 0 })
	if got := sb.rtProgress(); got != 0 {
		t.Fatalf("idle discard advanced rtProgress=%d want 0", got)
	}
	if got := sb.readUnderruns(); got != 0 {
		t.Fatalf("idle discard underruns=%d want 0", got)
	}

	// Active consumption advances rtProgress and counts no underrun when a
	// full period was available. Pin while arming, and cap the simulated drain
	// budget at exactly one period so later active ticks have want=0 and cannot
	// increment underruns between the pending check and readUnderruns.
	sb.setPinned(true)
	sb.setDrainBudget(int64(ec.periodFrames()))
	if n := sb.startStream(ec.periodFrames()); n != ec.periodFrames() {
		t.Fatalf("startStream=%d want %d", n, ec.periodFrames())
	}
	sb.setPinned(false)
	waitFor("active consumption", func() bool {
		return sb.rtProgress() > 0 && sb.pendingBytes() == 0
	})
	activeProg := sb.rtProgress()
	if got := sb.readUnderruns(); got != 0 {
		t.Fatalf("active consumption underruns=%d want 0", got)
	}

	// Paused callbacks neither consume the ring, advance progress, nor count
	// underruns.
	sb.setPinned(true)
	sb.setPaused(true)
	if n := sb.prefillSilence(ec.periodFrames()); n != ec.periodFrames() {
		t.Fatalf("paused prefill=%d want %d", n, ec.periodFrames())
	}
	pendingPaused := sb.pendingBytes()
	sb.setPinned(false)
	time.Sleep(25 * time.Millisecond)
	if got := sb.rtProgress(); got != activeProg {
		t.Fatalf("paused rtProgress=%d want %d", got, activeProg)
	}
	if got := sb.pendingBytes(); got != pendingPaused {
		t.Fatalf("paused consumed ring: pending=%d want %d", got, pendingPaused)
	}
	if got := sb.readUnderruns(); got != 0 {
		t.Fatalf("paused underruns=%d want 0", got)
	}

	// Draining suppresses the intentional end-of-utterance short-read
	// underrun; the one buffered period is consumed (progress +1) and later
	// empty ticks advance neither counter. Remove the one-period budget cap
	// restored to the normal unlimited drain behavior.
	sb.setDrainBudget(-1)
	sb.setDraining(true)
	sb.setPaused(false)
	waitFor("draining consume", func() bool { return sb.pendingBytes() == 0 })
	progAfterDrain := sb.rtProgress()
	if progAfterDrain != activeProg+1 {
		t.Fatalf("draining rtProgress=%d want %d", progAfterDrain, activeProg+1)
	}
	time.Sleep(25 * time.Millisecond)
	if got := sb.rtProgress(); got != progAfterDrain {
		t.Fatalf("empty draining ticks advanced rtProgress %d -> %d", progAfterDrain, got)
	}
	if got := sb.readUnderruns(); got != 0 {
		t.Fatalf("draining empty ticks counted underruns=%d want 0", got)
	}
}

func TestStubDeviceStatusKnobs(t *testing.T) {
	ec := stubConfigExtra(nil)
	sb, _ := newStubForTest(t, ec, 22050)
	if lost, resync, _ := sb.deviceStatus(); lost || resync {
		t.Fatalf("initial status lost=%v resync=%v", lost, resync)
	}
	sb.injectDeviceLoss(0x30)
	lost, resync, status := sb.deviceStatus()
	if !lost || resync || status != 0x30 {
		t.Fatalf("status=%v/%v/%d want true/false/0x30", lost, resync, status)
	}
	sb.injectRateChange(44100)
	if sb.resetSampleRate() != 44100 {
		t.Errorf("resetSampleRate=%d want 44100", sb.resetSampleRate())
	}
}
