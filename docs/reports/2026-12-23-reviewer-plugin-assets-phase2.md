# Adversarial review — ADR-0019 Phase 2 + Phase 4 (uncommitted, HEAD a0b352b)

Date: 2026-12-23
Scope: uncommitted Phase 2 Go asset layer, Phase 2 Python catalog/packaging, config/templates, Phase 4 automation (`plugins/upstreams.lock.json`, `.github/workflows/plugin-catalog-{watch,publish}.yml`, `docs/PLUGIN_CATALOG_AUTOMATION.md`).
No code was edited by the reviewer. Orchestrator-supplied evidence: `make gate TEST_TMP_ROOT=build/.rt` exit 0 (`build/gate-phase2b.log`), `make race TEST_TMP_ROOT=build/.rt` exit 0 (`build/race-phase2.log`), Python suites pass (`test_plugin_catalog_schema.py` 16, data assets OK, `test_build_data_assets.py` 18, `test_plugin_upstreams.py` 14), `git diff --check` clean.

## MUST-FIX

### M1. `plugin remove --purge` bypasses G6 seed/last-provider guards
- `internal/pluginmgr/asset_ops.go:2081-2100` (`seedPointsInto`), `:2109-2172` (`planAssetPurge`), `:2162`; entry point `:2230` `PurgeAssetTreesFiltered`; callers `internal/pluginmgr/remove.go:212,229`.
- Failure scenario: install RHVoice + `rhvoice-lang-ru` + `rhvoice-voice-irina`, then run `voicego plugin remove rhvoice --purge --yes`. The binding seed is `data_path=<engine_data>` and asset seeds are `default_voice="Irina"`, `default_language="ru"`. `seedPointsInto` only matches recorded string seed values equal to or inside the asset path; `<engine_data>` is an ancestor, not inside `<engine_data>/voices/...`, and rule-derived values are ignored. Purge deletes the asset trees without warning or `--force`, while schema-2 runtime config is kept and still points at the now-empty/removed tree. Same for classic eSpeak: binding seed `voice_data_path=<engine_data>` is an ancestor of `<engine_data>/espeak-data`. `lastCatalogProviderWarnings` is never called by purge.
- Contract violated: plan `docs/reports/2026-12-23-architect-plugin-assets-phase2-plan.md:88` (G6), `docs/CLI.md:513`, `docs/PLUGIN_DEV.md:477-478`.
- Test gap: `internal/pluginmgr/asset_lifecycle_generic_test.go:400-435` only appends an exact-path string seed; ancestor/rule/current-config/last-provider purge cases are absent.
- Minimal fix: make `planAssetPurge` use `removeSeedWarnings` (with ancestor semantics and manifest seed rules/current config) and `lastCatalogProviderWarnings`, returning the same conflict/warning behavior as `RemoveAssets`; add tests for ancestor binding seed, rule/current-config seed, and last catalog provider on purge.

### M2. Publish workflow cannot build a catalog with the shipped engines
- `.github/workflows/plugin-catalog-publish.yml:141-153` (unsigned build) and `:234-247` (signed build) pass `--engines rhvoice,piper,newfon,espeak` with no `--data-manifest` arguments and never build/upload data assets or their manifests.
- `scripts/build_plugin_catalog.py:255-258,994-1003`: selecting an engine in `DATA_MANIFEST_RECIPES` without `--data-manifest` is a `usage_error`. Both workflow runs therefore fail before any upload.
- Second guaranteed failure: upload allowlist `.github/workflows/plugin-catalog-publish.yml:317-331` accepts only `plugin-index-v2.json|.sig`, `*-linux-amd64.tar.gz|.sha256` for `rhvoice-*|piper-*|newfon-*|espeak-*`, and `SHA256SUMS`. Data archives are named by `data_archive_name` (`scripts/plugin_catalog_metadata.py:1017-1018`: `espeak-data-1.0.0.tar.gz`, `rhvoice-lang-ru-1.0.0.tar.gz`, `rhvoice-voice-<slug>-1.0.0.tar.gz`) and are rejected by the allowlist even if manifests existed. The unsigned build artifact also does not include data manifests/archives for the sign job to reuse.
- Docs contradict/repeat the omission: `docs/PLUGIN_CATALOG_AUTOMATION.md:149-195` and `docs/PLUGIN_DISTRIBUTION.md:934-970`.
- Minimal fix: in both build jobs, build pinned data assets (`scripts/build_espeak_data_asset.py`, `scripts/build_rhvoice_data_assets.py`) from the lock-pinned sources, save manifests and archives into the shared stage/artifact, pass `--data-manifest rhvoice=... --data-manifest espeak=...` to both catalog invocations, extend the allowlist/checksum verification to data archives and `.sha256` sidecars, and update docs; or explicitly defer data engines from automated publish.

## SHOULD-FIX

### S1. Upstream lock does not cover shipped classic eSpeak or RHVoice data assets
- `plugins/upstreams.lock.json:4-15` contains only `espeak-ng-data` (`espeak-ng-data-build-v1`, `needs_pin: true`, `ref: null`) whose notes explicitly say classic eSpeak 1.48 data is not pinned separately. `:42-53` contains only `rhvoice-source` (`rhvoice-source-build-v1`, empty `expected_artifacts`).
- Shipped catalog/resolvers instead use classic `espeak-data` (`scripts/plugin_catalog_metadata.py:224,693,826`, recipe `espeak-classic-data-build-v1`) and RHVoice data recipe `rhvoice-data-build-v1` (`:175`). `scripts/plugin_upstreams.py` watch skips `needs_pin` entries, so neither shipped data source is pinned or watched. Plan requires correcting ownership/entries and expected artifacts (`docs/reports/2026-12-23-architect-plugin-assets-phase2-plan.md:37-44,735-764,924`).
- `scripts/test_plugin_upstreams.py:99-115` codifies the old IDs and `needs_pin` state.
- Minimal fix: add/rename pinned classic `espeak-data` entry (`ref` 1.48.04 or exact tag/commit, recipe `espeak-classic-data-build-v1`, expected artifact `espeak-data-1.0.0.tar.gz`, captured URL/SHA-256/size), add RHVoice data/native outputs or split entries with `rhvoice-data-build-v1` and expected artifacts, keep `espeak-ng-data` as separate future/core entry, and update tests.

### S2. `--clobber` can overwrite immutable versioned archives
- `.github/workflows/plugin-catalog-publish.yml:317-340` uploads existing allowlisted versioned archives/sidecars with `gh release upload ... --clobber`; `scripts/build_plugin_catalog.py:914-968` (`publish_catalog`, `--clobber` at `:958`) does the same.
- A fresh runner has no local prior files; rebuilding the same version from a different commit silently replaces published bytes. The workflow only checks v1 asset names, never existing versioned archive digests. This contradicts immutable versioned names in `docs/PLUGIN_CATALOG_AUTOMATION.md:278`, `docs/PLUGIN_DISTRIBUTION.md:1011`, plan `:298-310`, ADR-0019 `:72,101`.
- Minimal fix: before upload, query/compare existing release asset digests; refuse overwrite for existing versioned archives/sidecars when bytes differ (or never `--clobber` versioned archives; only replace index/sig/SHA256SUMS after verification).

### S3. Crash/failure between plugin finalize and asset transaction leaves fresh plugin active without rollback
- `internal/pluginmgr/install.go:411-413` runs asset install after `installLocked` has finalized/removed the plugin journal (`:914` reload happens before asset install). `rollbackPluginAfterAssetFailure` (`:923-955`) returns "asset journal kept for recovery" when the asset journal is pending and skips plugin rollback. `journalIsAssetOnly` (`internal/pluginmgr/recovery.go:175-185`) recovery preserves plugin activation.
- Failure scenario: fresh `plugin install rhvoice` crashes mid-asset transaction; on restart recovery applies/rolls back only the asset journal, leaving a newly activated plugin with a config template and no/partial assets; no plugin journal remains to roll back the fresh install. Test `internal/pluginmgr/asset_generic_test.go:617-690` asserts asset rollback preserves plugin as intended for standalone asset ops, not fresh plugin install atomicity.
- Minimal fix: join fresh plugin install and its asset transaction under one journal/recovery profile, or mark a fresh-install asset journal so recovery can roll back/link the plugin activation on failure.

### S4. Fresh install triggers duplicate daemon reloads with incomplete state
- `internal/pluginmgr/install.go:914` reloads after `installLocked` before `Install` calls `installAssetsLocked` (`:411`); asset seeds reload again at `internal/pluginmgr/asset_ops.go:1999`. `attachAssetResult` (`internal/pluginmgr/update.go:56-58`) replaces the earlier outcome when asset reload was attempted.
- Failure scenario: running daemon reloads once with template/default config and no assets, then reloads again after seed/asset install; transient engine init failures/extra restart latency, and rollback can trigger yet another reload.
- Minimal fix: defer auto-reload until after asset transaction completes (batch `ReloadReasons`), issuing one reload; do not overwrite reload outcome blindly.

### S5. Verify ignores artifact layout pin refinement
- `internal/pluginmgr/asset_ops.go:294-364` verifies manifest layout only; `AssetLedgerEntry` does not persist the artifact `Layout`, while `effectiveLayout` (`internal/pluginmgr/asset_plan.go:499-522`) applies pin refinement at install/update.
- Failure scenario: asset installed using a refined artifact layout, later `asset verify` cannot detect a tree that would fail the pinned layout contract if the manifest alone is broader.
- Minimal fix: record artifact layout/validator pin in the ledger entry and validate with `effectiveLayout` during verify.

### S6. Stale user-facing docs and CLI help (`--purge` config behavior; schema-2 builder state)
- `docs/CLI.md:513`, `docs/PLUGIN_DISTRIBUTION.md:110,768-771`, `cmd/voicego/plugin.go:653`, `docs/PLUGIN_DEV.md:480` say `--purge` deletes engine config. Schema-2 `internal/pluginmgr/remove.go:169-190` keeps runtime config and warns; only legacy schema-1 assetless unchanged config can be deleted.
- `docs/PLUGIN_DISTRIBUTION.md:934-970` says builder emits schema-2 manifests only for `piper` today and its sample command omits required `--data-manifest rhvoice=... --data-manifest espeak=...`; docs update should match emitted manifests/required flags.
- `docs/PLUGIN_CATALOG_AUTOMATION.md:149-195,239-285` publish flow omits data asset steps/allowlist and rollback wording overstates `--clobber` safety.
- Minimal fix: align docs/help with schema-2 runtime-config retention, document data asset build/manifest flags, immutable versioned asset policy, and current schema-2 engines.

## NIT

### N1. Catalog output copy has TOCTOU/non-atomic window
- `scripts/build_plugin_catalog.py:807-910`: data artifacts are verified before copy, but archives are copied with `shutil.copyfile` and not rehashed/atomically committed; a partial failure can leave partial outputs in the output dir.
- Minimal fix: copy to temp in output dir, rehash after copy, fsync/rename; clean partial outputs on failure.

### N2. Go vs Python eSpeak `_dict` counting nuance
- `internal/pluginmgr/asset_extract.go:660-688` vs `scripts/data_asset_common.py` equivalent validator: Go requires >=1 root `*_dict`; Python excludes exact `_dict`; behavior aligns for shipped layouts, but edge fixture handling differs. Also Go content parser lacks Python UTF-8/NUL checks; minor validator parity gap.
- Minimal fix: share exact predicate rules/tests for edge names and encoding checks.

### N3. Workflow lock validation and trust-variable naming drift
- Publish workflow does not run `scripts/plugin_upstreams.py validate`; trust env naming differs (`VOICEGO_PLUGIN_TRUST_KEY_B64` for release vs `VOICEGO_PLUGIN_CATALOG_PUBLIC_KEY_B64` documented for catalog verification) and can drift when renamed. No tests exercise workflow shell/YAML logic.
- Minimal fix: add a lock-validate step and a small workflow/script test or doc constant check; centralize env naming.

## What passed (measured/read)

- Go schema-2 manifest/catalog validation and descriptor/layout-pin refinement align with Python; `validateLayoutPinRefinement` requires superset and identical forbidden patterns; frozen schema-1 v1 coexistence and schema-1 ignoring v2 descriptors covered.
- Go archive extraction: `openAssetArchive` O_NOFOLLOW regular file, path validation, link/special rejection, duplicate/entry/size/total limits, corrupt/truncated/trailing-data checks, private stage temp dirs, symlink-safe `ensureDir`, layout validation before extraction (`internal/pluginmgr/asset_extract.go`).
- Fresh install: signed-time catalog-provider preflight, binding conflict rejection, staged temp root 0700, derived temporary conformance overlay (never runtime config), cleanup, single-download test, dry-run providers, conformance-failure rollback; update never seeds; templates/seeded keys match tests.
- RHVoice and classic eSpeak layout validators match generated archive layouts and host dirs; data manifest exact IDs/versions/archive names, rehash, license/display overrides; deterministic tar building rejects links/special files/native libs.
- URL policy (HTTPS + loopback HTTP, local file gated by `allowLocalAssets`), `requires_plugin` semver parity, license display-only, settings ownership, update-preserves guards, and journal recovery tests mostly solid.
- Publish workflow secret handling: key dir 0600 under `$RUNNER_TEMP`, trap cleanup/shred, pubkey derivation compared against configured trust, cleanup immediately after signing; watch workflow least-privilege permissions, default-branch guard, read-only token use, single issue update, no shell injection or fork triggers found.

## Open questions / unverified

- Upstream exact classic eSpeak 1.48.04 and RHVoice 1.18.5 data URL/SHA-256/size values are not in the repo; lock fix must capture real values, not guessed ones.
- No workflow run exists on GitHub runners yet (docs state authored/YAML-validated only); M2 failure is proven by the builder's mandatory manifest check and allowlist, but the workflow's end-to-end behavior remains unexecuted.
- No full gate/race rerun by reviewer; relied on orchestrator logs and static/test reads.

## Recheck (focused fix verification, no code edits)

| Finding | Verdict | Evidence |
|---|---|---|
| M1 purge G6 guards | PASS | `internal/pluginmgr/asset_ops.go:2150` `buildPurgeAssetEnv`, `planAssetPurge` calls `removeSeedWarnings(..., true)` (ancestors + manifest seed rules/current config) and `lastCatalogProviderWarnings`; `PurgeAssetTreesFiltered` uses same env. Tests `asset_phase2_test.go:950-1074` cover binding ancestor, rule/current config, last provider. |
| M2 workflow data assets | PASS (structural) | `.github/workflows/plugin-catalog-publish.yml` builds/stages lock-pinned data assets, verifies archives/manifests, passes `--data-manifest rhvoice=... --data-manifest espeak=...`, allowlist includes data archives/sidecars and checksum coverage; sign job reproduces byte-identical. Current pending pins intentionally fail closed, documented; no runner execution. |
| S1 upstream lock coverage | PASS (structural) | `plugins/upstreams.lock.json`: classic `espeak-data` (`espeak-classic-data-build-v1`, expected archive) and `rhvoice-data` (`rhvoice-data-build-v1`, 19 outputs), separate `espeak-ng-data`; watch reports `needs_pin_artifacts`; validator/tests in `scripts/plugin_upstreams.py`, `scripts/test_plugin_upstreams.py`. Real input SHA/size pins remain pending and documented. |
| S2 immutable publish | PASS | `scripts/build_plugin_catalog.py:1422-1559` preflights existing immutable assets/digests, uploads versioned assets without `--clobber`, only index/sig/SHA256SUMS mutable; workflow preflight refuses differing existing assets (~1760-2080); tests `test_plugin_catalog_data_assets.py:1286-1475`. |
| S3 fresh-install journal | PASS | `internal/pluginmgr/install.go:344-455,740-1005` holds/joins plugin journal with asset txn (`freshAssetJoin`), `executeAssetActions`/`recovery.go` roll back/forward plugin activation, symlink, version and asset moves, accepts `ConfigIntermediate`; tests `asset_recovery_generic_test.go:136-260`, `asset_phase2_test.go`. |
| S4 single deferred reload | PASS | Fresh install defers reload while journal held (`install.go:411-455`) and reloads once with plugin + asset config paths; update path unchanged (`update.go:40-58,708`), `runAssetRefreshLocked` uses `NoSeeds`. |
| S5 persisted layout verify | PASS | Ledger persists `AssetArtifactRecord.Layout`; `verifyAssetBindingAndLayout` uses `effectiveLayout` + `ValidateAssetTreeLayout` with manifest fallback for legacy nil; `asset_phase2_test.go:889+`. |
| S6 docs/help | PASS | `docs/CLI.md`, `cmd/voicego/plugin.go:653`, `docs/PLUGIN_DEV.md`, `docs/PLUGIN_DISTRIBUTION.md:934-1255`, `docs/PLUGIN_CATALOG_AUTOMATION.md` and `CHANGELOG.md` align on runtime-config retention, schema-2 engines/manifests, immutable policy and pending publish blocker. Residual wording nit: generic `--force` wording still says outputs overwritten without nearby data-archive exception, though §8.3 states it. |
| N1 atomic copy | PASS | `scripts/build_plugin_catalog.py:824-1200` temp in out dir, copy + rehash, fsync/replace, cleanup on `CatalogError`/`OSError`; tests `test_plugin_catalog_data_assets.py:1138-1286`. |
| N3 lock validation/env naming | PASS (with residual) | Lock validate runs in both publish jobs and watch; canonical `VOICEGO_PLUGIN_TRUST_KEY_ID`/`VOICEGO_PLUGIN_TRUST_KEY_B64` centralized and documented; legacy catalog env noted unused. No automated workflow shell/YAML test was added. |

No new must-fix regressions found. Residual non-blocking items: real upstream input SHA-256/size pins and RHVoice licensing decisions are still required before publish can run; sign job/upload ordering means a crash after index upload but before SHA256SUMS upload leaves mismatched metadata until rerun (operational nit); workflow shell remains locally YAML/shell-validated only.
