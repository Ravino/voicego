# Adversarial review — latency gates, prewarm, telemetry, reader cap

- **Date:** 2026-12-19
- **Reviewer:** reviewer (adversarial round)
- **Baseline:** `main` at `d3d10da`; reviewed the uncommitted working tree on `feat/latency-gates`
- **Contract / docs:** `docs/reports/2026-12-19-perfengineer-latency-gates-contract.md`,
  `DESIGN_OBSERVABILITY.md`, `docs/CONFIG.md`
- **Tree note:** the worktree was being modified concurrently during review
  (`Makefile`, `scripts/bench_gate.sh`, `scripts/bench_conditions.sh` appeared
  after the review started; their review is out of scope). SHA-256 hashes of the
  seven core files below were verified unchanged from first read to last check:
  `internal/dispatch/arbiter.go`, `arbiter_control.go`, `triple.go`,
  `internal/metrics/metrics.go`, `internal/ssip/parser.go`,
  `internal/server/session.go`, `cmd/voicegod/main.go`.
  Contract P1 items `internal/server/memory_test.go`,
  `scripts/measure_idle_rss.sh` and `docs/reports/bench-baselines/2026-12-19/`
  were not present in the tree at review time and are not assessed here.

## Verdict

**Conditional pass — one must-fix** (default-on prewarm pins mono S16LE and
causes a first-SPEAK format mismatch for engines emitting non-mono or F32LE
chunks), plus should-fix items in prewarm observability, JACK final-drain
reporting, one timing-sensitive test, and docs. The core mechanisms —
prewarm failure isolation/no-backoff, cancelled-waiter pruning, live-waiter
format priority, split latency clocks, Prometheus/log exposure, 64 KiB session
reader with fragmented text lines, JACK benchmark fix, and E2E stop-point gate
— read correctly and passed targeted `-race` runs.

## Must-fix

### M1. Prewarm format pin breaks stereo / F32LE engine chunks on first SPEAK

- **Files:** `cmd/voicegod/main.go:87-91`, `internal/dispatch/arbiter_control.go:1315-1319`,
  `cmd/voicegod/main.go:92-94`.
- **What happens:** `sinkPrewarmPlan` hardcodes
  `PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: FormatS16LE}` and only
  gates on `SupportsStreamConfigurable()`. `formatCompatible` accepts a
  different sample **rate** for a StreamConfigurable sink, but still requires
  `openFormat.Channels == req.Channels && openFormat.SampleFormat == req.SampleFormat`.
- **Concrete failure:** an engine whose chunks carry `channels = 2` or
  `format = f32le` (both are legal per `AudioChunk` / `chunkFormat` in
  `internal/dispatch/synth_grpc.go:41-60` and can be configured on
  `voicego-engine-stub`) is used with the default `null` sink (format-agnostic)
  or ALSA (accepts 1–2 channels). Without prewarm, the sink opens lazily in the
  first chunk's format and SPEAK succeeds. With the new default
  `sink_prewarm = true`, prewarm opens the handle as 22050/mono/S16LE at boot;
  the first SPEAK's `Acquire` returns `errFormatMismatchInternal` → text session
  gets a terminal 703 / binary 502, even though the sink could have served it.
- **Scope:** the three in-tree native engines (espeak-ng, rhvoice, piper) report
  S16LE and current engines emit mono, so they are unaffected. Stub-engine
  configurations, external engine plugins and future multi-channel/F32LE
  engines are affected. Since prewarm is default-on, this is a behavioral
  regression for a supported wire format, not an opt-in trade-off.
- **Fix direction (needs a small decision):** either gate prewarm on the
  default engine's advertised/known output channels+format (skip or wait for
  the first SPEAK if not mono S16LE; a lazy/unknown catalog is a skip), or
  extend the StreamConfigurable contract/`formatCompatible` to allow per-chunk
  channel/encoding conversion where the sink supports it. Add a test that
  prewarms at mono S16LE then SPEAKs a stereo or F32LE chunk.

## Should-fix

### S1. Prewarm cancelled by shutdown can be counted as `result="fail"`

- **Files:** `internal/dispatch/arbiter_control.go:936-963` (`replyPrewarm`,
  `settlePrewarm`), `:164-166` (`handlePrewarm` closing), `:363` (`handleClose`).
- **Scenario:** when the arbiter is closed via `Dispatcher.Shutdown` while the
  prewarm caller's context is still live (e.g., serve/listener error path; the
  signal path cancels `rootCtx` and is skipped by the `ctx.Err() != nil` check),
  `settlePrewarms(ErrShutdown)` / `replyPrewarm(pw, ErrShutdown)` increments
  `SinkPrewarmFail`. A clean operational shutdown therefore reports a prewarm
  failure in the final metrics snapshot, inconsistent with cancellation via
  context (which is not counted and prunes silently).
- **Fix:** suppress `SinkPrewarmFail` for `ErrShutdown`/`context.Canceled`
  (count only real open/format/device outcomes), or document that aborted
  prewarms count as failures.

### S2. JACK final monitor drain is lost from `voicegod_sink_underruns_total`

- **Files:** `internal/dispatch/arbiter_control.go:1191-1200`
  (`scheduleHandleClose` samples before queueing `Close`), `:1284-1286`
  (`finalizeClose` samples after `handle` is already nil),
  `plugins/output/jack2/monitor.go:67-79` (final drain runs inside
  `Close` → monitor cancel).
- **Scenario:** JACK underruns occur between the last 250 ms periodic tick and
  handle close (device-loss close or daemon shutdown). `scheduleHandleClose`
  samples `m.total` before `Close`; `Close` then cancels the monitor, whose
  `ctx.Done` branch drains the remaining C counter into `m.total`, but the
  arbiter has already detached the handle and resets `lastUnderruns`. The
  delta is logged WARN (`phase=shutdown`) but never added to
  `voicegod_sink_underruns_total` (final shutdown snapshot under-reports).
- **Fix:** sample the dropped plugin's `Diagnostics` once after the close op
  completes (e.g., carry it in the `onClose` callback) before discarding it,
  or have the arbiter flush after Close on the finalize path.

### S3. `sinkPrewarmPlan` gates on the conjunction of two capability sources

- **File:** `cmd/voicegod/main.go:92-94`.
- **Scenario:** `!plugin.SupportsStreamConfigurable() && !plugin.Info().Caps.StreamConfigurable`
  skips only when **both** say non-configurable. A plugin whose method returns
  false but whose `Info().Caps.StreamConfigurable` is true (stale/inconsistent
  metadata; the arbiter trusts the method in `finishOpen` at
  `arbiter_control.go:1058`) is prewarmed anyway, enabling M1's mismatch via
  rate. Contract §1.2 says prewarm only when the plugin reports
  `SupportsStreamConfigurable() == true`.
- **Fix:** require `SupportsStreamConfigurable()` (or `!A || !B` if both must
  agree); add a test with conflicting method/Info.

### S4. `TestPrewarmShutdownPendingBounded` races its own 100 ms open timeout

- **File:** `internal/dispatch/prewarm_semantics_test.go:297-327` (timeout set
  at `:301`, assertion at `:319-325`).
- **Scenario:** the test sets `openTimeout = 100ms` and starts a blocked
  `PrewarmSink`, then calls `Shutdown`. If scheduling delay lets
  `handleOpenTimeout` run before `handleClose`, `finishOpen`/timeout settles the
  prewarm with a wrapped `context.DeadlineExceeded`; the test accepts only
  `ErrShutdown`/`context.Canceled` and fails. On a loaded shared CI host the
  gap between `waitFor(openCalls>=1)` and `Shutdown` can plausibly exceed
  100 ms.
- **Fix:** accept `context.DeadlineExceeded` (and assert it is a prewarm-only
  failure with no backoff), or synchronize on the arbiter state, or raise the
  timeout while asserting a bounded return.

### S5. Documentation and changelog drift

- `DESIGN_OBSERVABILITY.md:261-262` still says "ALSA/JACK implementations are
  additive follow-ups", contradicting the accessors added in
  `plugins/output/alsa/apisink.go:155-164` and
  `plugins/output/jack2/apisink.go:170-180`.
- `docs/CONFIG.md:93-94` says the pending prewarm "goroutine is joined by the
  dispatcher close path". The dispatcher closes the arbiter (which unblocks
  `PrewarmSink`), but main never joins the `prewarmSink` goroutine; it exits on
  its own after the arbiter closes. The phase-1 contract only requires the
  pending call to return bounded, which is tested.
- `DESIGN_OBSERVABILITY.md:232-238` lists `cmd/voicegod/perf_gate_test.go`
  twice.
- `CHANGELOG.md` was not updated (contract §2.2 asks to call out the histogram
  bucket relabeling / new metrics / prewarm / reader cap). Likely tech-writer
  work, but currently absent.
- `docs/CONFIG.md:90` / DESIGN §1.5 say the first SPEAK attempts its own lazy
  open after a boot prewarm failure. This is true for an Open that returns an
  error, but for a boot prewarm **timeout** the late-open cap
  (`arbiter_control.go:1110-1119` increments `lateOpens`, `openBlockedError`
  `:773-777` blocks opens for the 30 s grace) makes the next SPEAK fail fast
  with "previous open attempt still pending". This matches contract §1.4
  ("preserving the existing late-open cap") and matches what a lazy timeout
  would do, but the two contract sections should be reconciled in the wording.

## Nit

- **N1. `synth_start` includes 701 event delivery.** In
  `internal/dispatch/triple.go:1147-1164`, `safeOnBegin` runs before
  `now := time.Now()` is taken for `synth_start`. If the session event channel
  is momentarily full, `synth_start` absorbs event-delivery time rather than
  stopping at PCM arrival. Move the timestamp (and `firstPCMObserved`) ahead of
  `safeOnBegin`, or document the boundary. Also `requestTiming.synthObserved`
  (`triple.go:500-508`) is set but never read.
- **N2. `readRawLine` allocation order.** `internal/ssip/parser.go:75` allocates
  `make([]byte, 0, len(line)+64)` before checking `len(line) > maxLine+2`; with
  the 64 KiB session reader this is bounded to 64 KiB, so harmless in
  production, but an early length check is cheaper and avoids a large temporary
  if a caller passes a large bufio buffer.
- **N3. Total text SPEAK body remains unbounded.** Per-line cap is now
  `max_frame_size` (1 MiB default; 16 MiB ceiling) and `ReadData`
  (`internal/ssip/parser.go:133-158`) still accumulates arbitrary many lines
  into a `strings.Builder` with no total cap. Pre-existing, not introduced
  here, but the memory slope and per-line cap docs could mislead; a total
  body/utterance cap belongs in `[ssip.limits]` if DoS hardening is in scope.
- **N4. Pinned test build tags are clean.** `race_off_test.go` / `race_on_test.go`
  compile in both modes (verified).
- **N5. JACK final-drain test gap.** `plugins/output/jack2/diagnostics_test.go:63-71`
  proves the plugin-level final drain reaches `p.Underruns()`, but no arbiter
  test covers a `Diagnostics` sink whose count increases inside `Close`, so S2
  is not caught.
- **N6. Prewarm test gaps.** No integration test for "prewarm open in flight +
  SPEAK arrives before completion → exactly one Open, both complete, SPEAK
  format wins if queued before open start" (only the `nextOpenFormat` unit test
  and existing `TestPrewarmSinkRace` with a matching format); no test that a
  prewarm-only **timeout** leaves `failures/nextTry/lastErr` untouched; no test
  of the `maybeStartSinkPrewarm` start path with a live dispatcher.
- **N7. E2E baseline guard is inert.** `cmd/voicegod/perf_gate_test.go:154-164`
  looks for `testdata/e2e_first_sink_write_p99_ms.txt`; the file is absent, so
  the >20% regression guard logs "skipped". Contract §3.3 expects a stored
  baseline (likely pending alongside `bench-baselines`).
- **N8. Long-line session coverage.** `internal/server/longline_test.go` covers
  a 70 KiB command line and over-cap rejection, but not a >64 KiB **SPEAK data
  block** through the session (`cmdSpeak`/`ReadData`); the reader unit tests
  cover `ReadData` directly. `ErrLineTooLong` branches in
  `internal/server/session.go:369-375,1690-1692` are only partly exercised.

## Verified-ok (evidence)

- **Prewarm wiring/order:** `maybeStartSinkPrewarm` is called in
  `cmd/voicegod/main.go:463` after dispatcher/server/TLS setup and before the
  `voicegod: ready` log and `srv.Serve` (`:497`); it starts one
  panic-recovered goroutine (`:122,129-130`) and returns immediately. Config
  presence/default/validation (`internal/config/{types,load,validate}.go`) is
  correct (`sink_prewarm` absent→true, explicit false→false,
  `sink_prewarm_rate_hz` 0→22050, range 8000..192000), and
  `configs/voicego.toml.example` / `docs/CONFIG.md` match.
- **Arbiter prewarm semantics:** no lease/active/preempt path for prewarm;
  prewarm-only failure/time-out leaves `failures/nextTry/lastErr` untouched and
  counts `sink_open`/`SinkOpenFail`/`SinkPrewarmFail`
  (`arbiter_control.go:1006-1015,1043-1048,1115-1119`); shared attempts with a
  live waiter take the normal backoff path; cancelled prewarms are pruned in
  `handlePrewarm`/`settle`/`nextOpenFormat`/`hasWaitersOrPrewarms` and removed
  promptly by `arbReqAbandonPrewarm` (`:199-216`, `:912-932`); live waiter
  format outranks prewarm (`:868-899`); shutdown settles prewarms and closes
  late-owned instances (`:354-364`, `:1137-1163`).
- **Telemetry clocks:** `synth_start`/`synth_rpc` stop at first non-empty PCM
  before lease/write (`triple.go:1150-1165`), `first_chunk`/`sink_handoff` only
  after a successful `lease.Write` (`:1203-1210`), once per request across
  segmentation; no samples on empty/cancel-before-PCM; `sink_open` once per
  attempt including failures/timeouts, late completion not re-observed
  (`arbiter_control.go:1030-1031,1110-1111`). No bogus samples on write failure
  (test asserts synth=1, sink_open=1, first_chunk=0, handoff=0).
- **Metrics/Prometheus/logs:** bucket set matches contract exactly
  (100 µs…30 ms, 1.5 s, +Inf); `Overflow` is the +Inf count; Prometheus names
  and `result` labels match; periodic log adds `_sum`/`_overflow` for all seven
  histograms and `sink_prewarm_{ok,fail}_total`/`sink_underruns_total`;
  hot-path observe is 0 allocs (`TestObserveHotPathZeroAllocs`); scrape race
  `+Inf > _count` remains the documented optional stretch.
- **Diagnostics/underruns:** ALSA counts `-EPIPE` on writeFrames/waitWritable and
  the `avail` path once, excludes `-ESTRPIPE` and drain-tail EPIPE (documented
  in `backend_alsa.go:73-78`); stub mirrors EPIPE in `recover`; JACK monitor
  accumulates periodic + final drain into atomic `total`; arbiter 1 s ticker +
  release/close sampling uses delta vs per-handle baseline reset on new handle,
  positive deltas only, all atomic/race-free (`arbiter_control.go:1262-1278`).
- **Session reader:** eager buffer is `min(maxFrameSize, 64 KiB)`
  (`session.go:235-241`); text reader uses `NewReaderLimited(br, maxFrameSize)`
  (`:448`); fragmented lines up to cap accepted, exact cap accepted, over-cap
  returns `ErrLineTooLong` and closes the session (`:369-375`, `:1690-1692`);
  partial-line EOF preserves `io.EOF` vs clean `ErrConnClosed`; legacy
  `NewReader` still returns `bufio.ErrBufferFull`; binary framed reader still
  handles frames/bodies > 64 KiB (`framedReader` Peek fallback verified in
  `framing.go:265-305`); no UTF-8 or dot-stuffing regression.
- **JACK benchmark:** pinned drainer + 8 MiB ring + per-iteration reset under
  `stub.mu` inside `b.Loop()`, pools warmed, comment corrected; the benchmark
  completes quickly (see numbers) and `TestJackWriteBenchHarnessNoGoroutineLeak`
  exercises two open/write/close cycles and checks goroutine count settles
  (helper tolerance +1; catches writer/monitor/simRT leaks).
- **E2E perf gate:** measures `SPEAK` frame write → instrumented sink first
  successful non-empty Write return (after `base.Write`), separately logs
  `SPEAK→701`; cold utterance, 5 warm-ups, 300 samples, p50/95/99/max; thresholds
  ≤5 ms p99 steady state plus ≤30/≤50 ms hard budgets and cold ≤30 ms;
  slow-open subtest proves the stop point includes a 30 ms open when not
  prewarmed and excludes it when prewarmed; skips under `-short`; temp dirs are
  short/random (`vgp*`) and cleaned; stub engine is eagerly booted before
  measurement. No daemon/audio/production paths touched.
- **Tests and hard invariant:** `gofmt -l` clean on all changed/untracked Go
  files; `go vet` clean on all changed packages; no new cgo/TTS-library imports
  in `cmd/voicegod` (only pure `pkg/api/types` added); `make verify-ldd`/full
  `make gate` not run in this review (concurrent worktree edits and `/tmp`
  volume filled briefly during the session).

## Commands and measured results

```text
go test -race -count=1 ./internal/ssip ./internal/server ./internal/config ./internal/metrics
  ok voicego/internal/ssip 1.047s; server 4.142s; config 1.144s; metrics 1.259s
go test -race -count=1 ./internal/dispatch -run 'TestPrewarm|TestNextOpenFormat|TestLatencyClocks|TestUnderrun|TestMetrics'
  ok 1.604s
go test -race -count=1 ./internal/dispatch
  ok 14.209s
go test -race -count=1 ./plugins/output/alsa ./plugins/output/jack2 -run 'Underruns|BenchHarness|TestJackWriteBench'
  ok alsa 1.030s; jack2 1.689s
go test -run '^$' -bench 'BenchmarkJackWriteToRingbuffer' -benchmem -benchtime=100x ./plugins/output/jack2
  100 iterations, 2018 ns/op, 2 B/op, 0 allocs/op, 0.007s
go test -race -count=1 ./cmd/voicegod -run 'TestSinkPrewarmPlan|TestMaybeStartSinkPrewarm'
  ok 1.025s
go test -count=1 -v ./cmd/voicegod -run 'TestPerf_FirstSinkWriteStopPointSlowOpen|TestPerf_E2EFirstSinkWriteP99'
  PASS 0.931s; E2E p50 231.852us p95 454.573us p99 715.15us max 1.28773ms;
  cold 355.071us; slow-open prewarmed 1.148407ms, un-prewarmed 30.789484ms
go test -race -count=1 -v ./cmd/voicegod -run 'TestPerf_FirstSinkWriteStopPointSlowOpen|TestPerf_E2EFirstSinkWriteP99'
  PASS 2.274s; E2E p50 781.251us p95 1.163404ms p99 1.534977ms max 1.912683ms;
  cold 1.068366ms; slow-open prewarmed 1.359287ms, un-prewarmed 31.439591ms
gofmt -l <changed+untracked .go>            -> (empty)
go vet ./internal/config ./internal/dispatch ./internal/metrics ./internal/server ./internal/ssip ./pkg/api/sink ./plugins/output/alsa ./plugins/output/jack2 ./cmd/voicegod -> clean
```

## Risks / open questions

1. **M1 scope:** in-tree production engines currently emit mono S16LE, so the
   must-fix is latent unless a stereo/F32LE external/stub engine is used; still
   default-on prewarm must not turn a previously valid SPEAK into a format
   mismatch. Needs an owner/architect decision on gating vs extending
   `StreamConfigurable`.
2. **Prefetch/late-open wording:** boot prewarm timeout blocks the first SPEAK
   via the 30 s late-open grace; matches contract §1.4 but contradicts §1.5's
   "first SPEAK attempts its own lazy open". Clarify whether prewarm-only
   timeouts should consume the late-open cap.
3. **E2E gate under parallel/sharded CI:** p99 margin is ~3× (race) to ~7×
   (non-race) at 5 ms. It passed cleanly here, but `go test ./...` runs
   packages in parallel; on a contended host a few scheduler outliers could
   exceed 5 ms. No stored baseline yet, so the >20% regression guard is skipped
   until `testdata/e2e_first_sink_write_p99_ms.txt` is committed.
4. **Unexercised real-tag paths:** ALSA real backend underrun increments and
   JACK real monitor drain are compile/logic reviewed only; `-tags
   alsa_real,jack_real` tests (and `/live-test` isolated daemon runs) were not
   run. Default gate cannot validate real device behaviour.
5. **Contract P1 items absent at review time:** `internal/server/memory_test.go`,
   `scripts/measure_idle_rss.sh`, and the committed bench baseline did not
   exist yet; `make bench`/`bench-gate` scripts arrived concurrently and were
   not reviewed. `make bench-gate`/baseline acceptance remains unverified.
6. **Full gate not run:** `make gate`, `make race`, and `make verify-ldd` were
   not executed here; targeted `-race` packages and `go vet`/`gofmt` passed.
