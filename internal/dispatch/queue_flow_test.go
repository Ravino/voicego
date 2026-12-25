package dispatch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

func enqReq(d *Dispatcher, client types.ClientID, id types.MessageID, pri types.Priority, events EventSink) error {
	return d.Enqueue(context.Background(), Request{
		ClientID: client, Priority: pri, Engine: "fake", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: id,
	})
}

func newGatedDispatcher(t *testing.T, cfg Config) (*Dispatcher, *FakeSynthClient, chan struct{}) {
	t.Helper()
	gate := make(chan struct{})
	client := &FakeSynthClient{Chunks: taggedChunks('X', 1), GateChan: gate}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"fake": client}, &dispatchtest.CountingPlugin{NameVal: "rec"}, nil, cfg)
	return d, client, gate
}

func releaseGate(t *testing.T, gate chan struct{}) {
	t.Helper()
	select {
	case gate <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout releasing gate")
	}
}

func shutdownTest(t *testing.T, d *Dispatcher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func (l *testEventLog) terminalCount(id types.MessageID) int {
	return l.count("end", id) + l.count("cancel", id) + l.count("error", id)
}

// TestQueueBoundProperty: under concurrent Enqueue + worker pop, pending stays
// <= QueueSize at all times and resident requests <= QueueSize+1. No channel
// drain step exists any more to create a second unbounded buffer.
func TestQueueBoundProperty(t *testing.T) {
	const queueSize = 2
	d, client, gate := newGatedDispatcher(t, Config{QueueSize: queueSize})
	events := newTestEventLog()

	var accepted, rejected atomic.Int64
	var maxPending, maxResident atomic.Int32
	stopSampler := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		for {
			select {
			case <-stopSampler:
				return
			default:
			}
			d.mu.RLock()
			for _, w := range d.workers {
				w.stateMu.Lock()
				pending := w.pending
				active := 0
				if w.active != nil {
					active = 1
				}
				w.stateMu.Unlock()
				if int32(pending) > maxPending.Load() {
					maxPending.Store(int32(pending))
				}
				if int32(pending+active) > maxResident.Load() {
					maxResident.Store(int32(pending + active))
				}
			}
			d.mu.RUnlock()
		}
	}()

	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < 20; i++ {
				id := types.MessageID(g*100 + i + 1)
				err := enqReq(d, 1, id, types.PriorityMessage, events)
				switch {
				case err == nil:
					accepted.Add(1)
				case errors.Is(err, ErrQueueFull):
					rejected.Add(1)
				default:
					t.Errorf("Enqueue: %v", err)
				}
			}
		}(g)
	}
	close(start)
	// Let producers saturate the blocked worker before releasing the engine.
	time.Sleep(10 * time.Millisecond)
	stopRelease := make(chan struct{})
	releaseDone := make(chan struct{})
	go func() {
		defer close(releaseDone)
		for {
			select {
			case gate <- struct{}{}:
			case <-stopRelease:
				return
			}
		}
	}()
	wg.Wait()
	waitFor(t, 5*time.Second, func() bool {
		terminal := 0
		events.mu.Lock()
		for _, ev := range events.events {
			if ev.Kind == "end" || ev.Kind == "cancel" || ev.Kind == "error" {
				terminal++
			}
		}
		events.mu.Unlock()
		return int64(terminal) >= accepted.Load()
	})
	close(stopRelease)
	<-releaseDone
	close(stopSampler)
	<-samplerDone

	if accepted.Load() == 0 || rejected.Load() == 0 {
		t.Fatalf("accepted=%d rejected=%d want both > 0 (bound must be exercised)", accepted.Load(), rejected.Load())
	}
	if got := maxPending.Load(); got > queueSize {
		t.Fatalf("max pending=%d > QueueSize=%d", got, queueSize)
	}
	if got := maxResident.Load(); got > queueSize+1 {
		t.Fatalf("max resident=%d > QueueSize+1=%d", got, queueSize+1)
	}
	_ = client
	shutdownTest(t, d)
}

// TestQueuePriorityLanesAndFIFO fills every lane while an IMPORTANT request is
// active and checks dequeue order: lane priority then FIFO by admission order.
func TestQueuePriorityLanesAndFIFO(t *testing.T) {
	d, client, gate := newGatedDispatcher(t, Config{QueueSize: 16})
	events := newTestEventLog()

	if err := enqReq(d, 1, 1, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	waitFor(t, time.Second, func() bool { return client.SynthCount() >= 1 })
	// Enqueue high-to-low so each new request preempts nothing that is pending.
	// One MESSAGE and one TEXT keep equal-priority grouping and NOTIFICATION
	// immediate-cancel out of the lane-ordering assertion.
	pending := []struct {
		id  types.MessageID
		pri types.Priority
	}{
		{2, types.PriorityImportant},
		{3, types.PriorityMessage},
		{4, types.PriorityMessage},
		{5, types.PriorityText},
		{6, types.PriorityProgress},
	}
	for _, p := range pending {
		if err := enqReq(d, 1, p.id, p.pri, events); err != nil {
			t.Fatalf("Enqueue %d: %v", p.id, err)
		}
	}
	if got := events.count("cancel", 0); got != 0 {
		t.Fatalf("unexpected preemption cancels=%d", got)
	}

	for _, id := range []types.MessageID{1, 2, 3, 4, 5, 6} {
		releaseGate(t, gate)
		events.wait(t, "begin", id, 2*time.Second)
		events.wait(t, "end", id, 2*time.Second)
	}
	shutdownTest(t, d)
}

// TestQueueAgingWithInjectableClock: a low-priority request aged to lane 0 is
// dequeued ahead of a newer higher-priority request (oldest admission wins).
func TestQueueAgingWithInjectableClock(t *testing.T) {
	d, client, gate := newGatedDispatcher(t, Config{QueueSize: 8})
	clk := newFakeClock(time.Unix(1700000000, 0))
	d.clock = clk.Now
	d.agingStep = 50 * time.Millisecond
	events := newTestEventLog()

	if err := enqReq(d, 1, 1, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	waitFor(t, time.Second, func() bool { return client.SynthCount() >= 1 })
	if err := enqReq(d, 1, 2, types.PriorityText, events); err != nil {
		t.Fatalf("Enqueue text: %v", err)
	}
	clk.Advance(10 * time.Millisecond)
	// MESSAGE does not preempt pending TEXT in voicego's strict-higher table,
	// and the equal-priority grouping rule applies only to TEXT/NOTIFICATION,
	// so both queue behind the active IMPORTANT.
	if err := enqReq(d, 1, 3, types.PriorityMessage, events); err != nil {
		t.Fatalf("Enqueue message: %v", err)
	}
	// +250ms: text residence 260ms -> lane 2 - 5 -> 0; message residence
	// 250ms -> lane 1 - 5 -> 0. Oldest sequence (text) wins the tie;
	// without aging MESSAGE would be selected first.
	clk.Advance(250 * time.Millisecond)

	releaseGate(t, gate)
	events.wait(t, "end", 1, 2*time.Second)
	releaseGate(t, gate)
	events.wait(t, "begin", 2, 2*time.Second)
	events.wait(t, "end", 2, 2*time.Second)
	releaseGate(t, gate)
	events.wait(t, "begin", 3, 2*time.Second)
	events.wait(t, "end", 3, 2*time.Second)
	shutdownTest(t, d)
}

// TestQueueFullPreemptionOnAdmission: a full queue admits a preempting
// IMPORTANT request by removing preemptible pending work and cancelling the
// active lower-priority request; each victim gets exactly one 703.
func TestQueueFullPreemptionOnAdmission(t *testing.T) {
	d, client, gate := newGatedDispatcher(t, Config{QueueSize: 2})
	events := newTestEventLog()
	if err := enqReq(d, 1, 1, types.PriorityText, events); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	waitFor(t, time.Second, func() bool { return client.SynthCount() >= 1 })
	if err := enqReq(d, 1, 2, types.PriorityText, events); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if err := enqReq(d, 1, 3, types.PriorityText, events); err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}
	if err := enqReq(d, 1, 4, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue IMPORTANT on full queue: %v", err)
	}
	for _, id := range []types.MessageID{1, 2, 3} {
		events.wait(t, "cancel", id, 2*time.Second)
	}
	// The active id1 was streaming before its first chunk was released, so it
	// never emitted BEGIN; queued ids 2/3 were cancelled-before-start.
	releaseGate(t, gate)
	events.wait(t, "begin", 4, 2*time.Second)
	events.wait(t, "end", 4, 2*time.Second)
	for _, id := range []types.MessageID{1, 2, 3} {
		if got := events.count("cancel", id); got != 1 {
			t.Fatalf("id %d cancel count=%d want 1", id, got)
		}
		if got := events.count("begin", id); got != 0 {
			t.Fatalf("id %d emitted begin=%d want 0", id, got)
		}
	}
	shutdownTest(t, d)
}

// TestQueueFullNoPreemptionZeroSideEffects: when nothing pending is
// preemptible, overflow returns ErrQueueFull, invokes no admission callback,
// emits no events and keeps existing pending work intact.
func TestQueueFullNoPreemptionZeroSideEffects(t *testing.T) {
	d, client, gate := newGatedDispatcher(t, Config{QueueSize: 2})
	events := newTestEventLog()
	if err := enqReq(d, 1, 1, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	waitFor(t, time.Second, func() bool { return client.SynthCount() >= 1 })
	if err := enqReq(d, 1, 2, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if err := enqReq(d, 1, 3, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}
	var callbackCalled atomic.Bool
	err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityImportant, Engine: "fake", Voice: "v",
		OutputMod: "rec", Text: "full", Events: events, MessageID: 4,
	}, func() { callbackCalled.Store(true) })
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Enqueue full err=%v want ErrQueueFull", err)
	}
	if callbackCalled.Load() {
		t.Fatal("onAdmitted callback ran for a rejected Enqueue")
	}
	if got := events.count("cancel", 0); got != 0 {
		t.Fatalf("rejected overflow emitted %d cancel events, want 0", got)
	}
	for _, id := range []types.MessageID{1, 2, 3} {
		releaseGate(t, gate)
		events.wait(t, "begin", id, 2*time.Second)
		events.wait(t, "end", id, 2*time.Second)
	}
	if got := events.count("begin", 4) + events.count("cancel", 4) + events.count("end", 4); got != 0 {
		t.Fatalf("rejected message 4 emitted %d events", got)
	}
	shutdownTest(t, d)
}

// TestQueuePreemptionKeepsNonPreemptible: queued preemption removes only
// victims that satisfy ShouldPreempt; an already pending IMPORTANT survives a
// newer IMPORTANT arrival.
func TestQueuePreemptionKeepsNonPreemptible(t *testing.T) {
	d, client, gate := newGatedDispatcher(t, Config{QueueSize: 4})
	events := newTestEventLog()
	if err := enqReq(d, 1, 1, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	waitFor(t, time.Second, func() bool { return client.SynthCount() >= 1 })
	if err := enqReq(d, 1, 2, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	if err := enqReq(d, 1, 3, types.PriorityText, events); err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}
	// IMPORTANT 4 preempts pending TEXT 3 but keeps pending IMPORTANT 2 and
	// does not cancel the active IMPORTANT 1.
	if err := enqReq(d, 1, 4, types.PriorityImportant, events); err != nil {
		t.Fatalf("Enqueue 4: %v", err)
	}
	events.wait(t, "cancel", 3, 2*time.Second)
	if got := events.count("cancel", 1) + events.count("cancel", 2) + events.count("cancel", 4); got != 0 {
		t.Fatalf("non-victims received cancel events=%d", got)
	}
	releaseGate(t, gate)
	events.wait(t, "end", 1, 2*time.Second)
	releaseGate(t, gate)
	events.wait(t, "end", 2, 2*time.Second)
	releaseGate(t, gate)
	events.wait(t, "end", 4, 2*time.Second)
	if got := events.count("begin", 3); got != 0 {
		t.Fatalf("preempted queued id3 emitted begin=%d", got)
	}
	shutdownTest(t, d)
}

// TestQueuePreemptionCancelRaceExactlyOneTerminal races an IMPORTANT
// preemption admission against CancelClient on the same triple. Every message
// that is admitted ends with exactly one terminal event and nothing after it.
func TestQueuePreemptionCancelRaceExactlyOneTerminal(t *testing.T) {
	for iter := 0; iter < 10; iter++ {
		gate := make(chan struct{})
		client := &FakeSynthClient{Chunks: taggedChunks('X', 1), GateChan: gate}
		d := newTestDispatcher(t, map[string]*FakeSynthClient{"fake": client}, &dispatchtest.CountingPlugin{NameVal: "rec"}, nil, Config{QueueSize: 16})
		events := newTestEventLog()
		if err := enqReq(d, 1, 1, types.PriorityText, events); err != nil {
			t.Fatalf("iter %d Enqueue 1: %v", iter, err)
		}
		waitFor(t, time.Second, func() bool { return client.SynthCount() >= 1 })
		if err := enqReq(d, 1, 2, types.PriorityText, events); err != nil {
			t.Fatalf("iter %d Enqueue 2: %v", iter, err)
		}
		stopRelease := make(chan struct{})
		releaseDone := make(chan struct{})
		go func() {
			defer close(releaseDone)
			for {
				select {
				case gate <- struct{}{}:
				case <-stopRelease:
					return
				}
			}
		}()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var enqErr error
		go func() {
			defer wg.Done()
			<-start
			enqErr = enqReq(d, 1, 3, types.PriorityImportant, events)
		}()
		go func() {
			defer wg.Done()
			<-start
			d.CancelClient(1)
		}()
		close(start)
		wg.Wait()
		if enqErr != nil && !errors.Is(enqErr, ErrShutdown) {
			t.Fatalf("iter %d Enqueue 3: %v", iter, enqErr)
		}
		waitFor(t, 3*time.Second, func() bool { return events.terminalCount(3) == 1 })
		// Messages 1 and 2 were admitted before the race began and must also
		// have one terminal each.
		waitFor(t, 2*time.Second, func() bool {
			return events.terminalCount(1) == 1 && events.terminalCount(2) == 1
		})
		time.Sleep(15 * time.Millisecond) // catch late duplicate events
		close(stopRelease)
		<-releaseDone

		for id := types.MessageID(1); id <= 3; id++ {
			if got := events.terminalCount(id); got != 1 {
				t.Fatalf("iter %d id %d terminals=%d want 1 (events=%v)", iter, id, got, events.all())
			}
			terminated := false
			begins := 0
			for _, ev := range events.all() {
				if ev.MessageID != id {
					continue
				}
				if terminated {
					t.Fatalf("iter %d id %d event after terminal: %+v", iter, id, ev)
				}
				switch ev.Kind {
				case "begin":
					begins++
					if begins > 1 {
						t.Fatalf("iter %d id %d duplicate begin", iter, id)
					}
				case "end", "cancel", "error":
					terminated = true
				}
			}
		}
		shutdownTest(t, d)
	}
}

// TestQueueEmptyUtteranceBeginEnd: an engine producing no PCM still emits 701
// then 702 and never touches the output sink.
func TestQueueEmptyUtteranceBeginEnd(t *testing.T) {
	client := &FakeSynthClient{}
	var opens, writes, drains atomic.Int32
	sink := &hookSink{name: "rec",
		openFn: func(context.Context, apisink.Config) error { opens.Add(1); return nil },
		writeFn: func(context.Context, apisink.AudioChunk) error {
			writes.Add(1)
			return nil
		},
		drainFn: func(context.Context) error { drains.Add(1); return nil },
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{"fake": client}, sink, nil, Config{})
	events := newTestEventLog()
	if err := enqReq(d, 1, 1, types.PriorityText, events); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	events.wait(t, "begin", 1, 2*time.Second)
	events.wait(t, "end", 1, 2*time.Second)
	shutdownTest(t, d)
	if opens.Load() != 0 || writes.Load() != 0 || drains.Load() != 0 {
		t.Fatalf("empty utterance touched sink: opens=%d writes=%d drains=%d", opens.Load(), writes.Load(), drains.Load())
	}
	all := events.all()
	if len(all) != 2 || all[0].Kind != "begin" || all[1].Kind != "end" {
		t.Fatalf("events=%v want begin then end", all)
	}
}
