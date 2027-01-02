# Plugin catalog CI automation and release runbook

This runbook covers the ADR-0019 automation for the voicego plugin catalog:

- `.github/workflows/plugin-catalog-watch.yml` — read-only upstream watch and
  single-issue tracking;
- `.github/workflows/plugin-catalog-publish.yml` — manual publish pipeline
  implemented for 2.8.0 with `verify-lock`, `build-native`,
  `build-data-and-catalog`, `smoke`, and protected `sign-publish` jobs. The
  published 2.8-line refresh builds and smokes Linux `amd64` and `arm64`
  catalog artifacts on `ubuntu-24.04` and `ubuntu-24.04-arm` runners.

**Published status (2026-12-24):** the five-stage workflow ran green on
GitHub-hosted runners (run 51449613263 on commit `69ac131`), including the
10-image smoke matrix and the protected `sign-publish` job, and published the
signed schema-2 catalog on the `plugin-catalog` release for v2.8.0 (24
release-hosted assets: espeak 1.0.1, rhvoice 1.0.2, piper 1.1.0, newfon 0.4.0
and language/voice/data assets) alongside the 10 frozen legacy schema-1 assets.
See §"Status and release checklist".

**Published 2.8-line refresh and `piper-streaming` (2026-12-24, publish run
51640619043):** the signed `plugin-index-v2.json` (SHA-256
`b9f7c26798e21e955ed596618f046048142e15db1a0db508dcce91121c3814c8`) includes
`amd64` and `arm64` artifacts, classic `espeak` 1.0.2 with `espeak-data` 1.0.1
(Debian eSpeak 1.48.15+dfsg-4), `espeak-ng` 1.0.0 with `espeak-ng-data` 1.0.0,
`newfon` 0.5.0 (schema-2 binary-only bundle) with the optional
`newfon-rulex-data` 0.5.0 data asset, `piper-streaming` 1.0.0 with its five
pre-split streaming model assets, and three curated piper models
(`en_US-lessac-medium`, `ru_RU-dmitri-medium`, `de_DE-thorsten-medium`,
arch-neutral `universal` variant). `newfon` 0.5.0 and `espeak-ng` 1.0.0 are
gated on `min_voicego: 2.8.1` (2.8.0 hosts must upgrade core before installing
or updating either); the refreshed index no longer emits `newfon` 0.4.0.
Independent verification is recorded in
`docs/reports/2026-12-24-catalog-publish-verification.md`.

**Published external Kadet and Newfon (2026-12-30, publish run 52832296402):**
the signed `plugin-index-v2.json` (SHA-256
`363c4ae06db6735b77478b327168622c9730e8e7d8567d795a473d0f15da5155`) adds
external `kadet` 1.0.0 with `kadet-voice-egor` 1.0.0 and external `newfon`
0.6.0 (retaining `newfon-rulex-data` 0.5.0), alongside the existing catalog
entries, including the in-tree `espeak` 1.0.4, `espeak-ng` 1.0.2, `rhvoice`
1.0.4 and `piper-streaming` 1.0.2 artifacts; `newfon` 0.6.0, `kadet` 1.0.0,
`espeak-ng` 1.0.2 and `lumen` 1.0.1 are gated on `min_voicego: 2.8.1`.

**Published Tremola 1.0.1 and voice pack 1.0.1 (2026-12-31, publish run
52949389301):** the signed `plugin-index-v2.json` (SHA-256
`7fbf3fd029275f904355a4c846999c976b9365acf2f6c357fa5ecf47eed05c46`) adds external `tremola` 1.0.1
(amd64/arm64) with the recommended `tremola-voice-full` 1.0.1 data asset;
the earlier `tremola` 1.0.0 and `tremola-voice-full` 1.0.0 archives remain
published unchanged, and `tremola` 1.0.1 is gated on `min_voicego: 2.8.1`.

**Published Tremola 1.0.2 and voice pack 1.0.2 (2027-01-02, publish run
53270147969):** the signed `plugin-index-v2.json` (SHA-256
`522cf35b99461499d0c569ae7300406d8674655fec491737137e031d54cf37f7`) adds external
`tremola` 1.0.2 (amd64/arm64, pinned to `Ravino/voicego-engine-tremola` v0.1.2
commit `51978826`) with the recommended 15-file `tremola-voice-full` 1.0.2
data asset (adding `dicts/en_front.bin`); the earlier `tremola` 1.0.0/1.0.1 and
`tremola-voice-full` 1.0.0/1.0.1 archives remain published unchanged, and
`tremola` 1.0.2 is gated on `min_voicego: 2.8.1`.

**Published external Piper and Piper Streaming (2027-01-01, publish run
53135328684):** the signed `plugin-index-v2.json` (SHA-256
`bf37605f26e8629b4531947dafbdfa469c4eaa04f582f2a965ed224bb8d1ad40`) carries external `piper-streaming` 1.1.0 (amd64/arm64, thin plugin
linked against `Ravino/voicego-engine-piper-streaming` `v0.1.0`
`libpiper_streaming_tts.a` plus its four declared runtime libraries) and its
five `piper_streaming_model` data descriptors pointing at the engine
repository's `voicepacks-v1` release (`piper-streaming-voice-pack-release-v1`,
asset version 1.0.0); the same catalog carries external `piper` 1.2.0 with
its five engine-repository model descriptors, while all other engine entries
remain unchanged. The target is clean under the published plan (no pending
changes), and the frozen legacy schema-1 assets remain byte-for-byte intact.

The frozen legacy schema-1 inventory on that release — `plugin-index.json`,
`plugin-index.json.sig`, and the `espeak-1.0.0`, `rhvoice-1.0.1`, `piper-1.0.0`
and `newfon-0.3.0` `linux-amd64` bundles with their `.sha256` sidecars — is
retained byte-for-byte unchanged for shipped 2.7.x clients. Nothing in these
workflows builds, replaces, deletes or uploads those files; publish verifies
that every frozen asset is present and matches its recorded digest/size, and
rejects any colliding upload name. The 2.8 schema-2 bundles therefore use
bumped versions: classic espeak `1.0.1`, RHVoice `1.0.2` and piper `1.1.0`;
the 2.8-line refresh bumps classic espeak to `1.0.2` with `espeak-data`
`1.0.1`, adds `espeak-ng` `1.0.0` and replaces schema-1 `newfon`
`0.4.0` in the index with schema-2 `newfon` `0.5.0` plus `newfon-rulex-data`
`0.5.0` (the old archived `newfon` 0.4.0 bytes stay hosted for pinned installs).

## Prerequisites and one-time setup

### Repository variables

Set these in **Settings → Secrets and variables → Actions → Variables**:

Canonical names shared by `.github/workflows/release.yml` and
`.github/workflows/plugin-catalog-publish.yml`:

| Variable | Required | Purpose |
|---|---|---|
| `VOICEGO_PLUGIN_TRUST_KEY_ID` | Optional | Trust key id embedded in the built CLI and used as the catalog `--key-id`; defaults to `voicego-catalog-2026`. |
| `VOICEGO_PLUGIN_TRUST_KEY_B64` | Recommended | Base64 Ed25519 public key used by both release and catalog workflows (the CLI trust embedding and the signer/public-key match check). If unset, both workflows fall back to the documented trust key `Nx/+D9fYbCJf9whKJ1+xv1q1eCc7awTq4cHGW/Z0q0c=`. |

The public key is not a secret; only the base64 public key belongs in
repository variables. Older draft documentation used
`VOICEGO_PLUGIN_CATALOG_PUBLIC_KEY_B64`; the publish workflow no longer reads
it, so set only the canonical `VOICEGO_PLUGIN_TRUST_KEY_B64` name above.

### Auto-bump App and protection checklist

1. Create a GitHub App with repository permissions **Contents: write**,
   **Pull requests: write**, **Metadata: read** and no access to the
   `plugin-catalog` environment or its signing secret.
2. Store the App id and private key as `CATALOG_AUTOMATION_APP_ID` and
   `CATALOG_AUTOMATION_PRIVATE_KEY` in the `catalog-automation` environment
   (recommended, branch restricted to `main`), or as repository secrets. The
   watch workflow uses `actions/create-github-app-token@v1` only in the
   `auto-bump` job; missing credentials fail that job closed while the report
   issue remains. The current deployment stores these App secrets in the
   `catalog-automation` environment; the signing secret remains only in
   `plugin-catalog`.
3. Protect `main` with required status check `ci-summary` (the always-run
   planner + summary accepts skipped engine/core jobs); add `merge_group` only
   if a merge queue is enabled. Protect `voicego-v*` tags for `release.yml`.
4. On the `plugin-catalog` environment configure protections for the current
   single-owner repository: Required reviewers = owner
   (`reviewers=owner`), Prevent self-review = off
   (`prevent_self_review=false`), Allow administrators to bypass = off
   (`can_admins_bypass=false`), and Deployment branches = `main` only (plus
   protected catalog tags if used). Enabling Prevent self-review when the owner
   is the only reviewer deadlocks single-owner publishing because the owner's
   approval is rejected; enable it only when a second reviewer exists. Keep
   `VOICEGO_PLUGIN_SIGNING_KEY_PEM` only there.
5. Keep repo-wide immutable releases disabled so the fixed `plugin-catalog`
   mutable pointer trio can be updated; versioned assets remain immutable and
   no-clobber.

### Signing key and protected environment

1. Create a GitHub environment named `plugin-catalog` in **Settings →
   Environments**. Add at least one required reviewer and a wait timer if
   desired. For the current single-owner setup, keep reviewers = owner,
   `prevent_self_review=false`, and `can_admins_bypass=false`; enable
   Prevent self-review only when a second reviewer is configured (with only
   the owner as reviewer it deadlocks publishing). Restrict deployment
   branches and tags to the protected default branch (`main`) and the
   protected tag pattern used for catalog releases; the workflow guard allows
   the default branch or a tag, and environment protection is the final gate
   for both.
2. Store an environment secret (or repository secret, though environment
   scope is preferred) named `VOICEGO_PLUGIN_SIGNING_KEY_PEM` containing the
   PKCS#8 PEM Ed25519 private key used to sign the catalog. Never commit the
   key, paste it into an issue/PR/log, or place it in repository variables.
3. Derive the matching public key from the private key (run locally, never in
   a public log):

   ```sh
   openssl pkey -in plugin-catalog-ed25519.pem -pubout -outform DER \
     | tail -c 32 | base64 -w0
   ```

   Compare the result with `VOICEGO_PLUGIN_TRUST_KEY_B64` (or the documented
   trust key). The sign job repeats this verification before signing and
   fails closed on mismatch.
4. Keep the private key inaccessible except to the protected environment.
   The workflow writes it to a temporary file outside the checkout with mode
   `0600`, uses it only for the signing step, shreds it immediately after
   signing, and also has an exit/signal `trap` that removes it on failure.

### Fixed release and lock file

- The publish workflow requires the fixed GitHub release tag `plugin-catalog`
  in `Ravino/voicego` to already exist. It never creates a release. To
  bootstrap it once (owner action):

  ```sh
  gh release view plugin-catalog --repo Ravino/voicego
  # only if it does not exist:
  gh release create plugin-catalog --repo Ravino/voicego \
    --latest=false --title "voicego plugin catalog" \
    --notes "voicego plugin catalog assets (schema-2) and frozen schema-1 index"
  ```

- `plugins/upstreams.lock.json` must be committed on the default branch and
  valid. The current lock is fully pinned: 25 entries (external engine entries
  and their voice-pack data entries plus `espeak-ng-data` and
  `newfon-rulex-data`; the legacy entries removed in ADR-0024 Phase 5 are
  absent), 5 inputs, 77 expected outputs, 0 `needs_pin`; validation with
  `--require-pinned` passes:

  ```sh
  python3 -I scripts/plugin_upstreams.py validate \
    --lock plugins/upstreams.lock.json --require-pinned
  ```

  The secret-free `verify-lock` stage runs this check and verifies every frozen
  legacy schema-1 asset (v1 index/`.sig` and the four legacy bundle/sidecar
  pairs) against the frozen inventory; the watch workflow also validates its
  lock with `--require-pinned` (a pending pin or validation failure is surfaced
  in the tracking issue and fails the run closed; if a fatal watch error
  prevents report generation, the report job still opens or updates the issue
  with a failure notice and the artifact carries diagnostics). The first
  schema-2 publish adds the new-version bundles/data assets,
  `plugin-index-v2.json(.sig)` and `SHA256SUMS` while leaving that inventory
  untouched.
- The lock pins the upstream inputs and expected outputs used to build all
  catalog artifacts, including external RHVoice engine releases
  (`rhvoice-engine`, recipe `rhvoice-engine-release-v1`) and voice-pack data
  (`rhvoice-voice-packs`, recipe `rhvoice-voice-pack-release-v1`), external
  classic eSpeak engine releases (`espeak-engine`, recipe
  `espeak-engine-release-v1`) and voice-pack data (`espeak-voice-packs`,
  recipe `espeak-voice-pack-release-v1`), external Piper engine releases
  (`piper-engine`, recipe `piper-engine-release-v1`) and model data
  (`piper-voice-packs`, recipe `piper-model-release-v1`; the archives stay
  hosted on the engine repository `voicepacks-v1` release, Option B), and
  external `piper-streaming-engine`/`piper-streaming-voice-packs` entries.
  The obsolete legacy entries (`rhvoice-source`, `rhvoice-data`,
  `espeak-native-source`, `espeak-data`, `piper-models`,
  `piper-streaming-source`, `piper-streaming-models`) and their recipes were
  removed in ADR-0024 Phase 5. The lock also pins `espeak-ng-data` (recipe
  `espeak-ng-data-build-v1`), `newfon-rulex-data` (recipe
  `newfon-rulex-data-build-v1`), the Granit, Lumen, Vesper, Zarya, Kadet, Largo
  and Tremola voice-pack release assets pinned from each repository's
  `voicepacks-v1` release (recipes `granit-voice-pack-release-v1`,
  `lumen-voice-pack-release-v1`, `vesper-voice-pack-release-v1`,
  `zarya-voice-pack-release-v1`, `kadet-voice-pack-release-v1`,
  `largo-voice-pack-release-v1` and `tremola-voice-pack-release-v1`), native sources for the Debian 11 bundle
  builds, and piper model digests. Pinned outputs carry real SHA-256/size
  values computed from reproducible builds; `needs_pin` is not accepted by the
  resolver or catalog builder in the 2.8 pipeline. Pin refresh uses
  `scripts/pin_plugin_inputs.py --write-lock` only after reviewing the diff;
  never invent a hash or fabricate an upstream pin.
- Missing, unpinned, tampered, ambiguous or unsafe input downloads fail closed
  in every stage. Resolution uses
  `scripts/resolve_plugin_inputs.py data|native` into a content-addressed cache
  and writes `resolution.json` only with `--metadata-out`; every stage that
  needs resolved inputs resolves or re-verifies them itself from the same lock.
- License metadata in the catalog and lock (for example `CC-BY-NC-ND-4.0`
  `nonfree` for `rhvoice-voice-irina` and `unknown` for other RHVoice voices
  and language data) is displayed by the CLI only. It does not gate building,
  smoke testing, signing, publishing or installation.

The workflows deliberately do not run on `pull_request`, `push` or fork refs.
They are guarded on `github.repository == 'Ravino/voicego'` and on the
canonical default branch (publish also permits a tag ref).

## External engine repositories (granit, lumen, vesper, zarya, kadet, largo, tremola, newfon)

External engine releases are pinned and consumed without a local Rust/source
checkout in the main repository:

- **Lock entry.** `plugins/upstreams.lock.json` supports
  `kind: "engine"` with strict `engine` metadata (`name`, `version`, `c_abi
  {major, minor}`, `header_sha256`, sorted `supported_arches`, `min_glibc`)
  and one pinned artifact per arch (`id`, `arch`, `archive`, `url`, `sha256`,
  `size`). The initial entry is `granit-engine`: `Ravino/voicego-engine-granit`
  `v0.1.0`, commit `8a58f03158e6bef11410dc337468bc3546e8bc45`, artifacts
  `granit-tts-0.1.0-linux-{amd64,arm64}.tar.gz`; the release also ships
  `.sha256`/`.manifest.json` sidecars. `lumen-engine`
  (`Ravino/voicego-engine-lumen` `v0.1.2`), `vesper-engine`
  (`Ravino/voicego-engine-vesper` `v0.1.1`), `zarya-engine`
  (`Ravino/voicego-engine-zarya` `v0.2.0`), `largo-engine`
  (`Ravino/voicego-engine-largo` `v0.2.0`), `kadet-engine`
  (`Ravino/voicego-engine-kadet` `v0.1.0`), `tremola-engine`
  (`Ravino/voicego-engine-tremola` `v0.1.2`) and `newfon-engine`
  (`Ravino/voicego-engine-newfon` `v0.1.0`) use the same contract. Their data
  lock entries `lumen-voice-packs`, `vesper-voice-packs`,
  `zarya-voice-packs`, `largo-voice-packs`, `kadet-voice-packs` and
  `tremola-voice-packs` pin six Lumen VGTTSIX1 packs, two Vesper VSPK1 banks,
  one Zarya Sonya pack (meta.tsv/unitdb.dat/samples.pcm), two Largo LGP1 packs
  (Lina/Dan, 44000 Hz), one Kadet Egor pack (meta.tsv/pack.json/units.pcm) and
  one Tremola full ten-voice pack (meta.tsv/pack.json/manifest.json/voice.pcm)
  from each upstream `voicepacks-v1` release; `build_engine_voice_assets.py`,
  `build_zarya_voice_assets.py`, `build_largo_voice_assets.py`,
  `build_kadet_voice_assets.py`, `build_tremola_voice_assets.py` and
  `pin_voicepack_release.py` reproduce and verify them. `source_url` must be the exact release
  tag URL and artifact URLs must be exact `releases/download/<ref>/<archive>`
  paths. `plugins/build-revisions.json` pins each external engine's current
  plugin version to the same engine commit; `plugin_build_revisions.py
  check-lock --engine <engine> --repo .` enforces the cross-check in
  `verify-lock`.
- **Release layout normalization.** Upstream tarballs may include a CLI,
  shared libraries, docs and tools. `resolve_plugin_inputs.py engine` reads
  only the contract header, staticlib (`lib<engine>_tts.a` at top level or
  `lib/`), declared `runtime_libs`, dictionaries (`dicts/*.tsv`, or
  `dicts/*.txt` for Kadet), top-level licenses and, for Newfon,
  `licenses/*.txt`; everything else is ignored after archive safety
  validation. `engine_staticlib_audit.py` verifies header SHA-256, C ABI
  major/minor, ELF64 little-endian relocatable members for the requested
  arch, no undeclared `.so`/stray ELF files, and GLIBC/GLIBCXX/CXXABI floors
  (`min_glibc`, builder GLIBCXX 3.4.28, CXXABI 1.3.12). Declared runtime
  libraries are validated for SONAME, ELF64 machine, empty/`$ORIGIN` RUNPATH,
  no RPATH, non-glibc `DT_NEEDED` closure and version floors. Static-only
  engines link the staticlib into the plugin bundle with `-static-libgcc` and
  never stage an upstream `.so`.
- **Engine contracts (`scripts/engine_contracts.py`).** Engine build metadata
  is one allowlist keyed by engine ID, extended additively for ADR-0024 with
  `c_name`, `runtime_libs` and `link_flags`:
  - `c_name` derives the header `include/<c_name>_tts.h`, staticlib
    `lib<c_name>_tts.a`, and uppercase `ABI_*` macro prefix; for example
    `piper-streaming` maps to `piper_streaming` /
    `include/piper_streaming_tts.h` / `libpiper_streaming_tts.a` /
    `PIPER_STREAMING_TTS_*` instead of using the hyphenated engine ID.
  - `runtime_libs` is the exact allowlist of shared libraries permitted under
    `lib/` in the normalized input and plugin bundle. `piper` declares
    `libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so`,
    `libonnxruntime.so`, `libstdc++.so.6`, `libgcc_s.so.1`;
    `piper-streaming` declares `libonnxruntime.so`, `libespeak-ng.so.1`,
    `libstdc++.so.6`, `libgcc_s.so.1`. The resolver and pinner fail if a
    declared library is missing and reject undeclared `lib/*.so*` archives;
    `native_bundle_common.py` and the plugin `build_bundle.py` templates stage
    only these files and link them with `-L<engine>/lib`,
    `-Wl,-rpath-link,<engine>/lib` and `-l:<soname>`.
  - `link_flags` are the per-engine CGO link flags. Existing external engines
    use `-lpthread -ldl -lm -static-libgcc`; `rhvoice` and `espeak` use the
    static C++ runtime flags validated in the Debian 11 builder
    (`-Wl,--push-state,-Bstatic -lstdc++ -lgcc -lgcc_eh -Wl,--pop-state -lm
    -lpthread -ldl`); `piper` and `piper-streaming` use the dynamic runtime
    flags (`-Wl,--no-as-needed -lm -lpthread -ldl` plus the declared library
    closure). The minimal C++ staticlib fixture run in
    `voicego-builder-debian11:2.8.0-amd64` exited 0, printed `7`, had no
    `DT_NEEDED` `libstdc++`/`libgcc_s`, and required only `GLIBC_2.14`.
  `build_native_bundles_container.sh` reads these fields from the shared
  contract CLI and routes an engine to the generic external-engine branch when
  its lock engine entry exists and its `build_bundle.py` accepts
  `--engine-dir`. ADR-0024 defines contracts for `rhvoice`, `espeak`, `piper`
  and `piper-streaming`; Phases 1-4 migrated each engine to its external
  `*-engine`/`*-voice-packs` entries, and Phase 5 removed the legacy in-repo
  lock entries, recipes and helpers. `piper-engine` + `piper-voice-packs` are
  live; the thin plugin 1.2.0 links the static `libpiper_tts.a` C ABI wrapper
  plus its five declared runtime libraries under `lib/`. `piper` model
  archives stay hosted on
  `Ravino/voicego-engine-piper` `voicepacks-v1` (Option B), so the catalog
  stages only `piper-data-manifest.json` and points data URLs at that release.
- **Pinning procedure.** On a reviewed bump run:
  `python3 scripts/pin_engine_release.py --engine granit --ref vX.Y.Z
  --commit <40-hex> --from-dir <downloaded-release-dir> --write-lock`
  (offline; omit `--from-dir` to download via GitHub API with
  `GITHUB_TOKEN`). It verifies sidecar/manifest hashes, extracts header/ABI
  values, updates the lock artifact hashes/sizes and the matching
  `plugins/build-revisions.json` pin, and refuses to reuse an already pinned
  plugin version with a different engine commit. Bump `pluginVersion` in
  `cmd/voicego-engine-granit/engine.go` when the engine commit changes.
  The publish workflow never downloads `releases/latest`; it resolves only the
  pinned lock URL and SHA-256.
- **Voice data assets.** The three Miron VGV1 voice packs (`miron16ct`,
  `miron16`, `miron11`) are published as normal release assets of
  `Ravino/voicego-engine-granit` release `voicepacks-v1`:
  `granit-voice-<pack>-1.0.0.tar.gz` archives plus `.sha256`,
  `.manifest.json`, `voicepacks-manifest.json` and `SHA256SUMS`. Lock entry
  `granit-voice-packs` (`kind: "data"`, `artifact_source: "upstream"`,
  `repo: "Ravino/voicego-engine-granit"`, `ref: "voicepacks-v1"`,
  `track_latest: true`, `release_tag_pattern: "^voicepacks-v[0-9]+$"`,
  `asset_watch: "pinned-only"`) pins each archive URL, SHA-256 and size;
  recipe `granit-voice-pack-release-v1`. `granit-engine` uses
  `release_tag_pattern: "^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$"`
  so voice-pack releases never register as a new engine version. Shared
  release index assets (`voicepacks-manifest.json`, `SHA256SUMS`) are
  immutable; when a new asset version is added alongside older archives,
  `pin_voicepack_release.py` reads a versioned
  `voicepacks-manifest-<version>.json` or the per-asset
  `<asset_id>-<version>.manifest.json` sidecars instead of rewriting them; in
  generic `asset_id` mode it also accepts mixed per-asset `asset_version`
  values for partial snapshot updates.
- **Metadata.** `plugin_catalog_metadata.py` registers `granit` as schema-2
  with `min_voicego: 2.8.1`, protocol minor 0, clean-room provenance
  (`AGPL-3.0-or-later AND (MIT OR Apache-2.0)`, engine release tag/commit,
  build recipe `granit-engine-release-v1`), runtime requirement
  `granit_voices` (`kind: "voice_data"`, `config_key: "data_path"`,
  providers catalog/user), asset kind `voice` bound to that requirement under
  root `engine_data` (layout `generic_tree` requiring `pack.ini` and
  `voice.vgv`), and three recommended assets `granit-voice-miron16ct`,
  `granit-voice-miron16`, `granit-voice-miron11` installed at `<pack>/`.
  Version-level bundle artifacts are normal signed catalog archives; the
  public release ships schema-2 `plugin.json` manifests.
- **Watch.** The same read-only watch workflow checks the `granit-engine`
  and `granit-voice-packs` releases/tags/commits and pinned asset
  names/hashes. `release_tag_pattern` selects the newest matching non-draft,
  non-prerelease release via the paginated releases API, so the
  `voicepacks-v1` release is ignored for `granit-engine` and tracked by
  `granit-voice-packs`; `asset_watch: "pinned-only"` filters release sidecars
  and unpinned assets. The issue renders engine/data bump checklists. Watch
  never writes the repository or publishes.
- **Manual publish and rollback.** `workflow_dispatch` and pin/metadata
  pushes to `main` trigger publishing; secrets stay in the protected `plugin-catalog`
  environment. `data-assets` builds the Granit voice archives and
  `granit-voice-data-manifest.json` with
  `scripts/build_granit_voice_assets.py build-catalog` from lock-pinned
  upstream assets in `build/pins/cache`; `verify-reproduce` repeats it and
  compares deterministic outputs. Smoke installs the signed granit bundle
  with the real catalog voice assets (no synthetic pack mount) and speaks all
  three voices. Published Granit voice archives and `.sha256` sidecars join
  `SHA256SUMS` on `plugin-catalog`; immutable upstream `voicepacks-v1`
  archives remain untouched. Rollback uses the prior pointer trio: download
  the `plugin-catalog-previous` artifact from the last good or failed run
  (`gh run download <run-id> --repo Ravino/voicego --name plugin-catalog-previous
  --dir build/rollback`), unpack it with
  `bash contrib/build/smoke/artifact_handoff.sh unpack
  build/rollback/plugin-catalog-previous.tar build/rollback/unpacked
  plugin-catalog-previous`, check `rollback.json` and the recorded digests, and
  upload `plugin-index-v2.json`, `plugin-index-v2.json.sig` and `SHA256SUMS`
  from `build/rollback/unpacked/plugin-catalog-previous/` to the `plugin-catalog`
  release with `gh release upload ... --clobber` (upload `SHA256SUMS` last).
  Immutable versioned archives and installed voice packs are untouched; after
  restoring pointers, re-plan or re-dispatch the publish from the restored base.

## Upstream watch workflow

### What it does

`plugin-catalog-watch.yml` polls weekly on Monday at 03:17 UTC
(`17 3 * * 1`) and on manual `workflow_dispatch`, only on the default branch
of `Ravino/voicego`. It also accepts the optional `repository_dispatch` event
`engine-release`; the payload `entry` is validated against the lock entry id
allowlist and is never shell-interpolated. The manual dispatch input `entry`
optionally limits the watch to one lock entry id (empty watches all entries;
`validate` always checks the full lock). A scheduled no-change run only
executes the lightweight watch + report/issue steps: auto-bump is skipped
unless the watch reports `changed=true`, and the watch workflow never builds
or publishes the catalog (publish runs only from a merged `main` push or
`workflow_dispatch`).

Eligible engine-release changes (changed engine entries only, no watch errors,
no pending pins, semver bump with complete added amd64/arm64 archives, no
changed bytes and no contract flags) are planned by
`scripts/plugin_catalog_bump.py`. The planner also handles changed
`kind: "data"` entries (`voicepacks-vN` immutable snapshot releases) when the
engine is listed in `configs/data-auto-bump-allowlist.json`: eligibility
requires `track_latest: true`, `asset_watch: "pinned-only"`, a
`release_tag_pattern` matching both refs, a numerically newer `voicepacks-vN`,
an unchanged engine lock entry, unchanged repo/recipe/license, preserved
existing asset IDs for non-replaced archives, and removed archives limited to
pinned superseded versions. Two report shapes are accepted:

- **Explicit added/replaced archives** (`assets_added` non-empty, as produced
  by non-pinned watchers or synthetic reports): added archive names match the
  allowlist patterns; each maps either to an existing asset ID with a strictly
  newer semver `asset_version` and its superseded archive in
  `assets_removed`, or to a new asset ID allowed by the allowlist
  `new_asset_policy` at its initial version (`1.0.0`) with no removed archive.
  Mixed per-asset versions are allowed. `assets_changed` may list the
  remaining expected archives whose per-tag release URLs mutate (validated
  against the old-tag URL).
- **Pinned-only snapshot rollover** (`assets_added` empty, as produced by a
  normal `asset_watch: "pinned-only"` watch on a new `voicepacks-vN` tag):
  the watcher hides new archive names but reports `assets_removed` (superseded
  pinned archives, possibly empty when only new voices were added) and
  `assets_changed` (the remaining pinned archives whose per-tag release URLs
  mutate). Eligibility requires removed + changed to cover exactly all pinned
  archives and every changed archive's locked URL to be the old-tag release
  URL for the allowlisted repo. Hidden added archives are verified by the
  pinner against the combined release manifest and `new_asset_policy`.

For both shapes `apply` runs
`pin_voicepack_release.py --allow-release-change --write-lock` (the rollover
path omits `--version`, so the pinner reads the active snapshot version from
the verified combined release manifest) and the pinner fails closed unless
existing allowlisted asset IDs are all present, unchanged archives stay
byte-identical with the same archive name/sha256/size (only their release URL
may change), every replaced archive gets a strictly newer semver version
(mixed per-asset versions are preserved), and any new asset ID matches
`new_asset_policy` (`id_pattern`, initial `asset_version`, archive pattern and
required manifest metadata: kind/install path/requires/language/voice profile
and a valid license/license_class/https license_url). Removed asset IDs fail
closed. `apply` verifies protected lock fields, updates the allowlisted
`*_VOICE_SOURCE_URL`/`*_VOICE_SOURCE_REVISION`/`*_VOICE_DATA_BUILD_RECIPE`/
`*_VOICE_ASSET_VERSION` metadata constants (the active/maximum snapshot
version), rewrites the optional `*_VOICE_ASSET_VERSIONS` per-asset version map
from the pinned lock artifacts, appends new voices to the configured
`voice_list_constant`/`license_map_constant` metadata tables (fail-closed on
collisions or malformed manifest metadata), updates the allowlist entry's
`tag`/`version`/`asset_ids`/`asset_versions`, and leaves plugin binary
versions and `plugins/build-revisions.json` untouched. A same-name archive
whose digest/size changed, a non-monotonic version replacement, an incomplete
URL mutation diff, an unallowlisted or malformed new asset ID, a removed asset
ID, or a license change fails closed and falls back to the manual watch
issue. The expected RHVoice rollout is therefore automatic: the engine
repository autoscan publishes `voicepacks-vN` and commits its state, watch
reports URL mutations (plus any removed superseded archive), the pinner
verifies and adds new Russian voices per policy, the auto-bump PR updates
lock/metadata/allowlist, and merging it triggers the targeted
`plugin-catalog-publish` data run for approval. The separate `auto-bump` job runs
in the `catalog-automation` environment, requires the GitHub App secrets
`CATALOG_AUTOMATION_APP_ID` / `CATALOG_AUTOMATION_PRIVATE_KEY` (App permissions:
contents write, pull-requests write, metadata read; no signing capability),
runs the engine or data pin flow, compares the engine lock's
header/ABI/supported-arches/license contract before and after engine pinning
(fail-closed for manual review), updates the engine provenance or data
metadata constants in `scripts/plugin_catalog_metadata.py`, pushes one
`auto-bump/<engine>-<ref>` branch per engine with the scoped App token and
opens/updates the PR. It never merges and never signs. New voices/models
without an allowlist `new_asset_policy`, license changes, removed asset IDs or
other non-allowlisted data changes remain on the watch issue checklist
fallback rather than being auto-bumped. If the App is not
configured, the job fails closed; the existing tracking issue is still
created/updated as the manual fallback for both ineligible and failed
auto-bump cases. Preferred setup: set the App secrets in the
`catalog-automation` environment (branch restricted to `main`) or repository
secrets, keep `plugin-catalog` environment secrets separate, and enable branch
protection requiring `ci-summary`.

The workflow default permission is `contents: read`. The watch job is
`contents: read` only and uses its read-only token for upstream API queries;
only the separate `report` job receives `issues: write`. The workflow has no
`pull_request` or `push` trigger.

1. The validate step runs
   `python3 scripts/plugin_upstreams.py validate --lock plugins/upstreams.lock.json --require-pinned`.
   It is allowed to continue on error so the report job can still notify, and
   its outcome is exposed as the `validate_ok` job output: any pending
   `needs_pin` entry, artifact or input is therefore signalled instead of
   being silently skipped.
2. The watch step runs:

   ```sh
   GITHUB_TOKEN=<read-only token> python3 scripts/plugin_upstreams.py watch \
     --lock plugins/upstreams.lock.json \
     --out build/upstreams-watch/upstreams-watch.json \
     --summary-md build/upstreams-watch/upstreams-watch.md \
     [--entry LOCK_ENTRY_ID]
   ```

   Each entry is isolated: an API/parse failure is recorded as
   `status: "error"` with its message on that entry and the remaining entries
   are still checked and reported, so a partial run still produces useful
   output. The script exits 0 for a completed walk (unchanged, changed, or
   partial with per-entry errors) and nonzero only for a malformed lock,
   unknown `--entry`, invalid API URL or other fatal argument/setup error.
   The deterministic JSON has top-level `changed` (bool), `errors` (count),
   `error_entries`, `pending_pin`, and per-entry results. The workflow requires
   all three signals (`changed`, `errors`, `pending_pin`) to be well-formed and
   fails closed if any field is absent or inconsistent.
3. The JSON and bounded, Markdown-sanitized summary are uploaded as the
   `plugin-catalog-watch` artifact with `if: always()` and 30-day retention,
   including unchanged runs and runs with per-entry errors. If the watch job
   itself fails before writing a report, a short `watch-failure.md` diagnostic
   is uploaded instead (missing files only warn; the watch job itself fails if
   no report was produced).
4. The `report` job runs when the watch job succeeds or fails (not when it is
   skipped or cancelled), even when some entries errored or lock validation
   failed. It attempts to download the artifact (a missing artifact is
   non-fatal) and maintains at most one open issue titled
   `plugin catalog upstream changes` with label `plugin-catalog-watch`:
   - If the watch job failed, `changed == true`, `errors == true`,
     `pending_pin == true`, or lock validation did not succeed, it creates an
     issue when none is open or edits the lowest-numbered open issue, closing
     any extra open issues with a consolidation comment. The body lists the
     run, commit, signal summary
     (`watch_result`/`changed`/`errors`/`pending_pin`/`lock_validate`),
     validation failure notice when applicable, and the Markdown summary or,
     for a fatal watch failure, a notice pointing to the run log and artifact
     (errors, pending pins, per-entry results; long asset lists are truncated
     with a pointer to the JSON artifact and untrusted upstream strings are
     rendered inside inline code spans). It also reminds triage to add a
     matching `plugins/build-revisions.json` pin when bumping asset/plugin
     versions.
   - After creating/updating the issue, the job fails closed (exit 1) when the
     watch job failed, `errors == true`, `pending_pin == true`, or lock
     validation failed; a plain upstream-change report updates the issue
     without failing the run.
   - When the watch job succeeded and the run is clean (`changed == false`,
     `errors == false`, `pending_pin == false`, validation succeeded), no
     issue is created or edited. If a previous open watch issue exists, it is
     closed with a short comment pointing at the clean run; this close step is
     idempotent when no open issue exists.

Watch state is the committed lock plus the tracking issue; there is no extra
state file. The report job never checks out the repository, modifies the lock,
commits, builds, signs or publishes catalog assets.

### Lock metadata used by watch

- `tag_pattern` (optional, `watched: "tags"`): regular expression matched
  against the full tag name. The default matches plain version-like tags
  (`1.52.0`, `v1.2`) and ignores non-version prefixes such as
  `android/1.48.15`; `espeak-ng-data` and `newfon-*`/`newfon-engine` carry
  explicit patterns.
  All tag pages (bounded) are scanned and matching tags are ordered by numeric
  version, never by API page order. When the entry has `commit`, the locked
  tag ref is resolved (annotated tags dereferenced) and compared with the
  pinned commit; a missing or moved tag is reported as changed.
- `asset_watch` (optional, `watched: "releases"`, upstream artifacts):
  `"all"` (default) reports added, removed and mutated release assets;
  `"pinned-only"` reports only removed or mutated pinned artifacts and ignores
  unrelated extra assets. `piper-voice-packs` and the other external
  voice-pack entries use `pinned-only` so unrelated release assets do not
  trigger churn. When the entry has `commit`, the locked release tag ref
  commit is also verified.
- Commit-pinned source entries (`kind: "source"` whose `ref` is a 40-hex
  commit, when any are present) resolve `ref` through the GitHub commits API
  and compare it with the locked `commit`; they do not request a release/tag
  endpoint.

### Data auto-bump allowlist

`configs/data-auto-bump-allowlist.json` (`schema_version` 1) is the explicit,
fail-closed allowlist for `kind: "data"` auto-bump. Each engine entry carries
`entry_id`, `engine_lock_entry`, `repo`, `recipe`, sorted unique `asset_ids`,
non-empty `archive_patterns` regexes, `metadata_constants` (all four of
`source_url`, `source_revision`, `build_recipe`, `asset_version`) and
`allow_release_change`; engines without built-in pinner metadata
(`rhvoice`, `espeak`, `piper`, `piper-streaming`) also declare `license`,
`notes`, `tag` and `version`. An optional `asset_versions` map records each
pinned asset's current version (the maximum must equal `version`), and an
optional `asset_version_map_constant` (for example RHVoice's
`RHVOICE_VOICE_ASSET_VERSIONS`) names the metadata dict mapping each asset ID
to its pinned per-asset version; auto-bump rewrites that map, the allowlist
`asset_versions`/`asset_ids`, and `RHVOICE_VOICE_ASSET_VERSION` (maximum
active snapshot version) from the verified lock after pinning. An optional
`new_asset_policy` object (`id_pattern`, initial `asset_version`, plus
optional `asset_id_prefix`, `install_path_prefix`, `kind`, `language`,
`requires`, `voice_list_constant` and `license_map_constant`; requires
`asset_version_map_constant` and `asset_versions`) explicitly enables adding
new asset IDs during a snapshot rollover. Without it, new IDs fail closed; with
it, the pinner validates the manifest ID/archive/version/metadata and the bump
applies new voice entries to the configured metadata constants. A missing or
malformed config, an unlisted data entry, or an added/removed asset outside the
allowlist fails closed (`allowlist-error`, `data-entry-not-allowlisted`,
`archive-not-allowlisted`, `new-or-ambiguous-asset-id`,
`new-asset-not-allowlisted`, `new-asset-initial-version`,
`non-bump-asset-version`, `incomplete-asset-diff`,
`unexpected-asset-url`, etc.) and falls back to the manual watch issue. In
`asset_id` mode the pinner accepts per-asset `asset_version` values for mixed
immutable snapshots (for example a single updated model alongside unchanged
archives, or RHVoice `voicepacks-v3`: `rhvoice-voice-aleksandr-hq` `1.1.0`
while the language pack and the other 22 voices stay `1.0.0`, including the
five newly auto-included voices `dasha-rus`, `lyudmila-rus`, `michal-rus`,
`ryhor-rus` and `seva`).

### Triage procedure

1. Open the tracking issue (and the failed run log plus `plugin-catalog-watch`
   artifact for a fatal watch failure). Review each entry's `status`
   (including any `error`), `locked_ref`,
   `observed_ref`, `locked_commit`, `observed_commit`, `locked_ref_commit`,
   `locked_tag_missing`, `changed`, and `assets_added`/`assets_removed`/
   `assets_changed`. The summary truncates lists to keep the issue and report
   bounded; use the JSON artifact for the full data. Entries marked
   `needs_pin` are skipped by the network watcher and listed under
   `pending_pin`; the run fails closed until a human pins them.
2. Decide whether the change or error is acceptable and record license, size,
   ABI and source provenance implications. Do not blindly update the lock from
   a workflow report.
3. Update the lock in a normal reviewed pull request. Keep identifiers sorted
   and deterministic, update pinned commits/refs and expected artifact
   SHA-256/size values, and run locally:

   ```sh
   python3 scripts/plugin_upstreams.py validate --lock plugins/upstreams.lock.json --require-pinned
   ```

   Include the reason for the bump and any new license/source metadata in the
   PR. When plugin/asset versions change, update the matching per-engine pins
   in `plugins/build-revisions.json` if needed for the catalog build.
   Never commit secrets or downloaded upstream payloads to the lock file.
4. After the PR is merged, run `plugin-catalog-watch` manually (optionally
   with `entry` to re-check one lock entry; validation still covers the whole
   lock) to confirm the lock validates and upstream is unchanged. A clean run
   automatically closes the open tracking issue with a short comment; manual
   closing is no longer required. Until then the next changed, errored or
   pending-pin run updates the same issue instead of opening a new one.

## Publish workflow

### Trigger and approval flow

`plugin-catalog-publish.yml` now follows ADR-0023: it triggers on manual
`workflow_dispatch` (`targets` default `auto`, `arches` default `amd64,arm64`,
`mode` `publish|plan-only`) and on `push` to `main` for pin/metadata/engine
version paths, guarded on the canonical repository and default branch. The
`plan` job verifies the published signed catalog/trio and remote asset metadata
via `scripts/plugin_catalog_base_release.py`/`plugin_catalog_plan.py`; reusable
`engine-build.yml` and `data-assets.yml` build only changed targets;
`catalog-tools` builds the static `voicego`/`voicegod` CLI and smoke tools per
arch (`catalog-tools-amd64`/`catalog-tools-arm64`) in parallel with the native
builds and quality gate; `quality-gate` runs in parallel with build, assemble
and smoke and is enforced as a required condition on `sign-publish`
(fail-closed: skipped only when the plan reports `core_gate=false`, otherwise
the gate must succeed); `assemble-catalog` starts as soon as its build inputs
are ready, merges untouched entries verbatim onto the verified base and
publishes a small `catalog-contract`, a positive-row `smoke-assets` artifact
(data archives and piper models), and per-arch `smoke-catalog-amd64`/
`smoke-catalog-arm64` artifacts whose engine archives are filtered to that
architecture; `smoke` runs only selected engines/arches: positive rows
download `smoke-assets` and mount the piper model directories, while negative
Debian 10 glibc rows download only their arch smoke catalog and tools (no
smoke-assets/data/models) and select an engine actually present in the staged
catalog (classic piper smoke fetches and retains only `ru_RU-irina-medium`,
while changed engines keep all published data assets in the positive smoke
download set); `reproduce-native`/`reproduce-data`/`verify-reproduce` verify
selected targets and the merged index byte-for-byte; `sign-publish` requires a
successful quality gate, assemble, reproduction and smoke, re-verifies the base
digest barrier,
archives the previous mutable trio as `plugin-catalog-previous` (30-day
rollback artifact; restore by unpacking it and uploading the trio with
`--clobber`, `SHA256SUMS` last), uploads new versioned assets no-clobber, then
re-fetches release metadata and aborts before any mutable write if the trio or
unexpected assets changed during upload, otherwise replaces the mutable trio in
deterministic order (`plugin-index-v2.json`, `.sig`, `SHA256SUMS` last) with
`--clobber`. Native rebuilds require both published architectures
(`targets=all`/partial-arch rebuilds fail closed instead of dropping an
architecture); piper native rebuilds keep current metadata model templates.
`mode=plan-only` stops after planning; an eligible push from a merged auto-bump
PR pauses at the protected `plugin-catalog` environment for signing approval.
The legacy full-run description below remains the reference checklist for
`targets=all`/manual manifests:

1. **`verify-lock` (secret-free, `contents: read`):** checks out the exact
   commit, validates `plugins/upstreams.lock.json` with
   `scripts/plugin_upstreams.py validate --require-pinned` (25 entries, 5
   inputs, 77 expected outputs, 0 `needs_pin`) plus the `piper-streaming`,
   `granit`, `lumen`, `vesper`, `zarya`, `kadet`, `largo`, `tremola` and
   `newfon` build-revision lock cross-checks, and checks that every frozen
   legacy schema-1 asset on the fixed release (v1 `plugin-index.json`/`.sig` and
   the `espeak-1.0.0`, `rhvoice-1.0.1`, `piper-1.0.0`, `newfon-0.3.0` bundles
   with `.sha256` sidecars) is present and matches the frozen inventory
   byte-for-byte. No secret is available at this stage.
2. **`build-native` (secret-free, matrix over engines and arches):** resolves
   each engine's pinned native source tree (`resolve_plugin_inputs.py native`
   for source/data engines, `resolve_plugin_inputs.py engine --engine <name>
   --arch ...` for the external staticlib releases) and builds RHVoice, classic
   eSpeak, espeak-ng, piper, piper-streaming, newfon, granit, lumen, vesper,
   zarya, kadet, largo and tremola for `amd64` (on `ubuntu-24.04`) and `arm64`
   (on `ubuntu-24.04-arm`) — 26 matrix rows — inside the digest-pinned Debian 11
   (glibc 2.31) container
   (`contrib/build/builder-images.lock`, `--network none`, `--read-only`
   workdir mount). It builds the native libraries and cgo engine plugins,
   emits schema-2 bundles (classic espeak 1.1.0, RHVoice 1.1.0, piper 1.2.0
   external staticlibs, espeak-ng 1.0.0, newfon 0.6.0 external staticlib,
   kadet 1.0.0 external staticlib, tremola 1.0.2 external staticlib) and the
   schema-2 `granit`
   1.0.0 pilot bundle (pinned
   `libgranit_tts.a`, static `-static-libgcc`),
   runs `scripts/elf_audit.py` to produce
   `*.host-requirements.json` and ELF audit reports, and performs a
   reproducibility double build that must be byte-identical. It resolves the
   engine's pinned build revision with `scripts/plugin_build_revisions.py
   resolve --engine "${ENGINE}" --repo .` and passes it to the container
   builder as `--revision` (never `${GITHUB_SHA}`), so archives of the same
   plugin version reproduce byte-identically on later commits. Only unsigned
   bundles, sidecars and audit reports are uploaded as artifacts; no signing
   key reaches this stage.
3. **`build-data-and-catalog` (secret-free):** resolves the pinned data inputs
   (RHVoice `voicepacks-v3` language + 23 voice assets with per-asset versions
   verified and deterministically repacked by `build_rhvoice_voice_assets.py`,
   classic
   eSpeak `voicepacks-v1` data verified and deterministically repacked by
   `build_espeak_voice_assets.py`, Piper `voicepacks-v1` model archives
   verified and deterministically repacked by `build_piper_voice_assets.py`
   into `piper-data-manifest.json` with URLs left on the engine release,
   `espeak-ng-data`, `newfon-rulex-data`, and the Granit, Lumen, Vesper,
   Zarya, Kadet, Largo and Tremola voice-pack release archives), runs the
   deterministic data recipes (`rhvoice-voice-pack-release-v1`,
   `espeak-voice-pack-release-v1`, `piper-model-release-v1`,
   `espeak-ng-data-build-v1`,
   `newfon-rulex-data-build-v1`, `granit-voice-pack-release-v1`,
   `lumen-voice-pack-release-v1`, `vesper-voice-pack-release-v1`,
   `zarya-voice-pack-release-v1`, `kadet-voice-pack-release-v1`,
   `largo-voice-pack-release-v1`, `tremola-voice-pack-release-v1`), validates
   every data manifest (`rhvoice-data-manifest.json`,
   `espeak-data-manifest.json`, `piper-data-manifest.json`,
   `granit-voice-data-manifest.json`, `lumen-voice-data-manifest.json`,
   `vesper-voice-data-manifest.json`, `zarya-voice-data-manifest.json`,
   `kadet-voice-data-manifest.json`, `largo-voice-data-manifest.json` and
   `tremola-voice-data-manifest.json` included) and archive digest/size, and
   assembles the unsigned schema-2 catalog with
   `scripts/build_plugin_catalog.py --engines
   rhvoice,piper,newfon,espeak,espeak-ng,piper-streaming,granit,lumen,vesper,zarya,kadet,largo,tremola`
   and the per-engine data-manifest inputs (`--data-manifest <engine>=...`),
   passing per-arch `--bundle ENGINE:ARCH=...` and `--host-requirements`
   inputs, `--require-pinned-revisions`
   (pins resolved from
   `plugins/build-revisions.json` by each engine's bundle version; no
   `--revision "${GITHUB_SHA}"`), and verifying the stage with
   `verify_stage.py --arch amd64,arm64`. Every version bundle asset must
   carry `host_requirements`; a missing sidecar or `needs_pin` fails closed, as
   does a missing or malformed revision pin or an explicit `--revision`.
   It also runs `make gate`, builds the `voicego` CLI/daemon and smoke tools
   per arch with the configured public trust key/key id, and uploads the
   unsigned catalog, data archives, CLI and staged inputs for later stages.
4. **`smoke` (secret-free, distro matrix, fail blocks publish):** runs the
   lock-pinned images from `contrib/build/smoke-images.lock` in isolated
   containers with `--network none`, read-only root, a `2g` exec-allowed
   `/tmp` tmpfs, a scratch home under `/tmp/vg-smoke`, no audio
   devices/host D-Bus/production paths, and an ephemeral signed local catalog
   generated under `$RUNNER_TEMP` with `--require-pinned-revisions` (the
   private test key is shredded by trap; asset installs refuse unsigned
   catalogs). It checks installed engine
   binaries resolve only bundle `$ORIGIN/lib` libraries, installs staged
   bundles/assets through a loopback asset server, and runs short null-sink
   synthesis checks (including absent-key seeds, default voice/language,
   newfon with and without `newfon-rulex-data`, classic espeak with
   `espeak-data`, RHVoice with its language and voices, espeak-ng with
   `espeak-ng-data`, granit with the three
   recommended catalog voice assets,
   kadet with the recommended `kadet-voice-egor` pack, tremola with the
   recommended `tremola-voice-full` pack, and a single reload). The matrix is per arch: on `amd64`
   Debian 11/12/13, Ubuntu 20.04/22.04/24.04, Mint 21/22 and Arch; on `arm64`
   Debian 11/12/13 and Ubuntu 20.04/22.04/24.04 (Mint and Arch arm64 rows are
   omitted, Mint smoke remains amd64-only). A negative job on Debian 10
   (glibc 2.28) per arch verifies that incompatible bundles are listed as
   incompatible with unmet reasons and installation refuses before download.
   Any smoke failure blocks signing and publication. Piper model assets
   declare arch-neutral `host_requirements` (`any`/`any`) and are mounted for
   every positive row; the classic piper smoke fetches only the recommended
   `ru_RU-irina-medium-1.1.0.tar.gz` archive from the engine repository
   `voicepacks-v1` release, while the smoke catalog rewriter keeps external
   model descriptors off the local catalog asset server. The three models
   added in the 2.8-line refresh use the `universal` variant while the two
   existing models keep their `linux-amd64` label.
5. **`sign-publish` (protected `plugin-catalog` environment, `contents: write`):**
   requires human reviewer approval and the environment secret. It downloads
   the staged artifacts, resolves the pinned inputs again, reproduces the data
   assets and unsigned catalog with `--require-pinned-revisions`, and
   re-verifies the staged contract (bundle hashes/signatures, data asset
   equality, frozen legacy inventory handling) before signing.
   It writes the PKCS#8
   Ed25519 private key from `VOICEGO_PLUGIN_SIGNING_KEY_PEM` to a fresh `0600`
   file outside the workspace, derives the public key and compares it with
   `VOICEGO_PLUGIN_TRUST_KEY_B64` (and `VOICEGO_PLUGIN_TRUST_KEY_ID`, default
   `voicego-catalog-2026`), then signs `plugin-index-v2.json` over
   `voicego-plugin-index-v2\n` (and each unsigned inner manifest) with
   `scripts/build_plugin_catalog.py --require-pinned-revisions --publish`. It independently verifies the
   signed catalog with the public key and built CLI, uploads new versioned
   bundles/archives and `.sha256` sidecars without `--clobber` (byte-identical
   existing assets skipped, differing ones refused), replaces only the
   mutable `plugin-index-v2.json`, `plugin-index-v2.json.sig` and
   `SHA256SUMS` pointers, and shreds the temporary key immediately afterwards.
   Post-upload verification re-checks every release digest/size and confirms
   the frozen legacy inventory bytes are unchanged. The stage refuses frozen
   schema-1 or colliding upload names, verifies the frozen assets against the
   recorded inventory and never deletes older versioned archives.

The 2.8.0 workflow implemented all five jobs. Local verification covered what
does not need hosted runners: YAML parsing and shell syntax of all `run:`
blocks, the ephemeral signed smoke catalog (`SMOKE_CATALOG_OK key_id=smoke-ephemeral
engines=4 urls=26 rewritten_models=2`), a staged signed/unsigned contract check
with real artifacts (`STAGE_OK engines=rhvoice,espeak,piper,newfon signed=true
native_root=yes`), and the full 10-image smoke matrix (see "Status and
release checklist"). The workflow then ran green on GitHub-hosted runners (run
51449613263, 2026-12-24), covering image pulls, artifact passing, environment
approval and release upload; independent verification is recorded in
`docs/reports/2026-12-24-test-published-v2-catalog.md`. The 2.8-line refresh
keeps the same five jobs, adds the `arm64` matrix rows, `espeak-ng`, the
`newfon` data-asset split and `piper-streaming`; it was published by run
51640619043 on 2026-12-24 (see "Manual publish procedure"). The
2026-12-27 granit pilot adds the external engine lock/resolver/pin/audit flow
and the external engine matrix, extended to lumen, vesper, zarya, kadet,
largo and tremola, plus the external newfon 0.6.0 engine, with a 26-row native
matrix; see "External engine repositories (granit, lumen, vesper, zarya, kadet,
largo, tremola, newfon)" above. The public catalog ships granit, lumen, vesper,
zarya, kadet, largo and tremola as schema-2 entries with recommended voice data assets pinned from
their `voicepacks-v1` releases.

### Adding or bumping a plugin version

1. **Bump the source version.** Change the engine's plugin version (and any
   catalog metadata that tracks it) in the same reviewed change.
2. **Add the pin.** Add `revisions.<engine>.<new_version>` with the intended
   40-lowercase-hex source revision to `plugins/build-revisions.json` and
   commit it before the first publish. Never edit the pin of an already
   published version; publish a new version instead.
3. **Build and verify.** Run the catalog build with
   `--require-pinned-revisions` (locally or via the workflow stages) and check
   `scripts/plugin_build_revisions.py resolve --engine E --repo DIR` prints
   the pin. A prebuilt classic-espeak archive must carry the same revision in
   `plugin.json.source.revision`. Explicit `--revision` is local/test only.
4. **Publish.** Dispatch `plugin-catalog-publish.yml`; all catalog builds run
   fail-closed with `--require-pinned-revisions`, and existing versioned
   release assets are only accepted when byte-identical.

### Manual publish procedure

1. Ensure the lock PR and any catalog-affecting changes are merged on the
   default branch, the release `plugin-catalog` exists, the environment
   protection and secret are configured, and the repository variables point
   to the intended public key/key id. Check that the release still has its
   frozen legacy schema-1 assets (v1 `plugin-index.json`/`.sig` and the four
   `espeak-1.0.0`, `rhvoice-1.0.1`, `piper-1.0.0`, `newfon-0.3.0` bundle/sidecar
   pairs); publish fails if any is missing or changed. Every engine/plugin
   version to be published must have a pin in `plugins/build-revisions.json`
   (the catalog builds fail closed otherwise).
2. For the 2.8-line refresh, publish the voicego 2.8.1 core release before the
   catalog so `min_voicego: 2.8.1` gated entries are installable. The published
   catalog gates `newfon` 0.5.0 and `espeak-ng` 1.0.0 on `min_voicego: 2.8.1`,
   and the refreshed index no longer emits `newfon` 0.4.0, so 2.8.0 hosts must
   upgrade core to install or update either.
3. Dispatch `plugin-catalog-publish` on the intended commit/ref:

   ```sh
   gh workflow run plugin-catalog-publish.yml --repo Ravino/voicego --ref main
   ```

   (Use the intended protected tag ref when publishing from a tag.) Follow the
   run in Actions. Do not approve the `plugin-catalog` environment deployment
   until you have inspected all secret-free stage results, their artifacts,
   the commit SHA, the pinned lock inputs and generated data manifests, and
   the generated bundle inputs for both `amd64` and `arm64`.
4. After approval, confirm all steps pass and download/retain the
   `plugin-catalog-signed` artifact and `SHA256SUMS`. Verify independently
   from the published release using a release CLI and the public trust key:

   ```sh
   mkdir -p /tmp/voicego-catalog-check
   gh release download plugin-catalog --repo Ravino/voicego \
     --pattern plugin-index-v2.json --pattern plugin-index-v2.json.sig \
     --pattern SHA256SUMS --dir /tmp/voicego-catalog-check
   printf '%s\n' '{"key_id":"voicego-catalog-2026","public_key":"<base64-public-key>"}' \
     > /tmp/voicego-catalog-check/trust.json
   voicego plugin search \
     --index /tmp/voicego-catalog-check/plugin-index-v2.json \
     --trust-key /tmp/voicego-catalog-check/trust.json --json
   voicego plugin info piper \
     --index /tmp/voicego-catalog-check/plugin-index-v2.json \
     --trust-key /tmp/voicego-catalog-check/trust.json
   ```

   Confirm `plugin-index-v2.json.sig`, all engine and data archives, their
   `.sha256` sidecars and `SHA256SUMS` are present, and that the frozen legacy
   inventory (`plugin-index.json`, `plugin-index.json.sig`, the four legacy
   bundles and their `.sha256` sidecars) was not modified. Keep the
   workflow artifact, data manifests and `SHA256SUMS` with the release record.

### Rollback and incident notes

- **Bad catalog or signature:** fix the input/commit, then re-run the publish
  workflow from the last good commit. The publish step replaces only the
  mutable schema-2 catalog pointers (`plugin-index-v2.json`,
  `plugin-index-v2.json.sig`, `SHA256SUMS`) after local verification; it
  never overwrites existing versioned archives or sidecars with `--clobber`.
  If a published versioned archive is bad, publish a corrected asset under a
  new immutable version (with its own `plugins/build-revisions.json` pin)
  rather than replacing the old one. Never change a pin for an already
  published version. Do not delete older
  versioned archives: pinned installs (`voicego plugin install
  <name>@<version>`) and cached downloads may still reference them.
- **Stale draft publisher instructions:** earlier drafts of this runbook
  described `gh release upload --clobber` for all schema-2 assets and also
  described a hand-rolled uploader in the workflow. That is not what the
  workflow does now: after a secret-free preflight, it uses the builder
  contract `build_plugin_catalog.py --signing-key PATH --publish`; `--clobber`
  is limited to the three mutable catalog pointers above, and an existing
  versioned asset that differs from the built artifact fails closed without
  overwrite.
- **Bad lock pin:** revert or correct the lock via a reviewed PR and re-run
  watch; do not hand-edit workflow artifacts or force-edit a published
  catalog index without a new signed build.
- **Compromised or mismatched signing key:** stop approving the
  `plugin-catalog` environment, disable the workflow if necessary, rotate the
  keypair and public trust key according to §8.5 of
  [`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md), update both repository
  trust-key variables and the released CLI trust embedding, and publish a new
  signed catalog. The workflow fails closed if the derived key does not match
  the configured public key.
- **Frozen schema-1 impact:** if any frozen legacy schema-1 asset (v1
  `plugin-index.json`/`.sig` or the `espeak-1.0.0`, `rhvoice-1.0.1`,
  `piper-1.0.0`, `newfon-0.3.0` bundles/sidecars) is unexpectedly changed or
  missing, treat it as an incident with the owner. Restore the exact original
  bytes from a known backup/checksum; never regenerate or replace them as part
  of normal catalog publishing, and bump a schema-2 bundle version instead of
  colliding with a frozen name. V1 retirement is a separate explicit release
  decision after the 2.7.x upgrade window.
- **Watch issue stuck open:** the report job edits the lowest-numbered open
  issue and closes duplicates. If the API call fails, the workflow run fails
  and the previous issue remains; fix token/permissions or API rate limiting
  and re-dispatch. Watch never changes repository state.

## Asset hosting policy

Default policy for this phase:

- External model/data assets are referenced by immutable upstream URLs where
  the lock pins them (for example, versioned release assets with recorded
  SHA-256/size); the catalog build does not silently fetch or mirror them.
  Granit voice packs are the deliberate exception: they are deterministically
  repacked from lock-pinned `voicepacks-v1` archives and hosted on
  `plugin-catalog` with verified `.sha256` sidecars.
- The engine bundles built by this repository and data archives built by the
  workflow from lock-pinned upstream inputs (RHVoice language/voices, classic
  eSpeak data, `espeak-ng-data`, `newfon-rulex-data` and the three Granit
  voice packs), with their `.sha256`
  sidecars, are hosted on the fixed
  `plugin-catalog` release tag with URL base
  `https://github.com/Ravino/voicego/releases/download/plugin-catalog/`,
  alongside the schema-2 catalog `plugin-index-v2.json`, its `.sig`, and
  `SHA256SUMS`. Versioned archive and sidecar names (`<engine>-<version>-linux-<arch>.tar.gz`
  for per-arch bundles; piper model assets declare `any`/`any`, and the three
  added models use the `universal` variant) are
  immutable; existing
  assets are only accepted when byte-identical, and old archives remain for
  pinned installs. The per-`(engine, plugin_version)` pins in
  `plugins/build-revisions.json` keep rebuilt archives byte-identical across
  commits, so immutability does not depend on the publishing commit. The
  frozen legacy schema-1 inventory is exempt from
  schema-2 `SHA256SUMS` coverage, must remain byte-identical, and its names
  cannot be reused by schema-2 output. Only `plugin-index-v2.json`,
  `plugin-index-v2.json.sig` and `SHA256SUMS` are mutable catalog pointers.
- Mirroring upstream assets to `plugin-catalog` (or another controlled host)
  is optional and deferred. Any future mirror must preserve byte-identical
  checksums, record provenance/license metadata, keep old URLs working or
  coordinate a migration, and account for bandwidth and availability. Catalog
  entries must continue to point at immutable URLs rather than mutable
  branch/head URLs.

## Status and release checklist

As of 2026-12-23, the tree includes the 2.8 implementation: digest-pinned
Debian 11 (glibc 2.31) container builds and builder-image lock, native
`$ORIGIN/lib` bundles, `scripts/elf_audit.py`, host-requirements sidecars,
deterministic archives, real fully pinned upstream lock entries (now 25
entries, 5 inputs, 77 expected outputs, 0 `needs_pin`),
`pin_plugin_inputs.py`/`resolve_plugin_inputs.py`, host-compatible selection,
the CLI install/filter/asset-view flow, and the five-stage
`plugin-catalog-publish.yml` with `contrib/build/smoke-images.lock`, the
`contrib/build/smoke/` helpers and the smoke scripts. Local 2.8 e2e checks
cover ELF audit negatives, lock fail-closed behavior, archive/catalog
determinism and frozen legacy schema-1 inventory bytes and collision checks.

As of 2026-12-24, the tree also includes the 2.8-line refresh (ADR-0019
Addendum 1, core 2.8.1; published 2026-12-24 in run 51640619043): the
`espeak_ng_data` layout
validator and `data` requirement kind, binding seeds replacing blank or
placeholder template keys, data-requirement path checks and a 2.8.1
development-host fallback; catalog classic `espeak` 1.0.2 with `espeak-data`
1.0.1 (recommended, built from Debian eSpeak 1.48.15+dfsg-4), `espeak-ng` 1.0.0
with `espeak-ng-data` 1.0.0 (recommended) and schema-2 `newfon` 0.5.0 with
`newfon-rulex-data` 0.5.0
(optional, installed at `rulex`, seeding `data_path`; `use_rulex` defaults to
`false`); three curated piper models with `recommended: false`; and
`amd64`+`arm64` catalog artifacts and smoke rows (Mint smoke amd64-only;
the three added piper models use the `universal` variant). The refreshed catalog gates `newfon`
0.5.0 and `espeak-ng` 1.0.0 on `min_voicego: 2.8.1`; core release `arm64`
packages ship from the 2.8-line release (`release.yml` builds `amd64` and
`arm64`; Arch packages remain `x86_64`-only). The 2.8-line
smoke rows and `piper-streaming` 1.0.0 were published by run 51640619043 on
2026-12-24 on GitHub-hosted runners (all stages green). The 2.8.1 line also pins
per-`(engine, plugin_version)` build revisions in
`plugins/build-revisions.json` (ADR-0019 Addendum 2): `build-native` resolves
the pin with `plugin_build_revisions.py` and all catalog builds use
`--require-pinned-revisions` instead of `--revision "${GITHUB_SHA}"`.

Verified locally (2.8.0, amd64):

- The isolated smoke matrix was run against the ten digest-pinned images with
  `--network none`, container-local asset server, ephemeral signed catalog and
  scratch under `build/smoke`. All nine positive distros (Debian 11/12/13,
  Ubuntu 20.04/22.04/24.04, Mint 21/22, Arch) passed `SMOKE_OK` with piper
  fresh install, catalog-seeded `default_voice`/`default_language` (empty
  default `models_path`), SSIP synthesis and PCM (`piper=tested`); Debian 10
  (glibc 2.28) returned `NEGATIVE_OK`, refusing before download for unmet
  glibc. One initial Debian 12 piper conformance probe hit the 10 s
  first-chunk bound under heavy host load; the preserved failing log and the
  passing rerun are recorded in `docs/reports/2026-12-23-linux-2.8-smoke.md`.
- Host libc probing now resolves symlinked libc paths (needed on Debian
  11/12, Ubuntu and Mint); piper's distributed `piper.example.toml` leaves
  `default_voice`/`default_language` commented so absent-key seeds apply (and
  the piper install-test fixture uses schema-2 `plugin.json`); the non-purge
  remove + reinstall asset overlay fix was re-verified with a signed local
  catalog and isolated null-sink daemon
  (`docs/reports/2026-12-23-test-2.8-e2e.md`).

Verified on GitHub-hosted runners (2026-12-24):

- `plugin-catalog-publish.yml` run 51449613263 on commit `69ac131` passed all
  stages: `verify-lock`, `build-native`, `build-data-and-catalog`, the
  `smoke` matrix and protected `sign-publish`. The `plugin-catalog` release then
  served the signed schema-2 `plugin-index-v2.json(.sig)` with 24 release-hosted
  assets (espeak 1.0.1, rhvoice 1.0.2, piper 1.1.0, newfon 0.4.0 and
  language/voice/data assets) plus `SHA256SUMS` (50 entries), alongside the 10
  unchanged frozen legacy schema-1 assets. Independent verification with a
  static CLI and the public trust key is recorded in
  `docs/reports/2026-12-24-test-published-v2-catalog.md`.
- `release.yml` run 51453667722 published the `voicego-v2.8.0` release.
- `plugin-catalog-publish.yml` run 51640619043 passed all stages and published
  the refreshed signed schema-2 catalog including `piper-streaming` 1.0.0 and
  its five model assets (`plugin-index-v2.json` SHA-256
  `b9f7c26798e21e955ed596618f046048142e15db1a0db508dcce91121c3814c8`);
  independent verification is recorded in
  `docs/reports/2026-12-24-catalog-publish-verification.md`.
- `plugin-catalog-publish.yml` run 53135328684 (2027-01-01) passed the targeted
  `engine:piper-streaming,data:piper-streaming` plan, native double build,
  external voice-pack data verification, piper-streaming contract/real tests,
  quality gate, assembled-catalog reproduction and full smoke matrix, then
  signed and published the schema-2 catalog (`plugin-index-v2.json` SHA-256
  `bf37605f26e8629b4531947dafbdfa469c4eaa04f582f2a965ed224bb8d1ad40`, 229 release assets, 150 SHA256SUMS lines). Independent verification
  confirmed the Ed25519 signature, immutable no-clobber publish, unchanged
  unrelated engine entries and frozen legacy assets, new `piper-streaming`
  1.1.0 amd64/arm64 bundles, external `voicepacks-v1` data provenance/URLs,
  and a clean post-publish plan.
- `plugin-catalog-publish.yml` run 53270147969 (2027-01-02,
  `workflow_dispatch` `engine:tremola,data:tremola`) passed the optimized
  parallel pipeline: lock pins, targeted plan, quality gate, native double
  build, external voice-pack data verification, assembled-catalog
  reproduction, smoke matrix and protected `sign/publish`. It published 6 new
  immutable assets and 3 verified mutable metadata replacements
  (`plugin-index-v2.json` SHA-256
  `522cf35b99461499d0c569ae7300406d8674655fec491737137e031d54cf37f7`,
  247 release assets, 160 SHA256SUMS lines). Independent verification confirmed
  the Ed25519 signature, unchanged unrelated engine entries and frozen legacy
  assets, unchanged 1.0.1/1.0.0 archives, `tremola` 1.0.2 amd64/arm64 and
  15-file `tremola-voice-full` 1.0.2 (`dicts/en_front.bin`), and a clean
  post-publish plan. Wall time 535 s (8.9 min) / 31.2 job-min, including a
  41 s runner queue; the critical path was quality gate (400 s) + sign/publish
  (51 s), versus the 14.3 min / 36.7 job-min piper baseline.

- **ADR-0024 Phase 5 cleanup (2027-01-01):** the frozen legacy lock
  entries (`rhvoice-source`, `rhvoice-data`, `espeak-native-source`,
  `espeak-data`, `piper-models`, `piper-streaming-source`,
  `piper-streaming-models`), legacy recipes/builders/installers and
  dual-accept fixtures were removed; `plugins/upstreams.lock.json` now has 25
  entries, 5 inputs, 77 expected outputs, 0 `needs_pin`. `espeak-ng` stays
  in-repo as the default engine. The cleanup does not change the desired
  published catalog state (`plugin_catalog_plan.py` reports
  `has_changes=false` against the current catalog) and no publish was
  triggered for it. New CI baseline measurements alongside the original full
  baseline run 52931146459 (73.2 min / 197.6 job-min): targeted publish runs
  on GitHub-hosted runners (GitHub Actions run API timestamps): `espeak` run
  53051025754 11.1 min wall / 26.2 job-min; `rhvoice` run 53118183137
  12.1 min / 27.9 job-min; `piper` run 53127173337 14.3 min / 36.7 job-min;
  `piper-streaming` run 53135328684 11.6 min / 35.1 job-min; `tremola` run
  53270147969 (optimized pipeline, 2027-01-02) 8.9 min / 31.2 job-min (535 s
  including 41 s runner queue; critical path quality gate 400 s + sign/publish
  51 s).

Operational notes for future publishes:

- Build and smoke stages never receive the signing secret; only the protected
  `sign-publish` stage does. Each publish verifies the frozen legacy schema-1
  inventory (10 assets) remains byte-for-byte unchanged and rejects colliding
  upload names. Verify independently from the published release with the built
  CLI and public trust key after upload. The `plugin-catalog` environment
  protection, the `VOICEGO_PLUGIN_SIGNING_KEY_PEM` secret and the matching
  `VOICEGO_PLUGIN_TRUST_KEY_ID`/`VOICEGO_PLUGIN_TRUST_KEY_B64` variables are
  configured; changing keys requires a maintainer update of those settings.
- `make gate` runs with `TEST_TMP_ROOT=/tmp/vg` on hosted runners because the
  checkout workspace path is too long for the short AF_UNIX test-socket root
  required by `scripts/with_test_tmp.sh`. The canonical checkout-local form is
  `make gate TEST_TMP_ROOT=build/.rt`; use that on a short local checkout.
- The conformance 10 s first-chunk bound in the piper smoke check remains a
  potential flake source under heavy host load; each CI smoke matrix job runs
  on a dedicated runner. Catalog license metadata remains display-only;
  `unknown` or `nonfree` values do not gate build, smoke, signing or
  publishing.
- Watch change/error detection depends on the top-level boolean `changed` and
  the `errors`/`error_entries` and `pending_pin.total` fields in
  `scripts/plugin_upstreams.py watch` JSON; if the script schema changes,
  update the workflow, the fail-closed parser and
  `scripts/test_plugin_catalog_watch_workflow.py` together.
