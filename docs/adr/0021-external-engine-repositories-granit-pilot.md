# ADR-0021: External engine repositories and the `granit` pilot

- **Status:** Accepted (implementation 2026-12-27; owner/orchestrator brief)
- **Date:** 2026-12-27
- **Deciders:** architect (design); owner (external-repository direction)
- **Supersedes:** None
- **Related:** ADR-0019 `docs/adr/0019-plugin-assets-contract.md`, ADR-0007 `docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md`, `docs/reports/2026-12-27-architect-external-engine-repos-plan.md`, `docs/PLUGIN_CATALOG_AUTOMATION.md`, `docs/PLUGIN_DISTRIBUTION.md`.

## 0. Changelog

- 2026-12-27 — Accepted and implemented as the main-repository pilot for external engine repositories: `Ravino/voicego-engine-granit` `v0.1.0` pinned in the existing upstream lock as `kind: "engine"`, resolved into a normalized header/staticlib dictionary/license input, linked into `cmd/voicego-engine-granit` (`granit_real`, cgo staticlib, `-static-libgcc`), and published as the schema-1 asset-less `granit` 1.0.0 catalog entry. No core `voicegod` change or new catalog schema.
- 2026-12-27 (addendum 2.5) — Owner decision: publish only the clean `granit` pilot now and deliver its three clean Miron voice packs publicly as schema-2 catalog data assets. The asset-less schema-1 pilot design is superseded by 2.5; other engine pilots remain unpublished.

## 1. Context

- Engine source and C ABI builds can live in an owner-controlled external repository
  and publish immutable per-architecture release tarballs. The main repository
  remains the only place that owns Go plugin wrappers, catalog metadata,
  revision pins, signing and publication.
- The existing pipeline already has strict pinned-input validation, a
  content-addressed resolver, deterministic builder container, catalog schema 2
  and an all-engine manual publish workflow. Reusing those mechanisms avoids a
  second lock lifecycle and a new publish path for the pilot.
- Voice data is split by license: public catalog data assets only for data that
  explicitly permits redistribution; packs without redistribution permission
  stay local or in a private signed catalog. The initial `granit` pilot started asset-less so no
  uncleaned voice data entered the lock, catalog, release assets, fixtures or
  CI; addendum 2.5 replaces the user-local placeholder with three cleaned,
  publicly licensed Miron VGV1 packs distributed as catalog data assets from a
  public engine-repository release.
- The actual `Ravino/voicego-engine-granit` `v0.1.0` release assets are
  `granit-tts-0.1.0-linux-{amd64,arm64}.tar.gz` with `.sha256` and
  `.manifest.json` sidecars; each archive also contains a CLI, `libgranit_tts.so`
  and docs in addition to `include/granit_tts.h`, `libgranit_tts.a`,
  `dicts/*.tsv` and licenses. The release header declares
  `GRANIT_TTS_ABI_VERSION 1u` and the staticlib links in the Debian 11
  builder container with host requirement glibc 2.30 (strong) and no non-glibc
  `DT_NEEDED`.

## 2. Decision

### 2.1 Lock and revision pinning

- Extend `plugins/upstreams.lock.json` with `kind: "engine"` and the strict
  `engine` object (`name`, `version`, `c_abi`, `header_sha256`, sorted
  `supported_arches`, `min_glibc`), plus one pinned artifact per arch carrying
  `arch`, `archive`, exact release `url`, `sha256` and `size`. `kind: "engine"`
  requires an exact tag/commit, `watched: "releases"`, `artifact_source:
  "upstream"`, an exact `source_url` (`releases/tag/<ref>`) and exact artifact
  URLs (`releases/download/<ref>/<archive>`), and rejects `inputs`/`needs_pin`.
- Add `scripts/pin_engine_release.py` (online or `--from-dir` offline) to verify
  release sidecars/manifests, inspect header/ABI/archive safety and atomically
  update the lock plus the per-`(granit, plugin_version)` pin in
  `plugins/build-revisions.json`. It refuses to reuse a plugin version for a
  different engine commit. `plugin_build_revisions.py check-lock` enforces the
  lock/pin agreement in the publish `verify-lock` stage.
- Plugin version and engine release version are independent: the catalog key is
  `granit` plugin `1.0.0`; the pinned release is engine `0.1.0` at commit
  `8a58f03158e6bef11410dc337468bc3546e8bc45`.

### 2.2 Resolution, audit and bundle build

- `resolve_plugin_inputs.py engine` resolves the pinned artifact, verifies the
  content-addressed cache, safely extracts only `include/granit_tts.h`,
  `libgranit_tts.a` (top level or `lib/`), `dicts/*.tsv` and licenses, and
  discards upstream CLI/shared libraries after archive validation.
- `scripts/engine_staticlib_audit.py` checks the header SHA-256 and C ABI,
  ELF64 little-endian relocatable archive members for the requested arch,
  rejects `.so`/stray ELF files, and enforces the lock GLIBC floor.
- `cmd/voicego-engine-granit/build_bundle.py` and `build_native.sh` build the
  Go plugin with `CGO_CFLAGS=-I<engine>/include` and
  `CGO_LDFLAGS=<staticlib> ... -static-libgcc` (`granit_real`), stage bundled
  dictionaries, licenses and a schema-2 `plugin.json` (see 2.5), and run the
  existing ELF audit. The container builder accepts `--engine granit`; the
  publish matrix grows from 12 to 14 rows (amd64/arm64).
- The Go wrapper ships no absolute build paths, removes all prototype/vendor
  identifiers, exposes voices `miron16ct`/`miron16`/`miron11`, and implements
  `data_path`/`voices_dir`/`dict_dir` with `GRANIT_VOICES_DIR` and
  `GRANIT_DICT_DIR` overrides. `voicegod` still links no TTS library.

### 2.3 Catalog, assets and workflows

- `plugin_catalog_metadata.py` registers `granit` (`ENGINE_ORDER` last,
  `min_voicego: 2.8.1`, protocol minor 0, provenance
  `AGPL-3.0-or-later AND (MIT OR Apache-2.0)`, source URL engine release tag,
  source revision engine commit, recipe `granit-engine-release-v1`,
  `MANIFEST_SCHEMA_VERSIONS["granit"] = 2`, runtime requirement
  `granit_voices` and three recommended `voice` assets — see 2.5). The
  catalog entry has normal version bundle artifacts and three plugin-level
  voice data assets; no core catalog schema change.
- The publish workflow runs the existing `workflow_dispatch` five-job flow
  with `granit` in verification, resolver, double-build, staging, catalog,
  reproduction, smoke and signing allowlists. No new secret or environment is
  added; signing remains only in the protected `plugin-catalog` environment.
- Watch remains read-only issue-only. For engine entries, sidecars
  (`.sha256`, `.manifest.json`) belonging to pinned archives are not reported as
  added assets; a changed engine entry renders an engine bump checklist. The
  optional `release_tag_pattern` selects the latest matching release for
  `track_latest` entries, so `voicepacks-v*` releases are ignored by the
  `granit-engine` entry and watched by `granit-voice-packs` (2.5). Publish is
  never automatic.
- Catalog smoke installs the signed granit bundle with the real catalog voice
  assets (all three Miron voices), exercises conformance and PCM inside the
  disposable container, and no longer mounts a synthetic pack. The synthetic
  VGV1 fixture (`contrib/build/smoke/granit-synthetic-pack/`, one sine unit,
  not speech, never published) remains a local-only test fixture for
  `granit_smoke.sh`; `--no-check` is documented only as an explicit escape.

### 2.4 Naming and clean-room boundary

- Shipped code, docs, metadata and manifests use only `granit`, `miron*` voice
  IDs, `GRANIT_*` environment/config names, `granit_tts_*` C ABI names and
  `granit_real` tags. Prototype/vendor identifiers, `tmp/voices-port` paths and
  old persona names are removed from tracked content; historical untracked
  research reports are not published. No compatibility alias is provided.
- Manual migration for local developer installs is documented in
  `docs/PLUGIN_DISTRIBUTION.md`: back up/remove old unmanaged pack
  directories and local bundle/config, then install `granit` from the catalog
  (assets and `data_path` seed installed cleanly) or point `data_path` /
  `voices_dir` at existing `miron*` packs. No voice data enters git.

### 2.5 Addendum: schema-2 voice data assets and public release

- The three cleaned Miron VGV1 packs (`miron16ct`, `miron16`, `miron11`;
  `pack.ini` + `voice.vgv`) are published as immutable normal-release assets
  on `Ravino/voicego-engine-granit` tag `voicepacks-v1`, with per-pack
  `.sha256`/`.manifest.json`, `voicepacks-manifest.json` and `SHA256SUMS`.
  Pack metadata and payloads are scanned by
  `scripts/build_granit_voice_assets.py` for clean-room/redistribution
  guards; no voice data is committed to the main repository.
- Lock entry `granit-voice-packs` (`kind: "data"`, upstream release URL,
  SHA-256/size pins, `track_latest: true`, `release_tag_pattern:
  "^voicepacks-v[0-9]+$"`, `asset_watch: "pinned-only"`, recipe
  `granit-voice-pack-release-v1`) pins the three upstream archives.
  `granit-engine` gained `release_tag_pattern` for semver `v*` tags so the
  voice-pack release does not displace the engine pin.
- `plugin_catalog_metadata.py` declares `granit` schema-2 with runtime
  requirement `granit_voices` (`kind: "voice_data"`, `config_key:
  "data_path"`, providers `catalog`/`user`), kind `voice` bound to that
  requirement under root `engine_data`, layout `generic_tree` requiring
  `pack.ini` and `voice.vgv`, and three recommended assets
  `granit-voice-miron16ct`/`16`/`11` installed at `<data_path>/<pack>/`.
  `min_voicego: 2.8.1` gates hosts that lack schema-2/language-aware
  conformance.
- The publish workflow's `data-assets` job runs
  `build_granit_voice_assets.py build-catalog` on the lock-pinned cache,
  validates deterministic output manifests/sidecars/checksums, passes
  `--data-manifest granit=...` to every catalog build and verification block,
  and uploads the three archives and `.sha256` sidecars alongside Granit
  plugin bundles on `plugin-catalog`. `verify_stage.py` checks the exact asset
  id set, sidecars, recommended set and schema-2 catalog metadata; smoke uses
  the real catalog assets instead of a synthetic pack.
- Migration from the local signed bundle: back up configs, packs and state,
  remove the local plugin, clear/back up unmanaged pack directories so the
  managed asset ledger can own them, install `granit` from the public catalog
  (signed bundle + three recommended assets), reload `voicegod` and verify
  the three voices speak. Engine config values are preserved except absent
  seed keys.

## 3. Consequences

- Future external engine repositories can reuse the `kind: "engine"` lock and
  resolver/pin/audit/container machinery by adding an `ENGINE_CONTRACTS` entry
  and metadata registration; each new release still requires a reviewed lock +
  plugin-version bump before manual publish.
- Legacy asset-less plugin entries still rely on user-local data; `granit`
  1.0.0 is now a schema-2 entry whose recommended catalog voice assets
  satisfy `granit_voices` on install (2.5). `--no-assets` installs still need
  manual packs and fail conformance with actionable guidance until packs
  exist.
- The engine release currently ships a shared library and CLI that are ignored;
  the resolver and audit deliberately fail closed if a shared library or stray
  ELF reaches the normalized input. If upstream later drops the staticlib or
  changes the C ABI major, resolution/bundle builds fail until the lock and
  wrapper are updated.
- Rollback uses existing plugin ledger/`voicego plugin rollback granit` and
  catalog pointer procedures; immutable archives, engine release pins,
  `voicepacks-v1` release assets and installed packs are not rewritten by
  rollback. Installed catalog assets are removed only by explicit
  `plugin remove --purge`/`plugin asset remove`.
