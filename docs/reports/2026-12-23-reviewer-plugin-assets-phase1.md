# Adversarial review — ADR-0019 Phase 1 (plugin assets)

Date: 2026-12-23
Reviewer: reviewer (max effort)
Scope: full uncommitted diff (`git status --short`) against ADR-0019
(`docs/adr/0019-plugin-assets-contract.md`) and the automation design
(`docs/reports/2026-12-23-architect-plugin-assets-automation.md`).
Source was not modified; nothing was committed or published.

## Summary

Three must-fix defects: (F1) the host compatibility probe rejects symlinked
system `libstdc++.so.6`, making the probe fail on stock Debian/Ubuntu/Fedora;
(F2) seeded provenance is wiped on every reinstall/update, disarming the
seeded-key guard on later remove/purge; (F3) manifest/catalog validation
requires every catalog descriptor to match the installed manifest version,
so a legacy schema-1 piper install (or any manifest older than the catalog's
`requires_plugin`) breaks all `plugin asset` commands. Two should-fix issues
(F4 catalog layout pin overrides manifest-signed required/forbidden patterns;
F5 chosen variant rendered as "rejected" in human CLI output). The schema-2
bundle/installer gap is acceptable as a documented Phase 1 caveat, with
follow-ups listed below.

## Must-fix

### F1 — hostcompat probe rejects symlinked `libstdc++.so.6`
Files: `internal/hostcompat/probe.go:208-216` (candidate paths), `:301-312`
(`probeGLIBCXXCandidates` -> `ProbeGLIBCXXFile` directly), `:387-395`
(`openELF`: `os.Lstat` + `ModeSymlink` reject "not a regular file"),
test `internal/hostcompat/hostcompat_test.go:217-224` asserts the rejection.

Failure scenario: on Debian/Ubuntu/Fedora `/usr/lib/<multiarch>/libstdc++.so.6`
is a symlink (`ls -l` on this host: `libstdc++.so.6 -> libstdc++.so.6.0.33`).
Every candidate path is `<...>/libstdc++.so.6`, so `ProbeGLIBCXXFile` fails,
`Profile.GLIBCXXMax` stays empty, and `Profile.Unresolved` records
"not a regular file". Any artifact declaring `glibcxx_max` (all native C++
assets in Phase 2/3) is then rejected as "host libstdc++ version is unknown".
Phase 1 piper data artifacts use `{"os":"any","arch":"any"}`, so they are not
hit, but the probe itself is broken on normal distributions.

Fix: for trusted system candidate paths resolve symlinks safely (e.g. open
the candidate with `O_NOFOLLOW`, or `os.Stat` + open the resolved regular
file with `O_NOFOLLOW|O_CLOEXEC` on the final component) while still refusing
user-supplied symlinks where the API allows arbitrary paths; read from the
already-open descriptor to avoid the Lstat/ReadFile TOCTOU. Update the test
to keep rejecting arbitrary symlinks and add a symlinked-candidate fixture.

### F2 — seeded provenance is wiped on reinstall/update/updateAssets
Files: `internal/pluginmgr/asset_ops.go:521` (`planInstallAction` existing
entry: `a.seeds = nil`), `:992-995` (`UpdateAssets`: all `a.seeds = nil`),
`:1365-1402` (ledger rebuild constructs a fresh `AssetLedgerEntry` and only
records seeds applied in this transaction); dead code `filterBindingSeeds`
`:407-422` (never called; comment says binding-root seeds kept, but nothing
preserves `Seeded`).

Failure scenario: user runs `plugin asset install piper ru_RU-irina-medium`
(seeds `default_voice`), then `plugin update piper` or `plugin asset update`
or a reinstall. The rebuilt ledger has `Seeded == []`. Later
`plugin asset remove piper ru_RU-irina-medium` or `plugin remove piper
--purge` hits the seeded-guard logic (`planRemoveAction` `:718-736`,
`planAssetPurge` `:1747`, `:1780-1797`) which sees no seeded key pointing
into the tree and deletes the tree without requiring `--force` — the runtime
config still names the removed voice. `plugin asset list/info` also loses the
seeded display. This violates ADR-0019 (seeded guard / explicit force) and
design lines 140/143.

Tests currently encode the bug (`asset_generic_test.go:349-352` expects
reinstall leaves Seeded empty; `asset_lifecycle_generic_test.go:214-216`
expects the same after update; the seeded-guard test injects `Seeded`
manually rather than doing update -> remove).

Fix: clone/preserve existing `Seeded` records in the ledger rebuild for
surviving entries (drop records only for an asset/kind that is gone after a
confirmed purge/remove), update the two tests, add an update -> remove guard
test, and either implement or delete `filterBindingSeeds`.

### F3 — catalog descriptors not filtered by installed manifest version/schema
Files: `internal/pluginmgr/catalog_v2.go:599-652`
(`ValidatePluginAssetsAgainstManifest`: schema-1 manifest + any descriptor at
`:603-606` always fails; schema-2 loop requires every descriptor's
`requires_plugin` to satisfy `manifest.PluginVersion` at `:624-626`);
callers `internal/pluginmgr/asset_plan.go:153` (`buildAssetEnv`) and
`asset_ops.go:2000`; `internal/pluginmgr/install.go:416-445`
(`hasRecommendedInstallAssets` scans all descriptors ignoring
`requires_plugin`). Python mirror `scripts/plugin_catalog_common.py:1555-1596`
has the same logic.

Failure scenarios:
- A user who installed piper 1.1.0 through the legacy `build_bundle.py`
  path has a schema-1 manifest. The v2 catalog declares two piper
  descriptors (`requires_plugin >=1.1.0 <2.0.0`). Every `plugin asset list/
  install/update/remove/verify` fails:
  `piper schema-1 manifest is asset-less but catalog declares 2 asset(s)`.
- Schema-2 piper 1.1.0 installed while the catalog advances to descriptors
  requiring `>=1.2.0`: all asset commands fail with
  `piper requires_plugin ">=1.2.0 <3.0.0" does not match manifest plugin_version "1.1.0"`.
- `plugin install piper --version 1.0.0` (schema 1) picks recommended-only
  assets in `hasRecommendedInstallAssets`, then fails validation unless
  `--no-assets` is passed.

Fix: select only descriptors applicable to the installed manifest
(`plugin_version` satisfies `requires_plugin`, `min_voicego`, host
requirements); for schema-1 manifests treat the applicable set as empty and
succeed; for schema-2 require at least one applicable descriptor. Filter
`hasRecommendedInstallAssets` the same way. Mirror in Python and add tests
for legacy schema-1 install + v2 catalog and multi-version descriptors.

## Should-fix

### F4 — catalog layout pin replaces manifest-signed required/forbidden
Files: `internal/pluginmgr/asset_plan.go:469-489` (`effectiveLayout`
validates only `pin.Validator == spec.Validator`, then overwrites
`spec.Required`/`spec.Forbidden` with pin lists); `catalog_v2.go:641-647`
and Python `plugin_catalog_common.py` compare validator only.

Design line 106 says catalog entries cannot override validator/layout owned
by the manifest. In Phase 1 `piper_vits` validator fixed the required list
anyway, so impact is limited, but a pin with weaker `required` or different
`forbidden` silently relaxes manifest constraints for generic validators.
Fix: make the pin a refinement (reject pins that drop required patterns or
change forbidden) and check list equality/refinement in both Go and Python.

### F5 — chosen variant printed as "rejected"
Files: `internal/hostcompat/select.go:114` appends the chosen artifact to
`Rejected` with `Selected: true`; `cmd/voicego/plugin.go:1466-1472`
(`printAssetView`) iterates `v.Rejected` without skipping `rej.Selected`,
printing `rejected: linux-amd64 (not selected)` for the chosen variant.
Explicit-variant path `asset_plan.go:439-449` does the same. JSON has
`selected: true`, so machine output is correct; human output misleads.
Fix: skip `Selected` in `printAssetView`.

## Nits
- Dead `filterBindingSeeds` (`asset_ops.go:407-422`).
- Unused journal fields `AssetSeeded`/`AssetConfigBackup`
  (`internal/pluginmgr/ledger.go:146-147`).
- `plugin install --refresh-assets` is advertised (`cmd/voicego/plugin.go:41-54`)
  but `Install` always rejects it (`install.go:350`).
- `plugin asset remove --yes` is a no-op: explicit ids are mandatory
  (`plugin.go:1806-1837`), so confirmation is always skipped.
- `ListAssets`/`VerifyAssets` read without the mutation lock; a concurrent
  install can be observed mid-transaction.
- `PurgeAssets` / `PurgeAssetTreesFiltered` have no lock/journal (only the
  dry-run preflight in `remove.go:212` is used in production).
- Descriptor lookup keys on asset id only while `validateCatalogV2` dedups on
  `id@asset_version` (`catalog_v2.go:315`); multi-version catalogs will be
  ambiguous when resolving by id.
- Redundant rollback condition in `recovery.go` around line 625.

## Verified (no defect found)

- Extraction hardening (`asset_extract.go`): `O_NOFOLLOW`, regular-file
  check, path validation, rejection of symlinks/hardlinks/special files,
  duplicate and file/dir conflicts, file/dir/entry/decompressed/compressed
  caps (directory flood addressed), trailing-data checks, gzip single-stream.
- v2 catalog trust: domain `voicego-plugin-index-v2\n` over raw bytes
  (`trust.go:23`, Python `canonical_json` matches), cache path
  `plugin-index-v2.json`, default URL v2; no v1 reader or dual-write;
  `LegacyIndexSignatureDomainV1` defined only. Frozen v1 untouched; espeak
  catalog entry with `assets: []` accepted by both Go and Python validators.
- Unsigned catalog downloads refused unless `--allow-unsigned`, and execute
  refuses download without valid `AssetTrust` (`asset_ops.go` ~1190-1205).
- Configedit seeds: `OpSeedKey` only on file creation / key absent, never
  overwrite; no license gates (metadata validated only).
- Host requirement selection is fail-closed, deterministic (oldest
  compatible, stable order), with typed diagnostics; `select.go` sorted
  deterministically.
- Crash recovery `recovery.go`/`remove.go`/`asset_ledger.go`: forward and
  rollback ordering, divergence checks, marker/digest inspection sound.
- Root refusal: `checkEUID` (`plugin.go:487-495`, `paths.go:199-205`)
  precedes verb dispatch; exit codes map through `configedit` (0/1/2/3/5)
  and reload exit propagated.
- CLI output sanitized: `c.printf`/`c.eprintf` sanitize string args
  (`plugin.go:362-376`), so no terminal escape injection (retracted earlier
  observation).
- Non-interactive safety: asset install requires ids/`--all`/`--all-of-kind`,
  prompt unless `--yes`, `--dry-run` never prompts; remove/purge requires
  explicit ids or `--yes`/`--force`.
- Hard invariant: `go list -deps -f '{{if .CgoFiles}}{{.ImportPath}}{{end}}'
  ./cmd/voicegod` lists only stdlib `runtime/cgo`, `net`, `os/user`; no TTS
  library; `voicego-engine-piper/engine.go` change is in the engine binary.
- No legacy model reader/flags remain; `model_assets*`/`model_install*`
  deleted; ledger path `$XDG_STATE_HOME/voicego/assets/<engine>.json`.

## Schema-2 integration gap — judgment

Facts:
- `cmd/voicego-engine-piper/build_bundle.py:28-29` still emits
  `manifest.json` with `MANIFEST_SCHEMA_VERSION = 1`; `engine.go:23` version
  `1.1.0`. The published piper catalog archive is assembled schema 2 from
  this snapshot by `build_plugin_catalog.py` (`plugin_catalog_metadata.py`).
- `cmd/voicego-engine-{piper,newfon,espeak,rhvoice}/install-linux.sh` all
  check schema 1 and reject schema 2 (`install-linux.sh:272-273`;
  `install_contract_test.sh:552` asserts rejection). The piper installer
  writes runtime config directly and manages model trees outside
  configedit/seeds/ledger.

Judgment: acceptable as a documented Phase 1 caveat, not a Phase 1 blocker.
Phase 1 exit criteria require the piper lifecycle through the new
`plugin asset` CLI on the schema-2 catalog bundle, and the new CLI reaches
piper assets through `plugin install piper` (schema-2 bundle) and
`plugin asset ...` (given F3 fixed). However, this must be tracked:
- legacy schema-1 piper 1.1.0 installs are currently broken in the new CLI
  (F3);
- legacy `install-linux.sh` paths bypass configedit/seeds/ledger and can
  conflict with managed asset trees (unmanaged trees are left alone by
  design, but config writes are outside the transaction);
- there is no test that installs the schema-2 catalog piper bundle via the
  new flow.
Recommend ADR note and follow-up: either teach `build_bundle.py` to emit
schema 2 or make the legacy piper installer reject/redirect to the new
installer with a clear message.

## Test coverage and gaps

Verified passing:
- `env -u GOROOT -u GOTOOLCHAIN GOPATH=/www/voicego/.toolchain/gopath
  GOCACHE=/www/voicego/.toolchain/gocache /usr/bin/go test ./internal/hostcompat
  ./internal/plugin ./internal/configedit` — hostcompat/configedit OK (plugin
  needs XDG isolation).
- `scripts/with_test_tmp.sh /usr/bin/go test -count=1 ./internal/pluginmgr`
  — OK 21.5s.
- `scripts/with_test_tmp.sh /usr/bin/go test -count=1 ./internal/plugin
  ./cmd/voicego` — OK 16.4s / 3.6s.
- `python3 -I scripts/test_plugin_catalog_schema.py` — 12 tests OK.
- Memory before tests: 19 GB available, PSI avg10 0.14.

Gaps:
- No fixture with symlinked `libstdc++.so.6` (F1 would be caught).
- No test installing legacy schema-1 piper with v2 catalog, nor
  `requires_plugin` filtering / multi-version descriptors (F3).
- No test for catalog layout pin weakening manifest constraints (F4).
- No CLI assertion on chosen vs rejected output (F5).
- Seeded-guard tests inject `Seeded` instead of update -> remove (F2).
- Python tests lack an end-to-end archive build/sign/verify publish test and
  Go/Python differential fixtures.
- No test covering the schema-2 catalog bundle through the new CLI install
  path.

## Re-check (2026-12-23, after fixes)

Verdict: PASS; F1-F5 fixed, no regression found.

- F1: `probe.go:328-374` resolves trusted system candidates via
  `EvalSymlinks` + root-escape check, then `openELFResolved` opens with
  `O_NOFOLLOW` and reads bounded data from the same fd; direct
  `ProbeGLIBCXXFile` still rejects symlinks. Test
  `TestProbeGLIBCXXFollowsTrustedCandidateSymlink` covers both paths.
- F2: ledger rebuild preserves `old.Seeded` for surviving same-kind entries
  (`asset_ops.go:1371`), update/reinstall still never re-apply; dead
  `filterBindingSeeds` removed. `TestAssetUpdatePreservesSeededGuardForRemoveAndPurge`
  covers update -> remove/purge conflict and forced purge leaving config
  byte-identical.
- F3: `applicableAssetDescriptors` (`catalog_v2.go:602-631`) filters by
  schema, `requires_plugin`, `min_voicego`; schema-1 yields empty success,
  schema-2 requires >=1 applicable match; Python
  `validate_plugin_assets_against_manifest`/`_descriptor_applicable`
  implements the same rule (host-version check included when supplied).
  `hasRecommendedInstallAssets` filters via the same helper. Go tests
  `TestCatalogV2DescriptorManifestCrossValidation`,
  `TestSchema1InstallIgnoresV2CatalogAssetDescriptors`,
  `TestSchema2CatalogFiltersMultiVersionAndNewerHostDescriptors` and Python
  tests `test_schema1_assetless_manifests`,
  `test_multi_version_descriptors_select_matching_version` pass.
- F4: `validateLayoutPinRefinement` (`catalog_v2.go:684-716`) and Python
  `_validate_layout_pin` both require same validator, no dropped required
  patterns, and unchanged forbidden set; `effectiveLayout` uses the same
  refinement before applying required patterns. Tests on both sides.
- F5: `plugin.go:1464` skips `rej.Selected`; tests assert chosen variant is
  not printed as rejected in list/install/info output.
- Nits: `--refresh-assets` removed from install/remove, present only on
  update; unused `AssetSeeded`/`AssetConfigBackup` removed; lock/purge/id-key
  nits acknowledged as deferred.

Commands: `scripts/with_test_tmp.sh go test -count=1
./internal/hostcompat ./internal/pluginmgr ./cmd/voicego` rc=0 (0.004s,
22.440s, 3.594s); `python3 -I scripts/test_plugin_catalog_schema.py` 16
tests OK.

Minor observations (non-blocking): Go accepts a JSON `"required": null` /
`"forbidden": null` pin where Python rejects it (falls back to manifest
lists, no weakening); `ProbeWithOptions` without `Root` uses root `"."`, so a
symlinked candidate outside cwd would be rejected, test-only API; schema-2
installs whose catalog later has no descriptor covering the installed plugin
version still fail asset commands by design (fail-closed).
