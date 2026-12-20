# voicego v2.3 fast user-facing features — architecture & implementation contract

- **Date:** 2026-12-20
- **Branch:** `feat/v2.3`
- **Author:** architect (design only; no code, config, script or commit changes in this wave)
- **Status:** Proposed design for orchestrator/owner approval. P0 bug work is in parallel and is **not** redesigned here. Where this report proposes an ADR-worthy decision, the orchestrator should promote it via `/adr` (suggested ADR-0010 sink routing/`auto`, ADR-0011 metrics/pprof endpoints, ADR-0012 Arch packaging).
- **Scope:** P1 native PipeWire sink + sink selection precedence; P2 metrics/Prometheus + pprof endpoints + logging review; P3 Arch Linux packaging + release workflow; plus the v2.3 developer-contract artifact decision (`voicego-plugin` + external example).

Everything below was verified by source/config/workflow inspection on this branch and by live queries to the Arch package DB/AUR on 2026-12-20. No daemon, audio device, or production path was touched.

---

## 0. Summary of recommendations

| Area | Recommendation | Confidence |
|---|---|---|
| Sink precedence | `Request.OutputMod` (internal only) > `[[engines.engine]].output_module` of the effective engine > `[defaults].output_module`. SSIP `SET OUTPUT_MODULE` remains the **engine** selector (frozen D1) and never selects a sink directly; fix the stale docs/comments that say otherwise. | High |
| Engine override location | Add `output_module` to root-config `[[engines.engine]]` (`config.EngineV2Spec`). It cannot live in the plugin's own TOML: voicegod never opens/parses `VOICEGO_PLUGIN_CONFIG` (SPEC_V2 §5.2). `internal/plugin.EngineSpec` (supervisor) does not need it. | High |
| `auto` / fallback | Add `"auto"` pseudo-sink accepted in defaults or a per-engine override. Fixed candidate order `pipewire → alsa → jack2 → null` filtered to loaded `[[include.output]]` sinks. Boot probe picks the initial winner; dispatcher falls back to the next candidate on `Acquire`/open failure and sticks to the working sink until restart. Explicit named sinks never silently fall back. | High |
| Native PipeWire sink | New `plugins/output/pipewire`, build tag `pipewire_real` (stub default). In-process `pw_stream` client, RT process callback + C SPSC ring, libsamplerate Variant-C resample, PauseController/Diagnostics/EventSource, `Probe`. **dlopen** `libpipewire-0.3.so.0` at runtime (compile against `libpipewire-0.3-dev` headers only) so a missing library degrades to `auto → alsa` instead of preventing `voicegod` from starting. | Medium-high |
| pprof startup root cause | pprof is started late (after config/TLS/engine `Boot`/`server.New`), bound lazily inside a goroutine **after** an INFO "pprof listening" line, bind errors are only WARN and non-fatal, `pprof_addr` is neither env-expanded nor validated, and `localhost`/ports can bind an unexpected address. Fix: parse/normalize/validate, synchronously pre-bind, start early (before engine boot), fail startup on bind error for explicitly enabled endpoints, log the actual bound address. | High |
| Metrics endpoint | New `[server].metrics_addr` (default `""` = disabled), dedicated HTTP server serving **only** `/metrics` (Prometheus text 0.0.4), loopback by default, timeouts, bounded scrape concurrency, lazy single-flight exposition cache (`metrics_cache_ms`, default 1000). Keep `pprof_addr` and its legacy `/metrics` alias for compatibility. No persistence/history/TSDB. | High |
| Logging | Add `[server].log_format = "text"|"json"`; rate-limit repeated debug lines; redact speech text from debug command logs; no file logging/rotation (journald is the sink). | High |
| Arch packaging | `packaging/arch/` binary package built **from the release stage** inside an `archlinux:base-devel` container in a `release.yml` job, install smoke test, attach `.pkg.tar.zst` + `.sha256`; provide an AUR `voicego-bin` template (not auto-published). | High |
| Developer artifacts | Ship `/usr/bin/voicego-plugin`, plugin docs, `examples/external-engine` (plus skeleton/http_cloud) in deb/tar/Arch, and attach a source snapshot tarball to the release; add concrete release acceptance steps. | Medium-high |

---

## 1. P1 — Sink selection precedence + native PipeWire output sink

### 1.1 Current-state audit (verified thin points/bugs)

1. **v2 engine override is not wired at all.**
   - `internal/config/types.go:168-197`: `EngineV2Spec` has `Name`, `Enabled`, `Load`, `Config`, `Validate` — **no `OutputModule`**.
   - `internal/config/types.go:450-454`: legacy `config.Engine.OutputModule` exists only for `[[include.speech]]`; `internal/config/load.go:322-326` strips `output_module` from engine `Extra`, and `cmd/voicegod/main.go:345-350` states the in-process engine path is superseded and no longer built.
   - `internal/plugin/supervisor.go:29-34`: `EngineSpec` has no output-module field.
   - `cmd/voicegod/main.go:423-428`: `dispatchDefaults` only carries `Root.Defaults`; no per-engine map reaches the dispatcher.
   - `internal/config/validate.go:110-126` and `cmd/voicegod/lint.go:359-373` validate only `[defaults].output_module`; a legacy `Engine.OutputModule` is never checked against loaded outputs (dead and unvalidated).
2. **The effective sink is always `[defaults].output_module`.**
   - `internal/server/session.go:310-320` (`defaultsToWire`) seeds `settings.OutputModule = d.OutputModule`; `session.go:1855-1858` passes it to `Request.OutputMod`; `internal/dispatch/triple.go:501-505` falls back to `defaults.OutputModule`. Nothing changes `settings.OutputModule` afterwards, so a per-engine map, if added, would never win without changing this wiring.
3. **SSIP `SET OUTPUT_MODULE` is the engine selector (frozen D1), despite contradictory comments/docs.**
   - `internal/server/session.go:1282-1305`: `SET OUTPUT_MODULE` sets only `t.engineName = v` and replies `216`; the inline comment says the sink stays a global config concern (D1). The struct comment at `session.go:195-196` claiming it updates `settings.OutputModule` in lockstep is stale/wrong.
   - `configs/release/voicego.toml:149-153`, `docs/DEPLOYMENT.md:573-575`, `docs/INSTALL.md:400-402` tell users to select the `jack2`/`alsa` **sink** with `SET OUTPUT_MODULE jack2` — wrong: it selects the **engine** `jack2` (which does not exist). `docs/SPEC_V2.md:973-981` and `SSIP_VERBS.md:100,127` have the correct semantics.
   - `GET OUTPUT_MODULE` returns the effective engine (`internal/server/session.go:1660`), unchanged.
4. **No runtime fallback / no `auto`.**
   - `config.Validate` requires `defaults.output_module` to be a loaded sink (`validate.go:119-126`); `dispatch.New` requires it in `sinks` (`internal/dispatch/dispatch.go:363-366`); `Enqueue` rejects an unknown `Request.OutputMod` (`dispatch.go:480-485`). If the chosen sink's `Open` fails, the request fails with a sink error (`internal/dispatch/triple.go:1831-1865`); there is no alternative candidate and no boot/runtime distinction between a compiled-out/stub backend and a transient device outage.
5. **No `Prober`/availability contract on sinks.** `pkg/api/sink/sink.go` has `Info`, `Open`, `SupportsStreamConfigurable`, `Write`, `Drain`, `Cancel`, `Close` plus optional `Diagnostics`, `EventSource`, `PauseController`. There is no way for `auto` to skip a stub/missing-library backend without attempting an Open.

### 1.2 Target sink-resolution contract

#### Precedence (normative)

For a SPEAK request, let `E` be the **effective engine** (session `engineName` after `SET OUTPUT_MODULE`, else effective `[defaults].engine` after post-boot fallback, `cmd/voicegod/main.go:380-382`). Resolution is performed per request:

1. **Explicit request/session override** — `dispatch.Request.OutputMod`, when non-empty. This is an internal/future field; there is **no SSIP verb for sink selection in v2.3**. The session must leave it empty unless a session-level sink pin exists (none today).
2. **Engine override** — `[[engines.engine]].output_module` for engine `E`, when non-empty.
3. **Global default** — `[defaults].output_module`.

The resolved value is either a loaded sink name or the pseudo-name `"auto"`. SSIP `SET OUTPUT_MODULE <engine>` changes `E` only; the sink may change on the *next* SPEAK only because the newly selected engine has a different configured `output_module`. `GET OUTPUT_MODULE` and all wire codes are unchanged. No new SSIP verb is added in v2.3 (see Deferred).

#### `"auto"` and fallback semantics

- Fixed auto order: `{"pipewire", "alsa", "jack2", "null"}`, filtered to sinks present in `loaded.Outputs` (loaded `[[include.output]]`), deduplicated. Configurable order is deferred.
- Optional additive sink contract in `pkg/api/sink` (keeps external/test implementations valid):
  ```go
  // ErrUnavailable marks a sink backend that cannot run on this build/host.
  var ErrUnavailable = errors.New("sink unavailable")

  // Prober is an optional additive extension. Probe is cheap (target <= 250 ms),
  // side-effect-free (no stream/device open), context-cancellable, and only
  // checks whether Open has a reasonable chance of succeeding.
  type Prober interface { Probe(ctx context.Context) error }
  ```
  Sinks without `Prober` are treated as available. `pipewire` real probes: dlopen succeeds and default PipeWire daemon/core is reachable (and target resolves when a target is configured). `pipewire` stub returns `ErrUnavailable` (so `auto` never selects a stub on the default build). ALSA/JACK/null stubs behave like today (available) for test compatibility; real ALSA/JACK/null return nil.
- **Boot resolution:** `main` (via the shared route helper) probes each loaded candidate in auto order once at boot for `[defaults].output_module = "auto"` and for every enabled engine whose override is `"auto"`. First success is the initial sticky choice; log one INFO `voicegod: output module auto resolved` with `source`, `selected`, `skipped=[{module,reason}]`. If every probe fails, keep the first loaded candidate as initial choice and log WARN — boot must not fail on a transient audio outage; Open/fallback will decide at request time.
- **Request-time chain:** for an `"auto"` resolution, the candidate list is `[sticky] + remaining candidates in order`. For explicit names the chain has exactly one entry.
- **Fallback trigger:** only when an `Acquire` (sink open/lease acquisition) fails with an error that is not `context.Canceled/DeadlineExceeded`, not `ErrSinkStuck`, and not `ErrFormatMismatch`; only for `"auto"` chains. On failure, log one WARN per candidate (`voicegod: output module fallback`, fields `from`, `to`, `err`), count `voicegod_sink_fallbacks_total{from,to}`, and try the next candidate. On success, update the sticky choice for that source key (`defaults` or `engine:<name>`), so subsequent requests start with the working sink. If all candidates fail, emit the existing sink error (same wire mapping/metrics class `sink`; text/joins all candidate errors in the log).
- **No mid-utterance fallback:** if `Write`/`Drain` fails after a lease was granted, the utterance fails once as today; the next request re-resolves (starting at the sticky candidate). Sticky choices do not auto-revert to a higher-priority sink until restart (deferred: SIGHUP re-probe / periodic re-probe).
- **Prewarm:** startup prewarm resolves the default engine's sink chain (`OutputCandidates(effective default engine, "")`), tries candidates in order, records per-attempt `sink_open`/`sink_opens_*` metrics, sets sticky on the first success, and never blocks readiness (existing semantics preserved). Explicit named sink prewarm behaves as today.
- **Config validation:** every non-empty `[[engines.engine]].output_module` (enabled entries; validate disabled entries' value syntax only if non-empty? keep simple: validate all entries' non-empty values, matching engine name checks) and `[defaults].output_module` and any legacy `[[include.speech]].output_module` must be a loaded output name or `"auto"`. `auto` requires at least one loaded output. Errors: `defaults.output_module: sink "x" not in registry (loaded: ...)`, `engines.engine[0].output_module: ...`, `include.speech[0].output_module: ...`.

#### Wiring changes (file-level)

| File | Change |
|---|---|
| `internal/config/types.go` | Add `OutputModule string \`toml:"output_module"\`` to `EngineV2Spec` (doc: inherits `[defaults]` when empty; `"auto"` accepted). |
| `internal/config/load.go` | No env expansion needed for names. Keep strict root schema; `output_module` becomes a known key. |
| `internal/config/validate.go` | Validate defaults/engine/legacy output modules using loaded `Outputs`; accept `"auto"`; add helper `ValidateSinkRef(name, loadedNames)`. |
| `cmd/voicegod/main.go` | Build sink route table (`defaults`, `engine → override`, loaded list); construct dispatcher with it; update `sinkPrewarmPlan`/`maybeStartSinkPrewarm` to resolve chains via dispatcher; `EngineSpec` unchanged (supervisor is sink-agnostic). |
| `internal/server/session.go` | Stop seeding `settings.OutputModule` from defaults in `defaultsToWire` (or explicitly leave `Request.OutputMod = ""` for default resolution); fix stale comment at `:193-197`; add comment that `SET OUTPUT_MODULE` never changes the sink. Keep `WireSettings.OutputModule` field for compatibility as reserved explicit pin (empty normally). |
| `internal/dispatch/{dispatch.go,triple.go,arbiter*.go}` | Add `Defaults.EngineOutputModules map[string]string` (or a `SinkRouter` interface), candidate resolution + sticky map, `PrewarmSinkForEngine`/route-aware prewarm, fallback loop in `acquireLease`, constructor validation of overrides, fallback metric. Keep `PrewarmSink(module, pcm)` and explicit `Request.OutputMod` behavior for tests/internals. |
| `cmd/voicegod/lint.go` | Report unknown/auto engine overrides; report `auto` resolution candidates at INFO; do not probe audio in `-lint` (schema/name checks only). |
| Docs/configs | `docs/CONFIG.md` sink precedence + `auto`; fix `configs/release/voicego.toml:149-153`, `docs/DEPLOYMENT.md:573-575`, `docs/INSTALL.md:400-402`; `docs/SPEC_V2.md` amendment note (engine `output_module` now wired for v2.3, D6 single-handle-per-module still holds — one arbiter/handle per module, multiple modules allowed). |

### 1.3 Native PipeWire sink (`plugins/output/pipewire`)

#### Package layout and build tags

Mirror `plugins/output/jack2` (single-use `pkg/api/sink.Plugin` adapter over an internal writer/backend, tag-selected CGO vs pure-Go stub):

| File | Role |
|---|---|
| `pipewire.go` | `const sinkName = "pipewire"`, internal `Plugin`, `NewAPIPlugin(logger)`. |
| `apisink.go` | `APIPlugin` implementing `Plugin`, `Probe`, `Diagnostics`, `EventSource`, `PauseController`; lifecycle mutex; `convScratch`; retains post-Close underruns; `Events()` channel (cap 1, created before Open, closed once by Close). |
| `config.go` | Typed `extraConfig` + strict parser (`pluginutil.Read*`), defaults, range validation. |
| `writer.go` | Single-owner Go writer: Variant-C resample (libsamplerate real / Go linear stub, same rate re-arm model as JACK), mono→stereo fan-out, device format encode (`f32le`/`s16le`), SPSC ring push/backpressure, stream-start prefill silence, Drain barrier, Cancel ordering, Pause/Resume gate commands. |
| `backend.go` | Narrow `pipewireHandle` interface (like `jackHandle`): `writePCM`, `writeSpace`, `readSpace`, `periodSleep`, `setActive`, `setPaused`, `prefillSilence`, `readUnderruns`, `achieved`, `deviceStatus`, `resetSampleRate`, `probe`, `close`. |
| `backend_pipewire.go` | `//go:build pipewire_real`: CGO + C helpers. **dlopen** `libpipewire-0.3.so.0` via a resolved function table; compile with `#cgo pkg-config: libpipewire-0.3` for include paths only (no `-lpipewire`; add `-ldl`). |
| `backend_stub.go` | `//go:build !pipewire_real`: pure-Go simulated PipeWire stream/ring (same model as JACK stub), `Probe` returns `ErrUnavailable`, test hooks to inject device events/underruns. |
| `errors.go` | Sentinel errors (open failed, library unavailable, format mismatch, closed, drain timeout). |
| Tests | `config_test.go`, `apisink_test.go`, `pause_test.go`, `events_test.go`, `diagnostics_test.go`, `backend_stub_test.go`, `headless_real_test.go` (real tag, injected fake handle / C RT hook, no daemon), `live_real_test.go` (opt-in live dummy PipeWire, `VOICEGO_PIPEWIRE_REAL_LIVE=1`). |

Build tags: add `pipewire_real` to `Makefile` `VOICEGOD_TAGS`/`REAL_TAGS`, `scripts/build_release.sh`, `scripts/build_verify_ldd.sh`, `scripts/check_native_prereqs.sh` (new `pipewire` probe: `pkg-config --exists libpipewire-0.3`), `scripts/verify_ldd.sh` (voicegod still must link no TTS; with dlopen it must **not** acquire a hard DT_NEEDED on `libpipewire`), `scripts/run_real_headless_tests.sh` (add `-tags pipewire_real ./plugins/output/pipewire`). Register in `internal/sink/factory/factory.go` (`case "pipewire"`, `Names()` add `"pipewire"`).

#### Configuration keys (`pipewire.toml`, sink `name = "pipewire"`)

Every key optional except `name`:

| Key | Type / default | Validation | Meaning |
|---|---|---|---|
| `name` | string `"pipewire"` | must be `"pipewire"` | sink id |
| `target` | string `""` | trimmed; empty = WirePlumber/PipeWire default sink; non-empty passed as PipeWire target object (node name or id/serial string) | select output node |
| `rate` | int `48000` | 8000..192000 (0 = default) | device/open rate; engine per-utterance rates are resampled to it (Variant C) |
| `format` | `"f32le"` | `"f32le"` or `"s16le"` (case-insensitive) | device stream sample format (stereo) |
| `latency_ms` | int `20` | 1..1000 | requested graph latency; converted to `node.latency` frames = `rate*latency_ms/1000` (PipeWire may snap to quantum) |
| `ring_periods` | int `8` | >= 2 | ringbuffer size in `latency_ms` periods; backpressure/cancel tail trade-off (same rationale as JACK) |
| `max_chunk_frames` | int `65536` | > 0 | pre-sized SRC/interleave scratch cap (mono input frames) |
| `drain_fudge_ms` | int `20` | >= 0 | extra tail wait after ring read-space reaches 0 |
| `drain_timeout_ms` | int `0` | >= 0 (0 = derive utteranceDur*2+2s) | Drain deadline override |
| `client_name` | string `"voicego"` | non-empty | `node.name`/media name base |

Unknown keys are ignored by the sink schema like ALSA/JACK (the output config is opaque to root config). Invalid typed values fail `Open` (and `Probe` does not parse); `-lint` does not open sinks, so document that sink config errors surface on prewarm/Open (same as ALSA/JACK).

#### Stream / RT / CGO contract

- **dlopen rationale:** `voicegod` must start and degrade to ALSA when `libpipewire-0.3` is not installed (owner requirement; also keeps `voicegod` runnable on non-PipeWire Debian/Arch installs without a hard runtime dependency). Compile-time needs headers only (`libpipewire-0.3-dev`), runtime loads `libpipewire-0.3.so.0` (`RTLD_NOW|RTLD_LOCAL`) and resolves the small function table used: `pw_init`, `pw_deinit`, `pw_main_loop_new/destroy/run/quit`, `pw_context_new/destroy`, `pw_context_connect`, `pw_stream_new`, `pw_stream_destroy`, `pw_stream_connect`, `pw_stream_get_state`, `pw_stream_trigger_process` (if needed), `pw_stream_get_name`/`pw_stream_get_node_id`. Missing library/symbol → `ErrUnavailable` (Probe/Open). If the team prefers direct linking, the only change is `#cgo LDFLAGS: -lpipewire-0.3` + hard package dependency; fallback then covers only daemon/target unavailable, **not** a missing library — not recommended.
- **Properties / connect:** `pw_stream_new(context, client_name, props)` with `PW_KEY_MEDIA_TYPE="Audio"`, `PW_KEY_MEDIA_CATEGORY="Playback"`, `PW_KEY_MEDIA_ROLE="Accessibility"` (or "Communication"), `PW_KEY_APP_NAME="voicego"`, `PW_KEY_NODE_NAME=client_name`, `PW_KEY_NODE_LATENCY="<frames>/<rate>"`, optional `PW_KEY_TARGET_OBJECT=target` (and legacy `PW_KEY_NODE_TARGET` if headers are old — verify at implementation against PipeWire 0.3.48 headers from Ubuntu 22.04 and 1.6 headers from Arch). Connect `pw_stream_connect(stream, PW_DIRECTION_OUTPUT, PW_ID_ANY, PW_STREAM_FLAG_AUTOCONNECT | PW_STREAM_FLAG_RT_PROCESS | PW_STREAM_FLAG_MAP_BUFFERS, params, n_params)` with mono/stereo? **Stereo output** (`SPA_AUDIO_FORMAT_F32_LE` default or `S16_LE`, channels 2, configured rate); engine input is mono S16LE/F32LE and is resampled/expanded in the Go writer, matching JACK. `PW_STREAM_FLAG_AUTOCONNECT` selects the WirePlumber default sink when `target` is empty; setting `PW_KEY_TARGET_OBJECT` directs to a specific node.
- **Format negotiation:** implement `param_changed`; accept the requested format/rate; update an atomic `negotiated_rate`/format fields. If PipeWire negotiates a different rate/format than requested (or changes it), record `AchievedParams` from the negotiated values and emit `EventDeviceReset` with `SampleRate` (handle marked broken for reopen). Open completes once the stream reaches `PW_STREAM_STATE_PAUSED`/`STREAMING` (or errors); it must fail within the arbiter's `sink_open_timeout_ms` (context cancels / timed open; destroy stream on failure).
- **RT process callback (C only, no Go, no alloc/syscall/log):** dequeue a `pw_buffer`, for each `spa_data` (stereo interleaved) copy frames from the ringbuffer; if the ring has insufficient frames: while `active==1 && paused==0` fill missing frames with zero and atomically increment `underruns`; while `paused==1` zero output and **do not** read/advance the ring or count underruns (ADR-0008 sample-exact resume); while `active==0` discard residual via read-pointer-only advance (SPSC-legal, no underrun) and zero output. Update `chunk->size`, queue the buffer (via `pw_stream_queue_buffer` or zero-size/frames handling per PipeWire playback API), return. No counter of cumulative consumed frames is needed; Drain polls ring `read_space` (same JACK_RT_BUG avoidance).
- **Ringbuffer:** custom lock-free SPSC C ring (`atomic_size_t` head/tail, power-of-two capacity), sized from `latency_ms * rate/1000 * ring_periods * stereo_bytes_per_sample` (min 2 periods), allocated once at Open. Go writer is sole producer; PipeWire RT thread is sole consumer. Never reset pointers from Go while active.
- **Threads:** Go writer goroutine (single owner of Write/Drain/Cancel/Close) + PipeWire main-loop thread (created in C backend, runs `pw_main_loop_run`, exits on `pw_main_loop_quit`) + PipeWire graph RT thread (process callback) + one Go monitor goroutine (polls device-status atomics, drains underruns, emits `EventSource` events). Only the monitor sends on the events channel; it stops before Close closes the channel. `pw_stream_*` calls outside the loop use `pw_loop_invoke`/sync or are made from the loop thread via an inbox as needed; verify exact thread-safety of each call during implementation.
- **PauseController:** `Pause` sets the C atomic `paused=1` (sync; no stream deactivate) and returns nil; `Resume` clears it. Idempotent; no-op on idle/already paused; `Cancel` clears paused and discards; `Drain` resumes first. Mirrors JACK/ADR-0008 semantics; does not count paused silence as underrun.
- **Diagnostics:** `Underruns()` returns the C `atomic_uint64_t` counter; safe concurrent, allocation-free; APIPlugin stores final value before clearing the handle so post-Close reads work (same as ALSA/JACK).
- **EventSource:** stream state callback sets atomic flags only; monitor converts to `EventDeviceLost` (`PW_STREAM_STATE_ERROR`, server disconnect, `UNCONNECTED` after successful connect) or `EventDeviceReset` (format/rate change) with `SampleRate`; channel cap 1 coalesces. Consumer (arbiter) marks handle broken, reopens; `Probe`/fallback behavior follows §1.2.
- **Close:** idempotent; set closing, quit loop, wait loop thread exit, destroy stream/context/main-loop, `pw_deinit`, free ring, stop monitor, close events channel once, release dlopen handle (process-wide cached handle may stay for lifetime; ref-count or process-static with `runtime.SetFinalizer` not needed). Bounded target <= 500 ms (arbiter close wait); if PipeWire teardown hangs, the arbiter wedge timer contains it; document residual risk and test with a fake blocked close.
- **Variant C / PCM contract:** accepts mono S16LE/F32LE chunks with frame alignment (`internal/sink.NormalizeMonoPCM`/`ValidateMonoChunk`); `SupportsStreamConfigurable() == true`; per-utterance input rate retunes resampler before first Write; F32LE input normalized to S16LE then SRC to device rate, then encoded to configured device format (`f32le` default: float; `s16le`: int16 with same conversion rules); stereo fan-out duplicates mono to L+R. Empty chunk (event marker) is a no-op.
- **Info:** `Name: "pipewire"`, `Caps{StreamConfigurable: true, EventSource: true, Pausable: true}`, `Achieved`: `SampleRate` (negotiated/requested), `Channels: 2`, `PeriodFrames` = `latency_ms*rate/1000` (or negotiated quantum), `BufferFrames` = period*ring_periods, `BackendResample: false`.
- **First-chunk latency:** request `PW_KEY_NODE_LATENCY` from `latency_ms` (default 20 ms; a smaller 10 ms can be tested against the 50 ms first-chunk target); prewarm opens the stream before first SPEAK. PipeWire graph quantum is a floor; benchmark and document achieved latency.

#### Packaging dependencies

- **Debian/Ubuntu build:** add `libpipewire-0.3-dev` to release/CI native prerequisites; build `voicegod -tags alsa_real,jack_real,pipewire_real`. Runtime `packaging/deb/DEBIAN/control.in`: add `Recommends: libpipewire-0.3-0t64 | libpipewire-0.3-0, pipewire, wireplumber` (not a hard `Depends` with dlopen; add `pipewire` optional). Update `Description`/`docs/INSTALL.md` sink section.
- **Tarball:** no bundled libpipewire; document distro package requirement; `install.sh` already copies configs recursively (add `configs/release/outputs/pipewire.toml`), systemd unit `After=pipewire.service wireplumber.service` already present; consider `Wants=` not added in v2.3 (optional).
- **Arch:** `optdepends=('libpipewire: native PipeWire output sink (dlopen)' 'pipewire' 'wireplumber')`; see §3.
- **Configs:** add `configs/outputs/pipewire.toml`, `configs/release/outputs/pipewire.toml`; add `[[include.output]] path = ".../pipewire.toml"` to release config when switching default to `auto` (recommended; existing user configs upgraded via conffiles keep their existing default because the packaged file is preserved as `.pacnew`/deb conffile unless accepted). New installs: `[defaults].output_module = "auto"` with both `pipewire.toml` and `alsa.toml` loaded; `alsa-pipewire.toml` remains an alternative to `alsa.toml` (same sink name).
- **Docs:** `docs/CONFIG.md` (pipewire keys, auto/fallback, precedence), `docs/DEPLOYMENT.md` §4 audio, `docs/INSTALL.md` audio, `docs/LISTENING.md`, `configs/release/voicego.toml` comments.

#### Test strategy and CI feasibility

1. **Stub unit tests (default build, `make test`/`race`):** config parsing/ranges, factory registration, Info/Caps, mono S16/F32 + rate changes, SRC re-arm and flush, `Write` backpressure/ctx cancel, `Drain` barrier, `Cancel` residual discard, `Pause`/`Resume` gate (no underrun while paused), underrun diagnostics, injected device events, Close idempotency/post-Close reads, `Probe` returns `ErrUnavailable`, auto fallback logic in dispatch with fake sinks (probe order, sticky switch, explicit no-fallback, all-fail error, prewarm chain).
2. **Real-tag headless (`-tags pipewire_real`, no daemon):** compile + link/dlopen table, C RT render/ring gate tested via a pure-C hook (like JACK's `ctest_hooks_real.go` ctest) with synthetic buffers; Go tests inject a fake handle to exercise pause/drain/cancel/events/underruns; dlopen-failure test via injectable loader (or env override to a missing soname) proving `Probe`/`Open` return `ErrUnavailable`. Add to `make real-headless-tests` and `scripts/run_real_headless_tests.sh`.
3. **Live PipeWire (`/live-test` only, never the owner's session):** private `XDG_RUNTIME_DIR` under `/tmp/user/1000/...`, launch a private `pipewire` (+ `wireplumber` or `pw-cli` null sink; no hardware required) with a default null audio sink node, run an isolated test daemon with a short SPEAK through the `pipewire` sink, assert stream connects to the default sink, audio consumed, pause stops consumption, Close clean, underruns 0, and `auto` falls back to ALSA when the private PipeWire is stopped. Feasible headless via PipeWire's `support.null-audio-sink` adapter; CI job can be added as a separate optional/non-blocking job first (`10` consecutive green runs before making it required); keep `make gate` independent of live audio.
4. **Fallback tests:** explicit `output_module="pipewire"` with stub/unavailable returns sink error; `output_module="auto"` with `pipewire.toml`+`alsa.toml` picks ALSA when pipewire probe/open fails; sticky switching and metrics.

#### Effort / risks / deferred

- **Effort:** ~5–7 engineer-days total in parallel: c-cpp-engineer ~3–4 d (CGO dlopen backend, RT ring/callback, real-tag tests); go-engineer ~1–2 d (adapter/writer reuse, routing/precedence/config/validation/tests/docs); linux-platform-engineer ~0.5–1 d (packaging/systemd/PipeWire live environment).
- **Risks:** PipeWire API/property differences between Ubuntu 22.04 build headers (0.3.48) and current 1.6 runtime; dlopen symbol availability; RT callback vs Go thread teardown/Close latency; Drain accuracy (queued PipeWire buffers vs ring empty); default-sink readiness in systemd user session (ordering only; fallback covers missing daemon, no re-probe until restart); ALSA fallback device may be busy/absent; duplicate writer logic with JACK (mitigate by extracting shared pure helper only if small).
- **Deferred:** `auto` re-probe on SIGHUP/periodic timer; configurable auto order; per-request wire sink selection (`X-SINK`/`SET SINK`); PipeWire target hot-switch on default-sink change; per-module underrun labels; direct-link build option; PipeWire JACK-bridge routing; multiple simultaneous PipeWire streams per process; `pipewire` sink in `make install` default if dev headers missing (still required for release).

---

## 2. P2 — Metrics/Prometheus server, pprof reliability, logging review

### 2.1 pprof "sometimes does not start when enabled" — root causes

Inspected `cmd/voicegod/main.go:275-733`, `internal/config/{load.go,validate.go}`, `internal/config/types.go:368-405`, Go stdlib `net/dial.go:895-923`.

Likely causes, in order of probability:

1. **Silent non-fatal bind failure + misleading log (main cause).** At `main.go:561-578`, the pprof goroutine calls `logger.Info("voicegod: pprof listening")` **before** `httpSrv.ListenAndServe()` actually binds. `ListenAndServe` resolves/binds inside the goroutine; on failure (port `6060` already held by an older instance, a test daemon, or another app; invalid address syntax; permission) the code only logs `WARN "voicegod: pprof server" err=...` and keeps running. No readiness signal, no error return, no retry. The operator sees "listening" then no listener — exactly an intermittent "sometimes does not start" symptom depending on port occupancy.
2. **Late start / never reached on boot failure or `-lint`.** The pprof block sits at `main.go:561` after `config.Load`/`Validate` (`:290-322`), socket activation (`:329`), `supervisor.New` + `supervisor.Boot` (`:357-371`, eager engine handshakes/warmup can take seconds to tens of seconds), TLS manager (`:459-475`), `server.New` (`:485`), and TLS watcher start (`:508-517`). Any earlier error or slow engine boot means pprof is not reachable yet (or never); `-lint` returns at `:247-254` before pprof. A probe issued right after process start can fail even though the config enables it.
3. **`pprof_addr` is neither env-expanded nor validated.** `config.Load` (`internal/config/load.go:82-109`) expands only socket/include/mTLS/plugin/engine-config paths, not `Server.PprofAddr`. `config.Validate` (`validate.go:442-457`) never checks `PprofAddr`. So `$VAR` stays literal, URL forms / bare ports / bad ports fail only inside the goroutine (cause 1), and `localhost:6060` or `:6060` have surprising bindings:
   - Go `Listen` picks `addrs.first(isIPv4)` (`net/dial.go:906` and `ipsock.go:100-107`): `localhost` binds an IPv4 address if one exists, otherwise an IPv6 address (e.g. `[::1]` in a container or IPv6-only resolver). A probe to `127.0.0.1:6060` then gets connection refused while the listener exists on `[::1]` (or vice versa with `localhost` probing).
   - An empty host (`:6060`) is the wildcard address (all interfaces), not loopback — contrary to the desired default-loopback policy.
4. **No validation/startup test or probe.** Existing `cmd/voicegod/metrics_wiring_test.go` tests `newDebugMux` only; no test binds a real address, checks bind conflict behavior, or probes startup actual address. `SPEC.md:277` documents default `127.0.0.1:6060` while the shipped config sets `pprof_addr = ""` — expectation mismatch.
5. **Log-level / observability:** if `log_level = "warn"`, the "pprof listening" INFO line is suppressed; only a WARN appears on failure. With `warn` there is no positive confirmation of the actual bound address.

### 2.2 Fix contract — shared endpoint startup

Add a small, testable package `internal/obshttp` (or `internal/adminhttp`):
```go
type Options struct {
    Name         string        // "pprof" | "metrics"
    Addr         string        // normalized host:port (or host:0)
    Handler      http.Handler
    ReadTimeout  time.Duration // default 5s
    WriteTimeout time.Duration // default 10s (0 for pprof: profile requests can run seconds)
    IdleTimeout  time.Duration // default 30s
    Logger       *slog.Logger
}
// Start binds SYNCHRONOUSLY (net.ListenConfig{}.Listen), logs the actual
// listener address at INFO, starts Serve in a panic-recovered goroutine, and
// returns an *Endpoint. A bind error is returned synchronously.
func Start(ctx context.Context, opt Options) (*Endpoint, error)
func (e *Endpoint) Addr() string        // actual bound address (supports :0)
func (e *Endpoint) Shutdown(ctx context.Context) error // graceful, idempotent
```
- **Address parsing** (`internal/config` helper, used by Load/Validate and main; both fields env-expanded in `Load`):
  - trim whitespace; empty = disabled (never passed to `Start`);
  - require `host:port` or `:port` (`net.SplitHostPort`); reject scheme/path/whitespace/missing port; port must be 0..65535 (`0` allowed for tests, actual port logged);
  - empty host and `localhost` normalize to `127.0.0.1` (**loopback by default**);
  - IP literals allowed; IPv6 requires `[addr]:port`; non-loopback IP literals (`0.0.0.0`, `::`, LAN IP) are allowed but log one WARN `endpoint exposed beyond loopback` at startup; hostnames other than `localhost` are rejected (avoids resolver ambiguity);
  - `Validate` reports field errors: `server.pprof_addr: ...`, `server.metrics_addr: ...`; `--lint` validates syntax but does not bind.
- **Startup ordering (fixes late-start):** after `config.Validate` and socket-activation claim, create `metricsReg`, construct and **pre-bind/start** the metrics endpoint (needs only registry) and the pprof endpoint (needs pprof handlers + wedge provider) **before** `supervisor.Boot`/engine spawning. The `/debug/wedge` handler reads a nil-safe `atomic.Pointer` provider set once the dispatcher exists (returns `503 not ready` before that). Log actual bound addresses at INFO (`msg="voicegod: pprof listening" addr=<actual>` and same for metrics) only after a successful bind. This makes pprof/probes available during slow engine boot.
- **Bind failure policy:** for an explicitly non-empty `pprof_addr` or `metrics_addr`, a bind error is **fatal to startup** (returned from `run` with field + normalized addr + cause; all already-started endpoints closed). Rationale: "enabled" must mean "listening or daemon exits loudly"; silent degradation is the reported bug. Trade-off: a port conflict now stops speech until fixed; the default remains disabled and operators choose distinct loopback ports. (Alternative: degrade with ERROR and a watchdog/status metric; rejected for v2.3 because it would preserve the silent-failure class. Note as an open decision if owner prefers availability over strictness.)
- **HTTP server settings:** `ReadHeaderTimeout: 5s`, `ReadTimeout: 5s`, `IdleTimeout: 30s`, `MaxHeaderBytes: 16 KiB`; metrics `WriteTimeout: 10s`; pprof `WriteTimeout: 0` (profiles can exceed 10s) bounded by client/context. Serve goroutine error after successful start: log ERROR with name/addr/err; no automatic restart (listener is already bound; failures are extreme).
- **Shutdown:** both endpoints registered in `shutdownActions.stopAux` (bounded by existing grace context), `Shutdown(ctx)` with a short per-endpoint timeout; also close listeners on early startup-error returns via defer. Errors logged as WARN, joined into aux errors as today.
- **CLI overrides (optional, satisfies "enabled by flag"):** add `-metrics-addr` and `-pprof-addr` flags; non-empty flag value overrides the config field (`""` = use config). Document in `docs/CONFIG.md`/`--help`. Config keys remain the primary interface.
- **Compatibility:** `[server].pprof_addr` keeps its meaning and its mux (`/debug/pprof/*`, `/debug/wedge`); keep `/metrics` mounted there as a documented deprecated alias using the same cached handler. New `[server].metrics_addr` (default `""`) enables the dedicated server.

### 2.3 Metrics endpoint contract

- **Path/methods:** exact `/metrics`; `GET` 200 body, `HEAD` 200 headers only, other methods `405` with `Allow: GET, HEAD`; any other path `404`. No `/debug/pprof`, no `/debug/wedge`, no `/healthz` on `metrics_addr`. Response `Content-Type: text/plain; version=0.0.4; charset=utf-8` (existing `internal/metrics/prometheus.go`), no gzip in v2.3 (deferred; payload ~10–20 KB).
- **Enabling:** default disabled (`metrics_addr = ""`); enabled by non-empty config key or CLI flag. Only one `metrics_addr` listener; loopback plan as above.
- **Scrape concurrency / non-blocking:** HTTP server may serve concurrent requests; handler returns an immutable cached `[]byte` with no registry access on a cache hit (zero allocations beyond net/http). Cache refresh is single-flight; concurrent scrapes never wait on a refresh when an old copy exists. Set a small handler concurrency guard (e.g. reject with 503 only if > 16 simultaneous handlers, never expected) if desired; not needed with cache.
- **No persistence/snapshots/history:** the handler renders only current registry state; no time-series storage, no history buffers, no background snapshot goroutines. The existing periodic `metrics_interval` INFO log reporter (`cmd/voicegod/main.go:596`, `internal/metrics/reporter.go`) remains unchanged and separate; it is not part of the HTTP server.
- **Short cache (`metrics.ExpositionCache`):**
  - Config `[server].metrics_cache_ms` int, default `1000`; `0` disables caching (render per scrape, still single-flight); valid range 0..60000; negative rejected. Prometheus scrape intervals are typically >= 1s; default 1s staleness is far below scrape interval and counters stay monotonic. Document that TTL should be shorter than the scrape interval.
  - Implementation: `type cacheEntry struct { created time.Time; body []byte; contentType string }` held in `atomic.Pointer[cacheEntry]`; `refresh` guarded by an atomic bool or mutex; `Render(ctx) (body []byte, err error)`:
    1. load entry; if entry != nil and `now-entry.created < ttl` → return entry.body (no locks/alloc);
    2. attempt single-flight refresh (CAS); winner renders `Registry.WritePrometheus` into a new buffer (allocates off the audio path), stores new entry atomically, returns it;
    3. losers: if an entry exists → return it immediately (stale-while-revalidate, bounded by ttl + render time); if no entry yet (first scrape) → wait for the in-flight refresh or render inline once under a mutex, honoring request ctx.
  - Render cost: `Registry.Snapshot()` briefly locks `engineMu`/`sinkDeviceLossMu` (cold-path metrics maps, never audio/dispatch/queue hot paths; all hot counters are atomics), then builds the text body with `fmt.Fprintf` into a `strings.Builder`. At most one render per TTL avoids per-scrape allocations/locks; no background timer, no history.
  - HEAD path returns headers (Content-Type; optionally Content-Length from cached entry if present) without body; may trigger refresh or not (prefer no refresh for HEAD? standard exporter gathers; choose refresh-on-stale only for GET, HEAD returns current cached length or omits Content-Length).
  - Tests: `BenchmarkMetricsCachedScrape` asserts 0 allocs/op on cached path (handler-level `AllocsPerRun`), single-flight concurrency with a gated registry/blocked render, TTL expiry + stale-while-revalidate, cache=0 path, ctx cancellation of waiting first scrape.

### 2.4 Metrics catalog

Existing `internal/metrics` already exports (see `DESIGN_OBSERVABILITY.md` §3): sessions, requests (accepted/completed/cancelled/failed by bounded class), engine state/crashes/restarts/dead/exclusions/kill-abandoned/backoff, sink opens/prewarm/underruns/residual-cancels/stuck/device-loss, preemptions, audio bytes, queue depth/rejections, and 7 latency histograms with fixed buckets + `_sum`/`_count`. Keep all names/shapes compatible.

Additions (all cheap, bounded cardinality, nil-safe, captured in `Snapshot` under the cache):
- **Build info:** `voicegod_build_info{version="<server.Version>",go_version="<runtime.Version()>",goos="...",goarch="..."} 1` — set once at registry construction (or injected version), no per-scrape work. Optional `vcs_revision`/`vcs_modified` labels from `debug.ReadBuildInfo` (static).
- **Runtime:** `voicegod_go_goroutines` gauge (`runtime.NumGoroutine()`), `voicegod_go_memstats_heap_alloc_bytes` gauge, `voicegod_go_gc_cycles_total` counter via a small `runtime/metrics.Read` of 2–3 fixed descriptors (no `runtime.ReadMemStats` STW; sample at render/cache-refresh only, not hot path). Optional `voicegod_process_resident_memory_bytes` from `/proc/self/statm` at refresh (cheap; document Linux-only).
- **Pause:** `voicegod_pause_active` gauge (number of clients whose dispatch pause gate is currently true), `voicegod_pause_total{action="pause"|"resume"}` counter (successful state transitions only). Wire in `internal/dispatch` (`PauseClient`/`ResumeClient`/cancel/STOP clear paths, where `clientPause.set` already detects transitions; update an atomic gauge + counter) and optionally server-level PAUSE/RESUME commands (`internal/server/session.go:1203-1211`). Keep no per-client labels.
- **Engine/sink/queue/latency/errors/underruns:** existing metrics satisfy the catalog; add no new label dimensions (no client/msg/utterance IDs). Existing global `voicegod_sink_underruns_total` covers PipeWire via `Diagnostics`. `auto` fallback adds `voicegod_sink_fallbacks_total{from,to}` (§1.2) — bounded by loaded sink names.
- Do not duplicate `/metrics` names in log snapshot fields unless documented; `Snapshot` additions appear in both log (optional) and Prometheus. Keep `DESIGN_OBSERVABILITY.md` updated with a new §"Dedicated endpoint/cache/catalog additions".

### 2.5 Logging review scope

- **Format knob:** add `[server].log_format = "text" | "json"` (default `"text"`; validated in `config.Validate`/Load; env? none). `main.go:310-312` selects `slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: ...})` when `"json"`. Pre-config provisional logger stays text (startup config errors readable); document. Unknown level currently silently fails to Info (`parseLogLevel:1321-1331`); leave behavior or add validation — recommend validating `log_level` enum only if owner accepts a config-compat change (flag as open).
- **Noisy repeated debug suppression:** add `internal/loglimit` with a bounded `Limiter` (per-key timestamp/count, max 256 keys, mutex protected only on debug calls, no allocation when `!logger.Enabled(ctx, slog.LevelDebug)`):
  - `Debug(key, msg, attrs...)`: emit first occurrence per key per interval (e.g. 60s), then suppress and count; on next allowed occurrence emit `suppressed=<n>` field; final count can be included in shutdown snapshot or log line.
  - Apply to repeated per-request/noisy sites identified in the live observation (`docs/reports/2026-12-19-perfengineer-live-observation.md` §3.7): catalog fallback debug lines `internal/server/session.go:1896-1974` (1,452 identical lines), `session: cmd` (`:399`), maybe `SPEAK resolved` (`:1998`) — keep breadcrumbs but ensure debug volume bounded; `internal/plugin` discovery/state transitions are low-rate.
- **Sensitive data:** `session: cmd` logs the full raw SSIP line at Debug (`session.go:399`), including `SPEAK` speech text (personal/accessibility content) and client names. Redact: log verb/command kind and `text_len` (never raw text); optionally add env `VOICEGO_LOG_SPEECH_TEXT=1` for explicit opt-in (off by default). Never log raw PCM/buffers, TLS private keys/PEM, or config secrets (none currently). Plugin error strings are already truncated to ≤1024 bytes (`docs/PLUGIN_SDK.md`); keep. mTLS session bind Info (`session.go:288`) logs `cert_id`, `display_name`, `audit_serial` — identity metadata, not secrets; keep for audit, document.
- **No rotation invention:** keep stderr → journald; do not add file logging/logrotate/size caps/rotation. Document in `docs/INSTALL.md`/`contrib/systemd/README.md` that journald owns rotation/persistence (`Storage=persistent` if needed). No log file path config.
- **Logging tests:** JSON handler output stable one-line per record; limiter first/suppressed/summary behavior, bounded keys, concurrency/race; redaction test ensures SPEAK text absent from debug log; config validate log_format.

### 2.6 P2 tests/acceptance, effort, risks

- **Tests:** config parse/validate/env expansion/address normalization (loopback, `localhost`, `:port`, IPv6, invalid, non-loopback warning); `obshttp.Start` pre-bind + actual addr + bind-conflict error; pprof/metrics early start (trigger before engine boot / with slow boot fake) and HTTP probes; `/metrics` path/methods/content-type/cache; cache single-flight/stale/zero-alloc; new catalog metrics ordered output; graceful shutdown; live test with isolated test daemon (`scripts/...`, null sink) scraping both endpoints; conflict test starting second daemon on same port fails with clear message; `--lint` accepts/rejects addresses.
- **Effort:** ~2–3 engineer-days (go-engineer) + small test/docs work.
- **Risks:** fatal bind failure policy (owner may prefer warn-and-continue for a debug port); pprof `WriteTimeout` must stay 0 for CPU profiles; cache staleness vs alerts (document TTL); runtime metric sampling cost; existing tests may assume `/metrics` only on pprof.
- **Deferred:** `/healthz`; OpenMetrics/gzip; graceful cache invalidation on shutdown; auth/TLS for bindings; per-scrape concurrency metrics; removing legacy `/metrics` alias from `pprof_addr` (v3).

---

## 3. P3 — Arch Linux packaging + GitHub Actions release build

### 3.1 Decision: binary package from the release stage inside an `archlinux` container

**Chosen:** build a binary Arch package (`voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst`) in `release.yml` from the **already-built release stage** (the tarball extracted from the `release` job artifact) inside `archlinux:base-devel` (pinned image digest) using `makepkg` as a non-root builder user. Run an install/smoke test inside the same container. Attach `.pkg.tar.zst` + `.sha256` to the GitHub Release and workflow artifacts.

Why: one canonical CGO build (Ubuntu 22.04 / glibc 2.35, the documented portability floor), consistent binaries across deb/tar/Arch, short release time, no need for Arch-specific build deps (classic `espeak` is AUR-only and conflicts with `espeak-ng`; Go toolchain/native headers would add 10–20 min and flaky AUR steps). Arch's current glibc (2.4x) and libs are >= the build floor.

**Alternative (deferred):** source build in `archlinux` container. Higher fidelity for Arch library ABIs (especially RHVoice) and no cross-distro ABI risk, but needs AUR `espeak` or dropping classic espeak, plus Go 1.26 download; run as a separate `workflow_dispatch` validation job later if smoke reveals ABI drift.

**Verified Arch package names (2026-12-20, archlinux.org / AUR API):**

| Component | Arch package / notes |
|---|---|
| libpipewire | `libpipewire` 1.6.12-1 (extra), provides `libpipewire-0.3.so=0-64`, includes `/usr/include/pipewire-0.3` headers; optional runtime dep for dlopen sink |
| PipeWire server / session manager | `pipewire` 1.6.12-1, `wireplumber` 0.5.21-1 (extra) |
| PipeWire ALSA/JACK bridges | `pipewire-alsa` 1.6.12-1, `pipewire-jack` 1.6.12-1 (provides `jack`, `libjack.so=0-64`; conflicts `jack2`) |
| ALSA | `alsa-lib` 1.2.16.1-1 (provides `libasound.so=2-64`) |
| JACK | `jack2` 1.9.22-2 (extra) provides `jack`, `libjack.so=0-64`; no package literally named `jack` |
| libsamplerate | `libsamplerate` 0.2.2-3 (provides `libsamplerate.so=0-64`) |
| espeak-ng | `espeak-ng` 1.52.0-1 (extra; provides `espeak-ng-espeak`, conflicts `espeak`) |
| classic espeak | **AUR only**: `espeak` 1:1.48.04-4; conflicts with `espeak-ng` (cannot coexist with official espeak-ng) |
| RHVoice | `rhvoice` 1.16.5-1 (extra; also 1.18.5 in extra-testing); voices/languages are separate packages: `rhvoice-language-russian`, `rhvoice-voice-irina`, `rhvoice-voice-alan`, `rhvoice-voice-slt`, etc. |
| speech-dispatcher / Orca | `speech-dispatcher` 0.12.1-3, `orca` 51.2-1 (extra) |
| piper | bundled `libsherpa-onnx-c-api.so` + `libonnxruntime.so` in `/usr/libexec/voicego/lib`; ldd shows only glibc/libstdc++/libgcc/libm/libdl/librt/pthread (covered by `glibc`/`libstdc++`/`libgcc`) |
| AUR `voicego-bin` | does not exist as of 2026-12-20 |

### 3.2 PKGBUILD contract (`packaging/arch/`)

Add `packaging/arch/PKGBUILD.in` (placeholders `@PKGVER@`, `@PKGREL@`, `@ARCH@`), `packaging/arch/voicego.install`, `packaging/arch/build_arch_pkg.sh` (container entrypoint), and `packaging/arch/aur/voicego-bin/PKGBUILD` (template).

- **Metadata:** `pkgname=voicego`; `pkgver` = version with leading `v` stripped and `-` normalized to `.` (Arch `pkgver` cannot contain hyphens/whitespace; fail clearly on unsupported characters); `pkgrel=1`; `pkgdesc="Parallel SSIP-compatible speech server"`; `arch=('x86_64')` (template supports `aarch64` if stage arch matches; current release amd64 maps to `x86_64`); `url="https://github.com/Ravino/voicego"`; `license=('AGPL-3.0-or-later')`; `options=('!strip' '!debug')` (payload is prebuilt/UPX; avoid modifying binaries). `pkgver()` not needed for binary packaging.
- **depends** (matching `/usr/bin/voicegod` and stage libs; use soname for jack to allow jack2 or pipewire-jack):
  ```
  depends=('glibc' 'alsa-lib' 'libsamplerate' 'libjack.so=0-64' 'libgcc' 'libstdc++')
  ```
  (`alsa-lib` provides libasound; `libjack.so=0-64` is provided by `jack2` and `pipewire-jack`.) If the team rejects dlopen and links libpipewire directly, add `libpipewire` / `libpipewire-0.3.so=0-64` to depends.
- **optdepends:**
  ```
  optdepends=(
    'libpipewire: native PipeWire output sink (dlopened at runtime)'
    'pipewire: PipeWire daemon for the native sink'
    'wireplumber: default-sink policy for PipeWire'
    'pipewire-alsa: ALSA-to-PipeWire bridge for the ALSA sink'
    'pipewire-jack: PipeWire JACK bridge (alternative to jack2)'
    'espeak-ng: espeak-ng engine plugin runtime (default engine)'
    'espeak: classic espeak engine plugin runtime (AUR; conflicts with espeak-ng)'
    'rhvoice: RHVoice engine plugin runtime'
    'rhvoice-language-russian: RHVoice Russian language data'
    'rhvoice-voice-irina: RHVoice default Irina voice'
    'rhvoice-voice-alan: RHVoice English voice'
    'rhvoice-voice-slt: RHVoice English voice'
    'speech-dispatcher: spd-say client for testing'
    'orca: screen reader using the SSIP socket'
  )
  ```
- **backup:** every file under `/etc/voicego` (root config, engine configs, output configs), enumerated deterministically by the generator script; pacman preserves user edits with `.pacnew`.
- **Payload/paths:** same FHS layout as `.deb`/tarball: `/usr/bin/voicegod`, `/usr/bin/voicego-plugin` (if shipped, §4), `/usr/libexec/voicego/voicego-engine-{espeak-ng,espeak,rhvoice,piper}`, `/usr/libexec/voicego/lib/libsherpa-onnx-c-api.so*` + `libonnxruntime.so*`, `/etc/voicego/{voicego.toml,engines/*.toml,outputs/*.toml}`, `/usr/lib/systemd/user/voicegod.{service,socket}`, `/usr/share/doc/voicego/{INSTALL.md,LICENSE,copyright,third-party/,orca/,plugin...}`, `/usr/share/voicego/examples/systemd/`, `/usr/share/voicego/piper-models/README`. No Arch-specific patch to the configs. `voicego.install` prints the `systemctl --user` enable instructions only and never starts/enables anything (same policy as Debian `postinst`).
- **Packaging script flow (inside container):** extract the release tarball `voicego-<ver>-linux-amd64.tar.gz` (or accept a stage directory) into a work dir; generate `PKGBUILD` from `PKGBUILD.in` with `pkgver`, backup list; `chown -R builder`; `su builder -c 'makepkg -f --nodeps --noconfirm'` (no build deps needed for `package()`; `makepkg` uses `fakeroot` from `base-devel`); copy `voicego-<ver>-<rel>-x86_64.pkg.tar.zst` to out dir; write `.sha256` and merge into `SHA256SUMS` (consistent with `packaging/build_packages.sh` behavior). Verify package with `pacman -Qip`/`bsdtar -tf` file list assertions.

### 3.3 `release.yml` job design

Add job `arch-package` to `.github/workflows/release.yml`:
- `needs: release` (waits for stage/artifact upload by the existing job; preserve its outputs for tag/version/publish). `runs-on: ubuntu-latest`, `timeout-minutes: 20`, `permissions: contents: write` (for release asset upload), `if: always() && needs.release.result == 'success'`.
- Steps:
  1. `actions/checkout@v4`; `actions/download-artifact@v4` with name `voicego-release-${{ needs.release.outputs.artifact_version }}` (add `outputs` to `release` job: `artifact_version`, `version`, `tag`, `publish`).
  2. Extract the release tarball into a scratch dir under `build/` (work tree, not `/tmp`).
  3. Run the Arch container (pin `archlinux:base-devel@sha256:...` or at minimum a tag and record digest):
     ```
     docker run --rm --network=host \
       -v "$PWD/build/arch-work:/work" -v "$PWD/build/release:/out" \
       -v "$PWD/packaging/arch:/arch:ro" \
       -e PKGVER=... -e ARCH=x86_64 \
       archlinux:base-devel@sha256:<pinned> bash /arch/build_arch_pkg.sh
     ```
     (`--network` needed for `pacman -Sy` and smoke test; no host audio/dbus/systemd; container is isolated.)
  4. Inside `build_arch_pkg.sh`: create non-root `builder` user; package with `makepkg`; **smoke test** in the same container after `pacman -Sy --noconfirm --needed alsa-lib libsamplerate jack2 espeak-ng libpipewire openbsd-netcat` (or `jack2`/`pipewire-jack` choice) and `pacman -U --noconfirm /out/voicego-*.pkg.tar.zst`:
     - assert `/usr/bin/voicegod`, all four engine plugins, piper libs, configs, units, docs exist and `pacman -Ql` shows them;
     - `voicegod -version` prints matching version;
     - `ldd /usr/bin/voicegod` links no TTS library, no hard libpipewire DT_NEEDED (with dlopen); `ldd` on engine plugins resolves `libespeak-ng.so.1` against Arch `espeak-ng`; if RHVoice installed, check too (otherwise warn-excluded);
     - `voicegod -lint -config /etc/voicego/voicego.toml` exits 0 with espeak-ng available, other missing engines warn-excluded (no config errors);
     - isolated daemon smoke with null sink: create scratch config copying packaged config, point UNIX socket to scratch dir, replace output include with a generated `name="null"` output, `output_module = "null"`, `pprof_addr`/`metrics_addr` empty; launch `voicegod -config scratch.toml` in its own process group, wait for socket/log ready (timeout), send `X-CAPABILITIES` via `nc -U` (or python) and assert a valid SSIP reply, then SIGTERM only that own process group; cleanup. Never touches a real audio device/systemd.
  5. Upload workflow artifact `voicego-arch-${{ version }}` (`*.pkg.tar.zst`, `*.sha256`); add to release SHA256SUMS (fetch existing release SHA256SUMS from artifact/out, append sorted; or upload separate sha256 as owner asked "attach .pkg.tar.zst + sha256").
  6. `if: needs.release.outputs.publish == 'true'`: `gh release upload "$TAG" build/release/voicego-*.pkg.tar.zst build/release/*.pkg.tar.zst.sha256 --clobber` (using `GH_TOKEN`/`GH_REPO`). If the release job created the release before this uploads, `upload --clobber` works; update release notes artifact list to mention Arch package (either render notes in release job with a placeholder or edit after upload via `gh release edit --notes-file`).
- Keep `workflow_dispatch` non-publish behavior: arch job still builds/uploads workflow artifact, skips release upload.
- **AUR `voicego-bin` template** (`packaging/arch/aur/voicego-bin/PKGBUILD`, not published by CI): `pkgname=voicego-bin`, `provides=('voicego')`, `conflicts=('voicego')`, same depends/optdepends, `source=("https://github.com/Ravino/voicego/releases/download/voicego-v${pkgver}/voicego-${pkgver}-linux-amd64.tar.gz")`, `sha256sums=('SKIP' or pinned per release)`, `package()` extracts tarball root and installs `usr/` → `$pkgdir/usr`, `etc/` → `$pkgdir/etc`, with `backup=()`; README instructions for updating `pkgver`/checksum; Arch `pkgver` sanitization same as above.

### 3.4 P3 tests/risks

- **Acceptance:** local container build (`docker run archlinux:base-devel` if available) or CI workflow_dispatch; `bsdtar -tf` payload equals deb/tarball layout; `pacman -Qip` metadata; install smoke passes; `release_check.sh` (deb/tar) still passes; Arch package checksum matches; no host audio/service touched. Add `packaging/arch/README.md` and docs/INSTALL Arch section.
- **Risks:** Debian-built RHVoice plugin vs Arch RHVoice ABI (Debian librhvoice5 version vs Arch 1.16.5/1.18.5) — mitigate by treating RHVoice optdepends/optional and adding a smoke `-lint` with `rhvoice` installed in the Arch container if feasible; if ABI mismatch, follow up with source-build job. Classic espeak only in AUR and conflicts with espeak-ng — document; plugin binary remains, warn-excluded. Arch rolling pacman `-Sy` inside container can pull newer packages between runs — pin image digest and record versions; `libpipewire` 1.6 vs build headers 0.3.48 verified by smoke. UPX-packed binaries in Arch may draw policy questions — alternative non-UPX Arch build is deferred; smoke must prove `voicegod -version` works after UPX (existing `release_check.sh` covers deb/tar). GitHub release job ordering race — `needs: release` + `gh release upload --clobber`; add `outputs` to `release`.
- **Effort:** ~1–1.5 engineer-days (workflow/scripts/container smoke) + docs.

---

## 4. Developer contract artifacts: `voicego-plugin` + external example in v2.3

**Decision: ship them in v2.3 release artifacts** (owner asked to actualize the developer contract with current API/protocol/plugins/SDK):

- Build `cmd/voicego-plugin` in `scripts/build_release.sh` (same Go toolchain, `-trimpath`, `-ldflags -s -w -X versionOverride`; CGO disabled if possible; no TTS/audio libs) and stage `/usr/bin/voicego-plugin` (user-facing CLI; not matched by `voicego-engine-*` discovery). Include in deb/tar/Arch; `verify_ldd`/smoke asserts it links no TTS library.
- Ship current docs in `/usr/share/doc/voicego/`: `PLUGIN_CONTRACT.md`, `PLUGIN_DEV.md`, `PLUGIN_SDK.md`, `ENGINE_CONTRACT.md`, `SPEC_V2.md` (or the relevant sections) and `examples/` source: `external-engine/` (nested module), `skeleton/`, `http_cloud/`, `examples/README.md`, under `/usr/share/doc/voicego/examples/` (and `/usr/share/voicego/examples/engine-plugin/` if consistent with existing examples layout).
- Attach a deterministic source snapshot `voicego-<artifact_version>-src.tar.gz` (`git archive --format=tar.gz --prefix=voicego-<version>/ HEAD`, tracked files only) to the GitHub Release. Reason: `voicego-plugin init --voicego <path>` and `replace voicego => <path>` need the local `voicego` module source (module path is `voicego`, not published to a proxy); the binary alone can run `check` but not build a third-party plugin. With the source tarball, external developers are self-contained offline.
- **Exact acceptance:**
  1. `make build` builds `cmd/voicego-plugin`; `scripts/plugin_contract_check.sh` remains green (import boundary, enginetest, CLI, external module offline, `voicego-plugin check` defaults + `hello.toml`).
  2. `scripts/build_release.sh` stages `/usr/bin/voicego-plugin`; `packaging/{build_packages.sh,deb/control.in,install.sh}` include it; release checks fail if missing.
  3. `packaging/build_packages.sh`/Arch generator include docs and example source; `release_check.sh` asserts installed paths and compares packaged `examples/external-engine/` against the repo copy (or checks a manifest).
  4. `release_check.sh` builds the packaged example source offline using Go + the packaged `voicego-plugin init` flow (or the repo external module) and runs the installed `voicego-plugin check` on the resulting `voicego-engine-hello` binary; `--help` works; `--config hello.toml` check passes.
  5. Docs `PLUGIN_DEV.md`/`PLUGIN_SDK.md`/`PLUGIN_CONTRACT.md` are updated for v2.3 (current protocol minor, engine plugins, `voicego-plugin` installed path, source tarball/source checkout instructions, and explicitly state sinks are in-process/not external plugins in v2.3; the additive `pkg/api/sink` `Prober`/`ErrUnavailable` is documented for internal/future sink plugins).
  6. `voicego-plugin` is not treated as an engine binary (`name` not discovered); source tarball checksum is in `SHA256SUMS` and attached to the release.

---

## 5. Implementation lanes and file-level task list (one sprint)

Parallel lanes (respecting one-build-per-agent and no shared files):

**Lane A — sink routing/config/server (go-engineer, ~2 d):**
`internal/config/{types.go,validate.go}` (EngineV2Spec.OutputModule, sink-ref validation, address parsing if P2 not done first); new `internal/sink/route` or dispatcher helper; `cmd/voicegod/main.go` route table + prewarm; `internal/server/session.go` stop seeding OutputMod/fix comment; `internal/dispatch/{dispatch.go,triple.go,arbiter_control.go}` engine override + auto chain/sticky/fallback + metric; `cmd/voicegod/lint.go`; tests (`internal/config`, `internal/dispatch`, `internal/server`, `cmd/voicegod` prewarm/auto); docs (`docs/CONFIG.md`, `docs/SPEC_V2.md`, wrong SET OUTPUT_MODULE comments). Do not touch PipeWire plugin files.

**Lane B — PipeWire sink plugin (c-cpp-engineer + go-engineer, ~4–5 d):**
`pkg/api/sink/{sink.go}` additive `ErrUnavailable`/`Prober`; `plugins/output/pipewire/*` (config, apisink, writer, backend_{pipewire,stub}, tests); `internal/sink/factory/factory.go`; `Makefile` tags/targets; `scripts/{check_native_prereqs.sh,run_real_headless_tests.sh,build_verify_ldd.sh,verify_ldd.sh,build_release.sh}`; `configs/outputs/pipewire.toml`, `configs/release/outputs/pipewire.toml`, release config include/default; packaging deps (`packaging/deb/DEBIAN/control.in` docs). Coordinate interface with Lane A only via agreed `Prober`/`ErrUnavailable` and config name; avoid editing Lane A files (except shared `configs/release/voicego.toml` assign to one owner — suggest Lane A owns root config, Lane B owns new output files).

**Lane C — observability + logging (go-engineer, ~2–3 d):**
new `internal/obshttp`; `internal/config/{types.go,load.go,validate.go}` (`metrics_addr`, `metrics_cache_ms`, `log_format`, address parsing/env expansion — coordinate with Lane A on types.go; sequence Lane A config edits first or assign both fields in one commit); `internal/metrics/{metrics.go,prometheus.go}` (`ExpositionCache`, new runtime/build/pause metrics, fallback metric); `internal/dispatch` pause gauge hooks (coordinate with Lane A `dispatch.go` — small edit after Lane A lands); `cmd/voicegod/{main.go,metrics_wiring_test.go}` early endpoints/pre-bind/fatal policy/flags/log format; `internal/loglimit`; redaction/limiter sites in `internal/server/session.go` (coordinate with Lane A); tests; `docs/CONFIG.md`, `DESIGN_OBSERVABILITY.md`, README/INSTALL logging.

**Lane D — Arch packaging + release/dev artifacts (linux-platform-engineer + go-engineer, ~1.5–2 d):**
`packaging/arch/{PKGBUILD.in,voicego.install,build_arch_pkg.sh,README.md,aur/voicego-bin/PKGBUILD}`; `.github/workflows/release.yml` (`arch-package` job + outputs); `scripts/build_release.sh` (`voicego-plugin`, source tarball, docs/examples staging); `packaging/{build_packages.sh,deb/DEBIAN/control.in,install.sh}`; `scripts/release_check.sh` (Arch optional? plugin artifacts/source tar); docs `docs/INSTALL.md`/`packaging/README.md`; `make plugin-contract` unchanged or extended.

**Lane E — tests/verification (test-engineer, after A/B/C land):** integration/race/probe tests, live PipeWire private-instance test under `/live-test`, metrics/pprof endpoint live test, release arch container smoke dry-run; `/gate` runs; no production audio paths.

Dependency order: Lane A config/type edits and Lane C config/type edits touch `internal/config/types.go` — do them sequentially or in one combined config change before parallel impl; `dispatch.go` shared by A/C — C's pause gauge hook rebases after A. Lane D can start immediately (configs/docs independent except new pipewire config paths; coordinate). SDK docs update (`tech-writer`) can run after Lane A/B/C decisions are final.

---

## 6. Metrics to validate (acceptance gates)

| Gate | Target / evidence |
|---|---|
| Sink precedence | Unit tests prove request > engine override > default; `SET OUTPUT_MODULE` changes engine only; unknown override rejected at boot/`-lint`; legacy `Engine.OutputModule` validated. |
| `auto`/fallback | With `pipewire` unavailable, auto selects/falls back to `alsa` with one WARN, sticky, `voicegod_sink_fallbacks_total{from,to}` increments; explicit `pipewire` fails with sink error; no fallback on cancel/stuck/format mismatch. |
| PipeWire sink | Stub + real-tag headless tests green in gate; live private PipeWire test passes (stream to default sink, pause/resume, drain, cancel, close, 0 underruns); `auto` fallback to ALSA when daemon stopped; `voicegod` links no libpipewire DT_NEEDED (dlopen), no TTS. |
| PipeWire latency | Prewarmed first-chunk p99 <= 50 ms (design target), report measured p50/p99 vs ALSA-pipewire path; no dropped frames/underruns in 30 s SPEAK test. |
| pprof reliability | Bind `127.0.0.1:0`: actual address logged at INFO before engine boot; HTTP GET `/debug/pprof/` 200; bind conflict makes `voicegod` exit non-zero with `server.pprof_addr` address/err; `localhost`/`:port` normalized to loopback; `--lint` rejects malformed; repeat start 20× on reused port succeeds with no stale "listening" without listener. |
| Metrics endpoint | Default disabled; `metrics_addr` serves only `/metrics` (GET/HEAD 200 0.0.4; other paths 404; other methods 405); cached scrape 0 allocs/op, stale-while-revalidate/single-flight tests; new catalog metrics present/label-bounded; scrape under SPEAK load does not change first-chunk p99 beyond noise; `/metrics` legacy alias on `pprof_addr` still works. |
| Logging | `log_format="json"` one JSON object/line; repeated debug fallback suppressed (first + count); SPEAK text absent from debug logs; no file/rotation code. |
| Arch package | Package builds in pinned `archlinux:base-devel` container; file list matches deb/tar layout; `pacman -Qip` metadata OK; container smoke (`-version`, `ldd`, `-lint`, isolated null-sink daemon + SSIP probe) passes; `.pkg.tar.zst` + `.sha256` attached; AUR template present. |
| Developer artifacts | `voicego-plugin` and docs/examples/source tarball in artifacts; packaged `voicego-plugin check` passes on external example built from packaged source; checksums listed. |
| Regression | `make gate`, `make race`, `make plugin-contract`, `make real-headless-tests`, `scripts/release_check.sh` remain green; no live audio/service touched during tests. |

---

## 7. Explicitly deferred items

- P0 bug redesign (in parallel; out of scope).
- SSIP wire verb for sink selection (`SET SINK`/`X-SINK`), per-session sink pin UI, `GET` sink reporting.
- Auto re-probe on SIGHUP/periodic timer or hot-switching PipeWire default sink; configurable auto candidate order; per-engine auto sticky reset.
- PipeWire source-build Arch job (if binary ABI smoke fails), ARM Arch package CI, AUR publication automation, package signing (`makepkg --sign`).
- Metrics: OpenMetrics negotiation/gzip/`/healthz`, scrape auth/TLS, removing `/metrics` from `pprof_addr`, per-module underrun labels, OTel tracing, TSDB/dashboards, removing periodic log snapshots (open question).
- Logging: structured log sampling beyond debug dedup, speech-text opt-in env flag (decide during implementation), log level enum validation (compat).
- Shared sink writer refactor between JACK and PipeWire (only if duplication proves risky); direct-link libpipewire build option.
- `ENGINE_CONTRACT`/SDK version bump (only if additive `Prober`/`ErrUnavailable` is considered part of a public SDK minor; engines unaffected).

---

## 8. Open decisions for orchestrator/owner

1. **Bind-failure policy for `metrics_addr`/`pprof_addr`:** recommended fatal on explicitly enabled endpoint (deterministic "enabled = listening"); alternative is WARN-and-continue with a status gauge (preserves daemon availability if port busy). Recommendation: fatal; default remains disabled.
2. **Default `output_module` in packaged new configs:** recommended `"auto"` (pipewire → alsa → …) with both `pipewire.toml` + `alsa.toml` included; alternative keep `"alsa"` to minimize v2.2 behavior change. Existing user configs are preserved by deb conffiles/pacman backup.
3. **PipeWire linking:** recommended dlopen (fallback when library absent; optdepends, `libpipewire-0.3-dev` build dep); alternative direct link (simpler CGO, hard dependency, no library-absent fallback).
4. **Legacy `/metrics` on `pprof_addr`:** recommended keep as deprecated alias for v2.3; alternative remove it now and require `metrics_addr`.
5. **Developer artifacts:** recommended ship `voicego-plugin` + docs/examples + source tarball; alternative binary CLI only (no source tarball) if artifact size/source exposure is a concern.
