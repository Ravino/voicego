package enginehost

import (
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

// M4 §6 test 1: a wedge signal carrying a client from the previous generation
// is ignored after respawn, leaves the fresh generation and its health watcher
// intact, and charges no crash/restart budget.
func TestWedge_StaleClientAfterRespawnIgnored(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.Backoff = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
		c.RecoveryCooldown = time.Hour
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if clientA.gen == 0 {
		t.Fatal("initial client has zero generation")
	}
	pubA := snapshotPublished(p)
	if pubA.liveEpoch == nil {
		t.Fatal("READY engine has nil liveEpoch")
	}

	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge current client: %v", err)
	}
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	if clientB.gen <= clientA.gen {
		t.Fatalf("respawned client gen=%d not greater than old gen=%d", clientB.gen, clientA.gen)
	}
	waitForCond(t, "wedge crash and restart metrics", 3*time.Second, func() bool {
		return crashReasonCount(reg, "stub", "wedge") == 1 &&
			restartAttemptMetric(reg, "stub") == 1 &&
			restartsOKMetric(reg, "stub") == 1
	})
	msB := waitManagerSnap(t, obs, "fresh READY generation observed", 3*time.Second,
		func(ms managerSnapshot) bool {
			return ms.pub.state == StateReady &&
				ms.pub.client == clientB &&
				ms.healthStop != nil &&
				ms.healthGen == clientB.gen &&
				!ms.healthDoneClosed
		})
	if msB.pub.liveEpoch == nil || msB.pub.liveEpoch.id != clientB.gen {
		t.Fatalf("liveEpoch id mismatch after respawn: %+v", msB.pub.liveEpoch)
	}

	// A late timeout from generation A must not touch generation B.
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("stale client wedge: %v", err)
	}
	if s.ClientAlive("stub", clientA) {
		t.Fatal("stale client reported alive")
	}
	if !s.ClientAlive("stub", clientB) {
		t.Fatal("current client not reported alive")
	}
	waitForCond(t, "stale client ignored log", time.Second, func() bool {
		logs := logBuf.String()
		return strings.Contains(logs, "restart-on-wedge ignored (stale or non-live client)") &&
			strings.Contains(logs, `"reason":"stale_client"`)
	})

	// Let several health intervals pass: if the old signal had interfered with
	// the watcher or mailbox, B would crash or metrics would change.
	time.Sleep(80 * time.Millisecond)
	pubAfter := snapshotPublished(p)
	if pubAfter.state != StateReady || pubAfter.client != clientB || pubAfter.liveEpoch != msB.pub.liveEpoch {
		t.Fatalf("engine left fresh READY generation after stale wedge: state=%s client=%p epoch=%p",
			pubAfter.state, pubAfter.client, pubAfter.liveEpoch)
	}
	if got := crashReasonCount(reg, "stub", "wedge"); got != 1 {
		t.Fatalf("wedge crashes=%d want 1", got)
	}
	if got := totalCrashCount(reg); got != 1 {
		t.Fatalf("total crashes=%d want 1", got)
	}
	if got := restartAttemptMetric(reg, "stub"); got != 1 {
		t.Fatalf("restart attempts=%d want 1", got)
	}
	if got := restartsOKMetric(reg, "stub"); got != 1 {
		t.Fatalf("restarts ok=%d want 1", got)
	}
	att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
	if att != 0 || fail != 0 || rec != 0 || pending || dead {
		t.Fatalf("recovery metrics changed: attempts=%d failures=%d recoveries=%d pending=%v dead=%v",
			att, fail, rec, pending, dead)
	}

	// Drive one manager-loop iteration to observe that the health watcher is
	// still the same live watcher for generation B.
	before, ok := obs.get()
	if !ok {
		t.Fatal("observer has no snapshot")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	gotClient, err := s.EnsureReady(ctx, "stub")
	if err != nil {
		t.Fatalf("EnsureReady after stale wedge: %v", err)
	}
	if gotClient != clientB {
		t.Fatalf("EnsureReady returned %p, want %p", gotClient, clientB)
	}
	waitForCond(t, "manager loop observation advanced", 2*time.Second, func() bool {
		ms, ok := obs.get()
		return ok && ms.seq > before.seq
	})
	ms2, _ := obs.get()
	if ms2.healthStop != msB.healthStop || ms2.healthDoneClosed || ms2.healthGen != clientB.gen {
		t.Fatalf("health watcher changed after stale wedge: stop same=%v doneClosed=%v gen=%d want gen=%d",
			ms2.healthStop == msB.healthStop, ms2.healthDoneClosed, ms2.healthGen, clientB.gen)
	}
	requireNoViolations(t, obs)
}

// M4 §6 test 2: client identity fences wedge signals. Nil/foreign clients and
// unknown engines are ignored/errored without crashing; wedges bound to the
// current client crash exactly that generation, so each successive generation
// needs a fresh matching signal.
func TestWedge_ClientIdentityFence(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.Backoff = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
		c.RecoveryCooldown = time.Hour
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)

	if err := s.RestartOnWedgeClient("no-such-engine", clientA); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("unknown engine with client err=%v, want ErrUnknownEngine", err)
	}
	if err := s.RestartOnWedgeClient("no-such-engine", nil); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("unknown engine with nil client err=%v, want ErrUnknownEngine", err)
	}
	if err := s.RestartOnWedge("no-such-engine"); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("legacy unknown engine err=%v, want ErrUnknownEngine", err)
	}

	// Nil and foreign clients (including one impersonating the current gen
	// number) must be ignored without enqueueing anything.
	if err := s.RestartOnWedgeClient("stub", nil); err != nil {
		t.Fatalf("nil client wedge err=%v, want nil", err)
	}
	foreignSameGen := &Client{gen: clientA.gen}
	if err := s.RestartOnWedgeClient("stub", foreignSameGen); err != nil {
		t.Fatalf("foreign client wedge err=%v, want nil", err)
	}
	foreignOtherGen := &Client{gen: clientA.gen + 100}
	if err := s.RestartOnWedgeClient("stub", foreignOtherGen); err != nil {
		t.Fatalf("foreign other-gen wedge err=%v, want nil", err)
	}
	if !s.ClientAlive("stub", clientA) || s.ClientAlive("stub", foreignSameGen) {
		t.Fatal("ClientAlive identity check is wrong")
	}
	waitForCond(t, "stale client ignored log", time.Second, func() bool {
		return strings.Contains(logBuf.String(), `"reason":"stale_client"`)
	})
	time.Sleep(40 * time.Millisecond)
	if st, _ := s.State("stub"); st != StateReady {
		t.Fatalf("state=%s after ignored signals, want READY", st)
	}
	if pub := snapshotPublished(p); pub.client != clientA {
		t.Fatal("ignored signals replaced the live client")
	}
	if totalCrashCount(reg) != 0 || restartAttemptMetric(reg, "stub") != 0 || restartsOKMetric(reg, "stub") != 0 {
		t.Fatalf("ignored signals charged crash/restart budget: crashes=%d attempts=%d ok=%d",
			totalCrashCount(reg), restartAttemptMetric(reg, "stub"), restartsOKMetric(reg, "stub"))
	}

	// Current client A wedges generation A only.
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "first wedge crash metrics", 3*time.Second, func() bool {
		return crashReasonCount(reg, "stub", "wedge") == 1 &&
			totalCrashCount(reg) == 1 &&
			restartAttemptMetric(reg, "stub") == 1 &&
			restartsOKMetric(reg, "stub") == 1
	})
	if s.ClientAlive("stub", clientA) || !s.ClientAlive("stub", clientB) {
		t.Fatal("ClientAlive wrong after first respawn")
	}

	// Re-sending A while B is live is stale and ignored; B's signal crashes B.
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge stale A while B live: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if pub := snapshotPublished(p); pub.state != StateReady || pub.client != clientB {
		t.Fatalf("stale A wedged B: state=%s client=%p want READY %p", pub.state, pub.client, clientB)
	}
	if crashReasonCount(reg, "stub", "wedge") != 1 {
		t.Fatal("stale A charged a second wedge crash")
	}
	if err := s.RestartOnWedgeClient("stub", clientB); err != nil {
		t.Fatalf("wedge B: %v", err)
	}
	clientC := waitReadyClientDifferent(t, s, "stub", clientB, 5*time.Second)
	if clientC.gen <= clientB.gen {
		t.Fatalf("third client gen=%d not greater than second gen=%d", clientC.gen, clientB.gen)
	}
	waitForCond(t, "second wedge crash metrics", 3*time.Second, func() bool {
		return crashReasonCount(reg, "stub", "wedge") == 2 &&
			totalCrashCount(reg) == 2 &&
			restartAttemptMetric(reg, "stub") == 2 &&
			restartsOKMetric(reg, "stub") == 2
	})
	if s.ClientAlive("stub", clientB) || !s.ClientAlive("stub", clientC) {
		t.Fatal("ClientAlive wrong after second respawn")
	}
	requireNoViolations(t, obs)
}

// M4 §6 test 3: the legacy unbound RestartOnWedge is a safe no-op in every
// non-live state (specifically RESTARTING and the handshake/respawn window).
func TestWedge_LegacyDuringNonLiveStatesIgnored(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var starts atomic.Int32
	entered := make(chan struct{})
	var enteredOnce sync.Once
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }

	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.Backoff = []time.Duration{250 * time.Millisecond, 250 * time.Millisecond}
		c.RecoveryCooldown = 200 * time.Millisecond
		c.RecoveryCooldownMax = time.Second
		c.RecoveryMaxAttempts = 5
		c.startCmd = func(cmd *exec.Cmd) error {
			if starts.Add(1) == 2 {
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
			return cmd.Start()
		}
	})
	t.Cleanup(releaseFn)
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge current client: %v", err)
	}
	waitState(t, s, "stub", StateRestarting, 3*time.Second)
	// Backoff window: not live, legacy signal must be ignored.
	for i := 0; i < 3; i++ {
		if err := s.RestartOnWedge("stub"); err != nil {
			t.Fatalf("legacy wedge while RESTARTING: %v", err)
		}
	}
	waitState(t, s, "stub", StateHandshaking, 3*time.Second)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("second process start did not block in startCmd")
	}
	// Respawn/handshake window: not live, legacy and stale-client signals must
	// be ignored and must not leave a crash queued for the fresh generation.
	for i := 0; i < 3; i++ {
		if err := s.RestartOnWedge("stub"); err != nil {
			t.Fatalf("legacy wedge while HANDSHAKING: %v", err)
		}
		if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
			t.Fatalf("stale client wedge while HANDSHAKING: %v", err)
		}
	}
	time.Sleep(40 * time.Millisecond)
	releaseFn()

	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "single wedge restart metrics", 3*time.Second, func() bool {
		return crashReasonCount(reg, "stub", "wedge") == 1 &&
			restartAttemptMetric(reg, "stub") == 1 &&
			restartsOKMetric(reg, "stub") == 1
	})
	// Let health checks and several manager iterations run; a queued stray
	// signal would crash the fresh generation here.
	time.Sleep(100 * time.Millisecond)
	if st, _ := s.State("stub"); st != StateReady {
		t.Fatalf("state=%s after blocked respawn settled, want READY", st)
	}
	if pub := snapshotPublished(p); pub.client != clientB {
		t.Fatalf("client changed after non-live signals: %p want %p", pub.client, clientB)
	}
	if totalCrashCount(reg) != 1 || crashReasonCount(reg, "stub", "wedge") != 1 {
		t.Fatalf("crashes total=%d wedge=%d, want 1/1", totalCrashCount(reg), crashReasonCount(reg, "stub", "wedge"))
	}
	if restartAttemptMetric(reg, "stub") != 1 || restartsOKMetric(reg, "stub") != 1 {
		t.Fatalf("restarts attempts=%d ok=%d, want 1/1",
			restartAttemptMetric(reg, "stub"), restartsOKMetric(reg, "stub"))
	}
	att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
	if att != 0 || fail != 0 || rec != 0 || pending || dead {
		t.Fatalf("recovery metrics changed: attempts=%d failures=%d recoveries=%d pending=%v dead=%v",
			att, fail, rec, pending, dead)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "restart-on-wedge ignored (no live generation)") {
		t.Fatal("missing ignored-legacy-wedge debug log")
	}
	if !strings.Contains(logs, `"reason":"no_live_generation"`) {
		t.Fatal("missing no_live_generation reason")
	}
	if got := strings.Count(logs, `"msg":"engine crashed"`); got != 1 {
		t.Fatalf("engine crashed log count=%d, want 1", got)
	}
	requireNoViolations(t, obs)
}

// M4 §6 test 4: two wedge signals for the same generation cause exactly one
// crash and one restart; the second is dropped via the detached/full mailbox.
func TestWedge_TwoSignalsOneGenerationOneCrash(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.Backoff = []time.Duration{40 * time.Millisecond, 40 * time.Millisecond}
		c.RecoveryCooldown = time.Hour
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	pubA := snapshotPublished(p)
	if pubA.liveEpoch == nil {
		t.Fatal("READY without live epoch")
	}

	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("first wedge: %v", err)
	}
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("second wedge: %v", err)
	}
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)

	// Allow the manager loop to settle after respawn.
	waitForCond(t, "stable after single restart", 2*time.Second, func() bool {
		ms, ok := obs.get()
		return ok && ms.pub.state == StateReady && ms.pub.client == clientB &&
			ms.healthStop != nil && ms.healthGen == clientB.gen
	})
	time.Sleep(100 * time.Millisecond)

	pubB := snapshotPublished(p)
	if pubB.state != StateReady || pubB.client != clientB {
		t.Fatalf("fresh generation harmed by duplicate signal: state=%s client=%p want READY %p",
			pubB.state, pubB.client, clientB)
	}
	if got := crashReasonCount(reg, "stub", "wedge"); got != 1 {
		t.Fatalf("wedge crashes=%d, want 1", got)
	}
	if got := totalCrashCount(reg); got != 1 {
		t.Fatalf("total crashes=%d, want 1", got)
	}
	if got := restartAttemptMetric(reg, "stub"); got != 1 {
		t.Fatalf("restart attempts=%d, want 1", got)
	}
	if got := restartsOKMetric(reg, "stub"); got != 1 {
		t.Fatalf("restarts ok=%d, want 1", got)
	}
	att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
	if att != 0 || fail != 0 || rec != 0 || pending || dead {
		t.Fatalf("recovery metrics changed: attempts=%d failures=%d recoveries=%d pending=%v dead=%v",
			att, fail, rec, pending, dead)
	}

	logs := logBuf.String()
	droppedLog := strings.Contains(logs, "restart-on-wedge dropped (crash already queued)") ||
		strings.Contains(logs, "restart-on-wedge ignored (stale or non-live client)") ||
		strings.Contains(logs, "stale crash signal dropped")
	var oldBuffered bool
	select {
	case <-pubA.liveEpoch.crashCh:
		oldBuffered = true
	default:
	}
	if !droppedLog && !oldBuffered {
		t.Fatalf("second signal neither dropped nor parked on detached old mailbox; logs=%q", logs)
	}
	requireNoViolations(t, obs)
}

// M4 §6 test 5: a full, detached old-generation mailbox cannot mask a fresh
// wedge signal aimed at the current generation.
func TestWedge_OldMailboxCannotMaskFreshWedge(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	reg := metrics.New()
	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.Backoff = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
		c.RecoveryCooldown = time.Hour
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	bootSupervisor(t, s)

	clientA := waitReadyClient(t, s, "stub", 5*time.Second)
	pubA := snapshotPublished(p)
	if pubA.liveEpoch == nil {
		t.Fatal("generation A has nil liveEpoch")
	}
	epA := pubA.liveEpoch

	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("wedge A: %v", err)
	}
	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "generation B metrics", 3*time.Second, func() bool {
		return crashReasonCount(reg, "stub", "wedge") == 1 &&
			restartAttemptMetric(reg, "stub") == 1 &&
			restartsOKMetric(reg, "stub") == 1
	})
	pubB := snapshotPublished(p)
	if pubB.liveEpoch == nil {
		t.Fatal("generation B has nil liveEpoch")
	}
	epB := pubB.liveEpoch
	if epB == epA || epB.id <= epA.id {
		t.Fatalf("generation B epoch not fresh: a=%p id=%d b=%p id=%d", epA, epA.id, epB, epB.id)
	}
	if epA.crashCh == nil || epB.crashCh == nil || epA.crashCh == epB.crashCh {
		t.Fatal("respawn reused the previous generation's crash mailbox")
	}

	// Leave stale traffic sitting in the detached generation-A mailbox.
	select {
	case epA.crashCh <- crashEvent{gen: epA.id, cause: fmt.Errorf("%w: stale old mailbox", errCrashWedge)}:
	default:
	}
	if len(epA.crashCh) != 1 {
		t.Fatalf("old mailbox len=%d, want 1 (full stale mailbox)", len(epA.crashCh))
	}

	time.Sleep(60 * time.Millisecond)
	if pub := snapshotPublished(p); pub.state != StateReady || pub.client != clientB {
		t.Fatalf("old mailbox traffic harmed B: state=%s client=%p", pub.state, pub.client)
	}
	if crashReasonCount(reg, "stub", "wedge") != 1 {
		t.Fatal("old mailbox traffic produced a crash")
	}

	// Fresh wedge on B must be handled even though A's mailbox is full.
	if err := s.RestartOnWedgeClient("stub", clientB); err != nil {
		t.Fatalf("wedge B: %v", err)
	}
	clientC := waitReadyClientDifferent(t, s, "stub", clientB, 5*time.Second)
	if clientC.gen <= clientB.gen {
		t.Fatalf("generation C gen=%d not greater than B gen=%d", clientC.gen, clientB.gen)
	}
	waitForCond(t, "generation C metrics", 3*time.Second, func() bool {
		return crashReasonCount(reg, "stub", "wedge") == 2 &&
			restartAttemptMetric(reg, "stub") == 2 &&
			restartsOKMetric(reg, "stub") == 2
	})
	if totalCrashCount(reg) != 2 {
		t.Fatalf("total crashes=%d, want 2", totalCrashCount(reg))
	}
	requireNoViolations(t, obs)
}

// M4 §6 test 6: stale wedge signals (legacy and client-bound) delivered while
// the engine is DEAD, during recovery staging, and after recovery consume no
// crash or recovery budget; a real wedge on the recovered client still works.
func TestRecovery_StaleWedgeConsumesNoBudget(t *testing.T) {
	dir := stubDir(t)
	marker := filepath.Join(t.TempDir(), "crashed.marker")
	cfgPath := writeStubConfig(t, fmt.Sprintf(
		"mode = \"silence\"\ncrash_marker = %q\ncrash_after = \"300ms\"\nmin_duration = \"10ms\"\n", marker))
	reg := metrics.New()
	var logBuf recLogBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var staleHookCalls atomic.Int32
	var oldClient atomic.Pointer[Client]

	s := newRecoverySupervisor(t, dir, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Logger = logger
		c.Metrics = reg
		c.Backoff = []time.Duration{}
		c.RecoveryCooldown = 300 * time.Millisecond
		c.RecoveryCooldownMax = 2 * time.Second
		c.RecoveryMaxAttempts = 5
	})
	p := s.plugins["stub"]
	obs := installManagerObserver(s, p)
	p.probeStageHook = func(stage string) {
		if stage != "staged" {
			return
		}
		if c := oldClient.Load(); c != nil {
			_ = s.RestartOnWedge("stub")
			_ = s.RestartOnWedgeClient("stub", c)
			_ = s.RestartOnWedgeClient("stub", nil)
			staleHookCalls.Add(1)
		}
	}
	bootSupervisor(t, s)

	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 5*time.Second)
	clientA, err := s.EnsureReady(firstCtx, "stub")
	cancelFirst()
	if err != nil {
		t.Fatalf("first EnsureReady: %v", err)
	}
	oldClient.Store(clientA)
	waitState(t, s, "stub", StateDead, 5*time.Second)
	waitForCond(t, "first quarantine timer and pending metrics", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		cd := reg.Snapshot().EngineRecoveryCooldown
		return att == 0 && fail == 0 && rec == 0 && pending && dead &&
			cd.Count == 1 && cd.Sum == 300*time.Millisecond
	})
	if !snapshotPublished(p).deadRecoverable {
		t.Fatal("quarantined engine not marked deadRecoverable")
	}

	// Repeated stale wedges while DEAD must be ignored.
	for i := 0; i < 3; i++ {
		if err := s.RestartOnWedge("stub"); err != nil {
			t.Fatalf("legacy wedge while DEAD: %v", err)
		}
		if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
			t.Fatalf("stale client wedge while DEAD: %v", err)
		}
		if err := s.RestartOnWedgeClient("stub", nil); err != nil {
			t.Fatalf("nil client wedge while DEAD: %v", err)
		}
	}
	if att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub"); att != 0 || fail != 0 || rec != 0 || !pending || !dead {
		t.Fatalf("dead wedges changed recovery metrics: attempts=%d failures=%d recoveries=%d pending=%v dead=%v",
			att, fail, rec, pending, dead)
	}
	if totalCrashCount(reg) != 1 || crashReasonCount(reg, "stub", "wedge") != 0 {
		t.Fatalf("dead wedges charged crashes: total=%d wedge=%d", totalCrashCount(reg), crashReasonCount(reg, "stub", "wedge"))
	}

	// Make the next spawn healthy (crash_marker now causes an immediate exit).
	if err := os.WriteFile(cfgPath, []byte("mode = \"silence\"\nmin_duration = \"10ms\"\n"), 0o600); err != nil {
		t.Fatalf("rewrite stub config: %v", err)
	}
	_ = os.Remove(marker)

	clientB := waitReadyClientDifferent(t, s, "stub", clientA, 5*time.Second)
	waitForCond(t, "successful recovery metrics", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		return att == 1 && fail == 0 && rec == 1 && !pending && !dead
	})
	if got := staleHookCalls.Load(); got != 1 {
		t.Fatalf("stale-wedge injection hook ran %d times during staged probe, want 1", got)
	}
	cd := reg.Snapshot().EngineRecoveryCooldown
	if cd.Count != 1 || cd.Sum != 300*time.Millisecond {
		t.Fatalf("cooldown histogram count=%d sum=%v after stale wedges, want 1/300ms", cd.Count, cd.Sum)
	}
	if totalCrashCount(reg) != 1 || crashReasonCount(reg, "stub", "wedge") != 0 ||
		restartAttemptMetric(reg, "stub") != 0 || restartsOKMetric(reg, "stub") != 0 {
		t.Fatalf("stale wedges charged crash/restart budget: total=%d wedge=%d attempts=%d ok=%d",
			totalCrashCount(reg), crashReasonCount(reg, "stub", "wedge"),
			restartAttemptMetric(reg, "stub"), restartsOKMetric(reg, "stub"))
	}

	// A late stale signal after recovery is also ignored.
	if err := s.RestartOnWedgeClient("stub", clientA); err != nil {
		t.Fatalf("late stale client wedge: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if pub := snapshotPublished(p); pub.state != StateReady || pub.client != clientB {
		t.Fatalf("late stale signal changed recovered engine: state=%s client=%p want READY %p",
			pub.state, pub.client, clientB)
	}
	if att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub"); att != 1 || fail != 0 || rec != 1 || pending || dead {
		t.Fatalf("late stale signal changed recovery metrics: %d/%d/%d pending=%v dead=%v",
			att, fail, rec, pending, dead)
	}
	if totalCrashCount(reg) != 1 || crashReasonCount(reg, "stub", "wedge") != 0 {
		t.Fatalf("late stale signal charged crashes: total=%d wedge=%d",
			totalCrashCount(reg), crashReasonCount(reg, "stub", "wedge"))
	}
	if cd := reg.Snapshot().EngineRecoveryCooldown; cd.Count != 1 {
		t.Fatalf("late stale signal armed another cooldown: count=%d want 1", cd.Count)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, `"reason":"dead"`) {
		t.Fatal("missing ignored-while-dead log")
	}

	// A genuine wedge on the recovered client still crashes it and enters DEAD.
	if err := s.RestartOnWedgeClient("stub", clientB); err != nil {
		t.Fatalf("wedge recovered client: %v", err)
	}
	waitState(t, s, "stub", StateDead, 3*time.Second)
	waitForCond(t, "post-recovery wedge metrics", 3*time.Second, func() bool {
		att, fail, rec, pending, dead := recoveryMetricValues(reg, "stub")
		return att == 1 && fail == 0 && rec == 1 && pending && dead &&
			crashReasonCount(reg, "stub", "wedge") == 1 &&
			totalCrashCount(reg) == 2
	})
	if cd := reg.Snapshot().EngineRecoveryCooldown; cd.Count != 2 {
		t.Fatalf("real post-recovery wedge cooldown count=%d, want 2", cd.Count)
	}
	requireNoViolations(t, obs)
}
