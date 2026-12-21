package null

// apisink.go exposes the null sink behind the v2 pkg/api/sink.Plugin contract
// (SPEC_V2 §2.1). The null sink is format-agnostic: it discards all PCM,
// reports StreamConfigurable=true (it accepts any per-chunk rate without
// reconfigure), and is the format-agnostic integration-test sink. Open records
// the requested device geometry as the achieved geometry (the honest "no
// backend to negotiate with" answer).

import (
	"context"
	"sync/atomic"

	apisink "voicego/pkg/api/sink"
)

// APIPlugin is the pkg/api/sink.Plugin form of the null sink. It also
// implements the optional PauseController extension as a no-op so the host
// pause/resume path is exercised without audio hardware, and the additive
// pkg/api/sink.Endpoint extension as an unbounded shared endpoint (ADR-0016):
// every stream is an independent no-op and streams never interact.
type APIPlugin struct {
	achieved apisink.AchievedParams
	streams  atomic.Uint64
}

// NewAPIPlugin constructs the adapter. The null sink ignores the logger.
func NewAPIPlugin() *APIPlugin { return &APIPlugin{} }

// Info implements pkg/api/sink.Plugin.
func (p *APIPlugin) Info() apisink.Info {
	return apisink.Info{
		Name: sinkName,
		Caps: apisink.Caps{
			StreamConfigurable: true,
			Pausable:           true,
			Concurrency:        apisink.ConcurrencyShared,
			MaxStreams:         0, // unbounded
		},
		Achieved: p.achieved,
	}
}

// SupportsStreamConfigurable implements pkg/api/sink.Plugin. The null sink
// discards PCM, so it trivially accepts any per-chunk rate.
func (p *APIPlugin) SupportsStreamConfigurable() bool { return true }

// Open implements pkg/api/sink.Plugin. It accepts both v1.2 formats (S16LE and
// F32LE, discarding the bytes without conversion) as well as any other
// geometry, and records the requested geometry verbatim as the achieved
// geometry.
func (p *APIPlugin) Open(_ context.Context, cfg apisink.Config) error {
	p.achieved = apisink.AchievedParams{
		SampleRate: cfg.Format.SampleRate,
		Channels:   cfg.Format.Channels,
	}
	return nil
}

// Write implements pkg/api/sink.Plugin (discards).
func (p *APIPlugin) Write(context.Context, apisink.AudioChunk) error { return nil }

// Drain implements pkg/api/sink.Plugin (no-op).
func (p *APIPlugin) Drain(context.Context) error { return nil }

// Cancel implements pkg/api/sink.Plugin. No-op for the null sink — there is
// no in-flight buffer to discard.
func (p *APIPlugin) Cancel(context.Context) error { return nil }

// Pause implements the optional pkg/api/sink.PauseController extension as a
// no-op: the null sink has no playback clock or queued audio to freeze.
func (p *APIPlugin) Pause(context.Context) error { return nil }

// Resume implements the optional pkg/api/sink.PauseController extension as a
// no-op, matching Pause.
func (p *APIPlugin) Resume(context.Context) error { return nil }

// Close implements pkg/api/sink.Plugin (idempotent no-op).
func (p *APIPlugin) Close() error { return nil }

// OpenEndpoint implements pkg/api/sink.Endpoint. The null endpoint has no
// shared resources beyond the recorded achieved geometry.
func (p *APIPlugin) OpenEndpoint(ctx context.Context, cfg apisink.Config) error {
	return p.Open(ctx, cfg)
}

// OpenStream implements pkg/api/sink.Endpoint. Each returned stream is an
// independent no-op; the endpoint is unbounded shared concurrency.
func (p *APIPlugin) OpenStream(_ context.Context, cfg apisink.StreamConfig) (apisink.Stream, error) {
	p.streams.Add(1)
	return &nullStream{id: cfg.StreamID}, nil
}

// CloseEndpoint implements pkg/api/sink.Endpoint (idempotent no-op).
func (p *APIPlugin) CloseEndpoint(context.Context) error { return p.Close() }

// StreamsOpened reports how many streams OpenStream has created (test aid).
func (p *APIPlugin) StreamsOpened() uint64 { return p.streams.Load() }

// nullStream is one independent no-op playback stream.
type nullStream struct {
	id uint64
}

func (s *nullStream) Write(context.Context, apisink.AudioChunk) error { return nil }
func (s *nullStream) Drain(context.Context) error                     { return nil }
func (s *nullStream) Cancel(context.Context) error                    { return nil }
func (s *nullStream) Close(context.Context) error                     { return nil }
func (s *nullStream) Pause(context.Context) error                     { return nil }
func (s *nullStream) Resume(context.Context) error                    { return nil }
func (s *nullStream) Underruns() uint64                               { return 0 }

var _ apisink.Plugin = (*APIPlugin)(nil)
var _ apisink.PauseController = (*APIPlugin)(nil)
var _ apisink.Endpoint = (*APIPlugin)(nil)
var _ apisink.Stream = (*nullStream)(nil)
var _ apisink.PausableStream = (*nullStream)(nil)
var _ apisink.StreamDiagnostics = (*nullStream)(nil)
