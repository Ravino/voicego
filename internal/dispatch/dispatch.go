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
	Engine   string
	Language string
	Voice    string
	// OutputModule is the global default sink name (or "auto").
	OutputModule string
	// EngineOutputModules maps an engine name to its per-engine sink override
	// ([[engines.engine]].output_module). Used when a Request has no explicit
	// OutputMod. Empty/absent means inherit OutputModule. Values may be a
	// loaded sink name or "auto".
	EngineOutputModules map[string]string
}

// WireParams carries the SSIP wire-scale synthesis parameters verbatim
// (−100..100), forwarded to the engine plugin unchanged (SPEC_V2 §1.7 — the
// plugin owns all clamping/native-unit mapping; voicegod does NOT clamp or
// scale). The triple worker copies these straight into the gRPC SynthRequest.
type WireParams struct {
	Rate       int
	Pitch      int
	PitchRange int // SSIP wire -100..100; 0 = native default range (ProtocolMinor 2)
	Volume     int
}

// Request bundles everything a triple worker needs to process one SPEAK.
//
// In v2 the worker forwards Text/Voice/Language/Params to the engine PLUGIN
// over gRPC (Synthesize) verbatim — there is no host-side Normalize (SPEC_V2
// §1.7). The worker assigns a unique UtteranceID for Cancel correlation (§2.3).
type Request struct {
	ClientID types.ClientID
	Priority types.Priority
	// GroupID is the BLOCK group snapshotted at admission (0 = outside a
	// block; ADR-0009 §7.4). Session-owned; zero value preserves semantics
	// for callers that do not use BLOCK.
	GroupID      uint64
	Engine       string
	Voice        string
	Language     string
	OutputMod    string
	Text         string
	Params       WireParams
	SSML         bool
	Punctuation  string // "" = plugin config default; else none|some|most|all
	Spelling     bool
	CapLetRecogn string            // "" = plugin config default; else none|spell|icon
	VoiceType    string            // "" = unset; else male1..male3/female1..female3/child_male/child_female
	Kind         types.MessageKind // SSIP verb kind (SPEAK/CHAR/KEY/SOUND_ICON)
	// Notify is the message's immutable notification subscription snapshot
	// taken from the session's SET NOTIFICATION state when the message was
	// admitted. Zero means no 7xx lifecycle events are emitted for this
	// message (terminal failures bypass the mask in the session).
	Notify    types.NotifyMask
	Events    EventSink
	MessageID types.MessageID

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

// PauseEventSink is an optional additive extension of EventSink implemented by
// sinks that want 704 PAUSED / 705 RESUMED notifications (ADR-0008 §2.2).
// Existing EventSink implementations stay valid; workers type-assert on it.
// Callbacks fire from the triple worker goroutine and MUST NOT block.
type PauseEventSink interface {
	OnPause(types.MessageID)
	OnResume(types.MessageID)
}

// clientPause is the level-triggered per-client pause gate. changed is closed
// and replaced on every state transition so waiters re-read state() and never
// poll or miss a transition. mu is independent of Dispatcher.pauseMu (which
// only guards the map and is a leaf lock).
type clientPause struct {
	mu      sync.Mutex
	paused  bool
	changed chan struct{}
}

func newClientPause() *clientPause {
	return &clientPause{changed: make(chan struct{})}
}

func (p *clientPause) state() (bool, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused, p.changed
}

// set flips the pause gate and reports whether an actual state transition
// occurred (used to count pause_gate transitions in metrics without inflating
// duplicate PAUSE/RESUME calls).
func (p *clientPause) set(paused bool) bool {
	p.mu.Lock()
	changed := false
	if p.paused != paused {
		p.paused = paused
		changed = true
		close(p.changed)
		p.changed = make(chan struct{})
	}
	p.mu.Unlock()
	return changed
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
	// FirstChunkDeadline bounds the wait from Synthesize-OK to the first chunk
	// on a stream; exceeding it cancels the stream, emits an engine-wedge
	// error, and requests an engine restart. Zero uses the 12 s production
	// default (a cold piper model load). Injectable so tests exercise the
	// wedge path without sleeping 12 s.
	FirstChunkDeadline time.Duration
	// InterChunkDeadline bounds the gap between two subsequent chunks after
	// the first arrived. Zero uses the 3 s production default.
	InterChunkDeadline time.Duration
	// EndpointKinds maps an endpoint ID (the sinks map key) to its configured
	// backend kind (Output.Name). Used for auto expansion and endpoint reopen
	// via SinkFactory. When empty, outputs[id].Name (or id for legacy configs)
	// is used.
	EndpointKinds map[string]string
	// EndpointOrder lists endpoint IDs in [[include.output]] declaration order;
	// auto expands each backend kind in this order. Empty keeps legacy
	// name-based auto ordering.
	EndpointOrder []string
}

const (
	defaultQueueSize = 64
	defaultIdleTTL   = 30 * time.Second
)

// dispatchSnapshot is the immutable routing configuration swapped atomically
// on reload (ADR-0017 §7.5). defaults and engineOutputs must never be mutated
// after publication; UpdateDefaults builds a fresh snapshot.
type dispatchSnapshot struct {
	defaults      Defaults
	engineOutputs map[string]string
}

// Dispatcher routes Requests to per-triple worker goroutines.
//
// One Dispatcher per server process. Construct with New.
type Dispatcher struct {
	router  Router
	sinks   map[string]apisink.Plugin
	outputs map[string]apisink.Config
	cfg     Config
	logger  *slog.Logger

	// runtime holds the immutable routing defaults snapshot. Each routing
	// decision reads it once; UpdateDefaults atomically swaps it during reload
	// commit (linearization point is the server snapshot swap that precedes
	// it: supervisor commit -> server snapshot swap -> dispatch update).
	runtime atomic.Pointer[dispatchSnapshot]

	// autoCandidates is the fixed auto order filtered to loaded sinks.
	// stickyMu guards sticky, the per-source (defaults / engine:<name> /
	// request) working sink chosen by boot probing or a successful fallback.
	autoCandidates []string
	stickyMu       sync.Mutex
	sticky         map[string]string

	// rootCtx is the dispatcher-wide parent. Cancelled by Shutdown.
	rootCtx    context.Context
	rootCancel context.CancelFunc

	// shutdownCh is closed by Shutdown to slam the acceptance gate.
	// Enqueue selects on it to refuse new work after shutdown begins.
	shutdownCh chan struct{}
	// admissionOnce guards close(shutdownCh) (stop accepting new work).
	admissionOnce sync.Once
	// shutdownOnce guards the one-time worker cancellation + rootCtx cancel.
	shutdownOnce sync.Once

	// mu guards workers. Writes only on spawn / deregister.
	mu      sync.RWMutex
	workers map[Triple]*tripleWorker

	// pauseWatch is closed and replaced whenever a per-client pause entry is
	// created, waking workers waiting for a client's gate to appear. Guarded
	// by pauseMu.
	pauseWatch chan struct{}

	// pauseMu guards pauses, the per-client pause gate map. It is a leaf lock:
	// it is never held while taking Dispatcher.mu, worker.stateMu, or calling
	// an event sink. Per-entry state is guarded by clientPause.mu.
	pauseMu sync.Mutex
	pauses  map[types.ClientID]*clientPause

	// wg tracks all live triple workers so Shutdown can join them.
	wg sync.WaitGroup

	// arbiters holds one output arbiter per configured output module. Each
	// arbiter owns that module's single sink handle and serialises every
	// device operation across triples/engines.
	arbitersMu sync.Mutex
	arbiters   map[string]*outputArbiter
	// endpoints holds the ADR-0016 endpoint controller for every plugin that
	// implements pkg/api/sink.Endpoint. Legacy Plugin sinks stay in arbiters.
	endpoints map[string]*endpointRuntime

	// clock and agingStep are injectable for deterministic queue/lease aging
	// tests. Zero clock means time.Now; zero agingStep means the 5 s default.
	clock     func() time.Time
	agingStep time.Duration

	// metrics is the optional registry injected via Config.Metrics; nil-safe.
	metrics *metrics.Registry

	// warnMu guards warnedFeatures, the once-per-(engine, feature) WARN
	// latches for ProtocolMinor-2 parameters withheld from older plugins.
	// Keyed by engine so the warning is emitted once per engine process
	// configuration rather than once per (client, engine, voice) worker.
	warnMu         sync.Mutex
	warnedFeatures map[string]struct{}

	// capWarnMu guards capWarned, the once-per-(engine, feature) latches for
	// capability-enforcement WARN/INFO notices (contract v1.3). Kept separate
	// from warnedFeatures (ProtocolMinor-2 parameter gating) so keys and
	// messages never collide.
	capWarnMu sync.Mutex
	capWarned map[string]struct{}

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
	// sem is a one-token semaphore: an owner receives the token on acquire
	// and returns it on release. A waiter selects on the token and its own
	// context so a request cancelled while waiting for the gate (STOP/CANCEL)
	// aborts promptly instead of waiting for the current healthy owner.
	sem    chan struct{}
	active atomic.Pointer[gateOwner]
}

// gateOwner is the in-flight stream's ctx + cancel pair published into
// the engine gate so the next acquirer can decide whether to disturb
// the previous owner (see acquireEngineGate).
type gateOwner struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// buildDispatchSnapshot validates defaults against the loaded sinks and returns
// an immutable snapshot owning a copy of non-empty EngineOutputModules.
func buildDispatchSnapshot(sinks map[string]apisink.Plugin, autoCandidates []string, defaults Defaults, errPrefix string) (*dispatchSnapshot, error) {
	if defaults.OutputModule != "" {
		if defaults.OutputModule == AutoOutputModule {
			if len(autoCandidates) == 0 {
				return nil, fmt.Errorf("%sdefaults.OutputModule=\"auto\" but no auto candidate sink is loaded", errPrefix)
			}
		} else if _, ok := sinks[defaults.OutputModule]; !ok {
			return nil, fmt.Errorf("%sdefaults.OutputModule=%q not in sinks map", errPrefix, defaults.OutputModule)
		}
	}
	engineOutputs := make(map[string]string, len(defaults.EngineOutputModules))
	for engine, mod := range defaults.EngineOutputModules {
		if mod == "" {
			continue
		}
		if mod == AutoOutputModule {
			if len(autoCandidates) == 0 {
				return nil, fmt.Errorf("%sengine %q output_module=\"auto\" but no auto candidate sink is loaded", errPrefix, engine)
			}
		} else if _, ok := sinks[mod]; !ok {
			return nil, fmt.Errorf("%sengine %q output_module=%q not in sinks map", errPrefix, engine, mod)
		}
		engineOutputs[engine] = mod
	}
	defaults.EngineOutputModules = nil
	return &dispatchSnapshot{defaults: defaults, engineOutputs: engineOutputs}, nil
}

// snapshot returns the current immutable routing defaults.
func (d *Dispatcher) snapshot() *dispatchSnapshot {
	if snap := d.runtime.Load(); snap != nil {
		return snap
	}
	return &dispatchSnapshot{engineOutputs: map[string]string{}}
}

// UpdateDefaults atomically replaces the dispatcher routing defaults during a
// reload commit (ADR-0017 §7.5). The commit order is supervisor Commit ->
// server snapshot swap -> UpdateDefaults; this method is the final step and
// requests started concurrently observe either the old or new snapshot
// consistently. EngineOutputModules values are validated against the loaded
// sinks and copied so caller mutation cannot race with routing.
// ValidateDefaults checks that defaults (including per-engine output_module
// overrides) reference only loaded sinks or "auto", using the same rules as
// UpdateDefaults, without publishing a snapshot. The reload worker calls it
// during Prepare so Commit cannot fail validation.
func (d *Dispatcher) ValidateDefaults(defaults Defaults) error {
	if d == nil {
		return errors.New("dispatch: ValidateDefaults: nil dispatcher")
	}
	_, err := buildDispatchSnapshot(d.sinks, d.autoCandidates, defaults, "dispatch: ValidateDefaults: ")
	return err
}

func (d *Dispatcher) UpdateDefaults(defaults Defaults) error {
	snap, err := buildDispatchSnapshot(d.sinks, d.autoCandidates, defaults, "dispatch: UpdateDefaults: ")
	if err != nil {
		return err
	}
	d.runtime.Store(snap)
	return nil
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
	autoCandidates := buildAutoCandidatesWithEndpoints(sinks, outputs, cfg.EndpointKinds, cfg.EndpointOrder)
	snap, err := buildDispatchSnapshot(sinks, autoCandidates, defaults, "dispatch: New: ")
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if outputs == nil {
		outputs = map[string]apisink.Config{}
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	d := &Dispatcher{
		router:         router,
		sinks:          sinks,
		outputs:        outputs,
		cfg:            cfg,
		logger:         logger,
		rootCtx:        rootCtx,
		rootCancel:     rootCancel,
		shutdownCh:     make(chan struct{}),
		workers:        make(map[Triple]*tripleWorker),
		pauses:         make(map[types.ClientID]*clientPause),
		pauseWatch:     make(chan struct{}),
		engineGates:    make(map[string]*engineGate),
		warnedFeatures: make(map[string]struct{}),
		capWarned:      make(map[string]struct{}),
		metrics:        cfg.Metrics,
		autoCandidates: autoCandidates,
		sticky:         make(map[string]string),
	}
	d.runtime.Store(snap)
	d.arbiters = make(map[string]*outputArbiter, len(sinks))
	d.endpoints = make(map[string]*endpointRuntime, len(sinks))
	for name, plugin := range sinks {
		cfg := outputs[name]
		if cfg.EndpointID == "" {
			cfg.EndpointID = name
		}
		kind := cfg.Name
		if k, ok := cfgEndpointKind(d.cfg.EndpointKinds, name); ok && k != "" {
			kind = k
		}
		if _, ok := plugin.(apisink.Endpoint); ok {
			if kind == "" {
				kind = name
			}
			d.endpoints[name] = newEndpointRuntime(d, name, kind, cfg, plugin, logger, rootCtx)
			continue
		}
		if plugin != nil {
			if caps := plugin.Info().Caps; caps.Concurrency == apisink.ConcurrencyShared {
				logger.Warn("sink plugin declares ConcurrencyShared but does not implement sink.Endpoint; using exclusive legacy wrapper",
					slog.String("endpoint", name), slog.String("backend", outputBackendKind(name, cfg)))
			}
		}
		d.arbiters[name] = newOutputArbiter(d, name, cfg, plugin, logger, rootCtx)
	}
	return d, nil
}

// PrewarmSink asks the module's Output Arbiter to open and retain the
// sink handle at the given PCM format ahead of the first SPEAK, so the
// audio backend (JACK client + ports + libsamplerate state) is fully
// warm by the time real audio flows. Without this, the sink opens lazily
// on the first Write and the cold-start cost (jack_client_open + port
// registration + SRC warmup) lands while the RT thread is already
// draining — producing the first-utterance underruns the owner observed
// on real hardware.
//
// The arbiter owns the single handle; a subsequent Enqueue whose triple
// resolves to (module, fmt) reuses the prewarmed handle with no second
// Open. Calling PrewarmSink again (or when the handle is already open) is
// a no-op beyond the first open.
//
// Returns a wrapped error if the module is unknown or the backend Open
// fails. Returns ErrShutdown if the dispatcher is already shutting down.
// Safe for concurrent use; concurrent prewarm + Enqueue for the same
// module are serialised by the arbiter's control goroutine.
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
	select {
	case <-d.shutdownCh:
		return ErrShutdown
	default:
	}
	a, err := d.outputOwner(module)
	if err != nil {
		return err
	}
	return a.Prewarm(ctx, module, pcm)
}

func (d *Dispatcher) arbiter(module string) (*outputArbiter, error) {
	d.arbitersMu.Lock()
	defer d.arbitersMu.Unlock()
	a, ok := d.arbiters[module]
	if !ok {
		return nil, fmt.Errorf("dispatch: unknown output module %q", module)
	}
	return a, nil
}

// outputOwner returns the process-wide output owner (endpoint runtime or
// legacy arbiter) for module. Callers must not hold arbiter locks across the
// call.
func (d *Dispatcher) outputOwner(module string) (OutputArbiter, error) {
	d.arbitersMu.Lock()
	if e, ok := d.endpoints[module]; ok {
		d.arbitersMu.Unlock()
		return e, nil
	}
	if a, ok := d.arbiters[module]; ok {
		d.arbitersMu.Unlock()
		return a, nil
	}
	d.arbitersMu.Unlock()
	return nil, fmt.Errorf("dispatch: unknown output module %q", module)
}

// endpointRuntimeFor returns the endpoint controller for module (tests).
func (d *Dispatcher) endpointRuntimeFor(module string) (*endpointRuntime, bool) {
	d.arbitersMu.Lock()
	defer d.arbitersMu.Unlock()
	e, ok := d.endpoints[module]
	return e, ok
}

func (d *Dispatcher) allArbiters() []*outputArbiter {
	d.arbitersMu.Lock()
	defer d.arbitersMu.Unlock()
	out := make([]*outputArbiter, 0, len(d.arbiters))
	for _, a := range d.arbiters {
		out = append(out, a)
	}
	return out
}

// Enqueue submits one Request for routing. Returns ErrShutdown if the
// dispatcher is shutting down, ErrQueueFull if the target triple's bounded
// pending queue is saturated, or ctx.Err() if ctx is already done.
//
// The optional onAdmitted callback runs under the per-triple admission lock
// after the request is in its priority lane and before the worker is woken.
// The session uses it to queue the 225 OK MESSAGE QUEUED reply, guaranteeing
// that no 701/702/703/5xx event for the message can precede it. The callback
// MUST be non-blocking and MUST NOT call back into the dispatcher; panics are
// recovered.
func (d *Dispatcher) Enqueue(ctx context.Context, req Request, onAdmitted ...func()) error {
	if ctx == nil {
		return errors.New("dispatch: Enqueue: nil ctx")
	}
	if req.Engine == "" {
		return errors.New("dispatch: Enqueue: empty Engine")
	}
	if req.Events == nil {
		return errors.New("dispatch: Enqueue: nil EventSink")
	}
	if req.OutputMod != "" && req.OutputMod != AutoOutputModule {
		if _, ok := d.sinks[req.OutputMod]; !ok {
			return fmt.Errorf("dispatch: Enqueue: unknown output module %q", req.OutputMod)
		}
	}
	if req.OutputMod == AutoOutputModule && len(d.autoCandidates) == 0 {
		return errors.New("dispatch: Enqueue: output module \"auto\" has no loaded candidate sinks")
	}

	select {
	case <-d.shutdownCh:
		return ErrShutdown
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	var admitted func()
	if len(onAdmitted) > 0 {
		admitted = onAdmitted[0]
	}
	req.enqueuedAt = d.nowFunc()
	key := Triple{ClientID: req.ClientID, Engine: req.Engine, Voice: req.Voice}
	for {
		w := d.getOrSpawn(key)
		if w == nil {
			return ErrShutdown
		}
		d.mu.RLock()
		if !w.alive {
			d.mu.RUnlock()
			continue
		}
		w.stateMu.Lock()
		if !w.alive {
			w.stateMu.Unlock()
			d.mu.RUnlock()
			continue
		}
		preempted, err := w.admitLocked(req, req.enqueuedAt, admitted)
		w.stateMu.Unlock()
		if err != nil {
			d.mu.RUnlock()
			d.metrics.QueueRejected()
			return err
		}
		// Emit one terminal 703 for every evicted pending victim (and for the
		// incoming notification itself on the immediate-cancel path) before
		// waking the worker. Per-message ordering (225 before any event for
		// the same id) holds because admission already queued 225 for the new
		// request; note the worker, if already active, does not need the wake
		// and may pop the new request and emit its 701 before these 703s, so
		// cross-message 703-before-701 ordering is NOT guaranteed
		// (conformance contract G8 accepts either order). signalWake only
		// wakes an idle worker.
		for _, p := range preempted {
			safeOnCancel(p.Events, p.MessageID, w.log)
		}
		w.signalWake()
		d.mu.RUnlock()
		return nil
	}
}

func (d *Dispatcher) nowFunc() time.Time {
	if d.clock != nil {
		return d.clock()
	}
	return time.Now()
}

func (d *Dispatcher) agingStepOrZero() time.Duration {
	if d.agingStep > 0 {
		return d.agingStep
	}
	return defaultAgingStep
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

// PauseClient sets the level-triggered pause gate for clientID, waking every
// waiting worker for that client (ADR-0008 §2.2). It creates the client's pause
// entry if absent, is idempotent, and never blocks on an engine, sink or
// worker. When the dispatcher is shutting down it is a no-op.
func (d *Dispatcher) PauseClient(clientID types.ClientID) {
	select {
	case <-d.shutdownCh:
		return
	default:
	}
	d.setPause(d.pauseFor(clientID), true)
}

// setPause applies a pause-gate state and records the metric only on an actual
// transition. Nil-safe on both the gate and the metrics registry.
func (d *Dispatcher) setPause(p *clientPause, paused bool) {
	if p == nil {
		return
	}
	if p.set(paused) {
		d.metrics.PauseTransition(paused)
	}
}

// ResumeClient clears the level-triggered pause gate for clientID and wakes
// waiting workers. It is idempotent; resuming an unpaused client is a no-op.
func (d *Dispatcher) ResumeClient(clientID types.ClientID) {
	select {
	case <-d.shutdownCh:
		return
	default:
	}
	d.setPause(d.pauseFor(clientID), false)
}

// pauseFor returns the per-client pause gate, creating it lazily for the
// explicit control-plane verbs (PauseClient / ResumeClient). Worker-side
// observation must use pauseState so a retiring worker can never recreate an
// entry after CancelClient removed it.
func (d *Dispatcher) pauseFor(clientID types.ClientID) *clientPause {
	d.pauseMu.Lock()
	defer d.pauseMu.Unlock()
	p, ok := d.pauses[clientID]
	if !ok {
		p = newClientPause()
		d.pauses[clientID] = p
		// Wake workers waiting on the absence of this client's gate.
		close(d.pauseWatch)
		d.pauseWatch = make(chan struct{})
	}
	return p
}

// pauseState returns the client's current pause flag and the transition channel
// to wait on. It never creates an entry: a missing entry is unpaused, and the
// returned channel is closed when a gate for this client appears, so a
// retiring worker cannot leak a d.pauses entry after CancelClient/Shutdown.
func (d *Dispatcher) pauseState(clientID types.ClientID) (bool, <-chan struct{}) {
	d.pauseMu.Lock()
	p := d.pauses[clientID]
	if p != nil {
		paused, ch := p.state()
		d.pauseMu.Unlock()
		return paused, ch
	}
	ch := d.pauseWatch
	d.pauseMu.Unlock()
	return false, ch
}

// clearPause clears (but does not delete) a client's pause gate so surviving
// workers observe the unpaused level. Used by STOP, which keeps workers and
// queued requests alive.
func (d *Dispatcher) clearPause(clientID types.ClientID) {
	d.pauseMu.Lock()
	p := d.pauses[clientID]
	d.pauseMu.Unlock()
	if p != nil {
		d.setPause(p, false)
	}
}

func (d *Dispatcher) clearAllPauses() {
	d.pauseMu.Lock()
	list := make([]*clientPause, 0, len(d.pauses))
	for _, p := range d.pauses {
		list = append(list, p)
	}
	d.pauseMu.Unlock()
	for _, p := range list {
		d.setPause(p, false)
	}
}

// removePause deletes a client's pause entry (after its workers were retired)
// and wakes any lingering waiter on the old entry. A later request creates a
// fresh unpaused entry.
func (d *Dispatcher) removePause(clientID types.ClientID) {
	d.pauseMu.Lock()
	p := d.pauses[clientID]
	if p != nil {
		delete(d.pauses, clientID)
	}
	d.pauseMu.Unlock()
	if p != nil {
		d.setPause(p, false)
	}
}

func (d *Dispatcher) removeAllPauses() {
	d.pauseMu.Lock()
	list := make([]*clientPause, 0, len(d.pauses))
	for id, p := range d.pauses {
		list = append(list, p)
		delete(d.pauses, id)
	}
	d.pauseMu.Unlock()
	for _, p := range list {
		d.setPause(p, false)
	}
}

// StopClient cancels only the currently active request of every triple worker
// owned by clientID. Pending requests and the worker goroutines stay alive, so
// the next queued message proceeds normally: upstream SSIP STOP semantics
// (parse.c speaking_stop). Non-blocking; each cancelled active request emits
// its normal terminal 703 CANCELED event from the worker.
//
// ADR-0008 §2.7: active contexts are cancelled FIRST, then the client's pause
// gate is cleared, so a paused worker wakes to observe cancellation and emits
// 703 (never 705/audio); queued requests survive and run once unpaused.
func (d *Dispatcher) StopClient(clientID types.ClientID) {
	d.stopMatching(func(k Triple) bool { return k.ClientID == clientID })
	d.clearPause(clientID)
}

// StopAll cancels the currently active request of every triple worker across
// all clients, leaving queues and workers intact (STOP ALL). It clears every
// client's pause gate after cancelling active requests.
func (d *Dispatcher) StopAll() {
	d.stopMatching(func(Triple) bool { return true })
	d.clearAllPauses()
}

func (d *Dispatcher) stopMatching(match func(Triple) bool) {
	d.mu.RLock()
	matching := make([]*tripleWorker, 0)
	for k, w := range d.workers {
		if match(k) {
			matching = append(matching, w)
		}
	}
	d.mu.RUnlock()
	for _, w := range matching {
		w.stopActive()
	}
}

// CancelClient signals every triple worker owned by clientID to retire:
// pending lanes are drained as CANCELLED (one 703 each), the active request's
// ctx is cancelled, and the worker leaves the workers map so a subsequent
// SPEAK spawns a fresh worker. Non-blocking for sessions (EventSink callbacks
// must not block).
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
		w.retire()
	}
	// Cancel clears the client's pause state and worker; a subsequent SPEAK
	// creates a fresh unpaused worker and gate (ADR-0008 §2.1/§2.7).
	d.removePause(clientID)
}

// CancelAll retires every triple worker across all clients (STOP/CANCEL ALL).
func (d *Dispatcher) CancelAll() {
	d.mu.RLock()
	all := make([]*tripleWorker, 0, len(d.workers))
	for _, w := range d.workers {
		all = append(all, w)
	}
	d.mu.RUnlock()
	for _, w := range all {
		w.retire()
	}
	d.removeAllPauses()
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

// Drain is the graceful dispatcher phase (P1): it closes the acceptance gate
// (Enqueue returns ErrShutdown), cancels queued pending requests with 703
// CANCELED, then waits for in-flight active requests to finish until ctx
// expires; on expiry it cancels the remaining active requests and returns the
// ctx error. It does not close sink handles (call CloseSinks) and does not
// wait for worker goroutines to unwind (call Shutdown afterwards).
func (d *Dispatcher) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.closeAdmission()
	cancelQueuedAndStop := func(stopActive bool) {
		d.mu.RLock()
		workers := make([]*tripleWorker, 0, len(d.workers))
		for _, w := range d.workers {
			workers = append(workers, w)
		}
		d.mu.RUnlock()
		for _, w := range workers {
			w.cancelQueued()
			if stopActive {
				w.stopActive()
			}
		}
	}
	if ctx.Err() != nil {
		cancelQueuedAndStop(true)
		return ctx.Err()
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		cancelQueuedAndStop(false)
		d.mu.RLock()
		active := 0
		for _, w := range d.workers {
			if !w.activeDone() {
				active++
			}
		}
		d.mu.RUnlock()
		if active == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			cancelQueuedAndStop(true)
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Shutdown closes the acceptance gate, signals every triple worker to drain,
// and waits for every worker to exit (or ctx to fire). It does NOT close the
// output arbiters/sink handles: main sequences CloseSinks after the engine
// supervisor stops (SPEC §3 order). Idempotent; subsequent Enqueue calls return
// ErrShutdown.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.shutdownOnce.Do(func() {
		d.closeAdmission()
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
		// rootCtx.Done() (notably sink Open calls and lease waits)
		// unblocks promptly.
		d.rootCancel()
		// Drop pause gates so no state outlives the dispatcher.
		d.removeAllPauses()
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
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CloseSinks closes every per-module output arbiter and its device handle,
// bounded by ctx. It is idempotent and may be called even if Shutdown timed
// out (workers may still be unwinding; arbiters refuse new leases). Must be
// called after workers and engine shutdown to honour the SPEC §3 ordering.
func (d *Dispatcher) CloseSinks(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	closeCtx, cancel := context.WithTimeout(ctx, shutdownCloseBudget)
	defer cancel()
	if err := d.closeArbiters(closeCtx); err != nil {
		d.logger.Error("dispatch: sink close", "err", err)
		return err
	}
	return nil
}

func (d *Dispatcher) closeAdmission() {
	d.admissionOnce.Do(func() { close(d.shutdownCh) })
}

// shutdownCloseBudget caps the sink-close phase of CloseSinks when the caller
// passes a context without a shorter deadline.
const shutdownCloseBudget = 5 * time.Second

// closeArbiters stops every per-module output arbiter concurrently and closes
// its handle within the shared ctx deadline.
func (d *Dispatcher) closeArbiters(ctx context.Context) error {
	type owner struct {
		name string
		arb  OutputArbiter
	}
	d.arbitersMu.Lock()
	owners := make([]owner, 0, len(d.arbiters)+len(d.endpoints))
	for name, a := range d.arbiters {
		owners = append(owners, owner{name: name, arb: a})
	}
	for name, e := range d.endpoints {
		owners = append(owners, owner{name: name, arb: e})
	}
	d.arbitersMu.Unlock()
	if len(owners) == 0 {
		return nil
	}
	errs := make([]error, len(owners))
	var wg sync.WaitGroup
	for i, o := range owners {
		wg.Add(1)
		go func(i int, o owner) {
			defer wg.Done()
			if err := o.arb.Close(ctx); err != nil {
				errs[i] = fmt.Errorf("dispatch: close sink %q: %w", o.name, err)
			}
		}(i, o)
	}
	wg.Wait()
	var all []error
	for _, err := range errs {
		if err != nil {
			all = append(all, err)
		}
	}
	return errors.Join(all...)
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

// ActiveRequestsPublic returns the live count of triple workers whose
// current request has been popped from the pending lanes into the active
// slot. Diagnostic exposure used by tests to distinguish active requests
// from queued ones (STOP cancels only active requests).
func (d *Dispatcher) ActiveRequestsPublic() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	n := 0
	for _, w := range d.workers {
		w.stateMu.Lock()
		if w.active != nil {
			n++
		}
		w.stateMu.Unlock()
	}
	return n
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
		g = &engineGate{sem: make(chan struct{}, 1)}
		g.sem <- struct{}{} // initially free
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

	// Step 3: barrier — wait for previous owner to actually unwind, but let
	// MY OWN request cancellation abort the wait promptly. A cancelled waiter
	// must emit terminal 703 without waiting for the healthy gate holder
	// (and without disturbing that holder). Returning a no-op release lets
	// the caller's deferred release run safely; the caller observes
	// myCtx/reqCtx done immediately after and cancels the request.
	select {
	case <-g.sem:
	case <-myCtx.Done():
		if orderingOn() {
			traceOrdering(d.logger, "gate.wait_abandoned", 0, engine)
		}
		return func() {}
	}
	if orderingOn() {
		traceOrdering(d.logger, "gate.mu_acquired", 0, engine)
	}

	// Step 4: publish our ctx + cancel.
	g.active.Store(&gateOwner{ctx: myCtx, cancel: myCancel})

	return func() {
		g.active.Store(nil)
		g.sem <- struct{}{}
		if orderingOn() {
			traceOrdering(d.logger, "gate.released", 0, engine)
		}
	}
}

func cfgEndpointKind(kinds map[string]string, id string) (string, bool) {
	if kinds == nil {
		return "", false
	}
	k, ok := kinds[id]
	return k, ok
}

func outputBackendKind(id string, cfg apisink.Config) string {
	if cfg.Name != "" {
		return cfg.Name
	}
	return id
}
