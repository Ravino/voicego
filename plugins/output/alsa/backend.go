package alsa

import (
	"time"

	"voicego/internal/sink"
)

// pcmHandle is the narrow interface the writer goroutine drives. The
// real (libasound) implementation lives behind the `alsa_real` build
// tag in backend_alsa.go; the default (CI-friendly) implementation is
// the in-process stub in backend_stub.go.
//
// All methods MUST be called from the single writer goroutine that
// owns this handle (LockOSThread-pinned in production), matching
// alsa-lib's "one open handle per thread" rule. The cancel flag set by
// signalCancel is the ONLY external signal the handle accepts; the
// writer re-checks it on each waitWritable timeout (≤100 ms) so Close /
// ctx-cancel stay prompt without an eventfd in any poll set.
type pcmHandle interface {
	// writeFrames pushes nFrames frames of S16LE PCM starting at
	// data into the backend. Returns the number of frames the
	// backend accepted (may be < nFrames), or a recoverable/fatal
	// error per recover.go's classification.
	//
	// data points to a buffer of at least nFrames*bytesPerFrame
	// bytes (Channels * 2 for S16LE). The handle MAY hold the
	// pointer until the call returns but MUST NOT retain it.
	writeFrames(data []byte, nFrames int) (int, error)

	// waitWritable blocks (snd_pcm_wait with a short 100 ms timeout)
	// until the backend can accept at least one period of audio OR the
	// cancel flag (signalCancel) is observed. Returns true if writable,
	// false if cancellation was signalled. The short timeout bounds how
	// long the writer can block before re-checking the cancel flag, so
	// Close / ctx-cancel are observed within ~100 ms.
	waitWritable() (writable bool, err error)

	// avail returns the number of frames the backend buffer can
	// currently accept without blocking.
	avail() (int, error)

	// drain blocks until the backend buffer empties (snd_pcm_drain),
	// bounded by deadline. On timeout it drops the buffer best-effort
	// and returns errDrainTimeout. The cancel flag (signalCancel) also
	// aborts the wait early, returning context.Canceled. deadline is the
	// per-utterance bound the writer computes (utteranceDur*2 + 2s).
	drain(deadline time.Duration) error

	// prepare calls snd_pcm_prepare. Recovery from XRUN goes
	// through here.
	prepare() error

	// state reports whether the PCM can accept snd_pcm_writei right now
	// (pcmStateWritable) or must be re-prepared first (pcmStateSetupLike).
	// The writer consults it at the start of each utterance on a REUSED
	// sink: snd_pcm_drain leaves the PCM in SND_PCM_STATE_SETUP, so the
	// next utterance's first writei would hang/fail unless we
	// snd_pcm_prepare it back to a writable state. Querying state is the
	// idempotency guard — prepare is only issued from a setup-like state,
	// so a sink that is already RUNNING is left untouched.
	state() pcmState

	// pause asks the backend to stop the playback clock while preserving the
	// hardware buffer/position (snd_pcm_pause(pcm, 1)). A non-nil error means
	// the driver/hardware cannot pause; the writer then falls back to drop().
	// Called only from the writer goroutine.
	pause() error

	// resume reverses pause() (snd_pcm_pause(pcm, 0)), continuing from the
	// preserved position. A non-nil error lets the writer apply the
	// drop/re-arm fallback. Called only from the writer goroutine.
	resume() error

	// drop discards any hardware-buffered PCM via snd_pcm_drop. Used by
	// the writer's serveCancel path (BUG 1 fix, 2026-06-04) to abandon
	// an in-flight utterance WITHOUT playing the queued tail. Leaves the
	// PCM in SND_PCM_STATE_SETUP — the writer flips needsPrepare so the
	// next utterance's first writei is preceded by a snd_pcm_prepare,
	// reusing the same prepare-on-reuse machinery the post-Drain path
	// already exercises. Idempotent and best-effort: drop on an idle PCM
	// returns nil.
	drop() error

	// recover handles -EPIPE / -ESTRPIPE / -EBADFD / -ENODEV per
	// DESIGN_PHASE2.md §3.5. Returns nil on successful recovery
	// (write may be retried), a sentinel error on fatal cases.
	recover(writeErr error) error

	// signalCancel sets the cancel flag from a goroutine OTHER than the
	// writer. Used by Sink.Write/Drain when ctx fires to interrupt a
	// blocking wait/drain, and by Sink.Close to terminate the writer
	// loop. The writer observes it on its next ≤100 ms wait iteration.
	signalCancel()

	// clearCancel non-blockingly drains any pending cancel signal so it
	// cannot poison a SUBSEQUENT utterance's waitWritable. Called from the
	// writer goroutine at utterance boundaries (serveCancel after drop,
	// serveDrain after drain completes, and serveWriteResampled at stream
	// start) so a signalCancel from utterance N's submit-ctx-fire that
	// raced past N's serveWrite (because N's writei returned nil before
	// hitting waitWritable) does NOT survive to be observed by N+1's
	// first waitWritable call — which would otherwise return (false, nil)
	// and surface as a spurious context.Canceled on the new utterance's
	// first writei that hits EAGAIN. S6 release-blocker fix 2026-06-09:
	// the wedge presented as 701 BEGIN immediately followed by 703 CANCEL
	// with zero PCM on every 250KB SPEAK across all engines, because the
	// ALSA 30 ms buffer fills in 2 chunks at 22050 Hz mono S16LE and the
	// second chunk's writei almost always hits EAGAIN → waitWritable →
	// stale cancel observed → context.Canceled.
	clearCancel()

	// close releases backend resources. Idempotent.
	close() error

	// achieved returns the AchievedParams negotiated at open.
	achieved() sink.AchievedParams

	// underrunCount returns the cumulative count of write-path underruns
	// (-EPIPE on writeFrames/waitWritable) since open. It is a lock-free
	// atomic load: safe to call from a goroutine other than the writer
	// while the handle is open (used by Diagnostics polling).
	underrunCount() uint64
}

// pcmState mirrors the subset of snd_pcm_state_t values the writer needs
// to decide whether a reused PCM must be re-prepared before the next
// utterance's first writei. ALSA exposes many states; we collapse the
// ones that are NOT directly writable (SETUP after snd_pcm_drain, XRUN,
// the freshly-opened-but-not-prepared OPEN/SETUP) into pcmStateSetupLike
// and treat everything else as "writable as-is".
type pcmState uint8

const (
	// pcmStateWritable means the PCM can accept snd_pcm_writei now
	// (PREPARED or RUNNING) — no prepare needed.
	pcmStateWritable pcmState = iota

	// pcmStateSetupLike means the PCM is in a state that rejects writei
	// until snd_pcm_prepare is called: SND_PCM_STATE_SETUP (the state a
	// PCM enters after snd_pcm_drain completes) or SND_PCM_STATE_XRUN /
	// SND_PCM_STATE_OPEN. This is the state that produced the reuse hang:
	// the second utterance's first writei was issued against a SETUP PCM.
	pcmStateSetupLike
)

// bytesPerFrame returns the byte count of one PCM frame at the given
// channel count for S16LE — the only sample format this Phase 2 sink
// supports.
func bytesPerFrame(channels int) int { return 2 * channels }
