package dispatch

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// closingErrPlugin is a pkg/api/sink.Plugin whose Close returns an error so we
// can prove the dispatcher's sink-cache closeAll path wraps and logs errors
// without aborting shutdown.
type closingErrPlugin struct{ closeErr error }

func (*closingErrPlugin) Info() apisink.Info                              { return apisink.Info{Name: "closeerr"} }
func (*closingErrPlugin) SupportsStreamConfigurable() bool                { return false }
func (*closingErrPlugin) Open(context.Context, apisink.Config) error      { return nil }
func (*closingErrPlugin) Write(context.Context, apisink.AudioChunk) error { return nil }
func (*closingErrPlugin) Drain(context.Context) error                     { return nil }
func (*closingErrPlugin) Cancel(context.Context) error                    { return nil }
func (p *closingErrPlugin) Close() error                                  { return p.closeErr }

// newDispatcher1 wires a Dispatcher around a one-engine FakeRouter and a sink
// plugin, returning the dispatcher. The engine streams the supplied client.
func newDispatcher1(t *testing.T, engineName string, client *FakeSynthClient, sinkName string, plug apisink.Plugin) *Dispatcher {
	t.Helper()
	router := NewFakeRouter().AddEngine(engineName, client)
	d, err := New(
		router,
		map[string]apisink.Plugin{sinkName: plug},
		map[string]apisink.Config{sinkName: {Name: sinkName}},
		Defaults{Engine: engineName, OutputModule: sinkName},
		Config{},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	return d
}

// TestSinkCloseErrorDoesNotPanicShutdown wires a sink whose Close returns an
// error, sends a SPEAK to open the cache entry, then calls Shutdown. Shutdown
// must not panic and surfaces the close error to the caller (and logs it).
func TestSinkCloseErrorDoesNotPanicShutdown(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine("fake", client)
	closeErr := errors.New("close: device busy")
	plug := &closingErrPlugin{closeErr: closeErr}
	d, err := New(
		router,
		map[string]apisink.Plugin{"closeerr": plug},
		map[string]apisink.Config{"closeerr": {Name: "closeerr"}},
		Defaults{Engine: "fake", OutputModule: "closeerr"},
		Config{},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	events := dispatchtest.NewRecordingEvents(16)

	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "closeerr", Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	<-events.Ch // begin
	<-events.Ch // end

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); !errors.Is(err, closeErr) {
		t.Fatalf("Shutdown returned %v; want wrapped close error %v", err, closeErr)
	}
}

// TestSynthesizeRPCError covers the worker's defensive return path when the
// Synthesize RPC itself fails before any chunk/stream exists. The worker emits
// OnError (no BEGIN, since no chunk arrived — §2.4), keeps the triple alive, and
// processes a subsequent request.
func TestSynthesizeRPCError(t *testing.T) {
	synthErr := errors.New("engine: model not loaded")
	client := &FakeSynthClient{SynthErr: synthErr}
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d := newDispatcher1(t, "err", client, "rec", plug)

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "err", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	ev := mustEvent(t, events, time.Second)
	if ev.Kind != "error" {
		t.Fatalf("first event %+v want error", ev)
	}
	if !errors.Is(ev.Err, synthErr) {
		t.Fatalf("error wrap: got %v want wrap of %v", ev.Err, synthErr)
	}

	// Subsequent Enqueue must still succeed — the triple worker did not exit.
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "err", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 2,
	}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if ev := mustEvent(t, events, time.Second); ev.Kind != "error" {
		t.Fatalf("second-request event %+v want error", ev)
	}
}

// TestStreamErrorMidStream covers a stream error AFTER the first chunk: BEGIN
// then error (→ 502), and the worker stays alive.
func TestStreamErrorMidStream(t *testing.T) {
	streamErr := errors.New("engine: synthesis aborted")
	client := &FakeSynthClient{
		Chunks:    dispatchtest.SilenceChunks(1, 2),
		StreamErr: streamErr,
	}
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d := newDispatcher1(t, "miderr", client, "rec", plug)

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "miderr", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if ev := mustEvent(t, events, time.Second); ev.Kind != "begin" {
		t.Fatalf("first event %+v want begin", ev)
	}
	if ev := mustEvent(t, events, time.Second); ev.Kind != "error" {
		t.Fatalf("second event %+v want error", ev)
	}
}

// TestIndexMarkPropagation covers the safeOnIndexMark / OnIndexMark callback
// path: a chunk carrying PCM + a mark yields begin, mark, end (§2.4 — mark
// emitted after its PCM is handed to the sink).
func TestIndexMarkPropagation(t *testing.T) {
	c := &FakeSynthClient{Chunks: dispatchtest.Chunks(dispatchtest.PCMWithMark(2, "m1"))}
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d := newDispatcher1(t, "mark", c, "rec", plug)

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "mark", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	expectEventKinds(t, events, "begin", "mark", "end")
}

// panicEventSink panics from one configured callback to exercise
// recoverEventSink.
type panicEventSink struct {
	*dispatchtest.RecordingEvents
	panicOn string
	fired   atomic.Bool
}

func (p *panicEventSink) OnBegin(id types.MessageID) {
	if p.panicOn == "OnBegin" {
		p.fired.Store(true)
		panic("test: panic in OnBegin")
	}
	p.RecordingEvents.OnBegin(id)
}

func (p *panicEventSink) OnEnd(id types.MessageID) {
	if p.panicOn == "OnEnd" {
		p.fired.Store(true)
		panic("test: panic in OnEnd")
	}
	p.RecordingEvents.OnEnd(id)
}

func (p *panicEventSink) OnCancel(id types.MessageID) {
	if p.panicOn == "OnCancel" {
		p.fired.Store(true)
		panic("test: panic in OnCancel")
	}
	p.RecordingEvents.OnCancel(id)
}

func (p *panicEventSink) OnIndexMark(id types.MessageID, name string) {
	if p.panicOn == "OnIndexMark" {
		p.fired.Store(true)
		panic("test: panic in OnIndexMark")
	}
	p.RecordingEvents.OnIndexMark(id, name)
}

func (p *panicEventSink) OnError(id types.MessageID, err error) {
	if p.panicOn == "OnError" {
		p.fired.Store(true)
		panic("test: panic in OnError")
	}
	p.RecordingEvents.OnError(id, err)
}

// TestEventSinkPanicRecovered fires a panic from each callback and asserts the
// worker continues processing.
func TestEventSinkPanicRecovered(t *testing.T) {
	for _, cb := range []string{"OnBegin", "OnEnd", "OnIndexMark"} {
		t.Run(cb, func(t *testing.T) {
			client := &FakeSynthClient{Chunks: dispatchtest.Chunks(dispatchtest.PCMWithMark(2, "m1"))}
			plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
			d := newDispatcher1(t, "mark", client, "rec", plug)

			rec := dispatchtest.NewRecordingEvents(16)
			pe := &panicEventSink{RecordingEvents: rec, panicOn: cb}

			if err := d.Enqueue(t.Context(), Request{
				ClientID: 1, Priority: types.PriorityText, Engine: "mark", Voice: "v",
				OutputMod: "rec", Text: "hi", Events: pe, MessageID: 1,
			}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for !pe.fired.Load() && time.Now().Before(deadline) {
				select {
				case <-rec.Ch:
				case <-time.After(20 * time.Millisecond):
				}
			}
			if !pe.fired.Load() {
				t.Fatalf("panic in %s never fired", cb)
			}

			rec2 := dispatchtest.NewRecordingEvents(16)
			if err := d.Enqueue(t.Context(), Request{
				ClientID: 2, Priority: types.PriorityText, Engine: "mark", Voice: "v",
				OutputMod: "rec", Text: "hi", Events: rec2, MessageID: 2,
			}); err != nil {
				t.Fatalf("post-panic Enqueue: %v", err)
			}
			select {
			case <-rec2.Ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("post-panic event never landed; worker may be dead")
			}
		})
	}
}

// writeErrPlugin errors from Write on every call.
type writeErrPlugin struct{ err error }

func (*writeErrPlugin) Info() apisink.Info                                { return apisink.Info{Name: "werr"} }
func (*writeErrPlugin) SupportsStreamConfigurable() bool                  { return false }
func (*writeErrPlugin) Open(context.Context, apisink.Config) error        { return nil }
func (p *writeErrPlugin) Write(context.Context, apisink.AudioChunk) error { return p.err }
func (*writeErrPlugin) Drain(context.Context) error                       { return nil }
func (*writeErrPlugin) Cancel(context.Context) error                      { return nil }
func (*writeErrPlugin) Close() error                                      { return nil }

// TestSinkWriteError covers the streamChunks write-error branch.
func TestSinkWriteError(t *testing.T) {
	writeErr := errors.New("write: device disconnected")
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	plug := &writeErrPlugin{err: writeErr}
	router := NewFakeRouter().AddEngine("mark", client)
	d, err := New(
		router,
		map[string]apisink.Plugin{"werr": plug},
		map[string]apisink.Config{"werr": {Name: "werr"}},
		Defaults{Engine: "mark", OutputModule: "werr"},
		Config{},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "mark", Voice: "v",
		OutputMod: "werr", Text: "hi", Events: events, MessageID: 1,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if ev := mustEvent(t, events, time.Second); ev.Kind != "begin" {
		t.Fatalf("first event %+v want begin", ev)
	}
	ev := mustEvent(t, events, time.Second)
	if ev.Kind != "error" {
		t.Fatalf("second event %+v want error", ev)
	} else if !errors.Is(ev.Err, writeErr) {
		t.Fatalf("error %v does not wrap %v", ev.Err, writeErr)
	}
}

// TestUnknownOutputModuleEnqueueRejected: Enqueue with an unknown OutputMod
// must be rejected at validation.
func TestUnknownOutputModuleEnqueueRejected(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d := newDispatcher1(t, "fake", client, "rec", plug)

	events := dispatchtest.NewRecordingEvents(16)
	err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "nope", Text: "hi", Events: events, MessageID: 1,
	})
	if err == nil {
		t.Fatalf("expected error for unknown output module, got nil")
	}
}

// TestEnqueueValidation covers the early-return validation branches in Enqueue.
// Note: an unknown engine is NO LONGER rejected at Enqueue (the supervisor owns
// the engine set; it surfaces at SPEAK time per §1.6), so that case is gone.
func TestEnqueueValidation(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d := newDispatcher1(t, "fake", client, "rec", plug)

	events := dispatchtest.NewRecordingEvents(8)

	t.Run("nil-ctx", func(t *testing.T) {
		err := d.Enqueue(nil, Request{ //nolint:staticcheck // SA1012: intentional nil-ctx test.
			ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
			OutputMod: "rec", Text: "hi", Events: events, MessageID: 1,
		})
		if err == nil {
			t.Fatal("nil ctx must error")
		}
	})
	t.Run("empty-engine", func(t *testing.T) {
		err := d.Enqueue(t.Context(), Request{
			ClientID: 1, Priority: types.PriorityText, Engine: "", Voice: "v",
			OutputMod: "rec", Text: "hi", Events: events, MessageID: 1,
		})
		if err == nil {
			t.Fatal("empty engine must error")
		}
	})
	t.Run("nil-events", func(t *testing.T) {
		err := d.Enqueue(t.Context(), Request{
			ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
			OutputMod: "rec", Text: "hi", Events: nil, MessageID: 1,
		})
		if err == nil {
			t.Fatal("nil events must error")
		}
	})
	t.Run("ctx-already-cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := d.Enqueue(ctx, Request{
			ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
			OutputMod: "rec", Text: "hi", Events: events, MessageID: 1,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v want context.Canceled", err)
		}
	})
}

// TestPriorityPreemptionWithinTriple: enqueue 3 TEXT then 1 IMPORTANT, assert
// the IMPORTANT runs after the in-flight TEXT but before the queued TEXTs.
func TestPriorityPreemptionWithinTriple(t *testing.T) {
	gate := make(chan struct{})
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2), GateChan: gate}
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	router := NewFakeRouter().AddEngine("fake", client)
	d, err := New(
		router,
		map[string]apisink.Plugin{"rec": plug},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "fake", OutputModule: "rec"},
		Config{QueueSize: 8},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	release := func() { gate <- struct{}{} }
	t.Cleanup(func() {
		go func() {
			for {
				select {
				case gate <- struct{}{}:
				case <-time.After(200 * time.Millisecond):
					return
				}
			}
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(64)

	// First TEXT (id=10) goes in-flight; the gated stream blocks before its
	// first chunk, so the worker is parked inside streamChunks.
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 10,
	}); err != nil {
		t.Fatalf("Enqueue 10: %v", err)
	}
	waitFor(t, time.Second, func() bool { return client.SynthCount() >= 1 })

	for _, id := range []types.MessageID{20, 21, 22} {
		if err := d.Enqueue(t.Context(), Request{
			ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
			OutputMod: "rec", Text: "hi", Events: events, MessageID: id,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", id, err)
		}
	}
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityImportant, Engine: "fake", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 99,
	}); err != nil {
		t.Fatalf("Enqueue 99 IMPORTANT: %v", err)
	}

	// IMPORTANT cancels the active TEXT 10 and preempts queued TEXT 20/21/22;
	// each gets exactly one 703 and no 701.
	cancelled := map[types.MessageID]bool{}
	deadline := time.After(2 * time.Second)
	for len(cancelled) < 4 {
		select {
		case ev := <-events.Ch:
			if ev.Kind == "cancel" && (ev.MessageID == 10 || ev.MessageID == 20 || ev.MessageID == 21 || ev.MessageID == 22) {
				cancelled[ev.MessageID] = true
				continue
			}
			if ev.MessageID == 99 {
				t.Fatalf("event for 99 before preemptions settled: %+v", ev)
			}
			t.Fatalf("unexpected event during preemption: %+v", ev)
		case <-deadline:
			t.Fatalf("timeout waiting for preemptions, got %v", cancelled)
		}
	}
	// IMPORTANT 99 before TEXT 20/21/22 (all gone).
	release()
	if ev := mustEvent(t, events, time.Second); !(ev.Kind == "begin" && ev.MessageID == 99) {
		t.Fatalf("got %+v want begin 99 (IMPORTANT preempts active/queued TEXT)", ev)
	}
	if ev := mustEvent(t, events, time.Second); !(ev.Kind == "end" && ev.MessageID == 99) {
		t.Fatalf("got %+v want end 99", ev)
	}
}

// TestCancelMessageWhileActivelyStreaming arms a paced multi-chunk engine, lets
// the first chunk land (begin), then issues a CancelMessage for the active id
// while later chunks are still in-flight. The worker MUST emit OnCancel and stop
// the stream.
func TestCancelMessageWhileActivelyStreaming(t *testing.T) {
	client := &FakeSynthClient{
		Chunks:        dispatchtest.SilenceChunks(10, 2),
		PerChunkDelay: 50 * time.Millisecond,
	}
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d := newDispatcher1(t, "slowmulti", client, "rec", plug)

	events := dispatchtest.NewRecordingEvents(64)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "slowmulti", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 42,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if ev := mustEvent(t, events, 2*time.Second); !(ev.Kind == "begin" && ev.MessageID == 42) {
		t.Fatalf("first event %+v want begin 42", ev)
	}
	// Let at least one chunk land so we're truly mid-stream.
	time.Sleep(75 * time.Millisecond)

	d.CancelMessage(1, 42)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-events.Ch:
			if ev.Kind == "cancel" && ev.MessageID == 42 {
				return
			}
		case <-deadline:
			t.Fatal("cancel event never arrived")
		}
	}
}
