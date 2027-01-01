//go:build !piper_real && voicego_real_prereq

// Opt-in host-prerequisite compile/run checks for the piper_real backend.
// This file is built only with the explicit `voicego_real_prereq` tag (see
// `make real-prereq-tests`), so the default stub-only `make test` / `make race`
// lanes never invoke real-tag builds and stay portable on CGO_ENABLED=0 or
// compiler-less hosts.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func prereqGoTool(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("GO"); p != "" {
		return p
	}
	p := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if lp, err := exec.LookPath("go"); err == nil {
		return lp
	}
	t.Skip("go tool not found (set GO or PATH); skipping real compile/run test")
	return ""
}

// prereqRunGoWith runs the go tool in its own process group and kills the whole
// group on timeout, so compiler/linker children (cc1, as, ld) cannot outlive a
// timed-out nested build. WaitDelay bounds pipe waits after cancellation.
func prereqRunGoWith(t *testing.T, timeout time.Duration, env []string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, prereqGoTool(t), args...)
	if env != nil {
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func prereqRunGo(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return prereqRunGoWith(t, 2*time.Minute, nil, args...)
}

// prereqRequireCGO skips cleanly when the toolchain cannot build cgo packages
// (CGO_ENABLED=0 in the environment or via `go env`).
func prereqRequireCGO(t *testing.T) {
	t.Helper()
	if strings.TrimSpace(os.Getenv("CGO_ENABLED")) == "0" {
		t.Skip("CGO_ENABLED=0; real backend requires cgo (skipping compile/run test)")
	}
	out, err := prereqRunGoWith(t, 20*time.Second, nil, "env", "CGO_ENABLED")
	if err != nil || strings.TrimSpace(out) != "1" {
		t.Skipf("cgo is not enabled for toolchain %s (%v: %s); skipping compile/run test",
			prereqGoTool(t), err, strings.TrimSpace(out))
	}
}

// prereqRequireCC skips cleanly when no host C compiler is available.
func prereqRequireCC(t *testing.T) {
	t.Helper()
	if cc := os.Getenv("CC"); cc != "" {
		if _, err := exec.LookPath(cc); err == nil {
			return
		}
	}
	if _, err := exec.LookPath("cc"); err == nil {
		return
	}
	if _, err := exec.LookPath("gcc"); err == nil {
		return
	}
	t.Skip("C compiler not found (set CC); skipping real compile/run test")
}

// prereqProbeCC checks the C header + library link flags with the host C
// compiler, mirroring scripts/check_native_prereqs.sh. Returns the list of
// missing prerequisite descriptions (empty when present).
func prereqProbeCC(t *testing.T, header string, libFlags ...string) []string {
	t.Helper()
	cc := os.Getenv("CC")
	if cc == "" {
		cc, _ = exec.LookPath("cc")
	}
	if cc == "" {
		cc, _ = exec.LookPath("gcc")
	}
	if cc == "" {
		return []string{"C compiler not found (set CC)"}
	}
	var missing []string
	hdr := exec.Command(cc, "-E", "-x", "c", "-")
	hdr.Stdin = strings.NewReader("#include <" + header + ">\n")
	if out, err := hdr.CombinedOutput(); err != nil {
		missing = append(missing, fmt.Sprintf("header <%s> (%v: %s)", header, err, firstLine(out)))
	}
	linkArgs := []string{"-x", "c", "-", "-o", os.DevNull}
	linkArgs = append(linkArgs, libFlags...)
	link := exec.Command(cc, linkArgs...)
	link.Stdin = strings.NewReader("int main(void){return 0;}\n")
	if out, err := link.CombinedOutput(); err != nil {
		missing = append(missing, fmt.Sprintf("link %v (%v: %s)", libFlags, err, firstLine(out)))
	}
	return missing
}

func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func prereqAnyDir(paths ...string) bool {
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

// TestRealPrereq_Piper is the prerequisite-guarded compile/run check for the
// external piper staticlib engine. Set PIPER_ENGINE_DIR to the normalized
// release directory (include/piper_tts.h + libpiper_tts.a + lib/ runtime libs);
// when absent the test skips with an actionable message. It never opens an
// audio device.
func TestRealPrereq_Piper(t *testing.T) {
	if testing.Short() {
		t.Skip("real compile/run prerequisite test skipped in -short")
	}
	prereqRequireCGO(t)
	prereqRequireCC(t)
	engineDir := strings.TrimSpace(os.Getenv("PIPER_ENGINE_DIR"))
	if engineDir == "" {
		t.Skip("PIPER_ENGINE_DIR not set (normalized piper engine input); skipping compile/run test")
	}
	header := filepath.Join(engineDir, "include", "piper_tts.h")
	staticlib := filepath.Join(engineDir, "libpiper_tts.a")
	if _, err := os.Stat(staticlib); err != nil {
		staticlib = filepath.Join(engineDir, "lib", "libpiper_tts.a")
	}
	runtimeLibs := []string{
		"libsherpa-onnx-c-api.so",
		"libsherpa-onnx-cxx-api.so",
		"libonnxruntime.so",
		"libstdc++.so.6",
		"libgcc_s.so.1",
	}
	for label, path := range map[string]string{
		"header":    header,
		"staticlib": staticlib,
	} {
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() {
			t.Skipf("normalized piper %s missing at %s; run resolve_plugin_inputs.py engine (skipping compile/run test)", label, path)
		}
	}
	libDir := filepath.Join(engineDir, "lib")
	for _, name := range runtimeLibs {
		st, err := os.Stat(filepath.Join(libDir, name))
		if err != nil || !st.Mode().IsRegular() {
			t.Skipf("normalized piper runtime library missing: %s; run resolve_plugin_inputs.py engine (skipping compile/run test)", filepath.Join(libDir, name))
		}
	}
	ldflags := []string{staticlib, "-L" + libDir, "-Wl,-rpath-link," + libDir}
	for _, name := range runtimeLibs {
		ldflags = append(ldflags, "-l:"+name)
	}
	ldflags = append(ldflags, "-Wl,--no-as-needed", "-lm", "-lpthread", "-ldl")
	goEnv := append(os.Environ(),
		"CGO_ENABLED=1",
		"CGO_CFLAGS=-I"+filepath.Join(engineDir, "include"),
		"CGO_LDFLAGS="+strings.Join(ldflags, " "),
	)
	exe := filepath.Join(t.TempDir(), "voicego-engine-piper")
	if out, err := prereqRunGoWith(t, 2*time.Minute, goEnv, "build", "-tags", "piper_real", "-o", exe, "."); err != nil {
		t.Fatalf("go build -tags piper_real failed despite normalized engine input: %v\n%s", err, out)
	}
	modelRoot := strings.TrimSpace(os.Getenv("PIPER_TEST_MODELS_DIR"))
	if modelRoot == "" {
		for _, cand := range []string{"/usr/share/voicego/piper-models", "/usr/local/share/voicego/piper-models", "/tmp/sherpapiper"} {
			if prereqAnyDir(cand) {
				modelRoot = cand
				break
			}
		}
	}
	if modelRoot == "" || !prereqAnyDir(modelRoot) {
		t.Skip("piper binary compiled OK, but no piper models directory is present; set PIPER_TEST_MODELS_DIR")
	}
	runEnv := append(goEnv,
		"PIPER_TEST_MODELS_DIR="+modelRoot,
		"LD_LIBRARY_PATH="+libDir,
	)
	out, err := prereqRunGoWith(t, 2*time.Minute, runEnv, "test", "-count=1", "-tags", "piper_real", "-run", "^TestReal_Catalogue$", ".")
	if err != nil {
		t.Fatalf("piper real test failed: %v\n%s", err, out)
	}
}
