# GOMEMLIMIT evaluation for voicegod and engine plugins

Date: 2026-12-25
Role: perf-engineer
Scope: isolated test daemons only; no live service, systemd unit or audio
stack was modified or restarted. Repository change: this report only.

## TL;DR

**Recommended: `GOMEMLIMIT=36MiB` (inherited by engine plugins).** On a
live-like isolated workload it saves **about 4-7 MiB steady RSS and 7-9 MiB
at idle/cooldown** from the daemon (anon 5-6 MiB / 8-9 MiB), with **no
measurable latency regression** and **no GC thrash**. It has **no effect on
the tested plugins** at this value (espeak-ng, piper, piper-streaming, newfon,
and small-heap stub plugins all keep their GOGC-driven GC goals). The gain is
real but modest (~5% of the live cgroup's 104 MiB), and it does **not** bound
native/off-heap memory (piper/ORT HWM 145-272 MiB, swap up to 258 MiB) or
file-backed code.

Values 48-64 MiB are no-ops (above the GOGC=100 target); 32 MiB saves
~2-3 MiB more but raises GC cycles ~2.2x over 36 MiB and sits near the knee;
24/16 MiB cause continuous-GC thrash (up to 3,719 GCs and 401% CPU, and at
16 MiB espeak-ng plugin thrash too). If a larger saving is wanted and a
global GOGC change is acceptable, `GOGC=50` + `GOMEMLIMIT=48MiB` is the
optional aggressive profile: ~6-7 MiB daemon plus ~3-9 MiB observed on the
espeak-ng plugin, at ~2.4x daemon GC cycles and ~7% more espeak-ng CPU.

## 1. What GOMEMLIMIT bounds, and what it does not

Tested runtime: local Go **1.26.12** (`go version go1.26.12 linux/amd64`).

Go 1.26.12 GC pacing (`runtime/mgcpacer.go:1001-1157`):

- GOGC target: `gcPercentHeapGoal = heapMarked + (heapMarked + stackScan +
  globalsScan) * GOGC/100`, clamped to `heapMinimum`
  (`mgcpacer.go:1293-1305`). With GOGC=100 this is about 2x the live heap.
- The actual goal is `min(gcPercentHeapGoal, memoryLimitHeapGoal)`
  (`mgcpacer.go:1001-1009`).
- `memoryLimitHeapGoal` (`mgcpacer.go:1122-1156`), where
  `mappedReady = totalMapped - released` (`mgcpacer.go:1054`):
  - `nonHeapMemory = mappedReady - heapFree - heapAlloc`
  - `overage = max(mappedReady - memoryLimit, 0)`
  - if `nonHeapMemory + overage >= memoryLimit`, goal = `heapMarked`
    (continuous GC)
  - else `goal = memoryLimit - (nonHeapMemory + overage)`
  - headroom = `max(goal * 3%, 1 MiB)` (Go 1.26 uses 3%, not the older 5%)
  - `goal = max(goal - headroom, heapMarked)`.
- `MemStats.Sys == totalMapped` (`runtime/mstats.go:438-510`), so in
  `MemStats` terms:
  `nonHeapMemory = (Sys - HeapReleased) - (HeapIdle - HeapReleased) -
  HeapAlloc = (Sys - HeapIdle) - HeapAlloc` (measured from consistent
  ReadMemStats snapshots).
- Scavenging returns unused pages asynchronously; on Linux Go 1.26 defaults
  to `MADV_FREE` (`runtime/mem_linux.go:38`), falling back to
  `MADV_DONTNEED` if unavailable. RSS savings therefore depend on scavenging
  and kernel reclaim; they are not instantaneous at the moment of GC.

What this means in practice:

1. **GOMEMLIMIT is a soft limit on Go-mapped memory, not RSS and not total
   process memory.** It bounds `mappedReady` (heap objects + unscavenged
   free heap + stacks + Go runtime metadata).
2. **It does not bound native/off-heap memory:** C/C++ allocations in
   espeak-ng, ONNX Runtime in piper/piper-streaming, ALSA/JACK/PipeWire
   buffers, libsamplerate, or kernel/slab accounting. Those are outside the
   Go heap and were unchanged by every setting tested.
3. **It does not bound file-backed RSS:** the daemon binary and shared
   libraries are mapped file pages (test daemon `RssFile` 16-17.5 MiB; live
   daemon 15.1 MiB). These cannot shrink with GC tuning.
4. **Inherited per process, not shared:** `sanitizedEnv`
   (`internal/plugin/env.go:18-85`) strips only systemd/go-plugin control
   variables (`LISTEN_*`, `NOTIFY_SOCKET`, `WATCHDOG_*`, `PLUGIN_*`,
   `VOICEGO_DAEMONIZED`, `VOICEGO_ENGINE_*`, plugin log controls). It keeps
   `GOMEMLIMIT` and `GOGC`, so every engine child inherits the same value.
   Each child gets its *own* soft limit; there is no shared cgroup-style
   budget. Verified in every constrained run by reading `/proc/<pid>/environ`
   of all four plugin children (e.g. `GOMEMLIMIT=36MiB` on espeak-ng, piper,
   piper-streaming, newfon).
5. **Failure mode if the limit is below live mapped memory is continuous GC,
   not an OOM from the Go runtime.** When `nonHeapMemory + overage >= M`,
   `memoryLimitHeapGoal` returns `heapMarked`; the runtime collects
   continuously and burns CPU (observed below). Go will not OOM-kill the
   process for exceeding a soft limit. A cgroup/OS OOM kill, or swap thrash,
   is a separate mechanism and is still possible from native memory or from
   a live heap that grows beyond M.

## 2. Live baseline (read-only snapshot) and conditions

Read-only observations of the running user service on 2026-12-25 between
18:56 and 19:35 MSK. No live process or unit was stopped, signalled or
reconfigured.

| Property | Live value |
|---|---|
| Binary | `voicegod` v2.8.5, Go 1.26.12, commit `2a638ec3d159`, tags `alsa_real,jack_real,pipewire_real`, stripped 17.3 MB |
| Unit | `~/.config/systemd/user/voicegod.service`; drop-in `10-flat-socket.conf`; `Environment=` empty; `Restart=on-failure` |
| Config | `log_level=debug`, `metrics_addr=127.0.0.1:6060`, `metrics_interval=30s`, `metrics_cache_ms=1000`, `max_connections_per_client=10`, `queue_size=64` |
| Daemon RSS / PSS | 45.3-53.7 MiB / 40.2-48.5 MiB across snapshots |
| Daemon anon / RssFile | 31.2-38.4 MiB / 15.1 MiB |
| Daemon HWM / SwapPss | 60.6 MiB / 2.6 MiB |
| `heap_alloc` | 16.6-26.3 MB (fluctuates between GCs) |
| GC cycles | 242 -> 270 over ~35 min (~0.8/min) |
| Goroutines / active sessions | 105-107 / 1 (`sessions_connected_total` 66) |
| SPEAK traffic | accepted 17,260 -> 20,011; completed 9,995; cancelled 10,263; failures 0 in all classes |
| cgroup `memory.current` | 108,699,648 B (103.7 MiB); anon 83.9 MiB, file 12.3 MiB, kernel 6.1 MiB |
| cgroup `memory.peak` / `memory.events` | 421,208,064 B (401.7 MiB) / oom 0, oom_kill 0 |
| espeak-ng plugin | RSS 38,012 KiB, PSS 34,846, anon 29,352, HWM 45,772, SwapPss 1,892 |
| piper plugin | RSS 16,936 KiB, PSS 14,586, anon 9,516, HWM 144,880, SwapPss 104,804 |
| piper-streaming plugin | RSS 14,360 KiB, PSS 12,007, anon 6,860, HWM 272,152, SwapPss 257,688 |
| newfon plugin | RSS 14,388 KiB, PSS 12,485, anon 8,752, HWM 23,268, SwapPss 736 |

The live piper/piper-streaming RSS values are low because much of their
native memory is swapped out (HWM and SwapPss show 145 MiB and 272 MiB peak).
GOMEMLIMIT has no influence on that memory.

**Test vs live conditions/caveats.** The isolated test binary was built from
current HEAD `d19318c` with default stub tags and the `null` sink (unstripped
24.7 MB, sha256 `823fbecb7415...`), while live is the v2.8.5 release with
real ALSA/JACK/PipeWire tags. Go version is the same (1.26.12). The test
daemon's baseline is close to live (growth proxy 50.2-51.2 MiB RSS, anon
33.7-33.9 MiB, heap_alloc max 25.0 MB vs live RSS 45.3-53.7 MiB, anon
31.2-38.4 MiB, heap_alloc 16.6-26.3 MB; RssFile 16-17.5 vs 15.1 MiB), but
real sink native allocations and debug logging were not reproduced in the
null-sink test. Live exact `NextGC` is not exposed by metrics; it is inferred
from `heap_alloc` and the test GOGC model.

## 3. Isolated harness and workload

Harness: `/www/voicego/tmp/gomemlimit-eval/run_eval.py` (untracked tmp). Raw
runs: `/www/voicego/tmp/gomemlimit-eval/runs/<timestamp>-<label>/` containing
`summary.json`, `samples.json`, `latencies.json`, `heap-*.pprof`,
`heap-*.debug.txt`, `voicegod.log`.

Safety and isolation:

- Started via `scripts/start_test_daemon.sh --procname vgod-gem` under
  `/www/voicego/tmp/gomemlimit-eval/`, with private `HOME`, `XDG_*` and
  short `XDG_RUNTIME_DIR=/www/voicego/tmp/gemrt-<pid>`; `null` sink; own
  socket/pid files; production paths refused by the harness guard.
- Full configuration: installed espeak-ng, piper, piper-streaming and newfon
  plugins/models copied to the tmp tree, four engine configs; `espeak-ng` is
  the steady engine. Stub configurations: one stub or four stubs
  (`stub0..stub3`) for small-Go-heap plugin tests.
- All test daemons were stopped by process group; no leftover
  `gomemlimit-eval`/`vgod-gem` processes or runtime dirs remain. Windows
  are local host conditions: `scaling_governor=powersave`, CPU frequency
  varied ~1.5-5.4 GHz, host load 1-8; these cause p99 variance and are
  recorded per sample.

Workload phases per run: startup wait for all engines ready; 2.5 s idle;
quiet single-client short utterances (60-80 requests, for clean latency);
steady concurrent clients (standard: 8 clients x 40 reqs, think 0.2 s,
2 idle sessions, 48 churn; growth/live-like: 16 clients x 25 reqs, think
0.15 s, 32 idle sessions, 96 churn), one SPEAK per plugin engine; cancel
bursts (`CANCEL self` after 225, all terminated 703); session churn; SIGHUP
reload; cooldown (6 s). Sampling: `/proc/<pid>` RSS/PSS/anon/RssFile/HWM/
threads/utime+stime, CPU frequency and load; `/debug/pprof/heap?debug=1`
MemStats; `/metrics` including `voicegod_audio_bytes_written_total`;
daemon and plugin `gctrace`. Repeats: standard r1/r2 for base, 32 MiB,
GOGC50/75+48; growth r1/r2 for base, 36, 32, GOGC50+48; single runs for the
remaining points. Audio bytes were identical across configurations (growth
~52.46 MB, standard ~44.34 MB, variation <0.02%), proving no truncation.

Latency definitions: `synth_start` is SPEAK write to first `701 BEGIN`
(first PCM chunk), `e2e` is to `702 END`; cancel is `CANCEL` to `703`.
`quiet` is the single-client unloaded check; `steady` includes queue/engine
gate waits under concurrency.

Reproduction (example, growth 36 MiB; add `--env GOMEMLIMIT=32MiB` etc.):

```sh
cd /www/voicego && . ./.envrc
cd tmp/gomemlimit-eval && umask 0022
python3 run_eval.py --label growth-base --engine-kind full \
  --clients 16 --reqs 25 --think 0.15 --idle-conns 32 --churn 96 \
  --plugin-speaks 1 --quiet-reqs 60
python3 run_eval.py --label growth-lim36 --engine-kind full \
  --env GOMEMLIMIT=36MiB --clients 16 --reqs 25 --think 0.15 \
  --idle-conns 32 --churn 96 --plugin-speaks 1 --quiet-reqs 60
```

Standard profile uses `--clients 8 --reqs 40 --think 0.2 --idle-conns 2
--churn 48 --quiet-reqs 80`; `stub4` uses `--engine-kind stub4`.

## 4. Heap model, fixed costs and the value 36 MiB

Heap profiling (`go tool pprof -top -sample_index=inuse_space`):

- Growth proxy steady-mid sampled in-use ~19.3 MB: `buildCatalogIndexes`
  3.67 MB, `runtime.mallocgc` 3.60 MB, `bufio.NewReaderSize` 2.72 MB
  (48 sessions x 64 KiB; per-session cap in
  `internal/server/session.go:27,274`), `buildDefaultVoiceByLang` 2.66 MB,
  `reflect.unsafe_New` 2.56 MB, gRPC/protobuf ~2-3 MB, go-plugin client
  ~0.5 MB. Idle sampled in-use ~6.15 MB.
- Standard steady-mid ~17.7 MB: `buildCatalogIndexes` 5.75 MB,
  `runtime.mallocgc` 3.08 MB, `buildDefaultVoiceByLang` 1.60 MB,
  `reflect.unsafe_New` 1.54 MB, bufio readers/writers ~1.6 MB,
  `server.newSession` cum 2.12 MB, protobuf/grpc ~2-3 MB.
- Baseline GOGC=100 growth: steady HeapAlloc mean 19.2-20.5 MB, max
  24.9-25.0 MB; NextGC 26.7-28.2 MB; HeapSys 37.4-43.4 MiB; final Sys
  39.2-43.4 MiB. From the GOGC formula and the clamped 24 MiB run,
  **live heap at mark L ~ 13.5-14.4 MiB**.
- Measured Go-mapped non-heap **N ~ 12.5-14 MiB** (`(Sys - HeapIdle) -
  HeapAlloc` from consistent MemStats; includes stacks ~1.7-3 MiB, GCSys
  ~3.9 MiB, OtherSys ~3.2-3.8 MiB, BuckHashSys 1.47 MiB, MSpan/MCache
  ~0.5 MiB). This is a floor GOMEMLIMIT cannot remove.
- Fixed file-backed daemon RSS **F_file ~ 16-17.5 MiB** (live 15.1 MiB).
- Plugin Go heaps are separate processes: espeak-ng baseline GC 43,
  RSS ~42.8 MiB (GOGC goal 4-13 MiB); piper/streaming GC 1, RSS 137-140 MiB
  (native ORT dominates); newfon RSS ~16.7 MiB. Their native memory is
  outside the Go limit.

**Formula validation (growth proxy, MiB).** With M in MiB, GOGC target
`G ~ 27-28`, `N ~ 13.5`, headroom `h = max(3% * (M-N), 1)`:

| M | Model goal (no overage) | Observed steady NextGC | Observed GC cycles | Steady RSS mean | Cooldown RSS | Daemon CPU | Result |
|---:|---:|---:|---:|---:|---:|---:|---|
| off | 27-28 (GOGC) | 26.7-28.2 | 19-20 | 50.2 / 51.2 | 50.6 / 53.4 | 18.5-21.2% | baseline |
| 64 | ~49 > G (no-op) | ~GOGC (standard 21.1-21.2 vs 21.1) | 20 (standard) | no systematic change | no systematic change | 13.5% std | no-op |
| 48 | ~33.5 > G (no-op) | 27.5-28.3 | 21 | 52.6 (noise) | 48.1 | 17.9% | no-op |
| 40 | ~25.5 | 25.8-26.4 | 23 | 47.6 | 46.5 | 18.8% | marginal (-2.6 MB) |
| 36 | ~21.5 | 21.9-23.7 | 30-32 | 43.5 / 46.2 | 43.2 / 43.9 | 20.0-23.3% | **safe knee, target** |
| 32 | ~17.5 | 17.2-18.4 | 69-70 | 42.4 / 42.9 | 40.5 / 41.8 | 22.1-23.0% | near knee |
| 24 | ~9.5 < L -> clamp | 13.5-14.4 | 3,719-3,736 | 37.1 | 36.5 | 400.9% | continuous GC |
| 16 | < L -> clamp | 10.4-11.0 (std) | 3,842-3,863 | 30.7 (std) | 31.6 | 219.7% (std) | continuous GC |

So the safe-margin condition is:

```
goal(M) = M - N - max(1MiB, 0.03*(M-N))    (minus any mappedReady overage)
require goal(M) >= L + S, with safety slack S ~ 4-8 MiB
M >= N + L + S + 1MiB  (when M-N < 34.3 MiB)
```

With `N ~ 13.5`, `L ~ 14`, `S ~ 7` this gives **M = 36 MiB** (model goal
~21.5-22.5 MiB, ~8-9 MiB above L; observed NextGC 21.9-23.7 including
overage/pacing). At 48 MiB the limit goal is above the GOGC target,
so nothing happens; at 32 MiB the goal (~17-18 MiB) is only ~3-4 MiB above L
and GCs rise to 3.6x; at 24 MiB the goal (~9.5 MiB) is below L, hits
`heapMarked`, and the runtime collects continuously. This is why a value
near 36 MiB, not "as low as possible", is the defensible choice.

## 5. Experiment results

### 5.1 Standard profile (8 clients, 10 sessions, 48 churn)

| Config | Runs | Steady RSS mean (MiB) | Steady anon (MiB) | Cooldown RSS last | NextGC steady | GC cycles | Daemon CPU | Quiet first-chunk p99 (ms) | Steady synth p99 (ms) | Cancel p99 (ms) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| base | r1/r2 | 45.5 / 44.1 | 28.0 / 26.6 | 46.8 / 46.0 | 21.5 / 21.1 | 21 / 23 | 12.4 / 12.7% | 3.4 / 3.1 | 87.7 / 77.8 | 5.0 / 4.7 |
| 48 MiB | r1 | 44.1 | 27.1 | 46.3 | 21.6 | 22 | 13.2% | 3.4 | 83.1 | 3.8 |
| 36 MiB | r1 | 46.1 | 28.7 | 46.6 | 21.3 | 21 | 13.1% | 4.0 | 107.0 | 5.0 |
| 32 MiB | r1/r2 | 40.5 / 41.8 | 24.3 / 24.3 | 39.7 / 36.3 | 18.5 / 18.9 | 29 / 31 | 14.3 / 13.1% | 8.6* / 3.5 | 81.6 / 86.0 | 2.6 / 7.5 |
| 16 MiB | r1 | 30.7 | 16.0 | 31.6 | 10.4 | 3,842 | 219.7% | 6.4 | 51.0** | 17.3 |
| GOGC=50 + 48 MiB | r1/r2 | 39.6 / 39.7 | 22.1 / 22.5 | 39.4 / 36.6 | 15.8 / 16.2 | 54 / 51 | 15.6 / 14.3% | 3.4 / 3.4 | 131.9 / 87.7 | 4.6 / 1.7 |
| GOGC=75 + 48 MiB | r1/r2 | 42.1 / 41.4 | 24.5 / 25.2 | 41.2 / 41.3 | 18.4 / 18.6 | 32 / 30 | 13.1 / 14.2% | 3.2 / 3.3 | 84.2 / 196.9 | 3.9 / 7.3 |

`*` one noisy run under load (repeat 3.5 ms); `**` apparent steady
improvement is a CPU-frequency/burst-smoothing artifact of GC thrash, not a
real gain (quiet p99 degraded from 3.1-3.4 to 6.4 ms; cancel p99 17.3 vs
4.7-5.0 ms). Standard profile is smaller than live; 36 MiB is a no-op here
(NextGC ~21.3 same as baseline), confirming that light load may see little
change. Full 64 MiB corroboration: NextGC 21.2 vs baseline 21.1, GC 20 vs
21, RSS difference within noise.

### 5.2 Live-like growth profile (16 clients, 48 sessions, 96 churn)

| Config | Runs | Steady RSS mean (MiB) | Steady anon (MiB) | Cooldown RSS last | NextGC steady | GC cycles | Daemon CPU | Quiet first-chunk p99 (ms) | Steady synth p99 (ms) | Cancel p99 (ms) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| base | r1/r2 | 50.2 / 51.2 | 33.9 / 33.7 | 50.6 / 53.4 | 27.4-28.2 | 19 / 20 | 18.5 / 21.2% | 5.0 / 4.4 | 438 / 423 | 3.0 / 3.3 |
| 48 MiB | r1 | 52.6 | 35.2 | 48.1 | 27.5-28.3 | 21 | 17.9% | 4.7 | 429 | 1.5 |
| 40 MiB | r1 | 47.6 | 32.0 | 46.5 | 25.8-26.4 | 23 | 18.8% | 5.5 | 427 | 2.1 |
| 36 MiB | r1/r2 | 43.5 / 46.2 | 28.3 / 28.8 | 43.2 / 43.9 | 21.9-23.7 | 30 / 32 | 20.0 / 23.3% | 6.7 / 9.8 | 407 / 419 | 6.3 / 3.0 |
| 32 MiB | r1/r2 | 42.4 / 42.9 | 25.6 / 25.4 | 40.5 / 41.8 | 17.2-18.4 | 69 / 70 | 23.0 / 22.1% | 4.8 / 5.6 | 427 / 428 | 3.3 / 4.1 |
| 24 MiB | r1 | 37.1 | 19.6 | 36.5 | 13.5-14.4 | 3,719 | 400.9% | 5.0 | 331** | 7.5 |
| GOGC=50 + 48 MiB | r1/r2 | 42.8 / 44.9 | 28.8 / 30.7 | 44.3 / 41.8 | 20.5-21.0 | 46 / 46 | 21.5 / 21.5% | 8.1 / 4.8 | 419 / 424 | 5.0 / 3.4 |
| GOGC=75 + 48 MiB | r1 | 49.0 | 34.5 | 49.5 | 23.9-24.9 | 28 | 19.9% | 5.1 | 428 | 2.8 |

`**` steady p99 lower from CPU-frequency boost during thrash; quiet/cancel
and GC count show the real cost.

Observed saving relative to baseline (growth, MiB):

- 36 MiB: steady mean RSS **-4.0 to -6.7** (anon **-5.1 to -5.6**);
  cooldown RSS **-7.4 to -9.5** (anon **-8.4 to -9.4**). GC +50-60%,
  daemon CPU +1.5-2 points.
- 32 MiB: steady mean RSS **-7.8 to -8.3**; cooldown **-10.9 to -11.6**
  (anon **-8.2 to -8.5** steady). GC **3.6x**, daemon CPU +~2-4 points,
  only ~3-4 MiB goal margin over L.
- 40 MiB: only **-2.6** steady (marginal).
- 48 MiB: no-op.
- 24 MiB: RSS -13 MB but 401% CPU, 3,719 GCs, cancel p99 regression; not a
  usable configuration.
- GOGC=50 + 48 MiB: steady RSS **-5.3 to -7.4**, cooldown **-6.3 to -11.6**;
  GC 2.4x; CPU +~2.5 points. GOGC=75 + 48: only ~1-2 MiB; not worth it.

**Latency conclusion.** Quiet first-chunk p99 stayed far below the 30 ms
design target at every safe setting (baseline 3.1-5.0 ms, 36 MiB 6.7-9.8 ms,
32 MiB 3.5-5.6 ms, GOGC50+48 4.8-8.1 ms); variability is dominated by
powersave frequency/load and small request counts. Steady concurrent synth
p99 (~407-438 ms) is governed by the engine gate/queue and was unchanged at
36/32/40/48 MiB and GOGC50/75 (differences within repeat noise). No
configuration produced failed requests or audio truncation; all cancel
bursts ended in 703.

### 5.3 Plugin behavior (inherited environment)

Growth proxy, mean steady plugin RSS in MiB, GC count, GOGC goal MiB:

| Config | espeak-ng | piper | piper-streaming | newfon |
|---|---|---|---|---|
| base | RSS 42.8, GC 43, goal 4..13 | 137.1, GC 1, goal 4..4 | 140.4, GC 1, goal 4..4 | 16.7, no gctrace |
| 36 MiB | 42.5-42.6, GC 42-43, goal 4..14 | 133.6-136.1, GC 1, goal 4..4 | 136.8-137.7, GC 1, goal 4..4 | 16.7-16.8 |
| 32 MiB | 42.7-43.0, GC 42, goal 4..13 | 135.1-135.4, GC 1, goal 4..4 | 137.0-138.5, GC 1, goal 4..4 | 16.5-16.8 |
| 24 MiB | 42.5, GC 46, goal 4..12 | 135.6, GC 1, goal 4..4 | 137.8, GC 1, goal 4..4 | 16.7 |
| 16 MiB (std) | **36.7, GC 4,052, goal 4..7; CPU 175.7% vs 44.1%** | 137.1, GC 1, goal 4..4 | 139.8, GC 1, goal 4..4 | 17.1 |
| GOGC=50 + 48 MiB | **33.5-39.5, GC 106-110, goal 2..10** | 113.1-136.9, GC 3-4, goal 2..2 | 115.8-139.2, GC 4, goal 2..2 | 9.7-18.3, GC 2, goal 2..2 |
| GOGC=75 + 48 MiB | 41.4, GC 61, goal 3..11 | 137.7, GC 1, goal 3..3 | 137.4, GC 2, goal 3..3 | 18.0, GC 1, goal 3..3 |

- At **36 MiB every plugin is unaffected**: its GOGC-based goal remains
  lower than the memory-limit goal. At 32 MiB espeak-ng is still unaffected
  (goal 4..13); at 24 MiB it binds slightly (46 vs 43 GCs); at **16 MiB
  espeak-ng enters continuous GC** (4,052 GCs, 3.6x CPU) because its own
  mapped memory exceeds 16 MiB, even though its Go heap is modest. This is
  exactly the "small-heap plugin" boundary: a plugin is safe while its own
  `mappedReady` stays below M.
- Stub4 (four tiny plugins, each Go heap ~3 MiB, RSS ~19.3-19.8 MiB,
  anon 5.5-6.1 MiB): base vs 32 vs 16 MiB gave plugin GC 1-2, goal 4 MiB
  unchanged in all cases. The stub daemon (tiny live heap ~3.4 MiB) did
  react at 16 MiB (NextGC 3.07 vs 6.2, GC 155 vs 24, CPU 15.1% vs 6.2%,
  anon -2.2 MiB), showing the limit acts on mapped memory, not just live
  heap. No OOM or crash occurred in any thrash run.
- Native memory: piper/piper-streaming stayed ~135-140 MiB steady (native
  ORT) and ~168 MiB after one plugin speak in all configurations; newfon
  Go changes are small/noisy (GOGC50 R1 9.7 vs R2 18.3); piper/streaming
  GOGC RSS variations are native allocation/reclaim noise, not bounded by
  Go GC. Live HWM/swap confirms native ORT memory is the dominant unbounded
  component.
- One env value for all plugins: at 36 MiB yes for this set (all four
  unchanged). A future plugin with a large Go runtime mapping or heap could
  be affected, and per-plugin limits cannot be set through inherited env
  without changing the host launcher. This is a limitation of the mechanism.

## 6. Sensitivity, growth levers and failure behavior

Observed/inferred growth levers for the daemon's Go memory:

- Sessions: eager read buffer 64 KiB per session
  (`internal/server/session.go:27,274`); 48 sessions accounted for ~2.7 MB
  sampled; 100 extra sessions add ~6.4 MB. Live currently has 1 active
  session and `max_connections_per_client=10`, so the live growth risk is
  lower than the 48-session proxy.
- Catalogs/voices: `buildCatalogIndexes` + `buildDefaultVoiceByLang` were
  ~5-8 MB sampled depending on engine/profile; adding engines/voices grows
  live set.
- Clients/goroutines/churn: ~105-222 goroutines; transient allocation
  raises peak HeapAlloc (growth baseline peak 25 MB) and thereby GC
  frequency, not retained live set as strongly.
- Engine reload/churn: SIGHUP reload and plugin restarts transiently
  allocate; no leak observed across phases.

Safe-margin rule: for a chosen M, require
`M - N - max(1MiB, 0.03*(M-N)) - overage >= L + S`, with N ~ 13.5 MiB,
L = live heap (grows with sessions/catalogs), S ~ 4-8 MiB. At M=36 MiB this
holds for the tested live-like load; if live L grows by more than ~6-8 MiB
(e.g. many more sessions or large catalogs), the limit will bind hard and
GC frequency/CPU will rise. Options then are to raise M or accept more GC;
GOGC=50 + 48 MiB has a higher clamp threshold (~34 MiB heap goal vs ~23 MiB
at 36 MiB), so it is more tolerant to live-set growth, at the price of
global GC pacing.

Failure mode (demonstrated at 24/16 MiB): when `nonHeapMemory + overage >=
M`, goal = `heapMarked`; GC runs continuously, CPU saturates (daemon 401%
of one core at 24 MiB; 220% plus espeak-ng 176% at 16 MiB), GC cycles reach
thousands in a ~minute run, and quiet/cancel latency degrades (standard
16 MiB quiet p99 6.4 vs 3.1-3.4 ms; cancel p99 17.3 vs 4.7-5.0 ms). There is
no Go OOM kill; the process stays alive and audio bytes are not truncated.
Under sustained CPU saturation real-time audio could still underrun/queue;
cgroup/host OOM and swap thrash from native memory remain independent risks.

## 7. Recommendation and live rollout

### Recommended setting

```ini
# ~/.config/systemd/user/voicegod.service.d/20-gomemlimit.conf
[Service]
Environment=GOMEMLIMIT=36MiB
```

- **Expected live saving:** ~4-7 MiB daemon RSS steady (a few percent of the
  104 MiB cgroup; roughly 8-13% of daemon RSS), ~7-9 MiB at idle/cooldown;
  daemon anon down ~5-6 MiB steady / ~8-9 MiB cooldown. GC rate roughly
  1.5-2x baseline; daemon CPU +1-2% of a core; no plugin RSS change expected
  at 36 MiB. File-backed ~15 MiB and piper/ORT native memory (HWM 145-272
  MiB) are not affected.
- **Verdict:** **recommended (modest, low-risk)** at 36 MiB. 48/64 MiB alone
  are **not worth it** (no-op); 32 MiB only with monitoring (3.6x GC, thin
  margin); 24/16 MiB are unsafe (thrash). If a larger saving is required,
  `GOGC=50` + `GOMEMLIMIT=48MiB` is the optional aggressive profile
  (~6-7 MiB daemon + ~3-9 MiB observed on espeak-ng plugin; ~2.4x daemon
  GC, ~7% more espeak-ng CPU; changes GC pacing for all Go plugins).

### Minimal-risk live trial and rollback

Do this only when no speech is active; restarting the unit reloads native
piper models (live cgroup peak was 421 MB) and interrupts any current client.
This agent did not perform these steps.

Before restart (read-only baseline, sample twice ~60 s apart for GC rate):

```sh
systemctl --user show voicegod.service -p MainPID -p Environment
pid=$(systemctl --user show -p MainPID --value voicegod.service)
awk '/^Rss:|^Pss:|^Anonymous:|^RssFile:/{print}' /proc/$pid/smaps_rollup
curl -s http://127.0.0.1:6060/metrics | grep -E \
 'voicegod_go_(memstats_heap_alloc_bytes|gc_cycles_total|goroutines)|voicegod_process_resident_memory_bytes|voicegod_requests_(completed|cancelled|failed)|voicegod_engine_restarts'
cat /sys/fs/cgroup/user.slice/user-$(id -u).slice/user@$(id -u).service/app.slice/voicegod.service/memory.current
cat /sys/fs/cgroup/user.slice/user-$(id -u).slice/user@$(id -u).service/app.slice/voicegod.service/memory.events
```

Install drop-in and restart:

```sh
mkdir -p ~/.config/systemd/user/voicegod.service.d
cat > ~/.config/systemd/user/voicegod.service.d/20-gomemlimit.conf <<'EOF'
[Service]
Environment=GOMEMLIMIT=36MiB
EOF
systemctl --user daemon-reload
systemctl --user restart voicegod.service
systemctl --user show voicegod.service -p Environment
pid=$(systemctl --user show -p MainPID --value voicegod.service)
tr '\0' '\n' < /proc/$pid/environ | grep -E '^(GOMEMLIMIT|GOGC)='
```

Verify children inherit it by inspecting `/proc/<child>/environ` (engine
plugin processes), and confirm `Environment=GOMEMLIMIT=36MiB` appears in
`systemctl --user show`.

Post-change checks for 10-15 min:

1. Daemon RSS/PSS and cgroup `memory.current` fall by a few MiB, while
   `RssFile` stays ~15 MiB and piper/streaming HWM/SwapPss are unchanged.
2. GC cycle rate (`voicegod_go_gc_cycles_total` delta) rises modestly
   (~1.5-2x); investigate if >5x or if CPU grows beyond ~2x baseline.
3. No new `requests_failed`, engine restarts, OOM events, or audio gaps; use
   the normal speech path for a short utterance to check first-chunk feel.
4. `memory.events` oom/oom_kill remain 0; watch swap for native models.

Rollback (restart required, same idle-window/peak-model caution):

```sh
rm ~/.config/systemd/user/voicegod.service.d/20-gomemlimit.conf
systemctl --user daemon-reload
systemctl --user restart voicegod.service
```

Alternatively keep the drop-in and set `Environment=GOMEMLIMIT=off` before
restart. A SIGHUP reload does not apply environment changes.

### Repository follow-up (not done here)

No Go code change is required. A later documentation-only change could add
commented `Environment=GOMEMLIMIT=36MiB` guidance to
`contrib/systemd/voicegod-limits.conf` / `contrib/systemd/README.md`, with
the caveat that it does not bound native ORT memory. Do not bake it into the
default unit without an owner decision and a live measurement.

## Evidence index

Harness: `/www/voicego/tmp/gomemlimit-eval/run_eval.py`; raw runs under
`/www/voicego/tmp/gomemlimit-eval/runs/`. Key runs: base standard
`20261225T161102Z-r1-base`, `20261225T161349Z-r2-base`; growth base
`20261225T161652Z-growth-base`, `20261225T162229Z-growth-base-r2`;
growth 36 `20261225T162120Z-growth-lim36`,
`20261225T162251Z-growth-lim36-r2`; growth 32
`20261225T161713Z-growth-lim32`, `20261225T161919Z-growth-lim32-r2`;
growth 24 `20261225T161735Z-growth-lim24`; growth GOGC50+48
`20261225T161756Z-growth-gogc50-lim48`,
`20261225T162011Z-growth-gogc50-lim48-r2`; growth GOGC75+48
`20261225T162032Z-growth-gogc75-lim48`; standard 16
`20261225T161303Z-r1-lim16`; stub base/32/16
`20261225T161604Z-stub-base`, `20261225T161617Z-stub-lim32`,
`20261225T161630Z-stub-lim16`; first batch full 64/48/24/16 under
`20261225T160*`.

Source references: Go runtime
`/www/voicego/.toolchain/go/src/runtime/mgcpacer.go:66-75,1001-1157,1293-1305`,
`runtime/mstats.go:438-533`, `runtime/mem_linux.go:38`;
`/www/voicego/internal/plugin/env.go:18-85`;
`/www/voicego/internal/server/session.go:27,274`.
