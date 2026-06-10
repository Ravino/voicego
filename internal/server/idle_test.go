package server

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"voicego/internal/dispatch"
	"voicego/internal/transport"
	"voicego/internal/types"
)

// idleFixture wires a Server over a real loopback TCP transport (net.Pipe
// does not honour SetReadDeadline, so idle-timeout tests need a real socket)
// with the given idle timeout and a loopback-only plain policy.
type idleFixture struct {
	srv  *Server
	addr string
	disp *dispatch.Dispatcher
}

func newIdleFixture(t *testing.T, idle time.Duration) *idleFixture {
	t.Helper()
	disp := mustNewDispatcher(t)
	pol, err := transport.NewPlainPolicy("loopback_only", nil)
	if err != nil {
		t.Fatalf("NewPlainPolicy: %v", err)
	}
	tr := transport.NewTCP("127.0.0.1", 0, pol, slog.New(slog.DiscardHandler))
	srv, err := New(t.Context(), []Listener{NewListener(tr, Policy{IdleTimeout: idle, MaxConnections: 100, MaxConnectionsPerClient: 100})},
		disp, types.NewAtomicIDSource(), slog.New(slog.DiscardHandler), defaultSettings(), 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	go func() { _ = srv.Serve(t.Context()) }()
	f := &idleFixture{srv: srv, addr: tr.Addr(), disp: disp}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
	})
	return f
}

func (f *idleFixture) dial(t *testing.T) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", f.addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestSession_IdleTimeout_ClosesSilentConn: a silent connection is closed by
// the server ~after the idle timeout, via the clean idle path (the client's
// read returns EOF, not a forced reset before the timeout). The session
// goroutine drains (ActiveSessions returns to 0 — no goroutine leak).
func TestSession_IdleTimeout_ClosesSilentConn(t *testing.T) {
	const idle = 200 * time.Millisecond
	f := newIdleFixture(t, idle)
	c := f.dial(t)

	// Wait for the session to register.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && f.srv.ActiveSessions() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if f.srv.ActiveSessions() == 0 {
		t.Fatal("session never registered")
	}

	// Stay silent. The server must close us after ~idle. Read blocks until
	// the server closes the conn; it should not close meaningfully before
	// the timeout, and must close not long after.
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	buf := make([]byte, 1)
	_, err := c.Read(buf)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected the server to close the idle conn (read err)")
	}
	if elapsed < idle/2 {
		t.Errorf("idle conn closed too early after %v (idle=%v)", elapsed, idle)
	}
	if elapsed > idle+1500*time.Millisecond {
		t.Errorf("idle conn closed too late after %v (idle=%v)", elapsed, idle)
	}

	// Session goroutine must drain (no leak).
	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		if f.srv.ActiveSessions() == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := f.srv.ActiveSessions(); got != 0 {
		t.Fatalf("ActiveSessions after idle close = %d, want 0 (goroutine leak)", got)
	}
}

// TestSession_IdleTimeout_ActivityResets: a client that sends a command
// before the timeout keeps the session alive past one idle window; only after
// it goes silent does the server close it.
func TestSession_IdleTimeout_ActivityResets(t *testing.T) {
	const idle = 250 * time.Millisecond
	f := newIdleFixture(t, idle)
	c := f.dial(t)
	br := bufio.NewReader(c)

	// Send HELLO at ~half the idle window repeatedly for ~3 windows; the
	// session must stay alive (each HELLO resets the deadline).
	for i := 0; i < 4; i++ {
		time.Sleep(idle / 2)
		if _, err := io.WriteString(c, "HELLO\r\n"); err != nil {
			t.Fatalf("write HELLO #%d: %v", i, err)
		}
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := br.ReadString('\n'); err != nil {
			t.Fatalf("read HELLO reply #%d: %v (session closed despite activity)", i, err)
		}
	}

	// Now go silent; the server should close us after ~idle.
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	if _, err := br.ReadString('\n'); err == nil {
		t.Fatal("expected idle close after activity stopped")
	}
	if elapsed := time.Since(start); elapsed < idle/2 {
		t.Errorf("closed too early after %v (idle=%v)", elapsed, idle)
	}
}

// TestSession_IdleTimeout_ZeroNeverCloses: with idle_timeout = 0 a silent
// connection is NOT closed (infinite). We assert the conn stays open well past
// what any short timeout would allow.
func TestSession_IdleTimeout_ZeroNeverCloses(t *testing.T) {
	f := newIdleFixture(t, 0)
	c := f.dial(t)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && f.srv.ActiveSessions() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if f.srv.ActiveSessions() == 0 {
		t.Fatal("session never registered")
	}

	// Stay silent for 500ms; the conn must remain open (our own read
	// deadline fires, not the server closing us).
	_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	buf := make([]byte, 1)
	_, err := c.Read(buf)
	var ne net.Error
	if err == nil {
		t.Fatal("unexpected data on an idle infinite conn")
	}
	if !(asNetTimeout(err, &ne) && ne.Timeout()) {
		t.Fatalf("expected our own read-deadline timeout (server kept conn open), got %v", err)
	}
	if f.srv.ActiveSessions() != 1 {
		t.Fatalf("session closed under idle_timeout=0; ActiveSessions=%d", f.srv.ActiveSessions())
	}
}

func asNetTimeout(err error, ne *net.Error) bool {
	if e, ok := err.(net.Error); ok {
		*ne = e
		return true
	}
	return false
}
