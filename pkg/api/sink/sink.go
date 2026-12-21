// Package sink defines the audio-sink contract for voicego v2 (SPEC_V2,
// ARCHITECTURE_V2.md "Sink interface"). Sinks (ALSA / JACK / null) stay
// IN-PROCESS in v2 for real-time timing, but sit behind this clean,
// plugin-ready Go interface so a future v3 can wrap them as out-of-process
// plugins with a mechanical, not architectural, change.
//
// This package is INTERFACE + TYPES ONLY. The in-process implementations land
// in sub-phase 4.5; the existing internal/sink package is the FROZEN Phase 2
// base and is untouched by 4.2.
//
// The interface is deliberately SYMMETRIC with pkg/api/transport.Plugin and the
// engine gRPC contract (Info / Open / Write·Stream / capabilities / Close): the
// symmetry is the "plugin-ready" guarantee.
//
// Phase 2 expressibility: this interface must capture everything the FROZEN
// Phase 2 sink does — per-stream input rate (the StreamConfigurable
// capability), AudioChunk carrying its own sample_rate/channels/format
// (Variant C: the sink resamples per-stream from the engine's native rate to
// the device rate), and device / period / buffer configuration plus the
// backend-negotiated (achieved) params. See the type docs below for how each
// Phase 2 concept maps.
//
// Additive extension note (2026-12): the optional Diagnostics, EventSource,
// PauseController and Prober interfaces, the Caps.EventSource / Caps.Pausable
// fields and the ErrUnavailable sentinel were added without changing the
// required Plugin method set, so existing and test implementations stay valid.
package sink

import (
	"context"

	"voicego/pkg/api/types"
)

// Plugin is the v2 sink contract. Format is NOT pinned globally at Open as it
// was in Phase 1 — under Variant C each AudioChunk carries its own
// sample_rate/channels/format and a StreamConfigurable sink resamples per
// stream to the device rate (SPEC_V2 §2.1).
//
// Lifecycle: Open → (Write … / Drain)* → Close. All long ops take a
// context.Context (the project rule: every long op is context-cancellable);
// this is the one shape difference from the ARCHITECTURE_V2 sketch, which
// elided ctx for brevity. Methods are NOT required to be safe for concurrent
// callers: the sink owns a single writer goroutine (LockOSThread-pinned for
// JACK/ALSA, per CLAUDE.md) and the dispatcher drives Write/Drain from that one
// goroutine.
type Plugin interface {
	// Info returns the sink's identity and negotiated runtime state. Before
	// Open the negotiated fields (Achieved) are zero and only Name/Caps are
	// meaningful; after a successful Open, Info reports the backend-negotiated
	// AchievedParams (rate / period / buffer / backend-resample) so callers can
	// log the achieved-vs-requested rate at INFO (the Phase 2 AchievedParams
	// contract, DESIGN_PHASE2 §1). It is the symmetric analogue of the engine
	// GetInfo RPC.
	Info() Info

	// Open prepares the backend for output against cfg, configuring the device
	// at cfg.Format (or the closest format the backend will negotiate) and
	// recording what the backend actually agreed to in Info().Achieved. Calling
	// Open more than once is a programming error. ctx is honoured up to the
	// point the backend is opened; it does not govern the sink's lifetime (that
	// is Close's job).
	//
	// Returns error only (SPEC_V2 / ARCHITECTURE_V2 sink shape). The Phase 2
	// AchievedParams that Open previously RETURNED is now surfaced via
	// Info().Achieved: under Variant C the achieved rate no longer drives an
	// engine-side pre-resample decision (the sink resamples internally), so it
	// is sink-observed runtime state, not a routing output — moving it onto Info
	// keeps the 6-method symmetric shape while preserving the data. See
	// AchievedParams.
	Open(ctx context.Context, cfg Config) error

	// SupportsStreamConfigurable reports whether the sink can accept a
	// per-stream input rate — i.e. whether each Write may carry an AudioChunk at
	// a different sample_rate/channels/format than Open's cfg.Format and the
	// sink will resample/reconfigure per stream (Variant C, SPEC_V2 §2.1). The
	// Phase 2 JACK/null sinks return true (libsamplerate per-stream SRC); the
	// ALSA sink reports its per-utterance reconfigure capability here. A sink
	// returning false requires every chunk to match the open-time format.
	SupportsStreamConfigurable() bool

	// Write enqueues one PCM chunk for playback. It MUST block on a full backend
	// buffer (libasound/libjack apply the backpressure) and MUST return promptly
	// when ctx is cancelled — this block is the tail of the sink → host → plugin
	// backpressure chain (SPEC_V2 §2.5). The chunk's PCM is owned by the caller;
	// the sink MUST NOT retain it past this call. A non-nil error is fatal to
	// the current utterance.
	Write(ctx context.Context, chunk AudioChunk) error

	// Drain blocks until all queued audio has been played out by the backend, or
	// ctx is cancelled. The dispatcher calls Drain before emitting SSIP 702 END
	// so the client's "speech done" matches actual audio. It encapsulates the
	// FROZEN Phase 2 drain barrier (JACK ringbuffer drain; ALSA snd_pcm_wait +
	// silence-pad + prepare-on-reuse) as an implementation detail.
	Drain(ctx context.Context) error

	// Cancel abandons any in-flight utterance and returns the sink to a clean
	// pre-stream state, ready for the NEXT Write to begin a fresh utterance.
	// Cancel is the cancel-path counterpart to Drain (Drain waits for completion;
	// Cancel discards). The dispatcher calls Cancel on the streamCancelled path
	// (mid-utterance CANCEL from the client) INSTEAD OF Drain, so the next
	// SPEAK does not play residual + new-data interleaved (BUG 1, owner-
	// reported 2026-06-04).
	//
	// Order discipline (cross-backend, MUST hold):
	//   1. Atomically mark the active stream abandoned so the output stage
	//      stops emitting any residual PCM. Producing-side stops pushing.
	//   2. Backend-specific teardown of the in-flight buffer (JACK ring
	//      auto-drains on the read-side once active flag flips; ALSA calls
	//      snd_pcm_drop to discard hardware-queued frames).
	//   3. Reset the resampler so the next utterance starts with fresh
	//      filter history (no end-of-stream / mid-stream carry-over).
	//   4. Clear the stream-open flag so the next Write re-arms cleanly
	//      (rate, prefill silence, setActive(true), utterance-frame tally).
	//
	// Idempotent — Cancel on an idle sink (no Write since last Drain/Cancel)
	// is a no-op. Safe to call from the dispatcher goroutine immediately
	// after the in-flight Write returned with ctx.Err: at that point no
	// concurrent Write is in flight (the dispatcher serialises per-sink).
	// JACK_RT_BUG.md invariants are preserved: the ringbuffer is NEVER
	// reset from the writer side; the SPSC-safe sole-reader read-advance
	// inside the RT process callback on active==0 is what cleans the ring.
	Cancel(ctx context.Context) error

	// Close releases all backend resources. Idempotent: a second Close returns
	// nil. After Close, no other method may be called.
	Close() error
}

// Diagnostics is an optional, additive extension implemented by sinks that
// expose cumulative device audio health. It does not change the required
// Plugin method set, so external and test implementations stay valid.
// Callers type-assert a Plugin to Diagnostics.
type Diagnostics interface {
	// Underruns returns the cumulative count of buffer underruns/xruns
	// since Open (for example ALSA EPIPE/recover-path underruns or JACK RT
	// underruns). It MUST be safe for concurrent calls and allocation-free.
	Underruns() uint64
}

// AudioChunk is the host-side unit fed to Plugin.Write. Unlike the FROZEN
// Phase 1 engine.AudioChunk (whose format was pinned at sink.Open and which
// carried no rate), the v2 sink chunk carries its OWN Format (rate + channels +
// encoding) — this is the host-side counterpart of the engine wire AudioChunk
// (enginev1.AudioChunk) after the host has read it off the gRPC stream, and it
// is what makes Variant C natural: a StreamConfigurable sink resamples from
// Format to the device rate (SPEC_V2 §2.1).
//
// PCM ownership: the caller owns PCM; the sink MUST NOT retain it past Write.
type AudioChunk struct {
	// PCM is raw little-endian PCM in Format. For a pure-event position marker
	// (the host translating an enginev1 event chunk) PCM may be empty.
	PCM []byte
	// Format is this chunk's byte layout (rate + channels + encoding). For a
	// non-StreamConfigurable sink it MUST equal the open-time Config.Format.
	Format types.PCMFormat
}

// Info is the sink's identity plus its post-Open negotiated state. It is the
// symmetric analogue of the engine GetInfo payload.
type Info struct {
	// Name is the unique sink identifier ("alsa", "jack", "null"). Stable for
	// logs and config selection.
	Name string
	// Caps describes static sink behaviours the dispatcher needs.
	Caps Caps
	// Achieved reports what the backend negotiated at Open (zero before Open).
	// It carries the Phase 2 AchievedParams data (DESIGN_PHASE2 §1): the rate /
	// period / buffer the backend actually agreed to, and whether the BACKEND
	// (not the sink) is bending the rate.
	Achieved AchievedParams
}

// Caps describes static sink behaviours.
type Caps struct {
	// StreamConfigurable mirrors SupportsStreamConfigurable: the sink accepts a
	// per-stream input rate and resamples per stream (Variant C). Carried here
	// too so callers can read it off Info without a live sink.
	StreamConfigurable bool
	// EventSource is true when the sink implements the optional EventSource
	// interface (asynchronous device loss/reset events). Additive field.
	EventSource bool
	// Pausable is true when the sink implements the optional PauseController
	// interface (Pause/Resume an active stream without discarding queued
	// audio). Additive field; it is advertised metadata for Info()/diagnostics
	// before Open, while the runtime type assertion on Plugin is authoritative.
	// For Endpoint implementations it advertises per-stream PausableStream
	// support.
	Pausable bool
	// Concurrency declares whether the endpoint accepts simultaneous streams
	// (ADR-0016). The zero value is ConcurrencyExclusive (today's behaviour);
	// ConcurrencyShared is honoured only when the plugin also implements
	// Endpoint, otherwise the host treats it as exclusive and logs one WARN.
	Concurrency ConcurrencyMode
	// MaxStreams caps active streams on a ConcurrencyShared endpoint: 0 means
	// unbounded, a positive value caps admission, and a negative value is
	// invalid and treated as 1 (exclusive).
	MaxStreams int
}

// Config is the per-sink open-time configuration. It carries the device
// selection and the requested PCM format (the device target) plus opaque
// backend-specific options — everything the FROZEN Phase 2
// internal/sink.OutputConfig + open-time PCMFormat carried, in one struct.
type Config struct {
	// Name is the backend kind identifier (must match the chosen plugin's
	// Info().Name, e.g. "pipewire" or "alsa").
	Name string
	// EndpointID is the host-side identity of the configured endpoint when
	// several endpoints share one backend kind (ADR-0016). Optional metadata
	// for plugins (logging/distinguishing instances); Name remains the backend
	// kind and keeps its plugin-side validation.
	EndpointID string
	// Device is the backend device target. For ALSA this is the device string
	// ("default"; per CLAUDE.md never raw hw:0); for JACK it is the server /
	// client name. Empty selects the backend default.
	Device string
	// Format is the requested device PCM format (rate + channels + encoding) the
	// sink configures the backend for. Under Variant C a StreamConfigurable sink
	// resamples each per-stream AudioChunk to this device rate; the backend may
	// negotiate a nearby format, reported in Info().Achieved.
	Format types.PCMFormat
	// PeriodFrames is an optional requested hardware period (frames) at the
	// device rate; 0 = let the backend choose. The achieved value is reported in
	// Info().Achieved.PeriodFrames.
	PeriodFrames int
	// BufferFrames is an optional requested ring/buffer size (frames); 0 = let
	// the backend choose. The achieved value is reported in
	// Info().Achieved.BufferFrames.
	BufferFrames int
	// Extra holds backend-specific opaque options (JACK server name, ALSA
	// sub-device flags, …), mirroring the FROZEN OutputConfig.Extra escape
	// hatch. The 4.5 implementation reads its own keys here.
	Extra map[string]any
}

// AchievedParams reports what the backend negotiated at Open (SPEC_V2 sink
// behaviour; the FROZEN Phase 2 contract DESIGN_PHASE2 §1). Backends SHOULD
// return their best estimate even when an exact value is unknowable (e.g. JACK
// total round-trip latency). It is open-time-only — immutable for the sink's
// life — and is surfaced via Info().Achieved.
type AchievedParams struct {
	// PeriodFrames is the backend's hardware period in frames at the achieved
	// rate (JACK jack_get_buffer_size; ALSA snd_pcm_hw_params_get_period_size).
	PeriodFrames int
	// BufferFrames is the full ring/buffer the backend holds before applying
	// backpressure to Write (ALSA snd_pcm_hw_params_get_buffer_size; JACK
	// period * nperiods).
	BufferFrames int
	// SampleRate is the rate the backend will actually consume at. May differ
	// from Config.Format.SampleRate when the backend or sink resamples.
	SampleRate int
	// Channels is the channel count the backend actually opened.
	Channels int
	// BackendResample is true when the achieved rate differs from the requested
	// rate AND the sink itself is not doing the resampling — i.e. the backend
	// (alsa-plug, pw-jack) is bending the rate. False when the sink does the SRC
	// internally (Phase 2 JACK via libsamplerate) or when no resampling happens.
	BackendResample bool
}
