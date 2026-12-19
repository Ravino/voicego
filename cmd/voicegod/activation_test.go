package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/server"
	sinkfactory "voicego/internal/sink/factory"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

func TestParseListenFDs(t *testing.T) {
	const pid = 4242
	cases := []struct {
		name    string
		env     map[string]string
		want    []fdInfo
		wantErr error
		anyErr  bool
	}{
		{name: "unset", env: map[string]string{}, want: nil},
		{name: "empty", env: map[string]string{"LISTEN_FDS": ""}, want: nil},
		{name: "zero", env: map[string]string{"LISTEN_FDS": "0"}, want: nil},
		{name: "negative", env: map[string]string{"LISTEN_FDS": "-1"}, anyErr: true},
		{name: "non-numeric", env: map[string]string{"LISTEN_FDS": "abc"}, anyErr: true},
		{name: "too many", env: map[string]string{"LISTEN_FDS": "100000", "LISTEN_PID": "4242"}, anyErr: true},
		{name: "pid missing", env: map[string]string{"LISTEN_FDS": "1"}, wantErr: errListenPIDMismatch},
		{name: "pid non-numeric", env: map[string]string{"LISTEN_FDS": "1", "LISTEN_PID": "x"}, wantErr: errListenPIDMismatch},
		{name: "pid wrong", env: map[string]string{"LISTEN_FDS": "2", "LISTEN_PID": "999"}, wantErr: errListenPIDMismatch},
		{
			name: "names colon list",
			env:  map[string]string{"LISTEN_FDS": "2", "LISTEN_PID": "4242", "LISTEN_FDNAMES": "voicego:ssip"},
			want: []fdInfo{{FD: 3, Name: "voicego"}, {FD: 4, Name: "ssip"}},
		},
		{
			name: "names default unknown",
			env:  map[string]string{"LISTEN_FDS": "2", "LISTEN_PID": " 4242 "},
			want: []fdInfo{{FD: 3, Name: "unknown"}, {FD: 4, Name: "unknown"}},
		},
		{
			name: "names shorter padded",
			env:  map[string]string{"LISTEN_FDS": "2", "LISTEN_PID": "4242", "LISTEN_FDNAMES": "voicego"},
			want: []fdInfo{{FD: 3, Name: "voicego"}, {FD: 4, Name: "unknown"}},
		},
		{
			name: "names empty segment",
			env:  map[string]string{"LISTEN_FDS": "2", "LISTEN_PID": "4242", "LISTEN_FDNAMES": ":ssip"},
			want: []fdInfo{{FD: 3, Name: "unknown"}, {FD: 4, Name: "ssip"}},
		},
		{
			name: "names longer ignored",
			env:  map[string]string{"LISTEN_FDS": "2", "LISTEN_PID": "4242", "LISTEN_FDNAMES": "a:b:c"},
			want: []fdInfo{{FD: 3, Name: "a"}, {FD: 4, Name: "b"}},
		},
		{
			name: "whitespace trimmed",
			env:  map[string]string{"LISTEN_FDS": " 1 ", "LISTEN_PID": "4242", "LISTEN_FDNAMES": "voicego"},
			want: []fdInfo{{FD: 3, Name: "voicego"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseListenFDs(tc.env, pid)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.anyErr {
				if err == nil {
					t.Fatalf("got %v, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("fds = %+v, want %+v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("fd[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestSelectUnixFD(t *testing.T) {
	cases := []struct {
		name    string
		fds     []fdInfo
		want    fdInfo
		wantErr string
	}{
		{"empty", nil, fdInfo{}, "no inherited"},
		{"voicego preferred", []fdInfo{{3, "ssip"}, {4, "voicego"}}, fdInfo{4, "voicego"}, ""},
		{"ssip when no voicego", []fdInfo{{3, "other"}, {4, "ssip"}}, fdInfo{4, "ssip"}, ""},
		{"sole descriptor regardless of name", []fdInfo{{3, "unknown"}}, fdInfo{3, "unknown"}, ""},
		{"multiple unnamed ambiguous", []fdInfo{{3, "unknown"}, {4, "unknown"}}, fdInfo{}, "no descriptor named"},
		{"two voicego", []fdInfo{{3, "voicego"}, {4, "voicego"}}, fdInfo{}, "multiple descriptors named \"voicego\""},
		{"two ssip", []fdInfo{{3, "ssip"}, {4, "ssip"}}, fdInfo{}, "multiple descriptors named \"ssip\""},
		{"unrecognised set", []fdInfo{{3, "foo"}, {4, "bar"}}, fdInfo{}, "no descriptor named"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectUnixFD(tc.fds)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got (%+v, %v), want error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tc.want {
				t.Errorf("select = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSocketActivationClaimRejectsNonUnixFD(t *testing.T) {
	var listed [2]int
	if err := syscall.Pipe(listed[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	var unrelated [2]int
	if err := syscall.Pipe(unrelated[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		for _, fd := range []int{listed[0], listed[1], unrelated[0], unrelated[1]} {
			_ = syscall.Close(fd)
		}
	})
	a := &socketActivation{fds: []fdInfo{{FD: listed[0], Name: "voicego"}}}
	ln, err := a.claim(slog.New(slog.DiscardHandler))
	if err == nil {
		if ln != nil {
			_ = ln.Close()
		}
		t.Fatal("claim accepted a pipe fd as a UNIX listener")
	}
	if ln != nil {
		t.Errorf("claim returned listener %v with error %v", ln, err)
	}
	if !a.closed {
		t.Error("activation not marked closed after failed claim")
	}
	// Only listed fds are closed; an unrelated pipe must remain usable.
	if _, werr := syscall.Write(unrelated[1], []byte("x")); werr != nil {
		t.Errorf("write end of unrelated pipe was closed: %v", werr)
	}
	buf := make([]byte, 1)
	if _, rerr := syscall.Read(unrelated[0], buf); rerr != nil {
		t.Errorf("read end of unrelated pipe was closed: %v", rerr)
	}
}

func TestSocketActivationClaimMultiFDErrorAndInvalidFD(t *testing.T) {
	makePipes := func() (a, b [2]int) {
		if err := syscall.Pipe(a[:]); err != nil {
			t.Fatalf("pipe a: %v", err)
		}
		if err := syscall.Pipe(b[:]); err != nil {
			t.Fatalf("pipe b: %v", err)
		}
		return a, b
	}
	t.Run("unselected closed once and selected error does not touch others", func(t *testing.T) {
		a, b := makePipes()
		var unrelated [2]int
		if err := syscall.Pipe(unrelated[:]); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			for _, fd := range []int{a[1], b[1], unrelated[0], unrelated[1]} {
				_ = syscall.Close(fd)
			}
		})
		act := &socketActivation{fds: []fdInfo{
			{FD: a[0], Name: "voicego"},
			{FD: b[0], Name: "unused"},
		}}
		ln, err := act.claim(slog.New(slog.DiscardHandler))
		if err == nil {
			if ln != nil {
				_ = ln.Close()
			}
			t.Fatal("claim accepted pipe fds as a UNIX listener")
		}
		if !act.closed {
			t.Error("activation not marked closed after error")
		}
		for _, fd := range []int{a[0], b[0]} {
			if fdIsValid(fd) {
				t.Errorf("listed fd %d still valid after failed claim", fd)
			}
		}
		// Allocate fresh descriptors (likely reusing the closed numbers) and
		// verify they stay open: no delayed double close of listed fds.
		var fresh [2]int
		if err := syscall.Pipe(fresh[:]); err != nil {
			t.Fatalf("fresh pipe: %v", err)
		}
		t.Cleanup(func() { _ = syscall.Close(fresh[0]); _ = syscall.Close(fresh[1]) })
		if _, err := syscall.Write(fresh[1], []byte("x")); err != nil {
			t.Fatalf("fresh pipe write: %v", err)
		}
		buf := make([]byte, 1)
		if _, err := syscall.Read(fresh[0], buf); err != nil {
			t.Fatalf("fresh pipe read: %v", err)
		}
		if _, err := syscall.Write(unrelated[1], []byte("x")); err != nil {
			t.Errorf("unrelated pipe closed: %v", err)
		}
		if _, err := syscall.Read(unrelated[0], buf); err != nil {
			t.Errorf("unrelated pipe read: %v", err)
		}
	})
	t.Run("invalid fd rejected before closing valid fds once", func(t *testing.T) {
		a, b := makePipes()
		t.Cleanup(func() { _ = syscall.Close(a[1]); _ = syscall.Close(b[1]) })
		act := &socketActivation{fds: []fdInfo{
			{FD: a[0], Name: "voicego"},
			{FD: 999999, Name: "unused"},
		}}
		if _, err := act.claim(slog.New(slog.DiscardHandler)); err == nil {
			t.Fatal("claim accepted an invalid fd")
		}
		if fdIsValid(a[0]) {
			t.Errorf("valid listed fd %d still open after validation error", a[0])
		}
		if _, err := syscall.Write(b[1], []byte("x")); err != nil {
			t.Errorf("unrelated pipe closed: %v", err)
		}
		buf := make([]byte, 1)
		if _, err := syscall.Read(b[0], buf); err != nil {
			t.Errorf("unrelated pipe read: %v", err)
		}
	})
}

func TestLoadSocketActivationPIDMismatchFallsBack(t *testing.T) {
	t.Setenv("LISTEN_FDS", "1")
	t.Setenv("LISTEN_PID", fmt.Sprintf("%d", os.Getpid()+100000))
	t.Setenv("LISTEN_FDNAMES", "voicego")
	// A pipe fd that the mismatch path must not close.
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Close(fds[0])
		_ = syscall.Close(fds[1])
	})
	act, err := loadSocketActivation(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("loadSocketActivation with wrong LISTEN_PID: %v", err)
	}
	if act != nil {
		t.Fatal("activation returned despite LISTEN_PID mismatch")
	}
	if _, werr := syscall.Write(fds[1], []byte("x")); werr != nil {
		t.Errorf("pipe write end closed by PID mismatch path: %v", werr)
	}
	// Fallback normal bind works when activation is absent.
	dir := shortActDir(t)
	path := filepath.Join(dir, "fallback.sock")
	root := activationRoot(path, false)
	ls, err := buildListenersWithActivation(root, nil, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("buildListenersWithActivation fallback: %v", err)
	}
	if len(ls) != 1 {
		t.Fatalf("listeners = %d, want 1", len(ls))
	}
	ln, err := ls[0].Plugin.Listen(context.Background(), ls[0].Addr, ls[0].Options)
	if err != nil {
		t.Fatalf("fallback Listen: %v", err)
	}
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("fallback bind did not create socket: fi=%v err=%v", fi, err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("fallback Close: %v", err)
	}
}

func TestBuildListenersActivationExplicitErrors(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	t.Run("mTLS plus activation rejected", func(t *testing.T) {
		root := activationRoot("/tmp/vgo-act-mtls.sock", true)
		_, err := buildListenersWithActivation(root, nil, &socketActivation{}, logger)
		if err == nil || !strings.Contains(err.Error(), "mTLS") {
			t.Fatalf("err = %v, want explicit mTLS+activation error", err)
		}
	})
	t.Run("unix disabled plus activation rejected", func(t *testing.T) {
		root := config.Root{
			SSIP: config.SSIPSection{Limits: config.SSIPLimitsSection{
				MaxConnections: 10, MaxConnectionsPerClient: 2, MaxFrameSize: 1 << 20,
			}},
		}
		_, err := buildListenersWithActivation(root, nil, &socketActivation{}, logger)
		if err == nil || !strings.Contains(err.Error(), "transports.unix.enabled is false") {
			t.Fatalf("err = %v, want unix-disabled+activation error", err)
		}
	})
}

func activationRoot(path string, mtls bool) config.Root {
	return config.Root{
		Transports: config.TransportsSection{
			Unix: config.UnixTransportSection{Enabled: true, Path: path, MTLSEnabled: mtls},
		},
		SSIP: config.SSIPSection{Limits: config.SSIPLimitsSection{
			MaxConnections: 16, MaxConnectionsPerClient: 4, MaxFrameSize: 1 << 20,
		}},
	}
}

func shortActDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vg-a-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// ---- child helper process (re-exec of this test binary) ----

type activationTestRouter struct{}

func (activationTestRouter) EnsureReady(context.Context, string) (dispatch.SynthClient, error) {
	return nil, errors.New("activation test: no engines")
}
func (activationTestRouter) Catalog(string) (dispatch.RouterCatalog, bool) {
	return dispatch.RouterCatalog{}, false
}
func (activationTestRouter) RestartOnWedge(string) {}

// TestActivationHelperProcess is the activated-daemon child: when
// VGO_ACTIVATION_HELPER=1 it claims the inherited fd 3, builds the UNIX
// activated listener through the real plumbing, serves SSIP (HELLO), and runs
// until its stdin closes or SIGTERM arrives.
func TestActivationHelperProcess(t *testing.T) {
	if os.Getenv("VGO_ACTIVATION_HELPER") != "1" {
		return
	}
	fail := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "activation helper: "+format+"\n", args...)
		os.Exit(2)
	}
	path := os.Getenv("VGO_ACTIVATION_PATH")
	readyPath := os.Getenv("VGO_ACTIVATION_READY")
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	act, err := loadSocketActivation(logger)
	if err != nil {
		fail("loadSocketActivation: %v", err)
	}
	if act == nil {
		fail("no activation environment")
	}
	root := activationRoot(path, false)
	listeners, err := buildListenersWithActivation(root, nil, act, logger)
	if err != nil {
		closeActivationFDs(act, logger)
		fail("build transports: %v", err)
	}
	nullSink, err := sinkfactory.New("null", logger)
	if err != nil {
		closeActivationFDs(act, logger)
		fail("null sink: %v", err)
	}
	disp, err := dispatch.New(
		activationTestRouter{},
		map[string]apisink.Plugin{"null": nullSink},
		map[string]apisink.Config{"null": {Name: "null"}},
		dispatch.Defaults{OutputModule: "null"},
		dispatch.Config{QueueSize: 4, IdleTTL: time.Second},
		logger,
	)
	if err != nil {
		closeActivationFDs(act, logger)
		fail("dispatch.New: %v", err)
	}
	srv, err := server.New(context.Background(), listeners, disp, types.NewAtomicIDSource(), logger,
		config.DefaultsSection{Language: "en", Voice: "default", OutputModule: "null"}, 1<<20)
	if err != nil {
		closeActivationFDs(act, logger)
		_ = disp.Shutdown(context.Background())
		_ = disp.CloseSinks(context.Background())
		fail("server.New: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(context.Background()) }()
	select {
	case <-srv.Started():
	case err := <-serveErr:
		fail("Serve: %v", err)
	case <-time.After(5 * time.Second):
		fail("Serve did not start")
	}
	if readyPath != "" {
		if werr := os.WriteFile(readyPath, []byte("ready"), 0o600); werr != nil {
			fail("write ready: %v", werr)
		}
	}
	stdinDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stdinDone)
	}()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	select {
	case <-stdinDone:
	case <-sigCh:
	case <-serveErr:
		closeActivationFDs(act, logger)
		fail("serve exited unexpectedly")
	}
	signal.Stop(sigCh)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.StopAccepting()
	_ = srv.Shutdown(ctx)
	_ = disp.Shutdown(ctx)
	_ = disp.CloseSinks(ctx)
}

// ---- parent-side test driving the helper process ----

type activationChild struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	ready   string
	stderr  *bytes.Buffer
	done    chan struct{}
	waitErr error
}

func filterActivationEnv(base []string) []string {
	out := make([]string, 0, len(base)+4)
	for _, kv := range base {
		k := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			k = kv[:i]
		}
		switch {
		case strings.HasPrefix(k, "LISTEN_"), strings.HasPrefix(k, "VGO_ACTIVATION_"),
			k == "NOTIFY_SOCKET", strings.HasPrefix(k, "WATCHDOG_"):
			continue
		}
		out = append(out, kv)
	}
	return out
}

func startActivatedChild(t *testing.T, ln *net.UnixListener, activationPath string) *activationChild {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	f, err := ln.File()
	if err != nil {
		t.Fatalf("ln.File: %v", err)
	}
	ready := filepath.Join(t.TempDir(), fmt.Sprintf("ready-%d", time.Now().UnixNano()))
	cmd := exec.Command("/bin/sh", "-c",
		`export LISTEN_PID=$$; exec "$1" -test.run=^TestActivationHelperProcess$`, "sh", exe)
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = append(filterActivationEnv(os.Environ()),
		"LISTEN_FDS=1",
		"LISTEN_FDNAMES=voicego",
		"VGO_ACTIVATION_HELPER=1",
		"VGO_ACTIVATION_PATH="+activationPath,
		"VGO_ACTIVATION_READY="+ready,
	)
	cmd.Dir = t.TempDir()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = f.Close()
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		t.Fatalf("start helper: %v", err)
	}
	_ = f.Close() // the child owns its inherited copy of fd 3

	c := &activationChild{cmd: cmd, stdin: stdin, ready: ready, stderr: &stderr, done: make(chan struct{})}
	go func() {
		c.waitErr = cmd.Wait()
		close(c.done)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-c.done:
		default:
			_ = cmd.Process.Kill()
			<-c.done
		}
	})
	return c
}

func (c *activationChild) waitReady(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(c.ready); err == nil {
			return
		}
		select {
		case <-c.done:
			t.Fatalf("helper exited before ready (err=%v):\n%s", c.waitErr, c.stderr.String())
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("helper not ready within %s:\n%s", timeout, c.stderr.String())
}

func (c *activationChild) stop(t *testing.T) {
	t.Helper()
	_ = c.stdin.Close()
	select {
	case <-c.done:
		if c.waitErr != nil {
			t.Fatalf("helper exit error: %v\n%s", c.waitErr, c.stderr.String())
		}
	case <-time.After(5 * time.Second):
		_ = c.cmd.Process.Kill()
		<-c.done
		t.Fatalf("helper did not exit after stdin close; stderr:\n%s", c.stderr.String())
	}
}

func (c *activationChild) waitExit(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-c.done:
		return c.waitErr
	case <-time.After(timeout):
		return fmt.Errorf("helper still running after %s", timeout)
	}
}

func helloOverUnix(t *testing.T, path string) {
	t.Helper()
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, "HELLO\r\n"); err != nil {
		t.Fatalf("write HELLO: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read HELLO reply: %v", err)
	}
	if got := strings.TrimSpace(line); got != "200 OK HELLO" {
		t.Fatalf("HELLO reply = %q, want 200 OK HELLO", got)
	}
}

func unixSocketInode(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected stat type for %s", path)
	}
	return st.Ino
}

func TestActivatedListenerRestartWindowAndLock(t *testing.T) {
	dir := shortActDir(t)
	path := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	uln := ln.(*net.UnixListener)
	uln.SetUnlinkOnClose(false)
	t.Cleanup(func() {
		_ = uln.Close()
		_ = os.Remove(path)
		_ = os.Remove(path + ".lock")
	})
	// File size/backlog is systemd's job; validate the inherited descriptor
	// works even though the parent keeps its own copy open across restarts.
	ino0 := unixSocketInode(t, path)

	// Child 1 serves through the inherited listener.
	child1 := startActivatedChild(t, uln, path)
	child1.waitReady(t, 10*time.Second)
	helloOverUnix(t, path)
	if got := unixSocketInode(t, path); got != ino0 {
		t.Fatalf("inode after child1 start = %d, want %d", got, ino0)
	}

	// A second child on the same path fails on the sidecar lock, must not
	// unlink the socket, and leaves child 1 serving.
	contender := startActivatedChild(t, uln, path)
	err = contender.waitExit(t, 5*time.Second)
	if err == nil {
		t.Fatalf("contender child exited 0, want lock failure; stderr:\n%s", contender.stderr.String())
	}
	if !strings.Contains(contender.stderr.String(), "lock") {
		t.Errorf("contender stderr = %q, want lock contention error", contender.stderr.String())
	}
	if fi, serr := os.Lstat(path); serr != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket path removed after lock failure: fi=%v err=%v", fi, serr)
	}
	if got := unixSocketInode(t, path); got != ino0 {
		t.Fatalf("inode after lock failure = %d, want %d", got, ino0)
	}
	helloOverUnix(t, path)

	// Child 1 exits cleanly; the systemd-owned socket path must remain.
	child1.stop(t)
	if fi, serr := os.Lstat(path); serr != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket path removed when child1 exited: fi=%v err=%v", fi, serr)
	}
	if got := unixSocketInode(t, path); got != ino0 {
		t.Fatalf("inode after child1 exit = %d, want %d", got, ino0)
	}

	// Gap: a client connects while no daemon is running (systemd still holds
	// the listener); the connection queues in the backlog.
	gapConn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		t.Fatalf("gap dial: %v", err)
	}
	t.Cleanup(func() { _ = gapConn.Close() })
	_ = gapConn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(gapConn, "HELLO\r\n"); err != nil {
		t.Fatalf("gap HELLO write: %v", err)
	}

	// Child 2 starts with the same inherited socket and answers the queued
	// client; the path inode never changed.
	child2 := startActivatedChild(t, uln, path)
	child2.waitReady(t, 10*time.Second)
	line, err := bufio.NewReader(gapConn).ReadString('\n')
	if err != nil {
		t.Fatalf("queued gap client read: %v", err)
	}
	if got := strings.TrimSpace(line); got != "200 OK HELLO" {
		t.Fatalf("queued client reply = %q, want 200 OK HELLO", got)
	}
	helloOverUnix(t, path)
	if got := unixSocketInode(t, path); got != ino0 {
		t.Fatalf("inode after child2 start = %d, want %d", got, ino0)
	}
	child2.stop(t)
	if fi, serr := os.Lstat(path); serr != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket path removed when child2 exited: fi=%v err=%v", fi, serr)
	}
}

func TestActivatedListenerPathMismatchChild(t *testing.T) {
	dir := shortActDir(t)
	path := filepath.Join(dir, "real.sock")
	wrong := filepath.Join(dir, "other.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	uln := ln.(*net.UnixListener)
	uln.SetUnlinkOnClose(false)
	t.Cleanup(func() {
		_ = uln.Close()
		_ = os.Remove(path)
		_ = os.Remove(path + ".lock")
	})
	child := startActivatedChild(t, uln, wrong)
	err = child.waitExit(t, 5*time.Second)
	if err == nil {
		t.Fatalf("child with mismatched path exited 0; stderr:\n%s", child.stderr.String())
	}
	if !strings.Contains(child.stderr.String(), "inherited fd is bound to") {
		t.Errorf("child stderr = %q, want inherited-fd path mismatch", child.stderr.String())
	}
	if fi, serr := os.Lstat(path); serr != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("real socket path disturbed by mismatched child: fi=%v err=%v", fi, serr)
	}
}
