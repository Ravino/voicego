package main

import "errors"

// Sentinel errors returned by the piper engine plugin. Callers match with
// errors.Is; values may be wrapped via fmt.Errorf("...: %w", ...). They are the
// same shape on both backends (the real backend wraps sherpa-onnx failures, the
// stub constructs them directly).
var (
	// ErrPiperInit is returned when models_path scan finds no usable voice
	// bundles, or the configured default_voice is unknown to the catalogue.
	ErrPiperInit = errors.New("piper: init failed")

	// ErrModelNotFound is returned when a request names a voice that is not in
	// the scanned catalogue.
	ErrModelNotFound = errors.New("piper: model not found")

	// ErrModelLoad wraps a sherpa-onnx OfflineTts construction failure (missing
	// onnx file, missing tokens.txt, etc.) reported when the voice is lazy-loaded
	// on first SPEAK.
	ErrModelLoad = errors.New("piper: model load failed")

	// ErrPiperSynth wraps a synthesis failure from GenerateWithCallback (sherpa
	// returned no audio without an explicit cancel).
	ErrPiperSynth = errors.New("piper: synth failed")

	// ErrClosed is returned by Synthesize after Shutdown has completed (or is in
	// flight).
	ErrClosed = errors.New("piper: engine closed")

	// ErrConfig is returned when the plugin TOML config is malformed.
	ErrConfig = errors.New("piper: bad config")

	// ErrSuperseded is returned by the cold-load grace path when a NEWER
	// SPEAK has arrived while this one is still mid-synth — the engine's
	// latestEpoch no longer matches the cmd's stamped epoch. Callers
	// observing this know the user navigated past this utterance; behave
	// like context.Canceled (do not play audio the user no longer wants).
	ErrSuperseded = errors.New("piper: synth superseded by newer request")
)
