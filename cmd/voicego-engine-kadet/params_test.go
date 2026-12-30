package main

import "testing"

func TestMapParamsDefaults(t *testing.T) {
	cfg := defaultConfig()
	got := mapParams(cfg, 0, 0, 0)
	if got.Speed != 50 || got.Pitch != 50 || got.Volume != 100 {
		t.Fatalf("wire 0 = %+v, want 50/50/100", got)
	}
}

func TestMapParamsWireRangeAndClamp(t *testing.T) {
	cfg := defaultConfig()
	if got := mapParams(cfg, -100, -100, -100); got.Speed != 25 || got.Pitch != 0 || got.Volume != 0 {
		t.Fatalf("wire -100 = %+v, want 25/0/0", got)
	}
	if got := mapParams(cfg, 100, 100, 100); got.Speed != 100 || got.Pitch != 100 || got.Volume != 100 {
		t.Fatalf("wire +100 = %+v, want 100/100/100", got)
	}
	// Out-of-range wire saturates instead of overflowing.
	if got := mapParams(cfg, 100000, -100000, 100000); got.Speed != 100 || got.Pitch != 0 || got.Volume != 100 {
		t.Fatalf("wire saturation = %+v", got)
	}
}

func TestMapParamsConfigBase(t *testing.T) {
	cfg := defaultConfig()
	cfg.Speed = 60
	cfg.Pitch = 70
	cfg.Volume = 80
	got := mapParams(cfg, 0, 0, 0)
	// speed 60 -> factor 1.2 -> 60; pitch 70 -> factor 1.08 -> 70;
	// volume 80 -> factor 0.8 -> 80.
	if got.Speed != 60 || got.Pitch != 70 || got.Volume != 80 {
		t.Fatalf("config base = %+v, want 60/70/80", got)
	}
	// A negative rate wire halves the base speed factor.
	got = mapParams(cfg, -100, 0, 0)
	if got.Speed != 30 {
		t.Fatalf("speed -100 from 60 = %d, want 30", got.Speed)
	}
}

func TestFactorHelpers(t *testing.T) {
	if speedFromRateFactor(0.6) != 30 {
		t.Fatalf("speed(0.6) != 30")
	}
	if pitchFromFactor(1.1) != 75 {
		t.Fatalf("pitch(1.1) = %d, want 75", pitchFromFactor(1.1))
	}
	if volumeFromFactor(1.5) != 100 {
		t.Fatalf("volume(1.5) = %d, want 100", volumeFromFactor(1.5))
	}
}
