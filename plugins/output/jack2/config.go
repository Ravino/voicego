package jack2

import (
	"fmt"

	"voicego/internal/pluginutil"
	"voicego/internal/sink"
)

// extraConfig is the typed view over OutputConfig.Extra for this sink.
// Per DESIGN_PHASE2.md §4.8 / §4.9 / §4.6: every key is optional and has
// a documented default. The operator can override any of them via
// per-output TOML (see config.toml below).
type extraConfig struct {
	// ClientName is the jack_client_open client name. Default "voicego".
	// If the name is already taken libjack may assign a unique suffixed name;
	// auto-connect resolves the ACTUAL assigned name via
	// jack_get_client_name so wiring still succeeds.
	ClientName string

	// Ports is the ordered list of system ports to auto-connect our
	// out_1/out_2 outputs to. Default ["system:playback_1", "system:playback_2"].
	// Must be exactly two entries; longer / shorter slices are a config
	// error. Failed jack_connect calls log WARN and proceed (operator
	// can connect manually via qjackctl) — see §4.9.
	Ports []string

	// DrainFudgeMS is the extra wall-clock sleep at the tail of Drain
	// to absorb jackd's intrinsic ~1 period of jitter. Default 20 ms
	// (architect §4.6 decision; matches owner's p=1024@48k = ~21 ms).
	DrainFudgeMS int

	// DrainTimeoutMS is the escape-hatch override for the drain deadline
	// (the bound serveDrain waits for the RT thread to empty the ringbuffer
	// before returning ErrDrainTimeout). Default 0 means "derive from the
	// per-utterance playout duration": utteranceDur * 2 + 2 s. A positive
	// value pins the deadline to exactly that many milliseconds regardless
	// of utterance length — only set this if a wedged-jackd diagnosis needs
	// a tighter or looser bound than the derived default.
	DrainTimeoutMS int

	// RingbufferPeriods sizes the jack_ringbuffer relative to one
	// achieved period. Default 8.
	//
	// Latency/robustness tradeoff: a bigger ring gives the Go writer
	// more slack before the RT callback starves (and underruns), but it
	// also buffers more audio so a mid-stream cancel discards a longer
	// tail. 8 periods at p=1024@48k = 8*1024*2*4 = 64 KiB ≈ 170 ms of
	// slack — well within the SSIP BEGIN→END envelope. It does NOT add
	// to first-chunk latency: we pre-fill exactly one period of silence
	// at stream start (see writer.serveWrite stream-start path), so the
	// RT thread reads real zeros (not an underrun) during the writer's
	// spin-up rather than waiting for the ring to fill.
	//
	// Configurable via Extra["ring_periods"] (preferred) or the legacy
	// Extra["ringbuffer_periods"] alias.
	RingbufferPeriods int

	// MaxChunkFrames pre-allocates the writer's SRC + interleave
	// scratch buffers for the worst-case engine chunk size (mono
	// int16 input frames). Default 65536 frames.
	//
	// Why 65536, not 8192: voicego's engine lineup spans two PCM-emission
	// models. Callback-streaming engines (espeak-ng / rhvoice / classic
	// espeak) deliver tiny chunks per inner C callback (~600 samples at
	// 22050 Hz); 8192 was a generous ceiling for that model. Piper-VITS
	// streams PER-SENTENCE — `OfflineTts.GenerateWithCallback` fires the
	// segment callback ONCE per sentence, so a sentence's worth of 16 kHz
	// PCM (typically 21000–27000 samples; ~1.3–1.7 s of audio) arrives as
	// a SINGLE chunk. That overruns 8192 by ~3–8× and serveWrite trips
	// "chunk N frames exceeds MaxChunkFrames 8192", which voicegod turns
	// into 502 INTERNAL. The bug surfaced intermittently in the 4.14
	// listening session (sherpa-onnx VITS noise_scale=0.667 randomises
	// chunk size, so roughly 40-60% of piper SPEAKs were affected on the
	// owner's stack). 65536 covers the worst-case per-sentence chunk with
	// margin and is the listening-session-verified value (20+ piper SPEAKs
	// through each sink, zero 502s — 4.14.1).
	//
	// Cost: ~512 KiB of writer scratch per sink (writer.monoIn S16 +
	// monoOut float32 + stereoOut float32 + SRC float input/output buffers,
	// allocated ONCE at Open). Zero per-call cost — serveWrite checks the
	// cap and returns an error rather than reallocating, so small-chunk
	// engines pay no steady-state penalty for the larger ceiling.
	MaxChunkFrames int
}

const (
	defaultClientName        = "voicego"
	defaultDrainFudgeMS      = 20
	defaultDrainTimeoutMS    = 0 // 0 = derive from per-utterance playout
	defaultRingbufferPeriods = 8
	defaultMaxChunkFrames    = 65536
)

// defaultPorts is the operator's typical stereo wiring. Returns a fresh
// slice so callers can mutate without poisoning the package default.
func defaultPorts() []string {
	return []string{"system:playback_1", "system:playback_2"}
}

// parseExtra extracts the typed extraConfig from sink.OutputConfig.Extra.
// All keys are optional; an absent key yields the documented default.
// Nil cfg.Extra is treated as an empty map (everything defaults).
func parseExtra(cfg sink.OutputConfig) (extraConfig, error) {
	out := extraConfig{
		ClientName:        defaultClientName,
		Ports:             defaultPorts(),
		DrainFudgeMS:      defaultDrainFudgeMS,
		DrainTimeoutMS:    defaultDrainTimeoutMS,
		RingbufferPeriods: defaultRingbufferPeriods,
		MaxChunkFrames:    defaultMaxChunkFrames,
	}
	if cfg.Extra == nil {
		return out, nil
	}

	if v, ok := pluginutil.ReadString(cfg.Extra, "client_name"); ok && v != "" {
		out.ClientName = v
	}
	if v, ok := pluginutil.ReadStringSlice(cfg.Extra, "ports"); ok {
		if len(v) != 2 {
			return out, fmt.Errorf("jack2: ports must have exactly 2 entries, got %d", len(v))
		}
		out.Ports = v
	}
	if v, ok := pluginutil.ReadInt(cfg.Extra, "drain_fudge_ms"); ok {
		if v < 0 {
			return out, fmt.Errorf("jack2: drain_fudge_ms must be >= 0, got %d", v)
		}
		out.DrainFudgeMS = v
	}
	if v, ok := pluginutil.ReadInt(cfg.Extra, "drain_timeout_ms"); ok {
		if v < 0 {
			return out, fmt.Errorf("jack2: drain_timeout_ms must be >= 0, got %d", v)
		}
		out.DrainTimeoutMS = v
	}
	// ring_periods is the documented key (DESIGN_PHASE2 §4 / Phase 2B
	// underrun fix); ringbuffer_periods is the legacy alias kept for
	// existing configs/tests. ring_periods wins if both are present.
	if v, ok := pluginutil.ReadInt(cfg.Extra, "ringbuffer_periods"); ok {
		if v < 2 {
			return out, fmt.Errorf("jack2: ringbuffer_periods must be >= 2, got %d", v)
		}
		out.RingbufferPeriods = v
	}
	if v, ok := pluginutil.ReadInt(cfg.Extra, "ring_periods"); ok {
		if v < 2 {
			return out, fmt.Errorf("jack2: ring_periods must be >= 2, got %d", v)
		}
		out.RingbufferPeriods = v
	}
	if v, ok := pluginutil.ReadInt(cfg.Extra, "max_chunk_frames"); ok {
		if v <= 0 {
			return out, fmt.Errorf("jack2: max_chunk_frames must be > 0, got %d", v)
		}
		out.MaxChunkFrames = v
	}
	return out, nil
}
