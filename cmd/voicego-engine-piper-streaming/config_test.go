package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadConfig_Defaults(t *testing.T) {
	p, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig(empty): %v", err)
	}
	if p.modelsPath != "" || p.defaultVoice != "" || p.defaultLanguage != "" {
		t.Errorf("string defaults not empty: %+v", p)
	}
	if p.numThreads != defaultNumThreads {
		t.Errorf("numThreads = %d, want %d", p.numThreads, defaultNumThreads)
	}
	if p.load != "eager" {
		t.Errorf("load = %q, want eager", p.load)
	}
	if p.preloadVoices != nil || !p.preloadDefault {
		t.Errorf("preload defaults = %v / %v, want nil/true", p.preloadVoices, p.preloadDefault)
	}
}

// Explicit load="lazy" (and an explicit preload_voices list) remain
// supported: lazy opens no ONNX sessions before the first SPEAK.
func TestConfigNormalize_ExplicitLazyBackCompat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("load = \"lazy\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if p.load != "lazy" {
		t.Errorf("load = %q, want lazy", p.load)
	}
	if p.preloadDefault || p.preloadVoices != nil {
		t.Errorf("lazy preload defaults = %v / %v, want nil/false", p.preloadVoices, p.preloadDefault)
	}
}

func TestLoadConfig_TOML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	content := `
models_path = "  /opt/models-streaming  "
default_voice = " ru_RU-irina "
default_language = " ru-RU "
num_threads = 2
load = "EAGER"
preload_voices = [" ru_RU-irina ", "", "  ", "en_US-amy"]
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.modelsPath != "/opt/models-streaming" {
		t.Errorf("modelsPath = %q", p.modelsPath)
	}
	if p.defaultVoice != "ru_RU-irina" || p.defaultLanguage != "ru-RU" {
		t.Errorf("defaults = %q / %q", p.defaultVoice, p.defaultLanguage)
	}
	if p.numThreads != 2 {
		t.Errorf("numThreads = %d", p.numThreads)
	}
	if p.load != "eager" {
		t.Errorf("load = %q", p.load)
	}
	if p.preloadDefault {
		t.Error("explicit preload list must disable preloadDefault")
	}
	want := []string{"ru_RU-irina", "en_US-amy"}
	if !reflect.DeepEqual(p.preloadVoices, want) {
		t.Errorf("preloadVoices = %v, want %v", p.preloadVoices, want)
	}
}

func TestConfigNormalize_EagerDefaultAndEmptyList(t *testing.T) {
	p, err := Config{Load: "eager"}.normalize()
	if err != nil {
		t.Fatal(err)
	}
	if !p.preloadDefault || p.preloadVoices != nil {
		t.Errorf("eager omit: preloadDefault=%v voices=%v", p.preloadDefault, p.preloadVoices)
	}
	// Explicit empty list under eager disables default preloading.
	p, err = Config{Load: "eager", PreloadVoices: []string{}}.normalize()
	if err != nil {
		t.Fatal(err)
	}
	if p.preloadDefault {
		t.Error("explicit empty list must disable preloadDefault")
	}
	if p.preloadVoices == nil || len(p.preloadVoices) != 0 {
		t.Errorf("explicit empty list = %#v, want non-nil empty", p.preloadVoices)
	}
}

func TestConfigNormalize_InvalidAndThreads(t *testing.T) {
	for _, n := range []int{-4, 0} {
		p, err := Config{NumThreads: n}.normalize()
		if err != nil {
			t.Fatal(err)
		}
		if p.numThreads != defaultNumThreads {
			t.Errorf("NumThreads %d normalized to %d", n, p.numThreads)
		}
	}
	for _, load := range []string{"", "lazy", "LAZY", " eager "} {
		if _, err := (Config{Load: load}).normalize(); err != nil {
			t.Errorf("load %q rejected: %v", load, err)
		}
	}
	if _, err := (Config{Load: "warm"}).normalize(); !errors.Is(err, ErrConfig) {
		t.Errorf("invalid load err = %v, want ErrConfig", err)
	}
}

func TestLoadConfig_BrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.toml")
	if err := os.WriteFile(path, []byte("models_path = [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); !errors.Is(err, ErrConfig) {
		t.Fatalf("err = %v, want ErrConfig", err)
	}
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.toml")); !errors.Is(err, ErrConfig) {
		t.Fatalf("missing err = %v, want ErrConfig", err)
	}
}

func TestModelsPathCandidatesOrder(t *testing.T) {
	if len(modelsPathCandidates) != 3 {
		t.Fatalf("candidates = %v", modelsPathCandidates)
	}
	if modelsPathCandidates[1] != "/usr/share/voicego/models-streaming" ||
		modelsPathCandidates[2] != "/usr/local/share/voicego/models-streaming" {
		t.Errorf("system candidates = %v", modelsPathCandidates[1:])
	}
}
