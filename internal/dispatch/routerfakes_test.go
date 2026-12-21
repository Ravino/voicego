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
	clients map[string]SynthClient
	infos   map[string]*enginev1.EngineInfo
	dead    map[string]bool
	errs    map[string]error
	gate    map[string]chan struct{}
	ensured map[string]int
	down    map[string]bool
}

func NewFakeRouter() *FakeRouter {
	return &FakeRouter{
		clients: map[string]SynthClient{},
		infos:   map[string]*enginev1.EngineInfo{},
		dead:    map[string]bool{},
		errs:    map[string]error{},
		gate:    map[string]chan struct{}{},
		ensured: map[string]int{},
		down:    map[string]bool{},
	}
}

func defaultFakeInfo(name string) *enginev1.EngineInfo {
	return &enginev1.EngineInfo{
		Name:            name,
		ProtocolVersion: enginev1.ProtocolVersion,
		ProtocolMinor:   enginev1.ProtocolMinor,
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsIndexMarks: true,
			SupportsSsml:       true,
			SupportsSpelling:   true,
		},
	}
}

// AddClient registers an arbitrary SynthClient implementation with the default
// fake EngineInfo (minor 2 + Cancel/IndexMarks/SSML/Spelling caps). Tests use
// it for clients that must observe protocol details FakeSynthClient does not
// expose (such as full-stream concurrency).
func (r *FakeRouter) AddClient(name string, client SynthClient) *FakeRouter {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients[name] = client
	r.infos[name] = defaultFakeInfo(name)
	return r
}

func (r *FakeRouter) AddEngine(name string, client *FakeSynthClient) *FakeRouter {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients[name] = client
	r.infos[name] = defaultFakeInfo(name)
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

// SetCaps overrides the advertised Capabilities for the named engine (nil
// simulates a legacy/raw plugin with no Caps message).
func (r *FakeRouter) SetCaps(name string, caps *enginev1.Capabilities) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if info, ok := r.infos[name]; ok {
		info.Caps = caps
	}
}

// SetInfo replaces the cached EngineInfo for the named engine; info may be nil
// to simulate a catalog entry with no info.
func (r *FakeRouter) SetInfo(name string, info *enginev1.EngineInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.infos[name] = info
}

// ClearCatalog removes the cached catalog entry so Catalog reports ok=false.
func (r *FakeRouter) ClearCatalog(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.infos, name)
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

// SetClientDown simulates an engine crash/restart detected by the supervisor:
// ClientAlive reports false for the named engine while the stream itself may
// still have buffered results.
func (r *FakeRouter) SetClientDown(name string, down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down[name] = down
}

// ClientAlive implements StreamHealth.
func (r *FakeRouter) ClientAlive(name string, _ SynthClient) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.down[name]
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
	// HoldText, when non-empty, holds a Synthesize whose request text equals it
	// after emitting its first chunk until ctx is cancelled (never a natural
	// EOF). Tests use it to keep a request active across CancelClient
	// regardless of scheduler timing.
	HoldText string

	mu          sync.Mutex
	synthCount  int
	lastSynth   *enginev1.SynthRequest
	synthReqs   []*enginev1.SynthRequest
	synthIDs    []string
	cancelCount int
	cancelIDs   []string
	active      sync.WaitGroup
}

// Synthesize implements SynthClient.
func (c *FakeSynthClient) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (SynthStream, error) {
	c.mu.Lock()
	c.synthCount++
	c.lastSynth = req
	c.synthReqs = append(c.synthReqs, req)
	c.synthIDs = append(c.synthIDs, req.GetUtteranceId())
	if c.SynthErr != nil {
		err := c.SynthErr
		c.mu.Unlock()
		return nil, err
	}
	// Chunks are immutable after construction, so the pump shares the backing
	// array instead of copying it on every Synthesize call.
	chunks := c.Chunks
	gate := c.GateChan
	delay := c.PerChunkDelay
	streamErr := c.StreamErr
	hold := c.HoldText != "" && req.GetText() == c.HoldText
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
			if hold {
				<-ctx.Done()
				return
			}
		}
		if hold {
			<-ctx.Done()
			return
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
	return c.synthCount
}

// Cancel implements SynthClient. It records the utteranceID for
// assertions and always returns nil (the fake plugin always accepts).
func (c *FakeSynthClient) Cancel(_ context.Context, utteranceID string) error {
	c.mu.Lock()
	c.cancelCount++
	c.cancelIDs = append(c.cancelIDs, utteranceID)
	c.mu.Unlock()
	return nil
}

// SynthIDs returns the utterance IDs of every Synthesize call in order.
func (c *FakeSynthClient) SynthIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.synthIDs))
	copy(out, c.synthIDs)
	return out
}

// CancelIDs returns the utterance IDs of every Cancel call in order.
func (c *FakeSynthClient) CancelIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.cancelIDs))
	copy(out, c.cancelIDs)
	return out
}

// CancelCount returns how many Cancel calls the fake has observed.
func (c *FakeSynthClient) CancelCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancelCount
}

func (c *FakeSynthClient) LastRequest() *enginev1.SynthRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastSynth
}

// SynthRequests returns every SynthRequest in order (one per segment attempt).
func (c *FakeSynthClient) SynthRequests() []*enginev1.SynthRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*enginev1.SynthRequest, len(c.synthReqs))
	copy(out, c.synthReqs)
	return out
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
