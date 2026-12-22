package main

import (
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config is the classic espeak plugin's OWN config schema (SPEC_V2 §4.6, §5.2 —
// the plugin owns its config entirely; voicegod never parses this). It is read
// from the path in VOICEGO_PLUGIN_CONFIG as TOML. Every field is optional with a
// documented default so an empty/absent file yields a working engine on the
// default espeak data location.
type Config struct {
	// VoiceDataPath is passed to espeak_Initialize's `path` argument, which
	// APPENDS "espeak-data" — so this must be the PARENT directory that CONTAINS
	// espeak-data, NOT the espeak-data dir itself. On THIS host the data lives at
	// /usr/lib/x86_64-linux-gnu/espeak-data, so the value is
	// /usr/lib/x86_64-linux-gnu (DISTINCT from espeak-ng-data). Empty selects
	// libespeak's compiled-in default location. (This differs from espeak-ng,
	// whose InitializePath takes the espeak-ng-data dir directly.)
	VoiceDataPath string `toml:"voice_data_path"`

	// DefaultVoice is the classic espeak catalog voice name loaded when a
	// SynthRequest carries no voice (e.g. "default" for en, "russian" for ru).
	// Whitespace in the configured value is normalized to the catalog form
	// (runs -> "_", ends trimmed) so `voicegod -lint` default-voice membership
	// matches ListVoices. Empty keeps classic espeak's built-in default.
	DefaultVoice string `toml:"default_voice"`

	// DefaultLanguage is advertised + used as the fallback wire language when a
	// request omits both voice and language. Empty leaves it unset.
	DefaultLanguage string `toml:"default_language"`

	// BuflenMS is classic espeak's internal synth chunk size passed to
	// espeak_Initialize. Default 0 → espeak's own default.
	BuflenMS int `toml:"buflen_ms"`

	// WordGap is the inter-word gap in 10ms units (espeakWORDGAP). 0 = default.
	WordGap int `toml:"word_gap"`

	// Punctuation maps to espeakPUNCTUATION: "none"|"all"|"some". Empty = none
	// (espeak default). "some" uses the engine's punctuation list. UNLIKE
	// espeak-ng 1.52 (which rejects this parameter), classic espeak accepts it.
	Punctuation string `toml:"punctuation"`

	// Capitals maps to espeakCAPITALS: 0=none, 1=sound, 2=spelling, >2 = pitch
	// raise by that amount. Default 0. Used when the client has NOT issued SET
	// CAP_LET_RECOGN; an explicit SET overrides it.
	Capitals int `toml:"capitals"`

	// CapitalPitchRise is the espeakCAPITALS value used for SET CAP_LET_RECOGN
	// none (pitch-raise amount in Hz; upstream default 800). Values 1 or 2
	// collide with the icon/spell enums and are coerced to 0.
	CapitalPitchRise int `toml:"capital_pitch_rise"`

	// PitchRangeBaseline is the native espeakRANGE value that SSIP PITCH_RANGE
	// wire 0 maps to (0..100, default 50).
	PitchRangeBaseline int `toml:"pitch_range_baseline"`

	// SoundIconsDir is the optional directory searched for SOUND_ICON files
	// (<dir>/<name>.wav or .ogg). Empty/missing speaks the icon name as text.
	SoundIconsDir string `toml:"sound_icons_dir"`

	// RateMin/RateNormal/RateMax are the wpm bounds for the SSIP-wire rate
	// axis, matching speech-dispatcher's espeak module config
	// (EspeakMinRate/EspeakNormalRate/EspeakMaxRate). Defaults when absent:
	// 80/175/450 (libespeak's built-in bounds). Validation: each in 1..3000,
	// min <= normal <= max.
	RateMin    int `toml:"rate_min"`
	RateNormal int `toml:"rate_normal"`
	RateMax    int `toml:"rate_max"`
}

// parsedConfig is the validated, type-converted config the engine consumes.
type parsedConfig struct {
	voiceDataPath      string
	defaultVoice       string
	defaultLanguage    string
	buflenMS           int
	wordGap            int
	punctuation        int    // espeakPUNCTUATION native value
	defaultPunctuation string // canonical wire token reported as EngineInfo.default_punctuation
	capitals           int
	capitalPitchRise   int
	pitchRangeBaseline int
	soundIconsDir      string
	rateAxis           rateAxis
}

// classic espeak native PUNCTUATION values (speak_lib.h espeak_PUNCT_TYPE).
const (
	punctNone = 0
	punctAll  = 1
	punctSome = 2
)

// loadConfig reads + parses the plugin config from path (the
// VOICEGO_PLUGIN_CONFIG value). An empty path yields all defaults so the plugin
// is runnable with no config. A present-but-broken file is an init error that
// must prevent the handshake (main exits before Serve).
func loadConfig(path string) (*parsedConfig, error) {
	c := Config{}
	defined := map[string]bool{}
	if path != "" {
		md, err := toml.DecodeFile(path, &c)
		if err != nil {
			return nil, fmt.Errorf("%w: parsing %q: %w", ErrConfig, path, err)
		}
		defined["rate_min"] = md.IsDefined("rate_min")
		defined["rate_normal"] = md.IsDefined("rate_normal")
		defined["rate_max"] = md.IsDefined("rate_max")
		defined["capital_pitch_rise"] = md.IsDefined("capital_pitch_rise")
		defined["pitch_range_baseline"] = md.IsDefined("pitch_range_baseline")
	}
	return c.normalize(defined)
}

// Rate bounds accepted by normalize: classic espeak shares espeak-ng's
// configurable rate scale, so the ceiling is deliberately generous (3000 wpm).
const (
	rateWPMFloor = 1
	rateWPMCeil  = 3000
)

func (c Config) normalize(defined map[string]bool) (*parsedConfig, error) {
	if c.BuflenMS < 0 {
		return nil, fmt.Errorf("%w: buflen_ms must be >= 0, got %d", ErrConfig, c.BuflenMS)
	}
	if c.WordGap < 0 {
		return nil, fmt.Errorf("%w: word_gap must be >= 0, got %d", ErrConfig, c.WordGap)
	}
	if c.Capitals < 0 {
		return nil, fmt.Errorf("%w: capitals must be >= 0, got %d", ErrConfig, c.Capitals)
	}
	capitalPitchRise := defaultCapitalPitchRise
	if defined["capital_pitch_rise"] {
		if c.CapitalPitchRise < 0 {
			return nil, fmt.Errorf("%w: capital_pitch_rise must be >= 0, got %d", ErrConfig, c.CapitalPitchRise)
		}
		capitalPitchRise = c.CapitalPitchRise
		if capitalPitchRise == 1 || capitalPitchRise == 2 {
			capitalPitchRise = 0
		}
	}
	pitchRangeBaseline := defaultPitchRangeBaseline
	if defined["pitch_range_baseline"] {
		if c.PitchRangeBaseline < 0 || c.PitchRangeBaseline > 100 {
			return nil, fmt.Errorf("%w: pitch_range_baseline must be in 0..100, got %d", ErrConfig, c.PitchRangeBaseline)
		}
		pitchRangeBaseline = c.PitchRangeBaseline
	}
	ra := defaultRateAxis
	if defined["rate_min"] {
		ra.min = c.RateMin
	}
	if defined["rate_normal"] {
		ra.normal = c.RateNormal
	}
	if defined["rate_max"] {
		ra.max = c.RateMax
	}
	for _, kv := range []struct {
		name string
		val  int
	}{{"rate_min", ra.min}, {"rate_normal", ra.normal}, {"rate_max", ra.max}} {
		if kv.val < rateWPMFloor || kv.val > rateWPMCeil {
			return nil, fmt.Errorf("%w: %s must be in %d..%d wpm, got %d", ErrConfig, kv.name, rateWPMFloor, rateWPMCeil, kv.val)
		}
	}
	if ra.min > ra.normal {
		return nil, fmt.Errorf("%w: rate_min (%d) must be <= rate_normal (%d)", ErrConfig, ra.min, ra.normal)
	}
	if ra.normal > ra.max {
		return nil, fmt.Errorf("%w: rate_normal (%d) must be <= rate_max (%d)", ErrConfig, ra.normal, ra.max)
	}
	p := &parsedConfig{
		voiceDataPath:      c.VoiceDataPath,
		defaultVoice:       sanitizeVoiceName(c.DefaultVoice),
		defaultLanguage:    c.DefaultLanguage,
		buflenMS:           c.BuflenMS,
		wordGap:            c.WordGap,
		capitals:           c.Capitals,
		capitalPitchRise:   capitalPitchRise,
		pitchRangeBaseline: pitchRangeBaseline,
		soundIconsDir:      strings.TrimSpace(c.SoundIconsDir),
		rateAxis:           ra,
	}
	switch strings.ToLower(strings.TrimSpace(c.Punctuation)) {
	case "", "none":
		p.punctuation = punctNone
		p.defaultPunctuation = "none"
	case "all":
		p.punctuation = punctAll
		p.defaultPunctuation = "all"
	case "some":
		p.punctuation = punctSome
		p.defaultPunctuation = "some"
	default:
		return nil, fmt.Errorf("%w: punctuation %q (want none|some|all)", ErrConfig, c.Punctuation)
	}
	return p, nil
}
