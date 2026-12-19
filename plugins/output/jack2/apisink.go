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

	// set after Open succeeds.
	sink     *jack2Sink
	achieved apisink.AchievedParams

	// armedRate is the input rate the sink's resampler is currently armed for,
	// tracked so the adapter only issues a setInputRate when the per-utterance
	// rate actually changes (avoiding a redundant src_reset on a same-rate
	// stream — the writer's own re-arm reset() already covers that case).
	armedRate int
	// streamOpen is true once Write has started a stream and false after Drain
	// completes; it tells the adapter that the next Write begins a new
	// utterance and so must (re)apply the per-utterance input rate.
	streamOpen bool
}

// NewAPIPlugin constructs the pkg/api/sink adapter around a jack2 Plugin with
// the given logger. The factory uses this; tests may construct directly.
func NewAPIPlugin(logger *slog.Logger) *APIPlugin {
	if logger == nil {
		logger = slog.Default()
	}
	return &APIPlugin{inner: NewPlugin(logger), logger: logger}
}

// Info implements pkg/api/sink.Plugin. Before Open the Achieved fields are
// zero; after Open they report the JACK-negotiated geometry.
func (p *APIPlugin) Info() apisink.Info {
	return apisink.Info{
		Name:     sinkName,
		Caps:     apisink.Caps{StreamConfigurable: true},
		Achieved: p.achieved,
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
	if p.sink != nil {
		return fmt.Errorf("jack2: Open called twice")
	}
	pcm := intsink.PCMFormat{
		SampleRate:   cfg.Format.SampleRate,
		Channels:     cfg.Format.Channels,
		SampleFormat: toEngineFormat(cfg.Format.SampleFormat),
	}
	s, achieved, err := p.inner.Open(ctx, intsink.OutputConfig{Name: cfg.Name, Extra: cfg.Extra}, pcm)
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
	if p.sink == nil {
		return fmt.Errorf("jack2: Write before Open")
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
			if err := p.sink.setNextInputRate(ctx, r); err != nil {
				return err
			}
			p.armedRate = r
		}
		p.streamOpen = true
	}
	return p.sink.Write(ctx, engine.AudioChunk{PCM: chunk.PCM})
}

// Drain implements pkg/api/sink.Plugin. It ends the current utterance so the
// next Write re-applies the per-stream rate, then delegates to the tuned JACK
// drain barrier.
func (p *APIPlugin) Drain(ctx context.Context) error {
	if p.sink == nil {
		return fmt.Errorf("jack2: Drain before Open")
	}
	p.streamOpen = false
	return p.sink.Drain(ctx)
}

// Cancel implements pkg/api/sink.Plugin. Cancel-side counterpart to Drain
// (Drain waits for completion; Cancel discards). The adapter clears
// streamOpen FIRST so the next Write will re-arm the per-stream input rate
// (mirroring the Drain order), then delegates to the inner sink which
// submits cmdKindCancel to the writer goroutine for the SPSC-safe
// JACK-side teardown (see writer.go cmdKindCancel for the full ordering).
func (p *APIPlugin) Cancel(ctx context.Context) error {
	if p.sink == nil {
		return fmt.Errorf("jack2: Cancel before Open")
	}
	p.streamOpen = false
	return p.sink.Cancel(ctx)
}

// Close implements pkg/api/sink.Plugin. Idempotent.
func (p *APIPlugin) Close() error {
	if p.sink == nil {
		return nil
	}
	return p.sink.Close()
}

// Underruns returns the cumulative count of JACK RT underruns drained by
// the monitor since Open (including the final shutdown drain after Close).
// This is the optional Diagnostics extension: Underruns() uint64; it does
// not change the required Plugin method set. Safe for concurrent calls and
// allocation-free.
func (p *APIPlugin) Underruns() uint64 {
	if p == nil || p.sink == nil {
		return 0
	}
	return p.sink.Underruns()
}

// NanScrubbed returns the cumulative count of samples replaced by the
// STEP S clamp (NaN, ±Inf, out-of-[-1,+1]) since the sink was opened.
// Diagnostic accessor for the BUG 1 cancel-storm verification probe;
// the writer goroutine increments through an atomic so the read is safe
// from any goroutine.
func (p *APIPlugin) NanScrubbed() uint64 {
	if p.sink == nil {
		return 0
	}
	return p.sink.w.nanScrubbed.Load()
}

// Snapshot returns the writer-side diagnostic state for wedge localisation
// (BUG 2, 2026-06-05).
func (p *APIPlugin) Snapshot() WriterSnapshot {
	if p.sink == nil {
		return WriterSnapshot{}
	}
	return p.sink.w.Snapshot()
}

// toEngineFormat maps the host-side types.SampleFormat to the FROZEN
// engine.SampleFormat the internal sink contract uses. The iota values match
// (FormatS16LE=0, FormatF32LE=1), so this is a 1:1 mapping; the explicit
// switch keeps it honest if either enum ever diverges.
func toEngineFormat(f types.SampleFormat) engine.SampleFormat {
	switch f {
	case types.FormatF32LE:
		return engine.FormatF32LE
	default:
		return engine.FormatS16LE
	}
}

// Compile-time assertion that the adapter satisfies the v2 sink contract.
var _ apisink.Plugin = (*APIPlugin)(nil)
var _ apisink.Diagnostics = (*APIPlugin)(nil)
