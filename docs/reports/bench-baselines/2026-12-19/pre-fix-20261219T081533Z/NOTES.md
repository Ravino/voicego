# 2026-12-19 baseline capture notes (provisional)

This baseline was captured on the uncommitted `feat/latency-gates` working
tree at commit `d3d10da` (branch merge point `feat/engine-params`; working
tree dirty — see `CONDITIONS.md`). The tree was being edited by other agents
during capture, so treat this as a provisional snapshot of the current tree,
not a released performance target.

## What is in this directory

- `micro.txt` — full raw output of `make bench-micro` (all 9 micro packages,
  `-count=5`, `-benchtime=200ms`). Run dir:
  `build/bench/runs/20261219T081533Z/`.
- `e2e.txt` — raw output of the runnable E2E benchmarks
  (`BenchmarkSynthFirstChunk`, `BenchmarkMTLS_SpeakToBegin/{unix,tcp,tcp+mtls}`)
  from the same run, command:
  `go test -p 1 -run '^$' -bench='BenchmarkSynthFirstChunk|BenchmarkMTLS_SpeakToBegin' -benchmem -benchtime=500ms -count=3 -timeout=4m ./internal/plugin ./cmd/voicegod`.
  Raw `go test` output merges plugin stderr into benchmark rows for the mTLS
  subtests (continuation lines); `scripts/bench_gate.sh` reassembles them.
- `CONDITIONS.md` — host/toolchain/load/command record for the micro run.

### Blocked: `BenchmarkE2EFirstChunkLatency` hangs on this tree

`make bench` was also run once in full; it produced the preserved failing run
at `build/bench/runs/20261219T080643Z/` (`e2e.txt` = 854-line goroutine dump,
`micro.txt` = first full micro run). The `cmd/voicegod` benchmark never
completed:

- Root cause (verified by reading the dump and by a diagnostic
  `go test -overlay` copy outside the tree): since commit `5334f81`
  ("Update internal/types/notification.go"), notifications default to off
  (`NotifyMask` zero, matching upstream speech-dispatcher), and
  `BenchmarkE2EFirstChunkLatency` sends no `SET self NOTIFICATION all on` after
  `HELLO`. The 701/702 events are therefore never emitted.
- `readUntilCode` uses `bufio.Reader.ReadString('\n')` without a connection
  read deadline, so after ignoring the non-701 replies it blocks forever.
  Go's `go test -timeout` does not bound benchmarks: `testing.M.Run` calls
  `m.stopAlarm()` before `runBenchmarks` (`testing/testing.go:2140-2158`).
  The Makefile's outer `timeout -k 5s 5m` is the only bound.
- Diagnostic overlay measurement (temporary copy adding `SET self
  NOTIFICATION all on` + 220 ack after HELLO; **not applied to the repo**,
  `cmd/**` is outside perf-engineer's ownership): `309378 ns/op`,
  `277.3 us/first-chunk`, `13227 B/op`, `218 allocs/op` at `-benchtime=200ms
  -count=1`. Suggested fix for the owner of
  `cmd/voicegod/integration_perf_test.go`: subscribe to notifications after
  HELLO (as `perf_gate_test.go` / `TestMTLS_Latency_FirstBegin` already do)
  and set a per-iteration `conn.SetReadDeadline` (or equivalent) in
  `readUntilCode`.

`BenchmarkE2EFirstChunkLatency` is consequently absent from `e2e.txt`.
`make bench-gate` will fail with "gated benchmark not found" until it is
fixed and the baseline re-captured. Do not overwrite this baseline; create a
new dated directory with `make bench-baseline` after the fix.

## Threshold results on this capture (contract §3.3)

Gated benchmarks that PASS:

- `BenchmarkSSIPReadCommand`: ~34 ns/op, 0 allocs/op.
- `BenchmarkFramedReadCommand`: ~60 ns/op, 1 alloc/op.
- `BenchmarkSynthFirstChunk`: ~132 µs/op, 109 allocs/op.
- `BenchmarkEspeakFirstChunk`: ~114 µs/op, 10 allocs/op.
- `BenchmarkAlsaWriteLatency`: ~8.2 µs/op, 0 allocs/op.
- `BenchmarkJackWriterHotPath`: ~3.6 µs/op, 0 allocs/op.
- `BenchmarkJackWriteToRingbuffer`: ~1.46 µs/op, 0 allocs/op (fixed harness
  completes cleanly; previously hung).
- `BenchmarkObserveHotPath`: ~197 ns/op, 0 allocs/op (new baseline row).
- `BenchmarkHasVoice_{Miss,HitLast,HitFirst}` and
  `BenchmarkSnapshotHasVoice_{HitLast,Miss}_Indexed`: 7–12 ns/op, 0 allocs/op.

Gated benchmarks that FAIL on this capture (engineer action needed; thresholds
were NOT relaxed):

1. `BenchmarkDispatchEnqueueToFirstChunk`: median **20,207 ns/op** (ceiling
   15,000; target 10,000) and **49 allocs/op** (freeze ceiling 25; baseline
   report had 10.5 µs/25 allocs before the arbiter landed). A `-memprofile`
   (`build/scratch/dispatch-current-mem.pprof`) attributes alloc objects to
   the output arbiter: `leaseOp` 13.8% flat, `pumpDeviceOps` 11.8%,
   `Acquire` 8.5%, `grantNext` 3.4%, `handleDrain` 4.0% (plus
   `context.WithCancel` per operation).
2. `BenchmarkSnapshotHasVoice_WithLang_Indexed` and
   `BenchmarkSnapshotHasLanguage_Indexed`: **~210–214 ns/op, 5 allocs/op,
   88 B/op** vs ceiling 50 ns/op and 0 allocs/op (baseline report: 21.0 /
   11.4 ns, 0 allocs). The plain name index is still 11 ns/0 allocs; the
   language-tag path (`types.NormalizeLanguageTag`/`MatchLanguage`) now
   allocates.
3. `BenchmarkE2EFirstChunkLatency`: blocked as above; overlay diagnostic
   measured 218 allocs/op vs ceiling 171 (alloc profile
   `build/scratch/e2e-current-mem.pprof`: `ssip.Writer.Event`/`Reply`,
   gRPC client stream setup, arbiter `handleWrite`, session `event`).

`BenchmarkDispatchEnqueueOnly` named in the contract §3.3 is not present in
the tree (`internal/dispatch/bench_test.go`); it was not added because
`internal/**` is outside perf-engineer's write scope.

## E2E first-sink-write gate (separate test, same tree)

`go test -run '^TestPerf_' -v ./cmd/voicegod` passed on this capture:

- `TestPerf_E2EFirstSinkWriteP99`: 300 samples, speak→first-sink-write
  p50=143.3 µs, p95=279.8 µs, p99=364.0 µs, max=697.4 µs; speak→701 p99=
  396.1 µs; cold first utterance=230.1 µs. (Baseline regression guard was
  skipped: `cmd/voicegod/testdata/e2e_first_sink_write_p99_ms.txt` does not
  exist yet.)
- `TestPerf_FirstSinkWriteStopPointSlowOpen`: prewarmed 690.6 µs (excludes
  the 30 ms open); un-prewarmed 30.699 ms (includes it).

## Idle RSS measurement (isolated stub daemon, null sink)

`scripts/measure_idle_rss.sh` run over the isolated test-daemon harness
(stub `voicegod` + `cmd/voicego-engine-stub`, null sink, socket under
`/tmp/user/1000/voicego-test/rss-20261219T081439Z`; daemon group stopped and
test dir removed afterwards). Raw output:
`build/bench/runs/20261219T081439Z-idle-rss/idle_rss.txt`.

| Idle HELLO conns | VmRSS |
|---:|---:|
| 0 | 17.97 MiB (18,400 KiB) |
| 10 | 19.39 MiB (19,856 KiB) |
| 50 | 25.24 MiB (25,844 KiB) |
| 100 | 29.54 MiB (30,252 KiB) |

Per-session slope 10→100 conns: 115.51 KiB/session (budget ≤128 KiB);
idle budget ≤30 MB PASS; 100-conn budget ≤45 MB PASS. This is the stub/null
in-process baseline only; engine child RSS and real audio sink memory are
separate.

---

## Follow-up after go-engineer fixes (2026-12-19, later same day)

On the updated working tree (still uncommitted on `feat/latency-gates`), the
go-engineer fixed the harness/benchmark findings and re-ran `make bench` fully
(run directory, preserved under ignored `build/`:
`build/bench/runs/20261219T112000Z-goengineer/`; conditions in its
`CONDITIONS.txt`). This is a candidate capture for a future baseline
re-promotion; the committed `micro.txt`/`e2e.txt` in this directory were NOT
overwritten.

Changes relevant to these numbers:
- `cmd/voicegod/integration_perf_test.go`: benchmark now sends
  `SET self NOTIFICATION all on` after HELLO and bounds every read with
  `conn.SetReadDeadline`, so `BenchmarkE2EFirstChunkLatency` completes instead
  of hanging.
- `internal/dispatch`: removed per-request context/timer/channel/op
  allocations, added a control-loop fast path and direct success replies from
  the executor, and added `BenchmarkDispatchEnqueueOnly` (paused-worker
  admission microbenchmark). Test fakes no longer retain unbounded histories
  (`FakeSynthClient` last-request only; bench sink uses `DiscardWrites`).
- `internal/types/language.go` + `internal/server/enginedir.go`: single-pass
  zero-allocation canonicalisation and exact-key fast paths for catalog lookups.
- `internal/ssip/writer.go`: allocation-free Reply/ReplyMulti/ReplyQueued/Event
  framing (byte-identical wire output).

Measured (medians of the run's `-count` replicates):

| Benchmark | Before (baseline in this dir) | After (run above) | Gate |
|---|---:|---:|---|
| `BenchmarkDispatchEnqueueToFirstChunk` | 20,207 ns / 49 allocs | 13,711 ns / 19 allocs | PASS (≤15 µs, ≤25 allocs) |
| `BenchmarkDispatchEnqueueOnly` | absent | 240.3 ns / 0 allocs | new baseline row (not yet in gate) |
| `BenchmarkSnapshotHasVoice_WithLang_Indexed` | 214.2 ns / 5 allocs | 21.07 ns / 0 allocs | PASS (≤50 ns, 0 allocs) |
| `BenchmarkSnapshotHasLanguage_Indexed` | 209.4 ns / 5 allocs | 12.29 ns / 0 allocs | PASS (≤50 ns, 0 allocs) |
| `BenchmarkE2EFirstChunkLatency` | absent from baseline | 207,049 ns (184.8 µs first-chunk) / 157 allocs | ceilings pass (≤1 ms, ≤171 allocs); baseline row missing |

`scripts/bench_gate.sh` against this baseline reports all present gated rows
PASS and exactly one failure: `BenchmarkE2EFirstChunkLatency: missing ns/op in
baseline` (the baseline `e2e.txt` predates the harness fix). Re-capturing and
promoting a new baseline (or adding the E2E row via `make bench-baseline`) is
required before `make bench-gate` can exit 0. `benchstat` was not installed, so
the p-value fallback note applies as before.
