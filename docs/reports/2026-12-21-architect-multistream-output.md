# Multi-stream output — architecture report (supporting ADR-0016)

- **Author:** architect
- **Date:** 2026-12-21
- **Status:** design input for owner/orchestrator approval; decision recorded in `docs/adr/0016-multi-stream-output.md`
- **Scope:** design only — no implementation code. Repo facts verified 2026-12-21 against the working tree at `b580758` + untracked `docs/adr/0016-multi-stream-output.md`.

## 1. Summary

The owner requirement is concurrent playback by arbitrary engines/clients to configured outputs, with no host PCM mixer, a generic pluggable output contract and working per-engine overrides. Today one `outputArbiter` per output module owns one sink handle and grants one utterance lease at a time, so every engine sharing `auto`/`pipewire`/`alsa`/`jack2`/`null` serialises.

The design keeps the existing ownership discipline but applies it at two granularities:

1. **Output endpoint** — a named configured destination (`[[include.output]]` file + optional `endpoint` ID), instantiated once per process, owning one backend session (one PipeWire context/core, one JACK client, one device policy / network session, or the null sink). Endpoints are the unit of routing, probe/sticky fallback, prewarm, device lifecycle and concurrency capability.
2. **Output stream** — a per-utterance playback session created by the triple worker at first PCM chunk on an endpoint, with per-stream format/resampler/buffer/cancel/pause/drain and priority metadata. All concurrency comes from the backend (PipeWire graph, JACK server, ALSA dmix/plug/PipeWire, remote network receiver, null); `voicegod` never mixes PCM.

Endpoints whose backend declares `ConcurrencyShared` admit streams concurrently (bounded by an optional `MaxStreams`). Exclusive endpoints (raw ALSA `hw:`/`plughw:`, legacy single-stream `Plugin`s, or saturated bounded endpoints) keep the current priority admission queue, aging and strict-higher preemption, but scoped to that one endpoint. STOP/CANCEL and pause are per stream; device loss is endpoint-scoped and fails only active streams while queued waiters reopen a fresh endpoint.

A separate pre-existing bug (`recvTimer` running while blocked in `acquireLease`) causes false engine-wedge restarts; the design records the normative contract "no wedge timing while waiting on output admission" and recommends fixing it separately on current code.

## 2. Current-state audit

### 2.1 Dispatch and ownership

- `internal/dispatch/dispatch.go:213-228` holds `sinks map[string]apisink.Plugin`, `outputs map[string]apisink.Config`, auto/sticky state; `dispatch.go:449` builds `d.arbiters[name] = newOutputArbiter(d, name, outputs[name], plugin, logger, rootCtx)` — one arbiter per loaded output module.
- `internal/dispatch/arbiter.go:392` constructs the arbiter with `d.cfg.SinkFactory` (`dispatch.go:178-182`, `func(module string) (apisink.Plugin, error)`) used to build fresh handles on reopen/device loss. `cmd/voicegod/main.go:674-676` passes `newSinkPlugin(module, logger)`, relying on module name == backend kind.
- `internal/dispatch/arbiter_control.go`: `handleAcquire` (~193-229) checks stuck/open/format, calls `shouldPreempt` (~218-221) → `initiatePreempt` (945-966), otherwise appends a waiter; `grantNext` (1035) grants the single `a.active = l` (1111); `progressOnce`, device events (~137-170), prewarm (263), open failure/late open/close fencing, health ticker, shutdown all assume one active lease and one handle.
- `internal/dispatch/triple.go`: `shouldPreempt` (124-126) = `pushed < current && types.Preempts(pushed, current)`; `types.Preempts` (`internal/types/types.go:51-62`) implements the upstream speech-dispatcher rules; priority enum `types.go:13-20`. `process` (~485-575) resolves the route (~502) and runs segments; `processSegment` (~577+) acquires the engine gate (~868-883); `streamChunks` (~1022/1296) resets `recvTimer` at 1535, calls `acquireLease` at 1609 (`acquireLease` defined 1900-1970, route-aware auto fallback); `leasePreempted` ~1129-1134.
- Result: all triples whose route resolves to the same module queue behind one lease; even on PipeWire, JACK, dmix ALSA or null only one utterance plays at a time. Priority only preempts when strictly higher.

### 2.2 Routing and auto

`internal/dispatch/sinkroute.go`: `AutoOutputModule = "auto"` (:22), `autoSinkOrder = {"pipewire","alsa","jack2","null"}` (:26), `sinkRoute{source, auto, module}`, `buildAutoCandidates` (:49), `resolveSinkRoute` (:84), sticky state per route source, `ProbeAutoSinks` (:179-246), `probeSink`, `recordFallback`, `PrewarmSinkForEngine` (:277). ADR-0010 fixed precedence per SPEAK (internal `Request.OutputMod` > enabled engine override > defaults), sticky boot probe, request-time fallback eligibility, no mid-utterance fallback, no re-probe until restart. SSIP `SET OUTPUT_MODULE` is engine selection only (frozen D1).

### 2.3 Sink API and plugins

- `pkg/api/sink/sink.go:43-46` states methods are not concurrency-safe and the dispatcher drives Write/Drain from one writer goroutine; `Plugin` interface :47-127; `Info` :161-172; `Caps` :175-188 (`StreamConfigurable`, `EventSource`, `Pausable`); `Config` :194-217; `AchievedParams` :225-243.
- Optional interfaces: `events.go` (`EventSource`, `DeviceLost`/`DeviceReset`), `pause.go` (`PauseController`), `prober.go` (`Prober`, `ErrUnavailable`) — all additive precedents.
- PipeWire (`plugins/output/pipewire/apisink.go:29`, `Open` :115): one `APIPlugin` owns `pw_main_loop`, `pw_context_new`/connect, `pw_stream_new`/connect (`backend_pipewire.go:610-696`), one ring and resampler; config keys `target`, `rate`, `format`, `latency_ms`, `ring_periods`, `max_chunk_frames`, `drain_fudge_ms`, `drain_timeout_ms`, `client_name`; implements Diagnostics/EventSource/Pauser/Prober; stub Probe returns `ErrUnavailable`.
- JACK2 (`plugins/output/jack2/apisink.go:35`, `Open` :128): one `jack_client_open` (`backend_jack.go:454`) with two registered ports (`:474`, `:480`) connected to configured `ports` (`:597`), one ring/resampler; monitors, EventSource, PauseController; client-name collisions get a libjack suffix (`jack_get_client_name`).
- ALSA (`plugins/output/alsa/apisink.go:35`, `Open` :94): one `snd_pcm_open` (`backend_alsa.go:259`) handle and writer; open retry/backoff on EBUSY/EBADFD (89-192); `device` string passed as given (raw `hw:` is exclusive), `period_us` 10000, `buffer_us` 30000, `max_chunk_frames` 65536, `headroom_db` 3; diagnostics, no EventSource.
- null (`plugins/output/null/apisink.go:19`): discards PCM, format-agnostic, always available.
- Factory `internal/sink/factory/factory.go` `New(name, logger)` switches on backend name and returns a fresh `Plugin`; `Names()`.

### 2.4 Config coupling (blocker for multiple endpoints)

- Root config `Root{Server, SSIP, MTLS, Transports, Defaults, Include, Engines}`; `[[include.output]]` entries are `IncludeEntry{Path}` only (`internal/config/types.go:610-614`). Each output TOML has `name` = backend kind plus opaque backend keys (`types.go:672-680` `Output{Name, Extra}`). `internal/config/load.go:361-388` decodes each output file via `extraFromRoot`, strips only `name` (`stripKnownOutputKeys`, `:417-419`), appends `Loaded.Outputs`/`OutputBytes`.
- `cmd/voicegod/main.go:637-655` uses `oc.Name` both as backend factory argument (`newSinkPlugin(oc.Name, logger)`, :642) and as map key (`sinks[oc.Name]`, `outputs[oc.Name]`, :648/:654).
- `internal/config/validate.go`: duplicate sink names rejected (:171-176); legacy ALSA-required check looks for `"alsa"` in outputs/registry (:185-191); `ValidateSinkRef` (:359-385) accepts loaded names or `"auto"`; engine overrides validated for all `EnginesV2Spec` entries including disabled (:450-454), defaults (:127-136), legacy `include.speech` overrides (:160-161).
- Consequence: there is no way to configure two ALSA cards or two PipeWire targets as distinct endpoints; and a fresh plugin on reopen is selected by module name, not backend kind.

### 2.5 Tests asserting current serialization

`internal/dispatch/arbiter_flow_test.go` and related (`sinkroute_test.go`, `pause*_test.go`, `stop_speak_test.go`) assert single active lease, cross-request serialization, priority/aging/FIFO ordering, preemption only strictly higher, residual Cancel before next Write, cancel while waiting, device loss while queued, stream error mapping, shutdown active+waiter, prewarm concurrency, stuck-op containment and close fencing. These remain valid for exclusive endpoints/legacy wrappers; shared-endpoint cases need new expectations.

## 3. Target model (detail behind ADR-0016 §2)

### 3.1 Objects and ownership

| Level | Instances | Owner | Lifetime | State |
|---|---|---|---|---|
| Output endpoint | 1 per configured endpoint (process-wide) | Endpoint runtime (controller goroutine) | Until shutdown; backend session reopens on loss | `Closed/Opening/Ready/Recovering/Closing` + capability + backend session |
| Output stream | 1 per utterance segment on an endpoint | One triple worker goroutine | First PCM chunk → terminal Drain/Cancel + Close | Per-stream format/resampler/ring, pause, cancel context, priority metadata |
| Admission waiter | 1 per stream request queued on capacity-limited endpoint | Endpoint runtime | Until grant/cancel/fail | Priority lane, enqueue time, effective lane, request ctx |

No host-side PCM queue or mixer exists between streams. The only buffering is each backend stream's own ring/buffer (as today) plus the engine stream's gRPC flow control.

### 3.2 Endpoint runtime transitions

| From | Event | Action | To |
|---|---|---|---|
| `Closed` | Stream admission or prewarm | Start single-flight `OpenEndpoint` with dispatcher ctx, open timeout, late-open cap 2, backoff armed on failure | `Opening` |
| `Opening` | Open success | Record capability/Achieved, settle waiters (shared: OpenStream concurrently; limited: admission queue) | `Ready` |
| `Opening` | Open failure/timeout | Record failure in backoff window; fail waiters; close aborted handle | `Closed` |
| `Ready` | Stream admission with capacity | `OpenStream(ctx, StreamConfig)`; on success return stream to worker | `Ready` |
| `Ready` | Stream admission without capacity | Enqueue waiter (cancelable), run preemption check if strictly higher than an active stream | `Ready` |
| `Ready` | Active stream terminal Drain/Cancel/Close | Release slot, admit best waiter (after residual Cancel barrier for preempted slot), Close stream | `Ready` |
| `Ready` | `ErrBusy` from OpenStream on SHARED | Demote endpoint to exclusive for the session (WARN once, metric), retry admission via queue | `Ready` |
| `Ready` | `ErrEndpointLost`, DeviceLost/Reset, endpoint-wide error | Fail all active streams once (post-admission mapping), stop new OpenStream, keep waiters | `Recovering` |
| `Recovering` | All active streams fenced/closed | Close old endpoint (bounded) | `Closed` (next admission/prewarm reopens) |
| any | Shutdown | Refuse admissions, cancel active streams bounded, close streams, `CloseEndpoint` bounded | `Closing → Closed` |

Capability is fixed at open except ALSA runtime demotion. Opens of different endpoints are fully independent (no global device semaphore/executor). Within one endpoint, open is single-flight; a prewarm that arrives during `Opening` joins it; prewarm in `Ready` is a no-op.

### 3.3 Stream lifecycle and host interface

```text
request at first PCM chunk
   │ resolve route (ADR-0010) → endpoint chain
   ▼
endpoint.Admit(ctx, req, format)
   ├─ fast path (Shared, capacity available, Ready) ──▶ OpenStream ──▶ StreamHandle
   ├─ shared endpoint Closed/Opening ──▶ wait single-flight open ──▶ OpenStream
   └─ exclusive / bounded full ──▶ queue waiter ──(slot free/preempt)──▶ OpenStream
StreamHandle: Write(ctx, chunk)... → terminal Drain(ctx) or Cancel(ctx) → Close(ctx)
```

- The internal `Lease` returned by `acquireLease` today becomes a `StreamHandle` wrapper (Write/Drain/Cancel/Close/Pause/Resume/Preempted/Progress); `acquireLease` becomes `acquireStream` returning the same shape so `triple.go` changes are localised.
- A stream whose first `OpenStream` attempt fails after being dequeued is settled as an admission failure; "residual Cancel before slot reuse" applies only to a stream that had written PCM and was preempted/cancelled on a capacity-limited endpoint.
- Worker-side terminal path must be exactly-once: `Drain` on clean end (if any Write happened), `Cancel` on request cancel/preemption/stream error/wedge, then `Close`. The endpoint runtime enforces slot release on Close (or on lease invalidation) and never calls stream methods itself; it only closes the stream's abort channel/context.

### 3.4 Priority, preemption, STOP/CANCEL, pause (summary table)

| Situation | Admission | Preemption possible? | Scope of STOP/CANCEL | Pause effect |
|---|---|---|---|---|
| Shared endpoint, capacity free | Immediate concurrent stream | Never; priority advisory metadata only | Own stream(s) only | Own stream only (optional PausableStream else stop feeding) |
| Shared endpoint, `MaxStreams` reached | Queue lanes/aging/FIFO | Only if waiter strictly higher than the lowest-priority active stream; one victim; victim's worker cancels/closes before slot grant | Same | Paused stream holds one slot; peers unaffected |
| Exclusive endpoint (hw ALSA, legacy Plugin) | Queue lanes/aging/FIFO | Only strictly higher than the single active stream; residual Cancel before next stream's first Write | Same | Paused stream holds the single slot (ADR-0008 lease-hold) |
| Any other endpoint | Independent | Never across endpoints | Never crosses endpoints | Never crosses endpoints |

`shouldPreempt(pushed, current) = pushed < current && types.Preempts(pushed, current)` is retained; equal priority never preempts (ADR-0009 BLOCK deferral unchanged). Victim selection on a bounded endpoint with multiple active streams: lowest priority, tie → earliest admitted. Preemption is revocation of one victim + slot barrier, not endpoint-wide teardown.

### 3.5 Failure isolation matrix (detail)

| Event | Endpoint state | Streams | Queued waiters | Requests |
|---|---|---|---|---|
| Open endpoint fail/timeout | Opening→Closed, backoff | none | fail with open error (auto may fall back at acquisition) | mapped failure |
| OpenStream local error | Ready | none created | next waiter attempted | request fails; explicit endpoint no fallback |
| OpenStream `ErrBusy` on Shared | Ready→exclusive | existing continue | requeued to exclusive queue | admitted later |
| Write/Drain stream error | Ready | this stream cancelled/closed | unaffected | this request fails (`703`/id `502`) |
| Stream stuck > stuck budget | unchanged (shared); exclusive quarantined | this stream leaked/quarantined; peers continue (shared) | continue (shared); blocked (exclusive) | `ErrSinkStuck` mapping |
| Stream Cancel failure | Ready (shared) / Recovering (exclusive) | shared: leaked/counted, peers continue; exclusive: endpoint broken/reopened | continue/requeue | original request already terminal |
| DeviceLost/Reset, `ErrEndpointLost` | Ready→Recovering→Closed | all active fail once (text `703`, id `502`/`503`) | stay queued, reopen fresh endpoint | no mid-utterance retry; next SPEAK may fall back if auto |
| Shutdown | Closing | bounded cancel/close | refused/cancelled | shutdown errors per existing semantics |

## 4. Sink API sketch (additive)

Full sketch in ADR-0016 §2.2. Key properties:

- Zero-value `ConcurrencyExclusive` preserves all existing `Plugin` behavior; host wraps legacy plugins as exclusive endpoints with one backend session.
- Helper to compute effective capability: `Shared` only if `Caps.Concurrency == ConcurrencyShared` and plugin implements `Endpoint`; `MaxStreams < 0` invalid (treated as 1); `MaxStreams == 0` unbounded.
- `OpenEndpoint` is called with a dispatcher-owned context (not request ctx); `OpenStream` receives a request-scoped context but implementations must not leave resources behind on cancel; `Stream.Write` must return promptly on ctx cancellation and must never affect peer streams.
- `StreamConfig` carries `StreamID`, `Format`, `Priority` (advisory), `ClientID`, `MessageID`, frame hints.
- Optional `StreamDiagnostics{Underruns() uint64}`; endpoint-level `Diagnostics` remains aggregate.
- No changes to `internal/sink` (FROZEN).
- Compile-time interface assertions in plugins (`var _ sink.Endpoint = (*APIPlugin)(nil)`) so future contract drift is caught.

## 5. Backend implementation notes

### 5.1 PipeWire (`plugins/output/pipewire`)

Current: per handle `pw_main_loop_new`, `pw_context_new`, `pw_context_connect`, `pw_stream_new`, `pw_stream_connect`, ring, resampler (`backend_pipewire.go:610-696`). Split:

- Endpoint: `pw_main_loop` + thread, `pw_context` + `pw_core`, config target parsing (`target`), `client_name`, default rate/format/latency; `Probe` unchanged (side-effect-free; missing lib/daemon/target → `ErrUnavailable`; stub Probe `ErrUnavailable`); endpoint `EventSource` watches core disconnect/target removal → `DeviceLost`; `DeviceReset` with new rate if known (streams re-resolve format per Variant C).
- Stream: own `pw_stream` node in endpoint context linked to `target`; own SPSC ring (config `ring_periods`, `max_chunk_frames`), own `libsamplerate` instance, drain timer (`drain_fudge_ms`, `drain_timeout_ms`), pause gate (set stream inactive / stop feeding), underrun counter per stream. `Cancel` destroys only that stream node and resets its ring state (JACK_RT_BUG invariants preserved per ring: writer never resets; RT sole-reader cleans).
- `ConcurrencyShared`, `MaxStreams` config key optional default 0. Endpoint `OpenEndpoint` must not create a stream; a default/unspecified format is not pinned.
- Separate `pipewire` endpoints each have their own context/core/client (independent loss domains); immutable libsamplerate/dlopen state may be shared.

### 5.2 JACK2 (`plugins/output/jack2`)

Current: one `jack_client_open` (`backend_jack.go:454`), two `jack_port_register` (:474/:480), `jack_connect` to configured `ports` (:597), one ring; RT process callback fills the two ports; pause gate; monitors; EventSource. Split:

- Endpoint: one JACK client (`client_name`, default `voicego`; actual name via `jack_get_client_name` for logs/ports), one process callback, one monitor thread; target `ports` (exactly 2 today; keep validation). Register/refresh/connect logic endpoint-level. Server shutdown/`jack_on_shutdown` → DeviceLost; sample-rate change → DeviceReset (endpoint reopens/reconfigures; active streams fail).
- Stream: own output port pair on the endpoint client connected to target ports, own ring + per-stream resampler, per-stream pause gate. JACK sums connected clients/ports in the graph.
- RT-safe stream add/remove: process callback iterates an immutable/lock-free snapshot of active streams (atomic pointer swap or preallocated pool with generation counters); port registration/unregistration happens from the stream lifecycle thread outside RT callbacks and must not block the callback or glitch peers; disconnect only that stream's ports on Close/Cancel. Ring lifetime must outlive port unregistration (RT may still be mid-callback), so free after a graph reorder grace or via deferred reclamation.
- `ConcurrencyShared` default, optional `max_streams`; endpoint `PauseController` is not used for shared streams — per-stream `PausableStream` gates the stream's ring/port output (silence) without touching peers.
- Per-stream port count doubles with streams; document `MaxStreams` guidance for large counts.

### 5.3 ALSA (`plugins/output/alsa`)

- Endpoint config adds `concurrency = "auto"|"exclusive"|"shared"` (default `"auto"`) and optional `max_streams` (shared).
- Auto heuristic: `device` starting with `hw:` or `plughw:` → exclusive; `default`, `sysdefault`, `dmix*`, `plug*`, `pipewire`, `pulse`, or unknown strings → shared. Rationale: raw hw/plughw cannot mix (second open EBUSY/EBADFD) and existing open retry/backoff assumes exclusivity; dmix/plug/pipewire/pulse route to a mixing PCM.
- Exclusive mode keeps today's single `snd_pcm_t` endpoint handle and one active stream: `snd_pcm_open` nonblock with retry/backoff (89-192), hw params (`period_us`, `buffer_us`, `headroom_db`, `max_chunk_frames`), per-utterance reconfiguration/resampler, writer goroutine, diagnostics, no EventSource. `OpenStream` in exclusive mode simply activates the single handle for the admitted stream (or the endpoint runtime does not call `OpenStream` until admitted); `Stream` wraps the handle operations with per-stream cancel/resampler. The host may alternatively wrap an internal exclusive adapter over the legacy single-stream `Plugin` to minimize code churn.
- Shared mode: each stream opens its own `snd_pcm_t` (nonblock) on the same `device` string with own hw params (rate/channels from stream format or backend rate + per-stream resampler, period/buffer/headroom as configured), writer goroutine, cancel flag, drain. ALSA's `plug`/dmix/PipeWire PCM mixes streams. Endpoint open in shared mode only validates configuration/availability (e.g. probe-open-close or deferred); any openable failure surfaces at `OpenStream` (per-stream) or via `Probe`.
- Runtime demotion: if `OpenStream` returns `ErrBusy` for a second concurrent stream on a shared-declared endpoint, endpoint runtime switches capability to exclusive for the session (log WARN once including `device` and errno; increment metric), keeps in-flight streams, and routes later admissions through the exclusive queue. In-flight streams continue; once they finish, only one active at a time.
- Shared-mode `Probe`: non-destructive; attempt open with configured params and close (or `snd_device_name_hint` check if implemented); backend stub remains available and reports declared capability from config heuristic so tests exercise both modes.
- Device loss: ALSA has no hotplug EventSource today; `Write`/`Drain` ENODEV/EBADFD/EIO → map to `ErrEndpointLost` so endpoint runtime fails all active streams and reopens.

### 5.4 null (`plugins/output/null`)

- Endpoint: stateless; `OpenEndpoint`/`CloseEndpoint` no-ops; every `OpenStream` returns independent stream with optional synthetic pacing (for tests, a configurable per-stream write delay/byte counter to observe backpressure and concurrency; default discard immediately), format-agnostic; `PausableStream` no-op; `ConcurrencyShared`, unbounded.
- Also expose counters for tests through Diagnostics: active streams, total writes, per-stream bytes (useful to assert overlapping playback without audio hardware).

### 5.5 Generic future network sink (e.g. `netcast`)

Contract obligations from ADR-0016 §2.6; no host changes needed:

- Endpoint owns connection/session/reconnect policy (config in endpoint file), advertises `ConcurrencyShared` if receiver mixes, `Exclusive` otherwise.
- Each stream gets `StreamID` from host; frames encode per-stream open/audio/drain/cancel/pause/resume/close; bounded per-stream send queue; `Write` blocks on queue and honors ctx; `Cancel` tells receiver to drop only that ID's audio; endpoint network error → `ErrEndpointLost`; `OpenStream` creates remote stream state bounded by handshake timeout honoring ctx; no mid-utterance resume; `Priority` is advisory metadata; per-stream codec/resample state independent.
- If the receiver cannot accept more streams, `OpenStream`/Write may return `ErrBusy` or block (backpressure); `MaxStreams` should be declared.
- No PipeWire/JACK/ALSA types leak into the contract; a future out-of-process implementation maps the same calls to gRPC with StreamID. Out-of-process sink loading remains a separate ADR (ADR-0007 keeps v2.x compile-time in-process).

## 6. False wedge bug

### 6.1 Mechanism

- `streamChunks` (`internal/dispatch/triple.go:1343` captures `recvTimer`; `:1535` resets it to `interChunkDeadline`, default 3 s) before processing a received chunk.
- At `:1609` it calls `w.acquireLease(...)` (`:1900`), which blocks on the arbiter's admission/lease wait without pausing `recvTimer`.
- The loop `select` (~1445-1487) includes `recvTimer.C` alongside `recvCh`; if admission waits longer than the remaining deadline, `recvTimer.C` becomes ready and can win, logging `dispatch: stream.Recv timeout — engine wedge suspected` and calling `EngineRestart`/`RestartOnWedgeClient`, returning `streamFailed` (502).
- Observed 2026-12-21 23:16:57.877 in `~/.config/voicego/voicegod.log:37639-37642`: client 1 msg_id 120, healthy engine whose chunk had already been synthesized (first chunk consumed before Acquire; `recvCh` unbuffered); the wedge fired at the exact millisecond a competing lease was released. Details also in `.claude/agent-memory/architect/false-wedge-during-arbiter-lease-wait.md`.

### 6.2 Contract and fix (separate task)

- Contract (ADR-0016 §2.8): the wedge watchdog measures only engine chunk gaps. It must be stopped/suspended during any host-side output wait (admission queue, endpoint open, OpenStream, preemption/slot wait, pause wait) and re-armed when waiting for the next engine chunk.
- Separate fix for go-engineer on current code: before `acquireLease`, stop and drain `recvTimer` (and account for already-received pending chunk if any); re-arm/reset right before the next `Recv` select; alternatively restructure `streamChunks` so the timer is only active around `stream.Recv`. Add regression test with a deterministic exclusive/fake arbiter that holds the lease for > deadline (use a short test `InterChunkDeadline`, e.g. 50 ms held 200 ms) while the engine has produced chunks: assert no `EngineRestart`, no wedge log/error, and the chunk is written once admitted. Keep the fix independent of ADR-0016 so it can land immediately; the endpoint implementation must preserve the invariant (gate timer off during `acquireStream`).
- Why still relevant after ADR-0016: shared mixing endpoints reduce waits, but exclusive endpoints (raw ALSA `hw:`, legacy sinks, saturated bounded endpoints) and slow endpoint opens still block admission; correctness cannot rely on low queue pressure.

## 7. Configuration and routing detail

### 7.1 New key

```toml
# outputs/card2.toml
endpoint = "card2"     # optional endpoint ID; absent => ID = name (legacy)
name = "alsa"          # backend kind, unchanged
device = "plughw:1,0"
concurrency = "auto"   # alsa only, additive
```

- `config.Output` gains `Endpoint string` (toml `endpoint`); `EndpointID()` returns `Endpoint` if non-empty else `Name`; `stripKnownOutputKeys` deletes both `name` and `endpoint` from Extra. Output file comments/examples updated.
- ID regex identical to engine names (`^[A-Za-z0-9][A-Za-z0-9._-]*$`); `"auto"` reserved; unique among endpoints (duplicate error references the endpoint and include index). Legacy duplicate `name` produces an equivalent duplicate-endpoint error.
- Root TOML syntax unchanged (`[[include.output]] path = "..."`), so `configs/` and user configs need no edits.

### 7.2 Validation

- Build `availableSinks` as set of endpoint IDs; validate `[defaults].output_module`, every `[[engines.engine]].output_module` (enabled or not), legacy `[[include.speech]].output_module`; `"auto"` allowed only if ≥1 endpoint exists; the ALSA legacy requirement is satisfied by any endpoint with backend kind `alsa` (not just ID `"alsa"`); each endpoint's backend kind must be in `sinkfactory.Names()`.
- Validate backend-specific added keys (`concurrency` enum, `max_streams >= 0`) early (config validation or plugin OpenEndpoint? Prefer config-level for known backends if cheap; plugin can return config error otherwise).
- `-lint` output lists endpoints with kind and resolved auto order for defaults and each engine.

### 7.3 Routing / auto expansion

- Engine `output_module` value = endpoint ID or `"auto"`; internal `Request.OutputMod` unchanged (SSIP never carries a sink).
- `auto` expansion: iterate `autoSinkOrder` backend kinds; for each kind append loaded endpoints of that kind in `[[include.output]]` declaration order; dedupe. Legacy one-endpoint-per-kind configs get exactly the old list. Boot probe runs `Prober` on each candidate's plugin instance in order; first non-error endpoint becomes sticky for the source (`defaults`, `engine:<name>`, `request`); sticky keyed by endpoint ID. Request-time fallback walks remaining candidates on the same eligible error set as ADR-0010; explicit endpoint IDs never fall back; fallback recalculates only at acquisition (no mid-utterance); metrics `{from,to}` carry endpoint IDs.
- `dispatch.Config.SinkFactory`: keep signature `func(module string)` for compatibility in legacy tests, but dispatcher must map endpoint ID → backend kind to reopen. Add internal `BackendOf(module string) string` or change to `func(endpointID, backendKind string)`; `cmd/voicegod` supplies `newSinkPlugin(backendKind, logger)`. Reopen for endpoint uses the backend kind. `outputs[epID] = apisink.Config{Name: oc.Name /* backend kind */, Extra: oc.Extra}`: **`Config.Name` must remain the backend kind**, because `plugins/output/pipewire/config.go:143-144` (and `:155-156`) validates `cfg.Name == "pipewire"` and `internal/sink.OutputConfig.Name` is the registry key (`arbiter_control.go:1180-1181` fills an empty `cfg.Name` from the module). Use an optional additive `Config.EndpointID` for plugin-level logs/identity; endpoint ID stays the dispatcher map key and metric/log attribute.
- Prewarm: `PrewarmSinkForEngine`/startup prewarm resolves route chains to endpoint IDs and calls endpoint runtime open (no stream); multiple engines may prewarm multiple endpoints; once an endpoint is Ready, further prewarms are no-ops. For legacy plugin wrapped as exclusive, prewarm opens the handle as today without creating a stream; first stream uses the open handle (format-pinning rules preserved for non-StreamConfigurable plugins).

### 7.4 Backward compatibility / migration

- Legacy configs: no `endpoint` key → IDs equal backend names; routing results identical; auto order identical; behavior change only in that PipeWire/JACK/ALSA dmix/null endpoints now allow concurrent streams (intended).
- Legacy plugins/fakes: compile unchanged; wrapped exclusive, preserving single-active-stream tests.
- Existing configs using `output_module = "alsa"` with `device = "default"` become shared; users who require exclusive behavior can set `concurrency = "exclusive"` (or use raw `hw:` which auto-selects exclusive).
- Existing configs using `output_module = "alsa"` with `device = "hw:0"` stay exclusive.
- SSIP wire/`WIRE_DIVERGENCES.md` unchanged.
- `docs/MIGRATION.md`: additive note for multi-endpoint and concurrency behavior.

## 8. ADR disposition summary

| ADR | Disposition |
|---|---|
| 0001 output sink ownership | Superseded by ADR-0016 upon acceptance; invariants carried forward at endpoint/stream/slot granularity (§2.9). Header/changelog updated with proposed-supersession note now. |
| 0002 bounded queue/preemption | Unchanged; cross-reference that endpoint preemption is per endpoint/one victim and STOP/CANCEL scoped to matching triples. |
| 0006 sink device events/diagnostics | Amended: endpoint-scoped events/diagnostics; all active streams fail; queued waiters survive; optional per-stream diagnostics. |
| 0007 engine plugin contract / in-process sinks | Unchanged; endpoint/stream API additive; out-of-process sinks not decided. |
| 0008 pause/resume | Amended: per-stream pause; optional `PausableStream`; exclusive slot hold retained; wire unchanged. |
| 0009 BLOCK deferral | Unchanged (equal priority still does not preempt). |
| 0010 routing | Amended: values are endpoint IDs; auto expands kind then declaration order; all other rules unchanged. |
| 0011 native PipeWire sink | Amended implementation note: endpoint connection/context + per-stream `pw_stream`; config keys/dlopen/Prober unchanged; `max_streams` additive. |
| 0012/0013/0014/0015 | Unaffected (metrics/logging labels keep `module` = endpoint ID; packaging/docs note endpoint key only). |

## 9. Files-to-change map (implementation phase, for delegation)

| Area | Files | Changes | Suggested owner |
|---|---|---|---|
| Sink public API | `pkg/api/sink/sink.go` (or new `endpoint.go`, `stream.go`) | Additive `ConcurrencyMode`, `Caps.Concurrency`, `Caps.MaxStreams`, `Endpoint`, `Stream`, `PausableStream`, `StreamConfig`, `StreamDiagnostics`, `ErrBusy`, `ErrEndpointLost`; doc contract (threading, cancel/close semantics, legacy facade); assertions/compile checks | go-engineer (contract review by architect/reviewer) |
| Config | `internal/config/types.go`, `load.go`, `validate.go` | `Output.Endpoint`, `EndpointID()`, strip `endpoint` from Extra; endpoint ID uniqueness/format validation; `ValidateSinkRef` against endpoint IDs; ALSA legacy check by backend kind; concurrency key checks | go-engineer |
| Daemon wiring | `cmd/voicegod/main.go` (+ lint) | Build one plugin per endpoint keyed by endpoint ID, backend kind map into dispatch; auto probe/prewarm listing; logs with endpoint/backend | go-engineer |
| Dispatch core | `internal/dispatch/dispatch.go`, `arbiter.go`, `arbiter_control.go`, new `endpoint*.go`, `stream*.go` | Replace per-module arbiter with endpoint runtime + stream handles; endpoint state machine, capability/demotion, admission queue for limited endpoints, preemption/slot barrier, cancel/pause/drain/failure isolation, reopen/fencing/backoff, shutdown | go-engineer |
| Dispatch routing/triple | `internal/dispatch/sinkroute.go`, `triple.go`, `pause*.go`, `stop_speak.go` (as applicable) | Endpoint-ID routing/auto expansion, sticky per endpoint, backend-aware reopen; `acquireLease`→`acquireStream`; per-stream cancel/drain/pause; wedge-timer suspension during admission (can be combined with or separate from bug fix) | go-engineer |
| PipeWire sink | `plugins/output/pipewire/apisink.go`, `backend_pipewire.go`, `config.go`, new endpoint/stream files | Split context/core endpoint and per-stream `pw_stream`/ring/resampler; Endpoint streaming API; concurrency config; stub parity; tests | c-cpp-engineer (with go-engineer for Go lifecycle) |
| JACK2 sink | `plugins/output/jack2/apisink.go`, `backend_jack.go`, new endpoint/stream files | Endpoint client + per-stream port pairs/rings/resamplers, RT-safe snapshot/port lifecycle, per-stream pause, EventSource endpoint-scoped | c-cpp-engineer |
| ALSA sink | `plugins/output/alsa/apisink.go`, `backend_alsa.go`, config | `concurrency`/`max_streams`; exclusive adapter vs shared per-stream `snd_pcm_t`; auto heuristic; `ErrBusy` demotion signal; `ErrEndpointLost` mapping on ENODEV; stub parity | c-cpp-engineer |
| null sink | `plugins/output/null/apisink.go` | Shared streams no-op, optional test pacing/counters, PausableStream | go-engineer |
| Factory | `internal/sink/factory/factory.go` | Confirm fresh instance per endpoint; no API break; helper for backend kind validation (already `Names()`) | go-engineer |
| Tests (unit/race) | `internal/dispatch/*_test.go`, `pkg/api/sink/*_test.go`, `plugins/output/*/*_test.go` | Adapt arbiter flow tests to exclusive wrapper; new shared concurrency, isolation, priority-on-limited, device-loss-all-active, pause-isolation, shutdown-fencing, demotion, routing expansion tests; `-race` | test-engineer + go-engineer |
| Tests (live/audio) | `scripts/`, `/live-test` harness | PipeWire multi-stream loopback overlap, JACK multi-port overlap, ALSA dmix vs hw serialization, endpoint loss scenarios in isolated test daemon (never production paths) | test-engineer + linux-platform-engineer |
| Perf | `docs/reports/`, benchmarks | First-chunk p50/p99 with 1/4/8 streams; synth-start p99; 10-min underrun soak; memory per stream; JACK/PipeWire variants | perf-engineer |
| Docs | `docs/SPEC_V2.md` D6/sink sections, `docs/ARCHITECTURE_V2.md` sink lifecycle, `README.md`, `docs/CONFIG.md`, `configs/outputs/*.toml`, `docs/DEPLOYMENT.md`, `docs/MIGRATION.md`, `docs/decisions.md` | Document endpoint model, `endpoint` key, concurrency/max_streams, auto expansion, multi-stream behavior; update statements "one arbiter per module serializes" | tech-writer (with architect review) |
| Wedge bug fix | `internal/dispatch/triple.go` + test | Separate small fix: suspend/stop `recvTimer` around `acquireLease`/`acquireStream` wait and re-arm before next Recv; regression test > deadline wait; no engine restart | go-engineer (separate change/PR) |

## 10. Implementation sequence (suggested, after ADR acceptance)

1. **Wedge bug fix (independent, can start immediately):** timer suspension + regression test; no contract dependencies. Verify with `-race`.
2. **Contract + config foundations:** additive `pkg/api/sink` endpoint/stream API + compile-time assertions; config `endpoint` key, endpoint-ID validation, backend kind map; legacy `Plugin` exclusive wrapper; null + stub backends implement Endpoint so dispatch tests can exercise shared/exclusive without native libs.
3. **Endpoint runtime:** replace per-module arbiter with endpoint runtime + stream handles, port existing ADR-0001/0002/0006/0008/0010 behavior as exclusive path; port tests; add shared-endpoint concurrency/isolation tests; `-race`, `make gate`.
4. **Backends in parallel (separate files):** PipeWire endpoint/stream split (c-cpp-engineer), JACK2 (c-cpp-engineer), ALSA (c-cpp-engineer); null/test pacing; stub parity. `/live-test` per backend in isolated test daemon.
5. **Routing/prewarm wiring:** endpoint-ID auto expansion, sticky per endpoint, backend-aware factory; update `cmd/voicegod`, lint, docs.
6. **Validation:** perf first-chunk/underrun/memory, live loopback overlap, reviewer adversarial pass, docs update, decision status flipped to accepted (ADR-0001 fully superseded).

## 11. Metrics and validation plan (detail behind ADR-0016 §5)

- Functional concurrency: N=8 fake engines/triples on a shared null/fake endpoint → active gauge N, all `700`/`701`; real backends: overlapping audio verified via loopback capture (PipeWire, JACK, ALSA dmix) in isolated test env; exclusive raw `hw:` or fake exclusive → one active stream + lane/aging/FIFO/preemption.
- Latency: first-chunk p50/p99 with K=1,4,8 on prewarmed shared endpoint (target ≤50 ms p99); split endpoint cold-open vs OpenStream cost; synth-start p99 ≤30 ms short utterances unchanged; zero underruns over 10-minute soak at K=4 and K=8 vs single-stream baseline; per-stream memory footprint reported.
- Priority/cancel/pause: STOP/CANCEL one stream while peer continues glitch-free; preemption only strictly higher, only on exclusive/bounded endpoint, residual Cancel metric observed, peer stream untouched; equal priority never preempts; cross-endpoint never preempts; pause holds slot only for its stream; wire mappings unchanged.
- Failures: endpoint loss fails all active once and queued waiters reopen successfully; stream-local error isolates; stuck stream on shared endpoint isolates (`ErrSinkStuck`); failed Cancel leak counted without peer harm; shutdown with K active streams completes within grace; `-race` across dispatch/plugins; close fencing (no Close under live op); open timeout/backoff/late-open cap per endpoint.
- Wedge regression: lease wait > inter-chunk deadline produces no wedge log/restart/502 and writes chunk after admission.
- Compatibility: legacy configs load/behave identically; legacy `Plugin` wrapper keeps serialization; `make gate` + `make race` pass; two endpoints of one backend + per-engine overrides resolve correctly; `-lint` shows endpoint IDs/auto expansion; duplicate/invalid endpoint configs rejected.

## 12. Risks, open questions, and things intentionally deferred

- **JACK RT port registration churn:** registering/unregistering port pairs per utterance is the trickiest native part; alternatives (pre-registered pool of port pairs, one summed port pair per endpoint fed by a backend-side mixer) may be simpler and should be measured/tested with `/live-test` and a `-race`/RT stress test. Not an architecture-level bake-off; perf-engineer + c-cpp-engineer to validate.
- **PipeWire stream creation latency:** first-chunk target with a fresh `pw_stream` per utterance; if OpenStream adds measurable latency, consider prewarming one idle stream or keeping per-stream node allocation off the critical path. Measure before optimizing; prewarm opens the endpoint only per this ADR.
- **ALSA shared heuristic:** device strings other than well-known ones default to shared; runtime `ErrBusy` demotion is the safety net but EBUSY may surface at first Write rather than OpenStream on some plugins (e.g. plug/dmix failures). Error mapping must recognize EBUSY during initial write before any audio was accepted and re-admit via exclusive queue where feasible without duplicating audio; otherwise surface stream error (documented). Needs ALSA loopback/live testing.
- **JACK/PipeWire sample-rate changes:** all streams on an endpoint run at endpoint rate with per-stream resampling; a server/graph rate change is a `DeviceReset` failing active streams (no mid-utterance rate switch).
- **Backpressure semantics:** shared backends implement per-stream blocking `Write` honoring ctx; MUST ensure one slow/blocked stream never holds a lock needed by peers. This needs explicit lock review in each plugin and a deliberate slow-consumer test on a fake network sink.
- **MaxStreams defaults:** 0 (unbounded) for shared backends; operators can cap. Memory per stream dominated by ring size (`ring_periods * max_chunk_frames`) and resampler tables; with 8+ streams on small appliances, `ring_periods`/`max_chunk_frames` tuning matters. Document guidance; record measured memory in validation.
- **Config identity detail (verified):** `plugins/output/pipewire/config.go:143-144` and `:155-156` reject `cfg.Name != "pipewire"`, and `internal/sink.OutputConfig.Name` is the registry key (ALSA/JACK2 pass `cfg.Name` through to `intsink.OutputConfig`); `internal/dispatch/arbiter_control.go:1180-1181` fills an empty `cfg.Name` from the module name. Therefore endpoint ID must NOT be stuffed into `Config.Name`: keep `Config.Name = backend kind` and add optional `Config.EndpointID` for plugin logs/identity (already reflected in ADR-0016 §2.2/§2.7). Implementation audit item for go-engineer: check ALSA/JACK2 config parsing for any implicit assumption that `Name` is the only identity.
- **Sticky/auto with multiple endpoints of one kind:** expansion order is declaration order; operators wanting deterministic per-engine choice should use explicit `output_module` endpoint IDs. A per-engine endpoint priority list is deferred.
- **Out-of-process sink plugins:** not part of this ADR; the contract is interface-compatible with an RPC mapping (StreamID + per-stream calls), but lifecycle/latency/security of out-of-process sinks need their own ADR.
- **Existing tests expecting serialization on shared modules:** dispatcher tests using null/pipewire fakes must be reclassified. Plan: legacy single-stream fake (exclusive) retains all ADR-0001 flow tests verbatim; new shared fake covers concurrency. `internal/dispatch/arbiter_flow_test.go` can largely move to the exclusive wrapper path.
- **Producer question for orchestrator:** whether to land the wedge bug fix immediately as a standalone go-engineer task while ADR-0016 awaits owner approval — recommended yes (it is a current-code defect; contract impact documented here).

## 13. Sources

- `docs/adr/0001-output-sink-ownership.md`, `0002-bounded-priority-queue.md`, `0006-sink-device-events.md`, `0007-engine-plugin-contract-v1-external-extensibility.md`, `0008-pause-resume-semantics.md`, `0009-block-grouping-deferred.md`, `0010-output-sink-routing.md`, `0011-native-pipewire-sink-dlopen.md`
- `docs/ARCHITECTURE_V2.md` "Sink lifecycle" (`:394-460`), `docs/SPEC_V2.md` D1/D6 (`:1020-1050`, `:1150-1175`), `docs/CONFIG.md` sink selection/output sections, `README.md:64,86,212,245`
- Code: `internal/dispatch/{dispatch,arbiter,arbiter_control,sinkroute,triple}.go`, `internal/config/{types,load,validate}.go`, `cmd/voicegod/main.go`, `pkg/api/sink/{sink,events,pause,prober}.go`, `internal/sink/factory/factory.go`, `internal/types/types.go`, `plugins/output/{pipewire,alsa,jack2,null}/apisink.go` and native backends
- Memory: `.claude/agent-memory/architect/false-wedge-during-arbiter-lease-wait.md`
- ADR-0016: `docs/adr/0016-multi-stream-output.md`; decisions row in `docs/decisions.md`
