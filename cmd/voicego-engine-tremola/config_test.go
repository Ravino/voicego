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
	if cfg.Engine != "auto" || cfg.Lang != "ru" || !cfg.DictOn {
		t.Fatalf("engine/lang/dict defaults = %q/%q/%v", cfg.Engine, cfg.Lang, cfg.DictOn)
	}
	if cfg.DefaultVoice != "" || cfg.Timbre != nil || cfg.Tuning != nil {
		t.Fatalf("optional defaults = %q/%v/%v", cfg.DefaultVoice, cfg.Timbre, cfg.Tuning)
	}
}

func TestParseConfigAllControls(t *testing.T) {
	cfg, err := parseConfig(`
data_path = "/tmp/tremola-data"
voices_dir = "/tmp/tremola-voices"
dict_path = "/tmp/tremola-dict"
dict_dir = ""
default_voice = "petrovich"
early_stream = false
chunk_samples = 256
speed = 70
pitch = 40
volume = 80
engine = "allophon"
dict_on = false
lang = "ru"
timbre = 4
tuning = 1200
`)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.Speed != 70 || cfg.Volume != 80 || cfg.ChunkSamples != 256 {
		t.Fatalf("controls = %+v", cfg)
	}
	if cfg.Engine != "allophon" || cfg.DictOn || cfg.Lang != "ru" {
		t.Fatalf("engine/lang/dict = %+v", cfg)
	}
	if cfg.Timbre == nil || *cfg.Timbre != 4 || cfg.Tuning == nil || *cfg.Tuning != 1200 {
		t.Fatalf("timbre/tuning = %v/%v", cfg.Timbre, cfg.Tuning)
	}
	if cfg.EarlyStream {
		t.Fatal("early_stream = true, want false")
	}
	// tuning 1200 overrides the explicit pitch grid value with 60 (tuning/20).
	if cfg.Pitch != 60 {
		t.Fatalf("tuning 1200 -> pitch %d, want 60", cfg.Pitch)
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
		"engine = \"other\"\n",
		"lang = \"uk\"\n",
		"timbre = 10\n",
		"tuning = 2001\n",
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
	if err := os.WriteFile(filepath.Join(voices, "pack.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("TREMOLA_VOICES_DIR", voices)
	t.Setenv("TREMOLA_PACK_DIR", "")
	t.Setenv("TREMOLA_PACKS_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	t.Setenv("TREMOLA_DICT_DIR", dicts)
	cfg, err := resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	wantData := filepath.Join(data, "voicego", "engines", "tremola", "data")
	if cfg.DataPath != wantData {
		t.Fatalf("DataPath = %q, want %q", cfg.DataPath, wantData)
	}
	if cfg.VoicesDir != voices {
		t.Fatalf("VoicesDir = %q, want %q", cfg.VoicesDir, voices)
	}
	if cfg.DictPath != dicts {
		t.Fatalf("DictPath = %q, want TREMOLA_DICT_DIR %q", cfg.DictPath, dicts)
	}

	t.Setenv("TREMOLA_VOICES_DIR", "")
	t.Setenv("TREMOLA_PACK_DIR", voices)
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig pack_dir: %v", err)
	}
	if cfg.VoicesDir != voices {
		t.Fatalf("VoicesDir fallback = %q", cfg.VoicesDir)
	}

	t.Setenv("TREMOLA_PACK_DIR", "")
	t.Setenv("TREMOLA_PACKS_DIR", voices)
	cfg, err = resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig packs_dir: %v", err)
	}
	if cfg.VoicesDir != voices {
		t.Fatalf("VoicesDir packs fallback = %q", cfg.VoicesDir)
	}

	t.Setenv("TREMOLA_PACKS_DIR", "")
	t.Setenv("TREMOLA_DICT_DIR", "")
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
