# Engine Contract (voicego v2)

How to write a new voicego engine plugin. This is the implementer-facing
overview; the **normative** public contract for third-party engines is
[`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) (protocol MAJOR 1 / MINOR 3 frozen,
compatibility, error taxonomy, trust model) and the practical build guide is
[`PLUGIN_DEV.md`](PLUGIN_DEV.md). This document is the companion to
`SPEC_V2.md` §1–§4 (the wire spec) and `PLUGIN_SDK.md` (the Go SDK that does
the boilerplate for you). The four shipped plugins are the reference
implementations; this doc names the pattern each one demonstrates.

The contract is `pkg/api/engine/v1/engine.proto`. Read it. This document does
NOT restate every field — it says how to USE them.

---

## 1. What an engine plugin IS

A `voicego-engine-<name>` binary that:

1. Speaks the gRPC `EngineService` contract from
   `pkg/api/engine/v1/engine.proto` over `hashicorp/go-plugin`.
2. Validates the magic-cookie handshake (single-sourced from
   `pkg/api/engine/v1/version.go`: `MagicCookieKey=VOICEGO_ENGINE_PLUGIN`,
   `MagicCookieValue=voicego-engine-v1-9f3c7a21`).
3. Reads its OWN config from the path in env var `VOICEGO_PLUGIN_CONFIG`
   BEFORE completing the handshake (SPEC_V2 §4.6, D-V2-4) when the operator
   set `[[engines.engine]].config`. The config entry is optional: when it is
   empty the host omits `VOICEGO_PLUGIN_CONFIG` and the plugin uses built-in
   defaults. `voicegod` never parses this file.
4. Is discovered on the ordered search path: optional `[engines].plugin_dir`
   (prepended), per-user `$XDG_DATA_HOME/voicego/plugins` (fallback
   `$HOME/.local/share/voicego/plugins`), `/usr/local/libexec/voicego`, then
   `/usr/libexec/voicego`. `EngineInfo.Name` must equal the binary suffix
   `voicego-engine-<name>` (charset `[A-Za-z0-9][A-Za-z0-9._-]*`).

The binary and its resolved parent directory must not be group- or
world-writable (`mode & 0o022 == 0`); unsafe candidates are excluded at boot
and are an ERROR in `voicegod --lint`. Only explicitly enabled
`[[engines.engine]]` entries are spawned; discovered unconfigured binaries are
never executed automatically.

Trust model: engine plugins are trusted native code running as the daemon's
user. There is no sandbox in v2.2; the magic cookie is a handshake guard, not
authentication. See `PLUGIN_CONTRACT.md` §5.

`voicegod` links no TTS library. The plugin binary is the only thing that
links the synthesis lib. `make verify-ldd` enforces this — adding a new engine
adds one more row to the ldd matrix; voicegod's row stays zero.

The host also appends the engine logging environment contract
(`VOICEGO_PLUGIN_LOG_LEVEL` / `VOICEGO_PLUGIN_LOG_FORMAT`) after stripping any
ambient values; see §8c.

---

## 2. The seven RPCs

`EngineService` from `pkg/api/engine/v1/engine.proto` — voicegod is the gRPC
client; the plugin is the server.

| RPC | When voicegod calls it | What the plugin returns |
|---|---|---|
| `GetInfo` | Once, at handshake (cached) | `EngineInfo` — identity, versions, capabilities, default PCM format |
| `ListLanguages` | Once, at boot cascade (cached) | BCP-47 language codes the engine supports |
| `ListVoices` | Once per language at boot cascade (cached) | Per-language voice list (scan-authoritative) |
| `Validate` | Once at spawn cascade (eager boot or first lazy spawn) | `valid=true/false` + reason — confirms the engine can actually synthesize |
| `Synthesize` | Per SPEAK plus one eager-boot warmup (discarded) | Stream of `AudioChunk` until EOF or non-OK status |
| `Cancel` | Best-effort (500 ms fire-and-forget) on STOP/CANCEL, pre-begin pause-abort, and stream failure — **only when `supports_cancel=true`** (v2.4) | `accepted=true/false` (advisory) |
| `Shutdown` | Once at voicegod shutdown (3 s bounded) | Empty; release the synth lib (`espeak_Terminate`, free onnx session, etc.) |

The catalog RPCs (`GetInfo`, `ListLanguages`, `ListVoices`, `Validate`) are
called ONCE at spawn and cached for the plugin's process lifetime
(SPEC_V2 §7.6). Don't make them expensive — they run before the engine serves
any synth. An eager engine then receives one warmup `Synthesize(Text="warmup",
Voice="")` whose PCM is discarded; a warmup failure logs WARN and leaves the
engine READY, so the plugin must tolerate it. Respawned engines are not
re-warmed.

---

## 3. The wire scale `-100..+100` (D-V2-1)

`SynthRequest.rate / pitch / volume` are the SSIP wire scale `-100..+100`,
with `0` the engine default. `voicegod` forwards these verbatim — no clamping,
no scaling, no conversion. The plugin owns the mapping to its library's
native units (SPEC_V2 §1.7, D-V2-1).

The four shipped plugins each demonstrate this differently — pick the
template closest to your library:

- **`espeak-ng`** (`cmd/voicego-engine-espeak-ng/params.go`): rate maps to
  espeak-ng's WPM curve; pitch and volume map to espeak's
  `espeak_PARAMETER` ranges via `espeak_SetParameter` before `espeak_Synth`.
  (Per-request punctuation/capitals/pitch-range/voice-type from ProtocolMinor 2
  are applied similarly, cached and changed only when the effective value
  changes; see §8b.)
- **`rhvoice`** (`cmd/voicego-engine-rhvoice/params.go`): rate/pitch/volume
  ride the per-message `synth_params` struct passed to `RHVoice_speak_text` —
  no global setter, no cost to override per utterance.
- **`piper`** (`cmd/voicego-engine-piper/params.go`): rate maps symmetrically
  linear onto sherpa's `speed` parameter (`-100 → 0.5`, `0 → 1.0`,
  `+100 → 2.0`). Pitch and volume are **not supported** by VITS — accepted
  as no-ops with a one-time-per-process WARN if non-zero.
- **`classic-espeak`** (`cmd/voicego-engine-espeak/prosody.go`): pitch and
  volume map via inline SSML `<prosody>` tags wrapped around the text, because
  the classic `espeak_SetParameter` path is expensive on libespeak 1.48 — the
  prosody route is cheaper per utterance. Pitch range is applied via
  `espeak_SetParameter(espeakRANGE)` only when the mapped value changes (§8b).

The pattern: figure out where your library's "default" is, map `0` to it, and
clamp the extremes to whatever the library accepts. Never return an error
for an out-of-range wire value — clamp and proceed.

---

## 4. `AudioChunk` shape — per-chunk rate is authoritative (Variant C)

Every `AudioChunk` carries its own `sample_rate`, `channels`, and `format`.
This is the load-bearing v2 change: voicegod's sink reads the per-chunk rate
and resamples to the device rate (SPEC_V2 §2.1). The plugin streams its
NATIVE rate; it does NOT pre-resample.

Why this matters: engines have different native rates (espeak-ng 22050,
rhvoice 24000, piper 16000/22050 per voice). A pinned-format sink rejects
the mismatch; Variant C accepts it because the rate metadata rides the
PCM. The piper plugin's per-voice rate discovery (`tts.SampleRate()`
read from the loaded VITS handle) is the cleanest demonstration of why
this matters — switching between two piper voices switches the rate
mid-session without the sink reopening.

A chunk MAY carry PCM, OR an event (`IndexMark` / `Progress`) in the
`oneof event`, OR both. Order is causal: a mark in stream position N
arrives after the chunk(s) carrying the PCM up to position N. voicegod
emits SSIP `700 INDEX_MARK <name>` for each `IndexMark` in stream order,
AFTER the chunk's PCM was handed to the sink (`internal/dispatch/triple.go`
`streamChunks`). Since v2.4 the host drops `IndexMark`/`Progress` events when
the plugin advertises `supports_index_marks=false` / `supports_progress=false`
(§8b).

**Strict v1.2 PCM rules (ADR-0007 §2.5).** A non-empty PCM chunk MUST carry
`format` in `{PCM_S16LE, PCM_F32LE}`, `channels == 1` (mono only; stereo is out
of contract), `sample_rate > 0`, and a frame-aligned length (a multiple of 2
bytes for S16LE or 4 for F32LE). One `Synthesize` call emits one constant
`(sample_rate, channels, format)`; a mid-utterance change is a synth failure.
Event-only chunks (`len(pcm) == 0`) may carry zero format fields. Unknown enum
values are never coerced to S16LE. The host validates every chunk before the
sink (post-admission failure: text `703`, binary id-carrying `502`), and the
SDK rejects invalid writes and mid-utterance changes before the wire. ALSA and
JACK accept mono S16LE and mono F32LE; in v1.2 they normalise F32LE to their
internal S16LE pipeline (NaN/Inf → 0, clamp, round, no dithering), so `achieved`
remains the device S16LE format. Host prewarm opens at the default engine's
advertised `DefaultFormat` (S16LE or F32LE) when mono; only unknown/non-mono
formats skip prewarm.

---

## 5. Backpressure — gRPC/HTTP-2 flow control does it (SPEC_V2 §2.5)

You do NOT implement an application-level credit scheme. HTTP/2 flow control
naturally throttles the engine: when the host's sink blocks on a full
backend buffer, the host stops calling `Recv`, the HTTP/2 window closes, and
the engine's next `Send` blocks. That blocking propagates back through
whatever your plugin uses to bridge the native synth callback into the gRPC
stream.

Each reference plugin implements this:

- `espeak-ng` (`cmd/voicego-engine-espeak-ng/engine.go`): the synth callback
  pushes into a C SPSC ringbuffer; the Synthesize goroutine drains it and
  calls `sink.WritePCM` (which calls gRPC `Send`). When `Send` blocks under
  HTTP/2 backpressure, the drain stalls, the ringbuffer fills, the
  ringbuffer's blocking write blocks `espeak`'s worker thread.
- `rhvoice` (`cmd/voicego-engine-rhvoice/engine.go`): identical topology
  (`play_speech` callback → ringbuffer → drain → gRPC Send).
- `piper` (`cmd/voicego-engine-piper/engine.go`): sherpa's
  `GenerateWithCallback` runs the per-segment callback SYNCHRONOUSLY on the
  calling goroutine. The serializer drives `Generate` directly; backpressure
  on `Send` blocks the callback's return; sherpa stalls until the next
  segment.
- `classic-espeak` (`cmd/voicego-engine-espeak/engine.go`): same ringbuffer
  pattern as espeak-ng.

The shape varies (synchronous-callback vs worker-thread-callback); the
mechanism is identical — HTTP/2 windows are the throttle.

---

## 6. Cancellation — two mechanisms, both required (SPEC_V2 §2.3)

1. **Stream context cancel (always honoured).** The host cancels the gRPC
   call's `context.Context`. Every plugin MUST react — return from
   `Synthesize` promptly when `ctx.Err() != nil`. This is the host's
   guaranteed stop; it does not require `Capabilities.SupportsCancel`.

2. **`Cancel(utterance_id)` RPC (gated by `supports_cancel`, best-effort).**
   Since v2.4 the host issues `Cancel(utterance_id)` fire-and-forget with a
   500 ms timeout on STOP/CANCEL, on a pre-begin pause-abort, and best-effort
   on stream failure/wedge **only when `Capabilities.SupportsCancel = true`**.
   When the bit is false the host never calls `Cancel`; stream-context
   cancellation (mechanism 1) is the sole stop. `Cancel` is still a required
   RPC in the service definition: a plugin advertising `true` (e.g. native
   cancels `espeak_Cancel`, `RHVoice_cancel`) must answer safely, returning
   `accepted=false` for an unknown, finished or already-cancelled utterance.
   A plugin advertising `false` must still honour stream-context cancellation
   promptly.

Utterance IDs are opaque, attempt-unique host strings
(`u-<client>-<msg>-<attempt>`); the same ID is used for a `Synthesize` call
and its matching `Cancel`. Do not parse them or assume reuse.

**Generation guard.** Every shipped plugin guards `Cancel` against a stale
utterance: a Cancel arriving AFTER the synth has already completed for that
utterance MUST be a no-op, returning `accepted=false`. Otherwise a late
Cancel can interrupt a SUBSEQUENT synth on the same engine. Read the
serializer + `genCount` pattern in `cmd/voicego-engine-rhvoice/engine.go`
or `cmd/voicego-engine-piper/engine.go`.

The SDK's `Adapt` maps `context.Canceled` → gRPC `Canceled` and
`context.DeadlineExceeded` → `DeadlineExceeded`, preserves existing status
errors and truncates error messages to ≤ 1024 bytes. The host maps a
`Canceled` status (or local cancellation) to terminal `703`; any other status
is a post-admission failure (text `703`, binary id-carrying `502`).

---

## 7. Reentrancy — the SDK does NOT serialise (SPEC_V2 §1.3, §3)

`Capabilities.ReentrantSynthesis`:

- `true` — your engine declares it is safe under concurrent `Synthesize`
  streams. **Concurrency is deferred in v2.4:** the host still serialises
  `Synthesize` per engine through its engine gate and logs one INFO per
  engine; do not assume concurrency is ever delivered.
- `false` — your engine is process-shared (typical for a library with
  global state: `libespeak`, `libespeak-ng`). The host serializes
  `Synthesize` per engine; a non-reentrant plugin is always safe.

But: even when `ReentrantSynthesis=false`, **the SDK does NOT serialise
inside the plugin process**. Adapt() simply forwards each gRPC call to your
impl's `Synthesize`. Concurrent control-plane calls (`GetInfo`,
`ListLanguages`) may still arrive. You are responsible for any in-process
serialisation: every shipped non-reentrant plugin runs a single serializer
goroutine that owns the native handle for the engine's lifetime
(`cmd/voicego-engine-espeak-ng/engine.go` is the model; `rhvoice`, `classic
espeak`, `piper` all mirror it).

`SharingMode`:

- `SHARING_SHARED` — one handle, per-request inference context. All four
  shipped engines use this.
- `SHARING_PER_CLIENT` — clone per concurrent client. Reserved for engines
  that genuinely cannot share; none of the four shipped engines use it.

---

## 8. The catalog — built once at init, lock-free thereafter

`ListLanguages` and `ListVoices` are called ONCE at boot (SPEC_V2 §7.6 —
catalogs are static post-handshake). The host caches the result for the
plugin's process lifetime. Therefore:

- Build the catalog ONCE at plugin init (after reading
  `VOICEGO_PLUGIN_CONFIG`), keyed by your wire voice name and language code.
- Make it read-only thereafter; no locks on the catalog access path.
- The four shipped plugins all use this pattern. The piper plugin
  (`cmd/voicego-engine-piper/catalog.go`) is the most elaborate — it scans
  `models_path` for `.onnx`+`tokens.txt`+`espeak-ng-data/` bundles, reads
  `.onnx.json` for the language code, and builds an immutable map keyed by
  the `.onnx` filename stem (the wire voice id).

**Wire voice code = engine-local id.** It is what voicegod forwards in
`SynthRequest.voice`. Pick something stable: espeak-ng uses its 1.52 catalogue
display names (`English (America)`, `Russian`) and variant names (`Alex`),
with canonical BCP-47 language tags (`en-US`, `en-GB`, `ru`); piper uses the
`.onnx` filename stem (`en_US-amy-low`); rhvoice uses the per-voice display
name (`Aleksandr`, `Irina`); classic espeak uses ITS native names (`default`
for English, `russian` for Russian — NOT espeak-ng's display names).

**Catalog rules (v1.2/v1.3, enforced by `enginetest` and the public
`ValidateCatalog` helper).**
`EngineInfo.name` is `[A-Za-z0-9][A-Za-z0-9._-]*`, at most 64 bytes, equal to
the binary suffix. `ListLanguages` returns canonical non-empty BCP-47 tags,
unique after normalization (`pkg/api/types.NormalizeLanguageTag`);
`ListVoices` names are non-empty, unique per `(canonical language tag, exact
voice name)` (`NormalizeLanguageTag`; the same name may appear in different
languages) and contain no whitespace or control characters; voice `language`
matches a declared language
(`MatchLanguage`); `variant` has no control characters/tabs/newlines; `gender`
is `male`, `female` or empty; `sample_rate` is advisory.
`EngineInfo.default_voice` / `default_language` must exist in the plugin's own
catalog when non-empty. `EngineInfo.default_punctuation` (v1.3 / MINOR 3)
must be canonical `none|some|most|all` or empty (empty = unspecified / engine
default; the host ignores the field from plugins reporting minor < 3). Public
BCP-47 helpers live in `voicego/pkg/api/types`; plugins outside the repository
must not import `voicego/internal/types`. The host tolerates malformed catalog
entries at runtime (first-wins) and returns `none` for an invalid default
punctuation token; `voicegod --lint` (via `enginehost.LintCatalog`),
`enginetest` and `pkg/sdk/engine.ValidateCatalog` report violations.
`--lint` calls `ValidateCatalog` and checks canonical `default_punctuation`:
a missing `GetInfo` or plugin `default_voice`/`default_language` absent from
the catalog is an ERROR; other catalog violations (including an invalid
`default_punctuation`) are WARN.

**Error and trust summary.** Handshake/control-plane failures, a `Validate`
error or `valid=false`, a name mismatch or a protocol MAJOR mismatch exclude
the engine (boot-fatal under `validate = "strict"`). `Synthesize` errors and
PCM/data violations are post-admission failures: text sessions receive a
terminal `703 CANCELED` event, binary sessions an id-carrying `502 ERR
INTERNAL`; a SPEAK to a DEAD engine gets `503 ERR ENGINE_DEAD` on binary
framing. First-chunk (12 s) and inter-chunk (3 s) host watchdogs cancel and
restart a wedged engine; they are suspended while the host has paused playback
(ADR-0008). The full tables are in `PLUGIN_CONTRACT.md` §3.6. Plugins are
trusted native code with no sandbox; never put secrets in errors.

---

## 8b. ProtocolMinor 2/3 — per-request parameters, capabilities, default punctuation

`ProtocolMinor` is 3 (v2.4; SDK `1.3.0`). MINOR 2 added the per-request
parameter wave; MINOR 3 adds one additive `EngineInfo` field
(`default_punctuation`, field 11) and makes the capability bits normative.
The MINOR 2 additive request fields are:

- `SynthRequest.pitch_range` (11): SSIP wire `-100..100`, `0` = native default.
- `SynthRequest.cap_let_recogn` (12): `""` = plugin config default; else
  `none|spell|icon`.
- `SynthRequest.voice_type` (13): `""` = unset; else one of the 8 symbolic
  types (`male1..child_female`). Precedence in plugins: explicit `voice` >
  `voice_type` > language default > plugin default. The host skips its own
  voice-name substitution for `VOICE_TYPE` only when the plugin advertises
  minor >= 2 and `Caps.supports_voice_type`; otherwise the host applies the
  language/default voice tier. A plugin whose `voice_type` selector cannot
  resolve a matching voice falls back to the language default, then the plugin
  default (not an error). Legacy espeak `EE_NOT_FOUND` (2) classifies as
  `ErrVoiceNotFound`.
- `SynthRequest.kind` (14): `UTTERANCE_KIND_TEXT|CHAR|KEY|SOUND_ICON`.
- `Capabilities.supports_punctuation/cap_let_recogn/pitch_range/voice_type/
  spelling` (7..11): see the normative table below (`voice_type` and
  `spelling` are enforced by the host; `punctuation`/`cap_let_recogn`/
  `pitch_range` remain advisory per-request hints and the host never gates a
  `SET` on them).
- `EngineInfo.default_punctuation` (field 11, MINOR 3): canonical
  `none|some|most|all`, or empty for unspecified/engine default. `Adapt`
  preserves it and stamps `protocol_minor=3` when left zero. For SSIP
  `GET PUNCTUATION` before an explicit `SET`, the host projects the effective
  engine's cached value only when `protocol_minor >= 3` and the token is
  canonical; otherwise (minor < 3, lazy uncached engine, invalid token,
  EXCLUDED/unknown) it returns `none`. `SPEAK` still forwards
  `Punctuation=""` until an explicit SET (including explicit `none`, which
  wins over the plugin default), so the plugin's own TOML default applies;
  `GET` never marks the session punctuation as explicitly set. `voicegod`
  never parses plugin TOML. Shipped defaults: espeak-ng/espeak `none|some|all`
  (native `default` = unspecified), rhvoice `none|some|all` (native `default`
  → empty), piper empty, stub `none`. SSIP `SPEAK` text with invalid UTF-8 is
  rejected synchronously after `ReadData` and the empty-body check (`227 OK
  MESSAGE CANCELED`): canonical `501 ERR INVALID ENCODING`, legacy
  `412 ERR INVALID ENCODING`, session stays open, no message ID/`225`/events/
  enqueue.

Effective minor is `min(host, plugin)`. Fields 9 (`punctuation`) and 10
(`spelling`) exist since minor 1 and are always forwarded for wire
compatibility; older plugins ignore them. The host fills fields 11..14 only
when the plugin advertises minor >= 2 and withholds them otherwise, restoring
`CHAR`/`KEY "space"` to the literal `space` token for minor-1 plugins. For a
plugin at minor < 2 the host logs one WARN per (engine, dropped feature) when
the client explicitly requested a value: non-empty `punctuation` (including
`none`), `spelling=true`, non-zero `pitch_range`, non-empty `cap_let_recogn`
(including `none`), `voice_type`, or a non-`SPEAK` `kind`. `punctuation` is
`""` until the client issues `SET PUNCTUATION` so plugin TOML `punctuation` and
`capitals` remain operator defaults; an explicit SET including `none` overrides
them. Engine mode caches advance only after a successful setter call.

**Capability bits are normative host behavior since v2.4 (ADR-0014 §2.2,
`PLUGIN_CONTRACT.md` §1.2 rule 7).** After `EnsureReady`, the host snapshots
the cached catalog's bits for the segment; missing catalog/capability info
means all bits false (one WARN per engine), so lazy/uncached engines take the
conservative path on their first SPEAK (notably `supports_voice_type=false`
until the catalog is cached, with minor >= 2). Unknown bits are ignored.

| Bit | Host behavior when `false` | When `true` |
|---|---|---|
| `supports_cancel` | No `Cancel` RPC; stream-context cancel + gate release only | Fire-and-forget `Cancel` RPC (500 ms) |
| `supports_ssml` | Host strips markup (`pkg/api/ssml.Strip`), sets `SynthRequest.ssml=false`, WARN once | Forwarded unchanged |
| `supports_index_marks` | Host drops `IndexMark` events (no `700`), WARN once if emitted | `700` ordering unchanged |
| `supports_progress` | Host drops `Progress` events, WARN once if emitted | Host-side only |
| `supports_spelling` | Host clears `SynthRequest.spelling=false`; session `SET`/`GET` state unchanged, WARN once | Forwarded unchanged |
| `reentrant_synthesis` | Serialised via engine gate | Serialised anyway (deferred concurrency), INFO once |
| `supports_voice_type` | Host applies its voice-name substitution tier (still forwards `voice_type`) | Plugin resolves `VOICE_TYPE` (requires minor >= 2) |
| `supports_punctuation`, `supports_cap_let_recogn`, `supports_pitch_range` | Advisory per-request hints; fields forwarded, plugin ignores unsupported values | Same |
| `sharing_mode` | Advisory/future; host serialises one stream per engine | Same |

**v2.4 migration.** A plugin that advertised `supports_ssml=false` now
receives plain text with `ssml=false`; `supports_spelling=false` never sees
`spelling=true`; a plugin emitting unadvertised marks/progress has them
dropped; `supports_cancel=false` sees no `Cancel` RPC. Keeping a plugin-side
sanitizer is harmless belt-and-braces. Reentrant engines remain serialised.

**Recovery and watchdog (v2.4, ADR-0014 §2.1).** Post-READY failures follow
crash backoff (1/2/4/8/16 s, max 5) then recoverable `DEAD` with bounded
exponential cooldown probes (global `[engines]` keys `recovery_cooldown`
default `10s` range `0s..24h` where `0s` disables recovery, i.e. v2.3 terminal
`DEAD`; `recovery_cooldown_max` default `5m` range `1s..24h`; 
`recovery_max_attempts` default `5`, `-1` unlimited, `1..1000`, `0` rejected).
Default probe deadlines are ≈10/30/70/150/310 s. A recovered engine stays
`DEAD` publicly while quarantined/probing (catalog retained, fast-fail
`503`/`703`); a successful probe returns to READY without resetting budgets
until it stays READY for 60 s, which resets both crash and recovery attempts.
Permanent initial spawn failure stays EXCLUDED and is never retried; since
ADR-0022 a spawn/handshake timeout is timeout-class and enters recoverable
timeout quarantine instead. Timeout-class health/spawn/respawn/probe failures
have capped exponential cooldown (`TimeoutBackoffMax` 5 min) and never become
terminal. The systemd watchdog gate is server accept loops + supervisor
liveness (`Alive()`); engine states never withhold `WATCHDOG=1`. Shutdown stops
recovery timers, bounds in-flight probe cleanup, and clears dead/pending
gauges.

Reference engine behaviour:

| Plugin | punctuation | cap_let_recogn | pitch_range | voice_type | spelling | kind |
|---|---|---|---|---|---|---|
| espeak-ng | per-request `espeak_SetParameter(PUNCTUATION)` (verified applies despite non-OK return; cache advances on success only) | `none`→800 Hz pitch rise, `spell`→2, `icon`→1 (cache advances on success only) | maps to `espeakRANGE` (baseline 50) | `espeak_SetVoiceByProperties`; unresolved falls back to language/plugin default; `child_*` resolves to female2 on 1.52 (upstream mapping) | plain-text `tts:char` SSML | upstream `tts:char`/`tts:key`/`<audio>` |
| espeak (classic) | same, cached (SetParameter ~50 ms) | same, cached | `SetParameter(RANGE)` on change | `espeak_SetVoiceByProperties` | plain-text `tts:char` SSML | same |
| rhvoice | per-message native enum (`most`→some) | per-message (`none`→off, `spell`→word, `icon`→sound) | unsupported, WARN once | gender match in catalogue; `child_*` first matching gender + WARN; unresolved falls back to language default then plugin default | rune pre-expansion (plain text) | token/name as text |
| piper | unsupported, WARN once | unsupported, WARN once | unsupported, WARN once | unsupported, WARN once; empty voice selects catalogue language default before plugin default | unsupported, WARN once | token/name as text |
| stub | ignores (acknowledged by host) | ignores | ignores | ignores | ignores | ignores |

New optional plugin TOML keys (espeak-ng and classic espeak):
`capital_pitch_rise` (default 800; 1/2 coerced to 0), `pitch_range_baseline`
(0..100, default 50), `sound_icons_dir` (default empty; `<dir>/<name>.wav|.ogg`
enables `<audio>` for SOUND_ICON, otherwise the name is spoken). Existing
`punctuation`/`capitals` remain the defaults when the client does not SET.

---

## 8c. Logging — host-owned sink, engine-owned lines

Engine logging is part of the spawn environment contract (normative text in
`PLUGIN_CONTRACT.md` §2.3). The host strips ambient
`VOICEGO_PLUGIN_LOG_LEVEL` / `VOICEGO_PLUGIN_LOG_FORMAT` from the child
environment and appends explicit values derived from `[server].log_level` and
`[server].log_format`:

| Variable | Accepted values | Default | Mirrors |
|---|---|---|---|
| `VOICEGO_PLUGIN_LOG_LEVEL` | `debug` / `info` / `warn` / `error` (`warning` as `warn`; unknown → `info`) | `info` | `[server].log_level` |
| `VOICEGO_PLUGIN_LOG_FORMAT` | `text` / `json` (unknown → `text`) | `text` | `[server].log_format` |

- **Build the logger before `Serve`.** In `main`, call
  `logger := enginesdk.LoggerFromEnv("<component>")` before
  `enginesdk.Serve` (go-plugin redirects `os.Stderr` while serving), use it
  for config/init diagnostics, pass it into the engine, and pass
  `enginesdk.WithLogger(logger)` to `Serve` so SDK diagnostics share the
  level, format and `component` attribute. Raw Route A plugins may read the
  env vars directly. `LoggerFromEnv` writes to the real stderr captured at
  call time and falls back safely to `info` / `text`.
- **Respect the level.** Engines should honour `VOICEGO_PLUGIN_LOG_LEVEL` and
  keep debug logging for diagnosis (the shipped plugins do this via the logger
  they receive). The host relay also drops DEBUG records whenever the host
  level is above debug, so a noisy engine cannot flood normal logs.
- **The host owns stderr.** Each plugin's stderr is drained by the host relay
  and emitted once into host `slog` with `engine=<name>` attribution and the
  parsed level: JSON log records, `slog` text (`level=INFO` …) and hclog text
  (`[INFO]` …) are recognised; free-form lines become ERROR if they contain
  error/fatal/panic, otherwise INFO. There is no duplicate path through
  go-plugin. Each line is bounded to 4096 bytes and truncated with
  `...(truncated)` while the rest is drained, so an engine cannot wedge on a
  full pipe.
- **Do not log speech or secrets.** Never log raw utterance text, client names
  or credentials; log `text_len`, IDs, voice/language and error summaries. The
  SDK's `Adapt` debug breadcrumbs already follow this rule (`text_len` only).
- **Host-side destination and rotation.** Engine logs land wherever the host
  logger writes: stderr/journald by default, or the rotating
  `[server].log_file` when configured (`log_rotate_mb` / `log_rotate_keep`).
  Engines must write to stderr/the SDK logger and must never open or rotate
  the daemon's log file.

---

## 9. The four shipped plugins — what each one shows you

These are the reference implementations. Read the one closest to your
library.

| Plugin | Shape it demonstrates |
|---|---|
| `cmd/voicego-engine-espeak-ng/` | "Small fast lib, process-global state": serializer goroutine + C SPSC ringbuffer + INDEX MARK via espeak's `espeakEVENT_MARK`. The latency baseline. |
| `cmd/voicego-engine-rhvoice/` | "Per-message synth params": no global setter cost — rate/pitch/volume ride the per-`RHVoice_speak` `synth_params` struct. Heterogeneous native rate (24000) — the Variant-C proof in CI (alongside espeak-ng's 22050). |
| `cmd/voicego-engine-piper/` | "Per-voice handle + lazy load + LRU": each voice is a separate `OfflineTts` handle (model ≈ 79 MB), loaded on first SPEAK against that voice, capped by `voice_lru_cap`. Per-voice native rate (`tts.SampleRate()`). Synchronous-callback shape (no producer-consumer pair). |
| `cmd/voicego-engine-espeak/` | "SSML prosody to work around expensive SetParameter": classic libespeak's `espeak_SetParameter` is expensive enough that the prosody plugin wraps text in inline `<prosody>` tags for pitch/volume. The legacy-compat tier. |

---

## 10. Per-run distribution — NO best-of-N

If you measure latency, report the distribution PER RUN. No best-of-N. No
"average over 1000 runs". The 4.9 lesson (4.10 research code is GONE; its
per-run shape is reborn in the regression tests): the optimistic
best-of-N number masked steady-state head-of-line costs. The four shipped
plugins each have a `TestReal_FirstChunkTiming_PerRun` test that runs 5
back-to-back synths, logs each one, and reports `median / max / min` over
the warm runs.

Mirror this discipline in your engine's tests. The pattern:

```go
func TestReal_FirstChunkTiming_PerRun(t *testing.T) {
    e := sharedRealEngine(t)
    const runs = 5
    firstChunks := make([]time.Duration, 0, runs)
    for i := 0; i < runs; i++ {
        sink := &timingSink{start: time.Now()}
        // ... Synthesize ...
        t.Logf("run %d: first-chunk=%s", i, sink.firstAt)
        firstChunks = append(firstChunks, sink.firstAt)
    }
    // sort + log median/max/min — NOT a single best-of-N number.
}
```

Every shipped plugin has this test, gated by its real build tag. The
numbers it produces are the honest first-chunk latencies in `ENGINES.md`.

---

## 11. Cross-references

| Topic | File |
|---|---|
| The wire proto (canonical) | `pkg/api/engine/v1/engine.proto` |
| Normative plugin contract | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) |
| Developer guide and tooling | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| Wire+lifecycle spec | `docs/SPEC_V2.md` |
| Architecture rationale | `docs/ARCHITECTURE_V2.md` |
| Go SDK surface | `docs/PLUGIN_SDK.md` |
| gRPC + go-plugin + error mapping details | `docs/IPC_PROTOCOL.md` |
| The four engines (operator view) | `docs/ENGINES.md` |
| Operator config schema | `docs/CONFIG.md` |
| Reference impls | `cmd/voicego-engine-{espeak-ng,rhvoice,piper,espeak}/doc.go` |
