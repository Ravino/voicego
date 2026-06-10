package dispatch

import (
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// BenchmarkDispatchEnqueueToFirstChunk measures the steady-state cost
// of Enqueue + worker-side begin event delivery using the null engine
// and null sink. DESIGN §13.3 target: ≤ 10 µs/op, 0 allocs/op.
//
// The benchmark uses one client/triple so the worker is hot and the
// inbound chan is rarely empty. Each iteration enqueues one request
// and waits for the corresponding "begin" event to ensure we measure
// the full enqueue→worker-pickup→engine.Synthesize→OnBegin path.
func BenchmarkDispatchEnqueueToFirstChunk(b *testing.B) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine(testEngineName, client)
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName}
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
		_ = d.Shutdown(ctx)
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
