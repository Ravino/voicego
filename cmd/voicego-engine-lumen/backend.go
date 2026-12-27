package main

import (
	"context"

	enginesdk "voicego/pkg/sdk/engine"
)

// catalogEntry is one voice pack as reported by the backend. ID is the wire
// voice identifier (manifest id). Name is the human-readable display name.
type catalogEntry struct {
	ID          string
	Name        string
	DisplayName string
	Language    string
	Locale      string
	SampleRate  uint32
	OutputRates []uint32
	Frontend    string
	License     string
	Provenance  string
	Dir         string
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
	// Pitch is the pitch offset in semitones (0 = engine default).
	Pitch float32
	// Volume is the linear output gain (1.0 = unchanged, 0 = mute). VolumeSet
	// sets LUMEN_TTS_PARAM_VOLUME_SET so 0 mutes instead of defaulting to 1.
	Volume    float32
	VolumeSet bool
	// Tone is the engine voice tone (1.0 = neutral, valid [0.5, 2.0]).
	Tone float32
	// Optional style overrides; the *Set flags set the matching engine
	// *_SET flag bits, allowing an explicit neutral value to override a preset.
	FormantShift  float32
	FormantSet    bool
	BrightnessDB  float32
	BrightnessSet bool
	WarmthDB      float32
	WarmthSet     bool
	ResonanceDB   float32
	ResonanceSet  bool
	Breathiness   float32
	BreathSet     bool
	// DSPSmooth is the 0..1 spectral smoother level (>0 buffers the utterance).
	DSPSmooth float64
	// DurationScale is the unit-duration scale (engine default 1.15).
	DurationScale float64
	// Scheduling knobs; zero selects the engine default.
	ChunkSamples     uint32
	Threads          uint32
	BeamWidth        uint32
	TopK             uint32
	CrossfadeSamples uint32
	// Preset is the canonical timbre preset name ("" or "neutral" = neutral).
	Preset string
	// DictDir optionally overrides the engine's dictionary overlay: a
	// .dict/.txt file, a directory, or a ':'-separated list.
	DictDir string
	// OutputRate is 0 (native per pack), 22050 or 48000.
	OutputRate uint32
	// Normalize requests utterance peak normalization (buffers the utterance).
	Normalize bool
	// EarlyStream sets LUMEN_TTS_PARAM_EARLY_STREAM for phrase-wise lazy
	// selection/emission (lower first-chunk latency on long text).
	EarlyStream bool
}

// backend isolates the synthesis core (linked Rust staticlib under
// lumen_real, deterministic pure-Go stub otherwise) from the plugin
// contract handled in engine.go.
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
