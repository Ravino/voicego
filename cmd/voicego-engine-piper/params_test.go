package main

import (
	"bytes"
	"log/slog"
	"math"
	"testing"
)

func feqPiper(a, b float32) bool { return math.Abs(float64(a-b)) < 1e-6 }

func TestMapParamsEndpoints(t *testing.T) {
	// wire 0 → speed = model default (1.0), gain = 1.0 (no change),
	// pitch not seen.
	p := mapParams(0, 0, 0)
	if !feqPiper(p.Speed, piperSpeedDef) {
		t.Errorf("wire 0 rate → speed %v, want %v", p.Speed, piperSpeedDef)
	}
	if !feqPiper(p.Gain, piperGainDef) {
		t.Errorf("wire 0 volume → gain %v, want %v", p.Gain, piperGainDef)
	}
	if p.PitchSeen {
		t.Errorf("wire 0 pitch → PitchSeen %v, want false", p.PitchSeen)
	}

	// wire -100 → speed = min (0.5), gain = 0.0 (silent).
	p = mapParams(-100, 0, -100)
	if !feqPiper(p.Speed, piperSpeedMin) {
		t.Errorf("wire -100 rate → speed %v, want %v", p.Speed, piperSpeedMin)
	}
	if !feqPiper(p.Gain, piperGainMin) {
		t.Errorf("wire -100 volume → gain %v, want %v", p.Gain, piperGainMin)
	}

	// wire +100 → speed = max (2.0), gain = 2.0 (+6 dB).
	p = mapParams(100, 0, 100)
	if !feqPiper(p.Speed, piperSpeedMax) {
		t.Errorf("wire +100 rate → speed %v, want %v", p.Speed, piperSpeedMax)
	}
	if !feqPiper(p.Gain, piperGainMax) {
		t.Errorf("wire +100 volume → gain %v, want %v", p.Gain, piperGainMax)
	}
}

func TestMapParamsClampOutOfRange(t *testing.T) {
	// Wire saturates beyond ±100.
	if p := mapParams(200, 0, 0); !feqPiper(p.Speed, piperSpeedMax) {
		t.Errorf("wire 200 → %v, want %v (saturate at max)", p.Speed, piperSpeedMax)
	}
	if p := mapParams(-200, 0, 0); !feqPiper(p.Speed, piperSpeedMin) {
		t.Errorf("wire -200 → %v, want %v (saturate at min)", p.Speed, piperSpeedMin)
	}
}

func TestMapParamsMidpoints(t *testing.T) {
	// wire +50 → halfway between def and max (1.0 → 2.0) = 1.5.
	if p := mapParams(50, 0, 0); !feqPiper(p.Speed, 1.5) {
		t.Errorf("wire +50 → %v, want 1.5", p.Speed)
	}
	// wire -50 → halfway between def and min (1.0 → 0.5) = 0.75.
	if p := mapParams(-50, 0, 0); !feqPiper(p.Speed, 0.75) {
		t.Errorf("wire -50 → %v, want 0.75", p.Speed)
	}
}

func TestMapParamsUnsupportedKnobsSeen(t *testing.T) {
	// v2.0.4: volume is now supported via Gain; only pitch latches.
	p := mapParams(0, 10, 0)
	if !p.PitchSeen {
		t.Errorf("non-zero pitch should set PitchSeen, got %+v", p)
	}
	// Non-zero volume is no longer flagged — Gain is computed instead.
	p = mapParams(0, 0, -50)
	if p.PitchSeen {
		t.Errorf("zero pitch should leave PitchSeen false, got %+v", p)
	}
	// Verify the Gain is the linear-mapped value (wire -50 halfway from 1.0
	// to 0.0 = 0.5) so the unit-test enforces the operational contract.
	if !feqPiper(p.Gain, 0.5) {
		t.Errorf("wire -50 volume → gain %v, want 0.5", p.Gain)
	}
}

// TestUnsupportedKnobWarnerLogsOnce verifies the once-per-process pitch
// latch: the first non-zero pitch produces one log line, subsequent
// non-zero pitches are silent. v2.0.4: volume latch removed (Gain instead).
func TestUnsupportedKnobWarnerLogsOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	w := unsupportedKnobWarner{}

	w.warnIfSeen(logger, mapParams(0, 10, 0))  // logs pitch
	w.warnIfSeen(logger, mapParams(0, 20, 0))  // silent (pitch already warned)
	w.warnIfSeen(logger, mapParams(0, 0, 50))  // silent — volume now supported
	w.warnIfSeen(logger, mapParams(0, 30, 50)) // silent — pitch latched

	out := buf.String()
	pitchLogs := countSubstring(out, "pitch parameter is not supported")
	volumeLogs := countSubstring(out, "volume parameter is not supported")
	if pitchLogs != 1 {
		t.Errorf("pitch WARN count = %d, want 1; log:\n%s", pitchLogs, out)
	}
	if volumeLogs != 0 {
		t.Errorf("volume WARN count = %d, want 0 (volume supported via Gain); log:\n%s", volumeLogs, out)
	}
}

// TestUnsupportedKnobWarnerNilLoggerSafe asserts a nil logger never panics
// (defensive — the engine layer always supplies one but the contract is
// "may be nil").
func TestUnsupportedKnobWarnerNilLoggerSafe(t *testing.T) {
	w := unsupportedKnobWarner{}
	w.warnIfSeen(nil, mapParams(0, 10, 10))
}

func countSubstring(haystack, needle string) int {
	if needle == "" {
		return 0
	}
	count := 0
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			count++
			i += len(needle) - 1
		}
	}
	return count
}
