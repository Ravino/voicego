package config

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// baseDefaults is the minimal [defaults] block the transport/limit tests
// append after their [transports]/[ssip] sections so the loaded config is
// otherwise well-formed.
const baseDefaults = `
[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`

// TestLoad_IdleTimeout_ParseAndPresence checks that idle_timeout strings
// parse into durations and that the *Set presence flags distinguish unset
// from explicit (including explicit "0s" = infinite).
func TestLoad_IdleTimeout_ParseAndPresence(t *testing.T) {
	t.Run("both unset", func(t *testing.T) {
		root := writeRootText(t, `
[transports.unix]
enabled = true
path    = "/tmp/x.sock"

[transports.tcp]
enabled = true
host    = "127.0.0.1"
port    = 6560
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if loaded.Root.Transports.Unix.IdleTimeoutSet {
			t.Error("unix IdleTimeoutSet should be false when unset")
		}
		if loaded.Root.Transports.TCP.IdleTimeoutSet {
			t.Error("tcp IdleTimeoutSet should be false when unset")
		}
		if loaded.Root.Transports.Unix.IdleTimeoutDur != 0 {
			t.Errorf("unix IdleTimeoutDur = %v, want 0 when unset", loaded.Root.Transports.Unix.IdleTimeoutDur)
		}
	})

	t.Run("explicit values parse", func(t *testing.T) {
		root := writeRootText(t, `
[transports.unix]
enabled      = true
path         = "/tmp/x.sock"
idle_timeout = "45s"

[transports.tcp]
enabled      = true
host         = "127.0.0.1"
port         = 6560
idle_timeout = "2h"
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !loaded.Root.Transports.Unix.IdleTimeoutSet || loaded.Root.Transports.Unix.IdleTimeoutDur != 45*time.Second {
			t.Errorf("unix idle_timeout = %v (set=%v), want 45s/true",
				loaded.Root.Transports.Unix.IdleTimeoutDur, loaded.Root.Transports.Unix.IdleTimeoutSet)
		}
		if !loaded.Root.Transports.TCP.IdleTimeoutSet || loaded.Root.Transports.TCP.IdleTimeoutDur != 2*time.Hour {
			t.Errorf("tcp idle_timeout = %v (set=%v), want 2h/true",
				loaded.Root.Transports.TCP.IdleTimeoutDur, loaded.Root.Transports.TCP.IdleTimeoutSet)
		}
	})

	t.Run("explicit zero is set-and-infinite", func(t *testing.T) {
		root := writeRootText(t, `
[transports.tcp]
enabled      = true
host         = "127.0.0.1"
port         = 6560
idle_timeout = "0s"
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !loaded.Root.Transports.TCP.IdleTimeoutSet {
			t.Error("explicit 0s must record IdleTimeoutSet=true (distinct from unset)")
		}
		if loaded.Root.Transports.TCP.IdleTimeoutDur != 0 {
			t.Errorf("tcp idle_timeout 0s = %v, want 0", loaded.Root.Transports.TCP.IdleTimeoutDur)
		}
	})

	t.Run("malformed duration is a hard Load error", func(t *testing.T) {
		root := writeRootText(t, `
[transports.tcp]
enabled      = true
host         = "127.0.0.1"
port         = 6560
idle_timeout = "banana"
`+baseDefaults)
		if _, err := Load(t.Context(), root); err == nil {
			t.Fatal("Load: want error for malformed idle_timeout, got nil")
		}
	})
}

// TestLoad_PlainAllowed_Default confirms the plain_allowed default is
// loopback_only and the limits default to the documented positive values.
func TestLoad_Defaults_PlainAllowedAndLimits(t *testing.T) {
	root := writeRootText(t, `
[transports.tcp]
enabled = true
host    = "127.0.0.1"
port    = 6560
`+baseDefaults)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := loaded.Root.Transports.TCP.PlainAllowed; got != PlainAllowedLoopbackOnly {
		t.Errorf("plain_allowed default = %q, want %q", got, PlainAllowedLoopbackOnly)
	}
	if got := loaded.Root.SSIP.Limits.MaxConnections; got != DefaultMaxConnections {
		t.Errorf("max_connections default = %d, want %d", got, DefaultMaxConnections)
	}
	if got := loaded.Root.SSIP.Limits.MaxConnectionsPerClient; got != DefaultMaxConnectionsPerClient {
		t.Errorf("max_connections_per_client default = %d, want %d", got, DefaultMaxConnectionsPerClient)
	}
	if got := loaded.Root.SSIP.Limits.MaxFrameSize; got != DefaultMaxFrameSize {
		t.Errorf("max_frame_size default = %d, want %d", got, DefaultMaxFrameSize)
	}
}

// TestValidate_MaxFrameSize covers the binary-SSIP max_frame_size bounds
// (Phase 3.4): the 1 MiB default validates, an explicit value at the 16 MiB
// ceiling validates, a value above the ceiling is rejected, and an explicit
// non-positive value is rejected.
func TestValidate_MaxFrameSize(t *testing.T) {
	t.Run("default validates", func(t *testing.T) {
		root := writeRootText(t, `
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if loaded.Root.SSIP.Limits.MaxFrameSize != DefaultMaxFrameSize {
			t.Fatalf("default MaxFrameSize = %d, want %d", loaded.Root.SSIP.Limits.MaxFrameSize, DefaultMaxFrameSize)
		}
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = sinks["null"]
		if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
			t.Errorf("Validate default max_frame_size: %v", err)
		}
	})

	t.Run("ceiling validates", func(t *testing.T) {
		root := writeRootText(t, `
[ssip.limits]
max_frame_size = `+strconv.Itoa(MaxFrameSizeCeiling)+`
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = sinks["null"]
		if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
			t.Errorf("Validate at ceiling: %v", err)
		}
	})

	t.Run("above ceiling rejected", func(t *testing.T) {
		root := writeRootText(t, `
[ssip.limits]
max_frame_size = `+strconv.Itoa(MaxFrameSizeCeiling+1)+`
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = sinks["null"]
		err = Validate(t.Context(), loaded, engines, sinks, nil)
		var cfgErr *ConfigError
		if err == nil || !errors.As(err, &cfgErr) || !hasFieldPath(cfgErr, "ssip.limits.max_frame_size") {
			t.Errorf("want ssip.limits.max_frame_size error for over-ceiling; got %v", err)
		}
	})

	t.Run("explicit non-positive rejected", func(t *testing.T) {
		root := writeRootText(t, `
[ssip.limits]
max_frame_size = -1
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = sinks["null"]
		err = Validate(t.Context(), loaded, engines, sinks, nil)
		var cfgErr *ConfigError
		if err == nil || !errors.As(err, &cfgErr) || !hasFieldPath(cfgErr, "ssip.limits.max_frame_size") {
			t.Errorf("want ssip.limits.max_frame_size error for non-positive; got %v", err)
		}
	})
}

// loadTransportsForValidate loads a config with a TCP transport configured
// the test's way, returning the *Loaded ready to hand to Validate.
func loadTransportsForValidate(t *testing.T, tcpBody string) *Loaded {
	t.Helper()
	root := writeRootText(t, tcpBody+baseDefaults)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return loaded
}

// TestValidate_PlainAllowed_Enum covers valid + invalid plain_allowed values.
func TestValidate_PlainAllowed_Enum(t *testing.T) {
	valid := []string{"never", "loopback_only", "always"}
	for _, v := range valid {
		t.Run("valid_"+v, func(t *testing.T) {
			loaded := loadTransportsForValidate(t, `
[transports.tcp]
enabled       = true
host          = "127.0.0.1"
port          = 6560
plain_allowed = "`+v+`"
`)
			engines, sinks := makeRegistries(t)
			sinks["alsa"] = sinks["null"]
			if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
				t.Errorf("Validate plain_allowed=%q: %v", v, err)
			}
		})
	}

	t.Run("invalid", func(t *testing.T) {
		loaded := loadTransportsForValidate(t, `
[transports.tcp]
enabled       = true
host          = "127.0.0.1"
port          = 6560
plain_allowed = "sometimes"
`)
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = sinks["null"]
		err := Validate(t.Context(), loaded, engines, sinks, nil)
		if err == nil {
			t.Fatal("Validate: want error for invalid plain_allowed")
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) || !hasFieldPath(cfgErr, "transports.tcp.plain_allowed") {
			t.Errorf("want transports.tcp.plain_allowed field error; got %v", err)
		}
	})
}

// TestValidate_PlainAllowed_Subnets covers the subnets-non-empty +
// valid-CIDR rules.
func TestValidate_PlainAllowed_Subnets(t *testing.T) {
	t.Run("valid CIDRs", func(t *testing.T) {
		loaded := loadTransportsForValidate(t, `
[transports.tcp]
enabled               = true
host                  = "0.0.0.0"
port                  = 6560
plain_allowed         = "subnets"
plain_allowed_subnets = ["10.0.0.0/8", "192.168.1.0/24"]
`)
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = sinks["null"]
		if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
			t.Errorf("Validate subnets valid: %v", err)
		}
	})

	t.Run("empty subnets is fatal", func(t *testing.T) {
		loaded := loadTransportsForValidate(t, `
[transports.tcp]
enabled       = true
host          = "0.0.0.0"
port          = 6560
plain_allowed = "subnets"
`)
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = sinks["null"]
		err := Validate(t.Context(), loaded, engines, sinks, nil)
		var cfgErr *ConfigError
		if err == nil || !errors.As(err, &cfgErr) || !hasFieldPath(cfgErr, "transports.tcp.plain_allowed_subnets") {
			t.Errorf("want transports.tcp.plain_allowed_subnets error; got %v", err)
		}
	})

	t.Run("invalid CIDR is fatal", func(t *testing.T) {
		loaded := loadTransportsForValidate(t, `
[transports.tcp]
enabled               = true
host                  = "0.0.0.0"
port                  = 6560
plain_allowed         = "subnets"
plain_allowed_subnets = ["10.0.0.0/8", "not-a-cidr"]
`)
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = sinks["null"]
		err := Validate(t.Context(), loaded, engines, sinks, nil)
		var cfgErr *ConfigError
		if err == nil || !errors.As(err, &cfgErr) {
			t.Fatalf("want ConfigError for bad CIDR; got %v", err)
		}
		if !hasFieldPath(cfgErr, "transports.tcp.plain_allowed_subnets[1]") {
			t.Errorf("want indexed CIDR error; got fields %+v", cfgErr.Fields)
		}
		if !strings.Contains(cfgErr.Error(), "not-a-cidr") {
			t.Errorf("error should name the bad CIDR; got %v", cfgErr.Error())
		}
	})
}

// TestValidate_SSIPLimits covers the max_* > 0 rule.
func TestValidate_SSIPLimits(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantPath string
	}{
		{
			name: "negative max_connections",
			body: `
[ssip.limits]
max_connections            = -1
max_connections_per_client = 10
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`,
			wantPath: "ssip.limits.max_connections",
		},
		{
			name: "zero per-client (explicit)",
			body: `
[ssip.limits]
max_connections            = 100
max_connections_per_client = -5
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`,
			wantPath: "ssip.limits.max_connections_per_client",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRootText(t, tc.body+baseDefaults)
			loaded, err := Load(t.Context(), root)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			engines, sinks := makeRegistries(t)
			sinks["alsa"] = sinks["null"]
			err = Validate(t.Context(), loaded, engines, sinks, nil)
			var cfgErr *ConfigError
			if err == nil || !errors.As(err, &cfgErr) || !hasFieldPath(cfgErr, tc.wantPath) {
				t.Errorf("want %s field error; got %v", tc.wantPath, err)
			}
		})
	}
}
