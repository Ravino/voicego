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
	if cfg.DefaultPreset != "neutral" || cfg.DefaultVoice != "" || cfg.VoicesDir != "" || cfg.DictDir != "" || cfg.DataPath != "" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseConfigValues(t *testing.T) {
	cfg, err := parseConfig(`
data_path = "  /data/engine  "
voices_dir = "  /data/voices  "
dict_dir = "/data/dicts"
default_voice = " miron11 "
default_preset = " Open "

[voice_presets]
miron16ct = "Deep"
miron16 = "warm"
`)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.DataPath != "/data/engine" || cfg.VoicesDir != "/data/voices" || cfg.DictDir != "/data/dicts" {
		t.Fatalf("paths not trimmed: %+v", cfg)
	}
	if cfg.DefaultVoice != "miron11" {
		t.Fatalf("default_voice = %q", cfg.DefaultVoice)
	}
	if cfg.DefaultPreset != "open" {
		t.Fatalf("default_preset = %q, want open", cfg.DefaultPreset)
	}
	if cfg.VoicePresets["miron16ct"] != "deep" || cfg.VoicePresets["miron16"] != "warm" {
		t.Fatalf("voice_presets = %#v", cfg.VoicePresets)
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"unknown key", "voices_path = \"/x\"\n", "unknown granit setting"},
		{"bad preset", "default_preset = \"shout\"\n", "default_preset"},
		{"bad voice preset", "[voice_presets]\nmiron16ct = \"loud\"\n", "voice_presets"},
		{"empty voice preset key", "[voice_presets]\n\"\" = \"warm\"\n", "voice_presets key"},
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
	t.Setenv("GRANIT_VOICES_DIR", "")
	t.Setenv("GRANIT_DICT_DIR", "")

	cfg, err := resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	wantData := filepath.Join(xdg, "voicego", "engines", "granit", "data")
	if cfg.DataPath != wantData {
		t.Fatalf("DataPath = %q, want %q", cfg.DataPath, wantData)
	}
	if cfg.VoicesDir != wantData {
		t.Fatalf("VoicesDir = %q, want data path %q", cfg.VoicesDir, wantData)
	}
	if cfg.DictDir != "" {
		t.Fatalf("DictDir = %q, want empty when no dict dir exists", cfg.DictDir)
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
	if cfg.DictDir != dictDir {
		t.Fatalf("DictDir = %q, want %q", cfg.DictDir, dictDir)
	}
}

func TestResolveConfigEnvOrders(t *testing.T) {
	home := t.TempDir()
	envVoices := t.TempDir()
	granitVoices := t.TempDir()
	granitDict := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("GRANIT_VOICES_DIR", "")
	t.Setenv("GRANIT_DICT_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", envVoices)
	cfg, err := resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if cfg.VoicesDir != envVoices {
		t.Fatalf("VoicesDir = %q, want VOICEGO_VOICES_DIR %q", cfg.VoicesDir, envVoices)
	}

	t.Setenv("GRANIT_VOICES_DIR", granitVoices)
	t.Setenv("GRANIT_DICT_DIR", granitDict)
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if cfg.VoicesDir != granitVoices {
		t.Fatalf("VoicesDir = %q, want GRANIT_VOICES_DIR %q", cfg.VoicesDir, granitVoices)
	}
	if cfg.DictDir != granitDict {
		t.Fatalf("DictDir = %q, want GRANIT_DICT_DIR %q", cfg.DictDir, granitDict)
	}

	t.Setenv("GRANIT_VOICES_DIR", "")
	t.Setenv("GRANIT_DICT_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	want := filepath.Join(home, ".local", "share", "voicego", "engines", "granit", "data")
	if cfg.VoicesDir != want {
		t.Fatalf("VoicesDir = %q, want %q", cfg.VoicesDir, want)
	}
}

func TestResolveConfigDictDirValidation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	t.Setenv("GRANIT_VOICES_DIR", "")
	t.Setenv("GRANIT_DICT_DIR", "")

	missing := filepath.Join(t.TempDir(), "missing")
	cfg := defaultConfig()
	cfg.DictDir = missing
	if _, err := resolveConfig(cfg); err == nil || !strings.Contains(err.Error(), "dict_dir") {
		t.Fatalf("resolveConfig missing dict_dir = %v, want dict_dir error", err)
	}

	file := filepath.Join(t.TempDir(), "file.tsv")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg = defaultConfig()
	cfg.DictDir = file
	if _, err := resolveConfig(cfg); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("resolveConfig file dict_dir = %v, want not-a-directory error", err)
	}

	dir := t.TempDir()
	cfg = defaultConfig()
	cfg.DictDir = dir
	cfg.VoicesDir = "/explicit/voices"
	resolved, err := resolveConfig(cfg)
	if err != nil {
		t.Fatalf("resolveConfig explicit: %v", err)
	}
	if resolved.DictDir != dir || resolved.VoicesDir != "/explicit/voices" {
		t.Fatalf("explicit paths changed: %+v", resolved)
	}
}

func TestLoadConfigFileResolvesVoicesDirDefault(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "granit.toml")
	if err := os.WriteFile(cfgPath, []byte(`default_preset = "neutral"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	voices := filepath.Join(dir, "voices")
	if err := os.Mkdir(voices, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VOICEGO_PLUGIN_CONFIG", cfgPath)
	t.Setenv("VOICEGO_VOICES_DIR", voices)
	t.Setenv("GRANIT_VOICES_DIR", "")
	t.Setenv("GRANIT_DICT_DIR", "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.VoicesDir != voices {
		t.Fatalf("VoicesDir = %q, want resolved default %q", cfg.VoicesDir, voices)
	}
}
