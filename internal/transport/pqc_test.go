package transport

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

// TestTLSTransport_PQCHybridKeyExchangeDefault proves that the mTLS server
// built from the default TLSManager config speaks the X25519MLKEM768 hybrid
// post-quantum key exchange (Go's default curve preference since Go 1.24, with
// additional ML-KEM hybrids in Go 1.26) to a default crypto/tls client over
// TLS 1.3, and that the negotiated connection still enforces full mTLS client
// authentication.
//
// The test uses only the ephemeral test PKI from newTestPKI: no live
// certs, keys, paths or daemons are touched.
//
// Note: GODEBUG=tlsmlkem=0 (or an explicit CurvePreferences override on the
// client) disables the hybrid groups in crypto/tls defaults; this test asserts
// the default posture and will fail if the process runs with tlsmlkem=0.
func TestTLSTransport_PQCHybridKeyExchangeDefault(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	// The production config must not override CurvePreferences: the hybrid
	// group comes from crypto/tls defaults, not a hard-coded list here.
	cfg := mgr.BuildServerTLSConfig()
	if len(cfg.CurvePreferences) != 0 {
		t.Fatalf("BuildServerTLSConfig set CurvePreferences=%v, want empty (crypto/tls defaults)", cfg.CurvePreferences)
	}

	// Observe the raw ClientHello without altering server behaviour: returning
	// nil, nil from GetConfigForClient keeps the original config in force.
	var (
		mu         sync.Mutex
		helloSeen  bool
		helloParam struct {
			curves   []tls.CurveID
			versions []uint16
		}
	)
	cfg.GetConfigForClient = func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		helloSeen = true
		helloParam.curves = slices.Clone(chi.SupportedCurves)
		helloParam.versions = slices.Clone(chi.SupportedVersions)
		mu.Unlock()
		return nil, nil
	}

	base := NewTCPNoPolicy("127.0.0.1", 0, logger)
	tr := NewTLSTransport(base, mgr, logger)
	// Install the observing config on the transport (same knobs as default).
	tr.cfg = cfg
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	clientCertPEM, clientKeyPEM, parsed := pki.mintLeaf(t, leafSpec{cn: "pqc-client"})
	clientCert, err := tls.X509KeyPair(clientCertPEM, clientKeyPEM)
	if err != nil {
		t.Fatalf("client X509KeyPair: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	acceptCh := make(chan acceptResult, 1)
	go func() {
		c, err := tr.Accept()
		acceptCh <- acceptResult{conn: c, err: err}
	}()

	// Default client curve preferences (none set): ServerName/certs/roots only.
	dialer := &tls.Dialer{Config: &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      roots,
		ServerName:   "localhost",
	}}
	clientConn, err := dialer.DialContext(t.Context(), "tcp", tr.Addr())
	if err != nil {
		t.Fatalf("dial TLS: %v", err)
	}
	defer clientConn.Close()

	var res acceptResult
	select {
	case res = <-acceptCh:
	case <-time.After(5 * time.Second):
		t.Fatal("Accept timed out")
	}
	if res.err != nil {
		t.Fatalf("Accept: %v", res.err)
	}
	defer res.conn.Close()

	// Server saw the ClientHello advertising the hybrid group over TLS 1.3.
	mu.Lock()
	seen := helloSeen
	curves := slices.Clone(helloParam.curves)
	versions := slices.Clone(helloParam.versions)
	mu.Unlock()
	if !seen {
		t.Fatal("GetConfigForClient was not invoked; no ClientHello observed")
	}
	if !slices.Contains(curves, tls.X25519MLKEM768) {
		t.Errorf("ClientHello SupportedCurves=%v, want %v (X25519MLKEM768)", curves, tls.X25519MLKEM768)
	}
	if !slices.Contains(versions, tls.VersionTLS13) {
		t.Errorf("ClientHello SupportedVersions=%v, want TLS 1.3 (%x)", versions, tls.VersionTLS13)
	}

	// Both ends actually negotiated TLS 1.3 with the hybrid group.
	clientState := clientConn.(*tls.Conn).ConnectionState()
	if clientState.Version != tls.VersionTLS13 {
		t.Errorf("client negotiated version %x, want TLS 1.3 (%x)", clientState.Version, tls.VersionTLS13)
	}
	if clientState.CurveID != tls.X25519MLKEM768 {
		t.Errorf("client negotiated CurveID=%v, want X25519MLKEM768 (%v)", clientState.CurveID, tls.X25519MLKEM768)
	}

	type stateReporter interface{ ConnectionState() tls.ConnectionState }
	serverState := res.conn.(stateReporter).ConnectionState()
	if serverState.Version != tls.VersionTLS13 {
		t.Errorf("server negotiated version %x, want TLS 1.3 (%x)", serverState.Version, tls.VersionTLS13)
	}
	if serverState.CurveID != tls.X25519MLKEM768 {
		t.Errorf("server negotiated CurveID=%v, want X25519MLKEM768 (%v)", serverState.CurveID, tls.X25519MLKEM768)
	}

	// Full mTLS auth still holds: the server verified the client chain and
	// exposes the same cert-bound identity as before.
	if len(serverState.VerifiedChains) == 0 {
		t.Fatal("server VerifiedChains is empty; client certificate was not verified")
	}
	wantCertID := certIDFromRaw(parsed.Raw)
	if got := ClientIdentity(res.conn); got != wantCertID {
		t.Errorf("ClientIdentity = %q, want cert_id %q", got, wantCertID)
	}
	id, ok := CertBoundIdentityOf(res.conn)
	if !ok || id.DisplayName != "pqc-client" || id.CertID != wantCertID {
		t.Errorf("CertBoundIdentityOf = %+v ok=%v, want CN pqc-client cert_id %q", id, ok, wantCertID)
	}

	// Data flows over the negotiated connection.
	go func() { _, _ = io.WriteString(clientConn, "pq") }()
	buf := make([]byte, 2)
	if _, err := io.ReadFull(res.conn, buf); err != nil {
		t.Fatalf("server read: %v", err)
	}
	if string(buf) != "pq" {
		t.Fatalf("server read %q, want pq", buf)
	}
}
