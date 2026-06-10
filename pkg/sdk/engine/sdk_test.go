package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestConfigPathUnset(t *testing.T) {
	t.Setenv(enginev1.PluginConfigEnv, "")
	if _, err := ConfigPath(); !errors.Is(err, ErrNoConfig) {
		t.Errorf("ConfigPath unset = %v, want ErrNoConfig", err)
	}
}

func TestConfigPathAndBytes(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "engine.toml")
	const body = "key = \"value\"\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(enginev1.PluginConfigEnv, p)

	gotPath, err := ConfigPath()
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	if gotPath != p {
		t.Errorf("ConfigPath = %q, want %q", gotPath, p)
	}
	b, err := ConfigBytes()
	if err != nil {
		t.Fatalf("ConfigBytes: %v", err)
	}
	if string(b) != body {
		t.Errorf("ConfigBytes = %q, want %q", b, body)
	}
}

func TestConfigBytesMissingFile(t *testing.T) {
	t.Setenv(enginev1.PluginConfigEnv, filepath.Join(t.TempDir(), "nope.toml"))
	if _, err := ConfigBytes(); err == nil {
		t.Error("ConfigBytes on missing file should error (plugin-side init failure, §4.6)")
	}
}
