package config

import (
	"errors"
	"testing"
)

const sinkPrewarmDefaults = `
[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`

func TestLoad_SinkPrewarmDefaultsAndPresence(t *testing.T) {
	t.Run("unset defaults to true and 22050 Hz", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket = "/tmp/voicego-prewarm.sock"
`+sinkPrewarmDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if loaded.Root.Server.SinkPrewarmSet {
			t.Error("SinkPrewarmSet = true for unset key")
		}
		if !loaded.Root.Server.SinkPrewarm {
			t.Error("SinkPrewarm = false, want true default")
		}
		if got := loaded.Root.Server.SinkPrewarmRateHz; got != DefaultSinkPrewarmRateHz {
			t.Errorf("SinkPrewarmRateHz = %d, want %d", got, DefaultSinkPrewarmRateHz)
		}
	})

	t.Run("explicit false honoured", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket       = "/tmp/voicego-prewarm.sock"
sink_prewarm = false
`+sinkPrewarmDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !loaded.Root.Server.SinkPrewarmSet {
			t.Error("SinkPrewarmSet = false for explicit key")
		}
		if loaded.Root.Server.SinkPrewarm {
			t.Error("SinkPrewarm = true for explicit false")
		}
	})

	t.Run("explicit true honoured", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket       = "/tmp/voicego-prewarm.sock"
sink_prewarm = true
`+sinkPrewarmDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !loaded.Root.Server.SinkPrewarmSet || !loaded.Root.Server.SinkPrewarm {
			t.Errorf("explicit true not honoured: set=%t val=%t",
				loaded.Root.Server.SinkPrewarmSet, loaded.Root.Server.SinkPrewarm)
		}
	})

	t.Run("explicit rate parsed", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket                = "/tmp/voicego-prewarm.sock"
sink_prewarm_rate_hz  = 48000
`+sinkPrewarmDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := loaded.Root.Server.SinkPrewarmRateHz; got != 48000 {
			t.Errorf("SinkPrewarmRateHz = %d, want 48000", got)
		}
	})

	t.Run("explicit zero selects default", func(t *testing.T) {
		root := writeRootText(t, `
[server]
socket               = "/tmp/voicego-prewarm.sock"
sink_prewarm_rate_hz = 0
`+sinkPrewarmDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := loaded.Root.Server.SinkPrewarmRateHz; got != DefaultSinkPrewarmRateHz {
			t.Errorf("SinkPrewarmRateHz = %d, want default %d", got, DefaultSinkPrewarmRateHz)
		}
	})
}

func TestValidate_SinkPrewarmRateRange(t *testing.T) {
	cases := []struct {
		name    string
		rate    int
		wantErr bool
	}{
		{name: "min boundary", rate: MinSinkPrewarmRateHz},
		{name: "max boundary", rate: MaxSinkPrewarmRateHz},
		{name: "zero means default", rate: 0},
		{name: "below min", rate: MinSinkPrewarmRateHz - 1, wantErr: true},
		{name: "above max", rate: MaxSinkPrewarmRateHz + 1, wantErr: true},
		{name: "negative", rate: -1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loaded, err := Load(t.Context(), writeRootText(t, `
[server]
socket = "/tmp/voicego-prewarm.sock"
`+sinkPrewarmDefaults))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			loaded.Root.Server.SinkPrewarmRateHz = tc.rate
			engines, sinks := makeRegistries(t)
			sinks["alsa"] = nil
			loaded.Root.Transports.Unix.Enabled = true
			loaded.Root.Transports.Unix.Path = "/tmp/voicego-prewarm.sock"
			err = Validate(t.Context(), loaded, engines, sinks, nil)
			if tc.wantErr {
				var cfgErr *ConfigError
				if !errors.As(err, &cfgErr) {
					t.Fatalf("Validate err = %v, want *ConfigError", err)
				}
				found := false
				for _, fe := range cfgErr.Fields {
					if fe.Path == "server.sink_prewarm_rate_hz" {
						found = true
					}
				}
				if !found {
					t.Fatalf("no error for server.sink_prewarm_rate_hz: %+v", cfgErr.Fields)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate rejected valid rate %d: %v", tc.rate, err)
			}
		})
	}
}

func TestLoad_SinkPrewarmStrictUnknownKey(t *testing.T) {
	root := writeRootText(t, `
[server]
socket        = "/tmp/voicego-prewarm.sock"
sink_prewarm2 = true
`+sinkPrewarmDefaults)
	if _, err := Load(t.Context(), root); err == nil {
		t.Fatal("Load: want error for unknown root key sink_prewarm2")
	}
}
