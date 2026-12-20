package pipewire

// apisink.go adapts the native PipeWire sink backend to the v2
// pkg/api/sink.Plugin contract. The build-tag selection of the real
// dlopen'd libpipewire backend vs the pure-Go stub happens inside the
// wrapped Plugin's Open (backend_pipewire.go vs backend_stub.go).
//
// Variant C (per-chunk rate): SupportsStreamConfigurable reports true. The
// device stream is opened once at the configured device rate (extraConfig.Rate,
// default 48000). The adapter reads each utterance's input rate off its first
// chunk and retunes the resampler before the first Write, so heterogeneous-rate
// engines share one open PipeWire stream without reopening.

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"voicego/internal/engine"
	intsink "voicego/internal/sink"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// APIPlugin implements pkg/api/sink.Plugin plus the optional Diagnostics,
// EventSource, PauseController and Prober extensions.
type APIPlugin struct {
	inner  *Plugin
	logger *slog.Logger

	// mu guards lifecycle state against concurrent Close/Open and accessors.
	// It is not held across blocking inner Write/Drain/Cancel calls, but is
	// held across Snapshot so the backend handle cannot be closed underneath
	// the diagnostics read.
	mu sync.Mutex

	sink      *pipewireSink
	achieved  apisink.AchievedParams
	closed    bool
	closeDone chan struct{}

	// armedRate is the input rate the resampler is currently armed for;
	// streamOpen is true between the first Write of an utterance and its
	// terminal Drain/Cancel. Both guarded by mu.
	armedRate  int
	streamOpen bool

	// events is the EventSource channel (cap 1), created before Open and
	// closed exactly once by Close after the sink has stopped.
	events chan Event

	// closedUnderruns retains the final cumulative underrun count so
	// Diagnostics stays readable post-Close.
	closedUnderruns atomic.Uint64

	// convScratch is the reusable destination for F32LE→S16LE normalization
	// (guarded by mu).
	convScratch []byte
}

// NewAPIPlugin constructs the pkg/api/sink adapter with the given logger.
func NewAPIPlugin(logger *slog.Logger) *APIPlugin {
	if logger == nil {
		logger = slog.Default()
	}
	return &APIPlugin{
		inner:     NewPlugin(logger),
		logger:    logger,
		events:    make(chan Event, 1),
		closeDone: make(chan struct{}),
	}
}

// Events implements the optional EventSource extension. It returns the same
// buffered channel before and after Open; the monitor is the sole sender and
// Close closes it after the sink stops.
func (p *APIPlugin) Events() <-chan Event {
	if p == nil {
		return nil
	}
	return p.events
}

// Probe implements the optional Prober extension. It is cheap,
// side-effect-free, context-cancellable and does not open a stream. The
// default stub build returns an error wrapping apisink.ErrUnavailable; the
// real build checks dlopen of libpipewire-0.3.so.0 and daemon reachability.
// (Prober takes no Config, so a configured target node is validated at Open,
// not here.)
func (p *APIPlugin) Probe(ctx context.Context) error {
	if p == nil || p.inner == nil {
		return fmt.Errorf("pipewire: nil plugin")
	}
	return p.inner.probe(ctx)
}

// Info implements apisink.Plugin.
func (p *APIPlugin) Info() apisink.Info {
	p.mu.Lock()
	achieved := p.achieved
	p.mu.Unlock()
	return apisink.Info{
		Name:     sinkName,
		Caps:     apisink.Caps{StreamConfigurable: true, EventSource: true, Pausable: true},
		Achieved: achieved,
	}
}

// SupportsStreamConfigurable implements apisink.Plugin.
func (p *APIPlugin) SupportsStreamConfigurable() bool { return true }

// Open implements apisink.Plugin.
func (p *APIPlugin) Open(ctx context.Context, cfg apisink.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return fmt.Errorf("pipewire: Open after Close")
	}
	if p.sink != nil {
		return fmt.Errorf("pipewire: Open called twice")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateAPIConfig(cfg.Format); err != nil {
		return err
	}
	pcm := intsink.PCMFormat{
		SampleRate:   cfg.Format.SampleRate,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}
	extra := cfg.Extra
	if extra == nil {
		extra = map[string]any{}
	}
	s, achieved, err := p.inner.openWithEvents(ctx, intsink.OutputConfig{Name: cfg.Name, Extra: extra}, pcm, p.events)
	if err != nil {
		return err
	}
	p.sink = s
	p.armedRate = cfg.Format.SampleRate
	p.achieved = apisink.AchievedParams{
		PeriodFrames:    achieved.PeriodFrames,
		BufferFrames:    achieved.BufferFrames,
		SampleRate:      achieved.SampleRate,
		Channels:        achieved.Channels,
		BackendResample: achieved.BackendResample,
	}
	return nil
}

// Write implements apisink.Plugin. Empty chunks are accepted as event markers
// (no-op). F32LE input is normalized to S16LE via internal/sink helpers; the
// first chunk of an utterance applies its per-stream rate (Variant C).
func (p *APIPlugin) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("pipewire: Write before Open")
	}
	if len(chunk.PCM) == 0 {
		p.mu.Unlock()
		return nil
	}
	pcm, err := intsink.NormalizeMonoPCM(p.convScratch, chunk.PCM, chunk.Format)
	if err != nil {
		p.mu.Unlock()
		return fmt.Errorf("%w: %w", ErrFormatMismatch, err)
	}
	if chunk.Format.SampleFormat == types.FormatF32LE {
		p.convScratch = pcm
	}
	if !p.streamOpen {
		if r := chunk.Format.SampleRate; r > 0 && r != p.armedRate {
			if err := s.setNextInputRate(ctx, r); err != nil {
				p.mu.Unlock()
				return err
			}
			p.armedRate = r
		}
		p.streamOpen = true
	}
	p.mu.Unlock()
	return s.Write(ctx, engine.AudioChunk{PCM: pcm})
}

// Drain implements apisink.Plugin.
func (p *APIPlugin) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("pipewire: Drain before Open")
	}
	p.streamOpen = false
	p.mu.Unlock()
	return s.Drain(ctx)
}

// Cancel implements apisink.Plugin.
func (p *APIPlugin) Cancel(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("pipewire: Cancel before Open")
	}
	p.streamOpen = false
	p.mu.Unlock()
	return s.Cancel(ctx)
}

// Pause implements the optional PauseController extension.
func (p *APIPlugin) Pause(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("pipewire: Pause before Open")
	}
	p.mu.Unlock()
	return s.Pause(ctx)
}

// Resume implements the optional PauseController extension.
func (p *APIPlugin) Resume(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("pipewire: Resume before Open")
	}
	p.mu.Unlock()
	return s.Resume(ctx)
}

// Close implements apisink.Plugin. Idempotent; concurrent callers wait for
// the first teardown and return nil. Closes the events channel once after the
// sink (monitor + writer) has stopped.
func (p *APIPlugin) Close() error {
	p.mu.Lock()
	if p.closed {
		done := p.closeDone
		p.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	p.closed = true
	s := p.sink
	p.sink = nil
	p.convScratch = nil
	p.mu.Unlock()

	var err error
	if s != nil {
		err = s.Close()
		p.closedUnderruns.Store(s.Underruns())
	}
	if p.events != nil {
		close(p.events)
	}
	if p.closeDone != nil {
		close(p.closeDone)
	}
	return err
}

// Underruns implements the optional Diagnostics extension: cumulative RT
// underrun count since Open (including the monitor's final shutdown drain and
// post-Close reads). Safe for concurrent calls and allocation-free.
func (p *APIPlugin) Underruns() uint64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	s := p.sink
	p.mu.Unlock()
	if s == nil {
		return p.closedUnderruns.Load()
	}
	return s.Underruns()
}

// Snapshot returns writer-side diagnostic state. p.mu is held across the
// snapshot (as in JACK) so Close cannot tear down and free the C handle while
// readSpace reads it.
func (p *APIPlugin) Snapshot() WriterSnapshot {
	if p == nil {
		return WriterSnapshot{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sink == nil {
		return WriterSnapshot{}
	}
	return p.sink.Snapshot()
}

func validateAPIConfig(f types.PCMFormat) error {
	if _, err := toEngineFormat(f.SampleFormat); err != nil {
		return err
	}
	if f.Channels != 1 {
		return fmt.Errorf("%w: channels must be 1 (mono), got %d", ErrFormatMismatch, f.Channels)
	}
	if f.SampleRate <= 0 {
		return fmt.Errorf("%w: invalid sample rate %d", ErrFormatMismatch, f.SampleRate)
	}
	return nil
}

func toEngineFormat(f types.SampleFormat) (engine.SampleFormat, error) {
	switch f {
	case types.FormatS16LE:
		return engine.FormatS16LE, nil
	case types.FormatF32LE:
		return engine.FormatF32LE, nil
	default:
		return 0, fmt.Errorf("%w: unknown sample format %d", ErrFormatMismatch, uint8(f))
	}
}

var _ apisink.Plugin = (*APIPlugin)(nil)
var _ apisink.Diagnostics = (*APIPlugin)(nil)
var _ apisink.EventSource = (*APIPlugin)(nil)
var _ apisink.PauseController = (*APIPlugin)(nil)
var _ apisink.Prober = (*APIPlugin)(nil)
