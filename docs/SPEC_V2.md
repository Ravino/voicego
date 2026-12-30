# voicego v2 — Specification (engine plugin wire + lifecycle)

**Status:** detailed wire/lifecycle specification for the v2 engine-plugin pivot,
**implemented** in the current tree (v2.0.x and the 2026-12 supervision /
conformance waves). The canonical proto is
`pkg/api/engine/v1/engine.proto`; the proto blocks below are illustrative and
pin field numbers, types and semantics the implementation honours.

**Implementation status (2026-12-21):** the engine-plugin architecture, config
split, supervisor lifecycle, crash policy, catalogs, stub engine and error
model are implemented. Additional implemented changes since this spec was
written:

- **v2.4.0 release (engine reliability and contract, ADR-0014/ADR-0012):**
  - **Protocol MAJOR 1 / MINOR 3, SDK `1.3.0`:** additive `EngineInfo.default_punctuation`
    (field 11); capability bits are now normative host behavior (`supports_cancel`
    gates the `Cancel` RPC; host SSML stripping, spelling clearing, index-mark/
    progress drop, reentrant serialisation with INFO, conservative lazy
    `supports_voice_type`); `GET PUNCTUATION` reflects the effective engine's
    plugin default when minor ≥ 3 and canonical (else `none`); `SPEAK` rejects
    invalid UTF-8 synchronously (`501`/`412`); SDK `CGoExecutor` panic recovery
    and bounded stop, public `ValidateCatalog`/`CatalogIssue`, `enginetest`/CLI
    v1.3. Details: [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) §1.2, §3.1;
    [`ENGINE_CONTRACT.md`](ENGINE_CONTRACT.md) §8b.
  - **Recoverable DEAD (ADR-0014 §2.1):** post-READY crashes enter crash backoff
    then a recoverable `DEAD` (quarantine → bounded exponential cooldown probes →
    READY or terminal `DEAD`) with global `[engines]` keys `recovery_cooldown`
    (default `10s`; `0s` disables recovery), `recovery_cooldown_max` (default
    `5m`) and `recovery_max_attempts` (default `5`; `-1` unlimited).
    Since ADR-0022 (v2.8.x) the watchdog gate is server accept loops +
    `Supervisor.Alive()` (engine states never withhold keepalive);
    `Supervisor.Healthy()` remains the availability diagnostic. Timeout-class
    health/spawn/respawn/probe failures enter recoverable timeout quarantine
    and never consume hard budgets or reach terminal `DEAD`. Details in §5.1, §6.
- **Engine ProtocolMinor 2 (parameter wave G2–G6, G13):** `SynthRequest` fields
  11–14 + `UtteranceKind`, `Capabilities` fields 7–11, host minor-gating and
  minor-1 `CHAR`/`KEY "space"` restoration (`docs/ENGINE_CONTRACT.md` §8b).
- **SSIP conformance wave (server items G1, G8, G10, G11, G12, G14):**
  `SET NOTIFICATION` (default off, failure safety exception); shared
  `self`/`all`/client-UID scope grammar with active-only `STOP` and
  active+queued `CANCEL`; canonical upstream reply codes by default
  (`[ssip] reply_code_profile = "legacy"` for the historical 4xx family);
  language-tag normalization; `LIST SYNTHESIS_VOICES` filters; empty SPEAK
  `227`; `GET OUTPUT_MODULE`; `CHAR`/`KEY`/`SOUND_ICON` kinds.
- **v2.2 release (engine plugin contract 1.2, ADR-0007/0008/0009):**
  - **Plugin boundary hardened:** protocol MAJOR 1 / MINOR 2 frozen, additive-
    only policy, effective minor `min(host, plugin)`, strict mono S16LE/F32LE
    PCM validation and error mapping, discovery/permissions/env-isolation
    rules, optional `plugin_dir`/`config`, wired `validate = "warn"|"strict"`,
    eager-boot warmup, `voicego-plugin` CLI (`init`/`check`), `enginetest`
    conformance kit, SDK 1.2.0 hardening and error truncation. Normative
    contract and developer guide: [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md),
    [`PLUGIN_DEV.md`](PLUGIN_DEV.md).
  - **Behavioural `PAUSE`/`RESUME` implemented (ADR-0008):** scoped pause/resume
    with `211`/`212` replies, `704`/`705` events (notification-gated),
    `PauseController`/`Caps.Pausable` sink contract (ALSA/JACK), STOP/CANCEL
    pause clearing; a paused active lease continues to hold the output module
    (documented limitation). See `SSIP_VERBS.md` and
    `docs/WIRE_DIVERGENCES.md`.
  - **`BLOCK` grouping implemented (v2.8.5, ADR-0009 §7 / ADR-0002 §7):**
    per-connection `blockGID` from a server-wide monotonic source,
    `260`/`330`/`261`/`331` replies, probe-confirmed `332` in-block gate
    (verbs and `SET` parameters), `Request.GroupID` snapshot, group-aware
    equal-priority `TEXT`/`NOTIFICATION` eviction with one `703` per pending
    victim, immediate-cancel `NOTIFICATION` (`225` before `703`), and default
    session priority `MESSAGE` (stock parity). See `SSIP_VERBS.md` and
    `docs/WIRE_DIVERGENCES.md`.
  - **Still deferred:** strict-higher `types.Preempts` parity with stock
    (MESSAGE vs TEXT, queued IMPORTANT), full `HISTORY` (only minimal
    `HISTORY GET CLIENT_ID` is implemented) and paused-lease suspension. See
    `SSIP_VERBS.md` and `docs/WIRE_DIVERGENCES.md`.
  - **Audio:** F32LE accepted end-to-end by the ALSA/JACK/PipeWire sink
    adapters (normalised to S16LE internally; `achieved` remains S16LE);
    startup sink prewarm opens at the default engine's advertised default
    format when mono over its resolved sink route. v2.3 adds the in-process
    native `pipewire` sink and config-only sink selection (`output_module`
    override/`"auto"`); SSIP `SET OUTPUT_MODULE` remains engine-only (ADR-0010,
    ADR-0011).
- **Dispatch/sink/supervision:** bounded per-triple queue with aging and
  preemption (ADR-0002); per-module Output Arbiter, sink diagnostics and
  optional device events (ADR-0001, ADR-0006); plugin process lifecycle and
  shutdown budgets (ADR-0003); systemd readiness/watchdog/socket activation
  (ADR-0004); zero-downtime handoff is a non-goal (ADR-0005); startup sink
  prewarm `[server].sink_prewarm` default `true` with metrics.

> **v2.2 amendment note.** The body below is the original v2 design
> specification, retained for rationale and history. Where a v2.2 implementation
> change supersedes a statement below, the paragraph carries a bold
> **v2.2 update** note. The authoritative current contract is
> [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) plus [`CONFIG.md`](CONFIG.md),
> [`ENGINES.md`](ENGINES.md), and [`SSIP_VERBS.md`](../SSIP_VERBS.md).

**Basis (do not contradict):** `docs/ARCHITECTURE_V2.md` is the APPROVED
architecture; this document elaborates it, it does not re-decide it. The SSIP
wire (`SPEC.md`, `SSIP_VERBS.md`, `TRANSPORTS.md`, `BINARY_SSIP.md`,
`MTLS_SETUP.md`) is frozen for stock-client compatibility, with documented
divergences in `docs/WIRE_DIVERGENCES.md` — the plugin layer specified here
sits strictly BELOW SSIP. The Phase 2 sink behaviour is preserved — this
document specifies the ENGINE-plugin + supervisor + config layer and references
the per-chunk-rate → sink-resample contract, but does not respec sink internals.

---

## 0. Two-layer socket model (read this first)

v2 has **two entirely separate socket planes**. They never mix; nothing on Layer
2 is reachable by an SSIP client, and nothing on Layer 1 is reachable by a plugin.

```
                         Layer 1: SSIP (FROZEN — Orca / spd-say see no change)
   ┌────────┐  unix / tcp / tcp+tls / unix+tls   ┌──────────────────────────────┐
   │  Orca  │───────────────────────────────────▶│            voicegod           │
   │ spd-say│   newline / binary-framed SSIP      │  transports → dispatcher →    │
   └────────┘   (TRANSPORTS.md, BINARY_SSIP.md)   │  supervisor → sink            │
                                                  └──────┬────────────────────────┘
                                                         │ Layer 2: gRPC over go-plugin
                                                         │  (private, per-plugin local socket;
                                                         │   address chosen by go-plugin handshake;
                                                         │   NOT an SSIP endpoint, NOT operator-facing)
                          ┌──────────────────┬───────────┼───────────┬──────────────────┐
                          ▼                  ▼           ▼           ▼                  ▼
                  voicego-engine-     voicego-engine-  -piper     -espeak       voicego-engine-stub
                  espeak-ng            rhvoice                                   (test harness)
```

| | **Layer 1** | **Layer 2** |
|---|---|---|
| Peers | SSIP clients ↔ `voicegod` | `voicegod` ↔ engine plugins |
| Protocol | SSIP (text + optional binary framing) | gRPC over HTTP/2 (`EngineService`) |
| Transport | UNIX / TCP, optional mTLS (Phase 3) | local socket negotiated by go-plugin handshake |
| Authority | the operator's clients | `voicegod` is the gRPC **client**; the plugin is the gRPC **server** |
| Frozen? | YES (Phase 3 wire) | NEW in v2 (this document defines it) |
| Address | `voicegod.toml [transports.*]` / `[server].socket` | not operator-configurable; chosen per-spawn by go-plugin |

A gRPC failure on Layer 2 (dead plugin, RPC error) is translated into a Layer-1
SSIP reply by the dispatcher — it never leaks as a gRPC artifact and never hangs
the client (§1.6, §6).

---

## 1. The engine gRPC contract (`EngineService`)

### 1.1 Scope and direction

`voicegod` is the gRPC **client**; each engine plugin is the gRPC **server**.
go-plugin owns the listener/dialer, the local socket, and the handshake (§4);
this section defines only the **service surface and message semantics**.

The contract is the gRPC realisation of the FROZEN in-process `engine.Engine`
interface (`internal/engine/engine.go`). Each in-process method maps to one RPC;
the semantics (streaming `Synthesize`, INDEX MARK, `Validate`, catalogs,
`Capabilities`) are preserved across the process boundary. Parameter mapping
(SSIP wire scale → engine-native units) moves **into the plugin** (§1.7) — it is
not a host concern and not an RPC.

| In-process method (`engine.Engine`) | gRPC RPC |
|---|---|
| `Name()` / `Capabilities()` | `GetInfo` (static, cached) |
| `Languages(ctx)` | `ListLanguages` |
| `Voices(ctx, lang)` | `ListVoices` |
| `Normalize(req)` | **plugin-internal** — see §1.7 (NOT an RPC; not host-side) |
| `Synthesize(ctx, req) → <-chan AudioChunk` | `Synthesize` server-stream |
| (new) explicit validate | `Validate` |
| (new) explicit per-utterance cancel | `Cancel` |
| `Close()` | `Shutdown` |

### 1.2 Service definition (illustrative)

```proto
syntax = "proto3";
package voicego.engine.v1;        // package version tracks the MAJOR proto version
option go_package = "voicego/pkg/api/engine/v1;enginev1";

service EngineService {
  // --- control plane (unary) ---
  rpc GetInfo       (Empty)          returns (EngineInfo);
  rpc ListLanguages (Empty)          returns (LanguageList);
  rpc ListVoices    (ListVoicesRequest) returns (VoiceList);
  rpc Validate      (ValidateRequest) returns (ValidationResult);

  // --- data plane (server-streaming PCM + events) ---
  rpc Synthesize    (SynthRequest)   returns (stream AudioChunk);

  // --- lifecycle ---
  rpc Cancel        (CancelRequest)  returns (CancelResult);
  rpc Shutdown      (Empty)          returns (Empty);
}

message Empty {}
```

`GetInfo`, `ListLanguages`, `ListVoices`, `Validate` are static post-handshake
(the catalog never changes for a running plugin process — §7.6) and are called
ONCE at boot, then cached. `Synthesize` is the only hot-path RPC. `Cancel` and
`Shutdown` are lifecycle control.

### 1.3 `EngineInfo` — handshake + capability + identity

```proto
message EngineInfo {
  // identity
  string name             = 1;   // unique engine id, e.g. "espeak-ng"; MUST equal the
                                  // <name> in the binary "voicego-engine-<name>" (§4.1)
  string plugin_version    = 2;  // semver of the plugin BINARY (build/release version)
  string library_version   = 3;  // version of the wrapped TTS lib, e.g. "espeak-ng 1.52"

  // protocol negotiation (see §4.4)
  uint32 protocol_version  = 4;  // MAJOR of the engine.proto contract this plugin speaks
  uint32 protocol_minor    = 5;  // MINOR (additive features) the plugin supports
  string sdk_version       = 6;  // pkg/sdk/engine version the plugin was built against (§4.5)

  Capabilities caps        = 7;

  // default PCM the engine emits when a voice does not override it (§2.1, §7.x).
  // Per-voice rates (piper) override via Voice.sample_rate; per-chunk rate is
  // still authoritative on the wire (§2).
  PCMFormat default_format = 8;

  // ProtocolMinor 1 additive plugin defaults (optional; empty = unset).
  string default_voice    = 9;
  string default_language = 10;

  // ProtocolMinor 3 additive default (optional; empty = unspecified/engine
  // default): canonical "none"|"some"|"most"|"all". Host ignores this field
  // from plugins reporting ProtocolMinor < 3.
  string default_punctuation = 11;
}

message Capabilities {
  bool supports_cancel        = 1; // honours Cancel(utterance_id) mid-stream; false = host never calls Cancel RPC (v2.4)
  bool supports_index_marks   = 2; // emits IndexMark events (espeak-ng: true)
  bool supports_ssml          = 3; // accepts SynthRequest.ssml = true
  bool supports_progress      = 4; // emits Progress events
  bool reentrant_synthesis    = 5; // safe to run >1 Synthesize stream concurrently
  SharingMode sharing_mode    = 6; // SHARED | PER_CLIENT (mirrors engine.SharingMode)
  // ProtocolMinor 2 bits; normative host behavior since v2.4 for
  // supports_voice_type (minor >= 2) and supports_spelling:
  bool supports_punctuation   = 7;  // advisory: applies SynthRequest.punctuation (host never gates SET)
  bool supports_cap_let_recogn = 8; // advisory: applies SynthRequest.cap_let_recogn (host never gates SET)
  bool supports_pitch_range   = 9;  // advisory: applies SynthRequest.pitch_range (host never gates SET)
  bool supports_voice_type    = 10; // resolves SynthRequest.voice_type; host skips its voice substitution only when minor >= 2 and true
  bool supports_spelling      = 11; // false: host clears SynthRequest.spelling before Synthesize
}

enum SharingMode {
  SHARING_SHARED     = 0;  // one model, per-request inference context (SPEC §6.3 A)
  SHARING_PER_CLIENT = 1;  // engine cannot share; clone per concurrent client
}
```

There is **no** `ParamBounds`/param-scale message in `EngineInfo`: parameter
clamping and the wire→native mapping are entirely plugin-internal (§1.7), so the
host never needs per-engine bounds. `EngineInfo` carries identity, protocol
versions, capabilities, the default PCM format, (minor ≥ 1) optional
`default_voice`/`default_language` and (minor ≥ 3) optional
`default_punctuation`. **v2.4 update:** capability bits are normative host
behavior (`PLUGIN_CONTRACT.md` §1.2 rule 7; `docs/ENGINE_CONTRACT.md` §8b):
unknown bits and missing capability metadata (all false, one WARN per engine)
take the conservative path; `supports_cancel=false` means the host never calls
the `Cancel` RPC; `supports_ssml=false` makes the host strip markup via
`pkg/api/ssml.Strip` and set `SynthRequest.ssml=false`; `supports_spelling=false`
clears `SynthRequest.spelling`; `supports_index_marks=false`/
`supports_progress=false` drop marks/progress; `reentrant_synthesis=true` is
deferred (host still serialises via its engine gate, INFO once); lazy unknown
`supports_voice_type` is false until the catalog is cached; and
`supports_punctuation`/`supports_cap_let_recogn`/`supports_pitch_range` remain
advisory per-request hints (the host never gates `SET` on them).

`default_punctuation` (field 11, minor ≥ 3, canonical `none|some|most|all`
or empty) is projected into the cached catalog only for plugins reporting
`ProtocolMinor >= 3` with a canonical token; SSIP `GET PUNCTUATION` returns an
explicit `SET PUNCTUATION` value (including explicit `none`) when set, else
that projected default, else `none`. `SPEAK` forwards `Punctuation=""` until an
explicit SET so the plugin's own TOML default applies, and `GET` never sets the
session's explicit punctuation flag. `voicegod` never parses plugin TOML.

`reentrant_synthesis = false` (e.g. vanilla espeak's process-global state) means
the **host** must serialise `Synthesize` calls to that plugin (§3, §5). The
plugin SDK MAY also self-serialise defensively, but the host contract is: with
`reentrant_synthesis = false` the host issues at most one in-flight `Synthesize`
stream per plugin process.

### 1.4 PCM format enum

```proto
enum PCMFormat {
  PCM_S16LE = 0;   // signed 16-bit LE — espeak, espeak-ng, rhvoice
  PCM_F32LE = 1;   // IEEE-754 32-bit LE — piper native (onnx float output)
}
```

Mirrors `engine.SampleFormat` (S16LE, F32LE) exactly — the two formats the
existing engines need. Adding a format is a MINOR proto bump (additive enum
value) per §4.4; the host MUST reject (treat as a synth failure, §1.6) a chunk
whose `format` it does not understand rather than misinterpret bytes.

**v2.2 update (protocol 1.2, ADR-0007):** the contract is stricter than the
original enum note. Non-empty PCM chunks MUST use one of the two known formats
(`PCM_S16LE` or `PCM_F32LE`), `channels == 1` (mono only), `sample_rate > 0`,
and a frame-aligned length (2 bytes/frame for S16LE, 4 for F32LE); the
`(sample_rate, channels, format)` triple MUST stay constant for one
`Synthesize` call, and unknown enum values are never coerced. The SDK validates
before the wire and the host validates before the sink; violations map to the
post-admission failure in §1.6 (`703 CANCELED` on text, id-carrying `502` on
binary framing). Event-only chunks may carry zero-valued format fields. Sink
adapters accept both formats on input and normalise F32LE to S16LE internally
using little-endian float32, NaN/±Inf → 0, clamp to `[-1, 1]`, round-to-nearest
S16 (`-1 → -32768`, `+1 → +32767`, no dithering); unknown encodings/channels/
rates return `ErrFormatMismatch`, and sink `achieved` reporting remains S16LE.
See [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) §4.

### 1.5 `SynthRequest` and `AudioChunk`

```proto
message SynthRequest {
  string text          = 1;  // already de-SSML'd / escape-normalised IF ssml=false;
                             // raw SSML IF ssml=true (engine parses)
  string voice         = 2;  // engine-local voice id (post host-side resolution)
  string language      = 3;  // BCP-47; may be "" if voice fully implies it
  int32  rate          = 4;  // SSIP WIRE scale -100..100 (verbatim); plugin maps to native (§1.7)
  int32  pitch         = 5;  // SSIP WIRE scale -100..100 (verbatim); plugin maps to native (§1.7)
  int32  volume        = 6;  // SSIP WIRE scale -100..100 (verbatim); plugin maps to native (§1.7)
  bool   ssml          = 7;  // text is SSML (SET SSML_MODE on)
  string utterance_id  = 8;  // host-assigned; backs Cancel (§2.3). Attempt-unique u-<client>-<msg>-<attempt>.
  string punctuation   = 9;  // "none"|"some"|"most"|"all" (SSIP PUNCTUATION); "" = plugin default
  bool   spelling      = 10; // SSIP SPELLING mode
  int32  pitch_range   = 11; // SSIP wire -100..100, 0 = native default range
  string cap_let_recogn = 12; // "" = plugin default; none|spell|icon
  string voice_type    = 13; // "" = unset; male1..male3/female1..female3/child_male/child_female
  UtteranceKind kind   = 14; // SSIP verb that produced this request; default TEXT
}

enum UtteranceKind {
  UTTERANCE_KIND_TEXT = 0;
  UTTERANCE_KIND_CHAR = 1;
  UTTERANCE_KIND_KEY = 2;
  UTTERANCE_KIND_SOUND_ICON = 3;
}

message AudioChunk {
  // PCM frame (present on a data chunk; empty on a pure-event chunk)
  bytes     pcm          = 1;  // raw little-endian PCM in `format` at `sample_rate`
  uint32    sample_rate  = 2;  // Hz — AUTHORITATIVE per chunk (§2.1); sink resamples
  uint32    channels     = 3;  // 1 = mono (all current engines)
  PCMFormat format       = 4;
  uint64    timestamp_us  = 5; // engine PCM-time of this chunk's first sample, microseconds
                              // from synthesis start (for latency instrumentation, §10)

  // interleaved events — a chunk MAY carry PCM, OR an event, OR both
  // (an event chunk with empty pcm signals an event at the current stream position).
  oneof event {
    IndexMark mark     = 10;  // SSML <mark name=.../> reached
    Progress  progress = 11;  // optional coarse progress
  }
}

Fields 11–14 and `UtteranceKind` are additive ProtocolMinor 2 additions; the
effective minor is `min(host, plugin)` and the host withholds fields 11–14 and
restores the pre-minor-2 `CHAR`/`KEY` `"space"` token for older plugins (see
`docs/ENGINE_CONTRACT.md` §8b).

message IndexMark {
  string name      = 1;  // user-supplied mark id → SSIP 700 INDEX_MARK <name>
  uint32 pcm_offset = 2; // byte offset into THIS chunk's pcm where the mark fires;
                        // 0 with empty pcm = "fires at current stream position"
}
message Progress {
  uint32 percent   = 1;  // 0..100 coarse
}
```

**Field-level notes:**

- `rate/pitch/volume` are the **SSIP wire scale (−100..100)**, passed through
  verbatim. `voicegod` does NOT clamp, scale, or convert them — it knows nothing
  about a given engine's native ranges. The plugin maps them to its native library
  units internally (§1.7). They are `int32` because the SSIP wire values are
  integers; no rounding hop is introduced on the gRPC boundary.
- `sample_rate`/`channels`/`format` ride **every** chunk. This is the core v2
  change vs the in-process `engine.AudioChunk` (which carried no format — format
  was pinned at `sink.Open`). Per-chunk rate is what makes Variant C natural:
  rhvoice 24000, espeak-ng 22050, piper 16000/22050-per-voice all stream their
  native rate and the in-process sink resamples (§2.1). A well-behaved engine
  emits a constant rate for one utterance; the host treats a mid-utterance rate
  change as a synth failure (§1.6) rather than reconfiguring the sink mid-stream.
  **v2.2 update:** the same strict validation now covers channels (mono only),
  format (S16LE/F32LE only, constant per call), a positive rate, frame-aligned
  PCM length, and rejection of unknown enum values (`PLUGIN_CONTRACT.md` §4).
  The default engine's advertised `default_format` (S16LE or F32LE) is also used
  when opening the startup sink prewarm; non-mono or unknown formats skip
  prewarm.
- `Mark.pcm_offset` mirrors the in-process `engine.Mark.Offset` (byte offset into
  the chunk PCM). The host converts the byte offset + chunk `timestamp_us` into
  the SSIP `700 INDEX_MARK` emission ordering (§2.4).
- `pcm` ownership: unlike the in-process contract (where the engine could reuse
  the backing buffer after `Write` returned), gRPC owns serialization — each
  chunk's `pcm` is a fresh byte slice on the host side. Pooling is a host-side hot
  path concern (§ Allocation, in this doc's companion implementation brief), not a
  wire concern.

### 1.6 Error model — gRPC status → SSIP reply

Every gRPC failure maps to a defined SSIP reply. The invariant: **a dead,
unavailable, or erroring plugin produces a clean SSIP error, never a hang and
never a leaked gRPC artifact.** All host-side gRPC calls carry a context with a
deadline (§2.5) so an unresponsive plugin fails fast.

| Condition (Layer 2) | gRPC status | Host action | SSIP reply (Layer 1, FROZEN codes) |
|---|---|---|---|
| Synthesis internal failure (engine lib returned error) | `INTERNAL` | abort utterance, log | post-admission failure for the msg id: `703 CANCELED` event on text (cause in log), `502-<id>` / `502 ERR INTERNAL` on binary framing; END not sent |
| Bad request the engine rejects (unknown voice slipped past host validation) | `INVALID_ARGUMENT` | abort utterance, log | post-admission failure as above (`703 CANCELED` on text; `502 ERR INTERNAL` on binary; input was host-validated, so reaching here is a host bug) |
| Plugin process dead / connection lost | `UNAVAILABLE` (or go-plugin "exited") | mark crashed, trigger restart (§6) | post-admission failure as above (`703 CANCELED` on text; id-carrying `502 ERR INTERNAL` on binary); the utterance is lost + reported |
| Plugin marked DEAD (restart budget exhausted §6, recoverable quarantine/probe §6) — SPEAK routed to it | n/a (no call made) | refuse before calling (fast-fail during recovery; catalog retained) | post-admission failure for the msg id (`703 CANCELED` on text; id-carrying `503-<id>` / `503 ERR ENGINE_DEAD` on binary framing), immediately, no hang — additive v2 code, see below |
| `SPEAK` text data block is invalid UTF-8 (after `ReadData` and empty-body check) | n/a (no engine call; checked synchronously before message ID/`225`/enqueue) | reject synchronously; session stays open | canonical `501 ERR INVALID ENCODING`, legacy profile `412 ERR INVALID ENCODING` (same as `CHAR`/`KEY`/`SET LANGUAGE`) |
| RPC deadline exceeded (engine wedged, not crashed) | `DEADLINE_EXCEEDED` | cancel stream, treat as failed synth; health-check may demote plugin (§3) | post-admission failure as above (`703 CANCELED` on text; id-carrying `502 ERR INTERNAL` on binary) |
| Host-initiated `Cancel`/stream-context cancel | `CANCELLED` | normal stop; emit cancel event | `703 EVENT CANCELLED` (no error) |
| Strict PCM violation (unknown format, non-mono, zero rate, unaligned PCM, mid-utterance format/channel/rate change) | host validation failure (`dispatch.ErrInvalidPCM`, metric class `format_mismatch`; SDK rejects before the wire) | reject the chunk before touching the sink (no `701` if it is the first chunk), log | post-admission failure as above (`703 CANCELED` on text; id-carrying `502` on binary framing) |
| `Validate` fails at boot | `FAILED_PRECONDITION` / `OK` with `valid=false` | exclude engine per cascade policy (§7) | n/a at request time — affects catalog (§7) |

**v2.2 update:** the SDK maps `context.Canceled`/`context.DeadlineExceeded`
and preserves gRPC status codes across `Adapt`/`Serve`; errors are truncated to
at most 1024 bytes before crossing the wire, and panic recovery in `Adapt` and
the server interceptors returns `codes.Internal` while logging the stack at
ERROR. The host still maps every non-cancel synthesis failure to the delivery
above.

**Pre-admission enqueue failures** are separate: a dispatcher `Enqueue`
failure (`ERR QUEUE FULL`, `ERR SERVER SHUTTING DOWN`, `ERR INTERNAL`) is
refused before `225 OK MESSAGE QUEUED`, emits no 7xx event, and returns a
synchronous single-line `502 ERR QUEUE FULL` / `502 ERR SERVER SHUTTING DOWN`
/ `502 ERR INTERNAL` in both text and binary framing.

**Delivery after admission.** For the post-admission failures above, `225 OK
MESSAGE QUEUED` is already on the wire. Text sessions deliver the terminal
failure as a `703 CANCELED` event for the msg id (a bare unsolicited 5xx would
desynchronise stock libspeechd clients, which treat every non-7xx line as the
reply to their next command; see `docs/WIRE_DIVERGENCES.md`). Binary-framing
sessions preserve the id-carrying multi-line 5xx (`502-<id>` / `502 ERR
INTERNAL`, or `503-<id>` / `503 ERR ENGINE_DEAD`).

Rationale for `502 ERR INTERNAL` as the catch-all: the FROZEN `SSIP_VERBS.md`
SPEAK path already uses `502` (`CodeErrInternal`) for enqueue/internal failures,
and Orca/spd-say already handle it. The richer gRPC status is captured in
`voicegod` logs (slog) and metrics, not on the SSIP wire.

**Additive v2 code — `503 ERR ENGINE_DEAD`.** A SPEAK routed to an engine that
the supervisor has marked DEAD (restart budget exhausted, §6) gets a dedicated
error code rather than the generic `502` — delivered post-admission as above
(id-carrying `503-<id>` / `503 ERR ENGINE_DEAD` on binary framing, `703
CANCELED` on text). This is the **one** new SSIP wire code
v2 adds, mirroring how Phase 3 additively introduced the X- codes `280`/`281`
(and the `282`/`283`/`284` X-ENGINES/X-LANGUAGES/X-VOICES codes targeted in §7).
Code choice and rationale:

- **`503`** sits in the 5xx server-error band immediately after the existing
  `502 ERR INTERNAL`, where it reads naturally as "this module is permanently
  unavailable for this session" — distinct from the transient/internal `502`.
- It does **not** collide with anything: the 5xx band currently holds only `500`
  (NotImplemented) and `502` (Internal), so `503` is free; it is **not** in the
  7xx async-event band (`700`–`705`), **not** in the `240`–`250` LIST/OK band,
  and **not** in the `280`–`284` X- band.
- On binary framing, an additive error code in the 5xx server band is invisible
  to a stock libspeechd client's happy path (stock text clients receive `703
  CANCELED` instead, never an unsolicited 5xx), and a binary-framing client that
  does not special-case `503` treats it like any other `5xx` failure (it branches
  on the leading digit), so it does not break the FROZEN-wire contract — it
  refines a failure that Phase 3 already surfaced as `502`.

`CodeErrEngineDead = 503` is added to `internal/ssip/codes.go` during
implementation (sub-phase 4.8). On binary framing, all OTHER plugin-layer
failures (synth error, crash mid-stream, deadline, unknown voice) keep mapping
to `502` per the table above, and only the "SPEAK to an already-DEAD engine,
refused before any gRPC call" case earns `503`. On text sessions every
post-admission failure — whether it maps to `502` or `503` — is delivered as
`703 CANCELED` (see Delivery after admission above); the only synchronous `502`
a text session sees is a pre-admission enqueue failure.

**`503` vs `502` boundary + client guidance (clarification #1).** Since v2.4
`503 ENGINE_DEAD` is **terminal** — the engine stays dead until `voicegod`
restarts or an operator intervenes (§6) — while a recoverable `DEAD` (quarantine
or probe in progress) also fast-fails SPEAK with `503`, but may recover on a
later retry after the bounded cooldown probe succeeds. `502 ERR INTERNAL` is
**transient** — a one-off synth/internal failure (or an in-flight loss during a
not-yet-exhausted restart); a retry may succeed. In all cases a restart does not
replay lost utterances.
Client guidance: on `503`, switch to a different engine; on `502`, retry the
same engine or fall back to another. Note that on text sessions these
post-admission codes are delivered as `703 CANCELED`; only the pre-admission
enqueue failures (including `502 ERR QUEUE FULL`) arrive as a synchronous
`502` on the SPEAK in both text and binary framing.

`SET OUTPUT_MODULE <engine>` for an engine that is **dead** or **was never
loaded** is handled exactly as Phase 3 does today (`216 OK OUTPUT MODULE SET` is
accepted at SET time per the FROZEN SET sub-table — the value is stored on the
session; the failure surfaces at SPEAK time). This preserves the FROZEN SET
semantics; v2 does NOT add a new SET-time rejection that a client could not see in
Phase 3. On binary framing the SPEAK-time failure distinguishes the cause: a
SPEAK to a **DEAD** engine gets the dedicated `503 ERR ENGINE_DEAD` (the additive
v2 code, below); a SPEAK to an engine that simply failed to synthesize gets `502
ERR INTERNAL`. Both are post-admission failures: text sessions receive `703
CANCELED` per the table above, binary sessions the id-carrying 5xx.

### 1.7 Parameter mapping runs plugin-side (RESOLVED — D-V2-1)

In-process, `engine.Normalize(SynthRequest) SynthRequest` clamped OOB params and
converted wire ints → engine-native units inside the engine package. v2 keeps the
mapping **fully inside the plugin** — `voicegod` does not clamp, scale, convert,
or even know any engine's native ranges. This is the clean separation the v2
pivot exists to deliver:

- **`voicegod` = transport + routing + sink.** It is deliberately dumb about
  engine internals. It forwards the SSIP wire parameters verbatim and resamples
  whatever PCM rate the engine streams back (§2.1). It owns no per-engine
  parameter tables.
- **The plugin = full engine knowledge.** It owns params, voices, models, data
  paths, and the native library. Mapping the SSIP wire scale to its library's
  units (espeak's words-per-minute curve, piper's length-scale, rhvoice's pitch
  range) is just one more piece of engine knowledge that lives where the engine
  knowledge lives.

Therefore: `SynthRequest.rate/pitch/volume` carry the **SSIP wire scale
(−100..100)** exactly as received on Layer 1 (volume's SSIP range is also carried
verbatim). The plugin clamps and maps them to its native units internally,
inside its `Synthesize` implementation, with no host involvement. There is no
`ParamBounds`, no `ParamScale`, and no `host_maps` escape hatch on the wire — the
host has nothing to apply.

Consequences that ripple through this spec:

1. **No per-utterance `Normalize` RPC** and no host-side conversion table — the
   hot path is a verbatim forward, which also keeps the host's chunk-forwarding
   loop free of any per-engine math (latency budget, §10).
2. **`EngineInfo` does not advertise param bounds or scales** (§1.3). Engine
   metadata reported by `GetInfo`/`Capabilities` (identity, versions, capability
   bits, default PCM format) does NOT include param-domains-for-host-mapping,
   because the host never maps.
3. This restores the original SPEC §4.1 rule **"the module owns parameter
   conversion"** unchanged across the process boundary — the module simply lives
   in another process now.

---

## 2. Streaming + backpressure (`Synthesize`)

### 2.1 The stream

`Synthesize` is a gRPC **server-stream**: one `SynthRequest` in, a stream of
`AudioChunk` out, terminated by the engine closing the stream (normal EOF) or a
non-OK status (failure, §1.6). The host consumes the stream and feeds each
chunk's PCM to the in-process sink (`sink.Write`), which resamples from the
chunk's `sample_rate` to the device rate (FROZEN Phase 2 behaviour, Variant C).

```
voicegod (gRPC client)                         engine plugin (gRPC server)
   Synthesize(SynthRequest) ───────────────────▶  synth loop
        ◀──────────────── AudioChunk{pcm, rate}  (chunk 1, first-chunk latency clock stops)
        ◀──────────────── AudioChunk{mark}        (INDEX MARK event, interleaved)
        ◀──────────────── AudioChunk{pcm, rate}  (chunk 2)
        ◀──────────────── ... EOF                 (stream close = synthesis complete)
   host: sink.Drain → SSIP 702 END
```

### 2.2 Chunk sizing

- **Target chunk: 20–40 ms of audio** per `AudioChunk` (e.g. ~960 frames at
  22050 Hz S16LE ≈ 1.9 KB; ~1764 bytes at 22050 ≈ 40 ms). Small enough that the
  first chunk satisfies the ≤30 ms first-chunk budget (§10) and large enough that
  per-chunk gRPC framing overhead (~tens of bytes + a syscall) is amortised.
- The engine SDK (§4.5) provides the default chunker so plugin authors get the
  right sizing for free; an engine whose native callback delivers different sizes
  (espeak's `espeak_SetSynthCallback` hands back variable buffers) is re-chunked
  by the SDK before send.
- **First chunk is emitted as early as possible** — the engine MUST NOT buffer
  the whole utterance before the first send. This is the single most important
  rule for the latency budget. **v2.2 update:** the SDK's default chunker does
  not use a timer; it flushes the first PCM chunk immediately, and leading
  index marks do not delay it. Subsequent PCM is accumulated to ~20 ms; invalid
  PCM or a mid-utterance format change is returned as an error.
- A pure-event chunk (INDEX MARK / Progress with empty `pcm`) is sent immediately
  at the stream position it occurs, not deferred to the next PCM chunk.

### 2.3 Mid-stream Cancel — two mechanisms, both supported

There are two ways to stop an in-flight synth; the host uses both and they are
not redundant:

1. **Stream-context cancellation (always available).** The host holds the
   `Synthesize` call's `context.Context`; cancelling it (gRPC `CANCELLED`) tears
   the stream down. This works for **every** plugin regardless of
   `Capabilities.supports_cancel`, because it is a gRPC/HTTP-2 transport
   primitive, not an engine feature. It is the host's guaranteed stop.
2. **`Cancel(utterance_id)` RPC (cooperative, only when `supports_cancel=true`).**
   When the plugin advertises `Capabilities.supports_cancel=true`, the host
   sends a `Cancel` unary RPC naming the `utterance_id`, letting the engine
   raise its native cancel signal promptly (for classic espeak a per-utterance
   ringbuffer flag observed by the synth callback, not `espeak_Cancel`) and
   flush native buffers — faster and cleaner than waiting for the stream
   teardown to propagate. Since v2.4 the host **never calls the `Cancel` RPC** when
   `supports_cancel=false`; stream-context cancellation is then the sole stop.
   The SDK/runtime tracks cancellation with an attempt-unique utterance ID
   (`u-<client>-<msg>-<attempt>`), returns `accepted=false` for unknown,
   finished or already-cancelled IDs, and never disturbs a later utterance.
   The engine then closes the `Synthesize` stream with `CANCELLED`.
   **v2.4 update:** on every cancel-class exit the host stream context is
   cancelled (the guaranteed stop) and, when `supports_cancel=true`, the
   fire-and-forget `Cancel` RPC for that attempt's ID is dispatched alongside
   it (500 ms), so the stop never depends on the engine answering. Every
   plugin, regardless of the bit, must return promptly on stream-context
   cancellation.

```proto
message CancelRequest { string utterance_id = 1; }
message CancelResult  { bool accepted = 1; } // false if utterance_id unknown/already done
```

**Order of operations on SSIP STOP/CANCEL (Layer 1) → engine (Layer 2):**

```
SSIP STOP self  ─▶ dispatcher cancels the triple's in-flight ctx
                ─▶ if supports_cancel: send Cancel(utterance_id) (best-effort, 500 ms) concurrently
                ─▶ cancel the Synthesize stream context (the guaranteed stop)
                ─▶ drain/flush sink for that stream; emit SSIP 703 EVENT CANCELLED
```

**v2.2 update (ADR-0008):** `STOP` and `CANCEL` also clear any per-client pause
gate for the target client/scopes; `PAUSE`/`RESUME` semantics and their
interaction with dispatch and the sink are documented in `SSIP_VERBS.md` and
`docs/WIRE_DIVERGENCES.md`, and the `PauseController` sink contract in
`pkg/api/sink`.

`Cancel` is best-effort and deadline-bounded (a hung plugin must not delay the
guaranteed stream-context cancel). If `Cancel` errors or times out, the
stream-context cancel still fires — the stop is never blocked on the engine.

### 2.4 INDEX MARK / Progress interleaving and ordering

INDEX MARK and Progress events ride the **same** `Synthesize` stream as PCM (the
`oneof event` on `AudioChunk`), preserving **causal order**: a mark that the
engine reaches after producing N samples arrives in the stream after the chunk(s)
carrying those N samples. The host emits SSIP events in stream order:

- first PCM of an utterance → `701 EVENT BEGIN` (host-synthesised on first chunk);
- each `IndexMark` chunk → `700 INDEX_MARK <name>` emitted to the client, ordered
  by stream position (and, for a mark co-located in a PCM chunk, after that
  chunk's PCM is handed to the sink); **v2.4:** dropped (no `700`, WARN once if
  emitted) when the plugin advertises `supports_index_marks=false`;
- each `Progress` → host metric / optional event (no FROZEN SSIP progress code is
  newly introduced); **v2.4:** dropped (WARN once if emitted) when the plugin
  advertises `supports_progress=false`;
- stream EOF after `sink.Drain` → `702 EVENT END`.

This matches the in-process `engine.AudioChunk.Mark` semantics (mark byte-offset
within a chunk) but now over the stream. The host does NOT reorder; it trusts
engine stream order, which is the engine's synthesis order.

### 2.5 Backpressure + flow control

- **gRPC/HTTP-2 flow control is the backpressure mechanism.** The host reads the
  `Synthesize` stream and writes each chunk to the in-process sink, which blocks
  on a full backend buffer (FROZEN Phase 2 `sink.Write` blocks on
  libasound/libjack). When the host stops reading the gRPC stream (because the
  sink is back-pressuring), HTTP/2 flow control stops the engine from sending,
  which back-pressures the engine's synth loop. This chains sink → host → plugin
  with no unbounded buffer in between. No application-level credit scheme is
  added; HTTP/2 windows do the job.
- **Window sizing:** the default gRPC initial window (64 KiB) holds ~tens of 20–40
  ms chunks — ample headroom so the engine is never starved while the host is
  momentarily busy, without letting the engine race far ahead of playback. Tuned
  during 4.13 if latency measurement (§10) shows starvation or runaway.
- **Per-call deadline:** every `Synthesize` call carries a context deadline sized
  to "max plausible utterance + slack" (configurable; default generous, e.g.
  300 s). The deadline guards against a wedged engine (`DEADLINE_EXCEEDED`,
  §1.6); it is NOT the cancellation path for normal STOP (that is §2.3).
- **First-chunk latency expectation:** synth-start → first `AudioChunk` received
  by the host. Budget: the gRPC hop adds ≈ hundreds of µs (local socket, no TLS
  on Layer 2) on top of the engine's own synth-start; the SPEC §13 ≤30 ms p99
  first-chunk target has ample margin. Verified per §10.

---

## 3. Subprocess lifecycle state machine

Each plugin process is supervised by a per-plugin state machine in the
`voicegod` supervisor. go-plugin owns spawn/handshake/connection-loss detection;
the supervisor owns the policy on top.

**Eager vs lazy load (D-V2-NEW / R4).** Each engine's `load` key (§5.1) decides
WHEN it first enters the spawn path:

- **`load = "eager"` (default):** the engine is spawned at `voicegod` boot;
  handshake + cascade validation + catalog scan all happen at startup. Memory is
  taken upfront; the first SPEAK is instant. Recommended for the primary engines
  (espeak-ng, rhvoice).
- **`load = "lazy"`:** the engine is only **registered** at boot (discovered +
  enabled, but NOT spawned). It sits in a `REGISTERED` state until the first
  `SET OUTPUT_MODULE <engine>` or SPEAK that targets it; that first use triggers
  the normal `DISCOVERED → HANDSHAKING → READY` path, paying a cold-start latency
  (1–3 s for piper's onnx session) on that first use. Memory is saved if the
  engine is never used. Recommended for heavy (piper) or rarely-used (classic
  `espeak`) engines.

A `REGISTERED` engine has run NO handshake and NO cascade `Validate` at boot —
its catalog is unknown until first spawn. How it appears in X-/LIST and how its
validation is timed are specified in §3.1 and §7.7.

```
            boot: enabled + discovered (§4)
                         │
            load=lazy    │    load=eager
         ┌───────────────┴────────────────┐
         ▼                                 ▼
   ┌────────────┐  first SET/SPEAK   ┌────────────┐  launch   ┌──────────────┐  handshake ok   ┌────────┐
   │ REGISTERED │───────────────────▶│ DISCOVERED │──────────▶│ HANDSHAKING  │────────────────▶│ READY  │
   └────────────┘  (lazy spawn)      └────────────┘           └──────┬───────┘                 └───┬────┘
        ▲ (restart of a                  ▲ (restart)                 │ handshake fail /             │ Synthesize
        │  lazy engine returns            │                          │ version mismatch (§4.4)      │ in flight
        │  here only if never-spawned;   │                           ▼                              ▼
        │  once spawned it restarts via  │                     ┌──────────┐                     ┌────────┐
        │  RESTARTING like any other)    │                     │ EXCLUDED │ (boot/first-spawn)  │  BUSY  │
   ┌────┴───────┐                        │                     └──────────┘                     └───┬────┘
   │ RESTARTING │                        │                       (not restarted; absent             │ stream done /
   └─────┬──────┘                        │                        from live routing set)            │ idle
         │ backoff elapsed,              │                                                           ▼
         │ attempts < 5  spawn ──────────┴────────────────────────────────────────────────▶ (back to READY)
         │
   ┌─────┴──────┐  connection lost / panic / exit (any spawned state)   ┌──────────┐
   │  CRASHED   │◀───────────────────────────────────────────────────── │  any     │
   └─────┬──────┘                                                        └──────────┘
         │ attempts < 5 → schedule restart (backoff) ──▶ RESTARTING
         │ attempts == 5 → mark dead
         ▼
   ┌──────────┐
   │   DEAD   │  (critical log; SPEAK → 503 binary / 703 text fast-fail; recoverable quarantine/probe in v2.4; other engines keep serving)
   └──────────┘
```

| State | Meaning | Entry trigger | Exit transitions |
|---|---|---|---|
| REGISTERED | lazy engine: binary discovered + enabled, NOT spawned, catalog unknown | boot scan with `load="lazy"` (§5.1) | → DISCOVERED (first SET/SPEAK targeting it) |
| DISCOVERED | binary found, about to launch | boot scan with `load="eager"`; OR lazy first-use | → HANDSHAKING (launch) |
| HANDSHAKING | go-plugin magic-cookie + protocol exchange in progress | launch | → READY (ok); → EXCLUDED (handshake fail); → CRASHED (process died) |
| READY | handshake done, catalog cached, idle | handshake ok | → BUSY (Synthesize); → CRASHED (lost); → (Shutdown) DEAD-clean on graceful exit |
| BUSY | ≥1 in-flight `Synthesize` (or, for `reentrant=false`, exactly 1) | Synthesize start | → READY (done); → CRASHED (lost mid-stream) |
| CRASHED | connection lost / process exit / panic | go-plugin reports exit | → RESTARTING (attempts<5); → DEAD (attempts==5) |
| RESTARTING | waiting out backoff, then relaunch | crash with budget left | → HANDSHAKING (relaunch) |
| DEAD | restart budget exhausted; v2.4: recoverable (quarantine → bounded cooldown probes → READY) until the recovery attempt budget is exhausted, or immediately terminal when `recovery_cooldown = "0s"` | 5th failed restart | → READY (successful probe); → terminal DEAD (recovery budget exhausted; until operator restart / voicegod restart) |
| EXCLUDED | validation/handshake rejected it | boot (eager) OR first-spawn (lazy), §4.4/§7 | terminal for this process life |

Note: EXCLUDED is no longer boot-only — a **lazy** engine can be excluded at its
**first-spawn** validation (it never validated at boot). A lazy engine that fails
its first-use handshake/cascade is EXCLUDED then; the SET/SPEAK that triggered it
fails per §1.6 (and §7.7 specifies the catalog effect).

**Init handshake sequence (DISCOVERED → READY):**

1. Supervisor launches `voicego-engine-<name>` via go-plugin with the voicego
   **magic cookie** + **`VOICEGO_PLUGIN_CONFIG`** (§4.2, §4.6) in env. A
   non-plugin or wrong-cookie binary fails here → CRASHED/EXCLUDED, never a
   partial connection. The plugin reads + parses its own config and initialises
   its TTS lib BEFORE completing the handshake (§4.6); an init failure surfaces as
   a failed handshake here.
2. go-plugin negotiates the protocol version + chooses the local socket; the
   plugin prints its handshake line; the host dials gRPC.
3. Host calls `GetInfo` → receives `EngineInfo` (incl. `protocol_version`,
   `protocol_minor`, `name`, capabilities, default format — NOT param bounds,
   §1.3/§1.7). Host runs version negotiation (§4.4). Name mismatch (binary
   `<name>` ≠ `EngineInfo.name`) → EXCLUDED + warn.
4. Host calls `ListLanguages`, `ListVoices`, and `Validate` (cascade, §7) and
   caches the catalog. Cascade failure → EXCLUDED or fatal per policy (§7).
5. → READY.

### 3.1 Lazy first-use spawn (REGISTERED → READY on demand)

A `load="lazy"` engine is registered at boot but not spawned. Its spawn is driven
by the first Layer-1 event that targets it:

- **First `SET OUTPUT_MODULE <engine>`** (FROZEN, returns `216 OK` at SET time)
  triggers a **background** spawn so the cold start overlaps with the gap before
  the client's first SPEAK. The SET still returns `216` immediately per FROZEN
  semantics (it never blocks on the spawn); the spawn proceeds asynchronously.
- **First SPEAK** to a lazy, not-yet-spawned engine triggers the spawn
  synchronously on the dispatch path: the dispatcher waits (bounded by the
  `Synthesize` deadline, §2.5) for the engine to reach READY, then issues
  `Synthesize`. The cold-start latency (1–3 s for piper) lands on this first
  utterance only; subsequent SPEAKs are warm. (This deliberately busts the
  ≤30 ms first-chunk budget for the *first* lazy utterance — that is the
  documented cost of `load="lazy"`, §10.)

The spawn itself is the **identical** `DISCOVERED → HANDSHAKING → READY` sequence
above (same handshake, same env-var config delivery §4.6, same cascade
`Validate`). The only difference is timing: a lazy engine validates at first
spawn, not at boot.

**Failure on first lazy spawn:** if a lazy engine fails handshake/Validate at
first use, it goes to EXCLUDED; the server is already up serving other engines.
Under `validate = "warn"` (the default) this is logged as a warning; under
`validate = "strict"` (wired in v2.2) the failure is logged at ERROR, the
engine is excluded, and the daemon stays up — only an **eager** boot failure or
a missing binary under strict is fatal at boot (§5.1, §7.1). The triggering
SPEAK fails as a post-admission failure per §1.6 (`703 CANCELED` on text,
id-carrying `502 ERR INTERNAL` on binary framing); a triggering `SET` already
returned `216`, so the failure surfaces on the subsequent SPEAK. The
zero-engines-fatal rule (§5.3, D-V2-3) is a **boot** rule; it does not
retroactively kill a running server if a lazy engine later fails.

**Concurrent first SPEAKs** to the same not-yet-spawned lazy engine coalesce onto
a single spawn (the supervisor spawns once; all waiters attach to the resulting
READY plugin) — no thundering herd of duplicate processes.

**Graceful-shutdown ordering (READY/BUSY → exit):** on `voicegod` shutdown the
supervisor, per plugin, in order (a `REGISTERED`, never-spawned lazy engine has
no process and is skipped — nothing to drain or kill):

1. **Stop routing** new SPEAK to the plugin (dispatcher stops dispatching).
2. **Drain in-flight synth** — let current `Synthesize` streams finish, bounded
   by a drain deadline (configurable, default ~5 s). On deadline, cancel the
   streams (§2.3).
3. **`Shutdown` RPC** — call `EngineService.Shutdown` so the plugin releases its
   TTS lib (`espeak_Terminate`, free onnx session) and returns.
4. **Process exit** — go-plugin's `Kill()` closes the connection and waits for
   the process to exit.
5. **Timeout-kill** — if the process has not exited within a hard deadline
   (configurable, default ~3 s after step 4), SIGKILL. A wedged engine never
   blocks `voicegod` shutdown.

Order across plugins is parallel (each plugin drains/shuts independently); the
host shutdown completes when all reach exit-or-killed. The in-process sink is
closed AFTER all engine streams have stopped (the sink is downstream of the
engines).

**Implemented supervision details (ADR-0003, ADR-0004):** plugin children are
started on a pinned launcher thread with `Pdeathsig=SIGKILL`, `Setpgid` and a
2 s `WaitDelay`; teardown bounds drain (`DrainTimeout`, 5 s), `Shutdown` RPC
(3 s) and kill (`KillTimeout`, 3 s), escalating to a group SIGKILL when needed.
The overall daemon shutdown uses `-shutdown-grace` (default 5 s) with per-phase
budgets (session drain 20%, dispatcher 40% reserving 35% engine + sink
reserve, engine shutdown, sink close, auxiliary), not the older fixed ~5 s +
~3 s deadlines above. Restart backoff is 1/2/4/8/16 s (max 5, then `DEAD`);
the attempt budget resets only after the engine stays READY for
`StableResetAfter` (default 60 s). Crash causes are classified as
`exit`/`health`/`wedge`/`spawn`; health checks are context-bounded (default
1 s jittered 1–2 s interval, 2 s ping timeout; ADR-0022 adds error
classification, self-starvation discrimination (250 ms threshold), 3-failure +
8 s hysteresis and timeout-class quarantine). See ADR-0003/ADR-0014/ADR-0022
for the exact contract.

---

## 4. Plugin discovery + handshake + version negotiation

### 4.1 Discovery

- **Naming:** `voicego-engine-<name>` (FROZEN by ARCHITECTURE_V2.md). Core
  release engine: `voicego-engine-espeak-ng`; optional out-of-core plugins:
  `voicego-engine-espeak`, `voicego-engine-rhvoice` and
  `voicego-engine-piper` (plus out-of-tree engines such as `newfon`). Plus
  the test plugin `voicego-engine-stub` (§9, §11).
- **Search path (in order; D-V2-2 RESOLVED — override PREPENDS):**
  1. `voicegod.toml [engines].plugin_dir` if set (searched FIRST).
  2. Per-user `$XDG_DATA_HOME/voicego/plugins` (fallback
     `$HOME/.local/share/voicego/plugins`; skipped if no usable `HOME`).
  3. `/usr/local/libexec/voicego/` (locally-built fallback).
  4. `/usr/libexec/voicego/` (FHS, packaged installs).
  When `plugin_dir` is set it is **prepended** to the default order, not a
  replacement: a binary in `plugin_dir` shadows a same-named binary in a later
  dir (first match by `<name>` wins), so an operator can override one engine from
  a build tree while packaged engines still resolve from FHS.
  **v2.2 update:** the resolved binary and its parent directory must be regular
  files/dirs with no group/world write bits (`mode & 0o022 == 0`); symlinks are
  resolved before the check. The name pattern is `[A-Za-z0-9][A-Za-z0-9._-]*`.
  Same-directory duplicate `<name>` is fatal (`ErrDuplicateInDir`); cross-dir
  shadowing logs a WARN. Unconfigured binaries are never executed. See
  [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) §2.
- The supervisor scans the resolved dirs for executable files matching
  `voicego-engine-*`, extracts `<name>` from the suffix, and applies the
  per-engine `enabled` filter (§5.1 — the `[[engines.engine]]` entry's
  `enabled`). A binary present but not enabled (or with no matching
  `[[engines.engine]]` entry) is skipped (logged at debug).
- Discovery is **boot-time only** (no runtime hot-add; SPEC §11 OPEN-5 deferred
  hot-reload to "v2" meaning a later increment — config change ⇒ restart
  `voicegod`). A binary appearing in the dir after boot is not picked up until
  restart.

### 4.2 Handshake (go-plugin magic cookie)

go-plugin's standard handshake guards against exec'ing an incompatible or
unrelated binary:

- A fixed **magic cookie** key+value (a `voicego`-specific constant, e.g. key
  `VOICEGO_ENGINE_PLUGIN`, an opaque value) is set by the host in the plugin's
  env and checked by the plugin's `go-plugin` handshake config. A binary that is
  not a voicego engine (wrong/absent cookie) refuses to serve → the host sees a
  failed handshake, not a half-open connection.
- The go-plugin **`ProtocolVersion`** field is set to the engine contract MAJOR
  version (§4.4). go-plugin refuses to connect host↔plugin across mismatched
  `ProtocolVersion`, giving a first-line breaking-change guard before any RPC.
- gRPC mode is selected (not net/rpc) so the streaming `Synthesize` is available.
- Alongside the magic cookie, the host sets **`VOICEGO_PLUGIN_CONFIG`** in the
  spawned plugin's env when the `config` path from the matching
  `[[engines.engine]]` entry is non-empty (§5.1); when no config is configured
  the variable is omitted and the SDK returns `ErrNoConfig` from
  `ConfigPath`/`ConfigBytes`. The plugin reads + parses its own config from this
  path BEFORE completing the handshake (§4.6). The child env is sanitized
  (systemd activation/notify variables, `LISTEN_*`, all `VOICEGO_ENGINE_*`
  including `VOICEGO_ENGINE_STANDALONE`, `VOICEGO_DAEMONIZED`, and all
  `PLUGIN_*` variables stripped, then the cookie and optional config path
  re-added; HOME/PATH/TMPDIR/locale/XDG/audio variables are preserved).
  go-plugin runs with `SkipHostEnv=true`, a 30 s handshake timeout, and the
  runtime socket dir is created `0700`. Handshake identity requires go-plugin
  `ProtocolVersion=1`, `AllowedProtocols=[ProtocolGRPC]`, dispense key
  `"engine"`, cookie key `VOICEGO_ENGINE_PLUGIN`, value
  `voicego-engine-v1-9f3c7a21`.

### 4.3 Two-layer addressing (no confusion with SSIP)

go-plugin chooses the Layer-2 socket (a private local socket / loopback port it
brokers via the handshake line on the plugin's stdout). This address is **not**
configurable and **not** an SSIP endpoint — it is never advertised on Layer 1,
never appears in `voicegod.toml [transports]`, and is torn down with the plugin
process. The operator configures only Layer-1 transports (`TRANSPORTS.md`,
unchanged).

### 4.4 Protocol versioning (semver)

Two version axes, both negotiated at handshake:

1. **Transport-level `ProtocolVersion`** (a single integer go-plugin understands)
   = the engine contract **MAJOR**. go-plugin refuses a mismatched major before
   any RPC. Bump this on a **breaking** change to `EngineService` (removed/renamed
   RPC, changed field meaning, removed field).
2. **Application-level `protocol_version` / `protocol_minor`** in `EngineInfo`:
   - `protocol_version` (MAJOR) — MUST equal the host's expected major (redundant
     with #1 but explicit and loggable; a mismatch that slipped past go-plugin →
     EXCLUDED + critical log).
   - `protocol_minor` (MINOR) — additive features (new optional field, new enum
     value, new capability bit). Host and plugin each advertise their minor; the
     **effective minor = min(host, plugin)**. The host uses only features at or
     below the effective minor. A newer plugin talking to an older host is fine
     (host ignores fields it does not know — proto3 default); an older plugin
     talking to a newer host is fine (host detects absent capabilities via
     `Capabilities`/`protocol_minor` and degrades).
   - **v2.4 update:** the frozen current contract is MAJOR 1, MINOR 3; the SDK
     reports `sdk_version = "1.3.0"`. `Adapt` stamps
     `protocol_version`/`protocol_minor`/`sdk_version` only when left zero. Raw
     plugins advertising `protocol_version=0`/`protocol_minor=0` are treated as
     protocol 1.0/minor 0. Within MAJOR 1 changes are additive-only; a future
     breaking MAJOR would use a new proto package (`voicego.engine.v2`) and new
     cookie/protocol major values. `EngineInfo.Name` must match the binary name
     suffix. See [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) §1.

**Mismatch behaviour (the policy):**

| Mismatch | Behaviour |
|---|---|
| MAJOR differs | **fail-loud per plugin**: EXCLUDED at boot, critical log naming expected vs got. Other engines load. Never silently exec. |
| MINOR: plugin newer than host | **graceful**: host uses min(minor); ignores unknown fields. Plugin SHOULD gate newer-minor features behind effective-minor. |
| MINOR: plugin older than host | **graceful-degraded**: host disables features above plugin's minor; logs at info which features are unavailable for that engine. |
| Capability bit absent or false (e.g. `supports_cancel=false`, `supports_ssml=false`) | **normative host degradation since v2.4** (ADR-0014 §2.2; `PLUGIN_CONTRACT.md` §1.2 rule 7): unknown bits and missing capability metadata (all false, WARN once) are treated conservatively; `Cancel` RPC is never called when `supports_cancel=false` (stream-context cancel always used, §2.3); `supports_ssml=false` strips markup host-side (`pkg/api/ssml.Strip`) and sets `ssml=false`; `supports_spelling=false` clears `SynthRequest.spelling`; unadvertised index marks/progress are dropped; `reentrant_synthesis=true` is still serialised (INFO once); lazy unknown `supports_voice_type` is false until the catalog is cached; `supports_punctuation`/`cap_let_recogn`/`pitch_range` remain advisory per-request hints. No failure. |

A MAJOR mismatch is per-plugin fail-loud, NOT process-fatal — a screen reader
must not be bricked because one engine binary is stale. This matches the crash
policy's graceful-degradation principle (§6).

### 4.5 SDK versioning for third-party authors

`pkg/sdk/engine/` (the engine SDK, ships in v2) carries its own semver tracking
the contract it targets. `EngineInfo.sdk_version` records which SDK a plugin was
built with (diagnostics only — negotiation uses `protocol_version`/`_minor`, not
the SDK string). The SDK provides: the gRPC server scaffolding, the go-plugin
handshake config (magic cookie + ProtocolVersion baked in), the default chunker
(§2.2), the index-mark plumbing, and the `Synthesize` streaming helper, so a
third-party author implements only the synth callback. v2 ships Go-only plugins,
but the contract is language-agnostic (any gRPC implementation can speak it);
that is an explicit non-goal to *exercise* in v2 but the contract does not
preclude it.

**v2.4 update:** SDK `Version = "1.3.0"` (v2.2 shipped `"1.2.0"`). Only the
public boundary packages (`pkg/api/engine/v1`, `pkg/sdk/engine`,
`pkg/sdk/engine/enginetest`, `pkg/api/types`, and `pkg/api/ssml` since v2.4)
are supported for third-party engines — no `voicego/internal/...`. SDK 1.3
adds `CGoExecutor` panic recovery/`StopContext`/bounded stop and public
`ValidateCatalog`/`CatalogIssue`; `enginetest` validates
`default_punctuation` and gates `Cancel` RPC checks on `supports_cancel`. Out-of-tree engines are built as a nested module with
`require voicego v0.0.0` + `replace voicego => ../..` (or a `go.work`). The
conformance kit (`enginetest.CheckEngine`/`CheckBinary`) and `voicego-plugin`
CLI (`init`/`check`) are the supported authoring/testing path; see
[`PLUGIN_DEV.md`](PLUGIN_DEV.md).

### 4.6 Init config delivery — env var, NOT a gRPC Init RPC (D-V2-4 RESOLVED)

The plugin's own config reaches it **out of band, before any RPC**, via the env
var `VOICEGO_PLUGIN_CONFIG`:

1. At spawn (§4.2) the supervisor sets `VOICEGO_PLUGIN_CONFIG=<config path>` in
   the plugin process env — the path is the `config` key from the matching
   `[[engines.engine]]` entry (§5.1). voicegod has not opened that file and
   does not know its contents.
2. The plugin reads + parses its own TOML with a standard parser, validates it,
   and **initialises its TTS library** (load data files, init onnx session, etc.).
3. Only then does the plugin complete the go-plugin gRPC handshake — reporting
   ready, or failing with an error if init failed.
4. **Init failures surface via the handshake error** (the process exits / never
   serves → the supervisor sees a failed handshake → EXCLUDED/CRASHED per the
   entry's `validate` policy; warn-and-exclude is the wired default, §5.1/§7.1)
   **or via a failing `GetInfo`/`Validate`** (§7) once the handshake completes
   but the engine knows it cannot synthesize.

There is **no gRPC unary `Init` RPC** in the `EngineService` contract (§1.2).
Rationale: env-var delivery is simpler, keeps voicegod entirely out of the
plugin's config schema (§5.2), removes a startup round-trip, and — crucially —
makes a plugin **independently runnable** for debugging without voicegod
brokering an Init call:

```bash
# Optional per-user piper plugin config; core plugins use /etc/voicego/engines/<name>.toml
VOICEGO_PLUGIN_CONFIG=~/.config/voicego/engines/piper.toml ./voicego-engine-piper
```

> **Future note (not v2):** a runtime-override `Init` RPC (to push a changed
> config to a live plugin without respawn) MAY be added in a later contract MINOR
> if a use case appears. v2 deliberately does not ship it — config change ⇒
> respawn the plugin (consistent with the no-hot-reload stance, §4.1).

---

## 5. Configuration model (`voicegod.toml` v2) — split responsibility

v2 splits configuration into **two files with two owners** (D-V2-NEW):

- **`voicegod.toml`** — owned and parsed by `voicegod`. It says which engines are
  enabled, whether each loads eager or lazy (§3), and **the path to each engine's
  own config file**. It does NOT contain engine-specific keys.
- **`/etc/voicego/engines/<name>.toml`** — each plugin's own config, with a schema
  **fully owned by the plugin author**. `voicegod` never opens, parses, or
  validates this file; it only knows the path. The plugin reads it itself at spawn
  via the env var `VOICEGO_PLUGIN_CONFIG` (§4.6, R3).

This is the configuration face of the v2 separation (§1.7): `voicegod` is dumb
about engine internals, the plugin owns full engine knowledge — including its own
config schema.

`[defaults].engine` / `[defaults].output_module` keep their FROZEN-shape
semantics:

- `[defaults].engine` selects the default **engine plugin** (the synthesizer).
- `[defaults].output_module` selects the default **sink** (in-process
  `pipewire`/`alsa`/`jack2`/`null`, or `"auto"`; v2.3).
- `SET OUTPUT_MODULE` on the wire selects the **engine plugin** for a session
  (D1: `OUTPUT_MODULE` == sd module == synthesizer == our engine plugin) — this
  is FROZEN and unchanged. The sink is chosen separately by configuration only
  (internal request pin > enabled per-engine `[[engines.engine]].output_module`
  override > `[defaults].output_module`; `"auto"` tries loaded sinks in the
  fixed order `pipewire -> alsa -> jack2 -> null` with sticky fallback). D6's
  single-handle-per-loaded-module rule still holds, while multiple sink modules
  may be loaded; no SSIP verb selects a sink.

The Phase 1/2 `[[include.speech]]` mechanism (which pointed at in-process engine
config files) is **replaced** by `[engines]` + `[[engines.engine]]` entries,
because engines are no longer compiled-in packages with bundled config files —
they are discovered binaries with their own external config.
`[[include.output]]` for sinks is **retained** (sinks stay in-process). This is
the one operator-visible config break, covered by migration (§8).

### 5.1 Schema (`voicegod.toml`)

The current root schema (see `docs/CONFIG.md` for the full reference and
`configs/voicego.toml.example` for an annotated sample):

```toml
[server]
# socket is legacy; [transports.*] is authoritative when present
log_level = "info"
log_format = "text"                     # "text" (default) | "json"
queue_size = 64
sink_open_timeout_ms = 1500
pprof_addr = ""                         # debug HTTP server (disabled when empty)
metrics_addr = ""                       # dedicated Prometheus /metrics (disabled when empty)
metrics_cache_ms = 1000                 # /metrics cache TTL ms; 0 disables caching (0..60000)
metrics_interval = "60s"
sink_prewarm = true
sink_prewarm_rate_hz = 22050

[transports.unix]
enabled = true
path = "$XDG_RUNTIME_DIR/voicego/voicego.sock"
mtls_enabled = false

[transports.tcp]
enabled = false
host = "127.0.0.1"
port = 6560
plain_allowed = "loopback_only"

[ssip]
reply_code_profile = "upstream"        # "legacy" keeps the historical 4xx family

[ssip.limits]
max_connections = 1000
max_connections_per_client = 10
max_frame_size = 1048576
max_data_bytes = 4194304          # text SPEAK body cap; >= max_frame_size, <= 16 MiB

[defaults]
engine = "espeak-ng"
language = "en"
voice = "en"
output_module = "alsa"

[engines]
# Optional: prepends the default search order (§4.1, D-V2-2).
plugin_dir = "/usr/libexec/voicego"
# v2.4 recovery policy (keys must precede the first [[engines.engine]] block):
recovery_cooldown      = "10s"   # 0s disables recovery (v2.3 terminal DEAD); range 0s..24h
recovery_cooldown_max  = "5m"    # exponential cooldown cap; range 1s..24h, >= recovery_cooldown
recovery_max_attempts  = 5       # -1 = unlimited; 1..1000; 0 rejected

[[engines.engine]]
name     = "espeak-ng"
enabled  = true
load     = "eager"                      # default
config   = "/etc/voicego/engines/espeak-ng.toml"  # optional; readability checked when set
validate = "warn"                       # "warn" (exclude failing engine) | "strict" (boot-fatal eager failures)
output_module = "auto"                  # optional sink override: loaded sink or "auto" (v2.3)

# Optional out-of-core plugins: the per-user classic espeak/RHVoice/piper
# installers generate ~/.config/voicego/engines/<name>.toml and append stanzas
# like these to the user voicego.toml (core release ships only espeak-ng):
#
# [[engines.engine]]
# name    = "espeak"
# enabled = true
# load    = "eager"
# config  = "$HOME/.config/voicego/engines/espeak.toml"
#
# [[engines.engine]]
# name    = "rhvoice"
# enabled = true
# load    = "eager"
# config  = "$HOME/.config/voicego/engines/rhvoice.toml"
#
# [[engines.engine]]
# name    = "piper"
# enabled = true
# load    = "eager"
# config  = "$HOME/.config/voicego/engines/piper.toml"

[[include.output]]
path = "/etc/voicego/outputs/alsa.toml"
```

Per-engine keys in each `[[engines.engine]]` entry (this is the **complete**
set voicegod understands per engine):

| Key | Meaning |
|---|---|
| `name` | required; matches `<name>` in `voicego-engine-<name>` (`[A-Za-z0-9][A-Za-z0-9._-]*`); must be unique. |
| `enabled` | bool — include this engine at all. A disabled engine is not spawned and not catalogued. |
| `load` | `"eager"` (default) — spawn + validate at boot; `"lazy"` — register at boot, spawn on first use (§3, R4). |
| `config` | optional path to the plugin's OWN config file. voicegod passes a non-empty path to the plugin via `VOICEGO_PLUGIN_CONFIG` (§4.6), **never parses it**, and when set checks only that it is a readable regular file. Omitted/empty means no config env and the plugin supplies its defaults. |
| `validate` | `"warn"` (default) or `"strict"`. **v2.2 update:** both are wired. `warn` excludes a failing engine and continues; `strict` makes eager boot failures (including missing binaries) fatal at boot, while a lazy first-spawn failure logs ERROR and fails that SPEAK without taking the daemon down. Lazy specs are checked for binary discovery at boot (missing binary is fatal under strict); enabled entries' non-empty `config` paths are checked for readability by root-config validation regardless of policy. Zero available engines is always fatal. |
| `output_module` | optional sink override (v2.3): a loaded `[[include.output]]` sink name or `"auto"` (fixed order `pipewire -> alsa -> jack2 -> null` among loaded sinks). Empty inherits `[defaults].output_module`. Validated for all entries (including disabled ones); the value lives in the root config because voicegod never opens the plugin's own TOML. Per-request sink precedence is internal request pin > this engine override > `[defaults].output_module`. |

Global `[engines]` keys (v2.4, ADR-0014 §2.1; strict schema — unknown keys
rejected, keys must appear before the first `[[engines.engine]]` block):

| Key | Default | Range / semantics |
|---|---|---|
| `recovery_cooldown` | `10s` | `0s..24h`. Base delay before the first recovery probe of a recoverable `DEAD`. `0s` disables recovery entirely: `DEAD` becomes terminal immediately (v2.3 behaviour). Empty/malformed durations are config errors. |
| `recovery_cooldown_max` | `5m` | `1s..24h`; must be `>= recovery_cooldown` when recovery is enabled. Caps the exponential cooldown `min(base*2^n, max)` across recovery attempts. |
| `recovery_max_attempts` | `5` | `-1` (unlimited) or `1..1000`; `0` is rejected. Number of recovery probes before `DEAD` becomes terminal. |

With defaults, probe deadlines fall at roughly 10, 30, 70, 150 and 310 s after
`DEAD` (after the crash-backoff attempts), then terminal. A successful probe
returns the engine to READY without resetting the crash or recovery attempt
counters until it stays READY for 60 s (`StableResetAfter`), which resets both;
so repeatedly unstable recoveries still reach terminal `DEAD`. Permanent
initial spawn failure remains `EXCLUDED` and is never retried; since ADR-0022 a
handshake timeout is timeout-class and quarantines recoverable `DEAD` instead.

The cascade policy defaults to **warn-and-exclude** (D-V2-3, §12): a plugin
that fails `Validate`/handshake is excluded + logged, the rest serve —
consistent with the v2 crash-isolation philosophy — **but boot is FATAL if
ZERO engines end up available** (voicegod cannot start with no engine).

> `[server]`, `[transports.*]`, `[ssip]`/`[ssip.limits]`, `[mtls]`,
> `[defaults]` and `[[include.output]]` keep their documented shape and
> semantics (`TRANSPORTS.md`, `MTLS_SETUP.md`, `docs/CONFIG.md`). The legacy
> `[server].socket` synthesises an enabled `transports.unix` only when no
> `[transports.*]` section is loaded. Sinks are selected by
> `[defaults].output_module` and per-engine `[[engines.engine]].output_module`
> (loaded sink name or `"auto"`) + `[[include.output]]` (there is no `[sink]`
> table in the current schema). **v2.3 update:** the per-engine override is now
> wired; D6's single-handle-per-module rule still holds (one arbiter/handle per
> loaded module), while multiple loaded sink modules are allowed and `"auto"`
> falls back across them (`pipewire -> alsa -> jack2 -> null`) on boot-probe or
> open/acquire failure. SSIP `SET OUTPUT_MODULE` still selects the engine only
> (frozen D1); no SSIP verb selects a sink. `[ssip.limits].max_data_bytes` caps
> the total decoded size of one text `SPEAK` data block (default 4 MiB, ceiling
> 16 MiB, `>= max_frame_size`). Unknown root keys are rejected at load.

### 5.2 Responsibility split (who parses what)

This is the load-bearing rule of the v2 config model:

- **`voicegod` parses `voicegod.toml` only.** From it, it learns, per engine: is
  it enabled, eager or lazy, and where its config file lives. That is the entire
  extent of voicegod's knowledge of any engine's configuration.
- **`voicegod` NEVER parses, validates, or knows the structure of an engine's own
  config.** The `config` path is an opaque string voicegod forwards to the plugin
  (§4.6). **v2.2 update:** `config` is optional; when set and non-empty, config
  validation only checks that it is a readable regular file (no TOML parsing).
  When omitted, `VOICEGO_PLUGIN_CONFIG` is absent from the child env. The plugin
  still owns its schema and init.
- **The plugin owns its config schema entirely.** The plugin's config file
  (core `/etc/voicego/engines/<name>.toml`; optional per-user RHVoice/piper
  `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/<name>.toml`) can contain
  whatever the plugin author needs (espeak-ng `data_path`, rhvoice data dir,
  piper `models_path`/default voice, …). The
  plugin reads it via `VOICEGO_PLUGIN_CONFIG` with a standard TOML parser,
  validates it itself, and surfaces failures through the handshake error or a
  failing `Validate` (§7) so the cascade excludes it under `warn` or fails boot
  under `strict` (see the §5.1 and §7.1 notes; `strict` is wired in v2.2).

Because the plugin reads its own config from an env var, it is also independently
runnable for debugging (§4.6, §9.2):

```bash
# Optional per-user piper plugin config; core plugins use /etc/voicego/engines/<name>.toml
VOICEGO_PLUGIN_CONFIG=~/.config/voicego/engines/piper.toml ./voicego-engine-piper
```

### 5.3 Startup validation (config layer)

Preserves SPEC §7.4 intent over the plugin boundary:

- `[defaults].engine` must resolve to an enabled, discovered engine. If that
  engine is **eager**, it must also be handshake-OK + Validate-OK at boot → else
  it is excluded per the entry's `validate` policy (warn-and-exclude default,
  `strict` fails boot; D-V2-3, §5.1).
  Because the default engine being missing is severe, if the configured
  `[defaults].engine` ends up excluded, voicegod falls back to any other
  available engine and logs a warning; only if **no** engine is available is boot
  FATAL (D-V2-3). If `[defaults].engine` is **lazy**, it is validated on first
  use (§3), so boot cannot pre-confirm it — voicegod logs that the default engine
  is lazy and will be validated on first SPEAK.
- `[defaults].output_module` must resolve to a loaded in-process sink or
  `"auto"` (which requires at least one loaded output) → else fatal. Every
  non-empty `[[engines.engine]].output_module` (enabled or disabled) and legacy
  `[[include.speech]].output_module` is validated against the same loaded sink
  set (v2.3).
- `[defaults].voice`/`language`: validated against the default engine's cascaded
  catalog **only when that engine is eager** (its catalog exists at boot). For a
  **lazy** default engine the catalog is not yet known, so this check defers to
  first spawn; a mismatch then surfaces as a `Validate`/synth failure, not a boot
  fatal. (voicegod owning no engine knowledge — §1.7 — it cannot pre-validate a
  voice against an unspawned plugin.)
- Duplicate engine `<name>` **within the SAME search directory** (two binaries
  with identical `<name>` in the same dir — `plugin_dir`, the per-user plugins
  dir, `/usr/local/libexec/voicego`, or `/usr/libexec/voicego`) → fatal (mirrors
  the in-process duplicate-Register panic, now a boot error not a panic).
  **Cross-directory duplicates are NOT fatal**: per D-V2-2 (§4.1) the resolved
  search order is prepend-and-first-match-wins, so a same-named binary in a
  later dir is shadowed and logged at WARN. The fatal case is only the same-tier
  duplicate (`internal/plugin/discovery.go` `ErrDuplicateInDir`).
- **Zero engines available** after discovery + enable-filter + (eager) cascade →
  FATAL (D-V2-3): voicegod refuses to start a server that can never speak.

---

## 6. Crash + restart policy

(Elaborates ARCHITECTURE_V2.md "Crash isolation + restart policy".)

- **Detection:** go-plugin reports a lost connection / process exit / panic. The
  supervisor moves the plugin to CRASHED (§3) regardless of which state it was in.
- **Backoff:** exponential — restart attempts at **1 s, 2 s, 4 s, 8 s, 16 s**,
  **max 5 attempts**. The backoff timer is per-plugin. The attempt counter is
  **not** reset by a successful handshake/catalog re-cache; it resets to 0 only
  after the respawned engine stays `READY` for `StableResetAfter` (default
  60 s), so a crash-looping engine still reaches `DEAD`. Initial successful
  boot resets the counter.
- **Detection and containment (ADR-0003, ADR-0022):** crash causes are
  classified as `exit`, `health`, `wedge`, or `spawn`; health checks are bounded
  by `HealthInterval`/`HealthPingTimeout` (default 1 s/2 s) and classify
  hard/exit failures vs timeout-class failures (starvation-discriminated,
  3-failure + 8 s hysteresis); a bounded `Kill`
  escalates to a process-group `SIGKILL` after `KillTimeout` (default 3 s);
  children run with `Pdeathsig=SIGKILL`, `Setpgid`, and a sanitized env.
- **Mark dead:** after the 5th failed restart, the plugin → public state `DEAD`:
  a **critical** slog line (`engine=<name> state=dead attempts=5 last_err=...`),
  and the engine is removed from the live routing set (but kept in the catalog,
  §7.6). **Other engines keep serving** — the screen reader does not go silent
  because one engine crash-loops.
- **v2.4 recovery/quarantine (ADR-0014 §2.1):** since v2.4 a post-READY `DEAD`
  is recoverable when `[engines].recovery_cooldown > 0s` and the recovery
  attempt budget is not exhausted. Public state stays `DEAD` throughout
  quarantine/probe (SPEAK fast-fails with `503`/`703`, last-known catalog
  retained). Internal phases are `recoveryNone`, `Quarantined` (cooldown timer
  armed), `Probing` (timer-owned spawn/handshake only; request-triggered spawns
  never probe), and `Terminal`. A failed probe kills/cleans the child with a
  bounded kill (no Shutdown RPC in the probe path), increments the recovery
  attempt counter, and re-quarantines with exponential delay `min(base*2^n, max)`
  or becomes terminal when the budget is exhausted (`recovery_max_attempts`,
  `-1` = unlimited). A successful probe starts the health watcher and stable
  timer, returns to READY, and logs `engine recovered` (`dead_for_ms`); both
  crash and recovery counters reset only after 60 s stable READY, so unstable
  recoveries eventually reach terminal `DEAD`. `recovery_cooldown = 0s`
  disables recovery (`Terminal` immediately = v2.3 behavior). Permanent initial
  spawn failure is `EXCLUDED` and never retried; timeout-class failures
  (confirmed unresponsive, initial-spawn/respawn/recovery-probe handshake
  timeouts) always use recoverable timeout quarantine with capped exponential
  cooldown (base 1 s health / `recovery_cooldown` probe, cap 5 min), never
  consume attempts/recovery attempts, and never become terminal (ADR-0022).
- **Watchdog-healthy (v2.4, amended ADR-0022 §2.4):** the systemd keepalive is
  gated by server accept-loop liveness and `Supervisor.Alive()` (supervisor not
  closed); engine states (including terminal `DEAD`/`EXCLUDED`) never withhold
  `WATCHDOG=1`. `Supervisor.Healthy()` remains the diagnostic matrix (any engine
  READY/BUSY/HANDSHAKING/RESTARTING/DISCOVERED, lazy REGISTERED, or recoverable
  `DEAD`). On a notify write error the watchdog retries up to 3 attempts with
  `clamp(interval/4, 1ms, 1s)` delay. Shutdown stops recovery timers, bounds
  in-flight probe cleanup (cancel/fence/kill, fenced late children killed), and
  clears dead/pending gauges.
- **In-flight loss:** a crash mid-`Synthesize` loses that utterance. The host
  reports it as a post-admission failure for the message (§1.6: `703 CANCELED`
  on text sessions, id-carrying `502-<id>` / `502 ERR INTERNAL` on
  binary-framing sessions) and emits no `702 END`. **Restart preserves nothing
  in-flight** — there is no replay; the failed utterance is lost and reported,
  never silently retried (a retried utterance could double-speak, which on a
  screen reader is worse than a lost one).
- **SPEAK to a dead engine:** refused before any gRPC call → immediate
  post-admission `503 ERR ENGINE_DEAD` delivery (§1.6, the additive v2 code,
  D-V2-5: `703 CANCELED` on text, id-carrying `503-<id>` / `503 ERR
  ENGINE_DEAD` on binary framing), never a hang. Since v2.4 this also applies
  while a recoverable engine is quarantined/probing (fast-fail), and never
  waits for the recovery timer. This is the one case that earns the dedicated
  code rather than `502`; a `SET OUTPUT_MODULE <dead-engine>` still returns
  `216 OK` at SET time (FROZEN) and the failure surfaces at the subsequent
  SPEAK. The dead engine stays in the catalog with its last-known catalog
  (§7.6, D-V2-5); a successful recovery replaces it atomically.
- **Recovery paths (clarification #3; v2.4 update):** terminal `DEAD` is
  terminal for the running `voicegod` (no automatic un-dead after the recovery
  budget is exhausted; `recovery_max_attempts = -1` removes that limit).
  Remediation paths:
  - **Automatic (v2.4):** bounded exponential recovery probes per ADR-0014
    §2.1 and the `[engines]` recovery keys above (`recovery_cooldown`,
    `recovery_cooldown_max`, `recovery_max_attempts`), stopped at terminal
    `DEAD` or when `recovery_cooldown = "0s"`.
  - **Manual:** a future `X-COMMAND ENGINE_RESTART <name>` admin verb — **deferred
    post-v2** (not in this scope).
  - **`voicegod` restart:** all engines re-load on boot (eager) / re-register
    (lazy); the cleanest reset.

---

## 7. Multi-engine coordination (boot + runtime catalog aggregation)

`voicegod` aggregates the per-plugin catalogs into the FROZEN SSIP X-/LIST
replies. No FROZEN wire code or format changes; only the data source moves behind
gRPC.

### 7.1 Cascade validation at boot

For each **eager**, enabled, discovered, handshake-OK plugin, in parallel
(**lazy** engines validate at first spawn instead — §7.7):

1. `GetInfo` → cache `EngineInfo` (name, caps, default format — NOT param
   bounds/scale; the host holds no per-engine param data, §1.3/§1.7).
2. `ListLanguages` → cache language list.
3. `ListVoices` → cache voice list (scan-authoritative voices, D-decision: the
   plugin's scan is the source of truth, not a static config list).
4. `Validate` → the cascade check (the plugin confirms it can actually
   synthesize: data files present, lib initialised, default voice loadable).

```proto
message ValidateRequest  { string voice = 1; string language = 2; } // empty = "validate engine overall"
message ValidationResult {
  bool   valid    = 1;
  string detail   = 2;   // human-readable reason when !valid (logged, not on SSIP wire)
  repeated string missing = 3; // e.g. ["data_path /usr/share/RHVoice not found"]
}
```

A plugin failing `Validate` (or any of GetInfo/ListVoices) is handled per the
entry's `validate` setting (default `warn`; see the §5.1 update on `strict`):

- `warn` (**DEFAULT**, D-V2-3) → **exclude + WARN**, keep booting other engines
  (graceful — partial speech beats no speech on a11y appliance, and it is
  consistent with the v2 crash-isolation philosophy: one bad engine never
  bricks the server).
- `strict` (**v2.2: wired**) → eager boot failures (including a missing binary)
  are **fatal at boot**. For a `lazy` engine, a first-spawn failure logs ERROR
  and fails that SPEAK while the daemon stays up; lazy specs are still checked
  for binary discovery at boot (missing binary is fatal under strict,
  warn-excluded otherwise), and every enabled entry's non-empty `config` path
  is checked for readability by root-config validation independent of the
  `validate` policy. `--lint` validates lazy engines eagerly and reports
  diagnostics as ERROR or WARN per policy, exiting non-zero only on ERROR
  (discovered but unconfigured binaries, shadowing, and catalog violations are
  WARN; config/unreadable-config errors, zero engines, duplicate-in-dir,
  permission, and default-engine mismatch problems are ERROR).

**Regardless of the policy, boot is FATAL if ZERO engines end up available**
(D-V2-3, §5.3): `voicegod` will not start a server that can never speak. So
`warn` excludes the failures and proceeds *unless* it excluded everything, in
which case boot fails loud.

### 7.2 X-ENGINES (FROZEN code 282)

Aggregates the set of enabled engine plugins + the default engine marker. Format
unchanged from Phase 3. Membership:

- **Eager, live** engines: listed (their cached catalog backs X-VOICES/X-LANGUAGES).
- **Lazy, not-yet-spawned** engines: listed (the engine IS configured + enabled
  and a client may select it) — see §7.7 for how its voice/language sub-catalogs
  appear before first spawn.
- **DEAD** engines: kept in the list, marked dead in logs/metrics (§7.6, D-V2-5).
- **EXCLUDED** engines (boot or lazy-first-spawn validation failure): absent.

### 7.3 X-LANGUAGES / X-VOICES (FROZEN codes 283 / 284)

Per-engine catalog projection: `X-LANGUAGES` returns the union (or per-engine
view, per the FROZEN format) from the cached `ListLanguages`; `X-VOICES` from
cached `ListVoices`. The data is the cascaded catalog; the wire format is
verbatim Phase 3.

### 7.4 LIST OUTPUT_MODULES (FROZEN code 250)

Aggregates the **engine plugins** (per D1, `OUTPUT_MODULE` == synthesizer ==
engine plugin) — i.e. the same set as X-ENGINES, rendered in the FROZEN
`250`/`LIST OUTPUT_MODULES` format. (Sinks are NOT listed here under D1, matching
Phase 3 behaviour where the module-name space is the engine space.)

### 7.5 LIST SYNTHESIS_VOICES / LIST VOICES (FROZEN codes 249 / 247)

The voice catalog for the current/selected engine, rendered in the FROZEN
`249`/`247` formats, sourced from the cached `ListVoices`. Implemented:
`LIST SYNTHESIS_VOICES [language [variant]]` accepts optional case-insensitive
language (with primary-tag fallback) and variant filters, emits canonical
language tags and `none` for empty fields, and still emits the `249` terminator
on an empty match (see `SSIP_VERBS.md` §3). **v2.2 update:** single-argument
`X-VOICES en_US` underscore tags are normalized via the public language helpers
(`pkg/api/types`: `NormalizeLanguageTag`, `MatchLanguage`,
`PrimaryLanguageSubtag`), so `en_US` and `en-US` are accepted identically.

### 7.6 Catalog caching strategy

Catalogs are **static post-handshake** (a running plugin process's voice/language
set does not change — §1.2). Therefore:

- Each catalog (info/languages/voices/validation) is fetched ONCE at boot
  (cascade, §7.1) and cached in the supervisor as an immutable snapshot per
  plugin.
- X-/LIST replies read the cached snapshots — **no gRPC call on the SSIP hot
  path** for catalog verbs (important: a catalog verb must not block on a slow
  plugin).
- On **restart** (CRASHED → RESTARTING → READY), the catalog is **re-fetched and
  the snapshot replaced** — a restarted plugin could be a newer binary (operator
  swapped it) with a changed catalog. The replacement is atomic from the SSIP
  reader's view.
- On **DEAD** (D-V2-5 RESOLVED): the dead engine's last-known catalog **stays
  visible** in X-ENGINES/X-VOICES/X-LANGUAGES, marked dead in logs/metrics only
  (the FROZEN X-/LIST wire format has no "dead" field to carry on Layer 1, so the
  marking is host-side observability, not a wire change). Rationale: dropping it
  mid-session would change the X-/LIST output a client already observed, whereas
  keeping it preserves the FROZEN behaviour where `SET OUTPUT_MODULE <dead>`
  returns `216 OK` and the failure surfaces at SPEAK time. The SPEAK to a dead
  engine gets the dedicated **`503 ERR ENGINE_DEAD`** (§1.6, §6) rather than
  the generic `502` — the additive v2 wire signal that distinguishes
  "permanently dead module" from a transient internal error, delivered as a
  post-admission failure (`703 CANCELED` on text sessions, id-carrying `503` on
  binary-framing sessions). Since v2.4 the same last-known catalog is retained
  during recovery quarantine/probing and replaced atomically on successful
  recovery; `EngineInfo.default_punctuation` (minor ≥ 3, canonical) is
  projected into this cached snapshot for SSIP `GET PUNCTUATION` default
  (§1.3).

### 7.7 Lazy engine in the catalog (before first spawn)

A `load="lazy"` engine has run no handshake and no `ListVoices`/`ListLanguages`
at boot (§3.1), so the host holds **no cached voice/language catalog** for it
until first spawn. Representation:

- **X-ENGINES / LIST OUTPUT_MODULES (282 / 250):** the lazy engine **is listed**
  (it is enabled and selectable). Its name appears exactly like an eager engine's;
  a client can `SET OUTPUT_MODULE` to it (returns `216 OK`, FROZEN), which triggers
  the background spawn (§3.1).
- **X-VOICES / X-LANGUAGES / LIST SYNTHESIS_VOICES (284 / 283 / 249 / 247):**
  before first spawn the host has no voice/language data for the lazy engine, so
  its sub-catalog is **empty** in these replies (the FROZEN formats already permit
  an engine with no listed voices; an SSIP client treats this as "no voices
  enumerated for that module yet"). **After** first spawn the catalog is fetched
  and cached (identical to eager §7.6), and subsequent X-VOICES/LIST replies
  include it — atomic snapshot replacement from the SSIP reader's view.
- **Validation timing:** a lazy engine validates (cascade §7.1) at **first
  spawn**, not at boot. A boot cascade therefore never fails because of a lazy
  engine. A lazy engine that fails its first-spawn cascade goes EXCLUDED (§3.1)
  and is then dropped from X-ENGINES (it never had a real catalog to keep, unlike
  a DEAD engine which did). The triggering SPEAK fails per §1.6.
  **v2.2 update:** lazy specs are still checked for binary discovery at boot
  (missing binary is fatal under `strict`, warn-excluded otherwise; enabled
  entries' non-empty `config` paths are validated for readability by root-config
  validation regardless of policy); full handshake/`Validate` remains at first
  spawn.
  Eager engines receive one supervisor warmup `Synthesize` after READY at boot
  (text `"warmup"`, empty voice, discarded; failures log WARN and leave the
  engine READY); respawned and lazy engines are not warmed.

So the catalog answer to "does a lazy, not-yet-spawned engine validate at boot or
on first spawn?" is: **on first spawn.** It appears by name in X-ENGINES/LIST
OUTPUT_MODULES from boot, but with an empty voice/language sub-catalog until that
first spawn populates it.

---

## 8. Migration v1 → v2

There are no real v1 operators yet, so this is light — a checklist, not a tool.

**Config changes:**

- Remove `[[include.speech]]` entries (in-process engine configs). Add
  `[engines]` + `[[engines.engine]]` entries (§5.1) with `name`, `enabled`,
  `load` (eager/lazy), and optional `config` (path to the plugin's own config
  file; `plugin_dir` is also optional).
- Create each plugin's own config file at the `config` path (e.g.
  `/etc/voicego/engines/espeak-ng.toml`). Its schema is owned by the plugin author
  (§5.2); voicegod never parses it. The engine-specific keys that lived in the old
  in-process config move HERE, out of `voicegod.toml`.
- `[defaults].engine` / `[defaults].output_module` keep their shape and FROZEN
  semantics; verify the named engine is now a discovered plugin `<name>`.
- `[[include.output]]` (sinks) unchanged.
- `[transports.*]`, `[ssip.*]`, `[mtls.*]` unchanged.

**Deployment changes:**

- Install **N additional binaries** — the core release engine
  `voicego-engine-espeak-ng` — into `/usr/libexec/voicego/` (packaged),
  `/usr/local/libexec/voicego/` (local build), or the per-user
  `$XDG_DATA_HOME/voicego/plugins` (fallback
  `$HOME/.local/share/voicego/plugins`), or point `[engines].plugin_dir` at a
  build tree. Optional out-of-core plugins (`espeak`, `rhvoice`, `piper`) are
  installed per user under `$XDG_DATA_HOME/voicego/plugins` with generated
  configs under `$XDG_CONFIG_HOME/voicego/engines/`. **v2.2:** the binary and its parent
  dir must not be group/world writable; install `0755` and strict permissions
  on directories. Engine plugins are trusted native code with no sandbox;
  unconfigured binaries are never executed; sinks remain in-process (no
  dynamic sink plugins).
- `voicegod` itself **no longer links any TTS library** (the espeak/espeak-ng
  build-tag mutex is GONE; sink build tags `alsa_real`/`jack_real` REMAIN —
  sinks are still in-process CGO).
- **systemd:** there is still one service unit, and it spawns plugin
  subprocesses as children (no per-engine units). The unit is now `Type=notify`
  with readiness/watchdog, optional `voicegod.socket` activation,
  `RuntimeDirectory`/`StateDirectory`, limits and sandboxing (ADR-0004;
  `contrib/systemd/README.md`, `docs/DEPLOYMENT.md`). The plugin dir must be
  readable/executable, and each engine's `config` path readable, by the service
  user (voicegod injects that path as `VOICEGO_PLUGIN_CONFIG` into the child
  env, §4.6 — operators need not set it manually). Plugin sockets live under
  `$XDG_RUNTIME_DIR/voicego/plugins` (or a `/tmp/voicego-<uid>` fallback), and
  engine children run with `Pdeathsig` + their own process group and a sanitized
  environment (ADR-0003).

**Behavioural changes visible to operators:** the SSIP wire remains compatible
for stock clients, with documented divergences in `docs/WIRE_DIVERGENCES.md`
(including the additive `503 ERR ENGINE_DEAD`, canonical upstream reply-code
defaults via `[ssip] reply_code_profile`, notifications default off, scoped
`STOP`/`CANCEL`, and minor-2 engine parameters). **v2.2:** behavioural
`PAUSE`/`RESUME` (`211`/`212`, `704`/`705`, notification-gated) is implemented
(ADR-0008); a paused active lease continues to hold the output module until
stop/cancel/completion. **v2.8.5:** full `BLOCK` grouping (`260`/`330`/`261`/
`331`, `332` in-block gating, `Request.GroupID`), group-aware equal-priority
`TEXT`/`NOTIFICATION` preemption, immediate-cancel `NOTIFICATION` (`225`
before `703`), and default session priority `MESSAGE` (ADR-0009 §7, ADR-0002
§7). Strict-higher `types.Preempts` parity, full `HISTORY` (`HISTORY GET
CLIENT_ID` only) and paused-lease suspension remain open.
F32LE is accepted end-to-end by the ALSA/JACK/PipeWire sink adapters. A per-engine crash
now degrades to "that engine unavailable" instead of taking down the server
(improvement, §6). Restarts do not migrate live connections or in-flight speech
(ADR-0005).

---

## 9. Plugin debugging tooling

### 9.1 gRPC reflection in debug builds

The engine SDK (§4.5) registers the gRPC **server reflection** service ONLY in a
**debug build** (build tag `debug_grpc`, off by default). Reflection lets
`grpcurl` introspect a running plugin's `EngineService` without the `.proto`.
Release builds omit reflection (no introspection surface in production).

### 9.2 Running an engine plugin standalone (dev)

A plugin binary is a normal go-plugin gRPC server; for development it can be run
**without `voicegod`** in a "standalone serve" mode that skips the magic-cookie
gate and binds a known local address (default `127.0.0.1:7700`), so a developer
can drive it directly with `grpcurl` and inspect PCM/events. **v2.2 update:**
standalone is enabled by the `VOICEGO_ENGINE_STANDALONE` environment variable or
programmatically with `enginesdk.WithStandalone(addr)`; the SDK does **not**
parse a `--standalone` CLI flag. The plugin reads its own config from
`VOICEGO_PLUGIN_CONFIG` (§4.6) when set, so a standalone run is a faithful
reproduction of spawned behaviour:

```bash
VOICEGO_ENGINE_STANDALONE=1 VOICEGO_PLUGIN_CONFIG=~/.config/voicego/engines/piper.toml ./voicego-engine-piper
```

The host strips `VOICEGO_ENGINE_STANDALONE` and all `VOICEGO_ENGINE_*` variables
before spawning plugins, so standalone cannot leak into supervised children.
Standalone mode is dev-only (never in the packaged service path) and logs a loud
warning. `debug_grpc` build tag enables reflection.

Standalone mode is dev-only (never in the packaged service path) and logs a loud
warning.

### 9.3 `grpcurl` usage examples (illustrative)

```bash
# discover the service on a standalone-running plugin (debug build, reflection on)
grpcurl -plaintext localhost:7700 list voicego.engine.v1.EngineService

# fetch engine info / capabilities
grpcurl -plaintext localhost:7700 voicego.engine.v1.EngineService/GetInfo

# list voices
grpcurl -plaintext -d '{}' localhost:7700 voicego.engine.v1.EngineService/ListVoices

# stream a short synth and watch chunks/marks scroll by
grpcurl -plaintext -d '{"text":"testing one two three","voice":"en","utterance_id":"dev-1"}' \
  localhost:7700 voicego.engine.v1.EngineService/Synthesize

# cancel it from another shell
grpcurl -plaintext -d '{"utterance_id":"dev-1"}' \
  localhost:7700 voicego.engine.v1.EngineService/Cancel
```

These go into `DEPLOYMENT.md` / a `DEBUGGING.md` (4.14), referenced here.

### 9.4 The stub engine plugin (cross-ref §11)

`voicego-engine-stub` is the integration-test workhorse — a real go-plugin gRPC
plugin that links no TTS library and emits **silence PCM**, configurable to
simulate failure modes. It is the harness for 4.12 (§11).

---

## 10. Latency-budget verification

The target (SPEC §13): **first-chunk p99 ≤ 30 ms** (and the stricter SPEC_V2
acceptance: first-chunk ≤ 30 ms p99 *including* the gRPC hop). The gRPC hop is
expected to add ≈ hundreds of µs (local socket, no TLS on Layer 2).

**What to instrument:**

- `t0` = host accepts SPEAK / dispatcher dispatches the utterance to the engine.
- `t1` = host sends `Synthesize` (wire params forwarded verbatim; no host-side
  mapping — §1.7).
- `t2` = host receives the **first** `AudioChunk` (use `AudioChunk.timestamp_us`
  for engine-side PCM-time correlation).
- `t3` = first PCM handed to `sink.Write`.
- Report: `t2 − t1` (pure gRPC + engine synth-start), `t1 − t0` (host overhead),
  `t3 − t2` (host→sink handoff). The gRPC-hop component is isolated by also
  measuring against the **stub engine** (§11) configured for instant silence —
  that isolates transport cost from engine synth cost.

**How to measure:**

- A `go test -bench` harness over the **stub engine** (deterministic, no real
  synth) measures the gRPC round-trip + first-chunk-stream latency in isolation,
  with `-benchmem` to confirm the host-side per-utterance hot path stays
  low/zero-alloc (SPEC §13 zero-alloc-on-hot-path goal applies to the host's
  chunk-forwarding loop; PCM bytes from gRPC are necessarily allocated by the
  gRPC codec — pooling is a host concern documented for the host, not a wire
  concern).
- A real-engine acceptance run (owner's box, JACK path) records p99 first-chunk
  per SPEC §13 with the real plugins — the JACK path is the only one that hits
  ≤30 ms (SPEC §9.2); ALSA is the compat tier.
- Acceptance statement: a gRPC hop adding ~hundreds of µs is **accepted** against
  a 30 ms budget; verification is empirical (measured, not asserted), per the
  ARCHITECTURE_V2.md "verified by owner real-hw listening, not asserted blind"
  principle.

---

## 11. The stub engine — exact configurable behaviours

`voicego-engine-stub` (binary name `voicego-engine-stub`) implements
`EngineService` fully, links no TTS lib, and is driven by **its own config file**
(read via `VOICEGO_PLUGIN_CONFIG`, §4.6 — the path is set by the
`[[engines.engine]]` entry in a test's `voicegod.toml`, or directly in a
standalone run) so a test can dial in a scenario. Behaviours (keys in the stub's
config file):

| Option (stub config file) | Effect |
|---|---|
| `mode = "silence"` (default) | `Synthesize` streams silence PCM of a duration derived from `len(text)` (deterministic), chunked at the §2.2 size. |
| `mode = "crash_on_synth"` | process `os.Exit`/panic on first `Synthesize` chunk → exercises CRASHED → restart/backoff (§3, §6). |
| `mode = "crash_on_init"` | panic during config-read/handshake/`GetInfo` → exercises HANDSHAKING → EXCLUDED/CRASHED. |
| `mode = "slow_synth"`, `first_chunk_delay = "500ms"` | delays first chunk → exercises deadline/latency paths and backpressure. |
| `mode = "error_synth"`, `error_code = "INTERNAL"` | returns the named gRPC status → exercises §1.6 error mapping to SSIP post-admission failure (`703 CANCELED` on text, id-carrying `502 ERR INTERNAL` on binary framing). |
| `mode = "validate_fail"` | `Validate` returns `valid=false` → exercises cascade exclude (§7.1) under `warn`, or boot failure under `strict` (both policies wired in v2.2). |
| `load = "lazy"` (set in the `[[engines.engine]]` entry, not the stub's own file) | exercises the REGISTERED → first-spawn path (§3.1) and lazy catalog representation (§7.7); first SPEAK pays the spawn. |
| `crash_marker = "<path>"` (+ optional `crash_after = "<dur>"`) | filesystem-marker realisation of the §11 "force the stub to keep crashing → DEAD" scenario, deterministic and config-only (no out-of-band process killing). First spawn: marker absent → process creates the marker, reaches READY, exits after `crash_after` (default `50ms`). Every respawn: marker present → process exits immediately (failed handshake). After the supervisor's 5 failed restarts the engine → DEAD, exercising post-admission `503 ERR ENGINE_DEAD` on a subsequent SPEAK (id-carrying on binary framing, `703 CANCELED` on text; §1.6, §6, §7.6). Source: `cmd/voicego-engine-stub/config.go` `CrashMarker` / `CrashAfter`. |
| `sample_rate = 24000` (or `16000`, `22050`) | emits at a configurable rate → exercises the per-chunk-rate → sink-resample contract (§2.1) across the rates the real engines use (rhvoice 24000, piper 16000/22050, espeak-ng 22050). |
| `format = "f32le"` | emits F32LE → exercises §1.4 format handling end-to-end (piper's native float path; the sink adapters accept and normalise F32LE to S16LE internally). |
| `emit_marks = true`, `marks = ["m1@100ms","m2@300ms"]` | injects `IndexMark` events at PCM positions → exercises §2.4 INDEX MARK ordering → SSIP `700`. |
| `ignore_cancel = true` | ignores `Cancel(utterance_id)` so only the stream-context cancel stops it → exercises §2.3 dual-mechanism cancel. |
| `protocol_minor = N` / `protocol_major = N` | advertises a chosen version → exercises §4.4 negotiation/mismatch. |
| `reentrant = false` | advertises non-reentrant → exercises host serialisation (§1.3, §3). |

The stub is the single most reused test fixture: it lets 4.12 cover lifecycle,
backpressure, cancel, error-mapping, rate-resample, marks, and version
negotiation **without** any real TTS library, deterministically and in CI (no
real-hw, no CGO).

---

## 12. Decisions (owner-resolved)

All of the following are now **RESOLVED** by owner decision and applied throughout
this document. They are retained here as a decision log.

- **D-V2-1 — Parameter mapping = PLUGIN-side. RESOLVED.** `voicegod` passes the
  SSIP wire values verbatim (`rate`/`pitch`/`volume` on the −100..100 wire scale,
  §1.5) and the plugin maps them to its native library ranges internally (§1.7).
  `voicegod` knows nothing about per-engine param specifics; there is no host-side
  Normalize, no per-utterance `Normalize` RPC, and no `ParamBounds`/`ParamScale`/
  `host_maps` on the wire (removed from §1.3, §1.7). Clean separation: voicegod =
  transport + routing + sink; plugin = full engine knowledge. (Reverses the prior
  host-side proposal.)

- **D-V2-2 — `plugin_dir` override = PREPEND. RESOLVED.** A set `[engines].plugin_dir`
  is prepended to the default search order (per-user
  `$XDG_DATA_HOME/voicego/plugins` with `$HOME/.local/share/voicego/plugins`
  fallback, then `/usr/local/libexec/voicego` then `/usr/libexec/voicego`);
  first match by `<name>` wins, so an operator can shadow one packaged engine
  from a build tree while the rest still resolve from the default dirs (§4.1,
  updated in v2.2).

- **D-V2-3 — per-entry `validate` default = WARN-AND-EXCLUDE, but FATAL if zero
  engines. RESOLVED.** A plugin failing `Validate`/handshake is excluded + logged
  and the rest serve (consistent with v2 crash-isolation); `strict` (intended
  boot-fatal on any failure) is opt-in in the schema. Implementation status
  (v2.2): both policies are wired — `warn` excludes failing engines, `strict`
  makes eager boot failures fatal (lazy first-spawn failures log ERROR and fail
  that SPEAK without taking down the daemon). Boot is always FATAL if ZERO
  engines end up available — voicegod cannot start with no engine (§5.1, §5.3,
  §7.1).

- **D-V2-4 — InitConfig delivery = ENV VAR. RESOLVED.** The plugin's config path
  is passed at spawn via `VOICEGO_PLUGIN_CONFIG=<path>` (omitted when `config` is
  unset in v2.2); the plugin reads + parses its own TOML, initialises, then
  completes the go-plugin handshake. There is NO gRPC unary `Init` RPC in the
  contract (§1.2, §4.6, §5.2). A runtime-override `Init` RPC MAY be added in a
  later contract version if needed (§4.6). Init failures surface via the
  handshake error or a failing `GetInfo`/`Validate`. Enables standalone debug:
  `VOICEGO_PLUGIN_CONFIG=… ./voicego-engine-piper` (§9.2). (Reverses the prior
  gRPC-RPC proposal.)

- **D-V2-5 — DEAD engine = KEEP in catalogs (marked dead) + dedicated
  `503 ERR ENGINE_DEAD`. RESOLVED.** A dead engine stays listed in
  X-ENGINES/X-VOICES/X-LANGUAGES (marked dead in logs/metrics only — the FROZEN
  wire has no dead field), preserving the FROZEN observed output where `SET
  OUTPUT_MODULE <dead>` returns `216 OK`. A SPEAK routed to a dead engine is a
  post-admission failure that delivers the **additive v2 wire code `503 ERR
  ENGINE_DEAD`** (`CodeErrEngineDead = 503`) on binary framing (`703 CANCELED`
  on text), chosen because it sits in the 5xx server-error band right after
  `502 ERR INTERNAL`, collides with nothing (5xx holds only 500/502 today; not in
  the 7xx async band, not in 240–250, not in 280–284), and degrades gracefully
  on a binary-framing client that branches on the leading `5` — mirroring how
  282/283/284 were added additively (§1.6, §6, §7.6).

- **D-V2-6 — FROZEN X-/LIST codes RE-IMPLEMENTED from the
  `pre-pivot-snapshot` reference. RESOLVED and LANDED.** The
  X-ENGINES/X-LANGUAGES/X-VOICES (282/283/284) + LIST
  OUTPUT_MODULES/SYNTHESIS_VOICES/LANGUAGES (250/249/247) codes and wire formats
  from the Phase-4-monolithic work on branch `pre-pivot-snapshot` are the
  **authoritative reference**. They are implemented against that reference in
  `internal/server` (the earlier `voicego-v2` state where `codes.go` stopped at
  281 and `cmdList` returned 500 is historical); §7.4/§7.5 describe the
  formats, with `LIST SYNTHESIS_VOICES` filters added in the conformance wave.

- **D-V2-NEW — Configuration model (split responsibility). RESOLVED.** Two files,
  two owners: `voicegod.toml` (owned + parsed by voicegod —
  `[server]`/`[transports.*]`/`[ssip]`/`[mtls]`/`[defaults]`/`[engines]` with
  `[[engines.engine]]` entries carrying `name`/`enabled`/`load`/`config` and
  optional `validate`; `[engines]` `plugin_dir` and entry `config` are optional
  in v2.2) and each plugin's own `/etc/voicego/engines/<name>.toml` (schema
  fully owned by the plugin author; voicegod never parses it; the plugin reads
  it via `VOICEGO_PLUGIN_CONFIG`). Eager vs lazy `load` lifecycle specified in
  §3/§3.1; catalog representation in §7.7. Full schema + split in §5.

> No new ambiguity surfaced while applying R1–R4 and the D-V2 resolutions; the
> revisions were internally consistent with the rest of the spec. (If a future
> edit needs an owner call, add it here as a fresh flagged item.)

---

## 13. Implementation order maps to (roadmap sub-phases 4.2–4.15)

| Sub-phase | Builds | Spec sections |
|---|---|---|
| 4.2 | `pkg/api/engine/` — the canonical `engine.proto` + generated stubs; `pkg/api/types` shared types | §1 (whole), §1.2–1.5, §1.7 |
| 4.3 | engine SDK `pkg/sdk/engine/` — handshake, chunker, streaming helper, index-mark plumbing | §2.2, §4.2, §4.5 |
| 4.4 | go-plugin supervisor skeleton — spawn/handshake/connection-loss; state machine | §3, §4.1–4.3 |
| 4.5 | version negotiation + capability exchange | §4.4, §1.3 |
| 4.6 | crash + restart policy (backoff, mark-dead, graceful-degrade) | §6, §3 |
| 4.7 | graceful-shutdown ordering (drain → Shutdown → exit → kill) | §3 (shutdown) |
| 4.8 | dispatcher routing over the supervisor; error model → SSIP mapping (incl. `CodeErrEngineDead = 503`) | §1.6, §2.3 (cancel wiring) |
| 4.9 | streaming + backpressure end-to-end (sink ← host ← plugin); per-chunk rate → sink resample | §2.1, §2.2, §2.5 |
| 4.10 | INDEX MARK / Progress interleaving → SSIP 700/701/702/703 | §2.4 |
| 4.11 | multi-engine coordination — cascade validate + X-/LIST aggregation + catalog cache | §7 (whole) |
| 4.12 | integration harness on the **stub engine** (race + bench in CI) | §9.4, §11, §10 (stub bench) |
| 4.13 | the four real engine plugins (espeak-ng, rhvoice, piper, espeak) — each owns its `/etc/voicego/engines/<name>.toml` schema + plugin-side param mapping | §1.5/§1.7 semantics, §5.2 per-plugin config, §2.1 rates |
| 4.14 | config model (split) + discovery + eager/lazy + migration + DEBUGGING/DEPLOYMENT docs | §3.1, §4.1, §4.6, §5, §8, §9 |
| 4.15 | latency-budget verification (stub bench + real-hw JACK acceptance) | §10 |
```
