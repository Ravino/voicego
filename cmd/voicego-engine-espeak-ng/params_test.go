package main

import "testing"

func TestMapParamsEndpoints(t *testing.T) {
	// wire 0 → native defaults.
	p := mapParams(0, 0, 0)
	if p.Rate != espeakRateDef || p.Pitch != espeakPitchDef || p.Volume != espeakVolumeDef {
		t.Errorf("wire 0 → %+v, want defaults (%d/%d/%d)", p, espeakRateDef, espeakPitchDef, espeakVolumeDef)
	}
	if p.Range != espeakRangeDef {
		t.Errorf("range = %d, want default %d", p.Range, espeakRangeDef)
	}

	// wire -100 → native minimums.
	p = mapParams(-100, -100, -100)
	if p.Rate != espeakRateMin || p.Pitch != espeakPitchMin || p.Volume != espeakVolumeMin {
		t.Errorf("wire -100 → %+v, want mins (%d/%d/%d)", p, espeakRateMin, espeakPitchMin, espeakVolumeMin)
	}

	// wire +100 → native maximums.
	p = mapParams(100, 100, 100)
	if p.Rate != espeakRateMax || p.Pitch != espeakPitchMax || p.Volume != espeakVolumeMax {
		t.Errorf("wire +100 → %+v, want maxes (%d/%d/%d)", p, espeakRateMax, espeakPitchMax, espeakVolumeMax)
	}
}

func TestMapParamsClampOutOfRange(t *testing.T) {
	if got := mapSigned(-1000, espeakRateMin, espeakRateDef, espeakRateMax); got != espeakRateMin {
		t.Errorf("wire -1000 → %d, want min %d", got, espeakRateMin)
	}
	if got := mapSigned(1000, espeakRateMin, espeakRateDef, espeakRateMax); got != espeakRateMax {
		t.Errorf("wire 1000 → %d, want max %d", got, espeakRateMax)
	}
}

func TestMapParamsMonotonic(t *testing.T) {
	// Rate must be monotonically non-decreasing across the wire range.
	prev := mapSigned(-100, espeakRateMin, espeakRateDef, espeakRateMax)
	for w := int32(-99); w <= 100; w++ {
		cur := mapSigned(w, espeakRateMin, espeakRateDef, espeakRateMax)
		if cur < prev {
			t.Fatalf("non-monotonic at wire %d: %d < %d", w, cur, prev)
		}
		prev = cur
	}
}

func TestMapParamsMidpoints(t *testing.T) {
	// wire +50 → halfway between def and max for rate.
	got := mapSigned(50, espeakRateMin, espeakRateDef, espeakRateMax)
	want := espeakRateDef + roundDiv(50*(espeakRateMax-espeakRateDef), 100)
	if got != want {
		t.Errorf("wire +50 rate = %d, want %d", got, want)
	}
	// wire -50 → halfway between min and def for rate.
	got = mapSigned(-50, espeakRateMin, espeakRateDef, espeakRateMax)
	want = espeakRateDef - roundDiv(50*(espeakRateDef-espeakRateMin), 100)
	if got != want {
		t.Errorf("wire -50 rate = %d, want %d", got, want)
	}
}

func TestMapParamsWithConfiguredRateBounds(t *testing.T) {
	// speech-dispatcher-compatible bounds (owner's modules/espeak-ng.conf).
	axis := rateAxis{min: 375, normal: 500, max: 1500}
	cases := []struct {
		wire int32
		want int
	}{
		{-100, 375},
		{0, 500},
		{10, 600}, // 500 + (1500-500)*10/100
		{100, 1500},
	}
	for _, c := range cases {
		got := mapParamsWithRate(c.wire, 0, 0, axis).Rate
		if got != c.want {
			t.Errorf("wire %d with bounds 375/500/1500 → rate %d, want %d", c.wire, got, c.want)
		}
	}
	// Pitch and volume axes are unaffected by the rate bounds.
	p := mapParamsWithRate(0, 100, -100, axis)
	if p.Pitch != espeakPitchMax || p.Volume != espeakVolumeMin {
		t.Errorf("pitch/volume = %d/%d, want %d/%d", p.Pitch, p.Volume, espeakPitchMax, espeakVolumeMin)
	}
}
