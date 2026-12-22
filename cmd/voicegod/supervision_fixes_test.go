package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
	goruntime "voicego/internal/runtime"
	apisink "voicego/pkg/api/sink"
)

// ---- MF-3: SIGUSR2 pprof bundles go to the durable state profile dir ----

func TestPprofBundleUsesStateDirAndOpenExcl(t *testing.T) {
	stateHome := shortActDir(t)
	oldProf := os.Getenv("VOICEGO_PPROF_SECONDS")
	t.Setenv("VOICEGO_PPROF_SECONDS", "1")
	defer os.Setenv("VOICEGO_PPROF_SECONDS", oldProf)
	// Pre-create with a loose mode: ensurePrivateDir must tighten it to 0700.
	profiles := filepath.Join(stateHome, "voicego", "profiles")
	if err := os.MkdirAll(profiles, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(profiles, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", stateHome)

	logger := slog.New(slog.DiscardHandler)
	base := pprofBundleBase(logger)
	if base != profiles {
		t.Fatalf("pprofBundleBase = %q, want %q", base, profiles)
	}
	fi, err := os.Lstat(profiles)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("profiles mode = %o, want 0700", fi.Mode().Perm())
	}
	// O_EXCL refuses a pre-planted symlink.
	target := filepath.Join(profiles, "victim")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(profiles, "voicegod-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if f, err := openPprofFile(link); err == nil {
		_ = f.Close()
		t.Fatal("openPprofFile followed/overwrote an existing symlink")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	capturePprofBundle(ctx, logger, nil, nil)
	matches, err := filepath.Glob(filepath.Join(profiles, fmt.Sprintf("voicegod-%d-*-*.pprof", os.Getpid())))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) < 3 { // cpu + heap + mutex + block expected (ctx-cancelled CPU still creates file)
		t.Errorf("expected pprof bundle files in %s, got %v", profiles, matches)
	}
	metricsMatches, _ := filepath.Glob(filepath.Join(profiles, fmt.Sprintf("voicegod-%d-*-metrics.txt", os.Getpid())))
	if len(metricsMatches) != 1 {
		t.Errorf("expected metrics dump in profiles dir, got %v", metricsMatches)
	}
}

func TestPprofBundleFallsBackToTempWhenStateUnavailable(t *testing.T) {
	blocker := filepath.Join(shortActDir(t), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", blocker)
	tmp := shortActDir(t)
	t.Setenv("TMPDIR", tmp)
	if got := pprofBundleBase(nil); got != tmp {
		t.Fatalf("fallback base = %q, want temp dir %q", got, tmp)
	}
}

// ---- MF-1: eager engine children must not inherit activation fds ----

func TestActivationChildFDHelperProcess(t *testing.T) {
	if os.Getenv("VGO_ACT_FD_HELPER") != "1" {
		return
	}
	fail := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "fd helper: "+format+"\n", args...)
		os.Exit(2)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	root := activationRoot(os.Getenv("VGO_ACT_FD_ROOT"), false)
	if _, err := prepareSocketActivation(root, logger); err != nil {
		fail("prepareSocketActivation: %v", err)
	}
	// Verify the unselected inherited descriptor (its pipe inode is passed by
	// the parent) is no longer held by this process.
	wantPipe := os.Getenv("VGO_ACT_FD_UNSELECTED_LINK")
	unselectedOpen := false
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		for _, e := range entries {
			if tgt, rerr := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); rerr == nil && tgt == wantPipe {
				unselectedOpen = true
			}
		}
	}
	report := fmt.Sprintf("unselected_open=%d\n", boolInt(unselectedOpen))
	reportPath := os.Getenv("VGO_ACT_FD_REPORT")
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		fail("write report: %v", err)
	}

	s, err := enginehost.New(enginehost.Config{
		Logger:             logger,
		HandshakeTimeout:   10 * time.Second,
		RuntimeBase:        os.Getenv("VGO_ACT_FD_RUNTIME"),
		ShutdownRPCTimeout: 200 * time.Millisecond,
		KillTimeout:        300 * time.Millisecond,
	}, os.Getenv("VGO_ACT_FD_PLUGIN_DIR"), []enginehost.EngineSpec{{
		Name:       "stub",
		Load:       enginehost.LoadEager,
		ConfigPath: os.Getenv("VGO_ACT_FD_CFG"),
	}})
	if err != nil {
		fail("supervisor New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		fail("supervisor Boot: %v", err)
	}
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	if err := s.Shutdown(shutCtx); err != nil {
		fail("supervisor Shutdown: %v", err)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestEagerEngineChildDoesNotInheritActivationFDs(t *testing.T) {
	dir := shortActDir(t)
	sockPath := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	uln := ln.(*net.UnixListener)
	uln.SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = uln.Close(); _ = os.Remove(sockPath) })
	lf, err := uln.File()
	if err != nil {
		t.Fatal(err)
	}
	lfi, err := lf.Stat()
	if err != nil {
		t.Fatal(err)
	}
	sockIno := lfi.Sys().(*syscall.Stat_t).Ino

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pw.Close(); _ = pr.Close() })
	pfi, err := pr.Stat()
	if err != nil {
		t.Fatal(err)
	}
	pipeIno := pfi.Sys().(*syscall.Stat_t).Ino

	stubSrc := buildStubBinary(t)
	realDir := shortActDir(t)
	copyFile(t, stubSrc, filepath.Join(realDir, "voicego-engine-stub"))
	pluginDir := shortActDir(t)
	fdDump := filepath.Join(dir, "child.fds")
	envDump := filepath.Join(dir, "child.env")
	wrapper := fmt.Sprintf("#!/bin/sh\n"+
		"for f in /proc/$$/fd/*; do printf '%%s -> %%s\\n' \"$f\" \"$(readlink \"$f\" 2>/dev/null)\"; done > %q\n"+
		"env > %q\n"+
		"exec %q\n",
		fdDump, envDump, filepath.Join(realDir, "voicego-engine-stub"))
	wrapperPath := filepath.Join(pluginDir, "voicego-engine-stub")
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := writeStubTOML(t, `mode = "silence"`)
	report := filepath.Join(dir, "report.txt")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command("/bin/sh", "-c",
		`export LISTEN_PID=$$; exec "$1" -test.run=^TestActivationChildFDHelperProcess$`, "sh", exe)
	helper.ExtraFiles = []*os.File{lf, pr} // fd 3 = listener, fd 4 = unselected pipe
	helper.Env = append(filterActivationEnv(os.Environ()),
		"LISTEN_FDS=2",
		"LISTEN_FDNAMES=voicego:unused",
		"VGO_ACT_FD_HELPER=1",
		"VGO_ACT_FD_ROOT="+sockPath,
		"VGO_ACT_FD_REPORT="+report,
		"VGO_ACT_FD_UNSELECTED_LINK="+fmt.Sprintf("pipe:[%d]", pipeIno),
		"VGO_ACT_FD_PLUGIN_DIR="+pluginDir,
		"VGO_ACT_FD_CFG="+cfgPath,
		"VGO_ACT_FD_RUNTIME="+filepath.Join(dir, "rt"),
	)
	helper.Dir = shortActDir(t)
	var out bytes.Buffer
	helper.Stdout = &out
	helper.Stderr = &out
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	_ = lf.Close()
	_ = pr.Close()
	waitErr := helper.Wait()
	if waitErr != nil {
		t.Fatalf("helper failed: %v\n%s", waitErr, out.String())
	}
	rep, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rep), "unselected_open=0") {
		t.Errorf("unselected activation fd left open in helper: %s", rep)
	}
	fds, err := os.ReadFile(fdDump)
	if err != nil {
		t.Fatalf("read child fd dump: %v\n%s", err, out.String())
	}
	env, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatalf("read child env dump: %v", err)
	}
	childFds := string(fds)
	if strings.Contains(childFds, fmt.Sprintf("socket:[%d]", sockIno)) {
		t.Errorf("engine child inherited the activation listening socket:\n%s", childFds)
	}
	if strings.Contains(childFds, fmt.Sprintf("pipe:[%d]", pipeIno)) {
		t.Errorf("engine child inherited the unselected activation fd:\n%s", childFds)
	}
	envText := "\n" + string(env)
	for _, forbidden := range []string{
		"\nLISTEN_FDS=", "\nLISTEN_PID=", "\nLISTEN_FDNAMES=",
		"\nNOTIFY_SOCKET=", "\nWATCHDOG_USEC=", "\nWATCHDOG_PID=",
	} {
		if strings.Contains(envText, forbidden) {
			t.Errorf("engine child inherited %s", forbidden)
		}
	}
	t.Logf("child fds:\n%s", childFds)
}

// ---- SF-7/SF-4: run() startup ordering with real notifier + Server.Serve ----

func writeRunConfig(t *testing.T, dir string) string {
	t.Helper()
	return writeRunConfigWithEngine(t, dir, "mode = \"silence\"\nmin_duration = \"10ms\"\n")
}

func writeRunConfigWithEngine(t *testing.T, dir, engineBody string) string {
	t.Helper()
	stubSrc := buildStubBinary(t)
	pluginDir := filepath.Join(dir, "eng")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(stubSrc)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(filepath.Join(pluginDir, "voicego-engine-stub"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		_ = src.Close()
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	_ = src.Close()
	_ = dst.Close()
	engineCfg := filepath.Join(dir, "stub.toml")
	if err := os.WriteFile(engineCfg, []byte(engineBody), 0o600); err != nil {
		t.Fatal(err)
	}
	sinkCfg := filepath.Join(dir, "null.toml")
	if err := os.WriteFile(sinkCfg, []byte("name = \"null\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "v.sock")
	root := fmt.Sprintf(`[server]
log_level = "error"
queue_size = 4
metrics_interval = "0s"
sink_prewarm = false

[transports.unix]
enabled = true
path = %q

[defaults]
engine = "stub"
language = "en"
voice = "default"
output_module = "null"

[engines]
plugin_dir = %q

[[engines.engine]]
name = "stub"
enabled = true
load = "eager"
config = %q

[[include.output]]
path = %q
`, sockPath, pluginDir, engineCfg, sinkCfg)
	rootPath := filepath.Join(dir, "voicegod.toml")
	if err := os.WriteFile(rootPath, []byte(root), 0o600); err != nil {
		t.Fatal(err)
	}
	return rootPath
}

func TestRunStartupOrderingReadyThenAcceptAndStopping(t *testing.T) {
	dir := shortActDir(t)
	rootPath := writeRunConfig(t, dir)
	notifyPath := filepath.Join(dir, "notify.sock")
	pc, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: notifyPath, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	for _, k := range []string{"LISTEN_FDS", "LISTEN_PID", "LISTEN_FDNAMES", "WATCHDOG_USEC", "WATCHDOG_PID"} {
		t.Setenv(k, "")
	}
	t.Setenv("NOTIFY_SOCKET", notifyPath)
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	sigCh := make(chan os.Signal, 1)
	restore := stubRunSignalContext(t, sigCh)
	defer restore()
	done := make(chan error, 1)
	go func() { done <- run(context.Background(), rootPath, 2*time.Second) }()

	readState := func(want string, within time.Duration) {
		t.Helper()
		_ = pc.SetReadDeadline(time.Now().Add(within))
		buf := make([]byte, 256)
		for {
			n, err := pc.Read(buf)
			if err != nil {
				t.Fatalf("waiting for %s: %v", want, err)
			}
			state := strings.TrimSpace(string(buf[:n]))
			if state == want {
				return
			}
			if state == "WATCHDOG=1" {
				continue
			}
			t.Logf("notify state before %s: %q", want, state)
		}
	}

	// READY must not arrive until accept loops are running, so a connection
	// opened immediately after READY must complete HELLO.
	readState("READY=1", 10*time.Second)
	sockPath := filepath.Join(dir, "v.sock")
	conn, err := net.DialTimeout("unix", sockPath, time.Second)
	if err != nil {
		t.Fatalf("dial immediately after READY: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, "HELLO\r\n"); err != nil {
		t.Fatalf("HELLO write: %v", err)
	}
	line := make([]byte, 64)
	n, err := conn.Read(line)
	if err != nil {
		t.Fatalf("HELLO read: %v", err)
	}
	if got := strings.TrimSpace(string(line[:n])); got != "200 OK HELLO" {
		t.Fatalf("HELLO reply = %q, want 200 OK HELLO", got)
	}
	_ = conn.Close()

	sigCh <- syscall.SIGTERM
	readState("STOPPING=1", 5*time.Second)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error on clean signal shutdown: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("run did not return after context cancel")
	}
}

// TestRunPublishesRuntimeIdentityOnlyAfterReloadReady proves runtime.json is
// not externally visible before the reload worker and accept loops are ready
// (and READY=1 is sent), yet a SIGHUP arriving in that window is still applied,
// and that shutdown removes the identity file.
func TestRunPublishesRuntimeIdentityOnlyAfterReloadReady(t *testing.T) {
	dir := shortActDir(t)
	rootPath := writeRunConfig(t, dir)
	origCfg, err := os.ReadFile(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	changedCfg := bytes.Replace(origCfg, []byte(`language = "en"`), []byte(`language = "de"`), 1)
	if bytes.Equal(changedCfg, origCfg) {
		t.Fatal("test config did not contain language = \"en\"")
	}
	notifyPath := filepath.Join(dir, "notify.sock")
	pc, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: notifyPath, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	for _, k := range []string{"LISTEN_FDS", "LISTEN_PID", "LISTEN_FDNAMES", "WATCHDOG_USEC", "WATCHDOG_PID"} {
		t.Setenv(k, "")
	}
	t.Setenv("NOTIFY_SOCKET", notifyPath)
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	sigCh := make(chan os.Signal, 1)
	restore := stubRunSignalContext(t, sigCh)
	defer restore()

	hookEntered := make(chan struct{})
	releaseHook := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHook) }) }
	oldHook := startupBeforeReadyHook
	startupBeforeReadyHook = func() {
		close(hookEntered)
		<-releaseHook
	}
	defer func() { startupBeforeReadyHook = oldHook }()

	done := make(chan error, 1)
	go func() { done <- run(context.Background(), rootPath, 2*time.Second) }()
	runFinished := false
	t.Cleanup(func() {
		release()
		if runFinished {
			return
		}
		select {
		case sigCh <- syscall.SIGTERM:
		default:
		}
		select {
		case <-done:
		case <-time.After(8 * time.Second):
		}
	})

	select {
	case <-hookEntered:
	case err := <-done:
		runFinished = true
		t.Fatalf("run exited before READY hook: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("run did not reach READY publish hook")
	}

	runtimePath := filepath.Join(dir, "voicego", "runtime.json")
	if _, err := os.Stat(runtimePath); !os.IsNotExist(err) {
		t.Fatalf("runtime.json visible before READY/reload activation: stat err=%v", err)
	}

	sockPath := filepath.Join(dir, "v.sock")
	client := dialUnixClient(t, sockPath)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 3*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}

	writeReloadAtomic(t, rootPath, changedCfg)
	sendReloadSelfSIGHUP(t)
	deadline := time.Now().Add(5 * time.Second)
	for {
		client.send(t, "GET LANGUAGE")
		fr, err := client.expectCode(t, time.Second, 251)
		if err == nil && len(fr.body) > 0 && fr.body[0] == "de" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reload not applied before READY (language body=%v err=%v)", fr.body, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(runtimePath); !os.IsNotExist(err) {
		t.Fatalf("runtime.json visible after reload but before READY: stat err=%v", err)
	}

	release()
	_ = pc.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 256)
	for {
		n, err := pc.Read(buf)
		if err != nil {
			t.Fatalf("waiting for READY=1: %v", err)
		}
		state := strings.TrimSpace(string(buf[:n]))
		if state == "READY=1" {
			break
		}
		if state == "WATCHDOG=1" {
			continue
		}
		t.Logf("notify state before READY=1: %q", state)
	}
	rt, err := goruntime.ReadVerified(runtimePath, os.Geteuid())
	if err != nil {
		t.Fatalf("runtime.json after READY: %v", err)
	}
	if rt.Generation != 1 || rt.LastReload == nil || rt.LastReload.Outcome != "accepted" {
		t.Fatalf("runtime.json after READY = gen=%d last=%+v, want generation 1 accepted reload", rt.Generation, rt.LastReload)
	}

	sigCh <- syscall.SIGTERM
	_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		n, err := pc.Read(buf)
		if err != nil {
			t.Fatalf("waiting for STOPPING=1: %v", err)
		}
		if strings.TrimSpace(string(buf[:n])) == "STOPPING=1" {
			break
		}
	}
	select {
	case err := <-done:
		runFinished = true
		if err != nil {
			t.Fatalf("run returned error: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("run did not return after SIGTERM")
	}
	if _, err := os.Stat(runtimePath); !os.IsNotExist(err) {
		t.Fatalf("runtime.json still present after shutdown: stat err=%v", err)
	}
}

func TestRunExitsCleanWhenShutdownGraceExhausted(t *testing.T) {
	dir := shortActDir(t)
	rootPath := writeRunConfigWithEngine(t, dir, "mode = \"silence\"\nhang_on_shutdown = true\nmin_duration = \"10ms\"\n")
	for _, k := range []string{"LISTEN_FDS", "LISTEN_PID", "LISTEN_FDNAMES", "WATCHDOG_USEC", "WATCHDOG_PID"} {
		t.Setenv(k, "")
	}
	t.Setenv("NOTIFY_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	sigCh := make(chan os.Signal, 1)
	restore := stubRunSignalContext(t, sigCh)
	defer restore()
	done := make(chan error, 1)
	go func() { done <- run(context.Background(), rootPath, 150*time.Millisecond) }()

	// Wait until the daemon is accepting connections, then cancel.
	sockPath := filepath.Join(dir, "v.sock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon never accepted connections: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	sigCh <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error on bounded shutdown grace expiry: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("run did not return after cancel with hanging engine")
	}
}

// closeErrSinkPlugin is a minimal output plugin whose Close returns an error,
// injected through newSinkPlugin to prove a genuine teardown failure still
// exits non-zero through run().
type closeErrSinkPlugin struct{ err error }

func (p *closeErrSinkPlugin) Info() apisink.Info {
	return apisink.Info{Name: "null", Caps: apisink.Caps{StreamConfigurable: true}}
}
func (p *closeErrSinkPlugin) SupportsStreamConfigurable() bool                { return true }
func (p *closeErrSinkPlugin) Open(context.Context, apisink.Config) error      { return nil }
func (p *closeErrSinkPlugin) Write(context.Context, apisink.AudioChunk) error { return nil }
func (p *closeErrSinkPlugin) Drain(context.Context) error                     { return nil }
func (p *closeErrSinkPlugin) Cancel(context.Context) error                    { return nil }
func (p *closeErrSinkPlugin) Close() error                                    { return p.err }

func TestRunReturnsErrorOnRealSinkCloseFailure(t *testing.T) {
	dir := shortActDir(t)
	rootPath := writeRunConfigWithEngine(t, dir, "mode = \"silence\"\nmin_duration = \"10ms\"\n")
	for _, k := range []string{"LISTEN_FDS", "LISTEN_PID", "LISTEN_FDNAMES", "WATCHDOG_USEC", "WATCHDOG_PID"} {
		t.Setenv(k, "")
	}
	t.Setenv("NOTIFY_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	closeErr := errors.New("injected sink close failure")
	oldNewSink := newSinkPlugin
	newSinkPlugin = func(name string, logger *slog.Logger) (apisink.Plugin, error) {
		return &closeErrSinkPlugin{err: closeErr}, nil
	}
	defer func() { newSinkPlugin = oldNewSink }()

	sigCh := make(chan os.Signal, 1)
	restore := stubRunSignalContext(t, sigCh)
	defer restore()
	done := make(chan error, 1)
	go func() { done <- run(context.Background(), rootPath, 2*time.Second) }()

	sockPath := filepath.Join(dir, "v.sock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon never accepted connections: %v", err)
		}
		select {
		case err := <-done:
			t.Fatalf("run exited before ready: %v", err)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	client := dialUnixClient(t, sockPath)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO: %v", err)
	}
	// Drive one SPEAK to completion so the sink handle is opened and later
	// closed by the sink-close shutdown phase.
	client.sendSpeak(t, "hello")
	if _, err := client.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("SPEAK ack 225: %v", err)
	}
	if _, err := client.expectCode(t, 3*time.Second, 701); err != nil {
		t.Fatalf("synth start 701: %v", err)
	}
	if _, err := client.expectCode(t, 3*time.Second, 702); err != nil {
		t.Fatalf("SPEAK end 702: %v", err)
	}

	sigCh <- syscall.SIGTERM
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("run returned nil despite injected sink Close error")
		}
		if !strings.Contains(err.Error(), "shutdown phases failed") {
			t.Errorf("run err = %v, want shutdown phases failure", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("run did not return after injected sink close failure")
	}
}

func stubRunSignalContext(t *testing.T, sigCh <-chan os.Signal) func() {
	t.Helper()
	old := runSignalContext
	runSignalContext = func(parent context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		go func() {
			select {
			case <-sigCh:
				cancel()
			case <-ctx.Done():
			}
		}()
		return ctx, cancel
	}
	return func() { runSignalContext = old }
}

func TestStartServeConvertsPanicToError(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	ch := startServe(logger, context.Background(), func(context.Context) error {
		panic("boom")
	})
	select {
	case err := <-ch:
		if err == nil || !strings.Contains(err.Error(), "serve panic: boom") {
			t.Fatalf("panic error = %v, want serve panic: boom", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("startServe did not report panic")
	}
	// A normal return is passed through unchanged.
	ch2 := startServe(logger, context.Background(), func(context.Context) error { return io.EOF })
	if err := <-ch2; err != io.EOF {
		t.Fatalf("normal serve return = %v, want EOF", err)
	}
}

// ---- SF-4: RestartOnWedge errors are logged by routerAdapter ----

func TestRouterAdapterLogsRestartOnWedgeError(t *testing.T) {
	dir := pluginDirFor(t, stubEngineSpec{name: "stub"})
	sup, err := enginehost.New(enginehost.Config{
		Logger:      slog.New(slog.DiscardHandler),
		RuntimeBase: shortActDir(t),
	}, dir, []enginehost.EngineSpec{{Name: "stub", Load: enginehost.LoadLazy}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = sup.Shutdown(ctx)

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a := routerAdapter{sup: sup, log: logger}
	a.RestartOnWedge("stub")
	if logs := buf.String(); !strings.Contains(logs, "restart-on-wedge failed") || !strings.Contains(logs, "cause=wedge") {
		t.Errorf("RestartOnWedge error not logged with cause=wedge:\n%s", logs)
	}
}
