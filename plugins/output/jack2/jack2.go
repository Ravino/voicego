// Package jack2 binds voicego's sink contract to JACK2 via libjack +
// libsamplerate.
//
// CGO justification: JACK is the kernel-bypass low-latency audio API
// on Linux. libjack is the only stable userspace gateway; no pure-Go
// reimplementation exists and one would have to reverse-engineer the
// jackd IPC protocol. libsamplerate provides the SRC_SINC_FASTEST
// converter that hits SPEC §13's 30 ms p99 latency budget. See
// PHASE2_AUDIO_NOTES.md §3.1 and project CLAUDE.md.
//
// Build modes:
//
//   - Default build (no tags): the package links a pure-Go stub backend
//     so the wider voicego tree builds and tests on hosts without
//     libjack/libsamplerate. The stub simulates the RT callback via a
//     goroutine that periodically drains a Go channel "ringbuffer".
//   - Real hardware (`-tags jack_real`): the package binds to libjack
//     and libsamplerate via cgo. Requires libjack-jackd2-dev and
//     libsamplerate0-dev (`pkg-config --exists jack samplerate`).
//
// Goroutines per opened Sink (DESIGN_PHASE2.md §6):
//
//   - 1 writer goroutine: drains cmdCh, runs SRC + mono→stereo fan-out,
//     pushes interleaved stereo float32 into the JACK ringbuffer with
//     ctx-cancellable backpressure.
//   - 1 monitor goroutine: every 250 ms, drains the C-side underrun
//     counter and logs at WARN when non-zero.
//
// Plus one OS thread NOT counted in the Go inventory — jackd's
// SCHED_FIFO RT thread, which invokes our pure-C process callback
// every period (~21 ms at owner's p=1024@48k). The callback touches
// only the lock-free jack_ringbuffer + two _Atomic uint64_t counters;
// it never enters the Go runtime, never allocates, never logs.
//
// Latency notes (architect §4.13): owner's jackd `-p 1024 -n 3` yields
// 64 ms of total JACK ring latency. voicego adds at most one period
// (~21 ms) of ringbuffer fill latency. First chunk reaches
// system:playback_* within ~21 ms of the writer pushing it. This sits
// AT THE EDGE of SPEC §13's 30 ms p99 target; if real-hw measurements
// show a consistent miss, the lever is operator-side `jackd -p` —
// nothing in voicego will help.
//
// Phase 2B scope per DESIGN_PHASE2.md §4.
package jack2

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// sinkName is the registry key.
const sinkName = "jack2"

// Plugin is the registered sink.Plugin for JACK2. The active backend
// (real libjack/libsamplerate or in-process stub) is selected at build
// time via the jack_real tag; see backend_jack.go and backend_stub.go.
type Plugin struct {
	logger *slog.Logger

	// openBackend is a seam tests use to inject a fake jackHandle and
	// resampler. Nil in production means "use the build-tag-selected
	// default".
	openBackend func(ctx context.Context, cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) (jackHandle, resampler, error)
}

// NewPlugin constructs a Plugin with an injected slog logger. The
// registered global Plugin uses slog's default logger; tests construct
// their own via NewPlugin to assert log contents.
func NewPlugin(logger *slog.Logger) *Plugin {
	if logger == nil {
		logger = slog.Default()
	}
	return &Plugin{logger: logger}
}

// Name implements sink.Plugin.
func (*Plugin) Name() string { return sinkName }

// Open implements sink.Plugin. See DESIGN_PHASE2.md §4 for the open
// sequence and §1.2 for the AchievedParams contract.
func (p *Plugin) Open(ctx context.Context, cfg sink.OutputConfig, pcm sink.PCMFormat) (sink.Sink, sink.AchievedParams, error) {
	return p.open(ctx, cfg, pcm, nil)
}

// openWithEvents is the APIPlugin entry point: it lets the adapter own the
// EventSource channel for the whole sink lifetime (created before Open,
// returned unchanged, closed by APIPlugin.Close after the sink is stopped).
func (p *Plugin) openWithEvents(ctx context.Context, cfg sink.OutputConfig, pcm sink.PCMFormat, events chan Event) (sink.Sink, sink.AchievedParams, error) {
	return p.open(ctx, cfg, pcm, events)
}

func (p *Plugin) open(ctx context.Context, cfg sink.OutputConfig, pcm sink.PCMFormat, events chan Event) (sink.Sink, sink.AchievedParams, error) {
	if pcm.SampleFormat != engine.FormatS16LE {
		return nil, sink.AchievedParams{}, fmt.Errorf("%w: only S16LE supported, got %d",
			ErrFormatMismatch, pcm.SampleFormat)
	}
	if pcm.Channels != 1 {
		// Phase 2 espeak emits mono; the sink fans to stereo internally.
		// If a future engine emits stereo, the fan-out step in
		// writer.serveWrite needs a branch — fail loud now rather than
		// silently mis-handle.
		return nil, sink.AchievedParams{}, fmt.Errorf("%w: channels must be 1 (mono engine), got %d",
			ErrFormatMismatch, pcm.Channels)
	}
	if pcm.SampleRate <= 0 {
		return nil, sink.AchievedParams{}, fmt.Errorf("%w: invalid sample rate %d",
			ErrFormatMismatch, pcm.SampleRate)
	}

	extra, err := parseExtra(cfg)
	if err != nil {
		return nil, sink.AchievedParams{}, err
	}

	logger := p.logger
	if logger == nil {
		logger = slog.Default()
	}

	openFn := p.openBackend
	if openFn == nil {
		openFn = defaultOpenBackend
	}

	handle, r, err := openFn(ctx, extra, pcm, logger)
	if err != nil {
		return nil, sink.AchievedParams{}, fmt.Errorf("%w: %w", ErrOpenFailed, err)
	}

	w := newWriter(handle, r, logger, pcm.SampleRate, extra.MaxChunkFrames,
		time.Duration(extra.DrainTimeoutMS)*time.Millisecond)
	w.start()

	// Event channel (supervision contract §3.2): cap 1, coalescing the
	// monitor's non-blocking sends. APIPlugin supplies its own channel so
	// the same channel is returned before and after Open; direct Plugin.Open
	// callers get one owned by the sink and closed on Close.
	ownsEvents := false
	if events == nil {
		events = make(chan Event, 1)
		ownsEvents = true
	}

	// Monitor goroutine. Its context is rooted at the sink's lifetime,
	// not the caller's ctx (Open's ctx is for open-time setup only).
	monCtx, monCancel := context.WithCancel(context.Background())
	mon := newMonitor(handle, logger, extra.ClientName, events, w.rtStalled.Load)
	mon.start(monCtx)

	s := &jack2Sink{
		w:            w,
		mon:          mon,
		monCancel:    monCancel,
		drainFudgeMS: extra.DrainFudgeMS,
		events:       events,
		ownsEvents:   ownsEvents,
	}
	return s, handle.achieved(), nil
}

// jack2Sink is the sink.Sink instance returned by Plugin.Open. Write/
// Drain delegate to the writer goroutine; Drain's wall-clock fudge
// happens here on the caller's goroutine so the writer doesn't burn
// time it could spend on the next chunk.
type jack2Sink struct {
	w            *writer
	mon          *monitor
	monCancel    context.CancelFunc
	drainFudgeMS int

	events     chan Event
	ownsEvents bool
	eventsOnce sync.Once
}

// setNextInputRate hands the per-utterance input sample rate (Variant C) to
// the writer goroutine, which retunes the libsamplerate SRC ratio (device
// rate / inputRate) at the next stream start. Called by the pkg/api/sink
// adapter (apisink.go) once per utterance, before the first Write, when the
// utterance's first chunk carries a rate that differs from the rate the
// resampler is currently armed for. ctx-cancellable via the writer submit.
func (s *jack2Sink) setNextInputRate(ctx context.Context, inputRate int) error {
	if ctx == nil {
		return fmt.Errorf("jack2: setNextInputRate: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindSetRate
	cmd.ctx = ctx
	cmd.rate = inputRate
	return s.w.submit(ctx, cmd)
}

// Write implements sink.Sink. The chunk's PCM slice is NOT retained
// beyond this call — the writer goroutine SRCs it synchronously and
// signals done.
func (s *jack2Sink) Write(ctx context.Context, chunk engine.AudioChunk) error {
	if ctx == nil {
		return fmt.Errorf("jack2: Write: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindWrite
	cmd.ctx = ctx
	cmd.pcm = chunk.PCM
	return s.w.submit(ctx, cmd)
}

// Drain implements sink.Sink. Two-phase per DESIGN_PHASE2.md §4.6:
//  1. Writer blocks on the ringbuffer-empty barrier: it polls
//     jack_ringbuffer_read_space until the RT thread has consumed every
//     byte of this utterance, then waits ~2 JACK periods for the last
//     period to reach the DAC (serveDrain, JACK_RT_BUG.md redesign).
//  2. Sink sleeps drain_fudge_ms wall-clock to absorb residual JACK jitter.
//
// ctx-cancellable in both phases.
func (s *jack2Sink) Drain(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("jack2: Drain: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindDrain
	cmd.ctx = ctx
	if err := s.w.submit(ctx, cmd); err != nil {
		return err
	}
	if s.drainFudgeMS <= 0 {
		return nil
	}
	select {
	case <-time.After(time.Duration(s.drainFudgeMS) * time.Millisecond):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Pause implements PauseController on the internal sink: submits cmdKindPause
// to the writer goroutine, which sets the RT paused atomic without touching the
// resampler or stream state. Idempotent; a no-op when not streaming.
func (s *jack2Sink) Pause(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("jack2: Pause: nil ctx")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindPause
	cmd.ctx = ctx
	return s.w.submit(ctx, cmd)
}

// Resume implements PauseController on the internal sink: submits
// cmdKindResume to clear the RT paused atomic. Idempotent; a no-op when not
// paused.
func (s *jack2Sink) Resume(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("jack2: Resume: nil ctx")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindResume
	cmd.ctx = ctx
	return s.w.submit(ctx, cmd)
}

// Cancel implements sink.Sink. Submits cmdKindCancel to the writer
// goroutine for the SPSC-safe teardown documented at cmdKindCancel.
// Non-blocking from the dispatcher's perspective (the writer's
// serveCancel does microsecond-level work). Idempotent.
func (s *jack2Sink) Cancel(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("jack2: Cancel: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindCancel
	cmd.ctx = ctx
	return s.w.submit(ctx, cmd)
}

// Close implements sink.Sink. Idempotent.
//
// Shutdown order matters: cancel the monitor first so we don't read a
// freed handle in the closing window, then stop the writer (which
// closes the JACK client + ringbuffer via handle.close). Only after the
// monitor has exited (no more event sends) is a sink-owned events channel
// closed; APIPlugin owns/closes its externally supplied channel.
func (s *jack2Sink) Close() error {
	s.monCancel()
	<-s.mon.Done()
	err := s.w.stop()
	if s.ownsEvents && s.events != nil {
		s.eventsOnce.Do(func() { close(s.events) })
	}
	return err
}

// Underruns returns the cumulative count of JACK RT underruns drained by
// the monitor since Open. Safe for concurrent calls and allocation-free;
// the optional diagnostics shape (Underruns() uint64).
func (s *jack2Sink) Underruns() uint64 {
	if s == nil || s.mon == nil {
		return 0
	}
	return s.mon.Underruns()
}

// init registers the Plugin with the global sink registry. The
// registered Plugin uses slog.Default(); operators wanting custom
// logging swap the registry entry (Phase 3 wiring concern) or
// construct via NewPlugin in their bootstrap.
func init() {
	sink.Register(sinkName, &Plugin{})
}
