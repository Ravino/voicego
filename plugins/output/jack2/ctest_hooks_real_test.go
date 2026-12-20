//go:build jack_real && voicego_ctest

package jack2

import (
	"encoding/binary"
	"math"
	"testing"
)

// TestC_JackInfoShutdownCallbackState pins the pure-C info-shutdown callback
// (the primary loss signal on libjack-jackd2 1.9.22): sticky lost flag, status
// capture, and the one-shot take_shutdown notification consumed by deviceStatus.
func TestC_JackInfoShutdownCallbackState(t *testing.T) {
	ctx := ctNewJackCtx()
	defer ctx.free()

	if lost, status := ctx.isLost(); lost || status != 0 {
		t.Fatalf("fresh ctx isLost=(%v,%d), want (false,0)", lost, status)
	}
	if pending, _ := ctx.takeShutdown(); pending {
		t.Fatal("fresh ctx takeShutdown=true")
	}
	if changed := ctx.takeRateChange(); changed {
		t.Fatal("fresh ctx takeRateChange=true")
	}
	if ctx.rateChanged() || ctx.lastRate() != 0 {
		t.Fatal("fresh ctx reports a rate change")
	}

	ctx.fireInfoShutdown(0x20) // JackServerError
	if lost, status := ctx.isLost(); !lost || status != 0x20 {
		t.Fatalf("after info shutdown isLost=(%v,0x%x), want (true,0x20)", lost, status)
	}
	pending, status := ctx.takeShutdown()
	if !pending || status != 0x20 {
		t.Fatalf("takeShutdown=(%v,0x%x), want (true,0x20)", pending, status)
	}
	// One-shot: consumed once, sticky lost flag remains set.
	if pending, _ := ctx.takeShutdown(); pending {
		t.Fatal("takeShutdown true on second call; want one-shot")
	}
	if lost, status := ctx.isLost(); !lost || status != 0x20 {
		t.Fatalf("sticky isLost=(%v,0x%x), want (true,0x20)", lost, status)
	}

	// A later callback updates the recorded status and re-arms the one-shot.
	ctx.fireInfoShutdown(0x40)
	pending, status = ctx.takeShutdown()
	if !pending || status != 0x40 {
		t.Fatalf("second takeShutdown=(%v,0x%x), want (true,0x40)", pending, status)
	}
}

// TestC_JackLegacyShutdownCallbackState pins the jack_on_shutdown fallback
// (used when jack_on_info_shutdown is unavailable): status 0, sticky lost.
func TestC_JackLegacyShutdownCallbackState(t *testing.T) {
	ctx := ctNewJackCtx()
	defer ctx.free()

	ctx.fireShutdown()
	if lost, status := ctx.isLost(); !lost || status != 0 {
		t.Fatalf("after legacy shutdown isLost=(%v,%d), want (true,0)", lost, status)
	}
	pending, status := ctx.takeShutdown()
	if !pending || status != 0 {
		t.Fatalf("takeShutdown=(%v,%d), want (true,0)", pending, status)
	}
	if pending, _ := ctx.takeShutdown(); pending {
		t.Fatal("legacy takeShutdown true on second call; want one-shot")
	}
}

// TestC_JackSampleRateCallbackState pins the reconnect/sample-rate callback:
// sticky rate_changed flag, latest rate capture, and one-shot take.
func TestC_JackSampleRateCallbackState(t *testing.T) {
	ctx := ctNewJackCtx()
	defer ctx.free()

	ctx.fireRateChange(44100)
	if !ctx.rateChanged() || ctx.lastRate() != 44100 {
		t.Fatalf("after rate change: changed=%v last=%d, want true/44100", ctx.rateChanged(), ctx.lastRate())
	}
	if !ctx.takeRateChange() {
		t.Fatal("takeRateChange=false after callback; want true")
	}
	if ctx.takeRateChange() {
		t.Fatal("takeRateChange=true on second call; want one-shot")
	}
	if !ctx.rateChanged() {
		t.Fatal("rate_changed not sticky after take")
	}
	ctx.fireRateChange(96000)
	if ctx.lastRate() != 96000 {
		t.Fatalf("lastRate=%d want 96000", ctx.lastRate())
	}
	if !ctx.takeRateChange() {
		t.Fatal("takeRateChange=false after second rate change")
	}
}

// TestC_JackShutdownAndRateIndependent pins that shutdown and rate-change
// state are independent atomics: one callback never clears or sets the other.
func TestC_JackShutdownAndRateIndependent(t *testing.T) {
	ctx := ctNewJackCtx()
	defer ctx.free()

	ctx.fireRateChange(48000)
	if lost, _ := ctx.isLost(); lost {
		t.Fatal("rate callback set lost")
	}
	if pending, _ := ctx.takeShutdown(); pending {
		t.Fatal("rate callback set shutdown_pending")
	}

	ctx.fireInfoShutdown(0x10)
	if !ctx.rateChanged() || ctx.lastRate() != 48000 {
		t.Fatal("shutdown callback clobbered rate state")
	}
	if !ctx.takeRateChange() {
		t.Fatal("takeRateChange=false after independent shutdown")
	}
	pending, status := ctx.takeShutdown()
	if !pending || status != 0x10 {
		t.Fatalf("takeShutdown=(%v,0x%x), want (true,0x10)", pending, status)
	}
}

func ctStereoBytes(frames [][2]float32) []byte {
	out := make([]byte, len(frames)*stereoBytesPerFrame)
	for i, f := range frames {
		binary.LittleEndian.PutUint32(out[i*8:], math.Float32bits(f[0]))
		binary.LittleEndian.PutUint32(out[i*8+4:], math.Float32bits(f[1]))
	}
	return out
}

func ctAllZero(v []float32) bool {
	for _, x := range v {
		if x != 0 {
			return false
		}
	}
	return true
}

// TestC_JackPausedGateFreezesRing pins the RT process callback's paused gate:
// while paused==1 the callback zeros both ports and returns without advancing
// the ring read pointer or counting an underrun; clearing paused resumes from
// the exact same read position with sample-identical output.
func TestC_JackPausedGateFreezesRing(t *testing.T) {
	ctx := ctNewJackCtx()
	defer ctx.free()
	if !ctx.initRing(4096) {
		t.Fatal("initRing failed")
	}
	frames := [][2]float32{
		{0.25, -0.25},
		{0.5, -0.5},
		{1.0, -1.0},
		{0.125, -0.125},
	}
	raw := ctStereoBytes(frames)
	if n := ctx.ringWrite(raw); n != len(raw) {
		t.Fatalf("ringWrite=%d want %d", n, len(raw))
	}
	ctx.setActive(true)
	ctx.setPaused(true)
	if !ctx.isPaused() {
		t.Fatal("isPaused=false after setPaused(true)")
	}

	// Ask for twice the queued frames while paused: ports must be silent, no
	// short-read underrun, ring untouched.
	for iter := 0; iter < 2; iter++ {
		l, r := ctx.render(8)
		if !ctAllZero(l) || !ctAllZero(r) {
			t.Fatalf("iter %d: paused render not silent", iter)
		}
		if got := ctx.readSpace(); got != len(raw) {
			t.Fatalf("iter %d: readSpace=%d want %d (ring advanced while paused)", iter, got, len(raw))
		}
		if got := ctx.readUnderruns(); got != 0 {
			t.Fatalf("iter %d: underruns=%d want 0 while paused", iter, got)
		}
	}

	// Resume: the same 4 frames come out in order, no underrun, ring empties.
	ctx.setPaused(false)
	if ctx.isPaused() {
		t.Fatal("isPaused=true after setPaused(false)")
	}
	l, r := ctx.render(len(frames))
	for i, f := range frames {
		if l[i] != f[0] || r[i] != f[1] {
			t.Fatalf("resume frame %d = (%v,%v), want (%v,%v)", i, l[i], r[i], f[0], f[1])
		}
	}
	if got := ctx.readSpace(); got != 0 {
		t.Fatalf("readSpace after resume=%d want 0", got)
	}
	if got := ctx.readUnderruns(); got != 0 {
		t.Fatalf("underruns after exact resume=%d want 0", got)
	}
}

// TestC_JackActiveZeroBeatsPaused pins the gate priority: active==0 discard
// runs before paused==1, so a Cancel that sets active=false while paused still
// discards residual audio (and counts no underrun).
func TestC_JackActiveZeroBeatsPaused(t *testing.T) {
	ctx := ctNewJackCtx()
	defer ctx.free()
	if !ctx.initRing(4096) {
		t.Fatal("initRing failed")
	}
	raw := ctStereoBytes([][2]float32{{0.3, -0.3}, {0.6, -0.6}})
	if n := ctx.ringWrite(raw); n != len(raw) {
		t.Fatalf("ringWrite=%d want %d", n, len(raw))
	}
	ctx.setPaused(true)
	ctx.setActive(false)
	l, r := ctx.render(4)
	if !ctAllZero(l) || !ctAllZero(r) {
		t.Fatal("active=0/paused=1 render not silent")
	}
	if got := ctx.readSpace(); got != 0 {
		t.Fatalf("active=0 discard did not drain ring: readSpace=%d", got)
	}
	if got := ctx.readUnderruns(); got != 0 {
		t.Fatalf("active=0 discard counted %d underruns", got)
	}
}

// TestC_JackActiveShortReadCountsUnderrun is the unpaused control: with
// active==1 and paused==0 a short read still counts exactly one underrun.
func TestC_JackActiveShortReadCountsUnderrun(t *testing.T) {
	ctx := ctNewJackCtx()
	defer ctx.free()
	if !ctx.initRing(4096) {
		t.Fatal("initRing failed")
	}
	frames := [][2]float32{{0.75, -0.75}}
	raw := ctStereoBytes(frames)
	if n := ctx.ringWrite(raw); n != len(raw) {
		t.Fatalf("ringWrite=%d want %d", n, len(raw))
	}
	ctx.setActive(true)
	ctx.setPaused(false)
	l, r := ctx.render(4)
	if l[0] != frames[0][0] || r[0] != frames[0][1] {
		t.Fatalf("frame 0 = (%v,%v), want %v", l[0], r[0], frames[0])
	}
	if got := ctx.readUnderruns(); got != 1 {
		t.Fatalf("short read underruns=%d want 1", got)
	}
}
