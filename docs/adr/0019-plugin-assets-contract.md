# ADR-0019: Unified plugin assets contract, clean schema-2 cutover, and install/runtime separation

- **Status:** Proposed (owner approved direction 2026-12-23 with two corrections: no legacy compatibility layer; strict install-time vs runtime separation)
- **Date:** 2026-12-23
- **Deciders:** owner, architect
- **Supersedes:** None. **Amends** ADR-0017 §2.9 (`runtime.requirements` model extension point, per-version catalog `model_assets`, `config_schema` metadata) and the plugin manifest/catalog extension points it reserved.
- **Related:** ADR-0017 `docs/adr/0017-voicego-ctl-and-plugin-distribution.md` (configuration service, SIGHUP reconcile, plugin install transaction, catalog signing); ADR-0007 `docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md` (manifest/bundle trust); `docs/reports/2026-12-23-architect-plugin-assets-automation.md` (detailed design); `docs/reports/2026-12-23-architect-engine-runtime-assets.md`; `docs/reports/2026-12-23-architect-plugin-ux-plan.md`; baseline code at `7c3a94c` (`internal/pluginmgr/model_assets.go`, `model_install.go`, `catalog.go:67-72,574`).

## 0. Changelog

- 2026-12-23 — Proposed. Replaces piper-shaped `model_assets` with one generic asset contract: manifest schema 2 (`runtime_config` + `assets.kinds` with `install_options` and `seeds`), catalog schema 2 with plugin-level `assets[]`, canonical `voicego plugin asset` CLI, asset ledger v1, bundled-only native libraries, manual approval in a protected signing environment. No dual-write or legacy reader; schema-1 clients reject schema-2 catalogs cleanly. Install-time asset options and runtime engine configuration are separate layers with separate ownership, validation, persistence and precedence.

## 1. Context

- **Asset provisioning is piper-shaped and engine-special-cased.** Catalog `model_assets` live on `CatalogVersion` (`catalog.go:72`), plan/extract/ledger code is piper-specific (`model_install.go`, `model_assets_extract.go`), requirements only know `system|bundled|user` (`manifest.go:68-85`), catalog metadata generation branches on engine names (`scripts/plugin_catalog_metadata.py:395-581`), and the CLI exposes `--model/--all-models/--no-models` (`cmd/voicego/plugin.go:40-46`). RHVoice (voices + language data + native libraries), espeak-data and future plugins cannot be expressed without new special cases.
- **Runtime configuration already has a home.** ADR-0017 defines engine TOML files (`engines/<name>.toml`, `engines.d/`), the shared config service (`internal/configedit`), typed plugin schema (`config_schema`), SIGHUP reconcile and read-only SSIP discovery; SSIP `SET` is per-client session state. Current model install already seeds `models_path` and a fresh template's `default_voice` (`model_install.go:747-852,952-993`).
- **The earlier proposal conflated the two layers.** It let asset `options` contain `secret: true` and `outputs` write engine config, which would turn install metadata into a backdoor for runtime parameters with conflicting ownership and precedence.
- **Compatibility complexity is not wanted.** The owner directed a clean contract: no dual-write of `model_assets`, no migration/legacy-reader layer unless strictly required for published artifacts, breaking changes signalled by schema/contract versions and `min_voicego`. Schema-1 hosts already reject unknown catalog `schema_version` (`catalog.go:574`) and manifest schema (`manifest.go:145`).
- **Trust and automation are manual.** Catalog publication is a manual script (`build_plugin_catalog.py --publish`); CI holds public trust-key variables only (`release.yml:24-28`). Native libraries (RHVoice, espeak) are redistributed with licensing/ABI constraints; linked libraries must stay in bundles for now.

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

Catalog schema 2 has top-level `schema_version: 2`, `asset_contract_version: 1`, `requires_manifest_schema: 2`, and plugin-level `assets[]`: `id`, kind, `asset_version`, `requires_plugin`, `min_voicego`, display/language/voice/tags, mandatory license/provenance fields (`license`, `license_url`, `license_class` free|nonfree|unknown, `source_url`, `source_revision`, `build_recipe`), graph (`requires`, `conflicts`, `replaces`), relative `install_path`, `artifacts[]` (`variant/os/arch/url/sha256/size/format`, optional layout pin). `model_assets` and per-version asset lists are removed; the publisher emits schema 2 only. Old CLI clients reject schema 2 cleanly; 2.7 local model trees/ledgers are unrecognized and treated as `unmanaged`.

### 2.3 CLI, ledger and state

- Canonical command only: `voicego plugin asset list|install|update|remove|verify`. Install-time options use `--install-option`; runtime edits go through `voicego ctl`. No `--model` aliases or `plugin model` command.
- Ledger `$XDG_STATE_HOME/voicego/assets/<engine>.json` schema 1 plus `.voicego-asset.json` marker: id, kind, version, install options, artifact digest/size/variant, binding root/runtime_key, path, tree digest, `seeded[]`, timestamps. States: `available, cached, staged, installed, modified, missing, unmanaged, conflict, rolled_back`. One mutation lock, SHA-v cache, same-FS staging, journal, rollback; unmanaged and modified trees are never overwritten or removed without explicit `--force` (unmanaged never).
- Assets `update` only on explicit `--refresh-assets` / `plugin asset update`; catalog-removed assets stay installed with a warning; shared dependencies refcounted; `--purge` removes unchanged managed assets and ledger only.

### 2.4 Security, libraries, CI automation

- Trust split: catalog signature authenticates descriptors; manifest signature authenticates declared kinds, bindings, validators, option schemas and seed rules. Descriptor/manifest mismatch fails before staging and before commit. Two-layer validation (option schema; seed against `runtime_config`) before any write. Unsigned catalogs refuse downloads.
- Native libraries stay bundled in the signed plugin bundle (RHVoice/espeak CI-built with RPATH `$ORIGIN/lib`); catalog `library` class is rejected until a separately specified ABI metadata/ELF verifier exists. Data assets never execute during install; plugin code runs only after commit.
- Reuse guards: safe ids, relative path policy, no traversal/symlinks/special files, 512 MiB file / 2 GiB extracted caps, HTTPS/TLS1.3, allowlisted validators; unknown schema/contract/kind/class/validator/option/seed fails closed (exit 3).
- Automation: tracked `plugins/upstreams.lock.json`; weekly read-only watch opening a tracking issue; lock-bump PRs with no secrets building reproducible unsigned schema-2 artifacts, license/SPDX and ABI checks and dry-run installs; publish via `workflow_dispatch` on a protected branch with a protected GitHub Environment (required reviewers) holding `VOICEGO_PLUGIN_SIGNING_KEY_PEM`, rebuilt from the merged commit, uploading immutable archives plus `plugin-index.json(.sig)` to the `plugin-catalog` release tag. Manual approval per publish; no auto-publish and no PR/fork signing.

### 2.5 Phases

0. Residual owner decisions (RHVoice licensing/MAGE, nonfree voice policy/consent, hosting, schema-2 cutover floor, signer custodian).
1. Generic core on schema 2: manifest/catalog schema 2, `runtime_config`, asset descriptor/validator registry, planner, ledger/journal, `plugin asset` for piper, `providers: catalog` + `voice_data` preflight, seed-through-config-service; delete `model_assets`, `ModelLedger`, `--model` flags and piper conditionals (breaking change).
2. Data assets and extensions: RHVoice voices/language, espeak-data, install options/seeds, license gating, update/remove/verify.
3. Bundled CI-built libraries and schema-2 plugin releases; full lifecycle/purge/refcounts/recovery.
4. CI automation: lock, watch, build/review, sign/publish workflows, runbook.
5. Future network-voice plugins configured via `runtime_config`; future catalog `library` class behind ABI verifier; third-party onboarding.

## 3. Alternatives considered

- **Dual-write `model_assets` and keep a legacy reader/migrator.** Rejected per owner correction: preserves two catalog shapes and engine-specific normalization for no durable benefit; schema-2 rejection by old clients is clean and explicit.
- **Single shared `options`/`outputs` for install and runtime parameters.** Rejected: install metadata would become a runtime config surface with ambiguous ownership, precedence and secrets handling, and catalog descriptors would carry runtime schema.
- **Keep version-scoped catalog assets only.** Rejected: voice/model data updates would require engine version bumps and manifest schema-2 releases.
- **Allow catalog `library` assets now.** Rejected: no ABI verifier; native code must stay in publisher-signed bundles.
- **Automatic publish pipeline.** Rejected: upstream assets and code need human review; approval stays manual in a protected environment.

## 4. Consequences

- Breaking release: schema-2 catalog cutover makes schema-1 CLIs fail validation until upgraded; piper must ship a schema-2 manifest; 2.7-managed model trees become `unmanaged` (still usable, not managed until removed/reinstalled). Release notes must state this.
- One generic asset subsystem replaces piper-specific code; plugin authors declare kinds, validators, install options and seed rules in schema 2; no host changes for new data kinds.
- Clear ownership: asset install commands cannot alter live runtime behavior except a one-time absent-key seed; runtime tuning stays in `ctl`/TOML/SSIP and reload semantics unchanged.
- No legacy baggage: old `model_*` code, tests and flags are removed at cutover.
- CI gains a protected signing step and approval gate; publish cadence is manual.
- Threat model unchanged for TTS linkage: `voicegod` links no TTS library; libraries only in bundles.

## 5. Metrics / how to validate

- Contract genericity: no engine-name branches in Go/catalog contract code; a test plugin with a custom data kind, `install_options` and `seeds` works through the generic CLI with no host change; piper/espeak/RHVoice share planner/ledger/transaction.
- Layer separation tests: descriptors with runtime fields rejected; options cannot reach runtime keys except seeds; `asset install/update/remove/verify` leave existing runtime TOML byte-identical; seed fires only on created file/absent key and reports skipped when a value exists; changing an install option never changes runtime config; seeds recorded in ledger `seeded[]`.
- Cutover: publisher emits no `model_assets`; schema-1 CLI rejects schema-2 catalog cleanly; 2.7 model trees appear `unmanaged` and untouched.
- Integrity/rollback: mismatch, unknown fields, unsigned download, traversal, tamper, oversized archive, modified/unmanaged tree and commit/recovery failure all fail closed; rollback restores plugin and assets.
- Automation: watch diff deterministic and mutation-free; reproducible artifacts; signing impossible without protected-environment approval; no key material in logs/artifacts; published catalog verifies with released CLI.
