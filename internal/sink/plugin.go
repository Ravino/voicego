package sink

import (
	"context"

	"voicego/internal/engine"
)

// Plugin is the factory contract for a sink type (alsa, jack2, null, ...).
// Compile-time registered via Register, symmetric with engine plugins.
type Plugin interface {
	// Name returns the unique sink identifier (e.g. "alsa", "null").
	Name() string

	// Open instantiates a Sink against the given output config and engine
	// PCM characteristics. The sink configures its backend for that format
	// (or for the closest format the backend will negotiate) and returns
	// AchievedParams describing what the backend actually agreed to.
	//
	// Callers MUST consult AchievedParams.SampleRate vs fmt.SampleRate; a
	// mismatch means the sink (or its backend) is performing rate
	// conversion. Phase 2 callers log this at INFO and proceed; Phase 3+
	// may use AchievedParams to trigger engine-side pre-resampling.
	//
	// See DESIGN_PHASE2.md §1 for the contract rationale.
	Open(ctx context.Context, cfg OutputConfig, fmt PCMFormat) (Sink, AchievedParams, error)
}

// AchievedParams reports what the backend negotiated at Open time. Backends
// SHOULD return their best estimate even when an exact value is unknowable
// (e.g. JACK total round-trip latency).
//
// AchievedParams is open-time-only — values are immutable for the Sink's
// life. Callers store it alongside the Sink reference; see DESIGN_PHASE2.md
// §1.2.
type AchievedParams struct {
	// PeriodFrames is the backend's hardware period in frames at the
	// achieved sample rate. For JACK this is jack_get_buffer_size; for
	// ALSA it is the value snd_pcm_hw_params_get_period_size returned.
	PeriodFrames int

	// BufferFrames is the full ring/buffer the backend will hold before
	// applying backpressure to Write. For ALSA, snd_pcm_hw_params_get_buffer_size;
	// for JACK, period * nperiods (jackd -n).
	BufferFrames int

	// SampleRate is the rate the backend will actually consume at. May
	// differ from PCMFormat.SampleRate when the backend or sink performs
	// resampling (BackendResample or sink-internal SRC).
	SampleRate int

	// Channels is the channel count the backend actually opened. The
	// sink is responsible for any mono->stereo expansion before Write
	// reaches the backend; this field reports the backend's view.
	Channels int

	// BackendResample is true when the achieved rate differs from the
	// requested rate AND the sink itself is not doing the resampling --
	// i.e. the backend (alsa-plug, pw-jack) is bending the rate for us.
	// False when the sink is doing the SRC internally (Phase 2 JACK
	// sink via libsamplerate) or when no resampling is happening.
	BackendResample bool
}

// OutputConfig is the typed shape of a per-output-module config.toml file.
// Extra is opaque per-sink options (alsa device name, jack server name, ...).
type OutputConfig struct {
	// Name is the sink identifier (must match the registry key).
	Name string
	// Extra holds sink-specific opaque options.
	Extra map[string]any
}

// PCMFormat pins the byte layout of all chunks the sink will receive.
type PCMFormat struct {
	// SampleRate is the PCM sample rate in Hz.
	SampleRate int
	// Channels is the channel count.
	Channels int
	// SampleFormat is the per-sample encoding.
	SampleFormat engine.SampleFormat
}
