package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigDefaults(t *testing.T) {
	p, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig(\"\"): %v", err)
	}
	if p.voiceDataPath != "" || p.defaultVoice != "" || p.defaultLanguage != "" {
		t.Errorf("expected empty defaults, got %+v", p)
	}
	if p.buflenMS != 0 || p.wordGap != 0 || p.capitals != 0 {
		t.Errorf("expected zero numeric defaults, got %+v", p)
	}
	if p.punctuation != punctNone {
		t.Errorf("default punctuation = %d, want none", p.punctuation)
	}
	if p.defaultPunctuation != "none" {
		t.Errorf("defaultPunctuation = %q, want none", p.defaultPunctuation)
	}
	if p.voiceSet != voiceSetFull {
		t.Errorf("default voice_set = %q, want %q", p.voiceSet, voiceSetFull)
	}
}

func TestConfigVoiceSetFull(t *testing.T) {
	body := `voice_set = "full"`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.voiceSet != voiceSetFull {
		t.Errorf("voiceSet = %q, want %q", p.voiceSet, voiceSetFull)
	}
}

func TestConfigVoiceSetCuratedOptIn(t *testing.T) {
	// Curated is no longer the default (owner directive 2026-06-08: revert
	// default to "full"); it must still be a valid OPT-IN value.
	body := `voice_set = "curated"`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.voiceSet != voiceSetCurated {
		t.Errorf("voiceSet = %q, want %q", p.voiceSet, voiceSetCurated)
	}
}

func TestConfigVoiceSetUnknown(t *testing.T) {
	body := `voice_set = "everything"`
	path := filepath.Join(t.TempDir(), "c.toml")
	_ = os.WriteFile(path, []byte(body), 0o600)
	_, err := loadConfig(path)
	if err == nil || !errors.Is(err, ErrConfig) {
		t.Errorf("unknown voice_set: err = %v, want ErrConfig", err)
	}
}

func TestConfigParseAll(t *testing.T) {
	body := `voice_data_path = "/usr/lib/x86_64-linux-gnu/espeak-ng-data"
default_voice = "russian"
default_language = "ru"
buflen_ms = 100
word_gap = 3
punctuation = "some"
capitals = 2`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.voiceDataPath != "/usr/lib/x86_64-linux-gnu/espeak-ng-data" {
		t.Errorf("voiceDataPath = %q", p.voiceDataPath)
	}
	if p.defaultVoice != "russian" || p.defaultLanguage != "ru" {
		t.Errorf("voice/lang = %q/%q", p.defaultVoice, p.defaultLanguage)
	}
	if p.buflenMS != 100 || p.wordGap != 3 || p.capitals != 2 {
		t.Errorf("numerics = %+v", p)
	}
	if p.punctuation != punctSome {
		t.Errorf("punctuation = %d, want some(%d)", p.punctuation, punctSome)
	}
	if p.defaultPunctuation != "some" {
		t.Errorf("defaultPunctuation = %q, want some", p.defaultPunctuation)
	}
}

func TestConfigBadPunctuation(t *testing.T) {
	body := `punctuation = "loud"`
	path := filepath.Join(t.TempDir(), "c.toml")
	_ = os.WriteFile(path, []byte(body), 0o600)
	_, err := loadConfig(path)
	if err == nil || !errors.Is(err, ErrConfig) {
		t.Errorf("bad punctuation: err = %v, want ErrConfig", err)
	}
}

func TestConfigNegativeRejected(t *testing.T) {
	body := `word_gap = -1`
	path := filepath.Join(t.TempDir(), "c.toml")
	_ = os.WriteFile(path, []byte(body), 0o600)
	if _, err := loadConfig(path); !errors.Is(err, ErrConfig) {
		t.Errorf("negative word_gap: err = %v, want ErrConfig", err)
	}
}

func TestConfigMissingFile(t *testing.T) {
	if _, err := loadConfig("/nonexistent/path/to/config.toml"); !errors.Is(err, ErrConfig) {
		t.Errorf("missing file: err = %v, want ErrConfig", err)
	}
}

// TestExampleConfigParses guards that the shipped example config is valid and
// leaves voice_data_path absent so catalog data installation can seed it.
func TestExampleConfigParses(t *testing.T) {
	parsed, err := loadConfig("espeak-ng.example.toml")
	if err != nil {
		t.Fatalf("example config does not parse: %v", err)
	}
	if parsed.voiceDataPath != "" {
		t.Fatalf("example voice_data_path = %q, want unset", parsed.voiceDataPath)
	}
	data, err := os.ReadFile("espeak-ng.example.toml")
	if err != nil {
		t.Fatalf("read espeak-ng.example.toml: %v", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(key) == "voice_data_path" {
			t.Fatal("espeak-ng.example.toml must omit active voice_data_path key so catalog seed applies")
		}
	}
}

func TestConfigRateBoundsDefaults(t *testing.T) {
	p, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig(\"\"): %v", err)
	}
	want := rateAxis{min: 80, normal: 175, max: 450}
	if p.rateAxis != want {
		t.Errorf("default rateAxis = %+v, want %+v", p.rateAxis, want)
	}
}

func TestConfigRateBoundsOverride(t *testing.T) {
	body := `rate_min = 375
rate_normal = 500
rate_max = 1500`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	want := rateAxis{min: 375, normal: 500, max: 1500}
	if p.rateAxis != want {
		t.Errorf("rateAxis = %+v, want %+v", p.rateAxis, want)
	}
}

func TestConfigRateBoundsPartialOverride(t *testing.T) {
	body := `rate_max = 600`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	want := rateAxis{min: 80, normal: 175, max: 600}
	if p.rateAxis != want {
		t.Errorf("rateAxis = %+v, want %+v", p.rateAxis, want)
	}
}

func TestConfigRateBoundsInvalid(t *testing.T) {
	cases := map[string]string{
		"min zero":      "rate_min = 0\nrate_normal = 175\nrate_max = 450",
		"min negative":  "rate_min = -1\nrate_normal = 175\nrate_max = 450",
		"max zero":      "rate_min = 80\nrate_normal = 175\nrate_max = 0",
		"max too high":  "rate_min = 80\nrate_normal = 175\nrate_max = 3001",
		"min over norm": "rate_min = 500\nrate_normal = 400\nrate_max = 600",
		"norm over max": "rate_min = 80\nrate_normal = 700\nrate_max = 600",
		"normal zero":   "rate_min = 1\nrate_normal = 0\nrate_max = 600",
	}
	for name, body := range cases {
		path := filepath.Join(t.TempDir(), "c.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: err = %v, want ErrConfig", name, err)
		}
	}
}

func TestConfigDefaultPunctuationTokens(t *testing.T) {
	for _, tc := range []struct {
		in     string
		native int
		token  string
	}{
		{"", punctNone, "none"},
		{"none", punctNone, "none"},
		{"NONE", punctNone, "none"},
		{"some", punctSome, "some"},
		{"all", punctAll, "all"},
	} {
		p, err := (Config{Punctuation: tc.in}).normalize(map[string]bool{})
		if err != nil {
			t.Fatalf("normalize(%q): %v", tc.in, err)
		}
		if p.punctuation != tc.native || p.defaultPunctuation != tc.token {
			t.Errorf("punctuation %q -> (%d,%q), want (%d,%q)", tc.in, p.punctuation, p.defaultPunctuation, tc.native, tc.token)
		}
	}
}
