package main

import (
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config is the rhvoice plugin's OWN config schema (SPEC_V2 §4.6, §5.2 — the
// plugin owns its config entirely; voicegod never parses this). It is read from
// the path in VOICEGO_PLUGIN_CONFIG as TOML. Every field is optional with a
// documented default so an empty/absent file yields a working engine on the
// default RHVoice data location.
type Config struct {
	// DataPath is the RHVoice voice-pack root (the dir holding voices/ +
	// languages/), passed to the RHVoice TTS engine config. The catalog data
	// asset installs it under the plugin data directory; on Debian it is
	// /usr/share/RHVoice. Empty selects the wrapper's default location.
	DataPath string `toml:"data_path"`

	// DefaultVoice is the RHVoice voice-profile name loaded when a SynthRequest
	// carries no voice (e.g. "Irina", "Aleksandr"). Empty leaves RHVoice to pick
	// its own default. The owner's suggested default is a Russian voice (Irina).
	DefaultVoice string `toml:"default_voice"`

	// DefaultLanguage is advertised + used as the fallback wire language when a
	// request omits both voice and language. Empty leaves it unset.
	DefaultLanguage string `toml:"default_language"`

	// Punctuation maps to RHVoice_punctuation_mode:
	// "default"|"none"|"some"|"all". Empty/"default" lets RHVoice decide.
	// Unlike espeak-ng (Finding-1 EINVAL), RHVoice honours these per message.
	Punctuation string `toml:"punctuation"`

	// Capitals maps to RHVoice_capitals_mode:
	// "default"|"off"|"word"|"pitch"|"sound". Empty/"default" lets RHVoice
	// decide. Applies to reading-by-characters.
	Capitals string `toml:"capitals"`
}

// parsedConfig is the validated, type-converted config the engine consumes. The
// punctuation/capitals strings are resolved to RHVoice native enum ints once.
type parsedConfig struct {
	dataPath           string
	defaultVoice       string
	defaultLanguage    string
	punctuation        int    // RHVoice_punctuation_mode native value
	defaultPunctuation string // canonical wire token, "" for native "default" (v1.3)
	capitals           int    // RHVoice_capitals_mode native value
}

// RHVoice native punctuation modes (RHVoice_common.h RHVoice_punctuation_mode).
const (
	punctDefault = 0 // RHVoice_punctuation_default
	punctNone    = 1 // RHVoice_punctuation_none
	punctAll     = 2 // RHVoice_punctuation_all
	punctSome    = 3 // RHVoice_punctuation_some
)

// RHVoice native capitals modes (RHVoice_common.h RHVoice_capitals_mode).
const (
	capsDefault = 0 // RHVoice_capitals_default
	capsOff     = 1 // RHVoice_capitals_off
	capsWord    = 2 // RHVoice_capitals_word
	capsPitch   = 3 // RHVoice_capitals_pitch
	capsSound   = 4 // RHVoice_capitals_sound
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
	p := &parsedConfig{
		dataPath:        c.DataPath,
		defaultVoice:    c.DefaultVoice,
		defaultLanguage: c.DefaultLanguage,
	}
	switch strings.ToLower(strings.TrimSpace(c.Punctuation)) {
	case "", "default":
		p.punctuation = punctDefault
		p.defaultPunctuation = "" // native default maps to empty/unspecified (host reports none)
	case "none":
		p.punctuation = punctNone
		p.defaultPunctuation = "none"
	case "all":
		p.punctuation = punctAll
		p.defaultPunctuation = "all"
	case "some":
		p.punctuation = punctSome
		p.defaultPunctuation = "some"
	default:
		return nil, fmt.Errorf("%w: punctuation %q (want default|none|some|all)", ErrConfig, c.Punctuation)
	}
	switch strings.ToLower(strings.TrimSpace(c.Capitals)) {
	case "", "default":
		p.capitals = capsDefault
	case "off":
		p.capitals = capsOff
	case "word":
		p.capitals = capsWord
	case "pitch":
		p.capitals = capsPitch
	case "sound":
		p.capitals = capsSound
	default:
		return nil, fmt.Errorf("%w: capitals %q (want default|off|word|pitch|sound)", ErrConfig, c.Capitals)
	}
	return p, nil
}
