# IPC Protocol (voicego v2 Layer 2)

The gRPC wire contract between `voicegod` (gRPC CLIENT) and each
`voicego-engine-<name>` plugin (gRPC SERVER), spoken over
`hashicorp/go-plugin`. This is voicego v2's Layer 2; Layer 1 (SSIP) is
unchanged (`SSIP_VERBS.md`, `TRANSPORTS.md`, `BINARY_SSIP.md`,
`MTLS_SETUP.md`).

This doc summarises the protocol mechanically. The canonical, source-of-
truth files are:

- `pkg/api/engine/v1/engine.proto` — the proto definition
- `pkg/api/engine/v1/version.go` — handshake constants + protocol versions
- `pkg/api/engine/v1/goplugin.go` — the go-plugin binding
- `internal/dispatch/synth_grpc.go` + `internal/dispatch/triple.go` — the
  host-side gRPC consumer + error mapping
- `docs/SPEC_V2.md` — the load-bearing wire spec

Read those for the bytes. This doc explains how they fit together.

---

## 1. Two-layer model

```
Layer 1 (FROZEN — Orca compatibility)         Layer 2 (NEW in v2)
SSIP client ◀── unix/tcp/mtls ──▶  voicegod  ◀── gRPC/go-plugin ──▶  engine plugin
                                                                      (own process)
```

| | Layer 1 | Layer 2 |
|---|---|---|
| Peers | SSIP clients ↔ voicegod | voicegod ↔ engine plugins |
| Protocol | SSIP (text or binary-framed) | gRPC over HTTP/2 (`EngineService`) |
| Transport | UNIX / TCP, optional mTLS | local socket negotiated by go-plugin |
| Address | `[transports.*]` in voicegod.toml | NOT operator-configurable; per-spawn |
| Authority | operator's clients | voicegod is the gRPC client |
| Doc | `TRANSPORTS.md`, `MTLS_SETUP.md`, `BINARY_SSIP.md`, `SSIP_VERBS.md` | THIS DOC |

A Layer-2 gRPC failure is translated into a Layer-1 SSIP reply by the
dispatcher — it never leaks as a gRPC artifact and never hangs the client
(SPEC_V2 §1.6).

---

## 2. `EngineService` — the seven RPCs

From `pkg/api/engine/v1/engine.proto` (do not duplicate — read the file).
The methods + their wire/control-plane roles:

| RPC | Direction (host → plugin) | Stream | Role |
|---|---|---|---|
| `GetInfo` | unary | — | identity + caps + default format. Called once at handshake; cached. |
| `ListLanguages` | unary | — | BCP-47 codes. Called once at boot cascade. |
| `ListVoices` | unary | — | voice list per language (`""` = all). Called once at boot cascade. |
| `Validate` | unary | — | cascade check at boot or first lazy spawn. |
| `Synthesize` | server-stream | YES | per-SPEAK PCM + interleaved events. The hot path. |
| `Cancel` | unary | — | cooperative cancel of an in-flight utterance (best-effort). |
| `Shutdown` | unary | — | release the synth lib at voicegod shutdown. |

### Message shapes — what carries the load

(Field numbers + semantics are fixed by `engine.proto`; this is the
narrative.)

- `EngineInfo` carries identity (`name`, `plugin_version`, `library_version`),
  versions (`protocol_version`, `protocol_minor`, `sdk_version`), behavioural
  bits (`Capabilities`), and the engine's `default_format` (PCM rate/channels/
  format the engine defaults to when a voice does not override). It does NOT
  carry param bounds — wire-to-native param mapping is plugin-internal by
  D-V2-1.
- `Capabilities` is 11 booleans + a `SharingMode` enum: `supports_cancel`,
  `supports_index_marks`, `supports_ssml`, `supports_progress`,
  `reentrant_synthesis`, `sharing_mode = {SHARED, PER_CLIENT}`, plus the
  ProtocolMinor 2 advisory bits `supports_punctuation`, `supports_cap_let_recogn`,
  `supports_pitch_range`, `supports_voice_type`, `supports_spelling`.
- `SynthRequest` carries `text`, `voice`, `language`, `rate/pitch/volume`
  (`int32` on the SSIP wire scale `-100..+100`, forwarded VERBATIM —
  SPEC_V2 §1.7), `ssml`, `utterance_id` (host-assigned, backs Cancel),
  `punctuation` (field 9), `spelling` (field 10), and the ProtocolMinor 2
  additions `pitch_range` (11), `cap_let_recogn` (12), `voice_type` (13) and
  `kind` (14, `UtteranceKind` TEXT/CHAR/KEY/SOUND_ICON). Fields 11–14 are only
  populated when the plugin advertises `protocol_minor >= 2`.
- `AudioChunk` is the load-bearing v2 change. Every chunk carries `pcm`,
  `sample_rate`, `channels`, `format`, `timestamp_us`, and a `oneof event`
  (`IndexMark` or `Progress`). A chunk MAY be PCM-only, event-only, or
  both. **The per-chunk rate is authoritative** — voicegod's sink reads
  it and resamples to the device rate (Variant C). Pinning a format at
  `sink.Open` is gone.
- `CancelRequest{utterance_id}` / `CancelResult{accepted}` — best-effort,
  deadline-bounded cancel. A hung plugin must NOT delay the host's
  guaranteed stream-context cancel.

### Protocol-version fields

Two version axes (SPEC_V2 §4.4):

1. **Transport-level `ProtocolVersion`** — a single integer go-plugin
   understands. `pkg/api/engine/v1/version.go` pins it to
   `ProtocolVersion = 1` (the contract MAJOR). go-plugin refuses to
   connect across a mismatched major BEFORE any RPC.
2. **Application-level `protocol_version` / `protocol_minor`** carried in
   `EngineInfo`. `protocol_version` MUST equal the host's expected major
   (redundant with #1 but explicit and loggable). `protocol_minor` is the
   additive feature level; **effective minor = min(host, plugin)**. A
   newer plugin talking to an older host is fine (host ignores unknown
   fields). An older plugin talking to a newer host is fine (host detects
   absent capabilities and degrades).

`pkg/sdk/engine/adapt.go` auto-fills `protocol_version`,
`protocol_minor`, and `sdk_version` from `pkg/api/engine/v1/version.go` +
SDK `Version` if your `Info()` returns them zero — so an honest
plugin author cannot drift these.

---

## 3. go-plugin handshake

(Source: `pkg/api/engine/v1/goplugin.go`, `pkg/api/engine/v1/version.go`.)

The handshake is single-sourced from `enginev1.Handshake()`:

| Field | Value | Why |
|---|---|---|
| `ProtocolVersion` | `1` (the contract MAJOR) | go-plugin's first-line breaking-change guard |
| `MagicCookieKey` | `"VOICEGO_ENGINE_PLUGIN"` | env-var name set by host, checked by plugin |
| `MagicCookieValue` | `"voicego-engine-v1-9f3c7a21"` | opaque sentinel — guards against exec'ing an unrelated binary |

The magic cookie is **NOT a security boundary**. It only prevents
voicegod from accidentally treating some other binary in its plugin dir
as an engine. Anyone with write access to the plugin dir can subvert it.
Lock down the plugin dir's permissions if that matters.

The dispense key is fixed: `PluginName = "engine"` (one plugin kind per
binary). gRPC mode is forced via `AllowedProtocols = [ProtocolGRPC]`
because the streaming `Synthesize` is gRPC-only (`net/rpc` cannot stream
PCM).

**Spawn sequence:**

1. voicegod's supervisor (`internal/plugin/`) chooses the engine binary
   from the resolved plugin dir (CONFIG.md `[engines].plugin_dir` +
   FHS fallback) and sets the magic-cookie env var +
   `VOICEGO_PLUGIN_CONFIG=<path>` (SPEC_V2 §4.6, D-V2-4).
2. The plugin reads `VOICEGO_PLUGIN_CONFIG`, parses its OWN config,
   initialises its synth lib. An init failure makes the process exit
   BEFORE `Serve` — voicegod sees a failed handshake → EXCLUDED.
3. The plugin calls `plugin.Serve` (via `enginesdk.Serve`); go-plugin
   negotiates a local socket and prints the handshake line.
4. voicegod dials gRPC on the negotiated socket and calls `GetInfo`,
   `ListLanguages`, `ListVoices`, `Validate` — the cascade. Results are
   cached for the plugin's process lifetime.

---

## 4. Error model — gRPC status → SSIP reply (SPEC_V2 §1.6)

The host's gRPC consumer is `internal/dispatch/triple.go`
(`streamChunks` + `classifyStreamErr`); the gRPC status extraction is
in `internal/dispatch/synth_grpc.go`. The mapping the dispatcher
applies:

| gRPC condition (Layer 2) | gRPC status | SSIP reply (Layer 1) |
|---|---|---|
| Stream context cancelled (host STOP/CANCEL) | `CANCELLED` | `703 EVENT CANCELLED` (no error) |
| Synth internal failure (engine lib returned error) | `INTERNAL` | post-admission failure: `703 CANCELED` event on text sessions; `502-<id>` / `502 ERR INTERNAL` on binary framing |
| Bad request the engine rejects (unknown voice slipped past host validation) | `INVALID_ARGUMENT` | same post-admission delivery (`703 CANCELED` on text; `502 ERR INTERNAL` on binary; input was host-validated, so reaching here is a host bug) |
| Plugin process dead / connection lost | `UNAVAILABLE` (or go-plugin "exited") | same post-admission delivery (`703 CANCELED` on text; id-carrying `502 ERR INTERNAL` on binary); supervisor marks CRASHED + restart |
| RPC deadline exceeded (engine wedged) | `DEADLINE_EXCEEDED` | same post-admission delivery (`703 CANCELED` on text; id-carrying `502 ERR INTERNAL` on binary) |
| SPEAK routed to a DEAD engine (refused before any gRPC call) | n/a — no call made | same post-admission delivery with the additive v2 code (`703 CANCELED` on text; id-carrying `503-<id>` / `503 ERR ENGINE_DEAD` on binary, D-V2-5) |
| `Validate` fails at boot | `FAILED_PRECONDITION` or `valid=false` | n/a at request time; engine excluded per cascade policy |

Every row after the cancel row is post-admission: `225 OK MESSAGE QUEUED` is
already on the wire. Text sessions therefore emit a terminal `703 CANCELED`
event for the message id (a bare unsolicited 5xx would desynchronise stock
libspeechd clients); binary-framing sessions preserve the id-carrying 5xx.
Pre-admission `Enqueue` failures are different: no `225` and no 7xx event are
sent; the command gets a synchronous single-line `502 ERR QUEUE FULL` /
`502 ERR SERVER SHUTTING DOWN` / `502 ERR INTERNAL` in both text and binary
framing.

Three SSIP codes carry this:

- **`703 EVENT CANCELLED`** — clean stop, no error.
  `internal/ssip/codes.go::CodeEventCancelled`.
- **`502 ERR INTERNAL`** — the catch-all for transient/internal Layer-2
  failure. Post-admission on text sessions it is delivered as `703 CANCELED`;
  on binary framing and for pre-admission enqueue failures the `502` reaches
  the wire. `internal/ssip/codes.go::CodeErrInternal`.
- **`503 ERR ENGINE_DEAD`** — the ONE additive v2 wire code (D-V2-5).
  Permanent for the session: the engine stays dead until voicegod
  restarts; a retry will not help. Sits in the 5xx server-error band
  immediately after 502; a binary-framing client sees the id-carrying 5xx and
  text sessions see `703 CANCELED`, so it does not break the FROZEN-wire
  contract. `internal/ssip/codes.go::CodeErrEngineDead`.

Boundary: `503 ERR ENGINE_DEAD` is **permanent** — switch to another
engine. `502 ERR INTERNAL` is **transient** — a retry may succeed.
A `SET OUTPUT_MODULE <dead-engine>` still returns `216 OK` at SET time
(FROZEN); the failure surfaces at the subsequent SPEAK as the post-admission
`503` delivery above.

---

## 5. Streaming — gRPC server-stream

`Synthesize` is the only streaming RPC. The shape:

```
voicegod                                  plugin
  Synthesize(SynthRequest) ─────────────▶  (synth loop starts)
       ◀──────── AudioChunk{pcm,rate}     (chunk 1 — first-chunk latency clock stops)
       ◀──────── AudioChunk{mark}          (event chunk, interleaved)
       ◀──────── AudioChunk{pcm,rate}     (chunk 2)
       ◀──────── ... EOF                   (stream close = synthesis complete)
  sink.Drain → SSIP 702 END
```

Chunk sizing: ≈20 ms of audio per chunk (the SDK chunker default,
SPEC_V2 §2.2). First chunk emits as early as possible — the engine MUST
NOT buffer the whole utterance before sending.

Event chunks (`IndexMark`, `Progress`) may carry empty `pcm` and ride
in stream order with the PCM chunks. The host emits SSIP `700
INDEX_MARK <name>` for each `IndexMark`, AFTER the chunk's PCM was
handed to the sink (preserves causal ordering — `internal/dispatch/
triple.go`).

---

## 6. Backpressure — HTTP/2 flow control IS the streaming spine

(SPEC_V2 §2.5.)

There is no application-level credit scheme. HTTP/2 flow control is the
backpressure:

1. Host calls `stream.Recv()` for each chunk.
2. Host writes the chunk to its in-process sink (`sink.Write`), which
   blocks on a full backend buffer (FROZEN Phase 2 ALSA/JACK behaviour).
3. When the sink blocks, the host stops calling `Recv`.
4. HTTP/2 windows close; the engine's next `Send` blocks.
5. The engine's synth-loop back-pressures naturally — its callback or
   `Generate` loop blocks on the gRPC `Send`.

This chains sink → host → plugin with NO unbounded buffer anywhere. The
gRPC default initial window (64 KiB) holds tens of 20-ms chunks —
enough headroom so the engine is never starved while the host is
momentarily busy.

Tuning: if real-hw measurement (SPEC_V2 §10) shows starvation, raise the
window via gRPC options. The default has been adequate for all four
shipped engines.

---

## 7. Cancellation — two mechanisms (SPEC_V2 §2.3)

The host uses BOTH. They are not redundant.

```
SSIP STOP self  ─▶ dispatcher cancels the triple's in-flight ctx
                ─▶ if engine.caps.supports_cancel: send Cancel(utterance_id) (best-effort, deadline-bounded)
                ─▶ cancel the Synthesize stream context (guaranteed stop)
                ─▶ drain/flush sink; emit SSIP 703 EVENT CANCELLED
```

`Cancel(utterance_id)` is best-effort and deadline-bounded — a hung
plugin must not delay the guaranteed stream-context cancel. If `Cancel`
errors or times out, the stream-context cancel still fires; the stop is
never blocked on the engine.

The host generates `utterance_id` per in-flight SPEAK in
`internal/dispatch/synth_grpc.go::utteranceID`:
`"u-<clientID>-<msgID>"`. Unique while the synth is in flight.

---

## 8. Cross-references

| Topic | File |
|---|---|
| Canonical proto | `pkg/api/engine/v1/engine.proto` |
| Wire spec (load-bearing) | `docs/SPEC_V2.md` §1–§7 |
| Engine-impl view | `docs/ENGINE_CONTRACT.md` |
| SDK view | `docs/PLUGIN_SDK.md` |
| SSIP wire (Layer 1) | `SSIP_VERBS.md`, `BINARY_SSIP.md` (repo root) |
| Transports (Layer 1) | `TRANSPORTS.md` (repo root) |
| mTLS (Layer 1) | `MTLS_SETUP.md` (repo root) |
| Host-side gRPC consumer | `internal/dispatch/triple.go`, `internal/dispatch/synth_grpc.go` |
| SSIP code definitions | `internal/ssip/codes.go` |
| go-plugin binding | `pkg/api/engine/v1/goplugin.go`, `pkg/api/engine/v1/version.go` |
