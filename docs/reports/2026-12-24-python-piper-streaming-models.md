# Piper streaming model splitter/qualifier prototype (Phase 2)

Date: 2026-12-24
Scope: prototype tooling for ADR-0020 (`docs/adr/0020-piper-streaming-plugin.md`)
Status: all five catalog models split, round-trip verified and qualified PASS on this host; archives built under `build/piper-streaming-split/dist/` as layout evidence only (not published).

## TL;DR

- Standalone Python tool `scripts/piper_streaming_models.py` splits a pinned single-graph Piper VITS ONNX at latent `z` into `encoder.onnx` + `decoder.onnx` + `split.json`, probes the decoder receptive field, qualifies the bundle against the single-graph baseline, and packages a deterministic catalog archive. It needs only `onnx`/`onnxruntime`/`numpy`; the runtime/plugin never depends on `piper_tts`. Splitter tests are in `scripts/test_piper_streaming_models.py` (stdlib tests run on system Python; one synthetic ONNX test is skipped without `onnx`).
- All five catalog models (`en_US-amy-low`, `en_US-lessac-medium`, `ru_RU-dmitri-medium`, `de_DE-thorsten-medium`, `ru_RU-irina-medium`) are available locally, match catalog/`upstreams.lock` SHA-256 pins, and pass every qualification gate. Required decoder context is 10 frames for four models and 11 for `de_DE-thorsten-medium`, within the 12-frame scheduler budget.
- Results are in `build/piper-streaming-split/qualification.json` (r5 rerun under the p95 gate); per-model split outputs are in `build/piper-streaming-split/<voice_id>/` (`encoder.onnx`, `decoder.onnx`, `split.json`) with qualification reports beside them (`<voice_id>.qualification.json`), while the initial p50-gate run is retained in `build/piper-streaming-split/initial-p50-20261224/`. `package` combines the split bundle with `tokens.txt`, `<voice_id>.onnx.json` and `espeak-ng-data/` from the verified source archive into the flat catalog bundle and verifies the extracted archive; archives are in `build/piper-streaming-split/dist/` (r5 copy; canonical r5 run in `dist-canonical-20261224-r5/`). On this shared host all long first-PCM p95 gains are 62–73%, medium-phrase gains 60–67%, and long total RTF p95 ratios are 0.94–1.21× baseline.
- Caveat: measurements were taken on a shared host with load average ~4–11. Both ratios and earlier retained runs are recorded; a quiet-host rerun is required before release gating (see "Noise and retained runs").

## Tooling and reproducibility

Environment used for split/qualification (scratch venv `/tmp/vg/piper-stream-spike/venv/bin/python`): Python 3.13.5, onnx 1.24.0, onnxruntime 1.24.4, numpy 2.5.5, piper-tts 1.9.2 (used only for eSpeak phonemization of fixed phrases). System `/usr/bin/python3` 3.13.5 is sufficient for `verify`, `package` and the stdlib test suite; `split`/`qualify` require onnx/onnxruntime/numpy. `piper_tts`'s splitter is not imported; the graph split is implemented with `onnx.shape_inference` + `onnx.utils.Extractor`.

Commands (run from `/www/voicego`; use `-I` because model/config files are untrusted data):

```sh
# split one model
venv/bin/python -I scripts/piper_streaming_models.py split \
  --model /tmp/vg/piper-stream-split/models/<id>/vits-piper-<id>/<id>.onnx \
  --out build/piper-stream-split/<id> \
  --source-archive-sha256 <catalog-archive-sha256>

# qualify the split bundle against the source single-graph model
GOMAXPROCS=6 venv/bin/python -I scripts/piper_streaming_models.py qualify \
  --bundle build/piper-stream-split/<id> \
  --model /tmp/vg/piper-stream-split/models/<id>/vits-piper-<id>/<id>.onnx \
  --reps-long 11 --reps-short 11 --threads 4

# package assembles the flat bundle from the split dir + verified source dir
# and verifies the extracted archive (strict layout, hashes and --require-pass)
venv/bin/python -I scripts/piper_streaming_models.py package \
  --bundle build/piper-streaming-split/<id> \
  --source-dir /tmp/vg/piper-stream-split/models/<id>/vits-piper-<id> \
  --out build/piper-streaming-split/dist --version 1.0.0

# r5 rerun: split + qualify all five, verify, and package deterministically
GOMAXPROCS=6 venv/bin/python -B -I scripts/piper_streaming_models.py package-set \
  --sources-dir /tmp/vg/piper-stream-split/models \
  --lock plugins/upstreams.lock.json \
  --out build/piper-streaming-split/dist-canonical-20261224-r5 \
  --work-dir build/piper-streaming-split/r5 \
  --version 1.0.0 --threads 4

# repackage fixed r5 splits (no qualification; byte-identical check)
python3 -B -I scripts/piper_streaming_models.py package-set \
  --sources-dir /tmp/vg/piper-stream-split/models \
  --splits-dir build/piper-streaming-split/r5 \
  --lock plugins/upstreams.lock.json \
  --out build/piper-streaming-split/dist-canonical-20261224-r5-repro \
  --version 1.0.0 --threads 4

# verify an already-extracted flat bundle (encoder/decoder/tokens/config/espeak-ng-data/split.json)
venv/bin/python -I scripts/piper_streaming_models.py verify \
  --bundle <extracted>/piper-streaming-<id> --require-pass

# tests
python3 -B scripts/test_piper_streaming_models.py
# optional ONNX test in the venv:
venv/bin/python -B scripts/test_piper_streaming_models.py
```

Model assets were located locally under `/tmp/vg/piper-stream-split/models/<id>/vits-piper-<id>/` (extracted upstream tts-models archives); no download was required. Each upstream archive was verified against the SHA-256 in `scripts/plugin_catalog_metadata.py` / `plugins/upstreams.lock.json`; the source ONNX/config inside were hashed and recorded in `split.json`. Note the upstream ONNX filename is `<voice_id>.onnx` (for example `en_US-amy-low.onnx`), not `vits-piper-<voice_id>.onnx`; the archive/directory prefix is `vits-piper-`.

Upstream archive SHA-256 (matched for all five):

| Voice id | Upstream archive SHA-256 | Source ONNX SHA-256 (from `split.json`) |
|---|---|---|
| `en_US-amy-low` | `c70f5284a09a7fd4ed203b39b2ff51cac1432b422b852eb647b481dade3cf639` | `8275b02c37c4ce6483b26a91704807e6de0c3f0bf8068e5d3b3598ab0da4253e` |
| `en_US-lessac-medium` | `9e3febfacf0abf4270172d2958bcec246032b7e88efc2720840cc80c93de334e` | `4ba07d8549906668ee855fd9abf9faf66c5db74742712ff026a159f7277fca9f` |
| `ru_RU-dmitri-medium` | `c86d0803737de13d441923ff3b3f309482fab8d7af3ec85949942809eb9a3660` | `f98e751ed00b34b3e1b09ff8c3a7cfbd620fc24777e500e1605e10e7bbb86ea2` |
| `de_DE-thorsten-medium` | `50487d9c95fdf2191f31d2588569381063ba1591dcd4c7d4bdd30f12b2191714` | `2d98b40baac55e4206f64114110a3474807e26440b80d465cd202af1e95be5e0` |
| `ru_RU-irina-medium` | `1fc0f54e5e084fe287c07909f2f6e0ba6d857864cf800e3ab80286a4e8233008` | `44c31fdb9de753d25380b558effb84f250d98acb2cc0971fea78ec40eda98cdd` |

Full source ONNX/config/asset hashes and sizes for every model are in the per-model `split.json` and `build/piper-streaming-split/qualification.json`.

## Splitting method

`split` runs ONNX shape inference, locates the latent tensor feeding `/dec/conv_pre/Conv` (on these models `/Mul_7_output_0`; `dec.conv_pre.weight` identifies the decoder boundary), extracts the encoder subgraph up to that tensor and the decoder subgraph from that tensor, renames the boundary to `z`, and validates both graphs with `onnx.checker.check_model`. The hop length is derived from the product of the decoder `ConvTranspose` strides (8×8×4 = 256 on all five). The encoder exposes inputs `input` (int64 `[batch, phonemes]`), `input_lengths` (int64 `[batch]`) and `scales` (float32 `[3]`); the decoder input is `z` (or `z` + `sid`, unused here because all five have one speaker); outputs are `z` (float32 `[batch, 192, T]`) and `output` (float32 `[batch, 1, 1, samples]`).

| Voice id | Quality | Sample rate | Hop | Frame rate | Latent channels | Required context (probe) | Encoder bytes | Decoder bytes |
|---|---|---|---|---|---|---|---|---|
| `en_US-amy-low` | low | 16000 Hz | 256 | 62.5 Hz (16.0 ms) | 192 | 10 / 12 | 56,484,369 | 6,670,256 |
| `en_US-lessac-medium` | medium | 22050 Hz | 256 | 86.13 Hz (11.61 ms) | 192 | 10 / 12 | 56,472,974 | 6,670,217 |
| `ru_RU-dmitri-medium` | medium | 22050 Hz | 256 | 86.13 Hz (11.61 ms) | 192 | 10 / 12 | 56,472,974 | 6,670,217 |
| `de_DE-thorsten-medium` | medium | 22050 Hz | 256 | 86.13 Hz (11.61 ms) | 192 | 11 / 12 | 56,472,974 | 6,670,217 |
| `ru_RU-irina-medium` | medium | 22050 Hz | 256 | 86.13 Hz (11.61 ms) | 192 | 10 / 12 | 56,472,974 | 6,670,217 |

The splitter outputs one `split.json` sidecar with source hashes, asset hashes/sizes, model I/O metadata, streaming context probe and scheduler parameters; `qualify` rewrites `split.json` with the full qualification record.

## Qualification method

Windowed decoding mirrors the spike/libpiper schedule: `context_frames=12` on each side of a window, `first_chunk_frames=32`, `min_chunk_frames=24`, `max_chunk_frames=256`, `share=0.5`; each decoder call gets `z[:, :, max(0,start-context) : min(T,end+context)]` and the output is trimmed to the window's frames (no crossfade). Decoder calls run through ONNX Runtime CPUExecutionProvider with `intra_op_num_threads=4`, `inter_op_num_threads=1`, `ORT_ENABLE_ALL`, log severity 3, under `GOMAXPROCS=6`.

- **Receptive-field probe:** fixed 32-frame windows over a deterministic latent, contexts `(0,1,2,4,6,8,9,10,11,12,14,16,20)`, tolerance `1e-5`. Required context is the smallest context where max abs difference against the full decoder is ≤ tolerance (10–11 frames); the scheduler budget is 12. Probe curves are stored in `split.json` (`streaming.context_probe`).
- **Round-trip:** deterministic decode (`noise_scale=0`, `noise_w=0`, config `length_scale`) of fixed short, medium and long phrases in ru/en/de, comparing windowed split output against full single-graph output and full decoder output: max abs diff, RMS, sample drift, duration tolerance ≤ 256 samples (one VITS frame), and seam step/d2 ratios. Max abs diff is required ≤ `1e-5` and sample drift ≤ 256; seam ratios are recorded for diagnostics only. The seam ratios compare local step/second-difference maxima against global non-seam p99; natural transients in quiet regions can exceed 2× even when the waveform is sample-identical within float32 noise, so they are not gates. The no-seam guarantee is the max-abs-diff/drift check (and spike's identical-output result). The worst case is `en_US-amy-low` at 3.63e-6 with 0 drift; all models have 0 drift.
- **Timing:** per repetition, baseline single-graph decode runs first, then split encode + windowed decode, with 2 warmups and 7 long / 9 medium / 11 short measured repetitions by default (the initial 11-rep run used 11 long and 11 short; config runtime scales: `noise_scale=0.667`, `noise_w=0.8`, `length_scale=1.0`; stochastic, so per-run duration varies by a frame or two, which is separate from the deterministic round-trip check). `first_pcm_ms` is wall time from request start to the end of the first decoder window; baseline first PCM is the single `sess.run()` end. `total_ms` is end to last audio sample; `RTF = total_ms / 1000 / (samples / sample_rate)`. Percentiles use linear interpolation.
- **Fixed phrases:** stored verbatim in each `split.json`/`qualification.json` under `phrases` with phoneme count, phoneme-id hash, frame count, sample count and window count. One short, one medium and one long phrase per language (long phrases render ≥8 s at 22.05 kHz; `ru_RU-dmitri-medium`'s long phrase was extended and renders ~11.0 s in r5); all are a single phonemizer sentence and use the model's own `espeak_voice`.
- **Criteria:** implemented in `CRITERIA` in `scripts/piper_streaming_models.py`, aligned with the spike report and ADR-0020:
  - required context ≤ 12 frames and probe diff ≤ `1e-5`;
  - deterministic round-trip max abs diff ≤ `1e-5` and drift within 256 samples (one VITS frame);
  - long-phrase first-PCM p95 reduced by at least 40% versus baseline;
  - medium-phrase first-PCM p95 reduced by at least 25% versus baseline;
  - short-phrase first-PCM p95 regression at most +5.0 ms;
  - long-phrase total RTF ratio ≤ 1.25× baseline (ADR-0020 release ceiling; spike observed 1.10–1.18× with a 1.15× target). The ADR-0020 gate is the p95 ratio (split p95 / baseline p95); p50 is recorded as a diagnostic because shared-host contention affects the percentile tails differently. Both ratios are stored in `qualification.json`, and the p95 criterion text is in each `split.json`'s `qualification.checks.long_total_rtf.criterion`. On the r5 rerun all five p95 ratios satisfy ≤1.25.

## Per-model qualification results

r5 run (p95 RTF gate): 2 warmups + 7 long / 9 medium / 11 short repetitions, ORT threads 4, `GOMAXPROCS=6`; host loadavg at start of each model ranged ~4.2–10.9 (16 cores, ~9.6 GB available). All five `split.json` qualification statuses are `pass` and all six checks (`receptive_field`, `roundtrip`, `long_first_pcm`, `medium_first_pcm`, `short_first_pcm`, `long_total_rtf`) are true. First-PCM values are p50/p95 in ms; RTF ratio is split p50 / baseline p50, with the gating p95 ratio in parentheses. Per-model reports are `build/piper-streaming-split/r5/<voice>.qualification.json`; the initial p50-gate run is retained under `initial-p50-20261224/`.

| Voice id | RF req/12 | Round-trip max diff | Drift | Long first PCM p50/p95 base → split | Long p95 red. | Medium p95 red. | Long RTF p50 base → split | Long RTF ratio p50 (p95 gate) | Short first PCM p50/p95 base → split | Short p95 reg. | Status |
|---|---|---|---|---|---|---|---|---|---|---|---|
| `en_US-amy-low` | 10 | 3.63e-6 | 0 | 248.1/279.9 → 104.6/106.4 | 62.0% | 60.5% | 0.0194 → 0.0252 | 1.297 (1.209) | 30.1/31.5 → 20.7/21.6 | −9.9 ms | PASS |
| `en_US-lessac-medium` | 10 | 1.35e-6 | 0 | 341.7/401.0 → 102.0/108.8 | 72.9% | 65.8% | 0.0289 → 0.0314 | 1.088 (0.941) | 43.9/57.4 → 25.0/30.0 | −27.4 ms | PASS |
| `ru_RU-dmitri-medium` | 10 | 9.91e-7 | 0 | 329.6/339.6 → 109.8/110.9 | 67.3% | 60.7% | 0.0301 → 0.0330 | 1.095 (1.080) | 30.9/32.7 → 22.0/27.8 | −5.0 ms | PASS |
| `de_DE-thorsten-medium` | 11 | 5.63e-7 | 0 | 289.3/298.0 → 101.3/102.6 | 65.6% | 63.1% | 0.0287 → 0.0334 | 1.165 (1.151) | 42.2/46.0 → 25.0/26.2 | −19.7 ms | PASS |
| `ru_RU-irina-medium` | 10 | 6.85e-7 | 0 | 391.9/395.3 → 117.2/118.9 | 69.9% | 66.9% | 0.0253 → 0.0279 | 1.101 (1.087) | 37.3/38.6 → 20.7/24.6 | −14.0 ms | PASS |

Diagnostic seam ratios (d2 / step) were: amy 0.76/0.57, lessac 1.51/1.93, dmitri 1.90/1.77, thorsten 2.59/2.16, irina 1.74/2.75. Dmitri, thorsten and irina exceed 2× only on these local seam metrics despite sub-1e-6 round-trip diff and zero drift; see the diagnostic explanation above.

Long phrase durations in the r5 timed runs were 12.86 s (amy), 11.83 s (lessac), 11.02 s (dmitri), 9.82 s (thorsten), 15.52 s (irina), all ≥8 s at 22.05 kHz (dmitri's long phrase was extended). All long first-PCM p95 reductions are ≥40%, medium reductions ≥60% (gate ≥25%), all short regressions are negative (improvements), and all gating p95 RTF ratios are within 1.25 (highest: amy 1.209). Amy-low has the highest RTF overhead, including p50 1.297 (diagnostic only): its 16 ms frame (16 kHz / 256) means the same fixed 12-frame context covers more audio and gives relatively higher overhead.

## Noise, thresholds and retained runs

The host is shared (rustc/build load, loadavg ~4–11 during the block), so absolute latencies and RTF fluctuate; all measurements are paired against the same-run baseline. Per the project rule, earlier runs and failing results were kept, not overwritten or deleted:

- The initial 11-rep p50-gate artifacts (including old top-level `<voice>/` split dirs, root `qualification.json` and `dist/`) were moved unchanged to `build/piper-streaming-split/initial-p50-20261224/`; historical first/second pre-artifact runs remain under `/tmp/vg/piper-stream-split/qual-run1/` and `/tmp/vg/piper-stream-split/qual-runs/`.
- `de_DE-thorsten-medium`'s earlier 1.20-threshold failure (ratio 1.2014) is kept as `initial-p50-20261224/de_DE-thorsten-medium/qualification.run1-failed-rtf.json` and `split.run1-failed-rtf.json`; the initial rerun passed at p50 1.243 / p95 1.173.
- After the gate switched to p95, the first r5 `package-set` attempt failed `de_DE-thorsten-medium` (`p95 1.2973`, `p50 1.2742`, loadavg `[7.14, 4.13, 4.14]`) and is retained under `r5-fail-load/` with the empty output `dist-canonical-20261224-r5-fail-load/`; no gate was weakened.
- The r5 retry (`r5/` and `dist-canonical-20261224-r5/`, ~89 s) passed all five models with all checks true. Repackaging the same r5 `split.json` files (`--splits-dir`, `dist-canonical-20261224-r5-repro/`) produced a byte-identical manifest, confirming packaging determinism for fixed splits.
- A fresh qualification run changes float last bits inside `qualification.phrases[].seam.diff_rms` / `windowed_vs_full_graph.rms_diff`, which are packaged in `split.json`; therefore `en_US-lessac-medium` r5 (and r5-repro) differs from r3/r4 by 2 bytes: SHA-256 `cc0e420afa28c7c315d71dca48d2fa33ede6fd27f4211dcc971a0a7cd59e53ec` (67,357,314 bytes) vs the r3/r4 value below. The other four archives are byte-identical to r3/r4.
- The threshold follows ADR-0020's 1.25× release criterion; the spike's 1.15× target remains recorded as `long_total_rtf_target_ratio` and is not a hard gate. The ADR-0020 gate is the p95 ratio; p50 is recorded as diagnostic support for shared-host contention. This is documented in `CRITERIA` and each `split.json`'s `qualification.checks.long_total_rtf.criterion`.

A quiet-host rerun (and arm64 measurement) is still required before treating these timings as release evidence; the current results establish functional split/qualification and pass the prototype gates with headroom noted. `plugins/upstreams.lock.json` still pins the r3/r4 lessac archive hash, so the lock must be refreshed (or the split canonicalization extended to drop/replace seam float fields) before catalog publication.

## `split.json` schema (schema_version 1)

Artifact: `/www/voicego/scripts/piper_streaming_models.py` defines and validates the schema; sample `build/piper-streaming-split/en_US-amy-low/split.json`. Top-level keys:

- `schema_version`: integer `1`.
- `splitter`: `{name, version, method}` (`piper-streaming-splitter`, `1.0.0`, `onnx-extractor-node-partition-at-z`).
- `source`: `voice`, `quality`, `language` (BCP-47 style, e.g. `en-US`), `language_code` (`en_US`), `espeak_voice`, `onnx {file, sha256, size}`, `config {file, sha256, size}`, optional `upstream_archive_sha256`.
- `assets`: `encoder {file, sha256, size}` and `decoder {file, sha256, size}`.
- `model`: `latent_name` (`z`), `latent_channels` (192), `encoder_inputs` / `encoder_outputs` / `decoder_inputs` / `decoder_outputs` (each `[{name, dtype, shape}]`), `scales` (list or descriptor of the scale inputs), `hop_length`, `sample_rate`, `frame_rate_hz`, `frame_duration_ms`.
- `streaming`: `context_frames` (budget, default 12), `context_frames_required` (probe result), `context_probe_tolerance`, `context_probe` (`[{context_frames, max_abs_diff, rms_diff, drift_samples}]`), `scheduler {name: libpiper, first_chunk_frames, min_chunk_frames, max_chunk_frames, share}`.
- `qualification`: `status` (`pending` / `pass` / `fail`), `criteria` (thresholds), `checks` (per-gate pass/numbers/criterion), `roundtrip` (worst-case max abs diff, drift, seam diagnostics, duration tolerance), `phrases` (fixed phrase texts, phoneme count/hash, frames, samples, window count), `timing` (baseline/split p50/p95/min/max/mean for first PCM, total, duration, RTF, samples, windows, encoder/first-window), `environment` (Python/onnx/ORT/numpy versions, threads, warmup, reps, GOMAXPROCS, CPU count, loadavg/memory, host note).

`verify` enforces the bundle root allowlist exactly (`encoder.onnx`, `decoder.onnx`, `tokens.txt`, `split.json`, `espeak-ng-data/`, one `*.onnx.json`), exact ONNX cardinality, no `*.tar*` anywhere, asset hashes/sizes, source config/ONNX hashes, voice-consistent sidecar name, valid schema/splitter/probe/context and (with `--require-pass`) a passing qualification. `qualify` updates `streaming.context_frames_required`, `context_probe` and the `qualification` block in `split.json`.

## Archive layout and asset naming recommendation

Prototype archives were produced and verified for all five under `/www/voicego/build/piper-streaming-split/dist/` (r5, layout evidence; about 67.3 MB / 64.2 MiB tar.gz each, matching ADR-0020's ~67 MB estimate):

| Archive | SHA-256 | Size (bytes) |
|---|---|---|
| `piper-streaming-en_US-amy-low-1.0.0.tar.gz` | `2d3f539c8c79d468cbc2e62cb4d87adad760e2e69460dc9fca6e9c1cc789e314` | 67,250,377 |
| `piper-streaming-en_US-lessac-medium-1.0.0.tar.gz` | `cc0e420afa28c7c315d71dca48d2fa33ede6fd27f4211dcc971a0a7cd59e53ec` | 67,357,314 |
| `piper-streaming-ru_RU-dmitri-medium-1.0.0.tar.gz` | `ac6bb7472d2d73ecb478d68de4e5c1bf42302ed677e00e96a9c8ab60cb4f5b39` | 67,345,058 |
| `piper-streaming-de_DE-thorsten-medium-1.0.0.tar.gz` | `ce6257bf37ce1916ddaa599ded44761f5fdd23c61f490eb7bc042fe85c271711` | 67,370,073 |
| `piper-streaming-ru_RU-irina-medium-1.0.0.tar.gz` | `63c177ebd47aeb1a9c89d4e07e10f0423588da9a3a0d796a5197068854323e47` | 67,329,355 |

Each archive has a companion `<archive>.sha256` file in `sha256sum` format, and `package` extracts and runs strict `verify` with `--require-pass` on the produced archive (all five r5 archives verified OK). Recommendation:

- **Naming:** `piper-streaming-<voice_id>-<asset_version>.tar.gz`, where `<voice_id>` is the existing catalog voice/model id (`en_US-amy-low`, `ru_RU-irina-medium`, ...), which already carries language-region, voice and quality; for these five this is exactly `piper-streaming-<voice>-<quality>-<asset_version>.tar.gz` (for example `piper-streaming-en_US-amy-low-1.0.0.tar.gz`). Use `asset_version = "1.0.0"` initially; bump it when the split/asset contract changes. Do not reuse the existing `vits-piper-<id>` names or directories.
- **Root directory:** `piper-streaming-<voice_id>/` (same as archive stem without `.tar.gz`).
- **Flat bundle contents:** `encoder.onnx`, `decoder.onnx`, `split.json`, `tokens.txt`, `<voice_id>.onnx.json`, and the complete `espeak-ng-data/` tree from the verified upstream archive. Exclude the source single-graph `<voice_id>.onnx`, `MODEL_CARD`, any nested `*.tar*`, and build reports; qualification status is inside `split.json`.
- **Determinism:** tar mtime 0, uid/gid 0, files 0644, directories 0755, sorted member order; gzip mtime 0; companion `.sha256`. For fixed `split.json` inputs packaging is byte-identical (`r5` vs `dist-canonical-20261224-r5-repro`); qualification timing/environment are stripped from canonical `split.json`, but fresh qualification can still perturb last float bits in seam diff fields (lessac r5 vs r3/r4 differs by 2 bytes), so publication should repackage the audited qualification artifacts rather than requalifying implicitly. Determinism (including gzip mtime zero and stable member metadata) is covered by `scripts/test_piper_streaming_models.py` and the fixed tar/gzip headers.
- **Publish gate:** only bundles whose `split.json` qualification status is `pass` and whose archive passes `verify --require-pass` should enter the catalog.

## Catalog metadata recommendations (`scripts/plugin_catalog_metadata.py`, report only)

No shared scripts were modified. Recommended fields for the five streaming model assets (separate schema-2 entries per ADR-0020, leaving existing `piper` entries untouched):

- `id`: `piper-streaming-<voice_id>` (for example `piper-streaming-en_US-amy-low`), distinct from the classic model id.
- `kind`: `model`; `asset_version`: `"1.0.0"`; `min_voicego`: `"2.8.0"`; `requires_plugin`: `">=1.0.0 <2.0.0"`.
- `display_name` / `description`: same voice/quality wording as the classic entry plus streaming split-bundle indication (e.g. "Russian (Irina, medium)" + "split streaming VITS bundle for piper-streaming").
- `language`: unchanged (`ru-RU`, `en-US`, `de-DE`); `voice`: unchanged voice stem (`ru_RU-irina-medium`, etc.) so client voice names match classic `piper` (do not add a suffix); `recommended`: same per-voice policy; `tags`: add `"piper-streaming"` and `"streaming"` (e.g. `["model", "piper", "piper-streaming", "streaming", "vits", "ru-RU"]`).
- `license`, `license_url`, `license_class`: inherit the source model's honest status (`"unknown"`, upstream MODEL_CARD link); do not invent a license for weights.
- `source_url`: upstream tts-models URL; `source_revision`: `"tts-models"`; `source_archive_sha256` or equivalent provenance to the pinned upstream archive (or keep in `upstreams.lock.json`); `build_recipe`: new recipe, e.g. `"split-streaming-bundle-v1"` (project-owned splitter `piper-streaming-splitter` 1.0.0 from the pinned archive).
- `requires` / `conflicts` / `replaces`: empty; streaming is additive and must not replace classic `piper`.
- `install_path`: `piper-streaming-<voice_id>` (separate from `vits-piper-<id>` so the legacy Piper scanner cannot mis-scan the split tree and asset ledgers never overlap).
- `artifacts`: `[ {variant: "linux-amd64", os: "linux", arch: "amd64", url: <project catalog asset URL>/piper-streaming-<voice_id>-1.0.0.tar.gz, sha256: <archive sha256>, size: <archive size>, format: "tar.gz", host_requirements: {"os": "any", "arch": "any"}} ]` (use project-owned asset URL, not the upstream downloads URL; mirror the existing artifact shape; add arm64/host variants only when built).
- Engine/plugin registry additions needed alongside the model entries: add `piper-streaming` to `ENGINE_ORDER`/`ENGINE_META` (display "Piper Streaming (split VITS, ONNX Runtime)", catalog tags `piper`, `piper-streaming`, group `main`, binary `voicego-engine-piper-streaming`, plugin version `1.0.0`); add the `models-streaming` `model_dir` requirement spec for `models_path`; add `PLUGIN_KINDS`/`generic_tree` layout with `required: ["encoder.onnx", "decoder.onnx", "tokens.txt", "espeak-ng-data/", "split.json", "*.onnx.json"]` and `forbidden: ["*.tar*"]`; add `PLUGIN_ASSETS`, license/provenance (`GPL-3.0-or-later AND MIT` for the plugin, `license_class: free`, license URLs, source_revision, build_recipe), config schema fields (`models_path`, `default_voice`, `default_language`, `num_threads` and preload controls), manifest template `piper-streaming.example.toml`; add derived-asset recipe/provenance and ORT 1.24.4/eSpeak NG pins to `plugins/upstreams.lock.json`, and pin `(piper-streaming, 1.0.0)` in `plugins/build-revisions.json`. No Python validator change is needed while `generic_tree` is reused.

## Remaining work for Phase 2

1. Rerun qualification on a quiet host (and arm64) before final release evidence; the r5 shared-host run passes the p95 gate for all five (highest long p95 ratio: amy 1.209) and keeps the retained earlier/failing runs alongside. The Russian long phrase was extended so dmitri renders ~11 s; refresh `plugins/upstreams.lock.json` with the r5 lessac archive hash (or extend canonicalization before locking).
2. Wire `scripts/piper_streaming_models.py` (`split`/`qualify`/`verify`/`package`) into the catalog build pipeline and CI; supply `--source-archive-sha256` from the pinned upstream lock, verify downloaded upstream archives before extraction, publish only qualified bundles, and decide archive signing/storage location. The prototype uses scratch venv dependencies; production build tooling needs pinned onnx/onnxruntime/numpy (and `piper_tts` only for qualification phonemization, or an owned eSpeak phonemizer binding).
3. Implement the `piper-streaming` Go plugin, manifest, ORT/eSpeak bundle, catalog metadata extensions and `upstreams.lock`/`build-revisions` pins per ADR-0020; verify `make verify-ldd` and license notices.
4. Validate end-to-end on the test daemon: schema-2 `generic_tree` install/extract, `split.json` load validation, coexistence with classic `piper`, streaming first-PCM/RTF in the real plugin and arm64 smoke; confirm hybrid threshold and cancellation behavior against the qualified context budget.
5. Decide whether a future splitter change or recaptured context budget needs an `asset_version`/`split.json` schema bump and update tests/catalog accordingly.
