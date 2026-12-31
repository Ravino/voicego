package main

import "testing"

func TestMapParamsDefaults(t *testing.T) {
	cfg := defaultConfig()
	got := mapParams(cfg, 0, 0, 0)
	if got.Rate != 1.0 || got.Pitch != 50 || got.Volume != 100 {
		t.Fatalf("wire 0 = %+v, want rate 1.0 pitch 50 volume 100", got)
	}
}

func TestMapParamsWireRangeAndClamp(t *testing.T) {
	cfg := defaultConfig()
	got := mapParams(cfg, -100, -100, -100)
	if got.Rate != 0.5 || got.Pitch != 0 || got.Volume != 0 {
		t.Fatalf("wire -100 = %+v, want 0.5/0/0", got)
	}
	got = mapParams(cfg, 100, 100, 100)
	if got.Rate != 2.5 || got.Pitch != 100 || got.Volume != 100 {
		t.Fatalf("wire +100 = %+v, want 2.5/100/100", got)
	}
	// Out-of-range wire saturates instead of overflowing.
	got = mapParams(cfg, 100000, -100000, 100000)
	if got.Rate != 2.5 || got.Pitch != 0 || got.Volume != 100 {
		t.Fatalf("wire saturation = %+v", got)
	}
}

func TestMapParamsConfigBase(t *testing.T) {
	cfg := defaultConfig()
	cfg.Speed = 60
	cfg.Pitch = 70
	cfg.Volume = 80
	got := mapParams(cfg, 0, 0, 0)
	// speed 60 -> rate 1.2; pitch 70 -> 70; volume 80 -> 80.
	if got.Rate != 1.2 || got.Pitch != 70 || got.Volume != 80 {
		t.Fatalf("config base = %+v, want rate 1.2/pitch 70/volume 80", got)
	}
	got = mapParams(cfg, -100, 0, 0)
	if got.Rate != 0.6 {
		t.Fatalf("rate 0.6 from -100 at 60 = %v", got.Rate)
	}
	// ABI continuous rate clamps to [0.25, 4.0].
	cfg.Speed = 100
	if got := mapParams(cfg, 100, 0, 0); got.Rate != 4.0 {
		t.Fatalf("rate clamp max = %v, want 4.0", got.Rate)
	}
	cfg.Speed = 0
	if got := mapParams(cfg, -100, 0, 0); got.Rate != 0.25 {
		t.Fatalf("rate clamp min = %v, want 0.25", got.Rate)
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
