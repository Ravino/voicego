//go:build jack_real && voicego_ctest

package jack2

import "testing"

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
