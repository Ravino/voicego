//go:build !rhvoice_real && voicego_real_prereq

// Opt-in host-prerequisite compile/run checks for the rhvoice_real backend.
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

// TestRealPrereq_RHVoice is the prerequisite-guarded compile/run check for the
// external RHVoice staticlib engine. Set RHVOICE_ENGINE_DIR to the normalized
// release directory (include/rhvoice_tts.h + libRHVoice_tts.a); when absent
// the test skips with an actionable message. It never opens an audio device.
func TestRealPrereq_RHVoice(t *testing.T) {
	if testing.Short() {
		t.Skip("real compile/run prerequisite test skipped in -short")
	}
	prereqRequireCGO(t)
	engineDir := strings.TrimSpace(os.Getenv("RHVOICE_ENGINE_DIR"))
	if engineDir == "" {
		t.Skip("RHVOICE_ENGINE_DIR not set (normalized RHVoice engine input); skipping compile/run test")
	}
	header := filepath.Join(engineDir, "include", "rhvoice_tts.h")
	staticlib := filepath.Join(engineDir, "libRHVoice_tts.a")
	if _, err := os.Stat(staticlib); err != nil {
		staticlib = filepath.Join(engineDir, "lib", "libRHVoice_tts.a")
	}
	for label, path := range map[string]string{
		"header":    header,
		"staticlib": staticlib,
	} {
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() {
			t.Skipf("normalized RHVoice %s missing at %s; run resolve_plugin_inputs.py engine (skipping compile/run test)", label, path)
		}
	}
	goEnv := append(os.Environ(),
		"CGO_ENABLED=1",
		"CGO_CFLAGS=-I"+filepath.Join(engineDir, "include"),
		"CGO_LDFLAGS="+strings.Join([]string{
			staticlib,
			"-Wl,--push-state,-Bstatic",
			"-lstdc++",
			"-lgcc",
			"-lgcc_eh",
			"-Wl,--pop-state",
			"-lm",
			"-lpthread",
			"-ldl",
		}, " "),
	)
	exe := filepath.Join(t.TempDir(), "voicego-engine-rhvoice")
	if out, err := prereqRunGoWith(t, 2*time.Minute, goEnv, "build", "-tags", "rhvoice_real", "-o", exe, "."); err != nil {
		t.Fatalf("go build -tags rhvoice_real failed despite normalized engine input: %v\n%s", err, out)
	}
	dataParents := []string{}
	if p := strings.TrimSpace(os.Getenv("RHVOICE_TEST_VOICE_DATA_PATH")); p != "" {
		dataParents = append(dataParents, p)
	}
	dataParents = append(dataParents, "/usr/share/RHVoice", "/usr/local/share/RHVoice")
	foundData := false
	for _, path := range dataParents {
		v, err1 := os.Stat(filepath.Join(path, "voices"))
		l, err2 := os.Stat(filepath.Join(path, "languages"))
		if err1 == nil && v.IsDir() && err2 == nil && l.IsDir() {
			foundData = true
			break
		}
	}
	if !foundData {
		t.Skip("RHVoice binary compiled OK, but voices/+languages/ data is absent; set RHVOICE_TEST_VOICE_DATA_PATH or install the voice pack")
	}
	out, err := prereqRunGoWith(t, 2*time.Minute, goEnv, "test", "-count=1", "-tags", "rhvoice_real", "-run", "^TestReal_Catalogue$", ".")
	if err != nil {
		t.Fatalf("RHVoice real test failed: %v\n%s", err, out)
	}
}
