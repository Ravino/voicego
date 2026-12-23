# Reviewer findings — plugin UX / model assets / OUTPUT_MODULE (2026-12-23)

Scope: uncommitted worktree at HEAD `364e2aa`, plan `docs/reports/2026-12-23-architect-plugin-ux-plan.md`.
No source edits. Targeted test run (isolated XDG/HOME under `/tmp/user/1000`):
`go test ./internal/pluginmgr -run 'TestExtractModelArchiveCapsAndBomb|TestViewsInstalledStateParity' -count=1` → `ok` (0.023s).
Analysis and line references are from static review of the worktree.

## MUST-FIX

### M1. Clean-home piper install cannot succeed: shipped `default_voice` conflicts with curated recommended model and conformance uses the raw template
- `cmd/voicego-engine-piper/piper.example.toml:72` ships active `default_voice = "en_US-amy-low"`.
- Curated catalog (`scripts/plugin_catalog_metadata.py:59-88`) marks only `ru_RU-irina-medium` as recommended; default selection installs only recommended models (`internal/pluginmgr/model_install.go:607-613`).
- Piper init validates `default_voice` against the scanned catalogue and exits with `ErrPiperInit` before handshake: `cmd/voicego-engine-piper/engine.go:214-218`, `cmd/voicego-engine-piper/main.go:155-159`.
- Conformance always receives the unmodified shipped template (`internal/pluginmgr/install.go:635-638`, invoked at `install.go:718`), so on a clean home template `models_path=""` resolves the default directory (containing only `ru_RU-irina-medium`) while `default_voice` asks for `en_US-amy-low` → conformance failure (exit 4).
- With `--no-check`, config seeding injects `models_path` but leaves `default_voice = "en_US-amy-low"` (`install.go:627-634`); the installed daemon engine still fails init with the same mismatch.
- Also `conformanceConfig := template` ignores existing custom config `models_path` for model-context installs (`install.go:638-646`): installing with a custom models path where models already exist can fail conformance because the template probes default candidate dirs instead (or `--no-models` with a valid custom config fails).
- Failure scenario: plan's headline acceptance metric "clean-home `voicego plugin install piper --yes` yields active piper with >=1 voice, zero manual file placement" fails. Tests miss it because the fixture template (`cmd/voicego/plugin_models_test.go:91`, `internal/pluginmgr/model_install_test.go` fixture) omits `default_voice` and uses a fake engine.

### M2. Extraction bomb caps bypassed by directory entries / PAX headers
- `internal/pluginmgr/model_assets_extract.go:231-255`: `tar.TypeDir` entries append to `entries`/`seenAll` (and extraction creates them at `model_assets_extract.go:492-503`) without incrementing `files` or `total` and with no cap on directory count. `entries`, `seenAll`, `neededDirs` are unbounded maps/slices (`model_assets_extract.go:140-160`); the archive is walked twice (`403+`, `492+`), and each directory becomes a real directory inside the staging tree.
- No global decompressed-byte cap: only regular-file `hdr.Size` bodies count toward `total` (cap 2 GiB). Directory entry headers and PAX extended headers handled inside `tar.Reader` are not counted; a small compressed archive with millions of valid <=1024-byte unique directory names (or huge PAX metadata) passes `MaxFiles`/`MaxTotal` checks, causes unbounded memory/CPU, and materializes millions of directories/inodes on disk (and `MkdirAll`/extract failure can leave large staging residue).
- Tests `internal/pluginmgr/model_assets_extract_test.go:451-531` cover per-file cap, lowered caps, file-count cap, compressed cap and zero-file regular-file bomb, but not directory flood or PAX flood. Plan explicitly mandates bomb safety and adversarial extraction tests.
- Related edge: `requirements.go:125-146` `stagedModelWithin` marks `model_dir` satisfied whenever any staged target is inside/equal the configured path, without verifying the configured path is a directory (even if Stat failed or path is a regular file).

## SHOULD-FIX

### S1. Catalog metadata still documents/encodes no auto-download
- `scripts/plugin_catalog_metadata.py:396-409` has `auto_download: False` and "models are never downloaded automatically, so install VITS bundles manually", contradicting Phase 1 automatic provisioning. Consumers/generated manifests may expose this inconsistent flag/note.

### S2. Trust/consent gates count already-installed selections
- `internal/pluginmgr/install.go:669-676`: `len(modelSelections) > 0` includes selections where `already=true, needs=false`, so an unsigned-catalog reinstall/offline reinstall with nothing to download still fails with "refusing to download models from an unsigned catalog" (exit 2), and non-TTY reinstall without `--yes` demands consent although no download occurs. Plan wording expects consent/trust when models are selected; gate should likely check `needs` (or document/align messages). Also `--no-models` cannot be combined with existing `--model` even if model is already installed? (flag conflict expected).

### S3. `infoModels` hides ledger entries and mislabels missing managed dirs
- `internal/pluginmgr/model_install.go:1181,1188`: `seen[model.ID]=true` is set even when `modelsPath == ""` or `ModelInstallTarget`/inspect failed or the ledger's stored Path differs from the current target. The later ledger loop skips any entry whose `ModelID` was seen, so after changing `models_path` in config `voicego plugin info` omits the still-existing managed copy at the old path and reports "available" at the new destination.
- Ledger-only entry whose directory is missing yields zero `modelDirState` → `modelDirStateStatus` returns "available" (`model_install.go:1199`), not an installed/missing/broken state, hiding lost model data.

## NOTE

- `internal/pluginmgr/model_install.go:1188` ledger entry with `Path` mismatch vs target also skipped; consider keying by (modelID, path).
- Transactions: journal is written after staging (`install.go:816`); a crash during staging leaves `.voicego-model-*` dirs and newly created model root dirs without journal recovery (no user data loss, only residue). Rollback deletes staging dirs after only a real-dir check, not marker/tree verification (`recovery.go:462-477`); a user-replaced temp dir could be removed.
- Poisoned download cache: `verifyModelCacheEntry` returns validation error (exit 3) both online and offline; tests treat this as intentional, but users must delete the cache manually even when network is available. Worth documenting in user docs/error message if not already.
- `printOperation` recommended+state emits adjacent `[recommended] [installed]` (cosmetic).
- Phase 1b features (`plugin model list|install|remove`, `update --check` model reporting, `--refresh-models`, `remove --purge`) are absent; plan labels them Phase 1b, so expected for this slice, not a regression.
- Parity (`views.go`, CLI) is consistent for tested managed/unmanaged/root-config/broken-ledger states. Tests do not cover pending-journal or list text for `--available`, nor `SET OUTPUT_MODULE default` edge cases beyond existing tests (reviewed earlier: alias semantics appear coherent).
- Trust/archive path validation otherwise solid: signature gating cannot be bypassed by `--allow-unsigned` (`catalog.go:458-485`, `model_assets.go` ModelTrust), cache rehash/size and exact download hash enforced, local file `O_NOFOLLOW`, symlink/hardlink/device/FIFO rejected, trailing padding/compressed data rejected, path traversal/duplicate/parent checks present.

## Verdict
Blocked on M1 (violates stated clean-home acceptance metric and breaks piper install/start) and M2 (bomb-safety requirement bypassed). S1-S3 should be fixed before merge.
