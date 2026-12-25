package alsa

import (
	"context"
	"fmt"
	"log/slog"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// sinkName is the registry key.
const sinkName = "alsa"

// Plugin is the registered sink.Plugin for ALSA. The active backend
// (real libasound or in-process stub) is selected at build time via
// the alsa_real tag; see backend_alsa.go and backend_stub.go.
type Plugin struct {
	// logger is injected by the factory; used for sink-side
	// diagnostics (open-time backend negotiation, drain warnings).
	logger *slog.Logger

	// openBackend is a seam tests use to inject a fake pcmHandle.
	// Nil in production means "use the build-tag-selected default".
	openBackend func(ctx context.Context, cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) (pcmHandle, error)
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

// Open implements sink.Plugin. See DESIGN_PHASE2.md §3.4 for the open
// sequence and §1.2 for the AchievedParams contract.
func (p *Plugin) Open(ctx context.Context, cfg sink.OutputConfig, pcm sink.PCMFormat) (sink.Sink, sink.AchievedParams, error) {
	if pcm.SampleFormat != engine.FormatS16LE {
		return nil, sink.AchievedParams{}, fmt.Errorf("%w: only S16LE supported, got %d",
			ErrFormatMismatch, pcm.SampleFormat)
	}
	if pcm.Channels < 1 || pcm.Channels > 2 {
		return nil, sink.AchievedParams{}, fmt.Errorf("%w: channels must be 1 or 2, got %d",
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

	// Precompute the anti-clip headroom multiplier ONCE (ALSA_ARTIFACTS.md
	// Artifact 1). headroom_db == 0 → bypass: applyHeadroom skips the scale
	// loop and serveWrite/resampler see the input verbatim.
	headroomMul, headroomBypass := headroomScale(extra.HeadroomDB)
	if headroomBypass {
		logger.Debug("alsa: headroom scaling disabled", "headroom_db", extra.HeadroomDB)
	} else {
		logger.Debug("alsa: anti-clip headroom enabled",
			"headroom_db", extra.HeadroomDB, "q15_multiplier", headroomMul)
	}

	// Fix #3 bootstrap-pin: both the snd_pcm_open AND the resampler init
	// run on the writer goroutine's pinned OS thread. Plugin.Open hands
	// in closures; writer.start spawns the goroutine, runs the closures
	// in order, then returns the AchievedParams (or error).
	//
	// This makes snd_pcm_open share the same pinned thread as every
	// subsequent snd_pcm_* call across the sink's lifetime (writei /
	// wait / drain / prepare / recover / close), which is what
	// alsa-lib's per-handle thread affinity rule requires. Before Fix
	// #3 the open ran on the dispatcher's caller goroutine — a
	// cross-thread leak that compounded with the dirty-close (Fix #1)
	// to produce the silent-restart symptom on the owner's snd-aloop
	// chain.
	bootstrapOpen := func() (pcmHandle, error) {
		return openFn(ctx, extra, pcm, logger)
	}
	bootstrapResampler := func(ach sink.AchievedParams) (alsaResampler, error) {
		// Variant C resample front-stage (4.5): construct the libsamplerate (or
		// stub linear) converter that retunes the engine's per-utterance input
		// rate to the achieved DEVICE rate. The device is opened ONCE at
		// pcm.SampleRate (the device rate the dispatcher passes at Open); the
		// resampler converts each utterance's input to that rate, so one ALSA
		// handle serves any input rate with NO per-utterance PCM reconfigure.
		return newResampler(pcm.SampleRate, ach.SampleRate, ach.Channels, extra.MaxChunkFrames)
	}

	w := newWriter(bootstrapOpen, bootstrapResampler, pcm.SampleRate, logger, headroomMul, headroomBypass)
	ach, err := w.start()
	if err != nil {
		// The writer goroutine exited on bootstrap failure; w.done is
		// already closed inside run's defer. No leaked handle: openFn
		// either failed (no handle) or the resampler factory ran
		// runShutdown which closed the handle on the same pinned thread.
		return nil, sink.AchievedParams{}, fmt.Errorf("%w: %w", ErrOpenFailed, err)
	}

	s := &alsaSink{w: w}
	return s, ach, nil
}

// alsaSink is the sink.Sink instance returned by Plugin.Open. All
// hot-path methods delegate to the writer goroutine.
type alsaSink struct {
	w *writer
}

// setNextInputRate hands the per-utterance input sample rate (Variant C) to
// the writer goroutine, which retunes the resample front-stage at the next
// stream start. Called by the pkg/api/sink adapter (apisink.go) once per
// utterance, before the first Write, when the utterance's first chunk carries a
// rate that differs from the rate the front-stage is currently armed for.
func (s *alsaSink) setNextInputRate(ctx context.Context, inputRate int) error {
	if ctx == nil {
		return fmt.Errorf("alsa: setNextInputRate: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindSetRate
	cmd.rate = inputRate
	return s.w.submit(ctx, cmd)
}

// Write implements sink.Sink. The chunk's PCM slice is NOT retained
// beyond this call — the writer goroutine consumes it synchronously
// before signalling done.
func (s *alsaSink) Write(ctx context.Context, chunk engine.AudioChunk) error {
	if ctx == nil {
		return fmt.Errorf("alsa: Write: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindWrite
	cmd.pcm = chunk.PCM
	return s.w.submit(ctx, cmd)
}

// Drain implements sink.Sink. Blocks until the backend buffer empties via
// snd_pcm_drain, bounded by a per-utterance deadline (utteranceDur*2 + slack)
// so a wedged device cannot block forever. See writer.serveDrain.
func (s *alsaSink) Drain(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("alsa: Drain: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindDrain
	return s.w.submit(ctx, cmd)
}

// Cancel implements sink.Sink. Submits cmdKindCancel to the writer
// goroutine for the snd_pcm_drop + resampler.reset + needsPrepare
// teardown documented at cmdKindCancel. Idempotent.
func (s *alsaSink) Cancel(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("alsa: Cancel: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindCancel
	return s.w.submit(ctx, cmd)
}

// Pause implements PauseController on the internal sink: submits
// cmdKindPause to the writer goroutine so every libasound call stays on the
// pinned writer thread. Idempotent; a no-op when no stream is armed.
func (s *alsaSink) Pause(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("alsa: Pause: nil ctx")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindPause
	return s.w.submit(ctx, cmd)
}

// Resume implements PauseController on the internal sink: submits
// cmdKindResume to the writer goroutine. Idempotent; a no-op when not paused.
func (s *alsaSink) Resume(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("alsa: Resume: nil ctx")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindResume
	return s.w.submit(ctx, cmd)
}

// Close implements sink.Sink. Idempotent.
func (s *alsaSink) Close() error {
	return s.w.stop()
}

// Underruns returns the cumulative count of device buffer underruns/xruns
// observed since Open. This is the optional Diagnostics shape
// (Underruns() uint64); it does not change the required Plugin method set.
// The handle pointer is published before writer.start returns and never
// cleared, so the read is race-free; the backend count itself is atomic.
func (s *alsaSink) Underruns() uint64 {
	if s == nil || s.w == nil {
		return 0
	}
	h := s.w.handle
	if h == nil {
		return 0
	}
	return h.underrunCount()
}

// init registers the Plugin with the global sink registry. The
// registered Plugin uses slog.Default(); operators wanting custom
// logging swap the registry entry (Phase 3 wiring concern) or import
// alsa via NewPlugin in their bootstrap.
func init() {
	sink.Register(sinkName, &Plugin{})
}
