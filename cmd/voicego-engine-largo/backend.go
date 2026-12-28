package main

import (
	"context"

	enginesdk "voicego/pkg/sdk/engine"
)

// catalogEntry is one voice pack as reported by the backend. ID is the wire
// voice identifier (the .lgp lowercase stem); Name is the human-readable name
// from the pack header.
type catalogEntry struct {
	ID          string
	Name        string
	Language    string
	SampleRate  uint32
	Version     string
	License     string
	Description string
}

// synthRequest is the native-units synthesis payload handed to the backend.
// All parameter conversion from the SSIP wire scale happens in the engine
// layer before this struct is built.
type synthRequest struct {
	VoiceID   string
	VoiceRate uint32
	Text      string
	// Rate is the speech-speed multiplier (1.0 = engine default).
	Rate float32
	// Pitch is a relative F0 multiplier when PitchSet is true; otherwise the
	// engine default 1.0 applies.
	Pitch    float32
	PitchSet bool
	// Tone is the engine spectral tilt in [-1.0, 1.0] (0.0 neutral).
	Tone float32
	// Volume is the linear output gain (1.0 = unchanged, 0 = mute).
	Volume float32
	// Preset is the canonical timbre preset name ("" or "neutral" = neutral).
	Preset string
	// Optional style overrides; the *Set flags set the matching engine
	// *_SET flag bits, allowing an explicit neutral value to override a preset.
	PitchSemitones    float32
	PitchSemitonesSet bool
	FormantScale      float32
	FormantSet        bool
	EQLowDB           float32
	EQLowSet          bool
	EQPresenceDB      float32
	EQPresenceSet     bool
	EQHighDB          float32
	EQHighSet         bool
	BreathDB          float32
	BreathSet         bool
	PauseScale        float32
	PauseSet          bool
	// DictPath optionally overrides the engine dictionary overlay (file or dir).
	DictPath string
	// ChunkSamples is the PCM callback chunk size (engine clamps [64, 65536]).
	ChunkSamples uint32
}

// backend isolates the synthesis core (linked Rust staticlib under
// largo_real, deterministic pure-Go stub otherwise) from the plugin contract
// handled in engine.go.
type backend interface {
	// libraryVersion is reported verbatim as EngineInfo.library_version.
	libraryVersion() string
	// reentrant reports whether concurrent synthesize calls are safe.
	reentrant() bool
	// listVoices discovers installed voice packs under voicesDir. It returns
	// an error when the C ABI call fails; a missing directory yields an error,
	// an empty directory yields an empty slice and nil error.
	listVoices(voicesDir string) ([]catalogEntry, error)
	// synthesize streams mono S16LE PCM at req.VoiceRate into sink, honouring
	// ctx cancellation promptly.
	synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error
	// shutdown releases backend resources once, after all synthesize calls
	// have returned.
	shutdown(ctx context.Context) error
}
