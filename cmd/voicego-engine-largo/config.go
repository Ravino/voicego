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
	// DataPath is the engine data root (voice packs under <data_path>/<pack>/
	// as <pack>/<pack>.lgp and optional dictionary overlays under
	// <data_path>/dicts). Empty resolves to
	// $XDG_DATA_HOME/voicego/engines/largo/data or
	// ~/.local/share/voicego/engines/largo/data.
	DataPath string `toml:"data_path"`

	// VoicesDir overrides the voices root scanned for .lgp voice packs
	// (<dir>/<id>.lgp or <dir>/<id>/<id>.lgp). Empty resolves to
	// LARGO_VOICES_DIR, VOICEGO_VOICES_DIR (with a largo/ subdir when it
	// holds packs), then DataPath.
	VoicesDir string `toml:"voices_dir"`

	// DictPath is an optional dictionary overlay file or directory passed as
	// params.dict_path. Empty probes the bundled dicts/ directory beside the
	// plugin binary, <DataPath>/dicts, $XDG_DATA_HOME/voicego/dicts and
	// ~/.local/share/voicego/dicts, unless LARGO_DICT_DIR is set (the engine
	// itself applies LARGO_DICT_DIR when opening a pack).
	DictPath string `toml:"dict_path"`

	// DictDir is an accepted alias for DictPath; set at most one of them.
	DictDir string `toml:"dict_dir"`

	// DefaultVoice is the pack id used when a request carries no voice. Empty
	// selects lina when installed, then dan, then the first installed pack.
	DefaultVoice string `toml:"default_voice"`

	// DefaultPreset is the timbre preset/persona applied to voices without an
	// entry in VoicePresets. Empty = neutral. Must be one of presetNames or an
	// accepted alias.
	DefaultPreset string `toml:"default_preset"`

	// VoicePresets maps pack ids to timbre preset/persona names, overriding
	// DefaultPreset for that voice.
	VoicePresets map[string]string `toml:"voice_presets"`

	// Tone is the engine spectral tilt in [-1.0, 1.0] (0.0 neutral, negative
	// dark, positive bright). The SSIP wire has no tone field.
	Tone float64 `toml:"tone"`

	// VoiceTones maps pack ids to a per-voice tone override (same [-1, 1]
	// domain as Tone). Packs without an entry use Tone.
	VoiceTones map[string]float64 `toml:"voice_tones"`

	// Optional style controls. A set value overrides the named preset and also
	// sets the matching engine *_SET flag (so an explicit neutral value can
	// force the preset's style back to neutral). Nil keeps the preset value.
	PitchSemitones *float64 `toml:"pitch_semitones"` // [-5, 7] semitones
	FormantScale   *float64 `toml:"formant_scale"`   // [0.90, 1.10]
	EQLowDB        *float64 `toml:"eq_low_db"`       // [-3, 3] dB
	EQPresenceDB   *float64 `toml:"eq_presence_db"`  // [-2.5, 2.5] dB
	EQHighDB       *float64 `toml:"eq_high_db"`      // [-3, 3] dB
	BreathDB       *float64 `toml:"breath_db"`       // 0 off or [-30, -12] dB
	PauseScale     *float64 `toml:"pause_scale"`     // [0.5, 1.5]

	// ChunkSamples is the PCM callback chunk size requested from the engine
	// (default 512; 256 is the engine's low-latency setting).
	ChunkSamples int `toml:"chunk_samples"`
}

func defaultConfig() config {
	return config{
		DefaultPreset: "neutral",
		Tone:          toneDef,
		ChunkSamples:  defaultChunkSamples,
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
		return config{}, fmt.Errorf("unknown largo setting %s", undecoded[0])
	}
	return validateConfig(cfg)
}

func validateConfig(cfg config) (config, error) {
	cfg.DataPath = strings.TrimSpace(cfg.DataPath)
	cfg.VoicesDir = strings.TrimSpace(cfg.VoicesDir)
	cfg.DictPath = strings.TrimSpace(cfg.DictPath)
	cfg.DictDir = strings.TrimSpace(cfg.DictDir)
	cfg.DefaultVoice = strings.TrimSpace(cfg.DefaultVoice)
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
	preset, ok := normalizePreset(cfg.DefaultPreset)
	if !ok {
		return config{}, fmt.Errorf("default_preset %q is unknown (available: %s; aliases accepted)", cfg.DefaultPreset, strings.Join(presetNames, ", "))
	}
	cfg.DefaultPreset = preset
	if len(cfg.VoicePresets) > 0 {
		cleaned := make(map[string]string, len(cfg.VoicePresets))
		for voice, value := range cfg.VoicePresets {
			key := strings.TrimSpace(voice)
			if key == "" || strings.ContainsRune(key, 0) {
				return config{}, fmt.Errorf("voice_presets key %q is invalid", voice)
			}
			if strings.TrimSpace(value) == "" {
				return config{}, fmt.Errorf("voice_presets[%q] preset %q is unknown (available: %s)", voice, value, strings.Join(presetNames, ", "))
			}
			p, ok := normalizePreset(value)
			if !ok {
				return config{}, fmt.Errorf("voice_presets[%q] preset %q is unknown (available: %s; aliases accepted)", voice, value, strings.Join(presetNames, ", "))
			}
			cleaned[key] = p
		}
		cfg.VoicePresets = cleaned
	}
	if math.IsNaN(cfg.Tone) || math.IsInf(cfg.Tone, 0) || cfg.Tone < toneMin || cfg.Tone > toneMax {
		return config{}, fmt.Errorf("tone %v out of range [%v, %v]", cfg.Tone, toneMin, toneMax)
	}
	if len(cfg.VoiceTones) > 0 {
		cleaned := make(map[string]float64, len(cfg.VoiceTones))
		for voice, value := range cfg.VoiceTones {
			key := strings.TrimSpace(voice)
			if key == "" || strings.ContainsRune(key, 0) {
				return config{}, fmt.Errorf("voice_tones key %q is invalid", voice)
			}
			if math.IsNaN(value) || math.IsInf(value, 0) || value < toneMin || value > toneMax {
				return config{}, fmt.Errorf("voice_tones[%q] tone %v out of range [%v, %v]", voice, value, toneMin, toneMax)
			}
			cleaned[key] = value
		}
		cfg.VoiceTones = cleaned
	}
	for _, f := range []struct {
		name     string
		v        *float64
		min, max float64
	}{
		{"pitch_semitones", cfg.PitchSemitones, -5, 7},
		{"formant_scale", cfg.FormantScale, 0.90, 1.10},
		{"eq_low_db", cfg.EQLowDB, -3, 3},
		{"eq_presence_db", cfg.EQPresenceDB, -2.5, 2.5},
		{"eq_high_db", cfg.EQHighDB, -3, 3},
		{"pause_scale", cfg.PauseScale, 0.5, 1.5},
	} {
		if f.v == nil {
			continue
		}
		if math.IsNaN(*f.v) || math.IsInf(*f.v, 0) || *f.v < f.min || *f.v > f.max {
			return config{}, fmt.Errorf("%s %v out of range [%v, %v]", f.name, *f.v, f.min, f.max)
		}
	}
	if cfg.BreathDB != nil {
		v := *cfg.BreathDB
		if math.IsNaN(v) || math.IsInf(v, 0) || (v != 0 && (v < -30 || v > -12)) {
			return config{}, fmt.Errorf("breath_db %v out of range: 0 (off) or [-30, -12]", v)
		}
	}
	if cfg.ChunkSamples == 0 {
		cfg.ChunkSamples = defaultChunkSamples
	}
	if cfg.ChunkSamples < 64 || cfg.ChunkSamples > 8192 {
		return config{}, fmt.Errorf("chunk_samples %d out of range [64, 8192]", cfg.ChunkSamples)
	}
	return cfg, nil
}

// effectiveDictPath returns the configured dictionary overlay (dict_path or
// its dict_dir alias), or "" to leave the engine's built-in/LARGO_DICT_DIR
// behavior untouched.
func (c config) effectiveDictPath() string {
	if c.DictPath != "" {
		return c.DictPath
	}
	return c.DictDir
}

// resolveConfig validates config and resolves default paths against the
// environment/filesystem. An explicit dictionary overlay must exist and be a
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
	} else if strings.TrimSpace(os.Getenv("LARGO_DICT_DIR")) == "" {
		if dir := defaultDictPath(cfg.DataPath); dir != "" {
			cfg.DictPath = dir
		}
	}
	return cfg, nil
}

// defaultDataPath returns the per-user engine data root used for voice packs
// and optional dictionary overlays.
func defaultDataPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "voicego", "engines", "largo", "data")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "voicego", "engines", "largo", "data")
	}
	return filepath.Join("engines", "largo", "data")
}

// defaultVoicesDir resolves the voices root: engine-native LARGO_VOICES_DIR,
// the host-wide VOICEGO_VOICES_DIR compatibility override (with a largo/
// subdir when it holds packs), then the engine data root.
func defaultVoicesDir(dataPath string) string {
	if dir := strings.TrimSpace(os.Getenv("LARGO_VOICES_DIR")); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv("VOICEGO_VOICES_DIR")); dir != "" {
		sub := filepath.Join(dir, "largo")
		if hasLargoPack(sub) {
			return sub
		}
		return dir
	}
	return dataPath
}

// defaultDictPath returns the first existing dictionary overlay directory:
// dictionaries bundled beside the plugin binary, the engine data root overlay,
// then the per-user data directories.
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

// hasLargoPack reports whether dir itself or an immediate subdirectory carries
// an .lgp voice pack.
func hasLargoPack(dir string) bool {
	if hasLGPFile(dir) {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() && hasLGPFile(filepath.Join(dir, entry.Name())) {
			return true
		}
	}
	return false
}

func hasLGPFile(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.EqualFold(filepath.Ext(entry.Name()), ".lgp") {
			return true
		}
	}
	return false
}
