package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func runCLI(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRunHelpAndUsageErrors(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		code   int
		substr string
	}{
		{"global help long", []string{"--help"}, 0, "Usage:"},
		{"global help short", []string{"-h"}, 0, "Usage:"},
		{"global help word", []string{"help"}, 0, "Usage:"},
		{"init help", []string{"init", "--help"}, 0, "voicego-plugin init"},
		{"check help", []string{"check", "--help"}, 0, "voicego-plugin check"},
		{"no args", nil, 2, "Usage:"},
		{"unknown command", []string{"frobnicate"}, 2, "unknown command"},
		{"init missing name", []string{"init"}, 2, "exactly one <name>"},
		{"init invalid name", []string{"init", "bad/name"}, 2, "invalid engine name"},
		{"init invalid name dot", []string{"init", ".hidden"}, 2, "invalid engine name"},
		{"init unknown flag", []string{"init", "ok", "--nope"}, 2, "unknown flag"},
		{"init missing flag value", []string{"init", "ok", "--dir"}, 2, "requires a value"},
		{"check missing binary", []string{"check"}, 2, "exactly one <binary>"},
		{"check extra positional", []string{"check", "a", "b"}, 2, "exactly one <binary>"},
		{"check unknown flag", []string{"check", "voicego-engine-x", "--wat"}, 2, "unknown flag"},
		{"check missing config value", []string{"check", "voicego-engine-x", "--config"}, 2, "requires a value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCLI(tc.args...)
			if code != tc.code {
				t.Fatalf("exit code = %d, want %d (stdout=%q stderr=%q)", code, tc.code, stdout, stderr)
			}
			combined := stdout + stderr
			if !strings.Contains(combined, tc.substr) {
				t.Fatalf("output %q does not contain %q", combined, tc.substr)
			}
		})
	}
}

func TestInitScaffoldBuildCheck(t *testing.T) {
	root := repoRoot(t)
	base := t.TempDir()
	dir := filepath.Join(base, "voicego-engine-hello")

	code, stdout, stderr := runCLI("init", "hello", "--dir", dir, "--voicego", root)
	if code != 0 {
		t.Fatalf("init exit = %d, stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "Scaffolded voicego-engine-hello") {
		t.Fatalf("init stdout = %q", stdout)
	}

	for _, f := range []string{"go.mod", "go.sum", "main.go", "hello.toml", "README.md"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("scaffold missing %s: %v", f, err)
		}
	}
	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(goMod), "module example.com/voicego-engine-hello") {
		t.Fatalf("go.mod missing module line:\n%s", goMod)
	}
	if !strings.Contains(string(goMod), "replace voicego => "+root) {
		t.Fatalf("go.mod missing replace directive:\n%s", goMod)
	}
	if !strings.Contains(string(goMod), "require voicego v0.0.0") {
		t.Fatalf("go.mod missing require voicego:\n%s", goMod)
	}
	if strings.Contains(string(goMod), "sherpa-onnx") || strings.Contains(string(goMod), "BurntSushi") {
		t.Fatalf("go.mod includes root-only requirements:\n%s", goMod)
	}
	mainSrc, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mainSrc), `engineName        = "hello"`) {
		t.Fatalf("main.go missing engine name substitution")
	}
	if strings.Contains(string(mainSrc), "voicego/internal/") {
		t.Fatalf("scaffold imports an internal package")
	}

	// Without --force an existing scaffold must not be overwritten.
	before, _ := os.ReadFile(filepath.Join(dir, "README.md"))
	marker := []byte("\n// local edit\n")
	edited := append(append([]byte(nil), mainSrc...), marker...)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), edited, 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runCLI("init", "hello", "--dir", dir, "--voicego", root)
	if code != 1 || !strings.Contains(stderr, "refusing to overwrite") {
		t.Fatalf("re-init exit = %d stderr=%q, want 1 with refusal", code, stderr)
	}
	stillEdited, _ := os.ReadFile(filepath.Join(dir, "main.go"))
	if !bytes.Equal(stillEdited, edited) {
		t.Fatalf("refused init modified main.go")
	}
	code, _, stderr = runCLI("init", "hello", "--dir", dir, "--voicego="+root, "--force")
	if code != 0 {
		t.Fatalf("forced init exit = %d stderr=%s", code, stderr)
	}
	afterMain, _ := os.ReadFile(filepath.Join(dir, "main.go"))
	if !bytes.Equal(afterMain, mainSrc) {
		t.Fatalf("--force did not restore main.go")
	}
	afterReadme, _ := os.ReadFile(filepath.Join(dir, "README.md"))
	if !bytes.Equal(afterReadme, before) {
		t.Fatalf("--force changed README unexpectedly")
	}

	// Build the scaffold fully offline against the local checkout.
	bin := filepath.Join(dir, "voicego-engine-hello")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build scaffold: %v\n%s", err, out)
	}

	cfg := filepath.Join(dir, "hello.toml")
	code, stdout, stderr = runCLI("check", bin, "--config", cfg)
	if code != 0 {
		t.Fatalf("check scaffold exit = %d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "OK:") {
		t.Fatalf("check stdout = %q", stdout)
	}

	// Flags after the binary and JSON output.
	code, stdout, stderr = runCLI("check", bin, "--json", "--config", cfg)
	if code != 0 {
		t.Fatalf("check --json exit = %d stderr=%s", code, stderr)
	}
	var res checkResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("check --json output is not JSON: %v\n%s", err, stdout)
	}
	if !res.OK || res.Binary != bin || res.Config != cfg || len(res.Errors) != 0 {
		t.Fatalf("unexpected JSON result: %+v", res)
	}

	// A config the scaffold rejects must fail the check and be reported.
	badCfg := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(badCfg, []byte("not_a_key = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runCLI("check", "--json", bin, "--config="+badCfg)
	if code != 1 {
		t.Fatalf("check bad config exit = %d, want 1 (stdout=%s stderr=%s)", code, stdout, stderr)
	}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("check bad config JSON invalid: %v\n%s", err, stdout)
	}
	if res.OK || len(res.Errors) == 0 {
		t.Fatalf("bad config should fail with errors: %+v", res)
	}
	if !strings.Contains(strings.Join(res.Errors, "\n"), "config") {
		t.Fatalf("bad config errors should mention config: %v", res.Errors)
	}
}

func TestInitDetectsVoicegoRoot(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "detected")
	code, _, stderr := runCLI("init", "detected", "--dir", dir)
	if code != 0 {
		t.Fatalf("init without --voicego exit = %d stderr=%s", code, stderr)
	}
	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	wantRoot := repoRoot(t)
	if !strings.Contains(string(goMod), "replace voicego => "+wantRoot) {
		t.Fatalf("go.mod does not point at detected root %s:\n%s", wantRoot, goMod)
	}
}

func TestCheckFailsBrokenBinaryAndMissing(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "voicego-engine-broken")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLI("check", broken)
	if code != 1 {
		t.Fatalf("broken binary check exit = %d, want 1\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout+stderr, "FAIL:") || !strings.Contains(stdout+stderr, "voicego-engine-broken") {
		t.Fatalf("broken check output = %q / %q", stdout, stderr)
	}
	code, stdout, stderr = runCLI("check", "--json", broken)
	if code != 1 {
		t.Fatalf("broken binary --json exit = %d, want 1", code)
	}
	var res checkResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("broken --json invalid: %v\n%s", err, stdout)
	}
	if res.OK || len(res.Errors) == 0 {
		t.Fatalf("broken --json result = %+v", res)
	}

	missing := filepath.Join(dir, "voicego-engine-missing")
	code, _, stderr = runCLI("check", missing)
	if code != 1 {
		t.Fatalf("missing binary check exit = %d, want 1 (stderr=%s)", code, stderr)
	}
	if !strings.Contains(stderr, "FAIL:") {
		t.Fatalf("missing binary stderr = %q", stderr)
	}
}
