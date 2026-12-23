package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestConfigDefaults(t *testing.T) {
	p, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig(\"\"): %v", err)
	}
	if p.modelsPath != "" || p.defaultVoice != "" || p.defaultLanguage != "" {
		t.Errorf("expected empty string defaults, got %+v", p)
	}
	if p.numThreads != defaultNumThreads {
		t.Errorf("default num_threads = %d, want %d", p.numThreads, defaultNumThreads)
	}
	if p.maxNumSentences != defaultMaxNumSentences {
		t.Errorf("default max_num_sentences = %d, want %d", p.maxNumSentences, defaultMaxNumSentences)
	}
	if p.voiceLRUCap != defaultVoiceLRUCap {
		t.Errorf("default voice_lru_cap = %d, want %d", p.voiceLRUCap, defaultVoiceLRUCap)
	}
	if p.provider != defaultProvider {
		t.Errorf("default provider = %q, want %q", p.provider, defaultProvider)
	}
	if !p.preloadDefault {
		t.Errorf("default preloadDefault = false, want true (omitted preload_voices → catalogue-default warm-up)")
	}
	if p.preloadVoices != nil {
		t.Errorf("default preloadVoices = %v, want nil (filled at init from catalogue)", p.preloadVoices)
	}
}

func TestConfigPreloadExplicitList(t *testing.T) {
	body := `preload_voices = ["en_US-amy-low", " ru_RU-denis-medium ", ""]`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.preloadDefault {
		t.Error("preloadDefault = true with explicit list set, want false")
	}
	want := []string{"en_US-amy-low", "ru_RU-denis-medium"}
	if len(p.preloadVoices) != len(want) {
		t.Fatalf("preloadVoices = %v, want %v (whitespace trim + empty drop)", p.preloadVoices, want)
	}
	for i := range want {
		if p.preloadVoices[i] != want[i] {
			t.Errorf("preloadVoices[%d] = %q, want %q", i, p.preloadVoices[i], want[i])
		}
	}
}

func TestConfigPreloadEmptyListIsExplicitOff(t *testing.T) {
	body := `preload_voices = []`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.preloadDefault {
		t.Error("preloadDefault = true with explicit empty list, want false (explicit-off)")
	}
	if p.preloadVoices == nil {
		t.Error("preloadVoices = nil, want non-nil empty slice (distinguishes from omitted)")
	}
	if len(p.preloadVoices) != 0 {
		t.Errorf("preloadVoices len = %d, want 0", len(p.preloadVoices))
	}
}

func TestConfigParseAll(t *testing.T) {
	body := `models_path = "/tmp/sherpapiper"
default_voice = "en_US-amy-low"
default_language = "en-US"
num_threads = 8
max_num_sentences = 2
voice_lru_cap = 3
provider = "cuda"`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.modelsPath != "/tmp/sherpapiper" {
		t.Errorf("models_path = %q", p.modelsPath)
	}
	if p.defaultVoice != "en_US-amy-low" {
		t.Errorf("default_voice = %q", p.defaultVoice)
	}
	if p.defaultLanguage != "en-US" {
		t.Errorf("default_language = %q", p.defaultLanguage)
	}
	if p.numThreads != 8 {
		t.Errorf("num_threads = %d", p.numThreads)
	}
	if p.maxNumSentences != 2 {
		t.Errorf("max_num_sentences = %d", p.maxNumSentences)
	}
	if p.voiceLRUCap != 3 {
		t.Errorf("voice_lru_cap = %d", p.voiceLRUCap)
	}
	if p.provider != "cuda" {
		t.Errorf("provider = %q", p.provider)
	}
}

// Negative integers and zero on the int knobs fall back to defaults — the
// engine treats them as "unset" rather than failing the handshake. This keeps
// hand-edited TOMLs forgiving.
func TestConfigNonPositiveIntsUseDefaults(t *testing.T) {
	body := `num_threads = -1
max_num_sentences = 0
voice_lru_cap = -5`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.numThreads != defaultNumThreads {
		t.Errorf("num_threads = %d, want default %d", p.numThreads, defaultNumThreads)
	}
	if p.maxNumSentences != defaultMaxNumSentences {
		t.Errorf("max_num_sentences = %d, want default %d", p.maxNumSentences, defaultMaxNumSentences)
	}
	if p.voiceLRUCap != defaultVoiceLRUCap {
		t.Errorf("voice_lru_cap = %d, want default %d", p.voiceLRUCap, defaultVoiceLRUCap)
	}
}

func TestConfigBrokenTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte("not = valid = toml ="), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadConfig(path)
	if err == nil {
		t.Fatal("expected error for broken TOML")
	}
	if !errors.Is(err, ErrConfig) {
		t.Errorf("err = %v, want ErrConfig", err)
	}
}

// TestExampleConfigParses guards that the shipped example config is valid.
func TestExampleConfigParses(t *testing.T) {
	if _, err := loadConfig("piper.example.toml"); err != nil {
		t.Fatalf("example config does not parse: %v", err)
	}
}

// TestExampleConfigSeedKeysAbsent guards ADR-0019 Phase 2 G5: the template must
// not set active values for the keys seeded by catalog model assets
// (default_voice, default_language). Kept as comments so absent-key seeds fire,
// while models_path and the latency/runtime defaults remain active.
func TestExampleConfigSeedKeysAbsent(t *testing.T) {
	const path = "piper.example.toml"
	var raw map[string]any
	md, err := toml.DecodeFile(path, &raw)
	if err != nil {
		t.Fatalf("example template is not valid TOML: %v", err)
	}
	for _, key := range []string{"default_voice", "default_language"} {
		if md.IsDefined(key) {
			t.Errorf("example template must leave %q absent/commented, got %v", key, raw[key])
		}
		if _, ok := raw[key]; ok {
			t.Errorf("example template map unexpectedly contains %q", key)
		}
	}
	for _, key := range []string{"models_path", "num_threads", "max_num_sentences", "voice_lru_cap", "provider"} {
		if !md.IsDefined(key) {
			t.Errorf("example template should keep %q an active default", key)
		}
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig(example): %v", err)
	}
	if p.defaultVoice != "" || p.defaultLanguage != "" {
		t.Errorf("example template parsed seeded keys non-empty: %+v", p)
	}
	if p.modelsPath != "" {
		t.Errorf("example template models_path = %q, want empty default", p.modelsPath)
	}
	if p.numThreads != defaultNumThreads || p.maxNumSentences != defaultMaxNumSentences ||
		p.voiceLRUCap != defaultVoiceLRUCap || p.provider != defaultProvider {
		t.Errorf("example template defaults = %+v", p)
	}
}
