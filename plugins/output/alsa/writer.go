package alsa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/safego"
	"voicego/internal/sink"
)

// cmdKind enumerates the command types the writer goroutine handles.
type cmdKind uint8

const (
	cmdKindWrite cmdKind = iota + 1
	cmdKindDrain
	// cmdKindCancel implements pkg/api/sink.Plugin.Cancel for the ALSA
	// backend (BUG 1 fix, 2026-06-04). Teardown order under the FROZEN
	// Phase 2 reuse machinery:
	//   1. handle.drop() — snd_pcm_drop discards hardware-buffered PCM
	//      and leaves the PCM in SND_PCM_STATE_SETUP.
	//   2. needsPrepare = true — the existing prepare-on-reuse gate in
	//      serveWriteResampled's stream-start branch picks this up and
	//      calls handle.prepare() before the first writei.
	//   3. resampler.reset() — fresh filter history so the next utterance
	//      does not inherit the abandoned one's EOF latch / mid-stream
	//      filter state.
	//   4. streamArmed = false, pendingRate = 0, uttFrames = 0 — next
	//      Write takes the !streamArmed branch and re-arms cleanly.
	cmdKindCancel
	// cmdKindSetRate carries a per-utterance input sample rate (Variant C
	// resample front-stage). The writer stashes it in pendingRate; the next
	// stream-start applies it to the resampler. Driven by the pkg/api/sink
	// adapter (apisink.go) off each utterance's first AudioChunk Format.
	cmdKindSetRate
	// cmdKindPause / cmdKindResume implement the optional PauseController
	// extension (ADR-0008 §2.4). They run on the pinned writer goroutine so
	// snd_pcm_pause / snd_pcm_drop / snd_pcm_prepare remain thread-affine.
	// Pause prefers the hardware clock pause (exact position preserved) and
	// falls back to snd_pcm_drop + resampler reset + needsPrepare for
	// continuation. Resume reverses the hardware pause or clears the soft
	// fallback state. Neither command changes streamOpen, armedRate or the
	// resampler rate on the preserved path.
	cmdKindPause
	cmdKindResume
)

// Shutdown is signalled via the writer's dedicated shutdownCh, not as a
// cmdKind — see writer.shutdownCh / writer.runShutdown. The separate
// channel keeps the shutdown out of the cmd pool (no need to fake a
// writeCmd with nil pcm/done) while still landing the FINAL drain +
// snd_pcm_close on the writer's pinned OS thread (Fix #3 — alsa-lib's
// per-handle thread affinity rule applies to close just as it does to
// writei/wait/drain).

// Drain deadline tuning (serveDrain). Drain now uses the canonical
// snd_pcm_drain primitive, which blocks until the backend buffer empties.
// On the "default" device (a proper plug chain) this works correctly, so
// no residual math / fudge is needed. We only BOUND it so a wedged device
// cannot block Drain forever:
//
//	deadline = utteranceDur*2 + drainDeadlineSlack
//
// where utteranceDur = framesThisUtterance/achRate (the writer's
// per-utterance frame tally / the achieved playout rate). The *2 + slack
// mirrors the JACK sink's drain bound and tolerates downstream buffering.
const drainDeadlineSlack = 2 * time.Second

// writeCmd is one command sent to the writer goroutine. doneCh signals
// completion (nil error on success, wrapped error on failure). Both
// writeCmd and the done chan are pooled via sync.Pool per Sink to
// keep zero allocs on the hot path (DESIGN_PHASE2.md §7).
type writeCmd struct {
	kind cmdKind
	pcm  []byte
	rate int // per-utterance input rate (cmdKindSetRate only).
	done chan error
}

// writer owns the pcmHandle for the Sink's lifetime. Exactly one
// goroutine runs writer.run; it is pinned via runtime.LockOSThread so
// alsa-lib's per-handle thread affinity rule is respected
// (DESIGN_PHASE2.md §6 row 4, PHASE2_AUDIO_NOTES §1.7).
//
// Bootstrap-pin pattern (Fix #3): the snd_pcm_open call ALSO runs on the
// writer's pinned thread, not on the caller's goroutine. start() spawns
// the writer.run goroutine which (1) LockOSThread, (2) runs the
// openFn closure → handle, (3) builds the resampler against the
// AchievedParams, then (4) enters the cmd loop. Open is the writer's
// FIRST step on its pinned thread; close is the writer's LAST step on the
// SAME pinned thread (via cmdKindShutdown). So every libasound call
// across the sink's entire lifetime — open/writei/wait/drain/prepare/
// recover/close — lands on one OS thread.
//
// Lifecycle:
//   - Spawned by Plugin.Open BEFORE backend negotiation; the writer's
//     pinned thread runs the open.
//   - Owner: the Sink instance returned by Plugin.Open.
//   - Stop: Sink.Close sends cmdKindShutdown via shutdownCh → run loop
//     drains+closes the backend handle on the pinned thread → run
//     returns → defer runtime.UnlockOSThread.
//   - Observation point: writer.run's select loop.
type writer struct {
	// openFn runs on the writer's pinned thread as its FIRST step to open
	// the backend PCM handle (Fix #3 bootstrap-pin). Returns the handle on
	// success or an error that surfaces via the start()-side openResult
	// channel. Nil-checked at start.
	openFn func() (pcmHandle, error)

	// resamplerFactory runs on the writer's pinned thread after openFn
	// succeeds. Takes the achieved params (device rate / channels) and
	// returns the front-stage resampler. Nil-safe (a nil factory means
	// "no resampler"; the writer treats resampler==nil as the identity
	// path).
	resamplerFactory func(ach sink.AchievedParams) (alsaResampler, error)

	handle pcmHandle
	logger *slog.Logger

	// resampler is the Variant C front-stage: it converts the engine's
	// per-utterance S16LE input rate to the ALSA device rate BEFORE the FROZEN
	// Phase 2 writei path (serveWrite). Anti-clip headroom is applied to the
	// input BEFORE this stage (see serveWriteResampled) so libsamplerate's
	// float→S16 conversion cannot clamp inter-sample overshoot; the tuned
	// writei/drain math is untouched. On the identity path (input rate ==
	// device rate) it returns the scaled PCM verbatim, so a device-rate engine
	// pays zero cost and the Phase 2 behaviour is preserved bit-for-bit.
	// Touched only by the writer goroutine.
	resampler alsaResampler

	// pendingRate is the input rate (Hz) the NEXT stream should resample FROM
	// (Variant C), set via cmdKindSetRate and consumed once at the next
	// stream-start. 0 = no change pending. armedRate is the rate the resampler
	// is currently armed for. streamArmed flips true on the first real-audio
	// Write of an utterance (which applies pendingRate + reset) and false after
	// serveDrain flushes the resampler tail. All writer-goroutine-local.
	pendingRate int
	armedRate   int
	streamArmed bool

	// cmdCh is the inbound buffer the writer drains. Capacity is
	// kept small (1) because per-Sink there is one upstream caller
	// (the triple worker) at any moment; backpressure on a full
	// chan is the right signal.
	cmdCh chan *writeCmd

	// shutdownCh is the dedicated, unbuffered shutdown signal.
	// Sink.Close sends on it; the writer.run select sees it and
	// runs the close path (drain + handle.close) on its pinned
	// thread before returning. Separate from cmdCh so we don't
	// have to invent a "cmdKindShutdown writeCmd" with a fake
	// pcm/rate; the shutdown carries no payload.
	shutdownCh chan struct{}

	// done is closed by the writer goroutine when it exits. Close
	// blocks on this.
	done chan struct{}

	// closed flips on Sink.Close to bound Write/Drain entry.
	closed atomic.Bool

	// closeOnce guards Close's signalCancel + wait sequence.
	closeOnce sync.Once

	// achRate caches the achieved playout rate. serveDrain converts the
	// per-utterance frame tally into a wall-clock duration via this rate to
	// derive the snd_pcm_drain deadline (utteranceDur*2 + slack).
	achRate int

	// bytesPerFrame caches the per-frame byte count.
	bpf int

	// uttFrames is the per-utterance frame tally: frames written since the
	// last Drain (or stream start). serveDrain reads it to bound the drain
	// deadline, then resets it to 0. Touched ONLY by the writer goroutine
	// (serveWrite increments, serveDrain reads+resets) so it needs no lock —
	// this is NOT the cross-utterance accumulator the old code had.
	uttFrames int64

	// silencePad is a preallocated buffer of zeroed PCM written through the
	// normal writei path immediately BEFORE snd_pcm_drain (serveDrain). On
	// this stack snd_pcm_drain returns success while the device still replays
	// the last ~1-2 buffer-fulls of the ring buffer once more after a short
	// gap (ALSA_ECHO.md: drain-residual replay, ncc 0.729 to the speech tail).
	// Padding the tail with silence means the residual the device re-clocks is
	// SILENCE, not the speech tail, so the echo is masked. Sized 3*BufferFrames
	// frames (derived from the achieved buffer, NOT a hardcoded ms, because the
	// negotiated buffer differs per device) and allocated ONCE at newWriter so
	// serveDrain stays zero-alloc per utterance — see padFrames below.
	//
	// The multiplier was bumped 2×→3× (ALSA_ARTIFACTS.md Artifact 2): the prior
	// 2×BufferFrames pad sat at exactly ~1 downstream buffer while the measured
	// drain-residual ran 1–2 buffers, i.e. at the margin. 3× covers ~1.5
	// downstream buffers; cost is ~+45 ms trailing silence that overlaps the
	// inter-utterance gap and does not affect BEGIN/first-chunk latency.
	silencePad []byte

	// padFrames is len(silencePad)/bpf: the trailing-silence pad length in
	// frames (3 * achieved BufferFrames). serveDrain reports it for the
	// pad-before-drain assertion and the per-utterance frame tally.
	padFrames int

	// headroomMul is the Q15 fixed-point anti-clip multiplier applied to each
	// S16LE sample before snd_pcm_writei (ALSA_ARTIFACTS.md Artifact 1). When
	// headroomBypass is true (headroom_db == 0) the scale loop is skipped
	// entirely and the caller's PCM is written verbatim — zero per-chunk
	// overhead for a 0-headroom config. Set once at newWriter, read-only after;
	// touched only by the writer goroutine.
	headroomMul    int32
	headroomBypass bool

	// scaleScratch is the writer-owned buffer the headroom-scaled PCM is
	// written into before snd_pcm_writei. The caller's AudioChunk.PCM is
	// BORROWED (the engine reuses it after Write returns), so we MUST NOT
	// mutate it in place; we scale into this scratch and write the scratch.
	// Grown on demand to the largest chunk seen and reused thereafter, so the
	// per-chunk scale loop allocates nothing in steady state. Touched only by
	// the writer goroutine (serveWrite). Unused when headroomBypass is true.
	scaleScratch []byte

	// needsPrepare marks that a Drain has just completed, so the NEXT
	// serveWrite begins a new utterance on a PCM that snd_pcm_drain left in
	// SND_PCM_STATE_SETUP. serveDrain sets it; serveWrite consults the
	// backend's state() once at the start of the stream and, only if the PCM
	// is setup-like, calls prepare() to re-arm the reused sink. Touched ONLY
	// by the writer goroutine (no lock). It gates the state() query off the
	// per-chunk hot path: the check happens once per utterance, not per
	// writei.
	needsPrepare bool

	// paused reports whether the active stream is logically paused and
	// hwPaused whether it was paused via the backend's hardware clock pause
	// (snd_pcm_pause) rather than the drop/re-arm fallback. Writer-goroutine
	// local; Pause/Resume/Drain/Cancel/Close all mutate them on the pinned
	// writer goroutine (runShutdown runs there too). While paused, no write
	// or wait is issued by the writer, so paused silence can never be counted
	// as an underrun/xrun.
	paused   bool
	hwPaused bool

	// cmdPool / donePool keep zero allocs on the hot path. Acquired
	// in Sink.Write/Drain, released after the writer signals done.
	cmdPool  sync.Pool
	donePool sync.Pool
}

// newWriter constructs a writer that will open its backend handle on its
// pinned thread (Fix #3 bootstrap-pin). It does NOT spawn the goroutine;
// caller must call start() to spawn + open + initialise.
//
// openFn runs on the writer's pinned thread as its FIRST step and
// returns the libasound (or stub) handle. resamplerFactory runs next on
// the same thread with the achieved params (or is skipped if nil). Both
// must be safe to invoke from a non-Goroutine-default OS thread —
// libsamplerate and libasound's setup paths qualify.
//
// inputRate is the OPEN-time input sample rate (used to initialise
// armedRate so the first cmdKindSetRate is a no-op when matching).
// headroomMul / headroomBypass are the precomputed anti-clip parameters
// (headroomScale, derived from extraConfig.HeadroomDB at Open). When
// headroomBypass is true the writer skips the scale loop entirely.
func newWriter(
	openFn func() (pcmHandle, error),
	resamplerFactory func(ach sink.AchievedParams) (alsaResampler, error),
	inputRate int,
	logger *slog.Logger,
	headroomMul int32,
	headroomBypass bool,
) *writer {
	w := &writer{
		openFn:           openFn,
		resamplerFactory: resamplerFactory,
		armedRate:        inputRate,
		logger:           logger,
		cmdCh:            make(chan *writeCmd, 1),
		shutdownCh:       make(chan struct{}),
		done:             make(chan struct{}),
		headroomMul:      headroomMul,
		headroomBypass:   headroomBypass,
	}
	w.cmdPool.New = func() any { return &writeCmd{} }
	w.donePool.New = func() any { return make(chan error, 1) }
	return w
}

// openResult is the value writer.run reports on the start() ready channel
// after the bootstrap (openFn + resamplerFactory) finishes. ach is the
// achieved params; err is non-nil if either bootstrap step failed.
type openResult struct {
	ach sink.AchievedParams
	err error
}

// start spawns the writer goroutine and runs the open + resampler-init
// sequence ON THAT GOROUTINE's pinned thread (Fix #3). Returns the
// achieved params from the open, or an error if open or resampler-init
// failed (the writer goroutine exits in that case). After start returns
// nil, the writer's handle / resampler / pad / bpf / achRate fields are
// populated and Write/Drain are safe to call.
//
// The bootstrap is the linchpin of Fix #3: it makes snd_pcm_open run on
// the SAME OS thread that will subsequently run snd_pcm_writei /
// snd_pcm_drain / snd_pcm_close. Before Fix #3 the open ran on the
// caller's goroutine (the sink-cache's dispatcher thread), and the close
// ran on whatever goroutine called Sink.Close — both leaking libasound
// across threads, in violation of its per-handle thread affinity rule.
func (w *writer) start() (sink.AchievedParams, error) {
	ready := make(chan openResult, 1)
	// The writer goroutine. Owner: this writer (and thus the Sink).
	// Stop: Sink.Close sends on shutdownCh; run drains/closes the handle
	// on the pinned thread and returns. Observation point: select loop in
	// run (post-bootstrap).
	go w.run(ready)
	r := <-ready
	return r.ach, r.err
}

// run is the writer's main goroutine. It pins to an OS thread, runs the
// bootstrap (openFn + resamplerFactory), reports the open result on
// ready, then enters the cmd select loop until shutdownCh fires.
//
// Failure path: if openFn fails, ready receives the error and the
// goroutine returns immediately (no handle to close); w.done is closed
// via defer so stop() doesn't block. If resamplerFactory fails after a
// successful open, we drain+close the handle on this pinned thread
// (drain helps flush any state libasound's open path may have queued)
// then return the error on ready.
func (w *writer) run(ready chan<- openResult) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(w.done)

	// Bootstrap: open + resampler-init on the pinned thread.
	handle, err := w.openFn()
	if err != nil {
		ready <- openResult{err: err}
		return
	}
	ach := handle.achieved()
	var r alsaResampler
	if w.resamplerFactory != nil {
		r, err = w.resamplerFactory(ach)
		if err != nil {
			// Resampler init failed AFTER a successful open. Close the
			// handle on this same pinned thread so the kernel substream
			// is released cleanly (Fix #1 drain-before-close kicks in
			// inside handle.close).
			_ = handle.close()
			ready <- openResult{err: err}
			return
		}
	}

	// Populate the post-bootstrap fields. The cmd loop reads these without
	// a lock because (a) it has not started yet, so no other goroutine
	// observes them mid-write, and (b) the start()-side <-ready
	// synchronises-with this assignment via the channel send below.
	bpf := bytesPerFrame(ach.Channels)
	// Preallocate the trailing-silence pad ONCE: 3 * achieved BufferFrames
	// of zeroed PCM at the written geometry. Self-tuning per device because
	// the echo length scales with the negotiated buffer (ALSA_ECHO.md §5,
	// ALSA_ARTIFACTS.md Artifact 2); a hardcoded ms would be wrong on devices
	// with a different buffer. A fresh []byte from make is already zero-filled
	// — these are the silent frames. Reusing this buffer keeps serveDrain
	// zero-alloc per utterance.
	padFrames := 3 * ach.BufferFrames
	if padFrames < 0 {
		padFrames = 0
	}
	w.handle = handle
	w.resampler = r
	w.achRate = ach.SampleRate
	w.bpf = bpf
	w.padFrames = padFrames
	w.silencePad = make([]byte, padFrames*bpf)

	ready <- openResult{ach: ach}

	// Cmd loop. shutdownCh wins over a pending cmd: if both are ready,
	// Go's select is unbiased, but we re-check shutdownCh inside the cmd
	// branch via the closed-flag short-circuit. The shutdown path performs
	// the FINAL drain + close on this same pinned thread.
	for {
		select {
		case <-w.shutdownCh:
			w.runShutdown()
			return
		case cmd, ok := <-w.cmdCh:
			if !ok {
				// Legacy graceful-shutdown path: cmdCh was closed without
				// going through shutdownCh. Still run the shutdown path so
				// the handle is closed on this pinned thread (Fix #3).
				w.runShutdown()
				return
			}
			if w.closed.Load() {
				cmd.done <- ErrSinkClosed
				continue
			}
			w.serveCmd(cmd)
		}
	}
}

// serveCmd executes one writer command. A panic inside the backend or the
// resampler is contained here: the submitter gets ErrWriterPanic (the
// dispatcher treats a sink error as "reopen the device") and the writer
// goroutine, and with it the daemon, survives.
func (w *writer) serveCmd(cmd *writeCmd) {
	defer safego.Recover(w.logger, "alsa.writer", func(v any) {
		select {
		case cmd.done <- fmt.Errorf("%w: %v", ErrWriterPanic, v):
		default: // the command already completed; nothing is waiting
		}
	})
	switch cmd.kind {
	case cmdKindCancel:
		cmd.done <- w.serveCancel()
	case cmdKindWrite:
		cmd.done <- w.serveWriteResampled(cmd.pcm)
	case cmdKindDrain:
		cmd.done <- w.serveDrain(cmd.done)
	case cmdKindSetRate:
		cmd.done <- w.serveSetRate(cmd.rate)
	case cmdKindPause:
		cmd.done <- w.servePause()
	case cmdKindResume:
		cmd.done <- w.serveResume()
	default:
		cmd.done <- fmt.Errorf("alsa: unknown cmdKind %d", cmd.kind)
	}
}

// runShutdown is the writer's final, on-pinned-thread teardown step
// (Fix #3 cmdKindShutdown handler). It closes the resampler (pure-Go
// allocator release) and the backend handle (which itself runs
// snd_pcm_drain before snd_pcm_close per Fix #1). Any error from
// handle.close is logged but not surfaced — stop() has no way to
// propagate it once it has returned, and a wedged drain must not block
// the close. Idempotent in practice because the closeOnce guard on the
// pcmHandle's own close() protects against double-close.
func (w *writer) runShutdown() {
	// Clear a paused stream before teardown: best-effort hardware resume so
	// the backend close's bounded drain is not waiting on a frozen device,
	// then clear the logical flags. Runs on the pinned writer thread.
	if w.paused {
		if w.hwPaused && w.handle != nil {
			_ = w.handle.resume()
		}
		w.paused = false
		w.hwPaused = false
	}
	if w.resampler != nil {
		w.resampler.close()
	}
	if w.handle != nil {
		if err := w.handle.close(); err != nil {
			w.logger.Warn("alsa: backend close on shutdown failed", "err", err)
		}
	}
}

// serveWriteResampled is the Variant C FRONT-STAGE entry for a real-audio
// Write. It (1) arms the per-utterance input rate on the resampler at stream
// start, (2) applies the anti-clip headroom to the engine's S16LE input,
// (3) resamples to the device rate, then hands the device-rate PCM to the
// UNCHANGED Phase 2 path serveWrite.
//
// Headroom MUST precede the resampler: libsamplerate computes in float but
// converts back with src_float_to_short_array, which clamps at ±full scale.
// A hot input (e.g. piper's rail-level peaks) can overshoot 0 dBFS between
// samples; clamping that overshoot into a flat top and only then attenuating
// cannot undo the distortion. Attenuating first leaves 3 dB of headroom for
// the inter-sample peaks. On the identity path (and with no resampler) the
// resampler returns the already-scaled slice verbatim, so the output is
// byte-identical to the old post-resample scale.
//
// Everything downstream of the resample call — the snd_pcm_wait/-EAGAIN
// loop, xrun recovery, prepare-on-reuse, the per-utterance frame tally — is
// byte-identical to Phase 2.
func (w *writer) serveWriteResampled(pcm []byte) error {
	if !w.streamArmed {
		// Stream start: apply the per-utterance input rate (if changed) and
		// reset the resampler's filter history + EOF latch BEFORE the first
		// process() of the new utterance. setInputRate implies reset(); a
		// same-rate utterance gets an explicit reset() so a reused resampler
		// never carries a prior utterance's EOF latch (the multi-utterance cut
		// class). This runs ONCE per utterance, off the per-chunk hot path.
		if w.resampler != nil {
			if w.pendingRate > 0 && w.pendingRate != w.armedRate {
				w.resampler.setInputRate(w.pendingRate)
				w.armedRate = w.pendingRate
			} else {
				w.resampler.reset()
			}
		}
		// S6 release-blocker fix 2026-06-09: drain any stale cancel signal
		// from a previous utterance's submit-ctx-fire so it cannot poison
		// THIS utterance's first waitWritable call. Without this drain the
		// 30 ms ALSA buffer fills after ~2 chunks at 22050 Hz mono S16LE,
		// the second chunk's writei hits EAGAIN → waitWritable → stale
		// cancel observed → (false, nil) → serveWrite returns
		// context.Canceled → dispatcher emits 703 CANCEL after the freshly
		// emitted 701 BEGIN, producing zero PCM. See pcmHandle.clearCancel
		// in backend.go for the contract.
		w.handle.clearCancel()
		w.pendingRate = 0
		w.streamArmed = true
	}
	// Apply anti-clip headroom BEFORE the resampler's float→S16 clamp (see
	// the method comment). With a nil or identity resampler this is the same
	// bytes the old post-resample scale produced.
	dev := w.applyHeadroom(pcm)
	if w.resampler != nil {
		out, err := w.resampler.process(dev, false)
		if err != nil {
			return err
		}
		dev = out
	}
	return w.serveWrite(dev)
}

// servePause implements the PauseController.Pause command on the pinned writer
// goroutine (ADR-0008 §2.4).
//
// Idempotent and safe for direct callers: already paused or no armed stream is
// a no-op nil. Otherwise it tries the hardware clock pause first (exact buffer
// position and resampler state preserved). If the backend/driver cannot pause,
// it falls back to snd_pcm_drop (prompt silence, discards the queued hardware
// buffer), resets the front-stage resampler, records needsPrepare so the next
// Write after resume re-prepares, and keeps streamArmed/armedRate/uttFrames
// intact for a clean continuation of the same utterance. If drop also fails,
// the stream is left unpaused and the device error is returned.
func (w *writer) servePause() error {
	if w.paused || !w.streamArmed {
		return nil
	}
	if err := w.handle.pause(); err == nil {
		w.paused = true
		w.hwPaused = true
		w.handle.clearCancel()
		return nil
	} else {
		// Hardware/driver pause unsupported or failed: fall back to drop.
		if derr := w.handle.drop(); derr != nil {
			return fmt.Errorf("alsa: pause failed (%v) and drop fallback failed: %w", err, derr)
		}
		if w.resampler != nil {
			w.resampler.reset()
		}
		w.needsPrepare = true
		w.paused = true
		w.hwPaused = false
		w.handle.clearCancel()
		return nil
	}
}

// serveResume implements the PauseController.Resume command on the pinned
// writer goroutine. Idempotent; a no-op when not paused. A hardware-paused
// stream resumes via snd_pcm_pause(0) with its retained audio/resampler state
// untouched; a soft-fallback-paused stream simply clears paused (the next
// Write's needsPrepare path re-prepares the PCM). If the hardware resume fails,
// the drop/re-arm fallback is applied; if that drop also fails the stream
// stays logically paused and the error is returned.
func (w *writer) serveResume() error {
	if !w.paused {
		return nil
	}
	if !w.hwPaused {
		w.paused = false
		w.handle.clearCancel()
		return nil
	}
	if err := w.handle.resume(); err == nil {
		w.paused = false
		w.hwPaused = false
		w.handle.clearCancel()
		return nil
	} else {
		if derr := w.handle.drop(); derr != nil {
			return fmt.Errorf("alsa: resume failed (%v) and drop fallback failed: %w", err, derr)
		}
		if w.resampler != nil {
			w.resampler.reset()
		}
		w.needsPrepare = true
		w.paused = false
		w.hwPaused = false
		w.handle.clearCancel()
		return nil
	}
}

// resumeStream is the shared wake-up used by terminal operations (Drain).
// It resumes a hardware-paused stream (falling back to drop/re-arm on error)
// or clears a soft fallback pause. On failure the writer remains paused.
func (w *writer) resumeStream() error {
	return w.serveResume()
}

// serveSetRate stashes the per-utterance input rate (Variant C) for the next
// stream-start to apply to the resampler. Runs on the writer goroutine so
// pendingRate needs no lock. A non-positive rate is recorded as 0 (no change).
// Never errors.
func (w *writer) serveSetRate(rate int) error {
	if rate > 0 {
		w.pendingRate = rate
	}
	return nil
}

// applyHeadroom returns the PCM to feed the resampler/writei loop: either the
// caller's borrowed chunk verbatim (when headroomBypass is set) or a
// headroom-attenuated copy in the writer-owned scratch buffer (Artifact 1).
// serveWriteResampled calls it BEFORE the resampler so the resampler's
// float→S16 conversion cannot clamp inter-sample overshoot; on the identity
// path (and with no resampler) the downstream result is byte-identical to the
// old post-resample scale.
//
// The caller's AudioChunk.PCM is BORROWED — the engine reuses it after Write
// returns — so we MUST NOT scale in place. We scale into scaleScratch, growing
// it once to the largest chunk seen (steady state: no growth → zero alloc per
// chunk), and return a sub-slice of the scratch. Called only by the writer
// goroutine, so scaleScratch needs no lock. The trailing-silence pad does NOT
// route through here (writePad calls serveWrite on w.silencePad directly):
// scaling all-zero silence is a no-op, and bypassing it keeps the scratch
// sized to real chunks rather than the larger pad.
func (w *writer) applyHeadroom(pcm []byte) []byte {
	if w.headroomBypass || len(pcm) == 0 {
		return pcm
	}
	if cap(w.scaleScratch) < len(pcm) {
		// Grow once to the largest chunk observed. Engine chunk sizes are
		// stable per stream, so this fires at most a handful of times early
		// and never in steady state → the per-chunk path stays zero-alloc.
		w.scaleScratch = make([]byte, len(pcm))
	}
	dst := w.scaleScratch[:len(pcm)]
	scaleS16LE(dst, pcm, w.headroomMul)
	return dst
}

// serveWrite is the writei loop with -EAGAIN waitWritable handling and
// XRUN recovery per DESIGN_PHASE2.md §3.3 / §3.5. Returns nil on
// completion, ctx.Err if the writer was signalled to cancel, or a
// wrapped backend error. pcm is the device-rate PCM to write: the caller's
// chunk (headroom bypassed), the headroom-scaled scratch (see applyHeadroom),
// or the resampler's output scratch; either way it is consumed synchronously
// and never retained past return.
func (w *writer) serveWrite(pcm []byte) error {
	if w.bpf == 0 {
		return errors.New("alsa: zero bytes per frame; sink misconfigured")
	}
	if len(pcm)%w.bpf != 0 {
		return fmt.Errorf("alsa: pcm length %d not aligned to %d-byte frames", len(pcm), w.bpf)
	}
	totalFrames := len(pcm) / w.bpf
	off := 0
	frames := totalFrames

	// Re-arm a REUSED sink. The dispatcher caches one sink per
	// (output_module, PCMFormat) and runs sequential Write+Drain cycles on
	// it. snd_pcm_drain leaves the PCM in SND_PCM_STATE_SETUP, which rejects
	// the next utterance's first snd_pcm_writei (the multi-utterance hang:
	// utterance 1 plays, utterance 2+ never get END). After a Drain we mark
	// needsPrepare; at the start of the next stream we consult the backend's
	// state() and, only if it is setup-like, snd_pcm_prepare it back to a
	// writable state. The state() check makes this idempotent — a PCM that
	// is still RUNNING/PREPARED is left untouched — and the needsPrepare gate
	// keeps the query off the per-chunk hot path (once per utterance, not per
	// writei). XRUN mid-utterance is still handled by recover() below.
	if w.needsPrepare {
		w.needsPrepare = false
		if w.handle.state() == pcmStateSetupLike {
			if perr := w.handle.prepare(); perr != nil {
				return fmt.Errorf("alsa: re-prepare reused sink: %w", perr)
			}
		}
	}

	for frames > 0 {
		n, werr := w.handle.writeFrames(pcm[off:], frames)
		switch cls := classifyWriteResult(werr); {
		case cls == nil:
			off += n * w.bpf
			frames -= n
			w.uttFrames += int64(n)
		case errors.Is(cls, errAgain):
			writable, perr := w.handle.waitWritable()
			if perr != nil {
				return fmt.Errorf("alsa: poll: %w", perr)
			}
			if !writable {
				return context.Canceled
			}
		case errors.Is(cls, errRecovered):
			// recover() succeeded internally to the backend; just
			// retry the writei.
		case errors.Is(cls, ErrSinkClosed):
			return ErrSinkClosed
		default:
			// Unknown error class. Try recover; if it succeeds
			// (errRecovered or nil), retry the writei. Otherwise
			// surface the recovery error.
			rerr := w.handle.recover(werr)
			if rerr == nil || errors.Is(rerr, errRecovered) {
				continue
			}
			return rerr
		}
	}
	return nil
}

// serveDrain pads the stream tail with silence, then blocks until the
// backend buffer empties via the canonical snd_pcm_drain primitive
// (handle.drain).
//
// Trailing-silence pad (ALSA_ECHO.md §3): on this stack snd_pcm_drain
// returns SUCCESS but the device then replays the last ~1-2 buffer-fulls
// of the ring buffer one more time after a short silent gap — a delayed
// COPY of the speech tail (objective ncc 0.729), not reverb. The fix is to
// write a pad of zeroed PCM through the SAME writei path the real audio uses
// (writePad → serveWrite's -EAGAIN/snd_pcm_wait-backed loop) BEFORE draining,
// so the residual the device re-clocks is silence rather than the speech
// tail. The pad is 3*BufferFrames frames (preallocated at newWriter, see
// silencePad) and self-tuning per device. The pad write is ctx-cancellable:
// it routes through serveWrite, whose waitWritable returns false → context
// .Canceled when Sink.Drain's submit fires signalCancel, so a cancelled Drain
// returns promptly without writing the full pad.
//
// The drain is BOUNDED so a wedged device cannot block forever:
//
//	deadline = utteranceDur*2 + drainDeadlineSlack
//
// where utteranceDur = uttFrames/achRate (the pad frames are included in
// uttFrames at deadline time, so the bound covers draining them too).
// handle.drain blocks until empty or the deadline elapses; on timeout it
// drops the buffer best-effort and returns errDrainTimeout, which we surface.
// The cancel flag (set by Sink.Drain's submit on ctx cancel) also aborts the
// wait early, in which case handle.drain returns context.Canceled.
//
// After draining, the per-utterance frame tally is reset so the next
// utterance's deadline is computed fresh.
//
// done is unused: Drain's ctx is delivered via signalCancel from
// Sink.Drain (submit), observed inside the pad write and handle.drain's
// bounded wait.
func (w *writer) serveDrain(_ chan error) error {
	// Drain must work while paused: resume the output path first so the
	// backend is not frozen under the resampler-tail / silence-pad /
	// snd_pcm_drain sequence (ADR-0008 §2.4). A failure here aborts the
	// stream and is surfaced as a device error.
	if w.paused {
		if err := w.resumeStream(); err != nil {
			w.abortStream()
			return fmt.Errorf("alsa: drain resume: %w", err)
		}
	}
	// Variant C front-stage flush (runs BEFORE the Phase 2 drain path, which is
	// then unchanged): flush libsamplerate's internal filter tail (~10-20
	// samples) into the writei path so the last few ms of the utterance are
	// played, not dropped. This mirrors the JACK sink's serveDrain tail-flush.
	// It routes through the SAME serveWrite path (so it gets the snd_pcm_wait
	// loop + the uttFrames tally), then we clear streamArmed so the next
	// utterance re-arms the resampler. The input chunks were already scaled by
	// applyHeadroom BEFORE the resampler, so the flushed tail is already at the
	// attenuated level — scaling it again here would double-attenuate it. On
	// the identity path the resampler returns nothing to flush. A flush error
	// MUST be surfaced (wrapped as ErrSRCProcessFailed) after dropping/clearing
	// the stream state, not silently discard the tail and report success.
	if w.streamArmed && w.resampler != nil {
		tail, ferr := w.resampler.process(nil, true)
		if ferr != nil {
			w.abortStream()
			if errors.Is(ferr, ErrSRCProcessFailed) {
				return fmt.Errorf("alsa: drain resampler flush: %w", ferr)
			}
			return fmt.Errorf("%w: drain resampler flush: %w", ErrSRCProcessFailed, ferr)
		}
		if len(tail) > 0 {
			if werr := w.serveWrite(tail); werr != nil {
				w.abortStream()
				return werr
			}
		}
	}
	w.streamArmed = false

	// Write the trailing-silence pad BEFORE drain so the device's
	// drain-residual replay re-clocks silence, not the speech tail. The pad
	// frames are tallied into uttFrames by serveWrite, so the deadline
	// computed below covers draining them. A cancelled pad write returns
	// context.Canceled promptly; surface it without draining.
	if err := w.writePad(); err != nil {
		// A cancelled or failed pad write must discard any PCM already in the
		// hardware buffer on THIS writer thread (snd_pcm_drop). Mere
		// needsPrepare=true is not enough: a later Sink.Cancel hits
		// serveCancel's !streamArmed idle path and would skip the drop, so the
		// cancelled utterance would keep playing under the next one.
		w.abortStream()
		return err
	}

	deadline := w.drainDeadline()
	w.uttFrames = 0 // reset the per-utterance tally for the next utterance
	// snd_pcm_drain leaves the PCM in SND_PCM_STATE_SETUP regardless of
	// whether it drained cleanly, timed out (drop), or was cancelled (drop).
	// Mark the reused sink so the next serveWrite re-prepares before its
	// first writei. (Set before the drain call so an early error path still
	// leaves the flag armed for any subsequent reuse.)
	w.needsPrepare = true

	if err := w.handle.drain(deadline); err != nil {
		// Drop any residual not already dropped by the backend's timeout/cancel
		// branch, reset per-utterance stream state, and clear any stale cancel
		// signal (S6) so the next utterance's first waitWritable is not
		// poisoned. errDrainTimeout / context.Canceled are surfaced as-is so
		// the caller can distinguish a bounded drop from a clean drain.
		w.abortStream()
		return err
	}
	// S6 release-blocker fix 2026-06-09: drain any stale cancel signal so
	// it cannot poison the next utterance's first waitWritable. Drain is
	// the canonical "we're done with this utterance" boundary — the
	// writer's signalCancel queue must be empty across it. See
	// pcmHandle.clearCancel for the wedge this prevents.
	w.handle.clearCancel()
	return nil
}

// abortStream discards any PCM buffered in the device and resets the writer's
// per-utterance stream state: drop (on the writer's pinned thread), resampler
// reset, re-arm flags (needsPrepare so the next utterance snd_pcm_prepare's),
// and a stale-cancel drain. Used by serveDrain on flush/pad/drain errors and
// cancellation. Keeping the drop here (rather than only in serveCancel) is
// required because serveDrain already cleared streamArmed before writePad, so
// a follow-up Sink.Cancel would otherwise take serveCancel's idle path and
// leave the cancelled utterance's residual playing. Runs only on the writer
// goroutine, preserving alsa-lib's per-handle thread affinity.
func (w *writer) abortStream() {
	if w.handle != nil {
		// Best-effort unpause before dropping so a failed resume cannot leave
		// the backend frozen under teardown. The drop below still runs.
		if w.paused && w.hwPaused {
			_ = w.handle.resume()
		}
		if derr := w.handle.drop(); derr != nil {
			if w.logger != nil {
				w.logger.Debug("alsa: abortStream drop", "err", derr)
			}
		}
		w.handle.clearCancel()
	}
	if w.resampler != nil {
		w.resampler.reset()
	}
	w.streamArmed = false
	w.pendingRate = 0
	w.uttFrames = 0
	w.needsPrepare = true
	w.paused = false
	w.hwPaused = false
}

// serveCancel implements the writer-side teardown for sink.Plugin.Cancel
// (BUG 1 fix, 2026-06-04). See cmdKindCancel for the full ordering
// rationale. Idempotent — Cancel on an idle writer (no Write since last
// Drain/Cancel) is a no-op apart from a best-effort drop.
//
// The drop reuses the same prepare-on-reuse machinery the post-Drain
// path exercises (state() sees SETUP → prepare() before first writei),
// so the next utterance is guaranteed a clean writable PCM.
func (w *writer) serveCancel() error {
	// Cancel always clears a paused state (best-effort hardware resume first
	// so the PCM is not left frozen, then the existing drop teardown below).
	if w.paused {
		if w.hwPaused {
			_ = w.handle.resume()
		}
		w.paused = false
		w.hwPaused = false
	}
	// Idle: nothing to discard but still no-op cheaply.
	if !w.streamArmed {
		// Even on the idle path, drain any stale cancel signal — the prior
		// Sink.Write's submit-ctx-fire that triggered this Cancel may have
		// landed a signalCancel that THIS goroutine never consumed (writei
		// returned nil before reaching waitWritable). See
		// pcmHandle.clearCancel for the S6 wedge it prevents.
		w.handle.clearCancel()
		return nil
	}
	// 1. Discard hardware-buffered PCM. Best-effort: log a drop error
	//    but proceed with the rest of the teardown — the next prepare
	//    will recover any state oddity.
	if err := w.handle.drop(); err != nil {
		w.logger.Debug("alsa: serveCancel drop", "err", err)
	}
	// 2. Mark the PCM needing re-prepare so the next utterance's first
	//    writei goes through snd_pcm_prepare.
	w.needsPrepare = true
	// 3. Reset the resampler so the next utterance starts with fresh
	//    filter history (no carry-over EOF / mid-stream state).
	if w.resampler != nil {
		w.resampler.reset()
	}
	// 4. Clear stream flags so the next serveWrite takes the !streamArmed
	//    branch and re-arms cleanly.
	w.streamArmed = false
	w.pendingRate = 0
	w.uttFrames = 0
	// 5. S6 release-blocker fix 2026-06-09: drain any stale cancel signal
	//    so it cannot poison the next utterance's first waitWritable. The
	//    Sink.Cancel path is the canonical "we're done with this utterance"
	//    boundary — the writer's signalCancel queue must be empty across it.
	w.handle.clearCancel()
	return nil
}

// writePad writes the preallocated trailing-silence pad through the normal
// serveWrite writei loop (same -EAGAIN/snd_pcm_wait handling, same
// ctx-cancellability via signalCancel → waitWritable false → context.Canceled).
// It is a no-op when there is no pad (e.g. a degenerate zero-buffer device).
// The pad buffer is reused (never reallocated), so this stays zero-alloc.
func (w *writer) writePad() error {
	if w.padFrames <= 0 || len(w.silencePad) == 0 {
		return nil
	}
	return w.serveWrite(w.silencePad)
}

// drainDeadline derives the snd_pcm_drain bound from the per-utterance
// frame tally: utteranceDur*2 + drainDeadlineSlack, where
// utteranceDur = uttFrames/achRate. The doubling + slack tolerates
// downstream (aloop/jackd) buffering and mirrors the JACK sink's bound.
// A zero/empty utterance still yields drainDeadlineSlack so an immediate
// Drain has a sane non-zero bound.
func (w *writer) drainDeadline() time.Duration {
	rate := w.achRate
	if rate <= 0 {
		rate = 22050
	}
	uttDur := time.Duration(w.uttFrames * int64(time.Second) / int64(rate))
	if uttDur < 0 {
		uttDur = 0
	}
	return uttDur*2 + drainDeadlineSlack
}

// submit hands cmd to the writer and waits for completion, observing
// ctx. On ctx cancel it signals the writer via the eventfd so a
// blocking poll inside writeFrames unblocks. Returns ctx.Err in that
// path; the writer's done value is drained on the next iteration to
// keep the pool clean.
func (w *writer) submit(ctx context.Context, cmd *writeCmd) error {
	if w.closed.Load() {
		return ErrSinkClosed
	}
	select {
	case w.cmdCh <- cmd:
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
		return ErrSinkClosed
	}

	select {
	case err := <-cmd.done:
		return err
	case <-ctx.Done():
		// Wake the writer out of any blocking poll so the in-flight
		// command terminates promptly. Then wait for the writer to
		// surface its (probably ctx-shaped) error so we don't leak
		// the done chan back into the pool prematurely.
		w.handle.signalCancel()
		select {
		case <-cmd.done:
		case <-w.done:
		}
		return ctx.Err()
	case <-w.done:
		return ErrSinkClosed
	}
}

// acquireCmd / releaseCmd manage pool churn for the hot path.
func (w *writer) acquireCmd() *writeCmd {
	cmd := w.cmdPool.Get().(*writeCmd)
	done := w.donePool.Get().(chan error)
	// Drain stale value (paranoia: a previous abort path could have
	// left a value behind).
	select {
	case <-done:
	default:
	}
	cmd.done = done
	return cmd
}

func (w *writer) releaseCmd(cmd *writeCmd) {
	done := cmd.done
	cmd.kind = 0
	cmd.pcm = nil
	cmd.rate = 0
	cmd.done = nil
	w.donePool.Put(done)
	w.cmdPool.Put(cmd)
}

// stop transitions the writer to closed state: bounds new submits via
// closed=true, signals the backend's cancel channel to wake any
// in-flight write/drain, then sends on shutdownCh so the writer
// goroutine runs the FINAL drain + handle.close on its PINNED thread
// (Fix #3) before exiting. Idempotent via closeOnce.
//
// We must NOT call w.handle.close() from this caller goroutine — that
// is the exact thread-leak Fix #3 is patching. The close runs inside
// runShutdown on the writer's locked OS thread; any error there is
// logged. stop() returns nil because there is no longer a meaningful
// caller-side error to surface (the writer may have closed cleanly,
// errored its drain, etc — all observable via logs, not the Close
// return).
func (w *writer) stop() error {
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		// Wake any blocking waitWritable / drain so the writer drops back
		// into its select and observes shutdownCh promptly.
		if w.handle != nil {
			w.handle.signalCancel()
		}
		// Signal shutdown. shutdownCh is unbuffered, but the writer
		// goroutine always has its select active (or is about to enter
		// it), so this send unblocks within one iteration. If the writer
		// goroutine has already exited (e.g. open failed during
		// bootstrap), w.done is closed and we observe it first via the
		// select below.
		select {
		case w.shutdownCh <- struct{}{}:
		case <-w.done:
		}
		<-w.done
	})
	return nil
}
