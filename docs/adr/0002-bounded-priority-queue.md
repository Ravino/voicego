# ADR-0002: Bounded per-triple priority queue, overflow and preemption semantics

- **Status:** Accepted (implemented with Amendment 1; equal-priority `TEXT`/`NOTIFICATION` preemption and BLOCK grouping implemented in v2.8.5 per Amendment 2, 2026-12-25, together with ADR-0009 Amendment 2)
- **Date:** 2026-12-19
- **Deciders:** architect (proposal for orchestrator/owner approval; Amendment 2 decisions from the stock speech-dispatcher Q4 probe)
- **Supersedes:** None
- **Related:** ADR-0001 (output sink ownership and arbiter); ADR-0006 (optional sink device events); ADR-0008 (PAUSE/RESUME worker/queue integration); ADR-0009 (BLOCK grouping; active per Amendment 2, `docs/adr/0009-block-grouping-deferred.md` §7); `docs/reports/2026-12-25-testengineer-speechd-q4-probe.md` and `scripts/probe_speechd_q4.py` (Q4 probe evidence); `docs/reports/2026-12-25-architect-audio-ssip-backlog-analysis.md` §6; `docs/reports/2026-12-19-architect-sink-queue-implementation-contract.md`; `docs/reports/2026-12-19-architect-prior-art-notes.md`; findings F-02, F-05, F-12, F-20 in `docs/reports/2026-12-19-architect-anamnesis.md`.

## 0. Changelog

- 2026-12-19 — Proposed. Fixes the effective queue bound, defines lane priority with aging, overflow behavior, per-triple preemption, STOP/CANCEL interaction, and the 225/701/702/703 ordering contract; records upstream speech-dispatcher `resolve_priorities` evidence and the intentional differences.
- 2026-12-19 — Amendment 1 (§6): `STOP` is active-only and leaves queues intact; `CANCEL` is active + queued and retires the worker. Supersedes the old "STOP/CANCEL effect on queues" bullets and related rows; original text kept below for history.
- 2026-12-20 — Accepted; implementation status recorded. The single bounded queue, aging, per-triple preemption, 225 barrier and scoped STOP/CANCEL (with Amendment 1) landed in `internal/dispatch`; see `docs/ARCHITECTURE_V2.md` "Dispatch queue and ordering status" and `docs/WIRE_DIVERGENCES.md` §3. Equal-priority `TEXT`/`NOTIFICATION` preemption remains gated on `BLOCK` grouping (G7, deferred). File/line anchors in §1 and §6 record the pre-implementation tree when those sections were written; the current implementation is in `internal/dispatch/{arbiter,arbiter_control,triple,dispatch}.go`.
- 2026-12-20 — Amendment note (ADR-0009 / ADR-0008): §2.2's deferral of equal-priority `TEXT`/`NOTIFICATION` preemption stays in force for v2.2; ADR-0009 records the exact target contract for v2.3 (`Request.GroupID`, `BLOCK` gating, group-aware equal-priority preemption) and the required Amendment 2 to lift it. PAUSE/RESUME integration (ADR-0008, scheduled v2.2) adds a per-client pause gate in the worker and `PauseClient`/`ResumeClient`, but does not change the queue bound, lanes, aging, admission/225 ordering, strict-higher preemption, or Amendment 1 STOP/CANCEL semantics; paused active requests still occupy the active slot and remain subject to preemption/cancellation.
- 2026-12-21 — Deferral note (ADR-0009 Amendment 1): §2.2's deferral remains in force **after v2.3**; `BLOCK` grouping and `Request.GroupID` did not land in v2.3, no Amendment 2 was made, and the target contract remains in ADR-0009 §4 for a future release. No queue/preemption semantics in this ADR changed in v2.3.
- 2026-12-25 — Amendment 2 (§7): Q4 closed from the stock speech-dispatcher 0.12.0 probe. Lifts §2.2's deferral for equal-priority `TEXT`/`NOTIFICATION` preemption together with ADR-0009 BLOCK grouping: adopts upstream standalone `TEXT`/`NOTIFICATION` replacement and block-member eviction, emits one `703` per evicted pending victim (documented divergence from stock's silent drop), and adopts stock immediate-cancel for an incoming `NOTIFICATION` while a non-`NOTIFICATION` request is active. Recommends changing the session default priority from `TEXT` to `MESSAGE` (stock parity). Strict-higher `types.Preempts` rules, queue bound, aging, 225 ordering and Amendment 1 STOP/CANCEL remain unchanged.

## 1. Context

### 1.1 The queue is not bounded today

`[server].queue_size` (default 64, `internal/config/types.go:346-348`, wired at `cmd/voicegod/main.go:201`) bounds only the channel cap (`internal/dispatch/dispatch.go:80,365-390`). The worker loop then drains **all** currently buffered requests from `w.ch` into unbounded per-lane slices on every iteration (`internal/dispatch/triple.go:63-65,177-184,939-948`), processes one request, and repeats. A producer that keeps the channel near-empty while synthesis runs grows `lanes` without limit; `ErrQueueFull` almost never fires; memory is unbounded. The design claim in `DESIGN_PHASE1.md:756-772` ("lanes is bounded transitively by the chan; worst case cap(chan)+1") is false because the drain step creates a second, unbounded buffer.

Priority lanes (`internal/types/types.go:13-21`) only reorder what happens to have been drained at the start of a loop; there is no total admission cap, no aging, and `types.Preempts` (`internal/types/types.go:39-63`) is never consulted by production code (only `internal/types/types_test.go:59-108`). `DESIGN_PHASE1.md:774-782` already decided per-triple preemption scope and no cross-handle preemption.

### 1.2 Message-ID and reply ordering

`SPEAK` replies `225 OK MESSAGE QUEUED` after `Dispatcher.Enqueue` returns (`internal/server/session.go:1152-1203`, reply at `:1201`; `CHAR`/`KEY`/`SOUND_ICON` at `:846`). The worker is woken inside `Enqueue` and can emit `701 BEGIN`, `702 END`, `703 CANCELLED`, or `OnError` into the same FIFO writer channel before the session enqueues `225`. That violates the client contract that the command reply precedes asynchronous events for the same message ID.

### 1.3 STOP/CANCEL and upstream prior art

- Voicego currently ignores STOP/CANCEL scope (`internal/server/session.go:847-872`): `STOP` always cancels self; `CANCEL` treats any non-`all`/`self` token as self. `Dispatcher.CancelMessage` exists (`internal/dispatch/dispatch.go:446-458`, `triple.go:130-142,774-781,955-957`) but no SSIP path feeds it.
- Upstream speech-dispatcher master (commit `687292c`, 2026-12-18; copied analysis in `docs/reports/2026-12-19-architect-prior-art-notes.md`) uses five global priority queues (`src/server/server.c:150-196`) and calls `resolve_priorities(priority)` on insertion (`server.c:191-195`):
  - `IMPORTANT`: `output_stop()` if something else is speaking; clears queued `NOTIFICATION` and `PROGRESS` only (`src/server/speaking.c:1063-1074`); queued `MESSAGE`/`TEXT` remain queued.
  - `MESSAGE`: stops active non-`IMPORTANT`/non-`MESSAGE` output; clears queued `TEXT`, `NOTIFICATION`, `PROGRESS` (`speaking.c:1076-1084`).
  - `TEXT`: `stop_priority_except_first(TEXT)` keeps only the newest plain `TEXT` message or all messages of the newest `BLOCK BEGIN` group (`reparted`/`inside_block`, `src/server/parse.c:185,1093-1110`, `speaking.c:1013-1061`), stops active `TEXT` if its group differs; clears `NOTIFICATION` and `PROGRESS`.
  - `NOTIFICATION`: `stop_priority_except_first(NOTIFICATION)`; clears queue if speaking current is lower/other (`speaking.c:1086-1091`).
  - `PROGRESS`: keeps only the last queued `PROGRESS`, clears `NOTIFICATION` (`speaking.c:1093-1113`).
  - Dequeue selects the highest non-empty priority queue, FIFO within it (`speaking.c:1115-1140`).
  - `STOP`/`CANCEL` take `all`, `self`, or a numeric **client UID** (not a message id): `src/server/parse.c:696-763`; `CANCEL <uid>` cancels that client's active and queued messages (`speaking.c:602-608,978-987`), `CANCEL ALL` stops output and clears all queues (`speaking.c:610-620`). Client library uses `CANCEL SELF`/`CANCEL ALL`/`CANCEL <uid>` (`src/api/c/libspeechd.c:935-949`).
- Voicego's `types.Preempts` table is a simplified reading and differs from upstream master in two rows: upstream `MESSAGE` also preempts `TEXT`; upstream `IMPORTANT` does not clear queued `MESSAGE`/`TEXT` (it only stops the active message and clears `NOTIFICATION`/`PROGRESS`). Equal-priority `TEXT`/`NOTIFICATION` preemption upstream is group-aware via `BLOCK`/`reparted`. Voicego currently implements `BLOCK` as an ack-only no-op (`internal/server/session.go:884-885`).

### 1.4 Constraints and scope

- Triple = `(ClientID, Engine, Voice)` (`internal/dispatch/dispatch.go:44-48`). Different triples are independent workers and may synthesise concurrently; output contention is arbitrated separately by the output arbiter (ADR-0001).
- STOP/CANCEL must remain non-blocking for the session read loop; EventSink callbacks must not block (`internal/dispatch/dispatch.go:92-102`).
- Queue depth is a user-visible backpressure contract: overflow must be an explicit synchronous error, never a silent drop.
- Go toolchain is 1.26.12 as of 2026-12-20 (1.24.4 when this ADR was written); `testing/synctest` is available (see `docs/reports/2026-12-19-architect-go-upgrade-window.md`).

## 2. Decision

### 2.1 Bounded total queue per triple (Sprint 1)

- **One queue, one bound.** The pending set of a triple is the five lane slices themselves; the inbound bounded channel is removed. `pending = sum(len(lane[i])) <= QueueSize` (default 64; configure validation range 1..1024, 0 means default). The single in-flight request is not counted; resident requests <= `QueueSize + 1`. No operation drains a bounded buffer into an unbounded one.
- **Ownership and lock.** Each worker has one state mutex guarding `lanes`, `pending`, admission sequence numbers, active request metadata (message ID, priority, cancel func), and the retirement flag. `Enqueue` admission and worker pop both take this mutex; a wakeup signal (buffer-1 channel or condition variable) wakes the worker. `Dispatcher.mu` is the outer lock; global order is `Dispatcher.mu -> worker.stateMu` (never reverse). Worker processing runs without `stateMu` held.
- **Admission.** `Enqueue` is non-blocking with respect to capacity (no wait for space). If `pending < QueueSize`, append to the request's declared lane under `stateMu`, assign a monotonic per-worker admission sequence, then perform the 225 callback barrier (2.4), then wake the worker. If full -> `ErrQueueFull` with no side effects.
- **Overflow semantics.** `ErrQueueFull` is returned synchronously; the session replies `502 ERR QUEUE FULL` (existing wire at `session.go:1171-1192`), emits no `225`, clears active tracking, logs and increments a `queue_full_total{triple,priority}` counter. Existing pending work is never dropped to make room, except explicit preemption below. The code stays 502 for v2; a distinct code/flag is a wire-conformance decision for later, recorded in `WIRE_DIVERGENCES.md`.
- **Lane selection and FIFO.** Five lanes indexed `Priority-1` (IMPORTANT=0 ... PROGRESS=4); out-of-range priorities map to the lowest lane as today. Within an effective lane, selection is FIFO by admission sequence.
- **Aging (bounded starvation).** A pending request's effective lane is `max(0, declaredLane - floor(residence / agingStep))`, `agingStep = 5s` (constant in Sprint 1, injectable clock for tests; no config knob yet). Selection picks the lowest effective lane index, tie-break oldest admission sequence. Aging affects dequeue selection only and never changes declared priority for preemption or wire events. Worst-case residence before reaching lane 0 is at most 4 * 5s = 20s plus time spent waiting for the active utterance/queue; once in lane 0 its sequence number (oldest) protects it against newer arrivals in lane 0. Document that an active utterance is not interrupted by aging (only by preemption rules).
- **Retirement/idle.** Idle TTL exit and `CancelClient` retirement take `Dispatcher.mu` write lock then `stateMu`, mark `alive=false`, remove from the worker map, then drain pending with `703` / cancel active. An `Enqueue` racing retirement sees `!alive` under the same order and respawns a fresh worker. Requests arriving after STOP therefore go to a fresh worker and are not cancelled by the STOP that preceded them.

### 2.2 Preemption semantics (Sprint 1)

- **Scope.** Preemption is per triple only (same `ClientID`, `Engine`, `Voice`), matching `DESIGN_PHASE1.md:774-782`. Cross-triple effects happen only at the output arbiter as device-lease ordering/preemption (ADR-0001). Voicego intentionally does not adopt upstream's single global queue across clients in Sprint 1; document in `WIRE_DIVERGENCES.md` when implemented.
- **Predicate.** The dispatcher applies preemption only for strictly higher priority classes:
  `ShouldPreempt(new, cur) = new.Priority < cur.Priority && types.Preempts(new.Priority, cur.Priority)`.
  The `types.Preempts` equal-priority rows (`TEXT` vs `TEXT`, `NOTIFICATION` vs `NOTIFICATION`) are **not** applied in the dispatcher until `BLOCK BEGIN/END` group IDs (`reparted` equivalent) are implemented (still deferred after v2.3 per ADR-0009 Amendment 1; not implemented in v2.2 or v2.3). Applying them without grouping would make a client's pipelined `SPEAK`s cancel each other (703), breaking normal continuous speech. `types.Preempts` itself remains unchanged for now; the dispatcher rule is documented at the call site.
- **Queued preemption on admission.** When request `N` is accepted, pending requests `Q` in the same triple with `ShouldPreempt(N, Q)` are removed and receive exactly one terminal `703 CANCELLED` (no `701`), emitted after releasing `stateMu` (EventSink callbacks must not run under the queue lock). If the queue is full, admission computes the preemptible set first: if `pending - len(preemptible) < QueueSize` the admission succeeds and removes them; otherwise `ErrQueueFull` is returned with no removals and no events. This lets an `IMPORTANT` request enter a full queue by replacing lower-priority pending work without dropping existing work on failure.
- **Active preemption.** If the triple's active request `A` satisfies `ShouldPreempt(N, A)`, admission (or a later check if `N` was already pending) cancels `A`'s request context through the active fast path under `stateMu`. `A` unwinds through the normal cancel path: plugin `Cancel` RPC, terminal sink `Cancel` (drops residual audio, per ADR-0001), exactly one `703 CANCELLED`; the worker then pops the highest pending request (`N` or another). If `A` completes normally before observing cancellation, it emits `702 END` and `N` runs next; a message ID never receives two terminal events. Preemption of the active request is best-effort at that race boundary.
- **No preemption by aging or by equal priority.** Only declared priority decides preemption.
- **Upstream discrepancies to resolve later.** Two differences from upstream master are recorded but not changed in Sprint 1: upstream `MESSAGE` also preempts `TEXT`, and upstream `IMPORTANT` does not clear queued `MESSAGE`/`TEXT`. `types.Preempts` remains the Sprint 1 contract. The SSIP conformance wave should run a conformance probe against stock speech-dispatcher/libspeechd and either align `types.Preempts` (with tests) or document the divergence in `WIRE_DIVERGENCES.md`. This is a semantics choice best settled by a client probe, not an implementation bake-off; if the owner wants to compete scheduling policies, measure `IMPORTANT` latency, starvation bound, queue-full rate and memory on stub workloads.

### 2.3 STOP / CANCEL and message IDs

- **Message IDs.** `MessageID` is assigned before admission and sent in `225`; it is the correlation key for `700`/`701`/`702`/`703`/5xx events. Active tracking (`markActive` before `Enqueue`, clear on synchronous admission error) remains.
- **SSIP scopes (Sprint 1 conformance).** Follow upstream grammar: `STOP`/`CANCEL` take `self`, `all`, or a numeric **client UID** (not a message ID); `CANCEL <uid>` cancels that client's active and queued messages; `CANCEL ALL`/`STOP ALL` affect all clients; `self` affects the requesting client; invalid tokens return the SSIP parameter error; numeric <= 0 is an id-not-exist error. Implement this in the session and add a `Dispatcher.CancelAll` (or equivalent) as needed. `Dispatcher.CancelMessage(clientID, msgID)` stays an internal primitive for tests/preemption helpers; it must never be wired to an SSIP numeric argument as a message id.
- **STOP/CANCEL effect on queues.**
  - Queued requests of the target client(s): removed under `stateMu`, each gets exactly one `703`.
  - Active request of the target client(s): request context cancelled; worker runs terminal sink `Cancel` (residual drop) and emits exactly one `703` (unless it already emitted a terminal event).
  - Retired workers are not reused; subsequent `SPEAK` spawns a fresh worker.
  - Cancel/stop is non-blocking for the session and safe against concurrent preemption/admission: removal is atomic under `stateMu`; only the remover emits `703`, so a message cannot be both preempted and cancelled.
  - Client disconnect/`cleanup` uses the same cancel-client path.
- **Interaction with preemption.** A queued request removed by preemption emits `703`; a later `CANCEL <uid>` finds nothing for that id and emits nothing further. An active request cancelled by preemption is observable as `703`; `CANCEL <uid>` afterwards is a no-op for that id. `CANCEL` during output arbitration cancels the request context; the worker and the output arbiter coordinate terminal `Cancel` without duplicate events (arbiter never emits SSIP events).

### 2.4 225 / 700 / 701 / 702 / 703 ordering contract

Per message ID, the session writer is FIFO (`internal/server/session.go:599-691`). The following invariants must hold for every accepted message:

1. **225 barrier.** `225 OK MESSAGE QUEUED <msg_id>` (command reply) is enqueued to the session writer **before** any asynchronous event for that message ID can be enqueued. Implementation: `Dispatcher.Enqueue(ctx, req, onAdmitted func()) error` invokes `onAdmitted` under the admission lock after capacity/preemption checks succeed and after the request is in the lane, but before the worker is woken and before the lock is released; the session's callback enqueues `225`. The callback must be non-blocking and must not call back into the dispatcher; panics are recovered. On admission failure the callback is not called and the session emits the synchronous error (`502`). This preserves failure semantics (queue full -> no 225) and closes the overtake race without sleeping or waiting.
2. **No events before admission.** No `70x`/5xx event for a message ID may be emitted before its `225`.
3. **Utterance event order.** For a message that starts: at most one `701 BEGIN`, then zero or more `700 INDEX_MARK` in engine chunk order, then exactly one terminal event: `702 END` on clean completion, `703 CANCELLED` on cancel/preemption/stop, or a 5xx error (`502`/`503`) on failure. An empty utterance emits `701` then `702`.
4. **Cancelled-before-start.** A request cancelled or preempted while queued emits `703` only (no `701`). A request cancelled after `701` but before terminal emits `703` (not `702`). If cancellation races clean completion before the terminal transition is taken, the winner emits its single terminal; the loser must not emit.
5. **No events after terminal.** Once a message ID is terminal, `session.takeActive`/request state ensures later callbacks for that ID are dropped.
6. **Dropped frames.** Existing writer-queue overflow drop accounting (`session.go:635-691`) is unchanged; the ordering invariants apply to frames that are enqueued. A dropped 225 followed by a delivered 701 is a known writer-saturation limitation; export counters and design a critical/non-droppable reply policy in the observability/backpressure work.

## 3. Alternatives considered

- **Keep channel + lanes, fix by capping lanes only.** Rejected: producers still race the drain step; the bound is split across two structures (double counting or lost capacity), and priority admission still cannot evict preemptible pending work atomically. Also keeps the cancel channel as a second queue. One mutex-protected lane queue is simpler to reason about and test.
- **Bound = QueueSize including the in-flight request.** Rejected: makes capacity depend on whether a worker happens to be busy (a queue of 64 would admit 63 when idle, 64 when active); confusing for configuration and tests. The in-flight request is already bounded at 1; pending <= QueueSize gives a hard resident bound of QueueSize+1.
- **Blocking enqueue up to a timeout.** Rejected for Sprint 1: SSIP session read loops must not block on a hot triple; current contract returns `ErrQueueFull` immediately. A configurable enqueue wait could be added additively later if measurements justify it.
- **Strict priority without aging.** Rejected: continuous higher-priority traffic starves lower lanes indefinitely; accessibility notifications/progress could be lost silently (they would remain queued until cancellation). Aging adds a deterministic promotion rule with a small, testable cost.
- **Full upstream global preemption across all clients/voices.** Rejected for Sprint 1: voicego triples are independent workers (`DESIGN_PHASE1.md:774-782`), and cross-client/voice cancellation would be a major behavioural change without client evidence. Cross-triple ordering only exists where the shared device forces it (ADR-0001). Revisit with client probes if Orca/`spd-say` compatibility demands global semantics.
- **Implement equal-priority self-preemption immediately.** Rejected: without `BLOCK` group IDs this cancels sequentially queued `TEXT` utterances and breaks continuous speech; it is contingent on the BLOCK conformance work.
- **Remove `types.Preempts` / leave unused.** Rejected: the table is a documented contract with tests and is the basis for the strict-higher rule; keep it, document the dispatcher predicate and the upstream deltas, and reconcile in conformance testing.
- **Keep the current post-Enqueue 225 emission and delay worker start with a timer/lock.** Rejected: fragile, adds latency or a per-request barrier; the admission callback is exact and free.

## 4. Consequences

### Positive

- Effective per-triple pending memory is hard-bounded by `QueueSize`; the flood path returns `502 ERR QUEUE FULL` as documented instead of growing memory.
- Priority is enforced at admission and selection, with a bounded starvation guarantee via aging.
- STOP/CANCEL/preemption are uniform, race-safe, non-blocking from the session, and produce exactly one terminal event per message.
- `225` is guaranteed to precede `701`/`702`/`703`/5xx for the same message ID; clients waiting for the queued reply never see an event for an unknown id.
- Removes the extra `cancelMsgCh` queue and the worker's drain loop; fewer moving parts and easier `synctest` coverage.

### Costs and trade-offs

- Admissions and cancels serialise on the per-worker mutex; a cancel scan is O(QueueSize) (bounded, default 64). Hot-triple enqueue latency must be benchmarked (target remains <= ~10 µs; allocation-free enqueue is a separate perf goal).
- Aging uses wall-clock residence; tests need an injectable clock or `synctest` (after Go upgrade). Aging can reorder a lower-priority request ahead of newer higher-priority ones after promotion — intended, documented.
- Preemption of the active utterance adds a cancel round-trip (plugin Cancel RPC + sink Cancel) before the higher-priority request begins; cancel-to-silence latency depends on backend cancellation responsiveness (JACK `submit` and ALSA fixes in Sprint 0).
- Upstream priority parity is incomplete by design in Sprint 1 (per-triple scope, strict-higher only, no BLOCK grouping, `MESSAGE`-vs-`TEXT` delta); must be documented in `WIRE_DIVERGENCES.md` and validated against clients.
- Queue-full wire code remains generic 502 alongside internal errors; observability must distinguish `ERR QUEUE FULL` in logs/metrics.

### Failure modes summary

| Situation | Behavior |
|---|---|
| Pending == QueueSize, new non-preempting request | `ErrQueueFull`; synchronous `502 ERR QUEUE FULL`; no 225, no queued item dropped |
| Pending == QueueSize, new request preempts some pending | Preempted pending removed + `703`; new admitted (net pending <= QueueSize) |
| Pending full of same/higher priority | `ErrQueueFull`, zero side effects |
| New request preempts active request | Active ctx cancelled -> terminal sink Cancel -> `703`; new runs next; if active completed first -> `702`, new runs next |
| STOP/CANCEL self/uid/all | Target queued -> `703` each; active ctx cancelled -> `703`; worker retired; post-STOP requests use fresh worker |
| Cancel while waiting on output arbiter | Request ctx cancelled -> worker emits `703`; arbiter never touched/starts sink for it |
| Worker panic | Panic contained per request (`processProtected`); request gets 5xx terminal; pending drained with `703` on exit (existing semantics) |
| Shutdown | Acceptance gate closed; pending drained `703`; active cancelled (terminal per rules); workers joined under shutdown phase budget |
| 225 callback panic | Recovered; admission result still returns; event log/metric; request remains admitted (session callback is trivial) |

## 5. Metrics / how to validate

No bake-off is recommended for the core queue fix: bounded single-mutex lanes + aging + strict-higher preemption follow from the constraints. The contested part (upstream global/equal-priority/`BLOCK` semantics) should be settled by a small client-conformance probe against stock speech-dispatcher/libspeechd with measurable outcomes (per-verb event order, 703 ratios, unsolicited 5xx handling, BLOCK grouping); if the owner wants competing schedulers, compare `IMPORTANT` latency, starvation bound, queue-full rate and peak pending memory on stub workloads.

Tests that must exist:

1. **Bound property:** block the worker with a slow stub engine/sink; enqueue `QueueSize` requests accepted, next returns `ErrQueueFull`; randomized concurrent Enqueue/worker pop property test asserts `pending <= QueueSize` always and never exceeds resident `QueueSize+1`; verify no channel-drain bypass (remove/rename `drainInboundNonBlocking`).
2. **Priority and FIFO:** fill lanes in reverse order while worker is blocked; release; assert dequeue order IMPORTANT -> MESSAGE -> TEXT -> NOTIFICATION -> PROGRESS and FIFO within each lane.
3. **Aging:** with fake clock/`synctest`, continuous higher-priority admissions do not starve a low-priority request past the documented bound; promotion never changes `ShouldPreempt`.
4. **Queued preemption:** higher-priority admission removes only preempted lanes, emits exactly one `703` each, keeps others; full-queue admission with preemptible entries succeeds; full queue without preemptible entries fails with zero side effects; no EventSink callback runs under `stateMu`.
5. **Active preemption:** same-triple IMPORTANT cancels active TEXT -> one `703` + sink `Cancel`, new runs next; same-priority TEXT does not preempt active TEXT; active completing concurrently wins with `702`, new runs next; cancel/preempt race produces exactly one terminal.
6. **STOP/CANCEL wire semantics:** `STOP`/`CANCEL` `self`, numeric client UID, `all`, invalid token; queued vs active vs unknown; post-STOP SPEAK runs on fresh worker; `CANCEL <uid>` never interprets the number as a message id; concurrent SPEAK/CANCEL/STOP under `-race`.
7. **225 ordering:** stress test with a fast stub engine; assert for every msg ID on the wire `225` precedes `701`/`702`/`703`/5xx; `701 < 700* < terminal`; exactly one terminal; no event after terminal; queue-full path emits `502` with no `225`; empty utterance `701`+`702`; cancel-while-queued `703` with no `701`.
8. **Drain/preemption residual:** preempted/cancelled utterance never emits `702`; sink `Cancel` runs before next utterance's first `Write` (coupled with ADR-0001 tests).
9. **Metrics/counters:** `queue_full_total`, pending gauges per lane, `preemptions_total{by,of}`, `cancelled_queued`, `cancelled_active`, aging promotions; `/metrics` exposure in the observability task.
10. **Benchmarks:** enqueue latency/allocations with QueueSize 64 (hot path target <= ~10 µs, zero alloc stretch), cancel-scan cost, and IMPORTANT admission latency under full queue; compare before/after via `make bench`/benchstat baselines.

## 6. Amendment 1 (2026-12-19): STOP is active-only; CANCEL is active + queued

**Status:** amends §2.1 (retirement bullet), §2.3 (STOP/CANCEL effect on queues), §2.4 rule 4 (STOP wording), and §4 failure-mode table; original sections stay for history and this section wins on conflict. Inputs: upstream speech-dispatcher `src/server/parse.c:696-763` and `speaking.c:505-620,968-987`; conformance contract G8/§4.1 in `docs/reports/2026-12-19-architect-ssip-conformance-contract.md:647-709,1104-1110`; reviewer risk note in `docs/reports/2026-12-19-reviewer-arbiter-queue.md:336-341`.

Current code implements STOP == CANCEL: `session.go:868-891` routes both to `cancelScope` (`session.go:956-965`), which calls `CancelClient`/`CancelAll` (`dispatch.go:502-531`); those call `tripleWorker.retire` (`triple.go:217-254`), cancelling active, draining lanes with `703`, and retiring the worker. This amendment splits the semantics; `STOP` must never drain lanes or retire a worker.

### 6.1 Request states: what STOP and CANCEL target

A triple worker `(ClientID, Engine, Voice)` (`dispatch.go:44-48`, `triple.go:40-66`) has **one active request** (`w.active`, installed under `stateMu` by `popNextActive` at `triple.go:169-206`, cleared by `finishActive` at `triple.go:210-215`) and zero or more **queued** requests in `w.lanes` (`triple.go:26-31,111-164`). "Active" is defined by `w.active != nil`, **not** by whether `701 BEGIN` was emitted.

| Request state | Code anchor | `STOP` | `CANCEL` |
|---|---|---|---|
| **Queued** in a priority lane (admitted, `225` already queued, not popped) | `w.lanes`, `triple.go:111-164`, `dispatch.go:386-453` | Untouched: stays in lane, remains ordered, runs later (then `701`/`702`) | Removed under `stateMu`; exactly one `703 CANCELED`, no `701` (`safeOnCancel` after unlock, `triple.go:235-253`); never touches engine/sink |
| **Active, pre-gate** (popped, before engine contact; empty-text check or `processSegment` entry) | `triple.go:459-470`, `triple.go:508-517` | `active.cancel()` -> `703` only, no `Synthesize`, no `701` | Same |
| **Active, engine-gate wait** | `triple.go:546`, `dispatch.go:705-748` | `active.cancel()` -> `703` without calling `Synthesize` or owning the gate | Same |
| **Active, in-flight** (`Synthesize` open, streaming, drain; lease held) | `triple.go:593`, `triple.go:826-1071`, `triple.go:676-690` | Stream/ctx cancel -> worker emits `703`; plugin fire-and-forget `Cancel` (`triple.go:639,775-799`); residual lease `Cancel` per §6.4 | Same |
| **Active, lease wait** (blocked in arbiter `Acquire`) | `triple.go:1024-1038,1076-1113`; `arbiter.go:388-442` | `active.cancel()`; `Acquire` withdraws waiter/returns ctx error; no sink `Write`; `703` | Same |
| **Terminal** (`702 END`, `703 CANCELED`, or failure 5xx already emitted) | `session.go:2028-2051,2121-2128` (`takeActive`) | No-op for that message id; no second terminal | No-op for that message id |

Rules:

- **Admitted but not yet started.** A request is admitted when its `225` is queued by the admission callback under `stateMu` (`dispatch.go:432`, `session.go:1508-1512`). Until the worker pops it into `w.active`, it is **queued**: `STOP` leaves it alone and it runs later; `CANCEL` removes it with `703` only (no `701`). Once popped it is **active** even with no chunk/`701` yet (pre-gate, gate wait, lease wait): both `STOP` and `CANCEL` cancel it with `703` only, no `701`. A request that already emitted `701` and is cancelled before terminal emits `703`, never `702`; if it already emitted `702`, that terminal stands, no `703`.
- **STOP leaves the queue and worker intact.** `StopClient`/`StopAll` only cancels matching workers' current `w.active`; they do not touch `w.lanes`, `w.pending`, `retired`, `alive`, `quit`, or the `d.workers` map. A `SPEAK` after `STOP` is admitted to the **same worker** behind surviving queued work (overrides the §2.1 `STOP -> fresh worker` sentence). If `w.active == nil` or no worker matches, `STOP` is a successful no-op (no events).
- **CANCEL retires as today.** `CancelClient`/`CancelAll` keep the existing `retire` path (`triple.go:217-254`): under `d.mu -> stateMu`, set `retired`/`alive=false`, remove from `d.workers`, drain lanes (`703` each), cancel active, close `quit`; a `SPEAK` after `CANCEL` spawns a fresh worker (`dispatch.go:416-452,472-495`). Disconnect `cleanup` (`session.go:778-781`) and `Shutdown` (`dispatch.go:559-579`) keep CANCEL semantics.
- **Locking/linearization.** Preserve the global order `Dispatcher.mu -> worker.stateMu` (§2.1): snapshot matching workers under `d.mu.RLock`, release, then per worker take `stateMu` and call `w.active.cancel()` iff non-nil. Never take `d.mu` while holding `stateMu`. Each worker linearizes `STOP` at its `stateMu` acquisition; a request popped after that survives. `STOP all` is not globally atomic across triples (another worker may pop/start next work concurrently). Concurrent `STOP`, `CANCEL`, and preemption share one terminal transition per message.

### 6.2 Scopes, replies, and terminal events

- **Grammar/replies unchanged** (`parseCancelScope`, `session.go:924-954`; `CancelNoOp` test `session_test.go:889-916`): `STOP`/`CANCEL` accept optional `self` (default, including missing arg), `all`, or a positive decimal **client UID** (never a message id). Non-integer token -> `410 ERR INVALID PARAM` (legacy; canonical `514` under C-1); numeric `<= 0` -> `406 ERR ID DOESNT EXIST`; unknown positive UID -> success no-op. Replies: `210 OK STOPPED` for `STOP`, `213 OK CANCELED` for `CANCEL`.
- **Scope selection:** `self` = `Triple.ClientID == s.id`; `<uid>` = `Triple.ClientID == uid`; `all` = every worker in `d.workers`. Scope covers all engines/voices (all triples) of the target client(s), targeting each matching worker's single active request. Unknown UID emits no events. When PAUSE lands (G9), `STOP`/`CANCEL` clear the target's pause gate; `STOP` still leaves pending work queued.
- **Reply vs events:** the reply is queued immediately after the synchronous cancel/stop trigger returns; `703` frames for active requests are emitted asynchronously by workers and for queued CANCEL removals by the cancel path (e.g. `retire` emits before returning, `triple.go:251-253`). Therefore `210`/`213` and `703` may appear in either order on the wire, and cross-message order between queued `703`s and active `703`s is unspecified (see `TestServer_AllScopes`, `ordering_scope_test.go:401-486`, and MF-1 in the reviewer report). Only per-message ordering is guaranteed.
- **Terminal event:** cancelled requests always use `703 CANCELED` (never `702`). Once notification gating (C-6/G1) lands, `703` delivery follows the message's snapshot `Notify.Cancel` bit (default off); the failure safety exception does not apply to cancellation. A cancellation racing a failure emits one terminal only: if failure wins, existing `OnError` mapping (text `703`, binary id-carrying 5xx) is that terminal (`session.go:2064-2081`).

### 6.3 Ordering with 225/701/702 and interaction with preemption

- **225 barrier unchanged:** `225` is enqueued under `stateMu` before the worker is woken (`dispatch.go:386-453`, `session.go:1508-1512`); every `701`/`702`/`703`/5xx for an admitted message follows its `225`. A message that failed admission has no `225` and receives no `703` from STOP/CANCEL. Writer-drop caveat remains §2.4(6).
- **701/702:** `701` is emitted at first chunk or empty utterance (`triple.go:467,997,1013-1022`). The cancellation checks before gate/lease/`701` (`triple.go:463,511,556,978`) guarantee cancelled-before-start yields `703` only. After `701`, cancellation yields exactly one `703` and suppresses `702` (post-drain check `triple.go:672-703`); a clean `702` already emitted is never followed by `703`. Extend the exactly-one-terminal race pattern (`queue_flow_test.go:354`) to STOP/CANCEL.
- **Preemption:** queued preemption (§2.2) already removes pending victims with `703` only (`triple.go:125-141`, `dispatch.go:446-448`); those ids are then no-ops for STOP/CANCEL. Active preemption cancels `w.active.cancel()` (`triple.go:153-156`), the same primitive as STOP; a later STOP/CANCEL for that id is a no-op and both races yield one `703`. Preemption never retires a worker; STOP cancels only the active request visible at its `stateMu` snapshot, so a newly admitted higher-priority request that becomes active later is not cancelled retroactively.

### 6.4 Output arbiter lease and residual cancel

- **Stopped/cancelled active with lease:** ctx/preempt cancellation makes the stream loop return `streamCancelled` (`triple.go:918-933,1039-1048`); worker emits `703`, sends fire-and-forget plugin `Cancel`, and unless the lease was already arbiter-preempted runs terminal `lease.Cancel` with `residualCancelTimeout` (`triple.go:645-647,723-732`) so residual audio is dropped before the next `Write` (ADR-0001). If arbiter device preemption closed `lease.Preempted()` first (`triple.go:711-721`), the arbiter owns the residual `Cancel` before the next lease and the worker skips its own; still exactly one `703`, and the arbiter never emits SSIP events.
- **Stopped/cancelled while waiting for lease:** `Acquire` observes ctx cancellation (`arbiter.go:420-438`), abandons the waiter; if a grant raced, the lease is released without `Write` (`arbiter.go:413-418`); worker emits `703`, sink untouched. Requests removed from a queue by `CANCEL` never reach the arbiter.
- **Preemption/lease races:** STOP/CANCEL only cancel the request context; they do not directly call arbiter preemption or close leases. All residual teardown stays on the worker/arbiter rules above.

### 6.5 Implementation checklist (code and tests to update)

1. Split dispatcher API: add `StopClient(clientID)` / `StopAll()` (active-only, non-retiring, under `stateMu`, no 703 emitted by caller); keep `CancelClient` / `CancelAll` retiring; keep `CancelMessage(clientID,msgID)` internal-only. Route `session.go:868-891` STOP to `Stop*`, CANCEL to `Cancel*` (split `cancelScope`).
2. Make the engine-gate barrier wait context-aware so a gate-wait active request cancelled by STOP/CANCEL emits `703` promptly without waiting for the current gate holder (current gap: `g.mu.Lock()` at `dispatch.go:733`; `TestServer_CancelNumericIsClientUID` currently releases the gate to observe c1's `703`, `ordering_scope_test.go:316-399`). Cancelling a waiter must not cancel the healthy gate owner (`dispatch.go:714-725`).
3. Update tests that encode old STOP==CANCEL: `TestServer_StopSelfThenSpeakFreshWorker` (`ordering_scope_test.go:488-552`) and the STOP-labelled `CancelClient` tests in `stop_speak_test.go:60-200` (keep them as CANCEL tests; add STOP counterparts); adjust `TestServer_AllScopes` (`ordering_scope_test.go:401-486`) for STOP ALL not draining queues. Add coverage: STOP self/uid/all active-only leaves queued second message running (701/702); STOP with queued-only is no-op; STOP active at pre-gate, gate wait, lease wait, in-flight -> 703 no 701; STOP between 701 and terminal -> 703 not 702; STOP vs 702 race exactly one terminal; post-STOP SPEAK queues on same worker behind pending; CANCEL drains and retires; STOP/CANCEL race; 703 after 225; unknown UID no-op.
4. Docs outside this ADR: update `docs/WIRE_DIVERGENCES.md:118-138,189-193` and `SSIP_VERBS.md:48,140-143` to drop the provisional "STOP same as CANCEL" note, and update `session.go:879,891` comments/metrics labels.

## 7. Amendment 2 (2026-12-25): Q4 closed — equal-priority preemption and BLOCK grouping active

**Status:** amends §2.2 (replaces the strict-higher-only predicate and removes the equal-priority deferral), §3 alternatives that assumed deferral, and the changelog/related deferral notes. §2.1 (bound, lanes, aging), §2.3, §2.4 (225/701/702/703 ordering) and §6 (STOP/CANCEL Amendment 1) remain in force. Companion: ADR-0009 Amendment 2 (`docs/adr/0009-block-grouping-deferred.md` §7) carries the finalized BLOCK session/gating contract. Evidence: stock `speech-dispatcher 0.12.0-5` probe run on 2026-12-25 (`docs/reports/2026-12-25-testengineer-speechd-q4-probe.md`; script `scripts/probe_speechd_q4.py`) and the prior backlog analysis (`docs/reports/2026-12-25-architect-audio-ssip-backlog-analysis.md` §6).

### 7.1 Q4 answer: adopt upstream standalone `TEXT` self-preemption (Option A)

The probe directly observed on stock 0.12.0 (`sd_dummy`, ALSA `null`):

- `SET self PRIORITY text`; `SPEAK m1` active, then `SPEAK m2`: `225-2`, `703` for active `m1`, `701 BEGIN` for `m2` (repeat for `m3`).
- Active `MESSAGE q1`, pending `TEXT t1`, then `SPEAK t2`: `t1` gets `703` on arrival of `t2`; `t2` stays pending; `STOP self` -> `703 q1` + `701 t2`.
- Stock compiled default priority is `MESSAGE` (2): two pipelined `SPEAK`s without `SET PRIORITY` queue normally, no cancellation.
- Active `NOTIFICATION n1`, then `SPEAK n2`: `703 n1` + `701 n2`; active `MESSAGE`/`TEXT` + incoming `NOTIFICATION`: the incoming notification itself gets `703` immediately and nothing queues.
- Same-block members coexist; a new standalone `TEXT` evicts block pending members and the block active message; a new block member evicts active different-gid speech; block-member admission in stock silently drops different-gid pending victims (quirk settled in §7.4).

**Decision: adopt Option A** — standalone `TEXT`/`NOTIFICATION` self-preemption together with BLOCK grouping (do not implement block-immunity-only). Confidence: high for the rule itself; the edge event details are fixed below.

### 7.2 Equal-priority admission rules (`TEXT` and `NOTIFICATION` only)

Implemented in `tripleWorker.admitLocked` under `worker.stateMu` (`internal/dispatch/triple.go:140-192`), replacing/extending `shouldPreempt` (`internal/dispatch/triple.go:124-129`):

| New request at priority P | Pending at P | Active at P | Other priorities |
|---|---|---|---|
| Standalone `TEXT`/`NOTIFICATION` (`GroupID == 0`) | Remove **all** pending at P (standalone and block members); one `703` each | Cancel active at P regardless of its `GroupID` (`703`; residual-cancel rules §6.4) | Present for P, then strict-higher rules only |
| Block member `TEXT`/`NOTIFICATION` (`GroupID != 0`) | Keep pending with the **same** `GroupID` (FIFO); remove pending with a different `GroupID`, including standalone `0`; one `703` each | Keep active if same `GroupID`; cancel if different `GroupID` (`703`) | Present for P, then strict-higher rules only |

Rules:

- **Scope of equal-priority rule:** only `PriorityText` and `PriorityNotification`. Same-priority `MESSAGE`, `IMPORTANT` and `PROGRESS` are not evicted by this rule (equal-priority `MESSAGE` does not self-preempt, matching stock and Orca; upstream PROGRESS "keep last" remains out of scope).
- **Strict higher priority unchanged:** `new.Priority < cur.Priority && types.Preempts(new.Priority, cur.Priority)` for pending and active (`triple.go:124-129`). Block membership does not alter strict-higher rules. (Probe-confirmed upstream deltas in `types.Preempts` are not adopted here; see §7.7.)
- **Same-group members never evict each other** and remain FIFO by admission sequence within the lane/group.
- **Allocation/capacity:** compute the eviction set before the `QueueSize` check; a full queue admits the new request if `pending - len(evicted) < QueueSize`, otherwise `ErrQueueFull` with zero removals/events. Removing victims and admission are atomic under `stateMu`; no `EventSink` call runs under the lock; emit victim `703`s after unlock before waking the worker, as the existing preemption path does (`internal/dispatch/dispatch.go:685-705`).
- **Event contract:** each evicted pending victim receives exactly one terminal `703 CANCELED` (no `701`), gated by its snapshot `Notify.Cancel` (`internal/server/session.go:2999-3009`; unsubscribed -> no wire event). An evicted active victim follows the existing `active.cancel()` path and emits one terminal (`703`, or `702` if clean completion won the race) plus residual sink `Cancel` per §6.4. Never two terminals; a removed id is a no-op for later STOP/CANCEL.
- **Scope:** per triple `(ClientID, Engine, Voice)`. A block that spans engines or voices is not atomic across triples (upstream is module/queue based); document this limitation.

### 7.3 Incoming `NOTIFICATION` policy (quirk 2)

Stock rule reconstructed from the probe and upstream `resolve_priorities(NOTIFICATION)` (`speaking.c:1086-1091`): an incoming `NOTIFICATION` replaces an active `NOTIFICATION` (equal-priority grouping), but when anything other than `NOTIFICATION` is speaking, the incoming notification is canceled immediately instead of being queued.

**Decision: adopt stock semantics**, with voicego's ordering invariant:

- Evaluated at admission under `stateMu`. If `w.active != nil && w.active.req.Priority != types.PriorityNotification`: the incoming notification is admitted (its `225` is queued by the admission callback), is **not** appended to any lane, and every queued pending `NOTIFICATION` (any `GroupID`) is removed; emit one `703` for each removed pending notification and one for the incoming request, after unlock. Active is untouched. No `701`/`702` for the incoming notification. This path needs no queue capacity (it never occupies a lane): if the dispatcher is accepting (not shutting down), it is admitted and canceled even when the queue is full; `225` still precedes its `703`.
- If active is `NOTIFICATION`: apply the equal-priority grouping table in §7.2 (standalone new replaces active + pending notifications; block member keeps same-gid, evicts different-gid).
- If no request is active: apply §7.2 to pending notifications only; otherwise the notification queues normally. (Probe-unverified edge: active nil with higher-priority pending queued; this mirrors upstream's insertion-time "speaking" check.)
- Block membership does not protect a new notification from the immediate-cancel rule when a non-`NOTIFICATION` is active (probe §4).
- Event visibility follows the message's snapshot `Notify.Cancel` as all `703`s (default notifications are off). Stock may emit `703`/`701` before replying `225` (probe §1); voicego keeps its strict `225`-before-any-event invariant (§2.4), a documented wire divergence.

### 7.4 Pending-victim event decision (quirk 1): emit `703`, documented divergence

**Stock 0.12.0 quirk:** standalone new `TEXT` and higher-priority `MESSAGE` emit `703` for pending victims, but block-member admission silently drops queued different-gid (and standalone) same-priority messages with no `703` event; only the active different-gid victim gets `703` (probe §4).

**Decision:** voicego emits exactly one `703` for **every** evicted pending victim on all paths (standalone replacement, block-member eviction, notification immediate cancel). This is an intentional, documented divergence from stock. Rationale:

1. §2.2 already defines queued preemption as "removed and receive exactly one terminal `703`"; §2.1/§2.4 forbid silent drops and overflow is an explicit `502`.
2. Session active tracking (`markActiveWithMask` `session.go:3117`, `takeActiveMask` `session.go:3142`, `OnCancel` `session.go:2999`) needs a terminal callback to clear per-message state; a silent drop would leak entries or require a special silent path.
3. Observability/accessibility: clients can distinguish delivered vs canceled messages; delivery is already notification-gated, so default-off clients see no wire change.
4. The divergence is narrow: an extra `703` for block-member-evicted pending victims that stock drops silently. Record it in `WIRE_DIVERGENCES.md` and assert voicego's behavior explicitly in conformance tests.

Rejected alternative: match stock's silent drop (needs a silent-cancel path, hides dropped messages, contradicts the queue invariants above).

### 7.5 Default session priority (companion change; owner confirmation requested)

Voicego's session default priority is `types.PriorityText` (`internal/server/session.go:300`); stock 0.12.0's compiled default is `MESSAGE` (probe §2). With Q4 adopted, keeping the default at `TEXT` would make unconfigured pipelined `SPEAK`s cancel each other — the exact breakage §2.2 originally warned about.

**Recommendation:** change the session default to `types.PriorityMessage` in the same landing (stock parity; Orca and Python `speechd` already set `MESSAGE`; explicit `SET self PRIORITY text` keeps `TEXT` self-replacement). This is user-visible for clients that never send `SET PRIORITY` (a default `SPEAK` moves to the `MESSAGE` lane and preempts `TEXT`/`NOTIFICATION`/`PROGRESS` per `types.Preempts`), so owner/orchestrator confirmation is requested before coding. If rejected, keep `TEXT` and document the resulting default pipelined-`SPEAK` self-preemption divergence in `WIRE_DIVERGENCES.md` and release notes (not recommended). `voicego say --priority` (`docs/CLI.md:727`) is explicit and unchanged unless the owner asks.

### 7.6 STOP / CANCEL / PAUSE / RESUME / BLOCK interactions

- **STOP/CANCEL (Amendment 1) unchanged.** Scopes remain `self`/`all`/client UID and cover all triples of the target client(s); `STOP` cancels only the active request and leaves pending block members queued (probe §4: second connection's `STOP all` -> `703` active `a1`, then `701` pending `a2`); `CANCEL` cancels active and drains pending with `703` and retires the worker (probe: `CANCEL all` -> `703 a2` and `703 a1`). Messages retain `GroupID` after `BLOCK END`; scope is never filtered by gid. Gating inside a block (`STOP`/`CANCEL` -> `332`) is per connection only: another connection outside a block can stop/cancel a blocked client's messages (ADR-0009 §7.3/§7.5).
- **PAUSE/RESUME (ADR-0008) unchanged.** Admission-time equal-priority eviction evaluates regardless of the client's pause gate (a paused client's new request can still evict its own older same-priority active/queued request), while the new request itself still waits for resume. Preempting a paused active request follows ADR-0008 §2.7 (`703` after `704`, no `705`, residual `Cancel` clears the sink pause). `PAUSE`/`RESUME` inside a block return `332`; issued from outside the block (by the client after `BLOCK END` or by another connection) they act on block messages as usual. `RESUME` does not alter `GroupID`.
- **Shutdown/cleanup:** disconnect/`QUIT` uses the existing cancel-client path (cancels active/pending including block messages). Pending victims already removed by preemption are never double-cancelled.

### 7.7 Explicit non-changes and follow-ups

- **Strict-higher `types.Preempts` parity is not changed here.** The probe confirms two known upstream deltas: stock `MESSAGE` stops active `TEXT` and clears queued `TEXT`/`NOTIFICATION`/`PROGRESS` (probe §4: `MESSAGE` while block `TEXT` active+pending -> `703` pending `a2`, `703` active `a1`, `701`); stock `IMPORTANT` stops active non-`IMPORTANT` but leaves queued `MESSAGE`/`TEXT` (probe: pending `a2` survives and speaks after `IMPORTANT` stops). Voicego keeps `types.Preempts` (`internal/types/types.go:39-63`) in this amendment; aligning those rows is a separate owner decision (small follow-up, ~1 d including tests) and stays documented as a divergence until then.
- PROGRESS equal-priority "keep last" (`last_p5_block`) and PROGRESS-clears-NOTIFICATION are out of scope.
- Cross-client global queues and cross-triple block atomicity remain out of scope (per-triple design).
- `SET self DEBUG` inside a block was not probed; ADR-0009 §7.3 keeps it allowed pending an updated probe.
- New wire codes: canonical `330`/`331`/`332` only; the `legacy` reply profile uses the same numbers (no upstream legacy equivalents) and documents that.

### 7.8 Consequences and validation

- Lifts §2.2's deferral: equal-priority `TEXT`/`NOTIFICATION` preemption and BLOCK grouping become active in the 2.8 line (ADR-0009 Amendment 2).
- User-visible changes: pipelined `TEXT` (and default-priority `SPEAK` if the default is not changed) replaces older same-priority messages; incoming `NOTIFICATION` while non-`NOTIFICATION` is active is canceled immediately; block members evict different-gid pending/active same-priority requests. Orca (`MESSAGE`, no BLOCK grouping for ordinary speech), `spd-say` and Python `speechd` `say()` (`MESSAGE`) are unaffected by the equal-priority rule.
- Validation: acceptance criteria in ADR-0009 §7.8; probe-derived vectors plus `-race` tests for races (admission vs completion vs STOP/CANCEL), queue-full admission with victims, exactly-one-terminal, `225` before any event, no `EventSink` under `stateMu`, notification-gated `703`s, and metrics; `scripts/probe_speechd_q4.py` remains the reproducible stock reference; Python/libspeechd and Orca smoke suites must stay green.
- Metrics: reuse `preemptions_total` (`PreemptionQueued`/`PreemptionActive`, `internal/metrics/metrics.go:964-978`) and request-cancel/failure counters; no config key, proto change or sink change.
