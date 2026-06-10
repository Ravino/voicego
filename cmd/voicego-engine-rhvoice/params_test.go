package main

import (
	"math"
	"testing"
)

func feq(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestMapParamsEndpoints(t *testing.T) {
	// wire 0 → native defaults (0.0, the voice's neutral default).
	p := mapParams(0, 0, 0)
	if !feq(p.Rate, rhRateDef) || !feq(p.Pitch, rhPitchDef) || !feq(p.Volume, rhVolumeDef) {
		t.Errorf("wire 0 → %+v, want defaults (%v/%v/%v)", p, rhRateDef, rhPitchDef, rhVolumeDef)
	}

	// wire -100 → native minimums (-1.0).
	p = mapParams(-100, -100, -100)
	if !feq(p.Rate, rhRateMin) || !feq(p.Pitch, rhPitchMin) || !feq(p.Volume, rhVolumeMin) {
		t.Errorf("wire -100 → %+v, want mins (%v/%v/%v)", p, rhRateMin, rhPitchMin, rhVolumeMin)
	}

	// wire +100 → native maximums (+1.0).
	p = mapParams(100, 100, 100)
	if !feq(p.Rate, rhRateMax) || !feq(p.Pitch, rhPitchMax) || !feq(p.Volume, rhVolumeMax) {
		t.Errorf("wire +100 → %+v, want maxes (%v/%v/%v)", p, rhRateMax, rhPitchMax, rhVolumeMax)
	}
}

func TestMapParamsClampOutOfRange(t *testing.T) {
	if got := mapSignedFloat(-1000, rhRateMin, rhRateDef, rhRateMax); !feq(got, rhRateMin) {
		t.Errorf("wire -1000 → %v, want min %v", got, rhRateMin)
	}
	if got := mapSignedFloat(1000, rhRateMin, rhRateDef, rhRateMax); !feq(got, rhRateMax) {
		t.Errorf("wire 1000 → %v, want max %v", got, rhRateMax)
	}
}

func TestMapParamsMonotonic(t *testing.T) {
	// Rate must be monotonically non-decreasing across the wire range, and stay
	// inside RHVoice's [-1, 1] domain.
	prev := mapSignedFloat(-100, rhRateMin, rhRateDef, rhRateMax)
	for w := int32(-99); w <= 100; w++ {
		cur := mapSignedFloat(w, rhRateMin, rhRateDef, rhRateMax)
		if cur < prev-1e-12 {
			t.Fatalf("non-monotonic at wire %d: %v < %v", w, cur, prev)
		}
		if cur < rhRateMin-1e-9 || cur > rhRateMax+1e-9 {
			t.Fatalf("wire %d → %v out of RHVoice [-1,1] domain", w, cur)
		}
		prev = cur
	}
}

func TestMapParamsMidpoints(t *testing.T) {
	// wire +50 → halfway between def(0) and max(1) = 0.5 for the symmetric domain.
	if got := mapSignedFloat(50, rhRateMin, rhRateDef, rhRateMax); !feq(got, 0.5) {
		t.Errorf("wire +50 rate = %v, want 0.5", got)
	}
	// wire -50 → halfway between min(-1) and def(0) = -0.5.
	if got := mapSignedFloat(-50, rhRateMin, rhRateDef, rhRateMax); !feq(got, -0.5) {
		t.Errorf("wire -50 rate = %v, want -0.5", got)
	}
}
