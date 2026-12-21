package enginehost

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/metrics"
)

// panicLogRule decides whether a log record should trigger a one-shot panic.
type panicLogRule func(slog.Record) bool

type panicLogState struct {
	mu    sync.Mutex
	fired bool
	rule  panicLogRule
}

// panicLogHandler wraps a slog.Handler and panics once when rule matches. It
// injects deterministic panics at real log sites without production hooks.
type panicLogHandler struct {
	next  slog.Handler
	state *panicLogState
}

func newPanicLogHandler(next slog.Handler, rule panicLogRule) *panicLogHandler {
	return &panicLogHandler{next: next, state: &panicLogState{rule: rule}}
}

func (h *panicLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *panicLogHandler) Handle(ctx context.Context, r slog.Record) error {
	h.state.mu.Lock()
	if !h.state.fired && h.state.rule(r) {
		h.state.fired = true
		h.state.mu.Unlock()
		panic("injected log panic")
	}
	h.state.mu.Unlock()
	return h.next.Handle(ctx, r)
}

// panicked reports whether the one-shot panic was injected.
func (h *panicLogHandler) panicked() bool {
	h.state.mu.Lock()
	defer h.state.mu.Unlock()
	return h.state.fired
}

func (h *panicLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &panicLogHandler{next: h.next.WithAttrs(attrs), state: h.state}
}

func (h *panicLogHandler) WithGroup(name string) slog.Handler {
	return &panicLogHandler{next: h.next.WithGroup(name), state: h.state}
}

func stateTransitionTo(to string) panicLogRule {
	return logMessageWithAttr("state transition", "to", to)
}

func logMessageWithAttr(msg, key, val string) panicLogRule {
	return func(r slog.Record) bool {
		if r.Message != msg {
			return false
		}
		match := false
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == key && a.Value.String() == val {
				match = true
				return false
			}
			return true
		})
		return match
	}
}

func logMessage(msg string) panicLogRule {
	return func(r slog.Record) bool { return r.Message == msg }
}

func newCrashFencingSupervisor(t *testing.T, logger *slog.Logger, reg *metrics.Registry, mutate func(*Config)) (*Supervisor, *enginePlugin, *managerObserver) {
	t.Helper()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		if mutate != nil {
			mutate(c)
		}
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	return s, p, obs
}

// M4 §6.1 (R3): a self-crash recorded for generation N must be dropped when
// the manager is already live in generation N+1, and accepted only when its
// generation tag matches the current live epoch.
func TestSelfCrashGenerationFence(t *testing.T) {
	reg := metrics.New()
	var wg sync.WaitGroup
	p := newEnginePlugin(Discovered{Name: "x"}, LoadLazy, "", Config{
		Logger:              slog.New(slog.DiscardHandler),
		Metrics:             reg,
		RecoveryCooldown:    time.Hour,
		RecoveryCooldownMax: time.Hour,
		RecoveryMaxAttempts: 5,
		StableResetAfter:    time.Hour,
		HealthPingTimeout:   time.Second,
		ShutdownRPCTimeout:  time.Second,
	}, &wg)
	ep := &genEpoch{id: 2, crashCh: make(chan crashEvent, 1)}
	p.nextGen = 2
	p.epoch = ep
	p.mu.Lock()
	p.gen = 2
	p.state = StateReady
	p.liveEpoch = ep
	p.mu.Unlock()

	// A crash forwarded from generation 1 must not touch generation 2.
	p.pendingSelfCrash = &crashEvent{gen: 1, cause: errCrashWedge}
	if !p.processPendingSelfCrash(context.Background()) {
		t.Fatal("pending self crash was not drained")
	}
	if p.pendingSelfCrash != nil {
		t.Fatal("pending self crash was not cleared after drain")
	}
	if p.getState() != StateReady || p.epoch != ep {
		t.Fatalf("stale self crash changed live generation: state=%v epoch=%p want READY/%p",
			p.getState(), p.epoch, ep)
	}
	if totalCrashCount(reg) != 0 {
		t.Fatalf("stale self crash was charged: crashes=%d want 0", totalCrashCount(reg))
	}

	// A crash tagged with the current generation is accepted and charged once.
	p.pendingSelfCrash = &crashEvent{gen: 2, cause: errCrashWedge}
	if !p.processPendingSelfCrash(context.Background()) {
		t.Fatal("matching pending self crash was not drained")
	}
	if p.getState() != StateDead {
		t.Fatalf("state=%v after matching self crash, want DEAD (no backoff budget)", p.getState())
	}
	if totalCrashCount(reg) != 1 || crashReasonCount(reg, "x", "wedge") != 1 {
		t.Fatalf("matching self crash metrics: total=%d wedge=%d want 1/1",
			totalCrashCount(reg), crashReasonCount(reg, "x", "wedge"))
	}
	p.stopRecoveryTimer()
}

// M4 §6.2 (R4): a panic inside handleCrash right after CRASHED is published
// (state transition log) must resume the crash transition instead of leaving
// a pending self-crash dropped in CRASHED with the child still alive.
func TestCrash_ManagerPanicAtCrashedResumesRestart(t *testing.T) {
	reg := metrics.New()
	var logBuf recLogBuffer
	handler := newPanicLogHandler(
		slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}),
		stateTransitionTo("CRASHED"),
	)
	logger := slog.New(handler)
	s, p, obs := newCrashFencingSupervisor(t, logger, reg, func(c *Config) {
		c.Backoff = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
		c.RecoveryCooldown = time.Hour
		c.RecoveryCooldownMax = time.Hour
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = 5 * time.Second
	})
	_ = p
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "metrics after CRASHED-stage panic resume", 3*time.Second, func() bool {
		return totalCrashCount(reg) == 1 &&
			crashReasonCount(reg, "stub", "wedge") == 1 &&
			restartAttemptMetric(reg, "stub") == 1 &&
			restartsOKMetric(reg, "stub") == 1
	})
	if clientB.gen != clientA.gen+1 {
		t.Fatalf("respawned gen=%d want %d", clientB.gen, clientA.gen+1)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "panic contained") ||
		!strings.Contains(logs, "plugin.manager.handleCrash") {
		t.Fatalf("missing contained-panic log for handleCrash")
	}
	waitManagerSnap(t, obs, "READY after CRASHED panic resume", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateReady && ms.pub.client == clientB &&
				ms.pub.liveEpoch != nil && ms.pub.liveEpoch.id == clientB.gen &&
				ms.healthStop != nil && ms.healthGen == clientB.gen &&
				!ms.stableTimerNil
		})
	requireNoViolations(t, obs)
}

// M4 §6.2 (R4): a panic inside handleCrash right after RESTARTING is published
// resumes the same backoff/respawn without re-charging the crash or attempt.
func TestCrash_ManagerPanicAtRestartingResumesRestart(t *testing.T) {
	reg := metrics.New()
	var logBuf recLogBuffer
	handler := newPanicLogHandler(
		slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}),
		stateTransitionTo("RESTARTING"),
	)
	logger := slog.New(handler)
	s, p, obs := newCrashFencingSupervisor(t, logger, reg, func(c *Config) {
		c.Backoff = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
		c.RecoveryCooldown = time.Hour
		c.RecoveryCooldownMax = time.Hour
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = 5 * time.Second
	})
	_ = p
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "metrics after RESTARTING-stage panic resume", 3*time.Second, func() bool {
		return totalCrashCount(reg) == 1 &&
			crashReasonCount(reg, "stub", "wedge") == 1 &&
			restartAttemptMetric(reg, "stub") == 1 &&
			restartsOKMetric(reg, "stub") == 1
	})
	if clientB.gen != clientA.gen+1 {
		t.Fatalf("respawned gen=%d want %d", clientB.gen, clientA.gen+1)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "panic contained") ||
		!strings.Contains(logs, "plugin.manager.handleCrash") {
		t.Fatalf("missing contained-panic log for handleCrash")
	}
	waitManagerSnap(t, obs, "READY after RESTARTING panic resume", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateReady && ms.pub.client == clientB &&
				ms.healthStop != nil && ms.healthGen == clientB.gen &&
				!ms.stableTimerNil && ms.attempts == 1
		})
	requireNoViolations(t, obs)
}

// M4 §6.2 (R4): a panic at CRASHED with an exhausted restart budget must still
// reach the correct DEAD/quarantine outcome (armed recovery timer) and recover
// afterwards, never wedging in CRASHED.
func TestCrash_ManagerPanicAtCrashedEntersQuarantinedDead(t *testing.T) {
	reg := metrics.New()
	var logBuf recLogBuffer
	handler := newPanicLogHandler(
		slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}),
		stateTransitionTo("CRASHED"),
	)
	logger := slog.New(handler)
	s, p, obs := newCrashFencingSupervisor(t, logger, reg, func(c *Config) {
		c.Backoff = []time.Duration{}
		c.RecoveryCooldown = 120 * time.Millisecond
		c.RecoveryCooldownMax = 2 * time.Second
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = time.Second
	})
	_ = p
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	waitManagerSnap(t, obs, "quarantined DEAD after CRASHED-stage panic", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateDead && ms.pub.deadRecoverable &&
				ms.recoveryPhase == recoveryQuarantined &&
				ms.epochNil && ms.stableTimerNil && ms.healthStop == nil &&
				!ms.recoveryTimerNil && ms.recoveryTimerGen == ms.pub.gen &&
				ms.pid == 0
		})
	if totalCrashCount(reg) != 1 || crashReasonCount(reg, "stub", "wedge") != 1 ||
		restartAttemptMetric(reg, "stub") != 0 {
		t.Fatalf("unexpected crash/restart metrics at quarantine: total=%d wedge=%d attempts=%d",
			totalCrashCount(reg), crashReasonCount(reg, "stub", "wedge"),
			restartAttemptMetric(reg, "stub"))
	}

	// The armed recovery cooldown must still drive a successful probe.
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "recovery metrics after CRASHED-stage panic", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		return att == 1 && fail == 0 && rec == 1 && !pending && !dead
	})
	if clientB.gen != 2 {
		t.Fatalf("recovered gen=%d want 2", clientB.gen)
	}
	if totalCrashCount(reg) != 1 || restartAttemptMetric(reg, "stub") != 0 {
		t.Fatalf("recovery changed crash/restart metrics: total=%d attempts=%d",
			totalCrashCount(reg), restartAttemptMetric(reg, "stub"))
	}
	requireNoViolations(t, obs)
}

// M4 §6.2 / R5: a panic inside the stable-timer handler is contained by the
// manager loop (not escaping the goroutine) and handled through the normal
// crash/restart path; the engine remains functional with a fresh generation.
func TestManagerStableTimerHandlerPanicContained(t *testing.T) {
	reg := metrics.New()
	var logBuf recLogBuffer
	handler := newPanicLogHandler(
		slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}),
		logMessage("engine stable; restart attempt budget reset"),
	)
	logger := slog.New(handler)
	s, p, obs := newCrashFencingSupervisor(t, logger, reg, func(c *Config) {
		c.Backoff = []time.Duration{15 * time.Millisecond, 15 * time.Millisecond}
		c.RecoveryCooldown = time.Hour
		c.RecoveryCooldownMax = time.Hour
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = 40 * time.Millisecond
	})
	_ = p
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	// First respawn reaches READY and arms the stable timer; its handler panics
	// and is contained, then the normal crash path respawns another generation.
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	clientC := waitReadyClientDifferent(t, s, "stub", clientB, 5*time.Second)
	waitForCond(t, "metrics after stable-timer handler panic", 3*time.Second, func() bool {
		return totalCrashCount(reg) == 2 &&
			crashReasonCount(reg, "stub", "wedge") == 1 &&
			crashReasonCount(reg, "stub", "health") == 1 &&
			restartAttemptMetric(reg, "stub") == 2 &&
			restartsOKMetric(reg, "stub") == 2
	})
	if clientB.gen != 2 || clientC.gen != 3 {
		t.Fatalf("generations B=%d C=%d want 2/3", clientB.gen, clientC.gen)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "panic contained") ||
		!strings.Contains(logs, "plugin.manager.handleStableTimerFire") {
		t.Fatalf("stable timer panic was not contained by the manager")
	}
	waitManagerSnap(t, obs, "READY after stable-timer panic restart", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateReady && ms.pub.client == clientC &&
				ms.healthStop != nil && ms.healthGen == clientC.gen &&
				!ms.stableTimerNil && ms.stableTimerGen == clientC.gen
		})
	requireNoViolations(t, obs)
}

// R5: a panic inside the recovery-timer handler is contained by the manager
// loop, re-quarantines the engine with a fresh armed timer, and the next probe
// still recovers. A manager-goroutine observe hook makes the armed timer stale
// (generation mismatch) so the handler's stale-signal log path panics.
func TestManagerRecoveryTimerHandlerPanicContained(t *testing.T) {
	reg := metrics.New()
	var logBuf recLogBuffer
	handler := newPanicLogHandler(
		slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}),
		logMessage("stale recovery timer signal dropped"),
	)
	logger := slog.New(handler)
	s, p, obs := newCrashFencingSupervisor(t, logger, reg, func(c *Config) {
		c.Backoff = []time.Duration{}
		c.RecoveryCooldown = 80 * time.Millisecond
		c.RecoveryCooldownMax = 2 * time.Second
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = time.Second
	})
	baseObserve := p.managerObserveHook
	mutated := false
	p.managerObserveHook = func() {
		baseObserve()
		if mutated {
			return
		}
		ms := captureManagerSnapshot(p)
		if ms.pub.state == StateDead && ms.recoveryPhase == recoveryQuarantined &&
			!ms.recoveryTimerNil && ms.recoveryTimerGen == ms.pub.gen &&
			ms.recoveryAttempts == 0 {
			p.recoveryTimer.gen = ms.recoveryTimerGen + 1000
			mutated = true
		}
	}
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "recovery metrics after recovery-timer panic", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		return att == 1 && fail == 0 && rec == 1 && !pending && !dead
	})
	if clientB.gen != 2 {
		t.Fatalf("recovered gen=%d want 2", clientB.gen)
	}
	if totalCrashCount(reg) != 1 || crashReasonCount(reg, "stub", "wedge") != 1 {
		t.Fatalf("recovery-timer panic changed crash metrics: total=%d wedge=%d",
			totalCrashCount(reg), crashReasonCount(reg, "stub", "wedge"))
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "panic contained") ||
		!strings.Contains(logs, "plugin.manager.handleRecoveryTimerFire") {
		t.Fatal("recovery timer panic was not contained by the manager")
	}
	waitManagerSnap(t, obs, "READY after recovery-timer panic", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateReady && ms.pub.client == clientB &&
				ms.healthStop != nil && ms.healthGen == clientB.gen &&
				ms.recoveryPhase == recoveryNone
		})
	requireNoViolations(t, obs)
}
