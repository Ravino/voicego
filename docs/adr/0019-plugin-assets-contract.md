# ADR-0019: Unified plugin assets contract, clean schema-2 cutover, and install/runtime separation

- **Status:** Proposed (owner approved direction 2026-12-23 with two corrections: no legacy compatibility layer; strict install-time vs runtime separation)
- **Date:** 2026-12-23
- **Deciders:** owner, architect
- **Supersedes:** None. **Amends** ADR-0017 §2.9 (`runtime.requirements` model extension point, per-version catalog `model_assets`, `config_schema` metadata) and the plugin manifest/catalog extension points it reserved.
- **Related:** ADR-0017 `docs/adr/0017-voicego-ctl-and-plugin-distribution.md` (configuration service, SIGHUP reconcile, plugin install transaction, catalog signing); ADR-0007 `docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md` (manifest/bundle trust); `docs/reports/2026-12-23-architect-plugin-assets-automation.md` (detailed design); `docs/reports/2026-12-23-architect-engine-runtime-assets.md`; `docs/reports/2026-12-23-architect-plugin-ux-plan.md`; baseline code at `7c3a94c` (`internal/pluginmgr/model_assets.go`, `model_install.go`, `catalog.go:67-72,574`).

## 0. Changelog

- 2026-12-23 — Proposed. Replaces piper-shaped `model_assets` with one generic asset contract: manifest schema 2 (`runtime_config` + `assets.kinds` with `install_options` and `seeds`), catalog schema 2 with plugin-level `assets[]`, canonical `voicego plugin asset` CLI, asset ledger v1, bundled-only native libraries, manual approval in a protected signing environment. No dual-write or legacy reader; schema-1 clients reject schema-2 catalogs cleanly. Install-time asset options and runtime engine configuration are separate layers with separate ownership, validation, persistence and precedence.
- 2026-12-23 — Owner requirements added. (a) Licenses are transparency metadata, not a gate: mandatory license/provenance fields remain and are displayed, but nonfree/unknown assets are selectable/recommended like any other and no license-class consent/exclusion policy exists. (b) Cross-distro portability: static no-cgo host probe (arch, glibc version, libstdc++ GLIBCXX max, kernel; distro informational), per-artifact `host_requirements` in schema 2, deterministic oldest-compatible selection with clear rejection diagnostics, private bundled native libs under `$ORIGIN/lib` RPATH, and a pinned-baseline build/smoke CI matrix (glibc 2.31, 2.36, newer as needed; amd64 now, arm64 hooks).

## 1. Context

- **Asset provisioning is piper-shaped and engine-special-cased.** Catalog `model_assets` live on `CatalogVersion` (`catalog.go:72`), plan/extract/ledger code is piper-specific (`model_install.go`, `model_assets_extract.go`), requirements only know `system|bundled|user` (`manifest.go:68-85`), catalog metadata generation branches on engine names (`scripts/plugin_catalog_metadata.py:395-581`), and the CLI exposes `--model/--all-models/--no-models` (`cmd/voicego/plugin.go:40-46`). RHVoice (voices + language data + native libraries), espeak-data and future plugins cannot be expressed without new special cases.
- **Runtime configuration already has a home.** ADR-0017 defines engine TOML files (`engines/<name>.toml`, `engines.d/`), the shared config service (`internal/configedit`), typed plugin schema (`config_schema`), SIGHUP reconcile and read-only SSIP discovery; SSIP `SET` is per-client session state. Current model install already seeds `models_path` and a fresh template's `default_voice` (`model_install.go:747-852,952-993`).
- **The earlier proposal conflated the two layers.** It let asset `options` contain `secret: true` and `outputs` write engine config, which would turn install metadata into a backdoor for runtime parameters with conflicting ownership and precedence.
- **Compatibility complexity is not wanted.** The owner directed a clean contract: no dual-write of `model_assets`, no migration/legacy-reader layer unless strictly required for published artifacts, breaking changes signalled by schema/contract versions and `min_voicego`. Schema-1 hosts already reject unknown catalog `schema_version` (`catalog.go:574`) and manifest schema (`manifest.go:145`).
- **Trust and automation are manual.** Catalog publication is a manual script (`build_plugin_catalog.py --publish`); CI holds public trust-key variables only (`release.yml:24-28`). Native libraries (RHVoice, espeak) are redistributed with licensing/ABI constraints; linked libraries must stay in bundles for now.
- **Hosts vary across distros and ABI baselines.** Users run Ubuntu (20.04/22.04/24.04 and derivatives), Debian 11/12/13, Mint and Arch with different glibc versions (2.31 to 2.41+), host libstdc++/GLIBCXX versions, kernels and architectures. A single hardcoded native build either fails with symbol-version errors on older distros or unnecessarily excludes them. The static `voicego` binary cannot use cgo and must detect compatibility itself, without shelling out to `ldd`, `ldconfig` or `getconf`.
- **Owner policy:** license data is recorded and displayed for transparency but does not block installation or recommendation; cross-distro artifact selection is a first-class contract requirement.

## 2. Decision

### 2.1 Two disjoint layers

1. **Install-time asset layer.** Manifest `assets.kinds.<kind>` (bundle, publisher-signed) plus catalog plugin-level `assets[]` descriptors (catalog-signed). Controls asset identity, provenance, target binding, layout validation, artifact selection and optional initial seeding through `install_options` and `seeds`.
2. **Runtime configuration layer.** Manifest `runtime_config` schema (engine adapter/config layer), persisted in engine TOML/drop-ins, validated and edited via the shared config service, activated by SIGHUP reconcile. SSIP `SET` remains a non-persisted per-client session override.

Rules:
- `install_options` are data-only selections (artifact `variant`, asset selection, seed choice such as `initial_default`); no runtime behavior keys, paths, URLs, commands or `secret`.
- `seeds[]` reference only `runtime_key` fields declared in `runtime_config`, with values from asset metadata, install options or literals. A seed applies **once**, inside the install/config transaction, only when the config file is being created or the key is absent; it never overwrites an existing value and is never re-applied on asset update, plugin update, rollback or remove. Seeds are an event, not a precedence layer. Effective precedence is unchanged: SSIP session > user runtime TOML > plugin template/schema default.
- Asset commands (`list/install/update/verify/remove`) never modify runtime config after initial seeding. Removal warns and requires `--force` if a seeded value still resolves into the removed tree.
- Catalog descriptors contain no runtime parameter schema or values. Future runtime secrets live only in runtime config, not catalog/install options.

### 2.2 Manifest schema 2

Catalog-dependent plugins declare `schema_version: 2`, `compatibility.min_voicego`, `runtime_config` (replacing schema-1 `config_schema`; same field array shape), and `assets: {contract_version: 1, kinds}`. A kind declares `class` (`data` only usable in catalog; `library` reserved/rejected), `display`, `binding` (`requirement` or `engine_data` root, `runtime_key` that must exist in `runtime_config`, path policy), `layout` (`validator` from an allowlist: `generic_tree`, `piper_vits`, `rhvoice_data`, `espeak_data`), optional `install_options` (JSON-Schema subset: object, scalar types, enum/enum_source, pattern, bounds, default) and optional `seeds` (`runtime_key`, `value_from`, `only_if_option`). No executable hooks. Schema 1 remains valid only for asset-less bundles and keeps its existing `config_schema`.

Catalog schema 2 has top-level `schema_version: 2`, `asset_contract_version: 1`, `requires_manifest_schema: 2`, and plugin-level `assets[]`: `id`, kind, `asset_version`, `requires_plugin`, `min_voicego`, display/language/voice/tags, mandatory license/provenance fields (`license`, `license_url`, `license_class` free|nonfree|unknown, `source_url`, `source_revision`, `build_recipe`), graph (`requires`, `conflicts`, `replaces`), relative `install_path`, `artifacts[]` (`variant`, `url`, `sha256`, `size`, `format`, optional layout pin, and `host_requirements` per §2.5). `model_assets` and per-version asset lists are removed; the publisher emits schema 2 only. Old CLI clients reject schema 2 cleanly; 2.7 local model trees/ledgers are unrecognized and treated as `unmanaged`.

### 2.3 CLI, ledger and state

- Canonical command only: `voicego plugin asset list|install|update|remove|verify`. Install-time options use `--install-option`; runtime edits go through `voicego ctl`. No `--model` aliases or `plugin model` command.
- Ledger `$XDG_STATE_HOME/voicego/assets/<engine>.json` schema 1 plus `.voicego-asset.json` marker: id, kind, version, install options, artifact digest/size/variant, binding root/runtime_key, path, tree digest, `seeded[]`, timestamps. States: `available, cached, staged, installed, modified, missing, unmanaged, conflict, rolled_back`. One mutation lock, SHA-v cache, same-FS staging, journal, rollback; unmanaged and modified trees are never overwritten or removed without explicit `--force` (unmanaged never).
- Assets `update` only on explicit `--refresh-assets` / `plugin asset update`; catalog-removed assets stay installed with a warning; shared dependencies refcounted; `--purge` removes unchanged managed assets and ledger only.

### 2.4 Security, libraries, CI automation

- Trust split: catalog signature authenticates descriptors; manifest signature authenticates declared kinds, bindings, validators, option schemas and seed rules. Descriptor/manifest mismatch fails before staging and before commit. Two-layer validation (option schema; seed against `runtime_config`) before any write. Unsigned catalogs refuse downloads.
- Native libraries stay bundled in the signed plugin bundle (RHVoice/espeak CI-built with RPATH `$ORIGIN/lib`); catalog `library` class is rejected until a separately specified ABI metadata/ELF verifier exists. Data assets never execute during install; plugin code runs only after commit.
- Licensing transparency, no gate: `license`, `license_url`, `license_class` (`free|nonfree|unknown`) and source/provenance fields are mandatory metadata and displayed in `list`/`info`/plans, but there is no blocking license-class check or consent prompt; nonfree and unknown assets are selectable and eligible for `recommended`/`--all`/`--all-of-kind` like any other asset.
- Host compatibility metadata is publisher-derived and verified: CI derives per-artifact `host_requirements` from the built ELF and audits `NEEDED`/RPATH; the publisher refuses catalog/manifest/artifact mismatches before signing; the host re-checks the selected artifact against its probed host profile before download and after staging.
- Reuse guards: safe ids, relative path policy, no traversal/symlinks/special files, 512 MiB file / 2 GiB extracted caps, HTTPS/TLS1.3, allowlisted validators; unknown schema/contract/kind/class/validator/option/seed/host-requirement field fails closed (exit 3).
- Automation: tracked `plugins/upstreams.lock.json`; weekly read-only watch opening a tracking issue; lock-bump PRs with no secrets building reproducible unsigned schema-2 artifacts through the baseline matrix (§2.5), license/SPDX and ABI checks and matrix smoke tests; publish via `workflow_dispatch` on a protected branch with a protected GitHub Environment (required reviewers) holding `VOICEGO_PLUGIN_SIGNING_KEY_PEM`, rebuilt from the merged commit, uploading immutable per-baseline archives plus `plugin-index.json(.sig)` to the `plugin-catalog` release tag. Manual approval per publish; no auto-publish and no PR/fork signing.

### 2.5 Host compatibility and artifact selection

**Static host probe.** A pure-Go, no-cgo, no-subprocess package (`internal/hostcompat`) builds a `HostProfile` from local file reads and one `uname` syscall, cached per process, with no external tools (`ldd`, `ldconfig`, `getconf` are forbidden):
- `os`/`arch`: Linux; `runtime.GOARCH` (`amd64`, `arm64`; other arches fail with an explicit unsupported-architecture error).
- `libc`: locate `libc.so.6` through an ordered candidate list covering Debian/Ubuntu/Mint (`/lib/<multiarch>/libc.so.6`, `/usr/lib/<multiarch>/...`), Arch (`/usr/lib/libc.so.6`), Fedora/RHEL (`/lib64/libc.so.6`) and generic paths; parse the ELF (`debug/elf`) to validate machine matches `GOARCH`, read the embedded `GNU C Library ... release version X.Y` banner and, as fallback, the maximum `GLIBC_2.N` symbol version definition; report `glibc` + version. Presence of `ld-musl-*.so.1` reports `musl` (unsupported unless a catalog artifact declares `libc.type: musl`); missing/unparseable libc is `unknown`.
- `glibcxx_max`: locate `libstdc++.so.6` in the same candidate roots, parse ELF `.gnu.version_d` for the maximum `GLIBCXX_3.4.N`; absent file is `unknown` (only artifacts without a host-libstdc++ requirement remain compatible).
- `kernel_min`: parse `syscall.Uname` release (`major.minor.patch`).
- `distro`: `/etc/os-release` `ID`/`VERSION_ID`/`PRETTY_NAME`, informational only, never an input to selection.
- Failure semantics: if a field needed to evaluate an artifact cannot be determined, the probe returns a typed reason (probed paths, parse error); selection fails closed with that diagnostic, never guessing. Tests inject profiles and synthetic ELF/root fixtures; no environment override exists in production.

**Artifact metadata.** Every schema-2 catalog artifact carries `host_requirements`:
```json
{"os": "linux", "arch": "amd64",
 "libc": {"type": "glibc", "min_version": "2.31"},
 "glibcxx_max": null,
 "kernel_min": "3.2",
 "bundled_libs": ["libstdc++.so.6", "libgcc_s.so.1"]}
```
Inert data artifacts (models, voices, language data) declare `os: "any", arch: "any"` with no libc requirement. Native artifacts declare OS/arch and, when linked against host libc, `libc.type`/`min_version`; `glibcxx_max` is required only when host libstdc++ is used, otherwise `null` and `bundled_libs` lists the private libraries shipped under `lib/` (libstdc++, libgcc_s, TTS libs) with RPATH `$ORIGIN/lib`; glibc itself is never bundled. `kernel_min` is optional. Unknown `libc.type` fields or malformed semver fail validation.

**Deterministic selection.** For `asset install`/`update`/`plugin install --asset`, over the catalog's compatible artifacts:
1. Filter by `os`/`arch` (exact or `any`) and `libc.type`.
2. Test host requirements: `host.libc.version >= libc.min_version` (semver), `host.glibcxx_max >= glibcxx_max` when declared, `host.kernel >= kernel_min` when declared.
3. Choose the **oldest compatible baseline**: lowest `libc.min_version`, then lowest kernel/glibcxx requirement, then catalog order; rationale: glibc/libstdc++ are forward-compatible (built against an older baseline runs on newer distros), so the oldest compatible artifact maximizes success and is deterministic across hosts.
4. If none match, fail before download with a clear diagnostic: host profile, each rejected variant and the exact unmet constraint; exit 3. `--dry-run` and offline use the same selection; offline still requires the selected artifact in the SHA cache (or a local signed index), with unchanged cache semantics.
`asset list`/`info`/plans show the host profile and the chosen/rejected artifacts. Multiple variants are genuinely needed for different arches, libc types, or when a dependency cannot be built against the oldest baseline; a single oldest baseline per arch (e.g. glibc 2.31) covers Debian 11+, Ubuntu 20.04+, Mint and Arch, while newer baselines (glibc 2.36+) are built only when required or when retiring an old baseline.

**Build/smoke matrix.** CI builds native/cgo artifacts in pinned, reproducible baseline containers (digest-pinned): Debian 11 (glibc 2.31, baseline), Debian 12 (glibc 2.36), and a newer baseline such as Debian 13 (glibc 2.41) when useful; `amd64` enabled now, `arm64` entries pre-wired behind a matrix capability flag. Builds bundle private libs under `lib/` with RPATH `$ORIGIN/lib`, derive `host_requirements` from `readelf --version-info`/`-d` (reject `NEEDED` outside the allowlist {libc, libm, libdl, libpthread, librt, ld-linux, bundled libs}, reject absolute RPATH), and are byte-reproducible. Smoke tests run each published artifact (and the negative rejection of newer-only artifacts) in pinned containers for Debian 11/12/13, Ubuntu 20.04/22.04/24.04, Linux Mint and Arch (or equivalent glibc versions): host probe, catalog selection, install into a temp root with an ephemeral test key, engine load/conformance (`ListVoices`) and asset validator. Results are attached to the review diff; publish signs the verified catalog and immutable per-baseline archives.

### 2.6 Phases

0. Residual owner decisions (asset hosting/mirroring, schema-2 cutover floor, signer custodian/reviewers). Licensing is informational metadata only; RHVoice license/source facts are still recorded in metadata and review diff.
1. Generic core on schema 2: manifest/catalog schema 2, `runtime_config`, asset descriptor/validator registry, planner/selector, static host probe + `host_requirements` parsing, ledger/journal, `plugin asset` for piper, `providers: catalog` + `voice_data` preflight, seed-through-config-service; delete `model_assets`, `ModelLedger`, `--model` flags and piper conditionals (breaking change). Exit includes host-compat unit/fixture tests and deterministic selection.
2. Data assets and extensions: RHVoice voices/language, espeak-data, install options/seeds, update/remove/verify; metadata/display for licenses without gating.
3. Bundled CI-built libraries and schema-2 plugin releases: baseline container matrix (glibc 2.31/2.36, newer as needed; amd64 now, arm64 hooks), private-lib bundling with RPATH, derived `host_requirements`, reproducible builds, full lifecycle/purge/refcounts/recovery.
4. CI automation: lock, watch, build/review with the baseline matrix and smoke-container tests, sign/publish workflows, runbook.
5. Future network-voice plugins configured via `runtime_config`; future catalog `library` class behind ABI verifier; additional arches/baselines; third-party onboarding.

## 3. Alternatives considered

- **Dual-write `model_assets` and keep a legacy reader/migrator.** Rejected per owner correction: preserves two catalog shapes and engine-specific normalization for no durable benefit; schema-2 rejection by old clients is clean and explicit.
- **Single shared `options`/`outputs` for install and runtime parameters.** Rejected: install metadata would become a runtime config surface with ambiguous ownership, precedence and secrets handling, and catalog descriptors would carry runtime schema.
- **Keep version-scoped catalog assets only.** Rejected: voice/model data updates would require engine version bumps and manifest schema-2 releases.
- **Allow catalog `library` assets now.** Rejected: no ABI verifier; native code must stay in publisher-signed bundles.
- **Automatic publish pipeline.** Rejected: upstream assets and code need human review; approval stays manual in a protected environment.
- **Single fixed native build for all distros.** Rejected: breaks on hosts with older glibc/libstdc++ or kernels; building only on the newest distro forces glibc failures on Debian 11/Mint/Ubuntu 20.04. Host probe + per-artifact requirements + oldest-compatible selection solves it without external tools.
- **Blocking license gate/consent prompt.** Rejected by owner: license metadata stays mandatory and visible, but does not block selection, recommendation or installation.
- **Shell out to `ldd`/`ldconfig`/`getconf` from `voicego`.** Rejected: breaks static/no-cgo packaging and adds untrusted PATH/subprocess surface; pure-Go ELF parsing plus `uname` suffices.

## 4. Consequences

- Breaking release: schema-2 catalog cutover makes schema-1 CLIs fail validation until upgraded; piper must ship a schema-2 manifest; 2.7-managed model trees become `unmanaged` (still usable, not managed until removed/reinstalled). Release notes must state this.
- One generic asset subsystem replaces piper-specific code; plugin authors declare kinds, validators, install options and seed rules in schema 2; no host changes for new data kinds.
- Clear ownership: asset install commands cannot alter live runtime behavior except a one-time absent-key seed; runtime tuning stays in `ctl`/TOML/SSIP and reload semantics unchanged.
- No legacy baggage: old `model_*` code, tests and flags are removed at cutover.
- Portability: one oldest-compatible baseline per arch (glibc 2.31 amd64 initially) runs across Debian 11+, Ubuntu 20.04+, Mint and Arch; newer baselines are built only for ABI/feature necessity. Selection is deterministic and explains rejections. Host probe failure degrades to a clear error, never a wrong pick.
- Licenses: all assets show license/provenance; nonfree/unknown assets are installable and recommendable with no gate or consent step.
- CI gains a protected signing step, approval gate, multi-baseline build and smoke-container matrix; publish cadence is manual.
- Threat model unchanged for TTS linkage: `voicegod` links no TTS library; libraries only in bundles.

## 5. Metrics / how to validate

- Contract genericity: no engine-name branches in Go/catalog contract code; a test plugin with a custom data kind, `install_options` and `seeds` works through the generic CLI with no host change; piper/espeak/RHVoice share planner/ledger/transaction.
- Layer separation tests: descriptors with runtime fields rejected; options cannot reach runtime keys except seeds; `asset install/update/remove/verify` leave existing runtime TOML byte-identical; seed fires only on created file/absent key and reports skipped when a value exists; changing an install option never changes runtime config; seeds recorded in ledger `seeded[]`.
- Cutover: publisher emits no `model_assets`; schema-1 CLI rejects schema-2 catalog cleanly; 2.7 model trees appear `unmanaged` and untouched.
- Host compatibility: unit tests with synthetic ELF/version fixtures cover glibc banner/version-def parsing, GLIBCXX max, musl/unknown failure, arch mismatch, kernel compare and rejection diagnostics; selection tests prove oldest-compatible choice, determinism and exit-3 failure before download; `voicego` stays CGO-disabled and runs with no external tools; probe works without `/etc/os-release`.
- Baseline matrix: each published native artifact's derived `host_requirements` matches `readelf` audit; smoke install + engine load succeeds in every pinned container (Debian 11/12/13, Ubuntu 20.04/22.04/24.04, Mint, Arch); newer-baseline artifacts are cleanly rejected on old containers.
- Integrity/rollback: mismatch, unknown fields, unsigned download, traversal, tamper, oversized archive, modified/unmanaged tree and commit/recovery failure all fail closed; rollback restores plugin and assets.
- Automation: watch diff deterministic and mutation-free; reproducible artifacts per baseline; signing impossible without protected-environment approval; no key material in logs/artifacts; published catalog verifies with released CLI.
- Licensing: nonfree/unknown assets install via `--all`/explicit id with no prompt; license metadata displayed in list/info/plan; missing/malformed license metadata rejected at validation.
