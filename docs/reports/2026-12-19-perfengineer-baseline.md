# voicego performance anamnesis — measured baseline and gaps

- **Date:** 2026-12-19 (measurements 01:08–01:14 MSK)
- **Author:** perf-engineer (read-only assessment; no source edits)
- **Baseline:** branch `main`, commit `d0498681c15b5bd626363aae31094680addbbfc7`
- **Toolchain:** project-local Go 1.24.4 (`/www/voicego/.toolchain/go`), linux/amd64
- **Scope:** inventory existing benchmarks/reports, run safe pure-Go/stub benchmarks, assess measurement and regression infrastructure, read hot paths, compare README/SPEC/ROADMAP claims with evidence, recommend a minimal gate suite.
- **Safety:** no production service, audio device, ALSA/JACK server, speech-dispatcher or session bus was touched. No test daemon was launched. Benchmarks that boot an in-process server use a temporary socket under `TMPDIR=/www/voicego/build/tmp`, stub engine subprocesses (`cmd/voicego-engine-stub`) and the null sink; stub plugin processes exited via test cleanup. One JACK stub benchmark hung and only the exact process group started for it was terminated (see §4.5).

---

## 1. Executive summary

1. **The measured host-side (Go) path is far inside the latency budget, but only against stub engines and the null sink.** In-process E2E SSIP SPEAK→701 BEGIN is **~219 µs average** (benchmark) and **0.62–0.68 ms p99** (transport latency test) against the 30 ms / 50 ms targets. This proves the host dispatcher + gRPC + SSIP path is not the current latency bottleneck; it does **not** measure real synthesis or audible audio.
2. **The first-chunk stop point is not the audible first sample.** 701 BEGIN is emitted before the lazy sink is opened and before the first sink `Write` (`internal/dispatch/triple.go:821` vs `:829` and `:845`); the daemon deliberately keeps sink open lazy (`cmd/voicegod/main.go:347-357`). Sink open cost, resampling, device latency and playout latency are outside every current latency measurement.
3. **The “zero allocations per request on the hot path” claim is false for the host request path.** Measured: **25 allocs/op** for dispatch enqueue→BEGIN (including test fakes), **109 allocs/op** for plugin-host Synthesize→first chunk, **171 allocs/op** for E2E SSIP→701, **10 allocs/op** for espeak stub first chunk, **1 alloc/op** for binary framed command read. Only the sink writer hot paths measured 0 allocs/op (ALSA stub, JACK writer hot path).
4. **There is no continuous performance measurement path and no regression gate.** `make gate` runs build/test/vet/fmt-check and real-backend compiles only; there is no `make bench`, no CI config, no benchstat baseline, no stored thresholds, and no latency/RSS/underrun measurement in the daemon. SPEC §10’s latency histograms and Prometheus `/metrics` endpoint are unimplemented; `DESIGN_OBSERVABILITY.md` is design-only and references files that do not exist.
5. **Several documented claims are unverified or contradicted:** per-engine serialisation (`acquireEngineGate`) means independent triples do not run concurrently within one engine, contradicting the unqualified N× parallel-throughput claim; the default 1 MiB per-session read buffer (`internal/config/types.go:63`, `internal/server/session.go:223-227`) alone puts 30 idle connections at ~30 MiB, undermining the ≤30 MB idle-RSS target; real-engine first-chunk figures in `docs/ENGINES.md` come from owner hardware/tags not exercised by this baseline or the gate.
6. **Biggest measurement gaps:** no audible first-sample latency, no real-engine latency in the default gate, no throughput/parallel-scaling benchmark, no priority-preemption latency benchmark, no RSS/goroutine gate, no underrun/xrun gate, and a broken/hanging JACK full-write benchmark.
7. **Benchmarks that already work and should be frozen as a baseline gate:** ALSA stub write (9.5 µs/op, 0 allocs; target ≤100 µs/op), JACK writer hot path (3.5 µs/op, 0 allocs), indexed catalog lookups (11–21 ns vs 16.5 µs linear; ~1500×), text SSIP read (33 ns, 0 allocs), piper fast-path sanitize (82 ns, 0 allocs).

---

## 2. Measurement conditions (read this before comparing any number)

| Item | Value |
|---|---|
| Host CPU | Intel(R) Core(TM) Ultra 9 285H, 16 logical CPUs online, 1 thread/core, 1 socket, NUMA node0 |
| Kernel / OS | Linux 7.3.4+deb13-amd64 (Debian 13) |
| CPU governor | `powersave` (scaling MHz reported at 54% at start) |
| Memory | 31.6 GiB total, 13.3 GiB available at start (19 GiB used incl. cache); no swap pressure observed |
| Load at start | loadavg 4.93 / 7.66 / 7.08 (other agents/workloads were active on the shared host; a `cargo test --workspace` under `/www/a11y` was visible) |
| Load at end | loadavg 1.84 / 4.06 / 5.66 |
| Go | go1.24.4 linux/amd64, `GOTOOLCHAIN=local`, default `GOMAXPROCS` (16) |
| Build tags | default stub build (no `*_real` tags): pure-Go/stub ALSA, JACK, espeak, engines |
| Temp dir | `TMPDIR=/www/voicego/build/tmp` |
| Audio / daemons | No audio device, ALSA/JACK server, speech-dispatcher or production `voicegod` touched; no test daemon binary launched; only in-process test servers with stub plugin subprocesses and null/recording sinks |
| Run pattern | One `go test` at a time; `-benchmem -benchtime=1s -count=3` unless noted; tests `-count=1`; profiles noted separately |

**Caveat:** this is a shared, loaded host with a powersave governor, not a dedicated benchmark runner. Numeric comparisons to the owner’s i7-1355U figures in `docs/ENGINES.md` are not apples-to-apples. All raw outputs are preserved under `build/bench-*.txt`, `build/test-*.txt`, and profiles under `build/*.pprof`.

Toolchain setup used for every command:

```sh
export PATH=/www/voicego/.toolchain/go/bin:$PATH \
       GOPATH=/www/voicego/.toolchain/gopath \
       GOCACHE=/www/voicego/.toolchain/gocache \
       GOTOOLCHAIN=local \
       TMPDIR=/www/voicego/build/tmp
```

---

## 3. Inventory of existing benchmarks, measurements, docs and scripts

### 3.1 Benchmarks (`grep -rn "func Benchmark" --include="*_test.go"`)

25 benchmarks exist in 11 files. All were inspected before running; none of the default-build benchmarks opens a real audio device. Safety classification and disposition:

| File / benchmark | What it measures | Safe default build? | Run in this baseline? |
|---|---|---|---|
| `cmd/voicego-engine-espeak-ng/catalog_bench_test.go` — `HasVoice_Miss`, `HitLast`, `HitFirst`, `HasVoiceLegacyLinear_Miss`, `HitLast`, `NewCatalog_Full` | Catalog `hasVoice` O(1) index vs legacy linear scan; catalog construction (6 benchmarks) | Yes, pure Go | Yes |
| `cmd/voicego-engine-piper/sanitize_test.go` — `SanitizeForPiper_FastPath`, `SSMLPayload` | Piper text sanitizer fast path/SSML | Yes, pure Go | Yes |
| `internal/dispatch/bench_test.go` — `DispatchEnqueueToFirstChunk` | Enqueue → worker pickup → fake synth begin event with null-ish test sink | Yes, in-process fakes | Yes |
| `internal/plugin/bench_test.go` — `SynthFirstChunk` | gRPC host Synthesize→first chunk against built stub plugin | Yes; spawns stub plugin subprocess, no daemon/audio | Yes |
| `internal/ssip/reader_test.go` — `SSIPReadCommand` | Text SSIP command read from buffered corpus | Yes, pure Go | Yes |
| `internal/ssip/framing_test.go` — `FramedReadCommand` | Binary framed command read | Yes, pure Go | Yes |
| `internal/server/enginedir_bench_test.go` — 6 `SnapshotHasVoice/HasLanguage` benches | Server-side catalog indexed vs linear (~14,700 voices) | Yes, pure Go | Yes |
| `plugins/output/alsa/bench_test.go` — `AlsaWriteLatency` | Stub ALSA sink Write handoff path (`!alsa_real`) | Yes; in-memory stub backend, no ALSA | Yes |
| `plugins/output/jack2/bench_test.go` — `JackWriteToRingbuffer`, `JackWriterHotPath`, `JackProcessCallback` | Stub JACK sink full Write; writer SRC+fanout hot path; placeholder process callback (`!jack_real`) | Yes; in-memory stub backend, no JACK | `WriterHotPath` yes; `WriteToRingbuffer` **hung** (killed after >120 s); `ProcessCallback` skipped (needs `-tags jack_real`) |
| `plugins/speech/espeak/bench_test.go` — `EspeakFirstChunk` | Stub espeak engine Synthesize→first chunk (`!espeak_real`) | Yes; stub backend, no audio | Yes |
| `cmd/voicegod/integration_perf_test.go` — `E2EFirstChunkLatency` | SSIP SPEAK→701 BEGIN via in-process server + stub plugin + null sink | Yes; temp socket + stub plugin subprocess, no daemon/audio | Yes |
| `cmd/voicegod/mtls_integration_test.go` — `MTLS_SpeakToBegin` (unix, tcp, tcp+mtls) | Steady-state SPEAK→701 over plain/mTLS transports, stub engine/null sink | Yes; temp sockets + stub plugin | Yes (with `-benchtime=500ms`) |

Missing benchmarks named in design docs:
- `DESIGN_PHASE2.md:1429-1440` lists 8 benchmarks: `BenchmarkEspeakFirstChunk`, `BenchmarkEspeakSteadyChunk`, `BenchmarkAlsaWriteLatency`, `BenchmarkAlsaDrain`, `BenchmarkJackProcessCallback`, `BenchmarkJackWriteLatency`, `BenchmarkResample22050To48000`, plus assertions. Only 3 of the 8 have implementations (`EspeakFirstChunk`, `AlsaWriteLatency`, and JACK hot path); `EspeakSteadyChunk`, `AlsaDrain`, `Resample22050To48000`, real `JackWriteLatency` are absent; `JackProcessCallback` is a Skip.
- `DESIGN_OBSERVABILITY.md:497-508` lists telemetry benchmarks (`BenchmarkWriterSubmit_TelemetryOff/On`, `BenchmarkSPEAK_TracingOff/On`, `BenchmarkEncode`) — none exist; telemetry itself is not implemented.
- `DESIGN_CATALOG_CONTRACT.md:1008-1016` lists catalog resolution benchmarks — not present in the tree (only the `hasVoice` benches above).

### 3.2 Existing measurements in docs

| Document | What it reports | Hardware / conditions | Assessment |
|---|---|---|---|
| `AUDIT.md:680` | `BenchmarkSnapshotHasVoice_HitLast_Indexed=13ns/op` vs `Linear=29µs/op` (~2200×); pprof 2026-06-07 attributed 12% cum CPU to linear `hasVoice`; SIGUSR2 file-pprof present in production | Not recorded beyond "2026-06-07" | Order-of-magnitude confirmed (we measured 11.1 ns vs 16.7 µs, ~1500×); the exact 13 ns/29 µs numbers did not reproduce on this host |
| `docs/ENGINES.md` | Steady-state first-chunk per-run: espeak-ng ~1.6 ms, rhvoice ~5 ms, piper ~68 ms (num_threads=4), classic espeak ~30–34 ms; cold loads rhvoice ~192 ms, piper ~1.1 s | Owner’s Debian 13 / i7-1355U, real-tag `TestReal_FirstChunkTiming_PerRun` runs 4.7–4.10 | Real-tag tests exist (`cmd/voicego-engine-*/backend_real_test.go`, `internal/plugin/warmup_real_test.go`) but require `*_real` builds/libs and are not run by `make test`/`gate`, and are different hardware; not verified in this baseline |
| `docs/ROADMAP.md` | piper sentence-buffer / ~68 ms at NumThreads=4; Path A streaming could lower it; sink MaxChunkFrames 65536→8192 RSS idea; "candidate" items | Owner hardware/analysis | Unverified on current commit/hardware; no benchmark or gate tracks these |
| `ALSA_ARTIFACTS.md`, `ALSA_ECHO.md` | Audio artifact/echo/END-timing captures: 85.3 ms pad on `default`, END 4326 ms ALSA vs 4316 ms JACK, residual analysis | Owner’s audio stack, loopback captures | Correctness/audio-artifact evidence, not first-chunk p99/CPU/RSS/underrun metrics; no repeatable benchmark harness |
| `DESIGN_ENGINE_POOL.md:602-616` | Projected gRPC hop +50–150 µs and pool throughput 1.7–1.9× | Design projections | Not measured; our host-path stub measurement is in the same order (~137 µs plugin first chunk, ~219 µs E2E) |
| `docs/reports/2026-12-19-testengineer-coverage.md` | Test coverage, 25 benchmarks, latency assertions list; p99 1.08 ms under `-race` | This host, stub suite | Consistent with our `TestMTLS_Latency_FirstBegin` result |
| `docs/reports/2026-12-19-architect-anamnesis.md`, `2026-12-19-reviewer-audit.md` | Concurrency/perf hazards: shared sink across engines, unbounded effective queues, no metrics, no perf gates, per-session 1 MiB buffer, etc. | Static review | We confirm the relevant perf points from code reading below |

### 3.3 Scripts and harness

`scripts/` contains only test-daemon integrity/guard and composition scripts (`start_test_daemon.sh`, `test_harness_guard.sh`, `test_guard_regression.sh`, `composition_verify.sh`, `assert_real_sink.sh`). There is **no performance script**, no latency harness runner, no benchmark runner, and no threshold checker. The scripts README confirms `scripts/` exists to guard stale test binaries; latency/PCM numbers are expected to come from manual/acceptance runs.

### 3.4 Observability and profiling infrastructure

- **pprof HTTP server:** optional, started only if `[server].pprof_addr != ""` (`cmd/voicegod/main.go:313-337`), serving `/debug/pprof/{index,cmdline,profile,symbol,trace}` plus a `/debug/wedge` text endpoint with `streams_in_flight` and `active_triples` (`main.go:324-328`).
- **Config mismatch:** `SPEC.md:277` says pprof default `127.0.0.1:6060`; `configs/voicego.toml.example:33` ships `pprof_addr = ""` (disabled by default).
- **SIGUSR2 on-disk pprof bundle:** `cmd/voicegod/main.go:605-758`; captures cpu/heap/mutex/block profiles + `metrics.txt` to `/tmp/voicegod-<pid>-<ts>-*` (note: hardcoded `/tmp`, outside the designated test-dir convention). `metrics.txt` (`main.go:808-837`) prints `streams_in_flight`, `active_triples`, engines count/state, goroutines, alloc/heap/heap_objects/GC count. One capture at a time; CPU profile defaults to 30 s (`VOICEGO_PPROF_SECONDS`).
- **Missing:** no `/metrics` Prometheus endpoint, no `expvar`, no `runtime/metrics` HTTP export, no latency histograms (queue dwell, first-chunk, sink write), no tracing, no continuous counters for xruns/underruns/drops through an endpoint. `DESIGN_OBSERVABILITY.md` is DESIGN ONLY; its referenced files `plugins/output/alsa/metrics.go`, `internal/dispatch/metrics.go`, `internal/telemetry/promtext` do not exist in this tree (confirmed with `find`/`grep`; `internal/` has no `telemetry` package).
- **Engine-side profiles:** SIGUSR2 handlers exist in engine plugins (per `scripts/composition_verify.sh` markers); not exercised here.
- **Tools available:** `go tool pprof`, `go tool trace`, `/usr/bin/perf` on the host; **no `benchstat`** installed and no `golangci-lint` on PATH.

### 3.5 Gates / CI

- `Makefile`: `gate: build test vet fmt-check` + four real-tag engine compiles + whole-tree `REAL_TAGS` build. No bench target, no perf threshold, no stored baseline, no `verify-ldd` inside `gate`, no `race` inside `gate`.
- `.claude/skills/gate/SKILL.md`: run `make build/test/vet/fmt-check/gate`, plus `GOMAXPROCS=6 make race` only for concurrency-relevant changes. No benchmarks.
- No CI configuration files (`.github/`, etc.) exist in the repo. `make race` omits some packages (architect F-17).
- Test-level latency checks that exist:
  - `cmd/voicegod/mtls_integration_test.go:805-862` `TestMTLS_Latency_FirstBegin`: 200 iterations × unix/tcp/tcp+mtls, asserts p99 SPEAK→701 ≤ **30 ms**; stub engine (`null` name, silence mode) + null sink; skips in `-short`.
  - `cmd/voicegod/integration_test.go:171-194`: asserts BEGIN latency ≤ **200 ms** (stub + null sink) — 6.7× looser than the 30 ms SPEC budget.
  - `cmd/voicegod/integration_crash_test.go:463-466`: asserts SPEAK on DEAD engine ≤ 1 s.
  - Real-tag tests assert per-run first-chunk ≤ ~50–60 ms ceilings, but are not part of `make test`/gate.
  - Stress/ramped tests (`TestMultiEngine_RampedConcurrency_FirstChunkPerRun`, `TestVariantC_RapidSetOutputModuleCycling`) **log** per-run latencies only; no failure threshold.

---

## 4. Measured baseline (this host / conditions)

All commands use the toolchain env from §2 and `cd /www/voicego`. Raw outputs are preserved in `build/`.

### 4.1 Microbenchmarks (stub / pure Go)

| Benchmark | Replicates (3×) | Median | B/op, allocs/op | Stated target in code/doc | Verdict |
|---|---|---|---:|---|---|
| `BenchmarkDispatchEnqueueToFirstChunk` | 8697, 10935, 10461 ns/op | **10.46 µs** | ~1935 B, **25 allocs** | `bench_test.go:13-14`: ≤10 µs/op, **0 allocs/op** | Latency borderline (~8.7–10.9 µs); **alloc target missed 25×** |
| `BenchmarkSSIPReadCommand` | 33.75, 33.32, 33.42 ns/op | **33.4 ns** | 15 B, **0 allocs** | `reader_test.go:222-223`: 0 allocs/op | Pass (latency well under text path comment) |
| `BenchmarkFramedReadCommand` | 88.62, 95.67, 67.48 ns/op | **88.6 ns** | 19 B, **1 alloc** | `framing_test.go:413-416`: match/beat ~80 ns, 0 allocs | Speed near target; **1 alloc/op misses 0-alloc target** |
| `BenchmarkSnapshotHasVoice_HitLast_Indexed` | 11.10, 11.20, 11.05 ns/op | **11.1 ns** | 0, 0 | O(1) index | Pass |
| `BenchmarkSnapshotHasVoice_HitLast_Linear` | 16764, 16710, 16615 ns/op | **16.7 µs** | 0, 0 | pre-fix reference | Reference |
| `BenchmarkSnapshotHasVoice_Miss_Indexed` | 10.14, 10.26, 10.08 ns/op | **10.1 ns** | 0, 0 | O(1) index | Pass (vs linear ~16.3 µs) |
| `BenchmarkSnapshotHasVoice_Miss_Linear` | 15916, 16553, 16360 ns/op | **16.4 µs** | 0, 0 | pre-fix reference | Reference |
| `BenchmarkSnapshotHasVoice_WithLang_Indexed` | 21.21, 20.95, 21.00 ns/op | **21.0 ns** | 0, 0 | composite index | Pass |
| `BenchmarkSnapshotHasLanguage_Indexed` | 11.48, 11.34, 11.41 ns/op | **11.4 ns** | 0, 0 | language set | Pass |
| `BenchmarkHasVoice_Miss` (espeak-ng) | 6.992, 7.063, 7.005 ns/op | **7.01 ns** | 0, 0 | O(1) nameSet | Pass |
| `BenchmarkHasVoice_HitLast` | 7.801, 7.846, 7.889 ns/op | **7.85 ns** | 0, 0 | O(1) | Pass |
| `BenchmarkHasVoice_HitFirst` | 7.785, 7.912, 7.920 ns/op | **7.91 ns** | 0, 0 | O(1) | Pass |
| `BenchmarkHasVoiceLegacyLinear_Miss` | 15677, 15285, 16702 ns/op | **15.7 µs** | 0, 0 | reference | Reference (~2200× slower) |
| `BenchmarkHasVoiceLegacyLinear_HitLast` | 17801, 17327, 17353 ns/op | **17.4 µs** | 0, 0 | reference | Reference |
| `BenchmarkNewCatalog_Full` (14,700 voices) | 3.687, 4.293, 4.589 ms/op | **4.29 ms** | 5.41 MB, 16,171 allocs | one-time at plugin init | Acceptable as one-time (not hot path); guard against per-RPC rebuild |
| `BenchmarkSanitizeForPiper_FastPath` | 83.08, 82.19, 86.75 ns/op | **83.1 ns** | 0, 0 | fast path | Pass |
| `BenchmarkSanitizeForPiper_SSMLPayload` | 233.6, 162.3, 145.6 ns/op | **162.3 ns** (noisy) | 96 B, 1 alloc | SSML path | 1 alloc/op |
| `BenchmarkEspeakFirstChunk` (stub) | 134202, 132086, 133473 ns/op | **133.5 µs** | ~9.4 KB, **10 allocs** | `bench_test.go:15-18`: ≤5 ms/op, **0 allocs** | Latency passes by ~37×; **alloc target missed** |
| `BenchmarkAlsaWriteLatency` (stub) | 9696, 9576, 9412 ns/op | **9.58 µs** | 0, **0 allocs** | `bench_test.go:12-14`: ≤100 µs/op, 0 allocs | **Pass** |
| `BenchmarkJackWriterHotPath` (stub) | 3429, 3609, 3583 ns/op | **3.58 µs** | 0, **0 allocs** | 0 allocs/op, SRC-dominated | **Pass** (stub; excludes goroutine handoff) |
| `BenchmarkJackWriteToRingbuffer` (stub) | **no result** — hung >120 s in first bench | — | — | full Write path | **Broken harness** (see §4.5) |
| `BenchmarkJackProcessCallback` | skipped | — | — | needs `-tags jack_real` | Missing real/build-tag benchmark |

Command (one representative; same pattern for each package, serialized):

```sh
go test -run '^$' -bench 'BenchmarkDispatchEnqueueToFirstChunk' -benchmem -benchtime=1s -count=3 ./internal/dispatch/
go test -run '^$' -bench 'BenchmarkSSIPReadCommand|BenchmarkFramedReadCommand' -benchmem -benchtime=1s -count=3 ./internal/ssip/
go test -run '^$' -bench 'BenchmarkSnapshot' -benchmem -benchtime=1s -count=3 ./internal/server/
go test -run '^$' -bench 'BenchmarkHasVoice|BenchmarkNewCatalog' -benchmem -benchtime=1s -count=3 ./cmd/voicego-engine-espeak-ng/
go test -run '^$' -bench 'BenchmarkSanitizeForPiper' -benchmem -benchtime=1s -count=3 ./cmd/voicego-engine-piper/
go test -run '^$' -bench 'BenchmarkEspeakFirstChunk' -benchmem -benchtime=1s -count=3 ./plugins/speech/espeak/
go test -run '^$' -bench 'BenchmarkAlsaWriteLatency' -benchmem -benchtime=1s -count=3 ./plugins/output/alsa/
go test -run '^$' -bench 'BenchmarkJackWriterHotPath' -benchmem -benchtime=1s -count=3 ./plugins/output/jack2/
```

Artifacts: `build/bench-dispatch.txt`, `build/bench-ssip.txt`, `build/bench-server-enginedir.txt`, `build/bench-espeak-ng-catalog.txt`, `build/bench-piper-sanitize.txt`, `build/bench-espeak-firstchunk.txt`, `build/bench-alsa-stub.txt`, `build/bench-jack2-hotpath.txt`, `build/bench-jack2-skipped.txt`, `build/bench-jack2-stub.txt` (hung run header preserved).

### 4.2 gRPC host path and E2E host path (stub engine, in-process server, null sink)

| Benchmark / test | Replicates | Result | Allocations | Notes |
|---|---|---|---:|---|
| `BenchmarkSynthFirstChunk` (`internal/plugin`) | 137947, 136124, 138373 ns/op | **~137 µs** | 8.96 KB, **109 allocs** | Builds and spawns `voicego-engine-stub`; measures Synthesize→first chunk over gRPC |
| `BenchmarkE2EFirstChunkLatency` (`cmd/voicegod`) | 229963 (224.3 µs metric), 224557 (218.6 µs), 224530 (219.0 µs) ns/op | **~219 µs/first-chunk** (median metric 219.0 µs) | 10.2 KB, **171 allocs** | In-process server + temp UDS + stub plugin + null sink; `ns/op` includes draining 702; no real synth/audio |
| `BenchmarkMTLS_SpeakToBegin/unix` | 286988, 286754, 280356 ns/op | **~0.287 ms/op** | 24.2 KB, 238 allocs | Stub engine (`null` plugin), null sink |
| `BenchmarkMTLS_SpeakToBegin/tcp` | 313980, 326480, 315012 ns/op | **~0.315 ms/op** | 24.2 KB, 238 allocs | Same |
| `BenchmarkMTLS_SpeakToBegin/tcp+mtls` | 356608, 362365, 363221 ns/op | **~0.362 ms/op** | 24.6 KB, 244 allocs | Handshake excluded (one connection) |
| `TestMTLS_Latency_FirstBegin` (unix) | 200 iters, 5 warmups | **p50 219.2 µs, p99 615.4 µs** | — | Budget 30 ms; stub/null engine+sink; skip in `-short` |
| `TestMTLS_Latency_FirstBegin` (tcp) | 200 iters | **p50 244.7 µs, p99 677.1 µs** | — | Same |
| `TestMTLS_Latency_FirstBegin` (tcp+mtls) | 200 iters | **p50 288.3 µs, p99 660.8 µs** | — | Same |
| `TestMultiEngine_RampedConcurrency_FirstChunkPerRun` | n=1/4/16/64 clients, 3 stub engines, null sink | n=1: 0.70 ms; n=4: 0.23–0.63 ms; n=16: max 1.62 ms, medians 0.83–0.93 ms; n=64: max 2.68 ms, medians 0.54–0.82 ms (225→701 per-run) | — | **Latency only**; no throughput or audio-duration metric; one client per connection, run once |

Commands:

```sh
timeout 120s go test -run '^$' -bench 'BenchmarkSynthFirstChunk' -benchmem -benchtime=1s -count=3 -timeout=90s ./internal/plugin/
timeout 150s go test -run '^$' -bench 'BenchmarkE2EFirstChunkLatency' -benchmem -benchtime=1s -count=3 -timeout=120s ./cmd/voicegod/
timeout 180s go test -run '^$' -bench 'BenchmarkMTLS_SpeakToBegin' -benchmem -benchtime=500ms -count=3 -timeout=150s ./cmd/voicegod/
timeout 120s go test -run 'TestMTLS_Latency_FirstBegin$' -v -count=1 -timeout=100s ./cmd/voicegod/
timeout 120s go test -run 'TestMultiEngine_RampedConcurrency_FirstChunkPerRun$' -v -count=1 -timeout=90s ./cmd/voicegod/
```

Artifacts: `build/bench-plugin-synth.txt`, `build/bench-e2e-firstchunk.txt`, `build/bench-e2e-transports.txt`, `build/test-mtls-latency-p99.txt`, `build/test-ramped-concurrency.txt`.

**What these numbers mean:** they measure SSIP parse + dispatch + cached EnsureReady + gRPC stream setup/first chunk + host events to 701, with a silent stub engine and a null sink. They are a valid **host-path baseline** (~0.22 ms mean, ~0.66 ms p99 vs 30 ms budget, ~45× margin). They are **not** a real-TTS, real-sink, or audible-latency measurement.

### 4.3 Profiles (E2E host path)

- **Clean CPU profile** (`-benchtime=2s -count=1 -cpuprofile=build/e2e-cpu2.pprof`, no memprofile; run: 214911 ns/op, 209.6 µs/first-chunk, 10000 iterations, 2.91 s sample duration):
  - `internal/runtime/syscall.Syscall6` 29.3% flat; `runtime.futex` 7.2%; `runtime.schedule` 35.5% cum; `runtime.findRunnable` 32.8% cum; `runtime.netpoll` 11.0% cum.
  - App functions cum: `dispatch.(*tripleWorker).run` 16.2%, `process` 15.5%, `processSegment` 15.2%; `plugin.(*Client).Synthesize` / gRPC `newClientStream` 9.0%; `plugin.(*SynthStream).Recv` 5.5%; `server.(*session).dispatchWriteOp` 5.2%; `session.run` 4.8%; `session.handleProtected` 2.4%.
  - Interpretation: the Go application path is small relative to syscalls and runtime scheduling; gRPC stream setup/teardown per utterance and channel/goroutine handoffs are the largest app costs. This argues against premature PGO or micro-optimising Go loops now, and for measuring real engine/audio time first.
- **Allocation profile** (`-memprofilerate=1` run; distorted latency 829 µs/op, use only for allocation sites; artifact `build/e2e-mem.pprof`):
  - Top alloc space: gRPC transport `readDataFrame` 1.59 MB, protobuf `consumeBytesNoZero` 1.41 MB, `bufio.NewReaderSize` 1.12 MB, `http2Client.newStream` 1.62 MB cum, `context` cancel/Done/propagate ~2 MB, `time.NewTimer`, `compress/flate` (gRPC internal), `ssip.(*Writer).Event` 0.42 MB cum, `dispatch.appendLane` 0.28 MB, `streamChunks` 0.74 MB cum.
  - The allocation profile was taken at `memprofilerate=1`, which adds substantial runtime sampling overhead; its CPU sample is not a latency baseline. The clean CPU profile above is the baseline.
- **Dispatch allocation profile** (`-benchtime=500ms -count=1 -memprofile=build/dispatch-mem.pprof`; run 7377 ns/op, 25 allocs/op):
  - Allocation objects include `FakeSynthClient.Synthesize` (test fake), `acquireEngineGate` (gateOwner + closure), `context.WithCancel`/`withCancel`/`propagateCancel`/`Done`, `time.NewTimer`, `strconv.formatBits` (utteranceID), `process`, `streamChunks`, `appendLane`, `processSegment`. Production-side allocations are dominated by per-request context/timer/gate/channel/goroutine setup; test-fake allocations inflate the absolute count.

Artifacts: `build/e2e-cpu2.pprof`, `build/e2e-mem.pprof`, `build/dispatch-mem.pprof`, `build/bench-e2e-profile-run.txt` (distorted), `build/bench-e2e-cpuprofile-run.txt`, `build/bench-dispatch-memprofile-run.txt`.

### 4.4 JACK full-write benchmark hang

`BenchmarkJackWriteToRingbuffer` (`plugins/output/jack2/bench_test.go:23-69`) did not complete within 120 s; it was killed (exact test process PIDs started by this session) after >3 minutes. The partial result header is preserved in `build/bench-jack2-stub.txt`. Root cause from code reading:

- It allocates an 8 MiB ring (`stub.ring = make([]byte, 8<<20)`) and uses `for i := 0; i < b.N; i++ { s.Write(ctx, chunk) }` (`bench_test.go:43-68`), never resetting the ring between iterations.
- `stubBackend.simRT` drains only one 1024-frame stereo period per ~21.3 ms tick (`plugins/output/jack2/backend_stub.go:145-230`); the writer at benchmark speed fills the 8 MiB ring, then `pushToRing` sleeps `time.After(21 ms)` on every Write (`plugins/output/jack2/writer.go:500-517`).
- Go’s benchmark calibration keeps increasing `b.N` until `benchtime` elapses; once the ring fills, each op costs ~21 ms, so `b.N` calibration explodes. The comment at `bench_test.go:20-22` claims “We use a fixed N below (ignoring the dynamic b.Loop adapter)”, but the code still uses the dynamic-calibrated `b.N`, so the claim is wrong.
- This is a benchmark-harness bug, not an audio-path failure: `BenchmarkJackWriterHotPath` works (3.58 µs/op, 0 allocs). `BenchmarkJackProcessCallback` only logs SKIP under the stub build (`build/bench-jack2-skipped.txt`).

---

## 5. Measurement-infrastructure assessment

### 5.1 What is missing for end-to-end latency targets

1. **No audible first-sample measurement.** The daemon emits 701 BEGIN on receiving the first PCM chunk (`internal/dispatch/triple.go:814-822`), **before** opening the sink (`:824-840`) and **before** the first `s.Write` (`:845-858`). Sink opening is lazy per output module (`internal/dispatch/sink.go:getOrOpen`; `cmd/voicegod/main.go:347-357` says prewarm is deliberately not wired). Therefore:
   - `BenchmarkE2EFirstChunkLatency`’s comment `integration_perf_test.go:20-27` calling 701 BEGIN “the SPEC §10/§13 first-chunk clock” is inaccurate for the audible path.
   - No current test/benchmark includes sink Open, first Write handoff, resampler, device buffer latency or DMA/playout latency. On a cold first utterance this can be tens of milliseconds (ALSA/JACK `Open` + `Prebuffer`; `Prebuffer`/period and dmix/aloop bridges are described in `SPEC.md:254-256`, `docs/DEPLOYMENT.md:173-188`).
2. **No real engine or real sink in the default gate.** Everything in `make test`/`gate` uses stub backends and null/recording sinks. `*_real` tests exist (and some record per-run first-chunk) but require native libraries and manual/owner runs; `make gate` compiles real tags but does not run them.
3. **No “synth-start” metric as defined.** The stated target is “synth-start p99 ≤30 ms for short utterances” (`README.md:78`, `CLAUDE.md:30`), while daemon tests measure SSIP SPEAK→701 (host+transport+gRPC) and engine docs measure engine `Synthesize→first PCM`. No code exposes queue dwell, engine first-chunk timestamp, sink first-write timestamp, or synthesis duration separately. `streamChunks` has the first-chunk stop point at `triple.go:814-822`, and `processSegment` starts Synthesize at `triple.go:462`, but neither is timed or exported.
4. **No throughput benchmark.** SPEC §13 claims N parallel triples ~N× single-stream up to NumCPU. `TestMultiEngine_RampedConcurrency_FirstChunkPerRun` logs per-run first-chunk latencies for 1/4/16/64 clients across three stub engines, but does not measure utterances/s, audio seconds/s, or per-engine scaling. It also uses one-shot clients per ramp.
5. **No priority-preemption latency benchmark.** Functional tests exist (`internal/dispatch/defensive_test.go:382-455` — IMPORTANT runs after the in-flight TEXT and before queued TEXTs; `dispatch_test.go:149-203` — lane ordering), but no latency measurement for queued preemption or for an IMPORTANT arriving while a long TEXT stream is active (it waits for active stream + drain; there is no in-flight preempt path except client STOP/CANCEL).
6. **No CPU/RSS/goroutine baseline or gate.** No benchmark measures daemon idle RSS, per-connection RSS, GC/heap growth, or goroutine count. No `runtime/metrics` scrape.
7. **No underrun/xrun gate.** `plugins/output/jack2/monitor.go` drains the C-side underrun counter every 250 ms and only logs `WARN`; `plugins/output/alsa/backend_alsa.go:73,366,420` increments an internal `underruns` counter in the real backend but it is not exposed through the sink interface or any endpoint. Tests use stub counters (`backend_stub.go`, `jack2_test.go:373-414`) and only assert log text/idle gating, not real device xruns under load.
8. **Test latency assertions are loose or host-only.** `TestMTLS_Latency_FirstBegin` asserts 30 ms p99 on stub/null, currently ~0.6 ms p99; `TestIntegration_HappyPath_SpeakStub` asserts 200 ms BEGIN. No assertion would catch a 10× host-path regression until it crossed 30 ms/200 ms.

### 5.2 Observability / profiling gaps

- No Prometheus `/metrics` or histograms despite `SPEC.md:274-279` (latency histograms for queue dwell, first-chunk synth, sink write; optional Prometheus endpoint). Only pprof HTTP (opt-in; example config defaults off, contradicting SPEC default) and SIGUSR2 one-shot bundle.
- `DESIGN_OBSERVABILITY.md` references non-existent `metrics.go` files and `internal/telemetry`; none of its proposed metrics/benchmarks/tests exist.
- Engine plugin SIGUSR2 capture exists in plugin binaries but there is no daemon endpoint/aggregation to collect per-engine first-chunk or sink underruns continuously.
- Useful existing diagnostic: `/debug/wedge` exposes `streams_in_flight` and `active_triples`; `writeMetricsDump` exposes goroutines/memory snapshot at signal time.

### 5.3 Regression-gate gaps

- No `bench` target in Makefile; no CI; no baseline files; no `benchstat` installed; no threshold enforcement anywhere.
- `/gate` does not run benchmarks, race by default, `verify-ldd`, or any performance assertion.
- Failing/hanging benchmark results are not recorded automatically; the hung JACK benchmark would fail calibration or be skipped by CI with a long timeout.

---

## 6. Hot paths and obvious inefficiencies (code reading; no optimisations applied)

Line numbers are from commit `d049868`.

### 6.1 Per-session memory and server request path

- **1 MiB read buffer allocated eagerly for every connection.** `internal/config/types.go:60-66` sets `DefaultMaxFrameSize = 1 << 20`; `internal/server/session.go:223-227` computes `readBufSize := srv.maxFrameSize` (floor 64 KiB) and calls `bufio.NewReaderSize(conn, readBufSize)`. Go’s `bufio.NewReaderSize` allocates `make([]byte, max(size, minReadBufferSize))` immediately (`.toolchain/go/src/bufio/bufio.go:50-58`). Thirty idle connections therefore allocate ~30 MiB on their reader buffers alone, before heap/goroutines/write channels/plugins; SPEC §13 wants idle server ≤30 MB RSS. This is also flagged as reviewer DISP-7. Mitigation (later, measure first): size the text-mode buffer small and grow/use a bounded line reader; binary commands can use the frame length directly.
- **Per-session writer queue:** `writeCh` cap 512 of `writeOp` structs (`session.go:245`, `:599`), ~20 KB per connection plus `activeMsgs` map and writer goroutine; not measured, contributes to RSS with many connections.
- **Per-SPEAK allocation and lock sites:** `enqueueSpeakOpts` locks `settingsMu`, copies settings, resolves catalog, builds `dispatch.Request`, logs Debug line (`session.go:1223-1436`), allocates `replyOp`/`eventOp` per response/event (`session.go:735-762`), `activeMsgs` map ops under mutex, and dispatcher `Enqueue` takes `d.mu.RLock` for the non-blocking channel send (`dispatch.go:355-369`). `Request` includes `Text`/strings; events and callback wrappers allocate per request.
- **Writing:** `ssip.Writer.Event` builds a `strings.Builder` and calls `fmt.Fprintf` 3–4 times per event (`internal/ssip/writer.go:63-76`); `Reply`/`ReplyMulti` use `fmt.Fprintf` and flush every frame (`writer.go:22-46`); `framedWriter.frame` writes header/payload then flushes (`framing.go:478-490`). This produces one write syscall per SSIP frame; not benchmarked in the suite (only readers have benchmarks).

### 6.2 Dispatcher and gRPC stream path

- **Per-request contexts/timer/channel/goroutine:** `process` allocates `context.WithCancel` (`triple.go:298`); `processSegment` allocates `synthReq` (`:399`), `utteranceID` via `strconv` (`:407`), a second `context.WithCancel` (`:412`), and the engine-gate release closure/`gateOwner` (`dispatch.go:614-622`); `streamChunks` allocates a `time.NewTimer` (`triple.go:690`), an **unbuffered** `recvCh` (`:694`) and spawns a **recv pump goroutine per utterance** (`:705-730`), plus a `Request` copy / `dropBeginAndEndSink` allocation per utterance (`triple.go:373-379`). Measured dispatch allocs: 25/op (including fake test client allocations); E2E: 171 allocs/op.
- **Engine gate serialises all Synthesize streams per engine:** `processSegment` acquires `acquireEngineGate` at `triple.go:427-428` before `EnsureReady`/`Synthesize`, and releases via defer after stream + sink `Drain` (`:493-558`). `acquireEngineGate` (`dispatch.go:580-622`) takes a per-engine `g.mu.Lock()` (blocking, not ctx-aware) and holds it for the entire stream. Consequences:
  - Multiple `(client, engine, voice)` triples on the **same engine** do not synthesize concurrently, regardless of different clients/voices; they queue on `g.mu`. This contradicts the unqualified “Independent triples run concurrently”/N× throughput wording for same-engine load; multi-engine parallelism remains.
  - A waiting higher-priority request cannot abort the gate wait; cancellation only fires after the previous stream unwinds.
  - `engineGatesMu` + map lookup happens on every segment; gateOwner pointer allocated per segment.
- **Queue lane shape:** `tripleWorker` drains all inbound into per-lane slices (`triple.go:939-959`), `appendLane` grows slices (`:968-976`); the effective pending work is unbounded beyond the inbound channel cap (architect F-02; `appendLane` appears in the alloc profile). Lane pop and cancel scans are O(n) over pending requests.
- **Sink sharing without write-level serialisation:** `sinkCache` doc says each opened sink is driven by one triple worker at a time (`internal/dispatch/sink.go:31-32`), but the cache returns the same `apisink.Plugin` for all triples/engines using the module; the only serialisation is the per-**engine** gate. Two different engines writing to one output module call `s.Write` concurrently (`triple.go:845`), which is a correctness race (reviewer DISP-1) and makes any throughput number for multi-engine-same-sink invalid/unpredictable. No per-module lock or arbiter exists.
- **gRPC transport/copy path:** `Client.Synthesize` creates a new gRPC stream per utterance (`internal/plugin/client.go:97-103`); `SynthStream.Recv` returns a new proto per chunk (`client.go:113-125`). Engine SDK chunker copies each chunk into a fresh `[]byte` because gRPC marshals asynchronously (`pkg/sdk/engine/chunker.go:145-157`); gRPC framing then copies into its read buffer and unmarshals into a new `Pcm` slice (`readDataFrame` + `consumeBytesNoZero` were the top two alloc-space consumers in the E2E profile). There is no buffer pool/reuse or zero-copy path. For ~20 ms chunks this is fine today, but it is the dominant per-request allocation source.
- **Lazy sink open on first PCM chunk:** `openSink` is called inside `streamChunks` after BEGIN (`triple.go:825-840`), carrying sink device open latency on the first utterance and not counted in 701 latency. `PrewarmSink` exists (`dispatch.go:314-325`) and is tested, but `cmd/voicegod/main.go:347-357` deliberately leaves it unwired pending real-hardware measurement.

### 6.3 Sink path

- **Per-chunk goroutine handoff and pools:** both ALSA and JACK `Write` submit a command to a writer goroutine through `cmdCh` and wait on `cmd.done` (`plugins/output/alsa/writer.go:776-838`, `plugins/output/jack2/writer.go:882-926`), acquiring/releasing pool objects per chunk. Measured ALSA stub full Write **9.58 µs/op, 0 allocs** (passes ≤100 µs target); JACK hot path (without handoff) **3.58 µs/op, 0 allocs**. The JACK full-write path is unmeasured because of the hung benchmark; the handoff there has no ctx-cancel-aware submit (it omits the `ctx.Done` case present in ALSA).
- **Per-chunk data passes:** ALSA scales every chunk into a scratch buffer for −3 dB headroom (`alsa/writer.go:508-520`, `headroom.go`) and runs the resampler front-stage (`alsa/src.go`; identity fast path returns input unchanged); JACK decodes S16LE byte-by-byte into `[]int16`, calls the resampler, clamps/finite-checks each float, and writes stereo float32 bytes one byte at a time (`jack2/writer.go:408-472`). At 3.58 µs per 10 ms chunk these loops are not currently a bottleneck; real SRC/CGO and device I/O will dominate, so optimise only with real-tag profiles.
- **Ring full backpressure allocates a timer per wait:** `jack2/writer.go:500-517` uses `time.After(periodNs)` inside the retry loop. Under a full ring this is per-retry allocation/timer churn; not steady-state when the RT consumer keeps up.
- **Real-backend config/buffer sizes:** `max_chunk_frames` defaults to 65536 frames for both sinks; JACK/ALSA allocate `monoIn` (65536 int16), `monoOut`/`stereoOut` (worst-case 16 kHz→48 kHz, `maxOutSamples`) once at Open (`jack2/writer.go:240-258`); ROADMAP notes reducing default to 8192 could save ~512 KiB/sink scratch, but no RSS measurement exists. ALSA silence pad is preallocated at Open (`alsa/writer.go:360`); JACK prefill/ring sizes are per open. These are per-process, not per-request, but relevant to RSS/embedded targets.
- **ALSA underruns not exposed:** real backend increments `underruns` (`plugins/output/alsa/backend_alsa.go:73,366,420`) but no reader/counter is in the `pcmHandle` contract (`plugins/output/alsa/backend.go`) and xrun recovery only logs/retries. JACK monitor logs every 250 ms (`jack2/monitor.go`); nothing gates on it.

### 6.4 Good news / verified micro-paths

- Server catalog `hasVoice`/`hasLanguage` are indexed O(1): 10–21 ns/op, 0 allocs vs 16–17 µs linear (~1500×) (`internal/server/enginedir.go`, `internal/plugin/catalog.go`; `AUDIT.md` claim confirmed in direction).
- Engine catalog `hasVoice` 7–8 ns, 0 allocs vs 15–18 µs legacy linear.
- Text SSIP `ReadCommand` 33 ns, 0 allocs; binary `FramedReadCommand` 67–96 ns with 1 alloc (the `string(slice)` copy; comment’s 0-alloc target not met).
- Piper sanitizer fast path 82 ns, 0 allocs.
- ALSA stub Write and JACK writer hot path meet their ≤100 µs/0-alloc targets.

---

## 7. Claims vs measurable evidence

| Claim | Where stated | Evidence in this baseline | Status |
|---|---|---|---|
| First-chunk latency ≤50 ms after request; synth-start p99 ≤30 ms for short utterances | `README.md:78`, `CLAUDE.md:30` | Host stub E2E mean ~219 µs, p99 0.62–0.68 ms; **no audible/sink-open/device measurement**; 701 emitted before sink Open/Write | **Host path passes; end-to-end claim unverified** |
| Real-engine steady-state first-chunk: espeak-ng ~1.6 ms, rhvoice ~5 ms, espeak ~30–34 ms, piper ~68 ms | `docs/ENGINES.md:32,83,136,215` (owner i7-1355U, real tags) | Real-tag tests exist but were not run here (stub build, no audio); hardware differs; not in gate | **Unverified on current commit/host** |
| piper ~68 ms at num_threads=4; Path A streaming could reduce it | `docs/ROADMAP.md:50-57` | No piper real benchmark in default gate | **Unverified** |
| Parallel synthesis: one worker per triple, independent triples run concurrently; N parallel triples ~N× throughput up to NumCPU | `README.md:73,93-96`, `SPEC.md:313-315` | Workers per triple exist; **per-engine gate serializes all Synthesize streams per engine** (`dispatch.go:580-622`, `triple.go:427-428`); shared sink unsynchronized; ramped test logs latency only for 3 stub engines/null sink (max 2.68 ms at 64 clients) with no throughput metric | **Partially contradicted; throughput unverified** |
| Idle server (no voices loaded) ≤30 MB RSS | `SPEC.md:296,316` | No RSS measurement; per-session default reader buffer 1 MiB eager (`session.go:223-227`, `config/types.go:63`) → ~30 MiB for 30 connections before overhead | **Unverified and likely violated with clients** |
| Zero allocations per request on hot path (verify: bench + pprof) | `SPEC.md:317` | Dispatch 25 allocs/op, plugin 109, E2E 171, espeak stub 10, framed read 1; ALSA/JACK hot paths 0 | **Contradicted for host request path; true for sink hot paths** |
| Latency histograms (queue dwell, first-chunk synth, sink write); optional Prometheus `/metrics` | `SPEC.md:274-279` | No histograms, no `/metrics`, no expvar/runtime/metrics; only pprof HTTP (opt-in) + `/debug/wedge` + SIGUSR2 dump | **Not implemented** |
| DESIGN_OBSERVABILITY V1 atomics exist in `alsa/metrics.go`, `dispatch/metrics.go`; benchmarks/telemetry planned | `DESIGN_OBSERVABILITY.md:11-12,185-240,497-508` | Files/packages absent; design-only document | **Stale/design-only; do not treat as code** |
| pprof HTTP default 127.0.0.1:6060 | `SPEC.md:277` | Example config ships `pprof_addr = ""`; code starts server only if non-empty | **Mismatch** |
| ALSA write ≤100 µs/op, 0 allocs; JACK hot path 0 allocs; espeak first chunk ≤5 ms, 0 allocs | `plugins/output/*/bench_test.go`, `plugins/speech/espeak/bench_test.go` | ALSA 9.58 µs/0 allocs pass; JACK hot path 3.58 µs/0 pass; espeak 133.5 µs/10 allocs (latency pass, alloc fail) | **Mixed** |
| `BenchmarkSnapshotHasVoice_HitLast_Indexed = 13 ns vs Linear = 29 µs (2200×)` | `AUDIT.md:680` | Measured 11.1 ns vs 16.7 µs (~1500×) on this host | **Direction confirmed; exact numbers not reproduced** |
| `BenchmarkJackWriteToRingbuffer` full path has zero allocations / measures handoff | `plugins/output/jack2/bench_test.go:15-24` | Benchmark hangs >120 s due to ring fill + dynamic `b.N`; hot path separates compute; comment about fixed N is false | **Broken harness / unverified** |
| HOST hasVoice O(1) pprof attribution 12% cum CPU | `AUDIT.md:680`, `internal/server/enginedir_bench_test.go:10-17` | O(1) confirmed; no retained profile from 2026-06-07 in tree | **Direction confirmed; historical profile not reproducible here** |
| DESIGN_PHASE2 benchmark suite (8 benches) | `DESIGN_PHASE2.md:1429-1440` | Only 3 relevant benchmarks exist; `JackProcessCallback` skipped; several missing | **Incomplete** |
| DESIGN_CATALOG_CONTRACT benchmark targets | `DESIGN_CATALOG_CONTRACT.md:1008-1016` | Benchmarks absent | **Not implemented** |

---

## 8. Recommended minimal benchmark and regression-gate suite (ordered by value/effort)

All suggested commands must run in isolation: source local toolchain; check `free -g` and `/proc/pressure/memory`; if available RAM < 4 GB set `GOMAXPROCS=6`; one `go test`/`go build` at a time; no test daemon or audio unless via `/live-test` guards and the designated `/tmp/user/1000/voicego-test` harness. Never overwrite a failure: keep raw output under `build/` or `docs/reports/` with hardware, governor, load, tags and date.

### Tier 0 — hours, highest value (pure-Go / stub, safe in gate)

1. **Fix the two broken benchmarks and wire a `make bench` baseline gate.**
   - Fix `BenchmarkJackWriteToRingbuffer` (reset ring per iteration or pin the drainer and bound N; do not let dynamic calibration hit the 21 ms sleep), add timeout, and either implement a `-tags jack_real` process-callback benchmark or stop claiming it exists.
   - Add a `bench` target running (serialized) stub benchmarks with `-benchmem -count=5`:
     ```sh
     go test -run '^$' -bench=. -benchmem -benchtime=200ms -count=5 -timeout=5m \
       ./internal/dispatch ./internal/ssip ./internal/server \
       ./cmd/voicego-engine-espeak-ng ./cmd/voicego-engine-piper \
       ./plugins/speech/espeak ./plugins/output/alsa ./plugins/output/jack2
     ```
     For server/client benchmarks that spawn stub plugins or sockets, use a separate target with `TMPDIR=/www/voicego/build/tmp` and `-timeout`:
     ```sh
     go test -run '^$' -bench='BenchmarkSynthFirstChunk|BenchmarkE2EFirstChunkLatency|BenchmarkMTLS_SpeakToBegin' \
       -benchmem -benchtime=500ms -count=3 -timeout=5m ./internal/plugin ./cmd/voicegod
     ```
   - Store baseline `-count=5` results alongside `docs/reports/` (or a benchmarks dir) and compare with **benchstat** (install into `.toolchain/gopath/bin`). Initial pass/fail: fail on >10% ns/op regression with p<0.05, and fail on any `allocs/op` increase. Freeze current numbers as the baseline; later tighten to the design targets after fixes.
2. **Measure and gate the host-path p99 and allocation baseline correctly.**
   - Add a dedicated E2E test/benchmark (in-process server + stub engine + recording/null sink) reporting p50/p95/p99 over ≥200 samples (never best-of-N). Record the stop point from SPEAK to **sink Write completion** for the first chunk (wrapping the sink to timestamp first write) as well as to 701 BEGIN. Thresholds: absolute p99 ≤30 ms (fail) and baseline-relative regression >20% (warn/fail); initial host baseline is ~0.66 ms p99 / ~219 µs mean; a tighter dedicated-runner budget (e.g. ≤5 ms p99) can be added once a non-loaded runner exists.
   - Add allocation assertions (`testing.AllocsPerRun` or benchmark allocs gate) for one E2E utterance and dispatch enqueue→BEGIN; freeze current 171 and 25 allocs/op and require no increase; design target 0 tracked separately (see hot-path fixes).
   - Tighten `TestMTLS_Latency_FirstBegin` (already 30 ms p99) with a baseline-relative check on a dedicated runner; keep it transport-focused.
3. **Add throughput/parallelism and priority-preemption measurements (stub engines, null/recording sink).**
   - Throughput benchmark: N ∈ {1,2,4,8,16} parallel clients, one engine vs two/three engines, measure utterances/s and audio-seconds/s (sum PCM frames / rates) plus per-request first-chunk latency; explicitly test same-engine vs different-engine. Expected: multi-engine scales; same-engine serialized by `acquireEngineGate` (confirm or expose). Proposed gate (stub, multi-engine): 4-stream throughput ≥2.5× single-stream and no 502s; document same-engine as serialized until the gate is redesigned.
   - Priority preemption benchmark: enqueue K queued TEXT requests, then IMPORTANT; measure enqueue→701 latency for IMPORTANT, and separately with a long in-flight TEXT; assert IMPORTANT precedes all queued TEXT (functional test already) and measure the queue-dwell/preemption latency distribution. State explicitly that in-flight preemption currently waits for active stream+drain (or requires STOP/CANCEL).
   - Include a sink-write queue test: two engines sharing one output module — this will currently reveal the unsynchronized shared sink; gate should not accept a throughput number until FIFO/ownership is fixed.

### Tier 1 — days, dedicated or optional perf job

4. **Real-engine, no-audio first-chunk gate (nightly/perf runner, requires `*_real` libs and voice data).**
   - Use real-tag engine plugin binaries with null/recording sink and in-process supervisor or isolated test daemon (no real audio device). Measure Synthesize→first PCM chunk per run for espeak-ng and rhvoice (short utterances, 50+ runs, no best-of-N), report p50/p95/p99 and cold-load first run separately. Proposed threshold: p99 ≤30 ms on a defined reference host for espeak-ng/rhvoice; record espeak/piper as documented carve-outs (~30–34 ms / ~68 ms on owner hardware, not failures). Store raw per-run logs.
   - Requires a declared reference machine (CPU, governor `performance`, no other load) or per-run condition metadata; current host is `powersave` and shared.
5. **Memory/RSS gate (test daemon or in-process server under `/live-test`).**
   - Measure `VmRSS`/Go heap for idle voicegod with null sink at 0, 10, 50, 100 idle SSIP connections. Proposed threshold: idle (0 clients, no voices loaded) ≤30 MB RSS; document/limit per-connection growth (current design predicts ~1 MiB/connection from the reader buffer alone). This measurement should drive the per-session buffer change; re-measure before/after.
6. **Observability V1 just enough to measure the targets.**
   - Add atomic counters + histograms for: queue dwell, engine first-chunk/synth-start, sink first-write/first-chunk, sink write duration, xrun/underrun counts (JACK monitor + ALSA backend), active triples/lane depth, per-session read buffer bytes. Expose a loopback text/Prometheus endpoint or extend `/debug/wedge`; keep hot-path overhead measurable with a bench (benchstat delta ≤5%; DESIGN_OBSERVABILITY suggested ≤10%). Add a smoke test that asserts histogram counts increment on one SPEAK and that counters include xrun fields. Use `runtime/metrics` for GC/heap/goroutine snapshots in the same dump.

### Tier 2 — audio-hardware validation (only with explicit orchestrator assignment and `/live-test` guards)

7. **Isolated audio-path first-sample and underrun gate.**
   - In a private JACK/ALSA loopback test stack (never the live desktop; private server/device/ports under the test dir), measure SSIP SPEAK→first non-silent loopback sample (including sink Open, resample, device period/playout) for short utterances; threshold ≤50 ms on JACK, ALSA compat recorded against its 50–150 ms tier (not 30 ms); assert zero underruns/xruns over 20 short utterances. Capture JACK monitor counter and ALSA underrun counter (requires exposing ALSA counter).
   - Verify cold-start (first SPEAK after boot) separately from warm sink; if lazy open misses the budget, wire/measure `PrewarmSink` and re-run.

### Go tooling (2026)

- **benchstat** for `-count=5` comparisons (install into `.toolchain/gopath/bin` or project-local tooling; not currently present); keep raw benchmark files as artifacts.
- **`go test -bench` with `b.Loop`** (already used in many benchmarks) and `b.Context`; use `-benchmem`, `-cpuprofile`, `-memprofile`, `-blockprofile`, `-mutexprofile`.
- **`go tool pprof`** for CPU/alloc/block/mutex; **`go tool trace`** for per-request scheduler latency/goroutine wakeups (the clean E2E CPU profile shows runtime scheduling/syscalls dominate, so trace is more informative than further Go CPU micro-tuning).
- **`runtime/metrics`** + `expvar`/`net/http/pprof` for continuous counters; `/debug/wedge` is a good existing pattern.
- **PGO:** defer. The clean E2E CPU profile is ~29% syscalls, ~35% runtime scheduling, with app code <20% cum and no steady-state CPU-bound hotspot; a representative production profile (real engines + real audio) is required before judging PGO. Revisit after Tier 1–2 measurements; PGO cannot fix syscall/device latency.
- **`perf`** is available on host for cgo/real-backend profiles later; no source changes needed now.

---

## 9. Fast wins to add now (no optimisation yet)

1. Fix `BenchmarkJackWriteToRingbuffer` and resolve `BenchmarkJackProcessCallback` (implement or mark explicitly non-gating); add a `make bench` + benchstat baseline file and include the pure/stub suite in the pre-report gate (or a separate `/bench` skill).
2. Add a real sink-write stop point to the E2E latency harness and a p99 E2E test with ≥200 samples; report 701 BEGIN and first-sink-Write separately.
3. Add allocation gates (`allocs/op`) for dispatch, plugin first-chunk, E2E; freeze current baselines and stop claiming zero allocations until fixed.
4. Add the throughput/parallelism and priority-preemption benchmark skeleton (stub engines) so the SPEC §13 N× claim has a number and same-engine gate serialisation is visible.
5. Add RSS/idle-connection measurement (can start as a small test with null sink) to quantify the per-session 1 MiB buffer risk before changing it.
6. Correct documentation drift: `DESIGN_OBSERVABILITY.md` stale file references; pprof default mismatch (SPEC vs config example); `integration_perf_test.go` comment calling 701 the audible first-chunk clock; `jack2/bench_test.go` “fixed N” comment; `SPEC.md` §10 unimplemented metrics clearly marked deferred; README throughput claim qualified per-engine.
7. Add a `scripts`/Makefile perf-run note documenting conditions (governor, loadavg, free RAM, build tags) so future numbers are comparable; preserve failing outputs alongside reruns per safety rules.

---

## 10. Risks and open questions

- **Audible first-chunk is unmeasured.** Until sink open/write/device latency is included, the 30 ms/50 ms targets are only host-path verified. The biggest risk is cold sink Open + device period/bridge latency under real ALSA/JACK configs, plus underruns on first utterance.
- **Real-engine performance is unverified on this commit/hardware.** `docs/ENGINES.md` numbers are from owner hardware/tests not runnable in default gate; piper is documented as outside the 30 ms budget. Need a defined reference machine and real-tag job.
- **Concurrency claims vs engine gate/shared sink:** same-engine triples serialize on `acquireEngineGate`; different engines sharing a sink are unsynchronised (correctness race). Any multi-engine throughput result is suspect until sink ownership is fixed.
- **Memory target likely fails with clients** due to 1 MiB per-session eager read buffers; idle RSS with zero clients and plugin processes is also unmeasured (plugin RSS separate).
- **Benchmark host noise:** measurements were taken at loadavg ~5 (then ~2) with a powersave governor and CPU scaling; exact numbers (especially ns/op) can vary run-to-run (e.g., dispatch 8.7–10.9 µs across replicates). Use benchstat on a controlled runner for gates.
- **No baseline for xruns/underruns or CPU/RSS** exists; JACK monitor only logs, ALSA counter not exposed.
- **Open questions for orchestrator/owner:** (a) Which machine/governor/load is the canonical perf runner for absolute gates? (b) Is the per-engine serialisation gate an accepted permanent constraint (documented caveat) or a temporary fix to revisit for throughput? (c) Should the first-chunk gate stop at 701 BEGIN, first sink Write, or first audible sample (loopback)? (d) Is the 30 MB idle-RSS target with or without connected SSIP clients? (e) Should real-tag perf tests run nightly/cron or only manual?

---

## 11. Artifacts

- Raw benchmark outputs: `/www/voicego/build/bench-*.txt`, `/www/voicego/build/test-mtls-latency-p99.txt`, `/www/voicego/build/test-ramped-concurrency.txt`.
- Profiles: `/www/voicego/build/e2e-cpu2.pprof`, `/www/voicego/build/e2e-mem.pprof` (memprofilerate=1; alloc sites only), `/www/voicego/build/dispatch-mem.pprof`.
- Report: `/www/voicego/docs/reports/2026-12-19-perfengineer-baseline.md`.
- No source files were modified. The only process started and terminated by this assessment was the hung `jack2.test` process group from `BenchmarkJackWriteToRingbuffer`.
