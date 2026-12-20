# DESIGN_OBSERVABILITY.md — voicego metrics and periodic snapshots

Status: the metrics registry, periodic log snapshots and Prometheus `/metrics`
endpoint are **implemented** (see below). OpenTelemetry tracing, a dedicated
metrics listener and per-sink/per-engine metrics are **planned** and are marked
as such in [Planned work](#6-planned-work-not-implemented).

References:
- `internal/metrics/` — `metrics.go` (registry, counters, gauges, histograms),
  `prometheus.go` (text exposition), `reporter.go` (periodic log snapshots).
- `internal/config/types.go`, `load.go`, `validate.go` — `[server]` schema and
  validation.
- `cmd/voicegod/main.go`, `cmd/voicegod/engineadapter.go` — wiring, reporter
  lifecycle, `/metrics` handler, engine exclusion adapter.
- `internal/dispatch/` — `dispatch.go`, `triple.go`, `arbiter.go`,
  `arbiter_control.go`, `errors.go`, and `event_source_test.go`.
- `internal/plugin/` — supervisor/plugin lifecycle metrics (`supervisor.go`,
  `plugin.go`); `internal/server/server.go`, `session.go`.
- `docs/CONFIG.md`, `configs/voicego.toml.example`.
- `SPEC.md` §10 (observability) and §13 (latency targets).
- `docs/adr/0002-bounded-priority-queue.md` (queue/preemption metrics),
  `docs/adr/0006-sink-device-events.md` (device loss/diagnostics),
  `docs/adr/0003-plugin-process-lifecycle.md` (engine lifecycle metrics).

---

## 1. Overview

`voicego` records process-local runtime metrics in a small, dependency-free
package, `internal/metrics`. There is no `prometheus/client_golang` or
OpenTelemetry dependency in `go.mod`.

Design constraints:

- **No package-level mutable state.** A `metrics.Registry` is constructed in
  `cmd/voicegod` (`run`) and injected into the components it observes:
  `dispatch.Config.Metrics`, `server.SetMetrics`, the engine router adapter,
  the periodic reporter and the `/metrics` HTTP handler. A nil `*Registry` is a
  no-op at every call site, so tests and tools can omit it.
- **Allocation-free hot paths.** Counter increments, gauge adds and histogram
  observations use only `sync/atomic` operations over pre-allocated fixed-size
  storage: no locks, map lookups or heap allocations. Snapshots and Prometheus
  encoding allocate off the request path.
- **Fixed histogram buckets.** All latency histograms share one fixed bucket
  set, so observations need no per-bucket allocation: 100 µs, 250 µs, 500 µs,
  1 ms, 2.5 ms, 5 ms, 10 ms, 25 ms, 30 ms, 50 ms, 100 ms, 250 ms, 500 ms,
  1 s, 1.5 s, 2.5 s, 5 s, 10 s, 30 s, and `+Inf`. 30 ms is the synth-start
  target, 50 ms the first-chunk target and 1.5 s the default sink-open timeout;
  sub-millisecond bounds resolve local queue-dwell/median samples.
  **Dashboard note:** the added bounds (100 µs–30 ms and 1.5 s) change the
  `le` label series of every histogram compared with the earlier 1 ms–30 s
  set; dashboards/queries keyed on `le` must be updated (pre-1.0, documented).
  Observations are cumulative in snapshots; negative durations clamp to zero.
- **Approximate percentiles.** `HistogramSnapshot.Quantile(q)` returns the
  upper bound of the first bucket whose cumulative count reaches the rank,
  clamped to the observed `[min, max]`; it returns 0 for an empty histogram.
  It is an estimate from bucket boundaries, not exact quantile math.

---

## 2. Configuration and lifecycle

### `[server].metrics_interval`

| Field | Value |
|---|---|
| Default | `"60s"` (`config.DefaultMetricsInterval`) when the key is absent |
| Disable | explicit `"0s"`: no periodic reporter, no final snapshot |
| Parse error | empty string or malformed Go duration fails config load |
| Validation | negative duration is rejected by `config.Validate` at startup |

The key is presence-aware (`ServerSection.MetricsIntervalSet`): an omitted key
selects the 60 s default, while an explicit `"0s"` disables reporting.
`Load` parses the string into `ServerSection.MetricsIntervalDur`.

### `[server].sink_prewarm` / `sink_prewarm_rate_hz`

| Field | Value |
|---|---|
| `sink_prewarm` default | `true` when absent (`ServerSection.SinkPrewarmSet` false) |
| Disable | explicit `sink_prewarm = false` restores lazy open |
| `sink_prewarm_rate_hz` default | `22050` when absent or 0 |
| Validation | explicit rate must be in `8000..192000` |

Startup prewarm opens `[defaults].output_module` at the default engine's
advertised `default_format` (mono S16LE or mono F32LE; both sinks accept both,
ADR-0007 §2.5) with the configured rate in a rootCtx-owned, panic-recovered
goroutine before `Serve`; readiness and `Serve` never wait for it. Only
stream-configurable plugins are prewarmed (the plugin's
`SupportsStreamConfigurable()` method is authoritative; disagreeing
`Info().Caps` metadata is ignored), and only when the default engine's cached
handshake catalog is known and advertises a valid format (`S16LE` or `F32LE`);
lazy or unbooted engines, unknown formats, and non-mono engines skip prewarm
with one INFO log (unknown output module logs WARN; no default module logs
DEBUG) and stay lazy. `EngineInfo` advertises no channel count, so the
contract's mono layout is assumed; because `formatCompatible` pins channel
count and sample encoding, an unused prewarmed handle whose channel
count/encoding cannot serve the first live SPEAK is discarded and reopened
lazily at the chunk format, preserving lazy-open behavior for incompatible
engines. A prewarm-only Open failure logs
WARN, counts `sink_open`/`sink_opens_fail_total` and
`voicegod_sink_prewarm_total{result="fail"}` and does **not** arm the
lazy-open backoff; a prewarm Open that times out consumes the late-open cap
like a lazy timeout (next SPEAK within the 30 s grace fails fast with
"previous open attempt still pending"). A prewarm aborted by shutdown or
context cancellation returns `ErrShutdown`/ctx error to its caller but is not
counted as `result="fail"` (nor as a failed open). The arbiter records all
prewarm metrics and open durations (see §3).

### Reporter lifecycle (`cmd/voicegod/main.go`)

- When `metrics_interval > 0`, `run` starts a `metrics.Reporter` goroutine
  (wrapped in `safego.Recover`) after the daemon logs `voicegod: ready`, and
  logs `voicegod: metrics reporter started` with the interval.
- Every interval, the reporter writes one structured INFO log line with
  `msg="metrics snapshot"` (see §4).
- On cancellation, `Reporter.Run` writes one final snapshot before returning.
  In the shutdown drain phase, `stopReporter()` is called after the server,
  dispatcher and engine supervisor have stopped, so the final line reflects
  the end state. It is also deferred so an earlier return stops the reporter.
- With `"0s"` no reporter goroutine is started and neither periodic nor final
  snapshot lines are emitted.

### `/metrics` on `pprof_addr`

`[server].pprof_addr` still controls the optional debug HTTP server. When it
is non-empty, the same mux now serves:

- `/metrics` — Prometheus text exposition (`Registry.ServeHTTP`), with
  `Content-Type: text/plain; version=0.0.4; charset=utf-8`. `GET` returns the
  body, `HEAD` returns headers only, and other methods receive
  `405 Method Not Allowed` with `Allow: GET, HEAD`.
- `/debug/pprof/*` and `/debug/wedge` — existing debug endpoints.

When `pprof_addr` is empty, both pprof and `/metrics` are disabled. There is no
separate metrics listener and no `metrics_path` setting yet (see §6).

Shutdown of the HTTP server remains driven by the existing `pprofShutdown`
call in the drain phase.

---

## 3. Exported metrics

Prometheus names and log fields are emitted from the same `Snapshot()`.

### Counters and gauges

| Prometheus metric | Type | Log key(s) | Meaning |
|---|---|---|---|
| `voicegod_sessions_connected_total` | counter | `sessions_connected_total` | Client sessions admitted since start |
| `voicegod_sessions_active` | gauge | `sessions_active` | Currently active client sessions |
| `voicegod_requests_accepted_total{verb="SPEAK"\|"CHAR"\|"KEY"\|"SOUND_ICON"}` | counter | `requests_accepted_speak`, `..._char`, `..._key`, `..._sound_icon` | Requests admitted to the dispatcher after `Enqueue` succeeded |
| `voicegod_requests_completed_total` | counter | `requests_completed_total` | Requests that reached `END` (`OnEnd`) |
| `voicegod_requests_cancelled_total` | counter | `requests_cancelled_total` | Requests that ended cancelled, including active messages dropped at session teardown |
| `voicegod_requests_failed_total{class="internal"\|"engine_dead"\|"engine_excluded"\|"engine_wedge"\|"synthesize"\|"sink"\|"format_mismatch"}` | counter | `requests_failed_total`, `requests_failed_<class>_total` | Requests that ended in `OnError`, classified by dispatch error class (unknown errors count as `internal`) |
| `voicegod_engine_state{engine,state}` | gauge (one-hot) | `engine_states` | Current engine lifecycle state (`registered`, `discovered`, `handshaking`, `ready`, `busy`, `crashed`, `restarting`, `dead`, `excluded`); previous state series drop to 0 |
| `voicegod_engine_crashes_total{engine,reason}` | counter | `engine_crashes_total` (sum) | Engine crashes by bounded cause: `exit`, `health`, `wedge`, `spawn` |
| `voicegod_engine_restart_attempts_total{engine}` | counter | (not in snapshot) | Restarts scheduled (`CRASHED → RESTARTING`) by the supervisor |
| `voicegod_engine_restarts_total[ engine="<name>"]` | counter | `engine_restarts_total` | Engine restarts reaching READY after a crash; the unlabeled `voicegod_engine_restarts_total` is derived as the exact sum of the per-engine series (keeps existing scrapes valid) |
| `voicegod_engine_restart_triggers_total` | counter | `engine_restart_triggers_total` | Dispatcher wedge signals requesting an engine restart (may coalesce with an in-flight crash or target an already-dead engine; not a successful restart count) |
| `voicegod_engine_dead{engine}` | gauge | `engine_dead_count` (count) | 1 when an engine is terminal `DEAD`; 0 on READY/RESTARTING/shutdown |
| `voicegod_engine_kill_abandoned_total{engine}` | counter | (not in snapshot) | Bounded `Kill` wait timed out and a process-group SIGKILL was issued (the plugin runtime dir is left for the next startup reap) |
| `voicegod_engine_exclusions_total` | counter | `engine_exclusions_total` | Engines observed in `StateExcluded` (boot or first-use), deduplicated per engine |
| `voicegod_sink_device_loss_total{module,kind}` | counter | `sink_device_loss_total` (sum) | Asynchronous sink `EventSource` device events by module and fixed kind (`lost`, `reset`) |
| `voicegod_sink_opens_total{result="ok"\|"fail"}` | counter | `sink_opens_ok_total`, `sink_opens_fail_total` | Sink open attempts by outcome (dispatch output arbiter, including prewarm attempts) |
| `voicegod_sink_prewarm_total{result="ok"\|"fail"}` | counter | `sink_prewarm_ok_total`, `sink_prewarm_fail_total` | Startup/explicit prewarm outcomes (a prewarm reusing an already-open compatible handle counts `ok`; shutdown/cancellation-aborted prewarms are not counted) |
| `voicegod_sink_underruns_total` | counter | `sink_underruns_total` | Cumulative device underruns/xruns from the active sink's optional `sink.Diagnostics` interface (global across modules; sampled on the 1 s tick, on release, and once after a handle's Close to include Close-time final drains) |
| `voicegod_sink_residual_cancels_total` | counter | `sink_residual_cancels_total` | Residual `sink.Cancel` calls issued by an output arbiter (preemption/cancel/teardown before the next lease's first `Write`) |
| `voicegod_sink_stuck_events_total` | counter | `sink_stuck_events_total` | Output modules marked stuck after a device operation ignored cancellation |
| `voicegod_preemptions_queued_total` | counter | `preemptions_queued_total` | Queued requests removed by priority preemption (per-triple and device-lease preemption) |
| `voicegod_preemptions_active_total` | counter | `preemptions_active_total` | Active requests cancelled by priority preemption (per-triple and device-lease preemption) |
| `voicegod_audio_bytes_written_total` | counter | `audio_bytes_written_total` | PCM bytes successfully written to a sink |
| `voicegod_queue_depth` | gauge | `queue_depth` | Requests currently queued across all triple workers |
| `voicegod_queue_rejections_total` | counter | `queue_rejections_total` | `Enqueue` rejections because the target triple queue was full |

### Latency histograms

All histograms share the fixed bucket set described in §1 and emit log keys
`<prefix>_ms_{p50,p90,p99,min,max,sum,overflow}` plus `<prefix>_count`.
`overflow` is the observation count above the largest finite bucket.

| Prometheus metric | Log prefix | Observation |
|---|---|---|
| `voicegod_request_queue_dwell_seconds` | `queue_dwell` | Enqueue (`t0`) to worker pickup, observed when a worker starts processing a request |
| `voicegod_request_synth_start_seconds` | `synth_start` | `t0` to arrival of the first non-empty engine PCM chunk; at most once per request even with segmentation; recorded even if the sink later fails or the request is cancelled after PCM arrival; no sample for empty utterances or cancel-before-PCM |
| `voicegod_request_synth_rpc_seconds` | `synth_rpc` | Just before the `Synthesize` call of the segment that produces the first PCM → that first PCM arrival; once per request alongside `synth_start` |
| `voicegod_engine_restart_backoff_seconds` | `engine_restart_backoff` | Backoff duration observed before each scheduled restart attempt (supervisor `CRASHED → RESTARTING`) |
| `voicegod_sink_open_seconds` | `sink_open` | One per `Open` attempt in the output arbiter (including prewarm): start of `Open` → result, error or timeout; timeout records the timeout duration; a late completion is not observed again |
| `voicegod_request_sink_handoff_seconds` | `sink_handoff` | First non-empty PCM arrival → first successful `lease.Write` return (lease queue wait + lazy sink open + write handoff); at most once per request; no sample on open/write failure or cancel before write |
| `voicegod_request_first_chunk_seconds` | `first_chunk` | `t0` to the first successful non-empty `lease.Write` return; at most once per request; sink-open/write failures and cancel before write record no sample. This is the real first-audio-handoff stop point; production `701 BEGIN` fires earlier on first engine PCM |
| `voicegod_request_total_seconds` | `total` | `t0` to completion, observed on successful completion (including empty/whitespace requests; cancelled/failed requests are not observed) |

Histograms are exported in Prometheus format as `<name>_bucket{le="<seconds>"}`
(cumulative, ending in `le="+Inf"`), `<name>_sum` (seconds) and `<name>_count`.
Log snapshot latencies are in milliseconds. Quantile values are bucket
estimates (upper bound clamped to `[min,max]`), not exact quantile math.

### Component wiring

- **Server/session** (`internal/server`): session connect/disconnect, accepted
  requests by verb at successful enqueue, `OnEnd` → completed, `OnCancel` and
  session-teardown active messages → cancelled, `OnError` → failed with the
  dispatch error class.
- **Dispatcher** (`internal/dispatch`): queue depth (+1 on enqueue, −1 on
  pickup and on removal/cancel/drain), queue-full rejections, queued/active
  preemption counters, queue-dwell, synth-start/synth-RPC/sink-handoff/
  first-chunk/total latency, audio bytes written, wedge-triggered engine
  restarts, and sink-open outcomes, sink-open duration, prewarm outcomes,
  residual cancels, stuck-module events, device-loss/reset events and optional
  sink underruns from the output arbiter.
- **Engine adapter** (`cmd/voicegod/engineadapter.go`): excluded-engine
  observations from boot inspection and `EnsureReady` failures, deduplicated
  with an `exclusionTracker`.
- **Engine supervisor** (`internal/plugin`): per-engine state gauge
  (one-hot), crash causes, restart attempts, successful restarts (also the
  global sum), `engine_dead` gauge, kill-abandoned counter and the restart
  backoff histogram. Labels are bounded (configured engine names + fixed
  cause/kind enums) and updated off the audio hot path.
- **Output arbiter** (`internal/dispatch/arbiter*.go`): asynchronous sink
  `EventSource` events (`DeviceLost` / `DeviceReset`) increment
  `voicegod_sink_device_loss_total{module,kind}` and mark the handle broken so
  the next lease reopens a fresh handle.
- **Error classification** (`internal/dispatch/errors.go`): errors returned to
  `EventSink.OnError` carry an optional `metrics.ErrorClass`; `ErrorClassOf`
  defaults unclassified errors to `internal`.

---

## 4. Periodic snapshot log line

Each snapshot is one `slog` INFO record with message `metrics snapshot`. The
fields are flat key/value pairs (cumulative since process start):

- `sessions_connected_total`, `sessions_active`
- `requests_accepted_speak`, `requests_accepted_char`,
  `requests_accepted_key`, `requests_accepted_sound_icon`
- `requests_completed_total`, `requests_cancelled_total`,
  `requests_failed_total`
- `requests_failed_internal_total`, `requests_failed_engine_dead_total`,
  `requests_failed_engine_excluded_total`, `requests_failed_engine_wedge_total`,
  `requests_failed_synthesize_total`, `requests_failed_sink_total`,
  `requests_failed_format_mismatch_total`
- `engine_restarts_total`, `engine_exclusions_total`
- `sink_opens_ok_total`, `sink_opens_fail_total`,
  `sink_prewarm_ok_total`, `sink_prewarm_fail_total`,
  `sink_underruns_total`, `audio_bytes_written_total`
- `queue_depth`, `queue_rejections_total`
- For each of `queue_dwell`, `synth_start`, `synth_rpc`, `sink_open`,
  `sink_handoff`, `first_chunk`, `total`:
  `<prefix>_ms_{p50,p90,p99,min,max,sum,overflow}` and `<prefix>_count`

Bucket arrays are not logged (Prometheus `/metrics` remains the bucket
source).

The final shutdown snapshot uses the same format and message.

---

## 5. Tests

Current coverage lives in:
- `internal/metrics/metrics_test.go` — registry, nil-safe paths, histogram
  buckets/quantiles/overflow, Prometheus exposition and HTTP handler, log
  snapshot fields, reporter lifecycle, zero-alloc hot path.
- `internal/config/metrics_interval_test.go` and
  `internal/config/sink_prewarm_test.go` — defaults/presence/validation and
  strict root key checks.
- `internal/dispatch/metrics_test.go`, `latency_clocks_test.go`,
  `prewarm_semantics_test.go`, `underrun_metrics_test.go`,
  `event_source_test.go`, `arbiter_flow_test.go` — dispatcher/triple clock
  boundaries, prewarm failure/cancel/shutdown semantics, underrun delta
  accounting, device-loss/reset metrics and preemption/residual-cancel/stuck
  counters.
- `internal/server/metrics_test.go` — session and request counters through the
  server (SPEAK/CHAR/KEY/SOUND_ICON).
- `cmd/voicegod/metrics_wiring_test.go`, `prewarm_wiring_test.go`,
  `perf_gate_test.go` — debug mux `/metrics` routing, reporter lifecycle,
  prewarm wiring decision (stream-configurable + engine-format gating) and the
  E2E first-sink-write gate (300 samples, p99 thresholds, cold/prewarmed and
  30 ms slow-open stop-point proof; race runs relax only the host gate).
- `internal/ssip/limited_reader_test.go`, `internal/server/longline_test.go` —
  fragmented long text lines and over-cap rejection.

---

## 6. Planned work (not implemented)

The following are design directions only; none of these exist in the current
tree.

- **OpenTelemetry tracing.** A root `ssip.speak` span with child spans for
  dispatch enqueue, engine synthesis, sink write and sink drain; a parallel
  cancel span correlated by `msg_id`; OTLP/stdout exporters and a sampling
  ratio. No OTel dependency or span instrumentation is present today.
- **Dedicated metrics listener and config.** The original design proposed a
  separate `[telemetry]` section (`metrics_addr`, `metrics_path`, OTLP
  settings) so Prometheus scraping could be enabled independently of the
  debug `pprof_addr`. Currently `/metrics` is mounted only on `pprof_addr` at
  the fixed path `/metrics`; decoupling the listener is planned.
- **Per-sink and per-module metrics.** There are no per-sink/per-engine label
  dimensions and no sink-side histograms yet: no writer submit-wait latency,
  per-module underrun/XRUN labels, active sink state gauge, hardware-pointer
  progress counter or drain latency. A global `voicegod_sink_underruns_total`
  counter is exported when the active sink implements the optional
  `pkg/api/sink.Diagnostics` interface; the ALSA and JACK plugins implement it,
  and the arbiter samples deltas on the 1 s health tick, on lease release and
  once after a handle's Close so a sink's final Close-time drain (JACK's
  monitor) is included. Device-loss/reset events are counted per
  module/kind (`voicegod_sink_device_loss_total{module,kind}`); residual
  cancels and stuck-module events are global counters. Host-side sink open
  outcomes, open durations, prewarm outcomes and audio bytes are global.
- **Engine lifecycle counters.** Supervisor crash detection, backoff attempts,
  restart-budget exhaustion (`DEAD`), per-engine restarts and kill-abandoned
  outcomes are now exported (see §3); per-reason exclusion labels and
  per-engine subprocess-internal metrics remain out of scope.
- **Queue and backpressure detail.** Global queue depth, queue-full rejections
  and preemption counters (`voicegod_preemptions_queued_total`,
  `voicegod_preemptions_active_total`) exist. Per-lane/per-triple depth,
  per-lane cancellation and aging/promotion counters from
  `docs/adr/0002-bounded-priority-queue.md` are planned.
- **Metrics server extras.** No `/healthz` endpoint on a metrics listener and
  no configurable metrics path.

## 7. Out of scope

- Building Grafana dashboards or alerting rules (metrics only; dashboards are
  a separate deliverable).
- A push gateway or bundled OTLP collector; metrics are pull-only.
- Per-engine metrics inside engine subprocesses.
- Ad-hoc metric scraping CLIs (use `curl` or Prometheus).
- SSIP wire changes — observability is server-side only.
