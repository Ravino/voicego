package enginehost

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"voicego/internal/metrics"
	"voicego/internal/testutil/fakeengine"
)

func writeFakeConfigFile(t *testing.T, path string, cfg fakeengine.Config) {
	t.Helper()
	data := mustTOML(t, cfg)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		t.Fatalf("write fake config: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("rename fake config: %v", err)
	}
}

func normalFakeConfig() fakeengine.Config {
	return fakeengine.Config{Mode: fakeengine.ModeNormal, MinDuration: "1ms", DurationPerChar: "1s"}
}

func hangFakeConfig() fakeengine.Config {
	c := normalFakeConfig()
	c.HandshakeHang = true
	return c
}

func timeoutFailureCount(reg *metrics.Registry, engine, kind string) uint64 {
	for _, c := range reg.Snapshot().EngineTimeoutFailures {
		if c.Engine == engine && c.Kind == kind {
			return c.Count
		}
	}
	return 0
}

func engineDeadGauge(reg *metrics.Registry, engine string) (bool, bool) {
	return engineBoolMetric(reg.Snapshot().EngineDead, engine)
}

func engineHealthStarvedCount(reg *metrics.Registry, engine string) uint64 {
	n, _ := engineCountMetric(reg.Snapshot().EngineHealthStarved, engine)
	return n
}

func engineHealthUnresponsiveCount(reg *metrics.Registry, engine string) uint64 {
	n, _ := engineCountMetric(reg.Snapshot().EngineHealthUnresponsive, engine)
	return n
}

// nonStarvedHook returns deadline errors with zero scheduling delay while fail
// is true, and SERVING once fail clears.
func nonStarvedHook(p *enginePlugin, fail *atomic.Bool) {
	p.healthJitterHook = func(time.Duration) time.Duration { return 0 }
	p.healthTimerHook = func(_ time.Duration, stop, pingDone <-chan struct{}) (bool, time.Duration) {
		select {
		case <-stop:
			return false, 0
		case <-pingDone:
			return false, 0
		case <-time.After(time.Millisecond):
		}
		return true, 0
	}
	p.healthProbeHook = func(context.Context, time.Duration) healthProbeResult {
		if fail.Load() {
			return healthProbeResult{err: status.Error(codes.DeadlineExceeded, "ping deadline")}
		}
		return healthProbeResult{status: healthStatusServing}
	}
}

func TestAllEnginesStarvedThenRecover(t *testing.T) {
	names := []string{"a", "b", "c"}
	dir := stubDirNamed(t, names...)
	cfgPath := writeStubConfig(t, `mode = "silence"
min_duration = "10ms"`)
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "a", Load: LoadEager, ConfigPath: cfgPath},
		{Name: "b", Load: LoadEager, ConfigPath: cfgPath},
		{Name: "c", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.HealthInterval = 5 * time.Millisecond
		c.HealthPingTimeout = 20 * time.Millisecond
		c.HealthFailureThreshold = 2
		c.HealthUnresponsiveGrace = 15 * time.Millisecond
		c.HealthStarvationThreshold = 250 * time.Millisecond
		c.TimeoutBackoffMax = 60 * time.Millisecond
		c.StableResetAfter = 500 * time.Millisecond
	})

	var starved atomic.Bool
	starved.Store(true)
	for _, name := range names {
		p := s.plugins[name]
		p.healthJitterHook = func(time.Duration) time.Duration { return 0 }
		p.healthTimerHook = func(_ time.Duration, stop, pingDone <-chan struct{}) (bool, time.Duration) {
			select {
			case <-stop:
				return false, 0
			case <-pingDone:
				return false, 0
			case <-time.After(time.Millisecond):
			}
			if starved.Load() {
				return true, 500 * time.Millisecond
			}
			return true, 0
		}
		p.healthProbeHook = func(context.Context, time.Duration) healthProbeResult {
			if starved.Load() {
				return healthProbeResult{err: context.DeadlineExceeded}
			}
			return healthProbeResult{status: healthStatusServing}
		}
	}
	bootSupervisor(t, s)

	waitForCond(t, "all engines accumulate starved probes", 3*time.Second, func() bool {
		for _, name := range names {
			if engineHealthStarvedCount(reg, name) < 8 {
				return false
			}
		}
		return true
	})
	// Stay starved well past 3x grace; a non-starved path would have fired.
	time.Sleep(80 * time.Millisecond)
	for _, name := range names {
		st, _ := s.State(name)
		if st != StateReady {
			t.Fatalf("engine %s state = %s under starvation, want READY", name, st)
		}
		if n := engineHealthUnresponsiveCount(reg, name); n != 0 {
			t.Errorf("engine %s EngineHealthUnresponsive = %d, want 0", name, n)
		}
		if n := crashReasonCount(reg, name, "health"); n != 0 {
			t.Errorf("engine %s health crashes = %d, want 0", name, n)
		}
		if n := restartAttemptMetric(reg, name); n != 0 {
			t.Errorf("engine %s restart attempts = %d, want 0", name, n)
		}
		if dead, ok := engineDeadGauge(reg, name); ok && dead {
			t.Errorf("engine %s DEAD gauge true under starvation", name)
		}
	}
	logs := logBuf.String()
	if strings.Contains(logs, `"msg":"engine dead"`) || strings.Contains(logs, `"msg":"engine unresponsive"`) {
		t.Errorf("starvation produced dead/unresponsive logs:\n%s", logs)
	}
	if !strings.Contains(logs, `"msg":"engine health starved"`) {
		t.Error("missing engine health starved log")
	}

	// Clearing the simulated host load lets probes succeed with no recovery.
	starved.Store(false)
	time.Sleep(60 * time.Millisecond)
	for _, name := range names {
		if st, _ := s.State(name); st != StateReady {
			t.Fatalf("engine %s state after load clear = %s, want READY", name, st)
		}
	}
	if len(reg.Snapshot().EngineCrashes) != 0 {
		t.Errorf("crashes recorded under starvation: %+v", reg.Snapshot().EngineCrashes)
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	waitForCond(t, "no goroutine leak after all-engine starvation cycle", 3*time.Second, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= baseGoroutines+4
	})
}

func TestUnresponsiveEngineQuarantinesAndRecovers(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
min_duration = "10ms"`)
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.HealthInterval = 5 * time.Millisecond
		c.HealthPingTimeout = 20 * time.Millisecond
		c.HealthFailureThreshold = 2
		c.HealthUnresponsiveGrace = 20 * time.Millisecond
		c.HealthStarvationThreshold = 5 * time.Second
		c.TimeoutBackoffMax = 100 * time.Millisecond
		c.RecoveryCooldown = 50 * time.Millisecond
		c.RecoveryCooldownMax = 200 * time.Millisecond
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = 2 * time.Second
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	var fail atomic.Bool
	fail.Store(true)
	nonStarvedHook(p, &fail)
	bootSupervisor(t, s)

	waitForCond(t, "engine quarantined after confirmed unresponsive", 3*time.Second, func() bool {
		st, _ := s.State("stub")
		_, _, _, pending, dead := recoveryMetricValues(reg, "stub")
		return st == StateDead && pending && dead
	})
	ms := waitManagerSnap(t, obs, "timeout quarantine decision", 2*time.Second, func(ms managerSnapshot) bool {
		return ms.pub.state == StateDead && ms.pub.deadRecoverable &&
			ms.recoveryPhase == recoveryQuarantined && ms.attempts == 0 &&
			ms.timeoutStreak == 1 && ms.timeoutQuarantine
	})
	_ = ms
	if got := engineHealthUnresponsiveCount(reg, "stub"); got != 1 {
		t.Errorf("EngineHealthUnresponsive = %d, want 1", got)
	}
	if got := crashReasonCount(reg, "stub", "health"); got != 1 {
		t.Errorf("health crashes = %d, want 1", got)
	}
	if got := restartAttemptMetric(reg, "stub"); got != 0 {
		t.Errorf("restart attempts = %d, want 0 (timeout never charges hard budget)", got)
	}
	if got := timeoutFailureCount(reg, "stub", "spawn") + timeoutFailureCount(reg, "stub", "probe"); got != 0 {
		t.Errorf("spawn/probe timeout failures = %d, want 0 for health timeout", got)
	}
	if !s.Alive() || !s.Healthy() {
		t.Error("Alive/Healthy false while timeout quarantine recoverable")
	}
	start := time.Now()
	if _, err := s.EnsureReady(context.Background(), "stub"); !errors.Is(err, ErrEngineDead) {
		t.Fatalf("EnsureReady while quarantined = %v, want ErrEngineDead", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("EnsureReady fast-fail took %s, want <100ms", elapsed)
	}
	logs := logBuf.String()
	for _, want := range []string{
		`"msg":"engine unresponsive"`,
		`"class":"timeout"`,
		`"msg":"engine dead"`,
		`"terminal":false`,
		`"recoverable":true`,
		`"reason":"timeout"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing %q:\n%s", want, logs)
		}
	}

	// Let the recovery probe succeed and return to READY.
	fail.Store(false)
	waitState(t, s, "stub", StateReady, 5*time.Second)
	waitForCond(t, "recovery metrics after probe success", 2*time.Second, func() bool {
		a, f, r, pending, dead := recoveryMetricValues(reg, "stub")
		return a == 1 && f == 0 && r == 1 && !pending && !dead
	})
	if _, err := s.EnsureReady(context.Background(), "stub"); err != nil {
		t.Errorf("EnsureReady after recovery: %v", err)
	}
	if !s.Alive() {
		t.Error("Alive() false after recovery")
	}
	requireNoViolations(t, obs)
}

func TestTimeoutQuarantinePanicStaysRecoverable(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
min_duration = "10ms"`)
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	handler := newPanicLogHandler(
		slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}),
		logMessageWithAttr("engine dead", "reason", "timeout"),
	)
	logger := slog.New(handler)
	// Recovery is enabled with a 10 s probe base while the panic path must
	// re-arm using the 1 s health-timeout base. The old probeTimeoutBackoff
	// call would re-arm at 10 s and fail the 4 s recovery assertion; a small
	// TimeoutBackoffMax used to mask the difference, so keep it large.
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.DisableRecovery = false
		c.RecoveryCooldown = 10 * time.Second
		c.RecoveryCooldownMax = 5 * time.Minute
		c.RecoveryMaxAttempts = 5
		c.TimeoutBackoffMax = 5 * time.Minute
		c.HealthInterval = 5 * time.Millisecond
		c.HealthPingTimeout = 20 * time.Millisecond
		c.HealthFailureThreshold = 2
		c.HealthUnresponsiveGrace = 15 * time.Millisecond
		c.HealthStarvationThreshold = 5 * time.Second
	})
	p := s.plugins["stub"]
	var fail atomic.Bool
	nonStarvedHook(p, &fail)
	bootSupervisor(t, s)
	fail.Store(true)

	waitForCond(t, "timeout quarantine panic contained and re-armed", 3*time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, `"msg":"engine timeout quarantine panic; re-arming recovery timer"`) &&
			strings.Contains(logs, `"backoff_ms":1000`)
	})
	if !handler.panicked() {
		t.Fatal("timeout quarantine log panic was not injected")
	}
	if !p.isDeadRecoverable() {
		t.Fatal("panic in timeout quarantine made the engine non-recoverable")
	}
	if st, _ := s.State("stub"); st != StateDead {
		t.Fatalf("state = %s, want DEAD recoverable", st)
	}
	if strings.Contains(logBuf.String(), `"terminal":true`) {
		t.Fatalf("panic in timeout quarantine went terminal:\n%s", logBuf.String())
	}
	fail.Store(false)
	waitState(t, s, "stub", StateReady, 4*time.Second)
	if !s.Alive() {
		t.Error("Alive() false after timeout quarantine panic recovery")
	}
}

func TestTimeoutBackoffSchedule(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	p := newEnginePlugin(Discovered{Name: "x"}, LoadEager, "", Config{
		Logger:              slog.New(slog.DiscardHandler),
		TimeoutBackoffMax:   5 * time.Minute,
		RecoveryCooldown:    10 * time.Second,
		RecoveryCooldownMax: 5 * time.Minute,
	}, &wg)
	healthWants := map[int]time.Duration{
		1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second,
		4: 8 * time.Second, 5: 16 * time.Second, 9: 256 * time.Second,
		10: 5 * time.Minute, 100: 5 * time.Minute,
	}
	for streak, want := range healthWants {
		if got := p.healthTimeoutBackoff(streak); got != want {
			t.Errorf("healthTimeoutBackoff(%d) = %v, want %v", streak, got, want)
		}
	}
	if got := p.healthTimeoutBackoff(0); got != time.Second {
		t.Errorf("healthTimeoutBackoff(0) = %v, want 1s", got)
	}
	probeWants := map[int]time.Duration{
		1: 10 * time.Second, 2: 20 * time.Second, 3: 40 * time.Second,
		5: 160 * time.Second, 6: 5 * time.Minute, 50: 5 * time.Minute,
	}
	for streak, want := range probeWants {
		if got := p.probeTimeoutBackoff(streak); got != want {
			t.Errorf("probeTimeoutBackoff(%d) = %v, want %v", streak, got, want)
		}
	}

	// DisableRecovery floors the probe base at 1s; the cap is max(base, max).
	pDisabled := newEnginePlugin(Discovered{Name: "y"}, LoadEager, "", Config{
		Logger:            slog.New(slog.DiscardHandler),
		DisableRecovery:   true,
		TimeoutBackoffMax: 5 * time.Minute,
	}, &wg)
	if got := pDisabled.probeTimeoutBackoff(1); got != time.Second {
		t.Errorf("disabled probeTimeoutBackoff(1) = %v, want 1s", got)
	}
	if got := pDisabled.probeTimeoutBackoff(3); got != 4*time.Second {
		t.Errorf("disabled probeTimeoutBackoff(3) = %v, want 4s", got)
	}

	// Small cap clamps both schedules immediately.
	pSmall := newEnginePlugin(Discovered{Name: "z"}, LoadEager, "", Config{
		Logger:            slog.New(slog.DiscardHandler),
		TimeoutBackoffMax: 200 * time.Millisecond,
		RecoveryCooldown:  50 * time.Millisecond,
	}, &wg)
	if got := pSmall.healthTimeoutBackoff(1); got != 200*time.Millisecond {
		t.Errorf("small healthTimeoutBackoff(1) = %v, want 200ms", got)
	}
	if got := pSmall.probeTimeoutBackoff(2); got != 100*time.Millisecond {
		t.Errorf("small probeTimeoutBackoff(2) = %v, want 100ms", got)
	}
	if got := pSmall.probeTimeoutBackoff(5); got != 200*time.Millisecond {
		t.Errorf("small probeTimeoutBackoff(5) = %v, want 200ms cap", got)
	}
}

func TestTimeoutNeverExhaustsAttempts(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
min_duration = "10ms"`)
	reg := metrics.New()
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.HealthInterval = 4 * time.Millisecond
		c.HealthPingTimeout = 20 * time.Millisecond
		c.HealthFailureThreshold = 2
		c.HealthUnresponsiveGrace = 10 * time.Millisecond
		c.HealthStarvationThreshold = 5 * time.Second
		c.TimeoutBackoffMax = 30 * time.Millisecond
		c.RecoveryCooldown = 20 * time.Millisecond
		c.RecoveryCooldownMax = 60 * time.Millisecond
		// Deliberately tiny hard recovery budget: timeout failures must not
		// consume it or go terminal.
		c.RecoveryMaxAttempts = 1
		c.Backoff = fastBackoff()
		c.StableResetAfter = 500 * time.Millisecond
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	var fail atomic.Bool
	fail.Store(true)
	nonStarvedHook(p, &fail)
	bootSupervisor(t, s)

	waitForCond(t, "more than 5 timeout episodes without terminal", 8*time.Second, func() bool {
		a, _, r, _, _ := recoveryMetricValues(reg, "stub")
		ms, ok := obs.get()
		return r >= 6 && a >= 6 && ok && ms.timeoutStreak >= 6 && ms.attempts == 0
	})
	// Never terminal: state is either READY (in episode) or DEAD recoverable.
	st, _ := s.State("stub")
	if st == StateExcluded || st == StateDead && !p.isDeadRecoverable() {
		t.Fatalf("state = %s recoverable=%v after repeated timeouts, want READY/DEAD recoverable", st, p.isDeadRecoverable())
	}
	if got := restartAttemptMetric(reg, "stub"); got != 0 {
		t.Errorf("restart attempts = %d, want 0", got)
	}
	if got := timeoutFailureCount(reg, "stub", "spawn") + timeoutFailureCount(reg, "stub", "probe"); got != 0 {
		t.Errorf("spawn/probe timeout failures = %d, want 0 (health timeouts only)", got)
	}

	// Stop failing so the engine stays READY; the stable window resets the
	// timeoutStreak without a restart.
	fail.Store(false)
	waitManagerSnap(t, obs, "stable window resets timeoutStreak", 3*time.Second, func(ms managerSnapshot) bool {
		return ms.pub.state == StateReady && ms.timeoutStreak == 0 &&
			ms.attempts == 0 && ms.recoveryAttempts == 0 && !ms.timeoutQuarantine
	})
	requireNoViolations(t, obs)
}

func TestHealthHardErrorStillCrashes(t *testing.T) {
	cases := []struct {
		name  string
		probe func(context.Context, time.Duration) healthProbeResult
	}{
		{
			name: "rpc internal error",
			probe: func(context.Context, time.Duration) healthProbeResult {
				return healthProbeResult{err: status.Error(codes.Internal, "boom")}
			},
		},
		{
			name: "not serving response",
			probe: func(context.Context, time.Duration) healthProbeResult {
				return healthProbeResult{status: int32(2)} // NOT_SERVING
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := stubDir(t)
			cfgPath := writeStubConfig(t, `mode = "silence"
min_duration = "10ms"`)
			reg := metrics.New()
			logBuf := &recLogBuffer{}
			logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
				{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
			}, func(c *Config) {
				c.Logger = logger
				c.Metrics = reg
				c.HealthInterval = 5 * time.Millisecond
				c.HealthPingTimeout = 20 * time.Millisecond
				c.HealthFailureThreshold = 100
				c.HealthUnresponsiveGrace = time.Hour
				c.HealthStarvationThreshold = 5 * time.Second
				c.TimeoutBackoffMax = 100 * time.Millisecond
				c.Backoff = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
			})
			p := s.plugins["stub"]
			p.healthJitterHook = func(time.Duration) time.Duration { return 0 }
			p.healthTimerHook = func(_ time.Duration, stop, pingDone <-chan struct{}) (bool, time.Duration) {
				select {
				case <-stop:
					return false, 0
				case <-pingDone:
					return false, 0
				case <-time.After(time.Millisecond):
				}
				return true, 0
			}
			var armed atomic.Bool
			p.healthProbeHook = func(ctx context.Context, timeout time.Duration) healthProbeResult {
				if !armed.Load() {
					return healthProbeResult{status: healthStatusServing}
				}
				return tc.probe(ctx, timeout)
			}
			bootSupervisor(t, s)
			armed.Store(true)

			waitForCond(t, "hard health failure exhausts fast budget to terminal DEAD", 5*time.Second, func() bool {
				st, _ := s.State("stub")
				return st == StateDead && !p.isDeadRecoverable() && !s.Healthy()
			})
			if got := crashReasonCount(reg, "stub", "health"); got != 3 {
				t.Errorf("health crashes = %d, want 3 (initial + 2 respawn crashes)", got)
			}
			if got := restartAttemptMetric(reg, "stub"); got != 2 {
				t.Errorf("restart attempts = %d, want 2", got)
			}
			if got := engineHealthUnresponsiveCount(reg, "stub"); got != 0 {
				t.Errorf("EngineHealthUnresponsive = %d, want 0 (hard errors)", got)
			}
			if got := timeoutFailureCount(reg, "stub", "spawn"); got != 0 {
				t.Errorf("spawn timeout failures = %d, want 0 (hard errors)", got)
			}
			logs := logBuf.String()
			if !strings.Contains(logs, `"terminal":true`) || !strings.Contains(logs, `"reason":"disabled"`) {
				t.Errorf("terminal disabled DEAD log missing:\n%s", logs)
			}
		})
	}
}

func TestHealthProcessExitDetectedDespiteStarvedTiming(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
min_duration = "10ms"`)
	reg := metrics.New()
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.HealthInterval = 10 * time.Millisecond
		c.HealthPingTimeout = 80 * time.Millisecond
		c.HealthStarvationThreshold = 250 * time.Millisecond
		c.Backoff = []time.Duration{10 * time.Millisecond}
	})
	p := s.plugins["stub"]
	p.healthJitterHook = func(time.Duration) time.Duration { return 0 }
	p.healthTimerHook = func(_ time.Duration, stop, pingDone <-chan struct{}) (bool, time.Duration) {
		select {
		case <-stop:
			return false, 0
		case <-pingDone:
			return false, 0
		case <-time.After(2 * time.Millisecond):
		}
		// Inject a large scheduling delay on every probe: hard exit detection
		// must still win over starvation attribution.
		return true, time.Second
	}
	bootSupervisor(t, s)
	pid := int(p.pid.Load())
	if pid <= 0 {
		waitForCond(t, "stub pid published", time.Second, func() bool {
			pid = int(p.pid.Load())
			return pid > 0
		})
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL stub pid %d: %v", pid, err)
	}
	waitForCond(t, "process exit classified as reason=exit despite starved timing", 5*time.Second, func() bool {
		return crashReasonCount(reg, "stub", "exit") >= 1
	})
	if got := crashReasonCount(reg, "stub", "health"); got != 0 {
		t.Errorf("health crashes = %d, want 0 for process exit", got)
	}
	if got := engineHealthUnresponsiveCount(reg, "stub"); got != 0 {
		t.Errorf("EngineHealthUnresponsive = %d, want 0 for process exit", got)
	}
	waitState(t, s, "stub", StateReady, 5*time.Second)
	waitProcGone(t, pid, 2*time.Second)
}

func TestInitialSpawnTimeoutQuarantinesNotExcluded(t *testing.T) {
	dir := fakeEngineDir(t, "lazy")
	cfgPath := filepath.Join(t.TempDir(), "fake.toml")
	writeFakeConfigFile(t, cfgPath, hangFakeConfig())
	reg := metrics.New()
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "lazy", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.HandshakeTimeout = 150 * time.Millisecond
		c.KillTimeout = 200 * time.Millisecond
		c.RecoveryCooldown = 150 * time.Millisecond
		c.RecoveryCooldownMax = 300 * time.Millisecond
		c.TimeoutBackoffMax = 300 * time.Millisecond
		c.RecoveryMaxAttempts = 2
		c.HealthInterval = 20 * time.Millisecond
	})
	bootSupervisor(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := s.EnsureReady(ctx, "lazy")
	if !errors.Is(err, ErrEngineDead) {
		t.Fatalf("EnsureReady initial spawn timeout = %v, want ErrEngineDead", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("EnsureReady timeout path took %s, want bounded", elapsed)
	}
	if st, _ := s.State("lazy"); st != StateDead {
		t.Fatalf("state = %s, want DEAD recoverable", st)
	}
	if !s.plugins["lazy"].isDeadRecoverable() {
		t.Fatal("timeout-quarantined engine not recoverable")
	}
	if exclusions := reg.Snapshot().EngineExclusions; exclusions != 0 {
		t.Errorf("EngineExclusions = %d, want 0 for timeout quarantine", exclusions)
	}
	if got := timeoutFailureCount(reg, "lazy", "spawn"); got != 1 {
		t.Errorf("EngineTimeoutFailures{lazy,spawn} = %d, want 1", got)
	}
	if pending, ok := enginePendingMetric(reg.Snapshot().EngineRecoveryPending, "lazy"); !ok || !pending {
		t.Errorf("recovery pending = %v (ok=%v), want true", pending, ok)
	}
	if _, err := s.EnsureReady(ctx, "lazy"); !errors.Is(err, ErrEngineDead) {
		t.Errorf("second EnsureReady fast-fail = %v, want ErrEngineDead", err)
	}
	// Release the handshake delay; the recovery probe brings the engine up.
	writeFakeConfigFile(t, cfgPath, normalFakeConfig())
	waitState(t, s, "lazy", StateReady, 5*time.Second)
	waitForCond(t, "spawn timeout recovered", 3*time.Second, func() bool {
		_, _, r, pending, dead := recoveryMetricValues(reg, "lazy")
		return r == 1 && !pending && !dead
	})
	if _, err := s.EnsureReady(ctx, "lazy"); err != nil {
		t.Errorf("EnsureReady after recovery: %v", err)
	}
}

func TestBootAllEnginesHandshakeTimeoutStartsQuarantined(t *testing.T) {
	dir := fakeEngineDir(t, "slow1", "slow2")
	cfg1 := filepath.Join(t.TempDir(), "slow1.toml")
	cfg2 := filepath.Join(t.TempDir(), "slow2.toml")
	writeFakeConfigFile(t, cfg1, hangFakeConfig())
	writeFakeConfigFile(t, cfg2, hangFakeConfig())
	reg := metrics.New()
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "slow1", Load: LoadEager, ConfigPath: cfg1},
		{Name: "slow2", Load: LoadEager, ConfigPath: cfg2},
	}, func(c *Config) {
		c.Metrics = reg
		c.HandshakeTimeout = 150 * time.Millisecond
		c.KillTimeout = 200 * time.Millisecond
		c.RecoveryCooldown = 150 * time.Millisecond
		c.RecoveryCooldownMax = 300 * time.Millisecond
		c.TimeoutBackoffMax = 300 * time.Millisecond
		c.RecoveryMaxAttempts = 2
		c.HealthInterval = 20 * time.Millisecond
	})
	start := time.Now()
	if err := s.Boot(context.Background()); err != nil {
		t.Fatalf("warn-mode Boot with all handshake timeouts = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Boot took %s, want ~one HandshakeTimeout", elapsed)
	}
	for _, name := range []string{"slow1", "slow2"} {
		st, _ := s.State(name)
		if st != StateDead {
			t.Errorf("engine %s state = %s, want DEAD recoverable", name, st)
		}
		if !s.plugins[name].isDeadRecoverable() {
			t.Errorf("engine %s not recoverable after boot timeout", name)
		}
		if got := timeoutFailureCount(reg, name, "spawn"); got != 1 {
			t.Errorf("engine %s spawn timeout failures = %d, want 1", name, got)
		}
		if pending, ok := enginePendingMetric(reg.Snapshot().EngineRecoveryPending, name); !ok || !pending {
			t.Errorf("engine %s recovery pending = %v (ok=%v), want true", name, pending, ok)
		}
	}
	if reg.Snapshot().EngineExclusions != 0 {
		t.Errorf("EngineExclusions = %d, want 0", reg.Snapshot().EngineExclusions)
	}
	// Release the handshake delays; recovery probes bring both engines READY.
	writeFakeConfigFile(t, cfg1, normalFakeConfig())
	writeFakeConfigFile(t, cfg2, normalFakeConfig())
	for _, name := range []string{"slow1", "slow2"} {
		waitState(t, s, name, StateReady, 6*time.Second)
	}
	if !s.Alive() || !s.Healthy() {
		t.Error("Alive/Healthy false after boot-time quarantines recovered")
	}

	// Strict mode stays fatal on a handshake timeout.
	dirStrict := fakeEngineDir(t, "slowstrikt") // distinct name avoids stale fixtures
	cfgStrict := filepath.Join(t.TempDir(), "strict.toml")
	writeFakeConfigFile(t, cfgStrict, hangFakeConfig())
	strictCfg := Config{
		Logger:           testLogger(t),
		RuntimeBase:      shortRuntimeBase(t),
		HandshakeTimeout: 150 * time.Millisecond,
		KillTimeout:      200 * time.Millisecond,
		HealthInterval:   20 * time.Millisecond,
		Backoff:          fastBackoff(),
	}
	ss, err := New(strictCfg, dirStrict, []EngineSpec{
		{Name: "slowstrikt", Load: LoadEager, ConfigPath: cfgStrict, Validate: ValidatePolicyStrict},
	})
	if err != nil {
		t.Fatalf("New strict: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = ss.Shutdown(ctx)
	})
	err = ss.Boot(context.Background())
	if err == nil {
		t.Fatal("strict-mode Boot with handshake timeout = nil, want error")
	}
	if !strings.Contains(err.Error(), "validate=strict") {
		t.Errorf("strict Boot error = %v, want validate=strict", err)
	}
}

func TestRespawnHandshakeTimeoutQuarantinesWithoutCharge(t *testing.T) {
	dir := fakeEngineDir(t, "fake")
	cfgPath := filepath.Join(t.TempDir(), "fake.toml")
	writeFakeConfigFile(t, cfgPath, normalFakeConfig())
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "fake", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.HandshakeTimeout = 150 * time.Millisecond
		c.KillTimeout = 200 * time.Millisecond
		c.Backoff = []time.Duration{300 * time.Millisecond}
		c.RecoveryCooldown = 150 * time.Millisecond
		c.RecoveryCooldownMax = 250 * time.Millisecond
		c.TimeoutBackoffMax = 250 * time.Millisecond
		c.RecoveryMaxAttempts = 2
		c.HealthInterval = 20 * time.Millisecond
	})
	p := s.plugins["fake"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)
	waitReadyClient(t, s, "fake", 5*time.Second)

	if err := s.RestartOnWedge("fake"); err != nil {
		t.Fatalf("RestartOnWedge: %v", err)
	}
	// Make the upcoming respawn handshake hang before the backoff expires.
	writeFakeConfigFile(t, cfgPath, hangFakeConfig())
	waitForCond(t, "respawn handshake timeout quarantines engine", 5*time.Second, func() bool {
		st, _ := s.State("fake")
		_, _, _, pending, dead := recoveryMetricValues(reg, "fake")
		return st == StateDead && pending && dead
	})
	ms := waitManagerSnap(t, obs, "respawn timeout accounting", 2*time.Second, func(ms managerSnapshot) bool {
		return ms.pub.state == StateDead && ms.pub.deadRecoverable &&
			ms.recoveryPhase == recoveryQuarantined && ms.attempts == 1 && ms.timeoutStreak == 1
	})
	_ = ms
	if got := restartAttemptMetric(reg, "fake"); got != 1 {
		t.Errorf("restart attempts = %d, want 1 (hard crash only)", got)
	}
	if got := timeoutFailureCount(reg, "fake", "spawn"); got != 1 {
		t.Errorf("EngineTimeoutFailures{fake,spawn} = %d, want 1", got)
	}
	if got := crashReasonCount(reg, "fake", "wedge"); got != 1 {
		t.Errorf("wedge crashes = %d, want 1", got)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, `"msg":"engine respawn timed out; quarantining"`) ||
		!strings.Contains(logs, `"timeout_streak":1`) {
		t.Errorf("missing respawn timeout log:\n%s", logs)
	}
	if strings.Contains(logs, `"terminal":true`) {
		t.Errorf("respawn timeout went terminal:\n%s", logs)
	}
	// Release: recovery probe reaches READY and stays there.
	writeFakeConfigFile(t, cfgPath, normalFakeConfig())
	waitState(t, s, "fake", StateReady, 6*time.Second)
	waitForCond(t, "recovery after respawn timeout", 3*time.Second, func() bool {
		_, _, r, pending, dead := recoveryMetricValues(reg, "fake")
		return r == 1 && !pending && !dead
	})
	if got := restartsOKMetric(reg, "fake"); got != 0 {
		t.Errorf("restarts_ok = %d, want 0 (timeout path does not count a respawn)", got)
	}
	requireNoViolations(t, obs)
}

func TestRecoveryProbeTimeoutRefundsBudget(t *testing.T) {
	dir := fakeEngineDir(t, "fake")
	cfgPath := filepath.Join(t.TempDir(), "fake.toml")
	writeFakeConfigFile(t, cfgPath, normalFakeConfig())
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "fake", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.HandshakeTimeout = 120 * time.Millisecond
		c.KillTimeout = 200 * time.Millisecond
		c.Backoff = []time.Duration{} // hard crash goes straight to recoverable DEAD
		c.RecoveryCooldown = 50 * time.Millisecond
		c.RecoveryCooldownMax = 200 * time.Millisecond
		c.TimeoutBackoffMax = 500 * time.Millisecond
		c.RecoveryMaxAttempts = 1
		c.HealthInterval = 20 * time.Millisecond
	})
	p := s.plugins["fake"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)
	waitReadyClient(t, s, "fake", 5*time.Second)
	if err := s.RestartOnWedge("fake"); err != nil {
		t.Fatalf("RestartOnWedge: %v", err)
	}
	// Block every recovery probe's handshake before the first probe fires.
	writeFakeConfigFile(t, cfgPath, hangFakeConfig())
	waitForCond(t, "multiple probe timeout re-quarantines", 8*time.Second, func() bool {
		return timeoutFailureCount(reg, "fake", "probe") >= 4
	})
	st, _ := s.State("fake")
	if st != StateDead {
		t.Errorf("state = %s, want DEAD (quarantined/probing)", st)
	}
	if !p.isDeadRecoverable() {
		t.Fatal("probe timeouts made the timeout quarantine non-recoverable/terminal")
	}
	if pending, ok := enginePendingMetric(reg.Snapshot().EngineRecoveryPending, "fake"); !ok || !pending {
		t.Errorf("recovery pending = %v (ok=%v), want true", pending, ok)
	}
	// The refunded probe charge must leave recoveryAttempts at 0 despite the
	// RecoveryMaxAttempts=1 budget.
	waitManagerSnap(t, obs, "recoveryAttempts refunded after probe timeout", 2*time.Second, func(ms managerSnapshot) bool {
		return ms.pub.state == StateDead && ms.pub.deadRecoverable &&
			ms.recoveryPhase == recoveryQuarantined &&
			ms.recoveryAttempts == 0 && ms.timeoutStreak >= 4 && ms.attempts == 0
	})
	if got := timeoutFailureCount(reg, "fake", "probe"); got < 4 {
		t.Errorf("EngineTimeoutFailures{fake,probe} = %d, want >=4", got)
	}
	logs := logBuf.String()
	for _, want := range []string{
		`"msg":"engine recovery probe timed out; re-quarantining"`,
		`"budget_charged":false`,
		`"backoff_ms":50`,
		`"backoff_ms":100`,
		`"backoff_ms":200`,
		`"backoff_ms":400`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, `"terminal":true`) || strings.Contains(logs, `"reason":"max_recovery_attempts"`) {
		t.Errorf("probe timeout reached terminal DEAD:\n%s", logs)
	}
	// Release: the probe recovers READY.
	writeFakeConfigFile(t, cfgPath, normalFakeConfig())
	waitState(t, s, "fake", StateReady, 6*time.Second)
	waitForCond(t, "recovery ok after probe timeouts", 3*time.Second, func() bool {
		_, _, r, pending, dead := recoveryMetricValues(reg, "fake")
		return r >= 1 && !pending && !dead
	})
	requireNoViolations(t, obs)
}

func TestRecoveryNonTimeoutProbeFailureStillTerminal(t *testing.T) {
	dir := fakeEngineDir(t, "fake")
	cfgPath := filepath.Join(t.TempDir(), "fake.toml")
	writeFakeConfigFile(t, cfgPath, normalFakeConfig())
	reg := metrics.New()
	logBuf := &recLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "fake", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.HandshakeTimeout = time.Second
		c.KillTimeout = 200 * time.Millisecond
		c.Backoff = []time.Duration{}
		c.RecoveryCooldown = 50 * time.Millisecond
		c.RecoveryCooldownMax = 100 * time.Millisecond
		c.RecoveryMaxAttempts = 1
		c.HealthInterval = 20 * time.Millisecond
	})
	bootSupervisor(t, s)
	waitReadyClient(t, s, "fake", 5*time.Second)
	if err := s.RestartOnWedge("fake"); err != nil {
		t.Fatalf("RestartOnWedge: %v", err)
	}
	bad := normalFakeConfig()
	bad.Mode = fakeengine.ModeValidateFail
	writeFakeConfigFile(t, cfgPath, bad)
	waitForCond(t, "non-timeout probe failure goes terminal", 5*time.Second, func() bool {
		st, _ := s.State("fake")
		return st == StateDead && !s.plugins["fake"].isDeadRecoverable() && !s.Healthy()
	})
	if a, f, _, pending, dead := recoveryMetricValues(reg, "fake"); a != 1 || f != 1 || pending || !dead {
		t.Errorf("recovery metrics = %d/%d pending=%v dead=%v, want 1/1 false/true", a, f, pending, dead)
	}
	if got := timeoutFailureCount(reg, "fake", "probe"); got != 0 {
		t.Errorf("timeout failures = %d, want 0 for non-timeout failure", got)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, `"terminal":true`) || !strings.Contains(logs, `"reason":"max_recovery_attempts"`) {
		t.Errorf("missing terminal max_recovery_attempts log:\n%s", logs)
	}
}

// TestSupervisorAlive checks Supervisor.Alive liveness semantics.
func TestSupervisorAlive(t *testing.T) {
	t.Parallel()
	var nilSup *Supervisor
	if nilSup.Alive() {
		t.Error("nil supervisor Alive() = true")
	}
	s := &Supervisor{plugins: map[string]*enginePlugin{}}
	if !s.Alive() {
		t.Error("open supervisor Alive() = false")
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.Alive() {
		t.Error("closed supervisor Alive() = true")
	}

	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	live := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, nil)
	bootSupervisor(t, live)
	if !live.Alive() {
		t.Fatal("running supervisor Alive() = false")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := live.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if live.Alive() {
		t.Error("Alive() = true after Shutdown")
	}
}

func TestReloadEagerHandshakeTimeoutQuarantinesAndRecovers(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	reg := metrics.New()
	s := newReconcileSupervisor(t, dir, []EngineSpec{
		{Name: "anchor", Load: LoadLazy},
	}, func(c *Config) {
		c.Metrics = reg
		c.HandshakeTimeout = 150 * time.Millisecond
		c.KillTimeout = 200 * time.Millisecond
		c.DisableRecovery = false
		c.RecoveryCooldown = 300 * time.Millisecond
		c.RecoveryCooldownMax = 600 * time.Millisecond
		c.RecoveryMaxAttempts = 5
		c.TimeoutBackoffMax = 600 * time.Millisecond
		c.HealthInterval = 20 * time.Millisecond
	})
	fastNormal := fakeengine.Config{
		Mode:            fakeengine.ModeNormal,
		MinDuration:     "1ms",
		DurationPerChar: "0s",
	}
	hang := fastNormal
	hang.HandshakeHang = true
	d := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeWarn, hang)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), d})
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(prep.Excluded()) != 0 {
		t.Fatalf("Excluded = %v, want none", prep.Excluded())
	}
	if len(prep.Warnings()) != 1 || !strings.Contains(prep.Warnings()[0].Message, "timeout-class") {
		t.Fatalf("Warnings = %+v, want one timeout-class warning", prep.Warnings())
	}
	p := prep.staged["alpha"]
	if p == nil || p.marker {
		t.Fatalf("staged alpha = %+v, want live generation (not EXCLUDED marker)", p)
	}
	if st := p.getState(); st != StateDead || !p.isDeadRecoverable() || !p.isTimeoutQuarantined() {
		t.Fatalf("staged alpha state=%s recoverable=%v timeoutQ=%v, want DEAD timeout quarantine",
			st, p.isDeadRecoverable(), p.isTimeoutQuarantined())
	}
	if got := timeoutFailureCount(reg, "alpha", "spawn"); got != 1 {
		t.Errorf("EngineTimeoutFailures{alpha,spawn} = %d, want 1", got)
	}

	retired := s.Commit(prep)
	if retired.Len() != 0 {
		t.Fatalf("timeout add retired %v", retired.Names())
	}
	if s.IsExcluded("alpha") || s.DirectorySnapshot().IsExcluded("alpha") {
		t.Fatal("alpha marked EXCLUDED after reload timeout quarantine")
	}
	if st, _ := s.State("alpha"); st != StateDead {
		t.Fatalf("alpha state = %s, want DEAD recoverable", st)
	}
	if _, err := s.EnsureReady(ctx, "alpha"); !errors.Is(err, ErrEngineDead) ||
		errors.Is(err, ErrEngineExcluded) || !errors.Is(err, errTimeoutCause) {
		t.Fatalf("EnsureReady(alpha) = %v, want ErrEngineDead/timeout-class (not EXCLUDED)", err)
	}

	// Release the hang at the generation's staged config path: the armed
	// recovery timer must still fire and bring the committed engine READY.
	writeFakeConfigFile(t, p.configPath, fastNormal)
	waitState(t, s, "alpha", StateReady, 5*time.Second)
	if s.IsExcluded("alpha") {
		t.Fatal("alpha became EXCLUDED during timeout quarantine recovery")
	}
	client, err := s.EnsureReady(ctx, "alpha")
	if err != nil || client == nil {
		t.Fatalf("EnsureReady after reload timeout recovery = %v, %v", client, err)
	}
}

func TestBootUsableTransientRequiresReachedReady(t *testing.T) {
	p := &enginePlugin{}
	s := &Supervisor{}
	plugins := []*enginePlugin{p}

	withState := func(st State, recoverable bool) {
		p.mu.Lock()
		p.state = st
		p.deadRecoverable = recoverable
		p.mu.Unlock()
	}

	// A never-ready transient engine must keep Boot fatal.
	for _, st := range []State{StateCrashed, StateRestarting, StateHandshaking, StateDiscovered} {
		withState(st, false)
		if s.bootUsable(plugins, []bool{false}) {
			t.Errorf("bootUsable(%s, never reached READY) = true, want false", st)
		}
		// An engine that reached READY during Boot and is restarting after a
		// warmup crash counts as usable.
		if !s.bootUsable(plugins, []bool{true}) {
			t.Errorf("bootUsable(%s, reached READY) = false, want true", st)
		}
	}

	withState(StateExcluded, false)
	if s.bootUsable(plugins, []bool{true}) {
		t.Error("bootUsable(EXCLUDED) = true, want false")
	}
	withState(StateDead, false)
	if s.bootUsable(plugins, []bool{true}) {
		t.Error("bootUsable(terminal DEAD) = true, want false")
	}
	withState(StateDead, true)
	if !s.bootUsable(plugins, []bool{false}) {
		t.Error("bootUsable(recoverable DEAD) = false, want true")
	}
	withState(StateRegistered, false)
	p.load = LoadEager
	if s.bootUsable(plugins, []bool{false}) {
		t.Error("bootUsable(eager REGISTERED) = true, want false")
	}
	p.load = LoadLazy
	if !s.bootUsable(plugins, []bool{false}) {
		t.Error("bootUsable(lazy REGISTERED) = false, want true")
	}
	withState(StateReady, false)
	if !s.bootUsable(plugins, []bool{false}) {
		t.Error("bootUsable(READY) = false, want true")
	}
}
