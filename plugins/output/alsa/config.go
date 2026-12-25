package alsa

import (
	"fmt"

	"voicego/internal/pluginutil"
	"voicego/internal/sink"
)

// extraConfig is the typed view over OutputConfig.Extra for this sink.
// Per DESIGN_PHASE2.md §3.8: device is mandatory; the rest have safe
// defaults the operator can override.
type extraConfig struct {
	// Device is the ALSA PCM device name passed to snd_pcm_open AS-GIVEN
	// (e.g. "default", "plug:default", "hw:1,0"). The default device an
	// ordinary Linux app writes to is "default", which is already a
	// plug-equivalent on normal setups (system asound.conf), so the sink
	// does NOT wrap it with "plug:". If a user wants explicit plug they
	// write "plug:default" themselves. The backend opens the device as
	// given, then verifies it accepted the requested rate/channels; only
	// if a raw device snapped the geometry does it retry once with a
	// "plug:" prefix (see backend_alsa.go Open). Mandatory; the plugin
	// will not guess.
	Device string

	// PeriodUS is the target hardware period in microseconds. Backend
	// may snap to a nearby value. Default 10000 (10 ms).
	PeriodUS int

	// BufferUS is the target ring buffer in microseconds. Default
	// 30000 (30 ms).
	BufferUS int

	// MaxChunkFrames bounds the largest per-Write input chunk (frames) the
	// Variant C resample front-stage will see. It sizes the resampler's input
	// + output buffers ONCE at Open so process() stays zero-alloc on the hot
	// path. A chunk larger than this is rejected by the resampler rather than
	// reallocating. Default 65536 frames (matches the JACK sink).
	//
	// Why 65536, not 8192: voicego's engine lineup spans two PCM-emission
	// models. Callback-streaming engines (espeak-ng / rhvoice / classic espeak)
	// deliver tiny chunks per inner C callback (~600 samples at 22050 Hz);
	// 8192 was a generous ceiling for that model. Piper-VITS streams
	// PER-SENTENCE — `OfflineTts.GenerateWithCallback` fires the segment
	// callback ONCE per sentence, so a sentence's worth of 16 kHz PCM
	// (typically 21000–27000 samples; ~1.3–1.7 s of audio) arrives as a
	// SINGLE chunk. That overruns 8192 by ~3–8× and the resampler raises
	// "input N samples exceeds SRC capacity 8192", which voicegod turns into
	// 502 INTERNAL. The bug surfaced intermittently in the 4.14 listening
	// session (sherpa-onnx VITS noise_scale=0.667 randomises chunk size, so
	// roughly 40-60% of piper SPEAKs were affected on the owner's stack).
	// 65536 covers the worst-case per-sentence chunk with margin and is the
	// listening-session-verified value (20+ piper SPEAKs through each sink,
	// zero 502s — 4.14.1).
	//
	// Cost: ~512 KiB of C/Go scratch per sink (working buffer for the SRC's
	// float input + float output + S16 result, allocated ONCE at Open). Zero
	// per-call cost — `process()` checks the cap and returns an error rather
	// than reallocating, so small-chunk engines pay no steady-state penalty
	// for the larger ceiling.
	MaxChunkFrames int

	// HeadroomDB is the anti-clip attenuation applied to the S16LE PCM in
	// the writer's write path BEFORE the Variant-C resampler and before
	// snd_pcm_writei (ALSA_ARTIFACTS.md Artifact 1). espeak emits at
	// amplitude 200 (wire volume 100) → a ~0 dBFS rail-level signal with no
	// headroom; the (now float-domain) resampler's inter-sample peaks
	// overshoot that rail and saturate flat-topped when converted back to
	// S16LE → clicks. Attenuating by HeadroomDB BEFORE the resampler gives
	// it room to overshoot without hitting the int16 clamp; scaling after the
	// float→S16 conversion would be unable to undo clamp-induced flat tops.
	// Default 3.0 dB (×0.7079). A value of 0 disables scaling entirely (the
	// scale loop is bypassed → zero per-chunk overhead). Negative values are
	// rejected at parse time (boosting would make clipping worse).
	HeadroomDB float64
}

const (
	defaultPeriodUS       = 10000
	defaultBufferUS       = 30000
	defaultMaxChunkFrames = 65536

	// defaultHeadroomDB is the anti-clip attenuation applied on the ALSA
	// write path when "headroom_db" is unset: 3 dB (×0.7079) of headroom,
	// matching the float headroom JACK's libsamplerate SRC affords for free
	// (ALSA_ARTIFACTS.md §"ALSA vs JACK").
	defaultHeadroomDB = 3.0
)

// parseExtra extracts the typed extraConfig from sink.OutputConfig.Extra.
// Missing optional keys yield documented defaults. A missing/empty
// "device" key returns ErrDeviceMissing.
func parseExtra(cfg sink.OutputConfig) (extraConfig, error) {
	out := extraConfig{
		PeriodUS:       defaultPeriodUS,
		BufferUS:       defaultBufferUS,
		MaxChunkFrames: defaultMaxChunkFrames,
		HeadroomDB:     defaultHeadroomDB,
	}
	if cfg.Extra == nil {
		return out, fmt.Errorf("%w: cfg.Extra is nil", ErrDeviceMissing)
	}
	dev, _ := cfg.Extra["device"].(string)
	if dev == "" {
		return out, fmt.Errorf("%w: cfg.Extra[\"device\"] empty or missing", ErrDeviceMissing)
	}
	out.Device = dev

	if v, ok := pluginutil.ReadInt(cfg.Extra, "period_us"); ok {
		if v <= 0 {
			return out, fmt.Errorf("alsa: period_us must be > 0, got %d", v)
		}
		out.PeriodUS = v
	}
	if v, ok := pluginutil.ReadInt(cfg.Extra, "buffer_us"); ok {
		if v <= 0 {
			return out, fmt.Errorf("alsa: buffer_us must be > 0, got %d", v)
		}
		out.BufferUS = v
	}
	if v, ok := pluginutil.ReadInt(cfg.Extra, "max_chunk_frames"); ok {
		if v <= 0 {
			return out, fmt.Errorf("alsa: max_chunk_frames must be > 0, got %d", v)
		}
		out.MaxChunkFrames = v
	}
	if v, ok := readFloat(cfg.Extra, "headroom_db"); ok {
		if v < 0 {
			return out, fmt.Errorf("alsa: headroom_db must be >= 0, got %g", v)
		}
		out.HeadroomDB = v
	}
	return out, nil
}

// readFloat extracts a non-negative float from an OutputConfig.Extra-style
// map. TOML decodes float literals to float64; test code may construct
// int/int64 (e.g. headroom_db = 3) — those are accepted and widened.
// pluginutil.ReadInt deliberately rejects floats (sink schemas are otherwise
// integer-only), and the spec scopes this change to plugins/output/alsa/, so
// the float reader lives here rather than in pluginutil. Returns (0, false)
// when the key is absent or holds a non-numeric type.
func readFloat(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case int32:
		return float64(t), true
	}
	return 0, false
}
