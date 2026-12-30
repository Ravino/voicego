package enginehost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/metrics"
)

type recLogBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *recLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *recLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func waitForCond(t *testing.T, desc string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s within %s", desc, within)
}

func newRecoverySupervisor(t *testing.T, dir string, specs []EngineSpec, mutate func(*Config)) *Supervisor {
	t.Helper()
	cfg := Config{
		Logger:             testLogger(t),
		RuntimeBase:        shortRuntimeBase(t),
		HealthInterval:     20 * time.Millisecond,
		HealthPingTimeout:  150 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 200 * time.Millisecond,
		KillTimeout:        500 * time.Millisecond,
		Backoff:            fastBackoff(),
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

func bootSupervisor(t *testing.T, s *Supervisor) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
}

func engineCountMetric(in []metrics.EngineCount, engine string) (uint64, bool) {
	for _, c := range in {
		if c.Engine == engine {
			return c.Count, true
		}
	}
	return 0, false
}

func engineBoolMetric(dead []metrics.EngineDeadSample, name string) (bool, bool) {
	for _, e := range dead {
		if e.Engine == name {
			return e.Dead, true
		}
	}
	return false, false
}

func enginePendingMetric(in []metrics.EnginePendingSample, name string) (bool, bool) {
	for _, e := range in {
		if e.Engine == name {
			return e.Pending, true
		}
	}
	return false, false
}

func recoveryMetricValues(reg *metrics.Registry, engine string) (attempts, failures, recoveries uint64, pending, dead bool) {
	snap := reg.Snapshot()
	attempts, _ = engineCountMetric(snap.EngineRecoveryAttempts, engine)
	failures, _ = engineCountMetric(snap.EngineRecoveryFailures, engine)
	recoveries, _ = engineCountMetric(snap.EngineRecoveries, engine)
	pending, _ = enginePendingMetric(snap.EngineRecoveryPending, engine)
	dead, _ = engineBoolMetric(snap.EngineDead, engine)
	return
}

func TestRecoveryConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg := Config{}.withDefaults()
	if cfg.DisableRecovery {
		t.Error("zero Config withDefaults disabled recovery; default should enable it")
	}
	if cfg.RecoveryCooldown != 10*time.Second || cfg.RecoveryCooldownMax != 5*time.Minute || cfg.RecoveryMaxAttempts != 5 {
		t.Errorf("defaults = %v/%v/%d, want 10s/5m/5", cfg.RecoveryCooldown, cfg.RecoveryCooldownMax, cfg.RecoveryMaxAttempts)
	}
	// DisableRecovery is preserved and disables the effective policy.
	cfg = Config{DisableRecovery: true, RecoveryCooldown: 3 * time.Second}.withDefaults()
	if !cfg.DisableRecovery || cfg.recoveryEnabled() {
		t.Error("DisableRecovery not preserved/effective")
	}
	// Max below base is defensively clamped to base.
	cfg = Config{RecoveryCooldown: 10 * time.Second, RecoveryCooldownMax: time.Second}.withDefaults()
	if cfg.RecoveryCooldownMax != 10*time.Second {
		t.Errorf("clamped RecoveryCooldownMax = %v, want 10s", cfg.RecoveryCooldownMax)
	}

	// A supervisor built with New from a zero-value recovery config is
	// recoverable by default (withDefaults runs inside New).
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s, err := New(Config{
		Logger:           testLogger(t),
		RuntimeBase:      shortRuntimeBase(t),
		HandshakeTimeout: 5 * time.Second,
		Backoff:          fastBackoff(),
	}, dir, []EngineSpec{{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	if s.cfg.DisableRecovery || s.cfg.RecoveryCooldown != 10*time.Second ||
		s.cfg.RecoveryCooldownMax != 5*time.Minute || s.cfg.RecoveryMaxAttempts != 5 {
		t.Errorf("supervisor defaults = disable=%v %v/%v/%d, want enabled 10s/5m/5",
			s.cfg.DisableRecovery, s.cfg.RecoveryCooldown, s.cfg.RecoveryCooldownMax, s.cfg.RecoveryMaxAttempts)
	}
}

func TestRecoveryDelay(t *testing.T) {
	t.Parallel()
	cases := []struct {
		base, max time.Duration
		attempt   int
		want      time.Duration
	}{
		{5 * time.Millisecond, 12 * time.Millisecond, 0, 5 * time.Millisecond},
		{5 * time.Millisecond, 12 * time.Millisecond, 1, 10 * time.Millisecond},
		{5 * time.Millisecond, 12 * time.Millisecond, 2, 12 * time.Millisecond},
		{5 * time.Millisecond, 12 * time.Millisecond, 3, 12 * time.Millisecond},
		{5 * time.Millisecond, 12 * time.Millisecond, 1000, 12 * time.Millisecond},
		{10 * time.Second, 5 * time.Minute, 0, 10 * time.Second},
		{10 * time.Second, 5 * time.Minute, 1, 20 * time.Second},
		{10 * time.Second, 5 * time.Minute, 2, 40 * time.Second},
		{10 * time.Second, 5 * time.Minute, 3, 80 * time.Second},
		{10 * time.Second, 5 * time.Minute, 4, 160 * time.Second},
		{10 * time.Second, 5 * time.Minute, 5, 5 * time.Minute},
		{time.Hour, 24 * time.Hour, 100, 24 * time.Hour},
		{10 * time.Second, time.Second, 0, 10 * time.Second}, // max clamped to base
		{0, time.Second, 3, 0},
	}
	for _, tc := range cases {
		if got := recoveryDelay(tc.base, tc.max, tc.attempt); got != tc.want {
			t.Errorf("recoveryDelay(%v,%v,%d) = %v, want %v", tc.base, tc.max, tc.attempt, got, tc.want)
		}
	}
}

func TestRecovery_QuarantineProbeSucceeds(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crash.marker")
	cfgPath := writeStubConfig(t, fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "200ms"
min_duration = "10ms"
`, marker))
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.RecoveryCooldown = 120 * time.Millisecond
		c.RecoveryCooldownMax = 800 * time.Millisecond
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = 2 * time.Second
	})
	bootSupervisor(t, s)
	waitState(t, s, "stub", StateDead, 5*time.Second)
	waitForCond(t, "dead+pending gauges", 2*time.Second, func() bool {
		_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
		return pending && dead
	})
	if !s.Healthy() {
		t.Fatal("Healthy() = false while DEAD recoverable, want true")
	}
	if cat, _ := s.Catalog("stub"); cat == nil {
		t.Fatal("DEAD engine lost its last-known catalog")
	}
	start := time.Now()
	if _, err := s.EnsureReady(context.Background(), "stub"); !errors.Is(err, ErrEngineDead) {
		t.Fatalf("EnsureReady while quarantined = %v, want ErrEngineDead", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("EnsureReady fast-fail took %s, want <100ms", elapsed)
	}

	// Allow the probe to succeed on the next cooldown by clearing the marker.
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove marker: %v", err)
	}
	waitState(t, s, "stub", StateReady, 5*time.Second)
	waitForCond(t, "recovery metrics", 2*time.Second, func() bool {
		a, f, r, pending, dead := recoveryMetricValues(reg, "stub")
		return a == 1 && f == 0 && r == 1 && !pending && !dead
	})
	waitForCond(t, "recovered log and DEAD->READY transition", 2*time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, `"msg":"engine recovered"`) &&
			strings.Contains(logs, `"from":"DEAD","to":"READY"`)
	})
	if !s.Healthy() {
		t.Fatal("Healthy() = false after recovery, want true")
	}
	client, err := s.EnsureReady(context.Background(), "stub")
	if err != nil || client == nil {
		t.Fatalf("EnsureReady after recovery = (%v, %v), want live client", client, err)
	}

	var b bytes.Buffer
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	text := b.String()
	for _, want := range []string{
		`voicegod_engine_recovery_attempts_total{engine="stub"} 1`,
		`voicegod_engine_recoveries_total{engine="stub"} 1`,
		`voicegod_engine_dead{engine="stub"} 0`,
		`voicegod_engine_recovery_pending{engine="stub"} 0`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Prometheus output missing %q:\n%s", want, text)
		}
	}
	logs := logBuf.String()
	for _, want := range []string{
		`"msg":"engine dead"`,
		`"recoverable":true`,
		`"recovery_in_ms":120`,
		`"recovery_attempt":1`,
		`"recovery_max_attempts":5`,
		`"msg":"engine recovery attempt"`,
		`"msg":"engine recovered"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing %q:\n%s", want, logs)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
	if pending || dead {
		t.Errorf("after shutdown pending=%v dead=%v, want both false", pending, dead)
	}
}

func TestRecovery_FastFailKickWedgeAndNoEarlyProbe(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crash.marker")
	cfgPath := writeStubConfig(t, fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "200ms"
min_duration = "10ms"
`, marker))
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.RecoveryCooldown = 400 * time.Millisecond
		c.RecoveryCooldownMax = time.Second
		c.RecoveryMaxAttempts = 5
	})
	bootSupervisor(t, s)
	waitState(t, s, "stub", StateDead, 5*time.Second)

	start := time.Now()
	if _, err := s.EnsureReady(context.Background(), "stub"); !errors.Is(err, ErrEngineDead) {
		t.Fatalf("EnsureReady while quarantined = %v, want ErrEngineDead", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("EnsureReady fast-fail took %s, want <100ms", elapsed)
	}
	for i := 0; i < 5; i++ {
		if err := s.KickSpawn("stub"); err != nil {
			t.Fatalf("KickSpawn while quarantined = %v, want nil", err)
		}
		if err := s.RestartOnWedge("stub"); err != nil {
			t.Fatalf("RestartOnWedge while quarantined = %v, want nil", err)
		}
	}
	time.Sleep(120 * time.Millisecond)
	a, f, r, pending, dead := recoveryMetricValues(reg, "stub")
	if a != 0 || f != 0 || r != 0 {
		t.Errorf("attempts/failures/recoveries = %d/%d/%d, want 0/0/0 before cooldown", a, f, r)
	}
	if !pending || !dead {
		t.Errorf("pending=%v dead=%v, want true/true while quarantined", pending, dead)
	}
	if st, _ := s.State("stub"); st != StateDead {
		t.Errorf("state = %s, want DEAD", st)
	}
	if !s.Healthy() {
		t.Error("Healthy() = false while quarantined, want true")
	}
	if strings.Contains(logBuf.String(), `"msg":"engine recovery attempt"`) {
		t.Error("recovery attempt started before cooldown elapsed (KickSpawn/wedge shortened it)")
	}

	// Let the next probe succeed.
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove marker: %v", err)
	}
	waitState(t, s, "stub", StateReady, 5*time.Second)
	waitForCond(t, "attempts=1 after recovery", 2*time.Second, func() bool {
		a, _, r, pending, dead := recoveryMetricValues(reg, "stub")
		return a == 1 && r == 1 && !pending && !dead
	})
}

func TestRecovery_CooldownProgressionCapAndTerminal(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crash.marker")
	cfgPath := writeStubConfig(t, fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "200ms"
min_duration = "10ms"
`, marker))
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.RecoveryCooldown = 5 * time.Millisecond
		c.RecoveryCooldownMax = 12 * time.Millisecond
		c.RecoveryMaxAttempts = 4
	})
	bootSupervisor(t, s)
	waitState(t, s, "stub", StateDead, 5*time.Second)
	waitForCond(t, "terminal DEAD after 4 failed probes", 5*time.Second, func() bool {
		a, f, r, pending, dead := recoveryMetricValues(reg, "stub")
		st, _ := s.State("stub")
		return a == 4 && f == 4 && r == 0 && !pending && dead && st == StateDead && !s.Healthy()
	})
	snap := reg.Snapshot()
	if snap.EngineRecoveryCooldown.Count != 4 {
		t.Errorf("cooldown observations = %d, want 4", snap.EngineRecoveryCooldown.Count)
	}
	// 5ms + 10ms + 12ms + 12ms = 39ms (cap applied for exponents 2 and 3).
	if got, want := snap.EngineRecoveryCooldown.Sum, 39*time.Millisecond; got != want {
		t.Errorf("cooldown sum = %v, want %v", got, want)
	}
	if len(snap.EngineRecoveryCooldown.Buckets) > 0 && snap.EngineRecoveryCooldown.Buckets[0].Cumulative != 4 {
		t.Errorf("first bucket cumulative = %d, want 4", snap.EngineRecoveryCooldown.Buckets[0].Cumulative)
	}
	waitForCond(t, "terminal log", time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, `"msg":"engine dead"`) &&
			strings.Contains(logs, `"terminal":true`) &&
			strings.Contains(logs, `"reason":"max_recovery_attempts"`) &&
			strings.Contains(logs, `"recovery_attempts":4`)
	})
	if _, err := s.EnsureReady(context.Background(), "stub"); !errors.Is(err, ErrEngineDead) {
		t.Errorf("EnsureReady terminal DEAD = %v, want ErrEngineDead", err)
	}
	// No further probes after terminal.
	time.Sleep(60 * time.Millisecond)
	if a, _, _, _, _ := recoveryMetricValues(reg, "stub"); a != 4 {
		t.Errorf("attempts after terminal = %d, want 4 (no further probes)", a)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
	if pending || dead {
		t.Errorf("after shutdown pending=%v dead=%v, want both false", pending, dead)
	}
}

func TestRecovery_UnlimitedAttempts(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crash.marker")
	cfgPath := writeStubConfig(t, fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "200ms"
min_duration = "10ms"
`, marker))
	reg := metrics.New()
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.RecoveryCooldown = 5 * time.Millisecond
		c.RecoveryCooldownMax = 10 * time.Millisecond
		c.RecoveryMaxAttempts = -1
	})
	bootSupervisor(t, s)
	waitState(t, s, "stub", StateDead, 5*time.Second)
	waitForCond(t, "at least 6 probes at capped delay", 5*time.Second, func() bool {
		a, _, _, pending, dead := recoveryMetricValues(reg, "stub")
		return a >= 6 && pending && dead
	})
	if st, _ := s.State("stub"); st != StateDead {
		t.Errorf("state = %s, want DEAD (stays dead while probing)", st)
	}
	if !s.Healthy() {
		t.Error("Healthy() = false with unlimited recovery pending, want true")
	}
	cd := reg.Snapshot().EngineRecoveryCooldown
	if cd.Max != 10*time.Millisecond {
		t.Errorf("cooldown max = %v, want capped at 10ms", cd.Max)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
	if pending || dead {
		t.Errorf("after shutdown pending=%v dead=%v, want false/false", pending, dead)
	}
	if p := s.plugins["stub"]; p.recoveryTimer != nil {
		t.Error("recovery timer still armed after shutdown")
	}
}

func TestRecovery_ShutdownDuringQuarantineClearsGauges(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crash.marker")
	cfgPath := writeStubConfig(t, fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "200ms"
min_duration = "10ms"
`, marker))
	reg := metrics.New()
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.RecoveryCooldown = 5 * time.Second
		c.RecoveryCooldownMax = 10 * time.Second
		c.RecoveryMaxAttempts = 5
	})
	bootSupervisor(t, s)
	waitState(t, s, "stub", StateDead, 5*time.Second)
	waitForCond(t, "pending+dead gauges before shutdown", time.Second, func() bool {
		_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
		return pending && dead
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Shutdown during quarantine took %s, want bounded", elapsed)
	}
	_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
	if pending || dead {
		t.Errorf("after shutdown pending=%v dead=%v, want false/false", pending, dead)
	}
	p := s.plugins["stub"]
	if p.recoveryTimer != nil {
		t.Error("recovery timer still armed after shutdown")
	}
	if st := p.getState(); st != StateDead {
		t.Errorf("state after shutdown = %s, want DEAD", st)
	}
	if err := p.snapErr(); err == nil || !strings.Contains(err.Error(), "shutdown") {
		t.Errorf("lastErr after shutdown = %v, want shutdown", err)
	}
	if s.Healthy() {
		t.Error("Healthy() = true after Shutdown, want false")
	}
}

func TestRecovery_ShutdownDuringSlowProbe(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
min_duration = "10ms"
`)
	reg := metrics.New()
	var starts atomic.Int32
	var enteredOnce sync.Once
	entered := make(chan struct{})
	var releaseOnce sync.Once
	release := make(chan struct{})
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)
	var startedPID atomic.Int64
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.Backoff = []time.Duration{}
		c.RecoveryCooldown = 30 * time.Millisecond
		c.RecoveryCooldownMax = time.Second
		c.RecoveryMaxAttempts = 5
		c.HandshakeTimeout = 2 * time.Second
		c.KillTimeout = 100 * time.Millisecond
		c.ShutdownRPCTimeout = 100 * time.Millisecond
		c.startCmd = func(cmd *exec.Cmd) error {
			n := starts.Add(1)
			if n == 1 {
				err := cmd.Start()
				if err == nil && cmd.Process != nil {
					startedPID.Store(int64(cmd.Process.Pid))
				}
				return err
			}
			if n == 2 {
				enteredOnce.Do(func() { close(entered) })
			}
			<-release
			err := cmd.Start()
			if err == nil && cmd.Process != nil {
				startedPID.Store(int64(cmd.Process.Pid))
			}
			return err
		}
	})
	bootSupervisor(t, s)
	// Backoff empty => a wedge crash goes straight to DEAD (recoverable).
	if err := s.RestartOnWedge("stub"); err != nil {
		t.Fatalf("RestartOnWedge: %v", err)
	}
	waitState(t, s, "stub", StateDead, 5*time.Second)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery probe never entered launcher")
	}
	// Release the blocked start shortly after shutdown begins so the late child
	// is started after the probe was abandoned and must be fenced/killed.
	go func() {
		time.Sleep(120 * time.Millisecond)
		releaseFn()
	}()
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := s.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Shutdown during slow probe took %s, want bounded", elapsed)
	}
	waitForCond(t, "late child started after fence abandon", 2*time.Second, func() bool {
		return startedPID.Load() > 0
	})
	waitProcGone(t, int(startedPID.Load()), 2*time.Second)
	_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
	if pending || dead {
		t.Errorf("after shutdown pending=%v dead=%v, want false/false", pending, dead)
	}
	if p := s.plugins["stub"]; p.recoveryTimer != nil {
		t.Error("recovery timer still armed after shutdown")
	}
	// M4 §6 test 12: shutdown during a slow probe leaves no staged epoch,
	// timer, health watcher or published live generation behind.
	p := s.plugins["stub"]
	pub := snapshotPublished(p)
	if pub.state != StateDead || pub.liveEpoch != nil || pub.client != nil || pub.deadRecoverable {
		t.Errorf("published after slow-probe shutdown: state=%s liveEpoch=%p client=%p recoverable=%v",
			pub.state, pub.liveEpoch, pub.client, pub.deadRecoverable)
	}
	if p.epoch != nil || p.stableTimer != nil || p.recoveryTimer != nil ||
		p.healthStop != nil || p.healthDone != nil || p.healthCrash != nil || p.healthGen != 0 ||
		p.recoveryPhase != recoveryTerminal || p.pid.Load() != 0 {
		t.Errorf("manager state after slow-probe shutdown: epoch=%p stable=%p recovery=%p healthStop=%p healthDone=%p healthCrash=%p healthGen=%d phase=%v pid=%d",
			p.epoch, p.stableTimer, p.recoveryTimer, p.healthStop, p.healthDone, p.healthCrash, p.healthGen, p.recoveryPhase, p.pid.Load())
	}
}

func TestRecovery_ProbeFailureFencesAndKillsChild(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
min_duration = "10ms"
`)
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var starts atomic.Int32
	entered := make(chan struct{})
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	release := make(chan struct{})
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)
	var startedPID atomic.Int64
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.Backoff = []time.Duration{}
		c.RecoveryCooldown = 400 * time.Millisecond // generous window before next probe
		c.RecoveryCooldownMax = 2 * time.Second
		c.RecoveryMaxAttempts = 2
		// Long enough for the initial stub boot to survive a loaded CI runner
		// (a 120ms budget flaked at boot before the probe even ran), short
		// enough that the blocked probe still fails within the wait budgets.
		c.HandshakeTimeout = 1 * time.Second
		c.KillTimeout = 100 * time.Millisecond
		c.startCmd = func(cmd *exec.Cmd) error {
			n := starts.Add(1)
			if n != 2 {
				err := cmd.Start()
				if err == nil && cmd.Process != nil {
					startedPID.Store(int64(cmd.Process.Pid))
				}
				return err
			}
			enteredOnce.Do(func() { close(entered) })
			<-release
			err := cmd.Start()
			if err == nil && cmd.Process != nil {
				startedPID.Store(int64(cmd.Process.Pid))
			}
			return err
		}
	})
	bootSupervisor(t, s)
	if err := s.RestartOnWedge("stub"); err != nil {
		t.Fatalf("RestartOnWedge: %v", err)
	}
	waitState(t, s, "stub", StateDead, 5*time.Second)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery probe never entered launcher")
	}
	// Wait for the handshake timeout to fail the probe and the host to kill/fence
	// the attempt.
	waitForCond(t, "probe failure metric", 5*time.Second, func() bool {
		a, f, _, pending, dead := recoveryMetricValues(reg, "stub")
		return a == 1 && f == 1 && pending && dead
	})
	if st, _ := s.State("stub"); st != StateDead {
		t.Errorf("state after probe failure = %s, want DEAD (never EXCLUDED)", st)
	}
	waitForCond(t, "second cooldown armed", time.Second, func() bool {
		return reg.Snapshot().EngineRecoveryCooldown.Count >= 2
	})
	releaseFn()
	waitForCond(t, "late child started", 2*time.Second, func() bool {
		return startedPID.Load() > 0
	})
	waitProcGone(t, int(startedPID.Load()), 2*time.Second)
	waitForCond(t, "re-quarantine warning log", time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, `"msg":"engine recovery probe timed out; re-quarantining"`) &&
			strings.Contains(logs, `"timeout_streak":1`) &&
			strings.Contains(logs, `"backoff_ms":400`) &&
			strings.Contains(logs, `"budget_charged":false`)
	})
	if !s.Healthy() {
		t.Error("Healthy() = false while re-quarantined, want true")
	}
}

func TestRecovery_ProbeSuccessThenCrashBeforeStableAndStableReset(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "m1")
	cfgPath := writeStubConfig(t, fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "250ms"
min_duration = "10ms"
`, marker))
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.RecoveryCooldown = 300 * time.Millisecond
		c.RecoveryCooldownMax = 2 * time.Second
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = 400 * time.Millisecond
	})
	bootSupervisor(t, s)
	waitState(t, s, "stub", StateReady, 5*time.Second)
	waitState(t, s, "stub", StateDead, 5*time.Second)

	// Probe 1 succeeds (marker removed), but the fresh stub recreates the
	// marker and crashes after 250ms — before StableResetAfter (400ms).
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove marker: %v", err)
	}
	waitState(t, s, "stub", StateReady, 5*time.Second)
	waitForCond(t, "probe 1 recovery metrics", 2*time.Second, func() bool {
		a, _, r, _, _ := recoveryMetricValues(reg, "stub")
		return a == 1 && r == 1
	})
	waitState(t, s, "stub", StateDead, 5*time.Second)
	waitForCond(t, "second cooldown 2x base", 2*time.Second, func() bool {
		cd := reg.Snapshot().EngineRecoveryCooldown
		return cd.Count == 2 && cd.Sum == 300*time.Millisecond+600*time.Millisecond
	})
	// attempts was still exhausted, so the crash re-entered DEAD without a new
	// restart attempt; recoveryAttempts stayed 1 (next probe exponent advanced).
	waitForCond(t, "attempts still 1 after unstable probe", time.Second, func() bool {
		a, _, r, pending, dead := recoveryMetricValues(reg, "stub")
		return a == 1 && r == 1 && pending && dead
	})

	// Rewrite the config to stay healthy and clear the marker before probe 2.
	if err := os.WriteFile(cfgPath, []byte("mode = \"silence\"\nmin_duration = \"10ms\"\n"), 0o600); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}
	_ = os.Remove(marker)
	waitState(t, s, "stub", StateReady, 5*time.Second)
	waitForCond(t, "probe 2 recovered + stable budget reset log", 3*time.Second, func() bool {
		a, _, r, pending, dead := recoveryMetricValues(reg, "stub")
		logs := logBuf.String()
		return a == 2 && r == 2 && !pending && !dead &&
			strings.Contains(logs, `"msg":"engine stable; restart attempt budget reset"`) &&
			strings.Contains(logs, `"recovery_attempt":0`)
	})
	restartBefore, _ := engineCountMetric(reg.Snapshot().EngineRestartAttempts, "stub")

	// A fresh crash episode after the stable window gets a fresh crash budget
	// (normal backoff restarts) and a fresh recovery budget starting at base.
	marker2 := filepath.Join(t.TempDir(), "m2")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "200ms"
min_duration = "10ms"
`, marker2)), 0o600); err != nil {
		t.Fatalf("rewrite config 2: %v", err)
	}
	if err := s.RestartOnWedge("stub"); err != nil {
		t.Fatalf("RestartOnWedge: %v", err)
	}
	waitState(t, s, "stub", StateDead, 5*time.Second)
	waitForCond(t, "fresh cooldown base after stable reset", 2*time.Second, func() bool {
		cd := reg.Snapshot().EngineRecoveryCooldown
		return cd.Count == 3 && cd.Sum == (300+600+300)*time.Millisecond
	})
	restartAfter, _ := engineCountMetric(reg.Snapshot().EngineRestartAttempts, "stub")
	if restartAfter <= restartBefore {
		t.Errorf("restart attempts = %d after fresh crash episode, want > %d (fresh crash budget)", restartAfter, restartBefore)
	}
	waitForCond(t, "fresh recovery budget probe 3", 3*time.Second, func() bool {
		a, f, _, pending, dead := recoveryMetricValues(reg, "stub")
		return a == 3 && f == 1 && pending && dead
	})
}

func TestRecovery_InitialSpawnFailureNeverProbed(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "crash_on_init"`)
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.RecoveryCooldown = 20 * time.Millisecond
		c.RecoveryCooldownMax = 80 * time.Millisecond
		c.RecoveryMaxAttempts = 5
	})
	bootSupervisor(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.EnsureReady(ctx, "stub"); !errors.Is(err, ErrEngineExcluded) {
		t.Fatalf("EnsureReady initial spawn failure = %v, want ErrEngineExcluded", err)
	}
	if st, _ := s.State("stub"); st != StateExcluded {
		t.Fatalf("state = %s, want EXCLUDED", st)
	}
	if s.Healthy() {
		t.Error("Healthy() = true with only an EXCLUDED engine, want false")
	}
	time.Sleep(150 * time.Millisecond)
	if st, _ := s.State("stub"); st != StateExcluded {
		t.Errorf("EXCLUDED engine changed state to %s after cooldowns, want EXCLUDED", st)
	}
	if a, f, r, pending, dead := recoveryMetricValues(reg, "stub"); a != 0 || f != 0 || r != 0 || pending || dead {
		t.Errorf("EXCLUDED recovery metrics = %d/%d/%d pending=%v dead=%v, want all zero", a, f, r, pending, dead)
	}
	if strings.Contains(logBuf.String(), `"msg":"engine recovery attempt"`) {
		t.Error("EXCLUDED engine was probed by recovery")
	}
	if _, err := s.EnsureReady(ctx, "stub"); !errors.Is(err, ErrEngineExcluded) {
		t.Errorf("second EnsureReady = %v, want ErrEngineExcluded", err)
	}
}

func TestRecovery_DisabledTerminalDead(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crash.marker")
	cfgPath := writeStubConfig(t, fmt.Sprintf(`mode = "silence"
crash_marker = %q
crash_after = "200ms"
min_duration = "10ms"
`, marker))
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.DisableRecovery = true
	})
	bootSupervisor(t, s)
	waitState(t, s, "stub", StateDead, 5*time.Second)
	waitForCond(t, "disabled terminal dead gauges/log", 2*time.Second, func() bool {
		_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
		logs := logBuf.String()
		return pending == false && dead && !s.Healthy() &&
			strings.Contains(logs, `"terminal":true`) &&
			strings.Contains(logs, `"reason":"disabled"`)
	})
	if a, f, r, _, _ := recoveryMetricValues(reg, "stub"); a != 0 || f != 0 || r != 0 {
		t.Errorf("recovery metrics = %d/%d/%d, want 0/0/0 when disabled", a, f, r)
	}
	time.Sleep(80 * time.Millisecond)
	if st, _ := s.State("stub"); st != StateDead {
		t.Errorf("state = %s, want DEAD", st)
	}
	if _, err := s.EnsureReady(context.Background(), "stub"); !errors.Is(err, ErrEngineDead) {
		t.Errorf("EnsureReady = %v, want ErrEngineDead", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
	if pending || dead {
		t.Errorf("after shutdown pending=%v dead=%v, want false/false", pending, dead)
	}
}

func TestRecovery_HealthyMatrix(t *testing.T) {
	t.Parallel()
	mkPlugin := func(name string, load Load, st State, rec bool) *enginePlugin {
		var wg sync.WaitGroup
		p := newEnginePlugin(Discovered{Name: name}, load, "", Config{Logger: slog.New(slog.DiscardHandler)}, &wg)
		p.mu.Lock()
		p.state = st
		p.deadRecoverable = rec
		p.mu.Unlock()
		return p
	}
	mkSup := func(closed bool, ps ...*enginePlugin) *Supervisor {
		m := make(map[string]*enginePlugin, len(ps))
		for i, p := range ps {
			m[fmt.Sprintf("p%d", i)] = p
		}
		return &Supervisor{plugins: m, closed: closed}
	}
	cases := []struct {
		name string
		sup  *Supervisor
		want bool
	}{
		{"recoverable DEAD", mkSup(false, mkPlugin("a", LoadEager, StateDead, true)), true},
		{"terminal DEAD", mkSup(false, mkPlugin("a", LoadEager, StateDead, false)), false},
		{"excluded", mkSup(false, mkPlugin("a", LoadEager, StateExcluded, false)), false},
		{"lazy registered", mkSup(false, mkPlugin("a", LoadLazy, StateRegistered, false)), true},
		{"eager registered", mkSup(false, mkPlugin("a", LoadEager, StateRegistered, false)), false},
		{"ready", mkSup(false, mkPlugin("a", LoadEager, StateReady, false)), true},
		{"busy", mkSup(false, mkPlugin("a", LoadEager, StateBusy, false)), true},
		{"handshaking", mkSup(false, mkPlugin("a", LoadEager, StateHandshaking, false)), true},
		{"restarting", mkSup(false, mkPlugin("a", LoadEager, StateRestarting, false)), true},
		{"discovered", mkSup(false, mkPlugin("a", LoadEager, StateDiscovered, false)), true},
		{"closed", mkSup(true, mkPlugin("a", LoadEager, StateReady, false)), false},
		{"closed recoverable DEAD", mkSup(true, mkPlugin("a", LoadEager, StateDead, true)), false},
		{"zero engines", mkSup(false), false},
		{"mixed terminal + recoverable", mkSup(false,
			mkPlugin("a", LoadEager, StateDead, false),
			mkPlugin("b", LoadEager, StateDead, true)), true},
		{"mixed excluded + terminal", mkSup(false,
			mkPlugin("a", LoadEager, StateExcluded, false),
			mkPlugin("b", LoadEager, StateDead, false)), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.sup.Healthy(); got != tc.want {
				t.Errorf("Healthy() = %v, want %v", got, tc.want)
			}
		})
	}
	var nilSup *Supervisor
	if nilSup.Healthy() {
		t.Error("nil supervisor Healthy() = true, want false")
	}
}

func TestRecovery_ManagerPanicContainment(t *testing.T) {
	t.Parallel()
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var wg sync.WaitGroup
	p := newEnginePlugin(Discovered{Name: "stub"}, LoadEager, "", Config{
		Logger:              logger,
		Metrics:             reg,
		Backoff:             fastBackoff(),
		RecoveryCooldown:    50 * time.Millisecond,
		RecoveryCooldownMax: 200 * time.Millisecond,
		RecoveryMaxAttempts: 2,
	}, &wg)
	p.mu.Lock()
	p.state = StateDead
	p.deadRecoverable = true
	p.mu.Unlock()
	p.recoveryPhase = recoveryQuarantined
	p.attempts = len(p.cfg.Backoff)
	p.deadSince = time.Now()
	sup := &Supervisor{plugins: map[string]*enginePlugin{"stub": p}}

	// Panic while quarantined: re-arm the timer, stay recoverable.
	p.panicStreak = 0
	p.protect("probeRecovery", func() { panic("boom") })
	if p.recoveryTimer == nil {
		t.Fatal("panic while quarantined left no recovery timer")
	}
	if !p.isDeadRecoverable() || !sup.Healthy() {
		t.Fatal("panic while quarantined left engine non-recoverable/unhealthy")
	}
	if pending, ok := enginePendingMetric(reg.Snapshot().EngineRecoveryPending, "stub"); !ok || !pending {
		t.Fatalf("pending gauge = %v (present=%v) after panic re-arm, want true", pending, ok)
	}
	// Simulate a probe step that panics: counts as a probe failure and re-arms.
	p.panicStreak = 0
	p.stopRecoveryTimer()
	p.recoveryPhase = recoveryProbing
	p.recoveryAttempts = 1
	p.protect("probeRecovery", func() { panic("boom probe") })
	if f, _ := engineCountMetric(reg.Snapshot().EngineRecoveryFailures, "stub"); f != 1 {
		t.Errorf("probe failure count = %d, want 1", f)
	}
	if p.recoveryTimer == nil || !p.isDeadRecoverable() {
		t.Fatal("panic in probing did not re-arm recoverable timer")
	}
	// Next probe panic exhausts attempts (2) and goes terminal.
	p.panicStreak = 0
	p.stopRecoveryTimer()
	p.recoveryPhase = recoveryProbing
	p.recoveryAttempts = 2
	p.protect("probeRecovery", func() { panic("boom probe 2") })
	if p.recoveryTimer != nil {
		t.Error("terminal DEAD still has a recovery timer")
	}
	if p.isDeadRecoverable() || sup.Healthy() {
		t.Error("terminal DEAD still recoverable/healthy")
	}
	if f, _ := engineCountMetric(reg.Snapshot().EngineRecoveryFailures, "stub"); f != 2 {
		t.Errorf("probe failure count = %d, want 2", f)
	}
	if st := p.getState(); st != StateDead {
		t.Errorf("state = %s, want DEAD", st)
	}

	// Max consecutive manager panics outside recovery -> terminal manager_panic.
	p2 := newEnginePlugin(Discovered{Name: "stub2"}, LoadEager, "", Config{
		Logger:  logger,
		Metrics: metrics.New(),
	}, &wg)
	for i := 0; i < maxManagerPanics; i++ {
		p2.protect("step", func() { panic("boom") })
	}
	if p2.getState() != StateDead || p2.isDeadRecoverable() || p2.recoveryTimer != nil {
		t.Errorf("after %d panics state=%s recoverable=%v timer=%v, want terminal DEAD",
			maxManagerPanics, p2.getState(), p2.isDeadRecoverable(), p2.recoveryTimer)
	}
	waitForCond(t, "manager_panic terminal log", time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, `"reason":"manager_panic"`) &&
			strings.Contains(logs, `"terminal":true`)
	})
}

func TestRecovery_ParkedWaitersWokenOnDead(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	p := newEnginePlugin(Discovered{Name: "stub"}, LoadEager, "", Config{Logger: slog.New(slog.DiscardHandler)}, &wg)
	p.mu.Lock()
	p.state = StateRestarting
	resp := make(chan waitRes, 1)
	p.waiters = append(p.waiters, parkedWaiter{ctx: context.Background(), resp: resp})
	p.mu.Unlock()
	p.setState(StateCrashed, errors.New("crash"))
	select {
	case res := <-resp:
		t.Fatalf("waiter woken too early on CRASHED: %+v", res)
	default:
	}
	p.setState(StateDead, errors.New("budget exhausted"))
	select {
	case res := <-resp:
		if !errors.Is(res.err, ErrEngineDead) {
			t.Errorf("parked waiter err = %v, want ErrEngineDead", res.err)
		}
	case <-time.After(time.Second):
		t.Fatal("parked waiter not woken on DEAD")
	}
}
