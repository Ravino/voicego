package main

import "errors"

// Sentinel errors returned by the rhvoice engine plugin. Callers match with
// errors.Is; values may be wrapped via fmt.Errorf("...: %w", ...). They are the
// same shape on both backends (the real backend wraps librhvoice failures, the
// stub constructs them directly).
var (
	// ErrRHVoiceInit is returned when RHVoice_new_tts_engine fails or reports an
	// unexpected (non-positive) sample rate.
	ErrRHVoiceInit = errors.New("rhvoice: init failed")

	// ErrRHVoiceSynth wraps a synthesis failure from RHVoice_new_message /
	// RHVoice_speak.
	ErrRHVoiceSynth = errors.New("rhvoice: synth failed")

	// ErrVoiceNotFound is returned when a requested voice is not present in the
	// catalogue built at init.
	ErrVoiceNotFound = errors.New("rhvoice: voice not found")

	// ErrClosed is returned by Synthesize after Shutdown has completed (or is in
	// flight).
	ErrClosed = errors.New("rhvoice: engine closed")

	// ErrConfig is returned when the plugin TOML config is malformed.
	ErrConfig = errors.New("rhvoice: bad config")
)
