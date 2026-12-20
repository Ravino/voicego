# Engines (voicego v2)

The four engines shipped with voicego v2, from the operator + Orca-user
perspective. Each section names the install path, the build tag, the C/C++
lib it links, the measured first-chunk distribution, the tier positioning,
the voice catalog with known surprises, and the named limitations.

For the implementer view see `docs/ENGINE_CONTRACT.md` + each plugin's
`doc.go`; the normative third-party contract is
[`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) and the build/tooling guide is
[`PLUGIN_DEV.md`](PLUGIN_DEV.md). For the wire spec see `docs/SPEC_V2.md`. For
config schema see `docs/CONFIG.md`.

**Install and discovery.** Packaged builds install the plugins under
`/usr/libexec/voicego`; the per-user tarball puts them under
`~/.local/libexec/voicego`. `voicegod` also searches the per-user directory
`$XDG_DATA_HOME/voicego/plugins` (fallback
`$HOME/.local/share/voicego/plugins`) and `/usr/local/libexec/voicego`, in
that order after an optional `[engines].plugin_dir` override (first match by
`name` wins). The resolved binary and its parent directory must not be
group/world-writable (`mode & 0o022 == 0`). `[[engines.engine]].config` is
optional; `validate = "warn"` excludes a failing engine, `validate = "strict"`
makes an eager failure or missing binary fatal at boot (a lazy engine's
first-spawn failure logs ERROR and fails that SPEAK). Plugins are trusted
native code with no sandbox. Third-party engines can be scaffolded with
`voicego-plugin init`, checked with `voicego-plugin check`, or tested with
`pkg/sdk/engine/enginetest`; see `PLUGIN_DEV.md`.

All numbers are per-run measurements from
`TestReal_FirstChunkTiming_PerRun` on the owner's Debian 13 / i7-1355U
(4.7–4.10 acceptance runs). **NO best-of-N.** If a number is here it came
from a back-to-back per-run log; the first-run cold-load is reported
separately from steady-state.

---

## 1. `espeak-ng` — latency-tier default (Orca's keypress path)

- **Binary:** `/usr/libexec/voicego/voicego-engine-espeak-ng`
- **Build tag:** `espeak_ng_real` (default build links a stub for CI)
- **Links:** `libespeak-ng.so.1` (`apt install libespeak-ng-dev libespeak-ng-data`)
- **Source:** `cmd/voicego-engine-espeak-ng/`, doc-comment `doc.go`
- **Reference example config:** `cmd/voicego-engine-espeak-ng/espeak-ng.example.toml`

### Latency

| Phase | Value | Source |
|---|---|---|
| Steady-state first-chunk | ~1.6 ms | `TestReal_FirstChunkTiming_PerRun` (`cmd/voicego-engine-espeak-ng/backend_real_test.go`) |
| Cold-load on first SPEAK | none — the data path is memory-mapped at process init | `espeak-ng.example.toml` header |

### Tier positioning

espeak-ng is the **latency-tier default** for Orca. ≤30 ms p99 budget is
trivially met. Use it for the screenreader keypress path. The
`configs/voicego.toml.example` ships espeak-ng as the `[defaults].engine`.

### Voice catalog — known surprises

- The wire language codes are canonical BCP-47 tags (`en-US`, `en-GB`,
  `en-029`, `ru`, etc.). espeak-ng 1.52 reports per-voice language tags in
  lowercase (`en-us`, `en-gb`, `es-419`, `en-us-nyc`); the plugin canonicalizes
  every catalogue key with the shared `pkg/api/types.NormalizeLanguageTag`
  helper, so `Language.code` and `Voice.language` are canonical BCP-47.
  **There is no bare `en` catalogue key.** The real-catalog test
  (`backend_real_test.go::TestReal_Catalogue`) asserts `en-us` exists and
  warns if bare `en` does.
- Voice names are espeak-ng 1.52's catalog display names (e.g.
  `English (America)`, `Russian`) and variant names (`Alex`, `klatt`, ...).
  The plugin's `Voice.name` is what `espeak_ng_SetVoiceByName` accepts; `en`
  is a language selector, not a voice name. `voicegod --lint` requires plugin
  `default_voice` values to match these catalogue names exactly.

**4.14 watchlist — resolved:** if Orca sends `SET LANGUAGE en` (bare),
libespeak-ng resolves it internally. The plugin catalog canonicalizes every
language key with `pkg/api/types.NormalizeLanguageTag` and resolves lookups
with `MatchLanguage` (exact match, then region-less primary-tag fallback), so
bare `en` resolves the real `en-US`/`en-GB` voices safely. The catalog itself
still has no bare `en` key (`en-US`/`en-GB` remain the canonical wire language
tags).

### Known limitations

- **`espeakPUNCTUATION`/`espeakCAPITALS` return non-OK on Debian 13
  (espeak-ng 1.52) but still apply.** Re-verified 2026-12-19: the legacy
  `espeak_SetParameter` returns -1 for both yet `espeak_GetParameter`
  reports the new mode and synthesised PCM changes. The plugin applies
  per-request SSIP `PUNCTUATION`/`CAP_LET_RECOGN` through this call and
  verifies via the getter; an actual mismatch logs a WARN rather than
  failing the utterance.

---

## 2. `rhvoice` — Russian-native + extended voice variety

- **Binary:** `/usr/libexec/voicego/voicego-engine-rhvoice`
- **Build tag:** `rhvoice_real` (default build links a stub for CI)
- **Links:** `libRHVoice.so.*` (Debian non-free `rhvoice-*` voice packages)
- **Source:** `cmd/voicego-engine-rhvoice/`, doc-comment `doc.go`
- **Reference example config:** `cmd/voicego-engine-rhvoice/rhvoice.example.toml`

### Latency

| Phase | Value | Source |
|---|---|---|
| Steady-state first-chunk | ~5 ms | `TestReal_FirstChunkTiming_PerRun` (`cmd/voicego-engine-rhvoice/backend_real_test.go`) |
| Cold-load on first SPEAK after spawn | ~192 ms | `rhvoice.example.toml` header |

### Tier positioning

Russian-native + extended voice variety. Use for languages and voices
espeak-ng does not cover well (the Russian voices in particular). Steady-
state still inside the ≤30 ms p99 budget after the first SPEAK.

### Voice catalog — known surprises

The catalog is built once from `RHVoice_get_voices` at init
(`cmd/voicego-engine-rhvoice/catalog.go`). On Debian 13 with the
non-free packages installed, the named voices include:

- **Russian (`ru`)** — Aleksandr, Anna, Elena, Irina (display names; the
  RHVoice voice-profile names accepted by `RHVoice_synth_params.voice_profile`)
- **English (`en`)** — Alan, BDL, CLB, SLT

(`cmd/voicego-engine-rhvoice/rhvoice.example.toml` confirms the named
voices on the owner's install. The total count depends on which `rhvoice-*`
voice packages the operator has installed.)

Native sample rate: **24000 Hz**, distinct from espeak-ng's 22050. The
RHVoice plugin running alongside espeak-ng through ONE sink is the
Variant-C proof in CI (`cmd/voicegod/integration_*_test.go`).

### Known limitations

- **Cold-load 192 ms on first SPEAK after spawn.** Intrinsic to RHVoice's
  voice/glue load. The plugin's catalog is enumerable immediately, but
  the first synth against a given voice is the moment that voice's data
  is paged in. The supervisor now runs a warmup `Synthesize(Text="warmup")`
  after an **eager** engine reaches READY during boot (`engine warmed` log)
  and discards the PCM, moving this cost into the boot window. Respawned
  engines and `load = "lazy"` engines are not warmed; the first user SPEAK
  after a lazy spawn or respawn still pays the load.

---

## 3. `piper` — QUALITY TIER (carved out of SPEC §13 by design)

- **Binary:** `/usr/libexec/voicego/voicego-engine-piper`
- **Build tag:** `piper_real` (default build links a stub for CI)
- **Links:** `libsherpa-onnx-c-api.so` + `libonnxruntime.so` (both bundled
  inside the `sherpa-onnx-go-linux` Go module's lib dir; no system install
  needed)
- **Source:** `cmd/voicego-engine-piper/`, doc-comment `doc.go`
- **Reference example config:** `cmd/voicego-engine-piper/piper.example.toml`

### Latency

| Phase | Value | Source |
|---|---|---|
| Steady-state first-chunk at `num_threads=4` | ~68 ms | `TestReal_FirstChunkTiming_PerRun` (`cmd/voicego-engine-piper/backend_real_test.go`) |
| Cold-load on first SPEAK after spawn | ~1.1 s | onnxruntime model open + warmup; `piper.example.toml` header |

### Tier positioning — explicit §13 carve-out

**piper is OUTSIDE the SPEC §13 ≤30 ms p99 first-chunk budget by design.**
VITS inference is not a 1.6 ms problem. piper exists for the "I want it
to sound human" case (document loaded, listen-to-an-article,
announcements) — not the "Orca is racing the keypress" case. The
configured `configs/voicego.toml.example` ships piper with
`load = "lazy"` so the cold-load lands during the gap between `SET
OUTPUT_MODULE piper` (instant `216 OK`, FROZEN) and the first SPEAK,
rather than blocking voicegod boot. SPEC_V2 §3.1 spells this out.

### Voice catalog

Voice names are the `.onnx` filename **stem** (e.g. `en_US-amy-low` from
the bundle `vits-piper-en_US-amy-low/en_US-amy-low.onnx`). Each voice is
a separate `OfflineTts` handle (model ≈ 79 MB) lazy-loaded on first SPEAK
against it. `voice_lru_cap = 1` (default) keeps only the most-recently-used
voice resident — switching voices evicts the LRU tail and pays the
~1–2 s model-load on the new voice's first SPEAK.

Per-voice native rate: each VITS model carries its own (e.g.
`en_US-amy-low` = 16000 Hz, `en_US-amy-medium` = 22050 Hz). The plugin
stamps every `AudioChunk` with the currently-loaded handle's
`tts.SampleRate()` — Variant C made natural.

### Known limitations

- **Pitch and volume are NOT supported on VITS.** The model bakes timbre;
  sherpa-onnx's `OfflineTts` surface has no per-utterance pitch or
  volume knob. The plugin accepts the wire values (no-op) and the
  `unsupportedKnobWarner` (`cmd/voicego-engine-piper/params.go`) emits
  exactly ONE WARN per process per non-zero pitch/volume, then is
  silent. Rate maps to sherpa's `speed` (`-100 → 0.5`, `0 → 1.0`,
  `+100 → 2.0`).
- **INDEX MARK is NOT supported.** sherpa VITS has no SSML mark
  surface. `Capabilities.SupportsIndexMarks = false`. Plain text and
  SSML text synthesise identically; voicegod never emits `700
  INDEX_MARK` for piper utterances.
- **Per-sentence streaming** — `OfflineTts.GenerateWithCallback` fires
  the per-segment callback ONCE PER SENTENCE. Multi-sentence text does
  stream per-sentence; a single-sentence utterance is one chunk. This is
  a sherpa-onnx surface limit, NOT a v2 plugin limit.
- **SDK chunker re-frames per-sentence callbacks at the source (4.14.2).**
  A 16 kHz piper sentence is typically 21000–27000 samples (~1.3–1.7 s of
  audio), randomised by VITS `noise_scale = 0.667`, and arrives at the
  SDK in one `WritePCM` call. The SDK chunker (`pkg/sdk/engine/chunker.go`)
  slices that handoff to the §2.2 target (≈ 441 frames @ 22050 Hz ≈ 20 ms)
  BEFORE any chunk hits the gRPC stream, so every on-the-wire AudioChunk is
  bounded regardless of the engine's internal callback geometry. Both
  sinks ship with `max_chunk_frames = 65536` as DEFENSE-IN-DEPTH — the
  backstop for a hypothetical non-conforming engine that bypasses the SDK
  chunker — not the load-bearing size guarantee. The cap sizes a per-stream
  scratch buffer ONCE at Open, not per-call, so callback-streaming engines
  (espeak-ng / rhvoice / classic espeak; ~600 samples per inner C callback)
  are unaffected by the larger ceiling. Operators usually do NOT need to
  override the default.
- **Cold-load 1.1 s on first SPEAK after spawn.** Intrinsic to onnxruntime
  model open + warmup. When piper is configured `load = "eager"`, the
  supervisor's boot warmup hides this in the boot window (`engine warmed`).
  In the release config piper is `load = "lazy"`, so it is spawned on first
  use and not pre-warmed; the first piper SPEAK pays the cold load.

---

## 4. `espeak` — classic libespeak (legacy compatibility, off by default)

- **Binary:** `/usr/libexec/voicego/voicego-engine-espeak`
- **Build tag:** `espeak_real` (default build links a stub for CI)
- **Links:** `libespeak.so.1` (`apt install libespeak-dev libespeak1`) —
  CLASSIC, NOT espeak-ng
- **Source:** `cmd/voicego-engine-espeak/`, doc-comment `doc.go`
- **Reference example config:** `cmd/voicego-engine-espeak/espeak.example.toml`

### Latency

| Phase | Value | Source |
|---|---|---|
| Back-to-back first-chunk | ~30–34 ms | `TestReal_FirstChunkTiming_PerRun` (`cmd/voicego-engine-espeak/backend_real_test.go`) |

This ~30 ms back-to-back is **intrinsic to libespeak 1.48's reuse
behaviour** — classic espeak lacks the espeak-ng fast-path; the per-run
shape (rewritten test in 4.9) surfaced the head-of-line cost that earlier
best-of-N reporting had masked. Not a plugin bug; the C library's price.

### Tier positioning — legacy compatibility, opt-in

Off by default. `configs/voicego.toml.example` ships
`[engines.espeak].enabled = false`. The monolithic Phase-4 flaw was that
classic espeak and espeak-ng both export the SAME 22 `espeak_*` C symbols;
in one process the loader binds them all to whichever lib is first on the
link line. v2 dissolves this by giving each engine its OWN process:
**both plugins can coexist now**, and an operator MAY enable both. Enable
classic when:

- The operator needs the classic-vs-ng voice differences (different
  names, different default voice).
- The operator needs classic libespeak's voice catalogue/behaviour;
  punctuation/capitals are now applied per request on both plugins
  (espeak-ng returns non-OK but applies; classic returns EE_OK).
- Classic espeak's `SetParameter` costs ~50 ms, so the plugin caches the
  effective mode and only calls it when a request changes it.

### Voice catalog — known surprises

Classic libespeak names voices differently from espeak-ng:

- English → `default` (NOT `en` or `english-us`)
- Russian → `russian` (NOT `ru` or `Russian`)

`espeak_SetVoiceByName` accepts those internal names. Query
`espeak --voices` (NOT `espeak-ng --voices`) for the full list.

Data path also differs: classic `espeak_Initialize` APPENDS `"espeak-data"`
to the path argument — set `voice_data_path` to the PARENT
(`/usr/lib/x86_64-linux-gnu` on the owner's host).

### Known capabilities (vs espeak-ng)

- **PUNCTUATION via `espeak_SetParameter` works.** Returns `EE_OK`,
  unlike espeak-ng 1.52's EINVAL on this Debian 13 build. The plugin
  sets it directly without the ng skip-on-default workaround.
- **CAPITALS via `espeak_SetParameter` works.** Same — `EE_OK`, unlike
  the espeak-ng EINVAL.
- **WORDGAP via `espeak_SetParameter` works.** Same.

This is why classic remains useful: it's the punctuation/capitals fallback
when espeak-ng 1.52's SetParameter path is broken on a given distro build.

---

## 5. Tier comparison (at a glance)

| Engine | Tier | Steady-state first-chunk | Cold-load on 1st SPEAK | Native rate | INDEX MARK | Pitch/Vol |
|---|---|---|---|---|---|---|
| `espeak-ng` | Latency (Orca default) | ~1.6 ms | none | 22050 Hz | yes | yes |
| `rhvoice` | Russian-native + variety | ~5 ms | ~192 ms | 24000 Hz | yes | yes |
| `piper` | Quality (§13 carve-out, lazy) | ~68 ms | ~1.1 s | per-voice (16k/22k) | NO | NO (no-op + 1×WARN) |
| `espeak` (classic) | Legacy compat (off by default) | ~30–34 ms | none | 22050 Hz | yes | yes |

(All numbers from per-run `TestReal_FirstChunkTiming_PerRun` logs on the
owner's Debian 13 / i7-1355U, NOT best-of-N.)

---

## 6. Warmup behaviour

Both rhvoice (~192 ms) and piper (~1.1 s) pay a cold-load on the FIRST
SPEAK after spawn that is intrinsic to the engine. In the current tree the
**supervisor** handles eager engines: after an eager plugin reaches READY at
boot, it drives one `Synthesize(Text="warmup", Voice="", UtteranceId=
"warmup-<name>")` over the normal gRPC path and discards the PCM, logging
`engine warmed` (or a WARN if the warmup fails; the engine stays READY).

Consequences:

- Eager rhvoice/piper/other engines are warm before the first user SPEAK.
- `load = "lazy"` engines are not warmed at boot and respawned engines are
  not re-warmed; their first SPEAK still pays the cold load.
- Third-party plugins must tolerate the warmup request (empty voice, short
  synthetic text) without harmful side effects — see `PLUGIN_CONTRACT.md`
  §2.3.

---

## 7. Cross-references

| Topic | File |
|---|---|
| Operator config schema | `docs/CONFIG.md` |
| Architecture | `docs/ARCHITECTURE_V2.md` |
| Wire spec | `docs/SPEC_V2.md` |
| Engine implementer view | `docs/ENGINE_CONTRACT.md` |
| Normative plugin contract | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) |
| Developer guide and tooling | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| SDK view | `docs/PLUGIN_SDK.md` |
| Deployment (install, systemd, paths) | `docs/DEPLOYMENT.md` |
| Migration from Phase-1/2/3 | `docs/MIGRATION.md` |
| Per-plugin doc-comments (source of truth) | `cmd/voicego-engine-{espeak-ng,rhvoice,piper,espeak}/doc.go` |
| Per-plugin example configs | `cmd/voicego-engine-{espeak-ng,rhvoice,piper,espeak}/*.example.toml` |
| Per-run latency tests | each plugin's `backend_real_test.go::TestReal_FirstChunkTiming_PerRun` |
