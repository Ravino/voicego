# Implementation contract: supervision and service hardening (next stage)

- **Date:** 2026-12-19
- **Author:** architect (read-only design; no code changed)
- **Baseline:** branch `feat/latency-gates`, committed head `d3d10da` plus the
  uncommitted latency-gates work present in the working tree at 10:50
  (`cmd/voicegod/main.go` prewarm wiring, `internal/metrics/*`,
  `pkg/api/sink` `Diagnostics`, `plugins/output/{alsa,jack2}` diagnostics,
  dispatch/triple edits). Line anchors below are from that snapshot; verify
  after the latency-gates branch merges.
- **Inputs:** `docs/reports/2026-12-19-master-anamnesis-and-plan.md`,
  `2026-12-19-architect-anamnesis.md`, `2026-12-19-platform-anamnesis.md`,
  `2026-12-19-reviewer-audit.md`, `2026-12-19-ccpp-audit.md`, current code.
- **Scope:** contract only. No code, no daemon, no audio device was touched.
  Proposed ADR numbers are listed in §10; the orchestrator decides whether to
  record them.

---

## 0. Summary and priority

The v2 architecture already has the right seams (subprocess engine plugins,
per-module output arbiter, per-session writer, bounded health ping, instance
lock, config validation). The remaining supervision gaps are all at the
**process and service boundary**:

| # | Gap (current code) | Contract section |
|---|---|---|
| G1 | Engine children have no `Pdeathsig`, no process group, inherit the full host env (including systemd's); crash/spawn paths call raw `gpClient.Kill()` (unbounded graceful wait); no metric for supervisor-initiated restarts/backoffs/state | §1 |
| G2 | Go-plugin `plugin-dir` sockets and test-built plugin binaries are created under `/tmp` and leak on SIGKILL or direct `go test`; nothing reaps them | §1.6 |
| G3 | One 5 s `graceCtx` is shared by all shutdown phases; `Serve`'s close-watcher immediately cancels sessions; dispatcher closes sinks inside its own phase; startup error paths call `shutdownSupervisor(rootCtx)` with no timeout | §1.7 |
| G4 | No `sd_notify` READY/STOPPING/WATCHDOG; `Type=simple` reports active before accept loops run | §2 |
| G5 | No `LISTEN_FDS`/`LISTEN_FDNAMES`; a socket unit would be unlinked by `UnixTransport.Listen`; restart has a connection gap that lets libspeechd autospawn upstream speech-dispatcher | §2.3 |
| G6 | JACK has no `jack_on_shutdown`/sample-rate callback; a server restart looks like silent Write/Drain failure; arbiter has no asynchronous device-event input | §3 |
| G7 | Units lack notify/watchdog, RT/memlock/nofile limits, and a verified `ProtectSystem`/state-path story; `.hardened` duplicates settings | §4 |
| G8 | Ownership of restart semantics is undefined (full session handoff vs reconnect-and-drain) | §5 |

**Priority (one sprint, P0 = ship first; P1 = same sprint after P0):**

| Pri | Workstream | Owner | Why first |
|---|---|---|---|
| P0-1 | Process attributes, bounded kill, process-group cleanup, env/fd hygiene, plugin runtime dir + reap, supervisor metrics (G1, G2) | go-engineer | Orphan-free restart is the base of every unit change; small, self-contained |
| P0-2 | Shutdown phases with reserved budgets and caller-ctx honoring; `StopAccepting`/`Drain`/`CloseSinks` split; bounded startup error paths (G3) | go-engineer | Prevents wedged sinks/engines from holding exit; required by systemd `TimeoutStopSec` |
| P0-3 | `internal/sdnotify` + READY/STOPPING/WATCHDOG wiring (G4) | go-engineer | With P0-1/P0-2 makes `Type=notify` safe |
| P0-4 | Socket activation for the UNIX transport + `voicegod.socket` + fallback + validation interaction (G5) | go-engineer + linux-platform-engineer | Removes restart gap and autospawn window; unlocks §5 |
| P0-5 | JACK device-event API + backend callbacks + arbiter loss/reopen (G6) | c-cpp-engineer + go-engineer | Always-on audio recovery; API is additive |
| P0-6 | Unit/RT/state-path updates + static unit check (G7) | linux-platform-engineer + tech-writer | Depends on P0-1..P0-4 flags; no code conflict |
| P1-1 | Graceful drain on SIGTERM (let active utterance finish within budget) + restart-resilience doc/ADR (G8) | go-engineer + tech-writer | Builds on P0-2; policy question in §9 |
| P1-2 | Test-harness temp plugin binary cleanup + persistent-runtime-dir mode (part of G2) | test-engineer | Independent files |
| P1-3 | Optional live verification (dummy jackd, systemd-run transient unit, RT limits) under `/live-test` only | linux-platform-engineer | Never in `make gate` |

File ownership to avoid collisions with the in-flight latency-gates edits:
go-engineer owns `cmd/voicegod/main.go` after that branch merges, plus
`internal/plugin/*`, `internal/server/*`, `internal/dispatch/*`,
`internal/transport/unix.go`, `pkg/api/sink/events.go`; c-cpp-engineer owns
`plugins/output/jack2/*`; linux-platform-engineer owns `contrib/systemd/*`,
`scripts/check_systemd_units.sh`, docs; test-engineer owns only
`*_test.go` harness builders and `scripts/with_test_tmp.sh`.

---

## 1. Engine process lifecycle

### 1.1 States and transitions (unchanged core, clearer invariants)

`internal/plugin/state.go` stays the single enum. `StateBusy` is still never
entered (the dispatcher, not the manager, knows in-flight calls); contract:
either delete `StateBusy` from the enum and SPEC_V2 §3 in this sprint (preferred;
0.5 d, removes a dead transition) or leave it documented as reserved. Do not
invent a second state machine.

Manager transition obligations (in addition to `state.go`):

| From | Event | To | Required side effects (this sprint) |
|---|---|---|---|
| REGISTERED | EnsureReady / KickSpawn | DISCOVERED → HANDSHAKING | spawn via pinned launcher; sanitized env; attrs applied |
| HANDSHAKING | handshake/catalog/Validate ok | READY | start health watcher; metrics `engine_state{state="ready"}`; attempt budget reset gated by `StableResetAfter` (§1.4) |
| HANDSHAKING | failure/timeout | EXCLUDED | **bounded** kill of process group (not raw `Kill()`); metric `engine_exclusions_total{engine}` |
| READY | crash channel / health fail / `RestartOnWedge` | CRASHED | metric `engine_crashes_total{engine,reason}`; bounded group kill; stop health watcher |
| CRASHED | attempts < len(Backoff) | RESTARTING | metric `engine_restart_attempts_total{engine}`; observe backoff; log `restart_in_ms` |
| RESTARTING | timer fires | HANDSHAKING | respawn; on failure loop CRASHED (counts against budget) |
| RESTARTING/HANDSHAKING | respawn ok | READY | metric `engine_restarts_total{engine}` (successful restarts) |
| CRASHED | attempts == len(Backoff) | DEAD | metric `engine_dead{engine}`; bounded group kill; wake waiters with `ErrEngineDead` |
| any spawned | shutdown ctx | DEAD (`shutdown`) | teardown sequence §1.7 |

Invariants:
- **I-P1:** No engine process survives its supervisor's `Shutdown(ctx)`
  return, bounded by the caller's ctx deadline + at most one scheduler slice,
  even when the plugin ignores `Shutdown` RPC or its gRPC server is wedged.
- **I-P2:** `SIGKILL` of `voicegod` leaves zero `voicego-engine-*` processes
  within 1 s (best-effort kernel `Pdeathsig`; systemd cgroup is the second
  line of defence).
- **I-P3:** The manager goroutine never blocks on an unbounded go-plugin
  call (`Kill`, `Ping`, `Client`); all waits are ctx- or timer-bounded.
- **I-P4:** Engine child processes never inherit systemd activation/notify
  variables or the daemon's listening file descriptors.

### 1.2 Spawn attributes, pinned launching thread, env and fd hygiene

**Problem in current code.** `internal/plugin/config.go:101-128` builds
`cmd = exec.Command(d.Path)` with no `SysProcAttr`, full `cmd.Environ()` plus
cookie/config path, and `plugin.NewClient` is started from a one-shot goroutine
in `dispenseAndCatalog` (`plugin.go:330-367`). `go-plugin@v1.8.0` `Client.Kill`
(`client.go:498-572`) closes the gRPC client, waits up to **2 s** for graceful
exit, then calls `CmdRunner.Kill` (`cmd_runner.go:88-99`, `Process.Kill` =
SIGKILL to the direct child only), then waits for its client goroutines and
removes `socketDir`.

**Contract.**

1. **`internal/plugin/proc_linux.go`** (new, `//go:build linux`, plus a
   non-Linux stub if cross-compilation matters):
   - `func applyProcAttrs(cmd *exec.Cmd)`: if `cmd.SysProcAttr == nil`,
     allocate it; set `Pdeathsig: syscall.SIGKILL`, `Setpgid: true`. Preserve
     any pre-existing fields (`Setsid`, `Credential`) rather than clobbering
     them. Also set `cmd.WaitDelay = 2 * time.Second` so a grandchild holding
     stdout/stderr pipes cannot make `cmd.Wait` hang after kill.
   - `func killProcessGroup(pid int, sig syscall.Signal) error`: `syscall.Kill(-pid, sig)`;
     treat `ESRCH` as success. Never kill a pgid the daemon did not create
     (only `pid` recorded from a child it started with `Setpgid`).
   - `func sanitizedEnv(base []string, extra ...string) []string`: return base
     minus systemd/activation variables, then append `extra` (cookie,
     `VOICEGO_PLUGIN_CONFIG`). Strip at least: `LISTEN_FDS`, `LISTEN_PID`,
     `LISTEN_FDNAMES`, `NOTIFY_SOCKET`, `WATCHDOG_USEC`, `WATCHDOG_PID`,
     `VOICEGO_DAEMONIZED`. Keep `HOME`, `PATH`, `TMPDIR`, `LANG`/`LC_*`,
     `XDG_*`, `INVOCATION_ID` (journal correlation), audio env.
2. **Pinned launcher.** `Pdeathsig` is delivered when the *thread* that
   created the child terminates (Linux `prctl(2)`). Add one
   supervisor-owned `procLauncher` goroutine that calls `runtime.LockOSThread()`
   for the supervisor's lifetime and executes `func()` start tasks sent on a
   channel; `enginePlugin.spawn`/`respawn` run `gpClient.Client()` (which
   starts the subprocess) through it. The launcher thread is joined only
   after `Supervisor.Shutdown` has torn down all plugins. One locked thread
   for all engines, not one per engine. Fallback if `runnerFor` is used in
   tests: launcher still runs the same `func()`, so `runnerFor` tests keep
   their injected `*exec.Cmd`; `applyProcAttrs` is applied in
   `clientConfigFor` after `runnerFor` returns (so test runners get the same
   attrs; tests that need different attrs may set them and the helper
   preserves existing fields).
3. **Environment.** In `clientConfigFor`, replace
   `cmd.Env = append(cmd.Environ(), ...)` with
   `cmd.Env = sanitizedEnv(cmd.Environ(), cookie, configPath)`. Do **not**
   enable go-plugin `SkipHostEnv` in this sprint (engines need `HOME`,
   locale, model paths); record a full allowlist as an ADR-006 follow-up.
4. **FD hygiene for socket activation.** The activation code (§2.3) dups
   each inherited systemd fd with `CLOEXEC` via `net.FileListener`, then
   closes the original fd. `sanitizedEnv` removes `LISTEN_FDS`, so children
   cannot treat stale fds as theirs. Add a test that checks `/proc/self/fd`
   after activation start: only the dup listener and normal Go fds remain,
   and a child stub sees no `LISTEN_*`/`NOTIFY_SOCKET`.
5. **Runtime directory for go-plugin sockets.** Set
   `ClientConfig.UnixSocketConfig = &plugin.UnixSocketConfig{TempDir: runtimePluginDir}`
   where `runtimePluginDir` is created at startup (0700) as
   `<runtimeBase>/plugins`; `runtimeBase` = `$XDG_RUNTIME_DIR/voicego` if set
   and writable, else `os.TempDir()/voicego-<uid>` (0700). This keeps
   go-plugin `plugin-dir*` sockets out of shared `/tmp` and gives us a place
   to reap on startup (§1.6). go-plugin still removes each `plugin-dir*` on
   `Client.Kill` (`client.go:516`); PID-death cleanup is ours.

### 1.3 Hung-engine detection, wedge and bounded kill

Detection matrix (all must hold; tests use shortened config or stub modes):

| Failure | Detector | Bound | Recovery |
|---|---|---|---|
| Process exit | go-plugin done channel / health watcher `gpClient.Exited()` | ≤ HealthInterval (1 s) | crash → restart |
| gRPC server wedged (health handler blocked) | health watcher `healthCheck(ctx, conn)` with `HealthPingTimeout` (1 s, `config.go:30-34`, `plugin.go:512-528`) | interval + timeout ≈ 2 s | crash → restart |
| Synthesis stalled before first chunk | dispatcher `firstChunkDeadline` 12 s (`triple.go:976`) | 12 s | `RestartOnWedge` → crash → restart; request error class `engine_wedge` |
| Synthesis stalled mid-stream | dispatcher `interChunkDeadline` 3 s (`triple.go:977`) | 3 s | same |
| Handshake/Start wedged | `dispenseAndCatalog` ctx `HandshakeTimeout` 30 s (`plugin.go:330-367`) | 30 s | EXCLUDED + bounded group kill |
| Health watcher refuses to stop | `stopHealthWatcher` bounded wait (`plugin.go:554-587`) | `HealthPingTimeout` twice | kill plugin, abandon wait |
| `go-plugin Kill` wedged | `killBounded` (`plugin.go:692-711`) | `KillTimeout` (3 s) | group SIGKILL; kill goroutine may be abandoned (log + counter) |

**Contract changes.**
- Replace every raw `gpClient.Kill()` on failure/crash paths
  (`plugin.go:313`, `:595`, `:649`) with a bounded helper
  `p.killClientBounded(gpClient)`:
  1. Record the child pid (see below).
  2. Call `killBounded` (goroutine + `KillTimeout` select). On timeout:
     `killProcessGroup(pid, SIGKILL)` and mark the plugin `kill_abandoned`.
  3. After `Kill` returns (success or timeout), best-effort
     `killProcessGroup(pid, SIGKILL)` to reap any descendants in the child's
     process group (`ESRCH` is success). Do this only for the pid/pgid we
     started; the child is a group leader by `Setpgid`.
  4. Clear `gpClient` and `client` references so no later path calls the dead
     handle.
- **Pid capture.** `clientConfigFor` currently returns only `*plugin.ClientConfig`.
  Change it to also return the `*exec.Cmd` (or a small `spawnPlan{cfg, cmd}`
  struct) so the manager can read `cmd.Process.Pid` after `Client()` succeeds
  and store it in `enginePlugin.pid` (manager-owned). If `Client()` fails
  before start, pid is 0 and group kill is skipped.
- **Shutdown RPC budget.** In `teardownOnExit` (`plugin.go:663-688`), take a
  `teardownCtx` whose deadline is derived from `Supervisor.Shutdown`'s ctx
  (see §1.7); `Shutdown` RPC timeout = `min(ShutdownRPCTimeout, remaining)`;
  if the deadline is already expired, skip the RPC and go straight to
  `killClientBounded` + group SIGKILL.
- **Wedge observability.** `RestartOnWedge` (`supervisor.go:270-288`) logs
  with `engine`, `cause="wedge"`; the dispatcher already records
  `ErrorEngineWedge` on the request (`triple.go` ~1074 also calls
  `metrics.EngineRestart()`). To avoid double counting, see §1.4: name
  supervisor and dispatcher counters distinctly.
- **`RestartOnWedge` race with normal completion:** unchanged (crashCh cap 1
  coalesces); a stale crash after the manager already entered READY is
  handled by the current manager loop and must remain idempotent.
- **Backpressure:** `spawnReq` cap 1 and non-blocking `KickSpawn` stay
  (`supervisor.go:232-251`, `plugin.go:104-111`). `EnsureReady` waiters are
  parked; prune waiters whose `ctx.Err() != nil` at the top of each manager
  iteration (bounded memory, removes F-08 residual).
- **Cancellation:** `EnsureReady` continues to select on caller ctx; a
  caller cancelled while parked is removed by the prune above; on terminal
  states, `setState` wakes remaining waiters exactly once.

### 1.4 Restart/backoff observability (metrics + logs)

Current state: `internal/metrics.Registry` has one unlabeled
`EngineRestarts` counter (`metrics.go`), incremented only by the dispatcher
wedge path (`internal/dispatch/triple.go` ~1074); the supervisor increments
nothing, and there is no state gauge, crash counter, or backoff histogram.
`voicegod_engine_restarts_total` help text already says "triggered by the
dispatcher or supervisor adapter".

**Additive metrics (internal/metrics; keep existing zero-arg API for
compatibility):**

| Metric | Type | Method | Semantics |
|---|---|---|---|
| `voicegod_engine_state{engine,state}` | gauge (one-hot) | `EngineState(engine, state string)` | set on every `setState`; previous state series set to 0 |
| `voicegod_engine_crashes_total{engine,reason}` | counter | `EngineCrash(engine, reason)` | reason ∈ `exit`, `health`, `wedge`, `spawn` (fixed enum, bounded labels) |
| `voicegod_engine_restart_attempts_total{engine}` | counter | `EngineRestartAttempt(engine)` | incremented when CRASHED→RESTARTING (a restart is scheduled) |
| `voicegod_engine_restarts_total{engine}` | counter | `EngineRestartOK(engine)` | increments when respawn reaches READY after a crash; global `EngineRestarts` remains the sum (keeps existing scrape/tests valid) |
| `voicegod_engine_dead{engine}` | gauge | `EngineDead(engine, bool)` | 1 when DEAD; 0 on READY/RESTARTING/shutdown |
| `voicegod_engine_restart_backoff_seconds` | histogram | `ObserveEngineBackoff(d)` | observed backoff duration before each respawn attempt |
| `voicegod_engine_kill_abandoned_total{engine}` | counter | `EngineKillAbandoned(engine)` | `killBounded` timed out and group SIGKILL was issued |

Wiring: add `Metrics *metrics.Registry` to `enginehost.Config` (set in
`cmd/voicegod/main.go` next to `routerAdapter` construction; `-lint` passes
nil) and call the methods from the manager at the transitions in §1.1.
State gauge updates must use a small mutex-guarded map inside `Registry`
(cold path; not on the audio hot path). Prometheus exporter emits sorted
`engine`/`state` labels; `Snapshot` gains a sorted slice or map of engine
states for the periodic log/reporter. Existing `EngineExclusion()` keeps
working; also add `EngineExclusionFor(engine)` if labels are wanted (optional).

Logs (structured, stable fields): every transition logs `engine`, `from`,
`to`, `cause` (for crashes), `attempt`, `max_attempts`, `backoff_ms`,
`restart_in_ms`; `killBounded` timeout logs `pid`, `pgid`, `timeout`;
`RestartOnWedge` logs `engine`, `source="dispatcher_wedge"`.

**Backoff budget reset (crash-loop guard).** Today `attempts = 0` on every
successful handshake (`plugin.go:320,653`). An engine that crashes every
second never reaches DEAD. Add `Config.StableResetAfter` (default 60 s, tests
override to ~50 ms): after a respawn reaches READY, start a timer; reset
`attempts` to 0 only if the plugin stays READY for the window (or after a
successful `Synthesize`? simplest: timer). A crash before the window keeps
consuming the remaining budget. Document the change in SPEC_V2 §6. If the
orchestrator wants zero behavior change for this sprint, make the default
0 (off) and keep the field for tests; recommended default is 60 s because
systemd `Restart=on-failure` + DEAD both exist but only the daemon knows the
engine crashed.

### 1.5 Shutdown ordering with per-phase budgets (caller ctx honored)

**Current defects.**
- `cmd/voicegod/main.go:513` creates one `graceCtx` shared by server,
  dispatcher, supervisor, metrics, pprof (`:517-545`); an earlier phase can
  starve later ones, and dispatcher `closeArbiters` is skipped if the caller
  ctx expires (`internal/dispatch/dispatch.go:609-656`).
- `Server.Serve`'s close-watcher calls `s.Shutdown(ctx)` with the already
  cancelled root ctx (`internal/server/server.go:340-353`), which cancels
  every session and closes its connection immediately on SIGTERM; the later
  `srv.Shutdown(graceCtx)` only waits.
- `main.go` error paths (`:330,361,368,375,392`) call
  `shutdownSupervisor(rootCtx, ...)`; if rootCtx is already cancelled (SIGINT
  during startup) `Shutdown` returns `ctx.Err()` immediately while managers
  keep tearing down in the background and the process exits — orphans
  without Pdeathsig.
- `Supervisor.Shutdown` (`supervisor.go:383-411`) cancels `s.ctx` and waits
  on `shutCtx`, but per-plugin teardown uses fixed `context.Background()`
  timeouts (`plugin.go:677`) and `killBounded` can wait up to 3 s + go-plugin
  2 s, often exceeding a 5 s total grace.

**Contract: phases, order, budgets.** `main` computes one overall deadline
from `-shutdown-grace` (and from the optional caller ctx if `run` is ever
called with one; today `run` uses `context.Background()`, keep the signature
`run(ctx, cfgPath, grace)` so tests can pass a short/deadline ctx). Define
phase budgets as fractions of the remaining time with fixed reserves so late
phases always get a slot:

| Phase | Action | Budget (default grace 5 s; configurable) | Reserve kept for later |
|---|---|---|---|
| 0. Stop accepting | close listeners (do not unlink an activated socket); close `shutdownCh` | non-blocking | — |
| 1. Session drain | allow sessions to flush pending replies and (P1) finish admitted active requests up to the phase deadline; then cancel remaining sessions and close conns, wait `s.wg` | `sessionBudget = min(remaining, 20% grace)` | 80% |
| 2. Dispatcher drain | stop admission; cancel queued; wait workers (P0) or let active finish until deadline (P1); then cancel active, wait workers | `dispatcherBudget = min(remaining, 40% grace)` | reserve `engineReserve` (35%) + `sinkReserve` (10%) |
| 3. Engine shutdown | `Supervisor.Shutdown(engineCtx)`: parallel per-plugin Shutdown RPC → bounded Kill → group SIGKILL; wait managers | `engineBudget = remaining - sinkReserve` | `sinkReserve = max(500 ms, 10% grace)` |
| 4. Sink close | `Dispatcher.CloseSinks(sinkCtx)`: close all arbiters/handles after workers *and* engines stopped (SPEC §3 order) | `sinkBudget = remaining` (at least 500 ms reserved) | 0 |
| 5. Auxiliary stop | metrics reporter final snapshot, pprof `Shutdown`, TLS watcher stop, wait `serveErr` | remaining | 0 |

Deadline helper (in `cmd/voicegod/shutdown.go`, pure function, unit-tested):

```go
// phaseDeadline returns min(parent.Deadline, now+budget, now+remaining-reserve).
// If parent has no deadline, now+budget caps the phase.
func phaseDeadline(parent context.Context, now time.Time, budget, futureReserves time.Duration) (context.Context, context.CancelFunc)
```

Rules:
- **Caller ctx is a hard upper bound.** No phase may wait past `parent`
  deadline. When `parent` is already expired at phase entry, each component
  must still perform **synchronous non-blocking initiation** of teardown
  (close listeners, cancel workers, send SIGKILL to known engine process
  groups, request sink close) and return immediately; it must not start a
  blocking wait.
- **Total wall time** of phases 0-5 ≤ `grace + 250 ms` scheduler slack (target
  measured, §8). `TimeoutStopSec` in units = `grace + 5 s`.
- **Error paths** in `main` (after supervisor construction, before normal
  run) use a fresh `context.WithTimeout(context.Background(), grace)` —
  never the possibly-cancelled `rootCtx`. Keep startup errors bounded by the
  same helper; if `grace <= 0` use the component defaults.
- **`-shutdown-grace <= 0`** is rejected by config/flag validation or treated
  as "force abort": no drain waits, synchronous cancellations + group kills
  only; still close arbiters best-effort with a 250 ms internal floor? No —
  honor ctx: request close non-blocking and return.

**Component API changes (exact):**

- `internal/server`:
  - Add `func (s *Server) StopAccepting()`: idempotent; closes every
    bound transport listener (`ln.Close()`), sets `accepting=false`, closes
    `shutdownCh` for accept-loop wakeups; does **not** cancel or close
    sessions. `Serve(ctx)` on `ctx.Done()` calls `StopAccepting()` only and
    returns once `acceptWG` drains (remove the `s.Shutdown(ctx)` call in the
    close-watcher).
  - Add `func (s *Server) Started() <-chan struct{}`: closed after all
    accept-loop goroutines have been launched (used for READY notification,
    §2.1). `Serve` closes it once at start.
  - `Shutdown(ctx)` semantics: one-time initiate = `StopAccepting()` + flip
    `shuttingDown` + cancel sessions + close their conns; then wait
    `shutdownDone` against **each caller's own ctx** (already structured
    this way at `server.go:501-544`; keep).
  - P1: add `func (s *Server) DrainSessions(ctx context.Context) error`:
    stop accepting; for each session set a drain flag so new SPEAK/CHAR/KEY/
    SOUND_ICON get a clean error reply (existing reply profile) and idle
    sessions exit after flushing `writeCh`; wait until all sessions that have
    no active dispatcher request have exited or ctx expires. Then
    `Shutdown(sessionCtx)` force-closes the remainder (and still cancels
    in-flight requests via dispatcher phase). Keep the default P0 path
    simple: `StopAccepting` → dispatcher drain/cancel → `Shutdown`.
- `internal/dispatch`:
  - Keep `Shutdown(ctx)` but split the close:
    - `func (d *Dispatcher) Shutdown(ctx context.Context) error`: one-time
      `shutdownCh` close, cancel workers/root, wait `wg` against ctx, do
      **not** close arbiters; return ctx error on timeout.
    - `func (d *Dispatcher) CloseSinks(ctx context.Context) error`: close all
      output arbiters concurrently (existing `closeArbiters`), idempotent;
      must be callable even if `Shutdown` timed out (workers may still be
      unwinding, so it must not assume `wg` zero; arbiters refuse new leases
      on `ErrShutdown`; the executor wedge timer bounds a hung Close).
    - P1: `func (d *Dispatcher) Drain(ctx context.Context) error`: stop
      admission (`Enqueue` returns `ErrShutdown`), cancel queued requests
      with `703`, wait active requests until ctx deadline, then cancel
      active and return; leaves sink close to `CloseSinks`. `Shutdown`
      remains immediate-cancel so existing dispatcher tests keep their
      contract; `main` uses `Drain` then `Shutdown` then `CloseSinks`.
- `internal/plugin`:
  - `Supervisor.Shutdown(shutCtx)`:
    - `s.cancel()` triggers manager teardown as today, but capture
      `deadline, hasDeadline := shutCtx.Deadline()` in the supervisor and
      publish it (atomic int64 or context field) so `teardownOnExit` derives
      `teardownCtx` via `context.WithDeadline(background, min(deadline,
      per-step cap))`. With no deadline, use the configured per-step timeouts
      unchanged.
    - When `shutCtx` expires before managers exit: synchronously send
      SIGKILL to every live plugin process group (using recorded pids) before
      returning, so no engine outlives `Shutdown` (I-P1).
    - Return `shutCtx.Err()` on timeout as today; managers continue bounded
      cleanup in the background; `Pdeathsig` + unit cgroup are backstops.
  - `teardownOnExit` uses `teardownCtx` for the Shutdown RPC and
    `killClientBounded`; skip the RPC if the deadline has passed.
- `cmd/voicegod/main.go`: replace the inline `graceCtx` block with an
  orchestrator (`shutdownAll`) implementing the phase table; emit one INFO
  log per phase with `phase`, `duration_ms`, `err`; emit a final
  `voicegod: stopped total_ms=... phases_ok=true/false`.

**Failure modes / semantics:**
- Session writer blocked on a non-reading client: `Shutdown` closes the conn
  before waiting (existing fix path); phase 1 waits bounded, then proceeds.
- Dispatcher worker stuck in a sink Write: phase 2 expires, cancels worker
  ctx; phase 4 `CloseSinks` uses the arbiter executor wedge timer and returns
  ctx.Err; a stuck sink op does not hold the process open past grace.
- Engine ignores Shutdown RPC: phase 3 expires → synchronous group SIGKILL;
  Shutdown returns within budget.
- Already-expired ctx: all phases initiate without waiting; process exits;
  Pdeathsig/systemd cgroup reap children.
- Backpressure during shutdown: `Enqueue` returns `ErrShutdown`; sessions
  reply with the existing shutdown error (no new queue entries); arbiters
  reject new leases with `ErrShutdown`.

### 1.6 On-disk temp plugin artifacts: runtime dir, stale reaping, tests

There are two distinct classes of "temp plugin" artifacts; both leak today:

1. **Runtime go-plugin socket dirs.** go-plugin creates
   `os.MkdirTemp(TempDir, "plugin-dir")` (`go-plugin@v1.8.0/client.go:705`)
   under `os.TempDir()` and deletes it only inside `Client.Kill`
   (`client.go:516`). SIGKILL of `voicegod` leaks one per plugin; killing a
   plugin whose `Kill` hangs leaks it too.
   - Contract: pass `UnixSocketConfig.TempDir = <runtimeBase>/plugins` (§1.2).
   - At startup, after the UNIX instance lock is acquired (so only one live
     daemon owns the directory), remove stale `plugin-dir*` entries under
     `<runtimeBase>/plugins` provided they are older than this process start
     and owned by our uid (never follow symlinks; use `Lstat` and check mode
     `IsDir`). Create the directory 0700.
   - On `killClientBounded` completion and at the end of `Supervisor.Shutdown`,
     best-effort `RemoveAll` of any `plugin-dir*` left after all plugins are
     dead; if a `Kill` goroutine was abandoned, leave its dir until next
     startup reap.
   - `runtimeBase` creation/ownership: if `$XDG_RUNTIME_DIR` is set, use
     `$XDG_RUNTIME_DIR/voicego`; else `os.TempDir()/voicego-<uid>` 0700.
2. **Test-built plugin binaries** (pre-existing leak, ~200 MB/run):
   `os.MkdirTemp("", "voicego*-bin-")` in `internal/plugin/harness_test.go:28`,
   `internal/plugin/{espeak,espeak_ng,piper,rhvoice}_integration_test.go`,
   `internal/plugin/warmup_real_test.go:72,101`,
   `cmd/voicegod/integration_stub_test.go:42`,
   `cmd/voicegod/integration_{heterorate,espeak_ng,piper}_test.go`.
   Today `scripts/with_test_tmp.sh` cleans the whole run TMPDIR, but direct
   `go test ./internal/plugin` still leaks.
   - Contract: a shared test helper (e.g. `internal/testutil/pluginbin` or a
     `TestMain` per package) creates one temp dir per test binary, caches the
     built binaries there, and removes the dir in `TestMain` after
     `m.Run()`. Respect `VOICEGO_TEST_TMP_ROOT` if set (for the short-socket
     limit); keep path length under the AF_UNIX limit. This is P1-2
     (test-engineer), files disjoint from production changes.
3. **Profiles/stack dumps.** `main.go` SIGUSR2 writes
   `/tmp/voicegod-<pid>-<ts>-*.{pprof,txt}`; engines write
   `/tmp/voicego-engine-<name>-<pid>.stack` and pprof bundles. Move the
   daemon's SIGUSR2 bundle base to `$XDG_STATE_HOME/voicego/profiles` (fall
   back to `/tmp` only if the state dir is unavailable) so
   `ProtectSystem=strict` + `StateDirectory` (§4) is sufficient and files
   survive in the user's durable state directory. Engine stack/pprof paths can
   stay under `/tmp` (diagnostic, O_EXCL) or follow the same env if
   `XDG_STATE_HOME` is forwarded; document whichever is chosen. Update
   `contrib/systemd/README.md` and `docs/DEPLOYMENT.md` (currently claim
   `/tmp`).

---

## 2. sd_notify readiness/watchdog and systemd socket activation

### 2.1 `internal/sdnotify` package (new, stdlib only)

API sketch (small, testable, no global state):

```go
package sdnotify

// Notify sends a newline-joined state string (e.g. "READY=1") to
// $NOTIFY_SOCKET. It is best-effort: a missing/unsupported socket returns
// nil with sent=false; errors are bounded by a short write deadline.
func Notify(state string) (sent bool, err error)

// NotifyTo sends to an explicit socket path (abstract names start with '@').
func NotifyTo(socketPath, state string) error

// Watchdog returns the keepalive interval (WATCHDOG_USEC/2) and true when
// the environment requests a watchdog for this pid. WATCHDOG_PID, if set,
// must equal os.Getpid() or the watchdog is disabled.
func Watchdog() (interval time.Duration, enabled bool)
```

Protocol details:
- Address: `NOTIFY_SOCKET` beginning with `@` maps to Linux abstract
  namespace (`\x00` + rest); otherwise a filesystem `unixgram` path. Use
  `net.DialUnix("unixgram", nil, addr)` with a deadline (e.g. 100 ms); close
  after send. Never block startup or shutdown on a notify error.
- Messages: `READY=1`, `STOPPING=1`, `WATCHDOG=1`, `RELOADING=1` (optional
  for SIGHUP mTLS reload followed by `READY=1`; not required by this
  contract). Do not send `MAINPID=` (we are the main pid under systemd).
- `WATCHDOG_USEC` parse with overflow guard; clamp interval to ≥ 100 ms and
  ≤ 30 s; `WATCHDOG_PID` mismatch disables. Unset `NOTIFY_SOCKET`/watchdog
  env in engine children (§1.2).

### 2.2 Readiness, stopping and watchdog semantics in `voicegod`

- **READY point.** Send `READY=1` only after: config load+validate; supervisor
  `Boot` succeeded (zero-engines-fatal passed); sinks constructed; TLS manager
  started; `server.New` bound all listeners; `srv.Serve` goroutines launched
  (`<-srv.Started()`); optional prewarm goroutine started. Then log
  `voicegod: ready` and `sd_notify READY=1`. Do not send READY before accept
  loops can accept a connection; this is what fixes systemd reporting active
  while ports are unbound. If `Notify` reports sent=false (not under
  systemd), continue unchanged.
- **STOPPING.** Immediately after SIGTERM/SIGINT is observed and before drain
  phases, send `STOPPING=1` and log. This lets systemd distinguish graceful
  stop from watchdog/hang and (per systemd) disarms the watchdog during
  deactivation; verify on the target systemd version.
- **Watchdog pinger.** If `Watchdog()` is enabled, start one goroutine owned
  by `run`'s context:
  - Tick at `interval`; send `WATCHDOG=1` **only if** the health predicate
    passes:
    - `serverHealthy()`: `Serve` not returned and every accept loop's
      `alive` atomic is set (set in `acceptLoop` entry, cleared on exit;
      independent of idle traffic; liveness without imposing read deadlines).
    - `enginesHealthy()`: no boot failure, supervisor not closed, and at
      least one engine is in a non-terminal state (`READY`, `BUSY`,
      `HANDSHAKING`, `RESTARTING`, or lazy `REGISTERED`). If every engine is
      `DEAD`/`EXCLUDED`, withhold keepalive so systemd restarts the daemon
      and resets the restart budget. During a single engine's backoff/handshake
      the predicate stays true (bounded by other engines or the same engine
      being non-terminal); this avoids false restarts during a 30 s piper
      handshake. `RESTARTING` counts as non-terminal only while attempts
      remain; when DEAD, predicate fails.
  - If the predicate fails, log WARN once per interval (rate-limited) and do
    not send. Do not exit the process ourselves; systemd's watchdog is the
    supervisor of last resort. If no systemd watchdog is configured, still
    evaluate the predicate? No — only log at state transitions (avoid noise).
  - During shutdown (`STOPPING=1` sent), stop sending keepalives.
  - Inject the ticker/clock and socket sender for tests (interface
    `notifier` + fake clock or short intervals).
- **Failure modes:** notify socket unavailable → `sent=false`, log debug once;
  `WATCHDOG_PID` mismatch → ignore; clock skew irrelevant (interval from
  `WATCHDOG_USEC`); watchdog goroutine panic recovered via `safego` and
  logged (systemd then times out and restarts).
- **`-lint` mode:** never sends READY/STOPPING/WATCHDOG (the process exits;
  systemd is not waiting on it; ignore `NOTIFY_SOCKET`).

### 2.3 Socket activation for the UNIX transport

**Environment protocol (systemd `sd_listen_fds(3)`):**
- Activation applies only when `LISTEN_PID == os.Getpid()` and `LISTEN_FDS`
  parses to `N >= 1`. Otherwise **graceful fallback** to today's
  `UnixTransport.Listen` behavior (create dir, flock, stale-probe, bind,
  chmod 0600, unlink on close). If `LISTEN_FDS` is set but `LISTEN_PID`
  differs, log WARN once and ignore (do not close foreign fds).
- FDs are `3 .. 3+N-1`; names from `LISTEN_FDNAMES` (colon-separated, default
  `"unknown"` when absent; pad/truncate per systemd rules). Select the UNIX
  listener by name order: exact `"voicego"` (unit sets
  `FileDescriptorName=voicego`), else `"ssip"`, else the sole fd when `N==1`.
  Any fd not selected is closed (with a WARN) so it is not leaked to children.
  If `transports.unix.enabled` is false while a UNIX fd is passed → startup
  error (configuration and systemd unit disagree). If more than one UNIX
  candidate exists → startup error naming indices/names.
- Claiming: for the selected fd, `os.NewFile(uintptr(fd), "systemd-unix")` →
  `net.FileListener(f)` (dups with `CLOEXEC`) → close the `os.File` so the
  original fd is released. Require `*net.UnixListener` (AF_UNIX, SOCK_STREAM);
  otherwise error. `uln.SetUnlinkOnClose(false)`.
- **Path/config validation.** For a pathname socket, `ln.Addr().(*net.UnixAddr).Name`
  gives the bound path. Compare `filepath.Clean(addr)` with
  `filepath.Clean(cfg transports.unix.path)` (config already env-expanded
  once by `Load`). Mismatch → startup error: `socket activation: inherited
  fd is bound to X but transports.unix.path is Y`; fail before serving.
  Verify inode identity: `syscall.Fstat(f.Fd())` vs `os.Lstat(configuredPath)`
  must both be sockets with the same `(dev, ino)`; mismatch → startup error
  (path was unlinked/replaced; clients would not reach us). Abstract-namespace
  inherited sockets (`Name` starts with `@` or NUL) are rejected in this
  sprint because config validation expects a filesystem path.
- **Instance lock interaction.** Always take the sidecar flock
  `<path>.lock` (existing `acquireLock`, `unix.go:170-199`) before using an
  inherited fd. This still prevents a manually launched second instance from
  operating the same path while the socket-activated instance runs. Do not
  `MkdirAll` the parent (systemd owns/creates it via `DirectoryMode=`); if
  the lock file cannot be created, fail and report. If the lock is held, fail
  loudly and do **not** close/unlink anything at the path (inherited fd is
  closed only at process exit; systemd still owns the socket).
- **Stale-socket logic interaction.** In activation mode skip
  `removeStaleSocket` entirely and never unlink the path on Close:
  `ownedSocket = false`; `Close` closes only the dup listener fd and releases
  the lock. In non-activated mode behavior is unchanged (`removeStaleSocket`
  probes a live listener and refuses; `Close` unlinks only our inode).
- **Transport API change.** Refactor `internal/transport/unix.go` so
  `UnixTransport` has two construction paths:
  - `NewUnix(path)` (unchanged exported API) + `Listen(ctx)` for standalone.
  - `NewUnixFromListener(path string, ln *net.UnixListener)` (or
    `NewUnixActivated(path)`) where `Listen(ctx)` takes the instance lock,
    verifies `path` vs `ln.Addr()`/inode, sets `ownedSocket=false`, marks
    `activated=true`, and returns without binding/unlinking.
  Activation detection lives in `cmd/voicegod/activation.go` (pure
  `ParseListenFDs(env map[string]string, pid int) (fds []fdInfo, err error)`
  for unit tests) and is passed to `buildListeners`. The old `UnixTransport`
  path used through `transport.NewUnixPlugin`/`NewUnixMTLSPlugin` keeps
  working; add an activated variant for the plain UNIX plugin (mTLS on an
  activated UNIX socket can wrap the same inherited listener; if mTLS +
  activation combination is not implemented in this sprint, return a clear
  startup error and document it in §9).
- **Config validation additions** (`internal/config/validate.go` near
  `:234`): `transports.unix.path` must be absolute, cleaned, contain no NUL,
  and be ≤ 100 bytes (leave margin under Linux's 108-byte `sun_path`; systemd
  enforces its own limit). Relative paths are rejected at boot and `-lint`.
  `-lint` cannot know whether systemd will pass an fd; it validates the path
  shape only.
- **Systemd unit** `contrib/systemd/voicegod.socket`:
  ```ini
  [Unit]
  Description=VoiceGo SSIP socket
  [Socket]
  ListenStream=%t/voicego/voicego.sock
  SocketMode=0600
  FileDescriptorName=voicego
  DirectoryMode=0700
  RemoveOnStop=true
  [Install]
  WantedBy=default.target
  ```
  The service unit uses `Requires=voicegod.socket`, `After=voicegod.socket`
  (or a drop-in for socket-activation installs) and must **not** set
  `PartOf=voicegod.service` on the socket unit (that removes the restart
  window). `RuntimeDirectory=` ownership conflict: verify on the target
  systemd whether the service's `RuntimeDirectory=voicego` removal on stop
  deletes the socket unit's directory/socket; contract requires the
  platform engineer to verify with a transient user unit (§7) and choose:
  (a) omit `RuntimeDirectory=` from the socket-activated service (socket unit
  `DirectoryMode` creates the dir), or (b) have the socket unit own the
  directory and set `RuntimeDirectoryPreserve=yes` on the service. Do not
  ship an unverified combination.
- **Restart/backlog semantics.** On SIGTERM the daemon closes its dup
  listener; the systemd socket remains listening. New connects are queued in
  the kernel backlog until the new instance accepts (no connection refused,
  no ENOENT). `RestartSec=1s` shrinks the window. Clients that already
  connected to the old instance get EOF/703 after drain and reconnect.
- **Failure modes:** `FileListener` fails → close all fds, fail startup;
  wrong fd type → fail; path mismatch/inode mismatch → fail; lock busy →
  fail; `LISTEN_FDS=0` → fallback to standalone bind; `LISTEN_PID≠pid` →
  fallback + WARN; daemon started manually while socket unit active → lock
  or live-socket probe refuses (existing behavior, no unlink).

---

## 3. JACK server-restart / recovery

### 3.1 Additive sink API (versioned, optional)

`pkg/api/sink` already gained the optional `Diagnostics` interface in the
in-flight latency work (`pkg/api/sink/sink.go` "Diagnostics is an optional,
additive extension"). Follow the same pattern. Add `pkg/api/sink/events.go`:

```go
package sink

// EventKind identifies an asynchronous device lifecycle change reported by a
// sink that implements EventSource. Kinds are additive; unknown kinds must be
// ignored by the consumer (forward compatibility).
type EventKind uint8

const (
    EventUnknown EventKind = 0
    // EventDeviceLost: the backend lost its device/server (e.g. jackd exited,
    // ALSA -ENODEV). The current handle is unusable; the owner must close it
    // and open a fresh instance. In-flight audio is lost.
    EventDeviceLost EventKind = 1
    // EventDeviceReset: the backend is still alive but its device geometry
    // changed in a way the current handle cannot serve (JACK sample-rate
    // change). Same recovery as lost, but Reason carries the new rate if known.
    EventDeviceReset EventKind = 2
)

type Event struct {
    Kind   EventKind
    Reason string // human-readable, bounded, for logs; optional
    // SampleRate is set for EventDeviceReset when the new device rate is known.
    SampleRate int
}

// EventSource is an optional, additive interface a Plugin may implement.
// Events returns a channel that carries asynchronous device events. The sink
// must:
//   - create the channel before Open and return the same channel on every call;
//   - send without blocking (buffered ≥ 1, coalesce duplicates);
//   - close the channel exactly once during Close, after no more events can be
//     sent (the consumer stops listening before calling Close);
//   - never allocate, log, or enter the Go runtime from an RT/C callback: the
//     callback only sets an atomic flag; a non-RT monitor goroutine emits.
// Receiving from a closed channel yields zero values: consumers must check
// ok and disable the select arm.
type EventSource interface {
    Events() <-chan Event
}
```

Add `EventSource bool` to `sink.Caps` (set true by jack2 when it implements
the interface) so arbitration/logging can report capability without a type
assertion; no existing required method changes, default and test fakes stay
valid. Document the minor-version note in the package doc (sink API additive
since 2026-12).

### 3.2 `plugins/output/jack2` changes (c-cpp-engineer)

Current state: `backend_jack.go` opens the client (`:236-368`), registers
only the process callback, activates, connects via `jack_get_client_name`
(`connectPort :372`), and closes with `jack_deactivate`/`jack_client_close`
(`:450-471`). No `jack_on_shutdown`, no `jack_on_info_shutdown`, no sample-rate
callback (`platform anamnesis` A-03). Monitor polls underruns every 250 ms
(`monitor.go`). Writer `stop()` already avoids closing `cmdCh` in the current
tree; verify at implementation time.

Exact changes:
1. **C shim (`backend_jack.go` C block and helpers):**
   - Extend `voicego_jack_ctx` with `_Atomic int shutdown_flag`,
     `_Atomic int rate_changed`, `_Atomic int shutdown_status`.
   - Register `jack_on_info_shutdown(client, voicego_jack_info_shutdown_cb, cctx)`
     when the header provides it; callback signature takes
     `(jack_status_t code, const char *reason, void *arg)` and only stores
     `code`/flag (no allocation, no Go). Fallback to `jack_on_shutdown` with
     the same flag if `jack_on_info_shutdown` is unavailable. Register before
     `jack_activate`.
   - Register `jack_set_sample_rate_callback(client, cb, cctx)`; callback sets
     `rate_changed=1` and returns `0` (accept). The Go side treats this as
     `EventDeviceReset` and lets the arbiter reopen; a rate change is not
     serviced in place.
   - Add C accessors `int voicego_jack_take_shutdown(ctx, int *status)` and
     `int voicego_jack_take_rate_change(ctx)` (atomic exchange to 0). Safe to
     call from the monitor goroutine; never from the RT process callback.
   - Keep the process callback untouched (pure C, lock-free ringbuffer).
2. **`jackHandle` interface (`backend.go`):** add
   `deviceStatus() (lost bool, resync bool, status int)` (or two methods);
   stub (`backend_stub.go`) returns false and gets a test-only
   `injectDeviceLoss(code int)`/`injectRateChange(rate int)` hook used by
   package tests. No exported API change.
3. **`jack2Sink` / `jack2.go` / `monitor.go`:**
   - Create `events chan apisink.Event` (cap 1) in `Plugin.Open` (or
     `NewAPIPlugin`, same channel for the sink's lifetime) and pass it to the
     monitor.
   - Monitor tick (keep 250 ms for underruns; add independent device-health
     poll at 100 ms, or poll both every 100 ms and log underruns on the
     existing cadence): call `deviceStatus()`. On lost → emit
     `Event{Kind: EventDeviceLost, Reason: fmt.Sprintf("jack status 0x%x", status)}`
     once (non-blocking send, coalesce); on resync → emit
     `Event{Kind: EventDeviceReset, SampleRate: ...}` once. Do not emit
     duplicates.
   - Writer: add `ErrDeviceLost` sentinel in `plugins/output/jack2/errors.go`.
     `serveWrite`/`serveDrain`/`serveCancel` check `handle` device status and
     fail fast with `ErrDeviceLost` (wrapped) instead of polling a dead
     ringbuffer; `submit` returns promptly for new commands when lost. Leave
     `Close` semantics: `stop()` must not wait for the RT thread to drain a
     dead server; `handle.close()` ignores `JackServerError` / nonzero
     `jack_deactivate` after loss (log debug) but still frees ringbuffer/ctx
     only after `jack_client_close` returns (it is the libjack thread-join
     point). `close()` remains idempotent via `sync.Once`.
   - `APIPlugin` (`apisink.go`): implement
     `Events() <-chan apisink.Event` forwarding the sink channel (create in
     `NewAPIPlugin` even before Open; same channel after Open); set
     `Info().Caps.EventSource = true`; `Close()` stops monitor/writer, then
     closes the events channel exactly once (guard with `sync.Once`; after
     `p.sink = nil`).
   - `stats`/`monitor` underrun counter unchanged (`Diagnostics`).
4. **Config:** no new required keys. Optional (not this sprint): `reconnect`
   policy lives in the arbiter, not the sink.

Failure modes:
- jackd exits: `jack_on_info_shutdown` sets flag; monitor emits
  `EventDeviceLost` within ≤100 ms; active lease fails; arbiter closes handle
  and reopens on next lease. If the callback is never invoked (older libjack
  variant), a `Write` returns `jack_ringbuffer_write` success even with an
  inactive client, so **polling `jack_client_get_status`/`jack_status` must be
  part of `deviceStatus`** as a fallback: add a C helper that checks the
  client's server state (e.g. `jack_get_sample_rate(client)`/internal status
  flag; libjack sets client inactive after server shutdown; verify API on
  installed 1.9.22 headers) or detect stalled RT consumption in the monitor
  (readSpace unchanged while streaming for > 2 periods + ring full). Pick a
  deterministic check and document which libjack symbol is used.
- Sample-rate change: `EventDeviceReset` → reopen at new rate; pending
  utterance fails once (cannot resume mid-stream); next utterance resamples
  to the new device rate.
- Server down at Open: unchanged `JackNoStartServer` → Open error → arbiter
  open-failure backoff; next SPEAK retries per backoff.

### 3.3 Arbiter device-loss / reopen semantics (`internal/dispatch`)

Current state: arbiter records `broken`/`brokenCause` when a device op
returns a non-ctx error or a stuck op returns
(`arbiter_control.go:424-455,1226`), and `progressOnce` closes the broken
handle then reopens for waiters via `SinkFactory` (`:658-738,1182-1225`).
There is no asynchronous event input.

Exact changes:
1. Add `eventCh <-chan apisink.Event` to `outputArbiter` (control-owned).
   In `finishOpen` (`arbiter_control.go` ~881), after a successful Open,
   type-assert `plugin.(apisink.EventSource)`; if present, capture
   `plugin.Events()`; if nil, leave `eventCh=nil`. Do the same for a reused
   configed plugin path.
2. In `run()`'s select, add `case ev, ok := <-a.eventCh:`:
   - `!ok`: set `a.eventCh = nil` (disable; do not treat as loss); continue.
   - `ev.Kind == EventDeviceLost || EventDeviceReset`:
     call `a.handleDeviceEvent(ev)`.
   - unknown kind: ignore, debug log once.
3. `handleDeviceEvent(ev)` (control goroutine):
   - If `a.handle == nil` or `a.handleClosing`, ignore (stale).
   - Record metric `SinkDeviceLoss` (new counter:
     `voicegod_sink_device_loss_total{module,kind}` with fixed kind
     `lost`/`reset`) and log WARN with module/kind/reason.
   - `markHandleBrokenLocked(errorFromEvent)`.
   - If `a.active != nil && !a.active.terminalDone && !a.active.released`:
     revoke the active lease **without** counting a priority preemption:
     `l.revoked = true; l.closePreempted(); l.cancel()`;
     `rejectQueuedLeaseOps(l)`; set `a.barrier = l` if nil (or keep existing
     barrier). The worker's in-flight `Write`/`Drain` returns a ctx error or
     `ErrDeviceLost`; `completeDeviceOp` records the lease's terminal state.
   - Do not fail queued waiters; they will open a fresh handle after close.
   - Set `a.eventCh = nil` once handle is going to be closed (stop reading).
4. `queueResidualCancel` (`arbiter_control.go:587`): if
   `a.handle == nil || a.broken`, do not issue a device `Cancel`; mark
   `l.cancelled = true; l.terminalDone = true; l.cancelQueued = false` and
   clear the barrier in `advanceBarrier`. This avoids calling into a dead
   backend and prevents an async-loss utterance from stalling reopen.
5. Reopen path: `progressOnce` sees `broken && handle != nil` →
   `scheduleHandleClose` (executor Close, bounded by `sinkCloseWait` 500 ms)
   → once `handle == nil` and waiters exist, `startOpenIfPossible` creates a
   fresh plugin from `SinkFactory` (the factory is already wired in
   `main.go`), applies existing open timeout/backoff/late-open caps. Device
   loss does not consume open-failure backoff unless Open itself fails.
   Deliverable: queued lease waits (no error) across loss+reopen; active
   lease ends with error.
6. `completeDeviceOp`: any non-ctx error from Write/Drain/Cancel continues
   to `markHandleBrokenLocked` (already), including `ErrDeviceLost`; no
   special string matching. Add metric on reopen success? existing
   `SinkOpensOK` covers it; optional `SinkReopens` derived.
7. Extend `Lease`/worker error mapping (`internal/dispatch/triple.go`): a
   lease `Write`/`Drain` error caused by device loss is a sink failure
   (`ErrorSink`, wire 502/703 per existing profile). It is not retried
   automatically because the engine stream cannot be rewound. A queued
   request that had not yet written is transparently retried on the new
   handle.
8. `Dispatcher.Close(ctx)`/`CloseSinks`: ensure control loop exits cleanly
   even if `eventCh` has an unread buffered event; close order remains
   close-after-workers; `handleDeviceResult` / `finalizeClose` unchanged.
9. Shutdown race: `EventSource` channel is closed by the sink during
   `execClose`; the arbiter must have already cleared `eventCh` before
   scheduling close (step 3) or treat `!ok` as disable. Test this.

### 3.4 Tests that do not need audio

- `plugins/output/jack2`: fake `jackHandle` via `Plugin.openBackend` seam;
  emit loss from fake; assert monitor emits exactly one event within
  2× poll interval; Write/Drain return `ErrDeviceLost`; Close idempotent and
  does not hang when fake close returns error; default-tag stub exposes
  `injectDeviceLoss` for package tests. Real-tag compile stays in `make gate`;
  no libjack at runtime.
- `internal/dispatch`: a `hookSink` implementing `Plugin + EventSource`;
  cover: loss during active Write (active returns error, waiter waits),
  loss+reopen with factory returning a second handle (waiter succeeds on
  handle #2, handle #1 closed exactly once, no overlap), EventDeviceReset,
  channel close while idle (no spin, no event storm), loss while broken/close
  pending, loss during queued lease (no `Cancel` on dead handle), metrics.
- Optional `/live-test`: run a private `jackd -d dummy --server-name
  voicego-test-$$` in its own process group, start a test client, SIGTERM
  that jackd only, verify recovery; always terminate only the process group
  started by the test. Never touch the owner's JACK/PipeWire.

---

## 4. systemd units: watchdog, RT limits, sandbox and durable paths

### 4.1 Paths and sandbox facts (current vs target)

| Item | Current | Target / conflict resolution |
|---|---|---|
| Config | `%h/.config/voicego/voicego.toml` (read-only) | unchanged; under `ProtectSystem=strict`, `ProtectHome=read-only` read is allowed |
| Socket | `%t/voicego/voicego.sock`, created by daemon via `RuntimeDirectory=voicego` (0700) | standalone: same; socket-activated: created/owned by `voicegod.socket` (`DirectoryMode=0700`, `SocketMode=0600`), service must not remove it on stop; lock file stays `<sock>.lock` in `%t/voicego` |
| Durable state/log | `StateDirectory=voicego` → `~/.local/state/voicego`; logs go to journald (no file log) | keep; make `%S/voicego` the supported durable path (`StateDirectory=voicego`); move SIGUSR2 pprof bundles from `/tmp` to `$XDG_STATE_HOME/voicego/profiles` (in `main`), engine stack dumps may stay `/tmp` until a separate cleanup |
| Writable paths under `ProtectSystem=strict` | `ReadWritePaths=%S/voicego %t/voicego` | keep; add `%t/voicego/plugins` and state profiles under `%S/voicego` (already inside); engine plugin model directories stay read-only |
| `ProtectHome=read-only` | present | keeps `%h/.local/bin`, `%h/.local/libexec/voicego`, `%h/.local/share/voicego` readable/executable; verify `StateDirectory` under home is writable (systemd bind-mounts StateDirectory; test in transient unit). If piper legacy model dir `/tmp/sherpapiper` is still used, `PrivateTmp=false` is required; migrate piper config to `%h/.local/share/voicego/piper` and then enable `PrivateTmp=true` (P1) |
| Rust/Go plugin sockets | go-plugin defaults to `/tmp/plugin-dir*` | move under `%t/voicego/plugins` (§1.2); compatible with `PrivateTmp=true` |
| `NoNewPrivileges`, `ProtectControlGroups`, `ProtectKernel*` | in default unit | keep; `ProtectControlGroups=true` is fine (we do not write cgroups) |
| `RestrictRealtime` | `false` in both units | keep `false` (JACK client RT thread via libjack needs RT; `RestrictRealtime=true` blocks it) |
| Memory limits | none (commented out) | keep none by default; document measurement procedure and that cgroup includes all engine children + piper voices (~50 MiB/voice) |

### 4.2 Unit plan (`contrib/systemd/`)

Replace the duplicated `.hardened` file with one `voicegod.service` plus an
optional socket unit and a clearly commented limits drop-in template. If the
orchestrator wants minimal churn, update both files identically first and
delete `.hardened` in the same PR when docs are updated.

`voicegod.service` (standalone install; socket-activation described in
contrib/systemd/README.md with the required `Requires=/After=voicegod.socket`
and `RuntimeDirectory` resolution from §2.3):

```ini
[Unit]
Description=VoiceGo SSIP-compatible speech server
Documentation=https://github.com/evgeniynekrasov/voicego
After=pipewire.service wireplumber.service pipewire-pulse.service
# If socket-activated, add:
# Requires=voicegod.socket
# After=voicegod.socket
StartLimitIntervalSec=120
StartLimitBurst=10

[Service]
Type=notify
NotifyAccess=main
WatchdogSec=30s
TimeoutStartSec=120s      # eager boot: 30 s handshake + 30 s warmup per engine in parallel
TimeoutStopSec=15s        # -shutdown-grace default 5 s + kill margin
Restart=on-failure
RestartSec=1s
SuccessExitStatus=0
ExecStart=%h/.local/bin/voicegod -config %h/.config/voicego/voicego.toml

KillMode=mixed
RuntimeDirectory=voicego
RuntimeDirectoryMode=0700
StateDirectory=voicego
StateDirectoryMode=0700

# Limits (see §4.3 for how user-manager hard limits are raised)
LimitNOFILE=8192
LimitMEMLOCK=64M
LimitRTPRIO=95
# Nice=0 (default). Do NOT set negative Nice unless the user's RLIMIT_NICE
# is raised; see §4.3.
# CPUAffinity= / AllowedCPUs= : leave unset on desktop; kiosks may pin (§4.3)

NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%S/voicego %t/voicego
PrivateTmp=false          # until piper model paths move out of /tmp
ProtectControlGroups=true
ProtectKernelModules=true
ProtectKernelTunables=true
RestrictRealtime=false
```

`voicegod.socket` as in §2.3. Verification requirement: do not claim the
strict sandbox works until the platform engineer runs a transient user unit
(with a temp config, null sink, stub engine, temp socket under `/tmp` or
`%t/voicego-test`) under `/live-test` and records the result. The hardened
unit's comment currently says strict sandboxing broke the go-plugin handshake
and is unverified; this sprint must resolve that contradiction by test, not
by comment.

### 4.3 Watchdog / RT limits guidance

- **LimitRTPRIO.** libjack grants the JACK callback thread SCHED_FIFO up to
  the process's `RLIMIT_RTPRIO` (typically 95). Under a systemd **user**
  manager, `LimitRTPRIO=` in the unit cannot exceed the hard limit the user
  manager inherited (login/PAM limits). Two supported profiles:
  1. *Single user, no root changes*: `PR_SET` limits stay; if JACK RT fails,
     run with the user's existing `rtprio`/`memlock` PAM limits
     (`/etc/security/limits.d/95-voicego.conf` with `rtprio 95`,
     `memlock 64M`, `nofile 8192`), re-login, verify
     `ulimit -r`/`ulimit -l` in `systemctl --user show-environment` context.
     Document exact commands; VoiceGo only warns on mlock failure.
  2. *Kiosk / system deployment*: root installs a user-manager drop-in
     `/etc/systemd/system/user@.service.d/10-voicego-limits.conf` with
     `LimitRTPRIO=95`, `LimitMEMLOCK=64M`, `LimitNOFILE=8192` (raises all
     user services; state the security trade-off in docs). For a system
     service, the unit's own `Limit*=` applies directly (usually systemd
     system manager runs with unlimited hard limits).
  `LimitMEMLOCK=64M`: JACK ringbuffer is 8 periods × period × 8 bytes
  (~64 KiB) plus libjack internals; 64M covers typical use and fails closed
  only for huge `ring_periods`. If `mlock` fails, monitor logs WARN (already
  `backend_jack.go:299-302`); document raising to `infinity` as override.
- **LimitNOFILE.** Default user soft limit is often 1024; config defaults are
  `max_connections=1000` per transport (UNIX + TCP = 2000) plus engines,
  pipes, sockets; 8192 is safe. Align with `ssip.limits` if operators raise
  limits.
- **Nice.** Leave at 0. Negative `Nice` requires `RLIMIT_NICE` or
  `CAP_SYS_NICE`; Go audio writer goroutines are not RT-scheduled anyway (the
  JACK callback thread is); do not raise priority by default and never
  override the project rule against raising priority in tests.
- **CPUAffinity / AllowedCPUs.** Desktop: unset; pinning VoiceGo competes
  with the rest of the desktop and hurts single-core laptop idle. Kiosk
  profile: optionally `AllowedCPUs=2-3` (cgroup cpuset v2, soft; or
  `CPUAffinity=2 3` in `[Service]` which sets the unit's cpuset directly)
  when the host reserves cores for audio; document that JACK/PipeWire threads
  run outside VoiceGo and are not pinned by this. `CPUWeight=200` is a
  gentler desktop option; optional, not default.
- **Watchdog alignment.** `WatchdogSec=30s`; daemon pings every 15 s when
  healthy. A healthy daemon whose only engine is in backoff still pings
  until DEAD; once DEAD the predicate fails and systemd restarts after
  ≤ 30 s. During stop the daemon sends `STOPPING=1`; verify watchdog
  disarm-on-stop on the target systemd.
- **Start/restart limits.** `RestartSec=1s` (fast reconnect for socket
  activation); `StartLimitIntervalSec=120`, `StartLimitBurst=10` prevents a
  tight crash loop from exhausting journald/CPU while still retrying a bad
  boot. Document `systemctl --user reset-failed voicegod` for operators.

---

## 5. Zero-downtime restart / session handoff decision

### 5.1 Feasibility

| Resource | Can hand off today? | Assessment |
|---|---|---|
| Listening socket | **Yes**, via systemd socket activation | Cheap and high value; §2.3 |
| Live SSIP connections | Only with `SCM_RIGHTS` fd passing between old/new daemon (custom protocol) | Requires a broker/socket unit not provided by systemd; sessions hold per-connection goroutines, buffered replies, seq state, in-flight request handles |
| Session state (client id, voice/rate/pitch, notification subscription, active msg IDs) | No serialization exists and SSIP has no "resume" handshake | A reconnecting client re-runs HELLO/SET; preserving connection state is invisible to the client only if we replay it — high complexity, error-prone |
| Engine subprocesses | go-plugin has no reattach (`client.go:254-260` "Does not support reattaching") and children are tied to the supervisor's ctx + gRPC mux | Handing off means either an external supervisor or double-fork engines with a new control channel; undermines crash isolation and adds weeks |
| Sink/audio streams (ALSA PCM/JACK client) | In-process handles, ringbuffers, resampler state | Kernel/device state cannot transfer; a playing utterance would be truncated at best |
| In-flight synthesis | gRPC stream owned by old daemon | Must cancel/re-synthesize; clients do not get a resume token |

Verdict: **full zero-downtime restart / connection handoff is not feasible
with the current architecture without a multi-week redesign whose value for
Orca/Gorca is low** (they already reconnect on `SSIPCommunicationError`).
The valuable half — keeping the socket alive and not losing short in-flight
utterances — is achievable with socket activation + graceful drain.

### 5.2 Decision (recommended)

- **Declare full session handoff / live connection migration a non-goal** in
  `docs/DEPLOYMENT.md` and an ADR (proposed ADR-007). Document exact upgrade
  semantics: active utterance either completes within `-shutdown-grace` (P1
  drain) or ends with `703`/EOF; client reconnects on next speak; no replay
  of queued messages is guaranteed across processes.
- **Implement restart-resilient restart** this sprint:
  1. `voicegod.socket` holds `%t/voicego/voicego.sock` across service
     restarts (`PartOf` omitted, `RestartSec=1s`); daemon consumes
     `LISTEN_FDS` and never unlinks the activated path.
  2. P0 graceful close on SIGTERM: stop accepting, cancel/finish work within
     phases, send `STOPPING=1`, exit within grace; systemd restarts and
     re-accepts queued connections. With socket activation, `connect()` during
     the gap succeeds and queues; no ENOENT → libspeechd/Orca cannot
     autospawn upstream speech-dispatcher on the path (O-04 closed).
  3. P1 bounded active-utterance drain (`Dispatcher.Drain`): new SPEAKs get
     an error; queued requests get `703`; active utterances finish until
     phase deadline, then cancel. Matches user expectation that a
     quick `systemctl --user restart` finishes a short word rather than
     cutting mid-syllable.
- **Minimal guidance for Orca/Gorca clients:** keep `SPEECHD_ADDRESS` pointing
  at the socket unit path, autospawn disabled (`DisableAutoSpawn` /
  `SPEECHD_CMD=/bin/false` / add-on `autospawn=False`), rely on Orca's
  reconnect-on-communication-error; no client changes needed. Document that
  `spd-say` in flight fails with connection error on restart and succeeds when
  re-run.
- **Acceptance:** client connects during the restart gap on the inherited
  socket, sends HELLO, receives 210 from the new instance after it starts;
  socket path inode is unchanged across restart (systemd-owned); first
  instance finishes a short active utterance within grace when P1 drain is
  enabled; no upstream `speech-dispatcher` is spawned.

---

## 6. Sprint work breakdown (file-level)

Estimates are engineer-days; P0 items are ordered by dependency. Do not land
edits to `cmd/voicegod/main.go` until the in-flight latency-gates branch is
merged (or coordinate with its owner).

| ID | Task | Owner | Files | Est |
|---|---|---|---|---|
| S-1 | Process attrs, env sanitize, pinned launcher, pid capture, bounded group kill everywhere, runtime plugin dir, stale reap | go-engineer | `internal/plugin/proc_linux.go` (new), `internal/plugin/config.go`, `internal/plugin/plugin.go`, `internal/plugin/supervisor.go` | 2.5 d |
| S-2 | Supervisor metrics (state gauge, crash/restart/backoff/dead/kill-abandoned), `Config.Metrics`, `StableResetAfter`; wire in main/adapter; prune cancelled waiters | go-engineer | `internal/metrics/metrics.go`, `prometheus.go`, `reporter.go`, `internal/plugin/plugin.go`, `supervisor.go`, `cmd/voicegod/main.go`, `engineadapter.go` | 1.5 d |
| S-3 | Shutdown phases: `Server.Started/StopAccepting/Drain`; `Dispatcher.Shutdown` split + `CloseSinks` (+ P1 `Drain`); `Supervisor.Shutdown` deadline propagation + sync group SIGKILL; `phaseDeadline`; main orchestrator + bounded startup error paths | go-engineer | `internal/server/server.go`, `internal/dispatch/dispatch.go`, `internal/plugin/{supervisor,plugin}.go`, `cmd/voicegod/main.go`, `cmd/voicegod/shutdown.go` (new) | 2.5 d |
| S-4 | `internal/sdnotify` + notifier/watchdog wiring, READY after `Started()`, STOPPING, health predicate | go-engineer | `internal/sdnotify/{sdnotify.go,watchdog.go}` (new), `cmd/voicegod/notify.go` (new), `cmd/voicegod/main.go`, `internal/server/server.go` (Started/alive) | 1.5 d |
| S-5 | Socket activation: env parse/fd claim, `UnixTransport` activated mode (lock/inode/path checks, no unlink), `buildListeners` plumbing, config validation (absolute/≤100 bytes), mTLS+activation explicit error | go-engineer + linux-platform-engineer | `cmd/voicegod/activation.go` (new), `internal/transport/unix.go`, `internal/transport/plugin.go`, `internal/config/validate.go`, `cmd/voicegod/main.go` | 2 d |
| S-6 | JACK event API + backend callbacks + monitor/writer/errors + stub hooks | c-cpp-engineer | `pkg/api/sink/events.go` (new), `pkg/api/sink/sink.go` (Caps field), `plugins/output/jack2/{backend_jack.go,backend_stub.go,backend.go,jack2.go,monitor.go,writer.go,apisink.go,errors.go}` | 2.5 d |
| S-7 | Arbiter event handling, device-loss revoke/reopen, skip residual cancel on broken, metrics, triple mapping | go-engineer | `internal/dispatch/{arbiter.go,arbiter_control.go,triple.go}`, `internal/metrics/{metrics.go,prometheus.go}` | 2 d |
| S-8 | Units: `voicegod.service`, `voicegod.socket`, remove/merge `.hardened`, RT/limits guidance, contrib README, DEPLOYMENT/upgrade semantics, `scripts/check_systemd_units.sh`; transient-unit + RT verification under `/live-test` | linux-platform-engineer + tech-writer | `contrib/systemd/*`, `docs/DEPLOYMENT.md`, `contrib/systemd/README.md`, `scripts/check_systemd_units.sh` (new), `configs/voicego.toml.example` | 2 d |
| S-9 | Test harness temp binary cleanup (`TestMain`/shared helper) | test-engineer | `internal/plugin/harness_test.go`, `internal/plugin/*_integration_test.go`, `cmd/voicegod/integration_{stub,heterorate,espeak_ng,piper}_test.go`, `cmd/voicegod/harness_cleanup_test.go` | 1 d |
| S-10 | ADR non-goal + docs (`DEPLOYMENT` restart semantics, state/profile paths, WIRE? no); final doc truth pass | tech-writer | `docs/DEPLOYMENT.md`, `docs/adr/0006/0007` (if approved), `docs/decisions.md`, `contrib/systemd/README.md` | 0.5 d |

Total ≈ 18 engineer-days nominal; with 3-4 agents in parallel on the disjoint
file sets (go-engineer S-1→S-3→S-4/S-5, c-cpp S-6, go-engineer S-7 after S-6
API lands, platform S-8 in parallel, test S-9 in parallel) this is one
10-working-day sprint with buffer. If only one engineer is available, ship
P0 in order S-1, S-2, S-3, S-4, S-5; S-6/S-7 can slip to the next sprint
without blocking the unit/sd_notify work.

---

## 7. Acceptance tests (no production services, no real audio)

All tests in `make gate` / `make test` / `make race` use only temp dirs
under `VOICEGO_TEST_TMP_ROOT`/`TMPDIR`, stub engine binaries
(`cmd/voicego-engine-stub`), and in-process fakes. Never touch
`~/.local/bin/voicegod`, production `%t/voicego`, JACK/PipeWire/ALSA devices,
speech-dispatcher, or the session bus. Any test that starts a real daemon
process must use its own temp socket, null sink, own temporary directories,
and terminate only process groups it started.

### S-1/S-2 (process lifecycle + metrics)
- **Orphan test (Pdeathsig):** helper test binary process starts a supervisor
  with the stub engine (via `runnerFor`/temp plugin dir), writes child PIDs to
  a file; test sends SIGKILL to the helper only; assert stub PID gone within
  1 s (`/proc/<pid>` absent), process group gone (`kill(-pgid,0)` ESRCH).
  Run in a temp cwd; no production paths.
- **Process group escalation:** unit test `killProcessGroup` on a helper
  `sleep`/grandchild started with `Setpgid: true` by the test itself; assert
  group gone; never address any pid not created by the test.
- **Wedge/health:** stub modes (add to `cmd/voicego-engine-stub` if missing):
  `hang_health` (health Check blocks), `hang_on_shutdown`, `crash_after`.
  Assert health failure → CRASHED → RESTARTING within bounded time; metrics
  `engine_crashes_total{reason="health"}` and `engine_restart_attempts_total`
  increment; after N failures `engine_dead{engine} 1` and EnsureReady returns
  `ErrEngineDead`. Assert `handleCrash`/respawn never calls raw unbounded Kill
  (kill completes within `KillTimeout` using a fake `runnerFor` that ignores
  SIGTERM; the stub is SIGKILLed).
- **Env sanitization/fd hygiene:** unit test `sanitizedEnv`; integration helper
  passes `LISTEN_FDS=1`, `NOTIFY_SOCKET=...` in env and asserts the stub does
  not see them (stub mode writes its env to a temp file); after activation
  start, check `/proc/self/fd` has no inherited fd 3 beyond the duped listener.
- **Plugin runtime dir:** supervisor creates
  `<runtimeBase>/plugins` 0700, configures go-plugin `UnixSocketConfig.TempDir`;
  after Shutdown no `plugin-dir*` remains; a pre-created stale `plugin-dirX`
  owned by uid is removed at startup after lock acquisition; a symlink is not
  followed/removed.
- **Metrics scrape:** in-process test registry + supervisor; assert Prometheus
  text contains `voicegod_engine_state{engine="stub",state="ready"} 1`,
  restarts/backoff histogram, and clears old state series on transition.

### S-3 (shutdown budgets)
- **Pure helper:** table test for `phaseDeadline` (parent earlier/later/no
  deadline; reserves).
- **In-process harness:** server + dispatcher + supervisor with a fake sink
  whose `Write`/`Close` blocks on a channel and a stub with
  `hang_on_shutdown`; call `shutdownAll` with 300 ms grace; assert total
  elapsed ≤ grace + 250 ms, each phase attempted, sink close called, engine
  process group dead, sessions closed, and `ctx` already expired at entry
  returns immediately while issuing cancellations/group kills.
- **Ordering:** assert `StopAccepting` happens before dispatcher cancel and
  `CloseSinks` after workers and engine shutdown; no new session admitted
  after `StopAccepting`.
- **Startup error path:** force an error after `supervisor.Boot` (e.g. bad
  mTLS path) with a cancelled root ctx; assert `shutdownSupervisor` still
  gets a fresh bounded ctx and engine children are gone within grace.
- **Server `Serve` no longer cancels sessions on ctx cancel:** test client
  receives drain/close per new sequence, not immediate close at listener
  close.

### S-4 (sd_notify)
- **Unit:** temp `unixgram` socket path and abstract `@name`; `NotifyTo`
  delivers exact payload; deadline/no socket returns `sent=false`, no hang;
  `Watchdog()` parse table (`WATCHDOG_USEC`, `WATCHDOG_PID` match/mismatch,
  malformed, clamp); fake notifier verifies READY sent once after
  `<-srv.Started()`, STOPPING on cancel, WATCHDOG ticks at interval, withheld
  when engines all DEAD or server loop dead, stopped after STOPPING; no
  READY in `-lint`.
- **Startup ordering:** in-process harness records ordering: `server.New` →
  `Serve started` → READY → first accepted connection.

### S-5 (socket activation)
- **Pure parser:** `ParseListenFDs` table: pid mismatch, zero fds, names
  colon list, default "unknown", wrong name, multiple candidates, non-unix fd
  (socketpair/pipe) rejected.
- **Activated listener:** create a `net.ListenUnix` in a temp dir; pass dup fd
  to a helper process (Go test helper re-exec or wrapper shell; map fd to 3
  via `cmd.ExtraFiles`); child claims it, checks `path` matches, inode matches,
  acquires lock, `Close` leaves socket file intact; second child on same path
  fails on lock and does not unlink; path mismatch/inode mismatch fails before
  serving; client connects via path and receives SSIP reply.
- **Fallback:** no env → existing listen tests unchanged; `LISTEN_PID` wrong →
  fallback works, no fd closed unexpectedly.
- **Config validation:** relative path, over-length path rejected at Load;
  activated fd + disabled unix transport rejected; mTLS+activation returns
  documented error (or works if implemented).
- **Restart-window simulation (no systemd):** parent test owns the listening
  socket (fd passed to child 1, then child 2 after child 1 exits). Client
  connects during gap (fd passed via ExtraFiles to child processes); after
  child 2 starts it receives HELLO reply; socket path inode unchanged.

### S-6/S-7 (JACK recovery)
- As in §3.4: fake `jackHandle` unit tests (monitor emits once, Write
  `ErrDeviceLost`, Close safe/idempotent, rate-reset event); arbiter
  `EventSource` fake tests (active fails, queued waits and succeeds on reopened
  handle, close ordering, no residual Cancel on broken handle, channel close no
  spin, root shutdown during loss bounded); metrics
  `voicegod_sink_device_loss_total{module,kind}`.
- Real tag build compiles in `make gate`; no libjack at test runtime in gate.

### S-8 (units/docs static checks)
- `scripts/check_systemd_units.sh` (no daemon started): verify both units
  pass `systemd-analyze verify` when available (or parse required keys with
  grep when absent), `Type=notify`, `NotifyAccess=main`, `WatchdogSec`,
  `LimitRTPRIO=95`, `LimitMEMLOCK`, `LimitNOFILE`, `Restart=on-failure`,
  `RuntimeDirectory`/`StateDirectory`, no removed v1 flags (`-f`, `-audio`,
  `-log`), no `pkill`, no `PartOf` in socket unit, `SocketMode=0600`,
  `FileDescriptorName=voicego`; assert `contrib/systemd/README.md` and
  `DEPLOYMENT.md` describe the actual paths (`%t/voicego/voicego.sock`,
  `~/.local/state/voicego` profiles, upgrade semantics). Optional
  `systemd-analyze --user verify` does not start anything; guard for absence.
- `/live-test`-only (not in gate): transient user unit (`systemd-run --user
  --unit=voicegod-test-<pid>` with private config/socket under temp, null
  sink, stub engine) to confirm READY/watchdog/sandbox/state paths;
  private `jackd -d dummy` for real-tag recovery; RT limit check with
  `ps -o rtprio` for the dummy jack client. Terminate only the transient unit
  / process group started by the test.

### S-9 (test cleanup)
- Run `go test ./internal/plugin ./cmd/voicegod` with `TMPDIR` pointing to a
  fresh dir outside `scripts/with_test_tmp.sh`; assert the dir is empty of
  `voicego*-bin-*` after the test process exits (TestMain cleanup).

---

## 8. Metrics to validate this contract

| Metric / check | Current baseline | Target | Method |
|---|---|---|---|
| Orphan engine processes after SIGKILL of daemon | Persist until engine exits (hardened unit relied on cgroup/pkg old comment) | 0 within 1 s | S-1 helper SIGKILL test |
| Engine crash → restart observability | `engine_restarts_total` increments only on dispatcher wedge path; no state/crash/backoff | Every CRASHED/RESTARTING/READY/DEAD transition reflected; scrape test | `internal/metrics` + scrape in test |
| Kill bounded time | Raw `Kill()` waits ≥2 s + client wait; potentially unbounded | ≤ KillTimeout + 250 ms; group dead | Stub hang + fake runner test |
| Shutdown total vs grace | Shared 5 s ctx; later phases starved; sinks may stay open | ≤ grace + 250 ms; all phases attempted; sinks closed; children dead | S-3 harness |
| Time to READY (systemd) | Immediately at exec | Only after accept loops started; measurable `sd_notify` capture | fake notify test |
| Watchdog false-restart rate | n/a | 0 during healthy idle, engine backoff, and healthy shutdown; sends at half WatchdogSec | fake notifier test; optional transient unit |
| Socket path continuity across restart | Gap + ENOENT window; autospawn possible | Inode unchanged; queued connect answered after restart | S-5 restart simulation; optional systemd live test |
| Stale/live socket refusal | Implemented (Sprint 0) | Unchanged; activation mode never unlinks | existing `unix` tests + activation tests |
| JACK loss → active error | Drain timeout / silent write until timeout | ≤ 250 ms with stub (2× poll); queued utterance succeeds on reopened handle | S-6/S-7 tests |
| JACK reopen recovery | Manual restart of daemon | Next SPEAK after reopen succeeds; old handle closed once after active ops; no overlap | fake factory test; optional dummy jackd |
| Temp plugin artifacts | `plugin-dir*` and `voicego*-bin-*` leak on SIGKILL/direct test | 0 after clean shutdown/TestMain; stale `plugin-dir*` reaped at startup | S-1/S-9 tests |
| Static unit compliance | Stale/v1/missing limits | Script passes; no `pkill`, no removed flags | `make gate` include `check_systemd_units.sh` (shell, no systemd needed) |

---

## 9. Risks and open decisions

**Risks**
1. `Pdeathsig` is thread-scoped; if the pinned launcher design is not used
   correctly it can fire spuriously or not at all. Mitigation: single locked
   launcher goroutine, tests that SIGKILL a helper process, systemd cgroup
   `KillMode=mixed` as second line of defence. Fallback if Pdeathsig proves
   unreliable on a kernel: document cgroup-only and detect orphans by PID file
   (not preferred).
2. `systemd` behavior for `RuntimeDirectory` removal vs an active socket unit
   is unverified; shipping the wrong combination can delete the socket path on
   stop/restart. Mitigation: transient-unit live verification before removing
   "unverified" notes; keep standalone unit working independently.
3. Socket activation changes `UnixTransport` lifecycle; risk of regressing the
   existing lock/stale-socket guarantees. Mitigation: activated path shares
   `acquireLock` and only bypasses bind/unlink; keep all existing unit tests
   plus new mismatch/lock-busy tests.
4. JACK `jack_on_info_shutdown` availability/behavior differs across libjack
   versions (jack2 1.9.22 on host); server-loss detection may need a polling
   fallback. Mitigation: compile-time guard + `jack_client` status poll in
   monitor; stub tests in gate, dummy-jackd live test optional.
5. Changing supervisor shutdown semantics can affect existing tests
   (`integration_lifecycle_test.go`, `integration_crash_test.go`) that assert
   current ordering/timing. Mitigation: keep `Dispatcher.Shutdown` and
   `Supervisor.Shutdown` contracts additive where possible; add `Drain`/`CloseSinks`
   as explicit new methods; update tests deliberately.
6. In-flight latency-gates work touches `main.go`, metrics, sink API, and
   jack2 monitor; concurrent edits collide. Mitigation: ownership map §6 and
   merge latency-gates before S-1..S-7; `pkg/api/sink/events.go` is a new file
   and `Caps.EventSource` is one additive field.
7. Watchdog health predicate can false-restart if all engines briefly appear
   terminal (e.g., misclassified lazy engines). Mitigation: lazy `REGISTERED`
   counts healthy, `RESTARTING` counts until DEAD, tests cover each state;
   keep predicate conservative.

**Open decisions (orchestrator/owner)**
1. **Restart budget reset (`StableResetAfter`):** adopt 60 s stability window
   (recommended) or keep reset-on-handshake for this sprint.
2. **Graceful drain policy on SIGTERM (P1):** finish active utterance within
   grace vs immediate cancel (current). Recommended: drain active, cancel
   queued, for restart friendliness; confirm the owner accepts up to `grace`
   additional stop latency.
3. **`StateBusy` enum:** delete or keep documented as reserved.
4. **mTLS + socket activation:** support in this sprint (wrap inherited
   listener in TLS plugin) or reject with a clear error and document as
   unsupported? Recommended: implement plain UNIX first; reject mTLS+activation
   explicitly unless time allows.
5. **Adopt ADR-006 (plugin process lifecycle/trust) and ADR-007 (systemd
   service integration, restart semantics, zero-downtime non-goal)** in
   `docs/decisions.md` — content is fixed by this contract; only recording is
   needed.
6. **Test cleanup scope (S-9):** shared helper in a new `internal/testutil`
   package vs per-package `TestMain`; recommended per-package `TestMain` or a
   tiny helper to avoid new import edges in production packages.
7. **`/live-test` scope:** whether the owner approves transient systemd user
   unit and private dummy `jackd` runs for verification (recommended once,
   guarded and logged); not required for `make gate`.

---

## 10. Proposed ADR entries

- **ADR-006 — Plugin process lifecycle and host-environment hygiene.**
  `Pdeathsig(SIGKILL) + Setpgid` with a supervisor-owned pinned launcher
  thread, bounded group kill, sanitized child env, per-daemon plugin runtime
  directory; systemd cgroup `KillMode=mixed` as defence in depth; full env
  allowlist / `AutoMTLS` deferred. See §1.2-§1.6.
- **ADR-007 — Service integration and restart semantics.** `Type=notify`
  readiness after accept loops, `STOPPING=1`, health-gated watchdog; systemd
  socket activation for the UNIX transport with lock/inode validation and
  fallback; per-phase shutdown budgets with reserved reserves; full
  zero-downtime session/engine handoff is a non-goal, restart-resilient
  socket activation + bounded drain is the supported upgrade story. See §2,
  §4, §5.

---

## 11. Evidence index (current snapshot)

- Engine host: `internal/plugin/config.go:101-128` (no attrs, full env, raw
  `Kill`), `plugin.go:313,595,649` (raw `Kill`), `plugin.go:592-637`
  (crash/backoff), `plugin.go:663-711` (teardown/killBounded),
  `plugin.go:330-367` (handshake goroutine), `supervisor.go:383-411`
  (Shutdown), `supervisor.go:232-288` (KickSpawn/RestartOnWedge),
  `state.go` (enum incl. dead `StateBusy`).
- go-plugin v1.8.0: `.toolchain/gopath/pkg/mod/github.com/hashicorp/go-plugin@v1.8.0/client.go:498-572`
  (`Kill`: 2 s graceful wait, `RemoveAll(hostSocketDir)`),
  `client.go:705` (`MkdirTemp(TempDir,"plugin-dir")`), `client.go:254-260`
  (no reattach), `client.go:655` (`SkipHostEnv`), `cmd_runner.go:88-99`
  (`Process.Kill`).
- Shutdown: `cmd/voicegod/main.go:513-552` (shared `graceCtx`),
  `main.go:330,361,368,375,392` (`shutdownSupervisor(rootCtx)`),
  `internal/server/server.go:340-353` (close-watcher calls Shutdown),
  `server.go:501-544` (Shutdown), `internal/dispatch/dispatch.go:609-679`
  (`Shutdown`, `closeArbiters`, `shutdownCloseBudget`).
- UNIX transport/socket: `internal/transport/unix.go:98-162` (Listen),
  `:170-199` (flock), `:217-254` (stale probe), `:271-300` (Close unlink);
  `internal/config/validate.go:234` (only non-empty path check);
  `contrib/systemd/README.md:44-51` (socket activation not implemented).
- Protocol/utils: `internal/transport/tls_transport.go` (mTLS wrapper),
  `internal/transport/plugin.go` (plugin adapter), `internal/server/listener.go`.
- Metrics: `internal/metrics/metrics.go` (`EngineRestarts`, `Snapshot`),
  `internal/dispatch/triple.go` (wedge branch calls `EngineRestart()`),
  `cmd/voicegod/engineadapter.go:64-73` (exclusion/DEAD mapping),
  `internal/metrics/prometheus.go:79-85`.
- JACK: `plugins/output/jack2/backend_jack.go:236-368` (open/activate/
  connect), `:450-471` (close), no shutdown/sample-rate callbacks;
  `plugins/output/jack2/backend.go` (`jackHandle`), `monitor.go` (250 ms
  underruns), `writer.go` (drain/cancel/stop), `apisink.go` (single-owner
  wrapper); `plugins/output/jack2/monitor.go` updated in working tree.
- Arbiter: `internal/dispatch/arbiter.go` (leases, events none),
  `arbiter_control.go:424-479` (device result), `:587-624`
  (residual cancel/preempt), `:658-737` (progress/grant),
  `:1182-1225` (handle close), `:1226-1240` (mark broken).
- Sink API: `pkg/api/sink/sink.go` (Plugin, Caps, Diagnostics added in
  working tree; no EventSource).
- Units/paths: `contrib/systemd/voicegod.service` (Type=simple, no
  notify/watchdog/limits, Runtime/StateDirectory), `voicegod.service.hardened`,
  `contrib/systemd/README.md` (`%t/voicego/voicego.sock`,
  `~/.local/state/voicego`), `configs/voicego.toml.example:57`,
  `cmd/voicegod/main.go` SIGUSR2 `/tmp/voicegod-*` bundle, engine
  `cmd/voicego-engine-*/main.go` `/tmp` stack/pprof paths.
- Test-harness temp binaries: `internal/plugin/harness_test.go:28`,
  `internal/plugin/{espeak,espeak_ng,piper,rhvoice}_integration_test.go`,
  `internal/plugin/warmup_real_test.go:72,101`,
  `cmd/voicegod/integration_stub_test.go:42`,
  `cmd/voicegod/integration_{heterorate,espeak_ng,piper}_test.go`;
  `scripts/with_test_tmp.sh` (run-level cleanup only).
- Prior reports: `docs/reports/2026-12-19-architect-anamnesis.md` §6.3, §7.2,
  §11.2 items 14-15; `2026-12-19-platform-anamnesis.md` §A-03, §S-01..S-08,
  §5 checklist; `2026-12-19-reviewer-audit.md` (shutdown/health/wedge);
  `2026-12-19-ccpp-audit.md` CGT-8..CGT-14; `docs/SPEC_V2.md` §3.
