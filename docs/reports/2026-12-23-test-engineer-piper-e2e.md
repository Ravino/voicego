# Piper provisioning end-to-end acceptance — 2026-12-23

## Scope and environment

- Worktree: `/www/voicego` (dirty worktree; no source edits made by this test).
- Go toolchain: Go 1.26.12 (`env -u GOROOT -u GOTOOLCHAIN -u GOPATH GOCACHE=/www/voicego/.toolchain/gocache PATH=/usr/bin:/bin go ...`); `free -g` showed ~20 GB available, no `GOMAXPROCS` clamp needed.
- Isolated test root: `/tmp/user/1000/voicego-test/piper-e2e-20261223` (`E2E` below), HOME/XDG and `TMPDIR` all beneath it; null sink only.
- Fresh binaries in `/www/voicego/build/piper-e2e/bin/`: `voicego` (17,207,458 B), `voicego-plugin` (19,528,904 B), `voicegod` (24,477,555 B).
- Existing piper bundle `/www/voicego/build/piper-bundle` verified current: plugin 1.0.0, engine SHA-256 `b1f1a16c...`, all manifest hashes match.
- Real piper 1.0.0 bundle and real upstream model tarball; signed local piper-only catalog; temporary Ed25519 test key (`key_id=voicego-test-e2e-20261223`, PKCS#8 PEM mode 600), deleted after the run. No production key or production paths touched.

## Checks

| Check | Result | Evidence |
|---|---|---|
| Signed catalog build + index signature | PASS | `scripts/build_plugin_catalog.py --signing-key ... --key-id voicego-test-e2e-20261223 --engines piper --bundle piper=build/piper-bundle --out-dir "$E2E/catalog" --url-base file://$E2E/catalog` (via `--work-dir`); `plugin-index.json` 6,741 B and `.sig` 145 B; Python `verify_ed25519` returned true. Catalog includes `ru_RU-irina-medium` (recommended, 67,153,308 B, SHA-256 `1fc0f54e...`) and `en_US-amy-low` (not recommended, 67,095,344 B, SHA-256 `c70f5284...`). Bundle archive 19,555,572 B, SHA-256 `4ffe74a8...`. |
| Fresh `voicego plugin install piper --yes --no-reload` | PASS | Exit 0, 68 s; downloaded real upstream tarball to `$E2E/xdg/cache/voicego/downloads/1fc0f54e...` (size and SHA-256 match); output marked `[recommended] [downloaded]`. Warning (non-fatal): `model_requirements are displayed only; automatic model downloads are deferred`. |
| Installed engine layout | PASS | `$E2E/xdg/data/voicego/plugins/piper/1.0.0/voicego-engine-piper` (19,804,904 B, mode 755), bundled `lib/*.so`, manifests/signature; activation symlink `$E2E/xdg/data/voicego/plugins/voicego-engine-piper -> piper/1.0.0/voicego-engine-piper`; drop-in `$E2E/xdg/config/voicego/engines.d/piper.toml` (319 B); seeded config `$E2E/xdg/config/voicego/engines/piper.toml` (14,130 B) with `models_path` and `default_voice = "ru_RU-irina-medium"`; plugin ledger and model ledger present. |
| Installed model layout | PASS | `$E2E/home/.local/share/voicego/models/vits-piper-ru_RU-irina-medium/` contains `ru_RU-irina-medium.onnx` (63,149,192 B), `.onnx.json` (4,765 B), `tokens.txt` (899 B), `espeak-ng-data/`, `MODEL_CARD`, marker `.voicego-model.json`; model ledger records 359 files / 81,146,778 B / tree SHA-256 `dcc9c02e...`. |
| `voicego plugin list/info` | PASS | `list`: `piper  Piper (sherpa-onnx)  1.0.0  installed 1.0.0`. `info`: installed yes, managed yes, signature signed (`voicego-test-e2e-20261223`), requirements satisfied, `ru_RU-irina-medium [recommended, installed, managed]`, `en_US-amy-low [available]`; JSON agrees. Test-path-only warning: default user plugin dir rejected because ancestor `/tmp/user/1000/voicego-test` is mode 0770 (see notes). |
| `voicego-plugin check` against installed engine | PASS | Exit 0 in 2 s: `{"binary":".../voicego-engine-piper","config":".../engines/piper.toml","ok":true}`. |
| Isolated daemon + null sink + Russian SPEAK | PASS | Fresh `voicegod` started with `scripts/start_test_daemon.sh` (test binary + safe libexec under `/run/user/1000/voicego-test/...`; guard verified FRESH). Log: piper preloaded `ru_RU-irina-medium` in 394.6 ms; `sink opened endpoint=null`; SSIP `SPEAK` of `Привет, это тест синтеза речи.` returned 230/225, `701 BEGIN`, `702 END`; total 93.2 ms, first 701 at 91.7 ms; shutdown metrics `audio_bytes_written_total=112332`, `requests_completed_total=1`, clean shutdown. Stopped only our verified process group (SIGTERM); no leftover test processes. |
| `--dry-run` writes nothing (install artifacts) | PASS with note | First run with no root config exited 2 (`root config ... does not exist or is not readable`) and wrote nothing. After seeding minimal isolated root config, exit 0; printed piper 1.0.0 plan, config/drop-in seeds, models path and selected `ru_RU-irina-medium` (64.0 MiB). Filesystem diff: no plugin/model/config/download/ledger files; however `$XDG_CACHE_HOME/voicego/catalog/plugin-index.json{,.sig}` and `$XDG_STATE_HOME/voicego/mutation.lock` were created (matches existing tests/spec, which forbid install/download/model writes). |
| Reinstall idempotency | PASS | Direct second `plugin install piper` exits 5 (`plugin conflict: plugin piper is already installed; use voicego plugin update piper`). `plugin remove piper --yes --no-reload` exits 0, keeps model and seeded config. Reinstall exits 0 (10 s), prints `[recommended] [already installed]` and cached-archive warning; model marker and ledger SHA-256s and mtimes unchanged (`0acf50fb...`/`1798024429`, `1d43b286...`/`1798024431`); download cache still 2 files; final `info --json` reports installed/managed. |

## Observations / bugs

- No functional bugs found in piper model provisioning, trust gating, ledger/marker, layout, seeding, synthesis, dry-run or reinstall.
- `--dry-run` touches catalog cache and `state/voicego/mutation.lock`; harmless metadata but not literally zero-write. Tests only assert no model/download/plugin/config artifacts.
- `plugin list` emits a permissions warning only because the isolated test tree's ancestor `/tmp/user/1000/voicego-test` is mode 0770; daemon discovery worked via explicit `[engines].plugin_dir` in a safe path.
- Test-daemon gotchas: piper needs its `lib/` alongside the binary in the safe libexec; go-plugin's socket exceeds the UNIX `sun_path` limit when `XDG_RUNTIME_DIR` is long, so use a short runtime path (e.g. `/tmp/user/1000/voicego-test/pe-rt`).
- `plugin remove` (no `--purge`) left an empty `$XDG_DATA_HOME/voicego/plugins/piper` directory; reinstall repopulated it (cosmetic).

## Cleanup and artifacts

- Temporary signing key directory removed; safe runtime libexec removed; test daemon and piper plugin processes gone; production `voicegod`/audio stack untouched.
- Artifacts kept under `/tmp/user/1000/voicego-test/piper-e2e-20261223/` (`install.out`, `info.json`, `plugin-check.json`, `speak.out`, `dryrun2-*`, `harness-start2.out`); daemon log at `/www/voicego/build/piper-e2e/logs/voicegod.log`.
- `/gate` was not run: this brief made no source changes; `make gate` is known to fail on this host for native-header real-backend compiles.
