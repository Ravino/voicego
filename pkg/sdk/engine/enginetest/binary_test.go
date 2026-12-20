package enginetest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// repoRoot walks up from this test file to the voicego root module.
func repoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(file)
	for {
		b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil && strings.HasPrefix(string(b), "module voicego\n") {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not find the voicego root module above %s", filepath.Dir(file))
		}
		dir = parent
	}
}

func runGo(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s (in %s) failed: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

func TestCheckBinarySkeleton(t *testing.T) {
	root := repoRoot(t)
	out := filepath.Join(t.TempDir(), "voicego-engine-skeleton")
	runGo(t, root, "build", "-o", out, "./examples/skeleton")
	CheckBinary(t, out, "")
}

func TestCheckBinaryExternalExample(t *testing.T) {
	root := repoRoot(t)
	exampleDir := filepath.Join(root, "examples", "external-engine")
	out := filepath.Join(t.TempDir(), "voicego-engine-hello")
	runGo(t, exampleDir, "build", "-o", out, ".")
	// Without a config: the host omits VOICEGO_PLUGIN_CONFIG; defaults apply.
	CheckBinary(t, out, "")
	// With the sample config: the host passes the path; the plugin parses it.
	CheckBinary(t, out, filepath.Join(exampleDir, "hello.toml"))
}

// buildBrokenPlugin materializes testdata/brokenplugin/main.go into a temporary
// nested module (replace voicego => repo root) and builds
// voicego-engine-broken from it. The module uses only public voicego packages.
func buildBrokenPlugin(t testing.TB, root string) string {
	t.Helper()
	srcPath := filepath.Join(root, "pkg", "sdk", "engine", "enginetest", "testdata", "brokenplugin", "main.go")
	src, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatalf("read broken plugin source: %v", err)
	}
	rootMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read root go.mod: %v", err)
	}
	var dirVars []string
	for _, line := range strings.Split(string(rootMod), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "go ") || strings.HasPrefix(line, "toolchain ") {
			dirVars = append(dirVars, line)
		}
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatalf("read root go.sum: %v", err)
	}
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), src, 0o644); err != nil {
		t.Fatalf("write broken plugin main.go: %v", err)
	}
	goMod := "module example.com/voicego-engine-broken\n\n" +
		strings.Join(dirVars, "\n") + "\n\n" +
		"require voicego v0.0.0\n\n" +
		"replace voicego => " + root + "\n"
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write broken plugin go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.sum"), sum, 0o644); err != nil {
		t.Fatalf("write broken plugin go.sum: %v", err)
	}
	outDir := t.TempDir()
	out := filepath.Join(outDir, "voicego-engine-broken")
	runGo(t, modDir, "build", "-mod=mod", "-o", out, ".")
	return out
}

func TestCheckBinaryBrokenPlugin(t *testing.T) {
	root := repoRoot(t)
	broken := buildBrokenPlugin(t, root)
	out, err := runHelper(t, "broken-binary", brokenBinVar+"="+broken)
	if err == nil {
		t.Fatalf("expected the broken-plugin helper to fail, but it passed:\n%s", out)
	}
	for _, want := range []string{
		"binary suffix",                 // EngineInfo.name mismatch
		"Synthesize:",                   // invalid PCM chunk / SDK rejection
		"GetInfo: RPC failed",           // panic in Info (crash or SDK recovery)
		"must be named voicego-engine-", // bad binary filename
		"stat config",                   // missing config file
	} {
		if !strings.Contains(out, want) {
			t.Errorf("broken-plugin output missing diagnostic %q\n--- output ---\n%s", want, out)
		}
	}
}

func runBrokenBinary(t *testing.T) {
	bin := os.Getenv(brokenBinVar)
	if bin == "" {
		t.Fatal("broken binary path not set")
	}
	t.Run("name", func(t *testing.T) {
		t.Setenv("ENGINETEST_BREAK", "name")
		CheckBinary(t, bin, "")
	})
	t.Run("format", func(t *testing.T) {
		t.Setenv("ENGINETEST_BREAK", "format")
		CheckBinary(t, bin, "")
	})
	t.Run("panic", func(t *testing.T) {
		t.Setenv("ENGINETEST_BREAK", "panic")
		CheckBinary(t, bin, "")
	})
	t.Run("bad_binary_name", func(t *testing.T) {
		CheckBinary(t, filepath.Join(filepath.Dir(bin), "not-a-plugin"), "")
	})
	t.Run("bad_config", func(t *testing.T) {
		t.Setenv("ENGINETEST_BREAK", "name")
		CheckBinary(t, bin, filepath.Join(filepath.Dir(bin), "missing.toml"))
	})
}
