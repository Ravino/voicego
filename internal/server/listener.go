package server

import (
	"sync"
	"sync/atomic"
	"time"

	itransport "voicego/internal/transport"
	apitransport "voicego/pkg/api/transport"
)

// Policy is the per-transport hardening the SERVER's accept path enforces: the
// idle-read timeout passed to each session, and the two connection-count limits
// enforced before a session is spawned. (The transport-level hardening — the
// plain-TCP admission gate, keepalive, the mTLS handshake pool — is enforced
// INSIDE the transport.Plugin via its Listen Options, not here.) One Policy
// accompanies each transport in New; the server keeps a live counter set per
// transport.
//
// Zero value = no idle timeout (infinite) and limits of zero. A zero limit
// is treated as "no limit" by the accept path, but main always supplies the
// config-validated positive defaults, so an unconstrained transport only
// arises in tests that opt out explicitly.
type Policy struct {
	// IdleTimeout is the per-connection idle read timeout handed to each
	// session on this transport. 0 means infinite (no deadline). The
	// per-transport-type default (TCP-unset → 1h, UNIX-unset → infinite) is
	// resolved by the caller (main) before it reaches here; the server
	// applies whatever it is given verbatim.
	IdleTimeout time.Duration
	// MaxConnections caps concurrent sessions on this transport. 0 = no cap.
	MaxConnections int
	// MaxConnectionsPerClient caps concurrent sessions per client identity
	// (peer IP for plain, mTLS cert_id when present). 0 = no cap.
	MaxConnectionsPerClient int
}

// Listener pairs a transport.Plugin with the address + Options it should Listen
// on and the server-side Policy. New takes a slice of these and calls
// Plugin.Listen on each. Construct via NewPluginListener (the config-factory
// path main uses) or NewListener (the pre-built Phase 3 transport path the
// tests use).
type Listener struct {
	// Plugin is the transport.Plugin the server binds (Plugin.Listen) and then
	// accepts on (Listener.Accept → Connection).
	Plugin apitransport.Plugin
	// Addr is the Listen target passed to Plugin.Listen (a socket path for
	// UNIX, a "host:port" for TCP). Empty for a pre-bound passthrough plugin
	// that ignores it.
	Addr string
	// Options is the per-listen transport configuration passed to Plugin.Listen
	// (plain-TCP policy, keepalive, the mTLS signal, frame-size cap).
	Options apitransport.Options
	// Policy is the server-enforced idle timeout + connection limits.
	Policy Policy
}

// NewPluginListener pairs a transport.Plugin with its Listen address, Options,
// and server-side Policy. This is the factory path: main builds the Plugin via
// internal/transport.New*Plugin and the address/Options from config.
func NewPluginListener(p apitransport.Plugin, addr string, opts apitransport.Options, policy Policy) Listener {
	return Listener{Plugin: p, Addr: addr, Options: opts, Policy: policy}
}

// NewListener pairs an ALREADY-CONSTRUCTED Phase 3 transport with its policy by
// wrapping it in a pre-bound passthrough Plugin. The transport was configured at
// construction (path, host:port, plain policy, TLS wrap), so the Listen
// addr/Options are unused. This keeps the many call sites that build a concrete
// transport.NewUnix / NewTCP / NewTLSTransport working unchanged while the
// server internally consumes the transport.Plugin interface.
func NewListener(tr itransport.Transport, policy Policy) Listener {
	return Listener{Plugin: itransport.PluginForTransport(tr), Policy: policy}
}

// boundTransport is the server's live, per-transport accounting: the bound
// transport.Listener, its policy, the active-session counter, and the per-client
// (identity → count) map. All counter mutations go through admit/release so the
// increment-then-spawn and the decrement-on-exit stay paired exactly once per
// accepted-and-spawned connection.
type boundTransport struct {
	ln     apitransport.Listener
	name   string // transport Info().Name, for logs
	policy Policy
	// alive is true while the accept loop for this transport is running
	// (including panic-restarted iterations). Read by Server.Healthy for the
	// watchdog predicate.
	alive atomic.Bool

	mu        sync.Mutex
	active    int            // total live sessions on this transport
	perClient map[string]int // identity → live session count
}

// newBoundTransport records a bound listener with its name and policy.
func newBoundTransport(ln apitransport.Listener, name string, policy Policy) *boundTransport {
	return &boundTransport{
		ln:        ln,
		name:      name,
		policy:    policy,
		perClient: make(map[string]int),
	}
}

// admit reserves a session slot for a connection whose client identity is
// id. It returns ok=true and increments both counters atomically when the
// connection is within both the per-transport and per-client limits;
// otherwise it returns ok=false (and reason for the audit log) without
// mutating any counter. A matched admit MUST be paired with exactly one
// release once the session ends.
func (b *boundTransport) admit(id string) (ok bool, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.policy.MaxConnections > 0 && b.active >= b.policy.MaxConnections {
		return false, "max_connections"
	}
	if b.policy.MaxConnectionsPerClient > 0 && b.perClient[id] >= b.policy.MaxConnectionsPerClient {
		return false, "max_connections_per_client"
	}
	b.active++
	b.perClient[id]++
	return true, ""
}

// release returns a session slot reserved by a prior admit for identity id.
// Called exactly once per admitted-and-spawned connection when the session
// goroutine exits.
func (b *boundTransport) release(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active > 0 {
		b.active--
	}
	if n := b.perClient[id]; n > 1 {
		b.perClient[id] = n - 1
	} else {
		delete(b.perClient, id)
	}
}

// activeCount reports the live session count for this transport (tests).
func (b *boundTransport) activeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.active
}

// idleTimeout reports the deadline a session on this transport applies.
// 0 means infinite.
func (b *boundTransport) idleTimeout() time.Duration { return b.policy.IdleTimeout }

// identity extracts the per-client limit key for a Connection from its
// PeerInfo: the mTLS cert_id when present, else the network peer. This is the
// FROZEN Phase 3 ClientIdentity policy, now expressed over the v2 PeerInfo.
func identity(conn apitransport.Connection) string {
	return apitransport.ClientIdentity(conn.PeerInfo())
}
