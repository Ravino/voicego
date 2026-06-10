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

	// DefaultVoice is the classic espeak internal voice name loaded when a
	// SynthRequest carries no voice (e.g. "default" for en, "russian" for ru).
	// Empty keeps classic espeak's built-in default.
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
	// raise by that amount. Default 0. classic espeak accepts this parameter.
	Capitals int `toml:"capitals"`
}

// parsedConfig is the validated, type-converted config the engine consumes.
type parsedConfig struct {
	voiceDataPath   string
	defaultVoice    string
	defaultLanguage string
	buflenMS        int
	wordGap         int
	punctuation     int // espeakPUNCTUATION native value
	capitals        int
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
	if path != "" {
		if _, err := toml.DecodeFile(path, &c); err != nil {
			return nil, fmt.Errorf("%w: parsing %q: %w", ErrConfig, path, err)
		}
	}
	return c.normalize()
}

func (c Config) normalize() (*parsedConfig, error) {
	if c.BuflenMS < 0 {
		return nil, fmt.Errorf("%w: buflen_ms must be >= 0, got %d", ErrConfig, c.BuflenMS)
	}
	if c.WordGap < 0 {
		return nil, fmt.Errorf("%w: word_gap must be >= 0, got %d", ErrConfig, c.WordGap)
	}
	if c.Capitals < 0 {
		return nil, fmt.Errorf("%w: capitals must be >= 0, got %d", ErrConfig, c.Capitals)
	}
	p := &parsedConfig{
		voiceDataPath:   c.VoiceDataPath,
		defaultVoice:    c.DefaultVoice,
		defaultLanguage: c.DefaultLanguage,
		buflenMS:        c.BuflenMS,
		wordGap:         c.WordGap,
		capitals:        c.Capitals,
	}
	switch strings.ToLower(strings.TrimSpace(c.Punctuation)) {
	case "", "none":
		p.punctuation = punctNone
	case "all":
		p.punctuation = punctAll
	case "some":
		p.punctuation = punctSome
	default:
		return nil, fmt.Errorf("%w: punctuation %q (want none|some|all)", ErrConfig, c.Punctuation)
	}
	return p, nil
}
