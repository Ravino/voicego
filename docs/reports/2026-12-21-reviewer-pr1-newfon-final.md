# Adversarial review — PR #1 Newfon optional engine (v2.5.0), final

- **Date:** 2026-12-21
- **Worktree:** `/www/voicego/build/pr1-fix` (branch `feat/newfon-engine`, base `main` at `de14872`, HEAD `54b7ad4`, working tree containing the PR #1 fixes)
- **Scope:** every uncommitted change vs `main` (`git diff` + untracked files), including `cmd/voicego-engine-newfon/*`, `patches/`, `build.py`, `install-linux.sh`, `scripts/newfon_ci.sh`, `scripts/plugin_contract_check.sh`, `Makefile`, `.github/workflows/ci.yml`, `docs/adr/0015-newfon-optional-engine.md`, `docs/decisions.md`, `CHANGELOG.md`, docs, and tests.
- **Method:** read the architect fix plan (`docs/reports/2026-12-21-architect-pr1-newfon-fix-plan.md`), perf report (`docs/reports/2026-12-21-perf-newfon-resampler.md`), all relevant code/tests; ran read-only checks listed below; did not edit source, start daemons or touch audio. Only this report file was written.

## Verdict

**Fix must-fix before merge/release.** Almost all prior findings are genuinely fixed and backed by strong local evidence (stub + native race tests, resampler measurements, text parity fixture, 36 builder tests, 17 installer contract tests, local full CI lane logs, linkage/dependency invariants). One real bounded-shutdown defect remains in the native Rulex close path (`rulex.go:501-545`), plus several should-fix/nit gaps in lifecycle documentation, C-harness integrity, parity edge handling and bundle/installer validation.

Confidence: **medium-high** on code behavior and fixes; impact of the must-fix is conditional on a slow/wedged Rulex C call, which is exactly the case the executor's bounded stop exists for.

## MUST-FIX

### M1. `rulexDictionary.doClose` blocks synchronously on `exec.Submit(context.Background(), ...)` before `StopContext(ctx)`, so `Close(ctx)`/`Shutdown(ctx)` ignores the caller deadline

- **Where:** `cmd/voicego-engine-newfon/rulex.go:501-545`, especially line 514 (`exec.Submit(context.Background(), ...)`) and line 526 (`exec.StopContext(ctx)`); related claims at `rulex.go:478-482`, `rulex.go:527-530`, `rulex.go:386-387`, and `docs/adr/0015-newfon-optional-engine.md:30,66`.
- **Behavior:** `Close(ctx)` calls `doClose(ctx)` under `d.mu.Lock()`. `doClose` calls `exec.Submit(context.Background(), closeFn)`, which blocks until `closeFn` actually returns on the pinned executor goroutine (`pkg/sdk/engine/cgo_executor.go:375-386,390-460`). Only after that does it call `exec.StopContext(ctx)`. If an earlier C call on the executor is slow or wedged, the synchronous `Submit` never returns, `StopContext(ctx)` is never reached, its deadline/abandon/error machinery is unreachable, and the write lock remains held. The comment at `rulex.go:527-530` ("the C close ... has already completed or is queued ahead of process exit") is not reachable in this case: the caller is still parked inside `Submit`.
- **Concrete failure scenario:** Native build with `use_rulex = true`. A synthesis performs a dictionary lookup (or several concurrent direct lookups). The request is canceled or shutdown starts; `lookup`'s `SubmitValue` returns `ctx.Err()` promptly (documented in `cgo_executor.go:20-24`) and releases its `RLock` (`rulex.go:403`), even though the queued/running C `rulexdb_search` is still on the executor thread. `newfon.Shutdown` waits only for `inFlight` (`engine.go:296-302`), then calls `backend.shutdown(ctx)` -> `rulex.Close(ctx)` -> `doClose`. `doClose` blocks inside `exec.Submit(Background, close)` while the earlier C search occupies/queues ahead of the worker. The 3 s host Shutdown RPC deadline (`docs/PLUGIN_CONTRACT.md:447-453`, `docs/CONFIG.md:819-839`) expires; `Shutdown` never returns, the intended bounded-stop error/log (`rulex.go:526-536`) is never produced, and the host must SIGKILL the plugin. The daemon survives because the host bounds/kills plugins, but the engine's own `Shutdown(ctx)` and ADR claim ("bounds executor stop with the caller context", ADR-0015:66) are violated, and `Close(ctx)` cannot be used as a bounded graceful-close API.
- **Related inaccuracy:** ADR-0015:66 and `rulex.go:386-387` say searches hold `RLock` across a queued/running executor call so `Close` cannot free the DB/locale. After context cancellation `lookup` returns and drops `RLock` while its C closure may still run. Memory safety currently survives only because the later C close is submitted through the same serialized executor and therefore executes after the earlier closure; the documented locking guarantee itself is not true.
- **Regression-test gap:** `rulex_integrity_test.go` covers canceled lookups, corrupt DBs/locale and zero-value races, but has no wedged/slow C-call test; `engine_test.go` `TestShutdownTimeout` covers only an in-flight synthesis wait and asserts shutdown is not called. Nothing exercises `Close(ctx)` with a blocked executor.
- **Fix direction:** do not block synchronously on a `Background` submit inside `doClose`; submit/queue the C close in a way that preserves ordering before executor stop while waiting in a cancel-aware way (or integrate close with a bounded drain), always transition to `rulexClosed` and return/log by the caller's deadline, and update the ADR/comment about `RLock` and close ordering. Add a regression test with an injected/synthetic slow or stuck C call proving `Close(ctx)`/`Shutdown(ctx)` returns by its deadline and reports the timeout.

## SHOULD-FIX

### S1. `engine.Shutdown` timeout permanently caches the timeout and skips `backend.shutdown`, even if in-flight work finishes later

- **Where:** `cmd/voicego-engine-newfon/engine.go:281-310` (`select` at 301-306; no call to `e.getBackend().shutdown(ctx)` on the timeout branch). `TestShutdownTimeout` in `engine_test.go` codifies "first and second Shutdown return cached DeadlineExceeded and backend shutdown never called even after in-flight released".
- **Scenario:** A first `Shutdown` is called with an already-short/canceled context while a synthesis is active; it returns `newfon shutdown: context deadline exceeded`. When the synthesis later exits, a second `Shutdown` with a fresh context still returns the cached error and never releases the Rulex executor/LMDB reader; only process exit (host kill) does. This is mitigated by host lifecycle but contradicts the ADR §2.1 wording ("waits bounded by context and then shuts the backend once"). Either implement late backend shutdown/deferred cleanup, or explicitly document and test the intended "first call is final, resources released only at process exit" semantics in ADR-0015/CHANGELOG.

### S2. Strict KOI8-R key encoding diverges from upstream `errors="ignore"`

- **Where:** `cmd/voicego-engine-newfon/rulex.go:357-383` (strict `charmap.KOI8R.NewEncoder().String(word)` at 364-369); upstream pinned `src/synthDrivers/newfon/__init__.py` lines 320-326 uses `word.lower().encode("koi8-r", errors="ignore")`.
- **Scenario:** With a user `[characters]` replacement containing a rune not in KOI8-R (config accepts arbitrary replacement text), the whole word key fails `encodeRulexKey`; `nativeBackend.lookup` swallows `errRulexInvalidKey` and returns the original word, whereas upstream drops the unencodable rune and may still find a pronunciation for the remaining key. Default character mappings are unaffected. If strict rejection is a deliberate hardening divergence, document it alongside the NUL safety exception and pin a test; otherwise match upstream's ignore-at-encode behavior while still enforcing empty/size/NUL bounds.

### S3. C sanitizer harness can silently test stale/unverified sources and omits two patched C units

- **Where:** `cmd/voicego-engine-newfon/rulex_ctest.sh:177-180` (uses existing `${REPO}/build/rulex-stage` and `build/lmdb-stage` with no `is_patched` or revision check), `:153-162` (an already patched `RULEX_SRC` skips LMDB revision/staging checks), `:195-204` (compiles only `lexdb.c`, `coder.c`, `mdb.c`, `midl.c`; not patched `lexholder.c` / `rulex.c`), `:209` (`ASAN_OPTIONS=detect_leaks=0`), and `testdata/rulex_bounds_test.c:446` (`system("rm -rf")` for its temp dir).
- **Evidence:** Local run used the stale-stage fallback and passed ("rulex bounds tests passed"), so this run did not independently re-verify a fresh pinned clone or the new `rulex.c`/`lexholder.c` patch hunks. `lexholder` `detect_implicit` still has no recursion depth cap (pinned `prefix.rules` all shrink the matched string, so no loop with pinned data; crafted equal-length replacements could recurse; `lexholder -c` is not used by build/runtime). `rulex.c` getline/tokenization and `detect_implicit` bounds logic were reviewed and apply cleanly to the pinned upstream tree (`git apply --check` OK), but are not covered by the C harness.
- **Fix:** validate `is_patched` and base identity for stage fallback, record/require pinned revisions for all C sources, compile/test `lexholder.c` and `rulex.c` (or add focused tests for their patched functions), consider a recursion cap/size guard, and avoid shelling out in test cleanup.

### S4. Text parity test silently skips if the fixture disappears

- **Where:** `cmd/voicego-engine-newfon/text_parity_test.go:58-63` (`t.Skipf("TODO: missing text parity fixture ...")`).
- **Scenario:** Deleting/renaming `testdata/text_parity.json` makes parity coverage disappear with a passing suite. The fixture is present now, and `gen_text_parity.py --check` matched pinned upstream (93 cases); make a missing fixture a hard failure (or gate the skip behind an explicit opt-in env var as with other native tests).

### S5. Bundle builder validation/linkage and reproducibility gaps

- **Where:** `cmd/voicego-engine-newfon/build.py:1533-1611` checks only `voicego-engine-newfon` and `librulexdb-newfon.so.2`; optional `lexholder-ru` (`--keep-tools`) is not covered by the linkage/allow-list check. `examples` are copied from the live worktree at `build.py:1818-1819` rather than from the pinned/tracked tree, so a dirty worktree can change the bundled example (manifest hashes make it self-consistent, but it undermines reproducibility/source-pin claims). `validate_bundle` (`build.py:1678-1793`) validates file hashes/modes but not that manifest metadata (`plugin_version`, pins, patch hashes, locale metadata) matches the actual artifacts/build; there is no signature/authentication beyond SHA-256. `clone_pinned` (`build.py:565-618`) relies on hardcoded revision constants without validating 40-hex format. `build_test.py` has 36 useful offline tests but no full clone/linkage/full-build regression test.
- **Fix:** extend `_check_bundle_linkage` to optional bundled executables, copy the example from the tracked archive/staged tree, cross-check manifest metadata during validation (or clearly scope manifest trust), and add targeted builder tests for malformed pins/optional tools.

### S6. Installer edge cases and validation asymmetry

- **Where:** `cmd/voicego-engine-newfon/install-linux.sh:219-231` rejects `/` but accepts `//`: `XDG_CONFIG_HOME=//` passes `val != /`, strips one slash, and yields `config_root=/voicego` instead of warning/fallback. `verify_bundle` (`:278-472`) does not enforce `schema_version`, exact `manifest.json` mode 0644 (only rejects group/world-writable at 457-459), or nonempty license files, while `build.py validate_bundle` does enforce schema/mode. `verify_installed` (`:1621-1726`) does not verify the root-config stanza or gorca result; `install_contract_test.sh` (17 tests) lacks rollback-failure injection, `//` XDG, symlink-replacement and direct `--no-rulex` edge cases; the real-binary install matrix was only exercised in the CI lane log.
- **Fix:** normalize/reject all-slash XDG values before the root check, align installer manifest validation with `build.py` (schema/mode/license), and add those negative tests.

## NITS

- `resample.go:283-304`: `flush` sets `flushed=true` before emitting; if the sink errors mid-tail, a retry is a no-op (engine aborts the request, so no wrong PCM is emitted). `resample.go:182-185` clamp is dead for valid `fracNum`/`outRate` (phaseRow already `< resamplePhases`); harmless.
- `stream.go:75,94`: passing the bound method value `s.emit` accounts for the documented 1 small allocation per block in `pcmStream`; perf report already notes it and steady-state is bounded.
- `patches/rulex-bounds.patch` `detect_implicit`: no explicit recursion-depth cap (see S3); C test uses `system("rm -rf")`.
- `build.py:565-618`: 40-hex pin validation is implicit in hardcoded constants; explicit validation is cheap.
- Repo hygiene: `.git/info/exclude`/`.gitignore` correctly leave `.claude/`, `.envrc`, `build/` untracked, and `git ls-files` has no `.claude`/`.envrc`/`build`/`__pycache__`/`.pyc`; however `.gitignore` lacks `__pycache__/`/`*.pyc`, and an ignored ~20 MB root `voicego-engine-newfon.test` binary is left in the worktree (`git status --ignored`). No junk is tracked or untracked in `git status`.
- `docs/adr/0015-newfon-optional-engine.md:66` and `rulex.go:478-482,527-530` comments should be corrected with M1.

## Prior findings verification

| Prior finding | Status | Evidence |
|---|---|---|
| Fake `sample_rate` without resampling | **Fixed** | `resample.go` streaming windowed-sinc + identity path; `stream.go` emits configured rate S16LE mono; config range 8000..96000; `sample_rate_contract_test.go`, `resample_test.go`, engine tests; perf report metrics. |
| Unsafe/broken installer | **Fixed** (nits S6) | Per-user XDG, root refusal (`install-linux.sh:952`), append-only TOML merge/lint, backup/rollback manifest, staging/atomic install; 17 contract tests + CI installer e2e logs. |
| Rulex shutdown race/corrupt DB/locale crash | **Mostly fixed**; bounded close defect remains | State machine/RWMutex/`sync.Once`, locale tiering/fallback, corrupt DB matrix, concurrent open/close race tests, tracked bounds patch applies cleanly; M1 remains. |
| Text preprocessing parity | **Fixed** (edge S2) | 93-case pinned `textdata` fixture passes; SSML stripping/spelling/NUL tests; `gen_text_parity.py --check` matched pinned upstream. |
| `build.py` pins/reproducibility | **Fixed** (gaps S5) | Pin/submodule verification, clean-tree checks, archive-only staging, tracked patch SHA, atomic work/output, env/SOURCE_DATE_EPOCH, bundle manifest and linkage checks; 36 unit tests pass. |
| CI/Makefile optional lane | **Fixed**; not yet run on GitHub | `newfon-native` job + Make targets stay outside `make gate`; local `build/newfon-ci-run.log` all checks passed; shellcheck skipped locally; fresh-clone path not exercised locally (S3). |
| SSML nits | **Fixed** | `SupportsSsml:false`, public `voicego/pkg/api/ssml.Strip` for direct callers, parity tests; no local XML parser. |
| Plugin contract conformance | **Fixed** | `voicego-plugin check` passes for stub in gate/plugin-contract and bundled/negative in CI logs ("OK ... v1.3 conformance checks"). |
| `voicegod` links no TTS library / no Newfon dependency | **Verified** | `go list -deps ./cmd/voicegod` contains no newfon package; `build/voicegod-linkage.log` shows libc only; `build/newfon-ci-logs/go-list-invariant.log` passed; gate `verify-ldd` itself was prerequisite-limited (missing espeak/RHVoice dev headers), no linkage violation. |
| Stub vs native build tags | **Fixed** | `backend_stub.go` `!linux || !newfon || !cgo`; `native.go`/`rulex.go` `linux && newfon && cgo`; native race tests passed 104.866 s in CI logs, stub tests pass. |
| Ignored local-only files not added | **Verified** | `git status`/`git ls-files` show no `.claude`, `.envrc`, `build/`, `__pycache__`, `.pyc`; ignored local test binary noted in nits. |

## Commands and measured evidence

All source/log mtimes: latest source edit 19:57:11; CI/gate logs 20:11:37-20:16:37 (postdate edits).

- `bash -n` on newfon shell scripts: OK. `py_compile`/AST parse of `build.py`: OK.
- `PYTHONDONTWRITEBYTECODE=1 python3 -B cmd/voicego-engine-newfon/build_test.py`: **36/36 passed** in 1.265 s; no bytecode written.
- `python3 -B cmd/voicego-engine-newfon/testdata/gen_text_parity.py --check --newfon /www/voicego/build/pr1-upstream/newfon`: **ok, 93 cases match pinned upstream**.
- `git -C /www/voicego/build/pr1-upstream/newfon apply --check .../patches/rulex-bounds.patch`: `PATCH_APPLIES_OK` (pinned upstream clean; Newfon_core/lmdb/rulex submodule heads pinned).
- Go 1.27.4 via `source /www/voicego/build/review-gate-env.sh`: `gofmt` clean, `git diff --check` clean; `go vet ./cmd/voicego-engine-newfon` OK; `go test -count=1 ./cmd/voicego-engine-newfon` **ok 6.262 s** (stub); `go list -deps ./cmd/voicegod` has no newfon.
- Existing run logs (inspected, generated after latest edits):
  - `build/newfon-ci-run.log`: ends `newfon-ci: all checks passed`.
  - `build/newfon-ci-logs/native-build.log`: native and race tests pass (104.866 s; only stub-contract tests skipped).
  - `build/newfon-ci-logs/rulex-ctest.log`: `rulex bounds tests passed` (local stale-stage fallback; see S3).
  - `build/newfon-ci-logs/bundle-linkage.log`: plugin `DT_NEEDED` only `librulexdb-newfon.so.2`, `libm`, `libc`, resolves inside bundle.
  - `build/newfon-ci-logs/plugin-check-bundled.log` / `plugin-check-negative.log`: OK v1.3.
  - `build/newfon-ci-logs/install-contract.log` / `install-e2e.log` / `installed-plugin-check.log`: pass; `shellcheck.log`: `SKIP: shellcheck not found on PATH` (CI sets `NEWFON_CI_REQUIRE_SHELLCHECK=1`).
  - `build/gate-final.log`: stub tests, vet, plugin-contract pass; ctest espeak skipped missing header; real-headless 3/3 pass; `verify-ldd` PREREQUISITE-LIMITED exit 3 (espeak/RHVoice dev headers absent), no linkage violation; voicegod no TTS libs.
- Perf report (`docs/reports/2026-12-21-perf-newfon-resampler.md`): passband ripple 0.000 dB; worst SNR 90.5 dB; downsample alias -94.0 dB; upsample image -99.7 dB; CPU 0.499% @48k, 0.993% @96k; resampler first-chunk compute p99 <=0.203 ms; 0 steady-state resampler allocs/block (pcmStream 1 small alloc/block).

## Residual risks / unverified

- **M1** is not exercised by any existing test (no stuck C call injection); the fix and regression test are still required.
- Native end-to-end first-chunk latency on real hardware is unmeasured (ADR-0015 §4 notes this); only resampler compute/CPU metrics exist.
- GitHub-hosted `newfon-native` lane has never run on GitHub (documented); local shellcheck was skipped; fresh-clone and source-build-only paths in CI were not rerun for this review after the latest edits (logs predate only by minutes but were not reproduced end-to-end here); `make gate` was prerequisite-limited (exit 3) due to missing native espeak/RHVoice headers.
- No live-daemon/audio/installer-real-binary tests were run in this review; installer real-bundle behavior rests on existing CI logs. Rollback failure paths, symlink replacement, malformed gorca and `//` XDG edge (S6) are untested.
- Bundle manifest is integrity-checked, not authenticated; pinned-source fetch trusts HTTPS/git revision pins. `rulex` C harness does not cover `lexholder.c`/`rulex.c` and compiled the local stage rather than a fresh clone (S3); `detect_implicit` recursion is uncapped for crafted equal-length replacement rules (low risk with pinned data).
- No source files were modified by this review; no daemons, audio devices or production paths were touched.

---

## Re-check (commit `505d6e4`, diff `54b7ad4..505d6e4`)

**Verdict: Ship — no remaining MUST-FIX.** M1 and S1–S6 are fixed or substantially
fixed; remaining items are SHOULD-FIX/nits below. Confidence: high on the code
paths and local tests, medium on unrerun native CI end-to-end.

### Prior findings status

| ID | Status | Evidence |
|---|---|---|
| **M1** Rulex Close hang | **Fixed** | `rulex.go:537-584`: `Close` now starts cleanup once (`startClose`, `593-615`), installs a `closeDone` channel, and waits only on the caller context or the 2 s `DefaultExecutorStopTimeout`; on expiry it returns a bounded error (`ErrExecutorStopTimeout` + detail) while `finishClose` (`623-663`) drains active lookups on `idle`, serializes the C close through the FIFO executor, then `StopContext`s it. The pinned OS thread and executor confinement are unchanged; `db`/`locale` stay owned by the executor until the background closure runs, so an early `Close` return does not free memory still in use by a running C lookup (the closure only starts after `active` reaches zero and the FIFO orders it after queued lookups). A wedged C op leaves the background goroutine, pinned thread, and LMDB handle alive until process exit — inherent to an uninterruptible C call. Tests: `TestRulexCloseBoundedWithWedgedLookup` (`rulex_integrity_test.go:573`) and `TestRulexCloseOrdersAfterActiveLookup` (`:696`). |
| **S1** Engine `Shutdown` cleanup | **Fixed** | `engine.go:288-327`: `shutdownStart.Do` cancels active work and launches cleanup in the background with an independent 5 s `backendShutdownTimeout` (`engine.go:24-27, 311`); `shutdownErr` is published before `close(done)` and observed by later callers. Tests `TestShutdownTimeoutCleanupRunsWhenInFlightFinishes` (`engine_test.go:1206`), `TestShutdownReturnsBackendErrorOnce` (`:1275`) cover it. |
| **S2** Rulex key encoding | **Fixed** | Lowercase then drop unencodable KOI8-R runes (matching pinned upstream), reject empty/NUL/oversize keys; comment matches `rulex.go`. |
| **S3** `rulex_ctest` validity | **Fixed (with residual)** | `rulex_ctest.sh:121-232, 319-337`: pinned SHA-256 base manifests for all six Rulex files and LMDB, git revision checks, revision-aware patch-state detection/reverse-or-apply, and hash validation of local stages; `lexholder.c`/`rulex.c` are now compiled as wrapper TUs (`:385-415`) and `bounded_strlen`, `detect_implicit`, `append_data`, recursion cap, `mkdtemp/unlink/rmdir` (no `system("rm -rf")`) are covered (`testdata/rulex_bounds_test.c`). Residual: `ASAN_OPTIONS` still defaults to `detect_leaks=0` (`rulex_ctest.sh:433`), so leaks stay invisible unless overridden. |
| **S4** Parity fixture | **Fixed** | `text_parity_test.go:66` now hard-fails on missing/invalid fixtures (revision/upstream hash/case count 93 validated). |
| **S5** `build.py` pins/manifest/lexholder/HEAD | **Fixed** | Pinned revisions + 40-hex validation; HEAD example via `git ls-tree`/`git show` (`build.py:1608-1620`); optional `lexholder-ru` linkage; `_validate_manifest_metadata` (`:1858`) cross-checks version/locale/modes; `validate_bundle` (`:2122`) validates schema/modes/hashes/symlinks/licenses; 50 unit tests pass. |
| **S6** Installer XDG/manifest | **Fixed (with residual)** | XDG path normalization/rejection (`install-linux.sh:219-252`, tested with `//`, `///`, `/.`, `/..`); `verify_bundle` (`:306`) validates schema 1, manifest mode 0644, hashes/modes/symlinks/nonempty licenses; root config merge/backup/rollback tested (17 contract tests pass). Residual test gaps: no rollback-failure injection; `verify_installed` (`:1627-1760`) does not internally check the root config stanza or `gorca` result (external tests do); `norm_rel` normalizes duplicate/trailing slashes instead of rejecting them. |

### Docs/config consistency

Checked `cmd/voicego-engine-newfon/README.md`, `docs/adr/0015-newfon-optional-engine.md`,
`CHANGELOG.md` v2.5.0, `docs/ENGINES.md`, `docs/INSTALL.md`, `newfon.example.toml`,
`config.go` and `build.py`: defaults/ranges, resampler parameters, Rulex lifecycle/
locale/encoding, installer paths/XDG/rollback, build tags/pins/CI claims and removed
legacy keys all match the code. No doc inaccuracies found.

### Remaining findings

**SHOULD-FIX**
1. `cmd/voicego-engine-newfon/patches/rulex-bounds.patch` has whitespace errors in added lines; `git diff --check main..HEAD` exits 2 (trailing whitespace/space-before-tab dozens of lines). Prior report claimed clean; fix the patch generator so repo checks stay clean.
2. Installer test gaps (S6 residual above): add rollback-failure injection (e.g. failing backup/rename) and unit-level checks in `verify_installed` for root config stanza and `gorca` output, or document why external tests suffice.
3. `.gitignore` has no `__pycache__/`/`*.pyc`; an untracked `cmd/voicego-engine-newfon/__pycache__/` exists in the worktree from Python runs. Nothing tracked/staged (`git status --porcelain` shows only `??`), but add ignore entries and clean the local dir to avoid accidental `git add -A` noise.

**NIT**
4. `rulex_ctest.sh:433`: default `detect_leaks=0` hides lexdb/LMDB leaks; consider enabling leaks for the harness or documenting the reason.
5. C harness compile emits upstream `lexholder.c:447` implicit-fallthrough warning (`-Wextra`); add a targeted `-Wno-implicit-fallthrough` or suppress locally so new warnings stand out.
6. `rulex.go:571-583`: on caller-context expiry before `StopContext` is reached, the error still joins `ErrExecutorStopTimeout`; and repeated `Close(context.Background())` calls while cleanup is wedged each wait 2 s before returning the error. Semantics are documented/safe, but could distinguish "caller canceled" from "cleanup timed out".
7. Staged-build coverage: native full bundle build/race lane and real-binary installer E2E were not rerun fresh in this re-check (existing logs inspected previously); CI `newfon-native` has still never run on GitHub.

### Re-check commands and results

- Toolchain via `source /www/voicego/build/review-gate-env.sh`; RAM 22 GB available, memory PSI 0.00 before race run.
- `gofmt -l` clean; `go vet ./cmd/voicego-engine-newfon` OK; `bash -n` on four newfon scripts OK.
- `go test -count=1 ./cmd/voicego-engine-newfon` (stub): **ok 4.060 s**.
- `go test -race -count=1 ./cmd/voicego-engine-newfon`: **ok 61.657 s**.
- `PYTHONDONTWRITEBYTECODE=1 python3 -B cmd/voicego-engine-newfon/build_test.py`: **50/50 passed** (2.206 s).
- `cmd/voicego-engine-newfon/rulex_ctest.sh` with local stage fallback and with `NEWFON_SRC=/www/voicego/build/pr1-upstream/newfon`: both **rc=0**, `rulex bounds tests passed` (only implicit-fallthrough warning).
- `cmd/voicego-engine-newfon/install_contract_test.sh`: **17 tests, 0 failed**, rc=0.
- `go list -deps ./cmd/voicegod`: **no TTS/newfon deps** (`NO_TTS_DEPS`).
- `git status --porcelain`: only `?? cmd/voicego-engine-newfon/__pycache__/`; `git ls-files` has no `.claude`, `.envrc`, `build/`, `__pycache__`, or `.pyc` entries.
- `git diff --check main..HEAD`: **fails (exit 2)** on `patches/rulex-bounds.patch` whitespace (finding 1).

No source files were modified in this re-check; only this report section was appended. No daemons, audio devices or production paths were touched.
