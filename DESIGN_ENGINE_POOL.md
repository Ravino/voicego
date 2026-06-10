# DESIGN_ENGINE_POOL — Engine Concurrency Model (v2.1.0)

Status: DESIGN ONLY — no code change. Approval required before
implementation.

Authoritative spec slice: SPEC_V2 §1.3 (`Capabilities.reentrant_synthesis`,
`SharingMode`), §1.7 (param mapping is plugin-internal), §2.1 (per-chunk format
auth), §3.1 (READY/EnsureReady), §4.4 (additive MINOR proto bumps), §6.3 (SHARED
model). All references to existing code use absolute paths against the
2026-06-02 tip.

---

## 0. Problem restatement

In v2.0.3, `voicegod`'s dispatcher (see
`/home/evgeniynekrasov/code/a11y-stack/voicego/internal/dispatch/triple.go`)
spawns one `tripleWorker` goroutine per `(ClientID, Engine, Voice)` triple.
N triples that all target the same engine share ONE gRPC connection to the
single `voicego-engine-<name>` subprocess. The triple worker calls
`router.EnsureReady → client.Synthesize` (`triple.go:290, 321`). The plugin
side then SERIALISES inside the engine — every shipping plugin in
`/home/evgeniynekrasov/code/a11y-stack/voicego/cmd/voicego-engine-*` declares
`ReentrantSynthesis: false, SharingMode: SHARING_SHARED`:

| Plugin                                                                | Reentrant | Notes (verbatim source comment)                          |
|-----------------------------------------------------------------------|-----------|----------------------------------------------------------|
| `cmd/voicego-engine-espeak/engine.go:175`                             | false     | "process-global classic libespeak"                       |
| `cmd/voicego-engine-espeak-ng/engine.go:175`                          | false     | "process-global libespeak-ng"                            |
| `cmd/voicego-engine-rhvoice/engine.go:178`                            | false     | "per-engine shared RHVoice state"                        |
| `cmd/voicego-engine-piper/engine.go:197`                              | false     | "sherpa OfflineTts not documented concurrent-safe"       |
| `cmd/voicego-engine-stub/engine.go:47`                                | configurable | test stub                                                 |

Each plugin uses the SAME pattern: one serializer goroutine + `cmdCh` (see
`voicego-engine-piper/engine.go:80-90, 178-182`). At the dispatcher level the
triple worker is its own goroutine, so cross-client/cross-voice concurrency
already exists for SSIP semantics — but at the plugin gRPC handler the
serializer is the choke point. N concurrent `Synthesize` streams all
funnel through one CGO call site.

This will not scale to roadmap v2.1.0 targets:

- voicego-orca: a screen-reader session realistically opens 5+ concurrent
  triples (TEXT lane focus chatter + NOTIFICATION + MESSAGE + dialog flicker)
  against a single engine. Today they queue head-of-line behind whichever
  utterance is currently in CGO.
- Piper / sherpa-onnx: CPU-heavy; one inference at a time on a 10-core
  workstation under-utilises the box. Owner runs Debian 13 with jackd on
  hw:1; spare cores are available.
- Some engine libraries are NOT thread-safe and MUST stay serialised — but
  the dispatcher should ALSO be able to start multiple plugin PROCESSES
  ("process pool") so that 5+ concurrent SPEAKs still get N-way parallelism
  with failure isolation.

This document picks the right pool shape per engine, defines the framework,
and locks the goroutine + cancellation contracts.

---

## 1. Choices matrix

Three variants. The host (`voicegod`) and the plugin BOTH change to support
V1/V2; V3 is mostly a host-side change (plugin runs unmodified, just N
copies).

### V1 — in-plugin goroutine pool over ONE engine instance

**Shape.** One TTS model loaded once into one engine instance. N goroutine
workers consume from a single per-plugin work queue and call the engine
library's synth function. If the underlying lib is reentrant, no extra
sync. If NOT reentrant (today's reality for all four real engines), a
single mutex on the engine instance serialises CGO calls — the goroutines
still help by overlapping non-CGO work (text normalisation, IndexMark
fan-out, gRPC send back-pressure) but inference itself stays sequential.

For libs that document `LockOSThread` requirements (espeak's event thread)
or per-thread state (RHVoice), the goroutine pool MAY pin each worker via
`runtime.LockOSThread` so the C library sees stable thread identities.

**Why it helps even with `ReentrantSynthesis: false`.** Each worker can be
inside its own `Synthesize` stream's pre-CGO and post-CGO phases (token
prep, mark emission, HTTP/2 send) while only the actual `C.…Generate(...)`
critical section is serialised. On engines whose CGO time is < 100 % of
wall time (piper has Go-side resampling, rhvoice has Go-side SSML stripping)
this still wins. For libs where CGO is ~100 % of wall time (espeak), V1
degrades to effective N=1 and is no improvement — only V2 or V3 helps.

### V2 — in-plugin instance pool (N engine instances, 1 worker each)

**Shape.** Plugin loads the model N times into N engine instances at init.
Each instance gets its own worker goroutine. Inbound `Synthesize` calls
land on a slot-selector that picks a free instance (round-robin or
least-loaded). No mutex needed — each instance is touched by exactly
one goroutine.

Model file on disk is shared via the OS page cache (the .onnx blob for
Piper, .so plus `pkg/data` for RHVoice). What is NOT shared is the
in-memory inference state: every instance allocates its own ONNX Runtime
session arenas + tensors, its own RHVoice `RHVoice_tts_engine` state, its
own espeak-ng `voice_t`. Memory cost is `baseline + N × instance_state`.

For Piper specifically, a single onnxruntime `Session` already starts a
thread pool internally (config `NumThreads` in
`voicego-engine-piper/engine.go:175`); duplicating N sessions of size
`NumThreads=2` each can over-subscribe CPU. V2 thus needs to RE-tune
`NumThreads = max(1, runtime.GOMAXPROCS(0) / N)` on instantiation.

### V3 — process pool (N subprocess copies of the plugin)

**Shape.** `voicegod` launches N independent `voicego-engine-<name>`
subprocesses, holds N hashicorp/go-plugin gRPC connections, and the
dispatcher round-robins across them. Each subprocess loads the model
independently into its own address space. Failure isolation is per-process
(a libespeak crash takes out 1/N of capacity, not all of it). The host's
plugin supervisor (`internal/plugin/supervisor.go`) already restarts a
dead process; with N processes the budget is per-process so an unstable
engine doesn't tear down healthy siblings.

The ONLY change required INSIDE the plugin binary is none — V3 is purely
a host-side multiplexer. This makes it the right migration target for
engines whose underlying lib is process-unsafe (forks GC-incompatible
state; opens singleton ALSA/DBus handles internal to the lib; uses
global signal handlers). Cost: N× memory (the inference-time arenas
don't share; the read-only model PAGES do share via Linux page cache so
the on-disk model file isn't duplicated in RAM — but the inference
session state IS).

### Attribute matrix

| Attribute              | V1 (goroutine pool)              | V2 (instance pool)              | V3 (process pool)               |
|------------------------|----------------------------------|---------------------------------|---------------------------------|
| Max concurrency        | N × (1 if non-reentrant else N)  | N                               | N                               |
| Memory cost            | ≈ baseline                       | baseline + N × instance_state   | ≈ N × baseline (page cache helps for model file; arenas duplicate) |
| Per-SPEAK latency add  | +0 (in-proc dispatch)            | +0 (in-proc dispatch)           | +1 gRPC RTT (loopback Unix, ~50–150 µs) |
| First-chunk latency    | unchanged                        | unchanged                       | +loopback RTT                   |
| Failure isolation      | none — one panic kills all       | none — one panic kills all      | per-slot                        |
| Build complexity       | low                              | medium (per-instance config)    | very low (plugin unchanged)     |
| Runtime complexity     | medium (in-proc mutex/lockOS)    | medium (slot selector)          | medium (host-side connection mux + per-slot supervisor) |
| Applies to             | reentrant libs; or libs with non-trivial non-CGO time | non-reentrant libs whose model file is large | non-thread-safe libs; failure-prone libs |

---

## 2. Recommendation per engine

Citations:
- onnxruntime: CPU `InferenceSession::Run` is thread-safe across providers
  on CPU; DirectML/CUDA explicitly NOT — see microsoft/onnxruntime
  discussion #10107 and issues #114, #22147. We run CPU on Linux, so the
  underlying onnxruntime IS thread-safe for concurrent `Run` against a
  single Session. Sources at end.
- sherpa-onnx upstream: the `Recognizer` (ASR) is documented thread-safe
  while `OnlineStream` is not. `OfflineTts` has NO equivalent thread-safety
  statement and the upstream Python examples are single-threaded. Our piper
  plugin's own comment (`engine.go:197`) is the conservative reading:
  "not documented concurrent-safe". Bug #1081 (a Generate-second-time
  crash) suggests internal mutable state inside the C++ impl.
- espeak / espeak-ng: libespeak holds process-global state (e.g.
  `translator`, `option_*`, `current_voice`). Threading fixes have shipped
  but the C ABI is NOT reentrant — owner-known and confirmed by upstream
  issue #495.
- RHVoice (librhvoice5): documented seg-faults at `threads > 1` per
  rhvoice-wrapper; the canonical Python wrapper switches to multiprocessing
  when threads > 1. The C++ engine state is not safe across threads.

| Engine     | Recommended variant | Pool size (default)         | Rationale                                                                                                                                                                                  |
|------------|---------------------|-----------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| stub       | V1                  | 1                           | Trivial, used in tests. Engine is reentrant-configurable; V1 with size=1 reproduces today's behaviour exactly.                                                                             |
| espeak     | V3                  | 2 (configurable)            | Classic libespeak is process-global with no realistic path to in-process parallelism. V3 buys real parallelism + crash isolation. Memory cost minimal (libespeak data ≈ 4 MB resident).     |
| espeak-ng  | V3                  | 2 (configurable)            | Same reasoning as espeak. libespeak-ng's `espeak_Synth` is gated by a global FIFO; multi-instance is upstream issue #659, not fixed. V3 sidesteps it entirely.                              |
| rhvoice    | V3                  | 2 (configurable)            | Documented threads>1 → segfault. Multiprocessing is the canonical workaround. V3 mirrors what rhvoice-wrapper does, in our process model.                                                  |
| piper      | V2                  | 2 (configurable)            | onnxruntime CPU Run() IS thread-safe at the C++ level, but sherpa-onnx OfflineTts wraps state above that and is NOT documented safe. V2 (N instances) sidesteps the wrapper's unsafety while sharing the on-disk model via Linux page cache. NumThreads auto-divides across instances. |

Defaults are chosen to be SAFE on the owner's 10-core jackd box without
over-subscription. Operators override per-engine via the TOML block
defined in §4.

**Why piper isn't V3 even though it's also non-reentrant.** Piper's
.onnx model file is large (50–200 MB for a high-quality voice). V3
duplicates the inference arenas N times — fine; but more importantly,
V3 also costs N × ONNX-Runtime intra-op thread pools, each of size
`numThreads`. On a 10-core box with N=4 and numThreads=2, V3 would
spawn 8 onnxruntime worker threads scheduled against 10 cores PLUS Go
GC threads; V2 in a single process plays nicer with Go's scheduler and
lets the host re-tune `NumThreads = max(1, GOMAXPROCS/N) = 2` once at
init. If sherpa-onnx ever fixes its OfflineTts thread-safety story, the
right migration is V1 (mutex-free), not V3.

**Why rhvoice/espeak ARE V3 even though V2 would also work.** Both
libraries have well-known crash modes (espeak SIGSEGV on malformed SSML
nesting, RHVoice on certain Russian punctuation combinations). The
failure-isolation gain of V3 is concrete and operator-visible: a crashed
slot is restarted by the existing supervisor without killing siblings.
V2 would lose all N instances on one panic propagating through CGO.

---

## 3. Plugin capability advertisement

Extend `Capabilities` in
`/home/evgeniynekrasov/code/a11y-stack/voicego/pkg/api/engine/v1/engine.proto`
with ADDITIVE fields (SPEC_V2 §4.4 — ProtocolMinor bumps from 1 → 2):

```proto
message Capabilities {
  bool supports_cancel = 1;
  bool supports_index_marks = 2;
  bool supports_ssml = 3;
  bool supports_progress = 4;
  bool reentrant_synthesis = 5;
  SharingMode sharing_mode = 6;

  // v2.1.0 additive (ProtocolMinor=2):
  // max_concurrency is the plugin-advertised maximum number of in-flight
  // Synthesize streams it can serve. 0 = unset (host falls back to legacy
  // serialised behaviour). A reentrant plugin advertises the actual
  // concurrency its in-process pool was built for; a non-reentrant plugin
  // SHOULD advertise 1 (and rely on safe_process_parallelism + the host
  // process pool for parallelism).
  int32 max_concurrency = 7;

  // safe_process_parallelism is true if running >1 copies of this plugin
  // binary against the same model files on the same host is safe (no
  // singleton hardware handles, no on-disk lockfiles the lib creates,
  // no shared writable cache directory). Required for the host to choose
  // PoolMode = process.
  bool safe_process_parallelism = 8;

  // recommended_pool_mode is the plugin's preference. Authoritative source
  // for `auto` resolution at the host. Allowed: "in_plugin", "process",
  // "single" ("single" = legacy serialised, equivalent to size=1 in_plugin).
  string recommended_pool_mode = 9;
}
```

Host reads these at `EngineService.GetInfo` time
(`internal/plugin/supervisor.go` warmup path) and caches alongside the
existing `Info` snapshot. A plugin built against an older SDK that doesn't
set these fields → host treats them as `{max_concurrency: 0,
safe_process_parallelism: false, recommended_pool_mode: ""}` and stays in
legacy serialised behaviour. Strict backwards compatibility per SPEC_V2
§4.4.

---

## 4. Per-engine TOML config

Extend the existing `[[engines.engine]]` schema. Today the relevant
fragment is the `name / load / config` triple in
`/home/evgeniynekrasov/code/a11y-stack/voicego/configs/voicegod.toml`
(see also `internal/dispatch/dispatch.go` for the
`router/sinks/cfg` consumer). Add an OPTIONAL `pool` sub-block:

```toml
[[engines.engine]]
name = "piper"
load = "eager"
config = "/etc/voicego/engines/piper.toml"

[engines.engine.pool]
size = 0                  # 0 = use plugin's recommended (Capabilities.max_concurrency
                          # for in_plugin; built-in default 2 for process). Explicit
                          # value overrides.
mode = "auto"             # "in_plugin" | "process" | "auto" | "single"
                          # "auto" = use Capabilities.recommended_pool_mode; falls back
                          # to "single" if plugin advertises nothing (legacy).
                          # "single" = explicit opt-in to legacy serialised behaviour.
warm_up = true            # for process pool: bring all N slots to READY at engine load;
                          # if false, slots are spawned lazily on first SPEAK per slot.
                          # Ignored for in_plugin (always warm).
restart_budget = 3        # for process pool: per-slot restart budget within
                          # rolling 60 s window. Reuses supervisor.go logic per slot.
```

Validation rules (enforced at TOML parse, before any plugin spawn):

1. `mode = "process"` requires `Capabilities.safe_process_parallelism = true`
   OR an explicit `[engines.engine.pool] force = true` override (operator
   escape hatch with a WARN at boot).
2. `mode = "in_plugin"` with `size > Capabilities.max_concurrency` is a
   hard error: the plugin told us how many slots it can serve and the
   operator asked for more.
3. `size = 1` is legal in every mode; it always reduces to today's
   behaviour.
4. Absence of the `[pool]` block is identical to today: legacy serialised
   (1 process, no in-plugin pool).

---

## 5. Dispatcher orchestration

### 5.1 Where the change lives

The Router interface (`internal/dispatch/router.go:36-42`) currently
returns ONE `SynthClient` per engine. Extend it so the dispatcher can ask
for a SLOT, not just a client:

```go
// (additive — does not break existing Router consumers)
type Router interface {
    EnsureReady(ctx context.Context, engine string) (SynthClient, error)
    Catalog(engine string) (cat RouterCatalog, ok bool)

    // v2.1.0:
    // AcquireSlot returns one of the engine's N pool slots, pre-bound to
    // the named (clientID, msgID) for the lifetime of the synth. The
    // returned Slot exposes SynthClient + a Release() that the worker
    // MUST call exactly once after the stream is drained or cancelled.
    AcquireSlot(ctx context.Context, engine string, sel SlotSelector) (Slot, error)
}

type Slot interface {
    SynthClient            // the per-slot Synthesize entrypoint
    SlotID() uint32        // stable id within the engine pool (for logs/metrics)
    Release()              // MUST be called exactly once
}

type SlotSelector struct {
    ClientID  types.ClientID  // for sticky strategies
    MessageID types.MessageID
    Sticky    bool            // hint: route same ClientID to same slot if possible
}
```

Existing `EnsureReady` stays — for V2.0.x clients of the Router and for
catalog/X-LIST control-plane usage (no pool slot needed). New code on the
synth hot path calls `AcquireSlot`.

### 5.2 Slot selection strategy

The host implementation behind `AcquireSlot`:

- **In-plugin pool (V1/V2)**: ALL slots share one gRPC connection. The
  host returns a `Slot` whose `SynthClient.Synthesize` carries a slot-id
  header so the plugin's slot-router knows which worker/instance to use.
  Selection strategy: **least-busy** (slot with fewest in-flight streams),
  tie-broken by round-robin. With Sticky=true (recommended for screen-
  reader workloads to keep one voice on one warm slot), prefer the slot
  most recently used by this ClientID; fall back to least-busy if that
  slot is at capacity.
- **Process pool (V3)**: each slot is its own gRPC ClientConn (separate
  hashicorp/go-plugin instance). Same selection logic. The connection mux
  lives inside the supervisor; the dispatcher just calls
  `slot.Synthesize(ctx, req)`.
- **Single (legacy)**: 1 slot, `Release()` is a no-op. Bit-for-bit
  identical to today's path.

`Release()` is idempotent only via a `sync.Once`-guarded internal flag and
panics if called twice in debug builds (use `go test -tags=poolauditsafe`).

### 5.3 Slot-id transport

For V1/V2 the slot-id rides on a gRPC client metadata header
`x-voicego-slot-id: <uint32>` so we don't have to bump the proto for this
internal detail. The plugin reads it in a `UnaryServerInterceptor` /
`StreamServerInterceptor` and routes to its in-process pool. Header is
absent for legacy single-slot plugins — treated as slot 0.

For V3 the slot-id is the host-side index into the connection array; the
plugin never sees it (it doesn't know it's being multiplexed).

### 5.4 Backpressure

Each slot has its own queue depth observable as
`voicego_engine_slot_inflight{engine,slot}`. The dispatcher's
`AcquireSlot` blocks (ctx-bounded) when all N slots are at advertised
capacity. Backpressure travels up to the SSIP layer naturally — same
mechanism as today's serialiser, just N-way.

---

## 6. ClientID → worker tracking (Phase 6+ async/TCP seed)

Today: `tripleWorker.activeMsgID + activeCancel`
(`triple.go:53-58`) holds the SINGLE in-flight MessageID, protected by
`activeMu` (`triple.go:56`). One worker = one active MessageID at a time.

With pool slots, ONE triple worker can still only have one active SPEAK
(SSIP semantics: per (client,engine,voice) is strictly sequential within
its priority lanes — see `triple.go:128-209`). The CHANGE is at the
engine level: ALL triple workers targeting the same engine now have up
to N concurrent active streams. The dispatcher needs a per-engine
active-stream registry:

```go
// internal/dispatch/active.go (new, design only)

type ActiveSlot struct {
    Engine     string
    Slot       uint32          // pool slot id
    ClientID   types.ClientID
    MessageID  types.MessageID
    Started    time.Time
    Cancel     context.CancelFunc
    // For Phase 6+ async TCP-response: a callback for delivering
    // an out-of-order completion event to the client session.
    NotifyAsync func(event AsyncEvent)
}

type ActiveRegistry struct {
    mu  sync.RWMutex
    by  map[types.MessageID]*ActiveSlot  // primary index
    // Secondary indices built lazily; only the primary is mandatory.
    byClient map[types.ClientID][]types.MessageID
}
```

Inserts at `process()` entry (`triple.go:260-273`), deletes in the
deferred cleanup. The registry is the seed Phase 6 needs to find any
in-flight synth by ClientID for async cancel / async progress, WITHOUT
walking every triple worker.

Lock discipline: `mu` is RWMutex; hot-path reads (Cancel-by-MessageID)
use RLock. Inserts/deletes use Lock. Size is bounded by `engine_count ×
pool_size_per_engine`, which is small (single-digit hundreds at most),
so the map is cheap; no LRU needed.

---

## 7. Goroutine topology (recommended variants)

Per-project standard each spawn shows {owner, stop, observation}.

### 7.1 V1/V2 (in-plugin pool) — single plugin process

```
voicegod (host)
├── session goroutines × per SSIP client (UNCHANGED from v2.0.x)
├── writer goroutine × per session         (UNCHANGED)
├── dispatcher goroutines                  (UNCHANGED at this level)
│   └── tripleWorker.run × per (client,engine,voice)  (UNCHANGED)
│       owner: Dispatcher;  stop: quit chan OR idle TTL;
│       obs: triple.go:144-209 select loop.
│       └── recvPump goroutine             (UNCHANGED, per-SPEAK)
│           owner: streamChunks;  stop: stream EOF/err OR ctx.Done;
│           obs: triple.go:403-420.
│
└── plugin supervisor                      (UNCHANGED at the top)
    └── ONE plugin subprocess: voicego-engine-<name>
        │
        plugin process (NEW topology):
        │
        ├── gRPC server goroutines (managed by google.golang.org/grpc)
        │   one per active Synthesize stream — UP TO N concurrent (where
        │   N = Capabilities.max_concurrency).
        │
        ├── slot-router goroutine                                   (NEW)
        │   owner: plugin main;  stop: quitCh close at Shutdown;
        │   obs: select on slotCmdCh.
        │   responsibility: read x-voicego-slot-id from incoming stream
        │   metadata, dispatch to one of N slot workers.
        │
        ├── slot workers × N                                        (NEW)
        │   owner: plugin main;  stop: per-slot quitCh AT Shutdown;
        │   obs: per-slot for-select on cmdCh + ctx.Done.
        │   - V1: all N workers share ONE engine instance (synth call
        │     guarded by per-instance mutex if non-reentrant; lock-free
        │     if reentrant).
        │   - V2: each worker owns its OWN engine instance (no shared
        │     mutable state across workers; lock-free).
        │   Each worker calls runtime.LockOSThread if the underlying
        │   lib documents thread-affinity needs (espeak event thread,
        │   sherpa-onnx CGo callbacks).
        │
        └── catalog/control plane (UNCHANGED from v2.0.x — read-only
            after init; GetInfo/ListLanguages/ListVoices serve from
            cache without involving slot workers).
```

### 7.2 V3 (process pool)

```
voicegod (host)
├── (same session / writer / tripleWorker / recvPump layers as above)
│
└── plugin supervisor (CHANGED)
    └── per-engine slot manager                                     (NEW)
        owner: Supervisor;  stop: Shutdown ctx.Done;
        obs: slot health-channel select.
        owns N independent subprocess lifecycles + their gRPC ClientConns.
        Each subprocess is UNMODIFIED from v2.0.x — runs its existing
        serializer + 1 stream at a time.
        │
        └── per-slot health monitor goroutine × N                   (NEW)
            owner: slot manager;  stop: slot Shutdown or budget exhausted;
            obs: select on subprocess Wait() + ctx.Done.
            on crash: respawn within per-slot restart budget; on budget
            exhaustion mark slot DEAD (existing IsEngineDead semantics
            apply PER SLOT — host returns 503 only when ALL slots dead).
```

No new goroutines INSIDE the plugin subprocess for V3. The plugin code
ships unchanged.

---

## 8. Cancellation story

### 8.1 V1 (single instance + mutex)

- SSIP CANCEL with MessageID → `Dispatcher.CancelMessage` →
  `tripleWorker.cancelMessage` (`triple.go:114-126`) → ctx cancel on the
  Synthesize stream → gRPC tears the stream → plugin's stream goroutine
  observes ctx.Done → if it was waiting on the per-instance mutex, the
  mutex is released by whichever worker currently holds it on its own
  Done; if it had already taken the mutex and started CGO, the cooperative
  Cancel(utterance_id) RPC is what stops it (existing
  `engine.proto:41 rpc Cancel`).
- After cancel returns, the slot worker `Release()`s the mutex and loops.
- Slot does NOT need to be "drained" because in V1 the slot is just a
  goroutine, not a resource.

### 8.2 V2 (N instances)

- Same ctx cancel path. The slot worker observes ctx.Done, calls the
  engine library's per-instance cancel (e.g. RHVoice equivalent of
  espeak's `espeak_Cancel`), and returns the instance to the IDLE pool.
- The instance is NEVER destroyed on cancel — only on Shutdown — so
  there is no warm-up cost on the next acquire.

### 8.3 V3 (process pool)

- ctx cancel on the gRPC stream is the existing mechanism (works today).
  Plugin subprocess observes ctx.Done in its serializer, calls its
  engine-library cancel, returns to IDLE. No host-side change.
- Slot is released by the dispatcher's `defer slot.Release()`.

### 8.4 Shutdown ordering

Top-down close, exactly as today plus per-pool additions:

1. Dispatcher cancels rootCtx → all in-flight Synthesize streams ctx.Done.
2. tripleWorkers drain lanes + emit OnCancel for queued (UNCHANGED).
3. Per-engine pool: for each slot, host calls `Shutdown` RPC, waits for
   serializer to drain, then closes the gRPC ClientConn.
4. V3 only: after RPC Shutdown returns, host waits for subprocess Wait()
   with a per-slot deadline (`shutdownWait = 5 * time.Second`, same as
   `piper/engine.go:27`), then SIGTERM, then SIGKILL — reusing supervisor
   logic per slot.
5. Slot manager close — manager goroutine exits, then the engine entry
   is removed from the supervisor map.

The CRITICAL ordering invariant: rootCtx cancel BEFORE slot
`Shutdown` RPCs, so in-flight CGo gets the cooperative cancel signal
before the abrupt RPC teardown. Same invariant today; we just have N
slots to do it across.

---

## 9. Allocation strategy on hot paths

- **Slot acquire**: a `Slot` interface is implemented by a per-engine
  pre-allocated array of `slotImpl` structs (one per advertised pool
  size). `AcquireSlot` returns a pointer into the array; no allocation
  per SPEAK on the slot-management side. `Release()` flips an atomic
  busy bit back to 0.
- **Active-registry entry**: `*ActiveSlot` per in-flight stream. Pre-
  allocated `sync.Pool` of `ActiveSlot` structs (bounded use, small struct).
  The map insert itself does allocate one bucket entry — Go map overhead
  is unavoidable here, but bounded by N × engine_count.
- **Slot-id gRPC metadata**: the `x-voicego-slot-id` header value is a
  short string (`"0"`..`"15"` for any sane pool size). Pre-build a
  `[]string{"0", "1", ..., "15"}` table at package init so the worker
  picks the string without `strconv.Itoa` allocating per SPEAK.
- **Per-slot mutex / atomic busy counter**: zero allocations on the
  steady-state path. Slot-busy is a `uint32 atomic.CompareAndSwap`, not a
  mutex; the lock is only used inside the plugin when serialising CGO.
- **Plugin slot router**: a single `chan slotCmd` per slot, buffer size
  1 (justification below). `slotCmd` is value-type (no boxing) carrying
  ctx + stream pointer; the slot worker reads it directly.

This matches voicego's project standard (zero-alloc on the established
benches in `internal/dispatch/bench_test.go`,
`internal/plugin/bench_test.go`). The new bench (§10.3) must hold the
line.

---

## 10. Channel directions and buffer sizes

| Channel                                       | Direction              | Buffer | Justification                                                                                                                  |
|-----------------------------------------------|------------------------|--------|--------------------------------------------------------------------------------------------------------------------------------|
| `ActiveRegistry`                              | n/a (map under mu)     | n/a    | Map, not chan. RWMutex; size bounded by N × engine_count.                                                                       |
| host: per-slot `slotAcquireCh` (V3)           | host → slot manager    | 0      | Unbuffered. Caller blocks until manager assigns. Backpressure surfaces as ctx-bounded Wait at the dispatcher AcquireSlot.       |
| plugin: per-slot `cmdCh chan *synthCmd`       | router → slot worker   | 1      | Mirrors `voicego-engine-piper/engine.go:81`'s `cmdCh` cap=0 pattern but lifted to 1 so the router can hand off without parking the calling goroutine when the worker is mid-CGO. With cap=0 the router would block holding the slot-router mutex; cap=1 lets it return immediately. |
| plugin: per-slot `quitCh`                     | main → slot worker     | 0      | Close-to-signal idiom; never sends a value.                                                                                    |
| plugin: per-slot `doneCh chan error`          | slot worker → caller   | 1      | One send by the worker, one read by the caller. Cap=1 so the worker never blocks on send if the caller's ctx fired first.      |
| host: `slotHealthCh` (V3)                     | subprocess wait → manager | 1   | One signal per crash; cap=1 dedupes simultaneous detection paths (exec.Wait + EOF on stdout).                                  |

Buffer-size principle (project standard): cap=0 for close-to-signal,
cap=1 for "single in-flight item per pair", cap=`QueueSize` only at SSIP
inbound boundary (existing convention). No cap-N buffers introduced in
this design — the queue-depth visibility lives in `ActiveRegistry`, not
in a hidden chan buffer.

---

## 11. Performance impact (predictions)

These are upper-bound predictions for sizing the test plan; bench numbers
(§12.3) will replace them.

| Engine    | Variant | Memory                                                          | Per-SPEAK latency                                                                                  | Throughput @ N=2 |
|-----------|---------|-----------------------------------------------------------------|----------------------------------------------------------------------------------------------------|------------------|
| stub      | V1 sz=1 | baseline                                                        | unchanged                                                                                          | unchanged        |
| espeak    | V3 sz=2 | ≈ 2× baseline (4 MB × 2 = 8 MB resident; .so RO pages shared)   | first-chunk +50–150 µs vs in-proc (loopback gRPC); already ~3 ms cold, so +5 % at most             | 1.9×             |
| espeak-ng | V3 sz=2 | ≈ 2× baseline (espeak-ng data ~10 MB × 2)                       | as above                                                                                           | 1.9×             |
| rhvoice   | V3 sz=2 | ≈ 2× baseline (~150 MB × 2; voice data dominates)              | as above                                                                                           | 1.9×             |
| piper     | V2 sz=2 | baseline + 1 × instance_state (~80 MB extra for 1 voice loaded) | unchanged (no IPC); first-chunk under load improves because head-of-line gone                      | 1.7× (NumThreads/2 reduces single-stream speed; net is positive for concurrent load) |

First-chunk latency under load (the spec budget SPEC §13 ≤ 30 ms p99):

- TODAY at N=5 concurrent triples to one engine, the 5th SPEAK waits for
  4 to finish. With rhvoice at ~250 ms per short utterance, that's a
  1 s p99 — blown budget.
- WITH pool N=2 (V3 rhvoice), 5 concurrent SPEAKs queue 2 deep on
  average, so p99 is ~500 ms — still over budget but halved. Pool N=4
  brings it inside budget. We ship N=2 as the safe default; operators
  with the cores tune up.

Model cold-load cost is paid at PLUGIN startup, not per-SPEAK. For V3 with
`warm_up = true`, all N slots load at engine load time (operator pays the
cost on `voicegod` startup, not on the first SPEAK).

---

## 12. Test plan

### 12.1 Unit

In `internal/dispatch/`:

- `pool_test.go` — table-driven over `mode = {single, in_plugin, process}`
  and `size = {1, 2, 4}` with a FakeRouter that records slot acquires.
  Assertions: AcquireSlot/Release pairing, round-robin selection,
  least-busy selection, Sticky=true honour, capacity-blocked Acquire is
  ctx-bounded.
- `active_test.go` — `ActiveRegistry` insert / lookup / delete under
  concurrent use; bounded size assertion.

In `internal/plugin/` (host-side V3 supervisor):

- `slotmanager_test.go` — N=2 fake plugin processes; one crashes; assert
  only that slot enters RESPAWNING, sibling unaffected, dispatcher
  continues serving from sibling, `IsEngineDead` returns false (engine is
  degraded, not dead). When budget exhausted on the crashing slot,
  assert engine becomes DEAD only when ALL slots dead.

In each plugin (V1/V2 internal):

- `pool_router_test.go` — fake `cmdCh`/`doneCh` plumbing; assert
  slot-id header routes to the correct worker, missing header → slot 0
  (legacy), invalid header → INVALID_ARGUMENT status.

### 12.2 Race

- `go test -race ./internal/dispatch/...` covers `ActiveRegistry`,
  `Slot.Release` idempotency, slot-busy CAS.
- `go test -race ./cmd/voicego-engine-piper/...` covers V2 instance-pool
  concurrent CGo (stub backend), pool router under N=4 random
  Synthesize+Cancel mix.
- Owner-host race test: `cmd/voicegod/integration_pool_real_test.go`
  (build tag `pool_real`) — runs ALL four engines under their recommended
  variant, N=2, with 20 concurrent triples, race-enabled, for 30 s.
  Assertions: zero TSAN reports, zero supervisor restarts, no SSIP error
  replies.

### 12.3 Benches

`internal/dispatch/bench_test.go` additions:

- `BenchmarkSlotAcquireRelease` — measure the slot-acquire fast path. Must
  hold 0 allocs/op, target ≤ 200 ns/op (single-digit CAS + map read).
- `BenchmarkActiveRegistryInsertDelete` — 0 allocs/op steady-state (after
  warmup of sync.Pool).
- `BenchmarkSlotIDHeaderEncoding` — confirm the pre-built header strings
  result in 0 allocs/op vs Itoa baseline (lifts from existing patterns).

Per-plugin benches (V1/V2 only — V3 doesn't change plugin internals):

- `cmd/voicego-engine-piper/bench_pool_test.go` —
  `BenchmarkPiperParallelSynth-N` for N ∈ {1, 2, 4} with stub backend.
  Assert wall-time scales with N up to GOMAXPROCS, and zero data-race
  reports under -race.

### 12.4 Integration

`cmd/voicegod/integration_pool_test.go` (build tag `integration`):

- Drive 8 concurrent SSIP SPEAK commands at the espeak engine via the
  SSIP wire, with V3 N=2. Assert: 502 count = 0, throughput ≥ 1.7×
  serial baseline, p99 first-chunk-latency drops from baseline-N to
  ceil(N/2) × per-SPEAK time.
- Cancel barrage: 50 concurrent SPEAK + every 5th gets a CANCEL mid-stream.
  Assert: all surviving SPEAKs deliver END, all cancelled SPEAKs deliver
  CANCEL, ZERO supervisor restarts.
- Operator-config soak: 4 engines, 4 distinct pool configs, ALL four
  modes (single/in_plugin/process/auto), bring up, drive each, shut down.
  Assert clean shutdown < 10 s.

### 12.5 Owner real-hw

`cmd/voicegod/integration_pool_real_test.go` (build tag
`pool_real, piper_real, rhvoice_real, espeak_real, jack_real`):

- Replicate DESIGN_PHASE2 §8.4 with N=2 V3 across rhvoice + espeak; N=2
  V2 piper. JACK sink, owner's box. Assert SPEC §13 budget holds for the
  4-concurrent case which TODAY exceeds it.

---

## 13. Migration path

- v2.0.x → v2.1.0 with NO config changes: every engine ships with
  default `[engines.engine.pool]` absent → mode = "single" (legacy)
  resolved by the host. Bit-for-bit identical behaviour to v2.0.x.
- v2.1.0 operator opt-in: add `[engines.engine.pool]` per-engine. Default
  config files shipped by the .deb add `mode = "auto"` for piper +
  rhvoice + espeak + espeak-ng so a fresh install gets pool benefits
  immediately, but upgrades keep their existing config and stay on legacy
  until they touch it.
- Migration helper: `voicegod --lint` (existing,
  `voicego v2.0.3 bonus`) extended to warn when an engine advertises
  `recommended_pool_mode != "single"` but operator config has no
  `[pool]` block — actionable nudge, not a hard error.
- Capability negotiation: a v2.1.0 host talking to a v2.0.x plugin sees
  `max_concurrency = 0` from default proto values → resolves to mode =
  "single" automatically. Forward compat preserved.

---

## 14. Effort estimate

| Work item                                                             | Person-days |
|-----------------------------------------------------------------------|-------------|
| Proto extension (Capabilities additions) + regen + roundtrip test     | 0.5         |
| Router interface extension (AcquireSlot/Slot) + adapter in voicegod   | 1           |
| ActiveRegistry + dispatcher integration                               | 1           |
| Host-side V3 slot manager + supervisor changes                        | 2           |
| Plugin-side SDK helpers (slot router, slot worker scaffolding)        | 2           |
| Per-plugin integration: piper V2                                      | 1.5         |
| Per-plugin integration: rhvoice V3 (host-side only — plugin unchanged)| 0.5         |
| Per-plugin integration: espeak V3                                     | 0.5         |
| Per-plugin integration: espeak-ng V3                                  | 0.5         |
| TOML schema + validation + lint                                       | 0.5         |
| Test plan units + race                                                | 1.5         |
| Test plan integration + bench                                         | 1           |
| Owner real-hw acceptance (DESIGN_PHASE2 §8.4 replay)                  | 1           |
| Docs (CHANGELOG, SPEC_V2 amendment for §1.3 + §3.1, README)           | 1           |
| **Total**                                                             | **14.5 PD** |

Critical path is plugin SDK helpers + piper V2 (the only variant that
touches plugin internals beyond a slot router). V3 is mostly host work
and the existing plugin supervisor refactor.

---

## 15. Out of scope (per brief)

- SSIP TCP-async response transport — NOT redesigned here. The
  `ActiveRegistry` (§6) is the seed Phase 6+ will build on but the
  wire-level event delivery story stays Phase 6's problem.
- Sink architecture — unchanged. The pool affects the engine side; the
  sink cache (`internal/dispatch/sinkcache_*`) is orthogonal.
- External load balancing / service mesh / sidecar proxy — explicitly
  out. Pool is process-local.
- Cross-host engine pools — out.
- Dynamic pool resizing at runtime — out (size is set at engine load).
  Operator restart is the migration path.

---

## 16. Sources cited

- onnxruntime CPU thread-safety: microsoft/onnxruntime issue #114 and
  discussion #10107 — CPU `Session::Run` is thread-safe across CPU EP.
- DirectML / CUDA NOT thread-safe: microsoft/onnxruntime issue #22147
  and discussion #9441.
- sherpa-onnx OfflineTts thread-safety: NOT documented thread-safe;
  bug #1081 indicates internal state issues; ASR `Recognizer` is the
  only class with an explicit thread-safety note. Authoritative source:
  k2-fsa/sherpa-onnx docs at https://k2-fsa.github.io/sherpa/onnx/.
- espeak-ng global state / non-reentrancy: espeak-ng/espeak-ng issue
  #495 (thread safety question) and issue #659 (multiple instances per
  process — unfixed).
- RHVoice threads > 1 segfaults: Aculeasis/rhvoice-proxy README and
  rhvoice-wrapper PyPI docs (`force_process` switch).
- Project sources read for this design:
  `internal/dispatch/triple.go`,
  `internal/dispatch/router.go`,
  `internal/dispatch/dispatch.go`,
  `internal/plugin/supervisor.go`,
  `pkg/api/engine/v1/engine.proto`,
  `cmd/voicego-engine-piper/engine.go`,
  `cmd/voicego-engine-rhvoice/engine.go`,
  `cmd/voicego-engine-espeak-ng/engine.go`,
  `cmd/voicego-engine-espeak/engine.go`,
  `cmd/voicego-engine-stub/engine.go`,
  `~/go/pkg/mod/github.com/k2-fsa/sherpa-onnx-go-linux@v1.13.2/sherpa_onnx.go`.
