package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
)

// TCPTransport is a plain TCP listener with the Phase 3.5/3.6 plain-TCP
// hardening applied at Accept time:
//
//   - Plain-TCP admission policy (PlainPolicy): a peer is admitted only if
//     the configured plain_allowed mode allows its IP. Rejected peers are
//     gracefully closed and logged for the audit trail; they are NEVER
//     handed up to the server's spawnSession.
//   - TCP keepalive: every admitted *net.TCPConn gets SetKeepAlive(true) at
//     the OS-default interval, so a half-open peer (crash, cable pull) is
//     eventually reaped by the kernel even if it never sends an idle-timeout
//     -triggering byte.
//
// Idle timeout and connection-count limits are NOT here: they need the
// server's per-transport accept path (which owns spawnSession + the session
// lifecycle), so they live there. The plain-TCP policy IS here because it is
// a property of the plain wire: a future tcp_tls transport will not hold a
// PlainPolicy and so will not run this gate (see PlainPolicy doc).
type TCPTransport struct {
	host   string
	port   int
	policy PlainPolicy
	logger *slog.Logger

	mu       sync.Mutex
	listener net.Listener
	closed   bool
}

// NewTCP constructs a plain TCP transport bound to host:port on Listen, with
// the supplied plain-TCP admission policy. logger may be nil (a discard
// logger is substituted) — pass the server's logger so rejected-peer WARNs
// reach the operator's log.
func NewTCP(host string, port int, policy PlainPolicy, logger *slog.Logger) *TCPTransport {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &TCPTransport{host: host, port: port, policy: policy, logger: logger}
}

// NewTCPNoPolicy constructs a TCP transport with the plain-TCP admission gate
// effectively DISABLED (PlainAlways): every accepted connection is handed up
// without the IP gate. This is the base transport for the TLS-wrapping path
// (Phase 3.3): TLS is the authentication, so a TLS peer must NOT also be run
// through the plaintext IP gate. The gate is absent-by-construction rather
// than skipped via a flag — there is nothing to forget to set. Never use this
// for a PLAIN (un-wrapped) TCP listener.
func NewTCPNoPolicy(host string, port int, logger *slog.Logger) *TCPTransport {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &TCPTransport{host: host, port: port, policy: PlainPolicy{mode: PlainAlways}, logger: logger}
}

// Listen binds the TCP listener on host:port.
func (t *TCPTransport) Listen(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.host == "" {
		return errors.New("transport: tcp: empty host")
	}
	// Port 0 is allowed: the OS picks an ephemeral port, which is how tests
	// bind a free port (Addr reports the resolved port after Listen).
	// config.Validate enforces 1..65535 for operator config; the transport
	// layer only rejects out-of-range values.
	if t.port < 0 || t.port > 65535 {
		return fmt.Errorf("transport: tcp: invalid port %d", t.port)
	}

	addr := net.JoinHostPort(t.host, strconv.Itoa(t.port))
	lc := &net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("transport: tcp: listen %s: %w", addr, err)
	}

	t.mu.Lock()
	t.listener = ln
	t.mu.Unlock()
	return nil
}

// Accept returns one ADMITTED connection. It accepts from the OS listener,
// enables keepalive, then runs the plain-TCP policy gate: a peer the policy
// rejects is closed (with a best-effort SSIP-style error line) and logged,
// and Accept loops to the next OS-accepted connection. The connection
// returned to the caller has already passed the gate, so the server's accept
// loop never sees a policy-rejected peer.
//
// Before Listen, Accept returns an error wrapping net.ErrClosed.
func (t *TCPTransport) Accept() (net.Conn, error) {
	t.mu.Lock()
	ln := t.listener
	t.mu.Unlock()
	if ln == nil {
		return nil, fmt.Errorf("transport: tcp: accept before listen: %w", net.ErrClosed)
	}
	for {
		conn, err := ln.Accept()
		if err != nil {
			return nil, err
		}
		// Set keepalive unconditionally on the *net.TCPConn before the policy
		// gate. A peer we are about to reject gains nothing from it, but an
		// admitted peer must have it set before we hand the conn up, and doing
		// it once here (rather than only on the admit path) is simplest and
		// cheapest.
		enableKeepAlive(conn)

		ip := peerIP(conn)
		if t.policy.Allow(ip) {
			return conn, nil
		}
		t.rejectPlain(conn, ip)
		// Loop and accept the next connection; the rejected one is closed.
	}
}

// rejectPlain closes a policy-rejected connection after a best-effort
// SSIP-style error line, and logs the rejection for the audit trail.
func (t *TCPTransport) rejectPlain(conn net.Conn, ip net.IP) {
	peer := "unknown"
	if ip != nil {
		peer = ip.String()
	}
	// Best-effort, cheap, non-blocking-ish courtesy line so a well-behaved
	// SSIP client gets a reason rather than a bare RST. We do not set a
	// write deadline (a stuck write here just means we Close immediately
	// after, and the kernel reaps it); the error is ignored by design.
	_, _ = io.WriteString(conn, "402 ERR CONNECTION REJECTED\r\n")
	_ = conn.Close()
	t.logger.Warn("tcp: plain connection rejected",
		slog.String("policy", t.policy.Mode().String()),
		slog.String("peer", peer))
}

// enableKeepAlive turns on OS-default TCP keepalive for a *net.TCPConn. We do
// not set a custom keepalive period: the OS default (typically ~2h to first
// probe on Linux) is sufficient to reap dead half-open peers, and the idle
// timeout in the session read loop handles the application-level "stalled
// client" case on a much shorter horizon. A non-*net.TCPConn (should not
// happen for a TCP listener) is left untouched.
func enableKeepAlive(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
	}
}

// Close closes the listener. Idempotent.
func (t *TCPTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	ln := t.listener
	t.mu.Unlock()

	if ln == nil {
		return nil
	}
	if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("transport: tcp: close listener: %w", err)
	}
	return nil
}

// Name returns "tcp".
func (t *TCPTransport) Name() string { return "tcp" }

// Addr returns the bound address (after Listen this reflects the resolved
// address, e.g. an ephemeral port chosen for ":0"). Before Listen it
// returns the configured host:port.
func (t *TCPTransport) Addr() string {
	t.mu.Lock()
	ln := t.listener
	t.mu.Unlock()
	if ln != nil {
		return ln.Addr().String()
	}
	return net.JoinHostPort(t.host, strconv.Itoa(t.port))
}
