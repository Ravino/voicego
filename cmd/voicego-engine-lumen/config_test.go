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
	if cfg.DefaultPreset != "neutral" || cfg.DefaultVoice != "" || cfg.VoicesDir != "" ||
		cfg.DictDir != "" || cfg.DictPath != "" || cfg.OutputRate != 0 || cfg.Normalize || cfg.EarlyStream ||
		cfg.Tone != 1.0 || cfg.DSPSmooth != 0 || cfg.DurationScale != 1.15 ||
		cfg.ChunkSamples != defaultChunkSamples || cfg.Threads != 0 || cfg.BeamWidth != 0 ||
		cfg.TopK != 0 || cfg.CrossfadeSamples != 0 || cfg.FormantShift != nil ||
		cfg.BrightnessDB != nil || cfg.WarmthDB != nil || cfg.ResonanceDB != nil || cfg.Breathiness != nil {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseConfigValues(t *testing.T) {
	cfg, err := parseConfig(`
voices_dir = "  /data/voices  "
dict_dir = "/data/dicts"
default_voice = " kira "
default_preset = " Warm "
output_rate = 48000
normalize = true
early_stream = true
tone = 1.25
formant_shift = 1
brightness_db = 2.5
warmth_db = -3
resonance_db = 4
breathiness = 0.25
dsp_smooth = 0.5
duration_scale = 1.25
chunk_samples = 2048
threads = 2
beam_width = 64
top_k = 320
crossfade_samples = 128

[voice_presets]
yar_premium = " Deep "
yar = "soft"
`)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.VoicesDir != "/data/voices" || cfg.DictDir != "/data/dicts" {
		t.Fatalf("paths not trimmed: %+v", cfg)
	}
	if cfg.DefaultVoice != "kira" || cfg.DefaultPreset != "warm" || cfg.OutputRate != 48000 || !cfg.Normalize || !cfg.EarlyStream {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.VoicePresets["yar_premium"] != "deep" || cfg.VoicePresets["yar"] != "soft" {
		t.Fatalf("voice_presets = %#v", cfg.VoicePresets)
	}
	if cfg.Tone != 1.25 || cfg.FormantShift == nil || *cfg.FormantShift != 1 ||
		cfg.BrightnessDB == nil || *cfg.BrightnessDB != 2.5 ||
		cfg.WarmthDB == nil || *cfg.WarmthDB != -3 ||
		cfg.ResonanceDB == nil || *cfg.ResonanceDB != 4 ||
		cfg.Breathiness == nil || *cfg.Breathiness != 0.25 ||
		cfg.DSPSmooth != 0.5 || cfg.DurationScale != 1.25 ||
		cfg.ChunkSamples != 2048 || cfg.Threads != 2 || cfg.BeamWidth != 64 ||
		cfg.TopK != 320 || cfg.CrossfadeSamples != 128 {
		t.Fatalf("extended config = %+v", cfg)
	}
}

func TestPresetAliasesInConfig(t *testing.T) {
	cfg, err := parseConfig(`
default_preset = "Smooth"
[voice_presets]
yar_premium = "warm+breath"
kira = "soft+low"
mila = "none"
yar = "youthful"
`)
	if err != nil {
		t.Fatalf("parseConfig(aliases): %v", err)
	}
	if cfg.DefaultPreset != "velvet" || cfg.VoicePresets["yar_premium"] != "warmbreath" ||
		cfg.VoicePresets["kira"] != "softlow" || cfg.VoicePresets["mila"] != "neutral" ||
		cfg.VoicePresets["yar"] != "young" {
		t.Fatalf("alias normalization = %+v %#v", cfg, cfg.VoicePresets)
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"unknown key", "voices_path = \"/x\"\n", "unknown lumen setting"},
		{"bad preset", "default_preset = \"shout\"\n", "default_preset"},
		{"bad voice preset", "[voice_presets]\nyar = \"loud\"\n", "voice_presets"},
		{"empty voice preset key", "[voice_presets]\n\"\" = \"warm\"\n", "voice_presets key"},
		{"bad output rate", "output_rate = 44100\n", "output_rate"},
		{"bad toml", "voices_dir = \n", "toml"},
		{"nul voice", "default_voice = \"a\\u0000b\"\n", "NUL"},
		{"both dict keys", "dict_dir = \"/a\"\ndict_path = \"/b\"\n", "mutually exclusive"},
		{"tone low", "tone = 0.4\n", "tone"},
		{"tone high", "tone = 2.1\n", "tone"},
		{"dsp smooth low", "dsp_smooth = -0.1\n", "dsp_smooth"},
		{"dsp smooth high", "dsp_smooth = 1.1\n", "dsp_smooth"},
		{"duration low", "duration_scale = 0.2\n", "duration_scale"},
		{"duration high", "duration_scale = 4.1\n", "duration_scale"},
		{"chunk low", "chunk_samples = 1\n", "chunk_samples"},
		{"chunk high", "chunk_samples = 8193\n", "chunk_samples"},
		{"threads low", "threads = -1\n", "threads"},
		{"threads high", "threads = 65\n", "threads"},
		{"beam width high", "beam_width = 257\n", "beam_width"},
		{"top k high", "top_k = 1025\n", "top_k"},
		{"crossfade low", "crossfade_samples = 1\n", "crossfade_samples"},
		{"formant low", "formant_shift = 0.7\n", "formant_shift"},
		{"formant high", "formant_shift = 1.4\n", "formant_shift"},
		{"brightness high", "brightness_db = 13\n", "brightness_db"},
		{"warmth low", "warmth_db = -13\n", "warmth_db"},
		{"resonance high", "resonance_db = 13\n", "resonance_db"},
		{"breath low", "breathiness = -0.1\n", "breathiness"},
		{"breath high", "breathiness = 1.1\n", "breathiness"},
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

func TestResolveConfigDictDir(t *testing.T) {
	dir := t.TempDir()
	dict := filepath.Join(dir, "dicts")
	if err := os.MkdirAll(dict, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := resolveConfig(config{VoicesDir: dir, DictDir: dict, DefaultPreset: "neutral"})
	if err != nil {
		t.Fatalf("resolveConfig(valid dict dir): %v", err)
	}
	if cfg.DictDir != dict || cfg.effectiveDictDir() != dict {
		t.Fatalf("DictDir = %q effective=%q", cfg.DictDir, cfg.effectiveDictDir())
	}
	file := filepath.Join(dir, "file.dict")
	if err := os.WriteFile(file, []byte("stress погода 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveConfig(config{VoicesDir: dir, DictDir: file, DefaultPreset: "neutral"}); err != nil {
		t.Fatalf("resolveConfig(dict file): %v", err)
	}
	if _, err := resolveConfig(config{VoicesDir: dir, DictDir: file + ":" + dict, DefaultPreset: "neutral"}); err != nil {
		t.Fatalf("resolveConfig(colon list): %v", err)
	}
	if _, err := resolveConfig(config{VoicesDir: dir, DictDir: file + "::" + dict, DefaultPreset: "neutral"}); err == nil {
		t.Fatal("resolveConfig(empty colon segment) succeeded")
	}
	if _, err := resolveConfig(config{VoicesDir: dir, DictPath: file, DefaultPreset: "neutral"}); err != nil {
		t.Fatalf("resolveConfig(dict_path alias): %v", err)
	}
	if _, err := resolveConfig(config{VoicesDir: dir, DictDir: filepath.Join(dir, "missing"), DefaultPreset: "neutral"}); err == nil {
		t.Fatal("resolveConfig(missing dict) succeeded")
	}
	if _, err := resolveConfig(config{VoicesDir: dir, DictDir: file + ":" + filepath.Join(dir, "missing"), DefaultPreset: "neutral"}); err == nil {
		t.Fatal("resolveConfig(colon missing path) succeeded")
	}
}

func TestDefaultVoicesDirSearch(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "lumen")
	pack := filepath.Join(root, "yar")
	if err := os.MkdirAll(pack, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pack, "manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LUMEN_VOICES_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", root)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	// Pack at the shared root wins because the dedicated subdir has none.
	if got := defaultVoicesDir(config{}); got != root {
		t.Fatalf("defaultVoicesDir(root pack) = %q, want %q", got, root)
	}
	if err := os.MkdirAll(filepath.Join(sub, "kira"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "kira", "manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultVoicesDir(config{}); got != sub {
		t.Fatalf("defaultVoicesDir(subdir pack) = %q, want %q", got, sub)
	}
	override := filepath.Join(root, "custom")
	t.Setenv("LUMEN_VOICES_DIR", override)
	if got := defaultVoicesDir(config{}); got != override {
		t.Fatalf("defaultVoicesDir(env) = %q, want %q", got, override)
	}
}

func TestDefaultVoicesDirXDGFallback(t *testing.T) {
	xdg := t.TempDir()
	home := t.TempDir()
	t.Setenv("LUMEN_VOICES_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("HOME", home)
	want := filepath.Join(xdg, "voicego", "engines", "lumen", "data")
	if got := defaultVoicesDir(config{}); got != want {
		t.Fatalf("defaultVoicesDir(xdg empty) = %q, want %q", got, want)
	}
}

func TestVoiceTonesConfig(t *testing.T) {
	cfg, err := parseConfig(`
tone = 1.25
[voice_tones]
voice_a = 1.5
`)
	if err != nil {
		t.Fatalf("parseConfig(voice_tones): %v", err)
	}
	if got := cfg.toneFor("voice_a"); got != 1.5 {
		t.Fatalf("toneFor(voice_a) = %v, want 1.5", got)
	}
	if got := cfg.toneFor("voice_b"); got != 1.25 {
		t.Fatalf("toneFor(voice_b) = %v, want global 1.25", got)
	}
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"low", "[voice_tones]\nvoice_a = 0.4\n", "voice_tones"},
		{"high", "[voice_tones]\nvoice_a = 99\n", "voice_tones"},
		{"bad key", "[voice_tones]\n\"\" = 0.0\n", "voice_tones key"},
	} {
		if _, err := parseConfig(tc.text); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: parseConfig error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestLoadConfigFileResolvesVoicesDirDefault(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "lumen.toml")
	if err := os.WriteFile(cfgPath, []byte(`default_preset = "neutral"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	voices := filepath.Join(dir, "voices")
	if err := os.Mkdir(voices, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VOICEGO_PLUGIN_CONFIG", cfgPath)
	t.Setenv("LUMEN_VOICES_DIR", voices)
	// Clear competing env overrides so the plugin-specific env wins.
	t.Setenv("VOICEGO_VOICES_DIR", "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.VoicesDir != voices {
		t.Fatalf("VoicesDir = %q, want resolved default %q", cfg.VoicesDir, voices)
	}
}

func TestDataPathResolvesVoicesDir(t *testing.T) {
	dataPath := filepath.Join(t.TempDir(), "data")
	packDir := filepath.Join(dataPath, "yar")
	if err := os.MkdirAll(packDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "manifest.json"), []byte(`{"id":"yar"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LUMEN_VOICES_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	if got := defaultVoicesDir(config{DataPath: dataPath}); got != dataPath {
		t.Fatalf("defaultVoicesDir(data_path) = %q, want %q", got, dataPath)
	}
	cfg, err := resolveConfig(config{DataPath: "  " + dataPath + "  ", DefaultPreset: "neutral"})
	if err != nil {
		t.Fatalf("resolveConfig(data_path): %v", err)
	}
	if cfg.VoicesDir != dataPath {
		t.Fatalf("resolveConfig voices_dir = %q, want %q", cfg.VoicesDir, dataPath)
	}
	if _, err := validateConfig(config{DataPath: "bad\x00path"}); err == nil {
		t.Fatal("validateConfig accepted NUL in data_path")
	}
}
