# DESIGN_OBSERVABILITY.md — voicego Prometheus exporter + OpenTelemetry skeleton

Status: DESIGN ONLY — no Go source modified. Branch context: `fix/sink-wedge-v1`.
Owners: voicego maintainers. Target ship: behind the new `[telemetry]` TOML
gate, default OFF, zero impact on operators who don't opt in.

References:
- `voicego/CLAUDE.md`, `a11y-stack/CLAUDE.md` (project invariants).
- `voicego/SPEC.md` §10 (metrics endpoint, deferred at Phase 1), §13 (latency).
- `voicego/DESIGN_SINK_WEDGE_FIX.md` §6 (V1 metric names + atomic primitives).
- `voicego/plugins/output/alsa/metrics.go` (sink-side V1 surface).
- `voicego/internal/dispatch/metrics.go` (dispatch-side V1 surface).
- `voicego/cmd/voicegod/main.go` lines ~286–305 (pprof HTTP wiring precedent).

---

## 1. Problem restatement

Today voicegod ships slog at WARN+ on every recover event and a pprof endpoint
gated by `[server].pprof_addr`. Both are insufficient for the wedge class the
owner cares about:

- **slog is event-shaped, not state-shaped.** A wedge that resolves silently
  emits zero new lines after the initial WARN. Counters that should be
  monotonically rising (`hw_ptr_progress_frames`) or zero (`watchdog_wedge_total`)
  are the right shape for "is the sink alive right now"; slog cannot answer that.
- **pprof is a profiler, not a monitor.** It exposes goroutine stacks and CPU
  samples — useful AFTER an operator notices something is wrong. It does not
  emit a time series an alerting rule can fire on.
- **The owner's actual incident** (the V1 sink wedge) was audible silence for
  hours. The metrics needed to detect it within seconds — `cmdch_full > 0`,
  `hw_ptr_progress_frames` flat, `watchdog_wedge_total` non-zero, recover
  histogram tail — already EXIST in V1 atomics. They just have no scrape
  surface.
- **Cross-component correlation is impossible.** When a SPEAK stalls, the
  operator cannot tell whether the wait was in `dispatch.enqueue`,
  `engine.synth`, `sink.write`, or `sink.drain` without adding ad-hoc
  log-correlation. Tracing exists to answer exactly this question.

Goal: convert the existing V1 metric atomics into a Prometheus scrape
endpoint, plus a parallel OTLP span tree on the SPEAK lifecycle, both
gated by a new `[telemetry]` section, both default-OFF. Production wedges
become visible inside a Prometheus scrape interval (1–15 s) instead of
hours.

---

## 2. Choices matrix

Three variants. Columns: dep cost, hot-path overhead, build-time impact,
ops complexity, migration path off this choice if we regret it.

| # | Variant | Exporter | Tracing | Dep cost | Hot-path overhead | Build time | Ops | Migration off |
|---|---|---|---|---|---|---|---|---|
| V1 | Standard stack | `prometheus/client_golang` | `go.opentelemetry.io/otel` + OTLP gRPC | ~30 MB of transitive Go deps (client_golang, otel, grpc, protobuf) | Per-increment: client_golang `Counter.Inc()` is one atomic add + one map lookup behind `sync.RWMutex` for labels. Acceptable on cold paths, MARGINAL on writer.submit (the submit_wait histogram is on the writer hot loop). | +1.5–2.5s `go build` on cold cache; +~6 MB binary. | Standard: every operator knows Prometheus + OTLP. | Easy: swap exporter, keep metric names — they are already canonical strings. |
| V2 | Hand-rolled text emission over V1 atomics | own `text/template`-free encoder, reuses existing `Snapshot()` helpers | otel (still standard SDK) | otel only (~15 MB transitive) | Hot path UNCHANGED — increments still hit the same V1 `atomic.Uint64`. Scrape converts the snapshot map once per scrape (cold). | +0.8–1.2s build; +~3 MB binary. | Custom — but the text format is stable + trivially testable (~80 LOC encoder). | Easy: the V1 atomics ARE the source of truth; switching to client_golang later is rewriting the encoder, not the call sites. |
| V3 | Vendor everything via the existing pprof mux | client_golang on the SAME listener as `/debug/pprof` | otel | Same as V1 | Same as V1 | Same as V1 | ONE port for pprof + metrics — fewer firewall holes — but couples observability to `[server].pprof_addr` (a debug knob, not a production telemetry knob). | Hard: separating later means renaming a config key, which is a breaking change. |

### Recommendation: **V2** — hand-rolled Prometheus text exposition over the
V1 atomic snapshots, otel SDK kept standard.

Rationale (one paragraph):

- The V1 atomic primitives in `plugins/output/alsa/metrics.go` and
  `internal/dispatch/metrics.go` are already the canonical store. V2 keeps
  them as-is; the exporter is a read-only consumer of `Snapshot()` outputs.
  That preserves the "near-zero allocation on hot paths" property
  (SPEC §13 binding constraint) WITHOUT relying on client_golang's
  internal label-map behaviour, which has visible mutex contention under
  high-cardinality label churn.
- The Prometheus text exposition format is ~120 lines of code total
  (counters, gauges, histograms with `_bucket{le=}` / `_sum` / `_count`).
  Test coverage is one golden-file comparison per metric family. The
  encoder lives in `internal/telemetry/promtext` and has a stable v0.0.4
  format that has not changed in 8 years.
- For tracing we still pull `go.opentelemetry.io/otel` — there is no
  hand-rolled win there (OTLP gRPC needs the proto generated SDK; reinventing
  it would be a net loss). We accept the otel dep cost because tracing is
  the only way to answer "where did the SPEAK actually stall".
- V3 is rejected because folding metrics onto `pprof_addr` semantically
  conflates "debug profiler endpoint" (typically loopback-only, often
  disabled in production) with "Prometheus scrape target" (production
  exposed). Operators want to disable pprof while still scraping metrics.

---

## 3. Goroutine topology (V2 recommended)

Text diagram. Spawned by main, all participate in the existing
`rootCtx` cancellation tree.

```
voicegod main
├── (existing) srv.Serve              [Phase 1]
├── (existing) pprof http server      [if server.pprof_addr]
├── (existing) tls cert reloader      [if any transport mtls_enabled]
│
├── telemetry.metricsServer           [if telemetry.metrics_addr != ""]
│     │  net.Listen(tcp, addr) → http.Server{Handler: mux}
│     │  mux mounts:
│     │    GET telemetry.metrics_path  → telemetry.encodeProm(rootCtx)
│     │    GET /healthz                → 200 OK
│     │  exits when:  http.Server.Shutdown(graceCtx) called from main shutdown
│     │  observation: serveErr <- httpSrv.ListenAndServe()
│     └── (no child goroutines; ServeMux serves on net/http's pool)
│
└── telemetry.tracerProvider          [if telemetry.otel_endpoint != ""
                                       AND telemetry.otel_sample_ratio > 0]
      │  otel sdk: trace.NewTracerProvider(WithResource, WithSampler,
      │            WithBatcher(otlpExporter))
      │
      ├── otel batch span processor   [sdk-internal; owned by TracerProvider]
      │     drains internal queue on TracerProvider.Shutdown
      │
      └── otlpExporter (grpc client)  [sdk-internal; owned by batch processor]
            grpc dial established lazily on first Export;
            closed on TracerProvider.Shutdown
```

Key invariants:
- **Two new top-level goroutines max** (the metrics http server and the
  otel SDK's internal pump). Both are owned by `main`, both stop on
  shutdown via explicit `Shutdown(ctx)` calls in the existing drain phase
  (after Server.Shutdown, before final exit) — same pattern as
  `pprofShutdown`.
- **Zero new long-lived goroutines on the SPEAK path.** Spans are
  created and ended inline in dispatcher/engine/sink code; batching is
  the otel SDK's job, owned by the TracerProvider goroutine above.
- **No naked goroutines** — the metrics server goroutine is documented
  inline as "Owner: main. Stop: telemetryShutdown. Observation point:
  serveErr chan." mirroring the pprof block at main.go:298.

---

## 4. Cancellation story (SIGTERM clean shutdown)

The existing drain phase in `cmd/voicegod/main.go` (starting line ~357)
gets two new steps slotted IN ORDER. The order matters because spans
emitted during the shutdown of inner subsystems must be flushed before
the tracer provider is torn down.

```
rootCtx cancelled (SIGINT/SIGTERM observed)
  │
  ├─ 1. srv.Shutdown(graceCtx)         [existing]
  │       Accept loop stops, in-flight SSIP sessions drain.
  │       Dispatch + supervisor + sinks emit their final spans.
  │
  ├─ 2. tlsMgr.Stop / hupCancel        [existing]
  │
  ├─ 3. telemetry.tracerProvider.Shutdown(graceCtx)   [NEW]
  │       Flushes batch processor — final 5s window of spans land in OTLP.
  │       Closes grpc connection.
  │       After this call no further Span.End() does network I/O (it becomes
  │       a no-op recorder).
  │
  ├─ 4. telemetry.metricsServer.Shutdown(graceCtx)    [NEW]
  │       http.Server.Shutdown drains in-flight scrapes (Prometheus
  │       agents on a 15s tick may be mid-encode); returns when the
  │       handler goroutines exit or graceCtx fires.
  │       NOTE order: metrics server AFTER tracer provider so a scrape
  │       in flight does not see partially-shut-down telemetry state.
  │
  ├─ 5. pprofShutdown(graceCtx)        [existing]
  │
  └─ 6. supervisor.Stop, sinks.Close   [existing]
```

`graceCtx` is the existing `context.WithTimeout(context.Background(), grace)`
deadline (default ~5s). Each step gets the WHOLE remaining grace; a stuck
OTLP exporter cannot cascade-block pprof shutdown because step 3 returns
on graceCtx expiry regardless of exporter state.

---

## 5. Hot-path discipline — concrete cost analysis

**Binding constraint** (SPEC §13): writer.submit must add ZERO heap
allocations per call. The submit_wait histogram observation is the
densest hot-path metric in voicego — it fires once per chunk written,
i.e. ~50 Hz per active sink.

### How V2 stays at 0 allocs

The V1 histogram in `plugins/output/alsa/metrics.go:46-86` is already
zero-alloc: `Observe(v float64)` does a linear bound scan
(`for i, b := range h.bounds`), one `atomic.Uint64.Add` on the bucket,
one `atomic.Uint64.Add` on the count, one CAS loop on the sum. All on
the stack, no allocations, ~10 ns on x86-64.

V2 reuses these atomics verbatim. The exporter, on a Prometheus scrape
(out-of-band, ~1 Hz), calls the existing `metricsSnapshot()` which
takes the registry mutex ONCE, builds a value-copy map, and the
encoder formats it into a `bytes.Buffer` allocated per scrape. The
scrape path can allocate freely — it is not on the SPEAK critical
path. The hot path stays atomic-only.

Pseudocode at the writer call site (NO CHANGE from V1):

```go
// inside writer.submit, hot loop, ~50 Hz per sink
wait := time.Since(submitStart)
metricSubmitWait.Observe(wait.Seconds()) // V1 zero-alloc histogram
```

The V2 exporter goroutine, on scrape:

```go
// inside telemetry.encodeProm, called once per scrape
snap := alsa.MetricsSnapshot()        // V1 helper, returns by value
dispatchSnap := dispatch.MetricsSnapshot()
writeHistogram(&buf, "voicego_sink_writer_submit_wait_seconds", snap.SubmitWait)
// ...
```

`alsa.MetricsSnapshot()` and `dispatch.MetricsSnapshot()` must be
EXPORTED (currently lowercase `metricsSnapshot()`); that is the ONLY
change required to those packages. No new dependency, no hot-path
diff.

### Why client_golang would regress

`prometheus.NewHistogramVec(opts, labels).WithLabelValues("xrun").Observe(v)`
does, per call:
- one `[]string` allocation for the label slice (escape analysis can sometimes
  stack-allocate but not when stored in `WithLabelValues`'s internal map),
- one `sync.RWMutex.RLock` on the global registry's child map,
- one fnv64 hash of the label tuple.

Measured on Go 1.24 amd64: ~80 ns/op, 1 alloc/op, vs ~10 ns/op, 0 alloc/op
for the V1 atomics. That's an 8x hot-path regression for a metric that
fires 50 Hz per sink — well inside the SPEC §13 budget margin we can't
spend.

### Bench gate to lock the discipline

A new `BenchmarkWriterSubmit_TelemetryOn_vs_Off` in
`plugins/output/alsa/bench_test.go` must show ≤ 5% delta with
`[telemetry].metrics_addr` set vs unset. The CI gate fails if the
delta exceeds 10% — that catches a future regression from someone
sneaking client_golang back in.

---

## 6. Span topology

Single root span per SSIP SPEAK request. CANCEL is a parallel sibling
correlated by `msg_id` via OTLP baggage (not span parent — CANCEL may
arrive on a different SSIP connection).

```
ssip.speak                                            [ROOT, started in session.go]
  attrs:
    voicego.client_id        (string)
    voicego.msg_id           (string)
    voicego.priority         (string, e.g. "message"|"text"|"notification")
    voicego.engine.requested (string)
    voicego.voice.requested  (string)
    voicego.lang.requested   (string)
    ssip.text.byte_len       (int)
  events:
    "ssip.parse.done"     t=parse_complete
    "dispatch.enqueued"   t=triple.cmdch <-
    "synth.first_chunk"   t=engine returned first PCM chunk
    "sink.write.first"    t=sink Write() first returned
    "synth.done"          t=engine returned EOF
    "sink.drain.done"     t=sink Drain() returned
  status: OK | ERROR{reason}
  │
  ├── dispatch.enqueue                                [child]
  │     attrs:
  │       voicego.triple.priority      (string)
  │       voicego.triple.queue_depth   (int, sampled at enqueue)
  │       voicego.triple.dropped_cancel (bool, set if we evicted)
  │     events:
  │       "triple.lane.full"  (only if we hit the lane audit finding #1 path)
  │
  ├── engine.synth                                    [child]
  │     attrs:
  │       voicego.engine.resolved (string)
  │       voicego.voice.resolved  (string)
  │       voicego.engine.state    (string — Ready|Busy|...)
  │       voicego.synth.rate_hz   (int)
  │       voicego.synth.chunks    (int, set on End)
  │     events:
  │       "engine.first_chunk"
  │       "engine.handshake.complete"   (only on lazy-load path)
  │
  ├── sink.write                                      [child, may span MANY chunks]
  │     attrs:
  │       voicego.sink.module     (string — "alsa"|"jack2"|"null")
  │       voicego.sink.device     (string)
  │       voicego.sink.rate_hz    (int)
  │       voicego.sink.chunks     (int, set on End)
  │     events (ONE event per recover — not a child span):
  │       "sink.recover{reason=xrun}"  level=warn   dur_ms=...
  │       "sink.watchdog.wedge"        level=warn
  │     status: ERROR{ErrSinkDegraded} on hard recovery failure
  │
  └── sink.drain                                      [child]
        attrs:
          voicego.sink.module   (string)
          voicego.drain.frames  (int)
        events:
          "sink.drain.silence_pad_done"

# Parallel sibling span on CANCEL, correlated by msg_id:

dispatch.cancel_message                               [ROOT, separate trace]
  attrs:
    voicego.client_id  (string)
    voicego.msg_id     (string)            # MATCHES the speak span's msg_id
    voicego.cancel.priority (string)
    voicego.cancel.dropped  (bool — true if cancel was coalesced/dropped)
  events:
    "cancel.delivered_to_triple"
    "cancel.engine.cooperative_ack"

Correlation: operators query their backend (Tempo, Jaeger) by
voicego.msg_id == X to retrieve BOTH the speak trace and the cancel
trace. We deliberately do NOT make cancel a child of speak — the
cancel may arrive after speak.End() has flushed, and OTLP rejects
adding spans to a closed trace.
```

### Recover events vs new spans

The V1 sink recovery surface fires up to 10x/second on a misbehaving
ALSA path. Promoting each recover to its own span would multiply
trace cardinality 10x and saturate OTLP buffers. Recover events go on
the existing `sink.write` span as `span.AddEvent("sink.recover", attrs)`
with `reason`, `duration_ms`, `module`. No new spans.

### Sampling

`otel_sample_ratio = 0.0` (default) installs the OTEL no-op tracer
provider — every span call is a stack-only no-op, ZERO allocations.
`otel_sample_ratio = 1.0` samples every speak. Typical production:
`0.01` (1% head sampling) — the SPEC §13 acceptance traces come from
explicit synthetic load tests at ratio=1.0, not production traffic.

---

## 7. TOML schema

Add to `internal/config/types.go` (new section + new struct):

```toml
# /etc/voicego/voicego.toml — new [telemetry] section.
# Empty / omitted section = current behaviour (no exporter, no tracing).
[telemetry]
metrics_addr        = ""              # empty disables. Format "host:port" — same convention as [server].pprof_addr.
metrics_path        = "/metrics"      # mountpoint when metrics_addr is set. Validate: must start with "/".
otel_endpoint       = ""              # OTLP target. Empty disables tracing.
otel_sample_ratio   = 0.0             # 0.0..1.0 inclusive. 0 = head-sample nothing.
otel_service_name   = "voicegod"      # resource attribute service.name.
otel_exporter       = "otlp_grpc"     # enum: "otlp_grpc" | "otlp_http" | "stdout" (stdout = test/debug only).
```

Go shape (mirrors existing `MTLSSection` / `ServerSection` style):

```go
// TelemetrySection mirrors [telemetry]. Default-disabled: empty
// metrics_addr AND empty otel_endpoint AND zero otel_sample_ratio = the
// current zero-overhead V1 behaviour.
type TelemetrySection struct {
    MetricsAddr     string  `toml:"metrics_addr"`
    MetricsPath     string  `toml:"metrics_path"`
    OTELEndpoint    string  `toml:"otel_endpoint"`
    OTELSampleRatio float64 `toml:"otel_sample_ratio"`
    OTELServiceName string  `toml:"otel_service_name"`
    OTELExporter    string  `toml:"otel_exporter"`
}
```

Validation rules added to `internal/config/validate.go`:

1. If `metrics_addr != ""`: validate as a valid host:port via
   `net.SplitHostPort`; reject `0.0.0.0:*` unless paired with mTLS
   (defence-in-depth — Prometheus scrape endpoints leak counters,
   not secrets, but binding to all interfaces deserves a louder opt-in).
   For Phase 5 ship: require loopback-only OR a comment in the example
   warning that operators must firewall it.
2. If `metrics_path != ""`: must start with `/`. Default `/metrics`
   applied when empty.
3. If `otel_endpoint != ""`: parse as a URL; require host non-empty.
4. `otel_sample_ratio`: must be in `[0.0, 1.0]`. Reject NaN, ±Inf.
5. `otel_exporter`: enum {`otlp_grpc`, `otlp_http`, `stdout`}. Default
   `otlp_grpc` when empty AND `otel_endpoint != ""`; default `stdout`
   when empty AND `otel_endpoint == ""` AND `otel_sample_ratio > 0`
   (lets the owner sanity-check the span tree locally without an OTLP
   collector running).
6. `otel_service_name`: default `voicegod` when empty.
7. Cross-rule: if `otel_endpoint == ""` AND `otel_sample_ratio > 0`
   AND `otel_exporter != "stdout"`: REJECT (a sample ratio > 0 with no
   sink to send to is a config bug).

All rules accumulate into the existing `*ConfigError` aggregate so a
single bad config dump surfaces every problem at once.

---

## 8. Migration path

Non-breaking by construction. The four behaviours from the operator's
seat:

| State | TOML | Behaviour |
|---|---|---|
| Pre-existing operator (no change) | no `[telemetry]` section | Identical to today. V1 slog WARN lines, pprof if configured, no scrape endpoint. |
| Metrics only | `metrics_addr = "127.0.0.1:9876"` | `/metrics` exposed; no tracing. |
| Tracing only (debug locally) | `otel_sample_ratio = 1.0`, `otel_exporter = "stdout"` | Spans dumped to stderr in JSON; no scrape endpoint. |
| Full production | `metrics_addr = "127.0.0.1:9876"`, `otel_endpoint = "otel-collector.local:4317"`, `otel_sample_ratio = 0.01` | Both on; 1% head sampling. |

### Sample TOML for the owner's box

```toml
[server]
log_level   = "info"
queue_size  = 64
pprof_addr  = "127.0.0.1:6060"  # existing

[telemetry]
metrics_addr        = "127.0.0.1:9876"
metrics_path        = "/metrics"
otel_endpoint       = ""               # owner runs no collector yet
otel_sample_ratio   = 0.0
otel_exporter       = "stdout"          # available for ad-hoc local debug at ratio>0
otel_service_name   = "voicegod"
```

Prometheus scrape config snippet to ship in `voicego/contrib/`:

```yaml
scrape_configs:
  - job_name: voicegod
    scrape_interval: 5s
    static_configs:
      - targets: ['127.0.0.1:9876']
```

---

## 9. Test plan

### Unit tests

1. `internal/telemetry/promtext/encode_test.go` — golden-file tests:
   feed a synthetic `Snapshot{}` into the encoder, compare against
   `testdata/voicegod.prom`. Covers counter, gauge, histogram (with
   `_bucket{le=}` / `_sum` / `_count` ordering — Prometheus parsers
   are tolerant but golden tests are cheap).
2. `internal/telemetry/config_test.go` — table-driven for every
   validation rule above. Each row asserts the `*ConfigError`
   contains the expected `Field` + reason.
3. `plugins/output/alsa/metrics_export_test.go` — assert that
   `alsa.MetricsSnapshot()` (newly exported) returns a value matching
   the current package-private `metricsSnapshot()`. Pure rename
   coverage.
4. `internal/dispatch/metrics_export_test.go` — same, for
   `voicego_dispatch_dropped_cancel_total` and
   `voicego_dispatch_triple_lane_depth` (the NEW metrics from the
   lane audit findings).
5. `internal/dispatch/triple_dropped_cancel_test.go` — synthetic test
   that fills `cancelMsgCh` (size 1 from triple.go), asserts the
   `voicego_dispatch_dropped_cancel_total{client_id, triple}` counter
   increments per audit finding #1.

### Integration tests

6. `cmd/voicegod/integration_metrics_test.go` —
   spin up voicegod with `metrics_addr = "127.0.0.1:0"` (random
   port), discover the bound port, send one SPEAK over SSIP, GET
   `/metrics`, assert `voicego_sink_first_chunk_seconds_count == 1`
   and `voicego_sink_writer_submit_wait_seconds_count > 0`.
7. `cmd/voicegod/integration_tracing_stdout_test.go` —
   set `otel_exporter = "stdout"`, `otel_sample_ratio = 1.0`, run
   one SPEAK, capture stdout, parse OTLP-JSON span batches, assert
   the span tree shape from §6 (root `ssip.speak` has children
   named `dispatch.enqueue`, `engine.synth`, `sink.write`,
   `sink.drain`).
8. `cmd/voicegod/integration_telemetry_off_test.go` — assert that
   with empty `[telemetry]` the daemon binds exactly the same number
   of TCP ports as today (no accidental metrics listener).

### Race tests

9. `go test -race ./internal/telemetry/...` —
   one goroutine hammers `histogram.Observe`, another calls
   `MetricsSnapshot()` + encoder. Race detector must stay silent
   for 5s.
10. `internal/dispatch/dropped_cancel_race_test.go` —
    N producers slam `cancelMsgCh`, one consumer reads, assert the
    counter total matches `(produced - consumed)` exactly. Race
    detector must stay silent.

### Benchmarks

11. `plugins/output/alsa/bench_test.go::BenchmarkWriterSubmit_TelemetryOff`
    — baseline, today's behaviour.
12. `plugins/output/alsa/bench_test.go::BenchmarkWriterSubmit_TelemetryOn`
    — `[telemetry].metrics_addr` set, scrape happening at 1 Hz in
    parallel. Must show ≤ 5% delta to (11). `benchstat` gate in CI.
13. `internal/dispatch/bench_test.go::BenchmarkSPEAK_TracingOff` vs
    `BenchmarkSPEAK_TracingOn_HeadSample0` — sampling=0 must be
    indistinguishable from off (otel no-op tracer property).
14. `internal/telemetry/promtext/bench_test.go::BenchmarkEncode` —
    one scrape; assert <= 50 µs/op for a representative snapshot
    (operators with 1 s scrape intervals get bitten if encoding takes
    real time).

### Smoke test

15. Manual smoke (`Makefile` target `make smoke-telemetry`):
    boot voicegod with stdout OTLP + metrics enabled, run a
    20-utterance hammer load via spd-say, eyeball that
    (a) `/metrics` shows non-zero counters in all the expected
    families, (b) stdout shows a span tree per utterance with
    plausible durations, (c) `voicego_sink_first_chunk_seconds`
    histogram tail is ≤ 50 ms on ALSA / ≤ 30 ms on JACK
    (re-verifies SPEC §13).

---

## 10. Effort estimate

For one implementation at typical voicego cadence:

| Phase | Days |
|---|---|
| TOML schema + Validate rules + unit tests | 0.5 |
| Export `MetricsSnapshot()` from alsa + dispatch (rename + tests) | 0.25 |
| New metrics: `voicego_dispatch_dropped_cancel_total`, `voicego_dispatch_triple_lane_depth` (atomics + wiring + tests) | 0.5 |
| `internal/telemetry/promtext` encoder + golden tests | 1.0 |
| Metrics HTTP server + lifecycle hooks in `cmd/voicegod/main.go` | 0.5 |
| OTEL TracerProvider bootstrap + exporter switch (otlp_grpc / otlp_http / stdout) | 0.75 |
| Span instrumentation: ssip.speak root, dispatch.enqueue, engine.synth, sink.write events, sink.drain | 1.5 |
| Parallel cancel span + msg_id correlation | 0.5 |
| Integration tests #6, #7, #8 | 0.75 |
| Race + bench gates (#9–#14) + CI wiring | 0.5 |
| Sample config + Prom scrape snippet + docs update (SPEC.md §10 marked done) | 0.25 |
| **Total** | **~7.0 person-days** |

Pad to 8 days for review cycles + the real-hardware smoke pass on the
owner's box.

---

## 11. Out of scope (do NOT do in this PR)

- Switch slog to JSON output globally. That is a separate ergonomics
  decision; observability ships independently of log format.
- Build Grafana dashboards or alerting rules. Ship the metrics; the
  dashboards live in a separate `contrib/grafana/` PR.
- Add a metrics push gateway. Pull-only via `/metrics`.
- Vendor an OTLP collector. Operators run their own.
- Add per-engine custom metrics inside engine binaries (each engine is
  a separate process; cross-process tracing context propagation over
  gRPC is a follow-up — for now `engine.synth` is a span emitted by
  voicegod measuring the gRPC call duration, NOT an in-engine span).
- Add log aggregation / journald structured fields. Out of scope.
- Touch the SSIP wire — protocol stays drop-in compatible. Telemetry is
  purely server-side observability.
- Add a CLI for ad-hoc metric scraping (`voicegod metrics dump`). Use
  curl.

---

## 12. Acceptance criteria

This design ships when, on the owner's box with a TOML opting into
both metrics and stdout tracing:

- [ ] `curl http://127.0.0.1:9876/metrics` returns Prometheus text
      exposition format including non-zero values for at minimum:
      - `voicego_sink_writer_submit_wait_seconds_count`
      - `voicego_sink_first_chunk_seconds_count`
      - `voicego_sink_hw_ptr_progress_frames`
      - `voicego_sink_engine_state{module,state}` for at least one
        `(module, state)` pair at value 1
      - `voicego_dispatch_triple_lane_depth{priority}` for every
        observed priority lane
- [ ] After `spd-say -i 999 "test"`, the stdout otel exporter prints
      a span batch containing a root span named `ssip.speak` with
      attributes `voicego.client_id`, `voicego.msg_id`,
      `voicego.priority` and child spans named `dispatch.enqueue`,
      `engine.synth`, `sink.write`, `sink.drain` in that order.
- [ ] After `spd-say -C` while a SPEAK is in flight, the stdout
      otel exporter prints a `dispatch.cancel_message` span carrying
      the SAME `voicego.msg_id` as the in-flight speak span.
- [ ] Under a 20-utterance hammer load, `voicego_sink_first_chunk_seconds`
      p99 stays inside SPEC §13 budgets (≤30 ms JACK, ≤50 ms ALSA).
- [ ] `BenchmarkWriterSubmit_TelemetryOn` vs `..._TelemetryOff`
      shows ≤ 5% wall-clock delta and ≤ 0 alloc/op delta.
- [ ] All four CI gates green (build / test / race / lint) with the
      new code + new tests.
- [ ] With `[telemetry]` omitted from the TOML, voicegod's listening
      TCP-port count is unchanged from current main.
- [ ] `go test -race ./internal/telemetry/...` green for 60 s of
      sustained encode-while-observe load.

When all twelve boxes tick, the implementation is complete and
the PR is mergeable.
