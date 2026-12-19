# voicego live-session observation (gorca + espeak-ng real + ALSA/PipeWire)

- **Date:** 2026-12-19, 02:18–09:20 MSK (observations up to 09:20:34 MSK)
- **Author:** perf-engineer (read-only analysis; no source, service or audio changes)
- **Daemon:** pid 240323, build `v0.0.0-20261219061918-aee0b068fdda`, version per run below
- **Config:** `/home/evgeniy.nekrasov/.local/state/voicego/gorca-test/voicego.toml`; debug log, `metrics_interval = 30s`, `pprof_addr = 127.0.0.1:6060`
- **Log:** `/home/evgeniy.nekrasov/.local/state/voicego/logs/voicegod.log` (single file, 1.83 MB at 09:20:29 MSK)
- **Metrics:** `http://127.0.0.1:6060/metrics` and `msg="metrics snapshot"` INFO lines in the log
- **Client:** gorca screen reader (`SET self CLIENT_NAME gorca:main:main`), one session, binary SSIP framing
- **Engine / sink:** espeak-ng real (14,805 voices, eager, warmed 7–23 ms), ALSA real `device=pipewire`, 22050 Hz mono, `period_frames=220` (10 ms), `buffer_frames=660` (30 ms), no plug fallback, no backend resample
- **Condition caveat:** shared host; no governor/load snapshot was taken during the live observation; real audio stack was in use by the owner as intended. Numbers below are observational, not a controlled benchmark.

## 1. Observed traffic

The log contains three daemon runs separated by clean restarts (shutdown signal observed, `supervisor shutdown complete`, `voicegod: stopped`):

| Run | Build | Window (MSK) | Sessions | SPEAK | STOP | CHAR/KEY/SOUND_ICON | Completed | Cancelled | Failed | First-chunk samples |
|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | `...fd8e98e6ebe1` | 02:18:27.384–02:35:46.432 | 1 | 435 | 274 | 0/0/0 | n/a (no reporter) | n/a | n/a | n/a |
| 2 | `...920eb3fc27e0` | 02:35:46.561–09:19:22.653 | 1 | 970 | 549 | 0/0/0 | 420 | 550 | 0 | 962 |
| 3 | `...aee0b068fdda` | 09:19:22.816–ongoing | 1 | 47 | 34 | 0/0/0 | 13 | 34 | 0 | 47 |

Combined: 1,452 SPEAK requests observed in the log, all 1,452 resolved through the catalog fallback line; total failed = 0. Additional commands in run 2: `SET` ×9, `PAUSE` ×1, `CANCEL` ×1, `RESUME` ×1; runs 1 and 3 had `SET` ×1. No `CHAR`, `KEY` or `SOUND_ICON` requests (`/metrics` confirms 0 for all three in run 3).

**Time span and rate:**
- Run 1: 17.3 min daemon lifetime, but all 435 SPEAKs occurred in 02:18–02:23 (5.1 min active window), 85 SPEAK/min active, peak 127/min (02:20); then ~12.5 min idle until shutdown.
- Run 2: 6 h 43 m lifetime; 1 SPEAK at 02:35:46, then idle until 09:00; 969 SPEAKs in 09:00–09:19 (18.6 min), ≈52 SPEAK/min over that window, peak 146/min (09:17); whole-run average 2.40 SPEAK/min. Metrics show 420 completed + 550 cancelled = 970; 962 first-chunk observations, so 8 accepted requests were cancelled before the first sink write. Cancellation rate 56.7%.
- Run 3: started 09:19:22.816; first SPEAK 09:19:22.890, last logged SPEAK 09:19:56.203 (47 SPEAKs in 33.3 s ≈ 84 SPEAK/min); traffic then paused (no new SPEAK through 09:20:34). Completed 13, cancelled 34, failed 0, active session 1; cancellation rate 72.3%.

**Operational events:**
- Log levels: 0 `WARN`, 0 `ERROR`; only `DEBUG` and `INFO` (plus two `go-plugin` DEBUG EOF lines at clean shutdown).
- Engine: `engine ready` / `engine warmed` once per run (warm 6.93 ms, 7.24 ms, 22.74 ms); no restarts (`engine_restarts_total=0`), no exclusions (`engine_exclusions_total=0`), no crashes.
- Sink: exactly one open per run (`sink_opens_ok_total=1`, `fail=0`), `alsa backend opened device=pipewire` with `used_plug_fallback=false`, `backend_resample=false`. Sink remains open for the entire run (run 2: 6 h 43 m on one open).
- Failures/rejections: all `requests_failed_total` classes 0; `queue_rejections_total=0`; `queue_depth=0` at all 810 snapshots; `sink_stuck_events_total=0`; `preemptions_queued_total=0`, `preemptions_active_total=0` (gorca uses `STOP self`, not dispatcher priority preemption).
- `voicegod: voice not in engine catalog; using per-language default` appears once per SPEAK (1,452 times; requested voice `ru`, language `ru`, fallback `Russian`). Resolution succeeds every time but the fallback is logged at DEBUG per request — config/gorca voice mapping noise rather than a failure.
- No disconnects, slow-operation messages, sink errors, xruns/underruns or fallback events in the log.

## 2. Latency metrics

### 2.1 Run 2 final snapshot (09:19:22.653 MSK; 808 snapshots at 30 s cadence)

| Histogram | Count | Min (ms) | p50 (ms) | p90 (ms) | p99 (ms) | Max (ms) |
|---|---:|---:|---:|---:|---:|---:|
| Queue dwell | 970 | 0.007792 | 1 (bucket) | 1 (bucket) | 1 (bucket) | 1.47392 |
| First chunk | 962 | 1.579514 | 5 (bucket) | 25 (bucket) | 40.491207 | 40.491207 |
| Total (enqueue→END) | 420 | 111.982867 | 500 (bucket) | 1000 (bucket) | 5000 (bucket) | 6818.720832 |

The snapshot does not include histogram sums, so means for run 2 are unavailable. `total` counts only completed requests (420 = completed); cancelled requests are excluded.

### 2.2 Run 3 live `/metrics` (09:20:34 MSK) and snapshot 09:20:22.817

| Histogram | Count | Min (ms) | Mean (ms) | p50 (ms) | p90 (ms) | p99 (ms) | Max (ms) |
|---|---:|---:|---:|---:|---:|---:|---:|
| Queue dwell | 47 | 0.014733 | 0.0303 (sum 1.423 ms) | 0.060365* | 0.060365* | 0.060365* | 0.060365 |
| First chunk | 47 | 1.863325 | 6.667 (sum 0.313389 s) | 10 (bucket) | 25 (bucket) | 38.84873 | 38.84873 |
| Total (enqueue→END) | 13 | 207.957662 | 1345 (sum 17.482 s) | 1000 (bucket) | 5000 (bucket) | 6793.28075 | 6793.28075 |

Run 3 first-chunk bucket distribution (`/metrics`, bounds in seconds): `≤0.001`: 0; `≤0.0025`: 12; `≤0.005`: 21; `≤0.01`: 40; `≤0.025`: 46; `≤0.05`: 47; all larger buckets 47. So 12/47 (25.5%) ≤2.5 ms, 21/47 (44.7%) ≤5 ms, 40/47 (85.1%) ≤10 ms, 46/47 (97.9%) ≤25 ms, 1/47 (2.1%) in (25, 50] ms at 38.84873 ms (cold first request), 0 >50 ms. Queue dwell all 47 samples ≤1 ms.

### 2.3 Reading the quantiles correctly

`internal/metrics/metrics.go` computes `HistogramSnapshot.Quantile` as the **upper bound of the first bucket whose cumulative count reaches the rank, clamped to [Min, Max]**. It is a conservative bucket upper bound, not an interpolated percentile. Examples:
- Run 3 queue dwell: all samples are in the first bucket (≤1 ms) and `Max=0.060365 ms`, so p50/p90/p99 are all reported as 0.060365 ms (`*` above) — that is max-clamping, not three identical percentiles.
- Run 3 first-chunk p50=10 ms means the true median is in (5, 10] ms; p90=25 ms means P90 is in (10, 25] ms.
- Run 2 first-chunk p99=40.491207 ms equals Max: with 962 samples and one cold request in (25, 50] ms, the rank falls in that bucket and is clamped from 50 ms to Max. With >100 steady samples and one cold outlier, p99 would fall into the ≤25 ms bucket and the cold-start tail would disappear from p99.
- The log snapshot lacks histogram `_sum` and per-bucket counts/overflow counts; only `/metrics` exposes them. Zero-sample histograms were never seen (all counts >0 in all 808 snapshots; first snapshot already had count=1), so empty histograms are not a practical concern in this session.

### 2.4 Comparison with design targets and stub baseline

| Item | Target / baseline | Live observation | Verdict |
|---|---|---|---|
| First chunk ≤50 ms after request | Design target | Run 2 max/p99 40.49 ms; run 3 max/p99 38.85 ms; 97.9% ≤25 ms | **Pass, but thin margin (~9.5 ms)**; tail is one cold sink-open request per run |
| Synth-start p99 ≤30 ms (short utterances) | Design target | Not measurable: no separate synth-start clock; `first_chunk` includes sink open, gRPC, engine first PCM and sink write | **Unverified**; steady-state first-chunk 46/47 ≤25 ms is consistent with ≤30 ms, cold request exceeds 30 ms |
| Queue dwell | No numeric target; expected small | Run 2 max 1.474 ms; run 3 max 0.060 ms; mean 0.030 ms | **Sane / very low** |
| Stub host baseline (2026-12-19 baseline report) | SPEAK→701 BEGIN mean ~219 µs, p99 0.62–0.68 ms (stub engine + null sink, **before** sink open/write) | Live real engine + ALSA write p50 bucket ≤10 ms, p99 38.8–40.5 ms | **Not directly comparable** (different stop point and real synthesis/audio); real path is ~10–60× the stub host path as expected |
| Total enqueue→END | No target; bounded by speech duration | Completed p50 bucket ≤1 s, p99 bucket ≤5 s, max 6.82 s; run 3 mean 1.35 s | **Sane** for spoken text lengths (text_len up to ~301 bytes); cancelled requests excluded |

**Cold sink open is the dominant first-chunk tail.** Measured from log timestamps:
- Run 3: first SPEAK 09:19:22.890 → `dispatch: sink open starting` 22.897 (7 ms) → `alsa backend opened` 22.926 (~29 ms inside ALSA/PipeWire open) → `sink opened` 22.928; first-chunk max 38.84873 ms. Cold open ≈29 ms of the ~39 ms first chunk; remaining engine+gRPC+sink write ≈10 ms or less.
- Run 2: first SPEAK 02:35:46.571 → `alsa backend opened` 46.606 (~35 ms); first_chunk 35.815846 ms.
- Run 1: first SPEAK 02:18:27.393 → `alsa backend opened` 27.427 (~34 ms).
- Because the sink stays open for the whole run, this cost is paid only on the first utterance after daemon start. It inflates p99 for short sessions/restarts and is not present in steady state.

## 3. Anomalies and operational issues

1. **Cold first chunk is close to the 50 ms limit** (38.8–40.5 ms) and above the 30 ms synth-start target; ~29–35 ms is ALSA/PipeWire sink open. Under host load or slower PipeWire wake-up this can breach 50 ms. `PrewarmSink` exists but is not wired (per baseline report), so every restart pays this on the first gorca utterance.
2. **No synth-start metric.** First-chunk metric help says "enqueue to first successful audio sink write"; it mixes sink open + engine first PCM + gRPC + sink write. The 30 ms synth-start p99 target cannot be evaluated from current telemetry.
3. **Quantile coarseness and cold-start masking.** Upper-bound bucket quantiles plus max clamping distort reported percentiles (run 3 queue dwell p50/p90/p99 all = max; run 2/3 first-chunk p99 = cold max). Once sample count exceeds ~100, the single cold outlier drops out of p99; track cold first request separately (or prewarm) and print sum/buckets in snapshots.
4. **High cancellation rate is normal for gorca interrupts but not separately instrumented.** 56.7% (run 2) and 72.3% (run 3) of SPEAKs ended cancelled; 8/970 in run 2 were cancelled before first chunk. No counter for cancelled-before-first-chunk, cancellation latency, or cancelled first-chunk distribution. Preemption counters stay 0 because gorca uses `STOP self`, so dispatcher preemption is not exercised by this workload.
5. **No xrun/underrun or sink-write telemetry.** `/metrics` has sink open/stuck/audio bytes but no ALSA underrun counter, JACK xrun counter, or sink write duration; ALSA has a small 660-frame (30 ms) buffer at 22050 Hz mono. No xruns were logged, but they are not measurable from the current endpoint.
6. **Queue depth is only point-sampled every 30 s** and was 0 in all 810 snapshots; sub-second queue spikes during 100+ SPEAK/min bursts would not be visible. No max-depth watermark.
7. **Per-SPEAK catalog fallback noise.** 1,452 DEBUG lines (`requested=ru`, fallback `Russian`) — one per SPEAK. Harmless behavior, but adds log volume and a resolution fallback on every utterance; configure the resolved voice or accept `ru` as a voice alias.
8. **Log volume / no rotation.** Snapshot lines are ~1.17 KB each; 810 snapshots = 0.95 MB of the 1.83 MB log (52%). At 30 s cadence, idle snapshot logging alone is ~3.4 MB/day; active debug bursts add ~0.75 KB per utterance (~4.5 MB/hour at 100 SPEAK/min). There is no rotation/size cap in the observed setup; a single growing file. Run 1 produced no metrics snapshot (reporter not enabled/available), so history begins at run 2.
9. **Metrics reset on every restart and runs are mixed in one log.** No run ID in snapshot lines (only PID/version in the `ready` line); no aggregation across restarts.
10. **Live footprint (not a gate result):** daemon RSS 48.2 MB (19 threads), espeak-ng engine RSS 43.9 MB with 1 client; baseline's ≤30 MB idle target was defined for null sink/no clients and is not directly comparable, but there is no RSS metric in `/metrics` to track either process.
11. **Orphan test engine processes:** 23 `voicego-engine-*` subprocesses from a prior test run (parent systemd --user PID 2055, started ~02:20, ~7 h 27 m old, ~152 MB RSS total) remain alive. Not part of the live voicegod tree (live daemon only has its own espeak-ng child); test-harness cleanup gap. Not touched.

## 4. Recommendations for the next measurement gates

### 4.1 Telemetry to add (in priority order)

1. **Split the latency clocks:** expose `synth_start` (enqueue→engine first PCM chunk), `sink_open` duration, and `first_chunk` (enqueue→first successful sink write) as separate histograms, plus a cold-start/first-request marker (or wire `PrewarmSink`). This makes the 30 ms synth-start p99 and 50 ms first-chunk targets independently verifiable.
2. **Expose audio health:** ALSA real underrun counter and JACK monitor xrun counter through the sink interface to `/metrics` and snapshots; add sink write duration and sink write-error counters. Gate on zero underruns/xruns per session.
3. **Histogram fidelity:** include `_sum`, bucket counts and +Inf overflow in the 30 s log snapshot (or make /metrics the source of truth); consider log-linear interpolation for p50/p90/p99 and label them as estimates, or add finer buckets around the targets (0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25, 30, 50 ms). Keep min/max/count.
4. **Cancellation/preemption observability:** add `requests_cancelled_before_first_chunk_total`, cancelled-vs-completed first-chunk split (or per-request outcome tag), and queue depth max watermark; track preemption latency if gorca ever switches from `STOP` to priority preemption.
5. **Operational gauges:** daemon RSS, goroutine count, sessions read-buffer bytes, engine RSS/state; session/engine restart counters already exist.
6. **Optional per-request perf line** (separate file, rotated, not debug log): `ts, run_id, msg_id, text_len, outcome, queue_dwell_ms, synth_ms, sink_open_ms, first_chunk_ms, total_ms`; enables exact percentiles and text-length correlation without relying on buckets.

### 4.2 Proposed gate thresholds (live / isolated real-tag runs)

| Gate | Threshold | Current observation |
|---|---|---|
| Queue dwell p99 | ≤5 ms | Pass: bucket ≤1 ms; max 1.474 ms |
| Synth-start p99 (short utterances) | ≤30 ms | New metric; currently unverified |
| First-chunk p99 incl. cold start | ≤50 ms | Pass narrowly: 38.8–40.5 ms; steady-state p99 likely ≤25 ms |
| First-chunk steady-state p99 | ≤30 ms | 46/47 ≤25 ms (consistent) |
| First-chunk cold first request | ≤100 ms, or ≤50 ms with prewarmed sink | 35.8–38.8 ms currently |
| Failures (`requests_failed_total`) | 0 | Pass: 0 |
| Engine restarts / exclusions | 0 | Pass: 0 |
| Sink opens fail / stuck events | 0 | Pass: 0 |
| Queue rejections | 0 | Pass: 0 |
| ALSA underruns / JACK xruns | 0 | New metric; unmeasured |
| Daemon RSS (1 session, real sink) | record baseline, initially ≤64 MB | 48.2 MB observed |
| Log WARN/ERROR | 0 | Pass: 0 |

Thresholds should be recorded with host, governor, loadavg and hardware; rerun failures alongside, never overwrite.

### 4.3 Persistence and rotation

- Emit snapshots (and/or scrape `/metrics`) into a compact JSONL/TSV time series outside the debug log — e.g. `$XDG_STATE_HOME/voicego/metrics/voicegod-metrics.jsonl` with `ts` (UTC/epoch), `run_id`, `version`, counters, histogram sum/count/buckets, min/max/p50/p90/p99 and host/load context — or into a Prometheus-compatible store. Keep one line per interval rather than a 1.2 KB log line; include run/version identity so restarts are visible.
- Add log rotation (e.g. `logrotate` daily or size 50 MB, keep 5, or journald) and cap debug logging in long-running deployments; consider INFO snapshots at 30 s and DEBUG only when diagnosing.
- Prefer a dedicated perf JSONL file per daemon run, rotated at startup or daily, with a stable retention policy (e.g. 14 days) so metrics survive service restarts and log rotation.
- Add a small snapshot collector/parser test so gate scripts can assert the thresholds above against the isolated test daemon, plus a separate manual/real-tag live run for real espeak-ng + ALSA.
