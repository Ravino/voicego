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
//   - range:  espeakRANGE  0..100,      default 50 (inflection; mapped from the
//     SSIP PITCH_RANGE wire scalar around a configurable baseline, default 50;
//     applied via SetParameter only when the mapped value changes because each
//     classic SetParameter call costs ~50 ms).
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

	espeakRangeMin = 0
	espeakRangeDef = 50
	espeakRangeMax = 100

	defaultCapitalPitchRise   = 800
	defaultPitchRangeBaseline = 50
)

// nativeParams are classic espeak's parameters in native units, the output of
// mapParams. Each field is already clamped into espeak's accepted domain.
type nativeParams struct {
	Rate   int // espeakRATE, words-per-minute (80..450, default 175)
	Pitch  int // espeakPITCH, 0..100 (default 50)
	Volume int // espeakVOLUME, 0..200 (default 100)
	Range  int // espeakRANGE, 0..100 (default 50)
}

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
// classic espeak's native units using the default rate bounds and default range
// baseline. The result is fully clamped into espeak's domain.
func mapParams(wireRate, wirePitch, wireVolume int32) nativeParams {
	return mapParamsWithRate(wireRate, wirePitch, wireVolume, defaultRateAxis)
}

// mapParamsWithRate is mapParams with explicit wpm rate bounds.
func mapParamsWithRate(wireRate, wirePitch, wireVolume int32, rate rateAxis) nativeParams {
	return mapParamsForRequest(wireRate, wirePitch, wireVolume, 0, rate, defaultPitchRangeBaseline)
}

// mapParamsForRequest maps all four SSIP per-request wire scalars onto native
// classic-espeak parameters (same formula as espeak-ng).
func mapParamsForRequest(wireRate, wirePitch, wireVolume, wirePitchRange int32, rate rateAxis, pitchRangeBaseline int) nativeParams {
	return nativeParams{
		Rate:   mapSigned(wireRate, rate.min, rate.normal, rate.max),
		Pitch:  mapSigned(wirePitch, espeakPitchMin, espeakPitchDef, espeakPitchMax),
		Volume: mapSigned(wireVolume, espeakVolumeMin, espeakVolumeDef, espeakVolumeMax),
		Range:  mapPitchRange(wirePitchRange, pitchRangeBaseline),
	}
}

// mapPitchRange maps the SSIP PITCH_RANGE wire scalar (-100..100, 0 = default)
// onto espeakRANGE 0..100 around the given native baseline.
func mapPitchRange(wire int32, baseline int) int {
	if baseline < espeakRangeMin {
		baseline = espeakRangeMin
	}
	if baseline > espeakRangeMax {
		baseline = espeakRangeMax
	}
	if wire <= -100 {
		return espeakRangeMin
	}
	if wire >= 100 {
		return espeakRangeMax
	}
	if wire < 0 {
		return roundDiv(int(wire+100)*baseline, 100)
	}
	return baseline + roundDiv(int(wire)*(espeakRangeMax-baseline), 100)
}

// mapPunctuation maps the SSIP SET PUNCTUATION token onto espeakPUNCT_*; the
// empty string returns the plugin config default (same mapping as espeak-ng).
func mapPunctuation(token string, cfgDefault int) int {
	switch token {
	case "":
		return cfgDefault
	case "none":
		return punctNone
	case "some", "most":
		return punctSome
	case "all":
		return punctAll
	default:
		return cfgDefault
	}
}

// mapCapLetRecogn maps SET CAP_LET_RECOGN onto espeakCAPITALS (same mapping as
// espeak-ng).
func mapCapLetRecogn(token string, cfgDefault, capitalPitchRise int) int {
	switch token {
	case "":
		return cfgDefault
	case "none":
		if capitalPitchRise == 1 || capitalPitchRise == 2 || capitalPitchRise < 0 {
			return 0
		}
		return capitalPitchRise
	case "spell":
		return 2
	case "icon":
		return 1
	default:
		return cfgDefault
	}
}

// mapVoiceType maps the 8 SSIP symbolic VOICE_TYPE tokens onto the
// espeak_SetVoiceByProperties selector fields (upstream mapping).
func mapVoiceType(token string) (gender, variant, age int, ok bool) {
	switch token {
	case "male1":
		return 1, 0, 0, true
	case "male2":
		return 1, 1, 0, true
	case "male3":
		return 1, 2, 0, true
	case "female1":
		return 2, 0, 0, true
	case "female2":
		return 2, 1, 0, true
	case "female3":
		return 2, 2, 0, true
	case "child_male":
		return 1, 0, 10, true
	case "child_female":
		return 2, 0, 10, true
	}
	return 0, 0, 0, false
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
