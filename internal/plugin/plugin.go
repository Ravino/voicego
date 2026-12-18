package enginehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	plugin "github.com/hashicorp/go-plugin"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"voicego/internal/safego"
	enginev1 "voicego/pkg/api/engine/v1"
)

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
//	                 the manager on crashCh. Observed via healthDone.
type enginePlugin struct {
	disc Discovered
	load Load
	cfg  Config
	log  *slog.Logger

	// configPath is the [engines.<name>].config value handed to the plugin via
	// VOICEGO_PLUGIN_CONFIG (SPEC_V2 §4.6). The supervisor never opens it.
	configPath string

	// --- manager-owned (mutated ONLY by the manager goroutine) ---
	gpClient *plugin.Client // live go-plugin client; nil when not spawned
	client   *Client        // ergonomic wrapper over the dispensed gRPC client
	attempts int            // restart attempts since the last successful handshake

	// health watcher control (manager-owned):
	healthStop   chan struct{}      // closed by the manager to stop the health watcher
	healthDone   chan struct{}      // closed by the health watcher when it returns
	healthCancel context.CancelFunc // cancels an in-flight health Ping
	crashCh      chan error         // health watcher → manager: a crash was observed

	// --- request channels into the manager ---
	spawnReq  chan spawnRequest // EnsureReady / KickSpawn → manager
	managerWG *sync.WaitGroup   // supervisor's WaitGroup; manager calls Done

	// --- published snapshot (single-writer: manager; many readers) ---
	mu       sync.RWMutex
	state    State
	catalog  *Catalog       // last-known catalog; survives DEAD (§7.6)
	lastErr  error          // last spawn/crash error for logs + EnsureReady
	readyGen uint64         // bumped each time we reach READY (waiter wakeups)
	waiters  []chan waitRes // EnsureReady waiters parked until READY/DEAD/EXCLUDED

	panicStreak int // consecutive panicking manager steps (manager goroutine only)
}

// spawnRequest asks the manager to ensure the plugin is spawning/spawned. block
// distinguishes EnsureReady (block, waiter parked) from KickSpawn (fire and
// forget). For a blocking request the manager parks resp until terminal.
type spawnRequest struct {
	block bool
	resp  chan waitRes
}

// waitRes is delivered to a parked EnsureReady caller when the plugin reaches a
// terminal-for-this-call state.
type waitRes struct {
	client *Client
	err    error
}

func newEnginePlugin(d Discovered, load Load, configPath string, cfg Config, wg *sync.WaitGroup) *enginePlugin {
	initial := StateRegistered
	if load == LoadEager {
		// Eager engines are queued for boot spawn; they start REGISTERED too and
		// the supervisor's Boot kicks the spawn. Keeping the initial state
		// uniform simplifies the manager.
		initial = StateRegistered
	}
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
		state:     initial,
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

// setState publishes a new state (manager only). It wakes parked waiters when
// the state is terminal-for-EnsureReady (READY / DEAD / EXCLUDED).
func (p *enginePlugin) setState(s State, err error) {
	p.mu.Lock()
	prev := p.state
	p.state = s
	if err != nil {
		p.lastErr = err
	}
	var wake []chan waitRes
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

	if prev != s {
		p.log.Debug("state transition", "from", prev, "to", s)
	}
	for _, w := range wake {
		w <- p.resultFor(s, client, le)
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
		}
	}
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
	p.setState(StateDead, cause)
	p.stopHealthWatcher()
	if p.gpClient != nil {
		p.killBounded()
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
			req.resp <- waitRes{client: c}
		}
		return
	case StateDead:
		if req.block {
			req.resp <- p.resultFor(StateDead, nil, p.snapErr())
		}
		return
	case StateExcluded:
		if req.block {
			req.resp <- p.resultFor(StateExcluded, nil, p.snapErr())
		}
		return
	}

	// Park a blocking waiter so the spawn result wakes it (coalescing of
	// concurrent first SPEAKs onto a single spawn, §3.1).
	if req.block {
		p.mu.Lock()
		p.waiters = append(p.waiters, req.resp)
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

	cc := p.cfg.clientConfigFor(p.disc, p.configPath, p.log)
	gpClient := plugin.NewClient(cc)

	if err := p.dispenseAndCatalog(ctx, gpClient); err != nil {
		gpClient.Kill()
		p.log.Warn("engine spawn failed; excluding", "phase", spawnPhase(err), "err", err)
		p.setState(StateExcluded, err)
		return
	}

	p.gpClient = gpClient
	p.attempts = 0 // successful handshake resets the restart counter (§6)
	p.startHealthWatcher()
	p.setState(StateReady, nil)
	p.log.Info("engine ready", "voices", catalogVoiceCount(p.catalog))
}

// dispenseAndCatalog dials the plugin, runs GetInfo + version negotiation +
// ListLanguages + ListVoices + Validate, and caches the catalog snapshot
// (SPEC_V2 §3 steps 2-4, §7.1). On any failure it returns a *SpawnError and
// leaves gpClient for the caller to Kill.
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
	//   or is abandoned when hctx fires; gpClient.Kill by the caller unblocks a
	//   wedged Start. observed via resCh (buffered, never leaks a blocked send).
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
	// view, §7.6) and the live client. DefaultVoiceByLang is host-derived from
	// Voices (proto stays stable — see Catalog.DefaultVoiceByLang docs) so the
	// session cascade can answer the espeak-ng "client SET LANGUAGE=en but
	// catalog only has en-us / en-gb" case without dropping the request onto
	// the global DefaultVoice ("Russian").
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

// negotiateVersion enforces the §4.4 MAJOR rule: EngineInfo.protocol_version
// MUST equal the host's expected MAJOR (a mismatch that slipped past go-plugin's
// transport-level guard → EXCLUDED). The MINOR is graceful (effective minor =
// min(host, plugin)); the host simply uses min and ignores unknown fields, so a
// minor mismatch is not an error here. Name mismatch (binary <name> ≠
// EngineInfo.name) → EXCLUDED (§3 step 3).
func (p *enginePlugin) negotiateVersion(info *enginev1.EngineInfo) error {
	if info.GetProtocolVersion() != enginev1.ProtocolVersion {
		return fmt.Errorf("protocol MAJOR mismatch: host=%d plugin=%d",
			enginev1.ProtocolVersion, info.GetProtocolVersion())
	}
	if got := info.GetName(); got != p.disc.Name {
		return fmt.Errorf("engine name mismatch: binary=%q EngineInfo.name=%q", p.disc.Name, got)
	}
	if info.GetProtocolMinor() < enginev1.ProtocolMinor {
		p.log.Info("engine speaks older protocol minor; degrading features above its level",
			"host_minor", enginev1.ProtocolMinor, "plugin_minor", info.GetProtocolMinor())
	}
	return nil
}

// startHealthWatcher launches goroutine #2 (manager-only). It pings the plugin
// on a ticker; a failed ping (process crashed/wedged) sends one crash to the
// manager on crashCh. The manager stops it (via healthStop) before any restart
// or shutdown.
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
	crashCh := p.crashCh
	log := p.log

	go func() {
		defer close(done)
		defer pingCancel()
		defer safego.Recover(log, "plugin.health_watcher", func(v any) {
			select {
			case crashCh <- fmt.Errorf("health watcher panic: %v", v):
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
					case crashCh <- errors.New("plugin process exited"):
					case <-stop:
					}
					return
				}
				ctx, cancel := context.WithTimeout(pingCtx, pingTimeout)
				err := pingPlugin(ctx, gpClient)
				cancel()
				if err != nil {
					select {
					case crashCh <- fmt.Errorf("health ping failed: %w", err):
					case <-stop:
					}
					return
				}
			}
		}
	}()
}

// pingPlugin performs one bounded health check of the go-plugin process.
// go-plugin's ClientProtocol.Ping uses context.Background() and has no
// timeout, so a wedged plugin would hang the watcher forever; we call the
// plugin's gRPC health service directly with ctx when the protocol is gRPC
// (the only protocol voicego enables), and fall back to a bounded goroutine
// around Ping for any other ClientProtocol implementation.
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
	// One-shot ping goroutine. Owner: pingPlugin. Stop: proto.Ping returns or
	// ctx fires (the connection is killed by the caller on timeout); the
	// buffered channel means it never blocks on send.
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
			p.killBounded()
		}
		select {
		case <-p.healthDone:
		case <-time.After(wait):
			p.log.Warn("health watcher still running after plugin kill; abandoning wait",
				"timeout", wait)
		}
	}
	p.healthStop = nil
	p.healthDone = nil
	// Drain any crash the watcher raced in just before stopping so a stale
	// crash does not trigger a spurious restart after a clean shutdown.
	select {
	case <-p.crashCh:
	default:
	}
}

// handleCrash drives CRASHED → RESTARTING (backoff) → respawn, or → DEAD after
// the budget is exhausted (SPEC_V2 §6). Manager-only. Each crash increments the
// attempt counter; a successful respawn (in spawn) resets it.
func (p *enginePlugin) handleCrash(ctx context.Context, cause error) {
	p.stopHealthWatcher()
	if p.gpClient != nil {
		p.gpClient.Kill()
		p.gpClient = nil
	}
	p.mu.Lock()
	p.client = nil
	p.mu.Unlock()

	p.setState(StateCrashed, cause)
	p.log.Warn("engine crashed", "attempt", p.attempts+1, "cause", cause)

	if p.attempts >= len(p.cfg.Backoff) {
		// Budget exhausted → DEAD (critical line; removed from live routing set;
		// catalog KEPT, §6, §7.6). Other engines keep serving.
		p.log.Error("engine dead", "state", "dead", "attempts", p.attempts, "last_err", cause)
		p.setState(StateDead, cause)
		return
	}

	backoff := p.cfg.Backoff[p.attempts]
	p.attempts++
	p.setState(StateRestarting, cause)
	p.log.Info("engine restarting after backoff", "attempt", p.attempts, "backoff", backoff)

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
		// feed the failure back as the next crash on the same manager goroutine
		p.handleCrash(ctx, err)
	}
}

// respawn relaunches the plugin after a crash (RESTARTING → HANDSHAKING →
// READY). Unlike spawn (used for boot/first-use), a respawn FAILURE is a failed
// restart attempt (counts against the budget), not an EXCLUDED — so it returns
// the error to handleCrash rather than going EXCLUDED. A SUCCESS resets the
// attempt counter and re-caches the catalog (§7.6 restart re-fetch).
func (p *enginePlugin) respawn(ctx context.Context) error {
	p.setState(StateHandshaking, nil)
	cc := p.cfg.clientConfigFor(p.disc, p.configPath, p.log)
	gpClient := plugin.NewClient(cc)
	if err := p.dispenseAndCatalog(ctx, gpClient); err != nil {
		gpClient.Kill()
		return err
	}
	p.gpClient = gpClient
	p.attempts = 0
	p.startHealthWatcher()
	p.setState(StateReady, nil)
	p.log.Info("engine restarted and ready")
	return nil
}

// teardownOnExit runs on manager return (supervisor shutdown) — the graceful
// drain→Shutdown→exit→kill sequence (SPEC_V2 §3 graceful shutdown). A never-
// spawned engine (no gpClient) is a no-op (§3 step 0: skip REGISTERED).
func (p *enginePlugin) teardownOnExit() {
	p.stopHealthWatcher()
	if p.gpClient == nil {
		return
	}
	// Step 3: Shutdown RPC so the plugin releases its TTS lib (§3 step 3),
	// bounded by ShutdownRPCTimeout. (Step 1 "stop routing" and step 2 "drain"
	// are the dispatcher's responsibility in 4.4 — at 4.3 there is no dispatcher
	// driving SPEAK, so the supervisor goes straight to Shutdown + Kill. The
	// drain hook is in Supervisor.Shutdown.)
	p.mu.RLock()
	client := p.client
	p.mu.RUnlock()
	if client != nil {
		sctx, cancel := context.WithTimeout(context.Background(), p.cfg.ShutdownRPCTimeout)
		if err := client.Shutdown(sctx); err != nil && !errors.Is(err, io.EOF) {
			p.log.Debug("Shutdown RPC returned (continuing to Kill)", "err", err)
		}
		cancel()
	}
	// Steps 4-5: go-plugin Kill closes the connection and waits for the process
	// to exit; if it wedges past KillTimeout, force it. go-plugin's Kill is
	// synchronous, so we bound it on a watcher.
	p.killBounded()
	p.setState(StateDead, errors.New("shutdown"))
}

// killBounded calls go-plugin Kill() and bounds the wait by KillTimeout
// (SPEC_V2 §3 step 5: a wedged engine never blocks voicegod shutdown).
func (p *enginePlugin) killBounded() {
	gpClient := p.gpClient
	p.gpClient = nil
	done := make(chan struct{})
	// Goroutine: one-shot kill watcher.
	//   owner: killBounded. stop: Kill returns (always eventually; go-plugin
	//   SIGKILLs on its own KillTimeout). observed via done + the bounding
	//   select. If it overruns our KillTimeout we return and let it finish in
	//   the background — the process is being killed regardless.
	go func() {
		defer close(done)
		defer safego.Recover(p.log, "plugin.kill", nil)
		gpClient.Kill()
	}()
	select {
	case <-done:
	case <-time.After(p.cfg.KillTimeout):
		p.log.Warn("engine kill exceeded timeout; abandoning wait", "timeout", p.cfg.KillTimeout)
	}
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
