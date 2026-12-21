package dispatch

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

// funcStream adapts a single Recv closure to SynthStream.
type funcStream struct {
	recv func() (*enginev1.AudioChunk, error)
}

func (s *funcStream) Recv() (*enginev1.AudioChunk, error) { return s.recv() }

// scriptedClient is a SynthClient whose stream behaviour is driven per test.
type scriptedClient struct {
	mu        sync.Mutex
	synths    int
	newStream func(ctx context.Context, req *enginev1.SynthRequest) (SynthStream, error)
	cancels   atomic.Int32
}

func (c *scriptedClient) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (SynthStream, error) {
	c.mu.Lock()
	c.synths++
	c.mu.Unlock()
	return c.newStream(ctx, req)
}

func (c *scriptedClient) Cancel(context.Context, string) error {
	c.cancels.Add(1)
	return nil
}

func (c *scriptedClient) synthCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.synths
}

type scriptedRouter struct {
	client  SynthClient
	ensured atomic.Int32
}

func (r *scriptedRouter) EnsureReady(context.Context, string) (SynthClient, error) {
	r.ensured.Add(1)
	return r.client, nil
}

func (r *scriptedRouter) Catalog(string) (RouterCatalog, bool) {
	return RouterCatalog{Info: &enginev1.EngineInfo{
		Name:            "e",
		ProtocolVersion: enginev1.ProtocolVersion,
		ProtocolMinor:   enginev1.ProtocolMinor,
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsIndexMarks: true,
			SupportsSsml:       true,
			SupportsSpelling:   true,
		},
	}}, true
}

func (r *scriptedRouter) RestartOnWedge(string) {}

func newScriptedDispatcher(t *testing.T, client SynthClient, sink apisink.Plugin, cfg Config) *Dispatcher {
	t.Helper()
	d, err := New(&scriptedRouter{client: client},
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "e", OutputModule: "rec"},
		cfg, dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { shutdownTest(t, d) })
	return d
}

func enqueueOn(t *testing.T, d *Dispatcher, client types.ClientID, id types.MessageID, engine string, pri types.Priority, events EventSink) {
	t.Helper()
	if err := d.Enqueue(t.Context(), Request{
		ClientID: client, Priority: pri, Engine: engine, Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: id,
	}); err != nil {
		t.Fatalf("Enqueue(%s, %d): %v", engine, id, err)
	}
}

// TestCancelAtEOFNoPCMEmitsOnlyCancel: an engine stream that ends with a clean
// io.EOF after the request was cancelled must emit terminal 703 only — never
// 701 BEGIN and never 702 END (ADR-0002 §2.4.4).
func TestCancelAtEOFNoPCMEmitsOnlyCancel(t *testing.T) {
	recvEntered := make(chan struct{}, 1)
	releaseEOF := make(chan struct{})
	client := &scriptedClient{newStream: func(context.Context, *enginev1.SynthRequest) (SynthStream, error) {
		return &funcStream{recv: func() (*enginev1.AudioChunk, error) {
			select {
			case recvEntered <- struct{}{}:
			default:
			}
			<-releaseEOF
			return nil, io.EOF
		}}, nil
	}}
	sink := &hookSink{name: "rec"}
	d := newScriptedDispatcher(t, client, sink, Config{})
	events := newTestEventLog()
	enqueueOn(t, d, 1, 1, "e", types.PriorityText, events)
	select {
	case <-recvEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("stream.Recv never entered")
	}
	d.CancelMessage(1, 1)
	close(releaseEOF)

	events.wait(t, "cancel", 1, 2*time.Second)
	time.Sleep(20 * time.Millisecond)
	if got := events.count("begin", 1); got != 0 {
		t.Fatalf("cancelled no-PCM request emitted begin=%d want 0", got)
	}
	if got := events.count("end", 1); got != 0 {
		t.Fatalf("cancelled no-PCM request emitted end=%d want 0", got)
	}
	if got := events.count("error", 1); got != 0 {
		t.Fatalf("cancelled no-PCM request emitted error=%d want 0", got)
	}
	if got := events.count("cancel", 1); got != 1 {
		t.Fatalf("cancel events=%d want 1 (events=%v)", got, events.all())
	}
}

// TestCancelWhileWaitingForEngineGateDoesNotSynthesize: a request cancelled
// while blocked on the per-engine gate emits 703 and never calls Synthesize.
func TestCancelWhileWaitingForEngineGateDoesNotSynthesize(t *testing.T) {
	gate := make(chan struct{})
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1), GateChan: gate}
	sink := &hookSink{name: "rec"}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"e": client}, sink, nil, Config{})
	t.Cleanup(func() { shutdownTest(t, d) })
	events := newTestEventLog()

	enqueueTest(t, d, 1, 1, "e", types.PriorityImportant, events)
	waitFor(t, 2*time.Second, func() bool { return client.SynthCount() >= 1 })

	enqueueTest(t, d, 2, 2, "e", types.PriorityText, events)
	waitFor(t, 2*time.Second, func() bool {
		d.mu.RLock()
		defer d.mu.RUnlock()
		for k, w := range d.workers {
			if k.ClientID != 2 {
				continue
			}
			w.stateMu.Lock()
			ok := w.active != nil && w.active.req.MessageID == 2
			w.stateMu.Unlock()
			if ok {
				return true
			}
		}
		return false
	})
	time.Sleep(10 * time.Millisecond) // let it reach acquireEngineGate

	d.CancelMessage(2, 2)
	go func() { gate <- struct{}{} }() // release client 1's chunk; gate then unblocks

	events.wait(t, "end", 1, 2*time.Second)
	events.wait(t, "cancel", 2, 2*time.Second)
	time.Sleep(20 * time.Millisecond)
	if got := client.SynthCount(); got != 1 {
		t.Fatalf("Synthesize calls=%d want 1 (cancelled waiter must not call the engine)", got)
	}
	if got := events.count("begin", 2) + events.count("end", 2) + events.count("error", 2); got != 0 {
		t.Fatalf("cancelled waiter emitted %d non-cancel events", got)
	}
	if got := events.count("cancel", 2); got != 1 {
		t.Fatalf("cancelled waiter cancel events=%d want 1 (events=%v)", got, events.all())
	}
}

// TestCancelAtEOFAfterPCMEmitsCancelNoDrain: after PCM was written, a
// cancellation racing with a clean EOF must emit 703 and must not drain/end.
func TestCancelAtEOFAfterPCMEmitsCancelNoDrain(t *testing.T) {
	chunk := &enginev1.AudioChunk{
		Pcm: []byte{1, 2}, SampleRate: 22050, Channels: 1,
		Format: enginev1.PCMFormat_PCM_S16LE,
	}
	eofRelease := make(chan struct{})
	writeDone := make(chan struct{}, 1)
	var recvCalls atomic.Int32
	client := &scriptedClient{newStream: func(context.Context, *enginev1.SynthRequest) (SynthStream, error) {
		return &funcStream{recv: func() (*enginev1.AudioChunk, error) {
			if recvCalls.Add(1) == 1 {
				return chunk, nil
			}
			<-eofRelease
			return nil, io.EOF
		}}, nil
	}}
	var drainCalls, cancelCalls, writeCalls atomic.Int32
	sink := &hookSink{name: "rec",
		writeFn: func(context.Context, apisink.AudioChunk) error {
			writeCalls.Add(1)
			select {
			case writeDone <- struct{}{}:
			default:
			}
			return nil
		},
		drainFn:  func(context.Context) error { drainCalls.Add(1); return nil },
		cancelFn: func(context.Context) error { cancelCalls.Add(1); return nil },
	}
	d := newScriptedDispatcher(t, client, sink, Config{})
	events := newTestEventLog()
	enqueueOn(t, d, 1, 1, "e", types.PriorityText, events)

	select {
	case <-writeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("sink Write never ran")
	}
	waitFor(t, 2*time.Second, func() bool { return recvCalls.Load() >= 2 })

	d.CancelMessage(1, 1)
	close(eofRelease)

	events.wait(t, "cancel", 1, 2*time.Second)
	time.Sleep(20 * time.Millisecond)
	if drainCalls.Load() != 0 {
		t.Fatalf("Drain called %d times want 0 (cancel at EOF)", drainCalls.Load())
	}
	if writeCalls.Load() != 1 {
		t.Fatalf("Write calls=%d want 1", writeCalls.Load())
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("sink Cancel calls=%d want 1 (residual drop)", cancelCalls.Load())
	}
	if got := events.count("begin", 1); got != 1 {
		t.Fatalf("begin events=%d want 1", got)
	}
	if got := events.count("end", 1); got != 0 {
		t.Fatalf("end events=%d want 0", got)
	}
	if got := events.count("error", 1); got != 0 {
		t.Fatalf("error events=%d want 0", got)
	}
	if got := events.count("cancel", 1); got != 1 {
		t.Fatalf("cancel events=%d want 1 (events=%v)", got, events.all())
	}
}

// TestCancelDuringNullStyleDrainEmitsCancelNotEnd: a null-sink-style Drain
// that ignores its context and returns nil must not turn a cancellation
// delivered during Drain into 702 END; the request emits 703 exactly once.
func TestCancelDuringNullStyleDrainEmitsCancelNotEnd(t *testing.T) {
	drainEntered := make(chan struct{}, 1)
	drainRelease := make(chan struct{})
	var drainCalls atomic.Int32
	sink := &hookSink{name: "rec",
		drainFn: func(context.Context) error {
			drainCalls.Add(1)
			select {
			case drainEntered <- struct{}{}:
			default:
			}
			<-drainRelease
			return nil // null-sink style: ignores ctx, reports clean drain
		},
	}
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"e": client}, sink, nil, Config{})
	t.Cleanup(func() { shutdownTest(t, d) })
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "e", types.PriorityText, events)

	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-drainEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Drain never entered")
	}
	d.CancelMessage(1, 1)
	close(drainRelease)

	events.wait(t, "cancel", 1, 2*time.Second)
	time.Sleep(20 * time.Millisecond)
	if got := drainCalls.Load(); got != 1 {
		t.Fatalf("Drain calls=%d want 1", got)
	}
	if got := events.count("begin", 1); got != 1 {
		t.Fatalf("begin events=%d want 1", got)
	}
	if got := events.count("end", 1); got != 0 {
		t.Fatalf("end events=%d want 0 (cancel during Drain)", got)
	}
	if got := events.count("error", 1); got != 0 {
		t.Fatalf("error events=%d want 0", got)
	}
	if got := events.count("cancel", 1); got != 1 {
		t.Fatalf("cancel events=%d want 1 (events=%v)", got, events.all())
	}
}

// TestInvalidPriorityMapsToLowestLane: invalid priorities (including the zero
// value) map to the lowest lane in both laneIndex and effectiveLane.
func TestInvalidPriorityMapsToLowestLane(t *testing.T) {
	now := time.Now()
	for _, p := range []types.Priority{0, -1, types.Priority(laneCount + 2)} {
		if got := laneIndex(p); got != laneCount-1 {
			t.Errorf("laneIndex(%d)=%d want %d", p, got, laneCount-1)
		}
		if got := effectiveLane(p, now, now, defaultAgingStep); got != laneCount-1 {
			t.Errorf("effectiveLane(%d)=%d want %d", p, got, laneCount-1)
		}
	}
	if got := laneIndex(types.PriorityImportant); got != 0 {
		t.Errorf("laneIndex(IMPORTANT)=%d want 0", got)
	}
	if got := effectiveLane(types.PriorityImportant, now, now, defaultAgingStep); got != 0 {
		t.Errorf("effectiveLane(IMPORTANT)=%d want 0", got)
	}
}

// TestFailedOpenPluginClosed: a plugin whose Open fails is closed exactly once
// after Open returns so backend resources allocated before the error do not leak.
func TestFailedOpenPluginClosed(t *testing.T) {
	var closes atomic.Int32
	sink := &hookSink{name: "rec",
		openFn:  func(context.Context, apisink.Config) error { return errors.New("open failed") },
		closeFn: func() error { closes.Add(1); return nil },
	}
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"e": client}, sink, nil, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "e", types.PriorityText, events)
	events.wait(t, "error", 1, 2*time.Second)
	waitFor(t, time.Second, func() bool { return closes.Load() == 1 })
	time.Sleep(20 * time.Millisecond)
	if got := closes.Load(); got != 1 {
		t.Fatalf("failed Open plugin closes=%d want 1", got)
	}
	shutdownTest(t, d)
}

// TestFailedOpenNilFactoryReusesConfiguredPlugin: with no SinkFactory the
// arbiter reuses its configured plugin instance for every Open attempt. A
// failed Open must NOT close that instance (the retry needs it), whereas a
// factory-owned instance is closed (TestFailedOpenPluginClosed).
func TestFailedOpenNilFactoryReusesConfiguredPlugin(t *testing.T) {
	var opens, closes atomic.Int32
	sink := &hookSink{name: "rec",
		openFn: func(context.Context, apisink.Config) error {
			if opens.Add(1) == 1 {
				return errors.New("first open failed")
			}
			return nil
		},
		closeFn: func() error { closes.Add(1); return nil },
	}
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	router := NewFakeRouter().AddEngine("e", client)
	d, err := New(router,
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "e", OutputModule: "rec"},
		Config{}, dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { shutdownTest(t, d) })
	d.arbiters["rec"].backoff = func(int) time.Duration { return 0 }

	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "e", types.PriorityText, events)
	events.wait(t, "error", 1, 2*time.Second)
	time.Sleep(20 * time.Millisecond)
	if got := closes.Load(); got != 0 {
		t.Fatalf("failed Open closed the nil-factory configured plugin %d time(s); want 0", got)
	}

	// Retry on the same configured instance succeeds (Open called again, not
	// on a closed singleton).
	events2 := newTestEventLog()
	enqueueTest(t, d, 1, 2, "e", types.PriorityText, events2)
	events2.wait(t, "end", 2, 2*time.Second)
	if got := opens.Load(); got != 2 {
		t.Fatalf("opens=%d want 2 (retry reuses configured instance)", got)
	}
	if got := closes.Load(); got != 0 {
		t.Fatalf("closes=%d before Shutdown want 0", got)
	}
}

// TestHungFailedOpenCloseContainedAndShutdownBounded: a failing Open whose
// discard Close hangs is tracked by the executor's wedge-timer containment
// (not an untracked detached goroutine): the module marks stuck, a new
// Acquire fails fast with ErrSinkStuck, and Shutdown honours the caller's ctx.
func TestHungFailedOpenCloseContainedAndShutdownBounded(t *testing.T) {
	closeEntered := make(chan struct{}, 1)
	closeDone := make(chan struct{})
	releaseClose := make(chan struct{})
	var opens, closes atomic.Int32
	mk := func() apisink.Plugin {
		opens.Add(1)
		return &hookSink{name: "rec",
			openFn: func(context.Context, apisink.Config) error { return errors.New("open failed") },
			closeFn: func() error {
				closes.Add(1)
				select {
				case closeEntered <- struct{}{}:
				default:
				}
				<-releaseClose
				close(closeDone)
				return nil
			},
		}
	}
	first := mk()
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	router := NewFakeRouter().AddEngine("e", client)
	reg := metrics.New()
	d, err := New(router,
		map[string]apisink.Plugin{"rec": first},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "e", OutputModule: "rec"},
		Config{SinkFactory: func(string) (apisink.Plugin, error) { return mk(), nil }, Metrics: reg},
		dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = shutdownDispatcher(d, context.Background()) })
	d.arbiters["rec"].teardownBudget = 60 * time.Millisecond
	d.arbiters["rec"].backoff = func(int) time.Duration { return 0 }

	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "e", types.PriorityText, events)
	events.wait(t, "error", 1, 2*time.Second)
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("discard Close never entered the executor")
	}

	arb := d.arbiters["rec"]
	start := time.Now()
	lease, err := arb.Acquire(context.Background(), LeaseRequest{
		Module: "rec", ClientID: 2, MessageID: 2,
		Priority: types.PriorityText, Format: pcm22050,
	})
	if !errors.Is(err, ErrSinkStuck) {
		if lease != nil {
			lease.Release()
		}
		t.Fatalf("Acquire during hung discard Close err=%v want ErrSinkStuck", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("Acquire took %s, want bounded by teardown budget", el)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("closes=%d want 1", got)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("opens=%d want 1 (no second Open while Close hangs)", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	if err := shutdownDispatcher(d, ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown with hung discard Close err=%v want DeadlineExceeded", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("Shutdown took %s, want bounded by caller ctx", el)
	}

	close(releaseClose)
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("hung Close did not return after release")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := shutdownDispatcher(d, ctx2); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	select {
	case <-arb.done:
	case <-time.After(time.Second):
		t.Fatal("arbiter control goroutine did not exit")
	}
	select {
	case <-arb.execDone:
	case <-time.After(time.Second):
		t.Fatal("arbiter executor goroutine did not exit")
	}
}

// lateFailSink blocks in Open past the open timeout, then returns an error.
type lateFailSink struct {
	started chan struct{}
	hold    chan struct{}
	closed  *atomic.Int32
}

func (s *lateFailSink) Info() apisink.Info               { return apisink.Info{Name: "rec"} }
func (s *lateFailSink) SupportsStreamConfigurable() bool { return true }
func (s *lateFailSink) Write(context.Context, apisink.AudioChunk) error {
	return nil
}
func (s *lateFailSink) Drain(context.Context) error  { return nil }
func (s *lateFailSink) Cancel(context.Context) error { return nil }
func (s *lateFailSink) Close() error {
	s.closed.Add(1)
	return nil
}
func (s *lateFailSink) Open(context.Context, apisink.Config) error {
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-s.hold
	return errors.New("late open failed")
}

// TestLateFailedOpenPluginClosed: an abandoned Open that later finishes with an
// error also closes its constructed plugin exactly once.
func TestLateFailedOpenPluginClosed(t *testing.T) {
	hold := make(chan struct{})
	started := make(chan struct{}, 1)
	var closed atomic.Int32
	mk := func() apisink.Plugin {
		return &lateFailSink{started: started, hold: hold, closed: &closed}
	}
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"e": client}, mk(),
		func() apisink.Plugin { return mk() }, Config{})
	d.arbiters["rec"].openTimeout = 50 * time.Millisecond
	d.arbiters["rec"].backoff = func(int) time.Duration { return time.Hour }
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "e", types.PriorityText, events)
	events.wait(t, "error", 1, 2*time.Second)
	select {
	case <-started:
	default:
	}
	close(hold)
	waitFor(t, time.Second, func() bool { return closed.Load() == 1 })
	time.Sleep(20 * time.Millisecond)
	if got := closed.Load(); got != 1 {
		t.Fatalf("late failed Open plugin closes=%d want 1", got)
	}
	shutdownTest(t, d)
}

// TestLateSuccessNilFactoryDoesNotCloseConfiguredPlugin: with no SinkFactory
// the configured plugin instance is reused across Open attempts. An abandoned
// Open that succeeds late must NOT queue a Close for it: after a retry has
// succeeded the instance is the arbiter's live handle, and closing it would
// break active leases and every future Open.
func TestLateSuccessNilFactoryDoesNotCloseConfiguredPlugin(t *testing.T) {
	hold := make(chan struct{})
	started := make(chan struct{}, 1)
	var opens, closes atomic.Int32
	sink := &hookSink{name: "rec",
		openFn: func(context.Context, apisink.Config) error {
			if opens.Add(1) == 1 {
				select {
				case started <- struct{}{}:
				default:
				}
				<-hold
				return nil
			}
			return nil
		},
		closeFn: func() error { closes.Add(1); return nil },
	}
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	router := NewFakeRouter().AddEngine("e", client)
	d, err := New(router,
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "e", OutputModule: "rec"},
		Config{}, dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { shutdownTest(t, d) })
	arb := d.arbiters["rec"]
	arb.openTimeout = 50 * time.Millisecond
	arb.lateGrace = 0
	arb.backoff = func(int) time.Duration { return 0 }

	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "e", types.PriorityText, events)
	events.wait(t, "error", 1, 2*time.Second)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first Open never entered")
	}

	// A retry is allowed (lateGrace=0) on the same configured instance while
	// attempt 1 is still blocked inside Open; it succeeds.
	time.Sleep(20 * time.Millisecond)
	events2 := newTestEventLog()
	enqueueTest(t, d, 1, 2, "e", types.PriorityText, events2)
	events2.wait(t, "end", 2, 2*time.Second)
	if got := opens.Load(); got != 2 {
		t.Fatalf("opens=%d want 2 (retry reuses configured instance)", got)
	}

	// Attempt 1 now returns success late. The live configured handle must
	// stay open and keep serving requests.
	close(hold)
	time.Sleep(100 * time.Millisecond)
	if got := closes.Load(); got != 0 {
		t.Fatalf("late success closed the nil-factory configured plugin %d time(s); want 0", got)
	}
	events3 := newTestEventLog()
	enqueueTest(t, d, 1, 3, "e", types.PriorityText, events3)
	events3.wait(t, "end", 3, 2*time.Second)
	if got := closes.Load(); got != 0 {
		t.Fatalf("closes=%d before Shutdown want 0", got)
	}
}

// TestHungCloseContainedAndShutdownBounded: a backend Close that never returns
// is bounded by the teardown budget, marks the module stuck (fast ErrSinkStuck
// to a new Acquire, no second Open), and Shutdown honours the caller's ctx.
func TestHungCloseContainedAndShutdownBounded(t *testing.T) {
	closeEntered := make(chan struct{}, 1)
	closeFinished := make(chan struct{})
	releaseClose := make(chan struct{})
	devErr := errors.New("device lost")
	var opens, closes atomic.Int32
	mk := func() apisink.Plugin {
		opens.Add(1)
		return &hookSink{name: "rec",
			writeFn: func(context.Context, apisink.AudioChunk) error { return devErr },
			closeFn: func() error {
				closes.Add(1)
				select {
				case closeEntered <- struct{}{}:
				default:
				}
				<-releaseClose
				close(closeFinished)
				return nil
			},
		}
	}
	first := mk()
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	reg := metrics.New()
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": client}, first,
		func() apisink.Plugin { return mk() }, Config{Metrics: reg})
	d.arbiters["rec"].teardownBudget = 60 * time.Millisecond
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "error", 1, 2*time.Second)
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Close never entered")
	}

	arb := d.arbiters["rec"]
	start := time.Now()
	lease, err := arb.Acquire(context.Background(), LeaseRequest{
		Module: "rec", ClientID: 2, MessageID: 2,
		Priority: types.PriorityText, Format: pcm22050,
	})
	if !errors.Is(err, ErrSinkStuck) {
		if lease != nil {
			lease.Release()
		}
		t.Fatalf("Acquire during hung Close err=%v want ErrSinkStuck", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("Acquire took %s, want bounded by teardown budget", el)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("opens=%d want 1 (no second handle while Close hangs)", got)
	}
	if got := reg.Snapshot().SinkStuckEvents; got != 1 {
		t.Fatalf("SinkStuckEvents=%d want 1", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	err = shutdownDispatcher(d, ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown with hung Close err=%v want DeadlineExceeded", err)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("Shutdown took %s, want bounded by caller ctx", el)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("opens after Shutdown=%d want 1", got)
	}

	close(releaseClose)
	select {
	case <-closeFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not finish after release")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := shutdownDispatcher(d, ctx2); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("closes=%d want 1", got)
	}
	select {
	case <-arb.done:
	case <-time.After(time.Second):
		t.Fatal("arbiter control goroutine did not exit")
	}
	select {
	case <-arb.execDone:
	case <-time.After(time.Second):
		t.Fatal("arbiter executor goroutine did not exit")
	}
}

// TestPreemptedWriteDeviceErrorMarksHandleBroken: a real device error returned
// by a Write whose lease was already revoked (preempted) must still invalidate
// the handle so the next lease reopens a fresh one.
func TestPreemptedWriteDeviceErrorMarksHandleBroken(t *testing.T) {
	writeEntered := make(chan struct{}, 1)
	releaseWrite := make(chan struct{})
	devErr := errors.New("write: device gone (ENODEV)")
	var opens, closes1, writes1, writes2 atomic.Int32
	var mu sync.Mutex
	gen := 0
	mk := func() apisink.Plugin {
		mu.Lock()
		gen++
		myGen := gen
		mu.Unlock()
		if myGen == 1 {
			return &hookSink{name: "rec",
				openFn: func(context.Context, apisink.Config) error { opens.Add(1); return nil },
				writeFn: func(context.Context, apisink.AudioChunk) error {
					writes1.Add(1)
					select {
					case writeEntered <- struct{}{}:
					default:
					}
					<-releaseWrite // ignores ctx; returns a real device error
					return devErr
				},
				closeFn: func() error { closes1.Add(1); return nil },
			}
		}
		return &hookSink{name: "rec",
			openFn: func(context.Context, apisink.Config) error { opens.Add(1); return nil },
			writeFn: func(context.Context, apisink.AudioChunk) error {
				writes2.Add(1)
				return nil
			},
		}
	}
	first := mk()
	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 1)}
	reg := metrics.New()
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB},
		first, func() apisink.Plugin { return mk() }, Config{Metrics: reg})
	t.Cleanup(func() { shutdownTest(t, d) })
	events := newTestEventLog()

	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-writeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("A's Write never entered")
	}

	// A different triple's IMPORTANT request preempts A's active lease.
	enqueueTest(t, d, 2, 2, "b", types.PriorityImportant, events)
	events.wait(t, "begin", 2, 2*time.Second)
	waitFor(t, 2*time.Second, func() bool { return reg.Snapshot().PreemptionsActive == 1 })

	close(releaseWrite)
	events.wait(t, "cancel", 1, 2*time.Second)
	events.wait(t, "end", 2, 3*time.Second)

	if got := events.count("error", 2); got != 0 {
		t.Fatalf("preempting message got %d error events want 0 (events=%v)", got, events.all())
	}
	if got := events.count("cancel", 1); got != 1 {
		t.Fatalf("preempted message cancel events=%d want 1", got)
	}
	if got := opens.Load(); got != 2 {
		t.Fatalf("opens=%d want 2 (device error on revoked lease must reopen)", got)
	}
	waitFor(t, time.Second, func() bool { return closes1.Load() == 1 })
	if got := writes1.Load(); got != 1 {
		t.Fatalf("old handle writes=%d want 1", got)
	}
	if got := writes2.Load(); got != 1 {
		t.Fatalf("fresh handle writes=%d want 1", got)
	}
}

func newTwoModuleShutdownDispatcher(t *testing.T, sinkA, sinkB apisink.Plugin) *Dispatcher {
	t.Helper()
	router := NewFakeRouter().AddEngine("e", &FakeSynthClient{Chunks: taggedChunks('S', 1)})
	d, err := New(router,
		map[string]apisink.Plugin{"a": sinkA, "b": sinkB},
		map[string]apisink.Config{"a": {Name: "a"}, "b": {Name: "b"}},
		Defaults{Engine: "e", OutputModule: "a"},
		Config{}, dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

// TestShutdownClosesArbitersConcurrentlyWithinCallerBudget: the Shutdown close
// phase honours the caller's deadline and closes output arbiters in parallel,
// so one slow/hung Close cannot delay or hide the others.
func TestShutdownClosesArbitersConcurrentlyWithinCallerBudget(t *testing.T) {
	closeEntered := make(chan string, 2)
	release := make(chan struct{})
	mk := func(name string) apisink.Plugin {
		return &hookSink{name: name, closeFn: func() error {
			closeEntered <- name
			<-release
			return nil
		}}
	}
	d := newTwoModuleShutdownDispatcher(t, mk("a"), mk("b"))
	events := newTestEventLog()
	for i, mod := range []string{"a", "b"} {
		if err := d.Enqueue(t.Context(), Request{
			ClientID: types.ClientID(i + 1), Priority: types.PriorityText,
			Engine: "e", Voice: "v", OutputMod: mod, Text: "hi",
			Events: events, MessageID: types.MessageID(i + 1),
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", mod, err)
		}
	}
	events.wait(t, "end", 1, 3*time.Second)
	events.wait(t, "end", 2, 3*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- shutdownDispatcher(d, ctx) }()

	got := map[string]bool{}
	deadline := time.NewTimer(120 * time.Millisecond)
	defer deadline.Stop()
	for len(got) < 2 {
		select {
		case name := <-closeEntered:
			got[name] = true
		case <-deadline.C:
			t.Fatalf("closes entered=%v want both arbiters closing concurrently", got)
		}
	}
	select {
	case err := <-shutdownErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown err=%v want DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Shutdown did not return within the caller budget")
	}

	close(release)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := shutdownDispatcher(d, ctx2); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}
