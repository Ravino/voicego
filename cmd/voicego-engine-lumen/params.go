package main

import (
	"log/slog"
	"strings"
	"sync/atomic"
)

// SSIP wire parameter mapping: voicegod forwards rate/pitch/volume verbatim on
// the -100..100 scale (0 = engine default); the plugin owns the mapping to
// native units and clamps, never errors, on out-of-range values.
//
// Native domains (lumen_tts.h):
//   - rate:   speech-speed multiplier, default 1.0, engine clamp [0.25, 8]
//     (1.0 natural pace; reliable range [0.25, 4.0]).
//     Mapped across the reliable band: -100 -> 0.5x, -50 -> 0.75x, 0 -> 1.0x,
//     +50 -> 2.5x, +100 -> 4.0x (matches the standard SSIP wire curve; an
//     external 0..100 UI with 50=neutral converts via wire=(value-50)*2).
//   - pitch:  pitch_semitones offset, engine clamp [-12, 12], default 0.
//     Mapped linearly: -100 -> -6, 0 -> 0, +100 -> +6 semitones.
//   - volume: linear output gain (0..4), applied when
//     LUMEN_TTS_PARAM_VOLUME_SET is set: -100 -> 0.0 (mute), 0 -> 1.0,
//     +100 -> 2.0 (+6 dB). The flag is always set so wire -100 mutes; engine
//     soft-ceiling keeps S16 output below full scale. Peak normalization is
//     opt-in via config normalize.
//   - tone and style/DSP/scheduling controls are config-level engine
//     parameters (see config.go); the SSIP wire has no tone/style field.
//
// Unsupported per-request hints (pitch_range, punctuation, cap_let_recogn,
// voice_type, spelling) are advertised false and accepted as no-ops with one
// WARN per process per knob.
const (
	wireMin = -100
	wireMax = 100

	rateMin = 0.5
	rateDef = 1.0
	rateMax = 4.0

	// pitchHalfRangeSemitones at wire ±100.
	pitchHalfRangeSemitones = 6.0

	toneMin = 0.5
	toneMax = 2.0

	volumeMin = 0.0
	volumeDef = 1.0
	volumeMax = 2.0
)

// presetNames lists the engine timbre presets (mirrors
// lumen_tts_preset_names; a native test checks they stay identical).
var presetNames = []string{
	"neutral", "warm", "bright", "soft", "young", "deep",
	"radio", "resonant", "whisper", "velvet", "warmbreath", "softlow",
}

func validPreset(name string) bool {
	for _, p := range presetNames {
		if p == name {
			return true
		}
	}
	return false
}

// presetAliases mirrors the engine's accepted preset/persona aliases.
var presetAliases = map[string]string{
	"none":        "neutral",
	"default":     "neutral",
	"youthful":    "young",
	"smooth":      "velvet",
	"warm+breath": "warmbreath",
	"warm-breath": "warmbreath",
	"warm_breath": "warmbreath",
	"soft+low":    "softlow",
	"soft-low":    "softlow",
	"soft_low":    "softlow",
}

// normalizePreset maps a canonical preset name or an engine alias to its
// canonical name. Empty means neutral. ok is false for unknown names.
func normalizePreset(name string) (string, bool) {
	p := strings.ToLower(strings.TrimSpace(name))
	if p == "" {
		return "neutral", true
	}
	if canonical, ok := presetAliases[p]; ok {
		return canonical, true
	}
	if validPreset(p) {
		return p, true
	}
	return "", false
}

// nativeParams is the mapped native-units payload derived from one SynthRequest.
type nativeParams struct {
	Rate   float32
	Pitch  float32 // semitones
	Volume float32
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

// mapParams projects rate/pitch/volume wire values onto native units.
func mapParams(wireRate, wirePitch, wireVolume int32) nativeParams {
	w := clampWire(wirePitch)
	return nativeParams{
		Rate:   float32(mapSignedFloat(wireRate, rateMin, rateDef, rateMax)),
		Pitch:  float32(float64(w) * pitchHalfRangeSemitones / 100.0),
		Volume: float32(mapSignedFloat(wireVolume, volumeMin, volumeDef, volumeMax)),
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
		logger.Warn("lumen: PUNCTUATION is not supported by the engine; request value accepted as no-op", "engine", engineName, "punctuation", punctuation)
	}
	if capLet != "" && capLet != "none" && w.capLetWarn.CompareAndSwap(false, true) {
		logger.Warn("lumen: CAP_LET_RECOGN is not supported by the engine; request value accepted as no-op", "engine", engineName, "cap_let_recogn", capLet)
	}
	if pitchRange != 0 && w.pitchRangeWarn.CompareAndSwap(false, true) {
		logger.Warn("lumen: PITCH_RANGE is not supported by the engine; request value accepted as no-op", "engine", engineName, "pitch_range", pitchRange)
	}
	if voiceType != "" && w.voiceTypeWarn.CompareAndSwap(false, true) {
		logger.Warn("lumen: VOICE_TYPE selection is not supported by the engine; request value accepted as no-op", "engine", engineName, "voice_type", voiceType)
	}
	if spelling && w.spellingWarn.CompareAndSwap(false, true) {
		logger.Warn("lumen: SPELLING is not supported by the engine; request value accepted as no-op", "engine", engineName)
	}
}
