# IPC Protocol (voicego v2 Layer 2)

The gRPC wire contract between `voicegod` (gRPC CLIENT) and each
`voicego-engine-<name>` plugin (gRPC SERVER), spoken over
`hashicorp/go-plugin`. This is voicego v2's Layer 2; Layer 1 (SSIP) is
unchanged (`SSIP_VERBS.md`, `TRANSPORTS.md`, `BINARY_SSIP.md`,
`MTLS_SETUP.md`).

This doc summarises the protocol mechanically. The canonical, source-of-
truth files are:

- `pkg/api/engine/v1/engine.proto` — the proto definition (protocol MAJOR 1,
  MINOR 3)
- `pkg/api/engine/v1/version.go` — handshake constants + protocol versions
- `pkg/api/engine/v1/goplugin.go` — the go-plugin binding
- `internal/dispatch/synth_grpc.go` + `internal/dispatch/triple.go` — the
  host-side gRPC consumer + error mapping
- `docs/SPEC_V2.md` — the load-bearing wire spec
- `docs/PLUGIN_CONTRACT.md` — the normative third-party plugin contract
  (ADR-0007)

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
| `ListLanguages` | unary | — | BCP-47 codes. Called once at spawn cascade. |
| `ListVoices` | unary | — | voice list per language (`""` = all). Called once at spawn cascade. |
| `Validate` | unary | — | cascade check at spawn (eager boot or first lazy spawn). |
| `Synthesize` | server-stream | YES | per-SPEAK PCM + interleaved events, plus one eager-boot warmup (discarded). The hot path. |
| `Cancel` | unary | — | cooperative cancel of an in-flight utterance (called only when the plugin advertises `supports_cancel=true`; best-effort 500 ms fire-and-forget). |
| `Shutdown` | unary | — | release the synth lib at voicegod shutdown (3 s bounded). |

### Message shapes — what carries the load

(Field numbers + semantics are fixed by `engine.proto`; this is the
narrative.)

- `EngineInfo` carries identity (`name`, `plugin_version`, `library_version`),
  versions (`protocol_version`, `protocol_minor`, `sdk_version`), behavioural
  bits (`Capabilities`), the engine's `default_format` (PCM rate/channels/
  format the engine defaults to when a voice does not override), and (minor ≥ 3)
  optional `default_punctuation` (canonical `none|some|most|all`; empty =
  unspecified/engine default). It does NOT carry param bounds — wire-to-native
  param mapping is plugin-internal by D-V2-1.
- `Capabilities` is 11 booleans + a `SharingMode` enum: `supports_cancel`,
  `supports_index_marks`, `supports_ssml`, `supports_progress`,
  `reentrant_synthesis`, `sharing_mode = {SHARED, PER_CLIENT}`, plus the
  ProtocolMinor 2 support bits `supports_punctuation`, `supports_cap_let_recogn`,
  `supports_pitch_range`, `supports_voice_type`, `supports_spelling`. Since
  v2.4 (contract 1.3) the host enforces capabilities normatively (regardless of
  protocol minor): `supports_cancel=false` means no `Cancel` RPC;
  `supports_ssml=false` strips markup host-side and sets `ssml=false`;
  `supports_spelling=false` clears `spelling`; `supports_index_marks=false` /
  `supports_progress=false` drop those events; unknown/lazy
  `supports_voice_type` resolves conservatively false; `reentrant_synthesis=true`
  is logged once and synthesis stays serialised (deferred concurrency).
  `supports_punctuation`, `supports_cap_let_recogn`, `supports_pitch_range` and
  `sharing_mode` remain advisory. Full table: `docs/PLUGIN_CONTRACT.md` §1.2
  rule 7.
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
- **Strict v1.2 PCM payload (ADR-0007 §2.5):** a non-empty `pcm` chunk must
  carry `format` in `{PCM_S16LE, PCM_F32LE}`, `channels == 1` (mono),
  `sample_rate > 0`, and a frame-aligned length (multiple of 2 or 4 bytes).
  One `Synthesize` call keeps `(sample_rate, channels, format)` constant;
  event-only chunks may carry zero format fields. Unknown enum values are
  never coerced to S16LE; the host validates before touching the sink and
  treats violations as post-admission failures (table in §4).
- `CancelRequest{utterance_id}` / `CancelResult{accepted}` — best-effort,
  500 ms deadline-bounded cancel, sent only when the plugin advertises
  `supports_cancel=true`. When `supports_cancel=false` the host never calls
  `Cancel`; `accepted` is advisory and unknown, finished or already-cancelled
  IDs return `false`. A hung plugin must NOT delay the host's guaranteed
  stream-context cancel.

### Protocol-version fields and compatibility policy

Two version axes (SPEC_V2 §4.4, ADR-0007 §2.1–2.2):

1. **Transport-level `ProtocolVersion`** — a single integer go-plugin
   understands. `pkg/api/engine/v1/version.go` pins it to
   `ProtocolVersion = 1` (the contract MAJOR). go-plugin refuses to
   connect across a mismatched major BEFORE any RPC.
2. **Application-level `protocol_version` / `protocol_minor`** carried in
   `EngineInfo`. `protocol_version` MUST equal the host's expected major
   (redundant with #1 but explicit and loggable). `protocol_minor` is the
   additive feature level; **effective minor = min(host, plugin)**. A
   newer plugin talking to an older host is fine (host ignores unknown
   fields). An older plugin talking to a newer host is fine (host withholds
   fields above the plugin's minor and degrades).

Negotiation rules:

- The host must report a valid `EngineInfo.name` equal to the binary suffix
  `voicego-engine-<name>` (exact, case-sensitive) and `default_format` in
  `{PCM_S16LE, PCM_F32LE}`; violations exclude the engine.
- A raw plugin that omits **both** version fields (0/0) is treated as protocol
  1.0 (minor 0) — degraded, not rejected. Any MAJOR other than 1 (or a
  partial/other zero) is rejected fail-loud per engine.
- Minor 2 request fields (`pitch_range`, `cap_let_recogn`, `voice_type`,
  `kind`) are withheld from plugins at effective minor < 2; `CHAR`/`KEY`
  `"space"` is restored to the literal `space` token. Explicitly requested
  unavailable values log one WARN per `(engine, feature)`.
- `EngineInfo.default_punctuation` (field 11, MINOR 3) is ignored from plugins
  reporting minor < 3; the host exposes it to `GET PUNCTUATION` only when
  minor ≥ 3 and the token is canonical. Capability enforcement applies
  regardless of protocol minor (truthful caps are required).
- Minor > host minor is supported under the additive-only rule (host ignores
  unknown fields/enum values/capability bits). Adding a required-by-wire field
  or changing an existing field's meaning requires a new MAJOR (new proto
  package `voicego.engine.v2`, new cookie, new protocol major; v1 plugins
  rejected, never misinterpreted).
- `sdk_version` is diagnostic only (empty is valid; non-semver logs one WARN,
  never rejected). `pkg/sdk/engine/adapt.go` auto-fills `protocol_version`,
  `protocol_minor` (= 3), and `sdk_version` (= `1.3.0`) if your `Info()`
  returns them zero — an explicit non-zero value is preserved.

Full tables: `docs/PLUGIN_CONTRACT.md` §1.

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
Engine plugins are trusted native code running as the daemon's user: there
is **no sandbox** (no seccomp, namespaces, UID split or capability drop) in
v2.2, and `VOICEGO_PLUGIN_CONFIG` is not a secret.

The dispense key is fixed: `PluginName = "engine"` (one plugin kind per
binary). gRPC mode is forced via `AllowedProtocols = [ProtocolGRPC]`
because the streaming `Synthesize` is gRPC-only (`net/rpc` cannot stream
PCM).

**Discovery, permissions and config:**

- Search order (first match by `<name>` wins): `[engines].plugin_dir` if set,
  then `$XDG_DATA_HOME/voicego/plugins` (fallback
  `$HOME/.local/share/voicego/plugins`; skipped when no usable `HOME`),
  then `/usr/local/libexec/voicego`, then `/usr/libexec/voicego`.
- A candidate's resolved binary **and** its resolved parent directory must
  not be group- or world-writable (`mode & 0o022 == 0`); otherwise it is
  excluded (ERROR in `--lint`). Same-name duplicates within one directory are
  fatal (`ErrDuplicateInDir`); cross-directory collisions are shadowing (first
  wins, WARN).
- Only explicitly enabled `[[engines.engine]]` entries are spawned; discovered
  unconfigured binaries are never executed automatically.
- `[[engines.engine]].config` is optional. When non-empty the host passes its
  path in `VOICEGO_PLUGIN_CONFIG`; when empty the host omits the variable
  entirely (the plugin uses built-in defaults or fails its own init/Validate).
  The host never opens the file.

**Spawn sequence:**

1. voicegod's supervisor (`internal/plugin/`) chooses the engine binary from
   the search path and spawns it with a sanitized environment: systemd
   activation/notify variables, `VOICEGO_DAEMONIZED`, host `PLUGIN_*`, every
   `VOICEGO_ENGINE_*` (including `VOICEGO_ENGINE_STANDALONE`, so a dev-mode
   variable in the daemon's shell cannot leak), the magic cookie and
   `VOICEGO_PLUGIN_CONFIG` are stripped, then the cookie and (only when
   configured) `VOICEGO_PLUGIN_CONFIG=<path>` are added. `HOME`, `PATH`,
   `TMPDIR`, locale, `XDG_*`, model/data and audio environment are preserved.
   `SkipHostEnv=true` prevents go-plugin from re-appending the raw host env.
   The go-plugin socket lives in the per-daemon `0700` runtime directory; the
   plugin never receives the daemon's SSIP listener fd.
2. The plugin reads `VOICEGO_PLUGIN_CONFIG` (if set), parses its OWN config,
   initialises its synth lib. An init failure makes the process exit
   BEFORE `Serve` — voicegod sees a failed handshake → EXCLUDED (or
   boot-fatal under `validate = "strict"`).
3. The plugin calls `plugin.Serve` (via `enginesdk.Serve`); go-plugin
   negotiates a local socket and prints the handshake line.
4. voicegod dials gRPC on the negotiated socket and calls `GetInfo`,
   `ListLanguages`, `ListVoices`, `Validate` — the cascade, under a 30 s
   handshake budget. Results are cached for the plugin's process lifetime.
5. After an eager engine reaches READY the host performs one warmup
   `Synthesize(Text="warmup", Voice="", UtteranceId="warmup-<name>")` and
   discards the PCM (WARN on failure, engine stays READY). Respawned engines
   are not re-warmed.
6. Post-READY recovery (ADR-0014): an engine that exhausts the crash budget
   enters `DEAD` quarantine (last-known catalog retained; SPEAK fast-fails
   `503`/`703`). On cooldown expiry the manager runs an inline probe — the same
   spawn + cascade with a fresh go-plugin client and spawn fence, **no warmup**
   — while public state stays `DEAD`. Probe success atomically replaces the
   catalog and returns to READY; failures re-quarantine on the bounded
   exponential cooldown until `recovery_max_attempts` reach terminal `DEAD`.
   `KickSpawn`/`RestartOnWedge` are no-ops while `DEAD`/`EXCLUDED`; only the
   manager timer owns recovery.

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
| Bad request the engine rejects (unknown voice slipped past host validation) | `INVALID_ARGUMENT` | same post-admission delivery (`703 CANCELED` on text; `502 ERR INTERNAL` on binary) |
| Unknown PCM format enum, non-mono channels, zero sample rate, misaligned PCM length or mid-utterance format change | n/a — host data validation before the sink | same post-admission delivery (`703 CANCELED` on text; id-carrying `502 ERR INTERNAL` on binary); cause logged, no sink write |
| Plugin process dead / connection lost | `UNAVAILABLE` (or go-plugin "exited") | same post-admission delivery (`703 CANCELED` on text; id-carrying `502 ERR INTERNAL` on binary); supervisor marks CRASHED + restart |
| RPC deadline exceeded (engine wedged) | `DEADLINE_EXCEEDED` | same post-admission delivery (`703 CANCELED` on text; id-carrying `502 ERR INTERNAL` on binary) |
| SPEAK routed to a DEAD engine (refused before any gRPC call, including during recovery quarantine/probe) | n/a — no call made | same post-admission delivery with the additive v2 code (`703 CANCELED` on text; id-carrying `503-<id>` / `503 ERR ENGINE_DEAD` on binary, D-V2-5) |
| Host first-chunk (12 s) or inter-chunk (3 s) watchdog timeout | stream cancelled | post-admission failure as `DEADLINE_EXCEEDED`; engine wedge failure, restart requested, `Cancel` sent best-effort only when `supports_cancel=true`; suspended while host playback is paused |
| `Validate` fails at handshake | `FAILED_PRECONDITION` or `valid=false` | n/a at request time; engine excluded per cascade policy (`strict` boot-fatal for eager) |

The engine-side SDK truncates error messages to ≤ 1024 bytes and maps
`context.Canceled`/`context.DeadlineExceeded` to the corresponding gRPC codes;
existing status errors are preserved. `Cancel` is best-effort with a 500 ms
host timeout (sent only when `supports_cancel=true`) and never fails the original
request; `Shutdown` is bounded (3 s)
and the process is killed via the ADR-0003 budget if it does not return.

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
  The engine is not routable while DEAD. Since v2.4 (ADR-0014) a post-READY
  `DEAD` is recoverable: the host runs bounded cooldown probes and may return
  the engine to READY without a daemon restart, so a later SPEAK may succeed;
  terminal `DEAD` (`recovery_cooldown = "0s"` or the probe budget exhausted)
  lasts until voicegod restarts. Sits in the 5xx server-error band
  immediately after 502; a binary-framing client sees the id-carrying 5xx and
  text sessions see `703 CANCELED`, so it does not break the FROZEN-wire
  contract. `internal/ssip/codes.go::CodeErrEngineDead`.

Boundary: `503 ERR ENGINE_DEAD` means that engine is unavailable for this
request — switch to another engine, or retry after a recoverable engine
recovers (terminal DEAD lasts until daemon restart). `502 ERR INTERNAL` is
**transient** — a retry may succeed.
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
SPEC_V2 §2.2). The first PCM chunk emits immediately on the first non-empty
`WritePCM` (even if smaller than target) — the engine MUST NOT buffer the
whole utterance before sending. Leading events do not delay it.

PCM payloads obey the strict v1.2 (MINOR 2) rules (§2): mono S16LE or F32LE with a
positive rate, frame-aligned length and one constant format per call. The
host rejects malformed chunks before the sink; the SDK rejects them before the
wire.

Event chunks (`IndexMark`, `Progress`) may carry empty `pcm` and ride
in stream order with the PCM chunks. The host emits SSIP `700
INDEX_MARK <name>` for each `IndexMark`, AFTER the chunk's PCM was
handed to the sink (preserves causal ordering — `internal/dispatch/
triple.go`). `Progress` is host observability only (no SSIP wire code).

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

**Pause interaction (ADR-0008).** Real SSIP `PAUSE`/`RESUME` is host-side and
requires no proto/SDK/engine change: the worker stops reading `recvCh`, HTTP/2
flow control stalls the engine's `Send`, and the stream context stays alive
(health checks continue). The inter-chunk watchdog is stopped and reset to the
full deadline on resume; a pause before the first chunk aborts the attempt
(best-effort plugin `Cancel` with the old attempt ID when `supports_cancel=true`)
and retries after resume with a new attempt-unique utterance ID. DO NOT treat backpressure as cancellation.

---

## 7. Cancellation — two mechanisms (SPEC_V2 §2.3, ADR-0007 §2.2)

The host uses BOTH. They are not redundant.

```
SSIP STOP self  ─▶ dispatcher cancels the triple's in-flight ctx
                ─▶ cancel the Synthesize stream context (guaranteed stop)
                   and send Cancel(utterance_id) (best-effort, 500 ms
                   fire-and-forget, only when supports_cancel=true;
                   concurrent/independent)
                ─▶ drain/flush sink; emit SSIP 703 EVENT CANCELLED
```

`Cancel(utterance_id)` is best-effort and deadline-bounded — a hung
plugin must not delay the guaranteed stream-context cancel. If `Cancel`
errors or times out, the stream-context cancel still fires; the stop is
never blocked on the engine. The host calls `Cancel` **only** when the engine
advertises `Capabilities.supports_cancel=true`; when false the Cancel RPC is
never sent and stream-context cancellation is the sole (guaranteed) stop.
Every plugin must still react to stream-context cancellation promptly, and a
plugin advertising `supports_cancel=true` must answer `Cancel` safely
(`accepted=false` for unknown, finished or already-cancelled IDs) and guard
against interrupting a later utterance. `Cancel` is also sent on a pre-begin
pause-abort (old attempt ID) and best-effort on stream failure/wedge, subject
to the same capability gate.

The host generates an attempt-unique `utterance_id` per `Synthesize` attempt
in `internal/dispatch/synth_grpc.go::utteranceID`:
`"u-<clientID>-<msgID>-<attempt>"`. The same ID is used for that stream and
its matching `Cancel`, so a late Cancel for an abandoned attempt can never
match a resumed retry or later segment. IDs are opaque to plugins.

---

## 8. Cross-references

| Topic | File |
|---|---|
| Canonical proto | `pkg/api/engine/v1/engine.proto` |
| Normative plugin contract | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) |
| Developer guide | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| Wire spec (load-bearing) | `docs/SPEC_V2.md` §1–§7 |
| Engine-impl view | `docs/ENGINE_CONTRACT.md` |
| SDK view | `docs/PLUGIN_SDK.md` |
| SSIP wire (Layer 1) | `SSIP_VERBS.md`, `BINARY_SSIP.md` (repo root) |
| Transports (Layer 1) | `TRANSPORTS.md` (repo root) |
| mTLS (Layer 1) | `MTLS_SETUP.md` (repo root) |
| Host-side gRPC consumer | `internal/dispatch/triple.go`, `internal/dispatch/synth_grpc.go` |
| SSIP code definitions | `internal/ssip/codes.go` |
| go-plugin binding | `pkg/api/engine/v1/goplugin.go`, `pkg/api/engine/v1/version.go` |
