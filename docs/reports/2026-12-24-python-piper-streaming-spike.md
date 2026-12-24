# Piper streaming synthesis feasibility spike (Python + onnxruntime)

Date: 2026-12-24
Agent: python-engineer
Status: prototype only; no product code changed.
Scope: `/tmp/vg/piper-stream-spike/` plus this report.
Related design brief: `docs/reports/2026-12-24-architect-piper-streaming-design.md`.

## TL;DR

Splitting an existing single-graph Piper voice ONNX into encoder/decoder
subgraphs at the latent `z` is mechanical and takes <0.5 s; no checkpoints or
torch are needed. Decoding `z` in overlapping windows with >=12 frames of
context on each side produces output identical to the full-graph decoder
(max abs difference <= 9e-7, 0 samples drift), so there are no seams by
construction. For long sentences the adaptive libpiper chunk schedule lowers
first-PCM p95 by 63-69% (ru_RU-irina-medium and en_US-lessac-medium) while
short-utterance first-PCM regression is <=1.3 ms. Total synthesis RTF rises
1.10-1.18x for ~10 s text and 1.26-1.46x for short/medium text, so short
inputs should stay on the single-graph path.

## Environment and method

- Python 3.13.5 venv `/tmp/vg/piper-stream-spike/venv` (isolated under /tmp,
  system Python untouched): `onnxruntime==1.24.4` (pinned to match the
  voicego bundle), `numpy==2.5.5`, `onnx==1.24.0`, `piper-tts==1.9.2`,
  `pathvalidate==3.3.1`.
- Models:
  - `/tmp/vg/piper-stream-spike/models/irina/ru_RU-irina-medium.onnx` (copied
    from `~/.local/share/voicego/models/vits-piper-ru_RU-irina-medium/`).
  - `/tmp/vg/piper-stream-spike/models/lessac/en_US-lessac-medium.onnx`
    (downloaded from the `rhasspy/piper-voices` Hugging Face repo).
  - Split encoder/decoder files generated in place with
    `piper_tts.split_voice_for_streaming.split_model` (`split_models.py`).
- Sessions: onnxruntime CPU EP, `intra_op_num_threads=4`,
  `inter_op_num_threads=1`, `ORT_ENABLE_ALL`, log severity 3.
- Benchmark: `/tmp/vg/piper-stream-spike/bench.py`, 10 measured reps plus 3
  warmups per case, interleaved baseline/split; p50/p95 computed by linear
  interpolation. `results/bench.json` is the primary run (run 2);
  `results/bench_run1.json` is preserved as the first run (earlier ordering
  had deterministic timing after seam/paroli passes; run 2 reordered timing
  first). Both logs are kept (`results/full_run1.log`, `results/full_run2.log`).
- Host noise caveat: shared host showed load bursts (`loadavg` 7.5 during
  analysis, memory pressure 0). Run 1 and run 2 agree on medium/long numbers
  and on short regression bound; run 2 lessac short baselines were elevated
  relative to run 1 (e.g. short1 baseline first-PCM p50 51.0 ms vs 34.4 ms;
  split 29.7 ms vs 24.5 ms). Both runs are reported and neither was overwritten.
  Run 2 wall time 105.7 s, process max RSS 976 MB.
- Corpus (`/tmp/vg/piper-stream-spike/texts.py`; phoneme ids include BOS/PAD
  and EOS, counts from bench output):

| voice | label | text | phoneme ids |
|---|---|---|---|
| irina (ru) | short0.5 | Привет. | 23 |
| irina (ru) | short1 | Привет, друг. | 37 |
| irina (ru) | medium4 | Сегодня солнечная погода, и мы пойдём в парк. | 119 |
| irina (ru) | long10 | Когда мы выходим из дома ранним утром, город ещё спит, и только редкие машины проезжают по пустым улицам, а в окнах домов уже горит тёплый свет. | 359 |
| lessac (en) | short0.5 | Hi. | 13 |
| lessac (en) | short1 | Good morning, friend. | 47 |
| lessac (en) | medium4 | The weather is sunny today, so we decided to walk through the park after breakfast. | 175 |
| lessac (en) | long10 | When we leave the house early in the morning, the city is still quiet, and only a few cars pass along the empty streets, while warm lights glow in some windows, reminding us that a new day is beginning nearby. | 459 |

- Noise/scales are the voice config defaults (`irina`: noise_scale 0.667,
  length_scale 1.0, noise_w 0.8; lessac defaults from its config). Timing
  uses the default stochastic path; a deterministic timing pass with
  `noise_w=0` is also recorded. Duration/seam checks use deterministic inputs
  so the same `z` can be decoded by full and streamed decoders.

## Split models

`split_models.py` loads the shipped single-graph ONNX and calls
`piper_tts.split_voice_for_streaming.split_model`:

- encoder inputs: `input` [B, phonemes] int64, `input_lengths` [1] int64,
  `scales` [3] float32; output `z` [1, 192, T] (T = VITS frames).
- decoder input `z`, output audio [B, 1, 1, samples]; hop = 256,
  sample rate 22050.
- Both existing catalog ONNX models split successfully in <0.5 s; no
  checkpoints, training code or torch were downloaded. Checkpoints for both
  voices do exist in HF dataset `rhasspy/piper-checkpoints` but were not
  needed.

## Algorithms implemented in the prototype

`/tmp/vg/piper-stream-spike/stream.py`:

- **LibpiperSchedule** (ported from modern OHF libpiper `stream_next_chunk_frames`
  in `refs/piper.cpp`): constants `ctx=12`, `first=32`, `min_chunk=24`,
  `max_chunk=256`, `share=0.5`. First chunk is fixed 32 frames; subsequent
  chunk sizes adapt from estimated buffered audio and per-frame decode time.
  Each decode slices `z[max(0,start-ctx) : min(T,end+ctx))` and trims to the
  target `[start,end)*hop`; no crossfade.
- **ParoliSchedule** (ported from `refs/paroli_piper.cpp` lines 675-760):
  chunk 45 frames, padding 5, whole-decode threshold <55 slices; optional
  sample-domain `depop` alignment (search +/-87 samples, 24-sample crossfade).
  Variants `paroli30_5`, `paroli20_5` and no-alignment were tested.
- Both streaming paths run encoder once, then windowed decoder calls. First
  PCM is available after encoder + first decoder window; total includes all
  decoder windows.

## Main results (run 2, 10 reps, p50/p95 ms, num_threads=4)

`first` = time from call start to first non-empty audio buffer (includes
phonemize? No: first-PCM timing is encoder+decoder only; phonemize is
reported separately). `total` = full PCM generation time. RTF = total/
audio_duration. `win` = number of decoder windows.

| voice | text | baseline first p50/p95 | split first p50/p95 | first p95 gain | baseline total | split total (ratio) | win | encoder | first window | audio dur (s) |
|---|---|---|---|---|---|---|---|---|---|---|
| irina | short0.5 | 18.3 / 19.6 | 17.9 / 18.6 | 5.2% | 18.3 | 26.3 (1.44x) | 2 | 7.9 | 9.9 | 0.66 |
| irina | short1 | 30.6 / 31.4 | 22.1 / 22.7 | 27.8% | 30.6 | 43.1 (1.41x) | 2 | 12.1 | 9.9 | 1.31 |
| irina | medium4 | 83.9 / 86.7 | 39.1 / 40.0 | 53.8% | 83.9 | 105.7 (1.26x) | 3 | 30.5 | 8.6 | 3.83 |
| irina | long10 | 230.8 / 240.0 | 81.0 / 87.8 | 63.4% | 230.8 | 269.8 (1.17x) | 5 | 72.2 | 8.8 | 10.52 |
| lessac | short0.5 | 23.0 / 25.3 | 23.2 / 24.0 | 5.1% | 23.0 | 33.3 (1.45x) | 2 | 8.3 | 14.7 | 0.57 |
| lessac | short1 | 51.0 / 53.9 | 29.7 / 30.6 | 43.2% | 51.0 | 61.4 (1.20x) | 2 | 14.3 | 15.4 | 1.32 |
| lessac | medium4 | 99.1 / 104.7 | 49.3 / 50.2 | 52.0% | 99.1 | 125.0 (1.26x) | 3 | 39.6 | 9.7 | 4.02 |
| lessac | long10 | 320.5 / 330.4 | 98.2 / 103.5 | 68.7% | 320.5 | 353.0 (1.10x) | 5 | 87.2 | 10.9 | 11.81 |

RTF p50 (baseline -> split): irina long 0.0220 -> 0.0257 (1.17x), medium
0.0220 -> 0.0276 (1.26x), short1 0.0231 -> 0.0324 (1.41x); lessac long
0.0270 -> 0.0295 (1.10x), medium 0.0247 -> 0.0310 (1.25x), short1
0.0383 -> 0.0470 (1.23x). Short/medium overhead exceeds the architect's
proposed 1.15x RTF ceiling; long-text overhead is within it for both voices.

Run 1 comparison (same corpus, 10 reps; `results/bench_run1.json`):

| voice | text | baseline first p95 | split first p95 | p95 gain | total ratio |
|---|---|---|---|---|---|
| irina | short0.5 | 19.7 | 21.0 | -7.1% (+1.3 ms regression) | 1.43x |
| irina | short1 | 34.6 | 24.0 | 30.9% | 1.38x |
| irina | medium4 | 86.1 | 38.9 | 54.8% | 1.35x |
| irina | long10 | 276.4 | 84.4 | 69.5% | 1.18x |
| lessac | short0.5 | 16.9 | 17.0 | -0.5% (+0.1 ms) | 1.46x |
| lessac | short1 | 35.8 | 25.1 | 29.8% | 1.37x |
| lessac | medium4 | 104.7 | 49.8 | 52.5% | 1.34x |
| lessac | long10 | 346.5 | 100.9 | 70.9% | 1.09x |

Worst short-utterance regression across both runs: p50 +0.6 ms (lessac
short0.5 run 1), p95 +1.3 ms (irina short0.5 run 1), well within the 5 ms
acceptance bound. Run 2 deterministic timing pass (noise_w=0) reproduced the
same picture: long10 first p95 gain 64.3% (irina) / 68.1% (lessac),
medium4 52.2% / 48.7%, total ratio medium 1.27x (irina) / 1.26x (lessac),
long 1.18x (irina) / 1.10x (lessac), short total ratio ~1.40-1.46x.

## Duration drift and seam checks

Deterministic pass decodes the same encoder `z` through full decoder and
through each streaming schedule.

- **Libpiper**: sample counts exactly equal to baseline and to full decoder
  for all 8 voice/text pairs (`delta_baseline_vs_split_frames = 0`), and
  max abs difference vs full decoder <= 9e-7 (float32 noise). Default-run
  p50 durations match within stochastic noise for 7/8 pairs; the lessac
  long10 p50 difference (11.81 vs 11.89 s) is due to independent stochastic
  duration draws (`noise_w=0.8`), not windowing; with `noise_w=0` the frame
  count is identical (957 frames, 244992 samples for lessac long10). Streaming
  itself introduces 0 sample drift.
- **Libpiper seams**: seam count equals `windows-1`; at seam positions the
  second-difference ratio vs non-seam p99 was <=0.24 (irina) / <=1.18
  (lessac short1, low-amplitude region) and step ratio <=0.63 / 1.78; since
  chunked output is identical to full-graph decode, this is not a real
  discontinuity.
- **Paroli** (deterministic, 45/5 aligned, 30/5, 20/5, 45/5 no-align):
  - Alignment shifts/trims up to ~86 samples per seam; deterministic sample
    length drift observed: irina short1 -78, medium4 -124/-184, long10
    -26/-56/-74 samples; lessac long10 -8 samples for 45/5; others sometimes
    0. Drift is mostly under one 256-sample frame but not guaranteed.
  - No-align context of 5 frames is smaller than decoder receptive field
    (diffmax 0.003-0.026 vs full decode), worse than 12-frame context.
  - Aligned Paroli shows occasional seam pops: max d2 seam ratio up to
    2.87-3.37x (medium4 20/5, long10 45/5) and max step ratio up to 3.0x;
    the upstream source itself notes remaining rare pops. Window counts grow
    (20-48 for long10) and total time rises (e.g. long10 45/5 1.035-1.073x,
    30/5 1.12-1.16x, 20/5 1.24-1.26x vs same-run baseline).

## Variant timing (deterministic timing block, run 2)

Long10 variants, p50 first / total vs paired deterministic baseline:

| voice | variant | first p50 (ms) | total (ms) | total/base | win | first window |
|---|---|---|---|---|---|---|
| irina | baseline det | 224.3 | 224.3 | 1.00 | - | - |
| irina | libpiper 32/ctx12 (default) | 79.6 | 264.5 | 1.18 | 5 | 8.8 |
| irina | libpiper first16/ctx12 | 78.4 | 281.6 | 1.08* | 5 | 6.6 |
| irina | libpiper first24/ctx8 | 74.6 | 250.3 | 0.96* | 5 | 6.7 |
| irina | paroli 45/5 | 73.5 | 271.2 | 1.04* | 20 | 9.8 |
| irina | paroli 30/5 | 70.4 | 294.6 | 1.12* | 30 | 7.3 |
| irina | paroli 20/5 | 68.1 | 325.4 | 1.24* | 45 | 5.4 |
| lessac | baseline det | 306.3 | 306.3 | 1.00 | - | - |
| lessac | libpiper 32/ctx12 (default) | 96.7 | 335.5 | 1.10 | 5 | 10.9 |
| lessac | libpiper first16/ctx12 | 93.5 | 333.6 | 1.11* | 5 | 7.2 |
| lessac | libpiper first24/ctx8 | 83.8 | 288.3 | 0.96* | 5 | 7.1 |
| lessac | paroli 45/5 | 86.8 | 322.9 | 1.07* | 22 | 10.8 |
| lessac | paroli 30/5 | 85.7 | 347.9 | 1.16* | 32 | 7.8 |
| lessac | paroli 20/5 | 82.3 | 379.8 | 1.26* | 48 | 5.7 |

`*` Variant block baselines in run 2 were noisy/elevated relative to the
main deterministic block (e.g. irina long variants baseline total 262.0 ms,
first 262.0 ms; lessac 301.1 ms), and variants were measured after the main
timing block. Ratios below 1.0 here are not credible speedups; treat variants
as directional only, with the main deterministic block authoritative.
Reducing first chunk to 16-24 frames saves ~1-3 ms of first-window decode but
requires smaller initial context or more windows; libpiper 32/12 remains the
safe default.

## Clause-split control (long10, non-streaming)

Splitting the long sentence at commas and synthesizing clauses sequentially
(run 2, 5 reps, p50, first clause includes phonemize):

- irina: first clause 73.7 ms (phonemize ~2.6 ms), total 246.5 ms,
  combined duration 10.18 s vs 10.52 s baseline.
- lessac: first clause 53.4 ms, total 274.3 ms, combined duration 11.67 s vs
  11.81 s baseline.

Clause splitting can beat windowed streaming on first audio for comma-rich
text and is simpler, but requires punctuation-aware splitting and loses
cross-clause prosody/continuity; duration changes slightly due to per-clause
silence. It is a useful interim/complement, not a replacement for streaming
all text.

## Phonemizer, licensing and installation notes

- Prototype used `piper_tts` 1.9.2 `EspeakPhonemizer` (bundled `espeakbridge`
  C extension + espeak-ng data), with `config.espeak_voice` (`ru` for irina,
  `en-us` for lessac). Phonemize p50/p95 (run 2): irina 2.6/3.0 ms,
  lessac 0.17/0.56 ms. The binding holds a process-global espeak state and
  serializes access.
- **Gotcha**: espeakbridge state leaks on malformed punctuation. Calling
  phonemize with text ending in `..` (e.g. constructed by appending `.` to a
  sentence already ending in `.`) causes the *next* phonemize call, even with
  a different voice, to prepend `dˈɑːt ` once. Minimal repro: fresh process,
  phonemize ru "свет.." then en "Hi." -> "dˈɑːt hˈaɪ."; subsequent calls are
  clean. Product code must normalize text/punctuation or avoid shared-state
  assumptions; clause splitting in bench.py was fixed not to double periods.
  This likely also applies to a native espeak-ng binding unless text is
  sanitized.
- Licenses/install: `piper-tts` 1.9.2 is GPL-3.0-or-later and bundles
  espeak-ng (GPL-3.0-or-later); `onnxruntime` 1.24.4 is MIT; `numpy` BSD.
  `split_voice_for_streaming.py` ships inside piper-tts, so the Python
  prototype depends on a GPL package. For productization the Go engine must
  either (a) implement graph splitting and window scheduling natively against
  the ONNX models (the split is a simple node partition at `z`; only model
  build-time tooling might reuse a Python script offline, not at runtime), or
  (b) link libpiper (GPL) and accept the license implications; decision is
  for architect/owner. No new system packages were installed; venv is under
  `/tmp/vg/piper-stream-spike/venv` only.
- ONNX model split is deterministic and fast enough to be performed once at
  model install/import time (or pre-generated per release); no need to ship
  torch or checkpoints to users.

## Acceptance verdict against architect's proposed criteria

- Long sentence (>=8 s) first-PCM p95 reduced >=40% vs same-run baseline:
  **PASS** strongly — 63.4% (irina) and 68.7% (lessac) in run 2; 69.5% and
  70.9% in run 1.
- Short-utterance regression <=5 ms: **PASS** — worst observed p50 +0.6 ms,
  p95 +1.3 ms across both runs.
- Duration within one VITS frame (256 samples): **PASS** for streaming itself
  — deterministic outputs have 0 sample drift and full-decoder-identical
  waveform for libpiper; Paroli alignment can drift more than one frame over
  many seams (e.g. -184 samples on irina medium4 30/5) and is not recommended.
- No obvious seams: **PASS** for libpiper (output identical to full decode);
  **FAIL/risky** for Paroli (rare d2 pops ~2.9-3.4x, length drift).
- RTF <=1.15x baseline: **PASS** for long10 (1.10-1.18x), **FAIL** for
  short/medium (1.20-1.46x); suggests hybrid: single graph for short text,
  streaming window decoder for long text (threshold tuned by tests; ~2-3 s
  seems reasonable from medium4 break-even).

## Risks, blockers and open questions

- No hard blockers for the spike; no HF checkpoint/torch dependency.
- Host CPU contention caused measurable noise in lessac short baselines and
  variant block; numbers above are run 2 with run 1 cross-check, both preserved.
  A dedicated quiet host/container is needed for final regression gates.
- Productization requires a native Go/C++ decoder-window scheduler and model
  splitter (or GPL libpiper integration) and a text sanitizer for the espeak
  `..`/shared-state gotcha; Python piper-tts is not shippable as-is due to
  GPL and process-global phonemizer state.
- Streaming total RTF overhead is real (up to 1.18x long, 1.26-1.46x short);
  adaptive chunk sizing with context 12 should be validated on target audio
  profiles/underrun behavior; do not stream voices with decoder receptive
  field >12 frames (both tested models are fine, verify per model during
  catalog build).
- First-PCM measurements here exclude phonemizer for split/baseline timing,
  while clause-split control includes phonemize; end-to-end daemon numbers
  with phonemize, SSIP dispatch and sink buffering still need a Go probe.
- Open question for architect: hybrid threshold and whether to use single
  graph below ~2-3 s; whether to cache split models or split at install;
  whether Paroli-style alignment is ever needed (probably not, libpiper
  context window is cleaner).

## Reproduction paths

- Scripts: `/tmp/vg/piper-stream-spike/{bench.py,stream.py,split_models.py,texts.py,check_scales.py}`.
- Results: `/tmp/vg/piper-stream-spike/results/{bench.json,bench_run1.json,full_run2.log,full_run1.log}`.
- Report: `/www/voicego/docs/reports/2026-12-24-python-piper-streaming-spike.md`.
