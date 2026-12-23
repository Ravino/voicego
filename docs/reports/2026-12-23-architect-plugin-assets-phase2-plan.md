# ADR-0019 Phase 2 plan — data assets, extensions and Phase 3/4 handoff

Date: 2026-12-23
Author: architect
Status: implementation plan (no code changes in this task)

Scope: concrete plan for ADR-0019 Phase 2 data assets (RHVoice language/voice
data and classic eSpeak data), the generic Go/Python contract changes they
require, Phase 3 bundled-library feasibility and order, and Phase 4 alignment
with the lock/watch/publish work in progress. References in this report use
`path:line` for the current worktree.

## 1. Decisions and defaults

These choices follow the owner defaults already recorded in ADR-0019 (licence
metadata only and no licence gate, no backward-compatibility layer, frozen
schema-1 catalog/index untouched, no auto-publish, `voicegod` links no TTS
library, allowlisted validators, no engine-name conditionals in the generic Go
contract):

1. **RHVoice data assets:** two data kinds, `language` and `voice`, both bound
   to the `rhvoice_data` requirement and the single `data_path` runtime key,
   with `root: engine_data` and `path_policy: relative`.
   - Language install paths: `languages/<Lang>` (upstream directory name, e.g.
     `languages/Russian`).
   - Voice install paths: `voices/<slug>` (upstream directory slug, e.g.
     `voices/irina`); the catalog descriptor's `voice` field carries the exact
     case-sensitive profile name from `voice.info` (e.g. `Irina`), used in
     seeds and requests.
   - Initial curated catalog scope: Russian language data plus the 18 Russian
     voices present in the reference package. Other languages use the same
     contract later without schema changes.
   - Recommended assets: `rhvoice-lang-ru` and `rhvoice-voice-irina` only
     (one-command working install, ~26 MiB compressed payload before archive
     measurement); all other voices are listed but not recommended.
2. **Owner of classic eSpeak data:** the catalog-delivered classic eSpeak
   plugin (`voicego-engine-espeak`, `engine=espeak`) owns the classic
   `espeak-data` asset (1.48 layout). The core `voicego-engine-espeak-ng`
   remains schema-1/system-package based in Phase 2 and must not publish or
   consume classic `espeak-data`; `espeak-ng-data` is a distinct 25 MiB format
   and is deferred until core espeak-ng moves to schema 2. The current
   untracked `plugins/upstreams.lock.json` entry named `espeak-ng-data` says
   classic data is not pinned separately and must be corrected (see §5).
3. **Structured validators remain allowlisted:** extend `rhvoice_data` and
   `espeak_data` semantics in generic Go code; do not add engine-name checks or
   new validators for Phase 2. Manifest/Python remain engine-aware only where
   they already generate engine metadata.
4. **Seed defaults for RHVoice voices:** add `install_options.initial_default`
   (boolean, default `true` for the RHVoice `voice` kind and `false` for the
   existing Piper `model` kind). With `initial_default=true`, a voice seeds
   `default_voice <- asset.voice` and `default_language <- asset.language`
   only when the keys are absent and only for the first selected asset in
   deterministic action order. `language` has no seeds. `data_path` is seeded
   by the generic binding-root rule. Existing Piper defaults stay unchanged.
5. **RHVoice template values:** the RHVoice engine config schema/parser needs
   no new runtime fields; `data_path`, `default_voice` and `default_language`
   are already optional (`cmd/voicego-engine-rhvoice/config.go`,
   `rhvoice.example.toml`). The distributed template must comment out/remove
   the active values for those keys so absent-key seeds can fire (§3.3).
6. **Classic eSpeak template value:** comment out/remove the active
   `voice_data_path = ""` line in the template (and the equivalent in
   `build_espeak_plugin_bundle.py` config schema text where appropriate) so
   the binding seed can write the catalog root; engine behaviour with an
   absent/empty key is unchanged (uses libespeak's compiled-in default).
7. **No runtime code changes for engine config fields:** no RHVoice/espeak
   engine parser logic changes are needed for Phase 2 beyond template/tests and
   optional actionable init diagnostics; all new contract enforcement lives in
   `internal/pluginmgr`/`internal/configedit` and catalog metadata scripts.
8. **Asset updates never seed:** `asset update`, `plugin update
   --refresh-assets` and rollback do not apply seeds; new required catalog
   assets introduced by a plugin update must be installed explicitly before or
   alongside the update, and `--refresh-assets` only refreshes already-installed
   assets.

## 2. Current Phase 1 gaps this plan closes

The Phase 1 implementation (commit `a0b352b`) already has manifest/catalog v2,
ledger/transactions, allowlisted validator names, update/remove/verify and
seed evaluation. The gaps relevant to data assets are:

| # | Gap | Evidence | Phase 2 fix |
|---|---|---|---|
| G1 | `rhvoice_data` and `espeak_data` validators check only "at least one regular file" | `internal/pluginmgr/asset_extract.go:537-540`, `:823-825` | Implement structured path + metadata checks, shared between archive validation and tree validation; pass kind/install-path context through `assetLayoutSpec` |
| G2 | Catalog-provided requirements are never satisfied by preflight | `internal/pluginmgr/requirements.go:78-140` checks `bundled`, system library soname and `provided["user"] \|\| provided["system"]`; it ignores `provided["catalog"]` | Add catalog-provider evaluation from planned/installed catalog assets, with binding-root consistency and explicit-config conflict checks |
| G3 | Binding seed is emitted only for `root == requirement` | `internal/pluginmgr/asset_plan.go:237-251` (`bindingNeedsSeed` requires `BindingRootReqs`) | Allow binding seed for `root == engine_data` too when the declared requirement includes `catalog`; require declared requirement for `engine_data` bindings |
| G4 | Fresh plugin install runs preflight and conformance before catalog assets exist | `install.go:666` (`PreflightRequirementsWithOptions`), `:675` (`checkConformance`), assets installed later at `:370-405`; RHVoice init fails on empty catalogue (`cmd/voicego-engine-rhvoice/engine.go:180-195`) | Pre-stage selected assets into a private temp root, evaluate preflight/conformance against a derived temp config pointing at the staged root, then commit plugin and perform normal asset install; no double download |
| G5 | Templates contain active keys (`data_path`, `default_voice`, `default_language`, `voice_data_path`) that make absent-key seeds skip as `key_present` | `rhvoice.example.toml:26,37,40`, `espeak.example.toml:43`; seed check `asset_plan.go:256-263,607-620`; configedit `applySeedKey` `internal/configedit/plan.go:936-990` | Comment out/remove those active template entries so new installs are seeded on demand; document existing explicit config values win and are never overwritten |
| G6 | Removal seed-conflict check only catches seeded values that are equal to or inside the removed target; a binding seed points to the parent root, and asset seeds can be non-path values (e.g. `default_voice="Irina"`) | `asset_ops.go:690-706`; `asset_plan.go:532-620` | Treat seeded values that are ancestors of the removed target as conflicts; also match manifest seed rules against recorded options/current config; require `--force` and emit warnings when removing the last provider of a catalog-backed binding requirement |
| G7 | Manifest validation does not require a declared requirement for `root == engine_data`; a binding could become un-preflightable | `internal/pluginmgr/manifest_assets.go:185-240` | Require `binding.requirement` to name a declared runtime requirement, and for both roots require `req.ConfigKey == runtime_key` when the requirement is catalog-backed; update the generic fixture test (`asset_generic_test.go`, `genericAssetsManifest`) |
| G8 | ESPeak classic bundle output is schema 1 and catalog plugin-level assets are empty | `scripts/build_espeak_plugin_bundle.py:216-219,508-535`; `scripts/build_plugin_catalog.py:485-497` | Emit schema-2 manifest (`runtime_config`, `assets`) and populate plugin-level `espeak-data` descriptor/artifacts; keep legacy input reading only as an internal build input, not a published format |
| G9 | Python catalog metadata has schema-2 asset kinds only for `piper`, and `build_plugin_catalog.py` only stages one bundle archive per engine | `scripts/plugin_catalog_metadata.py:412-413,506-556,599-660`; `scripts/build_plugin_catalog.py:464-500` | Add RHVoice kinds/descriptors, eSpeak kinds/descriptor, catalog-hosted data archives staging and publishing with SHA/size checks |
| G10 | `build_espeak_plugin_bundle.py` config schema duplicates engine metadata; catalog data archive URLs are not parameterised for mirrored artifacts | `scripts/build_espeak_plugin_bundle.py:64-73`; `plugin_catalog_metadata.py` static Piper descriptors | Centralise eSpeak schema-2 metadata in `plugin_catalog_metadata.py` (or a shared helper imported by both builders), generate catalog-hosted artifact URLs from `--url-base` |
| G11 | Empty config + empty requirement default for classic eSpeak cannot be stat-checked against a portable compiled-in path | `requirements.go:116-141,198-260`; classic espeak `voice_data_path=""` uses libespeak default | For `voice_data`/data requirements with a system provider and no configured path/default, defer to engine built-in fallback and let conformance produce the actionable failure if data is absent |
| G12 | Conformance has no staged-asset config overlay; asset install has no pre-commit config-binding check | `internal/pluginmgr/conformance.go:57`; `install.go:675`; `asset_ops.go:752-810` | Add generic install preparation + staged conformance overlay; run binding/config conflict checks before any commit and on standalone asset installs |

## 3. Phase 2 design

### 3.1 RHVoice assets

#### Manifest and requirement contract

In the RHVoice schema-2 manifest (`runtime_config` replaces `config_schema`;
catalog generator updates `MANIFEST_SCHEMA_VERSIONS["rhvoice"]` from 2),
declare the existing requirements plus the catalog provider:

- `rhvoice_library` stays a `library` requirement, `provided_by: ["system"]`,
  `soname: "libRHVoice.so.5"`, optional `false`, with existing Debian/Arch/
  Fedora `system_packages` hints. Phase 2 does not bundle native libraries.
- `rhvoice_data` changes to `kind: "voice_data"` (`voice_data` is schema-2
  only; see `internal/pluginmgr/manifest.go:295-299`), `config_key:
  "data_path"`, `default: "/usr/share/RHVoice"`, `optional: false`,
  `provided_by: ["system", "user", "catalog"]`, with package hints retained
  (`rhvoice-russian rhvoice-english` on Debian, equivalent on Arch/Fedora).
- Requirement ordering in metadata should not imply priority; all listed
  providers are valid and the selected/installed catalog path wins only when
  the runtime key is absent or already points to the catalog binding root.

`runtime_config` keeps the current field set (`data_path`, `default_voice`,
`default_language`, `punctuation`, `capitals`) with every key optional; keep
the schema field descriptions but do not use schema defaults that render active
template keys (the template is the source of installed initial values).

Asset kinds:

| Kind | Class | Binding | Layout validator | Install path | Install options / seeds |
|---|---|---|---|---|---|
| `language` | `data` | requirement `rhvoice_data`, runtime key `data_path`, root `engine_data`, path policy `relative` | `rhvoice_data`; required patterns e.g. `language.info`, `phonemes.xml`, `labelling.xml`, `phrasing.dt`, `pitch-mod.dt`, `*.fst`; forbidden `voice.info`, `voice.params`, `16000/`, `24000/` | `languages/<Lang>` | none |
| `voice` | `data` | same | `rhvoice_data`; required patterns `voice.info`, `voice.params`, at least one `16000/` or `24000/` sample dir with files; forbidden `language.info`, `*.fst` at root | `voices/<slug>` | `initial_default` bool default `true`; seeds `default_voice <- asset.voice` and `default_language <- asset.language`, both `only_if_option: "initial_default"` |

`voice` descriptors declare `requires: ["rhvoice-lang-ru"]` for the Russian
set; `language` has empty `requires`. `conflicts` and `replaces` are empty.
Catalog descriptors carry mandatory metadata already enforced for catalog
assets (`display_name`, `description`, `language`, `voice`, `license`,
`license_url`, `license_class`, `source_url`, `source_revision`,
`build_recipe`, `install_path`, `artifacts`; see
`scripts/plugin_catalog_common.py:1241-1250,1417-1440`):

- `rhvoice-lang-ru`: id `rhvoice-lang-ru`, kind `language`, `asset_version:
  "1.0.0"`, `requires_plugin` against the new schema-2 RHVoice plugin version
  range (e.g. `>=1.1.0 <2.0.0` matching the release version chosen at build
  time; the generic validator already checks range overlap with released
  versions at `plugin_catalog_common.py:1577-1580`), `min_voicego` from
  `MIN_VOICEGO`, `language: "ru"`, tags `["data","language","rhvoice","ru"]`,
  `recommended: true`, `install_path: "languages/Russian"`.
- `rhvoice-voice-<slug>`: id e.g. `rhvoice-voice-irina`, kind `voice`,
  `asset_version: "1.0.0"`, `language: "ru"`, `voice: "Irina"` (exact
  `voice.info` name), `install_path: "voices/irina"`, `requires:
  ["rhvoice-lang-ru"]`. `recommended: true` for `irina` only; other Russian
  voices `false`.
- Each data artifact: `variant: "data"`, `os: "any"`, `arch: "any"`,
  `format: "tar.gz"`, `host_requirements: {"os":"any","arch":"any"}` (ADR §2.5
  requires inert data artifacts to carry the any/any declaration), URL to the
  mirrored archive on the catalog release, verified SHA-256 and size.
- `source_url`: `https://github.com/RHVoice/RHVoice/releases/tag/1.18.5`;
  `source_revision: "1.18.5"`; `build_recipe: "rhvoice-data-build-v1"` (new
  recipe id; keep `rhvoice-source-build-v1` for native library builds if the
  lock separates them). Per-asset licence data is recorded from the pinned
  upstream voice/language metadata; where an individual voice/licence cannot
  be verified, record `license_class: "unknown"` with a `license_url` pointing
  at the upstream voice/page or Debian copyright file. Do not invent SPDX
  identifiers. Known example: Irina is upstream RHVoice voice metadata with
  `CC-BY-NC-ND-4.0` (`nonfree`), and must still be selectable/recommended
  under the owner's metadata-only policy. Language-data and remaining voice
  licence values must be filled by the data-packaging task from the pinned
  source/package files and reviewed; unverified entries stay `unknown`.

IDs and install paths are engine-specific catalog metadata, not generic Go
conditionals. The generic validator learns kind names only as data passed from
the manifest/catalog descriptor (`assetLayoutSpec.Kind`, `InstallPath`).

#### Layout validator `rhvoice_data`

Implement one shared semantic rule set in `asset_extract.go`, split into an
entry-only pass (archive pre-check) and a tree pass (post-extraction and
`verify`):

- Add internal context to `assetLayoutSpec`:
  ```go
  type assetLayoutSpec struct {
      Validator    string
      Kind         string // manifest asset kind id (e.g. "language", "voice")
      InstallPath  string // catalog descriptor relative install_path
      Required     []string
      Forbidden    []string
  }
  ```
  Populate it from `effectiveLayout` (`asset_plan.go:470-485`) and from
  `VerifyAssets` using the ledger/manifest kind + install path. Do not change
  the catalog/manifest JSON; this is an internal validation context. Generic
  fixture tests that pass only `Validator` keep working as before.
- `rhvoice_data` requires `Kind` to be `language` or `voice` (fail closed for
  unknown/missing context), then:
  - `language`: install path must be `languages/<Lang>` with exactly two safe
    POSIX components and `<Lang>` matching `language.info` `name=`; require
    regular `language.info`, `phonemes.xml`, `labelling.xml`, `phrasing.dt`,
    `pitch-mod.dt` and at least one top-level `*.fst`; parse `language.info`
    key/value lines (no duplicate keys, `name` and integer `format` present);
    reject `voice.info`, `voice.params`, `16000/voice.data`, `24000/voice.data`
    at root (and any root `16000/`/`24000/` dirs).
  - `voice`: install path must be `voices/<slug>` with slug pattern
    `^[a-z0-9][a-z0-9._-]*$`; require regular `voice.info`, `voice.params` and
    at least one sample-rate directory (`16000/` or `24000/`) containing
    `voice.data`; parse `voice.info` key/value lines (`name`, `language`,
    `format` present; `format` integer); require
    `strings.ToLower(name) == slug` (verified against all 18 host profiles;
    e.g. `irina` ↔ `Irina`, `evgeniy-rus` ↔ `Evgeniy-Rus`); reject
    `language.info`, `phonemes.xml`, and root `*.fst` files.
  - Existing extraction guarantees already reject symlinks, special files and
    archive bombs (`asset_extract.go` limits); keep those checks and keep
    archive early validation path-only where file contents are not yet
    available, with the full content checks in the tree validator.
- The validator must not hardcode engine names or asset ids; it only uses
  validator name (`rhvoice_data` is allowlisted in `manifest_assets.go:34` and
  `plugin_catalog_common.py:62`) plus context passed by the generic planner.
- Cross-asset consistency (voice's `voice.info language` belongs to its
  required language asset) is enforced by the packaging metadata test/build
  recipe, not by the single-tree Go validator.

#### RHVoice template/runtime/engine changes

- `cmd/voicego-engine-rhvoice/rhvoice.example.toml`: comment out the active
  `data_path`, `default_voice`, and `default_language` assignments (keep the
  explanatory comments). The existing comment already says an empty/absent file
  is a working engine on RHVoice's built-in location. This makes new installs
  seed `data_path` and (when `initial_default=true`) `default_voice` /
  `default_language`; `punctuation`/`capitals` remain active defaults.
- No `cmd/voicego-engine-rhvoice/*.go` config/API change is required:
  `config.go` already accepts empty strings, `backend_real.go:111-120` passes
  NULL for empty `data_path` (compiled-in default), and
  `engine.go:201` skips default-voice validation when the key is empty.
  `engine.go:194` fails on an empty voice catalogue; staged conformance must
  provide the selected language+voice trees before this can pass.
- Add a template test asserting that parsing the template yields empty
  `DataPath`, `DefaultVoice`, `DefaultLanguage` (or matches the documented
  absent-key state) and that comments remain valid TOML. Keep
  `config_test.go` expectations for an empty file.
- Optional, non-contract diagnostic improvement: when RHVoice init fails with
  an empty catalogue/missing data, include hints about `rhvoice-russian`/
  `rhvoice-english`, `voicego plugin asset install rhvoice`, and
  `voicego plugin asset list`; this is engine-local UX, not generic
  validation. Do not rely on it for correctness.
- The default `initial_default=true` means `plugin install rhvoice` selecting
  recommended `rhvoice-lang-ru` + `rhvoice-voice-irina` seeds `default_voice =
  "Irina"` and `default_language = "ru"`. Installing language + another voice
  first seeds that voice; later additions skip because the key exists. If a
  user already has explicit keys, both seeds report `key_present` and never
  overwrite. Multiple selected voices are ordered deterministically by the
  existing action order; first writer wins (`asset_ops.go:1260-1290`).

#### System RHVoice fallback and preflight matrix

Reference host packages (Debian) install `/usr/share/RHVoice` with shared
language data and voice directories; the host reference measured 18 Russian
voices, language dir 5.3 MiB, voices 8.2–24 MiB each (total ~285 MiB by `du`;
prior report used ~271 MiB for a subset/du rounding; archive sizes are
recorded after deterministic packaging). System packages remain a valid
fallback and are checked through the existing `provided_by` path when
`data_path` is absent/defaulted or explicitly configured:

| Current config `data_path` | System `/usr/share/RHVoice` | Selected catalog assets | Preflight/conformance result |
|---|---|---|---|
| absent | present | none (`--no-assets` or no recommended selection) | System path passes; template has no active key; engine uses compiled default / system data |
| absent | absent | recommended language+voice | Catalog provider satisfies preflight; staged overlay conformance uses staged root; install seeds `data_path=<engine_data>` and voice defaults; succeeds |
| absent | present | recommended language+voice | Catalog selected wins after install; preflight passes; staged conformance uses staged root; seed writes `<engine_data>`; system data remains an unused fallback |
| absent | absent | none (`--no-assets`) | Fail before commit with exit validation and hint: install system packages or omit `--no-assets` / select assets |
| explicit path equal to computed engine-data root | any | catalog | Binding consistent; catalog path used |
| explicit path other existing path | present | none | User provider path exists; no seed; engine uses explicit path |
| explicit path other existing path | any | catalog | Fail before commit: catalog assets bind `data_path` to `<engine_data>`, but config explicitly sets another path; instruct user to unset/point the key to `<engine_data>` or use `--no-assets` (no silent unused install) |
| explicit path missing | any | catalog | Fail for the same binding conflict/missing path; never overwrite user config |
| absent | absent | language only | Staged conformance fails RHVoice empty-voice-catalogue (exit operational/validation) and plugin/asset transaction rolls back; message should name missing voice asset; recommended pair avoids this |

For a fresh `--no-assets` install without system data, preflight must fail
before plugin commit; conformance is not allowed to be the only diagnostic for
this case. For classic eSpeak, the analogous empty-config/empty-default case is
satisfied by the engine's compiled-in default only when `system` is an allowed
provider; conformance is the authoritative check for that platform-dependent
path (G11). Explicit missing paths still fail early.

When a catalog asset has been installed and seeded, the config key points at
the engine-data root; removal never edits config (see §3.4).

#### RHVoice packaging procedure and upstream facts

Upstream `RHVoice/RHVoice` tag `1.18.5` (`https://github.com/RHVoice/RHVoice/
releases/tag/1.18.5`) publishes only source archives and `fdroid.txt`; no
Linux binaries or voice packages are published there. We must package and
mirror the data ourselves. Exact upstream checksums are not present in this
repo; the lock/watch task must capture the source archive URL and SHA-256
before publishing (do not invent digests).

Recipe `rhvoice-data-build-v1` (new deterministic data build, run in a pinned
Debian 11 baseline container; never copy the host `/usr/share/RHVoice` as an
artifact source):

1. Check out pinned `RHVoice/RHVoice` at `1.18.5` plus whatever pinned
   language/voice source component(s) the upstream build system requires for
   Russian (record every source revision/digest, including Debian source
   package metadata if used as the voice source). Verify source digests.
2. Build/install into a clean `DESTDIR` using the upstream 1.18.5 build system
   (do not install native libraries into the catalog data artifacts; those
   are Phase 3). The output layout must contain `languages/Russian/` and
   `voices/<slug>/` directories with only their payload files.
3. Validate each directory using the same rules as the Go `rhvoice_data`
   validator and cross-check `voice.info` `language=Russian` against the
   language payload; verify all 18 expected voice profiles and record their
   exact `voice.info` `name`, `language`, `format`, sizes and file counts.
4. For each asset, create a deterministic `tar.gz` whose root is the payload
   contents (or a single top-level wrapper directory, which the host unwraps),
   with sorted entries, normalized owner/group/mtime/uid/gid, no symlinks or
   special files, and `gzip -n`. Record SHA-256 and byte size in the build
   manifest/`plugins/upstreams.lock.json` expected artifacts. Use catalog
   archive names such as `rhvoice-lang-ru-1.0.0.tar.gz` and
   `rhvoice-voice-irina-1.0.0.tar.gz` (engine-prefixed, versioned; published
   under `--url-base` on the catalog release and never overwritten in place).
5. Extract per-asset licence/provenance metadata from the pinned upstream
   voice/language files (and Debian copyright only as a display source), and
   populate descriptor fields. Reference measured host payload sizes (used
   only as a sanity bound, not as checksums): language Russian 5.3 MiB
   (26 files); Irina ~21 MiB; Russian voice directories total ~285 MiB;
   individual voices ~8.2–24 MiB. Expected compressed archives should be on
   the same order; exact sizes are recorded by the build.
6. Verify the generated archive with the Go extractor/validator in a unit or
   offline integration test; attach results before any catalog publish. No
   auto-publish; RHVoice voice distribution (including non-free/CC-BY-NC-ND
   metadata) is recorded and displayed, with legal/owner confirmation noted
   as an open question in §7.

### 3.2 Classic eSpeak `espeak-data` asset

#### Ownership and non-duplication

- Classic `espeak` plugin (`engine=espeak`, catalog-delivered via
  `build_espeak_plugin_bundle.py` and built by `build_plugin_catalog.py`) owns
  this asset. Classic `espeak_Initialize(AUDIO_OUTPUT_RETRIEVAL, ..., path, 0)`
  appends `"espeak-data"` to a non-empty path; therefore the runtime key is
  the **parent** directory and the asset install path is `espeak-data` under
  the engine-data root:
  - requirement id `espeak_data`, kind `voice_data`, `config_key:
    "voice_data_path"`, `provided_by: ["system","user","catalog"]`,
    `optional: false`, no non-empty default (absent/empty delegates to
    libespeak's compiled-in default; platform-dependent and verified by
    conformance);
  - kind `data` (display `{"singular":"data pack","plural":"data packs"}`),
    class `data`, binding `{requirement:"espeak_data", runtime_key:
    "voice_data_path", root:"engine_data", path_policy:"component"}`;
  - layout validator `espeak_data`, required patterns such as `phondata`,
    `phonindex`, `phontab`, `phondata-manifest`, `intonations`, `*_dict`,
    `voices/`; forbidden symlinks/special files (already generic) and wrapper
    `espeak-ng-data/`; no install options/seeds.
  - `install_path` is `espeak-data`; `AssetInstallTarget(engine_data_root,
    "espeak-data")` yields `<engine_data>/espeak-data`. The binding seed
    writes `voice_data_path = <engine_data>` (the parent), which classic
    `espeak_Initialize` turns into `<engine_data>/espeak-data`.
- Core `voicego-engine-espeak-ng` keeps its existing schema-1 manifest
  (`packaging/metadata/espeak-ng/plugin.json`) and system requirement
  `libespeak-ng` with `libespeak-ng1 espeak-ng-data` hints. Do not point it at
  classic `espeak-data`, and do not add classic data to an espeak-ng catalog
  plugin. `espeak-ng-data` is 25 MiB on the reference host and uses
  `espeak_ng_InitializePath(data_dir)` directly (not parent-of-data), so
  adding it later requires its own schema-2 core plugin/data asset and is out
  of Phase 2.

#### Validator `espeak_data`

Add structure checks in both archive and tree paths (shared helper as for
RHVoice), passing `Kind`/`InstallPath` context:

- Require `Kind == "data"` and `InstallPath == "espeak-data"` (or at least a
  single-component safe install path ending in `espeak-data`; use kind
  binding policy).
- Require regular files at tree root: `phondata`, `phonindex`, `phontab`,
  `phondata-manifest`, `intonations`, and at least one top-level `*_dict`
  file; require a `voices/` directory containing at least one regular file or
  subdirectory with regular files (classic data has root voice definitions and
  language subdirs); reject `espeak-ng-data/` at root. Do not rely solely on
  this structural check to distinguish classic from espeak-ng builds; the
  packaging recipe pins classic 1.48.04 and conformance (`ListVoices`) catches
  format mismatch. Keep validator engine-name-free: it knows only the
  allowlisted validator name and declared kind/install path.

#### Manifest, bundle script and runtime config changes

- `scripts/build_espeak_plugin_bundle.py`:
  - Keep reading its legacy input manifest schema 1 as an internal build input
    if needed, but emit **schema 2** output at line 508 with `schema_version:
    2`, `runtime_config` (same field array shape as current
    `config_schema`; clone from central metadata), `assets` kinds section
    containing the classic `data` kind, and `runtime.requirements` carrying
    both `libespeak` (system soname `libespeak.so.1`, package hint
    `libespeak1` or retain data hint on data requirement) and `espeak_data`
    (catalog/user/system, config key `voice_data_path`). The manifest's
    `files` still lists binary + template only; data is a separate catalog
    asset, not embedded in the plugin bundle.
  - Update `espeak.example.toml` generation/packaging so `voice_data_path`
    is absent/commented (G5); update `config_schema` descriptions to mention
    the parent-directory semantics and seed ownership.
  - `--catalog-out` currently wraps a schema-1 plugin bundle into a catalog
    version with an artifact only (`:578`); either remove this duplicate path
    or make it call the shared catalog builder so it emits the same schema-2
    plugin-level `assets` descriptor and version artifact; single source of
    truth is preferred.
- `scripts/build_plugin_catalog.py`:
  - Extend the espeak branch (`:485-497`) to populate plugin-level `assets`
    from `PLUGIN_ASSETS["espeak"]` and validate against schema-2 manifest;
    remove `catalog_plugin` engine-name gating or share `catalog_plugin`
    metadata generation for espeak.
  - Verify espeak archive manifest is schema 2 before catalog assembly.
- Classic eSpeak metadata:
  - Upstream: classic eSpeak 1.48.04 source (Jonathan Duddington/SourceForge
    eSpeak release series; Debian `espeak` source package is an equivalent
    pinned source candidate). Exact source archive URL and SHA-256 are **not**
    recorded in this repo; the lock/watch task must pick one authoritative
    source, pin the URL/ref/digest, and record expected artifact URL/SHA/size
    before publishing. Do not reuse `espeak-ng-data` or pin espeak-ng as the
    classic source.
  - Licence: classic eSpeak GPL-3.0-or-later for engine/data; any libsonic
    component (if packaged later) is LGPL-2.1-or-later; metadata-only display.
  - Reference host payload: `espeak-data` 3.0 MiB, top-level `*_dict` files,
    `phondata`, `phondata-manifest`, `phonindex`, `phontab`, `intonations`,
    `voices/`; packaging recipe `espeak-classic-data-build-v1` builds from
    pinned classic source in a deterministic baseline container, copies the
    installed classic data tree, validates it, creates deterministic
    `espeak-data-1.0.0.tar.gz`, and records SHA-256/size. `source_url` points
    at the pinned classic upstream release/Debian source page;
    `source_revision` `"1.48.04"`; `build_recipe` above.
- eSpeak system fallback/preflight:
  - Classic plugin keeps `libespeak` system requirement; adding `espeak_data`
    with system/user/catalog providers means existing Debian installs
    (`libespeak1 espeak-data`) still pass when no catalog data is selected
    via the G11 compiled-default deferral (empty `voice_data_path`, no
    non-empty default, `system` provider allowed), and conformance verifies
    actual libespeak data access.
  - Fresh host without system data and without catalog selection fails in
    conformance/preflight with hints to install `espeak-data` system package
    or select `espeak-data` catalog asset; `--no-assets` never downloads data.
  - Explicit `voice_data_path` pointing elsewhere: if catalog data selected,
    same binding conflict rule as RHVoice; if no catalog data selected and
    path exists, user provider path is checked and conformance runs.

### 3.3 Generic Go planner/preflight/install changes

No engine-name conditionals are permitted in `internal/pluginmgr`; all changes
below are driven by manifest/catalog metadata:

1. **Manifest validation (`manifest_assets.go`)**
   - Require every asset kind's `binding.requirement` to be declared; for
     `root == engine_data`, require a declared requirement with `config_key ==
     runtime_key` (update generic fixture manifests and tests accordingly).
   - Verify `voice_data` requirement is schema-2 only (already in
     `manifest.go:295-299`), allow catalog provider only schema 2 (already in
     Python common; ensure Go mirror), and keep validators allowlisted
     (`manifest_assets.go:34-35`).
   - Validate seed rules reference runtime config keys and `only_if_option`
     names exist (existing Phase 1 validation; ensure `default` true/false
     option schema accepted for RHVoice kind).
2. **Binding root and seeds (`asset_plan.go`)**
   - Extend `bindingNeedsSeed` (`:237`) to accept both supported roots
     (`requirement`, `engine_data`) when the declared requirement includes
     `catalog`.
   - Keep seed evaluation order deterministic: action order, asset seeds before
     binding seed (or stable tag order), first writer wins across duplicate
     runtime keys; skipped seeds report `key_present` with reason.
   - Add helper for binding/config consistency: compute final root via
     `assetRoot(k)`/`AssetInstallTarget`; resolve current config raw value;
     if present and not equal to final root for selected catalog assets,
     return a typed validation error naming runtime key, config value, and
     binding root. For root=`requirement`, preserve existing behavior;
     `engine_data` uses `configedit.Paths.EngineDataDir`.
   - Ensure `includeBinding` is true on initial install and false on
     update/remove/reinstall/refresh (current calls: `asset_ops.go:493-500`
     and `asset_plan.go:540`; verify `runAssetRefreshLocked` passes
     `NoSeeds`/no binding).
3. **Preflight (`requirements.go` + new install-prep types)**
   - Extend `PreflightOptions` with generic catalog-provider state:
     ```go
     type PreflightCatalogProvider struct {
         Requirement string
         Root        string // resolved catalog target root (engine_data or requirement root)
         AssetIDs    []string
         Staged      bool
     }
     type PreflightOptions struct {
         StagedModelPaths   []string
         CatalogProviders   map[string]PreflightCatalogProvider
         // existing fields preserved
     }
     ```
   - `checkRequirement` (`:78-140`):
     - If requirement has `catalog` provider and catalog provider state exists:
       validate all contributing assets agree on root; if config key is present
       and expands to a different path, fail conflict; if config key is absent,
       satisfy the requirement when the staged root exists (for plugin install)
       or the final root/ledger asset is present (for already-installed/asset
       operations). For `engine_data` root, the staged root is the temp staged
       parent; for `requirement` root, use the requirement root.
     - Otherwise perform existing `bundled`, library soname, and
       `user`/`system` path checks. For requirement kind `voice_data` (or
       `data_dir` when no path/config/default is present) with `system` in
       providers and no configured/default path, treat as provisionally
       satisfied and rely on conformance for compiled-in fallback (G11);
       explicit paths still stat and fail early.
     - Include catalog provider availability for already-installed ledger
       assets during `plugin update` preflight (`update.go` preflight call), so
       installed catalog data satisfies a new plugin manifest requirement.
   - `provided["catalog"]` is never satisfied by a catalog descriptor alone:
     only selected/installed healthy assets bound to that requirement count.
4. **Conformance and install sequencing (`install.go`, `conformance.go`)**
   - Add a prepare phase invoked by `Manager.Install` after
     `resolveInstallBundle` and before `installLocked` (non-dry-run):
     - Resolve the same asset selection block currently in `install.go:370-405`
       (explicit selection else `RecommendedOnly`; preserve
       `hasRecommendedInstallAssets`). Validate selection/requires with generic
       catalog helpers before any write; if an explicit voice lacks its
       required language, fail with an actionable selection error before
       plugin commit.
     - For each selected asset, resolve artifact via oldest-compatible
       selection (`selectArtifact`), check hostcompat, fetch into SHA cache,
       extract into private staging dirs with layout validator context, and
       record staged tree/digests. On any failure clean staging and return
       before any plugin/config/journal mutation.
     - Build binding provider map and seed overlay. Derive a temp conformance
       config from the template/current config applying only absent-key seeds
       (binding seed points to the staged root; asset seeds use the same
       first-writer order). Run config binding conflict checks; explicit config
       values are never overridden.
     - Pass staged providers to `PreflightRequirementsWithOptions` and the
       derived config to `checkConformance` (`install.go:666-675`). For
       `--no-assets`/no selected catalog assets, use existing preflight and
       conformance config with no staged overlay.
   - After plugin commit, install selected assets using the cache (no second
     download); normal asset transaction validates extraction and applies
     final seeds. If final asset install fails, reuse
     `rollbackPluginAfterAssetFailure` (`install.go:889`) and ensure config
     template/seed rollback remains consistent with existing journal rules.
   - Dry-run: preview asset selection/actions without downloading artifacts;
     report preflight provider expectations and mark conformance deferred
     (`staged conformance requires selected catalog data`). No cache, staging,
     config, journal or ledger mutation.
   - Standalone `plugin asset install` (plugin already installed): run
     preflight with installed ledger + selected providers and binding/config
     conflict checks before staging; after commit rely on existing reload
     result. Do not mutate config except initial absent-key seed.
   - `conformance.go` overlay helper must be generic: it takes runtime config
     key/value overlay (from seeded views) and writes a temp config, no engine
     names.
5. **Asset commands (`asset_ops.go`, `update.go`)**
   - `ListAssets`/`Info`: display new kinds, licence fields, artifacts,
     install options and seed outcomes using existing view code; no special
     casing.
   - `VerifyAssets`: pass kind/install-path context into
     `ValidateAssetTreeLayout`; check structured validators, tree/marker
     digest, ledger binding root; add non-fatal warning when current runtime
     config explicitly points away from the catalog binding root (asset tree
     valid but engine would not use it).
   - `UpdateAssets`: retain no-seed behavior (current `evaluateSeeds` only
     called on install, `asset_ops.go:493-500`); validate new descriptor's
     artifact/layout with kind context and that its `requires` remain installed
     healthy or selected; never mutate runtime config; clear no ledger seed
     history. `runAssetRefreshLocked` (`update.go:76-130`) keeps
     `NoSeeds: true` for reinstall-with-options and calls update for existing
     assets; new catalog assets are not auto-installed by refresh.
   - `RemoveAssets`:
     - Keep dependent refusal with `--cascade`.
     - Extend seed conflict detection (`asset_ops.go:691-706`) so a seeded
       value that is an ancestor of the removed target (e.g. seeded
       `data_path=<engine_data>` and target `<engine_data>/languages/Russian`)
       is a conflict; evaluate the removed kind's declared seed rules against
       its ledger install options/current config values (e.g. seeded
       `default_voice=Irina`) and require `--force` with warning.
     - If removal eliminates the last healthy catalog provider for a binding
       requirement with no usable system/user fallback, require `--force` and
       warn that runtime config was not changed and the engine may fail init
       until data is provided; never delete or rewrite a seed on remove.
     - With `--cascade`, perform the same checks for all removed assets
       atomically.
   - `--refresh-assets` flag validation stays as Phase 1
     (`update.go:238-250`); ensure asset selection args require refresh,
     `--no-assets` conflicts are rejected, and non-interactive refresh without
     explicit ids still requires `--yes`. Refresh never seeds.
   - Ledger schema remains 1: no new required ledger fields are needed for
     Phase 2; seed-source matching uses recorded install options + manifest
     rules. If implementation finds it necessary to record a seed provenance
     tag, it must be optional/additive and validated compatibly; prefer the
     manifest-derived check.

### 3.4 Python catalog metadata and build changes

`scripts/plugin_catalog_metadata.py`:

- `MANIFEST_SCHEMA_VERSIONS`: add/update `"rhvoice": 2` (and if eSpeak is
  generated through `manifest_metadata`, `"espeak": 2`); keep `"piper": 2`,
  `"newfon": 1`.
- Add RHVoice `CONFIG_SCHEMA_FIELDS` runtime config schema (same fields, all
  optional; no active defaults); update `REQUIREMENT_SPECS["rhvoice"]`:
  `rhvoice_data` kind `voice_data`, config key `data_path`, default
  `/usr/share/RHVoice`, providers system/user/catalog, system package hints;
  keep `rhvoice_library` system library.
- Add `ASSET_KINDS["rhvoice"]` with `language` and `voice` kind metadata
  matching §3.1, and `PLUGIN_ASSETS["rhvoice"]` populated from a checked-in
  voice/language metadata table (IDs, display names, language, profile names,
  tags, license/license_url/license_class, requires, install paths, artifact
  URLs/checksums/sizes, `host_requirements: any/any`, `requires_plugin`).
- Add eSpeak metadata in the same module (or a shared helper used by
  `build_espeak_plugin_bundle.py`): runtime config fields (classic config
  schema), requirement specs `libespeak` + `espeak_data`, `ASSET_KINDS`
  classic `data`, and `PLUGIN_ASSETS["espeak"]` with one `espeak-data`
  descriptor. Keep `ENGINE_META` entry if needed for catalog plugin/version
  construction; avoid duplicating config schema in the wrapper script.
- Make catalog-hosted artifact URLs a function of `url_base` (default from
  `scripts/plugin_catalog_common.py:40`) rather than hardcoded host only;
  validate URLs through common rules. Existing piper external URLs remain
  unchanged.
- Add/extend `scripts/plugin_catalog_common.py` validation:
  - ensure `voice_data` requirement with catalog provider is schema 2 and its
    `config_key` matches the kind binding `runtime_key`;
  - ensure `engine_data` binding requirement is declared and config keys
    align (mirror Go G7);
  - ensure `host_requirements` on data artifacts is `os:any/arch:any` with no
    libc/glibcxx/kernel/bundled libs; reject malformed/unknown fields;
  - allow `tar.gz` data artifacts and structured kind metadata
    (`path_policy: relative` for RHVoice, `component` for eSpeak); keep
    validator allowlist unchanged (already includes `rhvoice_data` and
    `espeak_data` at `:62`);
  - validate `requires` graph references exist in the same plugin catalog and
    `requires_plugin` ranges overlap a released plugin version (existing
    `:1577-1591`).
- `scripts/build_plugin_catalog.py`:
  - Extend data structure to stage/publish additional catalog asset archives
    per engine alongside the plugin bundle archive; accept a data build output
    manifest (per-asset archive path, SHA-256, size, metadata) from the
    packaging recipes. Verify every descriptor URL resolves to a staged file
    with matching SHA/size and include those files in outputs, sidecars (if
    used), and `publish_catalog` upload list. Never overwrite an existing
    immutable asset file; reject mismatched version/SHA.
  - Build/espeak branch uses schema-2 manifest and populated plugin assets;
    `validate_plugin_assets_against_manifest` must pass for espeak and RHVoice.
  - Keep frozen schema-1 `plugin-index.json(.sig)` untouched; only emit
    `plugin-index-v2.json(.sig)` and new data archives; no auto-publish.
- Tests: extend `scripts/test_plugin_catalog_schema.py` for RHVoice/eSpeak
  metadata, requirement/binding consistency, data host requirements, URL
  generation, requires graph, and catalog assembly; add deterministic data
  packaging tests (tar metadata normalization, layout validator parity,
  checksum/size recording) in a new test module if needed. All Python tests
  must run with `python3 -I` where reading untrusted/upstream data, as the
  harness requires.

## 4. Phase 3 bundled libraries feasibility and order

### Feasibility

The plugin bundle build currently relies on host/system development packages
(`.github/workflows/plugin-catalog-publish.yml:81` lists `librhvoice-dev`,
`libespeak-dev`, etc.), and the publish workflow explicitly leaves the baseline
container/smoke matrix as a Phase 3 TODO (`plugin-catalog-publish.yml:22-24`).
Phase 3 must make native artifacts self-contained and portable across the
owner's baseline matrix in ADR §2.5:

- **Hosts:** Debian 11 (glibc 2.31, primary), Debian 12 (glibc 2.36), Debian
  13 (glibc 2.41 optional/newer); smoke Debian 11/12/13, Ubuntu 20.04/22.04/
  24.04, Mint and Arch (or equivalent glibc versions); amd64 enabled now,
  arm64 matrix entries prewired behind a flag; container images must be
  digest-pinned.
- **Private libraries:** bundle native TTS libraries and any required
  `libstdc++.so.6` / `libgcc_s.so.1` under the plugin's `lib/` directory with
  RPATH `$ORIGIN/lib`; never bundle glibc. Reject absolute RPATH and `NEEDED`
  outside the ADR allowlist `{libc, libm, libdl, libpthread, librt, ld-linux,
  bundled libs}`. Derive per-artifact `host_requirements` from ELF
  (`readelf --version-info`/-d; no `ldd`/`ldconfig` in the host probe):
  data assets stay any/any; native artifacts carry `os:"linux"`, `arch`,
  `libc:{type:"glibc",min_version:"2.31"}` (or per baseline),
  `glibcxx_max:null` when host libstdc++ is not used, `bundled_libs` list, and
  optional `kernel_min`. Selection picks oldest compatible baseline
  (`asset_plan.go:selectArtifact` already follows ADR ordering).
- **Minimal RHVoice:** build 1.18.5 in baseline containers with audio backends
  disabled (no `libRHVoice_audio`, PortAudio/PulseAudio/ALSA dependency;
  retrieval callback path only). Expected payload from the reference host:
  `libRHVoice.so.5` ~272 KiB, `libRHVoice_core.so.10` ~2.2 MiB,
  `libsonic.so.0` ~24 KiB; bundle them and any needed C++ runtime libs.
  The RHVoice library licence remains unresolved (GPLv2 vs LGPL-2.1+/GPLv3+
  with MAGE) and is a **hard blocker for publishing** bundled RHVoice
  libraries; build/test can proceed internally, system `librhvoice5` fallback
  remains valid, and the owner must resolve licence/MAGE policy before
  Phase 3 RHVoice catalog publish.
- **Minimal classic eSpeak:** build classic 1.48.04 `libespeak.so.1` in
  baseline containers with audio backends disabled/retrieval; reference host
  lib is ~312 KiB and currently pulls PulseAudio/PortAudio/libsonic, so the
  build must remove those `NEEDED` entries and bundle only allowed private libs
  (likely `libsonic` or a minimal build; check licence LGPL-2.1+ for sonic
  alongside GPL-3.0+ eSpeak). Data remains the Phase 2 `espeak-data` asset
  (3.0 MiB). This is the lowest-risk native build.
- **eSpeak-ng core:** distinct `libespeak-ng.so.1` + `espeak-ng-data` 25 MiB,
  schema-1 core package currently installed via `packaging/install.sh`; do not
  conflate with classic. Once core manifests move to schema 2, emit
  `espeak-ng-data` as an any/any catalog data asset and bundle minimal
  libespeak-ng privately; defer until after classic espeak data + libespeak
  path is proven.

### Smallest viable first slice and ordered slices

1. **3.0 (no native build):** land Phase 2 classic `espeak-data` data asset
   plus RHVoice language/voice assets with system `libespeak`/`librhvoice5`
   fallback. This validates catalog schema 2, validators, preflight, staged
   conformance, seeds and lifecycle without touching native libs; recommended
   first integration milestone.
2. **3.1 (eSpeak minimal lib):** build `libespeak.so.1` with audio backends
   disabled in pinned Debian 11 glibc 2.31 and Debian 12 glibc 2.36
   containers; bundle private libs under `$ORIGIN/lib`; derive
   `host_requirements`; ELF audit; package schema-2 plugin archive with
   `bundled_libs`; smoke matrix plus negative rejection of a newer-only
   artifact. No unresolved licensing blocker.
3. **3.2 (RHVoice minimal libs):** after licence/MAGE resolution, build
   `libRHVoice*.so` (+ `libsonic`, C++ runtime if needed) in baseline
   containers, disable audio backend, audit/RPATH, add host_requirements,
   bundle archive, smoke matrix. Until then keep system `rhvoice_library`
   fallback and do not publish bundled libs.
4. **3.3 (core espeak-ng / full matrix):** core plugin schema-2 migration,
   `espeak-ng-data` data asset, minimal libespeak-ng bundle, arm64 matrix
   entries (prewired, disabled initially), reproducible-build and immutable
   per-baseline archive conventions; full smoke matrix results attached to
   review/publish.
5. **Plugin bundle artifact metadata gap:** Phase 2 data descriptors carry
   `host_requirements`, while the catalog version's plugin bundle artifact is
   currently constructed without `host_requirements` (`build_plugin_catalog.py:
   464-482, RELEASE_ASSET_ALLOWED_FIELDS`). Phase 3 must derive and validate
   `host_requirements` for native plugin bundle artifacts too and select the
   oldest compatible bundle variant on install/update, consistent with ADR
   §2.5. If plugin version bundle selection remains single-variant in Phase 2,
   document that Phase 2 native bundles inherit existing host assumptions and
   Phase 3 closes this gap.

## 5. Phase 4 automation alignment and remaining matrix work

Current untracked work in progress already follows ADR-0019 Phase 4:

- `plugins/upstreams.lock.json` schema 1 has entries for `piper-models`
  (pinned `tts-models` artifacts with URLs/SHA/size), `rhvoice-source` (ref
  `1.18.5`, expected artifacts empty, notes that upstream has only source
  archives and data/libs must be built in CI), and `espeak-ng-data` (ref
  null, `needs_pin: true`, notes that classic eSpeak 1.48 data is not pinned
  separately).
- `.github/workflows/plugin-catalog-watch.yml` is read-only/watch-only and
  creates/updates a tracking issue, explicitly never modifying the lock,
  signing or publishing (workflow comments and lines ~6-11, 145).
- `.github/workflows/plugin-catalog-publish.yml` is manual
  `workflow_dispatch`, serialized, uses protected `plugin-catalog`
  environment and `VOICEGO_PLUGIN_SIGNING_KEY_PEM` (lines ~28-35, 181, 196),
  refuses frozen schema-1 index publication (line ~311), and currently carries
  the Phase 3 baseline/smoke TODO (lines ~22-24) and host-dev-package build
  (line ~81).
- `docs/PLUGIN_CATALOG_AUTOMATION.md`, `scripts/plugin_upstreams.py` and
  `scripts/test_plugin_upstreams.py` provide the lock/watch contract and
  tests.

Alignment actions required (all owned by Phase 4/automation, not to be edited
in parallel with those files by Phase 2 implementers):

1. **Correct lock ownership/entries:** add/rename a classic `espeak-data`
   entry pinned to classic eSpeak 1.48.04 source with build recipe
   `espeak-classic-data-build-v1` and expected artifact output
   `espeak-data-1.0.0.tar.gz` (URL/SHA/size to be captured after build); keep
   `espeak-ng-data` as a separate future/core entry (pin espeak-ng ref before
   building it). Add RHVoice data and native outputs to the `rhvoice-source`
   entry or split `rhvoice-data`/`rhvoice-libs` entries with
   `rhvoice-data-build-v1`/native recipe ids and expected artifacts for
   `rhvoice-lang-ru`/voices. Record source archive URL/SHA-256 in lock before
   any publish; the current notes correctly flag missing upstream digests.
2. **Lock-bump PR build:** no secrets; build unsigned schema-2 plugin bundles
   and data archives from pinned sources; run data packaging layout parity,
   Python catalog validation, license/SPDX metadata checks, ELF `NEEDED`/
   RPATH audit and `host_requirements` derivation; attach deterministic output
   manifest with SHA/size.
3. **Publish workflow:** replace the ubuntu-latest host-package build and
   Phase 3 TODO with pinned baseline container matrix jobs; stage plugin
   bundles plus new catalog data archives and include them in uploads and
   `--url-base` descriptors; verify signatures/catalog/manifest/SHA before
   publish; ensure only `plugin-index-v2.json(.sig)` and immutable per-baseline
   archives are uploaded; protect manual approval per publish and keep no
   auto-publish/fork signing. Publish workflow must not overwrite existing
   versioned data archives.
4. **Smoke containers:** run each published plugin/data artifact and negative
   newer-only rejection through host probe, catalog selection, temp-root
   install with ephemeral test key, engine load/conformance (`ListVoices`) and
   asset validator across Debian 11/12/13, Ubuntu 20.04/22.04/24.04, Mint and
   Arch; attach results to review/publish gate.
5. **Remaining Phase 3 matrix work:** pinned container digests and runner
   images; native build recipes for classic espeak/RHVoice (audio disabled,
   reproducible, private libs/RPATH); host_requirements derivation and
   `bundled_libs` metadata; plugin bundle host_requirements gap; arm64 matrix
   entries behind capability flag; signing key runbook and protected
   environment; immutable release asset naming; watch detection for generated
   data outputs and source tags.

## 6. Ordered task list for parallel implementers

Three workstreams can run in parallel with disjoint file ownership. Stream A
(Go) is sequenced internally in two slices; Stream B (catalog Python) and
Stream C (engine templates + data packaging recipes) do not touch Stream A
files. Do not edit untracked `.github/workflows/plugins lock` files in these
Phase 2 streams; Phase 4/automation owns them.

### Stream A — Go generic contract (owner: go-engineer; slices A1 then A2)

Owned paths:
`internal/pluginmgr/{manifest_assets.go,manifest.go,asset_extract.go,
asset_plan.go,requirements.go,install.go,asset_ops.go,update.go,conformance.go}`
and their tests (`internal/pluginmgr/*_test.go`, especially
`asset_generic_test.go`, `asset_lifecycle_generic_test.go`,
`asset_recovery_generic_test.go`, `catalog_v2_generic_test.go`,
`asset_extract_test.go`, `requirements_test.go`, `bundle_install_test.go`).

- **A1 (validation + planner):**
  - extend `assetLayoutSpec` context and implement structured `rhvoice_data`
    and `espeak_data` path/content checks in both archive and tree paths;
  - require declared requirement/config-key consistency for `engine_data`
    bindings; extend binding seed to `engine_data` when `provided_by` includes
    `catalog`; keep deterministic seed order and no seeds on update/refresh;
  - add binding/config conflict helper and generic catalog-provider preflight
    types; handle empty-path compiled-default deferral for voice_data system
    requirements;
  - update generic fixture manifests/tests to declare the `engine_data`
    requirement.
  - Acceptance: unit tests for positive/negative RHVoice language/voice trees
    (missing/extra info, wrong slug/profile, symlink, voice-in-language,
    language-in-voice), eSpeak data required/forbidden files, binding seed
    emitted for engine_data, seed skip `key_present`, explicit config conflict,
    catalog-provider preflight and empty-default system deferral; existing
    generic tests still pass with no engine-name conditionals.
- **A2 (install/preflight/conformance + lifecycle):**
  - implement install asset prepare/staging + temp conformance config overlay
    and pass catalog providers into `installLocked` preflight/conformance; keep
    rollback and no-double-download behavior; dry-run no staging; asset install
    preflight binding checks;
  - update `UpdateAssets`/`RemoveAssets`/`VerifyAssets` seed ancestor/asset-rule
    conflict checks, last-provider force/warnings, structured verify, and
    refresh-assets no-seed behavior;
  - add tests for fresh RHVoice-like installed fixture staged conformance,
    missing data rollback, `--no-assets` failure/success matrix, removal
    cascade/force, update no seeds, refresh no seeds, verify corrupt/incomplete
    tree.
  - Acceptance: `internal/pluginmgr` + `internal/configedit` + relevant CLI
    tests pass; race where feasible; no production daemon/audio touched; Go
    gate (`make build test vet fmt-check`, race on plugin/dispatch/server/
    daemon/engine) run by implementer before handoff.

### Stream B — Catalog metadata and Python builders (owner: go-engineer or python-engineer)

Owned paths:
`scripts/plugin_catalog_metadata.py`, `scripts/plugin_catalog_common.py`,
`scripts/build_plugin_catalog.py`, `scripts/build_espeak_plugin_bundle.py`,
`scripts/test_plugin_catalog_schema.py` and new Python tests for catalog data
assets. Do not edit `plugins/upstreams.lock.json` or workflow files in this
stream (coordinate expected artifact fields with Phase 4).

- Add RHVoice schema-2 metadata/kinds/descriptors and eSpeak schema-2
  metadata/kind/`espeak-data` descriptor; centralise classic eSpeak config
  schema; make catalog-hosted artifact URLs use `url_base`; update common
  validation for `voice_data` catalog bindings, engine_data requirement/config
  key alignment, data host_requirements, requires graph and descriptor fields.
- Update bundle/catalog builders to emit schema-2 manifests and stage/verify/
  publish data archives alongside plugin bundles; keep frozen v1 untouched and
  no auto-publish.
- Acceptance: Python tests pass (`python3 -I` where required); generated
  manifest/catalog for RHVoice and eSpeak validates against common rules;
  espeak bundle no longer schema 1; data artifact URL/SHA/size mismatch fails
  catalog build; no duplicate espeak-ng/classic ownership.

### Stream C — Engine templates, data packaging recipes, docs (owner: go-engineer/c-cpp-engineer or linux-platform-engineer)

Owned paths:
`cmd/voicego-engine-rhvoice/rhvoice.example.toml` (+ template/config tests),
`cmd/voicego-engine-espeak/espeak.example.toml` (+ tests),
new `scripts/build_rhvoice_data_assets.py`, `scripts/build_espeak_data_asset.py`
and shared deterministic tar/layout helper if not owned by B, plus
documentation/report updates outside frozen `internal/pluginmgr` files.

- Comment out active seed-conflicting template keys in RHVoice/eSpeak; add
  template tests verifying absent keys and TOML validity; ensure classic
  espeak template remains compatible with `espeak_Initialize` parent-directory
  semantics; no engine parser changes unless diagnostics only.
- Implement deterministic data packaging recipes from pinned sources:
  `rhvoice-data-build-v1` (language + 18 Russian voices; validates layout,
  records metadata/licences, SHA/size), `espeak-classic-data-build-v1` (classic
  1.48.04 data; 3.0 MiB reference); outputs catalog-ready archives and a JSON
  build manifest consumed by Stream B; never copy host data; no native libs in
  data artifacts.
- Add packaging/validator-parity tests and, where network/container allowed by
  test policy, smoke build verifying archive extraction and layout; prepare
  licences metadata table (unknown where unverified, `CC-BY-NC-ND-4.0` for
  Irina example).
- Acceptance: recipes generate deterministic archives (two runs same SHA) with
  exact expected layout/validator pass, manifest JSON matches descriptor
  metadata and sizes; templates parse with absent seeded keys; no changes to
  other streams' files.

### Integration follow-up (after A/B/C)

- Run a real isolated live test with a test daemon (per `/live-test`, no
  production paths): install RHVoice recommended language+Irina into a temp
  XDG root using system librhvoice5, assert asset ledger, seeds, reload,
  `ListVoices` includes Irina, first-chunk latency unaffected; install classic
  espeak plugin + `espeak-data` catalog asset using system libespeak.so.1 and
  assert `Voice_data_path` parent seed and voices load. Attach measured
  numbers/output paths to the report/review. No publish; owner/orchestrator
  handles lock/automation updates.

## 7. Owner decisions and open questions

True owner/legal decisions still needed before **publishing** (implementation
can proceed with defaults):

1. **RHVoice native library licence/MAGE:** unresolved GPLv2 vs LGPL-2.1+/
   GPLv3+ with MAGE remains a blocker for Phase 3 bundled RHVoice library
   publication; choose licence-compatible build (e.g. disable MAGE if
   permitted) and legal sign-off. Phase 2 uses system `librhvoice5` fallback,
   so this does not block Phase 2 data assets.
2. **RHVoice voice data redistribution:** several upstream voices, including
   Irina, are CC-BY-NC-ND-4.0 or otherwise non-free; owner policy is
   metadata-only/no gate for selection, but actual mirroring of those archives
   in the public catalog release should be confirmed with the owner/legal
   before the first automated publish. If confirmation is not yet available,
   build/test all metadata locally and hold only the publish step.
3. **Exact upstream pins/checksums:** classic eSpeak 1.48.04 source and
   RHVoice 1.18.5 source/voice component URLs and SHA-256 are not in the repo
   today; they must be chosen and pinned in `plugins/upstreams.lock.json` by
   Phase 4 lock/build work. No guessed URL/sha should be committed.
4. **Core espeak-ng data asset timing:** recommendation is classic eSpeak owns
   `espeak-data` in Phase 2; `espeak-ng-data` is deferred until core espeak-ng
   schema-2 packaging. If the owner wants core espeak-ng data in Phase 2
   instead, the core packaging and manifest migration must be pulled forward
   and the classic ownership default reopened; current plan follows the
   smaller, catalog-ready classic plugin path.
5. **RHVoice catalog scope:** default initial set is Russian language + 18
   Russian voices (Irina recommended, others selectable). Expanding to English
   voices is a metadata-only extension using the same contract and requires
   pinned sources/metadata; no contract change needed.

## 8. Metrics and validation to run

- Fresh-isolated-install acceptance for RHVoice recommended set: asset
  download sizes ~5.3 MiB language + ~21 MiB Irina payload expected (archive
  exact recorded), seeds `data_path`, `default_voice=Irina`,
  `default_language=ru`, `ListVoices` includes Irina, no existing config keys
  overwritten; `--no-assets` matrix passes/fails as table §3.1.
- Classic eSpeak asset: deterministic `espeak-data` archive (~3.0 MiB
  reference payload), `voice_data_path` seeded to engine-data parent,
  conformance/ListVoices succeeds with libespeak retrieval backend.
- Validator negative matrix: malformed/missing/forbidden files, wrong
  info metadata/slug, symlinks/special files, wrong validator/kind context all
  fail with exit validation and no state mutation.
- Lifecycle: update/refresh never apply seeds; verify detects corrupt/incomplete
  trees; remove ancestor-seed/voice-default/last-provider cases require
  `--force` and never modify config; rollback restores plugin/config/journal.
- Phase 3/4 gates: zero ELF `NEEDED`/RPATH audit violations; hostcompat
  oldest-baseline selection expected; byte-identical rebuild SHA; smoke matrix
  pass rates across Debian 11/12/13, Ubuntu 20.04/22.04/24.04, Mint, Arch and
  negative rejection; publish workflow requires protected environment and
  produces only schema-2 v2 index + immutable archives.
