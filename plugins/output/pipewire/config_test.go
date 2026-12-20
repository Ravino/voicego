package pipewire

import (
	"strings"
	"testing"

	"voicego/internal/sink"
)

func TestParseExtra_Defaults(t *testing.T) {
	cfg, err := parseExtra(sink.OutputConfig{Name: "pipewire"})
	if err != nil {
		t.Fatalf("parseExtra(defaults): %v", err)
	}
	if cfg.Target != "" {
		t.Errorf("Target=%q want empty", cfg.Target)
	}
	if cfg.Rate != 48000 {
		t.Errorf("Rate=%d want 48000", cfg.Rate)
	}
	if cfg.Format != DeviceFormatF32LE || cfg.Format.FrameBytes() != 8 {
		t.Errorf("Format=%v frameBytes=%d want f32le/8", cfg.Format, cfg.Format.FrameBytes())
	}
	if cfg.LatencyMS != 20 {
		t.Errorf("LatencyMS=%d want 20", cfg.LatencyMS)
	}
	if cfg.RingPeriods != 8 {
		t.Errorf("RingPeriods=%d want 8", cfg.RingPeriods)
	}
	if cfg.MaxChunkFrames != 65536 {
		t.Errorf("MaxChunkFrames=%d want 65536", cfg.MaxChunkFrames)
	}
	if cfg.DrainFudgeMS != 20 {
		t.Errorf("DrainFudgeMS=%d want 20", cfg.DrainFudgeMS)
	}
	if cfg.DrainTimeoutMS != 0 {
		t.Errorf("DrainTimeoutMS=%d want 0", cfg.DrainTimeoutMS)
	}
	if cfg.ClientName != "voicego" {
		t.Errorf("ClientName=%q want voicego", cfg.ClientName)
	}
	if got, want := cfg.periodFrames(), 960; got != want {
		t.Errorf("periodFrames()=%d want %d", got, want)
	}
	if got, want := cfg.ringBytes(), 960*8*8; got != want {
		t.Errorf("ringBytes()=%d want %d", got, want)
	}
}

func TestParseExtra_AllKeys(t *testing.T) {
	cfg, err := parseExtra(sink.OutputConfig{
		Name: "pipewire",
		Extra: map[string]any{
			"target":           "  alsa_output.usb-Headset  ",
			"rate":             44100,
			"format":           "S16LE",
			"latency_ms":       10,
			"ring_periods":     4,
			"max_chunk_frames": 2048,
			"drain_fudge_ms":   5,
			"drain_timeout_ms": 1500,
			"client_name":      "voicego-test",
			"unknown_key":      "ignored",
		},
	})
	if err != nil {
		t.Fatalf("parseExtra(all keys): %v", err)
	}
	if cfg.Target != "alsa_output.usb-Headset" {
		t.Errorf("Target=%q", cfg.Target)
	}
	if cfg.Rate != 44100 {
		t.Errorf("Rate=%d", cfg.Rate)
	}
	if cfg.Format != DeviceFormatS16LE || cfg.Format.FrameBytes() != 4 {
		t.Errorf("Format=%v frameBytes=%d want s16le/4", cfg.Format, cfg.Format.FrameBytes())
	}
	if cfg.LatencyMS != 10 || cfg.RingPeriods != 4 || cfg.MaxChunkFrames != 2048 {
		t.Errorf("latency/ring/max = %d/%d/%d", cfg.LatencyMS, cfg.RingPeriods, cfg.MaxChunkFrames)
	}
	if cfg.DrainFudgeMS != 5 || cfg.DrainTimeoutMS != 1500 {
		t.Errorf("drain fudge/timeout = %d/%d", cfg.DrainFudgeMS, cfg.DrainTimeoutMS)
	}
	if cfg.ClientName != "voicego-test" {
		t.Errorf("ClientName=%q", cfg.ClientName)
	}
	if got, want := cfg.periodFrames(), 441; got != want {
		t.Errorf("periodFrames()=%d want %d", got, want)
	}
	if got, want := cfg.ringBytes(), 441*4*4; got != want {
		t.Errorf("ringBytes()=%d want %d", got, want)
	}
}

func TestParseExtra_RateZeroUsesDefault(t *testing.T) {
	cfg, err := parseExtra(sink.OutputConfig{Name: "pipewire", Extra: map[string]any{"rate": int64(0)}})
	if err != nil {
		t.Fatalf("parseExtra(rate=0): %v", err)
	}
	if cfg.Rate != 48000 {
		t.Errorf("Rate=%d want 48000", cfg.Rate)
	}
}

func TestParseExtra_FormatCaseInsensitive(t *testing.T) {
	for _, in := range []string{"f32le", "F32LE", "s16le", "S16Le"} {
		if _, err := parseExtra(sink.OutputConfig{Name: "pipewire", Extra: map[string]any{"format": in}}); err != nil {
			t.Errorf("format %q rejected: %v", in, err)
		}
	}
}

func TestParseExtra_ValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		cfg  sink.OutputConfig
		want string
	}{
		{"name-mismatch", sink.OutputConfig{Name: "alsa"}, "must be"},
		{"extra-name-mismatch", sink.OutputConfig{Extra: map[string]any{"name": "jack2"}}, "must be"},
		{"extra-name-wrong-type", sink.OutputConfig{Extra: map[string]any{"name": 3}}, "must be a string"},
		{"target-wrong-type", sink.OutputConfig{Extra: map[string]any{"target": 5}}, "target must be a string"},
		{"rate-too-low", sink.OutputConfig{Extra: map[string]any{"rate": 7999}}, "rate must be"},
		{"rate-too-high", sink.OutputConfig{Extra: map[string]any{"rate": 192001}}, "rate must be"},
		{"rate-wrong-type", sink.OutputConfig{Extra: map[string]any{"rate": "48000"}}, "rate must be an integer"},
		{"format-unknown", sink.OutputConfig{Extra: map[string]any{"format": "s24le"}}, "format must be"},
		{"format-wrong-type", sink.OutputConfig{Extra: map[string]any{"format": 32}}, "format must be a string"},
		{"latency-low", sink.OutputConfig{Extra: map[string]any{"latency_ms": 0}}, "latency_ms must be"},
		{"latency-high", sink.OutputConfig{Extra: map[string]any{"latency_ms": 1001}}, "latency_ms must be"},
		{"latency-wrong-type", sink.OutputConfig{Extra: map[string]any{"latency_ms": "20"}}, "latency_ms must be an integer"},
		{"ring-low", sink.OutputConfig{Extra: map[string]any{"ring_periods": 1}}, "ring_periods must be"},
		{"ring-wrong-type", sink.OutputConfig{Extra: map[string]any{"ring_periods": 2.5}}, "ring_periods must be an integer"},
		{"maxchunk-zero", sink.OutputConfig{Extra: map[string]any{"max_chunk_frames": 0}}, "max_chunk_frames must be"},
		{"drain-fudge-neg", sink.OutputConfig{Extra: map[string]any{"drain_fudge_ms": -1}}, "drain_fudge_ms must be"},
		{"drain-timeout-neg", sink.OutputConfig{Extra: map[string]any{"drain_timeout_ms": -1}}, "drain_timeout_ms must be"},
		{"client-empty", sink.OutputConfig{Extra: map[string]any{"client_name": "   "}}, "client_name must be non-empty"},
		{"client-wrong-type", sink.OutputConfig{Extra: map[string]any{"client_name": 1}}, "client_name must be a string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseExtra(tc.cfg)
			if err == nil {
				t.Fatal("parseExtra succeeded, want error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%q want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestParseExtra_RingPeriodsMinimumRingBytes(t *testing.T) {
	// latency_ms=1 at 8000 Hz => period 8 frames; ring_periods=2 => 16 frames.
	cfg, err := parseExtra(sink.OutputConfig{Name: "pipewire", Extra: map[string]any{
		"rate": 8000, "latency_ms": 1, "ring_periods": 2, "format": "s16le",
	}})
	if err != nil {
		t.Fatalf("parseExtra: %v", err)
	}
	if got, want := cfg.periodFrames(), 8; got != want {
		t.Errorf("periodFrames()=%d want %d", got, want)
	}
	if got, want := cfg.ringBytes(), 8*2*4; got != want {
		t.Errorf("ringBytes()=%d want %d", got, want)
	}
}
