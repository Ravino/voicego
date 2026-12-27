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
	// VoicesDir is the directory scanned for `*.vspk` voice banks. Empty
	// resolves to DataPath, then VESPER_VOICES_DIR, then candidate roots. When
	// catalog assets are installed as <data_path>/<voice>/<voice>.vspk, the
	// plugin exposes a flat symlink view so the engine's flat discovery works.
	VoicesDir string `toml:"voices_dir"`

	// DataPath is the per-user engine data root where catalog voice-bank assets
	// are installed (<data_path>/<voice>/<voice>.vspk). Empty resolves to
	// $XDG_DATA_HOME/voicego/engines/vesper/data. An explicit VoicesDir or
	// VESPER_VOICES_DIR wins over DataPath.
	DataPath string `toml:"data_path"`

	// DefaultVoice is the bank id used when a request carries no voice. Empty
	// selects mark when installed, then taya, then the first bank.
	DefaultVoice string `toml:"default_voice"`

	// Backend selects the synthesis backend: auto (default; native bank when
	// present, formant fallback otherwise), native/pack (require a native
	// bank) or formant (fallback-only; rejected by the engine when a bank
	// exists for the selected voice).
	Backend string `toml:"backend"`

	// Tone is the engine spectral tilt in [-1.0, 1.0] (0.0 neutral, negative
	// dark, positive bright). SSIP/voicegod has no tone wire field.
	Tone float64 `toml:"tone"`

	// VoiceTones maps bank ids to a per-voice tone override (same [-1, 1]
	// domain as Tone). Banks without an entry use Tone.
	VoiceTones map[string]float64 `toml:"voice_tones"`

	// DefaultPreset selects the native timbre persona for banks without an
	// entry in VoicePresets. Empty means "neutral". Canonical names:
	// neutral, warm, bright, soft, young, deep, radio, resonant, whisper,
	// velvet, warmbreath, softlow, older, breath, open (plus engine aliases).
	DefaultPreset string `toml:"default_preset"`

	// VoicePresets maps bank ids to a timbre persona, overriding
	// DefaultPreset for that bank.
	VoicePresets map[string]string `toml:"voice_presets"`

	// Breath is the engine aspiration-noise amount in [0.0, 1.0] (0 off).
	// VoiceBreaths maps bank ids to a per-bank override.
	Breath       float64            `toml:"breath"`
	VoiceBreaths map[string]float64 `toml:"voice_breaths"`

	// FormantScale is the native vocal-tract scale: 0 (or 1.0) keeps the
	// recorded natural formants, otherwise [0.7, 1.5]. VoiceFormantScales
	// maps bank ids to a per-bank override.
	FormantScale       float64            `toml:"formant_scale"`
	VoiceFormantScales map[string]float64 `toml:"voice_formant_scales"`

	// DictDir is an optional dictionary directory layer (*.dict, *.txt,
	// *.tsv) passed as params.dict_dir. Empty leaves VESPER_DICT_DIR in
	// control (or no directory layer when the env var is unset).
	DictDir string `toml:"dict_dir"`

	// DictPath is an optional ':'-separated list of dictionary files/directories
	// passed as params.dict_path (loaded after DictDir; later entries win).
	// Empty leaves VESPER_DICT_PATH in control.
	DictPath string `toml:"dict_path"`
}

func defaultConfig() config { return config{Backend: "auto", DefaultPreset: "neutral"} }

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
		return config{}, fmt.Errorf("unknown vesper setting %s", undecoded[0])
	}
	return validateConfig(cfg)
}

func validateConfig(cfg config) (config, error) {
	cfg.VoicesDir = strings.TrimSpace(cfg.VoicesDir)
	cfg.DataPath = strings.TrimSpace(cfg.DataPath)
	cfg.DefaultVoice = strings.TrimSpace(cfg.DefaultVoice)
	cfg.Backend = strings.ToLower(strings.TrimSpace(cfg.Backend))
	if cfg.Backend == "" {
		cfg.Backend = "auto"
	}
	switch cfg.Backend {
	case "auto", "native", "pack", "formant":
	default:
		return config{}, fmt.Errorf("backend %q is unknown (available: auto, native, pack, formant)", cfg.Backend)
	}
	cfg.DictDir = strings.TrimSpace(cfg.DictDir)
	cfg.DictPath = strings.TrimSpace(cfg.DictPath)
	for name, value := range map[string]string{
		"voices_dir": cfg.VoicesDir, "data_path": cfg.DataPath,
		"default_voice": cfg.DefaultVoice, "dict_dir": cfg.DictDir,
		"dict_path": cfg.DictPath,
	} {
		if strings.ContainsRune(value, 0) {
			return config{}, fmt.Errorf("%s must not contain NUL", name)
		}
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
	preset, ok := normalizePersona(cfg.DefaultPreset)
	if !ok {
		return config{}, fmt.Errorf("default_preset %q is unknown (available: %s; aliases accepted)", cfg.DefaultPreset, strings.Join(personaNames, ", "))
	}
	cfg.DefaultPreset = preset
	if len(cfg.VoicePresets) > 0 {
		cleaned := make(map[string]string, len(cfg.VoicePresets))
		for voice, value := range cfg.VoicePresets {
			key := strings.TrimSpace(voice)
			if key == "" || strings.ContainsRune(key, 0) {
				return config{}, fmt.Errorf("voice_presets key %q is invalid", voice)
			}
			p, ok := normalizePersona(value)
			if !ok {
				return config{}, fmt.Errorf("voice_presets[%q] preset %q is unknown (available: %s; aliases accepted)", voice, value, strings.Join(personaNames, ", "))
			}
			cleaned[key] = p
		}
		cfg.VoicePresets = cleaned
	}
	if math.IsNaN(cfg.Breath) || math.IsInf(cfg.Breath, 0) || cfg.Breath < 0 || cfg.Breath > 1 {
		return config{}, fmt.Errorf("breath %v out of range [0, 1]", cfg.Breath)
	}
	if len(cfg.VoiceBreaths) > 0 {
		cleaned := make(map[string]float64, len(cfg.VoiceBreaths))
		for voice, value := range cfg.VoiceBreaths {
			key := strings.TrimSpace(voice)
			if key == "" || strings.ContainsRune(key, 0) {
				return config{}, fmt.Errorf("voice_breaths key %q is invalid", voice)
			}
			if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
				return config{}, fmt.Errorf("voice_breaths[%q] breath %v out of range [0, 1]", voice, value)
			}
			cleaned[key] = value
		}
		cfg.VoiceBreaths = cleaned
	}
	if !validFormantScale(cfg.FormantScale) {
		return config{}, fmt.Errorf("formant_scale %v out of range: use 0 (natural) or [%v, %v]", cfg.FormantScale, formantScaleMin, formantScaleMax)
	}
	if len(cfg.VoiceFormantScales) > 0 {
		cleaned := make(map[string]float64, len(cfg.VoiceFormantScales))
		for voice, value := range cfg.VoiceFormantScales {
			key := strings.TrimSpace(voice)
			if key == "" || strings.ContainsRune(key, 0) {
				return config{}, fmt.Errorf("voice_formant_scales key %q is invalid", voice)
			}
			if !validFormantScale(value) {
				return config{}, fmt.Errorf("voice_formant_scales[%q] formant_scale %v out of range: use 0 (natural) or [%v, %v]", voice, value, formantScaleMin, formantScaleMax)
			}
			cleaned[key] = value
		}
		cfg.VoiceFormantScales = cleaned
	}
	return cfg, nil
}

const (
	formantScaleMin = 0.7
	formantScaleMax = 1.5
)

func validFormantScale(v float64) bool {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return false
	}
	return v == 0 || (v >= formantScaleMin && v <= formantScaleMax)
}

// toneFor returns the configured per-voice tone override, or the global Tone.
func (c config) toneFor(voice string) float64 {
	if tone, ok := c.VoiceTones[voice]; ok {
		return tone
	}
	return c.Tone
}

// presetFor returns the configured per-voice persona override, or the global
// DefaultPreset.
func (c config) presetFor(voice string) string {
	if preset, ok := c.VoicePresets[voice]; ok {
		return preset
	}
	return c.DefaultPreset
}

// breathFor returns the configured per-voice breath override, or the global
// Breath.
func (c config) breathFor(voice string) float64 {
	if breath, ok := c.VoiceBreaths[voice]; ok {
		return breath
	}
	return c.Breath
}

// formantScaleFor returns the configured per-voice formant_scale override, or
// the global FormantScale.
func (c config) formantScaleFor(voice string) float64 {
	if scale, ok := c.VoiceFormantScales[voice]; ok {
		return scale
	}
	return c.FormantScale
}

// resolveConfig validates config and resolves default paths against the
// environment/filesystem. Explicit dict_dir must be an existing directory and
// every entry in dict_path must exist and be a regular file or directory;
// empty fields are left for the engine's VESPER_DICT_DIR/VESPER_DICT_PATH env.
func resolveConfig(cfg config) (config, error) {
	cfg, err := validateConfig(cfg)
	if err != nil {
		return config{}, err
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
	if cfg.DictPath != "" {
		for _, raw := range strings.Split(cfg.DictPath, ":") {
			part := strings.TrimSpace(raw)
			if part == "" {
				return config{}, fmt.Errorf("dict_path %q contains an empty path", cfg.DictPath)
			}
			info, statErr := os.Stat(part)
			if statErr != nil {
				return config{}, fmt.Errorf("dict_path %q: %w", part, statErr)
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				return config{}, fmt.Errorf("dict_path %q is not a regular file or directory", part)
			}
		}
	}
	if cfg.VoicesDir == "" {
		cfg.VoicesDir = defaultVoicesDir(cfg)
	}
	view, err := prepareVoicesDir(cfg.VoicesDir)
	if err != nil {
		return config{}, err
	}
	cfg.VoicesDir = view
	return cfg, nil
}

// defaultDataPath returns the per-user engine data root used when data_path is
// empty: $XDG_DATA_HOME/voicego/engines/vesper/data (or the ~/.local/share
// equivalent).
func defaultDataPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "voicego", "engines", "vesper", "data")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "voicego", "engines", "vesper", "data")
	}
	return filepath.Join("voices", "vesper")
}

// defaultVoicesDir resolves the bank root. Explicit voices_dir wins, then
// data_path, then VESPER_VOICES_DIR, then candidate roots.
func defaultVoicesDir(cfg config) string {
	if cfg.VoicesDir != "" {
		return cfg.VoicesDir
	}
	if cfg.DataPath != "" {
		return cfg.DataPath
	}
	if dir := strings.TrimSpace(os.Getenv("VESPER_VOICES_DIR")); dir != "" {
		return dir
	}
	if root := strings.TrimSpace(os.Getenv("VOICEGO_VOICES_DIR")); root != "" {
		sub := filepath.Join(root, "vesper")
		if hasVspk(sub) || hasVspkOrNested(sub) {
			return sub
		}
		return root
	}
	dataPath := defaultDataPath()
	if hasVspk(dataPath) || hasVspkOrNested(dataPath) {
		return dataPath
	}
	var legacy []string
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		voices := filepath.Join(xdg, "voicego", "voices")
		legacy = append(legacy, filepath.Join(voices, "vesper"), voices)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		voices := filepath.Join(home, ".local", "share", "voicego", "voices")
		legacy = append(legacy, filepath.Join(voices, "vesper"), voices)
	}
	for _, dir := range legacy {
		if hasVspkOrNested(dir) {
			return dir
		}
	}
	return dataPath
}

// hasVspkOrNested reports whether dir has a flat *.vspk bank or immediate
// subdirectories containing one (catalog asset installation layout).
func hasVspkOrNested(dir string) bool {
	if hasVspk(dir) {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() && hasVspk(filepath.Join(dir, entry.Name())) {
			return true
		}
	}
	return false
}

// prepareVoicesDir returns a flat-bank directory for the engine. A directory
// with top-level .vspk banks is returned as-is. If only nested catalog asset
// directories contain banks, a dedicated symlink view is refreshed under the
// user cache directory and returned.
func prepareVoicesDir(dir string) (string, error) {
	if dir == "" || hasVspk(dir) {
		return dir, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return dir, nil
	}
	var banks []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sub := filepath.Join(dir, entry.Name())
		subEntries, err := os.ReadDir(sub)
		if err != nil {
			continue
		}
		for _, se := range subEntries {
			if se.IsDir() || !strings.EqualFold(filepath.Ext(se.Name()), ".vspk") {
				continue
			}
			banks = append(banks, filepath.Join(sub, se.Name()))
		}
	}
	if len(banks) == 0 {
		return dir, nil
	}
	cacheBase, err := os.UserCacheDir()
	if err != nil || cacheBase == "" {
		cacheBase = os.TempDir()
	}
	view := filepath.Join(cacheBase, "voicego", "vesper", "voices")
	if err := os.MkdirAll(view, 0o700); err != nil {
		return "", fmt.Errorf("voices view %q: %w", view, err)
	}
	if err := os.Chmod(view, 0o700); err != nil {
		return "", fmt.Errorf("voices view %q: %w", view, err)
	}
	old, err := os.ReadDir(view)
	if err != nil {
		return "", fmt.Errorf("voices view %q: %w", view, err)
	}
	for _, e := range old {
		if err := os.RemoveAll(filepath.Join(view, e.Name())); err != nil {
			return "", fmt.Errorf("voices view %q: %w", view, err)
		}
	}
	seen := make(map[string]bool, len(banks))
	for _, bank := range banks {
		name := filepath.Base(bank)
		if seen[strings.ToLower(name)] {
			return "", fmt.Errorf("duplicate voice bank %q in %s", name, dir)
		}
		seen[strings.ToLower(name)] = true
		abs, err := filepath.Abs(bank)
		if err != nil {
			return "", err
		}
		if err := os.Symlink(abs, filepath.Join(view, name)); err != nil {
			return "", fmt.Errorf("voices view %q: %w", view, err)
		}
	}
	return view, nil
}

// hasVspk reports whether dir contains at least one flat .vspk file.
func hasVspk(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.EqualFold(filepath.Ext(entry.Name()), ".vspk") {
			return true
		}
	}
	return false
}
