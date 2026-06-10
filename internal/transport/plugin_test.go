package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"

	apitransport "voicego/pkg/api/transport"
)

// The real transport plugins satisfy the v2 transport.Plugin interface. These
// compile-time assertions are the contract guarantee for sub-phase 4.6: unix,
// tcp, and the two mTLS plugins all express the FROZEN Phase 3 behaviour behind
// the clean interface. (The plain Plugin/Listener/Connection mock lives in
// pkg/api/transport; here we assert the IN-PROCESS implementations.)
var (
	_ apitransport.Plugin = NewUnixPlugin(FactoryConfig{})
	_ apitransport.Plugin = NewTCPPlugin(FactoryConfig{})
	_ apitransport.Plugin = NewUnixMTLSPlugin(FactoryConfig{})
	_ apitransport.Plugin = NewTCPMTLSPlugin(FactoryConfig{})
)

// TestPlugin_Info checks each plugin's static Info (name + caps). The mTLS
// plugins report TLS=true; the plain ones false; all are stream transports.
func TestPlugin_Info(t *testing.T) {
	cases := []struct {
		name    string
		plugin  apitransport.Plugin
		wantNm  string
		wantTLS bool
	}{
		{"unix", NewUnixPlugin(FactoryConfig{}), "unix", false},
		{"tcp", NewTCPPlugin(FactoryConfig{}), "tcp", false},
		{"unix+tls", NewUnixMTLSPlugin(FactoryConfig{}), "unix+tls", true},
		{"tcp+tls", NewTCPMTLSPlugin(FactoryConfig{}), "tcp+tls", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := tc.plugin.Info()
			if info.Name != tc.wantNm {
				t.Errorf("Name = %q, want %q", info.Name, tc.wantNm)
			}
			if info.Caps.TLS != tc.wantTLS {
				t.Errorf("Caps.TLS = %v, want %v", info.Caps.TLS, tc.wantTLS)
			}
			if !info.Caps.Stream {
				t.Error("Caps.Stream = false, want true (all Phase 3 transports are streams)")
			}
		})
	}
}

// TestPlugin_UnixPlainPeerInfo binds the UNIX plugin, dials it, and asserts the
// accepted Connection's PeerInfo is a PLAIN peer (TLS=false) and that
// ClientIdentity falls back to the network address — the FROZEN plain-UNIX
// per-client-limit key ("@unix").
func TestPlugin_UnixPlainPeerInfo(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "voicego.sock")
	p := NewUnixPlugin(FactoryConfig{})

	ln, err := p.Listen(t.Context(), sock, apitransport.Options{})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	connBack := acceptOnePlugin(t, ln)

	client, err := net.Dial("unix", ln.Addr())
	if err != nil {
		t.Fatalf("dial unix: %v", err)
	}
	defer client.Close()

	conn := connBack.get(t)
	defer conn.Close()

	pi := conn.PeerInfo()
	if pi.TLS {
		t.Error("plain UNIX PeerInfo.TLS = true, want false")
	}
	if pi.CertID != "" {
		t.Errorf("plain UNIX PeerInfo.CertID = %q, want empty", pi.CertID)
	}
	// A UNIX peer has no IP-bearing RemoteAddr, so ClientIdentity degenerates to
	// the shared unixIdentity key (the FROZEN plain-UNIX behaviour).
	if got := apitransport.ClientIdentity(pi); got != unixIdentity {
		t.Errorf("ClientIdentity(plain unix) = %q, want %q", got, unixIdentity)
	}
}

// TestPlugin_TCPPlainPeerInfo binds the TCP plugin (loopback-only policy), dials
// from loopback, and asserts the accepted Connection's PeerInfo is a plain peer
// whose ClientIdentity is the loopback IP (the FROZEN plain-TCP per-client key).
func TestPlugin_TCPPlainPeerInfo(t *testing.T) {
	p := NewTCPPlugin(FactoryConfig{Logger: slog.New(slog.DiscardHandler)})

	ln, err := p.Listen(t.Context(), "127.0.0.1:0", apitransport.Options{PlainPolicy: "loopback_only"})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	connBack := acceptOnePlugin(t, ln)

	client, err := net.Dial("tcp", ln.Addr())
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer client.Close()

	conn := connBack.get(t)
	defer conn.Close()

	pi := conn.PeerInfo()
	if pi.TLS {
		t.Error("plain TCP PeerInfo.TLS = true, want false")
	}
	// NetworkAddr is the plain per-client-limit KEY: the peer IP only (no port),
	// matching FROZEN Phase 3 ClientIdentity so the limit buckets per-IP.
	if ip := net.ParseIP(pi.NetworkAddr); ip == nil || !ip.IsLoopback() {
		t.Errorf("PeerInfo.NetworkAddr = %q, want a loopback IP (no port)", pi.NetworkAddr)
	}
	if got := apitransport.ClientIdentity(pi); got != pi.NetworkAddr {
		t.Errorf("ClientIdentity(plain tcp) = %q, want peer IP %q", got, pi.NetworkAddr)
	}
}

// TestPlugin_TCPInvalidPolicyError proves an invalid plain policy surfaces as a
// Listen error (the policy is parsed per-Listen from Options).
func TestPlugin_TCPInvalidPolicyError(t *testing.T) {
	p := NewTCPPlugin(FactoryConfig{})
	_, err := p.Listen(t.Context(), "127.0.0.1:0", apitransport.Options{PlainPolicy: "bogus"})
	if err == nil {
		t.Fatal("Listen with invalid plain policy returned nil error")
	}
}

// TestPlugin_MTLSCertPeerInfo is the load-bearing 4.6 test: an mTLS plugin's
// accepted Connection carries the VERIFIED cert-bound PeerInfo (CertID /
// DisplayName / AuditSerial), and ClientIdentity keys on the CertID — NOT the
// network peer — so a per-client limit binds to the authenticated principal
// exactly as FROZEN Phase 3 does.
func TestPlugin_MTLSCertPeerInfo(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	p := NewTCPMTLSPlugin(FactoryConfig{Logger: logger, TLSManager: mgr})
	ln, err := p.Listen(t.Context(), "127.0.0.1:0", apitransport.Options{
		TLS: &apitransport.TLSConfig{CAPath: "ignored-baked-into-manager"},
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	connBack := acceptOnePlugin(t, ln)

	clientCertPEM, clientKeyPEM, leaf := pki.mintLeaf(t, leafSpec{cn: "alice-cert-cn"})
	clientCert, _ := tls.X509KeyPair(clientCertPEM, clientKeyPEM)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)

	dialer := &tls.Dialer{Config: &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      roots,
		ServerName:   "localhost",
		MinVersion:   tls.VersionTLS13,
	}}
	client, err := dialer.DialContext(t.Context(), "tcp", ln.Addr())
	if err != nil {
		t.Fatalf("dial TLS: %v", err)
	}
	defer client.Close()

	conn := connBack.get(t)
	defer conn.Close()

	pi := conn.PeerInfo()
	if !pi.TLS {
		t.Fatal("mTLS PeerInfo.TLS = false, want true")
	}
	wantCertID := certIDFromRaw(leaf.Raw)
	if pi.CertID != wantCertID {
		t.Errorf("PeerInfo.CertID = %q, want %q", pi.CertID, wantCertID)
	}
	if pi.DisplayName != "alice-cert-cn" {
		t.Errorf("PeerInfo.DisplayName = %q, want the leaf CN", pi.DisplayName)
	}
	if pi.AuditSerial != serialKey(leaf.SerialNumber) {
		t.Errorf("PeerInfo.AuditSerial = %q, want %q", pi.AuditSerial, serialKey(leaf.SerialNumber))
	}
	// The FROZEN per-client-limit rule: ClientIdentity is the CertID, not the
	// network peer (so SET CLIENT_NAME cannot escape the bucket).
	if got := apitransport.ClientIdentity(pi); got != wantCertID {
		t.Errorf("ClientIdentity(mTLS) = %q, want CertID %q", got, wantCertID)
	}

	// The underlying net.Conn is reachable for the session's deadline/addr
	// surface (the wrapped *tls.Conn whose Close deregisters the mTLS session).
	nc, ok := conn.(interface{ netConn() net.Conn })
	if !ok || nc.netConn() == nil {
		t.Error("mTLS conn does not expose its underlying net.Conn via netConn()")
	}
}

// TestPlugin_MTLSRequiresManager confirms an mTLS plugin built without a
// TLSManager fails its Listen rather than panicking.
func TestPlugin_MTLSRequiresManager(t *testing.T) {
	for _, p := range []apitransport.Plugin{
		NewUnixMTLSPlugin(FactoryConfig{}),
		NewTCPMTLSPlugin(FactoryConfig{}),
	} {
		addr := "/tmp/voicego-mtls-nomgr.sock"
		if p.Info().Name == "tcp+tls" {
			addr = "127.0.0.1:0"
		}
		if _, err := p.Listen(t.Context(), addr, apitransport.Options{}); !errors.Is(err, errMissingTLSManager) {
			t.Errorf("%s Listen without manager err = %v, want errMissingTLSManager", p.Info().Name, err)
		}
	}
}

// TestPlugin_ListenHonoursContext proves a cancelled context fails Listen before
// any socket is bound.
func TestPlugin_ListenHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := NewUnixPlugin(FactoryConfig{})
	if _, err := p.Listen(ctx, filepath.Join(t.TempDir(), "x.sock"), apitransport.Options{}); err == nil {
		t.Error("Listen with a cancelled context returned nil error")
	}
}

// TestPlugin_AcceptAfterClose proves Accept after Close returns net.ErrClosed
// through the listener adapter.
func TestPlugin_AcceptAfterClose(t *testing.T) {
	p := NewUnixPlugin(FactoryConfig{})
	ln, err := p.Listen(t.Context(), filepath.Join(t.TempDir(), "x.sock"), apitransport.Options{})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Close err = %v, want net.ErrClosed", err)
	}
}

// TestPlugin_PassthroughForTransport proves PluginForTransport wraps an
// already-constructed Phase 3 transport, deriving Info from its Name/TLS shape.
func TestPlugin_PassthroughForTransport(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)

	plainP := PluginForTransport(NewUnix("/tmp/x.sock"))
	if plainP.Info().Name != "unix" || plainP.Info().Caps.TLS {
		t.Errorf("plain passthrough Info = %+v, want unix/TLS=false", plainP.Info())
	}

	tlsP := PluginForTransport(NewTLSTransport(NewTCPNoPolicy("127.0.0.1", 0, nil), mgr, nil))
	if tlsP.Info().Name != "tcp+tls" || !tlsP.Info().Caps.TLS {
		t.Errorf("tls passthrough Info = %+v, want tcp+tls/TLS=true", tlsP.Info())
	}
}

// acceptOnePlugin runs ln.Accept on a goroutine and returns a handle the test reads
// once the dial completes, so Accept never blocks the test thread.
func acceptOnePlugin(t *testing.T, ln apitransport.Listener) *acceptHandle {
	t.Helper()
	h := &acceptHandle{ch: make(chan acceptRes, 1)}
	go func() {
		c, err := ln.Accept()
		h.ch <- acceptRes{conn: c, err: err}
	}()
	return h
}

type acceptRes struct {
	conn apitransport.Connection
	err  error
}

type acceptHandle struct{ ch chan acceptRes }

func (h *acceptHandle) get(t *testing.T) apitransport.Connection {
	t.Helper()
	select {
	case r := <-h.ch:
		if r.err != nil {
			t.Fatalf("Accept: %v", r.err)
		}
		return r.conn
	case <-time.After(5 * time.Second):
		t.Fatal("Accept timed out")
		return nil
	}
}
