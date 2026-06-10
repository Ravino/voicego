package main

import (
	"log/slog"
	"sync/atomic"
)

// Param mapping (D-V2-1): the plugin OWNS the SSIP-wire → native mapping;
// voicegod forwards the wire values VERBATIM. The wire scale is SSIP's
// -100..100 with 0 = the engine's default (SPEC_V2 §1.7).
//
// PIPER NATIVE DOMAIN — sherpa-onnx OfflineTts.GenerateWithCallback takes a
// SPEED float (~0.5..2.0 typical; 1.0 = model default). The wire is symmetric
// about 0 too, so the mapping is the clean linear map with saturation:
//
//	wire   0 → 1.0 (model default)
//	wire +100 → 2.0 (max ⇒ faster)
//	wire -100 → 0.5 (min ⇒ slower)
//
// PITCH is NOT SUPPORTED on the VITS surface. OfflineTts.GenerateWithCallback
// exposes no per-utterance pitch knob — the VITS acoustic model bakes timbre
// into its trained prior, so a pitch shift would require an external time-
// domain processor (sonic, rubberband). The plugin ACCEPTS a non-zero wire
// pitch to keep clients (Orca) working — a Validate-time rejection on a
// basic SSIP knob would be hostile — and logs a one-time per-process WARN
// so the operator sees the limitation in the journal once.
//
// VOLUME is supported at the PLUGIN level by a linear gain applied to the
// VITS float32 samples BEFORE conversion to S16LE (see engine.go
// float32ToS16LEGain). sherpa's API has no internal volume knob, but
// gain-on-PCM is the operationally identical control — louder/quieter by
// the requested factor. Mapping: wire 0 → gain 1.0 (no change), wire -100
// → 0.0 (silent), wire +100 → 2.0 (+6 dB). Clipping on amplify is hard-
// clamped at int16 conversion (the existing safety in float32ToS16LE),
// which is acceptable for a screen-reader voice — occasional clip beats
// silent-when-asked-to-be-loud.
const (
	piperSpeedMin = 0.5
	piperSpeedDef = 1.0
	piperSpeedMax = 2.0

	piperGainMin = 0.0
	piperGainDef = 1.0
	piperGainMax = 2.0
)

// piperNativeParams is the native-units payload mapParams returns.
//   - Speed: handed verbatim to OfflineTts.GenerateWithCallback.
//   - Gain:  linear multiplier applied to each float32 sample in the
//     synth callback (engine.go float32ToS16LEGain). 1.0 is identity.
//   - PitchSeen: latch for the once-per-process unsupported-pitch WARN.
//
// VolumeSeen was removed in v2.0.4 when the plugin-side gain shipped:
// volume is no longer "unsupported", so the WARN it used to fire was
// no longer accurate.
type piperNativeParams struct {
	Speed     float32
	Gain      float32
	PitchSeen bool
}

// mapParams projects the SSIP-wire rate/pitch/volume onto piper's native
// payload: rate → Speed (sherpa knob), volume → Gain (plugin-side PCM
// scaler), pitch → PitchSeen flag for the once-only WARN. mapParams itself
// never logs.
func mapParams(wireRate, wirePitch, wireVolume int32) piperNativeParams {
	return piperNativeParams{
		Speed:     float32(mapSignedFloatPiper(wireRate, piperSpeedMin, piperSpeedDef, piperSpeedMax)),
		Gain:      float32(mapSignedFloatPiper(wireVolume, piperGainMin, piperGainDef, piperGainMax)),
		PitchSeen: wirePitch != 0,
	}
}

// mapSignedFloatPiper maps a signed wire scalar (-100..100, 0=default) onto
// [minV, maxV] with 0 landing on def. Negative wire interpolates [minV, def];
// positive interpolates [def, maxV]; out-of-range wire saturates.
func mapSignedFloatPiper(wire int32, minV, def, maxV float64) float64 {
	switch {
	case wire <= -100:
		return minV
	case wire >= 100:
		return maxV
	case wire == 0:
		return def
	case wire < 0:
		return def + (def-minV)*float64(wire)/100
	default: // wire > 0
		return def + (maxV-def)*float64(wire)/100
	}
}

// unsupportedKnobWarner emits at most ONE warning per process for pitch,
// so a client (Orca) that keeps sending non-zero pitch does not flood the
// journal. v2.0.4 removed the volume latch — volume is now supported via
// plugin-side PCM gain, so it no longer warrants an unsupported-knob WARN.
type unsupportedKnobWarner struct {
	pitchWarned atomic.Bool
}

// warnIfSeen logs once-per-process for unsupported knobs that np reports
// seeing. logger may be nil (then this is a no-op). v2.0.4: only pitch is
// guarded; volume is supported via Gain on the float32 PCM.
func (w *unsupportedKnobWarner) warnIfSeen(logger *slog.Logger, np piperNativeParams) {
	if logger == nil {
		return
	}
	if np.PitchSeen && w.pitchWarned.CompareAndSwap(false, true) {
		logger.Warn("piper: pitch parameter is not supported by sherpa-onnx OfflineTts (VITS bakes timbre); request value accepted as no-op",
			"engine", engineName)
	}
}
