# voicego — Changelog

## Unreleased

- **ADR-0024 Phase 5: legacy migrated-engine cleanup.** Owner decision:
  keep `espeak-ng` in the main repo as the default engine, and remove the
  frozen in-repo legacy entries, recipes, scripts and dual-accept fixtures for
  the migrated `espeak`, `rhvoice`, `piper` and `piper-streaming` engines now.
  Removed the seven legacy lock entries (`rhvoice-source`, `rhvoice-data`,
  `espeak-native-source`, `espeak-data`, `piper-models`,
  `piper-streaming-source`, `piper-streaming-models`), legacy data/native
  build scripts (`build_espeak_data_asset.py`, `build_espeak_native.sh`,
  `build_espeak_plugin_bundle.py`, `build_rhvoice_data_assets.py`,
  `build_rhvoice_native.sh`, `build_piper_streaming_native.sh`,
  `piper_streaming_models.py`, the piper-streaming smoke/qualification
  fixtures), all four `cmd/voicego-engine-*/build_bundle_legacy.py` helpers,
  the classic espeak/RHVoice/piper `install-linux.sh` and
  `install_contract_test.sh` scripts, `scripts/plugin_coexistence_test.sh`,
  legacy builder flags (`build_plugin_catalog.py` `--espeak-bundle`/
  `--espeak-legacy-dir`/`--espeak-wrapper`, legacy recipes), the
  `installer-contracts` CI job and legacy Make/install targets, and the
  corresponding dual-accept tests/fixtures. Kept the external engine entries
  (`espeak` 1.1.0, `rhvoice` 1.1.0, `piper` 1.2.0, `piper-streaming` 1.1.0),
  all data asset contracts, the frozen schema-1 catalog inventory and
  `espeak-ng` unchanged; published older versions remain installable from
  immutable catalog assets. The lock now has 25 entries, 5 inputs and 72
  expected outputs, `validate --require-pinned` passes, and the planner
  reports `has_changes=false` against the current published catalog (no
  catalog publish). Added Phase 5/absence assertions in the Python suites and
  recorded targeted publish measurements alongside baseline run 52931146459
  (73.2 min / 197.6 job-min): `espeak` run 53051025754 11.1 min wall / 26.2
  job-min, `rhvoice` run 53118183137 12.1 min / 27.9 job-min, `piper` run
  53127173337 14.3 min / 36.7 job-min, `piper-streaming` run 53135328684
  11.6 min / 35.1 job-min.
- **ADR-0024 Phase 4: external Piper Streaming engine 1.1.0.** Replaced the
  in-tree cgo/ONNX Runtime/eSpeak backend in
  `cmd/voicego-engine-piper-streaming` (plugin version 1.1.0) with a thin
  plugin linking the pinned external static C ABI wrapper
  (`include/piper_streaming_tts.h`, `libpiper_streaming_tts.a`, C ABI 1.0)
  from `Ravino/voicego-engine-piper-streaming` `v0.1.0` (commit
  `8adf86c5dd7f75d0a996bac4d2c03aa025953a11`) plus the four declared runtime
  libraries (`libonnxruntime.so`, `libespeak-ng.so.1`, `libstdc++.so.6`,
  `libgcc_s.so.1`) under `lib/`; removed `ort.go`, `espeak_real.go`,
  `phonemizer.go`, `espeak_cache.go`, `scheduler.go`, `sanitize.go`,
  `rpath_real.go` and `third_party/onnxruntime/`, kept the stub backend,
  config schema, voice catalogue, params/cancel/backtrace/conformance coverage
  and native real-tag tests. Added `piper-streaming-engine` and
  `piper-streaming-voice-packs` lock entries and the 1.1.0 build-revision pin,
  the `piper-streaming-engine-release-v1` /
  `piper-streaming-voice-pack-release-v1` recipes, and the stdlib-only
  `scripts/build_piper_streaming_voice_assets.py` verifier for the immutable
  five-archive `voicepacks-v1` release (asset version 1.0.0, exact legacy
  bytes). Split streaming model archives stay hosted on the engine repository
  release (Option B: catalog data URLs point directly at
  `Ravino/voicego-engine-piper-streaming` `voicepacks-v1`; only
  `piper-streaming-data-manifest.json` is staged). Updated planner/assemble/
  verify/publish/smoke mappings (`plugin_catalog_metadata.py`,
  `plugin_catalog_plan.py`, `plugin_catalog_assemble.py`,
  `plugin_catalog_verify.py`, `plugin_catalog_base_release.py`,
  `plugin_catalog_smoke_stage.py`, `verify_stage.py`,
  `rewrite_smoke_catalog.py`, `fetch_piper_models.py`), removed
  `piper-streaming-tests` source staging in favor of the pinned engine input +
  selected voice archive contract/real-tag lane, and froze the legacy
  pre-1.1.0 `piper-streaming-source`/`piper-streaming-models` entries, recipes
  and scripts (`piper_streaming_models.py`,
  `build_piper_streaming_assets.sh`, `build_piper_streaming_native.sh`,
  `requirements-piper-streaming.txt`, `build_bundle_legacy.py`).
  `voicegod` still links no TTS library. Published in the signed catalog on
  2027-01-01 (run 53135328684; `plugin-index-v2.json` SHA-256
  `bf37605f26e8629b4531947dafbdfa469c4eaa04f582f2a965ed224bb8d1ad40`); the catalog also carries external
  `piper` 1.2.0 from the preceding run.
- **ADR-0024 Phase 3: external Piper engine 1.2.0.** Replaced the in-tree
  cgo Go-module sherpa-onnx backend in `cmd/voicego-engine-piper` (plugin
  version 1.2.0) with a thin plugin linking the pinned external static C ABI
  wrapper (`include/piper_tts.h`, `libpiper_tts.a`) from
  `Ravino/voicego-engine-piper` `v0.1.0` (commit
  `ada7419e8e946ffcb1ff3a29344009f52017d861`) plus the five declared runtime
  libraries (`libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so`,
  `libonnxruntime.so`, `libstdc++.so.6`, `libgcc_s.so.1`) under `lib/`; kept
  the stub backend, config schema, voice catalogue and
  params/mark/cancel/conformance coverage. Added `piper-engine` and
  `piper-voice-packs` lock entries and build-revision pin, the
  `piper-engine-release-v1`/`piper-model-release-v1` recipes and the thin
  `scripts/build_piper_voice_assets.py` verifier for the immutable five-archive
  `voicepacks-v1` release (asset version 1.1.0). Classic Piper model archives
  stay hosted on the engine repository release (Option B: catalog data URLs
  point directly at `Ravino/voicego-engine-piper` `voicepacks-v1`) while
  keeping the legacy model IDs, install paths, licenses and catalog
  requirements. Updated planner/assemble/verify/publish/smoke mappings
  (`fetch_piper_models.py`, `rewrite_smoke_catalog.py`, `verify_stage.py`),
  and froze the legacy pre-1.2.0 in-repo model/source recipes
  (`build_bundle_legacy.py`, `install-linux.sh`, `piper-models` lock entry).
  `voicegod` still links no TTS library.
- **ADR-0024 Phase 2: external RHVoice engine 1.1.0.** Replaced the in-tree
  cgo `libRHVoice.so.5`/callback/ringbuffer backend in
  `cmd/voicego-engine-rhvoice` (plugin version 1.1.0) with a thin plugin
  linking the pinned external static C ABI wrapper (`include/rhvoice_tts.h`,
  `libRHVoice_tts.a`) from `Ravino/voicego-engine-rhvoice` `v0.1.0` (commit
  `b216c73628e90ec2245b00ac7f595a9918db9796`); removed the bundled RHVoice
  runtime library requirement and shared library, kept the stub backend,
  config schema, voice catalogue, params/mark/cancel conformance coverage and
  the native real integration suite against the full catalog voice data.
  Added `rhvoice-engine` and `rhvoice-voice-packs` lock entries, the
  `rhvoice-engine-release-v1`/`rhvoice-voice-pack-release-v1` recipes, the
  thin `scripts/build_rhvoice_voice_assets.py` verifier for the immutable
  19-archive `voicepacks-v1` release (Russian language + 18 voices, version
  1.0.0, unchanged bytes/digests), catalog metadata/provenance (engine release
  URLs/revisions), planner/data-asset mappings, assemble/verify/stage
  dual-accept, and frozen legacy pre-1.1.0 recipes/scripts
  (`rhvoice-source`/`rhvoice-data` entries, `build_bundle_legacy.py`,
  `install-linux.sh`, `scripts/build_rhvoice_native.sh`,
  `scripts/build_rhvoice_data_assets.py`). `voicegod` still links no TTS
  library. Engine contract validation now allows explicit staticlib
  capitalization (`libRHVoice_tts.a`).
- **ADR-0024 Phase 1: external classic eSpeak engine 1.1.0.** Replaced the
  in-tree cgo `libespeak.so.1`/callback/ringbuffer backend in
  `cmd/voicego-engine-espeak` (plugin version 1.1.0) with a thin plugin linking
  the pinned external static C ABI wrapper (`include/espeak_tts.h`,
  `libespeak_tts.a`) from `Ravino/voicego-engine-espeak` `v0.1.0` (commit
  `9c85bc76e5414b1f76923fab8b3f4e2c7cae5b15`); removed the bundled `libespeak`
  runtime requirement and `lib/libespeak.so.1`, kept the stub backend, config
  schema, voice catalogue and native/params/mark/cancel conformance coverage.
  Added `espeak-engine` and `espeak-voice-packs` lock entries, the
  `espeak-engine-release-v1`/`espeak-voice-pack-release-v1` recipes, the thin
  `scripts/build_espeak_voice_assets.py` verifier for immutable
  `espeak-data-1.0.1.tar.gz` (`voicepacks-v1`), catalog metadata/provenance,
  planner/data-asset mappings, assemble/verify/stage dual-accept, and frozen
  legacy pre-1.1.0 recipes/scripts (`build_bundle_legacy.py`,
  `install-linux.sh`, `build_espeak_plugin_bundle.py`,
  `build_espeak_native.sh`, `build_espeak_data_asset.py`). `voicegod` still
  links no TTS library.
- **ADR-0024 Phase 0 shared contract enablers.** Added the shared engine
  contract allowlist (`scripts/engine_contracts.py`) with additive `c_name`,
  `runtime_libs` and `link_flags`; resolver, pinner, staticlib audit, native
  bundle helpers, plugin `build_bundle.py` templates and
  `build_native_bundles_container.sh` now handle hyphenated names
  (`piper-streaming` -> `piper_streaming`), stage/audit declared runtime
  libraries for piper/piper-streaming (SONAME, architecture, RPATH/RUNPATH,
  `DT_NEEDED` closure, GLIBC/GLIBCXX/CXXABI floors), and use the validated
  Debian 11 static C++ runtime link flags for rhvoice/espeak (fixture: no
  dynamic libstdc++/libgcc_s, max GLIBC 2.14). Added
  `configs/data-auto-bump-allowlist.json` and extended
  `plugin_catalog_bump.py`/`pin_voicepack_release.py` for fail-closed
  `voicepacks-vN` data-only auto-bumps (including mixed per-asset versions)
  without plugin version bumps, plus dual-accept lock/recipe tests. No catalog
  publish or published asset change in this phase.
- **Tremola engine v0.1.1 and voice pack 1.0.1.** Bumped the `tremola`
  engine plugin to 1.0.1 linking `Ravino/voicego-engine-tremola` v0.1.1
  (commit `614dc8c`, C ABI v1 unchanged), refreshed the pinned engine lock
  and build revision, and updated the recommended `tremola-voice-full`
  catalog data asset to 1.0.1 (same 14-file layout, 22050 Hz PCM; updated
  dictionaries and `frontend_tables.upper_alphabet`). `voicegod` still
  links no TTS library. Published in the signed catalog on 2026-12-31 (run
  52949389301; `plugin-index-v2.json` SHA-256
  `7fbf3fd029275f904355a4c846999c976b9365acf2f6c357fa5ecf47eed05c46`); the `tremola` 1.0.0 and `tremola-voice-full` 1.0.0
  archives remain published.
- **Tremola external engine plugin.** Added the `tremola` 1.0.0 engine plugin
  (`Ravino/voicego-engine-tremola` v0.1.0 staticlib, C ABI v1, ten Russian
  character voices with default `diktor`, early streaming defaults, full
  rate/pitch/volume/timbre/tuning/dictionary controls) with pinned
  `tremola-engine`/`tremola-voice-packs` lock entries, resolver/audit support,
  catalog metadata, the recommended `tremola-voice-full` 1.0.0 data asset
  (`tremola-voice-pack-release-v1` builder), contract/real/race tests, a
  Tremola SSIP smoke script and catalog workflow/smoke wiring. `voicegod`
  still links no TTS library.
- **Kadet external engine plugin and Newfon 0.6.0 migration.** Added the
  `kadet` 1.0.0 engine plugin (`Ravino/voicego-engine-kadet` v0.1.0 staticlib,
  C ABI v1, voice `egor`, early streaming defaults, full rate/pitch/volume,
  language/variant/dictionary/pause controls) with pinned
  `kadet-engine`/`kadet-voice-packs` lock entries, resolver/audit support,
  catalog metadata, the recommended `kadet-voice-egor` data asset and
  catalog smoke wiring. Rewrote `cmd/voicego-engine-newfon` to the external
  engine model at plugin version 0.6.0 (`Ravino/voicego-engine-newfon` v0.1.0
  staticlib, `newfon_real` tag, `newfon_tts_core_version()`), removed the
  `newfon-source`/`newfon_rulex_library` build path and legacy source
  installer, retained the `newfon-rulex-data` 0.5.0 catalog asset and four
  voice names/config, and staged upstream license notices; added a hidden
  C23 `strtol` compatibility shim so the pinned Newfon static library links on
  the Debian 11/glibc 2.31 catalog builder. Added native, conformance, parity,
  startup/shutdown and smoke coverage for both engines; `voicegod` still
  links no TTS library. Published in the signed catalog on 2026-12-30 (run
  52832296402; `plugin-index-v2.json` SHA-256
  `363c4ae06db6735b77478b327168622c9730e8e7d8567d795a473d0f15da5155`).

## v2.8.8 — 2026-12-30

- **Engine health resilience under host CPU load (ADR-0022).** Health and
  spawn timeouts are now classified as soft load failures instead of hard
  crashes: the daemon detects its own scheduling starvation from timer
  lateness/overshoot, jitters health probes with consecutive-failure
  hysteresis, and moves timeout-class failures into a recoverable quarantine
  with capped exponential backoff without consuming hard crash/recovery
  budgets or entering terminal `DEAD`. Initial handshake timeouts are
  recoverable, the systemd watchdog is gated on daemon liveness plus
  `Supervisor.Alive()` with notify retries on a write deadline, and new
  health/timeout metrics and logs expose starvation and recovery.
- **Dynamic effective default engine with transient fallback.** The effective
  default engine is resolved dynamically instead of being fixed at startup:
  when the configured default engine (espeak-ng) is transiently unavailable
  or `RESTARTING` at boot, the daemon temporarily falls back to the first
  available engine instead of permanently resolving to it, and reverts to the
  configured default once it recovers.
- **Test flake fixes.** The ALSA cancel tests use deterministic wait
  synchronization instead of fixed sleeps/frozen-clock assumptions, and the
  pause tests assert RESUME `212`/resumed-event ordering independently so CI
  load no longer flakes `TestServer_PauseResumeAllScope`.

## v2.8.7 — 2026-12-28

- **Engine state metrics survive reload replacement.** A config reload that
  replaces engine supervisors now carries forward the current engine state
  metric series instead of publishing stale `dead` labels (for example
  `largo=dead` or `piper-streaming=dead`) for engines that are actually
  running after the reload.
- **Largo external engine plugin.** Added the Largo 1.0.0 engine
  (`Ravino/voicego-engine-largo` v0.2.0, Lina/Dan LGP1 voice packs as
  recommended catalog data assets), with catalog publish wiring and an
  increased catalog smoke-container tmpfs for the voice packs.
- **Faster asset archive extraction.** Asset archives are extracted in a
  single decompression pass instead of two, roughly 1.7× faster in the catalog
  smoke path, with a follow-up fix for the extractor's error declaration.
- **Perf gate stability.** The E2E first-sink-write performance gate now
  checks the median instead of the noisy p99 latency.

## v2.8.6 — 2026-12-28

- **External engine repository support and Granit, Lumen, Vesper and Zarya
  engine plugins.** Added pinned external-engine resolver/audit/pin tooling,
  schema-2 catalog voice data assets from the `voicepacks-v1` release, and the
  initial Granit 1.0.0 pilot with its signed local bundle flow; added the
  Lumen, Vesper and Zarya engine plugins with `voicego-engine-lumen` pinned to
  engine v0.1.2 (early streaming) and `voicego-engine-vesper` pinned to v0.1.1
  / `voicego-engine-zarya` v0.1.0. The catalog publish workflow and smoke
  scripts cover the new external engines and every Granit voice default.
  Added the Largo 1.0.0 external engine (`Ravino/voicego-engine-largo`
  v0.2.0, Lina/Dan LGP1 voice packs as recommended catalog data assets).
- **Writable engine cache and XDG-cache install staging.** Shipped systemd
  user units now set `CacheDirectory=voicego` (`%C/voicego`) so engines with
  cache views (Vesper) start under `ProtectHome=read-only`, and plugin
  install/asset extraction stages under `$XDG_CACHE_HOME/voicego/tmp` instead
  of shared `/tmp` (honoring a usable explicit `TMPDIR`, falling back on
  unusable overrides). Added `GOMEMLIMIT=36MiB` to the shipped and
  packaged/hardened units with its evaluation report.
- **Plugin version bumps for changed catalog bundles.** Bumped espeak 1.0.4,
  espeak-ng 1.0.2, rhvoice 1.0.4, newfon 0.5.1, piper 1.1.1,
  piper-streaming 1.0.2 and granit 1.0.1, and pinned their build revisions in
  `plugins/build-revisions.json`. The CLI host-version fallback reports 2.8.6.
- **SDK and SSIP client fixes.** `pkg/sdk/engine` closes the sink under its
  mutex before `Synthesize` returns so a late callback cannot race teardown,
  and the SSIP client scales the `SPEAK` write deadline with payload size so
  large utterances no longer hit a fixed timeout.
- **Installer, test and tooling hardening.** `scripts/install_release.sh`
  validates the `--version` argument and required tools; project-local temp
  root guards/defaults were hardened; pause integration and recovery tests
  were synchronized against fixture races; catalog publish tooling prepares
  its scratch root first and CI skips unnecessary runs on docs-only changes.

## v2.8.5 — 2026-12-25

- **Per-module underrun labels, SIGHUP `auto` re-probe and piper×ALSA crackle
  fix.** `voicegod_sink_underruns_total{module,kind}` now breaks underruns
  down by configured output endpoint (`module`) and backend kind (`kind`)
  while the unlabeled aggregate series is kept for existing scrapes/logs; the
  labeled series are bounded by loaded endpoints/backend kinds and sampled on
  the 1 s tick, on release and once after handle Close. A committed SIGHUP
  reload re-probes `auto` sink candidates from the fixed order and resets
  sticky auto choices so the next request picks the new probe result (no
  mid-utterance switch); explicit sinks never fall back. ALSA Variant-C
  S16→S16 resampling now applies the −3 dB anti-clip headroom *before*
  libsamplerate instead of after, so inter-sample overshoot is no longer
  clamped at ±full scale — the root cause of mild piper crackling (on a hot
  16 kHz piper-like signal the old order pinned 1112 SRC output samples at
  the int16 rail; the fixed order has 0). `docs/DEPLOYMENT.md`,
  `docs/CONFIG.md` and `DESIGN_OBSERVABILITY.md` document the behaviour.
- **`BLOCK` grouping (G7) implemented (ADR-0009 §7, ADR-0002 §7).** `BLOCK
  BEGIN`/`BLOCK END` use a per-connection `blockGID` from a server-wide
  monotonic source and reply `260 OK INSIDE BLOCK`/`261 OK OUTSIDE BLOCK`
  (`330` already inside, `331` already outside); messages snapshot
  `Request.GroupID`. `332 ERR NOT ALLOWED INSIDE BLOCK` gates the
  probe-confirmed in-block matrix (top-level `HISTORY`, `STOP`, `CANCEL`,
  `PAUSE`, `RESUME`, `LIST`, `GET`, `HELP` and `SET`
  `PRIORITY`/`CLIENT_NAME`/`OUTPUT_MODULE`/`SPELLING`), while `BLOCK`,
  synthesis verbs, `HELLO`, `QUIT`/`BYE`, `X-*` and other `SET` parameters
  stay allowed. Equal-priority `TEXT`/`NOTIFICATION` admission is
  group-aware: standalone requests replace all same-priority pending/active
  requests, block members keep same-group FIFO and evict different-group
  requests, and one `703` is emitted per evicted pending victim (documented
  divergence from stock's silent drop for block-member admission). An
  incoming `NOTIFICATION` while a non-`NOTIFICATION` is active is admitted
  and canceled immediately (`225` before `703`, no `701`). The session
  default priority changes from `TEXT` to `MESSAGE` (stock parity). Q4 was
  closed with a stock speech-dispatcher 0.12.0 probe
  (`scripts/probe_speechd_q4.py`); strict-higher `types.Preempts` parity
  remains a follow-up. See `SSIP_VERBS.md` and `docs/WIRE_DIVERGENCES.md`.
- **Performance: piper-streaming and engine first-PCM.** `piper-streaming`
  1.0.1 (the published catalog still carries 1.0.0 until the next catalog
  publish) caches the selected process-global eSpeak voice state (skips
  `espeak_SetVoiceByName` when voice and data dir are unchanged, ~1.7–2.5 ms
  per utterance on repeated speech), lowers the hybrid whole-decode threshold
  from 2.5 s to 1.0 s guard-railed to `[0.8, 1.5]` s (model-derived; ~50 %
  lower worst-case short-utterance first-PCM), and defaults `load = "eager"`
  (also `engine_defaults.load = "eager"` in the manifest), warming the
  default/first voice bundle and ONNX Runtime session off the first SPEAK at
  the cost of ~0.8 s added boot time and ~90 MiB resident. The ring-buffer
  consumer poll drops from 1 ms to 100 µs in espeak-ng, espeak and rhvoice.
  A lazy never-spawned default engine now gets startup sink prewarm at the
  static mono `S16LE` format without being spawned. Measured
  CPU-feature/SIMD/PGO work shows no upside on current evidence (our Go code
  is cold in profiles, libsamplerate costs ~0.33 % of one core, and the
  bundled ONNX Runtime already runtime-dispatches AVX2/AVX-512).
- **RPM packages, online `install.sh`, arm64 core releases.** Releases now
  include Fedora/RHEL-family RPM packages (`voicego-<ver>-1.<rpmarch>.rpm`
  default and `voicego-upx-<ver>-1.<rpmarch>.rpm`, `x86_64`/`aarch64`), a
  per-release `install.sh` asset (`curl -fsSL
  https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh`
  detects `x86_64`/`amd64` and `aarch64`/`arm64`, verifies SHA-256 and runs
  the matching default tarball installer), and arm64 core builds/packages:
  `arm64` tarballs (default and UPX), `.deb` `arm64` and RPM `aarch64`. Arch
  packages remain `x86_64`-only. CI adds the `newfon` data-asset builder test
  to the native lane and runs the pinned build-revision reachability test
  with `fetch-depth: 0`; the `espeak-ng-data` catalog asset is aligned as
  `recommended: true`. Tests and scripts use a project-local temp root
  (`tmp/`, Makefile `TEST_TMP_ROOT`/`TMPDIR`) instead of `/tmp`.
- **Tests and tooling.** Added the opt-in dummy-`jackd` live-test lane
  (`scripts/test_jack_dummy_live.sh`, starts private disposable `jackd -d
  dummy` servers, skips when jackd/native headers are absent) and the
  reusable speech-dispatcher Q4 probe (`scripts/probe_speechd_q4.py`);
  documentation updated across `docs/INSTALL.md`, `docs/DEPLOYMENT.md`,
  `docs/CONFIG.md`, `docs/ENGINES.md`, `SSIP_VERBS.md`,
  `docs/WIRE_DIVERGENCES.md`, ADR-0002 §7 and ADR-0009 §7.

## v2.8.4 — 2026-12-25

- **Unpacked default release, optional minimal UPX variant.** Default release
  artifacts are no longer UPX-packed and keep their existing artifact and
  package names; an additional minimal-size UPX variant ships alongside as
  `voicego-<ver>-linux-<arch>-upx.tar.gz` and package `voicego-upx`
  (`Provides`/`Conflicts: voicego`). Both variants share the source snapshot,
  SBOM, `SHA256SUMS` and sidecars, and `build-info.txt` records `variant=`
  and `upx=`. The default build never invokes UPX; `scripts/release_check.sh`
  enforces the packed or unpacked state per variant (local escape
  `UPX_CHECK=0`), and the Makefile rejects conflicting `RELEASE_VARIANT` /
  `RELEASE_UPX` values. Unpacked binaries start immediately instead of paying
  ~0.6 s of UPX decompression per CLI invocation, noticeable in shell
  completion; UPX remains for space-constrained installs. `docs/INSTALL.md`,
  `docs/DEPLOYMENT.md`, `README.md` and the packaging/scripts READMEs describe
  the variants.
- **Single catalog index fetch during `voicego plugin install`.** The catalog
  index is fetched once per install and reused for recommended-asset
  planning, install, dry-run and `--file` paths, removing a duplicate
  download; offline and 404 fallback behavior is unchanged.

## v2.8.3 — 2026-12-24

- **New `voicego say` command.** `voicego say [options] [--] [text...]` speaks
  text through the running `voicegod` daemon over its SSIP UNIX socket and waits
  for completion — no `spd-say` or libspeechd setup needed. Text comes from
  arguments, a lone `-`, or piped stdin (one trailing newline stripped; must be
  valid UTF-8 with no NUL bytes, at most 1 MiB per SPEAK data line and 4 MiB
  total); per-request `--engine`, `--language`, `--voice`, `--rate`, `--pitch`,
  `--volume`, `--priority`, `--socket` and `--timeout` apply to the session
  without changing daemon config. `--json` prints one result object with the
  message id and 7xx events. Timeout and signals send `CANCEL self`; exit codes
  are 0 spoken, 1 SSIP error/canceled/interrupted, 2 usage/input, 3 config
  validation/load error, and 4 daemon unavailable or timeout. Documented in
  `docs/CLI.md` §8.
- **Add separate `piper-streaming` engine plugin with pre-split ONNX
  streaming model assets (ADR-0020).** `piper-streaming` 1.0.0
  (`voicego-engine-piper-streaming`, `min_voicego: 2.8.0`) uses the direct
  ONNX Runtime 1.24.4 C API and eSpeak NG 1.52.0 phonemization, with a hybrid
  scheduler that decodes short utterances whole and streams longer ones in
  overlapping 12-frame-context windows. Five qualified pre-split model assets
  (`en_US-amy-low`, `en_US-lessac-medium`, `ru_RU-dmitri-medium`,
  `de_DE-thorsten-medium`, `ru_RU-irina-medium`) ship as
  `piper-streaming-<voice_id>-1.0.0.tar.gz` catalog assets in the signed v2
  catalog (published 2026-12-24, publish run 51640619043); the r5
  qualification passed all five voices under the p95 RTF
  gate. The existing `piper` plugin is unchanged, and streaming is selected
  explicitly.
- **CLI download progress indicator.** `voicego plugin install`, `plugin
  asset install`, auto-prepared required voice/data assets, updates and catalog
  fetch now show a throttled single-line TTY progress display with percent,
  bytes and transfer rate (spinner and elapsed time when the size is unknown).
  JSON, quiet and non-TTY output are unchanged.
- **CI/CD publish pipeline optimizations.** The catalog publish workflow now
  runs `data-assets`, `quality-gate` and `piper-streaming-tests` in parallel
  before assembling the unsigned catalog, runs read-only `verify-reproduce`
  in parallel with smoke, and leaves the protected `sign-publish` job
  unchanged (smoke containers are unchanged). Lock-pinned input caches and pip
  caches are used only in safe, read-only-aware form. CI splits stub `test`
  and `race` into separate jobs while preserving the required `test / race`
  check name.

## v2.8.2 — 2026-12-24

- **Core CLI fixes.** Patch release bundling the plugin CLI dry-run preview
  staging and asset download timeout fixes below; no SSIP or plugin contract
  change.
- **Weekly catalog watch drift reports and triage.** `plugin_upstreams.py
  watch` now isolates per-entry API/parse errors (`status: "error"`, top-level
  `errors`, `error_entries`, `pending_pin`), supports `--entry` for a single
  lock entry, adds `tag_pattern` and `asset_watch: "pinned-only"` lock
  metadata, and reports tag/commit moves as well as asset differences with
  bounded, Markdown-sanitized output. The weekly workflow validates the lock
  with `--require-pinned`, uploads a report even for unchanged or partially
  errored runs (plus a failure notice when the watch job fails), keeps the
  single tracking issue updated across changed, errored, unpinned or failed
  runs, fails closed on validation or watch errors, closes a stale issue after
  a clean run, and gives `issues: write` only to the report job.
- **Plugin CLI dry-run and download robustness.** Dry-run previews of fresh
  catalog installs stage the verified bundle so bundled runtime requirement
  preflight sees the same files as a real install and remove the temporary
  extraction afterwards. Asset downloads use a size-scaled total budget plus
  an idle-progress timeout instead of a fixed client-wide timeout (catalog
  fetches keep `DefaultIndexTimeout`), distinguish caller cancellation from
  the download budget in errors, and remove partial files on failure or
  cancellation.
- **Classic eSpeak 1.48.15 bump.** Classic `espeak` plugin 1.0.2 (pin
  `a391f72fa082bc998fea4d1a4be338fb3ca568d1`) and `espeak-data` 1.0.1 are
  built from Debian eSpeak 1.48.15+dfsg-4 (upstream 1.48.04 -> 1.48.15+dfsg-4;
  asset `espeak-data-1.0.1.tar.gz`, sha256
  `08b56656b6ea1b39baca3ce74a32c2cc6e3a690a7349a6f62aa1524e2498c2bb`), with
  the lock, build-revision pins and 2.8-line catalog refresh updated.

## v2.8.1 — 2026-12-24

- **2.8-line plugin catalog additions (ADR-0019 Addendum 1).** Core additive
  contract: a new `data` requirement kind, the `espeak_ng_data` schema-2 layout
  validator, binding seeds replacing blank or placeholder template keys for
  data and voice-data requirement kinds (model paths such as piper's
  `models_path` keep template values; unresolved `~` binding roots are
  skipped), type
  checks for data requirement paths and a `2.8.1` development-host fallback
  version. Catalog content: `newfon` 0.5.0 is a schema-2 binary-only bundle
  (`lib/librulexdb-newfon.so.2`, RUNPATH `$ORIGIN/lib:$ORIGIN`) with an
  optional `newfon-rulex-data` 0.5.0 data asset installed at `rulex`; the
  engine gains `data_path` (seeded by the catalog binding; an explicit
  `rulex_dictionary` still wins) and `use_rulex` now defaults to `false` (no
  `use_rulex` seed). `espeak-ng` 1.0.0 joins the catalog as a schema-2 plugin
  with `espeak-ng-data` 1.0.0 (recommended; installed into `espeak-ng-data`
  and bound to `voice_data_path`). Three curated piper models
  (`en_US-lessac-medium`, `ru_RU-dmitri-medium`, `de_DE-thorsten-medium`) are
  added with `recommended: false`, leaving recommended defaults unchanged.
- **Multi-arch catalog artifacts.** Catalog builds and the smoke/publish matrix
  now cover Linux `amd64` and `arm64`: native bundles are built per arch on
  hosted `ubuntu-24.04` and `ubuntu-24.04-arm` runners, data/catalog and smoke
  tools are staged per arch, the smoke matrix runs arm64 on Debian 11/12/13
  and Ubuntu 20.04/22.04/24.04 (Mint smoke remains amd64-only; Mint and Arch
  arm64 rows are omitted), and the three added piper models use an
  arch-neutral `universal` (`any`/`any`) variant (the two existing models keep
  `linux-amd64`). Core release `arm64` packages are still deferred
  (`release.yml` remains amd64-only).
- **`min_voicego: 2.8.1` gating.** `newfon` 0.5.0 and `espeak-ng` 1.0.0 are
  gated on core `min_voicego: 2.8.1`, because 2.8.0 hosts reject the `data`
  requirement kind and the `espeak_ng_data` validator. Publish the voicego
  2.8.1 core release before dispatching the catalog workflow; 2.8.0 hosts
  keep the previously published catalog, and a 2.8.0 host must upgrade core to
  2.8.1 before installing or updating `newfon` or `espeak-ng` from the
  refreshed v2 catalog (the refreshed index no longer emits `newfon` 0.4.0).
  RHVoice English voices are postponed (license uncertainty and pitch-mod
  gap); RHVoice Russian catalog content is unchanged.
- **Pinned plugin build revisions (ADR-0019 Addendum 2).**
  `plugins/build-revisions.json` pins the 40-hex source revision per
  `(engine, plugin_version)` (`espeak` 1.0.1, `piper` 1.1.0, `rhvoice` 1.0.2
  -> `69ac131…`; `newfon` 0.5.0, `espeak-ng` 1.0.0 -> `571f5c5…`), resolved
  by `scripts/plugin_build_revisions.py resolve --engine E --repo DIR`. The
  catalog builder adds `--revision-pins PATH` and fail-closed
  `--require-pinned-revisions` (rejects missing/malformed pins and explicit
  `--revision`; prebuilt espeak archives must carry the pinned
  `source.revision`); the publish workflow resolves per-engine pins in
  `build-native` and all five catalog builds use `--require-pinned-revisions`
  instead of `--revision "${GITHUB_SHA}"`, so immutable versioned
  `plugin-catalog` assets reproduce byte-identically across commits. Explicit
  `--revision` remains a local/test override; catalog metadata
  `source_revision` (upstream provenance) is unchanged.

## v2.8.0 — 2026-12-23

- **Plugin data assets (ADR-0019 Phase 2) and catalog automation (Phase 4).**
  Schema-2 catalog metadata now includes RHVoice Russian language data
  (`rhvoice-lang-ru`) and 18 voices (`rhvoice-voice-<slug>`; `irina`
  recommended with `CC-BY-NC-ND-4.0` nonfree metadata, others unknown) and
  classic eSpeak data (`espeak-data`, `GPL-3.0-or-later`), alongside piper
  models; `newfon` remains asset-less schema-1. Adds structured layout
  validators (`generic_tree`, `piper_vits`, `rhvoice_data`, `espeak_data`),
  catalog-provider preflight and binding-root seeding for `rhvoice_data`/
  `espeak_data`, RHVoice `initial_default` voice seeding (absent keys only),
  data build recipes `scripts/build_rhvoice_data_assets.py`
  (`rhvoice-data-build-v1`) and `scripts/build_espeak_data_asset.py`
  (`espeak-classic-data-build-v1`), schema-2 manifests from
  `scripts/build_plugin_catalog.py` for `rhvoice`, `piper` and classic
  `espeak` and from `scripts/build_espeak_plugin_bundle.py`, and repeatable
  `--data-manifest ENGINE=PATH` required for `rhvoice`/`espeak`. Review fixes:
  `--purge` keeps runtime config (with a warning) for schema-2 and
  asset-ledger plugins, allowing deletion only of unchanged legacy asset-less
  schema-1 config; purge guards cover still-seeded values and the last healthy
  catalog provider; `asset verify` checks the recorded artifact/layout pin;
  fresh plugin+asset installs join one journaled transaction and reload once;
  catalog staging copies are atomic. License metadata remains display-only.
  Phase 4 adds `plugins/upstreams.lock.json`, `scripts/plugin_upstreams.py
  validate|watch`, `.github/workflows/plugin-catalog-watch.yml` and
  `plugin-catalog-publish.yml` (protected sign-publish environment, immutable
  versioned-asset upload checks, schema-2 index rewrite only), and
  [`docs/PLUGIN_CATALOG_AUTOMATION.md`](docs/PLUGIN_CATALOG_AUTOMATION.md).
  The checked-in `plugin-catalog-publish.yml` now implements the five-stage
  chain `verify-lock` → `build-native` → `build-data-and-catalog` → `smoke` →
  `sign-publish` (protected `plugin-catalog` environment), with
  `contrib/build/smoke-images.lock` pinning 10 images (Debian 10 negative,
  Debian 11/12/13, Ubuntu 20.04/22.04/24.04, Mint 21/22, Arch positive).
  The smoke matrix was verified locally in isolated `--network none`
  containers: all nine positive distros passed install, config seed, SSIP and
  PCM checks (including piper) and Debian 10 refused before download for the
  unmet glibc requirement; the workflows have not run on GitHub-hosted runners.
  Fixes included portability of symlinked host libc probes, piper's distributed
  template leaving `default_voice`/`default_language` to absent-key catalog
  seeding, the piper install-test schema-2 `plugin.json`, non-purge
  remove/reinstall asset-option comparison and staging, and the schema-2
  legacy installer layout: piper, RHVoice and classic espeak installers now
  stage each engine under its own private `plugins/<engine>/` directory with a
  private `lib/` and a flat activation symlink, removing the shared
  `plugins/lib` overwrite; `make plugin-coexistence-test` verifies side-by-side
  installation of those bundles alongside the four `*-install-test` installer
  contract targets. The 2.8 catalog bundles use bumped versions to avoid
  collisions
  with the frozen legacy schema-1 release inventory (`espeak-1.0.0`,
  `rhvoice-1.0.1`, `piper-1.0.0`, `newfon-0.3.0`, their `.sha256` sidecars and
  `plugin-index.json(.sig)`): classic espeak 1.0.1, RHVoice 1.0.2, piper 1.1.0
  and newfon 0.4.0. The first schema-2 publish verifies those legacy bytes,
  adds schema-2 assets/index-v2/`SHA256SUMS`, rejects colliding names and
  never overwrites them. No 2.8 catalog was released or pushed, and license
  metadata is display-only (no license gate).

  > Later note (2026-12-24): `plugin-catalog-publish.yml` ran green on
  > GitHub-hosted runners (run 51449613263 on commit `69ac131`, all five
  > stages including the 10-image smoke matrix and protected `sign-publish`)
  > and published the signed schema-2 catalog on the `plugin-catalog` release
  > for v2.8.0 — 24 release-hosted assets (`espeak` 1.0.1, `rhvoice` 1.0.2,
  > `piper` 1.1.0, `newfon` 0.4.0 and language/voice/data assets) plus
  > `SHA256SUMS`, alongside the 10 unchanged frozen legacy schema-1 assets.
  > The `voicego-v2.8.0` release was published (release.yml run 51453667722).

- **Bundled native plugin libraries and cross-distro host selection
  (ADR-0019 Phase 3).** Native engine bundles now ship private libraries under
  `lib/` at the bundle root (`$ORIGIN/lib:$ORIGIN` engine RUNPATH, `$ORIGIN`
  for bundled libraries; no RPATH, absolute paths, system libstdc++/libgcc_s
  or bundled glibc). `scripts/elf_audit.py` enforces the allowed external
  glibc-only DT_NEEDED set and emits `host-requirements.json`;
  `scripts/build_rhvoice_native.sh` and `scripts/build_espeak_native.sh` build
  deterministic, stripped engines, and
  `scripts/build_native_bundles_container.sh` builds inside a digest-pinned
  Debian 11 (glibc 2.31) image with `SOURCE_DATE_EPOCH`, `--network none`,
  read-only root and only `/work` mounted. Makefile bundle targets default to
  container mode (`NATIVE_BUNDLE_MODE=container`, local legacy mode `local`)
  for `espeak`, `rhvoice`, `piper` and `newfon`. Built bundles: classic eSpeak
  1.0.1 (glibc 2.29, bundled `libespeak.so.1`), RHVoice 1.0.2 (glibc 2.29,
  bundled `libRHVoice` plus libstdc++/libgcc_s), piper 1.1.0 (glibc 2.18,
  bundled sherpa-onnx/ONNX Runtime plus libstdc++/libgcc_s) and Newfon 0.4.0
  (glibc 2.27, bundled `librulexdb-newfon.so.2`, schema-1 manifest), each with
  byte-identical repeated builds. Host compatibility selection is
  deterministic and fail-closed: the pure-Go probe reports arch, glibc,
  GLIBCXX max and kernel, the oldest compatible artifact wins, incompatible
  selections fail before download with `unmet` reasons, and `info`/views show
  chosen and rejected artifacts.
- **Plugin CLI install flow, filters and apt-style views.** `plugin install`
  installs recommended compatible assets by default (piper
  `ru_RU-irina-medium`; RHVoice Russian language + `irina`; classic eSpeak
  `espeak-data`): in a TTY it previews the asset plan and asks `Install
  recommended assets?` `[Y/n]` (Enter accepts; declining installs the engine
  only and prints the follow-up `voicego plugin asset install <engine>
  --recommended` command), non-TTY auto-installs them, and `--json` never
  prompts. New selectors `--recommended`, `--language LANG`, `--voice NAME`
  join `--asset`, `--all-assets`, `--asset-kind`, `--install-option` and
  `--no-assets`; explicit selection replaces the recommended set and conflicts
  are usage errors (exit 2). Fresh plugin+asset install is one journaled
  transaction with a single daemon reload; seeds write only absent keys and
  skipped seeds are reported (`Seeds skipped:` / `seeds_skipped`); asset update
  never reseeds. `plugin asset list` makes `[engine]` optional and accepts
  `--kind`, `--installed`, `--compatible`, `--recommended`, `--language`,
  `--voice`, `--query`, `--offline`; `asset install` adds `--language` and
  `--voice` selectors, prompts `Install the selected assets?` `[y/N]` in a TTY
  (default No; decline is `aborted`, exit 1) and requires explicit ids or
  `--yes` non-interactively. `plugin search` and `plugin list` add `--kind`,
  `--language`, `--voice`, `--compatible`, `--assets`, `--query`; views show
  descriptions, voices, assets, license and provenance, size, host
  requirements, compatibility/unmet and rejected artifacts. JSON stays
  additive (existing fields kept; `host_requirements`, `license*`, `source_*`,
  `build_recipe`, `size`, `compatible`, `unmet`, `rejected`, `chosen`,
  `asset_count`, `voices`, host and warnings added). Asset commands manage
  only install-time trees/ledger/absent-key seeds and never edit existing
  runtime config.
- **Real upstream pins, resolver and catalog builder inputs.** The lock file
  now pins all upstream inputs (6 entries, 27 inputs, 23 expected outputs,
  0 `needs_pin`; `scripts/plugin_upstreams.py validate --require-pinned`
  passes). Adds `scripts/pin_plugin_inputs.py` and
  `scripts/resolve_plugin_inputs.py data|native` (fail-closed on missing,
  unpinned, tampered or unsafe inputs; optional `resolution.json`), and catalog
  builder `--host-requirements ENGINE=PATH` and `--data-manifest ENGINE=PATH`
  support with `min_voicego` 2.8.0 for schema-2 catalogs. Frozen v1
  `plugin-index.json(.sig)` remains untouched; 2.8 artifacts are distributed
  from the fixed `plugin-catalog` GitHub Release with signature and SHA-256.
- **2.8 e2e checks and documentation.** `scripts/test_plugin_2_8_e2e.py`
  covers ELF-audit negatives, lock fail-closed resolution, archive/catalog
  determinism and frozen legacy schema-1 byte preservation. Updated
  [`docs/CLI.md`](docs/CLI.md),
  [`docs/PLUGIN_DISTRIBUTION.md`](docs/PLUGIN_DISTRIBUTION.md),
  [`docs/PLUGIN_CATALOG_AUTOMATION.md`](docs/PLUGIN_CATALOG_AUTOMATION.md),
  [`docs/ROADMAP.md`](docs/ROADMAP.md) and the ADR-0019 implementation note
  for the 2.8 flow and bundle/publish contracts.
- **Unified plugin assets contract, Phase 1 (ADR-0019).** Schema-2
  `plugin.json` manifests (`runtime_config`, asset kinds, binding, layout
  validators, install options, seeds) and a schema-2 catalog
  `plugin-index-v2.json(.sig)` signed over `voicego-plugin-index-v2\n`; the
  legacy schema-1 `plugin-index.json(.sig)` remains frozen for shipped 2.7.x
  clients and the new CLI has no v1 reader. Catalogs declare plugin-level
  asset descriptors with per-artifact `host_requirements`; the pure-Go host
  probe deterministically selects the oldest compatible artifact and fails
  closed. License/provenance fields are mandatory displayed metadata and never
  block selection, installation or recommendation. Adds canonical `voicego
  plugin asset list|install|update|remove|verify <engine>` and asset flags
  (`--asset`, `--all-assets`, `--no-assets`, `--asset-kind`,
  `--install-option`, `--refresh-assets` on update); `plugin model` and
  `--model`/`--all-models`/`--no-models` are removed with no compatibility
  shim, and `plugin ext` is reserved. Curated piper models
  (`ru_RU-irina-medium` recommended, `en_US-amy-low`; piper plugin 1.1.0)
  install as assets under the effective `models_path`; state is tracked in
  `$XDG_STATE_HOME/voicego/assets/<engine>.json`, downloads require a verified
  catalog signature and consent (`--yes`, with `--dry-run`/`--offline`), and
  archives are cached and re-verified by SHA-256. Local piper model trees from
  2.7.x are reported `unmanaged` and left untouched; modified trees conflict
  unless forced. Install-time selections and seeds are separate from runtime
  config: seeds apply once through configedit only to absent keys and never
  overwrite user values; asset remove/purge warns and requires `--force` when
  a seeded value still references the removed tree. Legacy `build_bundle.py`
  local builds and `install-linux.sh` scripts for piper, RHVoice and classic
  espeak use schema-2 bundles and remain for the local source flow (see the
  v2.8.0 installer layout fix above); Newfon keeps a schema-1 manifest.
- **Installed-state parity in plugin views.** `voicego plugin
  search`/`list`/`info` share one classifier: `installed` is true for both
  ledger-managed and discovered binaries; JSON adds `managed` and `status`
  (search also `installed_version`); text renders `installed <ver>
  (unmanaged)` and broken, pending, root-config and available states
  consistently, so search no longer shows unmanaged installs as not installed.
- **Stock Orca compatibility: `SET OUTPUT_MODULE default`.** Setting the
  output module to `default` now resets the session to the configured default
  engine, fixing stock Orca 48.1 `--speech-system speechdispatcherfactory`
  (which sends `default` and previously got `312`); unknown engine names are
  still rejected. See [`SSIP_VERBS.md`](SSIP_VERBS.md) and
  [`docs/WIRE_DIVERGENCES.md`](docs/WIRE_DIVERGENCES.md).
- **Orca isolated smoke validation.** Orca 48.1 passed an isolated end-to-end
  smoke test for both the `contrib/orca` add-on and stock
  `speechdispatcherfactory` against a test daemon. Real audio, desktop
  sessions, AT-SPI apps and GUI/braille remain untested.
- **Documentation.** Updated [`docs/PLUGIN_DISTRIBUTION.md`](docs/PLUGIN_DISTRIBUTION.md),
  [`docs/CLI.md`](docs/CLI.md), [`docs/PLUGIN_DEV.md`](docs/PLUGIN_DEV.md),
  [`docs/ENGINES.md`](docs/ENGINES.md), [`README.md`](README.md),
  [`docs/ROADMAP.md`](docs/ROADMAP.md) and
  [`docs/adr/0019-plugin-assets-contract.md`](docs/adr/0019-plugin-assets-contract.md)
  for plugin assets (ADR-0019), installed-state parity, Orca validation and
  the schema-2 legacy installer layout/coexistence fixes.

## v2.7.3 — 2026-12-23

- **RHVoice plugin 1.0.1.** Repeated `Cancel` for an already-cancelled
  utterance now returns `accepted=false` instead of failing intermittently
  during conformance/install; the rebuilt RHVoice bundle is published in the
  `plugin-catalog` release.

## v2.7.2 — 2026-12-23

- **Shell completion.** Adds `voicego completion bash|zsh|fish` and the hidden
  `__complete` protocol with local-only dynamic completion values, including
  plugin subcommand completion; tested with bash, zsh and fish. See
  [`docs/CLI.md`](docs/CLI.md).
- **Published signed plugin catalog.** The default catalog is live on the
  GitHub release tag `plugin-catalog`, signed with Ed25519 key id
  `voicego-catalog-2026`, with espeak (classic) 1.0.0, RHVoice 1.0.0, Piper
  1.0.0 and Newfon 0.3.0 bundles. Release builds embed the official trust key
  from the release-workflow repository variables (or Makefile build
  variables), so `voicego plugin search/info/install/update` works with the
  default catalog in v2.7.2+ builds. Adds
  `scripts/build_plugin_catalog.py` (with `plugin_catalog_common.py` and
  `plugin_catalog_metadata.py`) to build deterministic schema-1 bundles, sign
  the catalog and optionally publish it. Updates
  [`docs/PLUGIN_DISTRIBUTION.md`](docs/PLUGIN_DISTRIBUTION.md), README,
  INSTALL and ENGINES; the Piper example template now uses `models_path = ""`
  so an empty value probes the default and legacy model paths.

## v2.7.1 — 2026-12-22

- **Plugin discovery under sandboxed systemd user units.** The ancestor
  ownership hardening now recognises user-namespace overflow uid translations
  (`/proc/self/uid_map`), so root-owned ancestors and engine binaries exposed
  as uid 65534 by `ReadWritePaths`/mount sandboxing are accepted when
  non-group/world-writable and part of an observably root-controlled chain.
  Genuine foreign owners, writable directories and sticky traversal
  directories remain rejected.
- **`voicego ctl status` with large real catalogs.** The SSIP client response
  bound is raised to 100000 lines with an 8 MiB payload cap, so `X-VOICES`
  replies from real espeak-ng catalogs no longer report the live daemon as
  unavailable.
- **Pause failure ordering and single sink Cancel.** Resume-after-pause
  failure, STOP/CANCEL and sink-error paths clear the sink pause state before
  emitting the terminal event, and explicit Cancel is single-shot even under
  racing or wedged teardown.

## v2.7.0 — 2026-12-22

- **`voicego` control and plugin CLI.** Adds the static pure-Go `voicego`
  binary alongside `voicegod`: `voicego ctl` provides transactional config
  inspection/editing (`show`, `get`, `set`, `unset`, `validate`, `diff`,
  `edit`, engine and endpoint helpers, `voices`, `status`, `reload`,
  `backups`, `revert`), a TTY console with draft save/discard, and a shared
  exit-code contract (`0` ok, `1` operational/IO, `2` usage/policy,
  `3` validation/verification, `4` runtime/precondition, `5` conflict).
  `voicego plugin` manages signed engine bundles (`search`, `info`, `install`,
  `list`, `update`, `rollback`, `remove`/`uninstall`); enabling and disabling
  an engine is a `voicego ctl engine` operation.
  JSON output, `--quiet`, color handling and dotted TOML selectors are
  supported; see [`docs/CLI.md`](docs/CLI.md).
- **Plugin manager and distribution (ADR-0017).** Adds schema-1 plugin
  manifests (`plugin.json`) and a signed schema-1 catalog
  (`plugin-index.json` on the fixed GitHub `plugin-catalog` release tag) with
  Ed25519 signatures over domain-separated bytes, explicit trust keys
  (`--trust-key`/environment) and `--allow-unsigned` for local tests only. No
  production signing key is present in the source tree: the CLI embeds an
  empty placeholder by default, while release builds can inject the project
  Ed25519 public key at build time via `-ldflags -X` (Makefile
  `PLUGIN_TRUST_KEY_ID`/`PLUGIN_TRUST_KEY_B64`, `scripts/build_release.sh`, or
  optional release-workflow repository variables
  `VOICEGO_PLUGIN_TRUST_KEY_ID`/`VOICEGO_PLUGIN_TRUST_KEY_B64`, public key
  only); an unconfigured build refuses the default catalog with an actionable
  exit-2 policy error. Catalog validation requires `plugin_version` to be
  semver-valid and semver-equivalent to its version key, validates
  `publisher_key` when present (optional), rejects `file:` asset URLs in
  remote catalogs (validated `file://` assets only in local indexes), and
  rejects HTTPS-to-plain-HTTP redirect downgrades. Contained metadata and
  template reads are capped at 1 MiB without following symlinks. Installs
  support catalog and offline `--file` bundles, enforce safe single-member `.tar.gz`
  extraction (regular files/explicit dirs only, canonical paths, mode/hash/
  size checks, no links/devices or zstd), preflight
  `runtime.requirements`, validate plugin `config_schema`, run binary
  conformance, seed engine configs, and write managed `engines.d/` drop-ins.
  Transactions use a shared `mutation.lock`, ledger, journals, backups,
  `.staging/`/`.trash/` and rollback/recovery; downloads use unique temporary
  files atomically replaced only after hash/size verification; automatic
  reload targets only a verified matching daemon (`--no-reload` opts out).
  `voicego plugin update --version` requires a single plugin name and is
  rejected with `--all` or multiple names (exit 2). `model_requirements` is
  an accepted extension point with downloads deferred. Adds the signed
  classic espeak bundle builder (`scripts/build_espeak_plugin_bundle.py`,
  `make espeak-plugin-bundle`); see
  [`docs/PLUGIN_DISTRIBUTION.md`](docs/PLUGIN_DISTRIBUTION.md).
- **Configuration model (v2.7).** Root `voicego.toml` is decoded strictly.
  Engine entries can come from root-sibling and user `engines.d/*.toml`
  drop-ins (one block per file, filename stem equals engine name, root stanzas
  win, shadowing reported as warnings, strict file/dir permission checks).
  Engine configs stay plugin-owned via `VOICEGO_PLUGIN_CONFIG` while the host
  snapshots and digests them; config-edit planning and validation use the same
  loader and overlay as `apply` and daemon load, so malformed or unsafe
  drop-ins fail with exit 3 instead of being skipped; adds the shared
  effective-config digest
  (`voicego-config-digest-v1`) and daemon-written verified `runtime.json`.
  Reload classes separate live `[engines]`/`[defaults]` changes from
  restart-required `[server]`/transports/SSIP limits/mTLS structure/output
  endpoint changes; restart-required differences are reported in
  `restart_required`/`restart_required_files` and stay on the active snapshot
  until a restart (a reload whose only changes are restart-required is
  accepted, while a live change depending on an unapplied restart-required
  change is rejected). `voicego ctl reload` verifies `runtime.json` identity
  and reports the reload outcome; see [`docs/CONFIG.md`](docs/CONFIG.md).
- **SIGHUP reconciliation.** `SIGHUP` is handled unconditionally for the
  daemon lifetime: it runs the independent mTLS server certificate/key and
  revoked-set reload (`ReloadWithResult`, reporting `unchanged`, `reloaded`,
  `failed`, `disabled`, or `skipped`, even when mTLS is disabled) and then
  drives the serialized configuration reconcile (validated effective config,
  snapshot swap, engine reconcile). CA pool changes still require a restart.
  Every attempt increments `generation` and rewrites `runtime.json`; there is
  no filesystem watcher or daemon restart, and changes activate through
  `SIGHUP`/`voicego ctl reload`. The shipped systemd unit carries
  `ExecReload=/bin/kill -HUP $MAINPID`.
- **Language-scoped voice name uniqueness (ADR-0018).** Voice names in the
  engine catalog contract are unique per `(canonical BCP-47 language tag,
  exact name)`: repeated variant names across different languages are valid,
  while same-language duplicates remain invalid in `ValidateCatalog`, lint
  and `enginetest` conformance (and therefore fail plugin install). No wire,
  protocol or SDK version bump.
- **Real-engine fixes.** espeak-ng/espeak catalogs emit each variant set once per
  canonical language, deterministically sanitize display names (whitespace/control
  runs to `_`), map them back to native espeak-ng names for `SetVoiceByName`, and
  normalize `default_voice` to catalog membership; real binaries pass
  `voicego-plugin check`. Classic espeak `Cancel` avoids `espeak_Cancel`
  (concurrent Cancel/consumer abort deadlock risk in libespeak 1.48) via
  per-utterance atomic ringbuffer flags and callback return 1, with a
  repeated-Cancel conformance fix.
- **Plugin manifest and developer tooling updates.** Schema-1 `plugin.json`
  adds/formalizes `voices`, `config_schema`, `runtime.requirements` and the
  `runtime.model_requirements` extension point; `voicego-plugin check`
  reports black-box conformance results with optional `--json`
  (`{ok, binary, config, errors}`). Documentation updated across
  [`README.md`](README.md), [`docs/INSTALL.md`](docs/INSTALL.md),
  [`docs/CONFIG.md`](docs/CONFIG.md), [`docs/MIGRATION.md`](docs/MIGRATION.md),
  [`docs/PLUGIN_DEV.md`](docs/PLUGIN_DEV.md), [`docs/ENGINES.md`](docs/ENGINES.md),
  [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md) and
  [`examples/README.md`](examples/README.md); see ADR-0017
  ([`docs/adr/0017-voicego-ctl-and-plugin-distribution.md`](docs/adr/0017-voicego-ctl-and-plugin-distribution.md))
  and ADR-0018
  ([`docs/adr/0018-language-scoped-voice-name-uniqueness.md`](docs/adr/0018-language-scoped-voice-name-uniqueness.md)).

## v2.6.1 — 2026-12-22

- **Classic espeak moved out of the core release (optional per-user plugin).**
  Core release artifacts and configs now ship only `espeak-ng`; classic
  espeak (voice identifier `espeak`, binary `voicego-engine-espeak`, build tag
  `espeak_real`, vanilla `libespeak.so.1`) is built from its own native bundle
  via `cmd/voicego-engine-espeak/build_bundle.py` (optional `make
  espeak-bundle`, outside `make gate`) and installed per user with
  `cmd/voicego-engine-espeak/install-linux.sh`. The installer places the
  plugin under `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins`, generates
  `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/espeak.toml`, appends an
  enabled stanza to the user `voicego.toml`, backs up changes under
  `${XDG_STATE_HOME:-~/.local/state}/voicego/backups/` with rollback on
  failure, validates with `voicego-plugin check` and `voicegod -lint`, and
  never starts/stops services or plays audio. Core release scripts, packaging,
  installer legacy cleanup, composition checks, CI/release workflows, shipped
  configs and tests now assume `espeak-ng` as the sole core engine; the
  legacy classic `espeak.toml` hash is cleaned up on upgrade/uninstall.
  Optional installer contract target `espeak-install-test` stays outside
  `make gate`; see `docs/INSTALL.md` and `docs/ENGINES.md`.

  > Later note (v2.8.0): the classic espeak installer uses a schema-2
  > `plugin.json` bundle, stages the engine in private `plugins/espeak/` with
  > bundled `lib/libespeak.so.1` and a flat activation symlink (no shared
  > `plugins/lib`), requires only voice data (no system `libespeak1`), and is
  > covered by `make plugin-coexistence-test` and `espeak-install-test`.

## v2.6.0 — 2026-12-22

- **RHVoice and piper moved out of the core release (optional per-user
  plugins).** Core release artifacts and configs now ship only the espeak-ng
  and classic espeak engines; RHVoice and piper are built from native bundles
  (`build_bundle.py`, optional `make rhvoice-bundle`/`piper-bundle`, outside
  `make gate`) and installed per user with `install-linux.sh`. The installers
  place plugins under `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins`,
  generate `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/<name>.toml`,
  append an enabled stanza to the user `voicego.toml`, back up changes under
  `${XDG_STATE_HOME:-~/.local/state}/voicego/backups/` with rollback on
  failure, and never control services or play audio. Piper shared libraries
  are installed under `.../voicego/plugins/lib` and models remain
  user-supplied (installer default `~/.local/share/voicego/models`). RHVoice
  uses `librhvoice5` plus `rhvoice-*` voice packages, accepts exact-case voice
  names, and reports unknown voices with available-name hints. Optional
  installer contract targets `rhvoice-install-test`/`piper-install-test` stay
  outside `make gate`; see `docs/INSTALL.md` and `docs/ENGINES.md`.

  > Later note (v2.8.0): schema-2 bundles and installers for piper and RHVoice
  > (and classic espeak) now use schema-2 `plugin.json`, install into private
  > `plugins/<engine>/` directories with private `lib/` directories and flat
  > activation symlinks (no shared `plugins/lib`), and bundle `libRHVoice.so.5`
  > in the engine's private library directory so only voice data is required
  > (no system `librhvoice5`). `make plugin-coexistence-test` and the
  > `*-install-test` targets check the schema-2 installers in scratch trees.
- **ADR-0016 phase 1 — output endpoints and concurrent streams.** Adds the
  additive `pkg/api/sink` `Endpoint`/`Stream` contract and concurrency
  capabilities (`ConcurrencyExclusive`/`ConcurrencyShared`, `MaxStreams`),
  optional `[[include.output]].endpoint` IDs so multiple endpoints of one
  backend kind can coexist, and `"auto"` endpoint expansion by backend kind
  (`pipewire → alsa → jack2 → null`) then declaration order. The dispatch
  endpoint runtime owns per-stream leases, worker-terminal cancellation,
  pause isolation and endpoint recovery; legacy sinks are wrapped as exclusive
  while the null sink is unbounded shared. The SSIP wire is unchanged. See
  `docs/CONFIG.md` and `docs/adr/0016-multi-stream-output.md`.

## v2.5.0 — 2026-12-21

Optional Newfon engine plugin release: an opt-in Linux engine for Russian
TTS with plugin-local sample-rate conversion, a hardened Rulex pronunciation
path, a per-user installer and an optional native CI lane. Source-only for
Newfon: no Newfon binaries, Rulex library, dictionary or locale are staged
into release artifacts, and `voicegod` still links no TTS library. See
ADR-0015
([`docs/adr/0015-newfon-optional-engine.md`](docs/adr/0015-newfon-optional-engine.md)),
the architect plan
([`docs/reports/2026-12-21-architect-pr1-newfon-fix-plan.md`](docs/reports/2026-12-21-architect-pr1-newfon-fix-plan.md))
and the resampler report
([`docs/reports/2026-12-21-perf-newfon-resampler.md`](docs/reports/2026-12-21-perf-newfon-resampler.md)).

- **Optional Newfon engine plugin (`voicego-engine-newfon`, v0.3.0).** Adds a
  plugin built only on the public `pkg/api`/`pkg/sdk`, exposing `newfon` with
  language `ru`, voices `newfon-male-1` (default), `newfon-female-1`,
  `newfon-male-2`, `newfon-female-2`, and SSIP rate, pitch, pitch range,
  volume, spelling and cancellation; SSML markup is stripped on direct
  calls. The default build compiles a pure-Go deterministic synthetic stub
  (labeled "not for production speech") so `go build ./...`,
  `make gate` and `scripts/plugin_contract_check.sh` exercise the plugin
  without native dependencies; the native backend lives behind
  `//go:build linux && newfon && cgo` and is built from pinned upstream
  `newfon`/`Newfon_core`/`rulex`/`lmdb` revisions by `build.py`.
- **Plugin-local resampler and `sample_rate`.** The Newfon core is fixed at
  10 kHz mono; the plugin emits PCM at a configurable `sample_rate`
  (8000–96000 Hz, default 10000, reported in every voice catalog entry)
  through a pure-Go streaming windowed-sinc resampler (96 taps, Kaiser
  β=8.6, 512 phases, 2048-frame output chunks, cached filter tables, no cgo
  dependency). At 10 kHz the path is exact passthrough; otherwise `flush`
  emits the exact duration count. Removed pre-release keys
  `interpolation_multiplier`/`interpolation_algorithm` are rejected with an
  actionable error. A sink running at a different rate may resample again.
- **Rulex hardening and graceful degradation.** A tracked
  `patches/rulex-bounds.patch` is applied to staged Rulex sources (bounded
  key/value packing, NULL/empty-key and overflow checks, safe close), with a
  Go open/closing/closed lifecycle, serialized searches, bounded KOI8-R
  result/key handling and idempotent `Close`; an ASan/UBSan C harness
  (`rulex_ctest.sh`) backs the patch. Locale resolution tries the system
  `ru_RU.KOI8-R` locale, then bundled `locale` directories via temporary
  `LOCPATH`; missing locale/database logs one warning and synthesis continues
  without Rulex. Config, text parity and engine/resampler/native test suites
  cover defaults, validation, clamps, cancellation, Shutdown and
  sample-rate contracts.
- **Per-user installer (`install-linux.sh`).** No root, XDG paths only;
  installs the plugin/library into `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins`,
  data and licenses into `.../voicego/newfon`, generates
  `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/newfon.toml` (existing file
  left untouched), and appends one `newfon` stanza to the user root config
  (existing stanza untouched; absent config seeded from `--from-config` or
  readable `/etc/voicego/voicego.toml`). Every change is backed up under
  `$XDG_STATE_HOME/voicego/backups/` with a manifest and rolled back
  automatically on failure; `--dry-run`, `--bundle DIR`, `--build-only`,
  `--no-rulex`, optional `--configure-gorca` and validation via
  `voicego-plugin check` + `voicegod -lint` are supported. The installer
  never starts/stops/reloads services or plays audio; there is no uninstall
  command (manual rollback via the backup manifest).
- **Bundle builder, optional CI lane and Make targets.** `build.py` verifies
  pinned revisions, stages tracked sources, applies patches, builds the
  core/Rulex/LMDB/lexholder/locale/`rulex.db`, runs native tests (optionally
  `--race`/`--asan`), and atomically publishes a validated manifest bundle
  (`manifest.json` schema 1, SHA-256/mode checks, no symlinks, `$ORIGIN`
  RUNPATH, no TTS `DT_NEEDED`, license files). New opt-in Make targets
  `newfon-bundle`, `newfon-test`, `newfon-install-test` and `newfon-ci` are
  outside `make gate`; CI gains an optional `newfon-native` job running
  `scripts/newfon_ci.sh` (shellcheck, build/tests, installer contract and
  end-to-end scratch-HOME install, linkage and `voicegod` dependency
  invariants).

## v2.4.0 — 2026-12-21

Engine reliability and contract release: recoverable `DEAD` with bounded
quarantine/probe recovery, a normative engine capability contract (protocol
MAJOR 1 / MINOR 3, SDK `1.3.0`), plugin-default punctuation projection,
synchronous `SPEAK` UTF-8 validation and SDK executor/catalog hardening. See
ADR-0014
([`docs/adr/0014-engine-reliability-and-contract-v2.4.md`](docs/adr/0014-engine-reliability-and-contract-v2.4.md)),
the architect report
([`docs/reports/2026-12-21-architect-v2.4-engine-reliability.md`](docs/reports/2026-12-21-architect-v2.4-engine-reliability.md))
and the adversarial review
([`docs/reports/2026-12-21-reviewer-v2.4.md`](docs/reports/2026-12-21-reviewer-v2.4.md)).

- **Recoverable `DEAD` with bounded recovery (P0).** Post-READY crashes keep
  the crash backoff (1/2/4/8/16 s, max 5) then enter a recoverable `DEAD`
  (quarantine → timer-owned probe → READY or terminal `DEAD`); public state
  stays `DEAD` throughout (SPEAK fast-fails `503 ERR ENGINE_DEAD`/`703`, the
  last-known catalog is retained) and a successful probe returns to READY,
  resetting both crash and recovery attempt counters only after 60 s stable
  READY. New global `[engines]` keys: `recovery_cooldown` (default `10s`,
  range `0s..24h`; `0s` disables recovery and restores v2.3 terminal `DEAD`),
  `recovery_cooldown_max` (default `5m`, range `1s..24h`, `>= cooldown` when
  enabled) and `recovery_max_attempts` (default `5`, `-1` unlimited or
  `1..1000`, `0` rejected). Initial spawn failure remains `EXCLUDED` and is
  never retried; shutdown stops recovery timers, bounds in-flight probe cleanup
  and clears dead/pending gauges. Defaults probe at roughly 10/30/70/150/310 s.
- **Generation-fenced restarts and probe-panic cleanup.** Each engine
  incarnation attempt (spawn, respawn, recovery probe) gets a generation id
  with its own crash mailbox; READY (client, catalog, live epoch, health
  watcher, stable timer) is published atomically, stale crash/health signals
  and generation-tagged stable/recovery timer fires are dropped, and a panic
  during probe staging cleans up the staged child/watcher/timer and
  re-quarantines or terminates while preserving the last-known catalog. The
  dispatcher now uses the additive client-bound wedge restart
  (`WedgeRestarter.RestartOnWedgeClient`) so a late timeout from a previous
  generation cannot crash or charge the budget of a newer one (legacy
  name-only `RestartOnWedge` remains as a documented residual, ADR-0014
  Amendment A1).
- **Watchdog health semantics (P0).** `Supervisor.Healthy()` treats a
  recoverable `DEAD`, plus READY/BUSY/HANDSHAKING/RESTARTING/DISCOVERED and
  lazy REGISTERED engines, as healthy (systemd `WATCHDOG=1` kept); only
  terminal `DEAD`/`EXCLUDED` across all engines (or zero engines/closed
  supervisor) withholds keepalive so systemd restarts after `WatchdogSec`.
  `recovery_max_attempts = -1` keeps the engine recoverable and disables that
  escalation.
- **Normative capability contract, protocol MINOR 3, SDK 1.3.0 (P1).**
  Capability bits are enforced host-side from the cached catalog snapshot after
  `EnsureReady` (missing metadata = all false, WARN once): `supports_cancel=false`
  means the host never calls the `Cancel` RPC (stream-context cancellation is
  the guaranteed stop); `supports_ssml=false` strips markup via new public
  `pkg/api/ssml.Strip` and sets `ssml=false`; `supports_spelling=false` clears
  `SynthRequest.spelling`; `supports_index_marks=false`/`supports_progress=false`
  drop marks/progress; `reentrant_synthesis=true` is still serialised (INFO
  once, concurrency deferred); lazy unknown `supports_voice_type` is false
  until the catalog is cached; `supports_punctuation`/`cap_let_recogn`/
  `pitch_range` stay advisory per-request hints. `EngineInfo.default_punctuation`
  (field 11, MINOR 3, canonical `none|some|most|all` or empty) is added and
  ignored from plugins reporting minor < 3. Shipped plugin defaults: espeak-ng/
  espeak `none|some|all`, rhvoice `none|some|all`, piper empty, stub `none`;
  the stub also exposes capability knobs for conformance tests.
- **`GET PUNCTUATION` plugin default and `SPEAK` UTF-8 validation (P1).**
  Before an explicit `SET PUNCTUATION`, `GET PUNCTUATION` returns the effective
  engine's canonical `default_punctuation` when its plugin reports minor ≥ 3
  (else `none`); an explicit SET (including explicit `none`) wins, `SPEAK`
  still forwards `Punctuation=""` until an explicit SET, and `GET` never sets
  the explicit flag (`voicegod` still never parses plugin TOML). `SPEAK` text
  data blocks with invalid UTF-8 are now rejected synchronously after
  `ReadData` and the empty-body check: canonical `501 ERR INVALID ENCODING` /
  legacy `412 ERR INVALID ENCODING`, session stays open, no message ID/`225`/
  events/enqueue.
- **SDK and conformance hardening (P1).** `CGoExecutor.Start()` double-call
  returns an error wrapping `ErrExecutorStopped`; work-item panics are
  recovered on the pinned worker (bounded error result, worker survives);
  `Stop` is bounded (`DefaultExecutorStopTimeout = 2s`,
  `NewCGoExecutorWithStopTimeout`, `StopContext` with `ErrExecutorStopTimeout`
  and abandoned queued items, idempotent). New public
  `ValidateCatalog`/`CatalogIssue` in `pkg/sdk/engine`; `enginetest`/CLI v1.3
  validate `default_punctuation` and gate `Cancel` RPC checks on
  `supports_cancel` while always testing stream-context cancellation.
- **Docs and ADR (P2).** [`docs/PLUGIN_CONTRACT.md`](docs/PLUGIN_CONTRACT.md),
  [`docs/ENGINE_CONTRACT.md`](docs/ENGINE_CONTRACT.md),
  [`docs/SPEC_V2.md`](docs/SPEC_V2.md) and
  [`docs/WIRE_DIVERGENCES.md`](docs/WIRE_DIVERGENCES.md) updated for contract
  v1.3, recovery configuration, watchdog semantics, `GET PUNCTUATION` and
  `SPEAK` UTF-8 validation.

## v2.3.3 — 2026-12-21

Patch release fixing playback underruns and choppy/stuttered speech from the
native PipeWire output sink. See
[`docs/reports/2026-12-21-ccpp-pipewire-playback-underruns.md`](docs/reports/2026-12-21-ccpp-pipewire-playback-underruns.md)
and ADR-0011
([`docs/adr/0011-native-pipewire-sink-dlopen.md`](docs/adr/0011-native-pipewire-sink-dlopen.md)).

- **PipeWire sink playback underruns on newer runtimes (P0).** Release v2.3.2
  was built against PipeWire 0.3.48 headers, where `pw_buffer.requested` is
  compiled out (`#if PW_CHECK_VERSION(0, 3, 49)`). On PipeWire 1.4.2 the RT
  callback therefore rendered `d->maxsize` (12288 frames / 256 ms) instead of
  the graph-requested ~512 frames (~10.7 ms), draining the 64 KiB ring on every
  callback and producing ~1 underrun per callback and choppy ~2/3-speed speech.
  Frame selection now detects the loaded runtime version via
  `pw_get_library_version` and reads `requested` at its ABI position even with
  old headers; on runtimes older than 0.3.49 or when `requested == 0` it falls
  back to the next power-of-two of the configured latency period, capped by
  `maxsize`. Validated with a live isolated real-engine session: v2.3.2
  counted 50 underruns, the fixed build 0.

## v2.3.2 — 2026-12-21

Patch release fixing false `device lost` events from the native PipeWire
output sink. See
[`docs/reports/2026-12-21-ccpp-pipewire-device-lost.md`](docs/reports/2026-12-21-ccpp-pipewire-device-lost.md).

- **PipeWire sink false `device lost` on backpressure (P0).** The monitor
  treated normal full-ring backpressure during stream link/activation
  (`PAUSED` → `STREAMING`, observed 64 ms in live sessions vs the old 40 ms
  threshold) as device loss, triggering a reopen per `SPEAK`. The stall
  fallback now requires actual RT consumed-audio progress (`rtProgress`) to be
  unchanged over a 2 s grace window, and the monitor confirms a stall over two
  consecutive health polls before emitting an event. The stall latch is
  cleared on lifecycle paths (start, recovery, cancel, drain exit, pause/resume,
  close), real device loss/reset detection and `auto` fallback semantics are
  preserved, and the intentional drain-tail partial quantum no longer counts
  as an underrun. Added regression tests for stall recovery, cancel/drain/close
  latch clearing, two-poll confirmation and drain-tail suppression; validated
  in a live PipeWire session (5/5 open/speak cycles, 0 device events, 0
  underruns).

## Unreleased — v2.3

Reliability hardening, native PipeWire output with `auto` sink selection,
production observability and logging, and Arch Linux packaging with shipped
developer tooling.

- **Shutdown exit-code contract (P0).** Shutdown phases whose only errors are
  deadline/cancel (budget exhaustion during an intentional stop, including an
  active utterance still draining and `-shutdown-grace <= 0` with zero
  sessions) log WARN `voicegod: shutdown grace budget exhausted in phase`, keep
  `phases_ok=true` and exit 0; genuine teardown errors log WARN
  `voicegod: shutdown phase failed` and exit 1. `DrainSessions` treats an
  already-expired budget with zero sessions as complete. `voicegod: stopped`
  carries `total_ms`, `phases_ok` and `budget_exhausted`.
- **SSIP data and catalog hardening (P0).** New
  `[ssip.limits].max_data_bytes` (default 4 MiB, raised to at least
  `max_frame_size` when unset, ceiling 16 MiB, must be `>= max_frame_size`)
  bounds the total decoded text `SPEAK` data body; over-cap connections log
  WARN and close without unbounded buffering. Engine/catalog metadata in SSIP
  replies (engine names, language/voice names, variants, genders, hints) is
  sanitized: invalid UTF-8 becomes U+FFFD, CR/LF/C0 controls (including TAB in
  catalogue fields) become spaces, and fields are capped at 256 runes; the
  writer also sanitizes reply lines defensively. Engine identifiers are capped
  at 64 bytes in config validation and discovery.
- **mTLS and signal hardening (P0).** `SIGHUP` is installed unconditionally:
  with mTLS it reloads cert/key and revoked set; without mTLS it logs INFO and
  is ignored instead of terminating the daemon. Revocation reload snapshots
  and removes victim sessions under the session lock without holding
  `reloadMu`, then closes their connections asynchronously within a bounded
  wait; no raw or guaranteed in-band `402` is written (TLS handshake failure
  still returns `402 ERR TLS HANDSHAKE FAILED`) and normal deregistration runs.
- **Engine supervision fix (P0).** Each health-watcher generation owns a fresh
  `healthCrash` channel, so an abandoned watcher from a previous generation
  cannot inject a stale crash into a respawned engine; stopping a watcher
  drains the current channel and bounds its wait.
- **Native PipeWire output sink (P1).** New in-process `pipewire` sink
  (`plugins/output/pipewire`, `pipewire_real` build tag, sample
  `configs/outputs/pipewire.toml`): PipeWire `pw_stream` client with stereo
  `f32le` default or `s16le` device stream, configurable `target`, `rate`
  (default 48000), `latency_ms`, `ring_periods`, `max_chunk_frames`,
  `drain_fudge_ms`, `drain_timeout_ms` and `client_name`, mono S16LE/F32LE
  input resampled with libsamplerate, pause/resume, underrun diagnostics and
  device lost/reset events. Compiles against PipeWire 0.3 headers and
  **dlopens** `libpipewire-0.3.so.0` at runtime (`RTLD_NOW|RTLD_LOCAL`), adding
  no hard `libpipewire` `DT_NEEDED`; a missing library or symbol reports
  `sink.ErrUnavailable`, and the default stub build always reports unavailable
  so `"auto"` skips it. Packaged configs include the sink; Debian
  Recommends and Arch optdepends cover `libpipewire`/`pipewire`/`wireplumber`.
- **Sink routing, per-engine overrides and `auto` fallback (P1).** New optional
  `[[engines.engine]].output_module` and `[defaults].output_module = "auto"`.
  Configuration validation accepts loaded sink names or `"auto"` (including
  disabled engine entries and `-lint` candidate reporting). Per-request sink
  precedence is internal request pin > enabled engine override > defaults; SSIP
  `SET OUTPUT_MODULE` remains engine selection only and sessions no longer seed
  a sink pin. `"auto"` filters the fixed order
  `pipewire -> alsa -> jack2 -> null` to loaded sinks, probes each auto source
  once at boot through the additive optional `sink.Prober` interface, sticks
  to the working sink until restart, and falls back on request-time
  acquire/open failures (not cancellation/deadline, stuck-sink or format
  mismatch), logging WARN `voicegod: output module fallback` and incrementing
  `voicegod_sink_fallbacks_total{from,to}`. Explicit names never fall back;
  there is no mid-utterance fallback. Startup prewarm follows the default
  engine's resolved route.
- **Dedicated metrics and hardened pprof endpoints (P2).** New
  `[server].metrics_addr` (default disabled) serves only exact `/metrics`
  (`GET`/`HEAD`; others `405` with `Allow`, other paths `404`; Prometheus text
  0.0.4 content type, no gzip/healthz/pprof) with a single-flight exposition cache
  configured by `[server].metrics_cache_ms` (default 1000 ms, explicit `0`
  disables time-based caching, range `0..60000`, stale-while-revalidate, no
  history or persistence). `[server].pprof_addr` now supports env expansion,
  validation and normalization (`host:port`/`:port`; empty host and
  `localhost` normalize to `127.0.0.1`; other hosts must be IP literals;
  non-loopback IPs log one WARN), keeps `/debug/pprof/*` and `/debug/wedge`
  (`503 not ready` until the dispatcher exists) plus the deprecated `/metrics`
  alias sharing the same cache. Both endpoints bind synchronously before
  engine boot; a bind error is fatal to startup, and the actual bound address
  is logged at INFO. HTTP limits and bounded shutdown are applied; the
  `-metrics-addr`/`-pprof-addr` CLI flags override non-empty config values.
- **Metrics catalog additions (P2).** Prometheus exposition adds
  `voicegod_build_info` (version/go_version/goos/goarch with optional VCS labels),
  `voicegod_go_goroutines`, `voicegod_go_memstats_heap_alloc_bytes`,
  `voicegod_go_gc_cycles_total`, `voicegod_process_resident_memory_bytes`
  (Linux `/proc/self/statm`, 0 when unavailable), `voicegod_pause_active`,
  `voicegod_pause_total{action="pause"|"resume"}` (successful dispatch pause
  gate transitions), plus the `voicegod_sink_fallbacks_total{from,to}` series
  above. Runtime samples use `runtime/metrics` at snapshot/cache-refresh time;
  the periodic log snapshot is unchanged.
- **Logging hygiene (P2).** New `[server].log_format = "text"|"json"`
  (`"json"` emits one JSON object per line; the provisional pre-config logger
  stays text; unknown values rejected). At DEBUG, per-command session
  breadcrumbs are redacted to the verb (`OTHER` when unknown), line length and
  for `SET` the known setting name (`OTHER` when unknown) — speech text,
  client names and argument values are never logged, and the SPEAK resolved
  breadcrumb logs only engine/voice/language metadata plus `text_len`.
  Repeated noisy DEBUG sites use a bounded per-key limiter (60 s interval, 256
  keys): first occurrence emitted, next allowed occurrence carries
  `suppressed=<n>`, and no work happens when DEBUG is disabled. By default
  logs remain stderr/journald; optional rotating file logging is described
  below.
- **Log file output and rotation (P2).** New `[server].log_file` (empty
  default = stderr/journald, env-expanded) redirects all daemon logs to a
  stdlib-only size-rotated regular file opened append-only with mode `0600`
  (parent directory must exist; symlinks and non-regular active/rotation
  targets are refused). New presence-aware `[server].log_rotate_mb` (default
  10 MiB, range `1..1024`, explicit `0` rejected) and
  `[server].log_rotate_keep` (default 5, range `0..100`, explicit `0` discards
  old files) control rotation to `<log_file>.1` … `<log_file>.<keep>`; an open
  or validation failure is fatal at boot. `log_level`/`log_format` apply
  identically to both destinations.
- **Engine logging contract and stderr relay (P2).** Every engine spawn now
  receives explicit `VOICEGO_PLUGIN_LOG_LEVEL` (`debug|info|warn|error`,
  default `info`) and `VOICEGO_PLUGIN_LOG_FORMAT` (`text|json`, default
  `text`) derived from `[server].log_level`/`log_format`; ambient values are
  stripped from the inherited environment first. New
  `enginesdk.LoggerFromEnv(component)` builds a level/format-aware `slog`
  logger on the real stderr captured before `Serve`; all shipped engines call
  it pre-`Serve` (and pass it via `WithLogger`). The supervisor owns each
  plugin's stderr pipe and relays lines into host `slog` with `engine=<name>`
  and parsed severity (JSON, slog text or hclog text; free-form lines become
  ERROR on error/fatal/panic, else INFO), emitting each line exactly once
  (go-plugin sees an empty stderr). DEBUG records are suppressed above debug,
  lines are bounded to 4096 bytes with `...(truncated)` while draining the
  rest, and raw speech text/client names are not logged by the SDK
  breadcrumbs (only `text_len`, IDs and metadata). Engine logs follow the
  host destination and rotate host-side with `log_file`; engines do not open
  or rotate log files themselves.
- **Arch Linux packaging and release CI (P3).** New `packaging/arch/` builds
  the `voicego` binary package (`voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst`)
  from the same release stage inside a pinned `archlinux:base-devel` container,
  with dependency/optdepend metadata, `/etc/voicego` backup handling,
  `/usr/share/licenses/voicego/` for Arch's `NoExtract` docs rule, package
  metadata checks, linkage checks and an install/smoke test. The release
  workflow adds the `arch-package` job uploading the package, `.sha256`
  sidecar and merged `SHA256SUMS` to workflow artifacts and the GitHub Release.
  An AUR `voicego-bin` template is provided (not auto-published). Debian
  packages add PipeWire Recommends and build the daemon with `pipewire_real`.
- **Release artifacts and developer tooling (P3).** Release builds stage
  `voicego-plugin` (CGO-disabled developer CLI) into `/usr/bin`, ship plugin
  contract/developer docs and examples under `/usr/share/doc/voicego/`, and
  attach a deterministic source snapshot
  `voicego-<artifact_version>-src.tar.gz` for building external engine plugins
  offline. `install.sh` installs/uninstalls `voicego-plugin` when present, and
  release verification checks the CLI linkage plus the no-hard-`libpipewire`
  invariant for `voicegod`.
- **Docs and tests.** Reconciled `README.md`, `CHANGELOG.md`, `docs/CONFIG.md`,
  `docs/INSTALL.md`, `docs/DEPLOYMENT.md`, `docs/SPEC_V2.md`,
  `docs/ARCHITECTURE_V2.md`, `DESIGN_OBSERVABILITY.md`, `SSIP_VERBS.md`,
  `MTLS_SETUP.md`, `docs/WIRE_DIVERGENCES.md`, plugin docs, examples and
  roadmap for v2.3; corrected stale sink-selection and release-default claims.
  Added focused tests for shutdown exit classification and SIGHUP handling,
  `max_data_bytes` limits and sanitization, revocation reload close, health
  watcher generations, sink routing/fallback/prewarm, config validation and
  address normalization, exposition cache and metrics expositions, logging
  redaction/dedup, and Arch packaging scripts.

## v2.2.0 — 2026-12-20

> **Later note (v2.3):** the `voicego-plugin` CLI, plugin docs and examples are
> now staged into release artifacts (see "Unreleased — v2.3"), and `BLOCK`
> grouping scheduled here for v2.3 did not land — it remains deferred after
> v2.3 (ADR-0009).

Engine plugin contract 1.2 and developer tooling, real SSIP `PAUSE`/`RESUME`,
strict mono PCM / F32LE acceptance, wired `strict` validation, and
documentation reconciliation across the plugin, protocol and audio docs.

- **Engine plugin contract MAJOR 1 / MINOR 2 frozen (ADR-0007).**
  New normative [`docs/PLUGIN_CONTRACT.md`](docs/PLUGIN_CONTRACT.md) and
  developer guide [`docs/PLUGIN_DEV.md`](docs/PLUGIN_DEV.md). Within MAJOR 1
  changes are additive-only; the effective minor is `min(host, plugin)`; raw
  plugins advertising version 0/minor 0 are treated as protocol 1.0/minor 0;
  MAJOR != 1 is rejected per engine (other engines load). Handshake identity
  requires go-plugin `ProtocolVersion=1`, `AllowedProtocols=[ProtocolGRPC]`,
  dispense key `engine`, cookie key `VOICEGO_ENGINE_PLUGIN` and value
  `voicego-engine-v1-9f3c7a21`; plugin `EngineInfo.Name` must match the
  `voicego-engine-<name>` binary suffix and the name pattern
  `[A-Za-z0-9][A-Za-z0-9._-]*`. SDK `Version = "1.2.0"`; `Adapt` stamps
  `protocol_version`/`protocol_minor`/`sdk_version` only when zero. Public
  Go boundary for third-party engines is `pkg/api/engine/v1`,
  `pkg/sdk/engine`, `pkg/sdk/engine/enginetest`, `pkg/api/types` (no
  `voicego/internal/...`); out-of-tree modules use `require voicego v0.0.0` +
  `replace voicego => ../..` (or `go.work`).
- **Strict PCM and F32LE (ADR-0007).** Non-empty `AudioChunk.pcm` must use
  `PCM_S16LE` or `PCM_F32LE`, be mono (`channels == 1`), have
  `sample_rate > 0`, be frame-aligned (2/4 bytes), and keep a constant
  `(sample_rate, channels, format)` per `Synthesize`; unknown enum values are
  never coerced; event-only chunks may carry zero format fields. The SDK
  validates before the wire and the host validates before the sink; violations
  are post-admission failures (text `703 CANCELED`, binary id-carrying `502`).
  ALSA/JACK sink adapters accept F32LE input and normalise to S16LE internally
  (little-endian float32, NaN/±Inf → 0, clamp `[-1,1]`, round-to-nearest S16,
  `-1 → -32768`, `+1 → +32767`, no dithering); unknown encodings/channels/rates
  return `ErrFormatMismatch`; sink `achieved` reporting remains S16LE. Startup
  sink prewarm opens at `sink_prewarm_rate_hz` and the default engine's
  advertised mono `default_format` (S16LE or F32LE); only unknown/non-mono
  formats skip prewarm (the discard/reopen mismatch path is retained).
- **SDK 1.2.0 hardening.** Panic recovery in `Adapt` and server interceptors
  returns `codes.Internal` and logs the stack at ERROR; `context.Canceled` /
  `DeadlineExceeded` and gRPC status codes are mapped/preserved; engine errors
  are truncated to at most 1024 bytes before crossing the wire. The chunker
  flushes the first PCM chunk immediately (no timer; leading marks do not
  delay it), accumulates subsequent PCM to ~20 ms, and returns an error on
  invalid PCM or a mid-utterance format change. `ConfigPath`/`ConfigBytes`
  return `ErrNoConfig` when the host omits `VOICEGO_PLUGIN_CONFIG`.
  Standalone debugging is enabled by `VOICEGO_ENGINE_STANDALONE` or
  `enginesdk.WithStandalone(addr)` (default `127.0.0.1:7700`); the SDK does
  **not** parse a `--standalone` CLI flag. `debug_grpc` build tag enables
  reflection.
- **Plugin tooling and conformance.** New `cmd/voicego-plugin` CLI:
  `init <name> [--dir] [--voicego] [--force]` scaffolds a nested external
  module; `check <binary> [--config] [--json]` runs the conformance checks
  (exit 0/1/2; `--json` emits `{ok, binary, config, errors}`). New
  `pkg/sdk/engine/enginetest` kit (`CheckServer`, `CheckEngine`,
  `CheckBinary`) for in-process/raw/binary catalog, validation, synthesis/PCM,
  cancel and lifecycle checks. New `examples/external-engine/` nested module
  (`example.com/voicego-engine-hello` with `replace ../..`, optional config and
  `enginetest.CheckEngine`). `make plugin-contract` checks the public import
  boundary, builds/tests the external example offline (`GOPROXY=off`) and runs
  the CLI contract smoke; `make gate` now includes it. The CLI and example are
  source-only and are not staged into release artifacts.
- **Discovery, config and validation.** `[engines].plugin_dir` and per-engine
  `config` are now optional; the host omits `VOICEGO_PLUGIN_CONFIG` when
  `config` is empty (plugins read defaults via `ErrNoConfig`) and when set
  checks only that the config path is a readable regular file. Discovery order:
  `plugin_dir` (prepended), per-user `$XDG_DATA_HOME/voicego/plugins`
  (fallback `$HOME/.local/share/voicego/plugins`, skipped when no usable
  `HOME`), `/usr/local/libexec/voicego`, `/usr/libexec/voicego`; the resolved
  binary and parent directory must not be group/world writable
  (`mode & 0o022 == 0`, symlinks resolved). Same-directory duplicate name is
  fatal (`ErrDuplicateInDir`); cross-directory shadowing logs WARN; unconfigured
  binaries are never executed. Child env strips `LISTEN_*`,
  `NOTIFY_SOCKET`, `WATCHDOG_*`, `VOICEGO_DAEMONIZED`, all `VOICEGO_ENGINE_*`
  (including `VOICEGO_ENGINE_STANDALONE`), `PLUGIN_*` and the cookie/config,
  then re-adds the cookie and optional config path; HOME/PATH/TMPDIR/locale/
  XDG/audio are preserved. `validate = "warn"|"strict"` is fully wired:
  `warn` excludes failing engines; `strict` makes eager boot failures
  (including missing binaries) fatal, while lazy first-spawn failures log
  ERROR and fail that SPEAK without taking the daemon down. Lazy specs are
  preflighted at boot for binary discovery/config readability; zero available
  engines is always fatal. `voicegod -lint` validates config, discovery and
  boot without transports, force-validates lazy engines, reports WARN/ERROR per
  policy (unconfigured binaries, shadowing and catalog violations are WARN;
  permission, duplicate and default-engine mismatch problems are ERROR), and
  exits non-zero only on ERROR.
- **Eager boot warmup.** After an eager engine reaches READY at boot, the
  supervisor sends one `Synthesize(Text="warmup", Voice="", utterance ID
  "warmup-<name>")` and discards its PCM; failure logs WARN and leaves the
  engine READY. Respawned and lazy engines are not warmed. Plugin authors must
  tolerate this call (documented in `PLUGIN_CONTRACT.md` / `ENGINES.md`).
- **Trust model and sinks.** Engine plugins are trusted native code running as
  the daemon's user with no sandbox; only explicitly enabled config entries are
  spawned. Sinks remain in-process; there are no dynamic sink plugins. The
  sink API adds the optional additive `PauseController` interface and
  `Caps.Pausable` metadata.
- **Behavioural SSIP `PAUSE`/`RESUME` (ADR-0008).** Shared scope grammar
  (`self`/`all`/positive client UID; unknown UID success no-op; `<= 0` `406`;
  invalid `514`/legacy `410`; omitted scope `self`); replies `211 OK PAUSED` /
  `212 OK RESUMED`; level-triggered per-client dispatcher pause gate persisted
  until `RESUME`/`STOP`/`CANCEL`/disconnect/shutdown (`PAUSE all` affects live
  sessions only; idempotent). Notification-gated advisory `704 PAUSED` /
  `705 RESUMED` events per observed pause episode on started active messages;
  queued/not-yet-begun messages park silently; coalesced fast PAUSE→RESUME
  emits neither; STOP/CANCEL/preemption/device loss emit `703` and no `705`.
  Workers abort pre-first-Write attempts via an attempt-scoped context and
  retry on resume with attempt-unique utterance IDs (`u-<client>-<msg>-<attempt>`),
  send best-effort engine cancel on pre-begin abort, suspend/reset
  inter-chunk watchdogs, and stash racing chunks/EOF while paused. `STOP`
  cancels active then clears the pause gate; `CANCEL` drains/retires and
  deletes the gate. Sink `PauseController` (called from the single arbiter
  executor): `null` no-op with `Caps.Pausable=true`; ALSA hardware
  `snd_pcm_pause` with prompt `snd_pcm_drop` fallback and no paused underrun
  counting; JACK RT atomic paused gate zeroes ports and freezes the ring/read
  pointer with no underrun; host fallback holds the lease for sinks without
  the interface. **Known limitation:** a paused in-audio utterance keeps its
  output-arbiter lease (and its priority does not age), so other clients'
  speech on the same output module waits until resume/stop/cancel/preemption/
  device loss/shutdown; upstream speech-dispatcher can speak on the same
  output while one client is paused. Pre-begin preemption/stop, device loss
  and wedged Pause/Resume failure paths are contained (`ErrSinkStuck`,
  terminal failure, handle reopen).
- **BLOCK still deferred to v2.3 (ADR-0009); HISTORY minimal.** `BLOCK
  BEGIN`/`BLOCK END` remain ack-only (`260`/`261`) in v2.2: no `330`/`331`/`332`
  gating, no `GroupID`, no group-aware equal-priority preemption. The
  implementation-ready v2.3 target contract is in ADR-0009. `HISTORY` remains
  minimal: `HISTORY GET CLIENT_ID` only; bare/`GET` is `510`/`413`; other
  sub-forms and `SET HISTORY` return `380`/`299`.
- **Known deferred hardening.** Open items from the 2026-12-20 post-release
  audit (shutdown-grace exit classification, TLS revoked-session reload/402
  writer safety, text SSIP DATA total cap and catalog-reply escaping, stale
  health-watcher crash guard, SIGHUP without mTLS, capability gating, and
  remaining SSIP/CGo executor nits) are not fixed in v2.2 and are listed with
  status in `docs/ROADMAP.md`.
- **Documentation and tests.** New `docs/PLUGIN_CONTRACT.md` and
  `docs/PLUGIN_DEV.md`; updated `docs/ARCHITECTURE_V2.md`,
  `docs/ENGINE_CONTRACT.md`, `docs/PLUGIN_SDK.md`, `docs/IPC_PROTOCOL.md`,
  `docs/CONFIG.md`, `docs/ENGINES.md`, `docs/INSTALL.md`, `docs/SPEC_V2.md`,
  `README.md`, `examples/README.md`, `SSIP_VERBS.md`,
  `docs/WIRE_DIVERGENCES.md`, `contrib/orca/README.md`, `docs/LISTENING.md`
  (pause/resume scenario G, synthetic F32LE check, PID-scoped safety),
  `docs/ROADMAP.md`, `docs/DEPLOYMENT.md`, `docs/MIGRATION.md`. Tests added in
  the working tree cover strict PCM across dispatch and sinks, pause/resume in
  server/dispatch/arbiter and the ALSA/JACK/null sinks, attempt-unique IDs,
  plugin discovery/strict validation/permissions, SDK chunker/hardening/adapt,
  the conformance kit, CLI and `--lint`; `make gate` includes
  `plugin-contract`.

> **Later note (v2.2.0):** the v2.1.0 `.hardened` unit is no
> longer byte-identical to `voicegod.service`: it has the same unit directives
> with a header comment explaining the legacy compatibility filename. Install
> `voicegod.service`.

## v2.1.0 — 2026-12-20

Release and packaging wave: prebuilt Linux artifacts (`.deb` and tarball with
`install.sh`), UPX-compressed executables, bundled piper libraries, all-engine
packaging with graceful exclusion and default-engine fallback, and a GitHub
release pipeline. The accumulated post-v2.0.4 changes are detailed in the
v2.1.0 sections below.

- **Release build and packaging.** `scripts/build_release.sh`
  (`make release`) builds `voicegod` (`alsa_real,jack_real`, linking no TTS
  library) and all four real engine plugins (`espeak-ng`, `espeak`, `rhvoice`,
  `piper`), verifies the linkage invariant on the staged binaries, and produces
  `voicego-<version>-linux-<arch>.tar.gz` and
  `voicego_<version>_<arch>.deb` via `packaging/build_packages.sh`, with
  `SHA256SUMS`. Release CI also generates a deterministic CycloneDX 1.5 SBOM
  with `scripts/gen_sbom.sh`. The package carries `/usr/bin/voicegod`, engine
  plugins and piper libraries under `/usr/libexec/voicego`, configs from
  `configs/release/` under `/etc/voicego` (dpkg conffiles), systemd user units
  under `/usr/lib/systemd/user/voicegod.{service,socket}` (not enabled or
  started by maintainer scripts), and docs plus the Orca add-on under
  `/usr/share/doc/voicego`. `packaging/install.sh` installs the tarball per
  user (`~/.local` default) or with `--system`, rewrites config and unit paths
  to the installed prefix, backs up differing files, and supports
  `--uninstall`/`--purge-config`; it never starts or stops services.
- **UPX-compressed release executables.** Release builds pack `voicegod` and
  every engine plugin with `upx --best --lzma` (`UPX=1` default; `UPX=0`
  disables) and verify each with `upx -t`. Bundled shared libraries are not
  packed. Packed binaries run normally: `voicegod -version` reads embedded
  build info and piper's `$ORIGIN/lib` rpath resolves its bundled libraries;
  linkage verification decompresses a scratch copy with `upx -d`. The
  trade-off (decompression at each spawn) is documented in `docs/INSTALL.md`
  §9.
- **Bundled piper libraries.** The release build copies
  `libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so` and
  `libonnxruntime.so` from the sherpa-onnx Go module into
  `/usr/libexec/voicego/lib/` and asserts via `ldd` that the piper plugin
  resolves them there rather than from the build host's module cache. Voice
  models are not shipped; placement is covered in `docs/INSTALL.md` §5 and
  `/usr/share/voicego/piper-models/README`.
- **All engines enabled: graceful exclusion and default-engine fallback.** The
  packaged root config enables all four engines. An engine whose binary,
  runtime library, voice data or model directory is unavailable is logged at
  WARN and excluded at startup while the remaining engines keep serving; boot
  is fatal only with zero available engines. Piper stays lazy (excluded on
  first failed use unless `load = "eager"`). If `[defaults].engine` is
  excluded, the daemon logs a WARN and falls back to the first available
  enabled engine (preferring a ready eager engine) for `GET OUTPUT_MODULE`,
  prewarm and requests. `voicegod -lint` logs excluded engines as WARNs and
  fails when no engine is available at boot or on invalid config/defaults.
  New `voicegod -version` prints the runtime version, Go version/OS/arch and
  embedded `debug.ReadBuildInfo` metadata (VCS revision, `GOAMD64`).
- **GitHub release pipeline.** `.github/workflows/release.yml` runs on
  `voicego-v*` tags and manual `workflow_dispatch` (optional `version`,
  `publish` and `pgo` inputs): builds on `ubuntu-22.04` (glibc 2.35) with Go
  1.26.12 and the native prerequisites, generates the SBOM, verifies the
  tarball and `.deb` with `scripts/release_check.sh` in an isolated prefix
  (null sink, private socket, UPX/linkage/version/lint/SSIP probes), uploads
  workflow artifacts, and publishes a GitHub Release with changelog notes.
  Authored and validated locally; not yet executed on GitHub-hosted runners.
- **End-user and packaging documentation.** New `docs/INSTALL.md` covers
  `.deb` and tarball installation, first-run verification, engine
  enabling/disabling and graceful degradation, piper models, audio output,
  client setup, binary size/UPX and troubleshooting; `packaging/README.md`
  documents the packaging assets and `scripts/README.md` covers the release
  build/check/PGO scripts. `docs/DEPLOYMENT.md`, `contrib/systemd/README.md`
  and `contrib/orca/README.md` were updated for packaged installs.
- **Also in v2.1.0.** Go 1.26.12 toolchain and dependency bump with clean
  `govulncheck` scan; hybrid post-quantum TLS key exchange test; supervision
  hardening and systemd notify/watchdog/socket activation (ADRs 0003–0006);
  SSIP conformance and engine parameter wave over ProtocolMinor 2;
  latency/bench gates and startup sink prewarm; observability metrics; and
  stability fixes (STOP/SPEAK race, panic containment, sink recovery). See the
  v2.1.0 sections below for details.

## v2.1.0 (2026-12-20) — Go 1.26.12 toolchain, supply-chain tooling and final polish

- **Go 1.26.12 toolchain and dependency bump.** `go.mod` now declares `go 1.26.0`
  and `toolchain go1.26.12` (was `go 1.24.0` / `toolchain go1.24.4`); the
  project-local toolchain was updated to Go 1.26.12 with the 1.24.4 tree kept
  as a fallback. Dependencies were bumped to `google.golang.org/grpc v1.86.0`,
  `golang.org/x/net v0.65.0`, `golang.org/x/sys v0.51.0`,
  `golang.org/x/text v0.45.0`, `google.golang.org/protobuf v1.36.12` and a
  newer `google.golang.org/genproto/googleapis/rpc`; `sherpa-onnx-go-linux` is
  now a direct requirement. With these versions the pinned `govulncheck`
  (`golang.org/x/vuln v1.11.0`, run via `make vuln`) reports 0 vulnerabilities,
  clearing the gRPC/`x/net` findings from the pre-bump scan recorded in
  `docs/reports/2026-12-20-go-engineer-toolchain-ci.md`.
- **Post-quantum hybrid key exchange for mTLS.** Go 1.26's default TLS 1.3
  configuration negotiates `X25519MLKEM768` out of the box (no
  `CurvePreferences` override); new `internal/transport/pqc_test.go`
  (`TestTLSTransport_PQCHybridKeyExchangeDefault`) verifies the negotiated
  group and that full mTLS client-certificate verification is unchanged.
  `GODEBUG=tlsmlkem=0` disables the hybrid groups. Documented in
  `MTLS_SETUP.md` and `README.md`.
- **CI workflow.** Added `.github/workflows/ci.yml` (pinned to Go 1.26.12):
  stub build / `CGO_ENABLED=0` build, vet and gofmt; tests + race; native
  `ctest` + `make verify-ldd`; real-headless sink tests; SBOM artifact +
  govulncheck; optional `workflow_dispatch` `bench-gate` and
  `client-conformance` jobs. Authored and YAML-validated locally; not yet
  executed on GitHub-hosted runners.
- **Supply-chain and optimization targets.** New `make vuln`
  (`scripts/check_vuln.sh`: pinned govulncheck v1.11.0 installed under
  `build/tools/`, preserving its exit codes without touching
  `go.mod`/`go.sum`), `make sbom` (`scripts/gen_sbom.sh` + `scripts/sbom.go`:
  deterministic CycloneDX 1.5 JSON from the Go toolchain, no timestamps or
  host paths) and `make pgo` (prints the manual PGO workflow; no
  `default.pgo` is committed). Documented in `scripts/README.md`.
- **PipeWire sample sink config and listening docs.** Added
  `configs/outputs/alsa-pipewire.toml` (`device = "pipewire"`, following the
  WirePlumber default sink, same sink name `alsa` as `alsa.toml`, so include
  exactly one) and documented desktop PipeWire vs legacy JACK2 listening
  setups, sink selection and verification in `docs/LISTENING.md` and
  `docs/DEPLOYMENT.md`.
- **ADR records.** Finalized ADR-0001/0002 as accepted/implemented (output
  arbiter; bounded priority queue with scoped STOP/CANCEL) and added
  ADRs 0003–0006 (plugin process lifecycle, systemd readiness/watchdog/socket
  activation, restart/session-handoff non-goal, optional sink device events and
  diagnostics) with rows in `docs/decisions.md`; see the supervision section
  below for details.
- **Docs and safety pass.** Consistent Go 1.26.12 references, PQC mTLS note,
  systemd unit repository links, JACK2 restart-recovery comment, ADR citation
  fixes, and safe PID-scoped shutdown/crash-simulation guidance in
  `docs/LISTENING.md` §6 (no kill-by-name commands).

## v2.1.0 (2026-12-20) — supervision, systemd integration and sink device events

Supervision hardening, service integration and optional sink device events
(ADRs 0003–0006). Latency/prewarm gates are in the section below; SSIP
conformance and engine parameters follow after this one.

- **Engine plugin process lifecycle (ADR-0003).** Linux plugin children now
  get `Pdeathsig=SIGKILL`, `Setpgid` (their own process group) and a 2 s
  `WaitDelay`, started from a supervisor-owned pinned OS thread so the death
  signal stays armed; kills address only process groups the daemon created and
  escalate from go-plugin `Kill` to group `SIGKILL` after `KillTimeout`
  (default 3 s), with an abandoned-kill counter. Children receive a sanitized
  environment (systemd `LISTEN_*`/`NOTIFY_SOCKET`/`WATCHDOG_*`,
  `VOICEGO_DAEMONIZED`, the magic-cookie key, `VOICEGO_PLUGIN_CONFIG` and host
  `PLUGIN_*` removed) with go-plugin `SkipHostEnv=true` and a runner merge so
  synthetic handshake keys override host values.

  > **Later note (v2.2.0):** the host now also strips all
  > `VOICEGO_ENGINE_*` (including `VOICEGO_ENGINE_STANDALONE`) and re-adds the
  > cookie plus `VOICEGO_PLUGIN_CONFIG` only when the optional per-engine
  > `config` is non-empty; HOME/PATH/TMPDIR/locale/XDG/audio are preserved. See
  > the top v2.2 section. go-plugin sockets live under
  a per-daemon 0700 runtime directory (`$XDG_RUNTIME_DIR/voicego/plugins`, else
  `<tempdir>/voicego-<uid>/plugins`); an ownership lock scopes stale
  `plugin-dir*` reaping, and non-holding supervisors use isolated per-owner
  dirs so sibling daemons are never reaped. Restart budget resets only after a
  respawned engine stays READY for `StableResetAfter` (default 60 s), crash
  causes are classified `exit`/`health`/`wedge`/`spawn`, health checks use a
  context-bounded `Check` (1 s interval/timeout), and repeated manager panics
  are capped (engine `DEAD`). Shutdown is phased within `-shutdown-grace`
  (default 5 s): stop accepting → session drain/shutdown (20%) → dispatcher
  drain/workers (40%, reserving 35% engine + sink reserve) → engine shutdown →
  sink close → auxiliary; `-shutdown-grace <= 0` forces immediate cancellation
  and process-group kills, and startup error paths use a fresh bounded context.
  `Server.Serve` returning unexpectedly is a non-nil `run` error (non-zero
  exit). Metrics: `voicegod_engine_state`, `_crashes_total`,
  `_restart_attempts_total`, `_restarts_total`, `_restart_triggers_total`,
  `_dead`, `_kill_abandoned_total`, `_restart_backoff_seconds`.
- **systemd readiness, watchdog and socket activation (ADR-0004).** New
  stdlib-only `internal/sdnotify` (`READY=1`, `STOPPING=1`, `WATCHDOG=1`,
  `WATCHDOG_USEC/2` clamped 100 ms–30 s). `voicegod` sends `READY=1` only
  after validation, supervisor boot, sink/TLS construction and all accept
  loops are running (`-lint` never sends it), `STOPPING=1` immediately on
  SIGTERM/SIGINT before drain, and `WATCHDOG=1` every `WatchdogSec/2` only
  while accept loops are alive and at least one engine is non-terminal
  (lazy `REGISTERED` counts healthy; all-`DEAD` withholds keepalive).
  `contrib/systemd/voicegod.service` is now `Type=notify` with
  `NotifyAccess=main`, `WatchdogSec=30s`, `TimeoutStartSec=120s`,
  `TimeoutStopSec=15s`, `Restart=on-failure`, `RestartSec=1s`,
  `StartLimitIntervalSec=120`/`StartLimitBurst=10`, `KillMode=mixed`,
  `RuntimeDirectory=voicego`/`StateDirectory=voicego` (0700),
  `LimitNOFILE=8192`/`LimitMEMLOCK=64M`/`LimitRTPRIO=95` and the strict
  sandbox; `.hardened` is kept as an identical compatibility filename.
  Optional `voicegod.socket` (+ `voicegod-socket.conf` drop-in) enables UNIX
  socket activation: `LISTEN_PID`/`LISTEN_FDS`/`LISTEN_FDNAMES` parsing
  (max 1024, PID mismatch falls back), descriptor selection by name
  (`voicego`, then `ssip`, or sole fd), claim **before** any engine spawn
  (CLOEXEC duplicate, unselected fds closed), sidecar `<socket>.lock`,
  configured path/inode verification via `unix_diag` with `/proc/net/unix`
  fallback, no unlink of an activated path on close, error if
  `transports.unix.enabled=false`, and explicit rejection of mTLS on an
  activated UNIX socket. `scripts/check_systemd_units.sh` + `make
  systemd-units` statically verify unit keys/paths and run in `make gate`.
  Live systemd/sandbox/socket-activation verification remains a `/live-test`
  follow-up (docs mark it pending).

  > **Later note (v2.2.0):** `.hardened` is still a compatibility
  > filename with the same unit directives, but it is no longer byte-identical:
  > its header comment explains the legacy name. Install `voicegod.service`.
- **Restart / session handoff non-goal (ADR-0005).** Full zero-downtime
  restart, live SSIP connection migration, session-state transfer and engine
  handoff are explicitly non-goals. Supported upgrade is socket activation
  keeping the listener/inode alive plus bounded drain: new SPEAK/CHAR/KEY/
  SOUND_ICON during drain get synchronous `502 ERR SERVER SHUTTING DOWN`,
  queued requests get `703`, an active utterance may finish only within the
  20% session-drain window (~1 s default) or ends `703`/EOF, clients reconnect,
  and queued messages are not replayed across processes. Documented in
  `docs/DEPLOYMENT.md` §2.3 and `contrib/systemd/README.md`.
- **Optional sink device events and diagnostics (ADR-0006).** Additive
  `pkg/api/sink/events.go` defines `EventKind` (`DeviceLost`, `DeviceReset`),
  `Event` and the optional `EventSource` interface (`Events() <-chan Event`;
  buffered, non-blocking, RT-safe, closed once during `Close`), plus
  `Caps.EventSource`. The JACK2 sink registers `jack_on_info_shutdown`/
  `jack_on_shutdown` with a status-poll fallback, emits loss/reset from a
  non-RT monitor, and fails fast on write/drain after loss; the output arbiter
  marks the handle broken, revokes the active lease without calling the dead
  backend, reopens a fresh handle for queued leases (at the new rate for a
  reset), ignores unknown kinds, treats a closed channel as teardown, and
  records `voicegod_sink_device_loss_total{module,kind}`. ALSA keeps
  error-driven recovery and implements the optional `Diagnostics`
  (`Underruns`) interface added in the latency section. Also exposes
  `voicegod_preemptions_{queued,active}_total`,
  `voicegod_sink_residual_cancels_total` and `voicegod_sink_stuck_events_total`.
- **ADR records.** Accepted ADR-0001/ADR-0002 (implemented) and added
  ADR-0003 (plugin process lifecycle/env/shutdown), ADR-0004 (systemd
  readiness/watchdog/socket activation), ADR-0005 (restart non-goal) and
  ADR-0006 (sink device events/diagnostics) with rows in
  `docs/decisions.md`. The supervision contract numbered the first three
  proposed records ADR-006/ADR-007; they are filed as 0003–0005 after the
  existing sequence.

## v2.1.0 (2026-12-20) — SSIP conformance and engine parameter wave

Client-conformance fixes (G1/G8/G10/G11/G12/G14) and the ProtocolMinor 2
parameter wave (G2–G6/G13). Detailed wire mapping in
`docs/WIRE_DIVERGENCES.md`, verb matrix in `SSIP_VERBS.md`, engine behaviour in
`docs/ENGINE_CONTRACT.md` §8b.

- **Notifications (G1/C-6).** `SET self NOTIFICATION <event> on|off` for
  `begin`, `end`, `index_marks`, `pause`, `resume`, `cancel`, `all`
  (case-insensitive) answers `220 OK NOTIFICATION SET`; notifications default
  **off** (mask 0). The mask is snapshotted per accepted message at admission;
  `701`/`700`/`702`/`703` are gated by their bits, while post-admission
  terminal failures bypass the mask (safety exception, text `703`/binary
  id-carrying error). `pause`/`resume` bits are stored but no `704`/`705`
  events are emitted while PAUSE/RESUME are ack-only.

  > **Later note (v2.2.0):** behavioural `PAUSE`/`RESUME` landed
  > (ADR-0008); `704`/`705` are now emitted when the message's admission-time
  > `pause`/`resume` notification bits are set. See the top v2.2 section.
- **STOP vs CANCEL and scope grammar (G8/C-3).** `STOP`, `CANCEL`, `PAUSE`,
  `RESUME` and `SET` share the `self` / `all` / positive numeric client-UID
  scope parser (numeric tokens are never message ids; omitted scope on
  STOP/CANCEL/PAUSE/RESUME means `self`). `STOP` cancels only the active
  request per matching triple and leaves queues/workers intact
  (`210 OK STOPPED`); `CANCEL` cancels active plus drains queued requests with
  `703` (no `701`) and retires the worker (`213 OK CANCELED`); unknown
  positive UID is a success no-op; `<= 0` is `406`, invalid token `514`
  (legacy `410`). This implements ADR-0002 Amendment 1
  (`docs/adr/0002-bounded-priority-queue.md` §6).
- **Reply-code profiles and SET/GET validation (C-1, G10, G14).** New
  `[ssip] reply_code_profile` selects `"upstream"` (default; canonical
  speech-dispatcher codes/phrases such as `205/206/207/220/245/263`,
  `301–317`, `340`, `380`, `406`, `500/501/510/511/513/514`) or `"legacy"`
  (deprecated historical voicego 4xx family, kept for one release); unknown
  values fail config validation. `SET NOTIFICATION`/`SET` scope errors,
  missing/extra args, non-integer and non-boolean values map per profile;
  numeric `RATE`/`PITCH`/`VOLUME`/`PITCH_RANGE` still clamp to `[-100, 100]`;
  unknown `SET OUTPUT_MODULE` remains fail-fast `312` (legacy `422`); empty
  SPEAK payload answers `227 OK MESSAGE CANCELED`; `GET OUTPUT_MODULE`
  returns the effective engine, `GET VOICE_TYPE` returns `NO_VOICE`/uppercase,
  `GET LANGUAGE` returns the canonical tag; `HISTORY GET CLIENT_ID` stays
  `245`, unsupported `HISTORY` forms return `380` (legacy `299`).
- **Language tags (G11).** BCP-47 tags are normalized case-insensitively on
  `SET LANGUAGE`, catalog lookup/fallback and `LIST`/`X-` output (canonical
  emission, primary-tag fallback, deduped language lists); invalid UTF-8 is
  `501`. Engine plugins normalize their catalogs/resolution accordingly.
- **LIST filters (G12/G14).** `LIST SYNTHESIS_VOICES [language [variant]]`
  supports case-insensitive language (with primary-tag fallback) and
  case-insensitive variant filters (`none` matches the empty variant), emits
  `249-<name>\t<language>\t<variant>` with `none` for empty fields, and still
  sends the `249` terminator on an empty match. Single-argument `X-VOICES`
  underscore tags remain unnormalized (use `en-US` or the two-argument form).

  > **Later note (v2.2.0):** single-argument `X-VOICES` underscore
  > tags are now normalized via the public language helpers (`en_US` is
  > accepted like `en-US`). See the top v2.2 section.
- **Engine parameter wave — ProtocolMinor 2 (G2–G6, G13).** `SynthRequest`
  gains fields 11–14 (`pitch_range`, `cap_let_recogn`, `voice_type`,
  `kind: UtteranceKind` for SPEAK/CHAR/KEY/SOUND_ICON) and `Capabilities` gains
  advisory bits 7–11 (`supports_punctuation`, `supports_cap_let_recogn`,
  `supports_pitch_range`, `supports_voice_type`, `supports_spelling`); the
  effective minor is `min(host, plugin)`. `PUNCTUATION`, `CAP_LET_RECOGN`,
  `PITCH_RANGE`, `VOICE_TYPE`, `SPELLING` and verb kind are snapshotted per
  message at admission. Fields 9–10 (`punctuation`, `spelling`) are always
  forwarded; fields 11–14 are filled only for plugins at minor >= 2, and for
  older plugins the host restores `CHAR`/`KEY "space"` to the literal token
  and logs one WARN per (engine, dropped feature) when the client explicitly
  requested it. Updated engines: espeak-ng and classic espeak apply all
  parameters (espeak-ng `PUNCTUATION`, capitals/pitch-rise, pitch range around
  baseline 50, `SetVoiceByProperties` voice type, rune-wise spelling, upstream
  `tts:char`/`tts:key`/`<audio>` markup; new TOML `capital_pitch_rise`,
  `pitch_range_baseline`, `sound_icons_dir`); RHVoice applies punctuation,
  capitals, voice type with language-default fallback, plain-text spelling and
  WARNs once for pitch range; piper maps CHAR/KEY tokens and picks the
  catalogue language-default voice, treating other parameters as no-ops with
  once-per-process WARNs.
- **Deferred (documented).** `BLOCK` grouping and `332` in-block errors (G7)
  remain ack-only; behavioural `PAUSE`/`RESUME` and `704`/`705` events (G9)
  remain ack-only; full `HISTORY` operations return `380`/`299`. Equal-priority
  `TEXT`/`NOTIFICATION` preemption stays gated on `BLOCK` grouping.

  > **Later note (v2.2.0):** behavioural `PAUSE`/`RESUME` and
  > `704`/`705` events are implemented (ADR-0008); `BLOCK` remains ack-only
  > and is deferred to v2.3 (ADR-0009); `HISTORY` remains minimal
  > (`HISTORY GET CLIENT_ID` only). See the top v2.2 section.

## v2.1.0 (2026-12-20) — testing, CI and final polish

- **Test lanes and Makefile targets.** Default `make test`/`make race` stay
  stub-only, run with `-shuffle=on` under an isolated per-run `TMPDIR`
  (`scripts/with_test_tmp.sh`), and `make race` covers all packages; host
  prerequisite compile/run checks are opt-in. New targets: `make real-prereqs`
  (`scripts/check_native_prereqs.sh` reports headers/libs/sherpa/voice data),
  `make real-prereq-tests` (`-tags voicego_real_prereq`, `TestRealPrereq_*`),
  `make ctest` (espeak/espeak-ng C callback/ringbuffer suites via
  `scripts/run_ctest.sh`, `CTEST_STRICT=1` makes skips fail), `make
  real-headless-tests` (real-tag ALSA `null` PCM and fake-JACK-handle sink
  tests via `scripts/run_real_headless_tests.sh`, `REAL_HEADLESS_STRICT=1`),
  `make clean-tmp-regression` (`scripts/test_clean_tmp_regression.sh`),
  `make client-conformance` (Python speechd/libspeechd tests) and
  `make systemd-units`. `make gate` now includes `ctest`,
  `real-headless-tests`, `clean-tmp-regression`, `systemd-units` and the
  real-tag build/linkage verification.
- **Test coverage and harness hygiene.** Added coverage across
  `internal/daemon`, `cmd/voicegod` (harness cleanup, short-socket paths,
  supervisor shutdown, conformance against stock Python `speechd` and
  libspeechd with clean skips when absent), `internal/dispatch` (sentence
  segmentation, wedge deadlines, queue/params wave), `internal/plugin` (state
  machine, supervision, shutdown race, test artifact cleanup in `TestMain`),
  `internal/safego`, `internal/server` (engine directory/X-verbs, long lines),
  `internal/sink/factory` (fresh instance per open), `pkg/sdk/engine` chunker
  edges, `internal/ssip` fuzz targets, and real-tag ALSA/JACK edge tests.
  `scripts/clean_test_tmp.sh` gains age/shape/legacy-root guards plus its
  regression test; test binaries built in `cmd/voicegod` and `internal/plugin`
  are removed by package `TestMain` so direct `go test` runs do not leak
  scratch binaries.
- **Docs and ADRs.** Final polish pass on `README.md`, `docs/ROADMAP.md`
  (explicit non-goals: D-Bus Spiel, live session handoff; backlog: native
  PipeWire/Pulse sink, engine pool/piper streaming, SIMD after profiling),
  `docs/MIGRATION.md`, `docs/SPEC_V2.md`, `docs/ARCHITECTURE_V2.md`,
  `DESIGN_OBSERVABILITY.md` and `docs/ENGINE_CONTRACT.md`; accepted ADRs
  0001/0002 and added 0003–0006 with `docs/decisions.md` rows. Benchmark
  baselines and comparison rules remain under
  `docs/reports/bench-baselines/` (see the latency section below).

## v2.1.0 (2026-12-20) — latency gates, prewarm and performance gates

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

  > **Later note (v2.2.0):** startup prewarm now opens at the
  > default engine's advertised mono `default_format` (S16LE or F32LE); only
  > unknown or non-mono formats skip prewarm. F32LE is accepted end-to-end by
  > the ALSA/JACK sink adapters and normalised to S16LE internally. See the top
  > v2.2 section.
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

## v2.1.0 (2026-12-20) — observability metrics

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
  > **Later note (Unreleased — supervision/latency waves):** the registry now
  > also exports engine lifecycle/restart/kill metrics (`voicegod_engine_*`),
  > split request clocks (`synth_start`, `synth_rpc`, `sink_open`,
  > `sink_handoff`), sink prewarm/underrun/device-loss/residual-cancel/stuck
  > counters and queue preemption counters; see the top sections and
  > `DESIGN_OBSERVABILITY.md` §3.

## v2.1.0 (2026-12-20) — Sprint 0 correctness fixes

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
  > **Later note (Unreleased — supervision):** this was the first bounded-health
  > step; full process groups/`Pdeathsig`, bounded group kills, sanitized env,
  > runtime dirs, stability-window restarts and phased shutdown budgets landed
  > in ADR-0003 (top section).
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
  > **Later note (Unreleased — supervision):** shutdown is now sequenced in
  > per-phase budgets within `-shutdown-grace` with sink close after engine
  > stop (ADR-0003); the residual-cancel guarantees above are preserved by the
  > Output Arbiter (ADR-0001/ADR-0006).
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
  > **Later note (Unreleased — testing/CI):** `make gate` now also runs C
  > callback tests, real-tag headless sink tests, clean-tmp regression and
  > systemd-unit checks; see the testing/CI section at the top.

## v2.1.0 (2026-12-20) — fast sink open timeout

- The audio-device open attempt is now bounded by 1.5 s (was 10 s), configurable
  with `[server] sink_open_timeout_ms` / `dispatch.Config.SinkOpenTimeout`. While
  the device is down a SPEAK fails after at most that long; further SPEAKs fail
  immediately while the abandoned open is pending, and speech resumes when the
  device is back.
- In binary-framing sessions the asynchronous error reply carries the message id
  on a continuation line (`502-<id>` / `502 ERR INTERNAL`, `503-<id>` /
  `503 ERR ENGINE_DEAD`), like `225`. Text-SSIP sessions keep the bare line,
  because stock clients treat only 7xx lines as asynchronous.
  > **Later note (Unreleased — Sprint 0 correctness fixes):** text sessions now
  > deliver post-admission failures as a terminal `703 CANCELED` event so stock
  > Python/libspeechd clients are not desynchronised; see the Sprint 0 section
  > below. Pre-admission enqueue failures stay synchronous `502` in both
  > framings.

## v2.1.0 (2026-12-20) — stability fixes (merged from fix/p0-stability)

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
