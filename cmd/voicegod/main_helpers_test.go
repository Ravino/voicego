package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"voicego/internal/config"
)

func TestParseLogLevel(t *testing.T) {
	cases := []struct {
		in   string
		want slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"DEBUG", slog.LevelDebug},
		{"Debug", slog.LevelDebug},
		{"  DeBuG  ", slog.LevelDebug},
		{" warn ", slog.LevelWarn},
		{"Warning", slog.LevelWarn},
		{"warn", slog.LevelWarn},
		{"WARN", slog.LevelWarn},
		{"warning", slog.LevelWarn},
		{"WARNING", slog.LevelWarn},
		{"error", slog.LevelError},
		{"ERROR", slog.LevelError},
		{"info", slog.LevelInfo},
		{"INFO", slog.LevelInfo},
		{"", slog.LevelInfo},
		{"bogus", slog.LevelInfo},
		{"trace", slog.LevelInfo},
	}
	for _, tc := range cases {
		if got := parseLogLevel(tc.in); got != tc.want {
			t.Errorf("parseLogLevel(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestTLSVersionFromConfig(t *testing.T) {
	for _, in := range []string{"1.3", "", "1.2", "bogus"} {
		if got := tlsVersionFromConfig(in); got != tls.VersionTLS13 {
			t.Errorf("tlsVersionFromConfig(%q) = %x, want TLS 1.3 (%x)", in, got, tls.VersionTLS13)
		}
	}
}

func TestMTLSAnyEnabled(t *testing.T) {
	cases := []struct {
		name string
		root config.Root
		want bool
	}{
		{"none", config.Root{}, false},
		{"unix disabled mtls flag", config.Root{Transports: config.TransportsSection{
			Unix: config.UnixTransportSection{Enabled: false, MTLSEnabled: true},
		}}, false},
		{"unix enabled mtls", config.Root{Transports: config.TransportsSection{
			Unix: config.UnixTransportSection{Enabled: true, MTLSEnabled: true},
		}}, true},
		{"tcp disabled mtls flag", config.Root{Transports: config.TransportsSection{
			TCP: config.TCPTransportSection{Enabled: false, MTLSEnabled: true},
		}}, false},
		{"tcp enabled mtls", config.Root{Transports: config.TransportsSection{
			TCP: config.TCPTransportSection{Enabled: true, MTLSEnabled: true},
		}}, true},
		{"unix plain tcp mtls", config.Root{Transports: config.TransportsSection{
			Unix: config.UnixTransportSection{Enabled: true},
			TCP:  config.TCPTransportSection{Enabled: true, MTLSEnabled: true},
		}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mtlsAnyEnabled(tc.root); got != tc.want {
				t.Fatalf("mtlsAnyEnabled = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMTLSOptions(t *testing.T) {
	root := config.Root{MTLS: config.MTLSSection{
		ServerCert:         "/certs/server.crt",
		ServerKey:          "/certs/server.key",
		CAPath:             "/certs/ca.crt",
		RevokedSerialsPath: "/certs/revoked.txt",
	}}
	got := mtlsOptions(root)
	if got == nil {
		t.Fatal("mtlsOptions returned nil")
	}
	if got.ServerCertPath != root.MTLS.ServerCert ||
		got.ServerKeyPath != root.MTLS.ServerKey ||
		got.CAPath != root.MTLS.CAPath ||
		got.RevokedSerialsPath != root.MTLS.RevokedSerialsPath {
		t.Fatalf("mtlsOptions = %+v, want paths from [mtls]", *got)
	}
}

func TestUnixAndTCPOptions(t *testing.T) {
	root := config.Root{
		MTLS: config.MTLSSection{
			ServerCert: "/c", ServerKey: "/k", CAPath: "/ca", RevokedSerialsPath: "/r",
		},
		Transports: config.TransportsSection{
			Unix: config.UnixTransportSection{MTLSEnabled: true},
			TCP: config.TCPTransportSection{
				MTLSEnabled:         true,
				PlainAllowed:        config.PlainAllowedSubnets,
				PlainAllowedSubnets: []string{"127.0.0.0/8"},
			},
		},
	}
	limits := config.SSIPLimitsSection{MaxFrameSize: 4096}

	uo := unixOptions(root, limits)
	if uo.MaxFrameSize != 4096 || uo.TLS == nil || uo.TLS.ServerCertPath != "/c" {
		t.Errorf("unixOptions = %+v, want frame cap + mTLS paths", uo)
	}
	to := tcpOptions(root, limits)
	if !to.KeepAlive || to.PlainPolicy != config.PlainAllowedSubnets ||
		len(to.PlainAllowedSubnets) != 1 || to.PlainAllowedSubnets[0] != "127.0.0.0/8" ||
		to.MaxFrameSize != 4096 || to.TLS == nil || to.TLS.CAPath != "/ca" {
		t.Errorf("tcpOptions = %+v, want keepalive/plain policy/subnets/tls", to)
	}

	// Without mTLS the TLS signal stays nil for both transports.
	root.Transports.Unix.MTLSEnabled = false
	root.Transports.TCP.MTLSEnabled = false
	if u := unixOptions(root, limits); u.TLS != nil {
		t.Errorf("unixOptions without mTLS set TLS: %+v", u.TLS)
	}
	if tc := tcpOptions(root, limits); tc.TLS != nil {
		t.Errorf("tcpOptions without mTLS set TLS: %+v", tc.TLS)
	}
}

func TestDefaultConfigPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if got := defaultConfigPath(); got != "/etc/voicego/voicego.toml" {
		t.Fatalf("defaultConfigPath() = %q, want /etc/voicego/voicego.toml when no user config exists", got)
	}
	userPath := filepath.Join(dir, "voicego", "voicego.toml")
	if err := os.MkdirAll(filepath.Dir(userPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userPath, []byte("# config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultConfigPath(); got != userPath {
		t.Fatalf("defaultConfigPath() = %q, want %q", got, userPath)
	}
}

func TestPprofSeconds(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", 30 * time.Second},
		{"1", time.Second},
		{"7", 7 * time.Second},
		{"0", 30 * time.Second},
		{"-3", 30 * time.Second},
		{"abc", 30 * time.Second},
	}
	for _, tc := range cases {
		t.Setenv("VOICEGO_PPROF_SECONDS", tc.raw)
		if got := pprofSeconds(); got != tc.want {
			t.Errorf("pprofSeconds(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestWriteMetricsDumpDegraded(t *testing.T) {
	var b strings.Builder
	writeMetricsDump(&b, nil, nil, 4242, 123456, 5*time.Second)
	out := b.String()
	for _, want := range []string{
		"# voicegod metrics snapshot pid=4242 ts=123456 cpu_profile_seconds=5",
		"voicegod_streams_in_flight <unknown>",
		"voicegod_active_triples <unknown>",
		"voicegod_engines_count <unknown>",
		"voicegod_goroutines ",
		"voicegod_mem_alloc_bytes ",
		"voicegod_gc_num ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics dump missing %q:\n%s", want, out)
		}
	}
}

func TestRun_ConfigErrorPaths(t *testing.T) {
	t.Run("missing config file", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.toml")
		err := run(t.Context(), missing, time.Second)
		if err == nil || !strings.Contains(err.Error(), "load config") {
			t.Fatalf("run(missing) = %v, want load config error", err)
		}
	})

	t.Run("legacy espeakng returns sentinel unwrapped", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, "voicegod.toml")
		body := `[transports.unix]
enabled = true
path = "` + filepath.Join(dir, "voicego.sock") + `"

[defaults]
engine = "espeakng"
output_module = "null"

[engines]
plugin_dir = "` + dir + `"

[[engines.engine]]
name = "espeakng"
enabled = true
load = "eager"
`
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		err := run(t.Context(), cfg, time.Second)
		if !errors.Is(err, config.ErrLegacyEspeakngName) {
			t.Fatalf("run(legacy espeakng) = %v, want ErrLegacyEspeakngName", err)
		}
		if strings.Contains(err.Error(), "load config") {
			t.Errorf("legacy error was wrapped with load config prefix: %v", err)
		}
	})
}

func TestInstallPprofOnSIGUSR2_CapturesBundle(t *testing.T) {
	stateHome := shortActDir(t)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("VOICEGO_PPROF_SECONDS", "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	installPprofOnSIGUSR2(ctx, slog.New(slog.DiscardHandler), nil, nil)

	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR2); err != nil {
		t.Fatalf("send SIGUSR2: %v", err)
	}
	profiles := filepath.Join(stateHome, "voicego", "profiles")
	deadline := time.Now().Add(5 * time.Second)
	for {
		matches, _ := filepath.Glob(filepath.Join(profiles, "voicegod-*-metrics.txt"))
		if len(matches) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SIGUSR2 bundle was not written under %s", profiles)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
}
