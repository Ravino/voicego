# voicego — Changelog

## Unreleased — latency gates, prewarm and performance gates

- **Startup sink prewarm (`[server]`).** Presence-aware `sink_prewarm`
  (default `true`; explicit `false` restores lazy open) and
  `sink_prewarm_rate_hz` (default `22050`; `0` selects the default; explicit
  values must be in `8000..192000`) open the `[defaults].output_module` sink
  asynchronously at startup as mono S16LE, taking the cold device open off the
  first SPEAK path. Prewarm runs in one rootCtx-owned, panic-recovered
  goroutine before `Serve`; readiness and `Serve` never wait for it, and a
  SPEAK arriving mid-prewarm shares the single in-flight `Open`. It is skipped
  (one INFO log) when the plugin does not report `SupportsStreamConfigurable()`,
  when the default engine's cached handshake catalog is unknown
  (lazy/excluded engine) or advertises non-mono-S16LE (`default_format =
  f32le`), and an unused prewarmed handle whose channel count/encoding cannot
  serve the first SPEAK is discarded and reopened lazily at the chunk format.
  A prewarm-only open failure logs WARN, counts `sink_open`,
  `sink_opens_fail_total` and `voicegod_sink_prewarm_total{result="fail"}`,
  and does not arm the lazy-open backoff; a prewarm-only timeout consumes the
  late-open cap like a lazy timeout. Shutdown/cancellation-aborted prewarms
  are not counted as failures. Automatic re-prewarm after device loss is
  deferred.
- **Split latency clocks and audio-health telemetry.** New histograms
  `voicegod_request_synth_start_seconds` (enqueue → first non-empty engine
  PCM), `voicegod_request_synth_rpc_seconds` (`Synthesize` call → first PCM),
  `voicegod_sink_open_seconds` (per `Open` attempt, including prewarm, failure
  and timeout) and `voicegod_request_sink_handoff_seconds` (first PCM → first
  successful sink write), alongside clarified `first_chunk` (enqueue → first
  successful non-empty write; production `701 BEGIN` still fires earlier on
  first PCM) and `total`. Each per-request clock is recorded at most once
  across segmented requests; no `first_chunk`/`sink_handoff` sample on write
  failure or cancel before write. Shared histogram buckets change from
  1 ms–30 s to 100 µs–30 s (adding 100/250/500 µs, 30 ms and 1.5 s): every
  histogram's Prometheus `le` series is relabeled, so dashboards and queries
  must be updated. Periodic snapshots and Prometheus also expose
  `<prefix>_ms_{sum,overflow}` per histogram and counters
  `sink_prewarm_ok_total`, `sink_prewarm_fail_total` and
  `sink_underruns_total`. New optional additive `sink.Diagnostics`
  (`Underruns() uint64`) interface in `pkg/api/sink`, implemented by ALSA
  (write-path `-EPIPE` only; `-ESTRPIPE` and drain-tail EPIPE excluded) and
  JACK (periodic plus final-drain RT underruns); the output arbiter samples
  deltas on a 1 s tick, on release and once after handle `Close` (capturing
  Close-time final drains), resetting the baseline on each new handle.
- **64 KiB session reader with fragmented long lines.** Each session's eager
  `bufio.Reader` is now capped at `min(max_frame_size, 64 KiB)` instead of the
  full `max_frame_size` (1 MiB default), shrinking idle-session memory. The
  text reader (`ssip.NewReaderLimited`) accumulates `bufio.ErrBufferFull`
  fragments for command lines and SPEAK data lines up to `max_frame_size`
  (ceiling 16 MiB), returning `ErrLineTooLong` and closing the connection over
  the cap. Legacy `NewReader` behavior and the binary framed reader are
  unchanged.
- **Benchmark, E2E latency and RSS gates.** `make bench` now runs serialized,
  timed `bench-micro` (stub micro suites, `-count=5`) and `bench-e2e`
  (first-chunk/synth/mTLS benchmarks, `-count=3`) into a unique timestamped
  `build/bench/runs/<UTC ts>/` with a `CONDITIONS.txt` (host, governor, load,
  memory, toolchain, commands). `make bench-gate` and
  `make bench-compare` run `scripts/bench_gate.sh` (absolute ns/op ceilings,
  >10% regression limit, hard `allocs/op` freeze, optional benchstat p<0.05,
  median fallback); `make bench-baseline` promotes a run only explicitly and
  refuses to overwrite. Provisional raw baseline stored under
  `docs/reports/bench-baselines/2026-12-19/` (`micro.txt`, `e2e.txt`,
  `CONDITIONS.md`, `NOTES.md`, preserved pre-fix run).
  `BenchmarkJackWriteToRingbuffer` no longer hangs: pinned stub drainer, 8 MiB
  ring reset per `b.Loop()` iteration, pools warmed (0 allocs/op, ~1.5 µs/op
  in the baseline). `cmd/voicegod/perf_gate_test.go` adds the E2E
  first-sink-write p99 gate (`TestPerf_E2EFirstSinkWriteP99`: 300 samples,
  ≤5 ms p99 non-race / ≤15 ms race host gate, hard ≤30/≤50 ms budgets, cold
  ≤30 ms, optional stored-baseline guard) and the slow-open stop-point proof.
  New `scripts/measure_idle_rss.sh` (isolated test daemon only, not in
  `make gate`) checks idle ≤30 MB, 100 idle connections ≤45 MB and
  ≤128 KiB/session slope; `scripts/bench_conditions.sh`, `scripts/bench_gate.sh`
  and `scripts/README.md` document the harness.

## Unreleased — observability metrics

- **Process-local metrics registry and periodic snapshots.** New
  dependency-free `internal/metrics` package with atomic counters, gauges and
  fixed-bucket latency histograms. `[server].metrics_interval` (default
  `"60s"`, `"0s"` disables) logs one structured INFO `msg="metrics snapshot"`
  line per interval and a final snapshot during shutdown. Snapshot lines cover
  sessions, accepted requests by verb (SPEAK/CHAR/KEY/SOUND_ICON),
  completed/cancelled/failed requests by error class, wedge-triggered engine
  restarts, engine exclusions, sink open outcomes, audio bytes, queue
  depth/rejections and queue-dwell / first-chunk (enqueue to first successful
  audio sink write) / total latency percentiles (p50/p90/p99), min, max and
  counts.
- **Prometheus `/metrics` endpoint.** When `[server].pprof_addr` is non-empty,
  the pprof HTTP server also serves `/metrics` (GET/HEAD) in Prometheus text
  exposition format: the same counters and gauges plus fixed-bucket histograms
  in seconds.
- **Config validation.** `server.metrics_interval` is presence-aware: omitted
  selects `60s`, explicit `"0s"` disables reporting; an empty or malformed
  duration fails config load and a negative duration fails startup validation.

## Unreleased — Sprint 0 correctness fixes

Correctness, SSIP safety and native-backend fixes from the Sprint 0 audit
(working tree). Docs: `docs/WIRE_DIVERGENCES.md`, `docs/CONFIG.md`,
`docs/ARCHITECTURE_V2.md`.

- **SSIP enqueue failures stay synchronous `502`.** A dispatcher `Enqueue`
  failure (`ERR QUEUE FULL`, `ERR SERVER SHUTTING DOWN`, `ERR INTERNAL`) is
  refused before admission: no `225` is sent and no 7xx event is emitted. The
  session replies synchronously with a single-line `502 ERR ...` in both text
  and binary framing (the pre-Sprint-0 retry contract used by voicego-orca).
- **Post-admission SSIP failures are 7xx-safe on text.** Once `225` is on the
  wire, asynchronous `OnError` failures are delivered on text sessions as a
  terminal `703 CANCELED` event for the message id instead of a bare `502`/`503`
  line (which stock Python/libspeechd clients treat as the reply to their next
  command, desynchronising the stream). Binary-framing sessions keep the
  id-carrying multi-line 5xx (`502-<id>` / `503-<id>`). Supersedes the earlier
  "text sessions keep the bare line" bullet below.
- **`225` precedes events.** For a successful `Dispatcher.Enqueue`,
  `225 OK MESSAGE QUEUED` is queued while the session holds `admissionMu`, the
  same lock the `EventSink` callbacks take, so `701`/`702`/`703`/`700`/error
  frames for a message cannot overtake its `225`. This does not remove the
  stock Python client's own callback-registration race (it registers after
  parsing `225` and may discard an immediate event).
- **Empty binary command frame** (`L == 0`) is answered with
  `411 ERR NO COMMAND` instead of hanging the client; empty text lines stay
  ignored.
- **Strict root config + validation at startup.** `config.Load` rejects unknown
  keys in the root `voicego.toml` (per-engine/output configs remain opaque to
  voicegod). `config.Validate` now runs before any side effect in `voicegod`
  and in `voicegod -lint`; it also validates `[server] queue_size` and
  `sink_open_timeout_ms` as non-negative, resolves v2 `defaults` against loaded
  `[[include.output]]`/`[[engines.engine]]` entries, and limits the legacy
  ALSA-required rule to non-v2 (no `[engines]`) configs.
- **Bounded plugin supervision.** Health checks use a context-bounded gRPC
  health `Check` (`HealthPingTimeout`, default 1 s); stopping the health
  watcher is bounded (cancels the in-flight ping, then kills the plugin if it
  still does not return). `KickSpawn` uses a buffered, non-blocking coalescing
  send, so the SSIP session loop cannot block on a spawning/backing-off
  manager.
- **TLS accept retry.** Transient base-listener `Accept` errors are retried
  with exponential backoff (5 ms → 1 s) instead of permanently terminating the
  mTLS accept pump; terminal/closed errors are still delivered once.
- **Sink teardown on failure + shutdown drain.** Residual audio is cancelled
  (`sink.Cancel`) on stream failure, `Write`/`Drain` errors and `Recv` errors;
  `streamChunks` returns the opened sink on Recv-error/cancel outcomes (not
  only clean-end) so the caller can run that terminal operation. A cancelled
  `Drain` now calls `sink.Cancel(context.Background())` before `OnCancel` so
  buffered device audio is dropped before the next utterance.
  `Server.Shutdown` initiates teardown once and lets every caller wait on the
  shared drain with its own context, so the graceful drain runs after the
  cancelled-context close watcher.
- **UNIX socket cleanup.** Listen takes an exclusive non-blocking `flock` on
  `<socket>.lock` (opened `O_NOFOLLOW`), refuses a non-socket path or a live
  listener, removes only an `ECONNREFUSED` stale socket after re-checking its
  inode, records the bound socket's inode/device, and `Close` unlinks only the
  path if it still names that bound inode (runtime unlink-on-close is
  disabled), then releases the lock.
- **Version from build info.** `server.Version` (`X-CAPABILITIES`) and the
  `voicegod: ready` log now come from `-ldflags -X` override, module version,
  or `vcs.revision` (`devel-<12>-dirty`), falling back to `devel`, instead of a
  hard-coded literal.
- **Native backend fixes.**
  - espeak / espeak-ng callbacks: only `wav == NULL` marks end-of-synthesis; a
    non-NULL zero-sample block is treated as an event-only block with its marks
    drained. Cancel/abort paths and the espeak-ng submit-error path set `eos`
    so consumers cannot park forever. Classic espeak maps only voice-set
    internal errors to `ErrVoiceNotFound` (synth errors stay `ErrEspeakSynth`).
  - ALSA: a zero-frame `writei` return is handled as EAGAIN instead of spinning;
    `snd_pcm_drain` / `snd_pcm_wait` / `snd_pcm_drop` all run on the pinned
    writer thread (no helper goroutine, no concurrent drop); drain-tail XRUN is
    recovered without charging the underrun counter; close clears a stale
    cancel signal before its bounded drain.
  - JACK: auto-connect uses `jack_get_client_name` (actual assigned name);
    the active gate is cleared before the trailing-period wait so clean
    utterance tails do not count spurious underruns; writer diagnostics
    (`Snapshot`/`NanScrubbed`) use atomics; `stop()` signals shutdown via a
    `shutdownCh` instead of closing `cmdCh` (removes the send-on-closed-channel
    panic).
  - ALSA and JACK resamplers loop on libsamplerate's `input_frames_used`,
    flush the filter tail at end of input, size output for an 8 kHz input
    floor, and return an error rather than silently truncating a chunk.
- **Gate and test tooling.** `make test`/`make race` run under an isolated
  per-run `TMPDIR` in `build/tmp` (`scripts/with_test_tmp.sh`) with
  `-shuffle=on`; `make race` covers all packages. New `make fuzz-smoke`,
  `make bench` and `make clean-test-tmp` targets. `make verify-ldd` now runs
  `scripts/verify_ldd.sh`, which asserts the linkage invariant and exits
  non-zero on violation, and is a prerequisite of `make gate` (requires the
  native dev packages; no silent skip).

## Unreleased — fast sink open timeout

- The audio-device open attempt is now bounded by 1.5 s (was 10 s), configurable
  with `[server] sink_open_timeout_ms` / `dispatch.Config.SinkOpenTimeout`. While
  the device is down a SPEAK fails after at most that long; further SPEAKs fail
  immediately while the abandoned open is pending, and speech resumes when the
  device is back.
- In binary-framing sessions the asynchronous error reply carries the message id
  on a continuation line (`502-<id>` / `502 ERR INTERNAL`, `503-<id>` /
  `503 ERR ENGINE_DEAD`), like `225`. Text-SSIP sessions keep the bare line,
  because stock clients treat only 7xx lines as asynchronous.

## Stability fixes (merged from fix/p0-stability)

- **STOP/SPEAK race (fixed)**: a SPEAK accepted between a STOP and the moment
  the cancelled worker finished unwinding was drained as `703 CANCELED`
  (65 of 100 pipelined `STOP; SPEAK` pairs, 60 of 60 with a 3 ms sink cancel).
  `CancelClient` now retires the worker under the dispatcher lock before
  signalling quit, so the next Enqueue spawns a fresh worker. Test:
  `TestStopThenSpeakNotLost`.
- **Panic containment (fixed)**: a panic in any session, worker, Recv pump,
  plugin manager or sink writer used to terminate the daemon. New package
  `internal/safego` recovers and logs value and stack at every goroutine
  boundary; the failure is confined to the session, request or engine
  concerned (see `docs/ARCHITECTURE_V2.md`, "Panic containment").
- **Sink open failure was permanent (fixed)**: the sink cache cached the first
  open error forever and passed the first request's context to `Open`, so a
  STOP during the first open cached `context canceled`. The open now runs under
  the server-lifetime context and failures are retried with exponential
  backoff (100 ms to 2 s).
- **No device recovery (fixed)**: a `Write`/`Drain` error now drops the sink
  handle and the next SPEAK reopens the device (PipeWire restart, unplug).
  Adds `dispatch.Config.SinkFactory`.
- **`SET VOLUME -100` (fixed)**: espeak-ng volume 0 is requested silence, no
  longer reported as `ErrSilentSynth` / bare `502`. Fixes `TestReal_Params`.
- **STOP during Synthesize start (fixed)**: a gRPC `Canceled` status returned by
  the Synthesize call was reported as a synthesis failure (bare `502 ERR
  INTERNAL`, no terminal event for the message). It is now `703`. Found by the
  STOP/CANCEL soak. Test: `TestStopDuringSynthesizeStartIsCancelled`.
- **STOP racing with request pickup (fixed)**: the worker re-checks its quit
  signal when a request becomes active, so a request picked up as the STOP
  arrives is cancelled. Test: `TestStopRacingWithPickupNeverEscapes`.
- Hardening: consecutive plugin-manager panics are capped (engine goes DEAD
  after three); the sink cache enforces the open timeout itself and waits for
  the old handle to close before reopening; a session closes after a writer
  panic.
- `gofmt` applied to six files that were not formatted.

Not done: boot-time sink prewarm. It needs a device rate chosen by the owner
(see the "Sink prewarm decision" comment in `cmd/voicegod/main.go`); the lazy
open is now retried, so the first utterance no longer depends on it.

> **Later note (Unreleased — latency gates):** boot-time sink prewarm is now
> implemented (`[server].sink_prewarm` default `true`,
> `sink_prewarm_rate_hz` default `22050`); see the top section. The paragraph
> above records the state at the time of the stability fixes.

## v2.0.4 (in flight) — W6 SSIP read/write robustness

Two release-blockers surfaced by daily real-Orca use (gorca select-all
on a long buffer) and a code re-audit of the session writer path:

- **FINDING #1 (fixed)**: the per-session `bufio.NewReader(conn)` used
  the default 4 KiB buffer, so a single-line `SPEAK` payload >4 KiB
  triggered `bufio.ErrBufferFull` inside `ssip.Reader.ReadData`'s
  `ReadSlice('\n')` and tore the connection down with no SSIP reply.
  The buffer is now sized to `srv.maxFrameSize` (1 MiB by default,
  config-controlled), floor `minReaderBufferSize = 64 KiB`. Test:
  `TestSessionReader_AcceptsLargeSPEAKLine` (`internal/server`,
  100 KiB body, asserts 225 OK MESSAGE QUEUED). **Later change (Unreleased —
  latency gates):** the eager session reader is now capped at 64 KiB and
  longer text lines are accumulated in fragments up to `max_frame_size`; see
  the top section.

- **FINDING #2 (fixed)**: `session.enqueueWrite` blocked when
  `writeCh` (cap 32) was full and `writeClose` was still open, in
  violation of the `dispatch.EventSink` MUST-NOT-BLOCK contract (the
  callbacks `OnBegin/OnEnd/OnCancel/OnIndexMark/OnError` fire from
  triple-worker goroutines). A stalled SSIP reader on the client side
  would back-pressure the writer goroutine, fill `writeCh`, and wedge
  every dispatcher callback for the affected session — eventually the
  whole dispatcher. `enqueueWrite` now uses `select { default: }` and
  records the drop on an atomic counter (`session.WritesDropped()`)
  with a rate-limited warn log (≤1 per `dropLogRateLimit`). Tests:
  `TestSession_EnqueueWriteNeverBlocks`,
  `TestSession_EnqueueWrite_DropLogRateLimited`.

- **FINDING #3 (documented, not fixed)**: on the ALSA fallback sink
  through `snd-aloop` with a rate-paced consumer, `snd_pcm_drain` /
  `snd_pcm_wait` never reports drained, so `OnEnd` fires later than
  the synth-lifecycle contract (SPEC_V2 §2.4) intends. JACK is the
  production sink and Drain returns promptly via JACK's port-disconnect
  signal, so the owner-facing impact is on the compat-tier ALSA path
  only. The architectural fix is to emit `OnEnd` BEFORE `sink.Drain`
  (BEGIN/END are synth-lifecycle, not playback-lifecycle, per
  SPEC_V2 §2.4) — tracked for the next release, **not** a v2.0.4
  blocker.

Production binary (`pid 978887`) was NOT redeployed in this round;
the fixes ship at owner discretion.

## v2.0.3 — Fix #2 — catalog-aware fallback resolution at SPEAK time

Real-Orca testing 2026-05-31 (after voicego-orca dev7 fixes shipped)
turned up a silent-stall class of bug at the Orca → voicego boundary
that no synthetic test had caught: Orca's cross-engine voice routing
sent ESpeak-NG's catalogue voice name `Russian` to the rhvoice plugin
(whose voices are person names like `Aleksandr`, `Anna`, `Elena`,
`Irina` — `Russian` is not a voice profile there).
`RHVoice_new_message` returned NULL, voicegod replied 502, and the
blind owner heard nothing.

### What changed

voicegod now validates the resolved (engine, language, voice) triple
against the engine plugin's catalogue before building
`dispatch.Request` in `enqueueSpeak`. When the engine's catalogue
does not contain the resolved language or voice AND the plugin has
reported a non-empty `DefaultLanguage` / `DefaultVoice` in
`EngineInfo`, voicegod substitutes the plugin's documented default
before dispatch. Engine selection is left alone — only the
voice/language axes the engine plugin already documents as its
fallbacks are touched.

This is a deliberate **amendment to SPEC_V2 §1.7**. The §1.7 rule —
"the plugin owns all clamping/native mapping; voicegod does NOT clamp
or scale here" — still stands for wire params (rate/pitch/volume).
But voicegod now DOES substitute voice/language at SPEAK time when
the plugin's own catalogue says the client's pick would 502 (or NULL
from a C library wrapper). The substitution uses the SAME defaults
the plugin already documents in its own TOML
(`~/.config/voicego/engines/<engine>.toml` →
`default_voice` / `default_language`); voicegod is not inventing
fallback policy, just enforcing what the plugin already declared.

### Wire-visible behaviour changes

- A `SPEAK` whose resolved voice is unknown to the chosen engine no
  longer 502s when the plugin has reported a `default_voice`. It
  reaches synthesis with the plugin's default voice and the SSIP
  reply chain is `230 OK RECEIVED` → `225 OK MESSAGE QUEUED` →
  audio. The substitution is logged at Debug
  (`voicegod: voice not in engine catalog; falling back to plugin
  default`).
- A `SPEAK` whose resolved language is unknown to the chosen engine
  follows the same path against `default_language`.
- A `SET VOICE` / `SET LANGUAGE` to an unknown value still succeeds
  (the SSIP wire does not validate catalogue at SET; SPEC_V2 §1.7
  keeps engine-internal mapping plugin-side). The substitution
  happens at SPEAK time, not SET time.
- The fallback does NOT fire for a voice/language that IS in the
  catalogue — legitimate selections are passed through unchanged.

### Protocol

- `engine.proto`: `EngineInfo` gains optional
  `default_voice = 9` and `default_language = 10`. ADDITIVE MINOR
  (§4.4): `ProtocolMinor` 0 → 1. A v1.0 plugin reports empty
  strings here and voicegod falls back to its global
  `[defaults]` section — fully backward compatible.
- All five engine plugins (espeak, espeak-ng, rhvoice, piper, stub)
  populate the new fields from their own
  `VOICEGO_PLUGIN_CONFIG` TOML.
- `cmd/voicego-engine-rhvoice/backend_real.go`: the residual
  "RHVoice_new_message returned NULL" error now reads
  "unknown voice or unsynthesisable input" — the unknown-voice
  case is caught upstream of dispatch now, so when this fires
  in v2.0.3+ it is the genuine-synth-failure case.

### Why this matters (blind owner critical)

The pre-v2.0.3 behaviour — "plugin owns the catalogue; voicegod
forwards verbatim" — was philosophically correct (SPEC_V2 §1.7) but
operationally catastrophic for a blind owner whose only feedback
channel is the speech that just did not happen. Cross-engine voice
routing in Orca + voicego-orca is a real-world configuration the
host cannot make go away by spec. Catching the unknown-voice case
in voicegod (using the plugin's OWN declared defaults) closes the
silent-stall surface without giving voicegod any new authority it
should not have.

---

## v2.0.2 — 2026-05-29 — BREAKING

Single sharp cut: rename the espeak-ng engine identifier from `espeakng`
(the v2.0.1-and-earlier wire) to `espeak-ng` (the speech-dispatcher
canonical). No alias map, no backward-compatibility layer, no deprecation
warning that continues. A legacy `voicegod.toml` FATALs at startup with a
copy-pasteable migration message; a runtime SSIP client that sends the
legacy name receives `422 ERR COULDN'T SET OUTPUT MODULE` at SET time.

### Why this matters (blind owner critical)

voicego is consumed by Orca through the `voicego-orca` Python plugin.
Orca's voice-routing tables follow the speech-dispatcher canonical naming
convention, which for the espeak-ng module is `espeak-ng` (with hyphen).
Before v2.0.2 voicego advertised `espeakng` in `X-ENGINES` and
`LIST OUTPUT_MODULES`, so Orca's Russian voice routing — owner's primary
language — landed on a module name voicego did not recognise, causing
silent SPEAK stalls the blind owner could not diagnose without sighted
help. v2.0.2 takes the rename in one cut to close the architectural debt
permanently and prevent a multi-year alias-map maintenance burden.

### Wire-visible behaviour changes

- `X-ENGINES` emits `espeak-ng`. The string `espeakng` is no longer
  advertised on any path.
- `LIST OUTPUT_MODULES` emits `espeak-ng`. Same.
- `SET OUTPUT_MODULE espeak-ng` succeeds with `216 OK OUTPUT MODULE SET`.
- `SET OUTPUT_MODULE espeakng` (or any other unknown engine name) is
  refused AT SET TIME with `422 ERR COULDN'T SET OUTPUT MODULE: unknown
  module "..."; known modules: ...`. Prior to v2.0.2 voicegod replied
  `216 OK` to ANY engine name and surfaced the failure as a `502` at
  SPEAK time; that was owner-friendly for "lazy engine warming up" but
  catastrophic for "obsolete name typo" because the misconfiguration
  hid until the moment speech was actually needed.

  This is a deliberate narrowing of the FROZEN-wire contract documented at
  `internal/server/session.go:cmdSet:OUTPUT_MODULE`. Speech-dispatcher
  upstream itself accepts any name at SET and surfaces failure at SPEAK;
  v2.0.2 diverges from upstream on this point to give a blind operator the
  loudest possible feedback on a stale config.

  Wire response details:

  - Code 422 is a pre-existing voicego divergence from upstream
    speech-dispatcher (which uses 312 for ERR_COULDNT_SET_OUTPUT_MODULE
    — see refs/speech-dispatcher/src/server/msg.h:120). The 422 constant
    predates this commit and is consistent across voicego's COULDNT_SET_*
    code family (4xx series, while upstream uses 3xx). Wire phrase
    "ERR COULDN'T SET OUTPUT MODULE" matches upstream verbatim.
  - This v2.0.2 release does NOT change the numeric code — it changes
    WHEN that code is emitted (fail-fast on SET vs deferred to SPEAK).
    Full 4xx-vs-3xx canonicalization is tracked as a candidate for
    v2.1.0 (see docs/WIRE_DIVERGENCES.md).

  Empty value preserved as deferred lookup: SET OUTPUT_MODULE with an
  empty value still replies 216 OK and clears any prior selection so a
  subsequent SPEAK falls through to [defaults].engine. This matches
  upstream speech-dispatcher semantics and is the path
  voicego-orca's "reset to default engine" intent relies on.

### Startup behaviour change

- A `voicegod.toml` containing `engine = "espeakng"` under `[defaults]`
  OR `name = "espeakng"` under any `[[engines.engine]]` block now causes
  voicegod to EXIT non-zero AT STARTUP with this exact stderr message:

  ```
  FATAL: engine name 'espeakng' renamed to 'espeak-ng' in voicego v2.0.2.
  Update your voicegod.toml:
    [defaults] engine = "espeak-ng"
    [[engines.engine]] name = "espeak-ng"
  See CHANGELOG.md for migration details.
  Offending field(s):
    <one path per hit, e.g. defaults.engine, engines.engine[0].name>
  ```

  No auto-rewrite. No deprecation warning that continues. The blind
  owner debugging a silent speech stall through journald MUST get an
  unambiguous "your config is wrong, here's exactly what to change"
  message that survives even when speech itself is broken. The fatal
  block is FROZEN-format: a recital of the message (e.g. via spd-say
  through the owner's fallback speech path) must remain stable across
  releases.

### Migration

1. Edit `voicegod.toml`:

   ```
   [defaults]
   engine = "espeak-ng"

   [[engines.engine]]
   name = "espeak-ng"
   config = "/etc/voicego/engines/espeak-ng.toml"
   ```

2. Rebuild + install the plugin binary under its new name:

   ```
   make engine-espeak-ng-real
   make install-engine-espeak-ng
   ```

3. (Optional, owner-only step) The old binary
   `/usr/libexec/voicego/voicego-engine-espeakng` (or
   `~/.local/libexec/voicego/voicego-engine-espeakng`) is now orphaned.
   Remove it manually — voicegod will not find it via its discovery
   path (which keys on the canonical name) but leaving it on disk
   wastes space.

4. (Optional) Rename the per-plugin TOML
   `/etc/voicego/engines/espeakng.toml` to
   `/etc/voicego/engines/espeak-ng.toml` and update the
   `config = "..."` line accordingly. The plugin reads whatever path
   the host hands it via `VOICEGO_PLUGIN_CONFIG`, so the filename is
   cosmetic — but consistency with the new identifier is recommended.

5. Restart voicegod. Verify the rename took:

   ```
   echo -e 'HELLO\r\nLIST OUTPUT_MODULES\r\nQUIT\r\n' | \
     spd-say --module espeak-ng --pipe-mode /dev/stdin
   ```

   The reply must include `espeak-ng` and MUST NOT include `espeakng`.

### No backward compatibility

There is no alias from `espeakng` → `espeak-ng` anywhere in the stack.
The identifier is a unique plugin discovery key; an alias map would
break that invariant and force every later layer (X- introspection,
catalog snapshot, supervisor lifecycle) to handle two names for the
same thing forever. Single sharp cut.

## v2.0.1 — 2026-05-29

Patch release. Fixes the speech-dispatcher Python lib handshake — voicego
is now drop-in compatible with any speechd-based client (Orca plugin,
speechd-up, custom `speechd.SSIPClient` users).

### Fixed

- **`HISTORY GET CLIENT_ID` handler.** Added the one HISTORY sub-form
  the `speechd` Python library issues during `SSIPClient` construction.
  Before v2.0.1 voicego replied to `HISTORY <anything>` with a single-
  line `299 OK BUT NOT IMPLEMENTED`; speechd's `_initialize_connection`
  then evaluated `int(data[0])` on an empty tuple and raised
  `IndexError: tuple index out of range`, breaking *every* speechd
  Python client (Orca's voicego-orca plugin, speechd-up, and any other
  `SSIPClient` user) at the very first init step.

  v2.0.1 replies with the upstream-byte-stable two-line frame:

  ```
  C: HISTORY GET CLIENT_ID
  S: 245-<client_id>
  S: 245 OK CLIENT ID SENT
  ```

  `client_id` is the session's existing stable `s.id` (the uint64 minted
  by `srv.ids.NextClientID()` at session construction) — same value
  across repeated GETs on the same connection, strictly different
  between sessions. Reply code `245` matches speech-dispatcher's
  `C_OK_CLIENT_ID` exactly (`refs/speech-dispatcher/src/server/msg.h`).
  Discovered during voicego-orca plugin (Phase 5) development.

  Every other HISTORY sub-form (`GET CLIENT_LIST`, `GET LAST`, `SORT`,
  cursor ops, `SET ...`) keeps the pre-v2.0.1 `299` catch-all so
  libspeechd enumeration paths still survive.

### Tests

- Unit: `TestSession_HistoryGetClientIDWireFormat` (asserts the exact
  two-line `245-<id>` / `245 OK CLIENT ID SENT` wire), `…Idempotent`
  (same connection → same id), `…UniquePerSession` (two sessions →
  different ids). `TestSession_HistoryStub` extended to cover all
  other HISTORY sub-forms still returning `299`.
- Integration: `TestSpeechdPython_HistoryGetClientID` shells to
  `/usr/bin/python3` with `import speechd; speechd.SSIPClient(...)`
  pointed at a real booted voicegod (the stub-engine harness). Asserts
  the SSIPClient INITIALISES successfully (the IndexError regression),
  then drives an `X-ENGINES` enumeration over the same connection to
  prove voicego-orca's `get_speech_servers` path is unblocked. This
  test is the load-bearing regression guard for the v2.0.1 bug — any
  future change to the HISTORY dispatch path that breaks the speechd
  init handshake will fail it.

### speechd init scan

`speechd.SSIPClient._initialize_connection` (Debian 13
`/usr/lib/python3/dist-packages/speechd/client.py:605-619`) sends the
following commands during construction. Each was inventoried against
voicego's session dispatch:

| Command | voicego status |
|---|---|
| `SET self CLIENT_NAME <user>:<name>:<component>` | supported (208) |
| `HISTORY GET CLIENT_ID` | **fixed in v2.0.1** (245) |
| `SET self NOTIFICATION index_mark on` | supported (220) |
| `SET self NOTIFICATION begin on` | supported (220) |
| `SET self NOTIFICATION end on` | supported (220) |
| `SET self NOTIFICATION cancel on` | supported (220) |
| `SET self NOTIFICATION pause on` | supported (220) |
| `SET self NOTIFICATION resume on` | supported (220) |

No other speechd init commands exist on this version of the Python
library; the handshake is complete with the v2.0.1 fix.

### Compatibility

- FROZEN-wire contract preserved: no existing reply code changes; the
  one new wire path (`245-<id>` / `245 OK CLIENT ID SENT`) reproduces
  speech-dispatcher byte-for-byte. A stock libspeechd / spd-say client
  that never issues `HISTORY GET CLIENT_ID` is byte-identical to v2.0.
- `voicegod` ZERO-TTS-libs linkage invariant preserved (verified via
  `make verify-ldd`).
- All v2.0 (4.0–4.15) tests still pass.

---

## v2 — 2026-05-25

See git tag `voicego-phase4-pivot-complete`. Subprocess-per-engine
plugin architecture, four real engines (espeak-ng, RHVoice, piper,
classic espeak), binary-level crash isolation. Detailed notes in
`AUDIT.md` and the `voicego v2 — phase 4 pivot complete` commit body.
