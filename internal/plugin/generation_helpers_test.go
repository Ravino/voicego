package enginehost

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"voicego/internal/metrics"
)

// publishedSnapshot is a copy of the p.mu-protected published state.
type publishedSnapshot struct {
	state           State
	gen             uint64
	liveEpoch       *genEpoch
	client          *Client
	catalog         *Catalog
	deadRecoverable bool
	readyGen        uint64
}

func snapshotPublished(p *enginePlugin) publishedSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return publishedSnapshot{
		state:           p.state,
		gen:             p.gen,
		liveEpoch:       p.liveEpoch,
		client:          p.client,
		catalog:         p.catalog,
		deadRecoverable: p.deadRecoverable,
		readyGen:        p.readyGen,
	}
}

// managerSnapshot captures manager-goroutine-owned state plus the published
// snapshot at the top of a manage loop iteration. Copying it through the
// observer avoids data races with tests reading fields the manager mutates.
type managerSnapshot struct {
	seq               uint64
	pub               publishedSnapshot
	epochNil          bool
	stableTimerNil    bool
	stableTimerGen    uint64
	recoveryTimerNil  bool
	recoveryTimerGen  uint64
	recoveryPhase     recoveryPhase
	healthStop        chan struct{}
	healthDone        chan struct{}
	healthDoneClosed  bool
	healthCrashNil    bool
	healthGen         uint64
	attempts          int
	recoveryAttempts  int
	pid               int64
	timeoutStreak     int
	timeoutQuarantine bool
	timeoutPending    bool
}

type managerObserver struct {
	mu         sync.Mutex
	seq        uint64
	latest     managerSnapshot
	hasLatest  bool
	violations []string
}

func (o *managerObserver) record(ms managerSnapshot, violations []string) {
	o.mu.Lock()
	o.seq++
	ms.seq = o.seq
	o.latest = ms
	o.hasLatest = true
	o.violations = append(o.violations, violations...)
	o.mu.Unlock()
}

func (o *managerObserver) addViolation(format string, args ...any) {
	o.mu.Lock()
	o.violations = append(o.violations, fmt.Sprintf(format, args...))
	o.mu.Unlock()
}

func (o *managerObserver) get() (managerSnapshot, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.latest, o.hasLatest
}

func (o *managerObserver) violationsCopy() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.violations...)
}

// captureManagerSnapshot runs on the manager goroutine (via
// managerObserveHook), so reading manager-owned fields is race-free.
func captureManagerSnapshot(p *enginePlugin) managerSnapshot {
	ms := managerSnapshot{
		pub:               snapshotPublished(p),
		epochNil:          p.epoch == nil,
		stableTimerNil:    p.stableTimer == nil,
		recoveryTimerNil:  p.recoveryTimer == nil,
		recoveryPhase:     p.recoveryPhase,
		healthStop:        p.healthStop,
		healthDone:        p.healthDone,
		healthCrashNil:    p.healthCrash == nil,
		healthGen:         p.healthGen,
		attempts:          p.attempts,
		recoveryAttempts:  p.recoveryAttempts,
		pid:               p.pid.Load(),
		timeoutStreak:     p.timeoutStreak,
		timeoutQuarantine: p.timeoutQuarantine,
		timeoutPending:    p.timeoutPending,
	}
	if p.stableTimer != nil {
		ms.stableTimerGen = p.stableTimer.gen
	}
	if p.recoveryTimer != nil {
		ms.recoveryTimerGen = p.recoveryTimer.gen
	}
	if p.healthDone != nil {
		select {
		case <-p.healthDone:
			ms.healthDoneClosed = true
		default:
		}
	}
	return ms
}

// publishedP1Violations checks invariant P1 on a p.mu snapshot.
func publishedP1Violations(pub publishedSnapshot) []string {
	var out []string
	live := isLiveState(pub.state)
	if live {
		if pub.liveEpoch == nil {
			out = append(out, fmt.Sprintf("P1: state %s with nil liveEpoch", pub.state))
		} else {
			if pub.liveEpoch.id != pub.gen {
				out = append(out, fmt.Sprintf("P1: liveEpoch.id=%d != gen=%d", pub.liveEpoch.id, pub.gen))
			}
			if pub.client == nil || pub.client != pub.liveEpoch.client {
				out = append(out, fmt.Sprintf("P1: client=%p != liveEpoch.client=%p", pub.client, pub.liveEpoch.client))
			}
			if pub.liveEpoch.client == nil || pub.liveEpoch.client.gen != pub.liveEpoch.id {
				out = append(out, fmt.Sprintf("P1: liveEpoch.client gen mismatch (epoch=%d)", pub.liveEpoch.id))
			}
			if pub.liveEpoch.crashCh == nil {
				out = append(out, "P1: liveEpoch.crashCh is nil")
			}
		}
	} else {
		if pub.liveEpoch != nil {
			out = append(out, fmt.Sprintf("P1: state %s with non-nil liveEpoch", pub.state))
		}
		if pub.client != nil {
			out = append(out, fmt.Sprintf("P1: state %s with non-nil client", pub.state))
		}
	}
	if pub.state == StateDead && pub.liveEpoch != nil {
		out = append(out, "P1: DEAD with non-nil liveEpoch")
	}
	return out
}

// managerInvariantViolations checks manager-loop cleanup invariants at the top
// of the manage loop (after a step, before waiting for the next event).
func managerInvariantViolations(p *enginePlugin, ms managerSnapshot) []string {
	out := publishedP1Violations(ms.pub)
	live := isLiveState(ms.pub.state)
	if live {
		if !ms.epochNil && p.epoch != ms.pub.liveEpoch {
			out = append(out, "invariant: manager epoch differs from liveEpoch")
		}
		if !ms.stableTimerNil {
			if ms.pub.liveEpoch == nil || ms.stableTimerGen != ms.pub.liveEpoch.id {
				out = append(out, fmt.Sprintf("invariant: stableTimer gen=%d not live gen", ms.stableTimerGen))
			}
		}
		if !ms.recoveryTimerNil {
			out = append(out, "invariant: recoveryTimer armed while live")
		}
		if ms.healthStop == nil {
			out = append(out, "invariant: live state without health watcher")
		}
		if ms.recoveryPhase != recoveryNone {
			out = append(out, fmt.Sprintf("invariant: live state with recoveryPhase=%v", ms.recoveryPhase))
		}
	} else {
		if ms.healthStop != nil || ms.healthDone != nil || !ms.healthCrashNil || ms.healthGen != 0 {
			out = append(out, fmt.Sprintf("invariant: health watcher active in state %s", ms.pub.state))
		}
		if !ms.stableTimerNil {
			out = append(out, fmt.Sprintf("invariant: stableTimer armed in state %s", ms.pub.state))
		}
	}
	if ms.pub.state == StateDead {
		if !ms.epochNil {
			out = append(out, "invariant: DEAD with non-nil manager epoch")
		}
		if ms.pid != 0 {
			out = append(out, fmt.Sprintf("invariant: DEAD with live pid=%d", ms.pid))
		}
		switch ms.recoveryPhase {
		case recoveryQuarantined:
			if !ms.pub.deadRecoverable {
				out = append(out, "invariant: quarantined DEAD with deadRecoverable=false")
			}
			if ms.recoveryTimerNil {
				out = append(out, "invariant: quarantined DEAD without recovery timer")
			} else if ms.recoveryTimerGen != ms.pub.gen {
				out = append(out, fmt.Sprintf("invariant: recoveryTimer gen=%d != gen=%d", ms.recoveryTimerGen, ms.pub.gen))
			}
		case recoveryTerminal:
			if ms.pub.deadRecoverable {
				out = append(out, "invariant: terminal DEAD with deadRecoverable=true")
			}
			if !ms.recoveryTimerNil {
				out = append(out, "invariant: terminal DEAD with recovery timer")
			}
		default:
			out = append(out, fmt.Sprintf("invariant: DEAD with invalid recoveryPhase=%v", ms.recoveryPhase))
		}
	} else if !ms.recoveryTimerNil {
		out = append(out, fmt.Sprintf("invariant: recoveryTimer armed in state %s", ms.pub.state))
	}
	return out
}

// installManagerObserver installs a race-free manager-goroutine observation and
// invariant hook. Must be called before Boot (before the manager starts).
// The returned observer stores the latest manager snapshot and violations.
func installManagerObserver(s *Supervisor, p *enginePlugin) *managerObserver {
	obs := &managerObserver{}
	p.managerObserveHook = func() {
		if s.ctx.Err() != nil {
			return
		}
		ms := captureManagerSnapshot(p)
		obs.record(ms, managerInvariantViolations(p, ms))
	}
	return obs
}

func waitManagerSnap(t *testing.T, obs *managerObserver, desc string, within time.Duration, pred func(managerSnapshot) bool) managerSnapshot {
	t.Helper()
	var got managerSnapshot
	waitForCond(t, desc, within, func() bool {
		ms, ok := obs.get()
		if !ok || !pred(ms) {
			return false
		}
		got = ms
		return true
	})
	return got
}

func waitReadyClient(t *testing.T, s *Supervisor, engine string, within time.Duration) *Client {
	t.Helper()
	p := s.plugins[engine]
	var client *Client
	waitForCond(t, "engine ready with published client", within, func() bool {
		pub := snapshotPublished(p)
		if pub.state != StateReady || pub.client == nil {
			return false
		}
		if pub.liveEpoch == nil || pub.liveEpoch.client != pub.client || pub.liveEpoch.id != pub.client.gen {
			return false
		}
		client = pub.client
		return true
	})
	return client
}

func waitReadyClientDifferent(t *testing.T, s *Supervisor, engine string, old *Client, within time.Duration) *Client {
	t.Helper()
	p := s.plugins[engine]
	var client *Client
	waitForCond(t, "engine ready with a fresh client", within, func() bool {
		pub := snapshotPublished(p)
		if pub.state != StateReady || pub.client == nil || pub.client == old {
			return false
		}
		client = pub.client
		return true
	})
	return client
}

func crashReasonCount(reg *metrics.Registry, engine, reason string) uint64 {
	for _, c := range reg.Snapshot().EngineCrashes {
		if c.Engine == engine && c.Reason == reason {
			return uint64(c.Count)
		}
	}
	return 0
}

func totalCrashCount(reg *metrics.Registry) uint64 {
	var total uint64
	for _, c := range reg.Snapshot().EngineCrashes {
		total += uint64(c.Count)
	}
	return total
}

func restartAttemptMetric(reg *metrics.Registry, engine string) uint64 {
	n, _ := engineCountMetric(reg.Snapshot().EngineRestartAttempts, engine)
	return n
}

func restartsOKMetric(reg *metrics.Registry, engine string) uint64 {
	n, _ := engineCountMetric(reg.Snapshot().EngineRestartsOK, engine)
	return n
}

func requireNoViolations(t *testing.T, obs *managerObserver) {
	t.Helper()
	for _, v := range obs.violationsCopy() {
		t.Errorf("invariant violation: %s", v)
	}
}
