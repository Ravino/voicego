package transport

// plugin.go wraps the FROZEN Phase 3 transport stack (UnixTransport,
// TCPTransport, TLSTransport) behind the v2 pkg/api/transport.Plugin interface
// (sub-phase 4.6). It is a PURE INTERFACE-WRAPPING layer: it constructs and
// drives the existing Phase 3 transports unchanged and adapts their
// Listen/Accept(net.Conn)/Close/Name/Addr surface to the
// Plugin/Listener/Connection shape. No Phase 3 internals (the mTLS handshake
// worker-pool, VerifyConnection, the revoked hotload, the plain-TCP admission
// gate, keepalive, the cert-bound identity) are touched — they run exactly as
// before, just behind the new interface.
//
// In-process, NOT a real plugin: these adapters are ordinary Go values the
// server holds directly; there is no subprocess, gRPC, or .so. The transports
// are pure Go (no CGO, no _real build tags) — they are config-gated, not
// build-tag-gated — so this file carries no build-tag concern.
//
// Lifecycle ownership note (mTLS): the TLSManager is process-wide and its
// watchers/SIGHUP reload are owned by main, exactly as in Phase 3. The factory
// here takes an already-constructed *TLSManager and only wraps the opted-in
// transport in mTLS; it never owns the manager's Start/Stop/Reload lifecycle.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"

	apitransport "voicego/pkg/api/transport"
)

// compile-time assertions: the adapters satisfy the v2 interface.
var (
	_ apitransport.Plugin     = (*plugin)(nil)
	_ apitransport.Listener   = (*listenerAdapter)(nil)
	_ apitransport.Connection = (*connAdapter)(nil)
)

// builderFunc constructs a fresh, unbound Phase 3 Transport for one Listen
// call. addr is the transport-specific target (a filesystem path for UNIX, a
// "host:port" for TCP) and opts is the v2 per-listen configuration. The builder
// closes over whatever construction-time material the transport kind needs (the
// plain-TCP policy, the *TLSManager), so the returned plugin is reusable.
type builderFunc func(addr string, opts apitransport.Options) (Transport, error)

// plugin is the in-process Plugin adapter: it reports a static Info and, on
// Listen, builds the underlying Phase 3 Transport, binds it (Transport.Listen),
// and hands back a listenerAdapter. It is the host-side analogue of sink.Plugin.
type plugin struct {
	info  apitransport.Info
	build builderFunc
}

// Info returns the transport's static identity + capabilities.
func (p *plugin) Info() apitransport.Info { return p.info }

// Listen builds the underlying Phase 3 transport for addr/opts and binds it.
// ctx is honoured up to the point the socket is bound (Transport.Listen passes
// it to net.ListenConfig); it does not govern the Listener's lifetime. On a
// build or bind failure no listener is returned.
func (p *plugin) Listen(ctx context.Context, addr string, opts apitransport.Options) (apitransport.Listener, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tr, err := p.build(addr, opts)
	if err != nil {
		return nil, err
	}
	if err := tr.Listen(ctx); err != nil {
		return nil, err
	}
	return &listenerAdapter{tr: tr}, nil
}

// listenerAdapter adapts a bound Phase 3 Transport to apitransport.Listener.
// Accept/Close/Addr delegate straight to the underlying transport; Accept wraps
// each accepted net.Conn in a connAdapter so the server sees a Connection. The
// underlying Transport already provides the Accept/Close concurrency guarantee
// (Close unblocks an in-flight Accept with net.ErrClosed), so this adapter adds
// no synchronisation of its own.
type listenerAdapter struct {
	tr Transport
}

// Accept returns the next admitted connection wrapped as a Connection. For a
// TLS transport the wrapped net.Conn is the *tlsConn whose handshake has already
// completed, so PeerInfo carries the verified cert identity. Errors (including
// net.ErrClosed after Close) propagate verbatim from the underlying transport.
func (l *listenerAdapter) Accept() (apitransport.Connection, error) {
	c, err := l.tr.Accept()
	if err != nil {
		return nil, err
	}
	return newConnAdapter(c), nil
}

// Close releases the underlying transport (the UNIX transport unlinks its
// socket file here). Idempotent — the Phase 3 transports guarantee it.
func (l *listenerAdapter) Close() error { return l.tr.Close() }

// Addr is the bound address string.
func (l *listenerAdapter) Addr() string { return l.tr.Addr() }

// connAdapter adapts an accepted Phase 3 net.Conn to apitransport.Connection.
// It embeds the net.Conn so Read/Write/Close are the connection's own (the
// *tlsConn wrapper's Close — which deregisters the mTLS session from the
// by-serial registry — is therefore preserved), and computes PeerInfo once at
// construction from the connection's identity.
//
// The server's session layer needs the richer net.Conn surface (SetReadDeadline
// for the idle timeout, RemoteAddr for logs) that the narrow Connection
// interface deliberately omits; netConn exposes the wrapped net.Conn for that,
// so the session path stays byte-for-byte identical to Phase 3.
type connAdapter struct {
	net.Conn
	peer apitransport.PeerInfo
}

// WrapConn adapts a raw Phase 3 net.Conn to apitransport.Connection, computing
// its PeerInfo from the same identity helpers the listener adapter uses. It is
// the seam for code (and tests) that holds a net.Conn directly — e.g. a
// hand-built *tls.Conn or a net.Pipe half — and needs a transport.Connection to
// hand to the server/session layer. The wrapped net.Conn is exposed via netConn
// so the session keeps its deadline/address surface.
func WrapConn(c net.Conn) apitransport.Connection { return newConnAdapter(c) }

// newConnAdapter wraps c, snapshotting its peer identity. The identity is
// derived from the SAME Phase 3 helpers the server used before the wrap
// (CertBoundIdentityOf for the cert-bound mTLS identity, ClientIdentity's IP
// rule for a plain peer), so the per-client-limit key and the session's bound
// cert identity are unchanged.
func newConnAdapter(c net.Conn) *connAdapter {
	return &connAdapter{Conn: c, peer: peerInfoOf(c)}
}

// PeerInfo returns the connection's peer identity, computed at accept time.
func (c *connAdapter) PeerInfo() apitransport.PeerInfo { return c.peer }

// netConn exposes the wrapped net.Conn so the server can keep using the
// deadline/addr surface the narrow Connection interface omits, without
// unwrapping to a transport-specific concrete type.
func (c *connAdapter) netConn() net.Conn { return c.Conn }

// peerInfoOf builds the v2 PeerInfo for an accepted Phase 3 net.Conn.
//
// NetworkAddr is the PLAIN per-client-limit KEY, NOT the raw RemoteAddr: the
// peer IP (no port) for a TCP conn, or the shared unixIdentity ("@unix") for a
// UNIX conn — exactly the value FROZEN Phase 3 ClientIdentity returned on its
// non-TLS branch. (apitransport.ClientIdentity returns NetworkAddr verbatim for
// a plain peer, so NetworkAddr MUST already be that key, or the per-client limit
// would bucket per-port instead of per-IP.) Keying on IP-not-IP:port preserves
// the Phase 3 semantics byte-for-byte.
//
// On an mTLS conn the verified cert-bound identity (CertID / DisplayName /
// AuditSerial) is read via CertBoundIdentityOf — the exact identity Phase 3
// keyed the per-client limit and the session on — and apitransport.ClientIdentity
// then keys on CertID, not NetworkAddr.
func peerInfoOf(c net.Conn) apitransport.PeerInfo {
	pi := apitransport.PeerInfo{NetworkAddr: networkKey(c)}
	if cb, ok := CertBoundIdentityOf(c); ok {
		pi.TLS = true
		pi.CertID = cb.CertID
		pi.DisplayName = cb.DisplayName
		pi.AuditSerial = cb.AuditSerial
	}
	return pi
}

// networkKey is the plain per-client-limit key for a conn: the peer IP for a
// TCP/UDP conn, else the shared unixIdentity for a UNIX (or otherwise
// non-IP-bearing) peer. It is the FROZEN Phase 3 ClientIdentity non-TLS branch.
func networkKey(c net.Conn) string {
	if ip := peerIP(c); ip != nil {
		return ip.String()
	}
	return unixIdentity
}

// PluginForTransport wraps an ALREADY-CONSTRUCTED Phase 3 Transport as a
// Plugin whose Listen binds that exact transport (ignoring the Listen addr/opts
// — the transport was already configured at construction). It is the
// "pre-bound passthrough" adapter the server uses when a caller hands it a
// concrete Phase 3 transport (the integration/unit tests that build a
// transport.NewUnix / NewTCP / NewTLSTransport directly) rather than going
// through the config factory. Info is derived from the transport's Name()/TLS
// shape. The wrapped transport instance is shared with the caller, so its Addr()
// reflects the bound address after the server's Listen runs.
func PluginForTransport(tr Transport) apitransport.Plugin {
	tls := transportIsTLS(tr)
	return &plugin{
		info: apitransport.Info{Name: tr.Name(), Caps: apitransport.Caps{TLS: tls, Stream: true}},
		build: func(_ string, _ apitransport.Options) (Transport, error) {
			return tr, nil
		},
	}
}

// transportIsTLS reports whether tr authenticates peers with mTLS. The single
// TLS-wrapping transport is *TLSTransport; everything else is plaintext.
func transportIsTLS(tr Transport) bool {
	_, ok := tr.(*TLSTransport)
	return ok
}

// FactoryConfig is the per-transport material the factory needs that is NOT on
// the v2 Options: the construction-time logger (for the Phase 3 transports'
// rejected-peer / handshake-failure WARNs) and, for an mTLS transport, the
// process-wide *TLSManager (built + lifecycle-owned by main, never by the
// factory). The transport KIND is chosen by NewUnixPlugin / NewTCPPlugin /
// NewMTLSPlugin rather than a string enum, so an unhandled kind is a
// compile-time, not a runtime, error.
type FactoryConfig struct {
	// Logger is passed to the underlying Phase 3 transports. nil is tolerated
	// (the transports substitute a discard logger).
	Logger *slog.Logger
	// TLSManager is the process-wide mTLS manager, REQUIRED for an mTLS plugin
	// and ignored otherwise. The factory wraps the base transport with
	// NewTLSTransport(base, TLSManager, Logger); it never Starts/Stops/Reloads
	// it — that lifecycle is main's, unchanged from Phase 3.
	TLSManager *TLSManager
}

// NewUnixPlugin returns a Plugin that, on Listen, binds a UNIX domain socket at
// the Listen addr (the socket path). It wraps the FROZEN UnixTransport
// unchanged (socket-dir mkdir, stale-socket removal, 0o600 chmod,
// unlink-on-close). Info reports "unix", Caps{TLS:false, Stream:true}.
func NewUnixPlugin(_ FactoryConfig) apitransport.Plugin {
	return &plugin{
		info: apitransport.Info{Name: "unix", Caps: apitransport.Caps{Stream: true}},
		build: func(addr string, _ apitransport.Options) (Transport, error) {
			return NewUnix(addr), nil
		},
	}
}

// NewTCPPlugin returns a Plugin that, on Listen, binds a PLAIN TCP listener at
// the Listen addr ("host:port"). It wraps the FROZEN gated TCPTransport: the
// plain-TCP admission policy (Options.PlainPolicy + PlainAllowedSubnets) and
// keepalive run exactly as in Phase 3. Info reports "tcp", Caps{TLS:false,
// Stream:true}. The policy is parsed per-Listen from Options (NewPlainPolicy);
// an invalid policy/CIDR surfaces as a Listen error.
// NewUnixActivatedPlugin returns a Plugin that, on Listen, adopts an already
// bound systemd socket-activation *net.UnixListener instead of binding a new
// socket. Info reports "unix" like NewUnixPlugin; the activated transport
// takes the sidecar instance lock, validates path/inode, and never unlinks the
// socket on Close.
func NewUnixActivatedPlugin(_ FactoryConfig, ln *net.UnixListener) apitransport.Plugin {
	return &plugin{
		info: apitransport.Info{Name: "unix", Caps: apitransport.Caps{Stream: true}},
		build: func(addr string, _ apitransport.Options) (Transport, error) {
			if ln == nil {
				return nil, errors.New("transport: unix activated plugin requires a listener")
			}
			return NewUnixFromListener(addr, ln), nil
		},
	}
}

func NewTCPPlugin(cfg FactoryConfig) apitransport.Plugin {
	return &plugin{
		info: apitransport.Info{Name: "tcp", Caps: apitransport.Caps{Stream: true}},
		build: func(addr string, opts apitransport.Options) (Transport, error) {
			host, port, err := splitHostPort(addr)
			if err != nil {
				return nil, err
			}
			policy, err := NewPlainPolicy(opts.PlainPolicy, opts.PlainAllowedSubnets)
			if err != nil {
				return nil, fmt.Errorf("transport: tcp plain policy: %w", err)
			}
			return NewTCP(host, port, policy, cfg.Logger), nil
		},
	}
}

// NewUnixMTLSPlugin returns a Plugin that, on Listen, binds a UNIX socket at the
// Listen addr (the socket path) and upgrades every accepted connection to mTLS
// via the FROZEN TLSTransport (TLS 1.3 + RequireAndVerifyClientCert +
// VerifyConnection + the handshake worker-pool + the revoked hotload). The base
// UNIX transport has no plaintext gate to bypass; TLS adds the cryptographic
// peer identity. Info reports "unix+tls", Caps{TLS:true, Stream:true}.
//
// cfg.TLSManager MUST be non-nil; the factory does not construct it (main does,
// and owns its watcher/SIGHUP/reload lifecycle, unchanged from Phase 3).
func NewUnixMTLSPlugin(cfg FactoryConfig) apitransport.Plugin {
	return &plugin{
		info: apitransport.Info{Name: "unix+tls", Caps: apitransport.Caps{TLS: true, Stream: true}},
		build: func(addr string, _ apitransport.Options) (Transport, error) {
			if cfg.TLSManager == nil {
				return nil, errMissingTLSManager
			}
			return NewTLSTransport(NewUnix(addr), cfg.TLSManager, cfg.Logger), nil
		},
	}
}

// NewTCPMTLSPlugin returns a Plugin that, on Listen, binds a TCP listener at the
// Listen addr ("host:port") and upgrades every accepted connection to mTLS via
// the FROZEN TLSTransport. The base TCP listener is built WITHOUT a plain-TCP
// gate (NewTCPNoPolicy): TLS is the authentication, so the plaintext IP gate is
// absent by construction — the 3.5 seam preserved. Info reports "tcp+tls",
// Caps{TLS:true, Stream:true}. cfg.TLSManager MUST be non-nil.
func NewTCPMTLSPlugin(cfg FactoryConfig) apitransport.Plugin {
	return &plugin{
		info: apitransport.Info{Name: "tcp+tls", Caps: apitransport.Caps{TLS: true, Stream: true}},
		build: func(addr string, _ apitransport.Options) (Transport, error) {
			if cfg.TLSManager == nil {
				return nil, errMissingTLSManager
			}
			host, port, err := splitHostPort(addr)
			if err != nil {
				return nil, err
			}
			return NewTLSTransport(NewTCPNoPolicy(host, port, cfg.Logger), cfg.TLSManager, cfg.Logger), nil
		},
	}
}

// errMissingTLSManager is returned by an mTLS plugin's Listen when no
// TLSManager was supplied to the factory.
var errMissingTLSManager = errors.New("transport: mTLS plugin requires a TLSManager")

// splitHostPort parses a "host:port" Listen addr into the (host, int port) the
// Phase 3 TCP constructors take. A bare ":port" yields an empty host, which the
// Phase 3 TCP transport rejects at Listen ("empty host") — the same validation
// boundary as before; config.Validate supplies a concrete host.
func splitHostPort(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, fmt.Errorf("transport: tcp: invalid address %q: %w", addr, err)
	}
	port, perr := strconv.Atoi(portStr)
	if perr != nil {
		return "", 0, fmt.Errorf("transport: tcp: invalid port in %q: %w", addr, perr)
	}
	return host, port, nil
}
