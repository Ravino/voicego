package dispatch

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// FakeRouter is a configurable Router for the plugin-routing tests. It maps an
// engine name to a FakeSynthClient + cached EngineInfo and lets a test mark an
// engine DEAD (EnsureReady → ErrEngineDead → SSIP 503), set a generic error
// (→ 502), or gate EnsureReady to mimic a lazy engine still SPAWNING. It lives
// in the white-box test package to satisfy the Router interface without an
// import cycle (dispatchtest cannot import dispatch).
type FakeRouter struct {
	mu      sync.Mutex
	clients map[string]*FakeSynthClient
	infos   map[string]*enginev1.EngineInfo
	dead    map[string]bool
	errs    map[string]error
	gate    map[string]chan struct{}
	ensured map[string]int
}

func NewFakeRouter() *FakeRouter {
	return &FakeRouter{
		clients: map[string]*FakeSynthClient{},
		infos:   map[string]*enginev1.EngineInfo{},
		dead:    map[string]bool{},
		errs:    map[string]error{},
		gate:    map[string]chan struct{}{},
		ensured: map[string]int{},
	}
}

func (r *FakeRouter) AddEngine(name string, client *FakeSynthClient) *FakeRouter {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients[name] = client
	r.infos[name] = &enginev1.EngineInfo{
		Name:            name,
		ProtocolVersion: enginev1.ProtocolVersion,
		ProtocolMinor:   enginev1.ProtocolMinor,
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		Caps:            &enginev1.Capabilities{SupportsIndexMarks: true, SupportsCancel: true},
	}
	return r
}

// SetProtocolMinor overrides the advertised engine protocol minor for the
// named engine (fakes a legacy plugin for the ProtocolMinor-2 gating tests).
func (r *FakeRouter) SetProtocolMinor(name string, minor uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if info, ok := r.infos[name]; ok {
		info.ProtocolMinor = minor
	}
}

func (r *FakeRouter) MarkDead(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dead[name] = true
}

func (r *FakeRouter) SetError(name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs[name] = err
}

func (r *FakeRouter) SetGate(name string, gate chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gate[name] = gate
}

func (r *FakeRouter) EnsuredCount(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ensured[name]
}

// EnsureReady implements Router.
func (r *FakeRouter) EnsureReady(ctx context.Context, name string) (SynthClient, error) {
	r.mu.Lock()
	r.ensured[name]++
	dead := r.dead[name]
	err := r.errs[name]
	gate := r.gate[name]
	client := r.clients[name]
	r.mu.Unlock()

	if dead {
		return nil, ErrEngineDead
	}
	if err != nil {
		return nil, err
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if client == nil {
		return nil, errors.New("dispatch_test: unknown engine " + name)
	}
	return client, nil
}

// Catalog implements Router.
func (r *FakeRouter) RestartOnWedge(string) {}

func (r *FakeRouter) Catalog(name string) (RouterCatalog, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	info, ok := r.infos[name]
	if !ok {
		return RouterCatalog{}, false
	}
	return RouterCatalog{Info: info}, true
}

// FakeSynthClient is a SynthClient that streams configured chunks, with optional
// gating / pacing / terminal errors — mirrors the Phase 1–3 FakeEngine.
type FakeSynthClient struct {
	Chunks        []*enginev1.AudioChunk
	GateChan      chan struct{}
	PerChunkDelay time.Duration
	StreamErr     error // returned AFTER the chunks (→ 502 unless CANCELLED)
	SynthErr      error // Synthesize itself fails immediately

	mu         sync.Mutex
	synthSeen  []*enginev1.SynthRequest
	cancelSeen []string
	active     sync.WaitGroup
}

// Synthesize implements SynthClient.
func (c *FakeSynthClient) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (SynthStream, error) {
	c.mu.Lock()
	c.synthSeen = append(c.synthSeen, req)
	if c.SynthErr != nil {
		err := c.SynthErr
		c.mu.Unlock()
		return nil, err
	}
	chunks := make([]*enginev1.AudioChunk, len(c.Chunks))
	copy(chunks, c.Chunks)
	gate := c.GateChan
	delay := c.PerChunkDelay
	streamErr := c.StreamErr
	c.mu.Unlock()

	out := make(chan recvItem)
	c.active.Add(1)
	go func() {
		defer c.active.Done()
		defer close(out)
		for _, ch := range chunks {
			if gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return
				}
			}
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return
				}
			}
			select {
			case out <- recvItem{chunk: ch}:
			case <-ctx.Done():
				return
			}
		}
		if streamErr != nil {
			select {
			case out <- recvItem{err: streamErr}:
			case <-ctx.Done():
			}
		}
	}()
	return &FakeStream{out: out, ctx: ctx}, nil
}

func (c *FakeSynthClient) SynthCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.synthSeen)
}

// Cancel implements SynthClient. It records the utteranceID for
// assertions and always returns nil (the fake plugin always accepts).
func (c *FakeSynthClient) Cancel(_ context.Context, utteranceID string) error {
	c.mu.Lock()
	c.cancelSeen = append(c.cancelSeen, utteranceID)
	c.mu.Unlock()
	return nil
}

// CancelCount returns how many Cancel calls the fake has observed.
func (c *FakeSynthClient) CancelCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.cancelSeen)
}

func (c *FakeSynthClient) LastRequest() *enginev1.SynthRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.synthSeen) == 0 {
		return nil
	}
	return c.synthSeen[len(c.synthSeen)-1]
}

type recvItem struct {
	chunk *enginev1.AudioChunk
	err   error
}

// FakeStream is a SynthStream over a producer channel.
type FakeStream struct {
	out <-chan recvItem
	ctx context.Context // like a gRPC stream, Recv reports cancellation instead of a clean EOF
}

// Recv implements SynthStream.
func (s *FakeStream) Recv() (*enginev1.AudioChunk, error) {
	item, ok := <-s.out
	if !ok {
		if s.ctx != nil && s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		return nil, io.EOF
	}
	if item.err != nil {
		return nil, item.err
	}
	return item.chunk, nil
}
