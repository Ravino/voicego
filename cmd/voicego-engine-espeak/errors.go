package main

import "errors"

// Sentinel errors returned by the classic espeak engine plugin. Callers match
// with errors.Is; values may be wrapped via fmt.Errorf("...: %w", ...). They are
// the same shape on both backends (the real backend wraps espeak_ERROR codes,
// the stub constructs them directly).
var (
	// ErrEspeakInit is returned when espeak_Initialize fails (returns -1) or
	// reports an unexpected sample rate (classic espeak returns its native rate,
	// 22050).
	ErrEspeakInit = errors.New("espeak: init failed")

	// ErrEspeakSynth wraps an espeak_ERROR from espeak_Synth / espeak_Synchronize.
	ErrEspeakSynth = errors.New("espeak: synth failed")

	// ErrVoiceNotFound is returned when espeak_SetVoiceByName reports failure
	// (classic espeak returns EE_INTERNAL_ERROR for an unknown voice — there is
	// no dedicated not-found code).
	ErrVoiceNotFound = errors.New("espeak: voice not found")

	// ErrClosed is returned by Synthesize after Shutdown has completed (or is in
	// flight).
	ErrClosed = errors.New("espeak: engine closed")

	// ErrConfig is returned when the plugin TOML config is malformed.
	ErrConfig = errors.New("espeak: bad config")
)
