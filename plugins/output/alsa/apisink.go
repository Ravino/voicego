package alsa

// apisink.go wraps the FROZEN Phase 2 ALSA sink (the internal sink.Sink
// returned by Plugin.Open) behind the v2 pkg/api/sink.Plugin contract
// (SPEC_V2 §2.1). It is a thin in-process adapter: it reimplements NO audio
// logic. The tuned writer goroutine (snd_pcm_wait / snd_pcm_drain / 3×buffer
// silence-pad / −3 dB headroom / prepare-on-reuse / xrun recovery) in writer.go
// and backend_*.go is untouched; the Variant C resample is a separate
// front-stage (src*.go) that feeds device-rate PCM into that path.
//
// Variant C (per-chunk rate): SupportsStreamConfigurable reports true. The
// device is opened ONCE at the device rate (cfg.Format); the adapter reads each
// utterance's input rate off its first chunk's Format and, when it differs from
// the rate the front-stage is currently armed for, retunes libsamplerate via
// the writer's per-utterance setInputRate hook before the first Write. One ALSA
// handle thus serves any input rate with NO per-utterance PCM reconfigure.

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

// APIPlugin adapts the ALSA backend to pkg/api/sink.Plugin. The build-tag
// selection of the real-libasound vs stub backend is unchanged: it happens
// inside the wrapped internal Plugin's Open (backend_alsa.go vs
// backend_stub.go), as does the resampler selection (src_real.go vs src_stub.go).
type APIPlugin struct {
	inner  *Plugin
	logger *slog.Logger

	// mu guards the lifecycle state below (sink, closed, achieved) against
	// concurrent Close/Open and the diagnostic/API accessors. It is not held
	// across a blocking inner Write/Drain/Cancel call.
	mu sync.Mutex

	// sink is set after Open succeeds and cleared by Close; nil before Open
	// and after Close. A Plugin handle is single-use: Open after Close is
	// rejected.
	sink     *alsaSink
	achieved apisink.AchievedParams
	closed   bool
	// closeDone is closed when the first Close finishes tearing down the
	// sink. Concurrent Close callers wait on it and then return nil.
	closeDone chan struct{}

	armedRate  int
	streamOpen bool

	// closedUnderruns retains the final cumulative underrun count after
	// Close clears p.sink, so Diagnostics remains readable post-Close.
	closedUnderruns atomic.Uint64

	// convScratch is the reusable destination for F32LE→S16LE normalization
	// (ADR-0007 §2.5). Guarded by mu: Write converts under mu before handing
	// the normalized S16LE PCM to the internal writer synchronously.
	convScratch []byte
}

// NewAPIPlugin constructs the pkg/api/sink adapter around an ALSA Plugin.
func NewAPIPlugin(logger *slog.Logger) *APIPlugin {
	if logger == nil {
		logger = slog.Default()
	}
	return &APIPlugin{inner: NewPlugin(logger), logger: logger, closeDone: make(chan struct{})}
}

// Info implements pkg/api/sink.Plugin.
func (p *APIPlugin) Info() apisink.Info {
	p.mu.Lock()
	achieved := p.achieved
	p.mu.Unlock()
	return apisink.Info{
		Name:     sinkName,
		Caps:     apisink.Caps{StreamConfigurable: true, Pausable: true},
		Achieved: achieved,
	}
}

// SupportsStreamConfigurable implements pkg/api/sink.Plugin. The ALSA sink
// resamples per stream via the libsamplerate front-stage, so it accepts a
// per-chunk input rate (Variant C) on one open device handle.
func (p *APIPlugin) SupportsStreamConfigurable() bool { return true }

// Open implements pkg/api/sink.Plugin. It opens the wrapped internal ALSA sink
// at the device rate carried in cfg.Format and records the achieved geometry.
func (p *APIPlugin) Open(ctx context.Context, cfg apisink.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return fmt.Errorf("alsa: Open after Close")
	}
	if p.sink != nil {
		return fmt.Errorf("alsa: Open called twice")
	}
	if err := validateAPIConfig(cfg.Format); err != nil {
		return err
	}
	// The inner ALSA writer pipeline is S16LE; F32LE chunks are normalized by
	// Write before they reach it. The device is opened at the requested rate/
	// mono geometry exactly as before (achieved/headroom/resampler unchanged).
	pcm := intsink.PCMFormat{
		SampleRate:   cfg.Format.SampleRate,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}
	// Carry the device string + ALSA tuning keys through to the internal Open.
	extra := cfg.Extra
	if extra == nil {
		extra = map[string]any{}
	}
	s, achieved, err := p.inner.Open(ctx, intsink.OutputConfig{Name: cfg.Name, Extra: extra}, pcm)
	if err != nil {
		return err
	}
	as, ok := s.(*alsaSink)
	if !ok {
		_ = s.Close()
		return fmt.Errorf("alsa: internal sink type %T is not *alsaSink", s)
	}
	p.sink = as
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
		return fmt.Errorf("alsa: Write before Open")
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
// next Write re-applies the per-stream rate, then delegates to the tuned ALSA
// drain (resampler tail flush → silence-pad → snd_pcm_drain).
func (p *APIPlugin) Drain(ctx context.Context) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("alsa: Drain before Open")
	}
	p.streamOpen = false
	p.mu.Unlock()
	return s.Drain(ctx)
}

// Cancel implements pkg/api/sink.Plugin. Cancel-side counterpart to Drain
// — discards in-flight audio via snd_pcm_drop instead of waiting for it to
// play out, resets the resampler, and arms needsPrepare so the next Write
// re-prepares the PCM cleanly (BUG 1 fix, 2026-06-04). Clears streamOpen
// mirroring the Drain order so the next Write re-applies the per-stream
// input rate.
func (p *APIPlugin) Cancel(ctx context.Context) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("alsa: Cancel before Open")
	}
	p.streamOpen = false
	p.mu.Unlock()
	return s.Cancel(ctx)
}

// Pause implements the optional pkg/api/sink.PauseController extension: it
// submits cmdKindPause to the pinned writer goroutine so the backend can pause
// its clock (or drop and re-arm for continuation) without touching the open
// stream state. Idempotent; a no-op when no stream is active.
func (p *APIPlugin) Pause(ctx context.Context) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("alsa: Pause before Open")
	}
	p.mu.Unlock()
	return s.Pause(ctx)
}

// Resume implements the optional pkg/api/sink.PauseController extension: it
// submits cmdKindResume to the pinned writer goroutine, continuing a paused
// stream from its retained position (or cleanly after a fallback drop).
// Idempotent; a no-op when not paused.
func (p *APIPlugin) Resume(ctx context.Context) error {
	p.mu.Lock()
	s := p.sink
	if s == nil {
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return ErrSinkClosed
		}
		return fmt.Errorf("alsa: Resume before Open")
	}
	p.mu.Unlock()
	return s.Resume(ctx)
}

// Close implements pkg/api/sink.Plugin. Idempotent: the first caller stops the
// writer and clears the sink reference; concurrent/later callers wait for that
// teardown and return nil. Open after Close is rejected.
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
	if p.closeDone != nil {
		close(p.closeDone)
	}
	return err
}

// Underruns returns the cumulative count of ALSA write-path underruns
// (-EPIPE) since Open. This is the optional Diagnostics extension
// (Underruns() uint64); it does not change the required Plugin method set.
// Safe for concurrent calls and allocation-free.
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

var _ apisink.Plugin = (*APIPlugin)(nil)
var _ apisink.Diagnostics = (*APIPlugin)(nil)
var _ apisink.PauseController = (*APIPlugin)(nil)
