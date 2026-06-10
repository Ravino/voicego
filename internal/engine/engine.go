// Package engine defines the speech-engine plugin contract used by the
// voicego dispatcher. Implementations live in voicego/plugins/speech/<name>
// and register themselves via Register from their init() function.
//
// See voicego/DESIGN_PHASE1.md §2.1 for the authoritative interface contract
// and rationale.
package engine

import (
	"context"
	"log/slog"
)

// Engine is the contract every speech plugin satisfies.
//
// All methods MUST be safe for concurrent calls UNLESS Capabilities reports
// Reentrant=false, in which case the engine SHOULD serialise internally and
// the dispatcher MUST NOT assume parallelism within the same engine.
type Engine interface {
	// Name returns the unique engine identifier (e.g. "espeak", "piper").
	// Collisions are fatal at startup.
	Name() string

	// Init is called once after construction and before any Synthesize.
	// Engines that need expensive one-shot setup do it here. Init MUST NOT
	// spawn long-lived goroutines; if it does, they must shut down in Close.
	Init(ctx context.Context) error

	// Close releases all engine-owned resources. Called once at shutdown.
	// After Close returns, no other method may be called.
	Close() error

	// Languages returns the BCP-47 language tags supported by the engine.
	Languages(ctx context.Context) ([]string, error)

	// Voices returns the voices available for the given language tag.
	// An empty lang means "all voices".
	Voices(ctx context.Context, lang string) ([]Voice, error)

	// ParamBounds returns the min/max for rate/pitch/volume.
	ParamBounds() ParamBounds

	// Normalize clamps OOB params and converts wire-shape ints to the
	// engine's internal numeric domain. Caller MUST pass the returned
	// SynthRequest to Synthesize, not the original.
	Normalize(req SynthRequest) SynthRequest

	// Capabilities describes engine-static behaviours the dispatcher needs.
	Capabilities() EngineCaps

	// Synthesize starts producing audio for req. Returns a receive-only
	// channel of AudioChunk that closes when synthesis is complete or
	// ctx is cancelled. The chunk channel MUST be drained or ctx MUST be
	// cancelled; otherwise the engine leaks goroutines.
	Synthesize(ctx context.Context, req SynthRequest) (<-chan AudioChunk, error)
}

// PreloadingEngine is an optional capability for engines that benefit from
// loading voice data at server start. Implemented by engines whose config
// marks voices with preload=true.
type PreloadingEngine interface {
	Engine
	// Preload loads the named voices into the engine's voice cache.
	// Called once during startup, after Init, before the dispatcher accepts work.
	Preload(ctx context.Context, voices []string) error
}

// EngineCaps describes static facts about an engine instance.
type EngineCaps struct {
	// SharingMode reports whether the engine shares voice data across
	// concurrent synth requests.
	SharingMode SharingMode

	// Reentrant reports whether multiple concurrent Synthesize calls
	// against this Engine instance are safe. When false, the dispatcher
	// still creates one triple worker per (client, engine, voice) but the
	// engine plugin itself serialises behind an internal queue.
	Reentrant bool

	// SampleRate is the PCM sample rate (Hz) the engine emits.
	SampleRate int
	// Channels is the channel count the engine emits.
	Channels int
	// SampleFormat is the PCM encoding the engine emits.
	SampleFormat SampleFormat
}

// SharingMode reports how an engine handles per-request voice state.
type SharingMode uint8

const (
	// SharingShared means one model is held in memory, with per-request
	// inference context.
	SharingShared SharingMode = iota
	// SharingPerClient means the engine cannot share and must clone state
	// per concurrent client.
	SharingPerClient
)

// SampleFormat enumerates the PCM encodings engines may emit.
// Phase 1 supports S16LE and F32LE; extend in Phase 2 if engines need it.
type SampleFormat uint8

const (
	// FormatS16LE is signed 16-bit little-endian PCM.
	FormatS16LE SampleFormat = iota
	// FormatF32LE is IEEE 754 32-bit little-endian floating point PCM.
	FormatF32LE
)

// SynthRequest is the engine-shape input to Synthesize. WireRequest →
// SynthRequest happens in the dispatcher via Engine.Normalize.
type SynthRequest struct {
	// Text is the input text, already de-SSML'd / escape-normalised by caller.
	Text string
	// Voice is the engine-local voice name.
	Voice string
	// Language is the BCP-47 tag; may be empty if voice fully implies it.
	Language string
	// Rate is the post-Normalize speech rate in engine-native units.
	Rate float32
	// Pitch is the post-Normalize pitch in engine-native units.
	Pitch float32
	// Volume is the post-Normalize volume in engine-native units.
	Volume float32
}

// Voice describes one selectable voice in an engine.
type Voice struct {
	// Name is the engine-local voice identifier.
	Name string
	// Language is the BCP-47 language tag.
	Language string
	// Variant is an optional sub-voice tag; "" if engine has no variant axis.
	Variant string
	// Gender is "male", "female", or "" if engine doesn't expose it.
	Gender string
}

// ParamBounds carries per-parameter clamping ranges. Engines load these from
// their config.toml; the dispatcher uses them only for diagnostics — the
// actual clamp happens in Engine.Normalize.
type ParamBounds struct {
	// Rate is the allowed range for SynthRequest.Rate.
	Rate Range
	// Pitch is the allowed range for SynthRequest.Pitch.
	Pitch Range
	// Volume is the allowed range for SynthRequest.Volume.
	Volume Range
}

// Range is an inclusive numeric interval.
type Range struct {
	// Min is the inclusive minimum.
	Min float32
	// Max is the inclusive maximum.
	Max float32
}

// AudioChunk is the unit the engine streams to the sink. Format (sample rate
// / channels / sample format) is FIXED at sink.Open time; chunks do NOT
// carry their format. PCM bytes are owned by the engine until the consumer
// returns from sink.Write — engines MAY reuse the backing buffer after that,
// so the sink MUST NOT retain PCM past the Write call.
type AudioChunk struct {
	// PCM is raw little-endian PCM matching the sink's open-time format.
	PCM []byte
	// Mark is an optional in-band marker for SSIP INDEX_MARK; nil if none.
	Mark *Mark
}

// Mark is an in-band index marker emitted by engines that support SSML
// <mark/> or equivalent.
type Mark struct {
	// Name is the user-supplied mark identifier.
	Name string
	// Offset is the byte offset into the parent AudioChunk.PCM where the
	// mark fires.
	Offset int
}

// Factory builds an Engine from its parsed per-engine config. Plugin
// packages register a Factory in their init() function.
type Factory func(cfg EngineConfig, logger *slog.Logger) (Engine, error)

// EngineConfig is the typed shape of a per-engine config.toml file.
type EngineConfig struct {
	// Name is the engine identifier (must match the registry key).
	Name string
	// OutputModule is an optional override of [defaults].output_module.
	OutputModule string
	// PoolSize is the LRU voice cache size; default 1.
	PoolSize int
	// Bounds carries the per-parameter clamp ranges.
	Bounds ParamBounds
	// Voices lists the configured voices.
	Voices []VoiceConfig
	// Extra holds engine-specific opaque options.
	Extra map[string]any
}

// VoiceConfig describes one entry in an engine's [[voices]] config table.
type VoiceConfig struct {
	// Name is the engine-local voice identifier.
	Name string
	// Language is the BCP-47 language tag.
	Language string
	// Preload requests that this voice be loaded at startup via
	// PreloadingEngine.Preload.
	Preload bool
}
