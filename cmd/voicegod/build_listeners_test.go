package main

import (
	"log/slog"
	"testing"
	"time"

	"voicego/internal/config"
)

// TestBuildListeners_IdleDefaults exercises the per-transport-type idle
// default nuance: TCP-unset → 1h, UNIX-unset → infinite (0), and an explicit
// value (including 0) is honoured on either transport. This is the
// backward-compat behaviour the owner signed off on.
func TestBuildListeners_IdleDefaults(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	t.Run("both unset", func(t *testing.T) {
		root := config.Root{
			Transports: config.TransportsSection{
				Unix: config.UnixTransportSection{Enabled: true, Path: "/tmp/x.sock"},
				TCP:  config.TCPTransportSection{Enabled: true, Host: "127.0.0.1", Port: 6560, PlainAllowed: config.PlainAllowedLoopbackOnly},
			},
			SSIP: config.SSIPSection{Limits: config.SSIPLimitsSection{MaxConnections: 10, MaxConnectionsPerClient: 2}},
		}
		ls, err := buildListeners(root, nil, logger)
		if err != nil {
			t.Fatalf("buildListeners: %v", err)
		}
		// Order: unix first, tcp second (matches buildListeners).
		if got := ls[0].Policy.IdleTimeout; got != 0 {
			t.Errorf("unix unset idle = %v, want 0 (infinite)", got)
		}
		if got := ls[1].Policy.IdleTimeout; got != config.DefaultTCPIdleTimeout {
			t.Errorf("tcp unset idle = %v, want %v (1h default)", got, config.DefaultTCPIdleTimeout)
		}
	})

	t.Run("explicit values honoured", func(t *testing.T) {
		root := config.Root{
			Transports: config.TransportsSection{
				Unix: config.UnixTransportSection{
					Enabled: true, Path: "/tmp/x.sock",
					IdleTimeout: "30s", IdleTimeoutDur: 30 * time.Second, IdleTimeoutSet: true,
				},
				TCP: config.TCPTransportSection{
					Enabled: true, Host: "127.0.0.1", Port: 6560, PlainAllowed: config.PlainAllowedLoopbackOnly,
					IdleTimeout: "0s", IdleTimeoutDur: 0, IdleTimeoutSet: true,
				},
			},
			SSIP: config.SSIPSection{Limits: config.SSIPLimitsSection{MaxConnections: 10, MaxConnectionsPerClient: 2}},
		}
		ls, err := buildListeners(root, nil, logger)
		if err != nil {
			t.Fatalf("buildListeners: %v", err)
		}
		if got := ls[0].Policy.IdleTimeout; got != 30*time.Second {
			t.Errorf("unix explicit idle = %v, want 30s", got)
		}
		// TCP explicit 0s must stay 0 (infinite), NOT get the 1h default.
		if got := ls[1].Policy.IdleTimeout; got != 0 {
			t.Errorf("tcp explicit 0s idle = %v, want 0 (explicit infinite, not 1h)", got)
		}
	})

	t.Run("limits propagate to every transport", func(t *testing.T) {
		root := config.Root{
			Transports: config.TransportsSection{
				Unix: config.UnixTransportSection{Enabled: true, Path: "/tmp/x.sock"},
				TCP:  config.TCPTransportSection{Enabled: true, Host: "127.0.0.1", Port: 6560, PlainAllowed: config.PlainAllowedLoopbackOnly},
			},
			SSIP: config.SSIPSection{Limits: config.SSIPLimitsSection{MaxConnections: 42, MaxConnectionsPerClient: 7}},
		}
		ls, err := buildListeners(root, nil, logger)
		if err != nil {
			t.Fatalf("buildListeners: %v", err)
		}
		for i, l := range ls {
			if l.Policy.MaxConnections != 42 || l.Policy.MaxConnectionsPerClient != 7 {
				t.Errorf("listener[%d] limits = %d/%d, want 42/7",
					i, l.Policy.MaxConnections, l.Policy.MaxConnectionsPerClient)
			}
		}
	})
}
