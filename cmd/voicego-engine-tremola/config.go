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
	// DataPath is the engine data root (voice packs under <data_path>/full or
	// <data_path>/<pack>). Empty resolves to
	// $XDG_DATA_HOME/voicego/engines/tremola/data.
	DataPath string `toml:"data_path"`

	// VoicesDir overrides the root scanned for Tremola packs (pack.json).
	// Empty resolves to TREMOLA_VOICES_DIR, TREMOLA_PACK_DIR,
	// TREMOLA_PACKS_DIR, VOICEGO_VOICES_DIR, then DataPath.
	VoicesDir string `toml:"voices_dir"`

	// DictPath is an optional user stress dictionary file or directory passed
	// as params.dict_path. Empty preserves TREMOLA_DICT_DIR when set.
	DictPath string `toml:"dict_path"`

	// DictDir is an accepted alias for DictPath; set at most one of them.
	DictDir string `toml:"dict_dir"`

	// DefaultVoice is the voice preset id used when a request carries no
	// voice. Empty selects the pack default (diktor), then the first voice.
	DefaultVoice string `toml:"default_voice"`

	// EarlyStream documents that the engine streams PCM as soon as clauses
	// are rendered (clause-incremental C ABI). Default true; there is no ABI
	// switch to disable streaming.
	EarlyStream bool `toml:"early_stream"`

	// ChunkSamples is the PCM callback chunk size requested from the engine
	// (default 1024; valid [64, 65536]).
	ChunkSamples int `toml:"chunk_samples"`

	// 0..100 grid defaults (speed 50, pitch 50, volume 100).
	Speed  int `toml:"speed"`
	Pitch  int `toml:"pitch"`
	Volume int `toml:"volume"`

	// Optional multiplicative factor overrides mapped to the 0..100 grid:
	//   speed  = clamp(round(rate * 50), 0, 100)
	//   pitch  = clamp(round(50 + (pitch_scale - 1) * 250), 0, 100)
	//   volume = clamp(round(volume_scale * 100), 0, 100)
	Rate        *float64 `toml:"rate"`
	PitchScale  *float64 `toml:"pitch_scale"`
	VolumeScale *float64 `toml:"volume_scale"`

	// Engine override passed as params.engine: auto, allophon or builtin.
	Engine string `toml:"engine"`

	// DictOn enables the configured user dictionary; false clears dict_path.
	DictOn bool `toml:"dict_on"`

	// Language of the Russian pack frontend.
	Lang string `toml:"lang"`

	// Optional timbre preset (0..9); empty keeps the voice preset default.
	Timbre *int `toml:"timbre"`

	// Optional tuning (0..2000, default 1000); tuning/20 maps to the C ABI
	// pitch grid (50 = tuning 1000).
	Tuning *int `toml:"tuning"`
}

const (
	defaultChunkSamplesTremola = 1024
	defaultTuning              = 1000
)

func defaultConfig() config {
	return config{
		EarlyStream:  true,
		ChunkSamples: defaultChunkSamplesTremola,
		Speed:        50,
		Pitch:        50,
		Volume:       100,
		Engine:       "auto",
		DictOn:       true,
		Lang:         "ru",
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
		return config{}, fmt.Errorf("unknown tremola setting %s", undecoded[0])
	}
	return validateConfig(cfg)
}

func validateConfig(cfg config) (config, error) {
	cfg.DataPath = strings.TrimSpace(cfg.DataPath)
	cfg.VoicesDir = strings.TrimSpace(cfg.VoicesDir)
	cfg.DictPath = strings.TrimSpace(cfg.DictPath)
	cfg.DictDir = strings.TrimSpace(cfg.DictDir)
	cfg.DefaultVoice = strings.TrimSpace(cfg.DefaultVoice)
	cfg.Engine = strings.ToLower(strings.TrimSpace(cfg.Engine))
	cfg.Lang = strings.ToLower(strings.TrimSpace(cfg.Lang))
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
		cfg.ChunkSamples = defaultChunkSamplesTremola
	}
	if cfg.ChunkSamples < 64 || cfg.ChunkSamples > 65536 {
		return config{}, fmt.Errorf("chunk_samples %d out of range [64, 65536]", cfg.ChunkSamples)
	}
	if cfg.Engine == "" {
		cfg.Engine = "auto"
	}
	switch cfg.Engine {
	case "auto", "allophon", "builtin":
	default:
		return config{}, fmt.Errorf("engine %q is unsupported (available: auto, allophon, builtin)", cfg.Engine)
	}
	if cfg.Lang == "" {
		cfg.Lang = "ru"
	}
	if cfg.Lang != "ru" {
		return config{}, fmt.Errorf("lang %q is unsupported (available: ru)", cfg.Lang)
	}
	for _, limit := range []struct {
		name          string
		value, lo, hi int
	}{
		{"speed", cfg.Speed, 0, 100},
		{"pitch", cfg.Pitch, 0, 100},
		{"volume", cfg.Volume, 0, 100},
	} {
		if limit.value < limit.lo || limit.value > limit.hi {
			return config{}, fmt.Errorf("%s %d out of range [%d, %d]", limit.name, limit.value, limit.lo, limit.hi)
		}
	}
	if cfg.Timbre != nil {
		if *cfg.Timbre < 0 || *cfg.Timbre > 9 {
			return config{}, fmt.Errorf("timbre %d out of range [0, 9]", *cfg.Timbre)
		}
	}
	if cfg.Tuning != nil {
		if *cfg.Tuning < 0 || *cfg.Tuning > 2000 {
			return config{}, fmt.Errorf("tuning %d out of range [0, 2000]", *cfg.Tuning)
		}
		cfg.Pitch = int(clampGrid(float64(*cfg.Tuning) / 20.0))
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
// regular file or directory.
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
	} else if env := strings.TrimSpace(os.Getenv("TREMOLA_DICT_DIR")); env != "" {
		info, statErr := os.Stat(env)
		if statErr != nil {
			return config{}, fmt.Errorf("TREMOLA_DICT_DIR %q: %w", env, statErr)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return config{}, fmt.Errorf("TREMOLA_DICT_DIR %q is not a regular file or directory", env)
		}
		cfg.DictPath = env
	}
	return cfg, nil
}

func defaultDataPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "voicego", "engines", "tremola", "data")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "voicego", "engines", "tremola", "data")
	}
	return filepath.Join("engines", "tremola", "data")
}

func defaultVoicesDir(dataPath string) string {
	for _, env := range []string{"TREMOLA_VOICES_DIR", "TREMOLA_PACK_DIR", "TREMOLA_PACKS_DIR"} {
		if dir := strings.TrimSpace(os.Getenv(env)); dir != "" {
			return dir
		}
	}
	if dir := strings.TrimSpace(os.Getenv("VOICEGO_VOICES_DIR")); dir != "" {
		for _, sub := range []string{filepath.Join(dir, "tremola"), dir} {
			if hasTremolaPack(sub) || len(tremolaPackDirs(sub)) > 0 {
				return sub
			}
		}
		return dir
	}
	return dataPath
}
