package enginehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/safego"
	enginev1 "voicego/pkg/api/engine/v1"
)

// EngineSpec is one engine the supervisor should manage, derived from
// voicegod.toml [engines.<name>] (SPEC_V2 §5.1). The supervisor matches Name
// against discovery; ConfigPath is forwarded to the plugin via
// VOICEGO_PLUGIN_CONFIG (§4.6) when non-empty and never opened by the host.
//
// Validate is the per-engine cascade policy (ADR-0007 §2.7): "" or "warn"
// (exclude-and-warn on failure, default) or "strict" (eager boot failure is
// fatal; a lazy engine's first-spawn failure logs ERROR but leaves the daemon
// running and fails that SPEAK). buildSupervisorSpecs populates it from the
// config entry.
type EngineSpec struct {
	Name       string
	Load       Load
	ConfigPath string
	Validate   string

	// Additive metadata used by the runtime-status/reconcile layer (W5a).
	// Legacy Boot still forwards ConfigPath unchanged and does not stage
	// ConfigBytes; reconciled generations use DesiredEngine instead.
	ConfigBytes  []byte
	OutputModule string
	Fingerprint  string
}

// Supervisor manages the set of engine plugins: discovery, the per-plugin
// lifecycle (SPEC_V2 §3), crash/restart (§6), and graceful shutdown (§3). It is
// the host-side façade the dispatcher (4.4) drives. At 4.3 it is exercised
// standalone against the stub engine.
//
// Lifecycle: New → Boot(ctx) (spawns eager engines, registers lazy ones) →
// {KickSpawn, EnsureReady, Catalog reads} during operation → Shutdown(ctx)
// (graceful drain → Shutdown RPC → exit → kill, §3).
type Supervisor struct {
	cfg Config
	log *slog.Logger

	// ctx/cancel scope every plugin manager goroutine. Cancelled by Shutdown.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // joins all manager goroutines at Shutdown

	launcher           *procLauncher
	runtimePluginDir   string   // plugin socket TempDir (shared if lock owner, else isolated)
	isolatedRuntimeDir string   // non-empty iff runtimePluginDir is per-owner isolated
	runtimeLock        *os.File // exclusive ownership lock for the shared runtime dir (nil if busy)
	socketDirs         *socketDirTracker
	shutdownInfo       *shutdownState

	mu      sync.RWMutex
	plugins map[string]*enginePlugin // by <name>
	closed  bool

	// publishMu serializes per-engine state/metrics publication against
	// reconcile Commit map swaps (lock order: publishMu -> mu). Only the
	// current generation in plugins[name] may write the shared per-engine
	// state gauges, so a staged or retired generation can never overwrite its
	// replacement's metrics.
	publishMu sync.Mutex

	// retired tracks generations handed to background Retire so shutdown
	// timeout kills/kill-abandoned checks include them. Guarded by mu.
	retired map[*enginePlugin]struct{}
	// generations tracks every supervisor-owned generation (current, staged
	// during Prepare, and retired) so shutdown timeout kills cover staged
	// processes too. Guarded by mu.
	generations map[*enginePlugin]struct{}
	// snapshot is the last committed immutable directory view (nil until a
	// reconcile Commit). Guarded by mu.
	snapshot *DirectorySnapshot
	// recovery is the latest live-reload recovery policy applied to every
	// generation. Nil until the first UpdateRecoveryPolicy (boot uses s.cfg).
	recovery atomic.Pointer[recoveryPolicy]
}

// New builds a Supervisor for the given specs, discovering each spec's binary on
// the search path (SPEC_V2 §4.1). A spec with no discovered binary is an error
// (the operator enabled an engine that is not installed). Duplicate-in-dir
// discovery errors (§5.3) surface here. New does NOT spawn anything; call Boot.
func New(cfg Config, pluginDir string, specs []EngineSpec) (*Supervisor, error) {
	cfg = cfg.withDefaults()
	report, err := DiscoverWithReport(pluginDir, cfg.Logger)
	if err != nil {
		return nil, fmt.Errorf("engine discovery: %w", err)
	}
	discovered := report.Engines
	if len(report.Shadowed) > 0 {
		names := make([]string, 0, len(report.Shadowed))
		for name := range report.Shadowed {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			winner := discovered[name]
			for _, shadowed := range report.Shadowed[name] {
				cfg.Logger.Warn("engine binary shadowed by earlier search dir",
					"engine", name, "winner", winner.Path, "winner_dir", winner.Dir, "shadowed", shadowed)
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	runtimeDir, err := resolveRuntimePluginDir(cfg.RuntimeBase)
	if err != nil {
		cancel()
		return nil, err
	}
	runtimeLock, owned, err := acquireRuntimeLock(runtimeDir)
	if err != nil {
		cancel()
		return nil, err
	}
	isolatedDir := ""
	if !owned {
		runtimeLock = nil
		// Shared runtime dir is owned by another live instance. Use a private
		// per-owner path so a later lock holder cannot reap our live socket
		// dirs; stale reaping is disabled for this instance.
		isolated, ierr := resolveIsolatedRuntimePluginDir(runtimeDir)
		if ierr != nil {
			cancel()
			return nil, ierr
		}
		isolatedDir = isolated
		cfg.Logger.Debug("plugin runtime dir lock busy; using isolated runtime dir and disabling stale reaping",
			"shared_dir", runtimeDir, "dir", isolated)
		runtimeDir = isolated
	}
	launcher := newProcLauncher()
	socketDirs := newSocketDirTracker()
	shutInfo := &shutdownState{}
	s := &Supervisor{
		cfg:                cfg,
		log:                cfg.Logger,
		ctx:                ctx,
		cancel:             cancel,
		launcher:           launcher,
		runtimePluginDir:   runtimeDir,
		isolatedRuntimeDir: isolatedDir,
		runtimeLock:        runtimeLock,
		socketDirs:         socketDirs,
		shutdownInfo:       shutInfo,
		plugins:            make(map[string]*enginePlugin, len(specs)),
		retired:            make(map[*enginePlugin]struct{}),
		generations:        make(map[*enginePlugin]struct{}, len(specs)),
	}

	for _, spec := range specs {
		d, ok := discovered[spec.Name]
		if !ok {
			cancel()
			launcher.close()
			releaseRuntimeLock(runtimeLock)
			if isolatedDir != "" {
				_ = os.RemoveAll(isolatedDir)
			}
			return nil, fmt.Errorf("engine %q enabled but no binary %s%s found on search path",
				spec.Name, binaryPrefix, spec.Name)
		}
		p := newEnginePlugin(d, spec.Load, spec.ConfigPath, cfg, &s.wg)
		p.owner = s
		p.strict = spec.Validate == ValidatePolicyStrict
		p.launcher = launcher
		p.runtimePluginDir = runtimeDir
		p.socketDirs = socketDirs
		p.shutdownInfo = shutInfo
		p.outputModule = spec.OutputModule
		if spec.Fingerprint != "" {
			p.fingerprint = spec.Fingerprint
		} else {
			p.fingerprint = ComputeEngineFingerprint(DesiredEngine{
				Name: spec.Name, Load: spec.Load, Validate: ValidateMode(spec.Validate),
				ConfigPath: spec.ConfigPath, ConfigBytes: spec.ConfigBytes,
				OutputModule: spec.OutputModule, Binary: d,
			})
		}
		s.plugins[spec.Name] = p
		s.generations[p] = struct{}{}
	}
	return s, nil
}

// startManager launches p's manager under a child context derived from parent
// and tracks it in s.wg. Add and the closed check happen under s.mu so Shutdown
// cannot race WaitGroup.Add. It records the generation cancel func so Retire can
// stop this generation independently of supervisor shutdown.
func (s *Supervisor) startManager(p *enginePlugin, parent context.Context) error {
	if parent == nil {
		parent = s.ctx
	}
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		return ErrSupervisorClosed
	}
	// Publish the generation cancel only after the closed check and WaitGroup
	// Add succeeded: a rejected start must not look manager-started to cleanup.
	p.setManagerCancel(cancel)
	s.wg.Add(1)
	s.mu.Unlock()
	// Outer panic boundary for the manager goroutine (R7): protect() contains
	// panics in individual manager steps, but loop prelude work and the
	// deferred teardownOnExit still run outside it. Recover catches both.
	safego.Go(p.log, "plugin.manage", func() { p.manage(ctx) })
	return nil
}

// Boot starts every plugin's manager goroutine, eagerly spawning load="eager"
// engines (blocking until each reaches READY or EXCLUDED) and merely registering
// load="lazy" engines (SPEC_V2 §3, §3.1). Boot enforces the zero-engines-fatal
// rule (D-V2-3, §5.3): if, after eager spawn, NO engine is available (every
// eager engine EXCLUDED and there are no lazy engines that could later serve),
// Boot returns an error so voicegod refuses to start a server that can never
// speak.
//
// Eager spawns run in PARALLEL (SPEC_V2 §7.1 "in parallel"); Boot waits for all.
func (s *Supervisor) Boot(ctx context.Context) error {
	s.mu.RLock()
	plugins := make([]*enginePlugin, 0, len(s.plugins))
	for _, p := range s.plugins {
		plugins = append(plugins, p)
	}
	s.mu.RUnlock()

	// Start all manager goroutines first so spawn requests have a receiver.
	for _, p := range plugins {
		if err := s.startManager(p, s.ctx); err != nil {
			s.teardownAfterBootFailure(ctx)
			return err
		}
	}

	// Eager spawn in parallel; collect outcomes. Under validate=strict any
	// enabled engine that fails spawn/handshake/negotiate/Validate is fatal at
	// boot (ADR-0007 §2.7); under warn it is exclude-and-warn (D-V2-3).
	var bootWG sync.WaitGroup
	var strictMu sync.Mutex
	var strictFailures []string
	// bootReachedReady records engines that actually reached READY during this
	// Boot. A warmup-time crash may move one to CRASHED/RESTARTING/HANDSHAKING
	// before the zero-engines check below; only such previously-ready,
	// actively-restarting engines count as boot-usable (never a never-ready
	// engine stuck in a transient state).
	bootReachedReady := make([]bool, len(plugins))
	for i, p := range plugins {
		if p.load != LoadEager {
			p.log.Info("engine registered (lazy); will spawn on first use")
			continue
		}
		bootWG.Add(1)
		go func(i int, p *enginePlugin) {
			defer bootWG.Done()
			defer safego.Recover(p.log, "plugin.eager_boot", nil)
			client, err := s.ensureReadyOn(ctx, p)
			if err != nil {
				if p.strict {
					p.log.Error("eager engine failed boot under validate=strict", "err", err)
					strictMu.Lock()
					strictFailures = append(strictFailures, fmt.Sprintf("engine %q: %v", p.disc.Name, err))
					strictMu.Unlock()
					return
				}
				// Eager failure is warn-and-quarantine/exclude (D-V2-3,
				// ADR-0022 §2.3): a timeout-class spawn failure leaves the
				// engine DEAD(recoverable) with a timer armed, while permanent
				// failures are EXCLUDED. Logged there; nothing fatal yet.
				if p.getState() == StateDead {
					p.log.Warn("eager engine failed boot; quarantined for recovery", "err", err)
				} else {
					p.log.Warn("eager engine failed boot; excluded", "err", err)
				}
				return
			}
			bootReachedReady[i] = client != nil
			// Eager engines pay the cold-load NOW (boot) rather than on the first
			// user keypress: rhvoice voice-data lazy-load ~192ms, piper
			// onnxruntime handle open ~1.1s, espeak-ng/espeak ~few ms. The fix
			// drives the existing Synthesize RPC with an empty voice — each
			// plugin's engine.go falls back to its TOML default_voice (verified
			// in cmd/voicego-engine-{piper,rhvoice,espeak,espeak-ng}/engine.go),
			// which loads the handle. Lazy engines are NOT warmed (cold by
			// design — spawn at first SPEAK).
			//
			// Warmup is an OPTIMISATION, not a correctness invariant: a failure
			// here WARN-logs and the engine stays READY (it will pay the cold-
			// load at first user SPEAK, matching the pre-warmup behaviour).
			s.warmup(ctx, p, client)
		}(i, p)
	}
	bootWG.Wait()

	if len(strictFailures) > 0 {
		s.teardownAfterBootFailure(ctx)
		sort.Strings(strictFailures)
		return fmt.Errorf("validate=strict: %d engine(s) failed boot: %s",
			len(strictFailures), strings.Join(strictFailures, "; "))
	}

	if !s.bootUsable(plugins, bootReachedReady) {
		// No engine can ever serve → boot FATAL (D-V2-3, §5.3). Tear down.
		s.teardownAfterBootFailure(ctx)
		return fmt.Errorf("no engine available after boot: voicegod cannot start with zero engines")
	}
	return nil
}

// teardownAfterBootFailure fences new child starts, cancels every manager,
// waits for them, and closes the launcher/reaps runtime resources so a failed
// Boot does not leak plugin processes or the runtime-dir lock.
func (s *Supervisor) teardownAfterBootFailure(ctx context.Context) {
	s.shutdownInfo.markStopping()
	s.cancel()
	s.wg.Wait()
	if ctx == nil {
		ctx = context.Background()
	}
	closeCtx, cancelClose := context.WithTimeout(ctx, s.cfg.KillTimeout)
	closeErr := s.launcher.closeContext(closeCtx)
	cancelClose()
	if closeErr != nil {
		s.killAllProcessGroups()
		s.log.Warn("supervisor boot cleanup: launcher did not stop within timeout", "err", closeErr)
		go func() {
			<-s.launcher.done
			if !s.anyKillAbandoned() {
				s.socketDirs.cleanup()
				s.cleanupIsolatedRuntimeDir()
			}
			s.releaseRuntimeResources()
		}()
		return
	}
	if !s.anyKillAbandoned() {
		s.socketDirs.cleanup()
		s.cleanupIsolatedRuntimeDir()
	}
	s.releaseRuntimeResources()
}

// warmupTimeout bounds an individual engine warmup. Piper's onnxruntime cold-
// load is ~1.1s; 30s leaves wide headroom for slower hosts. If the warmup
// exceeds this, we abandon it (WARN-log) and the engine stays READY — it will
// pay the cold-load at first user SPEAK, matching the pre-warmup behaviour.
const warmupTimeout = 30 * time.Second

// warmup triggers the engine's cold-load by driving the existing Synthesize
// RPC with an empty voice (the plugin falls back to its TOML default_voice)
// and a short text, then DISCARDS every PCM chunk. The first call pays the
// engine's real cold-load (voice-data load / model handle open); subsequent
// SPEAKs from real clients reuse the now-warm handle.
//
// Concurrency: called from Boot's per-engine bootWG goroutine, sequentially
// AFTER ensureReadyOn returns the *Client. The plugin is READY; this synth
// goes through normal gRPC like any other Synthesize call.
//
// Error handling: every failure path WARN-logs and returns. We do NOT
// transition the engine state, kill it, or signal Boot — a warmup failure is
// recoverable at first user SPEAK (the user pays the cold-load instead of
// boot doing it).
func (s *Supervisor) warmup(ctx context.Context, p *enginePlugin, client *Client) {
	wctx, cancel := context.WithTimeout(ctx, warmupTimeout)
	defer cancel()

	start := time.Now()
	req := &enginev1.SynthRequest{
		Text:        "warmup",
		Voice:       "", // plugin resolves to its TOML default_voice (verified in each engine.go)
		UtteranceId: "warmup-" + p.disc.Name,
	}
	stream, err := client.Synthesize(wctx, req)
	if err != nil {
		p.log.Warn("engine warmup synth start failed; engine stays READY (will pay cold-load at first SPEAK)",
			"err", err, "duration", time.Since(start))
		return
	}

	// Drain the stream to EOF, discarding every chunk. The PCM bytes are owned
	// by the gRPC codec; letting Recv return drops them on the floor (no
	// per-chunk allocation in this function — the discard is "do nothing with
	// the returned chunk").
	for {
		_, rerr := stream.Recv()
		if rerr == nil {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			// p.log already carries engine=<name> via cfg.Logger.With (plugin.go).
			p.log.Info("engine warmed", "duration", time.Since(start))
			return
		}
		// Non-EOF: WARN-log; engine stays READY.
		p.log.Warn("engine warmup synth failed mid-stream; engine stays READY (will pay cold-load at first SPEAK)",
			"err", rerr, "duration", time.Since(start))
		return
	}
}

// warmupChecked is the error-returning form of warmup used by reconcile
// Prepare. It drives the same Synthesize(warmup) request and drains it to EOF;
// any RPC start error, non-EOF stream error, or timeout is returned so Prepare
// can apply validate=strict (abort) / validate=warn (exclude) policy. Boot's
// legacy warmup remains warn-only.
func (s *Supervisor) warmupChecked(ctx context.Context, p *enginePlugin, client *Client) error {
	wctx, cancel := context.WithTimeout(ctx, warmupTimeout)
	defer cancel()

	start := time.Now()
	req := &enginev1.SynthRequest{
		Text:        "warmup",
		Voice:       "", // plugin resolves to its TOML default_voice
		UtteranceId: "warmup-" + p.disc.Name,
	}
	stream, err := client.Synthesize(wctx, req)
	if err != nil {
		return fmt.Errorf("warmup synth start: %w", err)
	}
	for {
		_, rerr := stream.Recv()
		if rerr == nil {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			p.log.Info("engine warmed", "duration", time.Since(start))
			return nil
		}
		return fmt.Errorf("warmup synth stream: %w", rerr)
	}
}

// anyAvailable reports whether at least one engine can serve now or later: a
// READY/BUSY engine, or a lazy engine still REGISTERED (it may yet spawn). A
// DEAD/EXCLUDED engine does not count (SPEC_V2 §5.3, D-V2-3).
func (s *Supervisor) anyAvailable() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, p := range s.plugins {
		switch p.getState() {
		case StateReady, StateBusy:
			return true
		case StateRegistered:
			if p.load == LoadLazy {
				return true
			}
		}
	}
	return false
}

// bootUsable reports whether the supervisor can start serving after Boot
// (ADR-0022 §2.3): any engine is READY/BUSY, any lazy engine is still
// REGISTERED (may spawn later), any engine is DEAD with recovery pending
// (timeout quarantine armed), or an engine that reached READY during this Boot
// is in a non-live lifecycle state after a warmup-time crash (it is actively
// restarting under its hard budget). All-EXCLUDED, terminal DEAD, and any
// never-ready engine in a transient state are not usable, so zero usable
// engines remain boot-fatal.
func (s *Supervisor) bootUsable(plugins []*enginePlugin, bootReachedReady []bool) bool {
	for i, p := range plugins {
		switch p.getState() {
		case StateReady, StateBusy:
			return true
		case StateCrashed, StateRestarting, StateHandshaking, StateDiscovered:
			if i < len(bootReachedReady) && bootReachedReady[i] {
				return true
			}
		case StateRegistered:
			if p.load == LoadLazy {
				return true
			}
		case StateDead:
			if p.isDeadRecoverable() {
				return true
			}
		}
	}
	return false
}

// KickSpawn triggers a NON-BLOCKING background spawn of a lazy engine (SPEC_V2
// §3.1) — the primitive the FROZEN 216-instant SET OUTPUT_MODULE path uses (the
// #2 ruling): SET returns 216 immediately and kicks this so the cold start
// overlaps the gap before the first SPEAK. It returns immediately; the spawn
// proceeds on the plugin's manager goroutine. A no-op if the engine is already
// spawned/spawning/terminal. Returns ErrUnknownEngine for an unknown name.
func (s *Supervisor) KickSpawn(name string) error {
	p, err := s.lookup(name)
	if err != nil {
		return err
	}
	return s.kickSpawnOn(p)
}

// kickSpawnOn is the generation-targeted KickSpawn primitive shared by the
// live supervisor and immutable DirectorySnapshot views.
func (s *Supervisor) kickSpawnOn(p *enginePlugin) error {
	if p.isRetiring() {
		return fmt.Errorf("%w: %q", ErrEngineRetired, p.disc.Name)
	}
	select {
	case <-s.ctx.Done():
		return ErrSupervisorClosed
	default:
	}
	// DEAD (including quarantine/probing) and EXCLUDED are no-ops: only the
	// manager's recovery timer may probe a DEAD engine, and request storms must
	// not trigger spawn storms (ADR-0014 §2.1).
	switch p.getState() {
	case StateDead, StateExcluded:
		return nil
	}
	// Non-blocking, coalescing send. spawnReq has capacity 1, so this never
	// waits for the manager goroutine (which may be busy in a handshake or in
	// restart backoff). If the buffer is already occupied a kick/EnsureReady
	// is pending and that request will drive the spawn.
	select {
	case p.spawnReq <- spawnRequest{block: false}:
	default:
	}
	return nil
}

// RestartOnWedge signals the manager goroutine of `name` to treat the live
// engine generation as crashed and restart its subprocess. Used by the
// dispatcher's BUG 2 bounded-Recv fix (2026-06-05) when stream.Recv exceeds the
// per-chunk deadline. It carries no client identity, so it can only target
// the currently live generation: while DEAD, EXCLUDED, REGISTERED,
// HANDSHAKING, RESTARTING or CRASHED it is a no-op (no crash queued, no budget
// charged). Prefer RestartOnWedgeClient, which fences the signal to the
// timed-out client's generation.
//
// Non-blocking: the epoch's crash mailbox is cap=1 and the send selects with
// default so a wedge storm cannot back up here. Returns ErrUnknownEngine for an
// unknown name, ErrSupervisorClosed if the supervisor is shutting down.
func (s *Supervisor) RestartOnWedge(name string) error {
	p, err := s.lookup(name)
	if err != nil {
		return err
	}
	select {
	case <-s.ctx.Done():
		return ErrSupervisorClosed
	default:
	}
	p.mu.RLock()
	st := p.state
	ep := p.liveEpoch
	gen := p.gen
	p.mu.RUnlock()
	if !isLiveState(st) || ep == nil {
		s.log.Debug("supervisor: restart-on-wedge ignored (no live generation)",
			slog.String("engine", name),
			slog.String("cause", "wedge"),
			slog.String("source", "dispatcher_wedge"),
			slog.String("reason", wedgeIgnoreReason(st)),
			slog.Uint64("current_gen", gen))
		return nil
	}
	return s.sendWedge(name, ep)
}

// RestartOnWedgeClient is the generation-identifying wedge signal: it acts
// only if client is the supervisor's current live client for name. A late
// timeout from a previous generation (crashed, respawned or recovered) is
// dropped without enqueueing a crash or charging the crash/recovery budget.
// Returns ErrUnknownEngine/ErrSupervisorClosed as RestartOnWedge does.
func (s *Supervisor) RestartOnWedgeClient(name string, client *Client) error {
	p, err := s.lookup(name)
	if err != nil {
		return err
	}
	select {
	case <-s.ctx.Done():
		return ErrSupervisorClosed
	default:
	}
	var clientGen uint64
	if client != nil {
		clientGen = client.gen
	}
	p.mu.RLock()
	st := p.state
	ep := p.liveEpoch
	gen := p.gen
	match := client != nil && isLiveState(st) && ep != nil && ep.client == client
	p.mu.RUnlock()
	if !match {
		reason := "stale_client"
		if !isLiveState(st) || ep == nil {
			reason = wedgeIgnoreReason(st)
		}
		s.log.Debug("supervisor: restart-on-wedge ignored (stale or non-live client)",
			slog.String("engine", name),
			slog.String("cause", "wedge"),
			slog.String("source", "dispatcher_wedge"),
			slog.String("reason", reason),
			slog.Uint64("client_gen", clientGen),
			slog.Uint64("current_gen", gen))
		return nil
	}
	return s.sendWedge(name, ep)
}

func wedgeIgnoreReason(st State) string {
	switch st {
	case StateDead:
		return "dead"
	case StateExcluded:
		return "excluded"
	default:
		return "no_live_generation"
	}
}

// sendWedge enqueues one fenced wedge crash on ep's per-generation mailbox.
// ep.id and ep.crashCh are immutable once created, so the send is safe after
// unlocking; if the epoch detached meanwhile the write lands on a detached
// channel that is never read again. Non-blocking.
func (s *Supervisor) sendWedge(name string, ep *genEpoch) error {
	cause := fmt.Errorf("%w: stream.Recv exceeded deadline", errCrashWedge)
	select {
	case ep.crashCh <- crashEvent{gen: ep.id, cause: cause}:
		s.log.Warn("supervisor: restart-on-wedge requested",
			slog.String("engine", name),
			slog.String("cause", "wedge"),
			slog.String("source", "dispatcher_wedge"))
	default:
		// Mailbox full → a crash is already queued for this generation.
		s.log.Debug("supervisor: restart-on-wedge dropped (crash already queued)",
			slog.String("engine", name),
			slog.String("cause", "wedge"),
			slog.String("source", "dispatcher_wedge"))
	}
	return nil
}

// EnsureReady BLOCKS until the named engine is READY (returning its *Client) or
// is terminal (returning ErrEngineDead / ErrEngineExcluded), or ctx is done
// (SPEC_V2 §3.1) — the primitive the SPEAK path uses (the #2 ruling). For a
// not-yet-spawned lazy engine it triggers the spawn and waits; concurrent
// EnsureReady calls coalesce onto the single spawn (§3.1, no thundering herd).
// For a DEAD engine it returns ErrEngineDead immediately (the dispatcher maps it
// to 503, §1.6, §6).
func (s *Supervisor) EnsureReady(ctx context.Context, name string) (*Client, error) {
	p, err := s.lookup(name)
	if err != nil {
		return nil, err
	}
	return s.ensureReadyOn(ctx, p)
}

// deadOrExcludedErr reads the published dead/excluded state and returns the
// wrapped sentinel error without going through the manager request channel, so
// EnsureReady fails fast while an engine is quarantined/probing or excluded.
func (p *enginePlugin) deadOrExcludedErr() error {
	if p.isRetiring() {
		return fmt.Errorf("%w: %q", ErrEngineRetired, p.disc.Name)
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.retiring.Load() {
		return fmt.Errorf("%w: %q", ErrEngineRetired, p.disc.Name)
	}
	switch p.state {
	case StateDead:
		if p.lastErr == nil {
			return ErrEngineDead
		}
		return fmt.Errorf("%w: %w", ErrEngineDead, p.lastErr)
	case StateExcluded:
		if p.lastErr == nil {
			return ErrEngineExcluded
		}
		return fmt.Errorf("%w: %w", ErrEngineExcluded, p.lastErr)
	default:
		return nil
	}
}

func (s *Supervisor) ensureReadyOn(ctx context.Context, p *enginePlugin) (*Client, error) {
	if err := p.deadOrExcludedErr(); err != nil {
		return nil, err
	}
	if p.isRetiring() {
		return nil, fmt.Errorf("%w: %q", ErrEngineRetired, p.disc.Name)
	}
	resp := make(chan waitRes, 1)
	select {
	case p.spawnReq <- spawnRequest{block: true, ctx: ctx, resp: resp}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, ErrSupervisorClosed
	}
	select {
	case res := <-resp:
		if p.isRetiring() {
			return nil, fmt.Errorf("%w: %q", ErrEngineRetired, p.disc.Name)
		}
		return res.client, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, ErrSupervisorClosed
	}
}

// State returns the current lifecycle state of the named engine (SPEC_V2 §3),
// for tests/diagnostics. Returns false for an unknown name.
func (s *Supervisor) State(name string) (State, bool) {
	p, err := s.lookup(name)
	if err != nil {
		return 0, false
	}
	return p.getState(), true
}

// ClientAlive reports whether client is still the live client of the named
// engine and the engine has not crashed/restarted/terminated. Used by the
// dispatcher when resuming a paused stream to detect an engine crash whose
// gRPC stream error is still hidden behind buffered chunks (ADR-0008 §2.4).
func (s *Supervisor) ClientAlive(name string, client *Client) bool {
	if s == nil || client == nil {
		return false
	}
	p, err := s.lookup(name)
	if err != nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return isLiveState(p.state) && p.liveEpoch != nil && p.liveEpoch.client == client
}

// Catalog returns the cached catalog snapshot for the named engine (SPEC_V2
// §7.6) — what the SSIP X-/LIST verbs read in 4.11. nil for a never-spawned
// lazy engine (§7.7); the last-known catalog for a DEAD engine (D-V2-5).
func (s *Supervisor) Catalog(name string) (*Catalog, bool) {
	p, err := s.lookup(name)
	if err != nil {
		return nil, false
	}
	return p.getCatalog(), true
}

// Engines returns the managed engine names, sorted, for X-ENGINES/LIST
// OUTPUT_MODULES aggregation (SPEC_V2 §7.2, §7.7 — a lazy engine is listed from
// boot).
func (s *Supervisor) Engines() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.plugins))
	for name, p := range s.plugins {
		// Listed engine directory excludes EXCLUDED generations (ADR-0017
		// §2.6/§7.4); State(name) and AllEngines still expose them.
		if p.getState() == StateExcluded {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// AllEngines returns every name in the current map, including EXCLUDED
// markers, sorted. Used by diagnostics/status writers that must report hidden
// generations without changing the listed directory contract of Engines().
func (s *Supervisor) AllEngines() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.plugins))
	for name := range s.plugins {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *Supervisor) lookup(name string) (*enginePlugin, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrSupervisorClosed
	}
	p, ok := s.plugins[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownEngine, name)
	}
	return p, nil
}

// healthyContrib reports whether this engine contributes a healthy signal to
// the systemd watchdog predicate (ADR-0014 §1.5): live/spawning/restarting
// states, lazy REGISTERED, or DEAD with recovery pending (quarantined/probing).
func (p *enginePlugin) healthyContrib() bool {
	p.mu.RLock()
	st, recoverable := p.state, p.deadRecoverable
	p.mu.RUnlock()
	switch st {
	case StateReady, StateBusy, StateHandshaking, StateRestarting, StateDiscovered:
		return true
	case StateRegistered:
		return p.load == LoadLazy
	case StateDead:
		return recoverable
	default:
		return false
	}
}

// Healthy reports whether the supervisor is running and at least one engine
// is healthy: READY/BUSY/HANDSHAKING/RESTARTING/DISCOVERED, lazy REGISTERED, or
// DEAD with recovery pending (quarantined/probing). Terminal DEAD and EXCLUDED
// are unhealthy. This is the engine-availability diagnostic matrix preserved
// from ADR-0014 §1.5; since ADR-0022 §2.4 it is no longer the systemd watchdog
// predicate (that uses Alive()). A closed supervisor is never healthy.
func (s *Supervisor) Healthy() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	closed := s.closed
	plugins := make([]*enginePlugin, 0, len(s.plugins))
	for _, p := range s.plugins {
		plugins = append(plugins, p)
	}
	s.mu.RUnlock()
	if closed || len(plugins) == 0 {
		return false
	}
	for _, p := range plugins {
		if p.healthyContrib() {
			return true
		}
	}
	return false
}

// Alive reports supervisor process liveness for the systemd watchdog predicate
// (ADR-0022 §2.4): true while the supervisor has not begun shutdown,
// independent of engine states (terminal DEAD/EXCLUDED no longer withholds the
// keepalive). A nil or closed supervisor is not alive.
func (s *Supervisor) Alive() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	return !closed
}

// Shutdown gracefully stops all plugins (SPEC_V2 §3 graceful shutdown). It
// cancels the supervisor ctx, which makes every manager goroutine run its
// teardownOnExit (Shutdown RPC → Kill, bounded by the configured timeouts), and
// waits for them all to exit. Shutdown across plugins is parallel (each manager
// drains independently); Shutdown returns when all reach exit-or-killed or
// shutCtx is done. Idempotent.
//
// NOTE (4.3 scope): steps 1-2 of §3 (stop routing + drain in-flight SPEAK) are
// the dispatcher's responsibility (4.4). At 4.3 there is no dispatcher issuing
// SPEAK, so Shutdown goes straight to per-plugin Shutdown-RPC + Kill. The drain
// deadline (DrainTimeout) is honoured as the upper bound on the whole teardown.
func (s *Supervisor) Shutdown(shutCtx context.Context) error {
	if shutCtx == nil {
		shutCtx = context.Background()
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	if dl, ok := shutCtx.Deadline(); ok {
		s.shutdownInfo.setDeadline(dl)
	}
	// Fence new process starts before any pid snapshot: from this point on a
	// late onStarted callback kills its child immediately and the launcher
	// rejects new submissions.
	s.shutdownInfo.markStopping()
	s.cancel() // every manager observes ctx.Done() → teardownOnExit

	done := make(chan struct{})
	// Goroutine: one-shot WaitGroup joiner so Shutdown can honour shutCtx.
	//   owner: Shutdown. stop: s.wg drops to zero (all managers returned).
	//   observed via done + the select below.
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		// Bound the launcher join by the caller deadline: a manager may have
		// exited while its launcher task is still stuck in a slow cmd.Start.
		if err := s.launcher.closeContext(shutCtx); err != nil {
			s.killAllProcessGroups()
			s.log.Warn("supervisor shutdown: launcher did not stop within deadline", "err", err)
			// Managers are done; keep the runtime-dir ownership lock until the
			// stuck launcher task finishes so a sibling cannot reap a dir still
			// referenced by that start path.
			go func() {
				<-s.launcher.done
				if !s.anyKillAbandoned() {
					s.socketDirs.cleanup()
					s.cleanupIsolatedRuntimeDir()
				}
				s.releaseRuntimeResources()
			}()
			return err
		}
		if s.anyKillAbandoned() {
			// A Kill goroutine was abandoned; leave its plugin-dir for the next
			// startup reap (§1.6).
			s.log.Warn("supervisor shutdown left abandoned plugin runtime dir for next-startup reap")
		} else {
			s.socketDirs.cleanup()
			s.cleanupIsolatedRuntimeDir()
		}
		s.releaseRuntimeResources()
		s.log.Info("supervisor shutdown complete")
		return nil
	case <-shutCtx.Done():
		// I-P1: no engine process group may outlive Shutdown's return. Fence new
		// starts first, then take a fresh pid snapshot and SIGKILL every live
		// engine process group. A launcher task that completes after this
		// snapshot observes the stopping flag in onProcessStarted and kills the
		// late child itself.
		s.launcher.requestStop()
		s.killAllProcessGroups()
		// Keep the runtime-dir ownership lock while managers (and their live
		// plugin socket dirs) are still winding down in the background; release
		// it as soon as they and the launcher finish. On daemon exit the fd
		// closes with the process.
		go func() {
			<-done
			<-s.launcher.done
			if !s.anyKillAbandoned() {
				s.socketDirs.cleanup()
				s.cleanupIsolatedRuntimeDir()
			}
			s.releaseRuntimeResources()
		}()
		s.log.Warn("supervisor shutdown deadline exceeded; managers still finishing", "err", shutCtx.Err())
		return shutCtx.Err()
	}
}

// cleanupIsolatedRuntimeDir removes this supervisor's private per-owner
// runtime dir (non-lock-holder case) once its engine socket dirs are done.
// Idempotent.
func (s *Supervisor) cleanupIsolatedRuntimeDir() {
	s.mu.Lock()
	dir := s.isolatedRuntimeDir
	s.isolatedRuntimeDir = ""
	s.mu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// releaseRuntimeResources releases the runtime-dir ownership lock. Called at
// Shutdown return (managers and launcher are done or fenced). Idempotent.
func (s *Supervisor) releaseRuntimeResources() {
	s.mu.Lock()
	lock := s.runtimeLock
	s.runtimeLock = nil
	s.mu.Unlock()
	releaseRuntimeLock(lock)
}

// anyKillAbandoned reports whether any engine abandoned a bounded Kill wait.
func (s *Supervisor) anyKillAbandoned() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, p := range s.plugins {
		if p.killAbandoned.Load() {
			return true
		}
	}
	for p := range s.retired {
		if p.killAbandoned.Load() {
			return true
		}
	}
	for p := range s.generations {
		if p.killAbandoned.Load() {
			return true
		}
	}
	return false
}

// socketDirTracker records the go-plugin UNIX socket directories created for
// THIS supervisor's engines (runnerFuncFor receives them from go-plugin) so
// clean shutdown removes only our own directories, never a concurrent
// supervisor/test sharing the same runtime base.
type socketDirTracker struct {
	mu   sync.Mutex
	dirs map[string]struct{}
}

func newSocketDirTracker() *socketDirTracker {
	return &socketDirTracker{dirs: make(map[string]struct{})}
}

func (t *socketDirTracker) add(dir string) {
	if t == nil || dir == "" {
		return
	}
	t.mu.Lock()
	t.dirs[dir] = struct{}{}
	t.mu.Unlock()
}

// contains reports whether dir is one of this supervisor's tracked socket
// directories.
func (t *socketDirTracker) contains(dir string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	_, ok := t.dirs[dir]
	t.mu.Unlock()
	return ok
}

// remove deletes one recorded directory from the tracker without touching the
// filesystem; reports whether it was present.
func (t *socketDirTracker) remove(dir string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	_, ok := t.dirs[dir]
	delete(t.dirs, dir)
	t.mu.Unlock()
	return ok
}

// removePrefix deletes all recorded entries equal to prefix or nested under
// prefix (prefix + path separator), returning how many were removed. Used when
// a per-generation directory is retired/removed.
func (t *socketDirTracker) removePrefix(prefix string) int {
	if t == nil || prefix == "" {
		return 0
	}
	want := prefix + string(os.PathSeparator)
	t.mu.Lock()
	n := 0
	for d := range t.dirs {
		if d == prefix || strings.HasPrefix(d, want) {
			delete(t.dirs, d)
			n++
		}
	}
	t.mu.Unlock()
	return n
}

// take removes and returns every recorded socket directory path.
func (t *socketDirTracker) take() []string {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	dirs := make([]string, 0, len(t.dirs))
	for d := range t.dirs {
		dirs = append(dirs, d)
	}
	t.dirs = make(map[string]struct{})
	t.mu.Unlock()
	return dirs
}

// cleanup best-effort removes every recorded socket directory.
func (t *socketDirTracker) cleanup() {
	if t == nil {
		return
	}
	t.mu.Lock()
	dirs := make([]string, 0, len(t.dirs))
	for d := range t.dirs {
		dirs = append(dirs, d)
	}
	t.dirs = make(map[string]struct{})
	t.mu.Unlock()
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

// killAllProcessGroups synchronously SIGKILLs every recorded live engine
// process group (I-P1). Only pids started by this supervisor are addressed.
func (s *Supervisor) killAllProcessGroups() {
	s.mu.RLock()
	seen := make(map[*enginePlugin]struct{}, len(s.plugins)+len(s.retired)+len(s.generations))
	plugins := make([]*enginePlugin, 0, len(s.plugins)+len(s.retired)+len(s.generations))
	add := func(p *enginePlugin) {
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		plugins = append(plugins, p)
	}
	for _, p := range s.plugins {
		add(p)
	}
	for p := range s.retired {
		add(p)
	}
	for p := range s.generations {
		add(p)
	}
	s.mu.RUnlock()
	for _, p := range plugins {
		// Serialize with onProcessStarted via procMu: a start that raced
		// markStopping (read stopping=false before it, then published after
		// this snapshot) either publishes before killAndClearPID takes procMu
		// and is killed here, or observes stopping=true and kills itself. No
		// child can be published after Shutdown returns.
		pid, err := p.killAndClearPIDErr()
		if pid <= 0 {
			continue
		}
		if err != nil {
			s.log.Debug("supervisor: process group kill on timeout",
				"engine", p.disc.Name, "pid", pid, "pgid", pid, "err", err)
		}
		s.cfg.Metrics.EngineKillAbandoned(p.disc.Name)
	}
}

// UpdateRecoveryPolicy installs a live-reloaded recovery policy on every
// supervisor-owned generation (current, staged, retired) without resetting
// timers or restarting processes, and remembers it for future generations.
// Existing crash/recovery state and timers are untouched; the new policy takes
// effect at the next crash or recovery event.
func (s *Supervisor) UpdateRecoveryPolicy(cfg Config) {
	pol := newRecoveryPolicy(cfg)
	s.recovery.Store(pol)
	s.mu.RLock()
	gens := make([]*enginePlugin, 0, len(s.generations)+len(s.plugins)+len(s.retired))
	for p := range s.generations {
		gens = append(gens, p)
	}
	for _, p := range s.plugins {
		gens = append(gens, p)
	}
	for p := range s.retired {
		gens = append(gens, p)
	}
	s.mu.RUnlock()
	for _, p := range gens {
		p.setRecoveryPolicy(pol)
	}
}

// currentRecoveryPolicy returns the installed live-reload recovery policy, or
// nil when boot configuration still governs.
func (s *Supervisor) currentRecoveryPolicy() *recoveryPolicy {
	return s.recovery.Load()
}

// applyCurrentRecoveryPolicy propagates the supervisor's installed policy to a
// newly created generation (including staged generations).
func (s *Supervisor) applyCurrentRecoveryPolicy(p *enginePlugin) {
	if p == nil {
		return
	}
	if pol := s.recovery.Load(); pol != nil {
		p.setRecoveryPolicy(pol)
	}
}
