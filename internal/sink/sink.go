// Package sink defines the audio-sink plugin contract used by the voicego
// dispatcher. Implementations live in voicego/plugins/output/<name> and
// register themselves via Register from their init() function.
//
// See voicego/DESIGN_PHASE1.md §2.2 for the authoritative interface contract
// and rationale. Phase 2 amends the Plugin.Open signature to also return
// AchievedParams (see DESIGN_PHASE2.md §1) so callers learn what the backend
// actually negotiated for sample rate / period / buffer.
package sink

import (
	"context"

	"voicego/internal/engine"
)

// Sink is an opened audio output. Format is fixed at Open time.
type Sink interface {
	// Write enqueues one PCM chunk for playback. MUST block on full backend
	// buffer (libasound/libjack will say so) and MUST return promptly when
	// ctx is cancelled. Engines control hot-path alloc by reusing chunk.PCM;
	// the sink MUST NOT retain PCM beyond this call. A non-nil error is
	// fatal to the request — the triple worker emits SSIP ERR and tears
	// down its current synth.
	Write(ctx context.Context, chunk engine.AudioChunk) error

	// Drain blocks until all queued audio has been played out by the
	// backend, or ctx is cancelled. The triple worker calls Drain before
	// emitting SSIP END so the client's perceived "speech done" matches
	// actual audio.
	Drain(ctx context.Context) error

	// Cancel abandons any in-flight utterance and resets the sink to a
	// clean pre-stream state. Mirrors pkg/api/sink.Plugin.Cancel — see
	// that interface for the full ordering invariants. Called on
	// streamCancelled paths INSTEAD OF Drain so the next utterance is
	// not interleaved with the abandoned one's residual (BUG 1,
	// 2026-06-04). JACK_RT_BUG.md invariants MUST hold: never reset the
	// JACK ring from the writer side. Idempotent.
	Cancel(ctx context.Context) error

	// Close releases all backend resources. Idempotent.
	Close() error
}
