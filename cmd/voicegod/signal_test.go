package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	goruntime "voicego/internal/runtime"
)

type signalLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *signalLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *signalLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSIGHUPHandlerNonMTLSLogsAndSurvives(t *testing.T) {
	var logs signalLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	stop := startSIGHUPHandler(context.Background(), logger, nil)
	defer stop()

	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "SIGHUP ignored (mTLS disabled)") {
		if time.Now().After(deadline) {
			t.Fatalf("SIGHUP was not handled/logged; logs: %s", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSIGHUPHandlerMTLSCallsReload(t *testing.T) {
	called := make(chan struct{}, 1)
	stop := startSIGHUPHandler(context.Background(), slog.New(slog.DiscardHandler), func() {
		called <- struct{}{}
	})
	defer stop()

	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("SIGHUP did not invoke the mTLS reload callback")
	}
}

// TestRunSIGHUPWithoutMTLSKeepsServing proves the daemon installs SIGHUP
// handling even when mTLS is disabled: a SIGHUP to the process must not
// terminate it, and a new client still gets a HELLO reply afterwards.
func TestRunSIGHUPWithoutMTLSKeepsServing(t *testing.T) {
	dir := shortActDir(t)
	rootPath := writeRunConfigWithEngine(t, dir, "mode = \"silence\"\nmin_duration = \"10ms\"\n")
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

	// The socket is bound during server.New, before run() installs the SIGHUP
	// handler. runtime.json is published only after the reload worker/SIGHUP
	// handling is installed, so wait for it before signalling ourselves: a
	// SIGHUP arriving in that window hits the default disposition and kills
	// the test binary.
	paths, err := goruntime.ResolvePaths()
	if err != nil {
		t.Fatalf("ResolvePaths: %v", err)
	}
	rtPath := paths.RuntimeFile()
	if rtPath == "" {
		t.Fatal("runtime.json path is empty")
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		_, statErr := os.Stat(rtPath)
		if statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runtime.json never published: %v", statErr)
		}
		select {
		case err := <-done:
			t.Fatalf("run exited before publishing runtime.json: %v", err)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}

	// SIGHUP to our own process while run() has its handler installed.
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	client := dialUnixClient(t, sockPath)
	client.send(t, "HELLO")
	if _, err := client.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("HELLO after SIGHUP: %v", err)
	}

	sigCh <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error after SIGHUP+SIGTERM: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("run did not exit after SIGTERM")
	}
}
