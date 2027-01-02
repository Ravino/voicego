# Engines (voicego v2)

The engines available to voicego v2 from the operator + Orca-user
perspective: the core release engine (`espeak-ng`) and the optional
out-of-core plugins (classic `espeak`, `rhvoice`, `piper`, `piper-streaming`,
and external-engine `newfon`, `granit`, `lumen`, `vesper`, `zarya`, `kadet`,
`largo` and `tremola`). Each section names the install path, the build tag,
the C/C++ lib
it links, the measured first-chunk distribution, the tier positioning, the
voice catalog with known surprises, and the named limitations.

For the implementer view see `docs/ENGINE_CONTRACT.md` + each plugin's
`doc.go`; the normative third-party contract is
[`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) and the build/tooling guide is
[`PLUGIN_DEV.md`](PLUGIN_DEV.md). For the wire spec see `docs/SPEC_V2.md`. For
config schema see `docs/CONFIG.md`.

**Install and discovery.** Core release packages ship only `espeak-ng`:
packaged builds install it under `/usr/libexec/voicego` with its engine
metadata under `/usr/share/voicego/engines/espeak-ng/plugin.json`, and the
per-user tarball puts them under `~/.local/libexec/voicego` and
`~/.local/share/voicego/engines/espeak-ng/plugin.json`. Core artifacts also
ship the `voicego` control/plugin CLI and the `examples/engines.d/` config
examples. Optional out-of-core plugins (classic espeak, espeak-ng catalog
plugin, RHVoice, piper, piper-streaming, newfon, granit, lumen, vesper, zarya,
kadet, largo, tremola) are installed per user from the signed schema-2 plugin catalog
(`voicego plugin install <engine>`), which verifies the manifest and Ed25519
signature, runs the runtime preflight, places the binary in
`$XDG_DATA_HOME/voicego/plugins/<engine>/<version>/` with a flat activation
symlink `$XDG_DATA_HOME/voicego/plugins/voicego-engine-<engine>`, seeds
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/<engine>.toml` when the key is
absent or, for data/voice-data binding roots and seed rules, blank or a
placeholder (present model paths such as `models_path` keep template values;
unresolved `~` roots are skipped), and
writes a managed drop-in `engines.d/<engine>.toml`; schema-2 plugins also
install assets such as piper models and data assets. A root
`[[engines.engine]]` stanza with
the same name overrides the drop-in. Local source builds use the per-engine
`build_native.sh`/`build_bundle.py` pipeline with schema-2 `plugin.json` and
stage into private `plugins/<engine>/` directories with libraries in
`plugins/<engine>/lib/` and a flat relative activation symlink
`plugins/voicego-engine-<engine> -> <engine>/voicego-engine-<engine>`. The old
`install-linux.sh` installers (classic espeak, espeak-ng, RHVoice, piper) and
their coexistence/installer-contract helpers were removed in ADR-0024 Phase 5;
catalog install and `build_bundle.py` remain the supported paths. The same
per-user plugin directory holds `newfon`. `voicegod` searches the per-user directory
`$XDG_DATA_HOME/voicego/plugins` (fallback
`$HOME/.local/share/voicego/plugins`), `/usr/local/libexec/voicego` and
`/usr/libexec/voicego`, in that order after an optional
`[engines].plugin_dir` override (first match by `name` wins). The resolved
binary and its parent directory must not be group/world-writable
(`mode & 0o022 == 0`). `[[engines.engine]].config` is optional;
`validate = "warn"` excludes a failing engine, `validate = "strict"` makes an
eager failure or missing binary fatal at boot (a lazy engine's first-spawn
failure logs ERROR and fails that SPEAK). Plugins are trusted native code
with no sandbox. Third-party engines can be scaffolded with
`voicego-plugin init`, checked with `voicego-plugin check`, or tested with
`pkg/sdk/engine/enginetest`; see `PLUGIN_DEV.md`.

All numbers are per-run measurements from
`TestReal_FirstChunkTiming_PerRun` on the owner's Debian 13 / i7-1355U
(4.7–4.10 acceptance runs). **NO best-of-N.** If a number is here it came
from a back-to-back per-run log; the first-run cold-load is reported
separately from steady-state.

---

## 1. `espeak-ng` — latency-tier default (Orca's keypress path)

- **Binary:** `/usr/libexec/voicego/voicego-engine-espeak-ng` (the signed
  catalog also offers `espeak-ng` 1.0.0 as a schema-2 per-user plugin bundle
  with bundled `libespeak-ng.so.1` and recommended `espeak-ng-data` 1.0.0
  asset, gated on `min_voicego: 2.8.1` in the 2.8-line refresh)
- **Build tag:** `espeak_ng_real` (default build links a stub for CI)
- **Links:** `libespeak-ng.so.1` (`apt install libespeak-ng-dev libespeak-ng-data`),
  or the catalog bundle's private `lib/` + `espeak-ng-data` asset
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

## 2. `rhvoice` — optional out-of-core Russian-native engine

- **Binary:** `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/rhvoice/<version>/voicego-engine-rhvoice`
  with flat activation symlink `.../plugins/voicego-engine-rhvoice` (managed
  catalog install; not in core release packages). Older published pre-1.1.0
  bundles remain installable from the immutable catalog; the legacy installer
  was removed in ADR-0024 Phase 5.
- **Build tag:** `linux && rhvoice_real && cgo` (default build links a pure-Go
  stub for CI). Plugin version 1.1.0 links the pinned external static C ABI
  wrapper (`include/rhvoice_tts.h`, `libRHVoice_tts.a`) from
  `Ravino/voicego-engine-rhvoice` release `v0.1.0` (pin
  `b216c73628e90ec2245b00ac7f595a9918db9796`) via
  `cmd/voicego-engine-rhvoice/build_bundle.py` / `build_native.sh` against a
  normalized resolver input; the builder runs inside the Debian 11 builder
  with static C++ runtime link flags. Both are optional outside `make gate`.
- **Links:** no bundled shared library (`bundled_libs: []`, no
  `libRHVoice.so.5` runtime requirement); only glibc/libm/libpthread are
  needed at runtime. Voice data is still required: the catalog language and
  voice assets (Russian language pack + 23 Russian voices from the immutable
  `voicepacks-v3` release, `rhvoice-voice-aleksandr-hq` 1.1.0 and the rest
  1.0.0, verified by `scripts/build_rhvoice_voice_assets.py`, recipe
  `rhvoice-voice-pack-release-v1`), `rhvoice-*` voice packages (Debian
  non-free / Ubuntu multiverse) or user data under `/usr/share/RHVoice` /
  `--data-path`. The old native source / data recipes
  (`rhvoice-source-build-v1`, `rhvoice-data-build-v1`), `build_bundle_legacy.py`,
  `install-linux.sh`, `install_contract_test.sh`,
  `scripts/build_rhvoice_native.sh` and `scripts/build_rhvoice_data_assets.py`
  were removed in ADR-0024 Phase 5; already-published pre-1.1.0 versions
  remain installable from the immutable catalog.
- **Source:** `cmd/voicego-engine-rhvoice/` (thin plugin), doc-comment
  `doc.go`; external engine repo `Ravino/voicego-engine-rhvoice`
- **Reference example config:** `cmd/voicego-engine-rhvoice/rhvoice.example.toml`
  (catalog install seeds `~/.config/voicego/engines/rhvoice.toml`)

### Latency

| Phase | Value | Source |
|---|---|---|
| Steady-state first-chunk | ~2–5 ms | `TestReal_FirstChunkTiming_PerRun` (`cmd/voicego-engine-rhvoice/backend_real_test.go`) |
| Cold-load on first SPEAK after spawn | ~58 ms (measured in tests; older host notes ~192 ms) | `TestReal_FirstChunkTiming` |

### Tier positioning

Optional out-of-core plugin (installed per user). Russian-native + extended
voice variety. Use for languages and voices espeak-ng does not cover well
(the Russian voices in particular). Steady-state still inside the ≤30 ms p99
budget after the first SPEAK.

### Voice catalog — known surprises

The catalog is built once from `RHVoice_get_voices` at init
(`cmd/voicego-engine-rhvoice/catalog.go`). On Debian 13 with the
non-free packages installed, the named voices include:

- **Russian (`ru`)** — Aleksandr, Anna, Elena, Irina, Evgeniy-Rus,
  Vitaliy-ng (display names; the RHVoice voice-profile names accepted by
  `RHVoice_synth_params.voice_profile`)
- **English (`en`)** — Alan, Bdl, Clb, Slt, Evgeniy-Eng, Lyubov

Names are exact-case (`Bdl`, not `BDL`); an unknown default voice produces
an actionable error listing the available voices (and the exact-case name
when only case differs). If only English voices are installed, configure
`default_voice = "Alan"` and `default_language = "en"`.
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

## 3. `piper` — optional out-of-core QUALITY TIER (carved out of SPEC §13 by design)

- **Binary:** `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/piper/<version>/voicego-engine-piper`
  with flat activation symlink `.../plugins/voicego-engine-piper` (managed
  catalog install; not in core release packages). Older published pre-1.2.0
  bundles remain installable from the immutable catalog; the legacy installer
  was removed in ADR-0024 Phase 5.
- **Build tag:** `linux && piper_real && cgo` (default build links a pure-Go
  stub for CI). Plugin version 1.2.0 links the pinned external static C ABI
  wrapper (`include/piper_tts.h`, `libpiper_tts.a`) from
  `Ravino/voicego-engine-piper` release `v0.1.0` (pin
  `ada7419e8e946ffcb1ff3a29344009f52017d861`) via
  `cmd/voicego-engine-piper/build_bundle.py` / `build_native.sh` against a
  normalized resolver input; the builder runs inside the Debian 11 builder
  with the declared runtime-library link flags. Both are optional outside
  `make gate`.
- **Links:** the five declared runtime libraries
  (`libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so`,
  `libonnxruntime.so`, `libstdc++.so.6`, `libgcc_s.so.1`) ship privately in
  `lib/` inside the managed version directory (or `plugins/piper/lib/` for
  older published schema-2 bundles); `$ORIGIN/lib` RUNPATH resolves them and no
  system install is needed. No TTS library is linked into `voicegod`.
- **Source:** `cmd/voicego-engine-piper/` (thin plugin), doc-comment
  `doc.go`; external engine repo `Ravino/voicego-engine-piper`
- **Reference example config:** `cmd/voicego-engine-piper/piper.example.toml`
  (catalog install seeds `~/.config/voicego/engines/piper.toml`; older
  published installers generated one with an absolute `models_path`, default
  `~/.local/share/voicego/models`; schema-2 binding seeds never replace a
  present `models_path` (a fresh catalog install keeps the template's
  `models_path = ""` as `key_present`), and the bundled template leaves
  `default_voice` and `default_language` commented out so model-asset seed
  rules can set them when absent, blank or placeholder)

### Latency

| Phase | Value | Source |
|---|---|---|
| Steady-state first-chunk at `num_threads=4` | ~68 ms | `TestReal_FirstChunkTiming_PerRun` (`cmd/voicego-engine-piper/backend_real_test.go`) |
| Cold-load on first SPEAK after spawn | ~1.1 s | onnxruntime model open + warmup; `piper.example.toml` header |

### Tier positioning — explicit §13 carve-out

**piper is OUTSIDE the SPEC §13 ≤30 ms p99 first-chunk budget by design.**
VITS inference is not a 1.6 ms problem. piper exists for the "I want it
to sound human" case (document loaded, listen-to-an-article,
announcements) — not the "Orca is racing the keypress" case. The optional
piper installer appends its stanza with `load = "eager"`; a manual setup may
use `load = "lazy"` so the cold-load lands during the gap between `SET
OUTPUT_MODULE piper` (instant `216 OK`, FROZEN) and the first SPEAK,
rather than blocking voicegod boot. SPEC_V2 §3.1 spells this out.

### Voice catalog

Voice names are the `.onnx` filename **stem** (e.g. `en_US-amy-low` from
the bundle `vits-piper-en_US-amy-low/en_US-amy-low.onnx`). Each voice is
a separate `OfflineTts` handle (model ≈ 79 MB) lazy-loaded on first SPEAK
against it. `voice_lru_cap = 4` (default) keeps up to four handles resident;
switching beyond the cap evicts the LRU tail and pays the ~1–2 s model-load
on the new voice's first SPEAK.

Per-voice native rate: each VITS model carries its own (e.g.
`en_US-amy-low` = 16000 Hz, `en_US-amy-medium` = 22050 Hz). The plugin
stamps every `AudioChunk` with the currently-loaded handle's
`tts.SampleRate()` — Variant C made natural.

### Model provisioning

Piper models are schema-2 **assets** declared by the manifest and catalog
(ADR-0019), not hidden model state. `voicego plugin install piper` installs
the recommended catalog model on consent (`--yes`; `--no-assets` installs the
engine only), and `voicego plugin asset list|install|update|remove|verify
piper` manages them afterwards under the effective `models_path` (existing
config value, else `~/.local/share/voicego/models`) at the catalog
`install_path`. `plugin update piper --refresh-assets` refreshes assets;
`plugin remove`/`--purge` and asset removal leave unmanaged or modified trees
unless forced. Asset selections and `--install-option` apply only at
install/asset time; runtime parameters stay in the engine TOML, `voicego ctl`
and SSIP. The old `plugin model` commands and `--model`/`--all-models`/
`--no-models` flags are removed with no backward compatibility. The current
schema-2 catalog lists five models with asset version 1.1.0:
`ru_RU-irina-medium` (recommended, Russian Irina medium, ~67 MB) and
`en_US-amy-low` (English Amy low, ~67 MB), plus the 2.8-line additions
`en_US-lessac-medium`, `ru_RU-dmitri-medium` and
`de_DE-thorsten-medium` (not recommended, so defaults stay unchanged;
arch-neutral `universal` variant). The immutable archives are hosted on the
`Ravino/voicego-engine-piper` `voicepacks-v1` release (Option B; catalog URLs
point directly at the engine repository release) and verified and
deterministically repacked by `scripts/build_piper_voice_assets.py`
(recipe `piper-model-release-v1`); each descriptor keeps upstream `MODEL_CARD`
license metadata displayed by the CLI, without blocking gates. Archives are
cached and verified by SHA-256; asset state is tracked in
`$XDG_STATE_HOME/voicego/assets/piper.json`. `--offline` uses verified cached
archives/catalog only. Local model trees created by 2.7.x are reported
`unmanaged` and left alone; `cmd/voicego-engine-piper/build_bundle.py` emits
schema-2 local bundles like the catalog piper bundles. The legacy pre-1.2.0
in-repo recipes (`build_bundle_legacy.py`, `install-linux.sh`, `piper-models`
lock entry) were removed in ADR-0024 Phase 5; older published versions remain
installable from the immutable catalog. You can still place your own VITS
bundles (`.onnx` plus `tokens.txt` and `espeak-ng-data/`) under `models_path`
manually (see [`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) §0.2).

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
  The per-user installer writes `load = "eager"`; a manual `load = "lazy"`
  config spawns on first use and is not pre-warmed, so the first piper SPEAK
  pays the cold load.

---

## 4. `piper-streaming` — optional out-of-core streaming Piper VITS

- **Plugin id / version:** `piper-streaming` 1.1.0 in-tree (ADR-0024 Phase 4;
  published in the signed catalog on 2027-01-01, run 53135328684,
  `plugin-index-v2.json` SHA-256 `bf37605f26e8629b4531947dafbdfa469c4eaa04f582f2a965ed224bb8d1ad40`),
  schema-2 manifest, `min_voicego: 2.8.0` (no core release; engine protocol
  minor 3).
- **Binary:** `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/piper-streaming/<version>/voicego-engine-piper-streaming`
  with flat activation symlink `.../plugins/voicego-engine-piper-streaming`
  (managed catalog install; not in core release packages).
- **Build tag:** `piper_streaming_real` (default build links a stub for CI).
- **Links:** pinned external static C ABI v1 wrapper from
  `Ravino/voicego-engine-piper-streaming` `v0.1.0` (commit
  `8adf86c5dd7f75d0a996bac4d2c03aa025953a11`):
  `include/piper_streaming_tts.h` and `libpiper_streaming_tts.a`, linked with
  `-Wl,--no-as-needed -lm -lpthread -ldl`. The four declared runtime libraries
  ship privately under the bundle's `lib/`: `libonnxruntime.so`,
  `libespeak-ng.so.1`, `libstdc++.so.6` and `libgcc_s.so.1`. The plugin is a
  separate process; `voicegod` still links no TTS library. License is
  `GPL-3.0-or-later AND MIT` (`GPL-3.0` main/engine license, bundled eSpeak NG
  and ONNX Runtime notices under `licenses/`), and the bundle ships
  `LICENSE.txt`, `LICENSE-ENGINE.txt` and the engine license directory.
- **Source:** `cmd/voicego-engine-piper-streaming/`, doc-comment `doc.go`;
  the wrapper, C ABI, CLI, golden vectors, native build scripts and
  qualification evidence live in
  `https://github.com/Ravino/voicego-engine-piper-streaming`.
- **Reference example config:**
  `cmd/voicego-engine-piper-streaming/piper-streaming.example.toml`
  (`models_path = ""` probes `~/.local/share/voicego/models-streaming`,
  `/usr/share/voicego/models-streaming` and
  `/usr/local/share/voicego/models-streaming`; `load = "eager"` by default in
  both the plugin config and the host manifest `engine_defaults.load`, with
  `load = "lazy"` still supported as opt-in; `num_threads = 4`, optional
  `preload_voices`).

Under the eager default, init warms the configured default voice (or the
first catalogue voice), or the voices listed in `preload_voices` instead, and
the supervisor warms the engine at boot; the trade-off is roughly 0.8 s of added boot time
and ~90 MiB resident for the warm default voice versus a cold first SPEAK
under `load = "lazy"`. A lazy default engine still gets startup sink prewarm
at the static mono `S16LE` format without spawning the engine.

### How it streams

The external wrapper owns the streaming implementation. A streaming model is
pre-split at the VITS latent `z` into `encoder.onnx` (phoneme ids to latent
frames plus duration) and `decoder.onnx` (latent frames to PCM), with
`tokens.txt`, `<voice>.onnx.json`, `espeak-ng-data/` and `split.json`. The
engine encodes first and uses the predicted audio duration to choose a path:
at most 1.0 s of predicted audio decodes the whole utterance in one decoder
call; longer utterances decode in overlapping windows with 12 frames of
context on each side (`first = 32`, `min = 24`, `max = 256`, `share = 0.5`),
emitting PCM as each window finishes. The 1.0 s threshold is an internal
default clamped to [0.8, 1.5] s, derived from an analytical latency cost
model over 0.5–2.5 s utterances at 16 and 22.05 kHz. S16LE mono PCM is
delivered to the SDK sink in ~20 ms slices so cancellation and backpressure
stay responsive. Deterministic decode matches the single-graph output within
the qualification tolerance, but default stochastic sampling means runs are
not bit-identical.

### Voice catalog and qualification

Streaming voices keep the Piper voice ids unchanged. The catalog carries five
qualified `piper_streaming_model` assets, each
`piper-streaming-<voice_id>-1.0.0.tar.gz` (`asset_version` 1.0.0,
`requires_plugin ">=1.0.0 <2.0.0"`, `min_voicego: 2.8.0`, `generic_tree`
layout over `encoder.onnx`, `decoder.onnx`, `tokens.txt`, `*.onnx.json`,
`split.json`, `espeak-ng-data/`, forbidding `*.tar*`):
`en_US-amy-low`, `en_US-lessac-medium`, `ru_RU-dmitri-medium`,
`de_DE-thorsten-medium` and `ru_RU-irina-medium`. Model weights inherit the
source descriptor's `license_class: unknown` and upstream provenance.

Since ADR-0024 Phase 4 the immutable archives are hosted on the engine
repository's `voicepacks-v1` release and the catalog descriptors use recipe
`piper-streaming-voice-pack-release-v1` with provenance
`https://github.com/Ravino/voicego-engine-piper-streaming/releases/tag/voicepacks-v1`
(Option B: data URLs point directly at
`https://github.com/Ravino/voicego-engine-piper-streaming/releases/download/voicepacks-v1/`;
no model archive is copied into the catalog output). The five archives are
byte-identical to the prior r5 package-set pins; the external repository now
owns the split/qualify tooling and qualification evidence. The r5
qualification run (whole-utterance vs windowed, p95 RTF gate; shared host;
all five `pass`, all six checks true) measured long-phrase first-PCM p95
reductions of 62.0–72.9% versus the single-graph Piper baseline, a 10–11
frame decoder receptive field against the 12-frame budget, deterministic
round-trip max absolute difference <= 3.63e-6 with 0 sample drift, and
long-phrase total RTF ratio p95 0.941–1.209x within the 1.25x ceiling.
Catalog CI no longer re-runs timing: `scripts/build_piper_streaming_voice_assets.py`
verifies each immutable archive against the lock digest/size, rebuilds the
deterministic legacy archive byte-for-byte, and emits only
`piper-streaming-data-manifest.json`. The legacy pre-1.1.0 split pipeline
(`scripts/piper_streaming_models.py`,
`contrib/build/smoke/build_piper_streaming_assets.sh`,
`split-streaming-bundle-v1`, and the in-repo r5 qualification evidence) was
removed in ADR-0024 Phase 5; the external repository owns that tooling and
older published versions remain installable from the immutable catalog.

### Model provisioning and engine selection

Streaming models are schema-2 catalog assets bound to the
`piper_streaming_models` `model_dir` requirement (`models_path`, default
`~/.local/share/voicego/models-streaming`), installed at
`<models_path>/piper-streaming-<voice_id>/`. `voicego plugin install
piper-streaming` installs the recommended `piper-streaming-ru_RU-irina-medium`
asset on consent (`--no-assets` installs the engine only); the other four are
installed explicitly with `--asset piper-streaming-<voice_id>` or the `plugin
asset` commands. Asset seeds may set `default_voice`/`default_language` when
absent. The asset artifacts are arch-neutral (`variant: "data"`,
`host_requirements` os/arch `any`), and the archives are about 67 MB each.

The existing `piper` plugin, its model catalog and its config are unchanged.
Plain Piper voices stay on `piper`; streaming is an explicit engine selection:
`voicego ctl set defaults.engine piper-streaming` or SSIP `SET
OUTPUT_MODULE piper-streaming` (per session). Both plugins can be installed
and run side by side in one daemon; neither falls back to the other
automatically. The engine release pin is recorded in
`plugins/upstreams.lock.json` (`piper-streaming-engine`) and
`plugins/build-revisions.json`.

### Local contract and real-tag tests

`make piper-streaming-real-test` runs `scripts/test_piper_streaming_real.sh`,
which validates the normalized external engine input
(`PIPER_STREAMING_ENGINE_DIR`, default
`build/native-inputs/piper-streaming-amd64`: header, staticlib and four runtime
libraries), optionally executes `scripts/test_piper_streaming_contract.sh`
(plugin bundle layout/manifest/runtime-requirement contract and voice-asset
flat-root contract with negative symlink/extra-root/missing-requirement
cases; `make piper-streaming-contract-test` runs it alone), and then compiles
and runs `go test -tags piper_streaming_real ./cmd/voicego-engine-piper-streaming`
(catalogue, synth, params, unknown voice, cancel by stream and utterance id,
chunking/backpressure). It is not part of `make gate`. Local inputs are all
under `build/` and need no network: the normalized engine input, the built
plugin bundle (`PIPER_STREAMING_BUNDLE`, default
`build/piper-streaming-bundle`) and a qualified voice bundle or archive
(`PIPER_STREAMING_REAL_BUNDLE` / `PIPER_STREAMING_REAL_MODEL_ARCHIVE`).
Missing inputs print a clear SKIP and exit 0 (`PIPER_STREAMING_REAL_STRICT=1`
exits 3), so the target is safe on hosts without the engine input.

### Known limitations

- Only the five listed voices are qualified and published; other Piper models
  are not split, qualified or accepted by `piper-streaming`.
- Engine bundles are built in catalog CI in the digest-pinned Debian 11
  container for `amd64` and `arm64` from the pinned external engine release
  (double-build deterministic amd64); both release archives are pinned in the
  lock and audited for ELF architecture, declared runtime libraries,
  GLIBC/GLIBCXX floors and RUNPATH. Running the arm64 bundle on a real arm64
  voice/model host is CI smoke coverage; arm64 timing is still unmeasured
  (r5 evidence is x86_64 only).
- The legacy split/qualification tooling was removed from this repository in
  ADR-0024 Phase 5; the external `Ravino/voicego-engine-piper-streaming`
  repository owns it.
- Live streaming smoke runs only in catalog CI, not in the local unit test
  suite.

---

## 5. `espeak` — optional out-of-core classic eSpeak (legacy compatibility)

- **Binary:** `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/espeak/<version>/voicego-engine-espeak`
  with flat activation symlink `.../plugins/voicego-engine-espeak` (managed
  catalog install)
- **Build tag:** `linux && espeak_real && cgo` (default build links a pure-Go
  stub for CI). Plugin version 1.1.0 links the pinned external static C ABI
  wrapper (`include/espeak_tts.h`, `libespeak_tts.a`) from
  `Ravino/voicego-engine-espeak` release `v0.1.0` (pin
  `9c85bc76e5414b1f76923fab8b3f4e2c7cae5b15`) via
  `cmd/voicego-engine-espeak/build_bundle.py` / `build_native.sh` against a
  normalized resolver input; the builder runs inside the Debian 11 builder
  with static C++ runtime link flags. Both are optional outside `make gate`.
- **Links:** no bundled shared library (`bundled_libs: []`, no
  `libespeak.so.1` runtime requirement); only glibc/libm/libpthread are
  needed at runtime. Voice data `espeak-data` is still needed (the catalog
  `espeak-data` 1.0.1 data asset built from the external `voicepacks-v1`
  release, Debian/Ubuntu `espeak-data` package, Arch/Fedora `espeak`, or user
  `voice_data_path`); CLASSIC, NOT espeak-ng. The old native source / data
  recipes and `build_bundle_legacy.py`, `install-linux.sh`,
  `install_contract_test.sh`, `scripts/build_espeak_plugin_bundle.py`,
  `scripts/build_espeak_native.sh` and `scripts/build_espeak_data_asset.py`
  were removed in ADR-0024 Phase 5; already-published pre-1.1.0 versions
  remain installable from the immutable catalog.
- **Source:** `cmd/voicego-engine-espeak/` (thin plugin), doc-comment
  `doc.go`; external engine repo `Ravino/voicego-engine-espeak`
- **Reference example config:** `cmd/voicego-engine-espeak/espeak.example.toml`
  (catalog install seeds `~/.config/voicego/engines/espeak.toml`)

### Latency

| Phase | Value | Source |
|---|---|---|
| Back-to-back first-chunk | ~30–34 ms | `TestReal_FirstChunkTiming_PerRun` (`cmd/voicego-engine-espeak/backend_real_test.go`) |

This ~30 ms back-to-back is **intrinsic to libespeak 1.48's reuse
behaviour** — classic espeak lacks the espeak-ng fast-path; the per-run
shape (rewritten test in 4.9) surfaced the head-of-line cost that earlier
best-of-N reporting had masked. Not a plugin bug; the C library's price.

### Tier positioning — legacy compatibility, optional out-of-core plugin

Not shipped in core release artifacts or configs: classic espeak is an
optional out-of-core plugin. The release path is a signed schema-2 plugin
bundle installed per user with `voicego plugin install`
(`docs/INSTALL.md` §5), which verifies the manifest/signature and runtime
preflight, installs the versioned plugin binary, seeds
`~/.config/voicego/engines/espeak.toml`, and writes a managed drop-in
`~/.config/voicego/engines.d/espeak.toml`. The legacy
`cmd/voicego-engine-espeak/install-linux.sh` and
`scripts/build_espeak_plugin_bundle.py` were removed in ADR-0024 Phase 5;
already-published pre-1.1.0 bundles with `lib/libespeak.so.1` remain
installable from the immutable catalog. Current schema-2 bundles carry no
private shared library, and the catalog installs the separate `espeak-data`
asset under `voice_data_path`. The monolithic Phase-4 flaw was that classic espeak and espeak-ng
both export the SAME 22 `espeak_*` C symbols; in one process the loader binds
them all to whichever lib is first on the link line. v2 dissolves this by
giving each engine its OWN process: **both plugins can coexist now**, and an
operator MAY install and enable both. Install classic when:

- The operator needs the classic-vs-ng voice differences (different
  names, different default voice).
- The operator needs classic libespeak's voice catalogue/behaviour;
  punctuation/capitals are now applied per request on both plugins
  (espeak-ng returns non-OK but applies; classic returns EE_OK).
- Classic espeak's `SetParameter` costs ~50 ms, so the plugin caches the
  effective mode and only calls it when a request changes it.

### Voice catalog — known surprises

Classic eSpeak names voices differently from espeak-ng:

- English → `default` (NOT `en` or `english-us`)
- Russian → `russian` (NOT `ru` or `Russian`)

The external wrapper accepts those internal names. Query classic `espeak`
voices (NOT `espeak-ng --voices`) for the full list.

Data path also differs: classic eSpeak appends `"espeak-data"` to the
configured path — set `voice_data_path` to the PARENT (`/usr/lib/x86_64-linux-gnu`
on the owner's host, or the catalog asset's parent directory).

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

## 6. `newfon` — optional out-of-tree Russian engine

- **Binary:** installed per user from the signed plugin catalog
  (`voicego plugin install newfon`; Linux `amd64` and `arm64` artifacts) under
  `$XDG_DATA_HOME/voicego/plugins/newfon/<version>/`. The 0.6.0 bundle links
  the pinned external `Ravino/voicego-engine-newfon` v0.1.0 staticlib
  `libnewfon_tts.a` (C ABI v1) with no host TTS library; upstream
  MIT/LGPL-2.1/GPL-2.0 and other notices are bundled under `licenses/`. The
  optional `newfon-rulex-data` 0.5.0 asset installs `rulex/rulex.db` and
  `rulex/locale/` under the engine data root and seeds `data_path`; the
  shipped template omits `data_path` and defaults `use_rulex = false`.
- **Build tags:** default build is a pure-Go synthetic stub
  (`!linux || !newfon_real || !cgo`); native backend is
  `linux && newfon_real && cgo`, built from the normalized pinned engine
  release input by `build_native.sh`/`build_bundle.py` and linked into
  `voicego` via `-tags newfon_real`.
- **Links:** the native plugin links only the staticlib; no shared
  `librulexdb-newfon.so.2`, no system TTS library, and `voicegod` links no TTS
  library.
- **Source:** `cmd/voicego-engine-newfon/` (`README.md`, plugin code,
  `build_native.sh`, `build_bundle.py`)
- **Reference example config:** `cmd/voicego-engine-newfon/newfon.example.toml`
- **Data:** `newfon-rulex-data` 0.5.0 remains a separate catalog data asset
  (shell parser unchanged); the plugin keeps four voices and all existing
  config keys.

### Latency

| Phase | Value | Source |
|---|---|---|
| Steady-state first-chunk (native end-to-end) | not measured | catalog smoke uses null sink |
| Core synthesis rate | fixed 10 kHz | C ABI v1 |
| Resampler | handled by the C ABI | `sample_rate` 8000–96000 Hz (default 10000) |

The Newfon core synthesizes at a fixed 10 kHz; the C ABI handles int8→S16
scaling, volume and resampling. Full native end-to-end first-chunk latency has
not been benchmarked yet, so no tier comparison number is claimed here.

### Tier positioning — optional Russian engine, opt-in

Opt-in engine for Russian (`ru`) speech. Prebuilt Linux `amd64` and `arm64`
bundles are published in the default signed plugin catalog (`voicego plugin
install newfon`); local builds use `make newfon-engine-input` and
`make newfon-bundle` (or `build_native.sh`/`build_bundle.py`), or the default
stub for contract/CI checks only — the stub reports `Newfon_core stub
(synthetic tone; not for production speech)` and is not speech. The catalog
`schema-2` data binding seeds `data_path`; `use_rulex = true` enables Rulex
when a database and the `ru_RU.KOI8-R` locale are present. See
[`cmd/voicego-engine-newfon/README.md`](../cmd/voicego-engine-newfon/README.md)
and ADR-0015.

### Sample rate and voice catalog

The Newfon core always synthesizes at **10000 Hz** mono S16LE. `sample_rate`
in the engine config sets the emitted PCM rate from **8000 to 96000 Hz**
(default 10000) through the C ABI and every catalog voice reports it. If the
output sink opens at a different rate it may resample again; align the sink
rate with `sample_rate` when possible.

Catalog: language `ru` (`Russian`), voices `newfon-male-1` (default),
`newfon-female-1`, `newfon-male-2`, `newfon-female-2`. The engine supports
SSIP rate, pitch, pitch range, volume, spelling and cancellation.
`supports_ssml` is false: markup is stripped, not interpreted. Rulex is
optional and off by default (`use_rulex = false`); when enabled, an explicit
`rulex_dictionary` wins over `data_path`, which names the directory holding
`rulex/rulex.db` and `rulex/locale/`. A missing locale/database logs one
warning (`voicego-engine-newfon: Rulex disabled: ...`) and synthesis continues
without it.

### Known limitations

- **Default build is a synthetic stub**, not speech; only a native bundle
  (`linux && newfon_real && cgo`) produces real Russian speech.
- **Russian only.** No non-Russian NVDA frontends, no SSML marks or SSML
  prosody (`SupportsIndexMarks = false`).
- **Native end-to-end first-chunk latency is unmeasured**.
- **Resampling is not the same as a sink rate match**: a sink at another rate
  may convert a second time.

---

## 6a. `kadet` — optional out-of-tree Russian/Ukrainian engine

- **Binary:** installed per user from the signed plugin catalog
  (`voicego plugin install kadet`; Linux `amd64` and `arm64` artifacts) under
  `$XDG_DATA_HOME/voicego/plugins/kadet/<version>/`. The 1.0.0 bundle links
  the pinned external `Ravino/voicego-engine-kadet` v0.1.0 staticlib
  `libkadet_tts.a` (C ABI v1) with bundled dictionaries and no host TTS
  library; early streaming is enabled by default (`early_stream = true`,
  `chunk_samples = 1024`, 22050 Hz mono S16LE).
- **Data:** the recommended `kadet-voice-egor` catalog data asset
  (`meta.tsv`, `pack.json`, `units.pcm`) installs under
  `$XDG_DATA_HOME/voicego/engines/kadet/data/egor/` and seeds `data_path`.
- **Build tags:** default build is a synthetic stub
  (`!linux || !kadet_real || !cgo`); native backend is
  `linux && kadet_real && cgo`.
- **Source:** `cmd/voicego-engine-kadet/` (`README.md`, plugin code,
  `build_native.sh`, `build_bundle.py`, `kadet.example.toml`).
- **Controls:** SSIP rate/pitch/volume, language `ru`/`uk`, variants,
  dictionaries, pause/punctuation/number options and cancellation; SSML is
  stripped, not interpreted.

---

## 6b. `tremola` — optional out-of-tree Russian character-voice engine

- **Binary:** installed per user from the signed plugin catalog
  (`voicego plugin install tremola`; Linux `amd64` and `arm64` artifacts)
  under `$XDG_DATA_HOME/voicego/plugins/tremola/<version>/`. The 1.0.2
  bundle links the pinned external `Ravino/voicego-engine-tremola` v0.1.2
  staticlib `libtremola_tts.a` (C ABI v1) and no host TTS library; early
  streaming is enabled by default (`early_stream = true`, `chunk_samples =
  1024`, 22050 Hz mono S16LE).
- **Data:** the recommended `tremola-voice-full` catalog data asset
  (15-file full pack: `meta.tsv`, `pack.json`, `manifest.json`, `engine.json`,
  `frontend_tables.json`, `voice.pcm`, `builtin_banks.bin`, seven `dicts/*.tsv`
  and `dicts/en_front.bin`)
  installs under `$XDG_DATA_HOME/voicego/engines/tremola/data/full/` and seeds
  `data_path`.
- **Voices:** ten Russian character voices (`diktor` default, `petrovich`,
  `faraon`, `gremlin`, `kingkong`, `mysh`, `elfy`, `titan`, `pyero`, `kapitan`)
  with aliases; full rate/speed, pitch/tuning, volume, timbre and dictionary
  controls plus engine backend selection.
- **Build tags:** default build is a synthetic stub
  (`!linux || !tremola_real || !cgo`); native backend is
  `linux && tremola_real && cgo`.
- **Source:** `cmd/voicego-engine-tremola/` (`README.md`, plugin code,
  `build_native.sh`, `build_bundle.py`, `tremola.example.toml`).

## 7. Tier comparison (at a glance)

| Engine | Tier | Steady-state first-chunk | Cold-load on 1st SPEAK | Native rate | INDEX MARK | Pitch/Vol |
|---|---|---|---|---|---|---|
| `espeak-ng` | Latency (Orca default) | ~1.6 ms | none | 22050 Hz | yes | yes |
| `rhvoice` (optional out-of-core) | Russian-native + variety | ~5 ms | ~192 ms | 24000 Hz | yes | yes |
| `piper` (optional out-of-core) | Quality (§13 carve-out) | ~68 ms | ~1.1 s | per-voice (16k/22k) | NO | NO (no-op + 1×WARN) |
| `piper-streaming` (optional out-of-core) | Quality, streaming pre-split VITS | long p50 ~101–117 ms; short p50 ~21–25 ms | not measured (now `load = "eager"` default, warmed at boot) | per-voice (16k/22k) | NO | pitch NO (no-op + 1×WARN); volume via PCM gain |
| `espeak` (classic, optional out-of-core) | Legacy compat | ~30–34 ms | none | 22050 Hz | yes | yes |
| `newfon` (optional out-of-core) | Opt-in Russian; stub by default | not measured (native) | not measured | 10 kHz core; configurable 8–96 kHz | NO | yes |
| `kadet` (optional out-of-core) | Opt-in Russian/Ukrainian, early streaming | not measured (native) | not measured | 22050 Hz | NO | yes |
| `tremola` (optional out-of-core) | Opt-in Russian, clean-room character voices, early streaming | not measured (native) | not measured | 22050 Hz | NO | yes |

(All `espeak-ng`/`rhvoice`/`piper`/`espeak` numbers from per-run
`TestReal_FirstChunkTiming_PerRun` logs on the owner's Debian 13 / i7-1355U,
NOT best-of-N. `piper-streaming` figures are r5 shared-host qualification p50
ranges over the five voices (see §4); its cold-load time and arm64 timings are
not yet measured. `newfon` native end-to-end numbers are not yet measured; see
its section.)

---

## 8. Warmup behaviour

Both rhvoice (~192 ms) and piper (~1.1 s) pay a cold-load on the FIRST
SPEAK after spawn that is intrinsic to the engine. In the current tree the
**supervisor** handles eager engines: after an eager plugin reaches READY at
boot, it drives one `Synthesize(Text="warmup", Voice="", UtteranceId=
"warmup-<name>")` over the normal gRPC path and discards the PCM, logging
`engine warmed` (or a WARN if the warmup fails; the engine stays READY).

Consequences:

- Eager rhvoice/piper/other engines are warm before the first user SPEAK.
- `load = "lazy"` engines are not warmed at boot and respawned engines are
  not re-warmed; their first SPEAK still pays the cold load. A lazy default
  engine still gets startup sink prewarm at the static mono `S16LE` format,
  without spawning the engine.
- `piper-streaming` now defaults to `load = "eager"` (plugin config and host
  manifest), warming the default/first voice (or `preload_voices` if set)
  at boot for ~0.8 s added boot and ~90 MiB per warm default voice; set
  `load = "lazy"` to opt out and keep the warm cost on the first SPEAK.
- Third-party plugins must tolerate the warmup request (empty voice, short
  synthetic text) without harmful side effects — see `PLUGIN_CONTRACT.md`
  §2.3.

---

## 9. Cross-references

| Topic | File |
|---|---|
| Operator config schema | `docs/CONFIG.md` |
| Control/plugin CLI | `docs/CLI.md` |
| Plugin distribution, bundles and trust | `docs/PLUGIN_DISTRIBUTION.md` |
| v2.6 → v2.7 migration | `docs/MIGRATION.md` |
| Language-scoped voice uniqueness ADR | `docs/adr/0018-language-scoped-voice-name-uniqueness.md` |
| Architecture | `docs/ARCHITECTURE_V2.md` |
| Wire spec | `docs/SPEC_V2.md` |
| Engine implementer view | `docs/ENGINE_CONTRACT.md` |
| Normative plugin contract | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) |
| Developer guide and tooling | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| SDK view | `docs/PLUGIN_SDK.md` |
| Deployment (install, systemd, paths) | `docs/DEPLOYMENT.md` |
| Migration from Phase-1/2/3 | `docs/MIGRATION.md` |
| Per-plugin doc-comments (source of truth) | `cmd/voicego-engine-{espeak-ng,rhvoice,piper,piper-streaming,espeak,newfon,kadet,granit,lumen,vesper,zarya,largo,tremola}/doc.go` |
| Per-plugin example configs | `cmd/voicego-engine-{espeak-ng,rhvoice,piper,piper-streaming,espeak,newfon,kadet,lumen,vesper,zarya,largo,tremola}/*.example.toml` |
| Newfon plugin guide | [`cmd/voicego-engine-newfon/README.md`](../cmd/voicego-engine-newfon/README.md) |
| Kadet plugin guide | [`cmd/voicego-engine-kadet/README.md`](../cmd/voicego-engine-kadet/README.md) |
| Tremola plugin guide | [`cmd/voicego-engine-tremola/README.md`](../cmd/voicego-engine-tremola/README.md) |
| Newfon example config | [`cmd/voicego-engine-newfon/newfon.example.toml`](../cmd/voicego-engine-newfon/newfon.example.toml) |
| Newfon decision record | [`docs/adr/0015-newfon-optional-engine.md`](adr/0015-newfon-optional-engine.md) |
| Piper-streaming plugin decision record | [`docs/adr/0020-piper-streaming-plugin.md`](adr/0020-piper-streaming-plugin.md) |
| Newfon resampler measurements | [`docs/reports/2026-12-21-perf-newfon-resampler.md`](reports/2026-12-21-perf-newfon-resampler.md) |
| Per-run latency tests | each plugin's `backend_real_test.go::TestReal_FirstChunkTiming_PerRun` |
