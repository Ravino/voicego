# 2026-12-19 baseline capture notes (provisional)

This baseline was re-captured on the uncommitted `feat/latency-gates` working
tree at commit `d3d10da` (branch `feat/latency-gates`, merge point
`feat/engine-params`; working tree dirty — see `CONDITIONS.md`) after the
go-engineer fixes for the hung E2E benchmark and the dispatch/catalog/writer
allocations. The tree is still uncommitted and the host is shared and
powersave-governed, so this remains a provisional snapshot, not a released
performance target.

## What is in this directory

- `micro.txt` — full raw output of `make bench-micro` (all 9 micro packages,
  `-count=5`, `-benchtime=200ms`). Source run dir:
  `build/bench/runs/20261219T083805Z-fresh/`.
- `e2e.txt` — raw output of the E2E benchmarks
  (`BenchmarkSynthFirstChunk`, `BenchmarkE2EFirstChunkLatency` and
  `BenchmarkMTLS_SpeakToBegin/{unix,tcp,tcp+mtls}`), same `make bench` run.
  Raw `go test` output merges plugin stderr into benchmark rows for the
  mTLS/E2E subtests (continuation lines); `scripts/bench_gate.sh` reassembles
  them.
- `CONDITIONS.md` — host/toolchain/load/command record for the capture.
- `pre-fix-20261219T081533Z/` — preserved earlier provisional capture
  (`micro.txt`, `e2e.txt`, `CONDITIONS.md`, `NOTES.md`). It is kept unedited
  and is never read by `bench-gate`.
- `NOTES.md` — this file.

Raw outputs were copied unedited from the completed run directory; no
benchmark numbers are hand-edited.

## Capture conditions (summary)

- UTC date: 2026-12-19T08:38:05Z; commit `d3d10da`, worktree dirty (56
  changed/untracked paths).
- Host: Intel Core Ultra 9 285H (16 logical CPUs), Linux 7.3.4+deb13-amd64,
  governor `powersave`, shared load average 4.10.
- Go 1.24.4 local toolchain; default stub build (no `*_real` tags); stub
  backends, in-process servers, null sink, isolated TMPDIR; no daemon or
  audio device touched.
- `benchstat` not installed; the gate used its median parser fallback and
  skipped p-values.

## Threshold results on this capture (contract §3.3)

All gated rows pass against the preserved pre-fix baseline (command:
`make bench-compare BENCH_RUN_DIR=build/bench/runs/20261219T083805Z-fresh`
before baseline promotion):

| Benchmark | Median ns/op | Allocs/op | Verdict |
|---|---:|---:|---|
| `BenchmarkDispatchEnqueueToFirstChunk` | 14,794 | 19 | PASS (≤15,000 ns, ≤25 allocs; was 20,207/49) |
| `BenchmarkSSIPReadCommand` | 35.70 | 0 | PASS |
| `BenchmarkFramedReadCommand` | 58.19 | 1 | PASS |
| `BenchmarkSynthFirstChunk` | 117,287 | 109 | PASS |
| `BenchmarkE2EFirstChunkLatency` | 231,948 | 157 | PASS (≤1 ms, ≤171 allocs; now present) |
| `BenchmarkEspeakFirstChunk` | 127,781 | 10 | PASS |
| `BenchmarkAlsaWriteLatency` | 10,266 | 0 | PASS |
| `BenchmarkJackWriterHotPath` | 3,513 | 0 | PASS |
| `BenchmarkJackWriteToRingbuffer` | 1,492 | 0 | PASS |
| `BenchmarkObserveHotPath` | 194.90 | 0 | PASS |
| `BenchmarkHasVoice_Miss` | 6.99 | 0 | PASS |
| `BenchmarkHasVoice_HitLast` | 8.11 | 0 | PASS |
| `BenchmarkHasVoice_HitFirst` | 7.87 | 0 | PASS |
| `BenchmarkSnapshotHasVoice_HitLast_Indexed` | 13.10 | 0 | PASS |
| `BenchmarkSnapshotHasVoice_Miss_Indexed` | 10.45 | 0 | PASS |
| `BenchmarkSnapshotHasVoice_WithLang_Indexed` | 22.11 | 0 | PASS (≤50 ns, 0 allocs; was 214.2/5) |
| `BenchmarkSnapshotHasLanguage_Indexed` | 12.45 | 0 | PASS (≤50 ns, 0 allocs; was 209.4/5) |

Non-gated informational rows recorded in the same output:

- `BenchmarkDispatchEnqueueOnly`: 240.30 ns/op, 0 allocs/op (baseline row;
  gated in `scripts/bench_gate.sh` with a 1000 ns/op absolute ceiling, +10%
  relative limit and 0 allocs/op freeze).
- `BenchmarkMTLS_SpeakToBegin/{unix,tcp,tcp+mtls}`: 359,139 / 370,885 /
  393,018 ns/op, 224 / 224 / 231 allocs/op (allocations down from 351/351/357
  in the pre-fix capture).
- `BenchmarkNewCatalog_Full`: 4,106,623 ns/op, 16,171 allocs/op (was
  89,672 allocs in the pre-fix capture).

## Gate verification

`make bench-compare` against the pre-fix baseline reported only the expected
`BenchmarkE2EFirstChunkLatency: missing ns/op in baseline` failure before
promotion; every other gated row was PASS. After promoting this capture:

- `make bench-gate` run at 2026-12-19T08:39:16Z (run dir
  `build/bench/runs/20261219T083916Z/`): **FAIL** under concurrent shared-host
  load (load average 4.40 at start; active `rustc`/`compile`/`go` processes
  from other work during the run). Rows failing vs this baseline:
  `BenchmarkDispatchEnqueueToFirstChunk` 22,393 ns (+51.37%, ceiling 15,000),
  `BenchmarkSSIPReadCommand` 44.80 ns (+25.49%), `BenchmarkE2EFirstChunkLatency`
  441,837 ns (+90.49%); MTLS rows also ~+50% but are informational. Alloc
  counts were unchanged (19 / 0 / 157). The failing run directory and its
  raw `micro.txt`/`e2e.txt`/`compare.txt` were preserved; nothing was
  overwritten.
- Rerun result after the host settled: see **Rerun** below.

## Pre-fix capture (preserved)

The earlier capture from run `build/bench/runs/20261219T081533Z/` is kept in
`pre-fix-20261219T081533Z/` (including its full `NOTES.md`). On that tree
`BenchmarkE2EFirstChunkLatency` hung (notifications default off since
`5334f81`, no subscription, no read deadline) and was absent from `e2e.txt`;
the dispatch benchmark was 20,207 ns / 49 allocs, language-tag lookups were
~210–214 ns / 5 allocs, and E2E allocs were above the 171 ceiling. Those
failures are recorded there and were not relaxed. The fix in
`cmd/voicegod/integration_perf_test.go` subscribes after HELLO and sets a
per-read deadline; dispatch/catalog/writer fixes landed in `internal/`.

The pre-fix notes also record a separate `TestPerf_*` run (E2E first-sink-write
p99 ~364 µs; prewarmed 690.6 µs vs un-prewarmed 30.699 ms) and the isolated
idle-RSS measurement (17.97 MiB at 0 conns, 29.54 MiB at 100 conns, slope
115.51 KiB/session). Those were not re-measured in this re-capture.

## Reruns and final gate status

Reruns were preserved alongside the failing run; no raw output was overwritten.

| Run dir (UTC) | Result | Notes |
|---|---|---|
| `build/bench/runs/20261219T083916Z` | FAIL | Shared-host contention (active `rustc`/`compile`/`go` from other work): dispatch 22,393 ns (+51.37%, ceiling 15,000), SSIP 44.80 ns (+25.49%), E2E 441,837 ns (+90.49%); MTLS ~+50% (info). Allocs unchanged. |
| `build/bench/runs/20261219T084519Z` | FAIL | Still contended (`rustc` active): `BenchmarkSynthFirstChunk` 189,019 ns (+61.16%), `BenchmarkE2EFirstChunkLatency` 316,162 ns (+36.31%); all other gated rows PASS; allocs unchanged. |
| `build/bench/runs/20261219T084857Z` | **PASS** | Competing compiles finished; `bench-gate` rc=0, all gated rows within thresholds, alloc freeze holds; `benchstat` absent (p-values skipped). |

Passing-run medians (baseline is the fresh capture above):

| Benchmark | ns/op | Δ vs baseline | Allocs/op | Verdict |
|---|---:|---:|---:|---|
| `BenchmarkDispatchEnqueueToFirstChunk` | 14,494 | -2.03% | 19 | PASS |
| `BenchmarkSSIPReadCommand` | 33.75 | -5.46% | 0 | PASS |
| `BenchmarkFramedReadCommand` | 59.33 | +1.96% | 1 | PASS |
| `BenchmarkSynthFirstChunk` | 123,230 | +5.07% | 109 | PASS |
| `BenchmarkE2EFirstChunkLatency` | 205,527 | -11.39% | 157 | PASS |
| `BenchmarkEspeakFirstChunk` | 116,325 | -8.97% | 10 | PASS |
| `BenchmarkAlsaWriteLatency` | 9,079 | -11.56% | 0 | PASS |
| `BenchmarkJackWriterHotPath` | 3,607 | +2.68% | 0 | PASS |
| `BenchmarkJackWriteToRingbuffer` | 1,453 | -2.61% | 0 | PASS |
| `BenchmarkObserveHotPath` | 194.00 | -0.46% | 0 | PASS |
| `BenchmarkHasVoice_{Miss,HitLast,HitFirst}` | 6.92 / 8.17 / 7.75 | -0.96% / +0.74% / -1.58% | 0 | PASS |
| `BenchmarkSnapshotHasVoice_{HitLast,Miss}_Indexed` | 11.55 / 10.60 | -11.83% / +1.44% | 0 | PASS |
| `BenchmarkSnapshotHasVoice_WithLang_Indexed` | 21.12 | -4.48% | 0 | PASS |
| `BenchmarkSnapshotHasLanguage_Indexed` | 11.74 | -5.70% | 0 | PASS |

Remaining failed thresholds: none on the settled run. The two FAIL runs above
are shared-host load artifacts (allocations identical; all other benchmarks
within noise), not code regressions; they are preserved at their run dirs.

How to reproduce:

```sh
. ./.envrc
make bench                 # fresh run dir under build/bench/runs/<UTC ts>/
make bench-gate            # fresh bench + comparison against this baseline
make bench-compare BENCH_RUN_DIR=build/bench/runs/<UTC ts>
```

Before running `bench-gate`, check that no other heavy build/test is active
on the shared host (`ps -eo pcpu,comm --sort=-pcpu | head`); concurrent
compilation makes E2E/plugin benchmarks 1.5–2x slower and trips the relative
gates even though allocations and absolute ceilings pass. `benchstat` is not
installed here, so the gate uses medians and skips p-values; install it into
`.toolchain/gopath/bin` for statistical gating.
