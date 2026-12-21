package dispatch

import (
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
)

// wedgeClientRouter implements WedgeRestarter in addition to Router, recording
// the exact SynthClient passed with each client-bound wedge signal.
type wedgeClientRouter struct {
	*wedgeRouter
	mu      sync.Mutex
	clients []SynthClient
	engines []string
}

func (r *wedgeClientRouter) RestartOnWedgeClient(engine string, client SynthClient) {
	r.mu.Lock()
	r.clients = append(r.clients, client)
	r.engines = append(r.engines, engine)
	r.mu.Unlock()
}

func (r *wedgeClientRouter) clientWedgeCalls() (int, []string, []SynthClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.clients), append([]string(nil), r.engines...), append([]SynthClient(nil), r.clients...)
}

func TestStreamRecvWedgeUsesClientBoundRestarter(t *testing.T) {
	client := &wedgeClient{firstChunk: false}
	base := &wedgeRouter{client: client}
	router := &wedgeClientRouter{wedgeRouter: base}
	if _, ok := any(router).(WedgeRestarter); !ok {
		t.Fatal("wedgeClientRouter does not implement WedgeRestarter")
	}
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
		t.Fatalf("events = %v, want one wedge error event", got)
	}

	n, engines, clients := router.clientWedgeCalls()
	if n != 1 {
		t.Fatalf("RestartOnWedgeClient calls = %d, want 1", n)
	}
	if engines[0] != "fake" {
		t.Fatalf("RestartOnWedgeClient engine = %q, want fake", engines[0])
	}
	if clients[0] != SynthClient(client) {
		t.Fatalf("RestartOnWedgeClient client = %p, want EnsureReady client %p", clients[0], client)
	}
	if legacy, names := base.wedgeCalls(); legacy != 0 {
		t.Fatalf("legacy RestartOnWedge called %d times (%v) despite WedgeRestarter", legacy, names)
	}
}

type wedgeLegacyOnlyRouter struct {
	*wedgeRouter
}

func TestStreamRecvWedgeFallsBackToLegacyRestarter(t *testing.T) {
	client := &wedgeClient{firstChunk: false}
	base := &wedgeRouter{client: client}
	router := &wedgeLegacyOnlyRouter{wedgeRouter: base}
	if _, ok := any(router).(WedgeRestarter); ok {
		t.Fatal("wedgeLegacyOnlyRouter unexpectedly implements WedgeRestarter")
	}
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
		t.Fatalf("events = %v, want one wedge error event", got)
	}
	if n, names := base.wedgeCalls(); n != 1 || len(names) != 1 || names[0] != "fake" {
		t.Fatalf("legacy RestartOnWedge calls = %d %v, want 1 for fake", n, names)
	}
}

var _ WedgeRestarter = (*wedgeClientRouter)(nil)
var _ Router = (*wedgeLegacyOnlyRouter)(nil)
