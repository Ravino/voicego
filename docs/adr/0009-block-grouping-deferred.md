# ADR-0009: BLOCK grouping and group-aware equal-priority preemption — implemented in v2.8.5

- **Status:** Accepted (implemented in v2.8.5 per Amendment 2, 2026-12-25 — `blockGID`, `260`/`330`/`261`/`331`, `332` gate, `Request.GroupID`, group-aware equal-priority `TEXT`/`NOTIFICATION` eviction, immediate-cancel `NOTIFICATION`, default priority `MESSAGE`; Q4 closed from the stock speech-dispatcher probe; previously deferred after v2.3 per Amendments 1/§6)
- **Date:** 2026-12-20
- **Deciders:** architect (v2.2 architecture wave; v2.3 deferral amendment; 2026-12-25 activation after Q4 probe)
- **Supersedes:** None (Amendment 2 lifts the deferral; defines the final BLOCK contract for the 2.8 line and supersedes conflicting wording in §0/§1/§2/§5/§6; ADR-0002 §7 Amendment 2 lifts the §2.2 equal-priority deferral)
- **Related:** ADR-0002 (bounded priority queue; Amendment 1 STOP/CANCEL; Amendment 2 Q4/equal-priority `docs/adr/0002-bounded-priority-queue.md` §7); ADR-0008 (PAUSE/RESUME); `docs/reports/2026-12-25-testengineer-speechd-q4-probe.md` + `scripts/probe_speechd_q4.py` (Q4/BLOCK probe evidence); `docs/reports/2026-12-25-architect-audio-ssip-backlog-analysis.md` §6; `docs/reports/2026-12-19-architect-ssip-conformance-contract.md:579-645` (G7), `:1104-1120` (§4 conflicts), `:1276-1289` (Q4/Q5); upstream speech-dispatcher `src/server/{parse.c,speaking.c}` (`687292c`; `parse.c:1091-1110`, `speaking.c:1013-1061`); `internal/server/session.go`; `internal/dispatch/{dispatch,triple}.go`; `docs/ROADMAP.md` "Backlog — SSIP follow-ups and client compatibility".

## 0. Changelog

- 2026-12-20 — Accepted. Decides that full `BLOCK` grouping, `332` in-block error gating and group-aware equal-priority preemption are **not** in v2.2; records the exact target contract and acceptance criteria for v2.3. `BLOCK BEGIN`/`BLOCK END` remain ack-only (`260`/`261`) in v2.2, explicitly documented as a divergence.
- 2026-12-21 — Amendment 1 (§6): v2.3 shipped **without** `BLOCK` grouping; it remains deferred **after v2.3** (not landed in v2.3). All v2.2 behaviour is unchanged: `BLOCK BEGIN`/`END` are ack-only (`260`/`261`), no `330`/`331`/`332`, no `Request.GroupID`, no group-aware equal-priority preemption, and ADR-0002 §2.2's deferral remains in force (no Amendment 2). The §4 contract remains implementation-ready design with no release assignment; the v2.3 scheduling wording in §2/§4/§5 is superseded by §6.
- 2026-12-25 — Amendment 2 (§7): Q4 closed from the stock speech-dispatcher 0.12.0 probe; `BLOCK` grouping is **active / implementation-ready for the 2.8 line**. Supersedes the deferral wording throughout; final contract (§7) confirms §4 with probe-verified details: per-connection `blockGID` with server-wide monotonic source, `260`/`330`/`261`/`331` replies and `332` in-block gate matrix, `Request.GroupID` snapshot, standalone/block-member equal-priority eviction (one `703` per pending victim; stock silent drop documented as divergence), `NOTIFICATION` immediate cancel while a non-`NOTIFICATION` is active, STOP/CANCEL/PAUSE/RESUME interactions, acceptance criteria, implementation inventory and task split (~4–5 engineer-days). Companion: ADR-0002 Amendment 2.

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

## 7. Amendment 2 (2026-12-25): Q4 closed — BLOCK grouping active / implementation-ready

**Status:** active for the 2.8 line (owner/orchestrator request: close Q4 and unblock BLOCK implementation). This section supersedes the deferral wording in §0, §1, §2, §5 and §6; the §4 target contract remains the base, and §7 is the final contract where details differ. Evidence: stock `speech-dispatcher 0.12.0-5` probe on 2026-12-25 (`docs/reports/2026-12-25-testengineer-speechd-q4-probe.md`; script `scripts/probe_speechd_q4.py`), Q4 decision and equal-priority/NOTIFICATION rules in ADR-0002 Amendment 2 (`docs/adr/0002-bounded-priority-queue.md` §7), and the backlog analysis (`docs/reports/2026-12-25-architect-audio-ssip-backlog-analysis.md` §6).

### 7.1 Current code state and deltas needed

Existing implementation is ack-only:

- `cmdBlock` (`internal/server/session.go:2317-2330`) replies `260`/`261` and `510`/`514`, keeps no state; dispatched from `handle` (`session.go:1016-1150`, `BLOCK` case `:1134-1135`, currently after STOP/CANCEL/PAUSE/RESUME).
- `internal/ssip/codes.go:55-56` defines only `CodeOKInsideBlock = 260`, `CodeOKOutsideBlock = 261`; no `330`/`331`/`332` constants.
- `dispatch.Request` (`internal/dispatch/dispatch.go:84-111`) has no `GroupID`; `enqueueSpeakOpts` builds it at `session.go:2221-2256` and calls `Enqueue` at `:2257`.
- Preemption is strict-higher only: `shouldPreempt` (`internal/dispatch/triple.go:124-129`), `admitLocked` (`triple.go:140-192`), emission after unlock in `Dispatcher.Enqueue` (`dispatch.go:685-705`).
- Session default priority is `types.PriorityText` (`session.go:300`); stock compiled default is `MESSAGE` (see §7.6).
- `TestSession_BlockBeginEnd` (`internal/server/session_test.go:580-601`) asserts only ack-only behavior.

No engine plugin proto, SDK, sink or binary-framing change: only SSIP replies/events, dispatcher admission, and docs/tests change.

### 7.2 Session state and replies (final; confirms §4.1)

- **Group-ID source:** add a server-wide monotonic counter on `Server` (`internal/server/server.go:112-...`; e.g. `nextBlockGID atomic.Uint64` + method), matching upstream `SpeechdStatus.max_gid`. Do not extend `types.IDSource` (keeps the public/test-mock interface additive). Gids are nonzero, unique across sessions, independent of client/message IDs, and reset only at daemon restart.
- **Session state:** add `blockGID uint64` (0 = outside) to `session` (`session.go:41`); read/written only by the session reader goroutine via `handle`/`cmdBlock`/`enqueueSpeakOpts`.
- **Replies (probe §3, exact):**
  - `BLOCK BEGIN` outside -> assign new gid, `260 OK INSIDE BLOCK`; already inside -> `330 ERR ALREADY INSIDE BLOCK` (state and gid unchanged).
  - `BLOCK END` inside -> clear gid, `261 OK OUTSIDE BLOCK`; already outside -> `331 ERR ALREADY OUTSIDE BLOCK`.
  - Missing subcommand -> `510`/`413`; unknown subcommand -> `514`/`410` (existing behavior preserved).
  - `QUIT`/`BYE` inside a block -> `231 HAPPY HACKING` and close (allowed).
  - State is per connection: a second connection can `BLOCK BEGIN` independently and gets its own gid (probe §3).
  - `BLOCK END` only clears the session's block state; already-admitted messages keep their snapshotted `GroupID`; it does not cancel or flush active/pending messages (probe §3: active keeps speaking until a control after `BLOCK END`).
- **Codes:** add canonical constants in `internal/ssip/codes.go`: `330 ERR ALREADY INSIDE BLOCK`, `331 ERR ALREADY OUTSIDE BLOCK`, `332 ERR NOT ALLOWED INSIDE BLOCK` (phrases per upstream `msg.h`). Use the same numeric codes under the `legacy` reply profile (no upstream legacy 4xx equivalents); document in `WIRE_DIVERGENCES.md`.

### 7.3 In-block gate (final, probe-confirmed; supersedes §4.2 detail)

Evaluate while `blockGID != 0`, before dispatch/argument validation as upstream's parser table does:

- **Disallowed top-level verbs -> `332`** on verb recognition, before argument parsing/scope validation: `HISTORY`, `STOP`, `CANCEL`, `PAUSE`, `RESUME`, `LIST`, `GET`, `HELP`. Probe: `STOP self`, bare `STOP`, `STOP nonsense`, `CANCEL self`, `CANCEL all`, `PAUSE self`, bare `PAUSE`, `RESUME self`, `HISTORY GET CLIENT_ID`, `LIST OUTPUT_MODULES`, bare `LIST`, `GET OUTPUT_MODULE`, bare `GET`, `HELP` all return `332`.
- **Allowed top-level verbs:** `BLOCK` (`BEGIN` inside -> `330`, `END` -> `261`, invalid/missing unchanged), `SPEAK`, `CHAR`, `KEY`, `SOUND_ICON` (messages snapshot `GroupID = blockGID`), `HELLO`, `QUIT`/`BYE`, and voicego `X-*` extensions (not upstream; keep allowed and document). Unknown verbs keep `500 ERR INVALID COMMAND`.
- **`SET` gate** in `cmdSet` (`session.go:1340-...`): after recognizing the parameter token (`args[1]`), before scope/arity/value validation, gated parameters `PRIORITY`, `CLIENT_NAME`, `OUTPUT_MODULE`, `SPELLING` -> `332`. Probe confirms `SET self PRIORITY` (missing value), `SET self PRIORITY bogus`, `SET all PRIORITY text`, `SET self CLIENT_NAME ...`, `SET self OUTPUT_MODULE dummy`, `SET self SPELLING on` all return `332` (not `510`/`514`/`301`). Missing parameter name (bare `SET`/`SET self`) keeps existing `510`/`413`; unknown parameter keeps `500`.
- **Allowed `SET` parameters** behave exactly as outside a block (success codes per probe): `LANGUAGE` `201`, `VOICE`/`SYNTHESIS_VOICE`/`VOICE_TYPE` `209` (voicego), `RATE` `203`, `PITCH` `204`, `VOLUME` `218`, `PITCH_RANGE` `263`, `PUNCTUATION` `205`, `SSML_MODE` `219`, `NOTIFICATION` `220`, `PAUSE_CONTEXT` `217`, `CAP_LET_RECOGN` (voicego extension; stock `514`), `DEBUG` (not probed; keep allowed per §4.2 pending an extended probe). Stock/voicego verb-space differences outside gating stay as they are (`SET self VOICE dummy` stock `500`; `CAP_LET_RECOGN` stock `514`).
- **Side effects:** rejected in-block commands leave active and pending messages untouched. Gating is per connection: another connection outside a block can `STOP all`/`CANCEL all` against the blocked client's messages (probe §3/§4).
- Document the verb/parameter gate table in `SSIP_VERBS.md`; tests cover every disallowed verb/param and allowed params inside and outside a block.

### 7.4 `Request.GroupID` snapshot (confirms §4.3)

- Add `GroupID uint64` to `dispatch.Request` (`internal/dispatch/dispatch.go:84-111`), populated in `enqueueSpeakOpts` (`session.go:2221-2256`) from `s.blockGID` (0 outside). All `SPEAK`/`CHAR`/`KEY`/`SOUND_ICON` paths go through `enqueueSpeakOpts`.
- Pending/active records carry `GroupID` automatically; no wire change to engine `SynthRequest`/proto/SDK; queue bound, lanes, aging, `225` admission barrier, format enforcement and metrics unchanged.
- `BLOCK END`/subsequent `BLOCK BEGIN` cycles do not mutate admitted requests; they keep the gid present at admission.

### 7.5 Equal-priority and `NOTIFICATION` preemption (final; details in ADR-0002 §7.2–§7.4)

- **Scope:** equal-priority rule applies only to `TEXT` and `NOTIFICATION` at the same triple `(ClientID, Engine, Voice)`. Higher-priority rules are unchanged voicego `types.Preempts` (strict-higher only); block membership does not change them. Probe-confirmed stock higher-priority deltas (`MESSAGE` preempts `TEXT`; `IMPORTANT` keeps queued `MESSAGE`/`TEXT`) remain documented divergences and are a separate follow-up (ADR-0002 §7.7).
- **Standalone new request (`GroupID == 0`):** replaces all older pending same-priority requests (standalone or block members) with one `703` each; cancels an active same-priority request regardless of gid (`703`, then new begins); keeps only the newest standalone at that priority.
- **Block-member new request (`GroupID != 0`):** keeps pending/active same-gid requests (FIFO; members never evict each other); evicts pending different-gid requests (including standalone `0`) with one `703` each; cancels an active same-priority request if its gid differs; keeps active same-gid.
- **Pending-victim events:** voicego emits one `703` per evicted pending victim (ADR-0002 §7.4; documented divergence: stock silently drops block-member-evicted pending different-gid/standalone victims). Delivery is gated by each victim's `Notify.Cancel` snapshot; no `701` for queued victims; active victims use the residual-cancel/one-terminal rules.
- **`NOTIFICATION` arrival:** if active priority is not `NOTIFICATION`, the incoming notification is admitted (`225` first; needs no queue capacity), never queued, immediately canceled (`703` after `225` for the incoming id), and all pending `NOTIFICATION` requests are canceled with `703`; active untouched. Active `NOTIFICATION` uses the equal-priority rule above. Block membership does not protect a new notification while non-`NOTIFICATION` is active (ADR-0002 §7.3).
- **Locking/order:** all eviction, admission, active `cancel()` and notification filtering happen under `stateMu`; `EventSink` callbacks never run under the lock; `225` callback runs under the lock before wake; victim `703`s are emitted after unlock in `Dispatcher.Enqueue` (`dispatch.go:685-705`). Exactly-one-terminal and `225`-before-event invariants hold; an active victim that completes first emits `702` and the new request runs next.
- **Per-triple limitation:** a block that changes engine/voice spans triples and is not atomic across them (upstream is module/queue based); document and test.
- **Probe mapping:** same-block members coexist (no events); new standalone `TEXT` over block active+pending -> `703` pending(s) and active, `701` new; new block member over standalone active -> `703` active, `701` new; block F member over block E active+pending -> `703` active + `703` pending (voicego divergence; stock silent pending) + `701` new; new block member while active `MESSAGE` -> `MESSAGE` unaffected (higher lane), no eviction of `MESSAGE`, member queues; `IMPORTANT` -> active non-IMPORTANT canceled per voicego table, pending per voicego table; notifications while active block `TEXT` -> each notification self-`703`.

### 7.6 STOP / CANCEL / PAUSE / RESUME interactions

- **STOP/CANCEL (ADR-0002 Amendment 1):** unchanged semantics and scopes (`self`/`all`/client UID across all triples). Probe §4: second connection `STOP all` while block has active `a1` + pending `a2` -> `703 a1`, pending `a2` continues (`701`); `CANCEL all` -> `703 a2` and `703 a1`. Inside a block, `STOP`/`CANCEL` return `332`; after `BLOCK END` or from another connection they work normally on block messages. Block gids are never used for scoping; `CANCEL` retires the worker as today, `STOP` leaves queues intact.
- **PAUSE/RESUME (ADR-0008):** inside a block -> `332`. Outside/other connection, existing pause semantics apply to block messages: admission-time equal-priority eviction is evaluated regardless of the client's pause gate; the new request still waits for resume; preempting a paused active message follows ADR-0008 §2.7 (`703` after `704`, no `705`, residual cancel clears sink pause). `RESUME` does not change `GroupID`.
- **Disconnect/`QUIT`:** existing cleanup uses the cancel-client path, cancelling active/pending messages including block members.
- **`BLOCK END`:** clears only session block state; active continues, pending stays queued, and the messages remain addressable by normal client scope.

### 7.7 Implementation inventory, size and task split

**Estimate:** ~4–5 engineer-days total (M-sized: go-engineer ~2.5–3.5 d, test-engineer ~1–1.5 d, tech-writer ~0.25–0.5 d). One go-engineer owns the shared `session.go`/`dispatch.go`/`triple.go` edits; test-engineer adds disjoint test files in parallel where possible.

| Task | Owner | Files / packages | Scope |
|---|---|---|---|
| **G1 — wire/session** (~1.5 d) | go-engineer | `internal/ssip/codes.go`; `internal/server/server.go`; `internal/server/session.go`; `internal/dispatch/dispatch.go` (`Request.GroupID` field only); `internal/server/session_test.go` (update `TestSession_BlockBeginEnd`), default-priority-sensitive server tests | Add `330`/`331`/`332` constants/phrases; server gid source; session `blockGID`, `cmdBlock` state/replies; gate in `handle` + `cmdSet`; `Request.GroupID` snapshot; default priority `TEXT`->`MESSAGE` if owner confirms (ADR-0002 §7.5). Run `/gate`. |
| **G2 — dispatcher preemption** (~1.5–2 d; after G1's field lands, or parallel with disjoint files) | go-engineer | `internal/dispatch/triple.go`; `internal/dispatch/dispatch.go` (emission); affected dispatch tests (`queue_flow_test.go`, `stop_speak_test.go`, `pause_*_test.go`) | Replace/extend `shouldPreempt`/`admitLocked` with equal-priority `TEXT`/`NOTIFICATION` grouping, pending-victim `703`s, active cancel, immediate-cancel `NOTIFICATION` path, queue-full-with-victims, locking/order; keep strict-higher unchanged. Run `/gate`. |
| **TE1 — conformance/tests** (~1–1.5 d; can start once contract is fixed, green after G1/G2) | test-engineer | new `internal/server/block_test.go`; new `internal/dispatch/block_preemption_test.go`; extend `internal/server/{ordering_scope,pause}_test.go` and `internal/dispatch/{queue_flow,stop_speak,pause_cancel_once}_test.go`; probe vectors from `scripts/probe_speechd_q4.py`; Python/libspeechd + Orca smoke | State/reply matrix, full gating matrix (verbs + `SET` params, malformed args, cross-connection, `QUIT`/`BYE`, no flush on END, unique gids); preemption grouping with holding fake engine, `703` counts + `Notify` gating, `NOTIFICATION` immediate cancel, STOP/CANCEL/PAUSE interactions, `-race` races, queue-full admission, 225-before-703 stress. `/gate` + `/live-test` where daemon/audio touched. |
| **D1 — docs** (~0.25–0.5 d) | tech-writer / orchestrator | `docs/WIRE_DIVERGENCES.md` (remove G7 deferral; legacy `330`/`331`/`332` note; pending-victim `703` divergence; `225`-before-`703` for immediate notification cancel; default priority if changed; remaining strict-higher deltas); `SSIP_VERBS.md` (final BLOCK/gating tables); `docs/SPEC_V2.md`, `docs/ROADMAP.md`, `README.md`/release notes | Outside this brief's edit scope; list for orchestrator. |

### 7.8 Acceptance criteria (final; supersedes/extends §4.5)

1. **State/replies:** `260`/`330`/`261`/`331`/`510`/`514` exact; gid nonzero and unique across two sessions; BEGIN/END cycles assign new gids; second connection independent; `QUIT`/`BYE` inside -> `231`; `BLOCK END` does not cancel/flush; rejected in-block controls leave active/pending untouched.
2. **Gating matrix:** every disallowed top-level verb inside block -> `332`, including malformed arguments; `SET` gated params -> `332` even with missing value/bad scope/bogus value; allowed `SET` params behave as outside with probe success codes; unknown verb -> `500`; outside block unchanged; `SET` missing-name/unknown-param precedence preserved.
3. **`Request.GroupID`:** snapshot per message from session `blockGID`; messages before/after `BLOCK END` retain/omit gid; no engine wire change; per-triple limitation tested/documented.
4. **Preemption (synthetic slow/holding fake engine, `-race`):** same-gid members coexist FIFO; standalone `TEXT` evicts older pending (standalone or block) and cancels active same-priority with one `703` each; block member keeps same-gid and evicts different-gid pending/active; block F vs block E; incoming `NOTIFICATION` while active non-`NOTIFICATION` (MESSAGE/TEXT/PROGRESS/block TEXT) self-cancels (`703`, no `701`) and clears queued notifications; active `NOTIFICATION` replaced; notification-subscribed-only `703` delivery; queue-full admission with preemptible victims succeeds; full queue with no victims -> `502` zero side effects; active/queued race yields exactly one terminal; `225` precedes all events; no `EventSink` under `stateMu`; PAUSE-active preemption per ADR-0008 §2.7; STOP/CANCEL/PAUSE/RESUME interactions per §7.6.
5. **Stock conformance:** probe-derived scripts (`scripts/probe_speechd_q4.py` sequences) match stock replies/gating/grouping, with the two documented divergences asserted explicitly (pending-victim `703` vs stock silent drop; voicego `225`-before-`703` on immediate notification cancel); Python/libspeechd and Orca smoke suites remain green; existing queue/SSIP/latency tests unchanged.
6. **Docs and gates:** docs in D1 updated; `make test`, `make race`, `make vet`, `make fmt-check`, `make verify-ldd` pass; no daemon/engine/sink plugin changes beyond SSIP/dispatch.

### 7.9 Consequences

- BLOCK becomes full G7 for the 2.8 line, with explicit divergences: pending-victim `703`, `225`-before-`703` on immediate notification cancel, per-triple block scope, legacy-profile numeric codes, and remaining strict-higher `types.Preempts` deltas (MESSAGE-vs-TEXT, IMPORTANT queued) until separately aligned.
- If the default priority changes (`TEXT` -> `MESSAGE`, ADR-0002 §7.5), unconfigured sessions move to the stock default behavior; release notes and `docs/CLI.md`/SSIP docs must state it.
- Orca/`spd-say`/Python `speechd` `say()` use `MESSAGE` and are unaffected by standalone `TEXT` replacement; clients using `BLOCK` gain correct grouping/gating.
- Remaining G7-adjacent gaps: full `HISTORY`, strict-higher upstream parity, PROGRESS keep-last, `SET DEBUG` in-block probe.
