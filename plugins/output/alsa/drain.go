package alsa

// Drain implementation lives in writer.serveDrain so it shares the writer's
// per-handle lock-step (alsa-lib is not concurrent per handle —
// PHASE2_AUDIO_NOTES §1.2).
//
// Simplified snd_pcm_drain model (replaces the accumulated raw-aduplex
// workarounds — the chipmunk / alignment / poll-EINTR / drain-over-wait /
// POLLOUT-not-detected cascade). Because the sink now writes to the ALSA
// "default" device like an ordinary Linux app, the ALSA stack (plug/dmix/
// PulseAudio/JACK/PipeWire plugins) does the routing and conversion, and the
// canonical primitives behave correctly. So Drain is just:
//
//  1. Compute a deadline = utteranceDur*2 + drainDeadlineSlack, where
//     utteranceDur = (frames written this utterance)/achievedRate. This
//     bounds the drain so a wedged device cannot block forever; it mirrors
//     the JACK sink's drain bound.
//  2. Call snd_pcm_drain(handle), which blocks until the backend buffer
//     empties. The backend runs it in BLOCKING mode in a dedicated goroutine
//     so the deadline / ctx-cancel can interrupt it via snd_pcm_drop
//     (backend_alsa.go drain). On the "default" plug chain snd_pcm_drain
//     works correctly — no silence-pad, no snd_pcm_delay residual math, no
//     avail busy-poll.
//  3. On timeout → best-effort snd_pcm_drop + errDrainTimeout (surfaced so a
//     stuck device cannot wedge the session). On ctx cancel → context.Canceled.
//     Otherwise nil.
//
// Tests for the drain sequence live in alsa_test.go (stub) and
// live_real_test.go (real hw).
