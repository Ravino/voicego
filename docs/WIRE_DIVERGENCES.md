# voicego — SSIP Wire Protocol Divergences from speech-dispatcher

voicego implements SSIP for drop-in speech-dispatcher
compatibility. The implementation is faithful to upstream
wire semantics with a small set of intentional and
pre-existing divergences documented here.

Reference: upstream speech-dispatcher 0.12.0 `src/server/msg.h` and
`src/api/c/libspeechd.c` (not vendored in this tree).
Last reviewed: 2026-12-19 (Sprint 0).

## 1. Error code family — 4xx vs 3xx (pre-existing)

voicego uses 4xx codes for COULDNT_SET_* errors where
upstream speech-dispatcher uses 3xx:

| Error                       | upstream | voicego |
|-----------------------------|----------|---------|
| ERR_COULDNT_SET_PRIORITY    | 301      | 418     |
| ERR_COULDNT_SET_LANGUAGE    | 302      | 423     |
| ERR_COULDNT_SET_RATE        | 303      | 428     |
| ERR_COULDNT_SET_PITCH       | 304      | 429     |
| ERR_COULDNT_SET_PUNCT_MODE  | 305      | 424     |
| ERR_COULDNT_SET_OUTPUT_MOD  | 312      | 422     |
| ERR_COULDNT_SET_PAUSE       | 313      | 432     |
| ERR_COULDNT_SET_VOLUME      | 314      | 430     |
| ERR_COULDNT_SET_SSML        | 315      | 434     |
| ERR_COULDNT_SET_NOTIFICATION| 316      | 435     |

Source: internal/ssip/codes.go (predates v2.0.1).

Wire phrases match upstream verbatim. Only numeric codes
differ.

Impact: clients branching on 3-digit code class (2xx/4xx/5xx)
are unaffected. Clients branching on specific numeric codes
(e.g. `if code == 312`) will see different responses from
voicego vs speech-dispatcher.

Observed clients tested:
- speechd Python library: class-based branching, unaffected
- Orca: class-based branching via SSIPCommunicationError,
  unaffected
- spd-say: minimal branching, unaffected

## 2. Intentional safety divergences (v2.0.2+)

### SET OUTPUT_MODULE <unknown>: fail-fast at SET
- upstream: 216 OK on any name, fails at SPEAK with 502
- voicego v2.0.2+: 422 immediately on unknown name
- Rationale: voicego is optimized for blind operators where
  silent stalls are catastrophic. Fail-fast on SET surfaces
  engine-name mismatches immediately.
- Since: v2.0.2
- Empty value preserved as deferred lookup (matches upstream)

### Post-admission failures on text sessions: terminal 703 CANCELED (Sprint 0)

Stock text SSIP clients (Python `speechd` 0.12.0, `libspeechd`) treat
every line whose code class is not `7xx` as the reply to their next
command. An unsolicited bare `502`/`503` line therefore shifts every
subsequent reply by one and silently desynchronises the connection.

Once a message has been admitted (its `225 OK MESSAGE QUEUED` is on the
wire), voicego therefore delivers a terminal failure for that message id
as a critical 7xx event on **text** sessions:

```
703-<msg_id>
703-<client_id>
703 CANCELED
```

This applies to asynchronous synth/sink/engine failures (`OnError`) after
admission. On text sessions the specific error code and cause are not
sent on the wire (the server logs the failure where it has detail).
`703 CANCELED` is also the code used for client-initiated cancellation,
so a text client cannot distinguish a failure from a cancel on the wire.

**Binary-framing sessions** (a voicego extension, see
`BINARY_SSIP.md`) preserve the id-carrying multi-line 5xx reply for these
post-admission failures:

```
502-<msg_id>
502 ERR INTERNAL

503-<msg_id>
503 ERR ENGINE_DEAD
```

Rationale: blind-user safety — an error must reach the client without
breaking the reply stream of a stock libspeechd client. Supersedes the
earlier behaviour where text sessions received a bare `502`/`503` for
asynchronous failures.

### Pre-admission enqueue failures: synchronous single-line 502 (Sprint 0)

A dispatcher `Enqueue` failure is refused **before admission**: no `225`
is queued and no 7xx event is emitted (the dispatcher never sees the
request). The session replies synchronously to the `SPEAK`, `CHAR`,
`KEY` or `SOUND_ICON` command with a single-line `502` reply in both
text and binary framing:

```
502 ERR QUEUE FULL
502 ERR SERVER SHUTTING DOWN
502 ERR INTERNAL
```

The specific message is not id-tagged (no message id was admitted). The
bare synchronous `502 ERR QUEUE FULL` is the transient-pressure signal
that stock clients and voicego-orca's bounded retry expect. This is the
one case where a non-7xx error is still sent after `SPEAK` on a text
session; it answers the pending command directly, so it does not shift
the reply stream.

### STOP/CANCEL scope grammar and errors (ADR-0002)

`STOP` and `CANCEL` accept an optional leading scope token:

```
STOP   [self | all | <client_uid>]
CANCEL [self | all | <client_uid>]
```

- Absent or `self` targets the issuing client; `all` targets every connected
  client; a numeric token targets the client with that **client UID** (the
  `HISTORY GET CLIENT_ID` value, not a message id).
- An unrecognised token returns `410 ERR INVALID PARAM`; a numeric token
  `<= 0` returns `406 ERR ID DOESNT EXIST`. Success replies are `210 OK
  STOPPED` / `213 OK CANCELED`.
- Matching requests are cancelled: active requests receive terminal
  `703 CANCELED`, and queued requests are drained with `703 CANCELED`
  without a `701 BEGIN`. `STOP` currently has the same scope/cancel effect
  as `CANCEL` (ADR-0002 §2.3); upstream `STOP` is active-only, and that
  divergence is tracked for a future ADR amendment.
- A SPEAK sent after `STOP`/`CANCEL` runs on a fresh worker and is not
  affected by the earlier command.

**Reply vs `703` ordering.** Queued victims receive their `703` before the
command reply is queued, but an active request's `703` is emitted
asynchronously by its worker: on the same client the `703` may be observed
either before or after the `210`/`213` reply. Both orders are valid, as with
upstream asynchronous events. Per message the `225` barrier still holds and a
cancelled request never emits `701`/`702`.

### Reply and event ordering guarantees (Sprint 0, extended by ADR-0002)

- **225 barrier.** For `SPEAK`, `CHAR`, `KEY` and `SOUND_ICON`, a
  successful `Dispatcher.Enqueue` invokes the session's admission callback
  under the worker's queue state lock after the request is in its lane and
  before the worker is woken; the callback queues `225 OK MESSAGE QUEUED`
  (`225-<msg_id>` continuation line). The message's `225` is therefore on
  the FIFO writer channel before its first event:
  `700`/`701`/`702`/`703`/error frames cannot overtake it (for frames
  that are actually enqueued; frames dropped under writer backlog are
  covered by the accepted ADR-0002 limitation). EventSink callbacks are
  never invoked under the queue lock.
- **Cross-message preemption order.** A queued request preempted by a
  newly admitted higher-priority request receives its `703` on the same
  path as cancellation; per-message order is guaranteed, but the new
  request's `701` is not ordered after the victim's `703` when the worker
  is already active.
- **Client callback race remains.** Stock Python `speechd` registers its
  callback for a message only after parsing `225`; if an event arrives
  immediately after `225`, the client can still discard it for an unknown
  message id. The server barrier cannot close that client-side race.
- **Normal utterance order.** After `225`: at most one `701 BEGIN`,
  zero or more `700 INDEX_MARK` events in chunk order, then exactly
  one terminal event (`702 END`, `703 CANCELED`, or a binary 5xx).
- **Enqueue failure order.** No `225` and no terminal 7xx event; the
  single-line synchronous `502` above answers the command.
- **Empty frames.** An empty **binary** command frame (`L == 0`) is
  answered with `411 ERR NO COMMAND` and the session remains usable.
  An empty **text** line is ignored without a reply (historical
  behaviour).

## 3. Resolution roadmap

- 4xx-vs-3xx canonicalization: candidate for v2.1.0 wire
  release. Will be a breaking change for any voicego-only
  clients depending on 4xx codes.
- v2.1.0 may add a compatibility flag to emit canonical 3xx
  codes (TBD architectural decision).
- Intentional safety divergences (section 2) are permanent
  by design — they prioritize blind-user safety over 1:1
  upstream parity.
- The bounded per-triple priority queue, preemption and scoped STOP/CANCEL
  are implemented per `docs/adr/0002-bounded-priority-queue.md`; per-module
  sink ownership is implemented per `docs/adr/0001-output-sink-ownership.md`.
  Remaining follow-up: upstream `STOP` is active-only while voicego `STOP`
  currently drains queued work like `CANCEL`; this needs an ADR amendment
  before claiming full upstream conformance.
