# voicego — Architecture Specification

> Status: v1 draft, owner decisions integrated.
> Remaining OPEN questions in §11 — resolve before coding.

## 1. Mission

voicego is an SSIP-compatible TTS server in Go, replacing speech-dispatcher
on Linux. Compared to the C original it targets:

- modern multi-core hardware (≥4 cores, ≥8 GB RAM as common baseline)
- sub-30 ms p99 first-chunk latency
- true parallel synthesis across independent (engine, voice) pairs
- a clean modular plugin architecture for engines and audio sinks

Compatibility: voicego speaks SSIP over a UNIX domain socket, so existing
SSIP clients (Orca, screen readers, a11y tools) work unmodified.

## 2. Wire Protocol

### 2.1 Text protocol (v1)

Superset of SSIP. All standard SSIP verbs supported. voicego extensions:

- `LIST MODULES` — enumerate loaded speech modules
- `LIST LANGUAGES <module>` — languages exposed by a module
- `LIST VOICES <module> <lang>` — voices for (module, language)
- `LIST OUTPUT_MODULES` — enumerate loaded audio sinks

Further extensions documented here as added.

### 2.2 Binary protocol (v2, deferred)

**Same protocol, same parser, framing-only delta.** SSIP semantics and
verbs preserved verbatim; wire format switches from newline-terminated
ASCII to length-prefixed binary frames. Implementation is a thin codec
layer above the existing parser, not a separate protocol. Owner has
prior experience implementing this; deferred to v2 to keep v1 focused.

## 3. Client Model

- Each connection gets a `client_id` (server-assigned or set via SSIP
  `SET SELF CLIENT_NAME`).
- Clients are isolated: no shared mutable state across clients.
- Within one client, multiple (engine, voice) pairs may synthesize **in
  parallel** (see §5).

## 4. Module System

Two plugin kinds — speech modules and audio output modules — both with
the same shape: a Go interface plus a config file at a fixed path.

### 4.1 Speech modules

Path: `modules/speech/<engine_name>/`

Layout:
```
modules/speech/<engine>/
  config.toml        # engine config (defaults, voice list, bounds)
  voices/            # engine-managed assets (.onnx for piper, etc.)
```

Required Go contract (exact names):
- `Name() string` — unique engine identifier
- `Languages(ctx) []string`
- `Voices(ctx, lang) []Voice`
- `Synthesize(ctx, req SynthRequest) (<-chan AudioChunk, error)` — streaming
- `ParamBounds() ParamBounds` — min/max per parameter
- `Normalize(req SynthRequest) SynthRequest` — module clamps + converts
  (e.g. int from wire → float for engine)

Rules:
- Engine names unique. Two modules with the same `Name()` = fatal config error.
- Module owns parameter conversion. Wire is int; the engine sees what
  the engine wants.
- Module owns voice caching/loading (see §6).
- Module never blocks on audio output — it produces PCM chunks, voicego
  routes them to the active sink.

### 4.2 Audio output modules

Path: `modules/output/<sink_name>/`

Contract:
- `Name() string` — e.g. `alsa`, `jack2`, `pulse`, `oss`, `pipewire`
- `Open(ctx, cfg) (Sink, error)`
- `Sink.Write(ctx, AudioChunk) error`
- `Sink.Close() error`

Same uniqueness rule as speech modules.

## 5. Queues, Concurrency, Parallelism

### 5.1 Queue topology

For every active triple `(client_id, engine, voice)` voicego maintains
one priority queue with the standard SSIP priorities:

`IMPORTANT`, `MESSAGE`, `TEXT`, `NOTIFICATION`, `PROGRESS`

Queues for different triples are independent goroutines reading from
their own channels. This is the source of parallelism — N independent
triples synthesize in parallel, bounded by engine pool size and sink
capacity.

### 5.2 Cancellation

Every long operation accepts `context.Context`. Client disconnect or
SSIP cancel propagates `ctx.Done()` to engine, sink, and queue workers.

### 5.3 Backpressure

Each queue has a bounded buffer. Overflow returns an SSIP error to the
client (never drop silently). Audio sinks apply backpressure upward —
synth goroutine blocks on a full sink channel, cancellable via ctx.

## 6. Voice Loading

### 6.1 Defaults
- Lazy load on first use.
- LRU pool per engine with configurable size (default 1).
- Pushing voice N+1 evicts the oldest unused voice.

### 6.2 Preload
Per voice (or per engine) `preload = true` in config → load at server start.

### 6.3 Sharing across clients — DECIDED 2026-05-24 (was OPEN-1)

**(A) Shared model, per-request inference context** is the default.

Voice models (piper `.onnx`, espeak data tables, etc.) are read-only after
load. Each synth call creates its own inference context against the shared
blob. No copies, no locks on the model itself.

**(B) Per-client copy** remains a fallback for engines that physically
cannot share. Engine module declares its supported mode via the contract.

## 7. Configuration

### 7.1 Format

**TOML.** Rationale: simpler than YAML (no anchors, no indent hell),
well-supported in Go (`github.com/BurntSushi/toml`), familiar to Linux
users (systemd, cargo).

### 7.2 Root config

Path: `/etc/voicego/voicego.toml` (system) or
`$XDG_CONFIG_HOME/voicego/voicego.toml` (user).

Modules not referenced in the root config are not loaded.

```toml
[server]
socket     = "$XDG_RUNTIME_DIR/voicego.sock"
log_level  = "info"
pprof_addr = "127.0.0.1:6060"

[defaults]
engine        = "espeak"    # must reference a loaded module
language      = "ru"
voice         = "ru"
output_module = "jack2"     # must reference a loaded sink

[defaults.params]
rate   = 50
pitch  = 50
volume = 100

[[include.speech]]
path = "modules/speech/espeak/config.toml"

[[include.output]]
path = "modules/output/jack2/config.toml"

[[include.output]]
path = "modules/output/alsa/config.toml"
```

### 7.3 Per-engine config

```toml
name          = "espeak"
output_module = "jack2"      # optional override of [defaults]
pool_size     = 1             # voices kept in memory

[params.bounds]
rate.min   = 0;   rate.max   = 100
pitch.min  = 0;   pitch.max  = 100
volume.min = 0;   volume.max = 100

[[voices]]
name     = "ru"
language = "ru"
preload  = true
```

### 7.4 Validation at startup
- Default engine must reference a loaded speech module → else fatal.
- Default output module must reference a loaded sink → else fatal.
- Default voice/language must exist in the default engine → else fatal.
- Duplicate engine names across modules → fatal.

### 7.5 Validation at request time
- Unknown engine → fall back to default + log warn.
- Unknown voice/language in an engine → fall back to engine's default + log warn.
- Out-of-bounds parameter → clamp to bound + log debug.
- **Never panic on client input.**

## 8. Engine modules — v1 set

### 8.1 espeak (vanilla) — first module — DECIDED

**Implementation: CGO bind to `libespeak.so.1`.** No fork, no exec,
no IPC, no PCM framing problem — all synthesis runs in voicego's
address space.

Confirmed on owner's Debian 13:
- package: `espeak 1.48.15+dfsg-3+b2`
- library: `/lib/x86_64-linux-gnu/libespeak.so.1`

Key API points:
- `espeak_Initialize(output, buflen, path, options)` — once per process
- `espeak_SetSynthCallback(callback)` — receive PCM chunks
- `espeak_Synth(text, ...)` — synthesize
- `espeak_SetVoiceByName(name)` / `espeak_SetVoiceByProperties(...)`
- `espeak_Cancel()`, `espeak_Synchronize()`, `espeak_Terminate()`

Concurrency note: vanilla espeak's library has process-wide global
state — only one synth at a time per process. With (A) shared-model
voice loading (§6.3), parallelism for THIS engine is limited to 1.
For higher parallelism in espeak, the design should consider either
running espeak through a worker goroutine with a serial queue, or
deferring multi-stream needs to espeak-ng (which is reentrant) when
that module is added in §8.3.

### 8.2 piper (v1.1+)
ONNX-based neural TTS. `onnxruntime-go` binding. `.onnx` voice models
under `modules/speech/piper/voices/<lang>/<voice>.onnx`. Models are
read-only blobs — natural fit for (A) shared-model concurrency.

### 8.3 espeak-ng, silero, RHVoice, festival — future
Same module contract; implementation deferred.

Note on espeak-ng: `libespeak-ng.so.1` is also present on owner's
machine. Once §8.1 vanilla espeak validates the contract, espeak-ng
becomes the natural second engine — reentrant, modern, actively
maintained. CGO binding pattern carries over.

## 9. Audio output modules — v1 set

### 9.1 ALSA — compatibility tier
libasound via CGO. Always available as compatibility tier. Real latency
50–150 ms when stacked through dmix/aloop bridges (see owner setup in §9.2);
this is the compat path, not the perf path. SPEC §13's ≤30 ms p99 target
is met by the JACK path (§9.2), not this one. `snd_pcm_drain` lies through
dmix/aloop/jackd — voicego's ALSA sink mirrors the speech-dispatcher
`alsa.c:747-749` workaround (busy-poll `snd_pcm_avail` + silence-pad).

### 9.2 JACK2 — latency tier
libjack via CGO. Owner-required. Verified owner setup (2026-05-24):
`jackd -R -P70 -dalsa -dhw:1 -r48000 -p1024 -n3` holds hw:1 exclusively.
ALSA-only clients reach jackd through a snd-aloop bridge
(`aduplex` plug → `Loopback,0,0` → `alsa_in` → JACK).
voicego's JACK sink connects directly via libjack to
`system:playback_1,2` — the only path that achieves SPEC §13's
sub-30 ms first-chunk latency.

### 9.3 PipeWire, Pulse, OSS — future
PipeWire deferred per owner: their stack does not need it. Will be added
once non-JACK Linux desktops become a deployment target.

## 10. Observability

- Structured logs via `log/slog`. Levels: debug, info, warn, error.
- pprof HTTP endpoint on `pprof_addr` (default 127.0.0.1:6060).
- Latency histograms for: queue dwell, first-chunk synth, sink write.
- Optional Prometheus `/metrics` endpoint.

## 11. OPEN architectural decisions

All §11 OPENs are now CLOSED. Listed below for historical reference.

### Closed decisions
- **OPEN-1** (voice sharing model, §6.3) — DECIDED 2026-05-24: **(A) shared
  model + per-request inference context.** Voice models are read-only after
  load; each synth call creates its own inference context against the shared
  blob. Engines with process-wide global state (vanilla espeak, §8.1)
  serialize internally inside their module; the rest of voicego stays
  parallel. Engine modules declare (A)/(B) capability via the engine
  contract; (B) per-client copy remains a fallback for engines that
  physically cannot share.
- **OPEN-5** (hot reload of module configs via SIGHUP) — DECIDED 2026-05-24:
  **deferred to v2.** Rationale: speech-dispatcher does not hot-reload, so
  compatibility is preserved; voicego idle RSS ≤30 MB with lazy voice load
  and SSIP-client auto-reconnect makes restart cheap; hot-swap of plugin
  set, in-flight synth, and LRU voice pool is non-trivial lifecycle work
  that v1 does not need to absorb. v1 reads config at startup only; config
  changes require `systemctl restart voicego` or equivalent.
- **OPEN-2** (espeak implementation) — DECIDED: CGO to libespeak.so.1, see §8.1.
- **OPEN-3** (PipeWire in v1) — DECIDED: deferred, see §9.3.
- **OPEN-4** (binary protocol framing) — DECIDED: deferred to v2 as framing-only delta, see §2.2.

## 12. Out of scope for v1
- HTTP / REST API
- Web UI or dashboards
- Non-Linux audio sinks (CoreAudio, WASAPI)
- Cross-language client SDKs (clients use SSIP wire protocol)

## 13. Performance targets — locked in
- First-chunk latency, default voice, hot pool: **p99 ≤ 30 ms**
- Throughput: N parallel (client, engine, voice) triples synthesize at
  ~N× single-stream throughput up to NumCPU
  (caveat: per-engine concurrency depends on engine reentrancy — see §8.1)
- Memory: server idle (no voices loaded) ≤ 30 MB RSS
- Zero allocations per request on the hot path (verify: bench + pprof)
