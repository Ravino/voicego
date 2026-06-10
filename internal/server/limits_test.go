package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	"voicego/internal/types"
)

// queuedConnTransport is a fake transport.Transport that hands out
// pre-supplied net.Conn values (with test-controlled RemoteAddr) so the
// connection-limit logic can be driven deterministically without real
// sockets. After the queue drains, Accept blocks until Close.
type queuedConnTransport struct {
	connCh chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newQueuedConnTransport() *queuedConnTransport {
	return &queuedConnTransport{
		connCh: make(chan net.Conn, 64),
		closed: make(chan struct{}),
	}
}

func (q *queuedConnTransport) feed(c net.Conn) { q.connCh <- c }

func (q *queuedConnTransport) Listen(context.Context) error { return nil }

func (q *queuedConnTransport) Accept() (net.Conn, error) {
	select {
	case c := <-q.connCh:
		return c, nil
	case <-q.closed:
		return nil, net.ErrClosed
	}
}

func (q *queuedConnTransport) Close() error {
	q.once.Do(func() { close(q.closed) })
	return nil
}
func (q *queuedConnTransport) Name() string { return "fake" }
func (q *queuedConnTransport) Addr() string { return "fake" }

// pipeConn is a net.Conn (one half of net.Pipe) with a test-controlled
// RemoteAddr so identity() returns a chosen IP. The peer half is held so the
// session's reads block (the session stays alive until we close it or the
// server cancels it).
type pipeConn struct {
	net.Conn
	remote net.Addr
}

func (c pipeConn) RemoteAddr() net.Addr { return c.remote }

// newPipeConn returns the server-side conn (with remote addr) plus the
// client side so the test can close it to end the session.
func newPipeConn(ip string) (server pipeConn, client net.Conn) {
	s, c := net.Pipe()
	return pipeConn{Conn: s, remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 12345}}, c
}

// limitFixture wires a Server over a queuedConnTransport with the given
// policy, runs Serve, and tracks client conns for cleanup.
type limitFixture struct {
	srv     *Server
	tr      *queuedConnTransport
	disp    *dispatch.Dispatcher
	clients []net.Conn
}

func newLimitFixture(t *testing.T, policy Policy) *limitFixture {
	t.Helper()
	disp := mustNewDispatcher(t)
	tr := newQueuedConnTransport()
	srv, err := New(t.Context(), []Listener{NewListener(tr, policy)},
		disp, types.NewAtomicIDSource(), slog.New(slog.DiscardHandler), defaultSettings(), 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	go func() { _ = srv.Serve(t.Context()) }()
	f := &limitFixture{srv: srv, tr: tr, disp: disp}
	t.Cleanup(func() {
		for _, c := range f.clients {
			_ = c.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
	})
	return f
}

// connect feeds a new conn with the given peer IP into the transport and
// returns the client side (so the test can close it to free a slot).
func (f *limitFixture) connect(ip string) net.Conn {
	server, client := newPipeConn(ip)
	f.clients = append(f.clients, client)
	f.tr.feed(server)
	return client
}

func waitActive(t *testing.T, f *limitFixture, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if f.srv.activeOnTransport(0) == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("activeOnTransport(0) = %d, want %d", f.srv.activeOnTransport(0), want)
}

// TestServer_MaxConnections: N connections at the per-transport limit are
// admitted; the N+1th is rejected (no session). Closing one frees a slot so a
// fresh connection is then admitted (counter decrements).
func TestServer_MaxConnections(t *testing.T) {
	const limit = 3
	f := newLimitFixture(t, Policy{MaxConnections: limit, MaxConnectionsPerClient: 100})

	// Use distinct IPs so the per-client cap (100) never interferes.
	ips := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	for _, ip := range ips {
		f.connect(ip)
	}
	waitActive(t, f, limit)

	// N+1: must be rejected. The session count stays at limit.
	overflow := f.connect("10.0.0.4")
	// Give the accept loop a moment to process-and-reject.
	time.Sleep(100 * time.Millisecond)
	if got := f.srv.activeOnTransport(0); got != limit {
		t.Fatalf("after overflow connect, active = %d, want %d", got, limit)
	}
	// The rejected conn was closed by the server; a read should see EOF/err.
	_ = overflow.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1)
	if _, err := overflow.Read(buf); err == nil {
		t.Error("overflow conn read succeeded; expected server to have closed it")
	}

	// Free one slot by closing a client; the session exits and decrements.
	_ = f.clients[0].Close()
	waitActive(t, f, limit-1)

	// A fresh connection is now admitted.
	f.connect("10.0.0.5")
	waitActive(t, f, limit)
}

// TestServer_MaxConnectionsPerClient: a single client IP hits the per-client
// cap while a different IP still connects.
func TestServer_MaxConnectionsPerClient(t *testing.T) {
	const perClient = 2
	f := newLimitFixture(t, Policy{MaxConnections: 100, MaxConnectionsPerClient: perClient})

	// Same IP up to the per-client cap.
	f.connect("192.0.2.10")
	f.connect("192.0.2.10")
	waitActive(t, f, perClient)

	// Third from the SAME IP is rejected.
	f.connect("192.0.2.10")
	time.Sleep(100 * time.Millisecond)
	if got := f.srv.activeOnTransport(0); got != perClient {
		t.Fatalf("after per-client overflow, active = %d, want %d", got, perClient)
	}

	// A DIFFERENT IP is still admitted.
	f.connect("192.0.2.99")
	waitActive(t, f, perClient+1)
}

// TestServer_PerClientDecrementsOnExit: after a client at the per-client cap
// disconnects, the same IP can connect again (per-client counter decrements
// and the map entry is reclaimed).
func TestServer_PerClientDecrementsOnExit(t *testing.T) {
	const perClient = 1
	f := newLimitFixture(t, Policy{MaxConnections: 100, MaxConnectionsPerClient: perClient})

	first := f.connect("198.51.100.5")
	waitActive(t, f, 1)

	// Second from the same IP rejected.
	f.connect("198.51.100.5")
	time.Sleep(100 * time.Millisecond)
	if got := f.srv.activeOnTransport(0); got != 1 {
		t.Fatalf("active = %d, want 1 (per-client cap)", got)
	}

	// Close the first; the same IP can reconnect.
	_ = first.Close()
	waitActive(t, f, 0)
	f.connect("198.51.100.5")
	waitActive(t, f, 1)
}

// TestBoundTransport_AdmitRelease unit-tests the counter math directly,
// including the no-limit (0) case and the per-client map reclaim.
func TestBoundTransport_AdmitRelease(t *testing.T) {
	// admit/release exercise only the counters, never the listener, so a nil
	// listener is fine for this unit test.
	b := newBoundTransport(nil, "fake", Policy{
		MaxConnections: 2, MaxConnectionsPerClient: 1,
	})

	if ok, _ := b.admit("a"); !ok {
		t.Fatal("first admit(a) should succeed")
	}
	if ok, reason := b.admit("a"); ok || reason != "max_connections_per_client" {
		t.Fatalf("second admit(a) = ok %v reason %q, want false/per-client", ok, reason)
	}
	if ok, _ := b.admit("b"); !ok {
		t.Fatal("admit(b) within total cap should succeed")
	}
	if ok, reason := b.admit("c"); ok || reason != "max_connections" {
		t.Fatalf("admit(c) = ok %v reason %q, want false/max_connections", ok, reason)
	}
	// Release a, then a fresh a is admissible again.
	b.release("a")
	if got := b.activeCount(); got != 1 {
		t.Fatalf("activeCount after release = %d, want 1", got)
	}
	if ok, _ := b.admit("a"); !ok {
		t.Fatal("admit(a) after release should succeed")
	}

	// Zero limits = unlimited.
	z := newBoundTransport(nil, "fake", Policy{})
	for i := 0; i < 1000; i++ {
		if ok, _ := z.admit("x"); !ok {
			t.Fatalf("admit #%d should succeed under zero (unlimited) policy", i)
		}
	}
}

func TestIsIdleTimeout(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"deadline", context.DeadlineExceeded, true},
		{"closed", net.ErrClosed, false},
		{"random", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isIdleTimeout(tc.err); got != tc.want {
				t.Fatalf("isIdleTimeout(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
