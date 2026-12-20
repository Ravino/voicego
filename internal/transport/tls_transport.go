package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"sync"
	"time"
)

// handshakeWorkers bounds the number of TLS handshakes in flight concurrently
// across one TLSTransport (HIGH-1). It is the DoS bound for half-open
// handshakes: a flood of peers that connect and stall is capped at this many
// pinned worker slots (each for at most handshakeTimeout), and the OS listen
// backlog absorbs the rest because the accept side stops pulling raw conns
// while every worker is busy. 32 is ample for a local a11y socket — voicego is
// not a public web server — and intentionally NOT a config knob (no operator
// reason to tune it; one fewer footgun). The per-transport max_connections
// limit still applies post-handshake in the server's admitAndSpawn.
const handshakeWorkers = 32

// handshakeResultBuffer sizes the channel completed handshakes are delivered
// on. A small buffer lets a worker finish and pick up the next handshake even
// if Accept is momentarily slow to consume, without unbounded queueing.
const handshakeResultBuffer = handshakeWorkers

// Accept retry bounds for transient base-transport failures (EMFILE/ENFILE,
// ECONNABORTED, listener reset, net.Error temporary/timeout). The plain TCP
// accept loop retries such errors; the TLS pump must do the same instead of
// delivering one terminal error and closing the pool for the process lifetime.
const (
	acceptRetryInitial = 5 * time.Millisecond
	acceptRetryMax     = 1 * time.Second
)

// TLSTransport wraps a base Transport (unix or tcp) and upgrades every
// accepted connection to mTLS. It is the single generic wrapper that serves
// BOTH unix+tls and tcp+tls: there is no separate unix_tls.go / tcp_tls.go.
// The choice of one generic wrapper over two named files is deliberate — the
// TLS handshake + verify + register logic is identical regardless of the
// underlying wire, so duplicating it per wire would only risk drift.
//
// Plain-TCP-gate bypass (point on the 3.5 seam): the wrapper wraps whatever
// the base transport accepts. The base TCP transport used UNDER TLS is
// constructed WITHOUT a PlainPolicy gate (NewTCPNoPolicy), because TLS is the
// authentication — a TLS-authenticated peer must not also be run through the
// plaintext IP gate. The plain gate is ABSENT (the base has PlainAlways),
// never merely skipped.
//
// Handshake-DoS containment (HIGH-1). The full TLS handshake does NOT run on
// the server's per-transport accept goroutine. Instead, on the first Accept,
// the transport lazily launches:
//
//   - one acceptPump goroutine that pulls raw conns from the base transport
//     and dispatches each handshake to a worker via a bounded semaphore, and
//   - up to handshakeWorkers handshake goroutines (spawned on demand, joined
//     on Close) that each run one HandshakeContext + verify + register and
//     deliver the wrapped conn (or a failure) onto resultCh.
//
// A peer that stalls mid-handshake occupies ONE worker slot for at most
// handshakeTimeout, never the accept goroutine; with every worker busy the
// pump blocks on the semaphore and the OS listen backlog absorbs new
// connections (acceptable backpressure). Accept itself just returns completed,
// wrapped conns (or the terminal base error) from resultCh — it never blocks
// on a handshake.
//
// The Transport interface is UNCHANGED: callers still see Listen → Accept →
// Close and get one net.Conn per successful Accept.
//
// Goroutine inventory (no naked goroutines):
//
//   - acceptPump (1): pulls raw conns, dispatches handshakes. Owner:
//     TLSTransport (started once on first Accept). Stop: Close cancels poolCtx
//     and closes the base transport; the pump's base.Accept returns
//     net.ErrClosed and it returns. Observation point: its for/Accept loop.
//   - handshakeWorker (≤ handshakeWorkers, on demand): one TLS handshake each.
//     Owner: acceptPump. Stop: each returns when its handshake completes (or
//     aborts on poolCtx cancel); the pump's workersWG.Wait (run before it
//     closes resultCh) joins any in flight, and Close's wg.Wait joins the pump.
//     Observation point: handshake().
type TLSTransport struct {
	base   Transport
	cfg    *tls.Config
	mgr    *TLSManager
	logger *slog.Logger

	// poolMu guards the lazy pool-startup transition so Accept (startOnce) and
	// a concurrent Close cannot race the started flag / poolStop. The handshake
	// hot path does not touch it.
	poolMu    sync.Mutex
	started   bool
	poolCtx   context.Context
	poolStop  context.CancelFunc
	sem       chan struct{}        // handshake concurrency semaphore (cap handshakeWorkers)
	resultCh  chan handshakeResult // completed handshakes (or terminal base error)
	wg        sync.WaitGroup       // joins acceptPump (Close waits on it)
	workersWG sync.WaitGroup       // joins in-flight handshake workers (pump waits before closing resultCh)

	closeOnce sync.Once
}

// handshakeResult is one item the acceptPump delivers to Accept: either an
// established, wrapped conn, or a terminal base-transport error (net.ErrClosed
// on shutdown, or any other Accept error). A per-connection handshake FAILURE
// is NOT delivered — the worker logs + closes it and the pump moves on, so one
// bad peer never surfaces to Accept.
type handshakeResult struct {
	conn net.Conn
	err  error
}

// NewTLSTransport wraps base with TLS using the manager's *tls.Config. base
// must be a transport that does NOT apply the plain-TCP gate (a UnixTransport,
// or a TCP transport built via NewTCPNoPolicy). logger may be nil.
func NewTLSTransport(base Transport, mgr *TLSManager, logger *slog.Logger) *TLSTransport {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &TLSTransport{
		base:   base,
		cfg:    mgr.BuildServerTLSConfig(),
		mgr:    mgr,
		logger: logger,
	}
}

// Listen binds the base transport.
func (t *TLSTransport) Listen(ctx context.Context) error { return t.base.Listen(ctx) }

// Accept returns one established *tls.Conn (wrapped in *tlsConn). The TLS
// handshake runs on a bounded worker pool, NOT on the calling goroutine
// (HIGH-1): Accept only consumes completed results. A per-connection handshake
// failure is handled inside the pool (logged + closed) and never surfaces
// here, so the server's accept loop is never torn down by one bad peer. A
// terminal base error (net.ErrClosed on shutdown, or any other Accept error)
// is delivered once and propagated to the caller so the server's accept loop
// ends or retries as it sees fit.
func (t *TLSTransport) Accept() (net.Conn, error) {
	resultCh, ok := t.ensurePool()
	if !ok {
		// Close already ran (or ran concurrently) before the pool started;
		// behave like a closed base transport.
		return nil, net.ErrClosed
	}
	res, more := <-resultCh
	if !more {
		// resultCh closed by the pump on shutdown after delivering its
		// terminal error; mirror the base "closed" semantics.
		return nil, net.ErrClosed
	}
	return res.conn, res.err
}

// ensurePool lazily launches the acceptPump goroutine on the first Accept so
// the pool's lifetime begins only when the server starts accepting. It returns
// the result channel and ok=false if Close has already run (so Accept reports
// closed without starting a pool that nothing would join). poolCtx is derived
// from context.Background(): the pool stops on Close (poolStop + base.Close),
// matching the base transport's own ctx-independent lifetime (the Transport
// contract says Listen's ctx does not govern listener lifetime).
func (t *TLSTransport) ensurePool() (chan handshakeResult, bool) {
	t.poolMu.Lock()
	defer t.poolMu.Unlock()
	if t.started {
		// Either the pool is already running (resultCh set), or Close ran
		// before any Accept (started=true, resultCh nil) — in the latter case
		// report closed rather than block on a nil channel.
		return t.resultCh, t.resultCh != nil
	}
	t.started = true
	t.poolCtx, t.poolStop = context.WithCancel(context.Background())
	t.sem = make(chan struct{}, handshakeWorkers)
	t.resultCh = make(chan handshakeResult, handshakeResultBuffer)
	t.wg.Add(1)
	go t.acceptPump()
	return t.resultCh, true
}

// acceptPump pulls raw conns from the base transport and dispatches each
// handshake to a bounded worker. Owner: ensurePool. Stop: Close cancels poolCtx
// and closes the base transport, so base.Accept returns net.ErrClosed; the
// pump delivers that terminal error, waits for any in-flight workers, then
// closes resultCh so a blocked Accept unblocks.
//
// The pump is the SOLE sender on resultCh after all workers finish, and it is
// the sole closer: it waits on workersWG before close(resultCh), so a worker
// can never send on an already-closed channel (no send-on-closed panic).
func (t *TLSTransport) acceptPump() {
	defer t.wg.Done()
	defer close(t.resultCh)
	defer t.workersWG.Wait() // ensure no worker is still about to send

	retryDelay := acceptRetryInitial
	for {
		raw, err := t.base.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || t.poolCtx.Err() != nil {
				// Terminal base error (shutdown): deliver once so the server's
				// accept loop can react, then stop pumping. Deferred
				// workersWG.Wait drains in-flight handshakes before resultCh closes.
				t.deliver(handshakeResult{err: err})
				return
			}
			// Transient (or unexpected) accept failure: log, back off and keep
			// pumping. Exiting here would permanently disable the mTLS listener
			// (Accept's closed channel maps to net.ErrClosed) while the daemon
			// still reports ready.
			t.logger.Warn("tls: accept failed; retrying",
				slog.String("transport", t.Name()),
				slog.String("err", err.Error()),
				slog.Duration("backoff", retryDelay))
			timer := time.NewTimer(retryDelay)
			select {
			case <-timer.C:
			case <-t.poolCtx.Done():
				timer.Stop()
				return
			}
			if retryDelay < acceptRetryMax {
				retryDelay *= 2
				if retryDelay > acceptRetryMax {
					retryDelay = acceptRetryMax
				}
			}
			continue
		}
		retryDelay = acceptRetryInitial

		// Acquire a worker slot. When the pool is saturated this blocks,
		// applying backpressure: we stop pulling new raw conns and the OS
		// listen backlog absorbs the wait (HIGH-1). poolCtx cancellation
		// (Close) unblocks us so shutdown is prompt; the raw conn is closed.
		select {
		case t.sem <- struct{}{}:
		case <-t.poolCtx.Done():
			_ = raw.Close()
			return
		}

		t.workersWG.Add(1)
		go func(c net.Conn) {
			defer t.workersWG.Done()
			defer func() { <-t.sem }()
			conn, ok := t.handshake(c)
			if !ok {
				// handshake already logged + closed the conn. Drop it; do
				// NOT surface per-connection failures to Accept.
				return
			}
			t.deliver(handshakeResult{conn: conn})
		}(raw)
	}
}

// deliver sends one result to Accept, abandoning it if the pool is shutting
// down (poolCtx cancelled). On shutdown a freshly-completed conn is closed so
// it is not leaked. Senders are the pump and its workers; the pump closes
// resultCh only after workersWG.Wait, so this send never races a close.
func (t *TLSTransport) deliver(res handshakeResult) {
	select {
	case t.resultCh <- res:
	case <-t.poolCtx.Done():
		if res.conn != nil {
			_ = res.conn.Close()
		}
	}
}

// handshake upgrades raw to TLS on a worker goroutine. On success it registers
// the session, re-checks the revoked set to close the connect-window TOCTOU
// (MEDIUM-2), and returns (conn, true). On any failure it logs the full detail
// to the audit log, sends a generic client-facing line, closes raw, and
// returns (nil, false).
func (t *TLSTransport) handshake(raw net.Conn) (net.Conn, bool) {
	tc := tls.Server(raw, t.cfg)

	// Bound the handshake so a peer that connects and stalls cannot pin this
	// worker slot for long. HandshakeContext honours the deadline via ctx, and
	// poolCtx cancellation (Close) aborts an in-flight handshake on shutdown.
	ctx, cancel := context.WithTimeout(t.poolCtx, handshakeTimeout)
	defer cancel()
	if err := tc.HandshakeContext(ctx); err != nil {
		// Detailed audit log (point 9): the specific reason + peer addr. We
		// do NOT echo cert paths, CA structure, or config. The verify hook
		// (mgr.verifyConnection) already logged the revoked/identity detail
		// for verify-stage failures; this covers the transport-stage view
		// (expired, wrong-CA, no-cert, malformed) with the peer address.
		t.logger.Warn("mtls: handshake failed",
			slog.String("transport", t.Name()),
			slog.String("peer", remoteAddr(raw)),
			slog.String("err", err.Error()))
		// Generic client-facing line (point 9). Best-effort; ignore errors.
		// Many failures abort before any app data can be read, so this is a
		// courtesy only.
		_, _ = io.WriteString(tc, "402 ERR TLS HANDSHAKE FAILED\r\n")
		_ = tc.Close()
		return nil, false
	}

	cs := tc.ConnectionState()
	if len(cs.PeerCertificates) == 0 {
		// RequireAndVerifyClientCert guarantees a peer cert on success, so this
		// is defence-in-depth. Treat as a failed handshake.
		t.logger.Warn("mtls: handshake produced no peer certificate",
			slog.String("transport", t.Name()),
			slog.String("peer", remoteAddr(raw)))
		_ = tc.Close()
		return nil, false
	}
	leaf := cs.PeerCertificates[0]

	id := certBoundIdentityFromCert(leaf)
	sess := newTLSSession(tc, id, leaf.SerialNumber, remoteAddr(raw))
	t.mgr.registerSession(sess)

	// MEDIUM-2: close the revoke-during-connect window. If the cert was revoked
	// between verifyConnection's read and this register, close it now rather
	// than waiting for the next reload.
	if t.mgr.recheckRevokedAfterRegister(sess) {
		return nil, false
	}

	// Wrap so the session deregisters from the by-serial registry exactly once
	// on Close (the server closes the conn when the session goroutine exits).
	return &tlsConn{Conn: tc, sess: sess, mgr: t.mgr}, true
}

// Close stops the handshake pool (cancel poolCtx, close the base transport so
// the pump's Accept unblocks) and joins every pool goroutine before returning.
// Idempotent: a second Close is a no-op. No goroutine leak; no send on a closed
// channel (the pump owns resultCh's close and stops sending before closing it).
//
// After joining (wg.Wait) it drains resultCh and closes any conn left buffered
// there (NEW-2): during shutdown deliver's select can pick its resultCh send
// branch (the buffer still has space) even though poolCtx is Done, landing a
// freshly-completed conn in the buffer that no Accept may consume. The pump's
// defers run workersWG.Wait → close(resultCh) → wg.Done in that order, so once
// wg.Wait returns resultCh is closed and no further sends can occur; ranging it
// drains the remaining buffered items then exits. A concurrent late Accept may
// take some items instead — fine, each goes to exactly one receiver and either
// path closes-or-returns the conn (no double-handling).
func (t *TLSTransport) Close() error {
	var baseErr error
	t.closeOnce.Do(func() {
		// Snapshot pool state under poolMu so a concurrent first Accept either
		// starts the pool before us (we then stop it) or sees started after we
		// mark it (and reports closed). Marking started=true here also blocks a
		// future ensurePool from launching a pool nothing would join.
		t.poolMu.Lock()
		wasStarted := t.poolCtx != nil
		if wasStarted {
			t.poolStop()
		} else {
			t.started = true // prevent a later Accept from starting a pool
		}
		t.poolMu.Unlock()

		baseErr = t.base.Close()
		if wasStarted {
			t.wg.Wait()
			for res := range t.resultCh {
				if res.conn != nil {
					_ = res.conn.Close()
				}
			}
		}
	})
	return baseErr
}

// Name returns the base name with a "+tls" suffix ("unix+tls", "tcp+tls").
func (t *TLSTransport) Name() string { return t.base.Name() + "+tls" }

// Addr returns the base transport's bound address.
func (t *TLSTransport) Addr() string { return t.base.Addr() }

// remoteAddr returns conn.RemoteAddr().String(), or "unknown" if the address
// is nil (which net.Conn never guarantees against).
func remoteAddr(conn net.Conn) string {
	if a := conn.RemoteAddr(); a != nil {
		return a.String()
	}
	return "unknown"
}

// tlsConn wraps a *tls.Conn so the session deregisters from the TLSManager's
// by-serial registry exactly once on Close. The server's session.cleanup calls
// conn.Close() exactly once at end-of-session, which is our deregister hook.
type tlsConn struct {
	*tls.Conn
	sess *tlsSession
	mgr  *TLSManager
	once sync.Once
}

// Close deregisters the session then closes the underlying *tls.Conn. The
// deregister runs once even if Close is called more than once.
func (c *tlsConn) Close() error {
	c.once.Do(func() { c.mgr.deregisterSession(c.sess) })
	return c.Conn.Close()
}

// peerCertID reports the established peer-cert CertID so ClientIdentity can key
// the per-client limit on it through the wrapper (see identityBearer). The
// CertID was computed at handshake time on the session record (3.3.5).
func (c *tlsConn) peerCertID() (string, bool) { return c.sess.identity.CertID, true }

// certBoundIdentity reports the full cert-bound identity (CertID, DisplayName,
// AuditSerial) captured at handshake time, for the session layer (3.3.5).
func (c *tlsConn) certBoundIdentity() (CertBoundIdentity, bool) { return c.sess.identity, true }

// tlsSession is the active-session record the TLSManager keeps keyed by serial
// so a revoked-set reload can close it (point 2). It holds the underlying
// *tls.Conn, the cert-bound identity (3.3.5), and the serial/peer for logging.
// closeRevoked aborts the underlying connection; the server session's read
// loop unblocks and tears down normally.
type tlsSession struct {
	conn      *tls.Conn
	identity  CertBoundIdentity // cert_id + display_name + audit_serial (3.3.5)
	serial    string            // canonical serial hex (registry key + logs)
	serialBig *big.Int          // raw serial for revoked-set re-check (MEDIUM-2)
	peer      string

	closeOnce sync.Once
}

// newTLSSession builds the active-session record. serial is the raw X.509
// serial (kept for the MEDIUM-2 revoked re-check); the registry key is its
// canonical hex (id.AuditSerial).
func newTLSSession(conn *tls.Conn, id CertBoundIdentity, serial *big.Int, peer string) *tlsSession {
	return &tlsSession{
		conn:      conn,
		identity:  id,
		serial:    id.AuditSerial,
		serialBig: serial,
		peer:      peer,
	}
}

// closeRevoked is the revoked-set close hook (point 2): abort the transport
// connection immediately, with NO in-band wire message. Idempotent.
//
// Why no raw "402 ERR CERTIFICATE REVOKED\r\n" write here: the transport layer
// does not know whether the session negotiated text or binary framing, and it
// is not the owner of the session's writer. Writing raw text onto a binary
// mTLS stream corrupts frames, and even on text framing it can interleave with
// a concurrent session writer. Closing the underlying net.Conn (rather than
// tls.Conn.Close, whose close_notify write uses a 5 s deadline) also makes the
// close non-blocking for a revoked client that stalls reads. The client
// observes the connection close; an in-band notification is NOT guaranteed
// (the server-side session teardown runs the normal cleanup/deregister path).
func (s *tlsSession) closeRevoked() {
	s.closeOnce.Do(func() {
		if nc := s.conn.NetConn(); nc != nil {
			_ = nc.Close()
			return
		}
		_ = s.conn.Close()
	})
}
