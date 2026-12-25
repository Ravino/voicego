package dispatch

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

func waitSnapshot(t *testing.T, m *metrics.Registry, cond func(metrics.Snapshot) bool) metrics.Snapshot {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s := m.Snapshot()
		if cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for metrics snapshot; last=%+v", s)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitEvent(t *testing.T, ev *dispatchtest.RecordingEvents, wantKind string) dispatchtest.Event {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case e := <-ev.Ch:
			if e.Kind == wantKind {
				return e
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event kind %q", wantKind)
		}
	}
}

func TestMetricsDispatchHotPath(t *testing.T) {
	m := metrics.New()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 4)}
	f := newFixtureWithClient(t, client, Config{QueueSize: 4, IdleTTL: time.Minute, Metrics: m})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(f.d, ctx)
	})

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitEvent(t, f.events, "begin")
	waitEvent(t, f.events, "end")

	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })
	if s.SinkOpensOK != 1 || s.SinkOpensFail != 0 {
		t.Errorf("sink opens = %d/%d, want 1/0", s.SinkOpensOK, s.SinkOpensFail)
	}
	if s.AudioBytesWritten != 8 {
		t.Errorf("audio bytes = %d, want 8", s.AudioBytesWritten)
	}
	if s.QueueDepth != 0 {
		t.Errorf("queue depth = %d, want 0", s.QueueDepth)
	}
	if s.QueueDwell.Count != 1 || s.FirstChunk.Count != 1 || s.Total.Count != 1 {
		t.Errorf("latency counts = %d/%d/%d, want 1/1/1",
			s.QueueDwell.Count, s.FirstChunk.Count, s.Total.Count)
	}
}

func TestMetricsQueueRejectionAndDepth(t *testing.T) {
	m := metrics.New()
	gate := make(chan struct{})
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2), GateChan: gate}
	f := newFixtureWithClient(t, client, Config{QueueSize: 1, IdleTTL: time.Minute, Metrics: m})
	closedGate := false
	closeGate := func() {
		if !closedGate {
			closedGate = true
			close(gate)
		}
	}
	t.Cleanup(func() {
		closeGate()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(f.d, ctx)
	})

	// First request is picked up by the worker and blocks in the gated engine.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.QueueDwell.Count == 1 })
	if s.QueueDepth != 0 {
		t.Errorf("queue depth after pickup = %d, want 0", s.QueueDepth)
	}
	// Second request fills the single-slot inbound channel.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 2, types.PriorityMessage, f.events)); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if got := m.Snapshot().QueueDepth; got != 1 {
		t.Errorf("queue depth after second enqueue = %d, want 1", got)
	}
	// Third request is rejected: queue full.
	if err := f.d.Enqueue(t.Context(), makeReq(1, 3, types.PriorityMessage, f.events)); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Enqueue 3 err = %v, want ErrQueueFull", err)
	}
	if got := m.Snapshot().QueueRejections; got != 1 {
		t.Errorf("queue rejections = %d, want 1", got)
	}
	// Release the gate and let both queued requests drain; depth returns to 0.
	closeGate()
	waitEvent(t, f.events, "begin")
	waitEvent(t, f.events, "end")
	waitEvent(t, f.events, "begin")
	waitEvent(t, f.events, "end")
	waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.QueueDepth == 0 })
}

func TestMetricsSinkOpenFailureAndErrorClass(t *testing.T) {
	m := metrics.New()
	bad := apitypes.PCMFormat{SampleRate: 1, Channels: 9, SampleFormat: apitypes.FormatF32LE}
	plugin := &dispatchtest.CountingPlugin{NameVal: testSinkName, WantFmt: &bad}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	router := NewFakeRouter().AddEngine(testEngineName, client)
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{QueueSize: 4, IdleTTL: time.Minute, Metrics: m},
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

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	ev := waitEvent(t, events, "error")
	if got := ErrorClassOf(ev.Err); got != metrics.ErrorSink {
		t.Errorf("error class = %v, want %v (err=%v)", got, metrics.ErrorSink, ev.Err)
	}
	waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkOpensFail == 1 })
	if s := m.Snapshot(); s.FirstChunk.Count != 0 {
		t.Errorf("first chunk samples = %d, want 0 after sink open failure", s.FirstChunk.Count)
	}
}

// slowOpenPlugin is a sink plugin for first-chunk timing tests: Open optionally
// blocks for openDelay and Write optionally fails.
type slowOpenPlugin struct {
	openDelay time.Duration
	writeErr  error
	writes    atomic.Int64
}

func (p *slowOpenPlugin) Info() apisink.Info {
	return apisink.Info{Name: testSinkName}
}

func (p *slowOpenPlugin) Open(ctx context.Context, _ apisink.Config) error {
	if p.openDelay <= 0 {
		return nil
	}
	t := time.NewTimer(p.openDelay)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *slowOpenPlugin) SupportsStreamConfigurable() bool { return true }

func (p *slowOpenPlugin) Write(_ context.Context, _ apisink.AudioChunk) error {
	if p.writeErr != nil {
		return p.writeErr
	}
	p.writes.Add(1)
	return nil
}

func (p *slowOpenPlugin) Drain(context.Context) error  { return nil }
func (p *slowOpenPlugin) Cancel(context.Context) error { return nil }
func (p *slowOpenPlugin) Close() error                 { return nil }

func newMetricsDispatcher(t *testing.T, sink apisink.Plugin, client *FakeSynthClient, m *metrics.Registry) *Dispatcher {
	t.Helper()
	router := NewFakeRouter().AddEngine(testEngineName, client)
	d, err := New(
		router,
		map[string]apisink.Plugin{testSinkName: sink},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{QueueSize: 4, IdleTTL: time.Minute, Metrics: m},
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
	return d
}

func TestMetricsFirstChunkIncludesSinkOpenDelay(t *testing.T) {
	m := metrics.New()
	const delay = 60 * time.Millisecond
	sink := &slowOpenPlugin{openDelay: delay}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	events := dispatchtest.NewRecordingEvents(16)
	d := newMetricsDispatcher(t, sink, client, m)

	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitEvent(t, events, "begin")
	waitEvent(t, events, "end")
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.Total.Count == 1 })
	if s.FirstChunk.Count != 1 {
		t.Fatalf("first chunk samples = %d, want 1", s.FirstChunk.Count)
	}
	if s.FirstChunk.Min < delay {
		t.Errorf("first chunk min = %v, want >= %v (lazy sink open included)",
			s.FirstChunk.Min, delay)
	}
}

func TestMetricsFirstChunkNotObservedOnWriteFailure(t *testing.T) {
	m := metrics.New()
	sink := &slowOpenPlugin{writeErr: errors.New("write failed")}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	events := dispatchtest.NewRecordingEvents(16)
	d := newMetricsDispatcher(t, sink, client, m)

	if err := d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	ev := waitEvent(t, events, "error")
	if got := ErrorClassOf(ev.Err); got != metrics.ErrorSink {
		t.Errorf("error class = %v, want %v (err=%v)", got, metrics.ErrorSink, ev.Err)
	}
	s := waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.SinkOpensOK == 1 })
	if s.FirstChunk.Count != 0 {
		t.Errorf("first chunk samples = %d, want 0 after write failure", s.FirstChunk.Count)
	}
	if s.SynthStart.Count != 1 {
		t.Errorf("synth start samples = %d, want 1 (PCM arrived before write failure)", s.SynthStart.Count)
	}
	if s.SynthRPC.Count != 1 {
		t.Errorf("synth rpc samples = %d, want 1", s.SynthRPC.Count)
	}
	if s.SinkOpen.Count != 1 {
		t.Errorf("sink open samples = %d, want 1", s.SinkOpen.Count)
	}
	if s.SinkHandoff.Count != 0 {
		t.Errorf("sink handoff samples = %d, want 0 after write failure", s.SinkHandoff.Count)
	}
	if s.SinkUnderruns != 0 {
		t.Errorf("underruns = %d, want 0", s.SinkUnderruns)
	}
	if s.AudioBytesWritten != 0 {
		t.Errorf("audio bytes = %d, want 0 after write failure", s.AudioBytesWritten)
	}
}

type discardEvents struct{}

func (discardEvents) OnBegin(types.MessageID)             {}
func (discardEvents) OnEnd(types.MessageID)               {}
func (discardEvents) OnCancel(types.MessageID)            {}
func (discardEvents) OnIndexMark(types.MessageID, string) {}
func (discardEvents) OnError(types.MessageID, error)      {}

func TestMetricsQueueDepthNeverNegativeUnderTraffic(t *testing.T) {
	m := metrics.New()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	f := newFixtureWithClient(t, client, Config{QueueSize: 16, IdleTTL: time.Minute, Metrics: m})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(f.d, ctx)
	})

	var negative atomic.Bool
	stop := make(chan struct{})
	var scrapeWG sync.WaitGroup
	for i := 0; i < 3; i++ {
		scrapeWG.Add(1)
		go func() {
			defer scrapeWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if m.Snapshot().QueueDepth < 0 {
					negative.Store(true)
				}
				var b strings.Builder
				_ = m.WritePrometheus(&b)
				runtime.Gosched()
			}
		}()
	}

	events := discardEvents{}
	var accepted uint64
	// Burst traffic: mixes concurrent pickup with accepts and queue-full
	// rejections.
	for i := 0; i < 400; i++ {
		req := makeReq(1, types.MessageID(i+1), types.PriorityMessage, events)
		if err := f.d.Enqueue(t.Context(), req); err != nil {
			if !errors.Is(err, ErrQueueFull) {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			continue
		}
		accepted++
	}
	// Let the burst drain before the sequential phase so the bounded queue
	// has room for the one-at-a-time handoffs.
	waitSnapshot(t, m, func(s metrics.Snapshot) bool {
		return s.QueueDwell.Count == accepted && s.QueueDepth == 0
	})
	// Sequential handoffs to an idle worker: the enqueue-to-pickup window
	// the pre-fix increment-after-send ordering could expose.
	for i := 0; i < 100; i++ {
		before := m.Snapshot().QueueDwell.Count
		req := makeReq(1, types.MessageID(1000+i), types.PriorityMessage, events)
		if err := f.d.Enqueue(t.Context(), req); err != nil {
			t.Fatalf("Enqueue sequential %d: %v", i, err)
		}
		accepted++
		waitSnapshot(t, m, func(s metrics.Snapshot) bool { return s.QueueDwell.Count > before })
	}
	waitSnapshot(t, m, func(s metrics.Snapshot) bool {
		return s.QueueDwell.Count == accepted && s.QueueDepth == 0
	})
	close(stop)
	scrapeWG.Wait()
	if negative.Load() {
		t.Fatal("queue depth went negative during enqueue/dequeue")
	}
	if accepted == 0 {
		t.Fatal("no requests were accepted")
	}
}

func TestMetricsDeadEngineErrorClass(t *testing.T) {
	m := metrics.New()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	f := newFixtureWithClient(t, client, Config{QueueSize: 4, IdleTTL: time.Minute, Metrics: m})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(f.d, ctx)
	})
	f.router.MarkDead(testEngineName)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	ev := waitEvent(t, f.events, "error")
	if got := ErrorClassOf(ev.Err); got != metrics.ErrorEngineDead {
		t.Errorf("error class = %v, want %v (err=%v)", got, metrics.ErrorEngineDead, ev.Err)
	}
	if !IsEngineDead(ev.Err) {
		t.Errorf("error no longer wraps ErrEngineDead: %v", ev.Err)
	}
}
