# Reviewer report: piper-streaming engine Phase 1 (2026-12-24)

Scope: read-only adversarial review of uncommitted `piper-streaming` work against
ADR-0020 (`docs/adr/0020-piper-streaming-plugin.md`), the Phase 0 report, and
existing Piper plugin conventions. Repository snapshot: `main` at `8c01a57`,
working tree inspected during 2026-12-24 (concurrent edits were observed; line
numbers below are from this snapshot). No source files were edited by the
reviewer; scratch artifacts are under `build/reviewer/`.

## Verdict

**NOT commit-ready** for Phase 1 core + splitter prototype as-is.

The core Go design is close to the ADR in many places (stub/real build tags,
scheduler math, cancellation plumbing, deterministic archive headers), and the
stub test suites pass. However, real synthesis is functionally broken by a
hard-coded encoder input length (`ort.go:286`), shared/core files are modified
with placeholder zero revisions, several ADR acceptance tests are missing, and
the Python packager/verifier fails open on qualification data and symlinks.

## Tests and probes run

Toolchain: project Go 1.26.12 (`GOTOOLCHAIN=local`), one build at a time under
`GOMAXPROCS=6`; host memory checked before builds.

Passing:
- Go stub build/vet/fmt, `go test ./cmd/voicego-engine-piper-streaming/...`,
  `go test -race ./cmd/voicego-engine-piper-streaming/...`.
- New stub E2E test `cmd/voicegod/integration_piper_streaming_test.go`.
- New plugin/pluginmgr stub tests (including `piper_streaming_test.go`).
- Python `scripts/test_piper_streaming_models.py`: 22 passed, 1 skipped.
- Python catalog/revision/schema/data/inputs tests.
- `bash -n scripts/build_piper_streaming_native.sh`; patch applies cleanly to
  pinned eSpeak 1.52.0 and adds the expected public symbol.
- Five canonical split model archives verify with the current
  `verify_archive(require_pass=True)` (zero errors; deterministic headers).
- Real native smoke (`native_real_test.go`) and canonical bundle loading.

Critical failing probe:
- Generated real audio with the canonical `en_US-amy-low` archive using the
  project build and real tag. Before the fix, both a short `.` text and a
  ~79-word text produced the same tiny output (4608 samples / 0.288 s), and
  cancellation emitted 2560 samples before `context canceled`.
- Root cause confirmed by applying a scratch overlay that changes only
  `ort.go:286` from `int64_t len_val = 1;` to `len_val = n_ids`. With the
  overlay, the canonical model produced 3.360 s for the short text and
  16.816 s for the long text; non-canonical bundled model produced 3.328 s /
  16.704 s. Repeated outputs differ slightly because the model config has
  stochastic duration (`noise_w=0.8`); exact-duration golden tests must force
  `noise_w=0`.
- The same overlay run with canonical files and cancellation produced one
  chunk, then `context canceled` (logged in `build/reviewer/go-review-real-*.log`).

## Must-fix

1. **Real encoder always passes sequence length 1** — `cmd/voicego-engine-piper-streaming/ort.go:286` (`int64_t len_val = 1;`), used as the `input_lengths` tensor at lines 292-300. Pipper VITS receives length 1 for every text, so long utterances synthesize only the first token/frame and return constant-duration tiny audio; every long text is truncated. Fix to `len_val = n_ids` and add a real golden decode test that asserts duration/alignment varies with input and matches expected frames.

2. **Shared files are modified despite ADR-0020's "no core edits" scope** — seven tracked files are modified:
   - `internal/pluginmgr/views.go:1652` changes production behavior (`SchemaSummary` computed from `res.ConfigSchema` instead of `mf.ConfigSchema`), an unrelated core bugfix.
   - `plugins/build-revisions.json:16-17` adds `"piper-streaming": {"1.0.0": "0000000000000000000000000000000000000000"}`.
   - `scripts/plugin_catalog_metadata.py:352` adds `PIPER_STREAMING_SOURCE_REVISION = "0000...0000"`; `scripts/plugin_build_revisions.py`, `scripts/test_plugin_build_revisions.py:37,45`, `scripts/build_plugin_catalog.py`, and `scripts/test_plugin_catalog_schema.py` also change.
   - Three untracked core integration tests were also added (`cmd/voicegod/integration_piper_streaming_test.go`, `internal/plugin/piper_streaming_integration_test.go`, `internal/pluginmgr/piper_streaming_test.go`).
   Either move these to a separately approved change with real revision pins (no all-zero placeholder), or obtain explicit scope approval; do not ship zero revisions. `plugins/upstreams.lock.json` remains unchanged and has no ONNX Runtime or derived eSpeak pin required by ADR-0020 line 83.

3. **Python `verify_bundle` fails open on qualification** — `scripts/piper_streaming_models.py:1474-1484`:
   - Accepts `qualification.status == "pass"` whenever `checks` is any truthy value; it does not require every check to pass, does not require `failed` empty, and accepts e.g. `"checks": {"roundtrip": {"pass": false}}` (empirically probed).
   - `context_frames` at lines 1465-1468 has only `<= 0` rejection (no upper bound), so `context_frames=99` passes, conflicting with Go's `<=12` check and ADR-0020's 12-frame cap.
   - Type bug at lines 1469-1473: if `context_frames_required` is a string (e.g. `"12"`), `required > context` raises an uncaught `TypeError: '>' not supported between instances of 'str' and 'int'` instead of returning validation errors.
   - `verify_bundle` uses `.is_file()`/`.is_dir()` (lines 1400-1405), which follow symlinks; a symlinked required file is accepted as present.
   Failure scenario: a malformed or malicious model archive with forged pass bit, failed roundtrip, oversized context, or string context field passes packaging/verification.

4. **Packager follows symlinks and can exfiltrate host files into the model tarball** — `scripts/piper_streaming_models.py:1533-1555` (`_tar_add_path`) uses `source.is_dir()`, `source.rglob("*")`, and `source.read_bytes()` without `lstat`/containment checks. Empirical probe: replacing `tokens.txt`, sidecar files, or files under `espeak-ng-data/` with symlinks to host paths packaged the secret contents into the archive (`HOST-SECRET-CONTENT`, `OUTSIDE-DIR-SECRET`). A symlinked `espeak-ng-data` directory/file can also escape the bundle root. Package and verify must reject symlinks (or resolve and enforce containment) everywhere, and Go's scanner must match.

5. **Python qualifier gate diverges from ADR release metrics** — `scripts/piper_streaming_models.py:895` gates `long_rtf_ok` on `total_rtf_ratio_p50 <= 1.25`, while ADR-0020 line 146 requires p95 <= 1.25x. There is also no medium-phrase set or medium first-PCM p95 reduction check (only ru/en/de short and long phrases, `PHRASES` at lines 88-116; `evaluate_criteria` at lines 851-931). Disk qualifications show several p50/p95 values and first-PCM reductions that need re-evaluation under the ADR thresholds; `ru_RU-dmitri-medium` long is 7.407 s, contradicting the comment's ">=8 s" claim at line 86. Qualification also phonemizes through `piper_tts` embedded eSpeak 1.52.0.1 (`_phonemize` ~813-840) while runtime uses direct bundled eSpeak 1.52.0; Phase 0 already documented sentence differences. This is not a release-qualification substitute.

6. **Missing ADR acceptance coverage** — no `enginetest.CheckBinary` call (only `enginetest.CheckEngine` with fake backend in `engine_test.go:767-773`); no golden deterministic whole/windowed/full-graph equivalence test; no real cancellation/backpressure test with `piper_streaming_real`; no race test for real tags; no regression test for the `..` state-leak across languages or back-to-back multilingual synthesis (only sanitizer suffix assertions); no install-contract script akin to existing Piper's `install_contract_test.sh`; no real ORT run in default `make gate`. `Makefile:34` `REAL_TAGS` does not include `piper_streaming_real`, so `make gate` never compiles the new real backend.

7. **Go model scanner does not fail closed like the ADR/package verifier** — `cmd/voicego-engine-piper-streaming/catalog.go:194-205`: only specific root names are checked for symlinks; arbitrary extra root entries and symlinks inside `espeak-ng-data/` (e.g. `en_dict`) are accepted. `loadSplitManifest` (`catalog.go:468-479`) accepts `pending` and, for `pass`, only checks that `context_probe` and `checks` are nonempty/not `"null"`, not that all checks pass or `failed` is empty. Go does enforce `context_frames <= 12` (`catalog.go:456-461`), unlike Python.

8. **ONNX Runtime pin is not enforced** — `scripts/build_piper_streaming_native.sh:167-174` makes `--ort-sha256`/`--ort-size` optional; `cmd/voicego-engine-piper-streaming/build_bundle.py:273-284` only checks file existence and has no hash/size arguments (despite help text naming ORT 1.24.4). Built bundle `lib/libonnxruntime.so` is 25,032,625 bytes (sha256 `fcee7f2777ad9feb83c7c5f76076737a678d25fc99a3d0ff0210d1132afb4c3a`), whereas the existing Piper bundle and ADR pin are 25,020,312 bytes (sha256 `5f819b54952bdd3421d6e22d8f237c722f64469c3e959422830af885207a4192`); both report 1.24.4 and `$ORIGIN` RUNPATH. Without a mandatory pin the build cannot prove the ADR artifact.

## Should-fix

- **Repeated punctuation sanitization is narrower than ADR wording** — `sanitize.go:285-310` only appends a space when the string ends with exact `".."`; longer runs (`"..."`, `"...."`) are untouched, and no test demonstrates absence of cross-language eSpeak state leaks. ADR line 61 requires collapsing repeated sentence punctuation and a real regression test.
- **eSpeak phonemizer silently accepts partial/empty clauses** — `espeak_real.go:49-89`: in the clause loop, `if (ph == NULL) break;` exits with rc 0 on NULL instead of reporting failure, so malformed text can yield fewer clauses/empty speech with no error. Also `clauseSource` interface and the `len(ids) <= 2` dead branch (`phonemizer.go:164-180`) are dead code.
- **Public API constant comment is wrong** — `phonemizer.go:12-15` says constants come from public `speak_lib.h`; they are internal `src/libespeak-ng/translate.h:211-243`, and only the patched header exposes `espeak_TextToPhonemesWithTerminator`. Update comments and packaging documentation.
- **ORT runtime validation may not reject bad `input_lengths` contract** — `backend_real.go:152-194` checks tensor names/ranks/dimension batch 1 but not the semantic dynamic-length constraint, which is why the hard-coded length bug escaped validation.
- **`verify_archive` requires Python 3.12+** — `scripts/piper_streaming_models.py:1750,2101` uses `tar.extractall(..., filter="data")`; host Python 3.13 works, but the build environment/README must pin Python >=3.12 or implement a fallback, otherwise archive verification crashes on Debian 11-era Python.
- **In-place qualification artifact breaks verify** — `_cmd_qualify` writes `qualification.json` into the bundle directory (`~2049,2076`), but `verify_bundle` rejects extra root entries; a qualified bundle must be repackaged/excluded cleanly and documented.
- **Canonical split strips qualification timing/ratios** — `canonical_split_meta`/`canonical_split_bytes` (`piper_streaming_models.py:1488-1520`) intentionally strip run-dependent timing and quality ratios before packaging; confirm this is recorded and not mistaken for losing required ADR qualification data (phrases remain; timing/RTF evidence is not in the shipped split).
- **eSpeak data-dir switching costs full terminate/reinit** — `espeak_real.go:129-154`: `espeakEnsureLocked` compares exact data path and calls `espeak_Terminate` + reinitializes when a voice switches between bundled data dirs; no data-version compatibility test. This is probably acceptable for one bundled tree but should be explicitly bounded/tested.
- **`build_bundle.py` copies `libstdc++.so.6`/`libgcc_s.so.1` without third-party notices** — bundle includes them (same as existing Piper), but license/source-offer files in the manifest only cover ORT/eSpeak/Piper; add notices or document why inherited from existing convention.
- **Stale/malformed artifacts and scratch files** — `cmd/voicego-engine-piper-streaming/__pycache__/` exists in the worktree, and stale `*.run1-failed-rtf.json` remains in split build dirs; ensure packaging/build scripts exclude them and clean before release.
- **Tilde path mismatch** —  manifest requirement default `~/.local/share/voicego/models-streaming`, example TOML warns the engine does not expand tilde; direct manual engine config with `models_path = "~/.local/..."` fails unless host installer materializes it. The new pluginmgr test covers installer behavior but document engine-side limitation.

## Nits

- `scripts/piper_streaming_models.py:86` comment claims every catalog voice long utterance >=8 s; `ru_RU-dmitri-medium` measured 7.407 s.
- `build_bundle.py:844` help mentions ORT 1.24.4 while parser has no ORT pin arguments.
- `catalog.go:435` hashes full encoder+decoder on every scan/start; cache size/mtime or lazy verify if startup latency matters.
- `ort.go:45-59` caches `OrtGetApiBase()` unsynchronized; safe in current single-init path but add sync.Once if concurrent opens become possible.
- Directory/file modes: tracked `packaging/licenses/onnxruntime-LICENSE.txt`, `cmd/voicego-engine-piper-streaming/espeak-ng-SOURCE-OFFER.txt`, and example TOML are 0660; bundled copies are normalized 0644. Normalize source modes.
- `engine.go:405-411` cold-load uses `context.WithoutCancel` with a 3 s grace, masking client cancellation during initial model load except supersession; confirm intended behavior and document.
- `engine.go` holds `e.mu` during synthesis/sink writes and `Shutdown` waits 5 s then locks; verify shutdown cannot hang indefinitely if a sink blocks.

## Verified OK

- Stub build does not link native TTS/ORT; default `go test` path uses stubs and fakes. `native_real_test.go` uses `piper_streaming_real` only.
- Stub engine conformance tests, cancellation (warm/cold), preload, sanitizer, scheduler, catalog, config, params tests pass.
- Scheduler constants and window math match ADR/Phase 0 (`scheduler.go:11-25`, `planWindow`, `useWholeDecode` 2.5 s threshold); `validateScheduleBudget` rejects context >12.
- Whole/windowed decode checks context and total frame count, state update ordering, and cancellation checks are generally reasonable.
- PCM output is mono S16LE at model sample rate; sample-rate/format handling matches piper conventions.
- Patch applies cleanly to pinned eSpeak 1.52.0; wrapper `bash -n` clean; header symbol verified in staged header.
- Canonical split archives have deterministic tar metadata (uid/gid 0, mtime 0, 0755 dirs, 0644 files) and pass the current verifier; manifest hashes/sizes match canonical dist.
- Bundle manifest is schema 2 with engine `piper-streaming`, version 1.0.0, expected runtime config fields, data asset `piper_streaming_model` / runtime key `models_path`, compatibility metadata; 10 files, license/source offers present.
- Go `loadVoiceBundle` loads the canonical amy archive successfully.

## Unverified / not run

- No arm64 build or smoke test; no full `make gate` or `verify-ldd` was run by reviewer (time/build constraints; suggest implementer run and attach evidence).
- No quiet-host end-to-end SSIP benchmark against the existing Piper baseline for ADR release first-PCM/RTF p95 metrics.
- No independent real state-leak test across all bundled eSpeak languages/voices, no install-contract test, no repeated canonical archive build determinism comparison (only per-archive header/checksum inspection), and no complete third-party license audit.
- The overlay real test was in the reviewer scratch overlay, not committed; implementer must apply the fix and add real tests.

## Phase 2 blockers / notes

1. Fix `ort.go:286`; add real golden equivalence (whole vs windowed vs full graph), real cancellation/backpressure, real race, and state-leak regression tests; wire real compile/test coverage into gate (or an explicit real-backend target).
2. Resolve shared/core edits and replace zero revisions with real source pins; add `onnxruntime` pin and derived eSpeak pin to `plugins/upstreams.lock.json`; make ORT hash/size mandatory in both wrapper and `build_bundle.py`.
3. Harden Python and Go scanners symmetrically: reject all symlinks/extra entries, enforce qualification checks all-pass/failed-empty/context<=12/types, and add adversarial tests for symlink exfiltration and forged pass data.
4. Align qualification with ADR metrics (p95 long RTF, medium phrase first-PCM reduction, correct long duration threshold, deterministic phonemizer parity or documented bounded divergence).
5. Pin Python >=3.12 or replace `filter="data"`, add installation contract scripts and clean release packaging (no `__pycache__`, stale failed artifacts), and document license notices for bundled GCC runtime libs.
6. Validate shutdown/cold-load mutex behavior under stalled sinks before declaring Phase 2 ready.
