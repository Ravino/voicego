# ADR-0019: Unified plugin assets contract, clean schema-2 cutover, and install/runtime separation

- **Status:** Implemented in v2.8.0, additively (owner approved direction 2026-12-23 with two corrections: no legacy compatibility layer; strict install-time vs runtime separation)
- **Date:** 2026-12-23
- **Deciders:** owner, architect
- **Supersedes:** None. **Amends** ADR-0017 §2.9 (`runtime.requirements` model extension point, per-version catalog `model_assets`, `config_schema` metadata) and the plugin manifest/catalog extension points it reserved.
- **Related:** ADR-0017 `docs/adr/0017-voicego-ctl-and-plugin-distribution.md` (configuration service, SIGHUP reconcile, plugin install transaction, catalog signing); ADR-0007 `docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md` (manifest/bundle trust); `docs/reports/2026-12-23-architect-plugin-assets-automation.md` (detailed design); `docs/reports/2026-12-23-architect-engine-runtime-assets.md`; `docs/reports/2026-12-23-architect-plugin-ux-plan.md`; baseline code at `7c3a94c` (`internal/pluginmgr/model_assets.go`, `model_install.go`, `catalog.go:67-72,574`).

## 0. Changelog

- 2026-12-23 — Proposed. Replaces piper-shaped `model_assets` with one generic asset contract: manifest schema 2 (`runtime_config` + `assets.kinds` with `install_options` and `seeds`), catalog schema 2 with plugin-level `assets[]`, canonical `voicego plugin asset` CLI, asset ledger v1, bundled-only native libraries, manual approval in a protected signing environment. No dual-write or legacy reader; schema-1 clients reject schema-2 catalogs cleanly. Install-time asset options and runtime engine configuration are separate layers with separate ownership, validation, persistence and precedence.
- 2026-12-23 — Owner requirements added. (a) Licenses are transparency metadata, not a gate: mandatory license/provenance fields remain and are displayed, but nonfree/unknown assets are selectable/recommended like any other and no license-class consent/exclusion policy exists. (b) Cross-distro portability: static no-cgo host probe (arch, glibc version, libstdc++ GLIBCXX max, kernel; distro informational), per-artifact `host_requirements` in schema 2, deterministic oldest-compatible selection with clear rejection diagnostics, private bundled native libs under `$ORIGIN/lib` RPATH, and a pinned-baseline build/smoke CI matrix (glibc 2.31, 2.36, newer as needed; amd64 now, arm64 hooks).
- 2026-12-23 — Boundary clarifications added. (c) Future plugin extension commands: manifest-declared, core-mediated `voicego plugin ext <engine> <command>` namespace, executed as the installed/activated/trusted plugin binary after activation (never during install), versioned JSON/text request-response protocol with shared exit codes, no shell/templates, no direct core-config/ledger writes; asset operations reuse the common asset contract. (d) Explicit settings-ownership map (core vs engine `runtime_config` vs install options/seeds vs pluginmgr state vs catalog metadata); existing v2.7 `voicego ctl`/engine override behavior unchanged. (e) Non-breaking catalog cutover: frozen schema-1 `plugin-index.json(.sig)` stays published for 2.7.x clients; new schema-2 index is published at a distinct path/name (`plugin-index-v2.json(.sig)`, signed over `voicego-plugin-index-v2\n`); no schema-1 reader or dual-write in new code.
- 2026-12-24 — Addendum 1 added: 2.8-line catalog additions (`espeak_ng_data` validator and catalog `espeak-ng` engine/data; newfon schema-2 binary/data split; multi-arch catalog artifacts; voices/models as catalog content). No schema version bump (still schema 2 / 2.8 CLI).
- 2026-12-24 — Addendum 2 added: pinned per-`(engine, plugin_version)` build revisions in `plugins/build-revisions.json`, resolved by `scripts/plugin_build_revisions.py resolve`, with fail-closed `--require-pinned-revisions` in catalog builds and no `${GITHUB_SHA}` revision stamping, so immutable versioned catalog archives reproduce byte-identically across commits. No schema version bump.
- 2026-12-24 — Addendum 2 current-state refresh: classic `espeak` 1.0.2 pinned to `a391f72fa082bc998fea4d1a4be338fb3ca568d1`, and classic `espeak-data` 1.0.1 built from Debian eSpeak 1.48.15+dfsg-4 (upstream 1.48.04 -> 1.48.15+dfsg-4). No contract or schema change; Addendum 1/2 decision text unchanged.

> **Implementation status (2026-12-23, v2.8.0):** Phase 1 (§2.8 item 1) is
> implemented: schema-2 manifest/catalog, catalog `plugin-index-v2.json(.sig)`
> over `voicego-plugin-index-v2\n` with the legacy schema-1 index frozen,
> `voicego plugin asset` commands and asset flags, per-engine asset ledger,
> host compatibility selection, license metadata displayed only, one-time
> absent-key seeds, and piper catalog models delivered as assets. Phase 2 is
> implemented: generic structured layout validators, catalog-provider
> preflight/seeding, RHVoice Russian language + 18 voice assets and classic
> `espeak-data` descriptors, data build recipes/manifests, schema-2 catalog
> emission for `rhvoice`/`piper`/classic `espeak` and the schema-2 espeak
> wrapper; `plugins/upstreams.lock.json` is fully pinned (6 entries, 27 inputs,
> 23 expected outputs, 0 `needs_pin`; `validate --require-pinned` passes) and
> license metadata is display-only. Phase 3 is implemented in 2.8.0: native
> bundles with bundled-only libraries under `$ORIGIN/lib`, `scripts/elf_audit.py`
> and host-requirements sidecars, deterministic archives, digest-pinned
> Debian 11 (glibc 2.31) container builds and Makefile targets,
> oldest-compatible deterministic host selection, default recommended asset
> installation with TTY/non-TTY/JSON behavior and selectors, filters and
> apt-style CLI views with additive JSON fields. Catalog `library` assets
> remain rejected and non-amd64 builds are hooks only. Phase 4 tooling is
> implemented:
> `plugins/upstreams.lock.json`, `scripts/plugin_upstreams.py validate|watch`,
> `pin_plugin_inputs.py`, `resolve_plugin_inputs.py`, catalog builder
> `--data-manifest`/`--host-requirements`, immutable versioned-asset checks,
> frozen-v1 handling, 2.8 e2e checks and the runbook in
> `docs/PLUGIN_CATALOG_AUTOMATION.md`. The checked-in publish workflow
> implements the five stages
> (`verify-lock` → `build-native` → `build-data-and-catalog` → `smoke` →
> `sign-publish`) with a 10-image `contrib/build/smoke-images.lock` (Debian 10
> negative, nine positive distros); the smoke matrix was verified locally (all
> nine positive distros passed, including piper, and Debian 10 refused for
> unmet glibc), but the workflow has not run on GitHub-hosted runners and no
> catalog with 2.8 data assets has been published. License metadata remains
> display-only. Phase 5 (`plugin ext` extension commands, network voices,
> catalog `library` class, v1 retirement) remains pending. The legacy
> `build_bundle.py` and `install-linux.sh` scripts for piper, RHVoice and
> classic `espeak` all use schema-2 `plugin.json`; their installers stage each
> engine into its own private `plugins/<engine>/` directory with bundled
> libraries in `plugins/<engine>/lib/` and a relative flat activation symlink
> `plugins/voicego-engine-<engine> -> <engine>/voicego-engine-<engine>` (no
> shared `plugins/lib` overwrite). `scripts/plugin_coexistence_test.sh`
> (`make plugin-coexistence-test`) verifies cross-engine coexistence in a
> scratch XDG tree, and `make espeak-install-test`,
> `make rhvoice-install-test`, `make piper-install-test` and
> `make newfon-install-test` run installer contract tests. The catalog builder
> emits schema-2 manifests for `piper`, `rhvoice` and classic `espeak`
> (schema-1 for `newfon`); the legacy builders/installers remain for the local
> source flow until a later phase.

> **Publication status (2026-12-24):** `plugin-catalog-publish.yml` ran green
> on GitHub-hosted runners (run 51449613263 on commit `69ac131`, all five
> stages including the 10-image smoke matrix and protected `sign-publish`) and
> published the signed schema-2 catalog on the `plugin-catalog` release for
> v2.8.0: 24 release-hosted assets (`espeak` 1.0.1, `rhvoice` 1.0.2, `piper`
> 1.1.0, `newfon` 0.4.0 and language/voice/data assets) plus `SHA256SUMS` (50
> entries) alongside the 10 unchanged frozen legacy schema-1 assets. The
> `voicego-v2.8.0` release was published (release.yml run 51453667722);
> independent verification is in
> `docs/reports/2026-12-24-test-published-v2-catalog.md`.

## 1. Context

- **Asset provisioning is piper-shaped and engine-special-cased.** Catalog `model_assets` live on `CatalogVersion` (`catalog.go:72`), plan/extract/ledger code is piper-specific (`model_install.go`, `model_assets_extract.go`), requirements only know `system|bundled|user` (`manifest.go:68-85`), catalog metadata generation branches on engine names (`scripts/plugin_catalog_metadata.py:395-581`), and the CLI exposes `--model/--all-models/--no-models` (`cmd/voicego/plugin.go:40-46`). RHVoice (voices + language data + native libraries), espeak-data and future plugins cannot be expressed without new special cases.
- **Runtime configuration already has a home.** ADR-0017 defines engine TOML files (`engines/<name>.toml`, `engines.d/`), the shared config service (`internal/configedit`), typed plugin schema (`config_schema`), SIGHUP reconcile and read-only SSIP discovery; SSIP `SET` is per-client session state. Current model install already seeds `models_path` and a fresh template's `default_voice` (`model_install.go:747-852,952-993`).
- **The earlier proposal conflated the two layers.** It let asset `options` contain `secret: true` and `outputs` write engine config, which would turn install metadata into a backdoor for runtime parameters with conflicting ownership and precedence.
- **Compatibility complexity is not wanted.** The owner directed a clean contract: no dual-write of `model_assets`, no migration/legacy-reader layer unless strictly required for published artifacts, breaking changes signalled by schema/contract versions and `min_voicego`. Schema-1 hosts already reject unknown catalog `schema_version` (`catalog.go:574`) and manifest schema (`manifest.go:145`).
- **Trust and automation start manual.** Catalog publication is a manual script (`build_plugin_catalog.py --publish`) and the core release CI holds public trust-key variables only (`release.yml:24-28`); the 2.8 catalog workflow adds a protected `sign-publish` job that holds the signing key as a repository secret and publishes only in the `plugin-catalog` environment (see implementation status). Native libraries (RHVoice, espeak) are redistributed with licensing/ABI constraints; linked libraries must stay in bundles for now.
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

Catalog schema 2 has top-level `schema_version: 2`, `asset_contract_version: 1`, `requires_manifest_schema: 2`, and plugin-level `assets[]`: `id`, kind, `asset_version`, `requires_plugin`, `min_voicego`, display/language/voice/tags, mandatory license/provenance fields (`license`, `license_url`, `license_class` free|nonfree|unknown, `source_url`, `source_revision`, `build_recipe`), graph (`requires`, `conflicts`, `replaces`), relative `install_path`, `artifacts[]` (`variant`, `url`, `sha256`, `size`, `format`, optional layout pin, and `host_requirements` per §2.5). `model_assets` and per-version asset lists are removed from the new contract; the publisher emits schema 2 only.
**Non-breaking published cutover.** The already-published schema-1 catalog at its existing URL (`plugin-index.json(.sig)`) remains published and frozen for shipped 2.7.x clients; it is not regenerated and the new publisher does not dual-write it. The schema-2 catalog is published under a distinct release asset name (`plugin-index-v2.json` + `.sig`) on the `plugin-catalog` release tag, signed with the same trust key over a distinct domain prefix `voicego-plugin-index-v2\n`. The new CLI fetches only the v2 path and contains no schema-1 reader; old CLIs continue to fetch the frozen v1 path and never see schema 2 (if a v2 document were ever served at the old path, the schema-version check rejects it cleanly). An upgrade/retirement window is an explicit release decision, not code complexity. 2.7 local model trees/ledgers are unrecognized by the new CLI and treated as `unmanaged`.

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
- Automation: tracked `plugins/upstreams.lock.json`; weekly read-only watch opening a tracking issue; lock-bump PRs with no secrets building reproducible unsigned schema-2 artifacts through the baseline matrix (§2.5), license/SPDX and ABI checks and matrix smoke tests; publish via `workflow_dispatch` on a protected branch with a protected GitHub Environment (required reviewers) holding `VOICEGO_PLUGIN_SIGNING_KEY_PEM`, rebuilt from the merged commit, uploading immutable per-baseline archives plus `plugin-index-v2.json(.sig)` to the `plugin-catalog` release tag; the frozen schema-1 `plugin-index.json(.sig)` is never rewritten. Manual approval per publish; no auto-publish and no PR/fork signing.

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

### 2.6 Settings ownership map

Existing v2.7 configuration behavior is unchanged: the shared config service (`internal/configedit` + `internal/config`), engine TOML/drop-ins, SIGHUP reconcile and read-only SSIP discovery keep their current semantics and file formats. Ownership is explicit:

| Setting class | Owner / schema | Write path | Persistence | Precedence / activation |
|---|---|---|---|---|
| (a) Core/daemon config, `voicego ctl` runtime overrides, `engines.d` drop-ins, output endpoints, SSIP session state | Core (`internal/config` schema, `ctl`, daemon); session state per SSIP client | `voicego ctl` / config service; clients via SSIP `SET`/`GET` | Root TOML, output includes, `engines.d/*.toml`; SSIP session state never persisted | Core schema validation; SIGHUP full reconcile (unchanged); SSIP session overrides are per-client runtime only |
| (b) Engine runtime parameters (paths, defaults, tuning, behavior) | Plugin declares `runtime_config` (schema-2) / existing `config_schema` (schema 1); users own values | `voicego ctl` / config service only | `engines/<name>.toml` + `engines.d/<name>.toml` | Validated by runtime schema + lint; SIGHUP reconcile; SSIP session override beats file; unchanged from v2.7 |
| (c) Install-time asset selections | Manifest `assets.kinds.<kind>.install_options` + `seeds`; asset layer | `voicego plugin asset` / plugin install/update only | Asset ledger + marker; one-time seed into runtime TOML only when file created or key absent | Never acts as runtime config; seeds are an event, not a precedence layer; no runtime keys except declared seeds |
| (d) Plugin binaries, cache, ledger, installed assets, journals | `pluginmgr`/core owns exclusively | `voicego plugin install/update/remove/rollback`, asset commands | Plugin bundles/symlink, SHA cache, `state/plugins`, `state/assets`, markers, journals | Host-verified transactions; extension commands must treat these as read-only (no direct writes) |
| (e) Plugin-specific runtime settings (endpoints, regions, credentials) | `runtime_config` fields (secret type for credentials); never install options or catalog | `voicego ctl` / config service; future admin channel if added | Engine TOML (secret fields 0600, redacted in output/plan/logs); never in catalog/ledger | Runtime schema validation; SIGHUP reload; catalog/asset layer never reads/writes |
| (f) Catalog metadata (ids, versions, hashes, provenance, license, `host_requirements`) | Publisher CI, catalog/bundle signatures; host verifies | Publish workflow only (protected environment) | Signed catalog on `plugin-catalog`; frozen v1 and v2 paths | Read-only at runtime; displayed in list/info/plans; unknown/invalid fails closed |

### 2.7 Plugin extension commands (future contract)

Plugins may later expose engine-specific operations (e.g. `test`, `probe`, `refresh`, import/validate engine data) without adding engine-specific code or verbs to the core CLI. Contract (future phase, versioned `extension_commands.contract_version: 1`, additive manifest block under a schema/`min_voicego` gate):
- **Manifest-declared commands.** `extension_commands.commands[]` declares `name` (`[a-z][a-z0-9-]*`), `summary`, typed argument/flag schema (JSON-Schema subset: scalar, enum, bounds, no free-form shell strings) and `protocol` version. No command templates, shell snippets or interpreter arguments.
- **Namespace and collision safety.** Core lifecycle verbs (`search`, `list`, `info`, `install`, `update`, `remove`, `rollback`, `asset`) remain reserved. Extension commands are reachable only via `voicego plugin ext <engine> <command> [flags] [--json]`; discovery is `voicego plugin ext list [<engine>]`. `<engine>` is the installed plugin name, so a plugin command can never shadow a core verb or another engine's namespace.
- **Execution boundary.** Core invokes only the installed, activated, host-verified plugin binary directly (argv array, no `/bin/sh`, no PATH search), as the invoking user (euid 0 refused like other plugin commands), with sanitized environment and its own process group. Commands are never run during install/update/preflight/conformance; they exist only after activation and are hidden/unavailable when the plugin is absent, uninstalled or rolled back. Core passes a read-only execution context (engine name, plugin version, host profile, effective config snapshot via stdin), never write paths into core config/ledger/cache; it snapshots config/ledger digests and reports a contract violation (exit 5, warning) if they change during execution. Trust boundary remains the publisher signature; the plugin binary is not sandboxed.
- **Versioned protocol.** Request envelope on stdin (`{"protocol":1,"command":"...","args":{...}}`), response envelope on stdout (`{"protocol":1,"ok":bool,"exit_code":0..5,"result":{...},"messages":[{"level","text"}]}`); stderr is diagnostics only; optional NDJSON progress events with bounded size. Unknown/unsupported protocol version or command is rejected before spawn/execution (exit 3). Core renders human text or passes the envelope with `--json`; shared CLI exit codes 0/1/2/3/4/5 apply; cancellation forwards SIGINT/SIGTERM to the process group with bounded termination (reuse ADR-0003 hygiene).
- **No direct core-config writes.** Commands cannot edit root/engine TOML, drop-ins, ledger, cache, plugin bundles or catalog. Desired setting changes are returned as `suggested_changes` for the user to apply via `voicego ctl`; runtime parameters stay in `runtime_config` (row (e)). Extension commands may read the provided config snapshot and installed asset paths.
- **Relationship to assets.** Persistent downloadable artifacts must be declared as schema-2 catalog assets and installed through the common `plugin asset` ledger/validator/transaction contract; extension commands do not keep a parallel download ledger and do not write asset trees/ledgers. They own only transient engine-specific operations (probe/test/validate/import proposal, refresh hints) inside a per-invocation temp directory; any discoverable persistent asset is emitted as a descriptor/proposal for `plugin asset`, not installed privately. Asset install options never become command arguments for runtime settings.
- **Runtime config relationship.** Runtime parameters remain in `runtime_config`, edited through `voicego ctl`; extension commands may read effective/runtime config as a snapshot and report diagnostics or plans, but cannot persist changes or introduce a second configuration path. SSIP session state and core reload semantics are unaffected.

### 2.8 Phases

0. Residual owner decisions (asset hosting/mirroring, v1-index retirement window, signer custodian/reviewers). Licensing is informational metadata only; RHVoice license/source facts are still recorded in metadata and review diff. Existing v2.7 `ctl`/engine runtime config behavior is untouched.
1. Generic core on schema 2: manifest/catalog schema 2, `runtime_config`, asset descriptor/validator registry, planner/selector, static host probe + `host_requirements` parsing, ledger/journal, `plugin asset` for piper, `providers: catalog` + `voice_data` preflight, seed-through-config-service; new CLI reads only `plugin-index-v2.json(.sig)` while frozen v1 index remains for 2.7.x; delete `model_assets`, `ModelLedger`, `--model` flags and piper conditionals from new code. Exit includes host-compat unit/fixture tests, deterministic selection, settings-ownership tests and old-v1/new-v2 catalog coexistence check.
2. Data assets and extensions: RHVoice voices/language, espeak-data, install options/seeds, update/remove/verify; metadata/display for licenses without gating.
3. Bundled CI-built libraries and schema-2 plugin releases: baseline container matrix (glibc 2.31/2.36, newer as needed; amd64 now, arm64 hooks), private-lib bundling with RPATH, derived `host_requirements`, reproducible builds, full lifecycle/purge/refcounts/recovery.
4. CI automation: lock, watch, build/review with the baseline matrix and smoke-container tests, sign/publish workflows publishing `plugin-index-v2.json(.sig)` (frozen v1 untouched), runbook.
5. Future extensions: network-voice plugins configured via `runtime_config`; manifest-declared plugin extension commands (`voicego plugin ext`, §2.7) with protocol fixture/security tests; future catalog `library` class behind ABI verifier; additional arches/baselines; third-party onboarding; v1 catalog retirement after upgrade window.

## 3. Alternatives considered

- **Dual-write `model_assets` and keep a legacy reader/migrator.** Rejected per owner correction: preserves two catalog shapes and engine-specific normalization for no durable benefit; schema-2 rejection by old clients is clean and explicit.
- **Single shared `options`/`outputs` for install and runtime parameters.** Rejected: install metadata would become a runtime config surface with ambiguous ownership, precedence and secrets handling, and catalog descriptors would carry runtime schema.
- **Keep version-scoped catalog assets only.** Rejected: voice/model data updates would require engine version bumps and manifest schema-2 releases.
- **Allow catalog `library` assets now.** Rejected: no ABI verifier; native code must stay in publisher-signed bundles.
- **Automatic publish pipeline.** Rejected: upstream assets and code need human review; approval stays manual in a protected environment.
- **Single fixed native build for all distros.** Rejected: breaks on hosts with older glibc/libstdc++ or kernels; building only on the newest distro forces glibc failures on Debian 11/Mint/Ubuntu 20.04. Host probe + per-artifact requirements + oldest-compatible selection solves it without external tools.
- **Blocking license gate/consent prompt.** Rejected by owner: license metadata stays mandatory and visible, but does not block selection, recommendation or installation.
- **Shell out to `ldd`/`ldconfig`/`getconf` from `voicego`.** Rejected: breaks static/no-cgo packaging and adds untrusted PATH/subprocess surface; pure-Go ELF parsing plus `uname` suffices.
- **Plugin hooks/commands executed by install or via shell templates.** Rejected: runs untrusted code during install, enables command injection and unsandboxed shell; extension commands must be declared, core-invoked, post-activation, typed and versioned.
- **Plugin extension commands writing core config/ledger/assets directly.** Rejected: creates a second configuration/state path; writes go through `voicego ctl` or `plugin asset`.
- **Overwrite/replace the published schema-1 catalog in place.** Rejected: would break shipped 2.7.x clients; frozen v1 path plus new v2 path avoids dual-write code while preserving compatibility.

## 4. Consequences

- Non-breaking catalog cutover: shipped 2.7.x clients keep reading the frozen schema-1 `plugin-index.json(.sig)`; new clients read only `plugin-index-v2.json(.sig)`; piper ships a schema-2 manifest for the new path; 2.7-managed model trees become `unmanaged` for the new CLI (still usable, not managed until removed/reinstalled). Release notes document the upgrade window and v1 retirement decision.
- Settings ownership is unambiguous (table §2.6); existing v2.7 `voicego ctl`, engine overrides, drop-ins and reload behavior remain unchanged.
- Future plugin extension commands give engines an escape hatch for engine-specific operations without changing the core CLI or asset/config contracts; they cannot run during install or mutate core state directly.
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
- Cutover: publisher emits no `model_assets`; frozen schema-1 `plugin-index.json(.sig)` still verifies and works with 2.7.x CLI; new CLI reads only `plugin-index-v2.json(.sig)`; publisher never rewrites v1; 2.7 model trees appear `unmanaged` and untouched.
- Settings ownership/extension commands: automated tests assert asset commands never touch runtime files; extension-command contract tests cover manifest declaration, reserved-name collision rejection, post-activation-only availability, protocol version refusal, typed args/no shell, euid-0 refusal, digest-violation detection on config/ledger writes, cancellation, and output/exit-code mapping (implemented when the future contract lands).
- Host compatibility: unit tests with synthetic ELF/version fixtures cover glibc banner/version-def parsing, GLIBCXX max, musl/unknown failure, arch mismatch, kernel compare and rejection diagnostics; selection tests prove oldest-compatible choice, determinism and exit-3 failure before download; `voicego` stays CGO-disabled and runs with no external tools; probe works without `/etc/os-release`.
- Baseline matrix: each published native artifact's derived `host_requirements` matches `readelf` audit; smoke install + engine load succeeds in every pinned container (Debian 11/12/13, Ubuntu 20.04/22.04/24.04, Mint, Arch); newer-baseline artifacts are cleanly rejected on old containers.
- Integrity/rollback: mismatch, unknown fields, unsigned download, traversal, tamper, oversized archive, modified/unmanaged tree and commit/recovery failure all fail closed; rollback restores plugin and assets.
- Automation: watch diff deterministic and mutation-free; reproducible artifacts per baseline; signing impossible without protected-environment approval; no key material in logs/artifacts; published catalog verifies with released CLI.
- Licensing: nonfree/unknown assets install via `--all`/explicit id with no prompt; license metadata displayed in list/info/plan; missing/malformed license metadata rejected at validation.

## Addendum 1: 2.8-line catalog additions (2026-12-24)

- **Status:** Accepted and implemented/additive in the 2.8 line (owner approved 2026-12-24; detailed plan `docs/reports/2026-12-24-architect-2.8-line-plan.md` §§1–5).
- **Contract surface:** catalog content plus two additive validator/binding rules. Manifest/catalog schema stays 2 and the CLI stays the 2.8 CLI; no schema version bump, no new manifest/catalog fields, no host core-config behavior change. Classic `espeak_data` and frozen schema-1 catalog behavior are untouched.

### A.1. `espeak_ng_data` validator and catalog `espeak-ng` engine

- Add `espeak_ng_data` to the Go (`internal/pluginmgr/manifest_assets.go`) and Python (`scripts/plugin_catalog_common.py`) validator allowlists; do not parameterize or relax classic `espeak_data` (it still requires suffix `espeak-data` and forbids `espeak-ng-data/`).
- Layout rules shared by manifest and catalog validation: asset kind `data`; `install_path` must be the single component exactly `espeak-ng-data` with `path_policy: component`; required top-level regular files `phondata`, `phonindex`, `phontab`, `phondata-manifest`, `intonations`, at least one top-level `*_dict`, and a non-empty `voices/` directory; forbidden nested `espeak-ng-data/` and `espeak-data/` roots.
- Catalog additions: plugin `espeak-ng` `1.0.0` (schema 2, bundled `lib/libespeak-ng.so.1`, source pin eSpeak NG 1.52.0 commit `4870adf…`); requirement `espeak_ng_data` (kind `voice_data`, `config_key: voice_data_path`, default `""`, providers `system`, `user`, `catalog`); data asset `espeak-ng-data` `1.0.0` (`any`/`any`, recipe `espeak-ng-data-build-v1`).
- Binding: root `engine_data`, `runtime_key: voice_data_path`, `path_policy: component`; install target `$XDG_DATA_HOME/voicego/engines/espeak-ng/data/espeak-ng-data`; the binding seed sets `voice_data_path` to the parent `.../data` directory. The engine passes that parent to `espeak_ng_InitializePath`, which resolves `<path>/espeak-ng-data` first and falls back to `<path>` (upstream `speech.c` `check_data_path`). Empty keeps the library's compiled-in default.

### A.2. newfon schema-2 binary/data split

- Plugin `newfon` `0.5.0` becomes binary-only: `voicego-engine-newfon`, `lib/librulexdb-newfon.so.2` (RUNPATH `$ORIGIN/lib:$ORIGIN`), licenses and `newfon.example.toml`; no `rulex.db` and no `locale/` in the plugin archive.
- Data asset `newfon-rulex-data` `0.5.0`, kind `data`, `any`/`any`, recipe `newfon-rulex-data-build-v1`, `install_path: rulex` (`path_policy: component`); validator `generic_tree`, required `rulex.db` and `locale/ru_RU.KOI8-R/LC_CTYPE`, forbidden `lib/` and `*.so*`.
- Requirement `newfon_data`, kind `data`, `config_key: data_path`, default `""`, providers `catalog` and `user`; binding root `engine_data`, `runtime_key: data_path`, `path_policy: component`; install target `.../engines/newfon/data/rulex`, binding seed `data_path = .../engines/newfon/data`. No `use_rulex` seed: default `false` is unchanged.
- Engine config adds optional `data_path`. With `use_rulex = true`, the engine requires either an explicit `rulex_dictionary` or a resolvable `<data_path>/rulex/rulex.db`; explicit `rulex_dictionary` wins over `data_path`. Locale lookup stays `dirname(selected dictionary)/locale` (for a catalog install, `.../rulex/locale`). `rulex_dictionary` must be unset when the catalog data asset binding is used; the example documents `data_path` without auto-enabling Rulex.

### A.3. Multi-arch catalog artifacts

- Publish one plugin version with per-arch catalog artifacts (`amd64` and `arm64`) in the existing schema-2 `assets[]` array; data assets remain `any`/`any`. Never rewrite assets of an already published version.
- Archive names generalize to `<engine>-<version>-linux-<arch>.tar.gz`. Native plugin bundles are built on hosted `arm64` runners (no qemu/cross-arch emulation); the builder accepts repeatable `--bundle ENGINE:ARCH=DIR`, merges per version and rejects duplicate `(variant,os,arch)`. Builder image digests and lock expected artifacts are tracked per arch while source pins stay identical.
- Smoke runs amd64 rows unchanged plus Debian/Ubuntu arm64 rows where images exist; Mint rows stay amd64-only. Piper arch-neutral models use the `universal` variant with `os: any`, `arch: any` and host requirements `any`/`any`; existing published piper labels are not rewritten.
- Core release arm64 packages (release tarball, deb, Arch, UPX) remain deferred; `.github/workflows/release.yml` is unchanged.

### A.4. Voices and models are catalog content

- New voices/models are additive catalog data, not contract changes: no schema bump, no host-code change, and install defaults stay unchanged.
- RHVoice English is omitted in this phase because of license uncertainty and a pitch-mod gap; only `rhvoice-lang-ru` and the 18 Russian voices remain, and nonfree voices are not added.
- Piper adds `en_US-lessac-medium`, `ru_RU-dmitri-medium` and `de_DE-thorsten-medium` (`kind: model`, `asset_version: 1.0.0`, `requires_plugin: ">=1.1.0 <2.0.0"`, `build_recipe: download-upstream-archive-v1`, `license_class: unknown` pending MODEL_CARD review) as `universal` artifacts.
- Every new voice/model asset is `recommended: false`; recommended defaults remain `rhvoice-lang-ru`, `rhvoice-voice-irina` and `ru_RU-irina-medium`. Changing defaults is an explicit policy decision outside this addendum.

### A.5. Consequences and validation

- Contract tests: Go and Python validator tests cover every required/forbidden `espeak_ng_data` rule and prove classic `espeak_data` behavior is unchanged; newfon engine tests cover `data_path`/`rulex_dictionary` precedence, locale resolution and absent `use_rulex` seeding; catalog schema tests assert the newfon/espeak-ng requirements, bindings and asset descriptors; smoke verifies amd64 regression plus arm64 Debian/Ubuntu rows; a defaults snapshot test asserts the recommended set is unchanged.

## Addendum 2: Pinned build revisions and immutable catalog archives (2026-12-24)

- **Status:** Accepted and implemented 2026-12-24 for the v2.8.1 line; adds the build-revision contract only, with no manifest or catalog schema change.
- **Pins file:** `plugins/build-revisions.json` (`schema_version: 1`, shape `{"schema_version":1,"revisions":{ENGINE:{VERSION:40-hex-sha}}}`) maps `(engine, plugin_version)` to the 40-lowercase-hex source revision stamped into `plugin.json.source.revision` and the deterministic versioned archives. Malformed JSON/schema, duplicate keys, unknown engines, or an unpinned `(engine, version)` fail closed.
- **Current pins:** `espeak` 1.0.1 -> `69ac1312e7c4439f3ad8ca4412f615c2e62ed05d`, `espeak` 1.0.2 -> `a391f72fa082bc998fea4d1a4be338fb3ca568d1`; `piper` 1.1.0 and `rhvoice` 1.0.2 -> `69ac1312e7c4439f3ad8ca4412f615c2e62ed05d`; `newfon` 0.5.0 and `espeak-ng` 1.0.0 -> `571f5c578cf86a5f8d97cfd328d7399008f0400c`.
- **Resolution and enforcement:** `scripts/plugin_build_revisions.py resolve --engine E --repo DIR` detects the engine's current plugin version from its source declaration and prints the pinned revision. `scripts/build_plugin_catalog.py` accepts `--revision-pins PATH` (default `<repo>/plugins/build-revisions.json`) and `--require-pinned-revisions`, which fails closed on a missing/malformed pin or an explicit `--revision`. A prebuilt classic-espeak archive must already carry `plugin.json.source.revision` equal to the resolved pin. Catalog metadata `source_revision` (upstream provenance) is unchanged.
- **Workflow:** `.github/workflows/plugin-catalog-publish.yml` resolves each engine's pin in `build-native` before the reproducibility double build and passes it as `--revision`; all five catalog builds pass `--require-pinned-revisions` and no longer stamp `${GITHUB_SHA}`. Explicit `--revision` remains a local/test legacy override.
- **Rationale and rule:** versioned `plugin-catalog` release assets are immutable and accepted only when byte-identical. Stamping the workflow commit SHA made a rebuild of the same plugin version on a later commit produce different archive bytes and be refused. Pinning by `(engine, plugin_version)` makes rebuilds reproducible regardless of commit; every new plugin version requires a reviewed pin entry committed before first publish. (Amends Addendum 1 §A.3: a published version's assets are never rewritten.)
