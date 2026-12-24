package main

import (
	"context"
	"log/slog"
)

// backend is the narrow native seam between the engine's serializer/LRU and
// the ONNX Runtime + eSpeak NG implementation.
//
// The real backend (backend_real.go, build tag piper_streaming_real) drives
// the bundled libonnxruntime.so and libespeak-ng.so.1 through cgo. The default
// backend (backend_stub.go) is a pure-Go deterministic fake so the binary,
// unit tests and enginetest.CheckBinary run on hosts without native libs.
//
// THREADING — generate runs synchronously on the engine's LockOSThread
// serializer goroutine. It calls emit with each decoded window (normalised
// float32 samples) before decoding the next window; the engine's emit closure
// slices, checks cancellation, applies gain and writes S16LE PCM synchronously
// to the sink. Backpressure therefore naturally throttles decode.
type backend interface {
	// open creates sessions/data state for one validated split bundle.
	open(spec openSpec) (handle, error)

	// version returns the wrapped native library versions for EngineInfo.
	version() string
}

// openSpec is the per-voice payload passed to backend.open.
type openSpec struct {
	VoiceName   string
	EncoderPath string
	DecoderPath string
	TokensPath  string
	SidecarPath string
	SplitPath   string
	DataDir     string
	NumThreads  int
	Sidecar     *modelSidecar
	Split       *splitManifest
}

// handle is one loaded split model. A handle is driven by one goroutine at a
// time (the engine serializer) and closed when evicted from the LRU.
type handle interface {
	// sampleRate is the PCM rate from the model sidecar. The engine stamps
	// this on every WritePCM call.
	sampleRate() uint32

	// voiceName returns the bundle name this handle was opened for.
	voiceName() string

	// generate phonemizes text and runs the hybrid whole/windowed decoder.
	// Each call to emit receives normalised float32 samples in [-1, 1], valid
	// only for the duration of the call. emit returns false to abort; generate
	// must then stop promptly and return an error (or ctx.Err()); it must not
	// emit again. speed is the mapped wire speed (0.5..2.0) and scales the VITS
	// length_scale as base/speed. Cancellation is checked before the encoder,
	// between decoder windows and before each emitted slice by the engine.
	generate(ctx context.Context, text string, speed float32, emit func(samples []float32) bool) error

	// close frees sessions and native state. Idempotent.
	close()
}

// defaultBackendCtor is registered by backend_stub.go or backend_real.go.
var defaultBackendCtor func(logger *slog.Logger) backend
