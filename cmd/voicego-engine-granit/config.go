package main

import (
	"errors"
	"fmt"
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
	// and optional overrides under <data_path>/dicts). Empty resolves to
	// $XDG_DATA_HOME/voicego/engines/granit/data or
	// ~/.local/share/voicego/engines/granit/data.
	DataPath string `toml:"data_path"`

	// VoicesDir overrides the voices root scanned for voice packs
	// (<dir>/<pack>/pack.ini + voice.vgv). Empty resolves to GRANIT_VOICES_DIR,
	// then VOICEGO_VOICES_DIR, then DataPath.
	VoicesDir string `toml:"voices_dir"`

	// DictDir is the optional dictionary overlay directory (TSV files). Empty
	// probes GRANIT_DICT_DIR, the dicts/ directory beside the plugin binary,
	// <DataPath>/dicts, $XDG_DATA_HOME/voicego/dicts and
	// ~/.local/share/voicego/dicts.
	DictDir string `toml:"dict_dir"`

	// DefaultVoice is the pack id used when a request carries no voice. Empty
	// selects miron16ct (or the first installed pack) when packs exist.
	DefaultVoice string `toml:"default_voice"`

	// DefaultPreset is the timbre preset applied to voices without an entry in
	// VoicePresets. Empty = neutral. Must be one of presetNames.
	DefaultPreset string `toml:"default_preset"`

	// VoicePresets maps pack ids to timbre preset names, overriding
	// DefaultPreset for that voice.
	VoicePresets map[string]string `toml:"voice_presets"`
}

func defaultConfig() config {
	return config{DefaultPreset: "neutral"}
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
		return config{}, fmt.Errorf("unknown granit setting %s", undecoded[0])
	}
	return validateConfig(cfg)
}

func validateConfig(cfg config) (config, error) {
	cfg.DataPath = strings.TrimSpace(cfg.DataPath)
	cfg.VoicesDir = strings.TrimSpace(cfg.VoicesDir)
	cfg.DictDir = strings.TrimSpace(cfg.DictDir)
	cfg.DefaultVoice = strings.TrimSpace(cfg.DefaultVoice)
	for name, value := range map[string]string{
		"data_path": cfg.DataPath, "voices_dir": cfg.VoicesDir, "dict_dir": cfg.DictDir,
		"default_voice": cfg.DefaultVoice,
	} {
		if strings.ContainsRune(value, 0) {
			return config{}, fmt.Errorf("%s must not contain NUL", name)
		}
	}
	preset := strings.ToLower(strings.TrimSpace(cfg.DefaultPreset))
	if preset == "" {
		preset = "neutral"
	}
	if !validPreset(preset) {
		return config{}, fmt.Errorf("default_preset %q is unknown (available: %s)", cfg.DefaultPreset, strings.Join(presetNames, ", "))
	}
	cfg.DefaultPreset = preset
	if len(cfg.VoicePresets) > 0 {
		cleaned := make(map[string]string, len(cfg.VoicePresets))
		for voice, value := range cfg.VoicePresets {
			key := strings.TrimSpace(voice)
			if key == "" || strings.ContainsRune(key, 0) {
				return config{}, fmt.Errorf("voice_presets key %q is invalid", voice)
			}
			p := strings.ToLower(strings.TrimSpace(value))
			if !validPreset(p) {
				return config{}, fmt.Errorf("voice_presets[%q] preset %q is unknown (available: %s)", voice, value, strings.Join(presetNames, ", "))
			}
			cleaned[key] = p
		}
		cfg.VoicePresets = cleaned
	}
	return cfg, nil
}

// resolveConfig validates config and resolves default paths against the
// environment/filesystem. An explicit dict_dir must be an existing directory;
// the auto-detected default only selects existing directories.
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
	if cfg.DictDir == "" {
		if env := strings.TrimSpace(os.Getenv("GRANIT_DICT_DIR")); env != "" {
			cfg.DictDir = env
		} else {
			cfg.DictDir = defaultDictDir(cfg.DataPath)
		}
	}
	if cfg.DictDir != "" {
		info, statErr := os.Stat(cfg.DictDir)
		if statErr != nil {
			return config{}, fmt.Errorf("dict_dir %q: %w", cfg.DictDir, statErr)
		}
		if !info.IsDir() {
			return config{}, fmt.Errorf("dict_dir %q is not a directory", cfg.DictDir)
		}
	}
	return cfg, nil
}

// defaultDataPath returns the per-user engine data root used for voice packs
// and optional dictionary overlays.
func defaultDataPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "voicego", "engines", "granit", "data")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "voicego", "engines", "granit", "data")
	}
	return filepath.Join("engines", "granit", "data")
}

// defaultVoicesDir resolves the voices root: engine-native GRANIT_VOICES_DIR,
// then the host-wide VOICEGO_VOICES_DIR compatibility override, then the
// engine data root.
func defaultVoicesDir(dataPath string) string {
	if dir := strings.TrimSpace(os.Getenv("GRANIT_VOICES_DIR")); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv("VOICEGO_VOICES_DIR")); dir != "" {
		return dir
	}
	return dataPath
}

// defaultDictDir returns the first existing dictionary directory: dictionaries
// bundled beside the plugin binary, the engine data root overlay, then the
// per-user data directories.
func defaultDictDir(dataPath string) string {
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

// effectiveDictDir is the override passed to the backend for a request.
func (c config) effectiveDictDir() string { return c.DictDir }
