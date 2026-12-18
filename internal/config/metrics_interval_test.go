package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const metricsRootHead = `
[server]
socket    = "/tmp/voicego-metrics.sock"
log_level = "info"
`

const metricsDefaults = `
[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`

func TestLoad_MetricsInterval_DefaultPresenceAndZero(t *testing.T) {
	t.Run("unset defaults to 60s", func(t *testing.T) {
		root := writeRootText(t, metricsRootHead+metricsDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if loaded.Root.Server.MetricsIntervalSet {
			t.Error("MetricsIntervalSet = true for unset key")
		}
		if got := loaded.Root.Server.MetricsIntervalDur; got != DefaultMetricsInterval {
			t.Errorf("MetricsIntervalDur = %v, want %v", got, DefaultMetricsInterval)
		}
	})

	t.Run("explicit positive duration parses", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket           = "/tmp/voicego-metrics.sock"
metrics_interval = "15s"
`+metricsDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !loaded.Root.Server.MetricsIntervalSet {
			t.Error("MetricsIntervalSet = false for explicit key")
		}
		if got := loaded.Root.Server.MetricsIntervalDur; got != 15*time.Second {
			t.Errorf("MetricsIntervalDur = %v, want 15s", got)
		}
	})

	t.Run("explicit 0s disables", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket           = "/tmp/voicego-metrics.sock"
metrics_interval = "0s"
`+metricsDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !loaded.Root.Server.MetricsIntervalSet {
			t.Error("MetricsIntervalSet = false for explicit 0s")
		}
		if got := loaded.Root.Server.MetricsIntervalDur; got != 0 {
			t.Errorf("MetricsIntervalDur = %v, want 0", got)
		}
		// Zero is valid (disables periodic reporting).
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = nil
		loaded.Root.Server.MetricsIntervalDur = 0
		loaded.Root.Transports.Unix.Enabled = true
		loaded.Root.Transports.Unix.Path = "/tmp/voicego-metrics.sock"
		if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
			t.Errorf("Validate rejected 0s metrics_interval: %v", err)
		}
	})

	t.Run("malformed duration fails Load", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket           = "/tmp/voicego-metrics.sock"
metrics_interval = "soon"
`+metricsDefaults)
		_, err := Load(t.Context(), root)
		if err == nil {
			t.Fatal("Load: want error for malformed metrics_interval, got nil")
		}
		if !strings.Contains(err.Error(), "metrics_interval") {
			t.Errorf("error = %v, want mention of metrics_interval", err)
		}
	})

	t.Run("empty string fails Load", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket           = "/tmp/voicego-metrics.sock"
metrics_interval = ""
`+metricsDefaults)
		if _, err := Load(t.Context(), root); err == nil {
			t.Fatal("Load: want error for empty metrics_interval, got nil")
		}
	})
}

func TestValidate_MetricsIntervalNegativeRejected(t *testing.T) {
	root := writeRootText(t, `
[server]
socket           = "/tmp/voicego-metrics.sock"
metrics_interval = "-5s"
`+metricsDefaults)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = nil
	err = Validate(t.Context(), loaded, engines, sinks, nil)
	if err == nil {
		t.Fatal("Validate: want error for negative metrics_interval, got nil")
	}
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("error type = %T, want *ConfigError", err)
	}
	found := false
	for _, fe := range cfgErr.Fields {
		if fe.Path == "server.metrics_interval" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no error for server.metrics_interval: %+v", cfgErr.Fields)
	}
}

func TestLoad_StrictRootStillRejectsUnknownKey(t *testing.T) {
	root := writeRootText(t, `
[server]
socket           = "/tmp/voicego-metrics.sock"
metrics_interval = "60s"
metrics_intervl  = "10s"
`+metricsDefaults)
	_, err := Load(t.Context(), root)
	if err == nil {
		t.Fatal("Load: want error for unknown root key, got nil")
	}
	if !strings.Contains(err.Error(), "metrics_intervl") {
		t.Errorf("error = %v, want unknown key metrics_intervl", err)
	}
}
