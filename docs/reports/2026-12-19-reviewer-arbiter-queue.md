# Adversarial review — Output Arbiter + bounded priority queue (`feat/sink-arbiter-queue`)

- **Date:** 2026-12-19
- **Reviewer:** reviewer (adversarial round)
- **Scope:** uncommitted diff on `feat/sink-arbiter-queue` vs `main` (`920eb3f`):
  `internal/dispatch/arbiter.go`, `arbiter_control.go`, `dispatch.go`,
  `triple.go`, deleted `sink.go`, `internal/server/session.go`,
  `internal/metrics/*`, new tests (`arbiter_flow_test.go`,
  `queue_flow_test.go`, `ordering_scope_test.go`), modified tests, docs, plus
  untracked architect conformance contract as context.
- **Constraints honoured:** read-only review; no code edits (only this report);
  no daemons, live audio or production paths touched; no commits; local Go
  1.24.4 toolchain.
- **Verdict: do not merge yet.** The arbiter/queue design is a real
  improvement and most hard invariants are enforced and tested, but one new
  server test is flaky under `-shuffle=on` (gate blocker), the cancellation
  terminal path can emit `701+702` instead of `703`, and several
  lifecycle/close/resource gaps remain.

## Must-fix

### MF-1 — `TestServer_AllScopes` is flaky: STOP/CANCEL reply vs active `703` race

- **Where:** `internal/server/ordering_scope_test.go:431`,
  `internal/server/ordering_scope_test.go:457`,
  `internal/server/session_test.go:171-186`.
- **Failure scenario:** client `c2` sends `STOP all` / `CANCEL all` while its
  own request is active. `cancelScope()` retires workers and the active worker
  emits its `703` asynchronously while the session queues `210`/`213`; either
  can hit the wire first. The test calls
  `expectCode(t, c2.frames, time.Second, tc.wantCode)`, and `expectCode` skips
  and discards every non-matching frame. When `c2`'s own `703` precedes the
  reply it is swallowed, leaving only `c1`'s id in `got` and the loop timing
  out at line 457 (`got=map[2:true]`). For queued requests the `703` is emitted
  synchronously inside `retire()` before `s.reply(...)`
  (`internal/dispatch/triple.go:251-253`, `internal/server/session.go:878-891`),
  so reply-after-`703` is deterministic in that case too.
- **Contract:** the architect conformance contract (§G8, “Ordering”) states
  `703` may be observed before or after `210`/`213`, as with upstream
  asynchronous events. The server behaviour is acceptable; the test assumption
  is not. `make test` / `make race` use `-shuffle=on`, so this is a gate
  flake.
- **Measured:** `go test -race -count=2 -shuffle=on ./internal/dispatch
  ./internal/server` failed in `TestServer_AllScopes/stop-all`
  (`ordering_scope_test.go:457: timeout waiting for cancellations,
  got=map[2:true]`). `go test -race -count=30 -run TestServer_AllScopes
  ./internal/server` failed 5/30 runs (both `cancel-all` and `stop-all`);
  mixed server suite failed 5/40 subtests, only `AllScopes`.
- **Fix:** make the test collect `c1`/`c2` frames until it has observed the
  `210`/`213` reply plus the two expected `703` ids, accepting either relative
  order and rejecting any `701`/`702`/duplicate; do not use a skipping helper.
  Optionally document STOP/CANCEL reply-vs-event ordering in
  `docs/WIRE_DIVERGENCES.md`.

### MF-2 — Cancellation/EOF race can emit `701 BEGIN` + `702 END` instead of `703 CANCELED`

- **Where:** `internal/dispatch/triple.go:942-955` (EOF branch has no
  `ctx.Err()` check), `internal/dispatch/triple.go:671-674`
  (`safeOnEnd`), `internal/dispatch/triple.go:528-531` (comment claims a
  pre-gate `reqCtx.Err()` check that does not exist), `internal/dispatch/triple.go:462-463`.
- **Failure scenario:** a request has no PCM yet (`lease == nil`), e.g. an
  empty/whitespace utterance or an engine that closes the stream after
  cancellation, and its context is cancelled (STOP/CANCEL/retire/preemption).
  `streamChunks` receives `io.EOF` with `ctx.Err() != nil`; the EOF branch
  emits `701` when `!begun` and returns `streamDone`. With no lease there is
  no `Drain` context check, so `processSegment` emits `702 END` and returns.
  This violates ADR-0002 §2.4 rule 4: a request cancelled after `701` but
  before terminal must emit `703`, not `702`; a request cancelled before any
  output must emit `703` only. The same missing terminal check exists after a
  successful `lease.Drain(reqCtx)`: sinks such as the null sink ignore context
  (`plugins/output/null/apisink.go:49-53`) and return `nil`, so a cancellation
  delivered during `Drain` still ends as `702`.
- **Reachability:** the server fake's `Recv` selects randomly between closed
  output (`io.EOF`) and `ctx.Done()` (`internal/server/fakes_test.go:194-208`);
  dispatch's `FakeStream` deliberately checks `ctx.Err()` after output close
  (`internal/dispatch/routerfakes_test.go:228-235`), which masks this race in
  unit tests. A canceled request blocked behind the engine gate can reach the
  EOF branch with an already-cancelled context (`STOP ALL` in the same shape
  as `TestServer_AllScopes`).
- **Fix:** check `ctx.Err()` (and `leasePreempted(lease)`) before emitting
  `701`/returning `streamDone` in the EOF branch, emit `OnCancel`/return
  `streamCancelled` instead; check `reqCtx.Err()` at the top of
  `processSegment` before taking the engine gate or calling `Synthesize`; check
  `ctx.Err()` after a nil `Drain` before `safeOnEnd`. Add deterministic
  regression tests for empty/no-PCM and post-PCM cancellation at EOF.

## Should-fix

### SF-1 — Invalid priority (`<= 0`) jumps to the highest lane

- **Where:** `internal/dispatch/triple.go:99-105` (out-of-range maps to lowest
  lane 4), `internal/dispatch/triple.go:181` (`popNextActive` recomputes
  `effectiveLane` from raw priority), `internal/dispatch/arbiter_control.go:999-1017`
  (`effectiveLane` clamps `lane < 0` to **0**).
- **Failure scenario:** `Dispatcher.Enqueue` does not validate `Priority`
  (`internal/dispatch/dispatch.go:386-413`); a zero-value `Request.Priority`
  (or `LeaseRequest.Priority`) is stored in lane 4/LSB but selected as
  effective lane 0, ahead of `IMPORTANT`, contradicting ADR-0002 §2.1
  (“out-of-range priorities map to the lowest lane”). The stored
  `pendingRequest.lane` is unused. SSIP sessions validate priority, so this is
  an API/unit-test exposure today, not a wire path.
- **Fix:** clamp invalid priorities consistently to the lowest lane in both
  `laneIndex` and `effectiveLane` (or reject them at admission/lease boundary);
  add a unit test with `Priority(0)`.

### SF-2 — Failed `Open` plugin instances are never closed (regression from `sink.go`)

- **Where:** `internal/dispatch/arbiter_control.go:814-817`
  (`finishOpen` returns on error without closing `att.plugin`),
  `internal/dispatch/arbiter_control.go:791-803` (`handleOpenFailure`),
  `internal/dispatch/arbiter_control.go:889-901` (`handleLateOpen` ignores
  non-nil `res.err`).
- **Failure scenario:** production always wires `SinkFactory`
  (`cmd/voicegod/main.go:229`); old `sinkCache.finishAttempt` explicitly
  discarded and `closeQuietly`-ed a failed plugin instance when a factory was
  configured. Now every failed first/configed open and every failed factory
  open is abandoned without `Close`; a backend that allocates a device/client
  before returning an error leaks it, and tests cannot observe a `Close` count.
  Current ALSA/JACK wrappers mostly self-clean on open error, but this is a
  contract regression for custom/future plugins and contradicts ADR-0001
  close-fencing expectations.
- **Fix:** close the failed instance after `Open` has returned (executor or
  `go closeQuietly`, since no other call can be live on that instance); add a
  test asserting one `Close` for a failing `Open`.

### SF-3 — Hung `Close` is outside stuck-op containment and blocks the executor

- **Where:** `internal/dispatch/arbiter_control.go:897-900, 931-940`
  (`execClose` runs with `context.Background()`),
  `internal/dispatch/arbiter_control.go:457-461` and `:324-359` (wedge timer
  only arms for a `curOp` with a non-nil context), `internal/dispatch/arbiter.go:499-513`
  (`leaseOp` waits only on reply or `a.done`), `internal/dispatch/arbiter.go:175-184`
  (`Release` same), `internal/dispatch/arbiter_control.go:962-980`
  (`finalizeClose` waits `<-a.execDone`), `internal/dispatch/dispatch.go:580-591`.
- **Failure scenario:** a backend `Close` blocks (slow JACK teardown, ALSA
  hang, wedged custom plugin). Old code ran close in a background goroutine
  and reopened a fresh instance after `sinkCloseWait`; now the single executor
  is stuck in `execClose`, all subsequent `Write`/`Drain`/`Cancel`/`Open`
  closes queue behind it, a worker blocked in `leaseOp.Write` never returns
  even after STOP/root-context cancellation (its context is not watched), and
  `Shutdown` either times out with workers still blocked or leaves
  `finalizeClose` waiting on `execDone`. No `ErrSinkStuck`/metric is raised
  because `Close` has no ctx and the wedge timer never arms. A new Open after
  the 500 ms deadline can even succeed and grant a lease whose first Write is
  queued behind the hung Close.
- **Fix:** bound Close (helper goroutine with late-close tracking, or an
  explicit close budget that marks the module stuck and refuses new leases),
  make `leaseOp`/`Release` observe the lease/caller context once the module is
  stuck/closing, and add a hung-Close test (including Shutdown).
- **Note:** this also interacts with `FinalizeClose` swallowing close errors
  (`finalizeClose` replies `nil` at `:981-983`); `Shutdown` logs but returns
  `nil` even when `closeArbiters` fails (`dispatch.go:586-589`).

### SF-4 — Preempted in-flight `Write` real device error suppresses handle invalidation

- **Where:** `internal/dispatch/arbiter_control.go:393-399`
  (`else if !isCtxCancel(err) && !l.revoked`).
- **Failure scenario:** active lease is preempted while its `Write` is in
  flight; the backend returns a real device-loss error (e.g. `ENODEV`) rather
  than a context error. Because `l.revoked` is true, `markHandleBrokenLocked`
  is skipped. The residual barrier `Cancel` may return nil, leaving the stale
  handle healthy; the next lease writes to the dead device and only then
  triggers reopen (extra failure/502, delayed recovery, contrary to ADR-0001
  device-loss recovery). Revocation says the lease is invalid, not that the
  device is healthy.
- **Fix:** suppress only genuine context-cancellation errors
  (`isCtxCancel(err)`); always mark broken for any other error, including from
  revoked leases. Add a preempted-Write-device-error test.

### SF-5 — `Shutdown` close phase ignores caller deadline and is sequential

- **Where:** `internal/dispatch/dispatch.go:580-591`, `:596-604`.
- **Failure scenario:** workers have exited (fast) but closing one backend is
  slow. `Shutdown(ctx)` enters `case <-done` and calls `closeArbiters` with a
  fresh hardcoded 5 s `context.Background()` timeout, sequentially over map
  order; a `Shutdown(ctx)` called with a 200 ms budget can block up to 5 s per
  arbiter or fail to close later arbiters. Close errors are only logged and
  `Shutdown` returns `nil` (`closeArbiters` error is not propagated), and an
  arbiter `Close` returning nil hides plugin `Close` errors
  (`arbiter_control.go:981-983`).
- **Fix:** derive the close-phase deadline from the caller's ctx (with a
  documented upper bound), close arbiters concurrently or with a shared
  budget, and return/log errors consistently.

### SF-6 — `queue_size` upper bound not enforced

- **Where:** `internal/config/validate.go:406-408` (only rejects `< 0`),
  `docs/CONFIG.md:60` (`must be >= 0`).
- **Failure scenario:** ADR-0002 §2.1 and the implementation contract
  (`docs/reports/2026-12-19-architect-sink-queue-implementation-contract.md:80`)
  require validation range `1..1024` (0 selects default 64). A config with
  `queue_size = 10_000_000` passes validation and allocates large lane slices
  under load; no test covers the upper bound.
- **Fix:** enforce `0` (default) or `1..1024` in `validateServerSettings`,
  update `docs/CONFIG.md`, add boundary tests.

### SF-7 — Queued-preemption `703` ordering comment is not enforced

- **Where:** `internal/dispatch/dispatch.go:428-445`.
- **Failure scenario:** the comment claims emitting preempted `703`s before
  `signalWake` prevents the newly admitted request's `701` from overtaking
  them. If the worker is already active for another request, it does not need
  `wake`; after `stateMu.Unlock()` it can return to `popNextActive`, pop the
  newly admitted request and emit its `701` while the `Enqueue` goroutine is
  still emitting preempted queued `703`s. Per-message ordering (`225` before
  `703`, `225` before `701`) still holds, so this is an ordering-claim/test
  gap rather than a per-message protocol violation. Existing tests block the
  active worker so the interleaving is not exercised.
- **Fix:** either enforce the claimed ordering (e.g. mark pending
  preemption emissions and delay worker pop) or correct the comment/docs and
  add a test accepting per-message order only.

### SF-8 — Docs and stale comments contradict the landed changes

- `docs/WIRE_DIVERGENCES.md:152-155` still states bounded queue, preemption
  and full STOP/CANCEL scopes are “not implemented yet beyond Sprint 0”.
- `SSIP_VERBS.md:35-36, 46-47, 138-140` still documents self-only STOP/CANCEL,
  discarded scope and no `CANCEL <uid>`; `internal/server/client.go:17` says
  scope argument is `<msg_id>`.
- `docs/WIRE_DIVERGENCES.md` does not document the new STOP/CANCEL grammar,
  error codes (`410`/`406`), or reply-vs-`703` ordering; note also the
  provisional STOP behaviour drops queued requests (see risks).
- `docs/CONFIG.md:60` vs ADR-0002 range (SF-6).
- `internal/dispatch/dispatch.go:324-333` (`PrewarmSink`) still describes
  `getOrOpen`, cache and `sync.Once`; `cmd/voicegod/integration_harness_4_12_test.go:148-153`
  claims “every method entry” observes in-flight == 1 but only `Write` tracks
  it; `cmd/voicegod/integration_multi_engine_stress_test.go:144` mentions
  `sinkCache.getOrOpen`; `internal/dispatch/dispatch_gate_test.go:249` and
  `achieved_test.go:18` mention `sinkCache`.
- `docs/ARCHITECTURE_V2.md:333` says `ErrSinkStuck` maps to retriable `502`;
  on text sessions post-admission failure is delivered as `703`. Clarify the
  internal-vs-wire mapping there.

## Nits / test gaps

- **Lease API context:** `sinkLease.Write`/`Drain` ignore the supplied `ctx`
  and use `context.Background()` for the request waiter
  (`internal/dispatch/arbiter.go:158-164`); `leaseOp` does not select on the
  caller/lease context (`:499-513`). This is surprising against the interface
  and contributes to SF-3's unbounded wait.
- **Preempt-during-Drain extra terminal op:** if preemption arrives while
  `Drain` is in flight and `Drain` returns `nil`, `initiatePreempt` sets
  `barrier=l` and `advanceBarrier` (`arbiter_control.go:479-497`) queues a
  residual `Cancel` because `!l.cancelled`, even though the lease already
  completed a clean `Drain` and the worker emits `702`. This violates the
  `Lease` doc (“exactly one terminal call (Drain or Cancel)”) and inflates
  `SinkResidualCancels`; on ALSA (`plugins/output/alsa/writer.go:757-768`) and
  JACK (`plugins/output/jack2/writer.go:828-841`) Cancel after a clean Drain
  is a no-op fast path, so harm is currently limited. Guard with
  `terminalDone` or document.
- **`Prewarm` cancellation:** a cancelled prewarm waiter stays in `a.prewarms`
  until the next open completion/close (`arbiter.go:448-456`).
- **Unused fields:** `controlStop` is created and closed but never read
  (`arbiter.go:262,338`, `arbiter_control.go:985`); `pendingRequest.lane` is
  stored but never used.
- **Test gaps:** no test asserts the new Prometheus/reporter counters or
  `PreemptionsQueued`; no `STOP <uid>` numeric test (only CANCEL numeric),
  unknown-UID or invalid active-scope tests; no invalid-priority, failed-open
  Close, hung-Close, preempted-Write device error, cancellation-EOF, or
  `queue_size > 1024` tests; closeDelay test uses 100 ms, below the 500 ms
  close wait.
- **Known/accepted:** writer-backlog frame drops (including a dropped `225`
  followed by a delivered event) are an acknowledged ADR-0002 §2.4(6) /
  PROTO-3 limitation; `WIRE_DIVERGENCES.md:120-127` should say the barrier
  applies to enqueued frames. Not counted as a new finding.

## Verified OK

- **Single-owner arbiter:** all `Write`/`Drain`/`Cancel`/`Close` calls go
  through `execLoop` (`arbiter.go:353-375`); `Open` runs in a bounded helper;
  `TestArbiterTripwireTwoEngines` (`arbiter_flow_test.go:224`) with a
  deliberately non-thread-safe fake, `TestArbiterSingleCaller` (`:870`) and
  the multi-engine `MaxConcurrentWrites <= 1` assertion cover this. No
  concurrent plugin method access observed.
- **Lease queue / preemption:** priority + FIFO + aging tests
  (`arbiter_flow_test.go:1207,1273`) pass; active `IMPORTANT` preemption and
  residual `Cancel` before the next write verified
  (`TestArbiterDevicePreemption`, `TestArbiterResidualCancelBeforeNextWrite`);
  same-priority does not preempt; cancel-while-waiting returns `703` without
  touching the sink; device-loss while a waiter is queued reopens a fresh
  handle; prewarm concurrent with speak opens once.
- **Terminal ops:** existing ALSA/JACK tests
  (`plugins/output/alsa/alsa_test.go:402`,
  `plugins/output/jack2/cancel_test.go:287`) confirm Cancel after a cancelled
  Drain drops residual; ALSA `abortStream`/`serveCancel` and JACK
  `serveDrain`/`serveCancel` handle it; `streamFailed` paths call `Cancel`
  once without `Drain` (`TestArbiterStreamErrorNoDrainCancelOnce`).
- **Bounded queue:** `pending <= QueueSize` is maintained under `stateMu` with
  preemption-aware capacity (`triple.go:111-164`); overflow returns
  `ErrQueueFull` with no removal/callback/event side effects
  (`TestQueueFullNoPreemptionZeroSideEffects`); resident bound tested by
  `TestQueueBoundProperty`; queue depth gauge updates under `stateMu` and
  never-negative existing stress test passes; aging uses declared priority
  only for preemption; exactly-one-terminal preemption/cancel race test passes.
- **Server protocol:** scoped STOP/CANCEL parsing matches ADR-0002 grammar
  (`self|all|numeric UID`, `410` invalid, `406` numeric `<=0`; numeric is UID,
  not message id); worker retirement makes post-STOP SPEAKs use a fresh
  worker; `225` barrier stress, empty utterance `701+702`, binary `225` before
  error, and concurrent cancel/stop tests pass (except the MF-1 test bug).
  Text post-admission failures use `703`; binary uses id-carrying `5xx`;
  synchronous pre-admission failures are bare `502` with no `225`.
- **Metrics:** new snapshot fields are wired through registry, Prometheus and
  reporter; residual/stuck/active-preemption counters asserted in dispatch
  tests; queue depth tests pass.
- **Hard invariants:** diff touches no engine plugin, cgo/native, sink backend
  or TLS code; no process-killing or production-path changes. `go build ./...`,
  `go vet` on changed packages and `gofmt -l` are clean; compile-only
  `go test -run '^$' ./...` passes.
- **Accepted deferrals not flagged:** equal-priority `BLOCK` grouping,
  upstream priority-delta semantics, host-missing native headers.

## Commands and measured evidence

Toolchain: exported `GOROOT=/www/voicego/.toolchain/go`,
`GOPATH=/www/voicego/.toolchain/gopath`,
`GOCACHE=/www/voicego/.toolchain/gocache`, `GOTOOLCHAIN=local`,
`PATH=/www/voicego/.toolchain/go/bin:$PATH`. Host RAM: 30 GB total,
16 GB available.

- `go test -race -count=1 ./internal/dispatch/...` — ok (8.635 s).
- `go test -race -count=1 ./internal/server/... ./internal/metrics/... ./internal/config/... ./internal/types/...` — ok.
- `go test -race -count=2 -shuffle=on ./internal/dispatch ./internal/server` — **FAIL**
  `TestServer_AllScopes/stop-all` at `ordering_scope_test.go:457`
  (`timeout waiting for cancellations, got=map[2:true]`).
- `go test -race -count=30 -run TestServer_AllScopes ./internal/server` — 5 failures
  (both `cancel-all` and `stop-all`).
- `go test -race -count=20 -run 'TestServer_(AllScopes|CancelNumericIsClientUID|StopSelfThenSpeakFreshWorker|225BeforeEventsStress|EmptyUtteranceOrder|Binary225BeforeError|ConcurrentSpeakCancelStop)' ./internal/server`
  — 5/40 subtests failed, all `TestServer_AllScopes`.
- `go test -race -count=200 -run TestServer_CancelNumericIsClientUID ./internal/server` — ok (14.081 s).
- `go test -race -count=5 -run 'TestQueue|TestArbiter|TestPriority|TestSink' ./internal/dispatch` — ok (9.778 s).
- `go build ./...`, `go vet ./internal/dispatch/... ./internal/server/... ./internal/metrics/...`,
  `gofmt -l` on changed Go files, `go test -run '^$' ./...` — clean/pass.

## Risks / open questions

- **STOP vs CANCEL upstream semantics (architect conformance contract G8/§4.1):**
  current `STOP` retires workers and drains queued requests exactly like
  `CANCEL`. ADR-0002 §2.3 specifies that for both; the conformance contract
  says upstream `STOP` is active-only and requires amending ADR-0002 and
  splitting `StopClient/StopAll` from `CancelClient/CancelAll`. This needs an
  ADR/owner decision before G8; not treated as a bug against the current ADR.
- **Engine-gate cancellation latency:** `acquireEngineGate` waits on
  `g.mu.Lock()` without observing `reqCtx`; a request cancelled while waiting
  behind another client’s healthy utterance on the same engine cannot emit
  `703` until that utterance releases the gate (the comment at
  `triple.go:528-530` claims a check that is absent). Pre-existing, but
  relevant to STOP/CANCEL responsiveness; tests currently release the gate to
  unblock cancellations.
- **Full gates not run:** no daemon/integration/live audio tests, no full
  `make gate`/`make race`/`make test`, and no `make verify-ldd` rerun (diff is
  pure Go in dispatch/server/metrics/tests/docs; build is clean). Full
  `make race` remains flaky until MF-1 is fixed.
- **Writer saturation:** backlog drops can still lose command replies/`225`/
  terminal frames; tracked as ADR-0002 invariant 6 / PROTO-3 / future C-7.
- **Hung backend calls:** `Open` abandonment is bounded/capped, but a backend
  `Open`/`Close` that never returns still leaves helper goroutines and (for
  `Close`) can wedge the module (SF-3).
- **`ErrSinkStuck` wire mapping:** text sessions surface it as `703`, binary
  as `502`; ensure docs/operator metrics reflect that.
