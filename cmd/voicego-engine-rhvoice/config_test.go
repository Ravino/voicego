package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestConfigDefaults(t *testing.T) {
	p, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig(\"\"): %v", err)
	}
	if p.dataPath != "" || p.defaultVoice != "" || p.defaultLanguage != "" {
		t.Errorf("expected empty defaults, got %+v", p)
	}
	if p.punctuation != punctDefault {
		t.Errorf("default punctuation = %d, want default(%d)", p.punctuation, punctDefault)
	}
	if p.defaultPunctuation != "" {
		t.Errorf("defaultPunctuation = %q, want empty for native default", p.defaultPunctuation)
	}
	if p.capitals != capsDefault {
		t.Errorf("default capitals = %d, want default(%d)", p.capitals, capsDefault)
	}
}

func TestConfigParseAll(t *testing.T) {
	body := `data_path = "/usr/share/RHVoice"
default_voice = "Irina"
default_language = "ru"
punctuation = "some"
capitals = "word"`
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if p.dataPath != "/usr/share/RHVoice" {
		t.Errorf("dataPath = %q", p.dataPath)
	}
	if p.defaultVoice != "Irina" || p.defaultLanguage != "ru" {
		t.Errorf("voice/lang = %q/%q", p.defaultVoice, p.defaultLanguage)
	}
	if p.punctuation != punctSome {
		t.Errorf("punctuation = %d, want some(%d)", p.punctuation, punctSome)
	}
	if p.defaultPunctuation != "some" {
		t.Errorf("defaultPunctuation = %q, want some", p.defaultPunctuation)
	}
	if p.capitals != capsWord {
		t.Errorf("capitals = %d, want word(%d)", p.capitals, capsWord)
	}
}

func TestConfigBadPunctuation(t *testing.T) {
	body := `punctuation = "loud"`
	path := filepath.Join(t.TempDir(), "c.toml")
	_ = os.WriteFile(path, []byte(body), 0o600)
	if _, err := loadConfig(path); !errors.Is(err, ErrConfig) {
		t.Errorf("bad punctuation: err = %v, want ErrConfig", err)
	}
}

func TestConfigBadCapitals(t *testing.T) {
	body := `capitals = "loud"`
	path := filepath.Join(t.TempDir(), "c.toml")
	_ = os.WriteFile(path, []byte(body), 0o600)
	if _, err := loadConfig(path); !errors.Is(err, ErrConfig) {
		t.Errorf("bad capitals: err = %v, want ErrConfig", err)
	}
}

func TestConfigMissingFile(t *testing.T) {
	if _, err := loadConfig("/nonexistent/path/to/config.toml"); !errors.Is(err, ErrConfig) {
		t.Errorf("missing file: err = %v, want ErrConfig", err)
	}
}

// TestExampleConfigParses guards that the shipped example config is valid.
func TestExampleConfigParses(t *testing.T) {
	if _, err := loadConfig("rhvoice.example.toml"); err != nil {
		t.Fatalf("example config does not parse: %v", err)
	}
}

func TestConfigDefaultPunctuationTokens(t *testing.T) {
	for _, tc := range []struct {
		in     string
		native int
		token  string
	}{
		{"", punctDefault, ""},
		{"default", punctDefault, ""},
		{"none", punctNone, "none"},
		{"some", punctSome, "some"},
		{"ALL", punctAll, "all"},
	} {
		p, err := (Config{Punctuation: tc.in}).normalize()
		if err != nil {
			t.Fatalf("normalize(%q): %v", tc.in, err)
		}
		if p.punctuation != tc.native || p.defaultPunctuation != tc.token {
			t.Errorf("punctuation %q -> (%d,%q), want (%d,%q)", tc.in, p.punctuation, p.defaultPunctuation, tc.native, tc.token)
		}
	}
}
