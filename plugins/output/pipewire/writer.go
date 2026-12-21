package pipewire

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

// cmdKind enumerates the command types the single-owner writer goroutine
// handles.
type cmdKind uint8

const (
	cmdKindWrite cmdKind = iota + 1
	cmdKindDrain
	// cmdKindCancel tears down the in-flight utterance using the SPSC-legal
	// cancel ordering: setActive(false), wait (bounded) for the RT consumer
	// to discard residual via its read-side advance, reset resampler, clear
	// streaming/pendingRate/utterFrames/paused. The writer never mutates the
	// ring read pointer.
	cmdKindCancel
	// cmdKindSetRate stashes the per-utterance input rate (Variant C) for
	// the next stream start.
	cmdKindSetRate
	// cmdKindPause / cmdKindResume toggle the RT paused gate (ADR-0008):
	// silence output without reading/advancing the ring or counting an
	// underrun, so resume is sample-exact.
	cmdKindPause
	cmdKindResume
)

const (
	drainDeadlineSlack = 2.0
	drainDeadlineFloor = 2 * time.Second
)

// defaultStallGrace is the minimum time a full ring may make no RT progress
// before the writer reports a fallback device-stall condition. It is much
// larger than a PipeWire graph quantum (default clock.max-quantum is 2048
// frames, quantum-limit 8192 frames), so normal callback pacing at a low
// sample rate or a temporarily slow graph never looks like a dead device.
// Genuine PipeWire loss is detected separately and promptly via stream state
// (ERROR/UNCONNECTED) and main-loop exit.
const defaultStallGrace = 2 * time.Second

// drainPollInterval is how often serveDrain polls readSpace and ctx.Done.
const drainPollInterval = 5 * time.Millisecond

// cancelDiscardDeadline bounds the wait for the RT consumer to observe
// active==0 and drop the residual. cancelDiscardPoll is its poll cadence.
const (
	cancelDiscardDeadline = 64 * time.Millisecond
	cancelDiscardPoll     = 1 * time.Millisecond
)

// writeCmd is one command sent to the writer goroutine.
type writeCmd struct {
	kind cmdKind
	ctx  context.Context
	pcm  []byte
	rate int
	done chan error
}

// writer owns the pipewireHandle for the Sink's lifetime. Exactly one
// goroutine runs writer.run; the PipeWire RT thread (C process callback) is a
// separate OS thread and is NOT a Go goroutine. The writer is not
// LockOSThread-pinned: it touches no per-thread library state (the C handle
// methods use atomics / thread-safe calls).
type writer struct {
	handle    pipewireHandle
	resampler resampler
	logger    *slog.Logger

	// engineRate is the open-time/default input rate the resampler's initial
	// ratio was built from. Variant C retunes per utterance via pendingRate.
	engineRate int
	achRate    int
	periodNs   int64
	bytesS16   int // bytes per S16LE mono input frame = 2
	format     DeviceFormat
	frameBytes int // device stereo frame size (8 f32le, 4 s16le)

	pendingRate int
	curRate     int

	bytesIn     atomic.Uint64
	nanScrubbed atomic.Uint64

	monoIn    []int16
	monoOut   []float32
	stereoOut []byte

	paused    bool
	streaming atomic.Bool

	// utterFrames is the per-utterance tally of stereo output frames pushed
	// since stream start (prefill + body + flush tail). Used only to derive
	// the drain deadline; never as a cross-utterance barrier.
	utterFrames int

	drainTimeout time.Duration
	periodFrames int

	cmdCh      chan *writeCmd
	shutdownCh chan struct{}
	done       chan struct{}
	closed     atomic.Bool

	deviceLost       atomic.Bool
	deviceLostStatus atomic.Int32
	// rtStalled is true only while the ring is full and the RT consumer has
	// consumed no queued bytes (rtProgress unchanged) for stallThreshold(). It
	// clears when progress resumes and on every stream lifecycle transition
	// (start, Drain exit, Cancel, Pause, device loss, Close); the monitor also
	// requires two consecutive stalled polls with unchanged progress/read
	// space before emitting. See pushToRing/serveDrain/monitor.checkHealth.
	rtStalled atomic.Bool
	// stallGrace overrides defaultStallGrace in tests; zero uses the default.
	stallGrace time.Duration

	closeOnce sync.Once
	cmdPool   sync.Pool
	donePool  sync.Pool
}

// newWriter constructs a writer around an opened pipewireHandle + resampler.
// Caller invokes start() after wiring.
func newWriter(handle pipewireHandle, r resampler, logger *slog.Logger, engineRate, maxChunkFrames int, format DeviceFormat, drainTimeout time.Duration) *writer {
	if logger == nil {
		logger = slog.Default()
	}
	ach := handle.achieved()
	frameBytes := format.FrameBytes()
	periodNs := int64(time.Second) * int64(ach.PeriodFrames) / int64(ach.SampleRate)
	if periodNs <= 0 {
		periodNs = int64(time.Millisecond)
	}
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
		bytesS16:     2,
		format:       format,
		frameBytes:   frameBytes,

		monoIn:    make([]int16, maxChunkFrames),
		monoOut:   make([]float32, maxOut),
		stereoOut: make([]byte, maxOut*frameBytes),

		cmdCh:      make(chan *writeCmd, 1),
		shutdownCh: make(chan struct{}),
		done:       make(chan struct{}),
	}
	w.cmdPool.New = func() any { return &writeCmd{} }
	w.donePool.New = func() any { return make(chan error, 1) }
	return w
}

func (w *writer) start() {
	ready := make(chan struct{})
	go w.run(ready)
	<-ready
}

func (w *writer) run(ready chan<- struct{}) {
	defer close(w.done)
	close(ready)

	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()

	for {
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
			w.logger.Debug("pipewire: WSNAP",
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

func (w *writer) serveCmd(cmd *writeCmd) {
	defer safego.Recover(w.logger, "pipewire.writer", func(v any) {
		select {
		case cmd.done <- fmt.Errorf("%w: %v", ErrWriterPanic, v):
		default:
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
		cmd.done <- fmt.Errorf("pipewire: unknown cmdKind %d", cmd.kind)
	}
}

// serveWrite is the Variant-C pipeline:
//
//	mono S16LE engine PCM
//	  → resampler (mono int16 → mono float32 at device rate)
//	  → clamp/NaN scrub
//	  → encode interleaved stereo f32le or s16le (mono duplicated L+R)
//	  → push into the SPSC ring with ctx-cancellable backpressure
func (w *writer) serveWrite(ctx context.Context, pcm []byte) error {
	if err := w.checkDevice(); err != nil {
		return err
	}
	if len(pcm) == 0 {
		return nil
	}
	if !w.streaming.Load() {
		if w.pendingRate > 0 && w.pendingRate != w.curRate {
			w.resampler.setInputRate(w.pendingRate)
			w.curRate = w.pendingRate
		} else {
			w.resampler.reset()
		}
		w.pendingRate = 0
		w.streaming.Store(true)
		w.utterFrames = 0
		// Prime the gate, prefill one period, then activate atomically inside
		// the backend so no RT callback can observe active with an empty ring.
		w.handle.setDraining(false)
		w.clearRTStalled()
		w.utterFrames += w.handle.startStream(w.periodFrames)
	}
	if len(pcm)%w.bytesS16 != 0 {
		return fmt.Errorf("pipewire: pcm length %d not aligned to %d-byte S16LE mono frames", len(pcm), w.bytesS16)
	}
	nFrames := len(pcm) / w.bytesS16
	if nFrames > len(w.monoIn) {
		return fmt.Errorf("pipewire: chunk %d frames exceeds MaxChunkFrames %d (configure max_chunk_frames)", nFrames, len(w.monoIn))
	}

	in := w.monoIn[:nFrames]
	for i := 0; i < nFrames; i++ {
		in[i] = int16(uint16(pcm[2*i]) | uint16(pcm[2*i+1])<<8)
	}

	nOut, err := w.resampler.process(in, w.monoOut, false)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSRCProcessFailed, err)
	}
	mono := w.monoOut[:nOut]
	w.scrubMono(mono)

	encodedBytes := nOut * w.frameBytes
	if encodedBytes > len(w.stereoOut) {
		return fmt.Errorf("pipewire: SRC produced %d samples, device buffer holds %d",
			nOut, len(w.stereoOut)/w.frameBytes)
	}
	dst := w.stereoOut[:encodedBytes]
	encodeStereo(dst, mono, w.format)

	if err := w.pushToRing(ctx, dst); err != nil {
		return err
	}
	w.utterFrames += nOut
	return nil
}

// scrubMono enforces the ADR-0007 STEP S floor: NaN/±Inf become 0 and every
// sample is clamped to [-1, +1], counting scrubbed non-finite samples.
func (w *writer) scrubMono(mono []float32) {
	for i, v := range mono {
		if v != v || v > 1.0e30 || v < -1.0e30 {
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
}

// encodeStereo writes interleaved stereo device-format bytes from mono float32
// samples, duplicating the mono sample to L and R.
func encodeStereo(dst []byte, mono []float32, format DeviceFormat) {
	if format == DeviceFormatS16LE {
		for i, v := range mono {
			s := floatToS16(v)
			lo := byte(uint16(s))
			hi := byte(uint16(s) >> 8)
			off := i * 4
			dst[off+0] = lo
			dst[off+1] = hi
			dst[off+2] = lo
			dst[off+3] = hi
		}
		return
	}
	for i, v := range mono {
		bits := math.Float32bits(v)
		off := i * 8
		dst[off+0] = byte(bits)
		dst[off+1] = byte(bits >> 8)
		dst[off+2] = byte(bits >> 16)
		dst[off+3] = byte(bits >> 24)
		dst[off+4] = dst[off+0]
		dst[off+5] = dst[off+1]
		dst[off+6] = dst[off+2]
		dst[off+7] = dst[off+3]
	}
}

// floatToS16 matches internal/sink's ADR-0007 conversion: NaN/Inf→0, clamp
// [-1,+1], asymmetric endpoints -1→-32768 and +1→32767, round-to-nearest.
func floatToS16(v float32) int16 {
	f := float64(v)
	switch {
	case math.IsNaN(f) || math.IsInf(f, 0):
		return 0
	case f >= 1:
		return 32767
	case f <= -1:
		return -32768
	case f >= 0:
		return int16(math.Round(f * 32767.0))
	default:
		return int16(math.Round(f * 32768.0))
	}
}

func (w *writer) serveSetRate(rate int) error {
	if err := w.checkDevice(); err != nil {
		return err
	}
	if rate > 0 {
		w.pendingRate = rate
	}
	return nil
}

func (w *writer) servePause() error {
	if err := w.checkDevice(); err != nil {
		return err
	}
	if w.paused || !w.streaming.Load() {
		return nil
	}
	w.clearRTStalled()
	w.handle.setPaused(true)
	w.paused = true
	return nil
}

func (w *writer) serveResume() error {
	if err := w.checkDevice(); err != nil {
		return err
	}
	if !w.paused {
		return nil
	}
	w.handle.setPaused(false)
	w.paused = false
	w.clearRTStalled()
	return nil
}

func (w *writer) clearPaused() {
	w.handle.setPaused(false)
	w.paused = false
}

func deviceLostErr(status int) error {
	if status == 0 {
		return fmt.Errorf("%w: pipewire device lost", ErrDeviceLost)
	}
	return fmt.Errorf("%w: pipewire status 0x%x", ErrDeviceLost, status)
}

func (w *writer) checkDevice() error {
	lost, resync, status := w.handle.deviceStatus()
	if !lost && !resync {
		return nil
	}
	w.clearRTStalled()
	w.deviceLost.Store(true)
	if lost {
		w.deviceLostStatus.Store(int32(status))
		return deviceLostErr(status)
	}
	w.deviceLostStatus.Store(0)
	return fmt.Errorf("%w: pipewire sample rate reset to %d", ErrDeviceLost, w.handle.resetSampleRate())
}

func (w *writer) stallThreshold() time.Duration {
	d := w.stallGrace
	if d <= 0 {
		d = defaultStallGrace
	}
	if p := 2 * time.Duration(w.periodNs); p > d {
		d = p
	}
	return d
}

// markRTStalled records that a full ring has made no RT progress across the
// stall grace window. Idempotent; logs once per stall transition.
func (w *writer) markRTStalled() {
	if w.rtStalled.CompareAndSwap(false, true) {
		if w.logger != nil {
			w.logger.Debug("pipewire: RT consumer stalled with full ring",
				"queued_bytes", w.handle.readSpace(),
				"grace", w.stallThreshold())
		}
	}
}

// clearRTStalled clears a pending stall whenever RT/write progress resumes or
// the stream lifecycle moves on (stream start, Drain exit, Cancel, Pause,
// device loss/resync, Close/shutdown), so a stale latch can never outlive the
// backpressure episode that produced it or race the monitor's health poll.
func (w *writer) clearRTStalled() {
	if w.rtStalled.Swap(false) {
		if w.logger != nil {
			w.logger.Debug("pipewire: RT stall cleared")
		}
	}
}

// pushToRing implements ctx-cancellable backpressure on a full ring.
//
// Backpressure alone is normal: a full ring paces the writer to the RT graph
// rate, which can be one large PipeWire quantum (tens of ms, or up to
// clock.quantum-limit at a low rate). The fallback stall signal therefore
// requires BOTH a full ring with zero accepted bytes AND no RT process-callback
// progress for the stall grace window. Progress is sampled from rtProgress()
// and clears a pending stall if it resumes before the monitor poll.
func (w *writer) pushToRing(ctx context.Context, pcm []byte) error {
	off := 0
	var stalledSince time.Time
	lastProgress := w.handle.rtProgress()
	for off < len(pcm) {
		if err := w.checkDevice(); err != nil {
			return err
		}
		n := w.handle.writePCM(pcm[off:])
		off += n
		w.bytesIn.Add(uint64(n))
		if n > 0 {
			stalledSince = time.Time{}
			lastProgress = w.handle.rtProgress()
			w.clearRTStalled()
		}
		if off >= len(pcm) {
			return nil
		}
		if prog := w.handle.rtProgress(); prog != lastProgress {
			lastProgress = prog
			stalledSince = time.Time{}
			w.clearRTStalled()
		}
		if stalledSince.IsZero() {
			stalledSince = time.Now()
		} else if time.Since(stalledSince) > w.stallThreshold() {
			w.markRTStalled()
		}
		select {
		case <-ctx.Done():
			w.clearRTStalled()
			return ctx.Err()
		case <-w.shutdownCh:
			w.clearRTStalled()
			return ErrSinkClosed
		case <-time.After(time.Duration(w.periodNs)):
		}
	}
	return nil
}

// WriterSnapshot captures writer-side state for diagnostics.
type WriterSnapshot struct {
	Streaming   bool
	BytesIn     uint64
	ReadSpace   int
	NanScrubbed uint64
}

func (w *writer) Snapshot() WriterSnapshot {
	return WriterSnapshot{
		Streaming:   w.streaming.Load(),
		BytesIn:     w.bytesIn.Load(),
		ReadSpace:   w.handle.readSpace(),
		NanScrubbed: w.nanScrubbed.Load(),
	}
}

// serveDrain flushes the resampler tail, polls readSpace until the RT stream
// consumed every queued byte (bounded by the derived deadline), and waits the
// trailing two periods. Always ends the stream (streaming=false, active=false).
func (w *writer) serveDrain(ctx context.Context) error {
	defer func() {
		w.streaming.Store(false)
		w.handle.setActive(false)
		w.handle.setDraining(false)
		w.clearRTStalled()
	}()
	w.clearPaused()
	if err := w.checkDevice(); err != nil {
		return err
	}

	// From here through ring-empty, any short RT read is the intentional
	// end-of-utterance silence pad, not an underrun.
	w.handle.setDraining(true)
	if err := w.flushResampler(ctx); err != nil {
		if ctx.Err() == nil {
			return err
		}
	}

	deadline := time.Now().Add(w.drainDeadline())
	lastRS := w.handle.readSpace()
	lastProgress := w.handle.rtProgress()
	var stalledSince time.Time
	for time.Now().Before(deadline) {
		if err := w.checkDevice(); err != nil {
			return err
		}
		rs := w.handle.readSpace()
		if rs == 0 {
			break
		}
		prog := w.handle.rtProgress()
		if rs != lastRS || prog != lastProgress {
			lastRS = rs
			lastProgress = prog
			stalledSince = time.Time{}
			w.clearRTStalled()
		} else if w.handle.writeSpace() == 0 {
			if stalledSince.IsZero() {
				stalledSince = time.Now()
			} else if time.Since(stalledSince) > w.stallThreshold() {
				w.markRTStalled()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.shutdownCh:
			return ErrSinkClosed
		case <-time.After(drainPollInterval):
		}
	}
	if w.handle.readSpace() > 0 {
		return fmt.Errorf("%w: %d bytes still queued after %s",
			ErrDrainTimeout, w.handle.readSpace(), w.drainDeadline())
	}

	w.handle.setActive(false)

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.shutdownCh:
		return ErrSinkClosed
	case <-time.After(w.trailingPeriodWait()):
	}
	return nil
}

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

func (w *writer) trailingPeriodWait() time.Duration {
	rate := w.achRate
	if rate <= 0 || w.periodFrames <= 0 {
		return 2 * time.Millisecond
	}
	return time.Duration(2*w.periodFrames) * time.Second / time.Duration(rate)
}

func (w *writer) flushResampler(ctx context.Context) error {
	if !w.streaming.Load() {
		return nil
	}
	nOut, err := w.resampler.process(w.monoIn[:0], w.monoOut, true)
	if err != nil {
		return fmt.Errorf("%w: flush: %w", ErrSRCProcessFailed, err)
	}
	if nOut <= 0 {
		return nil
	}
	mono := w.monoOut[:nOut]
	w.scrubMono(mono)
	encodedBytes := nOut * w.frameBytes
	if encodedBytes > len(w.stereoOut) {
		return fmt.Errorf("pipewire: SRC flush produced %d samples, device buffer holds %d",
			nOut, len(w.stereoOut)/w.frameBytes)
	}
	dst := w.stereoOut[:encodedBytes]
	encodeStereo(dst, mono, w.format)
	if err := w.pushToRing(ctx, dst); err != nil {
		return err
	}
	w.utterFrames += nOut
	return nil
}

// serveCancel implements the SPSC-safe cancel path (mirrors JACK): never
// mutates ring pointers from the writer; sets active=false, waits bounded for
// the RT consumer to discard residual via read-side advance, resets resampler,
// and clears stream state so the next Write re-arms cleanly.
func (w *writer) serveCancel(ctx context.Context) error {
	resetState := func() {
		w.resampler.reset()
		w.streaming.Store(false)
		w.pendingRate = 0
		w.utterFrames = 0
		w.handle.setDraining(false)
		w.clearPaused()
		w.clearRTStalled()
	}
	w.clearPaused()
	w.handle.setDraining(false)
	if err := w.checkDevice(); err != nil {
		w.handle.setActive(false)
		resetState()
		return err
	}
	if !w.streaming.Load() && w.handle.readSpace() == 0 {
		w.clearRTStalled()
		return nil
	}
	w.handle.setActive(false)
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
				resetState()
				return ctx.Err()
			case <-w.shutdownCh:
				resetState()
				return ErrSinkClosed
			case <-time.After(cancelDiscardPoll):
			}
		}
	}
	w.resampler.reset()
	w.clearPaused()
	w.handle.setDraining(false)
	w.streaming.Store(false)
	w.pendingRate = 0
	w.utterFrames = 0
	w.clearRTStalled()
	w.logger.Debug("pipewire: serveCancel", "nan_scrubbed_total", w.nanScrubbed.Load())
	return nil
}

func (w *writer) stop() error {
	var closeErr error
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		w.clearRTStalled()
		w.handle.setDraining(false)
		close(w.shutdownCh)
		<-w.done
		w.clearRTStalled()
		w.paused = false
		w.handle.setPaused(false)
		w.resampler.close()
		closeErr = w.handle.close()
	})
	return closeErr
}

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
		return ErrSinkClosed
	}
}

func (w *writer) acquireCmd() *writeCmd {
	cmd := w.cmdPool.Get().(*writeCmd)
	done := w.donePool.Get().(chan error)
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
