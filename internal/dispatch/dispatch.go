// Package dispatch routes synthesis requests to per-triple worker
// goroutines and forwards their PCM output to audio sinks.
//
// A triple is the (ClientID, Engine, Voice) tuple defined in DESIGN_PHASE1
// §2.3 / §7.1. Each triple owns exactly one worker goroutine, lazily
// spawned on the first Enqueue for that triple and torn down after an
// idle TTL elapses. The dispatcher is the sole owner of those workers.
//
// All public methods on Dispatcher are safe for concurrent use. EventSink
// callbacks fire from the triple worker; implementations MUST NOT block
// — the design (§2.3) requires them to hand off to the session writer
// channel and return.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/metrics"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// ErrQueueFull is returned by Enqueue when the target triple's bounded
// buffer is saturated. Callers should map this to an SSIP 4xx error.
var ErrQueueFull = errors.New("dispatch: triple queue full")

// ErrShutdown is returned by Enqueue once Shutdown has begun. The
// dispatcher refuses new work after this point.
var ErrShutdown = errors.New("dispatch: shutdown")

// ErrFormatMismatch is reported via EventSink.OnError when the engine's
// declared PCM format does not match the format the cached sink was
// opened with. The triple is torn down and respawns on the next Enqueue.
var ErrFormatMismatch = errors.New("dispatch: engine/sink PCM format mismatch")

// Triple is the routing key for a worker. Two requests with equal
// Triple values share one worker goroutine and one priority lane set.
type Triple struct {
	ClientID types.ClientID
	Engine   string
	Voice    string
}

// Defaults mirrors the [defaults] table of the root TOML (SPEC §7.2)
// and is retained for engine/output fallback resolution. The dispatcher
// consults Engine/OutputModule when a Request omits them; request
// resolution otherwise happens in the session.
type Defaults struct {
	Engine       string
	Language     string
	Voice        string
	OutputModule string
}

// WireParams carries the SSIP wire-scale synthesis parameters verbatim
// (−100..100), forwarded to the engine plugin unchanged (SPEC_V2 §1.7 — the
// plugin owns all clamping/native-unit mapping; voicegod does NOT clamp or
// scale). The triple worker copies these straight into the gRPC SynthRequest.
type WireParams struct {
	Rate   int
	Pitch  int
	Volume int
}

// Request bundles everything a triple worker needs to process one SPEAK.
//
// In v2 the worker forwards Text/Voice/Language/Params to the engine PLUGIN
// over gRPC (Synthesize) verbatim — there is no host-side Normalize (SPEC_V2
// §1.7). The worker assigns a unique UtteranceID for Cancel correlation (§2.3).
type Request struct {
	ClientID    types.ClientID
	Priority    types.Priority
	Engine      string
	Voice       string
	Language    string
	OutputMod   string
	Text        string
	Params      WireParams
	SSML        bool
	Punctuation string
	Spelling    bool
	Events      EventSink
	MessageID   types.MessageID

	// enqueuedAt is stamped by Enqueue and used to measure queue dwell,
	// first-chunk latency and total request latency. Unexported: callers do not
	// set it.
	enqueuedAt time.Time
}

// EventSink delivers SSIP-shaped lifecycle events back to the owning
// session. Callbacks fire from the triple worker goroutine, so they
// MUST NOT block — implementations are expected to enqueue onto the
// session writer channel and return immediately.
type EventSink interface {
	OnBegin(types.MessageID)
	OnEnd(types.MessageID)
	OnCancel(types.MessageID)
	OnIndexMark(types.MessageID, string)
	OnError(types.MessageID, error)
}

// Config configures a Dispatcher. Zero values for QueueSize and IdleTTL
// pick the documented defaults (64 and 30 s respectively).
type Config struct {
	// QueueSize is the per-triple bounded buffer capacity. Default 64.
	QueueSize int
	// IdleTTL is how long an idle triple worker survives before
	// deregistering itself. Default 30 s.
	IdleTTL time.Duration
	// SinkFactory builds a fresh, unopened sink for an output module. It is
	// used to reopen a sink after a device failure (a sink handle is
	// single-use). nil reopens the configured instance, which only suits
	// plugins that tolerate Open after Close (test fakes).
	SinkFactory func(module string) (apisink.Plugin, error)
	// SinkOpenTimeout bounds one attempt to open an output device. While the
	// device is down a SPEAK fails after at most this long, with an error
	// event carrying its message id, instead of waiting. Default 1.5 s: a
	// healthy open takes well under 100 ms and ALSA's own EBUSY retries add at
	// most 850 ms, so 1.5 s never cuts a working open short yet keeps the wait
	// short enough for a client to fall back to another speech service.
	SinkOpenTimeout time.Duration
	// Metrics is the optional metrics registry the dispatcher updates
	// (queue depth/rejections, sink opens, audio bytes, engine wedge restarts,
	// latency histograms). nil disables recording.
	Metrics *metrics.Registry
}

const (
	defaultQueueSize = 64
	defaultIdleTTL   = 30 * time.Second
)

// Dispatcher routes Requests to per-triple worker goroutines.
//
// One Dispatcher per server process. Construct with New.
type Dispatcher struct {
	router   Router
	sinks    map[string]apisink.Plugin
	outputs  map[string]apisink.Config
	defaults Defaults
	cfg      Config
	logger   *slog.Logger

	// rootCtx is the dispatcher-wide parent. Cancelled by Shutdown.
	rootCtx    context.Context
	rootCancel context.CancelFunc

	// shutdownCh is closed by Shutdown to slam the acceptance gate.
	// Enqueue selects on it to refuse new work after shutdown begins.
	shutdownCh chan struct{}
	// shutdownOnce guards close(shutdownCh) and the cancel of rootCtx.
	shutdownOnce sync.Once

	// mu guards workers. Writes only on spawn / deregister.
	mu      sync.RWMutex
	workers map[Triple]*tripleWorker

	// wg tracks all live triple workers so Shutdown can join them.
	wg sync.WaitGroup

	// sinkCache holds opened sinks keyed by (output module, format)
	// so identical triples share one backend instance.
	sinkCache *sinkCache

	// metrics is the optional registry injected via Config.Metrics; nil-safe.
	metrics *metrics.Registry

	// streamsInFlight is the live count of triple-worker streamChunks
	// invocations currently in progress (entered streamChunks but not
	// yet returned). Bumped +1 on entry and -1 via defer on every exit
	// path (clean EOF, ctx cancel, error). BUG 2 wedge instrumentation
	// (2026-06-05): the post-wedge state-of-affairs probe reads this
	// counter to distinguish a "workers stuck in stream.Recv" wedge
	// (counter > 0 + JACK writer idle) from a "resource leak with idle
	// workers" wedge (counter == 0 + JACK writer idle).
	streamsInFlight atomic.Int64

	// engineGates serialises Synthesize streams per engine. Added
	// 2026-06-07 to fix the rhvoice / espeak-ng "lang-switch silent-
	// fail" class: stack capture showed 4 parallel Synthesize handlers
	// + 2 parallel synth workers on a single plugin process under fast
	// Orca Voice/Language dropdown sweeps. The dispatcher spawns ONE
	// triple worker per (ClientID, Engine, Voice) and each fires
	// Synthesize concurrently — so seven distinct voices arriving
	// sub-second produces seven parallel streams to a plugin whose
	// internal serializer can only run one synth at a time. The plugin
	// queues them up and each new arrival's ctx.Done fires from the
	// next CANCEL before its 701 BEGIN ever flushes.
	//
	// Each gate pairs a mutex (held for the entire Synthesize stream
	// lifetime) with the current cancel func. On acquire, the new SPEAK
	// FIRST cancels any in-flight stream on the same engine (so the
	// previous tripleWorker's streamChunks observes ctx.Done and exits
	// cleanly), THEN waits for the mutex (so the previous tripleWorker
	// has unwound and released before we open the new Synthesize
	// stream). One outbound Synthesize per engine at any moment, with
	// cancel-before-reopen semantics matching what the plugin-internal
	// serializer can actually service.
	engineGatesMu sync.Mutex
	engineGates   map[string]*engineGate
}

// engineGate serialises Synthesize streams to a single engine plugin.
// Held by the triple worker for the duration of its Synthesize stream.
// active holds the in-flight stream's streamCtx + streamCancel (nil
// when no stream is active). We publish BOTH so the next acquirer can
// inspect prev.ctx — if prev is already cancelled (client moved on /
// the prev's reqCtx is done), the new acquirer fires prev.cancel to
// help unblock a possibly-wedged prev; if prev is healthy, the new
// acquirer simply waits on mu without disturbing prev. atomic.Pointer
// to a small struct keeps the load lock-free.
type engineGate struct {
	mu     sync.Mutex
	active atomic.Pointer[gateOwner]
}

// gateOwner is the in-flight stream's ctx + cancel pair published into
// the engine gate so the next acquirer can decide whether to disturb
// the previous owner (see acquireEngineGate).
type gateOwner struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// New constructs a Dispatcher (Phase 4.4: plugin routing).
//
// router is the engine-plugin supervisor façade the triple workers drive: SPEAK
// → router.EnsureReady → the plugin's gRPC Synthesize (SPEC_V2 §3.1, §2.1). The
// dispatcher no longer holds in-process engine.Engine instances; engine
// existence/validation is the supervisor's concern. sinks holds Plugin factories
// the dispatcher invokes lazily on first triple needing them. outputs maps an
// OutputModule name to the sink.OutputConfig passed to Plugin.Open.
//
// Returns an error if router is nil, sinks is empty, cfg.QueueSize is negative,
// or defaults.OutputModule references an unknown sink. defaults.Engine is NOT
// validated here (the supervisor owns the engine set, and a dead/unknown engine
// surfaces at SPEAK time per the FROZEN semantics, §1.6).
func New(
	router Router,
	sinks map[string]apisink.Plugin,
	outputs map[string]apisink.Config,
	defaults Defaults,
	cfg Config,
	logger *slog.Logger,
) (*Dispatcher, error) {
	if router == nil {
		return nil, errors.New("dispatch: New: nil router")
	}
	if len(sinks) == 0 {
		return nil, errors.New("dispatch: New: sinks map is empty")
	}
	if cfg.QueueSize < 0 {
		return nil, fmt.Errorf("dispatch: New: invalid QueueSize=%d", cfg.QueueSize)
	}
	if cfg.QueueSize == 0 {
		cfg.QueueSize = defaultQueueSize
	}
	if cfg.IdleTTL < 0 {
		return nil, fmt.Errorf("dispatch: New: invalid IdleTTL=%s", cfg.IdleTTL)
	}
	if cfg.IdleTTL == 0 {
		cfg.IdleTTL = defaultIdleTTL
	}
	if cfg.SinkOpenTimeout < 0 {
		return nil, fmt.Errorf("dispatch: New: invalid SinkOpenTimeout=%s", cfg.SinkOpenTimeout)
	}
	if defaults.OutputModule != "" {
		if _, ok := sinks[defaults.OutputModule]; !ok {
			return nil, fmt.Errorf("dispatch: New: defaults.OutputModule=%q not in sinks map", defaults.OutputModule)
		}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if outputs == nil {
		outputs = map[string]apisink.Config{}
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	d := &Dispatcher{
		router:      router,
		sinks:       sinks,
		outputs:     outputs,
		defaults:    defaults,
		cfg:         cfg,
		logger:      logger,
		rootCtx:     rootCtx,
		rootCancel:  rootCancel,
		shutdownCh:  make(chan struct{}),
		workers:     make(map[Triple]*tripleWorker),
		engineGates: make(map[string]*engineGate),
		metrics:     cfg.Metrics,
	}
	d.sinkCache = newSinkCache(rootCtx, d.sinks, d.outputs, logger)
	d.sinkCache.metrics = cfg.Metrics
	d.sinkCache.factory = cfg.SinkFactory
	if cfg.SinkOpenTimeout > 0 {
		d.sinkCache.openTimeout = cfg.SinkOpenTimeout
	}
	return d, nil
}

// PrewarmSink opens and caches the sink for module at the given PCM
// format ahead of the first SPEAK, so the audio backend (JACK client +
// ports + libsamplerate state) is fully warm by the time real audio
// flows. Without this, the sink opens lazily on the first Write and the
// cold-start cost (jack_client_open + port registration + SRC warmup)
// lands while the RT thread is already draining — producing the
// first-utterance underruns the owner observed on real hardware.
//
// PrewarmSink populates the SAME cache the triple workers consult via
// getOrOpen, keyed on module. A subsequent Enqueue whose triple resolves
// to (module, fmt) reuses the prewarmed Sink with no second Open. Calling
// PrewarmSink twice (or with the cache already populated by a worker) is
// a no-op beyond the first.
//
// Returns a wrapped error if the module is unknown or the backend Open
// fails. Returns ErrShutdown if the dispatcher is already shutting down.
// Safe for concurrent use; concurrent prewarm + Enqueue for the same
// module race only on the entry's sync.Once.
func (d *Dispatcher) PrewarmSink(ctx context.Context, module string, pcm apitypes.PCMFormat) error {
	if ctx == nil {
		return errors.New("dispatch: PrewarmSink: nil ctx")
	}
	if module == "" {
		return errors.New("dispatch: PrewarmSink: empty output module")
	}
	if _, ok := d.sinks[module]; !ok {
		return fmt.Errorf("dispatch: PrewarmSink: unknown output module %q", module)
	}
	return d.sinkCache.prewarm(ctx, module, pcm)
}

// Enqueue submits one Request for routing. Returns ErrShutdown if the
// dispatcher is shutting down, ErrQueueFull if the target triple's
// bounded buffer is saturated, or ctx.Err() if ctx fires while waiting
// for the dispatcher gate.
//
// The call is non-blocking on a healthy triple: enqueue is a single
// non-blocking chan send. Validation that the engine name resolves is
// done here; voice/language validation is deferred to the engine.
func (d *Dispatcher) Enqueue(ctx context.Context, req Request) error {
	if ctx == nil {
		return errors.New("dispatch: Enqueue: nil ctx")
	}
	if req.Engine == "" {
		return errors.New("dispatch: Enqueue: empty Engine")
	}
	if req.Events == nil {
		return errors.New("dispatch: Enqueue: nil EventSink")
	}
	// The engine name is NOT validated here: the supervisor owns the engine set
	// (lazy engines may not be spawned yet, a DEAD engine is still selectable),
	// and an unknown/dead engine surfaces at SPEAK time in the worker via
	// router.EnsureReady → SSIP 502/503 (SPEC_V2 §1.6). Enqueue stays a fast,
	// non-blocking chan send.
	if req.OutputMod != "" {
		if _, ok := d.sinks[req.OutputMod]; !ok {
			return fmt.Errorf("dispatch: Enqueue: unknown output module %q", req.OutputMod)
		}
	}

	// Acceptance gate: refuse new work after Shutdown has begun.
	select {
	case <-d.shutdownCh:
		return ErrShutdown
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	req.enqueuedAt = time.Now()
	key := Triple{ClientID: req.ClientID, Engine: req.Engine, Voice: req.Voice}
	for {
		w := d.getOrSpawn(key)
		if w == nil {
			// Spawn lost the race against Shutdown.
			return ErrShutdown
		}
		// Hold d.mu in RLock for the duration of the send so the
		// worker's idle-exit (which takes d.mu in write mode via
		// deregister) cannot race with our send. If the worker
		// already deregistered between getOrSpawn and here, the
		// alive flag will be false and we'll respawn.
		d.mu.RLock()
		if !w.alive {
			d.mu.RUnlock()
			continue
		}
		// Reserve the queue-depth slot BEFORE publishing the request to the
		// worker. The worker may receive, pop and decrement the gauge as soon
		// as the send completes; incrementing first keeps the modification
		// order (+1 before -1) so a concurrent scrape never observes a
		// transient negative depth. Roll the reservation back if the send is
		// rejected because the worker's channel is full.
		d.metrics.QueueDepthAdd(1)
		select {
		case w.ch <- req:
			d.mu.RUnlock()
			return nil
		default:
			d.metrics.QueueDepthAdd(-1)
			d.metrics.QueueRejected()
			d.mu.RUnlock()
			return ErrQueueFull
		}
	}
}

// getOrSpawn returns the worker for key, creating one if absent. Returns
// nil if the dispatcher is shutting down and the worker could not be
// (re)spawned.
func (d *Dispatcher) getOrSpawn(key Triple) *tripleWorker {
	d.mu.RLock()
	w, ok := d.workers[key]
	d.mu.RUnlock()
	if ok {
		return w
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	// Recheck under write lock.
	if w, ok = d.workers[key]; ok {
		return w
	}
	// Refuse spawn if shutdown began between the RUnlock and Lock.
	select {
	case <-d.shutdownCh:
		return nil
	default:
	}
	w = d.spawnLocked(key)
	d.workers[key] = w
	return w
}

// CancelClient signals every triple worker owned by clientID to drop
// its pending lanes and cancel any in-flight request ctx. Non-blocking
// and idempotent — duplicate calls coalesce on the per-worker quit
// channel.
func (d *Dispatcher) CancelClient(clientID types.ClientID) {
	d.mu.RLock()
	matching := make([]*tripleWorker, 0)
	for k, w := range d.workers {
		if k.ClientID == clientID {
			matching = append(matching, w)
		}
	}
	d.mu.RUnlock()
	if orderingOn() {
		traceOrdering(d.logger, "dispatch.cancel_client", 0, "",
			"client_id", uint64(clientID), "workers", len(matching))
	}
	for _, w := range matching {
		w.cancelClient()
	}
}

// CancelMessage signals the worker owning clientID to drop msgID from
// its pending lanes or cancel its in-flight ctx if msgID is currently
// active. Non-blocking. No-op if no worker matches.
func (d *Dispatcher) CancelMessage(clientID types.ClientID, msgID types.MessageID) {
	d.mu.RLock()
	matching := make([]*tripleWorker, 0)
	for k, w := range d.workers {
		if k.ClientID == clientID {
			matching = append(matching, w)
		}
	}
	d.mu.RUnlock()
	for _, w := range matching {
		w.cancelMessage(msgID)
	}
}

// Shutdown closes the acceptance gate, signals every triple worker to
// drain, waits for every worker to exit (or ctx to fire), then closes
// every opened sink. Subsequent Enqueue calls return ErrShutdown.
//
// Returns ctx.Err() if ctx fires before all workers exit; nil otherwise.
// Idempotent — second call returns nil immediately.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	d.shutdownOnce.Do(func() {
		close(d.shutdownCh)
		// Snapshot the workers so cancelClient sees a stable set.
		d.mu.RLock()
		workers := make([]*tripleWorker, 0, len(d.workers))
		for _, w := range d.workers {
			workers = append(workers, w)
		}
		d.mu.RUnlock()
		for _, w := range workers {
			w.cancelClient()
		}
		// Cancel the root ctx so any goroutine still reading from
		// rootCtx.Done() (notably the sink cache's Open calls)
		// unblocks promptly.
		d.rootCancel()
	})

	done := make(chan struct{})
	go func() {
		// Owner: Shutdown. Stop: wg.Wait returns when every triple
		// worker has exited (idle TTL exit OR quit-chan close).
		// Observation point: this anonymous func returns after Wait.
		d.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		// All workers exited cleanly; safe to close cached sinks now.
		if err := d.sinkCache.closeAll(); err != nil {
			d.logger.Error("dispatch: sink cache close", "err", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// deregister removes the triple from the workers map and marks the
// worker as no-longer-accepting sends. Called from the worker's defer
// stack on every exit path (idle TTL, quit/Shutdown, cancelClient).
//
// Acquiring d.mu in write mode here mutually excludes the RLock
// Enqueue holds during a send, so no Enqueue can land a request on a
// dying worker's chan without observing the !alive flag.
func (d *Dispatcher) deregister(key Triple, w *tripleWorker) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.alive = false
	// Only remove if the entry still points at this exact worker. A
	// new spawn between the worker's exit decision and this call must
	// not be clobbered.
	if cur, ok := d.workers[key]; ok && cur == w {
		delete(d.workers, key)
	}
}

// activeTriples returns the count of live triple workers. Used by tests.
func (d *Dispatcher) activeTriples() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.workers)
}

// StreamsInFlight returns the live count of triple-worker streamChunks
// invocations currently in progress. BUG 2 wedge diagnostic exposed
// publicly so the operator's pprof scrape / probe can read it.
func (d *Dispatcher) StreamsInFlight() int64 {
	return d.streamsInFlight.Load()
}

// ActiveTriplesPublic mirrors activeTriples for diagnostic exposure.
func (d *Dispatcher) ActiveTriplesPublic() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.workers)
}

// acquireEngineGate serialises Synthesize streams per engine. Called from
// tripleWorker.processSegment just before the outbound client.Synthesize.
//
// Semantics (2026-06-07 multi-client regression fix on top of the
// lang-switch silent-fail fix):
//
//  1. Look up / create the engine's gate.
//  2. Peek at the in-flight stream's ctx (if any). If prev.ctx is
//     ALREADY done, the previous owner has been cancelled (e.g. client
//     CANCEL'd, or its reqCtx fired) but may be wedged in a CGo
//     callback inside the plugin process — fire prev.cancel
//     defensively (idempotent on a done ctx, but it makes the cancel
//     edge explicit for the trace). If prev.ctx is HEALTHY, do NOT
//     disturb it: the previous SPEAK is a legitimate concurrent
//     client's in-flight work; we just wait for mu. This is the fix
//     for the multi-client regression where the original cancel-prev
//     killed every parallel SPEAK on the same engine before its 701
//     BEGIN flushed.
//  3. Acquire the gate's mutex — blocks until the previous owner's
//     defer fires. This is the serialisation barrier: at most one
//     Synthesize per engine at any moment, matching the plugin's
//     internal serializer.
//  4. Publish our own streamCtx + streamCancel via atomic.Pointer so
//     the NEXT acquirer can apply the inspection in step 2.
//
// The lang-switch wedge path is unbroken because the wedge unblock now
// lives on the cancel path itself: tripleWorker.cancelPluginUtterance
// fires the plugin's Cancel RPC on every cancel-class exit (Z1 fix,
// 2026-06-07). That is the dispatcher → plugin Cancel handshake that
// unparks a backend stalled in voicego_rb_write_blocking — the gate
// cancel-prev was the temporary workaround before that RPC existed.
//
// Returns a release func to be deferred. The release clears the
// publication and unlocks the mutex.
func (d *Dispatcher) acquireEngineGate(engine string, myCtx context.Context, myCancel context.CancelFunc) func() {
	d.engineGatesMu.Lock()
	g, ok := d.engineGates[engine]
	if !ok {
		g = &engineGate{}
		d.engineGates[engine] = g
	}
	d.engineGatesMu.Unlock()

	// Step 2: inspect the in-flight owner. Only disturb it if its ctx is
	// ALREADY done (cancelled / deadline elapsed) — that's the wedged-
	// after-cancel case where the previous tripleWorker may be stuck in
	// stream.Recv waiting on a parked plugin backend. A healthy concurrent
	// SPEAK from another client is left alone; the mu barrier below
	// provides the serialisation.
	prev := g.active.Load()
	cancelledPrev := false
	if prev != nil && prev.ctx.Err() != nil {
		prev.cancel()
		cancelledPrev = true
	}
	if orderingOn() {
		traceOrdering(d.logger, "gate.inspect_prev", 0, engine,
			"had_prev", prev != nil,
			"cancelled_prev", cancelledPrev)
	}

	// Step 3: barrier — wait for previous owner to actually unwind.
	g.mu.Lock()
	if orderingOn() {
		traceOrdering(d.logger, "gate.mu_acquired", 0, engine)
	}

	// Step 4: publish our ctx + cancel.
	g.active.Store(&gateOwner{ctx: myCtx, cancel: myCancel})

	return func() {
		g.active.Store(nil)
		g.mu.Unlock()
		if orderingOn() {
			traceOrdering(d.logger, "gate.released", 0, engine)
		}
	}
}
