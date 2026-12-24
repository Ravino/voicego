# Piper-streaming catalog build: recorded qualification evidence contract

- **Date:** 2026-12-24
- **Author:** architect
- **Status:** recommended decision; implementation owned by python-engineer
- **Related:** ADR-0020 `docs/adr/0020-piper-streaming-plugin.md` §2.2, §2.7, §2.8; `scripts/piper_streaming_models.py`; `contrib/build/smoke/build_piper_streaming_assets.sh`; `.github/workflows/plugin-catalog-publish.yml`; `docs/PLUGIN_DISTRIBUTION.md`; run 51611164927.

## Context

`piper-streaming` catalog assets are five deterministic `.tar.gz` model bundles plus `piper-streaming-models-manifest.json`. Each bundle embeds a canonical `split.json` whose `qualification` block carries the ADR-0020 gate result (`status: pass`, six `checks`, empty `failed`). The Go plugin loader (`cmd/voicego-engine-piper-streaming/catalog.go:501-618`) and Python validator (`scripts/piper_streaming_models.py:1480-1602`) both require status `pass`, all six checks literally `pass: true`, an empty `failed` array, and bounded context/probe records. Neither requires timing fields or numeric values.

Facts established from the code and artifacts:

1. **The data manifest does not embed qualification.** `package_set` (`scripts/piper_streaming_models.py:2300-2315`) emits only schema/engine/recipe and per-asset id/version/archive/sha256/size. Qualification results live only in each archive's `split.json`. Archive hashes (and therefore the manifest) depend on `split.json` bytes.
2. **Qualification block production and canonicalization.** `qualify_bundle` (`:1163-1462`) runs the receptive-field probe, deterministic roundtrip, and timing measurements, evaluates `CRITERIA` via `evaluate_criteria` (`:886-1001`), writes the result into `split.json` and a sibling `<voice>.qualification.json` report. Packaging applies `canonical_split_meta` (`:1726-1752`), which removes `qualification.timing`, `qualification.environment`, and the five run-dependent check numbers (`reduction_ratio` x2, `regression_ms`, `ratio_p50`, `ratio_p95`). It does **not** round numbers: raw unrounded floats remain for the deterministic probe, roundtrip, seam ratios, phrases, and streaming `context_probe`. The pass booleans and criteria remain.
3. **Byte-identity today is same-host only.** The pinned lock entry `piper-streaming-models` (`plugins/upstreams.lock.json:267-301`) was pinned from r5. r5 and r5-repro dists are byte-identical locally (`build/piper-streaming-split/dist-canonical-20261224-r5*`), matching the five locked sha256/size values. This holds because the pass booleans and all unrounded deterministic numbers are identical on that host with Python 3.13.5, onnx 1.24.0, onnxruntime 1.24.4, numpy 2.5.5. CI uses setup-python 3.12 and runs twice (build job at workflow `:539-547`, signed reproduction at `:1425-1433`) and then requires staged == reproduced (`:1651-1662`) and lock pin equality (`:853-864`).
4. **CI re-runs the timing gate on a shared runner.** `build_piper_streaming_assets.sh:74-84` calls live `package-set`, which calls `_split_and_qualify_for_set` (`:2140-2181`) for every voice. On GitHub-hosted 2-4 vCPU runners the p95 `long_total_rtf` ratio (`<= 1.25`) is load-noisy; run 51611164927 failed irina with `failed=['long_total_rtf']`. r5 reports show p95 ratios 0.941-1.209 on the 16-vCPU reference host; the local `r5-fail-load` reports show the same gate failing under load.
5. **Arm64 timing was never measured.** The split/roundtrip/scheduler proof is architecture-independent; the p95 RTF gate is a reference x86-64 measurement. Catalog data assets are arch-neutral (`os/arch any`) and consumed on both arches; native amd64+arm64 bundles are already built and smoke-tested. r5 evidence `environment` records Python/ORT/threads/cpu_count/load but not architecture; reference host is `x86_64`, Python 3.13.5, 16 vCPUs, loadavg ~6.

## Decision

Adopt **recorded qualification evidence** for the published catalog build:

- Commit the five r5 reference-host qualification reports verbatim under `contrib/build/piper-streaming/qualification/r5/<voice>.qualification.json`, plus `index.json` recording schema/recipe, reference host (x86_64, Debian 13, Python 3.13.5, ONNX/ORT/numpy pins, threads 4, cpu_count 16), command, timestamp, per-file sha256, per-voice source pins and expected locked archive sha256/size, and the explicit scope statement: timing evidence is reference-host only; arm64 timing is unmeasured; asset bytes are arch-neutral.
- CI no longer measures timing. It rebuilds the ONNX split deterministically from the lock-pinned upstream archives, **validates that the recorded evidence binds to the fresh split**, attaches the recorded `streaming`/`qualification` fields to `split.json`, and packages. Validators and schema are unchanged.
- Live `qualify_bundle` remains available for producing new evidence runs (e.g. r6 after model/criteria changes) or local full verification; the default script mode stays live to avoid silent behavior change. CI passes `--qualification-evidence <dir>` explicitly.

Honesty comes from: evidence is a reviewed, versioned, hash-indexed artifact containing full environment, timing, raw summaries, phrases and criteria; CI independently recomputes check decisions from recorded metrics with the current criteria (pure stdlib) and verifies all hashes bind to the exact pinned inputs and freshly produced split assets; the lock pins the exact published archive hashes that correspond to that evidence.

### Option comparison

| Option | Reliability | Honesty | Determinism / hash pinning | Cost / infra |
|---|---|---|---|---|
| **A. Recorded evidence (recommended)** | High: no timing in CI | High: pinned r5 report + binding/recompute checks | Exact: canonical `split.json` copied from pinned evidence | Small: ~156 KB evidence + one flag + validator |
| B. Dedicated qualification run, CI consumes its evidence | High if dedicated stable host | Highest (fresh measurements) | Same once evidence is pinned | Needs labeled/self-hosted reference runner + workflow wiring; duplicates r5 already done |
| C. Re-measure in CI without gating / adaptive retry / relaxed threshold | Low (still runs ORT/phonemizer on noisy shared vCPU; retries flaky; relaxed threshold hides regressions) | Low (pass booleans either forced or echo CI noise; contradicts ADR gate) | Fragile: unrounded deterministic fields can vary across CPUs/ORT; archive hash may drift from lock | Removes nothing from CI dependencies |
| D. Ship pre-qualified splits/archives as CI artifact | Medium (depends on artifact provenance) | Medium | Exact | ~330 MB artifact plumbing; hides split reproducibility from CI |

B is the natural later extension if per-architecture or per-release fresh qualification is required: the same evidence directory can be produced by a dedicated qualification job. It is not needed to unblock v1.0.0 because r5 already passed on the reference host.

## Required contract for `--qualification-evidence DIR`

Directory contains `<voice>.qualification.json` for each of `PIPER_STREAMING_VOICES`; missing/extra/malformed file fails closed with the voice name. Mode is mutually exclusive with `--splits-dir` and requires `--sources-dir` or `--archives-dir`.

For each voice, after `split_model(...)` writes fresh `encoder.onnx`, `decoder.onnx`, `split.json`:

1. **Binding checks** (all exact):
   - evidence `schema_version == 1`, `status == "pass"`, `failed == []`;
   - evidence `bundle.voice == voice`, `bundle.quality == fresh source.quality`;
   - evidence `source == fresh split.json source` (voice/quality/language/language_code/espeak_voice/onnx/config, including `upstream_archive_sha256 == pin["sha256"]`);
   - evidence `bundle.encoder_sha256 == fresh assets.encoder.sha256` and `decoder_sha256 == fresh assets.decoder.sha256`;
   - evidence `streaming.context_frames == fresh streaming.context_frames == 12`, `context_probe_tolerance == fresh tolerance`, `scheduler == fresh scheduler`;
   - evidence `streaming.context_frames_required` is an int within context budget and backed by a `context_probe` entry with `max_abs_diff <= tolerance` and `drift_samples == 0`;
   - evidence `phrases` labels are exactly `short`, `medium`, `long`; language prefix matches `source.language_code`; each has text/phoneme count/hash/frames/samples/window_count/windowed_vs_full_graph/seam;
   - evidence `criteria` equals current defaults: `{**CRITERIA, "duration_tolerance_samples": fresh model.hop_length, "context_budget_frames": 12}`.
2. **Internal consistency checks** (pure stdlib, no numpy/ORT):
   - recompute metrics from recorded `timing` summaries (same arithmetic as `qualify_bundle:1307-1334`) and require exact equality with `evidence.metrics`;
   - run `evaluate_criteria(evidence.metrics, duration_tolerance_samples=hop, criteria=CRITERIA)` and require `status == "pass"`, `failed == []`, `checks == evidence.checks`, `criteria == evidence.criteria`.
3. **Attach and validate**:
   - update `meta["streaming"]["context_frames_required"]` and `["context_probe"]` from evidence (preserving existing key order);
   - set `meta["qualification"] = {k: evidence[k] for k in ("status","failed","criteria","checks","roundtrip","phrases","timing","environment")}` in that exact order (matches `qualify_bundle:1425-1460`), then `write_json(split.json)`;
   - run `_validate_streaming_qualification(meta, require_pass=True)` and fail on any error.
4. Never import or call `require_runtime`, `require_onnx` beyond `split_model`, `_phonemize`, `qualify_bundle`, or timing helpers in evidence mode.

**Key-order subtlety:** canonical `split.json` bytes depend on dict insertion order (`sort_keys=False`). `build_split_meta` lays out `streaming` keys in the order above and `qualify_bundle` replaces `qualification` with the literal order listed; attach must reproduce that exactly so evidence-mode archives hash identically to r5. Reading evidence JSON then re-dumping specific fields preserves float text and order.

**arm64:** evidence binding is arch-independent; `index.json` and `docs/PLUGIN_DISTRIBUTION.md` state timing is x86_64 reference-host evidence, no arm64 timing claim is made, and arm64 coverage is native bundle build/smoke/conformance. No per-arch evidence set is required for v1.0.0; if per-arch perf claims are added later, add arch-keyed evidence rather than reusing r5.

## Exact minimal implementation plan (python-engineer)

1. **`scripts/piper_streaming_models.py`**
   - Add pure helper `apply_qualification_evidence(meta, evidence, *, voice, pin) -> dict` implementing §Required contract steps 1-3 (returning updated meta; raise `ValueError` with voice context; use existing `evaluate_criteria`, `_validate_streaming_qualification`, `REQUIRED_QUALIFICATION_CHECKS`, `CRITERIA`, `DEFAULT_CONTEXT_FRAMES`).
   - Add `_split_and_apply_evidence_for_set(*, source_dir, voice, pin, work_root, evidence_dir) -> Path`: `split_model(...)`, read fresh `split.json`, load/validate evidence, write updated `split.json`; do not touch `work_root/<voice>.qualification.json` (or copy evidence verbatim for traceability). No qualification imports.
   - Extend `package_set` signature with `qualification_evidence_dir: Path | None = None`; reject combination with `splits_dir`; resolve/require directory; in the voice loop choose evidence path when set (`<dir>/<voice>.qualification.json`), else existing live path; keep `_validate_split_for_packaging` + `verify_archive(require_pass=True)` unchanged.
   - `_cmd_package_set` passes the new kwarg; `build_parser` adds `--qualification-evidence` (path help text noting recorded reference-host evidence, no timing measured).
   - Update module docstring dependency/behavior notes.
2. **Evidence files** (`python-engineer`, verbatim copy + new index): create `contrib/build/piper-streaming/qualification/r5/` with the five `build/piper-streaming-split/r5/<voice>.qualification.json` (sha256s: irina `6bce3633...`, dmitri `415814e0...`, amy `59a4e869...`, lessac `4e091673...`, thorsten `e9099469...`), plus `index.json` described above listing those hashes and locked archive sha256/size.
3. **`contrib/build/smoke/build_piper_streaming_assets.sh`**: add `--qualification-evidence DIR` argument (default empty), validate directory, pass `--qualification-evidence` to `package-set` when set; update header/usage comment; live mode unchanged.
4. **`.github/workflows/plugin-catalog-publish.yml`**: both piper-streaming build steps (`:539-547` and `:1425-1433`) pass `--qualification-evidence contrib/build/piper-streaming/qualification/r5`; retitle steps ("Build deterministic piper-streaming assets from recorded qualification evidence", "Install piper-streaming split prerequisites"); consider pinning `actions/setup-python` `python-version: "3.13.5"` to match r5 (verify wheels; see Risks); update workflow header comment.
5. **Docs/notes**: update `docs/PLUGIN_DISTRIBUTION.md:1473-1491` (live vs recorded-evidence builds, evidence path, reference-host scope, arm64 note, re-qualification procedure); optionally extend `plugins/upstreams.lock.json` `piper-streaming-models` notes to name the evidence directory (does not change artifact hashes). No Go changes and no Python/Go qualification validator changes.
6. **Tests** (`scripts/test_piper_streaming_models.py`, stdlib offline): see below.

## Test plan

- **Equivalence:** using the existing temp-dir fixture (lock + sources + split bundles with qualification), build evidence JSON from split fixtures, package once via `splits_dir` and once via `qualification_evidence_dir`; assert manifest and every archive sha256 are byte-identical. Include the ordering/float preservation assertion.
- **Negatives (each raises `ValueError` naming the voice):** missing evidence file; status pending/fail; non-empty failed; a check `pass: false`/missing required check; tampered `source.onnx.sha256`, `config.sha256`, `upstream_archive_sha256`, `bundle.encoder_sha256`/`decoder_sha256`; mismatched voice/quality; scheduler or context_frames mismatch; required context not backed by probe / diff > tolerance; weakened or tampered criteria; inconsistent metrics vs timing; hand-edited checks that `evaluate_criteria` contradicts.
- **No timing path:** patch `psm.qualify_bundle`, `psm.require_runtime`, `psm._phonemize` to raise; evidence-mode `package_set` succeeds. Patch `psm._split_and_qualify_for_set` to raise; still succeeds.
- **CLI:** parser accepts `--qualification-evidence`; `_cmd_package_set` forwards; combining with `--splits-dir` fails with clear error.
- **Committed evidence index:** test asserts all five files exist, hashes match `index.json`, status pass/6 checks/failed empty/criteria equal `CRITERIA`, source pins match `plugins/upstreams.lock.json` `piper-models` archive sha256/size, and reference scope fields are present. No model downloads required.
- **Local end-to-end:** on the reference host (cached `vits-piper-ru_RU-irina-medium.tar.bz2`), run evidence mode for irina and compare the produced archive sha256 to lock pin `63c177eb...` (`67329355` bytes); this proves fresh-split + evidence reproduces r5 bytes exactly. Full five-voice run optional if archives are cached.
- **CI live validation:** dispatch the workflow from main; the unsigned build job must pass lock-pin verification and staged == reproduced without any timing measurements, then the approval-gated sign-publish job proceeds. Confirm logs show split-only + evidence verification.

## Consequences and metrics to validate

- Build time drops by removing five full timing qualification suites per job (previously warmup+7/9/11 reps x baseline+split x 3 phrases per voice, twice per run); CI no longer installs/imports ORT or phonemizer for the split build (optional follow-up: split-only requirements file).
- Reliability: no shared-runner p95 timing failures; failure modes become deterministic (hash/schema/binding mismatches).
- Determinism target: every archive sha256 equals the lock-pinned value on both unsigned and signed jobs; staged == reproduced byte-for-byte.
- Honesty target: published archive qualification blocks trace to committed evidence files whose hashes are indexed and whose pass decisions are recomputable from recorded metrics under current `CRITERIA`.
- Re-qualification procedure: new run produces new evidence directory (`r6`), lock expected artifacts updated from that build's deterministic outputs; never overwrite prior evidence in place.

## Risks / open questions

1. **Cross-host byte reproduction of r5 hashes has never succeeded in CI** (the failed run stopped at qualification before packaging). The split produces ONNX bytes via pinned `onnx==1.24.0` wheels and gzip output may depend on Python/zlib build. CI currently uses Python 3.12 while r5 used 3.13.5. Mitigation: first run's lock-hash and staged == reproduced checks validate this; if it differs, match the reference environment (pin `setup-python` to 3.13.5) or package inside a digest-pinned container before considering any lock re-pin.
2. **Evidence is trusted attestation, not a re-measurement.** Review and hashing make tampering visible, but the repo cannot prove the measurements occurred. This is accepted for catalog build; a later dedicated qualification runner (Option B) can strengthen it.
3. **Stale evidence risk on future changes:** binding checks must cover every input that affects qualification (models, config, splitter version/context/scheduler, criteria, phrases, hop). Any schema change requires a new evidence directory and lock re-pin, not editing r5.
4. **arm64 timing is unmeasured.** Document scope clearly; do not describe the p95 RTF result as arm64-validated.
5. **Unrounded deterministic floats remain inside published `split.json`.** Copying evidence verbatim fixes current determinism; future qualification runs on a different CPU may yield slightly different values and archive hashes, so each re-pin needs its own evidence and lock update.
