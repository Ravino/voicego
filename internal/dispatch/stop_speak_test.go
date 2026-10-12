package dispatch

import (
	"context"
	"fmt"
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

// TestStopThenSpeakNotLost is the regression test for the STOP/SPEAK race:
// a request enqueued right after CancelClient must run on a fresh worker
// instead of being swallowed by the dying one and reported as CANCELLED.
func TestStopThenSpeakNotLost(t *testing.T) {
	cases := []struct{ gap, sinkCancel time.Duration }{
		{0, 0},                    // pipelined STOP; SPEAK
		{0, 3 * time.Millisecond}, // pipelined, slow device cancel
		{4 * time.Millisecond, 10 * time.Millisecond}, // SPEAK after 210, slow cancel
	}
	for _, tc := range cases {
		gap := tc.gap
		t.Run(fmt.Sprintf("gap=%s/sinkcancel=%s", gap, tc.sinkCancel), func(t *testing.T) {
			client := &FakeSynthClient{
				Chunks:        dispatchtest.SilenceChunks(30, 2),
				PerChunkDelay: time.Millisecond,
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
			lost := 0
			for i := 0; i < iterations; i++ {
				m1 := types.MessageID(2*i + 1)
				m2 := types.MessageID(2*i + 2)
				if err := f.d.Enqueue(t.Context(), makeReq(1, m1, types.PriorityText, f.events)); err != nil {
					t.Fatalf("Enqueue m1: %v", err)
				}
				waitFor(t, time.Second, func() bool { return client.SynthCount() >= 2*i+1-lost })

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
					lost++
				}
				// Let the engine gate settle before the next round.
				waitFor(t, time.Second, func() bool { return f.d.activeTriples() <= 1 })
			}
			if lost != 0 {
				t.Fatalf("SPEAK after STOP lost in %d/%d iterations", lost, iterations)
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

// A STOP that lands while the Synthesize RPC is starting makes gRPC return a
// status error with code Canceled. That must be reported as CANCELLED (703),
// not as a 502-class failure with no message id.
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
	f.d.CancelClient(1) // STOP while the RPC is starting
	if got := terminalOf(t, f.events, 1)[1]; got != "cancel" {
		t.Fatalf("terminal=%q want cancel", got)
	}
}

// A request that the worker picks up right as STOP arrives must still be
// cancelled: the worker has already left the workers map, so a second STOP
// cannot reach it, and an escaped request would play to the end and hold the
// engine gate.
func TestStopRacingWithPickupNeverEscapes(t *testing.T) {
	client := &FakeSynthClient{
		Chunks:        dispatchtest.SilenceChunks(40, 2),
		PerChunkDelay: time.Millisecond,
	}
	f := newFixtureWithClient(t, client, Config{})
	defer f.shutdown(t)

	const rounds = 1500
	escaped := 0
	for i := 0; i < rounds; i++ {
		id := types.MessageID(i + 1)
		if err := f.d.Enqueue(t.Context(), makeReq(1, id, types.PriorityText, f.events)); err != nil {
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
