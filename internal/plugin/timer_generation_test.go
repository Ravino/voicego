package enginehost

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"voicego/internal/metrics"
)

func stopGenTimer(gt *genTimer) {
	if gt != nil && gt.t != nil {
		gt.t.Stop()
	}
}

func newTimerTestPlugin(logBuf *recLogBuffer, stableAfter time.Duration) *enginePlugin {
	cfg := Config{
		Logger:           slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		StableResetAfter: stableAfter,
		Backoff:          []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
	}
	p := newProtectPlugin()
	p.cfg = cfg
	p.log = cfg.Logger.With("engine", p.disc.Name)
	return p
}

// M4 §6 test 7 (unit): stable-timer validation by pointer, generation and
// state. A valid current timer resets both budgets; stale signals are dropped
// without touching either budget, and a pointer-matching signal is always
// cleared even when rejected.
func TestStableTimerGenerationValidation(t *testing.T) {
	var logBuf recLogBuffer
	p := newTimerTestPlugin(&logBuf, 50*time.Millisecond)
	ep := p.startEpoch()
	ep.client = &Client{gen: ep.id}
	p.commitReady(ep, &Catalog{}, readySpawn)
	p.attempts = 2
	p.recoveryAttempts = 1

	// Current pointer + matching generation + READY: resets both budgets.
	valid := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id}
	p.stableTimer = valid
	if !p.handleStableTimerFire(valid) {
		t.Fatal("current stable timer rejected")
	}
	if p.attempts != 0 || p.recoveryAttempts != 0 {
		t.Fatalf("valid stable timer left attempts=%d recoveryAttempts=%d, want 0/0", p.attempts, p.recoveryAttempts)
	}
	if p.stableTimer != nil {
		t.Fatal("valid stable timer not cleared")
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "engine stable; restart attempt budget reset") {
		t.Fatal("missing stable reset log")
	}
	if !strings.Contains(logs, `"recovery_attempt":0`) || !strings.Contains(logs, `"stable_after_ms":50`) {
		t.Fatalf("stable reset log missing recovery attempt reset fields: %s", logs)
	}
	stopGenTimer(valid)

	// Same pointer again: already cleared, rejected, budgets untouched.
	p.attempts = 3
	p.recoveryAttempts = 2
	if p.handleStableTimerFire(valid) {
		t.Fatal("already-cleared stable timer accepted")
	}
	if p.attempts != 3 || p.recoveryAttempts != 2 {
		t.Fatalf("stale same-pointer timer changed budgets: %d/%d", p.attempts, p.recoveryAttempts)
	}

	// Pointer mismatch: rejected and leaves the current timer armed.
	current := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id}
	stale := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id}
	p.stableTimer = current
	if p.handleStableTimerFire(stale) {
		t.Fatal("pointer-mismatched stable timer accepted")
	}
	if p.stableTimer != current {
		t.Fatal("stale stable timer cleared/replaced the current timer")
	}
	if p.attempts != 3 || p.recoveryAttempts != 2 {
		t.Fatalf("pointer-mismatched timer changed budgets: %d/%d", p.attempts, p.recoveryAttempts)
	}
	stopGenTimer(current)
	stopGenTimer(stale)

	// Generation mismatch with matching pointer: rejected, pointer cleared,
	// budgets untouched.
	wrongGen := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id + 7}
	p.stableTimer = wrongGen
	if p.handleStableTimerFire(wrongGen) {
		t.Fatal("generation-mismatched stable timer accepted")
	}
	if p.stableTimer != nil {
		t.Fatal("generation-mismatched stable timer still armed")
	}
	if p.attempts != 3 || p.recoveryAttempts != 2 {
		t.Fatalf("generation-mismatched timer changed budgets: %d/%d", p.attempts, p.recoveryAttempts)
	}
	stopGenTimer(wrongGen)

	// Matching pointer and live generation but state != READY (BUSY is live
	// yet must not reset the budget): rejected, pointer cleared.
	p.setState(StateBusy, nil)
	wrongState := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id}
	p.stableTimer = wrongState
	if p.handleStableTimerFire(wrongState) {
		t.Fatal("stable timer accepted in BUSY state")
	}
	if p.stableTimer != nil {
		t.Fatal("stable timer in BUSY state still armed")
	}
	if p.attempts != 3 || p.recoveryAttempts != 2 {
		t.Fatalf("BUSY-state timer changed budgets: %d/%d", p.attempts, p.recoveryAttempts)
	}
	stopGenTimer(wrongState)

	// Rejected signals logged as stale.
	if !strings.Contains(logBuf.String(), "stale stable timer signal dropped") {
		t.Fatal("missing stale stable timer debug log")
	}
}

// M4 §6 test 7 (unit): recovery cooldown timer validation by pointer,
// generation and recovery phase. Only the currently armed timer in the
// quarantined phase is accepted; the handler clears a matching pointer even
// when rejected and never mutates attempt counters itself.
func TestRecoveryTimerGenerationValidation(t *testing.T) {
	var logBuf recLogBuffer
	p := newTimerTestPlugin(&logBuf, 0)
	ep := p.startEpoch()
	p.recoveryPhase = recoveryQuarantined
	p.setState(StateDead, errors.New("dead"))
	p.recoveryAttempts = 1

	// Current pointer + generation + quarantined: accepted once, cleared.
	valid := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id}
	p.recoveryTimer = valid
	if !p.handleRecoveryTimerFire(valid) {
		t.Fatal("current recovery timer rejected")
	}
	if p.recoveryTimer != nil {
		t.Fatal("accepted recovery timer not cleared")
	}
	if p.recoveryAttempts != 1 {
		t.Fatalf("recovery timer handler mutated recoveryAttempts=%d", p.recoveryAttempts)
	}
	stopGenTimer(valid)

	// Second call with the same (already consumed) timer: rejected.
	if p.recoveryTimer != nil {
		t.Fatal("recovery timer unexpectedly rearmed")
	}
	if p.handleRecoveryTimerFire(valid) {
		t.Fatal("consumed recovery timer accepted twice")
	}

	// Pointer mismatch: rejected, leaves the current timer armed.
	current := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id}
	stale := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id}
	p.recoveryTimer = current
	if p.handleRecoveryTimerFire(stale) {
		t.Fatal("pointer-mismatched recovery timer accepted")
	}
	if p.recoveryTimer != current {
		t.Fatal("pointer-mismatched recovery timer cleared the current timer")
	}
	stopGenTimer(current)
	stopGenTimer(stale)

	// Generation mismatch with matching pointer: rejected and cleared.
	wrongGen := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id + 3}
	p.recoveryTimer = wrongGen
	if p.handleRecoveryTimerFire(wrongGen) {
		t.Fatal("generation-mismatched recovery timer accepted")
	}
	if p.recoveryTimer != nil {
		t.Fatal("generation-mismatched recovery timer still armed")
	}
	stopGenTimer(wrongGen)

	// Wrong recovery phase with matching pointer and generation: rejected and
	// cleared in every non-quarantined phase.
	for _, phase := range []recoveryPhase{recoveryNone, recoveryProbing, recoveryTerminal} {
		p.recoveryPhase = phase
		rt := &genTimer{t: time.NewTimer(time.Hour), gen: ep.id}
		p.recoveryTimer = rt
		if p.handleRecoveryTimerFire(rt) {
			t.Fatalf("recovery timer accepted in phase %v", phase)
		}
		if p.recoveryTimer != nil {
			t.Fatalf("recovery timer in phase %v still armed", phase)
		}
		if p.recoveryAttempts != 1 {
			t.Fatalf("phase %v handler mutated recoveryAttempts=%d", phase, p.recoveryAttempts)
		}
		stopGenTimer(rt)
	}
	if !strings.Contains(logBuf.String(), "stale recovery timer signal dropped") {
		t.Fatal("missing stale recovery timer debug log")
	}
}

// M4 §6 test 7 (integration): after one successful probe the cooldown timer is
// consumed exactly once; waiting multiple cooldown windows arms no duplicate
// probes and does not advance recovery counters.
func TestRecovery_CooldownTimerArmsExactlyOneProbe(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.Backoff = []time.Duration{}
		c.RecoveryCooldown = 60 * time.Millisecond
		c.RecoveryCooldownMax = 120 * time.Millisecond
		c.RecoveryMaxAttempts = 5
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "single recovery probe", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		cd := reg.Snapshot().EngineRecoveryCooldown
		return att == 1 && fail == 0 && rec == 1 && !pending && !dead &&
			cd.Count == 1 && cd.Sum == 60*time.Millisecond
	})
	// Wait well past several cooldown windows: the consumed timer must not
	// fire again or arm extra probes.
	time.Sleep(280 * time.Millisecond)
	att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
	if att != 1 || fail != 0 || rec != 1 || pending || dead {
		t.Fatalf("extra probes after successful recovery: attempts=%d failures=%d recoveries=%d pending=%v dead=%v",
			att, fail, rec, pending, dead)
	}
	if cd := reg.Snapshot().EngineRecoveryCooldown; cd.Count != 1 || cd.Sum != 60*time.Millisecond {
		t.Fatalf("cooldown timer armed again: count=%d sum=%v, want 1/60ms", cd.Count, cd.Sum)
	}
	if pub := snapshotPublished(p); pub.state != StateReady || pub.client != clientB {
		t.Fatalf("recovered engine changed: state=%s client=%p want READY %p", pub.state, pub.client, clientB)
	}
	requireNoViolations(t, obs)
}
