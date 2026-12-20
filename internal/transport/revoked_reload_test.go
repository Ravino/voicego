package transport

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"
)

// dialTLSClientRaw dials a TLS-wrapped transport with a client certificate.
// readBuf > 0 shrinks the underlying TCP receive buffer so a client that stops
// reading stalls the server's writes quickly. The caller owns the returned
// *tls.Conn.
func dialTLSClientRaw(t *testing.T, addr string, pki *testPKI, serial *big.Int, cn string, readBuf int) *tls.Conn {
	t.Helper()
	certPEM, keyPEM, _ := pki.mintLeaf(t, leafSpec{cn: cn, serial: serial})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("client X509KeyPair: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)

	raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	if readBuf > 0 {
		if tc, ok := raw.(*net.TCPConn); ok {
			_ = tc.SetReadBuffer(readBuf)
		}
	}
	client := tls.Client(raw, &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      roots,
		ServerName:   "localhost",
		MinVersion:   tls.VersionTLS13,
	})
	if err := client.HandshakeContext(t.Context()); err != nil {
		_ = raw.Close()
		t.Fatalf("client handshake: %v", err)
	}
	return client
}

type tlsAcceptRes struct {
	conn net.Conn
	err  error
}

func acceptAsync(tr *TLSTransport) <-chan tlsAcceptRes {
	ch := make(chan tlsAcceptRes, 1)
	go func() {
		c, err := tr.Accept()
		ch <- tlsAcceptRes{conn: c, err: err}
	}()
	return ch
}

func waitAccept(t *testing.T, ch <-chan tlsAcceptRes) net.Conn {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Accept: %v", r.err)
		}
		return r.conn
	case <-time.After(5 * time.Second):
		t.Fatal("Accept timed out")
		return nil
	}
}

func newTestTLSTransport(t *testing.T, pki *testPKI, revoked []byte) (*TLSManager, *TLSTransport, string) {
	t.Helper()
	if revoked == nil {
		revoked = []byte{}
	}
	logger := slog.New(slog.DiscardHandler)
	mgr, _, revokedPath := newTestManager(t, pki, revoked, logger)
	base := NewTCPNoPolicy("127.0.0.1", 0, logger)
	tr := NewTLSTransport(base, mgr, logger)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return mgr, tr, revokedPath
}

// TestRevokedReload_StalledReaderReloadPromptAndOthersUnaffected proves a
// revoked TLS client that stops reading cannot block the reload, and a second
// livable session is unaffected.
func TestRevokedReload_StalledReaderReloadPromptAndOthersUnaffected(t *testing.T) {
	pki := newTestPKI(t)
	mgr, tr, revokedPath := newTestTLSTransport(t, pki, nil)
	addr := tr.Addr()

	victimSerial := randomSerial(t)
	victimCert := acceptAsync(tr)
	victimClient := dialTLSClientRaw(t, addr, pki, victimSerial, "stalled-victim", 1024)
	defer victimClient.Close()
	victimConn := waitAccept(t, victimCert)
	defer victimConn.Close()

	survivorSerial := randomSerial(t)
	survivorCert := acceptAsync(tr)
	survivorClient := dialTLSClientRaw(t, addr, pki, survivorSerial, "survivor", 0)
	defer survivorClient.Close()
	survivorConn := waitAccept(t, survivorCert)
	defer survivorConn.Close()

	// Fill the victim's send path while it never reads, so a naive in-band
	// write-then-close would stall. The TLS transport handler is not reading
	// either: this is a pure transport-level stall.
	fillDone := make(chan struct{})
	go func() {
		defer close(fillDone)
		buf := make([]byte, 256<<10)
		for i := 0; i < 256; i++ {
			if _, err := victimConn.Write(buf); err != nil {
				return
			}
		}
	}()
	select {
	case <-fillDone:
		t.Fatal("victim write completed without stalling; test setup did not fill the send path")
	case <-time.After(50 * time.Millisecond):
	}

	if err := writeFile(revokedPath, []byte(serialKey(victimSerial)+"\n")); err != nil {
		t.Fatalf("rewrite revoked: %v", err)
	}
	start := time.Now()
	mgr.reloadRevoked()
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("reloadRevoked took %v with a stalled revoked client, want < 500ms", elapsed)
	}
	if n := mgr.registrySize(serialKey(victimSerial)); n != 0 {
		t.Fatalf("registry still has %d victim session(s) after reload", n)
	}
	if n := mgr.registrySize(serialKey(survivorSerial)); n != 1 {
		t.Fatalf("survivor registry count = %d, want 1", n)
	}
	select {
	case <-fillDone:
	case <-time.After(2 * time.Second):
		t.Fatal("victim write remained blocked after revocation abort")
	}

	// The non-revoked session still works after the reload.
	if _, err := io.WriteString(survivorConn, "ok"); err != nil {
		t.Fatalf("survivor server write: %v", err)
	}
	_ = survivorClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2)
	if _, err := io.ReadFull(survivorClient, buf); err != nil {
		t.Fatalf("survivor client read: %v", err)
	}
	if string(buf) != "ok" {
		t.Fatalf("survivor got %q, want ok", buf)
	}
}

// TestRevokedReload_BinarySessionNoRawText proves that revoking a binary-framed
// mTLS session closes it without injecting any raw text (no "402 ..." line)
// into the length-framed stream.
func TestRevokedReload_BinarySessionNoRawText(t *testing.T) {
	pki := newTestPKI(t)
	mgr, tr, revokedPath := newTestTLSTransport(t, pki, nil)
	addr := tr.Addr()

	serial := randomSerial(t)
	certCh := acceptAsync(tr)
	client := dialTLSClientRaw(t, addr, pki, serial, "binary-client", 1024)
	defer client.Close()
	serverConn := waitAccept(t, certCh)
	defer serverConn.Close()

	// Binary SSIP stream prefix + one command frame (length 4, "HELLO").
	if _, err := client.Write([]byte{0xAA, 0x56, 0x47, 0x01, 0, 0, 0, 5, 'H', 'E', 'L', 'L', 'O'}); err != nil {
		t.Fatalf("client binary write: %v", err)
	}

	if err := writeFile(revokedPath, []byte(serialKey(serial)+"\n")); err != nil {
		t.Fatalf("rewrite revoked: %v", err)
	}
	mgr.reloadRevoked()

	if n := mgr.registrySize(serialKey(serial)); n != 0 {
		t.Fatalf("registry still has %d revoked session(s)", n)
	}
	// The client must observe closure with NO application bytes before it.
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, err := client.Read(buf)
	if n != 0 {
		t.Fatalf("binary mTLS client received %d raw bytes (%q) on revoke; want none", n, buf[:n])
	}
	if err == nil {
		t.Fatal("binary mTLS client read succeeded; want connection close")
	}
}

// TestRevokedReload_ConcurrentWithShutdown exercises reload, victim close,
// tlsConn.Close/deregister, transport Close and manager Stop concurrently for
// the race detector and deadlock freedom.
func TestRevokedReload_ConcurrentWithShutdown(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, revokedPath := newTestManager(t, pki, []byte{}, logger)
	if err := mgr.Start(t.Context()); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	base := NewTCPNoPolicy("127.0.0.1", 0, logger)
	tr := NewTLSTransport(base, mgr, logger)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	addr := tr.Addr()

	const nClients = 2
	serials := make([]*big.Int, nClients)
	clients := make([]*tls.Conn, nClients)
	servers := make([]net.Conn, nClients)
	for i := 0; i < nClients; i++ {
		serials[i] = randomSerial(t)
		ch := acceptAsync(tr)
		clients[i] = dialTLSClientRaw(t, addr, pki, serials[i], "race-client", 0)
		servers[i] = waitAccept(t, ch)
	}
	if err := writeFile(revokedPath, []byte(serialKey(serials[0])+"\n")); err != nil {
		t.Fatalf("rewrite revoked: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				mgr.reloadCert()
				mgr.reloadRevoked()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, c := range servers {
			_ = c.Close()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		mgr.Stop()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = tr.Close()
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent reload/shutdown/deadlock did not finish")
	}
	_ = tr.Close()
	mgr.Stop()
	for i := 0; i < nClients; i++ {
		_ = clients[i].Close()
		_ = servers[i].Close()
		if n := mgr.registrySize(serialKey(serials[i])); n != 0 {
			t.Errorf("registry still has %d session(s) for client %d", n, i)
		}
	}
}
