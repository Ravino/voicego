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
Releases v2.2 through v2.7.3 are summarized per release below; the remaining
Phase-5 work follows.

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

**Landed in v2.5 (2026-12-21, ADR-0015):**

- **Optional Newfon engine plugin (`voicego-engine-newfon` v0.3.0,
  source-only):** opt-in Linux Russian TTS plugin (`newfon`, language `ru`,
  four voices) built only on public `pkg/api`/`pkg/sdk`; pure-Go deterministic
  stub in default builds, native backend behind
  `//go:build linux && newfon && cgo`; plugin-local pure-Go streaming
  windowed-sinc resampler (fixed 10 kHz core to configurable `sample_rate`
  8000–96000 Hz, default 10000); tracked Rulex bounds patch and degraded
  locale/Rulex fallback; per-user XDG installer with backup/rollback and no
  service/audio actions; opt-in `newfon-*` Make targets and `newfon-native`
  CI lane outside `make gate`. No Newfon binaries, Rulex library, dictionary
  or locale are staged into release artifacts; `voicegod` still links no TTS
  library.

**Landed in v2.6 (2026-12-22):**

- **Output endpoints and concurrent streams (ADR-0016 phase 1):** additive
  `pkg/api/sink` `Endpoint`/`Stream` contract, concurrency capabilities
  (`ConcurrencyExclusive`/`ConcurrencyShared`, `MaxStreams`), optional
  `[[include.output]].endpoint` IDs so multiple endpoints of one backend kind
  can coexist, and `"auto"` expansion by backend kind
  (`pipewire -> alsa -> jack2 -> null`) then declaration order; the dispatch
  endpoint runtime owns per-stream leases, worker-terminal cancellation,
  pause isolation and endpoint recovery; the null sink is unbounded shared
  while legacy sinks are wrapped exclusive; SSIP wire unchanged.
- **RHVoice and piper moved out of the core release (v2.6.0):** both are
  built from native bundles (`build_bundle.py`, optional
  `make rhvoice-bundle`/`piper-bundle` outside `make gate`) and installed per
  user with `install-linux.sh` (XDG plugin directory, generated
  `engines/<name>.toml`, backed-up config append, validation with
  `voicego-plugin check` and `voicegod -lint`, no service/audio actions).
  Piper shared libraries installed under `.../voicego/plugins/lib` and models
  stayed user-supplied in v2.6 (curated piper models became schema-2 assets
  post-v2.7.3, ADR-0019); RHVoice used `librhvoice5` plus `rhvoice-*` voice
  packages and reports unknown voices with available-name hints. Superseded in
  2.8: schema-2 bundles and legacy installers place libraries in private
  per-engine `plugins/<engine>/lib/` directories (no shared `plugins/lib`
  overwrite), and RHVoice bundles `libRHVoice.so.5` privately so only voice
  data comes from packages or assets (no system `librhvoice5` runtime
  requirement).
- **Classic espeak moved out of the core release (v2.6.1):** core release
  artifacts and configs ship only `espeak-ng`; classic espeak (`espeak`,
  `voicego-engine-espeak`, `espeak_real`, vanilla `libespeak.so.1`) is an
  optional per-user plugin bundle and installer, and the legacy classic
  `espeak.toml` is cleaned up on upgrade/uninstall.

**Landed in v2.7 (2026-12-22; v2.7.1 2026-12-22, v2.7.2/v2.7.3 2026-12-23):**

- **`voicego` control and plugin CLI (v2.7.0, ADR-0017):** CGO-disabled
  `voicego` binary alongside `voicegod`; `voicego ctl` provides transactional
  config inspection/editing (`show`, `get`, `set`, `unset`, `validate`,
  `diff`, `edit`, engine and endpoint helpers, `voices`, `status`, `reload`,
  `backups`, `revert`), a TTY console and shared exit codes `0`–`5`;
  `voicego plugin` manages signed engine bundles (`search`, `info`, `install`,
  `list`, `update`, `rollback`, `remove`/`uninstall`); JSON output,
  `--quiet`, color handling and dotted TOML selectors are supported
  (`docs/CLI.md`). `voicego-plugin` remains the developer tool.
- **Plugin manager, manifests and catalog tooling (v2.7.0, ADR-0017):**
  schema-1 `plugin.json` manifests (`voices`, `config_schema`,
  `runtime.requirements`, `model_requirements` extension point) and a signed
  schema-1 `plugin-index.json` on the fixed GitHub `plugin-catalog` release
  tag with Ed25519 signatures, explicit trust keys (`--trust-key`/environment)
  and `--allow-unsigned` for local tests only; unconfigured builds refuse the
  default catalog with an actionable exit-2 policy error. Installs support
  catalog and offline `--file` bundles with hash/size/mode-checked `.tar.gz`
  extraction, requirement/config-schema preflight, binary conformance,
  managed `engines.d/` drop-ins, shared `mutation.lock` ledger/journals/
  backups/rollback and automatic reload of a verified matching daemon
  (`--no-reload` opts out). Model downloads remained deferred in v2.7.0 and
  landed later as Phase-1 piper provisioning (see post-v2.7.3 below). Adds the
  signed classic espeak bundle builder (`make espeak-plugin-bundle`).
- **Published signed plugin catalog and shell completion (v2.7.2):** the
  default catalog is live on the `plugin-catalog` release tag, signed with
  key id `voicego-catalog-2026`, containing espeak (classic) 1.0.0, RHVoice
  1.0.0, Piper 1.0.0 and Newfon 0.3.0 bundles; release builds embed the
  official trust key so `voicego plugin search/info/install/update` works
  with the default catalog, while `scripts/build_plugin_catalog.py` (with
  common/metadata helpers) builds deterministic schema-1 bundles, signs and
  optionally publishes the catalog. Adds `voicego completion bash|zsh|fish`
  and the hidden `__complete` protocol with local-only dynamic values
  including plugin subcommands, tested with bash, zsh and fish.
- **Configuration model and SIGHUP reconciliation (v2.7.0, ADR-0017):** strict
  root `voicego.toml` plus root-sibling and user `engines.d/*.toml` drop-ins
  (one block per file, filename stem equals engine name, root stanzas win,
  shadowing warnings, strict permissions); engine configs stay plugin-owned
  while the host snapshots and digests them, with a shared effective-config
  digest (`voicego-config-digest-v1`) and daemon-written verified
  `runtime.json`. Reload classes separate live `[engines]`/`[defaults]`
  changes from restart-required `[server]`/transports/SSIP limits/mTLS
  structure/output endpoint changes (reported in `restart_required`/
  `restart_required_files`); unconditional `SIGHUP` runs the independent mTLS
  reload (`ReloadWithResult`) then the serialized config reconcile, increments
  `generation` and rewrites `runtime.json`; no filesystem watcher, CA pool
  changes still require a restart, and the shipped systemd unit carries
  `ExecReload=/bin/kill -HUP $MAINPID`.
- **Language-scoped voice name uniqueness (ADR-0018):** voice names are unique
  per `(canonical BCP-47 language tag, exact name)`; the same name may repeat
  across languages while same-language duplicates remain
  conformance/`ValidateCatalog` errors. No wire, protocol or SDK version bump.
- **Real-engine fixes (v2.7.0):** espeak-ng/espeak catalogs emit each variant
  set once per canonical language with deterministic display-name sanitization
  and native-name mapping; classic espeak `Cancel` avoids the `espeak_Cancel`
  concurrent abort deadlock via per-utterance atomic ringbuffer flags;
  `voicego-plugin check` reports black-box conformance with optional `--json`.
- **v2.7.1 fixes:** plugin discovery accepts user-namespace overflow-uid-mapped
  root-owned ancestors and sandboxed binaries when non-writable and part of a
  root-controlled chain (foreign owners, writable directories and sticky
  traversal directories remain rejected); `voicego ctl status` response bound
  raised to 100000 lines / 8 MiB payload cap for large real catalogs; pause
  failure ordering and single-shot explicit sink `Cancel` under racing or
  wedged teardown.
- **RHVoice plugin 1.0.1 (v2.7.3):** repeated `Cancel` for an already-cancelled
  utterance now returns `accepted=false` instead of failing intermittently;
  the rebuilt bundle is published in the `plugin-catalog` release.
- **v2.8.0 — plugin assets, native bundles and install flow (ADR-0019):**
  Phase 2 adds generic data assets (RHVoice 1 language + 18 voices and classic
  eSpeak data), build recipes/manifests, and real pinned upstream inputs
  (6 lock entries, 27 inputs, 23 expected outputs, 0 `needs_pin`). Phase 3
  adds deterministic native bundles with private `$ORIGIN/lib` libraries, ELF
  audit and host-requirements sidecars, digest-pinned Debian 11 (glibc 2.31)
  container builds, oldest-compatible deterministic host selection, default
  recommended asset installation with TTY/non-TTY/JSON behavior, asset
  selectors and conflict checks, `list`/`search`/`info`/`asset list` filters
  and apt-style views, additive JSON fields, one-time absent-key seeds and
  single-reload transactions. Phase 4 adds `pin_plugin_inputs.py`,
  `resolve_plugin_inputs.py`, additive catalog builder `--data-manifest` /
  `--host-requirements`, and immutable versioned-asset publication with a
  frozen legacy schema-1 inventory: `espeak-1.0.0`, `rhvoice-1.0.1`,
  `piper-1.0.0` and `newfon-0.3.0` bundles, their `.sha256` sidecars and
  `plugin-index.json(.sig)` stay byte-for-byte untouched, while schema-2
  bundles use non-colliding versions (classic espeak 1.0.1, RHVoice 1.0.2,
  piper 1.1.0, newfon 0.4.0, which remains schema-1 in the catalog) and
  publish refuses colliding names. The checked-in publish workflow implements
  the five-stage `verify-lock`/`build-native`/`build-data-and-catalog`/`smoke`/
  `sign-publish` chain with a 10-image `contrib/build/smoke-images.lock` (nine
  positive distros plus Debian 10 negative). The smoke matrix was verified
  locally (all nine positive distros passed, Debian 10 refused for unmet
  glibc), including the piper template seeding fix, the piper schema-2
  install-test fix, the reinstall option/staging fix and the schema-2 legacy
  installer private per-engine layout/coexistence fix; the workflow ran green
  on GitHub-hosted runners (run 51449613263, 2026-12-24) and the signed 2.8
  schema-2 catalog is published on the `plugin-catalog` release for v2.8.0
  alongside the 10 frozen schema-1 assets.
  Explicitly deferred in v2.8.0: espeak-ng plugin/data bundles, newfon
  schema-2 manifest migration, arm64 catalog builds/publish (all three landed
  in the 2.8-line refresh below); still deferred: network voices, catalog
  `library` assets, v1 retirement (Phase 5), runtime overrides as install
  flags, contract rewrites/dual-write, bundled glibc,
  static-libc workarounds and distro package builds.
- **2.8-line catalog refresh (published 2026-12-24, run 51640619043):**
  ADR-0019 Addendum 1 (still schema 2, no schema bump) with core additive
  contract changes — `data` requirement kind, `espeak_ng_data` asset layout
  validator, blank/placeholder template keys replaceable by binding seeds for
  data/voice-data requirement kinds (present model paths such as
  `models_path` keep template values; unresolved `~` roots are skipped),
  data requirement path type checks, dev host fallback version 2.8.3 — and
  catalog content: `newfon` 0.5.0 schema-2 binary-only bundle
  (`lib/librulexdb-newfon.so.2`, RUNPATH `$ORIGIN/lib:$ORIGIN`) plus optional
  `newfon-rulex-data` 0.5.0 data asset installed at `rulex` (`data_path`
  config seeded, default `use_rulex = false`); `espeak-ng` 1.0.0 catalog
  plugin with recommended `espeak-ng-data` 1.0.0 asset; `piper-streaming`
  1.0.0 with five pre-split streaming model assets; three curated piper
  models (`en_US-lessac-medium`, `ru_RU-dmitri-medium`,
  `de_DE-thorsten-medium`, `recommended: false`, defaults unchanged,
  arch-neutral `universal` variant). Multi-arch catalog artifacts for `amd64`
  and `arm64` built on hosted arm64 runners (Mint smoke rows stay
  `amd64`-only; lock now 8 entries, 35 inputs, 28 expected outputs).
  `min_voicego: 2.8.1` gates `newfon` 0.5.0/0.6.0 and `espeak-ng` 1.0.0, and the
  refreshed index no longer emits `newfon` 0.4.0, so 2.8.0 hosts must upgrade
  core to 2.8.1 before installing or updating them. The published
  `plugin-index-v2.json` SHA-256 is
  `b9f7c26798e21e955ed596618f046048142e15db1a0db508dcce91121c3814c8`.
  RHVoice English voices
  remain postponed (license uncertainty and pitch-mod gap); core release
  `arm64` packages shipped in v2.8.5 (Arch packages remain `x86_64`-only).
- **Plugin assets Phase 1 and Orca parity (v2.8.0):**
  - **Plugin assets Phase 1 (ADR-0019):** schema-2 `plugin.json` (strict,
    `runtime_config` + `assets` kinds, metadata catalog descriptors with host
    requirements and license metadata) and schema-2 catalog
    `plugin-index-v2.json` signed over `voicego-plugin-index-v2\n`; the
    legacy schema-1 `plugin-index.json` and legacy schema-1 bundle assets are
    frozen for 2.7.x clients and the current CLI has no v1 reader. New `voicego plugin asset
    list|install|update|remove|verify [engine]` commands and asset flags
    (`--asset`, `--all-assets`, `--no-assets`, `--asset-kind`,
    `--install-option`, `--refresh-assets` on update); `plugin model` commands
    and `--model`/`--all-models`/`--no-models` flags removed with no backward
    compatibility. Per-engine asset ledger
    `$XDG_STATE_HOME/voicego/assets/<engine>.json`, one-time config seeds that
    never overwrite user config, seeded-value guards on remove/purge, pure-Go
    host compatibility selection, `tar.gz`/`tar.bz2` asset extraction, and
    piper catalog models `ru_RU-irina-medium`/`en_US-amy-low` delivered as
    assets (piper plugin 1.1.0); 2.7.x local piper model trees are `unmanaged`.
    The legacy `build_bundle.py` and `install-linux.sh` scripts for piper,
    RHVoice and classic espeak use schema-2 `plugin.json` and a private
    per-engine `plugins/<engine>/` layout (`plugins/<engine>/lib/` plus a flat
    relative activation symlink), so they coexist without overwriting a
    shared `plugins/lib/`; `make plugin-coexistence-test` and the per-engine
    `*-install-test` targets verify this in scratch trees (Newfon is now an
    external engine built with `build_native.sh`/`build_bundle.py`).
  - Installed-state parity in `plugin search`/`list`/`info` (managed vs
    discovered unmanaged, shared status labels and JSON fields);
    `SET OUTPUT_MODULE default` resetting to the configured default engine for
    stock Orca; and an isolated Orca 48.1 smoke pass for both the add-on and
    stock `speechdispatcherfactory` paths (real audio/desktop/AT-SPI remain
    untested).

- **BLOCK grouping (v2.8.5, ADR-0009 §7 / ADR-0002 §7):** G7 landed —
  per-connection `blockGID` from a server-wide monotonic source,
  `260`/`330`/`261`/`331` replies, probe-confirmed `332` in-block gate,
  `Request.GroupID` snapshot, group-aware equal-priority `TEXT`/`NOTIFICATION`
  eviction with one `703` per pending victim, immediate-cancel `NOTIFICATION`
  (`225` before `703`), and default session priority `MESSAGE` (stock parity).

**Explicitly deferred:** strict-higher `types.Preempts` parity with stock
(MESSAGE vs TEXT, queued IMPORTANT); full `HISTORY`; paused-lease suspension
(yielding the output module while paused, still open after v2.7.3); further
audio device lifecycle work (native Pulse sink only if demand appears). This
file lists the remaining work.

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
`contrib/orca/README.md`). An isolated Orca 48.1 smoke pass validated both
the add-on (`voicegofactory`) and stock `speechdispatcherfactory` through
`SPEECHD_ADDRESS`; it uncovered and fixed the stock `SET OUTPUT_MODULE
default` 312 bug (now resets to the configured default engine), while real
audio, desktop sessions, AT-SPI apps and GUI/braille remain untested. Remaining
Phase-5 work is upstream-quality review: align the add-on with Orca 48/49+
compatibility matrices, preference UI behaviour, voice-family metadata
(`variant="none"`), and key/cap/punctuation parity.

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
route-aware prewarm. Landed in v2.6: ADR-0016 phase 1 output endpoints and
concurrent streams (`Endpoint`/`Stream`, `ConcurrencyShared`/`MaxStreams`,
named `[[include.output]].endpoint` IDs). Remaining audio work:

1. **Native Pulse sink** — only if a concrete non-PipeWire demand appears
   (no libpulse sink exists; `alsa-pipewire.toml` remains the pipewire-alsa
   compatibility path).
2. **PipeWire follow-ups:** default-sink hot-switch, periodic `auto`
   re-probe, configurable auto candidate order, live private-PipeWire
   profile test in CI (optional/non-blocking first). SIGHUP `auto` re-probe
   with sticky reset and per-module underrun labels landed in v2.8.5.
3. **JACK/audio lifecycle:** live dummy-`jackd` stop/restart/reconnect
   validation (partially covered by ADR-0006 device events; opt-in
   `scripts/test_jack_dummy_live.sh` lane added in v2.8.5, not part of the
   default gate), PipeWire-JACK bridge validation, hotplug tests.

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

- **`BLOCK` grouping (G7) — landed in v2.8.5 (ADR-0009 §7, ADR-0002 §7).**
  Per-connection `blockGID` from a server-wide monotonic source,
  `260`/`330`/`261`/`331` replies, probe-confirmed `332` in-block gate,
  `Request.GroupID` snapshot, group-aware equal-priority `TEXT`/`NOTIFICATION`
  eviction with one `703` per pending victim, immediate-cancel `NOTIFICATION`
  (`225` before `703`), and default session priority `MESSAGE` (stock parity).
  Q4 was closed from the stock speech-dispatcher 0.12.0 probe. Remaining
  follow-up: strict-higher `types.Preempts` parity with stock (MESSAGE vs
  TEXT, queued IMPORTANT; ~1 day including tests), tracked below.
- **Full `HISTORY` operations** (`GET LAST`, client/message lists, sorting,
  cursors) — unimplemented (`380`/`299`); only `HISTORY GET CLIENT_ID` is
  supported. No target release assigned.
- **Paused-lease suspension (still open after v2.7.3)** — in v2.2/v2.3 a paused in-audio utterance
  keeps its output-arbiter lease, so other clients' speech on the same output
  module waits until resume/stop/cancel/preemption/device loss/shutdown
  (ADR-0008 §2.8). Suspending/requeuing a lease without cancellation needs
  preserved per-utterance PCM position and sink stream reconstruction.
- **Client conformance matrix** beyond the current raw-frame,
  Python/libspeechd and isolated Orca 48.1 checks (add-on and stock
  `speechdispatcherfactory` smoke passed; real desktop/AT-SPI apps untested);
  broad stock speech-dispatcher `STOP`/`CANCEL`/`PAUSE`/`RESUME`/`BLOCK` edge
  probes beyond the closed Q4/BLOCK probe.
- `speechd.conf` migration tooling for `DefaultLanguage`/`DefaultModule`/client
  rules.
- **Strict-higher `types.Preempts` parity with stock** — stock `MESSAGE` also
  preempts `TEXT` and clears queued `TEXT`/`NOTIFICATION`/`PROGRESS`, and stock
  `IMPORTANT` leaves queued `MESSAGE`/`TEXT`; aligning those rows is a
  separate follow-up (~1 day including tests; ADR-0002 §7.7).

---

## Backlog — post-release audit items (status after v2.7.3)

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

**Fixed in v2.4 (ADR-0014) — all audit items are closed:**

- **P1-2 — engine capabilities advertised but ignored by the host.** Capability
  bits are now normative host behaviour: `SupportsCancel` gates the `Cancel`
  RPC, `SupportsSsml=false` strips markup via `pkg/api/ssml`, index
  marks/progress/spelling are dropped, `ReentrantSynthesis=true` stays
  serialized (INFO once; concurrency deferred), and an uncached lazy engine is
  treated as `supportsVoiceType=false` until its catalog is cached.
- **P2-6 — remaining SDK/CGo executor footguns.** `CGoExecutor.Start` errors
  on a second call (wrapping `ErrExecutorStopped`), worker `fn` panics are
  recovered, and `Stop`/`StopContext` are bounded
  (`DefaultExecutorStopTimeout = 2s`, abandoned queued items); public
  `ValidateCatalog`/`CatalogIssue` exist in `pkg/sdk/engine`.
- **P2-7 — SSIP/config minor correctness and doc drift.** `GET PUNCTUATION`
  returns the effective engine's canonical `EngineInfo.default_punctuation`
  (field 11, contract MINOR 3) before an explicit `SET`; `SPEAK` bodies are
  UTF-8 validated synchronously (`501`/`412`).
- **`BLOCK` landed in v2.8.5; `HISTORY` status unchanged:** `BLOCK` grouping,
  `332` gating and group-aware equal-priority preemption are implemented
  (ADR-0009 §7, ADR-0002 §7); `HISTORY` remains minimal (`HISTORY GET
  CLIENT_ID` only; other forms `380`/`299`). Both are tracked under SSIP
  follow-ups above, not as audit items.

---

## Backlog — plugin ecosystem and audio follow-ups

Landed in v2.2: public plugin contract 1.2 and developer guide, SDK 1.2.0
hardening, `voicego-plugin init/check`, `enginetest` conformance kit,
out-of-tree `examples/external-engine/`, strict/warn validation wiring, eager
warmup, F32LE acceptance and format-driven prewarm. Landed in v2.3:
`voicego-plugin`, plugin docs and `examples/` are staged in release packages,
and releases attach the deterministic source snapshot
`voicego-<artifact_version>-src.tar.gz` for offline external builds. Landed in
v2.4: contract MINOR 3 / SDK 1.3.0 (normative capabilities,
`default_punctuation`, public `ValidateCatalog`). Landed in v2.5–v2.6: optional
Newfon engine plugin and per-user bundle builders/installers for RHVoice,
piper and classic espeak. Landed in v2.7: `voicego plugin` manager, schema-1
manifests and signed catalog, `voicego-plugin check --json` conformance, the
published `plugin-catalog` release (classic espeak, RHVoice, Piper, Newfon) and
the catalog build/sign/publish script. Landed in v2.8.0: ADR-0019 Phases 1–4
in the tree — schema-2 manifests and `plugin-index-v2.json`, asset commands
and ledger, piper/rhvoice/espeak data assets from real pinned inputs, native
bundles with private libraries and Debian 11 container builds, host-compatible
selection, apt-style CLI views and default recommended installation, pin/watch
tooling and the 2.8 e2e checks; installed-state parity across `plugin
search`/`list`/`info`; the five-stage publish workflow ran green on hosted
runners and the signed schema-2 catalog was published (2026-12-24). Remaining
ideas:

- Plugin distribution follow-ups (ADR-0019 later phases):
  reserved `voicego plugin ext` extension
  commands, network voices, catalog `library` assets,
  broader asset coverage beyond curated piper models (including RHVoice
  English, deferred on license uncertainty and a pitch-mod gap), replacing or
  retiring
  the legacy source builders/installers, v1 catalog retirement
  (Phase 5), runtime overrides as install flags, and third-party catalog
  submission/key-management policy on top of the existing build/sign/publish
  tooling. (`espeak-ng` plugin/data bundles, `newfon` schema-2 migration,
  `piper-streaming`, catalog `arm64` artifacts and core release `arm64`
  packages landed in the 2.8-line release.)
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
artifacts. Landed in v2.5–v2.7: per-user native bundle/installer flow (Newfon,
RHVoice, piper, classic espeak), core release trimmed to `espeak-ng` only,
`voicego` control/plugin CLI, shell completion (bash/zsh/fish), and signed
plugin catalog tooling plus the published `plugin-catalog` release. Remaining:

- Packaging: man pages, RPM/Flatpak packages, SELinux/AppArmor notes, upgrade
  tests; Arch source-build validation job if binary ABI drift appears;
  AUR publication is manual; `plugin-catalog` publication uses the 2.8
  protected CI pipeline (verified on GitHub-hosted runners, run 51449613263;
  the signed schema-2 catalog was published 2026-12-24; the 2.8-line refresh
  and `piper-streaming` 1.0.0 were published by run 51640619043 on 2026-12-24)
  or the manual `--publish` path.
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
