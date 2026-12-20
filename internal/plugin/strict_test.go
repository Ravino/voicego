package enginehost

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestStrictEagerBootFailureFatal: validate="strict" turns an eager engine's
// spawn/Validate failure into a fatal Boot error even when a healthy sibling
// exists (ADR-0007 §2.7).
func TestStrictEagerBootFailureFatal(t *testing.T) {
	t.Parallel()
	dir := stubDirNamed(t, "good", "bad")
	goodCfg := writeStubConfig(t, `mode = "silence"`)
	badCfg := writeStubConfig(t, `mode = "validate_fail"`)
	s := newSupervisorForTest(t, dir, "", []EngineSpec{
		{Name: "good", Load: LoadEager, ConfigPath: goodCfg, Validate: ValidatePolicyWarn},
		{Name: "bad", Load: LoadEager, ConfigPath: badCfg, Validate: ValidatePolicyStrict},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := s.Boot(ctx)
	if err == nil {
		t.Fatal("Boot succeeded under validate=strict with a failing eager engine")
	}
	if !strings.Contains(err.Error(), "validate=strict") || !strings.Contains(err.Error(), `"bad"`) {
		t.Fatalf("Boot strict error = %v, want engine name + validate=strict", err)
	}
	// Boot teardown must not leak the healthy sibling's plugin runtime dirs or
	// process; shutdown remains safe/idempotent.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	if serr := s.Shutdown(shutCtx); serr != nil {
		t.Fatalf("Shutdown after strict boot failure: %v", serr)
	}
}

// TestStrictLazyFirstSpawnFailureKeepsDaemonUp: a lazy strict engine that fails
// at first use excludes itself, logs ERROR, and returns an engine failure for
// that EnsureReady while the healthy sibling stays READY (ADR-0007 §2.7).
func TestStrictLazyFirstSpawnFailureKeepsDaemonUp(t *testing.T) {
	t.Parallel()
	dir := stubDirNamed(t, "good", "lazybad")
	goodCfg := writeStubConfig(t, `mode = "silence"`)
	badCfg := writeStubConfig(t, `mode = "validate_fail"`)
	var logBuf bytes.Buffer
	cfg := Config{
		Logger:             slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		HealthInterval:     20 * time.Millisecond,
		HealthPingTimeout:  150 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 200 * time.Millisecond,
		KillTimeout:        500 * time.Millisecond,
		Backoff:            fastBackoff(),
		RuntimeBase:        shortRuntimeBase(t),
	}
	s, err := New(cfg, dir, []EngineSpec{
		{Name: "good", Load: LoadEager, ConfigPath: goodCfg},
		{Name: "lazybad", Load: LoadLazy, ConfigPath: badCfg, Validate: ValidatePolicyStrict},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot should succeed (lazy preflight only): %v", err)
	}
	if st, _ := s.State("lazybad"); st != StateRegistered {
		t.Fatalf("lazybad state after boot = %s, want REGISTERED", st)
	}
	if _, err := s.EnsureReady(ctx, "lazybad"); !errors.Is(err, ErrEngineExcluded) {
		t.Fatalf("EnsureReady(lazybad) = %v, want ErrEngineExcluded", err)
	}
	if !strings.Contains(logBuf.String(), "validate=strict") {
		t.Errorf("strict lazy failure not logged at ERROR:\n%s", logBuf.String())
	}
	if st, _ := s.State("good"); st != StateReady {
		t.Errorf("good engine state = %s, want READY after lazy failure", st)
	}
	if _, err := s.EnsureReady(ctx, "good"); err != nil {
		t.Errorf("good EnsureReady after lazy failure: %v", err)
	}
	if !s.Healthy() {
		t.Error("supervisor unhealthy after lazy strict failure; daemon should stay up")
	}
}

// TestStandaloneEnvDoesNotLeakToChild: a host with VOICEGO_ENGINE_STANDALONE=1
// exported must still spawn a normal go-plugin child that reaches READY (if
// the variable leaked, Serve would skip the handshake and bind 7700 instead).
func TestStandaloneEnvDoesNotLeakToChild(t *testing.T) {
	// Not parallel: mutates process env.
	t.Setenv("VOICEGO_ENGINE_STANDALONE", "1")
	t.Setenv("VOICEGO_ENGINE_FUTURE_FLAG", "1")
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newSupervisorForTest(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot with VOICEGO_ENGINE_STANDALONE=1 in host env: %v", err)
	}
	if st, _ := s.State("stub"); st != StateReady {
		t.Fatalf("stub state = %s, want READY (env leak would break handshake)", st)
	}
}

// TestNewLogsShadowWarningOnce: cross-dir shadowing logs a boot WARN naming the
// winner and the shadowed path; the winning binary is used.
func TestNewLogsShadowWarningOnce(t *testing.T) {
	// Not parallel: uses XDG_DATA_HOME.
	xdg := safeDir(t)
	t.Setenv("XDG_DATA_HOME", xdg)
	userDir := filepath.Join(xdg, "voicego", "plugins")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(xdg, "voicego"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pluginDir := safeDir(t)
	src := buildStub(t)
	linkOrCopy(t, src, filepath.Join(pluginDir, "voicego-engine-stub"))
	linkOrCopy(t, src, filepath.Join(userDir, "voicego-engine-stub"))

	var logBuf bytes.Buffer
	cfg := Config{
		Logger:      slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		RuntimeBase: shortRuntimeBase(t),
	}
	s, err := New(cfg, pluginDir, []EngineSpec{{Name: "stub", Load: LoadLazy}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	logs := logBuf.String()
	if got := strings.Count(logs, "engine binary shadowed by earlier search dir"); got != 1 {
		t.Fatalf("shadow warning count = %d, want 1\n%s", got, logs)
	}
	if !strings.Contains(logs, filepath.Join(userDir, "voicego-engine-stub")) {
		t.Errorf("shadow warning missing shadowed path:\n%s", logs)
	}
}
