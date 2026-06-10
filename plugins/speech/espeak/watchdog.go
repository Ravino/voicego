package espeak

// watch is the per-request watchdog goroutine. One per active
// Synthesize call.
//
// Spawned by engineImpl.Synthesize. Owns no resources beyond the
// reference to the pooled synthCmd; observes ctx and done.
//
// Stop:
//   - cmd.done signalled by serializer → watchdog recycles the
//     command into the engine's pool and returns. The serializer
//     only signals done AFTER it has called backend.release, which
//     itself only runs after the consumer has finished — so done
//     implies the synthCmd is safe to reuse.
//   - cmd.ctx.Done fires → call backend.cancel (espeak_Cancel on
//     the real backend) ONLY IF this cmd is still the in-flight
//     synth (activeCmd == cmd, checked under cancelMu), then wait
//     for cmd.done before exiting. The real backend's cancel runs on
//     a thread OTHER than the serializer; that is intentional — only
//     Cancel can unblock espeak_Synchronize from a non-serializer
//     goroutine. See DESIGN_PHASE2.md §2.8.
//
// Generation guard (the heap-corruption fix): the dispatcher gives
// every request its own reqCtx and cancels it on EVERY normal
// completion (triple.go process() defer). So cmd.ctx.Done fires for
// ordinary success, not just genuine client cancels — and a Go
// select over {done, ctx.Done} is non-deterministic when both are
// ready. Previously this let request N's watchdog call espeak_Cancel
// AFTER request N had finished, concurrently with request N+1's
// espeak_SetVoiceByName/SetParameter/Synth, corrupting espeak's
// process-global state → glibc abort(). The cancelMu/activeCmd guard
// makes espeak_Cancel fire if and only if THIS cmd's espeak mutation
// window is still open at the instant of the guarded check.
//
// The watchdog is the sole agent that recycles the synthCmd to the
// engine's cmd pool. Recycling here (vs. in the consumer) means
// the consumer never has to touch engineImpl state on its hot path.
//
// Observation point: the select below.
func (e *engineImpl) watch(cmd *synthCmd) {
	defer e.recycleCmd(cmd)
	select {
	case <-cmd.done:
		return
	case <-cmd.ctx.Done():
		// Decide-and-cancel atomically under cancelMu. Holding the
		// lock across both the check AND the backend.cancel call is
		// load-bearing: the serializer's disarmCancel cannot clear
		// activeCmd between our check and the Cancel (it blocks on
		// cancelMu), and the serializer cannot arm the NEXT request
		// (which also takes cancelMu) until we release. So if we
		// observe activeCmd == cmd, espeak is genuinely mid-synth for
		// THIS request and Cancel is safe; if not, this request has
		// already left its mutation window and we must not touch
		// espeak (doing so could collide with a later request).
		e.cancelMu.Lock()
		shouldCancel := e.activeCmd == cmd
		if shouldCancel {
			// Best-effort cancel; ignore error (logged by backend).
			// espeak_Cancel signals the worker to stop and returns
			// promptly — we are NOT parked in espeak while holding
			// cancelMu for an unbounded time.
			if err := e.backend.cancel(); err != nil {
				e.logger.Warn("espeak: cancel returned error", "err", err)
			}
		}
		e.cancelMu.Unlock()
		// Wait for the serializer to actually finish so we don't
		// race a subsequent Synth's setup. cmd.done is signalled
		// once backend.release returns.
		<-cmd.done
	}
}
