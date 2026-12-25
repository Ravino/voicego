# voicego — SSIP Wire Protocol Divergences from speech-dispatcher

voicego implements SSIP for drop-in speech-dispatcher compatibility. This
document records verified wire-visible behaviour that differs from (or makes
explicit a choice relative to) upstream speech-dispatcher 0.12.0
`src/server/msg.h` / `parse.c` and the stock libspeechd/Python `speechd`
clients. The server-side SSIP conformance wave implemented the C-1, C-3, C-6,
C-7 and G1/G8/G10/G11/G12/G14 host items; G2–G6 and G13 are implemented over
engine ProtocolMinor 2 (§7, §7.1); and the v2.2 release implements behavioural
`PAUSE`/`RESUME` with `704`/`705` events (ADR-0008, §3) plus the plugin
contract 1.2 / F32LE / prewarm changes (§7.2); and the v2.3 wave adds the
text `SPEAK` body cap, catalog/reply metadata sanitization and mTLS revocation
close semantics without changing SSIP reply codes; and since v2.8.5 G7
(`BLOCK` grouping, `330`/`331`/`332` in-block error gating and group-aware
equal-priority `TEXT`/`NOTIFICATION` preemption, ADR-0009 §7) is implemented
and the session default priority is `MESSAGE` (stock parity). Remaining
follow-ups are strict-higher `types.Preempts` parity (stock `MESSAGE` vs
`TEXT`, queued `IMPORTANT`), full `HISTORY` (`380`/`299`; only `HISTORY GET
CLIENT_ID` is implemented) and paused-lease suspension.

Reference: upstream speech-dispatcher 0.12.0 `src/server/msg.h`,
`src/server/parse.c`, `src/api/c/libspeechd.c` (not vendored in this tree).
Last reviewed: 2026-12-25 (v2.8.5 `BLOCK` grouping/`332` gating/equal-priority
`TEXT`/`NOTIFICATION` preemption, immediate-cancel `NOTIFICATION`, default
priority `MESSAGE`; v2.4 contract 1.3 capability enforcement,
`default_punctuation`/`GET PUNCTUATION`, synchronous invalid-UTF-8 SPEAK
rejection, recoverable `DEAD`; v2.3 text-SPEAK `max_data_bytes` cap,
catalog/reply metadata sanitization, mTLS revocation close without in-band
`402`, sink routing/`auto` not on the wire).

## 1. Reply-code profiles (C-1)

`[ssip] reply_code_profile` selects the error-code numbering:

- `"upstream"` (default; also used when the key is omitted or empty): canonical
  upstream speech-dispatcher codes/phrases.
- `"legacy"`: the deprecated voicego 4xx family retained for existing
  voicego-only clients.
- Any other value fails config validation (`ssip.reply_code_profile`).

Success (`2xx`) and event (`7xx`) codes are identical in both profiles.
The mapping for error replies:

| Condition | upstream (default) | legacy |
|---|---|---|
| COULDNT_SET_PRIORITY (`SET <non-self> PRIORITY`) | `301 ERR COULDNT SET PRIORITY` | `418 ERR COULDNT SET PRIORITY` |
| COULDNT_SET_LANGUAGE (unknown UID) | `302 ERR COULDNT SET LANGUAGE` | `423 ERR COULDNT SET LANGUAGE` |
| COULDNT_SET_RATE (unknown UID) | `303 ERR COULDNT SET RATE` | `428 ERR COULDNT SET RATE` |
| COULDNT_SET_PITCH / VOLUME / PITCH_RANGE | `304` / `314` / `340` | `429` / `430` / `437` |
| COULDNT_SET_PUNCTUATION (unknown UID / invalid value) | `305 ERR COULDNT SET PUNCT MODE` | `424 ERR COULDNT SET PUNCT MODE` |
| COULDNT_SET_CAP_LET | `306 ERR COULDNT SET CAP LET RECOGN` | `426` |
| COULDNT_SET_SPELLING | `308 ERR COULDNT SET SPELLING` | `425` |
| COULDNT_SET_VOICE / VOICE_TYPE | `309 ERR COULDNT SET VOICE` | `427` |
| COULDNT_SET_CLIENT_NAME (empty name) | `311 ERR COULDNT SET CLIENT NAME` | `421` |
| COULDNT_SET_OUTPUT_MODULE | `312 ERR COULDNT SET OUTPUT MODULE` | `422` |
| COULDNT_SET_PAUSE_CONTEXT | `313 ERR COULDNT SET PAUSE CONTEXT` | `432` |
| COULDNT_SET_SSML_MODE / NOTIFICATION / DEBUGGING | `315` / `316` / `317` | `434` / `435` / `436` |
| Unknown priority token | `408 ERR UNKNOWN PRIORITY` | `418 ERR COULDNT SET PRIORITY` |
| Invalid scope parameter, unknown GET param, invalid scope token, non-self scope for self-only params | `514 ERR PARAMETER INVALID` | `410 ERR INVALID PARAM` |
| Invalid enum value for `PUNCTUATION` / `CAP_LET_RECOGN` | `514 ERR PARAMETER INVALID` | per-parameter COULDNT_SET (`424` / `426`) |
| Numeric parameter not an integer | `511 ERR PARAMETER NOT A NUMBER` | per-parameter COULDNT_SET (`428`/`429`/`430`/`437`/`432`) |
| Boolean parameter not on/off | `513 ERR PARAMETER NOT ON OR OFF` | per-parameter COULDNT_SET (`425`/`434`/`436`) |
| Missing parameter | `510 ERR MISSING PARAMETER` | `413 ERR MISSING PARAMETER` |
| Malformed command / bare SET / bare LIST / missing CHAR arg | `500 ERR INVALID COMMAND` or `510 ERR MISSING PARAMETER` | `411 ERR BAD SYNTAX` or `413 ERR MISSING PARAMETER` |
| Unknown SET parameter | `500 ERR INVALID COMMAND` | `410 ERR INVALID PARAM` |
| Unknown verb | `500 ERR INVALID COMMAND` | `420 ERR UNKNOWN COMMAND` |
| Invalid UTF-8 in `SET LANGUAGE` | `501 ERR INVALID ENCODING` | `412 ERR INVALID ENCODING` |
| Invalid UTF-8 in a `SPEAK` text data block (v2.4; checked after `ReadData` and the empty-body `227`, before message ID/`225`/events/enqueue; session stays open) | `501 ERR INVALID ENCODING` | `412 ERR INVALID ENCODING` |
| Unsupported HISTORY form / `SET HISTORY` | `380 ERR NOT YET IMPLEMENTED` | `299 OK BUT NOT IMPLEMENTED` |
| Scope numeric token `<= 0` | `406 ERR ID DOESNT EXIST` | `406 ERR ID DOESNT EXIST` |

Deliberate exceptions that keep their existing codes in both profiles:
pre-admission enqueue failures (`502 ERR QUEUE FULL` /
`502 ERR SERVER SHUTTING DOWN` / `502 ERR INTERNAL`), binary-framing
`503 ERR ENGINE_DEAD`, and the empty binary command frame `411 ERR NO COMMAND`
(see sections 5 and 6). Text-session post-admission failures remain `703`
events (section 4).

### SET OUTPUT_MODULE <unknown>: fail-fast at SET
- upstream: `216 OK` on any name, fails at SPEAK with `502`
- voicego: `312 ERR COULDN'T SET OUTPUT MODULE` (`312` canonical; `422`
  legacy) immediately on an unknown name; the reply includes the known-engine
  hint. Empty value clears the selection and remains a deferred lookup
  (matches upstream). `default` is accepted as an alias for the configured
  default output module: it clears the selection (same deferred lookup as
  empty), so `GET OUTPUT_MODULE` reports the effective default engine and
  `SPEAK` routes there. If a real engine is literally named `default`, it is
  selected as before. Upstream speech-dispatcher stores any name and, when no
  module has that name, falls back to its configured default module per SPEAK
  (`src/server/output.c` `get_some_output_module_by_name`); this keeps stock
  Orca 48.1 (`--speech-system speechdispatcherfactory`, which sends
  `SET OUTPUT_MODULE default`) working without weakening unknown-name
  rejection. An excluded engine resolves as unknown here.
- Rationale: blind-user safety — fail fast instead of a silent stall; `default`
  is the one upstream sentinel stock clients send.
- Since: v2.0.2; canonical numbering since the C-1 profile switch; `default`
  alias added 2026-12-23.

### Lenient numeric handling
- `SET RATE`, `PITCH`, `VOLUME`, `PITCH_RANGE` accept any signed decimal
  integer and clamp silently into `[-100, 100]` with a `2xx` ack. Non-integers
  are rejected (`511` canonical; per-parameter COULDNT_SET in legacy).
- `SET PAUSE_CONTEXT` accepts any signed integer (including negative); a
  non-integer is `511`/`432`.
- Rationale: preserves the existing lenient voicego behaviour (owner decision
  Q3); clamps are documented rather than changed to upstream range errors.

### Missing-scope leniency
`STOP`, `CANCEL`, `PAUSE` and `RESUME` accept an omitted scope token as `self`
(e.g. bare `CANCEL` answers `213 OK CANCELED`). Stock libspeechd/Orca always
send a scope; the leniency keeps existing raw-socket tests and clients working.
`SET` always requires an explicit scope token (`self`, `all` or a client UID).

## 2. Notifications (C-6)

- Notifications default **off** (mask 0), matching upstream
  `GlobalFDSet.notification = 0`. Without `SET self NOTIFICATION ... on`, a
  `SPEAK` produces only `230` and `225` (and any terminal failure, below);
  no `701`/`700`/`702`.
- `SET self NOTIFICATION <event> on|off` accepts `begin`, `end`,
  `index_marks`, `pause`, `resume`, `cancel`, `all` (case-insensitive).
  Unknown event -> `316` canonical (`435` legacy); bad state -> `514`;
  non-self scope -> `514`; missing event/state -> `510`; success -> `220`.
- The mask is snapshotted into each `SPEAK`/`CHAR`/`KEY`/`SOUND_ICON`
  request at admission. Changing the mask after a message is queued does not
  alter that message's events; it applies to later messages.
- Gating: `701` requires `begin`, `700` requires `index_marks`, `702`
  requires `end`, `703` from cancellation requires `cancel`, and `704`/`705`
  require `pause`/`resume` respectively (v2.2, ADR-0008). `704` is emitted
  once per observed pause episode of a started active message; `705` is
  emitted once on resume. Queued or not-yet-begun messages park silently;
  coalesced fast PAUSE→RESUME emits neither; a paused message that is
  stopped/cancelled/preempted/terminated emits no `705` after its terminal.
  Events are advisory and not reordered relative to `211`/`212`.
- **Failure safety exception:** a post-admission terminal failure (`OnError`)
  is always delivered, even when the message's mask is 0. It uses the same
  transport-safe delivery as other terminal errors (text `703`; binary
  id-carrying `502`/`503`).
- No `GET NOTIFICATION` exists (upstream has none). Stock Python `speechd`
  clients subscribe the six events in their handshake; the protocol sequence
  `SET CLIENT_NAME` (208), `HISTORY GET CLIENT_ID` (245), six
  `SET NOTIFICATION ... on` (220), `SPEAK` (230/225/701/702), `QUIT` (231) is
  covered by a raw-frame protocol simulation in
  `internal/server/conformance_test.go`. The stock Python `SSIPClient`
  callback path is not asserted end-to-end; its client-side callback
  registration race is noted in section 6.

## 3. STOP vs CANCEL, scopes and ordering (G8, ADR-0002 amendment)

`STOP`, `CANCEL`, `PAUSE`, `RESUME` and `SET` use the shared scope grammar:

```
self | all | <positive client UID>
```

A numeric token is a **client UID** (the `HISTORY GET CLIENT_ID` value), never
a message id. An unrecognised token is `514 ERR PARAMETER INVALID` (legacy
`410 ERR INVALID PARAM`); `0` or negative is `406 ERR ID DOESNT EXIST`. An
unknown positive UID is a success no-op for `STOP`/`CANCEL`/`PAUSE`/`RESUME`
and a parameter-specific `COULDNT_SET_*` error for `SET`.

- **`STOP [scope]`** (`210 OK STOPPED`) cancels only the *currently active*
  request of matching clients/triples. Pending/queued requests stay queued and
  the worker stays alive; they run after the active request unwinds. Active
  requests emit terminal `703 CANCELED` (never `701`/`702` afterwards if they
  had not begun; a request already past `701` still emits its terminal event).
  This matches upstream active-only STOP. `STOP` also clears the target
  client(s)' pause gate after cancelling active requests: a paused active
  message ends `703` (no `705`), and surviving queued messages start.
- **`CANCEL [scope]`** (`213 OK CANCELED`) retires matching workers: every
  queued request is drained with terminal `703 CANCELED` (no `701`), and any
  active request is cancelled and emits its terminal event. A subsequent
  `SPEAK` from an affected client runs on a fresh worker and is unaffected by
  the earlier `CANCEL` (`CANCEL` also clears/deletes the client's pause gate).
  `CANCEL <msg_id>` is not an SSIP verb; message-id cancellation remains an
  internal dispatcher capability (`CancelMessage`).
- **`PAUSE [scope]`** (`211 OK PAUSED`) and **`RESUME [scope]`**
  (`212 OK RESUMED`) are real in v2.2 (ADR-0008). They set/clear a
  level-triggered per-client dispatcher pause gate; state persists until
  `RESUME`, `STOP`, `CANCEL`, disconnect or shutdown. `PAUSE self` with no
  active message still holds that client's later SPEAKs; `PAUSE all` affects
  only live sessions at command time (new sessions start unpaused); duplicate
  PAUSE/RESUME is idempotent. Commands are acknowledged after the gate update
  for all targets; an idle/unknown positive UID still replies success (`212`
  on RESUME even if not paused). While paused:
  - pending requests stay queued (aging/priority unchanged) and receive no
    events; a not-yet-begun active message parks silently and starts on resume;
  - a started active message in audio pauses the sink lease via
    `PauseController` (ALSA hardware pause with drop fallback; JACK RT paused
    gate; `null` no-op; host fallback stops writing and holds the lease for
    sinks without `PauseController`), emits `704` when the pause is observed,
    and on resume emits `705` (no second `701`) and continues from the
    retained position where supported (ALSA hardware pause and JACK are
    sample-exact; the ALSA drop fallback discards at most the queued hardware
    buffer; the host fallback lets buffered audio play out then goes silent);
    watchdog timers are suspended during pause and reset to the full
    inter-chunk deadline on resume;
  - a higher-priority waiter can preempt a paused lease (`703` after `704`, no
    `705`, residual cancel clears the sink pause); device loss/shutdown
    behaves likewise;
  - a pre-begin attempt paused before first audio is cancelled via the engine
    cancel path and retried on resume with a fresh attempt-unique utterance
    ID, so a late `Cancel` cannot stop the resumed attempt.
  - **Known limitation (divergence from upstream):** a paused in-audio
    utterance keeps its output-arbiter lease until resume, STOP, CANCEL,
    preemption, device loss or shutdown. Other clients' speech on the same
    output module waits behind it (subject to priority/aging/`IMPORTANT`
    preemption); upstream speech-dispatcher can let other clients speak on the
    same output while one client is paused. The paused lease's priority does
    not age; other waiters age normally.
- **`SET` scope** applies to live sessions only: `self` mutates the caller,
  `all` mutates every live session including the caller (the reply still goes
  only to the caller), and a numeric UID mutates exactly one live session.
  Sessions created later start from `[defaults]` and are not affected by an
  earlier `SET all`. `PRIORITY`, `CLIENT_NAME`, `NOTIFICATION` and `HISTORY`
  accept only `self`.
- **Events:** queued victims receive their `703` before the command reply is
  queued. An active request's `703` is emitted asynchronously by its worker,
  so on the issuing client the `703` may arrive before or after the `210`/`213`
  reply; both orders are valid. The same applies to `211`/`212` versus
  `704`/`705`. Per message, `225` precedes any event; `701` is emitted at most
  once; `704` precedes `705` precedes the terminal within an episode; `704`
  precedes `703` when paused then cancelled; and exactly one terminal event is
  emitted.
- **Engine-gate wait:** a queued request waiting behind another client's
  engine gate aborts promptly on its own cancellation and emits `703`; it does
  not disturb the healthy gate owner.

## 4. Post-admission failure delivery and writer policy (Sprint 0, C-7/G14)

### Text sessions: terminal 703 CANCELED
Stock text SSIP clients treat every non-`7xx` line as the reply to their next
command. Once a message is admitted (`225` on the wire), voicego delivers a
terminal async failure as a critical `7xx` event on **text** sessions:

```
703-<msg_id>
703-<client_id>
703 CANCELED
```

The specific error code/cause stays in the server log; text clients cannot
distinguish failure from cancellation on the wire. Binary-framing sessions
receive the id-carrying multi-line 5xx reply instead:

```
502-<msg_id>
502 ERR INTERNAL

503-<msg_id>
503 ERR ENGINE_DEAD
```

`503` is emitted when the engine is DEAD before any gRPC call; other
plugin-layer failures use `502`. Pre-admission enqueue failures are answered
synchronously with a single-line `502` (`ERR QUEUE FULL`, `ERR SERVER SHUTTING
DOWN`, `ERR INTERNAL`) and no `225`/events.

### Writer queue and critical-drop close
Each session writer has a bounded 512-slot strict-FIFO channel. Frame
classification controls drop accounting and failure policy, not wire order:

- **Critical:** every command reply (`reply`/`replyMulti`, including `225`
  queued replies), terminal `702 END`, `703 CANCELED`, binary post-admission
  5xx replies, and error replies. If a critical frame cannot be enqueued
  because the channel is full, the session is poisoned: the writer gate is
  closed, already queued frames get up to 100 ms to drain, then the session is
  cancelled and the connection closed so the client observes EOF instead of a
  silent stall. `CriticalWritesDropped` counts the event.
- **Advisory:** `700 INDEX_MARK`, `701 BEGIN`, `704 PAUSED`, `705 RESUMED`
  (and non-terminal events). A drop on a full channel is counted/logged
  (`WritesDropped`) and does not close the session.

### Index-mark and catalog-metadata sanitization
Engine-provided index-mark names in `700` events are capped at 256 runes and
every CR, LF, TAB or C0 control (rune value < 0x20) is replaced with a
space; invalid UTF-8 is replaced with U+FFFD before
sanitization. Since v2.3 the same bounds apply to every engine/catalog
metadata field rendered into replies (`LIST OUTPUT_MODULES`,
`LIST SYNTHESIS_VOICES`, `LIST LANGUAGES`, `X-ENGINES`,
`X-CAPABILITIES`, `X-LANGUAGES`, `X-VOICES`, and known-engine/language hints):
each field is capped at 256 runes with invalid UTF-8 replaced by U+FFFD and
CR/LF/C0 controls (including TAB) replaced by spaces. The SSIP writer also
sanitizes every reply and event line as defence in depth, preserving TAB as
the `LIST SYNTHESIS_VOICES` field separator and not truncating static replies
(such as `HELP`). Engine names in root config and discovery are stricter:
ASCII `[A-Za-z0-9][A-Za-z0-9._-]*`, at most 64 bytes. This prevents a
misbehaving engine or third-party catalog from breaking line framing or
injecting a forged SSIP frame.

### Text SPEAK data-body cap (`max_data_bytes`, v2.3)
A text-framed `SPEAK` data block is capped in total decoded size by
`[ssip.limits].max_data_bytes` (default 4 MiB; when unset, at least
`max_frame_size`; ceiling 16 MiB). The decoded size counts dot-unstuffed bytes
plus the newline inserted between lines. When a block would exceed the cap,
the server does not buffer further, logs a WARN (`SPEAK data exceeds
max_data_bytes, closing`), and closes the connection; it does not reply with a
new code or resynchronize, because the session is mid-data-block. Binary-framed
data is bounded by `max_frame_size` (validation enforces
`max_data_bytes >= max_frame_size`).

### Empty SPEAK payload
A zero-byte SPEAK data block (text `.`-terminated empty payload or binary
empty data frame) is answered with `230 OK RECEIVING DATA` followed by a
single-line `227 OK MESSAGE CANCELED`. No message id/`225` is sent and no
lifecycle events are emitted.

### Effective GET and HISTORY
- `GET OUTPUT_MODULE` returns the *effective* engine: explicit `SET
  OUTPUT_MODULE` selection, else `[defaults].engine`, else the first enabled
  engine (never an empty continuation when an engine exists).
- `GET LANGUAGE` returns the canonicalized tag (section 5).
- `GET VOICE_TYPE` returns `NO_VOICE` when unset, otherwise the uppercase
  symbolic name.
- `HISTORY GET CLIENT_ID` returns `245-<client_id>` + `245 OK CLIENT ID SENT`.
  A bare `HISTORY` or `HISTORY GET` without a sub-verb is `510` canonical /
  `413` legacy. Every other HISTORY sub-form (`GET LAST`, `GET CLIENT_LIST`,
  `SORT`, ...) is `380 ERR NOT YET IMPLEMENTED` canonical / `299 OK BUT NOT
  IMPLEMENTED` legacy. `SET HISTORY` likewise replies not-implemented.
- `GET <unknown>` is `514` canonical / `410` legacy. `GET` without a param is
  `510` / `413`.
- `LIST` without a sub-form is `510` canonical / `411` legacy; an unknown LIST
  sub-form is `514` / `410`.
- `HELLO` remains a stateless `200` ack; `QUIT`/`BYE` reply `231 HAPPY
  HACKING` and close.

## 5. Languages, catalogs, LIST and X- extension verbs (G11/G12)

### Language tag normalization
Language tags are normalized at server, plugin-catalog and matching
boundaries:

- trim whitespace; replace `_` with `-`; strip redundant empty handling;
- lowercase the primary language subtag; Titlecase a 4-letter script subtag;
  uppercase a 2-letter or 3-digit UN M.49 region subtag (`US`, `419`);
  lowercase variants;
- malformed tags fall back to ASCII-lowercased trimmed text;
- matching is case-insensitive and allows primary-tag fallback when one side
  has no region subtag (e.g. `en` matches `en-US` and `en-GB`; `ru-RU` matches
  `ru`; numeric regions count as regions, so `es-419` does not match `es-ES`
  or `es-MX`; `en-US` does not match `en-GB`).

Catalog indexes (`hasLanguage`, `hasVoice`, `voicesForLanguage`,
`defaultVoiceForLanguage`, `LIST`/`X-` output, and plugin-side catalog keys)
use the normalized/canonical form. Emitted tags are canonical (`en-us` ->
`en-US`, `zh-hans-cn` -> `zh-Hans-CN`). `SET self LANGUAGE` rejects invalid
UTF-8 (`501`/`412`) and stores the canonical tag; `GET LANGUAGE` returns it.

### `LIST` forms
- `LIST OUTPUT_MODULES` / `LIST MODULES`: `250-<name>` lines for enabled,
  non-excluded engines (lazy/dead engines included), terminated by
  `250 OK MODULE LIST SENT`.
- `LIST VOICES`: fixed 8 symbolic voice types (`MALE1..FEMALE3`,
  `CHILD_MALE`, `CHILD_FEMALE`), `249` framing, `249 OK VOICE LIST SENT`.
- `LIST LANGUAGES`: current engine's languages as `247-<canonical-code>
  <human-name>` lines (name defaults to code), terminated by `247 OK LANGUAGE
  LIST SENT` (voicego uses the free 247 slot, not an upstream code).
- `LIST SYNTHESIS_VOICES [language [variant]]`: current engine's voices as
  `249-<name>\t<canonical-language>\t<variant>` TAB-separated lines, terminated
  by `249 OK VOICE LIST SENT`. With no filter, all voices in catalog order. The
  optional language filter uses the normalized/primary-tag rule; the optional
  variant filter is case-insensitive exact, with literal `none` matching an
  empty variant. Empty language/variant fields are emitted as `none`; nameless
  voices are skipped. An empty match still emits the `249` terminator. More
  than two filter arguments is `514`/`410`; no current catalog is a
  `514`/`410` reply with a known-modules hint.

### `X-LANGUAGES` / `X-VOICES` defaults
- `X-LANGUAGES [engine]` (`283`): omitted engine uses the session's effective
  current engine; lines are `283-<canonical-code> <human-name>`, then
  `283 OK LANGUAGE LIST SENT`. Unknown or excluded engine is `514`/`410` with
  a known-engines hint; extra args are invalid. A lazy engine with no
  sub-catalog yet emits zero lines and `283 OK`.
- `X-VOICES [engine [language]]` (`284`): omitted engine uses the effective
  current engine; a single argument that is not a known engine is treated as a
  language filter for the current engine when it matches a catalog language or
  has BCP-47 shape. Without a language, all voices of the engine are listed;
  with one, only matching voices (normalized/primary fallback). Lines are
  `284-<name> <gender> lazy` (gender defaults to `unknown`; nameless voices
  skipped), then `284 OK VOICE LIST SENT`. Unknown/excluded engine or unknown
  language is `514`/`410` with a hint (available languages for the latter);
  more than two args is invalid; a lazy empty catalog emits zero lines + `284
  OK`.
- Unknown/other `X-` verbs use the profile-aware unknown-command reply
  (canonical `500`, legacy `420`).

## 6. Reply-stream compatibility and framing

- **225 barrier.** Admission invokes the session callback under the worker's
  queue state lock after the request is in its lane and before the worker
  wakes; the callback queues `225 OK MESSAGE QUEUED` (`225-<msg_id>`). Events
  (`700`/`701`/`702`/`703`/binary error) therefore cannot overtake `225` on
  the FIFO writer. EventSink callbacks never run under the queue lock.
- **Normal utterance order:** after `225`, at most one `701 BEGIN`, zero or
  more `700 INDEX_MARK` in chunk order, zero or more `704 PAUSED` followed by
  `705 RESUMED` episodes, then exactly one terminal event (`702 END`,
  `703 CANCELED`, or binary 5xx). No event follows the terminal.
- **Cross-message preemption:** a queued request preempted by a strictly
  higher-priority admission receives `703` on the cancel path; per-message
  ordering holds, but the new request's `701` is not ordered after the
  victim's `703` when the worker is already active.
- **Client callback race:** stock Python `speechd` registers its message
  callback only after parsing `225`; an immediately following event can still
  be discarded by the client for an unknown id. The server barrier cannot
  close that client-side race.
- **Framing:** text CRLF and binary `0xAA 'V' 'G' 0x01` framing carry the same
  frames; continuation lines are length-prefixed only in binary. An empty
  **binary** command frame (`L == 0`) is answered `411 ERR NO COMMAND` (both
  profiles) and the session stays usable. An empty **text** line is ignored
  without a reply (historical behaviour). A non-empty line with no verb uses
  the profile-aware bad-syntax reply.

## 7. Resolution roadmap / remaining divergences

- The C-1 canonical reply-code profile is implemented and is the default;
  `legacy` is a compatibility switch and may be removed in a later major
  release.
- Engine parameter wave G2–G6/G13 is implemented over engine protocol
  since ProtocolMinor 2 (`SynthRequest` fields 11–14: `pitch_range`,
  `cap_let_recogn`, `voice_type`, `kind`). Since v2.4 (contract MINOR 3,
  ADR-0014) capability bits are enforced host-side rather than advisory:
  `supports_ssml`, `supports_spelling`, `supports_index_marks`,
  `supports_progress`, `supports_voice_type` and `supports_cancel`
  normatively shape host behaviour (markup stripped, spelling cleared,
  marks/progress dropped, `Cancel` RPC skipped, lazy uncached `voice_type`
  treated conservatively false); `reentrant_synthesis` remains serialised
  (deferred concurrency). `supports_punctuation`, `supports_cap_let_recogn`,
  `supports_pitch_range` and `sharing_mode` remain advisory per-request hints
  (`PLUGIN_CONTRACT.md` §1.2 rule 7). For a
  plugin at effective minor < 2 the host forwards fields 9 (`punctuation`) and
  10 (`spelling`) unchanged for wire compatibility — older plugins ignore them
  — withholds fields 11–14, and restores `CHAR`/`KEY "space"` to the
  pre-minor-2 literal `space` token. Explicitly requested values are logged at
  WARN once per (engine, dropped feature): non-empty `punctuation` (including
  `none`), `spelling=true`, non-zero `pitch_range`, non-empty `cap_let_recogn`
  (including `none`), `voice_type`, and non-`SPEAK` `kind`. `VOICE_TYPE` skips
  host voice-name substitution only when the plugin advertises minor >= 2 and
  `Capabilities.supports_voice_type`; otherwise the host applies the
  language/default voice tier. Per-engine behaviour is in §7.1 below.
- `BLOCK` grouping (G7) is implemented since v2.8.5 (ADR-0009 §7): a
  per-connection `blockGID` from a server-wide monotonic source, `260`/`330`
  for `BEGIN`, `261`/`331` for `END`, and the probe-confirmed `332` in-block
  gate (top-level `HISTORY`/`STOP`/`CANCEL`/`PAUSE`/`RESUME`/`LIST`/`GET`/
  `HELP`, and `SET` `PRIORITY`/`CLIENT_NAME`/`OUTPUT_MODULE`/`SPELLING`);
  `SET DEBUG` stays allowed (not probed). Messages snapshot `Request.GroupID`
  at admission and keep it after `BLOCK END`. Equal-priority `TEXT`/
  `NOTIFICATION` grouping follows ADR-0002 §7.2–§7.4, and the session default
  priority is now `MESSAGE` (stock parity). Documented divergences from stock
  0.12.0: voicego emits one `703` for every evicted pending victim (stock
  silently drops block-member-evicted pending requests); an incoming
  `NOTIFICATION` while a non-`NOTIFICATION` is active is admitted and canceled
  immediately with `225` before `703` (stock may emit events before `225`);
  BLOCK scope is per `(client, engine, voice)` triple, so a block spanning
  engines/voices is not atomic; the `legacy` reply profile reuses the numeric
  `330`/`331`/`332` codes; strict-higher `types.Preempts` keeps voicego's
  current table (stock `MESSAGE` also preempts `TEXT` and clears queued
  `TEXT`/`NOTIFICATION`/`PROGRESS`; stock `IMPORTANT` leaves queued
  `MESSAGE`/`TEXT`) — aligning those rows is a remaining follow-up.
- Full `HISTORY` (`GET LAST`, client/message lists, sorting, cursors) remains
  unimplemented (`380`/`299`); only `HISTORY GET CLIENT_ID` is supported.
- Behavioural `PAUSE`/`RESUME` is implemented (see §3), including the documented
  paused-lease output-device hold limitation; there is no ack-only pause mode.
- Intentional safety divergences above (fail-fast OUTPUT_MODULE, text `703`
  terminal failures, pre-admission `502`, critical-drop connection close)
  remain by design.
- The bounded per-triple priority queue, preemption, active-only `STOP`,
  cancel-drains-queue `CANCEL` and per-module sink ownership follow
  `docs/adr/0002-bounded-priority-queue.md` (amended) and
  `docs/adr/0001-output-sink-ownership.md`.
- **mTLS revocation close (v2.3):** evicting a revoked live session aborts the
  transport connection asynchronously and writes no in-band SSIP message (no
  raw `402 ERR CERTIFICATE REVOKED` line). Clients must treat connection close
  as revocation/rejection; a binary-framed session never receives injected
  text. The pre-session TLS handshake rejection path keeps its best-effort
  `402 ERR TLS HANDSHAKE FAILED` line.
- **Sink routing (v2.3):** SSIP `SET OUTPUT_MODULE` still selects the engine
  only. Per-engine `output_module` overrides and `"auto"` fallback
  (`pipewire -> alsa -> jack2 -> null`) are host configuration/runtime
  behaviour with no new wire verb or reply code; see `docs/CONFIG.md` and
  `docs/DEPLOYMENT.md`.
- **v2.4 engine reliability/contract notes:** no SSIP reply code or verb was
  added. Wire-visible changes are: `GET PUNCTUATION` before an explicit `SET`
  now reports the effective engine plugin's configured `default_punctuation`
  when the plugin reports protocol MINOR ≥ 3 and the token is canonical
  (otherwise `none`; `SPEAK` still forwards `""` until an explicit `SET`, and
  `GET` never sets the explicit flag); a `SPEAK` text data block with invalid
  UTF-8 is rejected synchronously (`501`/`412`) with the session kept open; a
  recoverable `DEAD` engine (quarantine/probe, ADR-0014) fast-fails `SPEAK`
  with the existing `503 ERR ENGINE_DEAD`/`703` and may recover later; and
  capability bits are enforced host-side (no wire change: plugins receive
  plain text when `supports_ssml=false`, `spelling=false` when
  `supports_spelling=false`, and no `Cancel` RPC when `supports_cancel=false`).

### 7.1 Per-engine parameter support (ProtocolMinor 2)

Server snapshot semantics: `PUNCTUATION` is forwarded only after an explicit
`SET PUNCTUATION` (`""` before that keeps the plugin TOML default);
`CAP_LET_RECOGN`/`VOICE_TYPE` are `""` when unset; `PITCH_RANGE` 0 is the
native default; `KIND` is TEXT for `SPEAK`. `CHAR`/`KEY` map exact `"space"` →
`" "` for minor-2 plugins; the dispatcher restores `"space"` for minor-1
plugins whose protocol has no `kind`, so old plugins speak the word instead of
a silent bare space. Invalid UTF-8 is `501`. `VOICE_TYPE` selection skips host
voice-name substitution only when the plugin advertises minor >= 2 and
`Caps.supports_voice_type`; otherwise the host resolves the language default
voice (a lazy, not-yet-cached engine's unknown metadata is treated
conservatively as false for its first SPEAK, then delegated once the catalog is
cached). Since v2.4 `GET PUNCTUATION` without an explicit `SET` returns the
effective engine's canonical plugin `default_punctuation` (plugin minor ≥ 3)
or `none`; an explicit `SET PUNCTUATION` (including explicit `none`) wins.
Engines that support `voice_type` fall back from an unresolved type to
the language default, then the plugin default (espeak-ng/classic also keep the
current library voice if no default is configured). Per-request punctuation /
capitals / range caches advance only when the engine setter succeeded, so a
failed call is retried on the next request.

| Parameter | espeak-ng / classic espeak | RHVoice | piper |
|---|---|---|---|
| `PUNCTUATION` | per-request `espeak_SetParameter(espeakPUNCTUATION)` (`all→all`, `most/some→some`, `none→none`), cached and applied only on change; cache advances only on success. espeak-ng 1.52's legacy call returns -1 but applies the value (verified via `espeak_GetParameter` and PCM). | mapped per message (`most→some`) | unsupported; ignored with WARN once per process (non-`none`) |
| `CAP_LET_RECOGN` | `none→pitch rise` (default 800 Hz; 1/2 coerced to 0), `spell→2`, `icon→1`; cached/applied on change; cache advances only on success | `none→off`, `spell→word`, `icon→sound` | unsupported; WARN once per process (non-`none`) |
| `PITCH_RANGE` | mapped around baseline 50 (`-100→0`, `0→50`, `+100→100`); espeak-ng applied in `prepare`, classic via `SetParameter(RANGE)` only on change (cache advances only on success) | unsupported; WARN once per process | unsupported; WARN once per process |
| `VOICE_TYPE` | `espeak_SetVoiceByProperties` gender/variant/age matching upstream; legacy `EE_NOT_FOUND=2` maps to `ErrVoiceNotFound` and falls back. On espeak-ng 1.52 `child_male`/`child_female` both resolve to the female2 variant (upstream-identical mapping; library behaviour). | catalogue gender match for language (male/female ordinal); `child_*` picks first matching gender + WARN once (no age metadata); unresolved type falls back to the language default, then plugin default (no cross-language candidate fallback) | unsupported; WARN once per process; empty voice selects the catalogue's per-language voice before the plugin default |
| `SPELLING` | plain text rewritten per rune to `<say-as interpret-as="tts:char">&#N;</say-as>`; SSML input left untouched | plain text rune-separated; SSML left untouched | unsupported; ignored with WARN once per process |
| `CHAR`/`KEY` | upstream `tts:char` / `tts:key` markup (key table `space`/`tab`/`underscore`/`double-quote`); minor-1 plugins receive literal `space` for `"space"` | mapped token spoken as text | mapped token spoken as text |
| `SOUND_ICON` | `<audio src>` only when `sound_icons_dir` holds `<name>.wav/.ogg`, else name as text | icon name spoken as text | icon name spoken as text |

### 7.2 v2.2 engine protocol, F32LE and prewarm notes

These are Layer-2/audio changes that do not alter SSIP reply codes but are
visible to engine plugin authors and audio diagnostics:

- **Engine plugin contract 1.2:** protocol MAJOR 1 / MINOR 2 is frozen with an
  additive-only policy; effective minor is `min(host, plugin)`; raw plugins
  advertising version 0/minor 0 are treated as protocol 1.0; MAJOR != 1 is
  rejected per engine. Engine PCM is strictly mono (`channels == 1`), non-empty
  chunks must be `PCM_S16LE` or `PCM_F32LE` with `sample_rate > 0` and
  frame-aligned length, format/rate/channels stay constant per `Synthesize`,
  and unknown enum values are never coerced. Violations are post-admission
  failures (text `703 CANCELED`; binary id-carrying `502`). See
  [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) §4.
- **F32LE:** both PCM encodings are accepted end-to-end by the ALSA and JACK
  sink adapters (the SDK also validates before sending). F32LE is little-endian
  IEEE-754 float32; NaN/±Inf become 0, samples clamp to `[-1, 1]`, and
  round-to-nearest S16 conversion maps `-1 → -32768`, `+1 → +32767` with no
  dithering. Unknown encodings/channels/rates yield `ErrFormatMismatch`; sink
  `achieved` reporting remains S16LE.
- **Prewarm:** `[server].sink_prewarm` opens the sink at the default engine's
  advertised `default_format` (S16LE or F32LE) when the format is mono; only an
  unknown or non-mono format skips prewarm. Mismatch discard/reopen behaviour
  from earlier releases is retained.
- **Warmup:** after an eager engine reaches READY at boot, the supervisor sends
  one discarded `Synthesize` with text `"warmup"`, empty voice and utterance
  ID `warmup-<name>`; failure logs WARN and leaves the engine READY. Respawned
  and lazy engines are not warmed. Plugins must tolerate this call.
- **Discovery/config:** `plugin_dir` and per-engine `config` are optional;
  discovery searches `plugin_dir` (prepended), per-user
  `$XDG_DATA_HOME/voicego/plugins` (fallback
  `$HOME/.local/share/voicego/plugins`), `/usr/local/libexec/voicego`, then
  `/usr/libexec/voicego`; resolved binary and parent directory must not be
  group/world writable; unconfigured binaries are never executed. `validate =
  "warn"|"strict"` is wired. See [`CONFIG.md`](CONFIG.md) and
  [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) §2.
