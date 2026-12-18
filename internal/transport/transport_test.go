package transport

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// dialAndEcho dials the transport's address, sends a byte, and confirms the
// accepted server-side conn receives it. Used by both transport tests so the
// listen/accept round-trip is exercised, not just the bind.
func dialAndEcho(t *testing.T, network, addr string, accept func() (net.Conn, error)) {
	t.Helper()

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	acceptCh := make(chan acceptResult, 1)
	go func() {
		c, err := accept()
		acceptCh <- acceptResult{conn: c, err: err}
	}()

	client, err := net.Dial(network, addr)
	if err != nil {
		t.Fatalf("dial %s %s: %v", network, addr, err)
	}
	defer client.Close()

	if _, err := io.WriteString(client, "ping"); err != nil {
		t.Fatalf("client write: %v", err)
	}

	select {
	case res := <-acceptCh:
		if res.err != nil {
			t.Fatalf("accept: %v", res.err)
		}
		defer res.conn.Close()
		buf := make([]byte, 4)
		if _, err := io.ReadFull(res.conn, buf); err != nil {
			t.Fatalf("server read: %v", err)
		}
		if string(buf) != "ping" {
			t.Fatalf("server read %q, want %q", buf, "ping")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("accept timed out")
	}
}

func TestUnix_ListenAcceptClose(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")

	tr := NewUnix(sock)
	if tr.Name() != "unix" {
		t.Fatalf("Name = %q, want unix", tr.Name())
	}
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	// Socket file must exist with 0600 perms.
	info, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat socket after Listen: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket perm = %o, want 0600", perm)
	}
	if tr.Addr() != sock {
		t.Fatalf("Addr = %q, want %q", tr.Addr(), sock)
	}

	dialAndEcho(t, "unix", sock, tr.Accept)

	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Socket file must be removed on Close.
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket file still present after Close (stat err = %v)", err)
	}
	// Second Close is a no-op.
	if err := tr.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Accept after Close returns net.ErrClosed.
	if _, err := tr.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept after Close err = %v, want net.ErrClosed", err)
	}
}

func TestUnix_RemovesStaleSocket(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")
	// Plant a real STALE socket at the socket path (a crashed previous run
	// leaves one: bound, then closed with unlink-on-close disabled). Listen
	// probes it, gets ECONNREFUSED, removes it and binds.
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("plant stale socket: %v", err)
	}
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatalf("close stale listener: %v", err)
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("planted stale socket missing: %v", err)
	}

	tr := NewUnix(sock)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen over stale socket: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	dialAndEcho(t, "unix", sock, tr.Accept)
}

func TestUnix_EmptyPath(t *testing.T) {
	tr := NewUnix("")
	if err := tr.Listen(t.Context()); err == nil {
		t.Fatal("Listen with empty path: want error, got nil")
	}
}

func TestUnix_AcceptBeforeListen(t *testing.T) {
	tr := NewUnix("/nonexistent/voicego.sock")
	if _, err := tr.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept before Listen err = %v, want net.ErrClosed", err)
	}
}

// loopbackPolicy is the admission policy the round-trip TCP tests use: the
// tests dial 127.0.0.1, so loopback_only admits them.
func loopbackPolicy(t *testing.T) PlainPolicy {
	t.Helper()
	p, err := NewPlainPolicy("loopback_only", nil)
	if err != nil {
		t.Fatalf("NewPlainPolicy: %v", err)
	}
	return p
}

func TestTCP_ListenAcceptClose(t *testing.T) {
	tr := NewTCP("127.0.0.1", 0, loopbackPolicy(t), nil) // ephemeral port
	if tr.Name() != "tcp" {
		t.Fatalf("Name = %q, want tcp", tr.Name())
	}
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	addr := tr.Addr()
	if _, _, err := net.SplitHostPort(addr); err != nil {
		t.Fatalf("Addr %q not host:port: %v", addr, err)
	}

	dialAndEcho(t, "tcp", addr, tr.Accept)

	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Second Close is a no-op.
	if err := tr.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Accept after Close returns net.ErrClosed.
	if _, err := tr.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept after Close err = %v, want net.ErrClosed", err)
	}
}

func TestTCP_InvalidConfig(t *testing.T) {
	cases := []struct {
		name string
		host string
		port int
	}{
		{"empty host", "", 6560},
		{"negative port", "127.0.0.1", -1},
		{"port too high", "127.0.0.1", 70000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewTCP(tc.host, tc.port, loopbackPolicy(t), nil)
			if err := tr.Listen(t.Context()); err == nil {
				_ = tr.Close()
				t.Fatalf("Listen(%q,%d): want error, got nil", tc.host, tc.port)
			}
		})
	}
}

func TestTCP_AcceptBeforeListen(t *testing.T) {
	tr := NewTCP("127.0.0.1", 6560, loopbackPolicy(t), nil)
	if _, err := tr.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept before Listen err = %v, want net.ErrClosed", err)
	}
}
