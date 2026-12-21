package sink_test

import (
	"context"
	"errors"
	"testing"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

type legacyRecorder struct {
	openCfg  apisink.Config
	write    []byte
	drained  bool
	canceled bool
	closed   bool
	paused   bool
	resumed  bool
	err      error
}

func (r *legacyRecorder) Info() apisink.Info               { return apisink.Info{Name: "legacy"} }
func (r *legacyRecorder) SupportsStreamConfigurable() bool { return false }
func (r *legacyRecorder) Open(_ context.Context, cfg apisink.Config) error {
	r.openCfg = cfg
	return r.err
}
func (r *legacyRecorder) Write(_ context.Context, c apisink.AudioChunk) error {
	r.write = append(r.write, c.PCM...)
	return r.err
}
func (r *legacyRecorder) Drain(context.Context) error  { r.drained = true; return r.err }
func (r *legacyRecorder) Cancel(context.Context) error { r.canceled = true; return r.err }
func (r *legacyRecorder) Close() error                 { r.closed = true; return r.err }

type pausableRecorder struct {
	legacyRecorder
}

func (r *pausableRecorder) Pause(context.Context) error  { r.paused = true; return r.err }
func (r *pausableRecorder) Resume(context.Context) error { r.resumed = true; return r.err }

func TestWrapLegacyPluginNil(t *testing.T) {
	if got := apisink.WrapLegacyPlugin(nil); got != nil {
		t.Fatalf("WrapLegacyPlugin(nil) = %v, want nil", got)
	}
	var ep *apisink.LegacyEndpoint
	if err := ep.OpenEndpoint(context.Background(), apisink.Config{}); err == nil {
		t.Fatal("nil LegacyEndpoint.OpenEndpoint succeeded")
	}
	if _, err := ep.OpenStream(context.Background(), apisink.StreamConfig{}); err == nil {
		t.Fatal("nil LegacyEndpoint.OpenStream succeeded")
	}
	if err := ep.CloseEndpoint(context.Background()); err != nil {
		t.Fatalf("nil LegacyEndpoint.CloseEndpoint = %v, want nil", err)
	}
	if ep.Plugin() != nil {
		t.Fatal("nil LegacyEndpoint.Plugin() != nil")
	}
}

func TestLegacyEndpointForwardsStreamOps(t *testing.T) {
	rec := &legacyRecorder{}
	ep := apisink.WrapLegacyPlugin(rec)
	if ep.Plugin() != rec {
		t.Fatal("Plugin() did not return wrapped plugin")
	}
	cfg := apisink.Config{Name: "legacy", EndpointID: "legacy-1"}
	if err := ep.OpenEndpoint(context.Background(), cfg); err != nil {
		t.Fatalf("OpenEndpoint: %v", err)
	}
	if rec.openCfg.EndpointID != "legacy-1" || rec.openCfg.Name != "legacy" {
		t.Fatalf("Open config = %+v", rec.openCfg)
	}
	st, err := ep.OpenStream(context.Background(), apisink.StreamConfig{
		StreamID: 7,
		Format:   types.PCMFormat{SampleRate: 48000, Channels: 2, SampleFormat: types.FormatS16LE},
	})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if _, ok := st.(apisink.PausableStream); ok {
		t.Fatal("non-pausable plugin produced PausableStream")
	}
	if err := st.Write(context.Background(), apisink.AudioChunk{PCM: []byte{1, 2, 3}}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := st.Drain(context.Background()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if err := st.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(rec.write) != 3 || !rec.drained || !rec.canceled {
		t.Fatalf("legacy calls write=%v drained=%v canceled=%v", rec.write, rec.drained, rec.canceled)
	}
	if rec.closed {
		t.Fatal("Stream.Close closed the shared legacy plugin handle")
	}
	if err := ep.CloseEndpoint(context.Background()); err != nil {
		t.Fatalf("CloseEndpoint: %v", err)
	}
	if !rec.closed {
		t.Fatal("CloseEndpoint did not close plugin")
	}
}

func TestLegacyEndpointPausableStream(t *testing.T) {
	rec := &pausableRecorder{}
	ep := apisink.WrapLegacyPlugin(rec)
	st, err := ep.OpenStream(context.Background(), apisink.StreamConfig{})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	ps, ok := st.(apisink.PausableStream)
	if !ok {
		t.Fatal("pausable plugin stream does not implement PausableStream")
	}
	if err := ps.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := ps.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if !rec.paused || !rec.resumed {
		t.Fatalf("paused=%v resumed=%v", rec.paused, rec.resumed)
	}
	// Nil contexts are tolerated by the facade.
	if err := ps.Pause(nil); err != nil { //nolint:staticcheck // facade normalises nil context
		t.Fatalf("Pause(nil): %v", err)
	}
	if err := ps.Resume(nil); err != nil { //nolint:staticcheck // facade normalises nil context
		t.Fatalf("Resume(nil): %v", err)
	}
}

func TestEndpointErrorsDistinct(t *testing.T) {
	if apisink.ErrBusy == nil || apisink.ErrEndpointLost == nil {
		t.Fatal("sentinel errors must be non-nil")
	}
	if errors.Is(apisink.ErrBusy, apisink.ErrEndpointLost) ||
		errors.Is(apisink.ErrEndpointLost, apisink.ErrBusy) {
		t.Fatal("ErrBusy and ErrEndpointLost must be distinct")
	}
	if apisink.ConcurrencyExclusive != 0 {
		t.Fatalf("ConcurrencyExclusive = %d, want zero value", apisink.ConcurrencyExclusive)
	}
}
