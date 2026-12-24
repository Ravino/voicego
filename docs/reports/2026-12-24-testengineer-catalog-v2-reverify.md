# Independent re-verification: live plugin-catalog v2 publish (run 51578412448)

Date: 2026-12-24. Repo: `Ravino/voicego`, release tag `plugin-catalog`
(id `494053678`), workflow run `51578412448` (completed `success`, head
`22b5113f18583261c5f3ac39247281c1e8f0badc`, event `workflow_dispatch`).

Scope and safety: read-only against GitHub; no repository source changes;
scratch data under `/tmp/vg/reverify-51578412448/`, helper scripts in
`/tmp/vg-scripts-reverify/`; downloaded data parsed with `python3 -I`. No
daemon was started, no audio device or signing key was touched. Trust key:
id `voicego-catalog-2026`, public b64
`Nx/+D9fYbCJf9whKJ1+xv1q1eCc7awTq4cHGW/Z0q0c=` (repo metadata:
`.github/workflows/plugin-catalog-publish.yml:41`,
`docs/PLUGIN_CATALOG_AUTOMATION.md:58`).

## Verdict summary

| Check | Verdict |
|---|---|
| 1. `plugin-index-v2.json` + `.sig` under trust key `voicego-catalog-2026` | PASS |
| 2. `SHA256SUMS` coverage and live size/digest agreement | PASS |
| 3. New espeak 1.0.2 (amd64+arm64), espeak-data 1.0.1, unchanged archive, manifests | PASS |
| 4. Frozen legacy assets byte-identical to frozen inventory | PASS (10/10) |
| 5. No v1 catalog change | PASS (`plugin-index.json` + `.sig` frozen) |

## 1. Live release state

`gh api repos/Ravino/voicego/releases/tags/plugin-catalog` reports **85
assets**, release id `494053678`, tag `plugin-catalog`, `draft=false`,
`prerelease=false`, updated `2026-12-24T12:17:05Z`. Exactly 9 assets were
uploaded/replaced on 2026-12-24 at `12:17:02Z..12:17:05Z`:

- `espeak-1.0.2-linux-amd64.tar.gz` + `.sha256`
- `espeak-1.0.2-linux-arm64.tar.gz` + `.sha256`
- `espeak-data-1.0.1.tar.gz` + `.sha256`
- `plugin-index-v2.json` + `plugin-index-v2.json.sig`
- `SHA256SUMS`

The other 76 assets retain timestamps from the previous publish
(58 from 2026-12-23, 18 from 2026-12-24T10:56). The release grew from 79 to
85 assets: old espeak 1.0.1 and espeak-data 1.0.0 archives were retained, not
deleted.

## 2. Signature, sums and catalog consistency

- `plugin-index-v2.json`: 78,965 B, SHA256
  `31b73e2acb4753704c46d3dde23dbf7f554e581414fe146ad1b05e620fe20237`
  (previous catalog was `a13d936a...`). `schema_version=2`,
  `asset_contract_version=1`, `requires_manifest_schema=2`.
- `plugin-index-v2.json.sig`: 140 B, SHA256
  `bb66c0b77d12bd896afc7233d2a2e074d1290f7586c0dbbe95f2e1e76a1b7297`,
  envelope `key_id=voicego-catalog-2026`, 64-byte Ed25519 signature. Verified
  with `cryptography` Ed25519 over
  `b"voicego-plugin-index-v2\n" + raw_index`: **VALID**.
- `SHA256SUMS`: 6,764 B, SHA256
  `92cf7137fdf23b7ec393fdbb501fd54a550e8d2f0a1ff224e56baebeb9c6c555`,
  66 entries = 32 archives + 32 `.sha256` sidecars + v2 index + v2 signature.
  All 66 names exist in the live release and every digest matches the GitHub
  API `sha256:` digest; zero format/duplicate errors. `SHA256SUMS` has no size
  column; live asset sizes were checked against release metadata, catalog
  descriptors and downloaded files.
- 19 live assets are not in `SHA256SUMS`: the 10 frozen legacy assets,
  `SHA256SUMS` itself, and 8 superseded non-frozen archives/sidecars
  (`espeak-1.0.1` amd64+arm64, `espeak-data-1.0.0`, `newfon-0.4.0`).
- All 32 release-hosted catalog artifacts (10 engine binaries, 3 catalog data
  assets, 19 RHVoice assets) match the release API in both size and SHA256,
  and their SHA256 values match `SHA256SUMS`. No mismatch.
- All 5 external piper model descriptors match the previously verified
  sizes/SHA256 values; five piper models remain unchanged.

## 3. Download, archive and manifest inspection

Downloaded and hashed; every SHA256 matches `SHA256SUMS`, API, and catalog:

| Asset | Size (B) | SHA256 | Result |
|---|---:|---|---|
| `espeak-1.0.2-linux-amd64.tar.gz` | 5,456,772 | `9c67df01a8fb2623b7b48eb99f8e0e3196d7fd503a5af7f10ec00e37f1e9d3b7` | MATCH |
| `espeak-1.0.2-linux-arm64.tar.gz` | 4,944,737 | `6c08b2f627e168cc8e90aacc46f4b2e13f7fd5233dd3968fd1d7de3bcca369ef` | MATCH |
| `espeak-data-1.0.1.tar.gz` | 1,158,638 | `08b56656b6ea1b39baca3ce74a32c2cc6e3a690a7349a6f62aa1524e2498c2bb` | MATCH |
| `espeak-1.0.1-linux-amd64.tar.gz` (unchanged) | 5,455,757 | `547bbadaa395edf9b68a9d9dba9fc73e0dca72bc7af58546887b5fd0e2bc7bc0` | MATCH |

Sidecars for these 4 archives were also downloaded; each sidecar content
equals the archive SHA256 and the sidecar digest matches release API and
`SHA256SUMS`.

### eSpeak 1.0.2 bundles (amd64 and arm64)

- `plugin.json` manifest signature valid (`voicego-plugin-manifest-v1\n`,
  key `voicego-catalog-2026`) for both architectures.
- `plugin_version=1.0.2`, `engine=espeak`, `compatibility.min_voicego=2.8.0`,
  engine protocol `{major:1, min_minor:0}`.
- `source.revision=9670de2e591df8c5f7200ceb4e1134cc7979fa72`, matching the
  pin commit in the brief and `plugins/build-revisions.json:5`; `source.url`
  is the voicego repo.
- Runtime requirements: `libespeak` (`kind=library`, `optional=false`,
  bundled `lib/libespeak.so.1`, soname `libespeak.so.1`) and `espeak_data`
  (`kind=voice_data`, `optional=false`, `provided_by=[system,user,catalog]`,
  `config_key=voice_data_path`).
- Manifest lists 4 files, extracted tree has the same 4 files with matching
  sizes and SHA256; no extra files. ELF checks: amd64 bundle executable and
  bundled library are x86-64; arm64 bundle executable and library are AArch64.
- Catalog artifact metadata: `variant=bundled`, `os=linux`, `format=tar.gz`,
  `host_requirements={arch:amd64|arm64, os:linux, bundled_libs:[libespeak.so.1],
  libc:{type:glibc,min_version:2.29}, glibcxx_max:null}`; size/SHA256 match
  downloads.

### espeak-data 1.0.1

- Catalog asset descriptor: `id=espeak-data`, `kind=data`,
  `asset_version=1.0.1`, `min_voicego=2.8.0`, `recommended=true`,
  `requires_plugin=">=1.0.0 <2.0.0"`, `install_path=espeak-data`,
  `source_revision=1.48.15+dfsg-4`, `build_recipe=espeak-classic-data-build-v1`.
- Artifact: `variant=data`, `os=any`, `arch=any`, `format=tar.gz`, size
  1,158,638, SHA256 `08b56656b6ea...`, URL `espeak-data-1.0.1.tar.gz`.
  Matches downloaded archive and `plugins/upstreams.lock.json:8-10`.
- Extracted archive: 283 entries; `phondata`, `phonindex`, `phontab`,
  `phondata-manifest`, `intonations`, `voices/` present; 71 `*_dict` files;
  no `espeak-ng-data/` directory (layout contract respected).

### Unchanged archive (`espeak-1.0.1-linux-amd64`)

- `plugin_version=1.0.1`, `min_voicego=2.8.0`,
  `source.revision=69ac1312e7c4439f3ad8ca4412f615c2e62ed05d`, files match,
  manifest signature valid. Confirms prior espeak archive was not modified.

## 4. Comparison with previous verified catalog

Previous catalog `/tmp/vg/dl/plugin-index-v2.json` was confirmed to be the
previously verified file (SHA256 `a13d936a...`). Structural diff against the
live catalog:

- `plugins.espeak-ng`, `plugins.newfon`, `plugins.piper`, `plugins.rhvoice`
  are **exactly equal** to the previous catalog.
- Only `plugins.espeak` changed:
  - version `1.0.1` -> `1.0.2`; `source_revision`
    `1.48.04+dfsg-9` -> `1.48.15+dfsg-4`; binary artifacts replaced
    (`547bbada...`/`7b6e5c06...` -> `9c67df01...`/`6c08b2f6...`);
  - data asset `espeak-data` `1.0.0` -> `1.0.1`, source
    `1.48.04+dfsg-9` -> `1.48.15+dfsg-4`, archive `b4ac9389...` ->
    `08b56656...`;
  - all other version fields (`config_schema`, `engine_protocol`, license,
    `min_voicego`, `voices`, etc.) are identical between 1.0.1 and 1.0.2.
- Versions remain: espeak 1.0.2, espeak-ng 1.0.0, newfon 0.5.0, piper 1.1.0,
  rhvoice 1.0.2. `min_voicego` remains espeak-ng/newfon 2.8.1,
  espeak/piper/rhvoice 2.8.0. Source revisions for other engines remain
  `4870adfa...` (espeak-ng), `d3e37c28...` (newfon), `v1.13.2` (piper),
  `6929324d...` (rhvoice).

## 5. Frozen legacy assets and v1 catalog

`plugin_catalog_legacy_release.load_frozen_legacy_inventory()` from
`scripts/build_plugin_catalog.py` was compared against the live release API
for all 10 frozen files: **10/10 match in size and SHA256**, with unchanged
2026-12-23T11:19 timestamps. This includes:

- `plugin-index.json`: 21,880 B,
  `5623655bc0d4c1bb4c1092b3de61d8359a176dcd941f2915da5049e597bbbfb5`
- `plugin-index.json.sig`: 140 B,
  `9bfcca7d465ca07a0570cb402161f063824edda60e25c4c9f9ca7a9feb8ed76e`
- `espeak-1.0.0-linux-amd64`, `newfon-0.3.0-linux-amd64`,
  `piper-1.0.0-linux-amd64`, `rhvoice-1.0.1-linux-amd64` archives and
  sidecars.

`plugin-index.json` and `plugin-index.json.sig` were downloaded and their
SHA256 values match the frozen inventory exactly; no new v1 catalog change.
Frozen archives were verified byte-identity via GitHub's stored SHA256 digest
rather than re-downloading the large frozen blobs.

## 6. Anomalies, limits and follow-ups

1. **Release housekeeping only (not a failure):** superseded `espeak-1.0.1`
   (amd64+arm64), `espeak-data-1.0.0`, and previously superseded
   `newfon-0.4.0` remain in the release but are absent from the current
   catalog and `SHA256SUMS`. This matches existing retention behavior; no
   unexpected asset changes were found.
2. **Verification limit:** frozen archives were checked via release API
   SHA256 digests (plus full download for v1 index/signature), not by
   downloading all 10 frozen blobs. Non-frozen historical digests overwritten
   in earlier publishes cannot be re-read from GitHub; unchanged timestamps
   plus exact catalog diff support "unchanged".
3. **Runtime not exercised:** arm64 bundles were inspected (manifest, file
   hashes, ELF arch) but not executed; no daemon or audio path was started.
   CLI discovery/install behavior was out of scope for this re-verification.
4. **Suggested follow-up:** decide whether superseded assets (`espeak-1.0.1`,
   `espeak-data-1.0.0`, `newfon-0.4.0`) should eventually be pruned or
   documented in release housekeeping, and consider keeping the prior
   catalog digest in the workflow summary for easier future diffing.
