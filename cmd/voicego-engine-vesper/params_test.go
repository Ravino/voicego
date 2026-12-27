package main

import (
	"math"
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
	// Out-of-range values saturate, never error.
	if m := mapParams(1000, -1000, 1000); m.Rate != 4.0 || m.Volume != 2 || m.Pitch != -6 {
		t.Fatalf("mapParams(clamped) = %+v", m)
	}
	if m := mapParams(-50, 50, 50); math.Abs(float64(m.Rate)-0.75) > 1e-6 || math.Abs(float64(m.Volume)-1.5) > 1e-6 || m.Pitch != 3 {
		t.Fatalf("mapParams(-50,50,50) = %+v", m)
	}
	if m := mapParams(50, 0, 0); math.Abs(float64(m.Rate)-2.5) > 1e-6 {
		t.Fatalf("mapParams(+50) rate = %v, want 2.5", m.Rate)
	}
}

func TestMapParamsFromZeroToHundredUI(t *testing.T) {
	// External 0..100 controls with 50 = neutral convert to the signed SSIP
	// wire via wire = (value - 50) * 2 before mapParams.
	toWire := func(value int32) int32 { return (value - 50) * 2 }
	for _, tc := range []struct {
		ui   int32
		want float64
	}{
		{0, 0.5},   // slow end
		{50, 1.0},  // neutral natural pace
		{100, 4.0}, // fast end
	} {
		m := mapParams(toWire(tc.ui), 0, 0)
		if math.Abs(float64(m.Rate)-tc.want) > 1e-6 {
			t.Fatalf("mapParams(ui=%d wire=%d).Rate = %v, want %v", tc.ui, toWire(tc.ui), m.Rate, tc.want)
		}
	}
}

func TestNormalizePersona(t *testing.T) {
	for _, p := range personaNames {
		if got, ok := normalizePersona(p); !ok || got != p {
			t.Fatalf("normalizePersona(%q) = %q, %v", p, got, ok)
		}
	}
	for alias, want := range map[string]string{
		"":            "neutral",
		"  DEFAULT ":  "neutral",
		"none":        "neutral",
		"normal":      "neutral",
		"youthful":    "young",
		"smooth":      "velvet",
		"warm-breath": "warmbreath",
		"warm_breath": "warmbreath",
		"warm+breath": "warmbreath",
		"soft-low":    "softlow",
		"soft_low":    "softlow",
		"soft+low":    "softlow",
	} {
		if got, ok := normalizePersona(alias); !ok || got != want {
			t.Fatalf("normalizePersona(%q) = %q, %v, want %q", alias, got, ok, want)
		}
	}
	if _, ok := normalizePersona("shout"); ok {
		t.Fatal("normalizePersona accepted an unknown persona")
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
