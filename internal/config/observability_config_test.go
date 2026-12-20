package config

import (
	"errors"
	"strings"
	"testing"
)

const obsDefaults = `
[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`

func validateObsBody(t *testing.T, body string) error {
	t.Helper()
	root := writeRootText(t, body)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = nil
	return Validate(t.Context(), loaded, engines, sinks, nil)
}

func TestLoad_ObservabilityDefaults(t *testing.T) {
	root := writeRootText(t, `
[server]
socket = "/tmp/voicego-obs.sock"
`+obsDefaults)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := loaded.Root.Server
	if s.MetricsAddr != "" {
		t.Errorf("MetricsAddr = %q, want empty (disabled default)", s.MetricsAddr)
	}
	if s.PprofAddr != "" {
		t.Errorf("PprofAddr = %q, want empty (disabled default)", s.PprofAddr)
	}
	if s.LogFormat != LogFormatText {
		t.Errorf("LogFormat = %q, want %q", s.LogFormat, LogFormatText)
	}
	if s.MetricsCacheMSSet {
		t.Error("MetricsCacheMSSet = true for absent key")
	}
	if s.MetricsCacheMS != DefaultMetricsCacheMS {
		t.Errorf("MetricsCacheMS = %d, want %d", s.MetricsCacheMS, DefaultMetricsCacheMS)
	}
}

func TestLoad_ObservabilityExplicitAndEnvExpanded(t *testing.T) {
	t.Setenv("VOICEGO_TEST_PPROF", "localhost:6060")
	t.Setenv("VOICEGO_TEST_METRICS", ":9090")
	root := writeRootText(t, `
[server]
socket           = "/tmp/voicego-obs.sock"
log_level        = "debug"
log_format       = "json"
pprof_addr       = "$VOICEGO_TEST_PPROF"
metrics_addr     = "$VOICEGO_TEST_METRICS"
metrics_cache_ms = 0
`+obsDefaults)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := loaded.Root.Server
	if s.LogFormat != LogFormatJSON {
		t.Errorf("LogFormat = %q, want json", s.LogFormat)
	}
	if s.PprofAddr != "127.0.0.1:6060" {
		t.Errorf("PprofAddr = %q, want normalized 127.0.0.1:6060", s.PprofAddr)
	}
	if s.MetricsAddr != "127.0.0.1:9090" {
		t.Errorf("MetricsAddr = %q, want normalized 127.0.0.1:9090", s.MetricsAddr)
	}
	if !s.MetricsCacheMSSet {
		t.Error("MetricsCacheMSSet = false for explicit 0")
	}
	if s.MetricsCacheMS != 0 {
		t.Errorf("MetricsCacheMS = %d, want explicit 0", s.MetricsCacheMS)
	}
}

func TestLoad_ObservabilityStrictRootRejectsUnknownKey(t *testing.T) {
	root := writeRootText(t, `
[server]
socket       = "/tmp/voicego-obs.sock"
metrics_adr  = "127.0.0.1:9090"
`+obsDefaults)
	_, err := Load(t.Context(), root)
	if err == nil {
		t.Fatal("Load: want error for unknown root key, got nil")
	}
	if !strings.Contains(err.Error(), "metrics_adr") {
		t.Errorf("error = %v, want mention of metrics_adr", err)
	}
}

func TestValidate_LogFormat(t *testing.T) {
	for _, tc := range []struct {
		format string
		ok     bool
	}{
		{LogFormatText, true},
		{LogFormatJSON, true},
		{"xml", false},
		{"JSON", false},
	} {
		t.Run(tc.format, func(t *testing.T) {
			err := validateObsBody(t, `
[server]
socket     = "/tmp/voicego-obs.sock"
log_format = "`+tc.format+`"
`+obsDefaults)
			if tc.ok {
				if err != nil {
					t.Fatalf("Validate rejected log_format %q: %v", tc.format, err)
				}
				return
			}
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("error = %v (%T), want *ConfigError", err, err)
			}
			if !hasFieldPath(cfgErr, "server.log_format") {
				t.Errorf("missing server.log_format in %+v", cfgErr.Fields)
			}
		})
	}
}

func TestValidate_MetricsCacheMS(t *testing.T) {
	for _, tc := range []struct {
		name string
		val  string
		ok   bool
	}{
		{"zero disables cache", "0", true},
		{"default range", "1000", true},
		{"max", "60000", true},
		{"negative", "-1", false},
		{"over max", "60001", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateObsBody(t, `
[server]
socket           = "/tmp/voicego-obs.sock"
metrics_cache_ms = `+tc.val+`
`+obsDefaults)
			if tc.ok {
				if err != nil {
					t.Fatalf("Validate rejected metrics_cache_ms=%s: %v", tc.val, err)
				}
				return
			}
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("error = %v (%T), want *ConfigError", err, err)
			}
			if !hasFieldPath(cfgErr, "server.metrics_cache_ms") {
				t.Errorf("missing server.metrics_cache_ms in %+v", cfgErr.Fields)
			}
		})
	}
}

func TestValidate_EndpointAddresses(t *testing.T) {
	t.Run("normalized loopback forms accepted", func(t *testing.T) {
		err := validateObsBody(t, `
[server]
socket       = "/tmp/voicego-obs.sock"
pprof_addr   = "localhost:6060"
metrics_addr = ":9090"
`+obsDefaults)
		if err != nil {
			t.Fatalf("Validate rejected valid addresses: %v", err)
		}
	})

	for _, tc := range []struct {
		field string
		val   string
	}{
		{"server.pprof_addr", "127.0.0.1"},
		{"server.pprof_addr", "http://127.0.0.1:6060"},
		{"server.pprof_addr", "127.0.0.1:70000"},
		{"server.metrics_addr", "example.com:9090"},
		{"server.metrics_addr", "127.0.0.1:9090/metrics"},
		{"server.metrics_addr", "127.0.0.1:abc"},
	} {
		t.Run(tc.field+"/"+tc.val, func(t *testing.T) {
			key := "metrics_addr"
			if tc.field == "server.pprof_addr" {
				key = "pprof_addr"
			}
			err := validateObsBody(t, `
[server]
socket = "/tmp/voicego-obs.sock"
`+key+` = "`+tc.val+`"
`+obsDefaults)
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("error = %v (%T), want *ConfigError", err, err)
			}
			if !hasFieldPath(cfgErr, tc.field) {
				t.Errorf("missing %s in %+v", tc.field, cfgErr.Fields)
			}
		})
	}
}

func TestNormalizeListenAddr(t *testing.T) {
	valid := []struct {
		in      string
		want    string
		exposed bool
	}{
		{"", "", false},
		{"   ", "", false},
		{"localhost:6060", "127.0.0.1:6060", false},
		{"LOCALHOST:6060", "127.0.0.1:6060", false},
		{":6060", "127.0.0.1:6060", false},
		{" 127.0.0.1:6060 ", "127.0.0.1:6060", false},
		{"127.0.0.1:0", "127.0.0.1:0", false},
		{"127.0.0.1:00080", "127.0.0.1:80", false},
		{"[::1]:6060", "[::1]:6060", false},
		{"0.0.0.0:6060", "0.0.0.0:6060", true},
		{"[::]:6060", "[::]:6060", true},
		{"192.168.1.5:9090", "192.168.1.5:9090", true},
	}
	for _, tc := range valid {
		addr, exposed, err := NormalizeListenAddr(tc.in)
		if err != nil {
			t.Errorf("NormalizeListenAddr(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if addr != tc.want || exposed != tc.exposed {
			t.Errorf("NormalizeListenAddr(%q) = (%q, %v), want (%q, %v)",
				tc.in, addr, exposed, tc.want, tc.exposed)
		}
	}

	invalid := []string{
		"127.0.0.1",
		"localhost",
		":",
		":0:1",
		"localhost:",
		"http://127.0.0.1:6060",
		"127.0.0.1:6060/metrics",
		"127.0.0.1:6060?x=1",
		"127.0.0.1:65536",
		"127.0.0.1:-1",
		"127.0.0.1:+80",
		"127.0.0.1:abc",
		"127.0.0.1:80 80",
		"example.com:6060",
		"::1:6060",
		"[::1%lo]:6060",
		"[fe80::1%eth0]:6060",
	}
	for _, in := range invalid {
		if addr, _, err := NormalizeListenAddr(in); err == nil {
			t.Errorf("NormalizeListenAddr(%q) = (%q, nil), want error", in, addr)
		}
	}
}
