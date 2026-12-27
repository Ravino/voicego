package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := parseConfig("")
	if err != nil {
		t.Fatalf("parseConfig(empty) = %v", err)
	}
	if cfg.DefaultPreset != "neutral" || cfg.Tone != 0 || cfg.ChunkSamples != defaultChunkSamples ||
		cfg.DefaultVoice != "" || cfg.VoicesDir != "" || cfg.DictPath != "" || cfg.DictDir != "" ||
		cfg.DataPath != "" || cfg.VoicePresets != nil || cfg.PitchSemitones != nil ||
		cfg.FormantScale != nil || cfg.EQLowDB != nil || cfg.EQPresenceDB != nil ||
		cfg.EQHighDB != nil || cfg.BreathDB != nil || cfg.PauseScale != nil {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseConfigValues(t *testing.T) {
	cfg, err := parseConfig(`
data_path = "  /data/engine  "
voices_dir = "  /data/voices  "
dict_path = "/data/dicts"
default_voice = " sonya "
default_preset = " Warm "
tone = -0.4
pitch_semitones = 1.5
formant_scale = 1.05
eq_low_db = 2.0
eq_presence_db = -1.5
eq_high_db = -2.0
breath_db = -18
pause_scale = 0.9
chunk_samples = 256

[voice_presets]
sonya = " Deep "
[voice_tones]
sonya = 0.25
`)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.DataPath != "/data/engine" || cfg.VoicesDir != "/data/voices" || cfg.DictPath != "/data/dicts" {
		t.Fatalf("paths not trimmed: %+v", cfg)
	}
	if cfg.DefaultVoice != "sonya" || cfg.DefaultPreset != "warm" || cfg.Tone != -0.4 || cfg.ChunkSamples != 256 {
		t.Fatalf("values = %+v", cfg)
	}
	if cfg.VoicePresets["sonya"] != "deep" {
		t.Fatalf("voice_presets = %#v", cfg.VoicePresets)
	}
	if cfg.VoiceTones["sonya"] != 0.25 {
		t.Fatalf("voice_tones = %#v", cfg.VoiceTones)
	}
	if cfg.PitchSemitones == nil || *cfg.PitchSemitones != 1.5 ||
		cfg.FormantScale == nil || *cfg.FormantScale != 1.05 ||
		cfg.EQLowDB == nil || *cfg.EQLowDB != 2.0 ||
		cfg.EQPresenceDB == nil || *cfg.EQPresenceDB != -1.5 ||
		cfg.EQHighDB == nil || *cfg.EQHighDB != -2.0 ||
		cfg.BreathDB == nil || *cfg.BreathDB != -18 ||
		cfg.PauseScale == nil || *cfg.PauseScale != 0.9 {
		t.Fatalf("style overrides = %+v", cfg)
	}
}

func TestPresetAliasesInConfig(t *testing.T) {
	cfg, err := parseConfig(`
default_preset = "Smooth"
[voice_presets]
sonya = "warm+breath"
`)
	if err != nil {
		t.Fatalf("parseConfig(aliases): %v", err)
	}
	if cfg.DefaultPreset != "velvet" || cfg.VoicePresets["sonya"] != "warmbreath" {
		t.Fatalf("alias normalization = %+v %#v", cfg, cfg.VoicePresets)
	}
	cfg, err = parseConfig(`
[voice_presets]
sonya = "none"
`)
	if err != nil || cfg.VoicePresets["sonya"] != "neutral" {
		t.Fatalf("alias none = %+v %#v, %v", cfg, cfg.VoicePresets, err)
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"unknown key", "voices_path = \"/x\"\n", "unknown zarya setting"},
		{"bad preset", "default_preset = \"shout\"\n", "default_preset"},
		{"bad voice preset", "[voice_presets]\nsonya = \"loud\"\n", "voice_presets"},
		{"empty voice preset", "[voice_presets]\nsonya = \"\"\n", "voice_presets"},
		{"empty voice preset key", "[voice_presets]\n\"\" = \"warm\"\n", "voice_presets key"},
		{"bad tone", "tone = 2.0\n", "tone"},
		{"bad voice tone", "[voice_tones]\nsonya = -3\n", "voice_tones"},
		{"empty voice tone key", "[voice_tones]\n\"\" = 0.1\n", "voice_tones key"},
		{"both dict keys", "dict_path = \"/a\"\ndict_dir = \"/b\"\n", "mutually exclusive"},
		{"pitch low", "pitch_semitones = -5.1\n", "pitch_semitones"},
		{"pitch high", "pitch_semitones = 7.1\n", "pitch_semitones"},
		{"formant low", "formant_scale = 0.89\n", "formant_scale"},
		{"formant high", "formant_scale = 1.11\n", "formant_scale"},
		{"eq low high", "eq_low_db = 3.1\n", "eq_low_db"},
		{"eq presence low", "eq_presence_db = -2.6\n", "eq_presence_db"},
		{"eq high high", "eq_high_db = 3.1\n", "eq_high_db"},
		{"breath positive", "breath_db = 1\n", "breath_db"},
		{"breath gap", "breath_db = -11\n", "breath_db"},
		{"pause low", "pause_scale = 0.4\n", "pause_scale"},
		{"pause high", "pause_scale = 1.6\n", "pause_scale"},
		{"bad chunk", "chunk_samples = 8\n", "chunk_samples"},
		{"bad toml", "voices_dir = \n", "toml"},
		{"nul voice", "default_voice = \"a\\u0000b\"\n", "NUL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfig(tc.text)
			if err == nil {
				t.Fatalf("parseConfig(%q) succeeded, want error containing %q", tc.text, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestResolveConfigDefaults(t *testing.T) {
	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("VOICEGO_VOICES_DIR", "")
	t.Setenv("ZARYA_VOICES_DIR", "")
	t.Setenv("ZARYA_VOICE_DIR", "")
	t.Setenv("ZARYA_DICT_DIR", "")

	cfg, err := resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	wantData := filepath.Join(xdg, "voicego", "engines", "zarya", "data")
	if cfg.DataPath != wantData {
		t.Fatalf("DataPath = %q, want %q", cfg.DataPath, wantData)
	}
	if cfg.VoicesDir != wantData {
		t.Fatalf("VoicesDir = %q, want data path %q", cfg.VoicesDir, wantData)
	}
	if cfg.effectiveDictPath() != "" {
		t.Fatalf("DictPath = %q, want empty when no dict dir exists", cfg.DictPath)
	}

	// Existing XDG dict dir is auto-detected.
	dictDir := filepath.Join(xdg, "voicego", "dicts")
	if err := os.MkdirAll(dictDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig with dict dir: %v", err)
	}
	if cfg.effectiveDictPath() != dictDir {
		t.Fatalf("DictPath = %q, want %q", cfg.effectiveDictPath(), dictDir)
	}

	// ZARYA_DICT_DIR disables auto-detection; the engine itself loads it.
	t.Setenv("ZARYA_DICT_DIR", t.TempDir())
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig with ZARYA_DICT_DIR: %v", err)
	}
	if cfg.effectiveDictPath() != "" {
		t.Fatalf("DictPath = %q with ZARYA_DICT_DIR set, want empty", cfg.effectiveDictPath())
	}
}

func TestResolveConfigEnvOrders(t *testing.T) {
	home := t.TempDir()
	envVoices := t.TempDir()
	zaryaVoices := t.TempDir()
	zaryaVoiceDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ZARYA_VOICES_DIR", "")
	t.Setenv("ZARYA_VOICE_DIR", "")
	t.Setenv("ZARYA_DICT_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", envVoices)
	cfg, err := resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if cfg.VoicesDir != envVoices {
		t.Fatalf("VoicesDir = %q, want VOICEGO_VOICES_DIR %q", cfg.VoicesDir, envVoices)
	}

	// A pack under VOICEGO_VOICES_DIR/zarya is preferred.
	sub := filepath.Join(envVoices, "zarya", "sonya")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "meta.tsv"), []byte("name\tsonya\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if cfg.VoicesDir != filepath.Join(envVoices, "zarya") {
		t.Fatalf("VoicesDir = %q, want nested zarya root", cfg.VoicesDir)
	}

	t.Setenv("ZARYA_VOICE_DIR", zaryaVoiceDir)
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if cfg.VoicesDir != zaryaVoiceDir {
		t.Fatalf("VoicesDir = %q, want ZARYA_VOICE_DIR %q", cfg.VoicesDir, zaryaVoiceDir)
	}

	t.Setenv("ZARYA_VOICES_DIR", zaryaVoices)
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if cfg.VoicesDir != zaryaVoices {
		t.Fatalf("VoicesDir = %q, want ZARYA_VOICES_DIR %q", cfg.VoicesDir, zaryaVoices)
	}

	t.Setenv("ZARYA_VOICES_DIR", "")
	t.Setenv("ZARYA_VOICE_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	want := filepath.Join(home, ".local", "share", "voicego", "engines", "zarya", "data")
	if cfg.VoicesDir != want {
		t.Fatalf("VoicesDir = %q, want %q", cfg.VoicesDir, want)
	}
}

func TestResolveConfigDictPathValidation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	t.Setenv("ZARYA_VOICES_DIR", "")
	t.Setenv("ZARYA_VOICE_DIR", "")
	t.Setenv("ZARYA_DICT_DIR", "")

	missing := filepath.Join(t.TempDir(), "missing")
	cfg := defaultConfig()
	cfg.DictPath = missing
	if _, err := resolveConfig(cfg); err == nil || !strings.Contains(err.Error(), "dict_path") {
		t.Fatalf("resolveConfig missing dict_path = %v, want dict_path error", err)
	}

	file := filepath.Join(t.TempDir(), "overlay.tsv")
	if err := os.WriteFile(file, []byte("мама\t1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg = defaultConfig()
	cfg.DictDir = file
	cfg.VoicesDir = "/explicit/voices"
	resolved, err := resolveConfig(cfg)
	if err != nil {
		t.Fatalf("resolveConfig explicit dict file: %v", err)
	}
	if resolved.effectiveDictPath() != file || resolved.VoicesDir != "/explicit/voices" {
		t.Fatalf("explicit paths changed: %+v", resolved)
	}

	dir := t.TempDir()
	cfg = defaultConfig()
	cfg.DictPath = dir
	resolved, err = resolveConfig(cfg)
	if err != nil {
		t.Fatalf("resolveConfig explicit dict dir: %v", err)
	}
	if resolved.effectiveDictPath() != dir {
		t.Fatalf("dict path = %q, want %q", resolved.effectiveDictPath(), dir)
	}
}

func TestLoadConfigFileResolvesVoicesDirDefault(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "zarya.toml")
	if err := os.WriteFile(cfgPath, []byte(`default_voice = "sonya"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	voices := filepath.Join(dir, "voices")
	if err := os.Mkdir(voices, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VOICEGO_PLUGIN_CONFIG", cfgPath)
	t.Setenv("VOICEGO_VOICES_DIR", voices)
	t.Setenv("ZARYA_VOICES_DIR", "")
	t.Setenv("ZARYA_VOICE_DIR", "")
	t.Setenv("ZARYA_DICT_DIR", "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.VoicesDir != voices {
		t.Fatalf("VoicesDir = %q, want resolved default %q", cfg.VoicesDir, voices)
	}
}
