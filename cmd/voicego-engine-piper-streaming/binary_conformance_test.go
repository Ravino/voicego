//go:build !piper_streaming_real

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"voicego/pkg/sdk/engine/enginetest"
)

// TestEngineBinaryConformance builds the default-tag plugin binary and runs
// the SDK black-box conformance suite against it through the real go-plugin
// handshake and gRPC transport, with an isolated temporary fixture catalogue.
// It complements the in-process CheckEngine test in engine_test.go.
func TestEngineBinaryConformance(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed to locate package directory")
	}
	pkgDir := filepath.Dir(file)

	work := t.TempDir()
	bin := filepath.Join(work, "voicego-engine-piper-streaming")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = pkgDir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build plugin binary: %v\n%s", err, out)
	}

	modelsDir := filepath.Join(work, "models")
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeVoice(t, modelsDir, "en_US-test")
	cfgPath := filepath.Join(work, "config.toml")
	cfg := fmt.Sprintf("models_path = %q\ndefault_language = \"en-US\"\nnum_threads = 1\nload = \"lazy\"\n", modelsDir)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	enginetest.CheckBinary(t, bin, cfgPath)
}
