# Plugin catalog CI automation and release runbook

This runbook covers the ADR-0019 Phase 4 automation for the voicego plugin
catalog:

- `.github/workflows/plugin-catalog-watch.yml` — read-only upstream watch and
  single-issue tracking;
- `.github/workflows/plugin-catalog-publish.yml` — manual, protected build,
  sign, verify and publish of the schema-2 catalog.

Both workflows are authored and YAML/shell-syntax validated, but have not yet
run on GitHub-hosted runners. The Phase 3 reproducible baseline container and
smoke-container matrix is not implemented yet (see
[Phase 3 gaps](#phase-3-gaps-and-first-run-checklist)); the workflows currently
use an `ubuntu-24.04` runner placeholder.

The frozen schema-1 catalog (`plugin-index.json` and
`plugin-index.json.sig`) is retained unchanged for shipped 2.7.x clients.
Nothing in these workflows builds, replaces, deletes or uploads those files.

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

### Signing key and protected environment

1. Create a GitHub environment named `plugin-catalog` in **Settings →
   Environments**. Add at least one required reviewer and a wait timer if
   desired. Restrict deployment branches and tags to the protected default
   branch and the protected tag pattern used for catalog releases; the
   workflow guard allows the default branch or a tag, and environment
   protection is the final gate for both.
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
  valid. Both publish jobs run the lock validator before any build or data
  fetch, and the watch workflow validates its lock as well:

  ```sh
  python3 scripts/plugin_upstreams.py validate --lock plugins/upstreams.lock.json
  ```

- The lock must also pin the upstream data inputs used to build the catalog
  data assets. The RHVoice entry uses recipe `rhvoice-data-build-v1` or id
  `rhvoice-data`/`rhvoice-source`; the classic eSpeak entry uses recipe
  `espeak-classic-data-build-v1` or id `espeak-data` (not the separate
  `espeak-ng-data` entry). Each needs exactly one non-output `expected_artifacts`
  entry pointing at a combined tar archive (`.tar`, `.tar.gz`/`.tgz`,
  `.tar.bz2`/`.tbz2` or `.tar.xz`/`.txz`; not zip) with an HTTPS `url`, a
  lowercase 64-hex `sha256` and a positive `size`. The entry's `source_url`
  and `ref`/`commit` are recorded in the generated data manifests.
- `artifact_source: "built"` entries describe CI-built catalog outputs in
  `expected_artifacts`, not upstream inputs. Each output names its `archive`
  (and/or `url`) and either pins `sha256`/`size` or is explicitly
  `needs_pin: true` with `sha256: null` and `size: null`. The publish
  workflow accepts the pending shape, verifies that every lock-declared output
  name is produced by the deterministic data build, and enforces digest/size
  whenever a pin is present. A lock output that is missing from the build, or
  a built archive not declared in the lock, fails closed. `--require-pinned`
  is suitable only once all pending output and input pins are filled.
- Missing, unpinned, ambiguous or failed input downloads fail closed in both
  publish jobs; the workflow never invents a hash or fabricates an upstream
  pin. The current lock declares built `espeak-data` and `rhvoice-data` output
  names as pending (`needs_pin: true`) but does not yet contain the combined
  pinned input archives for either engine. Until those input pins are added
  under the matching engine entries, the publish workflow stops during input
  resolution before building data assets.

The workflows deliberately do not run on `pull_request`, `push` or fork refs.
They are guarded on `github.repository == 'Ravino/voicego'` and on the
canonical default branch (publish also permits a tag ref).

## Upstream watch workflow

### What it does

`plugin-catalog-watch.yml` runs weekly (`17 4 * * 1`, Monday 04:17 UTC) and on
manual `workflow_dispatch`, only on the default branch of `Ravino/voicego`.

1. Jobs run with a read-only `contents: read` token. The watch job validates
   the lock with `plugin_upstreams.py validate` and runs:

   ```sh
   GITHUB_TOKEN=<read-only token> python3 scripts/plugin_upstreams.py watch \
     --lock plugins/upstreams.lock.json \
     --out build/upstreams-watch/upstreams-watch.json \
     --summary-md build/upstreams-watch/upstreams-watch.md
   ```

   The script exits 0 for both unchanged and changed upstreams and exits
   nonzero on API/parse/lock errors. The workflow reads the top-level boolean
   `changed` field from the deterministic JSON and fails closed if it is
   absent. The JSON and Markdown report are uploaded as the
   `plugin-catalog-watch` artifact (30-day retention).
2. Only when `changed == true`, the separate `report` job (with only
   `issues: write`) downloads the artifact and maintains exactly one open
   issue titled `plugin catalog upstream changes` with label
   `plugin-catalog-watch`. If no open issue exists it creates one; otherwise
   it edits the lowest-numbered open issue and closes any extra open issues
   with a consolidation comment.

The watch workflow never edits `plugins/upstreams.lock.json`, never commits,
never signs and never publishes catalog assets.

### Triage procedure

1. Open the tracking issue (or the failed run if the workflow itself failed)
   and download the `plugin-catalog-watch` artifact if the issue body is not
   enough. Review each entry's `locked_ref`, `observed_ref`, `locked_commit`,
   `observed_commit`, `changed`, and `assets_added`/`assets_removed`/
   `assets_changed`. Entries marked `needs_pin` are skipped by the watcher
   until a human pins them.
2. Decide whether the change is acceptable and record license, size, ABI and
   source provenance implications. Do not blindly update the lock from a
   workflow report.
3. Update the lock in a normal reviewed pull request. Keep identifiers sorted
   and deterministic, update pinned commits/refs and expected artifact
   SHA-256/size values, and run locally:

   ```sh
   python3 scripts/plugin_upstreams.py validate --lock plugins/upstreams.lock.json
   ```

   Include the reason for the bump and any new license/source metadata in the
   PR. Never commit secrets or downloaded upstream payloads to the lock file.
4. After the PR is merged, run `plugin-catalog-watch` manually to confirm the
   lock validates. If upstream is now pinned and unchanged, the watch run
   produces `changed: false`; close the tracking issue manually once the
   pinned change has been released or intentionally deferred. Until then the
   next changed weekly run updates the same issue instead of opening a new
   one.

## Publish workflow

### Trigger and approval flow

`plugin-catalog-publish.yml` is `workflow_dispatch` only, with concurrency
group `plugin-catalog-publish` and `cancel-in-progress: false`. Dispatch it
from the protected default branch or a tag in `Ravino/voicego`.

1. **`build` job** — permissions are `contents: read` only and no secrets are
   referenced. It checks out the exact commit, validates
   `plugins/upstreams.lock.json`, resolves and downloads the lock-pinned
   RHVoice and classic eSpeak upstream tar inputs (HTTPS only, streaming
   SHA-256/size check, fail closed), and builds deterministic data assets with
   `scripts/build_rhvoice_data_assets.py` and
   `scripts/build_espeak_data_asset.py`. It verifies every manifest/archive
   digest and size, required asset ids, directory contents and any pinned
   output `expected_artifacts`, then stages the results under
   `build/plugin-catalog-build/data-assets/{rhvoice,espeak}`. It installs Go
   `1.26.12` and native prerequisites, verifies Go modules, runs the full
   quality gate (`make gate`), builds the `voicego` CLI with the public trust
   key/key id, and builds the classic-espeak (unsigned), RHVoice, piper and
   newfon bundles. It builds an unsigned schema-2 catalog with
   `scripts/build_plugin_catalog.py --allow-unsigned` and explicit
   `--data-manifest rhvoice=... --data-manifest espeak=...` arguments for
   both manifests, then checks the output has `plugin-index-v2.json`, no
   signature, no schema-1 index files, and every data archive matches its
   manifest digest/size with an exact `.sha256` sidecar. The unsigned catalog,
   bundle inputs, CLI and staged data assets are uploaded as the
   `plugin-catalog-build` artifact (14 days).
2. **`sign-publish` job** — depends on `build`, runs in the protected
   `plugin-catalog` environment, and needs reviewer approval before it starts.
   It has `contents: write`; checkout does not persist credentials. It
   downloads the build artifact into `build/plugin-catalog-build`.
   - It again validates the lock independently, downloads the same pinned
     upstream inputs, rebuilds the deterministic data assets into
     `build/data-assets`, verifies their manifests/hashes/sizes and lock
     output pins, and requires the staged and rebuilt data sets to be
     byte-identical. It then reproduces the unsigned schema-2 catalog from the
     staged inputs and manifests with `--allow-unsigned` into
     `build/catalog-repro-unsigned` and requires it to be byte-identical to
     the staged unsigned catalog. Signing happens only after those comparisons
     pass.
   - The signing step does not receive the secret until it runs. It reads
     `VOICEGO_PLUGIN_SIGNING_KEY_PEM` from the environment secret into a
     `0600` file in a private directory under `$RUNNER_TEMP` (outside the
     workspace). It derives the public key and requires it to match
     `VOICEGO_PLUGIN_TRUST_KEY_B64` (or the documented fallback). It exports
     `VOICEGO_CATALOG_PUBLIC_KEY` so the builder checks it again, runs
     `build_plugin_catalog.py` with `--data-manifest rhvoice=...
     --data-manifest espeak=...`, `--signing-key`, `--key-id`,
     `--out-dir build/catalog-signed` (without `--publish` yet), and
     shreds/removes the key immediately afterward; a trap covers failure and
     signals.
   - The verification step does not receive the secret. It compares every
     signed output except `plugin-index-v2.json`/`.sig` byte-for-byte with the
     reproduced unsigned catalog and requires identical file sets. It checks
     every data archive against its staged manifest digest/size and exact
     `.sha256` sidecar, rejects any schema-1 index file, writes a public
     trust-key JSON from the expected key and key id, and verifies the signed
     `plugin-index-v2.json` with the built CLI:
     `voicego plugin search --index ... --trust-key ... --json` and
     `voicego plugin info <engine> --index ... --trust-key ...` for
     `rhvoice`, `piper`, `newfon` and `espeak`. It writes `SHA256SUMS` over
     all files in `build/catalog-signed` (except `SHA256SUMS` itself), then
     independently verifies every line, full file coverage, and that every
     `.sha256` sidecar matches its archive digest. The signed catalog is
     uploaded as `plugin-catalog-signed` (30 days).
   - The preflight step has no secret. It independently re-verifies local
     catalog layout, allowlisted file names (engine `*-linux-amd64.tar.gz`
     archives and `.sha256` sidecars, exact data archives/sidecars from the
     manifests, `plugin-index-v2.json`, `plugin-index-v2.json.sig` and
     `SHA256SUMS`), data manifest digests/sizes/sidecars, and `SHA256SUMS`
     coverage before touching the release. It queries the GitHub API and
     requires the existing fixed `plugin-catalog` release (it must not be
     draft or prerelease; the workflow does not create a release), rejects
     schema-1 names locally, records the frozen
     `plugin-index.json`/`plugin-index.json.sig` fingerprints, and compares
     every existing versioned asset by size and SHA-256 (release API digest
     when available, otherwise downloading and hashing). An identical existing
     versioned asset is accepted; any difference fails closed before upload.
     Preflight state is saved for post-verification.
   - The publish step runs in the protected environment with the GitHub token
     and signing secret. It writes a fresh `0600` temporary signing key
     outside the workspace, unsets the PEM environment variable, derives the
     public key and compares it with the configured trust key, exports
     `VOICEGO_CATALOG_PUBLIC_KEY`, and invokes the documented builder publish
     contract:
     `scripts/build_plugin_catalog.py --data-manifest rhvoice=...
     --data-manifest espeak=... --signing-key PATH --key-id ... --out-dir
     build/catalog-signed --force --release-repo Ravino/voicego --publish`.
     The builder re-verifies the signed schema-2 index locally, then uploads
     new versioned engine bundles, data archives and `.sha256` sidecars with
     `gh release upload` **without** `--clobber`, skips byte-identical
     immutable assets, refuses differing immutable assets, and replaces only
     the verified mutable `plugin-index-v2.json` and
     `plugin-index-v2.json.sig` pointers with `--clobber`. The temporary key
     is shredded immediately after the builder returns; a trap covers failure
     and signals. The step then confirms the local file set and digests still
     match preflight state and ensures the verified `SHA256SUMS` pointer is
     present: this is skipped when identical, uploaded without `--clobber` if
     absent, and replaced with `--clobber` only if it exists and differs.
     (The current builder publish asset list does not include `SHA256SUMS`, so
     the workflow performs this single verified-pointer upload itself.)
   - The post-verification step has no secret. It re-lists release assets and
     verifies every expected local file is present with matching size/SHA-256,
     no previously present asset disappeared, and the frozen schema-1
     fingerprints are unchanged. Older versioned archives on the release are
     never deleted.

### Manual publish procedure

1. Ensure the lock PR and any catalog-affecting changes are merged on the
   default branch, the release `plugin-catalog` exists, the environment
   protection and secret are configured, and the repository variables point
   to the intended public key/key id. Check that the release still has its
   frozen `plugin-index.json` and `plugin-index.json.sig` assets if 2.7.x
   clients are still supported.
2. Dispatch `plugin-catalog-publish` on the intended commit/ref:

   ```sh
   gh workflow run plugin-catalog-publish.yml --repo Ravino/voicego --ref main
   ```

   (Use the intended protected tag ref when publishing from a tag.) Follow the
   run in Actions. Do not approve the `plugin-catalog` environment deployment
   until you have inspected the `build` job result, its artifact, the commit
   SHA, the pinned lock inputs and generated data manifests, and the generated
   bundle inputs.
3. After approval, confirm all steps pass and download/retain the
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
   `.sha256` sidecars and `SHA256SUMS` are present, and that
   `plugin-index.json`/`plugin-index.json.sig` were not modified. Keep the
   workflow artifact, data manifests and `SHA256SUMS` with the release record.

### Rollback and incident notes

- **Bad catalog or signature:** fix the input/commit, then re-run the publish
  workflow from the last good commit. The publish step replaces only the
  mutable schema-2 catalog pointers (`plugin-index-v2.json`,
  `plugin-index-v2.json.sig`, `SHA256SUMS`) after local verification; it
  never overwrites existing versioned archives or sidecars with `--clobber`.
  If a published versioned archive is bad, publish a corrected asset under a
  new immutable version rather than replacing the old one. Do not delete older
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
- **Frozen schema-1 impact:** if any schema-1 asset is unexpectedly changed or
  missing, treat it as an incident with the owner. Restore the exact original
  bytes from a known backup/checksum; never regenerate or replace
  `plugin-index.json`/`plugin-index.json.sig` as part of normal catalog
  publishing. V1 retirement is a separate explicit release decision after the
  2.7.x upgrade window.
- **Watch issue stuck open:** the report job edits the lowest-numbered open
  issue and closes duplicates. If the API call fails, the workflow run fails
  and the previous issue remains; fix token/permissions or API rate limiting
  and re-dispatch. Watch never changes repository state.

## Asset hosting policy

Default policy for this phase:

- External model/data assets are referenced by immutable upstream URLs where
  the lock pins them (for example, versioned release assets with recorded
  SHA-256/size); the catalog build does not silently fetch or mirror them.
- The engine bundles built by this repository and data archives built by the
  workflow from lock-pinned upstream inputs (RHVoice language/voices and
  classic eSpeak data), with their `.sha256` sidecars, are hosted on the fixed
  `plugin-catalog` release tag with URL base
  `https://github.com/Ravino/voicego/releases/download/plugin-catalog/`,
  alongside the schema-2 catalog `plugin-index-v2.json`, its `.sig`, and
  `SHA256SUMS`. Versioned archive and sidecar names are immutable; existing
  assets are only accepted when byte-identical, and old archives remain for
  pinned installs. Only `plugin-index-v2.json`, `plugin-index-v2.json.sig`
  and `SHA256SUMS` are mutable catalog pointers.
- Mirroring upstream assets to `plugin-catalog` (or another controlled host)
  is optional and deferred. Any future mirror must preserve byte-identical
  checksums, record provenance/license metadata, keep old URLs working or
  coordinate a migration, and account for bandwidth and availability. Catalog
  entries must continue to point at immutable URLs rather than mutable
  branch/head URLs.

## Phase 3 gaps and first-run checklist

The following are not yet implemented and are tracked as follow-up work:

- The reproducible baseline build matrix and pinned smoke containers (Debian
  11/12/13, Ubuntu 20.04/22.04/24.04, Mint, Arch; amd64 now with arm64 hooks)
  from ADR-0019 Phase 3 do not exist yet. These workflows use `ubuntu-24.04`
  only as a placeholder; no artifact is yet claimed to carry baseline
  `host_requirements` or to have been smoke-tested in containers.
- The current bundle builders are invoked directly on the hosted runner.
  Verify on the first real run that the runner image has multiverse enabled
  and provides `librhvoice-dev`, `libespeak-dev`, `libespeak-ng-dev`,
  `patchelf`, `locales`/`localedef`, binutils and compilers; the newfon build
  clones its pinned upstream sources (network required), while piper uses the
  Go module cache populated by `go mod download`.
- `make gate` runs with `TEST_TMP_ROOT=/tmp/vg` on hosted runners because the
  checkout workspace path is too long for the short AF_UNIX test-socket root
  required by `scripts/with_test_tmp.sh`. The canonical checkout-local form is
  `make gate TEST_TMP_ROOT=build/.rt`; use that on a short local checkout.
- Verification in the workflow covers deterministic data-asset rebuild and
  manifest/hash/size checks, reproduction of the unsigned catalog,
  byte-compare before signing, catalog signature verification, data sidecars
  and `SHA256SUMS`, and engine search/info via the built CLI, not an
  end-to-end install, engine load, audio synthesis or smoke-container
  conformance run. Add those when the Phase 3 matrix lands.
- The first real publish run requires the lock to contain the pinned combined
  RHVoice and classic eSpeak input archives described above; without them the
  build job fails closed during input resolution. The hosted runner needs
  outbound HTTPS access to those pinned upstream URLs (and to the newfon
  clone) during the build.
- Watch change detection depends on the top-level boolean `changed` in
  `scripts/plugin_upstreams.py watch` JSON; if the script schema changes,
  update the workflow and the fail-closed check together.
