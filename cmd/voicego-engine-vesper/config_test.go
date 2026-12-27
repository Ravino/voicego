package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := parseConfig("")
	if err != nil {
		t.Fatalf("parseConfig(empty) = %v", err)
	}
	if cfg.VoicesDir != "" || cfg.DefaultVoice != "" || cfg.Backend != "auto" ||
		cfg.Tone != 0 || cfg.DictDir != "" || cfg.DictPath != "" ||
		cfg.DefaultPreset != "neutral" || cfg.Breath != 0 || cfg.FormantScale != 0 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseConfigValues(t *testing.T) {
	cfg, err := parseConfig(`
voices_dir = "  /data/voices  "
default_voice = " taya "
backend = " Native "
tone = -0.35
dict_dir = " /data/dictdir "
dict_path = " /data/a.dict:/data/b.dict "
`)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.VoicesDir != "/data/voices" || cfg.DefaultVoice != "taya" || cfg.Backend != "native" ||
		cfg.Tone != -0.35 || cfg.DictDir != "/data/dictdir" || cfg.DictPath != "/data/a.dict:/data/b.dict" {
		t.Fatalf("config not normalized: %+v", cfg)
	}
}

func TestTimbreConfig(t *testing.T) {
	cfg, err := parseConfig(`
default_preset = " Warm-Breath "
breath = 0.25
formant_scale = 1.15
[voice_presets]
mark = "smooth"
taya = "youthful"
[voice_breaths]
mark = 0.5
[voice_formant_scales]
taya = 0.9
`)
	if err != nil {
		t.Fatalf("parseConfig timbre: %v", err)
	}
	if cfg.DefaultPreset != "warmbreath" || cfg.VoicePresets["mark"] != "velvet" || cfg.VoicePresets["taya"] != "young" {
		t.Fatalf("persona normalization = %+v", cfg)
	}
	if cfg.presetFor("mark") != "velvet" || cfg.presetFor("taya") != "young" || cfg.presetFor("custom") != "warmbreath" {
		t.Fatalf("presetFor = %q %q %q", cfg.presetFor("mark"), cfg.presetFor("taya"), cfg.presetFor("custom"))
	}
	if cfg.Breath != 0.25 || cfg.VoiceBreaths["mark"] != 0.5 ||
		cfg.breathFor("mark") != 0.5 || cfg.breathFor("taya") != 0.25 {
		t.Fatalf("breath config = %+v", cfg)
	}
	if cfg.FormantScale != 1.15 || cfg.VoiceFormantScales["taya"] != 0.9 ||
		cfg.formantScaleFor("taya") != 0.9 || cfg.formantScaleFor("mark") != 1.15 {
		t.Fatalf("formant config = %+v", cfg)
	}
	// 0 means natural formants and 1.0 is explicitly allowed.
	for _, scale := range []float64{0, 0.7, 1, 1.5} {
		if _, err := parseConfig("formant_scale = " + strconv.FormatFloat(scale, 'f', -1, 64)); err != nil {
			t.Fatalf("parseConfig(formant_scale=%v): %v", scale, err)
		}
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{"unknown key", "voices_path = \"/x\"\n", "unknown vesper setting"},
		{"bad backend", "backend = \"shout\"\n", "backend"},
		{"bad toml", "voices_dir = \n", "toml"},
		{"nul voice", "default_voice = \"a\\u0000b\"\n", "NUL"},
		{"nul dict dir", "dict_dir = \"/x\\u0000y\"\n", "NUL"},
		{"nul dict path", "dict_path = \"/x\\u0000y\"\n", "NUL"},
		{"tone low", "tone = -1.5\n", "tone"},
		{"tone high", "tone = 1.5\n", "tone"},
		{"unknown preset", "default_preset = \"shout\"\n", "default_preset"},
		{"unknown voice preset", "[voice_presets]\nmark = \"shout\"\n", "voice_presets"},
		{"bad voice preset key", "[voice_presets]\n\" \" = \"warm\"\n", "voice_presets key"},
		{"breath low", "breath = -0.1\n", "breath"},
		{"breath high", "breath = 1.1\n", "breath"},
		{"voice breath high", "[voice_breaths]\nmark = 2\n", "voice_breaths"},
		{"voice breath key", "[voice_breaths]\n\"\" = 0.2\n", "voice_breaths key"},
		{"formant low", "formant_scale = 0.5\n", "formant_scale"},
		{"formant high", "formant_scale = 1.6\n", "formant_scale"},
		{"formant negative", "formant_scale = -1\n", "formant_scale"},
		{"voice formant low", "[voice_formant_scales]\nmark = 0.2\n", "voice_formant_scales"},
		{"voice formant key", "[voice_formant_scales]\n\"\" = 1.2\n", "voice_formant_scales key"},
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

func TestResolveConfigDictPaths(t *testing.T) {
	dir := t.TempDir()
	dictDir := filepath.Join(dir, "dicts")
	if err := os.Mkdir(dictDir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "extra.dict")
	if err := os.WriteFile(file, []byte("stress погода 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := resolveConfig(config{VoicesDir: dir, Backend: "auto", DictDir: dictDir, DictPath: file + ":" + dictDir})
	if err != nil {
		t.Fatalf("resolveConfig(valid dicts): %v", err)
	}
	if cfg.DictDir != dictDir || cfg.DictPath != file+":"+dictDir {
		t.Fatalf("dict config = %+v", cfg)
	}
	if _, err := resolveConfig(config{VoicesDir: dir, Backend: "auto", DictDir: file}); err == nil {
		t.Fatal("resolveConfig(dict_dir file) succeeded")
	}
	if _, err := resolveConfig(config{VoicesDir: dir, Backend: "auto", DictDir: filepath.Join(dir, "missing")}); err == nil {
		t.Fatal("resolveConfig(missing dict_dir) succeeded")
	}
	if _, err := resolveConfig(config{VoicesDir: dir, Backend: "auto", DictPath: file + "::" + dictDir}); err == nil {
		t.Fatal("resolveConfig(empty dict_path segment) succeeded")
	}
	if _, err := resolveConfig(config{VoicesDir: dir, Backend: "auto", DictPath: filepath.Join(dir, "missing")}); err == nil {
		t.Fatal("resolveConfig(missing dict_path) succeeded")
	}
}

func TestDefaultVoicesDirSearch(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "vesper")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VESPER_VOICES_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", root)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if got := defaultVoicesDir(config{}); got != root {
		t.Fatalf("defaultVoicesDir(empty) = %q, want %q", got, root)
	}
	if err := os.WriteFile(filepath.Join(root, "mark.vspk"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultVoicesDir(config{}); got != root {
		t.Fatalf("defaultVoicesDir(root bank) = %q, want %q", got, root)
	}
	if err := os.MkdirAll(filepath.Join(root, "taya"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "taya", "taya.vspk"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultVoicesDir(config{}); got != root {
		t.Fatalf("defaultVoicesDir(nested bank) = %q, want %q", got, root)
	}
	if err := os.Remove(filepath.Join(root, "mark.vspk")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "taya")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "taya.vspk"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultVoicesDir(config{}); got != sub {
		t.Fatalf("defaultVoicesDir(subdir bank) = %q, want %q", got, sub)
	}
	override := filepath.Join(root, "custom")
	t.Setenv("VESPER_VOICES_DIR", override)
	if got := defaultVoicesDir(config{}); got != override {
		t.Fatalf("defaultVoicesDir(env) = %q, want %q", got, override)
	}
}

func TestDefaultVoicesDirXDG(t *testing.T) {
	xdg := t.TempDir()
	home := t.TempDir()
	t.Setenv("VESPER_VOICES_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("HOME", home)
	want := filepath.Join(xdg, "voicego", "engines", "vesper", "data")
	if got := defaultVoicesDir(config{}); got != want {
		t.Fatalf("defaultVoicesDir(xdg) = %q, want %q", got, want)
	}
}

func TestVoiceTonesConfig(t *testing.T) {
	cfg, err := parseConfig(`
tone = -0.4
[voice_tones]
voice_a = 0.6
`)
	if err != nil {
		t.Fatalf("parseConfig(voice_tones): %v", err)
	}
	if got := cfg.toneFor("voice_a"); got != 0.6 {
		t.Fatalf("toneFor(voice_a) = %v, want 0.6", got)
	}
	if got := cfg.toneFor("voice_b"); got != -0.4 {
		t.Fatalf("toneFor(voice_b) = %v, want global -0.4", got)
	}
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"low", "[voice_tones]\nvoice_a = -1.5\n", "voice_tones"},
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
	cfgPath := filepath.Join(dir, "vesper.toml")
	if err := os.WriteFile(cfgPath, []byte(`backend = "auto"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	voices := filepath.Join(dir, "voices")
	if err := os.Mkdir(voices, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VOICEGO_PLUGIN_CONFIG", cfgPath)
	t.Setenv("VESPER_VOICES_DIR", voices)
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

func TestDataPathFlattensNestedCatalogBanks(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("VESPER_VOICES_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	dataPath := filepath.Join(t.TempDir(), "data")
	for _, pack := range []string{"mark", "taya"} {
		dir := filepath.Join(dataPath, pack)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pack+".vspk"), []byte("VSPK1\x00\x00\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := defaultVoicesDir(config{DataPath: dataPath}); got != dataPath {
		t.Fatalf("defaultVoicesDir(data_path) = %q, want %q", got, dataPath)
	}
	cfg, err := resolveConfig(config{DataPath: dataPath, Backend: "auto", DefaultPreset: "neutral"})
	if err != nil {
		t.Fatalf("resolveConfig(data_path): %v", err)
	}
	wantView := filepath.Join(cache, "voicego", "vesper", "voices")
	if cfg.VoicesDir != wantView {
		t.Fatalf("resolveConfig voices_dir = %q, want flat view %q", cfg.VoicesDir, wantView)
	}
	for _, pack := range []string{"mark", "taya"} {
		link := filepath.Join(wantView, pack+".vspk")
		target, err := os.Readlink(link)
		if err != nil {
			t.Fatalf("readlink %s: %v", link, err)
		}
		wantTarget, err := filepath.Abs(filepath.Join(dataPath, pack, pack+".vspk"))
		if err != nil {
			t.Fatal(err)
		}
		if target != wantTarget {
			t.Fatalf("flattened symlink %s -> %q, want %q", link, target, wantTarget)
		}
	}
	// Removing a bank refreshes the view.
	if err := os.RemoveAll(filepath.Join(dataPath, "taya")); err != nil {
		t.Fatal(err)
	}
	cfg, err = resolveConfig(config{DataPath: dataPath, Backend: "auto", DefaultPreset: "neutral"})
	if err != nil {
		t.Fatalf("resolveConfig after removal: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.VoicesDir, "taya.vspk")); !os.IsNotExist(err) {
		t.Fatalf("stale taya symlink survived refresh (err=%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.VoicesDir, "mark.vspk")); err != nil {
		t.Fatalf("mark symlink missing after refresh: %v", err)
	}
	if _, err := validateConfig(config{DataPath: "bad\x00path"}); err == nil {
		t.Fatal("validateConfig accepted NUL in data_path")
	}
}
