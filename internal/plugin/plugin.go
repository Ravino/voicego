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

// recoveryPhase is the manager-owned recovery sub-phase while the public
// lifecycle state is StateDead (ADR-0014 §2.1). StateDead remains the only
// public dead state; deadRecoverable is published under mu for Healthy().
type recoveryPhase uint8

const (
	recoveryNone        recoveryPhase = iota // not dead (or pre-recovery)
	recoveryQuarantined                      // DEAD: cooldown timer armed, no child process
	recoveryProbing                          // DEAD: recovery spawn/handshake in flight inline
	recoveryTerminal                         // DEAD: no further automatic attempts
)

// crashEvent is a fenced crash report addressed to one generation.
type crashEvent struct {
	gen   uint64 // epoch id the sender observed; manager validates on receipt
	cause error  // errCrashWedge etc.; crashReasonOf stays unchanged
}

// genEpoch is the fencing token for one child launch attempt (spawn, respawn,
// or recovery probe). Created only by the manager goroutine. A fresh crashCh
// per epoch makes signals for old generations structurally unreachable.
type genEpoch struct {
	id      uint64
	gp      *plugin.Client  // go-plugin handle owned by this attempt (may be nil)
	fence   *spawnFence     // spawn fence for gp
	client  *Client         // host wrapper; .gen == id; published only on READY commit
	crashCh chan crashEvent // cap 1; external wedge mailbox for this generation
}

// genTimer tags a manager timer with the generation it was armed for.
type genTimer struct {
	t   *time.Timer
	gen uint64
}

// readyKind identifies which lifecycle path committed READY (logging/metrics).
type readyKind uint8

const (
	readySpawn readyKind = iota
	readyRespawn
	readyRecovery
)

func (k readyKind) String() string {
	switch k {
	case readySpawn:
		return "spawn"
	case readyRespawn:
		return "respawn"
	case readyRecovery:
		return "recovery"
	default:
		return "unknown"
	}
}

// dispensed is the pure result of dispenseAndCatalog: built catalog snapshot
// and host client, published only by commitReady.
type dispensed struct {
	info    *enginev1.EngineInfo
	catalog *Catalog
	client  *Client
}

// isLiveState reports whether the public lifecycle state is one in which a
// published generation (liveEpoch) may exist.
func isLiveState(s State) bool {
	return s == StateReady || s == StateBusy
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
	// owner is the supervisor that created/lifecycles this generation (nil for
	// standalone enginePlugin instances in unit tests). Shared per-engine state
	// metrics are published only while owner's current map points at p.
	owner *Supervisor

	// strict is true when [[engines.engine]].validate = "strict" (ADR-0007
	// §2.7). It changes only diagnostics/log severity here (Boot itself turns an
	// eager strict failure into a fatal error; a lazy strict failure logs ERROR
	// and leaves the daemon running).
	strict bool
	// sdkWarned avoids repeating the invalid-sdk_version warning on respawn.
	sdkWarned bool

	// configPath is the effective config path handed to the plugin via
	// VOICEGO_PLUGIN_CONFIG. For reconciled generations this is the staged
	// 0600 copy inside genDir; logicalConfigPath preserves the configured path
	// for diagnostics. Legacy New/Boot generations still pass the configured
	// path unchanged.
	configPath        string
	logicalConfigPath string
	// fingerprint pins the generation's binary/config/load/validate identity.
	fingerprint  string
	outputModule string

	// genDir is the per-generation 0700 directory holding the staged config
	// and per-generation sockets. Empty for legacy generations (shared runtime
	// dir and direct plugin-dir socket dirs).
	genDir        string
	ownSocketDirs *socketDirTracker
	// tracker counts active Synthesize streams for this generation's client.
	tracker *clientTracker
	// retiring is set when the generation leaves the current map (reload
	// commit/removal). New acquisitions must never receive it.
	retiring atomic.Bool
	// recoveryPolicy overrides the recovery settings copied into cfg at
	// generation creation. Reload updates it atomically on every live
	// generation without resetting timers or race-reading p.cfg. Nil falls back
	// to cfg (boot generations and unit tests that replace p.cfg).
	recoveryPolicy atomic.Pointer[recoveryPolicy]

	// marker is true for a resource-free EXCLUDED placeholder created by a
	// validate=warn prepare failure. Markers never start a manager and are
	// dropped (not retired) when replaced.
	marker bool
	// manager lifecycle: genCancel cancels this generation's manager context;
	// genDone closes after teardownOnExit completes. managerStarted is true
	// only for supervisor-launched managers (not direct test manage calls).
	genMu          sync.Mutex
	genCancel      context.CancelFunc
	genDone        chan struct{}
	genDoneClosed  bool
	managerStarted bool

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
	nextGen      uint64    // monotonic generation counter, never reset
	epoch        *genEpoch // current child attempt; nil between attempts/DEAD/teardown
	attempts     int       // restart attempts since the last stable READY window
	stableTimer  *genTimer // resets attempts after StableResetAfter READY (gen-tagged)
	killInFlight bool      // a kill goroutine was abandoned (leave runtime dir)

	// recovery sub-phase state (manager-owned; ADR-0014 §2.1):
	recoveryPhase    recoveryPhase
	recoveryAttempts int       // probes started since last stable READY window
	recoveryTimer    *genTimer // armed only in recoveryQuarantined (gen-tagged)
	deadSince        time.Time // when DEAD was entered (for dead_for_ms)

	// timeout-class failure state (manager-owned; ADR-0022 §2.3):
	// timeoutStreak counts consecutive timeout-class failures; it resets only
	// on the stable READY window (or a successful initial spawn) and drives the
	// capped exponential quarantine cooldowns. timeoutPending/timeoutDelay/
	// timeoutCausePending mirror restartPending so a contained panic cannot
	// double-increment timeoutStreak or duplicate the timer. timeoutQuarantine
	// marks a recoverable DEAD whose cause is timeout-class (never terminal
	// from budget checks).
	timeoutStreak       int
	timeoutQuarantine   bool
	timeoutPending      bool
	timeoutDelay        time.Duration
	timeoutCausePending error

	// Test-only deterministic health watcher seams (set before start; the
	// watcher goroutine is the only reader after launch).
	healthProbeHook  func(ctx context.Context, timeout time.Duration) healthProbeResult
	healthTimerHook  func(wait time.Duration, stop <-chan struct{}, pingDone <-chan struct{}) (bool, time.Duration)
	healthJitterHook func(max time.Duration) time.Duration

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
	healthGen   uint64 // epoch id the current health watcher belongs to (0 if none)
	// pendingSelfCrash is the manager-owned, cap-1, generation-tagged mailbox
	// for crashes forwarded from a panicking manager step (ADR-0014 A1 §6.1).
	// manage drains it before selecting the next event and validates gen
	// against the epoch it targets, so a forwarded panic can never be charged
	// to a fresh generation. External wedges use epoch.crashCh.
	pendingSelfCrash *crashEvent
	// crashCause is the cause of the crash currently being handled (fresh
	// handleCrash entry); it lets a resumed handleCrash after a contained
	// panic use the original cause instead of the panic wrapper.
	crashCause error
	// restartPending/restartBackoff record an in-progress CRASHED→RESTARTING
	// decision so a panic inside handleCrash resumes the same backoff/respawn
	// without charging a duplicate crash or restart attempt (R4).
	restartPending bool
	restartBackoff time.Duration
	// probeStageHook, when non-nil, runs during handshake/probe staging:
	// "dispensed" after a child is dispensed and before catalog RPCs,
	// "staged" during a recovery probe after watcher/stable-timer start and
	// before commitReady, "committed" after commitReady/metrics/log.
	// Test-only panic injection hook.
	probeStageHook func(string)
	// managerObserveHook, when non-nil, runs at the top of every manager loop
	// iteration on the manager goroutine (after any step, before waiting for the
	// next event). Test-only invariant observation hook; must not block or panic.
	managerObserveHook func()

	// --- request channels into the manager ---
	spawnReq  chan spawnRequest // EnsureReady / KickSpawn → manager
	managerWG *sync.WaitGroup   // supervisor's WaitGroup; manager calls Done

	// --- published snapshot (single-writer: manager; many readers) ---
	mu              sync.RWMutex
	state           State
	gen             uint64         // last allocated generation id (diagnostics/tests)
	liveEpoch       *genEpoch      // non-nil iff state is READY/BUSY
	client          *Client        // published live client; nil unless READY/BUSY
	catalog         *Catalog       // last-known catalog; survives DEAD (§7.6)
	lastErr         error          // last spawn/crash error for logs + EnsureReady
	readyGen        uint64         // bumped each time we reach READY (waiter wakeups)
	waiters         []parkedWaiter // EnsureReady waiters parked until READY/DEAD/EXCLUDED
	deadRecoverable bool           // true iff DEAD and quarantine/probe pending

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
		disc:              d,
		load:              load,
		cfg:               cfg,
		log:               cfg.Logger.With("engine", d.Name),
		configPath:        configPath,
		logicalConfigPath: configPath,
		ownSocketDirs:     newSocketDirTracker(),
		tracker:           newClientTracker(),
		genDone:           make(chan struct{}),
		// Buffered cap 1: KickSpawn sends non-blockingly and coalesces when a
		// request is already queued, so the SSIP session loop never blocks on a
		// manager busy spawning or waiting out restart backoff.
		spawnReq:  make(chan spawnRequest, 1),
		managerWG: wg,
		state:     StateRegistered,
	}
}

// onSocketDir records a go-plugin socket directory created for this
// generation. Reconciled generations isolate sockets under genDir (tracked by
// ownSocketDirs); legacy generations also register with the supervisor-wide
// tracker as before.
func (p *enginePlugin) onSocketDir(dir string) {
	if p.ownSocketDirs != nil {
		p.ownSocketDirs.add(dir)
	}
	if p.genDir == "" && p.socketDirs != nil {
		p.socketDirs.add(dir)
	}
}

func (p *enginePlugin) isRetiring() bool { return p.retiring.Load() }

// markRetiring stops new acquisitions and wakes any parked EnsureReady waiters
// with ErrEngineRetired. Idempotent; called from Commit for old generations.
func (p *enginePlugin) markRetiring() {
	if p == nil {
		return
	}
	if !p.retiring.Swap(true) {
		p.mu.Lock()
		wake := p.waiters
		p.waiters = nil
		p.mu.Unlock()
		for _, w := range wake {
			sendWait(w.resp, waitRes{err: fmt.Errorf("%w: %q", ErrEngineRetired, p.disc.Name)})
		}
	}
}

// markGenDone closes genDone exactly once when the manager has fully torn down.
func (p *enginePlugin) markGenDone() {
	p.genMu.Lock()
	if !p.genDoneClosed && p.genDone != nil {
		p.genDoneClosed = true
		close(p.genDone)
	}
	p.genMu.Unlock()
}

// setManagerCancel stores the cancel func for this generation's manager
// context.
func (p *enginePlugin) setManagerCancel(cancel context.CancelFunc) {
	p.genMu.Lock()
	p.genCancel = cancel
	p.managerStarted = true
	p.genMu.Unlock()
}

// cancelManager cancels this generation's manager context if supervisor
// launched. Safe on nil/legacy direct managers.
func (p *enginePlugin) cancelManager() {
	p.genMu.Lock()
	cancel := p.genCancel
	p.genCancel = nil
	p.genMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// managerInfo reports whether the manager was started and its done channel.
func (p *enginePlugin) managerInfo() (bool, chan struct{}) {
	p.genMu.Lock()
	defer p.genMu.Unlock()
	return p.managerStarted, p.genDone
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

// getOutputModule reads the generation's routing override (updated only by a
// reconcile Commit keeping the same fingerprint).
func (p *enginePlugin) getOutputModule() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.outputModule
}

// setOutputModule stores the routing override under the plugin lock.
func (p *enginePlugin) setOutputModule(v string) {
	p.mu.Lock()
	p.outputModule = v
	p.mu.Unlock()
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

// publishStateMetrics writes the shared per-engine state gauges only when this
// generation is the supervisor's current generation for its engine name.
// Staged (Prepare) and superseded (retiring) generations must never clobber the
// current generation's state; Commit publishes the newly current generation's
// snapshot once the map swap is visible.
func (p *enginePlugin) publishStateMetrics(s State, recoverable bool) {
	p.withCurrentPublication(func() {
		p.cfg.Metrics.EngineState(p.disc.Name, stateLabel(s))
		p.cfg.Metrics.EngineDead(p.disc.Name, s == StateDead)
		p.cfg.Metrics.EngineRecoveryPending(p.disc.Name, recoverable)
	})
}

// publishCurrentStateSnapshot writes the per-engine gauges for this generation
// assuming the caller holds the supervisor publish lock and has already made
// this generation current. Used by reconcile Commit after the map swap.
func (p *enginePlugin) publishCurrentStateSnapshot() {
	p.mu.RLock()
	st := p.state
	recoverable := p.deadRecoverable
	p.mu.RUnlock()
	p.cfg.Metrics.EngineState(p.disc.Name, stateLabel(st))
	p.cfg.Metrics.EngineDead(p.disc.Name, st == StateDead)
	p.cfg.Metrics.EngineRecoveryPending(p.disc.Name, recoverable)
}

// logStateTransition emits the engine state-transition log line. A retiring
// generation is a superseded instance: its internal terminal transition is
// kept for snapshot/invariant purposes but must not emit a misleading
// READY/...→DEAD "shutdown" transition for the engine name now owned by its
// replacement.
func (p *enginePlugin) logStateTransition(prev, next State, err error) {
	if prev == next || p.isRetiring() {
		return
	}
	attrs := []any{"from", prev.String(), "to", next.String()}
	if err != nil {
		attrs = append(attrs, "cause", err.Error())
	}
	switch next {
	case StateReady, StateCrashed, StateRestarting, StateDead, StateExcluded:
		p.log.Info("state transition", attrs...)
	default:
		p.log.Debug("state transition", attrs...)
	}
}

// setState publishes a new state (manager only). It wakes parked waiters when
// the state is terminal-for-EnsureReady (READY / DEAD / EXCLUDED) and updates
// the engine state/dead metrics.
func (p *enginePlugin) setState(s State, err error) {
	p.mu.Lock()
	prev := p.state
	p.state = s
	if !isLiveState(s) {
		// Published invariant P1: liveEpoch (and the live client) exist only
		// while READY/BUSY; clear them atomically with the state change.
		p.liveEpoch = nil
		p.client = nil
	}
	if s != StateDead {
		p.deadRecoverable = false
	}
	recoverable := p.deadRecoverable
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

	p.publishStateMetrics(s, recoverable)
	p.logStateTransition(prev, s, err)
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

// commitReady atomically publishes a committed READY generation (epoch.client,
// catalog, state READY, liveEpoch) in one p.mu critical section (manager-only).
// The critical section contains only field assignments and a slice swap so a
// recovered panic cannot leave a half-published snapshot; metrics, logs and
// waiter wakes run after unlock. clearRecovery clears the recovery sub-phase
// (recovery commit); the published deadRecoverable bit is always cleared.
func (p *enginePlugin) commitReady(epoch *genEpoch, catalog *Catalog, kind readyKind) {
	if epoch == nil || epoch.client == nil || epoch.client.gen != epoch.id || epoch.crashCh == nil {
		panic("commitReady: incomplete generation epoch")
	}
	p.mu.Lock()
	prev := p.state
	p.state = StateReady
	p.client = epoch.client
	p.catalog = catalog
	p.liveEpoch = epoch
	p.deadRecoverable = false
	p.recoveryPhase = recoveryNone
	p.timeoutQuarantine = false
	p.readyGen++
	wake := p.waiters
	p.waiters = nil
	client := p.client
	le := p.lastErr
	p.mu.Unlock()

	p.publishStateMetrics(StateReady, false)
	p.logStateTransition(prev, StateReady, nil)
	_ = kind
	for _, w := range wake {
		if w.ctx != nil && w.ctx.Err() != nil {
			continue
		}
		select {
		case w.resp <- p.resultFor(StateReady, client, le):
		default:
		}
	}
}

// startEpoch allocates a fresh manager-owned generation epoch (spawn, respawn
// or recovery probe) and returns it. Increments nextGen (never reset/wrapped;
// exhaustion is treated as a manager panic to terminal DEAD). Manager-only.
func (p *enginePlugin) startEpoch() *genEpoch {
	if p.nextGen == ^uint64(0) {
		cause := errors.New("engine generation counter exhausted")
		p.markDead(cause)
		panic(cause)
	}
	p.nextGen++
	ep := &genEpoch{
		id:      p.nextGen,
		crashCh: make(chan crashEvent, 1),
	}
	p.epoch = ep
	p.mu.Lock()
	p.gen = ep.id
	p.mu.Unlock()
	return ep
}

func (p *enginePlugin) currentGen() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.gen
}

// currentLiveGen returns the published live epoch id, or 0 when no live
// generation is published. Used by stable-timer fencing.
func (p *enginePlugin) currentLiveGen() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !isLiveState(p.state) || p.liveEpoch == nil {
		return 0
	}
	return p.liveEpoch.id
}

// resultFor builds the waitRes for a terminal state.
func (p *enginePlugin) resultFor(s State, client *Client, lastErr error) waitRes {
	switch s {
	case StateReady:
		return waitRes{client: client}
	case StateDead:
		if lastErr == nil {
			return waitRes{err: ErrEngineDead}
		}
		// Preserve the cause chain: reload reconciliation distinguishes a
		// recoverable timeout quarantine from a hard spawn failure via
		// errors.Is(err, errTimeoutCause).
		return waitRes{err: fmt.Errorf("%w: %w", ErrEngineDead, lastErr)}
	case StateExcluded:
		if lastErr == nil {
			return waitRes{err: ErrEngineExcluded}
		}
		return waitRes{err: fmt.Errorf("%w: %w", ErrEngineExcluded, lastErr)}
	default:
		return waitRes{err: fmt.Errorf("engine %q not ready (state %s)", p.disc.Name, s)}
	}
}

// isDeadRecoverable reads the published recoverability bit (any goroutine).
func (p *enginePlugin) isDeadRecoverable() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.deadRecoverable
}

// isTimeoutQuarantined reports whether the published state is a recoverable
// DEAD quarantine entered for a timeout-class cause (ADR-0022 §2.3).
func (p *enginePlugin) isTimeoutQuarantined() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.state == StateDead && p.deadRecoverable && errors.Is(p.lastErr, errTimeoutCause)
}

// setDeadRecoverable publishes the recoverability bit and updates the
// recovery-pending gauge (manager-only).
func (p *enginePlugin) setDeadRecoverable(v bool) {
	p.mu.Lock()
	p.deadRecoverable = v
	p.mu.Unlock()
	p.withCurrentPublication(func() {
		p.cfg.Metrics.EngineRecoveryPending(p.disc.Name, v)
	})
}

// recoveryDelay computes min(base * 2^attempt, max) without overflow. Once the
// running value reaches max the loop returns immediately, so an unlimited
// attempt counter saturates at max.
func recoveryDelay(base, max time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	if max < base {
		max = base
	}
	d := base
	for i := 0; i < attempt; i++ {
		if d >= max {
			return max
		}
		if d > max-d {
			return max
		}
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// recoveryPolicy is the immutable recovery configuration a generation reads on
// crash/recovery events. A live reload swaps the pointer atomically so new
// events use the new policy without resetting existing timers.
type recoveryPolicy struct {
	enabled     bool
	cooldown    time.Duration
	cooldownMax time.Duration
	maxAttempts int
}

// newRecoveryPolicy derives the effective policy from a normalized Config.
func newRecoveryPolicy(cfg Config) *recoveryPolicy {
	return &recoveryPolicy{
		enabled:     cfg.recoveryEnabled(),
		cooldown:    cfg.recoveryCooldown(),
		cooldownMax: cfg.recoveryCooldownMax(),
		maxAttempts: cfg.recoveryMaxAttempts(),
	}
}

// setRecoveryPolicy installs a new atomic recovery policy for this generation.
func (p *enginePlugin) setRecoveryPolicy(pol *recoveryPolicy) {
	if pol == nil {
		return
	}
	p.recoveryPolicy.Store(pol)
}

func (p *enginePlugin) recoveryEnabled() bool {
	if pol := p.recoveryPolicy.Load(); pol != nil {
		return pol.enabled
	}
	return p.cfg.recoveryEnabled()
}

func (p *enginePlugin) recoveryCooldown() time.Duration {
	if pol := p.recoveryPolicy.Load(); pol != nil {
		return pol.cooldown
	}
	return p.cfg.recoveryCooldown()
}

func (p *enginePlugin) recoveryCooldownMax() time.Duration {
	if pol := p.recoveryPolicy.Load(); pol != nil {
		return pol.cooldownMax
	}
	return p.cfg.recoveryCooldownMax()
}

func (p *enginePlugin) recoveryMaxAttempts() int {
	if pol := p.recoveryPolicy.Load(); pol != nil {
		return pol.maxAttempts
	}
	return p.cfg.recoveryMaxAttempts()
}

// recoveryBudgetExhausted reports whether the configured recovery probe budget
// has been consumed (always false for unlimited).
func (p *enginePlugin) recoveryBudgetExhausted() bool {
	max := p.recoveryMaxAttempts()
	return max >= 0 && p.recoveryAttempts >= max
}

// stopRecoveryTimer stops and clears the armed recovery cooldown timer
// (manager-only). Safe to call in any phase.
func (p *enginePlugin) stopRecoveryTimer() {
	if p.recoveryTimer != nil {
		if p.recoveryTimer.t != nil {
			if !p.recoveryTimer.t.Stop() {
				select {
				case <-p.recoveryTimer.t.C:
				default:
				}
			}
		}
		p.recoveryTimer = nil
	}
}

// armRecoveryTimer stops any prior recovery timer and arms a new
// generation-tagged one for delay, recording the cooldown metric exactly once
// per quarantine. Manager-only.
func (p *enginePlugin) armRecoveryTimer(delay time.Duration) {
	p.stopRecoveryTimer()
	if delay < 0 {
		delay = 0
	}
	p.recoveryTimer = &genTimer{t: time.NewTimer(delay), gen: p.currentGen()}
	p.cfg.Metrics.ObserveEngineRecoveryCooldown(delay)
}

// clearTimeoutPending clears the persisted timeout-decision guard fields used
// across a contained manager panic (manager-only).
func (p *enginePlugin) clearTimeoutPending() {
	p.timeoutPending = false
	p.timeoutDelay = 0
	p.timeoutCausePending = nil
}

// cappedExp computes min(base * 2^shift, max) without overflow. A max below
// base clamps the result to max (unlike recoveryDelay which floors max at
// base) so timeout backoff caps set below 1s in tests are honored.
func cappedExp(base time.Duration, shift int, max time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	if shift < 0 {
		shift = 0
	}
	d := base
	for i := 0; i < shift; i++ {
		if d >= max {
			return max
		}
		if d > max-d {
			return max
		}
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// healthTimeoutBackoff is the cooldown after a confirmed unresponsive live
// engine: min(1s * 2^(streak-1), TimeoutBackoffMax) (ADR-0022 §2.3).
func (p *enginePlugin) healthTimeoutBackoff(streak int) time.Duration {
	if streak < 1 {
		streak = 1
	}
	return cappedExp(1*time.Second, streak-1, p.cfg.timeoutBackoffMax())
}

// probeTimeoutBackoff is the cooldown after an initial-spawn, respawn or
// recovery-probe handshake timeout: min(base * 2^(streak-1), max(base,
// TimeoutBackoffMax)) with base = recoveryCooldown() floored at 1s when
// recovery is disabled (ADR-0022 §2.3).
func (p *enginePlugin) probeTimeoutBackoff(streak int) time.Duration {
	if streak < 1 {
		streak = 1
	}
	base := p.recoveryCooldown()
	if base <= 0 {
		base = 1 * time.Second
	}
	max := p.cfg.timeoutBackoffMax()
	if max < base {
		max = base
	}
	return cappedExp(base, streak-1, max)
}

// requarantineWithDelay re-arms the recovery timer with an explicit delay
// after a timeout-class or failed probe: phase quarantined, deadRecoverable
// true, one fresh generation-tagged timer, public state DEAD. Returns delay.
// Manager-only.
func (p *enginePlugin) requarantineWithDelay(cause error, delay time.Duration) time.Duration {
	p.recoveryPhase = recoveryQuarantined
	p.setDeadRecoverable(true)
	p.armRecoveryTimer(delay)
	p.setState(StateDead, cause)
	return delay
}

// requarantine re-arms the recovery cooldown after a failed/pending probe or a
// manager panic in the recovery branch: phase quarantined, deadRecoverable
// true, one fresh generation-tagged timer, public state DEAD. Returns the
// armed delay. Manager-only.
func (p *enginePlugin) requarantine(cause error) time.Duration {
	delay := recoveryDelay(p.recoveryCooldown(), p.recoveryCooldownMax(), p.recoveryAttempts)
	p.timeoutQuarantine = false
	return p.requarantineWithDelay(cause, delay)
}

// enterTimeoutQuarantine publishes a recoverable DEAD quarantine for a
// timeout-class failure (ADR-0022 §2.3). It stops the stable timer and health
// watcher, clears the epoch, arms one generation-tagged recovery timer for
// delay, preserves deadSince across re-quarantine, and never touches
// attempts/recoveryAttempts or calls enterDead/enterTerminalDead.
// Manager-only.
func (p *enginePlugin) enterTimeoutQuarantine(cause error, delay time.Duration) {
	// Mark timeout quarantine first so a contained panic mid-transition is
	// handled as a timeout re-arm, never via the hard recovery budget.
	p.timeoutQuarantine = true
	p.stopStableTimer()
	p.stopHealthWatcher()
	p.clearEpoch()
	if p.getState() != StateDead || p.deadSince.IsZero() {
		p.deadSince = time.Now()
	}
	p.recoveryPhase = recoveryQuarantined
	p.setDeadRecoverable(true)
	p.armRecoveryTimer(delay)
	p.setState(StateDead, cause)
	p.log.Error("engine dead",
		"state", "dead",
		"terminal", false,
		"recoverable", true,
		"reason", "timeout",
		"timeout_streak", p.timeoutStreak,
		"recovery_in_ms", delay.Milliseconds(),
		"attempts", p.attempts,
		"max_attempts", len(p.cfg.Backoff),
		"last_err", cause,
	)
}

// killClientForTeardown kills gpClient bounded by the supervisor shutdown
// deadline when one is published, else by KillTimeout.
func (p *enginePlugin) killClientForTeardown(gpClient *plugin.Client, fence *spawnFence) {
	if gpClient == nil {
		return
	}
	if dl, ok := p.shutdownInfo.getDeadline(); ok {
		p.killClientWithDeadline(gpClient, fence, dl)
		return
	}
	p.killClientBounded(gpClient, fence)
}

// detachEpochGP detaches the go-plugin handle and fence from ep so exactly one
// kill path owns them (manager-only).
func detachEpochGP(ep *genEpoch) (*plugin.Client, *spawnFence) {
	if ep == nil {
		return nil, nil
	}
	gp := ep.gp
	fence := ep.fence
	ep.gp = nil
	ep.fence = nil
	return gp, fence
}

// clearEpoch detaches the manager's current epoch, kills any remaining child
// handle with its fence, and defensively clears the published client/liveEpoch
// if they still point at that epoch. Callers must publish a non-live state
// first (setState clears liveEpoch/client atomically) so invariant P1 holds
// while the child is being killed. The published catalog is never touched.
// Manager-only.
func (p *enginePlugin) clearEpoch() {
	ep := p.epoch
	if ep == nil {
		return
	}
	p.epoch = nil
	gp, fence := detachEpochGP(ep)
	if gp != nil {
		p.killClientForTeardown(gp, fence)
	}
	p.mu.Lock()
	if p.liveEpoch == ep {
		p.liveEpoch = nil
	}
	if ep.client != nil && p.client == ep.client {
		p.client = nil
	}
	p.mu.Unlock()
}

// discardStagedEpoch cleans up a staged but uncommitted child epoch after a
// cancelled or panicking spawn/respawn/probe: stop the stable timer and health
// watcher (if started), kill the staged child bounded with its fence, and clear
// the epoch without touching the published catalog. Idempotent. Manager-only.
func (p *enginePlugin) discardStagedEpoch() {
	p.stopStableTimer()
	p.stopHealthWatcher()
	p.clearEpoch()
	p.clearTimeoutPending()
}

// manage is the per-plugin manager goroutine (goroutine #1 in the inventory).
// It owns every state transition and the go-plugin client. It returns (and
// calls managerWG.Done) only when ctx is cancelled — i.e. supervisor shutdown.
func (p *enginePlugin) manage(ctx context.Context) {
	defer p.managerWG.Done()
	defer p.markGenDone()
	defer p.teardownOnExit()

	for {
		p.pruneWaiters()
		if p.managerObserveHook != nil {
			p.managerObserveHook()
		}
		if p.processPendingSelfCrash(ctx) {
			continue
		}
		st := p.stableTimer
		var stableC <-chan time.Time
		if st != nil && st.t != nil {
			stableC = st.t.C
		}
		rt := p.recoveryTimer
		var recoveryC <-chan time.Time
		if p.recoveryPhase == recoveryQuarantined && rt != nil && rt.t != nil {
			recoveryC = rt.t.C
		}
		var epochCrashC <-chan crashEvent
		if p.epoch != nil {
			epochCrashC = p.epoch.crashCh
		}
		healthC := p.healthCrash
		select {
		case <-ctx.Done():
			return
		case req := <-p.spawnReq:
			p.protect("handleSpawnRequest", func() { p.handleSpawnRequest(ctx, req) })
		case ev := <-epochCrashC:
			if p.epoch == nil || ev.gen != p.epoch.id || !isLiveState(p.getState()) {
				p.log.Debug("stale crash signal dropped",
					"gen", ev.gen, "current_gen", p.currentGen(), "cause", ev.cause)
				continue
			}
			p.protect("handleCrash", func() { p.handleCrash(ctx, ev.cause) })
		case err := <-healthC:
			cur := p.healthCrash
			if cur == nil || cur != healthC || p.epoch == nil || p.healthGen != p.epoch.id || !isLiveState(p.getState()) {
				p.log.Debug("stale health signal dropped",
					"health_gen", p.healthGen, "current_gen", p.currentGen(), "err", err)
				continue
			}
			p.protect("handleCrash", func() { p.handleCrash(ctx, err) })
		case <-stableC:
			// R5: timer handlers run inside protect so a panic is contained to
			// this engine instead of escaping the manager goroutine and killing
			// the daemon. Their own pointer/generation/state fencing stays in
			// handleStableTimerFire/handleRecoveryTimerFire.
			p.protect("handleStableTimerFire", func() { p.handleStableTimerFire(st) })
		case <-recoveryC:
			fire := false
			p.protect("handleRecoveryTimerFire", func() { fire = p.handleRecoveryTimerFire(rt) })
			if !fire {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			p.protect("probeRecovery", func() { p.probeRecovery(ctx) })
		}
	}
}

// processPendingSelfCrash drains the manager-owned tagged self-crash mailbox
// before the next event is selected (ADR-0014 A1 §6.1, R3). A live-state
// signal is accepted only when ev.gen matches the current published epoch,
// exactly like an external wedge on epoch.crashCh; a signal for a dead or
// excluded engine is dropped. Signals recorded while an earlier handleCrash
// transition was interrupted by a contained panic resume that transition
// (R4) instead of wedging the engine in CRASHED/RESTARTING.
func (p *enginePlugin) processPendingSelfCrash(ctx context.Context) bool {
	ev := p.pendingSelfCrash
	if ev == nil {
		return false
	}
	p.pendingSelfCrash = nil
	if ctx.Err() != nil {
		return false
	}
	state := p.getState()
	switch state {
	case StateDead, StateExcluded:
		p.log.Debug("stale self crash signal dropped",
			"gen", ev.gen, "current_gen", p.currentGen(), "state", state.String(), "cause", ev.cause)
		return true
	case StateCrashed, StateRestarting, StateHandshaking, StateDiscovered, StateRegistered:
		// Non-live lifecycle state: the generation that panicked is already
		// fenced off, so this resumes/continues that transition.
	default:
		if p.epoch == nil || ev.gen != p.epoch.id || !isLiveState(state) {
			p.log.Debug("stale self crash signal dropped",
				"gen", ev.gen, "current_gen", p.currentGen(), "state", state.String(), "cause", ev.cause)
			return true
		}
	}
	cause := ev.cause
	switch state {
	case StateHandshaking, StateDiscovered, StateRegistered:
		// A panic outside a live generation (spawn/handshake) is a failed
		// spawn attempt and must consume the restart budget as such.
		cause = fmt.Errorf("%w: %v", errCrashSpawn, cause)
	}
	p.protect("handleCrash", func() { p.handleCrash(ctx, cause) })
	return true
}

// handleStableTimerFire processes a fired stable-window timer (manager-only).
// It accepts the event only if st is still the current timer, was armed for
// the published live generation, and the engine is READY; a stale or
// generation-mismatched timer is dropped without touching either budget.
func (p *enginePlugin) handleStableTimerFire(st *genTimer) bool {
	liveGen := p.currentLiveGen()
	state := p.getState()
	same := p.stableTimer == st
	if same {
		p.stableTimer = nil
	}
	if st == nil || !same || st.gen != liveGen || state != StateReady {
		gen := uint64(0)
		if st != nil {
			gen = st.gen
		}
		p.log.Debug("stale stable timer signal dropped",
			"gen", gen, "current_gen", liveGen, "state", state.String())
		return false
	}
	prevRecovery := p.recoveryAttempts
	prevTimeout := p.timeoutStreak
	p.attempts = 0
	p.recoveryAttempts = 0
	p.timeoutStreak = 0
	p.clearTimeoutPending()
	p.timeoutQuarantine = false
	attrs := []any{
		"stable_after_ms", p.cfg.StableResetAfter.Milliseconds(),
		"attempt", 0,
		"max_attempts", len(p.cfg.Backoff),
		"timeout_streak", 0,
	}
	if prevTimeout > 0 {
		attrs = append(attrs, "timeout_streak_prev", prevTimeout)
	}
	if prevRecovery > 0 {
		attrs = append(attrs, "recovery_attempt", 0)
	}
	p.log.Info("engine stable; restart attempt budget reset", attrs...)
	return true
}

// handleRecoveryTimerFire validates a fired recovery cooldown timer
// (manager-only). It returns true only if rt is still the armed timer, its
// generation matches the current generation, and the plugin is quarantined;
// the caller must then run one probe unless ctx is done.
func (p *enginePlugin) handleRecoveryTimerFire(rt *genTimer) bool {
	curGen := p.currentGen()
	phase := p.recoveryPhase
	same := p.recoveryTimer == rt
	if same {
		p.recoveryTimer = nil
	}
	if rt == nil || !same || rt.gen != curGen || phase != recoveryQuarantined {
		gen := uint64(0)
		if rt != nil {
			gen = rt.gen
		}
		p.log.Debug("stale recovery timer signal dropped",
			"gen", gen, "current_gen", curGen)
		return false
	}
	return true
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
			p.handleStepPanic(err)
		})
		fn()
	}()
	if !panicked {
		p.panicStreak = 0
	}
}

// handleStepPanic contains a recovered manager panic outside the terminal-panic
// limit (ADR-0014 §1.4): in a recovery sub-phase it counts as a failed
// step/probe and re-arms the timer or goes terminal so "recoverable => armed
// timer or active probe" always holds; otherwise it feeds the normal crash
// path.
func (p *enginePlugin) handleStepPanic(err error) {
	if p.getState() == StateDead {
		phase := p.recoveryPhase
		if phase == recoveryTerminal || (phase != recoveryProbing && !p.isDeadRecoverable()) {
			// Terminal/non-recoverable DEAD stays terminal, but a panic that
			// aborted its cleanup (e.g. in a log line) must not leak the
			// staged child, watcher or timer (A1 §6.2).
			if phase != recoveryProbing {
				p.discardStagedEpoch()
				p.stopRecoveryTimer()
			}
			return
		}
		wasProbing := phase == recoveryProbing
		p.discardStagedEpoch()
		if wasProbing {
			p.cfg.Metrics.EngineRecoveryFailure(p.disc.Name)
		}
		if !wasProbing && p.timeoutQuarantine {
			// A panic while quarantined by a timeout-class failure must not
			// turn into terminal DEAD via the hard recovery budget; re-arm the
			// timeout cooldown and stay recoverable. The timeout decision was
			// consumed by entering quarantine, so clear its pending guard.
			p.clearTimeoutPending()
			p.crashCause = nil
			// This quarantine came from a health timeout (base 1s), not a
			// spawn/probe handshake (probe cooldown base), so keep the health
			// backoff schedule.
			delay := p.healthTimeoutBackoff(p.timeoutStreak)
			p.timeoutQuarantine = true
			p.requarantineWithDelay(err, delay)
			p.log.Warn("engine timeout quarantine panic; re-arming recovery timer",
				"timeout_streak", p.timeoutStreak, "backoff_ms", delay.Milliseconds(), "err", err)
			return
		}
		if p.recoveryBudgetExhausted() {
			p.enterTerminalDead(err, "max_recovery_attempts")
			return
		}
		delay := p.requarantine(err)
		p.log.Warn("engine recovery attempt failed; re-quarantining",
			"attempt", p.recoveryAttempts,
			"max_attempts", p.recoveryMaxAttempts(),
			"backoff_ms", delay.Milliseconds(),
			"err", err)
		return
	}
	// Forward the contained panic as a generation-tagged self crash (R3):
	// the mailbox is cap-1 and drained by manage before the next event.
	// A live state tags the currently published epoch; non-live states carry
	// the manager generation so resume logic can still identify the crash.
	gen := p.currentGen()
	if p.epoch != nil {
		gen = p.epoch.id
	}
	if p.pendingSelfCrash == nil {
		p.pendingSelfCrash = &crashEvent{gen: gen, cause: err}
	}
}

// markDead makes DEAD terminal (manager panic): the state is published first
// (waking waiters), then the health watcher is stopped and the plugin process
// killed, so neither leaks and a late crash report cannot restart the engine.
// Manager goroutine only; the caller's recover covers a panic in Kill.
func (p *enginePlugin) markDead(cause error) {
	p.stopStableTimer()
	p.stopRecoveryTimer()
	p.clearTimeoutPending()
	p.timeoutQuarantine = false
	p.recoveryPhase = recoveryTerminal
	p.setDeadRecoverable(false)
	p.setState(StateDead, cause)
	p.stopHealthWatcher()
	p.clearEpoch()
	p.log.Error("engine dead", "state", "dead", "terminal", true, "reason", "manager_panic",
		"attempts", p.attempts, "max_attempts", len(p.cfg.Backoff),
		"recovery_attempts", p.recoveryAttempts, "last_err", cause)
}

// enterDead handles crash-budget exhaustion: terminal DEAD when recovery is
// disabled or its budget is spent, else DEAD/quarantined with an armed cooldown
// timer (ADR-0014 §2.1). Manager-only.
func (p *enginePlugin) enterDead(cause error) {
	p.stopStableTimer()
	p.stopHealthWatcher()
	p.clearEpoch()
	p.stopRecoveryTimer()
	p.clearTimeoutPending()
	p.timeoutQuarantine = false
	p.deadSince = time.Now()
	if !p.recoveryEnabled() {
		p.enterTerminalDead(cause, "disabled")
		return
	}
	if p.recoveryBudgetExhausted() {
		p.enterTerminalDead(cause, "max_recovery_attempts")
		return
	}
	delay := p.requarantine(cause)
	p.log.Error("engine dead",
		"state", "dead",
		"attempts", p.attempts,
		"max_attempts", len(p.cfg.Backoff),
		"last_err", cause,
		"recoverable", true,
		"terminal", false,
		"recovery_in_ms", delay.Milliseconds(),
		"recovery_attempt", p.recoveryAttempts+1,
		"recovery_max_attempts", p.recoveryMaxAttempts(),
	)
}

// enterTerminalDead publishes terminal DEAD with a bounded reason. Manager-only.
func (p *enginePlugin) enterTerminalDead(cause error, reason string) {
	p.stopStableTimer()
	p.stopRecoveryTimer()
	p.stopHealthWatcher()
	p.clearTimeoutPending()
	p.timeoutQuarantine = false
	p.recoveryPhase = recoveryTerminal
	p.setDeadRecoverable(false)
	p.setState(StateDead, cause)
	p.clearEpoch()
	p.log.Error("engine dead",
		"state", "dead",
		"terminal", true,
		"reason", reason,
		"attempts", p.attempts,
		"max_attempts", len(p.cfg.Backoff),
		"recovery_attempts", p.recoveryAttempts,
		"last_err", cause,
	)
}

// probeRecovery runs one inline recovery probe while the public state stays
// DEAD (ADR-0014 §1.3). Manager-only; no extra goroutines beyond the existing
// dispense watcher and bounded Kill used by spawn.
func (p *enginePlugin) probeRecovery(ctx context.Context) {
	if ctx.Err() != nil || p.isRetiring() {
		return
	}
	p.recoveryPhase = recoveryProbing
	p.recoveryAttempts++
	attempt := p.recoveryAttempts
	maxAttempts := p.recoveryMaxAttempts()
	ep := p.startEpoch()
	p.cfg.Metrics.EngineRecoveryAttempt(p.disc.Name)
	p.log.Info("engine recovery attempt", "attempt", attempt, "max_attempts", maxAttempts)

	p.pid.Store(0)
	fence := &spawnFence{}
	ep.fence = fence
	onStarted := func(pid int) { p.onProcessStarted(fence, pid) }
	plan := p.cfg.clientConfigFor(p.disc, p.configPath, p.cfg.Logger, p.launcher, p.runtimePluginDir, onStarted, p.onSocketDir)
	gpClient := plugin.NewClient(plan.cfg)
	ep.gp = gpClient

	d, err := p.dispenseAndCatalog(ctx, gpClient)
	if ctx.Err() != nil || p.isRetiring() {
		// Shutdown/retirement aborted the probe: kill/fence the child bounded
		// and do not count a failure or commit a retired generation.
		p.discardStagedEpoch()
		return
	}
	if err != nil {
		p.discardStagedEpoch()
		if isLoadTimeout(err) {
			// Timeout-class probe failure: refund the probe charge, never
			// consume the recovery budget or go terminal, and re-quarantine
			// with probeTimeoutBackoff (ADR-0022 §2.3).
			if p.recoveryAttempts > 0 {
				p.recoveryAttempts--
			}
			p.cfg.Metrics.EngineRecoveryFailure(p.disc.Name)
			p.cfg.Metrics.EngineTimeoutFailure(p.disc.Name, "probe")
			p.timeoutStreak++
			delay := p.probeTimeoutBackoff(p.timeoutStreak)
			p.timeoutQuarantine = true
			p.requarantineWithDelay(spawnTimeoutCause(err), delay)
			p.log.Warn("engine recovery probe timed out; re-quarantining",
				"attempt", attempt,
				"timeout_streak", p.timeoutStreak,
				"backoff_ms", delay.Milliseconds(),
				"budget_charged", false,
				"err", err)
			return
		}
		p.cfg.Metrics.EngineRecoveryFailure(p.disc.Name)
		if p.recoveryBudgetExhausted() {
			p.enterTerminalDead(err, "max_recovery_attempts")
			return
		}
		delay := p.requarantine(err)
		p.log.Warn("engine recovery attempt failed; re-quarantining",
			"attempt", attempt,
			"max_attempts", maxAttempts,
			"backoff_ms", delay.Milliseconds(),
			"err", err)
		return
	}

	// Probe succeeded: stage the epoch (client, watcher, stable timer) while
	// public state stays DEAD/recoverable/probing, then commit READY atomically.
	// attempt and recoveryAttempts are deliberately NOT reset here (stable
	// window resets).
	d.client.gen = ep.id
	ep.client = d.client
	p.startHealthWatcher()
	p.startStableTimer(ep.id)
	if hook := p.probeStageHook; hook != nil {
		hook("staged")
	}
	p.stopRecoveryTimer()
	p.commitReady(ep, d.catalog, readyRecovery)
	p.cfg.Metrics.EngineRecoveryOK(p.disc.Name)
	p.log.Info("engine recovered",
		"dead_for_ms", time.Since(p.deadSince).Milliseconds(),
		"attempt", attempt)
	if hook := p.probeStageHook; hook != nil {
		hook("committed")
	}
}

// handleSpawnRequest processes an EnsureReady/KickSpawn request. If the plugin
// is already READY it answers immediately (coalescing); if terminal
// (DEAD/EXCLUDED) it answers the terminal error; otherwise it parks any
// blocking waiter and (if not already spawning) launches the spawn inline.
func (p *enginePlugin) handleSpawnRequest(ctx context.Context, req spawnRequest) {
	if p.isRetiring() {
		if req.block {
			sendWait(req.resp, waitRes{err: fmt.Errorf("%w: %q", ErrEngineRetired, p.disc.Name)})
		}
		return
	}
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
	if p.isRetiring() {
		return
	}
	p.setState(StateDiscovered, nil)
	p.setState(StateHandshaking, nil)

	p.pid.Store(0)
	ep := p.startEpoch()
	fence := &spawnFence{}
	ep.fence = fence
	onStarted := func(pid int) { p.onProcessStarted(fence, pid) }
	plan := p.cfg.clientConfigFor(p.disc, p.configPath, p.cfg.Logger, p.launcher, p.runtimePluginDir, onStarted, p.onSocketDir)
	gpClient := plugin.NewClient(plan.cfg)
	ep.gp = gpClient

	d, err := p.dispenseAndCatalog(ctx, gpClient)
	if err != nil {
		p.discardStagedEpoch()
		if isLoadTimeout(err) {
			// Load-induced handshake timeout is timeout-class: quarantine for
			// recovery instead of permanent EXCLUDED (ADR-0022 §2.3).
			p.timeoutStreak++
			delay := p.probeTimeoutBackoff(p.timeoutStreak)
			p.cfg.Metrics.EngineTimeoutFailure(p.disc.Name, "spawn")
			p.enterTimeoutQuarantine(spawnTimeoutCause(err), delay)
			p.timeoutQuarantine = true
			p.clearTimeoutPending()
			p.log.Warn("engine spawn timed out; quarantining for recovery",
				"phase", spawnPhase(err),
				"timeout_streak", p.timeoutStreak,
				"recovery_in_ms", delay.Milliseconds(),
				"err", err)
			return
		}
		if p.strict {
			p.log.Error("engine spawn failed under validate=strict; excluding",
				"phase", spawnPhase(err), "err", err)
		} else {
			p.log.Warn("engine spawn failed; excluding", "phase", spawnPhase(err), "err", err)
		}
		p.setState(StateExcluded, err)
		return
	}
	if ctx.Err() != nil || p.isRetiring() {
		p.discardStagedEpoch()
		if p.isRetiring() {
			p.setState(StateDead, ErrEngineRetired)
		}
		return
	}

	d.client.gen = ep.id
	ep.client = d.client
	p.attempts = 0 // successful initial handshake resets the restart counter
	p.timeoutStreak = 0
	p.clearTimeoutPending()
	p.timeoutQuarantine = false
	p.stopStableTimer()
	p.startHealthWatcher()
	p.commitReady(ep, d.catalog, readySpawn)
	p.log.Info("engine ready", "voices", catalogVoiceCount(d.catalog),
		"attempt", p.attempts, "max_attempts", len(p.cfg.Backoff))
}

// dispenseAndCatalog dials the plugin, runs GetInfo + version negotiation +
// ListLanguages + ListVoices + Validate, and builds the catalog snapshot
// (SPEC_V2 §3 steps 2-4, §7.1). It does NOT mutate published state; publication
// happens atomically in commitReady. On any failure it returns a *SpawnError
// and leaves gpClient for the caller to avoid blocking on.
func (p *enginePlugin) dispenseAndCatalog(ctx context.Context, gpClient *plugin.Client) (dispensed, error) {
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
		return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "handshake", Err: hctx.Err()}
	case r := <-resCh:
		if r.err != nil {
			return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "handshake", Err: r.err}
		}
		raw = r.raw
	}

	gc, ok := raw.(enginev1.EngineServiceClient)
	if !ok {
		return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "handshake",
			Err: fmt.Errorf("dispensed %T, want EngineServiceClient", raw)}
	}
	client := newClient(gc)
	client.tracker = p.tracker
	if hook := p.probeStageHook; hook != nil {
		hook("dispensed")
	}

	info, err := client.GetInfo(hctx)
	if err != nil {
		return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "getinfo", Err: err}
	}
	if err := p.negotiateVersion(info); err != nil {
		return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "version", Err: err}
	}

	langs, err := client.ListLanguages(hctx)
	if err != nil {
		return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "handshake", Err: fmt.Errorf("ListLanguages: %w", err)}
	}
	voices, err := client.ListVoices(hctx, "")
	if err != nil {
		return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "handshake", Err: fmt.Errorf("ListVoices: %w", err)}
	}
	val, err := client.Validate(hctx, "", "")
	if err != nil {
		return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "validate", Err: err}
	}
	if !val.GetValid() {
		return dispensed{}, &SpawnError{Engine: p.disc.Name, Phase: "validate",
			Err: fmt.Errorf("Validate reported invalid: %s (missing=%v)", val.GetDetail(), val.GetMissing())}
	}

	// Build the immutable catalog snapshot without publishing it: the manager
	// commits it atomically with READY (commitReady) so a failed or panicking
	// staging step never replaces the last-known catalog/client.
	nameSet, langsByName, nameToLang, langSet := buildCatalogIndexes(langs, voices)
	cat := &Catalog{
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
	return dispensed{info: info, catalog: cat, client: client}, nil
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
	// EngineInfo.name must equal the engine id (binary suffix, configured
	// stanza name and manifest engine id are all p.disc.Name). A mismatch is
	// a load failure: spawn/discardStagedEpoch excludes the engine under
	// validate=warn and fails boot under validate=strict (ADR-0017 §8.1).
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

// startHealthWatcher launches goroutine #2 (manager-only). It runs the
// ADR-0022 health watcher: jittered timer probes with error classification,
// self-starvation discrimination and failure hysteresis. A confirmed hard
// failure/exit or a timeout-class unresponsive signal is sent once on a fresh
// per-generation healthCrash channel. Replacing the channel on each start
// detaches any previous (possibly abandoned) watcher so its late crash report
// can never be delivered to a respawned engine (P2-4). The manager stops it
// (via healthStop) before any restart or shutdown.
func (p *enginePlugin) startHealthWatcher() {
	p.healthStop = make(chan struct{})
	p.healthDone = make(chan struct{})
	pingCtx, pingCancel := context.WithCancel(context.Background())
	p.healthCancel = pingCancel
	var gpClient *plugin.Client
	p.healthGen = 0
	if p.epoch != nil {
		gpClient = p.epoch.gp
		p.healthGen = p.epoch.id
	}
	stop := p.healthStop
	done := p.healthDone
	crashCh := make(chan error, 1)
	p.healthCrash = crashCh // per-generation channel; old watchers keep theirs
	// Goroutine #2: health watcher. Owner: manager via startHealthWatcher.
	// Stop: healthStop/pingCtx cancel (stopHealthWatcher) or after one signal.
	// Observed via healthDone. Panic contained by safego inside the watcher.
	go p.runHealthWatcher(stop, done, pingCtx, pingCancel, gpClient, crashCh)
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

// healthCheck issues go-plugin's gRPC health check on conn, bounded by ctx,
// and validates the response status is SERVING (ADR-0022 §2.1).
func healthCheck(ctx context.Context, conn *grpc.ClientConn) error {
	resp, err := grpc_health_v1.NewHealthClient(conn).Check(ctx,
		&grpc_health_v1.HealthCheckRequest{Service: plugin.GRPCServiceName})
	if err != nil {
		return err
	}
	if resp.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		return fmt.Errorf("%w: status %s", errHealthNotServing, resp.GetStatus())
	}
	return nil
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
		if gp, fence := detachEpochGP(p.epoch); gp != nil {
			p.killClientBounded(gp, fence)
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
	p.healthGen = 0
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
// READY or a recovery probe commits, tagged with the committed epoch id
// (manager-only).
func (p *enginePlugin) startStableTimer(gen uint64) {
	p.stopStableTimer()
	window := p.cfg.StableResetAfter
	if window <= 0 {
		return
	}
	p.stableTimer = &genTimer{t: time.NewTimer(window), gen: gen}
}

func (p *enginePlugin) stopStableTimer() {
	if p.stableTimer != nil {
		if p.stableTimer.t != nil {
			if !p.stableTimer.t.Stop() {
				select {
				case <-p.stableTimer.t.C:
				default:
				}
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
//
// It is re-entrant across a contained panic (ADR-0014 A1 §6.2, R4): entering
// in CRASHED or RESTARTING resumes the in-progress transition from the stored
// crashCause/restartPending/restartBackoff state without charging a duplicate
// crash or restart attempt, so a panic never wedges the engine in a non-live
// crash state.
func (p *enginePlugin) handleCrash(ctx context.Context, cause error) {
	if p.isRetiring() {
		// A retired generation must never start a respawn loop: tear down any
		// live epoch once and remain non-live until the manager exits.
		p.crashCause = nil
		p.restartPending = false
		p.restartBackoff = 0
		p.clearTimeoutPending()
		p.timeoutQuarantine = false
		p.stopStableTimer()
		p.stopHealthWatcher()
		p.setState(StateDead, ErrEngineRetired)
		p.clearEpoch()
		return
	}
	state := p.getState()
	if state != StateCrashed && state != StateRestarting {
		// Fresh crash: tear down the crashed generation exactly once and charge
		// it. Publish the non-live state (atomically clearing liveEpoch/client)
		// before killing the epoch's child so invariant P1 holds throughout.
		p.crashCause = cause
		p.restartPending = false
		p.restartBackoff = 0
		p.clearTimeoutPending()
		reason := crashReasonOf(cause)
		p.stopStableTimer()
		p.stopHealthWatcher()
		p.cfg.Metrics.EngineCrash(p.disc.Name, reason)
		p.setState(StateCrashed, cause)
		p.clearEpoch()
		p.log.Warn("engine crashed", "cause", cause, "reason", reason,
			"attempt", p.attempts+1, "max_attempts", len(p.cfg.Backoff))
	} else {
		// Re-entry after a contained panic inside handleCrash: clean up
		// idempotently without charging another crash or overwriting the cause.
		if p.crashCause == nil {
			p.crashCause = cause
		}
		if state == StateCrashed {
			p.stopStableTimer()
			p.stopHealthWatcher()
			p.clearEpoch()
		}
	}
	crashCause := p.crashCause
	if crashCause == nil {
		crashCause = cause
	}

	// Timeout-class causes (ADR-0022 §2.3) never consume the hard restart
	// budget and never enter terminal DEAD: enter/return to a recoverable DEAD
	// quarantine with a capped exponential cooldown. The decision is guarded
	// by timeoutPending so a contained panic resumes the same timeoutStreak
	// increment and timer.
	if isTimeoutCause(crashCause) {
		if !p.timeoutPending {
			p.timeoutStreak++
			p.timeoutDelay = p.healthTimeoutBackoff(p.timeoutStreak)
			p.timeoutCausePending = crashCause
			p.timeoutPending = true
		}
		tc := p.timeoutCausePending
		if tc == nil {
			tc = crashCause
		}
		p.enterTimeoutQuarantine(tc, p.timeoutDelay)
		p.clearTimeoutPending()
		p.timeoutQuarantine = true
		p.crashCause = nil
		return
	}

	// Decide the restart/DEAD outcome at most once. Persist restartPending and
	// restartBackoff before publishing RESTARTING so any later panic resumes
	// the same attempt instead of re-charging it.
	if !p.restartPending {
		if p.attempts >= len(p.cfg.Backoff) {
			// Budget exhausted → DEAD (recoverable quarantine or terminal; catalog
			// KEPT, §6, §7.6). Other engines keep serving.
			p.crashCause = nil
			p.restartPending = false
			p.restartBackoff = 0
			p.enterDead(crashCause)
			return
		}
		backoff := p.cfg.Backoff[p.attempts]
		p.restartBackoff = backoff
		p.restartPending = true
		p.attempts++
		p.cfg.Metrics.EngineRestartAttempt(p.disc.Name)
		p.cfg.Metrics.ObserveEngineBackoff(backoff)
		p.setState(StateRestarting, crashCause)
		p.log.Info("engine restarting after backoff",
			"attempt", p.attempts, "max_attempts", len(p.cfg.Backoff),
			"backoff_ms", backoff.Milliseconds(), "restart_in_ms", backoff.Milliseconds())
	} else if p.getState() != StateRestarting {
		// Resume after a panic between persisting the decision and publishing
		// RESTARTING (e.g. in a metric or log call): publish the state and log
		// without charging the attempt again.
		p.setState(StateRestarting, crashCause)
		p.log.Info("engine restarting after backoff",
			"attempt", p.attempts, "max_attempts", len(p.cfg.Backoff),
			"backoff_ms", p.restartBackoff.Milliseconds(), "restart_in_ms", p.restartBackoff.Milliseconds())
	}

	// Wait out the backoff WITHOUT blocking the manager from observing ctx
	// cancellation. We do not service new spawnReq during backoff (an engine
	// crash-looping should not be re-kicked); the parked waiters stay parked and
	// are woken by the respawn's READY/DEAD.
	timer := time.NewTimer(p.restartBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		p.restartPending = false
		p.restartBackoff = 0
		return
	case <-timer.C:
	}
	if p.isRetiring() {
		p.crashCause = nil
		p.restartPending = false
		p.restartBackoff = 0
		p.setState(StateDead, ErrEngineRetired)
		return
	}

	// The restart decision has been consumed; a panic inside respawn is a
	// failed restart attempt and enters handleCrash as a fresh spawn crash.
	p.restartPending = false
	p.restartBackoff = 0
	// Respawn. On failure here we treat it as another crash (the restart
	// attempt itself failed) and recurse the backoff via a synthetic crash, so
	// the budget is honoured exactly (5 attempts total). A load/handshake
	// timeout is timeout-class: it does not charge another hard attempt; it
	// enters a recoverable timeout quarantine with probeTimeoutBackoff.
	if err := p.respawn(ctx); err != nil {
		if isLoadTimeout(err) {
			p.timeoutStreak++
			delay := p.probeTimeoutBackoff(p.timeoutStreak)
			p.cfg.Metrics.EngineTimeoutFailure(p.disc.Name, "spawn")
			p.enterTimeoutQuarantine(spawnTimeoutCause(err), delay)
			p.timeoutQuarantine = true
			p.clearTimeoutPending()
			p.log.Warn("engine respawn timed out; quarantining",
				"timeout_streak", p.timeoutStreak,
				"backoff_ms", delay.Milliseconds(),
				"err", err)
			p.crashCause = nil
			return
		}
		p.handleCrash(ctx, fmt.Errorf("%w: %v", errCrashSpawn, err))
		return
	}
	p.crashCause = nil
}

// respawn relaunches the plugin after a crash (RESTARTING → HANDSHAKING →
// READY). A respawn FAILURE counts against the budget; a SUCCESS increments the
// successful-restart metric, arms the stability window and re-caches the
// catalog (§7.6 restart re-fetch). The attempt counter is NOT reset here unless
// StableResetAfter later fires.
func (p *enginePlugin) respawn(ctx context.Context) error {
	if p.isRetiring() {
		return ErrEngineRetired
	}
	p.setState(StateHandshaking, nil)
	p.pid.Store(0)
	ep := p.startEpoch()
	fence := &spawnFence{}
	ep.fence = fence
	onStarted := func(pid int) { p.onProcessStarted(fence, pid) }
	plan := p.cfg.clientConfigFor(p.disc, p.configPath, p.cfg.Logger, p.launcher, p.runtimePluginDir, onStarted, p.onSocketDir)
	gpClient := plugin.NewClient(plan.cfg)
	ep.gp = gpClient
	d, err := p.dispenseAndCatalog(ctx, gpClient)
	if err != nil {
		p.discardStagedEpoch()
		return err
	}
	if ctx.Err() != nil || p.isRetiring() {
		p.discardStagedEpoch()
		if p.isRetiring() {
			return ErrEngineRetired
		}
		return ctx.Err()
	}
	d.client.gen = ep.id
	ep.client = d.client
	p.startHealthWatcher()
	p.cfg.Metrics.EngineRestartOK(p.disc.Name)
	p.startStableTimer(ep.id)
	p.commitReady(ep, d.catalog, readyRespawn)
	p.log.Info("engine restarted and ready", "attempt", p.attempts,
		"max_attempts", len(p.cfg.Backoff))
	return nil
}

// teardownOnExit runs on manager return (supervisor shutdown) — the graceful
// drain→Shutdown→exit→kill sequence (SPEC_V2 §3 graceful shutdown). A never-
// spawned engine (no gpClient) is a no-op (§3 step 0: skip REGISTERED).
func (p *enginePlugin) teardownOnExit() {
	p.pendingSelfCrash = nil
	p.crashCause = nil
	p.restartPending = false
	p.restartBackoff = 0
	p.clearTimeoutPending()
	p.timeoutQuarantine = false
	p.stopStableTimer()
	p.stopRecoveryTimer()
	p.stopHealthWatcher()
	p.recoveryPhase = recoveryTerminal
	p.setDeadRecoverable(false)
	p.mu.RLock()
	client := p.client
	st := p.state
	p.mu.RUnlock()
	// Still publish the terminal shutdown state (clearing liveEpoch/client)
	// even when stopHealthWatcher already killed the child, so the engine gauge
	// does not stay READY/HANDSHAKING after supervisor shutdown.
	switch st {
	case StateDiscovered, StateHandshaking, StateReady, StateBusy, StateCrashed, StateRestarting, StateDead:
		p.setState(StateDead, errors.New("shutdown"))
	}
	// Step 3: Shutdown RPC so the plugin releases its TTS lib (§3 step 3),
	// bounded by ShutdownRPCTimeout and the supervisor Shutdown deadline.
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
	// Steps 4-5: bounded Kill + process-group SIGKILL of the current epoch's
	// child (including a staged/probe child never published as READY).
	p.clearEpoch()
	// Shutdown is not a "dead" state for the engine_dead gauge (contract §1.4)
	// and never leaves a pending-recovery gauge set, even with no client. A
	// superseded generation skips these shared per-engine gauges entirely.
	p.withCurrentPublication(func() {
		p.cfg.Metrics.EngineDead(p.disc.Name, false)
		p.cfg.Metrics.EngineRecoveryPending(p.disc.Name, false)
	})
}

// killClientBounded bounds go-plugin Kill by KillTimeout, logs/records a
// timeout, then best-effort SIGKILLs the child's process group (descendants).
// The caller owns detaching the client from epoch/published state so exactly
// one kill path runs per child. The attempt's fence is abandoned before the
// Kill wait so a cmd.Start that was blocked past the handshake timeout and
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
