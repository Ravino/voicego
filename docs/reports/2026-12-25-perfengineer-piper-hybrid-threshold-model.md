# Piper-streaming `hybridThresholdSeconds`: analytical cost model

- **Date:** 2026-12-25
- **Tree:** `68cfd25` (read-only analysis; no source or shared memory edited)
- **Scope:** derive, not ear-tune, the whole-decode cut-off
  `hybridThresholdSeconds` in `cmd/voicego-engine-piper-streaming/scheduler.go`
  (`useWholeDecode`, `scheduler.go:25,125-132`) from measured phase timings,
  the scheduler geometry, and r5 qualification data.
- **Sources:** r5 qualification JSONs
  (`build/piper-streaming-split/*.qualification.json`), the streaming spike
  (`docs/reports/2026-12-24-python-piper-streaming-spike.md`,
  `/tmp/vg/piper-stream-spike/results/bench.json`), and a fresh paired
  baseline-vs-split run on the identical r5 model files
  (`/tmp/user/1000/voicego-test/modelaccel/bench_hybrid_paired.py`,
  `hybrid_paired.json`). Host: 16-core shared, `powersave`; load average
  6–11.6 during the fresh run. Absolute times are host-load-dependent; the
  model is therefore also expressed in frames and in ratios.

## 0. TL;DR

For the short-utterance range 0.5–2.5 s, on the current r5 models, streaming
only needs to win two comparisons: (a) streaming first-PCM must be below
whole-graph first-PCM (`T ≥ T_f`), and (b) the extra total compute is one
24-frame context window + split overhead, ~2–13 ms absolute and constant up
to 2.5 s. Minimising worst-case first-PCM over 0.5–2.5 s gives the boundary
where whole-decode at the threshold equals streaming first-PCM at 2.5 s:
**T0 ≈ 86–102 frames at 22.05 kHz (1.00–1.18 s) and 66–85 frames at 16 kHz
(1.06–1.37 s)**. One threshold that is simultaneously at/below that boundary
for r5, spike and fresh calibrations at both sample rates, above the
first-PCM crossover (`~50–60` frames), and keeps extra CPU inside one
context-window budget is **`hybridThresholdSeconds = 1.0`**. Confidence:
medium-high on the structural result, medium on absolute 16 kHz/slow-host
calibration (see sensitivity).

## 1. Scheduler geometry and cost model

Scheduler constants (`scheduler.go:11-25`): `ctx=12`, `first=32`,
`min_chunk=24`, `max_chunk=256`, `share=0.5`, `hop=256`; `hybridThresholdSeconds=2.5`
currently selects whole decode for predicted audio `≤ 2.5 s`.

Let `T` = encoded latent frames (`z.shape[2]`, `T = duration_s * sr / 256`).
`T` counts work, not seconds: at 22.05 kHz 1 s = 86.13 frames; at 16 kHz
(`en_US-amy-low`) 1 s = 62.5 frames.

### 1.1 Paths

Non-streaming (`decodeWhole`, `backend_real.go:337-360`):
- First PCM and total synthesis are identical (single decoder call; whole graph
  emits only after inference):
  `F_whole(T) ≈ A_w + b_w·T` (plus constant phonemize `P` and host overhead
  that cancels in comparison).

Streaming (`decodeWindowed`, `backend_real.go:367-430`):
- First window: `planWindow` starts with `n=32`; left context is clipped at
  frame 0, right context adds up to 12, so the first window decodes
  `min(T,44)` frames and emits `min(T,32)` frames.
  `F_stream(T) = P + A_e + b_e·T + W(min(T,44)) + o_emit`,
  where `W` is the first-window decode cost (`~w` for `T ≥ 44`).
- Subsequent windows: `nextFrames` targets `0.5·(buffered−elapsed)/sec_per_frame − 24`,
  clamped `[24,256]`. With a fast consumer the window count is
  `N(T) = 1` for `T ≤ 32`, `N(T) = 1 + ceil((T−32)/256)` for `T > 32`.
  Every additional window beyond the first pays 24 context frames
  (two 12-frame overlaps; boundary windows pay less for `32<T<44`).
  Total decoded frames `≈ T + 24·(N−1)` for `T ≥ 44`; for the newly streamed
  1.0–2.5 s range `N=2` at both rates (`T=86–215` at 22.05k, `62–156` at
  16k), so the extra decoder work is one constant context window.
- Total compute `C_stream(T) = P + E(T) + D_split(T + 24(N−1)) + s`
  (chunk cadence: first emitted chunk is 32 frames ≈ 0.37 s @22.05k /
  0.51 s @16k; subsequent chunks up to 256 frames; `emitSliceSamples` writes
  ~20 ms slices so the first write is immediate after the first window).
- Extra total compute `ΔC(T) = C_stream − C_whole ≈ c_ctx·24·(N−1) + s`.
  For `N=2`, measured `ΔC`: r5 mean **2.0 ms** (range 0.5–3.8, n=5 voices),
  spike **11.6 ms** (fit `3.1 + 8.48·(N−1)` ms), fresh paired **12.9 ms**
  median (mean 12.3, N=2 rows; host-heavy run). All are within one
  context-window budget of **≤15 ms** for the new range.
- Relative RTF ratio: `R(T) = C_stream/C_whole = 1 + ΔC(T)/F_whole(T)`.
  Long-duration gate (ADR-0020 acceptance, `long_total_rtf_ratio_max=1.25`)
  is unaffected by lowering the threshold because >2.5 s utterances already
  stream; r5 long p95 ratios are 0.94–1.21 (`qualification.json`).

### 1.2 Fitted phase costs (least squares over r5 / spike / fresh)

| Calibration | `E(T)` ms | `F_whole(T)` ms | `W` ms | `ΔC(N=2)` ms |
|---|---|---:|---:|---:|
| r5 qualification (5 voices, 15 rows, host load ~6) | `7.50 + 0.0862T` (r²=0.944) | `8.49 + 0.3093T` (r²=0.975) | 8.7–11.2 (mean 9.9) | 2.0 |
| spike run 2 (2 voices, 8 rows) | `5.20 + 0.0784T` (r²=0.988) | `3.69 + 0.2816T` (r²=0.976) | 8.6–15.4 (mean 10.3 for T≥44) | 11.6 |
| fresh paired r5 irina (9 durations, load ~11) | `5.28 + 0.1466T` (r²=0.994) | `20.83 + 0.4148T` (r²=0.928) | ~18–20 | 12.9 median |
| fresh empirical short range | — | first-PCM gain crosses 0 between T=47 and 68 | — | — |

The r5 and spike split graphs are byte-identical (`encoder` SHA-256
`52ed8ef5…`, `decoder` `4535abd3…`), so the difference in `ΔC`/baseline
slope is measurement/host variance, not model difference. The fresh run was
under heavy contention (first windows ~18 ms vs r5 ~9 ms), so its absolute
slopes are inflated; its *relative* result (`ΔC≈12–13 ms`, gain zero near
T≈60, gain > ΔC from T≈82–87) brackets the spike value and shows r5's
short `ΔC` is the optimistic end. The model treats `ΔC` as a band
2–13 ms and uses the absolute budget, not a brittle relative ratio.

## 2. Crossovers and objective

### 2.1 First-PCM crossover `T_f`

`F_stream(T) = F_whole(T)` for `T ≥ 44`:

```
T_f = (A_e + w − A_w) / (b_w − b_e)      [frames]
```

- r5 fit gives 35.9 frames; spike gives **58.1 frames**; physical lower bound
  is 44 frames because for `T ≤ 44` streaming decodes the same frames as
  whole. Fresh empirical crossing is between 47 and 68 frames.
- Adopt empirical **`T_f ≈ 50–60 frames`**: 0.58–0.70 s @22.05 kHz,
  0.80–0.96 s @16 kHz. Below `T_f`, streaming cannot be faster; at
  `T=1.0 s` we have 86 frames @22.05k and 62.5 frames @16k, both above `T_f`.

### 2.2 Latency-vs-CPU break-even `T_λ`

Require first-PCM saving to pay for extra total compute (`ΔF ≥ λ·ΔC`,
λ=1 = one ms of total synthesis per ms saved):

```
T_λ = (A_e + w − A_w + λ·ΔC) / (b_w − b_e)     [frames]
```

- r5: 44.9 frames (clamped to `T_f`); spike: **115.1 frames** (1.34 s
  @22.05k, 1.84 s @16k); fresh fit 65.5 frames, fresh empirical ~82 frames
  (0.95 s @22.05k, 1.31 s @16k).
- If `ΔC` is limited to the observed 2–13 ms and λ=1, break-even is in the
  ~45–115 frame band; once above the first window, gain grows ~0.20–0.29
  ms/frame while extra cost is fixed (~2–13 ms).

### 2.3 Relative RTF ≤ 1.25 crossover `T_rtf`

```
T_rtf = (ΔC/(R_max−1) − A_w) / b_w     [frames, R_max=1.25]
```

- r5 (`ΔC=2 ms`): non-binding (`T_rtf < 0`; R≈1.05 everywhere in range).
- spike (`ΔC=11.6 ms`): 151.4 frames = 1.76 s @22.05k / 2.42 s @16k.
- fresh fit (`ΔC=12.9 ms`): 74.5 frames; fresh empirical R≤1.25 from ~87
  frames (1.01 s @22.05k, 1.39 s @16k).
- A strict 1.25× ratio on the spike calibration would keep most of the
  1.0–2.5 s range non-streaming; that is an artifact of constant 11.6 ms
  overhead divided by small whole-graph time. Under the absolute CPU budget
  (≤15 ms) and the fresh/r5 evidence, 1.0 s starts at R≈1.23 (fresh) to
  1.06 (r5); the spike calibration reaches 1.42 at the boundary (see §4).

### 2.4 Chosen objective and minimax solution

**Objective:** over short utterances `T ∈ [0.5 s, 2.5 s]`, minimise
`max_T F_first(T; T0)` subject to (i) total extra compute per streamed
utterance `ΔC(T) ≤ B_abs = 15 ms`, (ii) long-utterance RTF gate `≤1.25×`
unchanged, and (iii) threshold above the first-PCM crossover `T_f`.

With whole decode for `T ≤ T0` and streamed decode for `T > T0`, the maximum
in `[0.5, 2.5]` is `max(F_whole(T0), F_stream(T_max=2.5 s))`
(each branch increasing in `T`). The minimum over `T0` is reached at any
`T0 ∈ [T_f, T_boundary]` where:

```
T_boundary = (A_e + w + b_e·T_max − A_w) / b_w
```

Evaluated at `T_max = 2.5 s`:

| Calibration | 22.05 kHz `T_boundary` | 16 kHz `T_boundary` | minimax first-PCM (22.05k / 16k) |
|---|---:|---:|---:|
| r5 | 85.9 f = **1.00 s** | 69.4 f = **1.11 s** | 35.1 / 30.0 ms |
| spike | 101.9 f = **1.18 s** | 85.4 f = **1.37 s** | 32.4 / 27.8 ms |
| fresh | 87.3 f = **1.01 s** | 66.4 f = **1.06 s** | 57.0 / 48.4 ms |

At `T0 = 1.0 s` (86.1 frames @22.05k, 62.5 frames @16k):
- it is within 0.2 frame of the tightest r5 22.05 kHz boundary (85.9 f) and
  below all other `T_boundary` values; the worst-case first-PCM equals the
  theoretical minimum (streaming at 2.5 s) for all three calibrations and
  both sample rates (the 0.2-frame rounding changes first-PCM by <0.1 ms);
- it is above the empirical crossover `T_f ≈ 50–60 frames`, so no streamed
  utterance is slower than whole decode;
- newly streamed utterances are `N=2`, extra compute ≤15 ms;
- for comparison, current `T0=2.5 s` worst-case over 0.5–2.5 s is
  `F_whole(2.5 s)`: 75.1 ms (r5), 64.3 ms (spike), 110.1 ms (fresh at
  22.05k). At `T0=1.0 s` worst-case drops to 35.1 / 32.4 / 57.0 ms, i.e.
  **~50% lower worst-case short first-PCM** (absolute time before adding
  ~2.5 ms phonemize and ~0.5 ms daemon/host overhead).

## 3. Recommended value and formula

**`hybridThresholdSeconds = 1.0`** (replacing 2.5), with the derivation:

```
T_f        = (A_e + w − A_w) / (b_w − b_e)              [first-PCM crossover]
T_lambda   = (A_e + w − A_w + λ·ΔC) / (b_w − b_e)       [latency pays for CPU]
T_boundary = (A_e + w + b_e·T_max − A_w) / b_w          [minimax upper end]
T_optimal  = min(T_boundary, max(T_f, T_lambda))        [choose inside optimal band]
T0_sec     = clamp( round_to_0.1( T_optimal · hop / min_voice_rate ), 0.8, 1.5 )
```

`T_max = 2.5 s` (short horizon), `hop=256`, `min_voice_rate=16000` (16 kHz
`en_US-amy-low` yields the fewest frames per second; using it makes the same
seconds value frame-safe for 22.05 kHz too). Any `T0 ∈ [T_f, T_boundary]`
attains the same minimax worst-case first-PCM; `T_optimal` picks the point
inside that band that also satisfies the λ=1 CPU break-even where the two
constraints do not conflict. Evaluated on the three calibrations:

- r5: `T_f≈55 f`, `T_lambda≈45 f`, `T_boundary=69.4 f (16k)`
  → `T_optimal≈55 f` → `0.88 s` (and `T0=1.0 s = 62.5 f` is still inside
  `[T_f, T_boundary]`, so it also attains the minimax optimum).
- fresh: `T_f≈60 f`, `T_lambda=82 f`, `T_boundary=66.4 f (16k)`
  → `T_optimal≈66.4 f` → `1.06 s`; `T0=1.0 s = 62.5 f` lies in
  `[T_f, T_boundary]`.
- spike: `T_f=58.1 f`, `T_lambda=115.1 f`, `T_boundary=85.4 f (16k)`
  → `T_optimal≈85.4 f` → `1.37 s`; the CPU break-even exceeds the minimax
  band (conflict), so the choice is latency-minimax (`≤1.0–1.37 s`) vs
  strict λ=1 (`1.84 s`) vs strict relative RTF≤1.25 (`2.42 s`).

Choosing **1.0 s** is the single rounded value that lies in the minimax
optimal band `[T_f, T_boundary]` for r5, fresh and spike at both sample rates
(at 22.05 kHz it is 86.1 frames, equal to the r5 boundary 85.9 f within
0.2 frame; at 16 kHz it is 62.5 frames). It keeps the r5/fresh λ break-even
at 22.05 kHz and the r5 break-even at 16 kHz; if the owner prioritises
strict λ=1 under the fresh 16 kHz calibration, use **1.3 s**; if strict
R≤1.25 under the spike calibration is required, use **1.8 s (22.05k) /
2.4 s (16k)**, which sacrifices most of the short-latency gain. Because the
implementation compares seconds (`useWholeDecode`), a cleaner long-term
guard rail is to compare **frames** with `T_threshold ≈ 86` (1.0 s @22.05k,
1.38 s @16k) or clamp the seconds value at validation to `[0.8, 1.5]`.

## 4. Sensitivity and assumptions

- **r5 vs spike vs fresh `ΔC` variance:** r5 says 2 ms extra (R≈1.05, threshold
  could be ~0.7–1.0 s); spike says 11.6 ms (λ=1 at 1.34 s @22.05k/1.84 s
  @16k; R≤1.25 at 1.76/2.42 s); fresh says 12.9 ms (λ=1 at ~82 f =
  0.95/1.31 s; R≤1.25 from ~87 f = 1.01/1.39 s). The recommended 1.0 s is
  insensitive to this band for first-PCM minimax, but a strict relative
  RTF≤1.25 gate on the spike calibration would move it to ~1.8–2.4 s.
  Resolve by measuring actual `C_stream − C_whole` and `R` in the plugin/e2e
  harness on a quiet host before/after; do not use shared-host single-run
  ratios as a hard gate.
- **Assumption — fast consumer / window count:** the model assumes the
  benchmark/consumer drains windows without blocking, giving `N=2` for
  `T ≤ 288`. Real sink backpressure and the 0.5 share scheduler can shrink
  later chunks; each extra window adds ~24 context frames (~5–9 ms) plus
  overhead. If real e2e sees `N≥3` for 1–2.5 s, add the corresponding
  `c_ctx·24` to `ΔC` and re-solve `T_lambda`/`T_boundary`.
- **Assumption — first window cost `W`:** constant ~9–20 ms for `T≥44`;
  host load inflates fresh `W` and both branches together. Scaling all
  coefficients by a common host factor leaves crossover frames unchanged.
- **Assumption — no quality/seam risk:** r5 qualification shows context
  required 10–11 frames ≤12, deterministic windowed-vs-full max abs diff
  ≤3.6e-6 and 0 drift, and all short-phrase first-PCM regressions ≤5 ms
  (actual −5 to −27 ms). Threshold change does not alter model weights or
  context; owner listening sign-off is still recommended once in e2e.
- **Guard rails:** clamp threshold to `[0.8, 1.5] s` (or `[70, 130]` frames);
  require `T0 > T_f`; require newly streamed range `ΔC ≤ 15 ms` absolute;
  keep long RTF gate `R_p95 ≤ 1.25`; re-derive `T0` whenever ORT/model
  split, sample rate set, or sink backpressure changes; record `ΔC`, `W`,
  `T_boundary` in qualification metrics. A strict `R≤1.25` short gate on
  noisy shared-host runs is not recommended without paired measurement.
- **Confidence:** structural model and minimax result **high**; r5/fresh
  absolute phase slopes and 16 kHz boundary **medium**; spike-fitted relative
  RTF gate sensitivity **medium** (host variance, identical model hashes
  indicate measurement rather than real overhead difference).

## 5. Repro / artifacts

```sh
# r5 qualification extraction (all voices)
python3 (scratch) build/piper-streaming-split/*.qualification.json
# fresh paired baseline vs split on identical r5 irina models
/tmp/vg/piper-stream-spike/venv/bin/python -I \
  /tmp/user/1000/voicego-test/modelaccel/bench_hybrid_paired.py
# -> /tmp/user/1000/voicego-test/modelaccel/hybrid_paired.json
# spike data: /tmp/vg/piper-stream-spike/results/bench.json
```

Raw paired rows (`T`, `bf`, `E`, `W`, `Fs`, `Cs`, `nw`) are in
`hybrid_paired.json`; r5 numbers in the five
`build/piper-streaming-split/*.qualification.json` files; spike numbers in
`bench.json` and `docs/reports/2026-12-24-python-piper-streaming-spike.md`.
