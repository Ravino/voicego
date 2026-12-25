# ADR-0016: Multi-stream output: output endpoints, concurrent per-utterance streams and sink concurrency

- **Status:** Proposed (design 2026-12-21; awaits owner/orchestrator approval; supersedes ADR-0001 upon acceptance)
- **Date:** 2026-12-21
- **Deciders:** architect (design for owner/orchestrator approval); owner set the requirement (simultaneous playback across engines and configured outputs, no host PCM mixer, generic pluggable outputs)
- **Supersedes:** ADR-0001 (one sink handle and one active lease per output module) upon acceptance; ADR-0001's ownership, residual-Cancel, close-fencing, open-timeout, device-loss and stuck-operation invariants are carried forward at endpoint/stream granularity (§2.9)
- **Related:** ADR-0002 (bounded per-triple queue, STOP/CANCEL, priority), ADR-0006 (sink device events/diagnostics), ADR-0007 (engine plugin contract; sinks stay in-process), ADR-0008 (PAUSE/RESUME), ADR-0010 (output sink routing and `auto`), ADR-0011 (native PipeWire sink, dlopen); `docs/reports/2026-12-21-architect-multistream-output.md`; `docs/ARCHITECTURE_V2.md` "Sink lifecycle"; `docs/CONFIG.md` "Sink selection and `auto`"; `docs/SPEC_V2.md` D1/D6

## 0. Changelog

- 2026-12-21 — Proposed. Replaces per-module single-handle/single-lease output ownership with process-wide **output endpoints** (named configured destinations, one backend session each) and **concurrent per-utterance streams** owned by the sink layer. Adds an additive, backend-agnostic sink endpoint/stream contract and concurrency capability enum; keeps admission queues, priority/aging and strict-higher preemption only for endpoints whose backend cannot run streams concurrently; defines per-stream cancellation, pause, residual-Cancel and failure isolation; extends `[[include.output]]` with an optional `endpoint` ID so several endpoints of one backend kind can coexist; records the wedge-watchdog contract (no engine-wedge timing while waiting on output admission) and the disposition of ADR-0001 and related ADRs. No SSIP wire change.

## 1. Context

### 1.1 Requirement

The owner rejected two earlier answers — a PCM mixer inside the Output Arbiter, and "just use PipeWire streams" — and set the output architecture requirement:

1. Arbitrarily many engines/clients must be able to play **simultaneously**; there is no global single-lease serialisation across engines.
2. "Simultaneously" means plain concurrent playback to whatever outputs the user configured: engine A → sound card 1, engine B → sound card 2, engine C → a network output; a default output shared by several engines must also permit concurrent playback wherever the backend allows it.
3. No mixing in the arbiter or in `voicegod` as the answer. Concurrency comes from the output/sink layer and from how sinks are instantiated and owned.
4. A backend that intrinsically serialises (e.g. raw ALSA `hw:`) is allowed, but its behaviour must be defined; the normal path must be truly concurrent.
5. Outputs may later be added as plugins, including network outputs; the contract must be generic and not PipeWire-specific.
6. The per-engine override (`[[engines.engine]].output_module` in `voicego.toml`) must keep working and select an independent output endpoint.

### 1.2 Current state (verified 2026-12-21)

- One `outputArbiter` exists per loaded output module (`internal/dispatch/dispatch.go:449`, `newOutputArbiter` at `internal/dispatch/arbiter.go:392`). Each owns **one** `apisink.Plugin` handle and allows exactly **one active lease** at a time (`a.active`, `grantNext` at `internal/dispatch/arbiter_control.go:1035-1111`). Every engine sharing module `"auto"`/`"pipewire"`/`"alsa"` serialises playback on that module.
- Priority can cancel an active lease only when the waiter strictly outranks it: `shouldPreempt` = `pushed < current && types.Preempts(pushed, current)` (`internal/dispatch/triple.go:124-126`; upstream-derived rules in `internal/types/types.go:39-62`), triggered at `internal/dispatch/arbiter_control.go:200-229` and executed by `initiatePreempt` (`:945-966`).
- Configured output identities are coupled to backend kinds: each `[[include.output]]` file has `name = "alsa" | "pipewire" | "jack2" | "null"` (`internal/config/types.go:672-680`; parsed at `internal/config/load.go:363-388`; `stripKnownOutputKeys` removes only `name` at `:417-419`). `cmd/voicegod/main.go:637-655` uses `oc.Name` as both backend factory selector and map key; `internal/dispatch/dispatch.go:392-411` and `internal/config/validate.go:171-176` reject duplicate names. Two endpoints of the same backend (e.g. two ALSA cards) cannot be configured, and `Reopen` via `Config.SinkFactory(module string)` (`internal/dispatch/dispatch.go:178-182`, `cmd/voicegod/main.go:674-676`) passes the module name, which today happens to equal the backend kind.
- The public sink contract `pkg/api/sink.Plugin` (`pkg/api/sink/sink.go:47-127`) is explicitly single-owner: "Methods are NOT required to be safe for concurrent callers: the sink owns a single writer goroutine … and the dispatcher drives Write/Drain from that one goroutine" (`:43-46`). `Caps` (`:175-188`) has no concurrency capability. Every output plugin is one backend stream/device handle: one `pw_stream` per `APIPlugin` (`plugins/output/pipewire/apisink.go:29`, `:115`; `backend_pipewire.go:610-675`), one JACK client with two ports (`plugins/output/jack2/apisink.go:35`, `:128`), one ALSA `snd_pcm_open` handle (`plugins/output/alsa/apisink.go:35`, `:94`; `backend_alsa.go:259`), or the null discarder.
- Routing (`internal/dispatch/sinkroute.go:22-26`, `:49`; ADR-0010) treats `output_module` as a loaded output name or `"auto"` and auto-orders by backend kind `pipewire -> alsa -> jack2 -> null`; boot probe, sticky selection, request-time fallback and prewarm are module-keyed.
- `recvTimer` is reset to the 3 s inter-chunk deadline at `internal/dispatch/triple.go:1535` before `acquireLease` blocks (`:1609`, defined `:1900`). A lease wait longer than 3 s can win the `select` and is misreported as `dispatch: stream.Recv timeout — engine wedge suspected`, triggering an unnecessary engine restart (observed 2026-12-21 23:16:57, client 1 msg_id 120, healthy engine; see `.claude/agent-memory/architect/false-wedge-during-arbiter-lease-wait.md` and the report §6).

### 1.3 Constraints

- Hard invariant: `voicegod` links no TTS library; sinks stay in-process in v2.x behind `pkg/api/sink` (ADR-0007), with native code under `*_real` build tags and `libpipewire-0.3.so.0` dlopened (ADR-0011). This ADR changes neither build tags nor linkage.
- Wire compatibility: SSIP `SET OUTPUT_MODULE` remains engine/synthesizer selection (frozen D1, ADR-0010); no SSIP verb selects a sink.
- Latency targets remain first audio chunk ≤ 50 ms after request, synth-start p99 ≤ 30 ms for short utterances.
- Existing configs and existing `pkg/api/sink.Plugin` implementations/tests must remain valid.
- Every long operation is context-cancellable; RT callbacks must never allocate, log or block (existing sink/plugin rules).

## 2. Decision

### 2.1 Terms and ownership model

Three explicit levels replace "module = handle = lease":

- **Output endpoint** — a named, configured playback destination defined once in the root config by an included output file (`[[include.output]]`). It has an **endpoint ID** (the `output_module` value engines select) and a **backend kind** (`pipewire`, `alsa`, `jack2`, `null`, future network backends). It is the unit of routing, boot probe/sticky fallback, prewarm, device lifecycle and concurrency capability. Endpoints are process-wide and engine-independent; any number of engines, clients and utterances may target the same endpoint. One endpoint is one logical destination (card 1, card 2, network receiver, …).
- **Output stream** — one playback session on one endpoint, created when a triple worker has its first PCM chunk for an utterance segment (same granularity as today's lease: one Synthesize → Drain cycle) and closed after its terminal `Drain` or `Cancel`. A stream owns its format/resampler state, buffering, backpressure, cancel/pause/drain state and priority metadata. A stream is owned by exactly one triple worker goroutine.
- **Endpoint runtime** — the host-side owner of one configured endpoint: its single plugin instance/backend session, its lifecycle state machine, its capability (`Exclusive` vs `Shared`, max streams), its admission queue (only when capacity is bounded) and its set of active streams. It replaces the per-module `outputArbiter`.

```
engine A ─▶ triple worker ─▶ stream #1 ─┐
engine B ─▶ triple worker ─▶ stream #2 ─┼─▶ endpoint "speakers"  (backend pipewire, Shared)
client C ─▶ triple worker ─▶ stream #3 ─┘     one pw_context/core; one pw_stream per stream
engine D ─▶ triple worker ─▶ stream #4 ────▶ endpoint "card2"    (backend alsa, Exclusive)
                                              one snd_pcm_t, one active stream
```

Normative ownership rules:

- **O1 (no host mixing).** `voicegod` and endpoint runtimes never combine PCM samples from different streams. Concurrent playback on one endpoint is possible only because the backend (PipeWire graph, JACK server, ALSA dmix/plug/pipewire PCM, remote network receiver, null) mixes or renders the streams itself. Mixing inside a sink plugin's own backend layer is allowed (it is the output layer); combining streams in the dispatcher/arbiter is not.
- **O2 (endpoints are global, streams are per utterance).** Engines never own endpoints or backend sessions. Every configured endpoint is instantiated exactly once per process (a fresh plugin instance per endpoint, even when two endpoints share a backend kind), regardless of how many engines select it.
- **O3 (capability-gated concurrency).** A shared endpoint admits streams concurrently up to its declared capacity. An exclusive endpoint (or a full bounded shared endpoint) admits one stream per slot through a priority admission queue; that queue is local to the endpoint and never affects other endpoints.
- **O4 (single owner per mutable object).** The endpoint runtime serialises endpoint open/close/events; each stream is called by one worker goroutine at a time (the host delivers pause/resume through that worker; preemption cancels the worker's context and the worker performs the terminal `Cancel` itself). No host lock is held across a sink call.
- **O5 (routing unchanged).** Per-SPEAK precedence remains internal `Request.OutputMod` > enabled `[[engines.engine]].output_module` > `[defaults].output_module` (ADR-0010), where each value is an endpoint ID or `"auto"`. `SET OUTPUT_MODULE` still changes only the engine; a subsequent SPEAK may resolve to a different endpoint via that engine's override.

### 2.2 Additive, generic sink contract

The public contract is extended additively in `pkg/api/sink`; the existing required `Plugin` method set is unchanged, so legacy sinks, fakes and tests remain valid. A legacy `Plugin` is wrapped by the host as an **exclusive single-stream endpoint** (see §2.3).

**Concurrency capability (explicit enum, zero value = today's behaviour):**

```go
type ConcurrencyMode uint8

const (
    // ConcurrencyExclusive: at most one active stream; the host serialises
    // admission (priority queue + preemption) for this endpoint.
    // Zero value: every pre-ADR-0016 sink behaves this way.
    ConcurrencyExclusive ConcurrencyMode = iota
    // ConcurrencyShared: the backend accepts multiple simultaneous streams
    // and mixes/renders them in the backend or downstream. The host never
    // mixes PCM.
    ConcurrencyShared
)

type Caps struct {
    // existing fields unchanged: StreamConfigurable, EventSource, Pausable
    Concurrency ConcurrencyMode // additive; meaningful only with Endpoint
    MaxStreams  int             // additive; Shared: 0 = unbounded, >0 = cap
}

var ErrBusy = errors.New("sink: stream capacity busy")          // transient OpenStream refusal
var ErrEndpointLost = errors.New("sink: endpoint lost")        // endpoint-wide loss sentinel
```

Rules:

- `ConcurrencyShared` is honoured only when the plugin also implements the optional `Endpoint` interface below; otherwise the host treats the sink as `ConcurrencyExclusive` and logs one WARN at construction.
- Endpoint configuration passed to `OpenEndpoint` keeps `apisink.Config.Name` = backend kind (plugins such as PipeWire validate `Name == "pipewire"`, `plugins/output/pipewire/config.go:143-144`); the host-supplied endpoint ID is separate optional metadata (`Config.EndpointID`, additive) and host-side identity.
- A shared endpoint admits at most `MaxStreams` active streams (`0` unbounded; negative is invalid and treated as `1`/exclusive). When at capacity, further streams wait in the endpoint admission queue (§2.4) — they do not fail.
- `StreamConfigurable` must be true for `Endpoint` implementations: format is chosen per stream and per chunk (Variant C); configuration that cannot vary per stream is not a shared backend.
- `ErrBusy` from `OpenStream` on a shared endpoint is a transient capacity refusal by the backend (e.g. EBUSY from a PCM that turned out not to mix). The host stops admitting simultaneous streams on that endpoint and demotes it to exclusive for the session (§2.6 ALSA), logging once.
- `ErrEndpointLost` (or an `EventSource` `DeviceLost`/`DeviceReset`) means the whole endpoint session is unusable: all active streams on the endpoint fail (§2.5).

**Optional endpoint/stream interfaces (names illustrative; additive):**

```go
// Endpoint is implemented by sinks that support shared concurrency. The host
// owns one Endpoint per configured endpoint.
type Endpoint interface {
    // OpenEndpoint establishes shared resources (PipeWire context/core,
    // JACK client, network connection, device policy). Called only by the
    // endpoint runtime controller; may be retried with backoff; timed out by
    // the host like Open today.
    OpenEndpoint(ctx context.Context, cfg Config) error

    // OpenStream creates one independent playback stream on the open endpoint.
    // May be called concurrently from different workers while Ready. The
    // stream is ready for Write on success.
    OpenStream(ctx context.Context, cfg StreamConfig) (Stream, error)

    // CloseEndpoint tears down shared resources. Called only after every
    // stream is closed and no OpenStream is in flight.
    CloseEndpoint(ctx context.Context) error
}

type StreamConfig struct {
    StreamID     uint64          // unique per endpoint, host-assigned
    Format       types.PCMFormat // initial format; per-chunk Variant C still applies
    Priority     types.Priority  // advisory metadata only (see §2.4); never a preemption command
    ClientID     types.ClientID  // advisory metadata (logging/routing hints)
    MessageID    types.MessageID // advisory metadata
    PeriodFrames int             // hints; backend chooses
    BufferFrames int
}

// Stream is one per-utterance playback path. Methods are NOT safe for
// concurrent callers: the owning triple worker is the only caller of
// Write/Drain/Cancel/Close; Pause/Resume are invoked through the same worker.
// Exactly one terminal Drain or Cancel follows any Write attempt; Close is
// always last. Cancel and Close must be prompt and must not affect any other
// stream or the endpoint session.
type Stream interface {
    Write(ctx context.Context, chunk AudioChunk) error // blocks on this stream's backpressure; prompt on ctx cancel
    Drain(ctx context.Context) error                    // waits only for this stream's audio to play out
    Cancel(ctx context.Context) error                   // idempotent; discard this stream's buffered audio only
    Close(ctx context.Context) error
}

// Optional per-stream pause support (Caps.Pausable advertises it).
type PausableStream interface {
    Pause(ctx context.Context) error
    Resume(ctx context.Context) error
}
```

- **Legacy compatibility:** concrete plugins may implement both `Plugin` and `Endpoint`. `Plugin.Open`/`Write`/`Drain`/`Cancel`/`Close` continue to work as a single-stream facade (used by existing plugin unit tests and by any caller that does not know about `Endpoint`); the host type-asserts `Endpoint` and uses the streaming path when present. `Plugin.Info`, `Diagnostics`, `EventSource`, `Prober` and `PauseController` remain; for endpoints, `Events()` and `Diagnostics()` are endpoint-scoped (aggregate underruns, endpoint loss/reset), with an optional per-stream `StreamDiagnostics{Underruns() uint64}` if a backend can report per stream.
- **Threading requirements for `Endpoint`:** `OpenEndpoint`/`CloseEndpoint` are serialised by the endpoint runtime and never overlap an `OpenStream` or live stream after close fencing; `OpenStream` may run concurrently from multiple workers while the endpoint is Ready; the returned `Stream` values are independent and must be safe against other streams' operations; backends must not hold a global mutex across blocking stream I/O. RT callbacks remain allocation-free and non-blocking.
- **Generic, not PipeWire-specific:** no host code may assume node graphs, ports, PCM handles or network sockets. A future network sink implements the same `Endpoint`/`Stream` contract with per-stream framing IDs (see §2.6). Out-of-process sink plugins are not enabled by this ADR — v2.x sinks remain compile-time in-process (ADR-0007) — but the contract carries no in-process assumptions beyond the Go interface; a future RPC-backed implementation can map `StreamID` and per-stream terminal calls onto frames.
- **Versioning:** additive compile-time extension under the same policy as ADR-0006/0008/0010; existing required methods and optionals are unchanged. No new build tag or linkage is introduced by the contract itself.

### 2.3 Endpoint runtime state machine and lifecycle

Each endpoint runtime has a controller goroutine owning an explicit state enum:

| State | Meaning | Admission | Prewarm | Events |
|---|---|---|---|---|
| `Closed` | No endpoint open; no active streams | May trigger open | Triggers open | none |
| `Opening` | One single-flight endpoint open in flight (host timeout, late-open cap) | Waiters queue on the in-flight open | Joins the same open | none |
| `Ready` | Endpoint open; streams may be created | Admit up to capacity; `OpenStream` | No-op | `DeviceLost`/`DeviceReset`/`ErrEndpointLost` handle |
| `Recovering` | Endpoint lost/broken; fencing old handle and failing active streams | Waiters remain queued | Skipped | old event channel stopped/drained |
| `Closing` | Shutdown; no admissions | Refused (`ErrShutdown`) | Refused | none |
| `Closed` (post-close) | Old handle closed; normal state for reopen | Next admission opens | — | — |

Transitions:

- `Closed → Opening`: first stream admission (first PCM chunk) or prewarm. Open uses the dispatcher lifetime context (never a request context), the existing per-endpoint timeout (`sink_open_timeout_ms`, default 1500 ms), exponential backoff 100 ms → 2 s on failure, and at most two abandoned late opens (one handle closed on late success) — ADR-0001 values, now per endpoint instead of per module. Open attempts on different endpoints are independent (no global device executor or semaphore).
- `Opening → Ready`: open succeeded; capability (`Concurrency`/`MaxStreams`) is final (except ALSA runtime demotion) and `Info().Achieved` is available. All queued admissions proceed: exclusive/bounded ones race for slots through the admission queue; shared ones create streams concurrently.
- `Opening → Closed`: open failed or timed out; the failure is remembered in the backoff window (requests inside it fail fast with the open error, as today); waiters are settled with that error.
- `Ready → Recovering`: `EventDeviceLost`, `EventDeviceReset`, `ErrEndpointLost` from any stream operation, or shutdown of the backend session. The endpoint runtime marks the endpoint broken, immediately fails every **active** stream on it (each worker receives a post-admission failure mapped exactly as today: text `703 CANCELED`, binary id-carrying `502`/`503`; no mid-utterance retry), keeps queued admissions waiting, and waits for all active streams to finish their bounded terminal `Cancel`/`Close` before closing the old handle (`sink_close_wait`, 500 ms bound as today).
- `Recovering → Closed → Opening`: once the old handle is fenced and closed, the next queued admission or prewarm opens a fresh endpoint (fresh plugin instance via `SinkFactory` for the endpoint's backend kind). For a `DeviceReset` with a known new sample rate, the new endpoint/streams open at the new rate (ADR-0006 semantics). Backoff applies to failed reopen attempts.
- `Ready → Closing → Closed`: shutdown. Admissions stop, every active stream is cancelled (bounded per-stream cancel budget within the existing shutdown grace), streams close, then `CloseEndpoint`. `Close`/`CloseEndpoint` never overlaps an active stream or in-flight open (close fencing carried forward).

Prewarm opens only the endpoint (shared resources, capability, device readiness); it creates **no stream** and therefore never blocks or serialises against an active stream on a shared endpoint. On an exclusive endpoint prewarm opens the device without holding a stream slot; the first stream reuses it. For an `"auto"` route prewarm still walks the candidate chain and sticks to the first endpoint that opens. Legacy single-stream plugins keep the prewarm format behavior (first format pins the handle unless `StreamConfigurable`); shared endpoints open per stream, so prewarm's nominal format never pins later streams.

### 2.4 Stream admission, priority, cancellation, pause and drain

**Admission point is unchanged:** a triple worker requests an output stream when its first PCM chunk for an utterance segment arrives, so engine synthesis is not blocked by output availability, and errors surface post-`Synthesize` per existing wire mapping. Admission steps:

1. Resolve the endpoint chain (ADR-0010 routing, §2.7).
2. Endpoint runtime checks state and capacity. For an unbounded shared endpoint with capacity available this is a fast path: ensure the endpoint is open (single-flight), then call `OpenStream`.
3. For an exclusive endpoint, or a bounded shared endpoint that is full, enqueue the request in the endpoint admission queue (cancellable via request/stream/dispatcher context). A queued request that is cancelled or abandoned is removed without touching the backend.
4. Grant a slot → `OpenStream` (with the request context for cancellation, but endpoint open itself never under a request context) → return the stream handle; the worker performs the first `Write`.
5. On `OpenStream` failure: release the slot, settle the admission failure; for an `"auto"` route the ADR-0010 fallback triggers still apply at acquisition (never mid-utterance).

**Admission ordering (capacity-limited endpoints only).** Five priority lanes `IMPORTANT > MESSAGE > TEXT > NOTIFICATION > PROGRESS`, FIFO within a lane, aging 5 s per lane (effective-lane promotion), deterministic lane selection identical to the current arbiter (`internal/dispatch/arbiter_control.go:1035` and helpers; priority enum order in `internal/types/types.go:13-20`). The per-triple queue of ADR-0002 is unchanged and independent: pending requests of the same `(client, engine, voice)` are ordered there before reaching any endpoint. Cross-endpoint priority does not exist: an endpoint queue only orders streams for that endpoint.

**Preemption rule (clear separation of "same stream" vs "other streams"):**

- **Shared endpoint with free capacity:** no preemption, ever. Priority does not stop or duck a stream already playing, and does not cancel streams on other endpoints. Priority is passed in `StreamConfig.Priority` as advisory metadata only; a backend may use it for its own rendering policy (e.g. a network receiver mixing announcements over music) but MUST NOT use it to cancel other streams.
- **Exclusive endpoint, or saturated bounded shared endpoint:** when a waiter arrives (or capacity frees) and the endpoint cannot admit it concurrently, the waiter may preempt **at most one active stream on the same endpoint** only if `shouldPreempt(waiter, victim)` holds — strictly higher host priority (`pushed < current`) and the upstream `types.Preempts(pushed, current)` relation (`internal/dispatch/triple.go:124-126`; `internal/types/types.go:51-62`). Equal priority never preempts. Among multiple preemptible active streams on a bounded endpoint, the victim is the lowest-priority active stream; ties go to the earliest admitted. All other active streams on that endpoint are untouched.
- **Preemption mechanics:** the victim is revoked (its `Preempted()` channel closes and its context is cancelled), its worker stops writing and runs the bounded terminal `Stream.Cancel` (residual audio discarded) and `Close`; only then is its slot granted to the best waiter (normal lane ordering), so the old **residual-Cancel-before-next-first-Write** rule holds per slot, not per endpoint. The victim's request gets the same outcome as today (preemption-induced cancel handling per ADR-0002; `voicegod` metrics record the preemption with the endpoint label).
- **Bounded endpoint saturation without preemption:** waiters remain queued in lane order and are admitted as slots free; aging prevents starvation.

**STOP/CANCEL scoping (ADR-0002 preserved exactly):**

- `STOP` cancels only the active request of each matching triple (including while it waits in the endpoint admission queue or in `OpenStream`), and never touches another stream, another triple or another endpoint.
- `CANCEL` cancels the matching triple's active request and drains/retires its queued requests; other triples' concurrent streams on the same endpoint continue.
- Cancelling a queued admission returns `703` without backend access. Cancelling an active stream cancels its `Write`/`Drain` context; the worker then calls that stream's `Cancel` (idempotent; mark abandoned → discard this stream's backend audio → reset this stream's resampler → clear stream-open) and `Close`. No other stream waits on this cancel; there is no endpoint-wide residual barrier except the slot barrier for a preempted exclusive/bounded slot.
- A stream that performed at least one `Write` receives exactly one terminal `Drain` (clean EOF) or `Cancel` (cancellation, preemption, stream error, wedge); this carries ADR-0001 S0.3 forward per stream. On `Write`/`Drain` errors the stream is cancelled/closed best-effort; the endpoint stays usable unless the error is endpoint-level (§2.5).

**Pause/Resume (ADR-0008 preserved per stream):**

- Pause affects only the targeted request/stream. Other concurrent streams on the same endpoint keep playing. When the backend implements `PausableStream`, the owning worker invokes `Pause`/`Resume` at a quiescent point (after an in-flight `Write` returns) and stops/resumes feeding; without it the host fallback is to stop writing while holding the stream open. The paused stream remains active and holds its slot. On an exclusive endpoint this preserves the ADR-0008 "lease-hold limitation" (the single slot is held while paused); on a shared unbounded endpoint nobody else is blocked; on a bounded endpoint one slot is held.

**Drain:** per stream; blocks only that stream until its own queued audio has played out, then `Close`s it and releases its slot. Other streams continue uninterrupted. Endpoint `CloseEndpoint` runs only after all streams are closed.

**Backpressure:** each stream's `Write` blocks on that stream's own backend buffer and must return promptly on context cancellation. A backpressured stream must not stall other streams (per-stream buffering; no shared condition variable held across I/O). Host admission never buffers PCM; the engine stream's gRPC flow control remains the upstream tail of the chain.

### 2.5 Failure modes and fault isolation

| Failure | Scope | Behaviour | Wire / request outcome (preserved) |
|---|---|---|---|
| Endpoint `OpenEndpoint` fails / times out | Endpoint | State `Opening → Closed`, backoff armed; waiters fail fast; late success closes the abandoned handle (max 2) | Post-admission failure per framing; `"auto"` may fall back to next endpoint at acquisition (ADR-0010 triggers; not cancel/deadline, not `ErrSinkStuck`, not format mismatch) |
| `OpenStream` stream-local error | Stream/slot | Slot released; endpoint stays `Ready`; other streams unaffected | Request fails (error event); explicit endpoint never falls back |
| `OpenStream` returns `ErrBusy` on declared-shared endpoint | Endpoint | Demote endpoint to exclusive for the session (log WARN once, metric), retry admission via the exclusive queue; in-flight streams continue | Waiting request admitted once a slot frees; no spurious failure |
| `Write`/`Drain` stream-local error | Stream | Cancel/close this stream; endpoint stays healthy; other streams unaffected | Request fails per existing mapping (`703` text / id `502` binary) |
| `ErrEndpointLost`, `EventDeviceLost`, `EventDeviceReset` | Endpoint | `Ready → Recovering`; all active streams fail; queued admissions stay queued and reopen after fence/close; reset rate applied on reopen | All active requests fail once (no mid-utterance fallback); queued requests proceed on fresh handle |
| Format mismatch (legacy non-stream-configurable exclusive plugin only) | Stream | Rejected at admission as today; shared endpoints configure format per stream | Existing `ErrFormatMismatch` mapping; never triggers auto fallback |
| Stuck stream operation (ignores ctx past the stuck budget, e.g. 2 s) | Stream | New streams on an unbounded shared endpoint keep working; the stuck stream is quarantined as leaked and its request gets `ErrSinkStuck`; on an exclusive endpoint the single slot is quarantined and the endpoint refuses new admission until the op returns (`ErrSinkStuck`, existing behaviour) | Existing mapping (text terminal `703`, binary id-carrying `502`/`503` for `ErrSinkStuck`) |
| `Stream.Cancel` fails during teardown | Stream (shared) / Endpoint (exclusive) | Shared: stream marked leaked (counted, slot retained until endpoint close or shutdown), endpoint and peers unaffected, ERROR log + leak metric. Exclusive: endpoint marked broken and reopened for the next admission (as today) | Original request already failed/cancelled; leak surfaced via logs/metrics |
| `CloseEndpoint` does not return during shutdown | Endpoint | Bounded by `sinkCloseWait`/shutdown grace; dispatcher proceeds (existing bounded teardown) | Shutdown completes within grace |
| `ErrShutdown` while closing | Endpoint | Admissions refused | Existing shutdown error path |

Additional invariants:

- A failing stream never triggers endpoint teardown unless the error is endpoint-scoped (`ErrEndpointLost`/device event) or the endpoint is exclusive (where one stream is the endpoint handle).
- Device loss events are delivered per endpoint; because active streams may be many, the endpoint runtime iterates its active set once, closes each worker's preemption/abort channel, and carries the event reason into each stream's failure.
- `EventDeviceReset` records the new rate for the reopen; streams that were active still fail (no mid-utterance format change); queued/new streams use the new rate.

### 2.6 Backend behaviour (normative per backend kind)

All existing backend config keys keep their names and meanings; new keys are additive. Each configured endpoint gets its own backend session (a second `alsa` endpoint does not share a `snd_pcm_t` with the first; a second `pipewire` endpoint has its own context/core; in-process immutable resources such as the dlopen handle or resampler tables may be shared).

| Backend | Endpoint resource | Stream resource | Concurrency | Failure/recovery notes |
|---|---|---|---|---|
| **PipeWire** (`pipewire`) | One `pw_main_loop` + `pw_context` + `pw_core` connection per endpoint (current single-handle setup at `backend_pipewire.go:610-696` split so context/core live at endpoint level); `client_name` (default `voicego`), `target` (default sink), `rate`/`format`/latency/ring/drain keys as today | One `pw_stream` node per stream in the endpoint's context, linked to `target` (or default), own SPSC ring + per-stream libsamplerate + drain/underrun/pause state | **Shared**, `MaxStreams` default 0 (unbounded; optional config key). The PipeWire graph mixes/sums all linked streams | Per-stream `Cancel` destroys/flushes only that `pw_stream`; peers keep playing. Endpoint loss (core disconnect/target loss) = `DeviceLost` → all active streams fail; new endpoint reconnects. Pause maps to per-stream active/inactive, not endpoint-wide. `Probe` unchanged (side-effect-free, stub returns `ErrUnavailable`) |
| **JACK2** (`jack2`) | One JACK client per endpoint (`client_name` default `voicego`, unique suffix/actual name via `jack_get_client_name`); one process callback and one control/monitor thread; configured `ports` target list | Per stream: its own pair of output ports registered on the endpoint client and connected to the configured `ports`, plus its own SPSC ring and libsamplerate; the JACK graph sums all connected port pairs | **Shared**, `MaxStreams` default 0 (optional cap). The JACK server mixes, not the host | Port registration/unregistration is RT-safe: the process callback only reads port buffers/rings for live streams (atomic snapshot/refcount or pre-registered pool); closing one stream unregisters only its ports and must not glitch peers. `EventSource` (`DeviceLost`/`DeviceReset`) is endpoint-scoped; all active streams fail on loss. Pause fills silence for that stream's ports only. `client_name` collision must use the actual JACK-assigned name |
| **ALSA** (`alsa`) | Device string `device` as today; new additive key `concurrency = "auto" \| "exclusive" \| "shared"` (default `"auto"`), optional `max_streams` (shared only) | **Exclusive mode:** one `snd_pcm_t` owned by the endpoint, one active stream at a time; existing per-utterance reconfigure/resampler behavior preserved (`headroom_db`, `period_us`, `buffer_us`, `max_chunk_frames`). **Shared mode:** each stream opens its own `snd_pcm_t` on the same device string with its own writer/resampler/headroom | `"auto"`: `hw:`/`plughw:` → **Exclusive**; `default`/`sysdefault`/`dmix:*`/`pipewire`/`pulse` → **Shared**. Explicit keys override. Runtime `EBUSY`/`ErrBusy` on a second concurrent open demotes Shared → Exclusive for the session (WARN once + metric) | Shared relies on ALSA's dmix/plug/PipeWire PCM mixing; `hw:` is the documented intrinsically serialising backend (endpoint queue + priority/preemption exactly like today's arbiter). Shared streams are isolated on cancel/error. ALSA reports loss via `Write`/`Drain` errors (`ErrEndpointLost`/ENODEV), no hotplug event today. Stub remains available for tests and reports the same declared capability |
| **null** (`null`) | None | Per-stream state only; discards PCM; format-agnostic; Pausable no-op | **Shared**, unbounded | Always available; never fails; useful for concurrency tests and headless bring-up |
| **Future network sink** (generic contract; e.g. a hypothetical `netcast`) | Endpoint-scoped network session(s) to the receiver (TCP/TLS/QUIC/HTTP or similar), with reconnect/backoff and jitter policy configured in the endpoint file | A multiplexed logical stream with a unique `StreamID`; frames carry open/audio/drain/cancel/pause/resume/close for that ID; per-stream bounded send queue and codec/resample state | **Shared** when the remote receiver renders/mixes streams concurrently (the expected design); a protocol that can serve only one stream must declare **Exclusive** and is supported by the same host queue | `Write` blocks on the bounded per-stream send queue and returns promptly on ctx cancel; per-stream `Cancel` sends a cancel/abort for that ID only (receiver drops that stream's audio, never peers); endpoint network failure = all active streams fail, next admission reconnects (no mid-utterance resume); priority passed as advisory metadata for receiver-side ducking/mixing; no host assumptions about codec or transport. Out-of-process loading is a separate future ADR |

Stub builds keep their availability semantics: the `pipewire` stub returns `ErrUnavailable` so `"auto"` skips it; `alsa`/`jack2`/`null` stubs stay available for tests; stubs advertise the same static concurrency defaults as their real counterparts so unit tests exercise shared admission without native libraries.

### 2.7 Configuration, routing, `auto`, and backward compatibility

**Endpoint identity (additive config key).** An included output file (`[[include.output]] path = ...`) keeps `name` as the **backend kind** (`pipewire`, `alsa`, `jack2`, `null`, future). It gains one optional key:

```toml
# /etc/voicego/outputs/speakers.toml
endpoint = "speakers"   # optional endpoint ID; when absent, ID = name (legacy)
name = "pipewire"       # backend kind (unchanged)
target = "alsa_output.pci-0000_00_1f.3.analog-stereo"
# ... existing backend keys unchanged ...
```

```toml
# /etc/voicego/outputs/card2.toml
endpoint = "card2"
name = "alsa"
device = "hw:1,0"       # exclusive example (explicit card)
concurrency = "auto"    # auto => hw:/plughw: exclusive, others shared
```

- Endpoint ID grammar: same as engine names (`^[A-Za-z0-9][A-Za-z0-9._-]*$`), must not be `"auto"`, unique across all `[[include.output]]` files. `config.Output` gains `Endpoint string \`toml:"endpoint"\`` with `EndpointID()` returning `Endpoint` if non-empty else `Name`; `stripKnownOutputKeys` also removes `endpoint` from the opaque Extra map (`internal/config/load.go:417-419`). Multiple files may share `name` (backend kind) when their endpoint IDs differ.
- Validation (`internal/config/validate.go`): duplicate effective endpoint IDs are rejected (message names the endpoint/field; legacy duplicate-`name` case keeps an equivalent error); `[defaults].output_module`, every non-empty `[[engines.engine]].output_module` (including disabled entries, `:450-454`) and legacy `[[include.speech]].output_module` must name a loaded endpoint ID or `"auto"` (`ValidateSinkRef`, `:359-382`); `"auto"` requires at least one endpoint; the legacy `alsa`-required check (`:190`) accepts any endpoint whose backend kind is `alsa`. `dispatch.New` validates the same maps; `voicegod -lint` prints auto candidates as endpoint IDs and validates endpoint uniqueness. Config errors happen before any plugin construction/device open.
- **Engine selection:** `[[engines.engine]].output_module` keeps its exact role and syntax; its value is now an endpoint ID (for legacy configs the endpoint ID equals the backend-kind name, so no file changes are needed). There are deliberately **no per-engine endpoint definition sections**: endpoints are shared process resources opened once, so defining the same endpoint inside several engine blocks would duplicate device connections or require hidden deduplication. Operators define endpoints once under `[[include.output]]` and let engines reference them by ID (e.g. engine A `output_module = "card1"`, engine B `output_module = "card2"`, engine C `output_module = "kitchen-net"`). This is the requested per-engine output override, unchanged in location and precedence.
- **`auto` order:** fixed backend-kind order remains `pipewire → alsa → jack2 → null` (`internal/dispatch/sinkroute.go:24-26`). With named endpoints the candidate list is the expansion of that order: for each kind, all loaded endpoints of that kind in `[[include.output]]` declaration order, deduplicated. For legacy configs (one endpoint per kind, ID = kind) the list is byte-for-byte the old order. `Prober` is invoked on each candidate endpoint's plugin instance (same side-effect-free contract); boot probe picks each source's initial sticky endpoint; sticky state is keyed by `(source, endpoint ID)`; request-time fallback walks the remaining candidates, logs `from`/`to` endpoint IDs and increments `voicegod_sink_fallbacks_total{from,to}`. Explicit endpoint IDs never fall back; no mid-utterance fallback; sticky choices are re-probed on a committed SIGHUP reload of loaded endpoints (ADR-0010 2026-12-25 amendment; periodic timer re-probe remains deferred). Operators with several endpoints of one backend kind should prefer explicit per-engine overrides rather than relying on `auto`.
- **Runtime wiring:** `cmd/voicegod/main.go:637-655` iterates configured endpoints: `plugin := newSinkPlugin(oc.Name /* backend kind */, logger)`, stores it under `epID := oc.endpointID()`, and builds `apisink.Config{Name: oc.Name /* backend kind */, Extra: oc.Extra}`. `Config.Name` must stay the backend kind: `plugins/output/pipewire/config.go:143-144` (and `:155-156`) rejects any `Name` other than `"pipewire"`, and the FROZEN `internal/sink.OutputConfig.Name` registry key follows the same convention. The endpoint ID is host-side identity (runtime map key, logs, metrics, routing); an optional additive `apisink.Config.EndpointID` field lets a plugin log/distinguish multiple instances of one backend without changing the `Name` validation. The dispatcher records each endpoint's backend kind so `SinkFactory(backend string)` reopens the right backend for `epID`; `dispatch.Config` gains an internal backend map (or an endpoint-spec struct) while existing `SinkFactory func(string)` call sites that pass a module name keep working for legacy configs where name == ID (the existing `arbiter_control.go:1180-1181` "fill empty `cfg.Name` from module" uses the backend kind). Logs add `endpoint` and `backend` attributes; existing `module` metric labels carry the endpoint ID (legacy dashboards unchanged when ID = kind).
- **Backward compatibility matrix:**
  - Existing `[[include.output]]` files (no `endpoint` key): endpoint ID = `name`; `[defaults].output_module` / engine overrides unchanged; `"auto"` candidate order unchanged; prewarm/fallback behavior unchanged.
  - Existing `pkg/api/sink.Plugin` implementations and fakes: compile unchanged; host wraps them as exclusive endpoints (one active stream, admission queue, residual Cancel, reopen), preserving prior serialization semantics.
  - Real built-in backends (`pipewire` on a PipeWire graph, `jack2`, ALSA `default`/`pipewire`/dmix, `null`): now shared by default, so engines sharing one endpoint play concurrently — the intended behavioral change. Raw ALSA `hw:`/`plughw:` remains exclusive and keeps priority/aging/preemption serialization.
  - Existing dispatch tests that assert cross-engine serialization on a default/null/pipewire module must be split: exclusive-fake cases remain valid; shared-backend cases assert concurrency. Tests/fakes relying on `arbiters map[string]*outputArbiter`, `Lease`, `OutputArbiter` internal APIs (`internal/dispatch/arbiter.go:43-100`) need adaptation to the internal endpoint runtime (internal APIs, not public).
  - SSIP wire, `SET OUTPUT_MODULE`, `LIST OUTPUT_MODULES`, reply codes and `docs/WIRE_DIVERGENCES.md`: unchanged.

### 2.8 Wedge watchdog contract and the false-wedge bug

Normative contract (independent of the implementation fix): **the inter-chunk engine-wedge watchdog measures only gaps between chunks of a running engine `Synthesize` stream.** It must be suspended while the triple worker is blocked on host-side output admission (endpoint admission queue wait, endpoint open wait, `OpenStream`, preemption/slot wait, pause wait) and re-armed only when the worker is again waiting for the next chunk from the engine. Waiting for an output is not evidence of an engine wedge, and must never trigger `EngineRestart`/`RestartOnWedgeClient` or an `ERR ENGINE_WEDGE`/502.

Current bug (to be fixed separately by go-engineer, with a regression test, not as part of this architecture's implementation): `streamChunks` resets `recvTimer` at `internal/dispatch/triple.go:1535`, then blocks in `acquireLease` (`:1609`, `:1900`) while the timer keeps running; a >3 s lease wait can win the select and log `dispatch: stream.Recv timeout — engine wedge suspected` for a healthy engine (observed 23:16:57, client 1 msg_id 120). The shared-endpoint path makes such waits rare for mixing backends, but exclusive/bounded endpoints still queue; therefore the fix is required on the current single-lease code as well and remains required after this ADR. The fix should stop/arm the timer around the admission wait (or otherwise exclude the wait from the deadline) and add a regression test where an exclusive endpoint holds a lease for >3 s while the engine has already produced its chunk; the test must assert no restart request and no wedge error.

### 2.9 Disposition of ADR-0001 and related ADRs

- **ADR-0001 — superseded by this ADR upon acceptance.** Its "one sink handle per output module owned by one per-module Output Arbiter with one active lease" is replaced by "one endpoint runtime per endpoint, one shared backend session, concurrent per-utterance streams where the backend declares `ConcurrencyShared`". Carried forward verbatim in spirit, restated at endpoint/stream granularity: single ownership of a handle/stream, lease/admission priority lanes + aging + FIFO, strict-higher preemption (`shouldPreempt`), residual `Cancel` before the next stream's first `Write` on a reused slot, one terminal Drain/Cancel per stream, close fencing (no `Close` under a live operation), open timeout/backoff/late-open cap, device-loss reopen with queued waiters surviving, `ErrSinkStuck` containment, prewarm single-flight, and per-module metrics renamed to endpoint labels. Changed: one active lease per module → up to N concurrent streams; per-module device executor → per-stream owner goroutines; queue/preemption only when capacity is limited; JACK one client per module → one client per endpoint with per-stream ports; residual Cancel is per stream/slot, not endpoint-wide. ADR-0001's header gets a "superseded by ADR-0016 (proposed)" note now and becomes fully superseded when this ADR is accepted; the historical text stays for provenance.
- **ADR-0002 (per-triple queue, STOP/CANCEL, priority):** unchanged. Clarified interaction: the per-triple queue still runs before any endpoint; a preemption at the endpoint cancels only the victim stream on that endpoint (never another endpoint/triple), and STOP/CANCEL remain scoped to matching triples. Equal-priority preemption stays deferred (ADR-0009).
- **ADR-0006 (sink device events/diagnostics):** `EventSource` and `Diagnostics` become endpoint-scoped; `DeviceLost`/`DeviceReset` fail all active streams on that endpoint, keep queued waiters, and reopen a fresh endpoint; diagnostics counters are endpoint aggregates (optional per-stream `StreamDiagnostics`). `voicegod_sink_device_loss_total{module,kind}` keeps the label name `module` with the endpoint ID (legacy ID = kind).
- **ADR-0007 (engine plugin contract; sinks in-process):** sinks remain compile-time in-process in v2.x; the endpoint/stream API is additive and keeps the "plugin-ready" symmetry. Out-of-process sink loading is not decided here.
- **ADR-0008 (PAUSE/RESUME):** pause is per stream; optional per-stream `PausableStream` replaces endpoint `PauseController` for shared endpoints (legacy single-stream `PauseController` retained); exclusive slot hold and 704/705 wire semantics unchanged.
- **ADR-0010 (routing):** precedence, `"auto"` backend-kind order, probe/sticky/request-time-fallback triggers, no-mid-utterance-fallback and "explicit never falls back" are unchanged; values are endpoint IDs and `"auto"` expands endpoints by kind then declaration order; prewarm resolves routes to endpoints. `SET OUTPUT_MODULE` remains engine selection only.
- **ADR-0011 (native PipeWire sink):** the backend splits into endpoint-level connection/context and per-stream `pw_stream`; existing config keys and dlopen/`ErrUnavailable`/`Prober` behavior are unchanged; `max_streams` is additive.
- **Docs to update after acceptance:** `docs/SPEC_V2.md` D6/sink sections (single handle per module → endpoint + streams), `docs/ARCHITECTURE_V2.md` "Sink lifecycle" (`:394-408`, `:456+`), `README.md:64,86,212,245`, `docs/CONFIG.md` (endpoint key, concurrency/max_streams, auto expansion), `configs/outputs/*.toml` comments/examples, `docs/DEPLOYMENT.md` output file table, `docs/MIGRATION.md` (additive note).

### 2.10 Normative invariants (summary)

- I1: No PCM mixing in `voicegod`/endpoint runtimes; concurrency is backend-provided.
- I2: Endpoints are process-wide configured instances; engines select by endpoint ID; multiple endpoints per backend kind are supported.
- I3: A plugin handle is never called concurrently by the host except `OpenStream` on a declared `Endpoint`; `ConcurrencyShared` requires `Endpoint`.
- I4: Every stream has one owner, one terminal Drain/Cancel after any Write, close fencing, and a per-stream context; admission cancellations never reach the backend.
- I5: Priority/preemption applies only to capacity-limited endpoints, only within one endpoint, only strictly higher priority, and affects at most one active stream; shared unbounded endpoints never preempt.
- I6: Device events/loss are endpoint-scoped and fail active streams only; queued waiters survive and reopen; no mid-utterance fallback.
- I7: No engine-wedge timing while waiting on output admission.
- I8: API/config changes are additive; legacy configs and `Plugin` sinks remain valid; SSIP wire is unchanged.

## 3. Alternatives considered

- **PCM mixer inside the Output Arbiter / `voicegod`** — owner rejected. Central mixing would require host-owned resampling clocks, a global writer and buffers, adds latency and a daemon-wide RT failure point, and directly contradicts requirement 3. Rejected.
- **One fresh sink `Plugin` per utterance (or per engine) using the existing single-stream contract** — the host could create a new handle per stream from the factory and rely on backends accepting multiple opens. Rejected as the primary model: per-utterance device/JACK-client/PipeWire-connection opens add first-chunk latency and churn, prewarm cannot be shared, exclusive devices fail with EBUSY at unpredictable points, and there is no shared endpoint to carry capability/admission policy or a network receiver session. It survives only as the legacy fallback wrapper for single-stream `Plugin`s.
- **Keep one arbiter per module and allow multiple leases on the same handle** — incompatible with the single-writer `Plugin` contract (`pkg/api/sink/sink.go:25-33`), leaves mixing/writing ownership inside the arbiter, and cannot express per-stream backend state (cancel/resampler/ports). Rejected.
- **One endpoint instance per (engine, endpoint) pair** — duplicates device/connection resources, cannot share a PipeWire/JACK/network session across engines, still serialises clients of the same engine, and makes sticky/device-loss state ambiguous. Rejected; endpoints are global, streams are per utterance.
- **PipeWire streams only / rely on PipeWire for every backend** — owner rejected; does not cover ALSA exclusive devices, JACK routing, null, or future network outputs, and ties the contract to one backend. The design keeps a backend-neutral endpoint/stream contract.
- **Per-engine endpoint definitions in engine sections** — rejected because endpoints are shared resources opened once; per-engine definitions would duplicate sessions or need silent deduplication, and engine configs are never parsed by `voicegod` (SPEC_V2 §5.2). Engines reference globally defined endpoint IDs via `output_module`.
- **Configurable `auto` order / per-endpoint priority** — deferred; fixed backend-kind order with declaration-order expansion preserves existing behavior and is sufficient for explicit multi-endpoint setups. A per-endpoint preemption toggle is likewise deferred (default matches ADR-0001 rules on capacity-limited endpoints).
- **Bake-off:** the contract choice is not contested after the owner's requirement (endpoints are global, concurrency in the sink layer, no host mixing). Backend-internal variants (JACK per-stream port pairs vs one summed port pair; PipeWire one shared loop vs per-stream loop; ALSA dmix vs plug) are performance/RT questions to settle with perf measurements and `/live-test` validation, not a separate architecture bake-off; no `/bakeoff` is recommended.

## 4. Consequences

**Positive**

- Engines/clients play simultaneously on a shared mixing endpoint (PipeWire graph, JACK server, ALSA dmix/plug, null, network receiver) without any host mixer; independent endpoints (card1, card2, network output) never interact.
- Device/connection setup and prewarm are amortised per endpoint; per-stream resource lifetime is short and isolated.
- Exclusive backends keep the proven ADR-0001 admission/priority/preemption semantics, now scoped to that endpoint only.
- Generic additive contract supports future network and other sink plugins; existing `Plugin` sinks and configs stay valid; SSIP wire unchanged.
- Clear ownership rules remove the single-device-executor bottleneck and make per-stream cancel/pause/failure isolation testable.

**Costs / risks**

- Significant refactor of `internal/dispatch/arbiter*.go` into endpoint runtimes and stream leases, plus `internal/dispatch/triple.go` integration; existing arbiter/flow tests and fakes need rework.
- Output plugins (`pipewire`, `jack2`, `alsa`, `null`) must be split into endpoint and stream objects and made safe for concurrent `OpenStream`; JACK RT port lifecycle and PipeWire multi-stream loops are subtle and need `/live-test` + `-race` + real-backend validation.
- Memory/CPU grows with active streams and backend connections (each stream has ring + resampler); `max_streams` provides an operator cap.
- ALSA shared capability is heuristic/config-dependent; runtime EBUSY demotion adds a state transition and must be tested with a non-mixing device.
- Behavior change: engines sharing a module (e.g. `auto`/`pipewire`/`jack2`/`null`) no longer serialise; clients that relied on incidental serialisation (e.g. queue order across engines) must use explicit exclusive endpoints or their own ordering.
- The pre-existing false-wedge timer bug remains until separately fixed; the contract now forbids it explicitly.

## 5. Metrics / how to validate

- **Concurrency (functional):** with N (e.g. 8) fake engines or fake clients on one shared endpoint, all N streams become active (`voicegod_sink_streams_active{module,backend}` gauge reaches N), all emit `700 BEGIN`/`701 END`, and loopback capture proves overlapping audio on PipeWire (`pipewire_real`), JACK (`jack_real`), and ALSA `default`/dmix (`alsa_real`); null sink covers unit/integration scheduling. Exclusive raw `hw:` (or a fake exclusive endpoint) proves one active stream at a time and retains lane/aging/FIFO ordering.
- **Latency:** first audio chunk p50/p99 ≤ 50 ms with 1 and with 4 concurrent streams on a prewarmed shared endpoint; synth-start p99 ≤ 30 ms for short utterances unchanged; measure cold endpoint open and OpenStream contribution separately. Zero underruns (`voicegod_sink_underruns_total`) over a 10-minute 4-stream soak (record 8-stream numbers; no regression vs single-stream baseline).
- **Priority/cancel/pause isolation:** STOP/CANCEL of one stream stops only that request's stream and emits `703` while a peer stream on the same endpoint continues glitch-free; `IMPORTANT` preempts a lower-priority active stream only on an exclusive/bounded endpoint, after residual `Cancel` (`voicegod_sink_residual_cancels_total`), leaving any other concurrent stream untouched; equal priority never preempts; neither stream preempts across endpoints; pause/resume affects one stream only (peer PCM continuity verified on loopback); preempted request mapping unchanged.
- **Failure modes:** endpoint loss (`DeviceLost`/`ErrEndpointLost`/JACK server stop/PipeWire target loss in an isolated `/live-test` environment) fails each active stream once, queued waiters reopen a fresh endpoint and succeed; a stream-local Write error leaves peer streams playing; stuck stream on a shared endpoint fails only its request (`ErrSinkStuck`) while a peer continues; failed Cancel leaks are counted (`voicegod_sink_stream_leaks_total`) without harming peers; shutdown with K active streams completes within the existing grace and passes `-race` close-fencing tests.
- **Wedge watchdog regression (separate fix):** an exclusive endpoint hold > 3 s (deterministic fake) produces no `dispatch: stream.Recv timeout — engine wedge suspected`, no `EngineRestart`, no `502`; the engine's produced chunk is written when admission succeeds.
- **Backward compatibility:** existing configs load and behave identically (endpoint ID = backend name, auto order, routing precedence); existing `pkg/api/sink` tests and single-stream fake tests pass; `make gate` (build, test, vet, fmt-check, real-backend compiles) plus `make race` on dispatch/plugins passes; legacy single-stream `Plugin` wrapper still enforces serialisation.
- **Config/lint:** duplicate endpoint IDs rejected with field error; two endpoints of one backend + per-engine overrides resolve correctly; `voicegod -lint` lists expanded auto candidates as endpoint IDs; invalid `concurrency`/`max_streams` values rejected.

Detailed implementation map, state tables and validation plan are in `docs/reports/2026-12-21-architect-multistream-output.md`.
