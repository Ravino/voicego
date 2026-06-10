// Package null is a no-op audio sink used for tests and bring-up.
// Write discards chunks, Drain returns nil immediately, Close is idempotent.
// Open validates that the requested PCMFormat.SampleFormat is one of the
// two formats Phase 1 supports — this is the contract sanity check
// required by DESIGN_PHASE1 §3.
package null

import (
	"context"
	"errors"
	stdfmt "fmt"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// sinkName is the registry key.
const sinkName = "null"

// ErrUnsupportedFormat is returned by Open when the requested PCMFormat
// SampleFormat is not one Phase 1 supports.
var ErrUnsupportedFormat = errors.New("output/null: unsupported sample format")

// Plugin is the registered sink.Plugin for the null backend.
type Plugin struct{}

// Name returns the sink identifier.
func (*Plugin) Name() string { return sinkName }

// Open returns a no-op Sink configured for the given PCM format. It returns
// ErrUnsupportedFormat (wrapped) if pcm.SampleFormat isn't one Phase 1
// supports — this validates the engine/sink format contract.
//
// The returned AchievedParams reports the requested PCMFormat verbatim:
// the null sink has no real backend to negotiate with, so the honest
// answer is "we accept whatever you asked for". See DESIGN_PHASE2.md §1.4.
func (*Plugin) Open(ctx context.Context, cfg sink.OutputConfig, pcm sink.PCMFormat) (sink.Sink, sink.AchievedParams, error) {
	_ = ctx
	_ = cfg
	switch pcm.SampleFormat {
	case engine.FormatS16LE, engine.FormatF32LE:
	default:
		return nil, sink.AchievedParams{}, stdfmt.Errorf("%w: %d", ErrUnsupportedFormat, pcm.SampleFormat)
	}
	return &nullSink{}, sink.AchievedParams{
		PeriodFrames:    0,
		BufferFrames:    0,
		SampleRate:      pcm.SampleRate,
		Channels:        pcm.Channels,
		BackendResample: false,
	}, nil
}

// nullSink implements sink.Sink with no side effects.
type nullSink struct{}

func (*nullSink) Write(ctx context.Context, chunk engine.AudioChunk) error {
	_ = ctx
	_ = chunk
	return nil
}

func (*nullSink) Drain(ctx context.Context) error {
	_ = ctx
	return nil
}

// Cancel is a no-op for the null sink: there is no in-flight buffer to
// discard. Implements the sink.Sink contract addition for cancel-side
// teardown (BUG 1 fix, 2026-06-04).
func (*nullSink) Cancel(ctx context.Context) error {
	_ = ctx
	return nil
}

func (*nullSink) Close() error { return nil }

func init() {
	sink.Register(sinkName, &Plugin{})
}
