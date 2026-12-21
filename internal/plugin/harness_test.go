package enginehost

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// stubBinary builds cmd/voicego-engine-stub ONCE per test binary run and returns
// its path. Subsequent calls return the cached path. The binary is named
// "voicego-engine-stub" so Discover finds it by the §4.1 prefix.
var (
	stubOnce sync.Once
	stubPath string
	stubErr  error
)

func buildStub(t testing.TB) string {
	t.Helper()
	stubOnce.Do(func() {
		dir, err := newTestBuildDir("voicego-engine-bin-")
		if err != nil {
			stubErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-stub")
		// Build from the module root (two dirs up from internal/plugin).
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-stub")
		cmd.Dir = moduleRoot(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			stubErr = &buildError{out: string(b), err: berr}
			return
		}
		// Normalize so the test binary never trips discovery's insecure-
		// permissions check regardless of the host umask.
		if cerr := os.Chmod(out, 0o755); cerr != nil {
			stubErr = cerr
			return
		}
		stubPath = out
	})
	if stubErr != nil {
		t.Fatalf("building stub engine: %v", stubErr)
	}
	return stubPath
}

type buildError struct {
	out string
	err error
}

func (e *buildError) Error() string { return e.err.Error() + ": " + e.out }

// moduleRoot returns the voicego module root by walking up from the test's CWD
// (internal/plugin) until go.mod is found.
func moduleRoot(t testing.TB) string {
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

// stubDir lays the built stub binary into a fresh temp dir (the plugin_dir the
// supervisor searches) so Discover picks it up as engine name "stub". Returns
// the dir.
func stubDir(t *testing.T) string {
	t.Helper()
	src := buildStub(t)
	dir := t.TempDir()
	dst := filepath.Join(dir, "voicego-engine-stub")
	linkOrCopy(t, src, dst)
	return dir
}

// stubDirNamed lays the stub binary into a temp dir under a chosen engine name
// (voicego-engine-<name>) so a single stub binary can back multiple engines.
func stubDirNamed(t *testing.T, names ...string) string {
	t.Helper()
	src := buildStub(t)
	dir := t.TempDir()
	for _, n := range names {
		linkOrCopy(t, src, filepath.Join(dir, "voicego-engine-"+n))
	}
	return dir
}

func linkOrCopy(t testing.TB, src, dst string) {
	t.Helper()
	// Keep the search directory and binary owner-only-writable so discovery's
	// insecure-permissions check (mode&0o022) does not reject test fixtures
	// under a permissive host umask.
	if err := os.Chmod(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("chmod plugin dir: %v", err)
	}
	if err := os.Link(src, dst); err != nil {
		in, oerr := os.Open(src) //nolint:gosec // test-built binary path
		if oerr != nil {
			t.Fatalf("open stub: %v", oerr)
		}
		defer in.Close()
		out, cerr := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // test binary
		if cerr != nil {
			t.Fatalf("create stub copy: %v", cerr)
		}
		if _, werr := io.Copy(out, in); werr != nil {
			_ = out.Close()
			t.Fatalf("copy stub: %v", werr)
		}
		if cerr := out.Close(); cerr != nil {
			t.Fatalf("close stub copy: %v", cerr)
		}
	}
	if err := os.Chmod(dst, 0o755); err != nil {
		t.Fatalf("chmod plugin binary: %v", err)
	}
}

// writeStubConfig writes a stub config TOML and returns its path.
func writeStubConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stub.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write stub config: %v", err)
	}
	return path
}

// testLogger returns a logger that writes test output at debug level when -v,
// else discards.
func testLogger(t *testing.T) *slog.Logger {
	t.Helper()
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.DiscardHandler)
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Logf("%s", p)
	return len(p), nil
}

// fastBackoff is a tiny backoff schedule for tests (5 attempts, ~ms each) so the
// DEAD path runs in well under a second instead of 31s.
func fastBackoff() []time.Duration {
	return []time.Duration{
		5 * time.Millisecond,
		5 * time.Millisecond,
		5 * time.Millisecond,
		5 * time.Millisecond,
		5 * time.Millisecond,
	}
}

// waitState polls until the engine reaches want or the deadline elapses.
func waitState(t *testing.T, s *Supervisor, name string, want State, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if got, ok := s.State(name); ok && got == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	got, _ := s.State(name)
	t.Fatalf("engine %q: state %s did not reach %s within %s", name, got, want, within)
}

// drainSynth reads a SynthStream to EOF, returning the chunk count and whether
// any PCM/marks were seen. Stops on error (returned).
func drainSynth(t *testing.T, st *SynthStream) (chunks, pcmChunks, marks int, err error) {
	t.Helper()
	for {
		c, e := st.Recv()
		if e != nil {
			if errors.Is(e, io.EOF) {
				return chunks, pcmChunks, marks, nil
			}
			return chunks, pcmChunks, marks, e
		}
		chunks++
		if len(c.GetPcm()) > 0 {
			pcmChunks++
		}
		if c.GetMark() != nil {
			marks++
		}
	}
}

// newSupervisorForTest builds a supervisor whose discovery is rooted at dir and
// whose engines all read the same configPath. Fast timeouts/backoff.
func newSupervisorForTest(t *testing.T, dir, configPath string, specs []EngineSpec) *Supervisor {
	t.Helper()
	cfg := Config{
		Logger:             testLogger(t),
		RuntimeBase:        shortRuntimeBase(t),
		HealthInterval:     20 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 1 * time.Second,
		KillTimeout:        2 * time.Second,
		Backoff:            fastBackoff(),
		// Existing lifecycle tests pin the v2.3 terminal-DEAD behavior;
		// recovery_test.go constructs supervisors with recovery enabled.
		DisableRecovery: true,
	}
	s, err := New(cfg, dir, specs)
	if err != nil {
		t.Fatalf("New supervisor: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	_ = configPath
	return s
}
