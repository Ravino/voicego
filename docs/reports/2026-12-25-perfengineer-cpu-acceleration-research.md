# CPU features / SIMD and PGO assessment (post-v2.8.4)

- **Date:** 2026-12-25
- **Tree:** `68cfd25` (main, after v2.8.4 `c98936a`), read-only review
- **Scope:** ROADMAP "Backlog — CPU features / SIMD and profiling"
  (`docs/ROADMAP.md:484-505`): PGO, profiling evidence, libsamplerate/soxr,
  ONNX Runtime / sherpa-onnx ISA flags, runtime-dispatched SIMD.
- **Host / conditions:** Intel Core Ultra 9 285H, 16 logical CPUs, Linux
  7.3.4+deb13-amd64, `scaling_governor=powersave`, shared host; load average
  0.86–2.0 during the light checks, 11 GiB available RAM, memory pressure 0.
  Go 1.26.12 from the cached toolchain module (see Toolchain note below).
  Build tags: default stub build for profile/benchmark; no daemons, no audio
  devices, no production paths touched.

## TL;DR

Measured evidence gives little or no upside to this backlog item now. Our own
Go/cgo DSP and protocol code is cold in every existing profile/measurement;
real latency and CPU are dominated by native TTS/ONNX Runtime inference in the
engine subprocess and by sink device I/O (cold open ~29–35 ms on ALSA/PipeWire).
PGO profiles only the stub in-process daemon benchmark, has no steady-state
Go hotspot to exploit, and would not touch synthesis; committed `default.pgo`
is absent and not worth adding on current evidence. libsamplerate costs
~0.33 % of one core at real time, so `soxr` cannot pay for a new dependency.
The prebuilt ORT 1.24.4 already has AVX2/AVX-512 runtime dispatch; the host
(and owner i7-1355U) has AVX2 only, so local ISA rebuilds are neither portable
nor useful. No SIMD kernel candidate clears the profiling bar.

## 1. PGO

### Current state and whether it works

- `default.pgo` is **not committed** anywhere in the tree (`git ls-files | grep
  pgo` finds only `scripts/gen_pgo.sh`; the only `default.pgo` on disk is Go's
  own in `.toolchain/gopath/pkg/mod/golang.org/toolchain@.../src/cmd/compile/`).
- `make pgo` is guidance only (`Makefile:480-497`); it prints that no profile
  is committed and documents the manual workflow.
- `make pgo-profile` calls `scripts/gen_pgo.sh` (`Makefile:498-499`), which
  profiles `BenchmarkE2EFirstChunkLatency` in `./cmd/voicegod` (in-process
  server + stub plugin over gRPC + null sink, SSIP SPEAK→701) and converts the
  CPU profile to Go's `-pgo` proto format.
- Verified end-to-end with the pinned Go 1.26.12 toolchain:
  `scripts/gen_pgo.sh build/pgo/research.pgo` exited 0, wrote a 17,356-byte
  profile (`BenchmarkE2EFirstChunkLatency-16`, 8024 iters, 307.0 µs/op,
  3.63 s test wall). It works; the profile is usable by `-pgo=file`.
- Release wiring: `scripts/build_release.sh:282-323` selects `pgo=off` by
  default unless `cmd/voicegod/default.pgo` exists or `PGO=1`/`PGO_PROFILE`
  is set; only `voicegod` is built with the profile (`:406`). `voicego`,
  `voicego-plugin`, and every engine plugin binary are built `-pgo=off`
  (`:415`, `:424`, `:446`). CI `release.yml` exposes an optional `pgo`
  dispatch input, default off (`release.yml:123-124,200-210`).

### What the generated profile contains

`go tool pprof -top build/pgo/research.pgo` (1.42 s samples, 39.3 % of wall):
Syscall6 16.2 % flat, `runtime.futex` 4.9 %, `runtime.lock2` 4.9 %,
`runtime.selectgo` 3.5 %, mutex lock 2.8 %, `runtime.mallocgc` 2.1 % flat /
11.3 % cum; application frames are fragmented and small (`bufio.Reader.fill`
0.7 %, gRPC `NewStream` 0.7 %). This matches the 2026-12-19 clean E2E profile
(`docs/reports/2026-12-19-perfengineer-baseline.md:195-200`): syscalls ~29.3 %
flat, runtime scheduling ~35.5 % cum, top app function `tripleWorker.run`
16.2 % cum. There is no compute kernel for PGO to optimize.

### Realistic gain for `voicegod`

- Go PGO typically buys low single digits of whole-program CPU on compute-bound
  Go code. Here the daemon's Go path is a small share of request time, and in
  production most latency is native TTS inference in the engine child plus
  blocking sink I/O. Expect **0–2 % of daemon Go CPU, zero measurable effect on
  synthesis/first-chunk latency**, and no effect at all on engine plugins
  (built `-pgo=off` and native libs unaffected).
- A quick A/B today on the shared powersave host was noise-dominated
  (PGO off: 393–500 µs/op over 5 runs; PGO on: 472–1621 µs/op, one scheduler
  outlier). This is **not** a valid measurement of a PGO win or loss; it only
  confirms the path is scheduling/syscall-bound and far from compute-bound.
- Determinism/release cost: `gen_pgo.sh` notes two runs produce different
  profile bytes, so CI-generated PGO is non-reproducible (`release.yml:123-124`
  already flags this); a committed `default.pgo` would restore reproducibility
  but adds a stale, workload-specific artifact (~17 KB for the stub case; a
  real profile likely larger) and must be re-validated on upgrades.

### What a representative profile would require (effort / risk)

1. Capture Go CPU samples from a real-stack daemon: either production
   `voicegod` via opt-in `pprof_addr` or SIGUSR2 30 s capture under real Orca
   traffic, or a real-stack test daemon (real espeak-ng/piper bundles + real
   voices + ALSA/PipeWire/null sink) driven by a synthetic SSIP SPEAK script
   for 30–60 s. Run on an otherwise idle host, repeat 2–3 times, merge with
   `go tool pprof -proto`.
2. Install as `cmd/voicegod/default.pgo` (auto-picked by `-pgo=auto`) or pass
   `PGO_PROFILE`; run `make bench-gate`/a dedicated A/B on the real stack
   before/after and compare against noise.
3. Effort: ~0.5–1 day including real-stack capture script, A/B and docs; risk
   is low technically, but maintainability/reproducibility overhead is real
   for expected gain inside noise. No production code depends on it.

## 2. Profiling evidence — actual hot paths

| Path | Measurement | Source |
|---|---|---|
| Stub in-process E2E (host path, no engine/sink) | ~206–232 µs/op (2026-12-19 baseline); today 307–500 µs/op under load; 157 allocs/op | `bench-baselines/2026-12-19/e2e.txt`, `NOTES.md`, this run |
| Stub dispatch enqueue→first chunk | 14.18–15.31 µs/op, 19 allocs/op | `bench-baselines/2026-12-19/micro.txt:16-20` |
| Live espeak-ng + ALSA real (run 3) | first chunk mean 6.67 ms, p50 bucket 10 ms, p99 38.85 ms; queue dwell mean 0.030 ms | `2026-12-19-perfengineer-live-observation.md:52-58` |
| Live cold sink open | ~29–35 ms of the ~39–40 ms cold first chunk (ALSA/PipeWire open); engine warm 7–23 ms | same, `:78-81` |
| Piper streaming daemon baseline | client first701 − plugin first_write = +0.86/+0.96/+0.07/−0.30 ms; phonemizer 2.4–2.7 ms; rest is ORT inference (plugin first_write p50 22.07/33.90/85.93/236.46 ms) | `2026-12-24-c-cpp-piper-streaming-phase0.md:174-202` |
| Newfon own Go windowed-sinc resampler (worst own DSP CPU found) | 0.499 % of one core @48 kHz, 0.993 % @96 kHz; resampler-added first-chunk p99 ≤0.203 ms; profile 75.33 % `eval` + 19.56 % `sample` | `2026-12-21-perf-newfon-resampler.md:64-70,225-234` |
| ALSA stub write / JACK writer hot path | 9.58 µs/op, 0 allocs / 3.58 µs/op, 0 allocs per 10 ms chunk | `2026-12-19-perfengineer-baseline.md:273`, `micro.txt` |
| SSIP parse | text 32–40 ns/op, 0 allocs; binary framed 55–60 ns/op, 1 alloc | `micro.txt:32-41` |
| Engine lookups | indexed 10–24 ns/op, 0 allocs (vs ~16–18 µs linear) | `micro.txt:48-72` |

**Own code vs native:**

- **Piper (worst case):** >95 % of first-chunk time is inside the engine
  plugin/native stack (ORT inference + ~2.5 ms eSpeak phonemizer); the daemon +
  RPC + socket path adds ~0–1 ms, and sink writes are microseconds per chunk.
- **espeak-ng:** owner i7-1355U synthesis ~1.6 ms (`docs/ENGINES.md`), so the
  daemon host path (~0.2–0.7 ms stub, including gRPC) and SSIP parsing are a
  minor fraction of even this fastest engine; cold device open dominates tail.
- **Our DSP:** `F32LEToS16LE` (`internal/sink/pcmconv.go:84-109`) measured with
  an equivalent scratch Go replica: 3.9 ns/sample, i.e. **62 µs CPU per 1 s of
  16 kHz mono audio = 0.0062 % of one core**. S16LE normalization is zero-copy
  (`pcmconv.go:57-78`). Normalization/clamping is inside that loop or the sink
  scaling loop (~microseconds per chunk, covered by the 9.58 µs ALSA / 3.58 µs
  JACK write benchmarks).
- No real-daemon `perf record` exists in-tree (ROADMAP item 1 is still open),
  but the stub CPU profile, live latency split, piper phase0 trace and
  microbenchmarks independently agree: **no own-code CPU hotspot**.

### Sink I/O is the real first-chunk tail

The only latency item near the design limit in live data was cold ALSA/PipeWire
open (29–35 ms of a 38.8–40.5 ms cold first chunk). v2.8.4 now wires startup
sink prewarm (`cmd/voicegod/main.go:290-323,847`, `SinkPrewarm` default on), so
this belongs to sink/device work, not CPU features. A fresh live measurement
after prewarm was out of scope here.

## 3. libsamplerate vs soxr

- SRC is only in the real sink backends: JACK (`plugins/output/jack2/backend_jack.go:788-904`)
  and ALSA (`plugins/output/alsa/src_real.go:6`) both use libsamplerate
  `SRC_SINC_FASTEST`; identity fast path skips SRC when input rate equals
  device rate. Under piper 16 kHz → 48 kHz device, SRC runs in the sink writer.
- Measured directly against system libsamplerate 0.2.2 (scratch C harness,
  10 s audio in 10 ms chunks, `src_short_to_float_array` + `src_process`):
  **16000→48000: 0.30–0.33 % of one core real time**; 22050→48000 and
  24000→48000: 0.29–0.34 %. That is ~30–34 ms CPU per 10 s of audio.
- `soxr` is not installed on this host (`pkg-config --exists soxr` fails), so
  evaluating it would add a new build/runtime dependency across ALSA, JACK and
  PipeWire packaging (libsamplerate is already a required distro dependency).
  Even if soxr were free and infinitely fast, the maximum saving is **≤0.33 %
  of one core**, and first-chunk impact is ≤~0.3 ms per 100 ms of audio
  (sub-0.1 ms for short utterances). Quality is not reported as a problem in
  any report. **Not worth it**; if ever revisited, gate it behind a measured
  SRC CPU share >5 % of a core or audible quality issue.

## 4. ONNX Runtime / sherpa-onnx ISA flags

- Piper native bundles ship **pinned prebuilt** k2-fsa/sherpa-onnx-go-linux
  v1.13.2 libraries (ORT 1.24.4): legacy piper copies
  `libonnxruntime.so`/`libsherpa-onnx-*.so` from the module cache
  (`cmd/voicego-engine-piper/build_bundle.py`), sha256-pinned per arch
  (`scripts/build_piper_streaming_native.sh:17-27,187-227`); streaming piper
  links the same ORT 1.24.4 pin (x86_64 sha256 `88468d42…`, arm64 `7b31d696…`).
  Engine plugins are built with `CGO_ENABLED=1`, `-tags piper_real` /
  `piper_streaming_real`, default Go flags; no `-march`/`-mtune`/native codegen
  flags in these builders (good for distribution).
- `strings` on the bundled x86_64 `libonnxruntime.so` shows MLAS kernels for
  both `avx2`/`avx2m` and `avx512m`, i.e. **runtime CPUID dispatch** is already
  present in the prebuilt binary. Host flags: `avx2 fma sse4_1 sse4_2` — **no
  AVX-512** on this Core Ultra 9 285H (Arrow Lake); the owner's i7-1355U
  (Raptor Lake) is also AVX2-only. Rebuilding ORT locally for AVX-512 would not
  help either machine and would add SIGILL risk on older CPUs; AVX2 and baseline
  x86-64 paths are already covered.
- ORT session setup already sets `SetIntraOpNumThreads`, `SetInterOpNumThreads(1)`,
  graph optimization `ORT_ENABLE_ALL` (`cmd/voicego-engine-piper-streaming/ort.go:184-200`;
  legacy via sherpa `OfflineTtsModelConfig`); thread count was already tuned
  (piper default 8, 4→8 improved owner first-chunk ~74→56 ms,
  `cmd/voicego-engine-piper/config.go:131-139`). Streaming default 4 warns on
  larger hosts (`cmd/voicego-engine-piper-streaming/engine.go:179`). Remaining
  ORT levers are execution/provider/thread-spinning or quantized/streamed
  models — not ISA flags, and with much smaller upside than the already-planned
  piper streaming work (ROADMAP Path A).
- ARM64: ORT arm64 prebuilt is used unchanged; NEON is baseline on arm64. No
  arm64 hardware here to measure; nothing indicates a missed flag.

## 5. SIMD kernels

No candidate clears the "our own code in the top of a profile" bar:

- **F32LE→S16LE** (`internal/sink/pcmconv.go:84`): 3.9 ns/sample scalar,
  0.0062 % core at real time. SIMD might cut it 4–8×, saving microseconds per
  utterance and complicating NaN/Inf/rounding/clamping semantics
  (`floatToS16`, round-half-away-from-zero) and runtime dispatch/fallback
  testing. Negative ROI.
- **Normalization/clamping/headroom scaling:** S16LE path is zero-copy; sink
  per-chunk loops are covered by 3.58–9.58 µs per 10 ms chunk (≤0.1 % core).
- **Resampling:** sink SRC is external libsamplerate (0.33 % core); newfon's
  pure-Go sinc resampler is the only hot own loop (95 % in `eval`/`sample`)
  but costs 0.5 % core at 48 kHz and ≤0.2 ms first-chunk delta; it lives in a
  separate engine binary and was already accepted as no-optimization-needed.
- **SSIP parsing / dispatch:** tens of nanoseconds to ~15 µs, not
  bandwidth-bound; ROADMAP already says avoid SIMD here, confirmed by
  benchmarks. Dispatch's cost is allocations/GC/channel handoffs (19 allocs/op),
  which SIMD cannot address.

**Verdict:** premature; do not add runtime-dispatched SSE2/AVX2/NEON kernels.
Revisit only if a real `perf record` on a multi-triple sink workload puts one
of our loops above ~5–10 % of a core or on the critical latency path.

## Toolchain note (environment)

Ambient `.envrc`/environment sets `GOROOT=/www/voicego/.toolchain/go`, but that
directory is absent in this workspace (`/usr/bin/go` is 1.24.4 and fails with
"cannot find GOROOT directory" under the inherited `GOROOT`; `go.mod` requires
go 1.26.0 / toolchain 1.26.12). All measurements above used the cached toolchain
module with explicit `GOROOT=/www/voicego/.toolchain/gopath/pkg/mod/golang.org/
toolchain@v0.0.1-go1.26.12.linux-amd64` and the project `GOPATH`/`GOCACHE`.
CI/release workflows set up Go independently and are unaffected; local
`make pgo-profile`/release builds need either `.toolchain/go` restored or this
GOROOT override.

## Recommendation

1. **Close/defer the CPU features / SIMD backlog item** (keep it as a "revisit
   only with a real perf profile showing an own-code hotspot" note). No code
   work now: PGO expected gain is within noise and cannot touch synthesis;
   soxr saves ≤0.33 % core; ORT ISA dispatch is already present; no SIMD
   candidate.
2. If the owner wants one low-risk exploratory step, spend ~0.5–1 day capturing
   a single real-stack profile (production pprof or real test daemon) and test
   PGO offline; ship only if A/B on an idle host shows a repeatable gain above
   bench noise and the team accepts reproducibility/staleness handling.
3. Faster real-world wins remain elsewhere: sink prewarm validation for the
   cold-open tail, piper streaming (Path A) / model choice, and the existing
   allocation/observability follow-ups — not ISA acceleration.

## Commands used (reproducible)

```sh
# Toolchain for this workspace
TC=/www/voicego/.toolchain/gopath/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.12.linux-amd64
export GOROOT=$TC GOPATH=/www/voicego/.toolchain/gopath \
       GOCACHE=/www/voicego/.toolchain/gocache GOTOOLCHAIN=local PATH=$TC/bin:$PATH

# PGO generation (succeeded, RC=0, 17,356-byte profile)
mkdir -p build/pgo
timeout 240s scripts/gen_pgo.sh build/pgo/research.pgo
go tool pprof -top -nodecount=20 build/pgo/research.pgo

# PGO A/B on stub E2E (noisy shared host; not a gate)
VOICEGO_TEST_TMP_ROOT=/tmp/user/1000/voicego-test/pgo-ab \
  go test -run '^$' -bench '^BenchmarkE2EFirstChunkLatency$' -benchtime=1s -count=5 ./cmd/voicegod
VOICEGO_TEST_TMP_ROOT=/tmp/user/1000/voicego-test/pgo-ab \
  go test -pgo=build/pgo/research.pgo -run '^$' \
  -bench '^BenchmarkE2EFirstChunkLatency$' -benchtime=1s -count=5 ./cmd/voicegod

# Scratch micro-measurements (not repo code): F32LEToS16LE replica and
# libsamplerate SRC_SINC_FASTEST 16/22.05/24 kHz -> 48 kHz, 10 s audio in
# 10 ms chunks: /tmp/user/1000/voicego-test/pcmbench, .../srcbench
```

Raw scratch artifacts: `/tmp/user/1000/voicego-test/pcmbench/main.go`,
`/tmp/user/1000/voicego-test/srcbench/srcbench.c`; PGO output
`/www/voicego/build/pgo/research.pgo` and `/www/voicego/build/pgo-research.log`.
