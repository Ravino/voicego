# Piper mid-sentence streaming — design brief

- Date: 2026-12-24
- Author: architect
- Status: design investigation only; no repository code changed
- Scope: piper engine (ONNX Piper VITS voices), follow-on in the 2.8 line
- Related: `docs/ROADMAP.md:382-408`, `docs/reports/2026-12-22-architect-plugin-distribution.md:505-545`,
  `docs/ENGINES.md:275-335`, `docs/adr/0019-plugin-assets-contract.md`

## 0. TL;DR

True mid-sentence streaming for Piper is feasible only with **split encoder/decoder
ONNX models** exported from training checkpoints. Existing catalog voices are
single-graph VITS ONNX and cannot stream within a sentence. Upstream
`export_onnx_streaming.py` does **not** use a KV cache (the roadmap wording is
inaccurate): streaming is encoder-over-whole-sentence followed by decoder windows
with overlap alignment and crossfade. Four of five curated catalog voices have
public checkpoints; `en_US-amy-low` does not. Recommended first step: a 5-day
Python/ONNX Runtime spike on `ru_RU-irina-medium` (plus `en_US-lessac-medium`)
that measures first-chunk latency, duration and seam quality against the same-run
1.1.0 baseline. Productize only if long-sentence first-audio p95 drops by at
least 40% without short-utterance or quality regression.

## 1. Current state and the real gap

The piper plugin (1.1.0, `cmd/voicego-engine-piper/engine.go:23`) uses
`sherpa-onnx-go-linux` under `piper_real` (`cmd/voicego-engine-piper/backend_real.go`).
`OfflineTts.GenerateWithCallback` delivers one callback per sentence with
`MaxNumSentences=1`; a single-sentence utterance produces exactly one callback
at end-of-inference (`cmd/voicego-engine-piper/doc.go:26-39`). Known baseline:
first chunk ~56 ms at `NumThreads=8`, ~74 ms at `NT=4` for short utterances
(`doc.go:17-24`); the roadmap quotes ~68 ms at NT=4; fresh-daemon e2e measured
91.7 ms to first `701 BEGIN` and 93.2 ms total
(`docs/reports/2026-12-23-test-engineer-piper-e2e.md`). Multi-sentence text
already streams sentence-by-sentence. The gap is specifically a **long single
sentence**: first audio waits for the whole sentence to decode.

The SDK already accepts arbitrary sub-sentence PCM chunks
(`pkg/sdk/engine/chunker.go:125-220`, `pkg/sdk/engine/engine.go`), so the host
protocol is not the blocker.

## 2. Question 1 — feasibility and required model assets

### 2.1 What upstream streaming export actually is

Upstream `rhasspy/piper` `src/python/piper_train/export_onnx_streaming.py`
(identical in `mush42/piper` `streaming` branch) splits VITS into two ONNX
graphs, opset 15:

- `encoder`: inputs `input`, `input_lengths`, `scales`, `sid`; outputs
  `z`, `y_mask` (and optional `g`). Runs posterior encoder, duration predictor
  and the monotonic-alignment/sampling path over the whole sentence.
- `decoder`: inputs `z`, `y_mask` (and optional `g`); output `output`. Runs
  flow + HiFi-GAN decoder over a slice of `z`, with dynamic batch/time axes.

There is **no KV cache**. "Streaming" means running the encoder once for the
whole sentence, then invoking the decoder on successive frame windows with
overlap, aligning windows by waveform cross-correlation (paroli uses L1
correlation, `compare_window=24`, `search_window=44`) and crossfading the seam.
Reference implementation: `marty1885/paroli` (MIT), `piper/piper.cpp`,
`piper/piper.hpp`. Paroli defaults: `chunkSize=45` frames, `padding=5` frames,
VITS upsample 256. At 22.05 kHz: 45 frames = 11,520 samples = 0.52 s audio;
threshold `chunkSize + 2*padding = 55` frames = 0.64 s; shorter sentences are
decoded whole with no chunking. First audio arrives after **encoder +
first decoder window** (no alignment needed for the first window).

### 2.2 Asset requirements and existing voices

Standard catalog piper assets (k2-fsa `vits-piper-*` tarballs) contain one
single-graph `*.onnx`; they cannot be made mid-sentence-streaming by runtime
configuration. Streaming requires per-voice re-export from the original
training checkpoint (`.ckpt`) using the streaming exporter, producing:

- `encoder.onnx`, `decoder.onnx`
- `tokens.txt`, `espeak-ng-data/`
- voice/config metadata (`<voice>.onnx.json` and/or `config.json` — exact
  naming to be fixed by the spike; it must retain `language`, sample rate,
  `phoneme_id_map`, `espeak.voice`, inference hyperparameters)

Checkpoint availability on Hugging Face `rhasspy/piper-checkpoints`:

| Catalog voice | Checkpoint available | Streaming asset |
|---|---|---|
| `ru_RU-irina-medium` | yes (e.g. `epoch=1999-step=300000.ckpt`, ~849 MB) | convertible |
| `en_US-lessac-medium` | yes | convertible |
| `de_DE-thorsten-medium` | yes | convertible |
| `ru_RU-dmitri-medium` | yes | convertible |
| `en_US-amy-low` | no (only `amy/medium` exists) | remains legacy single-graph; ONNX graph surgery is fragile and not recommended |

The existing `marty1885/streaming-piper` HF repo only contains `ljspeech`
models, not catalog voices. Streaming assets are therefore **new derived
artifacts**, not upstream k2-fsa downloads. Their dataset/model licenses are
currently recorded as unknown/upstream MODEL_CARD in catalog metadata
(`scripts/plugin_catalog_metadata.py:106-150`); provenance of the checkpoint
and conversion recipe must be added explicitly (see §4).

Phonemizer parity is a hard requirement: the Go/runtime path must produce the
same phoneme IDs as piper/sherpa for each model (`tokens.txt` +
`espeak.voice` + bundled `espeak-ng-data`). Version skew between espeak-ng and
model data is a classic source of wrong pronunciation.

### 2.3 Expected gain and quality risks

Gain is bounded by the encoder share of inference time; the spike must measure
encoder vs decoder split. It is largest for long sentences, approximately zero
for sentences below ~0.64 s audio (which decode whole), and may be slightly
negative on short utterances due to two sessions and reassembly overhead.
Chunked decoding also changes VITS flow/decoder receptive context and random
noise draws per window; seams are hidden by cross-correlation alignment and
crossfade, but output must be validated for duration drift, clicks and prosody.

Cheap control arm worth measuring in the same spike: splitting long sentences
into clauses/phrases and feeding existing single-graph models sequentially. No
new models or host changes; tests whether a simpler text-level split captures
most of the perceived latency win, at the cost of prosody resets.

## 3. Question 2 — runtime options

Hard invariant: only the engine plugin binary links native libraries;
`voicegod` links none (`make verify-ldd`). All options below live inside
`cmd/voicego-engine-piper` under a real build tag and self-contained bundle.

| Option | Pros | Cons | Bundle/dependency impact |
|---|---|---|---|
| **A. Direct ONNX Runtime C API via cgo in piper plugin** | Smallest own code surface; ORT C API is stable; reuses bundled `libonnxruntime.so` (already 25.0 MB, ORT **1.24.4**, SONAME `libonnxruntime.so`); Go owns state machine, cancellation and backpressure; supports legacy single-graph and split models; easy arm64 once ORT lib is pinned | Must vendor matching `onnxruntime_c_api.h` (headers are not in the sherpa Go module) and own phonemizer binding (vendor `piper-phonemize` MIT or bind espeak-ng directly); manual `OrtValue` lifetime; license review for espeak-ng GPL-3.0-or-later | ~neutral while ORT is reused; +phonemizer/espeak-ng libs if not already linked; can drop sherpa libs (~5.3 MB) after legacy retirement |
| **B. Vendor paroli** | MIT; chunked decoder, alignment, crossfade and phonemization already implemented; good algorithm reference | C++20/CMake app library, not a stable C ABI; built for ORT C++ 1.14/1.15, not 1.24.4; pulls xtensor/spdlog/fmt/piper_phonemize/espeak-ng; needs C shim + exception barrier; heavier arm64 cross-build and maintenance risk | Larger binary and build surface; likely duplicates or forces rebuild of ORT; pipeline gains CMake/C++ deps |
| **C. Patch/fork sherpa-onnx** | Keeps current C++ stack, phonemizer and Go binding; familiar upstream | Fork + C++ streaming API + regenerated Go wrappers for both arches; must build sherpa from source instead of pinned release; upstream acceptance unlikely; highest maintenance and supply-chain cost | Replaces prebuilt k2-fsa dependency with a project fork; largest pinning/build burden |

Recommendation: **Option A**, using paroli only as the algorithm reference, not
vendored code. Keep the existing sherpa path for legacy single-graph voices in
plugin 1.2.0 (dual path) while streaming split models go through direct ORT;
retire sherpa later only after phonemizer parity and legacy convergence. Both
paths must load the same bundled `libonnxruntime.so` (pin one ORT version; do
not ship two same-SONAME copies). License/provenance review for espeak-ng must
be complete before productization: catalog currently declares piper plugin
license as `Apache-2.0 AND MIT` (`scripts/plugin_catalog_metadata.py:448-458`),
while espeak-ng is GPL-3.0-or-later and `OHF-Voice/piper1-gpl` embeds it.

## 4. Question 3 — plugin, catalog and version impact

### 4.1 Version gates

- Plugin version bump `1.1.0` → `1.2.0` (`cmd/voicego-engine-piper/engine.go:23`).
- New asset layout validator, e.g. `piper_vits_streaming`, must be allowlisted
  in Go host (`internal/pluginmgr/manifest_assets.go:33,255`,
  `internal/pluginmgr/asset_extract.go:531`) and Python catalog
  (`scripts/plugin_catalog_common.py:62,748`), enforcing exactly two root ONNX
  files (`encoder.onnx`, `decoder.onnx`), `tokens.txt`, `espeak-ng-data/`, and
  the chosen config metadata file.
- Manifest declares the new validator; `compatibility.min_voicego` must be the
  first core release shipping that validator. Older hosts reject the plugin
  manifest (`internal/pluginmgr/manifest.go:213-215`). Catalog descriptors use
  `requires_plugin` matching released plugin versions and the same
  `min_voicego`; core validator release must land before plugin 1.2.0 and
  catalog publication (like the 2.8.1 pattern in
  `scripts/plugin_catalog_metadata.py:86-93`).
- Oiled hosts with plugin 1.1.0 safely ignore streaming directories: the
  legacy scanner requires exactly one root `*.onnx`, so two ONNX files are
  skipped (`cmd/voicego-engine-piper/catalog.go`).

### 4.2 Schema-2 asset descriptors

Catalog schema stays 2; unknown additive fields remain compatible. New model
descriptors add a layout pin `piper_vits_streaming` and normal schema-2 fields
(`id`, `kind: model`, `asset_version`, `requires_plugin`, `min_voicego`,
`language`, `voice`, `license`, `source_url`, `source_revision`,
`build_recipe`, `install_path`, `artifacts`). Models stay architecture-neutral
(universal ONNX assets usable on amd64 and arm64). `runtime_config` schema 1
needs no new user-facing knobs; keep chunk sizes internal constants for 1.2.0
(if exposed later, require schema bump/additive fields).

### 4.3 Voice identity when legacy and streaming coexist

Conformance forbids duplicate voice names; the engine scan currently skips
duplicate names in scan order. Streaming assets derive the same voice name
(`ru_RU-irina-medium`) and language from metadata, so:

- Recommended: keep the same catalog asset ID and voice identity, bump
  `asset_version` (e.g. `2.0.0`), use a distinct `install_path` (e.g.
  `vits-piper-ru_RU-irina-medium-streaming`), set old descriptor
  `requires_plugin` upper bound `<1.2.0` and new descriptor `>=1.2.0 <2.0.0`
  so exactly one descriptor per ID is applicable on any host/plugin pair.
- Engine scan must deterministically prefer streaming over legacy when both
  directories are installed, and expose at most one voice per
  `(language, name)`; conformance test must cover both-installed state.
- If asset replacement is desired instead of coexistence, use `replaces`
  semantics (`internal/pluginmgr/asset_ops.go:1032-1155`); note catalog
  `descriptor(id)` returns one descriptor per ID, so applicability ranges must
  not overlap.

### 4.4 arm64, reproducibility, pinning

- Build both `linux-amd64` and `linux-arm64` plugin bundles with ORT and
  phonemizer libs; extend the existing bundle build/smoke matrix and
  `readelf`/`ldd` checks (`cmd/voicego-engine-piper/build_bundle.py`).
- Add a checkpoint-export recipe (containerized, pinned Python, torch, onnx,
  piper fork commit, opset 15) and lock entry under `plugins/upstreams.lock.json`
  (`kind: models`, recipe e.g. `export-piper-streaming-v1`) with checkpoint
  URL/revision/sha256 and expected artifact sha256/size.
- Update `plugins/build-revisions.json` with piper `1.2.0` source revision;
  `scripts/plugin_build_revisions.py` already keys on
  `(engine, plugin_version)` and fails closed.
- Verify conversion determinism: two independent exports should be compared;
  if torch/onnx nondeterminism prevents identical bytes, pin the recipe and
  record artifact hashes. License/class metadata must reflect checkpoint
  provenance (currently piper model assets are `license_class: unknown`,
  `source_revision: tts-models`).

## 5. Question 4 — host/SDK impact

### 5.1 Already supported, no protocol change

`Sink.WritePCM` accepts arbitrary buffers in a fixed format; the SDK chunker
re-frames to ~20 ms, emits the first slice immediately (even if smaller than
target), and propagates backpressure synchronously through the gRPC stream
(`pkg/sdk/engine/chunker.go:125-220`). No engine.proto, server or SSIP change
is required. The engine should still slice decoder-window output into ~20–50 ms
writes so cancellation, backpressure and memory stay bounded; first-write
latency is unchanged because the first slice is sent as soon as the first
decoder window completes.

### 5.2 Engine stream state machine and invariants

```
IDLE --Synthesize--> ENCODING --ok--> DECODING --last window--> FLUSHING --> DONE
  ^                    |                |                          |
  +---- cancel/error --+----------------+--------------------------+--> CANCELLED / FAILED
```

- One synth at a time (existing serializer); reuse cold-load grace, epoch
  supersession and LRU residency unchanged.
- Fixed PCM format (sample rate/1 channel/S16LE) across all writes of a call;
  contiguous non-overlapping output emitted exactly once; sample count
  monotonic; bounded buffers: at most one decoder window plus alignment
  context (chunkSize + 2*padding frames); no WritePCM after Synthesize returns.
- Cancellation checked before encoder start, between decoder windows and
  between PCM slices; `WritePCM` error aborts decoding (FAILED unless
  cancellation is already requested). `SupportsCancel=true` unchanged.
- Remove overlap before crossfade so aligned samples are not played twice;
  output duration must match single-graph reference within VITS frame
  tolerance (22.05 kHz, hop 256 → 11.6 ms).
- Index marks/SSML support remain unsupported (`SupportsIndexMarks=false`,
  `cmd/voicego-engine-piper/sanitize.go`).

### 5.3 First-chunk expectation and cancel latency

- First audio: encoder(full sentence) + first decoder window (no alignment on
  first chunk). Multi-sentence text still benefits from existing per-sentence
  segmentation; the improvement is concentrated in long single sentences.
- For sentences shorter than ~0.64 s audio, expect no chunking and possibly
  small overhead; acceptance must bound short-utterance regression.
- Cancel: current sherpa path aborts only at sentence boundaries. Streaming
  checks cancellation between windows/slices; worst case is completion of the
  current decoder window's compute (not its 0.52 s of audio) plus host
  propagation. Target cancel-to-last-audio ≤ 50 ms after host cancel on warm
  models.

## 6. Question 5 — phased plan, effort, risks

| Phase | Scope | Effort | Exit criterion |
|---|---|---|---|
| 0. Export validation | Convert `ru_RU-irina-medium` and `en_US-lessac-medium` checkpoints with pinned streaming export; inspect ONNX I/O, config/tokens phonemizer parity; load and run under ORT 1.24.4; prove conversion determinism | 1–2 days | Both split models run in Python; reference waveform/duration comparable |
| 1. Timeboxed spike | Python prototype: paroli-style chunking (45/5, try 30/5, 20/5), alignment + crossfade; fixed corpus; same-run baseline; optional clause-split control | 3–5 days (hard timeout) | Acceptance metrics (§7) met or clear no-go |
| 2. Go/cgo prototype | Direct ORT C API wrapper under new build tag, phonemizer binding, dual path with sherpa; warm test daemon traces; cancellation/backpressure | 1–2 weeks | E2E first-chunk/cancel/quality parity with Python prototype |
| 3. Productize | Host+catalog validator, schema-2 assets, locks/revisions, arm64 bundle, scan preference/dedup, traces, tests, docs, ADR, release sequencing | 2–4 weeks | Catalog install on fresh daemon, arm64 smoke, conformance and gate pass |

Risks: seam clicks/prosody artifacts; duration drift; encoder share caps gain;
short-utterance regression; missing `amy-low` checkpoint; espeak-ng GPL and
checkpoint license review; phonemizer version skew; ORT ABI mismatch between
sherpa and direct path; arm64 build/latency; two-session RSS; conversion
nondeterminism; catalog duplicate-voice handling; release ordering between core
validator, plugin 1.2.0 and catalog.

## 7. Question 6 — recommendation and spike acceptance metrics

**Yes, a timeboxed Python spike is the right first step**, before any Go/cgo or
catalog work. It is cheap, can run on the existing model files/checkpoints, and
answering the latency ceiling and seam-quality question is the only reliable
go/no-go for a multi-week productization. Hard timebox: 5 working days; report
even on failure.

Spike scope: primary `ru_RU-irina-medium`, secondary `en_US-lessac-medium`;
reference host with fixed conditions; same-run baseline through current
sherpa 1.1.0 path AND Python single-graph reference; NT=8 and NT=4; warm
models; 10 warmup + 50 measured reps per text; record encoder wall time,
first-window time and full duration. Corpus: 12 fixed texts (ru+en), 4 short
(≤1.5 s audio, include one below the 0.64 s chunk threshold), 4 medium
(~4–8 s single sentence), 4 long (≥12 s single sentence or paragraph with a
long clause). Optional zero-cost control: clause-split single-graph baseline.

Outcome metrics and proposed acceptance thresholds (owner/orchestrator to
approve before spike):

| Metric | Threshold to proceed |
|---|---|
| First PCM latency, long sentences (≥8 s audio) | p95 reduction ≥40% vs same-run baseline (and report p50/p95/worst; stretch target p95 ≤50 ms if achievable) |
| First PCM latency, medium sentences | p95 reduction ≥20% |
| First PCM latency, short utterances (≤1.5 s) | p95 regression ≤5 ms and ≤10% of baseline; worst ≤100 ms |
| Output duration | median difference ≤1 VITS frame (11.6 ms) vs reference; no truncation; ratio 0.98–1.02 |
| Seam quality | no audible clicks in 20 boundary checks; seam discontinuity metric (max local second difference in ±5 ms window) p99 ≤3× non-seam baseline and no seam >6×; blind A/B shows no artifacts |
| Compute / memory | whole-utterance RTF p50/p95 ≤1.15× baseline; session load ≤1.5×; RSS ≤1.3×; encoder share reported |
| Cancellation (prototype) | abort observed between chunks; cancel-to-last-audio ≤ one window compute + 50 ms |
| Reproducibility | two independent pinned exports yield identical sha256, or deterministic-recipe variance is measured and artifact hash pinned |

Go/no-go: proceed to Phase 2 only if long-sentence first-chunk improvement
≥40%, short regression within budget, and duration/seam criteria pass on both
voices. If the gain is below threshold or seams fail, do not productize
streaming; evaluate the clause-split control as a smaller follow-up and keep
piper 1.1.0. After Phase 1, if direct ORT C API vs a sherpa patch remains
genuinely contested, the orchestrator may request a short bake-off; no bake-off
is needed before the spike.

## 8. Open questions / decisions for orchestrator and owner

1. Is the target for "true streaming" strict (must be encoder/decoder split)
   or is clause-level text splitting an acceptable 2.8.x interim if it meets
   first-chunk goals?
2. License/provenance approval for streaming assets derived from
   `rhasspy/piper-checkpoints` and for bundling GPL-3.0-or-later espeak-ng in
   the piper plugin (and whether existing `Apache-2.0 AND MIT` metadata must
   change).
3. Whether `en_US-amy-low` remaining non-streaming is acceptable, or whether
   an alternative checkpoint/source must be sought.
4. Core release version that will carry `piper_vits_streaming` (determines
   `min_voicego` on plugin 1.2.0 and catalog descriptors).
5. Whether legacy single-graph and streaming models should coexist in the
   catalog (same ID/new asset_version, distinct install paths) or stream asset
   should replace legacy via `replaces`.

## 9. Evidence and citations

Repository:
- `docs/ROADMAP.md:382-408` (Path A piper off sherpa; streaming backlog)
- `docs/reports/2026-12-22-architect-plugin-distribution.md:505-545` (§5.1 onnx
  wrapper/piper legacy; streaming is additive engine-side work)
- `cmd/voicego-engine-piper/engine.go:23`, `backend_real.go:90-167`,
  `doc.go:17-39`, `catalog.go`, `build_bundle.py`, `sanitize.go`
- `pkg/sdk/engine/chunker.go:125-220`, `pkg/sdk/engine/engine.go`
- `internal/pluginmgr/manifest_assets.go:33,255`,
  `internal/pluginmgr/asset_extract.go:531`,
  `internal/pluginmgr/catalog_v2.go:665-693`,
  `internal/pluginmgr/asset_ops.go:1032-1155`, `internal/pluginmgr/install.go:487-536`
- `scripts/plugin_catalog_common.py:62,748`, `scripts/plugin_catalog_metadata.py:86-93,106-150,411-458,1310-1360`
- `plugins/upstreams.lock.json`, `plugins/build-revisions.json`,
  `docs/PLUGIN_DISTRIBUTION.md`, `docs/ENGINES.md:275-335`,
  `docs/reports/2026-12-23-test-engineer-piper-e2e.md`
- Local bundle inspection: `build/piper-bundle/lib/libonnxruntime.so`
  (25,020,312 B, ORT 1.24.4); local model
  `~/.local/share/voicego/models/vits-piper-ru_RU-irina-medium/`

Upstream (fetched 2026-12-24):
- `https://raw.githubusercontent.com/rhasspy/piper/master/src/python/piper_train/export_onnx_streaming.py`
  and `mush42/piper/streaming` same path: VitsEncoder/VitsDecoder, opset 15,
  no KV cache
- `https://raw.githubusercontent.com/marty1885/paroli/master/README.md`,
  `piper/piper.cpp`, `piper/piper.hpp`, `CMakeLists.txt`, `LICENSE`:
  chunkSize=45, padding=5, upsample 256, alignment windows, MIT
- `https://raw.githubusercontent.com/rhasspy/piper-phonemize/master/README.md`:
  upstream moved to `OHF-Voice/piper1-gpl` (GPL-3.0 COPYING, embedded
  espeak-ng)
- Hugging Face `rhasspy/piper-checkpoints` tree and
  `rhasspy/piper-voices` (checkpoint presence matrix; `amy-low` has no
  checkpoint), `marty1885/streaming-piper` (ljspeech only)
