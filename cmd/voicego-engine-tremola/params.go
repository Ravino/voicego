package main

import (
	"log/slog"
	"math"
	"sync/atomic"
)

// SSIP wire parameter mapping: voicegod forwards rate/pitch/volume verbatim on
// the -100..100 scale (0 = engine default); the plugin owns the mapping to
// native units and clamps, never errors, on out-of-range values.
//
// The Tremola C ABI v1 takes:
//
//	pitch  (0..100, default from preset): tuning = pitch * 20 (50 = tuning 1000)
//	volume (0..100 percent, default 80 in ABI; plugin default 100): 0 mutes
//	rate   (continuous multiplier > 0, clamped [0.25, 4.0]; overrides speed)
//
// The plugin's configured 0..100 grid controls map as:
//
//	speed  (default 50): rate = max(0.3, speed/50)
//	pitch  (default 50): pitch factor 1 + (pitch-50)/250
//	volume (default 100): linear factor volume/100
//
// Factor overrides map to the same grid:
//
//	speed  = clamp(round(rate * 50), 0, 100)
//	pitch  = clamp(round(50 + (pitch_scale - 1) * 250), 0, 100)
//	volume = clamp(round(volume_scale * 100), 0, 100)
//
// Wire factors:
//
//	rate:   -100 -> 0.5x, 0 -> 1.0x, +100 -> 2.5x
//	pitch:  -100 -> 0.8x, 0 -> 1.0x, +100 -> 1.2x
//	volume: -100 -> 0.0,  0 -> 1.0, +100 -> 2.0
const (
	wireMin = -100
	wireMax = 100

	rateMin = 0.5
	rateDef = 1.0
	rateMax = 2.5

	pitchMin = 0.8
	pitchDef = 1.0
	pitchMax = 1.2

	volumeMin = 0.0
	volumeDef = 1.0
	volumeMax = 2.0

	tremolaRateMin = 0.25
	tremolaRateMax = 4.0
)

// nativeParams is the mapped native-units payload derived from one SynthRequest.
type nativeParams struct {
	Rate   float64
	Pitch  int32
	Volume int32
}

func clampWire(wire int32) int32 {
	if wire < wireMin {
		return wireMin
	}
	if wire > wireMax {
		return wireMax
	}
	return wire
}

// mapSignedFloat maps a signed wire scalar (-100..100, 0=default) onto
// [minV, maxV] with 0 landing exactly on def. Out-of-range values saturate.
func mapSignedFloat(wire int32, minV, def, maxV float64) float64 {
	w := clampWire(wire)
	switch {
	case w <= wireMin:
		return minV
	case w >= wireMax:
		return maxV
	case w == 0:
		return def
	case w < 0:
		return def + (def-minV)*float64(w)/100.0
	default:
		return def + (maxV-def)*float64(w)/100.0
	}
}

func clampGrid(v float64) int32 {
	r := math.Round(v)
	if r < 0 {
		return 0
	}
	if r > 100 {
		return 100
	}
	return int32(r)
}

// The factor-to-grid conversions mirror the Kadet-style 0..100 grid used by
// the plugin config and documented in metadata.
func speedFromRateFactor(rate float64) int32 {
	return clampGrid(rate * 50.0)
}

func pitchFromFactor(factor float64) int32 {
	return clampGrid(50.0 + (factor-1.0)*250.0)
}

func volumeFromFactor(factor float64) int32 {
	return clampGrid(factor * 100.0)
}

func baseRateFactor(cfg config) float64 {
	r := float64(cfg.Speed) / 50.0
	if r < 0.3 {
		r = 0.3
	}
	return r
}

func basePitchFactor(cfg config) float64 {
	return 1.0 + (float64(cfg.Pitch)-50.0)/250.0
}

func baseVolumeFactor(cfg config) float64 {
	if cfg.Volume <= 0 {
		return 0.0
	}
	return float64(cfg.Volume) / 100.0
}

func clampRate(r float64) float64 {
	if r < tremolaRateMin {
		return tremolaRateMin
	}
	if r > tremolaRateMax {
		return tremolaRateMax
	}
	return r
}

// mapParams projects wire rate/pitch/volume onto native Tremola units,
// starting from the configured base grid values (wire 0 keeps the config).
func mapParams(cfg config, wireRate, wirePitch, wireVolume int32) nativeParams {
	rate := clampRate(baseRateFactor(cfg) * mapSignedFloat(wireRate, rateMin, rateDef, rateMax))
	pitchFactor := basePitchFactor(cfg) * mapSignedFloat(wirePitch, pitchMin, pitchDef, pitchMax)
	volFactor := baseVolumeFactor(cfg) * mapSignedFloat(wireVolume, volumeMin, volumeDef, volumeMax)
	return nativeParams{
		Rate:   rate,
		Pitch:  pitchFromFactor(pitchFactor),
		Volume: volumeFromFactor(volFactor),
	}
}

// unsupportedKnobWarner emits at most one WARN per process per unsupported
// advisory request field so a client like Orca does not flood the journal.
type unsupportedKnobWarner struct {
	punctuationWarn atomic.Bool
	capLetWarn      atomic.Bool
	pitchRangeWarn  atomic.Bool
	voiceTypeWarn   atomic.Bool
	spellingWarn    atomic.Bool
}

func (w *unsupportedKnobWarner) warnIfSeen(logger *slog.Logger, punctuation, capLet string, pitchRange int32, voiceType string, spelling bool) {
	if logger == nil {
		return
	}
	if punctuation != "" && punctuation != "none" && w.punctuationWarn.CompareAndSwap(false, true) {
		logger.Warn("tremola: per-request PUNCTUATION is not supported by the C ABI; configure the engine text commands instead", "engine", engineName, "punctuation", punctuation)
	}
	if capLet != "" && capLet != "none" && w.capLetWarn.CompareAndSwap(false, true) {
		logger.Warn("tremola: CAP_LET_RECOGN is not supported by the engine; request value accepted as no-op", "engine", engineName, "cap_let_recogn", capLet)
	}
	if pitchRange != 0 && w.pitchRangeWarn.CompareAndSwap(false, true) {
		logger.Warn("tremola: PITCH_RANGE is not supported by the engine; request value accepted as no-op", "engine", engineName, "pitch_range", pitchRange)
	}
	if voiceType != "" && w.voiceTypeWarn.CompareAndSwap(false, true) {
		logger.Warn("tremola: VOICE_TYPE selection is not supported by the engine; request value accepted as no-op", "engine", engineName, "voice_type", voiceType)
	}
	if spelling && w.spellingWarn.CompareAndSwap(false, true) {
		logger.Warn("tremola: SPELLING is not supported by the engine; request value accepted as no-op", "engine", engineName)
	}
}
