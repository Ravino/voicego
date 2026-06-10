// Package null is a no-op speech engine used for tests and bring-up.
// It produces no audio: Synthesize returns a channel that is closed
// immediately. The Phase 1D integration test exercises the spine
// against this engine without needing a real TTS backend.
package null

import (
	"context"
	"log/slog"

	"voicego/internal/engine"
)

// engineName is the registry key. Exposed as a const so tests can refer to
// it without stringly-typed duplication.
const engineName = "null"

// New is the registered Factory. It builds a no-op Engine with bounds
// 0..100 on every parameter. cfg is accepted but unused beyond the name.
func New(cfg engine.EngineConfig, logger *slog.Logger) (engine.Engine, error) {
	_ = cfg
	_ = logger
	return &nullEngine{}, nil
}

// nullEngine implements engine.Engine with no side effects.
type nullEngine struct{}

func (*nullEngine) Name() string                   { return engineName }
func (*nullEngine) Init(ctx context.Context) error { return nil }
func (*nullEngine) Close() error                   { return nil }
func (*nullEngine) Languages(ctx context.Context) ([]string, error) {
	return []string{"und"}, nil
}

func (*nullEngine) Voices(ctx context.Context, lang string) ([]engine.Voice, error) {
	return []engine.Voice{{Name: "null", Language: "und"}}, nil
}

func (*nullEngine) ParamBounds() engine.ParamBounds {
	return engine.ParamBounds{
		Rate:   engine.Range{Min: 0, Max: 100},
		Pitch:  engine.Range{Min: 0, Max: 100},
		Volume: engine.Range{Min: 0, Max: 100},
	}
}

func (*nullEngine) Normalize(req engine.SynthRequest) engine.SynthRequest {
	return req
}

func (*nullEngine) Capabilities() engine.EngineCaps {
	return engine.EngineCaps{
		SharingMode:  engine.SharingShared,
		Reentrant:    true,
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}
}

// Synthesize returns a channel that closes immediately without emitting any
// chunks. No goroutine is spawned; the channel is created closed.
func (*nullEngine) Synthesize(ctx context.Context, req engine.SynthRequest) (<-chan engine.AudioChunk, error) {
	_ = ctx
	_ = req
	ch := make(chan engine.AudioChunk)
	close(ch)
	return ch, nil
}

func init() {
	engine.Register(engineName, New)
}
