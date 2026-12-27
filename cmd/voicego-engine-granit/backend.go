package main

import (
	"context"

	enginesdk "voicego/pkg/sdk/engine"
)

// catalogEntry is one voice pack as reported by the backend. ID is the wire
// voice identifier (the pack.ini id). Name is the human-readable display name.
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
	// backend applies the selected preset's pitch coupling / 1.0.
	Pitch    float32
	PitchSet bool
	// Preset is the timbre preset name ("" or "neutral" = neutral).
	Preset string
	// Gain is the linear output gain (1.0 = unchanged, 0 = mute).
	Gain float32
	// DictDir optionally overrides the engine dictionary overlay directory.
	DictDir string
}

// backend isolates the synthesis core (linked Rust staticlib under
// granit_real, deterministic pure-Go stub otherwise) from the plugin contract
// handled in engine.go.
type backend interface {
	// libraryVersion is reported verbatim as EngineInfo.library_version.
	libraryVersion() string
	// reentrant reports whether concurrent synthesize calls are safe.
	reentrant() bool
	// listVoices discovers installed voice packs under voicesDir. It returns
	// an error when the directory cannot be read (missing/unreadable); an
	// existing directory with no packs yields an empty slice and nil error.
	listVoices(voicesDir string) ([]catalogEntry, error)
	// synthesize streams mono S16LE PCM at req.VoiceRate into sink, honouring
	// ctx cancellation promptly.
	synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error
	// shutdown releases backend resources once, after all synthesize calls
	// have returned.
	shutdown(ctx context.Context) error
}
