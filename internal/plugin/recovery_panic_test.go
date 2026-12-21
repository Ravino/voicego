package enginehost

import (
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/metrics"
)

type probeStageCapture struct {
	mu         sync.Mutex
	pid        int64
	healthDone chan struct{}
	calls      int
}

func (c *probeStageCapture) record(pid int64, healthDone chan struct{}) {
	c.mu.Lock()
	c.calls++
	c.pid = pid
	c.healthDone = healthDone
	c.mu.Unlock()
}

func (c *probeStageCapture) get() (int64, chan struct{}, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pid, c.healthDone, c.calls
}

func newProbePanicSupervisor(t *testing.T, cfgPath string, reg *metrics.Registry, logger *slog.Logger, cooldown, cooldownMax, stable time.Duration) (*Supervisor, *enginePlugin, *managerObserver) {
	t.Helper()
	dir := stubDir(t)
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.Backoff = []time.Duration{}
		c.RecoveryCooldown = cooldown
		c.RecoveryCooldownMax = cooldownMax
		c.RecoveryMaxAttempts = 5
		c.StableResetAfter = stable
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	return s, p, obs
}

func waitChanClosed(t *testing.T, ch chan struct{}, desc string) {
	t.Helper()
	if ch == nil {
		t.Fatalf("%s: nil channel", desc)
	}
	waitForCond(t, desc, 2*time.Second, func() bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	})
}

// M4 §6 test 8: a panic after the recovery probe succeeds but before READY is
// committed (staged hook) cleans up the staged epoch (timer, health watcher,
// child), preserves the previous catalog, counts one recovery failure, and
// re-quarantines with an armed generation-tagged timer; the next probe works.
func TestRecovery_ProbeSuccessPanicBeforeCommit(t *testing.T) {
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, p, obs := newProbePanicSupervisor(t, cfgPath, reg, logger,
		150*time.Millisecond, 2*time.Second, time.Second)

	var armed atomic.Bool
	armed.Store(true)
	var capture probeStageCapture
	p.probeStageHook = func(stage string) {
		if stage != "staged" || !armed.Load() {
			return
		}
		if armed.CompareAndSwap(true, false) {
			capture.record(p.pid.Load(), p.healthDone)
			panic("injected staged probe panic")
		}
	}
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	oldCatalog := snapshotPublished(p).catalog
	if oldCatalog == nil {
		t.Fatal("initial READY has nil catalog")
	}

	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	ms := waitManagerSnap(t, obs, "quarantined after staged panic", 4*time.Second,
		func(ms managerSnapshot) bool {
			att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
			cd := reg.Snapshot().EngineRecoveryCooldown
			return ms.pub.state == StateDead && ms.pub.deadRecoverable &&
				ms.recoveryPhase == recoveryQuarantined &&
				ms.epochNil && ms.pub.liveEpoch == nil && ms.pub.client == nil &&
				ms.stableTimerNil && ms.healthStop == nil && ms.healthDone == nil &&
				ms.healthCrashNil && ms.healthGen == 0 &&
				!ms.recoveryTimerNil && ms.recoveryTimerGen == ms.pub.gen &&
				ms.recoveryAttempts == 1 && ms.attempts == 0 && ms.pid == 0 &&
				att == 1 && fail == 1 && rec == 0 && pending && dead &&
				cd.Count == 2 && cd.Sum == 450*time.Millisecond
		})
	if ms.pub.gen != 2 {
		t.Fatalf("published gen=%d after staged panic, want 2", ms.pub.gen)
	}

	pid, healthDone, calls := capture.get()
	if calls != 1 || pid <= 0 {
		t.Fatalf("staged hook captures: calls=%d pid=%d, want 1 positive pid", calls, pid)
	}
	if healthDone == nil {
		t.Fatal("staged health watcher channel was nil")
	}
	waitProcGone(t, int(pid), 2*time.Second)
	waitChanClosed(t, healthDone, "staged health watcher stopped")
	waitForCond(t, "staged pid cleared", 2*time.Second, func() bool { return p.pid.Load() == 0 })

	if got := snapshotPublished(p).catalog; got != oldCatalog {
		t.Fatalf("staged panic replaced published catalog: %p want %p", got, oldCatalog)
	}
	if pub := snapshotPublished(p); pub.state != StateDead || !pub.deadRecoverable || pub.liveEpoch != nil || pub.client != nil {
		t.Fatalf("published snapshot after staged panic = %+v", pub)
	}
	wedgeCrashes := crashReasonCount(reg, "stub", "wedge")
	if totalCrashCount(reg) != 1 || wedgeCrashes != 1 ||
		restartAttemptMetric(reg, "stub") != 0 || restartsOKMetric(reg, "stub") != 0 {
		t.Fatalf("unexpected crash/restart metrics: total=%d wedge=%d attempts=%d ok=%d",
			totalCrashCount(reg), wedgeCrashes, restartAttemptMetric(reg, "stub"), restartsOKMetric(reg, "stub"))
	}
	if !strings.Contains(logBuf.String(), "engine recovery attempt failed; re-quarantining") {
		t.Fatal("missing re-quarantine log after staged panic")
	}
	requireNoViolations(t, obs)

	// The next probe (hook now disarmed) must succeed.
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "second probe recovered metrics", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		return att == 2 && fail == 1 && rec == 1 && !pending && !dead
	})
	if cd := reg.Snapshot().EngineRecoveryCooldown; cd.Count != 2 || cd.Sum != 450*time.Millisecond {
		t.Fatalf("cooldown after second probe: count=%d sum=%v want 2/450ms", cd.Count, cd.Sum)
	}
	if totalCrashCount(reg) != 1 {
		t.Fatalf("second probe changed crash count: %d want 1", totalCrashCount(reg))
	}
	msB := waitManagerSnap(t, obs, "READY after successful second probe", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateReady && ms.pub.client == clientB &&
				ms.healthStop != nil && ms.healthGen == clientB.gen &&
				!ms.stableTimerNil && ms.stableTimerGen == clientB.gen &&
				ms.recoveryAttempts == 2 && !ms.epochNil
		})
	if msB.pub.liveEpoch == nil || msB.pub.liveEpoch.id != clientB.gen {
		t.Fatal("recovered READY liveEpoch does not match client generation")
	}
	requireNoViolations(t, obs)
}

// M4 §6 test 9: a panic after commitReady (committed hook) forwards to the
// crash path: the just-committed generation is counted as one crash, its child
// and watcher are torn down, and recovery returns to quarantined DEAD with the
// recovery counters preserved (recovery succeeded once, failure not counted).
func TestRecovery_ProbeSuccessPanicAfterCommit(t *testing.T) {
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, p, obs := newProbePanicSupervisor(t, cfgPath, reg, logger,
		120*time.Millisecond, 2*time.Second, time.Second)

	var armed atomic.Bool
	armed.Store(true)
	var capture probeStageCapture
	p.probeStageHook = func(stage string) {
		if stage != "committed" || !armed.Load() {
			return
		}
		if armed.CompareAndSwap(true, false) {
			capture.record(p.pid.Load(), p.healthDone)
			panic("injected committed probe panic")
		}
	}
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	ms := waitManagerSnap(t, obs, "quarantined after post-commit panic", 4*time.Second,
		func(ms managerSnapshot) bool {
			att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
			cd := reg.Snapshot().EngineRecoveryCooldown
			return ms.pub.state == StateDead && ms.pub.deadRecoverable &&
				ms.recoveryPhase == recoveryQuarantined &&
				ms.epochNil && ms.pub.liveEpoch == nil && ms.pub.client == nil &&
				ms.stableTimerNil && ms.healthStop == nil && ms.healthDone == nil &&
				ms.healthCrashNil && ms.healthGen == 0 &&
				!ms.recoveryTimerNil && ms.recoveryTimerGen == ms.pub.gen &&
				ms.recoveryAttempts == 1 && ms.attempts == 0 && ms.pid == 0 &&
				att == 1 && fail == 0 && rec == 1 && pending && dead &&
				cd.Count == 2 && cd.Sum == 360*time.Millisecond
		})
	if ms.pub.gen != 2 {
		t.Fatalf("published gen=%d after post-commit panic, want 2", ms.pub.gen)
	}

	pid, healthDone, calls := capture.get()
	if calls != 1 || pid <= 0 {
		t.Fatalf("committed hook captures: calls=%d pid=%d, want 1 positive pid", calls, pid)
	}
	waitProcGone(t, int(pid), 2*time.Second)
	waitChanClosed(t, healthDone, "committed health watcher stopped")
	waitForCond(t, "committed pid cleared", 2*time.Second, func() bool { return p.pid.Load() == 0 })

	if got := crashReasonCount(reg, "stub", "wedge"); got != 1 {
		t.Fatalf("wedge crashes=%d want 1", got)
	}
	if got := crashReasonCount(reg, "stub", "health"); got != 1 {
		t.Fatalf("post-commit panic crash reason=health count=%d want 1", got)
	}
	if totalCrashCount(reg) != 2 {
		t.Fatalf("total crashes=%d want 2", totalCrashCount(reg))
	}
	if restartAttemptMetric(reg, "stub") != 0 || restartsOKMetric(reg, "stub") != 0 {
		t.Fatalf("post-commit panic charged restart attempts: attempts=%d ok=%d",
			restartAttemptMetric(reg, "stub"), restartsOKMetric(reg, "stub"))
	}
	logs := logBuf.String()
	if strings.Contains(logs, "engine recovery attempt failed; re-quarantining") {
		t.Fatal("post-commit panic was treated as a failed recovery probe")
	}
	requireNoViolations(t, obs)

	// Recovery continues from the re-armed cooldown and commits a fresh gen 3.
	clientC := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "next probe recovered metrics", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		return att == 2 && fail == 0 && rec == 2 && !pending && !dead
	})
	if clientC.gen != 3 {
		t.Fatalf("third generation client gen=%d want 3", clientC.gen)
	}
	if totalCrashCount(reg) != 2 || crashReasonCount(reg, "stub", "wedge") != 1 ||
		crashReasonCount(reg, "stub", "health") != 1 {
		t.Fatalf("unexpected crash counts after recovery: total=%d wedge=%d health=%d",
			totalCrashCount(reg), crashReasonCount(reg, "stub", "wedge"), crashReasonCount(reg, "stub", "health"))
	}
	if cd := reg.Snapshot().EngineRecoveryCooldown; cd.Count != 2 || cd.Sum != 360*time.Millisecond {
		t.Fatalf("cooldown after next probe: count=%d sum=%v want 2/360ms", cd.Count, cd.Sum)
	}
	waitManagerSnap(t, obs, "READY generation 3 observed", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateReady && ms.pub.client == clientC &&
				ms.healthStop != nil && ms.healthGen == clientC.gen &&
				!ms.stableTimerNil && ms.stableTimerGen == clientC.gen &&
				ms.recoveryAttempts == 2 && !ms.epochNil
		})
	requireNoViolations(t, obs)
}

// M4 §6 test 10: a panic during dispense/catalog handshake inside a recovery
// probe (dispensed hook, before health/stable staging) cleans up the staged
// child, preserves the previous catalog, re-quarantines, and leaves the next
// probe able to recover.
func TestRecovery_ProbePanicDuringDispense(t *testing.T) {
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, p, obs := newProbePanicSupervisor(t, cfgPath, reg, logger,
		100*time.Millisecond, 2*time.Second, time.Second)

	var armed atomic.Bool
	var capture probeStageCapture
	var capturedHealthDone atomic.Bool // records that healthDone was nil at hook time
	p.probeStageHook = func(stage string) {
		if stage != "dispensed" || !armed.Load() {
			return
		}
		if armed.CompareAndSwap(true, false) {
			hd := p.healthDone
			if hd == nil {
				capturedHealthDone.Store(true)
			}
			capture.record(p.pid.Load(), hd)
			panic("injected dispense panic")
		}
	}
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	oldCatalog := snapshotPublished(p).catalog
	if oldCatalog == nil {
		t.Fatal("initial READY has nil catalog")
	}
	armed.Store(true)

	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	ms := waitManagerSnap(t, obs, "quarantined after dispense panic", 4*time.Second,
		func(ms managerSnapshot) bool {
			att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
			cd := reg.Snapshot().EngineRecoveryCooldown
			return ms.pub.state == StateDead && ms.pub.deadRecoverable &&
				ms.recoveryPhase == recoveryQuarantined &&
				ms.epochNil && ms.pub.liveEpoch == nil && ms.pub.client == nil &&
				ms.stableTimerNil && ms.healthStop == nil && ms.healthDone == nil &&
				ms.healthCrashNil && ms.healthGen == 0 &&
				!ms.recoveryTimerNil && ms.recoveryTimerGen == ms.pub.gen &&
				ms.recoveryAttempts == 1 && ms.attempts == 0 && ms.pid == 0 &&
				att == 1 && fail == 1 && rec == 0 && pending && dead &&
				cd.Count == 2 && cd.Sum == 300*time.Millisecond
		})
	if ms.pub.gen != 2 {
		t.Fatalf("published gen=%d after dispense panic, want 2", ms.pub.gen)
	}

	pid, healthDone, calls := capture.get()
	if calls != 1 || pid <= 0 {
		t.Fatalf("dispensed hook captures: calls=%d pid=%d, want 1 positive pid", calls, pid)
	}
	if healthDone != nil || !capturedHealthDone.Load() {
		t.Fatalf("health watcher was already started before dispensed panic: healthDone=%p", healthDone)
	}
	waitProcGone(t, int(pid), 2*time.Second)
	waitForCond(t, "dispensed pid cleared", 2*time.Second, func() bool { return p.pid.Load() == 0 })

	if got := snapshotPublished(p).catalog; got != oldCatalog {
		t.Fatalf("dispense panic replaced published catalog: %p want %p", got, oldCatalog)
	}
	if totalCrashCount(reg) != 1 || crashReasonCount(reg, "stub", "wedge") != 1 ||
		restartAttemptMetric(reg, "stub") != 0 || restartsOKMetric(reg, "stub") != 0 {
		t.Fatalf("unexpected crash/restart metrics: total=%d wedge=%d attempts=%d ok=%d",
			totalCrashCount(reg), crashReasonCount(reg, "stub", "wedge"),
			restartAttemptMetric(reg, "stub"), restartsOKMetric(reg, "stub"))
	}
	if !strings.Contains(logBuf.String(), "engine recovery attempt failed; re-quarantining") {
		t.Fatal("missing re-quarantine log after dispense panic")
	}
	requireNoViolations(t, obs)

	// Next probe succeeds and commits a fresh generation.
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "second probe recovered metrics", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		return att == 2 && fail == 1 && rec == 1 && !pending && !dead
	})
	if cd := reg.Snapshot().EngineRecoveryCooldown; cd.Count != 2 || cd.Sum != 300*time.Millisecond {
		t.Fatalf("cooldown after recovery: count=%d sum=%v want 2/300ms", cd.Count, cd.Sum)
	}
	if totalCrashCount(reg) != 1 {
		t.Fatalf("recovery changed crash count: %d want 1", totalCrashCount(reg))
	}
	newCatalog := snapshotPublished(p).catalog
	if newCatalog == nil || newCatalog == oldCatalog {
		t.Fatalf("recovered catalog not replaced: new=%p old=%p", newCatalog, oldCatalog)
	}
	waitManagerSnap(t, obs, "READY after dispense-panic recovery", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateReady && ms.pub.client == clientB &&
				ms.healthStop != nil && ms.healthGen == clientB.gen &&
				!ms.stableTimerNil && ms.stableTimerGen == clientB.gen &&
				ms.recoveryAttempts == 2 && !ms.epochNil
		})
	requireNoViolations(t, obs)
}
