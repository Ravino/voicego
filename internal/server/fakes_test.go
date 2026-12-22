package server

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"voicego/internal/dispatch"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

// fakeRouter is the server tests' dispatch.Router: one engine "fake" backed by a
// fakeSynthClient (with a gate + cancel observation) plus optional dead/error
// overrides. It mirrors the Phase 1–3 testEngine behaviour over the v2 plugin
// path.
//
// The router records the LAST engine name passed to EnsureReady (raceMu-guarded)
// so tests that exercise the SET OUTPUT_MODULE → SPEAK resolution chain can
// assert on what the session resolved to (v2.0.2 amend deferred-lookup tests).
type fakeRouter struct {
	client *fakeSynthClient
	dead   bool
	err    error

	engMu        sync.Mutex
	lastEngine   string
	extraEngines map[string]bool

	catMu   sync.Mutex
	catInfo *enginev1.EngineInfo
}

func newFakeRouter() *fakeRouter {
	return &fakeRouter{client: newFakeSynthClient()}
}

// allowEngine permits EnsureReady for an additional engine name backed by the
// same fakeSynthClient (for reload/session tests that need a second engine).
func (r *fakeRouter) allowEngine(name string) {
	r.engMu.Lock()
	if r.extraEngines == nil {
		r.extraEngines = make(map[string]bool)
	}
	r.extraEngines[name] = true
	r.engMu.Unlock()
}

func (r *fakeRouter) EnsureReady(ctx context.Context, engineName string) (dispatch.SynthClient, error) {
	r.engMu.Lock()
	r.lastEngine = engineName
	allowed := engineName == "fake" || r.extraEngines[engineName]
	r.engMu.Unlock()
	if !allowed {
		return nil, errors.New("server_test: unknown engine " + engineName)
	}
	if r.dead {
		return nil, dispatch.ErrEngineDead
	}
	if r.err != nil {
		return nil, r.err
	}
	return r.client, nil
}

// lastEngineSeen returns the most recent engine name EnsureReady saw (race-safe).
// Empty string means EnsureReady has not been called yet on this router.
func (r *fakeRouter) lastEngineSeen() string {
	r.engMu.Lock()
	defer r.engMu.Unlock()
	return r.lastEngine
}

// fakeCapabilities advertises every capability the in-process fake engine
// implements. Tests that need conservative missing/unadvertised behavior use
// an explicit EngineInfo or EngineCatalogSnapshot override instead.
func fakeCapabilities() *enginev1.Capabilities {
	return &enginev1.Capabilities{
		SupportsCancel:     true,
		SupportsSsml:       true,
		SupportsIndexMarks: true,
		SupportsProgress:   true,
		SupportsSpelling:   true,
		SupportsVoiceType:  true,
		ReentrantSynthesis: false,
	}
}

// setCatalogInfo overrides the EngineInfo returned by Catalog for the "fake"
// engine. Passing nil restores the default current-contract Info with
// fakeCapabilities. Tests that exercise conservative missing/unadvertised
// capability behavior pass an explicit Info.
func (r *fakeRouter) setCatalogInfo(info *enginev1.EngineInfo) {
	r.catMu.Lock()
	r.catInfo = info
	r.catMu.Unlock()
}

func (r *fakeRouter) Catalog(engineName string) (dispatch.RouterCatalog, bool) {
	if engineName != "fake" {
		r.engMu.Lock()
		allowed := r.extraEngines[engineName]
		r.engMu.Unlock()
		if !allowed {
			return dispatch.RouterCatalog{}, false
		}
		info := &enginev1.EngineInfo{
			Name:            engineName,
			ProtocolVersion: enginev1.ProtocolVersion,
			ProtocolMinor:   enginev1.ProtocolMinor,
			DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
			Caps:            fakeCapabilities(),
		}
		return dispatch.RouterCatalog{Info: info}, true
	}
	r.catMu.Lock()
	info := r.catInfo
	r.catMu.Unlock()
	if info == nil {
		info = &enginev1.EngineInfo{
			Name:            "fake",
			ProtocolVersion: enginev1.ProtocolVersion,
			ProtocolMinor:   enginev1.ProtocolMinor,
			DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
			Caps:            fakeCapabilities(),
		}
	}
	return dispatch.RouterCatalog{Info: info}, true
}

// fakeSynthClient streams exactly one small PCM chunk per Synthesize, unless its
// gate is armed (then the chunk is held until release fires). It records ctx
// cancellation so a test can assert the stream was torn down.
//
// The client also records the most recent SynthRequest it observed so tests
// that exercise OUTPUT_MODULE / LANGUAGE / VOICE resolution (v2.0.2 amend) can
// assert the values that survived the session's settings → defaults fallback
// chain (enqueueSpeak in session.go).
type fakeSynthClient struct {
	gate *releaseGate

	mu        sync.Mutex
	empty     bool   // when set, Synthesize produces no chunks (empty utterance)
	mark      string // when non-empty, the emitted chunk carries an IndexMark
	synthSeen int
	lastReq   *enginev1.SynthRequest
	cancelled chan struct{}
}

func newFakeSynthClient() *fakeSynthClient {
	return &fakeSynthClient{gate: newReleaseGate(), cancelled: make(chan struct{}, 16)}
}

func (c *fakeSynthClient) Synthesize(ctx context.Context, req *enginev1.SynthRequest) (dispatch.SynthStream, error) {
	c.mu.Lock()
	c.synthSeen++
	c.lastReq = req
	gateActive := c.gate.active()
	empty := c.empty
	mark := c.mark
	c.mu.Unlock()

	out := make(chan synthItem)
	go func() {
		defer close(out)
		if empty {
			return
		}
		if gateActive {
			select {
			case <-ctx.Done():
				c.markCancelled()
				return
			case <-c.gate.wait():
			}
		}
		chunk := &enginev1.AudioChunk{Pcm: []byte{0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE}
		if mark != "" {
			chunk.Event = &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: mark}}
		}
		select {
		case out <- synthItem{chunk: chunk}:
		case <-ctx.Done():
			c.markCancelled()
			return
		}
	}()
	return &fakeStream{out: out, ctx: ctx, onCancel: c.markCancelled}, nil
}

// setEmpty switches Synthesize between the normal single-chunk stream and an
// empty utterance (no PCM chunks, immediate EOF).
func (c *fakeSynthClient) setEmpty(empty bool) {
	c.mu.Lock()
	c.empty = empty
	c.mu.Unlock()
}

// setMark attaches an IndexMark to every emitted chunk (empty string clears).
func (c *fakeSynthClient) setMark(name string) {
	c.mu.Lock()
	c.mark = name
	c.mu.Unlock()
}

func (c *fakeSynthClient) markCancelled() {
	select {
	case c.cancelled <- struct{}{}:
	default:
	}
}

// synthCount returns how many Synthesize calls have landed (race-safe).
func (c *fakeSynthClient) synthCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.synthSeen
}

// lastSynthReq returns the most recent SynthRequest the client has seen
// (race-safe). Returns nil if no SPEAK has been Synthesize'd yet.
func (c *fakeSynthClient) lastSynthReq() *enginev1.SynthRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastReq
}

// Cancel implements dispatch.SynthClient. It marks the in-flight stream
// cancelled so waitForCancel observes the cancel (the dispatcher's new
// post-Z1 contract issues Cancel on every cancel-class teardown).
func (c *fakeSynthClient) Cancel(_ context.Context, _ string) error {
	c.markCancelled()
	return nil
}

// waitForCancel returns true if the stream observed ctx cancellation within d.
func (c *fakeSynthClient) waitForCancel(d time.Duration) bool {
	select {
	case <-c.cancelled:
		return true
	case <-time.After(d):
		return false
	}
}

type synthItem struct {
	chunk *enginev1.AudioChunk
}

type fakeStream struct {
	out      <-chan synthItem
	ctx      context.Context
	onCancel func()
}

func (s *fakeStream) Recv() (*enginev1.AudioChunk, error) {
	select {
	case item, ok := <-s.out:
		if !ok {
			return nil, io.EOF
		}
		return item.chunk, nil
	case <-s.ctx.Done():
		s.onCancel()
		return nil, s.ctx.Err()
	}
}

// fakeEngineDir is the server tests' EngineDirectory: a single enabled engine
// "fake" whose catalog has language "en" with voice "default". A test can mark
// it excluded or swap the catalog.
type fakeEngineDir struct {
	names    []string
	excluded map[string]bool
	cats     map[string]EngineCatalogSnapshot
	kicked   []string
	mu       sync.Mutex
}

func newFakeEngineDir() *fakeEngineDir {
	return &fakeEngineDir{
		names:    []string{"fake"},
		excluded: map[string]bool{},
		cats: map[string]EngineCatalogSnapshot{
			"fake": {
				Languages:     []*enginev1.Language{{Code: "en", Name: "English"}},
				Voices:        []*enginev1.Voice{{Name: "default", Language: "en", Gender: "male"}},
				ProtocolMinor: enginev1.ProtocolMinor,
				Caps:          fakeCapabilities(),
			},
		},
	}
}

func (d *fakeEngineDir) Engines() []string { return d.names }

func (d *fakeEngineDir) Catalog(name string) (EngineCatalogSnapshot, bool) {
	c, ok := d.cats[name]
	return c, ok
}

func (d *fakeEngineDir) IsExcluded(name string) bool { return d.excluded[name] }

func (d *fakeEngineDir) KickSpawn(name string) error {
	d.mu.Lock()
	d.kicked = append(d.kicked, name)
	d.mu.Unlock()
	return nil
}

func (d *fakeEngineDir) kicks() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.kicked))
	copy(out, d.kicked)
	return out
}

// releaseGate is a test-only gate. When active(), Synthesize blocks on wait()
// until releaseAll() fires.
type releaseGate struct {
	mu       sync.Mutex
	armed    bool
	released chan struct{}
	allOnce  sync.Once
}

func newReleaseGate() *releaseGate {
	return &releaseGate{released: make(chan struct{})}
}

func (g *releaseGate) gate(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed = on
}

func (g *releaseGate) active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.armed
}

func (g *releaseGate) wait() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.released
}

func (g *releaseGate) releaseAll() {
	g.allOnce.Do(func() { close(g.released) })
}

// testPlugin is a no-op pkg/api/sink.Plugin used by the server session tests.
type testPlugin struct {
	mu       sync.Mutex
	opens    int
	writes   int
	achieved apisink.AchievedParams
}

func newTestPlugin() *testPlugin { return &testPlugin{} }

func (p *testPlugin) Info() apisink.Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	return apisink.Info{Name: "rec", Achieved: p.achieved}
}

func (*testPlugin) SupportsStreamConfigurable() bool { return false }

func (p *testPlugin) Open(_ context.Context, cfg apisink.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens++
	p.achieved = apisink.AchievedParams{SampleRate: cfg.Format.SampleRate, Channels: cfg.Format.Channels}
	return nil
}

func (p *testPlugin) Write(ctx context.Context, _ apisink.AudioChunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	p.writes++
	p.mu.Unlock()
	return nil
}

func (*testPlugin) Drain(context.Context) error  { return nil }
func (*testPlugin) Cancel(context.Context) error { return nil }
func (*testPlugin) Close() error                 { return nil }

// getTestClient reaches into the package-local registry for the fakeSynthClient
// (with its gate) the dispatcher under d was constructed with.
func getTestClient(t interface{ Helper() }, d *dispatch.Dispatcher) *fakeSynthClient {
	t.Helper()
	clientRegistryMu.Lock()
	defer clientRegistryMu.Unlock()
	return clientRegistry[d]
}

var (
	clientRegistryMu sync.Mutex
	clientRegistry   = map[*dispatch.Dispatcher]*fakeSynthClient{}
)

func registerTestClient(d *dispatch.Dispatcher, c *fakeSynthClient) {
	clientRegistryMu.Lock()
	defer clientRegistryMu.Unlock()
	clientRegistry[d] = c
}

func (r *fakeRouter) RestartOnWedge(string) {}
