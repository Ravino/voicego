package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	enginesdk "voicego/pkg/sdk/engine"
)

// config is the plugin's OWN config schema (VOICEGO_PLUGIN_CONFIG); voicegod
// never parses this file. Every key is optional.
type config struct {
	// DataPath is the engine data root (voice packs under <data_path>/<pack>
	// and optional dictionaries under <data_path>/dicts). Empty resolves to
	// $XDG_DATA_HOME/voicego/engines/kadet/data.
	DataPath string `toml:"data_path"`

	// VoicesDir overrides the voices root scanned for voice packs. Empty
	// resolves to KADET_VOICES_DIR, KADET_VOICE_DIR, VOICEGO_VOICES_DIR, then
	// DataPath.
	VoicesDir string `toml:"voices_dir"`

	// DictPath is an optional dictionary file or directory passed as
	// params.dict_path. Empty probes the bundled dicts/ directory beside the
	// binary, <DataPath>/dicts, $XDG_DATA_HOME/voicego/dicts and
	// ~/.local/share/voicego/dicts, or KADET_DICT_DIR when set.
	DictPath string `toml:"dict_path"`

	// DictDir is an accepted alias for DictPath; set at most one of them.
	DictDir string `toml:"dict_dir"`

	// DefaultVoice is the pack id used when a request carries no voice. Empty
	// selects egor when installed, then the first installed pack.
	DefaultVoice string `toml:"default_voice"`

	// EarlyStream documents that the engine streams PCM as soon as chunks are
	// finalized. Default true; the C ABI has no switch to disable streaming.
	EarlyStream bool `toml:"early_stream"`

	// ChunkSamples is the PCM callback chunk size requested from the engine
	// (default 1024; 256 is the low-latency setting; valid [64, 65536]).
	ChunkSamples int `toml:"chunk_samples"`

	// Native 0..100 engine grid defaults (speed 50, pitch 50, volume 100).
	Speed  int `toml:"speed"`
	Pitch  int `toml:"pitch"`
	Volume int `toml:"volume"`

	// Optional multiplicative factor overrides mapped to the 0..100 grid as
	// documented in the engine ABI:
	//   speed  = clamp(round(rate * 50), 0, 100)
	//   pitch  = clamp(round(50 + (pitch_scale - 1) * 250), 0, 100)
	//   volume = clamp(round(volume_scale * 100), 0, 100)
	Rate        *float64 `toml:"rate"`
	PitchScale  *float64 `toml:"pitch_scale"`
	VolumeScale *float64 `toml:"volume_scale"`

	// Language and Latin-variant frontend selection.
	Lang    string `toml:"lang"`
	Variant string `toml:"variant"`

	// Dictionary and frontend options passed through kadet_tts_params.
	DictOn            bool `toml:"dict_on"`
	Abbreviations     bool `toml:"abbreviations"`
	SinglePreposition bool `toml:"single_preposition"`
	PunctuationLevel  int  `toml:"punctuation_level"`
	NumberSize        int  `toml:"number_size"`
	WordPauseMs       int  `toml:"word_pause_ms"`
	CommaPauseMs      int  `toml:"comma_pause_ms"`
	DotPauseMs        int  `toml:"dot_pause_ms"`
}

const (
	defaultChunkSamplesKadet = 1024
	defaultWordPauseMs       = 10
	defaultCommaPauseMs      = 50
	defaultDotPauseMs        = 100
	defaultNumberSize        = 12
)

func defaultConfig() config {
	return config{
		EarlyStream:       true,
		ChunkSamples:      defaultChunkSamplesKadet,
		Speed:             50,
		Pitch:             50,
		Volume:            100,
		Lang:              "ru",
		Variant:           "latin",
		DictOn:            true,
		Abbreviations:     true,
		SinglePreposition: true,
		PunctuationLevel:  0,
		NumberSize:        defaultNumberSize,
		WordPauseMs:       defaultWordPauseMs,
		CommaPauseMs:      defaultCommaPauseMs,
		DotPauseMs:        defaultDotPauseMs,
	}
}

// loadConfig reads VOICEGO_PLUGIN_CONFIG when the host provided one and falls
// back to built-in defaults when it did not.
func loadConfig() (config, error) {
	data, err := enginesdk.ConfigBytes()
	if errors.Is(err, enginesdk.ErrNoConfig) {
		return resolveConfig(defaultConfig())
	}
	if err != nil {
		return config{}, err
	}
	cfg, err := parseConfig(string(data))
	if err != nil {
		return config{}, err
	}
	return resolveConfig(cfg)
}

// parseConfig parses TOML and validates every key, rejecting unknown keys so
// typos surface at spawn instead of being silently ignored. It does not touch
// the filesystem (resolveConfig does).
func parseConfig(text string) (config, error) {
	cfg := defaultConfig()
	md, err := toml.Decode(text, &cfg)
	if err != nil {
		return config{}, err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return config{}, fmt.Errorf("unknown kadet setting %s", undecoded[0])
	}
	return validateConfig(cfg)
}

func validateConfig(cfg config) (config, error) {
	cfg.DataPath = strings.TrimSpace(cfg.DataPath)
	cfg.VoicesDir = strings.TrimSpace(cfg.VoicesDir)
	cfg.DictPath = strings.TrimSpace(cfg.DictPath)
	cfg.DictDir = strings.TrimSpace(cfg.DictDir)
	cfg.DefaultVoice = strings.TrimSpace(cfg.DefaultVoice)
	cfg.Lang = strings.ToLower(strings.TrimSpace(cfg.Lang))
	cfg.Variant = strings.ToLower(strings.TrimSpace(cfg.Variant))
	for name, value := range map[string]string{
		"data_path": cfg.DataPath, "voices_dir": cfg.VoicesDir,
		"dict_path": cfg.DictPath, "dict_dir": cfg.DictDir,
		"default_voice": cfg.DefaultVoice,
	} {
		if strings.ContainsRune(value, 0) {
			return config{}, fmt.Errorf("%s must not contain NUL", name)
		}
	}
	if cfg.DictPath != "" && cfg.DictDir != "" {
		return config{}, errors.New("dict_path and dict_dir are mutually exclusive")
	}
	if cfg.ChunkSamples == 0 {
		cfg.ChunkSamples = defaultChunkSamplesKadet
	}
	if cfg.ChunkSamples < 64 || cfg.ChunkSamples > 65536 {
		return config{}, fmt.Errorf("chunk_samples %d out of range [64, 65536]", cfg.ChunkSamples)
	}
	if cfg.Lang == "" {
		cfg.Lang = "ru"
	}
	if cfg.Lang != "ru" && cfg.Lang != "uk" {
		return config{}, fmt.Errorf("lang %q is unsupported (available: ru, uk)", cfg.Lang)
	}
	if cfg.Variant == "" {
		cfg.Variant = "latin"
	}
	if cfg.Variant != "latin" && cfg.Variant != "pseudo" {
		return config{}, fmt.Errorf("variant %q is unsupported (available: latin, pseudo)", cfg.Variant)
	}
	for _, limit := range []struct {
		name          string
		value, lo, hi int
	}{
		{"speed", cfg.Speed, 0, 100},
		{"pitch", cfg.Pitch, 0, 100},
		{"volume", cfg.Volume, 0, 100},
		{"punctuation_level", cfg.PunctuationLevel, 0, 3},
		{"number_size", cfg.NumberSize, 0, 1000000},
		{"word_pause_ms", cfg.WordPauseMs, 0, 10000},
		{"comma_pause_ms", cfg.CommaPauseMs, 0, 10000},
		{"dot_pause_ms", cfg.DotPauseMs, 0, 10000},
	} {
		if limit.value < limit.lo || limit.value > limit.hi {
			return config{}, fmt.Errorf("%s %d out of range [%d, %d]", limit.name, limit.value, limit.lo, limit.hi)
		}
	}
	for _, f := range []struct {
		name     string
		v        *float64
		min, max float64
	}{
		{"rate", cfg.Rate, 0.2, 4.0},
		{"pitch_scale", cfg.PitchScale, 0.5, 2.0},
		{"volume_scale", cfg.VolumeScale, 0.0, 2.0},
	} {
		if f.v == nil {
			continue
		}
		if math.IsNaN(*f.v) || math.IsInf(*f.v, 0) || *f.v < f.min || *f.v > f.max {
			return config{}, fmt.Errorf("%s %v out of range [%v, %v]", f.name, *f.v, f.min, f.max)
		}
	}
	// Factor options are converted to the 0..100 grid as documented by the
	// engine ABI so the rest of the plugin has one canonical domain.
	if cfg.Rate != nil {
		cfg.Speed = int(speedFromRateFactor(*cfg.Rate))
	}
	if cfg.PitchScale != nil {
		cfg.Pitch = int(pitchFromFactor(*cfg.PitchScale))
	}
	if cfg.VolumeScale != nil {
		cfg.Volume = int(volumeFromFactor(*cfg.VolumeScale))
	}
	return cfg, nil
}

// effectiveDictPath returns the configured dictionary override (dict_path or
// its dict_dir alias), or "" to leave detection to resolveConfig.
func (c config) effectiveDictPath() string {
	if c.DictPath != "" {
		return c.DictPath
	}
	return c.DictDir
}

// resolveConfig validates config and resolves default paths against the
// environment/filesystem. An explicit dictionary path must exist and be a
// regular file or directory; the auto-detected default only selects existing
// directories.
func resolveConfig(cfg config) (config, error) {
	cfg, err := validateConfig(cfg)
	if err != nil {
		return config{}, err
	}
	if cfg.DataPath == "" {
		cfg.DataPath = defaultDataPath()
	}
	if cfg.VoicesDir == "" {
		cfg.VoicesDir = defaultVoicesDir(cfg.DataPath)
	}
	if spec := cfg.effectiveDictPath(); spec != "" {
		key := "dict_path"
		if cfg.DictPath == "" {
			key = "dict_dir"
		}
		info, statErr := os.Stat(spec)
		if statErr != nil {
			return config{}, fmt.Errorf("%s %q: %w", key, spec, statErr)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return config{}, fmt.Errorf("%s %q is not a regular file or directory", key, spec)
		}
	} else if env := strings.TrimSpace(os.Getenv("KADET_DICT_DIR")); env != "" {
		info, statErr := os.Stat(env)
		if statErr != nil {
			return config{}, fmt.Errorf("KADET_DICT_DIR %q: %w", env, statErr)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return config{}, fmt.Errorf("KADET_DICT_DIR %q is not a regular file or directory", env)
		}
		cfg.DictPath = env
	} else if dir := defaultDictPath(cfg.DataPath); dir != "" {
		cfg.DictPath = dir
	}
	return cfg, nil
}

func defaultDataPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "voicego", "engines", "kadet", "data")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "voicego", "engines", "kadet", "data")
	}
	return filepath.Join("engines", "kadet", "data")
}

func defaultVoicesDir(dataPath string) string {
	if dir := strings.TrimSpace(os.Getenv("KADET_VOICES_DIR")); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv("KADET_VOICE_DIR")); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv("VOICEGO_VOICES_DIR")); dir != "" {
		for _, sub := range []string{filepath.Join(dir, "kadet"), dir} {
			if hasKadetPack(sub) {
				return sub
			}
		}
		return dir
	}
	return dataPath
}

func defaultDictPath(dataPath string) string {
	var candidates []string
	if exe, err := os.Executable(); err == nil && exe != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "dicts"))
	}
	if dataPath != "" {
		candidates = append(candidates, filepath.Join(dataPath, "dicts"))
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "voicego", "dicts"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "share", "voicego", "dicts"))
	}
	for _, dir := range candidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	return ""
}

// hasKadetPack reports whether dir itself or an immediate subdirectory carries
// a meta.tsv voice-pack descriptor.
func hasKadetPack(dir string) bool {
	if info, err := os.Stat(filepath.Join(dir, "meta.tsv")); err == nil && !info.IsDir() {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, entry.Name(), "meta.tsv")); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}
