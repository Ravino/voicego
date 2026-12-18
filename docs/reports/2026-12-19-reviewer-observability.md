# Adversarial review — observability diff (`feat/observability`)

Date: 2026-12-19. Reviewer: reviewer agent.
Scope: uncommitted working-tree diff on `feat/observability` (metrics package,
config, dispatch, server, `cmd/voicegod`, docs/CONFIG, DESIGN_OBSERVABILITY,
CHANGELOG, example config). Reviewed against `.claude/CLAUDE.md`,
`DESIGN_OBSERVABILITY.md` (current working-tree version), `docs/SPEC_V2.md`
§1.6/§2.1/§10 and `SPEC.md` §10/§13. No code edited; no daemon started.

## Verdict

**No must-fix correctness, race, deadlock, leak or security defects found.**
The core design is sound: the registry is pure atomics over pre-allocated
storage, nil-safe at every call site, the hot paths are allocation-free, the
Prometheus handler is fixed-cardinality and concurrency-safe, config parsing is
presence-aware and strict, and the reporter is joined on shutdown. Two
should-fix metric-accuracy issues and several test-coverage/doc nits remain
before calling the claimed behavior verified.

## Findings

### Should-fix

1. **Queue-depth gauge can transiently go negative (`internal/dispatch/dispatch.go:399-400` vs `internal/dispatch/triple.go:186`).**
   `Enqueue` increments `queueDepth` *after* the channel send, while the worker
   can receive the request from its blocking `select` (`triple.go:214`),
   append it to a lane, pop it, and call `QueueDepthAdd(-1)` before `Enqueue`
   reaches line 400. Concrete scenario: producer enqueues to a waiting idle
   worker; worker wakes, pops, decrements to `-1`; a `/metrics` scrape or the
   60 s reporter snapshot in that window exports
   `voicegod_queue_depth -1`, immediately fixed to `0` when `Enqueue` resumes.
   Final value is balanced, but the documented gauge semantics
   (`DESIGN_OBSERVABILITY.md:118,139`: "+1 on enqueue, -1 on pickup") are
   violated and dashboards/alerts can see a negative/under-counted depth.
   Fix: increment under `d.mu.RLock` *before* the `select`, and decrement on
   the `default`/rejected branch (or use a separate reservation counter).

2. **First-chunk latency boundary is engine chunk arrival (t2), not first audio flushed (t3), and records samples for failed requests (`internal/dispatch/triple.go:884-886`).**
   `ObserveFirstChunk` runs before `openSink` (line 892) and before the first
   successful `s.Write` (line 908). Consequently:
   - Lazy sink open time (up to the 1.5 s `sink_open_timeout_ms` budget; ALSA
     open adds real latency) is excluded. An ALSA device that opens in 200 ms
     yields a 4 ms first-chunk sample for an utterance whose first audible
     sample occurs at ~204 ms; a request whose sink open fails after 1.5 s
     still contributes a fast first-chunk observation with no audio written.
   - It cannot be used to verify the CLAUDE.md "first audio chunk flushed
     ≤ 50 ms" target or the t3 point in `SPEC_V2.md` §10; it corresponds to
     `AudioChunk` chunk 1 in §2.1 (t2).
   `DESIGN_OBSERVABILITY.md:126` and the Prometheus HELP text describe
   "enqueue to first non-empty PCM chunk", so the code matches those words,
   but the metric name/usage invites reading it as audible latency. Fix either
   (a) rename/document explicitly as `first_engine_chunk` / t2−t0 and add a
   separate `first_sink_write` histogram (or measure t3) for the budget, or
   (b) move the observation after first successful `s.Write` and skip
   observation when sink open/write fails. At minimum, document the boundary
   in `docs/CONFIG.md` and `DESIGN_OBSERVABILITY.md`.

3. **Reporter join in shutdown is unbounded (`cmd/voicegod/main.go:417-424,473`).**
   `stopReporter()` cancels the reporter context and blocks on
   `<-reporterDone` with no timeout; `Reporter.Run` synchronously calls
   `LogSnapshot`→`logger.Info` on its final snapshot. If the process's slog
   writer blocks (full stderr pipe, stalled journald/socket sink, slow
   terminal), shutdown hangs indefinitely after `shutdownSupervisor`,
   regardless of `graceCtx`. Every other drain step is bounded by `grace`.
   Fix: bound the wait (e.g. select `<-reporterDone` vs `graceCtx.Done()`), or
   run the final snapshot with a bounded/timeout logger write; keep the
   `defer stopReporter()` for early exit paths.

4. **Tests do not cover several behaviors claimed in `DESIGN_OBSERVABILITY.md` §3/§5 and the brief.**
   Missing/insufficient:
   - **Concurrent snapshot vs observe:** `TestConcurrentUpdates`
     (`internal/metrics/metrics_test.go:408`) only calls `Snapshot()` after
     `wg.Wait()`. The design's own race test (observe + `WritePrometheus` /
     `LogSnapshot` / `Snapshot` concurrently) is absent; the atomics are safe
     by inspection, but `-race` is not exercising the real scrape/reporter
     path.
   - **`cmd/voicegod` wiring:** no tests for reporter start/stop/final
     snapshot, `metrics_interval = "0s"` suppression, `/metrics` mounted on
     the pprof mux, or boot-time `EngineExclusion` counting. Only safe
     non-daemon unit tests were run (full `cmd/voicegod` integration not).
   - **Error classes:** only `ErrorSink` and `ErrorEngineDead` are exercised
     (`internal/dispatch/metrics_test.go:116,153`). No test for
     `ErrorEngineExcluded`/`exclusionTracker` dedupe, `ErrorEngineWedge`,
     `ErrorFormatMismatch`, `ErrorSynthesize`, or panic→`ErrorInternal`.
   - **Hook paths:** queue-depth decrement on `CancelClient`/`cancelInLanes`/
     `drainLanesOnExit`; session-teardown counting of active requests as
     cancelled; `KEY`/`SOUND_ICON` accepted labels (only `SPEAK` and `CHAR`
     in `internal/server/metrics_test.go:86-104`); first-chunk once-per-request
     with sentence segmentation; `HEAD /metrics` and nil-registry handler.
   - **Allocation claim:** no benchmark/alloc assertion; verified here with
     escape analysis only (see Verified OK).

### Nits

- **Exclusion error detail lost (`cmd/voicegod/engineadapter.go:67-71`).**
  `supervisor.EnsureReady` wraps the underlying reason
  (`internal/plugin/plugin.go:172`: `%w: %v`, `ErrEngineExcluded, lastErr`),
  but the adapter returns the bare `dispatch.ErrEngineExcluded`; the worker
  log at `internal/dispatch/triple.go:480` and `OnError` log therefore lose
  `lastErr`. Return `fmt.Errorf("%w: %w", dispatch.ErrEngineExcluded, err)`
  (preserves `errors.Is` and class matching). The adapter comment at
  `engineadapter.go:57-60` also still says excluded errors "pass through".
- **Misleading Prometheus HELP (`internal/metrics/prometheus.go:79-80`).**
  `voicegod_engine_restarts_total` says "triggered by the dispatcher or
  supervisor adapter", but `EngineRestart()` is only called from the
  dispatcher wedge path (`internal/dispatch/triple.go:824`); supervisor crash
  restarts are explicitly not counted yet. Help text and
  `DESIGN_OBSERVABILITY.md:114` should agree on the wedge-only scope (note:
  `DESIGN_OBSERVABILITY.md` is already correct; the HELP string is wrong).
- **Histogram snapshot is not a consistent cut (`internal/metrics/metrics.go:245-269`).**
  `count` is loaded before bucket counts and `sum`; under traffic a scrape can
  emit `_bucket{le="+Inf"} > _count` or `_count=0` with a non-zero bucket.
  Classic Prometheus tolerates this, and the code calls it "consistent-enough",
  but it is worth a sequence lock/two-pass read or an explicit doc note; the
  missing concurrent test would make this visible.
- **Lazy engine excluded in background spawn is not counted until a SPEAK.**
  `engineDirAdapter.KickSpawn` (`cmd/voicegod/engineadapter.go:173`) has no
  metrics hook; a lazy engine excluded by the background spawn triggered by
  `SET OUTPUT_MODULE` is only observed if a later `EnsureReady` fails
  (`engineadapter.go:67-71`). Docs say "boot or first-use"; consider counting
  the state transition in the supervisor adapter/manager.
- **`/metrics` exposure inherits `pprof_addr` (`cmd/voicegod/main.go:340-351`).**
  No new listener is bound and default `pprof_addr=""` exposes nothing, but
  when `pprof_addr` is set non-loopback (no validation/warning exists),
  `/metrics` is also served without auth on that address. Metrics contain no
  text/secrets, and pprof is already more sensitive, but `docs/CONFIG.md`
  should warn that `pprof_addr` must be loopback/firewalled now that it also
  carries `/metrics`.
- **Default `metrics_interval = "60s"` is a behavior change for existing configs**
  (`internal/config/load.go:134-150`, `cmd/voicegod/main.go:405-415`): old
  configs still load and work, but every deployment now starts a reporter and
  emits a ~40-field INFO line per minute where previously it emitted none.
  Docs/CHANGELOG document this and `0s` disables it; flagging as intentional
  product behavior, not a bug.
- **`Server.SetMetrics` (`internal/server/server.go:275-277`) is an unsynchronized
  write**; safe only under the documented "before Serve" contract (main obeys,
  tests obey). A future late call would race `spawnSession`'s read. Consider
  `atomic.Pointer` or documenting as a hard precondition (existing
  `SetEngineDirectory` has the same pattern).
- **Config allows absurdly small positive intervals** (e.g. `"1ms"`): a
  trusted operator typo causes ~1000 snapshot log lines/s and allocation
  churn. Consider a minimum (e.g. 1 s) in `Validate` or document the cost.

## Verified OK

- **Hot path / allocation freedom:** `internal/metrics` uses only
  `sync/atomic` and pre-allocated fixed arrays/slices; `Observe` is a binary
  search + atomic adds + min/max CAS loops; no locks or map lookups in
  counters/gauges/histograms. `go build -gcflags='-m' ./internal/dispatch`
  reports `requestTiming does not escape`; `withErrorClass` allocates only on
  error paths. `Snapshot`/`WritePrometheus`/`LogSnapshot` allocate off the
  request path (per scrape/interval only). The one adjacent lock is the
  pre-existing `session.admissionMu`/`activeMu`; no new lock ordering cycle.
- **Nil-safety:** every `Registry` method checks `r == nil`; `Dispatcher`,
  `sinkCache`, `Server`, `session`, and `routerAdapter` all tolerate nil
  metrics. `go test -race` on server/dispatch with nil metrics passes.
- **Instrumentation accounting:** accepted increments once after successful
  `Enqueue` under `admissionMu` (before any 701/702/703 callback can run);
  completed/cancelled/failed each pass through `takeActive`, so no double
  counting between `OnEnd`/`OnCancel`/`OnError`; session cleanup counts
  remaining active messages once (map cleared under `activeMu`); all
  `safeOnError` call sites in `internal/dispatch` attach an `ErrorClass`
  (`triple.go:284,344,476,480,484,517,606,826,924,954,961,983`); `ErrorClassOf`
  preserves `errors.Is`/`errors.As` via `Unwrap` (dead-engine test passes);
  `CHAR`/`KEY`/`SOUND_ICON` mapping (`session.go:864-872`) uses the uppercased
  verb from `ssip.SplitCommand`; queue rejection counts only `ErrQueueFull`;
  wedge counts restart + `ErrorEngineWedge`; `AudioBytesWritten` only after a
  successful `Write`; total latency observed once per successful request
  (including empty/whitespace) and not for failed/cancelled (matches doc).
- **Prometheus handler (`internal/metrics/prometheus.go`):** correct content
  type (`text/plain; version=0.0.4; charset=utf-8`), GET/HEAD/405+Allow
  handling, cumulative buckets ending in `le="+Inf"`, `_sum`/`_count`, all
  label values are fixed enums (`%q` safe), fixed 15-bucket histograms (no
  unbounded memory/cardinality), concurrent scrapes only read atomics/local
  builder, no new goroutines; mounted only on the existing `pprof_addr` mux
  and shut down by existing `pprofShutdown`. Scrape output small.
- **Reporter/config:** `[server].metrics_interval` is presence-aware
  (`md.IsDefined`), unset→60s, explicit `"0s"` disables periodic and final
  snapshot, empty/malformed strings fail `Load`, negative fails `Validate`
  (`server.metrics_interval`), strict unknown-key decoding still rejects
  typos; existing configs without the key load and validate. Reporter logs one
  INFO `msg="metrics snapshot"` line per interval and a final line on cancel;
  ticker stopped; goroutine joined via `reporterDone`; panic-recovered with
  close deferred; no leak in stress test. The reporter starts after
  `voicegod: ready` and stops after server+dispatcher+supervisor drain.
- **Hard invariant:** no `go.mod` change, no new dependencies, no CGO; only
  stdlib imports in `internal/metrics`; `voicegod` still links no TTS library.
- **Docs:** `DESIGN_OBSERVABILITY.md`, `docs/CONFIG.md`, CHANGELOG and
  `configs/voicego.toml.example` match implemented surface (aside from nits
  above); planned OTel/dedicated-listener/per-sink metrics are clearly marked
  not implemented.

## Commands run

- `go test -race -count=1 ./internal/metrics ./internal/server ./internal/dispatch ./internal/config` — all ok (`1.1s / 3.3s / 7.5s / 1.1s`).
- `go test -race -count=2 ./internal/dispatch ./internal/server ./internal/config` — all ok (`14.1s / 5.7s / 1.2s`).
- `go test -race -count=10 ./internal/metrics` — ok (`1.97s`); reporter/race tests stable.
- `go test -race -count=1 -run '^(TestRun_ValidatesConfigBeforeStartup|TestRun_RejectsUnknownConfigKey|TestLint_|TestBuildListeners_)' ./cmd/voicegod` — ok (`1.64s`).
- `go test -race -run '^$' ./cmd/voicegod` — compiles (all test files), no tests run.
- `go vet ./internal/metrics ./internal/server ./internal/dispatch ./internal/config ./cmd/voicegod` — clean.
- `go build -gcflags='-m' ./internal/dispatch` — `requestTiming`/`timing` do not escape; `classedError` escapes on error paths only.

## Risks / open questions

- Full `cmd/voicegod` integration tests (plugin subprocesses, sockets, shutdown
  paths) were not run per the no-daemon instruction; reporter lifecycle,
  boot-exclusion counting and `/metrics`-on-pprof wiring in `main` are
  unverified end-to-end.
- `DESIGN_OBSERVABILITY.md` was rewritten concurrently during the review; this
  review judged code against its current working-tree content.
- Race-safety of concurrent `Snapshot`/`WritePrometheus` was verified by
  inspection (all shared state atomic/immutable) and absence of timing races in
  existing race tests, not by the missing concurrent-snapshot test.
