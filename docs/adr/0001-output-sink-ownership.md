# ADR-0001: Output sink ownership and per-module output arbiter

- **Status:** Accepted (implemented; Sprint 1 Output Arbiter landed; amended by ADR-0008 for pause/resume — scheduled v2.2); **superseded by ADR-0016 (proposed, 2026-12-21) upon acceptance**
- **Date:** 2026-12-19
- **Deciders:** architect (proposal for orchestrator/owner approval)
- **Supersedes:** None
- **Related:** ADR-0002 (bounded priority queue and preemption); ADR-0006 (optional sink device events and diagnostics); ADR-0008 (PAUSE/RESUME lease and sink semantics); `docs/reports/2026-12-19-architect-sink-queue-implementation-contract.md`; `docs/reports/2026-12-19-architect-prior-art-notes.md`; findings F-01, F-03, F-12, F-17, F-18 in `docs/reports/2026-12-19-architect-anamnesis.md`.

## 0. Changelog

- 2026-12-19 — Proposed. Defines the Sprint 0 stop-gap (per-module claim, claim-scoped terminal sink op, safe invalidate/close) and the Sprint 1 target (one Output Arbiter per output module owning the single sink handle and executing all device operations from one goroutine).
- 2026-12-20 — Accepted; implementation status recorded. The per-module Output Arbiter landed in `internal/dispatch/arbiter*.go` (single device-executor goroutine, per-utterance leases, priority/aging ordering, IMPORTANT preemption with residual Cancel, close fencing, device-loss reopen and wedge containment); see `docs/ARCHITECTURE_V2.md` "Sink lifecycle". Later deviations from the original Sprint 1 sketch are documented there (e.g. `ErrSinkStuck` wire mapping is terminal `703` on text / id-carrying `502` on binary, not retriable `502`).
- 2026-12-20 — Amendment (ADR-0008, implementation scheduled v2.2): the arbiter `Lease` interface gains `Pause(ctx)`/`Resume(ctx)` and `sinkLease` gains `paused`/`pauseApplied`; a paused lease remains the single active lease and holds the module. The device side is an optional `sink.PauseController` interface plus `Caps.Pausable` (additive public API); when a sink lacks the interface the arbiter holds the lease and stops writes without calling the sink. `handleWrite`/`handleDrain` reject while paused; preemption, cancellation, terminal state, device loss and lease release retain their existing authority over a paused lease. Also records that the implemented `Lease` already includes the `Wrote() bool` progress method absent from the original §2.1 sketch. Details, transitions and failure table: ADR-0008 §2.3/§2.5.
- 2026-12-21 — Supersession proposed by ADR-0016: one sink handle and one active lease per output module is replaced by process-wide output endpoints (one backend session each) with concurrent per-utterance streams for backends that declare `ConcurrencyShared`. ADR-0001's priority lanes/aging, strict-higher preemption, residual `Cancel`, close fencing, open timeout/backoff, device-loss reopen, stuck-op containment and prewarm single-flight are carried forward at endpoint/stream or slot granularity; this ADR stays in force until ADR-0016 is accepted. See ADR-0016 §2.9.

## 1. Context

### 1.1 Declared contract versus actual ownership

`pkg/api/sink/sink.go:35-41` defines the sink lifecycle `Open -> (Write.../Drain)* -> Close` and states explicitly that methods are **not** safe for concurrent callers: "the sink owns a single writer goroutine ... and the dispatcher drives Write/Drain from that one goroutine." `Close` may not overlap any other method (`pkg/api/sink/sink.go:120-122`).

> **Historical note (2026-12-20):** the pre-arbiter `internal/dispatch/sink.go`
> described in this section was removed when the Output Arbiter landed
> (`internal/dispatch/arbiter.go`, `internal/dispatch/arbiter_control.go`; see
> §0 Changelog and ADR-0006). The `sink.go` file/line citations below describe
> the pre-arbiter tree and are kept as historical context.

`internal/dispatch/sink.go` contradicted that contract in production:

- `sinkCache` opens and caches **one** `apisink.Plugin` handle per output module name (`internal/dispatch/sink.go:16-43,158-237`). Every triple worker that resolves to the same module receives the same handle; the comment at `internal/dispatch/sink.go:40-43` claims per-module serialisation that is not implemented.
- The only serialisation on the synthesis path is the per-engine gate (`internal/dispatch/dispatch.go:546-623`, acquired at `internal/dispatch/triple.go:427-428`). It is keyed by engine name. Two different engines configured to the same output module — the normal multi-engine setup, since every real engine advertises `SHARING_SHARED` — hold different gates and call `Write` (`triple.go:845`), `Drain` (`triple.go:543`), and `Cancel` (`triple.go:520`) on the same handle concurrently.
- `invalidate` (`internal/dispatch/sink.go:398-417`) unpublishes a handle and starts `Close` in a background goroutine without knowing whether another worker still holds the pointer. A worker can race `Close` with `Write`/`Drain`/`Cancel`, and a late opener can race a new open after the bounded `sink_close_wait` (`internal/dispatch/sink.go:274-282`).
- The test harness hides the bug: `concurrentRateSinkPlugin.Write` (`cmd/voicegod/integration_harness_4_12_test.go:196-201`) is mutex-protected and comments that "the SINK serialises internally ... the dispatcher does NOT serialise across triple workers". A concurrency-tolerant fake cannot detect a violation that only real sinks exhibit.

### 1.2 Backends assume a single upstream caller

- ALSA adapter: mutable `armedRate`/`streamOpen` with no lock (`plugins/output/alsa/apisink.go:34-41,106-145`); writer `cmdCh` has capacity 1 with comment "per-Sink there is one upstream caller (the triple worker)" (`plugins/output/alsa/writer.go:136-140`). The real backend has an additional `snd_pcm_drain`/`snd_pcm_drop` race being fixed in Sprint 0 item 8.
- JACK adapter: mutable `armedRate`/`streamOpen` (`plugins/output/jack2/apisink.go:37-49,107-160`), writer single-upstream assumption (`plugins/output/jack2/writer.go:202-205`), and `stop()` closing `cmdCh` while `submit()` may still send on it (`plugins/output/jack2/writer.go:868-901`) — a send-on-closed-channel panic if `Close` races a live `Write`.
- Device semantics: ALSA opens the configured `Device` string (`plugins/output/alsa/config.go:106`, e.g. `default` via PipeWire/Pulse/dmix or raw `hw:` which is exclusive and fails `EBUSY` on a second open). JACK opens a client (`plugins/output/jack2/backend_jack.go:224-246`; default client name `voicego`, `plugins/output/jack2/config.go:15-18,87`) and connects its two mono output ports to `system:playback_1` / `system:playback_2`. A second JACK client on the same ports is **summed** by the JACK graph, not serialised, and adds its own process callback, ring buffer, ports and RT load. The configured client name is used in logs/monitor, not `jack_get_client_name`, so an exact-name collision would silently appear as `voicego-1`.

### 1.3 Residual audio and lifecycle gaps

The cancel path calls `sink.Cancel` to discard buffered audio and reset the resampler (`internal/dispatch/triple.go:495-525`; rationale in `pkg/api/sink/sink.go:92-118`), but two paths omit it:

- `streamFailed` returns `(streamFailed, nil)` (`triple.go:526-537`, `triple.go:812`) so no `Cancel` runs after PCM was handed to the sink.
- `Drain` returning `context.Canceled`/`DeadlineExceeded` emits `OnCancel` and returns without calling `sink.Cancel` (`triple.go:542-547`).

Without an owner, "call `Cancel` before the next utterance's first `Write`" cannot be guaranteed either: another engine can be writing to the same handle while one utterance is being cancelled.

### 1.4 Constraints

- Hard invariant: `voicegod` links no TTS library; sinks remain in-process (`alsa_real`/`jack_real` build tags) for RT timing. The public `pkg/api/sink.Plugin` contract stays valid and was recently versioned/additive; this ADR does not change it.
- Latency targets: first audio chunk <= 50 ms after request, synth-start p99 <= 30 ms short utterances.
- Existing open robustness must be preserved: open runs under server-lifetime context, 1.5 s outer timeout (ALSA ignores ctx), exponential backoff 100 ms -> 2 s, at most two abandoned late opens per module, bounded wait for dropped handle close (`internal/dispatch/arbiter.go`; pre-arbiter `internal/dispatch/sink.go:102-109,255-325`).
- Shutdown currently closes sinks only if workers join before the shared grace context expires (`internal/dispatch/dispatch.go:466-504`).
- Lock order hazard already noted in the anamnesis: adding a per-module lock creates `engineGate -> module lock -> sinkCache.mu`; the reverse order can deadlock against a worker that acquires the module claim and then waits on an engine gate.

## 2. Decision

**Target model: option (a) — one sink handle per output module, owned and operated by a per-module Output Arbiter.** The arbiter serialises all device operations across engines/triples, grants one utterance lease at a time, owns open/reopen/invalidate/close, and applies the output side of priority/preemption policy. Rejected for now: (b) one handle per engine/triple and (c) per-purpose handles plus arbiter (see section 3).

Rollout is two-stage:

- **Sprint 0 stop-gap**: a per-module exclusive claim plus claim-scoped terminal sink operation and close fencing. It kills the data race and use-after-close immediately with minimal structural change, without adding preemption.
- **Sprint 1 target**: the Output Arbiter with a single device-executor goroutine, lease queue, preemption, device-loss recovery and metrics.

### 2.1 Sprint 0 stop-gap (exact contract)

The goal is a minimal, provably single-owner protocol that can ship in days and is replaced cleanly by the arbiter in Sprint 1.

**Invariants**

- **S0.1 Single owner.** At most one goroutine holds the claim for an output module at a time. With the claim held, that goroutine is the only caller of `Plugin` methods `Open`, `Write`, `Drain`, `Cancel`.
- **S0.2 Claim scope.** A claim is acquired immediately before the first `getOrOpen`/`Open` for an utterance (i.e. on the first PCM chunk, not while waiting up to 12 s for the first engine chunk) and released only after the utterance's terminal sink operation. The claim covers `Open`, all `Write`s, the single terminal `Drain` or `Cancel`, and any `invalidate` unpublish-then-close handoff. `PrewarmSink` also acquires the claim around `getOrOpen`.
- **S0.3 Terminal sink operation.** For every claimed utterance where at least one `Write` was issued:
  - clean EOF -> `Drain` (with request context);
  - client cancel, preemption, stream error, wedge timeout, `Write` error, or `Drain` returning an error/cancellation -> `Cancel` with a fresh bounded background context (not the already-cancelled request context; suggested 2 s), before releasing the claim;
  - on `Write`/`Drain` error the handle is invalidated (S0.4) and `Cancel` is attempted best-effort; if `Cancel` fails, the handle is still invalidated and the next utterance reopens;
  - if no PCM ever reached the sink (open failed, cancelled before first chunk), no terminal op is required (the `Plugin` contract defines `Cancel` on an idle sink as a no-op).
  - This fixes the two residual-audio omissions in `triple.go:526-537` and `triple.go:542-547`: `streamChunks` must return the opened sink to the caller on every result (not only `streamCancelled`/`streamDone`), and `processSegment` must run the terminal op while still holding the claim.
- **S0.4 Close fencing.** `invalidate` is called only by the claim holder after it has stopped calling the old handle. While holding `sinkCache.mu` it unpublishes (`e.s = nil`, creates `e.closing`) and records the handle to close; the background `Close` may start only after the old handle has no caller (the claim holder is the only possible caller). New `getOrOpen` continues to wait on `e.closing` up to `sinkCloseWait` as today. `closeAll` runs only after `Dispatcher.wg.Wait()` (no live workers, hence no claims). `Close` must never overlap a live `Open`/`Write`/`Drain`/`Cancel` on the same handle instance; the existing bounded wait for close before reopen is preserved.
- **S0.5 Cancellable wait.** Claim acquisition waits with `select` on the request/stream context and the dispatcher root context (one-slot channel semaphore, not `sync.Mutex`). A STOP/CANCEL while waiting returns `streamCancelled` -> `703 CANCELLED` without touching the sink. Shutdown cannot block on a claim because `rootCtx` cancellation unblocks waiters and active ops unwind through their contexts.
- **S0.6 Lock order.** Global order is `engineGate -> sinkClaim(module) -> sinkCache.mu`. Never acquire an engine gate while holding a sink claim; never acquire two module claims simultaneously; no plugin call under `sinkCache.mu`. The claim is acquired after the engine gate in Sprint 0 because `processSegment` already acquires the gate first.
- **S0.7 Prewarm.** `PrewarmSink` acquires the module claim with its caller context before `getOrOpen` and releases it after; concurrent prewarm + SPEAK on one module therefore serialise on the claim.

**Known Sprint 0 limitations (accepted until Sprint 1)**

- A worker waiting for a busy module holds its engine gate, blocking other voices of the same engine (already true today when a worker is blocked in `Write`).
- Cross-engine speech to one output module is serialised strictly by claim acquisition order; no priority ordering or preemption at the device.
- No fairness/aging for claim waiters.

### 2.2 Sprint 1 target: per-module Output Arbiter

One `OutputArbiter` exists per configured output module. It replaces the worker-facing use of `sinkCache`; the `pkg/api/sink.Plugin` interface and audio backends are unchanged.

**Architecture (two goroutines per module)**

1. **Control goroutine** — owns the state machine, the lease wait queue, priority/aging ordering, preemption decisions, open/backoff/invalidate policy, shutdown, and metrics. It never calls `pkg/api/sink.Plugin` methods.
2. **Device executor goroutine** — the sole caller of `Open`/`Write`/`Drain`/`Cancel`/`Close`. It executes exactly one device operation at a time, in the order commanded by control. Open may still run in a helper goroutine (to keep the 1.5 s outer timeout and late-open cap), but ownership of the resulting handle transfers to the executor only on a successful, non-abandoned open; the executor is the only goroutine that then calls the handle.

**Sketch (internal API, additive; names illustrative)**

```go
type LeaseRequest struct {
    Module    string
    ClientID  types.ClientID
    MessageID types.MessageID
    Priority  types.Priority
    Format    types.PCMFormat // first chunk's format, for the open/format check
}

// Lease is held by one triple worker for one utterance.
// Exactly one terminal call (Drain or Cancel) per lease that performed a Write.
type Lease interface {
    Write(ctx context.Context, chunk apisink.AudioChunk) error
    Drain(ctx context.Context) error
    Cancel(ctx context.Context) error
    Release()                 // idempotent; returns the device to the arbiter
    Preempted() <-chan struct{} // closed when the arbiter preempts this lease
}

type OutputArbiter interface {
    Acquire(ctx context.Context, req LeaseRequest) (Lease, error)
    Prewarm(ctx context.Context, module string, format types.PCMFormat) error
    Close(ctx context.Context) error
}
```

**State table (per module)**

| State | Entered on | Leaves on | Device actions |
|---|---|---|---|
| `Closed` | construction; `Close()` completed | — | none; `Acquire` returns `ErrShutdown` |
| `Idle` | successful `Open`; lease `Release` after clean terminal op | `Acquire`/`Prewarm` needing open or granting a queued lease -> `Leased`; device error -> `Recovering`; `Close` -> `Closing` | handle open, no user |
| `Leased(lease)` | control grants the highest-effective-priority waiter | lease terminal op + `Release` -> `Idle`; preemption -> cancel op ctx, `Cancel`, `Idle`; device error -> `Recovering` | executor runs `Write`/`Drain`/`Cancel` for this lease only |
| `Opening` | no handle and no backoff active; first `Acquire`/`Prewarm` | success -> `Idle` (grant waiter if pending); failure -> `Idle` with backoff window; timeout -> late-open tracked, still `Opening` bounded by `maxLateOpens` | `Open(ctx, cfg)` at configured device rate or first chunk format (existing Variant C rules) |
| `Recovering` | `Write`/`Drain`/`Cancel` error or `Cancel` failure | `Cancel` attempted (bounded), old handle unpublished, active lease failed -> next grant waits for dropped-handle close (`sinkCloseWait`) then `Opening` | invalidate; never close under a live call |
| `Closing` | `Close(ctx)` called | all leases released and executor idle -> `Closed` | executor runs `Close` once |

Additional rules:

- **Acquisition timing.** A worker calls `Acquire` when its first PCM chunk arrives (before the first `Write`, not before `Synthesize`). Engine cold start (e.g. piper model load up to 12 s first-chunk deadline) therefore never holds the device, and HTTP/2 flow control bounds the engine to roughly one chunk while the lease waits. `701 BEGIN` stays emitted when the first chunk arrives; whether it should instead mean "device audio started" is deferred to the latency-truth work (Sprint 1, separate task). If a worker is cancelled while waiting in `Acquire`, it emits `703 CANCELLED` and never touches the sink.
- **Lease ordering across triples.** The wait queue uses the same priority-lane + aging comparator as ADR-0002 (effective priority promoted one lane per 5 s of wait, FIFO within effective lane by arrival sequence). Same triple cannot have two live leases (its worker is single-threaded), so contention is cross-triple/cross-engine.
- **Preemption at the device.** Default policy: only a request whose priority is strictly higher than the active lease and satisfies `types.Preempts(new, active)` (in practice `IMPORTANT` over any non-`IMPORTANT`) may preempt an active lease, and it must wait for its own first chunk (Acquire timing). Control closes the active lease's `Preempted` channel and cancels the active op context; the executor's in-flight `Write`/`Drain` must return per the sink context contract; control commands `Cancel` to drop residual audio, then grants the preempting lease. The preempted worker observes cancellation, emits exactly one `703 CANCELLED`, and does not call terminal ops on its own (or calls `Lease.Cancel` idempotently); the arbiter guarantees `Cancel` ran before the next `Write`. If the active lease completed normally before observing preemption, it emits `702 END` and the preempting lease runs next; never both terminals for one message ID.
- **Residual audio.** Every lease that performed a successful `Write` ends with exactly one of `Drain` (clean success) or `Cancel` (every other ending). The arbiter executes `Cancel` before granting the device to the next lease. A `Cancel`/`Drain` error or `Cancel` failure invalidates the handle and reopens before the next lease so residual device state cannot leak into the next utterance.
- **Device-loss recovery.** On `Write`/`Drain` error the active lease fails with the existing error mapping (sink error -> `502` via `OnError`; engine-dead mapping unchanged), old handle is unpublished and closed after the op returns, queued leases remain queued and the next grant reopens through the existing retry/backoff/late-open machinery. A device that is down returns the cached open error to the active lease rather than blocking the queue indefinitely.
- **Wedged device op.** The sink contract requires `Write`/`Drain` to return promptly on context cancellation (`pkg/api/sink/sink.go:35-41,77-90`). If an op ignores cancellation beyond a bounded teardown budget (suggest 2 s, metric + ERROR log), the arbiter marks the module `Recovering/stuck`: it refuses new leases with `502 ERR INTERNAL` (documented, retriable) and does not open a second handle until the old call returns, so two callers can never share a handle. Recovery happens as soon as the op returns, using the late-result closer pattern.
- **Shutdown.** `Dispatcher.Shutdown` cancels clients/root context first; workers unwind terminal ops and release leases; `arbiter.Close(ctx)` stops admissions, waits for leases up to the phase budget (Sprint 1 shutdown-phase task gives it its own deadline), and closes the handle from the executor only after no call is live. If the phase budget expires, the arbiter abandons the close the same way a late open is abandoned (never close under a live call); process exit releases OS resources.
- **JACK client naming.** One JACK client per module: configured `Extra["client_name"]` if set, otherwise `voicego` for the default module and `voicego-<module>` for additional modules (avoiding `voicego-1` suffix drift). The actual registered name from `jack_get_client_name` is used in logs/monitor diagnostics (aligns with Sprint 0 native fix item 8). No per-triple/per-engine JACK clients.
- **Device exclusivity across modules.** The arbiter owns one module name; two output modules configured against the same underlying ALSA device or JACK server/ports are distinct handles and not serialised by one arbiter. Single-module configuration is the supported model (SPEC_V2 D6 single global sink, `docs/SPEC_V2.md:768-773`); duplicate `(backend, device)` target validation is recommended in config validation and a documented operator rule.

**Interface and invariant preservation**

- `pkg/api/sink.Plugin` is unchanged (still single-owner, non-concurrent-safe); the arbiter makes its precondition true for every implementation.
- Hard invariant unchanged: no TTS library linked into `voicegod`; sink build tags unchanged.
- `sink.ErrFormatMismatch` / `errFormatMismatchInternal` semantics (channels/encoding pinned, rate pinned only if not `StreamConfigurable`) carry over to lease `Acquire`.
- Existing open-timeout/late-open/backoff/close-wait constants and behavior carry over into the arbiter's open path.

## 3. Alternatives considered

### (a) Serialize per sink with a lock/arbiter across engines — **chosen**

Single handle per module preserves device exclusivity, zero extra open cost, one JACK client, and makes single-owner enforcement tractable. Split into stop-gap claim (Sprint 0) and arbiter (Sprint 1).

### (b) One sink handle per engine or per triple — **rejected**

- Per triple makes resource use unbounded with clients/voices; every utterance could pin an OS thread, device buffer, resampler and (on JACK) a client, ring buffer, two ports and a process callback.
- Per engine (4-6 handles) still opens the device multiple times. ALSA raw `hw:` returns `EBUSY`; ALSA `default` via dmix/PipeWire mixes the streams (overlapping speech rather than serialised audio); JACK sums all clients connected to `system:playback_1/2`, so two engines speak over each other.
- Multiple JACK clients collide on the default `voicego` name (`JackNameNotUnique` suffix), making diagnostics and routing unstable.
- Closing/reopening per engine multiplies device churn and underrun risk; residual audio across engines remains uncoordinated, and there is no single place to implement preemption/priority.
- Per-engine handles could be revisited only under a future mixing model (e.g. PipeWire per-stream clients) with a dedicated design and measurements.

### (c) Per-purpose handles plus output arbiter — **rejected for Sprint 1**

There is no second device purpose today that needs its own open handle (no monitoring/probe/cloud handle; JACK underrun monitoring lives inside the writer). Opening more handles multiplies device contention and invalidates ALSA exclusivity assumptions. If a future purpose appears (e.g. a wall-clock prewarm handle or a separate monitoring output), it can be added additively behind its own arbiter; it does not justify splitting today.

### Plain per-module mutex held for a whole utterance without an arbiter — **stop-gap only**

Simplest race fix and chosen for Sprint 0, but it has no cancellable wait unless built as a semaphore, no priority/preemption at the device, no device-loss queueing policy, and still lets any worker call plugin methods directly. It is the stepping stone, not the target.

### Worker-held token calling plugin methods directly versus executor-goroutine ownership — **executor chosen**

Handing each op to a control + device-executor pair adds a channel round-trip per PCM chunk (order of 1 microsecond or less, negligible against a 50 ms first-chunk budget and 10-50 ms chunks). In exchange, only one goroutine can ever call the plugin, Close/open fencing is local to one goroutine, preemption and device-loss handling have one decision point, and metrics/format policy live in one place. A token model is lower latency but leaves device calls spread over N worker goroutines and makes preemption/close races structural again.

### Mixing multiple streams inside the sink (ducking/mixing) — **out of scope**

Current backends implement one stream at a time (single resampler, single ring/stream state). True mixing would require a new sink API (per-stream handles or mixer interface), a mixer design, and a separate ADR with latency/underrun/CPU measurements; not required to fix the race or to support serialised accessibility speech.

## 4. Consequences

### Positive

- Eliminates the P0 data race, interleaved audio, `Close`-under-live-`Write`, and JACK send-on-closed-channel hazard for the supported configuration.
- Guarantees residual audio is dropped (`sink.Cancel`) before the next utterance on cancel, error, wedge, drain-cancel and preemption paths.
- One deterministic owner for open/reopen/backoff/invalidate/close, with a natural place for device-loss recovery, wedged-op containment, metrics and future mixing.
- Preserves the `pkg/api/sink` contract unchanged and keeps sinks in-process behind existing build tags.

### Costs and trade-offs

- Cross-engine speech to the same output module is serialised: a long utterance from engine A delays engine B's audio until A drains, unless B is `IMPORTANT` and preempts (Sprint 1). This matches one-device/one-voice semantics but is a visible scheduling constraint; document in `docs/ARCHITECTURE_V2.md`/`WIRE_DIVERGENCES.md` if observed by clients as delayed 701/audio.
- Sprint 0 waiting workers hold the engine gate while waiting for the module claim, so a busy device can block another voice on the same engine. Sprint 1 should acquire the arbiter lease after the gate as decided here, or make the wait explicit/cancellable; measure the `CANCEL` latency while queued.
- Existing tests that used the mutexed fake as evidence of safe concurrency must be updated to a non-thread-safe detector; `concurrentRateSinkPlugin` comments claiming sink-internal serialisation are wrong and must change.
- Sprint 1 adds two goroutines per output module and one channel round-trip per chunk; expected impact is sub-millisecond, to be verified at the first-chunk stop point.
- If a plugin op ignores context cancellation, the module is unavailable (503/502 to new SPEAKs) until the op returns; this is safer than opening a concurrent handle but requires the native cancellation fixes (JACK `submit` interrupt, ALSA writer cancel) to keep the window small.

### Failure modes summary

| Failure | Sprint 0 behavior | Sprint 1 behavior |
|---|---|---|
| Two engines speak to same module | Serialised by claim; second waits on claim (cancellable), holds engine gate | Queued lease; priority + aging; `IMPORTANT` may preempt active non-`IMPORTANT`; residual dropped via `Cancel` |
| Device open down/busy | Existing backoff; claim released; error to client | Same, owned by arbiter; queued leases fail fast during backoff |
| Device lost during Write/Drain (`ENODEV`) | Terminal `Cancel` attempted, invalidate unpublishes, close after release; next SPEAK reopens | Same; active lease gets 502, queued leases continue and reopen fresh handle |
| `Cancel` fails after error | Handle still invalidated; next SPEAK reopens | Same; module enters Recovering |
| Sink op ignores ctx | Worker remains stuck holding claim; no concurrent corruption | Module marked stuck; new leases refused until op returns or shutdown; no second handle |
| Shutdown with speech active/waiting | Root ctx cancels waiters/ops; workers release claims; `closeAll` after `wg.Wait` | `arbiter.Close` waits leases up to its phase budget, then executor closes if idle; never closes under live op |

## 5. Metrics / how to validate

This is not a contested choice requiring a bake-off. If the owner later wants concurrent mixing (multiple engines audible simultaneously), that needs a separate sink API design and a bake-off; measurable criteria would be first-chunk latency, underrun rate, CPU, and mixing latency.

Validation tests (must exist before merging each stage):

- **Sprint 0**
  1. `-race` test with a deliberately **non-thread-safe** fake sink (plain `busy` flag + violation counter; asserts no `Write`/`Drain`/`Cancel`/`Open`/`Close` entry while another is active, and that each utterance's writes are contiguous). Two engines/triples share one module; concurrent SPEAKs both complete; violation count 0; max concurrent entries 1 under `go test -race`.
  2. Claim cancellation: while A holds the module claim in a blocking Write/Drain, B's SPEAK is CANCELled; B replies `703` within a bounded time without touching the sink; A completes `702`.
  3. Close fencing: A's Write triggers device loss while B waits; old handle is not closed while A is in a call; B reopens a fresh handle and succeeds; exactly one `Close` per instance; no Close/Write overlap (reuse/extend `internal/dispatch/sink_recover_test.go` device instrument).
  4. Residual audio: sink blocks in `Drain`; CANCEL; assert sink `Cancel` called exactly once before claim release and before next utterance's first `Write`, `703` emitted; same for stream error/wedge path (no `Drain`, `Cancel` called when PCM was written).
  5. Shutdown: active speech plus a worker waiting on the claim; `Dispatcher.Shutdown` returns within budget, both workers exit with `703`, claims released, `closeAll` runs, no goroutine leak.
  6. Prewarm concurrent with SPEAK does not overlap Open/Write.
  7. `make gate` includes real-tag compiles; extend `make race` to `internal/dispatch`, `cmd/voicegod`, `plugins/output/*` pure-Go packages; live-test (separate `/live-test` script) on ALSA null/loopback with two engines concurrently: serialised audio, no garble, JACK client name matches actual registered name.
- **Sprint 1**
  8. Single-caller structural test: instrument fake sink to record caller goroutine ID; all calls come from one executor goroutine; `Acquire`/`Prewarm`/`Close` never call the plugin directly.
  9. Lease queue: priority + aging ordering; FIFO within effective lane; `IMPORTANT` preempts active non-`IMPORTANT` lease; cancel-to-silence time measured (target <= 200 ms p99 with a cooperative backend); preempted lease emits exactly one `703` and residual `Cancel` runs before next lease's first `Write`.
  10. Device loss mid-utterance: active fails, queued lease reopens fresh handle and completes; no Close overlap.
  11. Wedged-op containment: fake sink ignoring ctx for N seconds; new leases fail fast (no concurrent handle access), recovery after return; shutdown bounded.
  12. Preemption/cancel/close interleavings under `-race`; synctest-driven timer tests (Go 1.26.12 toolchain adopted 2026-12-20).
  13. Metrics: sink open/close counts, open failures, late opens, lease wait time, cancel-to-silence, residual `Cancel` calls, stuck-module count, Close overlap (must stay 0).
