package main

import "errors"

// Sentinel errors returned by the espeak-ng engine plugin. Callers match with
// errors.Is; values may be wrapped via fmt.Errorf("...: %w", ...). They are the
// same shape on both backends (the real backend wraps espeak_ng_STATUS codes,
// the stub constructs them directly).
var (
	// ErrEspeakInit is returned when espeak_ng_Initialize fails or returns an
	// unexpected sample rate (espeak-ng returns its native rate, ~22050).
	ErrEspeakInit = errors.New("espeak-ng: init failed")

	// ErrEspeakSynth wraps an espeak_ng_STATUS error from espeak_ng_Synthesize.
	ErrEspeakSynth = errors.New("espeak-ng: synth failed")

	// ErrVoiceNotFound is returned when espeak_ng_SetVoiceByName reports
	// ENS_VOICE_NOT_FOUND for the requested voice.
	ErrVoiceNotFound = errors.New("espeak-ng: voice not found")

	// ErrClosed is returned by Synthesize after Shutdown has completed (or is in
	// flight).
	ErrClosed = errors.New("espeak-ng: engine closed")

	// ErrConfig is returned when the plugin TOML config is malformed.
	ErrConfig = errors.New("espeak-ng: bad config")

	// ErrSilentSynth is returned by the consume loop when espeak-ng finishes a
	// synthesis for non-empty input text but produces zero PCM bytes — the
	// "silent EOF" failure mode observed on Debian 13 / espeak-ng 1.52 when
	// SetVoiceByName accepts a display-name voice (e.g. "Russian") yet the
	// subsequent Synthesize emits nulls. The guard converts this into a loud
	// gRPC error so voicegod surfaces it as SSIP 502 + slog WARN instead of a
	// silent end-of-stream that masquerades as success.
	ErrSilentSynth = errors.New("espeak-ng: synthesizer produced no audio for non-empty text")
)
