package enginehost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/metrics"
	enginev1 "voicego/pkg/api/engine/v1"
)

// shortRuntimeBase returns a short temp directory for the plugin runtime base
// (the go-plugin socket path must stay under Linux's 108-byte sun_path limit).
func shortRuntimeBase(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vg-rt-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// newSupervisionSupervisor builds a supervisor with the given config mutator
// applied before defaults are resolved.
func newSupervisionSupervisor(t *testing.T, dir, cfgPath string, specs []EngineSpec, mutate func(*Config)) *Supervisor {
	t.Helper()
	cfg := Config{
		Logger:             testLogger(t),
		HealthInterval:     20 * time.Millisecond,
		HealthPingTimeout:  150 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 200 * time.Millisecond,
		KillTimeout:        500 * time.Millisecond,
		Backoff:            fastBackoff(),
		RuntimeBase:        shortRuntimeBase(t),
		// Existing supervision tests pin the v2.3 terminal-DEAD behavior;
		// recovery_test.go exercises recovery explicitly.
		DisableRecovery: true,
	}
	if mutate != nil {
		mutate(&cfg)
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
	return s
}

func scrapeMetrics(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	var b bytes.Buffer
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	return b.String()
}

func TestCrashReasonOf(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"exit", errCrashExit, "exit"},
		{"health", errCrashHealth, "health"},
		{"wedge", errCrashWedge, "wedge"},
		{"spawn", errCrashSpawn, "spawn"},
		{"wrapped exit", errors.Join(errors.New("outer"), errCrashExit), "exit"},
		{"unknown", errors.New("boom"), "health"},
	}
	for _, tc := range cases {
		if got := crashReasonOf(tc.err); got != tc.want {
			t.Errorf("%s: crashReasonOf = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestRuntimePluginDirReapStale verifies the runtime directory is created
// 0700 and that stale plugin-dir* entries are removed while live entries,
// files and symlinks are left alone.
func TestRuntimePluginDirReapStale(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	base := shortRuntimeBase(t)
	plugins := filepath.Join(base, "plugins")
	if err := os.MkdirAll(plugins, 0o700); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}
	stale := filepath.Join(plugins, "plugin-dir-stale")
	fresh := filepath.Join(plugins, "plugin-dir-fresh")
	notDir := filepath.Join(plugins, "plugin-dir-file")
	outside := t.TempDir()
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(fresh, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(outside, "keep")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(plugins, "plugin-dir-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	old := processStart.Add(-time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fresh, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}

	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) { c.RuntimeBase = base })
	if got := s.runtimePluginDir; got != plugins {
		t.Fatalf("runtimePluginDir = %q, want %q", got, plugins)
	}
	fi, err := os.Lstat(plugins)
	if err != nil {
		t.Fatalf("lstat plugins: %v", err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("plugins dir mode = %o, want 0700", fi.Mode().Perm())
	}
	s.ReapStaleRuntimeDirs()

	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Errorf("stale plugin dir still present (err=%v)", err)
	}
	for _, p := range []string{fresh, notDir, link, marker} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s should survive reap: %v", p, err)
		}
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink was followed/removed: fi=%v err=%v", fi, err)
	}
}

// TestPluginRuntimeDirCleanup verifies plugin-dir* entries created for the
// engine sockets are gone after a clean Shutdown.
func TestPluginRuntimeDirCleanup(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	base := shortRuntimeBase(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	var runtimeDir string
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) { c.RuntimeBase = base })
	runtimeDir = s.runtimePluginDir

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	found := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "plugin-dir") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected at least one plugin-dir entry while running, got %v", entries)
	}
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	entries, err = os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("readdir after shutdown: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "plugin-dir") {
			t.Errorf("leftover plugin runtime entry after shutdown: %s", e.Name())
		}
	}
}

// TestSupervisorMetricsCrashLoopToDead asserts the state gauge, crash reason,
// restart attempts, backoff histogram and dead gauge for the
// crash_marker → DEAD scenario.
func TestSupervisorMetricsCrashLoopToDead(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crash.marker")
	cfgPath := writeStubConfig(t, `mode = "silence"
crash_marker = "`+marker+`"
crash_after = "400ms"`)
	reg := metrics.New()
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.Backoff = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if st, _ := s.State("stub"); st != StateReady {
		t.Fatalf("state = %s, want READY", st)
	}
	text := scrapeMetrics(t, reg)
	if !strings.Contains(text, `voicegod_engine_state{engine="stub",state="ready"} 1`) {
		t.Errorf("missing ready=1 state series:\n%s", text)
	}
	waitState(t, s, "stub", StateDead, 5*time.Second)

	if _, err := s.EnsureReady(ctx, "stub"); !errors.Is(err, ErrEngineDead) {
		t.Errorf("EnsureReady after DEAD = %v, want ErrEngineDead", err)
	}
	text = scrapeMetrics(t, reg)
	for _, want := range []string{
		`voicegod_engine_state{engine="stub",state="ready"} 0`,
		`voicegod_engine_state{engine="stub",state="dead"} 1`,
		`voicegod_engine_dead{engine="stub"} 1`,
		`voicegod_engine_restart_attempts_total{engine="stub"} 2`,
		`voicegod_engine_restart_backoff_seconds_count 2`,
		`reason="exit"`,
		`reason="spawn"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Prometheus output missing %q:\n%s", want, text)
		}
	}
	// Old state series must be cleared (one-hot), and a crash-loop dead
	// engine must report dead=1 after restart attempts.
	snap := reg.Snapshot()
	if len(snap.EngineStates) == 0 {
		t.Error("Snapshot.EngineStates is empty")
	}
	if len(snap.EngineDead) == 0 || snap.EngineDead[0].Dead != true {
		t.Errorf("Snapshot.EngineDead = %+v, want stub dead", snap.EngineDead)
	}
	if len(snap.EngineCrashes) == 0 {
		t.Error("Snapshot.EngineCrashes is empty")
	}
}

// TestSupervisorMetricsRestartOK exercises a successful crash → restart with
// the stub crashing on Synthesize.
func TestSupervisorMetricsRestartOK(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "crash_on_synth"
crash_on_synth_n = 1`)
	reg := metrics.New()
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.Backoff = []time.Duration{22 * time.Millisecond, 22 * time.Millisecond, 22 * time.Millisecond}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	// Trigger the crash via a Synthesize call.
	client, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	_ = crashEngineOnce(ctx, client)
	waitState(t, s, "stub", StateReady, 5*time.Second)
	// Wait until the restart metric is visible.
	deadline := time.Now().Add(3 * time.Second)
	for {
		text := scrapeMetrics(t, reg)
		if strings.Contains(text, `voicegod_engine_restarts_total{engine="stub"} 1`) {
			for _, want := range []string{
				`voicegod_engine_restart_attempts_total{engine="stub"} 1`,
				`voicegod_engine_restart_backoff_seconds_count 1`,
				`voicegod_engine_restarts_total 1`,
				`voicegod_engine_state{engine="stub",state="ready"} 1`,
				`voicegod_engine_dead{engine="stub"} 0`,
			} {
				if !strings.Contains(text, want) {
					t.Errorf("Prometheus output missing %q:\n%s", want, text)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("restart success metric not observed:\n%s", text)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestStableResetAfterWindow proves the restart budget resets only after the
// engine stays READY for StableResetAfter: with a budget of 2, three crashes
// spaced by the stability window still recover, whereas without the reset the
// third would mark the engine DEAD.
func TestStableResetAfterWindow(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "crash_on_synth"
crash_on_synth_n = 1`)
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Backoff = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
		c.StableResetAfter = 40 * time.Millisecond
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	// Crash 1 via real synth.
	c1, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady 1: %v", err)
	}
	_ = crashEngineOnce(ctx, c1)
	waitState(t, s, "stub", StateReady, 5*time.Second)
	// Let the stability window fire and reset attempts to 0.
	time.Sleep(120 * time.Millisecond)
	// Crash 2.
	c2, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady 2: %v", err)
	}
	_ = crashEngineOnce(ctx, c2)
	waitState(t, s, "stub", StateReady, 5*time.Second)
	// Crash 3 immediately (inside the stability window): with the reset after
	// crash 1, attempts is 1 here and the engine still recovers.
	c3, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady 3: %v", err)
	}
	_ = crashEngineOnce(ctx, c3)
	waitState(t, s, "stub", StateReady, 5*time.Second)
	if st, _ := s.State("stub"); st != StateReady {
		t.Fatalf("state after 3rd crash = %s, want READY (attempts should have reset)", st)
	}
}

func TestSupervisorHealthy(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, nil)
	if s.Healthy() {
		t.Fatal("Healthy before Boot = true, want false")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if !s.Healthy() {
		t.Fatal("Healthy after READY = false, want true")
	}
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if s.Healthy() {
		t.Fatal("Healthy after Shutdown = true, want false")
	}
}

// crashEngineOnce drives one Synthesize to its terminal error; with the stub's
// crash_on_synth knob this kills the plugin process.
func crashEngineOnce(ctx context.Context, c *Client) error {
	stream, err := c.Synthesize(ctx, &enginev1.SynthRequest{
		Text:        "crash",
		Voice:       "stub-en-us",
		UtteranceId: "crash-once",
	})
	if err != nil {
		return err
	}
	for {
		if _, err := stream.Recv(); err != nil {
			return err
		}
	}
}
