# SSIP Verb Inventory — voicego

Operator/developer inventory of the verbs, arguments, reply codes and verified
wire behaviour accepted by `voicegod` after the server-side SSIP conformance
wave (2026-12-19), the v2.2 release (2026-12-20), the v2.3 hardening wave
(2026-12-21) and the v2.4 reliability/contract wave (2026-12-21, ADR-0014:
synchronous `SPEAK` UTF-8 validation, `GET PUNCTUATION` plugin default from
`EngineInfo.default_punctuation`, normative engine capability bits, recoverable
`DEAD` quarantine). Source of truth is the code under `internal/server/`,
`internal/ssip/`, `internal/dispatch/`, `internal/types/`, `internal/plugin/`
and `internal/config/`. Behavioural `PAUSE`/`RESUME` landed in v2.2 (ADR-0008);
`BLOCK` grouping, `332` in-block gating and group-aware equal-priority
`TEXT`/`NOTIFICATION` preemption landed in v2.8.5 (ADR-0009 §7, ADR-0002 §7)
and the session default priority is `MESSAGE` (stock parity); `HISTORY`
remains minimal. v2.3 adds the text `SPEAK` body cap (`max_data_bytes`), reply
metadata sanitization, and per-engine/default sink routing with `auto` (no new
SSIP verb; `SET OUTPUT_MODULE` still selects the engine only). Remaining
follow-ups are listed at the end.

## 1. Shape

- **Transports:** UNIX socket, TCP, and mTLS-wrapped TCP/UNIX (see
  `TRANSPORTS.md`, `MTLS_SETUP.md`); per-transport connection limits in
  `[ssip.limits]`.
- **Framing:** text CRLF, plus the optional auto-detected binary framing
  `0xAA 'V' 'G' 0x01` (see `BINARY_SSIP.md`). The same reply/event frames are
  produced for both; binary length-prefixes them. An empty text line is
  ignored; an empty binary command frame (`L == 0`) replies `411 ERR NO
  COMMAND` and keeps the session alive.
- **Parsing:** `ssip.SplitCommand` uppercases the verb and splits arguments on
  whitespace. SPEAK reads a dot-terminated (text) or length-framed (binary)
  data block with dot-stuffing in text mode. Read buffer is sized to
  `[ssip.limits] max_frame_size` (default 1 MiB). Text-mode `SPEAK` data blocks
  are also capped in total decoded size by `[ssip.limits] max_data_bytes`
  (default 4 MiB, raised to at least `max_frame_size` when unset, ceiling
  16 MiB); an over-cap block logs a WARN (`SPEAK data exceeds max_data_bytes,
  closing`) and closes the connection with no reply, because the stream
  position is inside the data block. Binary data frames are bounded by
  `max_frame_size`.
- **Dispatch:** one worker goroutine per `(client, engine, voice)` triple with
  the bounded 5-lane priority queue from ADR-0002; independent triples run
  concurrently. Events are `700 INDEX_MARK`, `701 BEGIN`, `702 END`,
  `703 CANCELED`, `704 PAUSED` and `705 RESUMED` (the latter two are
  notification-gated and emitted only for an observed pause episode on a
  started active message; see §5). Engine session PCM is strictly mono S16LE
  or F32LE (v2.2, ADR-0007); see `docs/PLUGIN_CONTRACT.md` §4.
- **Reply-code profile:** `[ssip] reply_code_profile = "upstream"` (default) or
  `"legacy"` (deprecated voicego 4xx family). Codes in the tables below are
  canonical/upstream; legacy mappings and the full profile table are in
  `docs/WIRE_DIVERGENCES.md` §1. Success (`2xx`) and event (`7xx`) codes are
  identical in both profiles.
- **Per-session state:** `types.WireSettings`, priority, selected engine,
  display name, notification mask and active-message map, seeded from
  `[defaults]`.

## 2. Shared scope grammar

`STOP`, `CANCEL`, `PAUSE`, `RESUME` and `SET` use the same scope parser:
`self`, `all`, or a positive decimal **client UID** (`HISTORY GET CLIENT_ID`
value, never a message id).

| Input | Result |
|---|---|
| `self` or omitted (STOP/CANCEL/PAUSE/RESUME only) | caller |
| `all` | every live session (SET: broadcast to live sessions including caller; reply only to caller) |
| positive integer | session with that client UID (SET: unknown UID -> parameter COULDNT_SET code; STOP/CANCEL/PAUSE/RESUME: success no-op) |
| `0` or negative integer | `406 ERR ID DOESNT EXIST` |
| any other token | `514 ERR PARAMETER INVALID` (legacy `410`) |

`SET` always requires an explicit scope token. Missing-scope leniency applies
only to `STOP`/`CANCEL`/`PAUSE`/`RESUME` (documented in
`docs/WIRE_DIVERGENCES.md`). `SET all` affects only sessions alive at the time
of the command; sessions created later start from `[defaults]`.
`PRIORITY`, `CLIENT_NAME`, `NOTIFICATION` and `HISTORY` accept only `self`.
While a connection is inside a `BLOCK`, `STOP`/`CANCEL`/`PAUSE`/`RESUME`
answer `332` on that connection (see `BLOCK` in §3); the same commands from
another connection outside a block act normally.

## 3. Standard verbs

| Verb | Args | Success | Error(s) | Behaviour |
|---|---|---|---|---|
| `HELLO` | none | `200 OK HELLO` | — | Stateless ack. |
| `SPEAK` | data block follows | `230 OK RECEIVING DATA`, then `225-<id>` / `225 OK MESSAGE QUEUED` on admission | Zero-byte payload: `230` then `227 OK MESSAGE CANCELED` (no `225`, no events). Invalid UTF-8 payload: synchronous `501 ERR INVALID ENCODING` (legacy `412`) with no `225`, no message ID and no events; the session stays open and binary framing stays synchronized. Missing/pre-admission enqueue failure: synchronous single-line `502 ERR QUEUE FULL` / `502 ERR SERVER SHUTTING DOWN` / `502 ERR INTERNAL` (no `225`). Post-admission failure: text `703 CANCELED` event; binary id-carrying `502`/`503` (see `WIRE_DIVERGENCES.md` §4) | Reads payload, validates UTF-8 (after the empty-body `227` check), captures session settings + notification mask snapshot, resolves engine/voice/language via the engine catalog, enqueues; `225` is queued under admission lock before any event. Empty payload is answered `227` after `230`. |
| `CHAR` / `KEY` / `SOUND_ICON` | first arg only (raw token) | `225-<id>` / `225 OK MESSAGE QUEUED` | Missing arg: `510 ERR MISSING PARAMETER` (legacy `411 ERR BAD SYNTAX`); invalid UTF-8: `501 ERR INVALID ENCODING`; pre-admission enqueue failure as SPEAK; post-admission failure as SPEAK | Plain-text lane (`SSML` forced off); `CHAR`/`KEY` map `space` → `" "`; carries `Request.Kind` (proto `UtteranceKind`) to the engine: espeak/espeak-ng emit upstream `tts:char`/`tts:key`/`<audio>` markup, RHVoice/piper speak the mapped token or icon name. |
| `STOP [scope]` | optional scope | `210 OK STOPPED` | `514`/`410` invalid token; `406` numeric `<=0` | Cancels only the currently active request(s) of matching clients/triples (`703`). Queued requests and workers remain; queued work runs after the active request unwinds. Active `703` may arrive before or after `210` on the issuing client. Also clears the target client(s)' pause gate after cancelling active requests (ADR-0008; a paused active message ends `703`, never `705`; queued messages survive and start after the gate clears). |
| `CANCEL [scope]` | optional scope | `213 OK CANCELED` | `514`/`410` invalid token; `406` numeric `<=0` | Retires matching workers: drains queued requests with `703` (no `701`), cancels active requests (`703`), and clears/deletes the target client(s)' pause gate. Next SPEAK gets a fresh worker and (unless separately paused) runs unpaused. |
| `PAUSE [scope]` / `RESUME [scope]` | optional scope | `211 OK PAUSED` / `212 OK RESUMED` | `514`/`410` invalid token; `406` numeric `<=0`; unknown positive UID is a success no-op | Real pause/resume (ADR-0008, implemented in v2.2): sets/clears a level-triggered per-client gate in the dispatcher. `PAUSE self` with no active message still holds that client's later SPEAKs until `RESUME`; `PAUSE all` affects live sessions only (sessions created later start unpaused); duplicate PAUSE/RESUME is idempotent. Pending requests stay queued without events; a started active message gets `704` on an observed pause and `705` on resume (notification-gated), while a not-yet-begun message parks silently and starts on resume. `704`/`705` are advisory; reply-vs-event order with `211`/`212` is unspecified. While paused in audio, the sink lease is paused via `PauseController` (host fallback holds the lease); a paused active lease continues to hold the output module until resume/stop/cancel/preemption/device loss/shutdown (documented limitation). `STOP`/`CANCEL` clear the gate; cancelling a paused message emits `703` (never `705`). |
| `BLOCK BEGIN` / `BLOCK END` | `BEGIN` / `END` | `260 OK INSIDE BLOCK` / `261 OK OUTSIDE BLOCK` | Already inside: `330`; already outside: `331`; missing sub-form: `510`/`413`; unknown: `514`/`410`; in-block gate: `332 ERR NOT ALLOWED INSIDE BLOCK` | Since v2.8.5 (ADR-0009 §7): per-connection `blockGID` from a server-wide monotonic source; messages snapshot `Request.GroupID` and keep it after `BLOCK END` (which does not cancel or flush). While inside a block, top-level `HISTORY`, `STOP`, `CANCEL`, `PAUSE`, `RESUME`, `LIST`, `GET`, `HELP` and `SET` `PRIORITY`/`CLIENT_NAME`/`OUTPUT_MODULE`/`SPELLING` answer `332` before argument/scope/value validation; `BLOCK`, `SPEAK`/`CHAR`/`KEY`/`SOUND_ICON`, `HELLO`, `QUIT`/`BYE`, `X-*` and all other `SET` parameters (including `DEBUG`, not probed) stay allowed. Same-priority `TEXT`/`NOTIFICATION` admission is group-aware: standalone (`GroupID=0`) replaces all same-priority pending/active requests, a block member keeps same-gid FIFO and evicts different-gid requests. One `703` is emitted per evicted pending victim (divergence from stock silent drop); an incoming `NOTIFICATION` while a non-`NOTIFICATION` is active is admitted and canceled immediately (`225` before `703`, no `701`), clearing queued notifications. Scope is per `(client, engine, voice)` triple; see `docs/WIRE_DIVERGENCES.md` §7. |
| `HISTORY GET CLIENT_ID` | none | `245-<client_id>` / `245 OK CLIENT ID SENT` | — | Stable numeric client UID used by libspeechd/Python handshake and numeric scopes. Minimal history surface. |
| `HISTORY` (bare or `GET` without sub-verb) | — | — | `510 ERR MISSING PARAMETER` (legacy `413`) | Malformed HISTORY. |
| `HISTORY <other>` | any other sub-form (`GET LAST`, `GET CLIENT_LIST`, `SORT`, etc.) | — | `380 ERR NOT YET IMPLEMENTED` (legacy `299 OK BUT NOT IMPLEMENTED`) | Full history store/operations remain unimplemented. `SET self HISTORY <value>` also returns `380`/`299`. |
| `LIST OUTPUT_MODULES` / `LIST MODULES` | none | `250-<name>` lines + `250 OK MODULE LIST SENT` | — | Enabled, non-excluded engines in sorted order (lazy/dead included). |
| `LIST LANGUAGES` | none | `247-<canonical-code> <name>` lines + `247 OK LANGUAGE LIST SENT` | No current catalog: `514`/`410` with hint | Current engine's languages; name defaults to canonical code. 247 is voicego's free-slot code. |
| `LIST VOICES` | none | 8 continuation lines + `249 OK VOICE LIST SENT` | — | Fixed symbolic types: `MALE1..FEMALE3`, `CHILD_MALE`, `CHILD_FEMALE`. |
| `LIST SYNTHESIS_VOICES [language [variant]]` | optional filters | `249-<name>\t<language>\t<variant>` lines + `249 OK VOICE LIST SENT` | `>2` filter args or no current catalog: `514`/`410` | Current engine's voices in catalog order. Language filter is case-insensitive with primary-tag fallback; variant is case-insensitive exact, `none` matches empty variant. Empty fields emitted as `none`; nameless voices skipped; empty match still emits `249` terminator. Canonical language output. |
| `LIST` (no sub-form) | — | — | `510 ERR MISSING PARAMETER` (legacy `411`) | — |
| `LIST <unknown>` | — | — | `514 ERR PARAMETER INVALID` (legacy `410`) | — |
| `HELP` | none | 3 continuation lines + `248 OK HELP SENT` | — | Static verb summary. |
| `QUIT` / `BYE` | none | `231 HAPPY HACKING` | — | Acks and closes the session. |
| `GET <param>` | see §4 | `251-<value>` / `251 OK GET RETURNED` | Missing: `510`/`413`; unknown: `514`/`410` | Returns current setting. |
| `SET <scope> <param> <value>` | see §4 | per-param `2xx` | see §4 | Mutates caller or scoped live sessions. |
| `(unknown verb)` | — | — | `500 ERR INVALID COMMAND` (legacy `420 ERR UNKNOWN COMMAND`) | — |
| `(malformed command / bare SET)` | — | — | `500`/`510` canonical; `411`/`413` legacy | — |

## 4. SET and GET parameters

Out-of-range integers for `RATE`, `PITCH`, `VOLUME`, `PITCH_RANGE` are
clamped silently into `[-100, 100]`; `PAUSE_CONTEXT` accepts any signed
integer. Non-integers fail (`511` canonical; legacy per-parameter
COULDNT_SET). `VOICE` and `VOICE_TYPE` clear each other.

| Param | Scope | Value | Success | Canonical errors (legacy in `WIRE_DIVERGENCES.md`) |
|---|---|---|---|---|
| `CLIENT_NAME` | self | non-empty string | `208 OK CLIENT NAME SET` | empty: `311`; all/uid: `514`; missing: `510`. On mTLS sessions cert identity is immutable; display name changes only cosmetics. |
| `PRIORITY` | self | `important`/`message`/`text`/`notification`/`progress` (session default `message`, stock parity, since v2.8.5) | `202 OK PRIORITY SET` | unknown token: `408`; all/uid: `301` |
| `OUTPUT_MODULE` | self/all/uid | known enabled engine, `""` (deferred lookup), or `"default"` (alias for the configured default module / clears the selection, unless an engine is literally named `"default"`) | `216 OK OUTPUT MODULE SET` | Selects the **engine** only (frozen D1) — never an audio sink; there is no SSIP verb for sink selection in v2.3 (the sink comes from the engine's `output_module` override or `[defaults].output_module`, optionally `"auto"`). unknown engine: `312` (fail-fast; includes known-engine hint) + KickSpawn; unknown UID: `312` |
| `LANGUAGE` | self/all/uid | UTF-8 tag; stored canonical (`en_us` -> `en-US`, `zh-hans-cn` -> `zh-Hans-CN`) | `201 OK LANGUAGE SET` | invalid UTF-8: `501`; unknown UID: `302` |
| `VOICE` / `SYNTHESIS_VOICE` | self/all/uid | any string; clears `VOICE_TYPE` | `209 OK VOICE SET` | unknown UID: `309` |
| `VOICE_TYPE` | self/all/uid | one of the 8 symbolic names (case-insensitive); clears `VOICE`; forwarded per request (`proto field 13`); host skips voice-name substitution while active | `209 OK VOICE SET` | invalid: `309`; unknown UID: `309` |
| `RATE` | self/all/uid | int, clamp ±100 | `203 OK RATE SET` | non-int: `511`; unknown UID: `303` |
| `PITCH` | self/all/uid | int, clamp ±100 | `204 OK PITCH SET` | non-int: `511`; unknown UID: `304` |
| `PITCH_RANGE` | self/all/uid | int, clamp ±100; mapped to espeak `RANGE` around baseline 50 | `263 OK PITCH RANGE SET` | non-int: `511`; unknown UID: `340` |
| `VOLUME` | self/all/uid | int, clamp ±100 | `218 OK VOLUME SET` | non-int: `511`; unknown UID: `314` |
| `PUNCTUATION` | self/all/uid | `none`/`some`/`most`/`all`; an explicit value (even `none`) overrides the engine's advertised default for `GET` and is forwarded per message | `205 OK PUNCT MODE SET` | invalid: `514` (legacy `424`); unknown UID: `305` |
| `SPELLING` | self/all/uid | `on`/`off` | `207 OK SPELLING SET` | invalid: `513`; unknown UID: `308` |
| `CAP_LET_RECOGN` | self/all/uid | `none`/`spell`/`icon` | `206 OK CAP LET RECOGN SET` | invalid: `514`; unknown UID: `306` |
| `SSML_MODE` | self/all/uid | `on`/`off` | `219 OK SSML MODE SET` | invalid: `513`; unknown UID: `315` |
| `NOTIFICATION` | self | `<event> on\|off`, events `begin`/`end`/`index_marks`/`pause`/`resume`/`cancel`/`all` | `220 OK NOTIFICATION SET` | unknown event: `316`; bad state: `514`; non-self: `514`; missing: `510`; extra args: `514` |
| `DEBUG` | self/all/uid | `on`/`off` | `262 OK DEBUGGING SET` | invalid: `513`; unknown UID: `317` |
| `PAUSE_CONTEXT` | self/all/uid | any integer | `217 OK PAUSE CONTEXT SET` | non-int: `511`; unknown UID: `313` |
| `HISTORY` | self | any value (ack-only) | — | self with value: `380` (legacy `299`); missing value: `510`/`413`; all/uid: `514` |
| *(unknown)* | — | — | — | `500 ERR INVALID COMMAND` (legacy `410`) |

Missing `SET` parameter/value: `510` canonical (legacy `411` for bare/short
SET, `413` for missing value). Invalid scope follows §2.

### GET parameters

Supported: `OUTPUT_MODULE`, `LANGUAGE`, `VOICE`, `SYNTHESIS_VOICE`,
`VOICE_TYPE`, `RATE`, `PITCH`, `PITCH_RANGE`, `VOLUME`, `PUNCTUATION`,
`SPELLING`, `CAP_LET_RECOGN`, `SSML_MODE`, `PRIORITY`.

- `OUTPUT_MODULE` returns the **effective** engine: explicit SET selection,
  else `[defaults].engine`, else the first enabled engine.
- `LANGUAGE` returns the canonicalized tag; `VOICE_TYPE` returns `NO_VOICE`
  when unset, otherwise uppercase (`FEMALE2`).
- `SPELLING`, `SSML_MODE`: `on`/`off`. `CAP_LET_RECOGN`: `none` when unset.
- `PUNCTUATION`: an explicit `SET PUNCTUATION` on the session always wins
  (including an explicit `none`). Without one, `GET PUNCTUATION` returns the
  effective engine's advertised `EngineInfo.default_punctuation` when the
  cached catalog has a valid canonical value (`none`/`some`/`most`/`all`) and
  the plugin speaks protocol MINOR >= 3; otherwise it returns `none` (empty
  value, old plugin minor, or a lazy engine whose catalog is not yet cached).
  `GET` never marks the value as explicitly set, and `SPEAK` keeps forwarding
  an empty punctuation until an explicit `SET`, so the plugin's own config
  default applies once. Unknown parameter: `514` canonical / `410` legacy; no
  arg: `510`/`413`.

## 5. Notification mask and events

Notifications default **off** (upstream parity). `SET self NOTIFICATION`
updates the session mask; the mask is snapshotted per message at admission so
a later `off` does not suppress events for an already-queued message.
Emission is gated per bit:

- `701 BEGIN` (begin), `700 INDEX_MARK` (index_marks, text sanitized and capped
  at 256 runes), `702 END` (end), `703 CANCELED` (cancel), `704 PAUSED`
  (pause), `705 RESUMED` (resume).
- `704`/`705` are emitted only when the message's admission snapshot has the
  matching `pause`/`resume` notification bit set (both default off). `704` is
  emitted once per observed pause episode of a started active message (one
  that crossed the BEGIN transition, even if `701` was suppressed by the mask);
  a matching `705` is emitted on resume. A queued or active-but-not-yet-begun
  message parks with no `704`/`705`. Fast PAUSE→RESUME coalescing before the
  worker observes the pause emits neither. A message paused then cancelled/
  stopped/preempted/terminated emits no `705` after its terminal. `704`/`705`
  are advisory like `701`/`700`.
- Terminal failures (`OnError`) bypass the mask: text sessions get
  `703 CANCELED` (critical event), binary sessions get the id-carrying `502`/
  `503` multi-line reply. Cancellation `703` from `STOP`/`CANCEL`/preemption
  obeys the message's `cancel` bit.

Ordering on the wire: `225` precedes every event for that message; after
`225`, at most one `701`, `700` marks in chunk order, optional `704`/`705`
pause episodes, and exactly one terminal (`702`, `703`, or binary 5xx). Within
an episode the order is `704` before `705` before the terminal; when paused
then cancelled, `704` precedes `703`. No event follows a terminal. Cancelled
inputs never emit `702`; a request cancelled before first audio never emits
`701`. Every evicted pending victim gets exactly one `703` (including
block-member eviction); an incoming `NOTIFICATION` while a non-`NOTIFICATION`
is active is admitted (`225`) then immediately canceled (`703`, no `701`),
also clearing queued pending notifications. Queued victims' `703` is queued
before the `210`/`213` reply; active requests' `703` is asynchronous and may
appear before or after that reply.
`211`/`212` vs `704`/`705` order is unspecified. A normal `SPEAK` batch is
pipelined per the ADR-0002 queue and 225 barrier.

## 6. X- extension verbs

The `X-` prefix is reserved for voicego. Standard clients never issue one.
Unknown `X-...` verbs get the profile-aware unknown-command reply (`500`
canonical / `420` legacy). All X- replies are framing-agnostic and identical
over text and binary.

| Verb | Args | Success | Errors | Behaviour |
|---|---|---|---|---|
| `X-PING [token]` | optional opaque token (extra ignored) | `280 PONG[ <token>]` | — | Liveness probe; allowed pre-HELLO. |
| `X-CAPABILITIES` | none | continuation lines + `281 OK CAPABILITIES` | — | Runtime snapshot: version, text/binary framing, each bound transport, mTLS flag, enabled engines, implemented extensions. |
| `X-ENGINES` | none | `<name> enabled[ default]` lines + `282 OK ENGINE LIST SENT` | — | Enabled non-excluded engines sorted; `[defaults].engine` marked `default`. |
| `X-LANGUAGES [engine]` | optional engine | `<canonical-code> <name>` lines + `283 OK LANGUAGE LIST SENT` | unknown/excluded engine or extra args: `514`/`410` (engine hint) | Omitted engine uses effective current engine. Lazy engine before spawn emits zero lines + `283 OK`. |
| `X-VOICES [engine [language]]` | optional engine/language | `<name> <gender> lazy` lines + `284 OK VOICE LIST SENT` | unknown/excluded engine, unknown language, `>2` args: `514`/`410` (known-engines or available-languages hint) | Omitted engine uses effective current engine. A single non-engine arg of language shape (or matching a catalog language) filters the current engine. Language matching uses case-insensitive/primary-tag rules. Nameless voices skipped; empty gender -> `unknown`; lazy empty catalog -> zero lines + `284 OK`. |

`X-CAPABILITIES` advertised keys include `version`, `framing: text`,
`framing: binary; format=1; max_frame_size=<bytes>`, one `transport: <name>;
tls=<bool>` per bound transport, `mtls: <bool>`, one `engine: <name>`, and one
`extension: <verb>` for each implemented X- verb (`X-PING`, `X-CAPABILITIES`,
`X-ENGINES`, `X-LANGUAGES`, `X-VOICES`).

## 7. Reply-stream hardening and writer drops

- Replies (`reply`/`replyMulti`, including `225`) and terminal frames (`702`,
  `703`, binary 5xx) are **critical**. `700`/`701`/`704`/`705` are advisory. A full
  512-slot writer channel drops advisory frames with counters/logs; a dropped
  critical frame poisons the session (writer gate closed, up to 100 ms drain,
  then context cancel and connection close so the client observes EOF).
- `WritesDropped()` / `CriticalWritesDropped()` expose the counters.
- Index marks are sanitized (CR/LF/TAB/C0 -> space, invalid UTF-8 replaced,
  max 256 runes) before the `700` event. The same bounds apply to every engine
  and catalog metadata field rendered in replies (`LIST`/`X-*` engine, language,
  voice, variant, gender and hint strings; max 256 runes, invalid UTF-8 -> U+FFFD,
  CR/LF/C0/TAB -> space), and the SSIP writer defensively sanitizes every
  reply/event line (preserving TAB as the `LIST SYNTHESIS_VOICES` separator).
  Engine names accepted from config/discovery are ASCII
  `[A-Za-z0-9][A-Za-z0-9._-]*` and at most 64 bytes.
- Pre-admission enqueue errors (`502`) answer the issuing command directly;
  post-admission failures are transport-safe (`703` text, id-carrying 5xx
  binary), so stock libspeechd/Python reply streams stay aligned.
- Metrics: `RequestAccepted` on admission (per verb), `RequestCompleted` on
  normal end (even if the `end` bit is off), `RequestCancelled` on cancel or
  active teardown, `RequestFailed` with error class on terminal failure.

## 8. Deferred / known stubs

- Engine parameter wave G2–G6/G13 is implemented over engine proto minor 2:
  `PUNCTUATION`, `CAP_LET_RECOGN`, `PITCH_RANGE`, `VOICE_TYPE`, `SPELLING` and
  `CHAR`/`KEY`/`SOUND_ICON` kinds are snapshotted per message. Fields 11–14
  (`pitch_range`, `cap_let_recogn`, `voice_type`, `kind`) are forwarded only
  to plugins speaking minor >= 2; fields 9–10 (`punctuation`, `spelling`) are
  always sent (with the v2.4 capability clearing applied first), but older
  plugins ignore them. For a plugin at effective
  minor < 2 the host logs one WARN per (engine, dropped feature) when the
  client explicitly requested a value (including `CAP_LET_RECOGN none`,
  explicit `PUNCTUATION`, `SPELLING on`, `VOICE_TYPE`, non-zero `PITCH_RANGE`,
  and non-`SPEAK` kinds), and restores `CHAR`/`KEY "space"` to the literal
  `space` token so older plugins speak the word rather than a bare space.
  `VOICE_TYPE` skips host voice-name substitution only when the engine
  advertises minor >= 2 and `caps.supports_voice_type`; since v2.4 a lazy
  engine with no cached catalog yet is conservatively treated as
  `supports_voice_type=false` on its first SPEAK (still forwarding
  `voice_type`), so the host applies the language/default voice tier until the
  catalog is cached. Under plugin contract 1.3
  (v2.4, ADR-0014) capability bits are normative for host behaviour (see
  `docs/PLUGIN_CONTRACT.md` §1.2 rule 7): `supports_ssml=false` gets
  host-stripped plain text with `ssml=false`; `supports_spelling=false`
  clears `spelling` before `Synthesize` while `SET`/`GET SPELLING` session
  state is unchanged; unadvertised index marks (no `700`) and progress
  events are dropped; `reentrant_synthesis=true` is logged once and the host
  still serialises per engine; `supports_cancel=false` means the host never
  calls `Cancel` (stream-context cancellation is the sole stop). If the
  engine cannot be reached (`DEAD`, recoverable or terminal), SPEAK keeps the
  post-admission `703` (text) / id-carrying `503` (binary) behaviour.
  espeak-ng/espeak apply all
  parameters; RHVoice applies punctuation, capitals, voice type (falling back
  to the language default when unresolved) and plain-text spelling and WARNs
  once for pitch range; piper accepts them as no-ops with once-per-process
  WARNs except CHAR/KEY token mapping and language-default voice selection.
  See `docs/WIRE_DIVERGENCES.md` §7.1 for the support matrix.
- `PAUSE`/`RESUME` is implemented in v2.2 (ADR-0008) with the paused-lease
  device-hold limitation documented in §3/§5 and
  `docs/WIRE_DIVERGENCES.md`. A paused active utterance keeps the output-module
  lease until resume, STOP, CANCEL, preemption, device loss or shutdown, so
  other clients' speech on the same output module waits (subject to priority/
  aging; `IMPORTANT` preemption can cancel it with `703` after `704`, no `705`).
  Sinks without `PauseController` use the host fallback (stop writing, hold the
  lease while buffered audio plays out). Pause does not cancel the engine
  stream; HTTP/2 flow control paces it.
- `BLOCK` grouping, `332` in-block error gating and group-aware equal-priority
  `TEXT`/`NOTIFICATION` preemption (G7) are implemented since v2.8.5 (ADR-0009
  §7, ADR-0002 §7); the session default priority is `MESSAGE` (stock parity,
  ADR-0002 §7.5). Remaining related follow-ups: strict-higher `types.Preempts`
  parity with stock (MESSAGE vs TEXT, queued IMPORTANT), full `HISTORY`, and
  paused-lease suspension.
- Full `HISTORY` operations (`GET LAST`, client/message lists, sorting,
  cursors) remain unimplemented (`380`/`299`); only `HISTORY GET CLIENT_ID` is
  supported.
- Legacy reply-code profile is a compatibility switch; canonical upstream
  numbering is the default.
