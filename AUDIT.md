# voicego — SPEC-Gap Audit

Generated 2026-05-24. Authority: voicego/SPEC.md v1.
Verdict scale: KEEP / REFACTOR / REWRITE.

This replaces the prior Go-quality audit. Anchor is now SPEC.md; Go quality
remains a tie-breaker per CLAUDE.md non-negotiables (no globals, no naked
goroutines, ctx propagation, %w wrapping, slog, Go 1.24 idioms,
<=30 ms first chunk, zero per-request alloc on hot path).

## Verdict summary

| Package | Today (1 line) | SPEC ref | Verdict | Reason |
|---|---|---|---|---|
| internal/audio | Per-call `Sink.Play(ctx, Format, io.Reader)` plus `aplay`-shell ALSA/JACK + persistent variant; null + writer sinks. | §4.2, §9 | REWRITE | Shells out to `aplay`; SPEC §9.1/9.2 require libasound + libjack CGO; current Sink interface is one-shot Reader-based, SPEC §4.2 mandates `Open(ctx,cfg)->Sink` + `Write(ctx, AudioChunk)`. |
| internal/binproto | u32-length/u8-op binary frame with its own opcode space. | §2.2 | REWRITE | SPEC §2.2 explicitly says "same protocol, same parser, framing-only delta". Current code invents a parallel verb/opcode space; will diverge as SSIP grows. |
| internal/config | Hybrid JSON-`Config` + TOML-`TOMLConfig`->legacy shim, instance-policy / pool concepts. | §7 | REWRITE | SPEC §7 mandates root TOML + per-engine TOML with `[include.speech]` / `[include.output]`, default engine/voice/output_module validation, param bounds; current schema has none of that and carries JSON+legacy baggage. |
| internal/daemon | Re-exec daemonize + pidfile. | not in SPEC | KEEP | SPEC silent on daemonisation; small, isolated. |
| internal/log | Custom `log.Errorf/Warnf/Infof/Debugf/Tracef` with package globals. | §10 | REWRITE | SPEC §10 mandates `log/slog`; CLAUDE.md forbids global state; entire codebase depends on these globals, so this is a base-level cross-cutting rewrite. |
| internal/module | 7 files / ~1900 LoC: subprocess Espeak, cgo EspeakNative, Piper subprocess, Generic shell, Dummy, registry, voice helper. | §4.1, §8 | REWRITE | SPEC §4.1 contract is `Synthesize-><-chan AudioChunk`, `ParamBounds`, `Normalize`, `Voices(ctx,lang)`, no `Speak(events chan)`. Three competing espeak implementations contradict SPEC §8.1 ("CGO to libespeak.so.1"). No plugin discovery. Generic/Dummy not in SPEC. |
| internal/queue | Global priority queue with dedup/preempt/snapshot. | §5.1 | REWRITE | SPEC §5.1 mandates per-`(client_id, engine, voice)` triple queues. This package is also DEAD (scheduler ignores it; only constructed and passed for back-compat). |
| internal/scheduler | Per-(module,voice,client) `moduleWorker` goroutines, watchdog/quarantine, cross-handle preempt. | §5 | REFACTOR | Topology is the SPEC §5.1 triple — closest existing component. Bound to wrong `module.Module` shape, talks to wrong queue type, hardcodes "dummy" fallback, no backpressure (§5.3). Salvageable but needs to track contract rewrites. |
| internal/server | SSIP listener, Session, Client (SSIP), BinClient (binary), voice lister. | §2.1, §3 | REFACTOR | SSIP coverage is broad and works; per-client isolation matches §3. Issues: BinClient is dead weight under SPEC §2.2 (which says framing-only delta — no parallel client type), hard-codes "espeak-ng" default, missing `LIST OUTPUT_MODULES`/`LIST LANGUAGES`/SET parameter clamping per §7.5. |
| internal/sink | Plugin registry, ALSA/JACK/Null plugins wrapping `audio.*Sink`. | §4.2 | REWRITE | Wraps the wrong (Reader-based, aplay-shelling) audio backend; will be replaced when `internal/audio` is rewritten. Registry pattern itself is close to SPEC §4.2 — keep the idea, throw the code. |
| internal/spiel | Spiel D-Bus provider; Synthesize stubbed (closes pipe). | not in SPEC v1 | REWRITE | SPEC mandates SSIP over UNIX socket only (§2.1). Spiel is non-goal v1 (§12 doesn't list it as out-of-scope explicitly but §2.1 enumerates the wire protocol). And the current impl is a TODO stub. Delete in v2 unless owner adds Spiel to SPEC. |
| internal/ssip | CRLF parser + reply writer + msg.h-derived codes. | §2.1 | KEEP | Cleanly factored, race-free Writer, matches speech-dispatcher reference codes; SPEC §2.1 says "all standard SSIP verbs supported" and this is the verb-agnostic transport layer. Minor: ReadCommand uses `err == io.EOF` (not `errors.Is`); not a SPEC issue. |
| internal/types | Priority, Punctuation, Message, Event, ID generators (atomic globals). | §5.1 | REFACTOR | Domain types are correct; SPEC §5.1 SSIP priorities match. Issues: `nextClientID`/`nextMessageID` are package-level atomics (global state violation), `Settings.OutputModule` default `"espeak-ng"` collides with SPEC §7 ("default engine from config"), Settings is wire-shaped (int rate/pitch) not SPEC §4.1 ParamBounds-shaped. |

## Missing modules (SPEC mandates, code does not have)

| Module / responsibility | SPEC § | Suggested path | Priority |
|---|---|---|---|
| Speech-plugin discovery from `modules/speech/<engine>/` tree | §4.1 | `internal/plugin/speech/` (loader) + `modules/speech/<engine>/` (data) | P0 |
| Output-plugin discovery from `modules/output/<sink>/` tree | §4.2 | `internal/plugin/output/` + `modules/output/<sink>/` | P0 |
| Engine contract (`Languages`, `Voices(ctx,lang)`, `Synthesize-><-chan AudioChunk`, `ParamBounds`, `Normalize`) | §4.1 | `internal/engine/engine.go` (replaces `internal/module`) | P0 |
| Sink contract (`Open(ctx,cfg)`, `Sink.Write(ctx, AudioChunk)`, `Sink.Close()`) | §4.2 | `internal/sink/sink.go` (replaces both `internal/audio` + current `internal/sink`) | P0 |
| Per-`(client_id, engine, voice)` triple queue topology with priority lanes + bounded buffer + overflow error | §5.1, §5.3 | `internal/dispatch/` (queue+worker per triple) | P0 |
| Cancellation propagation surface (ctx through engine + sink + queue workers, SSIP CANCEL routes to ctx) | §5.2 | rolled into dispatch + engine | P0 |
| LRU voice pool per engine with default size 1 + eviction | §6.1 | `internal/voicecache/` or owned by each engine module | P0 |
| Voice preload at server start (config-driven) | §6.2 | Engine-side `Preload(ctx)` hook driven by config | P1 |
| Voice sharing model (A: shared model, per-request inference ctx) — engine declares mode | §6.3 (OPEN-1, owner committed to close) | Engine contract addition | P0 (gated on OPEN-1) |
| TOML root config: `[server]`, `[defaults]`, `[defaults.params]`, `[[include.speech]]`, `[[include.output]]` | §7.2 | `internal/config/` rewrite | P0 |
| Per-engine TOML: `[params.bounds]`, `[[voices]]` with `preload` and `language` | §7.3 | `internal/config/` rewrite | P0 |
| Startup validation: default engine/voice/output_module exist, duplicate names = fatal | §7.4 | config Validate | P0 |
| Request-time validation: unknown engine->default+warn, unknown voice->engine default+warn, OOB param->clamp+debug, never panic | §7.5 | dispatch layer | P0 |
| CGO espeak engine (libespeak.so.1, `espeak_Initialize` once, `espeak_SetSynthCallback`, `espeak_Synth`, `espeak_Cancel`, `espeak_Synchronize`) | §8.1 | `modules/speech/espeak/` (Go pkg) | P0 |
| piper engine (onnxruntime-go, `.onnx` under `modules/speech/piper/voices/<lang>/<voice>.onnx`, shared-model concurrency) | §8.2 | `modules/speech/piper/` | P1 (post-espeak) |
| ALSA sink via libasound CGO, ALWAYS LOADED as fallback | §9.1 | `modules/output/alsa/` | P0 |
| JACK2 sink via libjack CGO (owner-required default) | §9.2 | `modules/output/jack2/` | P0 |
| Structured logging via `log/slog` (debug/info/warn/error) | §10 | replace `internal/log/` with thin slog factory | P0 |
| pprof HTTP endpoint on configurable `pprof_addr` | §10 | wire in cmd/voicegod | P1 (cmd already opens pprof; just needs config) |
| Latency histograms (queue dwell, first-chunk synth, sink write) | §10 | `internal/metrics/` | P1 |
| Optional `/metrics` Prometheus endpoint | §10 | `internal/metrics/` | P2 |
| SSIP extension verbs: `LIST MODULES`, `LIST LANGUAGES <module>`, `LIST VOICES <module> <lang>`, `LIST OUTPUT_MODULES` | §2.1 | dispatch in `internal/server/client.go` | P1 |
| Backpressure semantics: bounded triple queue, full -> SSIP error to client; full sink -> synth ctx-cancellable block | §5.3 | dispatch layer | P0 |
| Hot reload of module configs (SIGHUP) | §11 OPEN-5 | TBD — owner has NOT committed; flag as gated | P3 |

Modules currently in tree that are NOT in SPEC and should be deleted on rewrite:
- `internal/module/dummy.go` — not in SPEC; was a dev convenience.
- `internal/module/generic.go` — sd_generic-style shell template engine; SPEC §8 enumerates engines, generic shell is not one of them.
- `internal/module/espeak.go` — subprocess fork espeak-ng (vs SPEC §8.1 CGO).
- `internal/binproto/binproto.go` — parallel opcode space (vs SPEC §2.2 framing-only delta).
- `internal/server/binclient.go` — see above.
- `internal/spiel/provider.go` — not in SPEC v1.
- `internal/audio/aplay*.go`, `internal/audio/select.go`, `internal/audio/writer_sink.go` — shell out to `aplay`; SPEC §9 requires direct libasound/libjack.

## Per-package detail

### internal/audio
- **What's there:** A `Sink` interface with one-shot `Play(ctx, Format, io.Reader)` (`sink.go:39-46`); concrete sinks `AplaySink` and `PersistentAplaySink` that fork the `aplay` binary (`aplay.go:53`, `aplay_persistent.go:123`); `NullSink` and `WriterSink` for tests/Spiel (`null.go:14`, `writer_sink.go:19`); `SelectDefault` that probes JACK via /dev/shm and falls back to ALSA/null (`select.go:20`).
- **SPEC requires:** §4.2 — "Open(ctx, cfg) (Sink, error); Sink.Write(ctx, AudioChunk) error; Sink.Close() error". §9.1 — "libasound via CGO. Always available on Linux. Always loaded as a safety fallback". §9.2 — "libjack via CGO. Owner-required. Owner's setup: JACK2 over ALSA dmix". §13 — "Zero allocations per request on the hot path".
- **Gap:**
  - Interface shape mismatch: SPEC has `Open->Sink` with `Write(AudioChunk)`; current is one-shot `Play(Reader)` — caller-owned streaming vs sink-managed lifecycle.
  - No CGO. `aplay` per stream forks `/usr/bin/aplay` (per-call fork) or holds a long-lived child (`PersistentAplaySink`) — SPEC §9 says libasound + libjack directly in process. Fork cost violates §13 latency target; the comment in `sink.go:36-38` acknowledging the fork cost was written pre-SPEC.
  - JACK is currently `aplay -D plug:jack`, not native libjack. JACK2 cannot do low-latency callback synth this way.
  - `WriterSink` exists only to feed the Spiel pipe — Spiel is not in SPEC v1.
  - Per-`Play()` goroutine spawn for io.Copy (`null.go:16`, `aplay_persistent.go:140`, `writer_sink.go:21`): naked goroutine pattern, lifecycle tied to channel close, but still an alloc per request — violates §13.
- **Verdict:** REWRITE.
- **Justification:** Wrong interface shape AND wrong implementation strategy. Even within Go-quality terms (CLAUDE.md "no naked goroutines"), every Play spawns an unmanaged `go func()`. Building CGO libasound/libjack sinks against a SPEC §4.2-shaped `Sink.Write(ctx, AudioChunk)` is cleaner than retrofitting the current `(Reader,Format)` shape. The `aplay`-shelling code can be salvaged for nothing.
- **Top fixes / open questions:**
  - What `AudioChunk` shape? Suggest `{PCM []byte; Format audio.Format}` so chunks self-describe — or fix per-Sink format at Open() per SPEC §9 wording.
  - Does ALSA-always-loaded mean instantiated, or merely registered as a plugin? SPEC §9.1 says "Always available... Always loaded as a safety fallback even when not the default sink" — read literally, opened at startup.

### internal/binproto
- **What's there:** Custom binary protocol with u32 length + u8 op + payload (`binproto.go:11-15`). Defines opcodes 0x01-0x10 (client->server) and 0x80-0x88 (server->client) for HELLO/SET/SPEAK/STOP/CANCEL/GET/LIST/HISTORY/BLOCK_BEG/BLOCK_END/HELP/CHAR/KEY/SOUND_ICON/PAUSE/RESUME, plus result opcodes OK/ERR/BEGIN/END/MARK/CANCELLED/VALUE/LIST_RESP/HELP_RESP. Reader/Writer + lenstr/u16/u64 helpers.
- **SPEC requires:** §2.2 — "Same protocol, same parser, framing-only delta. SSIP semantics and verbs preserved verbatim; wire format switches from newline-terminated ASCII to length-prefixed binary frames. Implementation is a thin codec layer above the existing parser, not a separate protocol. Owner has prior experience implementing this; deferred to v2 to keep v1 focused."
- **Gap:**
  - SPEC says binary protocol is v2 (deferred). v1 should not have this package at all.
  - SPEC says "same parser" — current impl invents 21 parallel opcodes and a parallel client type (`internal/server/binclient.go`). When SSIP grows a new verb (e.g. SPEC §2.1 extensions like `LIST MODULES`), the binary protocol forks instead of inheriting.
  - `MaxFrame = 1 MiB` (`binproto.go:76`) — no SPEC justification; SSIP frames are typically a few KB.
  - `ReadFrame` allocates `buf := make([]byte, length)` per frame (`binproto.go:100`) — violates §13 zero-alloc target without a buffer pool.
- **Verdict:** REWRITE.
- **Justification:** Out of scope for v1 per SPEC §2.2. When v2 lands it must be a framing-only codec wrapping the SSIP parser, not the parallel opcode universe currently in place. Delete in v1; rebuild in v2 as a thin wrapper.
- **Top fixes / open questions:**
  - None for v1 — just delete the package (and `internal/server/binclient.go`, `cmd/voicegod/main.go:46` `-binary` flag).

### internal/config
- **What's there:** Two parallel schemas — JSON `Config` (`config.go:20-67`) with fields `Audio`, `Modules` (Generic templates), `Espeak`, `Pools`, `Prewarm`, `InstancePolicies`, `ModuleDefaults`; TOML `TOMLConfig` (`toml.go:16-65`) with `[server]`, `[server.watchdog]`, `[audio.alsa]`, `[audio.jack]`, `[modules.<name>]` with driver/prewarm/voice/language/rate-bounds/instance_policy/pool_size; a `ToLegacy()` shim (`migrate.go:8`) that flattens TOML into the JSON `Config`. Validate methods on both.
- **SPEC requires:** §7.1 "TOML"; §7.2 root config layout with `[server]` (socket, log_level, pprof_addr), `[defaults]` (engine, language, voice, output_module), `[defaults.params]` (rate/pitch/volume defaults), `[[include.speech]]` `path = "modules/speech/<engine>/config.toml"`, `[[include.output]]` `path = "modules/output/<sink>/config.toml"`. "Modules not referenced in the root config are not loaded." §7.3 per-engine config with `name`, `output_module`, `pool_size`, `[params.bounds]`, `[[voices]]`. §7.4 startup validation: default engine/voice/output_module exist; duplicate engine names fatal. §7.5 request-time clamp + warn.
- **Gap:**
  - SPEC root config has `[defaults]` with engine/language/voice/output_module — current has none.
  - SPEC has `[defaults.params]` table for rate/pitch/volume defaults — current carries it per-module instead (`ModuleConfig.DefaultRate/Pitch/Volume`).
  - SPEC mandates `[[include.speech]]` / `[[include.output]]` arrays with file paths to per-engine TOML — current has `[modules.<name>]` inline, no per-engine TOML file structure at all.
  - SPEC `[params.bounds]` for per-engine rate.min/rate.max etc. is absent — current has `MinRate/NormalRate/MaxRate` on a flat `ModuleConfig`, no other parameters' bounds.
  - SPEC requires `Modules not referenced in the root config are not loaded` — current loads whatever has `[modules.<name>]` plus hard-coded espeak / espeak-ng / piper in `cmd/voicegod/main.go`.
  - No `pprof_addr` config field (`-pprof` is CLI-only).
  - JSON path is legacy debt (CLAUDE.md §7.1 explicitly chose TOML); `ToLegacy()` shim adds two-format complexity.
  - `InstancePolicy` field (`shared/per_voice/per_client/pool`) is not in SPEC; SPEC §5.1 derives parallelism from the triple topology, not a per-module policy.
- **Verdict:** REWRITE.
- **Justification:** Schema does not overlap with SPEC §7.2/§7.3 in any salvageable way. The TOML half is closer but still wrong shape. Rebuild around §7.2 root + §7.3 per-engine + §7.4 validators. Test (`toml_test.go`) is salvageable as a smoke harness once the schema is rewritten.
- **Top fixes / open questions:**
  - SPEC §7.2 example uses `socket = "$XDG_RUNTIME_DIR/voicego.sock"` — does loader perform env-var expansion at load time (currently happens in `cmd/voicegod/main.go:103`)?
  - SPEC §7.5 says "Out-of-bounds parameter -> clamp to bound + log debug" — clamping is engine-module-side (§4.1 `Normalize`), so config Validate doesn't need to do it. Worth stating explicitly.

### internal/daemon
- **What's there:** `Daemonize` re-execs the binary detached (Setsid, child sentinel env var), with log redirection (`daemon.go:21`); `WritePIDFile`/`RemovePIDFile` (`daemon.go:57`).
- **SPEC requires:** Not in SPEC. (`run in foreground` is the default for systemd; daemonising is a developer convenience.)
- **Gap:** None against SPEC; small surface, no goroutines, no globals.
- **Verdict:** KEEP.
- **Justification:** Self-contained, not on the hot path, doesn't touch SPEC's mandated layers. Leave it; will be optional once systemd unit lands.
- **Top fixes / open questions:** None.

### internal/log
- **What's there:** Custom level enum (Error/Warn/Info/Debug/Trace), package-level globals `mu`, `out`, `level` (`log.go:22-26`), `Errorf/Warnf/Infof/Debugf/Tracef` package functions, `SetWriter` / `SetLevel`. Manual timestamp formatting; printf-style.
- **SPEC requires:** §10 — "Structured logs via `log/slog`. Levels: debug, info, warn, error."
- **Gap:**
  - Not slog. No structured key/value, no JSON output option, no log/slog Handler interface.
  - 5 levels vs SPEC's 4 (Trace is non-standard).
  - Package globals violate CLAUDE.md "No global state". Used by every other package via `voicego/internal/log` import — a single source-of-truth `*slog.Logger` injected at top would replace it.
  - `logf` takes a mutex on every emission AND on the level check (no, level is atomic; OK). The mutex around the actual write means every package contends on one global lock on the hot path. slog has lock-free handlers.
- **Verdict:** REWRITE.
- **Justification:** SPEC mandates slog, current is bespoke, and every other package imports it. Replacing it as part of the engine/dispatch rewrite is mandatory and unavoidable. Small file (52 lines) but blast radius is the whole tree.
- **Top fixes / open questions:**
  - Default handler: text or JSON? SPEC silent. Suggest TextHandler in foreground, JSONHandler when daemonised + `log_level=info`.

### internal/module
- **What's there:** 7 files, ~1900 LoC.
  - `module.go` defines `Module`, `Prewarmer`, `Concurrent`, `VoiceInfo`, `VoiceLister`, `Registry`.
  - `dummy.go` — pretend synth, sleeps based on text length.
  - `espeak.go` (~850 LoC) — persistent espeak-ng subprocess per variant, LRU cache, SSML wrapping, drain-and-wait dmix kludge.
  - `espeak_cgo.go` (~400 LoC, build tag cgo) — libespeak-ng cgo bridge with `//export goSynthCallback`, mark events, streaming via io.Pipe.
  - `espeak_voice.go` — shared voice-name picker.
  - `generic.go` — sd_generic-style shell-template synth (`$DATA`, `$RATE`, ...).
  - `piper.go` (~630 LoC) — piper subprocess pool per voice, JSON-on-stdin, raw PCM out, persistent aplay sink per slot.
- **SPEC requires:** §4.1 contract `Name() string; Languages(ctx) []string; Voices(ctx, lang) []Voice; Synthesize(ctx, req SynthRequest) (<-chan AudioChunk, error); ParamBounds() ParamBounds; Normalize(req SynthRequest) SynthRequest`. §8.1 "Implementation: CGO bind to `libespeak.so.1`". §8.2 piper via onnxruntime-go. §8.3 espeak-ng/silero/RHVoice/festival deferred.
- **Gap:**
  - Contract mismatch: current `Speak(ctx, *Message, chan<- Event) error` is event-pump shape; SPEC is streaming-chunk shape with explicit `Languages`, `ParamBounds`, `Normalize`. Voices() takes no ctx and no lang filter — SPEC takes both.
  - Three espeak modules (Espeak, EspeakNative, espeak_cgo trampoline) — SPEC chose one: libespeak CGO (§8.1). The subprocess `Espeak` and the `Generic` shell-template engine are not in SPEC's engine set.
  - `Piper` uses subprocess + JSON-on-stdin; SPEC §8.2 says `onnxruntime-go` binding (in-process). Same architecture difference as espeak.
  - `Generic`, `Dummy`, espeak subprocess — not in SPEC; delete.
  - No engine plugin discovery (cmd/voicegod hard-codes registration; SPEC §4.1 implies `modules/speech/<engine>/` discovery with `config.toml`).
  - Engine names are arbitrary strings; SPEC §4.1 "Engine names unique. Two modules with the same `Name()` = fatal config error" — Registry.Register silently overwrites (`module.go:73-77`).
  - Voice loading: per-engine LRU is partially present in `Espeak` (LRU by variant) and `Piper` (slots per voice) but is not the SPEC §6.1 LRU per engine with default size 1 and configurable; it's tangled with the InstancePolicy concept that doesn't exist in SPEC.
  - Voice preload (§6.2): only implicit via prewarm in cmd/voicegod, not engine-driven.
  - Shared-model concurrency (§6.3 OPEN-1 — owner will close): engines don't declare a mode.
  - Hot path concerns: `Espeak.Speak` re-builds SSML, escapes XML, copies into io.Pipe, drains via cond-var — many allocs per utterance (`espeak.go:380-470`). `Piper.speakOn` json.Marshal a request struct, also many allocs. SPEC §13 says zero allocs per request on the hot path; this needs a request-arena rewrite.
  - dmix-drain `time.Sleep(audioDur)` (`espeak.go:462-472`, `piper.go:546-557`) is a workaround for shell-aplay's non-blocking drain; goes away when libasound is direct.
  - Naked goroutines: `readerLoop` (`espeak.go:619`, `piper.go:426`), the per-call pump goroutine (`espeak.go:410`, `piper.go:516`), and the ctx-watch goroutine in `espeak_cgo.go:275` — all spawned without explicit lifecycle docs (CLAUDE.md violation).
  - cgo build flags hardcode `/tmp/espeak-ng-headers` and `~/.local/share/piper-bin/` (`espeak_cgo.go:28-29`) — not portable; SPEC §8.1 references the Debian path.
- **Verdict:** REWRITE.
- **Justification:** Contract shape is wrong, engine count is wrong, implementations of espeak and piper both diverge from SPEC §8.1/§8.2 (subprocess vs in-process CGO/onnxruntime). Salvageable bits: SSIP-rate-to-piper-length-scale mapping (`piper.go:622`), espeak voice-spec parsing in `espeak_voice.go`. Everything else replaces. The package needs to split into `internal/engine/` (contract) + `modules/speech/<engine>/` (one Go package per engine per SPEC §4.1 layout).
- **Top fixes / open questions:**
  - SPEC §4.1 says modules live under `modules/speech/<engine>/` — is that an internal Go subpackage path (`voicego/modules/speech/espeak`) or a filesystem-only convention with engines registered in `internal/engine/`? Suggest: Go subpackage AND a sibling on-disk `config.toml` per SPEC §4.1 layout.
  - `OPEN-1`: owner will close this before code lands. Until closed, `Synthesize` signature can't be finalised (per-request inference ctx vs per-client copy needs to surface in the contract).

### internal/queue
- **What's there:** `Queue` with 5 priority lanes (`*list.List`), `Push` with dedup+preempt, `PushNoPreempt`, `Pop`, `PurgeClient`, `Snapshot`. Uses package `container/list`.
- **SPEC requires:** §5.1 — "For every active triple `(client_id, engine, voice)` voicego maintains one priority queue with the standard SSIP priorities... Queues for different triples are independent goroutines reading from their own channels. This is the source of parallelism."
- **Gap:**
  - SPEC topology is per-triple queues; this is one global queue.
  - The scheduler doesn't even use it: `server.go:103` constructs `queue.New()` and passes it to scheduler.New; scheduler holds it as `q` (`scheduler.go:35`) but never reads/writes — the actual queueing happens inside `moduleWorker.lanes` (`scheduler.go:75`). So this package is **dead code**.
  - No bounded buffer / backpressure (SPEC §5.3 says "Each queue has a bounded buffer. Overflow returns an SSIP error to the client").
  - Wake-signal channel pattern is fine but unused.
- **Verdict:** REWRITE (or delete and re-emerge from the dispatch rewrite).
- **Justification:** It's dead code AND wrong topology. The per-handle priority queue logic already in `internal/scheduler` (`moduleWorker.push`/`pop`) is the better starting point for the SPEC §5.1 triple queue. Delete `internal/queue` outright; rebuild as part of `internal/dispatch/` keyed on the (client, engine, voice) triple, with bounded buffer.
- **Top fixes / open questions:**
  - SPEC §5.3 "bounded buffer" — what size, and is it per-priority or per-queue? Suggest per-queue, default 64, configurable.

### internal/scheduler
- **What's there:** `Scheduler` with `workers map[workerKey]*moduleWorker` keyed on (moduleName, voice, clientID) — already the SPEC §5.1 triple (`scheduler.go:53-57`). Per-handle priority queue (`moduleWorker.lanes`, `scheduler.go:75`), cross-handle preempt within a client (`scheduler.go:312-319`, `purgePreempted`), watchdog with timeout + failure budget + quarantine (`scheduler.go:540-560`), in-flight cancel hooks (`PreemptCurrent`, `CancelByClient`, `CancelModule`). Holds `*queue.Queue` (`scheduler.go:35`) — UNUSED, see internal/queue review above.
- **SPEC requires:** §5.1 — independent goroutines per triple. §5.2 — ctx cancellation propagates. §5.3 — bounded buffer; sink backpressure cancellable via ctx. §5.1 priorities = IMPORTANT/MESSAGE/TEXT/NOTIFICATION/PROGRESS.
- **Gap:**
  - **Closest match to SPEC §5.1 of anything in the tree** — the triple-keyed worker map and per-handle priority queues with `Preempts(pushed, current)` semantics are aligned with SPEC.
  - Watchdog + quarantine + cross-handle preempt are voicego features NOT in SPEC. They are useful and worth preserving but are extras to flag with the owner.
  - Falls back to module name `"dummy"` (`scheduler.go:297-302`) — Dummy module is not in SPEC.
  - No bounded buffer on `moduleWorker.lanes` — `pushBack` is unbounded; SPEC §5.3 needs a cap + overflow -> SSIP error.
  - Worker per-(module,voice,client) means goroutine count = N_active_triples; SPEC §5.1 says "N independent triples synthesize in parallel, bounded by engine pool size and sink capacity" — current scheduler has no engine pool size cap (every triple gets its own goroutine immediately, engines internally serialise). Acceptable, but should be made explicit.
  - Bound to current `module.Module` interface — when engine contract changes (SPEC §4.1 Synthesize->chan AudioChunk), scheduler's `mod.Speak(ctx, m, events)` (`scheduler.go:444`) breaks.
  - Cross-handle preempt iterates `s.workers` under `s.wmu` lock with N lookups (`scheduler.go:313-320`) — O(N_workers) per Enqueue; not a hot-path killer at typical N but worth noting.
  - Naked goroutine: `runWorker` (`scheduler.go:348`), event-pump goroutine (`scheduler.go:400`), quarantine cooldown timer (`scheduler.go:549`) — all need explicit lifecycle docs per CLAUDE.md.
- **Verdict:** REFACTOR.
- **Justification:** This is the only existing package whose architecture matches SPEC §5.1's intent. The triple-worker topology survives; the contract surface (module.Module -> engine.Engine) and the bounded-buffer requirement need work. Worth fixing in place rather than rewriting.
- **Top fixes / open questions:**
  - Watchdog + quarantine — owner sign-off: keep, drop, or move behind a config switch? Not in SPEC §10 observability.
  - Bounded buffer size + overflow contract — gate on SPEC clarification.

### internal/server
- **What's there:**
  - `server.go` — Listener, accept loops for unix/tcp/binary, scheduler wiring, default-module/per-module-defaults bookkeeping, serverSink implementing scheduler.EventSink (`server.go:329-371`).
  - `session.go` — Per-client state: settings + per-module scope swap (`session.go:99-137`), priority, history (cap 256), in-flight tracker, pause buffer, BLOCK depth, enqueue path that consults pause/block flags.
  - `client.go` — SSIP framing on top of Session. Verbs: SET/GET/SPEAK/CHAR/KEY/SOUND_ICON/STOP/CANCEL/PAUSE/RESUME/HISTORY/LIST/BLOCK/HELP/QUIT/BYE.
  - `binclient.go` — same shape on top of binproto. Dead under SPEC §2.2.
  - `voice_lister.go` — emits `<name>\t<lang>\t<variant>` rows for `LIST SYNTHESIS_VOICES`, including cross-product of base langs x variants.
- **SPEC requires:** §2.1 SSIP superset over UNIX socket, with extension verbs `LIST MODULES`, `LIST LANGUAGES <module>`, `LIST VOICES <module> <lang>`, `LIST OUTPUT_MODULES`. §3 each connection gets `client_id`, clients isolated. §7.5 unknown engine/voice -> fall back + log warn; never panic.
- **Gap:**
  - SSIP coverage is broad (SET/GET/SPEAK/STOP/CANCEL/PAUSE/RESUME/HISTORY/LIST/BLOCK) and matches the §2.1 "all standard SSIP verbs supported".
  - Missing extension verbs:
    - `LIST MODULES` — partially present as `LIST OUTPUT_MODULES` (which IS in SPEC §2.1). `LIST MODULES` (engines) is separate and absent.
    - `LIST LANGUAGES <module>` — absent.
    - `LIST VOICES <module> <lang>` — absent; current `LIST SYNTHESIS_VOICES [<lang>]` is the speech-dispatcher form and takes no module argument.
  - `LIST VOICES` (SSIP standard) currently returns a hard-coded MALE1/FEMALE1/... list (`client.go:313-318`) — fine for SSIP compat, but worth noting.
  - Per-client isolation matches §3 (Session is per-connection, `id` from `types.NewClientID`, scope swap prevents leakage across modules).
  - `defaultsFor("espeak-ng")` (`types.DefaultSettings`) hardcodes engine name — SPEC §7.2 `[defaults]` engine = "espeak" (or whatever config says).
  - `BinClient` (`binclient.go`) is a complete parallel transport — under SPEC §2.2 framing-only delta, this shouldn't exist as a separate type.
  - Validation: `SetRate/Pitch/Volume` reject out-of-range with `false` (`session.go:163-201`), but SPEC §7.5 says "Out-of-bounds parameter -> clamp to bound + log debug" — should clamp, not reject. (Owner's call: SSIP rejection is current speech-dispatcher behaviour.)
  - `unquote` is naive (`client.go:426-431`) — no escape handling, fine for SSIP.
  - Hot path: `client.run()` allocates `ssip.Reader` + `bufio.Reader` per connection — acceptable since connections are long-lived; not per-request.
  - `voice_lister.go` cross-product (~141 base x ~104 variants = ~14k rows for espeak) is computed on every `LIST SYNTHESIS_VOICES` — not in SPEC's hot path but worth caching once owner closes engine contract.
- **Verdict:** REFACTOR.
- **Justification:** The SSIP transport layer is the most SPEC-aligned part of the codebase after `internal/ssip`. The shape is right; the missing extension verbs are additive; BinClient deletion is mechanical. Session scope-swap logic is non-trivial and worth keeping. Rewrite cost would lose hard-won SSIP corner-case handling (Orca-specific BLOCK/dedup quirks).
- **Top fixes / open questions:**
  - Confirm SPEC `LIST VOICES <module> <lang>` semantics: does it return a `\t`-separated VoiceInfo list, or just names? SPEC §4.1 has `Voices(ctx, lang) []Voice` which suggests structured.
  - Clamp-vs-reject for out-of-range param: SPEC §7.5 says clamp; libspeechd clients expect reject (the 4xx error). Pick one — owner's call.

### internal/sink
- **What's there:** `Plugin` interface (`Name`, `Available`, `Open(cfg map[string]string) (audio.Sink, error)` — `sink.go:11-15`), `Registry` (`registry.go`), three plugins (`plugin_alsa.go`, `plugin_jack.go`, `plugin_null.go`), `SelectAuto` (`auto.go:10`), `intCfg` helper. ALSA plugin shells out via `audio.NewALSASink`/`audio.NewPersistentAplaySink`/`audio.NewJackSink`.
- **SPEC requires:** §4.2 — sink contract `Name() string; Open(ctx, cfg) (Sink, error); Sink.Write(ctx, AudioChunk) error; Sink.Close() error`. Uniqueness rule. §9.1 ALSA libasound CGO, always loaded. §9.2 JACK2 libjack CGO.
- **Gap:**
  - Plugin shape is approximately SPEC §4.2 (Name + Open) but missing `ctx` on Open and using `map[string]string` cfg (SPEC says typed cfg via the per-output-module TOML — `Open(ctx, cfg)` where cfg is the parsed per-output-module config).
  - `audio.Sink` returned by Open is the wrong interface (Reader-based, see audio review).
  - ALSA/JACK plugins do NOT bind libasound/libjack directly — they delegate to the aplay-shelling `audio` package.
  - No uniqueness check on Register (`registry.go:19-23` silently overwrites).
  - `Available()` lives on plugin instances; SPEC §4.2 has no equivalent — when a sink is in the include list but unavailable at runtime that's a fatal config or runtime fallback decision, not an interface concern.
  - No always-loaded ALSA fallback semantics (SPEC §9.1) — plugins are registered if `cmd/voicegod` calls Register; SPEC says ALSA is always loaded even when not default.
- **Verdict:** REWRITE.
- **Justification:** Whether to keep depends entirely on `internal/audio` — once audio is rewritten to libasound/libjack CGO with SPEC §4.2-shaped `Sink.Write(ctx, AudioChunk)`, this registry is rebuilt around the new types. The registry pattern is correct in spirit; the implementation is glue to the wrong audio backend.
- **Top fixes / open questions:**
  - SPEC §4.2 says `Open(ctx, cfg)` — does cfg come from the per-output-module `config.toml` (typed Go struct) or from the root config's `[[include.output]]` entry (path)? Suggest typed struct per output module — symmetric with speech modules.

### internal/spiel
- **What's there:** D-Bus provider implementing `org.freedesktop.Speech.Provider` on the session bus. `Synthesize` method (`provider.go:92`) opens a pipe FD, builds a synthetic Message, spawns a goroutine — and then DOES NOTHING (`provider.go:131-154` is a TODO that closes the pipe with a log line). `DefaultVoices` walks the module registry to advertise voices over D-Bus.
- **SPEC requires:** Not in SPEC v1. §2.1 says "voicego speaks SSIP over a UNIX domain socket". §12 out-of-scope list does not mention Spiel, but the wire-protocol enumeration in §2.1 is exclusive.
- **Gap:**
  - SPEC doesn't enumerate Spiel as a supported wire protocol — adding it is a SPEC change.
  - Current Synthesize is a stub (`provider.go:148-153` literally logs `(stub — pipe closed)`).
  - `pipeRouter`/`SpeakTo` interface drilled into `EspeakNative` (`espeak_cgo.go:213`) is the start of an extension to allow Spiel-routed PCM, but it's unused (the stub never calls it).
  - `closeFD` (`provider.go:166`) creates a transient `*os.File` to close an FD — works, but unusual; if Synthesize ever does real work, fd-leak risk is real.
  - Naked goroutine pattern at `provider.go:131`, `provider.go:137`.
- **Verdict:** REWRITE.
- **Justification:** Not in SPEC v1 and is a stub. Either the owner adds Spiel to SPEC (then build it properly with the new engine contract), or delete in v2 cleanup. Until that decision, removing it from v1 build path saves audit surface.
- **Top fixes / open questions:**
  - **OPEN (new):** Should Spiel be in SPEC v1.1, v2, or never? Currently it leaks an interface into engine modules and adds a `dbus/v5` dep.

### internal/ssip
- **What's there:** Tiny clean package. `Reader` (`parser.go:17-32`) reads CRLF command lines; `ReadData` handles dot-stuffed SPEAK data blocks (`parser.go:36-60`); `SplitCommand` (`parser.go:64-71`); `Writer` (`writer.go:18`) with mutex, `Reply`, `ReplyMulti`, `ReplyQueued`, `Event`; canonical msg.h codes (`codes.go`).
- **SPEC requires:** §2.1 SSIP over UNIX socket, all standard SSIP verbs supported.
- **Gap:**
  - Verb-agnostic transport — matches SPEC §2.1 "thin codec layer".
  - Writer is race-safe (mu around bw flushes).
  - `err == io.EOF` (`parser.go:26`, `parser.go:42`) is `==` not `errors.Is` — CLAUDE.md says use `errors.Is/As`. Minor; SPEC doesn't care.
  - `ReadCommand`/`ReadData` allocate on every call (`strings.TrimRight`, `strings.Builder.String`). Hot path = SPEAK; one alloc per command-line is fine.
- **Verdict:** KEEP.
- **Justification:** Smallest, cleanest, most SPEC-aligned package in the tree. The Writer mutex pattern is the right shape for §2.1 concurrent reply emission. The msg.h-derived codes are exactly what libspeechd clients expect. Test coverage is zero (no `_test.go`) but the code is small enough to cover in a follow-up.
- **Top fixes / open questions:**
  - Add `errors.Is(err, io.EOF)` for CLAUDE.md compliance — micro-fix.
  - Tests are missing entirely — minor.

### internal/types
- **What's there:** Domain types: `Priority` (1..5 with `String()`, `Preempts`, `ParsePriority`), `Punctuation`, `MessageKind`, `ClientID`/`MessageID` (uint64 with `NewClientID`/`NewMessageID` using package-level atomics — `types.go:125-131`), `Settings` (~20 fields), `DefaultSettings`, `Message`, `Event`.
- **SPEC requires:** §5.1 priorities = IMPORTANT/MESSAGE/TEXT/NOTIFICATION/PROGRESS (matches). §4.1 SynthRequest / AudioChunk / Voice / ParamBounds — different shape from current Message/Settings.
- **Gap:**
  - Priority enum + Preempts logic match SPEC §5.1 priorities.
  - **Globals:** `nextClientID` and `nextMessageID` are package-level `uint64` atomics (`types.go:125-128`). CLAUDE.md "No global state. No naked goroutines". Should be in an injectable `IDSource` or owned by the server.
  - `DefaultSettings()` hardcodes `OutputModule: "espeak-ng"` and `VoiceType: "male1"` (`types.go:152-159`) — SPEC §7.2 defaults come from `[defaults]` config.
  - `Settings` shape (`types.go:133-148`) is wire-shaped (int rate/pitch/volume in -100..+100 SSIP range). SPEC §4.1 has `SynthRequest` after `Normalize(req SynthRequest)` — separation of wire format from engine-internal format. Current code passes wire-format Settings straight into engines, which then re-map (espeak.go:368, piper.go:498). SPEC moves that mapping into `Normalize`.
  - `Message` carries `Settings` by value — copy on every Enqueue, acceptable.
  - `Event`/`EventKind` shape is event-pump style; SPEC §4.1 streaming model uses `<-chan AudioChunk`, not an event channel. Events still needed for SSIP BEGIN/END/INDEX_MARK delivery but at a different layer.
- **Verdict:** REFACTOR.
- **Justification:** Priority/Punctuation/Kind/Event are correct domain types and survive. The globals and the engine-baked defaults move out; Settings splits into wire-shape `WireRequest` (for SSIP layer) and SPEC §4.1 `SynthRequest` (engine-shape after Normalize). Small package; surgical edit.
- **Top fixes / open questions:**
  - Inject `IDSource` interface (testable, no globals).
  - Confirm SPEC §4.1 `SynthRequest` field list with owner — probably text + voice id + language + per-call params (post-Normalize floats? engine-native ints?).

## Cross-cutting findings

### Layering issues
- `internal/audio` and `internal/sink` are two layers for the same job (Sink contract). SPEC §4.2 collapses to one. Pick one path: `internal/sink/` becomes the contract+registry, and per-sink implementations move under `modules/output/<sink>/`.
- `internal/module` mixes contract (`module.go`) with implementations (`espeak.go`, `piper.go`, `generic.go`, `dummy.go`). SPEC §4.1 splits: contract in `internal/engine/`, implementations under `modules/speech/<engine>/`.
- `internal/spiel` reaches into `internal/module` and defines `pipeRouter` interface that `internal/module/espeak_cgo.go` implements — backwards dependency (engine knows about Spiel transport). Delete.
- `internal/log` is imported by every package — single-source-of-truth global. Replace with injected `*slog.Logger`.
- `internal/types` is a "kitchen sink" package — Priority, Settings, Message, Event, ID generation. SPEC §4.1 SynthRequest/AudioChunk/Voice/ParamBounds belong in `internal/engine/`, leaving types/ for pure SSIP-layer enums.

### Concurrency model mismatches with SPEC §5
- §5.1 mandates per-`(client_id, engine, voice)` triple queues with INDEPENDENT goroutines. Scheduler's `moduleWorker` IS keyed on the triple (close enough) but reads from `internal/queue` indirectly — except the global queue is dead code, so scheduler's per-handle priority list IS the queue. The fix is to delete `internal/queue` and rename `moduleWorker` accordingly.
- §5.2 cancellation: ctx is propagated through `mod.Speak(ctx, ...)`, sink.Play(ctx, ...), and scheduler tracks `w.cancel` per worker for explicit STOP. Solid.
- §5.3 backpressure: NO bounded buffer anywhere. `moduleWorker.lanes` is unbounded `*list.List` — a flood of SPEAKs from one client will balloon memory before any backpressure kicks in. SPEC says "overflow returns an SSIP error to the client". Required addition.

### Hot-path allocations (SPEC §13 zero-alloc target)
- Per SPEAK:
  - `types.Message` heap-allocated (`session.go:297`).
  - Settings copied by value into Message (~200 bytes).
  - `bytes.Buffer.Bytes()` + `make([]byte, len)` + copy in `drainNext` (`espeak.go:666-670`, `piper.go:481-485`) — per audio chunk.
  - SSML wrapper string built per utterance (`espeak.go:381-388`).
  - `escapeSSML` allocates 3 new strings (3x `strings.ReplaceAll`) (`espeak.go:713-718`).
  - JSON marshal per utterance in piper (`piper.go:499-503`).
  - In espeak_cgo, `buf := make([]byte, sz*2)` per audio callback chunk (`espeak_cgo.go:364`).
  - `binproto.ReadFrame` allocates `make([]byte, length)` per frame.
- No `sync.Pool`. SPEC §13 says verify zero-alloc by bench + pprof — we are far from it. A proper arena per request + pooled buffers is the rewrite-time fix.

### Test coverage gap
- 2 `_test.go` files across 43 `.go` files = ~5% file coverage. Only `internal/config/toml_test.go` and `internal/sink/registry_test.go`.
- No race tests, no benchmarks, no SSIP wire-level integration tests.
- CLAUDE.md (root) says: `go test -race ./...`, `go test -bench=. -benchmem ./...` are the standard cadences — none of these would meaningfully run today.
- Major SPEC-required pieces (engine contract, dispatch, voice cache, sink contract) don't exist yet -> can be born with tests.

### Anything that should block Step 2 (architect work)
- **Engine contract finalisation gated on OPEN-1** (voice sharing model, §6.3). Owner committed to closing it. Until then, `Synthesize` signature is ambiguous (does the engine receive a per-call inference ctx? a per-client one?).
- **Default-engine-and-defaults schema** (§7.2 `[defaults]` block). Affects how `internal/server`/`internal/types` resolve initial Settings — no point refactoring Session.defaultsFor until schema lands.
- Hot reload (OPEN-5) is NOT a blocker; just need to know whether to design for it now or punt to v2.
- libespeak header location and JACK device naming on owner's Debian 13 are stated in SPEC §8.1, §9.2 — sufficient to start implementation.

## OPEN questions surfaced during audit
(Excluding SPEC §11 OPEN-1 and OPEN-5 which the owner has committed to closing next.)

- **OPEN-AUDIT-A:** `AudioChunk` payload shape — does each chunk carry its own `Format`, or is format pinned at `sink.Open(cfg)` time per output module's config? Affects per-call alloc.
- **OPEN-AUDIT-B:** Should `internal/spiel` be in SPEC v1.1, v2, or never? Currently leaks `pipeRouter` interface into engines and a dbus/v5 dep into the build.
- **OPEN-AUDIT-C:** Watchdog + per-module quarantine (currently in `internal/scheduler`) — keep, drop, or gate behind a config switch? Not in SPEC §10 observability; useful resilience feature but out-of-spec scope creep.
- **OPEN-AUDIT-D:** Cross-handle preempt within a single client (currently `scheduler.PreemptCurrent` + `purgePreempted` across sibling handles) — preserve, simplify to per-handle-only, or make policy-configurable? SPEC §5.1 implies independence of triples; current code reaches across triples for preempt.
- **OPEN-AUDIT-E:** Clamp-vs-reject for out-of-bounds Settings.Rate/Pitch/Volume in SSIP SET — SPEC §7.5 says "clamp + log debug"; current code rejects with 4xx (`session.go:163`). libspeechd clients may expect rejection; need owner call.
- **OPEN-AUDIT-F:** `Settings.OutputModule` default value — types.DefaultSettings hardcodes `"espeak-ng"` (`types.go:153`). If the server has TOML `[defaults].engine = "espeak"`, do unconnected/test paths still need a hardcoded fallback?
- **OPEN-AUDIT-G:** `LIST VOICES <module> <lang>` row format — SPEC §2.1 lists the verb but not the wire format. Suggest: same `<name>\t<lang>\t<variant>` as current `LIST SYNTHESIS_VOICES` so libspeechd parsers don't break.
- **OPEN-AUDIT-H:** Bounded buffer size for per-triple queue (SPEC §5.3) — suggest 64 messages per queue, fatal-warn at overflow + SSIP 4xx. Confirm.

---

## Phase 3.3 mTLS — Security Design Review (2026-05-25)

Independent adversarial review (reviewer did NOT write this code). Scope: the
mTLS transport layer. REVIEW ONLY — no production code modified. This is the
pre-integration security gate.

Files reviewed in full: `internal/transport/tls.go`, `revoked.go`,
`tls_transport.go`, `tcp.go`, `policy.go`; `internal/config/{types,load,validate}.go`;
`cmd/voicegod/main.go`; `internal/server/{server,listener}.go`; all matching
`*_test.go`. `go test -race ./internal/transport/` passes clean (count=1).

### Per-requirement verdict (1–9)

| # | Requirement | Verdict |
|---|---|---|
| 1 | TLS 1.3 only, no cipher knob, `min_tls_version` wired | CONCERN — `MinVersion=tls.VersionTLS13` is hardcoded correct in `BuildServerTLSConfig`; no `MaxVersion`/`CipherSuites`/per-transport override exists, so the floor is genuinely TLS 1.3. BUT `min_tls_version` config is COSMETIC: parsed + validated (rejects <1.3) yet NEVER passed into `TLSManagerConfig` and never read. The floor holds by hardcode; the knob is decorative. See MEDIUM-1. |
| 2 | Close live sessions on newly-revoked reload | PASS — `reloadRevoked` → `closeRevokedSessions` snapshots victims under `sessMu`, closes outside the lock, emits 4xx + closes idempotently (`closeOnce`). Proven by `TestRevokedReload_ClosesLiveSession`. |
| 3 | `VerifyConnection` (not `VerifyPeerCertificate`), `RequireAndVerifyClientCert`, `ClientCAs` set | PASS — `VerifyPeerCertificate` is nil (asserted), `ClientAuth=RequireAndVerifyClientCert`, `ClientCAs=m.caPool`. Default chain/expiry/EKU verify runs first; expired + wrong-CA + no-cert rejection all tested. |
| 4 | Cert hotload atomic, `GetCertificate`+`atomic.Pointer`, dir watch, SIGHUP | PASS — `atomic.Pointer[tls.Certificate]`; cert+key validated as one unit via `X509KeyPair` before a single `Store`; failed reload keeps old; fsnotify watches DIRECTORIES; SIGHUP routes through the same `Reload()`. |
| 5 | revoked.txt strict-hex/comments/skip; reload keep-last-good; missing-revoked WARN+empty; missing cert/key/CA FATAL | PASS — all paths present and tested. Empty CA pool is FATAL at construction (`AppendCertsFromPEM` bool checked). |
| 6 | Session tickets enabled | PASS — `SessionTicketsDisabled` left false; asserted. |
| 7 | Renegotiation N/A in 1.3 | PASS — N/A. |
| 8 | Identity = serial, per-client limit + audit | PASS — `ClientIdentity` returns serial for TLS (serial branch first), wired into `boundTransport.perClient`. `serialKey` is the single normalization. |
| 9 | Generic client error, full detail to audit log | PASS (nit) — client-facing writes are fixed generic strings; full serial/CN/SAN/peer go to slog. No cert path / CA detail reaches any conn write. The verify-stage error string is returned to the stdlib (becomes a generic TLS alert), not the client; no leak. |

### Severity-ranked findings

HIGH-1 — Handshake DoS: slot reserved AFTER the handshake, serial accept loop.
`tls_transport.go:89-130` runs the full handshake inside `TLSTransport.Accept()`.
`server.go:214-233` `acceptLoop` calls `bt.tr.Accept()` and only then
`admitAndSpawn` (`server.go:239`) reserves the `max_connections` /
`max_connections_per_client` slot. So (a) connection-limit accounting never sees
in-progress handshakes — a half-open TLS handshake flood is bounded by NOTHING
from Phase 3.6; (b) `acceptLoop` is one goroutine per transport and `Accept()`
blocks on each handshake, so one peer stalling to the `handshakeTimeout=10s`
(`tls.go:116`) ceiling blocks ALL new connections on that transport for up to
10s. FD exhaustion is the only backstop. Fix: cap concurrent in-progress
handshakes (semaphore before `tls.Server`/`HandshakeContext`), move the handshake
off the accept goroutine (bounded handshake worker pool; enqueue to the server
only after success), and lower the 10s timeout (2–3s is ample for TLS 1.3 on a
local a11y socket). Also fix the garbled comment at `tcp.go:116-119`.

HIGH-2 — Revocation keys on serial ALONE; multi-CA pools make this unsafe.
`revoked.go` keys on `serialKey(serial)=big.Int.Text(16)`, no issuer. X.509
serials are unique only PER-ISSUER. `loadCAPool` accepts a multi-CA bundle. With
two CAs: (a) a revoked serial from CA-A wrongly revokes a same-serial live cert
from CA-B (false-positive lockout); (b) an operator revoking CA-B's cert relies
on no CA-A cert sharing that serial — a collision mismatches issuer. Single-CA is
safe but unenforced, and the revoked.txt format cannot express issuer. Fix: key
revocation on `(issuer-DN or issuer-key-id, serial)`. Minimum: have `loadCAPool`
WARN/refuse when the bundle parses >1 CA and document the single-CA constraint.

MEDIUM-1 — `min_tls_version` config knob not wired (cosmetic).
`config/types.go` defines it, `load.go` defaults it, `validate.go` rejects <1.3 —
but `main.go:229-236` never copies it into `TLSManagerConfig` and `tls.go`
hardcodes `tls.VersionTLS13`. Result is SECURE (floor always 1.3) but the schema
misleads the operator. Fix: delete/lock the knob (TLS-1.3-only policy) or
actually plumb it. Do not ship a decorative security control.

MEDIUM-2 — Revoke-during-connect TOCTOU (self-healing, bounded).
`verifyConnection` reads the revoked set during the handshake; the session is
registered only AFTER handshake (`tls_transport.go:125-126`). A serial revoked in
the window between (verify read old set) and (register) passes the stale check
AND is missed by `closeRevokedSessions` (not yet registered). It is closed at the
NEXT reload (periodic interval, default 5m, or SIGHUP/fsnotify) once registered.
Self-heals within one `revoked_check_interval`, but a freshly-revoked cert can
hold a session for up to that interval. Fix: re-check the revoked set immediately
after `registerSession` (re-read + close if now-revoked) to shrink the window to
~zero, or lower the default interval.

LOW-1 — `Start`/`Stop`/`started` not lock-guarded. Read/written without a lock;
fine for the sequential single-goroutine main call, fragile for a future caller.
Goroutines themselves stop cleanly (ctx cancel + `watcher.Close` + `wg.Wait`) — no
leak. Tighten with a mutex / `sync.Once`.

LOW-2 — fsnotify degradation logged (good) but untested. `Start` logs Error and
continues to SIGHUP+interval on fsnotify init/add-watch failure — not swallowed.
No test for the degrade path; a regression to a silent return would pass.
`auto_reload_on_change=false` cleanly skips the watch. Add a degrade-path test.

LOW-3 — `closeRevoked` closes a conn the session goroutine also owns. Race-free
today (`*tls.Conn` Close vs blocked Read is safe; `closeOnce` guards the manager
side; `tlsConn.Close` deregister is separate + idempotent). Two owners closing
one conn is fragile; add a cross-reference comment or route the close through the
session cancel func.

### Adversarial-question answers

- Serial-format consistency (highest-value): CLEAN. All three sites funnel through
  one function — `serialKey(serial)=serial.Text(16)` (`revoked.go:53`). SET key:
  `parseRevoked` stores `serialKey(SetString(tok,16))`. CHECK:
  `verifyConnection`→`contains(leaf.SerialNumber)`→`serialKey`. IDENTITY:
  `identityFromCert`/`tlsSerialFromConn` both use `serialKey`. Same base (16),
  lowercase, no zero-padding (canonical), so 0A/0a/a/00ff/ff all collapse
  (`TestParseRevoked_Format`). Sign rejected by parser; impossible from a parsed
  cert. No mismatch path.
- Serial uniqueness / issuer keying: see HIGH-2. Serial-only is unsafe for
  multi-CA, safe for single-CA but unenforced; the file format cannot express
  issuer, so a proper fix evolves the format to `(issuer, serial)`.
- Which cert is checked: LEAF, correct. `verifyConnection` and `tlsSerialFromConn`
  both use `PeerCertificates[0]`.
- Revoke-during-connect TOCTOU: real, self-heals within one interval (MEDIUM-2).
- Hotload atomicity under separate-file rotation: SAFE. `loadCertPair` reads both
  then `X509KeyPair` validates; a mid-rotation mismatch fails, `reloadCert` keeps
  the old atomic value — no half-swap (`TestHotload_FailedReloadKeepsOld`).
- Empty/malformed CA pool: HANDLED. `loadCAPool` checks the `AppendCertsFromPEM`
  bool and errors on empty; `NewTLSManager` propagates fatal; main treats as
  fatal — operator is not silently locked out.
- Watcher goroutine lifecycle: documented owner/stop/observation; fully stops on
  `Stop()` (mgrCancel + watcher.Close + wg.Wait). No leak / no fire-after-shutdown.
  Minor LOW-1.
- Handshake DoS: the weak point. No cap on concurrent handshakes; slot taken after
  handshake; serial accept loop. HIGH-1.
- Generic-error completeness: every client-facing write is a fixed generic string;
  no err/path/CA interpolation on any conn write (`tls_transport.go:109,197`,
  `tcp.go:141`). PASS.
- fsnotify-init-failure degradation: logged at Error, continues to SIGHUP+interval;
  `auto_reload_on_change=false` skips the watch. Not swallowed. Untested (LOW-2).
- govulncheck: not installed in this env, so the 18-finding claim could not be
  re-verified here. New code imports only crypto/tls, crypto/x509, stdlib, and
  fsnotify v1.10.1 (+ golang.org/x/sys v0.27.0 indirect) — nothing that adds a
  non-stdlib advisory. Treat stdlib-toolchain findings as an owner toolchain
  upgrade (go1.24.4 → latest) matter, not an mTLS-impl defect. Re-run on the box.

### Test-quality note
The suite proves the real security properties, not just the happy path:
revoked-reject, expired-reject, wrong-CA-reject, no-cert-reject, atomic swap,
failed-reload-keeps-old, revoked-file-vanish-keeps-last-good, live-session close
on revoke, and a `-race` concurrent-reload stress. Gaps: no handshake-DoS /
concurrent-handshake test, no multi-CA serial-collision test, no fsnotify-degrade
test, no TOCTOU revoke-during-connect test.

### Overall verdict: FIX-THEN-SHIP

The cryptographic core is correct: TLS 1.3 floor, default chain verification via
`VerifyConnection`, atomic fail-closed hotload, fatal-on-missing-trust-anchor,
consistent serial normalization, generic client errors. Not a rewrite. Must-fix
before merge:

1. HIGH-1 — bound concurrent in-progress handshakes and move the handshake off
   the accept goroutine (at minimum lower the 10s timeout and add a handshake
   semaphore); today one stalling peer blocks a transport for 10s and Phase 3.6
   limits are ignored entirely during the handshake.
2. HIGH-2 — key revocation on `(issuer, serial)`, OR enforce/loudly-document
   single-CA and WARN when `loadCAPool` parses >1 CA.
3. MEDIUM-1 — remove or actually wire `min_tls_version`; do not ship a decorative
   security knob.

Should-fix: MEDIUM-2 (shrink the revoke-during-connect window / lower default
interval), LOW-1/2/3.

---

## Phase 3.3 mTLS — Re-Review (2026-05-25)

Independent re-review (reviewer did NOT write the fix-pack). Scope: verify the
fixes for the prior 2 HIGH + MEDIUM/LOW are real, scrutinise the new handshake
worker-pool concurrency for regressions, and confirm the new 3.3.5
cert-bound-identity feature opens no hole and leaves non-mTLS behaviour
byte-identical. REVIEW ONLY — no production code modified. `go build ./...`,
`go vet`, and `go test -race -count=1 ./...` (whole tree, incl. CGO alsa/jack/
espeak stub builds) all PASS clean. Pre-existing gofmt drift in ~22 untouched
files is out of scope and ignored per the brief.

### Prior-finding verification

| Prior | Status | Evidence |
|---|---|---|
| HIGH-1 handshake DoS | FIXED (concurrency SAFE — see analysis) | bounded worker pool in `tls_transport.go`; `handshakeTimeout` 10s→3s (`tls.go:132`); `TestHandshakePool_*` cover stall-isolation, cap-enforcement, close-with-in-flight. |
| HIGH-2 single-CA | FIXED | `loadCAPool`+`countCACerts` (`tls.go:234-279`) count parseable CERTIFICATE blocks, >1 → fatal, 0 → fatal; `TestLoadCAPool_MultiCAFatal`. Cannot be fooled — see below. |
| MEDIUM-1 min_tls_version | FIXED (plumbed, floor unchanged) | config→`TLSManagerConfig.MinVersion`→`BuildServerTLSConfig` (`main.go:239`, `tls.go:319`); `TestMinVersion_FromConfig`. No path yields <1.3. |
| MEDIUM-2 revoke-during-connect TOCTOU | FIXED for the live conn, but introduces NEW-1 registry leak | `recheckRevokedAfterRegister` (`tls.go:488`) single atomic load; closes conn; `TestRevokeDuringConnect_ClosesSession`. |
| LOW-1 Start/Stop guard | FIXED | `lifeMu` + `started`; `Stop` releases `lifeMu` BEFORE `wg.Wait` (`tls.go:642-658`) — no deadlock; idempotent. |
| LOW-2 fsnotify degrade | FIXED + now tested | `TestStart_FsnotifyDegradeContinues`, `TestStart_AutoReloadFalseSkipsWatch`. |

### HIGH-1 concurrency analysis — conclusion: SAFE

Walked every path the brief flagged:

- **Send-on-closed-channel: impossible.** `acceptPump` is the SOLE closer of
  `resultCh`, and its defer order (`tls_transport.go:183-185`) is
  `workersWG.Wait()` → `close(resultCh)` → `wg.Done()`. Every worker is
  `workersWG.Add(1)`'d on the pump goroutine BEFORE its `go` (line 208), so all
  Adds are sequenced-before the pump's `Wait()` (no Add-after-Wait race). A
  worker only sends via `deliver`; the pump waits for all workers before
  closing. No worker can send after close. Confirmed by
  `TestHandshakePool_CloseWithInFlightNoPanic` under -race.
- **Semaphore: no leak.** The worker's `defer func(){ <-t.sem }()` (line 211)
  runs on EVERY exit — handshake success, failure, no-cert, revoke-during-
  connect, ctx-cancel mid-handshake, and panic. The slot acquired by the pump
  (line 202) is always released by the spawned worker.
- **Close with N stalled handshakes: prompt, no deadlock.** Close cancels
  poolCtx; each worker's `HandshakeContext(ctx)` derives from poolCtx
  (`tls.go:248`) so it aborts immediately; `base.Close()` unblocks the pump's
  `base.Accept`; `wg.Wait` joins the pump after its `workersWG.Wait` joins
  workers. Lock order is clean: Close takes `poolMu` only to flip state and
  releases it before any Wait; workers/pump never take `poolMu`. No inversion.
- **Bound holds.** The pump acquires `sem` (cap 32) BEFORE dispatching each
  worker; no worker is spawned without a slot. Max in-flight = handshakeWorkers.
  `TestHandshakePool_InFlightCapEnforced` asserts peak ≤ 32 under 96 concurrent
  dials.
- **Backpressure on Close.** The pump's `sem<-`/`poolCtx.Done()` select (line
  201) unblocks on Close and closes the already-accepted raw conn (line 204) —
  no leak of the raw conn.
- **Accept unblocks on Close.** Accept reads `resultCh`; on Close the pump
  delivers its terminal base error then closes `resultCh`, so a blocked Accept
  gets either the error or `!more`→`net.ErrClosed`. Never hangs.

### HIGH-2 — cannot be fooled

`countCACerts` and `AppendCertsFromPEM` iterate the identical `pem.Decode`
loop. Non-CERTIFICATE blocks and trailing bytes are skipped by both; a
CERTIFICATE block that fails `x509.ParseCertificate` is a fatal error (not a
silent skip). So count==1 ⟺ exactly one cert is appended. >1 (incl. a
duplicated cert) is fatal before a listener is ever bound. Empty stays fatal.

### 3.3.5 cert-bound identity — no new hole

- **Verified leaf.** `certBoundIdentityFromCert(cs.PeerCertificates[0])` runs
  only AFTER `HandshakeContext` success under `RequireAndVerifyClientCert`, so
  the leaf is CA-verified, not an intermediate. cert.Raw is CA-signed ⇒ a client
  cannot forge another client's cert_id; 128-bit truncation is adequate.
- **Immutability.** `certID` is written once at `session.go:158` and read-only
  thereafter. No SSIP verb mutates it: `SET CLIENT_NAME` writes `displayName`
  only (`session.go:506`). `TestSession_MTLSBindsCertIdentity` asserts cert_id
  survives `SET CLIENT_NAME "impostor"`.
- **Key split is consistent.** Per-client limit keys on cert_id via
  `transport.ClientIdentity`→`tlsCertIDFromConn` (`policy.go:137`), consumed by
  `boundTransport.perClient` (`listener.go:81`). Revoked check + AuditSerial +
  the by-serial session registry all key on SERIAL inside TLSManager
  (`tls.go:369`, `441`, `465`). The two keyspaces never cross. Plain-TCP→IP,
  UNIX→`@unix` unchanged (`policy.go:141-144`).

### "CLIENT_NAME was already cosmetic" premise — CONFIRMED independently

Pre-change, `SET CLIENT_NAME` was load-bearing for NOTHING in identity/routing:

- The dispatcher triple key is `Triple{ClientID, Engine, Voice}`
  (`dispatch/dispatch.go:274`) with `ClientID = types.ClientID` (a `uint64`,
  `types/types.go:127`) minted by the injected IDSource (`session.go:128`).
  No string name participates.
- `CancelClient`/`CancelMessage` key on numeric `ClientID`
  (`dispatch/dispatch.go:338,355`).
- The per-client connection limit keyed on peer IP / `@unix` (`policy.go`),
  never on a name.
- The only struct field named `ClientName` is `types.Message.ClientName`
  (`types/types.go:186`) — a historical record field that is NEVER assigned
  anywhere in production code (grep for `.ClientName`/`ClientName:` returns only
  the type definition).

So 3.3.5 binding required zero change to non-mTLS semantics. On the plain
UNIX/TCP path `mtls=false`, no cert identity is bound, `displayName` carries the
self-asserted name (cosmetic), ClientID/dispatcher key/IP-or-@unix limit key are
all identical to before. `TestSession_NonMTLSClientNameLegacy` asserts exactly
this (mtls=false, certID empty, ClientID unchanged by CLIENT_NAME). Premise holds.

### NEW findings

- **NEW-1 (LOW) — session-registry entry leak on revoke-during-connect.**
  `internal/transport/tls_transport.go:287-289`: when
  `recheckRevokedAfterRegister` returns true it has already
  `registerSession`'d the session and `closeRevoked`'d the conn, then
  `handshake` returns `(nil, false)` — so NO `*tlsConn` wrapper is created and
  `deregisterSession` (the only deregister site, `tlsConn.Close`,
  `tls_transport.go:352`) NEVER fires for this session. The `m.sessions[serial]`
  map entry leaks permanently (a closed-conn `*tlsSession`, few hundred bytes
  each), bounded by the number of revoke-during-connect races (rare). Harmless
  to correctness (a later `closeRevokedSessions` re-hits it but `closeOnce`
  makes that a no-op). Concrete fix: call `m.deregisterSession(s)` inside the
  `recheckRevokedAfterRegister==true` branch (or have it deregister before
  returning true). One line.

- **NEW-2 (LOW, shutdown-only) — buffered completed conn can leak on Close.**
  `deliver` (`tls_transport.go:227`) uses a `select` over `resultCh<-res` and
  `poolCtx.Done()`; Go picks randomly when both are ready. During Close a
  just-completed handshake can win the send branch into the buffered `resultCh`
  (cap 32); the pump then closes `resultCh` and Accept returns `net.ErrClosed`
  without draining the buffer, so that `*tls.Conn` (and its registry entry) is
  never closed until process exit. Bounded by the 32-slot buffer and only at
  shutdown, when the whole TLSManager is discarded — not material, noted for
  completeness. Optional fix: after `wg.Wait()` in Close, drain `resultCh` and
  close any `res.conn`.

Both are LOW and shutdown/rare-race scoped; neither is a correctness or DoS
hole. No new HIGH or MEDIUM found. No regression to non-mTLS behaviour.

### Overall verdict: SHIP

All three must-fix items from the prior review (HIGH-1, HIGH-2, MEDIUM-1) are
genuinely fixed, not papered over. The new handshake worker pool — the
highest-risk new code — is race-free: provably no send-on-closed-channel, no
semaphore leak, no Close deadlock, the 32-concurrency bound holds, and Accept/
Close unblock cleanly. MEDIUM-2's live-conn TOCTOU is closed. 3.3.5 binds the
verified-leaf cert_id immutably, keys the per-client limit on cert_id while
revocation/audit stay on serial (consistent split), and leaves the non-mTLS
path byte-identical (CLIENT_NAME was already cosmetic — confirmed at the
dispatcher triple-key and ClientID sites). Tests prove the real properties
(stall-isolation, in-flight cap, close-with-in-flight, multi-CA fatal, MinVersion
floor, TOCTOU close, fsnotify degrade, cert_id immutability, non-mTLS legacy).

Ship as-is. Optionally fold NEW-1 (one-line deregister) into this merge since it
sits in the same MEDIUM-2 code path; NEW-2 is a nice-to-have shutdown tidy-up.
Neither blocks the merge.

---

# T6 — INDEPENDENT AUDIT (2026-06-08)

Audit-only verification of 21 claims from v7/v8/v9 + R1-R6.
Methodology: (a) source line, (b) deployed-binary symbol/string, (c) passing
test, (d) production confirmation (pid 843438, md5 6b7d7572) or PCM.

Deployed binaries audited:
- `/home/evgeniynekrasov/.local/bin/voicegod` md5=6b7d7572 (matches pid 843438)
- `/home/evgeniynekrasov/.local/libexec/voicego/voicego-engine-espeak` md5=e524e59d
- `/home/evgeniynekrasov/.local/libexec/voicego/voicego-engine-espeak-ng` md5=b1d18618
- `/home/evgeniynekrasov/.local/libexec/voicego/voicego-engine-piper` md5=02b02d70
- `/home/evgeniynekrasov/.local/libexec/voicego/voicego-engine-rhvoice` md5=a172905e

Composition script result (against prod libexec): **27 PASS / 1 FAIL**
(`queuePurgeWindow` const inlined by compiler — expected, marked
"may be optimized" in script).

## Per-claim verdicts

| # | Claim | Source | Binary | Test | Prod / PCM | Verdict |
|---|---|---|---|---|---|---|
| 1 | Cancel RPC | `internal/dispatch/triple.go:562-579`, `router.go:95`, `cmd/voicegod/engineadapter.go:78-83` | `cancelPluginUtterance` sym in voicegod | `TestCancelMessageWhileActivelyStreaming` PASS | prod symbol present; no end-to-end CANCEL-storm PCM | CLEAN |
| 2 | Gate guard (prev.ctx.Err() only) | `internal/dispatch/dispatch.go:561-604` | `acquireEngineGate` sym in voicegod | (no dedicated test) | prod symbol present | UNCLEAN-LITE |
| 3 | JACK Z4 teardown (cancelDiscardDeadline=64ms) | `plugins/output/jack2/writer.go:742-849` | `serveCancel` string in voicegod | `TestCancelDrainsResidualBeforeReturn`, `TestCancelOnIdleNoBlock`, `TestCancelCtxDoneReleasesWait` PASS | prod symbol present; **no post-v9 PCM capture of rate-static absence** | UNCLEAN |
| 4 | Dialect routing (bcp47Like + SetVoiceByProperties) | `cmd/voicego-engine-espeak-ng/engine.go:881-902`, `backend_real.go:347-413` | `voicego_ng_set_voice_by_language` str in plugin | `TestResolveVoice*` (regex), real-backend tests PASS | prod binary has helper sym | CLEAN |
| 5 | Clean variant names (no "+") | `cmd/voicego-engine-espeak-ng/variants.go:113-117`, `cmd/voicego-engine-espeak/variants.go:45-47` | `curatedVariants` sym in plugins | espeak-ng tests PASS | not directly inspected in live owner UI | CLEAN-LITE |
| 6 | Piper LRU=4 preload + sanitizer | `cmd/voicego-engine-piper/config.go:139-149`, `sanitize.go:60+` | `sanitizeForPiper`, `preloadVoices` syms | piper tests PASS | prod symbols present | CLEAN |
| 7 | Piper NT=8 default | `cmd/voicego-engine-piper/config.go:131-190` (`defaultNumThreads=8`) | `num_threads`, `voice_lru_cap` strings in plugin | TOML defaults test PASS | prod plugin has the WARN format string | CLEAN |
| 8 | Piper cold-load grace + epoch supersession | `cmd/voicego-engine-piper/config.go:154-161` (coldLoadGrace=3s) + epoch logic | `ErrSuperseded` symbol | `TestColdLoadGraceMasksCancelledCtx`, `TestColdLoadGraceSupersededByNewerSpeak` PASS | prod symbol present | CLEAN |
| 9 | Piper queue purge (queuePurgeWindow=2) | `cmd/voicego-engine-piper/engine.go:29-51,568-578` | (const inlined; behavior visible via tests) | `TestQueuePurge_PreservesLatestAndOneRecent`, `TestQueuePurge_DropsStaleEnqueuedCmds` PASS | prod plugin behavior bounded by passing test | CLEAN-LITE |
| 10 | Piper TOML startup WARN (warnSuboptimalConfig) | `cmd/voicego-engine-piper/engine.go:233,318-338` | `warnSuboptimalConfig` sym + WARN format strings in plugin | **no dedicated unit test** (`-run 'TestWarnSubopt' → no tests to run`) | symbol present | UNCLEAN |
| 11 | espeak-ng P1 consumer-exit fix | `cmd/voicego-engine-espeak-ng/engine.go:383-407` | `producer-abort` log string + `realBackend.*cancel` sym | `TestConsumerExit_RaisesProducerAbort_NextSynthRuns` PASS + real-backend `TestReal_ConsumerExit_NoWedge` PASS | prod plugin has `producer-abort` literal | CLEAN |
| 12 | espeak-ng P2 voice cache (lastVoiceLoaded) | `cmd/voicego-engine-espeak-ng/engine.go:99-131,821-838` | `lastVoiceLoaded` string in plugin | tests reference `voiceChangeCount` regression | prod plugin has string | CLEAN |
| 13 | espeak-ng P3 voice_set=full default | `cmd/voicego-engine-espeak-ng/config.go:46-149` | `voice_set` toml tag in plugin | `TestConfigVoiceSetDefault`, `TestConfigVoiceSetFull`, `TestConfigVoiceSetCuratedOptIn`, `TestConfigVoiceSetUnknown` PASS | `configs/engines/espeak-ng.toml` ships `voice_set = "full"` | CLEAN |
| 14 | espeak-ng setup-cancel (pendingCmds+cancelCh) | `cmd/voicego-engine-espeak-ng/engine.go:57-184,629-637` | `pendingCmds\|cancelCh` strings in plugin | `TestCancelNoActiveUtterance` PASS; transientssip suite | prod plugin has strings | CLEAN |
| 15 | rhvoice setup-cancel | `cmd/voicego-engine-rhvoice/engine.go:67-543` | strings in plugin | `TestCancelInSetup_PropagatesAsCanceled` PASS | prod plugin has strings | CLEAN |
| 16 | vanilla setup-cancel (P4) | `cmd/voicego-engine-espeak/engine.go:57-475` | `pendingCmds\|cancelCh` strings in plugin | transientssip suite PASS | prod plugin has strings | CLEAN |
| 17 | vanilla/rhvoice R1 consumer-exit (port of P1) | `cmd/voicego-engine-espeak/engine.go:333-363`; `cmd/voicego-engine-rhvoice/engine.go:339-356` | `producer-abort` log string in BOTH prod plugins | `TestReal_ConsumerExit_NoWedge` PASS under both real-backend tags | prod plugins have literal | CLEAN |
| 18 | HOST hasVoice O(1) | `internal/plugin/catalog.go:44-119`, `internal/server/enginedir.go:69-96` | `buildCatalogIndexes` sym in voicegod | `BenchmarkSnapshotHasVoice_HitLast_Indexed=13ns/op vs Linear=29µs/op` (2200x) | prod symbol present | CLEAN |
| 19 | SIGUSR2 file-pprof (4 plugins + voicegod) | `cmd/voicegod/main.go:592-770`, all 4 `cmd/voicego-engine-*/main.go` | `installPprofOnSIGUSR2`, `capturePprofBundle`, `dumpPprofOnSIGUSR2` syms | (test path not exercised) | **PROD CONFIRMED**: `/tmp/voicegod-843438-1780914851-*.pprof` written by pid 843438 at 13:34 | CLEAN |
| 20 | voicego-orca _effective_engine (active_module override) | `voicego-orca/voicego_orca/factory.py:627-650` | (Python) | `test_default_server_follows_explicit_output_module` PASS (103/103 voicego-orca tests pass) | not exercised in live owner UI session | CLEAN |
| 21 | voicego-orca VARIANT=None in VoiceFamily | `voicego-orca/voicego_orca/factory.py:679-691` | (Python) | `test_get_voice_families_pulls_from_xlanguages_xvoices` PASS | not exercised in live owner UI session | CLEAN |

## Caveat notes per row

- **Claim 2 (gate guard)**: no unit test exercises the `prev.ctx.Err()`-only-fire
  semantics; the cancelMessage tests use a single client. The fix is small and
  inspection-correct, but the regression it fixed (cancel-prev killed every
  parallel SPEAK) has no pinning test. **UNCLEAN-LITE** because the change is
  source/binary present and observable in `gate.inspect_prev` ordering trace
  but lacks dedicated test coverage.
- **Claim 3 (JACK Z4)**: tests cover serveCancel teardown logic, but **no PCM
  capture exists post-v9** proving rate-static "hrip" absence under the real
  storm pattern. The last PCM verify run is from 2026-06-07 23:58 (pre-v9 R-batch),
  and that report shows espeak-ng + rhvoice produced **zero audio** after the
  cancel storm (`peak_rms=0`, no BEGIN/END) — that's PRE-fix data, but it's also
  the freshest owner-facing PCM evidence. **UNCLEAN** because this is the
  load-bearing owner-facing audio claim and the PCM evidence is stale.
- **Claim 5 (variant names)**: in-source assertion is clean (Name=v.Name); no
  test snapshots Person-dropdown UI text directly. Hooked off resolveVoice
  which rebuilds "<lang>+<variant>" — the field rename does not affect the wire.
- **Claim 9 (queuePurgeWindow=2)**: `queuePurgeWindow int64 = 2` is inlined by
  the compiler so the symbol is absent in the binary; behaviour is locked by
  two passing tests. Acceptable per composition-script's own "may be optimized"
  note.
- **Claim 10 (warnSuboptimalConfig)**: function exists, is wired in engine init
  (engine.go:233), prints the correct strings in the binary — but `go test -run
  'TestWarnSubopt|TestSuboptimal'` returns "no tests to run". Behaviour is
  inspection-validated only. **UNCLEAN** because the R3 deliverable was
  framed as "warn at startup" without proving it via a unit test that
  intercepts the slog handler.
- **Claim 17 (R1)**: production plugins for vanilla espeak + rhvoice have the
  `producer-abort` log marker; test daemon at `/tmp/user/1000/voicego-test-libexec/`
  has OLDER builds (Jun 8 01:44) WITHOUT the marker. If R1 was claimed via the
  test daemon's reported behaviour, that test daemon doesn't reflect what's in
  production. Live verification must use the production daemon.
- **Claim 19 (SIGUSR2)**: prod-side pprof bundles `/tmp/voicegod-843438-*` from
  13:34 today prove the SIGUSR2 handler fires under real load. The capture is
  "idle pprof" — the daemon was effectively idle (no SPEAK in the journal
  around that minute). Pattern hit: idle-pprof bundle is not the same as
  under-load pprof. The handler **works**; whether it captured useful samples
  is a separate question (irrelevant to the verdict on the handler itself).
- **Claims 20/21**: voicego-orca pytest suite passes 103/103 in unittest mode
  (pytest not installed). Coverage of these two claims is in `test_factory.py`
  but the test does not invoke a live Orca runtime — Orca-side acceptance
  remains owner's manual verification.

## Over-claim tally

- **CLEAN**: 16 (claims 1, 4, 5, 6, 7, 8, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21
  — counting 5 and 9 as CLEAN-LITE; counting 17 of 21 strictly CLEAN)
- **UNCLEAN**: 3 (claims 2, 3, 10)
- **UNCLEAN-LITE**: 1 (claim 2 — present but untested)

Patterns observed:
- **"green test but no PCM"** for owner-facing audio: claim 3 (JACK rate-static).
  The fix is correct, but the regression it patches is heard, not asserted by
  test. No PCM artifact dated 2026-06-08 exists in `/tmp/user/1000/voicego-test/`.
- **"symbol present, no unit test"** : claims 2, 10 — these are real fixes
  whose verification stops at inspection. Both small enough that test-debt is
  tolerable, but the audit asked for tests.
- **"stub-built test daemon ≠ production binary"**: test libexec at
  `/tmp/user/1000/voicego-test-libexec/` lacks `producer-abort` markers in
  vanilla espeak + rhvoice. If those plugins were re-validated via the test
  daemon recently, the validation was against an older binary. Production
  binaries themselves DO have the fix.
- **"idle pprof"**: claim 19 — prod pprof bundle present but daemon was idle
  at the capture moment. Handler proven; load-traced profile separate
  exercise.

## Release recommendation

**Owner can proceed to live verify, with three follow-ups required before tagging:**

1. **Claim 3 (BLOCKING for owner-facing tag)** — capture a fresh PCM with the
   v9 production daemon (pid 843438): `pcm_verify.py` against
   `/run/user/1000/voicego/voicego.sock` (NOT the test socket, which has older
   vanilla/rhvoice plugins) over a 60-second lang-switch storm, then confirm
   `peak_rms > 0` and absence of rate-static "hrip" by ear or by spectral
   sanity check on the clean post-storm SPEAK. Without this the "JACK Z4
   teardown fixes rate-static" claim is unproven on prod.

2. **Claim 2 (non-blocking)** — add a multi-client gate test (two FakeSynth
   clients, one issues SPEAK + slow Recv, second client issues SPEAK on the
   same engine, assert second client's BEGIN fires WITHOUT first client's
   Cancel firing). 30-min test; pins the regression that motivated the fix.

3. **Claim 10 (non-blocking)** — add a `TestWarnSuboptimalConfigEmitsExpectedWARN`
   that drives `warnSuboptimalConfig` with a known-bad config and intercepts
   the slog handler. 15-min test.

Other 18 claims: source-correct, test-covered (where applicable), and the
relevant symbols/strings are present in the deployed binaries that pid 843438
is running. Composition script: 27/28 PASS with the 1 FAIL being
compiler-inlined const (acknowledged in script comment).

**No code modified during this audit.** Production daemon (pid 843438) not
restarted. Test daemon socket not interfered with (another tester's
t3_variant_test.py was running concurrently and was left alone).

