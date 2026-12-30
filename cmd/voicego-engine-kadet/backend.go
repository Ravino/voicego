package main

import (
	"context"

	enginesdk "voicego/pkg/sdk/engine"
)

// catalogEntry is one voice pack as reported by the backend. ID is the wire
// voice identifier. Path is the pack directory opened by the engine for
// synthesis.
type catalogEntry struct {
	ID         string
	Name       string
	Language   string
	SampleRate uint32
	Version    string
	Path       string
}

// synthRequest is the native-units synthesis payload handed to the backend.
// All parameter conversion from the SSIP wire scale happens in the engine
// layer before this struct is built.
type synthRequest struct {
	VoiceID   string
	VoicePath string
	VoiceRate uint32
	Text      string
	// Native 0..100 engine grid controls after wire/config mapping.
	Speed   int32
	Pitch   int32
	Volume  int32
	Lang    string
	Variant string
	// Optional dictionary file or directory passed as params.dict_path.
	DictPath string
	DictOn   bool
	// Frontend and pause controls.
	Abbreviations     bool
	SinglePreposition bool
	PunctuationLevel  int32
	NumberSize        int32
	WordPauseMs       int32
	CommaPauseMs      int32
	DotPauseMs        int32
	// ChunkSamples is the PCM callback chunk size (engine clamps [64, 65536]).
	ChunkSamples uint32
}

// backend isolates the synthesis core (linked Rust staticlib under kadet_real,
// deterministic pure-Go stub otherwise) from the plugin contract handled in
// engine.go.
type backend interface {
	// libraryVersion is reported verbatim as EngineInfo.library_version.
	libraryVersion() string
	// reentrant reports whether concurrent synthesize calls are safe.
	reentrant() bool
	// listVoices discovers installed voice packs under voicesDir. It returns
	// an error when the C ABI call fails; a missing directory yields an empty
	// slice and nil error.
	listVoices(voicesDir string) ([]catalogEntry, error)
	// synthesize streams mono S16LE PCM at req.VoiceRate into sink, honouring
	// ctx cancellation promptly.
	synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error
	// shutdown releases backend resources once, after all synthesize calls
	// have returned.
	shutdown(ctx context.Context) error
}
