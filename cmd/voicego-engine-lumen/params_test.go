package main

import (
	"math"
	"strings"
	"testing"
)

func TestMapParams(t *testing.T) {
	m := mapParams(0, 0, 0)
	if m.Rate != 1 || m.Pitch != 0 || m.Volume != 1 {
		t.Fatalf("mapParams(0,0,0) = %+v", m)
	}
	if m := mapParams(-100, -100, -100); m.Rate != 0.5 || m.Volume != 0 || m.Pitch != -6 {
		t.Fatalf("mapParams(-100,-100,-100) = %+v", m)
	}
	if m := mapParams(100, 100, 100); m.Rate != 4.0 || m.Volume != 2 || m.Pitch != 6 {
		t.Fatalf("mapParams(100,100,100) = %+v", m)
	}
	if m := mapParams(1000, -1000, 1000); m.Rate != 4.0 || m.Volume != 2 || m.Pitch != -6 {
		t.Fatalf("mapParams(clamped) = %+v", m)
	}
	if m := mapParams(-50, 50, 50); math.Abs(float64(m.Rate)-0.75) > 1e-6 || math.Abs(float64(m.Volume)-1.5) > 1e-6 || m.Pitch != 3 {
		t.Fatalf("mapParams(-50,50,50) = %+v", m)
	}
	if m := mapParams(50, 0, 0); math.Abs(float64(m.Rate)-2.5) > 1e-6 {
		t.Fatalf("mapParams(50,0,0) = %+v, want 2.5", m)
	}
	// External 0..100 UI scale (50=neutral) converts via wire=(value-50)*2.
	for _, tc := range []struct {
		ui   int32
		want float64
	}{{0, 0.5}, {25, 0.75}, {50, 1.0}, {75, 2.5}, {100, 4.0}} {
		wire := (tc.ui - 50) * 2
		if got := float64(mapParams(wire, 0, 0).Rate); math.Abs(got-tc.want) > 1e-6 {
			t.Fatalf("ui rate %d (wire %d) = %v, want %v", tc.ui, wire, got, tc.want)
		}
	}
}

func TestPresetValidation(t *testing.T) {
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

func TestUnsupportedKnobWarner(t *testing.T) {
	var w unsupportedKnobWarner
	logger := testLogger()
	w.warnIfSeen(logger, "some", "all", 5, "child", true)
	w.warnIfSeen(logger, "some", "all", 5, "child", true)
	w.warnIfSeen(nil, "some", "all", 5, "child", true)
	w.warnIfSeen(logger, "none", "none", 0, "", false)
}
