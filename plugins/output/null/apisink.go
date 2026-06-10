package null

// apisink.go exposes the null sink behind the v2 pkg/api/sink.Plugin contract
// (SPEC_V2 §2.1). The null sink is format-agnostic: it discards all PCM,
// reports StreamConfigurable=true (it accepts any per-chunk rate without
// reconfigure), and is the format-agnostic integration-test sink. Open records
// the requested device geometry as the achieved geometry (the honest "no
// backend to negotiate with" answer).

import (
	"context"

	apisink "voicego/pkg/api/sink"
)

// APIPlugin is the pkg/api/sink.Plugin form of the null sink.
type APIPlugin struct {
	achieved apisink.AchievedParams
}

// NewAPIPlugin constructs the adapter. The null sink ignores the logger.
func NewAPIPlugin() *APIPlugin { return &APIPlugin{} }

// Info implements pkg/api/sink.Plugin.
func (p *APIPlugin) Info() apisink.Info {
	return apisink.Info{
		Name:     sinkName,
		Caps:     apisink.Caps{StreamConfigurable: true},
		Achieved: p.achieved,
	}
}

// SupportsStreamConfigurable implements pkg/api/sink.Plugin. The null sink
// discards PCM, so it trivially accepts any per-chunk rate.
func (p *APIPlugin) SupportsStreamConfigurable() bool { return true }

// Open implements pkg/api/sink.Plugin. It accepts any format and records the
// requested geometry verbatim as the achieved geometry.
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

// Close implements pkg/api/sink.Plugin (idempotent no-op).
func (p *APIPlugin) Close() error { return nil }

var _ apisink.Plugin = (*APIPlugin)(nil)
