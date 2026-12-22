package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// w0IsolateEnv gives a test private XDG_CONFIG_HOME and HOME roots so no
// host engines.d directory can influence loading. It returns the temp base,
// the XDG config root, and HOME.
func w0IsolateEnv(t *testing.T) (base, xdg, home string) {
	t.Helper()
	base = t.TempDir()
	xdg = filepath.Join(base, "xdg")
	home = filepath.Join(base, "home")
	if err := os.MkdirAll(xdg, 0o700); err != nil {
		t.Fatalf("mkdir xdg: %v", err)
	}
	if err := os.Chmod(xdg, 0o700); err != nil {
		t.Fatalf("chmod xdg: %v", err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatalf("chmod home: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", home)
	return base, xdg, home
}

func w0Mkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func w0Write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir parent %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	// The host umask may tighten or widen requested bits; set the exact mode
	// permission tests rely on.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// w0Root returns a minimal root config with the given defaults.engine and
// additional TOML body appended.
func w0Root(defaultEngine, extraBody string) string {
	return `[transports.unix]
enabled = true
path = "/tmp/voicego-w0-test.sock"

[defaults]
engine = "` + defaultEngine + `"
output_module = "null"

` + extraBody
}

func w0DropInContent(name, extra string) string {
	s := "[[engines.engine]]\nname = \"" + name + "\"\n"
	if extra != "" {
		s += extra
	}
	return s
}

func w0WantError(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", sub)
	}
	if !strings.Contains(err.Error(), sub) {
		t.Fatalf("error = %q, want substring %q", err.Error(), sub)
	}
}

func w0WantPathError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected *fs.PathError, got nil")
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) {
		t.Fatalf("error %v (%T) does not unwrap to *fs.PathError", err, err)
	}
}
