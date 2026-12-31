# ADR-0023: Parallel, targeted CI and incremental catalog publishing on GitHub Actions

- **Status:** Proposed (pending owner/orchestrator approval; no workflow or repository-setting change made by this ADR)
- **Date:** 2026-12-31
- **Deciders:** architect (design); owner/orchestrator to approve
- **Supersedes:** Amends the manual all-engine publish procedure of ADR-0019 Addendum 2 and the read-only issue-only watch of ADR-0019 Addendum 1/ADR-0021 for the 2.9 line; it does not supersede the single signed schema-2 catalog, immutable versioned assets, `build-revisions.json` pins, protected `plugin-catalog` environment, or the `voicegod` no-TTS-link invariant. Adds an ADR-0019 Addendum 3 (base-index merge, per-target dispatch, optimistic base check, rollback trio artifact) when implemented.
- **Related:** ADR-0019 `docs/adr/0019-plugin-assets-contract.md`, ADR-0021 `docs/adr/0021-external-engine-repositories-granit-pilot.md`, ADR-0022 `docs/adr/0022-engine-health-resilience-under-load.md`; reports `docs/reports/2026-12-31-architect-ci-parallel-targeted-design.md`, `docs/reports/2026-12-24-architect-catalog-publish-independence.md`, `tmp/voices-port/reports-private/2026-12-27-perfengineer-actions-cost-optimization.md`; runbook `docs/PLUGIN_CATALOG_AUTOMATION.md`; workflows `.github/workflows/{ci,release,plugin-catalog-publish,plugin-catalog-watch}.yml`.

## 0. Changelog

- 2026-12-31 — Proposed. Split monorepo CI into an always-run planner plus reusable per-engine builds; make catalog publish plan-driven with base-index merge and targeted builds/smoke; move watch from issue-only to eligible auto-bump PRs and push-triggered targeted publish, retaining the protected environment as the signing gate; keep one signed index, immutable versioned assets and a serialized pointer update.

## 1. Context

The 2026-12-30 publish run (`52832296402`, `2b49da9`) took **73.2 min** wall and **197.6 job-min** across 48 jobs. The published `plugin-catalog` release holds **201 assets / 7,269,400,083 bytes (6.77 GiB)**. The pipeline is one manual, input-free, all-engine transaction:

- 26 native bundle jobs (13 engines × amd64/arm64) queue behind the 20-job Free-plan concurrency limit.
- `data-assets / piper-streaming` (11.3 min) blocks `piper-streaming tests` (6.2 min) and the gate job; `gate / data assets / unsigned catalog` (18.8 min), `reproduce / verify unsigned` (18.6 min) and `sign / verify / publish` (17.9 min) each re-derive data and the full catalog; 17 smoke rows, reproduce and sign all download a 1.75 GB stage artifact containing duplicate archive copies and unused piper models (perf audit §2.4).
- `plugin-catalog-watch.yml` polls weekly and only maintains an issue; nothing updates pins, builds changed plugins or refreshes the catalog automatically.
- Monorepo CI (`ci.yml`, ~6.3-7 min, 21.6 job-min) runs the full core suite for every PR, including a PR touching only `cmd/voicego-engine-zarya/**`; there is no per-plugin workflow. `release.yml` is tag-triggered and unaffected.

Official GitHub documentation (docs.github.com, fetched 2026-12-31; sources in `docs/reports/2026-12-31-architect-ci-parallel-targeted-design.md` §1) confirms the design constraints: path-filtered workflows that skip leave required checks Pending; `push` path filters ignore tags and have 1,000-commit/3,000-file fallbacks; `workflow_dispatch` supports 25 inputs/65,535 chars and `repository_dispatch` needs `Contents: write` and ≤10 payload properties; reusable workflows permit only permission downgrade and do not propagate workflow `env`, with 10 nesting levels/50 unique workflows; dynamic matrices use `fromJSON(needs.<job>.outputs.matrix)` with a 256-job limit per workflow run; `GITHUB_TOKEN`-triggered events do not create runs except dispatch events, and automation-created PRs require approval; cache is 10 GB/repo with 7-day idle eviction; `upload-artifact@v4` is immutable with 500 artifacts/job and 90-day default retention; environments support up to 6 reviewers, prevent-self-review, branch/tag restrictions and secrets released only after approval; repo-wide immutable releases lock assets and tags and would break the fixed `plugin-catalog` mutable pointer trio; public-repo standard runners (4 vCPU/16 GB/14 GB SSD) are free, while private standard runners are 2 vCPU/8 GB/14 GB SSD.

The prior independence report (`docs/reports/2026-12-24-architect-catalog-publish-independence.md`) established the desired-state reconciler and base-index merge; this ADR elevates that design into the repository-wide CI/catalog architecture and adds external-repo automation.

## 2. Decision

### 2.1 Workflow split

1. **`ci.yml` becomes the monorepo orchestrator**: triggers remain `pull_request` (unfiltered), `push` `main` (docs-only `paths-ignore`), `workflow_dispatch`. A single `changes` job runs `scripts/ci_target_plan.py` (path/lock/pin/metadata mapping, three-dot PR diff, full fallback on missing base/>1,000 commits) and emits booleans/matrices. Core jobs run only when core/shared inputs change; per-engine CI runs via a new reusable `.github/workflows/engine-build.yml` (`workflow_call`, `contents: read`, no secrets) through a matrix job gated by a non-empty matrix output. A stable `ci-summary` job (`if: always()`) is the required branch check so skipped path work never leaves Pending checks. Add `merge_group` if a merge queue is enabled.
2. **`release.yml` stays tag-triggered** (`voicego-v*` + dispatch); tags ignore path filters; plugin commits never trigger core releases. Protect `voicego-v*` with a tag ruleset.
3. **`plugin-catalog-publish.yml` becomes plan-driven and incremental**: triggers are `workflow_dispatch` with allowlisted inputs (`targets` default `auto`, `arches`, `mode: publish|plan-only`) and `push` to `main` restricted to pin/metadata paths (`plugins/upstreams.lock.json`, `plugins/build-revisions.json`, `cmd/voicego-engine-*/engine.go`, `scripts/plugin_catalog_metadata.py`, data-asset build scripts). Canonical-repo/default-branch guards remain; inputs are passed through `env:` and validated in Python. Jobs: `verify-lock` → `plan` → parallel (`build-native` matrix via `engine-build.yml`, `data-assets` matrix via a new reusable `data-assets.yml`, conditional quality gate) → `assemble-catalog` → parallel (`smoke` image rows with plan-selected engine filter, `reproduce-verify` selected targets + merged index) → protected `sign-publish`.
4. **`plugin-catalog-watch.yml` becomes the auto-bump front end**: schedule (e.g. every 6 h at `:17`) plus optional `repository_dispatch` (`engine-release`, allowlisted repo, payload validated) and manual dispatch. It keeps the tracking issue as an audit log, emits `affected_targets`/eligibility from the watch report, and for eligible upstream changes creates a reviewed pin/version bump PR via a scoped GitHub App installation token (not `GITHUB_TOKEN`, whose PRs need approval and whose merges do not trigger push workflows). Merging a pin-bump PR to `main` triggers the targeted publish via the `push` paths filter; non-eligible changes fall back to the issue checklist. No auto-push to `main`, no auto-merge by default.

### 2.2 Plan and base-index merge

- A single `plan` job verifies the published signed `plugin-index-v2.json(.sig)` and `SHA256SUMS`, cross-checks every referenced release asset digest/size, and compares desired state (engine source version, `build-revisions.json` pin, lock expected outputs, metadata) with published state. Outputs: `build_matrix`, `data_matrix`, `smoke_engines`/`smoke_rows`, `negative_smoke`, `reuse_targets`, `has_changes`, `base_index_sha256`, `base_trio_sha256`, explanation.
- Fail closed on unknown/unnon-allowlisted targets, missing/malformed pin, same version with a different pin or different bytes, unsigned/tampered base, missing remote asset, or frozen schema-1 inventory drift.
- `scripts/build_plugin_catalog.py` gains a verified `--base-index`: untouched engine entries are copied verbatim; selected entries are built from local inputs; one merged deterministic index and `SHA256SUMS` (union of new and reused assets) are emitted; global schema and cross-reference checks remain global. Clients still see one signed schema-2 index; no per-engine index and no schema bump.
- `assemble-catalog` emits a small `catalog-contract` artifact (index/SHA256SUMS/manifests/host requirements/smoke manifest) separate from per-target `native-*`/`data-*` artifacts; no archive duplication in the stage; smoke rows download only their manifest subset (Phase 1/2 perf options A1-A6, A9, B2, B3).

### 2.3 Smoke, reproducibility and signing

- Smoke policy preserves coverage: for native-changing publishes run all 17 smoke rows with the engine filter restricted to changed engines, plus canonical merged-catalog rows per arch installing one changed and one unchanged engine; run the negative glibc row only when a native bundle is built; data/model-only publishes run canonical rows plus asset install checks and skip the glibc matrix. PR CI runs engine build/test/audit/smoke script without the full distro matrix.
- `reproduce-verify` rebuilds only selected targets and the merged index byte-for-byte; it runs in parallel with smoke and verifies reused assets against the base; the sign job consumes the verified unsigned index and target artifacts and does not re-derive data.
- `sign-publish` remains the single serialized critical section: `environment: plugin-catalog` with required reviewers, prevent-self-review, deployment branch `main` only and admin bypass disabled; `contents: write`; `VOICEGO_PLUGIN_SIGNING_KEY_PEM` only here. It re-fetches the base trio and asset list, aborts without writes if `base_index_sha256`/`base_trio_sha256` changed, uploads new versioned assets first with no-clobber and remote digest verification, replaces only the mutable trio last, post-verifies signature/SHA256SUMS/frozen v1/CLI, and retains a 30-day `plugin-catalog-previous` trio artifact for pointer rollback.
- Workflow-level concurrency on publish (`cancel-in-progress: false`; `queue: max` optional once verified) serializes runs; the base-digest check is the mandatory correctness barrier for any overlap.

### 2.4 Invariants preserved

1. One signed catalog index; untouched entries byte-identical to the verified base.
2. Versioned assets immutable; new bytes require a new version and pin; mutable objects are only the three pointer files.
3. Signing key never available to build/test/smoke/watch/auto-bump jobs; only the protected signing job sees the environment and key; OIDC + cloud KMS is the future hardening path.
4. `voicegod` links no TTS library; engine plugin binaries remain isolated; no engine/SSIP/plugin-contract or catalog schema changes.
5. Per-target dispatch fails closed; failed targets publish nothing; other targets update via separate dispatches.
6. Repo-wide immutable releases stay disabled (they would lock `plugin-catalog` assets and tags and break the pointer trio).

## 3. Alternatives considered

- **Keep one monolithic publish workflow and only apply A1-A9/B2/B3.** Wall drops to ~30-40 min for full runs, but every engine bump still rebuilds all 26 bundles, all data, all 17 rows across all engines, and has no watch automation. Rejected as an end state; retained as Phase 0.
- **13 per-plugin caller workflows with `on.push/pull_request.paths`.** Plugin-owned triggers and check names, but path-filtered skipped workflows leave required checks Pending, shared SDK/go.mod changes need "all plugins" fan-out, and 13+ YAML files drift from metadata. Rejected for CI orchestration; revisit only if plugins move to separate repositories.
- **Auto-publish without review/approval.** Watch could dispatch directly after upstream release, but pins/versions/metadata (ABI, header, license, layout) need deterministic bumps and a commit on `main`; removing environment reviewers removes the last human gate on the signing key. Rejected; auto-bump PR + push-triggered publish with environment approval keeps automation while preserving review.
- **GitHub immutable releases + release-asset pointer.** Repo-wide setting locks future release assets/tags and prevents updating `plugin-index-v2.json` on the fixed `plugin-catalog` release; would require moving the pointer to a protected branch/raw URL and changing the client URL. Rejected now; versioned no-clobber assets + signature + pins + optimistic base check provide the needed guarantees.
- **`workflow_run`-chained privileged publish.** `workflow_run` runs on the default branch with secrets/write tokens even if the triggering workflow lacked them and docs warn about untrusted code/cache poisoning. Rejected.
- **Split per-engine signed indexes or change schema.** Violates the single-index client contract and would need schema/client changes. Rejected.
- **Self-hosted runners for more disk/concurrency.** Hosted public standard runners are free with 4 vCPU/16 GB/14 GB SSD; self-hosted runners are not isolated for environment secrets and public PR code is a supply-chain risk; slim artifacts fit the 14 GB disk. Rejected unless a specific measured need appears.

## 4. Consequences

- A single engine or data asset update becomes an incremental transaction: only changed targets build, smoke and sign; untouched entries are copied from the verified base; catalog refresh no longer rebuilds 6.8 GiB.
- The publish pipeline now depends on a verified published base index and remote asset metadata; failures in base verification or a concurrent publish abort fail-closed and require re-dispatch.
- CI becomes planner-driven: a cheap planner runs for every PR and a stable `ci-summary` check is required; core jobs are conditional. The planner must stay in sync with engine registries and be tested for empty matrices, shared-file fan-out and docs-only changes.
- Watch gains write permissions for PR creation through a scoped GitHub App token; the signing key boundary is unchanged and auto-bump PRs run normal CI. Non-eligible upstream changes still require human pinning.
- The publish workflow gains a `push` trigger on `main` pin/metadata paths and dispatch inputs; the runbook (`docs/PLUGIN_CATALOG_AUTOMATION.md`) must be updated (targeted dispatch, rollback, auto-bump, settings checklist).
- New tests and workflow simulation fixtures are required for planner/merge/workflow structure; all remain offline, stdlib + PyYAML like the existing suites.
- Environment reviewers remain the signing gate; full unattended publishing is explicitly a later policy change.
- Expected: single-engine bump 12-18 min wall (~30-45 job-min) vs 73.2 min / 197.6 job-min; full optimized 25-35 min; plugin-only PR 3-5 min vs 6-7 min; release unchanged.

## 5. Metrics / how to validate

1. **Wall/job-min**: baseline run `52832296402` (73.2 min, 197.6 job-min, 201 assets / 7.27 GB) recorded before change; single-engine targeted publish ≥4x faster (target ≤18 min, stretch ≤15) with no skipped safety checks; full `targets=all` ≤35 min and ≤140 job-min; no-op ≤2 min; plugin-only PR ≤5 min and ≤12 job-min; core CI and release within ±10% of baseline.
2. **Integrity**: 100% byte-identical untouched entries in merged index; SHA256SUMS exact union coverage; reused asset digest/size verified; same-version changed pin/bytes rejected; base-index/trio drift aborts with zero writes; rollback from previous trio restores exact previous catalog bytes; frozen schema-1 inventory unchanged; all 17 smoke rows preserved for native-changing publishes (engine-filtered) plus canonical merged rows.
3. **Security**: signing secret referenced only in `sign-publish` with `environment: plugin-catalog`; build/test/smoke/reusable/watch/auto-bump jobs contain no signing secret; environment configured with reviewers, prevent-self-review, `main`-only deployment branch, admin bypass disabled; no versioned asset overwritten (diff of release assets shows only pointer trio changes on re-publish).
4. **Automation**: eligible upstream release produces a bump PR within one schedule interval; merged bump PR triggers a targeted publish that pauses at environment approval; non-eligible changes produce the issue checklist; optional `repository_dispatch` payload validation rejects non-allowlisted repos/tags.
5. **Rollout gates**: Phase 0 workflow tests + full dispatch green; Phase 1 plan-only comparison with published state and targeted zarya pilot green; Phase 2 required checks verified on docs-only/zarya-only/core PRs; Phase 3 one engine auto-bump PR and push-triggered publish verified before enabling for all engines.
