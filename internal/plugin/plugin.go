package enginehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	plugin "github.com/hashicorp/go-plugin"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"voicego/internal/safego"
	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// Crash-cause sentinels classify why an engine crashed (bounded metric label
// reason ∈ exit, health, wedge, spawn).
var (
	errCrashExit   = errors.New("engine process exited")
	errCrashHealth = errors.New("engine health check failed")
	errCrashWedge  = errors.New("dispatcher wedge")
	errCrashSpawn  = errors.New("engine respawn failed")
)

func crashReasonOf(err error) string {
	switch {
	case errors.Is(err, errCrashExit):
		return "exit"
	case errors.Is(err, errCrashHealth):
		return "health"
	case errors.Is(err, errCrashWedge):
		return "wedge"
	case errors.Is(err, errCrashSpawn):
		return "spawn"
	default:
		return "health"
	}
}

// spawnFence marks one spawn/respawn attempt as abandoned once the manager has
// given up on it (handshake timeout, crash kill, or shutdown teardown). A late
// onProcessStarted callback that observes an abandoned fence SIGKILLs the
// child's process group immediately instead of publishing it as a live engine.
type spawnFence struct {
	abandoned atomic.Bool
}

func (f *spawnFence) abandon() {
	if f != nil {
		f.abandoned.Store(true)
	}
}

func (f *spawnFence) isAbandoned() bool {
	return f != nil && f.abandoned.Load()
}

// shutdownState publishes Supervisor.Shutdown's deadline to managers so each
// teardown derives its per-step budget from the caller's ctx.
type shutdownState struct {
	mu          sync.Mutex
	deadline    time.Time
	hasDeadline bool
	stopping    bool
}

// markStopping fences new child starts at Shutdown entry: any onStarted
// callback that runs afterwards immediately kills the child's process group.
func (s *shutdownState) markStopping() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
}

func (s *shutdownState) isStopping() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

func (s *shutdownState) setDeadline(d time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.deadline = d
	s.hasDeadline = true
	s.mu.Unlock()
}

func (s *shutdownState) getDeadline() (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deadline, s.hasDeadline
}

// enginePlugin is the per-engine lifecycle handle and state machine (SPEC_V2
// §3). One exists per discovered+enabled engine for the life of the supervisor.
//
// CONCURRENCY MODEL (the load-bearing design, no naked goroutines):
//
//	A single per-plugin MANAGER goroutine (run by manage()) owns ALL state
//	transitions and the go-plugin client. External callers (EnsureReady,
//	KickSpawn, the supervisor's Shutdown) NEVER mutate state directly — they
//	send a request on a channel and the manager serialises it. State + catalog
//	+ the live *Client are also published under mu so the SSIP-side catalog
//	reads and EnsureReady's fast-path can read them without going through the
//	manager (read-only snapshots; the manager is the only writer). This gives a
//	single-writer model that -race verifies cleanly.
//
//	Goroutines owned per plugin (inventory):
//	  1. manager   — the state machine loop. Owner: enginePlugin. Stop: ctx
//	                 cancel (supervisor shutdown) → drains, kills, returns.
//	                 Observed via the supervisor WaitGroup.
//	  2. health    — ping watcher, alive only while READY/BUSY. Owner: manager
//	                 (started after a successful spawn, stopped before any
//	                 restart/shutdown via healthStop). Reports crashes back to
//	                 the manager on its per-generation healthCrash channel.
//	                 Observed via healthDone.
type enginePlugin struct {
	disc Discovered
	load Load
	cfg  Config
	log  *slog.Logger

	// strict is true when [[engines.engine]].validate = "strict" (ADR-0007
	// §2.7). It changes only diagnostics/log severity here (Boot itself turns an
	// eager strict failure into a fatal error; a lazy strict failure logs ERROR
	// and leaves the daemon running).
	strict bool
	// sdkWarned avoids repeating the invalid-sdk_version warning on respawn.
	sdkWarned bool

	// configPath is the [engines.<name>].config value handed to the plugin via
	// VOICEGO_PLUGIN_CONFIG (SPEC_V2 §4.6). The supervisor never opens it.
	configPath string

	// launcher / runtimePluginDir are shared supervisor resources.
	launcher         *procLauncher
	runtimePluginDir string
	socketDirs       *socketDirTracker
	shutdownInfo     *shutdownState

	// pid is the live child PID (0 when not running), published so Shutdown
	// can synchronously SIGKILL any surviving group on timeout (I-P1).
	// procMu serializes pid publication in onProcessStarted against the
	// abandoned-fence kill path so a late start can neither be overwritten by
	// a stale clear nor published without a corresponding kill.
	pid    atomic.Int64
	procMu sync.Mutex
	// afterStartCheckHook, when non-nil, runs while procMu is held after
	// onProcessStarted has read the fence/shutdown state and before it
	// publishes pid. Test-only hook for deterministic interleaving tests.
	afterStartCheckHook func()
	// killAbandoned records that a bounded Kill wait timed out and the process
	// group SIGKILL was issued; the runtime plugin-dir is left for the next
	// startup reap (§1.6).
	killAbandoned atomic.Bool

	// --- manager-owned (mutated ONLY by the manager goroutine) ---
	gpClient     *plugin.Client // live go-plugin client; nil when not spawned
	gpFence      *spawnFence    // fence for the spawn attempt owning gpClient
	client       *Client        // ergonomic wrapper over the dispensed gRPC client
	attempts     int            // restart attempts since the last stable READY window
	stableTimer  *time.Timer    // resets attempts after StableResetAfter READY
	killInFlight bool           // a kill goroutine was abandoned (leave runtime dir)

	// health watcher control (manager-owned):
	healthStop   chan struct{}      // closed by the manager to stop the health watcher
	healthDone   chan struct{}      // closed by the health watcher when it returns
	healthCancel context.CancelFunc // cancels an in-flight health Ping
	// healthCrash is owned by the current health-watcher generation. Each
	// startHealthWatcher allocates a fresh channel and old (possibly
	// abandoned) watchers keep only their own captured channel, so a late
	// crash from a previous generation can never reach the manager after a
	// respawn (P2-4). Manager-owned; nil when no watcher is active.
	healthCrash chan error
	// crashCh carries non-watcher crash sources (dispatcher wedge,
	// manager-panic protect path) and is stable for the plugin lifetime.
	crashCh chan error

	// --- request channels into the manager ---
	spawnReq  chan spawnRequest // EnsureReady / KickSpawn → manager
	managerWG *sync.WaitGroup   // supervisor's WaitGroup; manager calls Done

	// --- published snapshot (single-writer: manager; many readers) ---
	mu       sync.RWMutex
	state    State
	catalog  *Catalog       // last-known catalog; survives DEAD (§7.6)
	lastErr  error          // last spawn/crash error for logs + EnsureReady
	readyGen uint64         // bumped each time we reach READY (waiter wakeups)
	waiters  []parkedWaiter // EnsureReady waiters parked until READY/DEAD/EXCLUDED

	panicStreak int // consecutive panicking manager steps (manager goroutine only)
}

// parkedWaiter is one EnsureReady caller parked until READY/DEAD/EXCLUDED.
type parkedWaiter struct {
	ctx  context.Context
	resp chan waitRes
}

// spawnRequest asks the manager to ensure the plugin is spawning/spawned. block
// distinguishes EnsureReady (block, waiter parked) from KickSpawn (fire and
// forget). For a blocking request the manager parks resp until terminal.
type spawnRequest struct {
	block bool
	ctx   context.Context
	resp  chan waitRes
}

// waitRes is delivered to a parked EnsureReady caller when the plugin reaches a
// terminal-for-this-call state.
type waitRes struct {
	client *Client
	err    error
}

func newEnginePlugin(d Discovered, load Load, configPath string, cfg Config, wg *sync.WaitGroup) *enginePlugin {
	return &enginePlugin{
		disc:       d,
		load:       load,
		cfg:        cfg,
		log:        cfg.Logger.With("engine", d.Name),
		configPath: configPath,
		// Buffered cap 1: KickSpawn sends non-blockingly and coalesces when a
		// request is already queued, so the SSIP session loop never blocks on a
		// manager busy spawning or waiting out restart backoff.
		spawnReq:  make(chan spawnRequest, 1),
		managerWG: wg,
		state:     StateRegistered,
		crashCh:   make(chan error, 1),
	}
}

// getState reads the published state (any goroutine).
func (p *enginePlugin) getState() State {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.state
}

// getCatalog reads the published catalog snapshot (SSIP catalog verbs, §7.6).
// Returns nil for a never-spawned lazy engine (§7.7).
func (p *enginePlugin) getCatalog() *Catalog {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.catalog
}

// stateLabel is the lowercase label used by the voicegod_engine_state gauge.
func stateLabel(s State) string {
	switch s {
	case StateRegistered:
		return "registered"
	case StateDiscovered:
		return "discovered"
	case StateHandshaking:
		return "handshaking"
	case StateReady:
		return "ready"
	case StateBusy:
		return "busy"
	case StateCrashed:
		return "crashed"
	case StateRestarting:
		return "restarting"
	case StateDead:
		return "dead"
	case StateExcluded:
		return "excluded"
	default:
		return "unknown"
	}
}

// setState publishes a new state (manager only). It wakes parked waiters when
// the state is terminal-for-EnsureReady (READY / DEAD / EXCLUDED) and updates
// the engine state/dead metrics.
func (p *enginePlugin) setState(s State, err error) {
	p.mu.Lock()
	prev := p.state
	p.state = s
	if err != nil {
		p.lastErr = err
	}
	var wake []parkedWaiter
	switch s {
	case StateReady:
		p.readyGen++
		wake = p.waiters
		p.waiters = nil
	case StateDead, StateExcluded:
		wake = p.waiters
		p.waiters = nil
	}
	client := p.client
	le := p.lastErr
	p.mu.Unlock()

	p.cfg.Metrics.EngineState(p.disc.Name, stateLabel(s))
	p.cfg.Metrics.EngineDead(p.disc.Name, s == StateDead)
	if prev != s {
		attrs := []any{"from", prev.String(), "to", s.String()}
		if err != nil {
			attrs = append(attrs, "cause", err.Error())
		}
		switch s {
		case StateReady, StateCrashed, StateRestarting, StateDead, StateExcluded:
			p.log.Info("state transition", attrs...)
		default:
			p.log.Debug("state transition", attrs...)
		}
	}
	for _, w := range wake {
		if w.ctx != nil && w.ctx.Err() != nil {
			continue // caller already gave up; its channel is buffered so a send would be safe but useless
		}
		select {
		case w.resp <- p.resultFor(s, client, le):
		default:
		}
	}
}

// resultFor builds the waitRes for a terminal state.
func (p *enginePlugin) resultFor(s State, client *Client, lastErr error) waitRes {
	switch s {
	case StateReady:
		return waitRes{client: client}
	case StateDead:
		return waitRes{err: fmt.Errorf("%w: %v", ErrEngineDead, lastErr)}
	case StateExcluded:
		return waitRes{err: fmt.Errorf("%w: %v", ErrEngineExcluded, lastErr)}
	default:
		return waitRes{err: fmt.Errorf("engine %q not ready (state %s)", p.disc.Name, s)}
	}
}

// manage is the per-plugin manager goroutine (goroutine #1 in the inventory).
// It owns every state transition and the go-plugin client. It returns (and
// calls managerWG.Done) only when ctx is cancelled — i.e. supervisor shutdown.
func (p *enginePlugin) manage(ctx context.Context) {
	defer p.managerWG.Done()
	defer p.teardownOnExit()

	for {
		p.pruneWaiters()
		var stableC <-chan time.Time
		if p.stableTimer != nil {
			stableC = p.stableTimer.C
		}
		select {
		case <-ctx.Done():
			return
		case req := <-p.spawnReq:
			p.protect("handleSpawnRequest", func() { p.handleSpawnRequest(ctx, req) })
		case err := <-p.crashCh:
			if p.getState() == StateDead {
				continue // DEAD is terminal; ignore a late crash report
			}
			p.protect("handleCrash", func() { p.handleCrash(ctx, err) })
		case err := <-p.healthCrash:
			if p.getState() == StateDead {
				continue // DEAD is terminal; ignore a late crash report
			}
			p.protect("handleCrash", func() { p.handleCrash(ctx, err) })
		case <-stableC:
			p.stableTimer = nil
			if p.getState() == StateReady {
				p.attempts = 0
				p.log.Info("engine stable; restart attempt budget reset",
					"stable_after_ms", p.cfg.StableResetAfter.Milliseconds(),
					"attempt", 0, "max_attempts", len(p.cfg.Backoff))
			}
		}
	}
}

// pruneWaiters drops parked EnsureReady waiters whose caller context is done
// so a long handshake/backoff cannot accumulate cancelled waiters (F-08).
func (p *enginePlugin) pruneWaiters() {
	p.mu.Lock()
	if len(p.waiters) == 0 {
		p.mu.Unlock()
		return
	}
	kept := p.waiters[:0]
	for _, w := range p.waiters {
		if w.ctx != nil && w.ctx.Err() != nil {
			continue
		}
		kept = append(kept, w)
	}
	for i := len(kept); i < len(p.waiters); i++ {
		p.waiters[i] = parkedWaiter{}
	}
	p.waiters = kept
	p.mu.Unlock()
}

// maxManagerPanics bounds consecutive panicking manager steps. A panic that
// repeats deterministically (before the crash budget is charged, for example in
// Kill) would otherwise re-enter the crash path forever.
const maxManagerPanics = 3

// protect runs one manager step and contains a panic to this engine. The
// panic is logged with its stack and then fed into the normal crash path
// (CRASHED -> RESTARTING -> ... -> DEAD after the backoff budget), so parked
// EnsureReady waiters are eventually answered and no other engine, session or
// the process is affected. After maxManagerPanics consecutive panics the
// engine is declared DEAD directly.
func (p *enginePlugin) protect(step string, fn func()) {
	panicked := false
	func() {
		defer safego.Recover(p.log, "plugin.manager."+step, func(v any) {
			panicked = true
			p.panicStreak++
			err := fmt.Errorf("manager panic in %s: %v", step, v)
			if p.panicStreak >= maxManagerPanics {
				p.log.Error("engine manager keeps panicking; marking dead", "panics", p.panicStreak)
				p.markDead(err)
				return
			}
			select {
			case p.crashCh <- err:
			default:
			}
		})
		fn()
	}()
	if !panicked {
		p.panicStreak = 0
	}
}

// markDead makes DEAD terminal: the state is published first (waking waiters),
// then the health watcher is stopped and the plugin process killed, so neither
// leaks and a late crash report cannot restart the engine. Manager goroutine
// only; the caller's recover covers a panic in Kill.
func (p *enginePlugin) markDead(cause error) {
	p.stopStableTimer()
	p.setState(StateDead, cause)
	p.stopHealthWatcher()
	if p.gpClient != nil {
		p.killClientBounded(p.gpClient, p.gpFence)
	}
	p.mu.Lock()
	p.client = nil
	p.mu.Unlock()
}

// handleSpawnRequest processes an EnsureReady/KickSpawn request. If the plugin
// is already READY it answers immediately (coalescing); if terminal
// (DEAD/EXCLUDED) it answers the terminal error; otherwise it parks any
// blocking waiter and (if not already spawning) launches the spawn inline.
func (p *enginePlugin) handleSpawnRequest(ctx context.Context, req spawnRequest) {
	switch p.getState() {
	case StateReady, StateBusy:
		if req.block {
			p.mu.RLock()
			c := p.client
			p.mu.RUnlock()
			sendWait(req.resp, waitRes{client: c})
		}
		return
	case StateDead:
		if req.block {
			sendWait(req.resp, p.resultFor(StateDead, nil, p.snapErr()))
		}
		return
	case StateExcluded:
		if req.block {
			sendWait(req.resp, p.resultFor(StateExcluded, nil, p.snapErr()))
		}
		return
	}

	// Park a blocking waiter so the spawn result wakes it (coalescing of
	// concurrent first SPEAKs onto a single spawn, §3.1).
	if req.block {
		p.mu.Lock()
		p.waiters = append(p.waiters, parkedWaiter{ctx: req.ctx, resp: req.resp})
		p.mu.Unlock()
	}

	// Only kick a spawn if we are at rest (REGISTERED). HANDSHAKING/RESTARTING
	// already have a spawn in flight; the waiter is now parked and will be woken
	// by that in-flight attempt.
	if p.getState() == StateRegistered {
		p.attempts = 0
		p.spawn(ctx)
	}
}

func sendWait(ch chan waitRes, r waitRes) {
	if ch == nil {
		return
	}
	select {
	case ch <- r:
	default:
	}
}

func (p *enginePlugin) snapErr() error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lastErr
}

// spawn runs the DISCOVERED → HANDSHAKING → READY sequence (SPEC_V2 §3 init
// handshake, §3.1). Manager-only. On success the plugin is READY with a cached
// catalog and a running health watcher; on failure it goes EXCLUDED (handshake/
// version/validate rejection) — the manager's restart logic only fires on a
// post-READY crash, per the state machine (a never-READY spawn failure at boot/
// first-use is EXCLUDED, not a crash-loop, §3/§3.1/§7.7).
func (p *enginePlugin) spawn(ctx context.Context) {
	p.setState(StateDiscovered, nil)
	p.setState(StateHandshaking, nil)

	p.pid.Store(0)
	fence := &spawnFence{}
	onStarted := func(pid int) { p.onProcessStarted(fence, pid) }
	plan := p.cfg.clientConfigFor(p.disc, p.configPath, p.cfg.Logger, p.launcher, p.runtimePluginDir, onStarted, p.socketDirs.add)
	gpClient := plugin.NewClient(plan.cfg)

	if err := p.dispenseAndCatalog(ctx, gpClient); err != nil {
		p.killClientBounded(gpClient, fence)
		if p.strict {
			p.log.Error("engine spawn failed under validate=strict; excluding",
				"phase", spawnPhase(err), "err", err)
		} else {
			p.log.Warn("engine spawn failed; excluding", "phase", spawnPhase(err), "err", err)
		}
		p.setState(StateExcluded, err)
		return
	}

	p.gpClient = gpClient
	p.gpFence = fence
	p.attempts = 0 // successful initial handshake resets the restart counter
	p.stopStableTimer()
	p.startHealthWatcher()
	p.setState(StateReady, nil)
	p.log.Info("engine ready", "voices", catalogVoiceCount(p.catalog),
		"attempt", p.attempts, "max_attempts", len(p.cfg.Backoff))
}

// dispenseAndCatalog dials the plugin, runs GetInfo + version negotiation +
// ListLanguages + ListVoices + Validate, and caches the catalog snapshot
// (SPEC_V2 §3 steps 2-4, §7.1). On any failure it returns a *SpawnError and
// leaves gpClient for the caller to avoid blocking on.
func (p *enginePlugin) dispenseAndCatalog(ctx context.Context, gpClient *plugin.Client) error {
	hctx, cancel := context.WithTimeout(ctx, p.cfg.HandshakeTimeout)
	defer cancel()

	// go-plugin Start/dispense is blocking; run it on a watcher goroutine so the
	// handshake honours hctx (a wedged plugin start must not hang the manager).
	type dispRes struct {
		raw any
		err error
	}
	resCh := make(chan dispRes, 1)
	// Goroutine: one-shot dispense worker.
	//   owner: dispenseAndCatalog. stop: completes on its own (Client() returns)
	//   or is abandoned when hctx fires; killClientBounded by the caller unblocks
	//   a wedged Start. observed via resCh (buffered, never leaks a blocked send).
	go func() {
		defer safego.Recover(p.log, "plugin.dispense", func(v any) {
			resCh <- dispRes{err: fmt.Errorf("plugin dispense panic: %v", v)}
		})
		rpc, err := gpClient.Client()
		if err != nil {
			resCh <- dispRes{err: err}
			return
		}
		raw, err := rpc.Dispense(enginev1.PluginName)
		resCh <- dispRes{raw: raw, err: err}
	}()

	var raw any
	select {
	case <-hctx.Done():
		return &SpawnError{Engine: p.disc.Name, Phase: "handshake", Err: hctx.Err()}
	case r := <-resCh:
		if r.err != nil {
			return &SpawnError{Engine: p.disc.Name, Phase: "handshake", Err: r.err}
		}
		raw = r.raw
	}

	gc, ok := raw.(enginev1.EngineServiceClient)
	if !ok {
		return &SpawnError{Engine: p.disc.Name, Phase: "handshake",
			Err: fmt.Errorf("dispensed %T, want EngineServiceClient", raw)}
	}
	client := newClient(gc)

	info, err := client.GetInfo(hctx)
	if err != nil {
		return &SpawnError{Engine: p.disc.Name, Phase: "getinfo", Err: err}
	}
	if err := p.negotiateVersion(info); err != nil {
		return &SpawnError{Engine: p.disc.Name, Phase: "version", Err: err}
	}

	langs, err := client.ListLanguages(hctx)
	if err != nil {
		return &SpawnError{Engine: p.disc.Name, Phase: "handshake", Err: fmt.Errorf("ListLanguages: %w", err)}
	}
	voices, err := client.ListVoices(hctx, "")
	if err != nil {
		return &SpawnError{Engine: p.disc.Name, Phase: "handshake", Err: fmt.Errorf("ListVoices: %w", err)}
	}
	val, err := client.Validate(hctx, "", "")
	if err != nil {
		return &SpawnError{Engine: p.disc.Name, Phase: "validate", Err: err}
	}
	if !val.GetValid() {
		return &SpawnError{Engine: p.disc.Name, Phase: "validate",
			Err: fmt.Errorf("Validate reported invalid: %s (missing=%v)", val.GetDetail(), val.GetMissing())}
	}

	// Publish the immutable catalog snapshot (atomic replace from a reader's
	// view, §7.6) and the live client.
	nameSet, langsByName, nameToLang, langSet := buildCatalogIndexes(langs, voices)
	p.mu.Lock()
	p.client = client
	p.catalog = &Catalog{
		Info:               info,
		Languages:          langs,
		Voices:             voices,
		Validation:         val,
		DefaultVoiceByLang: buildDefaultVoiceByLang(voices),
		VoiceNameSet:       nameSet,
		VoiceLangsByName:   langsByName,
		VoiceNameToLang:    nameToLang,
		LanguageSet:        langSet,
	}
	p.mu.Unlock()
	return nil
}

// semverRE matches the semver shape accepted for EngineInfo.sdk_version
// diagnostics (major.minor.patch with optional prerelease/build). Empty is
// valid (raw Route A plugins); non-semver is warned once, never rejected
// (ADR-0007 §2.3).
var semverRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

// negotiateVersion enforces the v1.2 handshake rules (ADR-0007 §2.2, §2.11):
//
//   - EngineInfo.name must equal the binary <name>;
//   - protocol MAJOR must equal the host's (1), except that a raw Route A
//     plugin that omits BOTH version fields (0/0) is accepted as minor 0
//     (degraded, not rejected); a partial/other-zero major (0/N or 2/N) is
//     rejected fail-loud;
//   - protocol MINOR is graceful: effective = min(host_minor, plugin_minor),
//     older minors degrade, newer minors are accepted under the additive rule;
//   - EngineInfo.default_format must be a known PCM encoding (S16LE/F32LE);
//   - sdk_version is diagnostic only; non-semver warns once.
func (p *enginePlugin) negotiateVersion(info *enginev1.EngineInfo) error {
	if got := info.GetName(); got != p.disc.Name {
		return fmt.Errorf("engine name mismatch: binary=%q EngineInfo.name=%q", p.disc.Name, got)
	}
	if _, ok := apitypes.SampleFormatFromProto(info.GetDefaultFormat()); !ok {
		return fmt.Errorf("unsupported EngineInfo.default_format %d (want PCM_S16LE or PCM_F32LE)",
			info.GetDefaultFormat())
	}

	major, minor := info.GetProtocolVersion(), info.GetProtocolMinor()
	rawOmitted := major == 0 && minor == 0
	switch {
	case rawOmitted:
		// Raw Route A plugin omitted both fields: treat as protocol 1.0.
		p.log.Info("engine omitted protocol version fields; treating as protocol 1.0 (minor 0)",
			"host_minor", enginev1.ProtocolMinor, "plugin_minor", 0, "effective_minor", 0)
	case major != enginev1.ProtocolVersion:
		return fmt.Errorf("protocol MAJOR mismatch: host=%d plugin=%d",
			enginev1.ProtocolVersion, major)
	}

	effective := minor
	if effective > enginev1.ProtocolMinor {
		effective = enginev1.ProtocolMinor
	}
	sdkVersion := info.GetSdkVersion()
	if sdkVersion != "" && !semverRE.MatchString(sdkVersion) && !p.sdkWarned {
		p.sdkWarned = true
		p.log.Warn("engine sdk_version is not valid semver (diagnostic only, continuing)",
			"sdk_version", sdkVersion)
	}
	p.log.Info("engine version negotiated",
		"host_major", enginev1.ProtocolVersion,
		"host_minor", enginev1.ProtocolMinor,
		"plugin_major", major,
		"plugin_minor", minor,
		"effective_minor", effective,
		"sdk_version", sdkVersion)
	if minor < enginev1.ProtocolMinor {
		p.log.Info("engine speaks older protocol minor; degrading features above its level",
			"host_minor", enginev1.ProtocolMinor, "plugin_minor", minor, "effective_minor", effective)
	} else if minor > enginev1.ProtocolMinor {
		p.log.Info("engine speaks newer protocol minor; host ignores fields above its own level",
			"host_minor", enginev1.ProtocolMinor, "plugin_minor", minor, "effective_minor", effective)
	}
	return nil
}

// startHealthWatcher launches goroutine #2 (manager-only). It pings the plugin
// on a ticker; a failed ping (process crashed/wedged) sends one crash to the
// manager on a fresh per-generation healthCrash channel. Replacing the channel
// on each start detaches any previous (possibly abandoned) watcher so its late
// crash report can never be delivered to a respawned engine (P2-4). The
// manager stops it (via healthStop) before any restart or shutdown.
func (p *enginePlugin) startHealthWatcher() {
	p.healthStop = make(chan struct{})
	p.healthDone = make(chan struct{})
	pingCtx, pingCancel := context.WithCancel(context.Background())
	p.healthCancel = pingCancel
	gpClient := p.gpClient
	interval := p.cfg.HealthInterval
	if interval <= 0 {
		interval = 1 * time.Second
	}
	pingTimeout := p.cfg.healthPingTimeout()
	stop := p.healthStop
	done := p.healthDone
	crashCh := make(chan error, 1)
	p.healthCrash = crashCh // per-generation channel; old watchers keep theirs
	log := p.log

	go func() {
		defer close(done)
		defer pingCancel()
		defer safego.Recover(log, "plugin.health_watcher", func(v any) {
			select {
			case crashCh <- fmt.Errorf("%w: health watcher panic: %v", errCrashHealth, v):
			case <-stop:
			}
		})
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-pingCtx.Done():
				return
			case <-t.C:
				if gpClient.Exited() {
					select {
					case crashCh <- fmt.Errorf("%w: plugin process exited", errCrashExit):
					case <-stop:
					}
					return
				}
				ctx, cancel := context.WithTimeout(pingCtx, pingTimeout)
				err := pingPlugin(ctx, gpClient)
				cancel()
				if err != nil {
					// A crashing child can make the ping fail just before
					// go-plugin's wait observer marks Exited; give it a brief
					// bounded moment so a real process exit is classified as
					// reason=exit instead of reason=health.
					reason, detail := errCrashHealth, fmt.Sprintf("health ping failed: %v", err)
					// Bounded grace for go-plugin's Wait observer to publish
					// Exited after the process died; generous enough that a
					// real exit is classified as reason=exit even under load.
					exitWait := time.Now().Add(100 * time.Millisecond)
					for !gpClient.Exited() && time.Now().Before(exitWait) {
						select {
						case <-stop:
							return
						case <-pingCtx.Done():
							return
						case <-time.After(2 * time.Millisecond):
						}
					}
					if gpClient.Exited() {
						reason, detail = errCrashExit, "plugin process exited"
					}
					select {
					case crashCh <- fmt.Errorf("%w: %s", reason, detail):
					case <-stop:
					}
					return
				}
			}
		}
	}()
}

// pingPlugin performs one bounded health check of the go-plugin process.
func pingPlugin(ctx context.Context, gpClient *plugin.Client) error {
	proto, err := gpClient.Client()
	if err != nil {
		return err
	}
	if gc, ok := proto.(*plugin.GRPCClient); ok && gc.Conn != nil {
		return healthCheck(ctx, gc.Conn)
	}
	return pingProtocolBounded(ctx, proto)
}

// healthCheck issues go-plugin's gRPC health check on conn, bounded by ctx.
func healthCheck(ctx context.Context, conn *grpc.ClientConn) error {
	_, err := grpc_health_v1.NewHealthClient(conn).Check(ctx,
		&grpc_health_v1.HealthCheckRequest{Service: plugin.GRPCServiceName})
	return err
}

func pingProtocolBounded(ctx context.Context, proto plugin.ClientProtocol) error {
	ch := make(chan error, 1)
	go func() {
		defer safego.Recover(nil, "plugin.ping", func(v any) {
			ch <- fmt.Errorf("plugin ping panic: %v", v)
		})
		ch <- proto.Ping()
	}()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return fmt.Errorf("plugin ping: %w", ctx.Err())
	}
}

// stopHealthWatcher stops goroutine #2 and waits for it to return (manager-only).
// Idempotent. The in-flight Ping is cancelled via healthCancel and the wait is
// bounded: a watcher stuck for any reason cannot deadlock RestartOnWedge or
// shutdown. If it still does not return within the bound the plugin process is
// killed to unblock any in-flight RPC, then we stop waiting.
func (p *enginePlugin) stopHealthWatcher() {
	if p.healthStop == nil {
		return
	}
	close(p.healthStop)
	if p.healthCancel != nil {
		p.healthCancel()
		p.healthCancel = nil
	}
	wait := p.cfg.healthPingTimeout()
	select {
	case <-p.healthDone:
	case <-time.After(wait):
		p.log.Warn("health watcher did not stop within timeout; killing plugin to unblock",
			"timeout", wait)
		if p.gpClient != nil {
			p.killClientBounded(p.gpClient, p.gpFence)
		}
		select {
		case <-p.healthDone:
		case <-time.After(wait):
			p.log.Warn("health watcher still running after plugin kill; abandoning wait",
				"timeout", wait)
		}
	}
	oldCrash := p.healthCrash
	p.healthStop = nil
	p.healthDone = nil
	p.healthCrash = nil
	// Drain any crash the current-generation watcher raced in just before
	// stopping so it does not linger after a clean stop. An abandoned older
	// watcher can only write to its own detached channel, which the manager
	// never selects on again (P2-4).
	if oldCrash != nil {
		select {
		case <-oldCrash:
		default:
		}
	}
}

// startStableTimer arms the STABLE→budget-reset timer after a respawn reaches
// READY (manager-only).
func (p *enginePlugin) startStableTimer() {
	p.stopStableTimer()
	window := p.cfg.StableResetAfter
	if window <= 0 {
		return
	}
	p.stableTimer = time.NewTimer(window)
}

func (p *enginePlugin) stopStableTimer() {
	if p.stableTimer != nil {
		if !p.stableTimer.Stop() {
			select {
			case <-p.stableTimer.C:
			default:
			}
		}
		p.stableTimer = nil
	}
}

// onProcessStarted records a newly started child PID and fences both the
// Shutdown race (markStopping) and abandoned spawn attempts (handshake timeout
// or crash teardown): a child whose attempt fence is abandoned, or that starts
// after shutdown began, is killed immediately as its own process group instead
// of being published as a live engine. This guarantees a cmd.Start that
// completes after the handshake timeout cannot leave an orphan. The check and
// publication are serialized by procMu with killAndClearPID (used by both the
// teardown and timeout killAllProcessGroups paths), so a pid published by a
// start check that raced markStopping is always observed and killed.
func (p *enginePlugin) onProcessStarted(fence *spawnFence, pid int) {
	if pid <= 0 {
		return
	}
	p.procMu.Lock()
	abandoned := fence.isAbandoned()
	stopping := p.shutdownInfo.isStopping()
	if p.afterStartCheckHook != nil {
		p.afterStartCheckHook()
	}
	if !abandoned && !stopping {
		p.pid.Store(int64(pid))
		p.procMu.Unlock()
		return
	}
	p.procMu.Unlock()
	if err := killProcessGroup(pid, 9); err != nil {
		p.log.Debug("late-start process group kill", "pid", pid, "pgid", pid,
			"abandoned", abandoned, "stopping", stopping, "err", err)
	}
	p.cfg.Metrics.EngineKillAbandoned(p.disc.Name)
	p.log.Warn("engine started after spawn abandoned or shutdown began; killed process group",
		"pid", pid, "pgid", pid, "abandoned", abandoned, "stopping", stopping)
}

// killAndClearPID SIGKILLs the currently published engine process group (if
// any) and clears pid atomically with respect to onProcessStarted. Called
// after the owning spawn attempt's fence is abandoned so a late onStarted
// either observes the fence and kills its own child, or publishes its pid
// before this runs and is killed here. Returns the pid addressed (0 if none).
func (p *enginePlugin) killAndClearPID() int {
	pid, _ := p.killAndClearPIDErr()
	return pid
}

// killAndClearPIDErr is killAndClearPID returning the SIGKILL error (if any).
func (p *enginePlugin) killAndClearPIDErr() (int, error) {
	p.procMu.Lock()
	defer p.procMu.Unlock()
	pid := int(p.pid.Load())
	if pid <= 0 {
		return 0, nil
	}
	err := killProcessGroup(pid, 9)
	if err != nil {
		p.log.Debug("process group kill", "pid", pid, "pgid", pid, "err", err)
	}
	p.pid.Store(0)
	return pid, err
}

// handleCrash drives CRASHED → RESTARTING (backoff) → respawn, or → DEAD after
// the budget is exhausted (SPEC_V2 §6). Manager-only.
func (p *enginePlugin) handleCrash(ctx context.Context, cause error) {
	reason := crashReasonOf(cause)
	p.stopStableTimer()
	p.stopHealthWatcher()
	if p.gpClient != nil {
		p.killClientBounded(p.gpClient, p.gpFence)
	}
	p.mu.Lock()
	p.client = nil
	p.mu.Unlock()

	p.cfg.Metrics.EngineCrash(p.disc.Name, reason)
	p.setState(StateCrashed, cause)
	p.log.Warn("engine crashed", "cause", cause, "reason", reason,
		"attempt", p.attempts+1, "max_attempts", len(p.cfg.Backoff))

	if p.attempts >= len(p.cfg.Backoff) {
		// Budget exhausted → DEAD (critical line; removed from live routing set;
		// catalog KEPT, §6, §7.6). Other engines keep serving.
		p.log.Error("engine dead", "state", "dead", "attempts", p.attempts,
			"max_attempts", len(p.cfg.Backoff), "last_err", cause)
		p.setState(StateDead, cause)
		return
	}

	backoff := p.cfg.Backoff[p.attempts]
	p.attempts++
	p.cfg.Metrics.EngineRestartAttempt(p.disc.Name)
	p.cfg.Metrics.ObserveEngineBackoff(backoff)
	p.setState(StateRestarting, cause)
	p.log.Info("engine restarting after backoff",
		"attempt", p.attempts, "max_attempts", len(p.cfg.Backoff),
		"backoff_ms", backoff.Milliseconds(), "restart_in_ms", backoff.Milliseconds())

	// Wait out the backoff WITHOUT blocking the manager from observing ctx
	// cancellation. We do not service new spawnReq during backoff (an engine
	// crash-looping should not be re-kicked); the parked waiters stay parked and
	// are woken by the respawn's READY/DEAD.
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}

	// Respawn. On failure here we treat it as another crash (the restart
	// attempt itself failed) and recurse the backoff via a synthetic crash, so
	// the budget is honoured exactly (5 attempts total).
	if err := p.respawn(ctx); err != nil {
		p.handleCrash(ctx, fmt.Errorf("%w: %v", errCrashSpawn, err))
	}
}

// respawn relaunches the plugin after a crash (RESTARTING → HANDSHAKING →
// READY). A respawn FAILURE counts against the budget; a SUCCESS increments the
// successful-restart metric, arms the stability window and re-caches the
// catalog (§7.6 restart re-fetch). The attempt counter is NOT reset here unless
// StableResetAfter later fires.
func (p *enginePlugin) respawn(ctx context.Context) error {
	p.setState(StateHandshaking, nil)
	p.pid.Store(0)
	fence := &spawnFence{}
	onStarted := func(pid int) { p.onProcessStarted(fence, pid) }
	plan := p.cfg.clientConfigFor(p.disc, p.configPath, p.cfg.Logger, p.launcher, p.runtimePluginDir, onStarted, p.socketDirs.add)
	gpClient := plugin.NewClient(plan.cfg)
	if err := p.dispenseAndCatalog(ctx, gpClient); err != nil {
		p.killClientBounded(gpClient, fence)
		return err
	}
	p.gpClient = gpClient
	p.gpFence = fence
	p.startHealthWatcher()
	p.cfg.Metrics.EngineRestartOK(p.disc.Name)
	p.startStableTimer()
	p.setState(StateReady, nil)
	p.log.Info("engine restarted and ready", "attempt", p.attempts,
		"max_attempts", len(p.cfg.Backoff))
	return nil
}

// teardownOnExit runs on manager return (supervisor shutdown) — the graceful
// drain→Shutdown→exit→kill sequence (SPEC_V2 §3 graceful shutdown). A never-
// spawned engine (no gpClient) is a no-op (§3 step 0: skip REGISTERED).
func (p *enginePlugin) teardownOnExit() {
	p.stopStableTimer()
	p.stopHealthWatcher()
	if p.gpClient == nil {
		// stopHealthWatcher may have killed a wedged plugin and cleared the
		// client; still publish the terminal shutdown state so the engine
		// gauge does not stay READY/HANDSHAKING after supervisor shutdown.
		switch st := p.getState(); st {
		case StateDiscovered, StateHandshaking, StateReady, StateBusy, StateCrashed, StateRestarting:
			p.setState(StateDead, errors.New("shutdown"))
			p.cfg.Metrics.EngineDead(p.disc.Name, false)
		}
		return
	}
	// Step 3: Shutdown RPC so the plugin releases its TTS lib (§3 step 3),
	// bounded by ShutdownRPCTimeout and the supervisor Shutdown deadline.
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	deadline, hasDeadline := p.shutdownInfo.getDeadline()
	skipRPC := false
	rpcTimeout := p.cfg.ShutdownRPCTimeout
	if hasDeadline {
		rem := time.Until(deadline)
		if rem <= 0 {
			skipRPC = true
		} else if rem < rpcTimeout {
			rpcTimeout = rem
		}
	}
	if client != nil && !skipRPC {
		sctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		if err := client.Shutdown(sctx); err != nil && !errors.Is(err, io.EOF) {
			p.log.Debug("Shutdown RPC returned (continuing to Kill)", "err", err)
		}
		cancel()
	}
	// Steps 4-5: bounded Kill + process-group SIGKILL.
	if hasDeadline {
		p.killClientWithDeadline(p.gpClient, p.gpFence, deadline)
	} else {
		p.killClientBounded(p.gpClient, p.gpFence)
	}
	// Shutdown is not a "dead" state for the engine_dead gauge (contract §1.4).
	p.setState(StateDead, errors.New("shutdown"))
	p.cfg.Metrics.EngineDead(p.disc.Name, false)
}

// killClientBounded bounds go-plugin Kill by KillTimeout, logs/records a
// timeout, then best-effort SIGKILLs the child's process group (descendants)
// and clears the client references. The attempt's fence is abandoned before
// the Kill wait so a cmd.Start that was blocked past the handshake timeout and
// completes concurrently either kills its own child in onProcessStarted or has
// its pid captured by killAndClearPID here; the pid is never snapshotted
// before Kill or clobbered after.
func (p *enginePlugin) killClientBounded(gpClient *plugin.Client, fence *spawnFence) {
	if gpClient == nil {
		return
	}
	fence.abandon()
	pid := int(p.pid.Load())
	done := make(chan struct{})
	// Goroutine: one-shot kill watcher.
	//   owner: killClientBounded. stop: Kill returns (always eventually).
	//   observed via done + the bounding select. If it overruns our timeout we
	//   return and let it finish in the background.
	go func() {
		defer close(done)
		defer safego.Recover(p.log, "plugin.kill", nil)
		gpClient.Kill()
	}()
	select {
	case <-done:
	case <-time.After(p.cfg.KillTimeout):
		p.killInFlight = true
		p.killAbandoned.Store(true)
		p.log.Warn("engine kill exceeded timeout; abandoning wait",
			"pid", pid, "pgid", pid, "timeout", p.cfg.KillTimeout)
		p.cfg.Metrics.EngineKillAbandoned(p.disc.Name)
	}
	// Reap any descendants that stayed in the engine process group (ESRCH is
	// success). Only the pid/pgid we started with Setpgid is ever addressed.
	// Residual risk: if the direct child was reaped and its pid recycled by an
	// unrelated process before this call, kill(-pid) could address that group;
	// the contract sequence keeps Setpgid leaders and bounds the window.
	p.killAndClearPID()
	if p.gpClient == gpClient {
		p.gpClient = nil
		p.gpFence = nil
	}
	p.mu.Lock()
	p.client = nil
	p.mu.Unlock()
}

// killClientWithDeadline is killClientBounded bounded by the Supervisor
// Shutdown deadline. If the deadline has already passed it issues the group
// SIGKILL synchronously and returns without waiting (I-P1). It uses the same
// abandon-before-kill and post-Kill pid capture as killClientBounded.
func (p *enginePlugin) killClientWithDeadline(gpClient *plugin.Client, fence *spawnFence, deadline time.Time) {
	if gpClient == nil {
		return
	}
	fence.abandon()
	wait := p.cfg.KillTimeout
	rem := time.Until(deadline)
	pid := int(p.pid.Load())
	if rem <= 0 {
		p.killInFlight = true
		p.killAbandoned.Store(true)
		p.log.Warn("engine shutdown deadline passed; killing process group",
			"pid", pid, "pgid", pid, "timeout", wait)
		p.cfg.Metrics.EngineKillAbandoned(p.disc.Name)
		go func() {
			defer safego.Recover(p.log, "plugin.kill", nil)
			gpClient.Kill()
		}()
		p.killAndClearPID()
		if p.gpClient == gpClient {
			p.gpClient = nil
			p.gpFence = nil
		}
		p.mu.Lock()
		p.client = nil
		p.mu.Unlock()
		return
	}
	if rem < wait {
		wait = rem
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer safego.Recover(p.log, "plugin.kill", nil)
		gpClient.Kill()
	}()
	select {
	case <-done:
	case <-time.After(wait):
		p.killInFlight = true
		p.killAbandoned.Store(true)
		p.log.Warn("engine kill exceeded shutdown deadline; abandoning wait",
			"pid", pid, "pgid", pid, "timeout", wait)
		p.cfg.Metrics.EngineKillAbandoned(p.disc.Name)
	}
	p.killAndClearPID()
	if p.gpClient == gpClient {
		p.gpClient = nil
		p.gpFence = nil
	}
	p.mu.Lock()
	p.client = nil
	p.mu.Unlock()
}

func catalogVoiceCount(c *Catalog) int {
	if c == nil {
		return 0
	}
	return len(c.Voices)
}

// spawnPhase extracts the phase from a *SpawnError for logging.
func spawnPhase(err error) string {
	var se *SpawnError
	if errors.As(err, &se) {
		return se.Phase
	}
	return "spawn"
}
