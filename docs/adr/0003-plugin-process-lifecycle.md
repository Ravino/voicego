# ADR-0003: Engine plugin process lifecycle, environment hygiene and bounded shutdown

- **Status:** Accepted (implemented 2026-12-19; Amendment 1 2026-12-21: shutdown exit-code contract)
- **Date:** 2026-12-20
- **Deciders:** architect (supervision contract), implemented by go-engineer / c-cpp-engineer / test-engineer
- **Supersedes:** None
- **Related:** `docs/reports/2026-12-19-architect-supervision-contract.md` §1–§2, §5, §10 (proposed as "ADR-006"); `docs/reports/2026-12-19-reviewer-supervision.md`; ADR-0004 (systemd integration); ADR-0005 (restart non-goal).

## 0. Changelog

- 2026-12-20 — Accepted. Records the supervision-hardening decisions that land on `feat/supervision`: process groups + `Pdeathsig` via a pinned launcher thread, sanitized host environment and `SkipHostEnv`, per-daemon plugin runtime dirs with lock-scoped stale reaping, stability-window restart budgets, and per-phase shutdown budgets. The supervision contract numbered this decision ADR-006; it is filed as ADR-0003 after the existing ADR-0001/0002. Code comments that say "ADR-006" refer to this record.
- 2026-12-21 — Amendment 1 (§6): shutdown exit-code contract. A deadline/cancel-only phase error during an intentional stop logs WARN `voicegod: shutdown grace budget exhausted in phase`, keeps `phases_ok=true`, and exits 0 after bounded teardown/kill initiation (including `-shutdown-grace <= 0` with zero sessions); a genuine non-context teardown error logs WARN `voicegod: shutdown phase failed` and exits 1 (`voicegod: shutdown phases failed`). `Restart=on-failure` systemd semantics and units are unchanged.

## 1. Context

Engine plugins are separate `voicego-engine-*` processes supervised over go-plugin/gRPC. Before this decision the supervisor had correctness and containment gaps:

- Children were started with `exec.Command` defaults: no process group, no parent-death signal, and a raw host environment. A SIGKILLed daemon left grandchildren behind; a child could inherit systemd activation/notify descriptors and variables or let a host `PLUGIN_*` variable shadow go-plugin's synthetic handshake.
- go-plugin places its UNIX socket under `TempDir` (`plugin-dir*`), which defaulted to shared `/tmp`. Two daemons or a crashed daemon left socket directories that were either never reaped or reaped while a live sibling was using them.
- The restart budget reset as soon as a handshake succeeded, so an engine that crashed a few seconds after every respawn could crash-loop indefinitely instead of reaching terminal `DEAD`.
- Health checks could hang (`go-plugin` Ping), `Kill` was an unbounded synchronous wait on a raw pid, and shutdown used one shared grace context across all phases with no per-phase budgets and no bounded kill/launcher join.

The safety rules require that only process groups the daemon itself started are ever signalled, and that a stuck engine cannot wedge startup, shutdown or another engine.

## 2. Decision

### 2.1 Process tree and killing

- **Spawn attributes (`internal/plugin/proc_linux.go`):** every child gets `Pdeathsig = SIGKILL`, `Setpgid = true` (unless the caller explicitly set `Setsid`), and `WaitDelay = 2s` so a grandchild holding stdout/stderr cannot make `cmd.Wait` hang after the direct child dies. Existing `SysProcAttr` fields such as credentials are preserved, never clobbered. Non-Linux builds are a no-op (`proc_other.go`).
- **Pinned launcher (`internal/plugin/launcher.go`):** Linux delivers `PR_SET_PDEATHSIG` when the *creating thread* exits, so one supervisor-owned goroutine locks itself to an OS thread and executes every `cmd.Start()` there for the supervisor's lifetime. A launcher task, once submitted, always runs to completion; the supervisor never abandons a half-started `cmd.Start`. Shutdown fences new starts (`shutdownState`), kills any late-started process group through a `spawnFence`, and bounds the launcher join by the shutdown context.
- **Group kills only:** `killProcessGroup(pid, sig)` calls `kill(-pid, sig)`; only pids started with `Setpgid=true` are ever addressed. `ESRCH` means already gone. The daemon never kills by process name. Bounded `Kill` first abandons the spawn fence, waits up to `KillTimeout` (default 3 s) for go-plugin's `Kill`, then issues a process-group `SIGKILL`; a `Kill` goroutine that still cannot be joined is abandoned and counted (`voicegod_engine_kill_abandoned_total`) with its runtime dir left for the next startup reap.
- **Defence in depth:** the systemd unit sets `KillMode=mixed`, so a stuck process group is also reaped by the cgroup after `TimeoutStopSec` (ADR-0004).

### 2.2 Environment hygiene

- **Stripped variables (`internal/plugin/env.go`):** `sanitizedEnv` removes the systemd activation/notify variables (`LISTEN_FDS`, `LISTEN_PID`, `LISTEN_FDNAMES`, `NOTIFY_SOCKET`, `WATCHDOG_USEC`, `WATCHDOG_PID`), `VOICEGO_DAEMONIZED`, the engine magic-cookie key and `VOICEGO_PLUGIN_CONFIG`, plus every variable with prefix `PLUGIN_` (go-plugin's synthetic handshake namespace). Everything else (`HOME`, `PATH`, `TMPDIR`, locale, `XDG_*`, `INVOCATION_ID`, audio environment) is kept.
- **Handshake/plugin env:** the magic cookie and `VOICEGO_PLUGIN_CONFIG=<engine config path>` are appended last so they always win. go-plugin's per-spawn synthetic env is merged by the custom `RunnerFunc` (`internal/plugin/runner.go`), with synthetic go-plugin keys overriding any host value.
- **`SkipHostEnv = true` (`internal/plugin/config.go`):** go-plugin otherwise re-appends `os.Environ()` raw after a custom `cmd.Env`, which would reintroduce the stripped `LISTEN_*`/`NOTIFY_SOCKET`/`WATCHDOG_*` variables and host `PLUGIN_*` shadows. Because `cmd.Env` already carries the full sanitized host environment, skipping the host env keeps engines able to find `HOME`, `PATH`, locale and model paths while preserving the hygiene boundary.
- **Deferred:** replacing the denylist with a full env allowlist and `AutoMTLS` are recorded follow-ups, not part of this decision.

### 2.3 Plugin runtime directories

- **Location (`internal/plugin/runtime.go`):** `Config.RuntimeBase` when set (tests); else `$XDG_RUNTIME_DIR/voicego/plugins` when `XDG_RUNTIME_DIR` is usable; else `<tempdir>/voicego-<uid>/plugins`. Directories are created/verified 0700, owned by the daemon uid, and rejected if a symlink or non-directory; a pre-existing owned directory is tightened to 0700.
- **Ownership and isolation:** each supervisor takes an exclusive non-blocking `flock` on `<plugins>/.lock` (`O_CLOEXEC|O_NOFOLLOW`, regular file, own uid). The lock holder reaps stale `plugin-dir*` entries; a non-holder gets a private per-owner directory `<runtimeBase>/i-*` so its live socket dirs can never be reaped by another daemon's startup.
- **Stale reaping:** `ReapStaleRuntimeDirs` only runs after the lock is held, only scans direct `plugin-dir*` entries of the shared plugins directory, and removes only entries older than this process's start (`processStart`) that are not tracked as belonging to a live child of this supervisor. Sibling live directories are preserved (covered by `runtime_test.go`, including owner handoff).
- **go-plugin placement:** `UnixSocketConfig.TempDir` points at the runtime plugin directory, so plugin sockets live under 0700 runtime paths rather than shared `/tmp`.

### 2.4 Restart budget and lifecycle

- **Backoff:** exponential 1, 2, 4, 8, 16 s, maximum 5 attempts, then terminal `DEAD` (SPEC_V2 §6). Crash causes are bounded to `exit`, `health`, `wedge`, `spawn` and feed `voicegod_engine_crashes_total{engine,reason}`.
- **Stability reset:** the attempt budget resets to 0 only after a respawned engine stays `READY` for `StableResetAfter` (default 60 s). A crash inside that window keeps consuming the remaining budget, so a crash-looping engine still reaches `DEAD`. Initial successful boot resets the counter as before.
- **Bounded health:** health checks use a context-bounded gRPC health `Check` (`HealthInterval` default 1 s, `HealthPingTimeout` default 1 s) instead of go-plugin's unbounded `Ping`. Stopping a health watcher cancels the in-flight check, then kills the plugin if the watcher still does not return. Repeated supervisor/manager panics are capped (engine goes `DEAD` after three).
- **Supervisor shutdown budgets:** per-plugin teardown bounds drain (`DrainTimeout`, default 5 s), `Shutdown` RPC (`ShutdownRPCTimeout`, 3 s), and kill (`KillTimeout`, 3 s), all also capped by the caller's shutdown deadline.

### 2.5 Shutdown ordering and grace budgets

`-shutdown-grace` (default 5 s, hard upper bound from the caller context) drives `shutdownAll` (`cmd/voicegod/shutdown.go`):

| Phase | Action | Budget |
|---|---|---|
| 0 | stop accepting (close listeners) | non-blocking |
| 1 | session drain + session shutdown | 20% grace (1 s default) |
| 2 | dispatcher drain + worker join | 40% grace, reserving 35% engine + sink reserve |
| 3 | engine supervisor shutdown | remaining minus sink reserve |
| 4 | close sink handles (after workers/engines) | remaining |
| 5 | auxiliary stop (metrics, pprof, TLS, serve join) | remaining |

`sinkReserve = max(500 ms, 10% grace)`. A phase deadline is `min(parent deadline, now+budget, now+remaining−futureReserves)`; a non-positive budget yields an already-expired deadline. On normal shutdown (`shutdownAll`), `-shutdown-grace <= 0` forces immediate cancellation/process-group kills (negative values clamp to 0). The startup-error cleanup path is the exception: `startupShutdownContext` (`cmd/voicegod/main.go`) falls back to the component default 5 s whenever grace is `<= 0`, so post-boot startup failures still give engine children a fresh bounded graceful shutdown window (guarded by `TestStartupShutdownContextFreshAndBounded`; see `docs/CONFIG.md` "Shutdown grace and phases"). Startup error paths after supervisor boot never derive from a possibly-cancelled root context. An already-expired context still initiates synchronous cancellations and group kills; `Server.Serve` returning without shutdown or a serve panic surfaces as a non-nil `run` error (non-zero exit) and shutdown phase failures are reflected in `phases_ok`. Phase-error classification and the resulting process exit code are specified in Amendment 1 (§6), which wins on conflict.

## 3. Alternatives considered

- **Rely on the systemd cgroup only, no `Pdeathsig`/process groups.** Rejected: the daemon also runs standalone (not under systemd), and tests/tools start it directly; orphaned engines would survive a SIGKILLed daemon.
- **One pinned launcher thread per engine.** Rejected: unnecessary; a single locked thread starting all children keeps each child's death signal armed for the supervisor's lifetime with less resource coupling.
- **Start children from arbitrary goroutines and accept `Pdeathsig` being thread-scoped.** Rejected: the creating thread can exit, firing the death signal spuriously or disarming it.
- **Inherit the full host environment and filter in the plugin.** Rejected: systemd activation fds/vars and host `PLUGIN_*` values must never reach a child; filtering at spawn is the only complete boundary. A full allowlist was deferred to avoid breaking engines that rely on inherited locale/audio env.
- **Single shared `TempDir` for plugin sockets / PID-suffixed names.** Rejected: cross-daemon stale reaping is unsafe; a lock-scoped shared dir plus isolated per-owner dirs is verifiable.
- **Reset restart budget on every successful handshake.** Rejected: lets a respawn-then-crash engine loop forever; a stability window is the simple crash-loop guard.
- **One shared grace context for all shutdown steps (previous behaviour).** Rejected: a slow early phase starved engine/sink teardown; explicit reserves keep every phase attempted within the hard grace.

## 4. Consequences

- Invariants: a child never outlives a SIGKILLed supervisor on Linux; the supervisor only signals process groups it created; engine children never inherit systemd activation/notify env or descriptors; a crash-looping engine reaches `DEAD` instead of thrashing; shutdown always completes within grace or the caller context.
- A wedged `cmd.Start` or unkillable engine can leave a goroutine/runtime dir behind; this is observable (`voicegod_engine_kill_abandoned_total`) and cleaned by the next lock-holding startup reap.
- `SkipHostEnv=true` couples the supervisor to go-plugin's env layering; the `RunnerFunc` merge is the place that guarantees synthetic keys win.
- Remaining hardening edges: a full environment allowlist, `AutoMTLS`, and live verification of strict systemd sandboxing with go-plugin spawning are deferred (see Risks below).
- The startup error path can now exit non-zero when `Serve` fails unexpectedly, which `Restart=on-failure` turns into a restart.

## 5. Metrics / how to validate

- Process attributes and launcher: `internal/plugin/proc_linux_test.go` (Pdeathsig kills the child on supervisor SIGKILL, group kill, env sanitization, WaitDelay), `launcher_test.go`, `shutdown_race_test.go`.
- Runtime dirs: `internal/plugin/runtime_test.go` (0700/ownership/tightening, sibling live dirs survive, isolated non-holder dir survives owner handoff).
- Restart/stability: `supervision_test.go`, `wedge_test.go`, `internal/metrics` engine counters (`voicegod_engine_state`, `_crashes_total`, `_restart_attempts_total`, `_restarts_total`, `_restart_triggers_total`, `_dead`, `_kill_abandoned_total`, `_restart_backoff_seconds`).
- Shutdown: `cmd/voicegod/shutdown_test.go`, `shutdown_integration_test.go` (S-3 harness over stub engine + blocking sink asserts grace+250 ms, all phases attempted, process group dead, sink closed), `internal/server/shutdown_test.go`, `internal/dispatch/drain_shutdown_test.go`.
- Env/fd boundary: `cmd/voicegod/supervision_fixes_test.go` (`TestEagerEngineChildDoesNotInheritActivationFDs`).
- Live/systemd/RT behavior remains an explicit `/live-test` follow-up; no production service or audio stack is touched by the gate tests above.

## 6. Amendment 1 (2026-12-21): shutdown exit-code contract

**Status:** amends §2.5 and the shutdown consequence in §4; original text remains for history and this section wins on conflict. Implemented in `cmd/voicegod/shutdown.go` (`isShutdownBudgetError` `:54-74`, `shutdownAll` `:98-230`), returned through `cmd/voicegod/main.go:877-884`, and turned into the process exit status in `main` (`cmd/voicegod/main.go:357-362`). Operator-facing description: `docs/CONFIG.md` §"Shutdown exit-code contract".

### 6.1 Phase-error classification

`isShutdownBudgetError(err)` (`cmd/voicegod/shutdown.go:54-74`) reports whether an error is **only** shutdown-budget exhaustion:

- `nil` is not a budget error.
- A wrapped error is classified recursively through `Unwrap() error`.
- A joined error (`Unwrap() []error`) is a budget error only when it has at least one constituent and **every** constituent is recursively a budget error. A joined error containing any concrete non-context error is a genuine failure.
- The leaf errors are exactly `context.DeadlineExceeded` or `context.Canceled` (matched with `errors.Is`).

Every phase logs one INFO `voicegod: shutdown phase` with `phase`, `duration_ms`, `err`; `voicegod: stopped` reports `total_ms`, `phases_ok` and `budget_exhausted`.

### 6.2 Deadline/cancel-only phase error during an intentional stop => exit 0

- **Classification:** one or more phases ended with only context deadline/cancel errors (the intentional-stop grace window elapsed or the caller context expired). Every phase still initiated its bounded teardown before returning: synchronous cancellations, worker/engine attempts bounded by their per-component budgets, bounded `Kill` followed by process-group `SIGKILL` where required, and best-effort sink close. Budget exhaustion never skips the bounded kill initiation.
- **Logging and result:** each such phase logs one WARN `voicegod: shutdown grace budget exhausted in phase` with `phase`, `duration_ms`, `err`; `budget_exhausted=true`; `phases_ok` stays `true`. `shutdownAll` returns `true`, `run` returns nil, and `main` exits **0**.
- **Active utterance draining:** an active utterance whose session-drain or worker phase exceeds its budget is cancelled/ended as today (client sees `703`/EOF); the resulting phase context errors do not turn the intentional stop into a failed exit.
- **`-shutdown-grace <= 0` with zero sessions:** negative grace clamps to 0 and all phase deadlines are already expired. With zero sessions `Server.DrainSessions` returns nil; the dispatcher, engine and auxiliary phases return only context errors, so the daemon logs WARN budget exhaustion, keeps `phases_ok=true`, and exits **0** immediately after synchronous teardown initiation (zero wait). With sessions present the same classification applies: context-only errors exit 0 after synchronous cancellation/process-group kills; any real teardown error exits 1.
- **Startup-error cleanup:** unchanged from §2.5 — after supervisor boot, early-startup cleanup still uses `startupShutdownContext` with the fresh bounded 5 s default when grace is `<= 0`, never a possibly-cancelled root context.

### 6.3 Genuine teardown error => exit 1

- Any non-context error from a phase — for example a sink `Close` returning an I/O error, a non-context engine supervisor shutdown failure, or an auxiliary endpoint shutdown error — or any joined error containing one, logs one WARN `voicegod: shutdown phase failed` (`phase`, `duration_ms`, `err`), sets `phases_ok=false`, and makes `shutdownAll` return `false`. `run` returns `voicegod: shutdown phases failed` (`cmd/voicegod/main.go:881-883`); `main` prints it to stderr and exits **1**.
- A `Server.Serve` panic or unexpected return without shutdown still returns a non-zero error (`voicegod: server terminated unexpectedly: ...`, `cmd/voicegod/main.go:878-880`), independent of phase classification.
- Observability endpoint shutdown errors are joined into the auxiliary phase (`cmd/voicegod/main.go:848-875`): a context deadline/cancel follows the exit-0 rule; a non-context error is a genuine teardown error.

### 6.4 systemd semantics (unchanged)

The systemd user units keep `Type=notify`, `Restart=on-failure`, `RestartSec=1s`, `SuccessExitStatus=0`, `KillMode=mixed` and `TimeoutStopSec=15s` (`contrib/systemd/voicegod.service*`, `packaging/rootfs/usr/lib/systemd/user/voicegod.service`, documented in `contrib/systemd/README.md`). No unit change is part of this amendment:

- An intentional `SIGTERM`/`SIGINT`/`systemctl stop` that exhausts its graceful drain exits 0 and is **not** recorded as a failed unit, so `Restart=on-failure` does not restart a clean stop.
- A genuine teardown error (exit 1) or serve panic (non-zero) triggers `Restart=on-failure`; a restart-limited crash loop remains bounded by `StartLimitIntervalSec`/`StartLimitBurst` and `KillMode=mixed` still reaps the cgroup after `TimeoutStopSec`.

### 6.5 Alternatives considered (amendment)

- **Any phase error during shutdown => exit 1 (previous behaviour).** Rejected: a normal slow drain/engine shutdown that merely runs out of the operator's grace window made `systemctl stop` look like a failed unit and could trigger `Restart=on-failure`.
- **Always exit 0 on shutdown.** Rejected: hides real teardown failures (e.g. sink close I/O error) and breaks failure detection; the join-aware classification preserves both invariants.
- **Treat a joined context+real error as budget exhaustion because a deadline was present.** Rejected: would mask the concrete error whenever it raced the deadline; only errors composed solely of context errors are budget exhaustion.
- **Skip teardown/kill when the grace has expired and exit immediately.** Rejected: fails the no-orphan invariant; synchronous cancellation/process-group kill initiation always runs, then the process exits without waiting.

### 6.6 Metrics / how to validate (amendment)

- Unit classification: `cmd/voicegod/shutdown_test.go` — `TestPhaseDeadline`, `TestShutdownAllOrdering`, `TestShutdownAllExpiredCtxStillInitiatesAll`, `TestShutdownAllBoundedByGrace` (deadline-only expiry keeps `phases_ok=true`, all six phases attempted), `TestShutdownAllDistinguishesDeadlineFromRealError` (real sink close error fails; joined deadline+real error fails; context canceled is budget exhaustion), `TestShutdownAllGraceZeroNoSessionsExitsClean`, `TestStartupShutdownContextFreshAndBounded`.
- Integrated and real-run paths: `cmd/voicegod/shutdown_integration_test.go` `TestShutdownAllIntegratedBoundedAndOrdered` (blocking sink + hanging engine shutdown within grace, `phases_ok=true`, process group dead); `cmd/voicegod/shutdown_grace_test.go` `TestRunActiveUtteranceGraceExpiryExitsClean` (short and default grace, SIGTERM during active utterance returns nil/exit 0 within grace+750 ms) and `TestRunShutdownGraceZeroNoSessionsExitsClean` (grace 0, zero sessions returns nil within 750 ms).
- Log/field contract: WARN messages and `voicegod: stopped` fields as above are asserted by those tests and documented in `docs/CONFIG.md` §"Shutdown exit-code contract"; `make gate` and `make race` cover the daemon package.
