# Roadmap — voicego post-v2

Phase 5 watchlist. Tracked items deferred from the v2 release (tagged
`voicego-phase4-pivot-complete`) plus the backlog and explicit non-goals from
the 2026-12-19 master/platform anamnesis
(`docs/reports/2026-12-19-master-anamnesis-and-plan.md`,
`docs/reports/2026-12-19-platform-anamnesis.md`). Each item has the data that
motivates it; none are blockers for v2.

Landed since the original post-v2 notes: bounded per-triple queue with aging
and scoped STOP/CANCEL (ADR-0002), per-module Output Arbiter and optional sink
device events (ADR-0001, ADR-0006), supervision hardening / systemd
integration (ADR-0003, ADR-0004), latency/bench gates and startup sink prewarm,
SSIP conformance wave G1/G8/G10/G11/G12/G14 and engine parameter wave
G2–G6/G13 over ProtocolMinor 2, Go 1.26.12 toolchain upgrade, hybrid PQC mTLS
negotiation test, deterministic SBOM (`make sbom`), pinned govulncheck
(`make vuln`), manual PGO workflow (`make pgo`), GitHub Actions CI
(`.github/workflows/ci.yml`, validated locally only), and release packaging:
prebuilt `.deb` + tarball artifacts, `install.sh`, UPX-packed executables,
bundled piper libraries, packaged configs (`configs/release/`) and systemd
user units, all-engine graceful exclusion with default-engine fallback,
`voicegod -version`, `docs/INSTALL.md`, and the GitHub release pipeline
(`.github/workflows/release.yml`, authored and validated locally only).

**Landed in v2.2 (2026-12-20):**

- Engine plugin contract MAJOR 1 / MINOR 2 frozen (ADR-0007):
  [`docs/PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md),
  [`docs/PLUGIN_DEV.md`](PLUGIN_DEV.md), SDK 1.2.0 hardening (ctx/panic/error
  truncation, strict mono S16LE/F32LE validation), `voicego-plugin` CLI
  (`init`/`check`), `pkg/sdk/engine/enginetest`, out-of-tree
  `examples/external-engine/` nested module, build/tests in `make gate`
  (`make plugin-contract`), optional `plugin_dir`/`config`, wired
  `validate = "warn"|"strict"`, plugin discovery order/permissions/env
  isolation, eager-boot warmup and `--lint` diagnostics.
- Behavioural SSIP `PAUSE`/`RESUME` (ADR-0008): scoped `211`/`212`,
  notification-gated `704`/`705`, dispatcher pause gate, `PauseController` sink
  API (ALSA hardware pause with drop fallback, JACK RT paused gate, null
  no-op), watchdog suspension, STOP/CANCEL clearing; paused active lease holds
  the output module (documented limitation).
- Audio: F32LE accepted end-to-end by ALSA/JACK adapters (normalised to S16LE
  internally); startup prewarm opens at the default engine's advertised mono
  format (S16LE or F32LE).
- Documentation/protocol updates: `SSIP_VERBS.md`, `docs/WIRE_DIVERGENCES.md`,
  `docs/ARCHITECTURE_V2.md`, `docs/CONFIG.md`, `docs/ENGINES.md`,
  `docs/INSTALL.md`, `docs/IPC_PROTOCOL.md`, `docs/PLUGIN_SDK.md`,
  `docs/ENGINE_CONTRACT.md`, `docs/SPEC_V2.md`, `docs/LISTENING.md`,
  `docs/MIGRATION.md`, `docs/ROADMAP.md`, `CHANGELOG.md`.

**Landed in v2.3 (2026-12-21):**

- **Audio:** native in-process PipeWire sink (`plugins/output/pipewire`,
  `pipewire_real` tag, dlopens `libpipewire-0.3.so.0`, stereo `f32le`/`s16le`
  device stream, Variant-C resampling, pause/diagnostics/device events, optional
  `target` node, stub build returns `ErrUnavailable`); per-engine
  `[[engines.engine]].output_module` overrides wired with precedence request
  pin > engine override > `[defaults].output_module`; `output_module = "auto"`
  with fixed order `pipewire -> alsa -> jack2 -> null`, boot probing via
  `pkg/api/sink.Prober`/`ErrUnavailable`, request-time fallback with sticky
  selection, `voicegod_sink_fallbacks_total{from,to}`, route-aware prewarm and
  `-lint` candidate reporting. Explicit sink names never fall back; SSIP
  `SET OUTPUT_MODULE` remains engine-only (ADR-0010, ADR-0011).
- **P0 hardening (post-release audit):** shutdown exit-code classification
  (grace-budget/cancel-only phases WARN and exit 0; real teardown errors exit
  1; `-shutdown-grace <= 0` with zero sessions exits 0); `SIGHUP` installed
  unconditionally (logged/ignored without mTLS; superseded in v2.7 by the
  always-on reload worker); text `SPEAK` total body cap
  `[ssip.limits].max_data_bytes` (default 4 MiB, ceiling 16 MiB) closing
  over-cap connections; engine/catalog reply metadata sanitized and capped at
  256 runes with 64-byte engine names; mTLS revoked-session reload releases
  its lock and aborts victims asynchronously with no in-band `402`; per-
  generation health-watcher crash channels prevent stale crash injection.
- **Packaging and developer artifacts:** Arch Linux binary package
  (`packaging/arch/`, pinned `archlinux:base-devel` build + install/smoke test
  in `release.yml`, `.pkg.tar.zst` + `.sha256` + merged `SHA256SUMS`, AUR
  `voicego-bin` template); release artifacts stage `voicego-plugin` and ship
  plugin docs/examples under `/usr/share/doc/voicego/`; releases attach the
  deterministic source snapshot `voicego-<artifact_version>-src.tar.gz`
  (ADR-0013).
- **Observability/logging:** dedicated `[server].metrics_addr` (disabled
  default; exact `GET`/`HEAD` `/metrics`; `metrics_cache_ms` default 1000 ms
  single-flight cache, `0` disables time-based caching; no history) plus
  hardened `[server].pprof_addr` — env-expanded, normalized and validated
  addresses (loopback default; non-loopback WARN), synchronous pre-bind before
  engine boot, fatal bind errors, actual address logged at INFO, legacy
  `/metrics` alias sharing the cache, `-metrics-addr`/`-pprof-addr` CLI
  overrides; `[server].log_format = "text"|"json"`; DEBUG command redaction
  (verb/line_len/known `SET` setting only, never speech text) and per-key 60 s
  rate limiting (`suppressed=<n>`, bounded key table); Prometheus additions
  `voicegod_build_info`, Go runtime/RSS gauges, `voicegod_pause_active`/
  `voicegod_pause_total` and `voicegod_sink_fallbacks_total` (ADR-0012).

**Landed in v2.4 (2026-12-21, ADR-0014 + Amendment 1):**

- **Recoverable `DEAD` quarantine:** bounded exponential cooldown probes
  (`[engines].recovery_cooldown` default `10s`, `recovery_cooldown_max` `5m`,
  `recovery_max_attempts` `5`; `0s` disables to v2.3 terminal `DEAD`, `-1`
  unlimited), public state stays `DEAD` while probing with fast `503`/`703`
  and retained catalog, stability-coupled budget reset after 60 s READY,
  terminal give-up; recoverable `DEAD` counts watchdog-healthy (watchdog
  escalation only on terminal all-`DEAD`/`EXCLUDED`); recovery metrics;
  per-generation crash mailbox/publication fencing and client-bound
  `RestartOnWedgeClient`.
- **Plugin contract MINOR 3 / SDK 1.3.0:** capability bits are normative host
  behaviour (`supports_cancel`, `supports_ssml` host stripping via
  `pkg/api/ssml`, index marks/progress/spelling drop, reentrant concurrency
  deferred, lazy `supports_voice_type` conservative false);
  `EngineInfo.default_punctuation` (field 11) feeds `GET PUNCTUATION` default;
  synchronous `SPEAK` invalid-UTF-8 validation (canonical `501` / legacy
  `412`); `CGoExecutor` double-`Start` error, panic recovery and bounded
  `Stop`/`StopContext`; public `ValidateCatalog` and `--lint` enforcement;
  `enginetest`/`voicego-plugin` bumped to 1.3.
- Resolves post-release audit items P1-2, P2-6 and P2-7 (below).

**Explicitly deferred:** `BLOCK` grouping and group-aware equal-priority
preemption (ADR-0009) — still open after v2.3; full `HISTORY`; paused-lease
suspension (yielding the output module while paused, still open after v2.3);
further audio device lifecycle work. This file lists the remaining work.

---

## Explicit non-goals and decisions

- **D-Bus Spiel (`org.freedesktop.Speech.Provider`) — non-goal for v2.** The
  old `internal/spiel` stub was removed; SSIP over a UNIX socket is the
  supported wire (SPEC §2.1). Revisit only if desktop Spiel/AT-SPI demand
  justifies a SPEC change and a real provider implementation.
- **Zero-downtime restart / live session and engine handoff — non-goal.**
  Restarts drop existing connections and in-flight speech; supported upgrade
  is systemd socket activation + bounded graceful drain, with clients
  reconnecting (ADR-0005).
- **Sinks and transports as subprocess plugins — out of scope.** They stay
  in-process behind plugin-ready interfaces for real-time timing
  (`docs/ARCHITECTURE_V2.md`); the v2 engine boundary is the plugin boundary.
- **GPU execution providers — not planned.** The shipped engines run on CPU;
  piper/onnxruntime CPU inference is the supported path.
- **Wire protocol changes to SSIP Layer 1 — out of scope**, except the
  documented divergences and additive codes in `docs/WIRE_DIVERGENCES.md`.

## piper × ALSA mild crackling

Surfaced at 4.14 ear sign-off (2026-05-29).  Owner heard light crackles
on the piper engine through the ALSA sink only; the other three engines
on ALSA were clean and ALL four engines on JACK were clean.  Non-blocking.

Likely root-cause space (not diagnosed yet):

- piper is the only 16 kHz engine in the fleet; espeak-ng / rhvoice /
  classic emit 22050 / 24000 / 22050 respectively.  The Variant C
  libsamplerate front-stage on ALSA does the 16000 → 48000 ratio
  only for piper.
- The ALSA −3 dB headroom (Phase-2 fix for int-SRC clipping at 0 dBFS)
  may not be enough for piper's waveform peaks specifically.  The VITS
  output distribution differs from a vocal-tract synthesiser.
- The float32 → S16LE conversion in the chunker's emit path clamps to
  ±1.0; piper output may saturate close to the rail for some sentences,
  and the int rounding leaves audible artefacts after upsampling.
- The 65536-frame SRC working buffer is one-shot per Open; nothing about
  4.14.1 / 4.14.2 should regress audio quality, but the larger buffer
  changes filter-state behaviour at chunk boundaries and is worth
  ruling out.

Fix candidates to explore in Phase 5:

- Bump the ALSA headroom default from −3 dB to −6 dB on piper only
  (per-engine ALSA override).
- Peak-normalise float32 in the SDK chunker before the S16LE conversion.
- Move the SRC step (engine-side pre-resample to 22050 or 48000, so the
  ALSA front-stage is a 1:1 or 22050:48000 ratio like the other engines).
- Measure piper PCM at the chunker boundary — is the clipping in the
  float, in the S16, or after the SRC?  Capture and look at samples.

---

## Path A — piper engine off sherpa-onnx-go

4.14.2 research established: the per-piper-sentence chunk size is upper-
bounded by sherpa-onnx-go's `GenerateWithCallback` firing once per
sentence-batch.  The SDK chunker (Path C, 4.14.2) fixed the wire shape,
but the engine still synthesises an entire sentence before the first
sample appears.  For long sentences this is a real first-chunk latency.

A piper-project `export_onnx_streaming.py` exists (encoder.onnx +
decoder.onnx, mid-sentence streaming, reference C++ consumer
`marty1885/paroli`).  Sherpa does not expose it.  Switching the piper
engine off sherpa-onnx-go onto direct onnxruntime cgo (or vendoring
paroli) would enable mid-sentence streaming and shrink the worst-case
first-chunk latency below the current ~68 ms-at-NumThreads=4 number.

Effort: multi-week (new bundle format, dependency swap, new catalog
scan path, model conversion pipeline).  Latency-optimisation project,
not a bug fix.  Not on the critical path for the existing four engines.

---

## sink MaxChunkFrames default 65536 → 8192 tightening

After Path C, the SDK chunker guarantees every AudioChunk on the gRPC
stream is at most ~441 frames at 22050 Hz (the §2.2 20 ms target).
Sink `MaxChunkFrames` is therefore defense-in-depth — a backstop for
a hypothetical non-conforming third-party engine that bypasses the SDK
chunker.  The shipped value (65536) was tuned in 4.14.1 before Path C
landed; the smaller value (8192) would still cover every conforming
engine and shrink the SRC working-buffer scratch ~8×.

Risk: a non-conforming engine that emits chunks > 8192 frames would hit
the same 502 the 4.14.1 ceiling was designed to absorb.  In practice
every conforming SDK-based engine is safe; only a custom engine that
talks gRPC directly without the SDK is at risk.

Phase 5 task: measure the resident-memory saving on the real ALSA/JACK
configs and decide whether the smaller default + a clearer error
message on overflow is worth the change.

---

## voicegofactory.py — Orca plugin

`contrib/orca/voicegofactory.py` and `contrib/orca/orca-customizations.py`
now ship in-tree with install instructions (see `README.md` and
`contrib/orca/README.md`). Remaining Phase-5 work is upstream-quality review:
align the add-on with Orca 48/49+ compatibility matrices, preference UI
behaviour, voice-family metadata (`variant="none"`), and key/cap/punctuation
parity. Stock Orca can also use voicego through `SPEECHD_ADDRESS` with
upstream autospawn disabled.

---

## Wire code canonicalization — landed

The upstream 3xx/5xx COULDNT_SET_* numbering is now the default via
`[ssip] reply_code_profile = "upstream"`; the historical voicego 4xx family
is available as `"legacy"` for one release. Full divergence inventory and
mapping are in `docs/WIRE_DIVERGENCES.md` §1. No further decision is pending;
the legacy profile is a compatibility switch, not a separate wire mode.

---

## Backlog — Pulse sink and audio device lifecycle

Landed in v2.3: the native `plugins/output/pipewire` sink, `"auto"` fallback
(`pipewire -> alsa -> jack2 -> null`), per-engine sink overrides, and
route-aware prewarm. Remaining audio work:

1. **Native Pulse sink** — only if a concrete non-PipeWire demand appears
   (no libpulse sink exists; `alsa-pipewire.toml` remains the pipewire-alsa
   compatibility path).
2. **PipeWire follow-ups:** default-sink hot-switch, periodic/SIGHUP `auto`
   re-probe, configurable auto candidate order, per-module underrun labels,
   live private-PipeWire profile test in CI (optional/non-blocking first).
3. **JACK/audio lifecycle:** live dummy-`jackd` stop/restart/reconnect
   validation (partially covered by ADR-0006 device events), PipeWire-JACK
   bridge validation, hotplug tests.

---

## Backlog — engine pool / concurrency and piper streaming

- **Engine concurrency model:** `DESIGN_ENGINE_POOL.md` at the repo root (DESIGN ONLY) compares
  in-plugin goroutine pool (V1), in-plugin instance pool (V2), and host-side
  process pool (V3) for engines that are not reentrant (`SHARING_SHARED`).
  Implementation and approval are pending; no pool exists today.
- **piper streaming:** `Path A` above — move piper off sherpa-onnx-go onto
  streaming ONNX Runtime or vendored paroli to cut worst-case first-chunk
  latency. Multi-week effort; not started.
- Voice sharing/preload and cross-engine mixing policy remain open design
  questions.

---

## Backlog — CPU features / SIMD and profiling

From the owner backlog note in the master anamnesis (§5). The direction is
opportunistic CPU/vector acceleration with transparent fallback, but **only
after profiling evidence**:

1. Profile real synthesis (piper/espeak-ng/RHVoice) and multi-triple sink load
   with `perf record`; structural wins (sink ownership, bounded queue,
   first-chunk latency) came first and have landed.
2. Low-risk portable steps: collect a representative PGO profile and apply it
   per the `make pgo` workflow (no `default.pgo` is committed yet), verify
   ONNX Runtime/sherpa ISA flags, and evaluate `soxr` alongside libsamplerate
   if SRC shows up hot.
3. Only if profiling shows our own float32→S16LE conversion, normalization or
   resampling in the top: add runtime-dispatched SSE2/AVX2/AVX-512 (ARM
   NEON/SVE) kernels with scalar fallback, both tested. Avoid `-march=native`
   for distributed builds (SIGILL on older CPUs) and avoid hand-written SIMD
   for SSIP parsing/dispatch, which is not bandwidth-bound.

---

## Backlog — SSIP follow-ups and client compatibility

- **`BLOCK` grouping (G7) — still deferred after v2.3 (ADR-0009).** `BLOCK
  BEGIN`/`END` remain ack-only (`260`/`261`); no `330`/`331`/`332`, no
  `GroupID`, no group-aware equal-priority preemption. The implementation-ready
  target contract (session gid, in-block gating table, GroupID snapshot,
  standalone/block-member same-priority eviction, acceptance criteria) is in
  `docs/adr/0009-block-grouping-deferred.md` §4. Open input: Q4 (standalone
  `TEXT` self-preemption vs block-immunity-only) confirmed by a client
  conformance probe against stock speech-dispatcher.
- **Full `HISTORY` operations** (`GET LAST`, client/message lists, sorting,
  cursors) — unimplemented (`380`/`299`); only `HISTORY GET CLIENT_ID` is
  supported. No target release assigned.
- **Paused-lease suspension (still open after v2.3)** — in v2.2/v2.3 a paused in-audio utterance
  keeps its output-arbiter lease, so other clients' speech on the same output
  module waits until resume/stop/cancel/preemption/device loss/shutdown
  (ADR-0008 §2.8). Suspending/requeuing a lease without cancellation needs
  preserved per-utterance PCM position and sink stream reconstruction.
- **Client conformance matrix** beyond the current raw-frame,
  Python/libspeechd and structural Orca checks; probe stock speech-dispatcher
  for `STOP`/`CANCEL`/`PAUSE`/`RESUME`/`BLOCK` edge behaviour and confirmation
  for Q4.
- `speechd.conf` migration tooling for `DefaultLanguage`/`DefaultModule`/client
  rules.
- `BLOCK`-dependent equal-priority `TEXT`/`NOTIFICATION` preemption (ADR-0002
  deferral remains in force; `BLOCK` grouping and `Request.GroupID` did not
  land in v2.3 and remain open after v2.3).

---

## Backlog — post-release audit items (status after v2.3)

The 2026-12-20 post-release audit
(`docs/reports/2026-12-20-reviewer-post-release-audit.md`).

**Fixed in v2.2:** P1-1 (strict PCM/F32LE) and P2-3 (chunker leading-event
flush; the chunker tracks PCM-flushed separately from events so a leading
Mark/Progress no longer delays the first PCM chunk).

**Fixed in v2.3:** P1-3 (shutdown grace-expiry exit classification: WARN and
exit 0 for budget/context-only phase errors including `-shutdown-grace <= 0`
with zero sessions; real teardown errors exit 1); P2-1 (revoked-session reload
releases the lock and closes victims asynchronously with bounded wait; no raw
`402`, no binary-frame corruption); P2-2 (text `SPEAK` `max_data_bytes` cap
closes over-cap connections; engine/catalog reply metadata sanitized/capped;
engine names capped at 64 bytes); P2-4 (per-generation health-watcher crash
channel); P2-5 (SIGHUP handled unconditionally; logged/ignored without mTLS) —
superseded in v2.7 by the verified SIGHUP online reload (ADR-0017): `SIGHUP`
always runs the serialized reload worker and independent mTLS `ReloadWithResult`
path, applies reloadable config/engine changes, reports restart-required keys,
and rewrites `runtime.json`.

**Still open after v2.3:**

- **P1-2 — engine capabilities advertised but ignored by the host.** The host
  does not gate `Cancel` on `SupportsCancel`, does not strip/degrade SSML for
  `SupportsSsml=false` engines, always serialises synthesis despite
  `ReentrantSynthesis=true`, ignores `SupportsIndexMarks`/`SupportsProgress`/
  `SupportsSpelling`, and treats an uncached lazy engine as
  `supportsVoiceType=true` on its first SPEAK.
- **P2-6 — remaining SDK/CGo executor footguns.** v2.2 fixed `GetInfo`
  cloning, strict PCM validation and `Adapt`/server panic recovery; still
  open: `CGoExecutor.Start` docs promise an error on a second call but the
  code returns nil, worker `fn` panics are not recovered, and `Stop` waits
  unbounded for an in-flight `fn`. Catalog strings from third-party engines
  are now sanitized/capped in SSIP replies, but SDK-side catalog validation
  helpers remain absent.
- **P2-7 — SSIP/config minor correctness and doc drift.** `GET PUNCTUATION`
  reports `none` when the client never set it even if a plugin TOML default is
  active; `SPEAK` bodies are not UTF-8 validated synchronously (unlike
  `CHAR`/`KEY`/`SOUND_ICON`/`SET LANGUAGE`).
- **Status: P1-2, P2-6 and P2-7 are fixed in v2.4 (ADR-0014),** kept above as
  the audit record. P1-2: capability bits are now normative host behaviour
  (including lazy `supports_voice_type` conservative false). P2-6:
  `CGoExecutor` errors on double `Start`, recovers worker panics and bounds
  `Stop`/`StopContext`; `ValidateCatalog` is public. P2-7: `GET PUNCTUATION`
  uses `EngineInfo.default_punctuation`; `SPEAK` validates UTF-8 synchronously
  (`501`/`412`).
- **`BLOCK` and `HISTORY` status unchanged:** `BLOCK` grouping remains
  deferred after v2.3 (ADR-0009) with ack-only `260`/`261`; `HISTORY` remains
  minimal (`HISTORY GET CLIENT_ID` only; other forms `380`/`299`).

---

## Backlog — plugin ecosystem and audio follow-ups

Landed in v2.2: public plugin contract 1.2 and developer guide, SDK 1.2.0
hardening, `voicego-plugin init/check`, `enginetest` conformance kit,
out-of-tree `examples/external-engine/`, strict/warn validation wiring, eager
warmup, F32LE acceptance and format-driven prewarm. Landed in v2.3:
`voicego-plugin`, plugin docs and `examples/` are staged in release packages,
and releases attach the deterministic source snapshot
`voicego-<artifact_version>-src.tar.gz` for offline external builds. Remaining
ideas:

- Plugin packaging/distribution helpers (e.g. install/uninstall wrappers,
  signed/checksummed third-party bundles) and a catalog of third-party engines;
  no such tooling exists yet.
- Third-party conformance matrix and real external (language-agnostic) plugin
  smoke coverage; the contract is language-agnostic but Go is the only
  exercised path.
- Pause fallback quality and device-hold mitigation (see paused-lease
  suspension above); ALSA/JACK pause behaviour is covered by unit/stub tests
  and `/live-test` reading checks in `docs/LISTENING.md` scenario G.
- Native F32LE engines: all shipped engines currently advertise S16LE, so F32LE
  is exercised through the stub/sink tests and third-party plugin contract
  rather than a shipped engine's native output.

---

## Backlog — packaging, distribution and CI

Landed (v2.1.0/v2.2 waves): prebuilt `.deb` and tarball artifacts, tarball
`install.sh` (per-user/`--system`/uninstall), packaged configs and systemd
user units, UPX-packed executables, bundled piper libraries, all-engine
graceful exclusion and default-engine fallback, `voicegod -version`,
`docs/INSTALL.md`, `voicego-plugin` CLI (`init`/`check`), and the plugin
contract check (`make plugin-contract`, included in `make gate`). Landed in
v2.3: Arch Linux binary package (`packaging/arch/`, built and smoke-tested in
a pinned `archlinux:base-devel` container from the release stage, attached as
`.pkg.tar.zst` + `.sha256` + merged `SHA256SUMS`), AUR `voicego-bin` template,
`voicego-plugin` + plugin docs/examples + source snapshot in release
artifacts. Remaining:

- Packaging: man pages, shell completion, RPM/Flatpak packages, SELinux/
  AppArmor notes, upgrade tests; arm64 release builds/UPX verification
  (release CI currently builds amd64 only); Arch source-build validation job
  if binary ABI drift appears; AUR publication is manual.
  `install.sh --system` custom-prefix handling remains tracked in
  `docs/reports/2026-12-20-reviewer-release-packaging.md`.
- CI hardening: run `.github/workflows/ci.yml` and
  `.github/workflows/release.yml` on hosted runners; drive `benchstat` in the
  regression runner (currently optional with a median fallback); schedule
  `make fuzz-smoke`; live `/live-test` systemd/JACK profiles; confirm the
  now-blocking CI `govulncheck` job on the first clean hosted run (`make vuln`
  is clean on the upgraded dependency graph); adopt `testing/synctest` in
  timer tests now that Go 1.26 is in use.

---

## Process notes

Phase 5 has no fixed date; items land as they become real (e.g. an
operator hits the piper-ALSA crackle and files a bug, or someone has
the bandwidth to do the piper rewrite).  Each Phase-5 item that lands
gets its own commit on master, no v3 branch.  When a coherent set of
Phase-5 items has shipped, a `voicego-phase5-complete` tag follows the
same pattern as Phase 2 / Phase 3 / Phase 4.
