package jack2

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/safego"
)

// cmdKind enumerates the command types the writer goroutine handles.
type cmdKind uint8

const (
	cmdKindWrite cmdKind = iota + 1
	cmdKindDrain
	// cmdKindCancel implements pkg/api/sink.Plugin.Cancel for the JACK
	// backend: it tears down the in-flight utterance and BLOCKS only as
	// long as it takes the RT thread to discard the residual (Drain still
	// owns the wait-until-fully-played semantics; Cancel's wait is just
	// the RT-discard handshake, bounded by ~2 JACK periods). The teardown
	// order under the JACK_RT_BUG.md invariants:
	//
	//   1. handle.setActive(false) — release-store. The next RT process
	//      callback wake observes active==0 (acquire-load) and silences
	//      both ports, AND advances the ring read pointer past every
	//      residual byte (SPSC-legal sole-reader read-advance). So the
	//      ring drains by the consumer, never reset from the writer
	//      thread — JACK_RT_BUG.md invariants preserved.
	//   2. Wait (poll handle.readSpace()) until the RT thread actually
	//      observed active==0 and discarded — see the rate-static hrip
	//      fix in serveCancel for why this is required. Bounded by ~2
	//      JACK periods (cancelDiscardDeadline) so a wedged jackd cannot
	//      hang us.
	//   3. resampler.reset() — writer-thread-local, no SPSC concern. The
	//      next stream starts with fresh filter history.
	//   4. streaming = false, pendingRate = 0, utterFrames = 0 — the
	//      next serveWrite will take the !streaming branch and re-arm
	//      (setActive(true), prefill silence, fresh tally).
	//
	// No ring reset here. The barrier wait in step 2 is the SPSC-legal
	// handshake that prevents the writer goroutine from beating the RT
	// callback to the next setActive(true) — without it, the RT thread
	// could miss the active==0 epoch entirely, never discard the
	// residual, and play the cancelled utterance's tail on top of the
	// next utterance's pre-fill silence (the speech-like rate-static
	// "hrip" symptom).
	cmdKindCancel
	// cmdKindSetRate carries a per-utterance input sample rate (Variant C).
	// The writer goroutine stashes it in pendingRate; the next serveWrite's
	// stream-start branch retunes the SRC ratio + re-arms. It is driven by the
	// sink adapter (which reads the rate off each utterance's first AudioChunk
	// Format under the pkg/api/sink contract), NOT exposed on the public sink
	// interface. See serveSetRate.
	cmdKindSetRate
	// cmdKindPause / cmdKindResume implement the optional PauseController
	// extension (ADR-0008 §2.4). Pause flips the RT callback's paused atomic;
	// the callback freezes the ring read pointer (zero ports, no underrun)
	// without any resampler/streaming/prefill/utterFrames reset. Resume clears
	// the atomic and playback continues sample-exact from the same pointer.
	cmdKindPause
	cmdKindResume
)

// Drain bounded-deadline tuning (serveDrain.drainDeadline). The
// ringbuffer-empty barrier waits until jack_ringbuffer_read_space()
// reaches 0 (the RT thread consumed every byte of THIS utterance). The
// deadline is the safety bound that releases a WEDGED jackd instead of
// hanging forever: it is the per-utterance playout time (utteranceDur)
// scaled by drainDeadlineSlack plus an additive drainDeadlineFloor. The
// owner's algorithm specifies utteranceDur*2 + 2s; we keep that shape
// (slack 2x, floor 2s). These are loose safety bounds — NOT a latency
// budget — so a 10 s phrase gets ~22 s before errDrainTimeout fires.
const (
	drainDeadlineSlack = 2.0
	drainDeadlineFloor = 2 * time.Second
)

// drainPollInterval is how often serveDrain polls jack_ringbuffer_read_space
// and ctx.Done while waiting for the RT thread to empty the ring. The owner's
// algorithm specifies 5 ms: tight enough that ctx cancel propagates within
// ~10 ms (the test bound) and the barrier releases within one tick of the
// ring going empty, loose enough not to spin the writer goroutine.
const drainPollInterval = 5 * time.Millisecond

// writeCmd is one command sent to the writer goroutine. ctx is captured
// so the writer can observe per-call cancellation during the ringbuffer
// backpressure loop and the Drain wait loop. done signals completion.
type writeCmd struct {
	kind cmdKind
	ctx  context.Context
	pcm  []byte // S16LE mono engine PCM (for write); nil for drain.
	rate int    // per-utterance input rate (cmdKindSetRate only).
	done chan error
}

// writer owns the jackHandle for the Sink's lifetime. Exactly one
// goroutine runs writer.run; the JACK RT thread (process callback) is
// a separate OS thread owned by jackd and is NOT a Go goroutine.
//
// Lifecycle (DESIGN_PHASE2.md §6 row 5):
//   - Spawned by Plugin.Open after backend negotiation succeeds.
//   - Owner: the jack2Sink instance returned by Plugin.Open.
//   - Stop: Sink.Close closes shutdownCh → run exits (pending commands
//     receive ErrSinkClosed) → handle.close releases ringbuffer + ports +
//     client → run returns → done is closed.
//   - Observation point: writer.run's select loop.
//
// The writer is NOT runtime.LockOSThread-pinned: it does not touch
// libjack from anywhere that requires thread affinity (the RT callback
// runs on jackd's own SCHED_FIFO thread, not ours; libsamplerate's
// SRC_STATE is bound to its calling thread by convention but lives
// for the writer goroutine's life so a stable Go scheduling is fine).
type writer struct {
	handle    jackHandle
	resampler resampler
	logger    *slog.Logger
	// engineRate is the open-time/default input rate the resampler's initial
	// ratio was built from. Under Variant C the actual input rate is
	// per-utterance: serveWrite's stream-start branch applies pendingRate via
	// resampler.setInputRate before the first process() of each new stream.
	engineRate int
	achRate    int
	periodNs   int64
	bytesS16   int // bytes per S16LE mono input frame = 2

	// pendingRate is the input sample rate (Hz) the NEXT stream should
	// resample FROM (Variant C). It is set by setNextInputRate (called by the
	// sink adapter when a new utterance's first chunk carries a rate that
	// differs from the rate the resampler is currently armed for) and consumed
	// once in serveWrite's !streaming re-arm branch, which calls
	// resampler.setInputRate(pendingRate) before the first process(). 0 means
	// "no change pending" — the resampler keeps its current ratio. Touched
	// only by the writer goroutine (set via a cmd; see cmdKindSetRate) so it
	// needs no lock.
	pendingRate int

	// bytesIn is the cumulative count of stereo bytes pushed to the JACK
	// ringbuffer by pushToRing since the writer was opened. Diagnostic
	// (BUG 2 wedge localisation, 2026-06-05): when the writer keeps
	// pushing but RT-side audio goes silent, bytesIn grows while
	// handle.readSpace() stays at the same level — confirming the wedge
	// is in the RT consumer (active-gate stuck at 0) rather than upstream.
	// Atomic so Snapshot can read it from another goroutine without a race.
	bytesIn atomic.Uint64

	// nanScrubbed counts how many samples the per-write STEP S clamp
	// replaced (NaN, ±Inf, out-of-[-1,+1]) since the writer was opened.
	// Read via NanScrubbed() for tests + the cancel-storm probe; the
	// real metric for the BUG 1 investigation is the per-utterance
	// delta, which the test harness computes by sampling before/after
	// each utterance. Atomic so Snapshot/NanScrubbed can read it safely.
	nanScrubbed atomic.Uint64

	// curRate is the input rate the resampler is currently armed for, tracked
	// so a redundant same-rate utterance does not force a setInputRate (which
	// would still reset the resampler — harmless, but the re-arm branch's own
	// reset() already covers the per-utterance src_reset). Initialised to
	// engineRate. Writer-goroutine-local.
	curRate int

	// monoIn / monoOut / stereoOut are scratch buffers preallocated
	// at Open and reused across every write command. Sized to the
	// configured MaxChunkFrames. Single-writer means no sync needed.
	monoIn    []int16
	monoOut   []float32
	stereoOut []byte // interleaved stereo float32 (8 bytes/frame)

	// paused is the writer-goroutine-local mirror of the RT paused gate.
	// Set by servePause, cleared by serveResume/serveDrain/serveCancel/stop.
	// It never resets the resampler or stream state.
	paused bool

	// streaming tracks whether a stream is currently in flight. It
	// flips true on the first Write after idle (which triggers the
	// one-period silence pre-fill + setActive(true)) and false after a
	// Drain completes (which calls setActive(false)). Atomic because
	// Snapshot reads it from another goroutine; only the writer mutates.
	streaming atomic.Bool

	// utterFrames is the per-utterance tally of stereo output frames the
	// writer has pushed into the ringbuffer SINCE the current stream
	// started (prefill silence + every chunk's SRC-inflated body + the
	// endOfInput flush tail). It is RESET to zero at stream start (the
	// !streaming branch in serveWrite) and is read once by serveDrain to
	// derive the drain deadline (utteranceDur = utterFrames / outputRate).
	//
	// It is deliberately PER-UTTERANCE and writer-goroutine-local — it is
	// NOT the cross-utterance cumulative drained_frames counter that the
	// JACK_RT_BUG.md redesign removed. That counter accumulated across
	// utterances (plus the RT idle-discard bump) and went unboundedly
	// larger than any single utterance's written total, which is why the
	// old drained>=written barrier returned early on utterance 2+. This
	// tally resets every stream, so it can never carry stale frames across
	// utterances; it is used ONLY for the deadline, never as the barrier.
	utterFrames int

	// drainTimeout, when > 0, overrides the derived per-utterance drain
	// deadline (drain_timeout_ms config escape hatch). 0 means "derive
	// from utteranceDur" (the default). See writer.drainDeadline.
	drainTimeout time.Duration

	// periodFrames is the achieved JACK period in frames. The stream-
	// start pre-fill writes exactly this many stereo frames of silence.
	periodFrames int

	// cmdCh is the inbound queue. Capacity 1: per-Sink there is one
	// upstream caller (the triple worker) at any moment; backpressure
	// on a full chan is the right signal. It is NEVER closed: closing a
	// channel that submit() may concurrently send on is a send-on-closed
	// panic. Shutdown is signalled via shutdownCh instead.
	cmdCh chan *writeCmd

	// shutdownCh is closed once by stop() (under closeOnce) to tell run()
	// to exit. Receiving from it in run's select is safe regardless of how
	// many concurrent submit() callers exist.
	shutdownCh chan struct{}

	// done is closed by the writer goroutine when it exits.
	done chan struct{}

	// closed flips on Sink.Close so submit() short-circuits new work.
	closed atomic.Bool

	// deviceLost is a writer-side mirror of the backend's sticky
	// lost/resync status, set from the writer goroutine when any operation
	// observes the device is gone so submit() can fail fast without touching
	// the handle from an arbitrary goroutine (the handle may be freed by a
	// concurrent Close after the writer exits).
	deviceLost       atomic.Bool
	deviceLostStatus atomic.Int32

	// rtStalled is set when a full ringbuffer makes no progress across more
	// than two JACK periods while streaming/awaiting drain. It is the
	// monitor's fallback loss signal for libjack variants that never invoke
	// the shutdown callback (contract §3.2); it does not itself change the
	// writer's error (Drain still reports ErrDrainTimeout).
	rtStalled atomic.Bool

	closeOnce sync.Once

	cmdPool  sync.Pool
	donePool sync.Pool
}

// newWriter constructs a writer around an opened jackHandle + sink-side
// resampler. It does NOT spawn the goroutine; caller invokes start()
// after wiring. drainTimeout, when > 0, overrides the derived per-utterance
// drain deadline (the drain_timeout_ms config escape hatch); 0 means derive.
func newWriter(handle jackHandle, r resampler, logger *slog.Logger, engineRate, maxChunkFrames int, drainTimeout time.Duration) *writer {
	ach := handle.achieved()
	periodNs := int64(time.Second) * int64(ach.PeriodFrames) / int64(ach.SampleRate)
	if periodNs <= 0 {
		periodNs = int64(time.Millisecond)
	}
	// Variant C: the input rate is per-utterance (setInputRate via the
	// pendingRate re-arm), so size the output scratch for the WORST case — the
	// lowest supported input rate, which produces the most output samples.
	// This keeps serveWrite zero-alloc for ANY supported engine rate routed to
	// this one open sink, not just the rate it was opened with. The SRC's own
	// C output buffer is sized to the same worst case in newSRCResampler.
	worstRate := engineRate
	if minSupportedInputRate < worstRate {
		worstRate = minSupportedInputRate
	}
	maxOut := maxOutSamples(maxChunkFrames, worstRate, ach.SampleRate)

	w := &writer{
		handle:       handle,
		resampler:    r,
		logger:       logger,
		engineRate:   engineRate,
		curRate:      engineRate,
		achRate:      ach.SampleRate,
		periodNs:     periodNs,
		periodFrames: ach.PeriodFrames,
		drainTimeout: drainTimeout,
		bytesS16:     2, // S16LE mono engine PCM

		monoIn:    make([]int16, maxChunkFrames),
		monoOut:   make([]float32, maxOut),
		stereoOut: make([]byte, maxOut*stereoBytesPerFrame),

		cmdCh:      make(chan *writeCmd, 1),
		shutdownCh: make(chan struct{}),
		done:       make(chan struct{}),
	}
	w.cmdPool.New = func() any { return &writeCmd{} }
	w.donePool.New = func() any { return make(chan error, 1) }
	return w
}

// start spawns the writer goroutine. Returns once the goroutine has
// signalled readiness so subsequent submit() calls are safe.
func (w *writer) start() {
	ready := make(chan struct{})
	// The writer goroutine. Owner: this writer (and thus the Sink).
	// Stop: stop() closes shutdownCh, run exits. Observation
	// point: the select inside run().
	go w.run(ready)
	<-ready
}

func (w *writer) run(ready chan<- struct{}) {
	defer close(w.done)
	close(ready)

	// Diagnostic tick (BUG 2 wedge localisation, 2026-06-05): periodic
	// snapshot of writer state to the structured logger. Selected
	// alongside cmdCh so the tick fires even when the writer is idle
	// for long stretches — which is exactly the wedge symptom we need
	// to observe.
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()

	for {
		// Prefer shutdown over queued commands so Close always makes
		// progress even under continuous submit traffic.
		select {
		case <-w.shutdownCh:
			return
		default:
		}
		var cmd *writeCmd
		var ok bool
		select {
		case cmd, ok = <-w.cmdCh:
			if !ok {
				return
			}
		case <-w.shutdownCh:
			return
		case <-tick.C:
			w.logger.Debug("jack2: WSNAP",
				"streaming", w.streaming.Load(),
				"bytes_in", w.bytesIn.Load(),
				"read_space", w.handle.readSpace(),
				"nan_scrubbed", w.nanScrubbed.Load(),
				"pending_rate", w.pendingRate,
				"utter_frames", w.utterFrames)
			continue
		}
		if w.closed.Load() {
			cmd.done <- ErrSinkClosed
			continue
		}
		w.serveCmd(cmd)
	}
}

// serveCmd executes one writer command. A panic is contained here: the
// submitter gets ErrWriterPanic (the dispatcher treats a sink error as
// "reopen the device") and the writer goroutine survives.
func (w *writer) serveCmd(cmd *writeCmd) {
	defer safego.Recover(w.logger, "jack2.writer", func(v any) {
		select {
		case cmd.done <- fmt.Errorf("%w: %v", ErrWriterPanic, v):
		default: // the command already completed; nothing is waiting
		}
	})
	switch cmd.kind {
	case cmdKindWrite:
		cmd.done <- w.serveWrite(cmd.ctx, cmd.pcm)
	case cmdKindDrain:
		cmd.done <- w.serveDrain(cmd.ctx)
	case cmdKindCancel:
		cmd.done <- w.serveCancel(cmd.ctx)
	case cmdKindSetRate:
		cmd.done <- w.serveSetRate(cmd.rate)
	case cmdKindPause:
		cmd.done <- w.servePause()
	case cmdKindResume:
		cmd.done <- w.serveResume()
	default:
		cmd.done <- fmt.Errorf("jack2: unknown cmdKind %d", cmd.kind)
	}
}

// serveWrite is the §4.4 / §4.5 / §4.10 pipeline:
//
//	S16LE mono engine PCM
//	  → libsamplerate (or Go fallback) mono int16 → mono float32 at achievedRate
//	  → fan mono float32 to interleaved stereo float32
//	  → push into jack_ringbuffer with ctx-cancellable backpressure
//
// All buffers are preallocated on the writer struct; this method
// performs zero allocations after warmup (verified by
// BenchmarkJackWriteToRingbuffer).
func (w *writer) serveWrite(ctx context.Context, pcm []byte) error {
	if err := w.checkDevice(); err != nil {
		return err
	}
	if len(pcm) == 0 {
		return nil
	}
	// Stream-start path: on the first chunk after idle, mark the sink
	// active (so the RT callback starts counting genuine underruns) and
	// pre-fill one period of silence into the ringbuffer. The pre-fill
	// gives the RT thread real zeros to read during the writer's
	// spin-up instead of a starved short-read underrun from frame 0.
	// This runs ONCE per stream, NOT per Write — w.streaming gates it,
	// and Drain clears it (see serveDrain). Done before the alignment
	// check so a malformed first chunk still arms the stream consistently
	// with the active flag; a non-streaming Write that errors out below
	// leaves streaming=true, which a later Drain will reset.
	if !w.streaming.Load() {
		// Variant C per-utterance input rate: if this stream's input rate
		// differs from the rate the resampler is currently armed for, retune
		// the SRC ratio (achievedRate/inputRate) here, before the first
		// process(). setInputRate IMPLIES reset(), so it doubles as the
		// per-utterance src_reset for the rate-change case. The dispatcher's
		// one cached, reused sink can thus serve heterogeneous-rate engines
		// (22050→24000→16000) on a single open JACK handle — no device reopen.
		if w.pendingRate > 0 && w.pendingRate != w.curRate {
			w.resampler.setInputRate(w.pendingRate)
			w.curRate = w.pendingRate
		} else {
			// Reset the sink-side resampler BEFORE the first process() of the
			// new stream. The previous utterance's Drain flushed the resampler
			// with endOfInput=true, which leaves libsamplerate (real backend)
			// in end-of-stream state: src_process then returns 0 output frames
			// for any new input until src_reset. The dispatcher caches this
			// sink and reuses it across utterances, so without this reset
			// utterance 2+ silently produced no audio — the multi-utterance
			// cut bug (owner-confirmed on hardware 2026-05-25). reset() is
			// idempotent (harmless on a fresh resampler), runs once per
			// utterance (off the per-chunk hot path), and touches ONLY the
			// resampler's internal filter state — never the ringbuffer
			// pointers (SPSC contract intact).
			w.resampler.reset()
		}
		w.pendingRate = 0
		w.streaming.Store(true)
		w.handle.setActive(true)
		// Reset the per-utterance output-frame tally for the new stream.
		// This is the per-utterance value the drain deadline is derived
		// from; resetting it here (NOT a cumulative counter) is what makes
		// the deadline naturally fresh per utterance (JACK_RT_BUG.md).
		w.utterFrames = 0
		if w.periodFrames > 0 {
			w.utterFrames += w.handle.prefillSilence(w.periodFrames)
		}
	}
	if len(pcm)%w.bytesS16 != 0 {
		return fmt.Errorf("jack2: pcm length %d not aligned to %d-byte S16LE mono frames", len(pcm), w.bytesS16)
	}
	nFrames := len(pcm) / w.bytesS16
	if nFrames > len(w.monoIn) {
		return fmt.Errorf("jack2: chunk %d frames exceeds MaxChunkFrames %d (configure jack2.max_chunk_frames)", nFrames, len(w.monoIn))
	}

	// Decode S16LE little-endian mono into the int16 scratch. The
	// bit pattern is exactly int16 LE on every platform we target
	// (Debian 13 amd64), so we could fast-path via unsafe; the
	// explicit loop keeps the code portable and the cost is in the
	// noise compared to the SRC + cgo round-trip.
	in := w.monoIn[:nFrames]
	for i := 0; i < nFrames; i++ {
		// little-endian: low byte first.
		in[i] = int16(uint16(pcm[2*i]) | uint16(pcm[2*i+1])<<8)
	}

	out := w.monoOut
	nOut, err := w.resampler.process(in, out, false)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSRCProcessFailed, err)
	}
	mono := out[:nOut]

	// STEP S — hard clamp + NaN/Inf scrub on every sample before it
	// reaches the ring. SLUH FLOOR (owner-critical 2026-06-04): the JACK
	// device opened at floating-point will output literally anything if a
	// bad sample slips through (SRC numerical glitch, uninitialised
	// scratch, future cancel-teardown bug). Out-of-range floats and NaN
	// reach the speakers unchanged and can produce hardware-damaging
	// spikes. We bound to [-1, +1] (full-scale convention) and replace
	// non-finite samples with 0. FLOOR, NOT fix: garbage in range is still
	// garbage; the teardown bug behind the speech-like noise is
	// investigated separately.
	for i := 0; i < nOut; i++ {
		v := mono[i]
		if v != v || v > 1.0e30 || v < -1.0e30 { // NaN / ±Inf
			mono[i] = 0
			w.nanScrubbed.Add(1)
			continue
		}
		if v > 1.0 {
			mono[i] = 1.0
		} else if v < -1.0 {
			mono[i] = -1.0
		}
	}

	// Fan mono float32 → interleaved stereo float32. Each output
	// stereo frame is 8 bytes (4 L + 4 R). We write directly into
	// stereoOut as little-endian float32 to match what JACK passes
	// to the port buffers on Debian amd64.
	stereoBytes := nOut * stereoBytesPerFrame
	if stereoBytes > len(w.stereoOut) {
		return fmt.Errorf("jack2: SRC produced %d samples, stereo buffer holds %d", nOut, len(w.stereoOut)/stereoBytesPerFrame)
	}
	sb := w.stereoOut[:stereoBytes]
	for i := 0; i < nOut; i++ {
		bits := math.Float32bits(mono[i])
		off := i * stereoBytesPerFrame
		// L
		sb[off+0] = byte(bits)
		sb[off+1] = byte(bits >> 8)
		sb[off+2] = byte(bits >> 16)
		sb[off+3] = byte(bits >> 24)
		// R (duplicate)
		sb[off+4] = sb[off+0]
		sb[off+5] = sb[off+1]
		sb[off+6] = sb[off+2]
		sb[off+7] = sb[off+3]
	}

	if err := w.pushToRing(ctx, sb); err != nil {
		return err
	}
	// Tally the stereo output frames pushed this utterance (deadline only).
	w.utterFrames += nOut
	return nil
}

// serveSetRate stashes the per-utterance input rate (Variant C) for the next
// serveWrite to apply in its stream-start re-arm branch. It runs on the writer
// goroutine so pendingRate needs no synchronisation. It does NOT touch the
// resampler or the ringbuffer here — the actual setInputRate happens at the
// next stream start so a SetRate issued mid-idle (after a Drain already cleared
// streaming) takes effect on the next utterance, not retroactively. A
// non-positive rate is recorded as 0 (no change pending). Never errors.
func (w *writer) serveSetRate(rate int) error {
	if err := w.checkDevice(); err != nil {
		return err
	}
	if rate > 0 {
		w.pendingRate = rate
	}
	return nil
}

// servePause implements PauseController.Pause on the writer goroutine
// (ADR-0008 §2.4). Already paused or no streaming stream is a no-op nil.
// Otherwise it sets the RT callback's paused atomic and returns; the callback
// silences the ports at the next period without advancing the ring or counting
// an underrun. No resampler/streaming/prefill/utterFrames state is reset.
func (w *writer) servePause() error {
	if err := w.checkDevice(); err != nil {
		return err
	}
	if w.paused || !w.streaming.Load() {
		return nil
	}
	w.handle.setPaused(true)
	w.paused = true
	return nil
}

// serveResume implements PauseController.Resume on the writer goroutine.
// Idempotent; a no-op when not paused. Clears the RT paused atomic without
// touching retained audio, resampler or stream state.
func (w *writer) serveResume() error {
	if err := w.checkDevice(); err != nil {
		return err
	}
	if !w.paused {
		return nil
	}
	w.handle.setPaused(false)
	w.paused = false
	return nil
}

// clearPaused mirrors the writer's paused state into the RT callback as
// unpaused. Called on terminal paths (Drain/Cancel/Close) so no stale paused
// atomic survives; always writes false for safety.
func (w *writer) clearPaused() {
	w.handle.setPaused(false)
	w.paused = false
}

// deviceLostErr wraps ErrDeviceLost with the backend status code when known.
func deviceLostErr(status int) error {
	if status == 0 {
		return fmt.Errorf("%w: jack device lost", ErrDeviceLost)
	}
	return fmt.Errorf("%w: jack status 0x%x", ErrDeviceLost, status)
}

// checkDevice fails fast when the backend reports loss or a sample-rate
// reset. Called only from the writer goroutine (and before handle.close).
// It also mirrors the state into atomics so submit() can short-circuit
// without touching the handle from another goroutine.
func (w *writer) checkDevice() error {
	lost, resync, status := w.handle.deviceStatus()
	if !lost && !resync {
		return nil
	}
	w.deviceLost.Store(true)
	if lost {
		w.deviceLostStatus.Store(int32(status))
		return deviceLostErr(status)
	}
	w.deviceLostStatus.Store(0)
	return fmt.Errorf("%w: jack sample rate reset to %d", ErrDeviceLost, w.handle.resetSampleRate())
}

// stallThreshold is "more than two JACK periods" of zero RT progress while
// the ringbuffer is full (contract §3.2 fallback loss detector).
func (w *writer) stallThreshold() time.Duration {
	d := 2 * time.Duration(w.periodNs)
	if d < 20*time.Millisecond {
		d = 20 * time.Millisecond
	}
	return d
}

// pushToRing implements the §4.10 ctx-cancellable backpressure loop.
// Tries writeStereo; if the ringbuffer is full, sleeps one achieved
// period or returns ctx.Err. periodSleep is queried from the backend
// so the stub and real paths share this control flow.
func (w *writer) pushToRing(ctx context.Context, stereo []byte) error {
	off := 0
	var stalledSince time.Time
	for off < len(stereo) {
		if err := w.checkDevice(); err != nil {
			return err
		}
		n := w.handle.writeStereo(stereo[off:])
		off += n
		w.bytesIn.Add(uint64(n))
		if n > 0 {
			stalledSince = time.Time{}
		}
		if off >= len(stereo) {
			return nil
		}
		// Ringbuffer full with zero accepted bytes across >2 periods is
		// the fallback loss signal (the shutdown callback is primary).
		if stalledSince.IsZero() {
			stalledSince = time.Now()
		} else if time.Since(stalledSince) > w.stallThreshold() {
			w.rtStalled.Store(true)
		}
		// Ringbuffer full — wait one period of wall-clock and retry.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(w.periodNs)):
		}
	}
	return nil
}

// Snapshot captures the current writer-side state for the wedge-localisation
// probe (BUG 2, 2026-06-05). The fields it reads are atomics so a diagnostic
// probe from another goroutine cannot race the writer.
type WriterSnapshot struct {
	Streaming   bool   // serveWrite stream-start gate
	BytesIn     uint64 // total stereo bytes pushed to the JACK ringbuffer
	ReadSpace   int    // bytes currently queued for the RT consumer
	NanScrubbed uint64 // clamp hits since open
}

// Snapshot exposes the writer state for diagnostics. Safe to call from any
// goroutine.
func (w *writer) Snapshot() WriterSnapshot {
	return WriterSnapshot{
		Streaming:   w.streaming.Load(),
		BytesIn:     w.bytesIn.Load(),
		ReadSpace:   w.handle.readSpace(),
		NanScrubbed: w.nanScrubbed.Load(),
	}
}

// serveDrain is the §4.6 drain BARRIER, rebuilt on a ringbuffer-empty
// barrier (JACK_RT_BUG.md redesign 2026-05-25). It blocks until the RT
// thread has physically consumed every byte the writer pushed for THIS
// utterance, then waits ~2 JACK periods so the last consumed period
// reaches the hardware DAC. The §4.6 fudge (drain_fudge_ms wall-clock
// sleep) happens in jack2Sink.Drain on the caller's goroutine afterwards.
//
// Why a ringbuffer-empty barrier and NOT the old cumulative counter:
//
//	The previous design compared a cross-utterance cumulative drained_frames
//	counter against a per-utterance writtenFinal. The RT idle-discard (the
//	UAF-fix discard-on-idle) bumped drained_frames by the discarded bytes,
//	and that bump PERSISTED across utterances. So by utterance N+1 the
//	cumulative drained_frames was >> that utterance's writtenFinal, the
//	barrier saw drained>=written IMMEDIATELY, returned early, and the next
//	RT-callback cycle's idle-discard cut the real audio (the bimodal
//	hardware symptom: phrase 1 fine, phrases 2..N END in ~390 ms silent).
//	The counter model is architecturally wrong; three patches over it all
//	failed on hardware. We replace it entirely.
//
//	The authoritative source of truth is jack_ringbuffer_read_space(): when
//	it is 0, the RT thread has consumed every byte. It is SPSC-safe to read
//	from this (the writer) goroutine — libjack caches the writer pointer
//	(only this goroutine moves it) and atomically loads the read pointer
//	(only the RT thread moves it, with libjack's memory barrier). There is
//	NO cumulative counter, so per-utterance state is naturally fresh: the
//	idle-discard advancing the read pointer between utterances simply makes
//	read_space reach 0 sooner, which is exactly correct. The trailing-period
//	wait covers JACK's internal output buffer between "ring drained" and
//	"DAC clocked the last sample". The deadline guards a wedged jackd.
//
// The barrier order is: flush SRC tail into the ring FIRST (so the last few
// ms of the utterance are queued, not dropped), then poll read_space==0.
func (w *writer) serveDrain(ctx context.Context) error {
	// Drain ends the stream regardless of how the wait resolves
	// (completed, timed out, or cancelled): clear active so the RT callback
	// stops counting underruns while the sink is idle (this is what removes
	// the post-speech WARN spam) AND so that on a soft-cancel the RT
	// callback discards any residual on its own (read-side) thread, and
	// clear streaming so the next Write re-arms the active flag + silence
	// pre-fill + per-utterance tally reset. Done on every exit path via
	// defer. setActive(false) is a release-store; the RT thread keeps
	// consuming the physical residual via normal active==1 reads until it
	// observes the store, then switches to discard. No ring-pointer mutation
	// ever crosses threads (the writer only ever READS read_space).
	defer func() {
		w.streaming.Store(false)
		w.handle.setActive(false)
	}()
	// Drain must work while paused: resume output first so the ring-empty
	// barrier and trailing-period wait are not waiting on a frozen RT thread.
	w.clearPaused()
	if err := w.checkDevice(); err != nil {
		return err
	}

	// 1. Flush libsamplerate's internal group delay (~10-20 samples) so the
	//    last few ms of the utterance are queued into the ring, not silently
	//    dropped. flushResampler reuses the writer's preallocated buffers
	//    (zero-alloc) and pushes through the same ctx-cancellable
	//    backpressure loop. On a ctx-cancelled flush we fall through to the
	//    poll loop, which observes ctx.Done and returns ctx.Err promptly.
	if err := w.flushResampler(ctx); err != nil {
		if ctx.Err() == nil {
			return err
		}
	}

	// 2. Derive the deadline from this utterance's output-frame tally. A
	//    wedged jackd never empties the ring; the deadline releases us with
	//    a wrapped errDrainTimeout instead of hanging.
	deadline := time.Now().Add(w.drainDeadline())

	// 3. Poll read_space until the RT thread has consumed every byte of
	//    this utterance, checking ctx every drainPollInterval (≈5 ms).
	//    A device-loss/reset status fails fast; a full ring with no RT
	//    progress across >2 periods arms the monitor's fallback signal.
	lastRS := w.handle.readSpace()
	var stalledSince time.Time
	for time.Now().Before(deadline) {
		if err := w.checkDevice(); err != nil {
			return err
		}
		rs := w.handle.readSpace()
		if rs == 0 {
			break
		}
		if rs != lastRS {
			lastRS = rs
			stalledSince = time.Time{}
		} else if w.handle.writeSpace() == 0 {
			if stalledSince.IsZero() {
				stalledSince = time.Now()
			} else if time.Since(stalledSince) > w.stallThreshold() {
				w.rtStalled.Store(true)
			}
		}
		select {
		case <-ctx.Done():
			// Soft cancel: do NOT touch the ringbuffer. The deferred
			// setActive(false) arms the RT thread to discard the physical
			// residual on its own (read-side) thread — the SPSC-safe
			// replacement for the old resetRingbuffer-on-cancel
			// (JACK_RT_BUG.md). The writer only ever reads read_space.
			return ctx.Err()
		case <-time.After(drainPollInterval):
		}
	}
	if w.handle.readSpace() > 0 {
		// Bounded deadline hit: the RT thread has not emptied the ring within
		// utteranceDur*slack + floor. Treat the residual as abandoned (the
		// deferred setActive(false) arms the RT idle-discard) and surface a
		// wrapped timeout rather than spinning unbounded.
		return fmt.Errorf("%w: %d bytes still queued after %s",
			ErrDrainTimeout, w.handle.readSpace(), w.drainDeadline())
	}

	// 4. The ring is empty: the RT thread consumed every byte. Clear the
	//    active gate BEFORE the trailing-period wait: otherwise each empty
	//    RT period during that wait takes the active==1 short-read branch
	//    and increments the underrun counter (~2 spurious WARNs per
	//    utterance). With active=false the RT callback silences without
	//    counting an underrun. The defer also clears it on error/cancel paths.
	w.handle.setActive(false)

	// Wait ~2 JACK periods so the last-consumed period propagates through
	// JACK's internal output buffer and reaches the hardware DAC before we
	// report the utterance complete.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(w.trailingPeriodWait()):
	}
	return nil
}

// drainDeadline returns the upper bound serveDrain will wait for the RT
// thread to empty the ringbuffer for the current utterance. It is the
// per-utterance playout time (utteranceDur = utterFrames / outputRate)
// scaled by drainDeadlineSlack plus an additive drainDeadlineFloor:
//
//	deadline = utteranceDur * drainDeadlineSlack + drainDeadlineFloor
//
// utterFrames is the PER-UTTERANCE output-frame tally (reset at stream
// start) — NOT the removed cross-utterance cumulative counter. If the
// drain_timeout_ms config escape hatch is set (w.drainTimeout > 0) it
// overrides the derived value verbatim. For the 10 s acceptance phrase
// (~480000 frames @ 48k → ~10 s utteranceDur) this is ~22 s — comfortably
// above real playout, far below the pathological 80 s hang.
func (w *writer) drainDeadline() time.Duration {
	if w.drainTimeout > 0 {
		return w.drainTimeout
	}
	rate := w.achRate
	if rate <= 0 {
		rate = 48000
	}
	utteranceNs := int64(w.utterFrames) * int64(time.Second) / int64(rate)
	deadline := time.Duration(float64(utteranceNs)*drainDeadlineSlack) + drainDeadlineFloor
	if deadline < drainDeadlineFloor {
		deadline = drainDeadlineFloor
	}
	return deadline
}

// trailingPeriodWait is the post-empty settle wait: ~2 achieved JACK
// periods, the time for the last-consumed period to clear JACK's internal
// output buffer and reach the DAC. Owner's algorithm: 2 * periodFrames /
// outputRate.
func (w *writer) trailingPeriodWait() time.Duration {
	rate := w.achRate
	if rate <= 0 || w.periodFrames <= 0 {
		return 2 * time.Millisecond
	}
	return time.Duration(2*w.periodFrames) * time.Second / time.Duration(rate)
}

// flushResampler runs the resampler once with endOfInput=true and an
// empty input to drain libsamplerate's internal filter delay, then pushes
// the flushed tail into the ringbuffer. It reuses the writer's
// preallocated monoOut / stereoOut buffers, so it allocates nothing.
//
// Only meaningful when a stream is in flight (w.streaming): if no stream
// was ever armed there is nothing to flush. The real libsamplerate
// backend emits its genuine ~10-20 sample SRC_SINC_FASTEST filter tail;
// the default-build linear resampler emits a one-sample group-delay
// stand-in so the same control flow is exercised in CI.
func (w *writer) flushResampler(ctx context.Context) error {
	if !w.streaming.Load() {
		return nil
	}
	// Empty input + endOfInput=true asks the resampler to emit whatever
	// remains in its filter history. The real SRC backend handles a
	// zero-length input under end_of_input by flushing the tail.
	nOut, err := w.resampler.process(w.monoIn[:0], w.monoOut, true)
	if err != nil {
		return fmt.Errorf("%w: flush: %w", ErrSRCProcessFailed, err)
	}
	if nOut <= 0 {
		return nil
	}
	mono := w.monoOut[:nOut]
	// STEP S — same clamp + NaN/Inf scrub as the hot-path serveWrite.
	// libsamplerate in end_of_input=true mode on a short / aborted
	// stream can emit non-finite samples (numerical instability when
	// the internal filter history is shallow). Without this, NaN
	// reaches the JACK port (3271 NaN / ~26 s in the cancel-storm
	// 2026-06-04 measurement) and the speakers see them unchanged.
	for i := 0; i < nOut; i++ {
		v := mono[i]
		if v != v || v > 1.0e30 || v < -1.0e30 {
			mono[i] = 0
			continue
		}
		if v > 1.0 {
			mono[i] = 1.0
		} else if v < -1.0 {
			mono[i] = -1.0
		}
	}
	stereoBytes := nOut * stereoBytesPerFrame
	if stereoBytes > len(w.stereoOut) {
		return fmt.Errorf("jack2: SRC flush produced %d samples, stereo buffer holds %d",
			nOut, len(w.stereoOut)/stereoBytesPerFrame)
	}
	sb := w.stereoOut[:stereoBytes]
	for i := 0; i < nOut; i++ {
		bits := math.Float32bits(mono[i])
		off := i * stereoBytesPerFrame
		sb[off+0] = byte(bits)
		sb[off+1] = byte(bits >> 8)
		sb[off+2] = byte(bits >> 16)
		sb[off+3] = byte(bits >> 24)
		sb[off+4] = sb[off+0]
		sb[off+5] = sb[off+1]
		sb[off+6] = sb[off+2]
		sb[off+7] = sb[off+3]
	}
	if err := w.pushToRing(ctx, sb); err != nil {
		return err
	}
	// Tally the flushed tail into the per-utterance frame count so the
	// drain deadline reflects the full utterance duration.
	w.utterFrames += nOut
	return nil
}

// cancelDiscardDeadline is the upper bound serveCancel will wait for the
// RT thread to observe active==0 and discard the cancelled utterance's
// residual. Two JACK periods at the owner's `-p 1024 @ 48k` ≈ 42 ms; the
// floor (32 ms) covers the cold-start case where periodNs is 0 / wedge.
// Used ONLY when there are bytes still queued at cancel time — a clean
// ring short-circuits the wait. The deadline is a safety bound for a
// wedged jackd (it falls through with the residual unreaped); the
// post-wait setActive(true) + prefill-silence on the next serveWrite is
// the same protection used everywhere else against a wedge.
const cancelDiscardDeadline = 64 * time.Millisecond

// cancelDiscardPoll is how often serveCancel re-reads readSpace while
// waiting for the RT thread to discard the residual. 1 ms is short
// enough that a typical 1-2 period discard is observed within one extra
// tick after the RT thread wakes, loose enough that we do not spin the
// writer goroutine.
const cancelDiscardPoll = 1 * time.Millisecond

// serveCancel implements the writer-side teardown for sink.Plugin.Cancel
// (BUG 1 fix, 2026-06-04; rate-static hrip fix 2026-06-07). See
// cmdKindCancel documentation for the full ordering rationale.
// Idempotent — Cancel on an idle writer (no Write since last Drain/
// Cancel) is a no-op.
//
// CRITICAL — does NOT mutate the JACK ringbuffer pointers. JACK_RT_BUG.md:
// any reset of jack_ringbuffer pointers from the writer thread races the
// RT consumer and corrupts the heap. The setActive(false) release-store
// here pairs with the RT thread's acquire-load on its next wake;
// observing active==0 the RT side discards the residual via SPSC-legal
// sole-reader read-advance (already implemented in the process callback
// for the idle branch). The ring is therefore cleaned by the consumer,
// not the producer.
//
// Rate-static hrip fix (2026-06-07): the previous implementation set
// active=0 and returned IMMEDIATELY. The writer goroutine then dequeued
// the next Write and set active=1 + pre-filled silence + pushed new audio,
// often BEFORE the RT thread had woken once since the active=0 store. The
// RT thread never observed active==0, never discarded the cancelled
// utterance's residual, and the next callback played out: residual of
// cancelled utterance → prefill silence → new utterance audio. That
// stale residual IS speech — exactly the speech-like rate-static "hrip"
// owner reported under live navigation. The pre-fill silence in
// serveWrite only writes at the WRITE pointer; it does NOT clear what
// sits behind the unmoved READ pointer.
//
// The fix: after setActive(false), poll handle.readSpace() until it
// reaches 0 (RT thread observed active==0 and discarded the residual)
// or the bounded deadline fires (wedged jackd). The poll is SPSC-safe —
// the writer only READS read_space, never mutates the read pointer
// (the discard is the RT thread's job, exactly as before). Ctx is
// honoured so a sink Close racing the cancel cannot wedge here.
func (w *writer) serveCancel(ctx context.Context) error {
	resetState := func() {
		w.resampler.reset()
		w.streaming.Store(false)
		w.pendingRate = 0
		w.utterFrames = 0
		w.clearPaused()
	}
	// Cancel always clears a paused state (active=false below discards the
	// ring via the RT read-side discard branch; clearing paused ensures no
	// stale gate survives into the next stream).
	w.clearPaused()
	if err := w.checkDevice(); err != nil {
		w.handle.setActive(false)
		resetState()
		return err
	}
	// Fast path: no stream is armed AND the ring holds no residual — e.g.
	// Cancel on a fresh sink or after a clean drain whose barrier already
	// emptied the ring. This stays a cheap no-op.
	//
	// IMPORTANT: do NOT return early on !streaming alone. serveDrain's defer
	// clears streaming (and active) when a Drain is cancelled, while the RT
	// thread may still hold the cancelled utterance's residual in the ring.
	// The dispatcher follows a cancelled Drain with Sink.Cancel; that Cancel
	// MUST run the discard barrier below (otherwise the next Write re-arms
	// active=true before the RT thread sees the active==0 epoch, replaying
	// the old residual in front of the new utterance).
	if !w.streaming.Load() && w.handle.readSpace() == 0 {
		return nil
	}
	// 1. Release-store active=0 — RT thread will silence outputs and
	//    read-advance the residual on its next wake. Unconditional: after a
	//    cancelled Drain this re-stores false (idempotent) so the RT side is
	//    guaranteed to observe a discard epoch before the next Write re-arms.
	w.handle.setActive(false)
	// 2. Wait for the RT thread to actually observe active==0 and
	//    discard the residual. This closes the rate-static-hrip race
	//    window (writer was beating the RT callback to the next
	//    setActive(true)). The wait is bounded by cancelDiscardDeadline
	//    (~2 JACK periods at owner's -p1024@48k); a wedged jackd falls
	//    through with stale bytes in the ring, but the next stream
	//    start's pre-fill silence + active-flag re-arm is itself the
	//    standard wedge guard everywhere else in this file.
	if rs := w.handle.readSpace(); rs > 0 {
		deadline := time.Now().Add(cancelDiscardDeadline)
		for time.Now().Before(deadline) {
			if err := w.checkDevice(); err != nil {
				resetState()
				return err
			}
			if w.handle.readSpace() == 0 {
				break
			}
			select {
			case <-ctx.Done():
				// Cancel ctx fired (sink Close in flight, etc). Bail out
				// of the wait — the residual stays in the ring, but the
				// next stream's re-arm path will handle the wedge case
				// the same way it always does (pre-fill silence + active
				// flag re-arm) and Close itself will tear down the JACK
				// client immediately after this returns, freeing the
				// ringbuffer outright. Reset writer-local state below so
				// a re-arm after a partial cancel is still clean.
				resetState()
				return ctx.Err()
			case <-time.After(cancelDiscardPoll):
			}
		}
	}
	// 3. Reset the resampler so the next utterance starts with fresh
	//    filter history. Writer-thread-local, no SPSC concern.
	w.resampler.reset()
	// 4. Clear the streaming flag so the next serveWrite takes the
	//    !streaming branch (re-arm: setActive(true), prefill silence,
	//    pendingRate→ratio, utterance-frame tally fresh). Paused is cleared
	//    via resetState/clearPaused above and below.
	w.clearPaused()
	w.streaming.Store(false)
	w.pendingRate = 0
	w.utterFrames = 0
	// Diagnostic line for the BUG 1 verification: log how many out-of-
	// range / non-finite samples the clamp scrubbed across this
	// utterance. Owner reads this from the journal to compare with /
	// without the fix.
	w.logger.Debug("jack2: serveCancel",
		"nan_scrubbed_total", w.nanScrubbed.Load())
	return nil
}

// stop transitions the writer to closed state: closes shutdownCh so run
// observes shutdown, waits for done, releases the handle. Idempotent.
// cmdCh is never closed (submit may be sending on it concurrently).
func (w *writer) stop() error {
	var closeErr error
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		close(w.shutdownCh)
		<-w.done
		// Clear the RT paused gate before teardown; the handle close frees
		// the atomic context after jack_client_close joins libjack's threads.
		w.paused = false
		w.handle.setPaused(false)
		w.resampler.close()
		closeErr = w.handle.close()
	})
	return closeErr
}

// submit hands cmd to the writer and waits for completion, observing
// ctx. Returns ctx.Err if ctx fires during the chan send or wait.
func (w *writer) submit(ctx context.Context, cmd *writeCmd) error {
	if w.closed.Load() {
		return ErrSinkClosed
	}
	if w.deviceLost.Load() {
		return deviceLostErr(int(w.deviceLostStatus.Load()))
	}
	select {
	case w.cmdCh <- cmd:
	case <-w.shutdownCh:
		return ErrSinkClosed
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
		return ErrSinkClosed
	}
	select {
	case err := <-cmd.done:
		return err
	case <-w.done:
		// Writer exited (e.g. stop() called). The pending cmd's done
		// chan may never receive; bail out.
		return ErrSinkClosed
	}
}

// acquireCmd / releaseCmd manage pool churn for the hot path.
func (w *writer) acquireCmd() *writeCmd {
	cmd := w.cmdPool.Get().(*writeCmd)
	done := w.donePool.Get().(chan error)
	// Drain stale value defensively.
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
	cmd.ctx = nil
	cmd.pcm = nil
	cmd.rate = 0
	cmd.done = nil
	w.donePool.Put(done)
	w.cmdPool.Put(cmd)
}
