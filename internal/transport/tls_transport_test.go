package transport

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

// TestTLSTransport_NameAddrBypass verifies the wrapper's Name suffix and that
// the base TCP transport used under TLS carries PlainAlways (gate bypassed).
func TestTLSTransport_NameAddr(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)

	base := NewTCPNoPolicy("127.0.0.1", 0, nil)
	if base.policy.Mode() != PlainAlways {
		t.Fatalf("NewTCPNoPolicy mode = %v, want PlainAlways (gate bypassed)", base.policy.Mode())
	}
	tr := NewTLSTransport(base, mgr, nil)
	if tr.Name() != "tcp+tls" {
		t.Errorf("Name = %q, want tcp+tls", tr.Name())
	}

	uxBase := NewUnix("/tmp/voicego-test.sock")
	uxTLS := NewTLSTransport(uxBase, mgr, nil)
	if uxTLS.Name() != "unix+tls" {
		t.Errorf("unix Name = %q, want unix+tls", uxTLS.Name())
	}
}

// TestTLSTransport_RoundTrip binds a TLS-wrapped TCP transport, dials it with a
// valid client cert, completes the handshake through Accept, and exchanges a
// byte. This exercises the wrapper's Accept→handshake→register path and proves
// ClientIdentity on the returned conn is the client cert serial.
func TestTLSTransport_RoundTrip(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	base := NewTCPNoPolicy("127.0.0.1", 0, logger)
	tr := NewTLSTransport(base, mgr, logger)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	addr := tr.Addr()

	clientCertPEM, clientKeyPEM, parsed := pki.mintLeaf(t, leafSpec{cn: "rt-client"})
	clientCert, _ := tls.X509KeyPair(clientCertPEM, clientKeyPEM)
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

	dialer := &tls.Dialer{Config: &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      roots,
		ServerName:   "localhost",
		MinVersion:   tls.VersionTLS13,
	}}
	clientConn, err := dialer.DialContext(t.Context(), "tcp", addr)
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

	// Identity on the accepted conn must be the client's cert_id (3.3.5).
	wantCertID := certIDFromRaw(parsed.Raw)
	if got := ClientIdentity(res.conn); got != wantCertID {
		t.Errorf("ClientIdentity = %q, want cert_id %q", got, wantCertID)
	}

	// Byte round-trip over the established TLS conn.
	go func() { _, _ = io.WriteString(clientConn, "ping") }()
	buf := make([]byte, 4)
	if _, err := io.ReadFull(res.conn, buf); err != nil {
		t.Fatalf("server read: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("server read %q, want ping", buf)
	}
}

// TestTLSTransport_BadClientNonFatal proves a failed handshake (no client cert)
// is non-fatal: Accept loops to the next connection rather than returning an
// error that would tear the accept loop down. We dial a bad client and then a
// good client; Accept must return the good one.
func TestTLSTransport_BadClientNonFatal(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	base := NewTCPNoPolicy("127.0.0.1", 0, logger)
	tr := NewTLSTransport(base, mgr, logger)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	addr := tr.Addr()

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

	// First: a client with NO cert. Its handshake fails; Accept must NOT
	// return it and must keep looping.
	go func() {
		bad, err := tls.Dial("tcp", addr, &tls.Config{
			RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS13,
		})
		if err == nil {
			_ = bad.Close()
		}
	}()

	// Then: a good client. Accept must return THIS one.
	goodCertPEM, goodKeyPEM, _ := pki.mintLeaf(t, leafSpec{cn: "good"})
	goodCert, _ := tls.X509KeyPair(goodCertPEM, goodKeyPEM)
	// Give the bad handshake a moment to be rejected first; not strictly
	// required (Accept loops), but makes the intent deterministic.
	go func() {
		good, err := tls.Dial("tcp", addr, &tls.Config{
			Certificates: []tls.Certificate{goodCert},
			RootCAs:      roots, ServerName: "localhost", MinVersion: tls.VersionTLS13,
		})
		if err == nil {
			_, _ = io.WriteString(good, "ok")
			// keep open until test closes
			time.Sleep(200 * time.Millisecond)
			_ = good.Close()
		}
	}()

	select {
	case res := <-acceptCh:
		if res.err != nil {
			t.Fatalf("Accept returned error for bad client (should be non-fatal): %v", res.err)
		}
		defer res.conn.Close()
		// The accepted conn is the GOOD client.
		_ = res.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 2)
		if _, err := io.ReadFull(res.conn, buf); err != nil {
			t.Fatalf("read from accepted good client: %v", err)
		}
		if string(buf) != "ok" {
			t.Fatalf("accepted conn sent %q, want ok", buf)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return the good client after rejecting the bad one")
	}
}
