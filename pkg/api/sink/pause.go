package sink

import "context"

// PauseController is an optional, additive extension implemented by sinks that
// can stop and continue an active stream without discarding queued audio. It
// does not change the required Plugin method set: callers type-assert a Plugin
// to PauseController (and consult Caps.Pausable as advertised metadata; the
// runtime type assertion is authoritative).
//
// Calling discipline:
//   - The sink is single-owner and non-concurrent (see Plugin): the arbiter
//     calls Pause/Resume from its single device-executor goroutine, serialized
//     with Write/Drain/Cancel/Close. Implementations are NOT required to be
//     safe for concurrent calls with each other or with Write/Drain/Cancel/Close.
//   - The arbiter only calls Pause after at least one successful Write on the
//     current stream and before the terminal Drain/Cancel; Resume only after a
//     successful Pause and before terminal Drain/Cancel.
//   - Implementations MUST nevertheless be idempotent and safe for direct
//     callers: Pause with no active stream is a no-op returning nil; Pause
//     twice is a no-op returning nil; Resume when not paused is a no-op
//     returning nil.
//
// Pause semantics:
//   - Stop rendering audio promptly. Preserve queued samples and playback
//     position where the backend supports it; if the backend cannot pause its
//     clock, the implementation may discard at most the already-queued hardware
//     buffer so output stops promptly and the next Write after resume starts a
//     clean continuation (never garbage, stale resampler state, or a hang).
//   - Must not block longer than ctx and must be bounded; honour ctx
//     cancellation (return ctx.Err()).
//   - Must not count paused silence as an underrun/xrun.
//   - Must not allocate, log, or enter Go from a real-time callback.
//
// Resume semantics:
//   - Continue from the retained position (or begin cleanly after fallback
//     discard) and return once playback can proceed. Idempotent; no-op if not
//     paused. Must not reset retained audio or resampler state when pause
//     preserved it.
//
// Terminal operations while paused:
//   - Cancel is always accepted, discards queued audio and clears paused state
//     (a subsequent Resume is a no-op; the next Write starts fresh).
//   - Drain works while paused: it resumes the output first, then drains to
//     completion (it must not wait on a frozen device).
//   - Close releases resources and clears paused state.
//
// Errors:
//   - Pause/Resume return ctx.Err() when cancelled; any other error is a device
//     error. Pause/Resume on a closed or unopened sink return an error
//     consistent with the Write/Drain/Cancel wrappers.
//   - The arbiter marks the handle broken on non-context errors and surfaces
//     the error to the worker, which terminates the utterance as a stream
//     failure.
//
// Host fallback: a sink that does not implement PauseController (including
// third-party and test fakes) is still accepted by the arbiter; the host
// simply stops writing and holds the lease while buffered audio plays out.
type PauseController interface {
	// Pause stops rendering the active stream promptly, preserving queued
	// audio and position where supported. Idempotent; no-op if idle/already
	// paused. Bounded by ctx.
	Pause(ctx context.Context) error
	// Resume continues a paused stream from the retained position. Idempotent;
	// no-op if not paused. Bounded by ctx.
	Resume(ctx context.Context) error
}
