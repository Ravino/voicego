package main

import (
	"context"
	"log/slog"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// backend is the narrow seam between the engine lifecycle and the synthesis
// implementation. The real backend (native.go, build tag piper_streaming_real)
// links the external C ABI v1 static library libpiper_streaming_tts.a and lets
// the wrapper own model discovery, the catalogue, LRU/preload, sanitizer,
// wire-parameter mapping, cold-load grace and cancellation. The default backend
// (backend_stub.go) is a pure-Go deterministic fake so the binary, unit tests
// and enginetest.CheckBinary run on hosts without native libraries.
type backend interface {
	// init opens the underlying engine and builds the catalogue. It must be
	// called once before any other method.
	init() error

	// version returns the wrapped library version string for EngineInfo.
	version() string

	// modelsDir returns the resolved models_path actually scanned.
	modelsDir() string

	// catalog returns the immutable voice/language catalogue built by init.
	catalog() *catalog

	// synthesize runs one utterance, writing S16LE mono PCM to sink. The
	// wrapper maps wire parameters, resolves the voice, applies cold-load
	// grace/supersession and cancellation.
	synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error

	// shutdown releases the native engine / stub state. Idempotent.
	shutdown(ctx context.Context) error
}

// defaultBackendCtor is registered by backend_stub.go (default build) or
// native.go (piper_streaming_real build). Tests may replace it to inject a
// fake backend.
var defaultBackendCtor func(cfg *parsedConfig, logger *slog.Logger) backend
