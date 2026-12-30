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
		t.Fatalf("parseConfig: %v", err)
	}
	if !cfg.EarlyStream || cfg.ChunkSamples != 1024 {
		t.Fatalf("streaming defaults = early %v chunk %d", cfg.EarlyStream, cfg.ChunkSamples)
	}
	if cfg.Speed != 50 || cfg.Pitch != 50 || cfg.Volume != 100 {
		t.Fatalf("grid defaults = %d/%d/%d", cfg.Speed, cfg.Pitch, cfg.Volume)
	}
	if cfg.Lang != "ru" || cfg.Variant != "latin" {
		t.Fatalf("frontend defaults = %q/%q", cfg.Lang, cfg.Variant)
	}
	if !cfg.DictOn || !cfg.Abbreviations || !cfg.SinglePreposition {
		t.Fatalf("boolean defaults = %v/%v/%v", cfg.DictOn, cfg.Abbreviations, cfg.SinglePreposition)
	}
	if cfg.PunctuationLevel != 0 || cfg.NumberSize != 12 ||
		cfg.WordPauseMs != 10 || cfg.CommaPauseMs != 50 || cfg.DotPauseMs != 100 {
		t.Fatalf("frontend option defaults = %+v", cfg)
	}
}

func TestParseConfigAllControls(t *testing.T) {
	cfg, err := parseConfig(`
data_path = "/tmp/kadet-data"
voices_dir = "/tmp/kadet-voices"
dict_path = "/tmp/kadet-dict"
dict_dir = ""
default_voice = "egor"
early_stream = false
chunk_samples = 256
speed = 70
pitch = 60
volume = 80
lang = "uk"
variant = "pseudo"
dict_on = false
abbreviations = false
single_preposition = false
punctuation_level = 2
number_size = 5
word_pause_ms = 20
comma_pause_ms = 30
dot_pause_ms = 40
`)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.Speed != 70 || cfg.Pitch != 60 || cfg.Volume != 80 || cfg.ChunkSamples != 256 {
		t.Fatalf("controls = %+v", cfg)
	}
	if cfg.Lang != "uk" || cfg.Variant != "pseudo" || cfg.DictOn ||
		cfg.Abbreviations || cfg.SinglePreposition {
		t.Fatalf("frontend = %+v", cfg)
	}
	if cfg.PunctuationLevel != 2 || cfg.NumberSize != 5 ||
		cfg.WordPauseMs != 20 || cfg.CommaPauseMs != 30 || cfg.DotPauseMs != 40 {
		t.Fatalf("options = %+v", cfg)
	}
	if cfg.EarlyStream {
		t.Fatal("early_stream = true, want false")
	}
}

func TestParseConfigFactorMapping(t *testing.T) {
	cfg, err := parseConfig("rate = 0.6\npitch_scale = 1.2\nvolume_scale = 0.5\n")
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	// ABI formula: speed=round(rate*50)=30, pitch=round(50+(f-1)*250)=100,
	// volume=round(f*100)=50.
	if cfg.Speed != 30 || cfg.Pitch != 100 || cfg.Volume != 50 {
		t.Fatalf("mapped grid = %d/%d/%d, want 30/100/50", cfg.Speed, cfg.Pitch, cfg.Volume)
	}
	if got := speedFromRateFactor(1.0); got != 50 {
		t.Fatalf("speed(1.0)=%d", got)
	}
	if got := pitchFromFactor(1.0); got != 50 {
		t.Fatalf("pitch(1.0)=%d", got)
	}
	if got := volumeFromFactor(1.0); got != 100 {
		t.Fatalf("volume(1.0)=%d", got)
	}
	// Out-of-grid factors saturate.
	if got := speedFromRateFactor(10); got != 100 {
		t.Fatalf("speed(10)=%d", got)
	}
	if got := volumeFromFactor(0); got != 0 {
		t.Fatalf("volume(0)=%d", got)
	}
}

func TestParseConfigRejectsInvalid(t *testing.T) {
	cases := []string{
		"unknown_key = 1\n",
		"chunk_samples = 63\n",
		"chunk_samples = 65537\n",
		"speed = 101\n",
		"pitch = -1\n",
		"volume = 101\n",
		"lang = \"de\"\n",
		"variant = \"cyrillic\"\n",
		"punctuation_level = 4\n",
		"number_size = -1\n",
		"word_pause_ms = 10001\n",
		"rate = 0.1\n",
		"rate = 5\n",
		"pitch_scale = 0.4\n",
		"volume_scale = 2.5\n",
		"dict_path = \"/a\"\ndict_dir = \"/b\"\n",
	}
	for _, text := range cases {
		if _, err := parseConfig(text); err == nil {
			t.Errorf("parseConfig(%q) succeeded, want error", text)
		}
	}
}

func TestResolveConfigAndEnv(t *testing.T) {
	data := t.TempDir()
	voices := t.TempDir()
	dicts := t.TempDir()
	if err := os.WriteFile(filepath.Join(voices, "meta.tsv"), []byte("name\tegor\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("KADET_VOICES_DIR", voices)
	t.Setenv("KADET_VOICE_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	t.Setenv("KADET_DICT_DIR", dicts)
	cfg, err := resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	wantData := filepath.Join(data, "voicego", "engines", "kadet", "data")
	if cfg.DataPath != wantData {
		t.Fatalf("DataPath = %q, want %q", cfg.DataPath, wantData)
	}
	if cfg.VoicesDir != voices {
		t.Fatalf("VoicesDir = %q, want %q", cfg.VoicesDir, voices)
	}
	if cfg.DictPath != dicts {
		t.Fatalf("DictPath = %q, want KADET_DICT_DIR %q", cfg.DictPath, dicts)
	}

	t.Setenv("KADET_VOICES_DIR", "")
	t.Setenv("KADET_VOICE_DIR", voices)
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig voice_dir: %v", err)
	}
	if cfg.VoicesDir != voices {
		t.Fatalf("VoicesDir fallback = %q", cfg.VoicesDir)
	}

	t.Setenv("KADET_VOICE_DIR", "")
	t.Setenv("KADET_DICT_DIR", "")
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig data fallback: %v", err)
	}
	if cfg.VoicesDir != wantData {
		t.Fatalf("VoicesDir default = %q, want %q", cfg.VoicesDir, wantData)
	}

	bad := defaultConfig()
	bad.DictPath = filepath.Join(t.TempDir(), "missing")
	if _, err := resolveConfig(bad); err == nil || !strings.Contains(err.Error(), "dict_path") {
		t.Fatalf("resolveConfig missing dict = %v", err)
	}
}
