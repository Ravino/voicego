package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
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

// fakeDefaultEngineView is a deterministic state machine implementing
// defaultEngineStateView so effective-default tests do not depend on real
// plugin crash timing.
type fakeDefaultEngineView struct {
	mu     sync.Mutex
	states map[string]enginehost.State
}

func newFakeDefaultEngineView(states map[string]enginehost.State) *fakeDefaultEngineView {
	cp := make(map[string]enginehost.State, len(states))
	for k, v := range states {
		cp[k] = v
	}
	return &fakeDefaultEngineView{states: cp}
}

func (f *fakeDefaultEngineView) State(name string) (enginehost.State, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.states[name]
	return st, ok
}

func (f *fakeDefaultEngineView) set(name string, st enginehost.State) {
	f.mu.Lock()
	f.states[name] = st
	f.mu.Unlock()
}

func (f *fakeDefaultEngineView) remove(name string) {
	f.mu.Lock()
	delete(f.states, name)
	f.mu.Unlock()
}

func (f *fakeDefaultEngineView) Engines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := make([]string, 0, len(f.states))
	for name := range f.states {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestEffectiveDefaultResolver_TransientBootStateKeepsConfigured is the
// regression for the persistent-default bug: a configured default engine in a
// transient boot/recovery state (DISCOVERED/HANDSHAKING/RESTARTING/CRASHED) or
// lazy REGISTERED must stay the effective default even when a sibling is READY,
// and must remain configured once it becomes READY. No fallback WARN/INFO is
// emitted for transient states.
func TestEffectiveDefaultResolver_TransientBootStateKeepsConfigured(t *testing.T) {
	transient := []enginehost.State{
		enginehost.StateDiscovered,
		enginehost.StateHandshaking,
		enginehost.StateCrashed,
		enginehost.StateRestarting,
	}
	for _, st := range transient {
		t.Run(st.String(), func(t *testing.T) {
			view := newFakeDefaultEngineView(map[string]enginehost.State{
				"espeak-ng":       st,
				"piper-streaming": enginehost.StateReady,
			})
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			r := newEffectiveDefaultResolver("espeak-ng", view, logger)

			if got := r.Effective(); got != "espeak-ng" {
				t.Fatalf("effective default with configured %s = %q, want espeak-ng", st, got)
			}
			logs := logBuf.String()
			if strings.Contains(logs, "using fallback engine") {
				t.Fatalf("transient state %s triggered fallback warning:\n%s", st, logs)
			}
			if !strings.Contains(logs, "keeping configured default") ||
				!strings.Contains(logs, "state="+st.String()) {
				t.Errorf("expected INFO log keeping configured default for %s:\n%s", st, logs)
			}

			// When the configured engine finishes booting it is still default.
			view.set("espeak-ng", enginehost.StateReady)
			if got := r.Effective(); got != "espeak-ng" {
				t.Fatalf("effective default after READY = %q, want espeak-ng", got)
			}
		})
	}

	// Lazy REGISTERED configured default is available and stays configured,
	// with no transient/fallback log.
	view := newFakeDefaultEngineView(map[string]enginehost.State{
		"espeak-ng":       enginehost.StateRegistered,
		"piper-streaming": enginehost.StateReady,
	})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if got := newEffectiveDefaultResolver("espeak-ng", view, logger).Effective(); got != "espeak-ng" {
		t.Fatalf("effective default for lazy configured = %q, want espeak-ng", got)
	}
	if strings.Contains(logBuf.String(), "fallback") || strings.Contains(logBuf.String(), "not ready") {
		t.Errorf("lazy REGISTERED configured default logged a warning/transient line:\n%s", logBuf.String())
	}
}

// TestEffectiveDefaultResolver_TerminalFallbackReverts verifies that a
// terminal-unavailable configured default (EXCLUDED/DEAD/not discovered)
// temporarily falls back to an available sibling, logs a WARN once, and
// automatically reverts to the configured engine once it becomes usable again
// (recovery/reload). It also checks no-fallback handling.
func TestEffectiveDefaultResolver_TerminalFallbackReverts(t *testing.T) {
	for _, terminal := range []enginehost.State{enginehost.StateExcluded, enginehost.StateDead} {
		t.Run(terminal.String(), func(t *testing.T) {
			view := newFakeDefaultEngineView(map[string]enginehost.State{
				"espeak-ng":       terminal,
				"piper-streaming": enginehost.StateReady,
			})
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			r := newEffectiveDefaultResolver("espeak-ng", view, logger)

			if got := r.Effective(); got != "piper-streaming" {
				t.Fatalf("effective default with %s configured = %q, want piper-streaming", terminal, got)
			}
			// Repeated reads must not re-log the same fallback decision.
			if got := r.Effective(); got != "piper-streaming" {
				t.Fatalf("second effective default = %q, want piper-streaming", got)
			}
			logs := logBuf.String()
			if n := strings.Count(logs, "using fallback engine"); n != 1 {
				t.Errorf("fallback WARN count = %d, want 1:\n%s", n, logs)
			}
			if !strings.Contains(logs, "configured_default=espeak-ng") ||
				!strings.Contains(logs, "effective_default=piper-streaming") {
				t.Errorf("fallback WARN missing fields:\n%s", logs)
			}

			// Recovery/reload brings the configured engine back: same resolver
			// immediately returns it again without any explicit refresh call.
			view.set("espeak-ng", enginehost.StateReady)
			if got := r.Effective(); got != "espeak-ng" {
				t.Fatalf("effective default after recovery = %q, want espeak-ng", got)
			}
			if !strings.Contains(logBuf.String(), "available again; restoring effective default") {
				t.Errorf("restore log missing:\n%s", logBuf.String())
			}

			// Not-discovered (e.g. missing binary) also falls back and reverts
			// when the engine appears again.
			view.remove("espeak-ng")
			if got := r.Effective(); got != "piper-streaming" {
				t.Fatalf("effective default for not-discovered = %q, want piper-streaming", got)
			}
			view.set("espeak-ng", enginehost.StateReady)
			if got := r.Effective(); got != "espeak-ng" {
				t.Fatalf("effective default after re-discover = %q, want espeak-ng", got)
			}
		})
	}

	// No fallback available: configured name is returned and a no-fallback WARN
	// is logged.
	view := newFakeDefaultEngineView(map[string]enginehost.State{
		"espeak-ng": enginehost.StateExcluded,
	})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if got := resolveEffectiveDefaultEngine("espeak-ng", view, logger); got != "espeak-ng" {
		t.Fatalf("effective default with no fallback = %q, want configured espeak-ng", got)
	}
	if !strings.Contains(logBuf.String(), "no fallback engine available") {
		t.Errorf("no-fallback WARN missing:\n%s", logBuf.String())
	}
}

// TestChooseFallbackDefaultEngine_TransientLastResort pins the fallback tier
// order: READY/BUSY preferred, then lazy REGISTERED, then a transient sibling
// (terminal DEAD/EXCLUDED siblings are skipped).
func TestChooseFallbackDefaultEngine_TransientLastResort(t *testing.T) {
	view := newFakeDefaultEngineView(map[string]enginehost.State{
		"espeak-ng":     enginehost.StateExcluded,
		"aaa-dead":      enginehost.StateDead,
		"bbb-transient": enginehost.StateRestarting,
		"zzz-lazy":      enginehost.StateRegistered,
	})
	if got := chooseFallbackDefaultEngine("espeak-ng", view); got != "zzz-lazy" {
		t.Fatalf("fallback = %q, want zzz-lazy (REGISTERED preferred over transient)", got)
	}
	view.set("zzz-lazy", enginehost.StateDead)
	if got := chooseFallbackDefaultEngine("espeak-ng", view); got != "bbb-transient" {
		t.Fatalf("fallback = %q, want bbb-transient (transient last resort)", got)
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

// TestBuildSupervisorSpecs_ZeroEngineFatal pins the unchanged zero-engine
// rule: no [[engines.engine]] entries, or entries that are all disabled, are
// startup errors (ADR-0007 §2.6, §2.7).
func TestBuildSupervisorSpecs_ZeroEngineFatal(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	if _, err := buildSupervisorSpecs(&config.Loaded{}, logger); err == nil ||
		!strings.Contains(err.Error(), "no [engines] configured") {
		t.Fatalf("empty engines err = %v, want no [engines] configured", err)
	}
	allDisabled := &config.Loaded{Root: config.Root{Engines: config.EnginesSection{
		Engine: []config.EngineV2Spec{{Name: "off", Enabled: false, Load: "eager"}},
	}}}
	if _, err := buildSupervisorSpecs(allDisabled, logger); err == nil ||
		!strings.Contains(err.Error(), "every [[engines.engine]] is disabled") {
		t.Fatalf("all-disabled err = %v, want every engine disabled", err)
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

// TestBuildSupervisorSpecs_OptionalPluginDirUsesUserDir: plugin_dir may be
// empty; discovery falls back to $XDG_DATA_HOME/voicego/plugins and maps the
// per-engine validate policy into EngineSpec.
func TestBuildSupervisorSpecs_OptionalPluginDirUsesUserDir(t *testing.T) {
	xdg, err := os.MkdirTemp("", "vg-xdg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(xdg) })
	if err := os.Chmod(xdg, 0o755); err != nil {
		t.Fatal(err)
	}
	voicegoDir := filepath.Join(xdg, "voicego")
	userPlugins := filepath.Join(voicegoDir, "plugins")
	if err := os.MkdirAll(userPlugins, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(voicegoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	installPluginBinary(t, userPlugins, buildStubBinary(t), "voicego-engine-good")
	t.Setenv("XDG_DATA_HOME", xdg)

	loaded := &config.Loaded{Root: config.Root{Engines: config.EnginesSection{
		PluginDir: "", // optional: default search path
		Engine: []config.EngineV2Spec{
			{Name: "good", Enabled: true, Load: "eager", Validate: "strict"}, // config optional
		},
	}}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	specs, err := buildSupervisorSpecs(loaded, logger)
	if err != nil {
		t.Fatalf("buildSupervisorSpecs with empty plugin_dir/config: %v", err)
	}
	if len(specs) != 1 || specs[0].Name != "good" || specs[0].ConfigPath != "" || specs[0].Validate != "strict" {
		t.Fatalf("specs = %+v, want good with empty config and strict policy", specs)
	}
}

// TestBuildSupervisorSpecs_StrictMissingBinaryFatal: under validate="strict"
// a missing binary is a boot error (ADR-0007 §2.7).
func TestBuildSupervisorSpecs_StrictMissingBinaryFatal(t *testing.T) {
	dir := pluginDirFor(t, stubEngineSpec{name: "good", load: enginehost.LoadEager})
	loaded := &config.Loaded{Root: config.Root{Engines: config.EnginesSection{
		PluginDir: dir,
		Engine: []config.EngineV2Spec{
			{Name: "good", Enabled: true, Load: "eager"},
			{Name: "ghost", Enabled: true, Load: "lazy", Validate: "strict"},
		},
	}}}
	_, err := buildSupervisorSpecs(loaded, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "validate=strict") || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("buildSupervisorSpecs err = %v, want strict missing ghost", err)
	}
}

// TestBuildSupervisorSpecs_UnconfiguredDiscoveredInfo: a discovered binary
// with no enabled config entry is logged once at INFO with a snippet and is
// never placed in the supervisor spec list.
func TestBuildSupervisorSpecs_UnconfiguredDiscoveredInfo(t *testing.T) {
	dir := pluginDirFor(t, stubEngineSpec{name: "good", load: enginehost.LoadEager})
	extra := filepath.Join(dir, "voicego-engine-extra")
	if err := os.WriteFile(extra, []byte("#!/bin/true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	loaded := &config.Loaded{Root: config.Root{Engines: config.EnginesSection{
		PluginDir: dir,
		Engine:    []config.EngineV2Spec{{Name: "good", Enabled: true, Load: "eager"}},
	}}}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	specs, err := buildSupervisorSpecs(loaded, logger)
	if err != nil {
		t.Fatalf("buildSupervisorSpecs: %v", err)
	}
	if len(specs) != 1 || specs[0].Name != "good" {
		t.Fatalf("specs = %+v, want only good (extra never auto-enabled)", specs)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "not configured/enabled") || !strings.Contains(logs, "engine=extra") ||
		!strings.Contains(logs, "[[engines.engine]]") {
		t.Errorf("unconfigured INFO log missing snippet:\n%s", logs)
	}
}
