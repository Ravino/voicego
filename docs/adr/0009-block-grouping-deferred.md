# ADR-0009: BLOCK grouping and group-aware equal-priority preemption — deferred after v2.3

- **Status:** Accepted (deferral decision; amended 2026-12-21: still deferred **after v2.3** — not landed in v2.3)
- **Date:** 2026-12-20
- **Deciders:** architect (v2.2 architecture wave; v2.3 deferral amendment)
- **Supersedes:** None (reaffirms ADR-0002 §2.2's deferral of equal-priority `TEXT`/`NOTIFICATION` preemption for v2.2 and v2.3; defines the target contract for a future release, originally drafted for v2.3)
- **Related:** ADR-0002 (bounded priority queue; Amendment 1 STOP/CANCEL); ADR-0008 (PAUSE/RESUME); `docs/reports/2026-12-19-architect-ssip-conformance-contract.md:579-645` (G7), `:1104-1120` (§4 conflicts), `:1276-1289` (Q4/Q5); upstream speech-dispatcher `src/server/{parse.c,speaking.c}` (`687292c`; `parse.c:1091-1110`, `speaking.c:1013-1061`); `internal/server/session.go:2150-2162`; `internal/dispatch/{dispatch,triple}.go`; `docs/ROADMAP.md` "Backlog — SSIP follow-ups and client compatibility".

## 0. Changelog

- 2026-12-20 — Accepted. Decides that full `BLOCK` grouping, `332` in-block error gating and group-aware equal-priority preemption are **not** in v2.2; records the exact target contract and acceptance criteria for v2.3. `BLOCK BEGIN`/`BLOCK END` remain ack-only (`260`/`261`) in v2.2, explicitly documented as a divergence.
- 2026-12-21 — Amendment 1 (§6): v2.3 shipped **without** `BLOCK` grouping; it remains deferred **after v2.3** (not landed in v2.3). All v2.2 behaviour is unchanged: `BLOCK BEGIN`/`END` are ack-only (`260`/`261`), no `330`/`331`/`332`, no `Request.GroupID`, no group-aware equal-priority preemption, and ADR-0002 §2.2's deferral remains in force (no Amendment 2). The §4 contract remains implementation-ready design with no release assignment; the v2.3 scheduling wording in §2/§4/§5 is superseded by §6.

## 1. Context

`BLOCK` is currently a wire-only ack: `internal/server/session.go:2101-2111` replies `260 OK INSIDE BLOCK` for `BEGIN`, `261 OK OUTSIDE BLOCK` for `END`, accepts nested/outside commands, rejects missing/unknown subcommands (`510`/`514`), and keeps no session state. Messages carry no group id (`Request` in `internal/dispatch/dispatch.go:78-109` has no `GroupID`). ADR-0002 §2.2 deliberately withheld equal-priority `TEXT`/`NOTIFICATION` preemption "until BLOCK group IDs exist"; today only strict-higher preemption (`types.Preempts`) applies (`internal/dispatch/triple.go:85-92,111-164`).

The conformance contract (G7) specifies upstream behaviour:
- per-connection `inside_block` gid from a server-wide monotonic `max_gid` (upstream `parse.c:1091-1110`);
- `BLOCK BEGIN` outside → `260`, nested → `330 ERR ALREADY INSIDE BLOCK`; `END` inside → `261`, outside → `331 ERR ALREADY OUTSIDE BLOCK`; invalid subcommand → `514` (`410` legacy); missing → `510` (`413` legacy);
- a command gating table while inside a block (`332 ERR NOT ALLOWED INSIDE BLOCK`): top-level `history, stop, cancel, pause, resume, list, get, help` are disallowed; `BLOCK` itself is allowed; `SET` subcommands `priority`, `client_name`, `output_module`, `spelling` are disallowed while the rest of `SET` and `SPEAK`/`CHAR`/`KEY`/`SOUND_ICON` are allowed; `QUIT`/`BYE` are allowed;
- messages snapshot `reparted = inside_block` (`Request.GroupID`);
- upstream `stop_priority_except_first` (`speaking.c:1013-1061`) evicts same-priority messages from other blocks: a new standalone (`gid=0`) message keeps only the newest standalone, cancelling pending/active same-priority `TEXT`/`NOTIFICATION`; a new block member evicts pending/active same-priority requests with other gids but keeps same-gid members. Higher-priority rules remain ADR-0002/`types.Preempts`; scope is per triple `(client, engine, voice)` (upstream is module/queue based, so a block changing voice/engine is not atomic across triples).

Implementing all of G7 is M-sized across server and dispatch and changes user-visible behaviour for pipelined standalone `TEXT` (Orca uses `MESSAGE`, so interactive speech is unaffected, but raw clients/scripts may rely on queueing). It touches the same files as PAUSE/RESUME (`session.go`, `dispatch.go`, `triple.go`) and depends on a Q4 semantic decision (adopt upstream standalone TEXT self-preemption vs only block immunity) and ideally a client-conformance probe against stock speech-dispatcher.

## 2. Decision

**v2.2 deferred BLOCK; v2.3 did not land it (Amendment 1).** No server, dispatcher, queue or doc behaviour changes for `BLOCK` beyond keeping `260`/`261` ack-only and updating docs/roadmap/release notes to state the deferral plainly (G7 remains open; no `330`/`331`/`332`, no `GroupID`, no equal-priority preemption). Work was tentatively scheduled for v2.3 using the target contract in §4; v2.3 shipped without it, so it remains deferred after v2.3 (§6).

Rationale:
1. **One-sprint capacity and shared-file sequencing.** v2.2 already carries the engine plugin contract (public helpers, SDK/tooling, external example), full PAUSE/RESUME across session/dispatch/arbiter/sinks, F32LE/format contract enforcement, release/packaging blockers and docs. Loading BLOCK's session gating and queue preemption into the same files risks regressions in the stability-focused release.
2. **User-visible semantic change with an open prior-art question (Q4).** Upstream standalone `TEXT` self-preemption changes how pipelined `SPEAK`s behave; adopting it requires confirming against stock speech-dispatcher/libspeechd, deciding notification-gating details for preemption `703`s, and updating ADR-0002 §2.2 and many queue tests. Doing that without a dedicated test budget would destabilize ADR-0002's bounded-queue invariants.
3. **No dependent v2.2 feature.** PAUSE/RESUME (ADR-0008) and the plugin contract do not require `GroupID`; STOP/CANCEL (ADR-0002 Amendment 1) already conform for the common scopes. Orca and `spd-say` do not depend on BLOCK for their core flows (Orca uses `MESSAGE` priority and no BLOCK grouping for ordinary speech).
4. **Documented divergence was acceptable for another release.** `SSIP_VERBS.md`, `WIRE_DIVERGENCES.md` and `ROADMAP.md` already record G7 as deferred; v2.2 kept that honest and recorded the decisive target contract so implementers can start once it is scheduled (v2.3 did not schedule it; §6).

## 3. Alternatives considered

- **Implement full G7 in v2.2.** Rejected: M effort competing with PAUSE/plugin contract for the same engineer/files and requiring Q4 confirmation; risk to stability goal. Could be split across sprints only with careful file sequencing, which the owner's "one sprint implementable" scope does not support.
- **Implement partial BLOCK now (state + `330`/`331`/`332` + `GroupID`, no equal-priority preemption).** Rejected for v2.2: it makes `BLOCK` partially conformant (clients would see group state/errors but scheduling would still differ), adds gating regressions for clients that issue SET/RATE etc. inside blocks (the parser contract is the compatibility surface), and still touches the shared session/dispatch files. A later landing should ship state, gating, GroupID and preemption together (or gate preemption behind a config if a bake-off/probe demands a staged rollout).
- **Implement `GroupID` only without gating.** Rejected: no observable benefit without preemption; dead field.
- **Defer indefinitely / declare BLOCK out of scope.** Rejected: G7 is a listed remaining protocol feature and the upstream contract is clear enough to schedule; it should be implemented after PAUSE stabilizes.

## 4. Target contract (implementation-ready design; deferred after v2.3)

> **Status:** designed but not implemented in v2.3 (Amendment 1). This section remains the target contract for a future release; the "v2.3" headings and acceptance wording below retain the original draft labels.

### 4.1 Session state and replies

- Add `blockGID uint64` to `session` (0 = outside). `Server` gains a server-wide monotonic group-ID source (`types.IDSource`/atomic counter, or a dedicated method) so gids are unique across sessions, matching upstream `SpeechdStatus.max_gid`. Reset/reuse only at daemon restart.
- `BLOCK BEGIN`: if `blockGID == 0`, assign a new nonzero gid and reply `260 OK INSIDE BLOCK`; if already inside → `330 ERR ALREADY INSIDE BLOCK` (state unchanged; gid preserved). `BLOCK END`: if inside, clear gid and reply `261 OK OUTSIDE BLOCK`; if outside → `331 ERR ALREADY OUTSIDE BLOCK`.
- Invalid subcommand → `514 ERR PARAMETER INVALID` canonical / `410` legacy; missing → `510 ERR MISSING PARAMETER` canonical / `413` legacy (match existing `cmdBlock` behavior for these two).
- Add canonical constants `330`, `331`, `332` (`ERR ALREADY INSIDE BLOCK`, `ERR ALREADY OUTSIDE BLOCK`, `ERR NOT ALLOWED INSIDE BLOCK`, phrases per upstream msg.h) in `internal/ssip/codes.go`; use the same numeric codes under the legacy profile (do not invent legacy 4xx codes; document in `WIRE_DIVERGENCES.md`).
- `BLOCK END` only clears the session's block state; already-admitted messages retain their snapshotted `GroupID`.

### 4.2 In-block gating (`332`)

Implement the upstream parser-compatibility gate in one place (`session.handle` and `cmdSet`), evaluated while `blockGID != 0`:
- Disallowed top-level verbs → `332 ERR NOT ALLOWED INSIDE BLOCK`: `HISTORY`, `STOP`, `CANCEL`, `PAUSE`, `RESUME`, `LIST`, `GET`, `HELP`. For these, the gate fires immediately on verb recognition, before argument parsing/scope validation (so malformed arguments inside a block still yield `332`, matching parser table precedence).
- `BLOCK` itself is allowed (`BEGIN` nested → `330`, `END` → `261`).
- `QUIT`/`BYE` are allowed.
- `SET`: missing/unknown parameter handling follows existing syntax first (`510`/`500`); once the parameter token is recognized, gated parameters `PRIORITY`, `CLIENT_NAME`, `OUTPUT_MODULE`, `SPELLING` return `332` regardless of scope/value validation; all other `SET` parameters (`LANGUAGE`, `VOICE`, `SYNTHESIS_VOICE`, `VOICE_TYPE`, `RATE`, `PITCH`, `VOLUME`, `PITCH_RANGE`, `PUNCTUATION`, `CAP_LET_RECOGN`, `SSML_MODE`, `NOTIFICATION`, `PAUSE_CONTEXT`, `DEBUG`) remain allowed and behave as outside a block (scope rules unchanged).
- `SPEAK`, `CHAR`, `KEY`, `SOUND_ICON` allowed; their messages snapshot `GroupID = blockGID` at admission.
- Unknown verbs keep `500 ERR INVALID COMMAND` (not `332`).
- Document the gate table in `SSIP_VERBS.md`; tests must cover every disallowed verb and every `SET` parameter inside and outside a block (upstream `parse.c:44-61,99-111,427,507,609,650` is the compatibility contract, not the narrower `.texi` prose).

### 4.3 Request group snapshot

- Add `GroupID uint64` to `dispatch.Request` (`internal/dispatch/dispatch.go:78-109`), populated by `enqueueSpeakOpts` from `s.blockGID` (0 outside). Pending/active records carry it automatically; no wire change to the engine (`SynthRequest` unaffected).
- `225` admission/ordering, queue bound, aging, priority lanes, STOP/CANCEL (ADR-0002 Amendment 1), PAUSE/RESUME (ADR-0008), format enforcement and usage metrics remain unchanged. Existing tests that construct `Request` continue to work with zero `GroupID`.
- Preemption events for evicted victims use the existing `safeOnCancel` → session `OnCancel` path: one terminal `703` per victim, gated by its notification snapshot `NotifyCancel` (session suppresses if unsubscribed; failure safety exception does not apply to cancellation). No `701` for queued victims; active victim's existing residual-cancel/`703` path (ADR-0002 §6.4) applies.

### 4.4 Group-aware equal-priority preemption (ADR-0002 §2.2 lifted for TEXT/NOTIFICATION)

Add to `tripleWorker.admitLocked` and active preemption a predicate replacing/extending `shouldPreempt(pushed, current)` for same-priority admissions:
- **Strict higher priority:** unchanged (`pushed < current && types.Preempts(pushed, current)`), including active preemption.
- **Equal priority, `TEXT` or `NOTIFICATION` only** (`pushed == current` and `pushed` in {`PriorityText`, `PriorityNotification`}):
  - New request **standalone** (`GroupID == 0`): retain only this newest standalone at priority P; all other pending requests at P (standalone or block members) are removed under the state lock and answered `703` (no `701`); if the active request is at priority P, cancel it via `active.cancel()` (arbiter preemption/residual rules apply; new request runs next). This matches upstream `stop_priority_except_first` standalone replacement; Orca uses `MESSAGE` so interactive speech is unaffected.
  - New request **block member** (`GroupID != 0`): retain all pending requests at P with the same `GroupID`; remove every pending request at P with a different `GroupID` (including standalone `0`), emitting `703` each; if the active request has priority P and a different `GroupID`, cancel it; keep the active request if it has the same `GroupID`. Members of one block never evict each other and remain FIFO within the lane/group.
  - Same-priority requests at `MESSAGE`, `IMPORTANT`, `PROGRESS` are not preempted by this rule (and equal-priority `TEXT`/`NOTIFICATION` requests do not displace higher lanes). Equal-priority preemption never changes the bound (`pending <= QueueSize` remains; removal first, then admission as today).
- **Scope:** per triple `(client, engine, voice)`. A block that changes voice/engine (different triples) is not atomic across triples; document this limitation (upstream is also module/queue based). Blocks are per connection, gids are server-unique, cross-client blocks do not exist.
- **Locking/order:** all lane eviction and active cancellation happen under `worker.stateMu` in `admitLocked` (same as existing preemption); emit `703`s after unlock/before waking worker per existing pattern; never call EventSink under the lock. Preemption counters add/adjust labels if needed; `preemptions_total{by,of}` semantics documented.
- **PAUSE interaction:** admission-time equal-priority preemption is evaluated on admission regardless of the client's pause gate (a paused client's new request may still evict its own older active/queued same-priority request), but the new request itself still waits for resume; document and test this edge. Preempting a paused active request follows ADR-0008 §2.7 (703 after 704, no 705, residual Cancel clears sink pause).
- **ADR-0002 amendment:** implement only together with an Amendment 2 to ADR-0002 lifting the §2.2 deferral for `TEXT`/`NOTIFICATION` and documenting standalone TEXT replacement; keep strict-higher rules, queue bound, aging, admission ordering and STOP/CANCEL Amendment 1 intact. If a conformance probe against stock speech-dispatcher shows a different desired standalone behavior (Q4), an alternative implementation may preserve block immunity without standalone eviction; such a choice must be recorded in ADR-0002 Amendment 2 and covered by conformance tests before coding.

### 4.5 Acceptance criteria / metrics to validate (when implemented; originally drafted for v2.3)

1. State/code tests: BEGIN outside `260`, nested `330`; END inside `261`, outside `331`; invalid `514`/`410`; missing `510`/`413`; gid nonzero/server-unique across two clients; END/BEGIN cycles assign new gids.
2. Gating matrix tests: every disallowed verb inside block → `332` (including malformed args); `SET` gated/unallowed matrix (each disallowed param `332` even with bad scope/value; allowed params still work); `BLOCK`, `QUIT`, `BYE`, unknown verb behavior; outside block unchanged.
3. `Request.GroupID` propagation from session through Enqueue/worker to preemption; messages sent before/after `BLOCK END` retain/omit gid correctly; messages across engines/voices per-triple limitation documented/tested.
4. Preemption tests (synthetic slow/holding fake engine + `-race`): standalone TEXT arrival evicts older pending standalone and block members at TEXT (one 703 each) and cancels active TEXT; block member keeps same-gid pending/active and evicts different-gid pending/active; second block evicts first block; mixed priorities (MESSAGE/TEXT) follow strict rules; same-priority MESSAGE not preempted; queue-full admission with preemptible victims succeeds; active/queued race yields exactly one terminal; notification snapshot gates 703; PAUSE-active preemption interaction per ADR-0008.
5. Conformance probe: compare scripted raw SSIP sequences against stock speech-dispatcher (state codes, gating table, preemption outcomes), and run the Python/libspeechd client and Orca smoke suites; no regression in existing queue/SSIP/latency tests.
6. Docs: `SSIP_VERBS.md` full verb/gating tables, `WIRE_DIVERGENCES.md` removes G7 deferral, `SPEC_V2.md` notes, ADR-0002 Amendment 2, `docs/decisions.md` row for this ADR and the target implementation.

## 5. Consequences

- v2.2 and v2.3 ship without BLOCK grouping; clients that rely on `BLOCK` for equal-priority pipelining still get ack-only behaviour (no 330/331/332, no group preemption). This is an explicit, documented remaining divergence, not a regression.
- ADR-0002 §2.2's deferral remains in force through v2.3; PAUSE/RESUME does not depend on `GroupID`. No `Request.GroupID` field is added in v2.2 or v2.3 to avoid dead state.
- Implementation remains deferred after v2.3 with a precise, implementation-ready contract (§4); the main open semantic input is Q4 (standalone TEXT self-preemption), which can be confirmed by a small client-conformance probe before implementation, with the block-immunity rule as the fallback.
- Shared-file sequencing when scheduled: land after ADR-0008 PAUSE/RESUME is merged and tested; assign `session.go`, `dispatch.go`, `triple.go` to one engineer per change to avoid concurrent edits.

## 6. Amendment 1 (2026-12-21): deferred after v2.3 — not landed in v2.3

**Status:** amends the v2.3 scheduling statements in §2, §4 and §5; the target contract in §4 is retained unchanged as implementation-ready design.

### 6.1 What v2.3 shipped

v2.3 did **not** implement `BLOCK` grouping, `332` in-block error gating, `Request.GroupID` or group-aware equal-priority preemption. The wire and dispatcher behaviour is the same as v2.2:

- `cmdBlock` (`internal/server/session.go:2150-2162`) still replies only `260 OK INSIDE BLOCK` / `261 OK OUTSIDE BLOCK`; missing/unknown sub-forms keep `510`/`413` and `514`/`410`; there is no session `blockGID`, no nested/outside `330`/`331`, no `332` gate, and no server-wide gid source. `internal/ssip/codes.go` defines only `CodeOKInsideBlock = 260` and `CodeOKOutsideBlock = 261` for BLOCK (no `330`/`331`/`332` constants).
- `dispatch.Request` (`internal/dispatch/dispatch.go:84-111`) has no `GroupID` field; preemption remains strict-higher only per ADR-0002 §2.2. No Amendment 2 to ADR-0002 was made.
- No Q4 conformance probe against stock speech-dispatcher was run in v2.3; Q4 remains open.
- The deferral is documented across `docs/ROADMAP.md`, `docs/WIRE_DIVERGENCES.md`, `SSIP_VERBS.md`, `docs/SPEC_V2.md`, `docs/ARCHITECTURE_V2.md`, `docs/MIGRATION.md` and `README.md` as "deferred after v2.3" (ADR-0009).

### 6.2 What remains

- The §4 target contract remains the agreed implementation-ready design (per-connection `blockGID`, `330`/`331`/`332` codes and in-block gating table, `Request.GroupID` snapshot, group-aware equal-priority `TEXT`/`NOTIFICATION` preemption, and its acceptance criteria) for a future release with no assigned version.
- ADR-0002 §2.2's deferral stays in force. Implementing BLOCK still requires Amendment 2 to ADR-0002 (standalone `TEXT` replacement semantics, notification-gated `703`s, queue-bound preservation), preceded by the Q4 conformance probe; the per-triple scope limitation (`(client, engine, voice)`) remains.
- Release planning should schedule BLOCK as a standalone item (M-sized across `session.go`, `dispatch.go`, `triple.go`) rather than treating it as a v2.3 leftover.
