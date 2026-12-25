package dispatch

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// slowCancelPlugin delays Cancel like a real device (snd_pcm_drop, plugin
// Cancel RPC) so the worker takes measurable time to unwind after STOP.
type slowCancelPlugin struct {
	*dispatchtest.CountingPlugin
	delay time.Duration
}

func (p slowCancelPlugin) Cancel(ctx context.Context) error {
	time.Sleep(p.delay)
	return p.CountingPlugin.Cancel(ctx)
}

// terminalOf collects events until both messages reached a terminal event
// (end, cancel or error) and returns the terminal kind per message.
func terminalOf(t *testing.T, r *dispatchtest.RecordingEvents, ids ...types.MessageID) map[types.MessageID]string {
	t.Helper()
	want := map[types.MessageID]bool{}
	for _, id := range ids {
		want[id] = true
	}
	got := map[types.MessageID]string{}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for len(got) < len(want) {
		select {
		case ev := <-r.Ch:
			switch ev.Kind {
			case "end", "cancel", "error":
				if want[ev.MessageID] {
					got[ev.MessageID] = ev.Kind
				}
			}
		case <-deadline.C:
			t.Fatalf("timeout waiting for terminal events, have %v", got)
		}
	}
	return got
}

// TestCancelThenSpeakNotLost is the regression test for the CANCEL/SPEAK race:
// a request enqueued right after CancelClient must run on a fresh worker
// instead of being swallowed by the dying one and reported as CANCELLED.
func TestCancelThenSpeakNotLost(t *testing.T) {
	cases := []struct{ gap, sinkCancel time.Duration }{
		{0, 0},                    // pipelined STOP; SPEAK
		{0, 3 * time.Millisecond}, // pipelined, slow device cancel
		{4 * time.Millisecond, 10 * time.Millisecond}, // SPEAK after 210, slow cancel
	}
	for _, tc := range cases {
		gap := tc.gap
		t.Run(fmt.Sprintf("gap=%s/sinkcancel=%s", gap, tc.sinkCancel), func(t *testing.T) {
			// m1 holds after its first chunk until CancelClient cancels its
			// stream, so it is still active when STOP lands regardless of
			// scheduler pacing under -race (deterministic; no lost-count
			// repair loop). m2 ("hello") streams to a normal END.
			client := &FakeSynthClient{
				Chunks:   dispatchtest.SilenceChunks(4, 2),
				HoldText: "hold",
			}
			f := newFixtureWithClient(t, client, Config{})
			if tc.sinkCancel > 0 {
				d, err := New(f.router,
					map[string]apisink.Plugin{testSinkName: slowCancelPlugin{f.plugin, tc.sinkCancel}},
					map[string]apisink.Config{testSinkName: {Name: testSinkName}},
					Defaults{Engine: testEngineName, OutputModule: testSinkName},
					Config{}, dispatchtest.DiscardLogger())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				f.d = d
			}
			defer f.shutdown(t)

			const iterations = 40
			for i := 0; i < iterations; i++ {
				m1 := types.MessageID(2*i + 1)
				m2 := types.MessageID(2*i + 2)
				req1 := makeReq(1, m1, types.PriorityText, f.events)
				req1.Text = "hold"
				if err := f.d.Enqueue(t.Context(), req1); err != nil {
					t.Fatalf("Enqueue m1: %v", err)
				}
				waitFor(t, time.Second, func() bool { return client.SynthCount() >= 2*i+1 })

				f.d.CancelClient(1) // STOP
				if gap > 0 {
					time.Sleep(gap) // client waited for 210 and then sent SPEAK
				}
				if err := f.d.Enqueue(t.Context(), makeReq(1, m2, types.PriorityText, f.events)); err != nil {
					t.Fatalf("Enqueue m2: %v", err)
				}
				term := terminalOf(t, f.events, m1, m2)
				if term[m1] != "cancel" {
					t.Fatalf("iteration %d: m1 terminal=%q want cancel", i, term[m1])
				}
				if term[m2] != "end" {
					t.Fatalf("iteration %d: SPEAK after STOP lost: m2 terminal=%q want end", i, term[m2])
				}
				// Let the engine gate settle before the next round.
				waitFor(t, time.Second, func() bool { return f.d.activeTriples() <= 1 })
			}
		})
	}
}

// blockingSynth models a Synthesize RPC that is still starting when STOP
// arrives: it blocks until its context is cancelled and then fails the way
// gRPC does, with a status error of code Canceled (which does not wrap
// context.Canceled).
type blockingSynth struct {
	*FakeSynthClient
	started chan struct{}
}

func (c *blockingSynth) Synthesize(ctx context.Context, _ *enginev1.SynthRequest) (SynthStream, error) {
	close(c.started)
	<-ctx.Done()
	return nil, status.Error(codes.Canceled, "context canceled")
}

// A CANCEL that lands while the Synthesize RPC is starting makes gRPC return
// a status error with code Canceled. That must be reported as CANCELLED (703),
// not as a 502-class failure with no message id.
func TestCancelDuringSynthesizeStartIsCancelled(t *testing.T) {
	client := &blockingSynth{FakeSynthClient: &FakeSynthClient{}, started: make(chan struct{})}
	f := newPanicFixture(t, client, &dispatchtest.CountingPlugin{NameVal: testSinkName})
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.started:
	case <-time.After(2 * time.Second):
		t.Fatal("Synthesize never started")
	}
	f.d.CancelClient(1)
	if got := terminalOf(t, f.events, 1)[1]; got != "cancel" {
		t.Fatalf("terminal=%q want cancel", got)
	}
}

// STOP active-only: a STOP landing while the Synthesize RPC is starting
// cancels the active request with 703 and does not retire the worker.
func TestStopDuringSynthesizeStartIsCancelled(t *testing.T) {
	client := &blockingSynth{FakeSynthClient: &FakeSynthClient{}, started: make(chan struct{})}
	f := newPanicFixture(t, client, &dispatchtest.CountingPlugin{NameVal: testSinkName})
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.started:
	case <-time.After(2 * time.Second):
		t.Fatal("Synthesize never started")
	}
	f.d.StopClient(1)
	if got := terminalOf(t, f.events, 1)[1]; got != "cancel" {
		t.Fatalf("terminal=%q want cancel", got)
	}
}

// A request that the worker picks up right as CANCEL arrives must still be
// cancelled: the worker has already left the workers map, so a second CANCEL
// cannot reach it, and an escaped request would play to the end and hold the
// engine gate.
func TestCancelRacingWithPickupNeverEscapes(t *testing.T) {
	// Hold the stream after its first chunk until cancelled so an escaped
	// request cannot finish naturally within the race window (deterministic
	// under -race scheduling).
	client := &FakeSynthClient{
		Chunks:   dispatchtest.SilenceChunks(4, 2),
		HoldText: "hold",
	}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)

	const rounds = 1500
	escaped := 0
	for i := 0; i < rounds; i++ {
		id := types.MessageID(i + 1)
		req := makeReq(1, id, types.PriorityText, f.events)
		req.Text = "hold"
		if err := f.d.Enqueue(t.Context(), req); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		spin := time.Now().Add(time.Duration(i%61) * time.Microsecond)
		for time.Now().Before(spin) {
		}
		f.d.CancelClient(1)
		f.d.CancelClient(1) // a second STOP, as an impatient user would send
		if terminalOf(t, f.events, id)[id] != "cancel" {
			escaped++
		}
	}
	if escaped != 0 {
		t.Fatalf("%d/%d requests escaped STOP and played to the end", escaped, rounds)
	}
}

// TestStopThenSpeakNotLost is the STOP counterpart of the CANCEL/SPEAK race:
// STOP cancels only the active request; the worker stays alive and a SPEAK
// sent immediately after STOP is queued on the same worker and completes.
func TestStopThenSpeakNotLost(t *testing.T) {
	cases := []struct{ gap, sinkCancel time.Duration }{
		{0, 0},
		{0, 3 * time.Millisecond},
		{4 * time.Millisecond, 10 * time.Millisecond},
	}
	for _, tc := range cases {
		gap := tc.gap
		t.Run(fmt.Sprintf("gap=%s/sinkcancel=%s", gap, tc.sinkCancel), func(t *testing.T) {
			// m1 holds after its first chunk until STOP cancels its stream, so
			// it is still active when STOP lands regardless of scheduler pacing
			// under -race (deterministic; no lost-count repair loop). m2
			// ("hello") streams to a normal END on the surviving worker.
			client := &FakeSynthClient{
				Chunks:   dispatchtest.SilenceChunks(4, 2),
				HoldText: "hold",
			}
			f := newFixtureWithClient(t, client, Config{})
			if tc.sinkCancel > 0 {
				d, err := New(f.router,
					map[string]apisink.Plugin{testSinkName: slowCancelPlugin{f.plugin, tc.sinkCancel}},
					map[string]apisink.Config{testSinkName: {Name: testSinkName}},
					Defaults{Engine: testEngineName, OutputModule: testSinkName},
					Config{}, dispatchtest.DiscardLogger())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				f.d = d
			}
			defer f.shutdown(t)

			const iterations = 20
			for i := 0; i < iterations; i++ {
				m1 := types.MessageID(2*i + 1)
				m2 := types.MessageID(2*i + 2)
				req1 := makeReq(1, m1, types.PriorityText, f.events)
				req1.Text = "hold"
				if err := f.d.Enqueue(t.Context(), req1); err != nil {
					t.Fatalf("Enqueue m1: %v", err)
				}
				waitFor(t, time.Second, func() bool { return client.SynthCount() >= 2*i+1 })

				f.d.StopClient(1) // active-only STOP
				if gap > 0 {
					time.Sleep(gap)
				}
				if err := f.d.Enqueue(t.Context(), makeReq(1, m2, types.PriorityText, f.events)); err != nil {
					t.Fatalf("Enqueue m2: %v", err)
				}
				term := terminalOf(t, f.events, m1, m2)
				if term[m1] != "cancel" {
					t.Fatalf("iteration %d: m1 terminal=%q want cancel", i, term[m1])
				}
				if term[m2] != "end" {
					t.Fatalf("iteration %d: SPEAK after STOP lost: m2 terminal=%q want end", i, term[m2])
				}
				waitFor(t, time.Second, func() bool { return f.d.activeTriples() <= 1 })
			}
		})
	}
}

// TestStopActiveOnlyLeavesQueuedRequest pins the G8/ADR-0002 §6.1 split at the
// dispatcher level: STOP cancels the active request (703) and leaves the
// queued second request in its lane, which then runs and finishes with 702.
func TestStopActiveOnlyLeavesQueuedRequest(t *testing.T) {
	gate := make(chan struct{})
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2), GateChan: gate}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)
	events := newTestEventLog()

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityMessage, events)); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Enqueue(t.Context(), makeReq(1, 2, types.PriorityMessage, events)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Second, func() bool { return client.SynthCount() >= 1 })
	// Let m1 become active and block inside Synthesize on the gate.
	waitFor(t, time.Second, func() bool {
		d := f.d
		d.mu.RLock()
		defer d.mu.RUnlock()
		for _, w := range d.workers {
			w.stateMu.Lock()
			active := w.active != nil && w.active.req.MessageID == 1
			w.stateMu.Unlock()
			if active {
				return true
			}
		}
		return false
	})

	f.d.StopClient(1)
	events.wait(t, "cancel", 1, 2*time.Second)
	// m2 must still be queued (not cancelled by STOP).
	if got := events.count("cancel", 2); got != 0 {
		t.Fatalf("STOP cancelled queued message: cancel events=%d want 0", got)
	}
	waitFor(t, 2*time.Second, func() bool { return client.SynthCount() >= 2 })
	// Release the gate for m2; m2 runs on the same worker and completes.
	select {
	case gate <- struct{}{}:
	case <-time.After(time.Second):
		t.Fatal("m2 never reached Synthesize after STOP")
	}
	events.wait(t, "end", 2, 2*time.Second)
	if got := events.count("cancel", 2); got != 0 {
		t.Fatalf("queued m2 terminal=cancel, want end (STOP must leave queue intact)")
	}
	if f.d.activeTriples() < 1 {
		t.Fatal("worker retired unexpectedly after STOP")
	}
}

// TestStopBetweenBeginAndEndEmitsCancelOnly: once 701 has been emitted, STOP
// produces 703 CANCELED and never 702 END for the same message.
func TestStopBetweenBeginAndEndEmitsCancelOnly(t *testing.T) {
	client := &FakeSynthClient{
		Chunks:        dispatchtest.SilenceChunks(20, 2),
		PerChunkDelay: 2 * time.Millisecond,
	}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)
	events := newTestEventLog()

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, events)); err != nil {
		t.Fatal(err)
	}
	events.wait(t, "begin", 1, 2*time.Second)
	f.d.StopClient(1)
	events.wait(t, "cancel", 1, 2*time.Second)
	time.Sleep(30 * time.Millisecond)
	if got := events.count("end", 1); got != 0 {
		t.Fatalf("end events=%d want 0 after STOP", got)
	}
	if got := events.count("cancel", 1); got != 1 {
		t.Fatalf("cancel events=%d want 1", got)
	}
}

// TestStopWhileWaitingForLeaseCancelsWithoutWrite: A holds the module in a
// blocking Write; B's request is active waiting for the output-lease arbiter.
// STOP (active-only) cancels B's request context: B emits 703 promptly without
// touching the sink, its worker stays alive, and A still completes with 702.
func TestStopWhileWaitingForLeaseCancelsWithoutWrite(t *testing.T) {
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
	d.StopClient(2)
	ev := events.wait(t, "cancel", 2, time.Second)
	if ev.Kind != "cancel" || time.Since(start) > time.Second {
		t.Fatalf("B cancel event %+v took %s", ev, time.Since(start))
	}
	// STOP is active-only: the worker stays tracked.
	if got := d.activeTriples(); got != 2 {
		t.Fatalf("activeTriples=%d want 2 (STOP must not retire B's worker)", got)
	}
	close(releaseA)
	events.wait(t, "end", 1, 2*time.Second)

	mu.Lock()
	gotWrites := string(writes)
	mu.Unlock()
	if gotWrites != "A" {
		t.Fatalf("sink writes=%q want only A (B cancelled while waiting for lease)", gotWrites)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// waitNoActiveInFlight waits until every worker has no active request and no
// pending queue entries (white-box helper for sequential race rounds).
func waitNoActiveInFlight(t *testing.T, d *Dispatcher) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		d.mu.RLock()
		busy := false
		for _, w := range d.workers {
			w.stateMu.Lock()
			if w.active != nil || w.pending != 0 {
				busy = true
			}
			w.stateMu.Unlock()
		}
		d.mu.RUnlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not drain active/pending state")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestStopVersusEndRaceExactlyOneTerminal races STOP against a completing
// request: each message must observe exactly one terminal event (702 if the
// request won the race, 703 if STOP won) and never both or a duplicate.
func TestStopVersusEndRaceExactlyOneTerminal(t *testing.T) {
	client := &FakeSynthClient{
		Chunks:        dispatchtest.SilenceChunks(3, 2),
		PerChunkDelay: 100 * time.Microsecond,
	}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)
	events := newTestEventLog()

	const rounds = 120
	for i := 0; i < rounds; i++ {
		id := types.MessageID(i + 1)
		if err := f.d.Enqueue(t.Context(), makeReq(1, id, types.PriorityText, events)); err != nil {
			t.Fatalf("round %d Enqueue: %v", i, err)
		}
		spin := time.Duration(i%41) * 40 * time.Microsecond
		for start := time.Now(); time.Since(start) < spin; {
		}
		f.d.StopClient(1)
		deadline := time.Now().Add(2 * time.Second)
		for events.terminalCount(id) == 0 && time.Now().Before(deadline) {
			time.Sleep(100 * time.Microsecond)
		}
		if got := events.terminalCount(id); got != 1 {
			t.Fatalf("round %d: terminal count=%d want 1 (events=%v)", i, got, events.all())
		}
		time.Sleep(200 * time.Microsecond)
		endCount := events.count("end", id)
		cancelCount := events.count("cancel", id)
		errCount := events.count("error", id)
		if endCount+cancelCount+errCount != 1 {
			t.Fatalf("round %d: late duplicate terminal end=%d cancel=%d error=%d", i, endCount, cancelCount, errCount)
		}
		if endCount != 0 && cancelCount != 0 {
			t.Fatalf("round %d: message observed both 702 end and 703 cancel", i)
		}
		if errCount != 0 {
			t.Fatalf("round %d: unexpected error terminal", i)
		}
		waitNoActiveInFlight(t, f.d)
	}
}

// TestStopCancelRaceExactlyOneTerminal races STOP and CANCEL on the same
// client's active + queued requests. Every message must end with exactly one
// terminal event; queued CANCEL victims emit 703 only, and no message ever
// emits both 702 and 703.
func TestStopCancelRaceExactlyOneTerminal(t *testing.T) {
	client := &FakeSynthClient{
		Chunks:        dispatchtest.SilenceChunks(4, 2),
		PerChunkDelay: 200 * time.Microsecond,
	}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)
	events := newTestEventLog()

	const rounds = 60
	for i := 0; i < rounds; i++ {
		m1 := types.MessageID(2*i + 1)
		m2 := types.MessageID(2*i + 2)
		if err := f.d.Enqueue(t.Context(), makeReq(1, m1, types.PriorityText, events)); err != nil {
			t.Fatalf("round %d Enqueue m1: %v", i, err)
		}
		if err := f.d.Enqueue(t.Context(), makeReq(1, m2, types.PriorityText, events)); err != nil {
			t.Fatalf("round %d Enqueue m2: %v", i, err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); f.d.StopClient(1) }()
		go func() { defer wg.Done(); f.d.CancelClient(1) }()
		wg.Wait()

		deadline := time.Now().Add(3 * time.Second)
		for (events.terminalCount(m1) == 0 || events.terminalCount(m2) == 0) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Microsecond)
		}
		time.Sleep(300 * time.Microsecond)
		for _, id := range []types.MessageID{m1, m2} {
			if got := events.terminalCount(id); got != 1 {
				t.Fatalf("round %d msg %d: terminal count=%d want 1 (events=%v)", i, id, got, events.all())
			}
			if got := events.count("error", id); got != 0 {
				t.Fatalf("round %d msg %d: unexpected error terminal", i, id)
			}
			if events.count("end", id) != 0 && events.count("cancel", id) != 0 {
				t.Fatalf("round %d msg %d: both 702 end and 703 cancel observed", i, id)
			}
		}
		waitNoActiveInFlight(t, f.d)
	}
}
