# Engine Contract (voicego v2)

How to write a new voicego engine plugin. This is the implementer-facing
companion to `SPEC_V2.md` §1–§4 (the wire spec) and `PLUGIN_SDK.md` (the Go
SDK that does the boilerplate for you). The four shipped plugins are the
reference implementations; this doc names the pattern each one demonstrates.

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
   BEFORE completing the handshake (SPEC_V2 §4.6, D-V2-4). `voicegod` never
   parses this file.
4. Lives in `/usr/libexec/voicego/voicego-engine-<name>` (FHS), or in a
   directory `voicegod` is configured to search (CONFIG.md `[engines].plugin_dir`).

`voicegod` links no TTS library. The plugin binary is the only thing that
links the synthesis lib. `make verify-ldd` enforces this — adding a new engine
adds one more row to the ldd matrix; voicegod's row stays zero.

---

## 2. The seven RPCs

`EngineService` from `pkg/api/engine/v1/engine.proto` — voicegod is the gRPC
client; the plugin is the server.

| RPC | When voicegod calls it | What the plugin returns |
|---|---|---|
| `GetInfo` | Once, at handshake (cached) | `EngineInfo` — identity, versions, capabilities, default PCM format |
| `ListLanguages` | Once, at boot cascade (cached) | BCP-47 language codes the engine supports |
| `ListVoices` | Once per language at boot cascade (cached) | Per-language voice list (scan-authoritative) |
| `Validate` | Once at boot cascade (eager) or first spawn (lazy) | `valid=true/false` + reason — confirms the engine can actually synthesize |
| `Synthesize` | Per SPEAK (the hot-path server-stream) | Stream of `AudioChunk` until EOF or non-OK status |
| `Cancel` | Best-effort on STOP for engines advertising `supports_cancel` | `accepted=true/false` |
| `Shutdown` | Once at voicegod shutdown | Empty; release the synth lib (`espeak_Terminate`, free onnx session, etc.) |

The catalog RPCs (`GetInfo`, `ListLanguages`, `ListVoices`, `Validate`) are
called ONCE at boot and cached for the plugin's process lifetime
(SPEC_V2 §7.6). Don't make them expensive — they run before the engine serves
any synth.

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
`streamChunks`).

A well-behaved engine emits a CONSTANT rate per utterance. Mid-utterance
rate change is treated by the host as a synth failure (SPEC_V2 §1.5).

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

2. **`Cancel(utterance_id)` RPC (capability-gated).** For engines that have
   a native cancel (`espeak_Cancel`, `RHVoice_cancel`), advertise
   `Capabilities.SupportsCancel = true` and implement `Cancel`. The host
   sends `Cancel(utterance_id)` FIRST, then cancels the stream context.
   This lets the native lib flush quickly; the context cancel is the
   fallback that always works.

**Generation guard.** Every shipped plugin guards `Cancel` against a stale
utterance: a Cancel arriving AFTER the synth has already completed for that
utterance MUST be a no-op, returning `accepted=false`. Otherwise a late
Cancel can interrupt a SUBSEQUENT synth on the same engine. Read the
serializer + `genCount` pattern in `cmd/voicego-engine-rhvoice/engine.go`
or `cmd/voicego-engine-piper/engine.go`.

If your engine has no native cancel, advertise `SupportsCancel = false` and
omit `Cancel`. The SDK + host fall back to stream-context cancel only —
which is enough.

---

## 7. Reentrancy — the SDK does NOT serialise (SPEC_V2 §1.3, §3)

`Capabilities.ReentrantSynthesis`:

- `true` — your engine is safe under concurrent `Synthesize` streams. The
  host may run >1 stream concurrently against this plugin.
- `false` — your engine is process-shared (typical for a library with
  global state: `libespeak`, `libespeak-ng`). The HOST serialises
  Synthesize across triples for this plugin.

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
`SynthRequest.voice`. Pick something stable: espeak-ng uses its native voice
names (`en-us`, `en-gb`, `ru`); piper uses the `.onnx` filename stem
(`en_US-amy-low`); rhvoice uses the per-voice display name (`Aleksandr`,
`Irina`); classic espeak uses ITS native names (`default` for English,
`russian` for Russian — NOT espeak-ng's `en`/`Russian`).

---

## 8b. ProtocolMinor 2 — per-request SSIP parameter wave

`ProtocolMinor` is 2. The additive fields are:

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
  spelling` (7..11): advisory bits; the host never gates a `SET` on them.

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
| Wire+lifecycle spec | `docs/SPEC_V2.md` |
| Architecture rationale | `docs/ARCHITECTURE_V2.md` |
| Go SDK surface | `docs/PLUGIN_SDK.md` |
| gRPC + go-plugin + error mapping details | `docs/IPC_PROTOCOL.md` |
| The four engines (operator view) | `docs/ENGINES.md` |
| Operator config schema | `docs/CONFIG.md` |
| Reference impls | `cmd/voicego-engine-{espeak-ng,rhvoice,piper,espeak}/doc.go` |
