# SSIP Verb Inventory — voicego (Phase 2)

Read-only audit snapshot. Source of truth: the code at tag
`voicego-phase2-complete`. All `file:line` citations below point at the
current tree under `internal/server/`, `internal/ssip/`, and
`internal/types/`. Do not treat this as a spec — it is an inventory of
what the server *actually* accepts today.

## 1. Current shape

- **Transport:** text SSIP over a single UNIX domain socket
  (`net.Listen("unix", …)` in `cmd/voicegod/main.go:222`). No TCP, no
  TLS, no binary framing.
- **Framing:** CRLF-terminated command lines; SPEAK payloads are a
  dot-terminated data block with SMTP/NNTP dot-stuffing. One reader per
  session.
  - Command read: `internal/ssip/parser.go:33` (`Reader.ReadCommand`).
  - Data-block read: `internal/ssip/parser.go:60` (`Reader.ReadData`).
  - Verb/arg split: `internal/ssip/parser.go:92` (`SplitCommand`) —
    upper-cases the verb, splits args on whitespace via `strings.Fields`.
- **Dispatch:** a single `switch` on the upper-cased verb in
  `session.handle` (`internal/server/session.go:303`). There is exactly
  one parser and one dispatch table; no per-transport or per-version
  branching.
- **Reply codes:** centralised in `internal/ssip/codes.go`, numbers and
  text aligned to speech-dispatcher `src/server/msg.h` so libspeechd
  clients (spd-say, Orca, gorca) work unchanged.
- **Per-session state:** `types.WireSettings` + `Priority` + `engineName`
  held on the `session` struct (`internal/server/session.go:50-63`),
  seeded from the TOML `[defaults]` block
  (`defaultsToWire`, `internal/server/session.go:121`).

## 2. Verb table

Argument scopes: `SET`/`STOP`/`CANCEL`/`PAUSE`/`RESUME` take a leading
scope token. `STOP`/`CANCEL` honour `SELF` (default), `ALL` and a numeric
numeric **client UID** (`<client_uid>`, not a message id); `SET` is still
`SELF`-only and `PAUSE`/`RESUME` ignore the scope. See the per-row notes
and §3.

| Verb / sub-form | Args + accepted range | Success code | Error code(s) | Behaviour | Status |
|---|---|---|---|---|---|
| `HELLO` | none | `200 OK HELLO` (`CodeOK`, codes.go:9) | — | No handshake state; just acks. | Implemented (stateless ack) — `session.go:308` |
| `SPEAK` | data block follows (dot-terminated) | `230 OK RECEIVING DATA` (`CodeOKReceivingData`, codes.go:33) then `225-<id>` / `225 OK MESSAGE QUEUED` (`CodeOKMessageQueued`, codes.go:30) on successful enqueue | Pre-admission enqueue failure: synchronous single-line `502 ERR QUEUE FULL` / `502 ERR SERVER SHUTTING DOWN` / `502 ERR INTERNAL` (all `CodeErrInternal`=502, codes.go:95), no `225`. Post-admission failures: terminal `703 CANCELED` event on text sessions; id-carrying `502`/`503` on binary framing (see `docs/WIRE_DIVERGENCES.md`) | Acks, reads data block (`ReadData`), builds `dispatch.Request` from session settings; enqueues under the admission lock and queues `225` on success; a refusal is answered synchronously with `502` and no dispatcher events are emitted. | **Implemented** — `session.go:834,1167` (`cmdSpeak`); enqueue at `enqueueSpeakOpts` |
| `CHAR` | one arg (the char/string) | `225-<id>` / `225 OK MESSAGE QUEUED` (`CodeOKMessageQueued`, codes.go:30) on successful enqueue | `411 ERR BAD SYNTAX` (`CodeErrInvalidCommand`, codes.go:67) if no arg; synchronous single-line `502 ERR QUEUE FULL` / `502 ERR SERVER SHUTTING DOWN` / `502 ERR INTERNAL` on pre-admission enqueue failure (no `225`); post-admission failures follow the SPEAK delivery (`703 CANCELED` on text, id-carrying 5xx on binary) | **No distinct backend handling** — joins args and routes through the same `enqueueSpeakOpts` path as SPEAK. | **Partial / aliased to SPEAK** — `session.go:836-861` |
| `KEY` | one arg (key name) | as `CHAR` | as `CHAR` | Same alias as `CHAR`; no key-name → phrase mapping. | **Partial / aliased to SPEAK** — `session.go:836-861` |
| `SOUND_ICON` | one arg (icon name) | as `CHAR` (`225 OK MESSAGE QUEUED`) | as `CHAR` | Same alias; **does not** use `CodeOKSoundIconQueued`(226) or `CodeErrUnknownICON`(407); icon name is spoken verbatim as text. | **Partial / aliased to SPEAK** — `session.go:836-861` |
| `STOP [self\|all\|<client_uid>]` | scope token (default `self`); numeric is client UID | `210 OK STOPPED` (`CodeOKStopped`, codes.go:19) | `410 ERR INVALID PARAM` (`CodeErrInvalidParameter`, codes.go:109) for a non-numeric unknown token; `406 ERR ID DOESNT EXIST` (`CodeErrIDNotExist`, codes.go:107) for numeric `<= 0` | Cancels matching clients' active requests (`703`) and drains their queued requests (`703`). Currently same effect as `CANCEL` (ADR-0002 §2.3; upstream `STOP` is active-only). Reply may be observed before or after the issuing client's own `703`. | **Implemented** (ADR-0002) — `session.go` `parseCancelScope`/`cancelScope` |
| `CANCEL [self\|all\|<client_uid>]` | scope token (default `self`); numeric is client UID | `213 OK CANCELED` (`CodeOKCancelled`, codes.go:22) | `410 ERR INVALID PARAM` (codes.go:109); `406 ERR ID DOESNT EXIST` (codes.go:107) for numeric `<= 0` | Cancels matching clients' active and queued requests (`703`). Numeric token is a **client UID** (`HISTORY GET CLIENT_ID`), not a message id. Reply may be observed before or after the issuing client's own `703`. | **Implemented** (ADR-0002) — `session.go` `parseCancelScope`/`cancelScope` |
| `PAUSE [scope]` | scope token (parsed, ignored) | `211 OK PAUSED` (`CodeOKPaused`, codes.go:20) | — | Wire ack only; **no behavioural pause** at the dispatcher. | **Stub** (ack only) — `session.go:347-357` |
| `RESUME [scope]` | scope token (parsed, ignored) | `212 OK RESUMED` (`CodeOKResumed`, codes.go:21) | — | Wire ack only; **no behavioural resume**. | **Stub** (ack only) — `session.go:347-357` |
| `BLOCK BEGIN` | none | `260 OK INSIDE BLOCK` (`CodeOKInsideBlock`, codes.go:46) | `413 ERR MISSING PARAMETER` (`CodeErrMissingParameter`, codes.go:69); `410 ERR INVALID PARAM` (`CodeErrInvalidParameter`, codes.go:66) on unknown sub-form | Ack only; block boundary **not** tracked — messages are not grouped atomically. | **Stub** (ack only) — `session.go:358,643` |
| `BLOCK END` | none | `261 OK OUTSIDE BLOCK` (`CodeOKOutsideBlock`, codes.go:47) | as BLOCK BEGIN | Ack only; no grouping. | **Stub** (ack only) — `session.go:358,643` |
| `HISTORY GET CLIENT_ID` | none | `245-<client_id>` / `245 OK CLIENT ID SENT` (`CodeOKClientIDSent`, codes.go:40) | — | **Implemented (v2.0.1)** — returns the session's stable `client_id` (the uint64 `s.id` minted by `srv.ids.NextClientID()` at session construction; same value across repeated GETs in the same session; strictly different between sessions). Required for `speechd.SSIPClient` (the speech-dispatcher Python library) — its `_initialize_connection` reads `int(data[0])` and faulted with `IndexError` before this verb landed, breaking every speechd-based client (Orca plugin, voicego-orca factory, custom SSIPClient users). Wire byte-stable with upstream `history_get_client_id` (`refs/speech-dispatcher/src/server/history.c:72`). | **Implemented (v2.0.1)** — `session.go` `cmdHistory` |
| `HISTORY …` (any other sub-form) | any | `299 OK BUT NOT IMPLEMENTED` (`CodeOKNotImplemented`, codes.go:50) | — | Catch-all ack so libspeechd enumeration of `GET CLIENT_LIST`, `GET LAST`, `SORT …`, cursor ops, etc. doesn't break the connection. Pre-v2.0.1 this was the only HISTORY behaviour; `GET CLIENT_ID` is the one sub-form that does real work. | **Stub** — `session.go` `cmdHistory` |
| `LIST <what>` | `OUTPUT_MODULES`/`MODULES`/`LANGUAGES`/`VOICES`/`SYNTHESIS_VOICES` | (none — see status) | `411 ERR BAD SYNTAX` (`CodeErrInvalidCommand`, codes.go:67) if no arg; for the known sub-forms returns `500 ERR NOT IMPLEMENTED` (`CodeErrNotImplemented`, codes.go:94); `410 ERR INVALID PARAM` (`CodeErrInvalidParameter`, codes.go:66) for unknown sub-form | Recognises the catalogue sub-forms but **returns the error code** `500` for each — no catalogue is emitted. | **Stub** (returns `CodeErrNotImplemented`) — `session.go:364,661` |
| `HELP` | none | `248` multi-line + `OK HELP SENT` (`CodeOKHelpSent`, codes.go:42) | — | Emits a static three-line verb summary. | **Implemented** — `session.go:367` |
| `QUIT` / `BYE` | none | `231 HAPPY HACKING` (`CodeOKBye`, codes.go:34) | — | Acks, then returns `true` so `run` tears the session down. | **Implemented** — `session.go:372` |
| `GET <param>` | see GET sub-table below | `251-<value>` / `251 OK GET RETURNED` (`CodeOKGet`, codes.go:45) | `413 ERR MISSING PARAMETER` (`CodeErrMissingParameter`, codes.go:69) if no arg; `410 ERR INVALID PARAM` (`CodeErrInvalidParameter`, codes.go:66) for unknown param | Reads current per-session setting and returns it on a continuation line. | **Implemented** — `session.go:315,513` |
| `SET <scope> <param> <value>` | see SET sub-table below | per-param `2xx` | `411 ERR BAD SYNTAX` (`CodeErrInvalidCommand`, codes.go:67) if `<3` args; per-param `4xx` on bad value; `410 ERR INVALID PARAM` (codes.go:66) for unknown param | Mutates per-session `WireSettings`/`priority`/`engineName`. Scope token parsed then **ignored** (`SELF`-only). | **Implemented** (most params) — `session.go:310,383` |
| `(empty line)` | — | — | text: skipped, `run` `continue`s on `""` (`session.go:374`); binary framing: an empty command frame (`L == 0`) gets `411 ERR NO COMMAND` (`CodeErrInvalidCommand`, codes.go:67) at `session.go:376-380`. A non-empty line with no verb also returns `411 ERR NO COMMAND` (`session.go:826-827`) | — | n/a |
| `(unknown verb)` | — | — | `420 ERR UNKNOWN COMMAND` (`CodeErrUnknownCommand`, codes.go:76) | default case. | n/a — `session.go:375` |

### 2a. `SET <scope> <param> <value>` sub-table (`cmdSet`, session.go:383-510)

Numeric params clamp into range rather than reject (SPEC §7.5); `ok=false`
from `parseClampedInt` (`client.go:30`) only when the value is not an
integer at all.

| Param | Value / range | Success code | Error code | Notes |
|---|---|---|---|---|
| `CLIENT_NAME` | string | `208 OK CLIENT NAME SET` (`CodeOKClientNameSet`, codes.go:17) | — | **Ack only — value is discarded** (not stored). session.go:394 |
| `PRIORITY` | `important\|message\|text\|notification\|progress` | `202 OK PRIORITY SET` (`CodeOKPrioritySet`, codes.go:11) | `418 ERR COULDNT SET PRIORITY` (`CodeErrCouldntSetPriority`, codes.go:74) | `ParsePriority`, types.go:65. session.go:396 |
| `OUTPUT_MODULE` | string (lower-cased) | `216 OK OUTPUT MODULE SET` (`CodeOKOutputModuleSet`, codes.go:24) | — | Sets both `settings.OutputModule` **and** `engineName` in lockstep (no separate SET ENGINE verb). session.go:406 |
| `LANGUAGE` | string | `201 OK LANGUAGE SET` (`CodeOKLanguageSet`, codes.go:10) | — | session.go:417 |
| `VOICE` / `SYNTHESIS_VOICE` | string | `209 OK VOICE SET` (`CodeOKVoiceSet`, codes.go:18) | — | Both forms set `settings.Voice`. session.go:422 |
| `VOICE_TYPE` | string (lower-cased) | `209 OK VOICE TYPE SET` (`CodeOKVoiceSet`, codes.go:18 — reuses 209) | — | session.go:427 |
| `RATE` | int, clamp −100..100 | `203 OK RATE SET` (`CodeOKRateSet`, codes.go:12) | `428 ERR COULDNT SET RATE` (`CodeErrCouldntSetRate`, codes.go:84) on non-int | session.go:432 |
| `PITCH` | int, clamp −100..100 | `204 OK PITCH SET` (`CodeOKPitchSet`, codes.go:13) | `429 ERR COULDNT SET PITCH` (`CodeErrCouldntSetPitch`, codes.go:85) | session.go:442 |
| `PITCH_RANGE` | int, clamp −100..100 | `263 OK PITCH RANGE SET` (`CodeOKPitchRangeSet`, codes.go:49) | `437 ERR COULDNT SET PITCH RANGE` (`CodeErrCouldntSetPitchRange`, codes.go:93) | session.go:452 |
| `VOLUME` | int, clamp −100..100 | `218 OK VOLUME SET` (`CodeOKVolumeSet`, codes.go:26) | `430 ERR COULDNT SET VOLUME` (`CodeErrCouldntSetVolume`, codes.go:86) | session.go:462 |
| `PUNCTUATION` | `none\|some\|most\|all` | `205 OK PUNCTUATION SET` (`CodeOKPunctuationSet`, codes.go:14) | `424 ERR COULDNT SET PUNCTUATION` (`CodeErrCouldntSetPunctuation`, codes.go:80) | `ParsePunctuation`, types.go:104. session.go:472 |
| `SPELLING` | `on`/anything-else | `207 OK SPELLING SET` (`CodeOKSpellingSet`, codes.go:16) | — | `on` (case-insensitive) → true, else false. session.go:482 |
| `CAP_LET_RECOGN` | string (lower-cased) | `206 OK CAP LET RECOGNITION SET` (`CodeOKCapLetSet`, codes.go:15) | — | Stored verbatim; not validated against none/spell/icon. session.go:488 |
| `SSML_MODE` | `on`/else | `219 OK SSML MODE SET` (`CodeOKSsmlModeSet`, codes.go:27) | — | session.go:493 |
| `NOTIFICATION` | any | `220 OK NOTIFICATION SET` (`CodeOKNotificationSet`, codes.go:28) | — | **Ack only — value discarded** (no notification state). session.go:499 |
| `DEBUG` | any | `262 OK DEBUGGING SET` (`CodeOKDebugging`, codes.go:48) | — | **Ack only — value discarded.** session.go:501 |
| `PAUSE_CONTEXT` | any | `217 OK PAUSE CONTEXT SET` (`CodeOKPauseContextSet`, codes.go:25) | — | **Ack only — value discarded.** session.go:503 |
| `HISTORY` | any | `299 OK BUT NOT IMPLEMENTED -- DOES NOTHING` (`CodeOKNotImplemented`, codes.go:50) | — | Ack only. session.go:505 |
| *(unknown param)* | — | — | `410 ERR INVALID PARAM` (`CodeErrInvalidParameter`, codes.go:66) | session.go:507 |

### 2b. `GET <param>` sub-table (`cmdGet`, session.go:513-563)

Returns the current per-session value on a `251-<value>` continuation
line. Supported params: `OUTPUT_MODULE`, `LANGUAGE`, `VOICE` /
`SYNTHESIS_VOICE`, `VOICE_TYPE`, `RATE`, `PITCH`, `PITCH_RANGE`, `VOLUME`,
`PUNCTUATION`, `SPELLING` (`on`/`off`), `CAP_LET_RECOGN`, `SSML_MODE`
(`on`/`off`), `PRIORITY`. Any other param → `410 ERR INVALID PARAM`
(`CodeErrInvalidParameter`, codes.go:66, at session.go:558).

Note an **asymmetry vs SET**: GET does **not** expose `CLIENT_NAME`,
`NOTIFICATION`, `DEBUG`, `PAUSE_CONTEXT`, or `HISTORY` (those SET forms
are ack-only and store nothing, so there is nothing to GET).

**HISTORY nuance (v2.0.1):** HISTORY as a top-level verb DOES now expose
one sub-form — `HISTORY GET CLIENT_ID` returns the session's stable
`client_id` (see the verb table above). It is the one HISTORY operation
the speech-dispatcher Python library requires to initialise an
`SSIPClient` against voicegod; every other HISTORY sub-form keeps the
pre-v2.0.1 `299 OK BUT NOT IMPLEMENTED` catch-all. The asymmetry note
above refers to `SET HISTORY <whatever>` (still ack-only via `cmdSet`
case `"HISTORY"`), which is unrelated to the new HISTORY read path.

## 3. Stubs / not-yet-implemented

Verbs/forms that are accepted on the wire but do **not** perform their
real behaviour:

- **`LIST <what>`** — recognises `OUTPUT_MODULES`/`MODULES`/`LANGUAGES`/
  `VOICES`/`SYNTHESIS_VOICES` but returns `500 ERR NOT IMPLEMENTED`
  (`CodeErrNotImplemented`) for each. **Confirmed stubbed**
  (`session.go:661-674`, `cmdList`). The comment cites DESIGN §14 / Phase 4
  for the real catalogue wiring fed by the engine + sink registries.
- **`HISTORY …`** — as of v2.0.1 one sub-form is real: `HISTORY GET
  CLIENT_ID` returns the session's stable client id as `245-<id>` /
  `245 OK CLIENT ID SENT` (the speechd Python lib's required init
  handshake step — see the verb table above). Every other sub-form
  (`GET LAST`, `GET CLIENT_LIST`, `GET CLIENT_MESSAGES`, `GET MESSAGE`,
  `SORT`, `SET …`, cursor ops) keeps the catch-all `299 OK BUT NOT
  IMPLEMENTED`. **Partially implemented** (`session.go` `cmdHistory`).
  Note `types.Message` (types.go:183) exists as the intended history
  record type but is unused by the server today.
- **`PAUSE` / `RESUME`** — wire acks only; no dispatcher-level pause.
  Events `704 PAUSED` / `705 RESUMED` (`CodeEventPaused`/`Resumed`,
  codes.go:56-57) are defined and emittable by the writer
  (`writer.go:eventTag`) but the session never emits them.
- **`BLOCK BEGIN` / `BLOCK END`** — acks only; `WireSettings`/`Message`
  have an `InBlock`/`Pause` flag plumbed in `types`, but the session does
  not set or honour block grouping.
- **`STOP` / `CANCEL`** — scoped cancellation (`self`/`all`/numeric client
  UID) is implemented per ADR-0002. There is no per-message-id `CANCEL
  <msg_id>`; `STOP` currently drains queued work like `CANCEL` (upstream
  `STOP` is active-only; pending ADR amendment).
- **`CHAR` / `KEY` / `SOUND_ICON`** — aliased to a plain SPEAK of the
  argument string. No char/key/icon-specific backend behaviour, no use of
  the dedicated `226`/`407`/`431`/`433` sound-icon codes.
- **`SET CLIENT_NAME` / `NOTIFICATION` / `DEBUG` / `PAUSE_CONTEXT`** —
  acked with their success codes but the value is **not stored**.

Unused-but-defined reply codes (present in `codes.go`, never emitted by
the current dispatch) include the LIST/HISTORY success codes
(`240`-`250`: client/msg/table/voice/module list sent, `CodeOKGet`'s
neighbours), `CodeOKSoundIconQueued` (226), `CodeOKMsgCancelled` (227),
`CodeOKTableSet` (215), and most of the `4xx` "couldn't set" codes whose
SET path currently has no failure branch (e.g. `CodeErrCouldntSetOutputModule`
422, `CodeErrCouldntSetLanguage` 423, `CodeErrCouldntSetVoice` 427,
`CodeErrCouldntSetSpelling` 425, `CodeErrCouldntSetCapLet` 426,
`CodeErrCouldntSetSsmlMode` 434, `CodeErrCouldntSetNotification` 435,
`CodeErrCouldntSetDebugging` 436). These exist for protocol fidelity but
are not yet wired.

## 4. Extension namespace (`X-…`)

voicego reserves the `X-` verb prefix for its own native extensions. The
`X-` namespace is confirmed free upstream (speech-dispatcher has no `X-`
verbs), so a stock libspeechd client never issues one and is wholly
unaffected. Dispatch hooks the prefix at the **top** of `session.handle`
(`cmdExtension`), before the standard speech-dispatcher `switch`, so
extensions can never collide with the upstream verb space. Any `X-…` verb
that is NOT one of the implemented verbs below falls through to the
standard `420 ERR UNKNOWN COMMAND` path — never a crash, in either framing.

**Framing note (applies to every X- verb):** the verbs are written ONCE
against the encoding-agnostic `ssip.ResponseWriter`, so they are identical
over the text (CRLF) and binary (length-framed) wire formats — the binary
layer simply length-prefixes the exact bytes the text writer produces
(continuation-line CRLFs included). Phase 3.7 tests assert BOTH framings.

### 4a. Reply codes (Phase 3.7 additions to `codes.go`)

Two dedicated voicego extension success codes were added. The upstream 2xx
OK block runs 200–263 then jumps to 299, so 264–298 is unassigned upstream;
voicego reserves a slice of that gap so an extension reply can never collide
with an upstream code:

| Const | Code | Used by |
|---|---|---|
| `CodeOKPong` | `280` | `X-PING` single-line success reply |
| `CodeOKCapabilities` | `281` | `X-CAPABILITIES` multi-line reply terminator |

A package-level `server.Version` const (`internal/server/server.go`) is the
single source of truth for the version advertised by `X-CAPABILITIES`.

### 4b. Implemented X- verbs

| Verb / sub-form | Args | Success code | Error code(s) | Behaviour | Status |
|---|---|---|---|---|---|
| `X-PING` | none | `280 PONG` (`CodeOKPong`) | — | Liveness probe; single-line PONG. Allowed PRE-HELLO (see note). | **Implemented** — `session.go` `cmdXPing` |
| `X-PING <token>` | one opaque token (extra args ignored, parse-safe) | `280 PONG <token>` (`CodeOKPong`) | — | Echoes the token verbatim so a client can correlate the reply. | **Implemented** — `session.go` `cmdXPing` |
| `X-CAPABILITIES` | none | `281` multi-line + `281 OK CAPABILITIES` (`CodeOKCapabilities`) | — | Multi-line capability advertisement (continuation lines + terminator). Reflects ACTUAL runtime state. | **Implemented** — `session.go` `cmdXCapabilities` |
| `X-…` (any other) | — | — | `420 ERR UNKNOWN COMMAND` (`CodeErrUnknownCommand`) | Unknown extension; clean error, session survives. | n/a — `cmdExtension` default |

**`X-PING` wire format:**

```
C: X-PING                  S: 280 PONG
C: X-PING corr-42          S: 280 PONG corr-42
```

The token is taken as a single argument (`args[0]`); any further tokens are
ignored so a sloppy client never trips an error. There is no embedded CRLF
risk: the token came from a tokenised command line.

**`X-PING` state gating (pre-HELLO decision):** `X-PING` is accepted at any
point in a session, **including before `HELLO`**. This is deliberate and
safe — voicego's `HELLO` is a stateless ack that gates nothing (every other
verb already works pre-HELLO), and a liveness check on a fresh connection is
exactly the intended use: it touches no session state and enqueues no work.

**`X-CAPABILITIES` wire format:** one capability per continuation line in a
stable `key: value` shape, then the terminator. Keys (machine-parseable):

```
281-version: <server version>
281-framing: text
281-framing: binary; format=<n>; max_frame_size=<bytes>
281-transport: <name>; tls=<true|false>     (one line per bound transport)
281-mtls: <true|false>
281-extension: X-PING
281-extension: X-CAPABILITIES
281 OK CAPABILITIES
```

Example over a plain UNIX boot (1 MiB default frame cap):

```
281-version: 0.3.7
281-framing: text
281-framing: binary; format=1; max_frame_size=1048576
281-transport: unix; tls=false
281-mtls: false
281-extension: X-PING
281-extension: X-CAPABILITIES
281 OK CAPABILITIES
```

Over a `tcp+mtls` boot the transport/mtls lines reflect it:
`281-transport: tcp+tls; tls=true` and `281-mtls: true`.

Capability keys:

- `version` — the `server.Version` const.
- `framing: text` — text framing is always available.
- `framing: binary; format=<n>; max_frame_size=<bytes>` — binary framing,
  its wire format version (`ssip.FormatVersion1` = `1`), and the effective
  max-frame-size cap in bytes.
- `transport: <name>; tls=<bool>` — one line per bound transport, in binding
  order; `<name>` is the transport kind (`unix`, `tcp`, `unix+tls`,
  `tcp+tls`) and `tls` flags the `+tls` wrapper.
- `mtls: <bool>` — true iff any bound transport is TLS-wrapped (TLS is the
  peer-auth mechanism).
- `extension: <verb>` — one line per implemented X- verb.

The content is computed ONCE at server construction from the bound transports
+ the binary frame cap (`Server.snapshotCapabilities`), held as an immutable
`server.Capabilities` snapshot, and injected into each session by value
(constructor injection — no globals, no reaching into package state from the
handler). It reflects actual runtime state, never hardcoded claims.
