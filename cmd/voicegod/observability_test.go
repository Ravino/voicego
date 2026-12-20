package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/metrics"
)

func TestNewLoggerTextAndJSON(t *testing.T) {
	var textBuf strings.Builder
	tl := newLogger(&textBuf, slog.LevelInfo, config.LogFormatText)
	tl.Info("hello", "k", "v")
	if !strings.Contains(textBuf.String(), "msg=hello") || !strings.Contains(textBuf.String(), "k=v") {
		t.Errorf("text logger output = %q", textBuf.String())
	}

	var jsonBuf strings.Builder
	jl := newLogger(&jsonBuf, slog.LevelInfo, config.LogFormatJSON)
	jl.Info("hello", "k", "v")
	jl.Warn("second", "n", 2)
	lines := strings.Split(strings.TrimSpace(jsonBuf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("json lines = %d, want 2: %q", len(lines), jsonBuf.String())
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &obj); err != nil {
		t.Fatalf("json line invalid: %v (%q)", err, lines[0])
	}
	if obj["msg"] != "hello" || obj["k"] != "v" {
		t.Errorf("json object = %v", obj)
	}
}

func TestObservabilityEndpointsDisabledByDefault(t *testing.T) {
	obs, err := startObservabilityEndpoints(t.Context(), config.ServerSection{}, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatalf("startObservabilityEndpoints: %v", err)
	}
	if obs.pprof != nil || obs.metrics != nil {
		t.Fatalf("default endpoints not disabled: pprof=%v metrics=%v", obs.pprof, obs.metrics)
	}
	if err := obs.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestStartObservabilityEndpointsPprofEarlyWedgeAndMetricsAlias(t *testing.T) {
	reg := metrics.New()
	reg.SetBuildInfo("v-test")
	metricsHandler := metrics.NewMetricsHandler(metrics.NewExpositionCache(reg, 0))
	var wedge atomic.Pointer[wedgeProvider]

	obs, err := startObservabilityEndpoints(t.Context(), config.ServerSection{
		PprofAddr: "127.0.0.1:0",
	}, slog.New(slog.DiscardHandler), metricsHandler, wedgeHandler(&wedge))
	if err != nil {
		t.Fatalf("startObservabilityEndpoints: %v", err)
	}
	defer func() { _ = obs.Shutdown(context.Background()) }()
	if obs.pprof == nil || obs.metrics != nil {
		t.Fatalf("endpoints: pprof=%v metrics=%v, want pprof only", obs.pprof, obs.metrics)
	}
	addr := obs.pprof.Addr()
	if addr == "" || strings.HasSuffix(addr, ":0") {
		t.Fatalf("pprof addr = %q, want resolved port", addr)
	}

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if code, _ := get("/debug/pprof/"); code != http.StatusOK {
		t.Errorf("GET /debug/pprof/ = %d, want 200", code)
	}
	if code, body := get("/debug/wedge"); code != http.StatusServiceUnavailable || !strings.Contains(body, "not ready") {
		t.Errorf("GET /debug/wedge before dispatcher = %d %q, want 503 not ready", code, body)
	}
	wedge.Store(&wedgeProvider{
		streamsInFlight: func() int64 { return 7 },
		activeTriples:   func() int { return 3 },
	})
	if code, body := get("/debug/wedge"); code != http.StatusOK ||
		!strings.Contains(body, "streams_in_flight=7") || !strings.Contains(body, "active_triples=3") {
		t.Errorf("GET /debug/wedge after dispatcher = %d %q", code, body)
	}
	// Legacy /metrics alias on pprof_addr still works and shares the cache.
	if code, body := get("/metrics"); code != http.StatusOK ||
		!strings.Contains(body, `voicegod_build_info{version="v-test"`) {
		t.Errorf("legacy GET /metrics = %d %q", code, body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := obs.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := obs.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

func TestStartObservabilityEndpointsMetricsOnlyEndpoint(t *testing.T) {
	reg := metrics.New()
	reg.RequestCompleted()
	metricsHandler := metrics.NewMetricsHandler(metrics.NewExpositionCache(reg, 0))

	obs, err := startObservabilityEndpoints(t.Context(), config.ServerSection{
		MetricsAddr: ":0",
	}, slog.New(slog.DiscardHandler), metricsHandler, nil)
	if err != nil {
		t.Fatalf("startObservabilityEndpoints: %v", err)
	}
	defer func() { _ = obs.Shutdown(context.Background()) }()
	if obs.metrics == nil || obs.pprof != nil {
		t.Fatalf("endpoints: pprof=%v metrics=%v, want metrics only", obs.pprof, obs.metrics)
	}
	addr := obs.metrics.Addr()
	if !strings.HasPrefix(addr, "127.0.0.1:") || strings.HasSuffix(addr, ":0") {
		t.Fatalf("metrics normalized addr = %q, want 127.0.0.1:<port>", addr)
	}

	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "voicegod_requests_completed_total 1") {
		t.Fatalf("GET /metrics = %d %q", resp.StatusCode, body)
	}
	// The dedicated metrics listener serves only /metrics.
	for _, path := range []string{"/debug/pprof/", "/debug/wedge", "/"} {
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}
}

type testSyncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *testSyncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *testSyncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestStartObservabilityEndpointsBindConflictIsFatalAndCleansUp(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	busyAddr := busy.Addr().String()

	// Reserve a second free port for metrics to verify it is shut down when
	// pprof fails to bind.
	freeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsAddr := freeLn.Addr().String()
	_ = freeLn.Close()

	reg := metrics.New()
	metricsHandler := metrics.NewMetricsHandler(metrics.NewExpositionCache(reg, 0))
	buf := &testSyncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	obs, err := startObservabilityEndpoints(t.Context(), config.ServerSection{
		MetricsAddr: metricsAddr,
		PprofAddr:   busyAddr,
	}, logger, metricsHandler, nil)
	if err == nil {
		_ = obs.Shutdown(context.Background())
		t.Fatal("startObservabilityEndpoints succeeded on busy pprof addr, want fatal error")
	}
	if !strings.Contains(err.Error(), "server.pprof_addr") || !strings.Contains(err.Error(), busyAddr) {
		t.Errorf("error = %v, want server.pprof_addr + busy addr", err)
	}
	if strings.Contains(buf.String(), "msg=\"voicegod: pprof listening\"") {
		t.Errorf("logged pprof listening despite bind failure: %s", buf.String())
	}
	// Metrics endpoint started first must have been closed by the failure path.
	rebind, err := net.Listen("tcp", metricsAddr)
	if err != nil {
		t.Fatalf("metrics listener not released after pprof bind failure: %v", err)
	}
	_ = rebind.Close()
}

func TestStartObservabilityEndpointsNonLoopbackWarns(t *testing.T) {
	buf := &testSyncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	obs, err := startObservabilityEndpoints(t.Context(), config.ServerSection{
		MetricsAddr: "0.0.0.0:0",
	}, logger, metrics.NewMetricsHandler(metrics.NewExpositionCache(metrics.New(), 0)), nil)
	if err != nil {
		t.Fatalf("startObservabilityEndpoints: %v", err)
	}
	defer func() { _ = obs.Shutdown(context.Background()) }()
	if !strings.Contains(buf.String(), "exposed beyond loopback") {
		t.Errorf("missing non-loopback warning: %s", buf.String())
	}
}

func writeObservabilityRunConfig(t *testing.T, dir, pprofAddr, metricsAddr string) (string, string) {
	t.Helper()
	outPath := filepath.Join(dir, "output-null.toml")
	if err := os.WriteFile(outPath, []byte("name = \"null\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "voicego.sock")
	root := `
[server]
log_level        = "error"
metrics_interval = "0s"
pprof_addr       = ` + quoteTOML(pprofAddr) + `
metrics_addr     = ` + quoteTOML(metricsAddr) + `

[transports.unix]
enabled = true
path    = ` + quoteTOML(sockPath) + `

[defaults]
engine        = "nonexistent-test-engine"
language      = "und"
voice         = "null"
output_module = "null"

[engines]

[[engines.engine]]
name    = "nonexistent-test-engine"
enabled = true
load    = "eager"

[[include.output]]
path = ` + quoteTOML(outPath) + `
`
	rootPath := filepath.Join(dir, "voicegod.toml")
	if err := os.WriteFile(rootPath, []byte(root), 0o600); err != nil {
		t.Fatal(err)
	}
	return rootPath, sockPath
}

func TestRunPprofBindConflictFatalBeforeEngineBoot(t *testing.T) {
	oldM, oldP := cliMetricsAddr, cliPprofAddr
	cliMetricsAddr, cliPprofAddr = "", ""
	t.Cleanup(func() { cliMetricsAddr, cliPprofAddr = oldM, oldP })

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	busyAddr := busy.Addr().String()

	dir := shortActDir(t)
	for _, k := range []string{"LISTEN_FDS", "LISTEN_PID", "LISTEN_FDNAMES", "WATCHDOG_USEC", "WATCHDOG_PID"} {
		t.Setenv(k, "")
	}
	t.Setenv("NOTIFY_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	rootPath, sockPath := writeObservabilityRunConfig(t, dir, busyAddr, "")
	err = run(context.Background(), rootPath, time.Second)
	if err == nil {
		t.Fatal("run succeeded with busy pprof_addr, want fatal error")
	}
	if !strings.Contains(err.Error(), "server.pprof_addr") || !strings.Contains(err.Error(), busyAddr) {
		t.Errorf("run error = %v, want fatal bind error naming server.pprof_addr and %s", err, busyAddr)
	}
	if strings.Contains(err.Error(), "engine") {
		t.Errorf("run error reached engine boot before bind failure: %v", err)
	}
	if _, statErr := os.Stat(sockPath); statErr == nil {
		t.Errorf("transport socket %s was bound despite early pprof bind failure", sockPath)
	}
}

func TestLintRejectsMalformedEndpointAddress(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "output-null.toml")
	if err := os.WriteFile(outPath, []byte("name = \"null\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := `
[server]
log_level    = "error"
metrics_addr = "localhost"

[transports.unix]
enabled = true
path    = ` + quoteTOML(filepath.Join(dir, "voicego.sock")) + `

[defaults]
engine        = "espeak-ng"
language      = "und"
voice         = "null"
output_module = "null"

[engines]

[[engines.engine]]
name    = "espeak-ng"
enabled = true
load    = "lazy"

[[include.output]]
path = ` + quoteTOML(outPath) + `
`
	rootPath := filepath.Join(dir, "voicegod.toml")
	if err := os.WriteFile(rootPath, []byte(root), 0o600); err != nil {
		t.Fatal(err)
	}
	err := lintConfigWithLogger(rootPath, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("lint accepted malformed metrics_addr")
	}
	if !strings.Contains(err.Error(), "server.metrics_addr") {
		t.Errorf("lint error = %v, want mention of server.metrics_addr", err)
	}
}
