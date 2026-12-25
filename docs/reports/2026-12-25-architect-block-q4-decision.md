# Q4 decision, speech-dispatcher quirks, and BLOCK grouping readiness

- **Date:** 2026-12-25
- **Author:** architect
- **Status:** decision recorded in ADR-0002 Amendment 2 and ADR-0009 Amendment 2; BLOCK grouping active/implementation-ready for the 2.8 line; implementation not started by this brief.
- **Edit scope:** `docs/adr/0002-bounded-priority-queue.md`, `docs/adr/0009-block-grouping-deferred.md`, `docs/decisions.md` (one row appended), this report. No code, no commits.

## 1. Inputs

- Probe evidence: `docs/reports/2026-12-25-testengineer-speechd-q4-probe.md`, script `scripts/probe_speechd_q4.py` (stock speech-dispatcher 0.12.0-5, `sd_dummy`, ALSA `null`, isolated config/socket; observed 2026-12-25).
- Prior art / backlog: `docs/reports/2026-12-25-architect-audio-ssip-backlog-analysis.md` §6; `docs/reports/2026-12-19-architect-prior-art-notes.md` §1 (upstream `resolve_priorities`, `stop_priority_except_first`); ADR-0002 §2.2/§6; ADR-0008; ADR-0009 §4/§6.
- Code state verified in this tree (see §5): `internal/server/session.go`, `internal/server/server.go`, `internal/ssip/codes.go`, `internal/dispatch/{dispatch,triple}.go`, `internal/types/types.go`, `internal/metrics/metrics.go`.

## 2. Q4 answer

**Q4: does stock speech-dispatcher self-preempt standalone `TEXT` (not only block-immunity)?**

Yes. Probe §2/§4 directly observed on stock 0.12.0:

- `SET self PRIORITY text`; `SPEAK m1` active, then `SPEAK m2`: `225-2` + `703` m1 + `701` m2; repeat replaces active.
- Active `MESSAGE q1` + pending `TEXT t1`, then `SPEAK t2`: pending `t1` gets `703` on arrival of `t2`; `t2` stays pending; `STOP self` -> `703 q1` + `701 t2`.
- Active `NOTIFICATION n1`, then `SPEAK n2`: `703 n1` + `701 n2`; active `MESSAGE`/`TEXT` + incoming `NOTIFICATION`: the incoming notification itself gets `703` immediately, nothing queues.
- Same block members coexist; new standalone `TEXT` evicts block pending+active; new block member evicts active different-gid speech; block-member admission silently drops pending different-gid/standalone victims (quirk 1).
- Stock compiled default priority is `MESSAGE` (2): unconfigured pipelined `SPEAK`s queue without cancellation.

**Decision: Option A — adopt upstream standalone `TEXT`/`NOTIFICATION` self-preemption together with BLOCK grouping.** Do not implement block-immunity-only. Confidence high for the rule (direct active+pending observations); edge events fixed below and in ADR-0002 §7.2–§7.4.

## 3. Decisions on the probe quirks

| # | Quirk | Stock 0.12.0 behavior | Decision | Rationale |
|---|---|---|---|---|
| Q1 | Pending victims when a block member is admitted | Active different-gid victim gets `703`; queued different-gid/standalone same-priority victims are silently dropped (no `703`); standalone `TEXT` and higher `MESSAGE` do emit `703` for pending victims | **Emit exactly one `703` per evicted pending victim on all paths** (documented divergence from stock) | ADR-0002 §2.2 already promises one terminal `703` for queued preemption and §2.1/§2.4 forbid silent drop; session active-tracking map (`session.go:3117,3142,2999`) needs a terminal callback to clear entries; observability; delivery is notification-gated so default-off clients see no wire change. Alternative (match stock silent drop) rejected: needs a special silent-cancel path, hides dropped messages, contradicts invariants |
| Q2 | Incoming `NOTIFICATION` while higher priority is active | Notification itself is canceled immediately (`703`); never spoken/queued; only replaces active `NOTIFICATION` | **Adopt stock immediate-cancel**, with voicego's strict `225`-before-`703` ordering | Matches stock and upstream `resolve_priorities(NOTIFICATION)` (`speaking.c:1086-1091`); prevents stale notifications from playing after the active speech; probe scenario §4 confirms block membership does not protect the notification. Divergences: voicego guarantees `225` first (stock may emit `703` before `225`); `Notify.Cancel` snapshot gates visibility |
| Q3 | Default session priority | Stock default `MESSAGE`; voicego default `TEXT` (`session.go:300`) | **Recommend default `TEXT` -> `MESSAGE`** (stock parity) as companion change; owner confirmation requested | With standalone `TEXT` replacement, keeping default `TEXT` makes unconfigured pipelined `SPEAK`s self-cancel — the breakage ADR-0002 §2.2 warned about. Orca/Python `speechd` already set `MESSAGE`. Rejected fallback: keep `TEXT` and document default pipelined self-preemption (not recommended) |

Additional probe-confirmed upstream deltas not changed here (ADR-0002 §7.7): stock `MESSAGE` stops/clears `TEXT` (pending+active) and stock `IMPORTANT` preserves queued `MESSAGE`/`TEXT`. These are the known `types.Preempts` (`internal/types/types.go:39-63`) deltas; keep until a separate owner decision (~1 d follow-up).

## 4. Contract summary (authoritative text in ADR-0009 §7 and ADR-0002 §7)

- **Session state:** per-connection `blockGID uint64` (0 outside) on `session`; server-wide monotonic gid source on `Server` (do not extend `types.IDSource`); gids reset only at restart.
- **Replies:** `BLOCK BEGIN` outside `260`, nested `330 ERR ALREADY INSIDE BLOCK`; `BLOCK END` inside `261`, outside `331 ERR ALREADY OUTSIDE BLOCK`; missing `510`/`413`; invalid `514`/`410`; `QUIT`/`BYE` inside `231`; second connection independent; `BLOCK END` only clears state, does not cancel/flush; gids retained on admitted messages.
- **In-block gate (`332`):**
  - Top-level disallowed before arg parse: `HISTORY`, `STOP`, `CANCEL`, `PAUSE`, `RESUME`, `LIST`, `GET`, `HELP` (malformed args still `332`).
  - Allowed: `BLOCK`, `SPEAK`, `CHAR`, `KEY`, `SOUND_ICON` (snapshot gid), `HELLO`, `QUIT`/`BYE`, voicego `X-*`; unknown verb `500`.
  - `SET`: gated params `PRIORITY`, `CLIENT_NAME`, `OUTPUT_MODULE`, `SPELLING` -> `332` on param-token recognition before scope/arity/value (probe: missing `PRIORITY` value, bogus value, `SET all PRIORITY`, unknown module all `332`); missing param name keeps `510`/`413`; unknown param `500`; allowed params behave as outside (`LANGUAGE`, `VOICE`/`SYNTHESIS_VOICE`/`VOICE_TYPE`, `RATE`, `PITCH`, `VOLUME`, `PITCH_RANGE`, `PUNCTUATION`, `SSML_MODE`, `NOTIFICATION`, `PAUSE_CONTEXT`, `CAP_LET_RECOGN`, `DEBUG` — DEBUG unprobed, kept allowed per §4.2).
  - Rejected commands leave active/pending untouched; other connections are not gated.
- **`Request.GroupID`:** new field on `dispatch.Request` (`dispatch.go:84-111`), set from `s.blockGID` in `enqueueSpeakOpts` (`session.go:2221-2256`); 0 outside; no engine/proto/wire change; queue bound/lanes/aging unchanged.
- **Preemption:** equal priority only for `TEXT`/`NOTIFICATION`; standalone (`0`) replaces all pending same-priority and cancels active same-priority; block member keeps same-gid pending/active and evicts different-gid pending (with `703`) and active; strict-higher `types.Preempts` unchanged; incoming `NOTIFICATION` while active non-`NOTIFICATION` is admitted (`225`), never queued, canceled (`703`), and pending notifications are canceled; active `NOTIFICATION` uses equal-priority grouping; per-triple scope; all under `stateMu`, `703`s after unlock; exactly one terminal per message.
- **STOP/CANCEL/PAUSE/RESUME:** in-block `332`; outside unchanged; STOP active-only leaves pending block members (probe: pending `a2` begins after `STOP all`); CANCEL drains active+pending (probe: both `703`); PAUSE/RESUME per ADR-0008 incl. paused-active preemption (`703` after `704`, no `705`, residual cancel clears pause).

### Probe scenario → voicego expected mapping

| Probe scenario (§4) | Voicego result |
|---|---|
| Same block `a1` active, pending `a2`,`a3` | No events; FIFO; same-gid never evicts |
| Standalone `TEXT s1` over block `a1`+`a2`,`a3` | `703` pending `a2`,`a3`; `703` active `a1`; `701 s1` (matches probe) |
| New block member over standalone active `TEXT` | `703` standalone active; `701` new member (matches) |
| Block F member `b1` over block E active `a1` + pending `a2` | `703 a1`; `703 a2` (**voicego divergence from stock silent drop**); `701 b1` |
| Active `MESSAGE q1` + pending standalone `TEXT t1`; new block member `b1` | `MESSAGE q1` unaffected (higher lane); `b1` queues (behind `MESSAGE`); pending different-gid `t1` is evicted with `703` (**voicego divergence from stock silent drop**); `STOP q1` -> `703 q1` + `701 b1` |
| `MESSAGE` over block `TEXT` active+pending | Voicego `types.Preempts`: MESSAGE does not preempt TEXT -> queues (documented divergence; separate follow-up; probe stock emits `703 a2` + `703 a1` + `701`) |
| `IMPORTANT` over block `TEXT` active+pending | Voicego `types.Preempts`: IMPORTANT preempts active and queued MESSAGE/TEXT -> `703 a2` + `703 a1` + `701` (documented divergence; stock keeps pending `a2`; separate follow-up) |
| `NOTIFICATION` while block `TEXT` active | Each notification self-`703` after `225`; active untouched; pending notifications canceled |
| Second connection `STOP all` / `CANCEL all` | Matches probe: `STOP` -> `703 a1`, `701 a2`; `CANCEL` -> `703 a2` + `703 a1` |

## 5. Existing code inventory (gaps to implement)

| Area | Current anchor | Needed |
|---|---|---|
| `BLOCK` handling | `internal/server/session.go:2317-2330` (`cmdBlock`), dispatch `:1016-1150` (`case "BLOCK": 1134-1135`), test `session_test.go:580-601` | State (`blockGID`), `330`/`331`, server gid source, gate before switch/cmdSet |
| Reply codes | `internal/ssip/codes.go:55-56` (`260`,`261`); 3xx canonical family lines ~155-176 | Add `330`/`331`/`332` constants/phrases; same numbers in legacy profile |
| Session default priority | `internal/server/session.go:300` (`priority: types.PriorityText`); `docs/CLI.md:727` explicit CLI default | Change to `MESSAGE` if owner confirms; update tests/docs |
| `SET` gating hook | `internal/server/session.go:1340-1356` (`cmdSet`: missing args, scope parse, `len<3`, param token) | Gate after param token recognition, before scope/arity/value for gated params |
| `Request.GroupID` | `internal/dispatch/dispatch.go:84-111`; request literal `session.go:2221-2256` | Add field; snapshot in `enqueueSpeakOpts` |
| Equal-priority preemption | `internal/dispatch/triple.go:124-129` (`shouldPreempt`), `:140-192` (`admitLocked`); emission `dispatch.go:685-705` | Group-aware eviction + notification immediate cancel; return victim/self-cancel lists to emit after unlock |
| Event/active tracking | `session.go:2999-3009` (`OnCancel`), `:3117`, `:3142` (map) | Already gates `703` by `Notify.Cancel` and clears active map; used for all new victims including self-canceled notification |
| Metrics | `internal/metrics/metrics.go:964-978` (`PreemptionQueued`/`PreemptionActive`), `RequestCancelled` | Reuse; no config/proto/sink change |
| Docs (outside this brief) | `docs/WIRE_DIVERGENCES.md:14,435-438`; `SSIP_VERBS.md:12,84,279`; `docs/ROADMAP.md:324,509,528-533,577` | Remove G7 deferral, add gate table/divergences; tech-writer task D1 |

## 6. Size and implementation split

**Estimate ~4–5 engineer-days (M-sized):** go-engineer ~2.5–3.5 d, test-engineer ~1–1.5 d, tech-writer ~0.25–0.5 d. No public SDK/proto/sink/CLI wire contract change; no config key. `voicegod` still links no TTS library.

1. **G1 go-engineer (~1.5 d)** — `internal/ssip/codes.go`, `internal/server/server.go`, `internal/server/session.go`, `internal/dispatch/dispatch.go` (`Request.GroupID` field only), update `internal/server/session_test.go` (`TestSession_BlockBeginEnd`) and default-priority-sensitive tests; run `/gate`.
2. **G2 go-engineer (~1.5–2 d)** — `internal/dispatch/triple.go`, `internal/dispatch/dispatch.go` (emission); update affected dispatch tests (`queue_flow_test.go`, `stop_speak_test.go`, pause tests); depends on G1's field; run `/gate`.
3. **TE1 test-engineer (~1–1.5 d)** — new `internal/server/block_test.go`, `internal/dispatch/block_preemption_test.go`; extend `internal/server/{ordering_scope,pause}_test.go`, `internal/dispatch/{queue_flow,stop_speak,pause_cancel_once}_test.go`; probe-derived conformance vectors from `scripts/probe_speechd_q4.py`; Python/libspeechd + Orca smoke; `/gate`, `/live-test` if daemon/audio touched.
4. **D1 tech-writer/orchestrator (~0.25–0.5 d)** — `docs/WIRE_DIVERGENCES.md`, `SSIP_VERBS.md`, `docs/SPEC_V2.md`, `docs/ROADMAP.md`, `README.md`/release notes.

## 7. Wire divergences to record in `WIRE_DIVERGENCES.md` (D1)

1. G7 deferral removed; BLOCK grouping implemented with `330`/`331`/`332` (same numeric codes under `legacy` profile; no legacy 4xx equivalents).
2. Pending victims evicted by block-member admission receive `703` in voicego; stock 0.12.0 silently drops them (quirk 1).
3. Incoming `NOTIFICATION` while non-`NOTIFICATION` active: voicego emits `225` before its self-`703` (stock may emit `703` before `225`); visibility gated by `SET NOTIFICATION` snapshot.
4. `SET self DEBUG` inside block unprobed; voicego keeps it allowed (ADR-0009 §4.2) pending extended probe.
5. Remaining strict-higher `types.Preempts` deltas (MESSAGE vs TEXT, IMPORTANT queued) unchanged and documented.
6. Default priority change (`TEXT` -> `MESSAGE`) if owner confirms; otherwise document default-TEXT self-preemption.

## 8. Open questions for owner / orchestrator

1. **Default priority `TEXT` -> `MESSAGE`** (Q3): confirm before G1/G2 coding; recommended for stock parity and to avoid default pipelined `SPEAK` self-cancellation. If declined, document divergence and release-note impact.
2. **Pending-victim `703`** (Q1): recommended emitted (divergence); if exact stock parity is required instead, G2 needs a silent-cancel path + session map cleanup and tests expect no event for block-member-evicted pending victims.
3. **NOTIFICATION immediate cancel** (Q2): recommended adopt stock; confirm this behavioral change for clients that currently rely on queued notifications.
4. **Strict-higher `types.Preempts` alignment** (MESSAGE preempts TEXT; IMPORTANT preserves queued MESSAGE/TEXT): probe confirms stock; not included in this amendment. Should it be folded into the same 2.8 landing (~1 d extra) or scheduled separately?
5. **Release assignment:** owner says 2.8 line; exact version (next 2.8 patch/minor) is the orchestrator's call.

## 9. Metrics to validate

- Acceptance criteria in ADR-0009 §7.8; `make test`, `make race` (`internal/server`, `internal/dispatch`), `make vet`, `make fmt-check`, `make verify-ldd`.
- Event invariants under stress: exactly-one-terminal per message id; `225` precedes all events; no `EventSink` under `stateMu`; notification-subscribed vs default-off `703` counts; `preemptions_total`/`RequestCancelled` accounting for equal-priority victims; queue-full admission with preemptible victims succeeds; `502` with zero side effects otherwise.
- No regression in existing queue latency/first-chunk tests; Python/libspeechd client and Orca smoke green; `scripts/probe_speechd_q4.py` reference vectors reproduced with the two documented divergences.
