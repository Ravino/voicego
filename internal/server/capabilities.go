package server

import (
	"strings"

	"voicego/internal/ssip"
)

// Capabilities is a read-only snapshot of what this server instance supports,
// computed ONCE at server construction (New) from the bound transports and the
// binary-framing cap, and handed to every session by value (constructor
// injection — no global mutable state, no reaching into package globals from a
// handler). The X-CAPABILITIES extension verb (Phase 3.7) serialises this into
// a multi-line SSIP reply.
//
// The snapshot is immutable for the life of the Server: transports are bound in
// New and never change, and the version + frame cap are constants/config. A
// session reads its copy without locking.
type Capabilities struct {
	// Version is the voicego server version (server.Version).
	Version string
	// BinaryFormatVersion is the binary-framing wire format version
	// (ssip.FormatVersion1). The text framing has no version.
	BinaryFormatVersion int
	// MaxFrameSize is the effective binary max-frame-size cap in bytes.
	MaxFrameSize int
	// Transports is the per-transport capability list, one per bound listener,
	// in binding order.
	Transports []TransportCapability
	// MTLS reports whether any bound transport is mTLS-wrapped (TLS is the only
	// peer-auth mechanism; a TLS-wrapped transport is an mTLS transport here).
	MTLS bool
}

// TransportCapability describes one bound transport for X-CAPABILITIES.
type TransportCapability struct {
	// Name is the transport's stable kind: "unix", "tcp", "unix+tls",
	// "tcp+tls" (transport.Transport.Name()).
	Name string
	// TLS reports whether this transport is TLS-wrapped (the "+tls" suffix).
	TLS bool
}

// snapshotCapabilities builds the immutable Capabilities snapshot from the
// server's bound transports. Called once in New, after the transports are
// bound, so transport.Name() reflects the wrapper ("unix+tls" etc.). TLS is
// detected by the "+tls" name suffix the TLSTransport wrapper appends — the
// transport layer's stable contract for "this wire is TLS-wrapped" — so the
// server need not import crypto/tls or unwrap conns to know its own posture.
func (s *Server) snapshotCapabilities() Capabilities {
	caps := Capabilities{
		Version:             Version,
		BinaryFormatVersion: ssip.FormatVersion1,
		MaxFrameSize:        s.maxFrameSize,
		Transports:          make([]TransportCapability, 0, len(s.transports)),
	}
	for _, bt := range s.transports {
		name := bt.name
		isTLS := strings.HasSuffix(name, "+tls")
		caps.Transports = append(caps.Transports, TransportCapability{Name: name, TLS: isTLS})
		if isTLS {
			caps.MTLS = true
		}
	}
	return caps
}
