package main

// Param mapping (D-V2-1): the plugin OWNS the SSIP-wire → native mapping;
// voicegod forwards the wire values VERBATIM. The wire scale is SSIP's
// -100..100 with 0 = the engine's default (SPEC_V2 §1.7). Re-derived for v2 from
// the Phase-2 classic-espeak Normalize (which used the old 0..100 scale) — same
// native domains, fresh signed-scale projection.
//
// classic espeak native domains (speak_lib.h; identical to espeak-ng):
//   - rate:   espeakRATE   80..450 wpm, default 175 (espeakRATE_NORMAL).
//   - pitch:  espeakPITCH  0..100,      default 50.
//   - volume: espeakVOLUME 0..200,      default 100.
//   - range:  espeakRANGE  0..100,      default 50 (inflection; not on the SSIP
//     wire — we leave it at the espeak default).
//
// Each axis maps the signed wire value to [min, def] for negatives and [def,
// max] for positives, so wire 0 lands exactly on the native default, wire -100
// on the native minimum, wire +100 on the native maximum. Values outside
// -100..100 saturate (clamp), never error.
const (
	espeakRateMin = 80
	espeakRateDef = 175
	espeakRateMax = 450

	espeakPitchMin = 0
	espeakPitchDef = 50
	espeakPitchMax = 100

	espeakVolumeMin = 0
	espeakVolumeDef = 100
	espeakVolumeMax = 200

	espeakRangeDef = 50
)

// rateAxis holds the configurable wpm bounds used for the SSIP-wire rate axis.
// The defaults (80/175/450) match the historical hardcoded mapping; operators
// can override them to match speech-dispatcher's espeak module
// (EspeakMinRate/EspeakNormalRate/EspeakMaxRate, e.g. 375/500/1500).
type rateAxis struct {
	min    int
	normal int
	max    int
}

var defaultRateAxis = rateAxis{min: espeakRateMin, normal: espeakRateDef, max: espeakRateMax}

// mapParams projects the SSIP-wire (-100..100, 0=default) rate/pitch/volume onto
// classic espeak's native units using the default rate bounds. Range is left at
// the espeak default (no SSIP wire axis for inflection). The result is fully
// clamped into espeak's domain.
func mapParams(wireRate, wirePitch, wireVolume int32) nativeParams {
	return mapParamsWithRate(wireRate, wirePitch, wireVolume, defaultRateAxis)
}

// mapParamsWithRate is mapParams with explicit wpm rate bounds. The rate axis
// follows speech-dispatcher's espeak formula: wire<0 maps
// normal + (normal-min)*wire/100 (round-to-nearest), wire>=0 maps
// normal + (max-normal)*wire/100.
func mapParamsWithRate(wireRate, wirePitch, wireVolume int32, rate rateAxis) nativeParams {
	return nativeParams{
		Rate:   mapSigned(wireRate, rate.min, rate.normal, rate.max),
		Pitch:  mapSigned(wirePitch, espeakPitchMin, espeakPitchDef, espeakPitchMax),
		Volume: mapSigned(wireVolume, espeakVolumeMin, espeakVolumeDef, espeakVolumeMax),
		Range:  espeakRangeDef,
	}
}

// mapSigned maps a signed wire scalar (-100..100, 0=default) onto [min, max] with
// 0 landing on def. Negative wire interpolates [min, def]; positive interpolates
// [def, max]; out-of-range wire saturates. Rounding is to-nearest so symmetric
// endpoints hit exactly.
func mapSigned(wire int32, minV, def, maxV int) int {
	switch {
	case wire <= -100:
		return minV
	case wire >= 100:
		return maxV
	case wire == 0:
		return def
	case wire < 0:
		// span over (-100, 0): min..def. fraction = (-wire)/100 of (def-min)
		// below def.
		span := def - minV
		return def - roundDiv(int(-wire)*span, 100)
	default: // wire > 0
		span := maxV - def
		return def + roundDiv(int(wire)*span, 100)
	}
}

// roundDiv divides a/b rounding to nearest (b > 0, a >= 0).
func roundDiv(a, b int) int {
	return (a + b/2) / b
}
