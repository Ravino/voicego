package enginehost

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestShutdownBoundedWithBlockedStartAndLateChildKilled(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	var startedPID atomic.Int64
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.HandshakeTimeout = 2 * time.Second
		c.KillTimeout = 80 * time.Millisecond
		c.ShutdownRPCTimeout = 80 * time.Millisecond
		c.startCmd = func(cmd *exec.Cmd) error {
			close(startEntered)
			<-releaseStart
			err := cmd.Start()
			if err == nil && cmd.Process != nil {
				startedPID.Store(int64(cmd.Process.Pid))
			}
			return err
		}
	})

	bootDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		bootDone <- s.Boot(ctx)
	}()
	select {
	case <-startEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("engine start never entered launcher")
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer shutCancel()
	start := time.Now()
	err := s.Shutdown(shutCtx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Shutdown returned nil with a blocked launcher start and expired ctx")
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("Shutdown took %s, want bounded near 150ms", elapsed)
	}
	if pid := startedPID.Load(); pid != 0 {
		t.Fatalf("child started before Shutdown returned: pid=%d", pid)
	}

	// A new submission after Shutdown returned is rejected and must not run.
	ran := false
	if err := s.launcher.run(context.Background(), func() { ran = true }); !errors.Is(err, errLauncherClosed) {
		t.Fatalf("post-Shutdown launcher run err = %v, want errLauncherClosed", err)
	}
	if ran {
		t.Fatal("post-Shutdown launcher task executed")
	}

	// Let the in-flight cmd.Start complete. The child is started after
	// Shutdown returned; onProcessStarted must kill its process group.
	close(releaseStart)
	deadline := time.Now().Add(2 * time.Second)
	for startedPID.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	pid := int(startedPID.Load())
	if pid == 0 {
		t.Fatal("blocked start never completed after release")
	}
	waitProcGone(t, pid, time.Second)
	select {
	case <-bootDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Boot did not return after start released")
	}
}

// TestLateStartAfterHandshakeTimeoutIsKilled is the MF-5 residual regression:
// a cmd.Start blocked past the handshake timeout leaves the spawn attempt
// abandoned; when Start later completes, onProcessStarted must kill the child's
// process group instead of publishing an orphan that clean teardown never sees.
func TestLateStartAfterHandshakeTimeoutIsKilled(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{}, 1)
	t.Cleanup(func() {
		select {
		case releaseStart <- struct{}{}:
		default:
		}
	})
	var startedPID atomic.Int64
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.HandshakeTimeout = 120 * time.Millisecond
		c.KillTimeout = 100 * time.Millisecond
		c.ShutdownRPCTimeout = 100 * time.Millisecond
		// Timeout quarantine is recoverable even with DisableRecovery (timeout
		// backoff base floors at 1s); keep the recovery cooldown long so no
		// probe starts during this focused late-start test.
		c.DisableRecovery = false
		c.RecoveryCooldown = 10 * time.Hour
		c.RecoveryCooldownMax = 10 * time.Hour
		c.TimeoutBackoffMax = 10 * time.Hour
		var starts atomic.Int32
		c.startCmd = func(cmd *exec.Cmd) error {
			if starts.Add(1) == 1 {
				close(startEntered)
				<-releaseStart
			}
			err := cmd.Start()
			if err == nil && cmd.Process != nil {
				startedPID.Store(int64(cmd.Process.Pid))
			}
			return err
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot (lazy engine): %v", err)
	}
	readyDone := make(chan error, 1)
	go func() {
		_, err := s.EnsureReady(ctx, "stub")
		readyDone <- err
	}()
	select {
	case <-startEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("engine start never entered launcher")
	}
	var ensureErr error
	select {
	case ensureErr = <-readyDone:
	case <-time.After(5 * time.Second):
		t.Fatal("EnsureReady did not return after handshake timeout")
	}
	if !errors.Is(ensureErr, ErrEngineDead) {
		t.Fatalf("EnsureReady err = %v, want ErrEngineDead (timeout-class quarantine, ADR-0022)", ensureErr)
	}
	if st, _ := s.State("stub"); st != StateDead {
		t.Fatalf("state = %s, want DEAD recoverable (timeout-class quarantine)", st)
	}
	if !s.plugins["stub"].isDeadRecoverable() {
		t.Fatal("handshake-timeout engine is not recoverable")
	}
	if pid := startedPID.Load(); pid != 0 {
		t.Fatalf("child started before start was released: pid=%d", pid)
	}

	// Release the blocked Start after the handshake already timed out. The
	// child must be killed by the abandoned-attempt fence, without waiting for
	// Shutdown.
	releaseStart <- struct{}{}
	deadline := time.Now().Add(2 * time.Second)
	for startedPID.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	pid := int(startedPID.Load())
	if pid == 0 {
		t.Fatal("blocked start never completed after release")
	}
	waitProcGone(t, pid, 2*time.Second)
	if got := s.plugins["stub"].pid.Load(); got != 0 {
		t.Fatalf("late child pid still published: %d", got)
	}
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	if err := s.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// TestBootStrictTimeoutBoundedWhenStartBlocked is the MF-5 residual
// regression for the Boot failure cleanup path: under validate=strict a spawn
// handshake timeout is still fatal (ADR-0022 §2.3), and Boot must not block
// indefinitely in launcher.close when the failed spawn still has a blocked
// cmd.Start on the pinned launcher thread. (Under validate=warn the same
// timeout quarantines recoverable DEAD and Boot starts serving 503.)
func TestBootStrictTimeoutBoundedWhenStartBlocked(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{}, 1)
	t.Cleanup(func() {
		select {
		case releaseStart <- struct{}{}:
		default:
		}
	})
	var startedPID atomic.Int64
	var starts atomic.Int32
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath, Validate: ValidatePolicyStrict},
	}, func(c *Config) {
		c.HandshakeTimeout = 100 * time.Millisecond
		c.KillTimeout = 100 * time.Millisecond
		c.ShutdownRPCTimeout = 80 * time.Millisecond
		c.startCmd = func(cmd *exec.Cmd) error {
			if starts.Add(1) == 1 {
				close(startEntered)
				<-releaseStart
			}
			err := cmd.Start()
			if err == nil && cmd.Process != nil {
				startedPID.Store(int64(cmd.Process.Pid))
			}
			return err
		}
	})

	bootDone := make(chan error, 1)
	start := time.Now()
	go func() {
		// No deadline on the Boot ctx: the bound must come from the cleanup
		// path itself (KillTimeout), not only from the caller's context.
		bootDone <- s.Boot(context.Background())
	}()
	select {
	case <-startEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("engine start never entered launcher")
	}
	var bootErr error
	select {
	case bootErr = <-bootDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Boot did not return while cmd.Start was blocked")
	}
	elapsed := time.Since(start)
	if bootErr == nil || !strings.Contains(bootErr.Error(), "validate=strict") {
		t.Fatalf("Boot err = %v, want validate=strict failure (ADR-0022 keeps strict fatal on timeout)", bootErr)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("Boot zero-engine cleanup took %s, want bounded near KillTimeout", elapsed)
	}
	if pid := startedPID.Load(); pid != 0 {
		t.Fatalf("child started before Boot returned: pid=%d", pid)
	}

	// Releasing the stuck start after Boot returned must still kill the child.
	releaseStart <- struct{}{}
	deadline := time.Now().Add(2 * time.Second)
	for startedPID.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	pid := int(startedPID.Load())
	if pid == 0 {
		t.Fatal("blocked start never completed after release")
	}
	waitProcGone(t, pid, 2*time.Second)
}

// TestShutdownTimeoutKillsStartPublishedAfterMarkStopping reproduces the
// markStopping interleaving deterministically: onProcessStarted checks
// stopping=false and is paused before publishing pid; Shutdown marks stopping
// and enters the timeout path's killAllProcessGroups. That kill must serialize
// on procMu, so it either kills the pid once published or (if it ran before
// the publication) the publication observes stopping=true and kills itself.
// Shutdown must not return while a child could still be published.
func TestShutdownTimeoutKillsStartPublishedAfterMarkStopping(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.KillTimeout = 80 * time.Millisecond
		c.ShutdownRPCTimeout = 80 * time.Millisecond
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}

	// Block the launcher thread so Shutdown deterministically takes the
	// timeout path that calls killAllProcessGroups.
	launcherEntered := make(chan struct{})
	releaseLauncher := make(chan struct{})
	var releaseLauncherOnce sync.Once
	releaseLauncherFn := func() {
		releaseLauncherOnce.Do(func() { close(releaseLauncher) })
	}
	t.Cleanup(releaseLauncherFn)
	launcherDone := make(chan struct{})
	go func() {
		defer close(launcherDone)
		_ = s.launcher.run(context.Background(), func() {
			close(launcherEntered)
			<-releaseLauncher
		})
	}()
	select {
	case <-launcherEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("launcher task never started")
	}

	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep child: %v", err)
	}
	childPID := cmd.Process.Pid
	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	p := s.plugins["stub"]
	checked := make(chan struct{})
	releaseStart := make(chan struct{})
	var releaseStartOnce sync.Once
	releaseStartFn := func() {
		releaseStartOnce.Do(func() { close(releaseStart) })
	}
	t.Cleanup(releaseStartFn)
	p.afterStartCheckHook = func() {
		close(checked)
		<-releaseStart
	}
	onStartedDone := make(chan struct{})
	go func() {
		defer close(onStartedDone)
		p.onProcessStarted(nil, childPID)
	}()
	select {
	case <-checked:
	case <-time.After(2 * time.Second):
		t.Fatal("onProcessStarted never reached the start-check hook")
	}

	shutCtx, shutCancel := context.WithCancel(context.Background())
	shutCancel()
	shutDone := make(chan error, 1)
	go func() { shutDone <- s.Shutdown(shutCtx) }()

	// killAllProcessGroups must block on procMu while the hook holds it.
	select {
	case err := <-shutDone:
		t.Fatalf("Shutdown returned (%v) before the late start publication was fenced", err)
	case <-time.After(200 * time.Millisecond):
	}

	releaseStartFn()
	select {
	case <-onStartedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("onProcessStarted did not return after release")
	}
	select {
	case <-shutDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after the late start publication")
	}
	if got := p.pid.Load(); got != 0 {
		t.Fatalf("pid still published after Shutdown timeout kill: %d", got)
	}
	waitProcGone(t, childPID, 2*time.Second)
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("child wait did not complete after kill")
	}
	releaseLauncherFn()
	select {
	case <-launcherDone:
	case <-time.After(2 * time.Second):
		t.Fatal("launcher task did not finish")
	}
}
