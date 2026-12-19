package main

// Param mapping (D-V2-1): the plugin OWNS the SSIP-wire → native mapping;
// voicegod forwards the wire values VERBATIM. The wire scale is SSIP's
// -100..100 with 0 = the engine's default (SPEC_V2 §1.7), which differs from the
// Phase-4 monolith's 0..100 scale — so this is a fresh derivation, NOT a port.
//
// espeak-ng native domains (identical to classic espeak):
//   - rate:   espeakRATE   80..450 wpm, default 175.
//   - pitch:  espeakPITCH  0..100,      default 50.
//   - volume: espeakVOLUME 0..200,      default 100.
//   - range:  espeakRANGE  0..100,      default 50 (inflection; mapped from the
//     SSIP PITCH_RANGE wire scalar around a configurable baseline, default 50).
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

	// Default espeakCAPITALS pitch-rise value for CAP_LET_RECOGN=none
	// (upstream speech-dispatcher EspeakCapitalPitchRise default 800 Hz).
	defaultCapitalPitchRise = 800
	// Default native baseline for the SSIP PITCH_RANGE mapping (upstream
	// espeak_voice_pitch_range_baseline = 50; 0 → baseline, -100 → 0, +100 → 100).
	defaultPitchRangeBaseline = 50
)

// rateAxis holds the configurable wpm bounds used for the SSIP-wire rate axis.
// The defaults (80/175/450) match the historical hardcoded mapping; operators
// can override them to match speech-dispatcher's espeak-ng module
// (EspeakMinRate/EspeakNormalRate/EspeakMaxRate, e.g. 375/500/1500).
type rateAxis struct {
	min    int
	normal int
	max    int
}

var defaultRateAxis = rateAxis{min: espeakRateMin, normal: espeakRateDef, max: espeakRateMax}

// mapParams projects the SSIP-wire (-100..100, 0=default) rate/pitch/volume onto
// espeak-ng's native units using the default rate bounds and default range
// baseline (wire pitch_range 0 → espeakRANGE 50). The result is fully clamped
// into espeak-ng's domain.
func mapParams(wireRate, wirePitch, wireVolume int32) nativeParams {
	return mapParamsWithRate(wireRate, wirePitch, wireVolume, defaultRateAxis)
}

// mapParamsWithRate is mapParams with explicit wpm rate bounds.
func mapParamsWithRate(wireRate, wirePitch, wireVolume int32, rate rateAxis) nativeParams {
	return mapParamsForRequest(wireRate, wirePitch, wireVolume, 0, rate, defaultPitchRangeBaseline)
}

// mapParamsForRequest maps all four SSIP per-request wire scalars onto native
// espeak-ng parameters. Pitch range uses speech-dispatcher's formula around
// pitchRangeBaseline (default 50):
//
//	wire < 0: (wire+100)*baseline/100   (-100 → 0, 0 → baseline)
//	wire >= 0: baseline + wire*(100-baseline)/100  (100 → 100)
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
// empty string returns the plugin config default. "most" approximates "some"
// exactly like upstream speech-dispatcher's espeak module.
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

// mapCapLetRecogn maps the SSIP SET CAP_LET_RECOGN token onto espeakCAPITALS:
// none → pitch rise (capitalPitchRise, coerced away from the reserved 1/2
// values), spell → 2, icon → 1. Empty returns the plugin config default.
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
// espeak_SetVoiceByProperties selector fields, matching upstream
// speech-dispatcher's espeak module exactly.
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
		// span over (-100, 0): min..def. fraction = (100+wire)/100 of (def-min)
		// above min, i.e. def - (-wire)/100*(def-min).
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
