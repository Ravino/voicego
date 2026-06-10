package main

// Param mapping (D-V2-1): the plugin OWNS the SSIP-wire → native mapping;
// voicegod forwards the wire values VERBATIM. The wire scale is SSIP's
// -100..100 with 0 = the engine's default (SPEC_V2 §1.7) — the SAME wire
// contract the espeak-ng plugin maps, NOT the Phase-4 monolith's 0..100 scale
// (so this is a fresh derivation against the v2 wire, mirroring the espeak-ng
// plugin's mapSigned shape, with RHVoice's native domain).
//
// RHVoice native domains (RHVoice.h RHVoice_synth_params): absolute_rate,
// absolute_pitch, absolute_volume are NORMALISED relative scales in [-1, 1]
// with 0 == the voice's own default (the header: "The values must be between
// -1 and 1."). The wire is symmetric about 0 too, so the mapping is the clean
// linear map wire/100 → native, with wire 0 landing exactly on 0.0 (the voice
// default), wire -100 on -1.0, wire +100 on +1.0. Values outside -100..100
// saturate (clamp), never error.
const (
	rhRateMin = -1.0
	rhRateDef = 0.0
	rhRateMax = 1.0

	rhPitchMin = -1.0
	rhPitchDef = 0.0
	rhPitchMax = 1.0

	rhVolumeMin = -1.0
	rhVolumeDef = 0.0
	rhVolumeMax = 1.0
)

// rhNativeParams are RHVoice's per-message params in native units, the output of
// mapParams. Each field is already clamped into RHVoice's [-1, 1] domain.
type rhNativeParams struct {
	Rate   float64
	Pitch  float64
	Volume float64
}

// mapParams projects the SSIP-wire (-100..100, 0=default) rate/pitch/volume onto
// RHVoice's native [-1, 1] units. The result is fully clamped into RHVoice's
// domain. Because both scales are symmetric about their default, this is the
// linear map wire/100 with saturation, mirroring the espeak-ng plugin's
// mapSigned but in float space (RHVoice takes doubles, not ints).
func mapParams(wireRate, wirePitch, wireVolume int32) rhNativeParams {
	return rhNativeParams{
		Rate:   mapSignedFloat(wireRate, rhRateMin, rhRateDef, rhRateMax),
		Pitch:  mapSignedFloat(wirePitch, rhPitchMin, rhPitchDef, rhPitchMax),
		Volume: mapSignedFloat(wireVolume, rhVolumeMin, rhVolumeDef, rhVolumeMax),
	}
}

// mapSignedFloat maps a signed wire scalar (-100..100, 0=default) onto [min, max]
// with 0 landing on def. Negative wire interpolates [min, def]; positive
// interpolates [def, max]; out-of-range wire saturates. RHVoice's symmetric
// [-1, 0, +1] domain makes this a straight wire/100 scaling, but the
// piecewise form keeps it correct for any future asymmetric override.
func mapSignedFloat(wire int32, minV, def, maxV float64) float64 {
	switch {
	case wire <= -100:
		return minV
	case wire >= 100:
		return maxV
	case wire == 0:
		return def
	case wire < 0:
		// fraction of the way from def down to min.
		return def + (def-minV)*float64(wire)/100
	default: // wire > 0
		return def + (maxV-def)*float64(wire)/100
	}
}
