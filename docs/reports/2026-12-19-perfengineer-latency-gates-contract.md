# Implementation contract: latency truth, prewarm, and performance gates

- **Date:** 2026-12-19
- **Author:** perf-engineer (read-only design; no source edits)
- **Status:** implementation contract for the next sprint stage
- **Baseline inputs:**
  - `docs/reports/2026-12-19-perfengineer-baseline.md`
  - `docs/reports/2026-12-19-perfengineer-live-observation.md`
  - `docs/reports/2026-12-19-master-anamnesis-and-plan.md` (Sprint 1 "Latency truth")
  - `docs/DESIGN_OBSERVABILITY.md`
  - `docs/SPEC_V2.md` §10
  - `docs/reports/2026-12-19-architect-sink-queue-implementation-contract.md`
  - current working tree (arbiter, queue and observability work are already present)
- **Measurement caveat:** numbers below are from the shared, powersave host of the
  baseline report unless marked live. Absolute thresholds are chosen so that they
  fail the current defects (cold open tail, 1 MiB eager buffer, hung benchmark)
  and tolerate the recorded host noise. A dedicated runner is required before
  tightening them further.

---

## 0. Current-tree facts that change the starting point

Several items named in the master plan are already implemented on this tree.
Implementers must extend them, not replace them.

1. **Output Arbiter and Prewarm API exist.**
   - `internal/dispatch/arbiter.go:58-65` defines `OutputArbiter` / `Lease`;
     `arbiter.go:452` has `(*outputArbiter).Prewarm`;
     `internal/dispatch/dispatch.go:355` has `Dispatcher.PrewarmSink`.
   - Arbiter control is in `internal/dispatch/arbiter_control.go`; lease
     ownership, preemption, device-loss reopen, close fencing and late-open
     handling are already there.
   - `PrewarmSink` is **not called anywhere in `cmd/voicegod`**. The old
     "keep lazy open" block is still at `cmd/voicegod/main.go:360-378`; the
     dispatcher is built at `main.go:224-237`, the server at `main.go:278`,
     `voicegod: ready` is logged at `main.go:386`, and `srv.Serve` starts at
     `main.go:408-412`.
2. **Observability v1 is implemented and already counts sink-open time in
   `first_chunk`.**
   - `internal/metrics/{metrics.go,prometheus.go,reporter.go}` exist.
   - `ObserveFirstChunk` is called only after the first successful
     `lease.Write` returns (`internal/dispatch/triple.go:1146,1160,1174-1176`),
     so the current `first_chunk` stop point is correct and includes lazy sink
     open.
   - `DESIGN_OBSERVABILITY.md:3-5,195-224` accurately marks tracing and
     per-sink metrics as planned, but it predates the arbiter's residual
     cancel/preempt counters and the prewarm fields this contract adds.
   - Histogram buckets are fixed at
     `internal/metrics/metrics.go:383-400`: 1, 2.5, 5, 10, 25, 50, 100, 250,
     500 ms, 1, 2.5, 5, 10, 30 s. There is no 30 ms bound and no sub-ms bucket.
     Log snapshots (`internal/metrics/reporter.go:89-105`) omit `_sum`, finite
     bucket counts and overflow counts.
3. **The first-chunk E2E benchmark still stops at 701, not first sink write.**
   - `cmd/voicegod/integration_perf_test.go:19-27,64` measures SPEAK → 701 and
     its comment calls that the first-chunk clock. The separate p99 test
     `TestMTLS_Latency_FirstBegin` (`cmd/voicegod/mtls_integration_test.go:801-853`)
     also stops at 701 (200 samples, 30 ms budget). A new first-sink-write stop
     point test is required.
4. **Bench harness gaps remain.**
   - `Makefile:101-104` has only a bare `bench` target (`-bench=. -benchmem`
     over `./...`, no count, timeout, baseline or threshold).
   - `BenchmarkJackWriteToRingbuffer` (`plugins/output/jack2/bench_test.go:28-69`)
     still uses dynamic `b.N` with an 8 MiB ring that the stub only drains one
     period per ~21 ms; it hangs after the ring fills. The comment claiming a
     fixed N is wrong. `BenchmarkWriterHotPath` shows the working pattern
     (`stub.pinned`, ring reset, `b.Loop()` at `bench_test.go:97-123`).
5. **Sink audio health is not exposed.**
   - ALSA real backend has an internal atomic `underruns` counter
     (`plugins/output/alsa/backend_alsa.go:73`, incremented at `:372,426`) but
     `pkg/api/sink.Plugin` has no accessor.
   - JACK's monitor drains the C-side counter every 250 ms and only logs WARN
     (`plugins/output/jack2/monitor.go:55-71`); the drained values are
     discarded.
6. **The 1 MiB eager per-session read buffer is still present.**
   - `internal/config/types.go:66-68` (`DefaultMaxFrameSize = 1 << 20`), passed
     through `internal/server/server.go:242`, is used verbatim as the
     `bufio.NewReaderSize` size in `internal/server/session.go:244-248`
     (`minReaderBufferSize = 64 KiB` at `session.go:34`). One idle connection
     therefore allocates ~1 MiB before any command, as documented in the
     baseline report §6.1 and observed live.

---

## 1. Prewarm contract

### 1.1 Goal and non-goals

**Goal:** make the configured default output module open and warm the audio
device before the first `SPEAK`, so the cold ALSA open measured live at
~29–35 ms (and JACK client/port/SRC setup) is not part of the first utterance's
first-chunk latency. The live observation pins the cold tail at 38.8–40.5 ms
first-chunk (run 2/3), of which ~29–35 ms was ALSA/PipeWire open.

**Non-goals for this sprint:**
- Opening non-default output modules selected later via `SET OUTPUT_MODULE`
  (they stay lazy).
- Automatically re-prewarming after a device-loss reopen (see §1.5).
- Moving `701 BEGIN` to after the first sink write. `701` remains the
  engine-first-PCM event; latency truth comes from the split histograms in §2.

### 1.2 Configuration

Add two keys to `[server]` in `internal/config/types.go` / `load.go` /
`validate.go`:

| Key | Type | Default | Meaning |
|---|---|---|---|
| `sink_prewarm` | bool | `true` | When true, `voicegod` asynchronously prewarms the `[defaults].output_module` sink at startup. Presence-aware: absent = true; explicit `false` = lazy open exactly as today. |
| `sink_prewarm_rate_hz` | int | `22050` | Requested device-open sample rate for prewarm, mono S16LE. Valid range 8000..192000; 0/unset selects 22050. |

Implementation notes:
- Mirror the existing presence handling style (`SinkPrewarm bool` +
  `SinkPrewarmSet bool`, `md.IsDefined("server", "sink_prewarm")`, default true
  in `Load`), as done for `metrics_interval`/engine `enabled`.
- The open format is `apitypes.PCMFormat{SampleRate: rate, Channels: 1,
  SampleFormat: FormatS16LE}`. All in-tree sinks are `StreamConfigurable` and
  resample each per-utterance input rate to this device rate (Variant C), so a
  different engine rate (rhvoice 24000, piper 16000) is accepted on reuse. The
  default 22050 matches the owner's observed espeak-ng/ALSA path; on JACK the
  device rate comes from the JACK server (`jack_get_sample_rate`), so the
  requested rate only seeds the SRC.
- Only prewarm when the module's plugin reports
  `SupportsStreamConfigurable() == true` (`sinks[module].Info().Caps.StreamConfigurable`).
  For a non-configurable plugin a prewarm at a different rate would pin the
  device and cause `formatMismatch` on the first SPEAK; log one INFO
  ("sink prewarm skipped: module not stream-configurable") and leave it lazy.
- Add the keys to `configs/voicego.toml.example` and `docs/CONFIG.md`.

**Default-on rationale:** without `sink_prewarm = true` as default, the live
deployment keeps paying the cold-open tail after every restart. Prewarm has no
startup-time blocking because it runs asynchronously and its failures are
non-fatal; the knob lets an operator who does not want the device held open at
boot opt out.

### 1.3 Where to hook

Hook in `cmd/voicegod/main.go` after the dispatcher and server/listeners exist
and **before** `go srv.Serve` (`main.go:408`):

1. Build `pcm := apitypes.PCMFormat{SampleRate: loaded.Root.Server.SinkPrewarmRateHz, Channels: 1, SampleFormat: apitypes.FormatS16LE}`.
2. Resolve `module := loaded.Root.Defaults.OutputModule`; skip if empty or not
   in `sinks` (config validation should already guarantee it is in includes for
   v2 configs).
3. If `loaded.Root.Server.SinkPrewarm` is true and the plugin is
   stream-configurable, start one goroutine (panic-recovered via `safego`,
   owned by `rootCtx`):
   ```go
   func prewarmSink(ctx context.Context, d *dispatch.Dispatcher, logger *slog.Logger,
       metricsReg *metrics.Registry, module string, pcm apitypes.PCMFormat) {
       defer safego.Recover(logger, "voicegod.sink_prewarm", nil)
       start := time.Now()
       err := d.PrewarmSink(ctx, module, pcm)
       // log INFO on success / WARN on failure; metrics are recorded inside
       // the arbiter (see §1.4) so the open-duration histogram is authoritative.
       _ = start
   }
   ```
4. Do **not** wait for the goroutine before logging `voicegod: ready` or
   starting `srv.Serve`. If the first client SPEAKs while the prewarm open is
   still in flight, the SPEAK's `Acquire` queues behind the prewarm in the
   arbiter's control goroutine, shares the single `Open`, and its first Write
   runs as soon as the open completes — never a second Open.
5. Use `rootCtx` (cancelled on SIGINT/SIGTERM); the arbiter's `Close` returns
   `ErrShutdown` to pending prewarms. Do not leak a goroutine on early return.
6. Replace the stale "Sink prewarm decision (Phase 4.5)" comment block
   (`main.go:360-378`) with a short description of the implemented behavior.

### 1.4 Arbiter semantics and required fixes

Prewarm is an arbiter control request only; it never creates a `Lease`, never
becomes `a.active`, never preempts and never bypasses the executor/close
fencing. The existing open path (`startOpenIfPossible` at
`arbiter_control.go:758`) already handles abandoned opens and timeouts. Three
semantics must be fixed in `internal/dispatch/arbiter_control.go`:

1. **Prewarm failure must not poison the lazy first-open path.**
   Currently a failed `Open` calls `handleOpenFailure` (`:867`), which sets
   `a.failures`, `a.nextTry = now + backoff` (100 ms doubling to 2 s), and
   `a.lastErr`. If the device is down at boot, the next SPEAK within the
   backoff window fails immediately with "next open attempt in X" instead of
   attempting its own open.
   - Record on `sinkOpenAttempt` whether it was started for **prewarm only**
     (no live lease waiters) and its `startedAt`.
   - On `finishOpen`/`handleOpenTimeout` failure for a prewarm-only attempt:
     send the error to prewarm waiters, log WARN, count the open failure and
     `sink_prewarm_total{result="fail"}`, but do **not** mutate `a.failures`,
     `a.nextTry`, or `a.lastErr`. The next SPEAK must attempt its own `Open`
     immediately (bounded by `sink_open_timeout_ms`), exactly as it would
     without prewarm.
   - If an open attempt was shared with one or more live lease waiters, the
     normal `handleOpenFailure` backoff applies (as today) and the prewarm
     waiter receives the same error.
   - A prewarm-only timeout still increments `lateOpens`/starts the late-open
     watcher and closes an owned late-success instance, preserving the
     existing late-open cap; it just does not arm `nextTry`.
2. **Cancelled prewarm waiters must be pruned.**
   `Prewarm` cancels by returning `ctx.Err()` and setting `pw.cancelled`
   (`arbiter.go:452-476`); today the waiter remains in `a.prewarms` until the
   next open/close (reviewer finding). Prune cancelled/expired prewarms in
   `handlePrewarm`, at the start of `settle`/`nextOpenFormat`, and before
   `hasWaitersOrPrewarms`; never start an Open for a cancelled prewarm. If the
   prewarm goroutine exits on shutdown, no waiter remains.
3. **A live SPEAK waiter outranks prewarm for open-format selection.**
   `nextOpenFormat` (`arbiter_control.go:829`) currently chooses the oldest
   seq across waiters and prewarms. If a prewarm is queued and a SPEAK arrives
   before the open starts, the SPEAK's format must be used. Rule: if any live
   lease waiter exists, use the earliest live waiter's format; only use prewarm
   format when there are no live lease waiters. (For StreamConfigurable sinks
   this is mostly defensive; for custom non-configurable sinks it prevents a
   mismatch.)

### 1.5 Device-down, device-loss, ownership and shutdown

| Situation | Required behavior |
|---|---|
| Device down at boot | Prewarm `Open` fails within `sink_open_timeout_ms` (default 1.5 s); WARN log, `sink_prewarm_total{result="fail"}`, `sink_opens_fail_total`; daemon stays ready; no backoff armed. First SPEAK attempts a normal lazy open and reports 502/703 on failure as today. |
| Device recovers after boot failure | No background retry loop in this sprint. First SPEAK opens lazily (cold open cost returns for that utterance). Rejected alternative: retry loop unboundedly opening audio devices in the background; not worth the device/power side effects. |
| Device open succeeds at boot | Handle is retained by the arbiter for the process lifetime, same as after the first lazy SPEAK today. First SPEAK acquires a lease on the existing handle; `Opens` stays 1 and `sink_open` is not on the request path. |
| SPEAK arrives during prewarm open | SPEAK queues in the arbiter behind the in-flight open, shares it, and proceeds when it finishes; no second `Open`; if the shared open fails, both get the error and normal lazy backoff applies. |
| Device disappears after prewarm | Existing `Write` failure marks the handle broken (`markHandleBrokenLocked`, `arbiter_control.go:1072`), the first affected request fails with 502/703, and the next SPEAK reopens lazily. Automatic re-prewarm after device loss is deferred; document it. |
| Preemption | Prewarm has no lease and no priority; it never triggers `initiatePreempt` and is not a waiter in `grantNext`. It only runs when no handle is open and no lease is active. |
| Shutdown | `Dispatcher.Shutdown` cancels rootCtx and closes arbiters; pending prewarm returns `ErrShutdown`/ctx error, control loop exits, no leaked goroutine. |
| Multi-module | Only `[defaults].output_module`; other modules remain lazy. |

### 1.6 Prewarm test plan

**Unit/in-process (default stub build; no daemon or audio device):**
- `internal/dispatch`:
  - success: `PrewarmSink` then SPEAK → `Opens == 1`, first Write uses the
    prewarmed handle, no duplicate open; `sink_open` histogram records the
    prewarm attempt.
  - failure isolation: prewarm with failing `Open`; then make `Open` succeed;
    a SPEAK immediately after must call `Open` again (not fail with
    backoff/blocked) and complete; `failures`/`nextTry` untouched; metrics show
    fail + subsequent ok.
  - in-flight race: block `Open`; start prewarm and SPEAK concurrently; assert
    exactly one `Open`, both complete; format chosen from the SPEAK waiter.
  - cancellation: cancel prewarm ctx; assert waiter removed from `prewarms`
    (no stale entry, no open triggered) and no goroutine leak.
  - non-stream-configurable prewarm at matching format still works (existing
    `prewarm_test.go`); mismatching format returns format error.
  - shutdown with pending prewarm returns `ErrShutdown`, bounded.
  - device loss after prewarm: handle broken by a failing Write; next SPEAK
    reopens via `SinkFactory` (existing device-loss test pattern).
- `cmd/voicegod`:
  - helper-level test of the wiring decision (`sink_prewarm` default true,
    explicit false, rate default/validation, non-stream-configurable skip).
  - in-process dispatcher/server with a synthetic slow-open sink (`Open`
    sleeps ~30 ms): with prewarm completed before first SPEAK, first-sink-write
    latency excludes the 30 ms (`< 10 ms` host); with prewarm disabled it
    includes it (coupled with the E2E stop-point test in §3.4).
- Config tests for presence/default/validation in `internal/config`.

**Live/real-tag (only through `/live-test` isolation, never the live desktop):**
- Isolated test daemon under `/tmp/user/1000/voicego-test` with null sink
  first: verify `sink_opens_total{result="ok"} == 1` before any SPEAK, then a
  SPEAK adds zero opens.
- Optional real ALSA loopback via
  `scripts/test-daemon-aloop.toml.example` + `scripts/assert_real_sink.sh`
  (created for the run, test-dir config/socket, never production paths):
  restart the isolated daemon 20 times, send one short SPEAK each time, record
  cold first-sink-write and 701; expected cold first-chunk drops from observed
  35–40 ms to ≤ 30 ms (target ≤ 50 ms hard, ≤ 30 ms desired); steady-state p99
  ≤ 30 ms; `sink_opens_total == 1`; zero underruns. Keep baseline outputs;
  never overwrite a failing run.

### 1.7 Prewarm files

- `internal/config/{types.go,load.go,validate.go}` + tests
- `cmd/voicegod/main.go` (+ new wiring test)
- `internal/dispatch/{arbiter.go,arbiter_control.go}` (+ prewarm/arbiter tests)
- `configs/voicego.toml.example`, `docs/CONFIG.md`

---

## 2. Latency and audio-health telemetry contract

### 2.1 Clock definitions

Use monotonic `time.Since`/`time.Now`; `t0` is the existing
`Request.enqueuedAt` stamped at `internal/dispatch/dispatch.go:427`.

| Clock / metric | Start → stop | When observed |
|---|---|---|
| `queue_dwell` (existing) | `t0` → worker `process` entry (`triple.go:417`) | Once per request at worker pickup. |
| `synth_start` | `t0` → arrival of the **first non-empty engine PCM chunk** in `streamChunks` (first `len(chunk.GetPcm()) > 0` result, before `acquireLease`/Write) | At most once per request, even with segmentation; recorded even if the sink later fails or the request is cancelled after PCM arrival; no sample for empty utterance or cancel-before-PCM. |
| `synth_rpc` (recommended, SPEC_V2 §10 t2−t1) | just before `client.Synthesize` call (`triple.go:710`) of the segment that produces the first PCM → that same first PCM arrival | Once per request, alongside `synth_start`; isolates pure gRPC+engine synth from queue/host overhead. Field `requestTiming.segmentSynthSentAt` is set per segment; only the segment observing first PCM records it. |
| `sink_open` (per open attempt, not per request) | start of `Open` in arbiter → its result (success, error, or timeout) | Once per open attempt including prewarm; timeout records the timeout duration; a late completion after timeout is not observed again. Recorded even when `Open` fails. |
| `sink_handoff` (recommended) | first non-empty PCM arrival (`firstPCMAt`) → first successful `lease.Write` return | At most once per request; includes lease queue wait, lazy sink open if not prewarmed, and write handoff; no sample if write/open fails before success. |
| `first_chunk` (existing metric, clarified) | `t0` → first successful non-empty `lease.Write` return | At most once per request; on open/write failure or cancel before write no sample. This is the existing stop point (`triple.go:1174-1176`). |
| `total` (existing) | `t0` → after `OnEnd` of the final segment (`triple.go:481,495`) | Successful completions including empty utterance; cancelled/failed requests are not observed (unchanged). |

`requestTiming` (`triple.go:502-505`) gains fields (all plain values, no hot-path
allocations): `firstPCMObserved bool`, `firstPCMAt time.Time`,
`synthObserved bool`, `segmentSynthSentAt time.Time`, `firstChunkObserved bool`.

Implementation points in `triple.go`:
- In `processSegment`, immediately before `client.Synthesize`, set
  `timing.segmentSynthSentAt = time.Now()` (only used if this segment delivers
  the first PCM).
- In `streamChunks`, in the `rr := <-recvCh` branch, after cancellation/error
  checks and before/at `if pcm := rr.chunk.GetPcm(); len(pcm) > 0`:
  - if `!timing.firstPCMObserved`: set `firstPCMAt = time.Now()`, observe
    `ObserveSynthStart(firstPCMAt.Sub(enqueuedAt))` and
    `ObserveSynthRPC(firstPCMAt.Sub(timing.segmentSynthSentAt))`; set
    `firstPCMObserved = true`. (`safeOnBegin` remains the 701 emission; it may
    fire on the same chunk before this block; if an event-only chunk arrived
    first, `firstPCMObserved` waits for real PCM.)
  - after the first successful `lease.Write` returning `nil` for a non-empty
    chunk: observe `first_chunk = time.Since(enqueuedAt)` and
    `sink_handoff = time.Since(firstPCMAt)`; set `firstChunkObserved = true`.
- Keep `ObserveFirstChunk` at the current line (`:1174-1176`); add the new
  observe calls there so the three first-audio clocks are sampled from the same
  timestamp window.

### 2.2 Registry API and metric names

In `internal/metrics` add lock-free `Histogram`/`Counter` fields and nil-safe
methods:

| Prometheus metric | Snapshot field | Observation API | Meaning |
|---|---|---|---|
| `voicegod_request_synth_start_seconds` | `SynthStart HistogramSnapshot` | `ObserveSynthStart(d)` | t0 → first engine PCM |
| `voicegod_request_synth_rpc_seconds` | `SynthRPC HistogramSnapshot` | `ObserveSynthRPC(d)` | Synthesize call → first PCM |
| `voicegod_request_sink_handoff_seconds` | `SinkHandoff HistogramSnapshot` | `ObserveSinkHandoff(d)` | first PCM → first successful Write |
| `voicegod_sink_open_seconds` | `SinkOpen HistogramSnapshot` | `ObserveSinkOpen(d)` | per Open attempt duration |
| `voicegod_sink_prewarm_total{result="ok"\|"fail"}` | `SinkPrewarmsOK`, `SinkPrewarmsFail uint64` | `SinkPrewarmOK()`, `SinkPrewarmFail()` | prewarm outcomes (also keep `sink_opens_total` counting the underlying open attempt) |
| `voicegod_sink_underruns_total` | `SinkUnderruns uint64` | `SinkUnderrunsAdd(delta)` | device xruns/underruns (see §2.5) |

Existing `voicegod_request_queue_dwell_seconds`,
`voicegod_request_first_chunk_seconds` and
`voicegod_request_total_seconds` keep their names and stop-point meanings.
Update `prometheus.go:120-124` to export the new histograms (same
`writeHistogram` helper) and counters; update `Snapshot` and `LogSnapshot`.

**Bucket set** (replace `initSeconds` in `metrics.go:383-400`; shared by all
latency histograms):

```
100us, 250us, 500us, 1ms, 2.5ms, 5ms, 10ms, 25ms, 30ms, 50ms, 100ms,
250ms, 500ms, 1s, 1.5s, 2.5s, 5s, 10s, 30s, +Inf
```

Rationale: 30 ms is the synth-start target and 50 ms the first-chunk target;
1.5 s is the default `sink_open_timeout_ms`; sub-ms bounds fix the live
observation's coarse queue-dwell/median readings. This changes the `le` label
set of existing histograms; call out the dashboard update in
`DESIGN_OBSERVABILITY.md`/`CHANGELOG` (pre-1.0 acceptable, documented).

**Histogram fidelity in periodic log line** (`internal/metrics/reporter.go`):
for every latency histogram log `p50,p90,p99,min,max,sum_ms,count,overflow`
(where overflow is the observation count above the largest finite bucket;
expose it from `HistogramSnapshot` or compute from bucket deltas), in addition
to the new histograms:
- `synth_start_ms_{p50,p90,p99,min,max,sum,overflow}`, `synth_start_count`
- `synth_rpc_ms_*`, `synth_rpc_count`
- `sink_handoff_ms_*`, `sink_handoff_count`
- `sink_open_ms_*`, `sink_open_count`
- existing `queue_dwell`, `first_chunk`, `total` gain `_sum` and `_overflow`
- `sink_prewarm_ok_total`, `sink_prewarm_fail_total`,
  `sink_underruns_total`.

Keep the quantile implementation (upper bucket bound clamped to `[min,max]`)
and document that values are bucket estimates; do not log full bucket arrays
(Prometheus `/metrics` remains the bucket source). Optional stretch: a
two-pass count load in `Histogram.snapshot` to avoid the reviewer-noted
`+Inf > _count` scrape race; not required for this contract.

### 2.3 Sink-open duration instrumentation points

In `internal/dispatch/arbiter_control.go`:
- `sinkOpenAttempt` gains `startedAt time.Time` (monotonic `time.Now()`) set
  in `startOpenIfPossible` (`:758`) before launching the open goroutine.
- `finishOpen` (`:881`) observes `ObserveSinkOpen(time.Since(att.startedAt))`
  once, before branching on success/failure; log `duration_ms` in the existing
  "sink opened" INFO and "sink open failed" WARN lines.
- `handleOpenTimeout` (`:945`) observes `ObserveSinkOpen(a.openTimeout)` once
  for the timed-out attempt and clears it; `handleLateOpen` does not observe.
- Add `SinkPrewarmOK`/`SinkPrewarmFail` when `finishOpen`/failure settles a
  prewarm waiter (or when `handlePrewarm` short-circuits on an already-open
  compatible handle: count `ok` there so a successful explicit prewarm call is
  visible even when it reuses an existing handle).

### 2.4 First-chunk E2E stop-point test (test-engineer; detail in §3.4)

The metric/benchmark stop point is the first successful `sink.Write` return.
Production `701` is emitted earlier on first PCM (as today); the contract's
tests must report both `SPEAK → 701` and `SPEAK → first sink Write` rather than
calling 701 the first-chunk clock. Update the misleading comment at
`cmd/voicegod/integration_perf_test.go:19-27` and `DESIGN_OBSERVABILITY.md`
help text for `first_chunk`.

### 2.5 Xrun/underrun health counters (optional interface)

Extend `pkg/api/sink` additively; do not change the required `Plugin` method
set (external/test implementations stay valid):

```go
// Diagnostics is an optional, additive extension implemented by sinks that
// expose cumulative device audio health. Underruns MUST be safe for
// concurrent calls and allocation-free.
type Diagnostics interface {
    // Underruns returns the cumulative count of buffer underruns/xruns
    // since Open (ALSA EPIPE/recover-path underruns; JACK RT underruns).
    Underruns() uint64
}
```

- **ALSA (`plugins/output/alsa`):** real backend already has
  `realBackend.underruns` (`backend_alsa.go:73,372,426`); add a concurrency-safe
  accessor (atomic load) exposed through `alsaSink` and
  `APIPlugin.Underruns()`. Count `-EPIPE` write-path underruns (already
  incremented) and consider counting `-ESTRPIPE` suspend-recovery as an xrun
  (document the choice; do not double count the same event on both paths).
  The stub backend returns its recovery count or 0 (tests may inject a count).
- **JACK (`plugins/output/jack2`):** add `total atomic.Uint64` to `monitor`;
  every time `readUnderruns()` returns `n` (both periodic and final shutdown
  drain, `monitor.go:62-70`) add `n` to `total`; `jack2Sink`/`APIPlugin`
  exposes `Underruns()` as `mon.total.Load()`. Keep the WARN log lines.
  Stub backend already drains its `underruns` counter; the same path works.
- **Polling into metrics (`internal/dispatch/arbiter.go` / `arbiter_control.go`):**
  the arbiter control loop samples the current handle's optional `Diagnostics`
  value on a 1 s ticker (add a `healthC <-chan time.Time` select case, and
  sample on `Release`/handle close as well), computing `delta` against a
  per-arbiter `lastUnderruns` reset on each new handle; call
  `metrics.SinkUnderrunsAdd(delta)` only on positive deltas. Do not call
  `Underruns()` on the hot Write path. Skip sampling when no handle or the
  handle does not implement `Diagnostics`. Flush once before closing a handle
  so the final shutdown snapshot includes the last 250 ms JACK delta.
- **Semantics/limits:** global counter across modules (per-module labels are
  deferred to avoid map/cardinality changes); JACK values lag by the monitor's
  250 ms cadence plus the 1 s poll; real ALSA/JACK counters are verified only
  on real-tag/loopback runs, not by the default stub gate. Tests use a fake
  `Diagnostics` sink to verify delta accounting, reset on reopen, no double
  count, and final flush.

### 2.6 Telemetry tests and docs

- `internal/metrics/metrics_test.go`: update bucket-bound expectations
  (`le="0.001"` remains; add `le="0.03"`, `le="0.1"` etc.), add new histogram
  and counter observations/Prometheus lines/log fields; update
  `BenchmarkObserveHotPath` to exercise the new observations and keep 0
  allocs/op.
- `internal/dispatch/metrics_test.go` / new `latency_metrics_test.go`:
  - slow-open sink (60 ms): `synth_start` min < 10 ms, `sink_open` min ≥ 60 ms,
    `first_chunk` min ≥ 60 ms, `sink_handoff` min ≥ 60 ms; prewarmed first
    SPEAK moves no 60 ms delay into request clocks.
  - write failure: `synth_start` count 1, `sink_open` count 1, `first_chunk` 0,
    `sink_handoff` 0, `sink_underruns_total` unchanged.
  - segmented request: `synth_start`/`first_chunk`/`sink_handoff` at most once.
  - cancel before PCM: no synth/first-chunk sample; cancel after PCM before
    write: synth sample present, first-chunk absent.
  - underrun fake: monotonic delta, handle reopen resets baseline, close flushes.
- `internal/metrics/reporter.go` snapshot test for all new log keys; Prometheus
  exposition test for new metrics; update `DESIGN_OBSERVABILITY.md` and
  `docs/CONFIG.md` metrics section.
- `BenchmarkObserveHotPath`: 0 allocs/op and ns/op not >10% over baseline
  (relative gate) to keep the hot-path promise.

### 2.7 Telemetry files

- `internal/metrics/{metrics.go,prometheus.go,reporter.go}` + tests
- `internal/dispatch/{triple.go,arbiter.go,arbiter_control.go}` + metric tests
- `pkg/api/sink/sink.go` (optional `Diagnostics`)
- `plugins/output/alsa/{apisink.go,alsa.go,backend_alsa.go,backend_stub.go}`
  + tests; `plugins/output/jack2/{apisink.go,jack2.go,monitor.go}` + tests
- `DESIGN_OBSERVABILITY.md`, `docs/CONFIG.md`

---

## 3. Benchmark and regression gates

### 3.1 Fix the JACK full-write benchmark

`plugins/output/jack2/bench_test.go` `BenchmarkJackWriteToRingbuffer`
(`:28-69`) must mirror the working hot-path harness:
- After `Open`, set `stub.pinned = true` and use a large ring (8 MiB as today)
  so the simulated RT drainer cannot gate the bench.
- Inside the timed `b.Loop()` (or bounded loop), reset `stub.pending = 0` and
  `stub.head, stub.tail = 0, 0` under `stub.mu` before each `s.Write`, exactly
  as `BenchmarkJackWriterHotPath` does (`:119-123`). Warm the pools first.
- Remove the false "fixed N" comment; state that the measurement is the full
  stub handoff path with a pinned drainer, and that real compute is measured by
  `BenchmarkJackWriterHotPath`. Keep `b.ReportAllocs()`; target 0 allocs/op and
  ≤100 µs/op (aligned with ALSA stub 9.6 µs and JACK compute 3.6 µs; set the
  initial absolute ceiling at 100 µs and freeze the measured baseline).
- Keep `BenchmarkJackProcessCallback` explicitly skipped under `!jack_real`;
  do not include it in any gate baseline. A real-tag callback bench is a
  separate follow-up (needs `-tags jack_real`).

Run with `timeout 120s go test -run '^$' -bench 'BenchmarkJackWriteToRingbuffer' -benchmem -benchtime=500ms -count=3 ./plugins/output/jack2/`; it must finish cleanly and record the result.

### 3.2 `make bench` proper and baseline storage

Replace `Makefile:101-104` with explicit, serialized, timed suites:

```make
BENCH_RUN_DIR ?= $(CURDIR)/build/bench/runs/$(shell date -u +%Y%m%dT%H%M%SZ)
BENCH_BASELINE ?= $(CURDIR)/docs/reports/bench-baselines/2026-12-19
BENCH_MICRO_PKGS ?= ./internal/metrics ./internal/dispatch ./internal/ssip \
  ./internal/server ./cmd/voicego-engine-espeak-ng ./cmd/voicego-engine-piper \
  ./plugins/speech/espeak ./plugins/output/alsa ./plugins/output/jack2
BENCH_E2E_PKGS ?= ./internal/plugin ./cmd/voicegod
BENCH_TIMEOUT ?= 5m

bench: bench-micro bench-e2e

bench-micro:
	@mkdir -p "$(BENCH_RUN_DIR)"
	$(HERMETIC_RUN) timeout -k 5s 300s $(GO) test -p 1 -run '^$$' -bench=. \
	  -benchmem -benchtime=200ms -count=5 -timeout=2m $(BENCH_MICRO_PKGS) \
	  | tee "$(BENCH_RUN_DIR)/micro.txt"

bench-e2e:
	@mkdir -p "$(BENCH_RUN_DIR)"
	$(HERMETIC_RUN) timeout -k 5s 300s $(GO) test -p 1 -run '^$$' \
	  -bench='BenchmarkSynthFirstChunk|BenchmarkE2EFirstChunkLatency|BenchmarkMTLS_SpeakToBegin' \
	  -benchmem -benchtime=500ms -count=3 -timeout=4m $(BENCH_E2E_PKGS) \
	  | tee "$(BENCH_RUN_DIR)/e2e.txt"
```

Notes:
- `-p 1` serializes packages; `HERMETIC_RUN` gives each run a short TMPDIR
  under `build/tmp` and cleans it; no daemon or audio device is used. E2E
  benchmarks use in-process servers, temp sockets, stub plugins and the null
  sink (same as existing `BenchmarkE2EFirstChunkLatency` and
  `BenchmarkSynthFirstChunk`).
- `bench` must never write into the baseline directory and must use a unique
  timestamped `BENCH_RUN_DIR` so failed runs are preserved alongside reruns
  (safety rule: never overwrite a failing result). Add a `CONDITIONS.txt`
  written next to the outputs with: UTC date, hostname, CPU model, kernel,
  CPU governor (`/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor`),
  `loadavg`, `free -g`, `/proc/pressure/memory`, Go version, build tags
  (default stub; no `*_real`), command lines.
- **Baseline storage:** commit the canonical baseline under
  `docs/reports/bench-baselines/2026-12-19/{micro.txt,e2e.txt,CONDITIONS.md}`
  (raw `go test -bench` output; the first baseline is captured after the JACK
  benchmark fix and after all sprint changes land). Working copies/runs live
  under ignored `build/bench/runs/<ts>/`. Do not add a moving `latest` symlink.
  Updating the baseline is an explicit `make bench-baseline` action that copies
  a named run directory to a new date/host-labeled baseline only after the
  orchestrator approves; never automatic.
- **benchstat:** it is not installed and `golang.org/x/perf` is not in the
  module cache (`/www/voicego/.toolchain/gopath/pkg/mod` has only net, sys,
  text). Provide `scripts/bench_gate.sh` that:
  1. requires/uses `$BENCHSTAT` (`benchstat` expected at
     `.toolchain/gopath/bin/benchstat`; install once with
     `go install golang.org/x/perf/cmd/benchstat@<pinned-version>` when the
     network/module is available; document this in `scripts/README.md`);
  2. if benchstat is absent, falls back to a small awk/Go parser that extracts
     the median `ns/op`, `B/op`, `allocs/op` per benchmark and enforces the
     absolute and alloc thresholds below; prints a clear message that
     benchstat statistical p-values were skipped;
  3. compares baseline vs current run, fails on any gated ns/op regression
     >10% (benchstat p<0.05 when available) or any `allocs/op` increase, and
     writes the comparison to `$(BENCH_RUN_DIR)/compare.txt`.
- Baseline metadata must include the condition record; numbers from a
  powersave/loaded host are only comparable to runs carrying the same host
  class. For statistical release gates use a dedicated runner; on this host
  treat relative results as fail/warn per §3.3.

### 3.3 Gate thresholds

**Microbenchmarks (stub, default build; fail on either absolute or relative):**

| Benchmark | Absolute threshold | Alloc gate (frozen baseline) | Notes |
|---|---|---|---|
| `BenchmarkDispatchEnqueueToFirstChunk` | ≤15 µs/op (target ≤10 µs) and ≤+10% vs baseline | allocs/op ≤ baseline (currently 25); any increase fails; zero-alloc remains a tracked target | Test fake allocations included; add `BenchmarkDispatchEnqueueOnly` (enqueue path, no event wait) with measured baseline and alloc freeze to isolate dispatch admission cost. |
| `BenchmarkSSIPReadCommand` | ≤100 ns/op and ≤+10% | **0 allocs/op** (currently 0) | SSIP request read; any alloc fails. |
| `BenchmarkFramedReadCommand` | ≤200 ns/op and ≤+10% | ≤1 alloc/op (currently 1; goal 0) | Freeze 1; any increase fails. |
| `BenchmarkE2EFirstChunkLatency` | ≤1 ms mean and ≤+10% | ≤171 allocs/op (currently 171) | Stub/null, 701 stop point (document). |
| `BenchmarkSynthFirstChunk` | ≤300 µs and ≤+10% | ≤109 allocs/op (currently 109) | Stub plugin gRPC. |
| `BenchmarkEspeakFirstChunk` | ≤5 ms | ≤10 allocs/op (currently 10) | Stub espeak. |
| `BenchmarkAlsaWriteLatency` | ≤100 µs/op | **0 allocs/op** | Stub handoff; currently 9.6 µs/0. |
| `BenchmarkJackWriterHotPath` | ≤10 µs/op | **0 allocs/op** | Stub compute; currently 3.6 µs/0. |
| `BenchmarkJackWriteToRingbuffer` | ≤100 µs/op | **0 allocs/op** | After harness fix; baseline measured. |
| `BenchmarkObserveHotPath` | ≤+10% vs baseline | **0 allocs/op** | Includes new observations. |
| Catalog indexed lookups | ≤50 ns/op | **0 allocs/op** | Keep `_Linear` reference benches informational only (excluded from regression fail). |

Any gated `allocs/op` increase is a hard failure even if latency improves.
Keep raw outputs on failure; rerun alongside rather than replacing.

**E2E first-sink-write p99 gate (default stub gate, no daemon/audio):**
- New test `cmd/voicegod/perf_gate_test.go`: in-process server + stub plugin
  (`newStubDispatcher` pattern, `cmd/voicegod/integration_stub_test.go:254`) +
  an instrumented sink plugin wrapping null that records the monotonic time of
  the first successful `Write` return for each utterance (and counts opens).
  Client sends text SSIP `SPEAK`/data/`.` over a temp UNIX socket; measure from
  just before writing the final `.\r\n` (or the SPEAK frame) to the sink's
  first successful Write return, and separately record `SPEAK → 701`.
- Warm-up: 5 utterances; sample: **≥200** (use 300) utterances; report
  p50/p95/p99/max and cold-first-request separately. Never use best-of-N.
- Pass/fail:
  - steady-state first-sink-write **p99 ≤ 5 ms** on this host (current
    SPEAK→701 p99 is 0.62–0.68 ms non-race, ~1.08 ms under race; 5 ms leaves
    margin and still fails a 30 ms cold-open regression);
  - hard design budget: first-sink-write p99 **≤30 ms** (synth-start target)
    and ≤50 ms (first-chunk target) recorded as separate assertions/metrics;
  - regression guard: fail if p99 exceeds stored baseline by >20% (non-race);
  - cold first utterance (no warm-up, prewarm enabled): first-sink-write
    logged and asserted **≤30 ms** host stub; synthetic 30 ms slow-open test
    asserts the stop point includes open delay when prewarm is off and excludes
    it when prewarmed.
  - Keep `TestMTLS_Latency_FirstBegin` (transport/701, 30 ms p99) as the
    transport regression check; do not tighten its stop point.
- The test skips in `-short`; runs in `make test` and is included in the
  acceptance run. If the shared host produces a flaky single-run outlier,
  rerun and record; do not overwrite the failed output.

**Allocation gates:** enforced by §3.2/§3.3 benchmark comparison and explicit
`BenchmarkObserveHotPath`/SSIP benchmarks. Additionally add
`testing.AllocsPerRun` assertions where the path is deterministic and does not
involve subprocesses: SSIP text `ReadCommand` must be 0 allocs; metrics hot-path
observe 0 allocs. Dispatch/E2E alloc gates stay in the benchmark gate because
their fakes/subprocesses allocate.

**Idle-connection RSS budget and 1 MiB buffer fix:**
- Root cause: `internal/server/session.go:244-248` sizes the per-session
  `bufio.Reader` to `srv.maxFrameSize` (default 1 MiB) via
  `internal/config/types.go:68`.
- Required fix (go-engineer): initialize each session reader at
  `min(srv.maxFrameSize, 64 KiB)` (the existing `minReaderBufferSize`) instead
  of `maxFrameSize`, and make the **text** SSIP reader handle lines longer than
  the buffer by accumulating `bufio.ErrBufferFull` fragments up to the
  configured `max_frame_size` (bounded by the same cap; over-cap returns a
  typed error and closes/rejects as the existing over-long-line policy
  decides). Keep `NewReader(br)` semantics for existing tests; add a
  session-used constructor with the max-line cap (e.g.
  `ssip.NewReaderLimited`), or equivalent internal handling. The binary framed
  reader already falls back to a one-shot allocation when a frame exceeds the
  bufio size (`internal/ssip/framing.go:265-305`) and works unchanged. Keep
  `max_frame_size` behavior for both modes, including gorca's >4 KiB SPEAK
  bodies (test a line between 4 KiB and 64 KiB and a frame >64 KiB).
- Budgets:
  - Per-idle-session heap slope (after fix): **≤128 KiB/session** (target
    ~64–80 KiB: 64 KiB reader + writeCh/maps/goroutine slack). Current ~1 MiB
    eager buffer fails this gate.
  - Idle daemon/process baseline with no clients, null sink, stub engines:
    **≤30 MB VmRSS** (SPEC §13 idle target) measured by OS script; with 100
    idle HELLO connections: **≤30 MB + 12.8 MB = 42.8 MB** (≤45 MB rounded).
    The live real stack baseline (48.2 MB daemon + 43.9 MB espeak-ng with a
    real client) is recorded as a separate informational baseline, not this
    gate's target (engine child RSS counts separately).
- Measurement:
  1. **Default-suite unit test** `internal/server/memory_test.go`
     (`TestIdleSessionMemorySlope`): start an in-process server with a temp
     UNIX listener (no daemon, no stub plugin needed for idle sessions), open
     10 idle clients → HELLO → wait; force `runtime.GC()`, read
     `runtime.MemStats`/`runtime/metrics` heap objects; open 60 more idle
     clients, repeat; assert `(heap60 - heap10) / 50 ≤ 128 KiB`. Account for
     GC tolerance by taking the minimum of 3 GC/measure rounds; if a test
     package's baseline is noisy, measure in `cmd/voicegod` where the server
     owns the process. This test must fail on current code (~1 MiB slope).
  2. **OS-level script** `scripts/measure_idle_rss.sh` (run only via
     `/live-test`-style isolation; not in `make gate`): build/copy the daemon
     test binary into `/tmp/user/1000/voicego-test/`, start with a null sink
     and stub engine through the existing guard (`scripts/start_test_daemon.sh`
     rules: recorded pidfile, no prod paths, no kill by name), open 0/10/50/100
     idle HELLO connections from a tiny client, read `/proc/<pid>/status`
     `VmRSS`, print a table and pass/fail against the budgets above; terminate
     only the process group it started. Record conditions and keep raw output
     in `build/bench/runs/`.

### 3.4 Safe run procedure

- Always source the local toolchain
  (`PATH=/www/voicego/.toolchain/go/bin:$PATH`, `GOPATH`, `GOCACHE`,
  `GOTOOLCHAIN=local`) and check `free -g` and `/proc/pressure/memory` before
  heavy runs; if available RAM < 4 GB set `GOMAXPROCS=6`. Run one `go test`/
  `go build` at a time; use `-p 1` for benchmarks.
- All default gates use the stub build, temp sockets under `build/tmp`,
  in-process servers and null/recording sinks. They must not start the test
  daemon or touch ALSA/JACK/snd-aloop or the live desktop.
- Real loopback/audio validation is **only** via `/live-test` with the test
  daemon harness under `/tmp/user/1000/voicego-test/`, its own config/socket/
  pidfile, and `scripts/assert_real_sink.sh`; never point at production paths
  or the production service. Real-tag runs are manual/nightly, not `make gate`.
- On failure: preserve the timestamped `build/bench/runs/<ts>/` directory and
  report path + conditions; rerun into a new directory alongside it. Never
  overwrite failing outputs or move the baseline to hide a failure.

### 3.5 Gate files

- `Makefile` (bench targets, `bench-gate`, `bench-baseline`)
- `scripts/bench_gate.sh`, `scripts/measure_idle_rss.sh`,
  `scripts/README.md`, baseline `docs/reports/bench-baselines/2026-12-19/*`
- `plugins/output/jack2/bench_test.go`
- `cmd/voicegod/perf_gate_test.go`, `cmd/voicegod/integration_perf_test.go`
  (comment/stop point clarification)
- `internal/server/{session.go,memory_test.go}`,
  `internal/ssip/{parser.go,reader_test.go,framing_test.go}`
- `docs/CONFIG.md`, `DESIGN_OBSERVABILITY.md` updates

---

## 4. One-sprint implementation plan

### 4.1 Prioritization

Sprint scope = **Latency truth vertical slice**: (P0) split latency telemetry
and buckets; (P0) prewarm wiring with arbiter failure/cancel fixes; (P0) JACK
benchmark fix + `make bench`/baseline/benchstat gate; (P0) E2E first-sink-write
p99 gate + allocation gates; (P1) shrink the 1 MiB eager session buffer + heap
slope test + isolated RSS script; (P1) optional sink health counters for
underruns/xruns.

Order in the sprint:
1. **go-engineer:** metrics split/buckets/log fields + tests (needed to verify
   prewarm and every latency threshold). In parallel, c-cpp-engineer fixes the
   JACK benchmark and adds sink health accessors; test-engineer writes the
   bench/runner scripts and E2E/RSS tests.
2. **go-engineer:** prewarm wiring + arbiter semantics fixes + config keys.
3. **go-engineer:** 64 KiB session buffer + text long-line handling.
4. **test-engineer:** full bench run + baseline capture + E2E p99/p95 gate +
   RSS script; c-cpp-engineer verifies real-tag compiles for the stats changes;
   test-engineer runs `/live-test` isolated null/loopback checks when assigned.
5. `/gate` (build/test/vet/fmt-check/ctest/real compiles as host allows) and
   `GOMAXPROCS=6 make race`; reviewer round.

Deferred/not in this sprint: automatic re-prewarm after device loss, background
prewarm retry loop, per-module underrun labels, OTel tracing, throughput and
priority-preemption benchmarks (keep as next-sprint after shared-sink ownership
is enforced), real-tag nightly perf job, deeper zero-alloc hot-path work
(remaining dispatch/gRPC allocations are tracked by freeze gates, not fixed
here).

### 4.2 File-level tasks and acceptance thresholds

| Owner | Files / deliverables | Acceptance thresholds / tests |
|---|---|---|
| **go-engineer** | `internal/metrics/{metrics.go,prometheus.go,reporter.go}` (+ tests): `ObserveSynthStart`, `ObserveSynthRPC`, `ObserveSinkHandoff`, `ObserveSinkOpen`, `SinkPrewarmOK/Fail`, `SinkUnderrunsAdd`, new snapshot fields, new bucket set, log fields/overflow. `internal/dispatch/triple.go`: `requestTiming` clocks and observations. | Slow-open test: `synth_start` <10 ms while `sink_open`/`first_chunk`/`sink_handoff` ≥60 ms; write-failure test synth=1/first=0; once-per-segment; `BenchmarkObserveHotPath` 0 allocs and ≤+10% ns/op; all metrics/Prometheus/log tests updated and green under `-race`; 30 ms/50 ms/1.5s bucket labels present. |
| **go-engineer** | `internal/config/{types.go,load.go,validate.go}` (+ tests): `server.sink_prewarm` default true presence-aware, `server.sink_prewarm_rate_hz` default 22050, validation 8000..192000. `cmd/voicegod/main.go` prewarm hook + log + comment cleanup. `internal/dispatch/{arbiter.go,arbiter_control.go}` (+ tests): prewarm-only failure isolation, cancel prune, waiter-priority format, open duration, prewarm metrics; `pkg/api/sink/sink.go` optional `Diagnostics`; arbiter underrun poller if assigned. | Prewarm then SPEAK → Opens=1; prewarm failure does not arm `nextTry`/backoff and next SPEAK opens/succeeds; cancelled prewarm leaves no waiter; shared in-flight open one open; non-stream-configurable skipped in main; shutdown pending returns ErrShutdown; `sink_open` observed once per attempt; config default/validation tests. |
| **go-engineer** | `internal/server/session.go` (reader size ≤64 KiB / `min(maxFrameSize, 64KiB)`), `internal/ssip/parser.go` (fragmented long text line up to maxFrameSize; keep `NewReader` behavior), `internal/ssip` tests for 4KiB–64KiB and >64KiB lines; update docs. | Long text line 63 KiB and >64 KiB accepted up to cap; over-cap rejected; binary frame >64 KiB still works; session heap slope test ≤128 KiB/conn; current 1 MiB slope fails before fix. |
| **c-cpp-engineer** | `plugins/output/jack2/bench_test.go`: fixed `BenchmarkJackWriteToRingbuffer` (pinned/reset, `b.Loop`, comment) ; `plugins/output/alsa/{apisink.go,alsa.go,backend_alsa.go,backend_stub.go}` + `plugins/output/jack2/{apisink.go,jack2.go,monitor.go}`: optional `Diagnostics.Underruns()` cumulative accessors; real-tag compile checks. | JACK full-write bench completes with `-timeout`, 0 allocs/op, ≤100 µs/op (recorded baseline); hot path 0 allocs; ALSA/JACK stub/real-tag compile green; `HookSink`/fake underrun tests via arbiter: delta accounting, no double count, flush on close; `-tags alsa_real,jack_real` compile. |
| **test-engineer** | `cmd/voicegod/perf_gate_test.go`: E2E first-sink-write p99 test (warm 5, ≥200 samples, 701 vs first-Write, cold/prewarmed, slow-open inclusion); update `integration_perf_test.go` comment. `Makefile` bench targets + `scripts/bench_gate.sh` + `scripts/bench_conditions`/baseline dir `docs/reports/bench-baselines/2026-12-19/`; `internal/server/memory_test.go` heap-slope test; `scripts/measure_idle_rss.sh`; `scripts/README.md`. | `make bench` completes within timeout, writes unique run dir with conditions; `make bench-gate` fails on >10% ns/op or any alloc increase; JACK bench completes; E2E p99 ≤5 ms host (≥200 samples) and cold prewarmed ≤30 ms; RSS unit slope ≤128 KiB/conn; isolated script asserts idle ≤30 MB and 100 conns ≤45 MB under `/live-test` guard; no live audio touched in default run. |

Integration/coordination:
- `internal/metrics/metrics_test.go` and `internal/dispatch/metrics_test.go`
  are owned by go-engineer during this sprint; test-engineer adds new files
  (`internal/dispatch/latency_metrics_test.go` if needed) rather than editing
  the same files concurrently.
- `cmd/voicegod/main.go` and `integration_perf_test.go` are separate files;
  go-engineer edits main, test-engineer edits the perf test/comment.
- Baseline capture must be the **last** step after the JACK fix and all
  benchmark-affecting changes land; if the baseline capture fails, keep the
  run directory and rerun alongside it.

### 4.3 Sprint acceptance

- `make gate` passes (host prerequisite limits reported as before);
  `GOMAXPROCS=6 make race` passes.
- `make bench` completes globally within its timeout; `make bench-gate` passes
  against the committed `2026-12-19` baseline; all frozen alloc gates hold.
- `TestPerf_E2EFirstSinkWriteP99` passes ≥200 samples at ≤5 ms p99 (host stub)
  and the slow-open/prewarm test proves the stop point includes sink open only
  when not prewarmed.
- Prewarm tests prove one open, failure isolation and shutdown; config defaults
  documented in `docs/CONFIG.md`.
- `TestIdleSessionMemorySlope` passes after the buffer fix (≤128 KiB/session).
- Metrics tests prove synth-start, sink-open, handoff, first-chunk, total are
  independently observable, buckets include 30/50 ms and 1.5 s, and log/Prometheus
  expose new fields; underrun fake test proves delta accounting.

### 4.4 Risks and open questions

1. **Prewarm default-on side effects:** opening the default audio device at
   boot may claim/suspend the device or wake PipeWire earlier than today.
   Recommended default is `true` (fixes the live 29–35 ms cold-open tail);
   owner can set `sink_prewarm = false` for lazy behavior. If the owner
   prefers conservative default, flip the default and make the live-test enable
   it explicitly; thresholds stay the same.
2. **Prewarm format:** 22050/mono/S16LE matches the observed espeak-ng path but
   is not the native rate of piper/rhvoice; all in-tree sinks are
   StreamConfigurable and resample per utterance, so this is safe, but real
   device behavior at a prewarmed rate on the owner's stack needs `/live-test`
   confirmation. Non-stream-configurable plugins are skipped.
3. **Device loss after prewarm** pays a cold lazy reopen on the next SPEAK;
   automatic re-prewarm is deferred. If a device open fails at boot, the first
   SPEAK's lazy open failure/latency is unchanged (no backoff poisoning added).
4. **Benchmark host noise:** shared powersave host with loadavg ~2–5; absolute
   thresholds are deliberately loose enough only to catch the named defects.
   Statistical release gates need a dedicated runner and conditions metadata;
   fallback parser without benchstat gives no p-values. The baseline is raw
   output, never silently updated.
5. **Bucket relabeling:** adding 100 µs–30 ms and 1.5 s bounds changes existing
   Prometheus histogram `le` series; document in `DESIGN_OBSERVABILITY.md` and
   `CHANGELOG`; dashboards/queries must be updated. Log field additions are
   additive.
6. **Underrun metrics coverage:** ALSA/JACK real counters are not exercised by
   the default stub gate; JACK monitor drains on a 250 ms cadence and arbiter
   polls at 1 s, so the metric has bounded lag; global counter has no
   per-module label. ALSA `-ESTRPIPE` treatment must be decided/documented by
   c-cpp-engineer.
7. **Read-buffer change:** shrinking the eager reader from 1 MiB to 64 KiB
   changes long text-line handling; the fragmented-reader path and cap tests
   are mandatory. The writeCh (cap 512) and other per-session structures remain
   and are included in the 128 KiB slope budget if measurement shows them over.
8. **First-chunk stop point:** 701 remains emitted on the first engine chunk,
   before sink lease/write. The new gate measures first-sink-write, so any
   future decision to move 701 after the write is separate and must update the
   wire docs/tests; this contract only fixes the measurement semantics and
   comments.
9. **E2E p99 test on shared host:** 5 ms p99 threshold is ~7× the baseline
   non-race and ~4.6× race p99; if the CI host is contended, run with `-count=1`
   and preserve/report slow runs rather than hiding them; do not silently relax
   the threshold.
