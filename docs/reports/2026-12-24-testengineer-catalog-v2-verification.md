# Independent verification: published plugin-catalog schema-2/v2 update

Date: 2026-12-24. Repo: `Ravino/voicego`, release tag `plugin-catalog`, workflow run
`51565375209`, commit `a391f72`.

Scope and safety: read-only against GitHub; no repository source changes; scratch
only under `/tmp/vg`. CLI checks used isolated `XDG_*`, `HOME` and config roots
under `/tmp/vg/xdg` / `/tmp/vg/xdg-install2`; no test or production daemon was
started or signalled. Trust key: id `voicego-catalog-2026`, public b64
`Nx/+D9fYbCJf9whKJ1+xv1q1eCc7awTq4cHGW/Z0q0c=`.

## Verdict summary

| Requested item | Verdict |
|---|---|
| 1. Release inventory, frozen/previously published assets, expected new assets | PASS with release-housekeeping note (`newfon-0.4.0` remains in release, unlisted in new catalog/SHA256SUMS) |
| 2. Index signature, SHA256SUMS, archive digests, manifest revisions, `min_voicego` | PASS |
| 3. Catalog semantics (requirements, recommended flags, piper models, `source_revision`) | PASS |
| 4. Local CLI discovery/info/asset-list and install flow | PARTIAL: catalog reads and real `espeak-ng`/`newfon` installs PASS; fresh-install `--dry-run` with assets FAILS (local CLI bug); real `piper` install FAILS on 30 s model-download timeout |

## 1. Release assets

`gh api repos/Ravino/voicego/releases/tags/plugin-catalog` (`/tmp/vg/rel-api.json`)
reports **79 assets**. 58 retain 2026-12-23 upload/update timestamps; 21 were
updated on 2026-12-24: 9 new archive pairs (18 files), `plugin-index-v2.json`,
its `.sig`, and `SHA256SUMS`.

New release-hosted archives (each accompanied by a `.sha256` sidecar):

| Archive | Size (B) | SHA256 |
|---|---:|---|
| `espeak-1.0.1-linux-arm64.tar.gz` | 4,944,028 | `7b6e5c06547563c06b46c3fe416d10addd45a41f32923ddcb9b517bc9736649c` |
| `espeak-ng-1.0.0-linux-amd64.tar.gz` | 6,202,100 | `6d0d8fc9602443ee20565264c00eb785dacdf65c003a899bbab58dfd15817f37` |
| `espeak-ng-1.0.0-linux-arm64.tar.gz` | 5,658,584 | `dd2513657e3a29786e7be2b041ba1b1672de714d1739e27195ebfe6ebfc5393e` |
| `espeak-ng-data-1.0.0.tar.gz` | 12,165,977 | `23208582f8c21b12105b942adf2ac7163bd0973eb03877adec3e15a1bfaec46d` |
| `newfon-0.5.0-linux-amd64.tar.gz` | 9,801,076 | `02556c29a163e5a034e9d1e6bd1a1ec19be86de373964bf603913534f2116eeb` |
| `newfon-0.5.0-linux-arm64.tar.gz` | 8,937,331 | `b95686b05e2376e70577fda03103fe893b9655410a90fdde356529744a990644` |
| `newfon-rulex-data-0.5.0.tar.gz` | 813,294 | `089a7d59189d5e601f47d2aac25e275441454ece4f37fbf8cc4a6c1badb8da26` |
| `piper-1.1.0-linux-arm64.tar.gz` | 17,725,747 | `21d4775ae33affec98e25c8f239ea422994070dc9ef1f9f1280e3efa76e378f8` |
| `rhvoice-1.0.2-linux-arm64.tar.gz` | 6,106,430 | `60da6c9c5636782ebc516cb996010852a964e19723ba09e7f6280845be207633` |

Frozen legacy inventory (10 files) matched
`FROZEN_LEGACY_RELEASE_ASSETS` byte-for-byte (size and SHA256), including:

- `plugin-index.json`: 21,880 B, `5623655bc0d4c1bb4c1092b3de61d8359a176dcd941f2915da5049e597bbbfb5`
- `plugin-index.json.sig`: 140 B, `9bfcca7d465ca07a0570cb402161f063824edda60e25c4c9f9ca7a9feb8ed76e`
- `espeak-1.0.0-linux-amd64.tar.gz`: 9,768,855 B, `99763b67...`
- `newfon-0.3.0-linux-amd64.tar.gz`: 10,613,773 B, `d17b494b...`
- `piper-1.0.0-linux-amd64.tar.gz`: 19,555,573 B, `4687ab58...`
- `rhvoice-1.0.1-linux-amd64.tar.gz`: 9,743,050 B, `179b8385...`
- and each of their `.sha256` sidecars.

Previously published non-frozen assets retain Dec 23 release metadata and their
current digests match the catalog/release API: `espeak-1.0.1-linux-amd64` size
5,455,757 SHA256 `547bbadaa395edf9b68a9d9dba9fc73e0dca72bc7af58546887b5fd0e2bc7bc0`;
`espeak-data-1.0.0` size 1,076,289 SHA256 `b4ac9389...`; `piper-1.1.0-linux-amd64`
size 15,678,888 SHA256 `23e170cb...`; `rhvoice-1.0.2-linux-amd64` size 6,677,483
SHA256 `9d9b995b...`; all 19 RHVoice language/voice assets; `newfon-0.4.0-linux-amd64`
size 10,609,871 SHA256 `759fdd05...`. Limitation: GitHub exposes only the current
digest once an asset is replaced; byte-identity is absolute for the frozen inventory
and expected digest where supplied, and otherwise evidenced by unchanged asset
timestamps/IDs plus matching catalog and SHA256SUMS entries.

`newfon-0.4.0` remains in the release but is absent from the new catalog and
`SHA256SUMS`; `SHA256SUMS` itself is intentionally updated (see below).

## 2. Signature, sums and manifests

- `plugin-index-v2.json`: 78,965 B, SHA256
  `a13d936a6722c73fdda1a8fd16ac37b2cd790410270f68f485fba00df53badf8`, schema_version=2,
  asset_contract_version=1, requires_manifest_schema=2.
- `plugin-index-v2.json.sig`: 140 B, SHA256
  `0b3a3d3c23ce87d5a1ccc01c5e3f466b0b6975d53c6a708dd0f781fef10a1a41`, key_id
  `voicego-catalog-2026`. Verified Ed25519 over
  `"voicego-plugin-index-v2\n" + raw index` using the trust key above
  (`/tmp/vg/sigcheck/main.go`): valid.
- CLI negative control (tampered index + matching `.sig` sidecar):
  exit 3, `error: plugin verify: catalog signature verification failed: invalid signature from key "voicego-catalog-2026"`.
- Default embedded trust-key CLI fetched the same index/sig into isolated cache
  (`/tmp/vg/xdg/cache/voicego/catalog/plugin-index-v2.json`, matching SHA256) and listed
  all five plugins as available.
- `SHA256SUMS`: 6,764 B, SHA256
  `4118e77f275e0d4307266a09263f4d3718fa3862b2bbf1935bfdee46f582f71a`, 66 entries:
  32 archives + 32 `.sha256` sidecars + v2 index + v2 signature. Every listed name
  exists in the release and its line matches the GitHub API `sha256:` digest.
- The 13 release files not listed are exactly the 10 frozen legacy files,
  `newfon-0.4.0-linux-amd64.tar.gz` + its sidecar, and `SHA256SUMS` itself.
- Downloaded all 13 current/new release-hosted archives (10 engine bundles + 3 data
  assets) to `/tmp/vg/dl/assets`; all passed `sha256sum -c` against `SHA256SUMS`.
  Five newly downloaded sidecars were checked in full; their content equals the
  corresponding archive SHA256 and sidecar digest matches `SHA256SUMS`.
- External piper models: all five descriptors have `sha256` and `size`. The two legacy
  models were fully verified in the prior report; in this run all five HEAD sizes matched,
  and the three new models were downloaded in full:
  - `en_US-lessac-medium`: 67,230,653 B, `9e3febfacf0abf4270172d2958bcec246032b7e88efc2720840cc80c93de334e` — MATCH.
  - `ru_RU-dmitri-medium`: 67,188,551 B, `c86d0803737de13d441923ff3b3f309482fab8d7af3ec85949942809eb9a3660` — MATCH.
  - `de_DE-thorsten-medium`: 67,214,254 B, `50487d9c95fdf2191f31d2588569381063ba1591dcd4c7d4bdd30f12b2191714` — MATCH.
- All 10 engine bundles (amd64 and arm64) were extracted and their internal
  `plugin.json` + `plugin.json.sig` verified with domain
  `"voicego-plugin-manifest-v1\n"`; manifest file lists, sizes and SHA256 hashes
  match extracted contents with no extra files. All 10 ELF payloads match their
  architecture (amd64 x86-64; arm64 AArch64), and every bundled library named in
  `host_requirements.bundled_libs` is present.
- Internal manifest `source.revision` matches `plugins/build-revisions.json`:
  espeak 1.0.1 / piper 1.1.0 / rhvoice 1.0.2 = `69ac1312e7c4439f3ad8ca4412f615c2e62ed05d`;
  espeak-ng 1.0.0 / newfon 0.5.0 = `571f5c578cf86a5f8d97cfd328d7399008f0400c`.
- Internal manifest `compatibility.min_voicego`: espeak-ng 1.0.0 and newfon 0.5.0 =
  `2.8.1`; espeak 1.0.1, piper 1.1.0, rhvoice 1.0.2 = `2.8.0`. Matches catalog version
  `min_voicego` values.

## 3. Catalog semantics (`plugin-index-v2.json`)

Five plugins, versions: espeak 1.0.1, espeak-ng 1.0.0, newfon 0.5.0, piper 1.1.0,
rhvoice 1.0.2. 27 asset descriptors total (1 + 1 + 1 + 5 + 19). Version metadata
preserves `source_revision`/`source_url`: espeak `1.48.04+dfsg-9`, espeak-ng
`4870adfa25b1a32b4361592f1be8a40337c58d6c`, newfon
`d3e37c282ae8ce87e7008db9d74a4a252faa19a3`, piper `v1.13.2`, rhvoice
`6929324d2f0486dc889aebe4e0a630d9ea30b143`.

- **newfon 0.5.0**: manifest requires bundled `lib/librulexdb-newfon.so.2`
  (`newfon_rulex_library`, optional=false); `newfon_data` (`kind=data`,
  `config_key=data_path`, provided_by `catalog`/`user`) is optional=true. Catalog
  descriptor `newfon-rulex-data` has `recommended=false`, `min_voicego=2.8.1`,
  `requires_plugin=">=0.5.0 <1.0.0"`, `install_path="rulex"`, `source_revision` above,
  813,294 B, SHA256 `089a7d59...`. Archive contains `rulex.db` and
  `locale/ru_RU.KOI8-R/`.
- **espeak-ng 1.0.0**: manifest requires bundled `lib/libespeak-ng.so.1`
  (`libespeak-ng`, optional=false) and `espeak_ng_data` (`kind=voice_data`,
  `config_key=voice_data_path`, optional=false, provided_by system/user/catalog).
  Catalog `espeak-ng-data` is `recommended=true`, `min_voicego=2.8.1`,
  `install_path="espeak-ng-data"`, 12,165,977 B, SHA256 `23208582...`.
- **piper 1.1.0**: manifest requires three bundled libraries
  (`libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so`, `libonnxruntime.so`) and
  non-optional `piper_models` (`config_key=models_path`, provided_by catalog/user).
  Five model assets: `ru_RU-irina-medium` (recommended=true) and `en_US-amy-low`
  are `linux-amd64`/os linux/arch amd64; the three new models
  `en_US-lessac-medium`, `ru_RU-dmitri-medium`, `de_DE-thorsten-medium` are
  `universal`/os any/arch any. All have `source_revision="tts-models"`,
  `min_voicego=2.8.0`, `requires_plugin=">=1.1.0 <2.0.0"`, artifact
  `host_requirements` os/arch any, and point to the upstream `k2-fsa/sherpa-onnx`
  `tts-models` URLs.
- **rhvoice 1.0.2**: 19 assets unchanged (language and voices, `recommended` true
  only for `rhvoice-lang-ru` and `rhvoice-voice-irina`), `min_voicego=2.8.0`,
  `source_revision=1.18.5`. **espeak 1.0.1**: `espeak-data` recommended=true.

## 4. Local CLI checks (isolated temp roots)

CLI `/tmp/vg/bin/voicego` built statically with `main.version=2.8.1` from the local
toolchain. `plugin list --available --json` (embedded trust key) returned rc=0 and all
five plugins; `search` / `info` and `plugin asset list piper --json` / `newfon --json`
returned rc=0 with expected sizes, hashes, URLs and availability/compatibility.

**Fresh-install dry-run failure (local CLI defect).** On a fresh engine not yet installed,
selecting a recommended or explicit asset in `--dry-run` fails before any download:

- `voicego plugin install espeak-ng --dry-run --no-check --json` → rc=4,
  `error: plugin precondition: runtime requirement libespeak-ng is not satisfied`
  (`/tmp/vg/dry-espeak-ng.err`).
- `voicego plugin install piper --dry-run --no-check --json` → rc=4,
  `error: plugin precondition: runtime requirement piper_libsherpa_onnx_c_api_so is not satisfied`
  (`/tmp/vg/dry-piper.err`).
- `voicego plugin install newfon --asset newfon-rulex-data --dry-run --no-check --json` → rc=4,
  `error: plugin precondition: runtime requirement newfon_rulex_library is not satisfied`
  (`/tmp/vg/dry-newfon-explicit.err`).

Root cause: `previewInstallAssets` calls `buildAssetEnv`
(`internal/pluginmgr/asset_ops.go:1507`), whose environment never sets `pluginDir`
(`internal/pluginmgr/asset_plan.go:123`), while `installAssetsWithEnv` preflights with
`env.pluginDir` (`internal/pluginmgr/asset_ops.go:1474`). `newAssetEnvStandalone` sets
it (`internal/pluginmgr/asset_plan.go:119`), but fresh-install preview does not. Real
installs populate the staged plugin directory before preflight and succeed; existing
`TestFreshInstallRecommendedAssetBundledPrecondition`
(`internal/pluginmgr/phase3_compat_test.go:582`) covers real install, not dry-run.
`plugin install newfon --dry-run` without assets returns rc=0 because
`newfon-rulex-data` is `recommended=false`; `--dry-run --no-assets` also succeeds for
the others.

**Real installs into `/tmp/vg/xdg-install2`:**

- `espeak-ng` rc=0: installed plugin and recommended `espeak-ng-data`; bundled
  `libespeak-ng` and staged catalog `espeak_ng_data` satisfied; config seeded
  `voice_data_path=/tmp/vg/xdg-install2/data/voicego/engines/espeak-ng/data`; asset
  at `.../engines/espeak-ng/data/espeak-ng-data` (`/tmp/vg/real2-espeak-ng.json`).
- `newfon` rc=0: bundled library satisfied; warning `optional runtime requirement newfon_data is not satisfied`;
  config seeded/drop-in created (`/tmp/vg/real2-newfon.json`). Subsequent
  `plugin asset install newfon newfon-rulex-data --yes --no-reload` rc=0 installed at
  `.../engines/newfon/data/rulex`, seeded `data_path=.../engines/newfon/data`, satisfying
  `newfon_data` (`/tmp/vg/real2-newfon-rulex.json`). Asset dry-run on the already-installed
  engine returns rc=0 with the expected plan and seed (`/tmp/vg/asset-newfon-rulex.json`).
- `piper` real install with recommended model failed rc=1:
  `error: plugin download: read asset https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-piper-ru_RU-irina-medium.tar.bz2: context deadline exceeded (Client.Timeout or context cancellation while reading body)`
  (`/tmp/vg/real2-piper.err`). The 15,678,888 B piper bundle itself downloaded and
  cached with matching SHA256 (`23e170cb...`). Cause: `DefaultIndexTimeout = 30 * time.Second`
  (`internal/pluginmgr/catalog.go:40,147`) is used for all downloads
  (`internal/pluginmgr/download.go:120-122`), too short for a 67 MB upstream model.
  `piper --no-assets` fails rc=4 with the expected required `piper_models` precondition.

## 5. Discrepancies, risks and open questions

1. **CLI bug (test gap):** fresh-install `--dry-run` with selected/recommended assets
   fails preflight because `buildAssetEnv` leaves `pluginDir` empty. Add a
   dry-run regression test analogous to
   `TestFreshInstallRecommendedAssetBundledPrecondition`.
2. **CLI bug (timeout):** catalog/asset downloads inherit 30 s `DefaultIndexTimeout`;
   67 MB piper models exceed it on this link. Needs per-asset/large-download timeout
   or streaming/progress policy.
3. **Semantics confirmed, not a failure:** newfon data asset is optional and
   `recommended=false`, so a default newfon install warns until the asset is installed;
   `newfon-0.4.0` remains published but is no longer listed; `SHA256SUMS` is replaced
   (66 entries) while legacy v1 index/sig and 10 frozen assets stay byte-identical.
4. **Unverified in this run:** no arm64 binary was executed (only manifest, file and
   ELF checks); no daemon/audio path was started. Older non-frozen release digests
   cannot be independently re-read from GitHub after overwrite; see limitation above.
