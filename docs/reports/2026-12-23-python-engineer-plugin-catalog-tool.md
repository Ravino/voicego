# Plugin catalog build/sign/publish tooling

Date: 2026-12-23
Agent: python-engineer

## Scope and files

Added Python 3.10-compatible stdlib tooling (optional `cryptography`; OpenSSL 3 fallback) under `scripts/`:

- `scripts/plugin_catalog_common.py` — W6 schema-1 validation, deterministic USTAR/gzip archive writer and reader, signature envelope parsing, Ed25519 PKCS#8 PEM signer/verifier with domain separation, legacy bundle validation, config schema/manifest/catalog validation, atomic checked file writes.
- `scripts/plugin_catalog_metadata.py` — per-engine metadata for RHVoice, Piper and Newfon, exact `config_schema`, runtime requirements, Piper `model_requirements`, manifest/catalog builders, newfon enumerated voices, dynamic voice mode for RHVoice/Piper.
- `scripts/build_plugin_catalog.py` — CLI that converts legacy schema-1 bundle dirs (or imports/builds classic espeak via `scripts/build_espeak_plugin_bundle.py`), emits deterministic `${engine}-${version}-linux-${arch}.tar.gz` with `plugin.json` at archive root and `plugin.json.sig` inside signed bundles, writes `plugin-index.json` and its `.sig`, and optionally publishes with `gh release`.

No Go files, Makefile, `.github`, existing docs, or `scripts/build_espeak_plugin_bundle.py` were changed. The follow-up Piper fix updated `cmd/voicego-engine-piper/piper.example.toml`, its bundled copy `build/piper-bundle/piper.example.toml`, and the matching `build/piper-bundle/manifest.json` file hash. The production catalog was rebuilt from the fresh `build/{rhvoice,piper,newfon}-bundle` directories into `build/catalog`, published to GitHub release tag `plugin-catalog` in `Ravino/voicego` (10 assets), and verified live. After the RHVoice 1.0.1 fix it was regenerated with `--force` and re-uploaded with `--clobber`; stale `rhvoice-1.0.0` assets were pruned. No legacy bundle directory was otherwise modified.

## Usage

Signed local four-plugin build (defaults to `build/catalog` output when `--out-dir` omitted):

```sh
python3 scripts/build_plugin_catalog.py \
  --engines rhvoice,piper,newfon \
  --bundle rhvoice=build/catalog-work/snapshot-rhvoice \
  --bundle piper=build/catalog-work/snapshot-piper \
  --bundle newfon=build/catalog-work/snapshot-newfon \
  --espeak-legacy-dir build/catalog-work/snapshot-espeak \
  --signing-key /home/evgeniy.nekrasov/.config/voicego/signing/plugin-catalog-ed25519.pem \
  --key-id voicego-catalog-2026 \
  --out-dir build/catalog
```

Notes:

- `--engines` defaults to `rhvoice,piper,newfon`; espeak is added automatically when `--espeak-bundle` or `--espeak-legacy-dir` is passed.
- `--espeak-bundle` accepts a prebuilt W6 classic espeak archive; `--espeak-legacy-dir` converts a legacy espeak bundle through the existing wrapper.
- `--url-base` defaults to `https://github.com/Ravino/voicego/releases/download/plugin-catalog/`.
- `--signing-key` points to an external Ed25519 PKCS#8 PEM key; never copy it into the repository. `--allow-unsigned` produces a local unsigned dry run (no `publisher_key`, no `plugin.json.sig`, no `plugin-index.json.sig`). `--force` overwrites existing outputs and removes a stale unsigned index signature.
- `--publish` is opt-in; it creates/uses release tag `plugin-catalog` in `--release-repo` (default `Ravino/voicego`) and uploads with `gh release upload --clobber` for idempotent re-runs.
- Optional `--generated-at` sets catalog `generated_at`; by default it is omitted to keep outputs byte-for-byte deterministic.

## Verification evidence

Environment: Python 3.13 host, scripts checked as 3.10-compatible (`ast.parse` passed); Go toolchain sourced as instructed; scratch CLI built at `build/catalog-work/voicego-cli` from current source (the checked-in `build/voicego` was stale and lacked `plugin` commands).

1. **Signed full build** (`test-final-all`, snapshots + espeak legacy wrapper, real external key, key id `voicego-catalog-2026`): exit 0; publisher public key printed `Nx/+D9fYbCJf9whKJ1+xv1q1eCc7awTq4cHGW/Z0q0c=` (expected). Outputs:

   - `espeak-1.0.0-linux-amd64.tar.gz`: 9,765,493 bytes, sha256 `5daf69be71c41e0d0de219698c47937a72365bac8994fe870e19242ed085bd06`
   - `newfon-0.3.0-linux-amd64.tar.gz`: 10,613,765 bytes, sha256 `81a4c18ec30f286d7e744827f5611743a9d0a10e352267fba5f40d509afea20d`
   - `piper-1.0.0-linux-amd64.tar.gz`: 19,555,415 bytes, sha256 `8199ccfb36f11bd02d1d63bf82e60840c36b28dba2118abdc91364ab5d8a11cc`
   - `rhvoice-1.0.0-linux-amd64.tar.gz`: 9,743,096 bytes, sha256 `293ada07def4f0d6f65bcd5dbf5131b0c05f02a4417c49fd447726527a4fbbf3`
   - `plugin-index.json`: sha256 `da563d82344d20d22d519f9dd139ded0f5902abdfcc2d0e3933f380955f49e2e`
   - `plugin-index.json.sig`: key id `voicego-catalog-2026`, self-verified by builder.

2. **Determinism:** two fresh builds into separate output dirs (`test-final-check`, `test-final-check2`) are byte-identical (`diff -rq` clean); both RHVoice archive sha256 `293ada07...` and index sha256 `f2f47e70...`. Earlier repeated four-plugin build was also identical (`diff -rq` clean).

3. **Host catalog validation:** `build/catalog-work/voicego-cli plugin search --index build/catalog-work/test-final-all/plugin-index.json --trust-key build/catalog-work/trust-catalog.json --json` exit 0; catalog source and key id reported, four plugins `espeak/newfon/piper/rhvoice` displayed with public key and expected tags. Unsigned catalog search with `--allow-unsigned` exit 0 with unsigned warning; signed search without trust key fails as expected. (Local `--index PATH` must be used without `--offline`; `--offline` reads the cache only.)

4. **Host bundle validation:** signed Newfon bundle install from generated archive (`plugin install --file ... --trust-key ... --no-reload --no-check --yes --json`) exit 0 with all requirements satisfied as bundled. Unsigned Newfon and RHVoice archives passed host requirements, config schema, template and candidate validation in an isolated test home. Newfon static voices and all config keys were accepted.

5. **Piper requirement check:** the tracked and bundled Piper templates now use `models_path = ""` (empty probes `~/.local/share/voicego/models` first, then legacy and system directories; `~` is not expanded by the engine). With the fresh bundle, host install fails preflight with exit 4 when the user models directory is absent (`runtime requirement piper_models is not satisfied`), and succeeds with all four requirements satisfied when `$HOME/.local/share/voicego/models` is a non-empty directory. Seeded Piper config keeps `models_path = ""`.

6. **OpenSSL fallback:** exercised `_openssl_public_key`, fallback `pkeyutl` signing (via a temporary public-message file, never a copied key) and verification against the real external key; fallback output verified with a 64-byte Ed25519 signature and matching public key. The fallback never writes private-key bytes into the work tree.

7. **Publish dry check:** fake `gh` in `PATH` verified `release view`, conditional `release create --latest=false`, and `release upload --clobber` with the four produced assets for an unsigned Newfon dry run. No real GitHub publication was performed.

8. **Converted metadata details:** RHVoice config schema has 5 fields, Piper 8 fields, Newfon 16 fields; Newfon voices mode is `enumerated` with four `newfon-*` voices and language `ru`; RHVoice/Piper use dynamic voice mode. RHVoice declares system `libRHVoice.so.5` and system/user data directory requirements; Piper declares three bundled shared libraries and a user-provided model directory with model requirements metadata; Newfon declares bundled Rulex library/dictionary and locale requirements. All manifests use `engine_protocol` 1.0 and `min_voicego` 2.7.0.

9. **Production build (fresh bundles + RHVoice 1.0.1 fix, 2026-12-23):** `build/catalog` contains four assets + `.sha256` files, `plugin-index.json` and `plugin-index.json.sig`; default GitHub release asset URLs; all four bundles and the index have valid Ed25519 signatures against `Nx/+D9fYbCJf9whKJ1+xv1q1eCc7awTq4cHGW/Z0q0c=` with key id `voicego-catalog-2026`. Index versions: rhvoice `1.0.1`, piper `1.0.0`, newfon `0.3.0`, espeak `1.0.0`.

   - `rhvoice-1.0.1-linux-amd64.tar.gz`: 9,743,047 bytes, sha256 `5232081f56901b68416fc849ad09a66021d57623e550b416ac72300d28f315ec`; contains fixed binary sha256 `2eaa99b38549d9a2c49686dd002b884952c70cf305f717d6b2d4024748b3ff16`; `.sha256` 99 bytes.
   - `piper-1.0.0-linux-amd64.tar.gz`: 19,555,522 bytes, sha256 `68b2e520bf51419a5675a955f2ebcd4569ec0b1c3a192712a87a6a095f23f8b3`; `.sha256` 97 bytes.
   - `newfon-0.3.0-linux-amd64.tar.gz`: 10,613,772 bytes, sha256 `9bcad3fc20901746b8bff179d31d239028e98d6081375990e4f3f4c4618e9fd1`; `.sha256` 98 bytes.
   - `espeak-1.0.0-linux-amd64.tar.gz`: 9,768,855 bytes, sha256 `99763b67cc7cccafe6c09205de563b715bdba304cb7e5882339cc708c6bbd610`; `.sha256` 98 bytes; its archive includes `plugin.json.sig` (the prebuilt wrapper archive was unsigned and got signed during import without modifying the source).
   - `plugin-index.json`: 19,764 bytes, sha256 `aa6b0ca28e3c40e6215a195cd599827aaf47ed975e4e67bbac9fc83c24ee3a8e`; `plugin-index.json.sig`: 140 bytes, sha256 `6b8ebd12a62d712084aaf1c9d6886c4f0fc199208599111745f3b02a238784d3`.

   Host signed `plugin search --index build/catalog/plugin-index.json --trust-key build/catalog-work/trust-catalog.json --json` exit 0, four plugins with expected tags/publisher key. With a signed scratch catalog using `file:///www/voicego/build/catalog/` asset URLs and isolated XDG/HOME, `plugin info` for all four exit 0; install dry-runs exit 0 for espeak/newfon/rhvoice; actual installs exit 0 for piper (with models dir present), newfon (all bundled requirements), espeak (system libespeak), and rhvoice (system library/data). All operations ran in `build/catalog-work/prod-validate-home`; no production XDG/voicegod was touched.

   **Published release (RHVoice 1.0.1 update):** https://github.com/Ravino/voicego/releases/tag/plugin-catalog (tag `plugin-catalog`, 10 assets: index, signature, four bundles and four `.sha256` files). The existing release was updated idempotently with `gh release upload --clobber`; stale `rhvoice-1.0.0-linux-amd64.tar.gz` and `.sha256` were deleted from the release and local `build/catalog`. `gh release view plugin-catalog -R Ravino/voicego --json assets` listed all 10 assets `uploaded` with the sizes above. Downloaded `plugin-index.json` and `.sig` into `build/catalog-verify/`; bytes match `build/catalog` and signature verifies against `Nx/+D9fYbCJf9whKJ1+xv1q1eCc7awTq4cHGW/Z0q0c=` with key id `voicego-catalog-2026`. The new RHVoice 1.0.1 URL returned 302 via `curl -I` and HTTP 200 following redirects.

   **Live sandbox validation with installed release CLI (`/home/evgeniy.nekrasov/.local/bin/voicego` v2.7.2, default trust, no `--index`/`--trust-key`/`--allow-unsigned` flags):** isolated HOME/XDG under `build/catalog-work/release-sandbox` with dummy engine/null output. `plugin search rhvoice --json` exit 0 (1.0.1, default GitHub index, key id `voicego-catalog-2026`); `plugin info rhvoice --json` exit 0 (latest/selected 1.0.1); `plugin install rhvoice --yes --no-reload --json` exit 0, downloaded `rhvoice-1.0.1-linux-amd64.tar.gz`, sha256 `5232081f...`, signed key id `voicego-catalog-2026`, both requirements satisfied (`libRHVoice.so.5.1.0`, `/usr/share/RHVoice`), installed binary sha256 `2eaa99b3...`, manifest 1.0.1; `plugin list --json` exit 0 (rhvoice active 1.0.1); `plugin update rhvoice --check --json` exit 0 (`up-to-date` 1.0.1); `plugin remove rhvoice --yes --json` exit 0 (removed 1.0.1, version dir gone). No production XDG/voicegod was touched.

## Risks and open questions

- **Piper template path:** fixed in this pass: `models_path = ""` avoids engine `~` non-expansion and probes `~/.local/share/voicego/models` first. The published bundle includes the updated template/hash.
- **Catalog tags:** docs show only the classic espeak example (`["espeak","classic"]`); current catalog tags are `["rhvoice"]`, `["piper"]`, `["newfon"]`, while manifests retain engine-specific tags such as `rhvoice_real`/`piper_real`. If catalog search/filtering should expose those internal tags, they can be added, but no documented requirement was found.
- **`generated_at`:** omitted by default for reproducibility; pass `--generated-at` when a release timestamp is desired.
- **Production release:** built in `build/catalog` and published to GitHub release tag `plugin-catalog`; the external signing key is required for future publications and was not copied into the repository.
- **Classic espeak catalog tags/variant:** delegated to the existing wrapper manifest for metadata while catalog tags follow the wrapper convention `["espeak","classic"]` and asset variant `bundled`. Prebuilt unsigned espeak bundles are signed into a deterministic staged archive when `--signing-key` is given.
