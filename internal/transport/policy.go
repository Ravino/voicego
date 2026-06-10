package transport

import (
	"fmt"
	"net"
)

// PlainMode is the plain-TCP admission policy. It governs which peers a
// plain (non-TLS) TCP transport will accept. The values mirror config's
// plain_allowed enum; conversion happens in NewPlainPolicy.
type PlainMode int

const (
	// PlainNever rejects every plain-TCP connection.
	PlainNever PlainMode = iota
	// PlainLoopbackOnly accepts only loopback peers (127.0.0.0/8, ::1).
	PlainLoopbackOnly
	// PlainSubnets accepts only peers inside the configured CIDR list.
	PlainSubnets
	// PlainAlways accepts every peer.
	PlainAlways
)

// String renders the mode as its config token, for logs.
func (m PlainMode) String() string {
	switch m {
	case PlainNever:
		return "never"
	case PlainLoopbackOnly:
		return "loopback_only"
	case PlainSubnets:
		return "subnets"
	case PlainAlways:
		return "always"
	default:
		return "unknown"
	}
}

// PlainPolicy is the admission gate applied to plain-TCP connections. It is
// constructed once (subnets parsed up front, never per-accept) and consulted
// on every Accept by the plain TCPTransport.
//
// PlainPolicy deliberately lives at the PLAIN-TCP layer only. A future
// tcp_tls transport (Phase 3.3) is exempt by construction: it simply does
// not hold or consult a PlainPolicy, so a TLS-authenticated peer is never
// run through the plaintext gate. There is no bypass flag to forget to set —
// the gate is absent rather than skipped.
type PlainPolicy struct {
	mode    PlainMode
	subnets []*net.IPNet
}

// NewPlainPolicy builds a PlainPolicy from the config-level mode token and
// CIDR list. The CIDRs are parsed once here; an unparseable CIDR is an error
// (config.Validate already rejects these, so this is defence-in-depth for
// programmatic construction). For modes other than "subnets" the CIDR list
// is ignored.
func NewPlainPolicy(mode string, subnets []string) (PlainPolicy, error) {
	var p PlainPolicy
	switch mode {
	case "never":
		p.mode = PlainNever
	case "loopback_only", "":
		p.mode = PlainLoopbackOnly
	case "subnets":
		p.mode = PlainSubnets
	case "always":
		p.mode = PlainAlways
	default:
		return PlainPolicy{}, fmt.Errorf("transport: invalid plain_allowed %q", mode)
	}
	if p.mode == PlainSubnets {
		p.subnets = make([]*net.IPNet, 0, len(subnets))
		for _, c := range subnets {
			_, n, err := net.ParseCIDR(c)
			if err != nil {
				return PlainPolicy{}, fmt.Errorf("transport: invalid CIDR %q: %w", c, err)
			}
			p.subnets = append(p.subnets, n)
		}
	}
	return p, nil
}

// Mode returns the configured admission mode (for startup logging).
func (p PlainPolicy) Mode() PlainMode { return p.mode }

// Allow reports whether a peer at ip should be admitted under this policy.
// A nil ip (peer address could not be parsed) is rejected by every mode
// except PlainAlways — we never admit an unidentifiable peer under a
// loopback/subnet restriction.
func (p PlainPolicy) Allow(ip net.IP) bool {
	switch p.mode {
	case PlainAlways:
		return true
	case PlainNever:
		return false
	case PlainLoopbackOnly:
		return ip != nil && ip.IsLoopback()
	case PlainSubnets:
		if ip == nil {
			return false
		}
		for _, n := range p.subnets {
			if n.Contains(ip) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// ClientIdentity returns the identity key used for the per-client connection
// limit and the audit log. The seam Phase 3.3 documented is now wired:
//
//   - A TLS conn (the mTLS path) keys on the peer certificate CERT_ID
//     (hex(sha256(cert.Raw)[:16]), 3.3.5). cert_id is a stronger, stable
//     identity than a source IP — it survives NAT, follows the credential, and
//     is unique across issuers (unlike a bare serial) — so the per-client limit
//     binds to the authenticated principal. Two connections presenting the SAME
//     client cert share one cert_id and thus one per-client bucket. NOTE: the
//     REVOKED check still keys on serial (revoked.txt is serials) and audit logs
//     still carry the serial; only this identity/limit key is cert_id.
//   - A plain TCP conn keys on the peer IP (string form), unchanged.
//   - A UNIX peer's RemoteAddr carries no meaningful IP ("@" or empty), so it
//     returns the unixIdentity constant; the per-client limit there degenerates
//     into the per-transport limit, which is the documented intended behaviour
//     (UNIX sockets are filesystem-permission gated).
//
// Callers (the server's per-transport accept path) treat the result as an
// opaque string. The TLS branch is checked first because a *tls.Conn also has
// an IP-bearing RemoteAddr (when wrapping TCP), and the cert_id must win for a
// TLS conn.
func ClientIdentity(conn net.Conn) string {
	if certID, ok := tlsCertIDFromConn(conn); ok {
		return certID
	}
	if ip := peerIP(conn); ip != nil {
		return ip.String()
	}
	return unixIdentity
}

// unixIdentity is the shared per-client key for UNIX peers (no per-peer IP).
const unixIdentity = "@unix"

// peerIP extracts the remote IP from a connection's RemoteAddr. Returns nil
// when the address is not an IP-bearing address (e.g. a UNIX peer) or cannot
// be parsed.
func peerIP(conn net.Conn) net.IP {
	switch a := conn.RemoteAddr().(type) {
	case *net.TCPAddr:
		return a.IP
	case *net.UDPAddr:
		return a.IP
	default:
		host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
		if err != nil {
			return nil
		}
		return net.ParseIP(host)
	}
}
