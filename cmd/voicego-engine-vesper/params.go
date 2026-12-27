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
// Native domains (vesper_tts.h):
//   - rate:   speech-speed multiplier, default 1.0, engine range [0.5, 4.0]
//     (real TD-PSOLA time scaling of phone and pause durations). Mapped from
//     SSIP signed wire -100..100 (0 = default): -100 -> 0.5x, -50 -> 0.75x,
//     0 -> 1.0x (natural pace), +50 -> 2.5x, +100 -> 4.0x. An external 0..100
//     scale with 50 = neutral maps first via wire=(value-50)*2:
//     50 -> 0 -> 1.0x, 0 -> -100 -> 0.5x, 100 -> +100 -> 4.0x.
//   - pitch:  pitch shift in semitones, engine range [-12, 12], default 0.
//     Mapped linearly: -100 -> -6, 0 -> 0, +100 -> +6 semitones.
//   - tone:   spectral tilt [-1.0, 1.0], 0.0 neutral (config-supplied; SSIP
//     wire and SynthRequest have no tone field).
//   - persona: native timbre preset name (config-supplied; default neutral).
//   - breath: aspiration amount in [0, 1] (config-supplied; default 0).
//   - formant_scale: 0/1.0 natural or [0.7, 1.5] (config-supplied).
//   - volume: linear output gain applied when VESPER_TTS_PARAM_VOLUME_SET is
//     set: -100 -> 0.0 (mute), 0 -> 1.0, +100 -> 2.0 (+6 dB).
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

	toneMin = -1.0
	toneMax = 1.0

	volumeMin = 0.0
	volumeDef = 1.0
	volumeMax = 2.0
)

// personaNames lists the engine's native timbre personas (mirrors
// vesper_tts_persona_names in the engine C ABI).
var personaNames = []string{
	"neutral", "warm", "bright", "soft", "young", "deep", "radio", "resonant",
	"whisper", "velvet", "warmbreath", "softlow", "older", "breath", "open",
}

// personaAliases mirrors the engine's accepted persona/preset aliases.
var personaAliases = map[string]string{
	"default":     "neutral",
	"none":        "neutral",
	"normal":      "neutral",
	"youthful":    "young",
	"smooth":      "velvet",
	"warm+breath": "warmbreath",
	"warm-breath": "warmbreath",
	"warm_breath": "warmbreath",
	"soft+low":    "softlow",
	"soft-low":    "softlow",
	"soft_low":    "softlow",
}

func validPersona(name string) bool {
	for _, p := range personaNames {
		if p == name {
			return true
		}
	}
	return false
}

// normalizePersona maps a canonical persona name or an engine alias to its
// canonical name. Empty means neutral. ok is false for unknown names.
func normalizePersona(name string) (string, bool) {
	p := strings.ToLower(strings.TrimSpace(name))
	if p == "" {
		return "neutral", true
	}
	if canonical, ok := personaAliases[p]; ok {
		return canonical, true
	}
	if validPersona(p) {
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
		logger.Warn("vesper: PUNCTUATION is not supported by the engine; request value accepted as no-op", "engine", engineName, "punctuation", punctuation)
	}
	if capLet != "" && capLet != "none" && w.capLetWarn.CompareAndSwap(false, true) {
		logger.Warn("vesper: CAP_LET_RECOGN is not supported by the engine; request value accepted as no-op", "engine", engineName, "cap_let_recogn", capLet)
	}
	if pitchRange != 0 && w.pitchRangeWarn.CompareAndSwap(false, true) {
		logger.Warn("vesper: PITCH_RANGE is not supported by the engine; request value accepted as no-op", "engine", engineName, "pitch_range", pitchRange)
	}
	if voiceType != "" && w.voiceTypeWarn.CompareAndSwap(false, true) {
		logger.Warn("vesper: VOICE_TYPE selection is not supported by the engine; request value accepted as no-op", "engine", engineName, "voice_type", voiceType)
	}
	if spelling && w.spellingWarn.CompareAndSwap(false, true) {
		logger.Warn("vesper: SPELLING is not supported by the engine; request value accepted as no-op", "engine", engineName)
	}
}
