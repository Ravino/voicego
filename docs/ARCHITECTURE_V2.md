# voicego v2 — Architecture (engine plugins via hashicorp/go-plugin + gRPC)

**Status:** architecture decision record for the v2 pivot, **implemented** and
living with the code. The detailed wire/lifecycle spec is `SPEC_V2.md`; current
implementation status (including later supervision, conformance and SSIP
divergence notes) is recorded there and in `docs/decisions.md` and `docs/adr/`.
Historical note: the pivot was developed on branch `voicego-v2`, forked from
`voicego-phase3-complete`; the monolithic Phase 4 work (incl. the D1 fix and the
in-process Variant-C sample-rate resampling) is preserved for reference at tag
`pre-pivot-phase4-snapshot` / branch `pre-pivot-snapshot`. The sections below
are the original pivot record; later decisions are listed after "Decisions
recorded (owner)".

## TL;DR

voicego v2 runs each speech **engine** as an out-of-process **plugin** using
**`hashicorp/go-plugin` in gRPC mode**, spawned and supervised by `voicegod`.
`voicegod` itself becomes pure Go and links **no TTS library**. The audio
**sinks** (ALSA/JACK) and the **transports** (UNIX/TCP/mTLS) stay **in-process**
for real-time timing, but are refactored behind clean, **symmetric** Go
interfaces so they are *plugin-ready* — a future v3 can wrap them as plugins with
a mechanical, not architectural, change.

This dissolves the four problems the monolithic design hit in Phase 4, on top of
a battle-tested framework (`go-plugin` is the plugin layer of Terraform, Vault,
and Nomad — millions of installs) instead of a hand-rolled RPC/lifecycle protocol.

The SSIP wire protocol, transports, X-/LIST verbs (Phase 3), the D1–D6 decisions,
and the Phase 2 sink behaviours are preserved — only the engine boundary moves
out of process, and the sink/transport boundaries gain a clean interface.

## Why pivot — lessons from the monolithic build

Phase 4 built the full in-process multi-engine stack and exercised it through a
real booted server with multiple engines. Integration testing surfaced four
issues — none visible in per-engine unit tests — each a structural consequence of
running every engine's C library inside one process:

1. **Symbol collisions.** espeak (classic) and espeak-ng both export the same
   `espeak_*` C symbols (espeak-ng ships the legacy compat shim incl. the
   mandatory `espeak_SetSynthCallback`). Linking both into one binary binds the
   symbols to whichever library is first on the link line — one engine silently
   drives the other's library. Phase 4.2 patched it with a build-tag mutex
   (classic **or** espeak-ng, never both), which caps the lineup and does not
   generalise to other colliding C libraries.

2. **Configuration conflation (D1).** `SET OUTPUT_MODULE` drove both the engine
   selector and the sink name from one value; selecting an engine whose name was
   not also a registered sink produced a swallowed `502` and a hung client.
   Symptomatic of one process owning too many concerns.

3. **Sample-rate heterogeneity.** The in-process sink cache pins one PCM format
   per output module ("backends expect one open handle per process"). Engines
   have different native rates (espeak-ng 22050, rhvoice 24000, piper
   16000/22050) → a shared sink prewarmed at one engine's rate rejects the
   others. The monolithic Variant-C fix made JACK/null resample per-stream but
   stopped at ALSA, because per-utterance PCM reconfigure perturbs the frozen
   Phase 2 tuning — a contained but real limitation.

4. **No crash isolation.** Any engine — a CGO call into libespeak-ng, librhvoice,
   or onnxruntime — that segfaults or aborts takes down `voicegod`. On an
   accessibility stack that means the screen-reader user goes **silent**. For
   a11y this is a *safety* problem, not a convenience one.

Issues 1, 3, 4 are inherent to co-resident engines; issue 2 is over-stuffing. One
boundary change — engines out of process — removes all four. The monolithic line
is preserved on `pre-pivot-snapshot` as the lessons-learned reference; v2 is a
**rewrite, not a refactor** of the engine layer.

## The framework: hashicorp/go-plugin (gRPC mode)

Rather than hand-roll a subprocess protocol (the earlier draft of this document),
v2 uses **`hashicorp/go-plugin`**:

- **Production-proven.** The plugin mechanism behind Terraform providers, Vault,
  Nomad, Boundary, Packer — exercised at huge scale for over a decade.
- **Subprocesses, ordinary Go interfaces.** Plugins are separate processes; the
  host calls them through a normal Go interface. go-plugin handles the
  spawn/handshake/RPC plumbing.
- **gRPC mode (not net/rpc).** Required for **streaming PCM**: synthesis returns a
  gRPC server-stream of audio chunks, with backpressure and cancellation on
  standard gRPC/HTTP-2 semantics.
- **Crash isolation built in.** A plugin panic/segfault does not touch the host;
  go-plugin detects the lost connection and reports the plugin as gone; the
  supervisor restarts it.
- **Handshake + magic cookie.** Version negotiation and "is this actually a
  voicego plugin" are part of the protocol, preventing accidental/incompatible
  exec.
- **Discovery.** Plugins discovered by scanning a directory for
  `voicego-engine-*` binaries (the Terraform-provider model), overridable via
  config.

We do **not** write our own RPC, handshake, or lifecycle. The gRPC contract
(below) is the only thing we define.

## Architecture

```
                          ┌──────────────────────────────────────────────────┐
   SSIP clients           │                   voicegod (main)                 │
   (Orca, spd-say) ──tcp/ │  ┌──────────────┐  ┌────────────┐  ┌───────────┐  │
                    unix/ │  │ transports   │─▶│ dispatcher │─▶│  sink     │──┼─▶ ALSA / JACK
                    mTLS  │  │ (in-process, │  │ (plugin-   │  │(in-process,│ │   (device)
                          │  │ plugin-ready)│  │  routing)  │  │ plugin-   │  │
                          │  └──────────────┘  └─────┬──────┘  │ ready)    │  │
                          │   pure Go; the ONLY CGO  │         └─────▲─────┘  │
                          │   in main = the sink ────┼───────────────┘ PCM   │
                          │                   ┌──────▼───────┐ (chunk carries │
                          │                   │ go-plugin    │  rate/fmt →    │
                          │                   │ supervisor   │  sink resamples)│
                          │                   └─┬────┬────┬──┘                │
                          └─────────────────────┼────┼────┼───────────────────┘
                                  gRPC (go-plugin) ▼  ▼   ▼  (stream: AudioChunk + events back)
                          ┌────────────────┐ ┌──────────┐ ┌──────────┐ ┌──────────┐
                          │ voicego-engine-│ │ -rhvoice │ │ -piper   │ │ -espeak  │  each a
                          │ espeak-ng       │ │(librhvoice)│(sherpa-  │ │(libespeak│  go-plugin
                          │ (libespeak-ng  │ │          │ │ onnx-go) │ │ classic) │  binary,
                          │  in ITS proc)  │ │          │ │          │ │          │  own proc,
                          └────────────────┘ └──────────┘ └──────────┘ └──────────┘  own CGO
                    (espeak-ng is core; classic espeak/RHVoice/piper optional)
```

- **`voicegod` (main)** — pure Go, links **no TTS library**. Owns: transports
  (Phase 3), the dispatcher (engine-plugin routing + per-(client,engine,voice)
  sequencing), the go-plugin **supervisor** (spawn/health/restart/shutdown), and
  the audio sink. The sink is the **only** CGO in main (libasound/libjack).
- **Each engine = a standalone `voicego-engine-<name>` binary**, a go-plugin gRPC
  plugin linking exactly one TTS library in its own process. Independently
  buildable and runnable. **When the optional classic espeak plugin is
  installed, it and espeak-ng coexist** — they are different processes, so the
  `espeak_*` symbol collision is impossible. The build-tag mutex is
  **removed**.
- **gRPC over go-plugin** carries the control plane (info/catalog/validate/cancel/
  shutdown) and the data plane (a server-stream of `AudioChunk`s with PCM + INDEX
  MARK + progress events). go-plugin negotiates the transport (a local socket) and
  the handshake.

### Out-of-process vs in-process — and why

| Layer | Placement | Rationale |
|-------|-----------|-----------|
| **Engines** | **out of process** (go-plugin gRPC) | symbol isolation, crash isolation, heterogeneous rates, polyglot-ready. Synthesis tolerates a gRPC hop (≈ hundreds of µs vs the ≤30 ms first-chunk budget). |
| **Sinks** (ALSA/JACK; native PipeWire added v2.3, dlopened) | **in-process**, plugin-ready interface | real-time audio timing is unforgiving — the JACK process callback and ALSA xrun avoidance cannot absorb subprocess scheduling jitter. Kept in main, behind a clean `sink.Plugin` interface so a future extraction is mechanical. |
| **Transports** (UNIX/TCP/mTLS) | **in-process**, plugin-ready interface | Phase 3 works and is frozen; no reason to move it. Behind a clean `transport.Plugin` interface for future bin-SSIP / gRPC-transport / custom protocols. |

The architectural principle: **all three boundaries get the same symmetric
interface shape** (Info / Open / Write·Stream / capabilities / format negotiation
/ Close). Engines are the only one realised as a real out-of-process plugin in
v2; sinks and transports are interface-only with in-process implementations.
"Plugin-ready" means the in-process implementations carry **no in-process-specific
magic in the core dispatcher** — wrapping them in gRPC later is drop-in.

## Shared contracts — `/pkg/api/`

```
pkg/api/engine/v1/   EngineService gRPC interface (engine.proto + generated)  — REAL plugin
pkg/api/sink/        sink.Plugin   Go interface (in-process impl in v2)        — plugin-ready
pkg/api/transport/   transport.Plugin Go interface (in-process impl in v2)     — plugin-ready
pkg/api/types/       shared types: PCMFormat, Language, Voice, Capabilities…
```

The three interfaces are deliberately **symmetric**. That symmetry is the
"plugin-ready" guarantee: the day we make a sink a real plugin, it is a
gRPC-proto + wrapper exercise, not a redesign.

### Engine gRPC contract (sketch — finalised in SPEC_V2)

```proto
service EngineService {
  rpc GetInfo(Empty)            returns (EngineInfo);
  rpc ListLanguages(Empty)      returns (LanguageList);
  rpc ListVoices(Empty)         returns (VoiceList);
  rpc Validate(VoiceConfig)     returns (ValidationResult);
  rpc Synthesize(SynthRequest)  returns (stream AudioChunk);   // streaming PCM
  rpc Cancel(CancelRequest)     returns (Empty);
  rpc Shutdown(Empty)           returns (Empty);
}
message SynthRequest { string text=1; string voice=2; string language=3;
                       int32 rate=4; int32 pitch=5; int32 volume=6;
                       bool ssml=7; string utterance_id=8; }
message AudioChunk   { bytes pcm=1; int32 sample_rate=2; int32 channels=3;
                       PCMFormat format=4; uint64 timestamp_us=5;
                       oneof event { IndexMark mark=10; Progress progress=11; } }
message EngineInfo   { string name=1; string version=2; string library_version=3;
                       Capabilities caps=4; }
message Capabilities { bool supports_cancel=1; bool supports_index_marks=2;
                       bool supports_ssml=3; bool supports_progress=4;
                       bool reentrant_synthesis=5; }
```

D1–D6 map onto this: `OUTPUT_MODULE` selects which engine plugin a request routes
to; cascade validation calls `Validate`/`ListVoices` across the plugin boundary
at startup; INDEX MARK rides the chunk stream; `utterance_id` backs `Cancel`. The
full proto, error model, and streaming/backpressure rules are SPEC_V2.

### Sink interface (in-process, plugin-ready)

```go
package sink
type Plugin interface {
    Info() Info
    Open(ctx context.Context, cfg Config) error
    SupportsStreamConfigurable() bool   // per-chunk input rate?
    Write(ctx context.Context, chunk AudioChunk) error
    Drain(ctx context.Context) error
    Cancel(ctx context.Context) error
    Close() error
}
```
`AudioChunk` carries `sample_rate`/`channels`/`format`; a `StreamConfigurable`
sink resamples each utterance from the engine's native rate to the device rate —
this is Variant C, now *natural*: the engine plugin is upstream and tags each
chunk. Optional additive extensions (`Diagnostics`, `EventSource`,
`PauseController` with `Caps.Pausable`; ADR-0006/ADR-0008) are type-asserted and
do not change the required method set. The interface must preserve **all** Phase 2 behaviour (JACK libsamplerate +
src_reset + ringbuffer drain barrier; ALSA snd_pcm_wait + drain + 3×buffer
silence-pad + −3 dB headroom + prepare-on-reuse). ALSA's heterogeneous-rate
handling becomes an *implementation detail behind the interface* and is solved
properly in v2 (Audio path, below), not patched.

### Transport interface (in-process, plugin-ready)

```go
package transport
type Plugin interface { Info() Info; Listen(addr string, o Options) (Listener, error) }
type Listener interface { Accept() (Connection, error); Close() error }
type Connection interface { io.ReadWriteCloser; PeerInfo() PeerInfo }  // PeerInfo carries mTLS cert id
```
UNIX/TCP/mTLS implementations live in `internal/transport/<name>/`. No behaviour
change from Phase 3; the interface mirrors the sink shape for future plugin-hood.

## Preserved vs changed

**Preserved (frozen):**
- **Phase 3 wire** — SSIP commands/replies, UNIX/TCP/mTLS, binary framing,
  X-PING/X-CAPABILITIES, X-ENGINES/X-LANGUAGES/X-VOICES (**282/283/284**), LIST
  OUTPUT_MODULES/SYNTHESIS_VOICES/LANGUAGES (**250/249/247**). Orca and
  spd-say keep working; deliberate divergences are documented in
  `docs/WIRE_DIVERGENCES.md` (canonical reply-code default, notifications
  default off, scoped STOP/CANCEL, additive `503 ERR ENGINE_DEAD`, etc.).
- **D1–D6** — engine selection via `SET OUTPUT_MODULE` (sd module == synthesizer
  == our engine plugin), cascade validation, scan-authoritative voices. v2.3
  keeps `SET OUTPUT_MODULE` engine-only and resolves the sink per request from
  internal request pin > enabled `[[engines.engine]].output_module` >
  `[defaults].output_module` (which may be `"auto"`); there is no SSIP verb
  that selects a sink.
- **Phase 2 audio** — JACK process-callback timing, libsamplerate, src_reset,
  ringbuffer drain barrier; ALSA xrun avoidance, drain, silence-pad, −3 dB
  headroom, prepare-on-reuse. Preserved inside the `sink.Plugin` implementations.
  The **sink build tags stay** (`alsa_real`, `jack_real`); v2.3 adds
  `pipewire_real` for the native in-process PipeWire `pw_stream` sink, which
  dlopens `libpipewire-0.3.so.0` and adds no hard `libpipewire` `DT_NEEDED`.
- **Engine semantics** — streaming synthesis, INDEX MARK, Validate, cascade —
  preserved as gRPC RPCs.

**Changed (Phase 1 engine surface):**
- Engine plugin interface: in-process Go interface → **gRPC EngineService**.
- Dispatcher: in-memory routing → **plugin-based routing** via the supervisor.
- Engine plugins: Go packages → **standalone `voicego-engine-*` binaries**.
- Build matrix: the espeak/espeak-ng build-tag **mutex is removed**; `voicegod`
  links **no TTS library**. (Sink build tags remain.)
- Sinks/transports: direct packages → behind `sink.Plugin` / `transport.Plugin`
  (in-process implementations; no behaviour change).

## Supervision, process lifecycle and shutdown

- **Engine process ownership.** Engine subprocesses are spawned on a single
  supervisor-owned OS thread pinned for the supervisor's lifetime
  (`runtime.LockOSThread`), because Linux delivers `PR_SET_PDEATHSIG` when the
  creating *thread* exits. Every child gets `Pdeathsig=SIGKILL`,
  `Setpgid=true` and a `WaitDelay`, so a `SIGKILL` of `voicegod` kills all
  engines and a bounded kill can address the whole engine process group
  (`kill(-pid, SIGKILL)`). Engine environments strip systemd
  activation/notification variables (`LISTEN_*`, `NOTIFY_SOCKET`,
  `WATCHDOG_*`), host `PLUGIN_*` handshake variables and stale magic-cookie /
  `VOICEGO_PLUGIN_CONFIG` values; go-plugin's synthetic handshake env overrides
  any host value, and `SkipHostEnv` is enabled so go-plugin does not re-append
  the raw host environment. Socket-activation descriptors are claimed
  (unselected closed, selected duplicated `CLOEXEC`) before eager engines
  start, so children never inherit the daemon's listening fd. The rest of the
  environment (HOME, PATH, locale, model paths) is preserved.
- **Runtime plugin sockets.** go-plugin's per-plugin UNIX socket directories
  (`plugin-dir*`) live under `<runtimeBase>/plugins` (0700), where
  `runtimeBase` is `$XDG_RUNTIME_DIR/voicego` when usable else
  `$TMPDIR/voicego-<uid>`, instead of shared `/tmp`. The supervisor holds an
  exclusive `flock` on `<runtimeBase>/plugins/.lock` for its lifetime; stale
  `plugin-dir*` entries older than process start, owned by our uid and not
  tracked by this supervisor are reaped only while that lock is held (never
  following symlinks). A second live instance that cannot take the lock uses a
  private per-owner isolated plugin runtime dir under `<runtimeBase>` and skips
  reaping rather than deleting a sibling daemon's directories. A clean shutdown
  removes remaining entries; a killed/abandoned Kill leaves its entry for the
  next startup reap.
- **Health, crash and restart.** Health pings are bounded by
  `HealthPingTimeout` (default 2 s, jittered 1–2 s cadence) and use ADR-0022
  classification: process exit/transport/non-SERVING errors are hard and feed
  the `CRASHED → RESTARTING` 1,2,4,8,16 s backoff; deadline/timeout-class errors
  are load-attributed when daemon timer lateness or probe overshoot exceeds
  250 ms (metric `engine_health_starved_total`, no streak change), otherwise
  require 3 consecutive non-starved failures + 8 s grace before a confirmed
  unresponsive timeout quarantine. A hung ping, process exit or dispatcher wedge feeds the
  same `CRASHED → RESTARTING` path with the 1,2,4,8,16 s backoff. Crashes are
  classified `exit`/`health`/`wedge`/`spawn` (a `RestartOnWedge` error wraps the
  wedge sentinel and logs `cause=wedge`); successful restarts are counted per
  engine and the unlabeled restarts total is derived as their sum, while the
  dispatcher's wedge request has its own trigger counter. The restart budget
  resets only after the engine stays READY for `StableResetAfter` (default
  60 s), so a crash-looping engine reaches `DEAD` quarantine (ADR-0014); the
  public state stays `DEAD` while bounded exponential cooldown probes run
  (terminal `DEAD` once the recovery budget is spent or recovery is disabled
  with `recovery_cooldown = "0s"`), and a probe that returns READY resets
  neither budget until the engine stays READY for 60 s. Each
  health-watcher generation owns a fresh `healthCrash` channel, so an abandoned
  watcher from a prior generation can never inject a stale crash after respawn;
  stopping a watcher drains the current-generation channel and bounds the wait
  (killing the plugin if it does not return). Bounded Kill
  times out into a process-group SIGKILL; a `Kill` goroutine that cannot be
  joined is abandoned with a counter and its runtime dir is left for startup
  reap. A launcher task already submitted always completes; shutdown fences new
  starts before taking the kill snapshot, kills any late-started process group,
  and bounds the launcher join by the shutdown context.
- **Phased shutdown.** `-shutdown-grace` (default 5 s) bounds the sequence:
  stop accepting → drain sessions → drain dispatcher → stop engines → close
  sinks → auxiliary stop. Each phase gets a budget derived from the remaining
  grace with reserves for later phases; the caller context is a hard upper
  bound and an already-expired context still initiates synchronous
  cancellations and process-group kills. Sink handles are closed only after
  workers and engines have stopped. Startup error paths after supervisor boot
  use a fresh bounded shutdown context, never a possibly-cancelled root ctx.
  A phase whose only errors are context deadline/cancel (budget exhaustion
  during an intentional stop, including zero-session `-shutdown-grace <= 0`)
  logs a WARN and leaves `phases_ok` true — exit 0; a genuine teardown error
  logs a WARN and makes `run` return an error — exit 1. Server `Serve`
  returning without shutdown and serve panics surface as a non-nil `run` error
  (non-zero exit) instead of a silent exit 0.
- **systemd integration.** When `NOTIFY_SOCKET` is set, voicegod sends
  `READY=1` after all accept loops are running, keeps `WATCHDOG=1` alive while
  the accept loops and supervisor are alive (ADR-0022: engine states never
  withhold keepalives; notify write errors retry up to 3 times, 1 s write
  timeout), and sends `STOPPING=1` on SIGTERM/SIGINT. With `LISTEN_FDS`/`LISTEN_PID` set it adopts
  the inherited UNIX listener (sidecar lock, socket-identity verification
  against the configured path, no unlink on Close) and falls back to a normal
  bind on PID mismatch. See `docs/CONFIG.md` §6.
- **Sink device events.** A sink plugin may optionally implement
  `pkg/api/sink.EventSource`; asynchronous `DeviceLost`/`DeviceReset` events
  mark the handle broken, revoke the active lease without calling into the
  dead backend, and let the next lease reopen a fresh handle, with
  `voicegod_sink_device_loss_total{module,kind}` recorded.
- **SIGHUP online reload and mTLS revocation.** `SIGHUP` is installed for the
  whole daemon lifetime and always triggers the serialized reload worker;
  repeated signals coalesce. Each pass runs the independent mTLS reload first
  via `ReloadWithResult` even when mTLS is disabled, recording
  `last_reload.mtls.outcome` as `unchanged`, `reloaded`, `failed`, `disabled`
  (mTLS not configured), or `skipped` (pass cancelled). The worker then
  re-reads and validates the effective config from the recorded `config_path`
  (active non-reloadable sections plus candidate reloadable sections);
  reloadable `[engines]`, `[defaults]`, routing, and per-engine
  `output_module` changes are applied by an atomic snapshot swap and engine
  reconcile (new/replaced eager engines are staged before commit; retired
  engines drain asynchronously). `[server]`, `[transports.*]`,
  `[ssip.limits]`, `[mtls]` structure, the `[[include.output]]` set, and
  output endpoint files are classified as restart-required and reported in
  `last_reload.restart_required` / `restart_required_files`; those settings
  stay on the active snapshot until a daemon restart, and a candidate whose
  only changes are restart-required is still accepted. Load, validation,
  preparation, or dispatch-precondition failures reject the reload and leave
  the active snapshot untouched. Every attempt increments `generation` and
  rewrites the daemon-owned `runtime.json`; no daemon restart or fsnotify
  watcher is involved. The shipped systemd unit carries
  `ExecReload=/bin/kill -HUP $MAINPID`. A reload that revokes live sessions
  snapshots and removes them under the session lock without holding
  `reloadMu`, then closes their connections asynchronously within a bounded
  wait; it writes no in-band `402` and the normal session deregistration path
  runs. (TLS handshake rejection still replies
  `402 ERR TLS HANDSHAKE FAILED`.)
- **Observability and logging.** Optional `[server].metrics_addr` and
  `[server].pprof_addr` are env-expanded/validated (loopback by default) and
  bound synchronously after config validation and before engine boot; a bind
  failure is fatal and the actual bound address is logged at INFO. The metrics
  endpoint serves only cached `/metrics`; `pprof_addr` keeps
  `/debug/pprof/*`, `/debug/wedge` and the deprecated `/metrics` alias.
  `log_format` selects text or JSON on stderr; DEBUG command breadcrumbs are
  redacted and repeated debug lines are rate-limited (see
  `DESIGN_OBSERVABILITY.md`).

## Crash isolation + restart policy

A plugin process dying is detected automatically by go-plugin (gRPC connection
lost). The supervisor restarts with **exponential backoff (1s, 2s, 4s, 8s, 16s),
max 5 attempts**, then marks the engine **dead**, logs at critical, and keeps
serving the other engines (graceful degradation — the screen reader does not go
silent because one engine misbehaves). A SPEAK routed to a dead engine returns a
clean SSIP error, not a hang.

Health checks are bounded by `HealthPingTimeout` (default 2 s) using a
context-bound gRPC health `Check` with ADR-0022 error classification,
self-starvation discrimination and hysteresis; stopping the health watcher
cancels an in-flight ping and is itself bounded (kill the plugin if the watcher
does not return). `KickSpawn` uses a buffered, non-blocking coalescing request, so the
SSIP session loop never blocks on a spawning or backing-off manager.

### Panic containment

A panic must degrade only the actor it happened in. `internal/safego` recovers,
counts and logs (value and stack) at every goroutine boundary of the daemon:

| Boundary | Effect of a panic |
|---|---|
| SSIP command handler | `502 ERR INTERNAL` for that command; the session keeps serving |
| session goroutine / session writer op | that session (or that one reply) only |
| accept loop | logged, loop re-entered |
| triple worker, per request | terminal error event for that message; the worker keeps serving |
| triple worker loop itself | worker retired, queued messages cancelled, next SPEAK spawns a new one |
| Recv pump | stream error for that request |
| plugin manager step, health watcher | routed into the normal CRASHED / restart / DEAD path for that engine |
| ALSA / JACK sink writer command | the call returns `ErrWriterPanic`; the dispatcher then reopens the sink |

Engine plugins are separate processes and are not covered here: a panic there
already ends in the supervisor's restart policy.

### Sink lifecycle

Each configured output module has one Output Arbiter (`internal/dispatch/arbiter*.go`).
A control goroutine owns the state machine (closed, opening, open, recovering,
closing), the lease wait queue and open/backoff/close policy; a single device
executor goroutine is the only caller of `Write`, `Drain`, `Cancel` and
`Close`, and a helper goroutine runs `Open` so a hung backend can be abandoned.
Triple workers acquire a per-utterance lease when their first PCM chunk
arrives, so cross-engine speech to one module is serialised (priority + aging
ordered), and `IMPORTANT` can preempt an active non-`IMPORTANT` lease after
running residual `Cancel`. Leases also support `Pause`/`Resume` (ADR-0008): the
arbiter calls the optional `sink.PauseController` on its device executor while
the worker stops reading; sinks without it use the host fallback (stop writing,
hold the lease). Startup sink prewarm (`[server].sink_prewarm`, default true)
runs asynchronously before `Serve` at `sink_prewarm_rate_hz` (default 22050) and
the default engine's advertised `DefaultFormat` when it is mono (S16LE or
F32LE); it follows the default engine's resolved sink route (for `"auto"` it
tries the candidate chain and sticks to the first sink that opens) via
`PrewarmSinkForEngine`, shares the single in-flight `Open` with an early SPEAK
and is skipped when the module is not stream-configurable or the engine format
is unknown or non-mono (see `DESIGN_OBSERVABILITY.md` §2 for the prewarm
metrics/degradation model). An `"auto"` route is fixed to loaded sinks in the
order `pipewire -> alsa -> jack2 -> null`: a one-shot boot probe picks each
source's initial sticky sink; request-time acquisition/open failures fall back
to the next candidate (never on cancellation/deadline, `ErrSinkStuck` or
`ErrFormatMismatch`), log WARN `voicegod: output module fallback` and count
`voicegod_sink_fallbacks_total{from,to}`; explicit sink names never fall back
and there is no mid-utterance fallback after a lease is acquired.
The `Open` runs under the dispatcher's lifetime
context and never under a request context, so a STOP during the first open
cannot poison it. The attempt is bounded by the arbiter itself
(`sink_open_timeout_ms`, default 1500 ms), because some backends ignore the
context. While the device
is down a SPEAK therefore fails after at most that long. On **text** sessions
any post-admission asynchronous failure is delivered as a terminal `703
CANCELED` event for the message id (a bare `502`/`503` would desynchronise
stock libspeechd clients; see `docs/WIRE_DIVERGENCES.md`); in
**binary-framing** sessions the reply carries the message id on continuation
lines, e.g. `502-<msg_id>` / `502 ERR INTERNAL` or `503-<msg_id>` / `503 ERR
ENGINE_DEAD`, like `225`. Pre-admission enqueue failures are instead a
synchronous single-line `502 ERR QUEUE FULL` / `502 ERR SERVER SHUTTING DOWN`
/ `502 ERR INTERNAL` in both framings. A
timed-out Open is abandoned; while it is still pending further
SPEAKs fail immediately instead of piling up more Opens, and if it ever
succeeds its handle is closed so the next attempt starts clean. A failed open
is remembered only until an exponential backoff (100 ms doubling to 2 s)
elapses; calls inside the window fail fast, later calls retry. A `Write` or
`Drain` error that is not a cancellation drops the handle and the next SPEAK
reopens the device, after the old handle has finished closing. This covers an
audio-server restart or an unplug. A sink handle is single-use, so reopening
builds a fresh one through `dispatch.Config.SinkFactory` (wired to
`internal/sink/factory` in `voicegod`).

On stream failure, `Write`/`Drain` errors and `Recv` errors the dispatcher now
calls `sink.Cancel` so residual device audio is dropped before the next
utterance; a cancelled `Drain` also calls `sink.Cancel(context.Background())`
before `OnCancel`. `streamChunks` returns the opened sink on Recv-error and
cancel outcomes (not only clean-end) so the caller can run that terminal
operation. `Server.Shutdown` initiates teardown once and lets every caller
wait on the shared drain with its own context, so the graceful session drain
still runs after the cancelled-context close watcher.

**Sink ownership status (landed).** The per-module Output Arbiter implements
[`docs/adr/0001-output-sink-ownership.md`](adr/0001-output-sink-ownership.md):
one handle per output module, leases with drain/cancel/release fencing,
residual `Cancel` guaranteed before the next lease's first `Write`, close
fencing (no `Close` under a live operation), device-loss reopen, and
wedged-op containment (`ErrSinkStuck`: refused new leases fail fast until
the stuck op returns and the handle is rebuilt; on the SSIP wire a
post-admission failure is terminal `703` on text sessions and an id-carrying
`502` on binary sessions).

### Dispatch queue and ordering status

The per-triple pending queue is the five priority-lane slices themselves,
guarded by one worker state mutex; `pending <= [server].queue_size` is a hard
bound (`resident <= queue_size + 1` including the active request). Overflow
returns `ErrQueueFull` synchronously with no side effects, and the session
replies single-line `502 ERR QUEUE FULL` with no `225` or 7xx event. Spoken
priorities are selected by effective lane (one lane of aging per 5 s of
residence, injectable clock for tests) with FIFO by admission sequence; aging
never changes declared priority for preemption. Strictly higher priority
classes preempt lower ones per `types.Preempts` (per triple), and `IMPORTANT`
can preempt the active request and the device lease. `STOP`/`CANCEL` accept
`self` (default), `all`, or a numeric client UID per
[`docs/adr/0002-bounded-priority-queue.md`](adr/0002-bounded-priority-queue.md)
and [`docs/WIRE_DIVERGENCES.md`](WIRE_DIVERGENCES.md).

The `225` barrier is enforced by `Dispatcher.Enqueue(ctx, req, onAdmitted)`:
the callback runs under the worker state lock after admission and before the
worker is woken, so `225 OK MESSAGE QUEUED` is queued ahead of any
`700`/`701`/`702`/`703`/error for that message id. EventSink callbacks are
never invoked under the queue lock; preempted queued requests get their `703`
after the lock is released. On an enqueue failure no `225` is queued and the
session sends a synchronous single-line `502` with no dispatcher events. This
does not close the stock Python client's own callback registration race.

### STOP vs CANCEL and the following SPEAK

Per the ADR-0002 Amendment 1 semantics, `STOP` is **active-only**:
`StopClient`/`StopAll` cancel the current active request(s) of matching triples
under each worker's state lock and clear the matching pause gate(s); queued
requests and workers stay intact. A queued request admitted before `STOP`
therefore still runs later (`701`/`702`), and a `SPEAK` after `STOP` joins the
same worker behind surviving queued work. `CANCEL` retires matching workers
(`CancelClient`/`CancelAll`): the worker leaves the workers map, pending lanes
are drained with one `703` each, the active request is cancelled, and the pause
gate is deleted — a subsequent `SPEAK` spawns a fresh worker. A request that is
already active (popped, even before `701`) is cancelled by either verb and emits
exactly one terminal `703`; messages accepted after `CANCEL` never see it.
Clients stop or cancel by `self`, `all`, or numeric client UID; numeric
arguments are never interpreted as message ids.

## Audio path under v2

- **Sinks:** in-process `null`, native `pipewire` (v2.3, stereo `f32le`/`s16le`
  device stream, optional target node, resampling, pause/diagnostics/device
  events, `libpipewire-0.3.so.0` dlopened), `alsa` and direct `jack2`. Sink
  selection is config-only: request pin > per-engine override > `[defaults]`
  with optional `"auto"` chain and sticky fallback; SSIP `SET OUTPUT_MODULE`
  selects only the engine.
- **Sample-rate:** each engine plugin tags every `AudioChunk` with its native
  rate; the sink resamples per-stream to the device rate (Variant C, natural).
- **ALSA heterogeneous rate** — solved properly now that it is an implementation
  detail behind `sink.Plugin`: the ALSA implementation reconfigures per-utterance
  (or resamples) while preserving the Phase 2 sequencing; verified by owner
  real-hw listening, not asserted blind.
- **JACK timing preserved** — the process callback stays in the main process; no
  subprocess jitter touches the RT path. libsamplerate + 0-allocation hot path
  preserved.

## Trade-offs

| Axis | Monolith | v2 (engine plugins) |
|------|----------|----------------------|
| Crash blast radius | whole server (silence) | one engine; supervisor restarts; others serve |
| C-symbol isolation | shared; collisions | total — separate processes; optional classic espeak + core espeak-ng can coexist |
| Heterogeneous rates | one pinned format | per-chunk rate; sink resamples |
| Third-party engines | must be Go, linked in | any language speaking the gRPC contract (v2 ships Go-only) |
| Standalone debug | no | yes — run an engine binary directly |
| Per-synthesis latency | in-proc call | + a gRPC hop (≈ hundreds of µs; ≤30 ms budget safe) |
| Memory | one process | N+1 processes (each loads its own lib/models) |
| Build/deploy | one tagged binary | `voicegod` + N engine binaries (systemd, plugin dir) |
| Framework risk | n/a | go-plugin proven at Terraform/Vault scale |

The real costs: a gRPC hop per request + PCM streamed over it (sized against SPEC
§13 in SPEC_V2; go-plugin streams large payloads routinely), and a +1 binary per
engine (deployment doc covers the plugin dir + systemd). Both accepted.

## Precedent

- **speech-dispatcher** (what voicego replaces): spawns one **module process per
  synthesizer** (`sd_espeak`, `sd_rhvoice`, …), separate executables, server↔
  module over pipes. v2 is the same topology with a modern framework (gRPC) and a
  proven plugin layer (go-plugin). voicego already keeps `refs/speech-dispatcher`
  as the behavioural reference — we are converging on the incumbent's design.
- **Terraform / Vault / Nomad**: proof that `hashicorp/go-plugin` + gRPC is a
  sound, scalable basis for directory-discovered out-of-process plugins.
- **Festival** (monolithic in-process Scheme — a faulting voice can down the
  server; no isolation) and **pico-tts** (a pure library; no multi-engine, no
  isolation) mark the cautionary end: a multi-engine *dispatcher* wants process
  isolation.

## Scope (v2)

In: the **four existing engines** (espeak, espeak-ng, rhvoice, piper) migrated to
plugins; the go-plugin supervisor; the engine SDK; the sink/transport interface
refactor (in-process); plugin discovery + config.
Out (deferred): new engines (kokoro/matcha); sinks/transports as *real* plugins
(interfaces only in v2); polyglot engines (the contract is language-agnostic, but
v2 ships Go-only); GPU execution providers. (A native in-process PipeWire
`pipewire` sink landed in v2.3; see "Audio path under v2".)

## Decisions recorded (owner)

- Framework = `hashicorp/go-plugin`, **gRPC mode** (streaming PCM). Not a
  hand-rolled RPC.
- Engines **fully out of process**; sinks + transports **in-process but
  plugin-ready** behind symmetric interfaces.
- `voicegod` main links **no engine CGO** — sinks (ALSA/JACK) are the only CGO.
- Plugin discovery = directory scan + config override; handshake = go-plugin
  magic cookie. **v2.2 search order** (first match by `<name>` wins):
  `[engines].plugin_dir` if set (optional, prepended), per-user
  `$XDG_DATA_HOME/voicego/plugins` (fallback `$HOME/.local/share/voicego/plugins`),
  `/usr/local/libexec/voicego/` (local admin override), then
  `/usr/libexec/voicego/` (distro packages, the packaged default). Resolved
  binaries and their parent dirs must not be group/world writable, unconfigured
  binaries are never executed, and each `[[engines.engine]]` entry has
  `validate = "warn"` (default) or `"strict"`; see `docs/PLUGIN_CONTRACT.md` §2.
- **Plugin binary naming = `voicego-engine-<name>`** (`voicego-engine-espeak-ng`,
  `voicego-engine-rhvoice`, `voicego-engine-piper`, `voicego-engine-espeak`).
- Crash policy = exponential backoff (1/2/4/8/16 s), max 5, then mark dead.
- Sample-rate = per-chunk metadata; sink resamples; ALSA solved properly.
- Branch `voicego-v2`; `master` and `pre-pivot-snapshot` untouched; commits in the
  owner's name, multi-commit per sub-phase; merge → master + tag at completion
  (historical process note).

### Later decisions (2026-12 supervision/conformance waves)

Recorded in full as ADRs in `docs/adr/` (index: `docs/decisions.md`):

- **ADR-0001 / ADR-0002 — accepted and landed:** per-module Output Arbiter and
  the single bounded per-triple priority queue with aging/preemption; see the
  "Sink lifecycle" and "Dispatch queue and ordering status" sections below.
- **ADR-0003 — plugin process lifecycle:** `Pdeathsig` + `Setpgid`, pinned
  launcher thread, bounded group kills, sanitized child env with
  `SkipHostEnv`, per-daemon runtime plugin dirs, `StableResetAfter=60 s`, and
  per-phase `-shutdown-grace` shutdown budgets.
- **ADR-0004 — systemd service integration:** `Type=notify` readiness,
  watchdog, `STOPPING=1`, runtime/state dirs, limits/sandbox, optional UNIX
  socket activation with `LISTEN_FDS`/`LISTEN_FDNAMES` claim before engine
  spawn and explicit mTLS+activation rejection. Amended by ADR-0014 and
  ADR-0022: the keepalive gate is server accept loops + `Supervisor.Alive()`
  (engine states never withhold it); `Supervisor.Healthy()` is diagnostic.
- **ADR-0005 — zero-downtime restart / session handoff non-goal:** restart
  resilience comes from socket activation + bounded drain; live connections
  and in-flight speech are not migrated.
- **ADR-0006 — optional sink device events/diagnostics:** `EventSource`
  (`DeviceLost`/`DeviceReset`), `Diagnostics` (`Underruns`), and arbiter
  reopen/metrics behaviour.
- **ADR-0007 — engine plugin contract v1 (MAJOR 1, current MINOR 3):**
  additive-only minor policy, effective minor `min(host, plugin)`, strict mono
  S16LE/F32LE PCM (ADR-0007 §2.5), discovery/permissions/env isolation,
  optional `plugin_dir`/`config`, wired `validate = "warn"|"strict"`, eager
  warmup, and the public developer surface (`PLUGIN_CONTRACT.md`,
  `PLUGIN_DEV.md`, `voicego-plugin` CLI, `enginetest`,
  `examples/external-engine/`). The original 1.2 freeze treated capability
  bits as advisory; **ADR-0014 amended the contract to MINOR 3 / SDK 1.3.0**:
  capability bits are normative host behaviour (`Cancel` RPC only when
  `supports_cancel=true`, host SSML stripping and spelling clear, unadvertised
  marks/progress dropped, `reentrant_synthesis` deferred and still
  serialised, lazy `supports_voice_type` conservative false), and
  `EngineInfo.default_punctuation` (field 11) feeds `GET PUNCTUATION`.
- **ADR-0008 — behavioural `PAUSE`/`RESUME` landed:** scoped `211`/`212`,
  per-client level-triggered dispatcher gate, notification-gated `704`/`705`
  events, attempt-scoped pre-Write abort and attempt-unique utterance IDs
  (`u-<client>-<msg>-<attempt>`), and the optional `PauseController` sink
  contract (ALSA hardware pause with drop fallback, JACK RT paused gate, null
  no-op, host fallback). A paused in-audio lease holds its output module until
  resume/STOP/CANCEL/preemption/device loss/shutdown (documented limitation).
- **ADR-0009 — `BLOCK` grouping landed in v2.8.5 (Amendment 2):**
  per-connection `blockGID` from a server-wide monotonic source,
  `260`/`330`/`261`/`331` replies, probe-confirmed `332` in-block gate,
  `Request.GroupID` snapshot, group-aware equal-priority `TEXT`/`NOTIFICATION`
  eviction (one `703` per evicted pending victim), immediate-cancel
  `NOTIFICATION` (`225` before `703`) and session default priority `MESSAGE`
  (stock parity; Q4 closed from the stock speech-dispatcher 0.12.0 probe).
  Full `HISTORY` remains minimal (only `HISTORY GET CLIENT_ID`), and
  strict-higher `types.Preempts` parity is a follow-up. See `SSIP_VERBS.md`,
  `docs/WIRE_DIVERGENCES.md`, and `docs/ENGINE_CONTRACT.md` §8b.
- **ADR-0014 — engine reliability and contract v2.4 (Amendment 1):**
  recoverable `DEAD` quarantine with bounded exponential cooldown probes
  (`[engines]` `recovery_cooldown` default `10s`, `recovery_cooldown_max` `5m`,
  `recovery_max_attempts` `5`, `0s` disables, `-1` unlimited), public state
  stays `DEAD` while probing (fast `503`/`703`, catalog retained, atomic
  replace on success, no warmup), stability-coupled budget reset after 60 s
  READY, terminal give-up for hard failures (ADR-0022 removed the terminal
  all-`DEAD`/`EXCLUDED` watchdog escalation: the keepalive gate is server
  accept loops + `Supervisor.Alive()`, and timeout-class failures never reach
  terminal), recovery metrics; contract MINOR 3 / SDK 1.3.0 with
  normative capability bits, `default_punctuation`, `ValidateCatalog` and
  `--lint`, `GET PUNCTUATION` plugin default, synchronous `SPEAK` UTF-8
  validation (canonical `501` / legacy `412`), and `CGoExecutor`
  double-`Start` error, panic recovery and bounded `Stop`/`StopContext`.
  Amendment 1 adds per-generation crash mailbox/publication fencing and
  client-bound `RestartOnWedgeClient`; wire and config unchanged.
- **Explicit non-goals** (see `docs/ROADMAP.md`): D-Bus Spiel, subprocess sinks
  and transports, GPU execution providers, live session/engine handoff.

## Open questions → SPEC_V2

Most of the items below were resolved by `SPEC_V2.md` (§4.4–§4.6, §7, §11),
`docs/PLUGIN_CONTRACT.md`/ADR-0007/ADR-0014 (plugin contract 1.3, external
extensibility and developer tooling), and the implementation; the original list
is kept as the pivot record.

- The full `engine.proto`: messages, error model, and the **streaming +
  backpressure** rules for `Synthesize` (chunk sizing, flow control, mid-stream
  `Cancel` via `utterance_id`, INDEX MARK / progress interleaving).
- Supervisor lifecycle states (discovered → handshaking → ready → busy → crashed →
  restarting → dead) and transitions; graceful-shutdown ordering.
- Plugin discovery (the `voicego-engine-*` dir, config override) and the
  handshake/version/capability negotiation specifics.
- Configuration model (`voicego.toml` `[engines]`, per-engine sections, paths,
  permissions, enabled/exclude).
- How cascade validation + the X-/LIST catalogs aggregate across the plugin
  boundary at boot.
- The engine SDK surface (`pkg/sdk/engine/`) and a stub/silence engine for tests.
- Latency-budget verification for the gRPC + PCM-streaming path vs SPEC §13.
- v1 → v2 migration for any existing operator configs.
- **Two-layer socket model** to make explicit: Layer 1 = clients (Orca/spd-say) ↔
  `voicegod` over SSIP (Phase 3 transports); Layer 2 = `voicegod` ↔ engine
  plugins over gRPC (go-plugin). Separate concerns, separate addresses — no
  confusion between the SSIP socket and the plugin sockets.
- **Plugin protocol versioning**: a semver policy (major = breaking, minor =
  additive); a `protocol_version` field in the handshake / `EngineInfo`;
  behaviour on mismatch (fail-loud vs graceful-skip vs degraded mode); and SDK
  versioning for third-party plugin authors.
- **Plugin debugging tooling**: gRPC reflection enabled in debug builds; a stub
  engine plugin for the integration harness (emits silence PCM, configurable to
  simulate crash / slow / error); `grpcurl` examples (→ DEPLOYMENT.md); and how
  to run an engine plugin standalone (without `voicegod`) for development.
```
