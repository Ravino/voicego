# CI/CD audit: parallelism, caching and runtime (voicego)

Date: 2026-12-24
Scope: `.github/workflows/{ci,release,plugin-catalog-publish,plugin-catalog-watch}.yml` and the build scripts they invoke (`Makefile`, `scripts/build_native_bundles_container.sh`, `contrib/build/smoke/build_data_assets_container.sh`, `build_piper_streaming_assets.sh`, `fetch_piper_models.py`, `scripts/smoke_install_2_8.sh`, `Dockerfile.builder-debian11`, `Dockerfile.smoke`).
Method: read-only workflow/script inspection, step-level timing from the GitHub Actions API (`actions/runs/<id>/jobs` and `/jobs/<id>`), and log grep. No files or workflow definitions were changed; working branch is clean.

## 1. Executive summary

1. **Publish wall-clock is the problem, not CI or release.** The last green publish run (51578412448, before the piper-streaming commits) took **30m13s** wall:
   - `verify-lock`: 9s
   - `build-native` (12 jobs): 3m45s wall
   - `build-data-and-catalog` (one serial gate job): 10m48s
   - `smoke` (17 jobs): 10m14s wall (slowest job 9m46s, of which the container alone is 9m38s)
   - `sign-publish` (protected `plugin-catalog` environment): 4m59s
2. **Current workflow is heavier and currently red.** Commits `c03781c`, `4a2146d`, `ffef73b` added piper-streaming data-asset building, pip install, two piper-streaming tests, and reproduction checks. The current `gate` job took **12m04s** in run 51621092203 (vs 10m48s), and `sign-publish` now has ~100s of additional unmeasured reproduction work (~6m40s estimated). All three recent publish runs fail before smoke starts:
   - 51617922130 and 51621092203: `Build ephemeral signed smoke catalog` fails after 4s (`error: bundle ... rhvoice-1.0.2-linux-amd64.tar.gz: manifest signature does not verify with the signing key`, thrown from `scripts/build_plugin_catalog.py:924`).
   - 51624376221: fails earlier in `Run quality gate` (`make test`) at `TestIntegrationPause_MultiEngineLeaseWait`.
   Consequently the new smoke and sign-publish timings cannot be measured until those two failures are fixed.
3. **CI is already fully parallel.** Run 51622177238 (success) took **6m48s** wall; all 11 active jobs have no `needs` and run concurrently. Wall is set by `newfon-native` (6m41s; its `native-build` stage alone is 5m17s, including a 4m08s `go test`) and `test / race` (6m05s; `make test` 2m17s + `make race` 3m42s sequentially). Splitting `test` and `race` is cheap but does not lower wall until the newfon lane is shortened.
4. **Release is fine.** Run 51586091248 took ~4m (release job 2m57s, arch package 39s). No changes recommended.
5. **Watch is fine.** Two sequential jobs (watch → report) doing API/issue work; no build caches or parallelism opportunity worth touching.

Biggest wins, in order:
- **R1: shrink the smoke container wall (10m14s, slowest per-image flow 9m38s).** Inside the slowest job, the piper flow alone takes 3m37–5m49s while all other flows combined take ~3m30s. Parallelising independent flows inside the container and profiling/fixing the piper install path is worth roughly **5–8 minutes** of publish wall-clock (and lower runner-minutes).
- **R2: split `sign-publish` into a non-secret reproduction/verification job that runs in parallel with smoke, plus a protected publish job.** Saves roughly **2.5–3 minutes** of critical path while keeping the secret-bearing step in `environment: plugin-catalog`.
- **R3: split `build-data-and-catalog` into parallel `data-assets`, `quality-gate`, and `piper-streaming-tests` jobs, with a small assemble job.** Removes the serial gate chain from the critical path; worth roughly **4–5 minutes** (assuming the gate body itself is unchanged or split only as an option).
- **R4: cache lock-pinned upstream inputs and avoid downloading the 5 piper models twice per job; add pip cache.** Worth **30–60s** across gate/sign-publish and native, with low risk if only immutable lock-pinned content is cached. Do **not** cache any deterministic build output or reproduce/sign artifacts.
- **R5: CI split `test`/`race` into parallel jobs; profile the newfon lane only if CI wall must drop below ~6m30s.** No other CI job exceeds 1m27s.

## 2. Current pipeline map and measured timings

### 2.1 Publish (`plugin-catalog-publish.yml`)

DAG as written today:

```
verify-lock (49)
  └─ build-native (303, 12 jobs: 6 engines × amd64/arm64)
       └─ build-data-and-catalog (453, single serial job)
            ├─ smoke (1239, 17 jobs from verify-lock output)
            └─ sign-publish (1340, environment: plugin-catalog)
```

`sign-publish` needs `[verify-lock, build-native, build-data-and-catalog, smoke]` and is the only job with the protected environment and `contents: write` (line 1349).

Measured run 51578412448 (green, pre-piper-streaming, 30m13s total):

| Job | Start → end (UTC) | Duration |
|---|---|---|
| verify-lock | 11:46:57 → 11:47:06 | 9s |
| build-native matrix (wall) | 11:47:11 → 11:50:56 | 3m45s |
| gate / data assets / unsigned catalog | 11:50:58 → 12:01:46 | 10m48s |
| smoke matrix (wall) | 12:01:50 → 12:12:04 | 10m14s |
| sign-publish | 12:12:08 → 12:17:07 | 4m59s |

Smoke job detail (slowest, `debian-13 / amd64`, job 159421896941): artifact download 20s, extract 1s, `docker build` smoke image 8s, container **9m38s**. Inside the container (`scripts/smoke_install_2_8.sh`):
- newfon default + rulex ~38s; rhvoice ~1m34s; espeak ~22s; espeak-ng ~1m08s; **piper 3m37s–5m49s** (debian-12 vs debian-13); piper-streaming flow did not exist in this run.
- The old script is strictly sequential and uses one daemon PID variable and one fixed asset-server address (`127.0.0.1:18080`, `scripts/smoke_install_2_8.sh:128`, `:143`), so flows cannot safely run concurrently without refactoring.

Gate job detail from run 51621092203 (current workflow, **12m04s**, failed at smoke catalog):

| Step | Duration |
|---|---|
| resolve/download pinned data inputs | 22s |
| build deterministic data assets in builder image | 80s (builder image build itself ~26s, then data build ~53s; see log markers 16:10:04 and 16:10:30) |
| setup-python 3.13.5 | 10s |
| pip install piper-streaming requirements | 13s (no pip cache) |
| build deterministic piper-streaming assets | 77s (59s in run 51624376221) |
| verify data assets | <1s |
| setup-go + apt prerequisites + go mod download | 9s + 19s + 1s |
| piper-streaming contract test | 2s |
| piper-streaming real-tag test | 40s |
| `make gate` | 356s (5m56s) |
| assemble staging + unsigned catalog + fetch 5 piper models | 84s |
| build ephemeral signed smoke catalog | failed after 4s |

Sign-publish detail (run 51578412448): download 982MB staging artifact **84s**, native artifacts 5s, data inputs 26s, reproduce data assets 65s, reproduce unsigned catalog 27s, sign 29s, verify 3s+2s, upload signed catalog 8s, preflight 4s, publish 34s. The current workflow adds setup-python (~10s), pip (~13s), piper-streaming reproduction (~60–77s), and related verification checks, so it is estimated at ~6m40s (unmeasured while the publish pipeline is red).

Artifact sizes (run 51578412448): `plugin-catalog-build` **982,818,660 bytes (~982 MB)**; `plugin-catalog-signed` ~260 MB; native bundles 10–36 MB each; smoke tools 20.3 MB. The staging archive is downloaded by all 17 smoke jobs (17 × 982 MB ≈ 16.7 GB per publish) and again by `sign-publish`.

### 2.2 CI (`ci.yml`)

All active jobs run in parallel with no `needs`: `build-vet-fmt`, `test / race`, `plugin-contract`, `python-stdlib-tests`, `installer-contracts`, `newfon-native`, `ctest`, `real-headless-tests`, `security`, plus optional `bench-gate` and `client-conformance`. All Go jobs use `actions/setup-go@v5` with `cache: true`.

Run 51622177238 (green, 6m48s wall):

| Job | Duration | Notes |
|---|---|---|
| newfon-native | ~6m39s–6m41s | `native-build` stage 5m17s (16:13:25→16:18:42), includes `go test` 247.7s |
| test / race | 6m05s | `make test` 2m17s, `make race` 3m42s sequential |
| ctest | 1m27s | apt + `CTEST_STRICT=1 make ctest` + `make verify-ldd` |
| installer-contracts | ~1m05s | |
| build-vet-fmt | 58s | |
| real-headless-tests | 51s | |
| plugin-contract | ~40s | |
| python-stdlib-tests | 38s | apt install ~23s of it |
| security | 13s | |
| bench-gate, client-conformance | skipped | dispatch-only |

### 2.3 Release and watch

- Release run 51586091248: 4m total; `release` job 2m57s (apt ~21s, build 67s, `release_check.sh` 51s), `arch-package` 39s. `arch-package` needs the release artifact/version, so the 39s dependency is genuine.
- Watch workflow (`plugin-catalog-watch.yml:47,180`): `watch` then `report` (`needs: watch`); pure API + issue updates, no build dependencies or caches.

## 3. Prioritized recommendations

### R1 — Reduce the smoke matrix wall (highest impact: ~5–8m potential)

**Job/steps:** `smoke` (`.github/workflows/plugin-catalog-publish.yml:1239`) → `Run isolated smoke container` → `scripts/smoke_install_2_8.sh` flows (newfon, rhvoice, espeak, espeak-ng, piper at lines ~360–520, piper-streaming at :522).

**Current behavior:** every positive image runs six engine flows serially in one container. The slowest measured job spends 9m38s in the container; the piper flow alone takes 3m37–5m49s. Every smoke job also downloads/unpacks the full 982 MB staging tree (20s + extraction) even though a single arch and a few assets are used. The negative image (debian-10) finishes in ~25s.

**Proposed change (two independent parts, measure then combine):**
1. **Profile and cut the piper flow.** Instrument per-command timestamps in `smoke_install_2_8.sh` around `install_from_catalog` (`:355`), `start_daemon` (`:291`), and `wait_runtime` (`:324`), then inspect CLI asset install (`internal/pluginmgr/asset_extract.go:214` uses pure-Go `compress/bzip2` for the 67 MB `vits-piper-ru_RU-irina-medium.tar.bz2`). Verify whether the time is HTTP download from the loopback asset server, SHA-256, bzip2 decompression/extraction, or daemon/engine startup before optimizing. Potential fixes: faster extraction path, or reassessing archive format for piper model assets; keep checksum/size verification intact. Do not guess at a code change before the per-phase numbers exist.
2. **Run independent flows concurrently inside the container** once (1) is measured, or at minimum overlap the light flows (newfon/espeak/espeak-ng/rhvoice, ~3m30s combined) with the heavy piper/piper-streaming flows. This requires per-flow daemon/PID/port state instead of the current globals (`daemon_pid`, fixed asset-server `127.0.0.1:18080`) and separate `$W/<engine>` env roots (already isolated). Alternative: split the smoke matrix by flow group (e.g., light flows vs piper + piper-streaming) per image; this roughly doubles jobs and runner cost, so in-container isolation is preferred.

**Expected time saved:** removing piper/piper-streaming serialization alone can bring the slowest job from ~9m40s toward ~4–5m once the piper flow is diagnosed/fixed; if the piper flow itself drops to <1m, smoke wall could approach ~2–3m. Net publish saving ~5–8m, plus less per-job runner time across 17 jobs. Confidence: medium on the overlap saving, low on the exact piper fix until profiled.

**Risk:** refactoring the smoke script can accidentally weaken ordering/isolation checks; keep `--network none`, `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges`, the negative glibc refusal test, stray-process check, and per-asset `smoke_plugin_bundle.sh` checks. Ensure concurrent flows have separate runtime/UDS/HOME dirs and do not race on one asset-server port or shared temp dirs. If splitting the matrix instead, keep all 17 image × arch coverage and negative roles.

**Not yet measured:** piper-streaming flow duration; the current publish pipeline has not produced a green run since that flow was added.

### R2 — Split `sign-publish` into parallel reproduction and protected publish jobs (~2.5–3m)

**Job/steps:** `sign-publish` (`.github/workflows/plugin-catalog-publish.yml:1340`, `environment: plugin-catalog` at :1349).

**Current behavior:** after smoke finishes, one protected job downloads the 982 MB staging archive (84s), redownloads data inputs (26s), rebuilds data assets (65s), now also rebuilds piper-streaming assets (~60–77s), reproduces the unsigned catalog and diffs against staging (27s), then signs, uploads, preflights, publishes, and post-verifies (total ~5m in the old run; ~6m40s estimated now).

**Proposed change:** add a `verify-reproduce` job (no `environment`, `contents: read`) with `needs: [verify-lock, build-native, build-data-and-catalog]`, running the full independent reproduction and `diff -rq` checks and uploading a verification artifact/report. Keep `sign-publish` as a protected job with `needs: [verify-reproduce, smoke]` that downloads the signed catalog staging artifact (or re-verifies checksums produced by the verify job), performs the ephemeral-key sign/publish/preflight/post-verify exactly as today. The secret `VOICEGO_PLUGIN_SIGNING_KEY_PEM` must remain referenced only inside the protected job's signing step, with the existing `mktemp` key dir, `chmod 600`, derived-pubkey comparison, trap cleanup and `shred -u` removal unchanged.

**Expected time saved:** verification work (~3m–4m with current steps) runs concurrently with the 10m+ smoke matrix; the publish job after smoke drops to ~2m30s (artifact download 84s + preflight/publish 40s + uploads), saving **~2.5–3m** on the critical path.

**Risk:** higher pipeline complexity; must preserve the invariant that publication happens only after both smoke and deterministic reproduction succeed (use `needs: [verify-reproduce, smoke]` and keep `if:` success conditions). Verify the environment's protection/approval behaviour is unchanged for the only job that can read the signing secret. The verification job must still rebuild from scratch (do not reuse staged artifacts as proof of reproducibility). Keep artifact permissions/upload behavior of the signed catalog unchanged.

### R3 — Break the serial `build-data-and-catalog` chain (~4–5m)

**Job:** `build-data-and-catalog` (`.github/workflows/plugin-catalog-publish.yml:453`), currently `needs: build-native` even though most steps do not need native artifacts.

**Current behavior:** serial 12m04s job does: data inputs (22s) → builder data assets (80s) → Python/pip/piper-streaming assets (100s) → apt/Go setup (28s) → piper-streaming tests (42s) → `make gate` (5m56s) → assemble/download piper models/catalog (84s) → smoke catalog (4s) → pack/upload.

**Proposed change:** split into these jobs:
1. **`data-assets`** (no `needs`; runs in parallel with `build-native` and gate): checkout, resolve/download data inputs, build deterministic data assets in builder image, setup-python + pip, build piper-streaming assets, verify manifests/lock pins; upload `data-assets` artifact. ~3m20s wall, no native dependency.
2. **`quality-gate`** (no `needs`): checkout, setup-go, apt prerequisites, `make gate TEST_TMP_ROOT=/tmp/vg`. ~6m08s wall (including setup); optionally split the `make test` portion into a separate parallel job if the owner accepts multiple required checks (see Risks), bringing the gate lane to ~3m40s.
3. **`piper-streaming-tests`** (`needs: [build-native, data-assets]`): downloads only `native-piper-streaming-amd64` and the data-assets artifact; runs the contract test (2s), stages runtime libs, runs real-tag test (40s). ~1m10s including tool setup (or fold into the data-assets job only if it can wait on a native artifact—preferably keep separate to avoid blocking asset build).
4. **`assemble`** (`needs: [build-native, data-assets, quality-gate, piper-streaming-tests]`): download native artifacts + data-assets, build CLI/daemons/smoke tools, assemble staging tree, build unsigned catalog, build ephemeral signed smoke catalog, pack and upload `plugin-catalog-build` and `plugin-smoke-tools`. ~2m30s including upload.

**Expected time saved:** gate phase becomes max(native 3m45s, data-assets 3m20s, quality-gate 6m08s or 3m40s if split) + piper tests ~1m + assemble ~2m30s ≈ **~7m30s** vs **12m04s**, saving **~4–5m**. If `make gate` is split into parallel test/gate jobs, gate phase approaches ~7m total from verify-lock start, roughly halving the pre-smoke path.

**Risk:** every target currently covered by `make gate` must still run and block publish; if branch protection requires a single `gate` status check, add a lightweight aggregator job (`needs` all gate pieces) rather than dropping the check. More jobs means more checkout/setup-go/apt overhead (~30s each) and extra artifact upload/download (~335 MB piper data assets, ~70 MB data assets) — still net positive, but measure after implementation. Keep `build-native` determinism (build twice + compare) untouched. Keep the ephemeral smoke key generation/shredding inside `assemble` exactly as written.

### R4 — Cache immutable lock-pinned inputs and avoid duplicate piper model downloads (~30–60s, low risk)

**Steps:**
- `Resolve and download pinned upstream data inputs` (gate step 6, 22–26s; same in sign-publish; also present in every native job): uses `scripts/resolve_plugin_inputs.py --cache-dir build/pins/cache` on a fresh job, so the cache starts empty each time.
- `Build deterministic piper-streaming assets` (step 10, 59–77s) downloads all five `vits-piper-*.tar.bz2` models (~335 MB total) into `build/piper-streaming-work/upstream` via `contrib/build/smoke/fetch_piper_models.py` (`build_piper_streaming_assets.sh:81`). Then `Assemble staging tree` (step 20, 84s) calls `fetch_piper_models.py` again with `--out build/plugin-catalog-build/smoke-assets/piper`, downloading the same five archives a second time in the same job. `fetch_piper_models.py:58-63` only skips a download if the destination file already exists; there is no cache-dir option and the destination is a fresh staging dir. `sign-publish` downloads them a third time when reproducing piper-streaming assets.
- `Install piper-streaming split prerequisites` (13s in gate, also new in sign-publish): pip installs without cache.
- Builder images: `scripts/build_native_bundles_container.sh:199` and `contrib/build/smoke/build_data_assets_container.sh:309` run `docker build --network=host` of `contrib/build/Dockerfile.builder-debian11` (`FROM ${BASE_IMAGE}@${BASE_DIGEST}`, apt install at :47, checksummed Go tarball at :77). Log timestamps show the builder image build takes ~26s in the gate job (16:10:04→16:10:30) and ~23.5s in each native job (16:26:11→16:26:34); native jobs reuse the local image for their second deterministic build, but every new job rebuilds it from scratch. `builder_image_ok` verification is always run and must stay.
- Go modules: `actions/setup-go@v5` with `cache: true` is already effective (`go mod download` 1–2s in gate/sign-publish/native). No change needed.

**Proposed change:**
1. Add `actions/cache` keyed on `hashFiles('plugins/upstreams.lock.json')` (plus a small version salt) for the small lock-pinned input cache (`build/pins/cache`) used by `resolve_plugin_inputs.py`; this is safe because every download is re-verified against lock sha256/size. For piper models, add a `--cache-dir` or reuse `build/piper-streaming-work/upstream` in the assemble step (hardlink/copy within the same workspace) and cache the pinned archives keyed the same way if restore time beats re-downloading (~335 MB; measure; GitHub release CDN may be as fast as cache restore, so at minimum eliminate the intra-job duplicate download).
2. Add `cache: 'pip'` and `cache-dependency-path: contrib/build/smoke/requirements-piper-streaming.txt` to `actions/setup-python@v5` in both gate and sign-publish.
3. Optional: Docker layer/image caching for `voicego-builder-debian11` via buildx GHA cache or a saved image tar in `actions/cache`, keyed on `Dockerfile.builder-debian11` + `contrib/build/builder-images.lock`. Expected ~15–20s per builder-using job; weigh complexity/cache size. Do not bypass image pin/package verification.

**Expected time saved:** ~15–25s per gate/sign-publish job from input caching (and ~15–25s in assemble from avoiding the duplicate 335 MB download, plus ~8s per job from pip cache); ~15–20s per job if Docker builder cache is added. Critical-path impact after R1–R3 is modest but broad across jobs. Risk: low if cache only contains immutable lock-pinned inputs and checksum/size validation remains mandatory; do **not** cache derived assets, catalogs, native bundles, keys, or anything used by reproducibility checks.

**Apt caching:** not recommended as a first step. Apt setup takes 12–23s per job across mostly non-critical CI jobs; caching `/var/lib/apt/lists` or packages is fragile against `ubuntu-latest` image drift and repository metadata freshness. If desired later, only `python-stdlib-tests` (apt ~23s of a 38s job) could check whether gcc/g++/binutils/libc-bin are preinstalled and install only `patchelf`.

### R5 — CI: split `test` / `race`; investigate newfon only if CI wall matters

**Job:** `test / race` (`ci.yml:134-147`), `newfon-native` (`ci.yml:257`).

- Split `test` into two parallel jobs: `make test` (2m17s) and `make race` (3m42s). Faster failure attribution, and the lane drops from 6m05s to ~3m42s. This does **not** reduce total CI wall today because `newfon-native` is 6m41s; it becomes useful if the newfon lane is shortened.
- `newfon-native` wall is dominated by `native-build` (5m17s), inside which `go test voicego/cmd/voicego-engine-newfon` takes 247.7s (4m08s). `scripts/newfon_ci.sh` runs its stages sequentially (shellcheck 1.5s, install-contract 21s, native-build 5m17s, native-data-build 6s, rulex-ctest 12s, then linkage/checks/e2e). If CI wall below ~6m is required, profile the `go test` portion (parallelism, cgo build time) and consider splitting independent stages; do not weaken any locale, linkage, negative, or install-e2e checks. Otherwise leave as is.
- Other CI jobs are ≤1m27s and already parallel; no caching change is justified.

### R6 — Smaller publish tweaks (optional, after R1–R3)

- **Smoke artifact download (20s per job, ~17 GB per publish):** splitting `plugin-catalog-build` by arch (`-amd64`/`-arm64`) or pruning non-selected model archives in a smoke-only artifact could cut per-job download roughly in half (~10s × 17 jobs) and reduce artifact egress. It does not change wall while the container is 9m38s, so do it only after R1; changes to artifact layout must keep `verify_stage.py` and `sign-publish` completeness checks intact.
- **Assemble step builds both arches serially** in a shell loop (two CLI builds plus voicegod and smoke tools); parallelising the amd64/arm64 builds could shave tens of seconds off the 84s assemble step; low value compared with R1–R3.
- **Smoke image build** takes ~8s (base image pull + trivial `Dockerfile.smoke` with `FROM ${BASE_IMAGE}`); no meaningful win.
- **Release:** leave as-is; `arch-package` legitimately depends on the release artifact. Watch: leave as-is.

## 4. What must not be touched (hard guardrails)

- Determinism: double build + `compare_native_builds.py` in `build-native`; reproduction and `diff -rq` of staged vs reproduced data assets and catalog in `sign-publish`; `--require-pinned-revisions` and exact SHA256SUMS coverage (`verify_stage.py`). Never cache or reuse outputs to replace reproduction.
- Secret handling: `environment: plugin-catalog` only on the job that reads `VOICEGO_PLUGIN_SIGNING_KEY_PEM`; signing key written to a temp `RUNNER_TEMP` dir with mode 0600, derived public key checked against `CATALOG_PUBLIC_KEY_B64`, cleanup trap with `shred -u`, immediate shred after signing; ephemeral smoke key generated/shredded in the gate/assemble step and `trust-key.json` checked for `BEGIN .*PRIVATE KEY`. Do not expose secrets to split verify jobs or cache any key material.
- Strictness: lock validation (`--require-pinned`), pinned builder image digests and apt package pin checks, signature verification and public-key checks, smoke `--network none`, `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges`, negative glibc refusal test with no download before refusal, artifact bundle checks, `fail-fast: false`, concurrency groups, job permissions (`contents: read` except publish), `go mod verify`, `make gate` target coverage, `CTEST_STRICT=1`, `REAL_HEADLESS_STRICT=1`, `PIPER_STREAMING_*_STRICT=1`, `verify-ldd` (voicegod links no TTS library), newfon locale verification.
- Publish ordering: publication only after smoke and full reproduction verification succeed; `sign-publish` must keep its protected environment and post-publish verification.

## 5. Open questions / blockers for the owner

1. **Publish pipeline is currently red** (not caused by this audit, and outside its edit scope):
   - Runs 51617922130 and 51621092203 fail in `Build ephemeral signed smoke catalog` at `scripts/build_plugin_catalog.py:924` (`manifest signature does not verify with the signing key` for the staged rhvoice bundle). This needs a fix or a decision on how staged bundle signatures are produced for the smoke catalog before new smoke/sign timings can be measured.
   - Run 51624376221 fails in `make test` at `TestIntegrationPause_MultiEngineLeaseWait` (possible flake under `GOMAXPROCS=6`; see logs at 16:35:31 UTC). Worth a separate investigation.
2. **`plugin-catalog` environment approval:** confirm whether the protected environment requires manual approval/reviewers and whether that is expected to stay attached only to the final publish job in the R2 split.
3. **`make gate` split semantics:** is it acceptable for branch protection/release policy to require multiple parallel jobs (`gate-test`, `gate-native-tests`, etc.) or an aggregator `gate` job, instead of one `make gate` step? If a single required check name is mandatory, use an aggregator.
4. **Cost trade-off:** splitting smoke flows into more matrix jobs multiplies runner minutes and artifact downloads; the recommendation prefers in-container concurrency and profiling the piper install path first. Confirm owner preference if wall-clock reduction outweighs extra job cost.
5. **Piper install hotspot:** the 3m37–5m49 piper flow is an observation; its root cause (pure-Go bzip2 extraction vs download/hash/startup) needs profiling by perf-engineer before choosing a fix.
6. **Desired CI wall-clock target:** if ~6m48s CI is acceptable, only the `test`/`race` split (for clarity) is recommended; lowering CI below ~6m requires profiling the newfon `go test` lane.

## 6. Suggested order of work

1. Fix the two red-pipeline blockers (smoke catalog signature mismatch; `TestIntegrationPause_MultiEngineLeaseWait` flake) and get one green publish run to capture baseline timings with piper-streaming.
2. R2 (sign-publish split) and R3 (gate split) — deterministic structural wins; measure with the green baseline.
3. R1a profile the piper flow; then R1b in-container flow concurrency after profiling results.
4. R4 caches (small inputs, duplicate piper download, pip cache; Docker builder cache only if measurements justify).
5. R5 CI `test`/`race` split; newfon profiling only if a lower CI wall target is set.
6. Re-measure with `gh api repos/{owner}/{repo}/actions/runs/<id>/jobs` and keep every failing result alongside reruns.
