// Package server is the SSIP front-end for voicego. It drives one or more
// transports (a UNIX socket, a TCP port, later TLS variants — see
// internal/transport), accepts client connections from every transport, and
// spawns one session goroutine per connection. Sessions translate SSIP
// verbs into dispatch.Request values and route them through the dispatcher;
// the session writer goroutine serialises SSIP replies and dispatcher event
// callbacks back onto the connection. Sessions are transport-agnostic — a
// client connected over TCP behaves identically to one over the UNIX socket.
//
// Goroutine inventory (see DESIGN_PHASE1.md §11):
//
//   - Server.acceptLoop (1 per transport): accept loop for one transport.
//     Owner: Server.Serve. Stop: Transport.Close from Shutdown, OR ctx
//     cancellation (the close-watcher closes every transport). Observation
//     point: acceptLoop's for/Accept loop.
//
//   - session.run   (N: 1 per connection): SSIP read + verb dispatch.
//     Owner: server (tracked in sessions map). Stop: (a) read returns
//     ErrConnClosed; (b) ctx cancelled by Shutdown closing the listener
//     and then sessions; (c) client sends QUIT. Observation point:
//     session.run's for/ReadCommand loop.
//
//   - session.writer (N: 1 per connection): serialises SSIP replies and
//     dispatcher EventSink callbacks onto net.Conn. Owner: session.run.
//     Stop: session.run closes the write channel after draining its final
//     reply. Observation point: writer's for/range over the write channel.
//
// Phase 1D scope: the LIST extension verbs (LIST MODULES / LIST LANGUAGES
// / LIST VOICES / LIST OUTPUT_MODULES) return CodeErrNotImplemented; the
// Phase 4 SSIP work wires the actual catalogues.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/loglimit"
	"voicego/internal/metrics"
	"voicego/internal/safego"
	"voicego/internal/types"
	apitransport "voicego/pkg/api/transport"
)

// versionOverride can be set at build time with
//
//	-ldflags "-X voicego/internal/server.versionOverride=v2.0.4"
//
// and takes precedence over the build-info-derived value.
var versionOverride string

// Version is the voicego server version string advertised over SSIP by the
// X-CAPABILITIES extension verb (Phase 3.7). It is derived from Go build
// information (module version, or vcs.revision for local/devel builds) unless
// versionOverride was injected via -ldflags; it is never a stale hard-coded
// literal.
var Version = detectVersion(versionOverride, readBuildInfo())

func readBuildInfo() *debug.BuildInfo {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return nil
	}
	return bi
}

// detectVersion resolves the advertised version from, in order: an explicit
// -ldflags override, the main module version (release builds), the VCS
// revision recorded in the binary (local/devel builds), or "devel".
func detectVersion(override string, bi *debug.BuildInfo) string {
	if override != "" {
		return override
	}
	if bi != nil {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
		var rev string
		modified := false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if rev != "" {
			if len(rev) > 12 {
				rev = rev[:12]
			}
			if modified {
				return "devel-" + rev + "-dirty"
			}
			return "devel-" + rev
		}
	}
	return "devel"
}

// Server is the SSIP front-end. One instance per process drives every
// configured transport. Construct via New and then Serve(ctx) on a
// goroutine of the caller's choosing.
type Server struct {
	transports []*boundTransport
	dispatcher *dispatch.Dispatcher
	ids        types.IDSource
	logger     *slog.Logger
	// blockGIDSeq is the server-wide monotonic BLOCK group-ID source
	// (ADR-0009 §7.2), matching upstream SpeechdStatus.max_gid. IDs are
	// nonzero and unique across sessions; reset only at daemon restart.
	blockGIDSeq atomic.Uint64
	// runtime holds the latest immutable runtime snapshot (defaults, effective
	// default engine, engine directory). Sessions load it once per command;
	// SwapRuntimeSnapshot publishes a fresh value at reload commit (ADR-0017
	// §7.5). The zero value is never used: New initializes it and every swap
	// normalizes nil fields.
	runtime atomic.Pointer[RuntimeSnapshot]
	// logLimiter bounds repeated DEBUG lines shared across sessions (noisy
	// per-SPEAK catalog fallbacks, per-command breadcrumbs). Immutable after
	// New (the Limiter is internally synchronised).
	logLimiter *loglimit.Limiter

	// maxFrameSize is the binary-SSIP max-frame-size cap (bytes) handed to each
	// session for the optional binary wire format (Phase 3.4). > 0 (validated
	// by config; a zero value from a caller that opts out is normalised to the
	// 1 MiB default in New). Text-mode sessions never consult it.
	maxFrameSize int

	// replyProfile selects the SSIP error-code numbering: canonical upstream
	// speech-dispatcher numbers by default, or the deprecated legacy voicego
	// 4xx family when explicitly configured. Set once via SetReplyCodeProfile
	// before Serve; immutable thereafter, so sessions read it without
	// synchronisation.
	replyProfile string

	// caps is the immutable capability snapshot (Phase 3.7) computed once in
	// New from the bound transports + frame cap and handed to each session by
	// value. The X-CAPABILITIES extension verb serialises it. It never changes
	// after New, so sessions read it without synchronisation.
	caps Capabilities

	// metrics is the optional metrics registry injected via SetMetrics before
	// Serve. Sessions read it without synchronisation (happens-before the
	// session goroutine spawn). nil-safe.
	metrics *metrics.Registry

	// shutdownOnce guards a single shutdown sequence: closing every
	// transport, cancelling per-session contexts, then waiting on sessions.
	// shutdownDone is closed once every session goroutine has exited; each
	// Shutdown(ctx) caller waits on it with its own deadline, so an early
	// call with an already-cancelled ctx (Serve's close-watcher) initiates
	// teardown without preventing a later caller from actually draining.
	shutdownOnce sync.Once
	shutdownDone chan struct{}
	shutdownErr  error

	// stopOnce guards StopAccepting (close listeners + shutdownCh only).
	stopOnce sync.Once
	// startedOnce guards closing startedCh after all accept loops launched.
	startedOnce sync.Once
	startedCh   chan struct{}
	// serving is true while Serve's accept loops are running (watchdog).
	serving atomic.Bool
	// draining is set by DrainSessions so new SPEAK/CHAR/KEY/SOUND_ICON get
	// the shutdown error reply while active requests finish.
	draining atomic.Bool

	// shutdownCh is closed by StopAccepting/Shutdown so the accept loops can
	// distinguish "Transport.Close because we're shutting down" from a backend
	// failure.
	shutdownCh chan struct{}

	// sessions tracks live sessions so Shutdown can cancel them. Each
	// entry is removed from the map by the session goroutine on exit.
	// shuttingDown is set true (under mu) by Shutdown before it snapshots
	// sessions; spawnSession checks it (under mu) so a connection accepted
	// in the race window between transport-Close and the accept loop
	// observing ErrClosed is dropped instead of spawned. This serialises
	// every wg.Add(1) before Shutdown's wg.Wait, closing the WaitGroup
	// Add-vs-Wait race.
	mu           sync.Mutex
	shuttingDown bool
	sessions     map[*session]struct{}

	// wg tracks every session goroutine spawned from spawnSession so
	// Shutdown can wait for them to drain.
	wg sync.WaitGroup

	// acceptWG tracks the per-transport accept-loop goroutines so Serve
	// only returns once every accept loop has exited.
	acceptWG sync.WaitGroup
}

// New constructs a Server and binds every supplied listener (calling
// Transport.Listen on each). At least one listener is required. On the first
// Listen failure, New closes every transport it has already bound and
// returns the error, so the caller is left with nothing half-open.
//
// listeners is the set of SSIP listeners the server accepts on — each pairs
// a transport (typically a *transport.UnixTransport and/or
// *transport.TCPTransport built from the loaded config) with its per-
// transport Policy (idle timeout + connection limits). dispatcher is the
// shared dispatcher new session goroutines enqueue Requests onto. ids issues
// client and message identifiers. logger is the per-server slog handler —
// pass slog.Default() if you have no preference. defaults supplies the
// [defaults] block from the root TOML so sessions can resolve omitted SSIP
// fields without reaching back into the config package. maxFrameSize is the
// binary-SSIP max-frame-size cap (bytes) for the OPTIONAL binary wire format
// (Phase 3.4); a non-positive value is normalised to the 1 MiB default so the
// binary decoder always has a positive cap. main passes the config-validated
// [ssip.limits].max_frame_size; tests that do not exercise binary framing may
// pass 0.
//
// New binds the transports but starts no accept goroutines; the caller must
// invoke Serve to begin accepting connections. After New returns
// successfully, each transport's Addr reports its bound address (e.g. an
// ephemeral TCP port), which the caller can log.
func New(
	ctx context.Context,
	listeners []Listener,
	dispatcher *dispatch.Dispatcher,
	ids types.IDSource,
	logger *slog.Logger,
	defaults config.DefaultsSection,
	maxFrameSize int,
) (*Server, error) {
	if len(listeners) == 0 {
		return nil, errors.New("server: New: no transports")
	}
	for i, l := range listeners {
		if l.Plugin == nil {
			return nil, fmt.Errorf("server: New: nil transport plugin at index %d", i)
		}
	}
	if dispatcher == nil {
		return nil, errors.New("server: New: nil dispatcher")
	}
	if ids == nil {
		return nil, errors.New("server: New: nil IDSource")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	// Normalise an opt-out (zero) max-frame-size to the 1 MiB default so a
	// caller that does not thread the config value still gets a safe positive
	// cap (the binary-framing decoder requires cap > 0). main passes the
	// config-validated value.
	if maxFrameSize <= 0 {
		maxFrameSize = config.DefaultMaxFrameSize
	}

	// Bind each transport via its Plugin.Listen. On failure, unwind the ones
	// already bound.
	bound := make([]*boundTransport, 0, len(listeners))
	for _, l := range listeners {
		name := l.Plugin.Info().Name
		ln, err := l.Plugin.Listen(ctx, l.Addr, l.Options)
		if err != nil {
			for _, b := range bound {
				_ = b.ln.Close()
			}
			return nil, fmt.Errorf("server: New: listen %s: %w", name, err)
		}
		bound = append(bound, newBoundTransport(ln, name, l.Policy))
	}

	srv := &Server{
		transports:   bound,
		dispatcher:   dispatcher,
		ids:          ids,
		logger:       logger,
		logLimiter:   loglimit.New(loglimit.DefaultInterval),
		maxFrameSize: maxFrameSize,
		shutdownCh:   make(chan struct{}),
		shutdownDone: make(chan struct{}),
		startedCh:    make(chan struct{}),
		sessions:     make(map[*session]struct{}),
		replyProfile: config.ReplyCodeProfileUpstream,
	}
	srv.runtime.Store(&RuntimeSnapshot{
		Defaults:      defaults,
		DefaultEngine: defaults.Engine,
		Engines:       noopEngineDirectory{},
	})
	// Compute the X-CAPABILITIES snapshot once, now that the transports are
	// bound (so each transport's Name() reflects any TLS wrapper). Immutable
	// thereafter; sessions read it by value.
	srv.caps = srv.snapshotCapabilities()
	return srv, nil
}

// SetMetrics injects the optional metrics registry. Call after New and BEFORE
// Serve so every session goroutine observes it without synchronisation.
func (s *Server) SetMetrics(m *metrics.Registry) {
	s.metrics = m
}

// SetReplyCodeProfile selects the SSIP error-code profile ("upstream" default
// or "legacy"). Call after New and BEFORE Serve so every session goroutine
// observes it without synchronisation. Empty or unknown values select the
// canonical upstream profile (config.Validate rejects unknown values at load).
func (s *Server) SetReplyCodeProfile(profile string) {
	if profile == config.ReplyCodeProfileLegacy {
		s.replyProfile = config.ReplyCodeProfileLegacy
		return
	}
	s.replyProfile = config.ReplyCodeProfileUpstream
}

// nextBlockGID issues a nonzero, server-wide unique BLOCK group ID
// (ADR-0009 §7.2). The first returned value is 1.
func (s *Server) nextBlockGID() uint64 {
	return s.blockGIDSeq.Add(1)
}

// RuntimeSnapshot is the immutable set of live-reloadable server state
// (ADR-0017 §7.5). Sessions observe one snapshot per command; the reload
// worker publishes a new value atomically at Commit.
type RuntimeSnapshot struct {
	Defaults config.DefaultsSection
	// DefaultEngine is the configured default engine for this snapshot (or the
	// static effective default when EffectiveDefaultEngine is nil).
	DefaultEngine string
	// EffectiveDefaultEngine, when non-nil, resolves the live effective default
	// engine from current engine state (cmd/voicegod wires it to the supervisor).
	// It is consulted per command/request so a temporary fallback for a terminal
	// configured engine reverts automatically once that engine is usable again.
	EffectiveDefaultEngine func() string
	Engines                EngineDirectory // immutable directory view for this generation
}

// effectiveDefaultEngine returns the live effective default engine for this
// snapshot: the dynamic resolver when installed, else DefaultEngine, else
// Defaults.Engine.
func (snap *RuntimeSnapshot) effectiveDefaultEngine() string {
	if snap == nil {
		return ""
	}
	if snap.EffectiveDefaultEngine != nil {
		if name := snap.EffectiveDefaultEngine(); name != "" {
			return name
		}
	}
	if snap.DefaultEngine != "" {
		return snap.DefaultEngine
	}
	return snap.Defaults.Engine
}

// snapshot returns the current runtime snapshot (never nil).
func (s *Server) snapshot() *RuntimeSnapshot {
	if snap := s.runtime.Load(); snap != nil {
		return snap
	}
	return &RuntimeSnapshot{Engines: noopEngineDirectory{}}
}

// SwapRuntimeSnapshot atomically publishes a new runtime snapshot (reload
// commit). Nil Engines normalize to the no-op directory; an empty DefaultEngine
// defaults to Defaults.Engine. The swap is the linearization point for server
// defaults, engine catalogues and the X-ENGINES default marker.
func (s *Server) SwapRuntimeSnapshot(snap RuntimeSnapshot) {
	if snap.Engines == nil {
		snap.Engines = noopEngineDirectory{}
	}
	if snap.DefaultEngine == "" {
		snap.DefaultEngine = snap.Defaults.Engine
	}
	s.runtime.Store(&snap)
}

// SetEffectiveDefaultEngine installs a dynamic effective-default resolver on
// the current runtime snapshot (startup wiring). The resolver is consulted per
// command/request so the effective default follows live engine state without a
// reload. Reload commits supply the resolver inside SwapRuntimeSnapshot.
func (s *Server) SetEffectiveDefaultEngine(fn func() string) {
	cur := *s.snapshot()
	cur.EffectiveDefaultEngine = fn
	s.runtime.Store(&cur)
}

// SetEngineDirectory injects the engine-plugin directory the catalog verbs and
// SET OUTPUT_MODULE read (Phase 4.4). Kept for startup wiring; it atomically
// replaces the engine directory while preserving defaults. A nil directory
// resets to the no-op directory.
func (s *Server) SetEngineDirectory(d EngineDirectory) {
	if d == nil {
		d = noopEngineDirectory{}
	}
	cur := *s.snapshot()
	cur.Engines = d
	s.runtime.Store(&cur)
}

// TransportInfo is one bound transport's name + address, for startup logging.
type TransportInfo struct {
	Name string
	Addr string
}

// Transports returns the bound transports' name + address so the caller can
// log them at startup. The returned slice must not be mutated.
func (s *Server) Transports() []TransportInfo {
	out := make([]TransportInfo, len(s.transports))
	for i, b := range s.transports {
		out[i] = TransportInfo{Name: b.name, Addr: b.ln.Addr()}
	}
	return out
}

// Serve runs one accept loop per transport, each on its own goroutine, all
// feeding the same spawnSession path. Serve blocks until every accept loop
// has exited — which happens when ctx is cancelled (the close-watcher
// closes every transport) or Shutdown is called.
//
// On ctx cancellation Serve's close-watcher initiates a shutdown by calling
// Shutdown(ctx) with the same ctx so the accept loops return promptly with
// no error. A transport failure (Accept returns an error other than
// net.ErrClosed and we are not shutting down) is logged and the loop keeps
// accepting; only Close (shutdown) ends an accept loop.
//
// Serve is intended to run on a dedicated goroutine in the caller. Only one
// Serve call may be active per Server.
func (s *Server) Serve(ctx context.Context) error {
	s.serving.Store(true)
	defer s.serving.Store(false)

	// Cancel observer: if ctx is cancelled while accept loops are blocked in
	// Accept, close every transport so each Accept returns net.ErrClosed
	// promptly. It does NOT cancel live sessions: the caller drives the
	// shutdown phase sequence (StopAccepting → dispatcher drain → Shutdown).
	// Owner: Serve. Stop: closeWatcher channel close from Serve return.
	// Observation point: anonymous goroutine's select.
	closeWatcher := make(chan struct{})
	defer close(closeWatcher)
	go func() {
		select {
		case <-ctx.Done():
			s.StopAccepting()
		case <-closeWatcher:
		}
	}()

	// One accept loop per transport. Owner: Serve. Stop: the transport's
	// Close (from StopAccepting/Shutdown) makes Accept return net.ErrClosed.
	// Observation point: acceptLoop's for/Accept loop; acceptWG.Wait below
	// joins them all.
	for _, t := range s.transports {
		s.acceptWG.Add(1)
		go func(bt *boundTransport) {
			defer s.acceptWG.Done()
			for !s.acceptLoopProtected(ctx, bt) {
				// The loop panicked; it was logged. Re-enter it unless the
				// server is shutting down, so one bad connection cannot stop
				// a transport from accepting.
				select {
				case <-s.shutdownCh:
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		}(t)
	}
	// All accept-loop goroutines have been launched; callers waiting for
	// Started() (READY notification) may proceed.
	s.startedOnce.Do(func() { close(s.startedCh) })
	s.acceptWG.Wait()
	// Accept loops only end normally after StopAccepting closed shutdownCh. If
	// they all exited without that, a listener was closed out from under the
	// server and the caller must treat it as a failure (not a clean stop).
	select {
	case <-s.shutdownCh:
		return nil
	default:
		return errors.New("server: accept loops exited without shutdown")
	}
}

// Started returns a channel closed once Serve has launched every accept-loop
// goroutine. Used to gate systemd READY=1 on accept readiness.
func (s *Server) Started() <-chan struct{} { return s.startedCh }

// Healthy reports whether Serve is running and every accept loop is alive.
// The watchdog predicate combines this with engine health.
func (s *Server) Healthy() bool {
	if !s.serving.Load() {
		return false
	}
	for _, t := range s.transports {
		if !t.alive.Load() {
			return false
		}
	}
	return true
}

// StopAccepting closes every bound transport listener and wakes the accept
// loops without cancelling or closing live sessions. Idempotent. It is phase 0
// of the shutdown sequence; Shutdown calls it too.
func (s *Server) StopAccepting() {
	s.stopOnce.Do(func() {
		close(s.shutdownCh)
		for _, t := range s.transports {
			if err := t.ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				if s.shutdownErr == nil {
					s.shutdownErr = fmt.Errorf("server: close transport %s: %w", t.name, err)
				}
			}
		}
	})
}

// acceptLoopProtected runs acceptLoop and reports whether it returned normally
// (false means it panicked and was recovered).
func (s *Server) acceptLoopProtected(ctx context.Context, bt *boundTransport) (ok bool) {
	ok = true
	defer safego.Recover(s.logger, "server.accept_loop", func(any) { ok = false })
	s.acceptLoop(ctx, bt)
	return ok
}

// acceptLoop accepts connections from one transport until it is closed.
// Transient Accept errors (EMFILE etc.) are logged and retried; a
// net.ErrClosed error, or any error observed after Shutdown began, ends the
// loop. Before a session is spawned the loop applies the transport's
// connection-count limits (per-transport and per-client); a rejected
// connection is closed and logged and NO session is spawned.
func (s *Server) acceptLoop(ctx context.Context, bt *boundTransport) {
	bt.alive.Store(true)
	defer bt.alive.Store(false)
	for {
		conn, err := bt.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// A transport can return a temporary error; log and keep
			// accepting unless we are already shutting down.
			select {
			case <-s.shutdownCh:
				return
			default:
			}
			s.logger.Warn("server: accept", "transport", bt.name, "err", err)
			continue
		}
		s.admitAndSpawn(ctx, bt, conn)
	}
}

// admitAndSpawn applies the per-transport connection limits and, if the
// connection is admitted, spawns its session. A rejected connection is
// gracefully closed and logged; the admit-reserved slot is released exactly
// once when the session goroutine exits (deferred inside spawnSession).
func (s *Server) admitAndSpawn(ctx context.Context, bt *boundTransport, conn apitransport.Connection) {
	id := identity(conn)
	if ok, reason := bt.admit(id); !ok {
		s.logger.Warn("server: connection rejected",
			slog.String("transport", bt.name),
			slog.String("reason", reason),
			slog.String("peer", conn.PeerInfo().NetworkAddr))
		_ = conn.Close()
		return
	}
	s.spawnSession(ctx, bt, conn, id)
}

// spawnSession constructs a session for conn and starts its run + writer
// goroutines. The session is registered in s.sessions until it exits. The
// caller has already reserved a connection slot via boundTransport.admit;
// spawnSession releases it exactly once when the session goroutine returns
// (or here, synchronously, if shutdown has begun and no goroutine is spawned).
//
// If Shutdown has already begun (shuttingDown set under mu) the connection is
// dropped: its slot is released, its conn is closed, and no session goroutine
// is started. Doing the wg.Add(1) under the same mu that Shutdown flips the
// flag (and snapshots sessions) under guarantees every Add happens-before
// Shutdown's wg.Wait, so there is no WaitGroup Add-vs-Wait race.
func (s *Server) spawnSession(parentCtx context.Context, bt *boundTransport, conn apitransport.Connection, id string) {
	sessCtx, cancel := context.WithCancel(parentCtx)
	sess := newSession(sessCtx, cancel, conn, s, bt.idleTimeout())
	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		cancel()
		bt.release(id)
		_ = conn.Close()
		return
	}
	s.sessions[sess] = struct{}{}
	count := len(s.sessions)
	s.wg.Add(1)
	s.metrics.SessionConnected()
	s.mu.Unlock()
	s.logger.Info("server: client connected",
		slog.Uint64("client_id", uint64(sess.id)),
		slog.Int("active", count))

	// session.run is the session's read loop. Owner: server.
	// Stop: (a) read returns ErrConnClosed; (b) sessCtx cancelled by
	// Shutdown; (c) idle-read-deadline expiry (clean idle close).
	// Observation point: session.run's for/ReadCommand loop. The deferred
	// release returns the connection slot to the transport's counters.
	go func() {
		defer s.wg.Done()
		defer bt.release(id)
		// A panic anywhere in this session is contained here: run's deferred
		// cleanup has already cancelled the session's work and closed its
		// connection while unwinding; other sessions are unaffected.
		func() {
			defer safego.Recover(s.logger, "server.session", nil)
			sess.run()
		}()
		s.mu.Lock()
		delete(s.sessions, sess)
		remaining := len(s.sessions)
		s.metrics.SessionDisconnected()
		s.mu.Unlock()
		s.logger.Info("server: client disconnected",
			slog.Uint64("client_id", uint64(sess.id)),
			slog.Int("active", remaining))
	}()
}

// DrainSessions is the graceful session-drain phase (P1): it stops accepting
// new connections, marks the server draining so new SPEAK/CHAR/KEY/SOUND_ICON
// get the clean shutdown error reply, wakes idle sessions so they flush their
// queued replies and close, and waits for sessions to finish until ctx expires.
// Sessions with active requests keep running until their request completes or
// ctx expires; the caller then calls Shutdown to force-close any remainder.
//
// An already-expired ctx still performs the synchronous initiation (stop
// accepting, mark draining, wake idle sessions) and returns immediately.
func (s *Server) DrainSessions(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.draining.Store(true)
	s.StopAccepting()

	triggerIdle := func() int {
		s.mu.Lock()
		live := make([]*session, 0, len(s.sessions))
		for sess := range s.sessions {
			live = append(live, sess)
		}
		s.mu.Unlock()
		remainingActive := 0
		for _, sess := range live {
			if sess.hasActiveMessages() {
				remainingActive++
				continue
			}
			sess.triggerDrain()
		}
		return remainingActive
	}

	if ctx.Err() != nil {
		triggerIdle()
		s.mu.Lock()
		n := len(s.sessions)
		s.mu.Unlock()
		if n == 0 {
			// Nothing to drain; the synchronous initiation above completed the
			// drain phase despite the already-expired budget.
			return nil
		}
		return ctx.Err()
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		remaining := triggerIdle()
		s.mu.Lock()
		n := len(s.sessions)
		s.mu.Unlock()
		if n == 0 {
			return nil
		}
		if remaining == 0 {
			// All live sessions are idle and have been woken to drain; give
			// them a short bounded opportunity to flush/close.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Shutdown closes every transport, cancels every live session's context,
// then waits for the accept loops and every session goroutine to exit (or
// ctx to fire). Idempotent.
//
// The one-time teardown is initiated on the first call with whatever ctx that
// caller has (Serve's close-watcher passes the already-cancelled root ctx, so
// it returns promptly). Every call — including that first one and the later
// explicit drain with a fresh grace deadline — waits on the same shutdownDone
// channel using its OWN ctx, so the graceful drain actually runs.
//
// Shutdown does NOT close the dispatcher — main owns the dispatcher
// lifecycle so it can sequence dispatcher shutdown after server shutdown.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		s.StopAccepting()
		// Flip shuttingDown and snapshot the live sessions in one critical
		// section. After this point spawnSession refuses to start new
		// sessions (and does no wg.Add), so wg.Wait below cannot race a
		// late Add. Sessions cancel their own conn via the per-session ctx;
		// doing it here would race with the session goroutine's own cleanup.
		s.mu.Lock()
		s.shuttingDown = true
		live := make([]*session, 0, len(s.sessions))
		for sess := range s.sessions {
			live = append(live, sess)
		}
		s.mu.Unlock()
		for _, sess := range live {
			sess.cancel()
			_ = sess.conn.Close()
		}

		// Owner: Shutdown. Stop: wg.Wait returns once every session
		// goroutine spawned by spawnSession has returned. Observation
		// point: shutdownDone closes after Wait.
		go func() {
			s.wg.Wait()
			close(s.shutdownDone)
		}()
	})
	select {
	case <-s.shutdownDone:
		return s.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// sessionsSnapshot returns a locked snapshot of the live sessions for SET
// scope broadcast (all). The slice is safe to mutate/iterate outside s.mu;
// each target session guards its own settings with settingsMu.
func (s *Server) sessionsSnapshot() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		out = append(out, sess)
	}
	return out
}

// sessionByID returns the live session with the given client UID, or nil.
func (s *Server) sessionByID(id types.ClientID) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sess := range s.sessions {
		if sess.id == id {
			return sess
		}
	}
	return nil
}

// ActiveSessions reports the count of live sessions. Exposed for tests
// and operator-facing introspection.
func (s *Server) ActiveSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// activeOnTransport reports the live (admit-reserved) session count on the
// transport at index i. Used by the connection-limit tests to assert the
// per-transport counter decrements on session exit.
func (s *Server) activeOnTransport(i int) int {
	return s.transports[i].activeCount()
}
