package espeak

import (
	"runtime"
)

// serializerLoop is the single-goroutine event loop that owns
// libespeak's process-global FFI handle for the engine's lifetime.
//
// Pinned via runtime.LockOSThread because espeak holds TLS state
// inside its internal worker thread and Go's free-running scheduler
// could otherwise route serialiser calls across OS threads in ways
// that confuse libespeak's bookkeeping. Per DESIGN_PHASE2.md §2.2
// row 1: "runtime.LockOSThread-pinned".
//
// Lifecycle:
//   - Spawned by engineImpl.Init.
//   - Owner: engineImpl. There is exactly one serializer per
//     engineImpl, and at most one engineImpl per process.
//   - Stop: engineImpl.Close closes quitCh; serializerLoop drains
//     cmdCh with ErrClosed and exits; serializerDone is closed via
//     defer.
//   - Observation point: the for-select below.
func (e *engineImpl) serializerLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(e.serializerDone)

	for {
		select {
		case cmd := <-e.cmdCh:
			e.serveCmd(cmd)
		case <-e.quitCh:
			// Drain any pending commands so callers don't park
			// forever. After this returns we exit and the
			// engineImpl's Close path runs backend.terminate.
			e.drainCmdCh()
			return
		}
	}
}

// failSetup is the failure path used when the per-request critical
// section never reaches backend.synth. The consumer + watchdog have
// not been spawned (Synthesize is still blocked on readyErr) so we
// must deliver the error, the done signal, AND the consumerDone
// signal directly so the cmd round-trips cleanly through the pool
// once Synthesize observes the error.
//
// Synthesize is responsible for recycling the command in this path
// because the watchdog never spawned.
func (e *engineImpl) failSetup(cmd *synthCmd, err error) {
	// Close the out chan so callers that somehow received it (none
	// in the current flow — Synthesize hasn't returned out yet)
	// see the channel closed. Also satisfies the "out is always
	// closed exactly once per request" invariant.
	close(cmd.out)
	cmd.done <- struct{}{}
	cmd.consumerDone <- struct{}{}
	cmd.readyErr <- err
}

// serveCmd is the per-request critical section. e.mu is held across
// the entire span — voice swap, params, synth, synchronize, release
// — to honour DESIGN_PHASE2.md §2.7's "one mutex" invariant.
//
// On a setup error (voice load, params, synth queue), readyErr is
// signalled with the error and the consumer is never spawned. On
// success, readyErr is signalled with nil and the consumer drains
// the per-request handle in parallel; serveCmd then blocks on
// synchronize before releasing the handle.
func (e *engineImpl) serveCmd(cmd *synthCmd) {
	// Short-circuit if ctx already fired before we picked it up.
	if err := cmd.ctx.Err(); err != nil {
		e.failSetup(cmd, err)
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	// Open the espeak-global mutation window for this request BEFORE
	// the first espeak call (setVoice mutates espeak's process-global
	// voice state). Until disarmCancel runs, the watchdog may
	// legitimately fire backend.cancel for THIS cmd. We must disarm on
	// every exit path below — armed-but-never-disarmed would let a
	// later request's watchdog believe THIS finished cmd is still
	// in-flight. The setup-failure paths therefore disarm before
	// failSetup; the success path disarms after synchronize() returns.
	//
	// Why the window must start here and not at backend.synth: the
	// crash signature is espeak_Cancel colliding with
	// espeak_SetVoiceByName/SetParameter of the NEXT request. The
	// guard must cover espeak's full mutation span, which begins at
	// the first espeak call of the utterance, i.e. setVoice.
	e.armCancel(cmd)

	// Voice swap + cache touch. Empty voice name is permitted —
	// libespeak keeps the previously-selected voice.
	if cmd.req.Voice != "" {
		e.cache.touchLocked(cmd.req.Voice)
		if err := e.backend.setVoice(cmd.req.Voice); err != nil {
			e.disarmCancel(cmd)
			e.failSetup(cmd, err)
			return
		}
	}

	// Apply rate/pitch/volume. Engine-native ints — the dispatcher
	// has already called Normalize, but the wire-shape SynthRequest
	// uses float32. Truncate to int per espeak's API.
	if err := e.backend.setParams(
		int(cmd.req.Rate),
		int(cmd.req.Pitch),
		int(cmd.req.Volume),
	); err != nil {
		e.disarmCancel(cmd)
		e.failSetup(cmd, err)
		return
	}

	// Begin the synth. backend.synth returns once espeak has queued
	// the utterance into its worker thread.
	h, err := e.backend.synth(cmd.req.Text)
	if err != nil {
		e.disarmCancel(cmd)
		e.failSetup(cmd, err)
		return
	}

	// Hand the handle to the consumer goroutine, then signal
	// "ready" (success) so Synthesize can return the out chan.
	cmd.handleCh <- h
	cmd.readyErr <- nil // success — nil error

	// Block until espeak finishes (or cancel fires). Holding e.mu
	// across synchronize is what makes engine-level parallelism = 1
	// per SPEC §8.1. With AUDIO_OUTPUT_RETRIEVAL, espeak_Synth runs
	// on espeak's internal worker thread and espeak_Synchronize
	// blocks here until that worker drains the queue — so espeak is
	// still mutating this request's global state right up until
	// synchronize() returns. The cancel window therefore stays armed
	// across this call (a genuine mid-synth ctx cancel must be able
	// to fire espeak_Cancel here to unblock the worker).
	if syncErr := e.backend.synchronize(); syncErr != nil {
		e.logger.Warn("espeak: synchronize returned error", "err", syncErr)
	}

	// Close the mutation window: espeak has finished touching this
	// request's global state. From here on the watchdog's ctx.Done
	// branch sees activeCmd != cmd and will NOT call cancel. We hold
	// cancelMu only briefly here and NOT across any blocking espeak
	// call, so we cannot deadlock against a watchdog that is parked
	// in espeak_Cancel (which itself returns promptly).
	e.disarmCancel(cmd)

	// Synth is complete (or cancel ran). Wait for the consumer to
	// drain remaining bytes and exit before we free the handle's
	// backing memory (consumerDone is signalled in the consumer's
	// defer). Only then signal done to the watchdog; that ordering
	// means "done" implies "all in-flight goroutines have stopped
	// touching this cmd's handle, safe to recycle".
	<-cmd.consumerDone
	e.backend.release(h)
	cmd.done <- struct{}{}
}
