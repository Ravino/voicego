# voicego — Phase 2 Design

> Status: DRAFT for owner review. No code lands until this is signed off.
> Design document, 2026-05-24.
> Authority: voicego/SPEC.md v1 (esp. §8.1, §9, §13) + voicego/DESIGN_PHASE1.md
> (esp. §2.1, §2.2, §3, §7, §11, §12) + voicego/PHASE2_AUDIO_NOTES.md (items
> 1.1–1.8, 2.1–2.7, 3.x, 4.x) + project CLAUDE.md + voicego/CLAUDE.md (audio
> stack note dated 2026-05-24).
> Scope: the espeak CGO engine plugin, the ALSA sink, the JACK2 sink, and the
> one Phase 1 contract amendment that those plugins force. Resampling
> responsibility is decided here (Phase 2, sink-side). PipeWire, piper,
> metrics, and engine-side pre-resampling stay deferred to Phase 3+.

---

## 0. Spine — one paragraph (Phase 2 add-on to DESIGN_PHASE1 §0)

A client SPEAK lands on the dispatcher exactly as in Phase 1. The triple
worker calls `engine.Synthesize(ctx, req)` against the **espeak plugin**
(`plugins/speech/espeak`). The plugin's internal **serializer goroutine**
takes the request — espeak is process-global single-stream per SPEC §8.1, so
the plugin owns one worker that holds the libespeak FFI handle for life. The
serializer sets the voice (LRU cache, write-locked since `espeak_SetVoiceByName`
is process-global), calls `espeak_Synth`, and a pure-C callback registered
with `espeak_SetSynthCallback` pushes PCM frames into a **per-request lock-free
SPSC ringbuffer** drained by a tiny Go consumer that delivers `engine.AudioChunk`s
on the `<-chan AudioChunk` the triple worker holds. Each chunk's PCM slice
points into a pool-managed buffer that the engine reuses after `sink.Write`
returns (DESIGN_PHASE1 §12). The triple worker copies chunks into the cached
sink for the triple's `output_module`. The **JACK2 sink** (`plugins/output/jack2`)
runs one Go writer goroutine that resamples 22050→48000 via libsamplerate, fans
mono→stereo, and writes into a `jack_ringbuffer_t`; the JACK server's SCHED_FIFO
RT thread drains that ringbuffer in a **pure-C process callback** that never
enters the Go runtime (PHASE2_AUDIO_NOTES §2.2). The **ALSA sink**
(`plugins/output/alsa`) runs one Go writer goroutine `LockOSThread`-pinned that
owns the `snd_pcm_t*`, opens with `SND_PCM_NONBLOCK`, drives `snd_pcm_writei` +
`snd_pcm_poll_descriptors` + an eventfd for ctx-cancellation, and implements
`Drain` as a busy-poll on `snd_pcm_avail` plus a silence-pad (PHASE2_AUDIO_NOTES
§1.3, mirroring `refs/speech-dispatcher/src/audio/alsa.c:747-749`). Cancellation
flows ctx → eventfd/ringbuffer-reset → backend interrupt → request teardown,
exactly as DESIGN_PHASE1 §7.5 declared; nothing is global, no goroutine is
naked, every spawn is in the §6 inventory below.

---

## 1. Contract Amendment — `internal/sink.Plugin.Open`

### 1.1 Driver

PHASE2_AUDIO_NOTES §4.1 (item 2) is explicit:

> The Sink contract must return achieved latency (in frames or ms) from
> Open(), not just success. […] Adding this later is an API break for every
> Sink.

The Phase 1 null sink is the only implementer today. The CGO sinks below
need to report what the backend actually negotiated — `snd_pcm_hw_params_set_rate_near`
may snap 22050 to 48000 under dmix; jackd's sample rate is whatever
`jackd -r 48000` set, not whatever the engine wants; the period/buffer the
backend agreed to drives drain heuristics, latency telemetry, and the
Phase 3 decision about engine-side pre-resampling.

**This is a Phase 1 contract break, intentional and accepted.** Phase 2 is
the first real implementer; better to break once than to break twice.

### 1.2 Before / after

Before (Phase 1, `internal/sink/plugin.go`):

```go
type Plugin interface {
    Name() string
    Open(ctx context.Context, cfg OutputConfig, fmt PCMFormat) (Sink, error)
}
```

After (Phase 2):

```go
type Plugin interface {
    Name() string
    // Open instantiates a Sink against the given output config and engine
    // PCM characteristics. The sink configures its backend for that format
    // (or for the closest format the backend will negotiate) and returns
    // AchievedParams describing what the backend actually agreed to.
    //
    // Callers MUST consult AchievedParams.SampleRate vs fmt.SampleRate; a
    // mismatch means the sink (or its backend) is performing rate
    // conversion. Phase 2 callers log this at INFO and proceed; Phase 3+
    // may use AchievedParams to trigger engine-side pre-resampling.
    Open(ctx context.Context, cfg OutputConfig, fmt PCMFormat) (Sink, AchievedParams, error)
}

// AchievedParams reports what the backend negotiated at Open time. Backends
// SHOULD return their best estimate even when an exact value is unknowable
// (e.g. JACK total round-trip latency).
type AchievedParams struct {
    // PeriodFrames is the backend's hardware period in frames at the
    // achieved sample rate. For JACK this is jack_get_buffer_size; for
    // ALSA it is the value snd_pcm_hw_params_get_period_size returned.
    PeriodFrames int

    // BufferFrames is the full ring/buffer the backend will hold before
    // applying backpressure to Write. For ALSA, snd_pcm_hw_params_get_buffer_size;
    // for JACK, period * nperiods (jackd -n).
    BufferFrames int

    // SampleRate is the rate the backend will actually consume at. May
    // differ from PCMFormat.SampleRate when the backend or sink performs
    // resampling (BackendResample or sink-internal SRC).
    SampleRate int

    // Channels is the channel count the backend actually opened. The
    // sink is responsible for any mono→stereo expansion before Write
    // reaches the backend; this field reports the backend's view.
    Channels int

    // BackendResample is true when the achieved rate differs from the
    // requested rate AND the sink itself is not doing the resampling —
    // i.e. the backend (alsa-plug, pw-jack) is bending the rate for us.
    // False when the sink is doing the SRC internally (Phase 2 JACK
    // sink via libsamplerate) or when no resampling is happening.
    BackendResample bool
}
```

### 1.3 Dispatcher consumption

`internal/dispatch/sink.go` (`sinkCache.getOrOpen`) is the sole caller of
`Plugin.Open`. Phase 2 changes:

1. Store `AchievedParams` in the cache entry alongside `format` and `s`.
2. After a successful first open, log at INFO:
   `slog.Info("sink opened", "module", module, "requested_rate",
   pcm.SampleRate, "achieved_rate", achieved.SampleRate, "period_frames",
   achieved.PeriodFrames, "buffer_frames", achieved.BufferFrames,
   "backend_resample", achieved.BackendResample)`.
3. If `achieved.SampleRate != pcm.SampleRate`, log at WARN with a
   "rate mismatch; backend or sink resampling" message. Phase 2 proceeds
   — does NOT fail the open. Phase 3 may flip this to "trigger
   engine-side pre-resample".
4. Expose `AchievedParams` to triple-worker telemetry (Phase 5 metrics
   endpoint will surface it; Phase 2 only logs). No interface on the
   `Sink` runtime hot path — `AchievedParams` is open-time-only.

### 1.4 Phase 1 files that must follow the new signature in lockstep

These all live in the repo today and break the day `Plugin.Open` grows
`AchievedParams`:

| File | Change |
|---|---|
| `internal/sink/plugin.go` | Add `AchievedParams` type, change `Plugin.Open` signature. |
| `internal/sink/sink.go` | Doc comment xref to AchievedParams (no signature change on `Sink`). |
| `internal/dispatch/sink.go` | `sinkEntry` gains `achieved AchievedParams`; `getOrOpen` stores and logs it. |
| `internal/dispatch/dispatch.go` (and tests) | None directly — `getOrOpen` shape preserved (still returns `(Sink, error)` to callers). |
| `plugins/output/null/null.go` | Return `AchievedParams{PeriodFrames: 0, BufferFrames: 0, SampleRate: pcm.SampleRate, Channels: pcm.Channels, BackendResample: false}`. The null sink has no real backend; reporting requested rate verbatim is the honest value. |
| `plugins/output/null/null_test.go` | Update assertions on the new return. |
| `internal/dispatch/dispatch_test.go`, `internal/dispatch/internal_test.go`, `internal/dispatch/defensive_test.go` | Update any `mockPlugin.Open` to satisfy the new signature. |
| `internal/dispatch/dispatchtest/dispatchtest.go` | Same — public test helper for downstream packages must mirror the contract. |
| Tests in `internal/sink/registry_test.go` | If they instantiate a plugin, update the call. |

Engineers MUST land the contract change + null sink update + dispatch
cache update + tests as one atomic commit. Then CGO sinks land on top.

> **DECISION (architect):** `AchievedParams` is a value type returned from
> `Open`, not a method on `Sink`. Open-time-only fields belong with open-time
> return; making it a runtime method would (a) suggest values can change
> mid-life (they cannot once HW params are negotiated), and (b) force
> implementers to retain extra state for no callers. Owner: confirm.

---

## 2. `plugins/speech/espeak/` — Vanilla espeak via CGO

### 2.1 Driver

SPEC §8.1 DECIDED: CGO to `/lib/x86_64-linux-gnu/libespeak.so.1`. Process-
global single-stream. Owner confirmed `espeak 1.48.15+dfsg-3+b2` on Debian 13.

### 2.2 Goroutine topology

```
plugins/speech/espeak (one Engine instance, process-wide)

  ┌────────────────────────────────────────────────────────────────┐
  │ serializer goroutine (1, owned by Engine instance)             │
  │  - holds the libespeak FFI handle for life                     │
  │  - reads from cmdCh (chan synthCmd, buffered 1)                │
  │  - per cmd:                                                    │
  │      (1) voice cache get/load + espeak_SetVoiceByName          │
  │      (2) install per-request callback context via cgo.Handle   │
  │      (3) preallocate the request's chunk buffer + ringbuffer   │
  │      (4) espeak_Synth(text, ...)                               │
  │      (5) wait for callback to signal "done" (Synchronize)      │
  │      (6) close the per-request out-chan, release handle slot   │
  │  - exits on Close: drains cmdCh, calls espeak_Terminate        │
  └────────────────────────────────────────────────────────────────┘
                 ▲                              │ pushes chunks via
                 │ cmdCh send                   │ tiny consumer
                 │ (Synthesize call)            ▼
  ┌────────────────────────────┐   ┌──────────────────────────────┐
  │ Synthesize caller          │   │ per-request consumer (1 per  │
  │ (triple worker goroutine)  │   │ active Synthesize call)      │
  │  - sends cmd, returns      │   │  - drains the C ringbuffer   │
  │    out-chan immediately    │   │    via cgo.Handle pointer    │
  │  - consumes out-chan       │   │  - emits AudioChunk on       │
  │                            │   │    out-chan, honours ctx     │
  └────────────────────────────┘   └──────────────────────────────┘
                 ▲                              ▲
                 │                              │ (no Go goroutine here:
                 │                              │  callback runs on
                 │                              │  espeak's own thread,
                 │                              │  pure C, no Go entry)
                 │                              │
            cgo.Handle ───────────────────────► espeak SynthCallback
                                                (C function in cgo
                                                 preamble; touches only
                                                 the SPSC ringbuffer +
                                                 atomics)
```

### 2.3 Public API in Go

Package `voicego/plugins/speech/espeak`:

- `func init()` calls `engine.Register("espeak", factory)`.
- `factory(cfg engine.EngineConfig, logger *slog.Logger) (engine.Engine, error)`
  — DESIGN_PHASE1 §2.1 Factory shape. Builds the singleton Engine.
- Concrete `engineImpl` implements `engine.Engine` AND `engine.PreloadingEngine`
  (SPEC §6.2). Unexported.

`Capabilities()`:

```
EngineCaps{
    SharingMode:  engine.SharingShared,   // SPEC §6.3 (A)
    Reentrant:    false,                  // SPEC §8.1 process-global
    SampleRate:   22050,                  // espeak constant
    Channels:     1,
    SampleFormat: engine.FormatS16LE,
}
```

### 2.4 C surface referenced

Names + headers (`/usr/include/espeak/speak_lib.h` on Debian 13; upstream
mirror: <https://github.com/espeak-ng/espeak-ng/blob/master/src/include/espeak-ng/speak_lib.h>
— note our target is vanilla espeak, header layout is the parent of
espeak-ng's):

| Function / type | Header | Use |
|---|---|---|
| `espeak_Initialize(output, buflen, path, options)` | speak_lib.h | Init() once per process. `output=AUDIO_OUTPUT_RETRIEVAL` (we own playback). `buflen=200` ms (espeak's internal synth chunk size; ms units). `path=NULL` (system default voices). `options=0`. Returns int sample rate (must equal 22050). |
| `espeak_Terminate()` | speak_lib.h | Close() shutdown. |
| `espeak_SetSynthCallback(fn)` | speak_lib.h | Once, in Init, with our C-only callback symbol. Cannot be unset safely; we rebind context via cgo.Handle per request, see §2.6. |
| `espeak_Synth(text, sz, pos, position_type, end_pos, flags, unique_id, user_data)` | speak_lib.h | Called from serializer per request. `user_data = cgo.Handle` packed into a `void*` for callback dispatch. |
| `espeak_SetVoiceByName(name)` | speak_lib.h | Called from serializer under voice-cache write lock. Process-global side effect. |
| `espeak_SetParameter(parameter, value, relative)` | speak_lib.h | Called from serializer to set Rate/Pitch/Volume per request. `relative=0` = absolute. |
| `espeak_Cancel()` | speak_lib.h | Called from serializer on ctx-cancel. Kill switch — stops in-flight synth; callback will not be invoked again for this request. |
| `espeak_Synchronize()` | speak_lib.h | Called from serializer after Synth to wait for completion. |
| `espeak_EVENT` struct | speak_lib.h | Delivered into callback; we inspect `type` for `espeakEVENT_MARK`/`espeakEVENT_END`. |
| `espeak_ERROR` enum | speak_lib.h | Return code mapping; wrap into Go errors with `%w`. |

> **DECISION (architect):** `buflen=200` ms chosen because vanilla espeak's
> internal block size defaults to 200 ms; setting it lower can fragment
> phoneme boundaries. The 200 ms internal block does NOT bound first-chunk
> latency — espeak invokes the callback multiple times within one Synth call
> as audio is produced, with the first callback firing within tens of ms.
> SPEC §13's 30 ms p99 target is met by emitting an AudioChunk per callback
> invocation, not by waiting for the whole utterance.

### 2.5 Voice cache (SPEC §6.1, DESIGN_PHASE1 §8)

```go
// unexported, inside plugins/speech/espeak
type voiceCache struct {
    mu       sync.Mutex
    cap      int                  // from cfg.PoolSize, default 1
    order    *list.List           // LRU order, front = most recent
    entries  map[string]*list.Element
}

type voiceEntry struct {
    name string
    // No backing state — vanilla espeak holds voice data internally
    // after first SetVoiceByName. The cache key tracks "have we
    // primed this voice's libespeak state since startup?".
    lastUsed time.Time
}
```

- `Synthesize` path: take `voiceCache.mu`, look up, if miss and
  `len(entries) >= cap` evict LRU back-of-list, then push front;
  call `espeak_SetVoiceByName(name)` (still under mu — see §2.7
  on why this is safe). Release mu, then `espeak_Synth`.
- `PreloadingEngine.Preload(ctx, voices)`: iterates voices marked
  `preload=true` in `cfg.Voices`, calls `espeak_SetVoiceByName` once
  per voice to warm libespeak's voice tables, then SetVoiceByName ""
  (or to whatever default we want at idle). Adds entries to the cache.
- The cache lives on the engineImpl; not in `internal/voicecache` —
  DESIGN_PHASE1 §8 pins this per-engine.

> **DECISION (architect):** Voice cache + serializer share **one mutex**.
> See §2.7 — voice-switching and synth are both process-global on the
> same libespeak state, so two mutexes can never legitimately be held
> independently. One mutex is honest.

### 2.6 espeak callback bridge — pure-C SPSC ringbuffer + Go consumer

**DECISION (architect):** Use a **pure-C ringbuffer + Go consumer**, not
`//export` + `cgo.Handle`-driven channel send.

Why:

- espeak's callback fires on espeak's internal worker thread. Each
  callback delivers a small batch (typically a few hundred samples)
  multiple times per `espeak_Synth` call.
- A `//export`'d Go function called from C crosses the cgo boundary on
  every callback. That allocates a system stack frame, may trigger a
  GC assist, and definitely costs ~200 ns per call on modern hardware.
  At 22050 Hz mono with ~1024-sample callbacks → ~22 callbacks/sec per
  active stream, dominated by Synth latency not callback rate, so the
  per-call cost is tolerable BUT…
- A Go channel send from inside a C-called Go function is fragile. If
  the channel blocks (consumer slow), the callback blocks on espeak's
  thread, which is fine for espeak but breaks any future engine that
  has timing constraints. A ringbuffer-on-overrun gives the consumer
  room to stall without backpressuring the callback into Synth-blocking
  territory.
- The ringbuffer drain happens on a Go goroutine using a small
  `time.Timer` poll (1 ms cadence — well inside the 30 ms latency
  budget) plus a Go-side signalling channel that the C callback sets via
  `atomic.Bool` "data available" flag. No allocations in the hot path.

Concretely:

```
C side (cgo preamble in plugins/speech/espeak/espeak_cgo.go):

  typedef struct {
      // SPSC ringbuffer (we vendor a tiny header-only impl; see §2.10).
      // Producer = espeak callback thread.
      // Consumer = Go consumer goroutine.
      uint8_t  *buf;
      size_t    cap;
      _Atomic size_t head;   // producer
      _Atomic size_t tail;   // consumer
      _Atomic int    eos;    // 1 when espeak signalled END event
      _Atomic uint64_t marks_head; // optional mark events queue index
      voicego_mark_t marks[64];    // bounded; overflow drops + logs
  } voicego_espeak_ctx;

  static int voicego_espeak_callback(short *wav, int numsamples,
                                     espeak_EVENT *events) {
      voicego_espeak_ctx *ctx =
          (voicego_espeak_ctx *)events[0].user_data;
      if (wav == NULL) {                       // synthesis complete
          atomic_store(&ctx->eos, 1);
          return 0;
      }
      size_t want = (size_t)numsamples * sizeof(short);
      // produce into ringbuffer; if full, busy-yield once then drop
      // (drops counted; should never happen with cap = 2 * espeak buflen)
      voicego_rb_write(ctx, (uint8_t *)wav, want);
      for (espeak_EVENT *e = events; e->type != espeakEVENT_LIST_TERMINATED; e++) {
          if (e->type == espeakEVENT_MARK) {
              voicego_rb_push_mark(ctx, e->id.name, e->audio_position);
          }
      }
      return 0;
  }

Go side (consumer goroutine, one per active Synthesize):

  func (e *engineImpl) consume(ctx context.Context, h cgo.Handle,
                                cctx *C.voicego_espeak_ctx,
                                out chan<- engine.AudioChunk,
                                buf []byte) {
      defer close(out)
      defer h.Delete()
      poll := time.NewTimer(1 * time.Millisecond)
      defer poll.Stop()
      for {
          n := C.voicego_rb_read(cctx, (*C.uchar)(&buf[0]), C.size_t(len(buf)))
          if n > 0 {
              chunk := engine.AudioChunk{PCM: buf[:n]}
              select {
              case out <- chunk:
              case <-ctx.Done():
                  return
              }
          }
          if C.voicego_eos(cctx) == 1 && n == 0 {
              return
          }
          select {
          case <-poll.C:
              poll.Reset(1 * time.Millisecond)
          case <-ctx.Done():
              return
          }
      }
  }
```

Allocation: `buf` is one preallocated `[]byte` per Synthesize call,
sized to the ringbuffer's capacity (default 8 KiB = ~93 ms of S16LE
mono @ 22050 Hz — more than enough for any single callback batch). It
is reused across the request; we hand it out via a `sync.Pool` keyed
on the engine instance (§7).

Rejected alternative — `//export` Go callback:

- Forces stack growth checks on every C→Go entry.
- Requires holding the goroutine alive across an unbounded number of
  C invocations; we'd need `runtime.LockOSThread` on the callback's
  goroutine, which we don't even own (it's espeak's thread).
- A Go function called from C cannot safely block on a Go channel
  send when the channel is full — the only correct option is select
  + default + drop, which gives us no advantage over the ringbuffer.

### 2.7 espeak voice-switching atomicity

**DECISION (architect):** `espeak_SetVoiceByName` runs **under the same mutex
that gates the serializer's per-request critical section**, i.e. the voice
cache's `mu` IS the engine's serializer mutex. They cannot race because they
are the same mutex.

This is forced by espeak's design (§8.1):

- All of `espeak_SetVoiceByName`, `espeak_SetParameter`, `espeak_Synth`,
  `espeak_Cancel`, `espeak_Synchronize` mutate one process-global state.
- If voice-switch and synth used different mutexes, the serializer would
  have to hold both → lock-ordering complexity for zero benefit.

Concretely the serializer's per-request critical section is:

```
e.mu.Lock()                       // = voice cache mu = engine serializer mu
defer e.mu.Unlock()
e.cacheTouchLocked(req.Voice)
C.espeak_SetVoiceByName(...)      // process-global
C.espeak_SetParameter(...) x3
C.espeak_Synth(...)
// drop the lock only AFTER espeak_Synch returns AND consumer reports eos
```

Holding the lock across Synth+consumer means **engine-level parallelism is
1**, which is exactly what SPEC §8.1 dictates. The dispatcher still spawns
one triple worker per (client, engine, voice); they serialise behind this
mutex inside the plugin. SPEC §5.1 parallelism still holds across engines
and triples that don't share the espeak engine — espeak just isn't the
parallel one.

### 2.8 Cancellation sequence

```
1. ctx fires (client disconnect, SSIP CANCEL, Shutdown).
2. Triple worker stops receiving from out-chan; ctx is the same one
   passed to Synthesize.
3. Consumer goroutine (§2.6) sees <-ctx.Done() in its select, returns
   immediately. close(out) is the defer.
4. Triple worker observes out-chan closed, moves on.
5. Serializer (still inside C.espeak_Synth) does NOT yet know.
6. The consumer's exit path also signals the serializer via a per-request
   "cancelled" atomic on the cctx. Serializer's wrapper around Synth
   spawns a tiny watchdog goroutine that selects on ctx and, on ctx.Done,
   calls C.espeak_Cancel() — which is the documented kill switch. The
   in-flight C.espeak_Synth call returns shortly after.
7. Serializer drops the engine mutex.
8. Next request takes the mutex.
```

The watchdog goroutine deserves explicit accounting in §6.

> **DECISION (architect):** `espeak_Cancel` is called from the watchdog
> goroutine, NOT from the consumer or from the triple worker. Cancel
> must be ordered relative to Synth, and only the serializer's side
> knows that "Synth is in flight" — the watchdog is the serializer's
> agent. Owner: confirm.

### 2.9 Lifecycle

- `Init(ctx)`:
  1. `C.espeak_Initialize(AUDIO_OUTPUT_RETRIEVAL, 200, NULL, 0)`. Asserts
     return value is 22050; otherwise wrap into `ErrInitMismatch`.
  2. `C.espeak_SetSynthCallback(C.voicego_espeak_callback)` — once.
  3. Spawn serializer goroutine; record on engineImpl.
  4. Return.
- `Preload(ctx, voices)`: as §2.5. Errors collected with `errors.Join`.
- `Close()`:
  1. Close serializer's quit chan; wait for it to drain `cmdCh` and exit.
  2. `C.espeak_Cancel()` (defensive, in case a watchdog raced).
  3. `C.espeak_Terminate()` (returns void in newer espeak; void in 1.48).
  4. Free any C buffers.
  5. Return.

### 2.10 Vendored CGO layout

```
plugins/speech/espeak/
  espeak.go            // public Engine impl, init() registers
  factory.go           // Factory builds engineImpl from cfg
  config.go            // ExtraConfig: variant, gender (typed parse of Extra)
  voicecache.go        // LRU
  serializer.go        // single goroutine + cmdCh
  consumer.go          // per-request ringbuffer drain
  internal/
    cespeak/
      cespeak.go       // import "C", #cgo pkg-config: espeak
      ringbuffer.h     // header-only SPSC ringbuffer (vendored, ~80 lines)
      ringbuffer.c     // compiled via cgo (single .c file is enough)
      callback.c       // voicego_espeak_callback (pure C, no Go calls)
```

`#cgo pkg-config: espeak`. Verify on Debian 13 — espeak ships a
`.pc` file: `/usr/lib/x86_64-linux-gnu/pkgconfig/espeak.pc` (verify
on engineer's first build).

### 2.11 Error mapping

`espeak_ERROR` is an int enum in `speak_lib.h`. Map:

| C value | Go error |
|---|---|
| `EE_OK` | nil |
| `EE_INTERNAL_ERROR` | `errInternal` (wraps in `fmt.Errorf` with op) |
| `EE_BUFFER_FULL` | `errBufferFull` |
| `EE_NOT_FOUND` | `errVoiceNotFound` (Synthesize-time only) |

Engine-package errors are sentinel values declared at package level so
the dispatcher's tests can `errors.Is`:

```go
var (
    ErrInitMismatch     = errors.New("espeak: init returned unexpected sample rate")
    ErrVoiceNotFound    = errors.New("espeak: voice not loaded")
    ErrInternal         = errors.New("espeak: internal espeak error")
    ErrShutdown         = errors.New("espeak: plugin shut down")
)
```

All Synthesize-time errors propagate up via the out-chan being closed
early AND the original Synthesize call returning an error (Phase 1
contract: error returned from Synthesize when setup fails; out-chan
close means in-flight failure — DESIGN_PHASE1 §2.1 implies the
"out-chan closed on done OR ctx cancel" rule; here we extend with
"if cancel was due to engine error, the next call to Synthesize will
see the cause via a per-engine `LastError()` debug method"). Phase 2
does NOT add a new error channel on the engine contract; that would
require a Phase 1 contract amendment we don't need.

### 2.12 Config schema (`plugins/speech/espeak/config.toml`)

Per SPEC §7.3, parsed via the per-engine TOML format from
DESIGN_PHASE1 §5.2:

```toml
name          = "espeak"
output_module = "jack2"           # optional override of [defaults]
pool_size     = 1                 # voice cache size; default 1

[params.bounds]
rate.min   = 80    ; rate.max   = 450   # espeak words/min range
pitch.min  = 0     ; pitch.max  = 99
volume.min = 0     ; volume.max = 200

[[voices]]
name     = "ru"
language = "ru"
preload  = true

[[voices]]
name     = "en"
language = "en"
preload  = false

[extra]
variant = ""        # espeak "+variant" suffix, optional
gender  = ""        # "male"|"female", maps to variant choice
```

Keys read from `EngineConfig.Extra` by the factory (§1.3 of
DESIGN_PHASE1, "second BurntSushi pass"):

| Key | Type | Effect |
|---|---|---|
| `variant` | `string` | Concatenated to voice name as `name+variant` on `SetVoiceByName`. |
| `gender` | `string` | If variant unset, maps `"male"` → `"+m1"`, `"female"` → `"+f2"` (espeak conventional defaults). |

`Normalize(req)`:

- Rate: SSIP wire scale is 0..100; espeak's native rate is 80..450 wpm.
  Map linearly: `rate = 80 + (req.Rate/100)*(450-80)` clamped to bounds.
- Pitch: SSIP 0..100, espeak 0..99. `pitch = req.Pitch` clamped.
- Volume: SSIP 0..100, espeak 0..200. `volume = (req.Volume/100)*200`
  clamped.

---

## 3. `plugins/output/alsa/` — ALSA Sink via raw CGO

### 3.1 Driver

SPEC §9.1 ALSA always loaded; PHASE2_AUDIO_NOTES §1.1–§1.8; voicego/CLAUDE.md
audio stack note dated 2026-05-24 (ALSA = compat tier, not latency).

### 3.2 Goroutine topology

```
plugins/output/alsa (one Sink per Open call — currently 1 total, since
                      dispatcher caches sinks by module)

  ┌──────────────────────────────────────────────────────────────────┐
  │ Sink.Open returns →                                              │
  │                                                                  │
  │   spawns 1 writer goroutine, runtime.LockOSThread'd              │
  │                                                                  │
  │   ┌────────────────────────────────────────────────────────┐    │
  │   │ alsa writer (1 per Sink)                               │    │
  │   │  - owns snd_pcm_t*                                     │    │
  │   │  - non-blocking handle, eventfd + poll_descriptors     │    │
  │   │  - for { select { case cmd := <-cmdCh:                 │    │
  │   │      switch cmd.kind {                                 │    │
  │   │        case write:  snd_pcm_writei loop (with poll)    │    │
  │   │        case drain:  busy-poll snd_pcm_avail + silence  │    │
  │   │        case close:  snd_pcm_drop + snd_pcm_close       │    │
  │   │      }                                                 │    │
  │   │    case <-quit:                                        │    │
  │   │      drain pending; close handle; UnlockOSThread       │    │
  │   │    } }                                                 │    │
  │   └────────────────────────────────────────────────────────┘    │
  │                              ▲                                   │
  │                              │ cmdCh (buffered)                  │
  │                              │                                   │
  │   Sink.Write(ctx, chunk):                                        │
  │     - build cmd{kind:write, pcm, doneCh}                         │
  │     - select { cmdCh <- cmd / ctx.Done() / sink.closed }         │
  │     - select { <-doneCh / ctx.Done(): writeEventfd(cancelFD) }   │
  │                                                                  │
  │   Sink.Drain(ctx):                                               │
  │     - same pattern, kind=drain                                   │
  │                                                                  │
  │   Sink.Close():                                                  │
  │     - closes quit chan; waits writer exit                        │
  └──────────────────────────────────────────────────────────────────┘
```

Goroutine count: **exactly 1 per opened Sink**. No callbacks (alsa's
async API is signal-based; we deliberately do not use it per PHASE2_AUDIO_NOTES
§1.7).

### 3.3 ALSA cancellation pattern

**DECISION (architect):** Non-blocking handle + `snd_pcm_poll_descriptors`
+ eventfd, per PHASE2_AUDIO_NOTES §1.6 option (a).

Why (defending the choice against the other two):

- (b) signal-based interrupt: PHASE2_AUDIO_NOTES §1.6 says "Don't"
  because Go's runtime owns every M's signal mask and signal delivery
  into a CGO-blocked thread is undefined. Hard veto.
- (c) blocking + per-write timeout: insufficient — there is no
  cancellation, only bounded blocking. Fails CLAUDE.md "every long op
  accepts context.Context".
- (a) is what upstream speech-dispatcher does (`alsa.c:290-354`); it
  is the only option that supports prompt ctx-cancellation AND clean
  Close AND XRUN recovery on the same control flow.

Implementation sketch:

```
writer loop holds: pollfds []C.struct_pollfd of size
                   snd_pcm_poll_descriptors_count(pcm) + 1.
                   The +1 is eventfd from C.eventfd(0, EFD_CLOEXEC|EFD_NONBLOCK).

per cmd.write:
  for off := 0; off < len(pcm); {
    n := C.snd_pcm_writei(pcm, &pcm[off], frames(len(pcm)-off))
    switch {
    case n == -EAGAIN:
      // wait for POLLOUT or cancel-fd
      r := C.poll(&pollfds[0], len(pollfds), -1)
      if cancelFD readable: discard ctx; jump to cleanup
      // re-query revents via snd_pcm_poll_descriptors_revents
      continue
    case n == -EPIPE:
      // underrun; see §3.5
      recover(); continue
    case n == -ESTRPIPE:
      resume(); continue
    case n < 0:
      return wrapErr(int(n))
    default:
      off += int(n) * bytesPerFrame
    }
  }
  signal doneCh
```

The cancel side:

```
Sink.Write(ctx, chunk):
  doneCh := pool.acquire()
  defer pool.release(doneCh)
  cmd := writeCmd{pcm: chunk.PCM, doneCh: doneCh}
  select {
  case s.cmdCh <- cmd:
  case <-ctx.Done():
    return ctx.Err()
  case <-s.quit:
    return ErrSinkClosed
  }
  select {
  case err := <-doneCh:
    return err
  case <-ctx.Done():
    // tell the writer to abort the in-flight C call
    C.voicego_alsa_signal_cancel(s.cancelFD)
    <-doneCh  // wait for writer to acknowledge; bounded by snd_pcm_drop
    return ctx.Err()
  }
}
```

`runtime.LockOSThread` is mandatory on the writer (PHASE2_AUDIO_NOTES
§1.7 "OS thread pinning"). Locked at goroutine entry, unlocked only
inside the deferred close path.

### 3.4 HW params open sequence

Verbatim ordering, citing alsa.c references from PHASE2_AUDIO_NOTES §1.1
where applicable:

```
1.  device = cfg.Extra["device"].(string)
    // owner-driven default: "aduplex" per voicego/CLAUDE.md update.
    // No hardcoded value.

2.  C.snd_pcm_open(&pcm, device, SND_PCM_STREAM_PLAYBACK,
                   SND_PCM_NONBLOCK)
    // SND_PCM_NONBLOCK matches upstream alsa.c:167.

3.  C.snd_pcm_hw_params_malloc(&hw)
    defer C.snd_pcm_hw_params_free(hw)
    C.snd_pcm_hw_params_any(pcm, hw)

4.  C.snd_pcm_hw_params_set_access(pcm, hw, SND_PCM_ACCESS_RW_INTERLEAVED)
    // PHASE2_AUDIO_NOTES §1.1 forces RW (MMAP is dmix-incompatible).

5.  C.snd_pcm_hw_params_set_format(pcm, hw, SND_PCM_FORMAT_S16_LE)
    // Engine emits S16LE (Capabilities). Mismatch is a fatal Open.

6.  rate := C.uint(pcmFormat.SampleRate)
    C.snd_pcm_hw_params_set_rate_near(pcm, hw, &rate, nil)
    achievedRate := int(rate)
    // alsa.c:503 pattern. Loop body of dmix usually snaps to 48000.

7.  channels := C.uint(pcmFormat.Channels)
    C.snd_pcm_hw_params_set_channels_near(pcm, hw, &channels)
    achievedChannels := int(channels)

8.  // target ~10 ms period at the achieved rate.
    periodFrames := C.snd_pcm_uframes_t(achievedRate / 100)
    C.snd_pcm_hw_params_set_period_size_near(pcm, hw, &periodFrames, nil)

9.  bufferFrames := periodFrames * 4
    C.snd_pcm_hw_params_set_buffer_size_near(pcm, hw, &bufferFrames)

10. C.snd_pcm_hw_params(pcm, hw)
    // commits

11. // Read back actual values for AchievedParams.
    var p, b C.snd_pcm_uframes_t
    C.snd_pcm_hw_params_get_period_size(hw, &p, nil)
    C.snd_pcm_hw_params_get_buffer_size(hw, &b)

12. // sw_params: trigger threshold = period_size; available_min = period_size
    sw := alloc/init via snd_pcm_sw_params_*
    C.snd_pcm_sw_params_set_avail_min(pcm, sw, periodFrames)
    C.snd_pcm_sw_params(pcm, sw)

13. // Prepare so first writei is accepted.
    C.snd_pcm_prepare(pcm)

14. return AchievedParams{
        PeriodFrames:    int(p),
        BufferFrames:    int(b),
        SampleRate:      achievedRate,
        Channels:        achievedChannels,
        BackendResample: achievedRate != pcmFormat.SampleRate,
    }
```

**No PCM resampling in the sink** for Phase 2 — confirmed by SPEC §13
budget and PHASE2_AUDIO_NOTES §1.1 ("plug layer will resample
22050→48000"). The ALSA `plug` plugin (auto-inserted via the dmix
chain) handles it, and `BackendResample=true` is the honest report.
Engine-side pre-resample is Phase 3 if measurements show plug-resample
quality is unacceptable for speech.

### 3.5 Underrun recovery — exact branch

Per PHASE2_AUDIO_NOTES §1.4, from `alsa.c:94-153`:

```
func (w *writer) recover(rc C.int) error {
    switch -int(rc) {
    case syscall.EPIPE: // underrun
        // alsa.c:113 logs trigger tstamp; we do same at WARN
        if e := C.snd_pcm_prepare(w.pcm); e < 0 {
            return wrapErr(int(e))
        }
        w.underruns.Add(1)
        return nil
    case syscall.ESTRPIPE: // suspended
        for {
            e := C.snd_pcm_resume(w.pcm)
            if e == 0 {
                return nil
            }
            if e == -C.EAGAIN {
                // alsa.c:141: sleep 1s, retry
                select {
                case <-time.After(time.Second):
                    continue
                case <-w.quit:
                    return ErrSinkClosed
                }
            }
            // alsa.c:145: any other error → prepare
            if pe := C.snd_pcm_prepare(w.pcm); pe < 0 {
                return wrapErr(int(pe))
            }
            return nil
        }
    case syscall.EBADFD:
        return errBadState // fatal; sink will be reopened by dispatcher
    case syscall.ENODEV:
        return errDeviceGone // fatal; device disappeared (USB unplug)
    default:
        return wrapErr(int(rc))
    }
}
```

### 3.6 Drain implementation

Per PHASE2_AUDIO_NOTES §1.3, mirroring `alsa.c:747-749`:

```
func (w *writer) drain(ctx context.Context) error {
    // Step 1: busy-poll snd_pcm_avail until buffer empty (or ctx fires).
    bufferFrames := C.snd_pcm_sframes_t(w.achievedBufferFrames)
    for {
        avail, err := snd_pcm_avail(w.pcm)
        if err != nil {
            return err
        }
        if avail >= bufferFrames {
            break // backend buffer fully consumed
        }
        select {
        case <-time.After(time.Duration(w.achievedPeriodFrames) *
                          time.Second / time.Duration(w.achievedRate) / 2):
            // ~half-period sleep; busy enough, not pegging a CPU
        case <-ctx.Done():
            C.snd_pcm_drop(w.pcm)
            C.snd_pcm_prepare(w.pcm) // ready for next Write
            return ctx.Err()
        }
    }
    // Step 2: silence-pad. Default 50 ms (configurable via
    //         cfg.Extra["drain_pad_ms"], int).
    padFrames := w.achievedRate * w.drainPadMs / 1000
    silence := w.silenceBuf // preallocated at Open, sized to ≥ padFrames
    if err := w.writeRaw(ctx, silence[:padFrames*bytesPerFrame]); err != nil {
        return err
    }
    // Step 3: snd_pcm_drain (honest call, after the busy-poll has
    //         already done the real work).
    if rc := C.snd_pcm_drain(w.pcm); rc < 0 && -int(rc) != syscall.EAGAIN {
        return wrapErr(int(rc))
    }
    // snd_pcm_drain leaves state in SETUP; transition back to PREPARED
    // for the next request.
    if rc := C.snd_pcm_prepare(w.pcm); rc < 0 {
        return wrapErr(int(rc))
    }
    return nil
}
```

> **DECISION (architect):** Default `drain_pad_ms = 50`. PHASE2_AUDIO_NOTES
> §1.3 suggests "+1 period_size worth of silence" — at the owner's
> aduplex-via-aloop layout, period at 48 kHz is typically 1024 frames
> (~21 ms). 50 ms is comfortably above that and tolerates jackd's own
> 1024-frame jitter. Operator-tunable. Owner: confirm or set lower.

### 3.7 Device selection

Per voicego/CLAUDE.md (verified 2026-05-24): `[output.alsa] device = "aduplex"`
is the owner's actual value. No hardcoded fallback in the plugin. The
loader treats any non-empty string as opaque and hands to `snd_pcm_open`.

Validation: at Open, if `cfg.Extra["device"]` is absent or empty, return
`ErrDeviceMissing` and let the dispatcher fail fatally. We refuse to guess.

Allowed values (operator-facing documentation, not code-enforced):
`aduplex`, `amix`, `default`, `pulse`, `pipewire`, `hw:X,Y`, `plughw:X,Y`.
PHASE2_AUDIO_NOTES §1.5 explains the tradeoffs.

### 3.8 Config schema (`plugins/output/alsa/config.toml`)

```toml
name = "alsa"

[extra]
device       = "aduplex"     # ~/.asoundrc plug entry, per owner setup
drain_pad_ms = 50            # silence padding after Drain busy-poll
period_ms    = 10            # requested HW period; backend may snap
periods      = 4             # buffer = period * this
```

Keys read from `OutputConfig.Extra`:

| Key | Type | Default | Effect |
|---|---|---|---|
| `device` | `string` | (none — fatal if absent) | `snd_pcm_open` device. |
| `drain_pad_ms` | `int` | 50 | silence padding in Drain. |
| `period_ms` | `int` | 10 | target HW period at the achieved rate. |
| `periods` | `int` | 4 | buffer-to-period ratio. |

### 3.9 Vendored CGO layout

```
plugins/output/alsa/
  alsa.go                  // public Plugin + Sink, init() registers
  factory.go               // Plugin.Open builds Sink
  config.go                // typed parse of Extra
  writer.go                // writer goroutine + cmdCh
  recover.go               // snd_pcm_recover logic
  drain.go                 // Drain implementation
  internal/
    calsa/
      calsa.go             // import "C", #cgo pkg-config: alsa
      helpers.c            // voicego_alsa_signal_cancel (write eventfd)
      helpers.h
```

`#cgo pkg-config: alsa`.

Debian 13 packages: `libasound2-dev` (headers + .pc), `libasound2t64` is
the post-t64 runtime — **verify on engineer's first build** per
PHASE2_AUDIO_NOTES §3.2.

---

## 4. `plugins/output/jack2/` — JACK2 Sink via raw CGO

### 4.1 Driver

SPEC §9.2 + voicego/CLAUDE.md 2026-05-24 audio stack note (JACK = latency
tier); PHASE2_AUDIO_NOTES §2.1–§2.7.

### 4.2 Goroutine topology

```
plugins/output/jack2 (one Sink per Open call — currently 1 total)

  ┌──────────────────────────────────────────────────────────────────┐
  │ Sink.Open returns →                                              │
  │                                                                  │
  │   - jack_client_open(name)                                       │
  │   - jack_port_register x2 (out_1, out_2)                         │
  │   - jack_set_process_callback(C.voicego_jack_process, &cctx)     │
  │   - jack_set_xrun_callback (Go-side counter via atomic)          │
  │   - jack_activate                                                │
  │   - jack_connect(out_1 → system:playback_1) etc.                 │
  │   - allocate jack_ringbuffer_t (stereo float, sized for ~100 ms) │
  │   - allocate libsamplerate state                                 │
  │                                                                  │
  │   spawns 1 writer goroutine                                      │
  │                                                                  │
  │   ┌────────────────────────────────────────────────────────┐    │
  │   │ jack writer (1 per Sink) — NOT LockOSThread'd          │    │
  │   │  - for { select { case cmd := <-cmdCh:                 │    │
  │   │      kind == write:                                    │    │
  │   │        SRC convert 22050 mono S16LE                    │    │
  │   │             → 48000 stereo float32                     │    │
  │   │        loop:                                           │    │
  │   │          n := jack_ringbuffer_write(rb, src, n)        │    │
  │   │          if n < want:                                  │    │
  │   │            select <-timer.C / <-ctx.Done()             │    │
  │   │      kind == drain:                                    │    │
  │   │        wait consumed >= written (atomic);              │    │
  │   │        sleep jack_port_get_latency_range().max         │    │
  │   │      kind == close:                                    │    │
  │   │        jack_deactivate; jack_client_close              │    │
  │   │    case <-quit:                                        │    │
  │   │      drain/close                                       │    │
  │   │  - exits on quit                                       │    │
  │   └────────────────────────────────────────────────────────┘    │
  │                                                                  │
  │   ┌────────────────────────────────────────────────────────┐    │
  │   │ jack RT thread (NOT a Go goroutine; SCHED_FIFO,        │    │
  │   │  owned by jackd, runs voicego_jack_process every       │    │
  │   │  period — ~21 ms at p=1024@48k):                       │    │
  │   │    out_L = jack_port_get_buffer(port_L, nframes)       │    │
  │   │    out_R = jack_port_get_buffer(port_R, nframes)       │    │
  │   │    got = jack_ringbuffer_read(rb, interleaved, want)   │    │
  │   │    deinterleave into out_L / out_R                     │    │
  │   │    zero-pad on underrun; atomic_inc(consumed)          │    │
  │   │    atomic_add(underrun_counter, 1) if got < want       │    │
  │   │  NO Go runtime entry. NO allocation. NO mutex.         │    │
  │   └────────────────────────────────────────────────────────┘    │
  └──────────────────────────────────────────────────────────────────┘
```

Goroutine count from voicego's perspective: **1 writer per Sink**. The
jackd RT thread is documented but not counted in the Go inventory — we
don't own it.

### 4.3 Why the process callback is pure C

PHASE2_AUDIO_NOTES §2.2 is the authority. Verbatim summary: the callback
runs on a SCHED_FIFO RT thread with a sub-millisecond deadline (at p=64@48k;
~21 ms at the owner's p=1024@48k). Re-entering the Go runtime from this
thread risks GC assist, stack growth, or scheduler decisions — any of
which blows the period budget and produces an audible XRUN.

Therefore: `voicego_jack_process` is defined in the cgo preamble, touches
only:

- `jack_port_get_buffer(port, nframes)` (returns a stable pointer for
  the duration of the callback).
- `jack_ringbuffer_read(rb, dst, want)` (lock-free SPSC, no syscall).
- `memset` for underrun silence.
- `atomic_fetch_add` on a `consumed` counter and an `underrun` counter.

That's it. No callbacks to Go, no mutex, no malloc.

### 4.4 Sample-rate handling — DECISION

**DECISION (architect):** Resample **in the sink writer goroutine using
libsamplerate** (`SRC_SINC_FASTEST`).

Why (PHASE2_AUDIO_NOTES §2.6 options (a)/(b)/(c)):

- (a) JACK does not resample, period (§2.6). Pushing 22050 Hz samples to
  a 48 kHz port = chipmunks. Not an option.
- (b) pure-Go FIR: possible but reinvents a battle-tested C library;
  also slower per-sample than `SRC_SINC_FASTEST`'s SIMD-optimised
  inner loop.
- (c) pw-jack auto-SRC: only works under pipewire-jack. Owner is on
  native JACK2 (verified 2026-05-24 in voicego/CLAUDE.md).

`SRC_SINC_FASTEST`:

- Group delay ~10-20 samples (~0.4 ms at 48 kHz). Well inside SPEC §13's
  30 ms budget.
- ~50 µs per 1024-sample chunk on modern hardware (PHASE2_AUDIO_NOTES §2.6).
- Deterministic, dependency-stable for >15 years.

Engine-side pre-resampling (alternative) is Phase 3 — would let espeak
emit 48 kHz directly via `espeak_SetParameter(espeakRATE, ...)` if espeak
exposed that knob, which it doesn't cleanly. Better to keep engines emitting
their native rate (22050 for espeak, 22050 or 16000 for piper) and let
the sink decide what to do based on `AchievedParams.SampleRate`.

> **DECISION (architect):** SRC happens BEFORE the ringbuffer, on the Go
> writer goroutine. NOT in the C process callback (would require malloc).
> NOT before fan-out to multiple sinks (we don't have multiple sinks per
> request yet). Owner: confirm.

### 4.5 Mono → stereo

espeak is mono. JACK2 in owner's config has stereo `system:playback_1/2`.
The writer goroutine fans out at SRC time:

```
// SRC reads mono float32; we duplicate into interleaved stereo float32.
srcOutMono := writer.srcBuf      // libsamplerate output
for i, v := range srcOutMono {
    writer.stereoBuf[2*i]   = v
    writer.stereoBuf[2*i+1] = v
}
jack_ringbuffer_write(rb, writer.stereoBuf, len(stereoBuf)*4)
```

> **DECISION (architect):** Duplicate, don't pan. Speech is voice;
> centring via L+R duplication is what every screen reader does.
> A future `[extra] pan = 0.0` knob is trivial to add. Owner: confirm
> hard-pin mono→both is OK for Phase 2.

### 4.6 Drain implementation

JACK has no per-stream drain. Per PHASE2_AUDIO_NOTES §2.1, the accepted
idiom is byte-counted wait + JACK-reported output latency wall-clock
sleep:

```
func (w *writer) drain(ctx context.Context) error {
    // 1. Wait until the C callback has consumed everything we wrote.
    for {
        consumed := atomic.LoadUint64(&w.consumedFrames)
        written  := atomic.LoadUint64(&w.writtenFrames)
        if consumed >= written {
            break
        }
        select {
        case <-time.After(time.Millisecond):
        case <-ctx.Done():
            // soft cancel: reset ringbuffer, give up tail audio
            C.jack_ringbuffer_reset(w.rb)
            atomic.StoreUint64(&w.writtenFrames, consumed)
            return ctx.Err()
        }
    }
    // 2. Sleep for the JACK-reported output latency (port to playback).
    //    Plus a small fudge (default 20 ms) to absorb jitter.
    var lat C.jack_latency_range_t
    C.jack_port_get_latency_range(w.portL, C.JackPlaybackLatency, &lat)
    latencyMs := int(lat.max) * 1000 / w.achievedRate
    fudgeMs := w.drainFudgeMs
    select {
    case <-time.After(time.Duration(latencyMs+fudgeMs) * time.Millisecond):
    case <-ctx.Done():
        return ctx.Err()
    }
    return nil
}
```

> **DECISION (architect):** Default `drain_fudge_ms = 20`. PHASE2_AUDIO_NOTES
> §2.1 says "correct to within one period"; at p=1024@48k = 21 ms, 20 ms
> fudge covers it. Operator-tunable. Document as approximate; this is the
> best JACK lets us do.

### 4.7 Underflow handling

The C process callback cannot `slog`. Per PHASE2_AUDIO_NOTES §2.2 the
callback does `atomic_fetch_add(&ctx->underruns, 1)`. The Go writer
goroutine (or a dedicated monitor goroutine, see §6) drains this counter
every second:

```
func (w *writer) monitor(ctx context.Context) {
    t := time.NewTicker(time.Second)
    defer t.Stop()
    for {
        select {
        case <-t.C:
            n := atomic.SwapUint64(&w.underruns, 0)
            if n > 0 {
                w.log.Warn("jack underrun", "count", n)
            }
        case <-ctx.Done():
            return
        }
    }
}
```

> **DECISION (architect):** The monitor is a SECOND goroutine per Sink
> (counted in §6). Cheap, isolated, easy to stop. Alternative — fold into
> the writer's select — adds an extra ticker case that fires even when
> the writer is busy. Owner: confirm.

### 4.8 Client lifecycle

Per PHASE2_AUDIO_NOTES §2.4 we have a choice. **DECISION (architect): one
`jack_client_t` per opened Sink.** Phase 2 only ever opens one Sink per
output module (dispatcher's sinkCache pins one Sink per module), so
"one per Sink" and "one per daemon" are operationally identical right
now. We pick "per Sink" because it composes correctly if Phase 3+ ever
needs two distinct JACK clients (e.g. for monitoring port routing).

Client name: `cfg.Extra["client_name"]`, default `"voicego"`. PHASE2_AUDIO_NOTES
§2.4 recommends a random suffix to avoid name collisions — we do that
via `jack_client_open(name, JackUseExactName, &status)` falling back to
`name + "-" + first8(uuid)` if the first call returns `JackNameNotUnique`.

### 4.9 Port routing

Two output ports per Sink, registered as `out_1` and `out_2`. Per
PHASE2_AUDIO_NOTES §2.4 the operator wires them in `qjackctl` etc., but
we auto-connect by default:

```
cfg.Extra["ports"] = ["system:playback_1", "system:playback_2"]
                     // default; operator can override
```

Open sequence calls `jack_connect(client, "voicego:out_1", ports[0])`,
ditto `out_2`. Failure logs at WARN and proceeds — the operator can wire
manually.

### 4.10 ctx-cancellable Write

Per PHASE2_AUDIO_NOTES §2.7: writer tries `jack_ringbuffer_write_space`;
if insufficient, sleeps `period/sample_rate` (~21 ms at owner's setup),
selecting on `ctx.Done()`. No eventfd needed — JACK has no blocking
write that requires interrupting a C call.

```
func (w *writer) writeStereo(ctx context.Context, stereo []byte) error {
    for off := 0; off < len(stereo); {
        free := int(C.jack_ringbuffer_write_space(w.rb))
        if free == 0 {
            select {
            case <-time.After(w.periodSleep):
                continue
            case <-ctx.Done():
                return ctx.Err()
            }
        }
        n := min(free, len(stereo)-off)
        C.jack_ringbuffer_write(w.rb, (*C.char)(&stereo[off]), C.size_t(n))
        off += n
        atomic.AddUint64(&w.writtenFrames, uint64(n)/uint64(w.bytesPerFrame))
    }
    return nil
}
```

### 4.11 C surface referenced

Names + headers (`/usr/include/jack/*.h` on Debian 13):

| Function / type | Header | Use |
|---|---|---|
| `jack_client_open(name, opts, status)` | jack/jack.h | Sink.Open |
| `jack_client_close(client)` | jack/jack.h | Sink.Close |
| `jack_set_process_callback(client, fn, arg)` | jack/jack.h | Once, in Sink.Open |
| `jack_set_xrun_callback(client, fn, arg)` | jack/jack.h | Once, in Sink.Open — counter inc |
| `jack_port_register(client, name, type, flags, buf_size)` | jack/jack.h | x2 stereo ports |
| `jack_port_get_buffer(port, nframes)` | jack/jack.h | Inside RT callback only |
| `jack_port_get_latency_range(port, mode, range)` | jack/jack.h | Drain wall-clock |
| `jack_activate(client)` / `jack_deactivate(client)` | jack/jack.h | Lifecycle |
| `jack_connect(client, src, dst)` | jack/jack.h | Auto-routing |
| `jack_get_sample_rate(client)` | jack/jack.h | AchievedParams.SampleRate |
| `jack_get_buffer_size(client)` | jack/jack.h | AchievedParams.PeriodFrames |
| `jack_ringbuffer_create(sz)` / `_free` | jack/ringbuffer.h | SPSC buffer |
| `jack_ringbuffer_write(rb, src, n)` | jack/ringbuffer.h | Go writer |
| `jack_ringbuffer_read(rb, dst, n)` | jack/ringbuffer.h | C callback |
| `jack_ringbuffer_write_space(rb)` | jack/ringbuffer.h | Go writer flow control |
| `jack_ringbuffer_reset(rb)` | jack/ringbuffer.h | Drain ctx-cancel only (§2.7) |
| `src_new(converter, channels, error)` | samplerate.h | libsamplerate setup |
| `src_process(state, data)` | samplerate.h | per chunk |
| `src_delete(state)` | samplerate.h | Sink.Close |
| `SRC_DATA` struct | samplerate.h | input/output buffer pointers |

Docs: <https://jackaudio.org/api/> and <https://libsndfile.github.io/libsamplerate/>.

### 4.12 Vendored CGO layout

```
plugins/output/jack2/
  jack.go                  // public Plugin + Sink, init() registers
  factory.go               // Plugin.Open builds Sink
  config.go                // typed parse of Extra
  writer.go                // writer + monitor goroutines
  drain.go                 // Drain implementation
  src.go                   // libsamplerate wrapper (CGO)
  internal/
    cjack/
      cjack.go             // import "C", #cgo pkg-config: jack
      process.c            // voicego_jack_process (pure C; no Go calls)
      process.h
```

`#cgo pkg-config: jack samplerate`.

Debian 13: `libjack-jackd2-dev`, `libjack-jackd2-0`, `libsamplerate0-dev`,
`libsamplerate0` — verify on engineer's first build per PHASE2_AUDIO_NOTES §3.2.

### 4.13 Latency budget (SPEC §13)

Owner's jackd: `-r 48000 -p 1024 -n 3` → 1024 frames per period × 3 periods
× 1/48000 s = 64 ms total round-trip. voicego adds:

- SRC: ~0.5 ms group delay.
- Ringbuffer: ≤ 1 period of buffering (we keep it small — see §7).
- First chunk reaches `system:playback_*` within one JACK period after
  it lands in the ringbuffer = ≤21 ms.

End-to-end first-chunk latency from `Synth` returning the first PCM:
**SRC (~0.5 ms) + ringbuffer wait (worst case ~21 ms) + jack output
latency (~21 ms × number of periods queued at this instant) ≈ 25–50 ms**
depending on jackd's phase. The 30 ms p99 target from SPEC §13 is hit
when the JACK callback is currently in the first half of its period;
the design hits the target under typical conditions but explicitly
**depends on jackd being configured with a small period**. If owner's
1024-frame period proves too high for 30 ms p99, the operator tunable
(jackd `-p` flag) is the lever, not anything in voicego.

---

## 5. Resampling Responsibility — DECISION

**DECISION (architect):** **Sink-side resampling for Phase 2.**

| Path | Resampler | Cost | Quality |
|---|---|---|---|
| espeak (22050) → ALSA (48000 via dmix `plug`) | ALSA `plug` plugin (backend) | ~negligible (in alsa-lib path) | Adequate for speech; same as upstream speech-dispatcher uses on dmix |
| espeak (22050) → JACK (48000) | libsamplerate `SRC_SINC_FASTEST` (in sink writer) | ~50 µs per chunk + ~0.5 ms group delay | High; deterministic |

Engine-side pre-resampling is **Phase 3**. Reasons not to do it in Phase 2:

- Couples engines to sink rates. espeak doesn't expose a clean rate-change
  knob, so we'd resample inside the espeak plugin anyway → same code, just
  in the wrong layer.
- Forces the engine to know about all candidate sinks before emitting. Today
  the dispatcher picks the sink AFTER the engine emits.
- Burns the SPEC §13 budget if mis-routed: a chunk pre-resampled to 48 kHz
  for JACK, then routed to a 44.1 kHz ALSA device, would re-resample.

For Phase 3 we revisit by examining the logged `AchievedParams.SampleRate`
distribution from production traffic — if 100% of sinks are 48 kHz, engine-
side pre-resample becomes a free win.

---

## 6. Goroutine Inventory — Phase 2 add-on to DESIGN_PHASE1 §11

| # | Goroutine | Spawned by | Count | Stop signal | Observation point |
|---|---|---|---|---|---|
| 1 | espeak serializer | engineImpl.Init | 1 (per process, only one espeak engine) | `Close` closes quitCh | `for { select { case cmd := <-cmdCh: ... case <-quit: ... } }` |
| 2 | espeak per-request consumer | engineImpl.Synthesize | 1 per active Synthesize call | (a) eos signal from C callback (ringbuffer empty + atomic_eos=1); (b) ctx.Done | `for { ringbuffer drain + select on timer / ctx } }` |
| 3 | espeak per-request watchdog | engineImpl.Synthesize | 1 per active Synthesize call | (a) serializer signals "done" via internal chan; (b) ctx.Done → calls `espeak_Cancel` then exits | `select { case <-done: case <-ctx.Done(): C.espeak_Cancel() }` |
| 4 | ALSA writer | alsa.Plugin.Open | 1 per opened ALSA Sink | quit chan closed by Sink.Close | `for { select { case cmd := <-cmdCh: ... case <-quit: ... } }` (`runtime.LockOSThread`-ed) |
| 5 | JACK writer | jack.Plugin.Open | 1 per opened JACK Sink | quit chan closed by Sink.Close | `for { select { case cmd := <-cmdCh: ... case <-quit: ... } }` |
| 6 | JACK underrun monitor | jack.Plugin.Open | 1 per opened JACK Sink | sink-ctx cancel propagated via second internal ctx tied to Sink lifetime | `for { select { case <-ticker.C: drain underrun counter; case <-ctx.Done() } }` |
| — | jackd RT thread (process callback) | jackd | 1 (not Go-owned) | jack_deactivate | N/A — we do NOT count this in the Go goroutine inventory; documented for completeness |
| — | espeak's internal worker thread | libespeak | 1 (not Go-owned) | espeak_Terminate | N/A — same. |

Steady-state Phase 2 goroutine total (one client streaming via JACK):

`Phase 1 baseline (~6) + 1 (espeak serializer) + 1 (consumer) + 1
(watchdog) + 1 (jack writer) + 1 (jack monitor) = ~11`.

Every goroutine has a documented spawner, owner, stop signal, and
observation point. CLAUDE.md "no naked goroutines" satisfied.

---

## 7. Allocation Strategy on the per-SPEAK Hot Path

DESIGN_PHASE1 §12 set the rule: zero allocations per request on the hot
path. Phase 2 brings real engines and real sinks, so the table grows:

| Artifact | Strategy | Where |
|---|---|---|
| espeak per-request `[]byte` chunk buffer | `sync.Pool[*[]byte]` keyed on engineImpl; acquired in `Synthesize`, released when consumer goroutine returns. Sized to ringbuffer cap (default 8 KiB). | `plugins/speech/espeak/consumer.go` |
| espeak per-request C ringbuffer | Allocated once per Synthesize (small, ~8 KiB + struct header). Engineer measures: if escape-to-C-heap is the dominant alloc cost, fall back to a Go `[]byte` slab with a C pointer view. Phase 2 starts with per-request `C.malloc` + defer `C.free`; benches in §8.3 confirm acceptable. | `plugins/speech/espeak/internal/cespeak/ringbuffer.c` |
| espeak per-request `cgo.Handle` | One alloc per Synthesize (Go runtime managed); `Delete()` in consumer's defer. Unavoidable; cost ~30 ns. | `plugins/speech/espeak/serializer.go` |
| ALSA writer command buffers | `sync.Pool[*writeCmd]` per Sink. cmd contains `pcm []byte` slice header (no copy), `doneCh chan error` (acquired from a second pool). | `plugins/output/alsa/writer.go` |
| ALSA silence-pad buffer | Single preallocated `[]byte` per Sink, sized to `drain_pad_ms * achievedRate / 1000 * bytesPerFrame`. Reused across drains. | `plugins/output/alsa/drain.go` |
| ALSA poll fd slice | Preallocated at Open, sized to `snd_pcm_poll_descriptors_count(pcm) + 1` (the +1 is eventfd). Never resized. | `plugins/output/alsa/writer.go` |
| JACK SRC input buffer | Preallocated at Open, sized to "one full request chunk" (8 KiB S16LE mono = 4 K samples). | `plugins/output/jack2/src.go` |
| JACK SRC output buffer (mono float32) | Preallocated; size = SRC input * (achievedRate / engineRate) + safety margin. | `plugins/output/jack2/src.go` |
| JACK stereo interleave buffer | Preallocated; size = 2 * SRC output. | `plugins/output/jack2/writer.go` |
| JACK ringbuffer | Allocated once at Open via `jack_ringbuffer_create(sz)`. `sz` = `2 * achievedPeriodFrames * 2 channels * 4 bytes/sample` (default ~16 KiB at p=1024@48k stereo float). Never resized. | `plugins/output/jack2/factory.go` |
| AudioChunk struct (per chunk) | Stack-only (3 fields); never heap-escapes if the consumer's select on `out` receives by value. Bench-verified in §8. | engine/dispatcher/sink |

`sync.Pool` candidates **confirmed in Phase 2** (not deferred):

- espeak chunk-buffer pool — verified by `BenchmarkEspeakFirstChunk` showing
  0 allocs/op after the pool lands.
- ALSA writeCmd pool — verified by `BenchmarkAlsaWriteLatency` showing
  0 allocs/op steady-state.

Pools deferred until bench shows need:

- JACK writer cmd pool (only one writer per Sink; Go channel buffer
  amortises the cost; bench first).

---

## 8. Test Plan

CI never touches real audio hardware. Real-hardware validation is the
engineer's responsibility on the owner's box pre-merge.

### 8.1 Unit tests (with mocks/fakes)

| Package | Test | Mocks |
|---|---|---|
| `plugins/speech/espeak` | Cache LRU: cap=2, insert A B C → A evicted; touch B; insert D → A,C are gone (B,D remain). | None — pure Go. |
| `plugins/speech/espeak` | Normalize: SSIP 50 → espeak rate ≈ 265 wpm (table-driven). | None. |
| `plugins/speech/espeak` | Capabilities returns exactly the §2.3 struct. | None. |
| `plugins/speech/espeak` | Synthesize end-to-end via a **stub C ringbuffer producer** that we link as a `//go:build espeak_stub` tag — replaces `voicego_espeak_callback` with a fixture that emits N bytes of canned PCM. No actual `libespeak` needed in CI. | `_test.go` build tag + stub.c |
| `plugins/speech/espeak` | Cancel mid-stream: Synthesize, sleep half the expected duration, cancel ctx → consumer goroutine exits within 10 ms, out-chan closed. | Stub. |
| `plugins/output/alsa` | Plugin.Open with missing `device` → `ErrDeviceMissing`. | None. |
| `plugins/output/alsa` | AchievedParams populated from a **fake `snd_pcm_t` impl** in a `//go:build alsa_stub` C shim. Asserts achieved fields equal what fake returned. | C stub |
| `plugins/output/alsa` | Write → cancel during -EAGAIN simulated by stub → ctx error returned within 5 ms. | C stub |
| `plugins/output/alsa` | Drain busy-poll loop terminates when `avail >= buffer`. | C stub |
| `plugins/output/alsa` | recover: -EPIPE → prepare called; -ESTRPIPE → resume called; -EBADFD → fatal. | C stub |
| `plugins/output/jack2` | Plugin.Open with no jackd reachable → error. (Phase 2: stubbed via `jack_client_open` returning NULL in `//go:build jack_stub`.) | C stub |
| `plugins/output/jack2` | SRC math: 22050 → 48000, input N frames produces ~N*48000/22050 frames within ±1. | None (libsamplerate is deterministic; pin a tone fixture). |
| `plugins/output/jack2` | Mono → stereo duplication: byte i and byte i+4 of stereo output equal byte i of mono input (per sample). | None. |
| `plugins/output/jack2` | Drain wall-clock sleep returns within `latency_ms + fudge_ms + 5 ms` slack. | Stub: jack_port_get_latency_range returns canned value. |
| `internal/sink` | AchievedParams round-trip: null sink returns requested params verbatim. | None. |
| `internal/dispatch` | sinkCache logs at INFO when achieved rate matches, at WARN when differs. Asserts via `slog.Handler` recorder. | None. |

### 8.2 Race tests (`go test -race ./...`)

Must pass with `-race`:

- `plugins/speech/espeak`: parallel Synthesize from N goroutines onto the
  same engine; asserts the serializer mutex actually serialises (counter
  on entry/exit asserts never > 1 concurrent inside the critical section).
  Stub callback used.
- `plugins/output/alsa`: parallel Write from N goroutines onto the same
  Sink; asserts each chunk lands once and in send order (cmdCh order is
  Go's chan order).
- `plugins/output/jack2`: parallel Write into the ringbuffer (writer
  goroutine drains); asserts no concurrent writers (the Go writer is
  the SPSC producer; cmdCh fan-in ensures one goroutine talks to
  `jack_ringbuffer_write` at a time).
- AchievedParams contract: parallel `Plugin.Open` for the same module on
  the dispatcher's sinkCache asserts a single backend Open (superseded by the open state machine, see docs/ARCHITECTURE_V2.md "Sink lifecycle").

### 8.3 Benchmarks (`go test -bench=. -benchmem`)

Target: SPEC §13 first-chunk ≤ 30 ms p99; zero allocs per chunk on hot
path (DESIGN_PHASE1 §12).

| Bench | Target | Method |
|---|---|---|
| `BenchmarkEspeakFirstChunk` | ≤ 5 ms/op after warm cache; 0 allocs/op after first call | Stub libespeak; measures plugin overhead only (cache + cgo crossing + ringbuffer setup + consumer goroutine startup). |
| `BenchmarkEspeakSteadyChunk` | < 100 µs/op for a fully cached subsequent chunk; 0 allocs/op | Stub. |
| `BenchmarkAlsaWriteLatency` | ≤ 100 µs/op for a full period of S16LE mono; 0 allocs/op | Stub `snd_pcm_writei` returning `frames` immediately. |
| `BenchmarkAlsaDrain` | ≤ `drain_pad_ms + 5` ms/op | Stub `snd_pcm_avail` returning `buffer` immediately. |
| `BenchmarkJackProcessCallback` | ≤ 10 µs per `nframes=1024` invocation | C harness invoked via `cgo` test that calls `voicego_jack_process` directly with a prefilled ringbuffer. **No Go goroutine in the loop** — measures pure C path. |
| `BenchmarkJackWriteLatency` | ≤ 100 µs/op (incl. SRC); 0 allocs/op after pools warm | Stub jack_ringbuffer with infinite space. |
| `BenchmarkResample22050To48000` | ≤ 60 µs per 1024-sample chunk | Direct libsamplerate call; sanity baseline. |

`BenchmarkJackProcessCallback` is the only bench that genuinely needs C
test harness machinery; Go's `testing` framework supports it via a
`_test.go` that imports "C" and calls the C function directly. If the
harness proves too awkward, fallback is to embed timing inside the
C process callback itself (`clock_gettime(CLOCK_MONOTONIC)`) and dump
counters via the underrun-counter mechanism. Acceptable Phase 2 outcome
either way.

### 8.4 Integration test (Phase 2 acceptance gate)

End-to-end test against **real libespeak + null sink** (libespeak is
small enough to run in CI containers; null sink keeps audio out of CI):

- Build with no `_stub` tags; link real espeak.
- Start daemon, connect SSIP client, SPEAK "hello world", assert:
  - Sink Open log line includes `achieved_rate=22050 backend_resample=false`.
  - SSIP `BEGIN` arrives within 50 ms of SPEAK end.
  - SSIP `END` arrives within (utterance duration + 100 ms).
  - No goroutine leak (`runtime.NumGoroutine` returns to baseline
    after Shutdown).
- Cancel mid-stream: assert espeak_Cancel was invoked (visible via a
  cgo-export hook on the watchdog path that increments a counter).

Real-audio validation against the owner's hardware is a manual
checklist the engineer runs post-merge on owner's box:

1. JACK sink default config; SPEAK; aural verify no chipmunks (SRC working).
2. ALSA sink with `device="aduplex"`; SPEAK; aural verify clean playback.
3. SPEAK long text + CANCEL; aural verify clean truncation (no clicks).
4. Two parallel SSIP connections; aural verify they serialise via espeak
   serializer (one at a time, in submission order).
5. `pacat` (or `jack_lsp -c`) confirms voicego's JACK ports are connected
   to `system:playback_*`.
6. Underrun counter stays 0 over 60 s of continuous SPEAK.

### 8.5 Vulnerability scan

`govulncheck ./...` runs against the whole tree including Phase 2 CGO
plugins. CGO does not currently break govulncheck on Debian 13.

### 8.6 Coverage targets

- Phase 2 acceptance: ≥ 70% line coverage on each new plugin package
  (`plugins/speech/espeak`, `plugins/output/alsa`, `plugins/output/jack2`),
  using the stub-mode tests to exercise non-trivial branches without
  real hardware.

---

## 9. Build Prerequisites

### 9.1 Debian 13 packages (build host)

| Package | Purpose | Verify on first build |
|---|---|---|
| `libespeak-dev` | espeak headers + .pc | Owner confirmed runtime present; check `pkg-config --exists espeak`. |
| `libasound2-dev` | ALSA headers + .pc | Standard, present. |
| `libjack-jackd2-dev` | JACK2 headers + .pc | Owner runs JACK2, present. |
| `libsamplerate0-dev` | SRC headers + .pc | Verify package name post-t64 transition. |
| `pkg-config` | cgo discovery | Standard. |

PHASE2_AUDIO_NOTES §3.2 flags the t64 (time_t transition) renaming risk for
the runtime packages; engineer must `apt-cache search` to confirm exact
runtime package names on the build host.

### 9.2 pkg-config integration

Per PHASE2_AUDIO_NOTES §3.3, each plugin keeps its `pkg-config` directive
local — never combine across plugins:

```
// plugins/speech/espeak/internal/cespeak/cespeak.go
// #cgo pkg-config: espeak
// #include <espeak/speak_lib.h>
import "C"

// plugins/output/alsa/internal/calsa/calsa.go
// #cgo pkg-config: alsa
// #include <alsa/asoundlib.h>
import "C"

// plugins/output/jack2/internal/cjack/cjack.go
// #cgo pkg-config: jack samplerate
// #include <jack/jack.h>
// #include <jack/ringbuffer.h>
// #include <samplerate.h>
import "C"
```

`CGO_ENABLED=1` mandatory; the build script in `cmd/voicegod/` must set
it explicitly per PHASE2_AUDIO_NOTES §3.3.

### 9.3 CLAUDE.md "No CGO unless explicitly justified" boilerplate

Each plugin's package doc comment includes the required justification
comment, per project CLAUDE.md:

```
// Package espeak binds voicego to libespeak via CGO.
// CGO justification: vanilla espeak's C library is the only Linux TTS
// implementation that exposes SSML, espeak voices, and the per-chunk
// callback API we need. No pure-Go replacement exists for its phoneme
// engine. See PHASE2_AUDIO_NOTES.md §1.8 and project CLAUDE.md.
```

Same pattern for `alsa` and `jack2` referencing PHASE2_AUDIO_NOTES §3.1.

---

## 10. Phasing — Phase 2 sub-steps

Order chosen to unblock highest-risk work first while keeping every
sub-phase independently shippable:

### Phase 2A — Contract amendment + ALSA sink

**Why first:** the contract change touches the Phase 1 spine (sink
interface, null sink, dispatcher cache). Land it as one atomic commit
WITH the ALSA sink so we exercise the new `AchievedParams` path with
real backend negotiation immediately. ALSA is the simpler of the two
CGO sinks (no RT thread, no SRC, no ringbuffer in the audio fast
path); validating the new contract against ALSA first reduces risk.

Outputs:

- `internal/sink/plugin.go` — new `Plugin.Open` signature + `AchievedParams`.
- `internal/dispatch/sink.go` — store and log AchievedParams.
- `plugins/output/null/null.go` — updated signature.
- All affected tests — updated.
- `plugins/output/alsa/` — full CGO sink.
- ALSA stub C shim + unit tests under stub tag.
- Integration test (Phase 1 spine + null engine + ALSA sink against
  the stub) — proves end-to-end with the new contract.

Blocks: Phase 2B and Phase 2C both depend on the new contract.

### Phase 2B — JACK2 sink + libsamplerate

**Why second:** JACK is the latency tier (SPEC §13) but it carries the
RT-thread risk + the SRC decision. Doing it before espeak means we can
test it against the null engine (which can be configured to emit synthetic
22050 Hz tone PCM at 1 ms cadence) — that isolates JACK sink behaviour
from engine bugs.

Outputs:

- `plugins/output/jack2/` — full CGO sink, pure-C process callback,
  libsamplerate SRC.
- JACK stub C shim + unit tests under stub tag.
- `BenchmarkJackProcessCallback` C harness.
- Real-hardware acceptance test on owner's box.

Blocks: nothing in Phase 2 (espeak doesn't depend on JACK). Real-audio
validation of espeak in Phase 2C is easier once JACK works.

### Phase 2C — espeak engine

**Why last:** espeak is conceptually independent of the sinks but
benefits from having a working sink to play into during bring-up.
Also the highest-volume CGO surface (~20 functions) so we want the
sink experience to inform CGO patterns first.

Outputs:

- `plugins/speech/espeak/` — full CGO engine, serializer, voice cache,
  per-request consumer, watchdog.
- espeak stub C shim + unit tests under stub tag.
- Integration test (Phase 1 spine + espeak engine + ALSA sink + JACK
  sink) — full Phase 2 stack.
- Real-hardware acceptance checklist (§8.4).

Blocks: nothing further in Phase 2.

### Sequencing summary

```
Phase 2A ──┬──► Phase 2B
           └──► Phase 2C
```

Phase 2B and 2C are independent after 2A and can be done in either order
or in parallel by different engineers. Recommended serial order: 2A → 2B
→ 2C because 2C's real-hardware acceptance benefits from JACK already
working.

---

## 11. SPEC concerns

After Phase 2 lands, the following SPEC.md / CLAUDE.md text needs an
update — non-blocking, owner-edits:

- **SPEC.md §9.1** says ALSA is "Always loaded as a safety fallback even
  when not the default sink." Reframe as **"compatibility tier"** to match
  the verified audio stack note in voicego/CLAUDE.md (2026-05-24). The
  "always loaded" wording suggests low-latency parity; in reality it's
  the 50–150 ms tier and SPEC §13's 30 ms target is the JACK path only.
  Suggested rewrite: "Always available as compatibility tier; 50–150 ms
  expected latency through dmix/aloop bridge. JACK is the latency tier
  per §9.2."
- **SPEC.md §9.2** says "Owner's setup: JACK2 over ALSA dmix". This is
  superseded by the 2026-05-24 verified setup: jackd owns `hw:1`
  exclusively; ALSA-only clients reach jackd via snd-aloop, not dmix-on-
  top-of-JACK. Suggested rewrite: "Owner's setup: jackd holds hw:1
  exclusively (-dalsa -dhw:1); ALSA clients reach jackd through a
  snd-aloop bridge (`aduplex` plug → `Loopback,0,0` → `alsa_in` → JACK).
  voicego's JACK sink connects directly via libjack."
- **voicego/CLAUDE.md** "Backends" section still references `internal/synth/espeak_cgo`
  which is from the old (pre-Phase-1) tree. After Phase 2C lands, update
  to reference `plugins/speech/espeak`.
- **SPEC.md §4.2** sink contract — silent on `Drain` and `AchievedParams`.
  Both land in DESIGN_PHASE1/PHASE2; SPEC should explicitly enumerate
  the full Sink contract for v2 wire-protocol stability. Soft note only.

---

## 12. Owner Decisions Captured Unilaterally by Architect

For owner review before Phase 2 implementation:

1. **§1.2** `AchievedParams` is a value type returned from `Open`, not a
   method on `Sink`.
2. **§2.4** espeak `buflen` = 200 ms (espeak's native default; lower
   values fragment phonemes; first-chunk latency is independent of
   buflen because callback fires multiple times per Synth).
3. **§2.6** espeak callback bridge uses a **pure-C SPSC ringbuffer +
   Go consumer**, not a `//export`'d Go callback driven by `cgo.Handle`.
4. **§2.7** espeak's voice-cache mutex IS the engine's serializer mutex
   (one lock, not two).
5. **§2.8** `espeak_Cancel` is called from a per-request **watchdog
   goroutine**, not from the consumer or the triple worker.
6. **§3.3** ALSA cancellation is **non-blocking handle + poll fds +
   eventfd** (PHASE2_AUDIO_NOTES §1.6 option a). Other two options
   explicitly rejected.
7. **§3.6** ALSA `drain_pad_ms` default = 50.
8. **§4.4** JACK sample-rate conversion via **libsamplerate
   `SRC_SINC_FASTEST` in the sink writer goroutine**. Engine-side
   pre-resampling deferred to Phase 3.
9. **§4.5** JACK mono → stereo via L+R duplication (no panning knob).
10. **§4.6** JACK `drain_fudge_ms` default = 20.
11. **§4.7** JACK underrun counter drained by a **separate monitor
    goroutine** per Sink, not folded into the writer.
12. **§4.8** JACK uses **one client per opened Sink**, not one per
    daemon (operationally equivalent today, composes better tomorrow).
13. **§5** Resampling is sink-side for Phase 2; engine-side
    pre-resampling deferred to Phase 3.
14. **§7** `sync.Pool` for espeak chunk buffers and ALSA writeCmds
    is in Phase 2 baseline (not deferred). JACK writer cmd pool
    deferred until bench shows need.
15. **§10** Sub-phase ordering: 2A (contract + ALSA) → 2B (JACK) → 2C
    (espeak). 2B and 2C are independent post-2A.

---

## Appendix A — Cross-references

| Source | Sections referenced |
|---|---|
| SPEC.md | §4.1 (engine contract), §4.2 (sink contract), §6.1 (voice LRU), §6.2 (preload), §6.3 (sharing model), §7.3 (per-engine TOML), §8.1 (espeak), §9.1 (ALSA), §9.2 (JACK), §13 (perf targets) |
| DESIGN_PHASE1.md | §0 (spine), §2.1 (Engine interface), §2.2 (Sink interface), §3 (AudioChunk format), §7 (dispatch), §8 (voice cache), §11 (goroutine inventory), §12 (allocation strategy) |
| PHASE2_AUDIO_NOTES.md | §1.1 (hw_params), §1.2 (alsa concurrency), §1.3 (drain workaround), §1.4 (error recovery), §1.5 (device selection), §1.6 (ctx-cancel), §1.7 (CGO landmines), §1.8 (CGO bindings), §2.1 (jack drain), §2.2 (RT thread), §2.3 (ringbuffer SPSC), §2.4 (client lifecycle), §2.5 (jack-on-dmix), §2.6 (SRC), §2.7 (jack ctx-cancel), §3.1 (raw CGO), §3.2 (Debian packages), §3.3 (pkg-config), §3.4 (pw-jack), §4.1 (single writer + AchievedParams), §4.2 (mental model) |
| voicego/CLAUDE.md (2026-05-24) | "Audio output (verified)" section — owner's real stack supersedes SPEC §9.2 wording |
| refs/speech-dispatcher/src/audio/alsa.c | lines 94-153 (recovery), 165-185 (open), 167 (NONBLOCK), 290-354 (wait_for_poll), 460-570 (hw_params), 503 (rate_near), 539-558 (period/buffer readback), 573-699 (feed loop), 676 (drop), 747-749 (Pulse/dmix drain workaround) |
