# voicego architecture anamnesis

- **Date:** 2026-12-19
- **Author:** architect (read-only assessment)
- **Baseline:** branch `main`, commit `d049868`; 20 commits in history (baseline `3a0f1f2` plus 19 fix commits dated 2026-10-12)
- **Size:** 32 Go packages, 39,501 non-test LOC, 39,023 test LOC in 148 `_test.go` files
- **Toolchain inspected:** project-local Go 1.24.4 (`.toolchain/go`); module `voicego`, `go 1.24.0`
- **Method:** static review only — read files, `go list` dependency extraction, grep. No source edits, no builds/tests, no daemons started, no audio devices touched.
- **Companion decisions:** `docs/adr/` and `docs/decisions.md` do not exist yet; proposed ADRs are listed in §13.

---

## 1. Executive summary

voicego v2 is a credible, well-documented first version of a modern speech daemon. The big architectural bets are right: engine isolation in separate `go-plugin`/gRPC subprocesses, in-process sinks behind a narrow interface, a transport-agnostic SSIP front-end, a composition root in `cmd/voicegod` that keeps `internal/dispatch` and `internal/server` decoupled from concrete engine internals, and a demanding test volume with real regression tests and fault-injecting stub engines. The code explains its own hazards unusually well, which makes this anamnesis possible.

The weakness is not the architecture on paper; it is that several runtime invariants declared in comments and docs are **not enforced by the code**. Three examples dominate:

1. The sink API explicitly forbids concurrent callers and says the dispatcher drives it from one goroutine, but the dispatcher hands one cached sink handle to every triple worker and serializes only per engine. Two engines outputting to the same module can race inside a real ALSA/JACK adapter (P0, F-01).
2. The "bounded" per-triple queue is only bounded in its ingress channel; the worker drains that channel into unbounded per-lane slices on every iteration, so total pending work is unbounded and backpressure is bypassable (P1, F-02).
3. `config.Validate` — a substantial validation implementation — is never called by `cmd/voicegod`, while `main.go` comments and `docs/CONFIG.md` assert that it is. Unknown TOML keys are silently ignored, invalid limits are accepted, and `load="strict"`/`validate="strict"` are parsed but not wired (P1, F-07).

The rest of the P1 set is localized: a session cleanup ordering that can wedge on a non-reading client, a blocking `KickSpawn` in the session read loop, an unbounded health ping that can wedge the plugin manager and teardown, orphan engine processes after `SIGKILL` of the daemon, and an SSIP text-mode async-error frame that the code itself notes stock clients misread.

None of this calls for a rewrite. Except for the sink ownership model (which deserves an ADR and a proper output arbiter), the highest-value fixes are days of work each. The strategic work is to make the declared contracts enforceable: engine concurrency driven by capabilities, an output arbiter owning audio devices, a real observability surface, and full SSIP conformance.

### Scorecard

| Area | State | Assessment |
|---|---|---|
| Engine subprocess split, hard invariant, build tags | Solid | Enforced by build tags and `make verify-ldd` (not in `gate`); `voicegod` links no TTS library. |
| Package boundaries and composition root | Mostly solid | Acyclic; interfaces invert dispatch→engine and server→engine. Some legacy and config leaks (F-16). |
| SSIP parser, framing, transports, mTLS | Solid foundation | Clean split, cap-before-alloc framing, fuzz target, careful TLS 1.3/revocation design; many verbs are stubs/aliases and text async errors are risky (F-05, F-12, F-18). |
| Dispatch and concurrency | Under-enforced | Good worker model and panic containment; unbounded effective queue, fixed engine gate, capability contract unused (F-02, F-03, F-12). |
| Sink/audio ownership | **Unsafe** | Single-owner contract violated across engines; invalidation/close races; fake sink in tests encodes the wrong invariant (F-01). |
| Engine plugin supervision | Well-intended, incomplete | Lifecycle table, backoff, handshake timeout, kill budget exist; hung ping, raw Kill, orphans, dead BUSY state (F-08, F-09, F-10). |
| Config validation | Dead code | `Validate` uncalled; unknown keys ignored; docs say otherwise (F-07). |
| Observability | Design only | Ad-hoc atomics and text logs; no metrics endpoint, tracing, JSON logs, or latency histograms (F-14). |
| Versioning | Inconsistent | Engine protocol negotiated cleanly; server advertises stale `0.3.7` and no build info (F-13). |
| Docs and repo hygiene | Voluminous, drifted | Excellent design writing, but several documents contradict code; dead packages, stale examples and unit files (F-15, F-16). |
| Tests and gates | Large, partly misdirected | 39k test LOC, 148 files, race on core packages; race target incomplete, no CI, no real-sink concurrency test, one fuzz target (F-17). |

---

## 2. Scope and method

Reviewed in full or in relevant parts:

- `cmd/voicegod/main.go`, `cmd/voicegod/engineadapter.go`, integration harnesses/tests in `cmd/voicegod/`.
- `internal/{config,daemon,dispatch,engine,plugin,pluginutil,safego,server,sink,ssip,transport,types}/`.
- `pkg/api/{engine/v1,sink,transport,types}/`, `pkg/sdk/engine/`.
- `plugins/output/{alsa,jack2,null}/`, `plugins/speech/*`, `cmd/voicego-engine-*`.
- `Makefile`, `go.mod`, `configs/`, `examples/`, `contrib/systemd/`, root docs and `docs/`.
- Selected upstream/dependency source: `hashicorp/go-plugin@v1.8.0` (in module cache) and Go 1.24.4 `crypto/tls` headers.

Commands used were read-only: `go list ./...`, `go list -f '{{.Imports}}'`, `grep`, `wc`, `nl`/`sed` reads, `git status`/`git log`. No test or daemon was run, so all runtime claims are derived from code paths; confidence is noted per finding.

Limits: static review cannot quantify latency, memory growth, or CGo/back-end behaviour under load; §12 lists measurements to run before and after changes.

---

## 3. System map

### 3.1 Package dependency graph

Direct internal import edges (from `go list -f '{{.Imports}}'`; external dependencies omitted):

```mermaid
flowchart TB
  subgraph front["SSIP front-end (in-process)"]
    transport["internal/transport"]
    apitr["pkg/api/transport"]
    server["internal/server"]
    ssip["internal/ssip"]
  end

  subgraph core["Core"]
    dispatch["internal/dispatch"]
    types["internal/types"]
    safego["internal/safego"]
    config["internal/config"]
  end

  subgraph host["Engine host"]
    enginehost["internal/plugin (pkg enginehost)"]
    apiengine["pkg/api/engine/v1"]
  end

  subgraph audio["Audio sinks (in-process, CGO behind tags)"]
    apisink["pkg/api/sink"]
    apitypes["pkg/api/types"]
    factory["internal/sink/factory"]
    outnull["plugins/output/null"]
    outalsa["plugins/output/alsa"]
    outjack["plugins/output/jack2"]
  end

  subgraph plugins["Engine plugin binaries (separate processes)"]
    sdk["pkg/sdk/engine"]
    engcmd["cmd/voicego-engine-{espeak,espeak-ng,rhvoice,piper,stub}"]
  end

  subgraph legacy["Legacy / unused by v2 daemon path"]
    eng["internal/engine"]
    sink["internal/sink"]
    daemon["internal/daemon"]
    speech["plugins/speech/{espeak,null}"]
  end

  cmd["cmd/voicegod (composition root)"]

  transport --> apitr
  apitr --> enginehost
  server --> transport
  server --> ssip
  server --> dispatch
  server --> config
  server --> types
  server --> apiengine
  server --> safego
  dispatch --> types
  dispatch --> safego
  dispatch --> apiengine
  dispatch --> apisink
  dispatch --> apitypes
  apisink --> apitypes
  apitypes --> apiengine
  enginehost --> safego
  enginehost --> apiengine
  factory --> apisink
  factory --> outalsa
  factory --> outjack
  factory --> outnull
  outnull --> apisink
  outnull --> eng
  outnull --> sink
  outalsa --> apisink
  outalsa --> apitypes
  outalsa --> eng
  outalsa --> sink
  outjack --> apisink
  outjack --> apitypes
  outjack --> eng
  outjack --> sink
  outalsa --> pluginutil["internal/pluginutil"]
  outalsa --> safego
  outjack --> pluginutil
  outjack --> safego
  sdk --> apiengine
  engcmd --> sdk
  engcmd --> apiengine
  config --> eng
  config --> sink
  eng --> sink
  sink --> eng
  speech --> eng
  daemon --> safego
  cmd --> config
  cmd --> dispatch
  cmd --> enginehost
  cmd --> server
  cmd --> transport
  cmd --> factory
  cmd --> safego
  cmd --> types
  cmd --> apiengine
  cmd --> apisink
  cmd --> apitr
```

Note: `speech --> eng` is shown for completeness (`plugins/speech/{espeak,null}` import `internal/engine`); those plugins and `internal/engine` are not built into `voicegod`.

`go list` shows no import cycles. `cmd/voicegod/engineadapter.go` is the composition root that adapts `internal/plugin` (`*enginehost.Supervisor`) to `dispatch.Router` and `server.EngineDirectory`; those interfaces are declared in the consumer packages (`internal/dispatch/router.go:35-70`, `internal/server/enginedir.go`), which keeps `internal/dispatch` and `internal/server` free of direct imports of `internal/plugin`.

### 3.2 Package roles and boundary observations

| Package | Role | Boundary notes |
|---|---|---|
| `cmd/voicegod` | Composition root: flags, config, supervisor, transports, dispatcher, server, signals, pprof, shutdown | Owns lifecycle ordering; all wiring lives here. |
| `internal/server` | Accept loops, admission limits, sessions, SSIP verb dispatch, active message tracking | Imports `internal/config` for `DefaultsSection` and `DefaultMaxFrameSize` (a small layering leak; F-16). |
| `internal/ssip` | Text parser/writer, codes, binary framing | Leaf package; fuzz target exists. |
| `internal/transport` | UNIX/TCP/mTLS plugins adapting sockets to `pkg/api/transport` | Leaf except `pkg/api/transport`; TLS manager owns cert/revoked reload. |
| `internal/dispatch` | Triple workers, lanes, engine gate, gRPC stream pump, sink cache, event callbacks | Owns `Router`/`SynthClient` consumer interfaces; calls `pkg/api/sink` handle directly. |
| `internal/plugin` (package `enginehost`) | Discovery, go-plugin client, lifecycle supervisor, health watcher, catalog cache | Manager goroutine owns state/client; `Supervisor` is the concurrent façade. |
| `internal/safego` | Panic recovery helpers and atomic panic counter | Used across goroutine boundaries. |
| `internal/config` | TOML load, types, validation, legacy detection | `Validate` not called in production (F-07); imports legacy `internal/engine` and `internal/sink` (F-16). |
| `internal/sink/factory`, `plugins/output/*` | In-process ALSA/JACK/null sinks behind `pkg/api/sink` | Output plugins also import legacy `internal/engine` and `internal/sink`; they are module plugins named "output" but compiled in-process into `voicegod`. |
| `pkg/api/engine/v1` | `.proto` generated types, version/cookie constants, go-plugin glue | Clean versioned contract (`ProtocolVersion = 1`, `ProtocolMinor = 1`). |
| `pkg/api/sink` | Versioned sink interface and chunk types | Contract explicitly says methods are **not** concurrency-safe (`pkg/api/sink/sink.go:38-41`). |
| `pkg/api/transport` | Transport/connection/peer plugin contract | `Options` and `internal/server.Policy` duplicate idle/limit fields (F-16). |
| `pkg/sdk/engine` | Plugin-side engine server, chunker, SDK helpers | Does not import `internal/`; good external boundary. |
| `internal/daemon`, `internal/engine`, `internal/sink`, `plugins/speech/*` | Legacy in-process engine/daemon path | `internal/daemon` unused; `internal/engine`/`internal/sink` still referenced for legacy types by config and output plugins; `plugins/speech/*` superseded (F-16). |

### 3.3 Runtime topology

```
Orca / spd-say / libspeechd
        |  SSIP over UNIX | TCP | mTLS-TCP (optional 0xAA 'V' 'G' 0x01 binary framing)
        v
internal/transport  ->  internal/server (accept, limits, session read/write goroutines)
                              |  verbs -> dispatch.Request
                              v
                        internal/dispatch
                          |  map[Triple]*tripleWorker   (Triple = ClientID, Engine, Voice)
                          |  bounded chan -> priority lanes -> processSegment
                          |  per-engine gate (sync.Mutex) -> Synthesize stream pump
                          |  sinkCache[module] -> pkg/api/sink.Plugin (ALSA / JACK / null)
                          v
                        internal/plugin (enginehost)  -- go-plugin gRPC over stdio -->  voicego-engine-<name>
                              |  supervisor/manager goroutine, health ping, backoff, catalog cache
                              v
                        EngineService RPCs: GetInfo, ListLanguages, ListVoices, Validate,
                        Synthesize (server stream), Cancel, Shutdown
```

The hard invariant holds structurally: engine TTS libraries live only in the `voicego-engine-*` binaries; `voicegod` imports only sink output plugins (`plugins/output/*`) and generated protocol/SDK types. Audio libraries (ALSA, JACK, libsamplerate) are linked into `voicegod` behind `alsa_real`/`jack_real`.

---

## 4. What is solid

1. **Engine isolation and contract.**
   - `cmd/voicego-engine-*` are standalone binaries speaking a versioned gRPC contract (`pkg/api/engine/v1/engine.proto`, `version.go`): 7 RPCs, major/minor negotiation (`negotiateVersion` in `internal/plugin/plugin.go:424`), capability fields, streaming chunks with marks. `internal/config/legacy.go` gives frozen migration diagnostics for the `espeakng` rename.
   - `go-plugin` is configured with a magic cookie, plugin config path out-of-band, gRPC-only protocol, start/handshake timeout (`internal/plugin/config.go:92-118`). Discovery is tested, deterministic within a directory, and rejects duplicate names in one directory.
   - Fault-injection support in `cmd/voicego-engine-stub` (crash on init/synth, slow synth, error synth, validate failure, protocol version overrides, crash marker) is exactly the right test harness for supervision.

2. **Per-engine lifecycle policy.** Backoff budget (1/2/4/8/16 s, max 5 attempts), eager parallel boot with warmup, lazy spawn coalescing, handshake timeout, per-plugin panic cap (`maxManagerPanics = 3`), kill timeout, zero-engine-fatal boot, and catalog kept on DEAD are all in `internal/plugin/{state,supervisor,plugin}.go`. Comments distinguish panic containment per goroutine and per plugin.

3. **SSIP front-end separation.** `internal/ssip` is a leaf with text parser/writer, code table, and an independent binary framing implementation (`0xAA 'V' 'G' 0x01`, big-endian length, cap checked before allocation, `SPEAK <nbytes>` cross-check, dot-stuffing for text data). A fuzz test exists (`internal/ssip/fuzz_framing_test.go`). Session goroutines detect encoding once via `DetectBinary` and use a single `CommandReader`/`ResponseWriter` pair.

4. **Session and admission discipline.** Per-transport and per-client connection limits live in `boundTransport.admit/release` (`internal/server/listener.go:105-117`); UNIX socket permissions/stale handling are in `transport/unix.go`; TLS handshakes are bounded by 32 workers and a 3 s timeout so `Accept` is never blocked (`internal/transport/tls_transport.go:23,248`). Shutdown closes transports before cancelling sessions and flips `shuttingDown` under the same mutex that guards `wg.Add`, closing the Add-vs-Wait race (`internal/server/server.go:404-450`). Panic recovery wraps accept loops, sessions, workers, sink calls, plugin manager steps, and health watchers.

5. **mTLS mechanics.** TLS 1.3 floor, `RequireAndVerifyClientCert`, single CA (more than one rejected at load), live cert atomic swap, revoked serial set with atomic swap, fsnotify directory watch + interval + SIGHUP reload, revocation TOCTOU recheck after session registration, and `closeRevoked` with a bounded write deadline (`internal/transport/tls.go:220-240,303-328,433-503`; `tls_transport.go:383-416`). This is careful work; residual notes are in F-18.

6. **Sink open robustness.** `internal/dispatch/sink.go` caps abandoned opens (`maxLateOpens = 2`), applies exponential open-failure backoff (100 ms → 2 s), runs `Open` on its own goroutine under a server-lifetime context with a 1.5 s outer timeout (ALSA ignores contexts), and moves ownership to a late-result closer on timeout (`sink.go:255-325`). The remaining problem is not Open but **shared use after open** (F-01).

7. **Composition root and testability.** Consumer-side interfaces (`dispatch.Router`, `server.EngineDirectory`) keep the engine host pluggable; fakes exist at package boundaries. 148 test files, 39k lines, race coverage on plugin/dispatch/server/daemon/engine binaries, extensive regression tests named after real incidents (STOP/SPEAK race, sink open timeout, Synthesize-start cancel, wedge recovery).

8. **Dependency inversion and no cycles.** The package graph is acyclic and the daemon's composition root is a single file set under `cmd/voicegod`.

---

## 5. What is under-designed

1. **Resource ownership for shared hardware.** There is no arbiter for an output device. `sinkCache` shares one handle per module across all engines and workers without a claim/lock, and invalidates/closes handles in the background without checking users (F-01). The contract "one writer" is asserted in comments (`internal/dispatch/sink.go:40-43`) and contradicted by the integration harness (`cmd/voicegod/integration_harness_4_12_test.go:196-201`).
2. **Backpressure and priority semantics.** The design promises bounded per-triple queues and five priority lanes; the implementation bounds only the channel in front of unbounded lanes (F-02). Priority applies at drain time only; there is no admission cap across lanes and no preemption of in-flight work (the `types.Preempts` table at `internal/types/types.go:51-63` is unused).
3. **Engine concurrency policy.** A single `sync.Mutex` per engine serializes all Synthesize calls regardless of `EngineInfo.ReentrantSynthesis` / `SharingMode` / `SupportsCancel`, and the wait is not cancellable (`internal/dispatch/dispatch.go:580-622`). Today all four real engines advertise `SHARING_SHARED` and `ReentrantSynthesis=false` (e.g. `cmd/voicego-engine-espeak-ng/engine.go:252-253`), so serialization is currently correct — but it is a policy coincidence, not a contract, and it blocks future pools and fair scheduling (F-03).
4. **Supervision liveness and process hygiene.** Health checks can block indefinitely inside `go-plugin` Ping; the manager stops the watcher synchronously before every restart/teardown; children have no `Pdeathsig` or process group; one crash path calls raw unbounded `Kill` (F-08, F-09). The hardened systemd unit exists partly to paper over the orphan problem.
5. **Config validation and strictness.** `Validate` is a dead code path in production (F-07); unknown keys are never reported; documented strict modes are not implemented.
6. **Protocol truth maintenance.** Several verbs are ack-only or aliased, scope arguments are ignored, `CANCEL <id>` does not cancel by id, text-mode async failures use a bare 5xx line, and `docs/WIRE_DIVERGENCES.md` documents only two divergences (F-05, F-12).
7. **Observability.** No metrics exporter, no histograms, no tracing, no structured JSON logs, no correlation ids; counters exist only as private atomics (F-14). The 50 ms first-chunk and 30 ms p99 synth-start targets have no continuous measurement path in the daemon.
8. **Version and release identity.** Wire version is a stale constant `0.3.7` (F-13); no `debug.ReadBuildInfo` usage; no ADR/decisions log.
9. **Repo hygiene.** Legacy packages, broken ignored examples, a stale default systemd unit, and docs that assert removed behaviour (F-15, F-16).

---

## 6. Subsystem assessments

### 6.1 Dispatch, queues and cancellation

#### 6.1.1 SPEAK path (current)

1. Session parses `SPEAK` (`session.go:1152-1203`), replies `230 OK RECEIVING DATA`, reads the dot-terminated data block, resolves engine/voice/language/output module defaults across the catalog (`enqueueSpeakOpts`, `session.go:1223-1434`), builds `dispatch.Request`, calls `Enqueue`.
2. `Enqueue` validates engine non-empty, events non-nil, output module known; checks shutdown/ctx; looks up or spawns the worker by `{ClientID, Engine, Voice}`; under `d.mu.RLock` non-blockingly sends to `w.ch` (cap `QueueSize`, default 64); returns `ErrQueueFull` if full (`dispatch.go:335-391`).
3. `tripleWorker.run` drains `cancelMsgCh` and up to all currently buffered inbound requests into lane slices `lanes [5][]Request`, then pops the highest non-empty lane (lowest priority number: IMPORTANT=1 … PROGRESS=5) and processes it (`triple.go:63-65,153-231,939-993`).
4. `processSegment` creates `streamCtx`, acquires the per-engine gate (`dispatch.go:580-622`), resolves `EnsureReady` after the gate, calls `Synthesize`, and pumps chunks in `streamChunks` with a recv helper goroutine and watchdog (`firstChunkDeadline = 12 s`, `interChunkDeadline = 3 s`, `triple.go:686-689`).
5. First PCM chunk emits `701 BEGIN`; sink is opened lazily on the first PCM chunk via `sinkCache.getOrOpen`; chunks go to `s.Write`; marks emit `700 INDEX_MARK`; cancel calls sink `Cancel` before returning; clean completion calls `s.Drain(reqCtx)` and emits `702 END`; errors emit `502`/`503` via `OnError` and call the plugin `Cancel` RPC fire-and-forget (`triple.go:394-627,654-896`).
6. Worker releases the gate, loops; idle TTL exit (default 30 s) deregisters under `d.mu.Lock`; shutdown/cancel drains lanes emitting `OnCancel` for queued items (`triple.go:233-270`).

#### 6.1.2 Worker state machine

| State | Entered on | Leaves on | Notes |
|---|---|---|---|
| Alive-idle | Spawn from `getOrSpawn` | `w.ch` receive, `quit`, idle TTL | Holds unbounded `lanes` (always empty while idle). |
| Alive-processing | `popHighestLane` returns a request | Request returns (`streamDone`/`Cancelled`/`Failed`), panic recovery, `quit` | One in-flight request per triple; gate held for the duration including sink open, write, drain. |
| Draining-on-exit | `quit` observed / idle exit / worker panic | Queued lanes drained, `OnCancel` emitted | `w.alive = false` and map removal happen in `deregister`; `Enqueue` respawns a new worker if needed. |
| Dead | `deregister` + goroutine return | — | No persistent state; idle TTL closes the triple. |

**Invariant gap:** the "bounded queue" invariant is stated as `len(w.ch) <= QueueSize`, but the effective pending set is `len(w.ch) + sum(len(lanes))`. `run` drains **everything** currently in `w.ch` into `lanes` before processing one request (`triple.go:177-184`), then on each loop repeats. A producer that tops up faster than synthesis runs can keep the ingress channel near empty while `lanes` grows without limit. Under a fast-talking client (e.g. rapid navigation or a buggy flood), memory is unbounded and `502 ERR QUEUE FULL` almost never fires. Priority lanes also cannot starve old low-priority work unless higher lanes keep arriving; there is no aging and no cap per lane. Cancel-by-message scans lanes (`cancelInLanes`, `triple.go:997-1015`) and is correct for queued items, but in-flight cancel is cooperative via context and the engine gate.

#### 6.1.3 Engine gate and capabilities

- `acquireEngineGate(engine, myCtx, myCancel)` creates a `sync.Mutex` per engine, inspects a previous owner's context and cancels it only if it is already done, then blocks on `g.mu.Lock()` (`dispatch.go:580-622`). The lock acquisition does not select on `myCtx.Done()`.
- Consequence 1: a `STOP`/`CANCEL` that arrives while its worker waits for the gate cannot abort the wait; it waits until the previous owner unwinds. That unwind is bounded by the prior stream's watchdog (up to 12 s for a first chunk, 3 s between chunks) or its own cancel path, plus a 500 ms fire-and-forget plugin `Cancel` RPC.
- Consequence 2: same-engine head-of-line blocking across clients and priorities. A client's `IMPORTANT` request waits behind another client's long `TEXT` request on the same engine. There is no preemption of in-flight work.
- Consequence 3: `EngineInfo` capabilities (`ReentrantSynthesis`, `SharingMode`, `SupportsCancel`, `SupportsSsml`, etc.) are parsed into the catalog but never consulted by the dispatcher (grep shows uses only in generated proto and tests/stub). Every real engine declares `SHARING_SHARED` and `ReentrantSynthesis=false`, so the unconditional gate is behaviorally correct today, but a reentrant engine or a future pool has no path to concurrency.
- Consequence 4: `cancelPluginUtterance` is issued unconditionally (not capability-gated) for every cancel and failure path, as a goroutine with 500 ms timeout (`triple.go:603-627`). On cancel it races with the next worker's `Synthesize` after gate release; correctness depends on utterance-id scoping in the plugin.
- Consequence 5: `s.Drain(reqCtx)` runs while the gate is held (`triple.go:542-553`). For ALSA, `Drain` waits for buffered audio to play; the next Synthesize on that engine cannot start until playback drains (and the same engine's other voices/clients wait). This is intentional for serial playback with one device, but it means the gate is an audio-drain lock, not just a synthesis lock.

#### 6.1.4 Cancellation and SSIP stop semantics

- `STOP` ignores its scope argument and calls `CancelClient(self)` (`session.go:847-854`). `CANCEL` ignores the message id: any non-`all`/`self` token is treated as self-cancel (`session.go:855-872`). `Dispatcher.CancelMessage` exists (`dispatch.go:446-458`) and the worker handles `cancelMsgCh`, but no SSIP path feeds it.
- `PAUSE`/`RESUME` are ack-only no-ops (`session.go:873-883`); `BLOCK` is ack-only (`session.go:884-885`, handler at `1480-1495`); `CHAR`, `KEY`, `SOUND_ICON` are aliased to `SPEAK` with `forcePlainText` (`session.go:820-846`); `HISTORY` supports only `GET CLIENT_ID` (`session.go:1464-1478`). None are listed in `docs/WIRE_DIVERGENCES.md`.
- **Residual audio bug on cancel during drain:** if `s.Drain(reqCtx)` returns `context.Canceled`/`DeadlineExceeded`, `processSegment` emits `OnCancel` and returns without calling `s.Cancel` or invalidating the sink (`triple.go:543-553`). The in-stream cancel path explicitly calls `s.Cancel(context.Background())` to fix residual-audio interleaving (`triple.go:519-524`); the drain-cancel path does not. Next utterance may play residual buffered audio/resampler tail.
- Cancel from the client to `703 CANCELLED` latency is bounded by the recv watchdog only if a chunk is not arriving; if the sink `Write` is blocked in a backend poll, the sink writer's context handling determines latency (see §6.2).

#### 6.1.5 Shutdown semantics

`cmd/voicegod/main.go:392-426` runs `srv.Shutdown(graceCtx)` → `disp.Shutdown(graceCtx)` → `shutdownSupervisor(graceCtx)` → `pprofShutdown(graceCtx)` → wait for `Serve`, all under **one** 5 s `graceCtx` (`main.go:394`). `Dispatcher.Shutdown` closes `shutdownCh`, snapshots workers, cancels each client, cancels root ctx, then waits for `wg`; it closes cached sinks only if the wait finishes before `ctx` expires (`dispatch.go:466-504`). If the server phase consumes most of the 5 s, the dispatcher and supervisor phases start with an already-expired context; graceful drain/deadlines are skipped, and `sinkCache.closeAll` is not called (`dispatch.go:501-503`). `Supervisor.Shutdown` cancels the supervisor context and waits for manager goroutines, without implementing the SPEC §3 drain step itself (comment at `plugin.go:588-591` says the drain hook is in `Supervisor.Shutdown`, but `supervisor.go:364-403` has none; it relies on the dispatcher having drained). Error paths in `main.go` call `shutdownSupervisor(rootCtx, ...)` without a timeout (`main.go:210,241,248,255,270`).

### 6.2 Output sinks and audio ownership (P0 area)

#### 6.2.1 Intended contract

- `pkg/api/sink/sink.go:38-41`: "Methods are NOT required to be safe for concurrent callers: the sink owns a single writer goroutine ... and the dispatcher drives Write/Drain from that one goroutine."
- `internal/dispatch/sink.go:40-43`: "the dispatcher drives each opened sink from a single triple worker at a time (per-(module) serialised by the one open handle), matching the contract."
- ALSA/JACK adapters assume one upstream stream: mutable `armedRate`/`streamOpen` fields have no lock (`plugins/output/alsa/apisink.go:40-41,106-145`; `plugins/output/jack2/apisink.go:45-49,114-160`); each writer's `cmdCh` has capacity 1 with comments "per-Sink there is one upstream caller (the triple worker) at any moment" (`plugins/output/alsa/writer.go:136-140`; `plugins/output/jack2/writer.go:202-205`). `jack2.writer.stop()` closes `cmdCh` (`jack2/writer.go:868-878`) while `submit()` may be sending on it (`jack2/writer.go:882-901`).

#### 6.2.2 Actual ownership

- `sinkCache.getOrOpen` returns the **same** `e.s` handle to every caller for a module, provided the PCM format matches (`sink.go:158-191`). There is no per-module claim, mutex, or queue outside `sinkCache.mu` (which is only held for lookup/state, not for Write/Drain/Cancel).
- The only serialization on the synthesis path is `acquireEngineGate`, keyed by engine name (`dispatch.go:580-622`). Two workers for different engines (e.g. `espeak-ng` and `piper`) both outputting to the default `alsa` module acquire different gates and can call `Write`, `Drain`, `Cancel` on the same sink handle concurrently. This is the normal multi-engine configuration (all engines are `SHARING_SHARED` and typically one configured output module).
- `invalidate` drops `e.s`, starts a background `Close`, and sets `e.closing`; it does not know whether other workers still hold the old pointer and are calling `Write`/`Drain` (`sink.go:398-417`). A worker that obtained the handle before invalidation can race `Close` with `Write`, and `jack2`'s `stop()` closing `cmdCh` turns a concurrent `submit()` into a send-on-closed-channel panic (contained by `safego` around the worker, but the request fails and backend state is torn down).
- The test harness encodes the misunderstanding: `concurrentRateSinkPlugin.Write` comments that the contract says "the SINK serialises internally ... the dispatcher does NOT serialise across triple workers" and protects its own state with a mutex (`cmd/voicegod/integration_harness_4_12_test.go:153-215`). A fake that tolerates concurrency cannot detect the violation that real sinks would exhibit.

#### 6.2.3 Failure scenario (concrete)

1. Client A selects `espeak-ng`, `alsa` output, starts a long `SPEAK`. Worker A opens `alsa` sink at 22,050 Hz, begins `Write` p-1.
2. Client B selects `piper`, same `alsa` output, starts `SPEAK`. Worker B is a different triple → different `engineGates` entry → no shared mutex. `getOrOpen` returns the same `e.s` (stream-configurable, so a differing rate is accepted).
3. Both workers call `APIPlugin.Write` concurrently. `streamOpen`/`armedRate` are plain fields → data race under `-race`; the ALSA writer `submit` serializes on `cmdCh` only if it happens to win; two `setNextInputRate` calls can interleave; `Drain` from A and `Write` from B can interleave causing residual audio mix; `invalidate` from one can `Close` the handle the other is using. On JACK, `stop()` can close `cmdCh` under a concurrent `submit` → panic.

#### 6.2.4 Sink cache state table

| State | Condition (`sinkEntry`) | Transitions |
|---|---|---|
| Unused | `s == nil`, `attempt == nil`, never used | `getOrOpen` → Opening (creates attempt) |
| Opening | `attempt != nil` | `finishAttempt` success → Open; error → Open-failed/backoff; timeout → Opening + lateOpens goroutine |
| Open | `s != nil` | `getOrOpen` returns `s` after format check; `invalidate` → Unused + background Close (sets `closing`); `closeAll` → Closed |
| Open-failed/backoff | `s == nil`, `nextTry` in future | `getOrOpen` inside window returns last error; after window → Opening |
| Closed | `closed == true` | `getOrOpen` returns `ErrShutdown`; `closeAll` closes any `s` once |

The cache state machine is reasonable; what is missing is ownership of the **handle** while in state Open (no claim/generation/refcount) and an explicit arbiter for device time.

#### 6.2.5 Audio pipeline notes

- Both writers pin an OS thread (`LockOSThread`) and implement a command protocol (write/drain/cancel/setRate) with per-call done channels; ALSA pads silence and uses headroom gain, JACK uses a SPSC ring buffer, C process callback, libsamplerate, NaN scrubbing, and a drain barrier. These are non-trivial CGO designs; static review did not validate RT safety, only API/lifecycle interactions.
- ALSA writer's `submit` can block indefinitely on a full `cmdCh` only while `ctx` is alive; context cancel signals via eventfd; `stop()` waits for writer via `shutdownCh`/`done`. JACK's `submit` has no cancel interrupt while waiting for `cmd.done` (only `done`/send select), so if the writer goroutine is busy in a long operation, a cancelled `Write` waits until that op finishes.
- `closeAll` runs after workers exit; it holds no per-entry lock while calling `s.Close()`, which is fine only when no worker is alive.

### 6.3 Engine plugin host and supervision

#### 6.3.1 Lifecycle table (as implemented)

| State | Trigger | Next | Side effects |
|---|---|---|---|
| `REGISTERED` | lazy plugin created, manager running, not spawned | `DISCOVERED` on blocking spawn or kick | No catalog; `EnsureReady` parks a waiter and triggers spawn. |
| `DISCOVERED` | `spawn()` start | `HANDSHAKING` | — |
| `HANDSHAKING` | handshake/GetInfo/catalog/Validate | `READY` or `EXCLUDED` | Handshake timeout watcher kills client on timeout. |
| `READY` | successful catalog build | `CRASHED` on crash/ping failure/wedge; `DEAD` on shutdown teardown | Health watcher starts (`HealthInterval = 1s`). |
| `BUSY` | **never entered** (declared at `state.go:20`; no `setState(StateBusy, …)` call exists) | — | `handleSpawnRequest` treats it like READY. |
| `CRASHED` | crash channel or watcher failure | `RESTARTING` if budget left, else `DEAD` | `handleCrash` calls raw `gpClient.Kill()`, clears client. |
| `RESTARTING` | backoff timer wait (1/2/4/8/16 s) | `HANDSHAKING` via `respawn`, or `DEAD` on failure | Manager does not service `spawnReq` during backoff; waiters stay parked. |
| `DEAD` | budget exhausted or shutdown teardown | terminal | Catalog retained; `EnsureReady` returns `ErrEngineDead`; waiters woken. |
| `EXCLUDED` | dispense conflict / handshake failure / version/Validate rejection | terminal | Waiters woken with `ErrEngineExcluded`; no respawn. |

Observed deviations from `docs/SPEC_V2.md` §3: `BUSY` is a dead enum constant; `Supervisor.Shutdown` has no drain phase of its own; the health watcher's Ping has no timeout; the crash path uses unbounded `Kill` instead of `killBounded`; waiters cancelled by their own ctx are not removed from `p.waiters` until a state transition wakes them (`plugin.go:271-275`), so a cancelled `EnsureReady` leaves a channel parked in the slice until READY/DEAD/EXCLUDED.

#### 6.3.2 Concrete supervision failures

1. **`stopHealthWatcher` can wedge the manager and shutdown (F-08).** `startHealthWatcher` calls `gpClient.Client()` and `rpc.Ping()` on a ticker (`plugin.go:443-488`). `rpc.Ping()` is go-plugin's `GRPCClient.Ping`, which uses `context.Background()` with no timeout (`go-plugin@v1.8.0/grpc_client.go:127-133`). `stopHealthWatcher` closes `healthStop` and blocks on `<-p.healthDone` (`plugin.go:492-497`); the watcher goroutine only checks `stop` between pings. If the plugin process is alive but its gRPC server is wedged (the exact scenario the dispatcher's recv watchdog and `RestartOnWedge` exist for), `handleCrash` → `stopHealthWatcher` blocks forever, so the manager never kills/respawns; on shutdown, `teardownOnExit` → `stopHealthWatcher` blocks before the Shutdown RPC and `killBounded`, so the supervisor timeout fires and the child is left (combined with F-09, orphaned). `healthStop` being closed does not cancel the in-flight Ping.

2. **`KickSpawn` blocks the SSIP session (F-06).** `spawnReq` is unbuffered (`plugin.go:104`); `Supervisor.KickSpawn` sends on it and selects only on `s.ctx.Done()` (`supervisor.go:232-243`). The manager goroutine is the only receiver (`plugin.go:182`), and it can be busy inside `spawn` for up to `HandshakeTimeout` (30 s default, `config.go`), inside `handleCrash`'s backoff wait (up to 16 s, which does not select `spawnReq`), or inside `teardownOnExit` (Shutdown RPC up to 3 s + Kill up to 3 s). `session.cmdSet` calls `KickSpawn` synchronously after replying 216 (`session.go:985-988`), so a `SET OUTPUT_MODULE` for a lazy engine can block that session's read loop for tens of seconds. Comments call this "non-blocking" and "SET never blocks (Orca-safe)" (`supervisor.go:226-231`, `session.go:980-984`).

3. **Orphan engine processes (F-09).** `clientConfigFor` builds `exec.Command` with inherited environment and `Managed:false` (`config.go:92-118`); no `Pdeathsig`, no `SysProcAttr` process group, no cgroup ownership of the daemon. If `voicegod` is `SIGKILL`ed, engine children remain until they exit; the hardened unit's `ExecStartPre` uses `pkill -f` + sleep to clean them (`contrib/systemd/voicegod.service.hardened`). That is an operational workaround, not a lifecycle guarantee. On the normal crash path, `handleCrash` calls `gpClient.Kill()` directly (`plugin.go:514`), which blocks up to go-plugin's internal 2 s grace and may block longer on a wedged child; `killBounded` exists only for teardown (`plugin.go:609-630`).

4. **Waiter cleanup and state publication.** Waiters are parked in `p.waiters` and woken in `setState` on READY/DEAD/EXCLUDED; a caller whose `ctx` expires returns from `ensureReadyOn` but remains referenced until the next terminal state. Bounded by the number of concurrent SPEAKs, not a correctness bug, but it grows during a long handshake/backoff. `setState` publishes state + wakes under `p.mu`; reads use `p.mu` and return immutable catalog pointers, which is sound.

5. **Discovery/exec trust.** `isExecutableFile` checks regular file + any execute bit (`internal/plugin/discovery.go:206-272`); `plugin_dir` is prepended to the search path, so a writable directory can shadow system engines. This matches the local-user threat model but should be documented and optionally hardened (ownership/mode checks). Host environment is inherited wholesale (`config.go:105-108`), and go-plugin's `AutoMTLS`/`SecureConfig` options are not used, so the plugin handshake relies on the magic cookie only (`Managed:false` also lets go-plugin's client reattach behavior differ; the supervisor owns `Kill` explicitly).

6. **Boot warmup and catalog.** Eager boot spawns in parallel and warms each engine with an empty-voice Synthesize whose chunks are discarded (`supervisor.go:105-205`). Warmup failure is warn-only, which is reasonable. Catalog building rejects duplicate/ambiguous defaults and caches `EngineInfo`, languages, voices, default voice/language maps (`catalog.go`); the engine-dir adapter in `internal/server/enginedir.go` builds O(1) indexes at handshake. This part is well done. `docs/SPEC_V2.md` §7.5 still claims `LIST` returns 500 while code implements it.

### 6.4 SSIP front-end, transports and wire contract

#### 6.4.1 Protocol surface

- Text and binary framing share the `CommandReader`/`ResponseWriter` interfaces; encoding is detected once on the first bytes (`session.go:395-421`; `ssip/framing.go:94-135`). Binary framing validates length cap before allocation, cross-checks `SPEAK <nbytes>` against data frame length (`framing.go:312-318`), and has a fuzz target.
- Text mode dot-stuffing/termination is implemented in `ssip/parser.go`/`reader_test.go`; `SPLIT` and argument normalization are simple; large text is read through `ReadData`.
- Verbs implemented with logic: `HELLO`, `QUIT`/`BYE` (codes 231), `SET` (subset; `SELF`-only scope, clamps values, `SET OUTPUT_MODULE` validates known module and returns 422 with hint or 216 + kick), `GET` (settings and a few metadata fields), `SPEAK`, `CHAR`/`KEY`/`SOUND_ICON` (aliased), `STOP`, `CANCEL`, `PAUSE`/`RESUME` (ack-only), `BLOCK` (ack-only), `HISTORY` (GET CLIENT_ID only), `LIST` (MODULES, OUTPUT_MODULES, SYNTHESIS_VOICES, LANGUAGES with 247, VOICES with 249, VOICE list 250-ish), and X- extensions `X-PING` 280, `X-CAPABILITIES` 281, `X-ENGINES` 282, `X-LANGUAGES` 283, `X-VOICES` 284.
- **Text-mode async errors (F-05).** `OnError` for a text session enqueues a bare `502 ERR INTERNAL` or `503 ERR ENGINE_DEAD` line; the code comment states stock SSIP clients treat only 7xx lines as asynchronous and that an unsolicited multi-line 5xx would be read as the answer to the next command (`session.go:1976-2004`). Binary sessions get a multi-line `502-<msgID>` / `502 ERR INTERNAL` continuation form (`session.go:2001-2003`). For an Orca/libspeechd client that is waiting for the next command reply when a SPEAK fails out of band, this can desynchronize the reply stream. `docs/WIRE_DIVERGENCES.md` does not mention it.
- **Version advertised (F-13).** `const Version = "0.3.7"` (`internal/server/server.go:49-53`) is exposed by `X-CAPABILITIES` (`session.go:1750-1771`) while the repo tag/CHANGELOG is v2.0.4. No build-info injection.
- Binary error replies after a text session's async failure, and `402` transport-level lines for TLS handshake failure/revocation (`tls_transport.go:263,416`) sharing the numeric code of `CodeErrNoSuchClient = 402` (`ssip/codes.go:103`), are minor contract rough edges.

#### 6.4.2 Session writer and liveness (F-04)

- `writeCh` has capacity 512 (`session.go:599`) and `enqueueWrite` is non-blocking: if full, it drops the op, increments `writesDropped` and, for `priorityCritical` (END/CANCELLED/ERR), `criticalDropped`, with rate-limited logs (`session.go:635-691`). The comment at `session.go:601-605` still refers to a `criticalCh` that does not exist; ordering is strictly FIFO because there is one channel, and priority affects only drop accounting. When the channel is full, terminal frames are dropped by design; the counters are accessible through `WritesDropped()`/`CriticalWritesDropped()` but are not exported in metrics (F-14/F-19).
- The writer goroutine writes to the connection with no write deadline (`session.go:539-566`; the only `SetWriteDeadline` in the tree is the TLS revocation notice at `tls_transport.go:415`). A client that stops reading while the server has queued events fills the socket buffer and blocks `dispatchWriteOp` inside `conn.Write`/`Flush`. The read goroutine may continue reading the next command; once the session ends (read error, `QUIT`, idle timeout with a half-closed client, or server shutdown), `cleanup` does:
  ```go
  if s.writerLaunched { <-s.writerStarted; s.closeWriter(); <-s.writerDone }
  _ = s.conn.Close()
  ```
  (`session.go:768-789`). It waits for `writerDone` **before** closing the connection. If the writer is blocked in `conn.Write` on a non-reading peer, cleanup waits indefinitely; the session goroutine does not exit, the transport slot is not released, and the server's `sessions` entry remains. Shutdown does close conns from `Server.Shutdown` (`server.go:428-431`), so this affects non-shutdown exits and half-closed peers. The same ordering also delays the final flush's visibility: the comment says it drains "so a half-flushed reply doesn't end up in the kernel buffer after we close the conn", which does not require waiting before setting a bounded write deadline or closing.
- UNIX idle timeout defaults to infinite; TCP defaults to 1 h (`cmd/voicegod/main.go` listeners; `session.go:426-433`). A stalled UNIX client can therefore hold a session slot and goroutine until it closes or the server stops.

#### 6.4.3 Transports and mTLS

- UNIX: creates parent dir, removes stale socket, binds, chmod 0600, unlinks on close (`internal/transport/unix.go`). Fine for a per-user daemon; abstract namespace/socket activation not supported.
- TCP: plain policy gate (`never`, `loopback_only`, `subnets`, `always`) applied at Accept before session spawn; keepalive options are part of `Options`, default OS keepalive; `NewTCPNoPolicy` for TLS base (`transport/tcp.go`, `policy.go`). Accept loop logs transient errors and continues.
- mTLS: `TLSManager` holds atomic cert bundle and revoked set; `BuildServerTLSConfig` pins `MinVersion` from config (default 1.3) and `RequireAndVerifyClientCert`, `ClientCAs` loaded from a single-CA bundle, `GetCertificate` returns live cert, `VerifyConnection` checks revoked serials and records session; handshake concurrency capped at 32 with 3 s timeout and result channel; revocation reload via SIGHUP, fsnotify directory watch, interval; TOCTOU recheck after registration; revocation close sends `402 ERR CERTIFICATE REVOKED` with 2 s write deadline (`internal/transport/tls.go:303-328,433-503`; `tls_transport.go:23,248,413-416`). Revoked parsing tolerates comments/blank lines and skips malformed? (`revoked.go`). This subsystem is the strongest in the codebase.
- Residual security/ops notes: (a) no post-quantum **authentication** in Go 1.24 `crypto/x509` (ML-DSA not present in toolchain crypto; hybrid key exchange is default, see §10); (b) `TLSManager.Reload` is called from SIGHUP and watcher goroutines and serialized by `reloadMu`; verify failure behavior on malformed new cert/revoked file does not partially update (documented as ordered cert then revoked); (c) no client cert fingerprint pinning per client name beyond cert ID; (d) `SIGHUP` also reloads config? Check main: SIGHUP triggers TLS reload; config reload is not implemented/needs documentation; (e) `402` code collision noted above.

### 6.5 Config, validation, error taxonomy, versioning

- `config.Load` reads root TOML, expands env on a fixed set of fields, defaults values, reads included speech/output TOML files raw into `IncludeSection` with `Extra` maps, handles legacy `[server].socket` alias and `espeakng` fatal detection (`internal/config/load.go`). It does **not** call `md.Undecoded()` to reject unknown keys (`load.go:64-68`).
- `config.Validate` (`internal/config/validate.go:32`) validates transports, plain policy, SSIP limits, mTLS, engines v2 (names, load/validate tokens, config file existence, optional engine validation), defaults (engine known, language/voice resolution), includes, and the ALSA-required rule. It aggregates `FieldError`s and `ConfigError`. Grep confirms no non-test caller: `cmd/voicegod/main.go` calls `config.Load` (`main.go:94`) and then constructs the supervisor; comments in `main.go:129-131,435,486,550` state "config.Validate already enforces/guaranteed" things that are not enforced. `-lint` (`main.go:60`) boots a supervisor and checks catalogs but not `config.Validate`.
- Consequences of the dead validator:
  - `[engines].engine[i].validate = "strict"` is accepted by `Validate` (`validate.go:347-353`) and typed in `EngineV2Spec` with comment "Not yet wired to supervisor" (`types.go:167-170`), so operators get no strict catalog validation; `docs/SPEC_V2.md` §7.1 requires fatal-at-boot.
  - `min_tls_version` invalid values are silently coerced to TLS 1.3 (`main.go:549-561`), so a typo is invisible (safe floor, surprising config).
  - Negative `max_connections`/`max_connections_per_client` are treated as "no limit" by `admit`'s `> 0` check (`listener.go:105-117`) despite config limits; `max_frame_size` ceiling rules in `validateSSIPLimits` (`validate.go:388`) are not enforced.
  - Duplicate output module names overwrite map entries silently; invalid engine load tokens fall back to eager via `ParseLoad` (`state.go`); invalid defaults surface only at first `SPEAK` or boot warmup.
  - `docs/CONFIG.md:131-132,138` and `docs/DEPLOYMENT.md:172` claim `voicegod` validates and refuses to start without ALSA; current `main` does neither.
- Error taxonomy: SSIP codes are explicit and complete (`internal/ssip/codes.go`); dispatch sentinel errors (`ErrQueueFull`, `ErrShutdown`, `ErrEngineDead`, `ErrFormatMismatch`) map to 502/503/703 in session/worker. Engine-host errors are typed (`ErrEngineDead`, `ErrEngineExcluded`, `ErrUnknownEngine`, `ErrSupervisorClosed`, `SpawnError`) and translated through `engineadapter.go`. Gaps: session maps `ErrQueueFull` to `502 ERR QUEUE FULL` textually (`session.go:1171-1192`), same numeric code as generic internal error; there is no structured error class in logs/metrics; a `spawnPhase` helper exists but no code-to-cause table for operators; config errors (when unvalidated) surface as runtime SSIP errors or supervisor boot failures rather than boot diagnostics.
- Versioning: engine contract major/minor is negotiated on handshake (major must equal 1, name match; minor additive tolerated; plugin refuses incompatible version) and proto package version tracks major (`pkg/api/engine/v1/engine.proto`, `version.go`). Sink and transport APIs are Go interfaces under `pkg/api` without an explicit version field; client compatibility policy is not documented. Server version is stale (F-13). No build info, commit, or protocol capability negotiated with SSIP clients beyond `X-CAPABILITIES`.

### 6.6 Observability (F-14)

- Available today: `slog` text logs at stderr (`main.go:92-116`; JSON handler TODO at 111-114), `X-CAPABILITIES` snapshot, `/debug/wedge` one-shot diagnostics on the optional pprof HTTP server (`main.go:310-336`, only `ReadHeaderTimeout=5s`), SIGUSR2 pprof+metrics text bundle written to `/tmp/voicegod-<pid>-<ts>-*.{pprof,txt}` with O_EXCL/0600 (`main.go:605-838`), `Dispatcher.StreamsInFlight()`, per-session `WritesDropped`/`CriticalWritesDropped`, `safego.Panics()` counter, trace-ordering env logger (`internal/dispatch/trace_ordering.go`, initialized from env at init time into an `atomic.Bool`).
- Missing: metrics endpoint with Prometheus/OpenMetrics text (counter/gauge/histogram), queue depth per triple and per lane, gate wait time, first-chunk and synth-start latency histograms, per-engine spawn/restart/crash counts and state gauge, sink open time/failures/late opens/format mismatches, session counts/drops by reason, bytes/utterances, gRPC error rates, connection admission rejections, TLS handshake failures/revocations. No trace spans or correlation ids propagated from SSIP `msg_id`/`client_id` through dispatch to engine RPCs and audio events (a string `utterance_id` exists, not a trace context). Logs are unstructured in the sense that they are text; fields are present but no stable event names/levels policy per component. `DESIGN_OBSERVABILITY.md` describes a design but references non-existent files (`plugins/output/alsa/metrics.go`, `internal/dispatch/metrics.go`) and a `[telemetry]` TOML section not present in code/config types.
- The latency targets in `.claude/CLAUDE.md` (first audio chunk ≤ 50 ms, synth-start p99 ≤ 30 ms for short utterances) are not measured by any daemon code or gate today; `timestamp_us` on `AudioChunk` is in the proto but not used for metrics.

### 6.7 Docs drift and repo hygiene (F-15, F-16)

- `docs/SPEC_V2.md` (1326 lines) opens with "Status: ... DOC ONLY — no code, no committed `.proto`" while `pkg/api/engine/v1/engine.proto` exists; several normative items are unimplemented or divergent: §1.3 reentrant serialization policy not enforced by capability; §2.2 SDK first-chunk timer (10 ms) not present; §2.3 Cancel capability-gated vs unconditional fire-and-forget; §2.5 per-call default deadline (300 s) not in host; §3 BUSY transitions absent; §7.5 note that LIST returns 500 is stale; §10 timestamp instrumentation not used; §3 drain step in supervisor absent.
- `docs/ARCHITECTURE_V2.md` claims independent triples synthesize concurrently (true at worker level, but the per-engine gate serializes all voices of one engine, and sinks are shared without arbitration); its panic-containment table is accurate.
- `docs/WIRE_DIVERGENCES.md` (last reviewed v2.0.2) lists only the 4xx-vs-3xx `COULDNT_SET` family and `SET OUTPUT_MODULE` 422 fail-fast; it omits ack-only PAUSE/RESUME, ack-only BLOCK, STOP scope ignore, CANCEL id collapse, CHAR/KEY/SOUND_ICON aliasing, HISTORY subset, LIST LANGUAGES 247 choice, text async 502/503, and 402 TLS lines.
- Root `SPEC.md` (v1), `SSIP_VERBS.md` (Phase 2 snapshot claiming LIST stub/unix only/SET CLIENT_NAME discarded), `AUDIT.md` (references removed packages `internal/audio`, `internal/module`, `internal/queue`), `DESIGN_OBSERVABILITY.md`, `DESIGN_ENGINE_POOL.md`, `DESIGN_CATALOG_CONTRACT.md`, root `TRANSPORTS.md` vs `docs/TRANSPORTS.md` cross-reference mismatch, `docs/MTLS_SETUP.md` cross-ref vs root `MTLS_SETUP.md`, `docs/ROADMAP.md` Phase 5 items (piper crackling, Path A, sink chunk frames, Orca plugin, v2.1.0 4xx→3xx decision) all remain open; `CHANGELOG.md` has an Unreleased entry. `docs/CONFIG.md`/`docs/DEPLOYMENT.md` make false statements about validation (F-07).
- `docs/adr/` and `docs/decisions.md` do not exist; this report recommends creating them (the `/adr` workflow expects them).
- Config artifacts: `configs/voicego.toml.example` is current; `contrib/systemd/voicegod.service` uses removed flags `-f -audio auto -log ...` and `contrib/systemd/voicegod.service.hardened` uses `pkill -f` in `ExecStartPre`; `examples/skeleton` and `examples/http_cloud` have `//go:build ignore` and import non-existent `voicego/internal/{audio,log,module}`.
- Dead/legacy code: `internal/daemon` (71 lines, never imported), `internal/engine` (in-process engine interface `AudioChunk` etc.), `internal/sink` (legacy Sink + registry + Plugin factory), `plugins/speech/espeak` (~2252 lines) and `plugins/speech/null` are not used by the v2 daemon path; yet `internal/config`, `plugins/output/{alsa,jack2,null}` import `internal/engine`/`internal/sink` for legacy types (e.g., `engine.AudioChunk`), and `cmd/voicegod` imports `internal/sink/factory`. Two sink interfaces coexist (`internal/sink.Sink` and `pkg/api/sink.Plugin`). This increases the surface for confusion (a reader may think `internal/sink` is live). `pkg/api/transport.Options` carries fields (idle timeout, limits, keepalive, TLS) that overlap `server.Policy` and are only partly used (`Options` includes `MaxConnections`, `MaxConnectionsPerClient` documented as enforced in accept path, but enforcement lives in `server.Policy`; check and consolidate).

### 6.8 Tests, build and quality gates (F-17)

- `make test` runs `go test ./...`; `make race` covers only `./internal/plugin/... ./internal/dispatch/... ./internal/server/... ./cmd/voicegod/...` and the four engine commands (`Makefile:55-56`), omitting `internal/transport`, `internal/ssip`, `internal/config`, `plugins/output/*`, `pkg/sdk/engine`, `internal/sink/factory`. `make gate` is `build test vet fmt-check` plus real-tag engine and whole-tree builds (`Makefile:73-78`); it does **not** run `race`, `verify-ldd`, or fuzz smoke. There is no CI configuration (no `.github`, `.gitlab-ci.yml`, or equivalent).
- Integration tests start real test daemons? They use in-process server/dispatcher/transport harnesses in `cmd/voicegod` and stub engines (`cmd/voicego-engine-stub`); the multi-engine harness uses a shared fake sink with internal mutex (`integration_harness_4_12_test.go:153-215`), so a race test would not expose F-01. No test exercises a real ALSA/JACK sink against two concurrent engine workers.
- Strong tests: `internal/ssip/fuzz_framing_test.go`; parser/reader/writer tests; TLS reload/revocation tests; plugin lifecycle/panic/backoff/wedge tests; dispatcher gate/stop/multirate/panic tests; session W6 and limits/idle tests. Tests are named after incidents with dates and preserve regression intent. No `testing/synctest` usage; timing tests are real-time and potentially flaky/slow (handshake, backoff, idle TTL, 12 s/3 s watchdogs).
- Benchmarks exist (`internal/plugin/bench_test.go`, `internal/dispatch/bench_test.go`, `internal/server/enginedir_bench_test.go`), but no gate thresholds and no first-chunk/synth-start benchmark harness tied to CLAUDE.md targets.

---

## 7. Concurrency, globals, lifecycle and resource audit

### 7.1 Package-level globals

| Global | Location | Mutability | Verdict |
|---|---|---|---|
| `server.Version` const | `internal/server/server.go:53` | immutable | Stale value (F-13). |
| `symbolicVoiceTypes` map | `internal/server/session.go` (voice list) | read-only after init | Safe. |
| `defaultBackoff` slice | `internal/plugin/config.go` | read-only | Safe. |
| `orderingEnabled` (`atomic.Bool`) | `internal/dispatch/trace_ordering.go:430-436` | atomic, init/env | Safe; trace code reads via `orderingOn()`. |
| `safego` panic counter | `internal/safego/safego.go` | atomic | Safe; not exported as metric. |
| `IDSource` (atomic) | `internal/types/types.go` / `cmd/voicegod` | atomic | Safe; injected not global. |
| legacy sink registry (`internal/sink`) | `internal/sink/` | global map + mutex | Only used by legacy path; cleanup removes. |
| Go-plugin/GRPC globals | external | managed | No direct app mutation. |

No race-prone mutable package global was found in non-test code on the reviewed paths. Per-instance state is otherwise guarded by package mutexes/atomics (`Dispatcher.mu`, `tripleWorker.activeMu`, `session.activeMu`/`settingsMu`, `enginePlugin.mu`, `sinkCache.mu`, `boundTransport.mu`, `TLSManager.reloadMu` + atomics). The notable **unprotected** state is inside sink adapters (`APIPlugin.armedRate`/`streamOpen`) because the contract assumes a single caller; that is F-01.

### 7.2 Goroutine inventory and stop conditions

| Goroutine | Owner | Stop / join | Residual risk |
|---|---|---|---|
| `Server.acceptLoop` (1/transport) | `Server.Serve` | transport close; `acceptWG.Wait` | none found. |
| `session.run` (1/conn) | `spawnSession` | read error, ctx, QUIT; `wg.Wait` in Shutdown | cleanup can block on writer (F-04). |
| `session.writer` (1/conn) | `run` after encoding detect | `writeClose` + drain; joined in cleanup | no write deadline → blocked write; drop of critical frames (F-04, F-19). |
| `tripleWorker.run` (1/triple) | `Dispatcher.getOrSpawn` | `quit`/cancel, idle TTL; `wg.Wait` in Shutdown | lanes unbounded (F-02); gate wait not cancellable (F-03). |
| `dispatch.recvPump` (1/active stream) | `streamChunks` | stream EOF/error or ctx cancel; recvCh send selects ctx | bounded; verified comments + tests. |
| `dispatch.plugin_cancel` (short-lived) | `cancelPluginUtterance` | 500 ms context | unbounded number under cancel storm; no capability gate. |
| `sinkCache.runOpen` (1/attempt) | `getOrOpen` | Open returns/timeout; late result closer | lateOpens capped at 2 + grace; background Close can race users (F-01). |
| `sink late-result closer` | timeout branch | Open returns | same. |
| `enginehost` manager (1/plugin) | `Supervisor.Boot` | supervisor ctx; waited in Shutdown | stops on `stopHealthWatcher` Ping (F-08); KickSpawn send blocks sender (F-06). |
| `enginehost` health watcher (1/READY plugin) | `startHealthWatcher` | stop + done | Ping no timeout; stop waits (F-08). |
| `enginehost` handshake timeout watcher | `dispenseAndCatalog` | handshake done or timeout | check no leak on success. |
| `plugin.Kill` watcher in `killBounded` | `killBounded` | Kill returns or timeout (abandon) | abandoned goroutine may outlive shutdown; acceptable but process may orphan (F-09). |
| `server.Serve` close-watcher | `Serve` | `closeWatcher` | calls Shutdown with same ctx; fine. |
| pprof/SIGUSR2 relay and capture | main | context / signal stop | capture limited in-flight; `/tmp` path with O_EXCL 0600. |
| TLS fsnotify/interval watchers | `TLSManager.Start` | `Stop` / ctx | verify reload error paths; reloadMu serializes. |

### 7.3 Lock ordering

- `Dispatcher.mu` → worker `ch` send under RLock; worker idle exit takes `d.mu.Lock`; `deregister` takes `d.mu.Lock`; `getOrSpawn` takes `d.mu.Lock`; no worker holds another lock across `d.mu` except `activeMu` briefly? `cancelClient` takes worker `activeMu`; check `Dispatcher.CancelClient` obtains no `d.mu` while holding worker lock; workers call `sinkCache.getOrOpen` and `Router` without `d.mu`. Order appears `d.mu` → worker locks, never reverse.
- `engineGate.mu` held across `EnsureReady`, `Synthesize`, stream, sink open/write, `Drain`, and `cancelPluginUtterance` launch; then `sinkCache.mu` inside `getOrOpen`/`invalidate` briefly. If sink ownership fix adds a per-module lock, acquisition order must be defined globally (engine gate → sink claim or sink actor without holding engine gate) to avoid deadlock between two engines and the module lock. This is a key design constraint for the F-01 fix (see ADR-001).
- `sinkCache.mu` is not held across `Open`/`Write`/`Close` (good), except `pluginForAttempt` and state updates.
- `enginePlugin.mu` guards state/client/catalog/waiters; `Supervisor.mu` guards plugin map/closed; manager calls `setState` under `p.mu`; `Supervisor.KickSpawn` calls `lookup` under `s.mu.RLock` then releases before send; no inversion found.
- `session.activeMu` guards active map and is taken in callbacks and cleanup; callbacks run on worker goroutine and never block (enqueue to writeCh non-blocking), so no lock inversion with dispatcher.
- `TLSManager.reloadMu` serializes reloads and calls `closeRevokedSessions` which calls session hooks (write deadline + close); no session locks involved; fine.

### 7.4 Resource leak / blocking checklist

| Path | Risk | Status |
|---|---|---|
| Session cleanup vs blocked writer | goroutine/slot leak until peer reads/closes | F-04, real |
| Sink handle shared and closed in background | use-after-close / panic / corrupt audio | F-01, real |
| Late sink opens | capped at 2 per module + grace; plugin/OS thread pinned in abandoned Open | mitigated, still possible exhaustion with repeated abandoned opens if device hangs beyond `lateOpenGrace` |
| Cancelled `EnsureReady` waiters | parked in slice until terminal state | minor memory, bounded by in-flight SPEAKs and handshake/backoff duration |
| Engine child processes after daemon SIGKILL | orphans | F-09, real; hardened unit workaround |
| `stopHealthWatcher` Ping | manager/teardown wedge | F-08, real |
| `Supervisor.KickSpawn` | session read-loop block | F-06, real |
| `cancelPluginUtterance` goroutines | bounded 500 ms each; unbounded burst count | low |
| Shutdown phase budget | later phases starved; sink close skipped | F-11, real |
| `Dispatcher.Shutdown` with expired ctx | workers may outlive shutdown call; process exits anyway; tests leak goroutines | F-11 |
| pprof bundle files | `/tmp` predictable path, O_EXCL/0600, limited concurrency | acceptable; document |
| Session write drops | terminal frame loss under slow reader | F-19, real by design; needs policy/metrics |

---

## 8. Findings table

Severity: **P0** = contract violation that can cause data race, corruption, or crash on supported configurations; **P1** = availability/correctness/compat bug likely in normal or plausible operation, or a dead enforcement layer; **P2** = hygiene, operability, maintainability, or lower-probability issue. Effort estimates are engineer-days for the minimal correct fix with tests, not the full redesign.

| ID | Sev | Area | Finding | Evidence | Effort | Confidence |
|---|---|---|---|---|---|---|
| F-01 | **P0** | Sink ownership | Cached sink handle (one per output module) is shared across all triple workers and engines without serialization; sink API forbids concurrent callers. Concurrent `Write`/`Drain`/`Cancel`/`Close` on real ALSA/JACK adapters: data race on `armedRate`/`streamOpen`, interleaved audio, send-on-closed-channel panic in JACK `stop`, use-after-close from `invalidate`. Test fake masks it. | `pkg/api/sink/sink.go:38-41`; `internal/dispatch/sink.go:40-43,158-191,398-417`; `internal/dispatch/dispatch.go:580-622`; `plugins/output/alsa/apisink.go:40-41,106-145`; `plugins/output/jack2/apisink.go:45-49,114-160`; `plugins/output/alsa/writer.go:136-140,776-805`; `plugins/output/jack2/writer.go:202-205,868-901`; `cmd/voicegod/integration_harness_4_12_test.go:196-201` | 2–4 d minimal (per-module ownership claim + safe invalidate) + 1–2 w arbiter | High (static); must reproduce with race test |
| F-02 | P1 | Backpressure | Effective per-triple queue is unbounded: worker drains ingress chan into unbounded `lanes [5][]Request` each loop. `ErrQueueFull` only checks `w.ch`. Priority only orders drained items; no aging/preemption; `types.Preempts` unused. | `internal/dispatch/dispatch.go:382-389`; `internal/dispatch/triple.go:63-65,177-194,939-993`; `internal/types/types.go:39-63` | 3–5 d | High |
| F-03 | P1 | Dispatch/scheduling | Per-engine gate is an unconditional `sync.Mutex`; acquisition ignores `ctx`; capabilities (`ReentrantSynthesis`, `SharingMode`, `SupportsCancel`) never consulted; Drain held under gate; Cancel RPC unconditional/fire-and-forget; head-of-line blocking across clients/priorities; STOP latency tied to prior watchdog. | `internal/dispatch/dispatch.go:580-622`; `internal/dispatch/triple.go:427-428,462-493,505-535,542-553,603-627`; cap announcements `cmd/voicego-engine-espeak-ng/engine.go:252-253` (all engines `SHARING_SHARED`) | 3–5 d ctx-aware gate + caps; 2–4 w pool | High |
| F-04 | P1 | Session liveness | No write deadline on session connections; cleanup waits `<-writerDone` before `conn.Close()`. A non-reading peer blocks writer in `Write`; on any non-shutdown exit (idle timeout, half-close, read error, QUIT) cleanup blocks, pinning goroutine, transport slot, and session entry indefinitely (UNIX default idle infinite). | `internal/server/session.go:539-566,599,635-653,768-789`; only `SetWriteDeadline` at `internal/transport/tls_transport.go:415` | 1 d + policy | High |
| F-05 | P1 | SSIP wire | Text-mode async failures are bare single-line `502`/`503`; code comment admits stock clients treat only 7xx as async and will read it as reply to next command. Binary mode uses id continuation. Not in WIRE_DIVERGENCES. Reply desync/cancel ambiguity for libspeechd/Orca clients. | `internal/server/session.go:1976-2004`; `docs/WIRE_DIVERGENCES.md` | 0.5–1 d decide/document; 1–2 w conformance | High (design risk) |
| F-06 | P1 | Session/plugin | `KickSpawn` blocks the session read loop: `spawnReq` is unbuffered, only manager receives, manager can be in 30 s handshake or up to 16 s backoff/teardown; `SET OUTPUT_MODULE` calls it synchronously. Violates "SET never blocks (Orca-safe)". | `internal/plugin/plugin.go:104,174-190,247-284,298-317,511-556`; `internal/plugin/supervisor.go:232-243`; `internal/server/session.go:985-988` | 0.5 d | High |
| F-07 | P1 | Config | `config.Validate` is never called by `main` or `-lint`; unknown TOML keys ignored (`toml.Decode` without `Undecoded`); invalid limits/min_tls_version tolerated; `validate="strict"` not wired; duplicate output names overwrite; docs assert validation/ALSA requirement. | `internal/config/validate.go:32,213,269,315,388`; `internal/config/load.go:64-68`; `cmd/voicegod/main.go:94-116,129-131,435,486,550-560`; `internal/config/types.go:167-170`; `internal/server/listener.go:105-117`; `docs/CONFIG.md:131-132,138`; `docs/DEPLOYMENT.md:172` | 2–3 d | High |
| F-08 | P1 | Supervision | `stopHealthWatcher` blocks on `healthDone` while watcher may be blocked in go-plugin `rpc.Ping()` (context.Background, no timeout). Manager calls it before every restart and teardown; a wedged-but-alive plugin wedges the manager, prevents kill/respawn, and blocks shutdown before `Shutdown` RPC/`killBounded`. | `internal/plugin/plugin.go:443-506,511-514,582-605`; `hashicorp/go-plugin@v1.8.0/grpc_client.go:127-133` | 1–2 d | High |
| F-09 | P1 | Process lifecycle | Engine children have no `Pdeathsig`/process group; `voicegod` SIGKILL leaves engine processes alive (hardened unit cleans via `pkill -f`). Crash path calls raw unbounded `gpClient.Kill()`. `Managed:false` and full host env inherited. | `internal/plugin/config.go:92-118`; `internal/plugin/plugin.go:511-516,609-630`; `contrib/systemd/voicegod.service.hardened` (ExecStartPre) | 1–2 d | High |
| F-10 | P2 | Plugin state | `StateBusy` declared but never entered; SPEC §3 BUSY transitions missing; supervisor doesn't drain in-flight SPEAK itself (relies on dispatcher); stale comments say the drain hook is in Supervisor.Shutdown. | `internal/plugin/state.go:20`; `internal/plugin/plugin.go` setState sites (`233,299,300,308,315,521,528,534,564,574,606`); `internal/plugin/supervisor.go:364-403`; `internal/plugin/plugin.go:588-591` | 0.5 d (or with F-03) | High |
| F-11 | P2 | Shutdown | One 5 s `graceCtx` shared by server, dispatcher, supervisor, pprof phases; late phases can start expired; dispatcher skips `sinkCache.closeAll` when wait times out; error paths call `shutdownSupervisor(rootCtx)` unbounded. | `cmd/voicegod/main.go:210,241,248,255,270,392-426`; `internal/dispatch/dispatch.go:466-504` | 1–2 d | High |
| F-12 | P1 | SSIP semantics | Many verbs are stubs/aliases or ignore arguments: STOP ignores scope; CANCEL id collapses to self; PAUSE/RESUME ack-only; BLOCK ack-only; CHAR/KEY/SOUND_ICON alias to SPEAK; HISTORY GET CLIENT_ID only; STOP during sink `Drain` does not `sink.Cancel` (residual audio); WIRE_DIVERGENCES documents only two. | `internal/server/session.go:820-846,847-885,1464-1495`; `internal/dispatch/triple.go:542-553`; `docs/WIRE_DIVERGENCES.md`; `docs/SSIP_VERBS.md` | 1–2 w | High |
| F-13 | P2 | Versioning | `server.Version = "0.3.7"` advertised by X-CAPABILITIES contradicts v2.0.4 tag/CHANGELOG; no `debug.ReadBuildInfo`/ldflags; no daemon protocol version negotiation beyond capability text. Engine protocol versioning is sound. | `internal/server/server.go:49-53`; `internal/server/session.go:1730-1771`; `CHANGELOG.md`; `pkg/api/engine/v1/version.go` | 0.5 d | High |
| F-14 | P2 | Observability | No metrics endpoint or exporter, histograms, tracing, correlation ids, JSON logs; counters are private atomics; DESIGN_OBSERVABILITY references non-existent files and config section; latency targets unmeasured in daemon. | `cmd/voicegod/main.go:92-116,299-336,605-838`; `internal/dispatch/dispatch.go:532`; `internal/server/session.go:180-195`; `internal/safego/safego.go`; `DESIGN_OBSERVABILITY.md` | 1–2 w V1 | High |
| F-15 | P2 | Docs/artifacts | Extensive doc drift: SPEC_V2 marked DOC ONLY / stale sections; ARCHITECTURE_V2 concurrency claims; WIRE_DIVERGENCES incomplete; CONFIG/DEPLOYMENT false; root SPEC/SSIP_VERBS/AUDIT stale; no docs/adr or docs/decisions.md; broken ignored examples; stale default systemd unit; hardened unit uses pkill. | `docs/SPEC_V2.md:3-7,§1.3,§2.2,§2.3,§2.5,§3,§7.5,§10`; `docs/ARCHITECTURE_V2.md`; `docs/WIRE_DIVERGENCES.md`; `docs/CONFIG.md`; `docs/DEPLOYMENT.md`; `SSIP_VERBS.md`; `AUDIT.md`; `examples/skeleton`, `examples/http_cloud`; `contrib/systemd/*` | 2–4 d focused; ongoing | High |
| F-16 | P2 | Layering/dead code | Legacy `internal/daemon`, `internal/engine`, `internal/sink`, `plugins/speech/*` remain; config imports legacy engine/sink; output plugins import legacy `internal/engine`/`internal/sink` for types; two sink interfaces; server imports config; `pkg/api/transport.Options` duplicates server.Policy fields. | `go list` edges in §3.1; `internal/daemon/daemon.go`; `internal/engine`; `internal/sink`; `plugins/speech/espeak`; `pkg/api/transport/transport.go:118-163`; `internal/server/listener.go:23-55`; `internal/server/server.go` imports | 2–4 d cleanup; 2–3 d transport options | Medium (behavioural risk of deletions needs care) |
| F-17 | P2 | Gates/CI/tests | Race target omits transport/ssip/config/plugins/pkg/sdk; gate omits race and verify-ldd; no CI config; fake sinks mask F-01; one fuzz target; no synctest; no first-chunk/synth-start thresholds. | `Makefile:55-56,73-78`; `cmd/voicegod/integration_harness_4_12_test.go:153-215`; `internal/ssip/fuzz_framing_test.go` | 1–2 d | High |
| F-18 | P2 | mTLS/plugin hardening | Good mTLS core, gaps: TLS 402 code collides with `CodeErrNoSuchClient`; go-plugin not using `AutoMTLS`/`SecureConfig`; full env inherited; discovery trusts any executable file in `plugin_dir`; PQ key exchange default is undocumented/untested; PQ cert authentication unavailable in Go 1.24 stdlib. | `internal/ssip/codes.go:103`; `internal/transport/tls_transport.go:263,416`; `internal/transport/tls.go:303-328`; `internal/plugin/config.go:92-118`; `internal/plugin/discovery.go:206-272`; `MTLS_SETUP.md` | 1–2 d docs/tests; 2–3 d plugin mTLS | Medium |
| F-19 | P2 | Session write queue | `writeCh` cap 512 FIFO non-blocking drop; terminal frames (END/CANCELLED/ERR) dropped when full (known design tradeoff), counters not exported; stale `criticalCh` comment; writer continues after write error (debug log only). | `internal/server/session.go:590-691,539-566` | 0.5 d cleanup/metrics; policy with F-04 | High |
| F-20 | P2 | Error taxonomy | Queue-full uses numeric 502 same as internal error; SSE/SSIP error codes not reflected as structured metrics/log fields; strict/warn behaviors inconsistently enforced; no cause codes on dispatch/engine errors beyond sentinel strings. | `internal/server/session.go:1171-1199,1976-2004`; `internal/ssip/codes.go:137-148`; `internal/plugin/errors.go` | 1–2 d | Medium |

---

## 9. Top architecture risks

1. **Shared audio sink without an owner (F-01, P0).** On the default multi-engine setup, two engines speaking at once to the same output module have >1 goroutine in one sink handle. Real ALSA/JACK adapters are not thread-safe and assume a single upstream caller; symptom range is a data race, garbled/interleaved speech, a panic contained per worker (dropping the utterance), or a handle closed under a live writer. The existing fake sink hides this; the fix is a single-owner arbiter or claim protocol with a reproduction test.
2. **Backpressure that does not bound work (F-02, P1).** The bounded channel is a façade over unbounded lane slices. A fast or buggy client (or rapid navigation fan-out across voices) can grow memory without limit, the promised 502 queue-full never comes, priority becomes "priority among what arrived since last loop", and STOP may leave large queued sets to cancel. This directly undermines the bounded-queue design goal.
3. **Blocking chains in the control plane (F-04, F-06, F-08, F-09, P1).** A non-reading SSIP client blocks its writer and cleanup; `SET OUTPUT_MODULE` blocks a session on an unbuffered manager channel; a wedged gRPC server blocks the engine manager inside Ping teardown; a `SIGKILL` of the daemon orphans TTS subprocesses. Individually each can be triggered by a stuck client, a cycling engine, or a service restart; together they break "always-on voice" availability and shutdown determinism.
4. **Wire/behaviour drift with clients (F-05, F-12, F-13, P1/P2).** Text-mode async errors are sent in a frame style the code itself notes stock SSIP clients misparse; STOP/CANCEL scope and id semantics are incomplete; several verbs are silently ack-only; the advertised version is 0.3.7; divergences are under-documented. Orca/spd-say compatibility is an explicit product goal and is currently validated mostly against in-house expectations rather than a conformance matrix.
5. **Declared invariants not enforced by configuration or capability (F-07, F-03, F-10, P1).** Validation code is dead, strict modes are placeholders, capability fields are advertised but ignored, and state-machine enums contain unreachable states. This is a pattern: documentation/comments describe a stronger contract than the runtime provides. The engine supervision core is good, but the integration seams are where the contract leaks.

Sixth, cross-cutting: **no observability to detect or regress any of the above (F-14)** and no CI gate covering race/verify-ldd.

---

## 10. Modern Go for 2026/2027: what applies and what does not

Local toolchain is Go 1.24.4. Go 1.24 is no longer the newest supported line; a toolchain upgrade should be planned and verified against CGO/backend builds. The items below are judged against this daemon (I/O, goroutines, gRPC, CGO audio, local process supervision), not as a feature checklist.

| Feature (availability) | Verdict for voicego | Concrete use |
|---|---|---|
| `testing/synctest` (experimental `GOEXPERIMENT=synctest` in 1.24; stable in Go 1.25) | **Adopt — high value** after upgrade | Deterministic tests for plugin backoff (1/2/4/8/16 s), handshake timeout, health ping timeout, dispatcher watchdogs (12 s/3 s), idle TTL, sink open timeout/late-open grace, TLS reload interval, session drop rate limits. Eliminates slow/flaky timer tests. |
| `context.WithCancelCause` / `context.AfterFunc` (1.20 / 1.21) | **Adopt — high value** | Carry explicit cancel causes (`shutdown`, `client-stop`, `preempt`, `wedge`, `session-closed`) instead of re-deriving from `ctx.Err()`; `AfterFunc` to arm watchdogs/cancel hooks without extra goroutines; helps F-03/F-04/F-08 classification. |
| `sync.WaitGroup.Go` (Go 1.25) | **Adopt — low effort** after upgrade | Replace manual `Add/go/defer Done` in Server, Supervisor, Dispatcher, watchers; reduces goroutine bookkeeping mistakes. |
| `log/slog` (already used) | **Adopt more** | JSON handler for journald/CI, stable event names, `slog.Group` per subsystem, correlation fields (`client_id`, `msg_id`, `utterance_id`, `engine`, `output_module`), context-aware logger. No new stdlib needed beyond policy. |
| `crypto/mlkem` / PQ TLS (Go 1.24) | **Already active for key exchange; document + test, no code change** | Go 1.24.4 `crypto/tls` default curve list includes `X25519MLKEM768` for TLS 1.3 (`crypto/tls/defaults.go:16-24`, comment `common.go:777-779`); `GODEBUG=tlsmlkem=0` disables. voicego's `BuildServerTLSConfig` sets `MinVersion=1.3` but not `CurvePreferences`, so the hybrid is negotiated by default. Add a test asserting default negotiation and document it in `MTLS_SETUP.md`. Direct `crypto/mlkem` use is unnecessary. PQ **signatures** (ML-DSA) are not in Go 1.24 `crypto/x509` (no ML-DSA sources in the toolchain); revisit when stdlib/cert tooling supports them. |
| `iter.Seq` range-over-func (1.23) | **Selective / low value now** | Useful for a chunk pipeline or catalog iteration if one emerges, but the hot path is streams and channels; rewriting loops for style is churn. Leave unless profiling/readability demands it. |
| Generics (1.18+) | **Already sufficient; no rewrite** | Use for small helpers (`min` used, `slices`/`maps` cleanup in catalog indexes) where it reduces code; do not genericize channels/workers. |
| `slices`, `maps` (1.21) | **Adopt opportunistically** | `slices.Sort`, `slices.Contains`, `maps.Clone`, `slices.DeleteFunc` in catalog/config/discovery keep code shorter and less error-prone. |
| `unique`, `weak` (1.24) | **Not applicable** | No interned labels/registry with reclaimable cache; `weak` could only serve an engine/sink handle cache that does not exist. Avoid. |
| `os.Root` (1.24) | **Low value / consider narrowly** | Could sandbox config include-file reads or plugin verification paths; plugin discovery intentionally resolves symlinks and execs external binaries, so `os.Root` does not solve the trust boundary. Do not add for appearance. |
| Fuzzing (1.18+) | **Adopt — high value, low effort** | Existing framing fuzz target; add native fuzz targets for `ssip.Reader.ReadCommand`/`ReadData` text parser, `SplitCommand`, config TOML decoding + validation, and session verb dispatch; run short `-fuzztime` smoke in gate/CI. |
| PGO (1.21+) | **Defer; measure first** | Daemon time is dominated by syscalls, gRPC serialization, subprocess/CGO TTS, and audio; Go-code CPU share unknown. Establish first-chunk/throughput baseline first; enable PGO only if a profile shows a CPU-bound Go hotspot worth 5%+. |
| `runtime/debug.ReadBuildInfo` / `-ldflags -X` | **Adopt — small effort** | Replace stale `server.Version` constant with build info (version, commit, dirty); expose in `X-CAPABILITIES` and startup log (F-13). |
| Enhanced `net/http` ServeMux patterns (1.22) | **Low value; use for debug/metrics** | The optional debug HTTP server can use method/path patterns and explicit `ReadTimeout`/`IdleTimeout`; `/metrics` should be on loopback or a UNIX socket, not the public SSIP surface. |
| `net/http` mTLS / TLS config | **Already good; keep crypto/tls** | No HTTP API is needed for SSIP; do not move transport control to HTTP. |
| Per-goroutine pprof labels / `runtime/trace` | **Adopt with observability work** | Label session/worker/engine goroutines for pprof and runtime trace; helpful for future wedge investigations. |
| `errors.Join` (1.20) | **Already used** (sink closeAll); keep | Use for shutdown multi-phase error reporting. |
| Go module/toolchain policy | **Plan upgrade** | Bump toolchain after testing `real` builds and CGO; track Go release notes for further TLS/PQ and `slog`/`net/http` changes. Do not chase unreleased features. |

---

## 11. Phased improvement plan

Ordering principle: fix unsafe shared ownership and blocking chains first (availability, correctness), enforce existing contracts next (config, supervision, queue bounds), then invest in operations/conformance. Every phase should add regression tests and leave the gate stronger.

### 11.1 Fast wins (days)

| # | Task | Findings | Acceptance |
|---|---|---|---|
| 1 | **Make sink access single-owner or serialized (minimal safe fix).** Implement a per-module claim/lock in `sinkCache` or a dedicated sink arbiter; ensure `Write`→`Drain`/`Cancel` for one utterance runs under one owner and `invalidate`/`Close` cannot overlap a live user (refcount or only-owner closes; release claim before background close). Do this before adding concurrency. | F-01 | A new race test with two engines + one shared fake sink that is **non-thread-safe** and detects concurrent entry passes under `go test -race`; real-tagged build compiles; read/write/drain/cancel interleaving test passes. Record options in ADR-001. |
| 2 | **Fix session writer liveness.** Add a bounded write deadline (e.g. 2 s) around each conn write/Flush; on first write error, poison the writer and close the connection (causing the reader to unwind). In `cleanup`, close the connection (or at least set a deadline) before waiting for `writerDone`; cap the join with a deadline and log if it expires. Export drop counters. | F-04, F-19 | A test with a client that stops reading after SPEAK: session exits within deadline, slot released, no goroutine leak (`goleak`-style or count). Shutdown still flushes cleanly for reading clients. |
| 3 | **Make `KickSpawn` non-blocking.** Either make `spawnReq` buffered with drop-if-full semantics for kicks, or have `KickSpawn` launch a short-lived goroutine / check manager idle state; never block the session read loop. Ensure repeated SET calls cannot grow goroutines/buffers. | F-06 | Test: manager blocked in handshake/backoff; `SET OUTPUT_MODULE` replies 216 within <5 ms (measured), session continues serving GET. |
| 4 | **Wire config validation and strict parsing at boot and `-lint`.** Call `config.Validate` in `main.run` and lint; check `md.Undecoded()` and return unknown-key errors; fix or implement negative-limit and min_tls_version validation; make `load`/`validate` tokens either enforced or rejected; implement or explicitly drop `validate="strict"` (owner decision ADR-005). Update docs after code. | F-07, F-15 | Invalid config matrix rejected before binding sockets; unknown key test; `-lint` uses same validation; `docs/CONFIG.md`/`DEPLOYMENT.md` match code. |
| 5 | **Stop health-watcher pinning.** Run health Ping with a short timeout (e.g. 2 × HealthInterval) via a context derived from a cancellable watcher ctx; `stopHealthWatcher` cancels the ctx and waits with a bound; if watcher does not stop, proceed to Kill and mark it detached. Use `killBounded` on the crash path. | F-08, F-09 (part) | Test with a stub engine whose gRPC server stalls: manager restarts it or marks DEAD within bound; shutdown returns within KillTimeout. |
| 6 | **Version identity.** Replace `server.Version` with build-info-derived version (`debug.ReadBuildInfo`, ldflags optional) and include in `X-CAPABILITIES`/startup log; add a test matching tag/CHANGELOG policy. | F-13 | `X-CAPABILITIES` reports current version/commit; unit test; release script documented. |
| 7 | **Strengthen gates.** Extend `make race` to all packages (transport, ssip, config, plugins, pkg/sdk); add race + `verify-ldd` + short fuzz smoke to `gate` or a new `make ci`; add a minimal CI config (whatever host is used) or document the exact pre-push command. | F-17 | `make gate` fails on a deliberately introduced race in transport/plugin; `verify-ldd` enforced. |
| 8 | **Doc truth pass and stale artifacts.** Fix `CONFIG.md`/`DEPLOYMENT.md` to match post-fix code; update `WIRE_DIVERGENCES.md` with current stubs and text async error; delete or move stale root docs; fix `examples/` imports or remove; fix default systemd unit flags; create `docs/adr/` and `docs/decisions.md` and record ADR-001 (sink ownership) and the version/validation decisions; remove `criticalCh` stale comment. | F-15, F-19, F-16 (part) | Link check + grep for stale flags/vars; docs reviewed; ADR files exist. |
| 9 | **Text async error decision spike.** Reproduce with a small probe using stock libspeechd semantics (or unit-level client model) what a bare 502/503 after 225 does to next-command parsing; choose compatibility strategy (likely 7xx event or documented behavior flag). Can be done as ADR decision with a small test, not a full bake-off. | F-05 | Documented decision + test against modeled/real client; WIRE_DIVERGENCES updated. |
| 10 | **One more fuzz target and timing test seed.** Add text SSIP parser fuzz target; start using `testing/synctest` after toolchain upgrade for one watchdog/backoff test to prove the pattern. | F-17, §10 | Fuzz smoke passes; deterministic timer test runs in ms. |

### 11.2 Next (weeks)

| # | Task | Findings | Acceptance |
|---|---|---|---|
| 11 | **Bounded, priority-correct queues.** Bound total pending per triple (`ch` + lanes) or replace channel+lanes with a single bounded per-triple priority queue + wakeup signal; enforce QueueSize on admission; define aging/preemption policy (ADR-002); implement `Preempts` semantics or remove the dead API; make queue-full observable. | F-02 | Load test: 10× queue capacity flood from one client stays under memory bound and returns 502/503 per policy; IMPORTANT preempts lower priority per table; no worker/lane races under `-race`. |
| 12 | **Output arbiter design and implementation.** ADR-001 follow-up: a per-module component owns the sink handle and all device operations; triple workers submit utterances/chunks with claim handling; cross-engine ordering/preemption policy explicit; close/invalidate only through arbiter; JACK `stop()` made race-safe or unreachable under claim; sink format policy revisited (per-utterance claim vs format pin). Optionally allow per-engine handles only if backend allows multiple opens (verify ALSA dmix/PipeWire and JACK ports). | F-01 | Non-thread-safe contract test; two engines concurrently speaking to same module produce serialized, clean audio (no interleaving); device loss mid-utterance reopens without panic or loss of other client's work; latency gate not regressed. |
| 13 | **Capability-driven engine concurrency and ctx-aware gate.** Replace `sync.Mutex` wait with channel semaphore/select on ctx; read `ReentrantSynthesis`, `SharingMode`, `SupportsCancel` from `EngineInfo` into a scheduling policy; gate pool or serialization per capability; capability-gate `Cancel` RPC; keep serial policy for current shared engines; plan process pool (see DESIGN_ENGINE_POOL) only with measurements. | F-03, F-10 | `STOP` during gate wait returns `703` within target; reentrant stub engine synthesizes concurrently when advertised; serial engines unchanged; benchmark gate wait/cancel latency. |
| 14 | **Supervisor hardening.** Add `Pdeathsig`/process-group management (or systemd cgroup documentation if only supported deployment), kill on parent death best-effort; make `shutdownSupervisor` and failure paths bounded; remove or implement `StateBusy`; clean waiters on ctx cancel; consider go-plugin `AutoMTLS`/`SecureConfig` and env allowlist; validate plugin binary ownership/permissions; document trust model. | F-08, F-09, F-10, F-18 | SIGKILL voicegod test leaves no engine process (within bound); plugin server stall test; shutdown total bounded across phases; state tests updated. |
| 15 | **Shutdown phases with independent deadlines.** Give each phase its own bounded context within the overall grace; always close sinks (or explicitly force-close after worker timeout); supervisor drain contract aligned with SPEC §3 or spec amended; ensure error paths bounded. | F-11 | Failing sink/worker test shows each phase honored; total ≤ grace; sinks closed. |
| 16 | **Observability V1.** Internal metrics registry (counters/gauges/histograms): queue depth/lane counts, queue rejects, gate wait, first-chunk and synth-start latency histograms, engine state/restarts/crashes, sink opens/failures/late opens, session count/drops, gRPC status counts, TLS handshakes/revocations; Prometheus/OpenMetrics text endpoint on loopback/debug server; JSON slog option with stable fields and correlation ids; export existing atomics; wire `timestamp_us` or host monotonic timing for first-chunk latency; update/remove DESIGN_OBSERVABILITY. | F-14, F-19 | `/metrics` scrape shows all indicators in a live test; first-chunk histogram measured in harness; log JSON parse test. |
| 17 | **SSIP conformance wave.** Implement `CANCEL <id>` via `CancelMessage`; honor scopes for STOP/CANCEL/PAUSE/RESUME or return explicit errors; implement BLOCK semantics (or document ack-only); implement or explicitly reject CHAR/KEY/SOUND_ICON aliasing; expand HISTORY; text async error decision implemented; fix `sink.Cancel` on drain cancellation; run compatibility tests with libspeechd/`spd-say` and Orca add-on; expand WIRE_DIVERGENCES; address ROADMAP v2.1.0 4xx→3xx decision. | F-05, F-12 | Conformance matrix (verbs × client) passes; no reply desync in fault injection; docs match. |
| 18 | **Config/release/docs cleanup and legacy removal.** Move `AudioChunk`/format types to `pkg/api` or `pkg/api/types`; remove `internal/sink` legacy interface or rename/isolate; delete `internal/daemon`, unused `plugins/speech/*` (or move to `attic/` with rationale); fix layering (`server` should not import `config` types if avoidable; consolidate transport options/policy); regenerate example configs; ADRs. | F-16, F-15 | `go list` graph clean; build/test/gate pass; docs links valid. |
| 19 | **Test modernization and soak.** Convert timer tests to `synctest`; add long-running fault-injection soak (engine crash loop, wedge, sink loss, TLS revocation during speech, slow readers); property tests for queue ordering/preemption; fuzz smoke in gate. | F-17 | CI/soak report with zero races, bounded memory/goroutines. |

### 11.3 Strategic (quarters)

| # | Task | Rationale / acceptance |
|---|---|---|
| 20 | **Engine process pool and cross-engine scheduling.** Turn DESIGN_ENGINE_POOL into an ADR and prototype only where measurements justify (piper/espeak-ng shared-state constraints vs per-utterance subprocesses); fair scheduling across clients/voices, preemption with fast fade/cancel, IMPORTANT latency. | Enables true parallel synthesis per CLAUDE.md goals beyond per-engine serialization; criteria: p99 synth-start under mixed load, cancel-to-silence latency, CPU/RSS per worker, no TTS symbol collisions (separate processes). |
| 21 | **Audio device arbiter / mixer policy.** Decide whether cross-engine output is serialized by an arbiter or mixed (per-stream gain/ducking); PipeWire/JACK routing strategy; ALSA crackle and piper streaming items from ROADMAP; underrun metrics. | Directly improves audible quality and preemption; requires ADR/bake-off if mixing vs serialization is contested. |
| 22 | **Full SSIP conformance and compatibility program.** Automated client matrix (libspeechd, `spd-say`, Orca add-on, custom binary-framing clients), optional wire profile/version flag for 3xx canonicalization; fuzzing and interoperability around mTLS/binary framing. | Keeps product promise "existing libspeechd clients work unchanged" testable. |
| 23 | **Security posture and toolchain.** Toolchain upgrade cadence (1.25+/current), PQ TLS documentation + hybrid negotiation test, PQ certificate authentication when stdlib supports ML-DSA, plugin IPC `AutoMTLS`/`SecureConfig` and minimal env, binary integrity checks, `/metrics` exposure policy. | Future-proofs mTLS and local plugin boundary; acceptance: upgrade tested with real builds; TLS tests cover hybrid and revocation; plugin auth documented. |
| 24 | **SLO/perf program.** Automated first-chunk ≤50 ms and synth-start p99 ≤30 ms gates on dedicated hardware, profiling budget, PGO only if justified, memory/goroutine soak gates, release regression dashboard. | Makes latency targets enforceable; evidence before optimization. |
| 25 | **Operational maturity.** Packaging/install targets aligned with unit files, crash-loop/orphan-free systemd integration (no `pkill`), observability dashboards and runbooks (`docs/LISTENING.md` refreshed), stable error taxonomy and cause codes. | "Always-on voice" operability for accessibility users. |

---

## 12. Metrics to validate the plan

| Metric | Current baseline | Target after plan | Method |
|---|---|---|---|
| Sink concurrency test (non-thread-safe sink, two engines, same module) | Missing; race latent | Passes with `-race`, no concurrent entry/callback; zero interleaved audio in loopback test | New integration/race test |
| `go test -race ./...` | Only core subset in `make race` | Whole tree, zero races, in CI/gate | `go test -race ./...` |
| Effective queue bound under flood | Unbounded lanes (F-02) | Memory and pending requests ≤ configured `QueueSize` per triple (or documented total), 502 rate follows policy | Fault/load test with stub engine backpressure |
| `SET OUTPUT_MODULE` p99 latency | Can block up to ~30 s (handshake) / ~16 s (backoff) | ≤ 5 ms reply-to-session, ≤ 1 ms server-side (216 reply) | Synctest + client timing test |
| Session cleanup with non-reading client | Can hang indefinitely | Session exits ≤ write deadline + small slack; slot released; goroutines return | Test with stalled TCP/UNIX peer |
| Cancel to `703 CANCELLED` p99 | Bounded by prior watchdog (up to 12 s first chunk) or current chunk; gate wait uncancellable | ≤ 200 ms p99 from client CANCEL in normal operation; ≤ 500 ms under engine wedge; IMPORTANT preemption tracked | Harness timing with stub slow engine |
| First chunk latency | Target ≤ 50 ms (not measured in daemon) | ≤ 50 ms p95/p99 under nominal load; histogram exported | perf harness + `/metrics` |
| Synth-start p99 (short utterance) | Target ≤ 30 ms p99 (not measured) | ≤ 30 ms p99 on reference hardware, tracked in CI/perf run | Benchmark harness with real engine tags |
| Engine crash recovery MTTR | Backoff 1/2/4/8/16 s; health interval 1 s; Ping may block | Crash detected within 2 × health interval; first restart within budget; DEAD after max 5 with 503 | Stub fault tests + metrics |
| Orphan engine processes after daemon SIGKILL | Persist (systemd pkill workaround) | Zero within 1 s (best effort via Pdeathsig/process group + cgroup) | Process inspection test in dedicated cgroup/namespace |
| Shutdown time and completeness | Shared 5 s grace; sink close skipped on timeout | Each phase bounded; total ≤ grace; all sinks closed; all plugins dead; exit 0 | Shutdown test with hung sink/plugin |
| Invalid config rejection | Not enforced | 100% of schema rules rejected at boot/`-lint`; unknown keys rejected (or explicit warning policy); zero bind before validation | Config test matrix |
| SSIP conformance | Partial; docs list 2 divergences | Matrix for all implemented verbs and async events passes; WIRE_DIVERGENCES matches code | Client harness with libspeechd/`spd-say`/Orca |
| Observability coverage | None exported | Every finding's failure mode has a counter/gauge/histogram/log event; `/metrics` scrape in live test | Live test + scrape diff |
| Fuzz coverage | Binary framing only | Text parser, command split, config load/validate, session verb dispatch smoke targets in gate | `go test -fuzz` smoke |
| Documentation truth | Known drift | CI/link check; no doc claim contradicted by tests; ADRs for contested decisions | Review + grep checks |

---

## 13. Proposed decisions (ADRs to write)

The repository has no `docs/adr/` yet. Recommended ADRs (the first two are needed before/with the fast wins; the rest follow):

- **ADR-001 — Output sink ownership and arbitration (needed now).** Options: (a) per-module serialized claim (utterance-level lock/claim; simple, preserves current one-handle/one-backend assumption, causes cross-engine queueing), (b) per-module owner goroutine/actor that owns the handle and receives write/drain/cancel commands (serializes device access, removes callers touching plugin, natural place for preemption and metrics), (c) per-engine handles where backend supports multiple opens (removes sharing but ALSA/JACK device arbitration and format negotiation become harder; verify with ALSA/PipeWire/JACK). Recommendation: (b) as the target, (a) as the immediate stop-gap; the safe API contract must be enforced regardless. This is not contested enough for a bake-off; if mixing multiple streams is desired, make that a separate design with an audio prototype.
- **ADR-002 — Queue bounds, priority and preemption semantics.** Decide whether per-triple queue bound is `QueueSize` total, how lanes count, aging, and whether `types.Preempts` (speech-dispatcher `resolve_priorities` semantics) is implemented or removed. Recommendation: total bound per triple, strict priority with aging, implement preemption only for in-flight low-priority items when an IMPORTANT arrives, and document precise behavior. If several priority policies are plausible, a small benchmark/bake-off on stub workloads is justified with criteria: latency for IMPORTANT, starvation bound, queue-full rate, memory bound.
- **ADR-003 — Engine concurrency policy driven by capability.** Define how `ReentrantSynthesis`, `SharingMode`, `SupportsCancel` map to scheduling (serial gate, bounded pool, per-utterance engine worker). Recommendation: keep serial for current engines, add capability parsing and a pool design gated by measurements; use DESIGN_ENGINE_POOL as input. This is a candidate for a later bake-off if process-pool designs compete on cold-start latency and memory.
- **ADR-004 — Text-mode asynchronous error wire contract.** Options: keep bare 5xx (current) and document; emit 7xx-style events only; emit id-bearing multi-line form for text too; negotiate via capability/extension. Recommendation: verify against actual libspeechd/Orca parser behavior, then prefer a form that cannot be mistaken for a command reply (likely 7xx-compatible event or capability-gated extension), with WIRE_DIVERGENCES entry. This is genuinely contested on compatibility; a small client-probe bake-off (stock libspeechd vs custom client) with measurable parse success is recommended rather than guessing.
- **ADR-005 — Config strictness and strict engine validation.** Unknown-key policy (error vs warn), whether `validate="strict"` is implemented at boot (SPEC says yes) or removed from schema, ALSA-required enforcement, and validation responsibility split (`Load` structural vs `Validate` semantic). Recommendation: unknown keys error by default in v2 config (with explicit escape hatch if needed), call `Validate` at boot/`-lint`, implement strict engine validation via `Validate` RPC or remove the token until implemented.
- **ADR-006 — Plugin process lifecycle and trust.** `Pdeathsig`/process group vs systemd `KillMode=mixed`/cgroup; go-plugin `AutoMTLS`/`SecureConfig`; environment allowlist; plugin binary permission/ownership policy. Recommendation: process group + Pdeathsig best effort, bounded kill everywhere, env allowlist, optional AutoMTLS; document that local user owns binaries.
- **ADR-007 — Observability interface and metric naming.** Registry endpoint (loopback HTTP and/or UNIX socket), metric names/units, log JSON schema, correlation id propagation, latency definition (request received → first PCM written/flushed). Recommendation: implement V1 in-process metrics with histogram buckets tailored to 50 ms target (e.g. 1, 5, 10, 25, 50, 100, 250, 500 ms, 1 s, 5 s); export via debug HTTP bound to loopback.

---

## 14. Open questions and blockers

1. **Deployment and device-sharing policy.** Which output backends must support simultaneous multi-engine speech: one device serialized (one engine at a time) or mixed/ducked streams? This determines ADR-001 target and the priority/preemption semantics. The current code assumes one backend handle per process and one stream at a time.
2. **Real client behavior for async errors and stops.** Need confirmation from the installed libspeechd/Orca versions on how unsolicited 5xx and `CANCEL <id>` are handled; a live client probe (outside this read-only task) would settle ADR-004 and F-12 priorities.
3. **Strict engine validation intent.** `validate="strict"` appears in config types/validation but not wired. Decide: implement boot-time `Validate` RPC and fail boot, or drop the token from the schema. SPEC_V2 currently claims strict fatal-at-boot.
4. **Toolchain upgrade window.** Local toolchain is 1.24.4; upgrading to current Go (1.25+/1.26) unlocks stable `synctest` and maintenance, but requires validating all CGO real-backend builds (espeak, espeak-ng, rhvoice, piper, ALSA, JACK) and go-plugin compatibility. No code was changed or built in this review, so upgrade risk is unmeasured.
5. **Shutdown grace budget ownership.** Is 5 s per process intended as total or per phase? The comment says "each step gets its own bounded deadline" (`main.go:392-394`) but the code uses one shared `graceCtx`; product requirement for slow clients/engines determines ADR-011/F-11 changes.
6. **Plugin trust model.** Is the plugin directory owner-writable only, and is local-environment inheritance acceptable? This decides how far F-18 hardening (AutoMTLS, SecureConfig, env allowlist, file mode checks) should go.
7. **Post-quantum certificate auth.** Go 1.24 stdlib lacks ML-DSA certificates; check when upgrading Go whether x509 ML-DSA support or external certificate tooling is needed for the owner's mTLS endpoints.
8. **Measurement hardware for latency targets.** The CLAUDE.md targets (≤50 ms first chunk, ≤30 ms p99 synth-start) need a defined reference machine and audio configuration (ALSA direct vs JACK vs PipeWire) before they can become CI gates.

---

## 15. References and evidence index

Repo code (path:lines cited above; key anchors):

- `internal/dispatch/dispatch.go:76-116` Request/EventSink/Config; `:173-195` engine gates; `:335-391` Enqueue; `:466-504` Shutdown; `:546-622` engine gate.
- `internal/dispatch/triple.go:63-65` lanes; `:153-231` worker loop; `:394-560` processSegment; `:603-627` plugin Cancel; `:654-868` stream pump/watchdog/sink writes; `:876-896` openSink; `:924-1015` cancel helpers.
- `internal/dispatch/sink.go:40-43` concurrency claim; `:158-237` getOrOpen; `:255-325` runOpen/late opens; `:393-417` invalidate; `:439-460` closeAll.
- `internal/server/session.go:395-433` encoding/idle; `:502-566` writer; `:590-691` write channel/drops; `:768-789` cleanup; `:820-903` verb handling; `:985-988` KickSpawn; `:1152-1203` cmdSpeak; `:1464-1495` history/block; `:1693-1771` X verbs/capabilities; `:1976-2004` OnError.
- `internal/server/server.go:49-53` Version; `:251-288` Serve; `:354-396` spawnSession; `:404-450` Shutdown; `internal/server/listener.go:105-117` admit; `internal/server/enginedir.go` catalog indexes.
- `internal/plugin/config.go:92-118` client config; `internal/plugin/state.go` states; `internal/plugin/plugin.go:104,174-191,247-284,298-317,443-506,511-556,582-630` lifecycle/watchdog/crash/teardown; `internal/plugin/supervisor.go:91-147,169-205,232-280,289-314,375-403` boot/warmup/kick/wedge/ensure/shutdown; `internal/plugin/discovery.go:206-272`.
- `internal/config/load.go:54-257` load; `internal/config/validate.go:32-410`; `internal/config/types.go:167-170`; `internal/config/legacy.go`.
- `internal/transport/tls.go:66-121,220-240,303-328,433-503`; `internal/transport/tls_transport.go:14-28,166,248-266,383-416`; `internal/transport/policy.go`, `unix.go`, `tcp.go`.
- `internal/ssip/codes.go`, `parser.go`, `writer.go`, `framing.go:25-135,186-369,443-514`, `fuzz_framing_test.go`.
- `pkg/api/sink/sink.go:30-60`; `pkg/api/transport/transport.go:118-163`; `pkg/api/types/types.go`; `pkg/api/engine/v1/{engine.proto,version.go}`; `pkg/sdk/engine/{sdk.go,engine.go,adapt.go,chunker.go,cgo_executor.go}`.
- `plugins/output/alsa/{apisink.go,writer.go}`; `plugins/output/jack2/{apisink.go,writer.go}`; `plugins/output/null/null.go`; `cmd/voicego-engine-{espeak,espeak-ng,rhvoice,piper,stub}/engine.go`.
- `cmd/voicegod/main.go:59-60` flags; `:85-135` startup; `:210-273` error paths; `:299-336` pprof/wedge; `:392-426` shutdown; `:549-561` TLS version mapping; `:605-838` SIGUSR2 pprof; `cmd/voicegod/engineadapter.go`; `cmd/voicegod/integration_harness_4_12_test.go:153-215`; `cmd/voicegod/integration_multi_engine_stress_test.go:40-52`.
- `Makefile:48-78` build/test/race/vet/gate; `go.mod`: Go 1.24.0 toolchain 1.24.4, go-plugin v1.8.0, grpc v1.78.0, BurntSushi/toml v1.6.0, fsnotify v1.10.1, hclog v1.6.3, protobuf v1.36.10, sherpa-onnx-go-linux v1.13.2 indirect.

Docs and artifacts:

- `docs/SPEC_V2.md` (status and §1.3, §2.2, §2.3, §2.5, §3, §7.1, §7.5, §10); `docs/ARCHITECTURE_V2.md`; `docs/ROADMAP.md`; `docs/WIRE_DIVERGENCES.md`; `docs/CONFIG.md`; `docs/DEPLOYMENT.md`; `docs/ENGINE_CONTRACT.md`; `docs/IPC_PROTOCOL.md`; `docs/PLUGIN_SDK.md`; `docs/ENGINES.md`; `docs/LISTENING.md`; `docs/MIGRATION.md`; root `SPEC.md`, `SSIP_VERBS.md`, `TRANSPORTS.md`, `BINARY_SSIP.md`, `MTLS_SETUP.md`, `AUDIT.md`, `CHANGELOG.md`, `DESIGN_OBSERVABILITY.md`, `DESIGN_ENGINE_POOL.md`, `DESIGN_CATALOG_CONTRACT.md`, `DESIGN_PHASE1.md`, `DESIGN_PHASE2.md`, `ALSA_ARTIFACTS.md`, `ALSA_ECHO.md`, `JACK_RT_BUG.md`, `PHASE2_AUDIO_NOTES.md`, `README.md`.
- `configs/voicego.toml.example`; `contrib/systemd/voicegod.service` and `.hardened`; `examples/skeleton`, `examples/http_cloud`.

Upstream / dependency references:

- Go 1.24.4 toolchain source: `crypto/tls/common.go:765-780` (CurvePreferences default includes `X25519MLKEM768`), `crypto/tls/defaults.go:16-24` (`tlsmlkem` GODEBUG), `internal/godebugs/table.go:59` (`tlsmlkem`, Changed 24); no ML-DSA sources under `crypto/` in this toolchain.
- `hashicorp/go-plugin@v1.8.0`: `grpc_client.go:127-133` (`GRPCClient.Ping` uses `context.Background()`).
- Design intent and speech-dispatcher priority precedent are recorded in-repo: `internal/types/types.go:39-63` (cites speech-dispatcher `src/server/speaking.c` `resolve_priorities`), `docs/SPEC.md`/`SSIP_VERBS.md`/`docs/WIRE_DIVERGENCES.md`, and `docs/ENGINE_CONTRACT.md`.

---

*End of report.*
