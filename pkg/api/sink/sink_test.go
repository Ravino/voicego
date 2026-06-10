package sink_test

import (
	"context"
	"errors"
	"testing"

	"voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// mockSink proves the sink.Plugin interface is implementable AND can express
// the full FROZEN Phase 2 sink behaviour: per-stream input rate (the
// StreamConfigurable capability), per-chunk format on AudioChunk, device /
// period / buffer config, and the backend-negotiated AchievedParams.
type mockSink struct {
	opened       bool
	closed       bool
	streamConfig bool
	achieved     sink.AchievedParams
	written      []types.PCMFormat // the per-chunk formats seen by Write
	drained      bool
	cancelled    bool
}

// Compile-time assertion: mockSink satisfies sink.Plugin.
var _ sink.Plugin = (*mockSink)(nil)

func (m *mockSink) Info() sink.Info {
	return sink.Info{
		Name:     "mock",
		Caps:     sink.Caps{StreamConfigurable: m.streamConfig},
		Achieved: m.achieved,
	}
}

func (m *mockSink) Open(ctx context.Context, cfg sink.Config) error {
	if m.opened {
		return errors.New("Open called twice")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.opened = true
	// Simulate a backend negotiating a nearby rate (Phase 2 AchievedParams).
	m.achieved = sink.AchievedParams{
		PeriodFrames:    1024,
		BufferFrames:    3072,
		SampleRate:      cfg.Format.SampleRate,
		Channels:        cfg.Format.Channels,
		BackendResample: false,
	}
	return nil
}

func (m *mockSink) SupportsStreamConfigurable() bool { return m.streamConfig }

func (m *mockSink) Write(ctx context.Context, chunk sink.AudioChunk) error {
	if !m.opened {
		return errors.New("Write before Open")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.written = append(m.written, chunk.Format)
	return nil
}

func (m *mockSink) Drain(ctx context.Context) error {
	m.drained = true
	return ctx.Err()
}

func (m *mockSink) Cancel(ctx context.Context) error {
	m.cancelled = true
	return ctx.Err()
}

func (m *mockSink) Close() error {
	m.closed = true
	return nil
}

func TestSinkPlugin_FullLifecycle(t *testing.T) {
	s := &mockSink{streamConfig: true}
	ctx := context.Background()

	cfg := sink.Config{
		Name:         "mock",
		Device:       "default",
		Format:       types.PCMFormat{SampleRate: 48000, Channels: 1, SampleFormat: types.FormatS16LE},
		PeriodFrames: 1024,
		BufferFrames: 3072,
		Extra:        map[string]any{"jack_server": "default"},
	}
	if err := s.Open(ctx, cfg); err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Phase 2 Variant C: a StreamConfigurable sink takes per-stream input rates
	// differing from the open-time device rate. Feed the three real-engine
	// rates and confirm Write accepts each.
	for _, rate := range []int{22050, 24000, 16000} {
		chunk := sink.AudioChunk{
			PCM:    []byte{0, 0, 0, 0},
			Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
		}
		if err := s.Write(ctx, chunk); err != nil {
			t.Fatalf("Write(rate=%d): %v", rate, err)
		}
	}
	if len(s.written) != 3 {
		t.Fatalf("Write recorded %d chunks, want 3", len(s.written))
	}

	if err := s.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if !s.drained {
		t.Error("Drain did not run")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// AchievedParams must be observable via Info after Open (Phase 2 contract).
	if got := s.Info().Achieved.SampleRate; got != 48000 {
		t.Errorf("Info().Achieved.SampleRate = %d, want 48000", got)
	}
	if !s.Info().Caps.StreamConfigurable {
		t.Error("Info().Caps.StreamConfigurable = false, want true")
	}
}

func TestSinkPlugin_OpenHonoursContext(t *testing.T) {
	s := &mockSink{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Open(ctx, sink.Config{Name: "mock"}); err == nil {
		t.Error("Open with a cancelled context returned nil, want ctx error")
	}
}

func TestSinkPlugin_NonStreamConfigurable(t *testing.T) {
	// A sink that pins one format reports StreamConfigurable=false; the
	// interface expresses that too.
	s := &mockSink{streamConfig: false}
	if s.SupportsStreamConfigurable() {
		t.Error("SupportsStreamConfigurable = true, want false")
	}
	if s.Info().Caps.StreamConfigurable {
		t.Error("Info().Caps.StreamConfigurable = true, want false")
	}
}
