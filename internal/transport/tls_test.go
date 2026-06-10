package transport

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestManager builds a TLSManager from a freshly minted PKI + server cert,
// writing the cert/key/CA (and optional revoked) files under a temp dir.
// Returns the manager and the temp dir so a test can rewrite files for the
// hotload path.
func newTestManager(t *testing.T, pki *testPKI, revoked []byte, logger *slog.Logger) (*TLSManager, string, string) {
	t.Helper()
	dir := t.TempDir()
	certPEM, keyPEM := pki.serverCert(t)
	certPath := writeTempFile(t, dir, "server.crt", certPEM)
	keyPath := writeTempFile(t, dir, "server.key", keyPEM)
	caPath := writeTempFile(t, dir, "ca.crt", pki.caCertPEM)
	revokedPath := ""
	if revoked != nil {
		revokedPath = writeTempFile(t, dir, "revoked.txt", revoked)
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	mgr, err := NewTLSManager(TLSManagerConfig{
		CertPath:    certPath,
		KeyPath:     keyPath,
		CAPath:      caPath,
		RevokedPath: revokedPath,
		AutoReload:  false,
	}, logger)
	if err != nil {
		t.Fatalf("NewTLSManager: %v", err)
	}
	return mgr, dir, revokedPath
}

func TestBuildServerTLSConfig_Knobs(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)
	cfg := mgr.BuildServerTLSConfig()

	if cfg.MinVersion != tls.VersionTLS13 {
		t.Errorf("MinVersion = %x, want TLS 1.3 (%x)", cfg.MinVersion, tls.VersionTLS13)
	}
	if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Errorf("ClientAuth = %v, want RequireAndVerifyClientCert", cfg.ClientAuth)
	}
	if cfg.ClientCAs == nil {
		t.Error("ClientCAs is nil, want the loaded CA pool")
	}
	if cfg.GetCertificate == nil {
		t.Error("GetCertificate not wired")
	}
	if cfg.VerifyConnection == nil {
		t.Error("VerifyConnection not wired")
	}
	if cfg.VerifyPeerCertificate != nil {
		t.Error("VerifyPeerCertificate must NOT be set (point 3: default verification must run)")
	}
	if cfg.SessionTicketsDisabled {
		t.Error("SessionTicketsDisabled must stay false (point 6)")
	}
	if len(cfg.CipherSuites) != 0 {
		t.Error("CipherSuites must be empty (point 1: TLS 1.3 suites are runtime-fixed)")
	}

	// GetCertificate returns the live cert.
	got, err := cfg.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	if got == nil || len(got.Certificate) == 0 {
		t.Fatal("GetCertificate returned an empty certificate")
	}
}

// loopbackPair returns a connected pair of TCP conns over 127.0.0.1. Unlike
// net.Pipe, a real socket buffers, so TLS error-path alert records can be
// written without the server deadlocking on a client that has stopped reading
// (which is exactly what happens on a rejected handshake). The caller closes
// both conns.
func loopbackPair(t *testing.T) (server net.Conn, client net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("loopbackPair listen: %v", err)
	}
	defer ln.Close()

	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := ln.Accept()
		ch <- res{c, err}
	}()
	client, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("loopbackPair dial: %v", err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatalf("loopbackPair accept: %v", r.err)
	}
	return r.c, client
}

// handshakeOverPipe runs an in-memory tls.Server/tls.Client handshake over a
// loopback TCP pair using the manager's server config and the supplied client
// cert. Returns the server-side handshake error (nil on success). Both the
// client and server handshakes run on goroutines and are joined so a rejected
// handshake's alert write does not block.
func handshakeOverPipe(t *testing.T, mgr *TLSManager, clientCertPEM, clientKeyPEM []byte, caPEM []byte) error {
	t.Helper()
	srvConn, cliConn := loopbackPair(t)
	defer srvConn.Close()
	defer cliConn.Close()

	server := tls.Server(srvConn, mgr.BuildServerTLSConfig())

	clientCert, err := tls.X509KeyPair(clientCertPEM, clientKeyPEM)
	if err != nil {
		t.Fatalf("client X509KeyPair: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	client := tls.Client(cliConn, &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      roots,
		ServerName:   "localhost",
		MinVersion:   tls.VersionTLS13,
	})

	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- server.Handshake()
		_ = server.Close()
	}()
	cliErrCh := make(chan error, 1)
	go func() {
		cliErrCh <- client.Handshake()
		_ = client.Close()
	}()

	srvErr := <-srvErrCh
	<-cliErrCh
	return srvErr
}

func TestVerifyConnection_ValidClientAccepted(t *testing.T) {
	pki := newTestPKI(t)
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	clientCert, clientKey, parsed := pki.mintLeaf(t, leafSpec{cn: "good-client", dnsSANs: []string{"client.example"}})
	if err := handshakeOverPipe(t, mgr, clientCert, clientKey, pki.caCertPEM); err != nil {
		t.Fatalf("valid client handshake failed: %v", err)
	}
	// Audit log records the accept with serial + CN.
	logged := buf.String()
	if !strings.Contains(logged, "handshake accepted") {
		t.Errorf("expected accept audit log, got: %s", logged)
	}
	if !strings.Contains(logged, serialKey(parsed.SerialNumber)) {
		t.Errorf("accept audit log missing serial %s: %s", serialKey(parsed.SerialNumber), logged)
	}
	if !strings.Contains(logged, "good-client") {
		t.Errorf("accept audit log missing CN: %s", logged)
	}
}

func TestVerifyConnection_RevokedClientRejected(t *testing.T) {
	pki := newTestPKI(t)
	serial := randomSerial(t)
	revokedFile := []byte(serialKey(serial) + "\n")
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	mgr, _, _ := newTestManager(t, pki, revokedFile, logger)

	clientCert, clientKey, _ := pki.mintLeaf(t, leafSpec{cn: "revoked-client", serial: serial})
	err := handshakeOverPipe(t, mgr, clientCert, clientKey, pki.caCertPEM)
	if err == nil {
		t.Fatal("revoked client handshake should fail, got nil error")
	}
	logged := buf.String()
	if !strings.Contains(logged, "handshake rejected") || !strings.Contains(logged, "revoked") {
		t.Errorf("expected reject audit log with reason=revoked, got: %s", logged)
	}
	if !strings.Contains(logged, serialKey(serial)) {
		t.Errorf("reject audit log missing serial: %s", logged)
	}
}

func TestHandshake_ExpiredClientRejected(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)
	clientCert, clientKey, _ := pki.mintLeaf(t, leafSpec{
		cn:        "expired-client",
		notBefore: time.Now().Add(-48 * time.Hour),
		notAfter:  time.Now().Add(-24 * time.Hour),
	})
	if err := handshakeOverPipe(t, mgr, clientCert, clientKey, pki.caCertPEM); err == nil {
		t.Fatal("expired client handshake should fail (default verifier), got nil")
	}
}

func TestHandshake_WrongCAClientRejected(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)
	// Client signed by the OTHER CA, not in the server's pool.
	clientCert, clientKey, _ := pki.mintLeaf(t, leafSpec{
		cn:       "wrong-ca-client",
		signWith: pki.otherCACert,
		signKey:  pki.otherCAKey,
	})
	if err := handshakeOverPipe(t, mgr, clientCert, clientKey, pki.caCertPEM); err == nil {
		t.Fatal("wrong-CA client handshake should fail, got nil")
	}
}

func TestHandshake_NoClientCertRejected(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)

	srvConn, cliConn := loopbackPair(t)
	defer srvConn.Close()
	defer cliConn.Close()

	server := tls.Server(srvConn, mgr.BuildServerTLSConfig())
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)
	// Client presents NO certificate.
	client := tls.Client(cliConn, &tls.Config{
		RootCAs:    roots,
		ServerName: "localhost",
		MinVersion: tls.VersionTLS13,
	})

	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- server.Handshake()
		_ = server.Close()
	}()
	cliErrCh := make(chan error, 1)
	go func() {
		cliErrCh <- client.Handshake()
		_ = client.Close()
	}()
	srvErr := <-srvErrCh
	<-cliErrCh
	if srvErr == nil {
		t.Fatal("no-client-cert handshake should fail under RequireAndVerifyClientCert, got nil")
	}
}

// TestHotload_AtomicCertSwap proves a new handshake after a cert swap presents
// the new cert. We capture the cert serial GetCertificate returns before and
// after a reload that writes a brand-new server cert pair to the same paths.
func TestHotload_AtomicCertSwap(t *testing.T) {
	pki := newTestPKI(t)
	mgr, dir, _ := newTestManager(t, pki, nil, nil)

	before, err := mgr.BuildServerTLSConfig().GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate before: %v", err)
	}
	beforeLeaf, err := x509.ParseCertificate(before.Certificate[0])
	if err != nil {
		t.Fatalf("parse before leaf: %v", err)
	}

	// Mint a NEW server cert pair (different serial) and overwrite the files.
	newCertPEM, newKeyPEM, newLeaf := pki.mintLeaf(t, leafSpec{
		cn:  "voicego-server-rotated",
		eku: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	writeTempFile(t, dir, "server.crt", newCertPEM)
	writeTempFile(t, dir, "server.key", newKeyPEM)

	mgr.reloadCert()

	after, err := mgr.BuildServerTLSConfig().GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate after: %v", err)
	}
	afterLeaf, err := x509.ParseCertificate(after.Certificate[0])
	if err != nil {
		t.Fatalf("parse after leaf: %v", err)
	}

	if beforeLeaf.SerialNumber.Cmp(afterLeaf.SerialNumber) == 0 {
		t.Fatal("cert serial unchanged after reload; swap did not take effect")
	}
	if afterLeaf.SerialNumber.Cmp(newLeaf.SerialNumber) != 0 {
		t.Fatalf("after reload serial = %s, want new cert serial %s",
			afterLeaf.SerialNumber, newLeaf.SerialNumber)
	}
}

// TestHotload_FailedReloadKeepsOld proves a broken reload (mismatched pair)
// keeps the previously-loaded cert and does not crash.
func TestHotload_FailedReloadKeepsOld(t *testing.T) {
	pki := newTestPKI(t)
	mgr, dir, _ := newTestManager(t, pki, nil, nil)

	before, _ := mgr.BuildServerTLSConfig().GetCertificate(&tls.ClientHelloInfo{})
	beforeLeaf, _ := x509.ParseCertificate(before.Certificate[0])

	// Overwrite the key file with a NON-matching key (a fresh leaf's key),
	// leaving the old cert. tls.X509KeyPair will reject the mismatch.
	_, mismatchedKey := pki.serverCert(t)
	writeTempFile(t, dir, "server.key", mismatchedKey)

	mgr.reloadCert() // must log + keep old, not panic

	after, err := mgr.BuildServerTLSConfig().GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate after failed reload: %v", err)
	}
	afterLeaf, _ := x509.ParseCertificate(after.Certificate[0])
	if beforeLeaf.SerialNumber.Cmp(afterLeaf.SerialNumber) != 0 {
		t.Fatal("failed reload changed the cert; must keep the old one")
	}
}

// TestRevokedReload_ClosesLiveSession registers a fake active session with
// serial S, reloads a revoked set containing S, and asserts the session's
// close hook fired (point 2). We use a real *tls.Conn over a net.Pipe so the
// closeRevoked path (write best-effort line + Close) runs against a live conn.
func TestRevokedReload_ClosesLiveSession(t *testing.T) {
	pki := newTestPKI(t)
	dir := t.TempDir()
	certPEM, keyPEM := pki.serverCert(t)
	certPath := writeTempFile(t, dir, "server.crt", certPEM)
	keyPath := writeTempFile(t, dir, "server.key", keyPEM)
	caPath := writeTempFile(t, dir, "ca.crt", pki.caCertPEM)
	revokedPath := writeTempFile(t, dir, "revoked.txt", nil) // empty initially

	logger := slog.New(slog.DiscardHandler)
	mgr, err := NewTLSManager(TLSManagerConfig{
		CertPath: certPath, KeyPath: keyPath, CAPath: caPath, RevokedPath: revokedPath,
	}, logger)
	if err != nil {
		t.Fatalf("NewTLSManager: %v", err)
	}

	serial := randomSerial(t)
	serialHex := serialKey(serial)

	// Complete a real handshake so the session's *tls.Conn is live; then
	// closeRevoked's best-effort write + Close runs against an established
	// conn (a real loopback socket buffers, so no alert/write deadlock).
	srvConn, cliConn := loopbackPair(t)
	defer cliConn.Close()

	clientCertPEM, clientKeyPEM, _ := pki.mintLeaf(t, leafSpec{cn: "live-client", serial: serial})
	clientCert, _ := tls.X509KeyPair(clientCertPEM, clientKeyPEM)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)

	tc := tls.Server(srvConn, mgr.BuildServerTLSConfig())
	client := tls.Client(cliConn, &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      roots, ServerName: "localhost", MinVersion: tls.VersionTLS13,
	})
	hsErr := make(chan error, 1)
	go func() { hsErr <- tc.Handshake() }()
	if err := client.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-hsErr; err != nil {
		t.Fatalf("server handshake: %v", err)
	}

	sess := newTLSSession(tc, CertBoundIdentity{AuditSerial: serialHex}, serial, "test-peer")
	mgr.registerSession(sess)

	// Client keeps reading so the revoked-close best-effort write is consumed;
	// the read returns io.EOF once the server closes the conn — our signal
	// that the close hook fired.
	clientClosed := make(chan struct{})
	go func() {
		defer close(clientClosed)
		_, _ = io.Copy(io.Discard, client)
	}()

	// Rewrite the revoked file to include S, then reload.
	if err := writeFile(revokedPath, []byte(serialHex+"\n")); err != nil {
		t.Fatalf("rewrite revoked: %v", err)
	}
	mgr.reloadRevoked()

	select {
	case <-clientClosed:
		// Server closed the conn → the close-on-revoke hook fired.
	case <-time.After(3 * time.Second):
		t.Fatal("session conn not closed after revoked reload; close hook did not fire")
	}
}

func TestClientIdentity_TLSReturnsCertID(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)

	// Run a real handshake so the *tls.Conn carries a peer cert, then wrap it
	// the way the transport does and assert ClientIdentity returns the cert_id
	// (hex(sha256(cert.Raw)[:16])), NOT the serial (3.3.5).
	srvConn, cliConn := net.Pipe()
	defer srvConn.Close()
	defer cliConn.Close()

	clientCertPEM, clientKeyPEM, parsed := pki.mintLeaf(t, leafSpec{cn: "id-client"})
	clientCert, _ := tls.X509KeyPair(clientCertPEM, clientKeyPEM)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)

	server := tls.Server(srvConn, mgr.BuildServerTLSConfig())
	client := tls.Client(cliConn, &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      roots,
		ServerName:   "localhost",
		MinVersion:   tls.VersionTLS13,
	})

	doneCh := make(chan error, 1)
	go func() { doneCh <- server.Handshake() }()
	if err := client.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-doneCh; err != nil {
		t.Fatalf("server handshake: %v", err)
	}

	wantCertID := certIDFromRaw(parsed.Raw)
	// Wrap as the transport does.
	id := certBoundIdentityFromCert(parsed)
	wrapped := &tlsConn{Conn: server, sess: newTLSSession(server, id, parsed.SerialNumber, "peer"), mgr: mgr}
	got := ClientIdentity(wrapped)
	if got != wantCertID {
		t.Errorf("ClientIdentity(tls) = %q, want cert_id %q", got, wantCertID)
	}
	// cert_id must be a 32-hex-char string and must NOT equal the serial.
	if len(got) != 32 {
		t.Errorf("cert_id length = %d, want 32 hex chars", len(got))
	}
	if got == serialKey(parsed.SerialNumber) {
		t.Errorf("cert_id must not equal serial %q", serialKey(parsed.SerialNumber))
	}
}

// (The plain-TCP and UNIX ClientIdentity branches are covered by
// TestClientIdentity in policy_test.go; here we only add the TLS cert_id branch
// in TestClientIdentity_TLSReturnsCertID above.)

// TestNewTLSManager_MissingCertFatal proves a missing cert/key/CA is fatal at
// construction (point 5).
func TestNewTLSManager_MissingCertFatal(t *testing.T) {
	pki := newTestPKI(t)
	dir := t.TempDir()
	caPath := writeTempFile(t, dir, "ca.crt", pki.caCertPEM)

	cases := []struct {
		name string
		cfg  TLSManagerConfig
	}{
		{"missing cert", TLSManagerConfig{CertPath: "/no/cert", KeyPath: "/no/key", CAPath: caPath}},
		{"empty cert path", TLSManagerConfig{CertPath: "", KeyPath: "/k", CAPath: caPath}},
		{"empty ca path", TLSManagerConfig{CertPath: "/c", KeyPath: "/k", CAPath: ""}},
		{"missing ca", TLSManagerConfig{CertPath: "/no/cert", KeyPath: "/no/key", CAPath: "/no/ca"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewTLSManager(tc.cfg, nil); err == nil {
				t.Fatal("want error, got nil")
			}
		})
	}
}

// TestNewTLSManager_MissingRevokedWarnsEmpty proves a missing revoked file at
// startup is NOT fatal: the manager constructs with an empty revoked set
// (point 5).
func TestNewTLSManager_MissingRevokedWarnsEmpty(t *testing.T) {
	pki := newTestPKI(t)
	dir := t.TempDir()
	certPEM, keyPEM := pki.serverCert(t)
	certPath := writeTempFile(t, dir, "server.crt", certPEM)
	keyPath := writeTempFile(t, dir, "server.key", keyPEM)
	caPath := writeTempFile(t, dir, "ca.crt", pki.caCertPEM)

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	mgr, err := NewTLSManager(TLSManagerConfig{
		CertPath: certPath, KeyPath: keyPath, CAPath: caPath,
		RevokedPath: "/nonexistent/revoked.txt",
	}, logger)
	if err != nil {
		t.Fatalf("missing revoked must not be fatal: %v", err)
	}
	if mgr.revoked.Load().len() != 0 {
		t.Error("revoked set should be empty when file missing")
	}
	if !strings.Contains(buf.String(), "revoked file unreadable at startup") {
		t.Errorf("expected startup WARN about missing revoked file, got: %s", buf.String())
	}
}

// TestReload_SIGHUPPath exercises Reload (the SIGHUP entry point) reloading
// both cert and revoked in one call.
func TestReload_SIGHUPPath(t *testing.T) {
	pki := newTestPKI(t)
	mgr, dir, revokedPath := newTestManager(t, pki, []byte("# empty\n"), nil)

	serial := randomSerial(t)
	if err := writeFile(revokedPath, []byte(serialKey(serial)+"\n")); err != nil {
		t.Fatalf("write revoked: %v", err)
	}
	// Rotate the server cert too.
	newCertPEM, newKeyPEM, newLeaf := pki.mintLeaf(t, leafSpec{cn: "rot", eku: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	writeTempFile(t, dir, "server.crt", newCertPEM)
	writeTempFile(t, dir, "server.key", newKeyPEM)

	mgr.Reload()

	if !mgr.revoked.Load().contains(serial) {
		t.Error("SIGHUP reload did not pick up the revoked serial")
	}
	got, _ := mgr.BuildServerTLSConfig().GetCertificate(&tls.ClientHelloInfo{})
	leaf, _ := x509.ParseCertificate(got.Certificate[0])
	if leaf.SerialNumber.Cmp(newLeaf.SerialNumber) != 0 {
		t.Error("SIGHUP reload did not rotate the cert")
	}
}

// TestReloadRevoked_FailureKeepsLastGood proves that a revoked-file that
// vanishes between loads keeps the last-good set (point 5).
func TestReloadRevoked_FailureKeepsLastGood(t *testing.T) {
	pki := newTestPKI(t)
	serial := randomSerial(t)
	mgr, _, revokedPath := newTestManager(t, pki, []byte(serialKey(serial)+"\n"), nil)
	if !mgr.revoked.Load().contains(serial) {
		t.Fatal("initial revoked set missing serial")
	}
	// Remove the file, then reload: must keep the last-good set.
	if err := removeFile(revokedPath); err != nil {
		t.Fatalf("remove revoked: %v", err)
	}
	mgr.reloadRevoked()
	if !mgr.revoked.Load().contains(serial) {
		t.Error("revoked reload after file vanished should keep last-good set")
	}
}

func TestVerifyConnection_NoPeerCert(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)
	// Direct call with an empty connection state: defence-in-depth path.
	if err := mgr.verifyConnection(tls.ConnectionState{}); err == nil {
		t.Fatal("verifyConnection with no peer cert should error")
	}
}

// Ensure the package's revoked-contains works with a big.Int parsed from a
// reloaded set across a wide serial.
func TestRevokedSet_WideSerial(t *testing.T) {
	wide, _ := new(big.Int).SetString("0123456789abcdef0123456789abcdef", 16)
	set, _ := parseRevoked([]byte(serialKey(wide) + "\n"))
	if !set.contains(wide) {
		t.Fatal("wide serial not found in revoked set")
	}
}

// concurrentReloadSafety runs reloads from multiple goroutines to flush out a
// data race on the atomic swaps under -race.
func TestConcurrentReloadSafety(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, []byte("0a\n"), nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				mgr.reloadCert()
				mgr.reloadRevoked()
				_ = mgr.revoked.Load().contains(big.NewInt(10))
				_, _ = mgr.getCertificate(nil)
			}
		}()
	}
	wg.Wait()
}
