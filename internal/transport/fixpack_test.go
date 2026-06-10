package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- HIGH-1: handshake worker pool ------------------------------------------

// stallListener wraps a base transport so Accept hands the raw conn up, but the
// peers we dial never complete the handshake (they connect and go silent). It
// lets us prove a stalled handshake occupies a bounded worker slot, never the
// accept goroutine.

// TestHandshakePool_StallDoesNotBlockAcceptGoroutine proves HIGH-1: a peer that
// connects and stalls mid-handshake does NOT block a second, well-behaved
// client from completing its handshake and being returned by Accept. Before the
// worker pool, the single accept goroutine ran the handshake synchronously, so
// one staller pinned it for the whole handshakeTimeout.
func TestHandshakePool_StallDoesNotBlockAcceptGoroutine(t *testing.T) {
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

	acceptCh := make(chan net.Conn, 1)
	go func() {
		c, err := tr.Accept()
		if err == nil {
			acceptCh <- c
		}
	}()

	// Staller: open a raw TCP conn and send nothing. The server-side handshake
	// worker blocks on it until handshakeTimeout (3s); the accept goroutine
	// must NOT be blocked behind it.
	staller, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial staller: %v", err)
	}
	defer staller.Close()

	// Give the staller a moment to be dispatched to a worker.
	time.Sleep(50 * time.Millisecond)

	// Good client: must complete and be returned promptly, well within the 3s
	// handshakeTimeout the staller would otherwise impose if it pinned accept.
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)
	goodCertPEM, goodKeyPEM, _ := pki.mintLeaf(t, leafSpec{cn: "good"})
	goodCert, _ := tls.X509KeyPair(goodCertPEM, goodKeyPEM)
	go func() {
		c, derr := tls.Dial("tcp", addr, &tls.Config{
			Certificates: []tls.Certificate{goodCert},
			RootCAs:      roots, ServerName: "localhost", MinVersion: tls.VersionTLS13,
		})
		if derr == nil {
			_, _ = io.WriteString(c, "ok")
			time.Sleep(200 * time.Millisecond)
			_ = c.Close()
		}
	}()

	select {
	case c := <-acceptCh:
		defer c.Close()
		// Got the good client well before the staller's 3s timeout would clear.
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("good client not accepted while a staller was mid-handshake (HIGH-1: accept goroutine blocked)")
	}
}

// TestHandshakePool_InFlightCapEnforced proves the semaphore bounds concurrent
// in-flight handshakes to handshakeWorkers. We instrument the manager's verify
// hook (which runs INSIDE the handshake, holding a worker slot) to count and
// hold concurrent handshakes, then dial more than the cap and assert the peak
// concurrency never exceeds handshakeWorkers.
func TestHandshakePool_InFlightCapEnforced(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	// Build a *tls.Config whose VerifyConnection gates each handshake so they
	// pile up inside their worker slots. VerifyConnection runs INSIDE the
	// handshake (which holds a worker slot), so the count of concurrent
	// in-flight verifies is exactly the count of busy workers. We wrap the
	// manager's real config and only replace the verify hook.
	var inFlight atomic.Int32
	var peak atomic.Int32
	release := make(chan struct{})
	cfg := mgr.BuildServerTLSConfig()
	baseVerify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release // hold the worker slot until the test releases
		inFlight.Add(-1)
		return baseVerify(cs)
	}

	base := NewTCPNoPolicy("127.0.0.1", 0, logger)
	tr := NewTLSTransport(base, mgr, logger)
	tr.cfg = cfg // use the gated config
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() {
		close(release)
		_ = tr.Close()
	})

	// Drain accepted conns so workers that DO complete free their slots.
	go func() {
		for {
			c, err := tr.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				time.Sleep(100 * time.Millisecond)
				_ = c.Close()
			}(c)
		}
	}()

	addr := tr.Addr()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)

	// Dial well more than the cap concurrently.
	const dials = handshakeWorkers * 3
	var wg sync.WaitGroup
	for i := range dials {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			certPEM, keyPEM, _ := pki.mintLeaf(t, leafSpec{cn: "c"})
			cert, _ := tls.X509KeyPair(certPEM, keyPEM)
			c, err := tls.Dial("tcp", addr, &tls.Config{
				Certificates: []tls.Certificate{cert},
				RootCAs:      roots, ServerName: "localhost", MinVersion: tls.VersionTLS13,
			})
			if err == nil {
				_ = c.Close()
			}
		}(i)
	}

	// Let handshakes accumulate in their (gated) worker slots.
	time.Sleep(300 * time.Millisecond)
	if p := peak.Load(); p > handshakeWorkers {
		t.Fatalf("peak concurrent handshakes = %d, exceeds cap %d", p, handshakeWorkers)
	}
	// Release and let everything drain (cleanup closes the transport).
}

// TestTLSTransport_CloseNoPoolNoLeak closes a transport whose pool never
// started (no Accept ever called) and proves Close is a clean no-op that still
// closes the base transport.
func TestTLSTransport_CloseBeforeAccept(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil)
	base := NewTCPNoPolicy("127.0.0.1", 0, nil)
	tr := NewTLSTransport(base, mgr, nil)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("Close (pool never started): %v", err)
	}
	// A subsequent Accept must report closed, not block on a nil channel.
	if _, err := tr.Accept(); err == nil {
		t.Fatal("Accept after Close-before-start returned nil error, want closed")
	}
}

// TestHandshakePool_CloseWithInFlightNoPanic closes the transport while a
// handshake is in flight, proving the worker-pool shutdown joins workers before
// closing resultCh (no send-on-closed-channel panic, no goroutine leak).
func TestHandshakePool_CloseWithInFlightNoPanic(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	// Gate verify so a handshake is parked inside its worker slot when Close
	// runs. poolCtx cancellation (from Close) must unblock the worker's deliver.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	cfg := mgr.BuildServerTLSConfig()
	baseVerify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return baseVerify(cs)
	}

	base := NewTCPNoPolicy("127.0.0.1", 0, logger)
	tr := NewTLSTransport(base, mgr, logger)
	tr.cfg = cfg
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	addr := tr.Addr()

	go func() { _, _ = tr.Accept() }()

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)
	certPEM, keyPEM, _ := pki.mintLeaf(t, leafSpec{cn: "inflight"})
	cert, _ := tls.X509KeyPair(certPEM, keyPEM)
	go func() {
		c, derr := tls.Dial("tcp", addr, &tls.Config{
			Certificates: []tls.Certificate{cert},
			RootCAs:      roots, ServerName: "localhost", MinVersion: tls.VersionTLS13,
		})
		if derr == nil {
			_ = c.Close()
		}
	}()

	// Wait until the worker is parked inside verify, then Close.
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("handshake worker did not enter verify")
	}

	closed := make(chan error, 1)
	go func() { closed <- tr.Close() }()
	// Release the parked verify so the worker proceeds to deliver — which must
	// observe poolCtx cancellation and NOT panic on a closed resultCh.
	close(release)

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return (worker join hung)")
	}
}

// --- HIGH-2: single-CA constraint -------------------------------------------

// TestLoadCAPool_MultiCAFatal proves a ca_path with >1 certificate is a fatal
// config error with the documented message, and a single-CA file still works.
func TestLoadCAPool_MultiCAFatal(t *testing.T) {
	pki := newTestPKI(t)
	dir := t.TempDir()

	// One CA: must load fine.
	single := writeTempFile(t, dir, "single-ca.crt", pki.caCertPEM)
	if _, err := loadCAPool(single); err != nil {
		t.Fatalf("single-CA loadCAPool: %v", err)
	}

	// Two CAs concatenated: must be fatal.
	var twoCA bytes.Buffer
	twoCA.Write(pki.caCertPEM)
	twoCA.WriteByte('\n')
	_, _, otherPEM := mintCA(t, "voicego-second-ca")
	twoCA.Write(otherPEM)
	multi := writeTempFile(t, dir, "multi-ca.crt", twoCA.Bytes())

	_, err := loadCAPool(multi)
	if err == nil {
		t.Fatal("loadCAPool accepted a 2-CA bundle, want fatal (HIGH-2)")
	}
	if !strings.Contains(err.Error(), "contains 2 certificates") ||
		!strings.Contains(err.Error(), "single client CA") {
		t.Errorf("multi-CA error = %q, want the single-CA constraint message", err.Error())
	}

	// Empty pool stays fatal.
	empty := writeTempFile(t, dir, "empty-ca.crt", []byte("# no certs here\n"))
	if _, err := loadCAPool(empty); err == nil {
		t.Fatal("loadCAPool accepted an empty file, want fatal")
	}
}

// --- MEDIUM-1: MinVersion plumbed from config -------------------------------

// TestMinVersion_FromConfig proves BuildServerTLSConfig.MinVersion reflects the
// configured value rather than a hardcoded constant.
func TestMinVersion_FromConfig(t *testing.T) {
	pki := newTestPKI(t)
	dir := t.TempDir()
	certPEM, keyPEM := pki.serverCert(t)
	certPath := writeTempFile(t, dir, "server.crt", certPEM)
	keyPath := writeTempFile(t, dir, "server.key", keyPEM)
	caPath := writeTempFile(t, dir, "ca.crt", pki.caCertPEM)

	// Explicit MinVersion is honoured.
	mgr, err := NewTLSManager(TLSManagerConfig{
		CertPath: certPath, KeyPath: keyPath, CAPath: caPath,
		MinVersion: tls.VersionTLS13,
	}, nil)
	if err != nil {
		t.Fatalf("NewTLSManager: %v", err)
	}
	if got := mgr.BuildServerTLSConfig().MinVersion; got != tls.VersionTLS13 {
		t.Errorf("MinVersion = %x, want TLS 1.3 from config", got)
	}

	// Unset MinVersion (0) falls back to TLS 1.3 (floor never regresses).
	mgr2, err := NewTLSManager(TLSManagerConfig{
		CertPath: certPath, KeyPath: keyPath, CAPath: caPath,
	}, nil)
	if err != nil {
		t.Fatalf("NewTLSManager (default): %v", err)
	}
	if got := mgr2.BuildServerTLSConfig().MinVersion; got != tls.VersionTLS13 {
		t.Errorf("default MinVersion = %x, want TLS 1.3", got)
	}
}

// --- MEDIUM-2: revoke-during-connect TOCTOU --------------------------------

// TestRevokeDuringConnect_ClosesSession proves a cert revoked in the window
// between verifyConnection and registerSession is closed immediately by the
// post-register re-check, not left live until the next reload. We simulate the
// window by completing a handshake, then storing a revoked set that names the
// serial, then calling recheckRevokedAfterRegister (the exact step handshake()
// runs right after registerSession).
func TestRevokeDuringConnect_ClosesSession(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	serial := randomSerial(t)
	certPEM, keyPEM, parsed := pki.mintLeaf(t, leafSpec{cn: "window-client", serial: serial})
	clientCert, _ := tls.X509KeyPair(certPEM, keyPEM)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)

	srvConn, cliConn := loopbackPair(t)
	defer cliConn.Close()

	server := tls.Server(srvConn, mgr.BuildServerTLSConfig())
	client := tls.Client(cliConn, &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      roots, ServerName: "localhost", MinVersion: tls.VersionTLS13,
	})
	hsErr := make(chan error, 1)
	go func() { hsErr <- server.Handshake() }()
	if err := client.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-hsErr; err != nil {
		t.Fatalf("server handshake: %v", err)
	}

	// The handshake passed verify against the (empty) revoked set. NOW the
	// serial is revoked — the TOCTOU window. Build the session as handshake()
	// does and register it.
	id := certBoundIdentityFromCert(parsed)
	sess := newTLSSession(server, id, serial, "window-peer")
	mgr.registerSession(sess)

	// Store the revoked set naming the serial (concurrent revocation).
	revoked := newRevokedSet()
	revoked.serials[serialKey(serial)] = struct{}{}
	mgr.revoked.Store(revoked)

	// Drain the client so the close-on-revoke best-effort write is consumed.
	clientClosed := make(chan struct{})
	go func() {
		defer close(clientClosed)
		_, _ = io.Copy(io.Discard, client)
	}()

	// The post-register re-check must close the session now (not next reload).
	if !mgr.recheckRevokedAfterRegister(sess) {
		t.Fatal("recheckRevokedAfterRegister returned false for a now-revoked serial (MEDIUM-2)")
	}
	select {
	case <-clientClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("session not closed by revoke-during-connect re-check")
	}

	// NEW-1: the re-check must ALSO deregister the session. The handshake()
	// revoked branch returns (nil, false) and so never builds the *tlsConn
	// wrapper whose Close is the only other deregister hook; if recheck did not
	// deregister, the m.sessions[serial] entry would leak permanently.
	if n := mgr.registrySize(serialKey(serial)); n != 0 {
		t.Fatalf("registry leak: %d session(s) left for revoked serial after recheck, want 0", n)
	}
}

// registrySize reports how many sessions remain registered under the given
// canonical serial hex. Test-only, lock-safe registry inspector (NEW-1).
func (m *TLSManager) registrySize(serial string) int {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	return len(m.sessions[serial])
}

// --- LOW-2: fsnotify degrade path + auto_reload=false skip ------------------

// TestStart_FsnotifyDegradeContinues proves that when fsnotify add-watch fails
// (here: a non-existent cert directory) Start logs an Error and continues with
// SIGHUP + interval only — it must NOT return an error or stop the manager.
func TestStart_FsnotifyDegradeContinues(t *testing.T) {
	pki := newTestPKI(t)
	dir := t.TempDir()
	certPEM, keyPEM := pki.serverCert(t)
	// Cert+key+CA live in dir (so NewTLSManager loads them), but we point the
	// revoked path at a directory that does NOT exist, so addWatchDirs fails on
	// the watch.Add of its (missing) parent dir. NewTLSManager tolerates a
	// missing revoked file (WARN + empty set), so construction still succeeds.
	certPath := writeTempFile(t, dir, "server.crt", certPEM)
	keyPath := writeTempFile(t, dir, "server.key", keyPEM)
	caPath := writeTempFile(t, dir, "ca.crt", pki.caCertPEM)

	var buf safeBuffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
	mgr, err := NewTLSManager(TLSManagerConfig{
		CertPath:    certPath,
		KeyPath:     keyPath,
		CAPath:      caPath,
		RevokedPath: dir + "/does-not-exist-dir/revoked.txt",
		AutoReload:  true,
	}, logger)
	if err != nil {
		t.Fatalf("NewTLSManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start returned error on fsnotify degrade (must continue): %v", err)
	}
	defer mgr.Stop()

	// The interval goroutine (SIGHUP+interval fallback) must still be running:
	// a manual Reload still works (proves the manager is alive, not stopped).
	mgr.Reload()

	if !strings.Contains(buf.String(), "fsnotify add-watch failed") &&
		!strings.Contains(buf.String(), "fsnotify watcher init failed") {
		t.Errorf("expected an Error log for the fsnotify degrade, got: %q", buf.String())
	}
}

// TestStart_AutoReloadFalseSkipsWatch proves auto_reload_on_change=false skips
// the fsnotify watch cleanly: no watcher is created, Start succeeds, and the
// interval goroutine still runs. Start/Stop must not leak (verified under -race
// by the suite; here we assert the watcher is nil).
func TestStart_AutoReloadFalseSkipsWatch(t *testing.T) {
	pki := newTestPKI(t)
	mgr, _, _ := newTestManager(t, pki, nil, nil) // newTestManager sets AutoReload:false

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	if mgr.watcher != nil {
		t.Error("watcher created despite auto_reload_on_change=false")
	}
	// Start is idempotent (LOW-1): a second Start is a no-op.
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("second Start: %v", err)
	}
}

// --- NEW-2: completed conn must not leak if delivered into the buffer during
// shutdown ------------------------------------------------------------------

// trackedConn wraps a net.Conn and records whether Close has been called, so a
// test can assert no server-side conn is left open after the transport shuts
// down. Close is idempotent-safe to call from multiple goroutines.
type trackedConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *trackedConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// trackingTransport wraps a base Transport so every accepted raw conn is a
// *trackedConn registered in a shared slice. The test then checks that, once
// the wrapping TLSTransport is Closed, none of the accepted conns are left
// open — proving NEW-2's Close drain (or any other path) closed every
// completed-but-undelivered conn.
type trackingTransport struct {
	Transport
	mu    sync.Mutex
	conns []*trackedConn
}

func (t *trackingTransport) Accept() (net.Conn, error) {
	c, err := t.Transport.Accept()
	if err != nil {
		return nil, err
	}
	tc := &trackedConn{Conn: c}
	t.mu.Lock()
	t.conns = append(t.conns, tc)
	t.mu.Unlock()
	return tc, nil
}

func (t *trackingTransport) openCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, c := range t.conns {
		if !c.closed.Load() {
			n++
		}
	}
	return n
}

// TestHandshakePool_CloseDoesNotLeakBufferedConn is a best-effort, -race stress
// test for NEW-2: when a handshake completes concurrently with Close, deliver's
// select can pick its resultCh send branch (the buffer still has space) even
// though poolCtx is Done, landing a freshly-established conn in the buffer that
// no Accept consumes. Close's post-join drain must close any such buffered
// conn. We cannot force deliver to pick the send branch deterministically (the
// select is nondeterministic), so we run many iterations under -race and assert
// that after each transport is fully Closed no accepted server-side conn is
// left open (whichever path closed it: drain, deliver's Done branch, or a late
// Accept). A leak here would manifest as a non-zero open count.
func TestHandshakePool_CloseDoesNotLeakBufferedConn(t *testing.T) {
	pki := newTestPKI(t)
	logger := slog.New(slog.DiscardHandler)
	mgr, _, _ := newTestManager(t, pki, nil, logger)

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pki.caCertPEM)
	goodCertPEM, goodKeyPEM, _ := pki.mintLeaf(t, leafSpec{cn: "race-client"})
	goodCert, _ := tls.X509KeyPair(goodCertPEM, goodKeyPEM)

	const iterations = 50
	for i := 0; i < iterations; i++ {
		base := &trackingTransport{Transport: NewTCPNoPolicy("127.0.0.1", 0, logger)}
		tr := NewTLSTransport(base, mgr, logger)
		if err := tr.Listen(t.Context()); err != nil {
			t.Fatalf("iter %d Listen: %v", i, err)
		}
		addr := tr.Addr()

		// Start the pool (so wasStarted is true and the drain path runs) without
		// keeping a consumer parked: a single Accept that returns once the first
		// result arrives, then stops consuming. This maximises the chance a
		// completed handshake lands in the buffer right as Close cancels poolCtx.
		acceptDone := make(chan struct{})
		go func() {
			defer close(acceptDone)
			c, err := tr.Accept()
			if err == nil && c != nil {
				_ = c.Close() // consumer owns this one; close it
			}
		}()

		// Fire several concurrent good handshakes so at least one is likely to be
		// completing as Close runs.
		var dialWG sync.WaitGroup
		for d := 0; d < 4; d++ {
			dialWG.Add(1)
			go func() {
				defer dialWG.Done()
				c, derr := tls.Dial("tcp", addr, &tls.Config{
					Certificates: []tls.Certificate{goodCert},
					RootCAs:      roots, ServerName: "localhost", MinVersion: tls.VersionTLS13,
				})
				if derr == nil {
					_ = c.Close()
				}
			}()
		}

		// Close concurrently with the in-flight handshakes.
		if err := tr.Close(); err != nil {
			t.Fatalf("iter %d Close: %v", i, err)
		}
		<-acceptDone
		dialWG.Wait()

		// After a full Close + join + drain, every accepted server-side conn must
		// be closed: the consumer closed at most one, the drain/deliver closed the
		// rest. A non-zero open count is the NEW-2 fd leak.
		if open := base.openCount(); open != 0 {
			t.Fatalf("iter %d: %d server-side conn(s) left open after Close (NEW-2 leak)", i, open)
		}
	}
}

// safeBuffer is a goroutine-safe bytes.Buffer for capturing slog output written
// from the watcher goroutines.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
