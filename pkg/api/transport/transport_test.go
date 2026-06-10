package transport_test

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"voicego/pkg/api/transport"
)

// mockTransport / mockListener / mockConn prove the transport interfaces are
// implementable AND can express the full FROZEN Phase 3 behaviour: UNIX/TCP/
// mTLS via Options.TLS, the plain-TCP policy + limits + idle timeout, and the
// mTLS cert-bound PeerInfo (CertID / DisplayName / AuditSerial) that keys the
// per-client limit.
type mockTransport struct {
	name string
	tls  bool
}

type mockListener struct {
	addr   string
	queue  []transport.Connection
	closed bool
}

type mockConn struct {
	io.ReadWriteCloser
	peer transport.PeerInfo
}

// Compile-time assertions: the mocks satisfy the three interfaces.
var (
	_ transport.Plugin     = (*mockTransport)(nil)
	_ transport.Listener   = (*mockListener)(nil)
	_ transport.Connection = (*mockConn)(nil)
)

func (m *mockTransport) Info() transport.Info {
	return transport.Info{
		Name: m.name,
		Caps: transport.Caps{TLS: m.tls, Stream: true},
	}
}

func (m *mockTransport) Listen(ctx context.Context, addr string, opts transport.Options) (transport.Listener, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l := &mockListener{addr: addr}
	// Synthesize one accepted connection whose identity reflects opts: a TLS
	// transport hands back a cert-bound PeerInfo; a plain one hands back only
	// the network peer.
	peer := transport.PeerInfo{NetworkAddr: "127.0.0.1:5555"}
	if opts.TLS != nil {
		peer.TLS = true
		peer.CertID = "deadbeefcafef00ddeadbeefcafef00d"
		peer.DisplayName = "alice"
		peer.AuditSerial = "01:ab:cd"
	}
	server, _ := net.Pipe()
	l.queue = append(l.queue, &mockConn{ReadWriteCloser: server, peer: peer})
	return l, nil
}

func (l *mockListener) Accept() (transport.Connection, error) {
	if l.closed {
		return nil, net.ErrClosed
	}
	if len(l.queue) == 0 {
		return nil, io.EOF
	}
	c := l.queue[0]
	l.queue = l.queue[1:]
	return c, nil
}

func (l *mockListener) Close() error { l.closed = true; return nil }
func (l *mockListener) Addr() string { return l.addr }

func (c *mockConn) PeerInfo() transport.PeerInfo { return c.peer }

func TestTransportPlugin_PlainListen(t *testing.T) {
	tr := &mockTransport{name: "tcp"}
	if tr.Info().Caps.TLS {
		t.Error("plain transport reports TLS=true")
	}

	opts := transport.Options{
		IdleTimeout:             time.Hour,
		IdleTimeoutSet:          true,
		MaxConnections:          1000,
		MaxConnectionsPerClient: 10,
		KeepAlive:               true,
		KeepAlivePeriod:         30 * time.Second,
		PlainPolicy:             "loopback_only",
		MaxFrameSize:            1 << 20,
	}
	l, err := tr.Listen(context.Background(), "127.0.0.1:6560", opts)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer l.Close()
	if l.Addr() != "127.0.0.1:6560" {
		t.Errorf("Addr = %q", l.Addr())
	}

	conn, err := l.Accept()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer conn.Close()

	pi := conn.PeerInfo()
	if pi.TLS {
		t.Error("plain connection reports TLS peer")
	}
	// For a plain peer the per-client key is the network address.
	if got := transport.ClientIdentity(pi); got != "127.0.0.1:5555" {
		t.Errorf("ClientIdentity(plain) = %q, want network addr", got)
	}
}

func TestTransportPlugin_MTLSCertIdentity(t *testing.T) {
	tr := &mockTransport{name: "tcp+tls", tls: true}
	if !tr.Info().Caps.TLS {
		t.Error("mTLS transport reports TLS=false")
	}

	opts := transport.Options{
		MaxConnectionsPerClient: 10,
		TLS: &transport.TLSConfig{
			ServerCertPath:     "/etc/voicego/server.crt",
			ServerKeyPath:      "/etc/voicego/server.key",
			CAPath:             "/etc/voicego/ca.crt",
			RevokedSerialsPath: "/etc/voicego/revoked.txt",
		},
	}
	l, err := tr.Listen(context.Background(), "0.0.0.0:6560", opts)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer l.Close()

	conn, err := l.Accept()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer conn.Close()

	pi := conn.PeerInfo()
	if !pi.TLS {
		t.Fatal("mTLS connection PeerInfo.TLS = false")
	}
	if pi.CertID == "" || pi.DisplayName == "" || pi.AuditSerial == "" {
		t.Errorf("cert-bound identity incomplete: %+v", pi)
	}
	// The load-bearing Phase 3 rule: the per-client limit keys on CertID, not
	// the network peer (so SET CLIENT_NAME cannot escape the bucket).
	if got := transport.ClientIdentity(pi); got != pi.CertID {
		t.Errorf("ClientIdentity(mTLS) = %q, want CertID %q", got, pi.CertID)
	}
}

func TestTransportPlugin_ListenHonoursContext(t *testing.T) {
	tr := &mockTransport{name: "unix"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tr.Listen(ctx, "/run/voicego.sock", transport.Options{}); err == nil {
		t.Error("Listen with a cancelled context returned nil error")
	}
}

func TestTransportPlugin_AcceptAfterClose(t *testing.T) {
	tr := &mockTransport{name: "unix"}
	l, err := tr.Listen(context.Background(), "/run/voicego.sock", transport.Options{})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	l.Close()
	if _, err := l.Accept(); err == nil {
		t.Error("Accept after Close returned nil error, want net.ErrClosed")
	}
}

func TestClientIdentity_PlainPrefersNetworkAddr(t *testing.T) {
	// A plain peer (TLS=false) keys on the network address even if a stray
	// CertID is set.
	pi := transport.PeerInfo{NetworkAddr: "@unix", TLS: false, CertID: "ignored"}
	if got := transport.ClientIdentity(pi); got != "@unix" {
		t.Errorf("ClientIdentity = %q, want @unix", got)
	}
}
