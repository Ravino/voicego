# Implementation contract: sink ownership stop-gap and bounded queue (Sprint 0 -> Sprint 1)

- **Date:** 2026-12-19
- **Author:** architect
- **Companion ADRs:** `docs/adr/0001-output-sink-ownership.md`, `docs/adr/0002-bounded-priority-queue.md`
- **Baseline:** `main` @ `d049868`
- **Scope:** contract only; no implementation code changed by architect.

## 1. Sprint 0 stop-gap (ship with the other Sprint 0 fixes)

### 1.1 Sink ownership stop-gap (go-engineer; ADR-0001 §2.1)

Goal: enforce single-owner on the cached sink handle and make `invalidate`/`Close` unable to overlap a live sink call.

1. **Per-module claim in `internal/dispatch/sink.go`.**
   - Add a one-slot claim semaphore per output module in `sinkCache` (or `sinkEntry`), e.g. a `chan struct{}` of capacity 1 plus the module's root ctx.
   - `acquireClaim(ctx, module) (release func(), err error)`: `select` on claim slot, `ctx.Done()`, and `sinkCache.ctx.Done()` (`ErrShutdown`). Cancellable; waiting must not block Shutdown.
   - `release()` must be idempotent and executed on every exit path.
   - `prewarm` acquires the module claim around `getOrOpen` as well.
2. **Claim scope in `internal/dispatch/triple.go`.**
   - Acquire the claim in `streamChunks` immediately before `openSink`/`getOrOpen` on the first PCM chunk (not before waiting for the engine first chunk, and not before `Synthesize`). Keep the engine gate acquired first; lock order is `engineGate -> sinkClaim -> sinkCache.mu`.
   - Return the claim (and the opened sink on every result, not just `streamCancelled`/`streamDone`) to `processSegment` or perform the terminal operation inside the claimed scope. The claim must cover all `Write`s and the single terminal sink op, then be released.
   - If the request/stream ctx is cancelled while waiting for the claim: emit `OnCancel` -> `703 CANCELLED`, return without touching the sink.
3. **Terminal sink op invariant (fixes residual audio, finding F-12).**
   - If at least one `Write` was issued for the utterance:
     - clean EOF -> `Drain(ctx)` while claimed;
     - `streamCancelled` -> `Cancel(bounded background ctx)`;
     - `streamFailed` (recv error, wedge, write error) -> `Cancel(bounded background ctx)` before release;
     - `Drain` returns error/cancel -> `Cancel(bounded background ctx)` before release, then `703` (cancel) or `502` (error);
     - if `Cancel` fails/times out after an error, invalidate the handle anyway (next SPEAK reopens).
   - If no PCM reached the sink (open failure, cancel before first chunk, empty utterance): no terminal sink op is required.
   - `streamChunks` currently returns `nil` sink on `streamFailed` (`triple.go:526-537,812`); change the contract to return the sink for all paths after open so the caller can run the terminal op.
4. **Close fencing in `invalidate`/`closeAll`.**
   - Document and enforce (assertion/test): `invalidate` is called only by the goroutine holding the module claim after it has stopped calling the old handle.
   - Under `sinkCache.mu`: unpublish `e.s = nil`, reset backoff fields, create `e.closing`. Do not start `Close` while any call may still be in flight.
   - Start `closeQuietly` for the old handle only once the claim holder is finished with it; safe ordering is: unpublish under mutex -> start close goroutine -> release claim (new `getOrOpen` waits on `e.closing` as today). `getOrOpen` must not observe a `closing` channel whose closer was never started; no `Open`/`Write`/`Drain`/`Cancel` on the old handle may overlap `Close`.
   - `closeAll` remains called after `Dispatcher.wg.Wait()`; ensure any claim waiter unblocks on root ctx cancellation.
5. **Harness updates (test-engineer/go-engineer).**
   - Update `cmd/voicegod/integration_harness_4_12_test.go:148-290`: the comment claiming sink-internal serialisation is wrong; add or switch to a **non-thread-safe** detector fake (see tests). Do not silence the detector with a mutex.
6. **Tests (must be in the Sprint 0 PR; `/gate` + `make race`):**
   - `internal/dispatch`: two triples (different engines) sharing one module with deliberately non-thread-safe fake (`busy` tripwire on Open/Write/Drain/Cancel/Close, records violations and per-utterance write interleaving); concurrent SPEAKs both complete, 0 violations, max concurrent entries 1, chunks contiguous per utterance, under `-race`.
   - Claim cancellation: A holds claim in blocking Write/Drain; B's SPEAK is CANCELled; B emits `703` promptly and never calls the sink; A still finishes `702`.
   - Close fencing/device loss: extend `internal/dispatch/sink_recover_test.go` device instrument; A's Write fails while B waits; no Close overlaps A's call; B reopens a fresh handle and succeeds; exactly one close per handle after use.
   - Residual: block in `Drain`, CANCEL -> sink `Cancel` called exactly once before claim release and before next utterance first Write, `703`; stream error/wedge path calls `Cancel` once (no `Drain`).
   - Shutdown: active speech + waiter on claim; `Shutdown` bounded, both `703`, claims released, `closeAll` runs, no goroutine leak.
   - Prewarm concurrent with SPEAK serialises on claim.
   - Extend `make race` to all pure-Go packages and keep real-tag compiles in `make gate` (Sprint 0 item 9; coordinate with test-engineer).

### 1.2 Queue stop-gap: 225 ordering (go-engineer; ADR-0002 §2.4; Sprint 0 item 5)

- Do not start the full queue redesign in Sprint 0. Minimal fix: add an admission callback barrier so `225` cannot be overtaken by `701`/`702`/`703`/5xx.
- Suggested API: `Dispatcher.Enqueue(ctx, req, onAdmitted func()) error`; call `onAdmitted` under the admission/queue critical section after the request has been accepted and before the worker can dequeue/observe it (e.g. a per-worker admission gate around `pop`, or a per-request admitted signal the worker waits on before processing; implementer may choose, but ADR-0002 §2.4 invariant 1 must hold deterministically).
- `onAdmitted` must be non-blocking (session `replyQueued` writes to `writeCh` non-blocking) and must not call back into the dispatcher; recover panics. On `ErrQueueFull`/`ErrShutdown`/ctx error the callback is not called and the session sends the synchronous error (`502`) with no `225`.
- Also change the `CHAR`/`KEY`/`SOUND_ICON` path (`session.go:820-846`) to use the same barrier and `replyQueued`.
- Test: fast stub engine stress; assert `225` precedes any `700`/`701`/`702`/`703`/5xx for the same msg ID; queue-full produces `502` and no `225`.

## 2. Sprint 1 target (1-2 weeks, plan after Sprint 0 lands)

### 2.1 Output Arbiter (go-engineer + c-cpp-engineer for backend cancellation)

Replace worker-facing `sinkCache` use with one `OutputArbiter` per output module (ADR-0001 §2.2):

- Control goroutine: lease queue (priority + aging comparator shared with ADR-0002), open/backoff/late-open/invalidate/close policy, preemption decisions, metrics.
- Device executor goroutine: sole caller of `apisink.Plugin` methods; opens are handed off from the existing timed open/late-open machinery.
- Lease API: worker calls `Acquire(ctx, LeaseRequest)` on first PCM chunk; lease covers `Write*` + exactly one terminal `Drain`/`Cancel` + `Release`; arbiter cancels active lease op ctx on preemption and runs `Cancel` before granting next lease.
- Default cross-triple preemption: only strictly higher priority satisfying `Preempts` (in practice IMPORTANT over non-IMPORTANT); residual audio always dropped via `Cancel`; never emit SSIP events from the arbiter.
- Device loss/wedged op: active lease fails (`502` mapping unchanged), queued leases reopen; a sink op ignoring ctx beyond bounded teardown marks module stuck and refuses new leases without opening a second handle until the op returns.
- Open/format rules, 1.5 s timeout, max 2 late opens, backoff 100 ms-2 s, 500 ms close wait preserved.
- JACK naming: one client per module; configured `client_name` or default `voicego` (additional modules `voicego-<module>`), use `jack_get_client_name` in logs/monitor.
- Shutdown: `arbiter.Close(ctx)` after workers release leases; never Close under a live call; phase budget from Sprint 1 shutdown task.
- Dependency on c-cpp-engineer: make JACK `submit` context-cancellable while waiting for a writer command (currently noted in anamnesis §6.2.5) and confirm ALSA writer cancel/eventfd and `snd_pcm_drain`/`drop` race fixes; otherwise preemption/cancel-to-silence and wedged-op budget are weaker. Measure cancel-to-silence; target <= 200 ms p99 with a cooperative backend.

### 2.2 Bounded queue + preemption (go-engineer; ADR-0002)

- Remove `w.ch` drain + unbounded `lanes`; one `stateMu`-guarded set of five lanes with `pending <= QueueSize`; wakeup signal via buffered channel/cond. Keep `Dispatcher.mu -> worker.stateMu` order.
- Admission under `stateMu`: preemption-aware capacity (net pending), append to lane, call `onAdmitted` (225) before wake/release, no callbacks under lock (emit preemption/queued-cancel `703`s after unlock).
- Aging: effective lane promotion one lane per 5 s residence, capped at IMPORTANT; FIFO by admission seq within effective lane; clock injectable (synctest after Go upgrade). Aging never affects preemption.
- Preemption predicate: `new.Priority < cur.Priority && types.Preempts(new.Priority, cur.Priority)`; per triple; queued removal + active ctx cancel; best-effort race with normal completion; exactly one terminal per msg ID.
- STOP/CANCEL: implement SSIP grammar `self`/`all`/client UID (`STOP <uid>`, `CANCEL <uid>`), not message id; add `CancelAll` if needed; retire worker on cancel-client so post-STOP SPEAK uses a fresh worker; internal `CancelMessage` retained but not mapped from an SSIP numeric arg.
- QueueSize config validation: 1..1024 (0 -> default 64) in `config.Validate` (coordinate with Sprint 0 item 2).
- No equal-priority self-preemption until `BLOCK BEGIN/END` group IDs (`reparted` equivalent) are implemented in the SSIP conformance wave; record upstream deltas (`MESSAGE` vs `TEXT`, `IMPORTANT` queued clearing, global scope) and resolve with a conformance probe against stock libspeechd/speech-dispatcher, then update `WIRE_DIVERGENCES.md`.

### 2.3 Tests for Sprint 1

- Queue bound property test + concurrent flood (pending never > QueueSize, resident never > QueueSize+1, 502 rate follows policy).
- Priority/FIFO, aging/starvation bound with synctest/fake clock, preemption queued/active/race, STOP/CANCEL scope matrix, 225 ordering stress, exactly-one-terminal property, empty utterance 701+702, cancel-before-begin 703-only.
- Arbiter: single-caller goroutine ID check; lease queue ordering; IMPORTANT preemption + cancel-to-silence; residual Cancel before next Write; device loss reopen; wedged-op containment; Close never overlaps live call; shutdown bounded; counters/metrics.
- Benchmarks: enqueue latency/allocations (target <= ~10 us; zero-alloc stretch) and first-chunk latency before/after arbiter with contention, via `make bench`/benchstat baselines.

## 3. Open questions / owner decisions

1. **Cross-triple/global preemption** — ADR-0001/0002 adopt per-triple preemption and device-lease priority with IMPORTANT-only active preemption. Upstream speech-dispatcher adapts active output globally on any priority per `resolve_priorities`; confirm the owner accepts serialised per-module audio with per-triple rules and that cross-client IMPORTANT preemption at the device is desired.
2. **Priority table parity** — `types.Preempts` differs from upstream master (`MESSAGE` vs `TEXT`, `IMPORTANT` queued clearing, PROGRESS clears NOTIFICATION). Sprint 1 keeps the existing table + strict-higher rule; decide later via client conformance probe whether to align or document in `WIRE_DIVERGENCES.md`.
3. **Equal-priority self-preemption and BLOCK** — required for full upstream TEXT/NOTIFICATION behavior; depends on SSIP conformance work implementing `BLOCK BEGIN/END` with group IDs.
4. **Queue full wire code** — currently 502 `ERR QUEUE FULL`; decide whether a distinct SSIP code/flag is wanted (v2.1 wire decision).
5. **Sink op stuck policy** — proposed refusal of new leases (502) until the wedged op returns rather than opening a second handle; confirm whether a hard timeout/kill (cannot cancel C call safely) is acceptable as an alternative.
6. **Go 1.25/1.26 timing** — see `docs/reports/2026-12-19-architect-go-upgrade-window.md`; recommend a standalone toolchain bump at the start of Sprint 1 (validates CGO real-tag builds, unlocks synctest for aging/watchdog tests).
7. **Multiple output modules targeting the same device** — supported config model is one module (D6); decide whether config validation should reject duplicate `(backend, device)` targets or only warn.
