package main

import (
	"context"

	enginesdk "voicego/pkg/sdk/engine"
)

// catalogEntry is one voice bank as reported by the backend. ID is the wire
// voice identifier (the lower-case VSPK filename stem without vesper_).
type catalogEntry struct {
	ID         string
	Name       string
	Language   string
	SampleRate uint32
	Format     string
	Path       string
}

// synthRequest is the native-units synthesis payload handed to the backend.
// All parameter conversion from the SSIP wire scale happens in the engine
// layer before this struct is built.
type synthRequest struct {
	VoiceID   string
	VoiceRate uint32
	Text      string
	// Backend is "auto"/"native"/"pack"/"formant".
	Backend string
	// Rate is the speech-speed multiplier (1.0 = engine default).
	Rate float32
	// Pitch is the pitch shift in semitones (0 = engine default).
	Pitch float32
	// Tone is the spectral tilt in [-1.0, 1.0] (0.0 = neutral).
	Tone float32
	// Persona is the canonical native timbre preset name (never empty).
	Persona string
	// Breath is the aspiration-noise amount in [0, 1] (0 = off).
	Breath float32
	// FormantScale is 0 (or 1.0) for natural recorded formants, otherwise a
	// vocal-tract scale in [0.7, 1.5].
	FormantScale float32
	// Volume is the linear output gain (1.0 = unchanged, 0 = mute).
	Volume float32
	// DictDir is an optional dictionary directory layer; empty uses
	// VESPER_DICT_DIR env in the engine.
	DictDir string
	// DictPath is an optional ':'-separated list of dictionary files/dirs
	// loaded after DictDir; empty uses VESPER_DICT_PATH env in the engine.
	DictPath string
}

// backend isolates the synthesis core (linked Rust staticlib under
// vesper_real, deterministic pure-Go stub otherwise) from the plugin contract
// handled in engine.go.
type backend interface {
	// libraryVersion is reported verbatim as EngineInfo.library_version.
	libraryVersion() string
	// reentrant reports whether concurrent synthesize calls are safe.
	reentrant() bool
	// listVoices discovers installed voice banks under voicesDir. It returns
	// an error when the directory cannot be read (missing/unreadable); an
	// existing directory with no banks yields an empty slice and nil error.
	listVoices(voicesDir string) ([]catalogEntry, error)
	// synthesize streams mono S16LE PCM at req.VoiceRate into sink, honouring
	// ctx cancellation promptly.
	synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error
	// shutdown releases backend resources once, after all synthesize calls
	// have returned.
	shutdown(ctx context.Context) error
}
