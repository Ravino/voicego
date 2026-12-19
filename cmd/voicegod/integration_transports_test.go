// Phase 3.2 acceptance: the server drives more than one transport at once.
// This test brings up a server bound to BOTH a UNIX socket and a TCP port
// (ephemeral 127.0.0.1:0), connects a client over EACH, drives HELLO +
// SPEAK against the null engine + null sink, asserts the 225/701/702
// sequence arrives on both, then shuts down and confirms both transports
// are closed (further dials fail).
package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"voicego/internal/server"
	"voicego/internal/transport"
	"voicego/internal/types"

	_ "voicego/plugins/output/null"
)

// dialClientNet opens a fresh SSIP connection over an arbitrary
// network/address and wraps it in the same frame-reading machinery the
// UNIX-only dialClient uses, so the multi-transport test reuses
// expectCode/sendSpeak unchanged.
func dialClientNet(t *testing.T, network, addr string) *ssipClient {
	t.Helper()
	conn, err := net.Dial(network, addr)
	if err != nil {
		t.Fatalf("dial %s %s: %v", network, addr, err)
	}
	c := &ssipClient{
		conn:   conn,
		r:      bufio.NewReader(conn),
		frames: make(chan ssipFrame, 64),
		stop:   make(chan struct{}),
	}
	// Reader goroutine. Owner: test. Stop: conn close OR stop close.
	// Observation point: readFrames for-loop.
	go c.readFrames()
	t.Cleanup(func() {
		close(c.stop)
		_ = conn.Close()
	})
	c.subscribeAll(t)
	return c
}

// driveHelloSpeak runs HELLO + SPEAK and asserts the 200 ack and the
// 225/701/702 synth sequence all arrive. Used per-client so each transport
// is exercised end-to-end.
func driveHelloSpeak(t *testing.T, c *ssipClient, label string) {
	t.Helper()
	c.send(t, "HELLO")
	if _, err := c.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("[%s] HELLO reply: %v", label, err)
	}
	c.sendSpeak(t, "two transports")
	if _, err := c.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("[%s] SPEAK ack 225: %v", label, err)
	}
	if _, err := c.expectCode(t, 2*time.Second, 701); err != nil {
		t.Fatalf("[%s] BEGIN 701: %v", label, err)
	}
	if _, err := c.expectCode(t, 2*time.Second, 702); err != nil {
		t.Fatalf("[%s] END 702: %v", label, err)
	}
}

func TestIntegration_MultiTransport_UnixAndTCP(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	disp, sup := newStubDispatcher(t, defaultsNull.Engine)

	dir := t.TempDir()
	socketPath := filepath.Join(dir, "voicego.sock")
	unixTr := transport.NewUnix(socketPath)
	loopback, err := transport.NewPlainPolicy("loopback_only", nil)
	if err != nil {
		t.Fatalf("NewPlainPolicy: %v", err)
	}
	tcpTr := transport.NewTCP("127.0.0.1", 0, loopback, logger) // ephemeral port

	ctx := t.Context()
	srv, err := server.New(ctx, []server.Listener{
		server.NewListener(unixTr, server.Policy{}),
		server.NewListener(tcpTr, server.Policy{}),
	}, disp, types.NewAtomicIDSource(), logger, defaultsNull, 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx) }()

	// Confirm both transports report bound addresses.
	tcpAddr := tcpTr.Addr()
	if _, _, err := net.SplitHostPort(tcpAddr); err != nil {
		t.Fatalf("tcp Addr %q not host:port: %v", tcpAddr, err)
	}

	// Connect a client over EACH transport and drive HELLO + SPEAK.
	unixClient := dialClientNet(t, "unix", socketPath)
	tcpClient := dialClientNet(t, "tcp", tcpAddr)

	driveHelloSpeak(t, unixClient, "unix")
	driveHelloSpeak(t, tcpClient, "tcp")

	// Shut down: both transports must close and the accept loops drain.
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if dispErr := disp.Shutdown(shutCtx); dispErr != nil {
		t.Fatalf("dispatcher Shutdown: %v", dispErr)
	}

	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}

	// Both transports are closed: a fresh dial to each must fail.
	if c, err := net.DialTimeout("unix", socketPath, 500*time.Millisecond); err == nil {
		_ = c.Close()
		t.Error("unix transport still accepting after Shutdown")
	}
	if c, err := net.DialTimeout("tcp", tcpAddr, 500*time.Millisecond); err == nil {
		_ = c.Close()
		t.Error("tcp transport still accepting after Shutdown")
	}
}

// TestIntegration_MultiTransport_ShutdownDrainsBoth opens a client on each
// transport, leaves them connected (so both sessions are live), and asserts
// Shutdown drains both session goroutines within grace. This guards the
// N-transport Shutdown-all + WaitGroup drain path.
func TestIntegration_MultiTransport_ShutdownDrainsBoth(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	disp, sup := newStubDispatcher(t, defaultsNull.Engine)

	dir := t.TempDir()
	socketPath := filepath.Join(dir, "voicego.sock")
	loopback, err := transport.NewPlainPolicy("loopback_only", nil)
	if err != nil {
		t.Fatalf("NewPlainPolicy: %v", err)
	}
	srv, err := server.New(t.Context(),
		[]server.Listener{
			server.NewListener(transport.NewUnix(socketPath), server.Policy{}),
			server.NewListener(transport.NewTCP("127.0.0.1", 0, loopback, logger), server.Policy{}),
		},
		disp, types.NewAtomicIDSource(), logger, defaultsNull, 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})

	var serveWG sync.WaitGroup
	serveWG.Add(1)
	go func() { defer serveWG.Done(); _ = srv.Serve(t.Context()) }()

	tcpAddr := srv.Transports()[1].Addr
	_ = dialClientNet(t, "unix", socketPath)
	_ = dialClientNet(t, "tcp", tcpAddr)

	// Wait for both sessions to register.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && srv.ActiveSessions() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.ActiveSessions(); got != 2 {
		t.Fatalf("ActiveSessions = %d, want 2 (one per transport)", got)
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := disp.Shutdown(shutCtx); err != nil {
		t.Fatalf("dispatcher Shutdown: %v", err)
	}
	serveWG.Wait()
	if got := srv.ActiveSessions(); got != 0 {
		t.Fatalf("ActiveSessions post-shutdown = %d, want 0", got)
	}
}
