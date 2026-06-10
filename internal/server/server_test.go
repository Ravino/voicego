package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	"voicego/internal/transport"
	"voicego/internal/types"
)

// newUnixServer builds a server bound to a UNIX transport at sock and
// returns it. server.New calls the transport's Listen, so the socket is
// listening on return. Used by the server-package tests that previously
// created a bare net.Listener.
func newUnixServer(t *testing.T, ctx context.Context, sock string, disp *dispatch.Dispatcher) *Server {
	t.Helper()
	tr := transport.NewUnix(sock)
	srv, err := New(ctx, []Listener{NewListener(tr, Policy{})}, disp, types.NewAtomicIDSource(), slog.New(slog.DiscardHandler), defaultSettings(), 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv
}

// TestServer_ServeAcceptsAndCounts spins up a real UNIX listener, accepts
// two clients, drives HELLO+QUIT on each, and asserts ActiveSessions
// reports the live count. Then Shutdown joins both session goroutines.
func TestServer_ServeAcceptsAndCounts(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")

	disp := mustNewDispatcher(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = disp.Shutdown(ctx)
	})

	srv := newUnixServer(t, t.Context(), sock, disp)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(t.Context()) }()

	// Connect two clients.
	conns := make([]net.Conn, 2)
	for i := range conns {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		conns[i] = c
	}
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})

	// Wait until both sessions are registered.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && srv.ActiveSessions() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.ActiveSessions(); got != 2 {
		t.Fatalf("ActiveSessions=%d want 2", got)
	}

	// Drive HELLO+QUIT on each so the session exits cleanly.
	for i, c := range conns {
		if _, err := io.WriteString(c, "HELLO\r\nQUIT\r\n"); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// Serve goroutine should return promptly.
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}

	if got := srv.ActiveSessions(); got != 0 {
		t.Fatalf("ActiveSessions post-shutdown=%d want 0", got)
	}

	// Second Shutdown is a no-op.
	if err := srv.Shutdown(t.Context()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

// TestServer_ServeReturnsOnCtxCancel asserts cancelling the parent ctx
// causes Serve to return without error (the cancel-observer goroutine
// calls Shutdown which closes the listener).
func TestServer_ServeReturnsOnCtxCancel(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")

	disp := mustNewDispatcher(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = disp.Shutdown(ctx)
	})

	ctx, cancel := context.WithCancel(t.Context())
	srv := newUnixServer(t, ctx, sock, disp)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx) }()

	cancel()
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after ctx cancel")
	}
}

// TestIsExpectedReadErr exercises the predicate that classifies "going
// away" errors as debug-level rather than warn-level.
func TestIsExpectedReadErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"ErrClosed", net.ErrClosed, true},
		{"Canceled", context.Canceled, true},
		{"DeadlineExceeded", context.DeadlineExceeded, true},
		{"random", errors.New("random io"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isExpectedReadErr(tc.err); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

// TestServer_ShutdownClosesActiveSessions spins up the server, opens a
// long-lived client, and asserts Shutdown forcibly tears it down.
func TestServer_ShutdownClosesActiveSessions(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")

	disp := mustNewDispatcher(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = disp.Shutdown(ctx)
	})

	srv := newUnixServer(t, t.Context(), sock, disp)

	var serveWg sync.WaitGroup
	serveWg.Add(1)
	go func() {
		defer serveWg.Done()
		_ = srv.Serve(t.Context())
	}()

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && srv.ActiveSessions() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.ActiveSessions(); got == 0 {
		t.Fatal("ActiveSessions=0; session never registered")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	serveWg.Wait()
	if got := srv.ActiveSessions(); got != 0 {
		t.Fatalf("ActiveSessions=%d want 0", got)
	}
}
