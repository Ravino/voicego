package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildBrokenPluginCLI materializes enginetest's brokenplugin testdata in a
// fresh nested module (replace voicego => repo root) and builds it as
// voicego-engine-broken, mirroring the external-module workflow.
func buildBrokenPluginCLI(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	srcPath := filepath.Join(root, "pkg", "sdk", "engine", "enginetest", "testdata", "brokenplugin", "main.go")
	src, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatalf("read broken plugin source: %v", err)
	}
	rootMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read root go.mod: %v", err)
	}
	var header []string
	for _, line := range strings.Split(string(rootMod), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "go ") || strings.HasPrefix(line, "toolchain ") {
			header = append(header, line)
		}
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatalf("read root go.sum: %v", err)
	}
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), src, 0o644); err != nil {
		t.Fatalf("write broken main.go: %v", err)
	}
	goMod := "module example.com/voicego-engine-broken\n\n" +
		strings.Join(header, "\n") + "\n\n" +
		"require voicego v0.0.0\n\n" +
		"replace voicego => " + root + "\n"
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write broken go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.sum"), sum, 0o644); err != nil {
		t.Fatalf("write broken go.sum: %v", err)
	}
	out := filepath.Join(t.TempDir(), "voicego-engine-broken")
	build := exec.Command("go", "build", "-mod=mod", "-o", out, ".")
	build.Dir = modDir
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build broken plugin: %v\n%s", err, b)
	}
	return out
}

// TestCheckBrokenPluginDiagnostics drives `voicego-plugin check` against the
// external brokenplugin fixture for each injected defect and asserts the CLI
// exits 1 with actionable JSON/text diagnostics.
func TestCheckBrokenPluginDiagnostics(t *testing.T) {
	bin := buildBrokenPluginCLI(t)
	cases := []struct {
		mode string
		want string
	}{
		{"name", "binary suffix"},
		{"format", "Synthesize"},
		{"panic", "GetInfo"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("ENGINETEST_BREAK", tc.mode)
			code, stdout, stderr := runCLI("check", "--json", bin)
			if code != 1 {
				t.Fatalf("check --json exit = %d, want 1\nstdout=%s\nstderr=%s", code, stdout, stderr)
			}
			var res checkResult
			if err := json.Unmarshal([]byte(stdout), &res); err != nil {
				t.Fatalf("check --json invalid JSON: %v\n%s", err, stdout)
			}
			if res.OK {
				t.Fatalf("check --json reported OK for defect %s: %+v", tc.mode, res)
			}
			if res.Binary != bin {
				t.Fatalf("check --json binary = %q, want %q", res.Binary, bin)
			}
			joined := strings.Join(res.Errors, "\n")
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("check --json errors for %s missing %q:\n%s", tc.mode, tc.want, joined)
			}
		})
	}

	t.Run("non-json output", func(t *testing.T) {
		t.Setenv("ENGINETEST_BREAK", "format")
		code, stdout, stderr := runCLI("check", bin)
		if code != 1 {
			t.Fatalf("check exit = %d, want 1\nstdout=%s\nstderr=%s", code, stdout, stderr)
		}
		if !strings.Contains(stderr, "FAIL:") || !strings.Contains(stderr, "Synthesize") {
			t.Fatalf("check stderr not actionable: stdout=%q stderr=%q", stdout, stderr)
		}
	})

	t.Run("bad binary name", func(t *testing.T) {
		badName := filepath.Join(t.TempDir(), "not-a-plugin")
		data, err := os.ReadFile(bin)
		if err != nil {
			t.Fatalf("read built plugin: %v", err)
		}
		if err := os.WriteFile(badName, data, 0o755); err != nil {
			t.Fatalf("write bad-name copy: %v", err)
		}
		code, stdout, _ := runCLI("check", "--json", badName)
		if code != 1 {
			t.Fatalf("bad-name check exit = %d, want 1 (stdout=%s)", code, stdout)
		}
		var res checkResult
		if err := json.Unmarshal([]byte(stdout), &res); err != nil {
			t.Fatalf("bad-name JSON invalid: %v\n%s", err, stdout)
		}
		if res.OK || !strings.Contains(strings.Join(res.Errors, "\n"), "must be named voicego-engine-") {
			t.Fatalf("bad-name result = %+v, want naming diagnostic", res)
		}
	})
}
