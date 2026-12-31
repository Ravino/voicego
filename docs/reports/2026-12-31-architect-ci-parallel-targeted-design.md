# Parallel and targeted CI design for voicego and external engine repos on GitHub Actions

- Date: 2026-12-31
- Author: architect
- Status: Design and research only. No workflow, script, repository setting or release was modified. Read-only analysis; temp files under `tmp/ghdocs/`.
- Related: ADR-0023 `docs/adr/0023-ci-parallel-targeted-pipelines.md`; ADR-0019 `docs/adr/0019-plugin-assets-contract.md` (Addenda 1-2); ADR-0021 `docs/adr/0021-external-engine-repositories-granit-pilot.md`; `docs/PLUGIN_CATALOG_AUTOMATION.md`; `docs/reports/2026-12-24-architect-catalog-publish-independence.md`; `tmp/voices-port/reports-private/2026-12-27-perfengineer-actions-cost-optimization.md`; `tmp/publish-pipeline-analysis/`; official GitHub docs fetched 2026-12-31 (URLs in §1.8, raw sources in `tmp/ghdocs/`).

## TL;DR

The current 73-minute publish run is one manual all-engine transaction that rebuilds a 6.8 GiB catalog (201 release assets, 7,269,400,083 bytes measured) several times and copies ~31 GiB of artifacts serially. The repository is public, so standard GitHub-hosted runner minutes are free; the real costs are 20-job concurrency, 14 GB runner disks, queueing, and wall time.

Recommended target:

1. One secret-free **plan** job per pipeline (late-bound from the verified published index, lock, pins and changed paths) that emits allowlisted matrices and a `base_index_sha256`.
2. A **single signed catalog index** updated incrementally: build only changed `(engine, arch)` / data targets in parallel via reusable workflows, merge untouched entries byte-for-byte from the verified base index, keep versioned assets immutable (no-clobber + pins) and the mutable trio (`plugin-index-v2.json`, `.sig`, `SHA256SUMS`) replaced last in one protected `plugin-catalog` job with an optimistic base-digest check and previous-trio rollback artifact.
3. A **monorepo CI orchestrator** with a `changes` planner job and a reusable per-engine build workflow: a zarya-only PR builds/tests/smokes zarya only; core PRs keep the existing suite; a stable `ci-summary` check avoids the path-filter "Pending" trap.
4. **Watch becomes an auto-bump pipeline**: scheduled poll (plus optional `repository_dispatch` from engine repos) detects upstream releases, generates a reviewed pin/version bump PR via a scoped GitHub App token, and a pin-bump merge triggers a targeted publish that still stops at the protected signing environment. Signing key never leaves the signing job.

Expected: single-engine bump 12-18 min wall (~30-45 job-min) vs 73.2 min / 197.6 job-min today; full optimized run 25-35 min; plugin-only PR 3-5 min vs 6-7 min; plugin test jobs unchanged. No bake-off is needed; measure the staged rollout against the recorded baseline.

## 1. GitHub Actions capabilities and caveats (docs-confirmed 2026-12-31)

All facts below were checked against docs.github.com (and `github/docs` markdown sources); URLs are in §1.8. "Confirmed" means present in the current official docs on the fetch date; docs change, so re-check before implementing a gate that depends on a specific limit.

### 1.1 Triggers and path filtering

- `push` and `pull_request` path filters compare **changed files**: `push` uses two-dot diffs (new branches compare against the parent of the deepest pushed commit's ancestor); `pull_request` uses three-dot diffs (topic branch vs its last sync point with the base). "Path filters are not evaluated for pushes of tags."
- `paths` and `paths-ignore` are **mutually exclusive for the same event**; to include and exclude use `paths` with `!` negations, and at least one positive pattern is required. Branch and path filters are ANDed.
- Filter limits: >1,000 commits in a push or a diff-generation timeout makes the workflow **always** run; if a diff exceeds 3,000 files and matching files are not in the first 3,000 returned, the workflow **will not** run (docs version-gate 3,000 vs legacy 300); no files changed means no run.
- **Skipped check trap:** if a workflow is skipped by path filtering, branch filtering, or a commit-message skip, "checks associated with that workflow will remain in a 'Pending' state" and required checks block merge. Use an always-triggered workflow with a cheap planner/summary job for required checks; do not use workflow-level `paths` filters on required workflows.
- `pull_request`: default activity types are `opened`, `synchronize`, `reopened`; no run while the PR has a merge conflict; `GITHUB_SHA` is the merge commit on `refs/pull/N/merge`. Fork PRs get a read-only `GITHUB_TOKEN`, no secrets, and need maintainer approval for first runs; Dependabot PRs are treated like fork PRs.
- `push` mass-push limits: no events when >5,000 branches are pushed at once, or >3 tags at once.
- `schedule`: shortest interval 5 minutes; runs only on the default branch's latest commit; may be delayed under high load (notably the top of every hour), and queued jobs may be dropped; in a **public** repository, scheduled workflows are auto-disabled after 60 days without repository activity; default timezone UTC (IANA timezone supported).
- `workflow_dispatch`: workflow file must exist on the default branch; after one run, API/CLI may dispatch any branch/tag; inputs support `boolean`, `choice`, `number`, `environment`, `string`; current limits are **25 top-level properties** and **65,535 characters** payload; `github.event.inputs` values are all strings while `inputs` preserves declared booleans (numbers remain strings).
- `repository_dispatch`: default-branch event; workflow file must exist on default branch; `event_type` ≤100 characters; `client_payload` ≤10 top-level properties and <64 KB (events page states 65,535 characters); no branch target input; payload is untrusted input.
- `workflow_run`: runs on the default branch and "is able to access secrets and write tokens even if the previous workflow was not"; docs warn about untrusted code/cache poisoning; supports `branches` filter on the triggering workflow; **cannot chain more than three levels**; can download artifacts from the triggering run.

### 1.2 Triggering workflows from workflows, reusable workflows

- Events triggered by `GITHUB_TOKEN` do **not** create new runs, except `workflow_dispatch` and `repository_dispatch`. A `GITHUB_TOKEN` push does not trigger `push` workflows. PRs created/updated by `GITHUB_TOKEN` produce `opened`/`synchronize`/`reopened` runs in **approval-required** state. Docs recommend a GitHub App installation token or PAT when automation must trigger events.
- REST token scopes: Create a workflow dispatch event needs fine-grained **Actions: write** (classic: `repo`); Create a repository dispatch event needs fine-grained **Contents: write** (classic: `repo`).
- Reusable workflows (`on: workflow_call`): called directly as a job (`jobs.<id>.uses`), not from steps; caller key allowlist is `name`, `uses`, `with`, `secrets`, `secrets.inherit`, `strategy`, `needs`, `if`, `concurrency`, `permissions`, `cache-mode`. Local `./.github/workflows/...` resolves in the same repository/commit as the caller.
- Nesting: up to **10 levels** of workflows and **50 unique reusable workflows** from one top-level file (GitHub.com/GHEC; GHES has 4/20). Workflow-level `env` is not propagated into or out of the called workflow; pass via inputs/outputs/`vars`.
- Permissions: if the caller job omits `permissions`, the called workflow receives the default `GITHUB_TOKEN` permissions; permissions passed from the caller **can only be downgraded**, never elevated; nested chains can only stay equal or stricter. The called workflow always receives `github.token`/`secrets.GITHUB_TOKEN`; `github` context reflects the caller. Secrets are explicit or `secrets: inherit` (same org/enterprise). Runner assignment and billing belong to the caller.
- Concurrency gotcha: a called workflow uses the caller's `github.workflow` name; identical `concurrency.group` values with `cancel-in-progress: true` in caller and callee cancel the caller.

### 1.3 Binding model: early vs late binding

- Early/at-trigger: `on:` triggers and filters; workflow file must exist on default branch for `schedule`/`workflow_dispatch`/`repository_dispatch`/`workflow_run`; reusable `uses:` path; static `permissions`. Dispatch inputs are fixed at dispatch time.
- Late-bound at runtime: job outputs are strings; `strategy.matrix: ${{ fromJSON(needs.plan.outputs.matrix) }}` is the documented pattern for a dynamic matrix from a prior job; `jobs.<id>.if` sees `github`, `needs`, `vars`, `inputs`; `jobs.<id>.with` sees `needs`/`strategy`/`matrix`/`inputs`/`vars`; `jobs.<id>.environment` sees `github`/`needs`/`strategy`/`matrix`/`vars`/`inputs`; `jobs.<id>.runs-on` sees `github`/`needs`/`strategy`/`matrix`/`vars`/`inputs` (not `env`); `jobs.<id>.strategy` sees `github`/`needs`/`vars`/`inputs`.
- Not late-bound: workflow-level `concurrency.group` accepts only `github`, `inputs`, `vars` (so a planner output cannot name the group); workflow triggers cannot depend on repository/release state; expressions are not available in `uses:`.
- Environment secrets are resolved at job start and only after protection rules (e.g., required reviewers) pass. Job outputs from matrix jobs are not a reliable aggregation point; emit plan outputs from a single non-matrix job.
- `matrix` limit: **256 jobs per workflow run** (hosted and self-hosted); `include`/`exclude`, `max-parallel`, `fail-fast` supported. An empty matrix is a validation hazard: guard the matrix job with a boolean output from the planner.

### 1.4 Concurrency, runners, limits, billing

- Concurrency: one running and one pending per group by default; a newly queued run replaces the existing pending run (`queue: single`, default); `queue: max` allows up to 100 pending; `cancel-in-progress: true` cancels the running member. Group names are case-insensitive; FIFO ordering is not guaranteed. Job-level concurrency is supported.
- Limits: 6 h/job on GitHub-hosted (5 days self-hosted), 35 days/workflow run including wait/approval, 50 re-runs, 500 KB workflow file, 1,500 trigger events/10 s/repo, 500 queued runs/10 s, 50,000 check runs/check suite, 1,000 `GITHUB_TOKEN` REST requests/hour/repository. Concurrent standard jobs: Free 20, Pro 40, Team 60, Enterprise 500 (macOS 5/5/5/50; larger runners on Team/Enterprise 1,000).
- Hosted runners: public repo standard Linux x64 and arm64 are **4 vCPU, 16 GB RAM, 14 GB SSD**; private repo Linux x64/arm64 are **2 vCPU, 8 GB RAM, 14 GB SSD**. `ubuntu-slim` is 1 vCPU / 5 GB / 15 min max job. Larger runners exist on Team/Enterprise.
- Billing: included compute is a dollar allowance, not fixed minutes — Free $12 (~2,000 Linux 2-core minutes at $0.006/min), Pro/Team $18 (~3,000), Enterprise Cloud $300 (~50,000). Rates: Linux 2-core x64 $0.006/min, Linux 2-core arm64 $0.005, Windows $0.010, macOS $0.062. **Standard hosted runners are free for public repositories** (larger runners are billed even on public repos); self-hosted runners are free. Storage: artifacts share the Packages allowance ($0.25/GB-month overage); cache has a separate 10 GB/repo allowance ($0.07/GB-month above). The perf audit notes public-repo artifact storage is not billed (`tmp/voices-port/reports-private/2026-12-27-perfengineer-actions-cost-optimization.md` §4.5).

### 1.5 Caching and artifacts

- `actions/cache`: default 10 GB/repo (user-owned repos can configure up to 10 TB); entries unused for >7 days are evicted; when full, eviction is oldest-last-access-first; key ≤512 characters; contents are immutable (change requires a new key); cache version includes `path` and compression tool metadata. Restore order: exact key (current branch) → key prefix → `restore-keys` prefixes (most recent) → repeat on default branch. PR runs may restore base-branch caches and cannot restore child/sibling branch caches; a PR merge-ref cache is only restorable by re-runs of that PR. Only trusted triggers (`push`, `workflow_dispatch`, `repository_dispatch`, `delete`, `registry_package`, `page_build`, `schedule`) can write default-branch caches; `cache-mode` is `read|write|write-only|none` and propagates to called workflows as a cap. Rate limits: 200 uploads/min, 1,500 downloads/min, 400 deletes/min per repo.
- Artifacts (`actions/upload-artifact@v4` / `download-artifact@v4`): artifacts are **immutable** and names are per-run unique; `overwrite: true` replaces with a new ID; **500 artifacts per job**; default retention 90 days, configurable via `retention-days` within the repo/org/enterprise limit; upload returns a SHA-256 `digest`, download validates it; cross-run/repo download requires `run-id` plus a token with `actions:read`. Artifact bytes count toward storage quotas; public standard compute is free.

### 1.6 Permissions, environments, OIDC, release immutability

- `GITHUB_TOKEN`: per-job installation token, expires when the job ends (max 6 h hosted); new repos default to restricted (read-only `contents`/`packages`) unless org/enterprise sets otherwise. Specifying `permissions` sets all unlisted scopes to `none`; `write` includes `read`. Fork PR runs downgrade write permissions to read-only. Reusable callees cannot elevate.
- Environments: required reviewers (up to 6 users/teams, one approval needed; optional prevent-self-review), wait timer 1-43,200 minutes (not billable), deployment branches/tags matched against `GITHUB_REF` (wildcards do not match `/`; branches and tags configured separately), admin bypass allowed by default but can be disabled, custom GitHub App protection rules. Environment secrets are available only to jobs referencing the environment and only after protection rules pass. On Free/Pro/Team, required reviewers/wait timers/environment secrets are public-repo only (the repository is public). A workflow referencing a nonexistent environment creates it with no protection rules until an admin configures it.
- OIDC: jobs with `id-token: write` receive a short-lived JWT; cloud providers exchange it for a per-job credential via trust conditions on `sub`/claims. Not a substitute for GitHub release write (use `GITHUB_TOKEN`); useful later to move the Ed25519 key into cloud KMS/HSM.
- Release assets and immutability: release assets can be replaced by anyone with write access (current `plugin-catalog` pointer trio relies on this). GitHub's **immutable releases** (repo or org setting, applies to future published releases; draft → attach assets → publish) lock the tag and all assets against modification/deletion, auto-generate a release attestation, and prevent tag-name reuse after deletion; title/notes/pre-release/latest remain editable. Enabling it repo-wide would break the fixed `plugin-catalog` release pointer trio.
- Protected tags/branches: rulesets can restrict tag/branch creation, updates and deletion; merge queue requires workflows to include the `merge_group` event or required checks are not reported and merge fails.

### 1.7 Capability summary table

| Capability | What is confirmed | Design consequence |
|---|---|---|
| `on.push.paths` / `paths-ignore` | Two-dot diff; tags ignored; >1,000 commits always run; >3,000 files may skip silently; mutually exclusive | Fine for non-required push triggers (publish on pin bump); not for required PR checks |
| `on.pull_request.paths` | Three-dot diff; skipped required checks stay Pending | Use always-run planner job + summary check |
| `workflow_call` | 10 levels/50 unique; caller-only downgrade; no env propagation; matrix + `uses` supported; github context = caller | Secret-free reusable `engine-build`/`data-assets`; keep signing top-level |
| `workflow_dispatch` inputs | ≤25 props, ≤65,535 chars; types; file on default branch | Small allowlisted `targets`/`arches`/`mode`; validate in plan |
| `repository_dispatch` | Contents: write token; ≤10 props / <64 KB; default branch only | Optional cross-repo release fast path; validate payload against lock |
| `workflow_run` | Default branch; secrets/write tokens; 3-level chain | Not used for signing (untrusted-code risk) |
| Dynamic matrix | `fromJSON(needs.<job>.outputs.matrix)`; 256-job limit | Planner job emits matrices; guard empty matrices |
| Concurrency | One running + one pending (default); `queue: max` 100; job-level | Serialize publish workflow, base-digest check in sign job |
| Cache | 10 GB/repo, 7-day idle eviction, immutable, prefix restore | Cache lock-pinned upstream archives by digest; never executables |
| Artifacts | v4 immutable, 500/job, 90-day default, digest | Small catalog contract + per-target artifacts; no archive duplication |
| Environments | Reviewers, prevent self-review, branch/tag rules, secret only after approval | Signing key only in `plugin-catalog` env; restrict to `main`; disable admin bypass |
| Immutable releases | Repo-wide, locks tag+assets | Do not enable; use versioned no-clobber assets + signatures |
| OIDC | Per-job short-lived JWT, cloud trust | Future KMS/HSM signing; no long-lived PEM in repo |
| Billing/limits | Public standard runners free; Free 20 concurrent; 14 GB SSD; 6 h/job; 256 matrix | Target builds/smoke; keep per-image smoke rows; slim artifacts |

### 1.8 Sources

- Workflow syntax (paths, matrix, permissions, concurrency): https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax
- Events that trigger workflows (`push`, `pull_request`, `schedule`, `workflow_dispatch`, `repository_dispatch`, `workflow_run`, `workflow_call`): https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows
- Triggering a workflow from a workflow: https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow
- Reusing workflow configurations: https://docs.github.com/en/actions/reference/workflows-and-actions/reusing-workflow-configurations
- Contexts availability and expressions (`fromJSON`): https://docs.github.com/en/actions/reference/workflows-and-actions/contexts, https://docs.github.com/en/actions/reference/workflows-and-actions/expressions
- Caching: https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching
- Artifacts: https://docs.github.com/en/actions/tutorials/store-and-share-data and https://github.com/actions/upload-artifact (README limits)
- Limits: https://docs.github.com/en/actions/reference/limits
- Hosted runners: https://docs.github.com/en/actions/reference/runners/github-hosted-runners
- Environments: https://docs.github.com/en/actions/reference/workflows-and-actions/deployments-and-environments
- `GITHUB_TOKEN` and OIDC: https://docs.github.com/en/actions/concepts/security/github_token, https://docs.github.com/en/actions/concepts/security/openid-connect
- Billing: https://docs.github.com/en/billing/concepts/product-billing/github-actions
- REST dispatch permissions: https://docs.github.com/en/rest/actions/workflows#create-a-workflow-dispatch-event, https://docs.github.com/en/rest/repos/repos#create-a-repository-dispatch-event
- Immutable releases: https://docs.github.com/en/code-security/concepts/supply-chain-security/immutable-releases and https://docs.github.com/en/code-security/how-tos/secure-your-supply-chain/establish-provenance-and-integrity/prevent-release-changes
- Raw markdown snapshots used for exact wording: `tmp/ghdocs/` (workflow-syntax, events, reusing-workflow-configurations, contexts, expressions, dependency-caching, trigger-a-workflow) and `tmp/ghdocs/paths1..5.md`.

## 2. Current state: measured baseline

Repository: `Ravino/voicego`, public, default branch `main`, current head `3fb9a79` (adds tremola; 13 engine plugins × 2 arches = 26 native rows now).

Measured green publish run `52832296402` (2026-12-30, head `2b49da9`, 12 engines): wall **73.2 min** (20:19:52-21:33:07 UTC), **48 jobs**, **197.6 job-min** (from `tmp/publish-pipeline-analysis/jobs-52832296402.json`):

| Group | Jobs | Job-min | Notes |
|---|---:|---:|---|
| native bundle | 24 | 68.1 | 12 engines × 2 arches, 1.1-4.7 min each; queue limited by 20 concurrent jobs |
| smoke | 17 | 50.0 | 10 amd64/arm64 images + negative rows; 2.2-4.7 min per row after slim artifact |
| gate / data / unsigned catalog | 1 | 18.8 | runs 5 data recipes + `make gate` + catalog build |
| reproduce / verify unsigned | 1 | 18.6 | re-derives data + catalog |
| sign / verify / publish | 1 | 17.9 | protected env; re-derives data + catalog before signing |
| data assets / piper-streaming | 1 | 11.3 | split ONNX build; starts at t≈0, dominates pre-gate path |
| quality gate | 1 | 6.6 | `make gate` |
| piper-streaming tests | 1 | 6.2 | waits for all native + data jobs, then runs |
| lock pins / smoke image matrix | 1 | 0.1 | matrix emitter |

Critical path: `verify-lock` (0.1) → data-assets piper-streaming (11.3) → piper tests (6.2) → gate/catalog (18.8) → reproduce/verify (18.6) → sign-publish (17.9) ≈ 73 min. Smoke ran in parallel with reproduce. 

Published `plugin-catalog` release measured 2026-12-31: **201 assets, 7,269,400,083 bytes (6.77 GiB)**. Perf audit (`tmp/voices-port/reports-private/2026-12-27-perfengineer-actions-cost-optimization.md` §2.4): the single `plugin-catalog-build` artifact was **1,747,738,077 bytes**, containing ~510 MB data archives duplicated in `stage/data-assets` and `stage/catalog`, 5 piper models (~325 MB, smoke uses one ~65 MB), and bundles; all 17 smoke jobs, reproduce and sign downloaded it. The publish run is all-engine and has no dispatch inputs (`plugin-catalog-publish.yml:29-30`); it deliberately does not run on push/PR (`docs/PLUGIN_CATALOG_AUTOMATION.md:166`).

Other pipelines:

- `ci.yml` (`ci.yml:51-70`): `pull_request` unfiltered, `push` main with docs-only `paths-ignore`, dispatch options. 11 required jobs + 2 optional; measured 6.3-7 min wall / 21.6 job-min (`race` 6.9 min critical, `newfon native` 6.0 min); no per-plugin targeting. A zarya-only PR runs the full core suite.
- `release.yml` (`release.yml:139-164`): `push` tags `voicego-v*` + dispatch; ~7 min wall (verify→packaging→publish), tag-driven, not affected by plugin commits.
- `plugin-catalog-watch.yml`: weekly schedule + dispatch; read-only; opens/updates one `plugin-catalog-watch` issue (`plugin-catalog-watch.yml:1-45,180-324`); `scripts/plugin_upstreams.py watch` already reports per-entry `changed`, `observed_ref`, `assets_added/removed/changed`, `needs_pin_artifacts/inputs` (`scripts/plugin_upstreams.py:1379-1386`), but never updates lock/pins or triggers builds.

## 3. Target architecture

### 3.1 Invariants

1. **One signed catalog index** (`plugin-index-v2.json` + `.sig` + `SHA256SUMS`) listing every plugin; no per-engine index and no schema change. Untouched engine entries are byte-identical copies from the verified base index.
2. **Versioned assets are immutable**: once published, an asset name/digest is never rewritten. New bytes require a new plugin/asset version and a new `build-revisions.json` pin. The only mutable objects are the three catalog pointer files.
3. **One serialized signing critical section** in the protected `plugin-catalog` environment, with required reviewers, base-index optimistic concurrency check, immutable uploads first, mutable trio last, previous-trio rollback artifact.
4. **Per-target dispatch, fail-closed**: a failed target publishes nothing; other targets update via separate dispatches. Global checks (lock/schema/frozen schema-1 inventory/signature) always run.
5. **Build/test/smoke jobs are secret-free** (`contents: read`); only the signing job sees the environment and key. Auto-update never has signing capability.
6. **The run computes its plan late** from verified repository and release state; caller inputs are allowlisted hints only.

### 3.2 Workflow map

| Workflow | Trigger | Purpose | Secrets/env |
|---|---|---|---|
| `.github/workflows/ci.yml` (modified) | `pull_request` unfiltered; `push` main (`paths-ignore` docs only); `workflow_dispatch` | Monorepo orchestrator: `changes` planner; core jobs only if core/shared changed; per-engine CI matrix calling reusable `engine-build.yml`; stable `ci-summary` required check | `contents: read`; no secrets |
| `.github/workflows/engine-build.yml` (new, `workflow_call`) | Called by CI and publish | Build native bundle/test/conformance/smoke/audit for one engine (and arch), optional artifact upload `native-<engine>-<arch>` | `contents: read`; no secrets; `cache-mode` capped by caller |
| `.github/workflows/data-assets.yml` (new, `workflow_call`) | Called by publish (and optional CI) | Build/download/verify one data or model target; upload `data-<target>` | `contents: read`; no secrets |
| `.github/workflows/plugin-catalog-publish.yml` (modified) | `workflow_dispatch` (`targets`, `arches`, `mode`); `push` main on pin/metadata paths | Plan → targeted builds/data → assemble merged catalog → filtered smoke + reproduce → protected sign/publish | Sign job only: `environment: plugin-catalog`, `contents: write`, `VOICEGO_PLUGIN_SIGNING_KEY_PEM` |
| `.github/workflows/plugin-catalog-watch.yml` (modified) | `schedule` (e.g. every 6 h at :17); `workflow_dispatch`; optional `repository_dispatch: [engine-release]` | Read-only upstream watch; issue audit log; eligible auto-bump PR via App token | Watch: `contents: read`; auto-bump: scoped App token (`contents: write`, `pull-requests: write`), no signing key |
| `.github/workflows/release.yml` (unchanged) | `push` tags `voicego-v*`; `workflow_dispatch` | Core CLI/daemon release; path filters do not apply to tags | Existing `contents: write`; release tag ruleset recommended |

Why not per-plugin caller workflows (`on.push.paths` per engine): each caller would need `paths` triggers and `uses:` a reusable workflow; a PR touching only zarya would skip the core workflow, leaving required checks Pending unless every workflow is required or a separate always-run aggregator exists; 13+ caller files duplicate triggers and drift from metadata; and a shared-file change (e.g. `pkg/sdk/engine`) cannot express "all engines" cleanly without running all callers. A single always-run orchestrator with a planner job costs ~10-15 s per PR and preserves a stable required check. Per-plugin callers remain a reasonable Phase 3 option only if plugins move to separate repositories.

### 3.3 Monorepo change planner and targeted CI

Add `scripts/ci_target_plan.py` (stdlib; unit-tested) reading event metadata (`GITHUB_EVENT_NAME`, base/head SHAs, PR base sha), `plugins/upstreams.lock.json`, `plugins/build-revisions.json`, and `scripts/plugin_catalog_metadata.py` registries. It runs `git diff --name-status` (three-dot `base...head` for PRs; two-dot for pushes; zero/missing base or >1,000 commits → full fallback) and emits JSON outputs: `core`, `all_plugins`, `engine_matrix` (list of `{engine, arch, runner}`), `data_matrix`, `workflow_tests`, `docs_only`, `reason`.

Mapping rules:

| Changed path | Targets |
|---|---|
| `cmd/voicego-engine-<name>/**`; lock entries whose `engine.name == <name>` or id starts `<name>-`; `build-revisions.json` key `<name>`; per-engine scripts (`scripts/*_<name>*`, `scripts/<name>_smoke.sh`); metadata registry `<name>` | engine `<name>` (both arches for CI; publish plan decides arch targets) and its data assets |
| `cmd/voicegod/**`, `cmd/voicego/**`, `internal/**`, `plugins/output/**`, `pkg/**` (non-engine SDK), `configs/**`, `contrib/**`, `packaging/**`, `Makefile`, `go.mod/go.sum` | core |
| `pkg/sdk/**`, `pkg/api/**`, `internal/pluginmgr/**`, `go.mod/go.sum` | core + all plugins (shared contract) |
| lock data/model entries (`granit-voice-packs`, `piper-models`, `piper-streaming-models`, …) | matching data target(s), plus owning engine if bundle inputs changed |
| `scripts/plugin_catalog_metadata.py`, `scripts/build_plugin_catalog.py`, `scripts/plugin_upstreams.py`, `contrib/build/smoke/**` | catalog/workflow test suite + catalog plan dry-run; engines resolved by the publish planner, not blindly all |
| `.github/workflows/**`, `scripts/test_*workflow*.py` | `python-stdlib-tests` + planner self-check |
| `docs/**`, `**/*.md`, `LICENSE` | none (`docs_only`); summary still reports success |

CI job wiring:

- `changes` job (ubuntu-24.04, single job, `contents: read`, outputs the planner JSON).
- Existing core jobs gain `if: needs.changes.outputs.core == 'true'` (or `workflow_tests == 'true'` for python suites); unchanged commands.
- New job `engine-ci`: `needs: changes`, `if: needs.changes.outputs.has_engines == 'true'`, `strategy: {fail-fast: false, matrix: ${{ fromJSON(needs.changes.outputs.engine_matrix) }}}`, `uses: ./.github/workflows/engine-build.yml` with `with: {engine: ${{ matrix.engine }}, mode: ci}`. The reusable workflow maps engine → existing Make/script entry points (`<engine>-test`, `<engine>-bundle`/native build in pinned container, `engine_staticlib_audit.py`, `elf_audit.py`, `<engine>-smoke`). Add a small `scripts/plugin_ci_commands.py` (or metadata table) so the reusable workflow stays engine-agnostic and new engines need one registry row.
- `ci-summary` job: `if: always()`, `needs: [changes, build-vet-fmt, test, race, plugin-contract, python-stdlib-tests, installer-contracts, ctest, real-headless-tests, security, engine-ci]`; fails if any non-skipped dependency failed/cancelled, succeeds for skipped jobs. This is the single required branch-protection check; no top-level path filters on PRs. If merge queue is enabled, add `merge_group` to `ci.yml` triggers.
- Empty-matrix guard: `engine-ci`/data jobs are gated on a boolean output; planner tests assert valid JSON for empty lists.

### 3.4 Core release pipeline

`release.yml` stays tag-triggered (`voicego-v*`) and dispatch-only; tags ignore path filters and plugin commits never touch it. Recommended repository settings: tag ruleset protecting `voicego-v*` (block update/delete; creation limited to maintainers), main branch protection/ruleset with required `ci-summary`, and no repo-wide immutable-releases setting.

### 3.5 Incremental catalog publish

Triggers: `workflow_dispatch` inputs `targets` (`auto` default; or comma list from an allowlist including `all`, `engine:<name>`, `data:<id>`, `models:piper`), `arches` (`all|amd64|arm64`), `mode` (`publish|plan-only`); plus `push` on `main` restricted to pin/metadata paths (`plugins/upstreams.lock.json`, `plugins/build-revisions.json`, `cmd/voicego-engine-*/engine.go`, `scripts/plugin_catalog_metadata.py`, `scripts/build_*_voice_assets.py`). Guard every job: canonical repository and default branch (no PR/fork/tag refs; environment deployment branches also restricted to `main`). Inputs are passed via `env:` and parsed by Python; never interpolated into shell.

Job graph (all jobs after `plan` run in parallel where dependencies allow):

1. `verify-lock` (existing, fast): lock validate, smoke-image lock validate/emit rows, frozen legacy schema-1 inventory, workflow-script tests.
2. `plan` (new, `contents: read`, outputs): runs `scripts/plugin_catalog_plan.py`.
   - Fetch `plugin-index-v2.json`, `.sig`, `SHA256SUMS` from the `plugin-catalog` release; verify signature with `VOICEGO_PLUGIN_TRUST_KEY_B64`/key id and schema; verify every referenced asset's digest/size against release metadata (API) and SHA256SUMS; record `base_index_sha256`, `base_trio_sha256`, `base_assets_count`.
   - Desired vs published per target:
     - Native `(engine, arch)`: unchanged iff published plugin version == desired version from engine source and a pin exists matching the published entry; stale if version differs/missing; **fail closed** if same version has a different pin or changed bytes.
     - Data/model target: compare lock expected outputs (`sha256`, `size`) and recipe identity with published asset descriptors; stale only when bytes/metadata differ; metadata-only changes require no build, only merge + re-sign.
     - Explicit `targets` may narrow `auto`; unknown/unnon-allowlisted targets fail; explicit target for unchanged bytes is allowed only as re-verification and still reuses byte-identical assets.
   - Compute `build_matrix` (`{engine, arch, runner}`), `data_matrix` (`{target, recipe, engine}`), `reuse_targets`, `smoke_engines`, `smoke_rows`, `negative_smoke` (true only if a native bundle is built), `core_gate`, `has_changes`, `base_index_sha256`, `base_trio_sha256`, `explanation`, and emit a plan JSON artifact + step summary. `mode=plan-only` stops here.
3. Quality gate (conditional): `make gate` only when core build/test/script inputs changed or `core_gate` is true; otherwise a light job runs workflow/catalog Python tests. Runs in parallel with builds; never before them.
4. `build-native` (matrix from plan; calls `engine-build.yml` with `mode: bundle`, `upload: true`): only stale `(engine, arch)` rows; each job builds in the pinned Debian 11 container, audits ELF/staticlib, uploads `native-<engine>-<arch>`. No double build: reproducibility check is a separate job for selected targets.
5. `data-assets` (matrix from plan; calls `data-assets.yml`): one job per data target (`data:piper-streaming`, `data:piper-models`, `data:rhvoice`, `data:espeak`, `data:newfon`, `data:espeak-ng`, `data:granit-voice-packs`, …). Piper streaming starts immediately after plan (A1), uses lock-digest cache keys with `restore-keys` fallback (A2), and uploads `data-<target>`. Upstream archive recipes verify pinned sha/size; split-model builds cache splitter output behind model+splitter digest keys.
6. `assemble-catalog` (needs plan, build-native, data-assets, quality-gate; `contents: read`): downloads only the new target artifacts + verified base trio/metadata; runs `build_plugin_catalog.py --base-index <verified>` which copies untouched engine entries verbatim, builds selected entries, emits deterministic merged `plugin-index-v2.json` and `SHA256SUMS` (new files' digests + reused entries' published digests; exact union coverage), runs full schema/cross-reference checks, and verifies reused remote assets by API digest/size. Emits **small** `catalog-contract` artifact (index, SHA256SUMS, manifests, host requirements, smoke manifest mapping rows → required files; single-digit MB) and a filtered `smoke-assets` artifact (targeted engine archives + one small unchanged engine/asset for canonical merged rows + CLI binaries; no model archives beyond what rows need). No duplicate archive copies (A3/B2: drop unused signed catalog artifact; hardlink/dedupe if a file must appear twice).
7. `smoke` (needs assemble-catalog; matrix of image rows from smoke lock, engine filter from plan): each row downloads only `smoke-assets` + `catalog-contract`, runs `scripts/smoke_install_2_8.sh --engines <selected>` on the engine-scoped flow set; plus canonical merged-catalog rows per arch installing one changed + one unchanged engine from the merged index; negative glibc row only when `negative_smoke` (A5/A9). For data/model-only changes, run canonical rows plus asset install checks on representative rows; no glibc matrix.
8. `reproduce-verify` (needs assemble-catalog; runs in parallel with smoke): rebuild selected native/data targets from pins and compare sha256 with built artifacts; rebuild merged index deterministically and compare bytes; re-verify reused entries against base; frozen schema-1 inventory untouched; fail closed on any mismatch (A4: pass verified unsigned index + target artifacts forward; sign job does not re-derive data).
9. `sign-publish` (needs all above; `environment: plugin-catalog`; `contents: write`; only holder of `VOICEGO_PLUGIN_SIGNING_KEY_PEM`):
   - Download only the small contract + new target artifacts (A6: download/verify work moved to secretless jobs; uploads/downloads inside the job bounded-parallel).
   - Re-fetch published base trio/asset list and compare `base_index_sha256`/`base_trio_sha256`; abort without writes if another publish landed.
   - Prepare key file with `umask 077` outside checkout; sign index; verify signature with trust key; verify SHA256SUMS coverage.
   - Upload new versioned assets first with **no-clobber**; verify remote digest/size; abort on any pre-existing name with different digest (same digest is a no-op).
   - Replace mutable trio (`plugin-index-v2.json`, `.sig`, `SHA256SUMS`) last (clobber only these three); post-verify every referenced asset, signature, frozen v1 inventory with the built CLI.
   - Upload previous trio (`plugin-catalog-previous`, 30-day retention) and write run summary.
   - Rollback: maintainer re-uploads the previous trio under the same protected environment (manual dispatch/helper); versioned assets from the bad run remain unreferenced orphans; never reuse a version with different bytes; bump version + pin instead.

Concurrency and race handling: workflow-level `concurrency: {group: plugin-catalog-publish, cancel-in-progress: false}` (optionally `queue: max` once verified; default single pending cancels an older pending run, so avoid queuing many dispatches; watch/auto-bump should not dispatch while a run is active). The base-digest check in `sign-publish` is the mandatory correctness barrier; a racer aborts fail-closed without any mutable-pointer write and must be re-planned/re-dispatched, never merged from a stale base.

### 3.6 External engine watch and auto-update

Current watch is read-only and issue-only (`plugin-catalog-watch.yml:1-18`, `docs/PLUGIN_CATALOG_AUTOMATION.md:272-400`). Target:

1. **Detection**: keep `scripts/plugin_upstreams.py watch` per-entry isolation and extend its report (or compute in a follow-up job) with `affected_targets` mapping entry ids to `engine:<name>` / `data:<id>`, and `bump_eligible` + reasons. Increase schedule frequency from weekly to e.g. every 6 h at `:17` (avoid top of hour; 5-minute minimum; note 60-day public-inactivity auto-disable and high-load delays). Optional fast path: each external engine release workflow sends `repository_dispatch` to `Ravino/voicego` (`event_type: engine-release`) using a GitHub App installation token with `Contents: write` on voicego (or fine-grained PAT); voicego workflow validates the repo against the lock allowlist, never shell-interpolates payload, and reruns the watch. Polling remains the primary mechanism (no cross-repo credentials required).
2. **Auto-bump PR (eligible changes only)**: eligibility requires `changed && errors == 0 && pending_pin.total == 0`, changed entries are known `kind: engine` or pinned data entries, observed release tag is semver-incremented, supported arches are complete, header hash/ABI major-minor and license metadata are unchanged or explicitly recognized, and archive layout matches expectations. A new `scripts/plugin_catalog_bump.py` (dry-run + tests) performs deterministic edits in a branch: call `scripts/pin_engine_release.py --write-lock --write-revisions` / `scripts/pin_voicepack_release.py` for changed entries, bump engine `pluginVersion` (`cmd/voicego-engine-<name>/engine.go`), bump affected asset version constants in `scripts/plugin_catalog_metadata.py`, update `plugins/build-revisions.json` for the new plugin version. It opens/updates one PR per engine via a GitHub App installation token (docs: `GITHUB_TOKEN`-created PRs need approval; App token lets normal CI run), labeled with affected targets and the watch report. No signing capability; no merge by default (optional later auto-merge after required checks). Non-eligible changes fall back to the existing issue with the exact manual checklist (`scripts/plugin_upstreams.py:1520-1530`).
3. **Automatic targeted publish after merge**: merging the bump PR (human, or App-token merge) triggers `plugin-catalog-publish.yml` through the `push` paths filter; `targets=auto` resolves the stale engine/data only; builds, smoke, merge happen automatically; `sign-publish` waits at the protected `plugin-catalog` environment for reviewer approval. If automation merges using `GITHUB_TOKEN`, the resulting push will not trigger workflows (docs); use human merge, App token, or an explicit `workflow_dispatch` with `actions: write`.
4. **Signing boundary**: watch and auto-bump jobs run with `contents: read` (watch) or scoped App token (no secrets beyond the App private key, ideally stored in a separate unprotected? no — App private key is a repo secret usable by bump job; keep it in environment `catalog-automation` with branch restriction or repository secret with minimal App permissions `contents: write`, `pull-requests: write`, `metadata: read`; App must not access `plugin-catalog` environment); signing key remains only in `plugin-catalog` env secret. Build/smoke/PR CI never receive either secret. If full auto-publish without human approval is later desired, that is an explicit policy change to environment protection (remove reviewers); until then the reviewer is the signing gate.
5. **Rejected**: `workflow_run`-triggered signing (runs on default branch with write tokens/secrets even when the triggering workflow lacked them; untrusted-code risk); auto-committing directly to `main` (bypasses review and branch protection).

### 3.7 Reusable workflow contract and permissions matrix

| Reusable workflow | Inputs | Outputs / artifacts | Caller permissions required | Secrets |
|---|---|---|---|---|
| `engine-build.yml` | `engine`, `arch` (optional), `mode: ci\|bundle`, `upload` bool | artifacts `native-<engine>-<arch>` (optional); outputs summary | `contents: read` | none |
| `data-assets.yml` | `target`, `upload` bool | artifact `data-<target>` | `contents: read` | none |
| (optional) `plan.yml` | `targets`, `arches` | plan JSON outputs | `contents: read` | none |

Publish remains a top-level workflow (not `workflow_call`) so environment secrets are resolved directly in `sign-publish` without `secrets: inherit` ambiguity. Called workflows receive caller-downgraded permissions only; no workflow-level caller env dependence (pass variables through inputs/`vars`).

## 4. Combining with Phase 1/2 perf work and expected times

### 4.1 Perf option mapping

| Option | Where it lands | Effect |
|---|---|---|
| A1 slim piper inputs + early piper asset job | `data-assets` matrix starts `data:piper-streaming` right after plan with only required model inputs; smoke manifest limits files | Cuts 11.3 min piper data path from blocking unrelated builds; removes 325 MB unused model downloads |
| A2 cache restore-keys | Locked input archives cached by URL sha256 with `restore-keys` fallback; split models keyed by input+splitter digest | Saves 6-11 min on repeat runs; lock-pinned archives are digest-safe |
| A3 drop unused signed artifact | Only unsigned verified contract + target artifacts flow to smoke/reproduce/sign; signed smoke catalog ephemeral or omitted | Removes redundant ~1.75 GB artifact class |
| A4 publish reuse verified signed catalog | `reproduce-verify` checks selected targets; sign consumes verified merged index + target artifacts, signs without re-deriving data/catalog | Sign job 17.9 min → ~3-5 min |
| A5 filtered smoke catalog | `smoke-assets` contains only changed engine archives + minimal unchanged engine/assets; rows download subset | Smoke job-min and download time drop; full distro rows preserved for changed engine |
| A6 parallel sign downloads | Downloads/verification moved to secretless jobs; remaining downloads/uploads bounded-parallel; sign only sees small contract | Shrinks protected job duration and key exposure window |
| A9 negative smoke stage | Negative glibc row runs only when a native bundle is built (`negative_smoke`) | Skips 2 negative rows on data-only/no-op runs |
| B2 small catalog contract + data assets | Separate multi-MB contract from archives; no duplicate stage copies; hardlink dedupe; output only pointers | 1.75 GB stage artifact → target-sized artifacts; fits 14 GB SSD comfortably |
| B3 overlap/parallelize rebuilds | Quality gate, data matrix, native matrix, piper tests, reproduce-selected, smoke parallel after assemble; serial only plan→assemble→smoke/verify→sign | Removes 6.6 min quality gate and 6.2 min piper tests from critical path |

B1/B4 from the earlier ranking remain deferred (higher risk; not needed for this design).

### 4.2 Parallel vs serial

- Parallel: after `plan`, all `(engine, arch)` native builds (2 per engine), all data targets, conditional quality gate, smoke image rows, selected reproduce jobs, sign-job independent uploads/downloads (bounded).
- Serial: `verify-lock` → `plan` → first builds; builds/data → `assemble-catalog`; assemble → smoke/reproduce; smoke+reproduce → `sign-publish`; immutable uploads → mutable trio; pointer writes serialized across runs by concurrency group + base-digest check.
- Concurrency cap: Free plan 20 concurrent standard jobs per account; full all-engine run (26 native + ~13 data + 17 smoke + extras > 50 jobs) queues; targeted single-engine run (~22-25 jobs) mostly fits one wave. Smoke rows stay one job per image (not engine × image) so matrices stay well below 256 jobs; a 13 × 17 engine-by-image matrix would be 221 rows and risks the limit when combined.

### 4.3 Expected wall time and job-min (estimates; validate against the 73.2 min baseline)

| Scenario | Wall (min) | Job-min | Notes |
|---|---:|---:|---|
| Baseline `52832296402` (measured) | 73.2 | 197.6 | 12 engines, 24 native rows, full rebuilds |
| Phase 0 only (A1-A9, B2, B3; full all-engine) | 30-40 | 110-140 | still rebuilds all, but slim/parallel/overlapped |
| Single native engine bump (targeted + base merge) | 12-18 | 30-45 | 2 native rows ~2.5 min; 17 engine-scoped smoke rows + 2 canonical rows; gate parallel; sign 3-5 min |
| Single data/voice-pack bump | 10-18 | 15-35 | small voice packs ~10-12; piper-streaming cold ~18-22, cached ~8-10 |
| No-op `targets=auto` | 1-2 | ~1 | verify signed index + assets, report nothing stale |
| Full `targets=all` optimized | 25-35 | 100-130 | limited by piper-streaming cold 11.3 min, 26 native rows / 20 concurrency, 17 smoke rows |
| Plugin-only PR CI (e.g. zarya) | 3-5 | 6-12 | planner + engine build/test/audit/smoke only |
| Core PR CI | 6-7 | ~22 | unchanged (race critical) |
| Docs-only PR | ~0.5 | <1 | planner only |
| Release (`voicego-v*`) | ~7 | unchanged | tag-driven |

Billing: this repository is public, so standard hosted Linux/arm64 minutes are free; savings are wall time, queue slots and concurrency, not dollars. If it were private, standard Linux runners are 2 vCPU/$0.006/min (arm64 $0.005): baseline 197.6 job-min ≈ $1.18/run, targeted ~30-45 job-min ≈ $0.18-0.27/run, full optimized ~$0.60-0.78/run; Public repo artifact storage is not billed per perf audit, but caches remain capped at 10 GB/repo with 7-day idle eviction.

## 5. Implementation plan, files and tests

### Phase 0 — perf/structural quick wins (no catalog contract change)

1. Apply A1, A2, A3, A5/A9 (minimal), A6, B2, B3 in `plugin-catalog-publish.yml`, `scripts/smoke_install_2_8.sh`, `contrib/build/smoke/verify_stage.py`, preflight/package Python blocks; keep all-engine semantics and tests green.
2. Extend `scripts/test_plugin_catalog_publish_workflow.py` (existing offline fixture + fake `gh`, `yaml.safe_load`) for slim manifest contents, cache keys, conditional negative row, artifact separation, sign job inputs.
3. Measure one full dispatch; record wall/job-min and artifact sizes alongside baseline (never delete baseline results).

Expected exit: full run ≤40 min, no integrity regression, all workflow tests pass.

### Phase 1 — planner + base-index merge + targeted dispatch

1. New `scripts/plugin_catalog_plan.py`: verify signed published index/SHA256SUMS/remote asset metadata; compare pins/lock/metadata; validate allowlisted `targets`/`arches`; emit matrices/reuse/`base_index_sha256`; fail closed on unknown target, missing/malformed pin, same-version changed pin, unsigned/tampered base, frozen-v1 drift, missing remote asset.
2. Modify `scripts/build_plugin_catalog.py`: `--base-index PATH` (verified), verbatim copy of untouched engine entries, deterministic merged index, SHA256SUMS union of new + reused entries, exact-coverage checks updated for reused assets, cross-reference validation; keep `--require-pinned-revisions`.
3. Modify `contrib/build/smoke/verify_stage.py`, smoke preflight blocks, `scripts/smoke_install_2_8.sh` (engine filter default all, canonical merged-catalog rows, asset-only mode, negative row conditional); remove hardcoded all-engine lists/counts in workflow.
4. Modify `.github/workflows/plugin-catalog-publish.yml`: dispatch inputs (`targets`, `arches`, `mode`), `plan` job, filtered matrices, conditional gate, `assemble-catalog`, targeted `smoke`/`reproduce-verify`, sign-publish base-digest check, no-clobber immutable upload, previous-trio artifact; keep `environment: plugin-catalog` and guard.
5. Tests: new `scripts/test_plugin_catalog_plan.py` and merge-mode e2e with ephemeral key + simulated release metadata; extend publish workflow tests: targeted acceptance (rhvoice only, data-only, metadata-only, no-op, full equivalence), byte-identical untouched entries, SHA256SUMS union, reused asset mutation/missing failure, base drift aborts without writes, unknown target, same-version changed pin, rollback trio, empty matrix guard.
6. Docs: `docs/PLUGIN_CATALOG_AUTOMATION.md` targeted publish/rollback section; ADR-0019 Addendum 3.

Expected exit: acceptance items 1-9 of `docs/reports/2026-12-24-architect-catalog-publish-independence.md` §6; targeted single-engine pilot green; measured wall ≤18 min.

### Phase 2 — reusable workflows + monorepo targeted CI

1. Add `.github/workflows/engine-build.yml` and `.github/workflows/data-assets.yml` (`workflow_call`, `contents: read`, no secrets); add `scripts/plugin_ci_commands.py` engine command map (or metadata registry extension).
2. Add `scripts/ci_target_plan.py` + tests; modify `.github/workflows/ci.yml`: `changes` job, `if` gates on core jobs, `engine-ci` matrix calling reusable workflow, `ci-summary` required check; keep push docs-ignore; add `merge_group` only if merge queue is enabled.
3. Refactor `plugin-catalog-publish.yml` build/data jobs to call the reusable workflows; keep plan/sign top-level.
4. Tests: new `scripts/test_ci_workflow.py` (YAML structure, path mapping table cases, docs-only, shared SDK → all plugins, lock-entry mapping, empty matrix guard, summary semantics, no secrets in build jobs); extend publish tests for reusable calls; run `python3 -B scripts/test_*.py`, `make gate`.
5. Pilot zarya-only PR and a core PR; verify required check naming and merge behavior.

Expected exit: plugin-only PR ≤5 min / ≤12 job-min; core CI unchanged; no Pending required checks.

### Phase 3 — watch auto-bump and automatic targeted publish

1. Extend watch output (`affected_targets`, eligibility) and schedule frequency; add optional `repository_dispatch` trigger with allowlist validation.
2. New `scripts/plugin_catalog_bump.py` (dry-run, deterministic edits, tests) using pin scripts; modify `plugin-catalog-watch.yml` with `auto-bump` job (App token, PR creation, no merge), keep issue audit log and fallback.
3. Add `push` main paths trigger to `plugin-catalog-publish.yml` for pin/metadata changes; ensure default branch + canonical repo guard and deployment-branch restriction to `main`.
4. Docs/settings: protected `plugin-catalog` environment (reviewers, prevent self-review, deployment branch `main` only, admin bypass disabled), protected `voicego-v*` tags, GitHub App creation/permissions, branch protection with `ci-summary`, merge queue `merge_group` if used.
5. Tests: extend `scripts/test_plugin_catalog_watch_workflow.py` with fake `gh`/git: eligibility matrix (complete/needs_pin/errors/header change/license change/unknown repo), PR body, no-key assertion, push-path guard, payload validation for dispatch; workflow YAML/lint checks.

Expected exit: one engine's upstream release produces a bump PR without human edits; merge triggers targeted publish; sign job pauses at environment approval; no signing key in any non-sign job.

## 6. Risks and mitigations

| Risk | Mitigation |
|---|---|
| Signing key exposure / environment bypass | Key only as `plugin-catalog` environment secret in `sign-publish`; required reviewers, prevent self-review, deployment branch `main` only, admin bypass disabled; builds/smoke/reusable workflows secret-free; never put key in repo secrets, external repos or auto-bump job; future OIDC + cloud KMS/HSM |
| Concurrent publishes / stale base | Workflow-level concurrency (no cancel; avoid silent pending replacement); `sign-publish` re-fetches base index/trio and aborts on digest mismatch before any write; fail closed, re-dispatch |
| Immutable asset overwrite / version reuse | Upload versioned assets no-clobber; pre-existing different digest aborts; pins per `(engine, version)`; same version changed pin/bytes fails in plan; rollback only pointer trio |
| GitHub immutable releases conflict | Do not enable repo/org-wide immutable releases; fixed `plugin-catalog` tag needs mutable pointer trio; if ever required, move pointer to protected branch/raw URL (client change) |
| Required check Pending with path filters | No workflow-level `paths` on required PR checks; always-run planner + `ci-summary`; planner fallback on >1,000 commits / missing base / >3,000-file diff; add `merge_group` if merge queue enabled |
| Auto-bump pushes/PRs don't trigger CI | Use GitHub App token (not `GITHUB_TOKEN`) for PR creation; human merge or App-token merge for push trigger; explicit dispatch fallback; never auto-merge without required checks |
| Schedule silent failure | Public repo auto-disables schedule after 60 days inactivity; high-load delay at top of hour; schedule custom `:17`; keep `workflow_dispatch`; optional `repository_dispatch`; issue/report job still runs |
| Concurrency 20 cap / 256 matrix / 14 GB disk | Targeted matrices; smoke per image row with engine filter; small catalog contract + per-target artifacts; avoid archive duplication; no engine×image matrix (221+ rows) |
| Cache 10 GB, 7-day eviction, poisoning | Cache only lock-pinned upstream archives/split outputs keyed by sha; `restore-keys` fallback; PR caches read-only for default branch; never cache executables/signing material; monitor cache size |
| Auto-bump correctness (ABI/header/license/asset layout) | Eligibility checks fail closed to issue; dry-run script + tests; PR review; pin scripts already validate digests/metadata; never auto-approve sign |
| `workflow_run` / untrusted code privilege | Do not use `workflow_run` for signing or secrets; publish guarded to canonical repo/default branch; inputs validated via env/Python |
| Self-hosted runner risk / resource | Prefer GitHub-hosted public 4 vCPU/16 GB runners; self-hosted not isolated (env secrets warning) and public PR code risk |
| Big-bang refactor risk | Phased rollout with workflow simulation tests (`scripts/test_plugin_catalog_publish_workflow.py`, `test_plugin_catalog_watch_workflow.py`), baseline preservation, plan-only/targeted pilots, rollback artifact |
| Estimates uncertain / runner variance | Perf audit shows large run-to-run variance; acceptance uses ranges and measured comparisons; keep failing/old results labeled; no benchmark deletion |

## 7. Rollout and metrics to validate

1. Record baseline (done: run `52832296402`, 73.2 min, 197.6 job-min; 201 assets / 7.27 GB).
2. Phase 0 perf edits + workflow tests; one full dispatch; compare wall/job-min/artifact size.
3. Phase 1 in `mode=plan-only` on `main` to compare plan output with known published state; then pilot `targets=engine:zarya`; verify untouched entries byte-identical and SHA256SUMS coverage.
4. Phase 2 CI planner in report-only mode (or on a test PR) then enable; verify required check `ci-summary` on docs-only, zarya-only, core PRs.
5. Phase 3 auto-bump dry-run/PR mode for one engine; then enable push-triggered publish with environment reviewers; auto-merge only if/when owner chooses.

ADR-0023 metrics: single-engine bump wall ≤18 min (target ≤15) and ≥4x reduction vs 73 min baseline; full optimized ≤35 min; no-op ≤2 min; plugin-only PR ≤5 min and ≤12 job-min; full job-min ≤140, targeted ≤45; 100% byte-identical untouched entries; zero writes on base-digest race; zero versioned asset overwrite; all 17 smoke rows preserved for native-changing publishes; zero signing secret exposure outside sign job; auto-bump PR generated within one schedule interval for eligible upstream releases.

## 8. Evidence index

- Official docs snapshots: `tmp/ghdocs/reference_workflows-and-actions_workflow-syntax.md`, `..._events-that-trigger-workflows.md` (events.md), `..._reusing-workflow-configurations.md`, `..._contexts.md`, `..._expressions.md`, `..._dependency-caching.md`, `..._trigger-a-workflow.md`, `paths1..5.md`, `upload-artifact-README.md`, `download-artifact-README.md`, `concepts_security_openid-connect.md`, `reference_workflows-and-actions_deployments-and-environments.md`.
- Baseline run: `tmp/publish-pipeline-analysis/run-52832296402.json`, `jobs-52832296402.json`, `run-52931146459*.json`; measured release via `gh release view plugin-catalog --repo Ravino/voicego --json assets` (201 assets, 7,269,400,083 bytes).
- Perf audit: `tmp/voices-port/reports-private/2026-12-27-perfengineer-actions-cost-optimization.md` (§2.2-2.5, §4.1-4.6).
- Prior design: `docs/reports/2026-12-24-architect-catalog-publish-independence.md` (§2.1-2.6, §4.2-4.3, §6).
- Workflows: `.github/workflows/ci.yml:51-374`, `release.yml:139-164`, `plugin-catalog-publish.yml:29-49,321-361,501-531,1148-1198,1386-1405,1866-1885,2713-2735,2821-2860,2904`, `plugin-catalog-watch.yml:21-45,47-179,180-324`.
- Scripts/registries: `scripts/build_plugin_catalog.py:350-354`, `scripts/plugin_catalog_metadata.py:26,138`, `scripts/plugin_upstreams.py:1340-1420,1490-1560`, `scripts/pin_engine_release.py:563-580`, `plugins/build-revisions.json`, `plugins/upstreams.lock.json`, `scripts/test_plugin_catalog_publish_workflow.py` (2,199 lines), `scripts/test_plugin_catalog_watch_workflow.py` (1,085 lines), `docs/PLUGIN_CATALOG_AUTOMATION.md:58-170,272-400`.
