// Package transport abstracts the listener layer of the voicego SSIP
// front-end so the server can accept connections over more than one wire
// (a UNIX domain socket, a TCP port, later TLS variants of either) without
// the server or session code knowing which.
//
// The contract is deliberately a thin shim over net.Listener: each
// Transport binds in Listen, hands out one net.Conn per Accept, and
// releases its resources in Close. The server treats every accepted
// net.Conn identically regardless of which Transport produced it, so the
// SSIP read loop, the per-session writer, and the dispatcher path are all
// transport-agnostic.
//
// Phase 3.2 shipped two implementations — unix and tcp. Phase 3.5/3.6 add
// the plain-TCP hardening: the TCP transport now applies a plain-TCP
// admission policy (PlainPolicy) and TCP keepalive at Accept time, while the
// connection-count limits and the per-connection idle timeout live in the
// server's per-transport accept path (it owns spawnSession and the session
// lifecycle). TLS wrappers (Phase 3.3) and binary framing (3.4) remain out
// of scope here and live in their own tasks; the PlainPolicy gate is built
// so a future tcp_tls transport simply does not run it.
package transport

import (
	"context"
	"net"
)

// Transport is one listener the server drives. Implementations are
// constructed already configured (path, host:port, …) and only bind their
// underlying resources when Listen is called.
//
// Lifecycle: Listen → Accept (repeatedly) → Close. After Close, Accept
// returns an error wrapping net.ErrClosed. Accept and Close are safe to
// call from different goroutines (the server's per-transport accept loop
// calls Accept while Shutdown calls Close); a Transport must therefore
// tolerate a concurrent Close unblocking an in-flight Accept, which is the
// behaviour net.Listener already guarantees.
type Transport interface {
	// Listen binds and prepares the underlying listener. ctx is honoured
	// for cancellation up to the point the socket is bound; it does not
	// govern the lifetime of the listener (that is Close's job). Calling
	// Listen more than once is a programming error.
	Listen(ctx context.Context) error

	// Accept blocks until one connection arrives and returns it, or returns
	// an error. After Close, Accept returns an error wrapping net.ErrClosed.
	Accept() (net.Conn, error)

	// Close releases the listener and any owned filesystem artefacts (the
	// UNIX transport unlinks its socket file here). Idempotent: a second
	// Close returns nil. Close before Listen is a no-op.
	Close() error

	// Name is a stable identifier for logs and diagnostics: "unix", "tcp"
	// (later "unix+tls", "tcp+tls"). It is not the bound address.
	Name() string

	// Addr is the bound address as a string ("/run/user/1000/voicego.sock",
	// "127.0.0.1:6560"), valid only after a successful Listen. Before Listen
	// it returns the configured target. Used for startup logging.
	Addr() string
}
