# ADR-0008: Real PAUSE/RESUME with optional sink pause

- **Status:** Accepted (design frozen 2026-12-20; implementation scheduled in v2.2, see `docs/reports/2026-12-20-architect-v2.2-plan.md`)
- **Date:** 2026-12-20
- **Deciders:** architect (v2.2 architecture wave)
- **Supersedes:** None (implements the deferred G9 contract in `docs/reports/2026-12-19-architect-ssip-conformance-contract.md:713-762`; resolves its Q5 with the lease-hold limitation in §2.8)
- **Related:** ADR-0001 (output sink ownership; amended by §2.5), ADR-0002 (bounded priority queue; pause integration §2.2), ADR-0006 (additive sink API precedent), ADR-0007 (plugin contract), `internal/server/session.go`, `internal/dispatch/{dispatch,triple,arbiter,arbiter_control}.go`, `pkg/api/sink/sink.go`, `internal/ssip/{codes,writer}.go`, `plugins/output/{alsa,jack2,null}/`, upstream speech-dispatcher `src/server/{parse.c,speaking.c}` (`687292c`).

## 0. Changelog

- 2026-12-20 — Accepted. Defines SSIP-visible PAUSE/RESUME semantics (scopes, `211`/`212`, `704`/`705`, notification snapshots, cancellation/preemption interactions), per-client dispatcher pause state and worker request phases, the optional additive `sink.PauseController` interface and `Caps.Pausable`, arbiter lease pause/halt rules (including lease-hold limitation), ALSA/JACK null behaviour, watchdog suspension, and timing/test criteria.

## 1. Context

PAUSE/RESUME are currently wire stubs: `internal/server/session.go:986-998` parses the scope and replies `211 OK PAUSED` / `212 OK RESUMED` without changing any state or emitting events. The event codes (`internal/ssip/codes.go:99-100`), writer formatting (`internal/ssip/writer.go:126-137`), notification bits (`internal/types/notification.go:15-16`, `:33-35`) and tests for codes exist, but nothing generates `704`/`705`. Clients (libspeechd `spd_pause_all`/`spd_pause_uid`, Python `pause`/`resume`) expect audio to stop and resume; Orca 48.1 does not use PAUSE/RESUME in its callback map, so the change is low-risk for the primary client but visible to others.

The layers below the session are not pause-aware:

- The dispatcher (`internal/dispatch/dispatch.go`) has no pause state; `tripleWorker.run` pops pending requests unconditionally and `streamChunks` (`internal/dispatch/triple.go:1032-1290`) continuously drains the gRPC `Synthesize` stream into the sink until EOF or cancellation. Watchdogs (`firstChunkDeadline` 12 s, `interChunkDeadline` 3 s, `triple.go:1064-1079`) run on wall-clock timers and would mark a long pause as an engine wedge.
- `pkg/api/sink.Plugin` (`pkg/api/sink/sink.go:46-127`) has no pause operation; sinks only stop producing when the host stops calling `Write`. Both real sinks can hold queued audio (ALSA hardware buffer, JACK ringbuffer), so a host-only stop leaves that audio playing and then playing silence; on JACK the ring underrun counter also increments while starved. ALSA's hardware buffer is small (30 ms default), JACK's ring can be up to 8 periods (~170 ms at 1024 frames @ 48 kHz).
- The output arbiter (`internal/dispatch/arbiter.go:57-67`) grants one active lease per module; `Lease` has `Write`, `Drain`, `Cancel`, `Release`, `Preempted` and `Wrote` but no pause/resume. Under a pause the active utterance keeps its lease, so other clients' speech on the same output module waits (the known Phase A limitation from the conformance contract §4.4/Q5).

The conformance contract proposed a host-only Phase A pause with a documented lease-hold limitation, and flagged full sink pause (Phase B) as an optional larger follow-up. v2.2 implements Phase B (optional sink-level pause) while keeping the lease-hold limitation; §2.8 states what remains out of scope.

## 2. Decision

### 2.1 Wire contract (SSIP Layer 1)

- **Scope grammar:** PAUSE and RESUME use the shared scope parser (`parseScopeArgs`, `session.go:1129-1153`), identical to STOP/CANCEL: omitted token or `self` targets the caller; `all` targets every live session (including the caller) at the time of the command; a positive decimal integer is a **client UID** (the value from `HISTORY GET CLIENT_ID`), never a message id. Numeric `<= 0` → `406 ERR ID DOESNT EXIST`; any other token → canonical `514 ERR PARAMETER INVALID` / legacy `410 ERR INVALID PARAM`; an unknown positive UID is a successful no-op. Missing scope is accepted as `self` (the documented lenient voicego divergence, C-3/Q3).
- **Replies:** `211 OK PAUSED` for PAUSE, `212 OK RESUMED` for RESUME (`ssip.CodeOKPaused`, `ssip.CodeOKResumed`), on the session's reply stream after the dispatcher pause state for all targets has been updated. Reaching an idle/unknown target still replies success.
- **State is level-triggered per client, persisted in the dispatcher until changed or the client is cancelled/disconnected.** `PAUSE self` on a client with no active messages still prevents that client's later SPEAKs from starting until `RESUME`. `PAUSE all` does not create persistent global state: sessions created after it start unpaused. Duplicate PAUSE is idempotent; RESUME when not paused is a no-op replying `212`.
- **Events:**
  - `704 PAUSED` and `705 RESUMED` are emitted per message, with the message's `msg_id` and owner `client_id`, gated by the message's admission-time notification snapshot bits `NotifyPause` and `NotifyResume` (`internal/types/notification.go:15-16`; set with `SET NOTIFICATION <event> on|off`, snapshot semantics C-2/C-6). Notification defaults remain off; no 704/705 is emitted for a client that did not subscribe.
  - `704` is emitted only for a message that has already crossed the BEGIN transition (`701` emitted, or would have been emitted if subscribed) and is still active when the pause is applied. A message that is queued, or active but not yet begun, is held without any `704`/`705`; when resumed it starts normally (`701`, audio, `702`).
  - Each observed transition of a started active message into paused emits exactly one `704`; resuming that message emits exactly one `705`, then audio continues without a second `701`. A message may pause/resume multiple times; each episode emits one `704` and (if resumed) one `705`.
  - A message paused then cancelled/stopped/preempted/terminated emits `704` (if already emitted) then one terminal `703` (or the failure terminal), and **no `705`**. A message that ends before RESUME emits `702` (or failure) while paused only under the terminal-wins rule below; no `705` after terminal.
  - Events are advisory (`session.event`) like `701`/`700`; terminal events stay critical. FIFO writer ordering guarantees per-message order `225` → `701` → `704` → `705` → … → terminal, and `704` before `703` when the worker observed the pause before cancellation. Reply-vs-event order (`211`/`212` vs `704`/`705`) is unspecified, matching STOP/CANCEL reply-vs-`703`.
  - Because pause is level-triggered, if PAUSE and RESUME are both processed before the worker observes the paused level (a very fast PAUSE→RESUME pair), no `704`/`705` is emitted and the message may continue without a glitch. A worker never emits an unmatched `705`; `705` requires an active observed pause episode for that message.
- **`STOP` and `CANCEL` clear the pause gate** for their target client(s) as well as cancelling (G8; §2.7). After `STOP` while paused, the active message ends `703` and surviving queued messages start. `CANCEL` cancels active + queued and clears. Disconnect cleanup (`CancelClient`) and `CANCEL all` clear pause state. `RESUME` on a client that is being stopped is irrelevant: cancellation wins.
- SSIP `SET PAUSE_CONTEXT` is an unrelated stored session parameter (`session.go:1550-1560`) and is unchanged.

### 2.2 Dispatcher and session API, state and transitions

**Public/internal API additions:**

```go
// internal/dispatch/dispatch.go
// Optional additive event interface (existing EventSink implementations stay valid).
type PauseEventSink interface {
    OnPause(types.MessageID)
    OnResume(types.MessageID)
}

func (d *Dispatcher) PauseClient(clientID types.ClientID)
func (d *Dispatcher) ResumeClient(clientID types.ClientID)
```

`PauseClient`/`ResumeClient` update or create the client's pause state under `pauseMu`, close the old broadcast channel to wake all waiting workers, and return. They never block on an engine, sink, or worker. `PauseClient` when the dispatcher is shut down is a no-op (the session is tearing down). `EventSink` itself is unchanged; `session` implements `PauseEventSink` (`var _ dispatch.PauseEventSink = (*session)(nil)`). Workers call `safeOnPause`/`safeOnResume`, which type-assert the sink, recover panics like the other `safeOn*` helpers, and are no-ops for sinks that do not implement the interface.

Session changes:
- `PAUSE`/`RESUME` handlers replace the ack-only block (`session.go:986-998`): parse scope; call `s.pauseScope(scope)` / `s.resumeScope(scope)`; reply `211`/`212`.
- `pauseScope`/`resumeScope` resolve targets with `scopeTargets(scope)` (`session.go:1575-1594`, live-session snapshot from `Server.sessionsSnapshot`/`sessionByID`, caller always included in `all`, nil for unknown UID) and call `s.srv.dispatcher.PauseClient(t.id)` / `ResumeClient(t.id)` for each. Unknown UID → nil slice → success no-op. No lock is held across the dispatcher calls (matches `SET` scope handling).
- Add `activeMaskFor(msgID) (types.NotifyMask, bool)` (read under `activeMu` without deleting) used by `OnPause`/`OnResume`; if the message is no longer active (terminal already processed) the event is dropped, preserving exactly-one-terminal and no events after terminal. Each event uses the snapshot bit and enqueues `704`/`705` via `s.event`.
- Session cleanup already calls `dispatcher.CancelClient(s.id)`; that path clears pause state (§2.7).

Dispatcher pause state:
- A `clientPause` object per `ClientID`: `mu`, `paused bool`, and a broadcast channel `changed chan struct{}` closed and replaced on every state transition. `state() (paused bool, ch <-chan struct{})` returns a consistent snapshot; waiting code loops `for { paused, ch := p.state(); if !paused { break }; select { case <-ctx.Done(): ...; case <-ch: } }` so a transition cannot be missed. No polling, no per-worker timers.
- `pauseMu` is a leaf lock and is never held while taking `Dispatcher.mu`, `worker.stateMu`, or calling event sinks. `worker.stateMu` is never held while waiting for pause/resume. Existing global lock order `Dispatcher.mu -> worker.stateMu` is unchanged.
- Entries are created lazily by `PauseClient` or by worker lookup for an admitted client; they are removed on `CancelClient` (after retiring that client's workers) and on `CancelAll`. `StopClient`/`StopAll` set `paused=false` (broadcast) without deleting entries needed by surviving workers. `ResumeClient` creates an unpaused entry or clears an existing one.
- No change to `Enqueue`, admission callbacks, queue bound, lane ordering, aging or preemption rules (ADR-0002). A paused client's `SPEAK` is still admitted (225 queued under the admission lock, same queue-full behavior); the worker simply does not start it until resumed.

Worker state and rules:
- `tripleWorker.run` (`triple.go:344-390`): before `popNextActive()`, if the worker's client is paused, it waits on the pause change channel (and `quit`), leaving lanes untouched. Pending messages remain queued (they are not active and receive no events). Aging/priority visibility is unchanged; a resumed client's worker pops by the existing aging/priority rule. Idle TTL never removes a worker with pending requests (already guarded by `pending > 0`).
- Each active request carries across pause/retry attempts: `begun bool` (the message crossed the first-chunk/empty BEGIN transition and `701` was issued; session may suppress the frame per notification mask, but the worker's state is independent) and `pauseEpisode bool` (a `704` was emitted for the current pause episode). Message ID, notification snapshot and events are unchanged across retries.
- `processSegment` returns an outcome extended with `segPaused` (new) in addition to done/cancelled/failed, and propagates the update to `begun`. One `Synthesize` attempt is abandoned and retried after resume only when no PCM has been written in that attempt:
  1. **No lease/audio yet (pre-Write):** an attempt-wide `attemptCtx` is derived from `reqCtx` (`context.WithCancel(reqCtx)`); before the first successful `lease.Write` a single watcher goroutine per attempt waits on the pause state's `changed` channel and cancels `attemptCtx` when paused (never cancels `reqCtx`). Every blocking step (gate wait, `EnsureReady`, `Synthesize` open, first `Recv`, `Acquire`) observes `attemptCtx`. On pause, the attempt cancels the plugin utterance (existing fire-and-forget `Cancel`, §2.6), releases the engine gate, releases (and if acquired, cancels with no audio written) any lease, stops the watcher and waits for it (bounded, no leak), and returns `segPaused`. If `begun == false`, no `701`/`704`/`705` are emitted; on resume the request restarts its attempt. If `begun == true` (a previous attempt or segment emitted `701`), the process loop runs the pause episode: emit `704` once (if not already this episode), wait for resume/cancel, emit `705` and retry from the start with `begun == true` so no second `701` is emitted (no audio was written before the pause, so nothing is replayed audibly).
  2. **Pause during an in-flight first `Write`:** the `Write` is allowed to complete or fail (it is bounded by sink backpressure; pause does not cancel `reqCtx`). On success the request is in-audio; subsequent pause handling uses the lease path (3). If the Write fails, the normal failure/cancel classification runs; pause does not turn a failed Write into a pause.
  3. **In-audio (lease held, at least one `Write` issued):** the streaming loop checks pause at the top of each iteration before selecting on the next `Recv`, and also after a `Select` returns a result (a concurrently arrived chunk or EOF is stashed as a single `pending` result until resume; it is not processed while paused). On observing paused:
     - call `lease.Pause(ctx)` (arbiter §2.5; host fallback if the sink has no `PauseController`). If the call returns because of cancellation/preemption/lease revocation, take the cancel path (no `704`/`705`, terminal `703`). A non-context error is a stream failure: terminal error event, plugin cancel, lease cancel, no `704`.
     - if the pause state is already unpaused when `Pause` returns, call `lease.Resume(ctx)` and continue without emitting events (coalesced PAUSE/RESUME).
     - otherwise emit `OnPause` once (guarded by `pauseEpisode`), stop and drain `recvTimer` (watchdogs suspended; a timer firing concurrently with pause is discarded, not a wedge), and wait on: `reqCtx.Done()`, `lease.Preempted()`, and the client pause change channel. While waiting the worker does not read `recvCh`; the `recvPump` goroutine remains blocked in `Recv`/channel send and HTTP/2 flow control stalls the engine.
     - on resume (`paused == false`, context live, lease not preempted): call `lease.Resume(ctx)`. On success emit `OnResume`, clear `pauseEpisode`, reset `recvTimer` to the full `interChunkDeadline` (not the remaining pre-pause budget), process any stashed `pending` result, and continue. On cancellation/preemption before or during `Resume`, do not emit `705`; take the cancel path. On a non-context `Resume` error, emit the failure terminal (no `705`), cancel the lease and plugin utterance.
     - on cancellation/preemption while paused: wake immediately, do not call `Resume`, do not emit `705`; emit `703` via the normal cancel path (exactly one terminal). `704` already emitted remains valid. The arbiter/sink `Cancel` path clears the sink's paused state.
  4. **Between segments (segmentation is opt-in via `VOICEGO_SEGMENT_SPEAK=1`):** the process loop checks pause before starting the next segment. If `begun` is true, it may emit `704`/`705` around the wait; if not, it parks without events. The final segment still produces a single terminal event; a pause between segments does not duplicate `701`/`702`.
  5. **Empty/whitespace SPEAK:** if already popped, the existing empty path emits `701`+`702` synchronously (terminal wins); if still queued while paused, it waits like any request. No `704`/`705` for an empty request.
  6. **Drain (EOF processed):** EOF is processed only while not paused (stashed if it raced a pause). Once `lease.Drain` starts, terminal wins: a PAUSE arriving during Drain does not emit `704`/`705` and does not defer `702 END`; the pause state remains set for the client's future messages.
- **Attempt-unique utterance IDs:** `utteranceID` (`internal/dispatch/synth_grpc.go:62-68`) gains a monotonic attempt/segment suffix (e.g. `u-<client>-<msg>-<attempt>`), used for both that `Synthesize` call and its matching best-effort `Cancel`. This prevents a queued or late fire-and-forget Cancel from a paused/abandoned attempt from matching the resumed retry (ADR-0007 §2.2 rule 6). Plugin implementations already treat the ID as opaque and guard with generation checks.
- **Ordering invariants preserved:** 225 precedes any `701`/`704`/`705`/terminal for the message (admission callback unchanged; the worker cannot emit before the callback under the same lock); terminal occurs exactly once; no `701` after terminal; no `705` after terminal; no `704` after terminal; `704 < 705 < terminal` within an episode; a message never has two active leases or two simultaneous pause episodes. Pause/resume callbacks run on the worker goroutine and never hold `stateMu`/`pauseMu`.
- `PauseEventSink` events fire synchronously from the worker (session enqueues non-blocking as for other events); `safeOnPause`/`safeOnResume` recover panics per the defensive contract.

### 2.3 Optional sink API addition

Additive public API in `pkg/api/sink`:

```go
// pkg/api/sink/pause.go (new)
// PauseController is an optional additive extension implemented by sinks that
// can stop and continue an active stream without discarding queued audio.
// Callers type-assert a Plugin to PauseController; required Plugin methods are unchanged.
type PauseController interface {
    Pause(ctx context.Context) error
    Resume(ctx context.Context) error
}
```

Add `Caps.Pausable bool` to `pkg/api/sink.Caps` (`pkg/api/sink/sink.go:174-182`), next to `StreamConfigurable`/`EventSource`. The interface assertion is authoritative at runtime; `Caps.Pausable` is advertised metadata for diagnostics (`Info()` before Open) and tests. Built-in sinks set it true iff they implement `PauseController`.

Contract for implementations (documented on the interface):
- **Calling discipline:** the sink is single-owner/non-concurrent (`pkg/api/sink/sink.go:35-41`); the arbiter calls `Pause`/`Resume` from its single device-executor goroutine, serialized with `Write`/`Drain`/`Cancel`/`Close`. The arbiter only calls `Pause` after at least one successful `Write` on the current stream and before the terminal `Drain`/`Cancel`; `Resume` only after a successful `Pause` and before terminal `Drain`/`Cancel`. Implementations must nevertheless be idempotent and safe if a direct caller calls `Pause` with no active stream (no-op nil) or `Pause` twice / `Resume` when not paused (no-op nil).
- **Pause:** stop rendering audio promptly. Preserve queued samples and playback position where the backend supports it; if the backend cannot pause its clock, the implementation may discard at most the already-queued hardware buffer so output stops promptly and the next `Write` after resume starts a clean continuation (never garbage, stale resampler state, or a hang). Must not block longer than `ctx` and must be bounded; honour `ctx` cancellation. Must not count paused silence as an underrun/xrun. Must not allocate, log or enter Go from a real-time callback.
- **Resume:** continue from the retained position (or begin cleanly after fallback discard) and return once playback can proceed. Idempotent; no-op if not paused. Must not reset retained audio/resampler state when pause preserved it.
- **Terminal operations while paused:** `Cancel` must always be accepted, discard queued audio and clear paused state (subsequent `Resume` is a no-op; next `Write` starts fresh). `Drain` must work while paused: it resumes the output first, then drains to completion (it must not wait on a frozen device). `Close` must release resources and clear paused state. `Pause`/`Resume` on a closed/unopened sink return an error (consistent with Write/Drain/Cancel wrappers).
- **Errors:** `ctx.Err()` when cancelled; any other error is a device error. The arbiter marks the handle broken on non-context errors and surfaces the error to the worker, which terminates the utterance as a stream failure (no `705`).
- **Null sink:** implement a no-op `PauseController` (`Pause`/`Resume` return nil) and `Caps.Pausable = true`, so the arbiter/session pause path is exercised without audio hardware and the built-in sinks are uniform.
- **Host fallback:** if a sink does not implement `PauseController` (including third-party/test fakes), the arbiter still accepts `Lease.Pause`/`Resume` and holds the lease: the worker stops writing, the buffered audio plays out naturally (≤ sink buffer + chunk), and output is silent until the host resumes writing. No sink call is made. No pause-induced underrun is attributed to the sink by the arbiter; a sink that itself detects underruns while starved may report them (documented). JACK and ALSA always implement the interface in v2.2, so fallback is for null/third-party sinks only.

### 2.4 ALSA and JACK implementation contracts

**ALSA (`plugins/output/alsa`):**
- `APIPlugin` implements `PauseController` and sets `Caps.Pausable = true` (`Info()` at `apisink.go:71-82`); `Pause(ctx)`/`Resume(ctx)` submit new writer commands (`cmdKindPause`/`cmdKindResume`) to the existing pinned writer goroutine so every libasound call remains on the thread-affine writer (`writer.go:76-98`, `stub/real` backends). `APIPlugin` serializes access like Write/Drain/Cancel; pause does not change `streamOpen`, `armedRate` or the resampler rate.
- Writer state: add `paused bool` (writer-goroutine-local) and per-stream pause outcome. `Pause`:
  - if already paused or no stream is armed/active: mark/return nil (no-op for direct callers);
  - on the real backend, call `snd_pcm_pause(pcm, 1)`. If it succeeds, the hardware clock stops and the buffer/position is preserved exactly; record hardware-paused.
  - if `snd_pcm_pause` fails (unsupported hardware/driver, or a recoverable state error): fall back to `snd_pcm_drop` (prompt silence; discards the queued hardware buffer), reset the front-stage resampler, record `needsPrepare = true` and re-arm the stream for continuation (next `Write` after resume prepares the PCM and applies the preserved `armedRate` without prefill; keep `uttFrames` intact for the drain deadline and do not emit a new utterance BEGIN). If `drop` also fails, return the error.
  - mark `paused = true` and return. A failed pause leaves `paused=false` and returns the error.
- `Resume`:
  - if not paused: no-op nil;
  - hardware-paused: call `snd_pcm_pause(pcm, 0)`; on error try the drop/re-arm fallback; return nil on success;
  - soft-paused fallback: clear paused and return; the next `Write` re-arms/`snd_pcm_prepare`s as needed.
- Stub backend: the fake `pcmHandle` gains a paused flag so tests can observe that pending frames are not consumed while paused (and that pause/resume do not fabricate underruns); `pause`/`drop` helpers return deterministic results for supported/unsupported cases.
- `Drain` while paused: clear paused and resume the hardware/soft path first, then run the existing resampler-tail/silence-pad/`snd_pcm_drain` sequence. `Cancel` while paused: clear paused (`snd_pcm_pause(0)` best-effort first if hardware-paused), then run the existing `snd_pcm_drop` + resampler reset + `needsPrepare` teardown. `Close`/shutdown: clear paused (best-effort resume not required; close the PCM cleanly on the pinned thread).
- Position/quality guarantee: with hardware pause, exact sample position and resampler state are preserved; with fallback, at most the queued device buffer (default 30 ms + downstream plug buffering) is dropped and playback resumes at the next host chunk with a reset filter. No xrun/underrun is counted while paused.

**JACK (`plugins/output/jack2`):**
- `APIPlugin` implements `PauseController` and sets `Caps.Pausable = true` (`Info()` at `apisink.go:104-114`), submitting writer commands like ALSA; writer changes do not reset the resampler, `streaming`, prefill state or `utterFrames` on pause/resume.
- C RT shim (`backend_jack.go:22-150,287-300`): add `_Atomic int paused` and `voicego_jack_set_paused(ctx, int)`. The process callback loads `active` first (acquire), then `paused`:
  - `active == 0`: existing idle/cancel discard branch (zero ports, discard ring, no underrun).
  - `paused == 1`: zero both output ports and return 0. Do **not** read or advance the ringbuffer, do **not** increment underruns. Ring contents and read pointer are frozen, so resume is sample-exact.
  - `active == 1 && !paused`: existing read/play/underrun branch unchanged.
  The callback remains allocation-free, lock-free and RT-safe; no Go calls are added.
- Writer `Pause`: if already paused/no streaming, no-op nil; call `handle.setPaused(true)`, set `paused=true`, return. Audio goes silent at the next process callback (≤ one period); the ring retains its queued samples. `Resume`: if not paused, no-op; call `handle.setPaused(false)`, clear paused, return; the RT callback resumes reading from the same read pointer. If the host has not yet supplied the next chunk, a genuine underrun after resume may occur only once playback resumes and the ring actually empties; nothing is counted while paused.
- `Drain` while paused: clear `setPaused(false)` first, then existing ring-empty barrier/trailing periods/`setActive(false)`. `Cancel` while paused: clear paused in the cancellation path (setActive(false) discards ring as today; also clear the atomic paused flag so no stale state survives); resampler reset/streaming=false as today. `Close`/shutdown: stop writer/monitor as today; handle close frees the atomic context; clear paused before teardown if a writer command is pending.
- Stub JACK backend: mirror the paused gate in the fake handle/process simulation (a paused fake does not advance read space or count underruns), enabling unit tests of silence/resume and cancel-while-paused without a real server.
- Real-tag compile and `/live-test` dummy JACK verification (test-engineer/linux-platform): audible/loopback capture confirms pause-to-silence within two periods, no underrun increment during pause, sample-exact resume, cancel stopped output immediately, and no noise/glitch on resume.

### 2.5 Arbiter lease contract and state machine

`internal/dispatch.Lease` gains two methods (internal interface; update test fakes):

```go
Pause(ctx context.Context) error
Resume(ctx context.Context) error
```

Contract for the lease (documented on the interface):
- `Lease.Pause` is valid only on the active lease for its owning worker after at least one `Write` has been issued and before `Drain`/`Cancel`; `Resume` is valid after a successful `Pause` and before terminal operations. Calls are synchronous with the worker's streaming loop; the worker never calls `Write`/`Drain` between `Pause` and `Resume` (or `Cancel`).
- `Pause` returns nil once the sink has paused (or the host fallback is in effect); ctx cancellation returns the cancellation error (and does not count as a device fault); any other error is a device error. `Resume` mirrors it.
- Calling `Pause` twice is idempotent (second returns nil without a second sink call); `Resume` when not paused returns nil. Terminal operations are never blocked by a paused lease; `Cancel` is accepted while paused and clears the pause state.

Control/executor additions (`arbiter.go`, `arbiter_control.go`):
- New arbiter request kinds `arbReqPause`, `arbReqResume` and executor commands `execPause`, `execResume`; `arbRequest.ctx` carries the caller context (fallback to lease ctx) for wedge/cancel handling. `deviceOp` records the lease and reply like Write/Drain; Pause/Resume execute on the single executor goroutine, keeping the sink single-owner rule. The executor type-asserts `apisink.PauseController`; if the handle does not implement it, control replies nil immediately without an executor op (host fallback) and updates lease state.
- `sinkLease` adds `paused bool` and `pauseApplied bool`. `handlePause`:
  1. validate lease active, not released/revoked/terminal (else `errLeaseInvalid`); if `l.paused` → reply nil; if stuck → `ErrSinkStuck`; if handle nil/broken → error (lease failure path);
  2. set `l.paused = true`; if no `PauseController`: `pauseApplied=false`, reply nil immediately;
  3. else enqueue an `execPause` op with `op.ctx` (caller ctx; cancelled if the request is STOPped/preempted) and `l.ctx` cancellation also observed. On completion: success → `pauseApplied=true`, reply nil; context cancellation/revocation → clear `l.paused`, reply error (do not mark handle broken); other error → clear `l.paused`, `markHandleBrokenLocked(err)`, reply error.
- `handleResume`: validate active lease (if released/revoked/terminal → `errLeaseInvalid`); if `!l.paused` → reply nil; clear `l.paused`; if `!pauseApplied` or no controller → reply nil; else enqueue `execResume`; on success `pauseApplied=false`, reply nil; context cancel/revocation → reply error (do not mark broken); other error → `markHandleBrokenLocked(err)`, reply error.
- Lease/op guards:
  - `handleWrite` rejects a write while `l.paused` (returns a clear error; the worker contract already prevents it). `handleDrain` rejects when `l.paused` (worker must Resume first; direct misuse returns `errLeaseInvalid`/paused error); sink-level `Drain` still handles paused per §2.3.
  - `rejectQueuedLeaseOps` (preemption) and device-loss revocation also reject queued non-internal `execPause`/`execResume` ops (reply context.Canceled); an in-flight Pause/Resume op remains tracked by `opReferencesLease`, so the barrier/residual-Cancel waits for it before proceeding. `terminalConflict` already rejects Pause/Resume once `terminalDone` (only `execCancel` is allowed through).
  - `handleCancel` (worker terminal or internal residual): clear `l.paused=false`, `l.pauseApplied=false` on control acceptance; it enqueues `execCancel` in FIFO order after any in-flight Pause (so Pause then Cancel actually reaches the sink and Cancel clears its paused state). If the handle is broken/nil, existing skip logic applies.
  - `initiatePreempt` works unchanged on a paused lease: sets `revoked`, closes `Preempted`, cancels `l.ctx`, rejects queued ops, and queues residual `Cancel` once in-flight ops finish. The worker's pause wait wakes on `Preempted`/ctx cancellation, does not Resume, emits `703`; the arbiter's residual `Cancel` clears the sink pause before the next lease writes. Preemption metrics count as normal active preemption.
  - Device loss/reset (`EventDeviceLost`/`EventDeviceReset`, ADR-0006): existing handle-broken/revoke path; clear `l.paused`/`pauseApplied`, reject queued pause/resume ops, close the broken handle (sink Close clears its paused state) and reopen for queued waiters. The paused worker wakes via `Preempted`/ctx and emits `703`; no `705`.
  - Close/shutdown (`Close`, `CloseSinks`, `Shutdown`): shutdown cancels workers/root context, so a paused worker exits via cancel, runs `lease.Cancel` (clears sink pause) or is preempted by barrier; arbiter Close waits for the active lease/ops as today and never hangs on a frozen sink. A Pause/Resume executor call that ignores cancellation is contained by the existing device-op wedge timer (`teardownBudget`), `ErrSinkStuck` mapping and stuck-module recovery; Pause failure is handled by the worker as a terminal failure, not a hang.
- **Arbiter invariants:** exactly one active lease per module; a paused lease still occupies `a.active` (no second lease granted; `grantNext` is not called while `active != nil`); waiter priority/aging logic is unchanged and waiters remain queued while the paused lease holds the device; pause/resume never changes priority or triggers preemption by itself; a higher-priority waiter arriving while the lease is paused is handled by existing `handleAcquire` preemption (it may revoke the paused lease); sink methods are called only by the executor/control-open goroutine; a lease can have at most one in-flight Pause/Resume op and it is always ordered with Write/Drain/Cancel/Close; no `Pause`/`Resume` call reaches a revoked, released or terminal lease.

Failure modes:

| Situation | Behaviour |
|---|---|
| Sink implements `PauseController` and pauses successfully | Worker emits `704`, reads stop; `Resume` calls sink, emits `705`, continues; exact position where backend supports it. |
| Sink lacks `PauseController` | Host fallback: no sink call; buffered audio drains, then silence; `704`/`705` still emitted; resume continues host writes. |
| `PauseController.Pause` returns non-context error | Handle marked broken; worker emits no `704`; terminal failure (`703` text / id-carrying `502` binary), lease/plugin cancel. |
| `Pause`/`Resume` ignores ctx (wedged) | Device-op wedge timer fires; `ErrSinkStuck`; worker terminates failure; module stuck until op returns; queued ops failed fast. |
| STOP/CANCEL while paused | Active ctx cancelled; pause gate cleared after cancellation; worker 703 (after 704 if emitted), no 705; queued survive STOP and start, or CANCEL drains/retires. |
| Preempted by higher priority while paused | Arbiter revokes lease/residual Cancel; worker 703 no 705; new lease runs after residual; paused client's other queued messages remain gated by its pause until resumed/stopped. |
| Device lost/reset while paused | Handle broken/revoked; worker 703 no 705; handle closed; next lease reopens. |
| Engine crash while paused | Health/process monitoring restarts engine per ADR-0003; paused stream is not being read; on resume the stream error maps to failure terminal (704 already emitted, no 705) or to 703 if stopped; no watchdog fires while paused. |
| Duplicate PAUSE / RESUME while active | Level-triggered; no state change, no duplicate events. |
| PAUSE then immediate RESUME before observed | Coalesced; no events or glitch; audio may continue. |

### 2.6 Engine interaction

No changes to `EngineService` (`pkg/api/engine/v1/engine.proto`), SDK, or engine plugins are required. Pause is implemented entirely by the host stopping reads and writes:

- While paused with a lease, the worker stops selecting on `recvCh`. The host's HTTP/2 stream window closes and the engine's `Synthesize` Send path blocks, pacing synthesis without engine work (HTTP/2 flow control is the existing backpressure mechanism, `docs/ENGINE_CONTRACT.md` §5).
- The gRPC stream context stays alive; the engine's `ctx` is not cancelled by pause (only by STOP/CANCEL/preemption/wedge). Health checks (`grpc_health_v1`) are independent of the Synthesize stream and continue; an engine must not treat backpressure as a cancellation.
- Watchdogs: `recvTimer` is stopped/drained while paused, and on resume is reset to `InterChunkDeadline` (not the remaining time). FirstChunkDeadline applies only before the first chunk; a pause before first chunk aborts the attempt and parks (no events), restarting the state machine on resume with a fresh first-chunk deadline.
- When a pre-begin attempt is aborted on pause, the host sends the existing fire-and-forget `Cancel(utterance_id)` (§2.2) so a plugin blocked in a native callback can unwind and release its engine gate; the next attempt uses a fresh utterance ID. In-audio pause does not send Cancel.
- On STOP/CANCEL while paused, the existing cancel path (stream context cancel, fire-and-forget plugin Cancel, residual lease Cancel) runs unchanged. No engine plugin changes are needed; the E2E conformance test uses the stub/external example.

### 2.7 Cancellation, STOP/CANCEL, cleanup and shutdown ordering

- `Dispatcher.StopClient`/`StopAll`: cancel matching active requests first (existing `stopActive`), then clear the pause gate for the matched client(s) (close/replace the broadcast channel). Because active contexts are cancelled before the gate is cleared, a paused worker woken by the gate change observes `reqCtx.Err() != nil`/preemption before attempting Resume and emits `703`, not `705`/audio. Queued requests survive and start once the gate is clear (same worker). `STOP` on an unpaused client clears nothing (no-op for pause).
- `Dispatcher.CancelClient`/`CancelAll`: retire matching workers (cancel active, drain queued with `703`, remove from map) and then clear/delete the pause entries for those clients; a subsequent SPEAK after CANCEL creates a fresh worker and state (unless the client is still paused? CANCEL clears pause, so fresh requests run; document explicitly: CANCEL clears pause and worker). `CancelClient` called from session cleanup deletes the pause entry; `StopClient` from cleanup is not used. Unknown UID/no workers: clearing a pause entry still happens for targeted known client IDs via server scope; unknown UID server does nothing.
- Server `PAUSE <uid>` targeting a live session with no workers creates a pause entry for that session; disconnect cleanup `CancelClient` deletes it.
- Session cleanup ordering (`session.go:856-...`): cancels ctx, calls `CancelClient(s.id)` (clears pause), clears active maps, drains writer. Late pause/resume callbacks after active clear are dropped by `activeMaskFor` absence.
- Shutdown: `Dispatcher.Shutdown` retires/cancels workers and cancels root context; pause state does not delay shutdown. `CloseSinks` closes arbiters; a paused lease is cancelled via worker exit, residual `Cancel` clears sink pause (if worker already exited and lease barrier exists, residual Cancel handles it), then handle closes. `-shutdown-grace` budgets unchanged (ADR-0003/0005); paused audio is not drained on shutdown (cancelled with `703`/connection close).
- Writer drop policy: 704/705 are advisory; if the session writer drops one under backpressure, subsequent terminal events remain critical/FIFO. `CriticalWritesDropped` semantics unchanged.

### 2.8 Known limitation: paused lease holds the output device (resolves Q5)

Under this design an in-audio paused utterance keeps its output-arbiter lease until resume, STOP, CANCEL, preemption, device loss or shutdown. Consequences:

- Other clients' speech on the same output module waits behind the paused utterance (subject to existing priority/aging and IMPORTANT preemption, which may cancel the paused utterance with `703`). Upstream speech-dispatcher can let other clients speak on the same output while one is paused; we do not.
- Only the active lease holder can be paused at the sink; other active requests on the same client that are waiting for the shared lease are paused at their pre-lease gate (if begun they emit 704/705 when they retry; if not begun they simply wait).
- A paused lease holds the module; its priority does not age or yield while paused. Other waiters age normally.
- A future improvement (v2.3+) could suspend/requeue a lease without cancellation (parking the stream and yielding the device), but that requires preserving per-utterance PCM position across another client's lease, re-acquiring with preemption semantics, and re-opening/reconstructing sink stream state; it is out of scope for v2.2.
- The conformance contract Q5 option "keep ack-only" is rejected: v2.2 implements real pause with the limitation above documented in `WIRE_DIVERGENCES.md`, `SSIP_VERBS.md`, `docs/PLUGIN_CONTRACT.md` and this ADR.

### 2.9 Implementation checklist (files and tests)

Implementation owners and sequencing are in `docs/reports/2026-12-20-architect-v2.2-plan.md` §8. Required changes:

1. `pkg/api/sink/pause.go` (new), `pkg/api/sink/sink.go` (`Caps.Pausable`), `plugins/output/null/apisink.go` (no-op controller), `plugins/output/alsa/{apisink,writer,backend*,stub}.go`, `plugins/output/jack2/{apisink,writer,backend*,stub}.go`; tests for PauseController, fallback, hardware/soft ALSA paths, JACK RT paused gate and no underrun counting, cancel/drain/close while paused.
2. `internal/dispatch/arbiter.go` (`Lease` methods, req/exec kinds), `internal/dispatch/arbiter_control.go` (handlers/guards/barriers), `internal/dispatch/dispatch.go` (pause state/API/PauseEventSink), `internal/dispatch/triple.go` (worker phases/attempt abort/lease pause loop/watchdog suspension/attempt IDs), `internal/dispatch/synth_grpc.go` (attempt-unique utterance ID); update all test fakes implementing `Lease`/`EventSink`.
3. `internal/server/session.go` PAUSE/RESUME handlers, `pauseScope`/`resumeScope`, `OnPause`/`OnResume`, `activeMaskFor`, cleanup; compile assertion for `PauseEventSink`; ensure `STOP`/`CANCEL` route through dispatcher pause clearing.
4. Docs: `SSIP_VERBS.md`, `WIRE_DIVERGENCES.md`, `docs/SPEC_V2.md` (PAUSE/RESUME no longer ack-only), `docs/IPC_PROTOCOL.md` (unchanged engine contract, note watchdogs), `docs/CONFIG.md`/plugin docs (sink Cap), ADR-0001/0002 amendment notes, `docs/decisions.md`.
5. Tests (unit/race/synctest + live):
   - Dispatcher fake stream/fake sink with PauseController: PAUSE stops Writes (`Pause` called once before further Writes), `704`; RESUME (`Resume` called, `705`), no duplicate `701`, final `702`; content delivered after resume continues; lease `Pause`/`Resume` state transitions and idempotency.
   - Sink without `PauseController`: host fallback; no Pause call; no writes while paused; `704`/`705`; final clean.
   - Pause before first chunk / during engine gate wait / during lease acquire: no `701`/`704` until resume; no audio; watcher goroutine clean (goleak/count); pause after `701` but before first Write: `704`/`705`, no duplicate `701`, retry succeeds.
   - Queued messages paused before start: no events, queued order preserved; PAUSE with no active messages then SPEAK: 225, no audio/701 until RESUME, no 704/705; PAUSE all includes idle live sessions; new session after PAUSE all unaffected; unknown UID no-op; `<=0` 406; invalid 514/410; missing scope self.
   - Multiple triples/messages per client all pause/resume; other client unaffected under `self`, paused under `all`; same-module waiter blocks until resume/cancel; IMPORTANT preempts paused lease (703 after 704, no 705, residual Cancel before new lease).
   - STOP/CANCEL while paused: active 703 no 705, queued survive STOP and start after pause cleared; CANCEL drains/retires and clears pause; self/uid/all scopes; STOP/CANCEL other client target; duplicate PAUSE/RESUME idempotency; quick PAUSE/RESUME coalescing.
   - Notifications: mask with only Pause, only Resume, All, none; terminal failure safety unaffected; event ordering 225 < 701 < 704 < 705 < 702 and 704 < 703; no events after terminal.
   - Watchdogs: short `InterChunkDeadline` (e.g. 50 ms), pause for >5× deadline → no wedge/restart/error; resume then chunk arrives → completes; after resume an actual stall still wedges. `firstChunkDeadline` does not fire during pre-begin parked pause.
   - Engine interaction: stream context remains open while paused, engine Send blocks under flow control; plugin Cancel is sent on pre-begin abort with old ID; retry ID differs; cancel-while-paused sends plugin Cancel.
   - Arbiter/device: device loss/reset while paused → 703 no 705, handle reopen; shutdown while paused bounded; wedged Pause contained (ErrSinkStuck); pause/resume errors map to failure terminal; no duplicate terminal under races; `-race`.
   - Sink tests: ALSA stub/hardware pause preserves or drops as specified; JACK stub/real RT paused gate freezes ring/no underrun, resume exact, cancel clears; ALSA/JACK `Drain`/`Cancel`/`Close` while paused; F32LE + pause interaction (chunk bytes continuity).
   - Live `/live-test`: isolated test daemon + ALSA loopback/dummy JACK; Python `SSIPClient.pause()/resume()` and raw SSIP script: PAUSE → silence (capture), 704 events; RESUME → continuation, 705, 702; no underrun delta during pause; cancel while paused; measure timing. Never touch production audio/service; test dirs under `/tmp/user/1000/voicego-test/`.
   - Non-regression: existing STOP/CANCEL/queue/arbiter/notification/latency tests; pause must not change first-chunk/synth latencies for unpaused speech (no timer/poll cost on the unpaused path; one `pauseState` check per loop iteration).

## 3. Alternatives considered

- **Phase A only (host-level gate, no sink API).** Rejected for v2.2: silence latency is bounded by the sink buffer (JACK up to ~170 ms + chunk), the JACK ring underruns while starved (false audio-health counters), and resume after device drain can glitch; the owner explicitly asked for sink-level pause/hold semantics. The optional interface is small and additive; built-ins implement it, and the host fallback keeps third-party sinks working.
- **Pause in the engine/plugin (`Synthesize` stream control).** Rejected: requires a new bidirectional RPC/proto change (breaking MAJOR or complex streaming control), every engine/plugin would have to implement it, engines are isolated and may not expose suspend/resume; host flow control already stops the engine without changes.
- **Output-arbiter lease suspension / requeue on pause (let other clients speak).** Rejected for v2.2: preserving exact PCM position across another lease, re-acquiring with priority/preemption and reconstructing sink stream state is a complex arbiter redesign; the lease-hold limitation is documented and preemption still protects urgent speech. Revisit in v2.3.
- **Pause as a no-op / ack-only (status quo) or per-message only.** Rejected: clients rely on PAUSE stopping audio; SSIP defines client-wide pause affecting queued messages; ack-only is misleading.
- **Use `Jack` `active=false` to pause.** Rejected: the existing active==0 path discards the ring (cancel/reset semantics), which would lose queued audio and underrun accounting; a dedicated paused gate is needed.
- **ALSA always `snd_pcm_drop` on pause (no hardware pause).** Rejected as primary: it drops up to the device buffer (audible truncation on pause) and resets the resampler; use `snd_pcm_pause` where supported and fallback to drop when not.
- **Blocking PAUSE reply until all active messages reach the paused state.** Rejected: a slow sink Write/engine gate could make the SSIP reply unbounded; SSIP replies in voicego are asynchronous relative to terminal/async events (STOP/CANCEL precedent). Reply `211` acknowledges the pause gate; `704` follows at the chunk boundary. Timing is covered by tests, not reply blocking.
- **Keep 704/705 once per message lifetime only.** Rejected: multiple pause/resume cycles are legitimate; one `704` per observed pause episode and one `705` per actual resume is well-defined and never produces an unmatched resume.
- **Expose `Pause` as a required `Plugin` method.** Rejected: breaks existing/third-party sinks and test fakes; optional type-asserted interface follows ADR-0006. `Caps.Pausable` is additive metadata.

## 4. Consequences

**Positive**
- PAUSE/RESUME become real: audio stops promptly at the sink (JACK exact, ALSA hardware-exact or bounded fallback), resumes from the same position where supported, and never trips engine watchdogs.
- Third-party/existing sinks remain valid (optional interface + host fallback); `pkg/api/sink` grows only additively.
- Dispatcher/session gain an explicit, testable pause state machine with preserved ordering (`225 < 701 < 704 < 705 < terminal`, one terminal, no unmatched events), preserved queue bound/aging/preemption, and clean STOP/CANCEL/preemption/device-loss/shutdown semantics.
- No engine contract/proto/SDK change is needed; external and shipped engines work unchanged.

**Costs / risks**
- ALSA hardware pause support varies; the fallback path drops the queued hardware buffer (≤ ~30 ms + plug buffering) and resets the resampler, so pause position is backend-dependent. Tests must cover both paths; docs state the guarantee precisely.
- Paused leases block other clients on the same output module until resume/cancel/preemption; this is a visible behavioral limitation (documented in WIRE_DIVERGENCES/SSIP_VERBS). A paused client that never resumes/STOPs can hold the device indefinitely; IMPORTANT speech can preempt it, and disconnect cleanup releases it.
- More state (per-client pause objects, per-request `begun`/episode, lease `paused`/`pauseApplied`, ALSA/JACK paused flags) and concurrency races (pause vs STOP/CANCEL/preempt/device loss/engine crash). Mitigation: explicit tables/invariants above, race tests, keep all pause transitions on the control/worker goroutines, never hold locks across waits.
- New watcher goroutine per pre-Write attempt could leak if not joined; contract requires stop+wait on every path and a goroutine-count/leak test.
- Timing targets for pause-to-silence/resume depend on real ALSA/JACK hardware; live verification is manual/`/live-test` and cannot be fully proven in CI. JACK underrun suppression and ALSA `snd_pcm_pause` behavior on the owner's stack must be verified live before declaring v2.2 done.

## 5. Metrics / how to validate

Acceptance tests and measurements:

1. **Functional matrix (unit/race/synctest):** all scenarios in §2.9 item 5, including multi-message/multi-client/multi-triple, self/uid/all, unknown UID/invalid scope, duplicate/coalesced, 225/701/704/705/703/702 ordering and exactly-one-terminal invariants.
2. **Watchdog suspension:** with injected `InterChunkDeadline` (e.g., 50 ms), a pause lasting ≥ 250 ms produces zero wedge restarts/errors and completes after resume; a post-resume stall still fails. First-chunk deadline not armed while parked pre-begin.
3. **No pause overhead on unpaused path:** `Enqueue`/unpaused `Write` latency and allocations unchanged (existing bench gates; add a pause-state check only per loop/chunk, not per sample). Pause unaffected `firstChunk`/`synthStart` histograms exclude pause periods? — `synth_start` is already recorded before pause; first-chunk measured before pause; total latency includes pause wall time (documented).
4. **Sink-level tests:** ALSA hardware-pause and fallback paths (fake + real-tag compile; live loopback); JACK RT paused gate freezes ring/no underrun, resume sample-exact, cancel discards; pause/resume/drain/cancel/close while paused; null no-op controller; F32LE chunks continue correctly across pause.
5. **Timing targets (measure with `/live-test` on the owner-host loopback/dummy devices; record per-run distribution, no best-of-N):**
   - PAUSE/RESUME replies (`211`/`212`) are emitted without waiting for audio/engine work; reply latency is bounded by session enqueue (existing).
   - With `PauseController`: pause-to-silence p95 ≤ 50 ms, p99 ≤ 100 ms on JACK default 1024-frame periods (@48 kHz; one period ≈21 ms, paused gate ≤ two periods); ALSA hardware pause p99 ≤ 50 ms on tested loopback/pipewire plug, fallback drop p99 ≤ 10 ms; resume-to-audible p99 ≤ 100 ms when data is buffered/available (≤ two periods + one host chunk), with engine synthesis latency excluded after resume? (the next chunk may need synthesis; measure both pre-buffered ring case and post-flow-control case and report conditions).
   - Host fallback (no PauseController): silence within one sink buffer + one chunk; p99 ≤ 250 ms with default JACK 8-period ring and ALSA 30 ms buffer; document measured values.
   - Pause duration does not increment `voicegod_sink_underruns_total`; JACK pause shows zero underrun delta; ALSA pause shows zero xrun delta.
6. **Live interaction checks:** Python `SSIPClient` pause/resume and raw SSIP capture; `704`/`705` delivered only when subscribed; cancel/stop while paused produce `703` and no `705`; no production audio/daemon paths touched; isolated test daemon directories per project safety rules.
7. **Documentation validation:** `SSIP_VERBS.md`, `WIRE_DIVERGENCES.md`, `docs/SPEC_V2.md` describe real PAUSE/RESUME, 704/705 gating, lease-hold limitation and sink pause support; no doc claims PAUSE is ack-only; ADR-0001/0002 amendment notes reference this ADR.
