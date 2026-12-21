# Architect fix design — v2.4.0 generation fencing (M4) and probe-success panic window (S1)

- **Date:** 2026-12-21
- **Author:** architect (max effort), design only; no source edits
- **Applies to:** uncommitted v2.4.0 tree implementing `docs/adr/0014-engine-reliability-and-contract-v2.4.md`
- **Inputs:** `docs/reports/2026-12-21-reviewer-v2.4.md` M4/S1; `docs/adr/0014-engine-reliability-and-contract-v2.4.md` §2.1/§3; `docs/reports/2026-12-21-architect-v2.4-engine-reliability.md` §1.3–§1.5; code at `internal/plugin/{plugin.go,supervisor.go,client.go}`, `internal/dispatch/{router.go,triple.go}`, `cmd/voicegod/engineadapter.go`
- **Constraints:** public lifecycle enum and `StateDead` semantics unchanged; ADR-0014 recovery phase model (`recoveryNone/Quarantined/Probing/Terminal`, config, metrics names) unchanged; additive changes only; `voicegod` links no TTS library; no SSIP/contract change.

## 1. Problem restatement (verified against source)

### 1.1 M4 — unfenced, lifetime-shared `crashCh`

- `enginePlugin.crashCh` is allocated once in `newEnginePlugin` (`internal/plugin/plugin.go:270`) and lives for the plugin lifetime.
- Writers:
  - `Supervisor.RestartOnWedge` (`internal/plugin/supervisor.go:403-438`) does a non-atomic `p.getState()` check followed by a non-blocking send of a bare `error` (`:416-425`).
  - `handleStepPanic` (`internal/plugin/plugin.go:635-638`) writes it from the manager goroutine.
- Reader: `manage` (`internal/plugin/plugin.go:512-516`) ignores the event only when the *current* state is `StateDead`. `handleCrash`/`respawn` (`:1295-1374`) never drain or fence the channel; probe success drains it exactly once at `:773-776`.
- Consequences:
  - A second wedge signal snapshotting generation A before A's crash, or sent while `RESTARTING`/`HANDSHAKING`, sits in the shared buffer and is delivered to generation B after respawn/READY; `handleCrash` kills B and charges crash budget (`attempts`), which after probe success (budget still exhausted by design) can skip straight back to `DEAD`/quarantine.
  - A full shared buffer holding a stale generation-A event can also *mask* a fresh generation-B wedge (default branch drops it). Draining once at probe success is not a fence.
  - The `getState` → send TOCTOU is unavoidable with a name-only, untagged signal because the dispatcher (`internal/dispatch/triple.go:1483`) calls `RestartOnWedge(req.Engine)` without the timed-out `SynthClient` even though `streamChunks` has `client SynthClient` in scope.

### 1.2 S1 — probe-success panic window

`probeRecovery` (`internal/plugin/plugin.go:717-786`):

1. `dispenseAndCatalog` (`:889-978`) writes `p.client` and `p.catalog` under `p.mu` at `:963-976` on handshake success while public state is still `DEAD` and `recoveryPhase == recoveryProbing`.
2. `probeRecovery` reassigns `gpClient`/`probeClient` (`:769-772`), drains `crashCh` once (`:773-776`), then sets `recoveryPhase = recoveryNone` and `deadRecoverable = false` (`:777-778`) **before** `startHealthWatcher` (`:779`), `startStableTimer` (`:780`) and `setState(StateReady)` (`:781`).
3. A panic in `:779-781` is recovered by `protect` → `handleStepPanic` (`:607-611`), which sees `state == StateDead && !isDeadRecoverable()` and returns. Result: live go-plugin client + running health watcher + new catalog, public state `DEAD`, no recovery timer, `Healthy()` false, future `healthCrash` ignored while `DEAD`. Violates the architect-report §1.3 step 6 cleanup invariant.
4. Even a panic before `:777` is handled imperfectly: `clearDeadClients` double-kills the same `gpClient` through both `probeClient` and `gpClient`, and `handleStepPanic` does not stop a partially started watcher/timer or clear an installed catalog (the ADR requires the last-known catalog to survive a failed probe).

### 1.3 Related timer weakness

`stableTimer`/`recoveryTimer` are bare `*time.Timer`. The manager loop captures `stableC`/`recoveryC` at `manage` `:499-506`; handlers rely on state/phase plus `Stop()` drain (`:434-444`, `:1221-1231`). `stableTimer` handler (`:522-537`) resets **both** budget counters solely on `state == StateReady`; `recoveryTimer` handler (`:538-543`) relies on the loop condition at selection time. Generation identity is implicit and untested; a stale timer event captured before a generation transition could reset budgets or start a probe against the wrong state.

## 2. Decision design

### 2.1 Core model: one manager-owned epoch per child incarnation

Introduce an explicit **generation/epoch** owned by the plugin manager goroutine (the single writer, same as `recoveryPhase`). An epoch names exactly one child incarnation *attempt* and owns every object that must not outlive or leak across incarnations.

```go
// crashEvent is a fenced crash report addressed to one generation.
type crashEvent struct {
    gen   uint64 // epoch id the sender observed; manager validates on receipt
    cause error  // errCrashWedge etc.; crashReasonOf stays unchanged
}

// genEpoch is the fencing token for one child launch attempt (spawn, respawn,
// or recovery probe). Created only by the manager goroutine.
type genEpoch struct {
    id      uint64
    gp      *plugin.Client      // go-plugin handle owned by this attempt (may be nil)
    fence   *spawnFence         // spawn fence for gp
    client  *Client             // host wrapper; .gen == id; published only on READY commit
    crashCh chan crashEvent     // cap 1; external wedge mailbox for this generation
}

// genTimer tags a manager timer with the generation it was armed for.
type genTimer struct {
    t   *time.Timer
    gen uint64
}
```

`enginePlugin` field changes (manager-owned unless noted; `p.mu` guards the published snapshot):

| Field | Ownership | Meaning |
|---|---|---|
| `nextGen uint64` | manager-only | monotonic counter, starts 0, incremented once per `startEpoch()`; never reset by stable window |
| `epoch *genEpoch` | manager-only | current child attempt; nil between attempts and in DEAD/EXCLUDED/teardown |
| `gen uint64` (under `mu`) | manager writes under `mu` | last allocated id, diagnostics/tests |
| `liveEpoch *genEpoch` (under `mu`) | manager writes under `mu` | non-nil **iff** published `state` is `StateReady` or `StateBusy`; atomically consistent with `client` and `catalog` |
| `selfCrashCh chan error` | manager-only writer, cap 1 | forwards manager step panics outside recovery (replaces external use of `crashCh`) |
| `stableTimer *genTimer` | manager-only | tagged with the READY epoch id |
| `recoveryTimer *genTimer` | manager-only | tagged with the generation current when quarantine was armed |
| `crashCh` (lifetime field) | **removed** | replaced by per-epoch `epoch.crashCh` + `selfCrashCh` |

On `*Client`: add unexported `gen uint64` stamped when the epoch is created (`newClient` or immediately after `dispenseAndCatalog` builds it). No exported API change; the pointer remains the primary identity, `gen` is an invariant assertion and diagnostics field. `ClientAlive` (`supervisor.go:508-522`) keeps its semantics and may be re-expressed against `liveEpoch` (`state ∈ {READY,BUSY} && liveEpoch != nil && liveEpoch.client == client`).

**Increment point:** `startEpoch()` runs at the top of `spawn` (`plugin.go:853`), `respawn` (`:1354`) and `probeRecovery` (`:717`), before any `plugin.NewClient`/process start. It increments `nextGen`, records `gen` under `mu`, creates a fresh cap-1 `crashCh`, and assigns `p.epoch`. `p.gen` never wraps in practice; if `nextGen == ^uint64(0)` treat as a manager panic → terminal DEAD (`markDead`), documented rather than wrapping to a reused id. Stable-window reset clears `attempts`/`recoveryAttempts` only, never `nextGen`/`gen`.

**Why a fresh mailbox per epoch, not one tagged channel:** a single cap-1 channel can be occupied by a stale event from generation A, causing either (a) delivery to B (current bug) or (b) a dropped fresh wedge for B even if the manager validates tags on dequeue. A per-epoch channel makes old events structurally unreachable (the manager stops selecting it once `p.epoch` changes) and lets B's mailbox start empty. This is the same pattern already accepted for `healthCrash` (`plugin.go:1045-1065,1194-1207`); no drain is needed and an old sender can only write to a detached channel that is GC'd when its last sender exits. Keep `healthCrash` as the existing per-generation `chan error` and keep `startHealthWatcher()`'s no-argument signature (so `health_watcher_test.go:35-57` continues to compile and pass); add a manager-only `healthGen uint64` recorded in `startHealthWatcher` from `p.epoch.id` (0 if no epoch) and validate on receipt that the selected channel is still `p.healthCrash`, `p.epoch != nil`, state is live, and `p.healthGen == p.epoch.id`. Stale channel writes are detached and unreachable as today; the extra checks are defense in depth.

### 2.2 Published snapshot and atomic READY commit

Add one manager helper `commitReady(epoch *genEpoch, catalog *Catalog, kind readyKind)` used by `spawn`, `respawn` and `probeRecovery`:

- Takes `p.mu.Lock()` once and sets: `p.state = StateReady`, `p.client = epoch.client`, `p.catalog = catalog`, `p.liveEpoch = epoch`, `p.deadRecoverable = false`, bumps `readyGen`, collects waiters to wake. Unlocks.
- Then performs metrics/logs (existing `EngineState`, `EngineDead(false)`, `EngineRecoveryPending(false)`, state-transition log, waiter wakes) outside the lock.
- `setState` gains the invariant that **any transition to a state other than READY/BUSY clears `p.liveEpoch` in the same critical section**; for DEAD it also preserves the published `deadRecoverable` flag as today. Existing callers stay unchanged; `StateDead` model is untouched.
- `dispenseAndCatalog` (`plugin.go:889-978`) becomes **pure with respect to published state**: it returns a `dispensed{info, catalog, client}` value (after building catalog indexes) and does **not** write `p.client` or `p.catalog`. Publication happens only in `commitReady`. This is what guarantees ADR-0014 §2.1 line 52 ("a successful probe atomically replaces the catalog and caps") and S1 cleanup.

Published invariant **P1:** for any `p.mu.RLock` snapshot, `state ∈ {READY,BUSY} ⇔ liveEpoch != nil`; `liveEpoch != nil ⇒ liveEpoch.id == p.gen && liveEpoch.client != nil && liveEpoch.client.gen == liveEpoch.id && liveEpoch.crashCh != nil`; `liveEpoch == nil` in every other state (including DEAD/quarantine/probing).

### 2.3 Fenced crash delivery and `RestartOnWedge`

**Where crash/fencing lives:** each `genEpoch` owns its `crashCh`; `liveEpoch` publishes the current epoch only while READY/BUSY; the manager loop selects on the current epoch's channel dynamically (like `healthCrash`):

```go
var epochCrashC <-chan crashEvent
if p.epoch != nil {
    epochCrashC = p.epoch.crashCh // disabled when nil
}
```

On receive, the manager accepts only if `p.epoch != nil && ev.gen == p.epoch.id && p.isLiveState(p.getState())`; otherwise logs at debug (`"stale crash signal dropped"`, fields `gen`, `current_gen`, `cause`) and `continue`s. For `healthCrash` the manager selects `p.healthCrash` dynamically and accepts only if the selected channel still equals `p.healthCrash`, `p.epoch != nil && p.healthGen == p.epoch.id`, and state is live; stale detached watcher reports are dropped. `selfCrashCh` (manager's own panic forwarding) is accepted only when state is not `DEAD`, `EXCLUDED`, `CRASHED`, or `RESTARTING`; duplicates after a crash transition are dropped. This adds a hard duplicate-crash gate: at most one accepted crash is charged per epoch.

**Supervisor API (additive):**

1. Keep `Supervisor.RestartOnWedge(name string) error` signature for `dispatch.Router` compatibility and existing tests/admin callers. New semantics: take one `p.mu.RLock` snapshot; if `state` is not READY/BUSY or `liveEpoch == nil` (covers DEAD, EXCLUDED, REGISTERED, DISCOVERED, HANDSHAKING, RESTARTING, CRASHED), return `nil` and log debug (`"restart-on-wedge ignored (no live generation)"`). Otherwise capture `ep := liveEpoch`, unlock, non-blocking send `crashEvent{gen: ep.id, cause: fmt.Errorf("%w: stream.Recv exceeded deadline", errCrashWedge)}` to `ep.crashCh`; if full, debug log (a wedge is already pending for this generation). If the epoch detaches between unlock and send, the write lands on the detached channel and is never read.
2. Add `Supervisor.RestartOnWedgeClient(name string, client *Client) error` — the generation-identifying form. Under `p.mu.RLock`: require `state ∈ {READY,BUSY}`, `liveEpoch != nil`, and `liveEpoch.client == client` (and `client == nil` rejected). If mismatch or non-live state: return `nil`, debug log with `client_gen` (from `client.gen` when non-nil) and `current_gen`; **no signal is enqueued**. On match: send as above with `ep.id`. A timed-out stream from generation N can therefore only ever target generation N; if N has already crashed/respawned/probed, the signal is dropped and charges no budget.

**Dispatcher wiring (additive extension, same pattern as `StreamHealth` at `internal/dispatch/router.go:59-71` and `triple.go:1866-1874`):**

- Add optional interface in `internal/dispatch/router.go`:

```go
// WedgeRestarter is an optional Router extension that fences a wedge signal to
// the SynthClient generation whose stream timed out.
type WedgeRestarter interface {
    RestartOnWedgeClient(engine string, client SynthClient)
}
```

  Do **not** change `Router` (many fakes implement it).
- In `streamChunks` timeout path (`internal/dispatch/triple.go:1483`), `client SynthClient` is already a parameter:

```go
if wr, ok := w.d.router.(WedgeRestarter); ok {
    wr.RestartOnWedgeClient(req.Engine, client)
} else {
    w.d.router.RestartOnWedge(req.Engine)
}
```

  Fakes without the extension keep legacy behavior.
- `routerAdapter` (`cmd/voicegod/engineadapter.go:97`) implements `RestartOnWedgeClient(engine string, c dispatch.SynthClient)`: unwrap `clientAdapter` and call `sup.RestartOnWedgeClient(engine, ca.c)`, logging errors like `RestartOnWedge`. If the argument is not a `clientAdapter`, log a warning once and do **not** fall back to legacy (a foreign client cannot be proven current; fencing guarantee wins). Keep legacy `RestartOnWedge` forwarding to `sup.RestartOnWedge`.

**No-op states:** ADR-0014 §2.1 line 51 is satisfied and strengthened: `KickSpawn` and `RestartOnWedge`/`RestartOnWedgeClient` are no-ops for DEAD/EXCLUDED and for any other non-live state (no crash queued, no spawn storm, no budget consumption). Update ADR text accordingly.

### 2.4 Timer generation checks

- `stableTimer` becomes `*genTimer`: `startStableTimer(gen uint64)` is called only during READY staging with the committed epoch id; `stopStableTimer` stops/drains and sets nil. In `manage`, capture both `stableC` and `stableTimer` pointer at loop top; on `<-stableC`, proceed only if `p.stableTimer == st && st.gen == currentLiveGen(p) && p.getState() == StateReady`; then clear `p.stableTimer = nil` and reset budgets. A stale fire (old pointer/gen after any transition) is logged debug and dropped — it can never reset a new episode's `attempts`/`recoveryAttempts`.
- `recoveryTimer` becomes `*genTimer`: add one helper `armRecoveryTimer(delay time.Duration)` used by `enterDead`, probe-failure re-quarantine and `handleStepPanic` re-quarantine; it stops any prior timer, creates the timer with `gen = p.gen` (the current/last epoch id), records metrics/log fields. In `manage`, capture `recoveryC` and pointer only when `recoveryPhase == recoveryQuarantined && p.recoveryTimer != nil`; on fire accept only if `p.recoveryTimer == rt && rt.gen == p.gen && p.recoveryPhase == recoveryQuarantined` and `ctx.Err() == nil`; set `p.recoveryTimer = nil`, then call `probeRecovery`. Stale fires are dropped (phase/pointer/gen mismatch).
- Consolidate quarantine re-armning in one helper `requarantine(cause error, opts)` so the timer, `recoveryPhase = recoveryQuarantined`, `setDeadRecoverable(true)`, delay computation, metric, `setState(StateDead, cause)` and log are always consistent; probe failure (`:750-762`) and `handleStepPanic` (`:621-632`) call it. This removes duplicated sequencing bugs.
- `probeRecovery` increments `recoveryAttempts` and `nextGen` at its start; a probe failure/panic counts exactly once (`wasProbing` guard unchanged in spirit).

### 2.5 Probe-success (and spawn/respawn) panic-window closure

Make every pre-READY staging step run while the recovery predicate remains "probing/recoverable", and make the READY commit a single atomic publication. Exact `probeRecovery` sequence:

1. `p.recoveryPhase = recoveryProbing`; `p.recoveryAttempts++`; epoch := `startEpoch()` (stamps `gen` under `mu`, fresh `crashCh`, `client.gen` set when built); metrics/log attempt.
2. Create `gpClient := plugin.NewClient(...)` and `fence := &spawnFence{}`; install them on the **epoch** (`epoch.gp`, `epoch.fence`; also `p.probeClient/p.probeFence` or directly `p.epoch` ownership — choose epoch as sole owner to avoid double-kill) before `dispenseAndCatalog`, so a panic/handshake failure always has a live handle to fence+kill. `onStarted` closure uses the same `fence`.
3. `dispensed, err := p.dispenseAndCatalog(ctx, gpClient)` — pure; no published client/catalog change. On `ctx.Err() != nil`: shutdown abort → `discardEpoch()` (stops watcher/timers, kills ep.gp with fence, clears `p.epoch`/`liveEpoch`/`p.client` only if not live), return without failure metric/timer.
4. On error: `discardEpoch()`; failure metric; budget check → terminal or `requarantine(err, ...)`. Public state/catalog/client remain the prior DEAD state (last-known catalog preserved).
5. On success (all still while public state DEAD, `deadRecoverable == true`, phase `recoveryProbing`):
   - build epoch.client from `dispensed.client` with `gen = epoch.id`; stash catalog on epoch/local;
   - assign `p.gpClient = pg`, `p.gpFence = fence` (or derive from `p.epoch`; ownership flags must ensure exactly one kill path), clear probe aliases so the same handle is never killed twice;
   - start health watcher after `p.epoch`/`p.gpClient` point at the staged epoch (`startHealthWatcher()` keeps its no-arg signature, captures the current `gpClient`, allocates a fresh per-generation `healthCrash chan error`, and records `p.healthGen = p.epoch.id`);
   - `startStableTimer(epoch.id)`;
   - **test-only hook** `probeStageHook(stage string)` (nil in production, analogous to `afterStartCheckHook`) invoked at `"staged"` for deterministic panic injection;
   - `p.recoveryPhase = recoveryNone`; `p.deadSince` kept for log;
   - `commitReady(epoch, dispensed.catalog, recovery)` — single `p.mu` critical section publishing state READY + client + catalog + `liveEpoch = epoch` + `deadRecoverable = false` + bumping `readyGen` + detaching waiters to wake; stop/clear old `recoveryTimer` (already nil) inside/around commit. The critical section contains only field assignments and a slice swap (no map writes, allocations, or calls that can panic), so a recovered panic cannot leave a half-published snapshot; metrics/log/wakes run after unlock;
   - post-commit: metrics `EngineRecoveryOK`, INFO `engine recovered`; invoke hook at `"committed"`.
6. Any panic between steps 1–5-before-commit leaves `state == StateDead`, `deadRecoverable == true`, `recoveryPhase == recoveryProbing`, so `protect` → `handleStepPanic` enters the recovery branch (`handleStepPanic` must not return early just because `deadRecoverable` was cleared early — it is no longer cleared before commit). The recovery branch calls a new idempotent `discardStagedEpoch()`:
   - `stopStableTimer()`, `stopHealthWatcher()` (stops a watcher started at `"staged"`),
   - kill `epoch.gp` bounded with `epoch.fence` (if not already adopted/killed), clear `p.gpClient/p.gpFence`, `p.probeClient/p.probeFence`,
   - clear `p.epoch`, and under `p.mu` clear `liveEpoch`/`p.client` **only if they still point at this epoch** (they should not pre-commit; defensive), never touch the published catalog,
   - then count failure once (probe failure metric), check budget → terminal via `enterTerminalDead`, else `requarantine`.
   The cleanup invariant from architect report §1.3 step 6 now holds by construction: on return to the manager loop, exactly one of READY (live child + watcher + stable timer + live epoch), DEAD/recoverable (one armed recovery timer, no child/watcher), DEAD/terminal (no timer, no child), or shutdown.
7. Panic **after** commit (state READY, epoch published) is handled by the normal non-DEAD branch of `handleStepPanic`: enqueue on `selfCrashCh`; next manager iteration calls `handleCrash` (which clears `liveEpoch`, stops watcher/stable timer, kills the committed client). This is the existing crash path; and since `p.epoch`/`liveEpoch` are committed atomically, there is no DEAD-with-live-child state.
8. Apply the same pattern to `spawn` and `respawn`: epoch created before `plugin.NewClient`; `dispenseAndCatalog` pure; health watcher/timer staged; `commitReady`; on initial-spawn failure (`spawn`) kill epoch/fence and `setState(StateExcluded)` clearing epoch; on respawn failure kill epoch and return error (existing recursion into crash accounting). `spawn`'s initial success currently resets `attempts = 0` (`:877`) and does not arm a stable timer; preserve that (initial boot semantics unchanged) — stable timer remains respawn/recovery-only. Note probe success must still **not** reset `attempts`/`recoveryAttempts`.
9. `handleCrash`, `enterDead`, `enterTerminalDead`, `markDead`, `teardownOnExit` all call a shared `clearEpoch()` that (under `p.mu`) sets `liveEpoch = nil` and clears `p.client` when it belongs to the epoch, sets `p.epoch = nil`, and kills any remaining `epoch.gp` with fence if not already killed. `clearDeadClients`/`killProbeClient` are folded into or reimplemented over `epoch` so double-kill disappears. Shutdown during quarantine/probing keeps existing bounded behavior; teardown still stops timers and zeroes dead/pending gauges even when `gpClient == nil`.

### 2.6 Cancellation, backpressure and shutdown semantics

- Backpressure: epoch `crashCh` cap 1 and non-blocking sends preserved; stale/detached channels never affect new epochs; at most one accepted crash per epoch charged to the budget. No caller blocks in `RestartOnWedge*`.
- Cancellation: probe observes `ctx` as today; shutdown during staged probe hits defer/teardown `clearEpoch` + `stopHealthWatcher` + timer stop; `spawnFence` and `shutdownState.markStopping` continue to kill late-starting children. Epoch cleanup never waits beyond existing `KillTimeout`/shutdown deadline.
- Shutdown ordering: `teardownOnExit` stops stable/recovery timers, stops health watcher, clears epoch (killing staged/probe/live client), sets state DEAD(shutdown), clears gauges and `deadRecoverable`. No new goroutines.
- Panic containment: manager panics still bounded by `maxManagerPanics=3`; recovery branch cleanup is idempotent; non-recovery branch keeps crash path; `protect` runs all manager steps including new helpers.

## 3. Proposed ADR-0014 amendment text (for orchestrator to record)

> **Amendment A1 (2026-12-21) — generation fencing and atomic READY commit.** Adds §2.1.1 to ADR-0014; public `StateDead` and the recovery sub-phase model are unchanged; recovery config/metrics/log names unchanged.
>
> **§2.1.1 Generation epochs.** Each child incarnation attempt (`spawn`, `respawn`, recovery probe) receives a manager-owned, monotonically increasing generation id (`gen`) and owns a fresh cap-1 crash mailbox. The published snapshot `(state, client, catalog, deadRecoverable, liveEpoch)` is updated under one `p.mu` critical section at READY commit; `liveEpoch` is non-nil iff state is READY/BUSY and its id equals the published generation. Recovery probe success (and spawn/respawn success) commits client, catalog, live epoch, health watcher and stable timer atomically; handshake results are not published before commit, so the last-known catalog/client survive a failed or panicking probe. Non-watcher crash sources use only the current epoch's mailbox; the manager validates generation id and live state on receipt and drops stale/duplicate events (a stale mailbox is detached and never read again). `healthCrash` remains the per-generation channel and is validated against the current epoch generation. `stableTimer` and `recoveryTimer` are tagged with the generation they were armed for and are accepted only when pointer, phase/state and generation all match.
>
> **Request/wire behavior (§2.1 line 51 amended).** `KickSpawn` and `RestartOnWedge` are no-ops while `DEAD`, `EXCLUDED`, or any non-live state; a wedge signals the current live generation only. An additive optional extension `RestartOnWedgeClient(engine, client)` (dispatch `WedgeRestarter`, implemented by the router adapter) carries the timed-out `SynthClient`; the supervisor acts only if that client is the current live client, so a late timeout from a previous generation never crashes or charges the recovery/crash budget of a newer generation. Legacy `RestartOnWedge(engine)` targets the currently live generation if any (no-op otherwise); because it carries no client identity, a late legacy call during a *new* READY generation still affects that live generation, so the dispatcher's client-bound path is normative and legacy callers must migrate.
>
> **Probe step 5 (amended).** On probe success, keep `recoveryPhase = recoveryProbing` and `deadRecoverable = true` until the single atomic commit to READY; stage the epoch's go-plugin client/fence, start the health watcher bound to the new generation and arm the generation-tagged stable timer first. A panic before commit is a failed probe step: stop watcher/timer, kill the staged child bounded, clear the staged epoch, keep last-known catalog, count one failure and re-quarantine/terminate per budget. A panic after commit follows the normal crash path on the committed epoch. The cleanup invariant stands: on return to the manager loop, READY with live child/watcher/stable timer, or DEAD recoverable with exactly one armed timer, or DEAD terminal, or shutdown.
>
> **Tests (§5 additions).** Stale wedge from an old generation ignored after respawn and after recovery; client-bound wedge only affects its own generation; legacy wedge during RESTARTING/HANDSHAKING is a no-op; two wedges for one generation charge one crash; full/stale old mailbox cannot mask a new wedge; stale stable/recovery timer events are dropped; panic injection at staged/committed probe stages leaves no orphan child/watcher and the state/timer invariant holds; race tests over concurrent wedge/crash/recovery.

## 4. Alternatives considered

- **Shared tagged `crashCh` with generation validation only.** Rejected: stale event occupying the cap-1 buffer can drop a fresh current-generation wedge, and still needs drain discipline. Per-epoch mailbox detaches old traffic structurally; matches existing `healthCrash` fix.
- **Change `dispatch.Router.RestartOnWedge` signature to accept `SynthClient`.** Rejected: breaks fakes and third-party routers; optional `WedgeRestarter` extension (like `StreamHealth`) is additive and preserves legacy callers/tests.
- **Fence only by `*Client` pointer equality on send, no manager validation.** Rejected as the sole mechanism: the manager still needs event gen/state checks to drop duplicates and wire-level mistakes; pointer comparison plus epoch id under `p.mu` is cheap. Keep both.
- **Keep `dispenseAndCatalog` publishing client/catalog and only reorder `deadRecoverable=false`.** Rejected: does not cover panics during watcher start before READY and still replaces last-known catalog before commit; atomic commit with staged epoch is simpler to reason about and covers spawn/respawn too.
- **Manager processes panic by calling `handleCrash` directly inside recover.** Rejected: re-entrancy and duplicate crash risk; `selfCrashCh` keeps one serialized manager path and preserves existing protect semantics/metrics.

## 5. Exact implementation touch list

| File | Functions/areas | Change |
|---|---|---|
| `internal/plugin/plugin.go` | types/struct (`:48-58,149-233`), `newEnginePlugin` (`:257-272`) | add `genEpoch`, `crashEvent`, `genTimer`; replace `crashCh` with `epoch`/`liveEpoch`/`selfCrashCh`; add `nextGen`, published `gen`; add test hook `probeStageHook`; `Client` gen is in `client.go` |
| | `setState` (`:318-367`) + new `commitReady`/`readyKind` | atomic READY snapshot; clear `liveEpoch` on non-live transitions; helper handles waiters/metrics/log; keep `StateDead` behavior |
| | `manage` (`:493-546`) | dynamic `epochCrashC`; validate gen/state on crash/health; captured timer pointers + gen checks; `selfCrashCh` case with duplicate-state gate |
| | `protect`/`handleStepPanic` (`:581-639`) | recovery branch calls `discardStagedEpoch`+`requarantine`/terminal; non-recovery sends to `selfCrashCh`; stop timers/watcher on cleanup |
| | `probeRecovery` (`:717-786`), `spawn` (`:853-883`), `respawn` (`:1354-1374`) | `startEpoch` first; stage epoch/gp/fence/watcher/timer; pure dispense; hook; `commitReady`; cleanup paths |
| | `dispenseAndCatalog` (`:889-978`) | return `dispensed` (info/catalog/client or raw); do not mutate `p.client`/`p.catalog` |
| | `handleCrash` (`:1295-1347`), `enterDead` (`:661-692`), `enterTerminalDead` (`:695-712`), `markDead` (`:645-656`), `teardownOnExit` (`:1379-1435`), `killProbeClient`/`clearDeadClients` (`:461-488`) | epoch-aware cleanup (`clearEpoch`/`discardStagedEpoch`), single-kill ownership, `requarantine` and `armRecoveryTimer` helpers, clear `liveEpoch` |
| | `startHealthWatcher` (`:1051-1127`), `stopHealthWatcher` (`:1169-1208`) | keep no-arg signature and per-generation `healthCrash chan error`; record manager-only `healthGen` from `p.epoch.id`; capture `gpClient` from staged epoch |
| | `startStableTimer`/`stopStableTimer` (`:1212-1231`), `stopRecoveryTimer` (`:434-444`) | `*genTimer`, gen-tagged arming/acceptance |
| `internal/plugin/client.go` | `Client`/`newClient` (`:22-32`) | unexported `gen uint64` set by manager; no public API change |
| `internal/plugin/supervisor.go` | `RestartOnWedge` (`:386-439`), new `RestartOnWedgeClient`, `ClientAlive` (`:504-522`) | snapshot `(state, liveEpoch)` under one RLock; no-op unless READY/BUSY; optional client identity check; send `crashEvent{gen}` to `liveEpoch.crashCh`; update comments |
| `internal/dispatch/router.go` | after `StreamHealth` (`:59-71`) | add optional `WedgeRestarter` interface; `Router` unchanged |
| `internal/dispatch/triple.go` | wedge timeout (`:1468-1492`) | call `WedgeRestarter.RestartOnWedgeClient(req.Engine, client)` with legacy fallback |
| `cmd/voicegod/engineadapter.go` | `RestartOnWedge` (`:90-104`), new `RestartOnWedgeClient` | unwrap `clientAdapter`, call `sup.RestartOnWedgeClient`; warn/no legacy fallback on foreign client; keep error logging |
| Tests | `internal/plugin/protect_test.go` (`:26,44`), new tests in `recovery_test.go`/`wedge_test.go` | adapt direct `crashCh` reads to `selfCrashCh`/helper; add cases below |
| Docs (orchestrator/tech-writer) | `docs/adr/0014-...` amendment, `docs/decisions.md` line, architect report §1.3 update | record A1 |

No proto, SDK, config, SSIP, metrics-name or state-enum changes.

## 6. Test cases required

1. **`TestWedge_StaleClientAfterRespawnIgnored`**: boot READY gen A; capture clientA; wedge via `RestartOnWedgeClient("stub", clientA)` → respawn to READY gen B (`clientB`); send `RestartOnWedgeClient("stub", clientA)` again late; assert state stays READY, client pointer/`gen` unchanged, no new crash/restart-attempt/recovery counters, no `reason="wedge"` increment, health watcher keeps running.
2. **`TestWedge_ClientIdentityFence`**: current `clientB` wedge → exactly one crash `reason="wedge"`, `EngineRestartAttempts` +1, next READY; nil/foreign client and wrong engine behavior (unknown engine error preserved).
3. **`TestWedge_LegacyDuringNonLiveStatesIgnored`**: while state `RESTARTING` (slow/blocked `startCmd` or backoff) and `HANDSHAKING` call legacy `RestartOnWedge("stub")`; assert nil return, no queued crash, no extra attempts/crash metric, fresh generation reaches READY and survives several health intervals.
4. **`TestWedge_TwoSignalsOneGenerationOneCrash`**: two concurrent/back-to-back wedge sends for gen A; assert exactly one `EngineCrash`/restart, fresh gen B alive; stale second event dropped (debug log `stale crash signal dropped` or detached channel).
5. **`TestWedge_OldMailboxCannotMaskFreshWedge`**: leave a fake buffered event in old epoch's mailbox / hold old channel, respawn/probe to B, send a real wedge for B; assert B's crash is handled (proves per-epoch mailbox isolation).
6. **`TestRecovery_StaleWedgeConsumesNoBudget`**: drive READY → DEAD/quarantine → remove crash condition → probe READY gen B; late wedge with captured old client A (and repeated legacy DEAD/READY races) → state READY, attempts/recoveryAttempts/recovery failures unchanged; then current client wedge charges normally.
7. **Timer generation tests**: inject/force stale `genTimer` fire (old pointer/gen, phase changed) and assert no budget reset when NOT current READY epoch and no extra probe when phase != quarantined; current timer exactly once resets both budgets / arms probe.
8. **`TestRecovery_ProbeSuccessPanicBeforeCommit`**: set `probeStageHook` to panic at `"staged"` (after dispense + watcher + stable timer, before commit); assert state DEAD recoverable, armed recovery timer, pending gauge true, recovery failure counter +1, old catalog preserved, no live child (pid gone), watcher stopped (`healthStop == nil`/done), `liveEpoch == nil`; next probe without hook reaches READY with recovery counter semantics unchanged.
9. **`TestRecovery_ProbeSuccessPanicAfterCommit`**: panic at `"committed"` (state READY/live epoch); assert normal crash path: exactly one crash charge/restart (or DEAD per budget), watcher stopped/client killed, no orphan, invariants hold.
10. **`TestRecovery_ProbePanicDuringDispense`**: hook/panic inside probe handshake/staging before dispatch success; cleanup kills fenced child, failure counted once, re-quarantine/terminal per budget, catalog unchanged.
11. **Invariant/race test**: concurrent `RestartOnWedgeClient`, `RestartOnWedge`, crash/restart/recovery loop under `go test -race -shuffle=on -count=N`; periodically snapshot `p.mu` and assert P1 (`READY/BUSY ⇔ liveEpoch != nil`, client/gen match), at most one live child, timers pending only in valid phase, and no state DEAD with non-nil client/liveEpoch or missing timer while `deadRecoverable`.
12. **Regression for shutdown**: shutdown during staged probe panic/recovery still bounds time, kills late child, clears pending/dead gauges and `liveEpoch`/timers (extend existing `TestRecovery_ShutdownDuringSlowProbe` assertions).

## 7. Metrics / validation

- No new Prometheus series required; validate using existing `voicegod_engine_crashes_total{reason="wedge"}`, `voicegod_engine_restarts_total`, `voicegod_engine_recovery_attempts_total`, `voicegod_engine_recovery_failures_total`, `voicegod_engine_recovery_pending`, `voicegod_engine_dead`, and state gauge. Optional debug-level structured log `"stale crash signal dropped"` with `engine`, `signal_gen`, `current_gen`, `cause`, and `"restart-on-wedge ignored"` with reason (`dead`, `excluded`, `no_live_generation`, `stale_client`).
- Acceptance: stale wedge causes zero crash/restart/budget deltas; one accepted crash per epoch; panic at either hook leaves zero orphan PIDs/watchers and satisfies the manager-loop cleanup invariant; `make gate`, `make race` (plugin/dispatch/cmd/voicegod), `make verify-ldd` unchanged (only Go code touched, no TTS linkage change); isolated `/live-test` stub `crash_marker` scenario still recovers and rejects stale wedges.

## 8. Risks and open questions

- **Client identity through wrappers:** dispatcher passes `SynthClient` (a `clientAdapter` value wrapping `*enginehost.Client`). Any future wrapper that hides the identity must implement `WedgeRestarter` or accept no-op fencing; we choose no legacy fallback for foreign clients to preserve safety. Verify no production path hands a wrapped/foreign client to `streamChunks`.
- **Behavior shift:** legacy `RestartOnWedge` during `HANDSHAKING`/`RESTARTING` used to queue a crash; design makes it a no-op. This matches ADR §2.1 intent but should be called out in changelog/tests; no known client relies on wedge during handshake.
- **Legacy name-only wedge residual risk:** `RestartOnWedge(engine)` cannot prove which generation's stream timed out; a late legacy call arriving while a *new* generation is READY still crashes that live generation (one crash charged, not a multi-generation cascade). In-tree production traffic uses `RestartOnWedgeClient` through `routerAdapter`; out-of-tree callers of the legacy method must be updated or accept this documented limitation. Existing wedge tests (`wedge_test.go`) use legacy while READY and remain valid.
- **Publishing `liveEpoch` to test code:** tests that inspect `p.epoch`/`p.liveEpoch` must take `p.mu.RLock` or use a helper; direct manager-field mutation (existing `TestRecovery_ManagerPanicContainment`) stays manager-goroutine-only or runs before `manage` starts.
- **Staging ownership correctness:** moving `gpClient` ownership into `genEpoch`/single-kill paths touches several kill helpers (`killClientBounded`, `killClientWithDeadline`, `clearDeadClients`, `teardownOnExit`); implementer must ensure exactly-one-kill and no double `killAbandoned` metric. Existing shutdown-race tests are the guard.
- **Test hook surface:** `probeStageHook` is test-only on unexported `enginePlugin` (same pattern as `afterStartCheckHook`); ensure it is nil-checked on hot paths and not used for timing assertions outside `internal/plugin`.
- **Generation wrap:** practically impossible (uint64); document panic-to-terminal rule or guard; do not add complexity.
- **ADR/doc alignment:** amendment A1 should be recorded in ADR-0014 and `docs/decisions.md` by orchestrator; `internal/plugin/protect_test.go` must be adapted from `crashCh` to `selfCrashCh`.
