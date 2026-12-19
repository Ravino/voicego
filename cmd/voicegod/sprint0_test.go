package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRun_ValidatesConfigBeforeStartup: run() must call config.Validate before
// spawning plugins or binding sockets; an over-ceiling max_frame_size must be
// rejected without creating the socket.
func TestRun_ValidatesConfigBeforeStartup(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")
	cfg := filepath.Join(dir, "voicegod.toml")
	body := fmt.Sprintf(`[transports.unix]
enabled = true
path = %q

[defaults]
engine = "e"
output_module = "o"

[ssip.limits]
max_frame_size = 999999999
`, sock)
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	err := run(t.Context(), cfg, time.Second)
	if err == nil {
		t.Fatal("run accepted max_frame_size over the 16 MiB ceiling")
	}
	if !strings.Contains(err.Error(), "max_frame_size") {
		t.Errorf("run error = %v, want max_frame_size validation failure", err)
	}
	if _, statErr := os.Lstat(sock); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("socket was created before validation (stat err=%v)", statErr)
	}
}

// TestRun_RejectsUnknownConfigKey: strict root-key decoding is wired into the
// daemon startup path.
func TestRun_RejectsUnknownConfigKey(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "voicegod.toml")
	body := fmt.Sprintf(`[server]
max_connection = 5

[transports.unix]
enabled = true
path = %q

[defaults]
engine = "e"
output_module = "o"
`, filepath.Join(dir, "voicego.sock"))
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	err := run(t.Context(), cfg, time.Second)
	if err == nil {
		t.Fatal("run accepted an unknown root config key")
	}
	if !strings.Contains(err.Error(), "max_connection") {
		t.Errorf("run error = %v, want unknown-key failure naming max_connection", err)
	}
}

// TestLint_RejectsInvalidLimits: -lint runs the same config.Validate as a
// normal start and reports schema/limit failures before booting the supervisor.
func TestLint_RejectsInvalidLimits(t *testing.T) {
	f := setupLintFixture(t, lintFixtureOpts{
		engineName:      "stubeng",
		defEngine:       "stubeng",
		defOutputModule: "null",
	})
	data, err := os.ReadFile(f.rootPath)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	data = append(data, []byte("\n[ssip.limits]\nmax_frame_size = 999999999\n")...)
	if err := os.WriteFile(f.rootPath, data, 0o600); err != nil {
		t.Fatalf("rewrite fixture: %v", err)
	}
	err = lintConfig(f.rootPath)
	if err == nil {
		t.Fatal("lintConfig accepted max_frame_size over the ceiling")
	}
	if !strings.Contains(err.Error(), "max_frame_size") {
		t.Errorf("lint error = %v, want max_frame_size validation failure", err)
	}
}
