# Plugin assets contract, install/runtime separation and catalog automation

Date: 2026-12-23. Author: architect. Revised after owner approval of the unified
asset direction and points 4–6, with two corrections: (1) clean contract with no
backward-compatibility complexity (no dual-write of legacy `model_assets`, no
migration/legacy-reader layer); (2) strict separation between install-time asset
options and runtime engine configuration. Decision recorded in ADR-0019
(`docs/adr/0019-plugin-assets-contract.md`). Proposal only; no source or catalog edits.

Builds on `docs/reports/2026-12-23-architect-engine-runtime-assets.md` and
`docs/reports/2026-12-23-architect-plugin-ux-plan.md`.

## Verified baseline (commit `7c3a94c`)

- **Model assets are piper-shaped.** `CatalogVersion.ModelAssets` (`internal/pluginmgr/catalog.go:72`) uses `CatalogModelAsset` (`model_assets.go:35`), selected/planned in `model_install.go:584,642`, extracted via `ValidateModelBundleLayout`/`ModelInstallTarget` (`model_assets_extract.go:679,745`), recorded in `ModelLedger` (`model_install.go:49,157`, `state/models/<engine>.json`, marker `.voicego-model.json`), and wired into the plugin journal/rollback (`ledger.go:129-135`, `recovery.go:146-490`, `install.go:496-530,616-620`).
- **CLI is install-only and piper-named:** `plugin install --model/--all-models/--no-models` (`cmd/voicego/plugin.go:40-46,784,837`); commands are `search|list|info|install|update|remove|rollback` (`plugin.go:576-588`).
- **Requirements lack `catalog`:** `Requirement` is `library|data_dir|model_dir` with `provided_by: system|bundled|user` (`manifest.go:68-85`, `requirements.go:37-124`); `model_requirements` is raw display JSON (`manifest.go:59-65`); `scripts/plugin_catalog_metadata.py:395-581` special-cases engines by name.
- **Runtime config already exists separately (ADR-0017):** per-engine `engines/<name>.toml` + `engines.d/<name>.toml`, edited/validated through the shared config service using manifest `config_schema` (`manifest.go:122`, `manifest.go:342`; `docs/adr/0017-voicego-ctl-and-plugin-distribution.md` §2.1, §2.9); activation is SIGHUP reconcile; SSIP `SET`/`GET` are per-client session state, never persisted. Current model install seeds `models_path` and can rewrite a fresh template's `default_voice` (`model_install.go:747-852,952-993`).
- **Trust:** signed catalog (`voicego-plugin-index-v1\n`) pins URL/SHA-256/size; `publisher_key` verifies the bundle manifest (`voicego-plugin-manifest-v1\n`, `bundle.go:54-115`). Downloads require a verified catalog; `--allow-unsigned` refuses them (`install.go:518`). No per-asset signature. Catalog `schema_version` is strictly 1 (`catalog.go:574`); old clients ignore unknown fields. Publication is manual (`scripts/build_plugin_catalog.py --publish`); CI has only public trust-key variables, no signing secret (`release.yml:24-28`).
- **RHVoice/espeak:** RHVoice upstream has no Linux binaries/voice packages; library license unresolved (GPLv2 vs LGPL2.1+/GPLv3, MAGE); Debian libs need GLIBCXX 3.4.32; voices 8–24 MiB, per-voice licenses; espeak-data 3 MiB GPLv3+.

## 0. The two layers (hard separation)

The earlier draft conflated install-time selections with engine runtime settings
(`options` could write `outputs` into engine config and hold `secret: true`). The
contract now names and validates two disjoint layers.

| Aspect | Install-time asset layer | Runtime configuration layer |
|---|---|---|
| Concept | `assets.kinds.<kind>.install_options` + `seeds` | manifest `runtime_config` (schema, defaults, field types) |
| Owner | asset layer (catalog descriptor + bundle manifest `assets`) | engine adapter / config layer (manifest `runtime_config` + `internal/config`/`configedit`) |
| Controls | artifact variant, asset selection, optional initial-default seeding | how the running engine behaves: paths, voice defaults, endpoint/region, tuning, hot reload |
| Validation | asset option JSON subset in manifest; catalog cannot add options | shared config schema validation + `internal/lint`; catalog descriptors carry no runtime schema |
| Persistence | asset ledger + `.voicego-asset.json` marker only | `engines/<name>.toml` + `engines.d/<name>.toml` (single configuration authority, ADR-0017) |
| Activation | install transaction; never read by `voicegod` at runtime | SIGHUP reconcile atomically swaps runtime snapshot; SSIP `SET` is per-client session override |
| Change path | `voicego plugin asset install/update/remove --install-option k=v` | `voicego ctl` edits / user files, then reload |

**Separation rules (normative):**
1. Install options (`install_options`) are data-only selections: artifact variant, asset selection, and seed choices (e.g. `initial_default: bool`). They cannot name runtime behavior keys, paths, URLs, commands, or secrets. Runtime parameters such as `endpoint`, `region`, `voice_model` are `runtime_config` fields, not install options.
2. **Seeds are an event, not a precedence layer.** `seeds[]` may write an initial default into runtime config only when the install transaction creates the config file or the key is absent; it must never overwrite an existing value (including a user-edited one) and is never re-applied on asset update, plugin update, rollback or remove. Every `runtime_key` referenced by a seed must be declared in `runtime_config`; data is validated by the runtime config layer before commit.
3. Asset install/update/remove/verify never reads or writes runtime config after initial seeding. Removal warns (and requires `--force`) if a seeded runtime value still points at the removed tree; it never edits config.
4. Runtime config belongs to the engine adapter/config layer and is independent of catalog descriptors; catalog `assets[]` entries describe assets only. Runtime secrets, when added later, are `runtime_config` secret fields managed outside the catalog and never touched by the asset layer.

## 1. Unified asset contract

**Kinds and classes.** `asset` is the single concept; `model`, `voice`, `language data`, `data`, `library` are kinds. Host hard-codes only two policy **classes** and an allowlist of **validators**; kind names, display labels, bindings, layouts and install options are declared by the plugin manifest.
- Class `data` (default; models, voices, language/data and plugin-defined data kinds): inert files; installer only verifies, extracts and renames; no plugin code runs during install.
- Class `library`: native code, stricter policy (ABI metadata + ELF gate + explicit binding). **Linked libraries stay bundled only**; catalog library assets are not supported in this contract (class exists for policy classification; a future ABI-verifier contract is required before catalog libraries).

**Manifest schema 2 shape.** Catalog-dependent plugins set `schema_version: 2` and `compatibility.min_voicego`; schema-1 hosts reject them cleanly. Schema 1 remains valid only for bundles with no catalog assets.
```json
{
  "schema_version": 2,
  "runtime_config": {
    "schema": 1, "additional_keys": false,
    "fields": [
      {"key": "models_path", "type": "string", "required": true},
      {"key": "default_voice", "type": "string", "default": ""}
    ]
  },
  "assets": {"contract_version": 1, "kinds": {
    "model": {"class": "data", "display": {"singular": "model", "plural": "models"},
      "binding": {"requirement": "piper_models", "runtime_key": "models_path",
                  "root": "requirement", "path_policy": "component"},
      "layout": {"validator": "piper_vits",
                 "required": ["*.onnx", "tokens.txt", "espeak-ng-data/"]},
      "install_options": {"type": "object", "additionalProperties": false,
        "properties": {
          "variant": {"type": "string", "enum_source": "artifacts.variant"},
          "initial_default": {"type": "bool", "default": false}
        }},
      "seeds": [{"runtime_key": "default_voice",
                 "value_from": "asset.voice", "only_if_option": "initial_default"}]},
    "voice": {"class": "data", "display": {"singular": "voice", "plural": "voices"},
      "binding": {"requirement": "rhvoice_voices", "runtime_key": "data_path",
                  "root": "engine_data", "path_policy": "relative"},
      "layout": {"validator": "rhvoice_data"}}
  }}
}
```
- `runtime_config` replaces schema-1 top-level `config_schema` for schema-2 manifests (same field list; schema-1 bundles keep their existing block under their schema version). It is the full runtime parameter schema; asset descriptors and catalog entries never contribute fields.
- `binding.root`: `requirement` (runtime key from requirement's config key) or `engine_data` (`$XDG_DATA_HOME/voicego/engines/<engine>/data`); `runtime_key` must name a `runtime_config` field. When provider is `catalog`, the binding root is seeded into `runtime_key` under the same absent-key seed rule.
- `layout.validator` is an allowlisted Go validator (`generic_tree`, `piper_vits`, `rhvoice_data`, `espeak_data`); plugin globs use a restricted grammar.
- `install_options`: JSON-Schema subset (`object`, `string|bool|int|number`, `enum`, `enum_source`, `pattern`, bounds, `default`). No `secret`. They select artifacts and seed choices only.
- `seeds`: `runtime_key`, `value_from` (`asset.<field>` metadata such as `voice`/`language`, `install_option.<name>`, or literal), optional `only_if_option` / `only_if_value`. Applied once, transactionally, only when absent; recorded in ledger `seeded[]`. Rejected at preflight if `runtime_key` is not in `runtime_config`.
- **No executable hooks:** no pre/post-install scripts, command templates, or installer-invoked plugin binaries. Future executable capabilities need a separately signed contract and explicit opt-in.

**Descriptor (catalog).** Catalog assets carry identity and provenance only: safe `id`, kind, `asset_version` (semver, independent of plugin version), `requires_plugin` (semver range), `min_voicego`, `display_name`, `description`, `language`, `voice`, `recommended`, `tags`, `license`, `license_url`, `license_class` (`free|nonfree|unknown`, mandatory), `source_url`, `source_revision`, `build_recipe`, `requires`, `conflicts`, `replaces`, safe relative `install_path`, and `artifacts[]` (existing `CatalogAsset` fields `variant/os/arch/url/sha256/size/format` plus optional per-kind `layout` pin). Catalog entries cannot override binding root, class, validator, option schema, seed rules or runtime keys; they contain no runtime parameter schema or values.

**Catalog shape (clean break, schema 2).** Top-level `schema_version: 2` with plugin-level `assets[]` (keyed by engine + id/version), `asset_contract_version: 1`, and `requires_manifest_schema: 2`. **No legacy `model_assets`, no dual-write, no version-scoped asset normalization.** The publisher emits only schema 2; old CLI releases (which accept only `schema_version: 1`, `catalog.go:574`) reject it cleanly as a validation error instead of silently dropping assets. The signature domain prefix (`voicego-plugin-index-v1\n`) is unchanged; the signed payload is the schema-2 document. Version-scoped `CatalogVersion` carries only plugin release metadata. Plugin-level assets let voice/model data update without engine version bumps.
- **No local migration layer:** existing 2.7 piper model installs (`state/models/*.json`, `.voicego-model.json`) are unrecognized under asset contract v1 and their trees are classified `unmanaged` (usable because `models_path` is still runtime config; never overwritten/removed). Release notes document manual removal or reinstall; no legacy reader/adopter.
- **RHVoice hybrid:** bundled CI-built libs (RPATH `$ORIGIN/lib`, no `libRHVoice_audio`); voices/language data are catalog assets under one `data_path` root: shared `language` asset `languages/<Lang>`, per-voice `voice` assets `voices/<voice>` with individual licenses. **espeak:** minimal `libespeak` bundled without audio backends; `espeak-data` as a `data` asset (GPLv3+, license/source compliance recorded). **piper:** models become `kind=model`; piper bundle moves to manifest schema 2. **newfon:** bundled data stays in the bundle.

### Lifecycle, ledger, transactions, update/remove

- **Ledger:** `$XDG_STATE_HOME/voicego/assets/<engine>.json` (asset ledger schema 1) replaces `models/`; entry stores id, kind, asset_version, plugin_version, `install_options` (data-only, no secrets), artifact sha256/size/format/variant, binding root/runtime_key, install_path, path, requires, license snapshot, tree digest/files/bytes, `seeded[]` (`{runtime_key, value}` when a seed was applied), installed_at. Marker `.voicego-asset.json` mirrors it. Unknown marker/schema versions fail closed as conflict.
- **States:** `available`, `cached`, `staged`, `installed`, `modified`, `missing`, `unmanaged`, `conflict`, `rolled_back`. `available -> staged` after cache verify + safe extraction; `staged -> installed` at commit; failed commit rolls back ledger/state. `installed -> modified` on digest mismatch (never overwritten/removed without explicit `--force`); `installed -> missing` if tree absent; unmanaged destinations never touched.
- **Transaction:** one mutation lock, SHA-256 cache, same-FS staging, staged-path preflight, journal, rollback. Journal schema is asset-only (`old_assets/new_assets`, staging/target/root dirs); no `Model*` legacy fields are read or written. Commit order: verify artifacts + manifest -> write markers -> journal -> rename asset trees -> swap plugin version/symlink -> save ledger -> config transaction seed (absent keys only) -> reload. Config seeding goes through the existing config service transaction (`internal/configedit`) so validation, backup and rollback are shared; a skipped seed (key already present) is success, while a seed write or validation failure aborts and rolls back the asset commit. Rollback/recovery verify ledger/marker/tree equality before deleting/restoring; rollback restores config only through the config transaction's own backup when it created the file.
- **Update:** `plugin update` updates the engine only; assets change only with `--refresh-assets` or `plugin asset update`. Trigger on `asset_version` or artifact hash change; stage new tree beside old, atomically swap, keep previous dir until commit for rollback. Asset update never changes install options (pass `--install-option` explicitly to reinstall with a different choice) and never writes runtime config. Catalog-removed assets stay installed with a warning. `remove` keeps assets; `--purge` removes unchanged managed assets, ledger and empty roots; modified conflicts (exit 5) unless `--force`; unmanaged never removed; if a seeded key still resolves into the removed tree, plan warns and requires `--force`, config untouched. Same-hash reinstall is an idempotent no-op.

### CLI, JSON and text

Canonical namespace is `voicego plugin asset`; there are no `--model` aliases or `plugin model` commands (`model` is a kind). Install options use `--install-option` to keep them visibly distinct from runtime config (`voicego ctl`). Text headings use manifest display labels; JSON is generic and versioned (`schema_version: 1`, `engine`, `assets[]`; plan/result envelopes; stable field names; `seeded[]` and `seeds_skipped[]` reported separately from `install_options`).
```
voicego plugin asset list    <engine> [--kind K] [--installed] [--json]
voicego plugin asset install <engine> <id...|--all|--kind K --all-of-kind> [--install-option k=v]... [--dry-run] [--yes] [--offline]
voicego plugin asset update  <engine> [id...] [--all] [--check] [--dry-run]
voicego plugin asset remove  <engine> <id...> [--cascade] [--force] [--dry-run] [--yes]
voicego plugin asset verify  <engine> [id...]   # ok|modified|missing
```
`plugin install/update/remove` gain `--asset`, `--all-assets`, `--no-assets`, `--asset-kind`, `--install-option`, `--refresh-assets`. Plans show id, kind, version, class, license/link, size, destination, requires, cache state, install options, and any config seeds with their target keys (marking skipped seeds where a user value exists), plus an explicit statement that runtime config is otherwise untouched. `--dry-run` writes nothing; non-interactive selection needs `--yes` or explicit ids; unsigned catalogs refuse downloads. Exit codes stay 0/1/2/3/4/5.

## 2. Implementation shape (replace, do not adapt)

1. Build `internal/pluginmgr/asset_*.go` (descriptor, resolution, plan, ledger, transaction, validators) and `runtime_config` handling directly on the shared config service. Delete `model_assets`/`ModelLedger` code paths and `CatalogModelAsset`; do not keep thin `model_*.go` adapters or a legacy normalizer. Port `ValidateModelBundleLayout` into the `piper_vits` validator.
2. Manifest schema 2 parser + validator (`runtime_config`, `assets.kinds`, `install_options`, `seeds`); schema 1 remains supported unchanged for asset-less bundles. Catalog parser strictly accepts schema 2 (`assets[]`); plugin-level descriptors validated against installed manifest before signing/publishing and after staging.
3. CLI: `plugin asset` commands only; remove `--model/--all-models/--no-models`. Keep `voicego ctl` as the sole editor of runtime config; no asset command accepts runtime keys.
4. `plugin_catalog_metadata.py` becomes table-driven per plugin; no engine-name branches in core contract code; `plugin_catalog_common.py` emits schema 2 only.

## 3. Security and trust

- Catalog signature authenticates descriptors (ids, kinds, versions, URLs, hashes, sizes, license/provenance, requires, `requires_plugin`, `min_voicego`); bundle manifest signature (publisher key/trust ring) authenticates declared kinds, bindings, validators, install option schemas and seed rules. Build validates catalog descriptors against the manifest before signing; host re-validates after staging and aborts before commit on mismatch.
- Data vs code: class `data` never executes during install; plugin binaries run only after commit during activation. Catalog class `library` is rejected; linked libraries are bundle-only.
- Reuse guards: safe ids, per-binding path policy, no absolute/`..`/symlinks/hardlinks/devices, 512 MiB file / 2 GiB extracted / 2 GiB archive caps (per-kind overrides only lower), HTTPS/TLS1.3 URL policy, `file://` only in local signed indexes, layout validation, ownership marker + digest, never overwrite unmanaged/modified trees.
- Two-layer validation: install options are validated against the bounded option schema and cannot reach runtime keys except through declared seeds; seeds are validated against `runtime_config` before any write; catalog cannot inject runtime fields. No secrets in catalog or install options; future runtime secrets live only in runtime config.
- License gate: license fields mandatory, `license_class` explicit; nonfree excluded from `recommended`/`--all` unless owner enables it and user opts in; plan shows license and destination before consent. No secrets in catalog.
- Signing key only in protected GitHub Environment (required reviewers); build jobs hold no secrets; signed artifacts are rebuilt from the pinned merged commit, never taken from untrusted PR artifacts.
- Unknown schema, contract version, kind, class, validator, option field or seed key fails closed (exit 3) before any write.

## 4. CI, signing and upstream tracking

- **Pin file:** tracked `plugins/upstreams.lock.json` (repo/ref/commit, source archive SHA-256, license digests, expected artifacts, build recipe id, ABI baseline image digest). Scripts read it only; no auto-discovery.
- **Watch** (weekly cron + `workflow_dispatch`, read-only token): checks upstream releases/tags (RHVoice, piper/sherpa-onnx models, espeak/espeak-ng data, future plugins), compares with the lock, emits deterministic JSON diff (refs, shas, license-digest changes, asset lists) as one tracking issue/artifact. Never edits the lock or signs.
- **Review/build** (PR bumping the lock): no secrets; deterministic builds in pinned baseline containers (e.g. Debian bookworm for glibc/GLIBCXX portability), sorted tar with fixed mtime/owner, verify source digests, emit license/SPDX + provenance metadata, license-class policy and ELF ABI checks, sha256/size, unsigned schema-2 catalog and diff vs published schema/license/ABI/size; clean rootless dry-run installs with an ephemeral test key. Reviewer merges.
- **Publish** (`workflow_dispatch` on merged protected branch/tag): `build` (no secrets, rebuild from merged commit, emit schema-2 catalog only) -> `sign` (Environment `plugin-catalog`, required reviewers; secret `VOICEGO_PLUGIN_SIGNING_KEY_PEM`; verify derived public key matches repo variable; temp key 0600 outside workspace, shredded always) -> `publish` (`contents: write` only; verify signed catalog with released CLI + public trust key; upload immutable versioned archives and `plugin-index.json(.sig)` to `plugin-catalog`; concurrency lock, no cancel). Never on `pull_request` or fork refs. Publishing schema 2 is a flag-day catalog cutover; old CLI clients are told to upgrade by the validation error.
- **Update policy:** watch -> issue -> lock PR + unsigned build/diff -> merge -> manual approval of sign/publish. No blind auto-publish of upstream code, binaries or assets; initially even asset-only updates use the approval gate. Engine releases stay on the normal release path; asset-only additions use plugin-level `assets` with `requires_plugin`.

## 5. Phased plan

- **Phase 0 (decided/owner residual):** resolved: clean schema-2 contract, no legacy dual-write/migration, manifest schema 2 with `runtime_config` + `assets`, catalog schema 2 plugin-level `assets[]`, canonical `voicego plugin asset`, bundled-only libraries, manual protected-environment approval. Open: RHVoice licensing/MAGE, nonfree voice policy/consent, asset hosting.
- **Phase 1 (generic core, schema-2 cutover):** schema-2 manifest (`runtime_config`, `assets.kinds`, `install_options`, `seeds`), catalog schema-2 publisher/reader, descriptor/validator registry, generic planner, ledger/journal/recovery, `plugin asset` commands for piper models, `provided_by: catalog` + `voice_data` preflight, seed-through-config-service with absent-key rules and tests, removal of `model_assets`/`--model` paths. Exit: piper model lifecycle via `plugin asset` on schema-2 catalog and piper schema-2 manifest; asset commands never modify existing runtime config beyond first absent-key seeds.
- **Phase 2 (extensions + data assets):** RHVoice voices/language and espeak-data with bundled libs; license gating and consent; `asset update/remove/verify`; seeds with `only_if_option`.
- **Phase 3 (libraries + full lifecycle):** CI-built bundled RHVoice/espeak libraries, schema-2 plugin releases, `--refresh-assets`, purge/refcounts, modified-tree conflicts, interrupted-update recovery.
- **Phase 4 (automation):** lock file, watch/build/sign/publish workflows, documented release/mirroring runbook.
- **Phase 5 (extensions):** future network-voice plugins where network parameters are `runtime_config` fields and install options only select data/seed; third-party publisher onboarding.

## Metrics to validate

- Single contract: no engine-name conditionals in Go/catalog contract code; a test plugin with custom kind + install options + seeds installs via generic CLI with zero host changes; piper/espeak/RHVoice share planner/ledger/transaction.
- Layer separation: asset descriptors declaring runtime keys are rejected; install options cannot reference runtime fields except via validated seeds; `asset install/update/remove/verify` leaves existing runtime TOML byte-identical; seed fires only when the config file is created or key absent, and is skipped (reported) when a user value exists; changing `--install-option` never changes runtime config; seeded keys appear in ledger `seeded[]`.
- No legacy: catalog publisher emits no `model_assets`; schema-2 catalog rejected cleanly by schema-1 CLI; 2.7 model trees are `unmanaged` and untouched.
- Matrix: `plugin install rhvoice --yes` + individual voice install/update/remove/purge; shared language refcount; espeak-data; piper models; clean rootless Debian 12/13, Ubuntu 22.04/24.04 without TTS packages.
- Integrity: descriptor/manifest mismatch, unknown kind/class/validator, unsigned download, traversal/symlink, tamper, oversized archive, modified/unmanaged tree, commit/recovery injection all fail closed; rollback restores plugin + assets.
- Automation: watch diff deterministic and mutation-free; reproducible build artifacts; sign/publish impossible without protected approval; no key bytes in logs/artifacts; catalog verifies with released CLI; no unreviewed auto-publish.

## Open owner decisions

1. RHVoice library license/build: is redistribution acceptable, and under which MAGE/GPL/LGPL configuration (GPLv2-only is AGPL-incompatible)?
2. Host nonfree voices (e.g. CC-BY-NC-ND Irina): catalog inclusion, default vs explicit opt-in; does `--yes` accept licenses or is `--accept-license` needed?
3. Hosting/bandwidth: mirror assets on `plugin-catalog` or reference upstream URLs (piper) with availability checks; 18 Russian voices ~291 MiB.
4. Confirm the schema-2 flag-day break (catalog schema 2 requires new CLI; piper ships a schema-2 manifest; 2.7 local model installs become `unmanaged`) and minimum `min_voicego` floor.
5. Signing key custodian and required reviewer(s) for the `plugin-catalog` environment (approval policy itself is decided: manual per publish).
