package main

import (
	"log/slog"
	"math"
	"strings"
	"sync/atomic"
)

// SSIP wire parameter mapping: voicegod forwards rate/pitch/volume verbatim on
// the -100..100 scale (0 = engine default); the plugin owns the mapping to
// native units and clamps, never errors, on out-of-range values.
//
// Native domains (include/largo_tts.h; values are clamped engine-side):
//   - rate:   speech-speed multiplier, 1.0 = reference, engine clamp [0.4, 4.0].
//     Mapped across the SSIP band: -100 -> 0.5x, -50 -> 0.75x, 0 -> 1.0x,
//     +50 -> 2.5x, +100 -> 4.0x (WSOLA duration scales ~1/rate).
//   - pitch:  F0 multiplier, 1.0 = reference, engine clamp [0.5, 2.0]. Explicit
//     wire pitch maps to +-6 semitones: -100 -> 0.707x, 0 -> 1.0x, +100 -> 1.414x.
//   - volume: linear output gain, 1.0 = default, engine clamp [0.0, 4.0]:
//     -100 -> 0.0 (mute), 0 -> 1.0, +100 -> 2.0 (+6 dB).
//   - tone:   engine spectral tilt [-1.0, 1.0], 0.0 neutral. The SSIP wire has
//     no tone field; configured per engine (`tone`) and per voice
//     (`[voice_tones]`).
//   - timbre presets/personas and style overrides: config-level engine
//     parameters (`default_preset`, `[voice_presets]`, and the optional style
//     fields); the SSIP wire has no preset/style field. Presets are resolved
//     and validated against the engine's canonical list and aliases.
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

	// pitchHalfRangeSemitones at wire +-100; exponent is wire * half / (100*12).
	pitchHalfRangeSemitones = 6.0

	volumeMin = 0.0
	volumeDef = 1.0
	volumeMax = 2.0

	toneMin = -1.0
	toneDef = 0.0
	toneMax = 1.0
)

// presetNames lists the engine timbre presets (mirrors
// largo_tts_preset_names; a native test checks they stay identical).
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
	Rate     float32
	Pitch    float32
	PitchSet bool
	Volume   float32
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
	p := nativeParams{
		Rate:   float32(mapSignedFloat(wireRate, rateMin, rateDef, rateMax)),
		Volume: float32(mapSignedFloat(wireVolume, volumeMin, volumeDef, volumeMax)),
	}
	if w := clampWire(wirePitch); w != 0 {
		exp := float64(w) * pitchHalfRangeSemitones / 1200.0
		p.Pitch = float32(math.Exp2(exp))
		p.PitchSet = true
	}
	return p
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
		logger.Warn("largo: PUNCTUATION is not supported by the engine; request value accepted as no-op", "engine", engineName, "punctuation", punctuation)
	}
	if capLet != "" && capLet != "none" && w.capLetWarn.CompareAndSwap(false, true) {
		logger.Warn("largo: CAP_LET_RECOGN is not supported by the engine; request value accepted as no-op", "engine", engineName, "cap_let_recogn", capLet)
	}
	if pitchRange != 0 && w.pitchRangeWarn.CompareAndSwap(false, true) {
		logger.Warn("largo: PITCH_RANGE is not supported by the engine; request value accepted as no-op", "engine", engineName, "pitch_range", pitchRange)
	}
	if voiceType != "" && w.voiceTypeWarn.CompareAndSwap(false, true) {
		logger.Warn("largo: VOICE_TYPE selection is not supported by the engine; request value accepted as no-op", "engine", engineName, "voice_type", voiceType)
	}
	if spelling && w.spellingWarn.CompareAndSwap(false, true) {
		logger.Warn("largo: SPELLING is not supported by the engine; request value accepted as no-op", "engine", engineName)
	}
}
