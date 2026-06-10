// Package transport defines the listener-layer contract for voicego v2
// (SPEC_V2, ARCHITECTURE_V2.md "Transport interface"). Transports (UNIX / TCP /
// mTLS) stay IN-PROCESS in v2 — Phase 3 works and is frozen — but sit behind
// this clean, plugin-ready Go interface so a future v3 can wrap a custom wire
// (bin-SSIP, gRPC-transport, …) as an out-of-process plugin with a mechanical,
// not architectural, change.
//
// This package is INTERFACE + TYPES ONLY. The in-process implementations
// (re-homing the FROZEN Phase 3 internal/transport code behind this interface)
// land in sub-phase 4.6; the existing internal/transport package is the FROZEN
// Phase 3 base and is untouched by 4.2.
//
// The interface is deliberately SYMMETRIC with pkg/api/sink.Plugin and the
// engine gRPC contract (Info / Listen / per-connection IO / capabilities /
// Close): the symmetry is the "plugin-ready" guarantee.
//
// Phase 3 expressibility: this interface must capture everything the FROZEN
// Phase 3 transport layer does — UNIX and TCP listeners, optional mTLS on
// either, the plain-TCP admission policy, per-connection idle timeout, the
// per-transport connection-count + per-client limits, TCP keepalive, optional
// binary-SSIP framing limits, and crucially the mTLS cert-bound identity that
// keys the per-client limit (CertID / DisplayName / AuditSerial). See the type
// docs below for how each Phase 3 concept maps.
package transport

import (
	"context"
	"io"
	"time"
)

// Plugin is a transport type the server can bind. Implementations are
// constructed already addressed (the listen address is passed to Listen) and
// only bind their underlying resources when Listen is called.
//
// It is the symmetric analogue of the engine GetInfo + an Open: Info() reports
// identity/caps; Listen() opens the listener.
type Plugin interface {
	// Info returns the transport's identity and static capabilities (the
	// symmetric analogue of the engine GetInfo RPC / sink Info).
	Info() Info

	// Listen binds and prepares a Listener for addr under opts. addr is the
	// transport-specific target: a filesystem path for UNIX, a "host:port" for
	// TCP. ctx is honoured for cancellation up to the point the socket is bound;
	// it does not govern the Listener's lifetime (that is Listener.Close's job).
	Listen(ctx context.Context, addr string, opts Options) (Listener, error)
}

// Listener is one bound listener handed out by Plugin.Listen. Lifecycle:
// Accept (repeatedly) → Close. After Close, Accept returns an error wrapping
// net.ErrClosed. Accept and Close are safe to call from different goroutines
// (the server's accept loop calls Accept while Shutdown calls Close), matching
// the guarantee net.Listener already provides.
type Listener interface {
	// Accept blocks until one connection arrives and returns it, or returns an
	// error. After Close, Accept returns an error wrapping net.ErrClosed. For an
	// mTLS listener the returned Connection has already completed its handshake,
	// so Connection.PeerInfo carries the verified cert identity.
	Accept() (Connection, error)

	// Close releases the listener and any owned filesystem artefacts (the UNIX
	// transport unlinks its socket file here). Idempotent: a second Close
	// returns nil.
	Close() error

	// Addr is the bound address as a string ("/run/user/1000/voicego.sock",
	// "127.0.0.1:6560"), valid after a successful Listen. Used for startup
	// logging.
	Addr() string
}

// Connection is one accepted client connection. It is a plain
// io.ReadWriteCloser — the SSIP read loop, the per-session writer, and the
// dispatcher path are all transport-agnostic and treat every Connection
// identically — plus PeerInfo, which carries the peer identity (the mTLS
// cert-bound identity on a TLS connection; the network peer otherwise).
type Connection interface {
	io.ReadWriteCloser

	// PeerInfo returns the connection's peer identity. On an mTLS connection it
	// carries the verified cert-bound identity (CertID / DisplayName /
	// AuditSerial); on a plain connection it carries only the network peer.
	// ClientIdentity (below) derives the single per-client-limit key from it.
	PeerInfo() PeerInfo
}

// Info is the transport's identity plus static capabilities. Symmetric with the
// sink Info / engine GetInfo payload.
type Info struct {
	// Name is the stable transport identifier for logs and diagnostics:
	// "unix", "tcp", "unix+tls", "tcp+tls". It is not the bound address.
	Name string
	// Caps describes static transport behaviours.
	Caps Caps
}

// Caps describes static transport behaviours the server needs to know without a
// live listener.
type Caps struct {
	// TLS reports whether this transport authenticates peers with mTLS (so
	// accepted Connections carry a cert-bound PeerInfo and the per-client limit
	// keys on CertID rather than the network peer).
	TLS bool
	// Stream reports whether the transport is a reliable byte stream (true for
	// UNIX/TCP/TLS). All Phase 3 transports are stream transports; the bit
	// exists so a future datagram/framed transport can declare otherwise.
	Stream bool
}

// Options is the per-listen configuration. It carries everything the FROZEN
// Phase 3 transport + server accept path needs: the per-connection idle
// timeout, the per-transport connection-count + per-client limits, TCP
// keepalive, the plain-TCP admission policy, the optional mTLS config, and the
// optional binary-SSIP frame-size cap. A zero Options is a valid plaintext
// listener with no limits (the implementation applies the documented
// per-transport defaults).
type Options struct {
	// IdleTimeout is the per-connection idle read timeout. Zero means INFINITE
	// (no timeout) — the FROZEN UNIX default for the long-lived idle Orca/spd-say
	// connections; the TCP builder applies its own 1h default for a zero value
	// (DefaultTCPIdleTimeout). IdleTimeoutSet distinguishes "explicitly 0 /
	// infinite" from "unset, apply the per-transport default".
	IdleTimeout time.Duration
	// IdleTimeoutSet records whether IdleTimeout was explicitly configured, so
	// the builder can tell an explicit 0 (infinite) from an unset value.
	IdleTimeoutSet bool

	// MaxConnections is the per-transport concurrent-session ceiling (FROZEN
	// default 1000). Zero applies the default. Enforced in the accept path.
	MaxConnections int
	// MaxConnectionsPerClient is the per-client-identity concurrent-session
	// ceiling on this transport (FROZEN default 10). The client identity is
	// ClientIdentity(PeerInfo): the mTLS CertID when present, else the network
	// peer (the shared "@unix" key for a plain UNIX socket). Zero applies the
	// default.
	MaxConnectionsPerClient int

	// KeepAlive enables TCP keepalive (and KeepAlivePeriod sets its period) on
	// accepted TCP connections. Ignored by the UNIX transport.
	KeepAlive bool
	// KeepAlivePeriod is the TCP keepalive period when KeepAlive is true; zero
	// applies the OS default.
	KeepAlivePeriod time.Duration

	// PlainPolicy is the plain-TCP admission policy applied at Accept on a
	// NON-TLS TCP transport (one of "never", "loopback_only", "subnets",
	// "always"; FROZEN default "loopback_only"). It is NOT applied on a
	// TLS-wrapped transport — TLS is the authentication, so the plaintext IP
	// gate is absent on the TLS path. PlainAllowedSubnets is the CIDR allow-list
	// consulted when PlainPolicy == "subnets".
	PlainPolicy string
	// PlainAllowedSubnets is the CIDR allow-list for PlainPolicy == "subnets".
	PlainAllowedSubnets []string

	// TLS, when non-nil, wraps this listener in mutual TLS using the supplied
	// material; the accepted Connections then carry a cert-bound PeerInfo and
	// Info().Caps.TLS is true. Nil means a plaintext listener.
	TLS *TLSConfig

	// MaxFrameSize is the per-frame payload cap (bytes) for the OPTIONAL
	// binary-SSIP wire format (Phase 3.4). Zero applies the default
	// (DefaultMaxFrameSize, 1 MiB); only consulted on a binary connection.
	MaxFrameSize int
}

// TLSConfig is the mutual-TLS material for a TLS-wrapped transport, mirroring
// the FROZEN Phase 3 [mtls] section (MTLS_SETUP.md). Paths are PEM files loaded
// by the 4.6 implementation; RevokedSerialsPath is optional (missing → empty
// revoked set). The implementation requires a client cert
// (RequireAndVerifyClientCert) and verifies it against CAPath, then derives the
// cert-bound PeerInfo from the verified leaf.
type TLSConfig struct {
	// ServerCertPath / ServerKeyPath are the server's leaf cert + key (PEM).
	ServerCertPath string
	ServerKeyPath  string
	// CAPath is the trust anchor used to verify client certs (PEM).
	CAPath string
	// RevokedSerialsPath is an optional file of revoked client-cert serials;
	// empty/missing means no revocation list (WARN at startup).
	RevokedSerialsPath string
}

// PeerInfo is the identity of a Connection's peer. On an mTLS connection the
// CertBoundIdentity fields (CertID / DisplayName / AuditSerial) are populated
// from the verified leaf certificate; on a plain connection only NetworkAddr is
// meaningful and CertID is empty.
//
// This is the host-side mirror of the FROZEN Phase 3 transport.CertBoundIdentity
// (internal/transport/tls.go), carried on the v2 interface so the per-client
// limit can key on the cert identity exactly as Phase 3 does.
type PeerInfo struct {
	// NetworkAddr is the remote network address string (peer IP:port for TCP,
	// "@unix" or the socket path for UNIX). Always set.
	NetworkAddr string

	// TLS reports whether this peer was authenticated with mTLS. When false the
	// cert fields below are empty.
	TLS bool

	// CertID is the stable SECURITY identity of an mTLS peer:
	// hex(sha256(leaf.Raw)[:16]), 32 hex chars. It keys the per-client
	// connection limit (FROZEN Phase 3.6) and is the real client identity that
	// SSIP SET CLIENT_NAME MUST NOT be able to change. Empty on a plain peer.
	CertID string
	// DisplayName is the cosmetic label only: the leaf Subject CN. SSIP SET
	// CLIENT_NAME updates the session's display name, never CertID. Empty on a
	// plain peer.
	DisplayName string
	// AuditSerial is the canonical serial-hex of the leaf for audit logs; the
	// revoked check keys on this serial. Empty on a plain peer.
	AuditSerial string
}

// ClientIdentity derives the single per-client-limit key from a PeerInfo,
// matching the FROZEN Phase 3 transport.ClientIdentity policy: the mTLS CertID
// wins when present (so every connection bearing the same client cert shares
// one per-client bucket), else the network peer address. This is the host-side
// re-statement of internal/transport.ClientIdentity over the v2 PeerInfo type.
func ClientIdentity(p PeerInfo) string {
	if p.TLS && p.CertID != "" {
		return p.CertID
	}
	return p.NetworkAddr
}
