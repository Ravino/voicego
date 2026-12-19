package dispatch

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

// wedgeStallingStream yields at most one chunk (when firstChunk is true) and
// then blocks on Recv until the stream context is cancelled — the engine-wedge
// shape the bounded-Recv watchdog is designed to catch.
type wedgeStallingStream struct {
	ctx        context.Context
	firstChunk bool
	sent       bool
}

func (s *wedgeStallingStream) Recv() (*enginev1.AudioChunk, error) {
	if s.firstChunk && !s.sent {
		s.sent = true
		return &enginev1.AudioChunk{
			Pcm: []byte{0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE,
		}, nil
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

// wedgeRecoveryStream serves one complete chunk then EOF.
type wedgeRecoveryStream struct {
	ctx  context.Context
	done bool
}

func (s *wedgeRecoveryStream) Recv() (*enginev1.AudioChunk, error) {
	if s.done {
		return nil, io.EOF
	}
	s.done = true
	return &enginev1.AudioChunk{
		Pcm: []byte{0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE,
	}, nil
}

type wedgeClient struct {
	mu         sync.Mutex
	calls      int
	firstChunk bool // stall AFTER one chunk when true; stall before any chunk when false
}

func (c *wedgeClient) Synthesize(ctx context.Context, _ *enginev1.SynthRequest) (SynthStream, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	if n == 1 {
		return &wedgeStallingStream{ctx: ctx, firstChunk: c.firstChunk}, nil
	}
	return &wedgeRecoveryStream{ctx: ctx}, nil
}

func (c *wedgeClient) Cancel(context.Context, string) error { return nil }

func (c *wedgeClient) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type wedgeRouter struct {
	client *wedgeClient
	mu     sync.Mutex
	wedge  int
	names  []string
}

func (r *wedgeRouter) EnsureReady(context.Context, string) (SynthClient, error) {
	return r.client, nil
}

func (r *wedgeRouter) Catalog(string) (RouterCatalog, bool) { return RouterCatalog{}, false }

func (r *wedgeRouter) RestartOnWedge(engine string) {
	r.mu.Lock()
	r.wedge++
	r.names = append(r.names, engine)
	r.mu.Unlock()
}

func (r *wedgeRouter) wedgeCalls() (int, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wedge, append([]string(nil), r.names...)
}

func newWedgeDispatcher(t *testing.T, router Router, cfg Config) *Dispatcher {
	t.Helper()
	plug := &dispatchtest.CountingPlugin{NameVal: "rec"}
	d, err := New(
		router,
		map[string]apisink.Plugin{"rec": plug},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "fake", OutputModule: "rec"},
		cfg,
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	return d
}

func collectWedgeEvents(t *testing.T, events *dispatchtest.RecordingEvents, timeout time.Duration) []dispatchtest.Event {
	t.Helper()
	var got []dispatchtest.Event
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-events.Ch:
			got = append(got, ev)
			if ev.Kind == "error" || ev.Kind == "end" || ev.Kind == "cancel" {
				return got
			}
		case <-deadline:
			t.Fatalf("timed out waiting for terminal event; got %v", got)
		}
	}
}

func TestStreamRecvFirstChunkWedgeTriggersRestartAndRecovers(t *testing.T) {
	client := &wedgeClient{firstChunk: false}
	router := &wedgeRouter{client: client}
	d := newWedgeDispatcher(t, router, Config{
		FirstChunkDeadline: 60 * time.Millisecond,
		InterChunkDeadline: 40 * time.Millisecond,
		IdleTTL:            2 * time.Second,
	})

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "rec", Text: "stalls before first chunk", MessageID: 1, Events: events,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	got := collectWedgeEvents(t, events, 2*time.Second)
	if len(got) != 1 || got[0].Kind != "error" {
		t.Fatalf("events = %v, want one error event (no BEGIN before first chunk)", got)
	}
	if got[0].Err == nil || !strings.Contains(got[0].Err.Error(), "engine wedge") ||
		!strings.Contains(got[0].Err.Error(), "first=60ms") {
		t.Fatalf("wedge error = %v, want engine wedge with injected first-chunk deadline", got[0].Err)
	}
	if n, names := router.wedgeCalls(); n != 1 || len(names) != 1 || names[0] != "fake" {
		t.Fatalf("RestartOnWedge calls = %d %v, want 1 for fake", n, names)
	}

	// The worker must survive the wedge and synthesize the next request with a
	// fresh stream.
	events2 := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "rec", Text: "recovered", MessageID: 2, Events: events2,
	}); err != nil {
		t.Fatalf("Enqueue after wedge: %v", err)
	}
	got2 := collectWedgeEvents(t, events2, 2*time.Second)
	if len(got2) == 0 || got2[len(got2)-1].Kind != "end" {
		t.Fatalf("recovery events = %v, want trailing END", got2)
	}
	seenBegin := false
	for _, ev := range got2 {
		if ev.Kind == "begin" {
			seenBegin = true
		}
	}
	if !seenBegin {
		t.Fatalf("recovery events = %v, want BEGIN", got2)
	}
	if client.count() != 2 {
		t.Fatalf("Synthesize calls = %d, want 2", client.count())
	}
	if n, _ := router.wedgeCalls(); n != 1 {
		t.Fatalf("RestartOnWedge calls after recovery = %d, want still 1", n)
	}
}

func TestStreamRecvInterChunkWedgeTriggersRestart(t *testing.T) {
	client := &wedgeClient{firstChunk: true}
	router := &wedgeRouter{client: client}
	d := newWedgeDispatcher(t, router, Config{
		FirstChunkDeadline: time.Second,
		InterChunkDeadline: 40 * time.Millisecond,
		IdleTTL:            2 * time.Second,
	})

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "rec", Text: "stalls after first chunk", MessageID: 1, Events: events,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	start := time.Now()
	got := collectWedgeEvents(t, events, 2*time.Second)
	if elapsed := time.Since(start); elapsed >= 800*time.Millisecond {
		t.Fatalf("inter-chunk wedge took %s; deadline was 40ms", elapsed)
	}
	if len(got) < 2 || got[0].Kind != "begin" {
		t.Fatalf("events = %v, want BEGIN before the wedge error", got)
	}
	last := got[len(got)-1]
	if last.Kind != "error" || last.Err == nil || !strings.Contains(last.Err.Error(), "engine wedge") {
		t.Fatalf("final event = %v, want engine-wedge error", last)
	}
	for _, ev := range got {
		if ev.Kind == "end" {
			t.Fatalf("events = %v: END emitted for a wedged stream", got)
		}
	}
	if n, _ := router.wedgeCalls(); n != 1 {
		t.Fatalf("RestartOnWedge calls = %d, want 1", n)
	}
}
