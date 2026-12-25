package testutil

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// FakeEnginePackage is the package path of the fake engine plugin fixture
// binary. It is built on demand by FakeEngineBinary, never installed as part of
// release artifacts.
const FakeEnginePackage = "./internal/testutil/fakeengine/cmd/voicego-engine-fake"

var (
	fakeBuildOnce sync.Once
	fakeBuildPath string
	fakeBuildErr  error

	buildDirsMu sync.Mutex
	buildDirs   []string
)

// ModuleRoot returns the voicego module root by walking up from the test's
// working directory until go.mod is found.
func ModuleRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}

// FakeEngineBinary builds the voicego-engine-fake fixture once per test binary
// and returns the cached binary path. Build output lives in a short temp dir
// under the project scratch root (TmpRoot); CleanupBuilds (or
// scripts/with_test_tmp.sh) removes it.
func FakeEngineBinary(t testing.TB) string {
	t.Helper()
	fakeBuildOnce.Do(func() {
		dir, err := os.MkdirTemp(TmpRoot(t), "vg-fake-")
		if err != nil {
			fakeBuildErr = err
			return
		}
		buildDirsMu.Lock()
		buildDirs = append(buildDirs, dir)
		buildDirsMu.Unlock()
		out := filepath.Join(dir, "voicego-engine-fake")
		cmd := exec.Command("go", "build", "-o", out, FakeEnginePackage)
		cmd.Dir = moduleRootFromCwd()
		if b, berr := cmd.CombinedOutput(); berr != nil {
			fakeBuildErr = fmt.Errorf("go build %s: %v: %s", FakeEnginePackage, berr, strings.TrimSpace(string(b)))
			return
		}
		if cerr := os.Chmod(out, 0o755); cerr != nil {
			fakeBuildErr = cerr
			return
		}
		fakeBuildPath = out
	})
	if fakeBuildErr != nil {
		t.Fatalf("testutil: building fake engine: %v", fakeBuildErr)
	}
	return fakeBuildPath
}

// CleanupBuilds removes build-once fixture directories. Call it from TestMain
// after m.Run:
//
//	func TestMain(m *testing.M) { code := m.Run(); testutil.CleanupBuilds(); os.Exit(code) }
func CleanupBuilds() {
	buildDirsMu.Lock()
	dirs := buildDirs
	buildDirs = nil
	buildDirsMu.Unlock()
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

func moduleRootFromCwd() string {
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "."
		}
		dir = parent
	}
}

// InstallFakeEngine links or copies the built fake engine binary into dir under
// the plugin name voicego-engine-<name> so enginehost discovery finds it as
// engine <name>, and normalizes dir to 0755 and the binary to 0755 (the
// discoverer rejects group/world-writable paths and non-executables). It
// returns the installed binary path.
func InstallFakeEngine(t testing.TB, dir, name string) string {
	t.Helper()
	if err := validateEngineName(name); err != nil {
		t.Fatalf("testutil.InstallFakeEngine: %v", err)
	}
	src := FakeEngineBinary(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create plugin dir %s: %v", dir, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod plugin dir %s: %v", dir, err)
	}
	dst := filepath.Join(dir, "voicego-engine-"+name)
	linkOrCopy(t, src, dst)
	if err := os.Chmod(dst, 0o755); err != nil {
		t.Fatalf("chmod plugin binary %s: %v", dst, err)
	}
	return dst
}

// NewFakeEngineDir creates a fresh t.TempDir() containing the fake engine
// binary under each name. With no names it installs the default "fake" engine.
// It returns the plugin directory.
func NewFakeEngineDir(t testing.TB, names ...string) string {
	t.Helper()
	if len(names) == 0 {
		names = []string{"fake"}
	}
	dir := t.TempDir()
	for _, name := range names {
		InstallFakeEngine(t, dir, name)
	}
	return dir
}

// WriteFakeEngineConfig writes a TOML body to a fresh 0600 file under
// t.TempDir() and returns its path. Callers pass it as EngineSpec.ConfigPath or
// the engine's config in the test daemon config.
func WriteFakeEngineConfig(t testing.TB, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-engine.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write fake engine config: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod fake engine config: %v", err)
	}
	return path
}

func validateEngineName(name string) error {
	if name == "" {
		return fmt.Errorf("engine name is empty")
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`+"\x00") {
		return fmt.Errorf("engine name %q must be a single safe path component", name)
	}
	return nil
}

func linkOrCopy(t testing.TB, src, dst string) {
	t.Helper()
	// Remove any stale target so reinstall in the same dir works; tests use
	// fresh dirs, but this keeps the helper idempotent.
	_ = os.Remove(dst)
	if err := os.Link(src, dst); err == nil {
		return
	}
	in, err := os.Open(src) //nolint:gosec // test-built fixture binary
	if err != nil {
		t.Fatalf("open fake engine %s: %v", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // test fixture binary
	if err != nil {
		t.Fatalf("create fake engine copy %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy fake engine to %s: %v", dst, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close fake engine copy %s: %v", dst, err)
	}
}
