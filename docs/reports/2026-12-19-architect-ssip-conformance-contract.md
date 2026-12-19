# SSIP / client-conformance implementation contract — next sprint

- **Author:** architect (read-only design; no code edited)
- **Date:** 2026-12-19
- **Baseline:** `/www/voicego`, branch `feat/sink-arbiter-queue`, HEAD `920eb3f`
  (merged `feat/observability`).
- **Inputs:** `docs/reports/2026-12-19-platform-anamnesis.md` (baseline
  `d049868`), `docs/reports/2026-12-19-reviewer-audit.md`, `docs/WIRE_DIVERGENCES.md`,
  `SSIP_VERBS.md`, `docs/SPEC_V2.md`, current code under `internal/server`,
  `internal/dispatch`, `internal/ssip`, `internal/plugin`, `pkg/api/engine/v1`,
  `cmd/voicego-engine-*`, plus upstream `brailcom/speechd` (`687292c`, clone at
  `/tmp/user/1000/adr-research/speechd`, referred to below as `speechd/…`),
  installed Python `speechd` 0.12.0 (`/usr/lib/python3/dist-packages/speechd/client.py`),
  Orca 48.1 (`/usr/lib/python3/dist-packages/orca/speechdispatcherfactory.py`),
  `/usr/include/speech-dispatcher/{libspeechd.h,speechd_types.h}` and
  `/usr/include/espeak-ng/speak_lib.h`.
- **Status:** proposed contract; owner decisions needed on §7 before
  implementation.

---

## 0. Baseline: already fixed vs. still open

The platform report and reviewer audit were written against commit `d049868`.
At HEAD `920eb3f` the following are already fixed; do not re-fix, and keep the
invariants intact:

| Prior finding | State at HEAD | Evidence |
|---|---|---|
| P-01 / PROTO-6 async text 5xx desync | **Fixed.** Text-session post-admission failure is terminal `703-<msg_id>` + `703-<client_id>` + `703 CANCELED`; binary framing carries the id on the 5xx. Pre-admission failures are synchronous single-line. | `internal/server/session.go:2044-2081` (`OnError`, `asyncError`), `docs/WIRE_DIVERGENCES.md` §2 |
| P-02 / DISP-5 225-vs-event race | **Fixed** via `admissionMu` serialising `Enqueue` + `replyQueued` against all `EventSink` callbacks. | `internal/server/session.go:186-193, 1470-1485, 1989-2032`; `internal/server/sprint0_test.go` |
| PROTO-1 empty binary frame | **Fixed** (411 reply). | `internal/server/session.go` binary frame loop; `docs/WIRE_DIVERGENCES.md` §2; `sprint0_test.go` |
| PROTO-5 nil `OnError` | **Fixed** (`errStr` guard). | `internal/server/session.go:2044-2066` |
| P-12 LIST verbs / version | LIST and X-verbs implemented; version derived from build info. Docs remain stale (G12/G14). | `internal/server/session.go:1560-1598, 1742-1930`; `internal/server/server.go:56-105` |

Still open and covered by this contract (mapped to gaps below):

- P-03 `SET NOTIFICATION` (G1); P-04 `STOP`/`CANCEL`/`PAUSE`/`RESUME`/`BLOCK`
  (G7–G9); P-05 error-code family and `SET OUTPUT_MODULE` (G10/C-1);
  P-06 ignored parameters `PUNCTUATION`, `CAP_LET_RECOGN`, `PITCH_RANGE`,
  `VOICE_TYPE`, `SPELLING` (G2–G6); P-07 `LIST SYNTHESIS_VOICES` filter (G12);
  P-08 `CHAR`/`KEY`/`SOUND_ICON` (G13); P-09 language tag case (G11);
  P-10 `HISTORY` (G14); P-11 `GET OUTPUT_MODULE` (G14); P-12/ PROTO-4 docs
  (G14); PROTO-2 oversize line, PROTO-3 writer drop (G14); O-01..O-04 Orca
  add-on/autospawn (out of this contract; see G14).

Line numbers in the platform report refer to `d049868` and differ from HEAD
line numbers used below.

---

## 1. Cross-cutting decisions

### 1.1 C-1 — Reply-code profile (`[ssip] reply_code_profile`)

voicego invented its own 4xx/5xx table (`internal/ssip/codes.go:108-148`):
`410` means INVALID PARAM (upstream 514/500), `411` bad syntax (upstream
500/510), `413` missing param (upstream 510), `415` not-int (upstream 511),
`418/421-437` COULDNT_SET (upstream 301-317/340), `420` unknown command
(upstream 500), `502/503` internal/engine-dead (voicego-specific safety codes).
Upstream values are in `speechd/src/server/msg.h:27-155`.

**Contract:**

1. Add `SSIPSection.ReplyCodeProfile string` in `internal/config/types.go`
   (`SSIPSection` at lines 267-293), values `"upstream"` (default) and
   `"legacy"`. `"legacy"` preserves the current voicego numbers for one release
   (documented as deprecated in `WIRE_DIVERGENCES.md`).
2. Canonical mapping in `"upstream"` profile (new code constants in
   `internal/ssip/codes.go`; keep old constants for `legacy`):

   | Condition | Canonical code | Upstream source |
   |---|---|---|
   | Unknown verb | `500 ERR INVALID COMMAND` | msg.h `ERR_INVALID_COMMAND`; parse.c:112-125 |
   | Missing required parameter | `510 ERR MISSING PARAMETER` | msg.h; parse.c:257-262 |
   | Non-integer numeric parameter | `511 ERR PARAMETER NOT A NUMBER` | msg.h; parse.c:247-252 |
   | Not `on`/`off` (SPELLING, SSML_MODE, DEBUG) | `513 ERR PARAMETER NOT ON OR OFF` | msg.h; parse.c:377-395 |
   | Invalid enum/scope/unknown param/LIST type/GET type | `514 ERR PARAMETER INVALID` | msg.h; parse.c:397-410, 605-612, 987-989 |
   | Bad/unknown priority token | `408 ERR UNKNOWN PRIORITY` | msg.h; parse.c:435-448 |
   | Unknown/stale numeric STOP/CANCEL/PAUSE/RESUME id (`<=0`) | `406 ERR ID DOESNT EXIST` | msg.h; parse.c:720-726 |
   | Unknown/unsupported HISTORY sub-verb | `380 ERR NOT YET IMPLEMENTED` | msg.h; parse.c:282-286, 299-301 |
   | Malformed UTF-8 event data | `501 ERR INVALID ENCODING` | parse.c:856-864 |
   | Nested `BLOCK BEGIN` / `BLOCK END` outside a block | `330` / `331` | parse.c:1091-1110 |
   | Command not allowed inside a block | `332 ERR NOT ALLOWED INSIDE BLOCK` | parse.c:44-61, 99-111, 427, 507, 609, 650 |
   | SET failures by parameter | `301` priority, `302` language, `303` rate, `304` pitch, `305` punct (`ERR COULDNT SET PUNCT MODE`), `306` cap-let, `308` spelling, `309` voice, `311` client name, `312` output module, `313` pause context, `314` volume, `315` SSML, `316` notification, `317` debugging, `340` pitch range | msg.h:30-80; parse.c:420-686 |

   `SET` on an unknown parameter returns `500 ERR INVALID COMMAND` (upstream
   `parse_set` fallthrough returns `ERR_INVALID_COMMAND`; current voicego
   returns `410`).
3. **Deliberate voicego exceptions (kept, documented in `WIRE_DIVERGENCES.md`):**
   - `502 ERR INTERNAL` / `503 ERR ENGINE_DEAD`: post-admission failure codes,
     text (`703 CANCELED`) and binary (id-carrying 5xx), per SPEC_V2 §1.6.
   - Range values outside −100..100 continue to be **clamped** (existing SPEC
     §7.5 / `TestSession_SetClamping`); upstream returns 409-416. Only
     non-integer values change to `511`. *(Owner decision Q3.)*
   - `SET OUTPUT_MODULE <unknown>` fails fast with `312` (was `422`; upstream
     returns `216` and fails at SPEAK). Keep fail-fast (v2.0.2 safety decision);
     update `docs/WIRE_DIVERGENCES.md` §1 and tests. *(Owner decision Q1.)*
4. Exact reply phrases follow upstream where clients may match them:
   `209 OK VOICE SET` (also for `VOICE_TYPE`), `205 OK PUNCT MODE SET`,
   `305 ERR COULDNT SET PUNCT MODE`, `380 ERR NOT YET IMPLEMENTED`,
   `299` only under legacy.

**Effect:** Python/Orca branch on the hundred class (`code//100 != 2`), so both
profiles work for them; canonical codes make voicego wire-compatible for
code-matching tools and logs. Effort: **S/M** (server-only; tests updated).

### 1.2 C-2 — Explicit message state, snapshot at admission

Add explicit state to `session` (`internal/server/session.go`):

```go
type notifyBit uint8
const (
    notifyBegin notifyBit = 1 << iota
    notifyEnd
    notifyIndexMarks
    notifyPause
    notifyResume
    notifyCancel
    notifyAll = notifyBegin|notifyEnd|notifyIndexMarks|notifyPause|notifyResume|notifyCancel
)
// per-session (under settingsMu):
notifyMask    notifyBit // default 0 (upstream GlobalFDSet.notification = 0, configuration.c:496)
blockGID      uint64    // 0 = outside block
punctSet      bool      // distinguish explicit SET from default (C-4)
capLetSet     bool
pitchRangeSet bool
spellingSet   bool
voiceTypeSet  bool
```

`dispatch.Request` (`internal/dispatch/dispatch.go:77-96`) gains immutable
per-message snapshots, set by `enqueueSpeakOpts` (`session.go:1445-1463`) under
`settingsMu` before `Enqueue`:

```go
type WireParams struct {
    Rate, Pitch, PitchRange, Volume int
}
type Request struct {
    // existing fields ...
    VoiceType    string     // "" unset; else male1..child_female (lowercase canonical)
    CapLetRecogn string     // "" unset; else none|spell|icon
    Notify       notifyBit  // 6-bit mask snapshot at SPEAK (upstream queue_message copies client settings)
    Kind         types.MessageKind // MsgSpeak|MsgChar|MsgKey|MsgSoundIcon (types.go:118-125 exists unused)
    GroupID      uint64     // 0 standalone; session.blockGID inside BLOCK
}
```

Invariants:
- A setting change after `SPEAK` never affects an already-queued message;
  notification subscription for a message is the mask at its `SPEAK` (upstream
  `aa` docs: notifications affect messages based on when `SPEAK` was called;
  `speechd/src/server/server.c:120-230` copies settings, incl. notification).
- `225` is enqueued before any event of the same message (current `admissionMu`
  barrier; must be preserved verbatim when ADR-0002 §2.4 replaces it with
  `onAdmitted`).
- Exactly one terminal event per admitted message: `702 END` or `703 CANCELED`
  or `703` from `OnError`; never both; no `701` after terminal.

### 1.3 C-3 — Shared scope grammar

One parser used by `STOP`, `CANCEL`, `PAUSE`, `RESUME`, and `SET`:

```go
type ScopeKind int // ScopeSelf, ScopeAll, ScopeUID
type Scope struct { Kind ScopeKind; UID types.ClientID }
func (s *session) parseScope(args []string) (Scope, *ssipError)
```

Rules (upstream `parse.c:397-410, 696-839`; numeric arg is a **client UID** per
`libspeechd.h:135-141, 318-334` — `spd_stop_uid`, not a message id):
- `self` → caller; `all` → all connected sessions; positive decimal integer →
  that ClientID.
- Missing argument: accept as `self` (lenient voicego divergence; existing
  `TestSession_CancelNoOp` expects `213` for bare `CANCEL`, and Python/Orca
  always send a scope). Document in `WIRE_DIVERGENCES.md`. *(Owner decision Q3.)*
- Integer `<= 0` → `406 ERR ID DOESNT EXIST`.
- Any other token → `514 ERR PARAMETER INVALID`.
- Unknown positive UID → success no-op (upstream `get_client_settings_by_uid`
  returns NULL without a protocol error; STOP/CANCEL reply 210/213).
- `SET` scope `all`/UID applies to live sessions only; unknown UID → the
  parameter's `COULDNT_SET_*` code. `PRIORITY`, `CLIENT_NAME`, `NOTIFICATION`
  accept only `self` (`PRIORITY`: `301`, others `514`).

### 1.4 C-4 — Engine protocol bump (additive minor 1 → 2)

`pkg/api/engine/v1/version.go:35` `ProtocolMinor = 2`. Host `negotiateVersion`
(`internal/plugin/plugin.go:425-445`) accepts older minors, so minor-1
plugins keep working; new fields are ignored by them.

`pkg/api/engine/v1/engine.proto` `SynthRequest` (lines 160-171) additions:

```proto
enum UtteranceKind {
  UTTERANCE_KIND_TEXT = 0;
  UTTERANCE_KIND_CHAR = 1;
  UTTERANCE_KIND_KEY = 2;
  UTTERANCE_KIND_SOUND_ICON = 3;
}
message SynthRequest {
  // existing 1..10 unchanged
  int32 pitch_range = 11;            // SSIP wire −100..100, 0 = native default
  string cap_let_recogn = 12;        // "" = plugin config default; none|spell|icon
  string voice_type = 13;            // "" = unset; male1..child_female
  UtteranceKind kind = 14;           // default TEXT
}
```

Optional `Capabilities` additions (fields 7-11, advisory): `supports_punctuation`,
`supports_cap_let_recogn`, `supports_pitch_range`, `supports_voice_type`,
`supports_spelling`. Host never gates a `SET` on them (SET is a snapshot, not
an engine RPC); engines may log once when asked for an unsupported value.

**Config-default precedence:** existing plugin TOML `punctuation` and
`capitals` are operator defaults (`cmd/voicego-engine-espeak-ng/config.go:38-46`,
`cmd/voicego-engine-rhvoice/config.go`). To keep them working when a client has
not issued `SET`:
- Host tracks `punctSet`/`capLetSet`/etc. If unset, it sends `Punctuation: ""`
  and `cap_let_recogn: ""` (existing wire field 9 is already a string; empty
  means "plugin config default"). Explicit `SET PUNCTUATION none` sends
  `"none"` and overrides config.
- `pitch_range` 0 is both wire default and native baseline 50, so no presence
  bit is needed; `voice_type` empty means unset; `spelling` bool false is the
  default (no plugin config knob).
- `GET` always reports the effective session value (`none` for punctuation,
  `NO_VOICE` etc.), never empty.

All four plugins (`espeak-ng`, `espeak`, `rhvoice`, `piper`) plus `stub` and
the SDK (`pkg/sdk/engine/adapt.go`) recompile; `make gate` covers real tags.

### 1.5 C-5 — Language tag normalization

Add `types.NormalizeLanguageTag` and `types.MatchLanguageTag` (package
`internal/types`, used by server, `internal/plugin/catalog.go`, and engine
catalogs):

```go
// NormalizeLanguageTag returns a canonical display/compare form:
// trim; '_' -> '-'; lowercase primary subtag, Titlecase 4-letter script,
// UPPERCASE 2-letter region, lowercase variants; malformed input -> trimmed
// ASCII-lowercase.
func NormalizeLanguageTag(tag string) string
// MatchLanguage(a, b string) bool: normalized equal, OR one side has no
// region subtag and primary subtags are equal (so "en" ~ "en-us", "en-US" ~
// "en-us"; "en-GB" !~ "en-US").
func MatchLanguage(a, b string) bool
```

Apply in:
- `internal/server/enginedir.go`: `hasLanguage` (154-173), `hasVoice`
  (121-147), `voicesForLanguage` (103-111), `voiceLanguage` (187-207),
  `defaultVoiceForLanguage` (232-255), `languageCodes` (288-294).
- `internal/plugin/catalog.go`: `buildDefaultVoiceByLang` (75-109) and
  `buildCatalogIndexes` (119-158) — index by normalized key; keep original
  `Language.Code`/`Voice.Language` for output after canonicalization.
- Engine catalogs: `catalog.go` in espeak-ng/espeak/rhvoice/piper (see P-09:
  espeak-ng emits `en-us`; piper emits `en-US`) and stub `Voices(language)`
  exact filter.
- `SET LANGUAGE` stores `NormalizeLanguageTag(value)`; `GET LANGUAGE` returns
  it; forwarded verbatim to plugin; engine defensively normalizes.
- Emitted catalog codes (`LIST SYNTHESIS_VOICES`, `LIST LANGUAGES`,
  `X-LANGUAGES`, `X-VOICES`, `GetInfo`) are canonicalized (`en-us` →
  `en-US`). This changes a wire-visible value; Orca 48.1 lowercases both sides
  in `getVoiceFamiliesForLanguage` (`speechdispatcherfactory.py:519-530`) and
  compares exact `lang == locale_language` first (`:402-449`), so canonical
  emission improves Orca matching; `TestSession_EspeakNgPrefixTag_*` expectations
  must be updated. *(Owner decision Q6.)*

**Language stage fix (P-09):** `enqueueSpeakOpts` (`session.go:1319-1325`)
currently rewrites an unmatched tag to `cat.DefaultLanguage` before the voice
stage. With normalized matching, `ru-RU` matches catalog `ru`, `en-US` matches
`en-us`; the rewrite only remains for genuinely unknown tags. Do not let the
rewrite clobber a valid primary-tag match.

### 1.6 C-6 — Notification snapshot and safety exception

`OnBegin`/`OnEnd`/`OnCancel`/`OnIndexMark` (`session.go:1989-2032`) and the new
`OnPause`/`OnResume` emit an event only if the message's snapshot
`Notify` contains the matching bit:
- 701 BEGIN → `notifyBegin`; 702 END → `notifyEnd`; 700 INDEX_MARK →
  `notifyIndexMarks`; 703 CANCELED → `notifyCancel`; 704 PAUSED →
  `notifyPause`; 705 RESUMED → `notifyResume`.
- **Safety exception:** terminal failure `OnError` always emits (text `703`
  terminal frame, binary id-carrying 5xx) regardless of `Notify`, because
  silent loss of a queued utterance is worse than an unsubscribed event.
  Document in `WIRE_DIVERGENCES.md`. *(Owner decision Q2.)*
- Default `notifyMask = 0` matches upstream; Python `SSIPClient` handshake sends
  `SET self NOTIFICATION <event> on` for all six
  (`client.py:610-620`), so stock Python/Orca sessions receive events unchanged.
  Existing Go tests that SPEAK and expect 701/702 must run a fixture helper that
  enables notifications.

### 1.7 C-7 — Ordering, writer and reply-stream invariants

- `225` barrier and per-message terminal invariant as in C-2.
- Writer drop policy (PROTO-3, `session.go:606-671`): if the 512-slot write
  channel is full and the dropped frame is critical (any command reply, `225`,
  `702`, `703`, `5xx`, `281/282/283/284/249/247/250` terminator), do not
  silently drop: mark the session poisoned and close the connection after the
  writer drains what it can, so clients get EOF instead of a hang. Ordinary
  events may still be dropped under pressure, counted in metrics. Coordinate
  with ADR-0002 invariant 6 (which currently says writer policy unchanged).
- Text frame safety: `OnIndexMark` replaces CR/LF with space and caps length
  (SSIP lines cannot carry CRLF); replies already contain single-line messages.
- `OnError`: text-session terminal `703` sequence is kept as implemented; binary
  framing keeps id-carrying `502`/`503`.

---

## 2. Gap contracts

Each gap lists: current behavior → expected upstream/client behavior → contract
(handlers, state, propagation) → codes/ordering → tests → effort → split.
Effort: **S** ≤ 1 day, **M** 2–4 days, **L** > 4 days for one engineer.

### G1 — `SET NOTIFICATION` (effort **S**, server-only)

**Current:** `cmdSet` case `NOTIFICATION` (`session.go:1102-1103`) replies
`220 OK NOTIFICATION SET` and discards the value. Events (`session.go:1989-2032`)
are emitted unconditionally; only `OnError` is conditional on transport.

**Expected:** upstream `parse.c:662-689` + `set.c:471-515`: `SET <self>
NOTIFICATION <event> on|off`; events `begin`, `end`, `index_marks`, `pause`,
`resume`, `cancel`, `all` (case-insensitive, lowercased); non-self → 514;
missing scope/event/state → 510; bad state → 514; unknown event → 316; success
`220 OK NOTIFICATION SET`. Per-client mask is copied into each message at queue
time (`server.c:120-230`, `speaking.c:811-843`). Python handshake subscribes
all six (`client.py:610-620`); C API `spd_set_notification_on/off`
(`libspeechd.h:169-174`); Orca uses Python client.

**Contract:**
- Parser: `args[1]=="NOTIFICATION"` requires `args[0]` scope `self` (else 514),
  `event := lower(args[2])`, `state := lower(args[3])`; missing → 510; invalid
  value for event → `316 ERR COULDNT SET NOTIFICATION`; non-on/off → `514`;
  `all` sets/clears the full mask; reply `220`.
- `notifyMask` is updated under `settingsMu`; copied into `Request.Notify` at
  admission. Emission filter per C-6; failure exception documented.
- No `GET NOTIFICATION` (upstream has none). `X-CAPABILITIES` unchanged.

**Ordering:** 225 before any event; an event arriving before 225 is impossible
for the message; mask snapshot means `SET ... off` after `SPEAK` does not
suppress that message.

**Tests:** unit table for all events/on/off/all/bad scope/bad event/bad state;
snapshot test (SPEAK, then disable, events still arrive); default-off test
(SPEAK with no SET → only 230/225, no 701/702); failure terminal delivered with
mask 0; Python `SSIPClient` callback end-to-end test over the test daemon.

---

### G2 — `PUNCTUATION` (effort **S** server + **M** engines)

**Current:** `SET PUNCTUATION` validates `all|most|some|none`
(`session.go:1075-1084`; invalid → 424 legacy), stores enum, GET returns it;
`enqueueSpeakOpts` forwards `settings.Punctuation.String()`
(`session.go:1457`); proto field 9 exists (`engine.proto:169`); **no engine
reads `req.GetPunctuation()`** — espeak-ng applies `e.cfg.punctuation` once at
init (`cmd/voicego-engine-espeak-ng/engine.go:217`, comment at 212-215 wrongly
says punctuation is not on the SSIP wire), espeak classic likewise
(`cmd/voicego-engine-espeak/engine.go:172`), RHVoice passes
`e.cfg.punctuation` per request (`cmd/voicego-engine-rhvoice/engine.go:672`),
piper has no punctuation control.

**Expected:** upstream `parse.c:583-616` (invalid → 514, success
`205 OK PUNCT MODE SET`; scope self/all/uid). Module mapping
`speechd/src/modules/espeak.c:560-586`: `all→espeakPUNCT_ALL`,
`most→espeakPUNCT_SOME` (upstream "approximation"), `some→espeakPUNCT_SOME`,
`none→espeakPUNCT_NONE`, applied per utterance via
`espeak_SetParameter(espeakPUNCTUATION, mode, 0)`. Orca sends
`set_punctuation` from settings (`speechdispatcherfactory.py:156-190`); Python
`set_punctuation` (`client.py:988-1005`); `spd-say -m`/`-R` reliance.

**Contract:**
- Server: validation as G10; store; always snapshot (`Punctuation` string
  `"all"|"most"|"some"|"none"`, or `""` when client never SET, per C-4).
- Engine precedence: non-empty `req.Punctuation` overrides plugin TOML
  `punctuation`; empty falls back to config.
- espeak-ng: apply per-utterance in the serializer/prepare path; cache last
  applied mode and skip unchanged. **API open question:** upstream's espeak-ng
  module succeeds with legacy `espeak_SetParameter(espeakPUNCTUATION, v, 0)`
  (`speechd/src/modules/espeak.c:580`), while voicego's espeak-ng backend
  comment claims both APIs fail on espeak-ng 1.52 (`backend_real.go:509-531`).
  c-cpp-engineer must re-verify on this host; try the upstream call sequence
  first. If genuinely unsupported, log WARN once and keep pipeline running.
- espeak classic: same mapping via `espeak_SetParameter`
  (`backend_real.go:307-323` works); apply when changed (call costs ~50 ms;
  cache to avoid per-utterance cost).
- RHVoice: map per request to native enum (`none→punctNone`, `all→punctAll`,
  `some→punctSome`, `most→punctSome`) in `synthRequest.Punctuation`
  (`rhvoice/engine.go:672`, `backend.go:87-90`, `backend_real.go:269`).
- piper: unsupported; ignore and WARN once per process when non-`none`
  requested; document.

**Codes:** success `205`; invalid value `514`; `305` only when scope/apply fails
at SET (rare). **Ordering:** parameter is per-message.

**Tests:** server forwarding test asserting `Request.Punctuation` and effective
snapshot; engine unit tests (pure Go mapping helper; stub backend records mode);
real-tag compile; live espeak-ng probe calling `setPunctuation(some)` and
`Synthesize` asserting no error / mode change if gettable; Python
`set_punctuation` round-trip.

---

### G3 — `CAP_LET_RECOGN` (effort **S** server + **S/M** engines)

**Current:** `SET CAP_LET_RECOGN` stores `strings.ToLower(value)` with **no
validation** (`session.go:1091-1095`), GET returns it; no `Request` field; no
proto field; engines never see it (espeak-ng/espeak apply static
`e.cfg.capitals`, `engine.go:220` / `:175`; RHVoice static per request
`rhvoice/engine.go:673`).

**Expected:** upstream `parse.c:618-640`: value must be `none|spell|icon` else
514; success `206 OK CAP LET RECOGN SET`; GET returns token. espeak mapping
`speechd/src/modules/espeak.c:588-611`: `none→EspeakCapitalPitchRise`
(config default 800; 1/2 coerced to 0), `spell→2`, `icon→1`, via
`espeak_SetParameter(espeakCAPITALS, mode, 1)` (note upstream uses relative=1;
verify semantics on both espeak-ng 1.52 and classic 1.48). Speaks caps by pitch
rise / spelling / icon sound (`speak_lib.h:459-466`). Orca
`updateCapitalizationStyle` (`speechdispatcherfactory.py:166-182`); Python
`set_cap_let_recogn` (`client.py:1023-1040`); C
`spd_set_capital_letters`.

**Contract:**
- Server: validate token case-insensitively; store lowercase canonical and
  `capLetSet=true`; GET returns token (`none` default? upstream default is
  `SPD_CAP_NONE`; return `none`); invalid → 514; success `206`. Snapshot
  `Request.CapLetRecogn` (`""` unset, else token).
- Proto: field 12. Empty → plugin config default; token overrides.
- espeak-ng/espeak: map `none` → configurable pitch-rise (`EspeakCapitalPitchRise`,
  default 800; must not be 1/2), `spell` → 2, `icon` → 1; apply per utterance
  when changed (cache). Resolve G2 API question together (both use the same
  legacy `SetParameter`).
- RHVoice: `none→capsOff`, `spell→capsWord`, `icon→capsSound` per request
  (`backend.go:90`); request overrides config.
- piper: ignore + WARN once.

**Tests:** server validation/GET/snapshot; proto round-trip; engine mapping
unit tests; real-tag compile; live API call test; Python
`set_cap_let_recogn('icon'|'spell'|'none')`.

---

### G4 — `PITCH_RANGE` (effort **S** server + **S/M** engines)

**Current:** `SET PITCH_RANGE` clamps integer to −100..100 and stores it
(`session.go:1055-1064`), replies 263; GET returns it; not in
`dispatch.WireParams`/`Request`; proto has no field. Engines hardcode native
range: espeak-ng `Range: espeakRangeDef` (50) in `params.go:64`, passed to
`espeak_ng_SetParameter(espeakRANGE, ...)` every prepare (`backend_real.go:465`);
classic espeak `Range: espeakRangeDef` (`params.go:65`) with comment "not on the
SSIP wire" and SSML prosody omits range (`prosody.go:28-30`); RHVoice/piper have
no pitch range.

**Expected:** upstream `parse.c:547-561`: integer −100..100 (out-of-range
415/416, non-number 511; voicego clamps per C-1), success `263 OK PITCH RANGE
SET`; scope self/all/uid. espeak mapping `speechd/src/modules/espeak.c:534-557`:
`baseline = pitch_range < 0 ? (pitch_range+100)*baseline/100 :
pitch_range*(100-baseline)/100 + baseline` with
`espeak_voice_pitch_range_baseline = 50` (`:107`), applied to `espeakRANGE`.
Python `set_pitch_range` (`client.py:933-948`); Orca pitch-range UI; `spd-say
-R`.

**Contract:**
- Server: non-int → `511`; store; snapshot `WireParams.PitchRange` (set even if
  unset = 0; 0 maps to native baseline 50). Success `263`.
- Proto: `int32 pitch_range = 11`.
- espeak-ng: extend `mapParams` to take wire pitch range; map with formula
  above around configurable baseline (default 50) into `nativeParams.Range`
  (currently constant 50). Removes no existing call — `prepare` already sets
  RANGE each utterance (`backend_real.go:454-472`). **S**.
- espeak classic: extend `mapParams`; add `Range` to `nativeParams`; apply
  via `espeak_SetParameter(espeakRANGE, v, 0)` only when changed (avoid ~50 ms
  per utterance); not expressible in SSML prosody. **S/M**.
- RHVoice/piper: no native control; ignore + WARN once; document capability
  gap. (Upstream piper has no pitch_range use either.)

**Tests:** server forwarding with clamping; engine mapping table (−100→0,
0→50, 100→100); real-tag compile; live espeak-ng SetParameter(RANGE) check;
Python round-trip; GET/SET.

---

### G5 — `VOICE_TYPE` (effort **S** server + **M** engines)

**Current:** `SET VOICE_TYPE` lowercases any string without validation and
replies `209 OK VOICE TYPE SET` (`session.go:1030-1034`); stores in
`WireSettings.VoiceType` (`types.go:162-177`) but never forwards it; voice
selection uses `Settings.Voice`; GET returns stored token (`""` if unset). No
mutual exclusion with `SYNTHESIS_VOICE`.

**Expected:** upstream `parse.c:573-581`, `set.c:154-190`: value must be one of
`male1..male3`, `female1..female3`, `child_male`, `child_female`
(case-insens); invalid → `309 ERR COULDNT SET VOICE`; success `209 OK VOICE
SET`; setting symbolic voice clears synthesis voice and vice versa; GET
VOICE_TYPE returns uppercase token or `NO_VOICE` (`parse.c:1006-1044`). LIST
VOICES lists 8 names. espeak selects through `espeak_VOICE` selector
gender/variant/age (`speechd/src/modules/espeak.c:613-670`); upstream piper
resolves via `module_getvoice(lang, voice_type)` + `AddVoice` config
(`speechd/src/modules/piper.cpp:303-350`). Orca/Python `set_voice` asserts the
8 names (`client.py:1042-1056`).

**Contract:**
- Server: canonical token set
  `male1,male2,male3,female1,female2,female3,child_male,child_female`;
  validate case-insens, else `309`; store lowercase + `voiceTypeSet=true`;
  clear `settings.Voice` (and `Voice` setter clears `VoiceType`); success
  `209 OK VOICE SET`. GET returns uppercase token or `NO_VOICE` when unset.
  At `SPEAK`, when `VoiceType` is set and `Voice` is empty, skip host
  voice-name substitution for the language (still resolve language/engine);
  forward both `Voice` and `VoiceType`.
- Proto: field 13 `voice_type`; precedence in plugin: explicit `Voice` >
  `voice_type` > language default > plugin default.
- espeak-ng/espeak: add backend method to select voice by type using
  `espeak_SetVoiceByProperties` (gender/variant/age: male1/2/3 → gender 1
  variant 1/2/3; female similarly gender 2; child_male/female → age 10 + gender)
  matching upstream `espeak_VOICE` selector. Verify on both libraries.
- RHVoice: select catalogue voice by `Voice.Gender` order for matching language
  (male1..3 = first/second/third male, female similarly; child_* no metadata →
  first matching gender + WARN once).
- piper: catalogue has no gender metadata today; ignore + WARN once (future
  optional `AddVoice`-style map in plugin config).
- stub: unchanged.

**Tests:** server validation (8 names + invalid 309 + case-insensitivity),
mutual exclusion with VOICE/SYNTHESIS_VOICE, GET `NO_VOICE`/uppercase; snapshot
does not substitute voice name; proto round-trip; engine mapping unit tests
(stub backend records selected voice/type); real-tag compile; live espeak-ng
property-select probe; Python `set_voice`.

---

### G6 — `SPELLING` (effort **S** server + **M** engines)

**Current:** `SET SPELLING` accepts anything; only `EqualFold(value,"on")` is
true, every other value silently becomes false (`session.go:1085-1090`).
`Request.Spelling` is forwarded (`session.go:1456`) and proto field 10 exists
(`engine.proto:170`), but no engine reads `GetSpelling()`.

**Expected:** upstream `parse.c:648-651` via `SSIP_ON_OFF_PARAM`: `on|off` else
`513`; disallowed inside BLOCK (`332`); success `207 OK SPELLING SET`; scope
self/all/uid. Upstream espeak module comments spelling out as unimplemented
(`speechd/src/modules/espeak.c:339`); generic modules handle it via message
type. Python `set_spelling(True/False)` sends on/off (`client.py:1007-1021`);
C `spd_set_spelling`; `spd-say -s`.

**Contract:**
- Server: require exactly on/off (case-insens) else `513`; reject inside BLOCK
  (`332`); success `207`; store + snapshot; ignored for SSML-mode utterances
  (defined below). GET returns `on`/`off`.
- Engines:
  - espeak-ng/espeak: when `req.Spelling && !req.Ssml`, rewrite each non-space
    rune of the text into SSML `<say-as interpret-as="tts:char">&#N;</say-as>`
    (whitespace preserved so word boundaries remain audible); keep key/char
    kinds separate (G13). Wrap inside the engine's own SSML envelope; escape
    input as text first. When `req.Ssml`, leave markup untouched and log debug
    (spelling not applied to SSML).
  - RHVoice: best-effort pre-expansion (rune-separated text) if SSML `say-as`
    unsupported; verify live; otherwise ignore + WARN once.
  - piper: pre-expansion would disrupt phonemizer; ignore + WARN once;
    document as unsupported (server still acks 207).
  - stub: unchanged.
- Alternative rejected: host-side text expansion. It would violate SPEC_V2
  D-V2-1 (plugins own wire→native mapping and text processing) and loses
  engine-specific markup/phonemizer behavior.

**Codes:** invalid value `513`; inside block `332`; success `207`; SET failure
`308`.

**Tests:** server on/off/invalid 513/block 332; snapshot; pure-Go espeak
text-wrapper unit test (runes, whitespace, escaping, SSML skip); proto
round-trip; real-tag compile; live Python `set_spelling(True)` smoke (audio
listening manual or captured PCM sanity).

---

### G7 — `BLOCK` (effort **M**, server + dispatch)

**Current:** `cmdBlock` (`session.go:1535-1548`) replies `260` for BEGIN and
`261` for END with no state; nested BEGIN/outside END accepted; no command
restrictions; messages carry no group id (`types.Message.InBlock` unused);
ADR-0002 §2.2 explicitly defers equal-priority preemption "until BLOCK group
IDs".

**Expected:** upstream `parse.c:1091-1110`: per-connection `inside_block` gid
from `++SpeechdStatus.max_gid`; BEGIN outside → 260, nested → `330 ERR ALREADY
INSIDE BLOCK`; END inside → 261, outside → `331 ERR ALREADY OUTSIDE BLOCK`;
invalid sub → 514, missing → 510. Command table (`parse.c:44-61, 99-111`):
outer commands `history, stop, cancel, pause, resume, list, get, help` are
`BLOCK_NO` → `332 ERR NOT ALLOWED INSIDE BLOCK`; `set` subcommands `priority`,
`client_name`, `output_module`, `spelling` are gated (`parse.c:427, 507, 609,
650`); everything else in `SET` and `SPEAK`/`CHAR`/`KEY`/`SOUND_ICON` allowed.
Messages snapshot `reparted = inside_block` (`parse.c:180-190`;
`server.c:120-230`); preemption `stop_priority_except_first`
(`speaking.c:1013-1061`) keeps same-gid messages and evicts others.
Docs (`doc/ssip.texi`) describe a narrower allowed list than the parser; the
parser is the compatibility contract (clients rely on `SET RATE` etc. inside
blocks).

**Contract:**
- Session state `blockGID uint64` (0 outside). BEGIN assigns a nonzero gid from
  a server-wide monotonic source (all sessions share namespace, matching
  `SpeechdStatus.max_gid`), sets active, replies 260. END clears, replies 261.
  Missing/unknown subcommand → 510/514. Use `types.AtomicIDSource` or a
  separate group ID source on `Server`.
- Gate table implemented once in `session.handle`/`cmdSet` before dispatch;
  `332` for disallowed commands. `BLOCK` command itself allowed (BEGIN/END
  handled as above). `QUIT`/`BYE` allowed (upstream handles after table).
- `Request.GroupID` snapshot at admission (0 outside).
- Group-aware equal-priority preemption (only for `TEXT` and `NOTIFICATION`,
  matching upstream `stop_priority_except_first`):
  - Arrival of a standalone (gid 0) request at priority P with a queue/active
    at same P: keep only the newest standalone; remove/cancel all other pending
    same-P requests (each emits `703` if subscribed), and cancel an active
    same-P utterance. (This makes pipelined TEXT replace earlier TEXT, matching
    speech-dispatcher; Orca uses MESSAGE, so interactive speech is unaffected.
    Confirm Q4.)
  - Arrival of a block member (gid != 0) at P: keep all pending same-P
    requests with the same gid; remove pending same-P requests with different
    gids (703 each); cancel active same-P if its gid differs. Members of one
    block never evict each other.
  - Higher-priority strict preemption stays per ADR-0002 (`types.Preempts`);
    upstream `Preempts` deltas remain a separate conformance probe.
  - Scope is per triple `(client, engine, voice)`: a block that changes voice
    or engine cannot be atomic across triples; document limitation (upstream is
    also module/queue based). Cross-client blocks are not a thing upstream
    (block is per connection).
- Interaction with ADR-0002 §2.2 (currently deferred): implementing BLOCK
  requires revisiting the equal-priority deferral for TEXT/NOTIFICATION. If
  ADR-0002's single-mutex lane rewrite is in flight, land BLOCK read/write of
  `GroupID` + eviction hooks together with it; do not parallel-edit
  `internal/dispatch/triple.go` from two agents.

**Codes:** 260/261/330/331/332/510/514.

**Tests:** state codes; nested/outside; gating matrix (each BLOCK_NO verb/SET
param → 332; allowed list works); Request.GroupID propagation; preemption:
standalone TEXT evicts older pending TEXT and active TEXT (703 counts); block
members all survive; second block evicts first block; mixed priorities; same
block ordering FIFO; race/`-race` on lane eviction. Dispatcher unit tests use
the fake engine to hold active utterance.

---

### G8 — `STOP` / `CANCEL` and `ALL` / UID scopes (effort **M**, server + dispatch)

**Current:** `STOP` ignores scope (`session.go:877-884`) and always calls
`CancelClient(s.id)`, replying `210`; `CANCEL` treats `all`, `self`, absent, and
any other token identically (`session.go:885-902`) calling
`CancelClient(s.id)`, replying `213`. `CancelClient`
(`dispatch.go:450-466`) retires the triple worker via `cancelClient()`
(`triple.go:97-122`), cancelling active and all queued requests. Consequence:
`STOP` drops queued messages, `CANCEL ALL` affects only caller, `CANCEL
<msg_id>` self-cancels.

**Expected:** upstream `parse.c:696-763`: `STOP all` → `speaking_stop_all`,
`STOP self|uid` → `speaking_stop(uid)` — stops **active output only**;
queued messages survive. `CANCEL` → `speaking_cancel`/`speaking_cancel_all` —
stops active **and clears the target's queued messages** (`speaking.c:505-620,
968-987`). Numeric arg is client UID; `<=0` → 406; invalid → 514; missing →
510; reply 210/213. `libspeechd.h:135-141, 318-334` (`spd_stop_all`,
`spd_stop_uid`, `spd_cancel_all`, `spd_cancel_uid`); Python `stop`/`cancel`
docstrings (`client.py:801-818`) distinguish "stop current" vs "stop and
discard queues"; `spd-say -S` / `-C`.

**Contract:**
- Shared scope parser C-3 (missing arg = self lenient; Q3).
- Dispatcher API split:
  ```go
  func (d *Dispatcher) StopClient(clientID types.ClientID) // active only; workers stay alive
  func (d *Dispatcher) StopAll()
  func (d *Dispatcher) CancelClient(clientID types.ClientID) // active + queued; retire worker (existing)
  func (d *Dispatcher) CancelAll()
  ```
  `StopClient`/`StopAll` cancel only the currently active request context of
  matching workers (if any); pending lanes remain and the worker continues to
  the next request. Each cancelled active request produces exactly one `703`
  (normal cancel path, subject to its snapshot `Notify.Cancel`; sink `Cancel`
  per ADR-0001).
  `CancelClient`/`CancelAll` cancel active and drain all pending requests of
  matching clients, emitting one `703` per request that had passed admission
  (no `701` for never-started ones).
- `CancelMessage(clientID, msgID)` stays an internal API; never wired to the
  numeric SSIP arg.
- Scope handling: `self` → `s.id`; `all` → dispatch-wide; UID → that ClientID.
  Works regardless of whether the target client is connected (workers keyed by
  ClientID; unknown → no-op success).
- `PAUSE` state: STOP/CANCEL on a paused client clears its pause gate and
  unwinds cancelled active requests normally.

**Ordering:** 210/213 reply is written immediately after the cancellation call
returns (non-blocking triggers); `703` may be observed before or after the
confirmation, as with upstream asynchronous events. Never `703` for a message
whose `225` was not admitted. Never `702` after `703`.

**ADR conflict:** ADR-0002 §2.3 lists queued-removal under both STOP and
CANCEL, and the current `tripleWorker.cancelClient` comment says it is
"intended STOP semantics". This contract requires amending ADR-0002: STOP =
active only, CANCEL = active + queue. See §4.

**Tests:** two sessions, slow fake engine: `STOP self` cancels active, queued
second message then starts and completes; `CANCEL self` cancels active and
queued (both 703); `STOP all` stops other session's active but leaves its queue;
`CANCEL all` clears all sessions; `STOP <uid>`/`CANCEL <uid>` target only that
ClientID; `0`, `-1` → 406; `abc` → 514; pause+stop; race test. Live probes:
`spd-say -S` / `-C` from a second connection against a long utterance from the
first (test daemon, null sink).

---

### G9 — `PAUSE` / `RESUME` (effort **M** host Phase A; **L** full sink pause)

**Current:** `PAUSE`/`RESUME` ignore scope and reply `211`/`212` only
(`session.go:903-913`); no 704/705 events are ever emitted (codes and writer
tags exist in `internal/ssip/writer.go`). No pause state in dispatch.

**Expected:** upstream `parse.c:766-839`: same scope grammar as G8
(`all`/`self`/uid; `<=0` → 406; invalid → 514; missing → 510); reply 211/212.
`speaking_pause` (`speaking.c:636-720`): marks client paused, moves current
message to paused list, emits `704 PAUSED` if subscribed; queued messages wait
(`speaking.c:989-1007`); `RESUME` clears and requeues, emits `705 RESUMED`.
Python `pause`/`resume` docstrings (`client.py:820-849`); C
`spd_pause_all/uid`, `spd_resume_all/uid`; Orca 48.1 does **not** use
pause/resume (its callback map lacks PAUSE/RESUME).

**Contract (Phase A — host-level gate, no engine/sink API change):**
- Scope parse per C-3; dispatcher keeps `paused map[types.ClientID]bool` (or
  per-worker atomic flag) updated by `PauseClient/PauseAll/ResumeClient/ResumeAll`.
- Worker gate: before starting a queued request of a paused client, wait for
  resume or cancel/stop. For the active request, the streaming loop stops
  feeding chunks to the sink at the next chunk boundary (≤ one chunk ≈ 10–50 ms
  + device buffer drain). The engine gRPC stream is flow-controlled by the
  consumer (pause reading); no engine change needed. Watchdogs
  (`firstChunkDeadline` 12 s / `interChunkDeadline` 3 s in `triple.go`) are
  suspended while paused so a pause does not trip engine-wedge failure.
- Events: when an active message that has emitted `701` transitions into
  paused, emit one `704` (frame includes msg_id/client_id) if snapshot
  `notifyPause`; on resume emit one `705` if `notifyResume`, then continue the
  stream (no duplicate `701`/`702`). A client paused before its message starts
  emits no `704`; RESUME lets it start normally. Pausing when nothing is active
  just prevents future starts; RESUME when not paused replies 212 no-op
  (upstream parser always returns OK; docs claim 4xx, code wins).
- Cancel/STOP while paused: normal cancel path → `703`, clear pause; queued
  items drained for CANCEL.
- **Sink/arbiter interaction (known limitation, §4):** Phase A holds the
  output lease/claim while paused; the audio device drains its buffer (ALSA
  `period`/`buffer`; JACK ring) and then plays silence; other clients' speech
  on the shared device waits until resume. Upstream lets other clients speak
  concurrently on the same output. True mid-utterance device pause (`snd_pcm_pause`
  / JACK writer pause) or arbiter lease suspension is a separate **L** follow-up
  requiring ADR-0001 policy and an additive sink API. *(Owner decision Q5.)*

**Codes:** 211/212, 406/514/510, 704/705, 703 on cancel.

**Tests:** dispatcher unit tests with controlled fake stream/chunks: pause
stops chunk delivery; no watchdog failure during long pause (inject short
deadlines); resume continues same message; pause all; pause uid; queued
messages of paused client wait while another client's triple proceeds; 704/705
gated by notification mask; pause+cancel; race. Python end-to-end pause/resume
against test daemon. Live audio listening manual.

---

### G10 — `SET` scope + parameter validation/codes (effort **M**, server-only)

**Current:** `cmdSet` (`session.go:937-1113`) ignores scope (`:942-943`,
comment says SELF-only); applies every parameter to the calling session only;
validation gaps: `VOICE_TYPE` arbitrary (`:1030-1034`), `CAP_LET_RECOGN`
arbitrary (`:1091-1095`), `SPELLING` arbitrary truthiness (`:1085-1090`),
`SSML_MODE` arbitrary truthiness (`:1096-1101`), `PRIORITY` bad token `418`
(`:961-970`), `OUTPUT_MODULE` unknown `422` (`:971-1019`), `NOTIFICATION`
discarded (`:1102-1103`), `DEBUG`/`PAUSE_CONTEXT`/`HISTORY` ack only.

**Expected:** upstream `parse.c:397-692`; scope `self|all|uid` (invalid → 514);
`SSIP_SET_COMMAND` dispatches to `set_*_self`/`_uid`/`_all`; unknown uid →
parameter's `COULDNT_SET_*`; only `self` for `PRIORITY` (301), `CLIENT_NAME`
(514), `NOTIFICATION` (514). Block gating in G7. Python/Orca use `SET self`;
C `_all`/`_uid` helpers. `doc/ssip.texi` documents scope.

**Contract:**
- Server session registry: `Server.sessions` under `srv.mu` (`server.go:167-169`)
  provides snapshot of live sessions for broadcast; `applySet` to targets
  outside `srv.mu` to avoid lock inversion; reply after all target mutations
  complete. New sessions start from defaults (`defaultSettings`), unaffected by
  past `all`.
- Parameter matrix (canonical profile from C-1; legacy profile keeps existing
  numbers where applicable):

  | Param | Scope | Validation | Success | Failure codes |
  |---|---|---|---|---|
  | `CLIENT_NAME` | self | any non-empty string (verify mTLS identity unchanged) | `208` | all/uid → 514; inside block → 332; missing → 510; scope invalid → 514 |
  | `PRIORITY` | self | `important|message|text|notification|progress` | `202` | unknown token → 408; all/uid → 301; inside block → 332 |
  | `OUTPUT_MODULE` | self/all/uid | known enabled engine (incl. DEAD; empty clears selection) | `216` | unknown → 312; inside block → 332 |
  | `LANGUAGE` | self/all/uid | any UTF-8; store canonical tag | `201` | unknown uid → 302 |
  | `VOICE` / `SYNTHESIS_VOICE` | self/all/uid | any string; clears VoiceType | `209` | unknown uid → 309 |
  | `VOICE_TYPE` | self/all/uid | 8 symbolic names (case-insens); clears Voice | `209 OK VOICE SET` | invalid → 309; unknown uid → 309 |
  | `RATE`/`PITCH`/`VOLUME`/`PITCH_RANGE` | self/all/uid | integer; clamp ±100 (C-1) | `203`/`204`/`218`/`263` | non-int → 511; unknown uid → 303/304/314/340 |
  | `PUNCTUATION` | self/all/uid | `all|most|some|none` | `205` | invalid → 514; unknown uid → 305 |
  | `SPELLING` | self/all/uid | `on|off` | `207` | invalid → 513; inside block → 332; unknown uid → 308 |
  | `CAP_LET_RECOGN` | self/all/uid | `none|spell|icon` | `206` | invalid → 514; unknown uid → 306 |
  | `SSML_MODE` | self/all/uid | `on|off` | `219` | invalid → 513; unknown uid → 315 |
  | `NOTIFICATION` | self | event + `on|off` (G1) | `220` | non-self → 514; bad state → 514; unknown event → 316 |
  | `PAUSE_CONTEXT` | self/all/uid | integer (can be negative) | `217` | non-int → 511; unknown uid → 313 |
  | `DEBUG` | self/all/uid | `on|off` | `262` | invalid → 513; unknown uid → 317 |
  | `HISTORY` | self | ack-only minimal (no upstream parser in master) | `299` legacy / `380` canonical? keep `299` until HISTORY work | — |
  | unknown | — | — | — | `500 ERR INVALID COMMAND` (upstream parse_set fallthrough) |

- Missing `SET` args (`len(args) < 3`): canonical `510`; missing value for a
  param (`len(args) < 4`) `510`; missing scope cannot occur if len>=3. (Owner
  decision Q3 for leniency.)
- `SSML_MODE`/`SPELLING` validation fixes false-on-garbage behavior; `GET
  SSML_MODE` already returns on/off from bool.
- `PAUSE_CONTEXT`/`DEBUG` values stored (GET not exposed; fine) or logged.
- Keep `SET OUTPUT_MODULE` fail-fast (312 canonical; WIRE_DIVERGENCES).

**Tests:** table-driven matrix across scope × validation × target session;
two sessions with `SET all RATE 50` and UID form; unknown uid; block gating;
mTLS CLIENT_NAME immutability; update existing tests (`TestSession_SetClamping`,
`TestSession_SetNonInteger`, `TestSession_GetRoundTrip`,
`TestSession_SetPunctuationInvalid`, block gating) to canonical profile; legacy
profile test asserts old codes.

---

### G11 — Language tag case-insensitive normalization (effort **S/M**, server + plugin + engine catalogs)

**Current:** `SET LANGUAGE` stores raw (`session.go:1020-1024`); matching is
exact/case-sensitive: `enginedir.go:103-111` (`voicesForLanguage`), `:121-147`
(`hasVoice`), `:154-173` (`hasLanguage`), `:232-255`
(`defaultVoiceForLanguage` exact map + lowercase primary only);
`internal/plugin/catalog.go:75-109, 119-158` indexes raw keys (only
`primaryLangTag` at 162-170 lowercases); engine catalogs use raw codes
(espeak-ng emits lower `en-us`; piper emits `en-US`; `cmd/voicego-engine-piper/
catalog.go` normalizes `_`→`-` but keeps case); stub `Voices` exact filter.
P-09: Orca builds `en-US`/`ru-RU` from locale; `hasLanguage("ru-RU")` false →
language rewritten to plugin `default_language` (`en`) before voice stage.

**Expected:** BCP-47 language tags are case-insensitive (RFC 5646); Orca 48.1
`_set_family` sends `lang` then `lang-dialect` (`speechdispatcherfactory.py`),
`getVoiceFamiliesForLanguage` lowercases both sides (`:519-530`); upstream
`module_process.c:320-393` language filter uses case-insensitive match and
primary-tag prefix rule; Python treats tags opaque.

**Contract:** implement C-5. Specifically:
- `types.NormalizeLanguageTag`/`MatchLanguage`; all lookup indexes keyed by
  normalized form; original display strings canonicalized when emitted.
- Matching rule: exact after normalization, or one side lacks region and
  primary subtags equal (`en` ↔ `en-us`; `en-US` ↔ `en-us`; `en-GB` ↮ `en-US`).
  Apply to `hasLanguage`, `hasVoice`, `voicesForLanguage`, `voiceLanguage`,
  `defaultVoiceForLanguage`, `LIST SYNTHESIS_VOICES` filter, `X-VOICES`,
  plugin catalog indexes, engine `Validate`/`hasLanguage`/`listVoices`/stub
  filter.
- `SET LANGUAGE` stores canonical normalized; `GET LANGUAGE` returns it;
  forwarded to `SynthRequest.Language`; engines normalize defensively.
- Fix language stage ordering so a valid tag is not replaced by
  `DefaultLanguage` (P-09); retain fallback for unknown tags.
- Voice resolution: `hasVoice` compares language with `MatchLanguage`;
  `defaultVoiceForLanguage` uses normalized map plus primary fallback.

**Tests:** pure-GO normalization table (`en-US`, `en-us`, `en_US`, `en`,
`ru-RU`, `ru`, `zh-Hans-CN`, malformed); `TestSession_EspeakNgPrefixTag_*`
updated to canonical expected values; `SET LANGUAGE ru-RU` + SPEAK against
espeak-ng-shaped catalog with `ru` resolves to `ru` (not default `en`);
`LIST SYNTHESIS_VOICES ru-RU`; `X-VOICES espeak-ng ru-RU`; plugin catalog
build tests; live Orca smoke.

---

### G12 — `LIST SYNTHESIS_VOICES` filter and `X-LANGUAGES`/`X-VOICES` (effort **S/M**, server-only)

**Current:** `cmdListSynthesisVoices` (`session.go:1659-1683`) ignores args,
returns all voices of current engine (`249`, TAB fields, `"none"` placeholders).
`cmdXLanguages` (`:1861-1880`) requires an engine arg, else 410; unknown engine
410. `cmdXVoices` (`:1896-1925`) requires engine + language, exact
`hasLanguage` (case-sensitive), else 410; output `<name> <gender> lazy`.
`X-CAPABILITIES` (`:1803-1825`) advertises all five extensions. Only
X-PING/X-CAPABILITIES have integration tests (`cmd/voicegod/integration_xverbs*_test.go`);
no tests for X-LANGUAGES/X-VOICES or filtered LIST.

**Expected:** upstream `parse.c:909-989`: `LIST SYNTHESIS_VOICES [language
[variant]]`, passes args to module; `module_process.c:320-393`: language filter
case-insensitive exact or primary prefix, variant case-insensitive exact;
empty list returns `249` terminator; unknown LIST type → 514. Python
`list_synthesis_voices(language, variant)` (`client.py:851-880`) parses TAB
triples and sends both args; Orca fetches full list and filters
(`speechdispatcherfactory.py:402-449`). `SPEC_V2.md` §7.2-7.5 freezes
X-ENGINES/LANGUAGES/VOICES codes 282/283/284 and LIST 250/249/247; §7.7 says
lazy engine before first spawn has an empty sub-catalog.

**Contract:**
- `LIST SYNTHESIS_VOICES [language [variant]]`: use current engine catalog
  (`resolveCurrentCatalog`); language from arg 2 matched by G11 rule; variant
  from arg 3 (case-insensitive exact; `"none"` matches empty variant); up to 2
  extra args; no args = all voices. Emit canonical language; preserve catalogue
  order; skip nameless voices; empty match → `249` with no continuation lines
  + terminator. Unknown current module → canonical 514/410 per profile.
- `X-LANGUAGES [engine]`: engine optional; omitted → session's current engine
  (`engineName` else `defaults.Engine`); explicit unknown/EXCLUDED → 514 with
  known-engines hint (current 410 becomes canonical 514 per C-1). Lines
  `283-<canonical-code> <name>`, terminator `283 OK LANGUAGE LIST SENT`.
- `X-VOICES [engine [language]]`: engine optional → current engine; language
  optional → all voices of the engine (filtered by G11 if provided); unknown
  language keeps current explicit error (`514` with available-languages hint)
  so callers notice typos; lazy engine before first spawn emits `284` with zero
  lines (SPEC §7.7). Lines unchanged `<name> <gender> lazy`; terminator `284
  OK VOICE LIST SENT`.
- Keep all frozen terminator codes/format; no new wire fields.
- Update HELP/X-CAPABILITIES docs and `SSIP_VERBS.md` (currently stale Phase-2
  snapshot) with X-ENGINES/X-LANGUAGES/X-VOICES.

**Tests:** X-LANGUAGES no-arg uses current engine; explicit engine; unknown;
lazy empty; X-VOICES engine+lang case-insensitive (`ru-RU`, `en-US`), primary
fallback, no-language-all, unknown lang error, lazy empty; LIST filter language
only, language+variant, unknown → empty 249, canonical codes; raw SSIP and
Python `send_command` probes.

---

### G13 — `CHAR` / `KEY` / `SOUND_ICON` (effort **M**, server + proto + engines)

**Current:** `session.handle` (`session.go:844-876`) aliases all three to
`enqueueSpeakOpts(strings.Join(args," "), {forcePlainText:true})`; no kind is
carried; `"space"` is not mapped; KEY spoken literally; SOUND_ICON speaks its
name and replies `225`; missing arg → `411`. P-08 suggested `226`/407 for
SOUND_ICON, but upstream `parse_snd_icon` → `parse_general_event` replies
`225-<id>`/`225 OK MESSAGE QUEUED` for all three; `226` (`OK_SND_ICON_QUEUED`)
is defined but unused by `parse.c`; icon-not-found `407` is not produced by the
parser either.

**Expected:** upstream `parse.c:840-888`: first parameter only (NO_CONV); missing
→ `510`; invalid UTF-8 → `501`; CHAR/KEY `"space"` → `" "`; reply `225`.
Module handling `speechd/src/modules/espeak.c:347-407`: CHAR →
`<say-as interpret-as="tts:char">&#N;</say-as>`; KEY →
`<say-as interpret-as="tts:key">key</say-as>` with substitutions
(`space`, `tab`, `_`, `"`); SOUND_ICON → `<audio src="folder/name">name</audio>`
fallback text name. Pipper module handles sound icon via `SoundIconFolder`
(`piper.cpp:443-460`) and treats CHAR/KEY as text. Python `char()` replaces
space with `space` (`client.py:764-776`), `key()`, `sound_icon()`
(`:777-800`); Orca key echo uses KEY; `spd-say -I`.

**Contract:**
- Server: parse first argument (keep `args[0]` token; if quoted/space behavior
  needed, use first param as upstream; join is unnecessary). Missing → `510`
  (`500` legacy 411?). Validate UTF-8 → `501`. For CHAR/KEY map exact `"space"`
  → `" "` before dispatch. Reply `225` (same admission path as SPEAK); do not
  emit 226/407. `Request.Kind` set (`MsgChar`/`MsgKey`/`MsgSoundIcon`) and
  `forcePlainText` retained; `SSML=false`.
- Proto: `UtteranceKind kind = 14`.
- espeak-ng/espeak: implement the upstream markup per kind:
  - CHAR: `<say-as interpret-as="tts:char">&#<codepoint>;</say-as>` for the
    single rune (space as U+0020; verify espeak speaks "space").
  - KEY: substitute `space`→`space`, `\t`→`tab`, `_`→`underscore`,
    `"`→`double-quote` (upstream exact table) and wrap
    `<say-as interpret-as="tts:key">…</say-as>`; escape `&<>`.
  - SOUND_ICON: new optional plugin config `sound_icons_dir` (default empty,
    checked at init); if file `<dir>/<name>.wav` (or `.ogg`?) exists emit
    `<audio src="…">name</audio>`; else speak name as text. No config schema
    break (additive key; document).
- RHVoice: CHAR/KEY speak the mapped token as text (or SSML if supported);
  SOUND_ICON speaks name. Document approximation.
- piper: CHAR/KEY map token and speak as text; SOUND_ICON speaks name (or
  `audio` unsupported in sentence pipeline). Document.
- stub: unchanged (silence duration from text length).

**Tests:** server syntax (missing → 510, UTF-8 → 501 if added, space mapping),
kind forwarded (fake router sees `Kind`), reply 225; espeak pure-Go markup
helper tests; proto round-trip; Python `char('x')`, `key('Up')`,
`sound_icon('bell')`; live Orca key echo / `spd-say -I` smoke.

---

### G14 — Reply-stream compatibility, `HISTORY`, `GET OUTPUT_MODULE`, docs (effort **S/M**, mostly server-only)

**Orca / libspeechd reply-stream (priority):**
- P-01/P-02/PROTO-1/PROTO-5 are fixed (§0); keep invariants under every new
  handler (G1–G13): 225 before any event; one terminal; no reply code with
  trailing junk; multi-line replies use tab/space-separated continuation lines
  and a terminator of the same code; event frames exactly
  700/701/702/703/704/705 with `msg_id`, `client_id`, optional mark/tag
  (`internal/ssip/writer.go`).
- G1 notification gating + safety exception; G14 writer critical-drop close
  (C-7); index mark CR/LF sanitization.
- Empty `SPEAK` data block: upstream returns `227 OK MESSAGE CANCELED`
  (`msg.h`, `parse.c enddata` when `o_bytes == 0`); voicego currently enqueues
  an empty utterance. Match upstream: zero-byte text payload → single-line
  `227` (no 225, no events). *(Owner decision Q7; low risk.)*
- `HISTORY` (`session.go:1517-1531`): `GET CLIENT_ID` stays `245`. Malformed
  HISTORY → 510; `GET CLIENT_LIST`/`GET CLIENT_MESSAGES`/unsupported/cursor
  forms → canonical `380`; `GET LAST` optional S if wanting parity with
  upstream `history_get_last` (upstream returns client's last message id);
  otherwise document unsupported. Do not implement full history store this
  sprint.
- `GET OUTPUT_MODULE` (`session.go:1116-1169`): return effective engine
  (`engineName` if non-empty, else `defaults.Engine`, else first enabled engine;
  never empty continuation). Fixes P-11 / Orca `cycle_synthesizer`. Keep `SET
  OUTPUT_MODULE ""` deferred-lookup semantics.
- `GET VOICE_TYPE`: `NO_VOICE` when unset (upstream `parse.c:1006-1044`).
- `GET PITCH_RANGE` remains a voicego extension (upstream parse_get lacks it);
  returns integer.
- Oversize text command line (PROTO-2): current read loop closes connection
  with comment saying reject-without-drop; fix to emit canonical error (500/510)
  then close, or update comment/test. **S**.
- Docs (P-12/PROTO-4): update `docs/WIRE_DIVERGENCES.md` (new notification
  default/safety exception, canonical profile, clamping, output-module
  fail-fast, engine param approximations, PAUSE lease limitation, language
  canonical emission), `SSIP_VERBS.md` (full current verb table including
  LIST/X-verbs and parameters), `docs/MIGRATION.md` overclaims, README
  compatibility claim, `help` response listing X- verbs? (upstream HELP has no
  X- entries; keep HELP standard, document X- in SSIP_VERBS).
- Orca in-tree add-on O-01..O-03 and autospawn O-04 are **not** server-side
  code gaps; recommend a separate platform/contrib task (stock Orca 48.1 via
  `SPEECHD_ADDRESS=unix_socket:<path>` is the supported test path). Server should
  still be tested against stock Orca factory.

**Tests:** client-level conformance harness listed in §6; Python
`SSIPClient(autospawn=False)` init + callbacks + failure-injection stream
desync check; C `libspeechd` probe; raw SSIP tests for HISTORY output-module
GET; oversize line.

---

## 3. Server-only vs engine-plugin changes

### 3.1 Matrix

| Work item | Server (`internal/`) | Proto `pkg/api/engine/v1` | espeak-ng | espeak | rhvoice | piper |
|---|---|---|---|---|---|---|
| G1 NOTIFICATION | yes (mask, snapshot, filter) | — | — | — | — | — |
| G2 PUNCTUATION | validation, forward (existing field) | field 9 used | apply per-request (API verify) | apply per-request | per-message enum | ignore+WARN |
| G3 CAP_LET_RECOGN | validation, snapshot | add field 12 | apply via SetParameter (verify) | apply via SetParameter | per-message enum | ignore+WARN |
| G4 PITCH_RANGE | clamp, snapshot, WireParams | add field 11 | map to Range (already set) | map + SetParameter on change | ignore+WARN | ignore+WARN |
| G5 VOICE_TYPE | validation, mutual exclusion, GET | add field 13 | voice selector by properties | voice selector by properties | gender match cascade | ignore+WARN |
| G6 SPELLING | on/off, block gate | field 10 used | say-as char rewrite | say-as char rewrite | best-effort/ignore | ignore+WARN |
| G7 BLOCK | gid state, gating command, GroupID | — | — | — | — | — |
| G7 group preemption | dispatch lanes + Request.GroupID | — | — | — | — | — |
| G8 STOP/CANCEL scopes | handlers, Dispatcher Stop*/Cancel* | — | — | — | — | — |
| G9 PAUSE/RESUME | handlers, dispatcher gate, 704/705 | — | — | — | — | — |
| G10 SET scope+validation | server registry broadcast, codes | — | — | — | — | — |
| G11 language normalization | enginedir, plugin/catalog, server stage | — | catalog normalize | catalog normalize | catalog normalize | catalog normalize (+ piper `_`→`-`) |
| G12 LIST/X-verbs | handlers, HELP/docs | — | — | — | — | — |
| G13 CHAR/KEY/ICON | kind snapshot, space map, codes | add kind enum field 14 | markup per upstream; optional icons dir | markup per upstream; optional icons dir | speak mapped token | speak mapped token |
| G14 reply stream/HISTORY/GET/docs | yes | — | — | — | — | — |
| C-1 profile | `codes.go`, config, handlers | — | — | — | — | — |

Stub (`cmd/voicego-engine-stub`) recompiles for the minor bump; no behavior
change required (may optionally expose kind/params in debug logs for tests).

### 3.2 Interface sketches

**Proto (additive, ProtocolMinor 2):**

```proto
enum UtteranceKind {
  UTTERANCE_KIND_TEXT = 0;
  UTTERANCE_KIND_CHAR = 1;
  UTTERANCE_KIND_KEY = 2;
  UTTERANCE_KIND_SOUND_ICON = 3;
}

message SynthRequest {
  string text = 1;
  string voice = 2;
  string language = 3;
  int32 rate = 4;
  int32 pitch = 5;
  int32 volume = 6;
  bool ssml = 7;
  string utterance_id = 8;
  string punctuation = 9;     // "" = plugin config default; none|some|most|all
  bool spelling = 10;
  int32 pitch_range = 11;     // -100..100, 0 = native default range
  string cap_let_recogn = 12; // "" = plugin config default; none|spell|icon
  string voice_type = 13;     // "" = unset; male1..child_female
  UtteranceKind kind = 14;
}
```

**Dispatch API additions:**

```go
// Stop cancels only the active request of the target(s); queued requests and
// worker goroutines remain.
func (d *Dispatcher) StopClient(clientID types.ClientID)
func (d *Dispatcher) StopAll()
// Cancel cancels active and drains pending requests for the target(s).
func (d *Dispatcher) CancelClient(clientID types.ClientID) // existing; retire worker
func (d *Dispatcher) CancelAll()
// Pause/Resume gate chunk delivery and dequeue for target clients.
func (d *Dispatcher) PauseClient(clientID types.ClientID)
func (d *Dispatcher) PauseAll()
func (d *Dispatcher) ResumeClient(clientID types.ClientID)
func (d *Dispatcher) ResumeAll()
```

**Session scope helper and set snapshot** as in C-2/C-3. Keep `cancelMessage`
internal only.

---

## 4. Conflicts with ADR-0001 / ADR-0002 in flight

1. **ADR-0002 §2.3 STOP semantics.** ADR text groups queued removal under both
   STOP and CANCEL, and `tripleWorker.cancelClient` was labelled "intended STOP
   semantics". Upstream (`parse.c:696-763`, `speaking.c:505-620`) defines STOP
   = stop active only, queued survive; CANCEL = stop active + clear queues. This
   contract requires amending ADR-0002 §2.3 and splitting dispatcher APIs
   (`StopClient/StopAll` vs `CancelClient/CancelAll`). **Must be settled before
   G8 implementation.**
2. **ADR-0002 §2.2 equal-priority preemption deferred "until BLOCK group
   IDs".** G7 implements BLOCK group IDs and the upstream group rule, so the
   deferral is lifted for TEXT/NOTIFICATION. This changes behavior for
   pipelined standalone TEXT (newest evicts older pending/active same-priority
   TEXT); Orca uses MESSAGE so interactive speech is unchanged. Coordinate
   semantics/tests with ADR-0002 and confirm owner acceptance (Q4). Upstream
   `types.Preempts` deltas (MESSAGE preempts TEXT, IMPORTANT keeps queued
   MESSAGE) remain open — keep conformance probe separate, do not silently
   change without data.
3. **ADR-0002 §2.4 admission callback replacing `admissionMu`.** The new
   `Enqueue(ctx, req, onAdmitted)` must:
   - invoke `onAdmitted` while holding whatever lock makes `225` enqueue atomic
     relative to worker event callbacks, or enqueue the 225 frame via the same
     writer ordering mechanism;
   - snapshot `Notify`, `Kind`, `GroupID`, `Punctuation`, `CapLetRecogn`,
     `VoiceType`, `PitchRange` before admission;
   - preserve the "never event before 225" invariant tested by
     `TestSession_Queued225BeforeEvents`.
   Add tests for events triggered by group preemption (G7) and STOP (G8) in the
   same admission window.
4. **ADR-0001 single-sink lease vs PAUSE/RESUME.** Under Phase A pause, the
   worker keeps its module claim/arbiter lease while paused, blocking other
   clients on a shared device until resume (upstream lets others speak). Options
   are: accept and document in Phase A (recommended for this sprint), or extend
   ADR-0001 with lease suspension (plus sink-level pause later). Also ensure
   G7/G8 active cancellation uses the normal terminal cancel path with sink
   `Cancel` per ADR-0001, and arbiter preemption does not emit duplicate SSIP
   events (only worker emits 703).
5. **Shared files / sequencing.** G7–G10, G12–G14 touch
   `internal/server/session.go`, `internal/dispatch/dispatch.go`,
   `internal/dispatch/triple.go`, `internal/server/session_test.go`, and proto
   generated code — the same files ADR-0001/0002 Sprint 1 work will touch.
   Serialize: land ADR-0002 queue refactor (or its `Enqueue`/lane API) first, or
   have the conformance implementer rebase after queue changes; never two agents
   editing those files concurrently. `pkg/api/engine/v1` regenerate + all
   plugins compile is its own gate step.
6. **Writer drop policy (ADR-0002 invariant 6).** ADR-0002 says writer policy is
   unchanged this sprint; C-7's close-on-critical-drop is an additive
   reliability fix that should be scheduled with observability/backpressure, not
   folded into the queue rewrite without coordination.

---

## 5. Recommended one-sprint slice and effort rollup

Prioritized for one sprint (highest client-visible value, least contention):

1. **G1 `SET NOTIFICATION` + C-6** (S) and **G8 STOP/CANCEL scopes** (M) —
   fixes Orca/spd-say silent failures (`spd-say -C`/`-S`, event floods, stream
   compatibility). Requires ADR-0002 §2.3 decision.
2. **G14 reply-stream items** (S/M): GET OUTPUT_MODULE, empty SPEAK 227, HISTORY
   canonical codes, 225/terminal invariants, writer drop close, docs update.
3. **C-1 reply-code profile + G10 SET scope/validation** (S/M + M) — upstream
   compatibility foundation for all remaining params.
4. **G11 language normalization** (S/M) + **G12 LIST filter / X-verbs args +
   tests** (S/M) — P-07/P-09, unblocks Orca locale (`ru-RU`, `en-US`).
5. **G2–G6 parameter plumbing** (server S + C-4 proto S + engines M–L combined):
   do espeak-ng + espeak first (pitch_range, punctuation, cap-let, voice_type,
   spelling, kind), RHVoice second, piper last (documented unsupported).
   Start with the shared proto bump and server snapshot (C-2/C-4) so engines can
   land in parallel with fake-based tests.
6. **G7 BLOCK** (M) if ADR-0002 lane work lands early enough; otherwise next
   sprint (it is the most entangled with ADR-0002 §2.2).
7. **G9 PAUSE/RESUME Phase A** (M): include only if Q5 accepts lease-hold
   limitation; otherwise keep 211/212 ack-only in this sprint and implement
   with arbiter policy later.
8. **G13 CHAR/KEY/SOUND_ICON** (M): server kind + espeak/espeak-ng markup; can
   land with parameter plumbing; RHVoice/piper token fallback.

Rough effort by owner (one engineer each, not calendar): server-only work
(G1, G8 host, G10, G11 host, G12, G14, C-1) ≈ 1–1.5 engineer-weeks total;
proto + four engine plugins (G2–G6, G13) ≈ 1.5–2 engineer-weeks; G7 BLOCK +
G9 Phase A ≈ 1 engineer-week each including tests. Parallelizable across
disjoint file sets only after the shared `session.go`/`dispatch.go`/proto
foundation lands.

---

## 6. Test and conformance validation plan

### 6.1 Go unit/race tests (gate-covered)

- `internal/server`:
  `TestSession_NotificationMask`, `TestSession_StopCancelScopes`,
  `TestSession_BlockStateAndGating`, `TestSession_BlockGroupPreemption`,
  `TestSession_PauseResumeEvents`, `TestSession_ParamsSnapshotted`,
  `TestSession_KindsAndSpace`, `TestSession_ListFilter`,
  `TestSession_XLanguagesVoices`, `TestSession_ErrorProfile`,
  `TestSession_GetOutputModuleEffective`, `TestSession_EmptySpeak227`,
  `TestSession_WriterCriticalDropCloses`, `TestSession_HistoryCodes`.
  Existing tests updated for default notifications, canonical codes, canonical
  language emission, `TestSession_GetRoundTrip` (`VOICE_TYPE` → `NO_VOICE` /
  uppercase), `TestSession_BlockBeginEnd`, `TestSession_PauseResumeStubs`.
- `internal/dispatch`: `TestDispatcher_StopVsCancelScope`,
  `TestDispatcher_CancelAll`, `TestDispatcher_BlockGroupEviction`,
  `TestDispatcher_PauseGateAndWatchdogs` (with fake stream/chunk control).
- `internal/server/enginedir` + `internal/plugin`: normalization index tests;
  catalog rebuild tests.
- Engine plugins: pure-Go mapping helper tests
  (`mapParams` pitch range, punctuation/cap-let/voice-type mapping, spelling
  wrapper, char/key markup, space mapping); stub backend capture tests;
  `make gate` compiles all four real-tag plugins (cgo) and verifies
  `make verify-ldd` still shows no TTS linkage in `voicegod`.
- Fuzz: `internal/ssip` fuzz seeds for new grammar tokens (scopes, notification,
  block, char/key UTF-8), ensuring no panics.

### 6.2 Live probes (`/live-test`, isolated test daemon under `/tmp/user/1000/voicego-test/`, null sink)

1. **Python `speechd` 0.12.0 script** (`autospawn=False`): full init handshake
   (CLIENT_NAME, HISTORY GET CLIENT_ID, 6× NOTIFICATION), speak callback order
   (225 then 700-703 only when subscribed, none when off), failure injection via
   stub `error_synth` asserting no reply-stream desync for the *next* command,
   `cancel(ALL)` / `stop(ALL)` from a second client, pause/resume 704/705,
   `list_synthesis_voices(language=..., variant=...)`, `set_punctuation`,
   `set_cap_let_recogn`, `set_spelling`, `set_pitch_range`, `set_voice`,
   `set_synthesis_voice`, `char`, `key`, `sound_icon`, `block_begin/end`.
2. **C `libspeechd` probe** compiled against `/usr/include/speech-dispatcher`:
   `spd-say -w/-S/-C/-t/-R/-m/-s/-e/-I/-L/-O`, plus a tiny program calling
   `spd_set_punctuation`, `spd_set_capital_letters`, `spd_set_pitch_range`,
   `spd_set_voice_type`, `spd_list_synthesis_voices2`, `spd_set_notification_off`
   and confirming no unexpected 7xx frame desyncs the reply stream.
3. **Stock Orca 48.1 factory smoke** with `SPEECHD_ADDRESS=unix_socket:<test
   socket>` (no production session bus/audio): say-all, stop via `spd-say -C`,
   punctuation level change, capitalization icon/spell, language `ru-RU`,
   pitch-range slider; verify events and no fd/daemon left behind.
4. **Engine real-tag probes** (where audio capture/aggregate is available):
   espeak-ng/espeak punctuation/capitals/pitch-range API success and audible
   difference (capture PCM differences or getter), RHVoice per-message
   punctuation/capitals, piper unsupported WARN once. If espeak-ng
   `SetParameter(PUNCTUATION/CAPITALS)` fails on this host, record exact error
   and decide fallback (report Q8); do not weaken the contract silently.

### 6.3 Acceptance metrics

- Zero reply-stream desync (off-by-one reply) in Python and C fault-injection
  probes.
- Every message: `225` strictly before any event of that message; exactly one
  terminal; no `701` for pre-start cancel.
- Subscription matrix: all 6 events off by default; each independently
  subscribable; `all` toggles all; failure terminal always delivered.
- `STOP` preserves queue; `CANCEL` clears it; `ALL` and UID scopes verified with
  two sessions.
- Case-insensitive tags: `ru-RU`, `en-US`, `en_US`, `en` resolve against
  lower-case catalogs and appear canonical in replies; `LIST SYNTHESIS_VOICES
  ru-RU` filters; `X-VOICES` defaults to current engine and all voices.
- All five parameters and `CHAR`/`KEY`/`SOUND_ICON` observable in
  `SynthRequest` (fake router capture) and applied in at least espeak-ng,
  espeak, RHVoice (piper documented unsupported).
- `make gate` green; `make verify-ldd` still clean; race tests green on
  dispatch/server.

---

## 7. Open questions for the orchestrator / owner

1. **Q1 — Reply-code profile default.** Switch to canonical upstream codes
   (`514/510/511/513/500/3xx/330-332/380`) by default now with a `legacy`
   config flag, or default `legacy` and flip in v2.1.0? This contract recommends
   canonical default + legacy flag; it is a wire-visible change for any client
   matching voicego's invented numbers, and `SET OUTPUT_MODULE <unknown>`
   changes `422 → 312` while keeping fail-fast.
2. **Q2 — Notification mask and safety exception.** Confirm default mask off
   (upstream parity; requires updating Go test fixtures to subscribe) and that
   post-admission failure terminal (`703` / id-carrying 5xx) bypasses the mask.
3. **Q3 — Leniency on missing scope/params.** Keep accepting missing scope as
   `self` for STOP/CANCEL/PAUSE/RESUME (`CANCEL` alone → 213; current tests),
   and keep numeric clamping for rate/pitch/volume/pitch_range; or match
   upstream strictly (510 missing, 409-416 range errors)? This contract
   recommends lenient missing-scope + clamping, documented in
   `WIRE_DIVERGENCES.md`.
4. **Q4 — BLOCK equal-priority preemption.** Adopt upstream standalone TEXT
   self-preemption (newest TEXT evicts older pending/active same-priority TEXT)
   together with BLOCK grouping, revising ADR-0002 §2.2? Or implement BLOCK
   IDs/immunity only and leave standalone preemption to a later conformance
   probe? This contract recommends upstream semantics with the Orca note
   (MESSAGE unaffected) and ADR amendment.
5. **Q5 — PAUSE/RESUME scope vs ADR-0001.** Accept Phase A host-level pause
   (active message holds the output lease until resume; other clients may wait;
   no sink API change) for this sprint, or defer pause/resume until the output
   arbiter supports lease suspension/sink pause? This contract recommends Phase
   A if the limitation is acceptable; otherwise keep ack-only and schedule full
   pause with ADR-0001.
6. **Q6 — Canonical language emission.** Confirm canonicalizing emitted catalog
   codes (`en-us` → `en-US`) in LIST/X-verbs/GetInfo (wire-visible; improves
   Orca exact matching; updates Go tests). Alternative: compare
   case-insensitively but keep original plugin casing.
7. **Q7 — Empty `SPEAK` payload.** Match upstream `227 OK MESSAGE CANCELED`
   for zero-byte SPEAK data instead of queueing an empty utterance? Low risk;
   flag for completeness.
8. **Q8 — espeak-ng C API verification.** Upstream's espeak-ng module uses
   legacy `espeak_SetParameter(espeakPUNCTUATION/CAPITALS, …)` successfully;
   voicego's espeak-ng backend comment/real-HW test claims EINVAL. Requires a
   `c-cpp-engineer` live check on Debian 13 espeak-ng 1.52. If support is
   genuinely absent, is the documented per-engine degradation (espeak-ng
   ignores punctuation/capitals with WARN once) acceptable while espeak classic
   and RHVoice support them?
9. **Out-of-contract follow-ups:** Orca in-tree add-on API/autospawn fixes
   (O-01..O-04) belong to a separate platform/contrib task; full mid-utterance
   sink pause or arbiter lease suspension (ADR-0001); upstream
   `types.Preempts` MESSAGE/TEXT/IMPORTANT deltas need a conformance probe.
