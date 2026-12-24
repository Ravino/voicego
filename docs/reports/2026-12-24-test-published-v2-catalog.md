# Post-publish verification: plugin-catalog release (schema-2 catalog)

Date: 2026-12-24 (verification run). Repo: `Ravino/voicego`, release `plugin-catalog`.
Scope: read-only against GitHub; isolated local test dirs (`/tmp/vg`, `/run/user/1000/vgt/*`).
Trust key: id `voicego-catalog-2026`, public b64 `Nx/+D9fYbCJf9whKJ1+xv1q1eCc7awTq4cHGW/Z0q0c=`.

## Result summary

| Item | Verdict |
|---|---|
| v2 index signature | PASS |
| Frozen legacy inventory (10 assets) | PASS |
| v2 asset references (release-hosted) | PASS (24/24) |
| External piper model artifacts | PASS (2/2 full download: sha256 + size match) |
| SHA256SUMS (50 entries) | PASS |
| CLI list/search/info/install + isolated daemon | PASS |

## 1. Release assets and signature

- `gh release view plugin-catalog --repo Ravino/voicego`: 61 uploaded assets.
- Downloaded all 61 assets (237 MiB) via `gh release download plugin-catalog --repo Ravino/voicego --dir /tmp/vg/pv2/release`.
- CLI built statically: `CGO_ENABLED=0 go build -o build/verify-cli/voicego ./cmd/voicego`.
- Verified `plugin-index-v2.json` against `/tmp/vg/pv2/trust-key.json` via the production CLI
  verification path (`voicego plugin list --available --index <release>/plugin-index-v2.json --trust-key ...`): exit 0, 4 plugins.
- Negative control: a tampered copy of the index with the original `.sig` was rejected:
  exit 3, `error: plugin verify: catalog signature verification failed: invalid signature from key "voicego-catalog-2026"`.
- `plugin-index-v2.json` schema_version = 2; assets = 4 plugins
  (espeak 1.0.1, newfon 0.4.0, piper 1.1.0, rhvoice 1.0.2).
- `plugin-index-v2.json.sig` key_id = `voicego-catalog-2026`, 140 bytes.

## 2. Frozen legacy assets

Compared byte-for-byte against `FROZEN_LEGACY_RELEASE_ASSETS` via
`scripts/plugin_catalog_legacy_release.py::load_frozen_legacy_inventory`:
all 10 names present, sizes and sha256 matched, and each `.tar.gz.sha256`
sidecar content matched the frozen digest.

| Asset | Size | SHA256 (prefix) | Status |
|---|---:|---|---|
| plugin-index.json | 21880 | 5623655bc0d4… | OK |
| plugin-index.json.sig | 140 | 9bfcca7d465c… | OK |
| espeak-1.0.0-linux-amd64.tar.gz | 9768855 | 99763b67cc7c… | OK |
| espeak-1.0.0-linux-amd64.tar.gz.sha256 | 98 | 6b80d3dc294d… | OK |
| newfon-0.3.0-linux-amd64.tar.gz | 10613773 | d17b494b50df… | OK |
| newfon-0.3.0-linux-amd64.tar.gz.sha256 | 98 | 76374d82318b… | OK |
| piper-1.0.0-linux-amd64.tar.gz | 19555573 | 4687ab5802e0… | OK |
| piper-1.0.0-linux-amd64.tar.gz.sha256 | 97 | 655df775185a… | OK |
| rhvoice-1.0.1-linux-amd64.tar.gz | 9743050 | 179b838596bc… | OK |
| rhvoice-1.0.1-linux-amd64.tar.gz.sha256 | 99 | ed56e600b952… | OK |

## 3. v2 index asset references

- 26 asset descriptors in the index: 24 point to release-hosted
  `https://github.com/Ravino/voicego/releases/download/plugin-catalog/...`;
  all 24 files exist in the release with exact sha256 and size match
  (4 plugin bundles, 1 espeak data asset, 19 RHVoice language/voice assets).
- The remaining 2 descriptors are piper model artifacts hosted upstream
  (`k2-fsa/sherpa-onnx` `tts-models` release). Both descriptors carry `sha256`
  and `size`; both archives were downloaded in full into an isolated temp dir
  and verified byte-for-byte:
  - `ru_RU-irina-medium` (`vits-piper-ru_RU-irina-medium.tar.bz2`):
    size 67153308, sha256 `1fc0f54e5e084fe287c07909f2f6e0ba6d857864cf800e3ab80286a4e8233008` — MATCH.
  - `en_US-amy-low` (`vits-piper-en_US-amy-low.tar.bz2`):
    size 67095344, sha256 `c70f5284a09a7fd4ed203b39b2ff51cac1432b422b852eb647b481dade3cf639` — MATCH.
  - No descriptor gap: both external descriptors include `sha256`; temp downloads removed after verify.
- Pipeline check (report only): the publish workflow already downloads both
  archives in `build-data-and-catalog` via `contrib/build/smoke/fetch_piper_models.py`
  (`--lock plugins/upstreams.lock.json`, fresh stage each run), which verifies full
  sha256+size against the lock before staging; `contrib/build/smoke/verify_stage.py`
  re-verifies staged files and checks that the catalog descriptors equal the lock
  pins. CLI install also verifies `sha256`/`size` on download (`internal/pluginmgr/download.go`).
  Optional hardening only: a post-publish job could re-download the two upstream
  archives and compare against the published index (currently post-verify is
  release-scoped and does not re-fetch external URLs).
- `SHA256SUMS` contains 50 entries (24 archives + 24 `.sha256` sidecars +
  `plugin-index-v2.json` + `.sig`); all 50 file digests matched.
- No unreferenced release files other than the 24 per-asset `.sha256` sidecars.
  No missing expected files.

## 4. CLI behavior and real install

Isolated env: unique `HOME` + XDG data/config/state/cache/runtime under
`with_test_tmp.sh`; root config with `null` output module and an isolated UNIX socket.

- `plugin list --available`: 4 plugins (apt-style entries with description, assets,
  license, source, size, host requirements, compatibility). Exit 0.
- `plugin search`: 4 plugins with versions 1.0.1 / 0.4.0 / 1.1.0 / 1.0.2. Exit 0.
- `plugin info rhvoice`: full metadata, 19 assets, host compatibility yes. Exit 0.
- `plugin install rhvoice --yes --no-reload` (default recommended assets):
  - downloaded from the public release: `rhvoice-1.0.2-linux-amd64.tar.gz` (6677483 B),
    `rhvoice-lang-ru-1.0.0.tar.gz` (1541774 B), `rhvoice-voice-irina-1.0.0.tar.gz` (12252547 B);
  - exit 0; installed rhvoice 1.0.2; assets `rhvoice-lang-ru` and `rhvoice-voice-irina`
    installed and verified;
  - seeds applied in `$XDG_CONFIG_HOME/voicego/engines/rhvoice.toml`:
    `data_path = .../engines/rhvoice/data`, `default_voice = "Irina"`,
    `default_language = "ru"`;
  - managed drop-in created at `engines.d/rhvoice.toml`; ledger written under
    `$XDG_STATE_HOME/voicego/{plugins,assets}/rhvoice.json`.
- `plugin asset verify rhvoice`: both assets `ok`; exit 0.
- Isolated test daemon (`build/verify-cli/voicegod -config <isolated root>`, null sink,
  own socket, own process group, terminated via `kill -TERM -<pgid>`):
  - engine rhvoice reached READY (voices=1), warmed in ~122 ms; null sink prewarmed;
  - SSIP `LIST SYNTHESIS_VOICES` => `249-Irina<tab>ru<tab>RU`;
  - default-voice `SPEAK` produced `225 OK MESSAGE QUEUED`, `701 BEGIN`, `702 END`;
  - `plugin info rhvoice` / `plugin list --installed` reported active 1.0.2 with no restart pending.

## Observations / discrepancies

- No catalog, signature, digest, size, or install discrepancies found.
- During the earlier isolated CLI runs (before setting `XDG_RUNTIME_DIR`), `plugin info`/`list`
  reported `restart pending` because the CLI reads the daemon `runtime.json` under the
  ambient `$XDG_RUNTIME_DIR` (read-only; the production runtime state was observed, not modified).
  With an isolated `XDG_RUNTIME_DIR` and our own daemon, state was consistent.
- All 26 v2 index asset references are now content-hash verified: 24 release-hosted
  plus 2 external piper model archives (full sha256 and size match; descriptor gap: none).
- Test dirs under `/tmp/vg` and `/run/user/1000/vgt/{0a,41}` were removed; no test daemons or
  engine processes were left running. No repository changes were committed.

## 5. Follow-up: external piper model content verification

- Command: `VOICEGO_TEST_TMP_ROOT=/tmp/vg ./scripts/with_test_tmp.sh bash /tmp/vg/pv2f-scripts/check_models.sh`
  (isolated temp run dir; downloads fetched with `curl -fsSL` from the URLs in the
  published `plugin-index-v2.json`; `python3 -I` compared descriptor vs actual).
- Both descriptors include `sha256`; both full-file sha256 and size matched
  (see section 1). Exit code 0.
- `with_test_tmp.sh` fell back to `/run/user/1000/vgt/<hex>` because `/tmp/vg`
  has a group-writable ancestor (same as earlier runs); the run dir was removed
  on exit. Script dir `/tmp/vg/pv2f-scripts` removed afterwards.
- Workflow capability: `fetch_piper_models.py` + `verify_stage.py` already verify
  these hashes on every publish (lock-pinned), so no pipeline change is required.
