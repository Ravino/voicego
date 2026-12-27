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
	// VoicesDir is the root scanned for voice-pack directories (each with
	// manifest.json + index.bin + corpus.pcm). Empty resolves to DataPath,
	// then LUMEN_VOICES_DIR, then XDG engine data / legacy candidate roots.
	VoicesDir string `toml:"voices_dir"`

	// DataPath is the per-user engine data root where catalog voice-pack
	// assets are installed (<data_path>/<pack>/). Empty resolves to
	// $XDG_DATA_HOME/voicego/engines/lumen/data. An explicit VoicesDir or
	// LUMEN_VOICES_DIR wins over DataPath.
	DataPath string `toml:"data_path"`

	// DictDir is an optional dictionary overlay passed to the engine as
	// params.dict_dir (and the engine_new default): one .dict/.txt file, a
	// directory, or a ':'-separated list applied left to right (later wins).
	// Empty leaves built-in/pack/environment dictionaries in use.
	DictDir string `toml:"dict_dir"`

	// DictPath is an accepted alias for DictDir; set at most one of them.
	DictPath string `toml:"dict_path"`

	// DefaultVoice is the pack id used when a request carries no voice. Empty
	// prefers yar_premium, yar, kira_premium, kira, mila_premium,
	// mila, then the first installed pack.
	DefaultVoice string `toml:"default_voice"`

	// DefaultPreset is the timbre preset applied to voices without an entry in
	// VoicePresets. Empty = neutral. Must be one of presetNames.
	DefaultPreset string `toml:"default_preset"`

	// VoicePresets maps pack ids to timbre preset names, overriding
	// DefaultPreset for that voice.
	VoicePresets map[string]string `toml:"voice_presets"`
	// VoiceTones maps pack ids to a per-voice tone override (the same domain
	// as Tone: [0.5, 2.0], default 1.0). Voices without an entry use Tone.
	VoiceTones map[string]float64 `toml:"voice_tones"`

	// OutputRate selects the engine output sample rate: 0 (native per pack,
	// normally 22050) or an explicit supported rate (22050 or 48000). The
	// reported Voice.sample_rate and PCM chunk rate follow this choice.
	OutputRate int `toml:"output_rate"`

	// Normalize enables utterance peak normalization (0.92) in the engine.
	// Default false keeps the raw streaming polish path and avoids buffering
	// the whole utterance before the first callback.
	Normalize bool `toml:"normalize"`

	// EarlyStream enables the engine's opt-in phrase-wise early streaming
	// (LUMEN_TTS_PARAM_EARLY_STREAM, 0x200): the first chunk is emitted after
	// the first phrase is selected and rendered instead of the whole utterance,
	// cutting first-chunk latency on long text. Duration may differ ~0.3-2.5%
	// from offline depending on phrase/pause split. Default false keeps normal
	// streaming PCM byte-identical to offline. When Normalize, non-zero
	// DSPSmooth or a non-default volume envelope buffers the full utterance,
	// those stages still wait for the complete phrase stream.
	EarlyStream bool `toml:"early_stream"`

	// Tone is the engine voice tone in [0.5, 2.0] (default 1.0; maps to
	// (tone-1)*2 semitones around pitch).
	Tone float64 `toml:"tone"`

	// Optional style controls. A set value overrides the named preset and also
	// sets the matching engine *_SET flag (so an explicit neutral value can
	// force the preset's style back to neutral). Nil keeps the preset value.
	FormantShift *float64 `toml:"formant_shift"` // [0.75, 1.35]
	BrightnessDB *float64 `toml:"brightness_db"` // [-12, 12]
	WarmthDB     *float64 `toml:"warmth_db"`     // [-12, 12]
	ResonanceDB  *float64 `toml:"resonance_db"`  // [-12, 12]
	Breathiness  *float64 `toml:"breathiness"`   // [0, 1]

	// DSPSmooth enables the classical spectral smoother (0..1; >0 buffers the
	// utterance before the first callback).
	DSPSmooth float64 `toml:"dsp_smooth"`

	// DurationScale is the unit-duration scale (engine default 1.15, clamped
	// [0.25, 4]); use SSIP rate/Wire rate for tempo, not this.
	DurationScale float64 `toml:"duration_scale"`

	// Engine scheduling knobs; zero selects the engine default.
	ChunkSamples     int `toml:"chunk_samples"`     // plugin default 512; valid [64, 8192]
	Threads          int `toml:"threads"`           // 0 = engine default; valid [0, 64]
	BeamWidth        int `toml:"beam_width"`        // 0 = 32; valid [1, 256] (0 allowed)
	TopK             int `toml:"top_k"`             // 0 = 160; valid [1, 1024] (0 allowed)
	CrossfadeSamples int `toml:"crossfade_samples"` // 0 = 64; valid [2, 4096] (0 allowed)
}

func defaultConfig() config {
	return config{
		DefaultPreset: "neutral",
		Tone:          1.0,
		DurationScale: 1.15,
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
		return config{}, fmt.Errorf("unknown lumen setting %s", undecoded[0])
	}
	return validateConfig(cfg)
}

func validateConfig(cfg config) (config, error) {
	cfg.VoicesDir = strings.TrimSpace(cfg.VoicesDir)
	cfg.DataPath = strings.TrimSpace(cfg.DataPath)
	cfg.DictDir = strings.TrimSpace(cfg.DictDir)
	cfg.DictPath = strings.TrimSpace(cfg.DictPath)
	cfg.DefaultVoice = strings.TrimSpace(cfg.DefaultVoice)
	for name, value := range map[string]string{
		"voices_dir": cfg.VoicesDir, "data_path": cfg.DataPath,
		"dict_dir": cfg.DictDir, "dict_path": cfg.DictPath,
		"default_voice": cfg.DefaultVoice,
	} {
		if strings.ContainsRune(value, 0) {
			return config{}, fmt.Errorf("%s must not contain NUL", name)
		}
	}
	if cfg.DictDir != "" && cfg.DictPath != "" {
		return config{}, errors.New("dict_dir and dict_path are mutually exclusive")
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
	switch cfg.OutputRate {
	case 0, 22050, 48000:
	default:
		return config{}, fmt.Errorf("output_rate %d is unsupported (available: 0, 22050, 48000)", cfg.OutputRate)
	}
	// Zero values from direct config literals mean "use the documented default".
	if cfg.Tone == 0 {
		cfg.Tone = 1.0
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
	if cfg.DSPSmooth < 0 || cfg.DSPSmooth > 1 || math.IsNaN(cfg.DSPSmooth) || math.IsInf(cfg.DSPSmooth, 0) {
		return config{}, fmt.Errorf("dsp_smooth %v out of range [0, 1]", cfg.DSPSmooth)
	}
	if cfg.DurationScale == 0 {
		cfg.DurationScale = 1.15
	}
	if math.IsNaN(cfg.DurationScale) || math.IsInf(cfg.DurationScale, 0) || cfg.DurationScale < 0.25 || cfg.DurationScale > 4.0 {
		return config{}, fmt.Errorf("duration_scale %v out of range [0.25, 4]", cfg.DurationScale)
	}
	if cfg.ChunkSamples == 0 {
		cfg.ChunkSamples = defaultChunkSamples
	}
	if cfg.ChunkSamples < 64 || cfg.ChunkSamples > 8192 {
		return config{}, fmt.Errorf("chunk_samples %d out of range [64, 8192]", cfg.ChunkSamples)
	}
	if cfg.Threads < 0 || cfg.Threads > 64 {
		return config{}, fmt.Errorf("threads %d out of range [0, 64]", cfg.Threads)
	}
	if cfg.BeamWidth < 0 || (cfg.BeamWidth != 0 && (cfg.BeamWidth < 1 || cfg.BeamWidth > 256)) {
		return config{}, fmt.Errorf("beam_width %d out of range [1, 256] (0 selects default)", cfg.BeamWidth)
	}
	if cfg.TopK < 0 || (cfg.TopK != 0 && (cfg.TopK < 1 || cfg.TopK > 1024)) {
		return config{}, fmt.Errorf("top_k %d out of range [1, 1024] (0 selects default)", cfg.TopK)
	}
	if cfg.CrossfadeSamples < 0 || (cfg.CrossfadeSamples != 0 && (cfg.CrossfadeSamples < 2 || cfg.CrossfadeSamples > 4096)) {
		return config{}, fmt.Errorf("crossfade_samples %d out of range [2, 4096] (0 selects default)", cfg.CrossfadeSamples)
	}
	for _, f := range []struct {
		name     string
		v        *float64
		min, max float64
	}{
		{"formant_shift", cfg.FormantShift, 0.75, 1.35},
		{"brightness_db", cfg.BrightnessDB, -12, 12},
		{"warmth_db", cfg.WarmthDB, -12, 12},
		{"resonance_db", cfg.ResonanceDB, -12, 12},
		{"breathiness", cfg.Breathiness, 0, 1},
	} {
		if f.v == nil {
			continue
		}
		if math.IsNaN(*f.v) || math.IsInf(*f.v, 0) || *f.v < f.min || *f.v > f.max {
			return config{}, fmt.Errorf("%s %v out of range [%v, %v]", f.name, *f.v, f.min, f.max)
		}
	}
	return cfg, nil
}

// toneFor returns the configured per-voice tone override, or the global Tone.
func (c config) toneFor(voice string) float64 {
	if tone, ok := c.VoiceTones[voice]; ok {
		return tone
	}
	return c.Tone
}

// effectiveDictDir returns the dict_dir value (or its dict_path alias) passed
// to lumen_tts_engine_new and params.dict_dir.
func (c config) effectiveDictDir() string {
	if c.DictDir != "" {
		return c.DictDir
	}
	return c.DictPath
}

// resolveConfig validates config and resolves default paths against the
// environment/filesystem. Every explicit dictionary path in a file, directory
// or ':'-separated list must exist and be a regular file or directory.
func resolveConfig(cfg config) (config, error) {
	cfg, err := validateConfig(cfg)
	if err != nil {
		return config{}, err
	}
	if spec := cfg.effectiveDictDir(); spec != "" {
		key := "dict_dir"
		if cfg.DictDir == "" {
			key = "dict_path"
		}
		if err := validateDictSpec(key, spec); err != nil {
			return config{}, err
		}
	}
	if cfg.VoicesDir == "" {
		cfg.VoicesDir = defaultVoicesDir(cfg)
	}
	return cfg, nil
}

func validateDictSpec(key, spec string) error {
	for _, raw := range strings.Split(spec, ":") {
		part := strings.TrimSpace(raw)
		if part == "" {
			return fmt.Errorf("%s %q contains an empty path", key, spec)
		}
		info, err := os.Stat(part)
		if err != nil {
			return fmt.Errorf("%s %q: %w", key, part, err)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("%s %q is not a regular file or directory", key, part)
		}
	}
	return nil
}

// defaultDataPath returns the per-user engine data root used when data_path is
// empty: $XDG_DATA_HOME/voicego/engines/lumen/data (or the ~/.local/share
// equivalent).
func defaultDataPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "voicego", "engines", "lumen", "data")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "voicego", "engines", "lumen", "data")
	}
	return filepath.Join("voices", "lumen")
}

// defaultVoicesDir resolves the pack root. Explicit voices_dir wins, then
// data_path, then LUMEN_VOICES_DIR, then candidate roots (with VOICEGO_VOICES_DIR
// honoured for isolated tests). The XDG engine data root is the default.
func defaultVoicesDir(cfg config) string {
	if cfg.VoicesDir != "" {
		return cfg.VoicesDir
	}
	if cfg.DataPath != "" {
		return cfg.DataPath
	}
	if dir := strings.TrimSpace(os.Getenv("LUMEN_VOICES_DIR")); dir != "" {
		return dir
	}
	var candidates []string
	var fallback string
	if root := strings.TrimSpace(os.Getenv("VOICEGO_VOICES_DIR")); root != "" {
		fallback = root
		candidates = append(candidates, filepath.Join(root, "lumen"), root)
	} else {
		fallback = defaultDataPath()
		candidates = append(candidates, fallback)
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			voices := filepath.Join(xdg, "voicego", "voices")
			candidates = append(candidates, filepath.Join(voices, "lumen"), voices)
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			voices := filepath.Join(home, ".local", "share", "voicego", "voices")
			candidates = append(candidates, filepath.Join(voices, "lumen"), voices)
		}
	}
	for _, dir := range candidates {
		if hasLumenPack(dir) {
			return dir
		}
	}
	return fallback
}

// hasLumenPack reports whether dir contains at least one subdirectory with
// a manifest.json voice pack.
func hasLumenPack(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, entry.Name(), "manifest.json")); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}
