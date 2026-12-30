# ADR-0022: Engine health and watchdog resilience under host CPU starvation

- **Status:** Accepted
- **Date:** 2026-12-30
- **Deciders:** architect (design); owner/orchestrator approved 2026-12-30
- **Supersedes:** Amends ADR-0014 §1.5 (watchdog predicate), §2.1 (initial-spawn `EXCLUDED` rule and timeout accounting), §2.1 recovery-budget give-up; amends ADR-0004 §2.2 (`WATCHDOG=1` gate and notify send bounds). Does not supersede the ADR-0014 state machine, recoverable `DEAD` quarantine, generation fencing, capability rules, or SDK/SSIP contract.
- **Related:** ADR-0003 `docs/adr/0003-plugin-process-lifecycle.md`, ADR-0004 `docs/adr/0004-systemd-service-integration.md`, ADR-0014 `docs/adr/0014-engine-reliability-and-contract-v2.4.md`; incident evidence `tmp/vg-20261230-1323.log`, live log `~/.config/voicego/voicegod.log` 2026-12-30T13:20:17–13:24:40; report `docs/reports/2026-12-30-architect-engine-health-resilience.md`; `docs/SPEC_V2.md` §3/§6; `internal/plugin/{config.go,plugin.go,supervisor.go}`, `cmd/voicegod/notify.go`, `internal/sdnotify/sdnotify.go`, `contrib/systemd/voicegod.service`.

## 0. Changelog

- 2026-12-30 — Accepted. Defines load-resilient engine health supervision and a process-liveness systemd watchdog gate: classify health-probe failures (hard process/transport failure vs deadline/timeout), distinguish host scheduling starvation from engine-specific unresponsiveness via the daemon's own scheduler delay, stagger probes with jitter, require consecutive non-starved deadline failures plus an unresponsive grace, move deadline/timeout-class failures onto a non-budget-exhausting recoverable quarantine with capped exponential cooldown, make initial/respawn/probe handshake timeouts recoverable quarantines instead of permanent `EXCLUDED` or budget spend, and decouple `WATCHDOG=1` from engine state while hardening the notify retry path.

## 1. Context

### 1.1 Observed failure (v2.8.7, 2026-12-30)

The host CPU was saturated by a compile job. The live daemon log shows:

- At `13:20:17.253–.552`, all nine engines (`espeak-ng`, `granit`, `largo`, `lumen`, `newfon`, `piper`, `piper-streaming`, `vesper`, `zarya`) transition `READY -> CRASHED` with `cause="engine health check failed: health ping failed: rpc error: code = DeadlineExceeded desc = context deadline exceeded"`. Five more crash at `13:20:23.926–.953`. `engine_restart_triggers_total=0` at `13:20:21` — the signal came from health probes, not the dispatcher.
- Every engine restarts, reaches `READY`, and fails its next health ping; attempts accumulate (`attempt=1..5`, backoff `1/2/4/8/16 s`) to `DEAD` (`13:22:06` onward), then recovery probes run (`10s → 20s → 40s → …`, `attempt=1..5`) and fail with `engine "…" handshake failed: context deadline exceeded` (`13:23:17–23`), ending terminal `DEAD`/`EXCLUDED`.
- Once no engine is healthy, `Supervisor.Healthy()` is false, so `runWatchdog` withholds `WATCHDOG=1`; systemd's `WatchdogSec=30s` expires at `13:23:51`, sends `SIGABRT` (Go prints the goroutine dump; the dump itself takes >15 s under load), then `stop-watchdog` times out and systemd `SIGKILL`s at `13:24:06`. The dump's `Supervisor.Healthy` frame at `13:24:11` (`supervisor.go:789`) is the dump capture in progress (goroutine runnable/preempted), not a lock deadlock.
- The watchdog goroutine also logged `watchdog notify failed err="sdnotify: write: … i/o timeout"` at `13:23:38` — the 100 ms `sdnotify` write deadline expired under the same starvation.
- On restart under continuing load, eager boot handshakes (`HandshakeTimeout=30s`) fail; `spawn()` maps any initial failure to `EXCLUDED` forever (`plugin.go:1401-1425`), and `Boot` is fatal when zero engines are available (`supervisor.go:237-310`), so systemd retried until `StartLimitBurst=10/120s` (`contrib/systemd/voicegod.service:10-18`) was exhausted.

### 1.2 Root causes in the current design

1. **One-level health signal.** `startHealthWatcher` (`plugin.go:1620-1704`) pings every 1 s with a 1 s context deadline (`config.go:36-45`, `withDefaults` `config.go:134-136`, `healthPingTimeout` `config.go:356-361`). Any error, including gRPC `DeadlineExceeded`, is reported as a crash on the first occurrence. There is no error classification, no consecutive-failure hysteresis, no distinction between process/transport death and an RPC deadline, and no jitter/stagger: all watchers use `time.NewTicker(1s)` started in boot/respawn waves, so under CPU starvation they fire and time out together.
2. **Load timeouts consume the hard crash budget.** `handleCrash` (`plugin.go:1882-1980`) charges one of five `Backoff` attempts per health failure; respawn failure recurses as another crash. `probeRecovery` (`plugin.go:1265-1320`) charges one of `recovery_max_attempts` probes; any handshake timeout is charged and reaches terminal `DEAD` (`enterDead`/`enterTerminalDead` `plugin.go:1214-1263`). Under sustained load this guarantees give-up in minutes, even though no engine died.
3. **Initial spawn timeout is permanent.** Any first-spawn failure, including a load-induced `context.DeadlineExceeded` during the 30 s handshake, makes the engine `EXCLUDED` forever (`spawn` `plugin.go:1401-1425`); with all eager engines timed out at once, `Boot` fails and systemd enters a restart loop that competes with the same load.
4. **Watchdog escalates engine starvation into daemon restarts.** `daemonHealthy` (`notify.go:143-153`) requires `srv.Healthy() && sup.Healthy()`, and `Supervisor.Healthy()` (`supervisor.go:789-814`) is false when all engines are terminal `DEAD`/`EXCLUDED`. Systemd restarting `voicegod` cannot repair an engine-level/load condition; it drops sessions, re-runs slow handshakes under load, and can end at `StartLimitBurst` with no daemon.
5. **Notify send tolerance is 100 ms.** `sdnotify.notifyTimeout = 100ms` (`internal/sdnotify/sdnotify.go:19,66`) and a failed keepalive is only retried at the next 15 s tick, leaving one missed tick able to collide with `WatchdogSec=30s`.

### 1.3 Prior art / constraints

- gRPC health checking (`grpc_health_v1.Check`) reports `SERVING`; `DEADLINE_EXCEEDED` proves only that a reply did not arrive within the caller's deadline. Under scheduler starvation both client and server processes are descheduled, so a single deadline is not evidence of engine death; this is why liveness probes in Kubernetes-style supervisors use `timeoutSeconds`, `periodSeconds`, and `failureThreshold` instead of a single failing call.
- systemd `WatchdogSec` supervises the daemon process (`sd_notify(3)` `WATCHDOG=1`); engine lifecycle is already supervised in-process by the supervisor with per-engine state and recovery.
- Hard invariants unchanged: `voicegod` links no TTS library; no SSIP wire, engine gRPC/SDK, public engine-`State` enum, or TOML schema changes; ADR-0014 generation fencing, atomic READY commit, fast `503` while quarantined, and hard-crash backoff/recovery semantics are preserved except for the explicit amendments above.

## 2. Decision

### 2.1 Vocabulary and error classification

Add a pure classifier for one health probe. Classes:

| Condition | Class | Action |
|---|---|---|
| `err == nil` and `Check` response `SERVING` | `ok` | Reset soft-failure streak and first-failure time. |
| `gpClient.Exited()` (checked before and after the probe, with the existing bounded exit grace) | `exit` (hard) | Immediate crash reason `exit`, unchanged. |
| `status.Code(err) == codes.Unavailable`, `io.EOF`, transport-closed / connection gone (`errHealthTransport`) | `hard` | Immediate crash reason `health`, unchanged. |
| Response received with status != `SERVING` | `hard` | Immediate crash reason `health` (`detail` includes status). |
| `context.DeadlineExceeded`, `os.ErrDeadlineExceeded`, `codes.DeadlineExceeded`, `codes.ResourceExhausted`, `codes.Canceled` not caused by our stop/ping cancel, or a `net.Error` with `Timeout()` | `deadline` (soft) | Enter starvation/hysteresis logic (§2.2); never a single-failure crash. |
| Any other gRPC status or watcher panic / other error | `hard` | Immediate crash reason `health`, unchanged. |
| Probe error while `stop` is closed or `pingCtx` is canceled by stop/shutdown | `stopped` | Return without signaling (not a crash). |

Add sentinels in `internal/plugin/errors.go`: `errTimeoutCause` (matched by `errors.Is` through wrappers), `isLoadTimeout(err) bool` (the deadline-class predicate above), and `timeoutCause(cause error) error` producing `fmt.Errorf("%w: %w: %v", errCrashHealth, errTimeoutCause, cause)` (or `errCrashSpawn`+`errTimeoutCause` for handshake failures) so `crashReasonOf` still maps hard reasons and `isTimeoutCause(err)` identifies timeout-class causes. Health check must also verify `resp.Status == SERVING` (`healthCheck` `plugin.go:1718-1723`).

### 2.2 Self-starvation discrimination and hysteresis

Do not guess host load from `/proc/loadavg` (coarse, platform-specific, unrelated to whether this daemon was scheduled). Measure the daemon's own scheduling delay per probe in the health watcher:

- Replace the ticker with a timer loop. Per-probe wait is `HealthInterval + U[0, HealthInterval)`; the first wait is an offset `U[0, HealthInterval)` so engines started together are staggered. Jitter source is `math/rand/v2` (safe for concurrent use), injectable via an unexported test hook.
- Before waiting, record `deadline = now() + wait`. When the timer fires, compute `lateness = max(0, now() - deadline)`. When the probe returns, compute `overshoot = max(0, elapsed - HealthPingTimeout)`.
- `starved = lateness > HealthStarvationThreshold || overshoot > HealthStarvationThreshold`.
- A deadline-class failure with `starved == true` is attributed to host scheduling starvation: increment `engine_health_starved_total{engine}`, log rate-limited `engine health starved` (first per episode at INFO, subsequent at DEBUG; fields `sched_delay_ms`, `overshoot_ms`, `timeout_ms`), and **do not increment, reset, or otherwise alter the soft-failure streak**. Continue probing.
- A deadline-class failure with `starved == false` advances the soft-failure streak: on streak 0 set `firstFailureAt = now()`; increment; when `streak >= HealthFailureThreshold && now()-firstFailureAt >= HealthUnresponsiveGrace`, emit exactly one timeout-class health signal (`errCrashHealth` + `errTimeoutCause`, detail `"unresponsive: …"`) and exit the watcher generation as today. Metric `engine_health_unresponsive_total{engine}`; log WARN `engine unresponsive` with `consecutive_failures`, `since_first_ms`, `ping_timeout_ms`.
- Any successful probe resets streak and `firstFailureAt`; if the episode had starved probes or soft failures, log INFO `engine health recovered` with `starved_probes`, `deadline_failures`.
- Threshold and grace are both required (`AND`). Hysteresis state is watcher-local (one goroutine per generation; no extra goroutines or channels). The existing cap-1 `healthCrash` channel, generation validation, and panic-to-crash recovery are unchanged.

### 2.3 Timeout-class failure semantics (never consumes hard budgets)

Timeout-class failures (`isTimeoutCause` / `isLoadTimeout`) are a separate policy from ADR-0014 hard crashes:

- They **never increment `attempts` or `recoveryAttempts`** and **never enter terminal `DEAD`**.
- They enter or return to a recoverable `DEAD` quarantine (`recoveryPhase = recoveryQuarantined`, `deadRecoverable = true`, one generation-tagged recovery timer armed) so `EnsureReady` fails fast with `503 ERR ENGINE_DEAD` and the existing recovery probe path runs on the timer. Public states and transitions: `READY/BUSY -> CRASHED -> DEAD(recoverable)`, `HANDSHAKING -> DEAD(recoverable)` (initial spawn), `RESTARTING -> DEAD(recoverable)` (respawn timeout), `DEAD(probing) -> DEAD(quarantined)` (probe timeout).
- Cooldowns are capped exponential, tracked by a manager-owned `timeoutStreak` (incremented once per timeout-class failure; reset to 0 only by the existing `StableResetAfter` stable-window timer and by a successful initial spawn):
  - `healthTimeoutBackoff(streak) = min(1s * 2^(streak-1), TimeoutBackoffMax)` for a confirmed unresponsive live engine (first quarantine delay 1 s).
  - `probeTimeoutBackoff(streak) = min(base * 2^(streak-1), TimeoutBackoffMax)`, `base = recoveryCooldown()` with a 1 s floor when recovery is disabled, for initial-spawn timeouts, respawn-handshake timeouts, and recovery-probe timeouts (default sequence 10 s, 20 s, 40 s, … capped at 5 m).
- `enterTimeoutQuarantine(cause, delay)` (manager-only, new helper near `enterDead`): stop stable timer, stop health watcher, `clearEpoch()`, clear `deadSince` if re-entering, set `recoveryPhase = recoveryQuarantined`, `setDeadRecoverable(true)`, `armRecoveryTimer(delay)`, `setState(StateDead, cause)`, log `engine dead` with `terminal=false`, `recoverable=true`, `reason=timeout`, `timeout_streak`, `recovery_in_ms`. It does not touch `attempts`/`recoveryAttempts` and does not call `enterDead`/`enterTerminalDead`.
- `handleCrash` (`plugin.go:1882-1980`): after the existing teardown/crash metric/`CRASHED` publish, if `isTimeoutCause(crashCause)`, run the persisted decision guard (`timeoutPending`/timeout delay fields mirroring `restartPending` so a contained panic cannot double-increment `timeoutStreak` or duplicate the timer), increment `timeoutStreak`, and call `enterTimeoutQuarantine`. No `CRASHED -> RESTARTING` and no `EngineRestartAttempt` for timeout-class causes. Hard-crash causes keep the existing 1/2/4/8/16 s × 5 path unchanged.
- `handleCrash` respawn failure: if `isLoadTimeout(err)` (wrap via `respawn` error), do not recurse as a fresh spawn crash; increment `timeoutStreak`, count `engine_timeout_failures_total{engine,kind="spawn"}`, call `enterTimeoutQuarantine(errCrashSpawn wrapped, probeTimeoutBackoff(timeoutStreak))`. Non-timeout respawn failures keep the existing recursion and budget charge.
- `spawn` (`plugin.go:1401-1425`): if `isLoadTimeout(err)`, `discardStagedEpoch()` then `enterTimeoutQuarantine` with `probeTimeoutBackoff(timeoutStreak)` instead of `StateExcluded`. Permanent failures (bad binary/exec, handshake protocol/name/version/catalog validation, immediate exit) remain `EXCLUDED` forever as today.
- `probeRecovery` (`plugin.go:1265-1320`): keep incrementing `recoveryAttempts` at probe start for re-entrancy/panic invariants. On error: `discardStagedEpoch()`; if `isLoadTimeout(err)`, **refund** the probe charge (`recoveryAttempts--`, floored at 0), count `EngineRecoveryFailure` and `engine_timeout_failures_total{engine,kind="probe"}`, increment `timeoutStreak`, re-quarantine with `probeTimeoutBackoff(timeoutStreak)` (`requarantineWithDelay` helper; do not check `recoveryBudgetExhausted`), log WARN `engine recovery probe timed out; re-quarantining` with `timeout_streak`, `backoff_ms`, `err`. Non-timeout failures keep the existing budget check, `enterTerminalDead` on exhaustion, and `recoveryDelay` cooldown.
- `Boot` (`supervisor.go:237-310`): with warn policy, an eager engine whose spawn times out is now recoverable `DEAD`; the zero-engines-fatal check uses a new `bootUsable()` (any READY/BUSY, lazy REGISTERED, or DEAD with `deadRecoverable=true`) so `Boot` returns nil when all engines are timeout-quarantined and the daemon starts serving (`503` for quarantined engines) while recovery probes bring them up. All-`EXCLUDED`/terminal still returns the existing fatal error. `validate=strict` stays fatal on any boot failure, including a timeout.
- `DisableRecovery` / `recovery_cooldown="0s"` continues to give hard crashes the v2.3 terminal outcome; timeout-class failures still use timeout quarantine/retry because they are load resilience, not crash recovery (document this in config docs).
- `handleStableTimerFire` (`plugin.go:1038`): reset `timeoutStreak = 0` together with `attempts`/`recoveryAttempts`; log field included. `spawn` success resets `timeoutStreak` with `attempts`. Teardown resets all pending timeout decision fields.
- `errCrashHealth` still maps to reason `health`: a confirmed unresponsive live engine records `engine_crashes_total{reason="health"}` once and transitions `READY -> CRASHED`; the load-starved probes do not. Add new metrics rather than changing existing label sets.

### 2.4 Watchdog predicate and notify retry

- Add `Supervisor.Alive() bool` (`internal/plugin/supervisor.go`): true when `s != nil && !s.closed`. Keep `Supervisor.Healthy()` and `healthyContrib()` as the engine-availability diagnostic matrix (ADR-0014 tests and observability remain valid); they are no longer the watchdog gate.
- `daemonHealthy` (`cmd/voicegod/notify.go:143-153`) becomes `srv != nil && srv.Healthy() && sup != nil && sup.Alive()` where `healthySupervisor` becomes `aliveSupervisor interface{ Alive() bool }`. Engine state (including terminal `DEAD`/`EXCLUDED`) never withholds `WATCHDOG=1`. This amends ADR-0014 §1.5 and ADR-0004 §2.2: systemd supervises daemon/accept-loop liveness; engine faults stay visible via state/metrics/`503` and are retried by the supervisor instead of restarting the daemon. Truly stuck daemons remain caught by accept-loop death (`srv.Healthy()`), closed supervisor (`Alive()`), or a frozen process failing to send keepalives; the watchdog goroutine itself still suppresses `WATCHDOG=1` when the predicate is false.
- `runWatchdog` (`notify.go:119-136`): on a `Notify("WATCHDOG=1")` error (not `sent=false`, which means no socket), retry after `retryDelay = clamp(watchdogInterval/4, 1ms, 1s)` up to 3 attempts before the next regular interval; reset the retry counter on success. `sdnotify.notifyTimeout` (`internal/sdnotify/sdnotify.go:19`) increases from 100 ms to 1 s (still bounded; applies to all notifications). Keep the existing WARN when the predicate fails.

### 2.5 Defaults and configuration surface

Additive `enginehost.Config` fields with zero-value defaults (no TOML schema keys in this change; existing configs are untouched and production gets the new defaults because `cmd/voicegod/main.go:622` leaves them zero):

| Field | Default | Meaning |
|---|---|---|
| `HealthInterval` | `1s` (unchanged) | Base probe cadence; actual wait is `interval + U[0, interval)` (1–2 s). |
| `HealthPingTimeout` | `2s` (was `1s`) | Per-probe gRPC `Check` deadline. |
| `HealthFailureThreshold` | `3` | Consecutive non-starved deadline failures required. |
| `HealthUnresponsiveGrace` | `8s` | Minimum elapsed since first non-starved failure. |
| `HealthStarvationThreshold` | `250ms` | Timer lateness or deadline overshoot above which a timeout is load-attributed. |
| `TimeoutBackoffMax` | `5m` | Cap for timeout-class quarantine/retry cooldown. |

`HealthPingTimeout` remains the bound for `stopHealthWatcher` wait (now 2 s). Existing tests that set only `HealthInterval` inherit the 2 s ping timeout; tests asserting old defaults/1 s crash semantics must be updated. Exposing `[engines].health_*` TOML keys is a possible later additive change, not required for this fix.

### 2.6 Invariants, cancellation, shutdown

- One health-watcher goroutine and one manager goroutine per engine generation, as today; no new background goroutines. Hysteresis state is local to the watcher; timeout retries use the existing single `recoveryTimer` (generation-tagged) and manager loop.
- Stop/shutdown cancellation (`stop`, `pingCtx`, manager ctx) returns from the watcher without emitting a crash; in-flight ping is canceled; `stopHealthWatcher` bounded wait stays `healthPingTimeout` and its kill-if-stuck fallback is unchanged.
- One crash signal per generation maximum; hard signals still immediate; soft signal only once after hysteresis; timeout-class causes never call `enterTerminalDead`; all timeouts remain bounded by `HandshakeTimeout`/`HealthPingTimeout`/timer delays.
- Fast `503` while quarantined/probing holds for timeout quarantine (`StateDead` + `deadRecoverable`); parked `EnsureReady` waiters are woken by `setState(StateDead)` with `ErrEngineDead`.
- `Supervisor.Healthy()` nil/closed/zero-engine semantics unchanged; `Alive()` nil/closed false.

### 2.7 Implementation contract (files and functions)

Authoritative checklist and test list are in `docs/reports/2026-12-30-architect-engine-health-resilience.md` §4–§5. Summary:

- `internal/plugin/config.go`: add fields/defaults above; helpers `healthFailureThreshold()`, `healthUnresponsiveGrace()`, `healthStarvationThreshold()`, `timeoutBackoffMax()`; update `withDefaults`, `healthPingTimeout`.
- `internal/plugin/errors.go`: `errTimeoutCause`, `errHealthNotServing` (optional), `isLoadTimeout`, `timeoutCause`; keep `crashReasonOf` reason mapping.
- `internal/plugin/health.go` (new): pure `classifyHealth`, starvation/hysteresis tracker (`healthTracker`), jitter/timer wait, `runHealthWatcher`; `plugin.go` `startHealthWatcher`/`pingPlugin`/`healthCheck` adapt to it (health check validates `SERVING`). Keep generation fencing and channel semantics.
- `internal/plugin/plugin.go`: `timeoutStreak` and timeout decision fields on `enginePlugin`; `enterTimeoutQuarantine`, `requarantineWithDelay`, `healthTimeoutBackoff`, `probeTimeoutBackoff`; timeout branch in `handleCrash`; respawn timeout branch; initial-spawn timeout branch in `spawn`; probe timeout refund branch in `probeRecovery`; `timeoutStreak` resets in `handleStableTimerFire`/`spawn`/teardown; logs.
- `internal/plugin/supervisor.go`: `bootUsable()` in `Boot`; `Alive()`; comments on `Healthy()`.
- `cmd/voicegod/notify.go` + `internal/sdnotify/sdnotify.go`: `daemonHealthy` uses `Alive()`; retry loop; `notifyTimeout=1s`.
- `internal/metrics/{metrics.go,prometheus.go,reporter.go}`: `EngineHealthStarved(engine)` → `voicegod_engine_health_starved_total{engine}`, `EngineHealthUnresponsive(engine)` → `voicegod_engine_health_unresponsive_total{engine}`, `EngineTimeoutFailure(engine, kind)` (kind ∈ `spawn|probe`) → `voicegod_engine_timeout_failures_total{engine,kind}`; snapshot/reporter sums; tests in `internal/metrics`.
- Docs to update in implementation: ADR-0014/0004 amendment notes, `docs/SPEC_V2.md` §3/§6, `docs/ARCHITECTURE_V2.md` watchdog/health sections, `docs/CONFIG.md` watchdog/health/recovery notes, `docs/PLUGIN_CONTRACT.md`/`docs/ENGINE_CONTRACT.md` watchdog statement, `docs/MIGRATION.md`, `contrib/systemd/voicegod.service` comment.

## 3. Alternatives considered

- **Raise `HealthPingTimeout` only (1 s → 5 s or 40×).** Rejected: a fixed timeout still expires during multi-minute CPU saturation (the incident lasted >3 minutes); 40 s exceeds `WatchdogSec` and delays real hang detection by tens of seconds; single-failure restarts still exhaust budgets on handshake timeouts.
- **Consecutive failures only, no starvation detection.** Rejected: sustained load still trips any finite consecutive count/grace within minutes and triggers mass restarts that worsen load.
- **Treat all `DeadlineExceeded` as non-fatal forever.** Rejected: violates safety — an engine event-loop wedge on a healthy host would never be restarted; synthesis would fail until manual intervention.
- **Keep engine states as the watchdog gate (ADR-0014 §1.5).** Rejected: systemd restarting `voicegod` cannot repair engine-level faults; under load it amplifies the storm, drops sessions, and can exhaust `StartLimitBurst`, leaving no daemon. Watchdog should supervise daemon liveness; engine recovery should stay in-process and observable. Trade-off: terminal all-DEAD no longer escalates through systemd; operators must rely on state/metrics/`healthz` and `ensureReady` errors. Terminal state itself is now unreachable from timeouts and requires repeated hard failures under stable daemon conditions.
- **Use `/proc/loadavg` or system load average as load signal.** Rejected: coarse, Linux-specific, and does not measure whether the daemon itself was scheduled; self timer-lateness/deadline-overshoot measures the actual confounder directly and is testable.
- **Dynamic per-probe timeout scaling up to 40×.** Rejected for now: complicates detection bounds and exceeds the watchdog horizon; hysteresis + starvation discrimination + bounded cooldown cover the observed failure. Can be added later if telemetry shows a gap.
- **Never auto-restart hung engines, or add a separate watchdog process.** Rejected: safety/simplicity; generation-fenced supervisor recovery already exists.

## 4. Consequences

- **Positive:** Under host CPU saturation all engines stay `READY`, no crash/restart storm, no attempt exhaustion, no watchdog-triggered daemon kill, and no boot `EXCLUDED` cascade; probes resume when load clears. A truly crashed process (exit/transport) is still detected and restarted on the hard budget; a truly hung engine on a responsive host is quarantined after ~10–12 s at defaults and recovered by the normal probe path (1 s first cooldown), with fast `503` while quarantined. Timeout-class failures can never cause terminal `DEAD`.
- **Negative / operational:** A permanently unresponsive or crash-looping plugin is retried at most once per `TimeoutBackoffMax` (5 m) instead of reaching terminal give-up; it remains visible as recoverable `DEAD` with metrics. `Supervisor.Healthy()` no longer gates the watchdog; this is documented in ADR-0014/0004 amendments and `docs/CONFIG.md`. New metrics/log fields add noise only per episode (starved log deduplicated). `HealthPingTimeout` transiently doubles the worst-case watcher stop wait to 2 s (still bounded).
- **Compatibility:** no SSIP, engine contract/SDK, state-enum, or TOML schema change; existing configs unchanged. `enginehost.Config` fields additive with zero-value defaults. `Supervisor.Alive()` additive; `Healthy()` matrix preserved. Existing tests that assert health-timeout crashes/metrics or terminal-DEAD watchdog withholding are updated to the new contract (`TestHealthFailureDetectedAsCrash`, `TestDaemonHealthyPredicate`, `TestIntegration_RecoveryTerminalWatchdog`, default assertions).
- **Residual risks / follow-ups:** (a) Dispatcher inter-chunk wedge detection (3 s) and synthesis stream deadlines are separate from health pings; under extreme starvation a slow synthesis stream could still trigger `RestartOnWedgeClient` and consume hard budget — audit/measure separately (no wedge triggers in the 2026-12-30 incident). (b) Engines OOM-killed by the host count as hard `exit` crashes and can still consume the hard budget across repeated kills; `recovery_max_attempts=-1` remains an operator mitigation. (c) Watchdog still detects process/accept-loop liveness, not a single-subsystem deadlock; unchanged from ADR-0004. (d) Timer-lateness discrimination assumes the daemon and engine children share host scheduling pressure; an engine-specific cgroup throttle while the daemon is healthy looks like engine unresponsiveness (restart, then timeout cooldown) rather than starvation.

## 5. Metrics / how to validate

Deterministic tests (all with injected probe/timer/clock hooks or real stub plugins; no live audio/systemd required):

1. **Classification matrix:** `ok`, `DeadlineExceeded` (context and gRPC), `ResourceExhausted`, `Canceled` without stop, `Canceled`/deadline with stop closed (ignored), `Unavailable`/EOF, `Internal`, non-`SERVING` response, exited process, `net.Error` timeout, starvation boundary (`lateness`/`overshoot` just below/above 250 ms).
2. **Hysteresis tracker (fake clock):** threshold not met; grace not met; both met → one timeout signal; success resets streak; starved failures neither advance nor reset streak and do not emit; hard error emits immediately regardless of streak.
3. **All engines starved together then recover:** three stub engines with injected probes returning deadline + sched delay > threshold for >3× grace; assert all stay `READY`, `engine_health_unresponsive_total=0`, `engine_crashes_total{reason=health}=0`, `engine_restart_attempts_total=0`, no `engine_dead`; `engine_health_starved_total` increments; when delay clears, probes succeed with no recovery/restart and no goroutine leak.
4. **Truly stalled engine (responsive daemon):** fake probe blocks/timeouts with no starvation; after threshold+grace → `READY→CRASHED→DEAD(recoverable)`, `engine_health_unresponsive_total=1`, `engine_crashes_total{reason=health}=1`, `engine_timeout_failures` unaffected for health, `attempts` unchanged, `recovery_pending=1`; timer probe spawns stub → `READY`, `engine_recoveries_total=1`. Update `TestHealthFailureDetectedAsCrash` (SIGSTOP) to this path with small config values.
5. **Health timeout does not exhaust attempts / never terminal:** repeated unresponsive episodes (fake or stub) beyond 5 with `TimeoutBackoffMax` small; assert `attempts < 5`, `StateDead` recoverable never terminal, cooldown sequence 1,2,4,… capped, `timeout_streak` resets after `StableResetAfter` READY.
6. **Hard crash/exit still detected/excluded:** SIGKILL/SIGSTOP exit path reason `exit` even with simulated starvation delay; immediate health server error/NOT_SERVING consumes hard budget and reaches terminal `DEAD` after 5 (existing crash tests extended); initial `crash_on_init`/validation failure still `EXCLUDED` and zero-engines `Boot` still fatal (`TestCR2_CrashOnInit_ExcludedNotRestarted` unchanged).
7. **Boot under slow engines:** all eager engines handshake timeout (tiny `HandshakeTimeout` + delayed start/dispense hook): warn-mode `Boot` returns nil, states `DEAD` recoverable with timers armed, no `EXCLUDED`, `engine_timeout_failures_total{kind="spawn"}` increments; releasing handshake delay lets probes reach `READY`; strict-mode still fails; lazy first-use timeout → `DEAD` recoverable and fast `503` via `EnsureReady`.
8. **Respawn/probe handshake timeout accounting:** hard crash charges 1 attempt; respawn timeouts do not charge additional attempts and enter timeout quarantine; recovery probe timeouts refund `recoveryAttempts`/do not exhaust `recovery_max_attempts` or go terminal, cooldown grows and caps; non-timeout probe failure still consumes budget and terminals.
9. **Watchdog predicate/notify:** `daemonHealthy` true when server accept loops alive and supervisor `Alive()`, even if all engines terminal `DEAD`/`EXCLUDED`; false for server dead, supervisor closed/nil, server nil; `Alive()` false after Shutdown; update `TestDaemonHealthyPredicate`, `TestIntegration_RecoveryTerminalWatchdog`; notify retry test: first `Notify` returns error then success within retry delay → `WATCHDOG=1` delivered before next interval; `sent=false` does not retry; `STOPPING` still stops watchdog.
10. **Concurrency/leaks:** `make race` on `internal/plugin`, `cmd/voicegod`, `internal/metrics`; new tests run under race; goroutine-count assertion before/after watcher cycles (no leaked watchers/probes).

Acceptance numbers: zero load-induced crashes/restarts under simulated all-engine starvation; unresponsive detection at defaults within ~15 s (3 non-starved failures + 8 s grace with 1–2 s jittered cadence) and never via starved probes; process-exit detection unchanged (≤ ~2 s at jittered cadence); boot with all engines handshake-timing-out returns nil in warn mode after one `HandshakeTimeout`; no systemd restart/`StartLimitBurst` path triggered by engine states; `engine_health_starved_total`/`engine_health_unresponsive_total`/`engine_timeout_failures_total` visible in `/metrics` and metrics snapshot.
