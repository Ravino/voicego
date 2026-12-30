//go:build linux

package enginehost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"voicego/internal/metrics"
	enginev1 "voicego/pkg/api/engine/v1"
)

func TestSanitizedEnv(t *testing.T) {
	t.Parallel()
	base := []string{
		"PATH=/usr/bin",
		"HOME=/home/u",
		"LISTEN_FDS=1",
		"LISTEN_PID=42",
		"LISTEN_FDNAMES=voicego:ssip",
		"NOTIFY_SOCKET=/run/notify",
		"WATCHDOG_USEC=5000000",
		"WATCHDOG_PID=42",
		"VOICEGO_DAEMONIZED=1",
		"PLUGIN_UNIX_SOCKET_DIR=/tmp/evil",
		"PLUGIN_MIN_PORT=1",
		"PLUGIN_PROTOCOL_VERSIONS=1",
		enginev1.MagicCookieKey + "=stale",
		enginev1.PluginConfigEnv + "=/stale.toml",
		"VOICEGO_ENGINE_STANDALONE=1",
		"VOICEGO_ENGINE_FUTURE_FLAG=1",
		"LANG=C.UTF-8",
		"bare-key",
	}
	got := sanitizedEnv(base,
		enginev1.MagicCookieKey+"="+enginev1.MagicCookieValue,
		enginev1.PluginConfigEnv+"=/tmp/x.toml")
	want := []string{
		"PATH=/usr/bin",
		"HOME=/home/u",
		"LANG=C.UTF-8",
		"bare-key",
		enginev1.MagicCookieKey + "=" + enginev1.MagicCookieValue,
		enginev1.PluginConfigEnv + "=/tmp/x.toml",
	}
	if len(got) != len(want) {
		t.Fatalf("sanitizedEnv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestApplyProcAttrsPreservesCallerFields(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("/bin/true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: &syscall.Credential{}}
	cmd.WaitDelay = 7 * time.Second
	applyProcAttrs(cmd)
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Errorf("Pdeathsig = %v, want SIGKILL", cmd.SysProcAttr.Pdeathsig)
	}
	if cmd.SysProcAttr.Setpgid {
		t.Error("Setpgid set although caller requested Setsid")
	}
	if !cmd.SysProcAttr.Setsid {
		t.Error("caller Setsid clobbered")
	}
	if cmd.SysProcAttr.Credential == nil {
		t.Error("caller Credential clobbered")
	}
	if cmd.WaitDelay != 7*time.Second {
		t.Errorf("WaitDelay = %s, want caller 7s", cmd.WaitDelay)
	}

	plain := exec.Command("/bin/true")
	applyProcAttrs(plain)
	if !plain.SysProcAttr.Setpgid || plain.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Errorf("default attrs = %+v, want Setpgid + Pdeathsig", plain.SysProcAttr)
	}
	if plain.WaitDelay != 2*time.Second {
		t.Errorf("default WaitDelay = %s, want 2s", plain.WaitDelay)
	}
	applyProcAttrs(nil) // must not panic
}

func waitProcGone(t *testing.T, pid int, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	deadline := start.Add(within)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return time.Since(start)
		}
		if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); os.IsNotExist(err) {
			return time.Since(start)
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still present after %s", pid, within)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestKillProcessGroupKillsDescendants(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 30 & echo $!; wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		_ = killProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	buf := make([]byte, 32)
	n, err := stdout.Read(buf)
	if err != nil {
		t.Fatalf("read grandchild pid: %v", err)
	}
	grandchild, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		t.Fatalf("parse grandchild pid %q: %v", string(buf[:n]), err)
	}
	pgid := cmd.Process.Pid
	if err := killProcessGroup(pgid, syscall.SIGKILL); err != nil {
		t.Fatalf("killProcessGroup: %v", err)
	}
	_ = cmd.Wait()
	waitProcGone(t, grandchild, time.Second)
	waitProcGone(t, pgid, time.Second)
	if err := syscall.Kill(-pgid, 0); err != syscall.ESRCH {
		t.Errorf("kill(-%d, 0) = %v, want ESRCH", pgid, err)
	}
	// ESRCH (already gone) is success and never panics for pid <= 0.
	if err := killProcessGroup(pgid, syscall.SIGKILL); err != nil {
		t.Errorf("second killProcessGroup = %v, want nil", err)
	}
	if err := killProcessGroup(0, syscall.SIGKILL); err != nil {
		t.Errorf("killProcessGroup(0) = %v, want nil", err)
	}
}

// TestOrphanHelperProcess is not a real test: when VOICEGO_ORPHAN_HELPER=1 it
// boots a supervisor with a shell-wrapped stub, writes the child PID and a
// ready marker, then blocks forever so the parent test can SIGKILL it.
func TestOrphanHelperProcess(t *testing.T) {
	if os.Getenv("VOICEGO_ORPHAN_HELPER") != "1" {
		return
	}
	dir := os.Getenv("VGO_HELPER_PLUGIN_DIR")
	cfgPath := os.Getenv("VGO_HELPER_CFG")
	pidFile := os.Getenv("VGO_HELPER_PIDFILE")
	readyFile := os.Getenv("VGO_HELPER_READY")
	runtimeBase := os.Getenv("VGO_HELPER_RUNTIME")
	s, err := New(Config{
		Logger:             testLogger(t),
		HealthInterval:     50 * time.Millisecond,
		HealthPingTimeout:  200 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		ShutdownRPCTimeout: 100 * time.Millisecond,
		KillTimeout:        200 * time.Millisecond,
		Backoff:            fastBackoff(),
		RuntimeBase:        runtimeBase,
		runnerFor: func(d Discovered, _ string) *exec.Cmd {
			return exec.Command("/bin/sh", "-c", `echo $$ > "$1"; exec "$2"`, "sh", pidFile, d.Path)
		},
	}, dir, []EngineSpec{{Name: "stub", Load: LoadEager, ConfigPath: cfgPath}})
	if err != nil {
		t.Fatalf("helper New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("helper Boot: %v", err)
	}
	if err := os.WriteFile(readyFile, []byte("ready"), 0o600); err != nil {
		t.Fatalf("helper ready file: %v", err)
	}
	select {}
}

func TestPdeathsigKillsEngineOnSupervisorSIGKILL(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	base := shortRuntimeBase(t)
	work := t.TempDir()
	pidFile := filepath.Join(work, "stub.pid")
	readyFile := filepath.Join(work, "ready")
	helper := exec.Command(os.Args[0], "-test.run=^TestOrphanHelperProcess$")
	helper.Dir = work
	helper.Env = append(os.Environ(),
		"VOICEGO_ORPHAN_HELPER=1",
		"VGO_HELPER_PLUGIN_DIR="+dir,
		"VGO_HELPER_CFG="+cfgPath,
		"VGO_HELPER_PIDFILE="+pidFile,
		"VGO_HELPER_READY="+readyFile,
		"VGO_HELPER_RUNTIME="+base,
	)
	var helperOut strings.Builder
	helper.Stdout = &helperOut
	helper.Stderr = &helperOut
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	helperExited := false
	t.Cleanup(func() {
		if !helperExited {
			_ = helper.Process.Kill()
			_ = helper.Wait()
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper did not become ready; output:\n%s", helperOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	rawPid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pidfile: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPid)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", rawPid, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("stub pid %d not alive before kill: %v", pid, err)
	}
	// Kill ONLY the helper process (simulating SIGKILL of voicegod); the stub
	// must die with it via Pdeathsig and its process group must be gone.
	if err := helper.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	if err := helper.Wait(); err != nil {
		// Process.Kill makes Wait return "signal: killed"; acceptable.
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("helper wait: %v", err)
		}
	}
	helperExited = true
	elapsed := waitProcGone(t, pid, 1000*time.Millisecond)
	t.Logf("stub pid %d gone %s after helper SIGKILL", pid, elapsed)
	deadline = time.Now().Add(time.Second)
	for {
		err := syscall.Kill(-pid, 0)
		if err == syscall.ESRCH {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("process group %d still alive after helper SIGKILL (err=%v)", pid, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEnvHygieneInPluginProcess(t *testing.T) {
	t.Parallel()
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	envFile := filepath.Join(t.TempDir(), "child.env")
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.runnerFor = func(d Discovered, _ string) *exec.Cmd {
			cmd := exec.Command("/bin/sh", "-c", `env > "$1"; exec "$2"`, "sh", envFile, d.Path)
			cmd.Env = append(os.Environ(),
				"LISTEN_FDS=1",
				"LISTEN_PID=12345",
				"LISTEN_FDNAMES=voicego:ssip",
				"NOTIFY_SOCKET=/run/test-notify.sock",
				"WATCHDOG_USEC=1000000",
				"WATCHDOG_PID=12345",
				"VOICEGO_DAEMONIZED=1",
				"VOICEGO_TEST_KEEP=keep-me",
				"HOME=/tmp/vgo-test-home",
			)
			return cmd
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	raw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	env := "\n" + string(raw)
	for _, stripped := range []string{
		"LISTEN_FDS=", "LISTEN_PID=", "LISTEN_FDNAMES=", "NOTIFY_SOCKET=",
		"WATCHDOG_USEC=", "WATCHDOG_PID=", "VOICEGO_DAEMONIZED=",
	} {
		if strings.Contains(env, "\n"+stripped) {
			t.Errorf("engine process inherited stripped variable %s:\n%s", stripped, env)
		}
	}
	for _, want := range []string{
		"\nVOICEGO_TEST_KEEP=keep-me",
		"\nHOME=/tmp/vgo-test-home",
		"\n" + enginev1.MagicCookieKey + "=",
		"\n" + enginev1.PluginConfigEnv + "=" + cfgPath,
	} {
		if !strings.Contains(env, want) {
			t.Errorf("engine process env missing %q:\n%s", want, env)
		}
	}
}

func TestBoundedShutdownHangOnShutdown(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"
hang_on_shutdown = true`)
	pidFile := filepath.Join(t.TempDir(), "stub.pid")
	reg := metrics.New()
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.ShutdownRPCTimeout = 120 * time.Millisecond
		c.KillTimeout = 120 * time.Millisecond
		c.runnerFor = func(d Discovered, _ string) *exec.Cmd {
			return exec.Command("/bin/sh", "-c", `echo $$ > "$1"; exec "$2"`, "sh", pidFile, d.Path)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	rawPid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPid)))
	if err != nil {
		t.Fatalf("parse pid: %v", err)
	}
	start := time.Now()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	if err := s.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Errorf("Shutdown with hanging engine took %s, want bounded (<2s)", elapsed)
	}
	waitProcGone(t, pid, time.Second)
	if err := syscall.Kill(-pid, 0); err != syscall.ESRCH {
		t.Errorf("engine process group %d still alive after Shutdown: %v", pid, err)
	}
	text := scrapeMetrics(t, reg)
	if strings.Contains(text, `voicegod_engine_dead{engine="stub"} 1`) {
		t.Errorf("shutdown must not set engine_dead gauge:\n%s", text)
	}
}

func TestShutdownExpiredCtxSyncGroupKill(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	pidFile := filepath.Join(t.TempDir(), "stub.pid")
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.runnerFor = func(d Discovered, _ string) *exec.Cmd {
			return exec.Command("/bin/sh", "-c", `echo $$ > "$1"; exec "$2"`, "sh", pidFile, d.Path)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	rawPid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPid)))
	if err != nil {
		t.Fatalf("parse pid: %v", err)
	}
	expired, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()
	start := time.Now()
	err = s.Shutdown(expired)
	if err == nil {
		t.Fatal("Shutdown with expired ctx = nil, want error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown err = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("Shutdown with expired ctx took %s, want immediate", elapsed)
	}
	waitProcGone(t, pid, time.Second)
	if err := syscall.Kill(-pid, 0); err != syscall.ESRCH {
		t.Errorf("engine process group %d still alive after expired-ctx Shutdown: %v", pid, err)
	}
}

func TestHealthFailureDetectedAsCrash(t *testing.T) {
	dir := stubDir(t)
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	pidFile := filepath.Join(t.TempDir(), "stub.pid")
	reg := metrics.New()
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) {
		c.Metrics = reg
		c.HealthInterval = 10 * time.Millisecond
		c.HealthPingTimeout = 80 * time.Millisecond
		c.HealthFailureThreshold = 3
		c.HealthUnresponsiveGrace = 50 * time.Millisecond
		c.TimeoutBackoffMax = 200 * time.Millisecond
		c.Backoff = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
		c.runnerFor = func(d Discovered, _ string) *exec.Cmd {
			return exec.Command("/bin/sh", "-c", `echo $$ > "$1"; exec "$2"`, "sh", pidFile, d.Path)
		}
	})
	// Inject a deterministic non-starved health hook: the real SIGSTOP
	// process is the unresponsive target, while timer lateness/overshoot are
	// forced to zero so classification never depends on host scheduling or a
	// large wall-clock starvation threshold.
	p := s.plugins["stub"]
	var unresponsive atomic.Bool
	nonStarvedHook(p, &unresponsive)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	rawPid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPid)))
	if err != nil {
		t.Fatalf("parse pid: %v", err)
	}
	// Freeze the engine: non-starved health pings time out past threshold+grace
	// and the supervisor must classify it as a confirmed unresponsive health
	// failure (READY->CRASHED->DEAD recoverable timeout quarantine, ADR-0022),
	// kill the stopped process, and recover it via the recovery probe path.
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP stub: %v", err)
	}
	unresponsive.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for {
		text := scrapeMetrics(t, reg)
		if strings.Contains(text, `voicegod_engine_health_unresponsive_total{engine="stub"} 1`) &&
			strings.Contains(text, `voicegod_engine_crashes_total{engine="stub",reason="health"} 1`) {
			break
		}
		if time.Now().After(deadline) {
			st, _ := s.State("stub")
			t.Fatalf("health unresponsive event not recorded (state=%s):\n%s", st, text)
		}
		time.Sleep(10 * time.Millisecond)
	}
	unresponsive.Store(false)
	waitState(t, s, "stub", StateReady, 5*time.Second)
	waitProcGone(t, pid, time.Second)
	text := scrapeMetrics(t, reg)
	for _, want := range []string{
		`voicegod_engine_recovery_attempts_total{engine="stub"} 1`,
		`voicegod_engine_recoveries_total{engine="stub"} 1`,
		`voicegod_engine_recovery_pending{engine="stub"} 0`,
		`voicegod_engine_restarts_total 0`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, `voicegod_engine_restart_attempts_total{engine="stub"}`) {
		t.Errorf("timeout-class health failure consumed a hard restart attempt:\n%s", text)
	}
	if strings.Contains(text, `voicegod_engine_timeout_failures_total{engine="stub"}`) {
		t.Errorf("health timeout counted as spawn/probe timeout failure:\n%s", text)
	}
}
