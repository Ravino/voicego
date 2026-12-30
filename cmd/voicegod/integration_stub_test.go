package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/engine"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	sinkfactory "voicego/internal/sink/factory"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// ---- stub engine plugin build + supervisor harness (Phase 4.4 integration) ----
//
// These integration tests exercise the REAL 4.4 path: SSIP → dispatcher →
// stub plugin (gRPC) → null sink. The in-process engine path is superseded, so
// every scenario boots an engine-plugin supervisor over cmd/voicego-engine-stub
// (the configurable test engine) and routes SPEAK through it.

var (
	stubBuildOnce sync.Once
	stubBuildPath string
	stubBuildErr  error
)

// buildStubBinary compiles cmd/voicego-engine-stub once per test binary run.
func buildStubBinary(t testing.TB) string {
	t.Helper()
	stubBuildOnce.Do(func() {
		dir, err := newTestBuildDir("voicegod-stub-bin-")
		if err != nil {
			stubBuildErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-stub")
		cmd := exec.Command("go", "build", "-o", out, "./cmd/voicego-engine-stub")
		cmd.Dir = moduleRootDir(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			stubBuildErr = &stubBuildError{out: string(b), err: berr}
			return
		}
		stubBuildPath = out
	})
	if stubBuildErr != nil {
		t.Fatalf("build stub engine: %v", stubBuildErr)
	}
	return stubBuildPath
}

type stubBuildError struct {
	out string
	err error
}

func (e *stubBuildError) Error() string { return e.err.Error() + ": " + e.out }

func moduleRootDir(t testing.TB) string {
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

// shortRuntimeBase returns a short temp directory used as the supervisor's
// plugin runtime base. Keeping test supervisors out of $XDG_RUNTIME_DIR/voicego
// isolates them from any live production daemon's runtime lock/dirs and avoids
// leaving stale plugin-dir entries under the user's real runtime directory.
// The short name keeps go-plugin UNIX socket paths under Linux's 108-byte
// sun_path limit.
func shortRuntimeBase(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vg-rt-")
	if err != nil {
		t.Fatalf("mkdtemp runtime base: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// stubEngineSpec configures one engine the harness manages.
type stubEngineSpec struct {
	name     string
	load     enginehost.Load
	tomlBody string // per-engine stub config; "" = defaults
}

// installPluginBinary places src into dir under name (hard-link or copy) and
// normalises the directory and binary permissions to 0755 so discovery's
// insecure-permissions check (mode&0o022) never rejects test fixtures under a
// permissive host umask.
func installPluginBinary(t testing.TB, dir, src, name string) string {
	t.Helper()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod plugin dir: %v", err)
	}
	dst := filepath.Join(dir, name)
	if err := os.Link(src, dst); err != nil {
		// Fall back to copy across filesystems.
		copyFile(t, src, dst)
	}
	if err := os.Chmod(dst, 0o755); err != nil {
		t.Fatalf("chmod plugin binary: %v", err)
	}
	return dst
}

// pluginDirFor lays the stub binary into a fresh temp dir under
// "voicego-engine-<name>" for each spec, so Discover picks each up by name.
func pluginDirFor(t testing.TB, specs ...stubEngineSpec) string {
	t.Helper()
	src := buildStubBinary(t)
	dir := t.TempDir()
	for _, s := range specs {
		installPluginBinary(t, dir, src, "voicego-engine-"+s.name)
	}
	return dir
}

func copyFile(t testing.TB, src, dst string) {
	t.Helper()
	in, err := os.Open(src) //nolint:gosec // test-built binary
	if err != nil {
		t.Fatalf("open stub: %v", err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // test binary
	if err != nil {
		t.Fatalf("create stub copy: %v", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy stub: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close stub copy: %v", err)
	}
}

func writeStubTOML(t testing.TB, body string) string {
	t.Helper()
	if body == "" {
		return ""
	}
	p := filepath.Join(t.TempDir(), "stub.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write stub config: %v", err)
	}
	return p
}

// integrationHarness is the v2 integration spine: a booted supervisor over the
// stub + the dispatcher (plugin routing) + the server (catalog directory) on a
// tmp UNIX socket. defaultEngine is the [defaults].engine. It backs every
// cmd/voicegod integration test (text, binary, X-verbs).
type integrationHarness struct {
	t          *testing.T
	socketPath string
	slowMarker string
	supervisor *enginehost.Supervisor
	dispatcher *dispatch.Dispatcher
	server     *server.Server
	serveErr   chan error
}

// startStubHarness builds the stub plugin dir, boots a supervisor over the
// specs, wires the dispatcher + server, and starts Serve. Boot runs the cascade
// (eager engines). t.Cleanup tears everything down.
func startStubHarness(t *testing.T, defaultEngine string, specs ...stubEngineSpec) *integrationHarness {
	t.Helper()
	dir := pluginDirFor(t, specs...)
	hostSpecs := make([]enginehost.EngineSpec, 0, len(specs))
	for _, s := range specs {
		hostSpecs = append(hostSpecs, enginehost.EngineSpec{
			Name:       s.name,
			Load:       s.load,
			ConfigPath: writeStubTOML(t, s.tomlBody),
		})
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
	}, dir, hostSpecs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	// Defensive teardown: register BEFORE Boot so a mid-setup t.Fatalf
	// still kills every spawned plugin subprocess. See
	// harness_cleanup_test.go for PART 0 leak context.
	registerSupervisorCleanup(t, sup)
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}
	// Mirror run(): the configured default is resolved dynamically from live
	// supervisor state via the server snapshot resolver (transient states keep
	// it; terminal-unavailable falls back and reverts when usable).
	configuredDefault := defaultEngine
	resolver := newEffectiveDefaultResolver(configuredDefault, sup, logger)
	_ = resolver.Effective()

	nullPlugin, err := sinkfactory.New("null", logger)
	if err != nil {
		t.Fatalf("integration: build null sink: %v", err)
	}
	sinks := map[string]apisink.Plugin{"null": nullPlugin}
	outputs := map[string]apisink.Config{"null": {Name: "null"}}

	disp, err := dispatch.New(routerAdapter{sup: sup}, sinks, outputs, dispatch.Defaults{
		Engine:       configuredDefault,
		OutputModule: "null",
	}, dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "voicego.sock")
	srv, err := server.New(t.Context(), []server.Listener{server.NewListener(transport.NewUnix(socketPath), server.Policy{})},
		disp, types.NewAtomicIDSource(), logger, configDefaults(configuredDefault), 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})
	srv.SetEffectiveDefaultEngine(resolver.Effective)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()

	h := &integrationHarness{t: t, socketPath: socketPath, supervisor: sup, dispatcher: disp, server: srv, serveErr: serveErr}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
		_ = sup.Shutdown(ctx)
		select {
		case <-serveErr:
		case <-ctx.Done():
		}
	})
	return h
}

// startHarness is the compatibility entry point for the transport / binary /
// X-verb integration tests written against the Phase 1–3 in-process harness. It
// IGNORES the (now-superseded) in-process engine map and boots a single eager
// stub engine named after defaults.Engine — so those tests keep exercising the
// transport/framing/X-verb surface over the real v2 spine.
func startHarness(t *testing.T, _ map[string]engine.Engine, defaults config.DefaultsSection) *integrationHarness {
	t.Helper()
	return startStubHarness(t, defaults.Engine, stubEngineSpec{
		name: defaults.Engine, load: enginehost.LoadEager,
		tomlBody: "mode=\"silence\"\nmin_duration=\"10ms\"",
	})
}

// dialClient opens an SSIP client to the harness socket.
func (h *integrationHarness) dialClient(t *testing.T) *ssipClient {
	return dialUnixClient(t, h.socketPath)
}

// newStubDispatcher boots a supervisor over a single eager stub engine named
// engineName and returns a dispatcher wired to it (+ the null sink) plus the
// supervisor (so the caller can SetEngineDirectory and Shutdown). For the
// transport / mTLS integration tests that build their own server/transports but
// need a real v2 dispatcher. t.Cleanup shuts the supervisor down.
func newStubDispatcher(t testing.TB, engineName string) (*dispatch.Dispatcher, *enginehost.Supervisor) {
	t.Helper()
	dir := pluginDirFor(t, stubEngineSpec{name: engineName})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HandshakeTimeout: 10 * time.Second,
	}, dir, []enginehost.EngineSpec{{Name: engineName, Load: enginehost.LoadEager,
		ConfigPath: writeStubTOML(t, "mode=\"silence\"\nmin_duration=\"10ms\"")}})
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	// Defensive teardown registered BEFORE Boot so a Boot failure (or any
	// later mid-setup t.Fatalf in the caller) still kills the plugin
	// subprocesses. The bottom-of-function t.Cleanup is now redundant but
	// kept for explicit graceful shutdown sequencing in the success path.
	registerSupervisorCleanup(t, sup)
	bootCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}
	t.Cleanup(func() {
		sc, c := context.WithTimeout(context.Background(), 3*time.Second)
		defer c()
		_ = sup.Shutdown(sc)
	})
	nullPlugin, err := sinkfactory.New("null", logger)
	if err != nil {
		t.Fatalf("integration: build null sink: %v", err)
	}
	disp, err := dispatch.New(routerAdapter{sup: sup},
		map[string]apisink.Plugin{"null": nullPlugin},
		map[string]apisink.Config{"null": {Name: "null"}},
		dispatch.Defaults{Engine: engineName, OutputModule: "null"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	return disp, sup
}
