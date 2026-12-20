// Package pipewire binds voicego's sink contract to a native PipeWire
// pw_stream output node (stereo f32le/s16le at a configured device rate with
// Variant-C per-utterance resampling), mirroring the ALSA/JACK in-process
// sinks.
//
// Build modes:
//
//   - Default build (no tags): the package links a pure-Go simulated PipeWire
//     stream/ring (same model as the JACK stub). Probe returns
//     pkg/api/sink.ErrUnavailable so an "auto" chain never selects a stub
//     backend.
//   - Real backend (-tags pipewire_real): dlopen's libpipewire-0.3.so.0 at
//     runtime (no DT_NEEDED; a missing library degrades to ErrUnavailable),
//     compiles against the PipeWire 0.3 headers, and runs a C main-loop
//     thread, a C SPSC ringbuffer, and a pure-C RT process callback (no Go,
//     no allocation, no locks, no syscalls). libsamplerate (pkg-config
//     samplerate) provides the Variant-C SRC.
//
// Goroutines per opened sink:
//   - 1 writer goroutine (sole producer on the ring; Write/Drain/Cancel/
//     Pause/Resume commands)
//   - 1 monitor goroutine (underrun drain + device health -> EventSource)
//
// Plus the C main-loop thread and, in the real backend, PipeWire's graph RT
// thread invoking the pure-C process callback.
package pipewire

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"voicego/internal/engine"
	intsink "voicego/internal/sink"
)

// sinkName is the registry key / config name.
const sinkName = "pipewire"

// Plugin is the internal PipeWire sink factory. The active backend (real
// dlopen'd PipeWire or the in-process stub) is selected at build time via the
// pipewire_real tag; see backend_pipewire.go and backend_stub.go.
type Plugin struct {
	logger *slog.Logger

	// openBackend is a test seam allowing a fake pipewireHandle/resampler to
	// be injected. Nil means use the build-tag-selected default.
	openBackend func(ctx context.Context, cfg extraConfig, pcm intsink.PCMFormat, logger *slog.Logger) (pipewireHandle, resampler, error)
	// probeFn is a test seam for Probe. Nil means use the build-tag-selected
	// probeBackend.
	probeFn func(ctx context.Context) error
}

// NewPlugin constructs a Plugin with an injected slog logger.
func NewPlugin(logger *slog.Logger) *Plugin {
	if logger == nil {
		logger = slog.Default()
	}
	return &Plugin{logger: logger}
}

// probe checks backend availability without opening a stream.
func (p *Plugin) probe(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.probeFn != nil {
		return p.probeFn(ctx)
	}
	return probeBackend(ctx)
}

// openWithEvents opens the backend and starts the writer + monitor. APIPlugin
// supplies its EventSource channel so the same channel is returned before and
// after Open.
func (p *Plugin) openWithEvents(ctx context.Context, cfg intsink.OutputConfig, pcm intsink.PCMFormat, events chan Event) (*pipewireSink, intsink.AchievedParams, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if pcm.SampleFormat != engine.FormatS16LE {
		return nil, intsink.AchievedParams{}, fmt.Errorf("%w: internal pipeline requires S16LE, got %d",
			ErrFormatMismatch, pcm.SampleFormat)
	}
	if pcm.Channels != 1 {
		return nil, intsink.AchievedParams{}, fmt.Errorf("%w: channels must be 1 (mono engine), got %d",
			ErrFormatMismatch, pcm.Channels)
	}
	if pcm.SampleRate <= 0 {
		return nil, intsink.AchievedParams{}, fmt.Errorf("%w: invalid sample rate %d",
			ErrFormatMismatch, pcm.SampleRate)
	}

	extra, err := parseExtra(cfg)
	if err != nil {
		return nil, intsink.AchievedParams{}, err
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
		if errors.Is(err, ErrOpenFailed) {
			return nil, intsink.AchievedParams{}, err
		}
		return nil, intsink.AchievedParams{}, fmt.Errorf("%w: %w", ErrOpenFailed, err)
	}
	if handle == nil || r == nil {
		if handle != nil {
			_ = handle.close()
		}
		if r != nil {
			r.close()
		}
		return nil, intsink.AchievedParams{}, errOpenUnavailable("backend returned nil handle")
	}

	w := newWriter(handle, r, logger, pcm.SampleRate, extra.MaxChunkFrames, extra.Format,
		time.Duration(extra.DrainTimeoutMS)*time.Millisecond)
	w.start()

	ownsEvents := false
	if events == nil {
		events = make(chan Event, 1)
		ownsEvents = true
	}

	monCtx, monCancel := context.WithCancel(context.Background())
	mon := newMonitor(handle, logger, extra.ClientName, events, w.rtStalled.Load)
	mon.start(monCtx)

	s := &pipewireSink{
		w:            w,
		mon:          mon,
		monCancel:    monCancel,
		drainFudgeMS: extra.DrainFudgeMS,
		events:       events,
		ownsEvents:   ownsEvents,
	}
	return s, handle.achieved(), nil
}

// pipewireSink is the opened sink driven through the single-owner writer.
type pipewireSink struct {
	w            *writer
	mon          *monitor
	monCancel    context.CancelFunc
	drainFudgeMS int

	events     chan Event
	ownsEvents bool
	eventsOnce sync.Once
}

func (s *pipewireSink) setNextInputRate(ctx context.Context, inputRate int) error {
	if ctx == nil {
		return fmt.Errorf("pipewire: setNextInputRate: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindSetRate
	cmd.ctx = ctx
	cmd.rate = inputRate
	return s.w.submit(ctx, cmd)
}

func (s *pipewireSink) Write(ctx context.Context, chunk engine.AudioChunk) error {
	if ctx == nil {
		return fmt.Errorf("pipewire: Write: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindWrite
	cmd.ctx = ctx
	cmd.pcm = chunk.PCM
	return s.w.submit(ctx, cmd)
}

func (s *pipewireSink) Drain(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("pipewire: Drain: nil ctx")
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

func (s *pipewireSink) Pause(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("pipewire: Pause: nil ctx")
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

func (s *pipewireSink) Resume(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("pipewire: Resume: nil ctx")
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

func (s *pipewireSink) Cancel(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("pipewire: Cancel: nil ctx")
	}
	cmd := s.w.acquireCmd()
	defer s.w.releaseCmd(cmd)
	cmd.kind = cmdKindCancel
	cmd.ctx = ctx
	return s.w.submit(ctx, cmd)
}

// Close stops the monitor first (so no event send can race the channel close
// and no handle access outlives close), then stops the writer (which closes
// the backend handle), then closes a sink-owned events channel.
func (s *pipewireSink) Close() error {
	s.monCancel()
	<-s.mon.Done()
	err := s.w.stop()
	if s.ownsEvents && s.events != nil {
		s.eventsOnce.Do(func() { close(s.events) })
	}
	return err
}

func (s *pipewireSink) Underruns() uint64 {
	if s == nil || s.mon == nil {
		return 0
	}
	return s.mon.Underruns()
}

func (s *pipewireSink) Snapshot() WriterSnapshot {
	if s == nil || s.w == nil {
		return WriterSnapshot{}
	}
	return s.w.Snapshot()
}
