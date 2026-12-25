# ADR-0010: Output sink routing: per-engine override and `auto` fallback

- **Status:** Accepted (implemented in v2.3, 2026-12-21)
- **Date:** 2026-12-21
- **Deciders:** architect (design 2026-12-20); implemented by go-engineer (config/dispatch/server/lint) with tests from test-engineer
- **Supersedes:** None
- **Related:** `docs/reports/2026-12-20-architect-v2.3-fast-features-design.md` §1.1–§1.2, §6; ADR-0001 (per-module output arbiter and leases); ADR-0006 (sink device events/diagnostics); ADR-0007 (engine plugin contract; sinks remain in-process); ADR-0008 (PAUSE/RESUME); ADR-0011 (native PipeWire sink, `ErrUnavailable`/`Prober` producer); `docs/CONFIG.md` "Sink selection and `auto` (v2.3)"; `docs/SPEC_V2.md` §5.1 (D1/D6 note); upstream speech-dispatcher `src/server/parse.c:SET OUTPUT_MODULE` / upstream `src/server/parse.c:1091-1110` (module == synthesizer).

## 0. Changelog

- 2026-12-21 — Accepted. Records v2.3 sink-selection precedence (internal request pin > effective engine `output_module` > `[defaults].output_module`), the fixed `"auto"` candidate order `pipewire -> alsa -> jack2 -> null`, additive `sink.Prober`/`sink.ErrUnavailable`, boot probing with sticky selection, request-time fallback for `"auto"` only, route-aware prewarm, validation/lint behavior, and the guarantee that SSIP `SET OUTPUT_MODULE` remains the engine selector. Supersedes the v2.2 statement that the effective sink is always `[defaults].output_module` (it was in code and docs); no SSIP wire change.
- 2026-12-21 — Implementation notes synced with the landed review fixes: `-lint` now logs auto candidates at INFO in the default CLI (`newLintLogger` at `LevelInfo`, covered by `lint_auto_test.go`), removing the stale suppression note; prewarm no-fallback also covers `ErrSinkStuck` and format mismatch (matching request-time acquisition).
- 2026-12-25 — Amendment (v2.8 debt batch): a committed SIGHUP reload now calls `ReprobeAutoSinks`, probing every auto source from the fixed `autoCandidates` order (ignoring the previous sticky choice, loaded candidates only) and atomically replacing sticky selections for the next route resolution; active leases are untouched and output endpoint files stay restart-required. Periodic timer re-probe, configurable auto order and per-engine sticky reset remain deferred. Sink underruns gained bounded `{module,kind}` series alongside the aggregate (see `DESIGN_OBSERVABILITY.md`).

## 1. Context

Before v2.3, voicegod had exactly one sink choice for every engine: `[defaults].output_module`. The audit in the design report found the thin points:

- `[[engines.engine]]` (`config.EngineV2Spec`, `internal/config/types.go:168-243`) had no `output_module` key; the legacy `config.Engine.OutputModule` applied only to superseded `[[include.speech]]` entries and was stripped/never wired. `internal/plugin.EngineSpec` (the supervisor) is deliberately sink-agnostic and did not carry it.
- `internal/server/session.go` seeded `settings.OutputModule = d.OutputModule` in `defaultsToWire` (now `:325-336`), and `Request.OutputMod` carried that value; `internal/dispatch/triple.go` fell back to the global default. A per-engine map would never have won.
- SSIP `SET OUTPUT_MODULE` is frozen D1 (upstream speech-dispatcher `OUTPUT_MODULE` identifies the synthesizer/module): it sets only the session engine (`internal/server/session.go:1297-1325`, `GET OUTPUT_MODULE` at `:1674-1675`). Some configs/comments had implied it selected a sink; this ADR keeps the SSIP semantics unchanged and fixes the routing model around the engine.
- Config validation required `[defaults].output_module` to be a loaded sink and `dispatch.New`/`Enqueue` rejected any unknown sink; there was no way to express "use the first working backend" across e.g. native PipeWire → ALSA on hosts where a sink backend is absent/unreachable, and no way to prefer one sink per engine without touching the engine plugin's own TOML (which voicegod never opens/parses, SPEC_V2 §5.2).

Requirements: per-engine sink override in the root config; a safe fixed-order `auto` mode for the packaged configuration; explicit sink names must never silently change; no new SSIP verb in v2.3; failure/cancellation/backpressure semantics must remain consistent with the output arbiter (ADR-0001) and prewarm.

## 2. Decision

### 2.1 Normative precedence (per SPEAK request)

Let `E` be the request's **effective engine** (session `engineName` after `SET OUTPUT_MODULE`, otherwise the effective default engine after the post-boot engine fallback). Sink resolution is per request with this strict precedence:

1. **Explicit request/session pin** — `dispatch.Request.OutputMod`, when non-empty. This is an internal/future field; **no SSIP verb sets it in v2.3**. `defaultsToWire` leaves `WireSettings.OutputModule` empty (the field is retained as a reserved pin), so normally this tier is empty. `Request.OutputMod` is validated against loaded sinks or `"auto"` at `Enqueue`.
2. **Engine override** — `[[engines.engine]].output_module` for `E`, when non-empty. It lives in the root config (`config.EngineV2Spec.OutputModule`, `internal/config/types.go:236-243`) because voicegod never reads the plugin's TOML (`pluginutil`/wrapper env is one-way). `EngineSpec` in `internal/plugin` is unchanged; the route map is built in `cmd/voicegod/main.go:70-84` (`engineOutputOverrides`: only enabled, non-empty entries).
3. **Global default** — `[defaults].output_module`.

The resolved value is either a loaded `[[include.output]]` sink name or the pseudo-name `"auto"`. If no module is configured, or a referenced name is not loaded, resolution returns an error (`internal/dispatch/sinkroute.go:64-94`).

- `SET OUTPUT_MODULE <engine>` changes `E` only (`internal/server/session.go:1313-1320`). A subsequent SPEAK may use a different sink solely because the newly selected engine has a different configured `output_module`. `GET OUTPUT_MODULE`, `LIST OUTPUT_MODULES`, `225`/`7xx`/`5xx` codes and wire framing are unchanged. There is no SSIP sink-selection verb in v2.3.
- The session comment/comment drift that suggested `SET OUTPUT_MODULE` updated `settings.OutputModule` is corrected; the struct comment now says it updates only `engineName` and the dispatcher resolves the sink per request (`internal/server/session.go:201-204`, `:1874-1877`, `:2038`).

### 2.2 Configuration validation and lint

- `[defaults].output_module`, every non-empty `[[engines.engine]].output_module` (**including disabled entries**, matching name validation), and every legacy non-empty `[[include.speech]].output_module` must name a loaded sink or `"auto"`. `"auto"` requires at least one loaded output. `config.ValidateSinkRef` (`internal/config/validate.go:356-382`) produces field errors `defaults.output_module`, `engines.engine[<i>].output_module`, `include.speech[<i>].output_module` with the loaded-name list; unknown names are rejected before any side effect (plugin spawn, socket bind, device open). `dispatch.New` re-validates defaults and override map entries (`internal/dispatch/dispatch.go:384-410`) and copies the map so caller mutation cannot race.
- `voicegod -lint` runs `config.Validate` (so unknown overrides fail lint) and calls `lintReportAutoOutputModules` (`cmd/voicegod/lint.go:395-427`) to compute the filtered candidate order for `defaults` and enabled engine overrides and log `voicegod --lint: output_module auto candidates` at INFO (`source`, `candidates`). Lint never probes audio or opens sinks.
  - **Implementation note (v2.3):** the CLI `lintConfig` constructs its logger via `newLintLogger` at `slog.LevelInfo` (`cmd/voicegod/lint.go:46-58`), so the INFO candidate record is visible in the default `-lint` invocation as documented in `docs/CONFIG.md`/`docs/PLUGIN_CONTRACT.md`. `cmd/voicegod/lint_auto_test.go` guards both the logger level (`newLintLogger` emits INFO) and the full lint path (source `defaults`/`engine:<name>`, fixed candidate order).
- Legacy `include.speech` configs remain parseable; their `output_module` is now validated rather than dead.

### 2.3 `"auto"` candidate order and the additive `Prober` contract

- **Fixed order:** `{"pipewire", "alsa", "jack2", "null"}`, filtered to sinks present in the loaded `[[include.output]]` set (deduplicated). Configurable order is deferred; the order reflects the desired preference (native PipeWire, direct ALSA, JACK2, silent fallback) and matches the packaged config's `output_module = "auto"` with `pipewire.toml` + `alsa.toml`.
- **Additive public contract (`pkg/api/sink/prober.go`):** `var ErrUnavailable = errors.New("sink unavailable")` and optional `type Prober interface { Probe(ctx context.Context) error }`. Neither changes the required six-method `Plugin` interface, so existing/test sinks remain valid; sinks without `Prober` are treated as available. `Probe` MUST be cheap (design target <= 250 ms), side-effect-free (no stream/device open), context-cancellable, and non-committal (nil only means Open has a reasonable chance). A backend absent from this build/host (stub, missing shared library, unreachable daemon) returns an error wrapping `ErrUnavailable`; any other non-nil error also means "not available right now". The default-build `pipewire` stub returns `ErrUnavailable` so `auto` never selects a stub; ALSA/JACK/null stubs stay available for test compatibility (their real backends return nil). This is an additive `pkg/api/sink` extension, not an engine protocol change (ADR-0007 §6).
- **Boot probe (`Dispatcher.ProbeAutoSinks`, `internal/dispatch/sinkroute.go:179-246`):** called once at startup before sink prewarm, for every auto-configured source: `"defaults"` when `[defaults].output_module == "auto"`, and `"engine:<name>"` for each **enabled** engine whose override is `"auto"`. Each candidate is probed at most once across all sources (cached result), with a per-probe timeout of 500 ms (`autoProbeTimeout`) wrapping the Prober's design target; panic in a Prober is recovered and treated as unavailable. The first available candidate becomes that source's initial sticky choice and logs one INFO `voicegod: output module auto resolved` with `source`, `selected`, `skipped` (`[{module, reason}]`). If every candidate fails, the first candidate in the filtered order is kept as the sticky choice and one WARN `voicegod: output module auto probe failed; using first candidate` is logged; **boot never fails on a transient audio outage** (Open/fallback decide at request time).
- **Request-time chain (`routeChain`, `internal/dispatch/sinkroute.go:96-128`):** for an explicit route the chain has exactly one entry; for an `"auto"` route it is the source's sticky choice (if any) followed by the remaining loaded candidates in fixed order. Sticky state is keyed by source (`"defaults"`, `"engine:<name>"`, or `"request"` for an internal request auto override), guarded by `stickyMu`. An auto route with no loaded candidates is rejected by config/`New`/`Enqueue` (`no auto candidate sink is loaded`).

### 2.4 Request-time fallback, sticky state, and no mid-utterance switch

Fallback happens only at output-lease acquisition in `tripleWorker.acquireLease` (`internal/dispatch/triple.go:1824-1904`):

- **Trigger:** only for `route.auto` chains, when the arbiter lookup or `Acquire` (sink open/lease acquisition) fails with an error that is **not** `context.Canceled`/`context.DeadlineExceeded` (also aborted immediately if the request/outer context is done), **not** `ErrSinkStuck`, and **not** a format mismatch (`errFormatMismatchInternal`/`ErrFormatMismatch`). Cancellation while waiting returns without a sink error and the caller emits `703`; a stuck sink or format mismatch is reported immediately as today rather than masked by trying the next device.
- **Per transition:** one WARN `voicegod: output module fallback` with `from`, `to`, `err`; increment `voicegod_sink_fallbacks_total{from,to}` (bounded labels: loaded sink names); append the candidate error and try the next candidate.
- **Sticky update:** on a successful `Acquire` (or prewarm open), set the route source's sticky choice to the working module so subsequent requests start there. Sticky choices do **not** auto-revert to a higher-priority candidate until process restart; there is no periodic or SIGHUP re-probe in v2.3.
- **All candidates fail:** the SPEAK receives one sink error (`metrics.ErrorSink`) whose logged error joins the candidate errors (`"<module>: <err>"`); the final failure does not claim a fallback beyond the last attempted transition. No partial audio is written because fallback occurs before a lease is granted.
- **Explicit sinks never fall back:** an explicit route has a single candidate; a failed open fails the SPEAK with the normal sink error and no fallback WARN/metric.
- **No mid-utterance fallback:** once a lease is granted, a `Write`/`Drain` failure ends that utterance as today; the next request re-resolves starting at the sticky candidate. A paused active lease still holds its module/lease (ADR-0008 §2.8).
- **Preemption/prewarm concurrency:** fallback and sticky updates use the same mutex-protected sticky map and arbiter; `ProbeAutoSinks` runs before startup prewarm. `PrewarmSinkForEngine(ctx, engine, override, pcm)` (`internal/dispatch/sinkroute.go:272-336`) tries the candidate chain, records per-attempt `sink_open`/`sink_opens_*` metrics via the arbiter, logs fallback WARNs, sets sticky on first success, stops without fallback on ctx cancellation/deadline, `ErrShutdown`, `ErrSinkStuck` or format mismatch (same rules as request-time acquisition via `prewarmFallbackForbidden`), returns immediately for explicit names, and never blocks readiness (`maybeStartSinkPrewarm` in `cmd/voicegod/main.go:210-280`; default engine format/mono gating unchanged). Cancellation/shutdown-aborted prewarm is not counted as a failed prewarm/open.

### 2.5 Wiring summary

| Area | Change |
|---|---|
| `internal/config/{types,validate}.go` | `EngineV2Spec.OutputModule`; `OutputModuleAuto = "auto"`; `ValidateSinkRef`; validate defaults/engine/legacy refs. |
| `internal/dispatch/sinkroute.go` | `AutoOutputModule`, `autoSinkOrder`, `resolveSinkRoute`, `routeChain`, `setSticky`, `ProbeAutoSinks`, `probeSink`, `recordFallback`, `OutputCandidates`, `PrewarmSinkForEngine`. |
| `internal/dispatch/{dispatch,triple}.go` | `Defaults.EngineOutputModules`; route map copy/validation; `Enqueue` override validation; `acquireLease` route-aware fallback; fallback metric hook. |
| `internal/server/session.go` | `defaultsToWire` leaves `OutputModule` empty; comments state `SET OUTPUT_MODULE` is engine-only; `Request.OutputMod` remains an internal pin. |
| `cmd/voicegod/{main,lint}.go` | `engineOutputOverrides`; dispatcher defaults; `ProbeAutoSinks` before prewarm; route-aware prewarm; lint auto candidate reporting. |
| `pkg/api/sink/prober.go` | Additive `ErrUnavailable` + `Prober`. |
| `internal/metrics` | `SinkFallback(from,to)` → `voicegod_sink_fallbacks_total{from,to}`. |
| Docs/configs | `docs/CONFIG.md` precedence/`auto`; `docs/SPEC_V2.md` D1/D6 note; `configs/release/voicego.toml` default `auto` with pipewire+alsa; `configs/voicego.toml.example` documents `auto`; fixed `SET OUTPUT_MODULE` sink-selection wording. |

## 3. Alternatives considered

- **Put the per-engine sink override in the engine plugin's own TOML.** Rejected: voicegod never opens/parses plugin configs (SPEC_V2 §5.2, ADR-0007); the host must route before the plugin is involved, and a plugin cannot configure the daemon.
- **Add an SSIP sink-selection verb (`SET SINK`/`X-SINK`) or make `SET OUTPUT_MODULE` select a sink.** Rejected for v2.3: `OUTPUT_MODULE` is the frozen D1 engine/module selector that stock clients use; changing it would break `SET OUTPUT_MODULE <engine>` and `GET OUTPUT_MODULE`. Wire sink selection is deferred.
- **Fallback for explicit sink names.** Rejected: silently sending speech to a different device when the operator named one would hide a broken configuration and violate least surprise; explicit names fail loudly.
- **Configurable `auto` candidate order or per-source order in v2.3.** Deferred: the fixed order matches the packaged config and report, avoids new schema surface, and is validated in `/live-test`; configurable order can be added additively later.
- **Fallback on any acquire/open error (including cancellation/deadline, `ErrSinkStuck`, format mismatch).** Rejected: cancellation must not be turned into an error or delayed; a stuck sink needs wedge diagnostics (ADR-0006/arbiter wedge timer), not a silent different device; a format mismatch is an engine/format contract violation (ADR-0007 §2.5) that fallback would hide.
- **Try the candidate chain on every request without sticky state.** Rejected: repeated probes/opens of failed candidates add latency and log/metric noise; sticky state avoids re-failing over a known-bad device until restart.
- **Single process-wide sticky choice.** Rejected: per-engine `"auto"` overrides and defaults must resolve independently; the source-keyed map (`defaults`, `engine:<name>`, `request`) is the minimal correct scope.
- **Choose `auto` by attempting Open at boot.** Rejected: opening a device at boot can make noise/claim hardware and is slower than Probe; boot probe is side-effect-free, and request-time/prewarm Open fallback covers the rest.
- **Re-probe on SIGHUP/periodic timer in v2.3.** Deferred: recovery of a preferred sink requires restart; avoids background audio probing and reconfiguration races with active leases.
- **Fail startup when all `auto` probes fail.** Rejected: a transient audio daemon outage must not prevent voicegod from starting and serving non-audio errors/other engines; sticky first candidate plus request-time fallback is sufficient.

## 4. Consequences

- **Invariants:**
  - Request pin > engine override > default precedence is per request; `EngineSpec` and plugin configs are untouched; `SET OUTPUT_MODULE` changes only the effective engine.
  - An explicit sink route has exactly one candidate and never silently changes device on open failure.
  - `"auto"` only ever selects loaded sinks in the fixed order; fallback is attempted only before audio is written and updates sticky only on success; a request never switches sinks mid-utterance.
  - Unknown/`"auto"`-without-output references are rejected at config validation, `-lint`, `dispatch.New`, and `Enqueue` before side effects; boot survives transient audio unavailability.
  - `pkg/api/sink` remains source-compatible: the new interface/sentinel are optional/additive and sinks without `Prober` are available.
- **Failure modes:** all auto candidates failing yields the normal sink error with joined detail; a transient boot probe failure selects the first loaded candidate and may later fall back at request time; sticky state can pin a lower-priority sink after one failure until restart (documented, deferred re-probe); an engine override affects only SPEAKs on that engine (and only after `SET OUTPUT_MODULE` switches to it); a disabled engine's override is validated but never routed; an explicit sink stub/missing library fails SPEAKs without fallback.
- **Operational:** packaged `configs/release/voicego.toml` uses `output_module = "auto"` with `pipewire.toml` + `alsa.toml`; existing user configs (deb conffiles / pacman backup `.pacnew`) keep their existing explicit choice. `voicegod -lint` error behavior for unknown refs is immediate, and the auto-candidates INFO line is emitted by the default INFO-level lint logger.
- **Deferred:** configurable auto order; SIGHUP/periodic re-probe; per-engine sticky reset; SSIP sink selection (`SET SINK`/`X-SINK`, session sink pin UI, `GET` sink reporting); PipeWire target hot-switch on default-sink change; per-module underrun labels; removing the explicit-only legacy harness paths.

## 5. Metrics / how to validate

- **Unit tests (present):**
  - `internal/config/output_module_test.go`: root parsing of `[[engines.engine]].output_module`, validation of unknown/auto/disabled overrides, defaults `auto` with/without loaded outputs, `ValidateSinkRef` messages.
  - `pkg/api/sink/prober_test.go`: `Prober` optionality/additivity, context cancellation, `ErrUnavailable` wrapping.
  - `internal/dispatch/sinkroute_test.go`: `TestSinkPrecedenceRequestEngineDefault`, `TestNewValidationOutputOverridesAndAuto`, `TestAutoProbeBootAndLogging`, `TestAutoProbeAllFailKeepsFirstCandidate`, `TestAutoProbeTreatsSinkWithoutProberAsAvailable`, `TestAutoFallbackOnOpenFailureStickyAndMetrics` (fallback WARN, metric `pipewire->alsa=1`, sticky sticks even after recovery), `TestExplicitSinkNeverFallsBack`, `TestAutoNoFallbackOnCancelDeadlineFormatMismatch`, `TestAutoAllCandidatesFailJoinsErrors`, `TestEngineOverrideAutoIndependentOfDefaults`, `TestRequestAutoOverride`, `TestPrewarmSinkForEngine*`.
  - `internal/server/output_override_test.go`: `TestDefaultsToWireLeavesOutputModuleEmpty`, `TestSession_SpeakUsesEngineSinkOverrideAndSetOutputModuleIsEngineOnly`.
  - `cmd/voicegod/prewarm_route_test.go`, `cmd/voicegod/lint_auto_test.go`: enabled/non-empty override table, prewarm candidate plan, route-aware prewarm fallback, lint accept/reject.
  - `internal/metrics/sink_fallback_test.go`: `voicegod_sink_fallbacks_total` bounded series aggregation.
- **Acceptance commands:** `make gate` (build/test/vet/fmt/plugin-contract/ctest/real-headless/systemd-units), `make race` (dispatch/server/daemon/engine/plugin), and focused `go test ./internal/config ./internal/dispatch ./internal/server ./cmd/voicegod ./internal/metrics ./pkg/api/sink`.
- **Behavioral gates:** precedence (request > engine > defaults) verified; `SET OUTPUT_MODULE` changes engine only; unknown override rejected at boot/`-lint`; with `pipewire` Prober unavailable, `auto` probes/selects `alsa` and one fallback WARN + `voicegod_sink_fallbacks_total{from="pipewire",to="alsa"}` occur; explicit `pipewire` fails with sink error and no fallback; no fallback on cancel/deadline/stuck/format mismatch; sticky update after fallback/prewarm; all-candidates-fail joined sink error.
- **Operational metrics/logs:** `voicegod_sink_fallbacks_total{from,to}`; `voicegod_sink_opens_total`/`sink_open` histogram per attempt; WARN `voicegod: output module fallback`; INFO `voicegod: output module auto resolved` / WARN first-candidate fallback at boot.
