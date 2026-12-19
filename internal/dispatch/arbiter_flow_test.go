package dispatch

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	"voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// hookSink is a configurable pkg/api/sink.Plugin used to drive the arbiter
// tests. Hooks must only touch state they synchronise themselves: the arbiter
// guarantees that at most one device operation runs at a time.
type hookSink struct {
	name      string
	streamCfg bool
	openFn    func(context.Context, apisink.Config) error
	writeFn   func(context.Context, apisink.AudioChunk) error
	drainFn   func(context.Context) error
	cancelFn  func(context.Context) error
	closeFn   func() error
}

func (s *hookSink) Info() apisink.Info {
	n := s.name
	if n == "" {
		n = "rec"
	}
	return apisink.Info{Name: n}
}
func (s *hookSink) SupportsStreamConfigurable() bool { return s.streamCfg }
func (s *hookSink) Open(ctx context.Context, cfg apisink.Config) error {
	if s.openFn != nil {
		return s.openFn(ctx, cfg)
	}
	return nil
}
func (s *hookSink) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	if s.writeFn != nil {
		return s.writeFn(ctx, chunk)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}
func (s *hookSink) Drain(ctx context.Context) error {
	if s.drainFn != nil {
		return s.drainFn(ctx)
	}
	return nil
}
func (s *hookSink) Cancel(ctx context.Context) error {
	if s.cancelFn != nil {
		return s.cancelFn(ctx)
	}
	return nil
}
func (s *hookSink) Close() error {
	if s.closeFn != nil {
		return s.closeFn()
	}
	return nil
}

var pcm22050 = apitypes.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: apitypes.FormatS16LE}

func taggedChunks(tag byte, n int) []*enginev1.AudioChunk {
	out := make([]*enginev1.AudioChunk, n)
	for i := range out {
		out[i] = &enginev1.AudioChunk{
			Pcm:        []byte{tag, byte(i)},
			SampleRate: 22050,
			Channels:   1,
			Format:     enginev1.PCMFormat_PCM_S16LE,
		}
	}
	return out
}

func newTestDispatcher(t *testing.T, engines map[string]*FakeSynthClient, first apisink.Plugin, factory func() apisink.Plugin, cfg Config) *Dispatcher {
	t.Helper()
	router := NewFakeRouter()
	for name, c := range engines {
		router.AddEngine(name, c)
	}
	config := Config{SinkFactory: func(string) (apisink.Plugin, error) {
		if factory == nil {
			return first, nil
		}
		return factory(), nil
	}}
	if cfg.QueueSize != 0 {
		config.QueueSize = cfg.QueueSize
	}
	if cfg.IdleTTL != 0 {
		config.IdleTTL = cfg.IdleTTL
	}
	if cfg.SinkOpenTimeout != 0 {
		config.SinkOpenTimeout = cfg.SinkOpenTimeout
	}
	if cfg.Metrics != nil {
		config.Metrics = cfg.Metrics
	}
	config.SinkFactory = func(string) (apisink.Plugin, error) {
		if factory == nil {
			return first, nil
		}
		return factory(), nil
	}
	d, err := New(router, map[string]apisink.Plugin{"rec": first},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "", OutputModule: "rec"}, config, dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

func enqueueTest(t *testing.T, d *Dispatcher, client types.ClientID, msg types.MessageID, engine string, pri types.Priority, events EventSink) {
	t.Helper()
	if err := d.Enqueue(t.Context(), Request{
		ClientID: client, Priority: pri, Engine: engine, Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: msg,
	}); err != nil {
		t.Fatalf("Enqueue(%s, %d): %v", engine, msg, err)
	}
}

// testEventLog is a non-blocking EventSink that records every event and lets
// tests wait for a specific (kind, id) without discarding earlier unrelated
// events.
type testEventLog struct {
	mu     sync.Mutex
	events []dispatchtest.Event
	notify chan struct{}
}

func newTestEventLog() *testEventLog {
	return &testEventLog{notify: make(chan struct{}, 1)}
}

func (l *testEventLog) add(ev dispatchtest.Event) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	l.mu.Unlock()
	select {
	case l.notify <- struct{}{}:
	default:
	}
}

func (l *testEventLog) OnBegin(id types.MessageID) {
	l.add(dispatchtest.Event{Kind: "begin", MessageID: id})
}
func (l *testEventLog) OnEnd(id types.MessageID) {
	l.add(dispatchtest.Event{Kind: "end", MessageID: id})
}
func (l *testEventLog) OnCancel(id types.MessageID) {
	l.add(dispatchtest.Event{Kind: "cancel", MessageID: id})
}
func (l *testEventLog) OnIndexMark(id types.MessageID, name string) {
	l.add(dispatchtest.Event{Kind: "mark", MessageID: id, Mark: name})
}
func (l *testEventLog) OnError(id types.MessageID, err error) {
	l.add(dispatchtest.Event{Kind: "error", MessageID: id, Err: err})
}

func (l *testEventLog) wait(t *testing.T, kind string, id types.MessageID, timeout time.Duration) dispatchtest.Event {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		l.mu.Lock()
		for _, ev := range l.events {
			if ev.Kind == kind && (id == 0 || ev.MessageID == id) {
				l.mu.Unlock()
				return ev
			}
		}
		l.mu.Unlock()
		select {
		case <-l.notify:
		case <-deadline.C:
			t.Fatalf("timeout waiting for event kind=%s id=%d; have %v", kind, id, l.all())
		}
	}
}

func (l *testEventLog) all() []dispatchtest.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]dispatchtest.Event(nil), l.events...)
}

func (l *testEventLog) count(kind string, id types.MessageID) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, ev := range l.events {
		if ev.Kind == kind && (id == 0 || ev.MessageID == id) {
			n++
		}
	}
	return n
}

// TestArbiterTripwireTwoEngines pins ADR-0001 S0.1/Sprint 1 single-owner:
// a deliberately non-thread-safe sink shared by two engines must never see
// overlapping calls or interleaved utterance writes. The plain (unsynchronised)
// busy counter is also a -race tripwire: any overlap is reported by the race
// detector as well as the logical assertion.
func TestArbiterTripwireTwoEngines(t *testing.T) {
	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 40), PerChunkDelay: 100 * time.Microsecond}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 40), PerChunkDelay: 100 * time.Microsecond}

	var (
		active     int
		maxActive  int
		violations int
		sequence   []byte
		opens      int
		closes     int
		drains     int
	)
	openStarted := make(chan struct{}, 1)
	openRelease := make(chan struct{})
	sink := &hookSink{name: "rec", openFn: func(context.Context, apisink.Config) error {
		if active != 0 {
			violations++
		}
		active++
		if active > maxActive {
			maxActive = active
		}
		opens++
		select {
		case openStarted <- struct{}{}:
		default:
		}
		<-openRelease
		active--
		return nil
	}, writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
		if active != 0 {
			violations++
		}
		active++
		if active > maxActive {
			maxActive = active
		}
		sequence = append(sequence, chunk.PCM[0])
		time.Sleep(100 * time.Microsecond)
		active--
		return nil
	}, drainFn: func(ctx context.Context) error {
		if active != 0 {
			violations++
		}
		active++
		if active > maxActive {
			maxActive = active
		}
		drains++
		active--
		return nil
	}, cancelFn: func(ctx context.Context) error {
		if active != 0 {
			violations++
		}
		active++
		if active > maxActive {
			maxActive = active
		}
		active--
		return nil
	}, closeFn: func() error {
		if active != 0 {
			violations++
		}
		active++
		if active > maxActive {
			maxActive = active
		}
		closes++
		active--
		return nil
	}}

	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB}, sink, nil, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	enqueueTest(t, d, 2, 2, "b", types.PriorityText, events)

	waitFor(t, 2*time.Second, func() bool { return clientA.SynthCount() >= 1 && clientB.SynthCount() >= 1 })
	select {
	case <-openStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("sink Open never started")
	}
	close(openRelease)

	events.wait(t, "end", 1, 3*time.Second)
	events.wait(t, "end", 2, 3*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if violations != 0 || maxActive != 1 {
		t.Fatalf("sink concurrency violations=%d maxActive=%d want 0 and 1", violations, maxActive)
	}
	if opens != 1 || closes != 1 || drains != 2 {
		t.Fatalf("opens=%d closes=%d drains=%d want 1, 1, 2", opens, closes, drains)
	}
	if len(sequence) != 80 {
		t.Fatalf("writes=%d want 80", len(sequence))
	}
	// Each utterance's writes must be contiguous: one block of 40 As and one
	// block of 40 Bs (either order).
	runA := 0
	for _, b := range sequence {
		if b == 'A' {
			runA++
		}
	}
	if runA != 40 {
		t.Fatalf("A writes=%d want 40", runA)
	}
	switches := 0
	for i := 1; i < len(sequence); i++ {
		if sequence[i] != sequence[i-1] {
			switches++
		}
	}
	if switches > 1 {
		t.Fatalf("interleaved utterance writes: %d switches", switches)
	}
}

// TestArbiterCancelWhileWaiting: A holds the module in a blocking Write; B's
// SPEAK is cancelled while waiting for a lease. B gets 703 promptly without
// touching the sink; A still completes normally with 702.
func TestArbiterCancelWhileWaiting(t *testing.T) {
	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 1)}
	aWriteStarted := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	var mu sync.Mutex
	var writes []byte
	sink := &hookSink{name: "rec", writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
		tag := chunk.PCM[0]
		mu.Lock()
		writes = append(writes, tag)
		mu.Unlock()
		if tag == 'A' {
			select {
			case aWriteStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseA:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}}

	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB}, sink, nil, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-aWriteStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("A's blocking Write never started")
	}

	enqueueTest(t, d, 2, 2, "b", types.PriorityText, events)
	events.wait(t, "begin", 2, 2*time.Second)
	time.Sleep(20 * time.Millisecond) // let B reach Acquire and queue on the arbiter

	start := time.Now()
	d.CancelClient(2)
	ev := events.wait(t, "cancel", 2, time.Second)
	if ev.Kind != "cancel" || time.Since(start) > time.Second {
		t.Fatalf("B cancel event %+v took %s", ev, time.Since(start))
	}
	close(releaseA)
	events.wait(t, "end", 1, 2*time.Second)

	mu.Lock()
	gotWrites := string(writes)
	mu.Unlock()
	if gotWrites != "A" {
		t.Fatalf("sink writes=%q want only A", gotWrites)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// closeTrackHandle instruments a single handle instance. Overlap/bad-order
// checks use atomics so the test itself stays race-free even if the arbiter
// misbehaves (the logical assertions catch the bug).
type closeTrackHandle struct {
	gen             int
	dev             *closeTrackDev
	active          atomic.Int32
	closing         atomic.Bool
	closed          atomic.Bool
	overlap         *atomic.Int32
	closeOverlap    *atomic.Int32
	writeAfterClose *atomic.Int32
	writeCount      atomic.Int32
	closeCount      atomic.Int32
	firstWrite      atomic.Bool
}

type closeTrackDev struct {
	genCounter      atomic.Int32
	openCount       atomic.Int32
	overlap         atomic.Int32
	closeOverlap    atomic.Int32
	writeAfterClose atomic.Int32
	writeEntered    chan struct{}
	failGate        chan struct{}
	handlesMu       sync.Mutex
	handles         []*closeTrackHandle
}

func (h *closeTrackHandle) Info() apisink.Info               { return apisink.Info{Name: "rec"} }
func (h *closeTrackHandle) SupportsStreamConfigurable() bool { return true }
func (h *closeTrackHandle) Open(context.Context, apisink.Config) error {
	h.dev.openCount.Add(1)
	return nil
}
func (h *closeTrackHandle) enter() {
	if h.active.Add(1) != 1 {
		h.dev.overlap.Add(1)
	}
	if h.closing.Load() || h.closed.Load() {
		h.dev.writeAfterClose.Add(1)
	}
}
func (h *closeTrackHandle) leave() { h.active.Add(-1) }
func (h *closeTrackHandle) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	h.enter()
	defer h.leave()
	h.writeCount.Add(1)
	if h.gen == 1 {
		if h.firstWrite.CompareAndSwap(false, true) {
			select {
			case h.dev.writeEntered <- struct{}{}:
			default:
			}
			<-h.dev.failGate
			return errors.New("device gone (ENODEV)")
		}
		return errors.New("device gone (ENODEV)")
	}
	return nil
}
func (h *closeTrackHandle) Drain(ctx context.Context) error {
	h.enter()
	defer h.leave()
	return nil
}
func (h *closeTrackHandle) Cancel(ctx context.Context) error {
	h.enter()
	defer h.leave()
	return nil
}
func (h *closeTrackHandle) Close() error {
	if h.closing.Swap(true) {
		h.dev.overlap.Add(1)
	}
	if h.active.Load() != 0 {
		h.dev.closeOverlap.Add(1)
	}
	h.closeCount.Add(1)
	h.closed.Store(true)
	return nil
}

// TestArbiterDeviceLossWhileWaiterQueued: A's Write fails with device loss
// while B waits for the module. The old handle finishes Cancel then Close with
// no overlap; B reopens a fresh handle and completes; each handle is closed
// exactly once.
func TestArbiterDeviceLossWhileWaiterQueued(t *testing.T) {
	dev := &closeTrackDev{
		writeEntered: make(chan struct{}, 1),
		failGate:     make(chan struct{}),
	}
	var openCount atomic.Int32
	factory := func() apisink.Plugin {
		h := &closeTrackHandle{gen: int(dev.genCounter.Add(1)), dev: dev}
		dev.handlesMu.Lock()
		dev.handles = append(dev.handles, h)
		dev.handlesMu.Unlock()
		openCount.Add(1)
		return h
	}
	first := factory()

	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 1)}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB}, first, func() apisink.Plugin { return factory() }, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-dev.writeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("A's Write never entered")
	}

	enqueueTest(t, d, 2, 2, "b", types.PriorityText, events)
	events.wait(t, "begin", 2, 2*time.Second)
	time.Sleep(20 * time.Millisecond) // B queued on the arbiter

	close(dev.failGate)
	ev := events.wait(t, "error", 1, 2*time.Second)
	if ev.Kind != "error" {
		t.Fatalf("A event=%+v want error", ev)
	}
	events.wait(t, "end", 2, 3*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if got := openCount.Load(); got != 2 {
		t.Fatalf("opens=%d want 2 (fresh handle after device loss)", got)
	}
	if got := dev.overlap.Load(); got != 0 {
		t.Fatalf("handle overlap=%d want 0", got)
	}
	if got := dev.closeOverlap.Load(); got != 0 {
		t.Fatalf("Close overlapped a live op %d times", got)
	}
	if got := dev.writeAfterClose.Load(); got != 0 {
		t.Fatalf("op ran on closed/closing handle %d times", got)
	}
	dev.handlesMu.Lock()
	handles := append([]*closeTrackHandle(nil), dev.handles...)
	dev.handlesMu.Unlock()
	if len(handles) != 2 {
		t.Fatalf("handles=%d want 2", len(handles))
	}
	for i, h := range handles {
		if h.closeCount.Load() != 1 {
			t.Fatalf("handle %d closeCount=%d want 1", i+1, h.closeCount.Load())
		}
	}
	if handles[0].writeCount.Load() != 1 || handles[1].writeCount.Load() != 1 {
		t.Fatalf("writes per handle=%d/%d want 1/1", handles[0].writeCount.Load(), handles[1].writeCount.Load())
	}
}

// TestArbiterResidualCancelBeforeNextWrite: A is cancelled while blocked in
// Drain; the residual Cancel must run exactly once before B's first Write.
func TestArbiterResidualCancelBeforeNextWrite(t *testing.T) {
	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 1)}
	var mu sync.Mutex
	var log []string
	cancels := 0
	drainStarted := make(chan struct{})
	drainA := true
	sink := &hookSink{name: "rec",
		writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			mu.Lock()
			log = append(log, "write:"+string(chunk.PCM[0]))
			mu.Unlock()
			return nil
		},
		drainFn: func(ctx context.Context) error {
			mu.Lock()
			isA := drainA
			if isA {
				drainA = false
				log = append(log, "drain-enter:A")
			}
			mu.Unlock()
			if isA {
				close(drainStarted)
				<-ctx.Done()
				mu.Lock()
				log = append(log, "drain-return:A")
				mu.Unlock()
				return ctx.Err()
			}
			mu.Lock()
			log = append(log, "drain:B")
			mu.Unlock()
			return nil
		},
		cancelFn: func(ctx context.Context) error {
			mu.Lock()
			log = append(log, "cancel")
			cancels++
			mu.Unlock()
			return nil
		},
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB}, sink, nil, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	select {
	case <-drainStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Drain never started")
	}
	enqueueTest(t, d, 2, 2, "b", types.PriorityText, events)
	// B's begin arrives once its first chunk has left the engine and it is
	// about to wait on the arbiter.
	events.wait(t, "begin", 2, 2*time.Second)
	time.Sleep(20 * time.Millisecond)
	d.CancelClient(1)
	events.wait(t, "cancel", 1, 2*time.Second)
	events.wait(t, "end", 2, 3*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), log...)
	gotCancels := cancels
	mu.Unlock()
	want := []string{"write:A", "drain-enter:A", "drain-return:A", "cancel", "write:B", "drain:B"}
	if len(got) != len(want) {
		t.Fatalf("sink log=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sink log=%v want %v", got, want)
		}
	}
	if gotCancels != 1 {
		t.Fatalf("cancel calls=%d want 1", gotCancels)
	}
}

// TestArbiterStreamErrorNoDrainCancelOnce: an engine stream error after PCM
// was written must skip Drain and run Cancel exactly once.
func TestArbiterStreamErrorNoDrainCancelOnce(t *testing.T) {
	client := &FakeSynthClient{Chunks: taggedChunks('E', 2), StreamErr: errors.New("engine failure")}
	var drainCalls, cancelCalls, writes atomic.Int32
	sink := &hookSink{name: "rec",
		writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
			writes.Add(1)
			return nil
		},
		drainFn:  func(context.Context) error { drainCalls.Add(1); return nil },
		cancelFn: func(context.Context) error { cancelCalls.Add(1); return nil },
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": client}, sink, nil, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "error", 1, 2*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if writes.Load() != 2 || drainCalls.Load() != 0 || cancelCalls.Load() != 1 {
		t.Fatalf("writes=%d drains=%d cancels=%d want 2, 0, 1", writes.Load(), drainCalls.Load(), cancelCalls.Load())
	}
}

// TestArbiterShutdownActiveAndWaiter: shutdown cancels the active utterance
// and a lease waiter within budget, both get 703, the handle is closed once
// and both arbiter goroutines exit.
func TestArbiterShutdownActiveAndWaiter(t *testing.T) {
	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 1)}
	writeStarted := make(chan struct{}, 1)
	var writes, cancels, closes atomic.Int32
	sink := &hookSink{name: "rec",
		writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
			writes.Add(1)
			select {
			case writeStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		},
		cancelFn: func(context.Context) error { cancels.Add(1); return nil },
		closeFn:  func() error { closes.Add(1); return nil },
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB}, sink, nil, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-writeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("A's Write never entered")
	}
	enqueueTest(t, d, 2, 2, "b", types.PriorityText, events)
	events.wait(t, "begin", 2, 2*time.Second)
	time.Sleep(20 * time.Millisecond) // B waiting for the lease

	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("Shutdown took %s want bounded", el)
	}
	events.wait(t, "cancel", 1, time.Second)
	events.wait(t, "cancel", 2, time.Second)
	if got := d.activeTriples(); got != 0 {
		t.Fatalf("activeTriples=%d want 0", got)
	}
	if writes.Load() != 1 || cancels.Load() != 1 || closes.Load() != 1 {
		t.Fatalf("writes=%d cancels=%d closes=%d want 1, 1, 1 (B never touched sink)", writes.Load(), cancels.Load(), closes.Load())
	}
	arb := d.arbiters["rec"]
	select {
	case <-arb.done:
	case <-time.After(time.Second):
		t.Fatal("arbiter control goroutine did not exit after Shutdown")
	}
	select {
	case <-arb.execDone:
	case <-time.After(time.Second):
		t.Fatal("arbiter executor goroutine did not exit after Shutdown")
	}
}

// TestArbiterPrewarmConcurrentWithSpeak: a concurrent PrewarmSink and SPEAK
// open once and never overlap Open with Write.
func TestArbiterPrewarmConcurrentWithSpeak(t *testing.T) {
	client := &FakeSynthClient{Chunks: taggedChunks('A', 10), PerChunkDelay: 100 * time.Microsecond}
	var (
		active     int
		maxActive  int
		violations int
		opens      int
	)
	sink := &hookSink{name: "rec",
		openFn: func(context.Context, apisink.Config) error {
			if active != 0 {
				violations++
			}
			active++
			if active > maxActive {
				maxActive = active
			}
			opens++
			time.Sleep(20 * time.Millisecond)
			active--
			return nil
		},
		writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
			if active != 0 {
				violations++
			}
			active++
			if active > maxActive {
				maxActive = active
			}
			time.Sleep(100 * time.Microsecond)
			active--
			return nil
		},
		drainFn: func(context.Context) error {
			if active != 0 {
				violations++
			}
			active++
			if active > maxActive {
				maxActive = active
			}
			active--
			return nil
		},
		closeFn: func() error {
			if active != 0 {
				violations++
			}
			active++
			if active > maxActive {
				maxActive = active
			}
			active--
			return nil
		},
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": client}, sink, nil, Config{})
	events := newTestEventLog()
	start := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		<-start
		errCh <- d.PrewarmSink(t.Context(), "rec", pcm22050)
	}()
	go func() {
		<-start
		enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	}()
	close(start)
	events.wait(t, "end", 1, 3*time.Second)
	if err := <-errCh; err != nil {
		t.Fatalf("PrewarmSink: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if violations != 0 || maxActive != 1 {
		t.Fatalf("violations=%d maxActive=%d want 0, 1", violations, maxActive)
	}
	if opens != 1 {
		t.Fatalf("opens=%d want 1", opens)
	}
}

func goroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	fields := strings.Fields(string(buf[:n]))
	if len(fields) < 2 {
		return 0
	}
	id, _ := strconv.ParseUint(fields[1], 10, 64)
	return id
}

func recordGID(m map[string]map[uint64]bool, kind string) {
	if m == nil {
		return
	}
	gid := goroutineID()
	if m[kind] == nil {
		m[kind] = map[uint64]bool{}
	}
	m[kind][gid] = true
}

// TestArbiterSingleCaller: Write/Drain/Cancel/Close all run on one long-lived
// executor goroutine; Open is serialized and never overlaps another device op.
func TestArbiterSingleCaller(t *testing.T) {
	clientOK := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	clientErr := &FakeSynthClient{Chunks: taggedChunks('B', 1), StreamErr: errors.New("stream failed")}
	var mu sync.Mutex
	gids := map[string]map[uint64]bool{}
	openCalls := 0
	var inFlight atomic.Int32
	var overlaps atomic.Int32
	enter := func(kind string) func() {
		if inFlight.Add(1) != 1 {
			overlaps.Add(1)
		}
		mu.Lock()
		recordGID(gids, kind)
		mu.Unlock()
		return func() { inFlight.Add(-1) }
	}
	sink := &hookSink{name: "rec",
		openFn: func(context.Context, apisink.Config) error {
			defer enter("open")()
			openCalls++
			time.Sleep(5 * time.Millisecond)
			return nil
		},
		writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
			defer enter("write")()
			return nil
		},
		drainFn:  func(context.Context) error { defer enter("drain")(); return nil },
		cancelFn: func(context.Context) error { defer enter("cancel")(); return nil },
		closeFn:  func() error { defer enter("close")(); return nil },
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientOK, "b": clientErr}, sink, nil, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "end", 1, 2*time.Second)
	enqueueTest(t, d, 2, 2, "b", types.PriorityText, events)
	events.wait(t, "error", 2, 2*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if overlaps.Load() != 0 {
		t.Fatalf("device ops overlapped %d times", overlaps.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if openCalls != 1 {
		t.Fatalf("open calls=%d want 1", openCalls)
	}
	execID := uint64(0)
	for _, kind := range []string{"write", "drain", "cancel", "close"} {
		if len(gids[kind]) != 1 {
			t.Fatalf("%s ran on %d goroutines (%v), want 1", kind, len(gids[kind]), gids[kind])
		}
		var id uint64
		for gid := range gids[kind] {
			id = gid
		}
		if execID == 0 {
			execID = id
		} else if id != execID {
			t.Fatalf("%s goroutine=%d, want executor goroutine %d", kind, id, execID)
		}
	}
}

// TestArbiterWedgedOpContainment: a Write that ignores cancellation beyond
// the teardown budget marks the module stuck; queued/new leases fail fast
// with ErrSinkStuck and no second handle is opened until the op returns.
func TestArbiterWedgedOpContainment(t *testing.T) {
	releaseWedged := make(chan struct{})
	writeEntered := make(chan struct{}, 1)
	var opens atomic.Int32
	var mu sync.Mutex
	gen := 0
	mk := func() apisink.Plugin {
		mu.Lock()
		gen++
		myGen := gen
		mu.Unlock()
		opens.Add(1)
		return &hookSink{name: "rec",
			writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
				if myGen != 1 {
					return nil
				}
				select {
				case writeEntered <- struct{}{}:
				default:
				}
				<-releaseWedged // deliberately ignores ctx
				return nil
			},
		}
	}
	first := mk()
	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 1)}
	clientC := &FakeSynthClient{Chunks: taggedChunks('C', 1)}
	reg := metrics.New()
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB, "c": clientC}, first, func() apisink.Plugin { return mk() }, Config{Metrics: reg})
	d.arbiters["rec"].teardownBudget = 60 * time.Millisecond
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-writeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("A's wedged Write never entered")
	}
	enqueueTest(t, d, 2, 2, "b", types.PriorityText, events)
	events.wait(t, "begin", 2, 2*time.Second)
	time.Sleep(10 * time.Millisecond) // B queued

	d.CancelClient(1) // cancels A's op ctx; the sink ignores it
	ev := events.wait(t, "error", 2, 2*time.Second)
	if !errors.Is(ev.Err, ErrSinkStuck) {
		t.Fatalf("B error=%v want ErrSinkStuck", ev.Err)
	}
	if got := reg.Snapshot().SinkStuckEvents; got != 1 {
		t.Fatalf("SinkStuckEvents=%d want 1", got)
	}

	// While stuck, a new SPEAK fails fast without opening another handle.
	start := time.Now()
	enqueueTest(t, d, 3, 3, "c", types.PriorityText, events)
	evC := events.wait(t, "error", 3, time.Second)
	if !errors.Is(evC.Err, ErrSinkStuck) || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("C error=%v after %s, want fast ErrSinkStuck", evC.Err, time.Since(start))
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("opens=%d while stuck want 1", got)
	}

	// Let the wedged op return: recovery invalidates the old handle and a
	// subsequent SPEAK reopens fresh.
	close(releaseWedged)
	events.wait(t, "cancel", 1, 2*time.Second)
	enqueueTest(t, d, 4, 4, "a", types.PriorityText, events)
	events.wait(t, "end", 4, 3*time.Second)
	if got := opens.Load(); got != 2 {
		t.Fatalf("opens=%d after recovery want 2", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// TestArbiterDevicePreemption: a strictly higher-priority lease preempts the
// active lease at the device; residual Cancel runs before the preempting
// lease's first Write and the preempted message gets exactly one 703.
func TestArbiterDevicePreemption(t *testing.T) {
	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 2)}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 1)}
	aWriteStarted := make(chan struct{}, 1)
	var mu sync.Mutex
	var log []string
	sink := &hookSink{name: "rec",
		writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
			tag := chunk.PCM[0]
			mu.Lock()
			log = append(log, "write:"+string(tag))
			mu.Unlock()
			if tag == 'A' {
				select {
				case aWriteStarted <- struct{}{}:
				default:
				}
				<-ctx.Done() // preemption cancels the active lease ctx
				mu.Lock()
				log = append(log, "write-cancel:A")
				mu.Unlock()
				return ctx.Err()
			}
			return nil
		},
		drainFn: func(ctx context.Context) error {
			mu.Lock()
			log = append(log, "drain")
			mu.Unlock()
			return nil
		},
		cancelFn: func(ctx context.Context) error {
			mu.Lock()
			log = append(log, "cancel")
			mu.Unlock()
			return nil
		},
	}
	reg := metrics.New()
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB}, sink, nil, Config{Metrics: reg})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-aWriteStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("A's Write never entered")
	}
	enqueueTest(t, d, 2, 2, "b", types.PriorityImportant, events)
	events.wait(t, "cancel", 1, 2*time.Second)
	events.wait(t, "begin", 2, 2*time.Second)
	events.wait(t, "end", 2, 2*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), log...)
	mu.Unlock()
	cancelIdx, writeBIdx, writeAIdx := -1, -1, -1
	for i, e := range got {
		switch e {
		case "cancel":
			if cancelIdx < 0 {
				cancelIdx = i
			}
		case "write:B":
			writeBIdx = i
		case "write:A":
			writeAIdx = i
		}
	}
	if writeAIdx < 0 || writeBIdx < 0 || cancelIdx < 0 {
		t.Fatalf("sink log=%v missing expected entries", got)
	}
	if !(writeAIdx < cancelIdx && cancelIdx < writeBIdx) {
		t.Fatalf("sink log=%v want write:A < cancel < write:B", got)
	}
	snap := reg.Snapshot()
	if snap.PreemptionsActive != 1 {
		t.Fatalf("PreemptionsActive=%d want 1", snap.PreemptionsActive)
	}
	if snap.SinkResidualCancels == 0 {
		t.Fatalf("SinkResidualCancels=0 want >=1 for preemption residual cancel")
	}
	if got := events.count("cancel", 1); got != 1 {
		t.Fatalf("preempted message 1 cancel events=%d want 1", got)
	}
	if got := events.count("end", 1) + events.count("error", 1); got != 0 {
		t.Fatalf("preempted message 1 got %d non-cancel terminal events", got)
	}
}

// TestArbiterSamePriorityDoesNotPreempt: a same-priority TEXT arrival must
// wait for the active TEXT instead of cancelling it.
func TestArbiterSamePriorityDoesNotPreempt(t *testing.T) {
	clientA := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	clientB := &FakeSynthClient{Chunks: taggedChunks('B', 1)}
	writeStarted := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	var mu sync.Mutex
	var log []string
	sink := &hookSink{name: "rec",
		writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
			tag := chunk.PCM[0]
			mu.Lock()
			log = append(log, "write:"+string(tag))
			mu.Unlock()
			if tag == 'A' {
				select {
				case writeStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseA:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
		drainFn: func(ctx context.Context) error {
			mu.Lock()
			log = append(log, "drain")
			mu.Unlock()
			return nil
		},
		cancelFn: func(context.Context) error {
			mu.Lock()
			log = append(log, "cancel")
			mu.Unlock()
			return nil
		},
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": clientA, "b": clientB}, sink, nil, Config{})
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-writeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("A's Write never entered")
	}
	enqueueTest(t, d, 2, 2, "b", types.PriorityText, events)
	events.wait(t, "begin", 2, 2*time.Second)
	time.Sleep(30 * time.Millisecond)
	// A must still be active; no cancel yet.
	mu.Lock()
	for _, e := range log {
		if e == "cancel" {
			mu.Unlock()
			t.Fatalf("same-priority arrival cancelled the active lease: log=%v", log)
		}
	}
	mu.Unlock()
	close(releaseA)
	events.wait(t, "end", 1, 2*time.Second)
	events.wait(t, "begin", 2, 2*time.Second)
	events.wait(t, "end", 2, 2*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// fakeClock is a race-safe injectable clock for aging tests.
type fakeClock struct {
	now atomic.Int64 // unix nanos
}

func newFakeClock(t time.Time) *fakeClock {
	c := &fakeClock{}
	c.now.Store(t.UnixNano())
	return c
}
func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.now.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.now.Add(int64(d)) }

// TestArbiterLeaseQueuePriorityAndFIFO: with a lease held, waiters are granted
// in lane priority order with FIFO inside a lane.
func TestArbiterLeaseQueuePriorityAndFIFO(t *testing.T) {
	plugin := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{}, plugin, nil, Config{})
	arb := d.arbiters["rec"]
	arb.agingStep = time.Hour
	clk := newFakeClock(time.Unix(1700000000, 0))
	arb.clock = clk.Now

	active, err := arb.Acquire(t.Context(), LeaseRequest{ClientID: 1, Priority: types.PriorityImportant, Format: pcm22050})
	if err != nil {
		t.Fatalf("active Acquire: %v", err)
	}
	type waiter struct {
		name string
		pri  types.Priority
	}
	waiters := []waiter{
		{"progress", types.PriorityProgress},
		{"notif", types.PriorityNotification},
		{"text1", types.PriorityText},
		{"text2", types.PriorityText},
		{"message", types.PriorityMessage},
	}
	type result struct {
		name  string
		lease Lease
		err   error
	}
	results := make(chan result, len(waiters))
	for i, w := range waiters {
		w := w
		id := types.ClientID(i + 2)
		go func() {
			l, err := arb.Acquire(t.Context(), LeaseRequest{ClientID: id, Priority: w.pri, Format: pcm22050})
			results <- result{name: w.name, lease: l, err: err}
		}()
		// Admit one waiter at a time so admission sequence order is fixed.
		wantCount := i + 1
		waitFor(t, 2*time.Second, func() bool { return arb.waitersCount() == wantCount })
	}

	active.Release()
	want := []string{"message", "text1", "text2", "notif", "progress"}
	for _, wantName := range want {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("waiter %s: %v", r.name, r.err)
			}
			if r.name != wantName {
				t.Fatalf("granted %s, want %s", r.name, wantName)
			}
			r.lease.Release()
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout waiting for %s", wantName)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := arb.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestArbiterLeaseQueueAging: aging promotes an old low-priority waiter to
// lane 0 so it is granted ahead of newer higher-priority waiters by sequence.
func TestArbiterLeaseQueueAging(t *testing.T) {
	plugin := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{}, plugin, nil, Config{})
	arb := d.arbiters["rec"]
	arb.agingStep = 50 * time.Millisecond
	clk := newFakeClock(time.Unix(1700000000, 0))
	arb.clock = clk.Now

	active, err := arb.Acquire(t.Context(), LeaseRequest{ClientID: 1, Priority: types.PriorityImportant, Format: pcm22050})
	if err != nil {
		t.Fatalf("active Acquire: %v", err)
	}
	type result struct {
		name  string
		lease Lease
		err   error
	}
	results := make(chan result, 3)
	add := func(name string, id types.ClientID, pri types.Priority) {
		go func() {
			l, err := arb.Acquire(t.Context(), LeaseRequest{ClientID: id, Priority: pri, Format: pcm22050})
			results <- result{name: name, lease: l, err: err}
		}()
	}
	add("progress", 2, types.PriorityProgress)
	waitFor(t, 2*time.Second, func() bool { return arb.waitersCount() == 1 })
	clk.Advance(10 * time.Millisecond)
	add("text", 3, types.PriorityText)
	waitFor(t, 2*time.Second, func() bool { return arb.waitersCount() == 2 })
	clk.Advance(10 * time.Millisecond)
	add("notif", 4, types.PriorityNotification)
	waitFor(t, 2*time.Second, func() bool { return arb.waitersCount() == 3 })
	// +240ms: progress residence 260ms (lane 4-5 -> 0), text 250ms (2-5 -> 0),
	// notif 240ms (3-4 -> 0); all tie at lane 0 and oldest seq wins.
	clk.Advance(240 * time.Millisecond)

	active.Release()
	for _, wantName := range []string{"progress", "text", "notif"} {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("waiter %s: %v", r.name, r.err)
			}
			if r.name != wantName {
				t.Fatalf("granted %s, want %s (aging should promote old progress)", r.name, wantName)
			}
			r.lease.Release()
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout waiting for %s", wantName)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := arb.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestArbiterWedgedOpShutdownBounded: Shutdown with a wedged device op returns
// within the caller's budget, never closes the handle under the live call, and
// a later Shutdown closes it after the op returns.
func TestArbiterWedgedOpShutdownBounded(t *testing.T) {
	releaseWedged := make(chan struct{})
	writeEntered := make(chan struct{}, 1)
	var opens, closes atomic.Int32
	var mu sync.Mutex
	gen := 0
	mk := func() apisink.Plugin {
		mu.Lock()
		gen++
		myGen := gen
		mu.Unlock()
		opens.Add(1)
		return &hookSink{name: "rec",
			writeFn: func(ctx context.Context, chunk apisink.AudioChunk) error {
				if myGen != 1 {
					return nil
				}
				select {
				case writeEntered <- struct{}{}:
				default:
				}
				<-releaseWedged // ignores ctx
				return nil
			},
			closeFn: func() error { closes.Add(1); return nil },
		}
	}
	first := mk()
	client := &FakeSynthClient{Chunks: taggedChunks('A', 1)}
	reg := metrics.New()
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"a": client}, first, func() apisink.Plugin { return mk() }, Config{Metrics: reg})
	d.arbiters["rec"].teardownBudget = 50 * time.Millisecond
	events := newTestEventLog()
	enqueueTest(t, d, 1, 1, "a", types.PriorityText, events)
	events.wait(t, "begin", 1, 2*time.Second)
	select {
	case <-writeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("wedged Write never entered")
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	err := shutdownDispatcher(d, ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown with wedged op err=%v want DeadlineExceeded", err)
	}
	if el := time.Since(start); el > 1*time.Second {
		t.Fatalf("Shutdown took %s with 120ms budget", el)
	}
	if got := closes.Load(); got != 0 {
		t.Fatalf("handle closed %d times while the Write was still live", got)
	}
	if got := reg.Snapshot().SinkStuckEvents; got != 1 {
		t.Fatalf("SinkStuckEvents=%d want 1", got)
	}

	close(releaseWedged)
	events.wait(t, "cancel", 1, 2*time.Second)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := shutdownDispatcher(d, ctx2); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("closes=%d want 1 after recovery shutdown", got)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("opens=%d want 1 (no reopen needed during shutdown)", got)
	}
}
