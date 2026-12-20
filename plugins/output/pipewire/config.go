package pipewire

import (
	"fmt"
	"strings"

	"voicego/internal/pluginutil"
	"voicego/internal/sink"
)

// DeviceFormat is the stereo sample encoding of the PipeWire stream we
// request at Open. Engine chunks are mono S16LE/F32LE; the Variant-C writer
// resamples them to the device rate and encodes them in this format.
type DeviceFormat uint8

const (
	// DeviceFormatF32LE is interleaved stereo float32 little-endian
	// (8 bytes per frame). Default.
	DeviceFormatF32LE DeviceFormat = iota
	// DeviceFormatS16LE is interleaved stereo int16 little-endian
	// (4 bytes per frame).
	DeviceFormatS16LE
)

// FrameBytes returns the byte size of one interleaved stereo device frame.
func (f DeviceFormat) FrameBytes() int {
	if f == DeviceFormatS16LE {
		return 2 * 2
	}
	return 2 * 4
}

// String returns the canonical config spelling.
func (f DeviceFormat) String() string {
	if f == DeviceFormatS16LE {
		return "s16le"
	}
	return "f32le"
}

// extraConfig is the typed view over OutputConfig.Extra for the PipeWire
// sink. Every key is optional and has a documented default; unknown keys are
// ignored (the root config treats output extras as opaque), matching ALSA and
// JACK. Invalid typed values or out-of-range numbers fail Open (Probe does not
// parse the sink config).
type extraConfig struct {
	// Target selects the output node. Empty means "WirePlumber/PipeWire
	// default sink" (stream flag AUTOCONNECT); non-empty is passed as the
	// target.object property (node name or id/serial string; node.target is
	// also set for older PipeWire servers).
	Target string

	// Rate is the device/open sample rate. Engine per-utterance rates are
	// resampled to it (Variant C). Default 48000; 0 in config selects the
	// default; valid explicit range 8000..192000.
	Rate int

	// Format is the device stream sample format ("f32le" default, or
	// "s16le"; case-insensitive).
	Format DeviceFormat

	// LatencyMS is the requested graph latency in milliseconds (1..1000,
	// default 20). Converted to node.latency frames = rate*latency_ms/1000
	// (PipeWire may snap the graph quantum).
	LatencyMS int

	// RingPeriods sizes the C SPSC ringbuffer relative to one latency
	// period (>= 2, default 8).
	RingPeriods int

	// MaxChunkFrames pre-sizes the writer's SRC/interleave scratch buffers
	// for the worst-case mono engine chunk (> 0, default 65536).
	MaxChunkFrames int

	// DrainFudgeMS is the extra wall-clock tail wait after the ring read
	// space reaches 0 (>= 0, default 20).
	DrainFudgeMS int

	// DrainTimeoutMS overrides the derived per-utterance drain deadline
	// (>= 0; 0 derives utteranceDur*2 + 2 s).
	DrainTimeoutMS int

	// ClientName is the media/node name base ("voicego" default, non-empty).
	ClientName string
}

const (
	defaultTarget         = ""
	defaultRate           = 48000
	defaultFormat         = DeviceFormatF32LE
	defaultLatencyMS      = 20
	defaultRingPeriods    = 8
	defaultMaxChunkFrames = 65536
	defaultDrainFudgeMS   = 20
	defaultDrainTimeoutMS = 0
	defaultClientName     = "voicego"
	minRate               = 8000
	maxRate               = 192000
	minLatencyMS          = 1
	maxLatencyMS          = 1000
	minRingPeriods        = 2
)

// periodFrames returns the requested latency period in frames at cfg.Rate
// (always >= 1).
func (c extraConfig) periodFrames() int {
	p := c.Rate * c.LatencyMS / 1000
	if p < 1 {
		p = 1
	}
	return p
}

// ringBytes returns the logical ringbuffer size in bytes (at least two
// periods, matching minRingPeriods).
func (c extraConfig) ringBytes() int {
	periods := c.RingPeriods
	if periods < minRingPeriods {
		periods = minRingPeriods
	}
	b := c.periodFrames() * periods * c.Format.FrameBytes()
	if b < c.Format.FrameBytes()*minRingPeriods {
		b = c.Format.FrameBytes() * minRingPeriods
	}
	return b
}

// parseExtra extracts and validates the typed configuration from
// OutputConfig.Extra. Missing keys yield defaults. Known keys with the wrong
// type or an out-of-range value return an error. Unknown keys are ignored.
func parseExtra(cfg sink.OutputConfig) (extraConfig, error) {
	out := extraConfig{
		Target:         defaultTarget,
		Rate:           defaultRate,
		Format:         defaultFormat,
		LatencyMS:      defaultLatencyMS,
		RingPeriods:    defaultRingPeriods,
		MaxChunkFrames: defaultMaxChunkFrames,
		DrainFudgeMS:   defaultDrainFudgeMS,
		DrainTimeoutMS: defaultDrainTimeoutMS,
		ClientName:     defaultClientName,
	}
	if cfg.Name != "" && cfg.Name != sinkName {
		return out, fmt.Errorf("pipewire: config name %q must be %q", cfg.Name, sinkName)
	}
	m := cfg.Extra
	if m == nil {
		return out, nil
	}
	if raw, exists := m["name"]; exists {
		name, ok := raw.(string)
		if !ok {
			return out, fmt.Errorf("pipewire: name must be a string")
		}
		if name != sinkName {
			return out, fmt.Errorf("pipewire: config name %q must be %q", name, sinkName)
		}
	}

	if v, exists, err := strKey(m, "target"); err != nil {
		return out, err
	} else if exists {
		out.Target = strings.TrimSpace(v)
	}

	if v, exists, err := intKey(m, "rate"); err != nil {
		return out, err
	} else if exists {
		if v == 0 {
			v = defaultRate
		}
		if v < minRate || v > maxRate {
			return out, fmt.Errorf("pipewire: rate must be 0 or within %d..%d, got %d", minRate, maxRate, v)
		}
		out.Rate = v
	}

	if v, exists, err := strKey(m, "format"); err != nil {
		return out, err
	} else if exists {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "f32le":
			out.Format = DeviceFormatF32LE
		case "s16le":
			out.Format = DeviceFormatS16LE
		default:
			return out, fmt.Errorf("pipewire: format must be \"f32le\" or \"s16le\", got %q", v)
		}
	}

	if v, exists, err := intKey(m, "latency_ms"); err != nil {
		return out, err
	} else if exists {
		if v < minLatencyMS || v > maxLatencyMS {
			return out, fmt.Errorf("pipewire: latency_ms must be within %d..%d, got %d", minLatencyMS, maxLatencyMS, v)
		}
		out.LatencyMS = v
	}

	if v, exists, err := intKey(m, "ring_periods"); err != nil {
		return out, err
	} else if exists {
		if v < minRingPeriods {
			return out, fmt.Errorf("pipewire: ring_periods must be >= %d, got %d", minRingPeriods, v)
		}
		out.RingPeriods = v
	}

	if v, exists, err := intKey(m, "max_chunk_frames"); err != nil {
		return out, err
	} else if exists {
		if v <= 0 {
			return out, fmt.Errorf("pipewire: max_chunk_frames must be > 0, got %d", v)
		}
		out.MaxChunkFrames = v
	}

	if v, exists, err := intKey(m, "drain_fudge_ms"); err != nil {
		return out, err
	} else if exists {
		if v < 0 {
			return out, fmt.Errorf("pipewire: drain_fudge_ms must be >= 0, got %d", v)
		}
		out.DrainFudgeMS = v
	}

	if v, exists, err := intKey(m, "drain_timeout_ms"); err != nil {
		return out, err
	} else if exists {
		if v < 0 {
			return out, fmt.Errorf("pipewire: drain_timeout_ms must be >= 0, got %d", v)
		}
		out.DrainTimeoutMS = v
	}

	if v, exists, err := strKey(m, "client_name"); err != nil {
		return out, err
	} else if exists {
		v = strings.TrimSpace(v)
		if v == "" {
			return out, fmt.Errorf("pipewire: client_name must be non-empty")
		}
		out.ClientName = v
	}

	return out, nil
}

// strKey reads a known string key, distinguishing absent from wrong-typed.
func strKey(m map[string]any, key string) (string, bool, error) {
	raw, exists := m[key]
	if !exists {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", true, fmt.Errorf("pipewire: %s must be a string, got %T", key, raw)
	}
	return s, true, nil
}

// intKey reads a known integer key using pluginutil.ReadInt and rejects a
// present-but-wrong-typed value (pluginutil silently reports !ok).
func intKey(m map[string]any, key string) (int, bool, error) {
	_, exists := m[key]
	if !exists {
		return 0, false, nil
	}
	v, ok := pluginutil.ReadInt(m, key)
	if !ok {
		return 0, true, fmt.Errorf("pipewire: %s must be an integer, got %T", key, m[key])
	}
	return v, true, nil
}
