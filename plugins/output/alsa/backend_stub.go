//go:build !alsa_real

package alsa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/sink"
)

// Ensure stubBackend satisfies pcmHandle (compile-time check).
var _ pcmHandle = (*stubBackend)(nil)

// stubBackend is a pure-Go fake PCM device that satisfies the pcmHandle
// interface. It is the default build's backend — CI and most developer
// hosts will not have libasound-dev installed, and we want unit tests
// to run there without any toolchain prerequisites.
//
// Behaviour summary (mirrors the snd_pcm_wait/snd_pcm_drain model):
//   - writeFrames consumes up to bufferFrames - pending; if no space,
//     returns errAgain.
//   - avail returns bufferFrames - pending.
//   - waitWritable sleeps (≤ a short timeout) until pending drains below
//     buffer OR signalCancel fires — like snd_pcm_wait with a 100 ms bound
//     that the writer uses to re-check the cancel flag.
//   - drain(deadline) blocks until pending hits 0 (the drainer plays it
//     down) OR deadline elapses (→ drop + errDrainTimeout) OR signalCancel
//     fires (→ context.Canceled) — like a bounded snd_pcm_drain.
//   - A separate "drainer" goroutine simulates the playback clock,
//     reducing pending at rate of one period per period-duration.
//
// stubPCMState models the snd_pcm_state_t lifecycle the reuse bug hinges
// on. openStubBackend prepares the device (→ stubStatePrepared) to mirror
// the real backend's open-time snd_pcm_prepare; the first writeFrames
// flips it to RUNNING; snd_pcm_drain (drain) returns it to SETUP — the
// post-drain state that rejects the next utterance's writei until
// snd_pcm_prepare is called again.
type stubPCMState uint8

const (
	// stubStateSetup is the post-drain (and pre-prepare) state. writeFrames
	// MUST reject writes here — this is what reproduces the production
	// multi-utterance hang on a reused sink.
	stubStateSetup stubPCMState = iota
	stubStatePrepared
	stubStateRunning
)

type stubBackend struct {
	ach sink.AchievedParams

	mu              sync.Mutex
	pending         int  // frames not yet "played"
	closed          bool // close() called
	pcmState        stubPCMState
	failNext        error
	failNextCount   int
	recoverableFail bool
	// passthrough makes writeFrames discard frames immediately
	// without ever filling the buffer; used by microbenches that
	// want to measure goroutine-handoff cost not playback throttle.
	passthrough bool

	// stall, when true, models a wedged device that never makes playback
	// progress: the drainer leaves pending untouched, so a bounded
	// snd_pcm_drain hits its deadline. Tests set it to verify drain's
	// errDrainTimeout / cancellation paths.
	stall bool

	// prepareFailsFromEBADFD = false (default) → prepare() succeeds when
	// called from recover()'s EBADFD branch (the "owner's stack
	// EBADFD clears with prepare" path). Tests set true to model the
	// "prepare ALSO fails" fatal-fallback path.
	prepareFailsFromEBADFD bool

	// Pause modeling (ADR-0008 §2.4): paused freezes the simulated playback
	// clock (drainer leaves pending untouched and counts no underrun). The
	// error knobs let tests drive the hardware-pause and drop fallback paths.
	paused    bool
	pauseErr  error
	resumeErr error
	dropErr   error

	// capture, when true, appends accepted PCM to captured so adapter tests
	// can compare the S16LE pipeline output of S16LE and F32LE inputs.
	capture  bool
	captured []byte

	// recoverCalls counts how many times recover() succeeded.
	recoverCalls atomic.Uint64
	drainCalls   atomic.Uint64
	prepareCalls atomic.Uint64
	// underruns models realBackend.underruns: incremented on a simulated
	// -EPIPE write-path underrun, and injectable via setStubUnderrunCount.
	underruns atomic.Uint64

	// signalCh fires when signalCancel is called. Buffered so the
	// signal is not lost if the writer isn't currently waiting.
	signalCh chan struct{}

	// waitEntered receives a non-blocking notification whenever waitWritable
	// parks with a full buffer (avail == 0), immediately before blocking on
	// signalCh/check/deadline. Tests synchronize ctx cancellation on this
	// instead of sleeping a fixed interval, which otherwise races both the
	// wall-clock playback drainer and goroutine scheduling.
	waitEntered chan struct{}

	// drainStop terminates the simulated playback drainer goroutine.
	drainStop chan struct{}
	drainDone chan struct{}

	logger *slog.Logger

	// writeCalls records the order of writeFrames invocations. Tests
	// asserting serialisation read this.
	writeCalls atomic.Uint64

	// Pad-accounting fields let the silence-pad test (ALSA_ECHO.md §3 fix)
	// assert the pad-then-drain SEQUENCE and the pad geometry. writeFrames
	// accumulates, since the last drain, the total frames requested and the
	// total frames whose PCM span was entirely zeroed; drain() snapshots them
	// at drain entry (then resets, so the next utterance starts clean). A pad
	// test that Drains a freshly-opened sink with NO prior audio writes will
	// see preDrainSilentFrames == 2*BufferFrames — proving serveDrain wrote a
	// zeroed pad of exactly that size immediately before snd_pcm_drain. All
	// under mu.
	framesSinceDrain       int  // total nFrames written since last drain
	silentFramesSinceDrain int  // nFrames of all-zero writes since last drain
	preDrainWriteSeen      bool // a writeFrames happened before this drain
	preDrainFrames         int  // snapshot of framesSinceDrain at drain entry
	preDrainSilentFrames   int  // snapshot of silentFramesSinceDrain at drain entry
}

// defaultOpenBackend is the build-tag-selected entry point. The stub
// build returns the in-process fake; the real build (backend_alsa.go)
// returns a libasound-backed handle.
func defaultOpenBackend(ctx context.Context, cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) (pcmHandle, error) {
	_ = ctx
	return openStubBackend(cfg, pcm, logger), nil
}

// openStubBackend constructs a stubBackend honouring the achieved-rate
// overrides set via stubRateOverride. Default behaviour is "achieved =
// requested" so the AchievedParams contract round-trips cleanly.
func openStubBackend(cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) *stubBackend {
	rate := pcm.SampleRate
	override, hasOverride := lookupStubRateOverride(cfg.Device)
	backendResample := false
	if hasOverride {
		rate = override
		backendResample = rate != pcm.SampleRate
	}
	period := rate / 100 // ~10 ms
	if period <= 0 {
		period = 1
	}
	buffer := period * 4
	ach := sink.AchievedParams{
		PeriodFrames:    period,
		BufferFrames:    buffer,
		SampleRate:      rate,
		Channels:        pcm.Channels,
		BackendResample: backendResample,
	}
	b := &stubBackend{
		ach: ach,
		// Mirror the real backend: defaultOpenBackend issues snd_pcm_prepare
		// at open, so a freshly-opened stub starts PREPARED (writable).
		pcmState:    stubStatePrepared,
		signalCh:    make(chan struct{}, 1),
		waitEntered: make(chan struct{}, 1),
		drainStop:   make(chan struct{}),
		drainDone:   make(chan struct{}),
		logger:      logger,
	}
	// drainer goroutine. Owner: stubBackend. Stop: close(drainStop).
	// Observation point: stubBackend.drainer for-select loop.
	go b.drainer()
	return b
}

// drainer simulates the playback clock — every period of wall time it
// shrinks pending by one period of frames. The clock is wall-clock
// based; tests that need deterministic step control use the
// drainExact helper instead (sets a flag that disables auto-drain).
func (b *stubBackend) drainer() {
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
	for {
		select {
		case <-t.C:
			b.mu.Lock()
			if b.stall || b.paused {
				// Device wedged or paused: no playback progress. Leave
				// pending as-is so avail never reaches bufferFrames and no
				// underrun is fabricated while paused.
				b.mu.Unlock()
				continue
			}
			if b.pending > period {
				b.pending -= period
			} else {
				b.pending = 0
			}
			b.mu.Unlock()
		case <-b.drainStop:
			return
		}
	}
}

func (b *stubBackend) writeFrames(data []byte, nFrames int) (int, error) {
	b.writeCalls.Add(1)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, ErrSinkClosed
	}
	// Model the real PCM's state machine: snd_pcm_writei against a SETUP
	// PCM (the state snd_pcm_drain leaves behind) does NOT accept frames —
	// it returns -EPIPE/-EBADFD and, on the plug chain, manifests as the
	// reuse hang. We surface errStubEBADFD so an un-prepared reused sink
	// fails fast (the production symptom is a hang; either way the client
	// never gets END). The fix in serveWrite re-prepares before this path.
	if b.pcmState == stubStateSetup {
		b.mu.Unlock()
		return 0, errStubEBADFD
	}
	if b.failNext != nil && b.failNextCount > 0 {
		err := b.failNext
		b.failNextCount--
		if b.failNextCount == 0 {
			b.failNext = nil
		}
		b.mu.Unlock()
		// Recoverable failures (EPIPE/ESTRPIPE simulated) are routed
		// through recover().
		if b.recoverableFail {
			return 0, err
		}
		return 0, err
	}
	if b.passthrough {
		// Discard frames immediately without ever filling the buffer.
		accept := nFrames
		if accept*bytesPerFrame(b.ach.Channels) > len(data) {
			accept = len(data) / bytesPerFrame(b.ach.Channels)
		}
		b.pcmState = stubStateRunning
		b.mu.Unlock()
		return accept, nil
	}
	avail := b.ach.BufferFrames - b.pending
	if avail <= 0 {
		b.mu.Unlock()
		return 0, errAgain
	}
	accept := min(avail, nFrames)
	if accept*bytesPerFrame(b.ach.Channels) > len(data) {
		accept = len(data) / bytesPerFrame(b.ach.Channels)
	}
	if b.capture && accept > 0 {
		b.captured = append(b.captured, data[:accept*bytesPerFrame(b.ach.Channels)]...)
	}
	b.pending += accept
	b.pcmState = stubStateRunning
	// Accumulate write accounting for the silence-pad test. We tally the
	// ACCEPTED frame count (so a pad written across several writei loop
	// iterations sums to the full pad) and, separately, how many of those
	// frames came from an all-zero PCM span. This is off the bench's hot path
	// because the bench uses passthrough mode (which returns earlier).
	b.framesSinceDrain += accept
	if allZeroBytes(data, accept*bytesPerFrame(b.ach.Channels)) {
		b.silentFramesSinceDrain += accept
	}
	b.mu.Unlock()
	return accept, nil
}

// allZeroBytes reports whether the first n bytes of data are all zero. n is
// clamped to len(data). Used only by the stub's pad recording, not the hot
// path.
func allZeroBytes(data []byte, n int) bool {
	if n > len(data) {
		n = len(data)
	}
	for i := range n {
		if data[i] != 0 {
			return false
		}
	}
	return true
}

func (b *stubBackend) waitWritable() (bool, error) {
	period := b.ach.PeriodFrames
	rate := b.ach.SampleRate
	if period <= 0 || rate <= 0 {
		return true, nil
	}
	tick := time.Duration(period) * time.Second / time.Duration(rate) / 2
	if tick < 500*time.Microsecond {
		tick = 500 * time.Microsecond
	}
	deadline := time.NewTimer(50 * time.Millisecond)
	defer deadline.Stop()
	check := time.NewTicker(tick)
	defer check.Stop()
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return false, nil
		}
		if b.ach.BufferFrames-b.pending > 0 {
			b.mu.Unlock()
			return true, nil
		}
		b.mu.Unlock()
		// The writer is now parked with a full buffer; notify tests before
		// blocking on the cancel signal or the next check tick.
		select {
		case b.waitEntered <- struct{}{}:
		default:
		}
		select {
		case <-b.signalCh:
			return false, nil
		case <-check.C:
		case <-deadline.C:
			// Defensive timeout so tests that mis-configure can't
			// wedge forever. The real backend never times out;
			// this only matters in degenerate fakes.
			return true, nil
		}
	}
}

func (b *stubBackend) avail() (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, ErrSinkClosed
	}
	return b.ach.BufferFrames - b.pending, nil
}

// drain models a bounded snd_pcm_drain: it blocks until pending reaches 0
// (the drainer goroutine plays it down) OR the deadline elapses OR
// signalCancel fires. On deadline timeout it drops the buffer best-effort
// (pending=0) and returns errDrainTimeout; on cancel it returns
// context.Canceled. A non-stalled device drains within ~pending/rate, well
// inside any sane deadline.
func (b *stubBackend) drain(deadline time.Duration) error {
	b.drainCalls.Add(1)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return ErrSinkClosed
	}
	// Snapshot the writes that preceded this drain so the silence-pad test
	// can assert the pad-then-drain sequence + geometry, then reset the
	// per-utterance accounting so the next utterance starts clean.
	b.preDrainWriteSeen = b.framesSinceDrain > 0
	b.preDrainFrames = b.framesSinceDrain
	b.preDrainSilentFrames = b.silentFramesSinceDrain
	b.framesSinceDrain = 0
	b.silentFramesSinceDrain = 0
	b.mu.Unlock()

	timer := time.NewTimer(deadline)
	defer timer.Stop()
	// Poll pending on a short tick; this mirrors snd_pcm_drain blocking until
	// the buffer empties without busy-spinning. The tick is fine-grained
	// relative to playout so the drain returns promptly once pending hits 0.
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return ErrSinkClosed
		}
		if b.pending <= 0 {
			// snd_pcm_drain leaves the PCM in SND_PCM_STATE_SETUP once the
			// buffer is empty: the device is no longer writable until the
			// next snd_pcm_prepare. Modelling this is what makes a reused
			// sink reproduce the production hang on utterance 2+.
			b.pcmState = stubStateSetup
			b.mu.Unlock()
			return nil
		}
		b.mu.Unlock()
		select {
		case <-b.signalCh:
			// snd_pcm_drop (cancel path) also lands in SETUP.
			b.mu.Lock()
			b.pcmState = stubStateSetup
			b.mu.Unlock()
			return context.Canceled
		case <-timer.C:
			// Deadline hit: drop the buffer best-effort (→ SETUP) and report
			// timeout.
			b.mu.Lock()
			b.pending = 0
			b.pcmState = stubStateSetup
			b.mu.Unlock()
			return errDrainTimeout
		case <-tick.C:
		}
	}
}

func (b *stubBackend) prepare() error {
	b.prepareCalls.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = 0
	b.paused = false
	// snd_pcm_prepare returns the PCM to PREPARED (writable). This is the
	// transition the reuse fix relies on: after a drain leaves SETUP, a
	// prepare makes the device accept the next utterance's writei again.
	b.pcmState = stubStatePrepared
	return nil
}

// pause models snd_pcm_pause(pcm, 1): freeze the playback clock while keeping
// pending/position intact. pauseErr lets tests model an unsupported driver and
// exercise the writer's drop/re-arm fallback.
func (b *stubBackend) pause() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrSinkClosed
	}
	if b.pauseErr != nil {
		return b.pauseErr
	}
	b.paused = true
	return nil
}

// resume models snd_pcm_pause(pcm, 0): unfreeze the clock at the retained
// position. resumeErr models a driver resume failure (writer drops/re-arms).
func (b *stubBackend) resume() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrSinkClosed
	}
	if b.resumeErr != nil {
		return b.resumeErr
	}
	b.paused = false
	return nil
}

// drop models snd_pcm_drop for the stub: discards any pending frames and
// transitions the PCM to SETUP (matching the real driver's behaviour).
// The writer's serveCancel calls this on the BUG 1 fix path; the next
// utterance's first writei observes pcmStateSetupLike and re-prepares
// via the existing reuse machinery. Idempotent.
func (b *stubBackend) drop() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dropErr != nil {
		return b.dropErr
	}
	b.pending = 0
	b.pcmState = stubStateSetup
	b.paused = false
	return nil
}

// state reports whether the stub PCM is writable now or needs a prepare,
// mapping the modelled stubPCMState onto the backend-agnostic pcmState the
// writer consults. SETUP (post-drain) is the only setup-like state the
// stub produces.
func (b *stubBackend) state() pcmState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pcmState == stubStateSetup {
		return pcmStateSetupLike
	}
	return pcmStateWritable
}

func (b *stubBackend) recover(writeErr error) error {
	// Simulate snd_pcm_recover branches:
	//   - errStubEPIPE  → prepare, retry → return errRecovered
	//   - errStubESTRPIPE → resume (no-op in stub) + prepare → errRecovered
	//   - errStubEBADFD → prepare, retry → errRecovered
	//                     (owner's stack quirk path: dmix → snd-aloop →
	//                     alsa_in → jackd transiently returns -EBADFD that
	//                     clears with prepare). Tests can set
	//                     prepareFailsFromEBADFD=true to model the fatal
	//                     fallback path where prepare also fails.
	//   - errStubENODEV → ErrDeviceGone (fatal)
	//   - default → wrap and return
	switch {
	case errors.Is(writeErr, errStubEPIPE):
		b.underruns.Add(1)
		b.recoverCalls.Add(1)
		_ = b.prepare()
		return errRecovered
	case errors.Is(writeErr, errStubESTRPIPE):
		b.recoverCalls.Add(1)
		_ = b.prepare()
		return errRecovered
	case errors.Is(writeErr, errStubEBADFD):
		// Mirror real backend's prepare-then-retry. Tests set
		// prepareFailsFromEBADFD=true to model the fatal fallback.
		if b.prepareFailsFromEBADFD {
			return ErrBadState
		}
		b.recoverCalls.Add(1)
		_ = b.prepare()
		return errRecovered
	case errors.Is(writeErr, errStubENODEV):
		return ErrDeviceGone
	}
	return fmt.Errorf("alsa: unrecognised backend error: %w", writeErr)
}

func (b *stubBackend) signalCancel() {
	select {
	case b.signalCh <- struct{}{}:
	default:
	}
}

// clearCancel non-blockingly drains any pending cancel signal so it cannot
// poison a subsequent utterance's waitWritable. See pcmHandle.clearCancel
// (backend.go) for the S6 release-blocker fix details.
func (b *stubBackend) clearCancel() {
	select {
	case <-b.signalCh:
	default:
	}
}

func (b *stubBackend) close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()
	close(b.drainStop)
	<-b.drainDone
	return nil
}

func (b *stubBackend) achieved() sink.AchievedParams { return b.ach }

// underrunCount returns the simulated write-path -EPIPE underrun count.
func (b *stubBackend) underrunCount() uint64 { return b.underruns.Load() }

// setStubUnderrunCount lets tests inject an underrun count (mirrors
// jack2's setStubUnderrunCount helper) so the diagnostics accessor can be
// exercised without driving the simulated PCM into EPIPE.
func setStubUnderrunCount(b *stubBackend, n uint64) {
	b.underruns.Store(n)
}

// framesAcceptedSinceDrain returns the total frames writeFrames has accepted
// since the last drain. Used by the Variant C front-stage tests to assert the
// device-rate output frame count for the current utterance (before its Drain
// resets the tally). Thread-safe read under the stub mutex.
func (b *stubBackend) framesAcceptedSinceDrain() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.framesSinceDrain
}

// setStubPauseErr / setStubResumeErr / setStubDropErr inject deterministic
// backend errors for the pause/fallback tests. Test-only knobs.
func setStubPauseErr(b *stubBackend, err error) {
	b.mu.Lock()
	b.pauseErr = err
	b.mu.Unlock()
}

func setStubResumeErr(b *stubBackend, err error) {
	b.mu.Lock()
	b.resumeErr = err
	b.mu.Unlock()
}

func setStubDropErr(b *stubBackend, err error) {
	b.mu.Lock()
	b.dropErr = err
	b.mu.Unlock()
}

// stubPaused reports the stub PCM's hardware pause flag. Test-only helper.
func stubPaused(b *stubBackend) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.paused
}

// setStubCapture enables/disables accepted-PCM capture (test-only knob).
func setStubCapture(b *stubBackend, on bool) {
	b.mu.Lock()
	b.capture = on
	if on {
		b.captured = b.captured[:0]
	}
	b.mu.Unlock()
}

// stubCaptured returns a copy of the PCM stream captured by writeFrames.
func stubCaptured(b *stubBackend) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.captured...)
}

// stubPending returns the frames currently held in the stub's hardware buffer.
func stubPending(b *stubBackend) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pending
}

// Stub-specific simulated errors. They are sentinel values local to the
// stub backend; the writer's classifyWriteResult forwards them to
// recover() unchanged so the recovery table dispatches cleanly.
var (
	errStubEPIPE    = errors.New("stub: -EPIPE underrun")
	errStubESTRPIPE = errors.New("stub: -ESTRPIPE suspended")
	errStubEBADFD   = errors.New("stub: -EBADFD bad state")
	errStubENODEV   = errors.New("stub: -ENODEV device gone")
)

// stubRateOverrides is a process-global registry tests use to make
// the stub backend report a specific achieved rate per device string,
// so they can exercise the BackendResample=true branch deterministically.
// Default is "achieved == requested" with BackendResample=false.
var (
	stubRateOverridesMu sync.Mutex
	stubRateOverrides   = map[string]int{}
)

func setStubRateOverride(device string, rate int) {
	stubRateOverridesMu.Lock()
	defer stubRateOverridesMu.Unlock()
	stubRateOverrides[device] = rate
}

func clearStubRateOverride(device string) {
	stubRateOverridesMu.Lock()
	defer stubRateOverridesMu.Unlock()
	delete(stubRateOverrides, device)
}

func lookupStubRateOverride(device string) (int, bool) {
	stubRateOverridesMu.Lock()
	defer stubRateOverridesMu.Unlock()
	v, ok := stubRateOverrides[device]
	return v, ok
}
