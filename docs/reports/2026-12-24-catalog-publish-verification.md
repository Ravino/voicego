# Independent verification of plugin-catalog publish (run 51640619043)

- **Date:** 2026-12-24
- **Run:** `51640619043` (workflow_dispatch, head `28e8088bf4994df2cbc55759a731123514df9bd9`, conclusion `success`, all jobs including `sign / verify / publish` success).
- **Release:** tag `plugin-catalog`, fixed release id `494053678`, repo `Ravino/voicego`, draft/prerelease false.
- **Method:** read-only against GitHub release API/release downloads and downloaded workflow artifacts; no private signing key used or inspected.

## Verdict

| Item | Result |
|---|---|
| 1. Release assets, `SHA256SUMS`, frozen legacy untouched | **PASS** (note: `trust-key.json` is not a release asset by design) |
| 2. Cryptographic index signature + CLI smoke | **PASS** |
| 3. New `piper-streaming` 1.0.0 entries and 5 model assets | **PASS** |
| 4. Existing engine entries vs previous published catalog | **PASS** |
| 5. Superseded/unlisted policy and release hygiene | **PASS** |

### Exact hashes

```
b9f7c26798e21e955ed596618f046048142e15db1a0db508dcce91121c3814c8  plugin-index-v2.json
6ba6729b8bf697c26777922a2add5f78b94773c8c6dbb479b6c02bbc128572e7  plugin-index-v2.json.sig
5623655bc0d4c1bb4c1092b3de61d8359a176dcd941f2915da5049e597bbbfb5  plugin-index.json (frozen)
9bfcca7d465ca07a0570cb402161f063824edda60e25c4c9f9ca7a9feb8ed76e  plugin-index.json.sig (frozen)
3ed4bdc6e7ca193935b5758dff22310b57af902fb13d42e30934e08df1ada054  SHA256SUMS
```

## Findings

### 1. Release assets and checksums — PASS

- Present: `plugin-index-v2.json` (93885 B), `plugin-index-v2.json.sig` (140 B), `SHA256SUMS` (8381 B, 80 lines), frozen `plugin-index.json`/`plugin-index.json.sig` (updated 2026-12-23T11:19:25Z, unchanged), plus the 14 new `piper-streaming` assets and all previously released schema-2 assets.
- `trust-key.json` is **not** a release asset. This matches the implementation: the workflow writes `build/trust-key.json` only inside the ephemeral signing/smoke stage (`.github/workflows/plugin-catalog-publish.yml:2135`, not in the published signed catalog), and `docs/PLUGIN_CATALOG_AUTOMATION.md:443-452` instructs verifiers to construct `trust.json` from the documented public key. No key material is published.
- All 80 `SHA256SUMS` lines match the GitHub release asset API `digest` (`sha256:...`); downloaded `plugin-index-v2.json(.sig)` bytes match their `SHA256SUMS` entries directly. Coverage equals the schema-2 build output: 39 archives + 39 `.sha256` sidecars + `plugin-index-v2.json` + `.sig` = 80.
- All sidecar `.sha256` asset contents match `<digest>  <archive>\n` for their target archives.
- Frozen legacy inventory: `plugin_catalog_legacy_release.load_frozen_legacy_inventory()` / `verify_frozen_assets()` passed all 10 assets against release digests.
- Release inventory totals: 99 assets = 80 in `SHA256SUMS` + `SHA256SUMS` + 10 frozen legacy + 8 superseded.

### 2. Signature and CLI smoke — PASS

- Signature envelope: `key_id=voicego-catalog-2026`, 64-byte Ed25519 signature. Verified with project code `scripts/plugin_catalog_common.py` (`parse_signature_envelope` + `verify_ed25519(INDEX_SIG_DOMAIN, raw_index, sig, pub)`) using public key b64 `Nx/+D9fYbCJf9whKJ1+xv1q1eCc7awTq4cHGW/Z0q0c=`: **valid**. Tampered index (`raw + b"x"`) rejected: `False`.
- Both downloaded `piper-streaming` native bundles contain `plugin.json` + `plugin.json.sig`; both manifest signatures verify with the same publisher key over `MANIFEST_SIG_DOMAIN` (`valid True`).
- CLI smoke: `build/verify-cli/voicego plugin search --index ... --trust-key <local trust.json> --json` exited 0 and returned piper-streaming plugin and model entries (`search.json`).

### 3. New entries — PASS

- `piper-streaming` 1.0.0: `min_voicego=2.8.0`, `engine_protocol={major:1,min_minor:3}`, `source_url=https://github.com/Ravino/voicego`, `source_revision=d79a511d0639f14db1be335f91120f1d7111b5df`, `build_recipe=piper-streaming-source-build-v1`.
  - amd64: sha256 `02096445f07cb15b9fa9ddc962a12741db075eb6295ebc921d156ec93b4c73ac`, size 14028516.
  - arm64: sha256 `521ab2df61c447879c0c2c9f7a6ad6276ca00b68fbf0e93a49039fb90f075561`, size 16208386.
  - Both URLs point at `releases/download/plugin-catalog/piper-streaming-1.0.0-linux-<arch>.tar.gz`; downloaded archives match those hashes/sizes; embedded manifests report plugin_version 1.0.0, schema 2, source revision `d79a511...`, `min_voicego 2.8.0`, protocol `min_minor 3`, runtime requirements models_path + bundled libs. Index `host_requirements` (`linux`, arch, `glibc >= 2.29`, `glibcxx_max: null`, bundled `libespeak-ng.so.1`, `libgcc_s.so.1`, `libonnxruntime.so`, `libstdc++.so.6`) matches the bundle `lib/` contents.
- Five `piper_streaming_model` assets (`piper-streaming-en_US-amy-low`, `-en_US-lessac-medium`, `-ru_RU-dmitri-medium`, `-de_DE-thorsten-medium`, `-ru_RU-irina-medium`): all sha256/sizes match `plugins/upstreams.lock.json` expected artifacts, `build/piper-streaming-evidence-rehearsal/wrapper-out/*.sha256`, and release asset digests/sizes. All have `language` `en-US`/`ru-RU`/`de-DE`, `voice` stem without prefix, `source_url` `https://github.com/k2-fsa/sherpa-onnx/releases/tag/tts-models`, `source_revision=tts-models`, `kind=piper_streaming_model`, `requires_plugin=>=1.0.0 <2.0.0`, `min_voicego=2.8.0`, `build_recipe=split-streaming-bundle-v1`, `variant=data`, `os/arch=any`; only `piper-streaming-ru_RU-irina-medium` has `recommended=true`.
- `plugin_catalog_common.validate_catalog(published_index)` passes.

### 4. Existing entries vs previous published catalog — PASS

- Previous signed catalog recovered from the `plugin-catalog-signed` artifact of the immediately preceding successful run `51578412448` (2026-12-24T12:17Z; no successful run between it and `51640619043`). Its index signature verifies (`key_id=voicego-catalog-2026`); sha256 `31b73e2acb4753704c46d3dde23dbf7f554e581414fe146ad1b05e620fe20237` (78965 B).
- Previous plugins: `espeak`, `espeak-ng`, `newfon`, `piper`, `rhvoice`. Each plugin object is **identical** in the current index; top-level fields identical. No plugin, version, asset or bundle was dropped or changed. `piper-streaming` is a wholly new plugin (it was absent from the previous published index).
- All 39 release-hosted archive URLs in the published index resolve to existing release assets with matching digest and size.

### 5. Policy and hygiene — PASS

- Superseded/unlisted policy (`docs/PLUGIN_DISTRIBUTION.md:1680-1695`): 8 older non-frozen assets (`espeak-1.0.1` amd64/arm64 + sidecars, `espeak-data-1.0.0` + sidecar, `newfon-0.4.0-linux-amd64` + sidecar) remain on the release, are unlisted in the index, and are excluded from `SHA256SUMS`; frozen legacy assets are also excluded but byte-verified. This matches policy.
- Asset-name audit: all 99 release asset names match the allowed catalog/frozen naming pattern; no stray files, no `trust-key`/`key`/`pem`/`secret` asset names.
- No private key markers (`PRIVATE KEY`) in downloaded metadata files or in the release body; downloaded bundle archives contain no key-like filenames.

## Evidence paths

- `/www/voicego/build/catalog-verify-51640619043/` — downloaded `plugin-index-v2.json`, `.sig`, frozen `plugin-index.json(.sig)`, `SHA256SUMS`, local `trust.json`, `search.json`, and `piper-streaming-1.0.0-linux-{amd64,arm64}.tar.gz`.
- `/www/voicego/build/catalog-verify-51640619043-prev/prev-signed.zip` and `prev-plugin-index-v2.json` — prior published catalog from run 51578412448.
- `/www/voicego/scripts/plugin_catalog_common.py` — signature/catalog validation implementation.
- `/www/voicego/plugins/upstreams.lock.json`, `/www/voicego/plugins/build-revisions.json`, `/www/voicego/build/piper-streaming-evidence-rehearsal/wrapper-out/*.sha256` — expected pins/evidence.
- `/www/voicego/.github/workflows/plugin-catalog-publish.yml`, `/www/voicego/docs/PLUGIN_CATALOG_AUTOMATION.md`, `/www/voicego/docs/PLUGIN_DISTRIBUTION.md` — policy and publish contract.

## Notes / open questions

- Brief item 1 expected `trust-key.json` as a release asset; it is intentionally not published (public key is documented/embedded, private key never staged). Treat as a brief/design wording discrepancy, not a publish defect.
- `docs/PLUGIN_DISTRIBUTION.md` still says the piper-streaming catalog refresh is "not yet published"; it is now published and could use a doc update (out of scope for this read-only verification).
- Previous-catalog comparison used the preceding successful run's signed workflow artifact, not a historical copy of the release asset (GitHub does not retain deleted/overwritten asset history). Confidence high because no successful run occurred in between.
