# Independent per-engine plugin catalog build and publish — design and recommendation

- Date: 2026-12-24
- Author: architect
- Status: Analysis and recommendation; no workflow or script changes in this task.
- Related: ADR-0019 (`docs/adr/0019-plugin-assets-contract.md`, Addendum 2 `:260-267`),
  `docs/PLUGIN_CATALOG_AUTOMATION.md`, `.github/workflows/plugin-catalog-publish.yml`,
  `scripts/build_plugin_catalog.py`, `scripts/plugin_build_revisions.py`,
  `plugins/build-revisions.json`, `plugins/upstreams.lock.json`.
- Scope: answer the owner's question — "how should it look in 2026/2027 so plugins
  and engine updates ship independently without long waits" — and decide what, if
  anything, to change in the 2.8 line now.

## TL;DR

The 2.8 publish pipeline is correct and fail-closed, but every dispatch is a
single all-engine transaction: 10 native builds (5 engines x 2 arches), one
serial data/catalog/CLI/gate job, 17 smoke rows each exercising all 5 engines,
and a protected sign job that re-derives all data assets again. Any single
engine, data asset, gate step or smoke row failure blocks the whole publish; the
wall time is roughly 1.5-2.5 h (estimated, not yet measured) even for a one-line
version bump.

Recommended target (2.9 line): a desired-state reconciler ("plan") that compares
the repo's pins and lock against the *currently published signed index*,
dispatches only stale targets, builds them in parallel, and **merges unchanged
engine entries verbatim from the verified base index** before re-signing the one
catalog index. Assets stay immutable and are reused, never rebuilt. Publish
remains one serialized, human-approved pointer update; per-engine independence
comes from selecting targets per dispatch, not from a split index (the catalog
wire format has one signed index containing all plugins, and that should not
change).

For the 2.8 line: do **not** restructure the publish workflow before the 2.8.1
catalog refresh has had one green hosted run. Defer the targeted-dispatch and
base-index merge to 2.9; the only optional 2.8-line edit is a read-only planner /
status script (no publish-path change) if the owner wants visibility now.

## 1. Current pipeline: anatomy, critical path, blast radius

### 1.1 Job graph (`.github/workflows/plugin-catalog-publish.yml`)

| Job | Lines | Runs | Role | Global vs per-target |
|---|---|---|---|---|
| Trigger | `:24-25` | `workflow_dispatch` with **no inputs** | Manual only | — |
| Concurrency | `:30-32` | workflow-level group `plugin-catalog-publish`, `cancel-in-progress: false` | Serializes full runs | Global |
| `verify-lock` | `:47-299` | 1 runner (`ubuntu-24.04`) | `plugin_upstreams.py validate --require-pinned` (`:64-69`), smoke image lock + emit 17-row matrix (`:71-157`, arch metadata hardcodes 10 amd64 / 7 arm64 rows), frozen schema-1 release fingerprint check against release id `494053678` (`:158-299`) | Global (all cheap; ~1-3 min) |
| `build-native` | `:301-447` | Matrix of 10 (5 engines x 2 arches, `:312-324`), `fail-fast: false`, timeout 120 min | Resolve pinned native inputs, **build twice** inside digest-pinned Debian 11 container and compare determinism (`:378-407`), resolve build-revision pin (`:384`), pack/upload `native-<engine>-<arch>` | Per-engine/arch, but matrix is hardcoded |
| `build-data-and-catalog` | `:449-1070` | 1 runner, timeout 120 min | Unpacks exactly 10 native artifacts (`:471-487`, `test count -eq 10`, loops all 5 engines), resolves and builds **all 4 data sets** in one container run (`:496-524`), verifies all manifests (`:526-837`), installs apt deps (`:838-848`), runs `make gate` (`:855-858`), builds CLI (`:860-867`), assembles staging for all engines/arches (`:869-978`), builds ephemeral smoke catalog for all 5 engines (`:979-1044`), packs and uploads staging + smoke tools (`:1046-1070`) | Global serial gate; all-engine content |
| `smoke` | `:1072-1171` | Matrix of 17 rows from `verify-lock` (`:1083-1085`), `fail-fast: false`, timeout 45 min | Each row builds a pinned container and runs `scripts/smoke_install_2_8.sh`, which loops over **all 5 engines** (`scripts/smoke_install_2_8.sh:209-225`) plus data/seed/SSIP checks | Per-distro/arch, but each row tests every engine |
| `sign-publish` | `:1173-2869` | 1 runner, `environment: plugin-catalog`, `contents: write`, timeout 45 min | Unpacks 10 native artifacts (`:1201-1222`), re-resolves and **rebuilds all 4 data sets** (`:1231-1260`), diffs staged vs reproduced data (`:1261-1599`), reconstructs native inputs and verifies contract (`:1600-1626`), reproduces full unsigned catalog and byte-diffs (`:1627-1681`), signs with ephemeral key from env secret (`:1683-1755`), verifies signed catalog with built CLI (`:1756-1990`), full-release preflight (`:1999-2366`), `build_plugin_catalog.py --publish` (`:2367-2666`), post-verify (`:2668-2869`) | Global; protected approval |

Key workflow facts:

- There are **no dispatch inputs** (`:24-26`); every dispatch is "all engines, all
  arches, all data, all smoke rows".
- All-engine lists are hardwired in at least six places: the native matrix
  (`:312-324`), `count == 10` unpack (`:471-487`), data resolve/build loops
  (`:496-524`), staging loop (`:869-978`), ephemeral smoke catalog args
  (`:979-1044`), and the same lists again in `sign-publish` (`:1201-1222`,
  `:1231-1260`, `:1600-1626`, `:1627-1681`, `:2367-2664`). Smoke row counts are
  hardcoded in `verify-lock` (`:86-110`).
- The catalog index is one signed document (`plugin-index-v2.json` + `.sig`,
  `scripts/build_plugin_catalog.py:1192-1391`, plugins sorted by engine). The
  builder requires local inputs for every engine passed via `--engines`; there is
  no base-index/reuse mode (`scripts/build_plugin_catalog.py:226-394`).
- Publish is already idempotent for immutables: existing release assets are
  accepted only when size+sha256 match and skipped; only
  `plugin-index-v2.json`, `.sig` and `SHA256SUMS` may be replaced
  (`scripts/build_plugin_catalog.py:2293-2441`, preflight `:2068-2114`,
  `:2223-2291`). Preflight requires local `SHA256SUMS` to cover **exactly** the
  local catalog files (`:2093-2114`), and remote checksum self-consistency
  (`:2223-2291`).
- `build-revisions.json` pins `(engine, plugin_version) -> 40-hex revision`
  (`plugins/build-revisions.json`; resolver `scripts/plugin_build_revisions.py`),
  enforced by `--require-pinned-revisions` in all five catalog builds. This is
  the key enabler: a rebuild of the same version on any later commit produces
  identical bytes, so skipping a rebuild and reusing the published asset is safe.
- Publish pipeline is documented in `docs/PLUGIN_CATALOG_AUTOMATION.md:205-318`;
  rollback/incident notes at `:389-432`; asset hosting rules at `:433-465`.
  ADR-0019 rejects auto-publish and requires human approval (`:113-121`,
  `:184-197`).

### 1.2 Where a single failure blocks everything

1. `verify-lock` fails (lock unpinned, smoke image lock drift, any of the 10
   frozen schema-1 assets changed/missing) -> all 4 downstream jobs skip.
2. Any of the 10 native matrix rows fails -> `build-data-and-catalog` is skipped
   (`needs: build-native`, `:452`), no smoke, no publish.
3. `build-data-and-catalog` fails at any point — including `make gate`, apt
   install, one data archive recipe, manifest verification, CLI build, staging,
   smoke-catalog generation -> smoke and sign-publish skipped.
4. Any of the 17 smoke rows fails -> `sign-publish` skipped (`needs: [verify-lock,
   build-native, build-data-and-catalog, smoke]`, `:1175`). One distro row
   blocks publishing all engines.
5. `sign-publish` preflight/reproduction/determinism/signing/upload failure ->
   nothing published (fail-closed, correct). But there is no way to publish a
   green engine when another engine's data or smoke failed.

The only per-engine isolation today is inside the native build matrix
(`fail-fast: false`), and even there a failing row still poisons the run because
the next job requires all 10 artifacts.

### 1.3 Critical path and time sinks (estimates; run durations not yet baselined)

No hosted-run per-job durations are recorded in the repo (the 2.8.0 run
`51449613263` is cited only for outcome, ADR-0019 `:66-74`, runbook `:466-540`).
Estimates from job content and timeouts:

| Stage | Estimated wall | Why |
|---|---|---|
| `verify-lock` | 1-3 min | Lock validation, `gh api` release/asset pagination, legacy checks; frozen asset digests are usually available from API so no full legacy download |
| `build-native` (wall) | 25-60 min | 10 parallel rows; slowest is the largest double container build (RHVoice C++ and eSpeak NG with cross-arch toolchain and Go cgo); every row is built twice for determinism (`:378-407`); arm64 rows run on `ubuntu-24.04-arm` |
| `build-data-and-catalog` | 20-40 min | Serial: data input resolve + 4 data recipes (inside one container loop, `contrib/build/smoke/build_data_assets_container.sh:147`), long verify block, apt install, `make gate`, CLI build, staging + smoke catalog + pack/upload |
| `smoke` (wall) | 8-20 min | 17 parallel rows, but each builds an image and runs all 5 engines + 4 data flows + SSIP synthesis with a 10 s first-chunk bound (`docs/PLUGIN_CATALOG_AUTOMATION.md:520-524`) |
| `sign-publish` | 15-30 min | Rebuilds all 4 data sets again, full staged diff, native contract reconstruction, full unsigned catalog reproduction, Ed25519 sign, full CLI verification, release preflight (API pagination + asset checks), upload, post-verify; includes human approval wait |

Total wall for a full publish is roughly **1.5-2.5 h** (plus environment approval
wait); Actions minutes consumed are large on private repos (10 native builders x
2 builds, 17 smoke rows, serial gate + sign job). On a public repo runner minutes
are not billed, but queue time, wall time, flake exposure and blast radius still
matter.

Double work inherent to the current contract: native bundles are built twice
(correctness contract), data assets are built twice (stage + reproduction,
correctness contract), and every smoke row re-runs every engine.

## 2. Target design options

### 2.1 Desired-state model (the "2026/2027" version)

The clean mental model is **desired state (repo) vs published state (release)**
with a reconciler:

- **Desired state** per target `(engine, arch)` and data asset:
  - plugin version from engine source (`scripts/plugin_build_revisions.py:31-47`),
  - build revision pin in `plugins/build-revisions.json` (immutable once
    published, ADR-0019 Addendum 2),
  - upstream inputs and expected output digests/sizes from
    `plugins/upstreams.lock.json` (8 entries, 0 `needs_pin` validated locally;
    data/model entries carry expected outputs),
  - catalog metadata (versions, `min_voicego`, model assets, URLs) from the
    repo and lock,
  - builder recipes/scripts identity (implicitly covered by immutable version
    pins: a recipe change requires a new plugin/asset version, not a re-stamp).
- **Published state** = signed `plugin-index-v2.json` fetched from the
  `plugin-catalog` release, verified with `VOICEGO_PLUGIN_TRUST_KEY_B64`/key id,
  cross-checked with `SHA256SUMS` and release asset digests/sizes.

For **data assets and piper model assets** the comparison is exact without
building: lock expected outputs carry sha256/size (and URLs), which can be
compared directly to the published catalog descriptors. For **native bundles**,
the comparison is version + pin: same `(engine, plugin_version, revision)` means
the same immutable bytes (already published); a different source revision for an
already published version is forbidden, so any code change must bump the plugin
version. That makes "unchanged" cheap and sound.

### 2.2 Option (a): dispatch input `targets` / selective build+publish with base-index reuse

- Add allowlisted dispatch input(s): `targets` (e.g. `all` or comma list from
  `{rhvoice, espeak, espeak-ng, piper, newfon, data:<id>}`), optional `arches`
  (`all|amd64|arm64`).
- A **plan** job resolves targets: verifies signed base index, validates target
  names (allowlist, no shell interpolation — pass via env), checks that selected
  targets actually differ or were explicitly requested, requires pins for any
  target that builds, computes the reuse set (all other engines/assets) and
  records `base_index_sha256`.
- Build jobs are filtered by the plan matrix. Only selected engines build.
- **Catalog merge**: extend `build_plugin_catalog.py` with a verified base-index
  input (`--base-index PATH` or a verified base catalog object): for engines not
  in `--engines`, copy their `plugins[engine]` entry verbatim; for selected
  engines, build entries from local inputs as today; validate merged schema,
  references, and that every referenced artifact exists on the release with
  matching sha256/size (reused) or is newly built. Emit one complete index,
  signature, and `SHA256SUMS` covering the union (reused + new).
- Smoke: `smoke_install_2_8.sh` gains an engine filter (default all); selected
  engines run the full distro matrix, plus one canonical row per arch validates
  the **merged** catalog end-to-end (search/info/install of one unchanged engine
  and one changed engine).
- Sign-publish stays the single serialized, protected-environment pointer
  update: upload new immutable assets first (no-clobber), verify digests, then
  replace the mutable trio; re-check `base_index_sha256` before upload.

Trade-offs: strongest fit to the single-signed-index contract and the existing
immutability/determinism guarantees; requires a real change to the builder,
preflight, `verify_stage.py`, smoke script and workflow (the only option that
touches security-sensitive verification code, so it needs careful tests).
Best time savings for the common case (one engine or one data/model update):
native matrix shrinks to 1 engine x 1-2 arches, data build is skipped/limited,
smoke shrinks, and sign-publish reproduces only the changed target.

### 2.3 Option (b): fully parallel per-engine jobs with automatic partial publish

- Split data builds per engine, build everything in parallel, publish whichever
  targets pass while failed engines keep their base-index entries.

Trade-offs: even with per-engine jobs you still need the base-index merge and a
complete catalog rebuild/re-sign, so it does not avoid the hard part of (a). It
also changes the safety contract: today "any smoke failure blocks publish" and
approval happens after reviewing all stage results (ADR-0019 `:113-121`,
`:184-197`); auto-publishing the green subset from a batch weakens that review
boundary and makes what was published harder to reason about. Preferable
semantics: each engine update is its **own dispatch**; a failed dispatch
publishes nothing, leaving that engine at its previous catalog version naturally.
If a batch dispatch is requested, fail closed by default; an explicit
`publish_green: true` opt-in could be added later only as a protected-environment
decision.

### 2.4 Option (c): reusable workflow per engine (`workflow_call`)

- One `plugin-catalog-engine.yml` reusable workflow per engine (or an
  `engine` input), called by a thin orchestrator; each engine owns its build and
  smoke details; shared catalog merge/sign job at the end.

Trade-offs: good modularization and ownership boundary for many engines; but
GitHub reusable workflows + protected environment secrets + artifact passing add
indirection, and the shared catalog/signing job still needs (a)'s merge. It is
a Phase B packaging step, not a substitute for base-index merge, and not needed
for five engines today.

### 2.5 Option (d): watch auto-dispatches per changed engine

- `plugin-catalog-watch.yml` today is deliberately read-only (workflow header
  `:1-18`; runbook `:145-176`; reviewer report notes missing per-target
  dispatch and per-entry isolation). It already computes changed lock entries
  and opens/updates one tracking issue.

Trade-offs: auto-dispatching builds on upstream change burns runners before a
human has decided the bump is acceptable, and the ADR keeps upstream review and
publish manual. A low-risk middle ground: have the watch report emit an additive
`affected_engines` field and the suggested dispatch command in the issue; a human
then dispatches `targets=<engine>`. Auto-dispatch to secret-free build/smoke with
manual publish could be a later policy decision, not now.

### 2.6 Recommended architecture

Option (a) as the core, phased into (b)'s per-engine parallel jobs, with (c) as
later cleanup and (d) limited to advisory watch output. Invariants:

1. **One signed catalog index** containing all plugins; no schema change, no
   per-engine index. Untouched engine entries are byte-identical copies from the
   verified base index.
2. **Immutable assets are never rebuilt or overwritten.** A target is either
   rebuilt (and must produce bytes matching the pin) or reused from the release
   after digest/size verification.
3. **Signing/publish is one serialized critical section**, protected
   environment, human approval, base-index digest check (optimistic concurrency),
   immutable uploads first, mutable trio last.
4. **Per-target dispatch, fail-closed per dispatch.** A failed target publishes
   nothing; other engines are updated by their own dispatches.
5. **Global integrity checks stay global:** lock validation, smoke-image lock,
   frozen schema-1 assets (cheap, seconds), catalog schema and signature, merged
   cross-reference checks.

## 3. Compatibility and contract constraints

- **Single signed index:** `plugin-index-v2.json(.sig)` lists every plugin
  (`build_plugin_catalog.py:1192-1391`); clients fetch only this index. Partial
  updates must therefore produce a complete, correctly signed index; copying
  unchanged engine entries from the verified base index is the only way to keep
  them without rebuilding.
- **Immutability / no-clobber:** versioned archives accepted only when byte
  identical (`build_plugin_catalog.py:2337-2376`), uploads without `--clobber`
  (`:2427-2441`); only index/sig/`SHA256SUMS` are mutable. `SHA256SUMS` coverage
  is exact (`:2093-2114`) and remote metadata must be self-consistent
  (`:2223-2291`) — a partial publish needs reused assets represented by verified
  metadata (name, sha256, size) in `SHA256SUMS` and preflight, not just local
  files.
- **Frozen schema-1 fingerprint:** `verify-lock` (`:158-299`) and sign-publish
  preflight/post-verify pin release id `494053678` and asset ids/digests; stays
  global, never part of a target.
- **`min_voicego`:** per-engine/per-asset metadata inside the engine entry;
  merged entries preserve what the base index had. Note the 2.8.1 refresh
  intentionally drops `newfon` 0.4.0 and gates newfon 0.5.0 / espeak-ng 1.0.0 on
  `min_voicego: 2.8.1` (runbook `:340-352`); a later partial publish must not
  resurrect dropped versions — base-index copy is per engine entry, and explicit
  removal/update of an engine entry replaces the whole entry.
- **Build-revision pins:** pins are per `(engine, plugin_version)` and immutable
  once published (ADR-0019 `:260-267`). Reuse of a published asset is valid
  precisely because its bytes are pinned and reproducible; a planner must reject
  "same version, different pin" and "missing pin for a target".
- **Deterministic reproduction:** `sign-publish` reproduces staged content and
  byte-diffs (`:1261-1681`). For partial publish, reproduction must include the
  base index bytes as an input so that "same base + same target inputs yields the
  same merged index" is verifiable; the base digest must be recorded in publish
  state.
- **Preflight safety:** current preflight verifies every engine archive and all
  four data manifests exist in the signed catalog and in the manifests
  (`:2034-2134`), refuses unexpected assets, verifies sidecars and `SHA256SUMS`.
  Must be generalized from "all engines" to "base-reused + targeted" without
  weakening any check (every referenced asset verified by digest).
- **arm64 cost:** 10 native builds and 7 smoke rows exist to serve multi-arch
  catalog artifacts (ADR-0019 `:242-247`). A targeted dispatch should let a
  universal/upstream asset update (e.g. piper model metadata, which needs no
  native rebuild at all) skip arches entirely, and a single-engine change build
  only affected arches.
- **`make gate`** (`:855-858`) is a code-quality gate for the CLI/daemon that
  smoke and verification use; it is not per-engine and currently sits in the
  serial data/catalog job, where it adds wall time to every catalog publish.

## 4. Published state, safe ordering, rollback

### 4.1 Knowing what is already published and unchanged

Without rebuilding, the planner can determine:

1. Read `plugin-catalog` release assets; download `plugin-index-v2.json`,
   `.sig`, `SHA256SUMS`; verify signature with the configured trust key and
   schema; verify all referenced asset digests/sizes against release metadata (or
   `SHA256SUMS` + API digests).
2. Compare desired vs published:
   - **Native bundle target** `(engine, arch)`: desired version from engine
     source; unchanged iff published plugin version == desired version and pin
     exists and matches the published entry (same version cannot have a different
     pin). Otherwise stale -> rebuild. Same version with changed pin -> fail
     closed (must bump version).
   - **Data asset target** `(engine, asset id)`: desired sha256/size from lock
     expected outputs + data manifest recipe; unchanged iff published catalog
     descriptor matches sha256/size and manifest metadata; otherwise stale ->
     build only that engine's data.
   - **Model/upstream asset**: lock entry URL/sha256/size vs catalog artifact;
     unchanged iff identical; a metadata-only change needs no build, only catalog
     merge + re-sign.
   - **Frozen v1 assets:** always verify against inventory; never targets.
3. Outputs: build matrix (engines/arches/data sets), reuse list, `base_index_sha256`,
   and a human-readable diff summary. Optional `targets` narrows the plan and is
   validated against the allowlist; explicit uncanged target is allowed only for
   a forced re-verification (which still reuses byte-identical assets).

### 4.2 Safe partial publish ordering

1. `verify-lock` (global, read-only).
2. `plan` (read-only): verify base index, compute stale set + reuse set, record
   base digest and matrices.
3. Build selected targets only (native matrix filtered; data matrix filtered;
   CLI/gate in parallel if needed).
4. Stage complete tree: new outputs + reused asset metadata/entries from the
   verified base index. Merge catalog in the builder; run full contract
   verification over the merged tree; reproduce selected targets + merged index
   byte-for-byte.
5. Smoke: targeted engines across distro matrix; canonical merged-index smoke
   row(s) per arch over unchanged + changed engine.
6. Protected `sign-publish` (single, serialized):
   - re-read base index; **abort if `base_index_sha256` changed** (another
     publish landed) — fail closed, re-dispatch;
   - upload new immutable assets first without clobber; verify remote digests;
   - replace mutable trio (`plugin-index-v2.json`, `.sig`, `SHA256SUMS`) last,
     under the same optimistic check;
   - post-verify every referenced asset digest/size, frozen v1 unchanged,
     merged catalog verifies with built CLI.
7. Save the pre-publish trio (index, sig, `SHA256SUMS` and their digest) as a
   retained artifact `plugin-catalog-previous` and in the run summary.

### 4.3 Rollback

Because the catalog pointer is a single mutable trio, rollback is cheap and does
not touch immutable archives:

- Maintainer re-uploads the saved previous `plugin-index-v2.json`,
  `plugin-index-v2.json.sig`, `SHA256SUMS` with `--clobber` (or a small
  `--rollback-from ARTIFACT` maintainer helper); clients then see the previous
  catalog. Newly uploaded assets from the bad run remain unreferenced orphans and
  can stay (deleting immutable archives risks pinned installs).
- Never re-sign or reuse a published version to "fix" bad bytes; bump the
  version with a new pin, per existing incident notes
  (`docs/PLUGIN_CATALOG_AUTOMATION.md:389-432`).
- Concurrent dispatches: keep serialization at the publish critical section
  (workflow-level group today; if builds become concurrently dispatchable,
  move/add job-level concurrency on `sign-publish` and rely on the base-digest
  optimistic check). Never let two partial publishes merge from different base
  indexes.

## 5. Time, resource and implementation estimates

### 5.1 Implementation effort

| Phase | Content | Estimate |
|---|---|---|
| Phase 0 (optional now) | Read-only planner/status script (no workflow behavior change) or no code | 0.5-1 day |
| Phase A (2.9) | Allowlisted `targets`/`arches` dispatch; plan job; base-index merge in `build_plugin_catalog.py` (verified base input, reused metadata in `SHA256SUMS`, merged validation); preflight/reproduction/`verify_stage.py` generalized; engine-scoped smoke script + canonical merged smoke; sign-publish optimistic base check + previous-trio artifact; tests | 4-6 days (builder + verification is the bulk) |
| Phase A0 quick win | Move `make gate` + CLI build into a parallel job (or gate only when CLI/daemon inputs changed); no catalog contract change | 0.5-1 day |
| Phase B | Per-engine data build matrix jobs; reusable per-engine workflow; per-arch selection; parallel builds with serialized publish | 2-3 days |
| Phase C | Watch `affected_engines` advisory + suggested dispatch command; optional policy decision on secret-free auto-build; docs/ADR addendum | 1-2 days |

### 5.2 Expected wall-time and cost savings (estimated)

- Single native engine version bump (e.g. `rhvoice` only):
  - native matrix 10 -> 2 rows, data build skipped, smoke engine-scoped (plus
    canonical merged rows), sign-publish reproduces one engine only;
  - wall: roughly **15-30 min** vs 1.5-2.5 h; Actions minutes down ~70-85%.
- Data-only change (e.g. `espeak-ng-data`): no native rebuild at all; data job
  for one engine + smoke + sign: roughly **10-20 min**.
- Catalog/metadata-only change (e.g. piper universal model descriptor): no
  native or data rebuild; plan + merge + canonical smoke + sign: roughly
  **10-15 min**.
- Unchanged full dispatch (`targets=all` with no drift): plan detects everything
  unchanged; only a canonical merged-catalog smoke and re-sign (or no-op publish
  if index bytes identical) — minutes.
- Runner cost: on a public repo minutes are free but wall/queue/flake exposure
  drop proportionally; on a private repo the arm64 + 17-row smoke matrix is
  directly billed, so skipping unchanged engines and arches is the dominant
  saving.

### 5.3 Risks

- **Merge correctness / lost update:** partial publishes from stale base indexes
  could drop another engine's update. Mitigate with publish serialization +
  base-digest equality check + merged-catalog referential validation.
- **Verification softening:** preflight, `SHA256SUMS` coverage, frozen-v1 and
  determinism checks are security-critical. The merge mode must verify reused
  assets by digest against the release and never skip `SHA256SUMS` coverage;
  tests must include mutated/missing reused asset rejection.
- **Hidden divergence of unchanged engines:** after a partial update, the
  published catalog intentionally contains an older entry for untouched engines
  than the checked-out source (e.g. newfon 0.4.0 was published while repo has
  0.5.0). Docs and tests must not assume all engines match the worktree; tools
  should show "published vs repo" explicitly.
- **Input injection:** dispatch inputs are user-controlled strings; validate
  against a hard allowlist, bound length, pass via env, keep build stages
  secret-free, keep `plugin-catalog` environment approval, keep branch/tag
  guard.
- **Determinism reproduction with base index:** base index bytes become a build
  input; must be captured before build and pinned by digest through
  reproduction and signing.
- **Immutable asset accumulation:** release asset count grows; SDK/CLI keep old
  versions; ensure pagination limits (5000 in preflight) and consider an explicit
  retention policy only if the release approaches limits.
- **arm64 matrix cost:** keep targeted `arches` so amd64-only changes do not pay
  arm64 runners.
- **Flake exposure:** the piper 10 s first-chunk conformance bound is a known
  flake source under load (`docs/PLUGIN_CATALOG_AUTOMATION.md:520-524`);
  engine-scoped smoke reduces how many rows can block a publish but does not fix
  the bound itself.

## 6. Recommendation for this line (2.8) vs 2.9

### Decision

- **2.8 line now: no structural change to `plugin-catalog-publish.yml`.** The
  2.8.1 refresh changes (espeak-ng, newfon 0.5.0, arm64 rows, 17-row smoke matrix,
  build-revision pins) have not yet run on hosted runners (runbook `:540-546`);
  the next action should be to get that workflow green and measure real per-job
  durations. Modifying the publish path before that (a) risks the pending 2.8.1
  publish, (b) invalidates the one green full-run baseline we need to compare
  targeted publishes against.
- **If the owner wants a concrete step in 2.8:** allow only a read-only planner /
  status script (`scripts/plugin_catalog_plan.py`, no workflow job or a
  non-blocking summary) that prints stale vs unchanged engines from the signed
  published index, repo pins and lock. Low risk, immediately answers "what would
  actually need rebuilding", and is the Phase A foundation. No signing, upload,
  or publish behavior change.
- **2.9: implement Phase A (targeted dispatch + base-index merge), then Phase
  B (parallel per-engine data/reusable workflow) and the Phase A0 gate/CLI
  parallelization quick win.** Record the merge contract as an ADR-0019 Addendum
  3 when approved (single signed catalog stays; base-index reuse metadata in
  `SHA256SUMS`; per-target dispatch; optimistic base check; previous-trio
  rollback artifact).

### Files/jobs to edit for Phase A (when approved)

1. `scripts/build_plugin_catalog.py` — add verified `--base-index` (or base
   catalog) support: copy untouched engine entries verbatim, validate merged
   schema/references, represent reused assets in `SHA256SUMS` and publish
   metadata verification; keep `--require-pinned-revisions` for targeted engines;
   keep exact local/remote metadata invariants and no-clobber.
2. `contrib/build/smoke/verify_stage.py` (and preflight block in
   `.github/workflows/plugin-catalog-publish.yml:1999-2366`) — validate
   target subset + reused entries/assets instead of hardcoded all-engine loops;
   verify every reused asset digest/size on the release.
3. New `scripts/plugin_catalog_plan.py` — fetch/verify signed published index,
   compare with pins/lock/expected outputs, validate allowlisted `targets` and
   `arches`, emit build matrix + reuse set + `base_index_sha256` (+ optional
   `affected_engines` for watch).
4. `.github/workflows/plugin-catalog-publish.yml` — `workflow_dispatch` inputs
   (`targets`, `arches`; strict validation in `verify-lock`/plan, default `all`);
   plan job; filtered `build-native` matrix from plan; split data build by engine
   (matrix from plan); remove hardcoded counts/lists (`:471-487`, `:496-524`,
   `:869-978`, `:1201-1260`, `:1600-1681`, `:2367-2664`); smoke job uses plan;
   `sign-publish` consumes plan outputs, checks base digest, uploads immutable
   first, keeps protected env, saves previous trio artifact; move `make gate` +
   CLI build to a parallel job.
5. `scripts/smoke_install_2_8.sh` — add engine filter (default all) and a
   canonical merged-catalog check; negative glibc row only when a bundle target
   is built.
6. `scripts/build_plugin_catalog.py` / `scripts/plugin_catalog_plan.py` tests and
   a merge-mode local e2e (ephemeral key + simulated local release metadata) —
   determinism, merge byte identity, SHA256SUMS coverage, reject missing/mutated
   reused assets, reject base-index drift, reject unknown targets, reject
   same-version changed pin.
7. Docs: `docs/PLUGIN_CATALOG_AUTOMATION.md` (targeted publish procedure,
   rollback artifact, published-vs-repo semantics), ADR-0019 Addendum 3.

### Acceptance criteria

1. `targets=rhvoice` (bumped version) builds only rhvoice x 2 arches, no data
   build, engine-scoped smoke + canonical merged smoke; published index differs
   only in the rhvoice entry; every other engine entry is byte-identical to the
   base index; all reused assets unchanged on the release.
2. `targets=data:espeak-ng-data` builds only that data set, no native builds.
3. Metadata/model-only target builds no native/data archives and publishes a
   new signed index with verified `SHA256SUMS` covering reused + new assets.
4. `targets=all` with no drift produces no rebuilds and a byte-identical index
   (or a clean "nothing to publish" no-op); full rebuild path with `all` still
   reproduces the current all-engine output byte-for-byte.
5. Preflight/verify/stage fail closed on: missing or mutated reused asset,
   changed base index digest, missing/malformed pin, unknown target, frozen v1
   mutation, SHA256SUMS coverage mismatch, unsigned/tampered base index.
6. Concurrent publish race: second run aborts on base digest mismatch without
   writing any mutable pointer.
7. Rollback from the saved previous trio restores the exact previous catalog
   bytes and verifies with the released CLI.
8. `smoke_install_2_8.sh` default behavior (no filter) is unchanged; filtered
   mode still validates the merged catalog and installs changed + unchanged
   engines on the canonical row.
9. Hosted-run timing baseline is recorded: compare 2.8.1 full run durations
   against a targeted single-engine run; acceptance is a measured wall-time
   reduction of >= 5x for a single-engine update with zero skipped safety checks.

## Evidence index

- `.github/workflows/plugin-catalog-publish.yml`: `:24-32` (dispatch, concurrency),
  `:47-299` (`verify-lock`), `:301-447` (`build-native`, matrix `:312-324`,
  double build `:378-407`), `:449-1070` (`build-data-and-catalog`, hardcoded
  counts `:471-487`, all-engine data `:496-524`, gate `:855-858`, staging
  `:869-978`), `:1072-1171` (`smoke`), `:1173-1222` (`sign-publish` setup),
  `:1231-1681` (data/catalog reproduction), `:1999-2366` (preflight),
  `:2367-2666` (publish), `:2668-2869` (post-verify).
- `scripts/build_plugin_catalog.py`: `:226-394` (CLI args), `:1192-1391`
  (`build_catalog_doc`), `:2068-2114` (`_verify_publish_metadata`),
  `:2223-2291` (`_verify_remote_publish_metadata`), `:2293-2441`
  (`publish_catalog`).
- `scripts/plugin_build_revisions.py:1-47`, `plugins/build-revisions.json`,
  `plugins/upstreams.lock.json` (validated: 8 entries, 0 `needs_pin`).
- `scripts/smoke_install_2_8.sh:209-225` (all-engine smoke loop),
  `contrib/build/smoke/build_data_assets_container.sh:147`.
- `docs/adr/0019-plugin-assets-contract.md:113-121`, `:184-197`, `:242-247`,
  `:260-267`; `docs/PLUGIN_CATALOG_AUTOMATION.md:145-176`, `:205-318`,
  `:336-432`, `:466-552`; `docs/reports/2026-12-24-reviewer-catalog-watch.md:308-322`.
