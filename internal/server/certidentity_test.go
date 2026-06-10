package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"

	"voicego/internal/transport"
	"voicego/internal/types"
)

// Phase 3.3.5: cert-bound identity. These tests prove:
//   - an mTLS session binds its real client identity to cert_id (immutable),
//     and SET CLIENT_NAME changes only the cosmetic display name;
//   - a non-mTLS session keeps the legacy self-asserted CLIENT_NAME behaviour
//     byte-for-byte (mtls=false, no cert identity bound).

// mintLeafForServerTest builds a self-signed CA + a leaf client cert for the
// session-layer tests. Returns the leaf's tls.Certificate (client side) and the
// parsed *x509.Certificate (to compute the expected cert_id).
func mintLeafForServerTest(t *testing.T, cn string) (caPEM []byte, clientCert tls.Certificate, leaf *x509.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "server-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("ca cert: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(424242),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("leaf cert: %v", err)
	}
	leaf, _ = x509.ParseCertificate(leafDER)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, _ := x509.MarshalPKCS8PrivateKey(leafKey)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	clientCert, err = tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("client X509KeyPair: %v", err)
	}
	return caPEM, clientCert, leaf
}

// serverCertForTest mints a ServerAuth leaf signed by a fresh CA, returning the
// server tls.Certificate and the CA pool a client uses to verify it.
func serverCertForTest(t *testing.T) (srvCert tls.Certificate, clientRoots *x509.CertPool) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "srv-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)

	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "voicego-server"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	srvCert, _ = tls.X509KeyPair(certPEM, keyPEM)

	clientRoots = x509.NewCertPool()
	clientRoots.AddCert(caCert)
	return srvCert, clientRoots
}

// tlsConnPair runs a real mTLS handshake over a loopback TCP pair and returns
// the established server-side *tls.Conn (carrying the client leaf cert) plus
// the client-side conn. The server requires + verifies the client cert against
// clientCAPEM.
func tlsConnPair(t *testing.T, clientCert tls.Certificate, clientCAPEM []byte) (server *tls.Conn, client *tls.Conn) {
	t.Helper()
	srvCert, clientRoots := serverCertForTest(t)
	clientCAs := x509.NewCertPool()
	if !clientCAs.AppendCertsFromPEM(clientCAPEM) {
		t.Fatal("append client CA")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		c, aerr := ln.Accept()
		ch <- res{c, aerr}
	}()
	rawClient, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatalf("accept: %v", r.err)
	}

	server = tls.Server(r.c, &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{srvCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
	})
	client = tls.Client(rawClient, &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      clientRoots,
		ServerName:   "localhost",
	})
	hsErr := make(chan error, 1)
	go func() { hsErr <- server.Handshake() }()
	if err := client.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-hsErr; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = client.Close()
	})
	return server, client
}

// expectedCertID mirrors the transport's cert_id derivation so the test pins
// the exact value the session binds.
func expectedCertID(leaf *x509.Certificate) string {
	sum := sha256.Sum256(leaf.Raw)
	return hex.EncodeToString(sum[:16])
}

// TestSession_MTLSBindsCertIdentity proves an mTLS session binds its real
// identity to cert_id (immutable) and that SET CLIENT_NAME updates only the
// cosmetic display name — never cert_id.
func TestSession_MTLSBindsCertIdentity(t *testing.T) {
	caPEM, clientCert, leaf := mintLeafForServerTest(t, "alice-cert-cn")
	serverConn, _ := tlsConnPair(t, clientCert, caPEM)

	// Sanity: the transport exposes the cert-bound identity for this conn.
	cb, ok := transport.CertBoundIdentityOf(serverConn)
	if !ok {
		t.Fatal("CertBoundIdentityOf returned ok=false for an mTLS conn")
	}
	wantCertID := expectedCertID(leaf)
	if cb.CertID != wantCertID {
		t.Fatalf("CertID = %q, want %q", cb.CertID, wantCertID)
	}

	srv := newBareServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sess := newSession(ctx, cancel, transport.WrapConn(serverConn), srv, 0)

	if !sess.mtls {
		t.Fatal("session.mtls = false for an mTLS conn, want true")
	}
	if sess.certID != wantCertID {
		t.Errorf("session.certID = %q, want %q", sess.certID, wantCertID)
	}
	if sess.displayName != "alice-cert-cn" {
		t.Errorf("initial displayName = %q, want the leaf CN", sess.displayName)
	}

	// SET self CLIENT_NAME "impostor": display name changes, cert_id does NOT.
	sess.cmdSet([]string{"self", "CLIENT_NAME", `"impostor"`})

	sess.settingsMu.Lock()
	gotDisplay := sess.displayName
	sess.settingsMu.Unlock()
	if gotDisplay != "impostor" {
		t.Errorf("after SET CLIENT_NAME, displayName = %q, want impostor", gotDisplay)
	}
	if sess.certID != wantCertID {
		t.Errorf("SET CLIENT_NAME mutated cert_id to %q (impersonation hole!); must stay %q", sess.certID, wantCertID)
	}
}

// TestSession_NonMTLSClientNameLegacy proves the plain (non-mTLS) path keeps the
// legacy self-asserted CLIENT_NAME behaviour: mtls=false, no cert identity is
// bound, and the dispatcher key (numeric ClientID) is untouched by CLIENT_NAME.
func TestSession_NonMTLSClientNameLegacy(t *testing.T) {
	srv := newBareServer(t)
	_, serverConn := net.Pipe()
	t.Cleanup(func() { _ = serverConn.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sess := newSession(ctx, cancel, transport.WrapConn(serverConn), srv, 0)

	if sess.mtls {
		t.Fatal("session.mtls = true for a plain net.Pipe conn, want false")
	}
	if sess.certID != "" {
		t.Errorf("non-mTLS session bound a cert_id %q, want empty", sess.certID)
	}
	clientIDBefore := sess.id

	// SET CLIENT_NAME on the legacy path: updates the display label, but does
	// NOT change the numeric ClientID that keys the dispatcher triple.
	sess.cmdSet([]string{"self", "CLIENT_NAME", "orca"})
	if sess.id != clientIDBefore {
		t.Errorf("CLIENT_NAME changed the dispatcher ClientID %d → %d (must be unchanged)", clientIDBefore, sess.id)
	}
	sess.settingsMu.Lock()
	gotDisplay := sess.displayName
	sess.settingsMu.Unlock()
	if gotDisplay != "orca" {
		t.Errorf("legacy displayName = %q, want orca", gotDisplay)
	}
}

// TestSession_SameCertSharesIdentity proves two mTLS connections presenting the
// SAME client cert resolve to the SAME cert_id, so the per-client connection
// limit (3.6) buckets them together.
func TestSession_SameCertSharesIdentity(t *testing.T) {
	caPEM, clientCert, leaf := mintLeafForServerTest(t, "shared-cert")
	c1, _ := tlsConnPair(t, clientCert, caPEM)
	c2, _ := tlsConnPair(t, clientCert, caPEM)

	id1 := transport.ClientIdentity(c1)
	id2 := transport.ClientIdentity(c2)
	want := expectedCertID(leaf)
	if id1 != want || id2 != want {
		t.Fatalf("ClientIdentity per conn = (%q, %q), want both = cert_id %q", id1, id2, want)
	}
}

// newBareServer builds a minimal Server suitable for hand-built session tests
// (no Serve loop; sessions are driven directly).
func newBareServer(t *testing.T) *Server {
	t.Helper()
	disp := mustNewDispatcher(t)
	tr := newSilentTransport(t)
	ctx, cancel := context.WithCancel(t.Context())
	srv, err := New(ctx, []Listener{NewListener(tr, Policy{})}, disp, types.NewAtomicIDSource(), nil, defaultSettings(), 0)
	if err != nil {
		cancel()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		ctxShut, cancelShut := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelShut()
		_ = srv.Shutdown(ctxShut)
		_ = disp.Shutdown(ctxShut)
	})
	return srv
}
