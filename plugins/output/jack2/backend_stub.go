//go:build !jack_real

package jack2

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/sink"
)

// stubBackend is a pure-Go fake JACK client that satisfies the
// jackHandle interface. It is the default build's backend — CI hosts
// and developer machines without libjack-jackd2-dev / libsamplerate0-dev
// must still build and test the package.
//
// Behaviour summary:
//   - achieved() reports realistic values: 48000 Hz, 1024 frame period,
//     period * 3 buffer (matches owner's `-r 48000 -p 1024 -n 3`),
//     2 channels (stereo fan-out output), BackendResample = false (the
//     sink itself does the SRC).
//   - writeStereo enqueues bytes into a Go-side simulated ringbuffer
//     (a single []byte with head/tail offsets under a mutex; the real
//     backend uses jack_ringbuffer_t which is lock-free SPSC, but the
//     stub doesn't need that perf — correctness is the goal).
//   - A drainer goroutine (simRT) periodically removes bytes from the
//     ringbuffer to simulate jackd's RT callback consuming audio. It is
//     the SOLE simulated reader, mirroring the real RT thread: while
//     active it consumes one period; while idle (active==false) it
//     DISCARDS the whole residual and silences (the SPSC-legal cancel
//     path — see JACK_RT_BUG.md). The writer NEVER mutates the read side,
//     so the stub exercises the exact control flow the real backend uses
//     and can never invoke a ringbuffer reset on a live (active) stream.
//   - readUnderruns drains the simulated underrun counter (set via the
//     test-only setStubUnderrunCount helper).
type stubBackend struct {
	ach sink.AchievedParams
	cfg extraConfig

	mu      sync.Mutex
	ring    []byte // simulated ringbuffer (capacity = ringCap)
	ringCap int
	head    int // producer offset (next write position)
	tail    int // consumer offset (next read position)
	pending int // bytes currently in ringbuffer
	closed  bool
	// pinned, when true, makes simRT skip draining. Tests use it to
	// freeze the ringbuffer contents for inspection without racing
	// against the simulated RT thread.
	pinned bool

	// drainBudget, when >= 0, caps how many stereo BYTES simRT may consume
	// across its remaining ticks (a test-controlled "RT consumes exactly
	// this much then stalls" knob). It decrements as bytes are taken; once
	// it hits 0 simRT stalls (consumes nothing) without counting underruns,
	// modelling a wedged RT thread. A negative value (the default) means
	// unlimited — normal continuous draining. Used by the Drain-barrier and
	// bounded-Drain tests to make RT progress deterministic. Guarded by mu.
	drainBudget int64
	// fastTick, when true, runs simRT at a 1 ms tick regardless of the
	// achieved period so budgeted drains complete in test-scale wall time.
	fastTick bool

	// writtenFr counts stereo frames the writer goroutine has pushed into
	// the simulated ringbuffer. It is NOT used by Drain (the barrier polls
	// readSpace, i.e. the `pending` byte count). It survives only as a
	// test-facing observation of the writer's SRC + fan-out frame math
	// (TestSRCFrameCount, TestPrefillOncePerStream). It is NOT the removed
	// cross-utterance cumulative drained_frames counter (JACK_RT_BUG.md).
	writtenFr atomic.Uint64
	underruns atomic.Uint64 // simulated underrun counter
	active    atomic.Bool   // streaming gate: simRT counts underruns only while true
	paused    atomic.Bool   // paused gate: simRT freezes ring, no underrun while true

	// idleDiscards counts how many simRT ticks took the active==0
	// discard-and-silence branch (the SPSC-legal cancel path). Tests use
	// it to assert residual audio is discarded by the simulated RT thread
	// — NOT reset by the writer (JACK_RT_BUG.md). It is incremented only
	// when the discard branch actually drops bytes (have > 0).
	idleDiscards atomic.Uint64

	// drainStop terminates the simulated RT goroutine.
	drainStop chan struct{}
	drainDone chan struct{}

	// Device supervision state (contract §3.2). Sticky for the handle's
	// lifetime so both monitor and writer observe the same transition.
	lost       atomic.Bool
	lostStatus atomic.Int32
	resync     atomic.Bool
	resyncRate atomic.Int32
	closeErr   error // guarded by mu

	logger *slog.Logger
}

// defaultOpenBackend is the build-tag-selected entry point. The stub
// build returns the in-process fake; the real build (backend_jack.go)
// returns a libjack/libsamplerate-backed handle pair.
func defaultOpenBackend(ctx context.Context, cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) (jackHandle, resampler, error) {
	_ = ctx
	_ = pcm

	// Owner's verified jackd: -r 48000 -p 1024 -n 3. Stub reports the
	// same so achieved-params assertions in tests match reality.
	rate := 48000
	period := 1024
	channels := 2

	// Buffer = period * 3 per owner's `-n 3`. BufferFrames is documented
	// (achievedParams contract §1.2) as the full ring/buffer; we use 3
	// here as a sensible JACK default, matching what the real backend
	// reports (and per the brief's note that n_periods isn't queryable
	// from libjack).
	bufferFrames := period * 3

	ringCap := period * cfg.RingbufferPeriods * stereoBytesPerFrame
	if ringCap < stereoBytesPerFrame {
		ringCap = stereoBytesPerFrame
	}

	b := &stubBackend{
		ach: sink.AchievedParams{
			PeriodFrames:    period,
			BufferFrames:    bufferFrames,
			SampleRate:      rate,
			Channels:        channels,
			BackendResample: false, // sink does the SRC
		},
		cfg:         cfg,
		ring:        make([]byte, ringCap),
		ringCap:     ringCap,
		drainBudget: -1, // unlimited by default
		drainStop:   make(chan struct{}),
		drainDone:   make(chan struct{}),
		logger:      logger,
	}
	// Simulated RT thread. Owner: stubBackend. Stop: close(drainStop).
	// Observation: stubBackend.simRT for-select loop.
	go b.simRT()

	r := newGoLinearResampler(pcm.SampleRate, rate)
	return b, r, nil
}

// simRT drains the simulated ringbuffer every period. Mirrors what the
// jackd RT thread does to the real ringbuffer; the stub uses wall-clock
// instead of a real SCHED_FIFO scheduler because we don't need that
// here.
func (b *stubBackend) simRT() {
	defer close(b.drainDone)
	period := b.ach.PeriodFrames
	rate := b.ach.SampleRate
	if period <= 0 || rate <= 0 {
		<-b.drainStop
		return
	}
	tick := time.Duration(period) * time.Second / time.Duration(rate)
	if tick < time.Millisecond {
		tick = time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	// curTick tracks the ticker's current interval so the fastTick test
	// knob (set after Open, before the test's Write) can collapse it to
	// 1 ms without restarting the goroutine. We re-read fastTick each loop.
	curTick := tick
	for {
		select {
		case <-t.C:
			want := period * stereoBytesPerFrame
			b.mu.Lock()
			if b.closed {
				b.mu.Unlock()
				return
			}
			// Apply the fastTick knob dynamically: if it changed since the
			// last tick, reset the ticker. Cheap and only fires on the knob
			// flip (tests set it once).
			wantTick := tick
			if b.fastTick {
				wantTick = time.Millisecond
			}
			if wantTick != curTick {
				curTick = wantTick
				t.Reset(curTick)
			}
			if b.pinned {
				// Test-only freeze. Don't drain, don't bump underruns.
				b.mu.Unlock()
				continue
			}
			have := b.pending
			active := b.active.Load()
			// Real-C gate priority: active==0 discard first, then paused==1
			// freeze (no ring advance, no underrun), then normal streaming.
			if active && b.paused.Load() {
				b.mu.Unlock()
				continue
			}
			// drainBudget (test knob): cap what this tick MAY consume before
			// the active/underrun accounting runs, so an exhausted budget
			// models a wedged RT thread (consumes nothing, counts no
			// underrun) rather than a short-read glitch.
			if b.drainBudget >= 0 && int64(want) > b.drainBudget {
				want = int(b.drainBudget)
			}
			var take int
			switch {
			case !active:
				// Idle / soft-cancelled: mirror the real RT callback's
				// active==0 branch (JACK_RT_BUG.md fix). DISCARD the whole
				// residual on the read side (advance tail over everything
				// pending — the simulated read-pointer mutation, legal for
				// the sole reader) and silence. Count NO underrun: idle
				// silence is expected, not a glitch. This is the
				// SPSC-legal cancel path; the writer never resets the ring.
				take = have
				if have > 0 {
					b.idleDiscards.Add(1)
				}
			default:
				// Streaming: consume up to one period. A short read is a
				// genuine underrun while active.
				take = want
				if take > have {
					take = have
					b.underruns.Add(1)
				}
			}
			if b.drainBudget >= 0 {
				b.drainBudget -= int64(take)
			}
			if take > 0 {
				// Advance the simulated read pointer and shrink pending —
				// this is what makes readSpace() (== pending) reach 0 as the
				// RT-mock consumes, which is the barrier serveDrain polls.
				// No drained-frame counter is bumped (JACK_RT_BUG.md redesign
				// removed it).
				b.tail = (b.tail + take) % b.ringCap
				b.pending -= take
			}
			b.mu.Unlock()
		case <-b.drainStop:
			return
		}
	}
}

func (b *stubBackend) writeStereo(stereo []byte) int {
	if len(stereo) == 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	free := b.ringCap - b.pending
	if free <= 0 {
		return 0
	}
	n := min(free, len(stereo))
	// Two-segment copy if writing wraps past ringCap.
	first := min(n, b.ringCap-b.head)
	copy(b.ring[b.head:], stereo[:first])
	if first < n {
		copy(b.ring, stereo[first:n])
	}
	b.head = (b.head + n) % b.ringCap
	b.pending += n
	b.writtenFr.Add(uint64(n) / uint64(stereoBytesPerFrame))
	return n
}

func (b *stubBackend) writeSpace() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	return b.ringCap - b.pending
}

// readSpace mirrors jack_ringbuffer_read_space: the bytes still queued for
// the simulated RT thread (== pending). It is Drain's ringbuffer-empty
// barrier. As simRT consumes, pending shrinks to 0 — so the barrier is
// testable without real jackd (the multi-utterance / playout tests rely on
// this going to 0 at 1x consume rate).
func (b *stubBackend) readSpace() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pending
}

func (b *stubBackend) periodSleep() int64 {
	rate := b.ach.SampleRate
	if rate <= 0 {
		return int64(time.Millisecond)
	}
	return int64(time.Second) * int64(b.ach.PeriodFrames) / int64(rate)
}

// writtenFrames reports the stereo frames the writer has pushed. It is a
// test-only observation of the writer's SRC + fan-out math — NOT part of
// the jackHandle interface and NOT used by Drain (the barrier polls
// readSpace). Kept so the SRC frame-count tests can assert it.
func (b *stubBackend) writtenFrames() uint64 { return b.writtenFr.Load() }

func (b *stubBackend) setActive(active bool) { b.active.Store(active) }

func (b *stubBackend) setPaused(paused bool) { b.paused.Store(paused) }

// prefillSilence writes frames of stereo float32 zero samples into the
// simulated ringbuffer. Mirrors the real backend: zero bytes ARE
// float32 0.0, so a plain zero-fill is correct silence. Returns the
// stereo frames actually written.
func (b *stubBackend) prefillSilence(frames int) int {
	if frames <= 0 {
		return 0
	}
	want := frames * stereoBytesPerFrame
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	free := b.ringCap - b.pending
	if free <= 0 {
		return 0
	}
	n := min(free, want)
	// Two-segment zero-fill if the write wraps past ringCap.
	first := min(n, b.ringCap-b.head)
	clear(b.ring[b.head : b.head+first])
	if first < n {
		clear(b.ring[:n-first])
	}
	b.head = (b.head + n) % b.ringCap
	b.pending += n
	b.writtenFr.Add(uint64(n) / uint64(stereoBytesPerFrame))
	return n / stereoBytesPerFrame
}

func (b *stubBackend) readUnderruns() uint64 { return b.underruns.Swap(0) }

func (b *stubBackend) achieved() sink.AchievedParams { return b.ach }

// deviceStatus mirrors the real backend's shutdown/sample-rate callbacks.
func (b *stubBackend) deviceStatus() (lost bool, resync bool, status int) {
	return b.lost.Load(), b.resync.Load(), int(b.lostStatus.Load())
}

// resetSampleRate returns the rate supplied to injectRateChange.
func (b *stubBackend) resetSampleRate() int {
	if !b.resync.Load() {
		return 0
	}
	return int(b.resyncRate.Load())
}

// injectDeviceLoss simulates a JACK server shutdown with the given
// jack_status_t code. Test-only hook (contract §3.2/§3.4).
func (b *stubBackend) injectDeviceLoss(code int) {
	b.lostStatus.Store(int32(code))
	b.lost.Store(true)
}

// injectRateChange simulates a JACK sample-rate change to rate Hz.
// Test-only hook (contract §3.2/§3.4).
func (b *stubBackend) injectRateChange(rate int) {
	b.resyncRate.Store(int32(rate))
	b.resync.Store(true)
}

// setCloseErr makes close() return err once the first time it runs.
// Test-only hook for the close-after-loss error/idempotency tests.
func (b *stubBackend) setCloseErr(err error) {
	b.mu.Lock()
	b.closeErr = err
	b.mu.Unlock()
}

func (b *stubBackend) close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	closeErr := b.closeErr
	b.mu.Unlock()
	close(b.drainStop)
	<-b.drainDone
	if b.lost.Load() {
		// After device loss the real backend ignores jack_deactivate /
		// jack_client_close errors (logs debug, still frees). Mirror that:
		// close is a no-op error-wise once the server is gone.
		return nil
	}
	return closeErr
}

// setStubUnderrunCount lets tests inject an underrun count so the
// monitor goroutine's WARN log path can be exercised. Mirrors the
// Phase 2A stubRateOverride pattern.
func setStubUnderrunCount(b *stubBackend, n uint64) {
	b.underruns.Store(n)
}

// getStubActive reports the stub's current active flag so tests can
// assert the writer set it at stream start and cleared it after Drain.
// Test-only knob; the real backend's active flag lives in C and is read
// indirectly via the underrun-gating behaviour.
func getStubActive(b *stubBackend) bool {
	return b.active.Load()
}

// getStubPaused reports the stub's paused gate (test-only knob).
func getStubPaused(b *stubBackend) bool {
	return b.paused.Load()
}

// setStubPinned freezes (or unfreezes) the simulated RT thread so
// tests can inspect ringbuffer contents without racing against the
// drainer. Test-only knob; the real backend has no equivalent because
// the real RT thread is owned by jackd.
func setStubPinned(b *stubBackend, pinned bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pinned = pinned
}

// getStubIdleDiscards reports how many simRT ticks discarded residual
// audio via the active==0 path (the SPSC-legal cancel discard). Tests
// assert this is the mechanism that drops a cancelled utterance's tail,
// proving the writer never resets the ring on a live stream
// (JACK_RT_BUG.md). Test-only knob.
func getStubIdleDiscards(b *stubBackend) uint64 {
	return b.idleDiscards.Load()
}

// stubPending reports the simulated ringbuffer's current byte occupancy
// under the lock. Test-only helper for asserting the RT-side discard
// emptied the residual.
func stubPending(b *stubBackend) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pending
}

// setStubDrainBudget caps the total stereo FRAMES the simulated RT thread
// may still consume; once exhausted simRT stalls (consumes nothing, counts
// no underrun) — modelling a wedged RT thread. A negative value restores
// unlimited continuous draining. Test-only knob for the Drain-barrier and
// bounded-Drain tests. Frames are converted to bytes internally.
func setStubDrainBudget(b *stubBackend, frames int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if frames < 0 {
		b.drainBudget = -1
		return
	}
	b.drainBudget = frames * int64(stereoBytesPerFrame)
}

// setStubFastTick must be called before any Write so simRT picks it up at
// startup; once true simRT runs at a 1 ms tick so budgeted drains finish in
// test-scale wall time. It is set at construction time only in practice
// (the goroutine reads it once), so tests that need it inject it right
// after Open before the first Write. Test-only knob.
func setStubFastTick(b *stubBackend, fast bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fastTick = fast
}

// goLinearResampler is the default-build fallback for libsamplerate.
// It's a deliberately cheap linear interpolator — quality is irrelevant
// in CI (we only care that the frame-count math matches what the writer
// expects); the real backend swaps in SRC_SINC_FASTEST. Allocates only
// at construction.
type goLinearResampler struct {
	srcRate int
	dstRate int
	// ratio = dstRate / srcRate, computed once.
	ratio float64
	// phase is the fractional sample position carried across calls so
	// successive process() runs produce continuous output (no clicks
	// at chunk boundaries). 0 ≤ phase < 1.
	phase float64
	// last is the previous final input sample, used for the first
	// interpolation step of the next call.
	last    float32
	hasLast bool

	// eof models libsamplerate's end-of-stream latch. After a
	// process(..., endOfInput=true) flush, the real SRC_STATE stays in EOF
	// mode and src_process returns 0 output frames for any subsequent input
	// until src_reset() is called. The prior stub did NOT model this, so
	// TestSinkReuse3Utterances passed without catching the multi-utterance
	// cut bug (the real bug was the un-reset SRC, not the active/discard
	// path). With eof modelled, the stub reproduces it: once latched, every
	// process() returns 0 until reset() clears it. Set by the flush, cleared
	// by reset(). Writer-goroutine-local; no synchronisation needed.
	eof bool

	closeOnce bool
}

func newGoLinearResampler(srcRate, dstRate int) *goLinearResampler {
	if srcRate <= 0 {
		srcRate = 1
	}
	return &goLinearResampler{
		srcRate: srcRate,
		dstRate: dstRate,
		ratio:   float64(dstRate) / float64(srcRate),
	}
}

// setInputRate recomputes the linear-interpolation ratio for a new
// per-utterance input rate and resets the carried phase/EOF state (Variant
// C). Mirrors srcResampler.setInputRate so the stub and real re-arm paths
// are identical. A non-positive rate is ignored. See the
// resampler.setInputRate contract.
func (r *goLinearResampler) setInputRate(inputRate int) {
	if inputRate > 0 && r.dstRate > 0 {
		r.srcRate = inputRate
		r.ratio = float64(r.dstRate) / float64(inputRate)
	}
	r.reset()
}

func (r *goLinearResampler) process(inMono []int16, outMono []float32, endOfInput bool) (int, error) {
	// EOF latch (models libsamplerate's end-of-stream state, see the eof
	// field doc): once the stream was flushed with endOfInput=true, the real
	// SRC_STATE returns 0 frames for any further input until src_reset. The
	// stub mirrors that so TestSinkReuse3Utterances reproduces the
	// multi-utterance cut bug when the writer does NOT reset() on re-arm.
	if r.eof {
		return 0, nil
	}
	if len(inMono) == 0 {
		// A pure flush (empty input + endOfInput): emit the tail the
		// normal path drops. The interpolation loop below stops once the
		// read position passes the last input sample, so the final
		// fractional output frame between the last sample and the true
		// end of stream is never produced. On endOfInput we synthesise it
		// from the carried `last` sample. This is a deliberately tiny,
		// deterministic stand-in for libsamplerate's filter group delay
		// (~10-20 samples) so the Fix-2 flush contract (JACK_RT_BUG.md) is
		// exercised on the default build too. Without endOfInput an empty
		// input is a genuine no-op.
		if endOfInput {
			// Latch EOF: subsequent process() calls return 0 until reset()
			// (mirrors libsamplerate's post-flush end-of-stream state).
			r.eof = true
			if r.hasLast {
				r.hasLast = false // flush is one-shot per stream
				outMono[0] = r.last
				return 1, nil
			}
		}
		return 0, nil
	}
	step := 1.0 / r.ratio // src samples per dst sample
	pos := r.phase
	out := 0
	for out < len(outMono) {
		idx := int(pos)
		if idx >= len(inMono) {
			break
		}
		frac := pos - float64(idx)
		var a, bSamp float32
		if idx == 0 && r.hasLast {
			a = r.last
		} else if idx > 0 {
			a = float32(inMono[idx-1]) / 32768.0
		} else {
			a = float32(inMono[idx]) / 32768.0
		}
		bSamp = float32(inMono[idx]) / 32768.0
		// linear interp between a (idx-1) and bSamp (idx) at offset frac.
		outMono[out] = a + (bSamp-a)*float32(frac)
		out++
		pos += step
	}
	// Carry phase relative to end of input.
	r.phase = pos - float64(len(inMono))
	if r.phase < 0 {
		r.phase = 0
	}
	r.last = float32(inMono[len(inMono)-1]) / 32768.0
	r.hasLast = true

	// If this call itself signalled end-of-input (non-empty final chunk),
	// emit the one-sample tail immediately after the interpolated body so
	// callers that pass endOfInput on the last data chunk also get the
	// flush. serveDrain uses the empty-input form above; this branch keeps
	// the resampler honest for either calling convention.
	if endOfInput {
		// Latch EOF: subsequent process() calls return 0 until reset()
		// (mirrors libsamplerate's post-flush end-of-stream state).
		r.eof = true
		if out < len(outMono) {
			outMono[out] = r.last
			r.hasLast = false
			out++
		}
	}
	return out, nil
}

// reset returns the stub resampler to fresh, start-of-stream state. It
// clears the EOF latch (so process() resumes producing output after a prior
// flush) and the carried interpolation phase/last-sample so a new utterance
// starts clean. It mirrors the real srcResampler.reset() (src_reset) so the
// production and stub re-arm paths are identical; idempotent on a fresh
// resampler. Called once per utterance from the writer goroutine, BEFORE the
// first process() of the new stream.
func (r *goLinearResampler) reset() {
	r.eof = false
	r.phase = 0
	r.last = 0
	r.hasLast = false
}

func (r *goLinearResampler) close() {
	if r.closeOnce {
		return
	}
	r.closeOnce = true
}
