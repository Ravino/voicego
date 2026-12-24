# Piper streaming as a separate plugin (`piper-streaming`) — feasibility and decision report

- **Date:** 2026-12-24
- **Author:** architect
- **Status:** Accepted — recorded in ADR-0020 `docs/adr/0020-piper-streaming-plugin.md` (owner approved separate plugin and accepted GPL on 2026-12-24); no code changes, no commits, no daemons were run.
- **Inputs:** `docs/reports/2026-12-24-architect-piper-streaming-design.md` (earlier Path A design, superseded where noted), `docs/reports/2026-12-24-python-piper-streaming-spike.md` (spike measurements), `docs/ROADMAP.md` Path A, `docs/adr/0019-plugin-assets-contract.md`, existing `piper` plugin and plugin-manager code.

## 0. Decision summary

1. **Separate plugin, not in-place dual path.** Ship a new engine plugin with engine id `piper-streaming` (binary `voicego-engine-piper-streaming`). Leave the existing `piper` plugin, its model format, its dependencies and its catalog untouched.
2. **Streaming models are pre-split ONNX assets** (`encoder.onnx` + `decoder.onnx` + `tokens.txt` + `espeak-ng-data/` + `<voice>.onnx.json` + `split.json`), derived at catalog-build time from the unchanged single-graph Piper VITS archives by a standalone catalog-tooling splitter/qualifier. The engine itself only runs two ORT sessions and a native window scheduler; no ONNX graph surgery in Go.
3. **No core release or host contract change is required for v1.** Schema-2 manifest + existing `generic_tree` layout validator with manifest-declared required globs + existing `model_dir` requirement kind cover the new plugin; the SDK chunker and dispatch path already flush the first PCM chunk immediately. `min_voicego` is `2.8.0` (the release that introduced schema 2).
4. **Direct ONNX Runtime C API (cgo), bundled ORT 1.24.4**, plus a direct eSpeak NG phonemizer binding. Reject sherpa-onnx (no streaming split API, no exported phonemizer symbols) and Paroli-style aligned decoding (drift and seam pops in the spike).
5. **Hybrid scheduling is mandatory:** after the encoder runs, total utterance duration is known from the duration predictor; decode the whole graph in one decoder call below ~2–3 s and use windowed decoding above it. This keeps short-utterance latency and RTF at parity while cutting long-sentence first-PCM p95 by 63–69%.
6. **Licensing:** a plugin linking eSpeak NG (and/or piper-phonemize) is `GPL-3.0-or-later`, class `free`; ORT is MIT and needs only its notice. `voicegod` still links no TTS library (`make verify-ldd` unchanged). Separately, the existing `piper` bundle already embeds GPL eSpeak NG code through `libsherpa-onnx-c-api.so` while declaring `Apache-2.0 AND MIT` — a pre-existing metadata gap that should be corrected independently, not inherited silently.

---

## 1. Separate plugin vs in-place dual path

### 1.1 Recommendation

Create a new engine plugin identified by `piper-streaming`, sharing voice names and language/locale concepts with `piper` but owning its own plugin binary, config, model assets and execution model. Owner preference and architecture point the same way.

### 1.2 Why separate is architecturally cleaner

Evidence from the current tree:

- **Engine ids are dynamic, not core-enumerated.** Engine names are validated by regex `^[A-Za-z0-9][A-Za-z0-9._-]*$` (`internal/plugin/discovery.go:32`, `internal/pluginmgr/manifest.go:37`), and `piper-streaming` (15 chars, limit 64) is valid. Engine discovery, manifest loading, catalog keying, config seeding (`engines/<engine>.toml` from `engine_defaults.config_template`), activation symlinks, engine directory and worker triples are all keyed by engine id. There is no hardcoded engine allowlist in the daemon.
- **The runtimes differ.**
  - Existing `piper` is built on `sherpa-onnx` + a single-graph ONNX model with per-sentence streaming (`cmd/voicego-engine-piper/doc.go`); its Sherpa C API exposes no phonemizer symbols (`nm -D` on the bundled `libsherpa-onnx-c-api.so` finds none) and no encoder/decoder split API.
  - Streaming needs direct ORT C API sessions for the split graphs plus a native phonemizer binding and a window scheduler. Putting that into `piper` would change `piper`'s dependency closure, build script (`cmd/voicego-engine-piper/build_bundle.py`), license metadata and test matrix for every existing user.
- **Model formats differ.** `piper`'s catalog kind uses the `piper_vits` validator, which requires **exactly one** root `.onnx`, `tokens.txt`, and `espeak-ng-data/` (`internal/pluginmgr/manifest_assets.go:255-264`, `internal/pluginmgr/asset_extract.go:531-555`). Split models (two `.onnx` files) fail that validator. An in-place plugin would need a second model kind/descriptor set inside `piper`, plus a runtime "which format is this directory" fallback everywhere, and would create ambiguous modes for a plugin whose stability users depend on.
- **Isolation of capability mismatches.** Not every Piper model can stream (see §2); a model that fails split qualification should be absent or rejected at install time on the streaming engine without affecting `piper`'s ability to serve it. The engine process, crash domain, queue and wakeups are independent: a hung streaming engine degrades to `503 ERR ENGINE_DEAD` for `piper-streaming` workers while `piper` keeps serving.
- **Assets are per-engine.** The asset ledger is per engine (`$XDG_STATE_HOME/voicego/assets/<engine>.json`, `internal/pluginmgr/asset_ledger.go:20`). Sharing `install_path` entries between two engines is not clean ownership: directories owned by another engine's ledger appear unmanaged. Each engine must own the assets it installs.
- **Licensing boundary stays clean.** GPL obligations (eSpeak NG / piper-phonemize) and the new ORT C API build attach to a new plugin binary, not to the already-shipped `piper` release. Process separation over gRPC keeps `voicegod` free of any TTS library (hard invariant).

Costs accepted by separating:

- Two plugin bundles each carry `libonnxruntime.so` 1.24.4 (25,020,312 B, MIT); disk cost ~25 MB extra, and both engines can coexist as two subprocesses with separate ORT sessions when both are loaded.
- A user who wants streaming installs `piper-streaming` and its split model assets; installing both engines duplicates model storage (§2.5).
- Catalog tooling must learn a second Piper-family engine (metadata registries and build/publish workflow, §3.4) — mechanical, no core change.

### 1.3 Naming and identity

| Item | Value |
|---|---|
| Engine id / `plugin.json` `engine` / binary suffix | `piper-streaming` |
| Plugin binary | `voicego-engine-piper-streaming` |
| Plugin directory | `plugins/piper-streaming/<plugin_version>/` (activation symlink `plugins/voicego-engine-piper-streaming`) |
| Config template / seeded config | `piper-streaming.example.toml` → `engines/piper-streaming.toml`; drop-in `engines.d/piper-streaming.toml` |
| Catalog engine key / display | `piper-streaming`, display "Piper Streaming (split VITS, ONNX Runtime)" |
| Suggested catalog tags | engine tags `piper`, `piper-streaming`; group `main` |

`piper-streaming` is self-describing and matches the owner's example. Keep hyphenation consistent; do not use `piper_streaming` (Go build tag/underscore conventions are separate from the engine id). Plugin version starts at `1.0.0` with `requires_plugin: ">=1.0.0 <2.0.0"` on its model descriptors, mirroring `piper` 1.1.0's `>=1.1.0 <2.0.0`.

Catalog metadata currently hardcodes engine registries in `scripts/plugin_catalog_metadata.py` and must be extended for a new engine: `ENGINE_ORDER` (`:26`), `ENGINE_META` (`:38-48` piper entry), `VOICES_META` (dynamic entry), `MANIFEST_SCHEMA_VERSIONS`, `REQUIREMENT_SPECS` (`:1005-1020`), `CONFIG_SCHEMA_FIELDS`, `LICENSE_META` / `ENGINE_VERSION_PROVENANCE`, `PLUGIN_KINDS`, `PLUGIN_ASSETS` (`:1444-1450`), and `ENGINE_MIN_VOICEGO` (`:89-93`, only if gated). The manifest builder expects a config template named `<engine>.example.toml` (`:1624`) and raises if an engine is not in `ENGINE_META`.

### 1.4 Voice/language listing and coexistence in one daemon

- **Voice names are identical to `piper`'s** (`ru_RU-irina-medium`, `en_US-lessac-medium`, etc.; voice name is the model stem, language from `<voice>.onnx.json`). Same names across two engines are legal: `LIST SYNTHESIS_VOICES` and `X-VOICES` are scoped to the session's effective engine (`internal/server/session.go:2443-2495`), voice resolution validates against that engine's catalog only (`session.go:1993-2120`), and duplicate-name validation is per language inside one engine catalog (`pkg/sdk/engine/catalog.go:116`).
- **Selection is by engine, not by voice rename.** There is no `SET ENGINE`; `SET OUTPUT_MODULE piper-streaming` is the engine selector (`session.go:1408-1450`; `LIST OUTPUT_MODULES` / `X-ENGINES` enumerate installed/enabled engines). `X-VOICES <engine> [lang]` cross-lists another engine's catalog (`session.go:2765-2845`).
- **Do not suffix voice names.** Keeping names identical means a client or Orca profile can switch between `piper` and `piper-streaming` (or fall back) via the output-module setting without editing `SET SYNTHESIS_VOICE`. Disambiguation happens at engine level; within a session the effective engine's catalog is authoritative. This also keeps `default_voice`/`default_language` seeds and `configs/*.toml` symmetric between the two engines.
- **Both plugins may be installed and enabled simultaneously.** They have separate binaries, configs, catalog snapshots, asset ledgers, worker triples `(client, engine, voice)` and subprocesses. The server's default engine still points to one engine (`SET OUTPUT_MODULE default` / `snap.Defaults.Engine`); the operator chooses which is default. A client explicitly setting `piper-streaming` spawns/uses it lazily; `piper` remains available for other clients and for unsupported models.
- **No shared model directory by default.** Give `piper-streaming` its own default `models_path` (suggest `~/.local/share/voicego/models-streaming`, overridable) and distinct install path components. Reason: the existing Piper scanner treats a subdirectory containing multiple `.onnx` files as disqualified (`cmd/voicego-engine-piper/catalog.go:123-139`); keeping the default trees separate avoids accidental scanning, asset-ledger overlap and uninstall ambiguity, even though a streaming bundle would normally be skipped.

### 1.5 User-facing UX

- Install the plugin plus models through the standard catalog/plugin-install path; each model asset is a ready-to-run streaming bundle (no torch, no checkpoint, no post-install script — the split happens at catalog build).
- Select it with the existing output-module mechanism: SSIP `SET OUTPUT_MODULE piper-streaming`, Orca's speech-dispatcher output module setting, or a client's module option. Voice and language names are the ones users already know from `piper`.
- Inside `piper-streaming`, short utterances stay on the fast whole-graph decoder path, so users need not choose a mode per utterance. `piper` remains the plain per-sentence engine for users who do not want the extra plugin/bundle or use models outside the qualified set.
- `X-VOICES piper-streaming` and `LIST LANGUAGES` after switching module expose the streaming engine's qualified catalog; listing is engine-scoped with no name prefix noise.

---

## 2. Model compatibility

### 2.1 Which models can stream; what is actually needed

The spike compared two routes:

1. **Upstream streaming checkpoints** (`export_onnx_streaming.py` in the upstream Piper GPL project) require the original training checkpoint. The catalog archives (`plugins/upstreams.lock.json`, k2-fsa `vits-piper-*` tarballs) ship ONNX only; `en_US-amy-low`, for example, has no checkpoint in the archive. This route adds heavy offline tooling and cannot cover the current catalog from its shipped artifacts.
2. **Mechanical split of the shipped single-graph Piper VITS ONNX** at the latent `z`: encoder subgraph (phoneme ids → `z`, duration/alignment) and decoder subgraph (`z` + speaker context → waveform). The spike performed this with `piper_tts.split_voice_for_streaming.split_model`: deterministic, **<0.5 s per model**, no torch/checkpoint (`docs/reports/2026-12-24-python-piper-streaming-spike.md:71-80`). Libpiper windowed decoding with **12 frames of context on each side** reproduced the full-graph decoder output: **max abs difference ≤ 9e-7, 0 sample drift** (`:12-16`, `:145-158`).
3. **Paroli-style aligned windows** were tested and rejected: rare seam pops (`d2` ratio ~2.9–3.4×), length drift up to −184 samples, and a non-zero drift count (`:163`, `:262`). Do not use alignment-based windowing.

What "can stream" requires, therefore: a single-graph VITS model whose graph has an accessible latent `z` boundary, a decoder whose receptive field fits within the first-window/context budget (12 frames verified for both tested models; per-model qualification must measure it and record it in `split.json`), and standard Piper text front end (`tokens.txt`, `<voice>.onnx.json` `phoneme_id_map`/`espeak` metadata, `espeak-ng-data/`).

### 2.2 Coverage of the 5 catalog Piper models

Upstream set: `vits-piper-ru_RU-irina-medium`, `vits-piper-en_US-lessac-medium`, `vits-piper-en_US-amy-low`, `vits-piper-ru_RU-dmitri-medium`, `vits-piper-de_DE-thorsten-medium` (~67 MB each, k2-fsa/sherpa-onnx `tts-models`; `plugins/upstreams.lock.json`).

| Model | Spike status | Expected v1 |
|---|---|---|
| `ru_RU-irina-medium` | Split + benchmarked: long10 first-PCM p95 240.0 → 87.8 ms (−63.4%), drift 0, waveform identical (`spike:110-117`, `:145-158`) | PASS |
| `en_US-lessac-medium` | Split + benchmarked: long10 p95 330.4 → 103.5 ms (−68.7%), drift 0 (`spike:117`) | PASS |
| `en_US-amy-low` | Not run; same VITS Piper family, `low` quality decoder may need different context; no checkpoint (never needed with split) | Expected PASS after qualification |
| `ru_RU-dmitri-medium` | Not run; same family | Expected PASS after qualification |
| `de_DE-thorsten-medium` | Not run; same family | Expected PASS after qualification |

Do not publish the three unmeasured models as streaming models until the automated qualification passes. Multi-speaker models (if added later) need a split that carries speaker identity into the decoder; flag in the qualifier.

### 2.3 Audio quality and determinism

- Deterministic decode with identical inputs yields waveform identical to the full decoder (abs diff ≤ 9e-7, 0 sample drift); the spike's seam checks show Libpiper introduces no seam artifacts (`spike:145-163`).
- Stochastic sampling (`noise_w`/`noise_scale` > 0) naturally varies per run; durations matched within stochastic noise in 7/8 pairs and streaming itself adds 0 sample drift (`spike:153-157`). Quality is preserved; do not expect bit-identical audio across runs when sampling noise is enabled.
- The trade-off is total RTF: long10 1.10–1.18×, medium4 ~1.26×, short ~1.40–1.46× (`spike:118-143`).
- **Hybrid decision point:** run the encoder first; it outputs frame durations, so total utterance duration is known before any decoder call. If duration ≤ ~2–3 s (spike's medium4 break-even; exact threshold to tune), run the decoder once on the whole `z`; otherwise use the Libpiper window schedule (`ctx=12`, `first=32`, `min_chunk=24`, `max_chunk=256`, `share=0.5`) with per-window cancellation checks. This eliminates the short-utterance RTF regression and keeps short first-PCM at parity (worst short p95 regression ≤ 1.3 ms in the spike, `spike:129-139`).

### 2.4 "Streaming model" format, validation and provisioning

**Format (v1, proposed `piper_vits_streaming`):** a flat model bundle directory containing

- `encoder.onnx` — phoneme ids → `z` + durations
- `decoder.onnx` — `z` (+ speaker id for multi-speaker) → PCM
- `tokens.txt`
- `espeak-ng-data/`
- `<voice>.onnx.json` (existing Piper sidecar: `phoneme_id_map`, `espeak` voice/language, sample rate, `audio`/inference defaults)
- `split.json` — schema version, source `<voice>.onnx` SHA-256, split-tool version, `z` frame shape, `context_frames`, decoder receptive-field probe result, qualification result (max abs diff, test phrases, duration tolerance).

**Provisioning:** the catalog-build/publish pipeline derives these assets from the same pinned upstream single-graph archives (`plugins/upstreams.lock.json`) with a standalone splitter/qualifier written by the project (the spike's splitter lives inside GPL `piper-tts`; do not make the runtime plugin depend on it; build-time tooling must be our implementation or an explicitly documented GPL build dependency). The streaming plugin's catalog descriptors are separate entries with their own `id`, `install_path`, `sha256`, `requires_plugin: ">=1.0.0 <2.0.0"`, `min_voicego`, provenance and license fields, inherited from the source model's real license status (currently `license_class: unknown` in `piper` metadata — keep it unknown rather than inventing a license). The catalog publisher uploads the derived archives; storage roughly doubles for the Piper model set (~336 MB extra catalog; same order of disk on a user who installs all five streaming models).

**Validation layers:**

1. **Catalog build qualification (authoritative):** split succeeds, encoder/decoder input/output names and shapes expected, round-trip waveform vs full-graph decode within tolerance on fixed phrases (ru/en/de), duration within one VITS frame, context frames sufficient (probe larger receptive fields; reject models whose decoder needs more context than the scheduler budget or record the measured context), deterministic reproducibility. Only qualified results are published.
2. **Host extraction validation (no core change):** schema-2 manifest kind `piper_streaming_model` (class `data`) with binding `requirement` (a `model_dir` runtime requirement, `config_key: models_path`, `provided_by: ["catalog","user"]`), `root: requirement`, `path_policy: component`, and layout `{"validator": "generic_tree", "required": ["encoder.onnx", "decoder.onnx", "tokens.txt", "espeak-ng-data/", "split.json", "*.onnx.json"], "forbidden": ["*.tar*"]}` (pattern list rules in `internal/pluginmgr/asset_extract.go:525-570, 847-903`; Python equivalent `scripts/plugin_catalog_common.py:738-760, 1000-1045`). Note `generic_tree` only guarantees presence of those paths; exact cardinality/content is plugin-side. Also note schema-2 requires at least one applicable catalog asset descriptor for the manifest (`internal/pluginmgr/catalog_v2.go:696-716`), so the plugin must own its descriptors — it cannot be asset-less.
3. **Plugin load validation (fail-closed):** scanner accepts exactly `encoder.onnx` + `decoder.onnx` + `tokens.txt` + one `<voice>.onnx.json` + `espeak-ng-data/` + `split.json`; checks `split.json` version and context; ORT session creation verifies input/output names and shapes; unusable model is skipped with a warning (or `ErrPluginInit` if no usable voice, matching `piper`'s `ErrPiperInit` behavior). Optionally run a short deterministic warm-up decode at preload to verify runtime/tolerances before advertising the voice.

**Optional later core addition:** a first-class `piper_vits_streaming` layout validator (allowlist entry in Go and Python, exact cardinality checks) would give host-side structural enforcement independent of the plugin. It requires an additive core release (e.g. 2.9.0) and `ENGINE_MIN_VOICEGO["piper-streaming"] = "2.9.0"`, with core published before the catalog workflow (same pattern as `espeak_ng_data` in 2.8.1, `scripts/plugin_catalog_metadata.py:82-93`). Not needed for v1 because catalog-build qualification plus plugin load checks cover it; revisit if other tooling installs assets without running the plugin.

**Why pre-split at catalog build rather than runtime split (v1):** runtime splitting would require ONNX protobuf graph partitioning inside the Go plugin (new protobuf/ONNX dependency in the plugin's cgo/Go build), moves validation cost to the user machine, and produces two formats to test in the engine. Pre-split keeps the engine a small, deterministic ORT host. Trade-off: ~336 MB duplicated catalog storage and duplicate user disk if both engines' models are installed. A later additive mode can accept single-graph Piper models and split into the engine's cache directory if storage becomes a blocker; it would not change the plugin id or voice names.

### 2.5 Dual-mode models

Yes, dual-mode is inherent and recommended:

- A single split-capable model is used in both modes inside `piper-streaming` (whole decoder below the duration threshold, windowed decoder above it), using one set of assets.
- The same upstream single-graph Piper model also remains usable by the existing `piper` engine, unchanged. Users can install either or both; `piper` remains the fallback for models that fail streaming qualification.
- There is no "streaming-only model" restriction on the source model; only the published streaming bundle is split. The split is derived from the single-graph model, so quality and voice identity do not change.

---

## 3. Host / contract impact

### 3.1 Engine protocol, manifest and catalog

**No core contract change is strictly required for v1.** Verified against the tree:

- Engine contract: `EngineService` protocol major 1, host `ProtocolMinor = 3` (`pkg/api/engine/v1/version.go:50`). Streaming needs no new RPC, field or capability bit: the engine simply emits `AudioChunk`s progressively over the existing bidirectional `Synthesize` stream; `SupportsCancel`/`ReentrantSynthesis`/format caps are already defined. Manifest `compatibility.engine_protocol.min_minor` can be `3` (or lower if the plugin only relies on older fields); `min_voicego` `2.8.0` is required for schema 2.
- Manifest: schema 2 with `runtime_config`, `assets.contract_version: 1`, kind `class: data`, binding to a `model_dir` runtime requirement. Requirement kinds are allowlisted in Go as `library`, `data_dir`, `model_dir`, `voice_data`, `data` (`internal/pluginmgr/manifest.go:296-301`); reuse `model_dir` with `config_key: "models_path"`, `provided_by: ["catalog","user"]`. No new requirement kind is needed.
- Config: the new engine gets its own `engines/piper-streaming.toml` seeded from `piper-streaming.example.toml` in the bundle (`engine_defaults.config_template`, relative path inside bundle, mode 0644, validated at `manifest.go:271-281`). No daemon config schema change.
- Catalog: schema 2 is keyed by engine (`Catalog` map, `internal/pluginmgr/catalog_v2.go`); descriptors must match a released plugin version and declared kind (`catalog_v2.go:425-431`, `:696-735`). Validation of installation is generic over kinds; `generic_tree` already exists in the allowlist (`internal/pluginmgr/manifest_assets.go:30-36`) and supports manifest-declared `required`/`forbidden` globs (`manifest_assets.go:269-294`, `asset_extract.go:525-570, 847-903`).
- Engine name and binary conventions: binary must be `voicego-engine-<name>` and `EngineInfo.name` must equal the suffix (`pkg/sdk/engine/enginetest/binary.go:80-91`); `piper-streaming` satisfies both.

### 3.2 Daemon dispatch/latency path

The host already emits early chunks; no core API change is needed for first-PCM streaming:

- **SDK chunker:** `writePCM` validates format, flushes the **first** PCM chunk immediately even if smaller than the target, then slices steady state to ~20 ms targets and emits each chunk with copy-on-emit; errors propagate synchronously as backpressure (`pkg/sdk/engine/chunker.go:128-179`). A streaming engine calling `WritePCM` with each decoded window will therefore get each window onto the gRPC stream as soon as it is decoded.
- **Dispatch chunk pump:** on the first chunk the host emits the synthetic `701 BEGIN`, opens the sink lazily on the first PCM chunk, writes each chunk through the sink lease (which resamples per-chunk if needed), observes first-chunk latency at the first successful sink write, and records `sink_handoff` (`internal/dispatch/triple.go:1264-1275`, `:596-604`, `:1660-1720`). gRPC HTTP/2 flow control provides backpressure (host stops `Recv` when the sink blocks; engine blocks in `WritePCM`).
- **Watchdogs:** `FirstChunkDeadline` defaults to 12 s from `Synthesize`-OK to first chunk (covers cold plugin spawn/load; `triple.go:1342-1372`), `InterChunkDeadline` defaults to 3 s (`triple.go:1363-1365`). Windowed decode of 0.5 s audio takes ~10 ms and the window cadence is sub-second; both are comfortably inside limits. With pre-split catalog assets there is no runtime split in the first-chunk path; ORT encoder+decoder session creation can be preloaded or done on engine load.
- **Cancellation:** `SupportsCancel: true` is already supported (`cmd/voicego-engine-piper/engine.go:361-389`); the streaming engine checks cancellation between windows and before writing each window. `CANCEL`/supersession semantics and `0 BEGIN`/`500` behavior are host-owned and unchanged; only the engine loop must stay responsive (one window’s compute, tens of ms, plus gRPC backpressure).
- **First-chunk metric gap to close:** spike first-PCM numbers exclude phonemization and daemon protocol/sink buffering (`spike:285-287`); baseline e2e on a fresh daemon for a short utterance was first 701 at 91.7 ms and total 93.2 ms (`docs/reports/2026-12-23-test-engineer-piper-e2e.md`). A Go probe measuring daemon-level first 701/PCM with phonemize + SSIP + null sink against piper is Phase 0.

### 3.3 Version discipline (`min_voicego`)

- **Engine-only addition: do not bump core.** With `generic_tree` + existing schema-2 features, `piper-streaming` needs only features shipped in **2.8.0** (`docs/adr/0019-plugin-assets-contract.md:103-105`; `scripts/plugin_catalog_common.py:37` `MIN_VOICEGO = "2.8.0"`). Set manifest `compatibility.min_voicego: "2.8.0"`, plugin descriptor `min_voicego: "2.8.0"`, and `ENGINE_MIN_VOICEGO` entry only if a later feature requires it (`plugin_catalog_metadata.py:89-93`, `:1638`). Current core is v2.8.2 (`CHANGELOG.md:3`); no core release is required for v1. The model descriptor `min_voicego` should match the plugin gating (both 2.8.0).
- **If a first-class `piper_vits_streaming` validator or a new requirement/feature is added:** that is a core contract change, so it needs an additive core release first (e.g. 2.9.0) and the plugin/catalog gated to it via `ENGINE_MIN_VOICEGO`, published core-before-catalog. Do not combine core changes into an engine-only release.
- **Plugin version and catalog coupling:** catalog descriptor `requires_plugin` must match the manifest `plugin_version`; a streaming plugin release 1.0.0 can be followed by additive 1.1.0 without core changes. Build provenance pinned per `(engine, plugin_version)` in `plugins/build-revisions.json`; source commit must be recorded fail-closed as for existing engines.

### 3.4 Non-core code that must be extended (catalog tooling, not daemon)

- `scripts/plugin_catalog_metadata.py`: `ENGINE_ORDER`, `ENGINE_META`, dynamic `VOICES_META` entry, `REQUIREMENT_SPECS` (`piper_streaming_models` model_dir, `config_key: models_path`, default `~/.local/share/voicego/models-streaming`, `provided_by: ["catalog","user"]`), `CONFIG_SCHEMA_FIELDS` (`models_path`, `default_voice`, `default_language`, `num_threads`, ...), `PLUGIN_KINDS["piper-streaming"]` (`generic_tree` layout with required globs), `PLUGIN_ASSETS["piper-streaming"]`, `LICENSE_META`/`ENGINE_VERSION_PROVENANCE`, `MANIFEST_SCHEMA_VERSIONS` already 2, `VOICES_META` dynamic, and manifest builder template `piper-streaming.example.toml`.
- `scripts/plugin_catalog_common.py`: no validator change if `generic_tree` is reused; add `piper_vits_streaming` only with the optional core release.
- `plugins/upstreams.lock.json`: add entries for ORT 1.24.4 tarballs/header (`linux-x64`, `linux-aarch64`) and any new eSpeak NG source pin; model source archives are already pinned; add derived streaming asset provenance to the catalog build recipe.
- `plugins/build-revisions.json`: pin `(piper-streaming, 1.0.0)` source commit.
- `contrib/build/smoke-images.lock`, `scripts/build_plugin_catalog.py --engines` (engine set is dynamic; add `piper-streaming` to workflows), `docs/PLUGIN_DISTRIBUTION.md` 5-stage publish pipeline and `docs/ENGINES.md` docs.

---

## 4. Build, packaging and licensing

### 4.1 Direct ORT C API vs sherpa-onnx

**Recommend direct ORT C API (cgo) with bundled `libonnxruntime.so` 1.24.4.**

- ORT 1.24.4 is already the runtime inside the `piper` bundle (`build/piper-bundle/lib/libonnxruntime.so`, 25,020,312 B; notice `onnxruntime-LICENSE.txt`, MIT). Direct C API: vendor `onnxruntime_c_api.h` matching 1.24.4 (from the official release tarball), use `OrtGetApiBase`/`ORT_API_VERSION`; run two `OrtSession`s (encoder, decoder) with the same session options (`num_threads` from config).
- Why not sherpa-onnx: it provides no split/streaming decode API for Piper and exposes no phonemizer C symbols (verified `nm -D` on the bundled `libsherpa-onnx-c-api.so`); using it would require patching sherpa-onnx C API/Go bindings and a vendored fork. That couples the streaming release to sherpa's release cadence and adds its cxx API, while still not solving phonemization.
- Why not libpiper (C++): GPL-3.0-or-later C++ library with heavyweight deps; the split/window logic is small and deterministic, so we can implement the scheduler and splitter ourselves. Any GPL question is then limited to the phonemizer, not the whole TTS pipeline.
- Bundle hygiene: `libonnxruntime.so` plus its non-glibc closure (`libstdc++.so.6`, `libgcc_s.so.1`, `libm`, `libpthread`, `libdl`, `librt`, `libc` are either in the Debian 11 baseline or bundled as piper already does), `$ORIGIN/lib` RPATH, `onnxruntime-LICENSE.txt`, plugin `LICENSE.txt`. Because engines are separate subprocesses, the SONAME `libonnxruntime.so` in `piper` and `piper-streaming` never collide; each process loads its own RPATH copy.

### 4.2 Phonemizer binding

- The streaming engine needs phonemes → ids exactly as Piper does: text normalization, eSpeak NG phonemization with the model's `espeak.voice`/language, then mapping through `<voice>.onnx.json` `phoneme_id_map` / `tokens.txt` (with BOS/EOS/pad handling as in the spike corpus). Piper's own phonemizer is piper-phonemize/espeak-ng inside Sherpa's embedded code; Sherpa exports no phonemizer symbols.
- **Recommendation: link a bundled `libespeak-ng.so.1` via cgo and own the phoneme-id mapping**, following the existing espeak-ng plugin precedent (GPL-3.0-or-later, pinned source 1.52.0, bundled `lib/libespeak-ng.so.1`, `scripts/plugin_catalog_metadata.py:419-434`). Spike timing for the Python espeakbridge: p50 2.6 ms ru, 0.17 ms en (`spike:208-211`, `:224-235`).
- **Gotcha from the spike:** espeakbridge/process-global state leaks on malformed punctuation — phonemizing text ending in `..` corrupted the next call (`spike:229-236`). In Go: sanitize/normalize text before phonemization (collapse sentence punctuation, strip control sequences), serialize access to espeak state with a mutex, and add a regression test for `..`/multilingual back-to-back calls. Likely applies to native espeak-ng direct binding too; do not assume it is only a Python wrapper issue.
- **Parity gate (Phase 0):** compare phoneme ids (and resulting PCM tolerance) against `piper` for a fixed ru/en/de corpus; espeak-ng library version must be compatible with the `espeak-ng-data/` inside the model archives. If direct espeak-ng diverges beyond tolerance from Piper's phonemization, fall back to vendoring piper-phonemize statically (still GPL-3.0-or-later) rather than tolerating audible differences.

### 4.3 Licensing obligations

**What the existing `piper` bundle contains today** (`build/piper-bundle/`):
- `voicego-engine-piper` (13.9 MB), `lib/libonnxruntime.so` (ORT 1.24.4, MIT), `lib/libsherpa-onnx-c-api.so`, `lib/libsherpa-onnx-cxx-api.so` (sherpa-onnx Apache-2.0), `lib/libstdc++.so.6`, `lib/libgcc_s.so.1`, `onnxruntime-LICENSE.txt`, `sherpa-onnx-LICENSE.txt`.
- `strings` on `libsherpa-onnx-c-api.so` shows embedded piper-phonemize and eSpeak NG (statically linked GPL-3.0-or-later code; no dynamic `libespeak-ng` in `ldd`).
- Yet the catalog metadata declares the `piper` plugin license as `Apache-2.0 AND MIT`, class `free` (`scripts/plugin_catalog_metadata.py:450`; `docs/adr/0019-plugin-assets-contract.md:103-105`). **This is a pre-existing compliance/metadata gap, not caused by streaming; flag it to the orchestrator for a separate correction.** Piper streaming should not copy it.

**What is new for `piper-streaming`:**
- Plugin binary linked against eSpeak NG (and optionally piper-phonemize) is a combined GPL-3.0-or-later work: declare plugin license `GPL-3.0-or-later`, `license_class: free`, `license_url` to the GPL text, `source_url`/`source_revision` (our plugin source commit + espeak-ng pin), `build_recipe`; bundle `LICENSE.txt` plus eSpeak NG license and a corresponding-source offer (or source archive reference) for the exact espeak-ng/piper-phonemize revision. The `plugin.json`/catalog license fields and bundle license files are already supported (manifest validation requires a non-empty `LICENSE.txt` or `*-LICENSE.txt`).
- ORT 1.24.4 is MIT: include `onnxruntime-LICENSE.txt` in the bundle and keep `license` metadata accurate (e.g. `GPL-3.0-or-later AND MIT` for the plugin contains both). Sharing the model assets' license metadata: piper model descriptors are currently `license_class: unknown`; streaming descriptors must inherit that honest status and provenance (`source_url`, `source_revision`, `build_recipe`), not assert a license for the weights.
- GPL does not propagate into `voicegod`: the engine is a separate executable speaking gRPC (process isolation), and `make verify-ldd` must continue to show no TTS libraries in `voicegod`. Document the separation in the plugin/engine docs so packaging reviewers do not misread it as linking.
- Build-time splitter: if the catalog pipeline uses the upstream GPL `piper_tts` splitter script, treat it as a build tool and comply with its license for any distributed copy; preferable is our own splitter/qualifier implementation (the graph cut is a node partition at `z`), avoiding shipping/redistributing GPL Python code and avoiding runtime GPL dependency. The Python prototype in `/tmp/vg/piper-stream-spike` is not product code.

### 4.4 Builder image, glibc, arm64

- Reuse the existing packaging pattern (`cmd/voicego-engine-piper/build_bundle.py` + `scripts/native_bundle_common.py`): build for host arch in the digest-pinned **Debian 11** container used for catalog plugin builds, resolve non-glibc closure into `lib/`, set `$ORIGIN/lib` RPATH, verify required main libs, emit schema-2 `plugin.json` with `files`, license notices, config template and `voices: {mode: dynamic}`.
- Model the arch map on `arch_lib_subdir()` (`x86_64`/`amd64`, `aarch64`/`arm64`) and `LIB_FILES`/`MAIN_LIBS` (add `libonnxruntime.so`; add `libespeak-ng.so.1` if linked dynamically); locate ORT 1.24.4 tarballs for `linux-x64` and `linux-aarch64` in the build context and pin their SHA-256 in the build inputs (`plugins/upstreams.lock.json` or documented build recipe).
- Smoke matrix: add `piper-streaming` to `contrib/build/smoke-images.lock` for amd64 (`ubuntu-24.04`) and arm64 (`ubuntu-24.04-arm`) in the digest-pinned container; CI must run plugin conformance (`enginetest` binary check) and a quick synth on both arches. `min_voicego`/catalog publish follows the established 5-stage pipeline (`docs/PLUGIN_DISTRIBUTION.md`), with core published first only if a core release is introduced.
- glibc floor: same Debian 11 builder and bundled non-glibc libs as `piper`; do not introduce a newer glibc-linked `libespeak-ng` or `libonnxruntime`; verify `readelf -d`/`ldd` RPATH and that no system ORT/eSpeak library is picked up.

---

## 5. Delivery plan

### 5.1 Phase 0 — spike gaps to close first (gate for implementation)

1. **End-to-end daemon first-PCM probe (Go):** prototype loading the spike's pre-split `encoder.onnx`/`decoder.onnx` through ORT C API in a minimal Go plugin/SDK path (or test engine) and speaking over SSIP through the test daemon with the `null` sink; measure first `701`/first PCM p50/p95 for short/medium/long sentences vs `piper` baseline in the same harness, including phonemization, engine startup/preload, dispatch and sink buffering. This closes the spike's explicit gap (`spike:285-288`).
2. **Phonemizer binding:** direct espeak-ng cgo binding in Go; phoneme-id parity against `piper` on ru/en/de test phrases; `..`/state-leak regression; data-version compatibility with bundled `espeak-ng-data/`.
3. **Model qualification of all 5 catalog models:** split, measure decoder context/receptive field, round-trip max abs diff and duration, record `split.json`; especially `en_US-amy-low` (low quality) and the unmeasured Russian/German voices.
4. **arm64:** build ORT C API plugin on arm64 container, run smoke synth, measure first-PCM/RTF; confirm ORT 1.24.4 `linux-aarch64` headers/libs and espeak-ng arm64 build.
5. **Hybrid threshold:** confirm the encoder-duration switch (~2–3 s) and libpiper schedule (`ctx=12`, `first=32`, `min=24`, `max=256`, `share=0.5`) on the target host; check cancellation between windows and under backpressure.

Gate: if phonemizer parity or arm64 fails, decide fallback before Phase 1; if storage duplication is judged unacceptable, choose the runtime-split variant (Option B) instead of pre-split assets.

### 5.2 Phase 1 — streaming engine plugin (≈2–3 engineer-weeks)

- `cmd/voicego-engine-piper-streaming/`: config (`models_path`, `default_voice`, `default_language`, `num_threads`, preload), model scanner/load validation, ORT C API cgo wrapper (encoder/decoder sessions, deterministic defaults), native split-bundle loader, duration-based hybrid scheduler, windowed decoder with context, streaming `WritePCM` chunk loop, cancellation checks, per-voice LRU/preload if needed (follow piper semantics), `EngineInfo` caps (`SupportsCancel: true`, format S16LE mono sample rate from sidecar, IndexMarks/SSML false).
- Schema-2 manifest + `piper-streaming.example.toml`; `build_bundle.py`-style bundle builder with ORT + espeak-ng (+ license files) and arch mapping.
- Tests: unit scheduler/threshold/format; enginetest binary conformance; golden deterministic decode; race in plugin package; install-contract script.

### 5.3 Phase 2 — catalog, assets, integration, docs (≈1–2 engineer-weeks)

- Catalog tooling: standalone splitter/qualifier tool (Go or Python outside runtime) producing the 5 `piper_vits_streaming` archives + `split.json`; pipeline integration, provenance, checksums; extend `scripts/plugin_catalog_metadata.py`/`plugin_catalog_common.py` for the new engine (`ENGINE_ORDER`, `ENGINE_META`, `PLUGIN_KINDS`, `REQUIREMENT_SPECS`, `CONFIG_SCHEMA_FIELDS`, `PLUGIN_ASSETS`, `LICENSE_META`, `ENGINE_VERSION_PROVENANCE`); add upstreams/build-revisions pins; register in catalog build workflows and smoke matrix.
- Integration tests: catalog install/extract validation for `generic_tree` required globs; both engines installed simultaneously; `SET OUTPUT_MODULE piper-streaming`; voice listing/`X-VOICES`/`SET SYNTHESIS_VOICE`; STOP/CANCEL mid-stream; crash isolation (kill/poison streaming engine → 503 only for that engine); SSIP conformance.
- Docs: `docs/ENGINES.md` section, plugin/engine docs (what streaming is, hybrid threshold, model layout, GPL/license note), `docs/PLUGIN_DISTRIBUTION.md` update, CHANGELOG.

### 5.4 Phase 3 — optional hardening (≈0.5–1 engineer-week, only if justified)

- Add `piper_vits_streaming` validator in core (additive release, e.g. 2.9.0) and gate plugin/catalog `min_voicego`, if host-side structural validation is wanted.
- Optional runtime split of user-provided single-graph models into a cache directory (would remove the need to publish split copies and cut storage duplication) — only if the storage trade-off is rejected or users need arbitrary Piper models.
- Performance tuning on target hardware (threads, chunk cadence, CPU/underrun measurement); arm64 profiler pass.

**Total estimate:** ≈4–6 engineer-weeks for one engineer (optimistic, with existing piper scaffolding reused: bundle script, manifest/catalog machinery, SDK chunker, dispatch path), 6–8 engineer-weeks risk-adjusted including arm64, phonemizer parity, model qualification, GPL/notice packaging and review cycles. Suggested staffing: c-cpp-engineer (ORT cgo, espeak-ng binding, build bundle), go-engineer (plugin, scheduler, SDK integration), python-engineer (splitter/qualifier + catalog metadata), linux-platform-engineer (packaging/arm64/smoke), test-engineer (e2e/daemon tests), perf-engineer (latency/RTF gates), tech-writer (docs). No bake-off is needed for v1: the spike already resolved the algorithm question (split + window vs Paroli) with measurable data; a bake-off is only warranted if Phase 0 cannot establish phonemizer parity or arm64 behavior.

### 5.5 Required tests / smoke

- Go unit/property: schedule sizing (`first/min/max/share`, context 12), duration threshold boundary (encoder-duration switch), cancellation, format validation, malformed model rejection, `split.json` schema.
- Golden audio: deterministic full-vs-windowed equivalence within tolerance for all 5 models in qualification CI; seam/duration metrics recorded; stochastic runs tolerance/qualitative check only.
- Plugin conformance: `enginetest.CheckBinary` (binary name == engine name), config/template validation, `ValidatePluginAssetsAgainstManifest`, install dry-run and asset extraction with `generic_tree` required globs; `make gate` (build/test/vet/fmt + real-backend compiles) and race on plugin packages.
- E2E (`/live-test`, test daemon under `/tmp`, `null` sink, never production): first 701/PCM p50/p95 for short/medium/long vs piper; switching modules; both engines installed; STOP/CANCEL mid-stream with no wedge; crash isolation; `LIST SYNTHESIS_VOICES`/`X-VOICES`.
- Packaging: bundle contents + `ldd`/RPATH, no system lib leakage, license/source-offer files present; `make verify-ldd` for `voicegod`; amd64+arm64 smoke install and synthesis.
- Catalog: metadata build + manifest validation tests for the new engine; signed local catalog install test; `min_voicego` enforcement test (2.8.0 accepts, older rejects cleanly; if a new validator/2.9 gate is added, 2.8.x rejects cleanly).

### 5.6 Open risks and fallback

| Risk | Likelihood / impact | Mitigation / fallback |
|---|---|---|
| Phonemizer parity differs from Piper's piper-phonemize; eSpeak NG state bug (`..`) | Medium / high (audio quality) | Phase 0 parity corpus; sanitize text + mutex; fallback to vendored piper-phonemize (still GPL) |
| Unmeasured models (`amy-low`, `dmitri`, `thorsten`) fail or need larger context | Medium / medium | Automated qualification; publish only qualified models; `piper` remains available; record per-model context; reject unsupported |
| arm64 ORT/espeak build or RTF out of budget | Medium / medium | Phase 0 arm64 build/run; hybrid threshold; thread tuning; defer arm64 publication if needed (catalog is per-arch) |
| Storage duplication (~336 MB catalog, duplicate user models) rejected | Medium / medium | Phase 0 decision; fallback runtime split (Option B) or publish split assets only for selected voices |
| Two engines resident (two ORT processes) memory/CPU | Low/medium | Default lazy/controlled preload; document memory; measure in Phase 0; one engine default |
| Catalog/publish workflow churn for a second Piper-family engine | Low/medium | Phase 2 metadata extension with tests; reuse existing 5-stage pipeline; gated after 2.8.0 features |
| Pre-existing GPL metadata gap in `piper` bundle | Known / compliance | Separate correction task; ensure `piper-streaming` metadata is correct from day one; bundle license files |
| Safety/regression: any touch to piper or daemon core | Low by design | No piper edits; no core edits in v1; verify-ldd + conformance; test-daemon only |

**Fallback options** if the recommended path is blocked:
1. **Fallback to existing `piper`** (no streaming) while shipping nothing broken; the plugin design is additive and can land later.
2. **Clause-level splitting control** (no split models; sequential synthesis of clauses at commas/sentence boundaries): spike measured first clause 73.7 ms (irina) / 53.4 ms (lessac) including phonemize, but loses cross-clause prosody/continuity and duration changes slightly (`spike:208-218`). Only as a tactical fallback, not the product.
3. **Runtime split variant (Option B):** piper-streaming installs the unchanged Piper single-graph model archives (same upstream tarballs, own descriptors/paths) and splits encoder/decoder into its own cache at first load; removes catalog duplication but adds ONNX protobuf graph manipulation in the plugin and moves validation to load time.
4. **sherpa-onnx patch / libpiper**: only if direct ORT C API proves unworkable; both are larger scope/higher license coupling.

---

## 6. Metrics to validate (acceptance criteria for the implementation and rollout)

1. **First-PCM / first-701 end-to-end (daemon, null sink, same host/harness):** long utterances (≥8 s) first-PCM p95 reduction ≥40% vs `piper` baseline (spike target achieved 63–69% at engine level: irina 240.0→87.8 ms, lessac 330.4→103.5 ms); medium ≥25%; short p95 regression ≤5 ms (spike worst +1.3 ms). Measure p50/p95 on quiet host; retain all runs.
2. **Audio equivalence:** deterministic decode on all 5 models matches full-graph output within ≤1e-5 max abs diff (spike 9e-7) and 0 sample drift; duration within one VITS frame; no seam artifacts in listening/objective checks; stochastic runs checked for duration distribution and no clipping.
3. **RTF / CPU:** hybrid long total RTF p95 ≤1.25× baseline (spike 1.10–1.18×); short/medium with hybrid ≤~1.10× baseline on short; arm64 CPU usage and underrun count within budget on target hardware.
4. **Latency watchdogs/cancellation:** no first-chunk or inter-chunk wedge in e2e runs; CANCEL/STOP stops audio within one window/one sink chunk; existing SSIP conformance and dispatch tests unchanged.
5. **Coexistence/isolation:** both engines installed and active; forcing `piper-streaming` death yields `503 ERR ENGINE_DEAD` only for its triples; `piper` continues to synthesize; `SET OUTPUT_MODULE` switching and `X-VOICES` listings correct.
6. **Packaging/licensing:** amd64+arm64 bundle installs and synthesizes from catalog; `ldd`/RPATH self-contained; license files/source offer present; `make verify-ldd` shows `voicegod` links no TTS library; `min_voicego 2.8.0` enforcement verified (older hosts reject manifest cleanly; no core bump).
7. **Catalog/validator:** all 5 qualified model assets install through schema-2 `generic_tree` with required globs; malformed archive rejected before extraction; catalog build validation passes for the new engine; `split.json` provenance recorded.

---

## 7. Alternatives considered (summary)

| Option | Description | Verdict |
|---|---|---|
| **A (recommended)** | Separate `piper-streaming` plugin; pre-split ONNX model assets from catalog pipeline; direct ORT C API + eSpeak NG binding; native window scheduler; hybrid threshold; `generic_tree` layout; `min_voicego 2.8.0`; no core change | Best isolation, explicit validated asset format, smallest engine, no core bump; cost: separate plugin + duplicated model storage |
| B | Separate plugin; install unchanged Piper model archives and split at first load into cache | No catalog asset duplication and no new asset format, but ONNX graph surgery in Go and load-time qualification; good fallback if storage is a blocker |
| C | In-place dual path inside `piper` | Rejected: contradicts owner, mixes model formats/dependencies/licenses into stable `piper`, requires plugin-internal mode switching and new kind/validator; larger regression surface |
| D | Clause-level splitting (comma/sentence chunks) without split models | Tactical fallback only: simpler but loses prosody, adds pauses, duration changes; first clause 73.7/53.4 ms (`spike:208-218`) |
| E | Sherpa-onnx patched/extended for streaming | Rejected: no streaming API/phonemizer exports, vendored fork burden, still needs own scheduler |
| F | Paroli-style alignment or link libpiper (GPL C++) | Rejected: Paroli drift/seam pops (`spike:163, 262`); libpiper is heavy/GPL and not needed for the small deterministic split/scheduler |
| G | Add `piper_vits_streaming` validator in core v1 | Deferred optional Phase 3 (additive core release + `min_voicego` gate); not needed while `generic_tree` + catalog qualification + plugin load checks suffice |

---

## 8. Open questions for owner/orchestrator

1. **Storage duplication:** accept ~336 MB extra catalog storage and duplicate model footprints for a user installing both engines, or invest in runtime splitting (Option B) / a later additive importer? Recommendation: accept for v1; revisit if catalog size is a concern.
2. **GPL sign-off:** confirm that shipping a `GPL-3.0-or-later` `piper-streaming` plugin (with eSpeak NG/piper-phonemize) is acceptable, and schedule correction of the existing `piper` bundle's `Apache-2.0 AND MIT` metadata vs embedded eSpeak NG.
3. **Validator timing:** keep v1 on `generic_tree` (no core release) and revisit `piper_vits_streaming` in Phase 3, or require the validator from day one (core 2.9.0 before catalog)? Recommendation: `generic_tree` for v1.
4. **Hybrid threshold and preload defaults:** confirm ~2–3 s encoder-duration threshold is the product default, and whether `piper-streaming` ships `load = eager` or `lazy` by default (memory when both engines installed).
5. **Scope of voice set:** publish all 5 qualified Piper voices as streaming assets, or a smaller first wave (irina + lessac, the two benchmarked voices)? Recommendation: qualify all 5 in Phase 0; publish those that pass.
6. **Formal ADR:** if this direction is accepted, record it via `/adr` (decision, alternatives, consequences, metrics) and add the one-line entry to `docs/decisions.md`; this report is the input, not the ADR.

---

## Evidence index (source anchors)

- Engine discovery/name rules: `internal/plugin/discovery.go:32,40`; `internal/pluginmgr/manifest.go:37,447`; binary-name conformance `pkg/sdk/engine/enginetest/binary.go:80-91`.
- Schema-2 catalog/manifest and validators: `internal/pluginmgr/catalog_v2.go:425-431,660-716,696-735`; `internal/pluginmgr/manifest_assets.go:30-36,255-294`; `internal/pluginmgr/asset_extract.go:525-570,847-903`; `internal/pluginmgr/manifest.go:195-225,271-301`; `scripts/plugin_catalog_common.py:37,62,738-760,995-1050`; `docs/adr/0019-plugin-assets-contract.md:103-105`.
- Per-engine assets/ledger: `internal/pluginmgr/asset_ledger.go:20`; piper scanner `cmd/voicego-engine-piper/catalog.go:70-160`.
- SSIP engine/voice scoping: `internal/server/session.go:1408-1450,1993-2120,2443-2495,2765-2845`; `internal/server/enginedir.go`; `pkg/sdk/engine/catalog.go:116`.
- Streaming emission path: `pkg/sdk/engine/chunker.go:128-179`; `internal/dispatch/triple.go:596-604,1264-1275,1342-1372,1660-1720`.
- Engine protocol: `pkg/api/engine/v1/version.go:1-60`; piper caps/version `cmd/voicego-engine-piper/engine.go:20-23,361-389`.
- Catalog tooling engine registries: `scripts/plugin_catalog_metadata.py:26,38-48,89-115,409-434,450,529+,946-975,1005-1020,1300-1370,1444-1450,1624,1638`; `scripts/plugin_catalog_common.py` layout/binding validation; `plugins/upstreams.lock.json` (5 piper model archives, ~67 MB each); `plugins/build-revisions.json`; `docs/PLUGIN_DISTRIBUTION.md` 5-stage publish pipeline.
- Build bundle precedent: `cmd/voicego-engine-piper/build_bundle.py` (arch map, libs, licenses, schema-2 manifest); `scripts/native_bundle_common.py`; `contrib/build/smoke-images.lock`.
- Current core version: `CHANGELOG.md:3` (v2.8.2); base catalog min `scripts/plugin_catalog_common.py:37` (`2.8.0`); gating pattern `scripts/plugin_catalog_metadata.py:82-93,1638`.
- Spike measurements and caveats: `docs/reports/2026-12-24-python-piper-streaming-spike.md:12-17,71-80,110-143,145-163,208-235,236-250,260-288`.
- Baseline e2e latency: `docs/reports/2026-12-23-test-engineer-piper-e2e.md` (fresh daemon, preload 394.6 ms, SSIP short SPEAK total 93.2 ms, first 701 at 91.7 ms).
- Existing piper bundle contents/licenses: `build/piper-bundle/` (`libonnxruntime.so` 25,020,312 B, `libsherpa-onnx-c-api.so`, `onnxruntime-LICENSE.txt`, `sherpa-onnx-LICENSE.txt`; `strings`/`nm -D` checks described in §4).
