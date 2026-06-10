# voicego — Phase 1 Design

> Status: DRAFT for owner review. No code lands until this is signed off.
> Design document, 2026-05-24.
> Authority: voicego/SPEC.md v1 + voicego/AUDIT.md (2026-05-24) + project CLAUDE.md.
> Scope: foundational contracts and the spine. CGO engines, sink internals, piper,
> SSIP LIST wire format, and metrics endpoint are explicitly Phase 2+.

## 0. Spine — one paragraph

A client connects to the UNIX socket. The server accepts it, spawns one **session
goroutine** that owns the connection's read loop and one **writer goroutine**
that owns ordered SSIP replies. The session parses an SSIP command via the
verb-agnostic `internal/ssip` reader, materialises a `SynthRequest`, and hands
it to the **dispatcher**. The dispatcher looks up — or lazily creates — the
goroutine for the `(client_id, engine, voice)` triple (SPEC §5.1). That triple
worker pops the highest-priority message from its bounded priority queue, asks
the **engine plugin** (looked up by name in the compile-time registry) to
`Synthesize(ctx, req)`, and receives a `<-chan AudioChunk`. The triple worker
copies chunks into the **sink** opened for the triple's `output_module`
(libasound/libjack in Phase 2, no-op in Phase 1 tests). Each chunk write
honours `ctx`; client disconnect or SSIP `CANCEL` cancels the request's ctx,
which cascades down to the engine's chunk producer and the sink writer. The
writer goroutine emits `BEGIN`/`END`/`INDEX_MARK`/`OK`/`ERR` SSIP events as
the triple worker reports them. Nothing is global; nothing is naked; every
goroutine has a documented owner and stop signal.

---

## 1. Goroutine Topology

```
                       ┌────────────────────────────────┐
                       │ main (cmd/voicegod)            │
                       │  - parses flags, loads config  │
                       │  - builds registry             │
                       │  - signal.NotifyContext        │
                       └──────────────┬─────────────────┘
                                      │ spawns 1
                                      ▼
                       ┌────────────────────────────────┐
                       │ server.Listener (1 goroutine)  │
                       │  Accept loop on UNIX socket    │
                       └──────────────┬─────────────────┘
                                      │ spawns 1 per accepted conn
                                      ▼
        ┌──────────────────────────────────────────────────────────┐
        │ session (N: one per client connection)                   │
        │  - owns net.Conn read side                               │
        │  - parses SSIP via internal/ssip.Reader                  │
        │  - assigns ClientID                                      │
        │  - spawns writer; spawns nothing else                    │
        └─────────────┬────────────────────────┬───────────────────┘
                      │ spawns 1               │ sends commands via chan
                      ▼                        ▼
        ┌──────────────────────┐   ┌──────────────────────────────┐
        │ writer (1 per sess.) │   │ dispatcher (shared, 1 total) │
        │ owns net.Conn write  │   │  routes SynthRequest to      │
        │ serialises replies   │   │  (client, engine, voice)     │
        │ stops on writeCh     │   │  triple workers via map+mu   │
        │ close (drains first) │   └────────────┬─────────────────┘
        └──────────────────────┘                │ spawns lazily, 1 per triple
                                                ▼
                          ┌──────────────────────────────────────────┐
                          │ triple worker (M: one per active triple) │
                          │  - reads from bounded priority queue     │
                          │  - calls engine.Synthesize(ctx, req)     │
                          │  - drains <-chan AudioChunk to sink      │
                          │  - emits SSIP events back to session     │
                          │  - exits after idle TTL                  │
                          └────────────┬─────────────────────────────┘
                                       │ uses (does NOT spawn)
                                       ▼
                          ┌──────────────────────────────────────────┐
                          │ engine plugin (in-proc, plugin-owned)    │
                          │  - may spawn its own goroutines INSIDE   │
                          │    Synthesize; MUST close out-chan and   │
                          │    return before the worker considers    │
                          │    the request done. Lifecycle is the    │
                          │    engine's responsibility.              │
                          └──────────────────────────────────────────┘

Background (not on hot path):
  - pprof HTTP server (1 goroutine, owned by main if pprof_addr set)
  - signal watcher (signal.NotifyContext, no explicit goroutine)
```

Goroutine count under steady-state: `1 (listener) + 2N (session + writer) +
M (triple workers) + 1 (dispatcher) + 1 (pprof) + engine-internal`. CLAUDE.md
says every spawn must have a documented lifecycle. The inventory in §11 below
covers each one with owner, stop signal, and observation point.

---

## 2. Public Types and Interfaces

> Package paths assume new layout: `voicego/internal/engine`, `voicego/internal/sink`,
> `voicego/internal/dispatch`, `voicego/internal/config`. Plugin
> implementations live under `voicego/plugins/speech/<name>` and
> `voicego/plugins/output/<name>` (see §4 for the rationale on `plugins/` over
> `modules/`).

### 2.1 `internal/engine` — speech-engine contract (SPEC §4.1)

```go
package engine

// Engine is the contract every speech plugin satisfies.
// Implementations live in voicego/plugins/speech/<name>.
// All methods MUST be safe for concurrent calls UNLESS Capabilities reports
// Reentrant=false, in which case the engine SHOULD serialise internally and
// the dispatcher MUST NOT assume parallelism within the same engine.
type Engine interface {
    // Name returns the unique engine identifier (e.g. "espeak", "piper").
    // Collisions are fatal at startup (SPEC §4.1, §7.4).
    Name() string

    // Init is called once after construction and before any Synthesize.
    // Engines that need expensive one-shot setup (espeak_Initialize,
    // onnxruntime session, etc.) do it here. Init MUST NOT spawn long-lived
    // goroutines; if it does, they must shut down in Close.
    Init(ctx context.Context) error

    // Close releases all engine-owned resources. Called once at shutdown.
    // After Close returns, no other method may be called.
    Close() error

    // Languages returns the BCP-47 language tags supported by the engine.
    Languages(ctx context.Context) ([]string, error)

    // Voices returns the voices available for the given language tag.
    // An empty lang means "all voices".
    Voices(ctx context.Context, lang string) ([]Voice, error)

    // ParamBounds returns the min/max for rate/pitch/volume.
    // Bounds come from the engine's config.toml [params.bounds] block
    // (SPEC §7.3) and are loaded by the plugin's factory.
    ParamBounds() ParamBounds

    // Normalize clamps OOB params and converts wire-shape ints to the
    // engine's internal numeric domain (SPEC §4.1, §7.5). Caller MUST pass
    // the returned SynthRequest to Synthesize, not the original.
    Normalize(req SynthRequest) SynthRequest

    // Capabilities describes engine-static behaviours the dispatcher needs.
    Capabilities() EngineCaps

    // Synthesize starts producing audio for req. Returns a receive-only
    // channel of AudioChunk that closes when synthesis is complete or
    // ctx is cancelled. The chunk channel MUST be drained or ctx MUST be
    // cancelled; otherwise the engine leaks goroutines. The first chunk
    // SHOULD arrive within 30 ms p99 (SPEC §13).
    Synthesize(ctx context.Context, req SynthRequest) (<-chan AudioChunk, error)
}

// PreloadingEngine is an optional capability for engines that benefit from
// loading voice data at server start (SPEC §6.2).
// Implemented by engines whose config marks voices with preload=true.
type PreloadingEngine interface {
    Engine
    // Preload loads the named voices into the engine's voice cache.
    // Called once during startup, after Init, before the dispatcher accepts work.
    Preload(ctx context.Context, voices []string) error
}

// EngineCaps describes static facts about an engine instance.
type EngineCaps struct {
    // SharingMode reports whether the engine shares voice data across
    // concurrent synth requests (SPEC §6.3).
    //   SharedModel       → one model in memory, per-request inference ctx (A)
    //   PerClientCopy     → engine cannot share, must clone state (B)
    SharingMode SharingMode

    // Reentrant reports whether multiple concurrent Synthesize calls
    // against this Engine instance are safe. Vanilla espeak (SPEC §8.1)
    // is NOT reentrant; piper (SPEC §8.2) is. When false, the dispatcher
    // still creates one triple worker per (client, engine, voice) but the
    // engine plugin itself serialises behind an internal queue.
    Reentrant bool

    // SampleRate / Channels / SampleFormat — fixed PCM characteristics
    // the engine emits. Used to validate the sink Open config.
    SampleRate   int
    Channels     int
    SampleFormat SampleFormat
}

// SharingMode — see EngineCaps.
type SharingMode uint8

const (
    SharingShared    SharingMode = iota // (A) per SPEC §6.3
    SharingPerClient                    // (B) fallback per SPEC §6.3
)

// SampleFormat enumerates the PCM encodings engines emit.
// Phase 1 supports S16LE and F32LE; extend in Phase 2 if engines need it.
type SampleFormat uint8

const (
    FormatS16LE SampleFormat = iota
    FormatF32LE
)

// SynthRequest is the engine-shape input to Synthesize. WireRequest →
// SynthRequest happens in the dispatcher via Engine.Normalize.
type SynthRequest struct {
    Text     string  // already de-SSML'd / escape-normalised by caller
    Voice    string  // engine-local voice name
    Language string  // BCP-47, may be empty if voice fully implies it
    Rate     float32 // post-Normalize: engine-native units
    Pitch    float32 // post-Normalize
    Volume   float32 // post-Normalize
    // Punctuation / Capitals omitted for Phase 1; add in Phase 2 when SSML
    // markup is handled. SPEC §4.1 does not enumerate them.
}

// Voice describes one selectable voice in an engine.
type Voice struct {
    Name     string
    Language string // BCP-47
    Variant  string // optional; "" if engine has no variant axis
    Gender   string // "male", "female", or "" if engine doesn't expose it
}

// ParamBounds carries per-parameter clamping ranges (SPEC §7.3).
// Engines load these from their config.toml; dispatcher uses them only
// for diagnostics — the actual clamp happens in Engine.Normalize.
type ParamBounds struct {
    Rate   Range
    Pitch  Range
    Volume Range
}

type Range struct {
    Min, Max float32
}

// AudioChunk is the unit the engine streams to the sink.
// Format (sample rate / channels / sample fmt) is FIXED at sink.Open time
// (see §3 below); chunks do NOT carry their format. PCM bytes are owned
// by the engine until the consumer returns from sink.Write — engines
// MAY reuse the backing buffer after that, so the sink MUST NOT retain
// PCM past the Write call. See "Allocation strategy" in §6.
type AudioChunk struct {
    PCM []byte // raw little-endian PCM matching sink's open-time format
    // Optional in-band marker for SSIP INDEX_MARK; nil if none.
    // Engines that don't emit marks always leave this nil; the dispatcher
    // forwards non-nil marks to the session writer.
    Mark *Mark
}

type Mark struct {
    Name   string
    Offset int // byte offset into the AudioChunk.PCM where the mark fires
}

// ---------- Factory + Registry (compile-time plugin discovery, §4) ----------

// Factory builds an Engine from its parsed per-engine config.
// Plugin packages register a Factory in their init() function.
type Factory func(cfg EngineConfig, logger *slog.Logger) (Engine, error)

// EngineConfig is the typed shape of a per-engine config.toml file.
// See §5 for the full TOML schema mapping.
type EngineConfig struct {
    Name         string
    OutputModule string // optional override of [defaults].output_module
    PoolSize     int    // LRU voice cache size, default 1 (SPEC §6.1)
    Bounds       ParamBounds
    Voices       []VoiceConfig
    Extra        map[string]any // engine-specific opaque options
}

type VoiceConfig struct {
    Name     string
    Language string
    Preload  bool
}

// Register adds a factory to the global engine registry. Plugin packages
// call this from init() — this is the ONE place we use init()-time
// side-effects in voicego, and it's gated to compile-time plugin imports
// in cmd/voicegod/main.go (see §4).
//
// Panics on duplicate name (programmer error; not a config error).
func Register(name string, factory Factory)

// Lookup returns a factory by name. Used by the loader at startup, after
// config has been parsed and the include list is known.
func Lookup(name string) (Factory, bool)

// Names returns all registered factory names. Used for diagnostics + the
// SSIP LIST MODULES verb (Phase 4 wires it).
func Names() []string
```

> **DECISION (architect):** I kept `Init`/`Close` on the `Engine` interface
> (SPEC §4.1 doesn't enumerate them but §8.1 mentions `espeak_Initialize`
> "once per process" and `espeak_Terminate`). Without an explicit lifecycle
> pair, engines have nowhere to do one-shot work that isn't safe in `init()`.
> Owner: confirm or push back.

> **DECISION (architect):** `Reentrant` is in `EngineCaps`, not derived from
> `SharingMode`. SPEC §8.1 says vanilla espeak is process-global single-stream
> regardless of sharing model. Caps lets a SharingShared engine still declare
> Reentrant=false — that's the real espeak case.

> **DECISION (architect):** Mark events are carried in-band on `AudioChunk`
> rather than via a sibling channel. Rationale: a single channel preserves
> ordering between PCM and marks (essential for INDEX_MARK timing); a second
> channel needs select+merge logic that allocates and risks reordering. SPEC
> doesn't dictate; Phase 4 SSIP work confirms when wire format lands.

### 2.2 `internal/sink` — audio-sink contract (SPEC §4.2)

```go
package sink

// Sink is an opened audio output. Format is fixed at Open time
// (see "Pre-resolution: chunk format" in §3 below).
type Sink interface {
    // Write enqueues one PCM chunk for playback. MUST block on full
    // backend buffer (libasound/libjack will say so) and MUST return
    // promptly when ctx is cancelled. Engines control hot-path alloc
    // by reusing chunk.PCM; the sink MUST NOT retain PCM beyond this
    // call. Returning a non-nil error is fatal to the request — the
    // triple worker emits SSIP ERR and tears down its current synth.
    Write(ctx context.Context, chunk engine.AudioChunk) error

    // Drain blocks until all queued audio has been played out by the
    // backend, or ctx is cancelled. The triple worker calls Drain
    // before emitting SSIP END so the client's perceived "speech done"
    // matches actual audio. Backends without true drain (e.g. JACK2
    // doesn't expose per-stream drain) approximate via byte-counted
    // wait against sample rate.
    Drain(ctx context.Context) error

    // Close releases all backend resources. Idempotent.
    Close() error
}

// Plugin is the factory contract for a sink type (alsa, jack2, null, ...).
// Compile-time registered via Register, symmetric with Engine.
type Plugin interface {
    Name() string
    // Open instantiates a Sink against the given output config and engine
    // PCM characteristics. The sink MUST configure its backend for that
    // exact format; mismatch is a fatal startup error (SPEC §9 implies
    // direct backend programming, no per-chunk resampling).
    Open(ctx context.Context, cfg OutputConfig, fmt PCMFormat) (Sink, error)
}

// OutputConfig is the typed shape of modules/output/<sink>/config.toml.
// See §5 for the TOML mapping. Extra is opaque per-sink options
// (alsa device name, jack server name, etc.).
type OutputConfig struct {
    Name  string
    Extra map[string]any
}

// PCMFormat pins the byte layout of all chunks the sink will receive.
type PCMFormat struct {
    SampleRate   int
    Channels     int
    SampleFormat engine.SampleFormat
}

// Register / Lookup / Names — same registry pattern as engines.
func Register(name string, plugin Plugin)
func Lookup(name string) (Plugin, bool)
func Names() []string
```

> **DECISION (architect):** `Drain` is on the Sink interface, not optional.
> SPEC §4.2 doesn't list it, but the SSIP END event MUST follow actual audio
> completion (otherwise Orca speaks too soon). The implementation cost is
> trivial for ALSA (snd_pcm_drain) and approximable for JACK. Owner: push
> back if you want this absorbed into Write's "last chunk" semantics
> instead.

### 2.3 `internal/dispatch` — triple-queue topology (SPEC §5)

```go
package dispatch

// Dispatcher routes SynthRequests to (client_id, engine, voice) triple
// workers (SPEC §5.1). One per server process.
type Dispatcher struct {
    // unexported; constructed via New
}

// New builds a dispatcher with the given engine + sink registries already
// populated. queueSize is the per-triple bounded buffer (SPEC §5.3,
// audit OPEN-AUDIT-H pre-resolution: default 64, configurable).
func New(
    engines map[string]engine.Engine, // pre-Init'd
    sinks   map[string]sink.Plugin,
    defaults Defaults,
    queueSize int,
    logger *slog.Logger,
) *Dispatcher

// Defaults mirrors [defaults] in root TOML (SPEC §7.2).
type Defaults struct {
    Engine       string
    Language     string
    Voice        string
    OutputModule string
    Params       engine.SynthRequest // post-Normalize defaults
}

// Enqueue submits one SynthRequest for routing. Returns immediately;
// SSIP events arrive via the EventSink the session registered.
// Returns ErrQueueFull (mapped to SSIP 4xx) when the triple's bounded
// buffer is saturated.
func (d *Dispatcher) Enqueue(
    ctx context.Context,
    req Request,
) error

// Request bundles everything a triple worker needs to act on a SPEAK.
type Request struct {
    ClientID  types.ClientID
    Priority  types.Priority
    Engine    string // post-resolution; never empty
    Voice     string
    Language  string
    OutputMod string
    Synth     engine.SynthRequest // PRE-Normalize; worker normalises
    Events    EventSink           // session writer
    MessageID types.MessageID
}

// EventSink delivers SSIP-shaped lifecycle events back to the session.
// Implemented by the session writer. Implementations MUST NOT block
// the triple worker; they should enqueue to the writer's chan and return.
type EventSink interface {
    OnBegin(types.MessageID)
    OnEnd(types.MessageID)
    OnCancel(types.MessageID)
    OnIndexMark(types.MessageID, string)
    OnError(types.MessageID, error)
}

// CancelClient cancels every in-flight and queued request for clientID.
// Called when a connection closes or on SSIP CANCEL ALL.
func (d *Dispatcher) CancelClient(clientID types.ClientID)

// CancelMessage cancels one specific in-flight or queued request.
// Called on SSIP CANCEL <msg>.
func (d *Dispatcher) CancelMessage(clientID types.ClientID, msgID types.MessageID)

// Shutdown waits for all in-flight requests to drain (or ctx to fire),
// stops every triple worker, and closes every Sink. Called once from main
// during server shutdown. Returns after every worker goroutine has exited.
func (d *Dispatcher) Shutdown(ctx context.Context) error

// ErrQueueFull is returned from Enqueue when the triple's bounded buffer
// is saturated. Maps to SSIP error code (TBD Phase 4).
var ErrQueueFull = errors.New("dispatch: triple queue full")
```

### 2.4 `internal/types` — domain enums (REFACTORED, not rewritten)

Keep `Priority` (matches SPEC §5.1), `Punctuation`, `MessageKind`. **Remove**
the package-level `nextClientID`/`nextMessageID` atomics — replace with an
injectable `IDSource` constructed once in `main`. `Settings` is wire-shape;
rename to `WireSettings` and move conversion to `engine.SynthRequest` into a
new `internal/wire` helper that the dispatcher invokes. `DefaultSettings()`
with hardcoded `"espeak-ng"` is **removed** (OPEN-AUDIT-F pre-resolution
accepted): defaults come from TOML.

```go
type IDSource interface {
    NextClientID()  ClientID
    NextMessageID() MessageID
}

// NewAtomicIDSource returns a process-local atomic source. main wires one
// instance and passes it to the listener; tests inject deterministic mocks.
func NewAtomicIDSource() IDSource
```

---

## 3. AudioChunk Format — Pre-resolution Accepted

**Pre-resolution from prompt accepted unchanged:** PCM format is fixed at
`sink.Open(ctx, cfg, fmt)` time. Chunks carry PCM bytes only (plus optional
in-band mark). Rationale (also in the prompt):

1. A single engine emits one PCM format end-to-end. Per-chunk format would
   be redundant metadata copied on every hot-path call.
2. Resampling/reframing per chunk would blow the SPEC §13 latency target.
3. Backends (libasound, libjack) need to be told the format **once** at
   `snd_pcm_hw_params_set_format` / `jack_set_buffer_size` time. A per-chunk
   format implies either repeated reconfiguration (which stutters audio)
   or per-chunk conversion (which allocs).

**Architect's added rule:** the triple worker validates at request-start
that `engine.Capabilities().SampleRate/Channels/SampleFormat` match the
`PCMFormat` the sink was opened with. Mismatch is a configuration error
(not a runtime error) and the triple worker fails the request with a
fatal-tier log + SSIP ERR; the operator is expected to fix the
config-level engine/sink pairing.

No challenge to the pre-resolution.

---

## 4. Plugin Discovery — Compile-In Registry

**Pre-resolution accepted:** plugins are compile-time Go packages registered
via `engine.Register` / `sink.Register` from each plugin's `init()`. No
runtime `.so` loading via `plugin.Open`. Defence:

- Go's `plugin` package is officially Linux-only, CGO-heavy, ABI-fragile
  across Go minor versions, and refuses to cross-compile. voicego's whole
  point is one statically built binary per system; `.so` plugins fight that.
- All v1 engines (espeak via CGO, piper via onnxruntime-go) and all v1 sinks
  (libasound, libjack) are themselves CGO. They're already linked into the
  binary by virtue of `import`. A second indirection through `plugin.Open`
  buys nothing.
- Config drives **selection**, not loading. `[[include.speech]]` /
  `[[include.output]]` in the root TOML say *which compiled-in plugins to
  instantiate*. Names not in the registry are fatal at startup.

### Layout

```
voicego/
  internal/
    engine/         contract + registry (no plugins here)
    sink/           contract + registry (no plugins here)
    dispatch/
    config/
    server/         (refactored)
    ssip/           (kept)
    types/          (refactored)
    daemon/         (kept)
  plugins/
    speech/
      espeak/       Phase 2: CGO bind, init() calls engine.Register
      piper/        Phase 3
      null/         Phase 1: a no-op engine for tests + bring-up
    output/
      alsa/         Phase 2
      jack2/        Phase 2
      null/         Phase 1: discards PCM, returns instantly
  cmd/
    voicegod/
      main.go       imports plugins/speech/* and plugins/output/* by side
                    effect — single point where plugin set is fixed
```

> **DECISION (architect):** Path is `voicego/plugins/<kind>/<name>/`, not
> `voicego/modules/<kind>/<name>/`. SPEC §4.1 uses `modules/speech/...` as
> a **filesystem path for deployed runtime assets** (`config.toml`,
> `voices/`), not a Go package path. Putting Go source under `modules/`
> collides with that runtime tree once we ship. `plugins/` for Go source
> keeps the in-repo source tree and the deployed `/usr/share/voicego/modules/`
> runtime tree visibly different. Owner: confirm.

### Uniqueness enforcement

Two phases:

1. **`engine.Register` / `sink.Register`** panic on duplicate name. This
   is programmer error (two compiled-in plugins claiming `"espeak"`) and
   must crash the process before main runs.
2. **Config loader** (`internal/config`) errors out fatally if
   `[[include.speech]]` or `[[include.output]]` mentions a name that
   `engine.Lookup` / `sink.Lookup` can't resolve, AND if it mentions the
   same name twice. SPEC §4.1 / §7.4 both say fatal.

### File layout for plugin runtime assets

Each plugin Go package looks for its `config.toml` at a path the loader
gives it (from `[[include.speech]].path`). The Go package does not assume
a hardcoded location. Phase 1 uses `examples/` and `contrib/` fixtures;
Phase 5 cmd-line packaging settles `/etc/voicego/` vs
`/usr/share/voicego/modules/`.

---

## 5. TOML Config Schema (SPEC §7.2/§7.3)

Library: `github.com/BurntSushi/toml` (SPEC §7.1, already in `go.sum`).

### 5.1 Root config (`/etc/voicego/voicego.toml`)

```go
package config

type Root struct {
    Server   ServerSection      `toml:"server"`
    Defaults DefaultsSection    `toml:"defaults"`
    Include  IncludeSection     `toml:"include"`
}

type ServerSection struct {
    Socket    string `toml:"socket"`     // env-expanded on load
    LogLevel  string `toml:"log_level"`  // "debug"|"info"|"warn"|"error"
    PprofAddr string `toml:"pprof_addr"` // optional; "" = disabled
    // Per-triple queue bound (SPEC §5.3, OPEN-AUDIT-H = 64 default).
    QueueSize int    `toml:"queue_size"`
}

type DefaultsSection struct {
    Engine       string         `toml:"engine"`
    Language     string         `toml:"language"`
    Voice        string         `toml:"voice"`
    OutputModule string         `toml:"output_module"`
    Params       DefaultsParams `toml:"params"`
}

type DefaultsParams struct {
    Rate   int `toml:"rate"`   // wire-shape: 0..100 SSIP scale
    Pitch  int `toml:"pitch"`
    Volume int `toml:"volume"`
}

type IncludeSection struct {
    Speech []IncludeEntry `toml:"speech"` // [[include.speech]]
    Output []IncludeEntry `toml:"output"` // [[include.output]]
}

type IncludeEntry struct {
    Path string `toml:"path"` // env-expanded on load
}
```

### 5.2 Per-engine config (`modules/speech/<name>/config.toml`)

```go
type Engine struct {
    Name         string         `toml:"name"`
    OutputModule string         `toml:"output_module"` // optional override
    PoolSize     int            `toml:"pool_size"`     // LRU; default 1
    Params       EngineParams   `toml:"params"`
    Voices       []EngineVoice  `toml:"voices"`        // [[voices]]
    // Engine-specific opaque options — unmarshalled to map[string]any,
    // each engine factory pulls what it needs (Extra in EngineConfig).
    Extra map[string]any `toml:"-"`
}

type EngineParams struct {
    Bounds ParamBounds `toml:"bounds"`
}

type ParamBounds struct {
    Rate   Range `toml:"rate"`
    Pitch  Range `toml:"pitch"`
    Volume Range `toml:"volume"`
}

type Range struct {
    Min int `toml:"min"`
    Max int `toml:"max"`
}

type EngineVoice struct {
    Name     string `toml:"name"`
    Language string `toml:"language"`
    Preload  bool   `toml:"preload"`
}
```

### 5.3 Per-output-module config (`modules/output/<name>/config.toml`)

```go
type Output struct {
    Name  string         `toml:"name"`
    Extra map[string]any `toml:"-"` // alsa.device, jack.client_name, ...
}
```

### 5.4 Env expansion

Env-var expansion (`$XDG_RUNTIME_DIR`, `$XDG_CONFIG_HOME`, `$HOME`) happens
**at the config-loader boundary**, once, in `internal/config.Load`. We use
`os.ExpandEnv` on `Socket`, every `IncludeEntry.Path`, and any string field
in `Extra` whose key starts with `path_` or ends in `_path`. Engines and
sinks see fully resolved paths. This was a gap noted in the audit
(`cmd/voicegod/main.go:103` does it inline today).

> **DECISION (architect):** the per-engine `Extra map[string]any` is opaque
> at the root-loader layer. Each plugin's factory deserialises Extra into
> its own typed struct via a second BurntSushi pass on the raw bytes (saved
> by the loader). Owner: alternative is a generic interface like
> `engine.ConfigUnmarshaler`. I picked the simpler path because Phase 1
> has only the null engine, which has no Extra. Phase 2 (espeak CGO)
> defines the pattern concretely.

---

## 6. Validation

### 6.1 Startup (SPEC §7.4)

In `internal/config.Validate(root Root, engines, sinks map[string]…) error`:

| Check | Failure mode |
|---|---|
| `Server.Socket` is non-empty after env expansion | fatal `ErrConfigInvalid` |
| `Defaults.Engine` resolves in loaded engines | fatal |
| `Defaults.OutputModule` resolves in loaded sinks | fatal |
| `Defaults.Voice`/`Defaults.Language` exists in default engine's `Voices(ctx, lang)` | fatal |
| Every `Include.Speech[i].Path` exists and parses | fatal |
| Every `Include.Output[i].Path` exists and parses | fatal |
| No duplicate engine `Name` across `Include.Speech` | fatal |
| No duplicate sink `Name` across `Include.Output` | fatal |
| ALSA sink is loaded (SPEC §9.1 always-loaded) | warn-or-fatal, owner pick |

Error type: a single `*ConfigError` with a slice of field-tagged messages.
Tests assert against the slice, not string-match. Reported via `errors.As`.

### 6.2 Request-time (SPEC §7.5)

Inside dispatcher, before triple lookup:

| Check | Action |
|---|---|
| Unknown `req.Engine` | swap to `defaults.Engine`, log warn |
| Unknown `req.Voice` in engine | swap to engine's default voice, log warn |
| Unknown `req.Language` | swap to engine's default lang, log warn |
| `req.Rate/Pitch/Volume` OOB | rely on `engine.Normalize` to clamp, log debug |
| Engine `Synthesize` returns error | log error, emit SSIP `OnError`, do NOT panic |

This is the OPEN-AUDIT-E pre-resolution: **clamp, never reject**. The audit
flagged libspeechd-client compat as a fear; the SPEC §7.5 wording is
unambiguous and wins. If real-world Orca breaks (test plan §13 covers this),
we revisit.

---

## 7. Dispatch / Queue Topology (SPEC §5)

### 7.1 Triple keying and worker spawn

The dispatcher holds `workers map[Triple]*tripleWorker` under an `RWMutex`.
On `Enqueue`:

1. Compute `key := Triple{ClientID, EngineName, VoiceName}`.
2. RLock + lookup. If found, send on its bounded chan (non-blocking on
   ctx.Done; blocking otherwise up to a configurable enqueue timeout —
   default 0 = return `ErrQueueFull` immediately when full).
3. If not found: drop RLock, take Lock, double-check, spawn worker, send.

Triple workers are created lazily on first request and live until idle TTL
elapses (default 30 s; configurable). The idle TTL is checked by the
worker's own loop via `time.Timer.Reset` between requests; no janitor
goroutine.

### 7.2 Bounded buffer

**Pre-resolution accepted: 64 per triple, configurable.** Per-priority sub-
queues are NOT separate channels. Instead, one bounded channel of `Request`
feeds a worker-internal `lanes [5][]Request` slice that the worker pops by
priority. Rationale:

- A single chan keeps the backpressure contract trivial: producer blocks
  or fails on one place.
- Priority is enforced inside the worker (no race window between five
  competing chans).
- `lanes` is bounded transitively by the chan; worst case the worker is
  holding `cap(chan) + 1` requests in memory.

When the chan is full, `Enqueue` returns `ErrQueueFull` immediately. The
session maps this to an SSIP error (verb-specific code in Phase 4). The
caller is **never** silently dropped (SPEC §5.3).

### 7.3 Cross-handle preempt

**Pre-resolution accepted: per-triple independence only.** No cross-handle
preempt. Each triple worker computes priority preemption only within its
own lanes (e.g. an IMPORTANT message preempts a TEXT currently synthesising
on the same triple). The current scheduler's cross-handle preempt
(`scheduler.go:312-319`) is intentionally dropped — SPEC §5.1's "Queues for
different triples are independent goroutines" rules it out. If owner has
real-world cases where this matters, raise in §SPEC concerns.

### 7.4 Lifecycle

- **Spawn:** dispatcher, on first Enqueue for a new triple, under write lock.
- **Owner:** dispatcher (holds the entry in `workers` map).
- **Stop signal:** worker observes:
    (a) idle timer firing — exits voluntarily, deregisters itself from
        `workers` (re-acquires lock).
    (b) dispatcher's `Shutdown(ctx)` closing its per-worker quit chan.
    (c) `CancelClient(clientID)` matching its `ClientID` — drains lanes,
        cancels in-flight ctx, exits.
- **Observation point:** worker's `for { select { case req := <-ch: …;
  case <-quit: …; case <-idleTimer.C: … } }` loop.

### 7.5 Cancellation propagation

```
session detects EOF on conn  →  session ctx cancelled
                              →  dispatcher.CancelClient(id)
                              →  per-triple quit chan closed
                              →  worker cancels its current req ctx
                              →  engine sees ctx.Done in Synthesize
                              →  engine closes <-chan AudioChunk
                              →  worker drains, closes sink for the triple
                              →  worker exits
                              →  dispatcher removes triple from map
```

SSIP CANCEL `<msg_id>` is `CancelMessage(client, msg)`: the dispatcher walks
the matching triple's lanes (under worker-local mu), removes the queued
request if present, OR cancels the in-flight ctx if it's the active one.

### 7.6 Backpressure (SPEC §5.3)

Two backpressure surfaces:

1. **Dispatcher → client**: full triple chan ⇒ `ErrQueueFull` ⇒ SSIP error
   to client. Synchronous, no buffering.
2. **Engine → sink**: triple worker's chunk copy loop blocks on
   `sink.Write(ctx, chunk)`. Sink internally blocks on backend buffer
   (libasound's `snd_pcm_writei` returns `-EAGAIN` / blocks). The worker's
   ctx cancels the Write promptly.

No third surface (engine producer → engine chan): the engine OWNS its
output channel and is free to use whatever buffer depth it wants. Phase 1
spec for engines: chunk channel buffer = 0 (synchronous), favouring
backpressure over throughput. Phase 3 (piper) revisits if measurements
show under-utilisation.

---

## 8. Voice Cache (SPEC §6)

**Engine-owned, not dispatcher-owned.** SPEC §6.1 says "LRU pool per engine
with configurable size (default 1)". Per-engine LRU lives inside each
engine plugin, NOT in `internal/dispatch` and NOT as a shared
`internal/voicecache`. Rationale:

- Voice data is engine-specific (espeak voice tables are pointers into
  libespeak's internal state; piper voices are onnxruntime sessions). An
  external LRU would have to be `map[string]any` and lose type safety.
- Engines that have global state (vanilla espeak, SPEC §8.1) need to
  control voice-switching coupling — selecting voice N+1 requires
  `espeak_SetVoiceByName` which is process-global.

The `engine` package SHOULD ship a small generic helper (`internal/engine/lru.go`)
with the LRU mechanics, that engine plugins compose. This is Phase 2
plumbing — Phase 1 just defines the contract:

- `EngineConfig.PoolSize` (default 1, from per-engine TOML) is the cap.
- `PreloadingEngine.Preload(ctx, voiceNames)` is called once at startup
  with the names of voices marked `preload = true` in the engine's TOML.
- Eviction is LRU-by-last-use: a voice is "used" when `Synthesize` selects
  it. Concurrent Synthesize calls on the same voice take a read-lock on the
  cache entry; eviction takes a write-lock and only succeeds if no readers.

The dispatcher knows NOTHING about voice cache state. It just calls
`engine.Synthesize(ctx, req)` and trusts the engine to load-and-cache.

---

## 9. Logging

Replace `internal/log` entirely (AUDIT REWRITE verdict).

- `log/slog` only. Constructed once in `main` from
  `Server.LogLevel`, passed as `*slog.Logger` parameter into every
  constructor that needs it (dispatcher, server, plugin factories).
- No package globals. No `log.SetDefault`.
- Handler: `slog.NewTextHandler` for foreground, `slog.NewJSONHandler` when
  `internal/daemon.Daemonize` ran (detected via env var sentinel the
  daemon package already sets). Owner can override via future
  `Server.LogFormat`.
- Structured fields, never `Sprintf`. Standard fields:
  `engine`, `voice`, `client_id`, `priority`, `latency_ms`, `msg_id`,
  `output_module`. Use `slog.String/Int/Duration` to avoid the
  `slog.Any` interface boxing on the hot path.

Inside the triple worker's hot loop we hold a pre-`With`-bound logger
(`workerLog := log.With("engine", e, "voice", v, "client_id", c)`) so each
chunk-level log entry doesn't re-build the attribute set.

---

## 10. Layering — Phase 1 End-State

| Package | Verdict | Phase 1 outcome |
|---|---|---|
| `internal/engine` | NEW | Contract + registry as in §2.1. |
| `internal/sink` | NEW (replaces old) | Contract + registry as in §2.2. Old `internal/sink` deleted. |
| `internal/dispatch` | NEW | Triple workers, queue, cancellation as in §2.3, §7. |
| `internal/config` | REWRITE | New TOML schema §5; `Load`, `Validate` as in §6.1. Old JSON+legacy paths deleted. |
| `internal/types` | REFACTOR | Keep Priority/Punctuation/MessageKind; remove ID globals (introduce `IDSource`); rename `Settings` → `WireSettings`; delete `DefaultSettings`. |
| `internal/ssip` | KEEP | Add `errors.Is(err, io.EOF)` fix; add tests. No interface change. |
| `internal/server` | REFACTOR | Replace `scheduler.EventSink` wiring with `dispatch.EventSink`. Delete `binclient.go`. Remove hardcoded `"espeak-ng"` default. Phase 4 adds extension LIST verbs. |
| `internal/scheduler` | DELETE | Functionality absorbed by `internal/dispatch`. Triple-worker idea survives in the new package. |
| `internal/queue` | DELETE | Dead code today; topology absorbed. |
| `internal/audio` | DELETE | Phase 2 reintroduces sinks under `plugins/output/`. |
| `internal/sink` (old) | DELETE | See above. |
| `internal/binproto` | DELETE | SPEC §2.2 says v2 deferred; current is parallel verb space. |
| `internal/spiel` | DELETE | OPEN-AUDIT-B pre-resolution accepted: not in SPEC. |
| `internal/log` | DELETE | Replaced by injected `*slog.Logger`. |
| `internal/module` | DELETE | Replaced by `internal/engine` + `plugins/speech/`. |
| `internal/daemon` | KEEP | Out of SPEC, self-contained, fine. |

Phase 1 does NOT introduce the espeak/alsa/jack2 plugin packages
themselves — only a `plugins/speech/null` engine and `plugins/output/null`
sink so the whole spine compiles and runs end-to-end with a deterministic
fake. Phase 2 adds the real CGO plugins.

---

## 11. Goroutine Inventory (steady-state, Phase 1 spine)

Every goroutine the server may spawn, with owner + stop signal + observation
point. CLAUDE.md forbids naked goroutines; this table is the audit surface.

| # | Goroutine | Spawned by | Count | Stop signal | Observation point |
|---|---|---|---|---|---|
| 1 | `pprof.Server` HTTP loop | `main` (if `pprof_addr` set) | 1 | http.Server `Shutdown(ctx)` called from `main` shutdown path | `Server.ListenAndServe` returns |
| 2 | `server.Listener.acceptLoop` | `main` | 1 | `Listener.Close()` from `main` shutdown | `Accept` returns `net.ErrClosed` |
| 3 | `session.run` (per client) | listener | N (1 per conn) | (a) read returns `io.EOF`; (b) session ctx cancelled by listener shutdown | `for { line, err := reader.ReadCommand(); … }` |
| 4 | `session.writer` (per client) | session.run | N (1 per conn) | session.run closes `writeCh` after final reply enqueued | `for ev := range writeCh { … }` |
| 5 | `dispatcher.tripleWorker` | dispatcher (on first Enqueue for triple) | M (≤ active triples) | (a) idle timer fires; (b) per-worker quit chan closed by `Shutdown`/`CancelClient` | `select { case req := <-ch: …; case <-quit: …; case <-idle.C: … }` |
| 6 | engine-internal | engine plugin (inside `Synthesize`) | engine-defined | engine OWNS; MUST exit before closing returned chan or before Synthesize returns | engine-defined; plugin spec mandates it document its own goroutines |

Cross-cutting:

- `main` uses `signal.NotifyContext(ctx, SIGINT, SIGTERM)` to derive the
  root ctx. SIGTERM → root ctx cancel → listener Close → in-flight sessions
  ctx-cancelled → dispatcher.Shutdown(graceCtx) → all workers exit → main
  returns. Grace period configurable (`Server.ShutdownGraceMs`, default 5000).
- No `init()`-spawned goroutines anywhere. The only `init()` work is
  registry registration (plugin packages calling `Register`).

---

## 12. Allocation Strategy (Hot Path = per SPEAK)

SPEC §13: zero allocations per request on the hot path. Phase 1 surface
plus pre-built Phase 2 hooks:

| Hot-path artifact | Strategy | Where |
|---|---|---|
| `dispatch.Request` struct | per-request, on stack of session.handleSPEAK if possible (small; ~10 fields). If escape analysis pushes to heap, pool via `sync.Pool[*Request]` keyed in dispatcher. Phase 1 measures; pool only if bench shows alloc. | `internal/dispatch` |
| `engine.SynthRequest` | embedded in Request; same lifetime. No separate alloc. | `internal/engine` |
| `engine.AudioChunk.PCM` buffer | **engine-owned, reused across chunks**. Sink contract states PCM is borrowed only until `Write` returns. Engines pre-allocate one chunk buffer per Synthesize call (sized to engine-native frame, e.g. 1024 samples = 2 KiB for S16LE mono). | per-engine factory + Synthesize loop |
| SSIP reply lines | session writer holds a per-conn `bytes.Buffer` reused across replies. | `internal/server/session` |
| SSIP read line | `internal/ssip.Reader` keeps a per-conn `bufio.Reader`; AUDIT noted `strings.TrimRight` allocs per command — Phase 1 fix: replace with in-place slicing. | `internal/ssip` |
| Logging attrs | `workerLog := log.With(...)` once per triple at worker spawn; chunk-level logs use the bound logger. No `slog.Any` boxing on hot path. | dispatcher worker |

`sync.Pool` candidates (only after bench proves need):

- `dispatch.Request` pool, returned to pool after worker is done with it.
- Per-engine internal scratch (e.g. piper int16-to-float32 conversion buf).

Phase 1 design **does not** put a pool in place by default. CLAUDE.md says
"verify by bench + pprof". The bench harness (§13) measures, and we only
pool what bench shows allocating.

---

## 13. Test Plan

### 13.1 Unit tests (per package)

- `internal/engine`: registry round-trip, duplicate-Register panic, factory
  lookup miss returns ok=false. Table-driven.
- `internal/sink`: same as engine.
- `internal/config`:
    - Round-trip parse of fixtures: minimal valid root + minimal engine +
      minimal output. Asserts every field landed.
    - Env expansion: `XDG_RUNTIME_DIR=/run/user/1000` ⇒ socket resolves.
    - Validation: every failure mode in §6.1 has a fixture + asserts
      `errors.As(err, &cfgErr)` and the field tag matches.
- `internal/dispatch`:
    - Triple-worker spawn on first Enqueue.
    - Priority lane ordering: enqueue TEXT then IMPORTANT, assert IMPORTANT
      is synthesised first.
    - Bounded queue: enqueue `cap+1` ⇒ second returns `ErrQueueFull`.
    - `CancelClient` cancels in-flight + drains pending.
    - `Shutdown(ctx)`: all workers exit; second Enqueue returns error.
    - Idle TTL: worker exits after configured idle, re-spawns on next req.
- `internal/types`: `IDSource` interface, atomic source is monotonic and
  unique.

### 13.2 Race tests (CLAUDE.md cadence: `go test -race ./...`)

All of the above MUST pass under `-race`. Specifically targeted:

- `dispatch.Dispatcher`: parallel `Enqueue` from N goroutines onto the same
  triple, asserts no map-write race on workers map, no chan double-close.
- `engine.Register`: parallel registration from N init() simulations.
- `session.writer`: parallel `OnBegin/OnEnd/OnError` calls from
  dispatcher's worker, asserts ordered writes on conn (one writer
  goroutine, chan-fed).

### 13.3 Benchmarks (`go test -bench=. -benchmem`)

- `BenchmarkDispatchEnqueueToFirstChunk` — measure dispatcher overhead
  excluding engine work, using the null engine. Target: ≤ 10 μs/op,
  0 allocs/op steady state. Validates the Phase 1 spine itself doesn't
  burn the §13 latency budget.
- `BenchmarkDispatchSteadyState` — N parallel triples, M chunks each,
  measure throughput and allocs/op. 0 allocs/op steady state required.
- `BenchmarkSSIPReadCommand` — read 1k lines of SPEAK from a bytes.Reader.
  Target: 0 allocs/op after the in-place-slice fix.

### 13.4 Integration test (Phase 1 acceptance gate)

End-to-end test with:

- Real `internal/ssip` framing over an `os.Pipe()` (substitute for
  net.UnixConn).
- Real `internal/dispatch` wired to the null engine + null sink.
- A test client writes `SPEAK\r\n<text>\r\n.\r\n`, asserts:
    - SSIP `225 OK MESSAGE QUEUED` then `701 BEGIN` then `702 END` arrive.
    - First `701 BEGIN` event arrives within 5 ms of SPEAK end (null engine
      is instant; this is the spine overhead).
- Cancel test: SPEAK long, then CANCEL, assert dispatcher reports cancel
  within 1 ms.
- Shutdown test: SIGTERM the server mid-stream, assert all goroutines exit
  within ShutdownGraceMs.

### 13.5 Vulnerability scan

`govulncheck ./...` in CI (CLAUDE.md cadence). Phase 1 has no CGO so
this is fast.

### 13.6 Coverage targets

- Phase 1 acceptance: ≥ 70% line coverage on `internal/engine`,
  `internal/sink`, `internal/dispatch`, `internal/config`,
  `internal/types`.
- `internal/server` and `internal/ssip` ratchet up as Phase 4 SSIP work
  lands; Phase 1 brings `internal/ssip` from 0% to ≥ 50%.

---

## 14. What is explicitly NOT in Phase 1

| Item | Deferred to | Rationale |
|---|---|---|
| CGO espeak engine (SPEC §8.1) | Phase 2 | The whole CGO toolchain story is a big rock; Phase 1 nails the contract first so engine refactor doesn't pollute the contract. |
| libasound + libjack sinks (SPEC §9) | Phase 2 | Same reason. Null sink suffices to validate the spine. |
| piper engine (SPEC §8.2) | Phase 3 | Needs onnxruntime-go vendoring + ONNX voice asset pipeline. |
| SSIP LIST verb wire formats (SPEC §2.1 extensions) | Phase 4 | OPEN-AUDIT-G: chosen format is documented in this design but writer implementation lives with the SSIP extension verbs in Phase 4. |
| Prometheus `/metrics` endpoint (SPEC §10) | Phase 5 | Latency histograms etc. land with metrics; pprof is enough for Phase 1 perf work. |
| Watchdog / quarantine (current scheduler) | NEVER (OPEN-AUDIT-C pre-resolution) | Out of SPEC; metrics + ops alerting replace it. |
| Cross-handle preempt | NEVER (OPEN-AUDIT-D pre-resolution) | Per-triple independence per SPEC §5.1. |
| Hot reload of configs (SPEC §11 OPEN-5 CLOSED) | v2 | SPEC §11 closed-decisions: deferred to v2. |
| Spiel D-Bus provider | NEVER unless SPEC changes (OPEN-AUDIT-B pre-resolution) | Not in SPEC §2.1 wire protocols. |

---

## 15. Challenged Pre-resolutions

None. All eight OPEN-AUDIT pre-resolutions from the prompt land as stated:

| ID | Pre-resolution | Status in this design |
|---|---|---|
| OPEN-AUDIT-A | AudioChunk format fixed at sink.Open | Accepted; codified in §2.1 + §2.2 + §3. |
| OPEN-AUDIT-B | Delete internal/spiel | Accepted; §10 marks DELETE. |
| OPEN-AUDIT-C | Drop watchdog/quarantine | Accepted; §14 explicitly NEVER. |
| OPEN-AUDIT-D | Drop cross-handle preempt | Accepted; §7.3 codifies. |
| OPEN-AUDIT-E | Clamp not reject | Accepted; §6.2 codifies. |
| OPEN-AUDIT-F | Remove hardcoded `OutputModule="espeak-ng"` | Accepted; §10 + §2.4 codify (DefaultSettings deleted). |
| OPEN-AUDIT-G | LIST VOICES wire format `<name>\t<lang>\t<variant>` | Noted; full SSIP framing deferred to Phase 4. |
| OPEN-AUDIT-H | Default queue size 64, configurable | Accepted; §5.1 + §7.2. |

---

## 16. Owner Decisions Captured Unilaterally by Architect

For owner review before Phase 2 implementation:

1. **§2.1** `Engine.Init` / `Close` lifecycle pair added (SPEC §4.1 doesn't
   enumerate but §8.1 implies need).
2. **§2.1** `EngineCaps.Reentrant` separate from `SharingMode`.
3. **§2.1** `Mark` carried in-band on `AudioChunk`, not a sibling channel.
4. **§2.2** `Sink.Drain` is a required method, not optional.
5. **§4** Plugin source path is `voicego/plugins/` (not `voicego/modules/`)
   to avoid clashing with the deployed `modules/` runtime tree from SPEC §4.1.
6. **§5.4** Env-var expansion happens at the config loader boundary, applied
   only to known-path-like fields.
7. **§7.1** Triple-worker idle TTL default 30 s, configurable. SPEC silent.
8. **§7.2** Bounded queue is a single chan + per-priority lanes inside the
   worker; not five chans.
9. **§7.6** Engine `<-chan AudioChunk` buffer = 0 (synchronous) by default.
10. **§9** Logging: TextHandler in foreground, JSONHandler when daemonised.

---

## SPEC concerns

None blocking. Two soft notes:

- SPEC §4.2 sink contract lacks any drain primitive; without one the SSIP
  END event drifts from actual audio. This design adds `Drain` to the
  interface (§2.2). If owner disagrees, SPEC §4.2 should explicitly say
  "Write of the final chunk implies sync".
- SPEC §6.1 says LRU "per engine" but doesn't say where the cache lives in
  the Go type system. This design pins it inside each engine plugin (§8)
  with optional generic helpers. If owner wants a shared
  `internal/voicecache`, surface in review.
