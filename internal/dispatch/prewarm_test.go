package dispatch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/engine"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// prewarmCaps is the espeak-shaped engine PCM the prewarm path uses: a
// triple worker derives the same PCMFormat from Capabilities, so
// prewarming with these values lets the subsequent Enqueue reuse the
// cached sink (no second Open).
var prewarmCaps = engine.EngineCaps{
	SampleRate: 22050, Channels: 1, SampleFormat: engine.FormatS16LE, Reentrant: true,
}

func pcmFromCaps(c engine.EngineCaps) apitypes.PCMFormat {
	return apitypes.PCMFormat{
		SampleRate:   c.SampleRate,
		Channels:     c.Channels,
		SampleFormat: apitypes.SampleFormat(c.SampleFormat),
	}
}

// newPrewarmDispatcher wires a Dispatcher around a counting sink plugin
// and a fake engine streaming a chunk whose format matches prewarmCaps.
func newPrewarmDispatcher(t *testing.T) (*Dispatcher, *dispatchtest.CountingPlugin) {
	t.Helper()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)} // 22050/1/S16LE
	router := NewFakeRouter().AddEngine(testEngineName, client)
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	return d, plugin
}

// TestPrewarmSinkOpensAndCaches asserts PrewarmSink opens the sink once
// and that a subsequent Enqueue for the matching triple reuses it — the
// plugin's Open count stays at 1.
func TestPrewarmSinkOpensAndCaches(t *testing.T) {
	d, plugin := newPrewarmDispatcher(t)

	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err != nil {
		t.Fatalf("PrewarmSink: %v", err)
	}
	if got := plugin.Opens(); got != 1 {
		t.Fatalf("after PrewarmSink Opens=%d want 1", got)
	}

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	expectEventKinds(t, events, "begin", "end")

	if got := plugin.Opens(); got != 1 {
		t.Fatalf("after Enqueue Opens=%d want 1 (prewarmed sink must be reused, not re-opened)", got)
	}
}

// TestPrewarmSinkIdempotent asserts a second PrewarmSink for the same
// (module, format) does not re-open the backend.
func TestPrewarmSinkIdempotent(t *testing.T) {
	d, plugin := newPrewarmDispatcher(t)
	pcm := pcmFromCaps(prewarmCaps)

	if err := d.PrewarmSink(t.Context(), testSinkName, pcm); err != nil {
		t.Fatalf("PrewarmSink 1: %v", err)
	}
	if err := d.PrewarmSink(t.Context(), testSinkName, pcm); err != nil {
		t.Fatalf("PrewarmSink 2: %v", err)
	}
	if got := plugin.Opens(); got != 1 {
		t.Fatalf("Opens=%d want 1 (PrewarmSink must be idempotent)", got)
	}
}

// TestPrewarmSinkUnknownModule asserts an unknown module returns an error
// and does not open anything.
func TestPrewarmSinkUnknownModule(t *testing.T) {
	d, plugin := newPrewarmDispatcher(t)
	err := d.PrewarmSink(t.Context(), "does-not-exist", pcmFromCaps(prewarmCaps))
	if err == nil {
		t.Fatal("PrewarmSink(unknown module) returned nil error")
	}
	if plugin.Opens() != 0 {
		t.Fatalf("Opens=%d want 0 after unknown-module prewarm", plugin.Opens())
	}
}

// TestPrewarmSinkOpenError asserts a backend Open failure propagates as a
// wrapped error.
func TestPrewarmSinkOpenError(t *testing.T) {
	// WantFmt forces Open to error unless the request matches a format
	// we never send, so every Open fails.
	bad := apitypes.PCMFormat{SampleRate: 999999, Channels: 9, SampleFormat: apitypes.FormatS16LE}
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName, WantFmt: &bad}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine(testEngineName, client)
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	if err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps)); err == nil {
		t.Fatal("PrewarmSink with failing backend returned nil error")
	}
}

// TestPrewarmSinkNilCtxAndEmptyModule covers the guard clauses.
func TestPrewarmSinkNilCtxAndEmptyModule(t *testing.T) {
	d, _ := newPrewarmDispatcher(t)
	//nolint:staticcheck // intentionally passing nil ctx to validate the guard
	if err := d.PrewarmSink(nil, testSinkName, pcmFromCaps(prewarmCaps)); err == nil {
		t.Error("PrewarmSink(nil ctx) returned nil error")
	}
	if err := d.PrewarmSink(t.Context(), "", pcmFromCaps(prewarmCaps)); err == nil {
		t.Error("PrewarmSink(empty module) returned nil error")
	}
}

// TestPrewarmSinkAfterShutdown asserts PrewarmSink returns ErrShutdown
// once the dispatcher has shut down.
func TestPrewarmSinkAfterShutdown(t *testing.T) {
	d, _ := newPrewarmDispatcher(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	err := d.PrewarmSink(t.Context(), testSinkName, pcmFromCaps(prewarmCaps))
	if !errors.Is(err, ErrShutdown) {
		t.Fatalf("PrewarmSink after Shutdown err=%v want ErrShutdown", err)
	}
}

// TestPrewarmSinkRace runs PrewarmSink concurrently with Enqueue for the
// same module to prove the sync.Once barrier serialises the single Open.
// Run under -race.
func TestPrewarmSinkRace(t *testing.T) {
	d, plugin := newPrewarmDispatcher(t)
	pcm := pcmFromCaps(prewarmCaps)

	var wg sync.WaitGroup
	const prewarmers = 4
	const enqueuers = 4
	wg.Add(prewarmers + enqueuers)
	for range prewarmers {
		go func() {
			defer wg.Done()
			_ = d.PrewarmSink(t.Context(), testSinkName, pcm)
		}()
	}
	events := dispatchtest.NewRecordingEvents(256)
	for i := range enqueuers {
		go func(id int) {
			defer wg.Done()
			_ = d.Enqueue(t.Context(), Request{
				ClientID: types.ClientID(id + 1), Priority: types.PriorityText,
				Engine: testEngineName, Voice: "v",
				OutputMod: testSinkName, Text: "hi", Events: events, MessageID: types.MessageID(id + 1),
			})
		}(i)
	}
	wg.Wait()

	if got := plugin.Opens(); got != 1 {
		t.Fatalf("Opens=%d want 1 (sync.Once must serialise the single backend open)", got)
	}
}
