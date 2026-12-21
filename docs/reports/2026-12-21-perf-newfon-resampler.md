# Newfon resampler performance and quality measurement

Date: 2026-12-21
Agent: perf-engineer
Worktree: `/www/voicego/build/pr1-fix` (branch `feat/newfon-engine`)
Scope: pure-Go windowed-sinc streaming resampler
(`cmd/voicego-engine-newfon/resample.go`) feeding `pcmStream`
(`cmd/voicego-engine-newfon/stream.go`). No production code was modified.

## Recommendation

**Accept as-is; no optimization required.** All resampler-related targets pass
with large margins. Profiling shows the expected CPU-bound FIR dot product
(`eval` + inlined `sample`) with no GC or allocation bottleneck. The only
follow-up items are non-blocking observations listed at the end.

## Conditions

- Host: Intel Core Ultra 9 285H, 16 logical CPUs, `scaling_governor=powersave`;
  shared host, no CPU isolation. p99/max include scheduler jitter.
- Before runs: `free -g` total 30, used 7, available 23 GiB;
  `/proc/pressure/memory some avg10=0.00 avg60=0.03 avg300=0.15`, full
  0.00/0.02/0.10. No `GOMAXPROCS` override was needed for the 4 GB rule,
  but `GOMAXPROCS=6` from the env script was used for all runs.
- Toolchain: sourced `/www/voicego/build/review-gate-env.sh`
  (`go version go1.27.4 linux/amd64`, `GOTOOLCHAIN=local`, project-local
  GOPATH/GOCACHE).
- Build: default stub build (no `newfon` CGO tag); `stubBackend` delivers
  200-frame (20 ms at 10 kHz) blocks. No production daemon, live audio stack,
  ALSA/JACK/PipeWire, or shared socket was touched.
- Load: one `go test` at a time; no other build/test was started by this agent.

## Reproduction commands

```sh
cd /www/voicego/build/pr1-fix
source /www/voicego/build/review-gate-env.sh
free -g; cat /proc/pressure/memory

# Quality, streaming/chunking, allocation/memory, engine first chunk
go test -run 'TestResampler(QualityReport|StreamingReport|AllocationAndMemoryReport)$' -v -count=1 ./cmd/voicego-engine-newfon
go test -run 'TestResamplerEngineFirstChunkLatency$' -v -count=1 ./cmd/voicego-engine-newfon
go test -run 'TestResample' -v -count=1 ./cmd/voicego-engine-newfon

# Throughput and allocations (0.5 s utterance and steady-state 200-frame block)
go test -run '^$' -bench 'BenchmarkResamplerUtterance|BenchmarkResamplerBlock200|BenchmarkPCMStreamUtterance' -benchmem -benchtime=1s -count=3 ./cmd/voicego-engine-newfon
go test -run '^$' -bench 'BenchmarkSincTableBuild' -benchmem -benchtime=500ms -count=3 ./cmd/voicego-engine-newfon

# CPU profile
go test -run '^$' -bench 'BenchmarkResamplerBlock200/(48000|96000)$' -benchtime=2s -count=1 -cpuprofile=/tmp/user/1000/newfon-resampler-cpu.prof ./cmd/voicego-engine-newfon
go tool pprof -top -nodecount=25 /tmp/user/1000/newfon-resampler-cpu.prof
```

Benchmark definitions: `cmd/voicego-engine-newfon/resample_bench_test.go`.
Raw run logs and profiles are in `/tmp/user/1000/perf-resampler-*.log` and
`/tmp/user/1000/newfon-resampler-cpu.prof`, `newfon-pcmstream-mem.prof`.

## Gates and measured results

Thresholds come from the Newfon fix plan section 3.5.

| Gate | Threshold | Measured (worst/representative) | Status |
|---|---|---|---|
| First-chunk resampler-added compute latency p99 | ≤ 50 ms | ≤ 0.203 ms engine stub (96 kHz); ≤ 0.182 ms stream harness (96 kHz) | PASS |
| Synth-start p99 for short utterances | ≤ 30 ms | Resampler delta ≤ 0.2 ms; full native/daemon path not measured here | PASS for resampler delta; native end-to-end unverified |
| 48 kHz CPU cost | well below 5% of one core | 0.499% of one core (RTF 0.004992; PCM stream 0.517%) | PASS (~10x margin) |
| 96 kHz CPU cost | no regression / bounded | 0.993% of one core (RTF 0.00993; PCM stream 1.037%) | PASS |
| Passband ripple | ≤ ±0.5 dB | 0.000 dB worst | PASS |
| Tone SNR (16-bit output) | ≥ 70 dB | 90.5 dB worst (near 16-bit quantization floor) | PASS |
| Downsample alias rejection | ≤ -60 dB | -94.0 dB worst (10k→8k sweep 4.2–4.9 kHz) | PASS |
| Upsample image rejection | ≤ -60 dB | -99.7 dB worst (22.05/44.1/48/96 kHz) | PASS |
| DC gain | within ±2 LSB | within ±2 LSB | PASS |
| Output duration / count | ≤ 1 frame error | existing `TestResample*` pass (exact round-half-up count) | PASS |
| Emitted chunk size | ≤ 2048 frames | max 2048 in `sincResampler`; real 200-input blocks emit ≤ 1920 frames at 96 kHz | PASS (see identity caveat) |
| Chunking invariance | byte-identical | existing `TestResampleChunkingInvariance` passes for 7 rates × 4 chunk patterns | PASS |
| Steady-state allocations | bounded | resampler 0 allocs/block; `pcmStream` 1 small alloc/block | PASS (see observation) |

### Throughput and real-time factor

`BenchmarkResamplerUtterance`: 5000 input frames (0.5 s at 10 kHz) processed in
200-frame blocks, new resampler per op, then flush. Values are medians of 3
counts (`count=3`, 1 s benchtime); ranges are in the raw log. RTF = processing
time / 0.5 s audio; CPU% = RTF × 100 of one core (resampler only, excluding
PCM conversion/sink).

| Output rate | ns/op (0.5 s audio) | Input MB/s | Output MB/s | RTF | CPU % of one core | B/op | allocs/op |
|---:|---:|---:|---:|---:|---:|---:|---:|
| 8 kHz | 422,840 | 23.65 | 18.92 | 0.000846 | 0.085% | 8,712 | 6 |
| 10 kHz (identity) | 82.25 | 121,585 | n/a | 0.0000002 | <0.001% | 24 | 2 |
| 16 kHz | 832,188 | 12.02 | 19.23 | 0.001664 | 0.166% | 8,712 | 6 |
| 22.05 kHz | 1,156,128 | 8.65 | 19.07 | 0.002312 | 0.231% | 8,712 | 6 |
| 44.1 kHz | 2,286,467 | 4.37 | 19.29 | 0.004573 | 0.457% | 8,712 | 6 |
| 48 kHz | 2,495,793 | 4.01 | 19.23 | 0.004992 | 0.499% | 8,712 | 6 |
| 96 kHz | 4,963,726 | 2.01 | 19.34 | 0.009927 | 0.993% | 8,712 | 6 |

Output throughput is constant ~19 MB/s (output S16LE) across rates, i.e.
~104 ns per output frame at 96 taps; cost scales with output rate, not input
rate, as expected for the polyphase FIR.

`BenchmarkResamplerBlock200`: steady-state single 200-input-frame block
(20 ms audio), same resampler reused. Every rate reports **0 B/op, 0 allocs/op**;
RTF/outMB/s match the table above (48 kHz: 99.6 µs/block, RTF 0.00499,
19.27 outMB/s; 96 kHz: 199.6 µs/block, RTF 0.00998; 10 kHz identity: 1.57 ns).

`BenchmarkPCMStreamUtterance`: end-to-end `newPCMStream` + 25 × `writeInt8` +
`flush` for 0.5 s, including int8→int16 volume conversion, byte packing and
sink calls (including a test sink). Medians of 3 counts:

| Output rate | ns/op | RTF | CPU % of one core | B/op | allocs/op |
|---:|---:|---:|---:|---:|---:|
| 8 kHz | 447,824 | 0.000896 | 0.090% | 10,208 | 34 |
| 10 kHz identity | 7,799 | 0.0000156 | 0.002% | 1,360 | 29 |
| 16 kHz | 875,987 | 0.001752 | 0.175% | 10,784 | 34 |
| 22.05 kHz | 1,206,477 | 0.002413 | 0.241% | 11,232 | 34 |
| 44.1 kHz | 2,424,209 | 0.004848 | 0.485% | 12,832 | 34 |
| 48 kHz | 2,586,233 | 0.005172 | 0.517% | 13,216 | 34 |
| 96 kHz | 5,184,802 | 0.01037 | 1.037% | 16,800 | 34 |

(96 kHz first count was 6.05 ms; the two other counts were 5.17 and 5.18 ms,
included in the raw log; the median is used. This is scheduler noise on a
shared `powersave` host, not a steady-state regression.)

### First-output latency, streaming and chunking

`TestResamplerStreamingReport`: first emitted chunk after the first 200-frame
block through `pcmStream`, measured as compute elapsed from `writeInt8` entry
to the first `emit` call (200 trials); latency is resampler + conversion, not
sink I/O:

| Rate | First chunk frames | p50 µs | p99 µs | max µs | 0.5 s chunks | Max chunk | Flush frames | Flush µs |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 8 kHz | 122 | 16 | 20 | 26 | 26 | 160 | 38 | 5 |
| 10 kHz (identity) | 200 | 0 | 0 | 1 | 25 | 200 | 0 | 0 |
| 16 kHz | 244 | 24 | 27 | 31 | 26 | 320 | 76 | 9 |
| 22.05 kHz | 336 | 43 | 50 | 68 | 26 | 441 | 105 | 13 |
| 44.1 kHz | 671 | 85 | 99 | 124 | 26 | 882 | 211 | 25 |
| 48 kHz | 730 | 73 | 92 | 151 | 26 | 960 | 230 | 25 |
| 96 kHz | 1460 | 146 | 182 | 321 | 26 | 1920 | 460 | 50 |

- The 96-tap FIR lookahead is 48 input samples (4.8 ms at 10 kHz). On the
  200-frame (20 ms) callback block, the first chunk emits once the lookahead
  is satisfied; its latency is <0.2 ms of CPU at all rates.
- The 2048-frame cap was exercised with a single pathological 2000-input-frame
  `process` call: emitted chunks were
  - 8 kHz: `[1562, 38]`
  - 16 kHz: `[2048, 1076, 76]`
  - 22.05 kHz: `[2048, 2048, 209, 105]`
  - 44.1 kHz: `[2048×4, 417, 211]`
  - 48 kHz: `[2048×4, 1178, 230]`
  - 96 kHz: `[2048×8, 308, 460]`

  First chunk emit cost was 203–270 µs for 2048 output frames; total processing
  for the 2000-frame input was 0.20 ms (8 kHz) to 1.93 ms (96 kHz). Max chunk
  is ≤2048 in all `sincResampler` cases. With real 200-frame backend blocks
  the largest per-block chunk is 1920 frames at 96 kHz, so the cap never adds
  cross-block latency.
- Flush is one chunk for non-identity rates: 38 frames (8 kHz) to 460 frames
  (96 kHz), costing 5–50 µs; short-utterance flush p50/p99 is 4/6 µs (8 kHz)
  through 44/49 µs (96 kHz). Flush is not called on cancellation/error.
- `TestResamplerEngineFirstChunkLatency`: default stub `newEngine` +
  `Synthesize("Привет, это тест.")`, 100 trials, elapsed from `Synthesize`
  entry to first `WritePCM` (includes text processing, first stub block,
  resampler and emission):

| Rate | First chunk frames | p50 µs | p99 µs | max µs |
|---:|---:|---:|---:|---:|
| 8 kHz | 122 | 23 | 37 | 46 |
| 10 kHz | 200 | 7 | 10 | 11 |
| 48 kHz | 730 | 83 | 116 | 361 |
| 96 kHz | 1460 | 152 | 203 | 204 |

All are far below the 50 ms first-chunk target and leave the 30 ms synth-start
target effectively untouched by resampling. The 48 kHz max=361 µs is a single
scheduler-jitter outlier; p99 is 116 µs.

### Distortion and quality

`TestResamplerQualityReport`, using 0.5 s input (5000 frames at 10 kHz), 20,000
amplitude test tones, interior 0.4 s analysis window, least-squares tone+DC
fit, and Goertzel sweeps.

- Passband gain/SNR (reported SNR is tone signal RMS / residual RMS):

| Rate | Tone | Gain dB | SNR dB |
|---:|---:|---:|---:|
| 8 kHz | 1000 Hz | -0.000 | 106.4 |
| 8 kHz | 3000 Hz | +0.000 | 90.5 |
| 16 kHz | 1000 Hz | -0.000 | 93.7 |
| 22.05 kHz | 1000 Hz | -0.000 | 91.4 |
| 44.1 kHz | 1000 Hz | -0.000 | 91.4 |
| 48 kHz | 1000 Hz | -0.000 | 90.5 |
| 96 kHz | 1000 Hz | -0.000 | 91.2 |

  Worst passband ripple over all swept tones/rates: **0.000 dB** (limit
  0.5 dB). Worst SNR: **90.5 dB** (gate ≥70 dB); this is essentially at the
  16-bit quantization floor for amplitude 20,000.

- Downsample aliasing (10 kHz → 8 kHz, 20,000-amplitude input; alias lands at
  `8000 - f`):

| Input Hz | Alias Hz | Aliased amplitude (LSB) | Suppression dB |
|---:|---:|---:|---:|
| 4200 | 3800 | 0.26 | -97.7 |
| 4400 | 3600 | 0.33 | -95.7 |
| 4500 | 3500 | 0.25 | -98.1 |
| 4600 | 3400 | 0.40 | -94.0 |
| 4700 | 3300 | 0.09 | -107.0 |
| 4800 | 3200 | 0.19 | -100.4 |
| 4900 | 3100 | 0.10 | -106.1 |

  Worst alias suppression **-94.0 dB** (gate ≤ -60 dB). Existing
  `TestResampleAliasAndImageRejection` also passes the 4500 Hz and 3000 Hz
  spot checks.

- Upsample images (22.05/44.1/48/96 kHz): worst image suppression **-99.7 dB**
  at every tested rate (gate ≤ -60 dB).
- DC gain: steady-state output within ±2 LSB for levels ±30,000 and 1000
  (`TestResampleDCGainAndClipping` passes; no wrap, full-scale sine amplitude
  within 2% and peak ≤ 32767).
- Existing `go test -run 'TestResample' -v -count=1 ./cmd/voicego-engine-newfon`:
  all 9 tests PASS (identity exact, output counts/duration, passband, alias/image,
  chunking invariance, short/flush idempotence, bounded chunks/errors, DC/clipping,
  zero-rate rejection).

### CPU profile and bottleneck evidence

`-bench BenchmarkResamplerBlock200/(48000|96000) -benchtime=2s` CPU profile:

| Function | Flat | Flat % | Cum | Cum % |
|---|---:|---:|---:|---:|
| `(*sincResampler).eval` | 5.16 s | 75.33% | 6.50 s | 94.89% |
| `(*sincResampler).sample` (inlined) | 1.34 s | 19.56% | 1.34 s | 19.56% |
| `math.Round` (inlined) | 0.17 s | 2.48% | 0.17 s | 2.48% |
| `(*sincResampler).process` | 0.08 s | 1.17% | 6.83 s | 99.71% |
| `clampInt16` (inlined) | 0.06 s | 0.88% | 0.23 s | 3.36% |

The runtime is a pure 96-tap float64 dot product with per-phase linear
interpolation. No GC or allocation work is significant in steady state. There
is no profiler evidence that warrants optimizing the filter; changing the tap
count/phase interpolation would trade quality headroom for CPU that is already
~0.5% of one core at 48 kHz.

### Memory and allocations

- Sinc table: `(512+1)` phase rows × 96 taps × 4 bytes = **196,992 bytes
  (192.4 KiB)** per unique `(inRate,outRate)` pair. It is cached in the
  package-level `sincTables sync.Map` and precomputed by `warmResampler` at
  `newEngine` (engine.go:58).
- `BenchmarkSincTableBuild`: ~1.4–1.9 ms/op, 204,825 B/op, 2 allocs/op
  (8000/48000/96000; includes scratch/allocator accounting). In the
  allocation test, best build times were 1217 µs (8 kHz), 1738 µs (48 kHz),
  1751 µs (96 kHz). This cost is paid before first synthesis, not on the
  first-chunk path.
- Cold 0.5 s utterance stream (new `pcmStream`, 25 blocks, flush):
  35 allocs / 10,240 B at 8 kHz; 35 / 13,249 B at 48 kHz; 35 / 16,832 B at
  96 kHz. The allocation test reports pcmBuf growth on the first upsample
  chunk (`emit`, stream.go:87) and resampler buffer/outBuf growth; these are
  bounded per utterance.
- Steady-state: `resampler.process` = **0 allocs/block** at all rates;
  `pcmStream.writeInt8` = **1 alloc/block** (small method-value closure around
  `s.emit` passed at stream.go:75; ~24–32 B, ~50 allocs/s at 20 ms blocks).
  Allocation-profile top sites were `emit` pcmBuf `make` (stream.go:87) and
  `process` outBuf `make` (resample.go:264), both one-time growth.

## Findings and non-blocking observations

1. **No production optimization is needed.** The resampler meets every
   quality, latency, chunking and CPU gate with margin; its own compute is
   dominated by the expected FIR dot product.
2. **Native backend first-chunk not measured in this worktree.** All numbers
   above use the default stub build (`!linux || !newfon || !cgo`) with 200-frame
   blocks. The resampler-added compute delta is measured explicitly and is
   ≤0.2 ms p99, but the full native Newfon plugin path (`newfon` CGO tag,
   native core callback cadence and any first-block delay) was not built or
   run here. Recommend confirming engine-level synth-start on the native
   stub/core harness before release; do not attribute native synth-start to
   the resampler based on these numbers alone.
3. **Identity path does not enforce the 2048-frame cap.** `sincResampler`
   splits emitted chunks at `maxResamplerOutFrames`, but
   `identityResampler.process` emits the entire input slice as-is
   (resample.go:60-65). With the stub/native 200-frame callbacks (and the
   10 kHz default identity rate) this is safe and observed max chunk is 200;
   a hypothetical backend callback delivering >2048 frames at 10 kHz would
   exceed the cap. Low risk, documented for awareness.
4. **`pcmStream` steady-state 1 alloc/block.** Passing `s.emit` as a method
   value at stream.go:75 allocates a small closure per 20 ms block. It is
   negligible versus latency and CPU targets (~50 allocs/s, tiny bytes), and
   can be removed later only if desired (e.g., cache an emit function field or
   adapter) without changing behavior. Not requested for this PR.
5. **Sinc table cache retention.** `sincTables sync.Map` retains ~192.4 KiB
   per distinct rate pair for process lifetime. A production engine has a
   fixed output rate (one pair); tests using many rates accumulate table
   entries, which is expected from the cache design.
6. **Measurement variance.** Host is a shared `powersave` machine; p99/max
   figures include scheduler jitter (e.g., 48 kHz engine first-chunk max
   361 µs vs p99 116 µs). Benchmarks were not overwritten; raw logs preserve
   all counts including the 96 kHz 6.05 ms outlier in
   `BenchmarkPCMStreamUtterance`.
