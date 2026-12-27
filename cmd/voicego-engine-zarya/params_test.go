package main

import (
	"math"
	"strings"
	"testing"
)

func TestMapParams(t *testing.T) {
	cases := []struct {
		name                 string
		rate, pitch, volume  int32
		wantRate, wantVolume float64
		wantPitchSet         bool
		wantPitch            float64
	}{
		{"zero defaults", 0, 0, 0, 1.0, 1.0, false, 0},
		{"rate -100", -100, 0, 0, 0.5, 1.0, false, 0},
		{"rate +100", 100, 0, 0, 2.5, 1.0, false, 0},
		{"rate ±50", 50, 0, 0, 1.75, 1.0, false, 0},
		{"rate clamps high", 500, 0, 0, 2.5, 1.0, false, 0},
		{"rate clamps low", -500, 0, 0, 0.5, 1.0, false, 0},
		{"volume -100", 0, 0, -100, 1.0, 0.0, false, 0},
		{"volume +100", 0, 0, 100, 1.0, 2.0, false, 0},
		{"volume +25", 0, 0, 25, 1.0, 1.25, false, 0},
		{"pitch +100", 0, 100, 0, 1.0, 1.0, true, math.Exp2(0.5)},
		{"pitch -100", 0, -100, 0, 1.0, 1.0, true, math.Exp2(-0.5)},
		{"pitch +50", 0, 50, 0, 1.0, 1.0, true, math.Exp2(0.25)},
		{"pitch clamps", 0, 500, 0, 1.0, 1.0, true, math.Exp2(0.5)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapParams(tc.rate, tc.pitch, tc.volume)
			if math.Abs(float64(got.Rate)-tc.wantRate) > 1e-6 {
				t.Fatalf("Rate = %v, want %v", got.Rate, tc.wantRate)
			}
			if math.Abs(float64(got.Volume)-tc.wantVolume) > 1e-6 {
				t.Fatalf("Volume = %v, want %v", got.Volume, tc.wantVolume)
			}
			if got.PitchSet != tc.wantPitchSet {
				t.Fatalf("PitchSet = %v, want %v", got.PitchSet, tc.wantPitchSet)
			}
			if tc.wantPitchSet && math.Abs(float64(got.Pitch)-tc.wantPitch) > 1e-6 {
				t.Fatalf("Pitch = %v, want %v", got.Pitch, tc.wantPitch)
			}
			if !tc.wantPitchSet && got.Pitch != 0 {
				t.Fatalf("Pitch = %v, want 0 when unset", got.Pitch)
			}
		})
	}
}

func TestPresetValidation(t *testing.T) {
	if len(presetNames) != 12 {
		t.Fatalf("presetNames has %d entries, want 12", len(presetNames))
	}
	for _, p := range presetNames {
		if !validPreset(p) {
			t.Fatalf("validPreset(%q) = false", p)
		}
		if got, ok := normalizePreset(p); !ok || got != p {
			t.Fatalf("normalizePreset(%q) = %q, %v", p, got, ok)
		}
	}
	for alias, want := range map[string]string{
		"none": "neutral", "default": "neutral", "youthful": "young",
		"smooth": "velvet", "warm+breath": "warmbreath",
		"warm-breath": "warmbreath", "warm_breath": "warmbreath",
		"soft+low": "softlow", "soft-low": "softlow", "soft_low": "softlow",
	} {
		if got, ok := normalizePreset("  " + strings.ToUpper(alias) + " "); !ok || got != want {
			t.Fatalf("normalizePreset(%q) = %q, %v, want %q", alias, got, ok, want)
		}
	}
	if got, ok := normalizePreset(""); !ok || got != "neutral" {
		t.Fatalf("normalizePreset(empty) = %q, %v", got, ok)
	}
	if _, ok := normalizePreset("shout"); ok {
		t.Fatal("normalizePreset accepted an unknown preset")
	}
}
