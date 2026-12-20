package jack2

// apisink.go wraps the FROZEN Phase 2 jack2 sink (the internal sink.Sink
// returned by Plugin.Open) behind the v2 pkg/api/sink.Plugin contract
// (SPEC_V2 §2.1, ARCHITECTURE_V2 "Sink interface"). It is a thin in-process
// adapter: it does NOT reimplement any audio logic. The tuned writer
// goroutine, libsamplerate SRC, ringbuffer drain barrier and 0-alloc hot path
// in writer.go / backend_*.go are untouched.
//
// Variant C (per-chunk rate): the v2 AudioChunk carries its own sample_rate.
// SupportsStreamConfigurable reports true; the adapter reads each utterance's
// input rate off its first chunk's Format and, when it differs from the rate
// the sink is currently armed for, retunes the libsamplerate ratio via the
// writer's per-utterance setInputRate hook (setNextInputRate → cmdKindSetRate)
// before the first Write. One open JACK client at the device rate (48000)
// thus serves heterogeneous-rate engines (22050→24000→16000) — no reopen.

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

// APIPlugin adapts the jack2 backend to pkg/api/sink.Plugin. It is the value
// the in-process sink factory hands the dispatcher. The build-tag selection
// of the real-libjack vs stub backend is unchanged: it happens inside the
// wrapped internal Plugin's Open (backend_jack.go vs backend_stub.go).
type APIPlugin struct {
	inner  *Plugin
	logger *slog.Logger

	// mu guards the lifecycle state below (sink, closed, achieved) against
	// concurrent Close/Open and the diagnostic/API accessors. It is not held
	// across a blocking inner Write/Drain/Cancel call.
	mu sync.Mutex

	// sink is set after Open succeeds and cleared by Close; nil before Open
	// and after Close. A Plugin handle is single-use: Open after Close is
	// rejected (the events channel is closed for the plugin's lifetime).
	sink     *jack2Sink
	achieved apisink.AchievedParams
	closed   bool
	// closeDone is closed when the first Close finishes tearing down the
	// sink and closing the events channel. Concurrent Close callers wait on
	// it, so none returns before the channel is closed and they return nil.
	closeDone chan struct{}

	// armedRate is the input rate the sink's resampler is currently armed for,
	// tracked so the adapter only issues a setInputRate when the per-utterance
	// rate actually changes (avoiding a redundant src_reset on a same-rate
	// stream — the writer's own re-arm reset() already covers that case).
	armedRate int
	// streamOpen is true once Write has started a stream and false after Drain
	// completes; it tells the adapter that the next Write begins a new
	// utterance and so must (re)apply the per-utterance input rate.
	streamOpen bool

	// events is the EventSource channel (cap 1), created before Open and
	// returned unchanged for the plugin's lifetime (supervision contract
	// §3.1/§3.2). Closed exactly once by Close, after the sink (monitor and
	// writer) has stopped, so no sender can race the close. Because Open
	// after Close is rejected, the channel is never reused after close.
	events chan Event

	// closedUnderruns retains the final cumulative underrun count after
	// Close clears p.sink, so Diagnostics remains readable post-Close
	// (including the monitor's final shutdown drain).
	closedUnderruns atomic.Uint64

	// convScratch is the reusable destination for F32LE→S16LE normalization
	// (ADR-0007 §2.5). Guarded by mu: Write converts under mu before handing
	// the normalized S16LE PCM to the internal writer synchronously.
	convScratch []byte
}

// NewAPIPlugin constructs the pkg/api/sink adapter around a jack2 Plugin with
// the given logger. The factory uses this; tests may construct directly.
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

// Events implements the optional EventSource extension (supervision contract
// §3.1): it returns the same buffered channel before and after Open. The
// monitor is the sole sender; Close closes it after stopping the sink.
func (p *APIPlugin) Events() <-chan Event {
	if p == nil {
		return nil
	}
	return p.events
}

// Info implements pkg/api/sink.Plugin. Before Open the Achieved fields are
// zero; after Open they report the JACK-negotiated geometry.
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

// SupportsStreamConfigurable implements pkg/api/sink.Plugin. The JACK sink
// resamples per stream via libsamplerate, so it accepts a per-chunk input rate
// (Variant C).
func (p *APIPlugin) SupportsStreamConfigurable() bool { return true }

// Open implements pkg/api/sink.Plugin. It opens the wrapped internal JACK sink
// at the device (output) rate carried in cfg.Format, recording the achieved
// geometry on Info(). Calling Open twice is a programming error.
func (p *APIPlugin) Open(ctx context.Context, cfg apisink.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return fmt.Errorf("jack2: Open after Close")
	}
	if p.sink != nil {
		return fmt.Errorf("jack2: Open called twice")
	}
	if err := validateAPIConfig(cfg.Format); err != nil {
		return err
	}
	// The internal JACK pipeline consumes mono S16LE (SRC → stereo float32
	// ring); F32LE chunks are normalized in Write before they reach it.
	pcm := intsink.PCMFormat{
		SampleRate:   cfg.Format.SampleRate,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}
	s, achieved, err := p.inner.openWithEvents(ctx, intsink.OutputConfig{Name: cfg.Name, Extra: cfg.Extra}, pcm, p.events)
	if err != nil {
		return err
	}
	js, ok := s.(*jack2Sink)
	if !ok {
		// Defensive: the inner Plugin always returns *jack2Sink. Close the
		// handle we just opened rather than leak it.
		_ = s.Close()
		return fmt.Errorf("jack2: internal sink type %T is not *jack2Sink", s)
	}
	p.sink = js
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

// Write implements pkg/api/sink.Plugin. On the first chunk of a new utterance
// it applies the chunk's per-stream input rate (Variant C) before handing the
// PCM to the tuned writer path. The chunk PCM is not retained past this call.
func (p *APIPlugin) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("jack2: Write before Open")
	}
	if len(chunk.PCM) == 0 {
		// Event-only marker: accepted, no audio and no stream-state change.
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
		// New utterance: (re)arm the per-stream input rate if it differs from
		// the rate the resampler is currently armed for. The writer applies it
		// (setInputRate, which implies src_reset) in its stream-start branch
		// before the first process(); a same-rate utterance is left to the
		// writer's own per-utterance reset(). The rate is set BEFORE the Write
		// so the writer goroutine sees pendingRate when it runs the !streaming
		// re-arm for this chunk.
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

// Drain implements pkg/api/sink.Plugin. It ends the current utterance so the
// next Write re-applies the per-stream rate, then delegates to the tuned JACK
// drain barrier.
func (p *APIPlugin) Drain(ctx context.Context) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("jack2: Drain before Open")
	}
	p.streamOpen = false
	p.mu.Unlock()
	return s.Drain(ctx)
}

// Cancel implements pkg/api/sink.Plugin. Cancel-side counterpart to Drain
// (Drain waits for completion; Cancel discards). The adapter clears
// streamOpen FIRST so the next Write will re-arm the per-stream input rate
// (mirroring the Drain order), then delegates to the inner sink which
// submits cmdKindCancel to the writer goroutine for the SPSC-safe
// JACK-side teardown (see writer.go cmdKindCancel for the full ordering).
func (p *APIPlugin) Cancel(ctx context.Context) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("jack2: Cancel before Open")
	}
	p.streamOpen = false
	p.mu.Unlock()
	return s.Cancel(ctx)
}

// Pause implements the optional pkg/api/sink.PauseController extension: it
// submits cmdKindPause to the writer goroutine, which toggles the RT paused
// atomic gate without resetting the resampler, streaming/prefill state or the
// utterance-frame tally. Idempotent; a no-op when no stream is active.
func (p *APIPlugin) Pause(ctx context.Context) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("jack2: Pause before Open")
	}
	p.mu.Unlock()
	return s.Pause(ctx)
}

// Resume implements the optional pkg/api/sink.PauseController extension: it
// submits cmdKindResume to clear the RT paused gate; the callback resumes
// reading from the same ring read pointer (sample-exact). Idempotent.
func (p *APIPlugin) Resume(ctx context.Context) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("jack2: Resume before Open")
	}
	p.mu.Unlock()
	return s.Resume(ctx)
}

// Close implements pkg/api/sink.Plugin. Idempotent: the first caller stops the
// monitor and writer (which joins libjack's threads), clears the sink
// reference, and closes the events channel exactly once after the sink has
// stopped so no send can race the close. Concurrent callers wait for that
// teardown and then return nil. Open after Close is rejected.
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

// Underruns returns the cumulative count of JACK RT underruns drained by
// the monitor since Open (including the final shutdown drain after Close).
// This is the optional Diagnostics extension: Underruns() uint64; it does
// not change the required Plugin method set. Safe for concurrent calls and
// allocation-free.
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

// NanScrubbed returns the cumulative count of samples replaced by the
// STEP S clamp (NaN, ±Inf, out-of-[-1,+1]) since the sink was opened.
// Diagnostic accessor for the BUG 1 cancel-storm verification probe;
// the writer goroutine increments through an atomic so the read is safe
// from any goroutine.
func (p *APIPlugin) NanScrubbed() uint64 {
	p.mu.Lock()
	s := p.sink
	p.mu.Unlock()
	if s == nil || s.w == nil {
		return 0
	}
	return s.w.nanScrubbed.Load()
}

// Snapshot returns the writer-side diagnostic state for wedge localisation
// (BUG 2, 2026-06-05).
func (p *APIPlugin) Snapshot() WriterSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sink == nil || p.sink.w == nil {
		return WriterSnapshot{}
	}
	return p.sink.w.Snapshot()
}

// validateAPIConfig enforces the v1.2 PCM contract at Open: mono S16LE or
// F32LE with a positive rate. Unknown encodings/channels/rates are rejected
// with ErrFormatMismatch (never silently coerced to S16LE).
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

// toEngineFormat maps a VALIDATED host-side types.SampleFormat to the FROZEN
// engine.SampleFormat. Unknown values return ErrFormatMismatch rather than
// defaulting to S16LE.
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

// Compile-time assertions that the adapter satisfies the v2 sink contract.
var _ apisink.Plugin = (*APIPlugin)(nil)
var _ apisink.Diagnostics = (*APIPlugin)(nil)
var _ apisink.EventSource = (*APIPlugin)(nil)
var _ apisink.PauseController = (*APIPlugin)(nil)
