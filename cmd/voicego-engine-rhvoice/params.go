package main

import (
	"log/slog"
	"sync/atomic"
)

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

// mapPunctuation maps the SSIP SET PUNCTUATION token onto RHVoice's native
// punctuation enum; the empty string preserves the plugin config default.
// "most" approximates "some" (RHVoice has no separate most level).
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

// mapCapLetRecogn maps the SSIP SET CAP_LET_RECOGN token onto RHVoice's native
// capitals enum; the empty string preserves the plugin config default.
func mapCapLetRecogn(token string, cfgDefault int) int {
	switch token {
	case "":
		return cfgDefault
	case "none":
		return capsOff
	case "spell":
		return capsWord
	case "icon":
		return capsSound
	default:
		return cfgDefault
	}
}

// mapVoiceType maps a symbolic SSIP VOICE_TYPE token onto the RHVoice gender
// filter + ordinal among matching-gender voices + child flag. RHVoice's
// catalogue exposes gender but no age metadata; child_* therefore selects the
// first matching-gender voice (caller logs a one-time WARN).
func mapVoiceType(token string) (gender string, ordinal int, child bool, ok bool) {
	switch token {
	case "male1":
		return "male", 0, false, true
	case "male2":
		return "male", 1, false, true
	case "male3":
		return "male", 2, false, true
	case "female1":
		return "female", 0, false, true
	case "female2":
		return "female", 1, false, true
	case "female3":
		return "female", 2, false, true
	case "child_male":
		return "male", 0, true, true
	case "child_female":
		return "female", 0, true, true
	}
	return "", 0, false, false
}

// expandSpellingText pre-expands plain text for SSIP SPELLING by separating
// every non-whitespace rune with a space (RHVoice's sentence pipeline has no
// portable say-as implementation to verify here). Word/whitespace boundaries
// are preserved. Callers skip this for SSML input.
func expandSpellingText(text string) string {
	if text == "" {
		return ""
	}
	out := make([]rune, 0, len([]rune(text))*2)
	for _, r := range text {
		out = append(out, r)
		if r != ' ' && r != '\t' && r != '\n' && r != '\r' {
			out = append(out, ' ')
		}
	}
	return string(out)
}

// unsupportedKnobWarner emits at most one WARN per process for each
// approximation/unimplemented RHVoice parameter.
type unsupportedKnobWarner struct {
	pitchRangeWarned atomic.Bool
	childAgeWarned   atomic.Bool
	voiceTypeWarned  atomic.Bool
}

func (w *unsupportedKnobWarner) warnPitchRange(logger *slog.Logger, reqRange int32) {
	if logger == nil || reqRange == 0 {
		return
	}
	if w.pitchRangeWarned.CompareAndSwap(false, true) {
		logger.Warn("rhvoice: PITCH_RANGE is not supported by RHVoice; request value accepted as no-op",
			"engine", engineName, "pitch_range", reqRange)
	}
}

func (w *unsupportedKnobWarner) warnChildAge(logger *slog.Logger, voiceType string) {
	if logger == nil {
		return
	}
	if w.childAgeWarned.CompareAndSwap(false, true) {
		logger.Warn("rhvoice: child voice types have no age metadata; selecting the first matching-gender voice",
			"engine", engineName, "voice_type", voiceType)
	}
}

func (w *unsupportedKnobWarner) warnVoiceTypeUnresolved(logger *slog.Logger, lang, voiceType string) {
	if logger == nil {
		return
	}
	if w.voiceTypeWarned.CompareAndSwap(false, true) {
		logger.Warn("rhvoice: no catalogue voice matched voice_type; falling back to default voice",
			"engine", engineName, "language", lang, "voice_type", voiceType)
	}
}
