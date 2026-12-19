package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"voicego/internal/dispatch"
	"voicego/internal/transport"
	"voicego/internal/types"
)

type shutdownFixture struct {
	srv         *Server
	disp        *dispatch.Dispatcher
	router      *fakeRouter
	addr        string
	serveCancel context.CancelFunc
	serveErr    chan error
}

func newShutdownFixture(t *testing.T, idle time.Duration) *shutdownFixture {
	t.Helper()
	router, disp := mustNewDispatcherR(t)
	pol, err := transport.NewPlainPolicy("loopback_only", nil)
	if err != nil {
		t.Fatalf("NewPlainPolicy: %v", err)
	}
	tr := transport.NewTCP("127.0.0.1", 0, pol, slog.New(slog.DiscardHandler))
	logger := slog.New(slog.DiscardHandler)
	srv, err := New(t.Context(), []Listener{NewListener(tr, Policy{IdleTimeout: idle, MaxConnections: 100, MaxConnectionsPerClient: 100})},
		disp, types.NewAtomicIDSource(), logger, defaultSettings(), 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	serveCtx, serveCancel := context.WithCancel(t.Context())
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(serveCtx) }()
	select {
	case <-srv.Started():
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not signal Started()")
	}
	f := &shutdownFixture{
		srv: srv, disp: disp, router: router, addr: tr.Addr(),
		serveCancel: serveCancel, serveErr: serveErr,
	}
	t.Cleanup(func() {
		serveCancel()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = disp.Shutdown(ctx)
		_ = disp.CloseSinks(ctx)
	})
	return f
}

type wireClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func (f *shutdownFixture) dial(t *testing.T) *wireClient {
	t.Helper()
	c, err := net.DialTimeout("tcp", f.addr, time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &wireClient{conn: c, br: bufio.NewReader(c)}
}

type wireFrame struct {
	code int
	body string
}

func (c *wireClient) send(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(c.conn, line+"\r\n"); err != nil {
		t.Fatalf("send %q: %v", line, err)
	}
}

func (c *wireClient) sendSpeak(t *testing.T, text string) {
	t.Helper()
	if _, err := io.WriteString(c.conn, "SPEAK\r\n"+text+"\r\n.\r\n"); err != nil {
		t.Fatalf("sendSpeak: %v", err)
	}
}

func (c *wireClient) readFrame(t *testing.T, timeout time.Duration) (wireFrame, error) {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	line, err := c.br.ReadString('\n')
	if err != nil {
		return wireFrame{}, err
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) < 4 {
		return wireFrame{}, fmt.Errorf("short frame %q", line)
	}
	var code int
	if _, err := fmt.Sscanf(line[:3], "%d", &code); err != nil {
		return wireFrame{}, fmt.Errorf("bad frame %q: %w", line, err)
	}
	return wireFrame{code: code, body: line[4:]}, nil
}

func (f *shutdownFixture) waitSessions(t *testing.T, want int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if f.srv.ActiveSessions() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("ActiveSessions = %d, want %d within %s", f.srv.ActiveSessions(), want, within)
}

func TestServeReturnsErrorWhenListenerClosedWithoutShutdown(t *testing.T) {
	f := newShutdownFixture(t, 0)
	// Close the bound transport listener directly: accept loops exit without
	// StopAccepting/Shutdown, which Serve must report as an error.
	if err := f.srv.transports[0].ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	select {
	case err := <-f.serveErr:
		if err == nil {
			t.Fatal("Serve returned nil after unexpected listener close")
		}
		if !strings.Contains(err.Error(), "without shutdown") {
			t.Errorf("Serve err = %v, want unexpected-exit error", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after listener close")
	}
}

func TestServeCtxCancelOnlyStopsAccepting(t *testing.T) {
	f := newShutdownFixture(t, 0)
	wc := f.dial(t)
	wc.send(t, "HELLO")
	fr, err := wc.readFrame(t, 2*time.Second)
	if err != nil || fr.code != 200 {
		t.Fatalf("HELLO = %+v err=%v, want 200", fr, err)
	}
	// Serve's accept loops mark the transport alive shortly after Started().
	deadline := time.Now().Add(2 * time.Second)
	for !f.srv.Healthy() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if !f.srv.Healthy() {
		t.Fatal("Healthy() = false while Serve is running")
	}

	// Cancelling Serve's ctx must stop accepting only, not close live sessions.
	f.serveCancel()
	select {
	case err := <-f.serveErr:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after ctx cancel")
	}
	if f.srv.Healthy() {
		t.Error("Healthy() = true after Serve returned")
	}
	if got := f.srv.ActiveSessions(); got != 1 {
		t.Fatalf("ActiveSessions after Serve ctx cancel = %d, want 1 (session must stay alive)", got)
	}
	if c, derr := net.DialTimeout("tcp", f.addr, 200*time.Millisecond); derr == nil {
		_ = c.Close()
		t.Error("listener still accepting connections after StopAccepting")
	}
	// The existing session can still exchange commands.
	wc.send(t, "HELLO")
	fr, err = wc.readFrame(t, 2*time.Second)
	if err != nil || fr.code != 200 {
		t.Fatalf("HELLO after Serve cancel = %+v err=%v, want 200 (session was cancelled)", fr, err)
	}

	// Now the explicit Shutdown closes the session and the conn.
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	f.waitSessions(t, 0, 2*time.Second)
	if _, err := wc.readFrame(t, time.Second); err == nil {
		t.Fatal("session conn stayed open after Shutdown")
	}
}

func TestDrainSessionsClosesIdleAndStopsAccepting(t *testing.T) {
	f := newShutdownFixture(t, 0)
	wc := f.dial(t)
	wc.send(t, "HELLO")
	if fr, err := wc.readFrame(t, 2*time.Second); err != nil || fr.code != 200 {
		t.Fatalf("HELLO = %+v err=%v", fr, err)
	}
	f.waitSessions(t, 1, 2*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.srv.DrainSessions(ctx); err != nil {
		t.Fatalf("DrainSessions: %v", err)
	}
	f.waitSessions(t, 0, 2*time.Second)
	if _, err := wc.readFrame(t, time.Second); err == nil {
		t.Fatal("idle session conn stayed open after DrainSessions")
	}
	if c, err := net.DialTimeout("tcp", f.addr, 200*time.Millisecond); err == nil {
		_ = c.Close()
		t.Error("listener still accepting after DrainSessions")
	}
}

func TestDrainSessionsWaitsForActiveAndRejectsNewSpeak(t *testing.T) {
	f := newShutdownFixture(t, 0)
	f.router.client.gate.gate(true)
	wc := f.dial(t)
	wc.send(t, "HELLO")
	if fr, err := wc.readFrame(t, 2*time.Second); err != nil || fr.code != 200 {
		t.Fatalf("HELLO = %+v err=%v", fr, err)
	}
	wc.sendSpeak(t, "active")
	fr, err := wc.readFrame(t, 2*time.Second)
	if err != nil || fr.code != 230 {
		t.Fatalf("SPEAK first frame = %+v err=%v, want 230", fr, err)
	}
	// 225 is a multi-line reply: "225-<id>" continuation then "225 OK MESSAGE QUEUED".
	for i := 0; i < 2; i++ {
		fr, err = wc.readFrame(t, 2*time.Second)
		if err != nil || fr.code != 225 {
			t.Fatalf("SPEAK queued frame %d = %+v err=%v, want 225", i, fr, err)
		}
	}
	if !strings.Contains(fr.body, "OK MESSAGE QUEUED") {
		t.Fatalf("last 225 frame = %+v, want final OK MESSAGE QUEUED", fr)
	}

	// Active request in flight: the drain expires while waiting for it.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer shortCancel()
	if err := f.srv.DrainSessions(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DrainSessions with active request = %v, want DeadlineExceeded", err)
	}
	if got := f.srv.ActiveSessions(); got != 1 {
		t.Fatalf("ActiveSessions after timed-out drain = %d, want 1", got)
	}

	// New SPEAK during drain gets the synchronous clean error (230 then 502).
	wc.sendSpeak(t, "refused")
	fr, err = wc.readFrame(t, 2*time.Second)
	if err != nil || fr.code != 230 {
		t.Fatalf("draining SPEAK first frame = %+v err=%v, want 230", fr, err)
	}
	fr, err = wc.readFrame(t, 2*time.Second)
	if err != nil || fr.code != 502 || !strings.Contains(fr.body, "SERVER SHUTTING DOWN") {
		t.Fatalf("draining SPEAK reply = %+v err=%v, want 502 ERR SERVER SHUTTING DOWN", fr, err)
	}

	// Let the active request finish; a fresh drain now completes and closes the
	// session.
	f.router.client.gate.releaseAll()
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer drainCancel()
	if err := f.srv.DrainSessions(drainCtx); err != nil {
		t.Fatalf("DrainSessions after active finished: %v", err)
	}
	f.waitSessions(t, 0, 2*time.Second)
}
