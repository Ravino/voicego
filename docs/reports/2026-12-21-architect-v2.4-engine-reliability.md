# Architect brief — v2.4.0 "Engine reliability and contract" (recovery, capability enforcement, SDK/SSIP fixes)

- **Date:** 2026-12-21
- **Role:** architect (design and task split; no code implemented here)
- **Companion ADR:** [`docs/adr/0014-engine-reliability-and-contract-v2.4.md`](../adr/0014-engine-reliability-and-contract-v2.4.md)
- **Baseline:** production v2.3.3 (`c2d0f91`), engine contract MAJOR 1 MINOR 2, SDK `1.2.0`.
- **Recommendation:** ship all three workstreams together as **v2.4.0**; contract MINOR **3**, SDK **1.3.0**; defer concurrent synthesis for `reentrant_synthesis=true` explicitly (logged + documented, not silently ignored).

## 0. Scope and evidence map

Three workstreams from the owner/ROADMAP/audit:

| ID | Problem | Primary evidence |
|---|---|---|
| A | DEAD is terminal; a transient engine failure requires restarting `voicegod` and loses every session | `docs/adr/0003-plugin-process-lifecycle.md` §2.4, §4; `docs/SPEC_V2.md` §6 lines 1171–1218; `internal/plugin/plugin.go:977-1029` (`handleCrash`), `:1061-1102` (`teardownOnExit`); `internal/plugin/supervisor.go:527-559` (`Healthy`) |
| B | Advertised engine capabilities are ignored by the host (audit P1-2) | `docs/ROADMAP.md:319-331`; `docs/reports/2026-12-20-reviewer-post-release-audit.md`; `pkg/api/engine/v1/engine.proto:105-125`; `docs/ENGINE_CONTRACT.md:340-357`; `internal/dispatch/triple.go:620-667, 932-960, 1627-1633`; `internal/server/enginedir.go:111-123`; `internal/server/session.go:1866-1873` |
| C | Residual SDK/SSIP/config footguns (audit P2-6/P2-7) | `docs/ROADMAP.md:325-340`; `pkg/sdk/engine/cgo_executor.go:81-177`; `internal/server/session.go:1698-1699, 1739-1776`; `docs/WIRE_DIVERGENCES.md:400-460` |

Hard invariants checked against this design:

- `voicegod` links no TTS library; engine plugins stay isolated subprocesses over gRPC (`pkg/api/engine/v1`, go-plugin protocol MAJOR 1).
- SSIP wire behavior is additive: no new SSIP reply codes, no new session verbs, no new public `enginehost.State` values. Existing libspeechd clients (Orca, `spd-say`) keep working.
- Plugin contract compatibility is additive-only within MAJOR 1 (ADR-0007): MINOR 3 adds one `EngineInfo` field; old plugins still handshake, old hosts ignore the new field.
- Production safety: all tests use the isolated test harness/test daemon directory; no test touches the user's live daemon or audio stack.

---

# 1. Workstream A — Recoverable DEAD (quarantine, bounded recovery, truthful liveness)

## 1.1 Model: keep public `StateDead`, add an internal recovery sub-phase

`internal/plugin/state.go:24-30` keeps `StateDead` as the only public dead state. Inside `enginePlugin` (manager-owned; published fields under `p.mu`):

```go
type recoveryPhase uint8

const (
    recoveryNone        recoveryPhase = iota // NOT dead (or pre-v2.4-style disabled terminal uses recoveryTerminal)
    recoveryQuarantined                      // DEAD: cooldown timer armed, no child process
    recoveryProbing                          // DEAD: recovery spawn/handshake in flight inline in manager
    recoveryTerminal                         // DEAD: no further automatic attempts
)

// manager-owned:
recoveryPhase    recoveryPhase
recoveryAttempts int          // probes started since last stable window (NOT reset on probe success)
recoveryTimer    *time.Timer  // armed only in recoveryQuarantined
deadSince        time.Time    // for dead_for_ms logging

// published under p.mu (read by Supervisor.Healthy / metrics):
deadRecoverable  bool         // true iff phase == quarantined || probing
```

Rationale: existing consumers (`Supervisor.State`, metrics `voicegod_engine_state`, SSIP catalog, tests) keep seeing `DEAD`; `EnsureReady` can fast-fail; the dead gauge stays truthful. `Healthy()` gains a precise recoverability bit without inventing a fake "alive" state.

### Public state vs recovery sub-phase transition table

| Current public state / sub-phase | Event | Next public state / sub-phase | Side effects |
|---|---|---|---|
| `REGISTERED` (lazy) | `EnsureReady` / `KickSpawn` | `DISCOVERED → HANDSHAKING → READY` or `EXCLUDED` | Initial spawn. Failure → `EXCLUDED` forever (never recoverable, even with recovery enabled). |
| `READY`/`BUSY`/`HANDSHAKING`/`RESTARTING`/`DISCOVERED` | crash/wedge/health/manager panic | `CRASHED` then existing crash path (`RESTARTING`, 1/2/4/8/16 s, 5 attempts) | Existing v2.3 path unchanged. |
| crash budget exhausted (`attempts >= len(Backoff)`) | recovery disabled (`cooldown=0s`) | `DEAD` + `recoveryTerminal`, `deadRecoverable=false` | v2.3 behavior exactly: log ERROR `engine dead` (`terminal=true`, `reason=disabled`), gauge dead=1, recoverable-pending=0. |
| crash budget exhausted | recovery enabled, `recoveryAttempts < max` (or max=-1) | `DEAD` + `recoveryQuarantined`, `deadRecoverable=true` | kill/clear child; arm `recoveryTimer` with `delay(base,max,recoveryAttempts)`; metric cooldown; log ERROR `engine dead` with `recovery_in_ms`, `recovery_attempt`, `recovery_max_attempts`, `terminal=false`. Wake any parked `EnsureReady` waiters with `ErrEngineDead`. |
| crash budget exhausted | recovery enabled, `recoveryAttempts >= max` (cannot happen on first DEAD entry unless a prior probe succeeded then crashed before stable) | `DEAD` + `recoveryTerminal` | terminal log `reason=max_recovery_attempts`. |
| `DEAD` + `recoveryQuarantined` | `recoveryTimer` fires | `DEAD` + `recoveryProbing` | increment `recoveryAttempts`; metric attempt; INFO `engine recovery attempt`; run probe (public state stays `DEAD`). |
| `DEAD` + `recoveryProbing` | probe success (`dispenseAndCatalog` OK) | `READY` | start health watcher (fresh generation), start `stableTimer`, keep `attempts` and `recoveryAttempts` until stable; clear `deadRecoverable`; gauge dead=0, pending=0; metric recoveries; log INFO `engine recovered` (`dead_for_ms`) + normal state transition `DEAD→READY`. |
| `DEAD` + `recoveryProbing` | probe failure, `recoveryAttempts < max` (or max=-1) | `DEAD` + `recoveryQuarantined` | kill/clear client; metric recovery failure; WARN `engine recovery attempt failed; re-quarantining`; arm next timer `delay(base,max,recoveryAttempts)`; `deadRecoverable=true` (stays). |
| `DEAD` + `recoveryProbing` | probe failure, `recoveryAttempts >= max` | `DEAD` + `recoveryTerminal` | kill/clear client; metric failure; ERROR `engine dead` `terminal=true` `reason=max_recovery_attempts`; `deadRecoverable=false`, pending=0. |
| any `DEAD` + recoverable | supervisor shutdown (`ctx.Done`) | manager exits, teardown | stop recovery timer; if probing, cancel bounded probe/kill fenced child; state `DEAD` lastErr `shutdown`; dead gauge **0**, pending **0**; managerWG done. |
| `DEAD` + `recoveryTerminal` | shutdown / requests / KickSpawn / RestartOnWedge | unchanged | Only shutdown clears metrics and exits; terminal stays DEAD until process exit. |
| `EXCLUDED` | anything except shutdown | unchanged | Never retried by recovery; KickSpawn/EnsureReady return `ErrEngineExcluded`. Shutdown clears dead gauge (already 0). |

## 1.2 Configuration (`[engines]` global; strict schema)

Global keys in the existing `[engines]` table (must appear before `[[engines.engine]]` blocks in TOML). They apply to every managed engine; per-engine overrides are deliberately deferred (additive later if needed).

| TOML key | Type | Default | Validation | Meaning |
|---|---|---|---|---|
| `recovery_cooldown` | duration string | `"10s"` | `0s .. 24h`; parsed with existing `md.IsDefined` + `time.ParseDuration` pattern | Base delay after entering DEAD and after a failed probe. `"0s"` disables automatic recovery (v2.3 terminal DEAD). |
| `recovery_cooldown_max` | duration string | `"5m"` | `1s .. 24h`; when `recovery_cooldown > 0`, must be `>= recovery_cooldown` | Exponential cap: cooldown for probe `n` (0-based) = `min(base * 2^n, max)`. |
| `recovery_max_attempts` | integer | `5` | `-1` (unlimited) or `1..1000`; `0` rejected | Maximum recovery probes per unstable episode (no stable READY window). `-1` opts into never-terminal; rate still bounded by `recovery_cooldown_max`. |

Config types (`internal/config/types.go` EnginesSection, currently lines 183–211) add:

```go
RecoveryCooldown       time.Duration
RecoveryCooldownSet    bool
RecoveryCooldownMax    time.Duration
RecoveryCooldownMaxSet bool
RecoveryMaxAttempts    int
RecoveryMaxAttemptsSet bool
```

Constants in `internal/config`: `DefaultRecoveryCooldown = 10*time.Second`, `DefaultRecoveryCooldownMax = 5*time.Minute`, `DefaultRecoveryMaxAttempts = 5`, `MaxRecoveryCooldown = 24*time.Hour`, `MaxRecoveryMaxAttempts = 1000`. Load uses `md.IsDefined` so explicit `"0s"` and explicit `-1`/invalid `0` are distinguishable; validation adds paths `engines.recovery_cooldown`, `engines.recovery_cooldown_max`, `engines.recovery_max_attempts` to `validateEnginesV2` (`internal/config/validate.go:398-474`). Error message style follows existing duration/int validators. When `recovery_cooldown = "0s"`, the other two keys are still range-validated but ignored.

`enginehost.Config` (`internal/plugin/config.go:29-108`) adds:

```go
DisableRecovery       bool          // true => v2.3 terminal DEAD (cooldown 0s); existing tests may set this
RecoveryCooldown      time.Duration // 0 => default 10s (when !DisableRecovery)
RecoveryCooldownMax   time.Duration // 0 => default 5m
RecoveryMaxAttempts   int           // 0 => default 5; -1 => unlimited
```

`withDefaults` preserves `DisableRecovery`; when enabled, defaults 10 s / 5 min / 5 and defensively clamps `Max < Cooldown` to `Cooldown` (daemon config already validates). Zero-value `Config` in existing tests therefore becomes recoverable-by-default with a 10 s cooldown; old terminal-DEAD tests should set `DisableRecovery: true` in their harness (or use short recovery windows where they exercise recovery). This keeps production default-on without silently leaving tests in long timers.

`cmd/voicegod/main.go:573-578` maps the loaded `EnginesSection` into `enginehost.Config`:

- `DisableRecovery = RecoveryCooldownSet && RecoveryCooldown == 0`
- `RecoveryCooldown` = explicit value if set, else 0 (enginehost default)
- `RecoveryCooldownMax` = explicit if set, else 0
- `RecoveryMaxAttempts` = explicit if set, else 0 (enginehost default 5)

Default 10 s base + 5 attempts gives probe deadlines at ~10, 30, 70, 150, 310 s after DEAD (base schedule 10/20/40/80/160 s; cap 5 min applies with larger max or base). A first transient crash can therefore recover inside ~10–25 s of reaching DEAD while remaining bounded; the previous 1/2/4/8 s crash-restart schedule and the DEAD gate are unchanged.

## 1.3 Probe procedure (manager inline; no extra goroutine)

When `recoveryTimer.C` fires, the manager runs `probeRecovery(ctx)` inline and keeps the published public state `DEAD`/`recoveryProbing`:

1. Increment `recoveryAttempts`; metrics `EngineRecoveryAttempt(name)`; INFO log.
2. Build a fresh go-plugin client with the same `clientConfigFor`, pinned launcher, runtime dir, sanitized env, and `spawnFence` used by `spawn`/`respawn` (`internal/plugin/plugin.go:535-568, 1036-1058`). No warmup synthesis (warmup is boot-only).
3. Run `dispenseAndCatalog(hctx, gpClient)` (`internal/plugin/plugin.go:571-660`) with `HandshakeTimeout` and shutdown-cancellable context: go-plugin start, `GetInfo`, `negotiateVersion`, `ListLanguages`, `ListVoices`, `Validate`; publish new catalog/client only on full success (existing behavior). The previous last-known catalog stays available to SSIP/catalog readers while probing (and is replaced only by a successful probe).
4. On failure (or panic recovered in probe): bounded kill via `killClientBounded`/fence, clear `gpClient/gpFence/client`, no EXCLUDED transition. If `ctx.Err() != nil` (shutdown), return immediately without scheduling; otherwise increment failure metric, check attempt budget, either arm next cooldown or go `recoveryTerminal`.
5. On success: assign `gpClient/gpFence`, start a fresh health watcher generation (`startHealthWatcher` allocates a new `healthCrash` channel), drain any stale `crashCh` event queued for the prior generation, start `stableTimer`, clear `deadRecoverable`, publish `StateReady` via `setState` (wakes new waiters, clears dead gauge), metric `EngineRecoveryOK`, INFO `engine recovered`. Do **not** reset `attempts` or `recoveryAttempts` here (see §1.4).
6. Cleanup invariant: on return to the manager loop, either `READY` (live child + watcher + stable timer), or `DEAD` recoverable with exactly one armed timer, or `DEAD` terminal, or shutdown. No recoverable state may exist without an armed timer or an active inline probe.

`crashCh`/`healthCrash` events while public state is `DEAD` are stale (from the killed generation) and ignored/drained. `RestartOnWedge` must also short-circuit when published state is `DEAD`/`EXCLUDED` (return nil, log debug) so a late wedge signal cannot queue a crash that fires against the freshly recovered generation.

## 1.4 Stability, crash budget and anti-thrash semantics

- **Crash budget (`attempts`) unchanged:** 1, 2, 4, 8, 16 s pending backoff, 5 attempts, `StableResetAfter` 60 s (`internal/plugin/plugin.go:977-1029, 360-403`). A crash-looping engine still reaches DEAD within seconds instead of hot-looping.
- **Recovery budget (`recoveryAttempts`)** counts probes started since the last stable window. It is **not** cleared when a probe succeeds; therefore an engine that reaches READY and crashes again inside `StableResetAfter` immediately returns to DEAD (because `attempts == len(Backoff)` is still exhausted) and consumes the next recovery probe with the next cooldown. When the probe budget is exhausted → `recoveryTerminal`.
- **Stable reset:** the existing stable timer (armed on respawn and now also on recovery READY) resets **both** `attempts = 0` and `recoveryAttempts = 0` after `StableResetAfter` READY, logs once, and gives the next crash episode a fresh crash budget and recovery budget. Initial successful boot already has `attempts = 0`; no stable timer needed.
- **Invariants:**
  1. Initial spawn failure (never READY) → EXCLUDED forever, never probe/retry.
  2. Only post-READY failures enter DEAD recovery.
  3. No recovery attempt is triggered by client requests (`EnsureReady`/`KickSpawn`/`RestartOnWedge`); only the manager timer and probe own transitions. Request storms cannot cause process storms.
  4. Cooldown schedule is `min(base * 2^recoveryAttempts, max)`, computed without overflow (stop when reaching max; unlimited attempts keep the capped delay).
  5. Terminal DEAD (disabled, budget exhausted, or manager panic terminal) makes zero further spawn attempts for the process lifetime; systemd/operator restart is the escalation path.
  6. No engine can exceed one live child process at a time; probe uses the existing spawn fence and `onProcessStarted` shutdown/abandon checks so a handshake timeout or shutdown cannot orphan a late-starting child.

### Failure modes and backpressure

- During quarantine/probing, `EnsureReady` fails fast with `ErrEngineDead` (wrapped cause). No caller parks waiting for the probe; no queue slots or engine gates are held. Sessions remain connected and keep working for other engines; queued requests targeting the dead engine fail with the existing 503/703 wire behavior instead of stalling up to recovery time.
- Existing parked waiters at crash time are woken by `setState(StateDead)` exactly as today. `KickSpawn` during DEAD is a no-op (does not enqueue). `Supervisor.KickSpawn` may return nil immediately for DEAD/EXCLUDED.
- Supervisor `EnsureReady` fast path: read published state under `p.mu` before sending on `spawnReq`; if `DEAD` return `ErrEngineDead` immediately, if `EXCLUDED` return `ErrEngineExcluded`; otherwise keep the existing coalescing path. This avoids a queue wait behind a long cooldown or inline probe.
- `Catalog(name)` keeps returning the last-known catalog while DEAD (as today); `isKnownEngineName` still lists DEAD engines; catalog readers see the new catalog only when a probe succeeds.
- Manager panics: panic in normal steps keeps `maxManagerPanics=3` → terminal DEAD. A recovered panic while in a recovery sub-phase is treated as a failed step: if probing, count as probe failure and schedule/terminal; if scheduling/timer, arm next or terminal so the "recoverable ⇒ timer/probe exists" invariant holds; after 3 consecutive manager panics always terminal DEAD. Never leave `deadRecoverable=true` without a timer.
- Shutdown: `ctx.Done` in the manager select stops the recovery timer and returns through `teardownOnExit`; an inline probe observes `ctx` through `dispenseAndCatalog` and teardown kills the fenced child bounded by `KillTimeout`/shutdown deadline. Teardown must clear the dead gauge even when there is no live `gpClient` (including an engine that was already DEAD): fix `teardownOnExit` (`internal/plugin/plugin.go:1061-1102`) to include `StateDead` in the no-client branch and issue `EngineDead(name, false)` + `EngineRecoveryPending(name, false)`/`Pending` clear, plus stop/clear the recovery timer. Existing gpClient branch already forces `EngineDead(false)` after `setState(StateDead)`; keep that and clear pending too.
- Clear `gpClient`/`gpFence`/`client` in `handleCrash`/`markDead` once the bounded kill has been initiated so a DEAD engine never owns a stale client pointer; teardown then takes the no-client branch consistently. Abandoned kill goroutines are already counted/bounded.

## 1.5 Truthful liveness / systemd watchdog

`Supervisor.Healthy()` (`internal/plugin/supervisor.go:527-559`) changes to an explicit truth table; `daemonHealthy(srv, sup)` (`cmd/voicegod/notify.go:138-154`) is unchanged.

| Engine condition | `Healthy()` |
|---|---|
| `READY`, `BUSY`, `HANDSHAKING`, `RESTARTING`, `DISCOVERED` | true (unchanged) |
| `REGISTERED` with `load=lazy` | true (unchanged) |
| `DEAD` + `recoveryQuarantined` or `recoveryProbing` (`deadRecoverable=true`) | **true** |
| `DEAD` + `recoveryTerminal` (disabled, max attempts exhausted, panic terminal) | **false** |
| `EXCLUDED` | false |
| supervisor closed / zero engines | false |

`Supervisor.Healthy()` is true iff any managed engine row is true. Consequences:

- All engines recoverable-DEAD (or mixed terminal + recoverable): the daemon withholds immediate systemd restart because a bounded self-recovery path is armed; sessions/other engines survive. This avoids the v2.3 behavior where a single crash-loop caused a full daemon restart.
- All engines terminal-DEAD or EXCLUDED: watchdog keepalive is withheld; systemd's `WatchdogSec=30s` eventually restarts the unit, resetting the process and budgets. This is the documented escalation after recovery give-up; the daemon never exits by itself. With `recovery_max_attempts = -1`, recovery is opted into indefinitely and `Healthy()` stays true while quarantined (never systemd-escalated automatically).
- `StartLimitIntervalSec=120` / `StartLimitBurst=10` in `contrib/systemd/voicegod.service` is not at risk: reachable terminal DEAD takes at least the crash backoff plus configured cooldowns (default ~310 s across 5 probes), far above the 120 s window; even recovery-disabled DEAD needs crash backoff + watchdog interval.
- Update ADR-0004 §2.2 wording via ADR-0014: "non-terminal state" is clarified as "non-terminal or recoverable-DEAD (quarantine/probe pending)"; terminal DEAD/EXCLUDED still count unhealthy.

## 1.6 Metrics and logs

Metrics (`internal/metrics/metrics.go`, `prometheus.go`, `reporter.go`) add:

| Prometheus metric | Type | Meaning |
|---|---|---|
| `voicegod_engine_recovery_attempts_total{engine}` | counter | Recovery probes started (attempt begins, public state stays DEAD). |
| `voicegod_engine_recovery_failures_total{engine}` | counter | Recovery probes that failed handshake/validate/start (not shutdown-aborted). |
| `voicegod_engine_recoveries_total{engine}` | counter | Recovery probes that reached READY. |
| `voicegod_engine_recovery_pending{engine}` | gauge | 1 while `deadRecoverable` (quarantined or probing), else 0. |
| `voicegod_engine_recovery_cooldown_seconds` | histogram | Cooldown duration armed before each recovery attempt; buckets `1,5,15,30,60,120,300,600,1800,3600` seconds (+Inf). |

Existing metrics semantics kept: `voicegod_engine_dead{engine}` = 1 whenever public state is DEAD (quarantined, probing, terminal); 0 on READY and forced 0 on shutdown. `voicegod_engine_state{state="dead"}` is 1 during quarantine/probe since the public state is DEAD. `voicegod_engine_crashes_total` counts runtime crashes/restart attempts as before; recovery probes/failures use their own counters (no double counting of `restarts_total`/`restart_attempts_total`; recovery successes use `recoveries_total` only). Snapshot fields (`EngineRecoveryAttempts`, `EngineRecoveryFailures`, `EngineRecoveries`, `EngineRecoveryPending`, `EngineRecoveryCooldown`) and reporter attributes (`engine_recovery_attempts`, `engine_recovery_failures`, `engine_recoveries`, `engine_recovery_pending`) are added; Prometheus help text for `voicegod_engine_dead` should say DEAD (recoverable or terminal) and point to `recovery_pending`.

Logs (structured slog, bounded fields; no speech text):

- Entering recoverable DEAD: ERROR `engine dead` with `attempts`, `max_attempts`, `last_err`, `recoverable=true`, `recovery_in_ms`, `recovery_attempt` (next probe number), `recovery_max_attempts` (`-1` unlimited).
- Cooldown armed after probe failure: WARN `engine recovery attempt failed; re-quarantining` with `attempt`, `max_attempts`, `backoff_ms`, `err`.
- Probe start: INFO `engine recovery attempt` with `attempt`, `max_attempts`.
- Probe success: INFO `engine recovered` with `dead_for_ms`, `attempt`; plus existing `state transition DEAD→READY`.
- Terminal: ERROR `engine dead` with `terminal=true`, `reason=disabled|max_recovery_attempts|manager_panic`, `attempts`, `recovery_attempts`.
- Stable reset: existing INFO includes `recovery_attempt` reset when nonzero.

## 1.7 Tests for A

- `internal/config`: parse defaults/overrides; explicit `0s`/`-1`/invalid; boundary validation (24h, max<cooldown, attempts 0, 1001); existing config tests unaffected.
- `internal/plugin` (new `recovery_test.go`, plus updates):
  - crash → DEAD quarantined → remove crash marker → probe → READY; assert public state stays DEAD until READY, dead gauge 0 after, recovery counters 1/0/1, pending gauge 0.
  - `EnsureReady` fast-fail while quarantined/probing (cooldown set long, assert returns `ErrEngineDead` promptly without waiting); parked waiters woken; `KickSpawn`/`RestartOnWedge` during quarantine do not shorten cooldown and do not queue a stale crash.
  - cooldown progression + cap with short base/max (e.g. 5 ms base, 12 ms max, max attempts 4): observe delays 5,10,12,12 ms tolerantly; terminal after 4 failures; no further probes; `Healthy()` false.
  - `recovery_max_attempts=-1`: probes continue at capped delay; shutdown stops cleanly.
  - probe success then crash before `StableResetAfter`: returns to DEAD, consumes next recovery attempt, cooldown exponent advances; after stable window, budgets reset and a later crash gets normal crash backoff + fresh recovery budget.
  - initial spawn failure stays EXCLUDED, never probed, `Healthy()` false (when only engine).
  - probe failure child cleanup (no surviving process group, `gpClient` nil), no EXCLUDED transition.
  - shutdown during quarantine and during a slow probe (`startCmd` hook blocked): manager exits bounded, late child fenced/killed, recovery timer stopped, dead gauge and pending gauge cleared (including already-DEAD with no client).
  - manager panic in probe/step: contained; either next scheduled attempt or terminal; never recoverable with no timer.
  - `Healthy` matrix: recoverable DEAD true, terminal DEAD false, excluded false, lazy REGISTERED true, closed false, mixed engines any-true.
  - metrics/logs assertions via capsule slog handler + metrics snapshot; race test.
  - existing DEAD/lifecycle/supervision tests set `DisableRecovery: true` where they pin v2.3 terminal behavior; update `Healthy` expectations to terminal semantics; add a default-config test proving recovery enabled by default values.
- `internal/metrics`: new snapshot fields, sorted per-engine maps, Prometheus text exposition lines/help, histogram buckets, reporter attrs, race.
- `cmd/voicegod` integration: CR1–CR6 (`integration_crash_test.go`) keep terminal-DEAD assertions by configuring `recovery_cooldown = "0s"` (and CR6 voicegod restart un-deads). New isolated integration test with stub `crash_marker`: trigger DEAD, assert SSIP SPEAK while quarantined gets 225 + fast 503/703 (session stays connected), remove marker, wait for recovery, assert subsequent SPEAK succeeds and audio/events flow; scrape `/metrics` for recovery counters; assert `Healthy()` true during quarantine and false once terminal (with max attempts). Run via `/live-test` if it starts a test daemon; unit/in-process harness otherwise. Optional live smoke: isolated daemon with stub and null sink, never production.

---

# 2. Workstream B — Engine capabilities are normative for host behavior

## 2.1 Capability resolution point

After `EnsureReady` succeeds in `processSegment` (`internal/dispatch/triple.go:909`), snapshot capabilities once for the segment from `w.d.router.Catalog(req.Engine).Info.GetCaps()`. If the catalog/Info/Caps is nil (unknown/legacy raw plugin), treat all boolean bits as **false** (conservative) and WARN once per engine (`"engine advertises no capabilities; using conservative defaults"`). Pass the snapshot through `processSegment`/`streamChunks`/cancel paths so all decisions for the segment use one generation's caps. A respawn fetches fresh caps at handshake; the next segment's snapshot reflects them. No gRPC calls are added on the hot path.

Add `internal/dispatch/caps.go` (new file):

```go
type engineCaps struct {
    Cancel, IndexMarks, SSML, Progress, Spelling, Reentrant, VoiceType bool
    Known bool
}
func (d *Dispatcher) capsFor(engine string) engineCaps // nil-safe, reads router.Catalog
func (d *Dispatcher) warnCapabilityOnce(engine, feature string) // separate latch from minor-gating warnings
func (d *Dispatcher) noteReentrantOnce(engine string) // INFO latch
```

The existing `warnDroppedFeature` latch (minor-gating) stays distinct so keys/messages don't collide.

## 2.2 Behavior matrix (contract 1.3)

| Capability | Value | Host behavior (v2.4) | Non-silent signal / tests |
|---|---|---|---|
| `supports_cancel` | `false` | **Never call** `SynthClient.Cancel` RPC on any path (synth error, stream cancel, failure, pre-write pause, wedge). Rely solely on stream context cancellation (the guaranteed stop per SPEC §2.3) and gate release. | No per-request log; document contract change. Tests assert Cancel RPC count 0 across all cancel paths and next SPEAK proceeds. |
| | `true` | Unchanged: fire-and-forget Cancel RPC with 500 ms timeout (`cancelPluginUtterance`, `internal/dispatch/triple.go:1132-1189`) on all existing cancel/failure/pause paths, before releasing gate. | Existing Cancel tests keep passing. |
| `supports_ssml` | `false` | Before Synthesize, if `synthReq.Ssml` is true: strip markup host-side with `pkg/api/ssml.Strip(synthReq.Text)`, set `synthReq.Ssml=false`. Each segmented piece is stripped. Empty stripped text is forwarded as empty plain text (no 227, no special reply). | WARN once per `(engine,"ssml")` on first SSML-enabled request; text is not logged. `CHAR/KEY/SOUND_ICON` already plain. |
| | `true` | Unchanged: text and `Ssml` forwarded verbatim. | Existing SSML tests set caps true in fakes. |
| `supports_index_marks` | `false` | Drop `Mark` events: never emit `onIndexMark`/700 even if plugin sends them. | WARN once per engine if an unadvertised mark is actually received. |
| | `true` | Unchanged: 700 after PCM handed to sink (existing ordering). | Existing mark tests. |
| `supports_progress` | `false` | Drop Progress events; no callback. | WARN once per engine if an unadvertised progress chunk is received. |
| | `true` | No SSIP progress reply exists; progress remains host-side only (existing); debug log at debug if desired, no WARN. | Test event emitted no wire reply, no warning. |
| `supports_spelling` | `false` | Before Synthesize set `synthReq.Spelling=false`; `SET SPELLING` session state remains accepted (219) and `GET SPELLING` reflects the session; only the per-request flag is cleared. | WARN once per `(engine,"spelling")` when client requested spelling. |
| | `true` | Forward `Spelling` unchanged (minor-1 wire compatibility remains; minor-2 params still gated by minor as today). | Existing params-wave tests set caps true. |
| `reentrant_synthesis` | `true` | Host still serialises Synthesize per engine through `engineGate` (one in-flight per engine triple gate). Explicitly **deferred** concurrency; not silently ignored. | INFO once per engine: `"engine advertises reentrant synthesis; host serialises Synthesize per engine (concurrency pool deferred)"`; test logs once + max concurrent Synthesize == 1. |
| | `false` | Unchanged serialization. | Existing gate tests. |
| `supports_voice_type` | true/false | Session-side (see §2.4): delegate only when cached catalog has ProtocolMinor ≥ 2 and bit true; otherwise host language/default voice fallback. | Server tests + lazy first/second SPEAK test. |
| `supports_punctuation`, `supports_cap_let_recogn`, `supports_pitch_range` | any | **Remain explicitly advisory** in contract 1.3: host forwards the fields (subject to minor ≥ 2 / wire compatibility), engine ignores unsupported values and logs once (existing behavior). Documented in PLUGIN_CONTRACT/ENGINE_CONTRACT, not silently ignored. | Existing params-wave tests. |

`sharing_mode` remains advisory/future; host single in-flight per engine is compatible with both values.

## 2.3 `pkg/api/ssml` — public host-side SSML stripping

New public package `pkg/api/ssml` (stdlib only; passes public import boundary test) with:

```go
// Strip removes SSML/XML markup and control bytes from text, decoding the
// standard XML entities. Total: never fails; returns text unchanged when no
// transformation is needed.
func Strip(text string) string
```

Semantics are byte-for-byte the algorithm of `cmd/voicego-engine-piper/sanitize.go` (`sanitizeForPiper`, lines 1–237):

- Tags: `<` followed by `/`, `!`, `?`, or an ASCII letter, terminated by the next `>` are removed wholesale (open/close/self-closing/comments/CDATA/DOCTYPE/processing instructions). Unterminated `<...` and bare `<` (e.g. `a<b`, `<3`) are preserved.
- Entities: `&amp; &lt; &gt; &quot; &apos; &nbsp;` decode to `& < > " ' space`; decimal `&#NN;` and hex `&#xHH;`/`&#XHH;` decode to the rune; out-of-range/invalid numeric references and unknown named entities within a `&...;` body of at most 16 bytes from `&` are dropped; bare `&` is preserved. Exact parity with the piper scan limits.
- ASCII C0 controls except `\t \n \r`, and DEL `0x7F`, are dropped; Unicode text/punctuation/whitespace runs are untouched; non-ASCII bytes are preserved.
- Fast path: returns the same string without allocating when no `<`, `&`, or stripped control byte is present. May return empty.
- Piper keeps its sanitizer as belt-and-braces (no code dependency; no file change in piper). Document that `pkg/api/ssml.Strip` is the host reference; a parity fixture table is included in `ssml_test.go`.

## 2.4 First-SPEAK `supports_voice_type` on an uncached lazy engine

`EngineCatalogSnapshot.supportsVoiceType()` (`internal/server/enginedir.go:111-123`) becomes:

```go
func (c EngineCatalogSnapshot) supportsVoiceType() bool {
    return c.ProtocolMinor >= 2 && c.GetCaps().GetSupportsVoiceType()
}
```

Remove the `ProtocolMinor==0 && Caps==nil → true` historical fallback. In `enqueueSpeakOpts` (`internal/server/session.go:1866-1873`), delegate only when the engine directory is present, `Catalog(engineName)` returns a snapshot, and `supportsVoiceType()` is true:

```go
if settings.VoiceType != "" && settings.Voice == "" && s.srv.engines != nil {
    if cat, ok := s.srv.engines.Catalog(engineName); ok && cat.supportsVoiceType() {
        voiceTypeDelegated = true
    }
}
```

Consequences:

- **First SPEAK to a never-spawned lazy engine** (catalog snapshot is the zero/empty lazy snapshot, ProtocolMinor 0, Caps nil): host does **not** delegate; it applies the normal language/default-voice tier (including `[defaults].voice` when configured), while still forwarding `VoiceType` to the plugin. Because plugin precedence is explicit voice > voice_type, the first SPEAK may use the host fallback voice. This is a documented one-request limitation (WIRE_DIVERGENCES/SSIP_VERBS) until the catalog is cached. `SET OUTPUT_MODULE` already calls `KickSpawn`, so clients that select the engine first usually have the catalog cached before the first SPEAK.
- **Second and later SPEAKs** after the lazy engine reaches READY and its catalog is cached: delegation follows the plugin's advertised `ProtocolMinor >= 2 && supports_voice_type` exactly; capable engines get empty Voice + VoiceType; incapable ones get host fallback.
- `GET CATALOG`/X-* behavior for lazy uncached stays empty; no synchronous spawn on catalog lookup is added.

## 2.5 Contract 1.3 / proto change

- `pkg/api/engine/v1/version.go`: `ProtocolMinor` 2 → **3**; changelog entry: v1.3 adds `EngineInfo.default_punctuation` (field 11) and makes capability-bit semantics normative for host behavior; `ProtocolVersion` stays 1.
- `pkg/api/engine/v1/engine.proto`: add to `EngineInfo`:
  ```proto
  // v1.3 (additive minor): plugin's configured default punctuation mode for
  // GET PUNCTUATION before an explicit SET PUNCTUATION. Canonical wire token
  // none|some|most|all; empty = unspecified/engine default (host reports none).
  string default_punctuation = 11;
  ```
  Update `Capabilities` comments: bits 1–5 and 11 are normative as specified in ADR-0014/ENGINE_CONTRACT §8b (with exact host behavior listed above); `supports_punctuation`/`cap_let_recogn`/`pitch_range` remain advisory; `reentrant_synthesis` is advisory until a future host engine-pool contract; Cancel RPC is only invoked when `supports_cancel=true` (stream-context cancellation is always the guaranteed stop).
  Regenerate with the local toolchain:
  ```sh
  export PATH="$PWD/.toolchain/gopath/bin:$PWD/.toolchain/bin:$PATH"
  go generate ./pkg/api/engine/...
  ```
  Commit regenerated `engine.pb.go`/`engine_grpc.pb.go` together with the proto.
- `pkg/sdk/engine/sdk.go`: `Version = "1.3.0"`; `Adapt` continues stamping `ProtocolMinor` (now 3) when zero and clones `EngineInfo`, so `DefaultPunctuation` is preserved. Update comments in `engine.go` (`Cancel` doc: host calls Cancel only when `supports_cancel=true`; engines advertising false must rely on context cancel and need not implement native cancel, but `Cancel` may still safely return `accepted=false`).
- `pkg/sdk/engine/enginetest/check.go`: update SDK/minor message to 1.3; if `info.GetDefaultPunctuation()` non-empty must be canonical (`none|some|most|all`); split Cancel check: RPC assertions (unknown/empty/completed/in-flight) run only when `caps.supports_cancel=true`; stream-context cancellation, bounded termination and subsequent-Synthesize checks run for all engines. `cmd/voicego-plugin` help/OK strings updated v1.2 → v1.3.
- Compatibility matrix: host 2.4 (minor 3) ↔ plugin 1.2 (minor 2): capability bits enforced, field 11 absent/ignored; host 2.4 ↔ plugin 1.3: full; host 2.3 (minor 2) ↔ plugin 1.3: old host ignores field 11, still always calls Cancel, forwards SSML etc.; plugin must tolerate both (existing SDK/engine rules). Plugins with nil Caps are conservatively treated as all-false and warned once.

## 2.6 Shipped engine/plugin reporting

- espeak-ng / espeak: report `DefaultPunctuation` from parsed config (`none|some|all`; config default `none`); capabilities unchanged (cancel/index/ssml/punctuation/caplet/spelling true, reentrant false; progress? currently false—leave truthful).
- rhvoice: report `DefaultPunctuation` for configured `none|some|all`; `"default"` native mode maps to empty (host GET returns `none`); capabilities unchanged.
- piper: `DefaultPunctuation` empty; capabilities all false except `supports_cancel=true` (per current code); host now honors them: piper gets stripped plain text, no spelling, Cancel still invoked (true). Piper sanitizer stays belt-and-braces.
- stub: add config `punctuation` (`none|some|most|all`, default `none`) → `DefaultPunctuation`; make capability bits configurable with existing defaults preserved (`supports_index_marks` default true, `supports_ssml` default false, `supports_progress` default true, `supports_cancel` default true, `reentrant_synthesis` default true; add `supports_spelling` default false and `supports_voice_type` default false; document defaults) so integration tests can flip them without code changes. Existing `protocol_major/minor` behavior preserved.
- examples (`examples/skeleton`, `examples/http_cloud`, external engine): keep advertising `SupportsCancel=false`/`ReentrantSynthesis=true` etc.; update docs/comments to show Cancel optional; no behavior change required. Their `default_punctuation` empty.

## 2.7 Why concurrent synthesis for `reentrant_synthesis=true` is deferred (explicit, not ignored)

The host currently serialises `Synthesize` per engine via `engineGate` (`internal/dispatch/dispatch.go:1028-1116`), which also underpins deterministic cancel-before-next, sink-lease ordering, and wedge-restart blast radius. `DESIGN_ENGINE_POOL.md` is an unapproved design (V1 in-plugin goroutines, V2 instance pool, V3 process pool); all shipped real engines advertise `reentrant_synthesis=false`. Implementing concurrency now would require: new host pool config and contract fields, permission for N concurrent streams per engine, rework of gate/cancel/ordering semantics, capability-flip drain handling across respawn, and a new concurrency test matrix; doing it without that design would violate the gate invariants. Decision: log INFO once per engine when true, state in contract 1.3 that true means "safe to call concurrently if host chooses to; v2.4 host chooses one at a time", and add a regression test that concurrency remains 1 for a true engine. Revisit in the engine-pool wave with measurable criteria: throughput and p99 first-chunk on espeak-ng/rhvoice, cancel latency under load, zero cross-utterance audio corruption, memory per in-flight stream, wedge isolation; if the owner wants this in v2.4 instead, the orchestrator should schedule a bake-off of V1/V2/V3 with those criteria (not run here).

## 2.8 Tests for B

- `pkg/api/ssml/ssml_test.go`: mirror every piper sanitizer case (tags, comments/CDATA/DOCTYPE/PI, self-closing marks, unterminated `<`, bare `<`/`&`, entities, numeric dec/hex, invalid/out-of-range, unknown named, 16-byte limit, C0/DEL stripping vs tab/newline/CR, UTF-8/Cyrillic preservation, empty, fast path, total behavior).
- `internal/dispatch` capability matrix with a configurable fake router/engine: Cancel false/true across every cancel path; SSML false/true (stripped text + Ssml=false, segmented, empty, plain, warn once, second request no warn); Spelling false/true; IndexMarks false/true (+ unadvertised warn once); Progress false/true (+ unadvertised warn once, no wire event); Reentrant true INFO once + max concurrency 1; nil Caps conservative all-false + warn; callback counts and utterance IDs; next SPEAK after cancel; race tests. Update `routerfakes_test.go` default caps to include the bits existing tests rely on (Cancel/IndexMarks/SSML/Spelling) and add explicit setters for per-test capability overrides; update `review_fixes_test.go` and `params_wave_test.go` fixtures accordingly.
- `internal/server`: update `enginedir_test`/`params_wave_test`/`fakes_test` for unknown → not delegated; add lazy first-SPEAK vs cached second-SPEAK test (catalog empty then ProtocolMinor 3 + SupportsVoiceType true); ensure `TestSession_ParamWaveForwarding` fixture advertises SupportsVoiceType or expects host fallback; no SSIP session wire change.
- Integration (cmd/voicegod): stub capability knobs flipped to assert host strip/spelling/marks; existing `TestIntegration_IndexMark700` still passes with stub `supports_index_marks=true`.
- `make gate` (includes race); piper existing tests unchanged.

---

# 3. Workstream C — Residual SDK/SSIP/config fixes

## 3.1 `CGoExecutor` (`pkg/sdk/engine/cgo_executor.go`)

Contract after v1.3 (all additive public surface):

| Operation | Behavior |
|---|---|
| `Start()` first call | Spawns pinned worker; returns nil. |
| `Start()` while already started | **Returns an error wrapping `ErrExecutorStopped`** (e.g. `fmt.Errorf("%w: already started", ErrExecutorStopped)`) as the existing docstring at lines 81–86 promises; no second worker; executor stays usable. `errors.Is(err, ErrExecutorStopped)` is true. |
| `Start()` after `Stop*` | `ErrExecutorStopped` (cannot restart). |
| `Submit`/`SubmitValue` | Unchanged API/semantics; if worker fn panics, the caller receives a non-nil error `fmt.Errorf("cgo executor: panic: %v", ...)` (bounded value), the worker survives and remains pinned to the same OS thread, subsequent submits run normally; panic during stop-drain also converts to an error on the item's result channel. |
| `StopContext(ctx) error` (new) | Idempotent stop + join bounded by `ctx`. Sets stopped/stopping once (no new Submit admitted), waits for worker drain/exit or ctx done. If ctx done before worker exits: returns `fmt.Errorf("%w: %w", ErrExecutorStopTimeout, ctx.Err())` (errors.Is both true), closes an `abandoned` signal once so queued/buffered items not yet started receive `ErrExecutorStopped` without running, and returns promptly. In-flight fn is not interrupted (Go cannot safely kill a thread); it may complete later, closing `done`; subsequent `StopContext`/`Stop` may then return nil. |
| `Stop() error` | Calls `StopContext` with configured timeout (default `DefaultExecutorStopTimeout = 2 * time.Second`); returns nil on normal drain, sentinel-wrapped timeout if hung. Existing normal-drain semantics preserved (buffered items run if not abandoned; parked submitters get `ErrExecutorStopped`). |
| Configurable timeout | `NewCGoExecutorWithStopTimeout(d time.Duration) *CGoExecutor` (`d <= 0` selects default); `NewCGoExecutor()` unchanged. |

New sentinel: `ErrExecutorStopTimeout = errors.New("cgo executor: stop timed out")`. Panic recovery helper wraps both the main loop and stop-drain loop; clear `resultCh` always receives exactly one result (success, fn error, panic error, or `ErrExecutorStopped` when abandoned). Document the residual-leak case: if a C call never returns, Go cannot kill the pinned goroutine; the plugin host's bounded Shutdown RPC/Kill is the process-level remedy; `Stop` no longer hangs the engine shutdown. Engine authors (`cmd/voicego-engine-espeak-ng/backend_real.go:275`) benefit automatically via `Stop()`; optional follow-up to pass Shutdown ctx via `StopContext` when `Shutdown(ctx)` is wired with a deadline.

Tests (`cgo_executor_test.go`):
- double Start returns error matching `errors.Is(ErrExecutorStopped)`, no extra goroutine, executor still works, Start after Stop fails;
- panic in `Submit`/`SubmitValue`/stop-drain returns error; same `syscall.Gettid()` before/after panic; subsequent submits OK; panic message bounded;
- hung fn + `StopContext` 50 ms returns `ErrExecutorStopTimeout` + context error promptly; blocked submitters and queued (not started) items unblock with `ErrExecutorStopped` and queued fns don't execute; unblocking fn later closes done and a retry `Stop()` returns nil; never-started Stop nil; idempotent; `NewCGoExecutorWithStopTimeout(20ms).Stop()` bounded; existing StopDrainsPending/Stress tests stay race-clean.

## 3.2 SDK catalog validation helper (`pkg/sdk/engine/catalog.go`, new)

Public helper for plugin authors and test kits, mirroring the v1.2/v1.3 catalog rules (`docs/ENGINE_CONTRACT.md:276-292`, `pkg/sdk/engine/enginetest/check.go:207-321`):

```go
type CatalogIssue struct {
    Field   string // e.g. "languages[1].code", "voices[0].name", "info.default_punctuation"
    Message string
}
func (i CatalogIssue) Error() string { return i.Field + ": " + i.Message }

// ValidateCatalog checks EngineInfo + ListLanguages + ListVoices against the
// engine catalog contract. It returns nil when the catalog is valid; the host
// tolerates malformed entries at runtime, but lint and enginetest report them.
func ValidateCatalog(info *enginev1.EngineInfo, languages []*enginev1.Language, voices []*enginev1.Voice) []CatalogIssue
```

Rules: non-nil info (otherwise issue); name non-empty, matches `[A-Za-z0-9][A-Za-z0-9._-]*`, ≤ 64 bytes; at least one language and one voice; languages non-nil, non-empty canonical BCP-47 (`NormalizeLanguageTag(code)==code` and same syntax as enginetest `isCanonicalLanguageTag`), unique after normalization; voices non-nil, name non-empty without whitespace/control, unique, language non-empty canonical and declared (`MatchLanguage` against listed languages), variant no control/tabs/newlines, gender `male|female|""`; `default_voice` in voice names when non-empty; `default_language` declared when non-empty; `default_punctuation` empty or `none|some|most|all`. Uses only public packages (`pkg/api/engine/v1`, `pkg/api/types`), no internal imports. Tests cover each violation and a valid multi-voice catalog; optional enginetest reuse is allowed only if its existing messages/tests remain unchanged (can leave enginetest's own checks as-is and call helper in plugin tests).

## 3.3 `GET PUNCTUATION` reflects plugin TOML default

Protocol 1.3 field `default_punctuation` (see §2.5) is the source; voicegod never opens plugin TOML (hard invariant). Server side:

- `EngineCatalogSnapshot` (`internal/server/enginedir.go:44`) adds `DefaultPunctuation string` (canonical `none|some|most|all` or empty).
- `engineDirAdapter.Catalog` (`cmd/voicegod/engineadapter.go:165-205`) populates it from `cat.Info.GetDefaultPunctuation()` only when `cat.Info.GetProtocolMinor() >= 3` (host effective minor 3) and the token is canonical; otherwise empty.
- `session.cmdGet` (`internal/server/session.go:1698-1699`): `PUNCTUATION` resolves as:
  1. if `s.punctSet` is true → `settings.Punctuation.String()` (explicit SET always wins, including explicit `none`);
  2. else look up the effective engine (`s.effectiveEngineName()`, same as GET OUTPUT_MODULE) in the engine directory; if cached snapshot has a non-empty canonical `DefaultPunctuation`, return it;
  3. else `"none"` (v2.3 behavior; lazy uncached, old minor, stale/none default, no engine).
- `punctSet` remains false after GET; `SPEAK` continues forwarding `Punctuation=""` until explicit `SET PUNCTUATION` so the plugin's own TOML default remains effective (no double application). `SET PUNCTUATION` reply behavior unchanged (219).
- Lazy engine: first `GET PUNCTUATION` before spawn returns `none`; once spawned/catalog cached it reports the plugin default. Document in WIRE_DIVERGENCES/SSIP_VERBS.
- Invalid token from a buggy plugin is ignored (fallback none); enginetest/lint catch it. Old host 2.3 ignores field 11; new host withholds field from minor < 3 plugins.

Tests: server tests with fake directory (default some returns some; `SET PUNCTUATION none` returns none; explicit SET persists across engine switch; old minor/invalid token ignored; engine switch changes unset GET; no engine → none); adapter test for minor gate/canonical validation; integration stub config `punctuation = "most"` → GET returns `most`, SET `none` → GET `none`, SPEAK forwarding semantics unchanged.

## 3.4 `SPEAK` data-block UTF-8 validation (synchronous, like CHAR/KEY/SET LANGUAGE)

`cmdSpeak` (`internal/server/session.go:1739-1776`) currently enqueues raw `ReadData` bytes. Change: after `ReadData` succeeds and the empty-payload check (empty remains `227 OK MESSAGE CANCELED`), if `!utf8.ValidString(text)` reply synchronously and return `false` (session continues):

```go
if !utf8.ValidString(text) {
    s.replyErr(ssip.CodeCanonicalInvalidEncoding, ssip.CodeErrInvalidEncoding,
        "ERR INVALID ENCODING", "ERR INVALID ENCODING")
    return false
}
```

Semantics:

- Canonical profile reply `501 ERR INVALID ENCODING`, legacy profile `412 ERR INVALID ENCODING`, same as CHAR/KEY (`session.go:955-959`) and SET LANGUAGE (`session.go:1328`). No message ID allocated, no `225`, no events, no queue entry; previous `230 OK RECEIVING DATA` already sent (same as empty payload 227 flow).
- Limits/framing unchanged: `ReadData` still consumes the data block using existing line length / `max_data_bytes` / `max_frame_size` caps, dot-unstuffing, binary framing and idle deadline. Over-cap/line/framing violations still close the connection as today (validation runs only on a successfully decoded body, after unstuffing). Invalid UTF-8 inside an otherwise framed block does not desync binary framing; the session stays open and the next command works.
- `CHAR/KEY/SOUND_ICON` already validate their argument (`session.go:955`); no change. Empty payload remains 227, not encoding error.
- Tests: text mode invalid bytes → 501 (canonical) / 412 (legacy), session alive, subsequent valid SPEAK produces message; binary mode invalid data frame → 501/412 and subsequent frame/command works; dot-unstuffed invalid body; over `max_data_bytes` still closes; invalid UTF-8 with length > cap gets cap behavior (cap check wins before validation); empty body 227; valid UTF-8 with non-ASCII/Cyrillic passes unchanged; COBS/binary framing error handling unchanged.

---

# 4. Parallel implementation lanes (disjoint files/packages)

All lanes run `/gate` before reporting. Only tests that start an actual test daemon/process or touch audio need `/live-test` (isolated `/tmp/user/1000/voicego-test/`, null sink, own pid/socket; never production). No two engineers edit the same file. L1/L2/L3 can start in parallel; **L4 starts after L3's proto regeneration lands** (or L3 lands first then L4); L5 docs after the code lanes settle (can start parallel on non-conflicting docs but must reconcile final names).

| Lane | Owner agent(s) | Files/paths (exclusive) | Deliverables | Tests / live-test |
|---|---|---|---|---|
| **L1 Recovery/supervision** | go-engineer (+ test-engineer for harness/integration as needed) | `internal/plugin/**`, `internal/metrics/**`, `internal/config/**`, `cmd/voicegod/main.go`, `cmd/voicegod/notify.go` (comments if needed), `cmd/voicegod/integration_crash_test.go`, new `cmd/voicegod/integration_recovery_test.go` (and `cmd/voicegod/main`/notify tests if touched) | §1 config keys/defaults/validation; recovery state machine + timers/probe; fast-fail EnsureReady/KickSpawn/RestartOnWedge; health watchdog semantics; metrics + logs; teardown/dead-gauge fix; main wiring | L1 tests list §1.7; update existing terminal tests via `DisableRecovery`; `make test -race ./internal/plugin/... ./internal/metrics/... ./internal/config/...`; `/live-test` if starting test daemon for integration recovery |
| **L2 Capability enforcement** | go-engineer | `internal/dispatch/**` (including new `internal/dispatch/caps.go`, tests/fakes), `pkg/api/ssml/**` (new) | §2 capability snapshot + matrix; `pkg/api/ssml.Strip`; SSML/spelling/Cancel/index/progress/reentrant enforcement; one-time logs; update dispatch fakes/tests | §2.8; `make test -race ./internal/dispatch/... ./pkg/api/...`; no daemon |
| **L3 Contract 1.3 / SDK / plugins** | go-engineer + c-cpp-engineer (native plugin config/Info edits) + test-engineer (enginetest/SDK tests) | `pkg/api/engine/v1/**` (proto, regenerated pb.go, version, roundtrip test), `pkg/sdk/engine/**` (CGoExecutor, new catalog.go, sdk.go, enginetest, tests), `cmd/voicego-plugin/**`, `cmd/voicego-engine-espeak-ng/{config.go,engine.go,*_test.go}`, `cmd/voicego-engine-espeak/{config.go,engine.go,*_test.go}`, `cmd/voicego-engine-rhvoice/{config.go,engine.go,*_test.go}`, `cmd/voicego-engine-piper/{config.go,engine.go,*_test.go}` (Info/config only; do not edit sanitize.go), `cmd/voicego-engine-stub/**` (config/engine/tests) | ProtocolMinor 3 + field 11; SDK 1.3.0; CGoExecutor double Start/panic/bounded Stop; catalog helper; enginetest; plugin default punctuation + stub knobs | §3.1/§3.2/§2.8 L3 tests; protoc regen via toolchain; `make gate` (full build/test/vet/fmt/real-tag compile); race on pkg/sdk/plugin? n/a |
| **L4 Server SSIP/catalog** | go-engineer | `internal/server/**` (`session.go`, `enginedir.go`, tests/fakes), `cmd/voicegod/engineadapter.go`, server-focused/new `cmd/voicegod/integration_*_test.go` not owned by L1 (e.g. `integration_punctuation_test.go`; check with L1 for `integration_test.go` edits) | §3.3 GET PUNCTUATION default plumbing/gate; §3.4 SPEAK UTF-8; §2.4 lazy voiceType unknown→false and server tests/fixtures | §3.3/§3.4/§2.4 tests; `make test -race ./internal/server/...`; `/live-test` if daemon integration added; depends on L3 generated getter/ProtocolMinor 3 |
| **L5 Docs & config examples** | tech-writer (with architect review) | `docs/CONFIG.md`, `docs/DEPLOYMENT.md`, `docs/SPEC_V2.md`, `docs/PLUGIN_CONTRACT.md`, `docs/ENGINE_CONTRACT.md`, `docs/PLUGIN_SDK.md`, `docs/PLUGIN_DEV.md` (if needed), `SSIP_VERBS.md`, `docs/WIRE_DIVERGENCES.md`, `docs/ROADMAP.md`, `CHANGELOG.md`, `configs/voicego.toml.example`, `configs/release/voicego.toml` | Reflect lanes' final names/semantics; recovery config + watchdog; capability matrix + contract 1.3; GET punctuation/SPEAK UTF-8; SDK 1.3/CGoExecutor/catalog; v2.4.0 changelog; roadmap P1-2/P2-6/P2-7 status; examples comments | Markdown links/paths check; config files parse via existing tests (`go test ./internal/config/...`), no code gate required but run `-lint` on example if harness exists |

File-disjointness checks:
- L1 owns `cmd/voicegod/main.go`; L4 owns `cmd/voicegod/engineadapter.go` (distinct). L2 owns `internal/dispatch/**`; L4 owns `internal/server/**`; L3 owns `pkg/**`, `cmd/voicego-engine-*`, `cmd/voicego-plugin/**`; L1 owns `internal/plugin`, `internal/metrics`, `internal/config`. No overlap.
- `internal/config/types.go` gets new fields for L1; L4 reads none of them; L3 doesn't edit config package. `pkg/api/ssml` new (L2) independent of proto bump.
- L3 `engine.pb.go` + `version.go` must land before L4 compiles `GetDefaultPunctuation`; sequence L3 → L4 or cherry-pick the generated field. L1/L2 don't import new fields.
- L1 integration crash test edit only L1; L4 avoids that file. L2's SSML strip affects integration behavior only if tests exercise SSML on stub (stub default `supports_ssml=false`, existing integration tests don't assert SSML forwarding; L3 stub knobs can enable when testing).

## 5. Acceptance criteria and release recommendation

**Acceptance (must all pass before v2.4.0):**

1. A test-daemon integration demonstrates: engine crash loop → DEAD → fast 503 while quarantined (session still connected, other engines unaffected) → automatic probe → READY without restarting `voicegod` → SPEAK succeeds; metrics show `recovery_attempts_total=1`, `recoveries_total=1`, `dead=0`, `recovery_pending=0`; logs contain `engine dead`, `engine recovery attempt`, `engine recovered`. Terminal limits (max attempts, disabled `0s`, initial EXCLUDED never recovered), cooldown cap, stable reset, shutdown cleanup and dead/pending gauge zero cleanup are covered by tests.
2. `Healthy()` returns true for recoverable DEAD and false for terminal DEAD/EXCLUDED/closed; watchdog documentation and tests agree; no systemd restart is triggered while recovery is pending.
3. Capability matrix tests pass for every Boolean capability listed in §2.2; nil caps conservative; piper/shipped engines still pass existing tests; `pkg/api/ssml` parity fixtures pass; reentrant=true logs once and remains serialized; lazy `supports_voice_type` first-SPEAK fallback and second-SPEAK delegation tests pass.
4. CGoExecutor tests (double Start error, panic survival/same thread, bounded StopContext/Stop/abandoned queue) pass including race; catalog helper tests pass; ProtocolMinor=3, SDK=1.3.0, proto field 11 regenerated; enginetest passes against all shipped engines/stub/examples as applicable.
5. GET PUNCTUATION returns plugin TOML default when unset and explicit SET otherwise; SPEAK invalid UTF-8 returns 501/412 synchronously in text+binary modes without closing the session or disturbing limits; existing SSIP suites pass.
6. `make gate` green on the combined tree; no new `voicegod` TTS linkage (`make verify-ldd`); no changes to production services.

**Release recommendation:** cut **v2.4.0** (minor release; protocol MINOR 3, SDK 1.3.0, config keys additive with defaults, SSIP behavior mostly unchanged except documented GET PUNCTUATION default and SPEAK invalid-UTF-8 reply). Do not split into partial releases: A's watchdog semantics and B's capability behavior need C's contract/SDK bumps and docs together; splitting would leave docs/contract inconsistent and require a second contract bump. No bake-off is required for the chosen design; only reentrant concurrent synthesis is contested and is explicitly deferred (if the owner wants it in this release, run an orchestrator-led bake-off of DESIGN_ENGINE_POOL V1/V2/V3 with the §2.7 criteria).

## 6. Risks, assumptions, open questions

- **Old external plugins with nil/inaccurate caps:** conservative all-false means no Cancel RPC, SSML stripped, spelling cleared, marks/progress dropped; contract 1.3 documents this and warns once. Shipped engines report accurate caps; examples advertise false Cancel and context-cancel correctly.
- **Cancel behavior change for `supports_cancel=false`:** compliant v1.2 plugins rely on stream-context cancel; a plugin that advertised false but depended on host Cancel could wedge under cancel-after Synthesize; it must rely on SDK ctx cancel as contract required. Document in PLUGIN_CONTRACT/ENGINE_CONTRACT migration note.
- **Default GET PUNCTUATION for old plugins / rhvoice `default`:** returns `none` (unknown). Not a wire break (previously always none).
- **Watchdog semantics:** recoverable DEAD now keeps systemd keepalive; an operator relying on watchdog to restart after engine death waits until terminal recovery (default ~5 min after DEAD). Operators can set `recovery_cooldown = "0s"` to restore immediate terminal behavior or tune attempts/cooldowns; docs/DEPLOYMENT must explain. `recovery_max_attempts=-1` never escalates via watchdog (opt-in).
- **Concurrent synthesis for reentrant=true** remains unimplemented; documented limitation/config: INFO log + contract wording; revisit with engine pool design/bake-off.
- **Piper sanitizer duplication:** `pkg/api/ssml.Strip` mirrors `sanitizeForPiper`; risk of future drift. Mitigation: parity fixture tests in `ssml_test.go`; optional later refactor to make piper call `pkg/api/ssml` (not in v2.4 to avoid cross-lane churn).
- **No per-engine recovery overrides:** global `[engines]` policy only in v2.4; additive per-engine keys can be added later without breaking schema.
- **Terminal DEAD within daemon:** not auto-recovered forever; systemd restart resets process budgets. Standalone non-systemd daemon requires operator restart (documented, same as v2.3 escalation).
- **No blocking open questions** for implementation; the only decision the orchestrator may want to confirm is default cooldown values (`10s`/`5m`/`5`; chosen for accessibility recovery latency while bounded) and the explicit reentrant deferral.
- **Test harness detail:** existing `internal/plugin` tests that assume terminal DEAD must set `DisableRecovery: true`; test-engineer/go-engineer should update the shared harness once rather than per-test.

## 7. Reference pointers (verified before writing)

- Supervision: `internal/plugin/plugin.go:160-475, 535-660, 733-790, 894-913, 977-1102`; `internal/plugin/supervisor.go:358-455, 527-559`; `internal/plugin/config.go:29-145`; `internal/plugin/state.go:1-100`; `internal/plugin/errors.go:1-48`; `docs/adr/0003-plugin-process-lifecycle.md`; `docs/adr/0004-systemd-service-integration.md`.
- Config: `internal/config/types.go:183-211`; `internal/config/load.go:105-125`; `internal/config/validate.go:398-474`; `docs/CONFIG.md:391-460, 538-590, 700-725`; `docs/DEPLOYMENT.md:220-255`; `configs/voicego.toml.example`, `configs/release/voicego.toml` `[engines]`.
- Metrics/notify: `internal/metrics/metrics.go:296-346, 465-523, 619-737, 945-1046`; `internal/metrics/prometheus.go:95-160`; `internal/metrics/reporter.go`; `cmd/voicegod/notify.go:116-154`; `contrib/systemd/voicegod.service`.
- Capabilities/SSML: `pkg/api/engine/v1/engine.proto:67-125`; `pkg/api/engine/v1/version.go:1-50`; `internal/dispatch/router.go:36-90`; `internal/dispatch/dispatch.go:84-111, 1028-1116`; `internal/dispatch/triple.go:620-667, 815-1195, 1510-1635`; `cmd/voicego-engine-piper/sanitize.go:1-237`; `internal/server/enginedir.go:44-123`; `internal/server/session.go:1837-1995`; `docs/ENGINE_CONTRACT.md:175-360`; `docs/PLUGIN_CONTRACT.md:1-140`; `DESIGN_ENGINE_POOL.md`.
- SDK/SSIP: `pkg/sdk/engine/cgo_executor.go:1-248`; `pkg/sdk/engine/adapt.go:47-240`; `pkg/sdk/engine/engine.go:1-110`; `pkg/sdk/engine/enginetest/check.go:1-140, 207-360, 574-710`; `pkg/sdk/engine/sdk.go:50`; `internal/server/session.go:945-965, 1320-1335, 1452-1470, 1663-1776, 1819-1873`; `internal/ssip/codes.go:111, 175`; `SSIP_VERBS.md`; `docs/WIRE_DIVERGENCES.md:398-460`; `cmd/voicego-engine-*/config.go`; `cmd/voicego-engine-stub/{config.go,engine.go}`; `pkg/api/import_boundary_test.go`.
