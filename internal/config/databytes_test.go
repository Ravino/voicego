package config

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	nullsink "voicego/plugins/output/null"
)

func TestLoad_Defaults_MaxDataBytes(t *testing.T) {
	root := writeRootText(t, `
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`+baseDefaults)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := loaded.Root.SSIP.Limits.MaxDataBytes; got != DefaultMaxDataBytes {
		t.Errorf("max_data_bytes default = %d, want %d", got, DefaultMaxDataBytes)
	}
	if got := loaded.Root.Defaults.MaxDataBytes; got != DefaultMaxDataBytes {
		t.Errorf("Defaults.MaxDataBytes carrier = %d, want %d", got, DefaultMaxDataBytes)
	}
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
		t.Errorf("Validate default max_data_bytes: %v", err)
	}
}

func TestValidate_MaxDataBytes(t *testing.T) {
	t.Run("unset inherits larger max_frame_size", func(t *testing.T) {
		root := writeRootText(t, `
[ssip.limits]
max_frame_size = `+strconv.Itoa(8<<20)+`
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := loaded.Root.SSIP.Limits.MaxDataBytes; got != 8<<20 {
			t.Fatalf("max_data_bytes = %d, want 8 MiB (>= max_frame_size)", got)
		}
		if got := loaded.Root.Defaults.MaxDataBytes; got != 8<<20 {
			t.Fatalf("Defaults.MaxDataBytes carrier = %d, want 8 MiB", got)
		}
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = &nullsink.Plugin{}
		if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
			t.Errorf("Validate inherited max_data_bytes: %v", err)
		}
	})

	t.Run("explicit value validates", func(t *testing.T) {
		root := writeRootText(t, `
[ssip.limits]
max_frame_size = 1024
max_data_bytes = 2048
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
`+baseDefaults)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		engines, sinks := makeRegistries(t)
		sinks["alsa"] = &nullsink.Plugin{}
		if err := Validate(t.Context(), loaded, engines, sinks, nil); err != nil {
			t.Errorf("Validate explicit max_data_bytes: %v", err)
		}
		if loaded.Root.Defaults.MaxDataBytes != 2048 {
			t.Errorf("Defaults.MaxDataBytes = %d, want 2048", loaded.Root.Defaults.MaxDataBytes)
		}
	})

	bad := []struct {
		name     string
		body     string
		wantSub  string
		wantPath string
	}{
		{
			name: "negative rejected",
			body: `
[ssip.limits]
max_data_bytes = -1
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
` + baseDefaults,
			wantPath: "ssip.limits.max_data_bytes",
		},
		{
			name: "above ceiling rejected",
			body: `
[ssip.limits]
max_data_bytes = ` + strconv.Itoa(MaxDataBytesCeiling+1) + `
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
` + baseDefaults,
			wantPath: "ssip.limits.max_data_bytes",
			wantSub:  "16 MiB ceiling",
		},
		{
			name: "below max_frame_size rejected",
			body: `
[ssip.limits]
max_frame_size = 4096
max_data_bytes = 2048
[transports.unix]
enabled = true
path    = "/tmp/x.sock"
` + baseDefaults,
			wantPath: "ssip.limits.max_data_bytes",
			wantSub:  "max_frame_size",
		},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRootText(t, tc.body)
			loaded, err := Load(t.Context(), root)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			engines, sinks := makeRegistries(t)
			sinks["alsa"] = &nullsink.Plugin{}
			err = Validate(t.Context(), loaded, engines, sinks, nil)
			var cfgErr *ConfigError
			if err == nil || !errors.As(err, &cfgErr) || !hasFieldPath(cfgErr, tc.wantPath) {
				t.Errorf("want %s field error; got %v", tc.wantPath, err)
				return
			}
			if tc.wantSub != "" && !strings.Contains(fieldMsgFor(cfgErr, tc.wantPath), tc.wantSub) {
				t.Errorf("field %s msg = %q, want substring %q", tc.wantPath, fieldMsgFor(cfgErr, tc.wantPath), tc.wantSub)
			}
		})
	}
}

func TestValidate_EngineNameMaxLength(t *testing.T) {
	loaded := loadFixtureWithEnginesV2(t)
	loaded.Root.Engines.Engine[0].Name = strings.Repeat("a", MaxEngineNameLen+1)
	loaded.Root.Defaults.Engine = "rhvoice" // avoid defaults.engine cascading error
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	err := Validate(t.Context(), loaded, engines, sinks, nil)
	var cfgErr *ConfigError
	if err == nil || !errors.As(err, &cfgErr) || !hasFieldPath(cfgErr, "engines.engine[0].name") {
		t.Fatalf("want engines.engine[0].name error for over-long name; got %v", err)
	}
	if msg := fieldMsgFor(cfgErr, "engines.engine[0].name"); !strings.Contains(msg, "max length") {
		t.Errorf("engine name error msg = %q, want max length mention", msg)
	}
}
