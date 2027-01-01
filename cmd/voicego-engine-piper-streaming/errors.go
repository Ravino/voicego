package main

import "errors"

// Sentinel errors returned by the piper-streaming engine plugin. Callers match
// with errors.Is; values may be wrapped via fmt.Errorf("...: %w", ...).
var (
	// ErrPluginInit is returned when models_path scan finds no usable streaming
	// voice bundles, or the configured default_voice is unknown.
	ErrPluginInit = errors.New("piper-streaming: init failed")

	// ErrModelNotFound is returned when a request names a voice absent from
	// the scanned catalogue.
	ErrModelNotFound = errors.New("piper-streaming: model not found")

	// ErrModelLoad wraps a wrapper model/sidecar load failure when the voice
	// is lazy-loaded on first SPEAK.
	ErrModelLoad = errors.New("piper-streaming: model load failed")

	// ErrSynth wraps a synthesis failure (wrapper inference, phonemization or
	// protocol).
	ErrSynth = errors.New("piper-streaming: synth failed")

	// ErrClosed is returned by Synthesize after Shutdown has started.
	ErrClosed = errors.New("piper-streaming: engine closed")

	// ErrConfig is returned when the plugin TOML config is malformed.
	ErrConfig = errors.New("piper-streaming: bad config")

	// ErrSuperseded is returned when a newer SPEAK has arrived while a
	// cold-load synth is in flight.
	ErrSuperseded = errors.New("piper-streaming: synth superseded by newer request")

	// ErrCanceled wraps cooperative cancellation observed inside the streaming
	// decode loop.
	ErrCanceled = errors.New("piper-streaming: synthesis cancelled")
)
