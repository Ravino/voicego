package espeak

import (
	"fmt"

	"voicego/internal/engine"
	"voicego/internal/pluginutil"
)

// extraConfig is the typed view over EngineConfig.Extra for this engine.
// Per DESIGN_PHASE2.md §2.12: all keys optional with documented
// defaults; nothing is mandatory.
type extraConfig struct {
	// BuflenMS is the espeak internal synth chunk size passed to
	// espeak_Initialize. Default 200 ms per architect §2.4.
	BuflenMS int

	// VoiceDataPath is the optional --path argument to
	// espeak_Initialize. Empty selects libespeak's compiled-in
	// default voice data location.
	VoiceDataPath string

	// Variant is an espeak "+variant" suffix appended on
	// SetVoiceByName when a request does not include its own.
	Variant string
}

const (
	defaultBuflenMS = 200
)

// parseExtra extracts extraConfig from EngineConfig.Extra. Missing
// keys yield documented defaults. Returns ErrConfig wrapped with the
// offending key when a present value has the wrong type.
func parseExtra(cfg engine.EngineConfig) (extraConfig, error) {
	out := extraConfig{
		BuflenMS: defaultBuflenMS,
	}
	if cfg.Extra == nil {
		return out, nil
	}
	if v, ok := pluginutil.ReadInt(cfg.Extra, "buflen_ms"); ok {
		if v <= 0 {
			return out, fmt.Errorf("%w: buflen_ms must be > 0, got %d", ErrConfig, v)
		}
		out.BuflenMS = v
	}
	if v, ok := pluginutil.ReadString(cfg.Extra, "voice_data_path"); ok {
		out.VoiceDataPath = v
	}
	if v, ok := pluginutil.ReadString(cfg.Extra, "variant"); ok {
		out.Variant = v
	}
	return out, nil
}

// defaultBounds is the espeak param-space per DESIGN_PHASE2.md §2.12.
// SSIP wire is 0..100; these are the engine-native ranges Normalize
// projects onto. Per-engine config.toml MAY override.
var defaultBounds = engine.ParamBounds{
	Rate:   engine.Range{Min: 80, Max: 450},
	Pitch:  engine.Range{Min: 0, Max: 99},
	Volume: engine.Range{Min: 0, Max: 200},
}

// resolveBounds returns the ParamBounds the engine should publish,
// preferring per-engine config overrides over the package defaults.
// A zero-valued Range in the config means "use default".
func resolveBounds(cfg engine.EngineConfig) engine.ParamBounds {
	out := defaultBounds
	if r := cfg.Bounds.Rate; r.Max > r.Min {
		out.Rate = r
	}
	if r := cfg.Bounds.Pitch; r.Max > r.Min {
		out.Pitch = r
	}
	if r := cfg.Bounds.Volume; r.Max > r.Min {
		out.Volume = r
	}
	return out
}
