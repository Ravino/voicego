# Engine runtime assets: zero-setup plugin installs

Date: 2026-12-23. Author: architect. Proposal only; no source, ADR or catalog changes.
Goal: `voicego plugin install <engine>` (rhvoice, espeak, newfon, piper) yields a
working engine without manual system setup and without heavy manual bundling/mirroring.

## Current state and verified facts

- **piper:** binary + sherpa/onnxruntime libs (`lib/`, RPATH `$ORIGIN/lib`), no system deps, 2 curated `model_assets`.
- **newfon:** binary + `librulexdb-newfon.so.2`, `rulex.db`, locale (RPATH `$ORIGIN`); self-contained.
- **rhvoice:** binary + manifest only (no RUNPATH); needs system `libRHVoice.so.5` (+core/sonic/libstdc++) and `/usr/share/RHVoice`.
- **espeak:** binary + manifest only (no RUNPATH); needs `libespeak.so.1` (+pulse/portaudio/sonic) and `espeak-data`.
- `scripts/plugin_catalog_metadata.py:395-581`: `model_requirements`/`model_assets` exist only for piper; RHVoice declares `rhvoice_library` (`provided_by:["system"]`) and `rhvoice_data` (`provided_by:["system","user"]`).
- `internal/pluginmgr/requirements.go` preflights `library|data_dir|model_dir` by soname/path for `bundled|system|user`; never invokes package managers.
- `internal/pluginmgr/model_assets.go`: safe `id`/`install_path`, `tar.gz`/`tar.bz2`, URL suffix, 512 MiB file / 2 GiB extracted / 2 GiB archive caps. `install.go` refuses downloads from an unsigned catalog, shows plan/consent, caches by SHA-256, stages before commit, journals and rolls back; ledger is `$XDG_STATE_HOME/voicego/models/<engine>.json`.
- `docs/PLUGIN_DISTRIBUTION.md` §9: v2.7 has no model commands, `plugin update` does not refresh models, `plugin remove` keeps models, publication is manual; plugin bundles are `tar.gz` only; trust is ed25519 over the catalog plus SHA-256+size per asset, no per-asset signature.

Upstream and host measurements (Debian 13 x86_64, 2026-12-23):

- RHVoice upstream latest release 1.18.5 publishes only `fdroid.txt` and source
  `.zip`/`.tar.gz`: no Linux binaries or packaged voice archives. Upstream
  Linux docs build from source via scons; distros package it.
- RHVoice data root: `/usr/share/RHVoice/languages/Russian` 5.3 MiB shared FST
  data; `voices/<voice>/{16000,24000,voice.info,voice.params}` 8-24 MiB each
  (18 Russian voices = 271 MiB; Irina 21 MiB). One `data_path` root serves both.
- RHVoice libs: `libRHVoice.so.5` 272 KiB, `libRHVoice_core.so.10` 2.2 MiB,
  `libsonic.so.0` 24 KiB. Debian libs need GLIBC up to 2.33 and GLIBCXX up to
  3.4.32 (GCC 13); Debian 12 ships GLIBCXX 3.4.30, so copying distro libs is not
  portable. `libRHVoice_audio.so.2` (72 KiB, unused) pulls ao/pulse/portaudio/jack.
- Classic espeak: `libespeak.so.1` 312 KiB, `espeak-data` 3.0 MiB; Debian lib
  needs GLIBC up to 2.38 and pulls libpulse/libportaudio/libsonic.
- **RHVoice library license (verified, not legal advice):** voicego is AGPL-3.0 (`LICENSE`). RHVoice root `LICENSE.md` is GPLv2 text; Debian `copyright` maps `Files: *` to GPL-2+. Upstream `doc/en/License.md` says main library LGPL-2.1-or-later, but MAGE combinations are GPL-3.0+ (non-MAGE GPLv2/LGPL alternative); `src/include/RHVoice.h` has an LGPL-2.1+ header. Actual binary license (MAGE on/off, GPLv2-only vs LGPL2.1+/GPLv3+) is unresolved and affects AGPL compatibility.
- **Voice licenses are heterogeneous, per voice:** Debian `rhvoice-russian` lists many (including RHVoice Lab voices; upstream says Irina is RHVoice Lab) as CC-BY-NC-ND-4.0; others are CC-BY-SA-4.0, CC-BY-4.0, CC-BY-ND-4.0, CC-BY-NC-SA-4.0, GPL-3.0, LGPL-2.1, public-domain, CMU, or custom (Talgat noncommercial; Natia individual-only). Debian puts RHVoice in non-free/sound; installed `/usr/share/RHVoice` carries only `vsevolod/license`.
- **Classic espeak:** Debian `libespeak1`/`espeak-data` are GPLv3+ (sonic part LGPL-2.1+); AGPLv3-compatible but requires source/license compliance.

## Options

- **A. Bundle libs+voices in plugin bundle.** Self-contained/atomic with plugin version, no loader work (works for piper/newfon). Voices are too big and heterogeneously licensed to version-lock; libraries are small and bundleable from pinned source (upstream has none) with RPATH `$ORIGIN/lib`, but every plugin release carries them and license duties.
- **B. Generalize signed catalog assets beyond piper models.** Reuses trust, consent, cache, ledger, staging, journal and rollback for independently versioned data (voice dirs, shared language data, espeak-data); enables per-voice install/update/remove. Needs contract/preflight/config-root work; library assets still need ABI/load-path design and source build.
- **C. Distro packages / auto-install.** Rejected as primary: needs root/polkit, distro/non-free repo differences, no rootless or atomic rollback, violates not invoking package managers. Keep hints/system fallback.
- **D. Third-party upstream plugins.** Not viable near term: RHVoice has no Linux binaries or voicego plugin artifacts; upstream targets Windows/Android/distro packaging. Future ecosystem option only.

## Recommendation

**Hybrid: catalog data assets (B) + CI-built bundled libraries (A for libs) +
system fallback (C).** Confidence: medium-high on the split; low until
owner/legal resolves RHVoice licensing.

- Data (voices, language data, dictionaries, models) uses signed catalog runtime
  assets because it is large, user-selectable, license-heterogeneous and needs
  independent updates.
- Libraries are bundled inside each plugin bundle, built reproducibly from
  pinned upstream source in a fixed older-glibc baseline container (or static
  libstdc++), with RPATH `$ORIGIN/lib:$ORIGIN` like piper. Separate library
  catalog assets still require building from source and add loader/version-skew
  complexity; keep as fallback if licensing/ABI blocks bundling. Exclude
  `libRHVoice_audio`/pulse/portaudio; build espeak without audio backends
  (plugin uses callbacks).
- Preflight still accepts matching system library/data when no catalog asset or
  bundle is selected, so existing installs keep working.
- Avoid manual per-voice work: scripts take pinned upstream revisions, build
  deterministic archives, record SHA-256/size/license/license URL/source URL,
  emit catalog JSON and sign with the existing ed25519 key. No upstream binaries
  are mirrored (none exist). Default RHVoice voice Irina is CC-BY-NC-ND; owner
  decides whether nonfree voices are hosted/defaulted.

## Contract changes

**Manifest (`plugin.json`):** new catalog-dependent manifests set
`schema_version: 2` (old voicegod rejects cleanly) and
`compatibility.min_voicego`; new hosts still accept schema 1. Existing catalog
entries (rhvoice 1.0.1) stay unchanged. Add requirement kind `voice_data` and
`provided_by` value `catalog`; optional fields `catalog_group`,
`catalog_language_asset`, `preferred_asset`, `required` (default true). Binding
must resolve in the selected catalog version at plan time; missing binding fails
before any transaction. Explicit user config path has highest precedence;
installer seeds `config_key` to the managed root only when provider is catalog
and no user value exists (or value equals the catalog-managed default).
Example entries: `rhvoice_library` (`kind: library`,
`provided_by:["bundled","system"]`, `bundled_path:"lib/libRHVoice.so.5"`);
`rhvoice_voices` (`kind: voice_data`, `config_key:"data_path"`,
`provided_by:["catalog","system","user"]`, `catalog_group:"rhvoice_voices"`,
`catalog_language_asset:"rhvoice-lang-ru"`,
`preferred_asset:"rhvoice-voice-irina"`, system package hints).

**Catalog (additive schema 1 `CatalogVersion` field):** add `runtime_assets`
beside `model_assets` (keep `model_assets` for piper/old readers; normalize
internally). Entry: `id`, `kind` (`voice|data|library|model`), `display_name`,
`language`, `voice`, `asset_version` (independent of plugin version), `license`,
`license_url`, `license_class` (`free|nonfree|unknown`), `source_url`,
`source_revision`, `recommended`, `install_area` (`plugin_bin|engine_data`), safe
relative `install_path` (`voices/irina`, `languages/Russian`, `espeak-data`),
`requires` (shared language asset), `assets[]`
(variant/os/arch/url/sha256/size/format). Reject `..`, absolute paths, symlink
escapes; reuse extraction caps/containment guards; license metadata mandatory
for `voice`/`data`; signature covers all fields; HTTPS outside local test
indexes. Old voicego ignores unknown `runtime_assets`; new reads old catalogs.

**CLI (`cmd/voicego/plugin.go`) and lifecycle:** install gains `--asset ID`
(repeatable), `--all-assets`, `--no-assets`; keep `--model` as piper alias and
existing `--offline`, `--yes`, `--dry-run`, `--json`, `--trust-key`, `--index`.
Plan lists id/kind/asset_version/license/class/size/destination/`requires`/cached.
Unsigned catalog still refuses downloads. Add `voicego plugin asset list
<engine>` (installed/modified/missing, license), `asset install <engine>
<id...>` (resolves `requires`), `asset update`, `asset remove <engine> <id...>`
(refuses needed dependencies). `plugin update` does not refresh assets unless
`--refresh-assets`; `plugin info` shows assets/licenses; `plugin remove` keeps
assets by default, `--purge` removes managed trees and ledger. Transaction:
cache by SHA-256, verify hash+size, extract on same filesystem, preflight staged
paths, then atomically rename plugin version dir and asset dirs and commit
ledger; journal covers both, rollback restores prior plugin+assets, one mutation
lock. New ledger `$XDG_STATE_HOME/voicego/assets/<engine>.json` (versioned;
import legacy `models/`); digest/marker ownership detects modified/unmanaged
trees and conflicts exit at plan time.

## Phased plan

1. **Phase 0 (gate, no code):** owner/legal decides RHVoice library license/MAGE,
   nonfree voice hosting/defaults, glibc/libstdc++ baseline, curated voice set.
2. **Phase 1 (data contract):** `runtime_assets`, manifest schema 2,
   `provided_by: catalog`, generalized preflight/plan, managed `engine_data` root
   and config seeding, license consent, staged per-voice + shared-language
   install, transparent piper migration. Exit: RHVoice voice install works with
   system library; espeak-data works with system libespeak.
3. **Phase 2 (libraries):** CI build recipes for RHVoice and minimal espeak in a
   pinned baseline container, RPATH `$ORIGIN/lib`, bundled licenses/source
   provenance; publish plugin versions with `min_voicego`. Exit: clean rootless
   host without TTS packages synthesizes via one install command.
4. **Phase 3 (lifecycle):** `plugin asset` commands, `--refresh-assets`,
   `--purge`/remove refcounts, update/rollback spanning plugin+assets, modified
   tree conflicts, cache corruption handling, interrupted-transaction recovery.
5. **Phase 4 (automation):** CI triggered by pinned upstream bumps builds
   libs/voice archives, emits metadata/licenses, verifies deterministic hashes,
   signs/publishes catalog; document hosting/mirror policy.

## Open owner decisions

1. Is RHVoice library redistribution acceptable, and under which build (MAGE off,
   GPLv2 vs LGPL2.1+/GPLv3)? GPLv2-only is incompatible with AGPLv3.
2. May the catalog host redistributed voices, including CC-BY-NC-ND/custom
   noncommercial ones; commercial-use policy; which voice set/default?
3. Bundle CI-built libraries (recommended), publish library catalog assets for a
   dlopen loader, or keep system libraries until licensing settles?
4. Accept manifest schema 2 + `min_voicego` gating, additive catalog schema 1,
   and `--asset` alongside legacy `--model`?
5. Lifecycle defaults: keep assets on remove (proposed), explicit asset refresh?
6. Hosting/bandwidth policy (8-24 MiB/voice, 271 MiB for 18 Russian voices) and
   whether per-asset signatures or a second key are required.

## Metrics to validate

- Clean rootless matrix (Debian 12/13, Ubuntu 22.04/24.04, Fedora):
  `voicego plugin install rhvoice --yes` and `espeak --yes` with no TTS packages
  synthesizes/enumerates voices; no sudo or package manager calls.
- RHVoice English + selected Russian voice run from managed `data_path`, no
  duplicate system voices; shared language asset installed once and kept until
  last dependent voice is removed.
- SHA/size tamper, unsigned catalog, traversal/symlink escape, oversized archive
  and unmanaged destination fail before commit; injected commit failure rolls
  back plugin+assets; interrupted transaction recovers; modified tree never
  overwritten; offline cache reinstall works and corruption is detected.
- Dry-run/`--json` show exact destinations/sizes/licenses; first audio chunk
  stays <= 50 ms target. Size budget: RHVoice libs <= ~3 MiB (2.5 MiB measured),
  espeak minimal lib+data <= ~4 MiB, 18 Russian voices ~291 MiB; no
  pulse/portaudio dependency in bundled libraries.
