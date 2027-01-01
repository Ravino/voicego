package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the piper-streaming plugin's OWN config schema (schema 1). It is
// read from the path in VOICEGO_PLUGIN_CONFIG as TOML. The schema deliberately
// exposes only the documented knobs from ADR-0020; everything else (LRU cap,
// streaming schedule and hybrid threshold guard rails) is owned by the
// external piper-streaming C ABI wrapper.
type Config struct {
	// ModelsPath is the directory scanned for split streaming voice bundles at
	// init. Each bundle is a subdirectory (or the root itself) containing
	// encoder.onnx, decoder.onnx, tokens.txt, one <voice>.onnx.json sidecar,
	// split.json and espeak-ng-data/. Empty searches the documented default
	// locations below; if none exists init fails.
	ModelsPath string `toml:"models_path"`

	// DefaultVoice is selected when a request carries neither voice nor
	// language. A non-empty value MUST be in the catalogue or init fails.
	DefaultVoice string `toml:"default_voice"`

	// DefaultLanguage is the fallback wire language when a request omits both
	// voice and language.
	DefaultLanguage string `toml:"default_language"`

	// NumThreads is the wrapper's inference thread count (ONNX Runtime
	// intra-op). <=0 selects the documented default (4).
	NumThreads int `toml:"num_threads"`

	// PreloadVoices explicitly warms the listed voices at init. Omitted means
	// the default/first catalogue voice under load="eager" (default), or no
	// warm voices under load="lazy". An empty list explicitly disables
	// preloading.
	PreloadVoices []string `toml:"preload_voices"`

	// Load is "eager" (default) or "lazy". Eager warms the configured default
	// voice (or the first catalogue voice) at init; lazy opens no model
	// sessions before the first SPEAK. Preload failures are non-fatal in both
	// modes.
	Load string `toml:"load"`
}

// modelsPathCandidates is the ordered list probed when ModelsPath is empty.
// The user XDG path is the primary install location. No /tmp scratch paths
// are included in production candidate discovery.
var modelsPathCandidates = buildModelsPathCandidates()

func buildModelsPathCandidates() []string {
	out := make([]string, 0, 3)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		out = append(out, home+"/.local/share/voicego/models-streaming")
	}
	out = append(out,
		"/usr/share/voicego/models-streaming",
		"/usr/local/share/voicego/models-streaming",
	)
	return out
}

// parsedConfig is the validated, type-converted config the engine consumes.
type parsedConfig struct {
	modelsPath      string
	defaultVoice    string
	defaultLanguage string
	numThreads      int

	preloadVoices []string
	// preloadDefault is true when load == "eager" and preload_voices was
	// omitted: the engine picks the configured default voice (or the first
	// catalogue voice) deterministically at init.
	preloadDefault bool
	load           string
}

// Documented defaults and internal constants.
const (
	defaultNumThreads = 4
	// defaultVoiceLRUCap is internal: four resident handles cover the common
	// bilingual screen-reader rotation without unbounded RSS.
	defaultVoiceLRUCap = 4
	// coldLoadGrace is the wall-clock budget for finishing a SPEAK that hit
	// the LRU cold-load path; the synth ignores request-context cancellation
	// during this grace unless a newer SPEAK supersedes it.
	coldLoadGrace = 3 * time.Second
)

// loadConfig reads and parses the plugin config. An empty path yields all
// defaults. A present-but-broken file is an init error.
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
		modelsPath:      strings.TrimSpace(c.ModelsPath),
		defaultVoice:    strings.TrimSpace(c.DefaultVoice),
		defaultLanguage: strings.TrimSpace(c.DefaultLanguage),
		numThreads:      c.NumThreads,
	}
	if p.numThreads <= 0 {
		p.numThreads = defaultNumThreads
	}
	switch strings.ToLower(strings.TrimSpace(c.Load)) {
	case "", "eager":
		p.load = "eager"
	case "lazy":
		p.load = "lazy"
	default:
		return nil, fmt.Errorf("%w: invalid load %q (want \"lazy\" or \"eager\")", ErrConfig, c.Load)
	}
	if c.PreloadVoices == nil {
		p.preloadDefault = p.load == "eager"
		p.preloadVoices = nil
	} else {
		p.preloadDefault = false
		p.preloadVoices = make([]string, 0, len(c.PreloadVoices))
		for _, v := range c.PreloadVoices {
			v = strings.TrimSpace(v)
			if v != "" {
				p.preloadVoices = append(p.preloadVoices, v)
			}
		}
	}
	return p, nil
}
