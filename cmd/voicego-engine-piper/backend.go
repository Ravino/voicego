//go:build !piper_real

package main

import (
	"context"
	"log/slog"
)

// backend is the narrow FFI seam separating the engine's serializer + per-voice
// LRU from the piper backend. The real backend (native.go / engine_native.go, build tag
// piper_real) links the external C ABI static library libpiper_tts.a; the
// default backend (backend_stub.go) is a pure-Go fake so the binary + unit
// tests build + run on CI hosts without the engine staticlib/runtime libs.
//
// THREADING — sherpa-onnx OfflineTts.GenerateWithCallback fires the
// per-segment callback SYNCHRONOUSLY on the calling goroutine (DIFFERENT from
// RHVoice / espeak whose callbacks fire on a worker thread). The engine's
// serializer therefore drives generate() directly with its own emit closure
// pushing to the SDK Sink — no producer-consumer goroutine pair, no ringbuffer.
// Reentrancy on a single handle is NOT documented; open/generate/close are all
// called from the serializer goroutine.
type backend interface {
	// open builds a sherpa-onnx OfflineTts for one voice bundle (modelPath +
	// tokensPath + dataDir resolved by the catalog scan). numThreads is
	// OfflineTtsModelConfig.NumThreads (<=0 → 1); maxNumSentences is
	// OfflineTtsConfig.MaxNumSentences (<=0 → sherpa default); provider is
	// OfflineTtsModelConfig.Provider ("" → "cpu").
	open(spec openSpec) (handle, error)

	// version returns the wrapped library version string (sherpa.GetVersion on
	// the real backend; a constant on the stub).
	version() string
}

// openSpec is the per-voice payload passed to backend.open. Kept distinct from
// the catalog's voiceBundle so the stub backend has no build dependency on the
// catalog wiring.
type openSpec struct {
	VoiceName       string
	ModelPath       string
	TokensPath      string
	DataDir         string
	NumThreads      int
	MaxNumSentences int
	Provider        string
}

// handle is one loaded voice's OfflineTts state. generate is one-at-a-time per
// handle (the engine serialises). close frees the underlying OfflineTts and is
// idempotent.
type handle interface {
	// sampleRate is the PCM rate the model emits, queried from the loaded
	// handle (SampleRate() on the real backend). The engine stamps this rate
	// onto every AudioChunk it pushes (§2.1 per-chunk authoritative rate,
	// Variant C).
	sampleRate() uint32

	// voiceName returns the bundle name this handle was opened for. Used by
	// the engine for log + LRU bookkeeping.
	voiceName() string

	// generate runs a blocking synthesis of text at the given speed. For each
	// segment (typically one sentence under MaxNumSentences=1) the underlying
	// library produces, it calls emit(samples) with normalised float32 samples
	// in [-1, 1]; samples are only valid for the duration of the emit call.
	// emit returns true to continue / false to abort — a ctx-cancel observation
	// inside the engine's emit closure returns false, which sherpa honours at
	// the next segment boundary.
	generate(ctx context.Context, text string, speed float32, emit func(samples []float32) bool) error

	// close frees the underlying OfflineTts (DeleteOfflineTts on the real
	// backend; stub state on the stub). Idempotent.
	close()
}

// defaultBackendCtor is set by backend_stub.go (default build) or
// backend_real.go (piper_real build). The engine constructs the backend via
// this; tests + main() obtain a backend the same way.
var defaultBackendCtor func(logger *slog.Logger) backend
