package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
)

// buildTestSupervisor builds a supervisor over dir with fast timeouts, boots
// it, and registers cleanup. It fails the test if New or Boot fails.
func buildTestSupervisor(t *testing.T, dir string, logger *slog.Logger, specs ...enginehost.EngineSpec) *enginehost.Supervisor {
	t.Helper()
	sup, err := enginehost.New(enginehost.Config{
		Logger:           logger,
		RuntimeBase:      shortRuntimeBase(t),
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff:          []time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
	}, dir, specs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	registerSupervisorCleanup(t, sup)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sup.Boot(ctx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}
	return sup
}

// TestResolveEffectiveDefaultEngine_FallbackPrefersReady verifies that when the
// configured default engine is EXCLUDED, the effective default falls back to a
// READY engine (preferred over a lazy REGISTERED engine even when the lazy one
// sorts first) and logs a WARN naming both engines.
func TestResolveEffectiveDefaultEngine_FallbackPrefersReady(t *testing.T) {
	dir := pluginDirFor(t,
		stubEngineSpec{name: "aaa-lazy", load: enginehost.LoadLazy},
		stubEngineSpec{name: "bad", load: enginehost.LoadEager},
		stubEngineSpec{name: "zzz-good", load: enginehost.LoadEager},
	)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sup := buildTestSupervisor(t, dir, logger,
		enginehost.EngineSpec{Name: "aaa-lazy", Load: enginehost.LoadLazy, ConfigPath: writeStubTOML(t, `mode = "silence"`)},
		enginehost.EngineSpec{Name: "bad", Load: enginehost.LoadEager, ConfigPath: writeStubTOML(t, `mode = "validate_fail"`)},
		enginehost.EngineSpec{Name: "zzz-good", Load: enginehost.LoadEager, ConfigPath: writeStubTOML(t, `mode = "silence"`)},
	)
	if st, _ := sup.State("bad"); st != enginehost.StateExcluded {
		t.Fatalf("bad state = %s, want EXCLUDED", st)
	}
	if got := resolveEffectiveDefaultEngine("bad", sup, logger); got != "zzz-good" {
		t.Fatalf("effective default = %q, want zzz-good (READY preferred over lazy)", got)
	}
	logs := logBuf.String()
	for _, want := range []string{
		"configured default engine unavailable; using fallback engine",
		"configured_default=bad",
		"effective_default=zzz-good",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("WARN log missing %q:\n%s", want, logs)
		}
	}

	// A lazy configured default that is still REGISTERED is available as-is.
	if got := resolveEffectiveDefaultEngine("aaa-lazy", sup, logger); got != "aaa-lazy" {
		t.Fatalf("effective default for lazy configured engine = %q, want aaa-lazy", got)
	}
	// A READY configured engine is returned unchanged without a fallback warn.
	var quiet bytes.Buffer
	qlog := slog.New(slog.NewTextHandler(&quiet, nil))
	if got := resolveEffectiveDefaultEngine("zzz-good", sup, qlog); got != "zzz-good" {
		t.Fatalf("effective default for ready engine = %q, want zzz-good", got)
	}
	if strings.Contains(quiet.String(), "fallback") {
		t.Errorf("unexpected fallback warning for available default:\n%s", quiet.String())
	}
}

// TestResolveEffectiveDefaultEngine_LazyFallback verifies that when the only
// available engine is lazy REGISTERED, it is chosen as the fallback.
func TestResolveEffectiveDefaultEngine_LazyFallback(t *testing.T) {
	dir := pluginDirFor(t,
		stubEngineSpec{name: "bad", load: enginehost.LoadEager},
		stubEngineSpec{name: "lazy", load: enginehost.LoadLazy},
	)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	sup := buildTestSupervisor(t, dir, logger,
		enginehost.EngineSpec{Name: "bad", Load: enginehost.LoadEager, ConfigPath: writeStubTOML(t, `mode = "validate_fail"`)},
		enginehost.EngineSpec{Name: "lazy", Load: enginehost.LoadLazy, ConfigPath: writeStubTOML(t, `mode = "silence"`)},
	)
	if st, _ := sup.State("lazy"); st != enginehost.StateRegistered {
		t.Fatalf("lazy state = %s, want REGISTERED", st)
	}
	if got := resolveEffectiveDefaultEngine("bad", sup, logger); got != "lazy" {
		t.Fatalf("effective default = %q, want lazy", got)
	}
}

// TestBuildSupervisorSpecs_MissingBinaryExcluded verifies that an enabled
// engine whose plugin binary is absent is warn-excluded while other engines
// are still returned for the supervisor, disabled entries are skipped, and an
// all-missing configuration fails a startup cleanly.
func TestBuildSupervisorSpecs_MissingBinaryExcluded(t *testing.T) {
	dir := pluginDirFor(t, stubEngineSpec{name: "good", load: enginehost.LoadEager})
	cfgPath := writeStubTOML(t, `mode = "silence"`)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	loaded := &config.Loaded{Root: config.Root{Engines: config.EnginesSection{
		PluginDir: dir,
		Engine: []config.EngineV2Spec{
			{Name: "missing", Enabled: true, Load: "eager", Config: cfgPath},
			{Name: "good", Enabled: true, Load: "eager", Config: cfgPath},
			{Name: "disabled", Enabled: false, Load: "eager"},
		},
	}}}
	specs, err := buildSupervisorSpecs(loaded, logger)
	if err != nil {
		t.Fatalf("buildSupervisorSpecs: %v", err)
	}
	if len(specs) != 1 || specs[0].Name != "good" {
		t.Fatalf("specs = %+v, want only [good]", specs)
	}
	if !strings.Contains(logBuf.String(), "engine binary not found on search path; excluding engine") ||
		!strings.Contains(logBuf.String(), "engine=missing") {
		t.Errorf("missing-binary warning not logged:\n%s", logBuf.String())
	}

	// The configured default naming the missing engine falls back at boot.
	logBuf.Reset()
	sup := buildTestSupervisor(t, dir, logger, specs...)
	if got := resolveEffectiveDefaultEngine("missing", sup, logger); got != "good" {
		t.Fatalf("effective default = %q, want good", got)
	}
	if !strings.Contains(logBuf.String(), "configured default engine unavailable; using fallback engine") {
		t.Errorf("fallback warning not logged:\n%s", logBuf.String())
	}

	// Every enabled engine missing → clean startup error.
	allMissing := &config.Loaded{Root: config.Root{Engines: config.EnginesSection{
		PluginDir: dir,
		Engine:    []config.EngineV2Spec{{Name: "ghost", Enabled: true, Load: "eager", Config: cfgPath}},
	}}}
	if _, err := buildSupervisorSpecs(allMissing, logger); err == nil ||
		!strings.Contains(err.Error(), "no engine binary found") {
		t.Fatalf("all-missing err = %v, want no engine binary found", err)
	}
}

// TestSupervisor_MissingLoaderExcludedNotFatal simulates an engine binary
// whose runtime loader cannot be found (execve ENOENT): a regular executable
// script with a non-existent interpreter. Discovery finds it, go-plugin's
// start fails, the supervisor marks it EXCLUDED (not fatal) while a healthy
// sibling stays READY, and the effective-default fallback picks the sibling.
func TestSupervisor_MissingLoaderExcludedNotFatal(t *testing.T) {
	dir := pluginDirFor(t, stubEngineSpec{name: "good", load: enginehost.LoadEager})
	badPath := filepath.Join(dir, "voicego-engine-badloader")
	if err := os.WriteFile(badPath, []byte("#!/nonexistent/voicego-loader\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write bad loader engine: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sup := buildTestSupervisor(t, dir, logger,
		enginehost.EngineSpec{Name: "badloader", Load: enginehost.LoadEager, ConfigPath: writeStubTOML(t, `mode = "silence"`)},
		enginehost.EngineSpec{Name: "good", Load: enginehost.LoadEager, ConfigPath: writeStubTOML(t, `mode = "silence"`)},
	)
	if st, _ := sup.State("badloader"); st != enginehost.StateExcluded {
		t.Fatalf("badloader state = %s, want EXCLUDED", st)
	}
	if st, _ := sup.State("good"); st != enginehost.StateReady {
		t.Fatalf("good state = %s, want READY", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := sup.EnsureReady(ctx, "badloader"); err == nil || !strings.Contains(err.Error(), "excluded") {
		t.Fatalf("EnsureReady(badloader) err = %v, want excluded", err)
	}
	if got := resolveEffectiveDefaultEngine("badloader", sup, logger); got != "good" {
		t.Fatalf("effective default = %q, want good", got)
	}
	if !strings.Contains(logBuf.String(), "engine spawn failed; excluding") {
		t.Errorf("spawn-failure warning not logged:\n%s", logBuf.String())
	}
}

// TestIntegration_DefaultEngineFallback exercises the fallback through the
// SSIP surface: X-ENGINES marks the effective default, GET OUTPUT_MODULE
// reports it, SPEAK resolves to it, and an explicit SET OUTPUT_MODULE to the
// excluded engine still fails at SET time.
func TestIntegration_DefaultEngineFallback(t *testing.T) {
	h := startStubHarness(t, "bad",
		stubEngineSpec{name: "bad", load: enginehost.LoadEager, tomlBody: `mode = "validate_fail"`},
		stubEngineSpec{name: "good", load: enginehost.LoadEager, tomlBody: "mode = \"silence\"\nmin_duration = \"10ms\""},
		stubEngineSpec{name: "lazy", load: enginehost.LoadLazy, tomlBody: "mode = \"silence\"\nmin_duration = \"10ms\""},
	)
	if st, _ := h.supervisor.State("bad"); st != enginehost.StateExcluded {
		t.Fatalf("bad state = %s, want EXCLUDED", st)
	}

	client := h.dialClient(t)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}

	client.send(t, "X-ENGINES")
	fr, err := client.expectCode(t, 2*time.Second, 282)
	if err != nil {
		t.Fatalf("X-ENGINES: %v", err)
	}
	body := strings.Join(fr.body, "\n")
	if !strings.Contains(body, "good enabled default") {
		t.Errorf("X-ENGINES missing effective default marker on good:\n%s", body)
	}
	if strings.Contains(body, "bad") {
		t.Errorf("X-ENGINES must omit excluded bad:\n%s", body)
	}
	if strings.Contains(body, "lazy enabled default") {
		t.Errorf("X-ENGINES marked lazy instead of ready engine as default:\n%s", body)
	}

	client.send(t, "GET OUTPUT_MODULE")
	fr, err = client.expectCode(t, 2*time.Second, 251)
	if err != nil {
		t.Fatalf("GET OUTPUT_MODULE: %v", err)
	}
	if len(fr.body) == 0 || fr.body[0] != "good" {
		t.Fatalf("GET OUTPUT_MODULE = %v, want [good]", fr.body)
	}

	// Explicit SET OUTPUT_MODULE to the excluded engine keeps its error.
	client.send(t, "SET self OUTPUT_MODULE bad")
	fr, err = client.expectCode(t, 2*time.Second, 312)
	if err != nil {
		t.Fatalf("SET OUTPUT_MODULE bad: %v", err)
	}
	_ = fr

	// SPEAK without an explicit module resolves to the effective default.
	client.sendSpeak(t, "fallback speaks")
	if _, err := client.expectCode(t, 3*time.Second, 702); err != nil {
		t.Fatalf("SPEAK on effective default: %v", err)
	}

	// Prewarm format lookup follows the effective default too.
	f := prewarmEngineFormatFor(h.supervisor, "good")
	if !f.Known || f.Name != "good" {
		t.Fatalf("prewarm format for effective default = %+v, want known good", f)
	}
	if funknown := prewarmEngineFormatFor(h.supervisor, "bad"); funknown.Known {
		t.Fatalf("prewarm format for excluded bad = %+v, want unknown", funknown)
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestRun_DefaultEngineFallback exercises the full run() boot path with a
// configuration whose [defaults].engine fails validation at boot: the daemon
// must start, advertise the fallback as default, and route SPEAK to it.
func TestRun_DefaultEngineFallback(t *testing.T) {
	dir := shortActDir(t)
	sockPath := filepath.Join(dir, "v.sock")
	pluginDir := pluginDirFor(t,
		stubEngineSpec{name: "bad", load: enginehost.LoadEager},
		stubEngineSpec{name: "good", load: enginehost.LoadEager},
	)
	badCfg := writeStubTOML(t, `mode = "validate_fail"`)
	goodCfg := writeStubTOML(t, "mode = \"silence\"\nmin_duration = \"10ms\"")
	sinkCfg := filepath.Join(dir, "null.toml")
	if err := os.WriteFile(sinkCfg, []byte("name = \"null\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := `[server]
log_level = "warn"
queue_size = 8
sink_prewarm = false

[transports.unix]
enabled = true
path = ` + quoteTOML(sockPath) + `

[defaults]
engine = "bad"
language = "en"
voice = "stub-en-us"
output_module = "null"

[engines]
plugin_dir = ` + quoteTOML(pluginDir) + `

[[engines.engine]]
name = "bad"
enabled = true
load = "eager"
config = ` + quoteTOML(badCfg) + `

[[engines.engine]]
name = "good"
enabled = true
load = "eager"
config = ` + quoteTOML(goodCfg) + `

[[include.output]]
path = ` + quoteTOML(sinkCfg) + `
`
	rootPath := filepath.Join(dir, "voicegod.toml")
	if err := os.WriteFile(rootPath, []byte(root), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"LISTEN_FDS", "LISTEN_PID", "LISTEN_FDNAMES", "WATCHDOG_USEC", "WATCHDOG_PID"} {
		t.Setenv(k, "")
	}
	t.Setenv("NOTIFY_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	sigCh := make(chan os.Signal, 1)
	restore := stubRunSignalContext(t, sigCh)
	defer restore()
	done := make(chan error, 1)
	go func() { done <- run(context.Background(), rootPath, 2*time.Second) }()

	deadline := time.Now().Add(15 * time.Second)
	var client *ssipClient
	for {
		if _, statErr := os.Stat(sockPath); statErr == nil {
			client = dialUnixClient(t, sockPath)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon socket %s never appeared", sockPath)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() { _ = client.conn.Close() })

	client.send(t, "X-ENGINES")
	fr, err := client.expectCode(t, 3*time.Second, 282)
	if err != nil {
		t.Fatalf("X-ENGINES: %v", err)
	}
	body := strings.Join(fr.body, "\n")
	if !strings.Contains(body, "good enabled default") || strings.Contains(body, "bad") {
		t.Errorf("X-ENGINES after run() fallback:\n%s", body)
	}
	client.send(t, "GET OUTPUT_MODULE")
	fr, err = client.expectCode(t, 2*time.Second, 251)
	if err != nil {
		t.Fatalf("GET OUTPUT_MODULE: %v", err)
	}
	if len(fr.body) == 0 || fr.body[0] != "good" {
		t.Fatalf("GET OUTPUT_MODULE = %v, want [good]", fr.body)
	}
	client.sendSpeak(t, "fallback run speaks")
	if _, err := client.expectCode(t, 3*time.Second, 702); err != nil {
		t.Fatalf("SPEAK on fallback default: %v", err)
	}

	sigCh <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error on clean shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not exit after SIGTERM")
	}
}

// quoteTOML quotes a string for a TOML basic string literal.
func quoteTOML(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}
