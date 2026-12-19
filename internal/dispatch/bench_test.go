package dispatch

import (
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// BenchmarkDispatchEnqueueToFirstChunk measures the steady-state cost of one
// full request through the dispatcher with the stub synth client and a
// discard-writes test sink: Enqueue → worker pickup → Synthesize → 701 begin
// event → lease/Write/Drain/Release → 702 end event.
//
// Gate thresholds (docs/reports/2026-12-19-perfengineer-latency-gates-contract.md
// §3.3): ≤ 15 µs/op (design target ≤ 10 µs/op) and allocs/op frozen at 25 (the
// current tree measures ~14 µs/op, 19 allocs/op). The benchmark uses one
// client/triple so the worker is hot; each iteration waits for both the begin
// and end events so the whole request lifecycle is on the timed path.
func BenchmarkDispatchEnqueueToFirstChunk(b *testing.B) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine(testEngineName, client)
	plugin := &dispatchtest.CountingPlugin{
		NameVal: testSinkName,
		Sink:    &dispatchtest.RecordingSink{DiscardWrites: true},
	}
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{QueueSize: 4096, IdleTTL: time.Minute},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	defer func() {
		ctx, cancel := contextWithTimeoutB(b, 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	}()

	events := dispatchtest.NewRecordingEvents(8192)
	ctx := b.Context()
	// Warm up the triple so spawn cost isn't on the bench critical path.
	if err := d.Enqueue(ctx, Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "hi", Events: events, MessageID: 0,
	}); err != nil {
		b.Fatalf("warmup Enqueue: %v", err)
	}
	<-events.Ch // begin
	<-events.Ch // end

	b.ReportAllocs()
	b.ResetTimer()
	var msgID types.MessageID = 1
	for b.Loop() {
		if err := d.Enqueue(ctx, Request{
			ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
			OutputMod: testSinkName, Text: "hi", Events: events, MessageID: msgID,
		}); err != nil {
			b.Fatalf("Enqueue: %v", err)
		}
		<-events.Ch // begin
		<-events.Ch // end
		msgID++
	}
}

// pauseWorkerEvents is a no-op EventSink for BenchmarkDispatchEnqueueOnly;
// the paused worker never invokes it.
type pauseWorkerEvents struct{}

func (pauseWorkerEvents) OnBegin(types.MessageID)             {}
func (pauseWorkerEvents) OnEnd(types.MessageID)               {}
func (pauseWorkerEvents) OnCancel(types.MessageID)            {}
func (pauseWorkerEvents) OnIndexMark(types.MessageID, string) {}
func (pauseWorkerEvents) OnError(types.MessageID, error)      {}

// BenchmarkDispatchEnqueueOnly isolates the enqueue/admission path (getOrSpawn
// lookup, admitLocked lane append, queue-depth accounting, signalWake) with no
// worker processing and no event waiting. A paused white-box tripleWorker (no
// run goroutine) receives the admissions; after each Enqueue the benchmark
// drains the single lane so admission stays on the empty-queue fast path and
// concurrent worker allocations cannot contaminate the measurement.
func BenchmarkDispatchEnqueueOnly(b *testing.B) {
	router := NewFakeRouter().AddEngine(testEngineName, &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)})
	plugin := &dispatchtest.CountingPlugin{
		NameVal: testSinkName,
		Sink:    &dispatchtest.RecordingSink{DiscardWrites: true},
	}
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{QueueSize: 64, IdleTTL: time.Minute},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	key := Triple{ClientID: 1, Engine: testEngineName, Voice: "v"}
	w := &tripleWorker{
		d:     d,
		key:   key,
		log:   dispatchtest.DiscardLogger(),
		alive: true,
		quit:  make(chan struct{}),
		wake:  make(chan struct{}, 1),
	}
	d.mu.Lock()
	d.workers[key] = w
	d.mu.Unlock()
	b.Cleanup(func() {
		d.mu.Lock()
		delete(d.workers, key)
		d.mu.Unlock()
		ctx, cancel := contextWithTimeoutB(b, 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := pauseWorkerEvents{}
	ctx := b.Context()
	lane := laneIndex(types.PriorityText)
	reset := func() {
		w.stateMu.Lock()
		w.lanes[lane] = w.lanes[lane][:0]
		w.pending = 0
		w.stateMu.Unlock()
	}
	// Warm up (pre-size the lane backing array) outside the timed region.
	if err := d.Enqueue(ctx, Request{
		ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
		OutputMod: testSinkName, Text: "hi", Events: events, MessageID: 0,
	}); err != nil {
		b.Fatalf("warmup Enqueue: %v", err)
	}
	reset()

	b.ReportAllocs()
	b.ResetTimer()
	var msgID types.MessageID = 1
	for b.Loop() {
		if err := d.Enqueue(ctx, Request{
			ClientID: 1, Priority: types.PriorityText, Engine: testEngineName, Voice: "v",
			OutputMod: testSinkName, Text: "hi", Events: events, MessageID: msgID,
		}); err != nil {
			b.Fatalf("Enqueue: %v", err)
		}
		reset()
		msgID++
	}
}
