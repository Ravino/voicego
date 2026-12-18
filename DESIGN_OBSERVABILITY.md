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
- `internal/dispatch/dispatch.go`, `triple.go`, `sink.go`, `errors.go`.
- `internal/server/server.go`, `session.go`.
- `docs/CONFIG.md`, `configs/voicego.toml.example`.
- `SPEC.md` §10 (observability) and §13 (latency targets).
- `docs/adr/0002-bounded-priority-queue.md` (future queue/preemption metrics).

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
- **Fixed histogram buckets.** All three latency histograms share a fixed
  exponential bucket set, so observations need no per-bucket allocation:
  1 ms, 2.5 ms, 5 ms, 10 ms, 25 ms, 50 ms, 100 ms, 250 ms, 500 ms, 1 s,
  2.5 s, 5 s, 10 s, 30 s, and `+Inf`. Observations are cumulative in
  snapshots; negative durations clamp to zero.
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
| `voicegod_engine_restarts_total` | counter | `engine_restarts_total` | Engine restarts triggered by the dispatcher on a stream `Recv` wedge (`RestartOnWedge`) |
| `voicegod_engine_exclusions_total` | counter | `engine_exclusions_total` | Engines observed in `StateExcluded` (boot or first-use), deduplicated per engine |
| `voicegod_sink_opens_total{result="ok"\|"fail"}` | counter | `sink_opens_ok_total`, `sink_opens_fail_total` | Sink open attempts by outcome (dispatch sink cache) |
| `voicegod_audio_bytes_written_total` | counter | `audio_bytes_written_total` | PCM bytes successfully written to a sink |
| `voicegod_queue_depth` | gauge | `queue_depth` | Requests currently queued across all triple workers |
| `voicegod_queue_rejections_total` | counter | `queue_rejections_total` | `Enqueue` rejections because the target triple queue was full |

### Latency histograms

| Prometheus metric | Log keys | Observation |
|---|---|---|
| `voicegod_request_queue_dwell_seconds` | `queue_dwell_ms_p50`, `p90`, `p99`, `min`, `max`, `queue_dwell_count` | Enqueue to worker pickup, observed when a worker starts processing a request |
| `voicegod_request_first_chunk_seconds` | `first_chunk_ms_p50`, `p90`, `p99`, `min`, `max`, `first_chunk_count` | Enqueue to the first successfully written non-empty PCM chunk (after any lazy sink open, i.e. first audio handed to the sink); recorded at most once per request even when sentence segmentation produces several segments; sink-open failures, cancelled requests and failed writes record no sample |
| `voicegod_request_total_seconds` | `total_ms_p50`, `p90`, `p99`, `min`, `max`, `total_count` | Enqueue to completion, observed on successful completion (including empty/whitespace requests; cancelled/failed requests are not observed) |

Histograms are exported in Prometheus format as `<name>_bucket{le="<seconds>"}`
(cumulative, ending in `le="+Inf"`), `<name>_sum` (seconds) and `<name>_count`.
Log snapshot latencies are in milliseconds.

### Component wiring

- **Server/session** (`internal/server`): session connect/disconnect, accepted
  requests by verb at successful enqueue, `OnEnd` → completed, `OnCancel` and
  session-teardown active messages → cancelled, `OnError` → failed with the
  dispatch error class.
- **Dispatcher** (`internal/dispatch`): queue depth (+1 on enqueue, −1 on
  pickup and on removal/cancel/drain), queue-full rejections, queue-dwell,
  first-chunk (enqueue to first successful sink write) and total latency,
  audio bytes written, wedge-triggered engine restarts, and sink-open outcomes
  from the sink cache.
- **Engine adapter** (`cmd/voicegod/engineadapter.go`): excluded-engine
  observations from boot inspection and `EnsureReady` failures, deduplicated
  with an `exclusionTracker`.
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
  `audio_bytes_written_total`
- `queue_depth`, `queue_rejections_total`
- `queue_dwell_ms_{p50,p90,p99,min,max}`, `queue_dwell_count`
- `first_chunk_ms_{p50,p90,p99,min,max}`, `first_chunk_count`
- `total_ms_{p50,p90,p99,min,max}`, `total_count`

The final shutdown snapshot uses the same format and message.

---

## 5. Tests

Current coverage lives in:
- `internal/metrics/metrics_test.go` — registry, nil-safe paths, histogram
  buckets/quantiles, Prometheus exposition and HTTP handler, log snapshot
  fields, reporter lifecycle.
- `internal/config/metrics_interval_test.go` — default/presence/zero,
  malformed/empty load errors, negative validation, strict root key check.
- `internal/dispatch/metrics_test.go` — dispatcher/triple metric recording.
- `internal/server/metrics_test.go` — session and request counters through the
  server (SPEAK/CHAR/KEY/SOUND_ICON).
- `cmd/voicegod/metrics_wiring_test.go` — debug mux `/metrics` routing and
  reporter start/stop/bounded-stop lifecycle (no daemon started).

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
  underrun/XRUN counters, active sink state gauge, hardware-pointer progress
  counter, drain latency or recovery counters. Only host-side sink open
  outcomes and audio bytes are exported, globally.
- **Full engine lifecycle counters.** `voicegod_engine_restarts_total` counts
  only dispatcher wedge-triggered restarts. Supervisor crash detection,
  backoff respawn attempts, restart-budget exhaustion (`DEAD`) and per-engine
  exclusion reasons are not separately counted or labelled.
- **Queue and backpressure detail.** Only global queue depth and queue-full
  rejections exist. Per-lane/per-triple depth, preemption, per-lane
  cancellation and aging counters from `docs/adr/0002-bounded-priority-queue.md`
  are planned.
- **Metrics server extras.** No `/healthz` endpoint on a metrics listener and
  no configurable metrics path.

## 7. Out of scope

- Building Grafana dashboards or alerting rules (metrics only; dashboards are
  a separate deliverable).
- A push gateway or bundled OTLP collector; metrics are pull-only.
- Per-engine metrics inside engine subprocesses.
- Ad-hoc metric scraping CLIs (use `curl` or Prometheus).
- SSIP wire changes — observability is server-side only.
