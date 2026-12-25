package dispatch

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

const (
	testEngineName = "fake"
	testSinkName   = "rec"
)

// fixture wires a Dispatcher around a FakeRouter (one engine, optionally gated)
// and a recording sink, returning everything the test needs to drive it.
type fixture struct {
	d      *Dispatcher
	router *FakeRouter
	client *FakeSynthClient
	plugin *dispatchtest.CountingPlugin
	events *dispatchtest.RecordingEvents
}

// newGatedFixture builds a fixture whose single engine streams one silence chunk
// gated on Release (mirrors the Phase 1–3 BlockingEngine: one chunk released per
// Release call, so a test can hold a synth mid-stream).
func newGatedFixture(t *testing.T, cfg Config) (*fixture, chan struct{}) {
	t.Helper()
	gate := make(chan struct{})
	client := &FakeSynthClient{
		Chunks:   dispatchtest.SilenceChunks(1, 2),
		GateChan: gate,
	}
	return newFixtureWithClient(t, client, cfg), gate
}

func newFixtureWithClient(t *testing.T, client *FakeSynthClient, cfg Config) *fixture {
	t.Helper()
	router := NewFakeRouter().AddEngine(testEngineName, client)
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		cfg,
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &fixture{
		d:      d,
		router: router,
		client: client,
		plugin: plugin,
		events: dispatchtest.NewRecordingEvents(256),
	}
}

func (f *fixture) shutdown(t *testing.T) {
	t.Helper()
	ctx, cancel := contextWithTimeout(t, 5*time.Second)
	defer cancel()
	if err := shutdownDispatcher(f.d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// shutdownDispatcher runs the post-split shutdown sequence tests need:
// Shutdown (stop admission + join workers) followed by CloseSinks (close
// arbiters/handles). Production main sequences them with engine shutdown in
// between.
func shutdownDispatcher(d *Dispatcher, ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	err := d.Shutdown(ctx)
	cerr := d.CloseSinks(ctx)
	if err != nil && cerr != nil {
		return errors.Join(err, cerr)
	}
	if err != nil {
		return err
	}
	return cerr
}

// makeReq is a small helper for table-driven requests.
func makeReq(clientID types.ClientID, msgID types.MessageID, pri types.Priority, events EventSink) Request {
	return Request{
		ClientID:  clientID,
		Priority:  pri,
		Engine:    testEngineName,
		Voice:     "v",
		OutputMod: testSinkName,
		Text:      "hello",
		Events:    events,
		MessageID: msgID,
	}
}

// TestNewValidation covers constructor argument validation.
func TestNewValidation(t *testing.T) {
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	router := NewFakeRouter().AddEngine(testEngineName, &FakeSynthClient{})
	sinks := map[string]apisink.Plugin{testSinkName: plugin}
	outs := map[string]apisink.Config{testSinkName: {Name: testSinkName}}

	cases := []struct {
		name    string
		router  Router
		sinks   map[string]apisink.Plugin
		defs    Defaults
		cfg     Config
		wantErr bool
	}{
		{"ok", router, sinks, Defaults{Engine: testEngineName, OutputModule: testSinkName}, Config{}, false},
		{"nil-router", nil, sinks, Defaults{}, Config{}, true},
		{"empty-sinks", router, nil, Defaults{}, Config{}, true},
		{"neg-queue", router, sinks, Defaults{}, Config{QueueSize: -1}, true},
		{"neg-ttl", router, sinks, Defaults{}, Config{IdleTTL: -1}, true},
		// defaults.Engine is no longer validated at New (supervisor owns the
		// engine set; a bad engine surfaces at SPEAK per §1.6).
		{"unknown-engine-default-ok", router, sinks, Defaults{Engine: "nope"}, Config{}, false},
		{"unknown-output-default", router, sinks, Defaults{OutputModule: "nope"}, Config{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.router, tc.sinks, outs, tc.defs, tc.cfg, nil)
			if tc.wantErr && err == nil {
				t.Fatal("want error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// TestSpawnOnFirstEnqueue covers DESIGN §13.1 row 1.
func TestSpawnOnFirstEnqueue(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	f := newFixtureWithClient(t, client, Config{IdleTTL: time.Second})
	defer f.shutdown(t)

	if got := f.d.activeTriples(); got != 0 {
		t.Fatalf("activeTriples pre-enqueue=%d want 0", got)
	}
	req := makeReq(1, 1, types.PriorityText, f.events)
	if err := f.d.Enqueue(t.Context(), req); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	// Drain to ensure the worker actually picked it up.
	expectEventKinds(t, f.events, "begin", "end")
	if got := f.d.activeTriples(); got != 1 {
		t.Fatalf("activeTriples post-enqueue=%d want 1", got)
	}
}

// TestPriorityOrdering covers ADR-0002 preemption on admission: an IMPORTANT
// arrival cancels the active TEXT request and removes preemptible queued TEXT
// work (one 703 each, no 701), then runs first. BEGIN fires on the first chunk
// (§2.4), which arrives only after a gate Release.
func TestPriorityOrdering(t *testing.T) {
	f, gate := newGatedFixture(t, Config{})
	release := func() { gate <- struct{}{} }
	defer func() {
		// Drain any remaining gate waiters so producers exit.
		go func() {
			for {
				select {
				case gate <- struct{}{}:
				case <-time.After(200 * time.Millisecond):
					return
				}
			}
		}()
		f.shutdown(t)
	}()

	// Enqueue MESSAGE(100) — it becomes active and blocks on the gate before
	// the first chunk. MESSAGE is used here so this test isolates the
	// strict-higher IMPORTANT rule from equal-priority TEXT self-preemption.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 100, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue MESSAGE: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })

	// Stack MESSAGE(101) then IMPORTANT(102). IMPORTANT preempts both.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 101, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue MESSAGE 101: %v", err)
	}
	if err := f.d.Enqueue(t.Context(), makeReq(1, 102, types.PriorityImportant, f.events)); err != nil {
		t.Fatalf("Enqueue IMPORTANT: %v", err)
	}
	cancelled := map[types.MessageID]bool{}
	deadline := time.After(2 * time.Second)
	for len(cancelled) < 2 {
		select {
		case ev := <-f.events.Ch:
			if ev.Kind == "cancel" && (ev.MessageID == 100 || ev.MessageID == 101) {
				cancelled[ev.MessageID] = true
				continue
			}
			if ev.MessageID == 102 {
				t.Fatalf("event for 102 before IMPORTANT ran: %+v", ev)
			}
		case <-deadline:
			t.Fatalf("timeout waiting for preemption cancellations, got %v", cancelled)
		}
	}

	// Release the gate for IMPORTANT 102's only chunk.
	release()
	if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "begin" && ev.MessageID == 102) {
		t.Fatalf("expected IMPORTANT begin, got %+v", ev)
	}
	if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "end" && ev.MessageID == 102) {
		t.Fatalf("expected IMPORTANT end, got %+v", ev)
	}
}

// TestPriorityOrderingWithoutPreemption verifies lane ordering and FIFO within
// a lane for non-preempting priority classes (ADR-0002 §2.1). Active IMPORTANT
// isolates queue ordering from strict-higher and equal-priority preemption.
func TestPriorityOrderingWithoutPreemption(t *testing.T) {
	f, gate := newGatedFixture(t, Config{})
	release := func() { gate <- struct{}{} }
	defer func() {
		go func() {
			for {
				select {
				case gate <- struct{}{}:
				case <-time.After(200 * time.Millisecond):
					return
				}
			}
		}()
		f.shutdown(t)
	}()

	if err := f.d.Enqueue(t.Context(), makeReq(1, 200, types.PriorityImportant, f.events)); err != nil {
		t.Fatalf("Enqueue IMPORTANT 200: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })

	// These classes do not preempt the active IMPORTANT nor each other.
	// MESSAGE is not preempted by another MESSAGE, TEXT appears once (equal
	// TEXT would self-replace), and PROGRESS queues behind everything.
	for _, r := range []struct {
		id  types.MessageID
		pri types.Priority
	}{
		{201, types.PriorityMessage},
		{202, types.PriorityMessage},
		{203, types.PriorityText},
		{204, types.PriorityProgress},
	} {
		if err := f.d.Enqueue(t.Context(), makeReq(1, r.id, r.pri, f.events)); err != nil {
			t.Fatalf("Enqueue %d: %v", r.id, err)
		}
	}
	time.Sleep(20 * time.Millisecond)

	release()
	if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "begin" && ev.MessageID == 200) {
		t.Fatalf("expected IMPORTANT begin 200, got %+v", ev)
	}
	if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "end" && ev.MessageID == 200) {
		t.Fatalf("expected IMPORTANT end 200, got %+v", ev)
	}
	// Lane order: MESSAGE 201, 202 (FIFO), then TEXT 203, then PROGRESS 204.
	for _, id := range []types.MessageID{201, 202, 203, 204} {
		release()
		if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "begin" && ev.MessageID == id) {
			t.Fatalf("expected begin %d, got %+v", id, ev)
		}
		if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "end" && ev.MessageID == id) {
			t.Fatalf("expected end %d, got %+v", id, ev)
		}
	}
}

// TestErrQueueFull covers DESIGN §13.1 row 3.
func TestErrQueueFull(t *testing.T) {
	f, gate := newGatedFixture(t, Config{QueueSize: 2})
	defer func() {
		go func() {
			for {
				select {
				case gate <- struct{}{}:
				case <-time.After(200 * time.Millisecond):
					return
				}
			}
		}()
		f.shutdown(t)
	}()

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	// Wait until the worker is blocked inside the gated stream.
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })

	// MESSAGE requests do not evict each other, so the queue fills normally.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 2, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if err := f.d.Enqueue(t.Context(), makeReq(1, 3, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}
	err := f.d.Enqueue(t.Context(), makeReq(1, 4, types.PriorityMessage, f.events))
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Enqueue 4: err=%v want ErrQueueFull", err)
	}
}

// TestCancelClient covers DESIGN §13.1 row 4.
func TestCancelClient(t *testing.T) {
	f, _ := newGatedFixture(t, Config{})
	defer f.shutdown(t)

	for i := types.MessageID(1); i <= 5; i++ {
		if err := f.d.Enqueue(t.Context(), makeReq(1, i, types.PriorityText, f.events)); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	// Wait for the in-flight one to be inside the gated stream.
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })

	f.d.CancelClient(1)

	// Five OnCancel events: in-flight (ctx cancelled before chunk arrives) plus
	// four queued. BEGIN never fired because the first chunk never arrived.
	got := collectEventsUntil(t, f.events, 5, 2*time.Second)
	for _, ev := range got {
		if ev.Kind != "cancel" {
			t.Fatalf("unexpected event after CancelClient: %+v", ev)
		}
	}
	waitFor(t, time.Second, func() bool { return f.d.activeTriples() == 0 })
}

// TestCancelMessage covers DESIGN §13.1 row 5.
func TestCancelMessage(t *testing.T) {
	f, gate := newGatedFixture(t, Config{})
	release := func() { gate <- struct{}{} }
	defer func() {
		go func() {
			for {
				select {
				case gate <- struct{}{}:
				case <-time.After(200 * time.Millisecond):
					return
				}
			}
		}()
		f.shutdown(t)
	}()

	if err := f.d.Enqueue(t.Context(), makeReq(1, 10, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue 10: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
	if err := f.d.Enqueue(t.Context(), makeReq(1, 11, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue 11: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	// Cancel only msg 11 (queued).
	f.d.CancelMessage(1, 11)
	if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "cancel" && ev.MessageID == 11) {
		t.Fatalf("expected cancel 11, got %+v", ev)
	}
	// Let msg 10 complete normally (begin then end).
	release()
	if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "begin" && ev.MessageID == 10) {
		t.Fatalf("expected begin 10, got %+v", ev)
	}
	if ev := mustEvent(t, f.events, time.Second); !(ev.Kind == "end" && ev.MessageID == 10) {
		t.Fatalf("expected end 10, got %+v", ev)
	}
}

// TestShutdown covers DESIGN §13.1 row 6.
func TestShutdown(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	f := newFixtureWithClient(t, client, Config{})

	for i := types.MessageID(1); i <= 3; i++ {
		if err := f.d.Enqueue(t.Context(), makeReq(1, i, types.PriorityText, f.events)); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() >= 1 })

	ctx, cancel := contextWithTimeout(t, 5*time.Second)
	defer cancel()
	if err := shutdownDispatcher(f.d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := f.d.activeTriples(); got != 0 {
		t.Fatalf("activeTriples post-shutdown=%d want 0", got)
	}
	if err := f.d.Enqueue(t.Context(), makeReq(1, 99, types.PriorityText, f.events)); !errors.Is(err, ErrShutdown) {
		t.Fatalf("post-shutdown Enqueue err=%v want ErrShutdown", err)
	}
	if err := shutdownDispatcher(f.d, t.Context()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

// TestIdleTTL covers DESIGN §13.1 row 7.
func TestIdleTTL(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	f := newFixtureWithClient(t, client, Config{IdleTTL: 50 * time.Millisecond})
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	expectEventKinds(t, f.events, "begin", "end")
	waitFor(t, 2*time.Second, func() bool { return f.d.activeTriples() == 0 })

	if err := f.d.Enqueue(t.Context(), makeReq(1, 2, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	expectEventKinds(t, f.events, "begin", "end")
	if got := f.d.activeTriples(); got != 1 {
		t.Fatalf("activeTriples after respawn=%d want 1", got)
	}
}

// TestSinkReuse covers DESIGN §13.1 row 9: two triples (different engines, same
// output module, same PCM format) share one opened sink.
func TestSinkReuse(t *testing.T) {
	clientA := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	clientB := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine("a", clientA).AddEngine("b", clientB)
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{},
		Config{IdleTTL: time.Second},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		ctx, cancel := contextWithTimeout(t, 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	}()

	events := dispatchtest.NewRecordingEvents(64)
	for i, name := range []string{"a", "b"} {
		if err := d.Enqueue(t.Context(), Request{
			ClientID: types.ClientID(i + 1), Priority: types.PriorityText, Engine: name, Voice: "v",
			OutputMod: testSinkName, Text: "hi", Events: events, MessageID: types.MessageID(i + 1),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", name, err)
		}
		expectEventKinds(t, events, "begin", "end")
	}
	if got := plugin.Opens(); got != 1 {
		t.Fatalf("plugin.Opens=%d want 1 (sink reuse)", got)
	}
}

// TestEngineDead503 verifies a SPEAK to a DEAD engine surfaces an OnError
// wrapping ErrEngineDead (the session maps it to SSIP 503, §1.6).
func TestEngineDead503(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)
	f.router.MarkDead(testEngineName)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	ev := mustEvent(t, f.events, time.Second)
	if ev.Kind != "error" || !IsEngineDead(ev.Err) {
		t.Fatalf("got %+v want error wrapping ErrEngineDead", ev)
	}
	if f.client.SynthCount() != 0 {
		t.Fatalf("Synthesize called %d times for dead engine; want 0", f.client.SynthCount())
	}
}

// TestStreamError502 verifies a non-CANCELLED stream error surfaces OnError (→
// 502) after the BEGIN, and the worker does not emit END.
func TestStreamError502(t *testing.T) {
	client := &FakeSynthClient{
		Chunks:    dispatchtest.SilenceChunks(1, 2),
		StreamErr: errors.New("engine internal failure"),
	}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if ev := mustEvent(t, f.events, time.Second); ev.Kind != "begin" {
		t.Fatalf("first event %+v want begin", ev)
	}
	ev := mustEvent(t, f.events, time.Second)
	if ev.Kind != "error" {
		t.Fatalf("got %+v want error", ev)
	}
}

// TestIndexMark700 verifies an IndexMark event chunk yields OnIndexMark.
func TestIndexMark700(t *testing.T) {
	mark := dispatchtest.MarkChunk("m1")
	client := &FakeSynthClient{Chunks: append(dispatchtest.SilenceChunks(1, 2), mark)}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	expectEventKinds(t, f.events, "begin", "mark", "end")
}

// TestRace covers DESIGN §13.2 — parallel Enqueue from N goroutines.
func TestRace(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	f := newFixtureWithClient(t, client, Config{QueueSize: 256})
	defer f.shutdown(t)

	var wg sync.WaitGroup
	const goroutines = 8
	const perG = 50
	var enqueued atomic.Int64
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				req := makeReq(1, types.MessageID(i+1), types.PriorityMessage, f.events)
				err := f.d.Enqueue(t.Context(), req)
				if err == nil {
					enqueued.Add(1)
				} else if !errors.Is(err, ErrQueueFull) {
					t.Errorf("unexpected Enqueue error: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	want := int(enqueued.Load()) * 2
	collectEventsUntil(t, f.events, want, 5*time.Second)
}

// expectEventKinds reads N events and asserts their Kind sequence.
func expectEventKinds(t *testing.T, r *dispatchtest.RecordingEvents, kinds ...string) {
	t.Helper()
	for _, want := range kinds {
		ev := mustEvent(t, r, time.Second)
		if ev.Kind != want {
			t.Fatalf("want kind=%q got %+v", want, ev)
		}
	}
}

func mustEvent(t *testing.T, r *dispatchtest.RecordingEvents, timeout time.Duration) dispatchtest.Event {
	t.Helper()
	select {
	case ev := <-r.Ch:
		return ev
	case <-time.After(timeout):
		t.Fatalf("timeout waiting for event")
	}
	return dispatchtest.Event{}
}

func collectEventsUntil(t *testing.T, r *dispatchtest.RecordingEvents, n int, timeout time.Duration) []dispatchtest.Event {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	out := make([]dispatchtest.Event, 0, n)
	for len(out) < n {
		select {
		case ev := <-r.Ch:
			out = append(out, ev)
		case <-deadline.C:
			t.Fatalf("timeout: got %d/%d events", len(out), n)
		}
	}
	return out
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !cond() {
		_, _, line, _ := runtime.Caller(1)
		t.Fatalf("waitFor: condition not met within %s (caller line %d)", timeout, line)
	}
}
