# DESIGN_OBSERVABILITY.md — voicego metrics and periodic snapshots

Status: the metrics registry, periodic log snapshots, Prometheus `/metrics`
endpoint, dedicated `[server].metrics_addr` listener with a short exposition
cache (v2.3), synchronously pre-bound `pprof_addr`/`metrics_addr` endpoints,
structured text/JSON logging with debug rate limiting and redaction, optional
size-rotated `[server].log_file` logging, and the engine logging environment
contract with stderr relay/attribution are **implemented** (see below).
OpenTelemetry tracing and per-sink/per-engine metrics are **planned** and are
marked as such in [Planned work](#6-planned-work-not-implemented).

References:
- `internal/metrics/` — `metrics.go` (registry, counters, gauges, histograms),
  `prometheus.go` (text exposition), `reporter.go` (periodic log snapshots),
  `cache.go` (single-flight exposition cache and `/metrics` handler),
  `runtime.go` (build info, Go runtime/RSS samples, pause counters).
- `internal/obshttp/` — synchronous-bind HTTP endpoint lifecycle and timeouts.
- `internal/loglimit/` — bounded per-key DEBUG log limiter.
- `internal/config/` — `types.go`, `load.go`, `validate.go`, `addr.go`
  (`[server]` schema, endpoint address normalization/validation, log
  file/rotation bounds).
- `internal/logfile/` — stdlib-only size-rotating `0600` regular-file writer
  (`<path>`, `<path>.1` … `<path>.<keep>`; symlink/non-regular refusal).
- `cmd/voicegod/` — `main.go` (wiring, reporter lifecycle),
  `observability.go` (early endpoint start, debug mux, wedge provider),
  `logging.go` (`newConfiguredLogger`: stderr or rotating file, text/JSON),
  `engineadapter.go` (engine exclusion adapter).
- `internal/dispatch/` — `dispatch.go`, `triple.go`, `arbiter.go`,
  `arbiter_control.go`, `errors.go`, and `event_source_test.go`.
- `internal/plugin/` — supervisor/plugin lifecycle metrics (`supervisor.go`,
  `plugin.go`), engine logging env contract (`env.go`, `config.go`),
  stderr relay/level parsing (`stderr.go`, `runner.go`),
  `internal/server/server.go`, `session.go`.
- `pkg/sdk/engine/logger.go` — `LoggerFromEnv(component)` engine-side logger
  honoring the env contract before `Serve`; `adapt.go` debug breadcrumbs.
- `docs/CONFIG.md`, `configs/voicego.toml.example`.
- `SPEC.md` §10 (observability) and §13 (latency targets).
- `docs/adr/0002-bounded-priority-queue.md` (queue/preemption metrics),
  `docs/adr/0006-sink-device-events.md` (device loss/diagnostics),
  `docs/adr/0003-plugin-process-lifecycle.md` (engine lifecycle metrics),
  `docs/adr/0012-observability-http-and-logging.md` (v2.3 HTTP endpoints,
  exposition cache, logging hardening and redaction).

---

## 1. Overview

`voicego` records process-local runtime metrics in a small, dependency-free
package, `internal/metrics`. There is no `prometheus/client_golang` or
OpenTelemetry dependency in `go.mod`.

Design constraints:

- **No package-level mutable state.** A `metrics.Registry` is constructed in
  `cmd/voicegod` (`run`) and injected into the components it observes:
  `dispatch.Config.Metrics`, `server.SetMetrics`, the engine router adapter,
  the periodic reporter and both observability HTTP handlers (the dedicated
  `metrics_addr` handler and the legacy `/metrics` alias on `pprof_addr`, which
  share one cache). A nil `*Registry` is a no-op at every call site, so tests
  and tools can omit it.
- **No metrics history or persistence.** The HTTP endpoints render current
  registry state (optionally from the short-lived exposition cache); there is
  no TSDB, background snapshot goroutine, or historical buffer.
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

### `[server].metrics_addr`, `metrics_cache_ms` and `pprof_addr`

The v2.3 endpoint, cache and logging behavior is recorded in ADR-0012
(`docs/adr/0012-observability-http-and-logging.md`).

| Field | Value |
|---|---|
| `metrics_addr` default | `""` (dedicated metrics endpoint disabled) |
| `metrics_cache_ms` default | `1000` when absent (`MetricsCacheMSSet` false); explicit `0` disables caching (still single-flight) |
| `metrics_cache_ms` validation | integer `0..60000`; negative or over-max rejected by `config.Validate` |
| `pprof_addr` default | `""` (debug endpoint disabled) |
| Address parsing | env-expanded during `Load`; trimmed; `host:port` or `:port`; port `0..65535` (`0` allowed, actual bound port logged); empty host/`localhost` normalize to `127.0.0.1`; other hosts must be IP literals (IPv6 bracketed, no zones); invalid values are `Validate` errors on `server.pprof_addr` / `server.metrics_addr` |
| Non-loopback bind | allowed for IP literals (e.g. `0.0.0.0`, `[::]`, LAN IP); logs one WARN per endpoint `voicegod: endpoint exposed beyond loopback` |
| CLI overrides | `-metrics-addr` and `-pprof-addr` flags override the corresponding config value when non-empty (applied before `Validate`); `-lint` validates syntax without binding |

### `[server]` logging: format, destination, rotation and engine relay

| Field | Value |
|---|---|
| `log_format` | `"text"` (default, human-readable `slog` text) or `"json"` (one JSON object per line, `slog.JSONHandler`); other values are rejected by `config.Validate` |
| Pre-config logger | always text at INFO until the root config parses, so startup config errors remain readable |
| `log_level` | `parseLogLevel` accepts `debug`/`info`/`warn`/`warning`/`error` in lowercase or uppercase tokens (mixed case is not matched); unknown values fall back to `info` |
| `log_file` | empty (default) → stderr/journald. Env-expanded path of a rotating regular file; parent directory must exist; open/validation failure is fatal at startup |
| `log_rotate_mb` | rotation threshold in MiB, default `10`, range `1..1024`, presence-aware (explicit `0` rejected); ignored when `log_file` is empty |
| `log_rotate_keep` | rotated files retained (`<log_file>.1` … `.<keep>`), default `5`, range `0..100`, presence-aware (`0` discards the previous active file); ignored when `log_file` is empty |
| Rotation mechanics | `internal/logfile.Writer` appends (`O_APPEND`, mode `0600`, existing file chmod `0600`); before a write would exceed the limit it shifts `.keep-1`→`.keep` … `.1`→`.2`, moves active→`.1`, removes the oldest, and reopens a fresh active file. An empty active file accepts one oversized write before the next write rotates. Rotation failures return a write error but the writer stays bound to a reopened handle when reopen succeeds |
| File security posture | active path and every rotation target must be regular files; symlinks are never followed (`O_NOFOLLOW`, `lstat` checks, `O_NONBLOCK` so a raced FIFO cannot block); parent directories are never created by the daemon |
| DEBUG command breadcrumb | `session: cmd` carries `verb` (known SSIP verb list, otherwise `OTHER`), `line_len`, and for `SET` a known `setting` name (`OTHER` if unknown); argument values, speech text and client names are never logged |
| DEBUG rate limit | `internal/loglimit.Limiter`: per-key first occurrence emitted, next allowed occurrence (default 60 s interval) carries `suppressed=<n>`, key table bounded to 256 entries (oldest evicted), zero work when DEBUG is disabled; used for command breadcrumbs (key `cmd:<verb>`) and catalog fallback lines (key `catalog:<kind>:<engine>`) |
| Other debug lines | `voicegod: SPEAK resolved` logs engine/voice/language metadata and `text_len`, never utterance text; SDK `Adapt` synth breadcrumbs log `text_len`/IDs/durations, never speech text |
| Engine env contract | every spawn strips ambient `VOICEGO_PLUGIN_LOG_LEVEL` / `VOICEGO_PLUGIN_LOG_FORMAT` and appends explicit normalized values from `[server].log_level` / `[server].log_format` (`debug|info|warn|error`, default `info`; `text|json`, default `text`) |
| Engine stderr relay | the supervisor owns the plugin stderr pipe and relays lines into host `slog` with `engine=<name>`; it parses JSON (`level`/`msg`, hclog `@level`/`@message`), `slog` text (`level=…`) and hclog text (`[INFO]` …), treating free-form lines as ERROR on error/fatal/panic, otherwise INFO; host level suppresses DEBUG above debug; each line is capped at 4096 bytes with a `...(truncated)` suffix while draining the rest |
| Engine deduplication | the runner returns an empty EOF `Stderr()` to go-plugin, so go-plugin's internal `logStderr` consumes nothing and lines are emitted exactly once; the relay also drains to EOF and flushes a trailing partial line |
| Engine-side logger | `pkg/sdk/engine.LoggerFromEnv(component)` builds a text/JSON `slog.Logger` from the env vars on the real `os.Stderr` captured before `Serve` (go-plugin redirects `os.Stderr` while serving), falling back to `info`/`text`; shipped engines call it pre-`Serve` and pass it to `WithLogger` |
| Log destination | stderr → journald under systemd by default, or the rotating `log_file`; engine logs land in the same destination and rotate host-side (engines never open/rotate log files) |
| Diagnostic trace env flags | Opt-in `VOICEGO_TRACE_FIRSTCHUNK`, `VOICEGO_TRACE_ORDERING` (daemon, also enabled by `VOICEGO_TRACE_FIRSTCHUNK`) and `VOICEGO_TRACE_PIPER_TEXT` (piper plugin env) are triage aids, not production features: first-chunk trace lines can include the first ~80 bytes of speech text, `VOICEGO_TRACE_PIPER_TEXT` logs the exact request bytes, and ordering traces log per-utterance stage/msg_id breadcrumbs; leave them unset in production and do not rely on the redaction rules above as a privacy guarantee while one is enabled |
| Raw stderr exceptions | Not every line goes through the configured `slog` logger: the pre-config provisional logger, `config.Load` errors (including the frozen legacy `espeakng` FATAL message), log-file open/close failures, `--lint` diagnostics (fixed text logger at INFO on stderr, ignores `log_file`/`log_format`) and unrecovered Go runtime panics still write to raw stderr; go-plugin's `hclog` logger is routed through the host `slog` logger via a level-preserving writer, never directly to `os.Stderr` |

The provisional logger is replaced in `run` immediately after `config.Load`
and CLI observability overrides, before `Validate`: `newConfiguredLogger`
builds either the stderr logger or the rotating-file logger with the parsed
level/format, and every subsequent daemon and relayed engine log uses it. When
`log_file` is set, the file is opened/validated before `Validate` runs and a
failure is a fatal boot error; the closer is deferred to daemon shutdown.

### `[server].sink_prewarm` / `sink_prewarm_rate_hz`

| Field | Value |
|---|---|
| `sink_prewarm` default | `true` when absent (`ServerSection.SinkPrewarmSet` false) |
| Disable | explicit `sink_prewarm = false` restores lazy open |
| `sink_prewarm_rate_hz` default | `22050` when absent or 0 |
| Validation | explicit rate must be in `8000..192000` |

Startup prewarm opens the default engine's resolved sink route (v2.3: an
`"auto"` route tries its candidate chain in order, recording per-attempt
`sink_open`/`sink_opens_*` metrics and setting the sticky choice on the first
success; an explicit route prewarms that one sink exactly as before) at the
default engine's advertised `default_format` (mono S16LE or mono F32LE; both
sinks accept both, ADR-0007 §2.5) with the configured rate in a rootCtx-owned,
panic-recovered goroutine before `Serve`; readiness and `Serve` never wait for
it. Only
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

### Observability HTTP endpoints (v2.3)

Both endpoints are optional and disabled by default. In `run`, immediately
after `config.Validate` and the socket-activation claim (and **before**
`supervisor.New`/`Boot`, so probes work during a slow eager boot),
`startObservabilityEndpoints` normalizes both addresses, creates the shared
`ExpositionCache` from `metrics_cache_ms`, and calls `obshttp.Start` for each
enabled endpoint. `obshttp.Start` calls `net.Listen` **synchronously** before
starting the serving goroutine:

- A successful bind logs INFO `voicegod: metrics listening` or
  `voicegod: pprof listening` with the actual bound `addr` (including the
  resolved port when `:0` was configured).
- A bind failure returns synchronously from `run` (fatal to startup) with
  `server.<field>` and the listen error; endpoints already started in that call
  are shut down first. A non-loopback IP logs one WARN
  `voicegod: endpoint exposed beyond loopback` before binding.
- Both endpoints use fixed HTTP limits: `ReadHeaderTimeout` 5 s, `ReadTimeout`
  5 s, `IdleTimeout` 30 s, `MaxHeaderBytes` 16 KiB. `metrics` sets
  `WriteTimeout` 10 s; `pprof` leaves `WriteTimeout` 0 because CPU/trace
  profiles can run for seconds.
- On shutdown the auxiliary phase logs `voicegod: stopping pprof` /
  `voicegod: stopping metrics` when active and calls `obs.Shutdown(c)`, which
  stops both endpoints with a 2 s per-endpoint timeout (idempotent). A
  shutdown error is logged WARN `voicegod: observability shutdown` and joined
  into the auxiliary phase error (a non-context error is a genuine teardown
  error under the shutdown exit-code contract; a context budget expiry still
  follows the exit-0 grace rule). A deferred early-exit guard also releases
  listeners on startup errors after endpoints were bound.

**Dedicated metrics endpoint (`[server].metrics_addr`).** `MetricsHandler`
serves exactly `/metrics`:

- `GET` returns the cached Prometheus text body with
  `Content-Type: text/plain; version=0.0.4; charset=utf-8`; `HEAD` returns
  headers only and does not trigger a refresh; any other path returns `404`;
  any other method returns `405 Method Not Allowed` with `Allow: GET, HEAD`.
- No `/debug/pprof`, `/debug/wedge`, `/healthz`, gzip or OpenMetrics
  negotiation is served on `metrics_addr`.

**Exposition cache (`metrics_cache_ms`).** `metrics.NewExpositionCache(reg,
ttl)` holds one immutable rendered `[]byte` per entry:

- A hit within the TTL is a lock-free `atomic.Pointer` load; refreshes are
  single-flight. A concurrent scrape when an older body exists returns it
  immediately (stale-while-revalidate) rather than blocking; a first scrape
  with no body waits for the in-flight render (honoring request context).
- `ttl == 0` disables time-based caching (each later scrape re-renders, with
  overlapping first scrapes still single-flight).
- There is no background timer, history, persistence or shutdown
  invalidation; only the current rendered body is retained. The legacy
  `/metrics` alias shares the same cache instance.

**Debug endpoint (`[server].pprof_addr`).** `newDebugMux` serves:

- `/metrics` — the **deprecated** alias for the same cached metrics handler
  (kept for v2.3 compatibility; planned for removal in a later release).
- `/debug/pprof/`, `/debug/pprof/cmdline`, `/debug/pprof/profile`,
  `/debug/pprof/symbol`, `/debug/pprof/trace` — Go pprof handlers.
- `/debug/wedge` — one-shot text snapshot (`streams_in_flight=<n>`,
  `active_triples=<n>`). It reads an `atomic.Pointer` published after the
  dispatcher is constructed; until then it returns `503 not ready` instead of
  blocking an early probe.

The legacy periodic `metrics_interval` reporter remains separate from both
HTTP endpoints; it is not driven by the cache.

---

## 3. Exported metrics

Prometheus names and log fields are emitted from the same `Snapshot()`.

### Counters and gauges

| Prometheus metric | Type | Log key(s) | Meaning |
|---|---|---|---|
| `voicegod_build_info{version,go_version,goos,goarch[,vcs_revision,vcs_modified]}` | gauge (=1) | (Prometheus only; `Snapshot.Build`) | Static build/runtime identity; `version` is `server.Version` (set by `main` via `SetBuildInfo`), VCS labels are included only when `debug.ReadBuildInfo` supplies `vcs.revision` |
| `voicegod_go_goroutines` | gauge | (Prometheus only; `Snapshot.GoGoroutines`) | Current goroutine count, sampled via `runtime/metrics` at `Snapshot` time (cache refresh / periodic snapshot) |
| `voicegod_go_memstats_heap_alloc_bytes` | gauge | (Prometheus only; `Snapshot.GoHeapAllocBytes`) | Allocated heap objects in bytes (`/memory/classes/heap/objects:bytes`), sampled at `Snapshot` time |
| `voicegod_go_gc_cycles_total` | counter | (Prometheus only; `Snapshot.GoGCCyclesTotal`) | Completed GC cycles (`/gc/cycles/total:gc-cycles`), sampled at `Snapshot` time |
| `voicegod_process_resident_memory_bytes` | gauge | (Prometheus only; `Snapshot.ProcessResidentMemoryBytes`) | Process RSS from `/proc/self/statm` on Linux; `0` where unavailable (other OSes/restricted procfs) |
| `voicegod_pause_active` | gauge | (Prometheus only; `Snapshot.PauseActive`) | Number of clients whose dispatch pause gate is currently set; unmatched resumes never make it negative |
| `voicegod_pause_total{action="pause"\|"resume"}` | counter | (Prometheus only; `Snapshot.PauseTotal`) | Successful client pause-gate state transitions; duplicate PAUSE/RESUME calls that do not change state are not counted |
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
| `voicegod_sink_fallbacks_total{from,to}` | counter | (Prometheus only; in `Snapshot.SinkFallbacks`, not the periodic log line) | `"auto"` output-module fallback transitions after an open/acquire failure; labels are loaded sink names (not cancellation/deadline, stuck-sink or format-mismatch errors) |
| `voicegod_sink_opens_total{result="ok"\|"fail"}` | counter | `sink_opens_ok_total`, `sink_opens_fail_total` | Sink open attempts by outcome (dispatch output arbiter, including prewarm attempts) |
| `voicegod_sink_prewarm_total{result="ok"\|"fail"}` | counter | `sink_prewarm_ok_total`, `sink_prewarm_fail_total` | Startup/explicit prewarm outcomes (a prewarm reusing an already-open compatible handle counts `ok`; shutdown/cancellation-aborted prewarms are not counted) |
| `voicegod_sink_underruns_total[ module="<endpoint>",kind="<backend>"]` | counter | `sink_underruns_total` (aggregate only) | Cumulative device underruns/xruns from the active sink's optional `sink.Diagnostics` interface; the unlabeled series is the aggregate (keeps existing scrapes/logs valid) and labeled series break it down by configured output endpoint (`module`) and backend kind (`kind`, e.g. pipewire/alsa/jack2/null), bounded by loaded endpoints/backend kinds. Sampled on the 1 s tick, on release, and once after a handle's Close to include Close-time final drains |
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
  preemption counters, pause-gate active gauge and pause/resume transition
  counters (`PauseClient`/`ResumeClient` and all stop/cancel/disconnect/
  shutdown gate-clear paths via `clientPause.set` transition detection),
  queue-dwell, synth-start/synth-RPC/sink-handoff/first-chunk/total latency,
  audio bytes written, wedge-triggered engine restarts, sink-open outcomes,
  sink-open duration, prewarm outcomes, residual cancels, stuck-module events,
  device-loss/reset events, `"auto"` sink fallback transitions
  (`voicegod_sink_fallbacks_total{from,to}`, also logged at WARN `voicegod:
  output module fallback`), and optional sink underruns from the output
  arbiter (aggregate plus bounded `{module,kind}` series).
- **Observability endpoints** (`cmd/voicegod/observability.go`,
  `internal/obshttp`, `internal/metrics/cache.go`): `SetBuildInfo(server.Version)`
  populates `voicegod_build_info`; every `Snapshot` (including each cache
  refresh) samples the Go runtime and process RSS fields; both HTTP handlers
  share one `ExpositionCache` sized by `metrics_cache_ms`.
- **Build/runtime/process** (`internal/metrics/runtime.go`): build info is
  static at registry construction (version overridden once by `main`);
  runtime gauges use `runtime/metrics` fixed descriptors (no
  `runtime.ReadMemStats` stop-the-world), only at `Snapshot` time; RSS reading
  returns `0` when `/proc/self/statm` is unavailable.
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

The v2.3 catalog additions (`Build`, Go runtime/RSS samples, `PauseActive`/
`PauseTotal`, `SinkFallbacks`) are present in `Snapshot()` and rendered by the
Prometheus exposition, but `LogSnapshot` does not emit them in the periodic
line (the SIGUSR2 metrics text dump is a separate minimal dispatcher/engine
snapshot and does not include them either); use `/metrics` for those series.

---

## 5. Tests

Current coverage lives in:
- `internal/metrics/metrics_test.go` — registry, nil-safe paths, histogram
  buckets/quantiles/overflow, Prometheus exposition and HTTP handler, log
  snapshot fields, reporter lifecycle, zero-alloc hot path.
- `internal/metrics/cache_test.go` — exposition cache TTL expiry, `ttl==0`
  re-render, single-flight first scrape, stale-while-revalidate, cache handler
  methods/paths; `internal/metrics/observability_test.go` — build info,
  runtime gauges, pause counters/transition rules and nil-registry safety;
  `internal/metrics/sink_fallback_test.go` — fallback counter exposition.
- `internal/obshttp/obshttp_test.go` — synchronous bind, actual address log,
  bind-conflict error, idempotent shutdown/rebind and port release.
- `internal/config/observability_config_test.go` — observability defaults
  (`metrics_addr`/`pprof_addr` empty, `log_format` text, cache default),
  env-expanded addresses/explicit cache 0, strict unknown-key rejection,
  `log_format`/`metrics_cache_ms` validation, address validation and
  `NormalizeListenAddr` loopback/non-loopback/invalid cases.
- `internal/config/metrics_interval_test.go` and
  `internal/config/sink_prewarm_test.go` — defaults/presence/validation and
  strict root key checks.
- `internal/dispatch/metrics_test.go`, `latency_clocks_test.go`,
  `prewarm_semantics_test.go`, `underrun_metrics_test.go`,
  `event_source_test.go`, `arbiter_flow_test.go`,
  `pause_metrics_test.go`, `sinkroute_test.go` — dispatcher/triple clock
  boundaries, prewarm failure/cancel/shutdown semantics, underrun delta
  accounting, device-loss/reset metrics, pause transition counting,
  auto-sink routing/fallback metrics and preemption/residual-cancel/stuck
  counters.
- `internal/server/metrics_test.go`, `logging_test.go` — session and request
  counters through the server (SPEAK/CHAR/KEY/SOUND_ICON); command-log
  redaction (no speech text/client names in debug records) and per-key debug
  deduplication.
- `internal/loglimit/loglimit_test.go` — first/suppressed/summary behavior,
  bounded key table, debug-disabled no-work path and concurrent use.
- `internal/logfile/logfile_test.go` — argument/mode validation, symlink and
  non-regular refusal, size rotation and `keep` generations (`0`, `1`, N),
  pre-existing oversized active file, rotation-target safety, concurrent
  writes and write/close errors.
- `internal/plugin/stderr_relay_test.go`, `pkg/sdk/engine/logger_test.go`,
  `internal/plugin/blackbox_contract_test.go` — JSON/text/hclog level parsing
  with `engine=<name>` attribution, DEBUG suppression at info, long-line
  truncation/drain and partial-line flush, `LoggerFromEnv` level/format/
  component/fallback behavior and stderr capture before `Serve`, and explicit
  `VOICEGO_PLUGIN_LOG_LEVEL` / `VOICEGO_PLUGIN_LOG_FORMAT` child env values.
- `cmd/voicegod/logging_config_test.go` — stderr vs file destination, file
  mode `0600`, JSON format into the file, size rotation via
  `newConfiguredLogger`, and symlink `log_file` boot error.
- `cmd/voicegod/observability_test.go` — text/JSON logger, endpoints disabled
  by default, early pprof/metrics start and `/debug/wedge` 503→ready,
  dedicated `/metrics` path/method/content-type, bind-conflict cleaning up
  before engine boot, non-loopback WARN and `-lint` malformed-address
  rejection.
- `cmd/voicegod/metrics_wiring_test.go`, `prewarm_wiring_test.go`,
  `perf_gate_test.go` — debug mux `/metrics` routing and cached-handler
  wiring, reporter lifecycle, prewarm wiring decision (stream-configurable +
  engine-format gating) and the E2E first-sink-write gate (300 samples, p99
  thresholds, cold/prewarmed and 30 ms slow-open stop-point proof; race runs
  relax only the host gate).
- `internal/ssip/limited_reader_test.go`, `internal/server/longline_test.go`,
  `internal/config/databytes_test.go`, `internal/ssip/datalimit_test.go` —
  fragmented long text lines, `max_data_bytes` defaults/validation and
  over-cap rejection.

---

## 6. Planned work (not implemented)

The following are design directions only; none of these exist in the current
tree.

- **OpenTelemetry tracing.** A root `ssip.speak` span with child spans for
  dispatch enqueue, engine synthesis, sink write and sink drain; a parallel
  cancel span correlated by `msg_id`; OTLP/stdout exporters and a sampling
  ratio. No OTel dependency or span instrumentation is present today.
- **Metrics endpoint extras.** No `/healthz`, OpenMetrics negotiation, gzip,
  authentication/TLS, configurable metrics path or per-scrape concurrency
  counters on `metrics_addr`; the legacy `/metrics` alias on `pprof_addr` is
  deprecated and planned for removal in a later release. No time-series
  storage, history buffers, dashboards or alerting rules are bundled; the
  exposition cache holds only the current rendered body (TTL `metrics_cache_ms`,
  default 1000 ms, `0` disables time-based caching).
- **Per-sink and per-module metrics.** There are no per-sink/per-engine label
  dimensions and no sink-side histograms yet: no writer submit-wait latency,
  active sink state gauge, hardware-pointer progress counter or drain latency.
  `voicegod_sink_underruns_total` is exported (unlabeled aggregate plus bounded
  `{module,kind}` series for the configured endpoint ID and backend kind) when
  the active sink implements the optional `pkg/api/sink.Diagnostics`
  interface; the ALSA, JACK and PipeWire plugins implement it, and the
  arbiter samples deltas on the 1 s health tick, on lease release and once
  after a handle's Close so a sink's final Close-time drain (JACK's monitor) is
  included. Endpoint-runtime (`sink.Endpoint` multi-stream) underrun diagnostics
  are a follow-up for ADR-0016 phase 2. Device-loss/reset events are counted
  per module/kind (`voicegod_sink_device_loss_total{module,kind}`); residual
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
- **Logging follow-ups.** Structured log sampling beyond the per-key DEBUG
  limiter, an opt-in speech-text debug env flag, validation of the
  `log_level` enum (currently unknown values fall back to `info` for config
  compatibility) and external log rotation/compression signals (the built-in
  size rotation is in-process; SIGHUP does not reopen or externally rotate
  log files).

## 7. Out of scope

- Building Grafana dashboards or alerting rules (metrics only; dashboards are
  a separate deliverable).
- A push gateway or bundled OTLP collector; metrics are pull-only.
- Per-engine metrics inside engine subprocesses.
- Ad-hoc metric scraping CLIs (use `curl` or Prometheus).
- SSIP wire changes — observability is server-side only.
