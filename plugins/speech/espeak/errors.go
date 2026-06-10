// Package espeak binds voicego's engine contract to libespeak.
//
// CGO justification: libespeak is the canonical C TTS library; vanilla
// espeak has no Go reimplementation. See voicego/CLAUDE.md and the
// project-level no-CGO-without-justification rule.
//
// Build modes:
//
//   - Default build (no tags): the package links a small in-process
//     stub backend so the wider voicego tree builds and tests on
//     hosts without libespeak-dev. The stub is selected automatically
//     via Go build tags (see backend_stub.go vs backend_espeak.go).
//   - Real engine (`-tags espeak_real`): the package binds to
//     libespeak via cgo. Requires libespeak-dev (vanilla espeak —
//     verify `pkg-config --exists espeak` or fall back to bare
//     `-lespeak`).
//
// Phase 2C scope per DESIGN_PHASE2.md §2.
package espeak

import "errors"

// Sentinel errors returned by the espeak engine. Callers MUST use
// errors.Is for matching; values may be wrapped via fmt.Errorf("...: %w", ...).
var (
	// ErrEspeakInit is returned when espeak_Initialize fails or returns
	// an unexpected sample rate (vanilla espeak always returns 22050).
	ErrEspeakInit = errors.New("espeak: init failed")

	// ErrEspeakSynth wraps an espeak_ERROR return from espeak_Synth.
	// The underlying C error code is included in the wrapper string.
	ErrEspeakSynth = errors.New("espeak: synth failed")

	// ErrVoiceNotFound is returned when espeak_SetVoiceByName reports
	// EE_NOT_FOUND for the requested voice.
	ErrVoiceNotFound = errors.New("espeak: voice not found")

	// ErrClosed is returned by Synthesize / Preload after Close has
	// completed (or is in flight).
	ErrClosed = errors.New("espeak: engine closed")

	// ErrSerializerBusy is returned when Close races a Synthesize and
	// the serializer command channel is no longer accepting work.
	ErrSerializerBusy = errors.New("espeak: serializer not accepting commands")

	// ErrConfig is returned when EngineConfig.Extra is malformed.
	ErrConfig = errors.New("espeak: bad config")
)

// The espeak_ERROR → Go error mapping lives in backend_espeak.go
// (gated by the espeak_real build tag) because only the libespeak
// backend produces those codes. The stub backend constructs Go
// errors directly via fmt.Errorf with package sentinels.
