# Classic espeak extracted to an optional out-of-core plugin (v2.6.1)

- **Date:** 2026-12-22
- **Author:** go-engineer
- **Status:** implemented (uncommitted)
- **Scope:** classic espeak (`espeak`, `voicego-engine-espeak`, `espeak_real`)
  moved out of the core release into an optional per-user plugin, following the
  v2.6.0 RHVoice/piper extraction (commit `c321248`). `espeak-ng` remains the
  bundled/default core engine. `voicegod` still links no TTS library.

## Implementation

### New optional bundle + per-user installer

- `cmd/voicego-engine-espeak/build_bundle.py` — manifest schema 1 bundle builder:
  builds `-tags espeak_real`, records `libraries: ["libespeak.so.1"]`,
  `tags: ["espeak_real"]`, `data_path_default: "/usr/lib/<multiarch>"`,
  `espeak_include`/`espeak_lib` build metadata, atomic publish, modes
  0644/0755, no symlinks; `--espeak-root/--include-dir/--lib-dir/--license`
  overrides; default out `build/espeak-bundle`, `--force` to replace.
- `cmd/voicego-engine-espeak/install-linux.sh` — per-user XDG installer
  (adapted from RHVoice/piper): verifies bundle manifest, ldd preflight for
  `libespeak.so.1` (unset `LD_LIBRARY_PATH`), generates
  `~/.config/voicego/engines/espeak.toml` from `configs/engines/espeak.toml`
  (with resolved parent-of-`espeak-data` `voice_data_path`), appends an enabled
  stanza to the user `voicego.toml` with backup and rollback, validates via
  `voicegod -lint` and `voicego-plugin check`; never starts/stops services;
  `--dry-run`, `--build-only`, `--from-config`, `--data-path`,
  `--default-voice`, `--default-language`.
- `cmd/voicego-engine-espeak/install_contract_test.sh` — 15-case scratch-XDG
  contract suite (bundle verification matrix, runtime/data diagnostics,
  fresh/append/idempotent install, invalid-config/conflict refusal, lint and
  plugin-check rollback, dry-run, source-build install, custom XDG, symlink
  root config).
- `cmd/voicego-engine-espeak/espeak-LICENSE.txt` — bundled license/copyright.

### Core release / build / packaging

- `Makefile`: `REAL_TAGS` drops `espeak_real`; removed
  `engine-espeak`, `engine-espeak-real`, `install-engine-espeak`; `install`
  now installs `voicegod` + core `espeak-ng` only; added `espeak-bundle` and
  `espeak-install-test` (outside `gate`); `clean` and gate prerequisite notes
  updated. `real-prereq-tests` still includes the opt-in in-tree classic probe.
- `configs/release/engines/espeak.toml` moved to
  `packaging/testdata/legacy-core/engines/espeak.toml` (SHA-256 unchanged:
  `bf4632ec…4c64`); `configs/release/voicego.toml`,
  `configs/voicego.toml.example`, `configs/engines/espeak.toml`,
  `configs/engines/espeak-ng.toml`, `cmd/voicego-engine-espeak/espeak.example.toml`
  and `scripts/test-daemon-aloop.toml.example` now describe only `espeak-ng`
  as core and classic espeak as optional out-of-core.
- Release/linkage scripts: `scripts/build_release.sh`,
  `scripts/release_check.sh`, `scripts/build_verify_ldd.sh`,
  `scripts/verify_ldd.sh`, `scripts/run_ctest.sh`,
  `scripts/check_native_prereqs.sh` (default core targets
  `sinks pipewire espeak-ng`; `espeak` probed only when named),
  `scripts/composition_verify.sh` (core requires `voicegod` + `espeak-ng`,
  optional plugins scanned only if installed), `scripts/start_test_daemon.sh`
  (default `--engines espeak-ng`), `scripts/README.md`.
- Packaging: `packaging/build_packages.sh`, `packaging/install.sh` (legacy
  cleanup removes old `voicego-engine-espeak` and byte-identical
  `/etc/voicego/engines/espeak.toml`), `packaging/install_cleanup_test.sh`,
  `packaging/deb/DEBIAN/control.in` (Recommends drops
  `libespeak1, espeak-data`), `packaging/arch/PKGBUILD.in`,
  `packaging/arch/aur/voicego-bin/PKGBUILD` + `.install`,
  `packaging/arch/voicego.install`, `packaging/arch/build_arch_pkg.sh`,
  `packaging/README.md`, `packaging/arch/README.md`.
- CI: `.github/workflows/ci.yml` and `.github/workflows/release.yml` drop
  `libespeak-dev`; release builds/stages/packages only the core `espeak-ng`
  engine. **No new CI or release job builds an optional classic espeak bundle**
  — same precedent as the v2.6.0 extraction (no optional RHVoice/piper CI or
  release jobs), left for a later decision if prebuilt optional bundles are
  wanted.
- Go tests: `internal/config/load_test.go` (shipped example = one core engine;
  classic/rhvoice/piper appended synthetically), `internal/config/validate_test.go`,
  `cmd/voicegod/integration_symbol_isolation_test.go` comments updated.
- Docs: `README.md`, `CHANGELOG.md` (`v2.6.1` entry), `docs/INSTALL.md`
  (new "Classic espeak (optional)" subsection in §5),
  `docs/DEPLOYMENT.md`, `docs/ENGINES.md`, `docs/CONFIG.md`,
  `docs/MIGRATION.md`, `docs/LISTENING.md`, `docs/SPEC_V2.md`,
  `docs/ARCHITECTURE_V2.md`, `contrib/systemd/README.md`.

## Verification

Toolchain: Go 1.26.12 (`GOTOOLCHAIN=local`), `GOMAXPROCS=6`; tests run with
`umask 0022` and isolated XDG dirs under `build/tmp/` where needed.

- `gofmt -l cmd internal pkg plugins` — clean; `go vet ./...` — exit 0
  (`build/tmp/espeak-vet.log`).
- `go test ./...` — all packages pass except `internal/plugin` under host
  `umask 0007` without XDG isolation (other lane's discovery-hardening tests);
  rerun of `internal/plugin` with `umask 0022` + isolated XDG — `ok`.
- `python3 cmd/voicego-engine-espeak/build_bundle.py --out build/tmp/espeak-bundle-check --force`
  (`make espeak-bundle ESPEAK_OUT=…`) — exit 0
  (`build/tmp/espeak-bundle.log`); manifest schema 1, engine `espeak`, files
  `voicego-engine-espeak` (0755), `espeak.example.toml` (0644),
  `espeak-LICENSE.txt` (0644) with SHA-256; `readelf -d` shows only
  `NEEDED libespeak.so.1` + `libc.so.6`.
- `make espeak-install-test` (and direct `install_contract_test.sh`) — `15
  tests, 0 failed` (`build/tmp/espeak-install-test.log`,
  `build/tmp/espeak-contract2.log`), includes an actual source-build install.
- `packaging/install_cleanup_test.sh` — passed (segmented legacy classic
  espeak/RHVoice/piper cleanup; per-user plugin markers preserved).
- `scripts/check_native_prereqs.sh` default and explicit `espeak` — exit 0.
- `bash -n` on all shell scripts and PKGBUILDs; YAML parse of both workflows;
  TOML parse of all changed configs/templates (`espeak-ng` only in shipped
  configs).
- `make gate` — exit 0 (`build/tmp/espeak-gate.log`, 2026-12-22 02:39–02:41
  +03:00): fmt-check, build, test (shuffle), vet, plugin-contract, ctest
  (3 suites), real-headless (alsa/jack2/pipewire, 3 suites),
  `check_systemd_units`, clean test tmp, real-backend builds + `verify-ldd`
  (core `voicegod` + `voicego-engine-espeak-ng` only, whole-tree REAL_TAGS
  build).
- `make race` — exit 0 (`build/tmp/espeak-race.log`, 02:41–02:43): all race
  packages pass, including `internal/plugin`, `internal/server`,
  `cmd/voicegod`, `pkg/sdk/engine/enginetest`, `plugins/output/jack2`.
- Gate run used `umask 0022`, isolated XDG, and short dot-prefixed scratch
  roots (`TEST_TMP_ROOT=build/.t`, `TMPDIR=build/.tmp`) — `/www/voicego/build/.t`
  keeps the longest test socket path at 105 bytes and is ignored by
  `go ./...` scanning. Earlier attempts are preserved alongside:
  `build/tmp/espeak-gate-fail1.log` (root `build/.esrt` made
  `TestSpeechdPython_ConformanceNotificationsAndOrdering` socket 108 bytes,
  `bind: invalid argument`), `build/tmp/espeak-gate-fail2.log`
  (`TestCheckBinaryContextFailureCollector` stderr-capture flake in the
  concurrently edited `pkg/sdk/engine/enginetest`; passed standalone
  `build/tmp/espeak-pc1.log` and in the final gate),
  `build/tmp/espeak-gate-fail3.log` (`TestLint_OutputModuleAutoAccepted`
  raced a concurrent `internal/lint` refactor mid-edit, fixed by that lane at
  02:36:57 before the passing run).

## Risks / open questions

- Optional classic espeak real build is not exercised by `gate`/CI; it is
  covered locally by `make espeak-bundle` and `make espeak-install-test`
  (and opt-in `real-prereq-tests`), matching RHVoice/piper.
- Existing user configs that still contain an enabled classic espeak stanza
  after upgrading from an older release will warn-exclude the missing plugin
  until the user runs the per-user installer (install.sh cleans legacy core
  files but does not rewrite arbitrary user configs).
- `build/tmp` scratch directories from a concurrent agent's `go test` break
  `go build ./...`/`go test ./...` (`use of internal package
  internal/runtime/sys not allowed`). Passing a dot-prefixed short
  `TEST_TMP_ROOT` (e.g. `/www/voicego/build/.t`) avoids the scan and the
  UNIX-socket path limit; run gate/race in a quiet window to avoid flakes from
  concurrently edited packages.
- `scripts/composition_verify.sh` was updated for core + optional installed
  plugins, but its core marker probes were not run against a fresh release
  stage binary in this task (no stage build; no classic/RHVoice/piper binaries
  assumed).
