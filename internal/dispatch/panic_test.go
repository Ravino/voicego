package dispatch

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/safego"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

// panicClient panics in Synthesize for the first n calls, then delegates.
type panicClient struct {
	*FakeSynthClient
	left atomic.Int32
}

func (c *panicClient) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (SynthStream, error) {
	if c.left.Add(-1) >= 0 {
		panic("injected synthesize panic")
	}
	return c.FakeSynthClient.Synthesize(ctx, req)
}

// panicStream panics in Recv.
type panicStream struct{}

func (panicStream) Recv() (*enginev1.AudioChunk, error) { panic("injected recv panic") }

type recvPanicClient struct{ *FakeSynthClient }

func (c recvPanicClient) Synthesize(context.Context, *enginev1.SynthRequest) (SynthStream, error) {
	return panicStream{}, nil
}

// panicSink panics in Write while armed.
type panicSink struct {
	*dispatchtest.CountingPlugin
	armed atomic.Bool
}

func (p *panicSink) Write(ctx context.Context, c apisink.AudioChunk) error {
	if p.armed.Load() {
		panic("injected sink write panic")
	}
	return p.CountingPlugin.Write(ctx, c)
}

func expectTerminal(t *testing.T, f *fixture, id types.MessageID, want string) {
	t.Helper()
	got := terminalOf(t, f.events, id)
	if got[id] != want {
		t.Fatalf("message %d terminal=%q want %q", id, got[id], want)
	}
}

func newPanicFixture(t *testing.T, client SynthClient, plugin apisink.Plugin) *fixture {
	t.Helper()
	f := newFixtureWithClient(t, &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 2)}, Config{})
	// Rebuild the dispatcher with the injected engine client / sink.
	r := &routerOf{client: client, base: f.router}
	d, err := New(r,
		map[string]apisink.Plugin{testSinkName: plugin},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{}, dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f.d = d
	return f
}

// routerOf serves one injected SynthClient.
type routerOf struct {
	client SynthClient
	base   *FakeRouter
}

func (r *routerOf) EnsureReady(context.Context, string) (SynthClient, error) { return r.client, nil }
func (r *routerOf) Catalog(n string) (RouterCatalog, bool)                   { return r.base.Catalog(n) }
func (r *routerOf) RestartOnWedge(string)                                    {}

// A panic while synthesizing fails that one request with a terminal error and
// leaves the worker serving the next request on the same triple.
func TestPanicInSynthesizeIsContained(t *testing.T) {
	base := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 2)}
	pc := &panicClient{FakeSynthClient: base}
	pc.left.Store(1)
	f := newPanicFixture(t, pc, &dispatchtest.CountingPlugin{NameVal: testSinkName})
	defer f.shutdown(t)
	before := safego.Panics()

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	expectTerminal(t, f, 1, "error")
	if err := f.d.Enqueue(t.Context(), makeReq(1, 2, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	expectTerminal(t, f, 2, "end")
	if safego.Panics() != before+1 {
		t.Fatalf("contained panics=%d want %d", safego.Panics(), before+1)
	}
}

// A panic in the Recv pump becomes a stream error for that request.
func TestPanicInRecvPumpIsContained(t *testing.T) {
	f := newPanicFixture(t, recvPanicClient{&FakeSynthClient{}}, &dispatchtest.CountingPlugin{NameVal: testSinkName})
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	expectTerminal(t, f, 1, "error")
}

// A panic inside the sink fails that request only; the dispatcher keeps
// serving once the sink behaves again.
func TestPanicInSinkWriteIsContained(t *testing.T) {
	base := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 2)}
	sink := &panicSink{CountingPlugin: &dispatchtest.CountingPlugin{NameVal: testSinkName}}
	sink.armed.Store(true)
	f := newPanicFixture(t, base, sink)
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	expectTerminal(t, f, 1, "error")

	sink.armed.Store(false)
	deadline := time.Now().Add(3 * time.Second)
	id := types.MessageID(2)
	for ; ; id++ {
		if err := f.d.Enqueue(t.Context(), makeReq(1, id, types.PriorityText, f.events)); err != nil {
			t.Fatal(err)
		}
		if terminalOf(t, f.events, id)[id] == "end" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("dispatcher never recovered after sink panic")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
