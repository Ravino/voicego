//go:build !linux || !newfon_real || !cgo

package main

import (
	"context"

	enginev1 "voicego/pkg/api/engine/v1"
)

// coreSampleRate is the fixed output rate of the Newfon speech core (10 kHz,
// mono, signed 8-bit PCM). Output at any other rate is produced by resampling.
const coreSampleRate uint32 = 10000

// backend isolates the Newfon synthesis core (native C library in `newfon`
// builds, a deterministic pure-Go stub otherwise) from the shared plugin
// contract handled in engine.go.
type backend interface {
	// libraryVersion is reported verbatim as EngineInfo.library_version.
	libraryVersion() string
	// reentrant reports whether concurrent synthesize calls are safe.
	reentrant() bool
	// synthesize feeds encoded KOI8-R text segments to the core and writes
	// core-rate PCM into stream. The caller flushes stream only when
	// synthesize returns nil.
	synthesize(ctx context.Context, cfg config, voice int, segments [][]byte, req *enginev1.SynthRequest, stream *pcmStream) error
	// lookup resolves a lowercase word to a stressed pronunciation. found is
	// false when no pronunciation is available. err is reserved for context
	// cancellation or a backend failure.
	lookup(ctx context.Context, word string) (pronunciation string, found bool, err error)
	// shutdown releases backend resources once, after all Synthesize calls
	// have returned.
	shutdown(ctx context.Context) error
}

// newBackend is implemented by backend_stub.go (default builds) and the
// native backend (linux && newfon && cgo).
