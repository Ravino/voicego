# Plugin UX plan: model provisioning, installed-state consistency, catalog CI
Date: 2026-12-23 · Role: architect · Status: proposal for orchestrator/owner
## TL;DR / phased recommendation
Ship the user-visible loop first: make `voicego plugin install piper` install a
signed, catalog-described VITS model end-to-end, and make `search`/`list`/`info`
agree on `installed`/`managed`/`unmanaged`. Automate catalog publication in CI
only after the catalog schema and model-metadata flow stabilize; until then the
existing signed manual build remains the release path.
1. **Phase 1 (first):** installed-state parity fix (small, independent) + additive
   `model_assets` in catalog schema 1 + piper install-time model provisioning
   (default/recommended model, `--model` selection, atomic install, ledger,
   `info` visibility).
2. **Phase 1b:** standalone `voicego plugin model list|install|remove`;
   `update --check` model-change reporting; `remove --purge` model cleanup.
3. **Phase 2:** CI catalog build/sign/publish workflow (manual dispatch with
   protected environment first, then optional tag/release trigger).
## Evidence / current gaps

- Catalog publication is manual: `docs/PLUGIN_DISTRIBUTION.md:575-582`,
  `.github/workflows/release.yml:24-28`, `docs/ROADMAP.md:533-536`.
- Piper `model_requirements` is display-only and preflight needs an existing
  non-empty `model_dir`: `scripts/plugin_catalog_metadata.py:331-345`,
  `internal/pluginmgr/requirements.go:74-76,105-124`, `manifest.go:321-324`.
- Search reads only the managed ledger (`internal/pluginmgr/views.go:731-751`)
  while Info marks discovered binaries `installed:true, managed:false,
  status:"unmanaged"` (`views.go:1197-1200,1238-1242`); List sets
  `Installed:true, Status:"unmanaged"` (`views.go:890-892`), so Search is the
  `installed:false` outlier and text/JSON semantics differ.
- Piper scans direct children of `models_path` for `*.onnx` + `tokens.txt` +
  `espeak-ng-data/` (`cmd/voicego-engine-piper/catalog.go:70-150`); default is
  `~/.local/share/voicego/models` (`cmd/voicego-engine-piper/config.go:84-100`).
## Installed-state parity (Phase 1)
One shared classifier for Search/List/Info, no engine execution:
- `installed:true` iff ledger-managed OR an engine binary is discovered
  (matching current Info); `managed:true` only for ledger-managed. Discovered
  entries keep `installed:true, managed:false, status:"unmanaged"` with inferred
  version where available. Root-config-only stays `installed:false, status:"root-config"`.
- Add `managed`, `status`, `installed_version` to `SearchEntry` JSON; text
  renders `installed <ver> (unmanaged)` consistently in search/list.
- Regression tests across ledger-managed, unmanaged flat, unmanaged versioned,
  root-config-only and broken-ledger cases (text + JSON).
## Model assets (Phase 1 / 1b)
### Catalog schema (additive within schema 1)
Add optional `model_assets` array to each `CatalogVersion`, typed and validated
in `internal/pluginmgr/catalog.go`. Keep `model_requirements` untouched for old
clients (they ignore unknown fields). No `schema_version` bump, no signature
domain change (`voicego-plugin-index-v1\n`).
```json
"model_assets": [{
  "id": "piper-ru_RU-irina-medium", "display_name": "Russian (Irina, medium)",
  "language": "ru-RU", "voice": "ru_RU-irina-medium",
  "license": "<name>", "license_url": "https://...",
  "recommended": true, "install_path": "ru_RU-irina-medium",
  "assets": [{"variant": "linux-amd64", "os": "linux", "arch": "amd64",
    "url": "https://github.com/Ravino/voicego/releases/download/plugin-catalog/...",
    "sha256": "<64 lowercase hex>", "size": 12345678, "format": "tar.bz2"}]
}]
```

- `id` unique per version and safe; `install_path` one safe path component
  under `models_path`; `assets` reuse existing selection/URL policy (HTTPS
  TLS1.3, no HTTPS→HTTP redirect; `file://` only in a local signed index);
  `format` allows `tar.gz` and `tar.bz2`.
- Extraction reuses bundle safety rules (no absolute/`..`/symlink/hardlink/
  device; 512 MiB per-file and 2 GiB total caps) with optional single top-level
  directory unwrap; staged result must form a valid piper bundle layout.
- Curate entries explicitly in `scripts/plugin_catalog_metadata.py` (id, name,
  language, license, URL, sha256, size, recommended); never auto-discover
  upstream models.

### Trust and integrity (no unsigned auto-download)
- Downloads occur **only** after catalog signature verification against a
  trusted key (explicit `--trust-key`/env or embedded project key); custom
  catalogs require explicit trust as today.
- `--allow-unsigned` never enables model downloads: exit 2
  (`refusing to download models from an unsigned catalog`). Tests sign a test
  catalog with a test key and pass `--trust-key`.
- The signed catalog authenticates URL + `sha256` + `size`; no separate
  per-model signature in scope. Download to `$XDG_CACHE_HOME/voicego/downloads/<sha256>`;
  verify exact size while streaming and SHA-256 before extraction; re-verify
  cached files on `--offline` reuse. Tamper/invalid entry/unsafe archive → exit
  3, nothing written outside cache.
- Model ledger under `$XDG_STATE_HOME/voicego/models/` records catalog key id,
  model id, sha256/size, install path, owning plugin/version; per-directory
  marker detects user modification. `publisher_key` remains bundle-only;
  document that model assets rely on catalog signature + digest.
### Commands, behavior, exit codes
- `voicego plugin install piper[@V]` adds
  `[--model ID]... [--all-models] [--no-models] [--yes] [--dry-run] [--offline]`.
  If the version has `model_assets`: TTY lists ids, sizes, license links,
  destinations and default selection = `recommended` entries, confirming before
  download; non-interactive requires `--yes` or explicit `--model`/`--all-models`
  else exit 2. `--yes` accepts shown licenses. `--dry-run` prints the plan
  (bytes, paths, licenses) without downloading. `--no-models` skips downloads;
  preflight still requires usable user-supplied `models_path` (exit 4).
  `--offline` uses cached archives only; missing cache exit 1.
- Transaction: download/verify/stage models + engine, seed config to resolve
  effective `models_path`, then commit dirs/engine/ledger with existing
  journal/rollback; failure leaves activation, ledger and config unchanged
  (cache downloads may remain). Unmanaged target dir or marker mismatch → exit 5,
  never overwrite. Same-sha reinstall is idempotent no-op. Preflight sees staged
  models; reload behavior unchanged.
- `info piper` shows models (id, size, license, installed/managed/available,
  recommended) in text and JSON.
- `update piper` updates engine only, never downloads models implicitly;
  `--check` reports engine and per-model changes (new/changed/removed);
  `--refresh-models` opts into managed-model updates under the same transaction
  rules (`--yes` required non-interactively). Removed catalog models are kept
  with a warning.
- `remove piper` removes engine and reports kept model size; `--purge` also
  deletes unchanged managed models (modified dir conflicts exit 5 unless
  `--force`; unmanaged dirs never touched).
- Phase 1b: `voicego plugin model list [engine]`,
  `model install <engine> <id>...`, `model remove <engine> <id>...` with
  `--dry-run/--yes/--offline` and same trust/cache/transaction rules, so adding
  a voice later does not reinstall the engine.
- Exit codes: 0 ok/no-op; 1 I/O/network; 2 usage/policy (root, missing trust
  key, unsigned model download, missing non-interactive consent); 3
  signature/validation/hash/archive; 4 preflight/conformance/reload; 5 conflict.

## CI catalog publication (Phase 2)
- New `.github/workflows/plugin-catalog.yml`: initially `workflow_dispatch`
  only (`publish` default false, `key_id` default `voicego-catalog-2026`);
  optionally `workflow_call`/release-tag trigger after bake-in. Top-level
  `permissions: contents: read`, concurrency group
  `plugin-catalog-publish` with `cancel-in-progress: false`; never on
  `pull_request` or untrusted refs.
- Split jobs: `build` (no secrets) produces bundles + unsigned catalog + model
  metadata; `sign` runs in protected Environment `plugin-catalog` (required
  reviewers) with secret `VOICEGO_PLUGIN_SIGNING_KEY_PEM`; `publish` has only
  `contents: write` and uploads to fixed tag `plugin-catalog` via
  `gh release upload --clobber`.
- Secret distinction: `VOICEGO_PLUGIN_TRUST_KEY_ID` / `..._B64` repo variables
  remain public verification inputs; private key is an environment secret, never
  a variable. Sign job verifies derived public key matches those variables.
- Key handling: materialize from env to `$RUNNER_TEMP` mode 0600 outside the
  workspace without echoing; no `set -x`; `if: always()` cleanup shreds it;
  never upload it or include it in artifacts; optionally scan logs/artifacts for
  key bytes. Verify signed index with built CLI + public trust JSON and check
  model URLs reachable before publish; `--generated-at` omitted; keep old
  versioned archives for pinned installs.
- Open CI dependency: native RHVoice/piper/newfon/espeak bundle builds need
  toolchains/network not present in release.yml; Phase 2 should start with
  reproducible hosted-runner subset or pinned prebuilt bundles rather than block
  the model UX.

## Non-goals
Third-party submission/publisher policy beyond `publisher_key`, dependency
resolver, silent model updates, model conversion UI, Windows/macOS,
system-wide installs, zstd, resumable downloads, automatic license clearance.
## Test, security and validation
- Schema tests: invalid ids/paths/URLs/checksums, duplicate ids, variant
  selection, old catalogs without `model_assets`.
- Extractor adversarial tests: `..`, absolute paths, symlinks/hardlinks,
  devices, oversized/bomb archives, trailing data, wrong layout; tampered
  catalog/hash/size → exit 3, no writes.
- Trust/lifecycle tests: unsigned catalog + `--allow-unsigned` refuses model
  download (exit 2); custom catalog without trust key exit 2; offline cache
  verification and poisoning rejection; rollback on model/engine/preflight
  failure; idempotent reinstall; unmanaged/modified conflict exit 5; remove/
  purge/update contracts; non-interactive flag matrix; root refusal; dry-run
  writes nothing; list/search/info parity.
- CI tests: dry-run uploads no signatures; sign job only in protected env;
  public-key mismatch fails; no key in logs/artifacts; publish concurrency
  locked. Run `/gate`; `/live-test` only for daemon auto-reload path.
- Metrics: clean-home `voicego plugin install piper --yes` yields active piper
  with ≥1 voice, zero manual file placement (record time/bytes); zero
  installed-state disagreements in tests; CI signed catalog verifiable by the
  release CLI with zero key leakage.

## Open questions
- Recommended default piper model(s) (language/size/license); are upstream
  sherpa-onnx URLs acceptable or must assets be mirrored (redistribution)?
- Does `--yes` imply license acceptance, or is `--accept-license` needed?
- Model storage under effective `models_path` with multiple piper instances?
- Owner approval for protected-environment approval on every publish and later
  release-tag auto-publish; signing secret custodian?
- CI native bundle build scope/resources for RHVoice/piper/newfon.
