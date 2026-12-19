// Phase 3.3 acceptance: END-TO-END integration + security + latency tests for
// the transport/mTLS layer, driven through a fully booted server.
//
// Scope (text SSIP framing only — BINARY framing does not exist yet):
//   - Integration combos not yet covered: tcp+mtls and unix+mtls (the plaintext
//     unix/tcp combos live in integration_transports_test.go and are not redone).
//   - A security matrix over tcp+mtls: each bad/missing-credential case must be
//     rejected END-TO-END — the client never reaches a working SSIP session
//     (no 2xx HELLO reply).
//   - A cert-bound per-client-limit confirmation end-to-end (3.3.5/3.6): N conns
//     with the SAME client cert fill the per-client bucket; a DIFFERENT cert is
//     still admitted.
//   - A latency guard (SPEC §13): steady-state SPEAK→701 first-BEGIN latency over
//     unix / tcp / tcp+mtls, as both a percentile-assertion test and a benchmark.
//
// The handshake-LEVEL unit tests for revoked/expired/wrong-CA/no-cert already
// live in internal/transport; this file's job is the booted-server view plus the
// TLS-1.2 downgrade case and the latency guard.
//
// Cert minting: this file mints its own ECDSA CA + server + client leaves inline
// (mtlsTestPKI below). transport's testcerts_test.go is package-internal to
// transport, so cmd/voicegod cannot import it; we deliberately do not add a
// production cert package for tests. The minted PEMs (+ key + revoked.txt) are
// written to t.TempDir() because TLSManagerConfig consumes FILE paths.
//
// All harness/client helpers here take testing.TB so the SAME code path serves
// both the percentile test and the benchmark.
package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"voicego/internal/dispatch"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	"voicego/internal/transport"
	"voicego/internal/types"

	_ "voicego/plugins/output/null"
)

// ---------------------------------------------------------------------------
// Cert minting (inline ECDSA CA + server + client leaves).
// ---------------------------------------------------------------------------

// mtlsTestPKI is a self-contained ECDSA P-256 PKI: a primary CA used as the
// server's client-trust anchor, plus an unrelated "wrong" CA so we can mint a
// client the server's pool must reject. Everything is generated per-test.
type mtlsTestPKI struct {
	caCert   *x509.Certificate
	caKey    *ecdsa.PrivateKey
	caPEM    []byte
	wrongCA  *x509.Certificate
	wrongKey *ecdsa.PrivateKey
}

// newMTLSTestPKI builds the primary CA and an unrelated wrong CA.
func newMTLSTestPKI(tb testing.TB) *mtlsTestPKI {
	tb.Helper()
	caCert, caKey, caPEM := mtlsMintCA(tb, "voicego-cmd-test-ca")
	wrongCert, wrongKey, _ := mtlsMintCA(tb, "voicego-cmd-test-wrong-ca")
	return &mtlsTestPKI{
		caCert:   caCert,
		caKey:    caKey,
		caPEM:    caPEM,
		wrongCA:  wrongCert,
		wrongKey: wrongKey,
	}
}

// mtlsMintCA creates a self-signed CA cert+key and returns the parsed cert, the
// key, and the cert PEM.
func mtlsMintCA(tb testing.TB, cn string) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatalf("mintCA %s: key: %v", cn, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		tb.Fatalf("mintCA %s: create: %v", cn, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		tb.Fatalf("mintCA %s: parse: %v", cn, err)
	}
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// mtlsLeafSpec parameterises a minted leaf certificate.
type mtlsLeafSpec struct {
	cn        string
	serial    *big.Int
	notBefore time.Time
	notAfter  time.Time
	eku       []x509.ExtKeyUsage
	dnsSANs   []string
	// signWith/signKey override the issuing CA (default: the primary CA).
	signWith *x509.Certificate
	signKey  *ecdsa.PrivateKey
}

// mintLeaf creates a leaf cert (signed by the primary CA unless overridden) and
// returns the cert PEM, key PEM, and parsed cert.
func (p *mtlsTestPKI) mintLeaf(tb testing.TB, spec mtlsLeafSpec) (certPEM, keyPEM []byte, cert *x509.Certificate) {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatalf("mintLeaf %s: key: %v", spec.cn, err)
	}
	serial := spec.serial
	if serial == nil {
		serial = mtlsRandomSerial(tb)
	}
	nb := spec.notBefore
	if nb.IsZero() {
		nb = time.Now().Add(-time.Hour)
	}
	na := spec.notAfter
	if na.IsZero() {
		na = time.Now().Add(24 * time.Hour)
	}
	eku := spec.eku
	if eku == nil {
		eku = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: spec.cn},
		DNSNames:     spec.dnsSANs,
		NotBefore:    nb,
		NotAfter:     na,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  eku,
	}
	issuer, issuerKey := p.caCert, p.caKey
	if spec.signWith != nil {
		issuer, issuerKey = spec.signWith, spec.signKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		tb.Fatalf("mintLeaf %s: create: %v", spec.cn, err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		tb.Fatalf("mintLeaf %s: parse: %v", spec.cn, err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		tb.Fatalf("mintLeaf %s: marshal key: %v", spec.cn, err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, parsed
}

// serverPair mints a ServerAuth leaf signed by the primary CA.
func (p *mtlsTestPKI) serverPair(tb testing.TB) (certPEM, keyPEM []byte) {
	tb.Helper()
	c, k, _ := p.mintLeaf(tb, mtlsLeafSpec{
		cn:      "voicego-server",
		dnsSANs: []string{"localhost"},
		eku:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return c, k
}

// mtlsClientTLSCert builds a tls.Certificate from a minted leaf, for dialing.
func mtlsClientTLSCert(tb testing.TB, certPEM, keyPEM []byte) tls.Certificate {
	tb.Helper()
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		tb.Fatalf("client X509KeyPair: %v", err)
	}
	return c
}

// mtlsRandomSerial returns a positive random 128-bit serial.
func mtlsRandomSerial(tb testing.TB) *big.Int {
	tb.Helper()
	max := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		tb.Fatalf("randomSerial: %v", err)
	}
	if n.Sign() == 0 {
		n = big.NewInt(1)
	}
	return n
}

// serverRootPool returns the CA pool a TLS CLIENT uses to verify the SERVER's
// cert (the server cert is signed by the primary CA in these tests).
func (p *mtlsTestPKI) serverRootPool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(p.caCert)
	return pool
}

// mtlsSerialKey mirrors the transport package's canonical serial-hex form so a
// revoked.txt entry matches what verifyConnection keys on: lower-case hex of the
// serial's big.Int, no leading zeros, no 0x prefix.
func mtlsSerialKey(serial *big.Int) string { return fmt.Sprintf("%x", serial) }

// ---------------------------------------------------------------------------
// mTLS server-boot harness.
// ---------------------------------------------------------------------------

// mtlsHarness boots a server with mTLS-wrapped transport(s) and exposes the
// bound addresses + the CA pool a client uses to verify the server.
type mtlsHarness struct {
	pki        *mtlsTestPKI
	tlsMgr     *transport.TLSManager
	server     *server.Server
	dispatcher *dispatch.Dispatcher
	serveErr   chan error
	unixAddr   string // "" if unix not enabled
	tcpAddr    string // "" if tcp not enabled
	serverPool *x509.CertPool
}

// mtlsHarnessOpts controls which transports the harness boots and the
// per-transport connection limits.
type mtlsHarnessOpts struct {
	enableUnix bool
	enableTCP  bool
	// revokedSerials are written to revoked.txt (canonical lower-case hex).
	revokedSerials          []string
	maxConnections          int
	maxConnectionsPerClient int
}

// newMTLSHarness mints the PKI, writes server cert/key/CA/revoked to a temp dir,
// builds a TLSManager, wraps the requested transports in mTLS, and boots the
// server with the null engine + null sink. Teardown is via tb.Cleanup.
func newMTLSHarness(tb testing.TB, opts mtlsHarnessOpts) *mtlsHarness {
	tb.Helper()
	pki := newMTLSTestPKI(tb)

	dir := tb.TempDir()
	serverCertPEM, serverKeyPEM := pki.serverPair(tb)
	certPath := mtlsWriteFile(tb, dir, "server.crt", serverCertPEM)
	keyPath := mtlsWriteFile(tb, dir, "server.key", serverKeyPEM)
	caPath := mtlsWriteFile(tb, dir, "ca.crt", pki.caPEM)
	revokedPath := mtlsWriteFile(tb, dir, "revoked.txt", []byte(mtlsRevokedFileBody(opts.revokedSerials)))

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Build the TLSManager directly from file paths (matches what main does from
	// the [mtls] config block). AutoReload off: these tests never rotate certs on
	// disk, so the fsnotify watcher only adds goroutines.
	tlsMgr, err := transport.NewTLSManager(transport.TLSManagerConfig{
		CertPath:      certPath,
		KeyPath:       keyPath,
		CAPath:        caPath,
		RevokedPath:   revokedPath,
		AutoReload:    false,
		CheckInterval: time.Hour,
		MinVersion:    tls.VersionTLS13,
	}, logger)
	if err != nil {
		tb.Fatalf("NewTLSManager: %v", err)
	}
	if err := tlsMgr.Start(tb.Context()); err != nil {
		tb.Fatalf("tlsMgr.Start: %v", err)
	}
	tb.Cleanup(tlsMgr.Stop)

	disp, sup := mtlsNewNullDispatcher(tb, logger)

	policy := server.Policy{
		MaxConnections:          opts.maxConnections,
		MaxConnectionsPerClient: opts.maxConnectionsPerClient,
	}

	var listeners []server.Listener
	var unixPath string
	if opts.enableUnix {
		unixPath = filepath.Join(dir, "voicego.sock")
		base := transport.NewUnix(unixPath)
		listeners = append(listeners, server.NewListener(transport.NewTLSTransport(base, tlsMgr, logger), policy))
	}
	if opts.enableTCP {
		base := transport.NewTCPNoPolicy("127.0.0.1", 0, logger) // ephemeral
		listeners = append(listeners, server.NewListener(transport.NewTLSTransport(base, tlsMgr, logger), policy))
	}
	if len(listeners) == 0 {
		tb.Fatal("newMTLSHarness: no transport enabled")
	}

	ctx := tb.Context()
	srv, err := server.New(ctx, listeners, disp, types.NewAtomicIDSource(), logger, defaultsNull, 0)
	if err != nil {
		tb.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx) }()

	h := &mtlsHarness{
		pki:        pki,
		tlsMgr:     tlsMgr,
		server:     srv,
		dispatcher: disp,
		serveErr:   serveErr,
		serverPool: pki.serverRootPool(),
	}
	if opts.enableUnix {
		h.unixAddr = unixPath
	}
	if opts.enableTCP {
		for _, tr := range srv.Transports() {
			if tr.Name == "tcp+tls" {
				h.tcpAddr = tr.Addr
			}
		}
	}

	tb.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = disp.Shutdown(shutCtx)
		select {
		case <-serveErr:
		case <-shutCtx.Done():
			tb.Error("mtls harness: Serve did not return within grace")
		}
	})

	return h
}

// mtlsNewNullDispatcher builds a stub-backed dispatcher + supervisor (the mTLS
// tests drive HELLO+SPEAK over the TLS wire, so they need a working engine).
// TB-flavored so both the test and the benchmark share it.
func mtlsNewNullDispatcher(tb testing.TB, _ *slog.Logger) (*dispatch.Dispatcher, *enginehost.Supervisor) {
	tb.Helper()
	return newStubDispatcher(tb, "null")
}

// mtlsWriteFile writes data under dir and returns the path.
func mtlsWriteFile(tb testing.TB, dir, name string, data []byte) string {
	tb.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		tb.Fatalf("write %s: %v", p, err)
	}
	return p
}

// mtlsRevokedFileBody renders the revoked.txt body (one serial per line).
func mtlsRevokedFileBody(serials []string) string {
	if len(serials) == 0 {
		return "# no revoked serials\n"
	}
	body := "# revoked serials (test)\n"
	for _, s := range serials {
		body += s + "\n"
	}
	return body
}

// clientConfig builds a client tls.Config presenting clientCert (nil = no client
// cert) and trusting the harness's server root pool.
func (h *mtlsHarness) clientConfig(clientCert *tls.Certificate) *tls.Config {
	cfg := &tls.Config{
		RootCAs:    h.serverPool,
		ServerName: "localhost",
		MinVersion: tls.VersionTLS13,
	}
	if clientCert != nil {
		cfg.Certificates = []tls.Certificate{*clientCert}
	}
	return cfg
}

// ---------------------------------------------------------------------------
// TLS SSIP client (TB-flavored dial + the existing ssipClient frame machinery).
// ---------------------------------------------------------------------------

// dialTLSClient dials network/addr, performs the mTLS handshake with cfg, and on
// success wraps the conn in the frame-reading ssipClient. A non-nil error means
// the handshake failed (the returned client is nil).
func dialTLSClient(tb testing.TB, network, addr string, cfg *tls.Config) (*ssipClient, error) {
	tb.Helper()
	rawConn, err := net.DialTimeout(network, addr, 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("dial %s %s: %w", network, addr, err)
	}
	tc := tls.Client(rawConn, cfg)
	_ = tc.SetDeadline(time.Now().Add(3 * time.Second))
	if err := tc.Handshake(); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("tls handshake: %w", err)
	}
	_ = tc.SetDeadline(time.Time{}) // clear the handshake deadline
	c := &ssipClient{
		conn:   tc,
		r:      bufio.NewReader(tc),
		frames: make(chan ssipFrame, 64),
		stop:   make(chan struct{}),
	}
	// Reader goroutine. Owner: test. Stop: conn close OR stop close.
	go c.readFrames()
	tb.Cleanup(func() {
		close(c.stop)
		_ = tc.Close()
	})
	return c, nil
}

// dialPlainClientTB dials a plaintext network/addr and wraps it in an ssipClient
// (TB-flavored sibling of dialClientNet, for the benchmark).
func dialPlainClientTB(tb testing.TB, network, addr string) *ssipClient {
	tb.Helper()
	conn, err := net.DialTimeout(network, addr, 3*time.Second)
	if err != nil {
		tb.Fatalf("dial %s %s: %v", network, addr, err)
	}
	c := &ssipClient{
		conn:   conn,
		r:      bufio.NewReader(conn),
		frames: make(chan ssipFrame, 64),
		stop:   make(chan struct{}),
	}
	go c.readFrames()
	tb.Cleanup(func() {
		close(c.stop)
		_ = conn.Close()
	})
	return c
}

// ---- TB-flavored ssipClient I/O (the existing methods take *testing.T) ----

func (c *ssipClient) sendTB(tb testing.TB, line string) {
	tb.Helper()
	if _, err := io.WriteString(c.conn, line+"\r\n"); err != nil {
		tb.Fatalf("ssipClient: send %q: %v", line, err)
	}
}

func (c *ssipClient) sendSpeakTB(tb testing.TB, text string) {
	tb.Helper()
	if _, err := io.WriteString(c.conn, "SPEAK\r\n"+text+"\r\n.\r\n"); err != nil {
		tb.Fatalf("ssipClient: sendSpeak: %v", err)
	}
}

// expectCodeTB is the TB-flavored expectCode: it reuses the same buffered-frame
// machinery the *testing.T method uses, so out-of-order arrivals are not lost.
func (c *ssipClient) expectCodeTB(tb testing.TB, deadline time.Duration, code int) (ssipFrame, error) {
	tb.Helper()
	return c.expectFrameTB(tb, deadline, func(fr ssipFrame) bool { return fr.code == code })
}

func (c *ssipClient) expectFrameTB(tb testing.TB, deadline time.Duration, predicate func(ssipFrame) bool) (ssipFrame, error) {
	tb.Helper()
	end := time.Now().Add(deadline)
	c.bufferedMu.Lock()
	for i, fr := range c.buffered {
		if predicate(fr) {
			c.buffered = append(c.buffered[:i], c.buffered[i+1:]...)
			c.bufferedMu.Unlock()
			return fr, nil
		}
	}
	c.bufferedMu.Unlock()

	for {
		select {
		case fr, ok := <-c.frames:
			if !ok {
				return ssipFrame{}, fmt.Errorf("expectFrame: connection closed")
			}
			if predicate(fr) {
				return fr, nil
			}
			c.bufferedMu.Lock()
			c.buffered = append(c.buffered, fr)
			c.bufferedMu.Unlock()
		case <-time.After(time.Until(end)):
			return ssipFrame{}, fmt.Errorf("expectFrame: timeout")
		}
	}
}

// ---------------------------------------------------------------------------
// 1. Integration combos: tcp+mtls and unix+mtls full cycle.
// ---------------------------------------------------------------------------

// TestMTLS_Integration_TCPAndUnix boots a server with BOTH unix+mtls and
// tcp+mtls enabled and drives a full HELLO → SPEAK (225 → 701 → 702) → QUIT cycle
// over each, using a VALID client cert. This covers the mTLS combos not already
// exercised by the plaintext multi-transport test.
func TestMTLS_Integration_TCPAndUnix(t *testing.T) {
	h := newMTLSHarness(t, mtlsHarnessOpts{
		enableUnix:              true,
		enableTCP:               true,
		maxConnections:          100,
		maxConnectionsPerClient: 100,
	})

	certPEM, keyPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{cn: "valid-client"})
	clientCert := mtlsClientTLSCert(t, certPEM, keyPEM)

	t.Run("tcp+mtls", func(t *testing.T) {
		c, err := dialTLSClient(t, "tcp", h.tcpAddr, h.clientConfig(&clientCert))
		if err != nil {
			t.Fatalf("dial tcp+mtls with valid cert: %v", err)
		}
		mtlsDriveFullCycle(t, c, "tcp+mtls")
	})

	t.Run("unix+mtls", func(t *testing.T) {
		c, err := dialTLSClient(t, "unix", h.unixAddr, h.clientConfig(&clientCert))
		if err != nil {
			t.Fatalf("dial unix+mtls with valid cert: %v", err)
		}
		mtlsDriveFullCycle(t, c, "unix+mtls")
	})
}

// mtlsDriveFullCycle runs HELLO → SPEAK → asserts 225/701/702 → QUIT.
func mtlsDriveFullCycle(t *testing.T, c *ssipClient, label string) {
	t.Helper()
	c.send(t, "HELLO")
	if _, err := c.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("[%s] HELLO reply 200: %v", label, err)
	}
	c.subscribeAll(t)
	c.sendSpeak(t, "mtls end-to-end utterance")
	if _, err := c.expectCode(t, 2*time.Second, 225); err != nil {
		t.Fatalf("[%s] SPEAK ack 225: %v", label, err)
	}
	if _, err := c.expectCode(t, 2*time.Second, 701); err != nil {
		t.Fatalf("[%s] BEGIN 701: %v", label, err)
	}
	if _, err := c.expectCode(t, 2*time.Second, 702); err != nil {
		t.Fatalf("[%s] END 702: %v", label, err)
	}
	c.send(t, "QUIT")
	_, _ = c.expectCode(t, 2*time.Second, 231)
}

// ---------------------------------------------------------------------------
// 2. Security matrix over tcp+mtls.
// ---------------------------------------------------------------------------

// TestMTLS_SecurityMatrix_TCP verifies, end-to-end through the booted server,
// that a valid client cert is ACCEPTED (full SPEAK cycle) and every bad/missing
// credential is REJECTED — the client never reaches a working SSIP session.
//
// Negative assertion: the handshake either fails outright, OR (defence-in-depth
// for any path that completes a handshake) the connection yields no 2xx HELLO
// reply within the deadline. A bad credential reaching a 2xx HELLO is a security
// failure, not a passing test (STOP-and-discuss).
func TestMTLS_SecurityMatrix_TCP(t *testing.T) {
	revokedSerial := mtlsRandomSerial(t)
	h := newMTLSHarness(t, mtlsHarnessOpts{
		enableTCP:               true,
		revokedSerials:          []string{mtlsSerialKey(revokedSerial)},
		maxConnections:          100,
		maxConnectionsPerClient: 100,
	})

	// positive control: a valid cert is accepted end-to-end.
	t.Run("valid_cert/accepted", func(t *testing.T) {
		certPEM, keyPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{cn: "valid"})
		cert := mtlsClientTLSCert(t, certPEM, keyPEM)
		c, err := dialTLSClient(t, "tcp", h.tcpAddr, h.clientConfig(&cert))
		if err != nil {
			t.Fatalf("valid cert handshake should succeed: %v", err)
		}
		mtlsDriveFullCycle(t, c, "valid")
	})

	t.Run("revoked_serial/rejected", func(t *testing.T) {
		certPEM, keyPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{cn: "revoked", serial: revokedSerial})
		cert := mtlsClientTLSCert(t, certPEM, keyPEM)
		mtlsAssertRejectedEndToEnd(t, h, &cert, "revoked")
	})

	t.Run("expired_cert/rejected", func(t *testing.T) {
		certPEM, keyPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{
			cn:        "expired",
			notBefore: time.Now().Add(-48 * time.Hour),
			notAfter:  time.Now().Add(-24 * time.Hour),
		})
		cert := mtlsClientTLSCert(t, certPEM, keyPEM)
		mtlsAssertRejectedEndToEnd(t, h, &cert, "expired")
	})

	t.Run("wrong_ca/rejected", func(t *testing.T) {
		// Sign the client leaf with the unrelated wrong CA the server does not trust.
		certPEM, keyPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{
			cn:       "wrong-ca",
			signWith: h.pki.wrongCA,
			signKey:  h.pki.wrongKey,
		})
		cert := mtlsClientTLSCert(t, certPEM, keyPEM)
		mtlsAssertRejectedEndToEnd(t, h, &cert, "wrong-ca")
	})

	t.Run("no_client_cert/rejected", func(t *testing.T) {
		// nil client cert: the client presents no certificate; the server's
		// RequireAndVerifyClientCert must abort the handshake.
		mtlsAssertRejectedEndToEnd(t, h, nil, "no-cert")
	})

	t.Run("tls12_downgrade/rejected", func(t *testing.T) {
		// A client that caps at TLS 1.2 must fail against the server's 1.3 floor,
		// even when presenting an otherwise-valid client cert.
		certPEM, keyPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{cn: "tls12"})
		cert := mtlsClientTLSCert(t, certPEM, keyPEM)
		cfg := &tls.Config{
			RootCAs:      h.serverPool,
			ServerName:   "localhost",
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
			MaxVersion:   tls.VersionTLS12, // downgrade attempt
		}
		c, err := dialTLSClient(t, "tcp", h.tcpAddr, cfg)
		if err == nil {
			// Handshake unexpectedly succeeded: prove no SSIP session is reachable
			// before failing.
			mtlsAssertNoSSIPSession(t, c, "tls12-downgrade")
			t.Fatal("tls12-downgrade: handshake succeeded against a 1.3-floor server (downgrade not blocked)")
		}
		t.Logf("tls12-downgrade rejected at handshake (expected): %v", err)
	})
}

// mtlsAssertRejectedEndToEnd dials tcp+mtls with the given client cert (nil =
// none) and asserts the client never reaches a working SSIP session: either the
// handshake fails, or — if it somehow completed — a HELLO draws no 2xx reply
// before the connection is closed / times out.
func mtlsAssertRejectedEndToEnd(t *testing.T, h *mtlsHarness, clientCert *tls.Certificate, label string) {
	t.Helper()
	c, err := dialTLSClient(t, "tcp", h.tcpAddr, h.clientConfig(clientCert))
	if err != nil {
		t.Logf("[%s] rejected at TLS handshake (expected): %v", label, err)
		return
	}
	// Defence-in-depth: the handshake completed, so prove no SSIP session works.
	mtlsAssertNoSSIPSession(t, c, label)
}

// mtlsAssertNoSSIPSession drives a HELLO and asserts NO 2xx reply arrives — the
// session is not live. A 2xx HELLO reply means a credential that should have been
// rejected reached a working SSIP session: fail loudly (STOP-and-discuss).
func mtlsAssertNoSSIPSession(t *testing.T, c *ssipClient, label string) {
	t.Helper()
	c.send(t, "HELLO")
	fr, err := c.expectFrame(t, time.Second, func(fr ssipFrame) bool {
		return fr.code >= 200 && fr.code < 300
	})
	if err == nil {
		t.Fatalf("[%s] SECURITY: rejected credential reached a working SSIP session (got 2xx HELLO reply code %d)", label, fr.code)
	}
	t.Logf("[%s] no SSIP session after handshake (expected): %v", label, err)
}

// ---------------------------------------------------------------------------
// 3. Cert-bound per-client limit end-to-end (3.3.5 / 3.6).
// ---------------------------------------------------------------------------

// TestMTLS_PerClientLimit_CertBound confirms end-to-end that the per-client
// connection limit keys on cert identity over tcp+mtls: N concurrent conns with
// the SAME client cert fill the bucket and the (N+1)th never reaches a session,
// while a conn with a DIFFERENT valid cert is still admitted. The exhaustive
// counter math lives in internal/server; this is the single booted-server view.
func TestMTLS_PerClientLimit_CertBound(t *testing.T) {
	const perClient = 2
	h := newMTLSHarness(t, mtlsHarnessOpts{
		enableTCP:               true,
		maxConnections:          100,
		maxConnectionsPerClient: perClient,
	})

	// Two distinct valid client certs (distinct cert_id buckets).
	certAPEM, keyAPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{cn: "client-a"})
	certA := mtlsClientTLSCert(t, certAPEM, keyAPEM)
	certBPEM, keyBPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{cn: "client-b"})
	certB := mtlsClientTLSCert(t, certBPEM, keyBPEM)

	// Open `perClient` live sessions with cert A, each confirmed via HELLO 200 so
	// the session is registered before we test the overflow.
	live := make([]*ssipClient, 0, perClient)
	for i := 0; i < perClient; i++ {
		c, err := dialTLSClient(t, "tcp", h.tcpAddr, h.clientConfig(&certA))
		if err != nil {
			t.Fatalf("cert A conn %d handshake: %v", i, err)
		}
		c.send(t, "HELLO")
		if _, err := c.expectCode(t, 2*time.Second, 200); err != nil {
			t.Fatalf("cert A conn %d HELLO: %v", i, err)
		}
		live = append(live, c)
	}

	// The (N+1)th conn with cert A: the TLS handshake succeeds (the per-client
	// limit is enforced post-handshake in the server's admit path), but the
	// server admits no session — so HELLO draws no 2xx reply.
	overflow, err := dialTLSClient(t, "tcp", h.tcpAddr, h.clientConfig(&certA))
	if err != nil {
		t.Logf("cert A overflow rejected at handshake: %v", err)
	} else {
		mtlsAssertNoSSIPSession(t, overflow, "cert-A-overflow")
	}

	// A DIFFERENT valid cert (cert B) is still admitted: full HELLO 200.
	cb, err := dialTLSClient(t, "tcp", h.tcpAddr, h.clientConfig(&certB))
	if err != nil {
		t.Fatalf("cert B handshake should succeed: %v", err)
	}
	cb.send(t, "HELLO")
	if _, err := cb.expectCode(t, 2*time.Second, 200); err != nil {
		t.Fatalf("cert B HELLO should succeed (different cert_id bucket): %v", err)
	}

	// Keep the cert-A sessions live for the duration of the overflow check.
	for _, c := range live {
		c.send(t, "QUIT")
	}
}

// ---------------------------------------------------------------------------
// 4. Latency: percentile assertion test + benchmark.
// ---------------------------------------------------------------------------

// mtlsLatencyIters is the sample count for the percentile-assertion test.
const mtlsLatencyIters = 200

// mtlsP99Budget is the SPEC §13 first-chunk p99 ceiling the transport/mTLS layer
// must not regress. With the null engine + null sink, steady-state SPEAK→701 is
// well under this; the assertion is a regression guard, not a tight bound.
const mtlsP99Budget = 30 * time.Millisecond

// measureSpeakToBegin sends one SPEAK and returns the SPEAK→701-BEGIN latency.
// The 702 END is drained so the next iteration starts clean.
func measureSpeakToBegin(tb testing.TB, c *ssipClient) time.Duration {
	tb.Helper()
	start := time.Now()
	c.sendSpeakTB(tb, "latency probe")
	if _, err := c.expectCodeTB(tb, 2*time.Second, 701); err != nil {
		tb.Fatalf("measure: BEGIN 701: %v", err)
	}
	d := time.Since(start)
	if _, err := c.expectCodeTB(tb, 2*time.Second, 702); err != nil {
		tb.Fatalf("measure: END 702: %v", err)
	}
	return d
}

// percentile returns the p-th percentile (0..100) of samples using nearest-rank;
// samples is sorted in place.
func percentile(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	rank := int((p/100)*float64(len(samples)) + 0.5)
	if rank < 1 {
		rank = 1
	}
	if rank > len(samples) {
		rank = len(samples)
	}
	return samples[rank-1]
}

// TestMTLS_Latency_FirstBegin measures steady-state SPEAK→701 latency over unix
// (plain), tcp (plain), and tcp+mtls, and asserts the p99 stays under the SPEC
// §13 budget so a transport/mTLS regression fails CI. The connection (and, for
// mTLS, the handshake) is established ONCE per transport; the per-op number is
// steady-state and excludes the one-time handshake cost.
func TestMTLS_Latency_FirstBegin(t *testing.T) {
	if testing.Short() {
		t.Skip("latency percentile test skipped in -short")
	}
	plain := newPlainLatencyHarness(t)

	type tcase struct {
		name   string
		client *ssipClient
	}
	cases := []tcase{
		{"unix", dialPlainClientTB(t, "unix", plain.unixAddr)},
		{"tcp", dialPlainClientTB(t, "tcp", plain.tcpAddr)},
	}

	mh := newMTLSHarness(t, mtlsHarnessOpts{
		enableTCP:               true,
		maxConnections:          100,
		maxConnectionsPerClient: 100,
	})
	certPEM, keyPEM, _ := mh.pki.mintLeaf(t, mtlsLeafSpec{cn: "latency-client"})
	cert := mtlsClientTLSCert(t, certPEM, keyPEM)
	mtlsClient, err := dialTLSClient(t, "tcp", mh.tcpAddr, mh.clientConfig(&cert))
	if err != nil {
		t.Fatalf("tcp+mtls latency dial: %v", err)
	}
	cases = append(cases, tcase{"tcp+mtls", mtlsClient})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.client.sendTB(t, "HELLO")
			if _, err := tc.client.expectCodeTB(t, 2*time.Second, 200); err != nil {
				t.Fatalf("[%s] HELLO: %v", tc.name, err)
			}
			tc.client.subscribeAll(t)
			// Warm up (the first SPEAK may pay one-time triple-worker spawn cost).
			for i := 0; i < 5; i++ {
				_ = measureSpeakToBegin(t, tc.client)
			}
			samples := make([]time.Duration, 0, mtlsLatencyIters)
			for i := 0; i < mtlsLatencyIters; i++ {
				samples = append(samples, measureSpeakToBegin(t, tc.client))
			}
			p50 := percentile(samples, 50)
			p99 := percentile(samples, 99)
			t.Logf("[%s] SPEAK->701 over %d iters: p50=%s p99=%s", tc.name, mtlsLatencyIters, p50, p99)
			if p99 > mtlsP99Budget {
				t.Errorf("[%s] p99 SPEAK->701 = %s exceeds budget %s (transport/mTLS latency regression)", tc.name, p99, mtlsP99Budget)
			}
		})
	}
}

// plainLatencyHarness boots a server with plain unix + plain tcp (no TLS) for
// the latency baseline transports.
type plainLatencyHarness struct {
	unixAddr string
	tcpAddr  string
}

func newPlainLatencyHarness(tb testing.TB) *plainLatencyHarness {
	tb.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	disp, sup := mtlsNewNullDispatcher(tb, logger)

	dir := tb.TempDir()
	unixPath := filepath.Join(dir, "voicego.sock")
	loopback, err := transport.NewPlainPolicy("loopback_only", nil)
	if err != nil {
		tb.Fatalf("NewPlainPolicy: %v", err)
	}
	srv, err := server.New(tb.Context(), []server.Listener{
		server.NewListener(transport.NewUnix(unixPath), server.Policy{MaxConnections: 100, MaxConnectionsPerClient: 100}),
		server.NewListener(transport.NewTCP("127.0.0.1", 0, loopback, logger), server.Policy{MaxConnections: 100, MaxConnectionsPerClient: 100}),
	}, disp, types.NewAtomicIDSource(), logger, defaultsNull, 0)
	if err != nil {
		tb.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(tb.Context()) }()
	tb.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = disp.Shutdown(shutCtx)
		select {
		case <-serveErr:
		case <-shutCtx.Done():
			tb.Error("plain latency harness: Serve did not return")
		}
	})

	h := &plainLatencyHarness{unixAddr: unixPath}
	for _, tr := range srv.Transports() {
		if tr.Name == "tcp" {
			h.tcpAddr = tr.Addr
		}
	}
	return h
}

// ---------------------------------------------------------------------------
// Benchmark: steady-state SPEAK->701 per transport.
// ---------------------------------------------------------------------------

// BenchmarkMTLS_SpeakToBegin measures steady-state per-SPEAK SPEAK→701 latency
// over unix (plain), tcp (plain), and tcp+mtls. The connection + handshake are
// established once (outside the timed loop); only the per-op SPEAK→701 is timed.
func BenchmarkMTLS_SpeakToBegin(b *testing.B) {
	b.Run("unix", func(b *testing.B) {
		h := newPlainLatencyHarness(b)
		c := dialPlainClientTB(b, "unix", h.unixAddr)
		benchHelloThenLoop(b, c)
	})
	b.Run("tcp", func(b *testing.B) {
		h := newPlainLatencyHarness(b)
		c := dialPlainClientTB(b, "tcp", h.tcpAddr)
		benchHelloThenLoop(b, c)
	})
	b.Run("tcp+mtls", func(b *testing.B) {
		h := newMTLSHarness(b, mtlsHarnessOpts{
			enableTCP:               true,
			maxConnections:          100,
			maxConnectionsPerClient: 100,
		})
		certPEM, keyPEM, _ := h.pki.mintLeaf(b, mtlsLeafSpec{cn: "bench-client"})
		cert := mtlsClientTLSCert(b, certPEM, keyPEM)
		c, err := dialTLSClient(b, "tcp", h.tcpAddr, h.clientConfig(&cert))
		if err != nil {
			b.Fatalf("bench tcp+mtls dial: %v", err)
		}
		benchHelloThenLoop(b, c)
	})
}

// benchHelloThenLoop does HELLO once then times N SPEAK→701 cycles.
func benchHelloThenLoop(b *testing.B, c *ssipClient) {
	b.Helper()
	c.sendTB(b, "HELLO")
	if _, err := c.expectCodeTB(b, 2*time.Second, 200); err != nil {
		b.Fatalf("bench HELLO: %v", err)
	}
	c.subscribeAll(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = measureSpeakToBegin(b, c)
	}
	b.StopTimer()
}
