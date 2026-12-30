# Engine health and watchdog resilience under host CPU starvation — design report and implementation spec

- **Date:** 2026-12-30
- **Author:** architect
- **Decision:** ADR-0022 `docs/adr/0022-engine-health-resilience-under-load.md`
- **Status:** Design only. No production code, config, or service was modified; no live daemon/audio/Orca process was touched. Evidence read-only from `tmp/vg-20261230-1323.log` and `~/.config/voicego/voicegod.log`. ADR + `docs/decisions.md` row written.
- **Target:** voicegod v2.8.7 robustness failure observed on 2026-12-30 under compile-induced host CPU saturation.

## 1. Evidence summary

| Observation | Source |
|---|---|
| systemd `Watchdog timeout (limit 30s)!` at `13:23:51`; `SIGABRT`; `stop-watchdog` timeout `13:24:06`; `SIGKILL`; restart failures (`status=1/FAILURE`, counter 15) | `tmp/vg-20261230-1323.log:1-2, 610, 648`; owner summary |
| Go goroutine dump spans 13:23:52–13:24:11 under load; `Supervisor.Healthy` frame at `supervisor.go:789` is a runnable/preempted goroutine during dump capture, not a mutex hang | `tmp/vg-20261230-1323.log:21, 1084-1086` |
| All 9 engines `READY -> CRASHED`, cause `health ping failed: rpc error: code = DeadlineExceeded` within 300 ms (`13:20:17.253–.552`), 5 again at `13:20:23.926–.953` | `~/.config/voicego/voicegod.log:22302-22309, 22440-22444` |
| `engine_restart_triggers_total=0` at 13:20:21; `engine_crashes_total=13`, `engine_restart_attempts_total=13`, backoff all 1000 ms | `~/.config/voicego/voicegod.log:22396` |
| Restart budget exhausted (`attempt=5 max_attempts=5` → `DEAD` recoverable), recovery probes then fail with `handshake failed: context deadline exceeded` at `13:23:17–23`; engines reach terminal `DEAD`/`EXCLUDED` | `~/.config/voicego/voicegod.log:23248-23633` |
| `watchdog notify failed err="sdnotify: write: write unixgram ... i/o timeout"` at `13:23:38` | `~/.config/voicego/voicegod.log:23631` |
| Boot-time restarts under continuing load failed repeatedly (`12-29 23:58`–`12-30 00:01`, SIGABRT/watchdog, `status=1/FAILURE`, restart counter 15) | owner evidence |

No wedge triggers were recorded in the 13:20 window (`engine_restart_triggers_total=0`); the cascade was health-check driven.

## 2. Root-cause chain (current v2.8.7 code)

1. `internal/plugin/config.go:36-45,134-136,356-361`: `HealthInterval` and `HealthPingTimeout` both default to 1 s. `cmd/voicegod/main.go:622-630` leaves them zero, so production uses 1 s/1 s. They are not configurable in `[engines]` TOML.
2. `internal/plugin/plugin.go:1620-1704` (`startHealthWatcher`): single `time.NewTicker(1s)` per engine, no initial offset or jitter, no error classification, no consecutive-failure counter. Any ping error — including gRPC `DeadlineExceeded` caused by host starvation — sends one `errCrashHealth` immediately and exits the watcher generation.
3. `internal/plugin/plugin.go:1882-1980` (`handleCrash`): one crash charges one of five `Backoff` attempts (1/2/4/8/16 s, `config.go:120-126`); respawn spawns a new child with a fresh 1 s health watcher; if load persists it times out again after 1 s and consumes the next attempt. Respawn handshake errors recurse as fresh crashes (`handleCrash` respawn branch) and consume further attempts.
4. After 5 attempts `enterDead` (`plugin.go:1214-1241`) enters recoverable `DEAD`; `probeRecovery` (`plugin.go:1265-1320`) increments `recoveryAttempts` at start, and each load-induced handshake timeout consumes one of `recovery_max_attempts=5` (`config.go:177-179`), ending `enterTerminalDead` (`plugin.go:1243-1263`, reason `max_recovery_attempts`). State `DEAD` cannot be entered from a failed initial spawn at all: `spawn` (`plugin.go:1401-1425`) maps every first-spawn failure, including timeout, to `StateExcluded` permanently (ADR-0014 design).
5. `internal/plugin/supervisor.go:789-814` (`Healthy`) returns false when every engine is terminal `DEAD`/`EXCLUDED`; `cmd/voicegod/notify.go:143-153` (`daemonHealthy`) requires `srv.Healthy() && sup.Healthy()`, so `runWatchdog` (`notify.go:119-136`) withholds `WATCHDOG=1`; `WatchdogSec=30s` (`contrib/systemd/voicegod.service:18`) makes systemd SIGABRT/SIGKILL/restart the daemon. That restart drops sessions, re-runs nine concurrent 30 s handshakes (`HandshakeTimeout`, `plugin.go:1453`) under the same load, and with all engines timing out at boot (`Boot` zero-engines fatal `supervisor.go:237-310`, `anyAvailable` `supervisor.go:440-454`) systemd loops until `StartLimitBurst=10/120s` (`voicegod.service:10-11`).
6. Secondary: `internal/sdnotify/sdnotify.go:19,66` bounds each notify write to 100 ms; the 13:23:38 write timed out under load, and `runWatchdog` only retries at the next 15 s tick.

## 3. Decision summary (see ADR-0022 for the contract)

- **Hard vs soft health signals.** Process exit / transport gone / non-`SERVING` / non-deadline RPC error stay single-failure crashes on the ADR-0014 hard budget. `DeadlineExceeded` (and `ResourceExhausted`/non-stop `Canceled`) is soft and never crashes on one occurrence.
- **Self-starvation discrimination.** The watcher measures its own timer lateness and probe deadline overshoot. A deadline failure with either > `HealthStarvationThreshold` (250 ms) is attributed to host scheduling starvation: metric `engine_health_starved_total`, no streak change, no crash. Only a non-starved deadline failure advances the soft streak.
- **Hysteresis + jitter.** Probes use a timer (not ticker) with initial offset `U[0, interval)` and inter-probe wait `interval + U[0, interval)` (1–2 s default). Require `HealthFailureThreshold=3` consecutive non-starved deadline failures AND `HealthUnresponsiveGrace=8s` since first failure. A success resets; starved probes neither advance nor reset.
- **Timeout-class failures never consume hard budgets.** Confirmed unresponsive live engine, initial-spawn timeout, respawn handshake timeout, and recovery-probe timeout all enter/return to recoverable `DEAD` quarantine with capped exponential cooldown (health base 1 s; probe base `recovery_cooldown`=10 s; cap `TimeoutBackoffMax`=5 m), `timeout_streak` reset only by the 60 s stable window or successful initial spawn. Recovery-probe timeout refunds the probe charge (`recoveryAttempts--`) and never reaches terminal. Hard crashes keep 1/2/4/8/16 s × 5 + existing recoverable-DEAD probe budget/terminal semantics.
- **Initial spawn timeout is no longer permanent `EXCLUDED`.** Warn-mode `Boot` uses `bootUsable()` (READY/BUSY, lazy REGISTERED, or recoverable `DEAD`) for zero-engines-fatal; daemon starts and serves `503` while probes recover engines. Permanent spawn errors stay `EXCLUDED`; strict mode still fatal.
- **Watchdog supervises daemon liveness.** `daemonHealthy` becomes `srv.Healthy() && sup.Alive()`; `Supervisor.Alive() = !closed`. `Supervisor.Healthy()` remains diagnostic. `runWatchdog` retries a failed `Notify` up to 3 times with `clamp(interval/4, 1ms, 1s)` delay; `sdnotify.notifyTimeout` becomes 1 s.
- No SSIP wire, engine contract/SDK, public state enum, or TOML schema changes; only additive metrics/config fields and documentation updates.

## 4. Implementation spec for go-engineer (authoritative checklist)

Keep changes in `internal/plugin`, `cmd/voicegod/notify.go`, `internal/sdnotify`, `internal/metrics`, and the docs listed in §4.9. Do not modify engine plugins or `pkg/api`.

### 4.1 `internal/plugin/config.go`

Add fields to `Config` (all zero-value default, documented as test/advanced override; not TOML-backed):

- `HealthFailureThreshold int` (default `3`; helper `healthFailureThreshold()` returns 3 when `<= 0`)
- `HealthUnresponsiveGrace time.Duration` (default `8s`; helper returns 8s when `<= 0`)
- `HealthStarvationThreshold time.Duration` (default `250ms`; helper returns 250ms when `<= 0`)
- `TimeoutBackoffMax time.Duration` (default `5m`; helper returns 5m when `<= 0`)

Update `withDefaults`: keep `HealthInterval` default `1s`; change `HealthPingTimeout` default to `2s` and `healthPingTimeout()` fallback to `2s`. Update comments (`plugin.go` comments referencing 1 s). Leave `Backoff` and recovery defaults unchanged.

### 4.2 `internal/plugin/errors.go`

- Add sentinel `errTimeoutCause = errors.New("timeout cause")` and optional `errHealthNotServing = errors.New("engine health status not serving")` (message text can include status).
- Add `isLoadTimeout(err error) bool`: true for `errors.Is(err, context.DeadlineExceeded)`, `errors.Is(err, os.ErrDeadlineExceeded)`, `status.Code(err) == codes.DeadlineExceeded`, `codes.ResourceExhausted`; false for nil. (Do not classify `Unavailable` or `Canceled` globally here; watcher handles stop/cancel and exit separately. If `Canceled` arrives in a non-stop context, classify soft in the watcher via a separate helper.)
- Add `telemetry`/wrap helpers: `timeoutCause(cause error) error` → `fmt.Errorf("%w: %w: %v", errCrashHealth, errTimeoutCause, cause)` and for spawn `spawnTimeoutCause(err error) error` → `fmt.Errorf("%w: %w: %v", errCrashSpawn, errTimeoutCause, err)`; `isTimeoutCause(err error) bool` → `errors.Is(err, errTimeoutCause)`.
- Keep `crashReasonOf` mapping: hard health/timeout-health still maps to `"health"`; spawn timeout wrapper maps to `"spawn"` (it wraps `errCrashSpawn`).

### 4.3 New `internal/plugin/health.go` + `plugin.go` health watcher changes

Extract and make testable:

- `type healthProbeResult struct { status int32; err error; exited bool; stopped bool; schedDelay, overshoot time.Duration; elapsed time.Duration }` or equivalent pure inputs.
- `type healthClass int` with `healthOK`, `healthHard`, `healthDeadline`, `healthStopped`, `healthExit`.
- `classifyHealth(...)` implementing ADR-0022 §2.1: nil err + `Check` status `SERVING` → ok; exited → exit; stopped/pingCtx canceled → stopped; deadline class (context/gRPC DeadlineExceeded, ResourceExhausted, non-stop Canceled, `net.Error.Timeout()`, `os.ErrDeadlineExceeded`) → deadline; `Unavailable`/EOF/transport-closed/non-`SERVING`/other RPC error/panic → hard.
- `healthTracker` pure state machine (no clock internal; methods take `now time.Time`):
  - fields `streak int`, `firstFailure time.Time`, `starvedProbes int`, `deadlineFailures int`
  - `observe(result, class, starved, now) (signal bool)`; `starved = result.schedDelay > threshold || result.overshoot > threshold`.
  - Deadline + starved: increment `starvedProbes`, do not change streak/firstFailure, return false.
  - Deadline + !starved: if streak == 0 set firstFailure=now; streak++; if streak >= threshold && now.Sub(firstFailure) >= grace return true (caller emits once and returns).
  - Success: if streak > 0 or starvedProbes > 0 log recovery; reset streak, firstFailure, starvedProbes, deadlineFailures.
  - Hard: return immediate signal independent of tracker.
- `startHealthWatcher` (`plugin.go:1620-1704`) loop:
  - Use `time.Timer` per wait, not `time.NewTicker`. Initial wait = jitter(interval); subsequent wait = interval + jitter(interval), where `jitter(max)` is uniform `[0,max)` via `math/rand/v2` (injectable unexported Config/test hook for deterministic tests; production call `rand.Int64N` / helper safe for concurrency).
  - Record scheduled deadline; after timer fires compute `lateness = max(0, now.Sub(deadline))`; before/after ping compute `elapsed` and `overshoot = max(0, elapsed - pingTimeout)`; check `gpClient.Exited()` before ping and after error (keep existing 100 ms bounded exit grace loop). Use `pingCtx`/stop checks to avoid classifying our own stop cancel as a failure.
  - `pingPlugin` (`plugin.go:1706-1716`): keep gRPC `Check` bounded by ctx; `healthCheck` (`plugin.go:1718-1723`) must validate `resp.Status == grpc_health_v1.HealthCheckResponse_SERVING` and return `errHealthNotServing` otherwise.
  - Hard/exit classes: send the existing error (reason exit/health) on the per-generation `healthCrash` channel and return, preserving generation fencing and cap-1 behavior. Deadline signal: send `timeoutCause(...)` (wraps `errCrashHealth` + `errTimeoutCause`) and return; count `EngineHealthUnresponsive(engine)` here or in manager state transition (choose one, assert in tests). Starved deadlines: count `EngineHealthStarved(engine)`, rate-limited log (first per episode INFO, subsequent DEBUG; fields `engine`, `sched_delay_ms`, `overshoot_ms`, `timeout_ms`), continue loop.
  - Confirmed unresponsive log: WARN `engine unresponsive` fields `consecutive_failures`, `since_first_ms`, `ping_timeout_ms`, `class="timeout"`.
  - `stopHealthWatcher` (`plugin.go:1746-1778`) unchanged except its wait bound now uses `healthPingTimeout()`=2s; ensure watcher exits immediately on stop/pingCtx cancel without emitting.

### 4.4 `internal/plugin/plugin.go` manager state and accounting

Add manager-owned fields near existing crash/recovery fields (~lines 280-360; placement is implementer's choice, manager-only except counters used in logs/tests):

- `timeoutStreak int`
- `timeoutPending bool`, `timeoutDelay time.Duration`, `timeoutCausePending error` (persisted-decision guard mirroring `restartPending`/`restartBackoff` for contained-panic re-entry; names may differ but semantics required)

Helpers:

- `healthTimeoutBackoff(streak int) time.Duration`: `min(1s * 2^(streak-1), cfg.timeoutBackoffMax())`, streak clamped `>=1`; cap at `TimeoutBackoffMax`.
- `probeTimeoutBackoff(streak int) time.Duration`: base `recoveryCooldown()` if `>0` else `1s`; `min(base * 2^(streak-1), max(base, cfg.timeoutBackoffMax()))`.
- `requarantineWithDelay(cause error, delay time.Duration) time.Duration`: set `recoveryPhase=recoveryQuarantined`, `setDeadRecoverable(true)`, `armRecoveryTimer(delay)`, `setState(StateDead, cause)`; return delay. Refactor existing `requarantine` (`plugin.go:849-860`) to use it with `recoveryDelay(...)`.
- `enterTimeoutQuarantine(cause error, delay time.Duration)`: stop stable timer; stop health watcher; `clearEpoch()`; stop prior recovery timer (arm replaces); set `deadSince` if not already in timeout quarantine; `recoveryPhase=recoveryQuarantined`; `setDeadRecoverable(true)`; `armRecoveryTimer(delay)`; `setState(StateDead, cause)`; log `engine dead` with `terminal=false`, `recoverable=true`, `reason="timeout"`, `timeout_streak`, `recovery_in_ms`, `last_err=cause`; do not touch `attempts`/`recoveryAttempts`; never call `enterTerminalDead`.

Modify:

- `handleCrash` (`plugin.go:1882-1980`), fresh-crash branch: after existing stop-stable/stop-watcher/metric/`CRASHED` publish/logger, if `isTimeoutCause(crashCause)`, branch before the `restartPending` budget decision: if `!timeoutPending`, increment `timeoutStreak`, compute `timeoutDelay = healthTimeoutBackoff(timeoutStreak)`, set `timeoutPending=true`; persist cause/delay before publishing state; call `enterTimeoutQuarantine(crashCause, timeoutDelay)`; clear `timeoutPending`; return. Re-entry in `CRASHED`/`RESTARTING` after a contained panic must not increment `timeoutStreak` twice and must reuse the stored decision; on completion clear pending fields. Hard crash branch (`!isTimeoutCause`) stays byte-for-byte semantically unchanged (attempts budget 1..5, `EngineRestartAttempt`, `ObserveEngineBackoff`, `RESTARTING`, backoff wait, `enterDead` on exhaustion).
- Respawn failure (`handleCrash` after `respawn(ctx)`): if `isLoadTimeout(err)`, do not recurse into fresh-crash charging; increment `timeoutStreak`; `Metrics.EngineTimeoutFailure(name, "spawn")`; `enterTimeoutQuarantine(spawnTimeoutCause(err), probeTimeoutBackoff(timeoutStreak))`; log WARN `engine respawn timed out; quarantining` with `timeout_streak`, `backoff_ms`, `err`. Non-timeout errors keep existing `p.handleCrash(ctx, fmt.Errorf("%w: %v", errCrashSpawn, err))`.
- `spawn` (`plugin.go:1401-1425`): on `dispenseAndCatalog` error, `discardStagedEpoch()` as today; if `isLoadTimeout(err)` → increment `timeoutStreak`, `Metrics.EngineTimeoutFailure(name, "spawn")`, `enterTimeoutQuarantine(spawnTimeoutCause(err), probeTimeoutBackoff(timeoutStreak))`, log WARN `engine spawn timed out; quarantining for recovery`, return (no `StateExcluded`, no `EngineExclusion` metric). Otherwise keep existing `StateExcluded` path/log unchanged. On success reset `attempts=0` and `timeoutStreak=0` (and pending fields) alongside existing reset; `commitReady`.
- `probeRecovery` (`plugin.go:1265-1320`): keep `recoveryAttempts++` at start, `EngineRecoveryAttempt` metric, `probeStageHook` stages, commit path unchanged. On error after `discardStagedEpoch()`: if `isLoadTimeout(err)`: refund budget `if p.recoveryAttempts > 0 { p.recoveryAttempts-- }`; `Metrics.EngineRecoveryFailure(name)`; `Metrics.EngineTimeoutFailure(name, "probe")`; increment `timeoutStreak`; delay := `probeTimeoutBackoff(timeoutStreak)`; `requarantineWithDelay(err, delay)`; log WARN `engine recovery probe timed out; re-quarantining` with `attempt`, `timeout_streak`, `backoff_ms`, `err`, `budget_charged=false`; return. Else keep existing budget-exhausted check/terminal/requarantine/log.
- `handleStableTimerFire` (`plugin.go:1038-1070`): in addition to `attempts=0`, `recoveryAttempts=0`, reset `timeoutStreak=0`, `timeoutPending=false`, pending cause/timer fields nil; include `timeout_streak: 0` in stable log fields.
- `spawn` success / initial READY also clears `timeoutStreak`.
- `teardownOnExit`, `markDead`, `enterDead`, `enterTerminalDead`, `discardStagedEpoch`: clear timeout pending fields; `enterDead`/`enterTerminalDead` only reached from hard paths; do not change their budget logic. If a hard crash enters recoverable `DEAD` and a recovery probe then times out, the probe timeout refunds the probe charge and re-quarantines with `probeTimeoutBackoff`; the original hard-crash `attempts` remain charged as before.
- `handleStepPanic` (`plugin.go:1150-1200`): for StateDead panic during timeout quarantine/probe, keep existing containment; ensure a panic in the new timeout path cannot call `enterTerminalDead` solely because `timeoutStreak` grew (terminal only via `recoveryBudgetExhausted` on non-timeout failures / manager panic cap). Document if panic during probe still counts as failed probe per ADR-0014 A1.
- `isRetiring`/shutdown paths unchanged: retiring engine short-circuits `handleCrash`/probe before timeout branch.

State transitions to assert in tests:

- `READY|BUSY -> CRASHED -> DEAD(recoverable, phase=quarantined)` on confirmed health unresponsive (timeout-class)
- `HANDSHAKING -> DEAD(recoverable)` on initial spawn timeout (eager boot or lazy first use)
- `RESTARTING -> DEAD(recoverable)` on respawn handshake timeout after a hard crash
- `DEAD(probing) -> DEAD(quarantined)` on recovery probe timeout
- `DEAD(quarantined) -> READY` on recovery probe success (existing `commitReady(readyRecovery)`, stable timer armed; `attempts`/`recoveryAttempts`/`timeoutStreak` not reset until stable window, except spawn success)

### 4.5 `internal/plugin/supervisor.go`

- Add `bootUsable() bool` (or extend `anyAvailable` only if no other caller relies on strict READY/lazy meaning — grep shows only `Boot`): true if any plugin is READY/BUSY, or `StateRegistered && load==LoadLazy`, or `StateDead && deadRecoverable`. Use it in `Boot` (`supervisor.go:300-310`) for the zero-engines fatal check; keep the existing error text for all-EXCLUDED/terminal. Strict failure check (`strictFailures`) remains based on `ensureReadyOn` error so strict still fails on timeout. Update eager-failure warn log to mention quarantine vs exclusion based on state (not functionally load-bearing).
- Add `func (s *Supervisor) Alive() bool`: nil receiver false; under RLock return `!s.closed`. Document as watchdog daemon-supervisor liveness (true while supervisor not shut down; independent of engine states). Keep `Healthy()`/`healthyContrib()` unchanged; update comments that say Healthy is the watchdog predicate.

### 4.6 `cmd/voicegod/notify.go` and `internal/sdnotify/sdnotify.go`

- Change interface in `notify.go` to `type aliveSupervisor interface{ Alive() bool }` (keep `healthyServer` for `srv.Healthy()`); `daemonHealthy` returns `srv != nil && srv.Healthy() && sup != nil && sup.Alive()`. Keep nil handling. Update comment (ADR-0014 §1.5 amended by ADR-0022; engine states never withhold keepalive).
- `runWatchdog` (`notify.go:119-136`): keep ticker or switch to timer; on `Notify("WATCHDOG=1")` error (err != nil), retry after `retry := watchdogInterval/4` clamped `[1ms, 1s]`, up to 3 consecutive attempts, then wait next regular interval; reset retry count on success. If `sent == false && err == nil` (no socket/missing path), do not retry (existing debug only). If predicate false, keep existing WARN (at most once per tick) and wait next interval. Ensure `Stopping()` still cancels and joins the goroutine promptly even when sleeping in retry; use ctx-aware timer/select.
- `internal/sdnotify/sdnotify.go`: `notifyTimeout = 1 * time.Second`; update comment/docs. No change to `Watchdog()` parse/clamp (`minWatchdogInterval=100ms`, `maxWatchdogInterval=30s`).

### 4.7 `internal/metrics`

Add additive counters (zero-safe like existing methods), snapshot fields, JSON/reporter/sums, Prometheus output (see existing `EngineCrash` pattern `metrics.go:710-735`, snapshot `metrics.go:1178-1184`, `prometheus.go:106-130`, `reporter.go:81-82`):

- `EngineHealthStarved(engine string)` → snapshot `EngineHealthStarved []EngineCount`, Prometheus `voicegod_engine_health_starved_total{engine}` (help: health probe deadlines skipped because the daemon itself was scheduling-starved).
- `EngineHealthUnresponsive(engine string)` → snapshot `EngineHealthUnresponsive []EngineCount`, Prometheus `voicegod_engine_health_unresponsive_total{engine}` (confirmed non-starved unresponsive events that triggered timeout quarantine).
- `EngineTimeoutFailure(engine, kind string)` with bounded `kind ∈ {spawn, probe}` → snapshot `EngineTimeoutFailures []EngineKindCount` (new struct `{Engine, Kind string; Count uint64}` or equivalent), Prometheus `voicegod_engine_timeout_failures_total{engine,kind}`.
- Keep `engine_crashes_total{reason}` bounded set unchanged; confirmed health unresponsive still calls `EngineCrash(engine, "health")` once when transitioning READY/BUSY→CRASHED. Update metrics snapshot/reporter sums and any golden expected-metric tests.

### 4.8 Log fields (exact minimum)

- starved probe: `engine`, `sched_delay_ms`, `overshoot_ms`, `timeout_ms`, `class="timeout"` (`engine health starved`; first per episode INFO, subsequent DEBUG).
- recovery after starved/soft failures: `engine health recovered`, `engine`, `starved_probes`, `deadline_failures`.
- confirmed unresponsive: `engine unresponsive` WARN, `engine`, `consecutive_failures`, `since_first_ms`, `ping_timeout_ms`.
- timeout quarantine: `engine dead` ERROR (existing message) fields `engine`, `state="dead"`, `terminal=false`, `recoverable=true`, `reason="timeout"`, `timeout_streak`, `recovery_in_ms`, `last_err`.
- probe timeout: `engine recovery probe timed out; re-quarantining` WARN, `engine`, `attempt`, `timeout_streak`, `backoff_ms`, `budget_charged=false`, `err`.
- respawn timeout: `engine respawn timed out; quarantining` WARN, `engine`, `timeout_streak`, `backoff_ms`, `err`.
- boot spawn timeout: `engine spawn timed out; quarantining for recovery` WARN, `engine`, `phase`, `timeout_streak`, `recovery_in_ms`, `err`.
- state transitions continue via existing `setState` INFO lines (`cause` includes timeout detail).

### 4.9 Docs to update during implementation

- `docs/adr/0014-engine-reliability-and-contract-v2.4.md`: amendment note (ADR-0022: watchdog predicate uses `Supervisor.Alive()`; initial-spawn timeout quarantine exception; timeout-class non-budget policy; `Healthy()` diagnostic).
- `docs/adr/0004-systemd-service-integration.md`: §2.2 amendment (gate = server accept loops + supervisor alive; notify 1 s + retry).
- `docs/SPEC_V2.md` §3/§6, `docs/ARCHITECTURE_V2.md` (health/watchdog paragraphs lines ~295-307, 332, 388-389, 621-625), `docs/CONFIG.md` (health/recovery/watchdog lines ~543, 921-922), `docs/PLUGIN_CONTRACT.md` (~572), `docs/ENGINE_CONTRACT.md` (~410), `docs/MIGRATION.md` (new row), `contrib/systemd/voicegod.service` comment lines 16-18.
- Keep `voicegod` linking no TTS library (`make verify-ldd`) — no dependency changes.

## 5. Tests (deterministic; no production daemon/audio)

Use injectable seams in `internal/plugin` (unexported Config/hooks or pure functions) so tests do not depend on real CPU load. Suggested files/names (implementer may adjust names):

1. `internal/plugin/health_test.go` (`package enginehost`):
   - `TestClassifyHealth`: table for ok, `context.DeadlineExceeded`, gRPC `codes.DeadlineExceeded`, `codes.ResourceExhausted`, `ctx.Canceled` with/without stop, `Unavailable`, `io.EOF`, `Internal`, response `NOT_SERVING`, `SERVING`, exited process, `net.Error` timeout.
   - `TestHealthTrackerHysteresis`: fake `now`; threshold/grace combinations; starved failures neither count nor reset; success resets; hard/exit immediate.
   - `TestHealthStarvationBoundary`: lateness/overshoot just below/above 250 ms; `schedDelay` computed from timer deadline and ping elapsed.
   - `TestHealthWatcherStarvedNoCrash`: fake probe returns deadline + starved timing; assert no `healthCrash`, no crash/restart metrics, `EngineHealthStarved` increments, state stays READY; when probe becomes ok, no recovery needed.
2. `internal/plugin/health_resilience_test.go`:
   - `TestAllEnginesStarvedThenRecover`: 3 stub/`newEnginePlugin` engines with injected probe hook failing deadline+starved for >3× grace; assert all READY, zero `engine_crashes_total{reason=health}`, zero `engine_restart_attempts_total`, zero `EngineDead`; starved counters >0; clearing hook yields success within small cadence; no goroutine leak (compare `runtime.NumGoroutine` after stop/shutdown with tolerance).
   - `TestUnresponsiveEngineQuarantinesAndRecovers`: probe times out non-starved; after threshold+grace manager transitions READY→CRASHED→DEAD(recoverable), `EngineHealthUnresponsive=1`, `EngineCrash(health)=1`, `attempts` unchanged, `recovery_pending=1`; advance/allow timer (small config) → probe spawns stub → READY, recovery metrics; assert `daemonHealthy`/`Supervisor.Alive` true throughout.
   - `TestTimeoutNeverExhaustsAttempts`: repeated unresponsive episodes >5 with small `HealthInterval`/`TimeoutBackoffMax`; assert never terminal, `attempts` never incremented, backoff sequence grows/caps, `timeout_streak` resets after stable window (use existing stable hook/test pattern).
   - `TestRespawnHandshakeTimeoutQuarantinesWithoutCharge`: hard crash charges 1 `attempts`; make next respawn handshake deadline using tiny `HandshakeTimeout`/start hook; assert `attempts` stays 1, `EngineTimeoutFailure(kind=spawn)` increments, state DEAD recoverable not terminal; release → READY.
   - `TestRecoveryProbeTimeoutRefundsBudget`: engine in recoverable DEAD with `RecoveryMaxAttempts=1`; probe handshake times out multiple times; assert `recoveryAttempts` not exhausted/terminal, `EngineTimeoutFailure(kind=probe)` increments, pending stays true, cooldown grows; release → READY. Control case: non-timeout probe failure still consumes budget and reaches terminal `max_recovery_attempts`.
   - `TestInitialSpawnTimeoutQuarantinesNotExcluded`: lazy/eager stub spawn with tiny `HandshakeTimeout` + delayed start hook → state DEAD recoverable (not EXCLUDED), timer armed; release → READY. Control: `crash_on_init`/invalid config still EXCLUDED; all-EXCLUDED Boot still fatal.
   - `TestBootAllEnginesHandshakeTimeoutStartsQuarantined`: warn-mode supervisor with 2 eager engines timing out at boot; `Boot` returns nil, no EXCLUDED, both DEAD recoverable, timers armed; release handshake → probes recover READY. Strict-mode variant: `Boot` returns error. Check `bootUsable` all-terminal still fatal.
   - `TestHealthHardErrorStillCrashes`: health server returns `Internal`/`NOT_SERVING` → immediate CRASHED→RESTARTING, hard budget, terminal after budget; `TestHealthFailureDetectedAsCrash` SIGSTOP update to timeout-quarantine path (small threshold/grace, large starvation threshold so not starved; adjust metric assertions to `EngineHealthUnresponsive=1`, crash reason health=1, recovery ok, READY; old restart_attempts/restarts assertions replaced).
   - `TestHealthProcessExitDetectedDespiteStarvedTiming`: SIGKILL child during watcher with injected large lateness; process-exit path still reason `exit` and restarts; verifies hard safety.
3. `internal/plugin/supervision_test.go` / `recovery_test.go`: add `TestSupervisorAlive` (running true, Shutdown/closed false, nil false); keep `TestSupervisorHealthy` and `TestRecovery_HealthyMatrix` unchanged (diagnostic matrix preserved).
4. `cmd/voicegod/notify_test.go`: update `TestDaemonHealthyPredicate`: cases (server alive + supervisor alive → true; server dead → false; supervisor closed → false; engine terminal states no longer part of predicate → add test using real/fake supervisor where all engines terminal still true via `Alive`); nil cases. Add `TestWatchdogNotifyRetry`: fake notifier returns error on first `WATCHDOG=1` then success; with small interval (e.g., 20ms) assert success within retry delay (< next tick) and retries bounded ≤3; `sent=false,nil` no retry; `Stopping` cancels quickly while retrying.
5. `cmd/voicegod/integration_recovery_test.go`: update `TestIntegration_RecoveryTerminalWatchdog` expectation: after terminal DEAD, `h.supervisor.Healthy()` false (diagnostic) but `daemonHealthy(srvHealthy, h.supervisor)()` **true** (keepalive kept while daemon alive/serving); assert `Alive()` true; terminal via hard `crash_marker` still works.
6. `internal/metrics` tests: add counter/snapshot/prometheus assertions for the three new metrics; update golden reporter/prometheus tests if any list all series.
7. Existing tests/config default updates: `config_test` expectations for `HealthPingTimeout` 2 s; tests that assumed 1 s health failure timing; `TestHealthCheckContextTimeout` remains valid (deadline error); check all tests setting `HealthInterval` only (e.g., integration harnesses 20ms) — watcher stop wait now 2 s; if a test hangs on shutdown due to fake health server blocking, set `HealthPingTimeout` explicitly in harness or ensure cancellation returns promptly. Keep total gate fast.
8. Run gates per `/gate`: `make build`, `make test`, `make race` (plugin/dispatch/server/daemon/engine), `make vet`, `make fmt-check`, real-backend compiles (`make gate`). For daemon integration tests use `/live-test`/`TEST_TMP_ROOT=/www/voicego/tmp`; never production service/socket/audio. No live systemd watchdog restart test required (predicate unit tests + isolated test daemon); optionally validate isolated daemon under CPU hog/SIGSTOP if needed.

### 5.1 Backward compatibility & expected test changes

- Existing TOML configs load unchanged; `recovery_cooldown`/`recovery_max_attempts` semantics for hard crashes unchanged.
- `Supervisor.Healthy()` matrix tests unchanged; `daemonHealthy` tests updated for new predicate.
- `TestHealthFailureDetectedAsCrash` (SIGSTOP) changes from `CRASHED->RESTARTING` hard path to timeout-class quarantine path (metrics updated); this is intentional contract change.
- Integration recovery tests that simulate terminal DEAD via `crash_marker` still reach terminal (hard crash); only their watchdog predicate expectation changes.
- Pinned tests may refer to old default `1s` or exact `withDefaults`; adjust to new defaults.

## 6. Open questions / risks for orchestrator

1. **Watchdog gate trade-off:** ADR-0022 recommends server-only liveness (`srv.Healthy() && sup.Alive()`), removing ADR-0014's terminal-all-DEAD escalation. If the owner wants systemd escalation for permanent all-engine failure, alternative is to keep a terminal gate only for engines that are terminal due to *hard* budget exhaustion while timeout quarantine never terminal — but under load that path is eliminated by design, and an all-broken-plugin config would still restart-loop systemd. Recommendation: decouple; decide before implementation if escalation is desired.
2. **Dispatch wedge under load is out of scope but adjacent:** inter-chunk wedge detection (3 s, `internal/dispatch`) can fire during host starvation and calls `RestartOnWedgeClient` → hard crash budget. The incident had 0 wedge triggers, but a follow-up should apply similar scheduling-delay discrimination to dispatch deadlines or measure frequency. Do not fold into this patch unless requested.
3. **Defaults tuning:** 3 failures + 8 s grace + 250 ms starvation threshold + 2 s ping timeout are derived from the 2026-12-30 timeline (1 s timeouts across minutes); no live-load measurement of the new defaults exists yet. Validate in isolated daemon under controlled CPU pressure before release; config knobs exist in `enginehost.Config` only (no TOML), so tuning requires a release unless a follow-up exposes `[engines].health_*` keys.
4. **sdnotify retry semantics:** retry delay clamped at 1 ms min for tests; confirm `runWatchdog` cancellation latency remains bounded when systemd socket is absent/broken (`sent=false` no retry).
5. **No implementation performed:** this report is a design contract; go-engineer must run `/gate` and `/live-test` for daemon/integration tests and return a `<300`-word brief.
