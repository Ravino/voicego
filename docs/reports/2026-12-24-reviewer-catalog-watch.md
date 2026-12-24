# Adversarial review — weekly upstream-watch automation (plugin catalog)

Date: 2026-12-24
Reviewer: reviewer (read-only review; only this file written)
Scope: `.github/workflows/plugin-catalog-watch.yml` and everything it calls
(`scripts/plugin_upstreams.py`, `scripts/test_plugin_upstreams.py`,
`plugins/upstreams.lock.json`), plus the documented contract in
`docs/PLUGIN_CATALOG_AUTOMATION.md`, `docs/PLUGIN_DISTRIBUTION.md`,
`docs/adr/0019-plugin-assets-contract.md` (Addendum 2),
`plugins/build-revisions.json`.

## Verification performed

- Read the full watch workflow (183 lines), the watch/validate paths of
  `scripts/plugin_upstreams.py` (lines 495–1004), lock entries (8 entries,
  35 inputs, 28 expected outputs, 0 `needs_pin`), and the watch sections of
  the three docs.
- Ran the unit suite offline: `python3 -B scripts/test_plugin_upstreams.py`
  → 20 tests pass.
- Checked Actions history:
  `gh run list --workflow=plugin-catalog-watch.yml --limit 10` → **no runs**
  (workflow has never executed on GitHub; other workflows do have runs).
  The next scheduled slot is Mon 2026-12-28 04:17 UTC.
- Executed the real `watch_lock()` read-only against live upstream APIs with
  the lock as committed (no files written). Result: `changed: true` with
  these per-entry outcomes:
  - `espeak-data`, `espeak-native-source`: `1.48.04` → observed `1.48.15`
    (genuine Debian drift; unlock is stale).
  - `espeak-ng-data`: locked `1.52.0`, observed **`android/1.48.15`** —
    permanent false positive (see D1).
  - `piper-models`: locked `tts-models`, observed `tts-models`,
    **`assets_added` = 647 assets** — permanent false positive (see D2).
  - `rhvoice-data`, `rhvoice-source`, `newfon-rulex-data`, `newfon-source`:
    unchanged.
- Queried upstream metadata read-only: `espeak-ng/espeak-ng` tags page 1
  starts `android/1.48.15`, `1.52.0` is index 13; `sherpa-onnx` `tts-models`
  release has 652 assets; RHVoice latest is `1.18.5` with 1 asset.
- Parsed `.github/workflows/plugin-catalog-watch.yml` with PyYAML: 2 jobs,
  triggers `schedule` + `workflow_dispatch`, watch perms `contents: read`,
  report perms `issues: write`.

## Requirement scorecard

| # | Requirement | Status |
|---|---|---|
| 1 | No-op when nothing changed (no builds/publish) | **Fails empirically.** Workflow contains no build/publish at all (structurally holds), but D1/D2 make `changed=true` every run forever for `espeak-ng-data` and `piper-models`, so the report job runs weekly on every run. |
| 2 | Persisted state; robust to failed/partial run | **Partial.** Baseline is the committed lock + single open issue; deterministic and idempotent when runs succeed. A single entry API error aborts the entire run with no report/artifact (D3); pending-pin entries are silently skipped (D4); no baseline for "unlisted assets" (D2). |
| 3 | Per-engine / per-voice independence | **Fails.** `watch_lock()` has no per-entry error isolation (D3); one timeout/403/404/503 kills all 8 entries. |
| 4 | New voice publication independent | **Partial/Fails.** Pinned entries are evaluated independently; a new voice/engine added with `needs_pin: true` is skipped silently and `validate` does not require pinned (D4) — stuck forever with no signal. (Whole-catalog publish remains monolithic; out of watch scope.) |
| 5 | Build-revision pins; immutable assets | **Mostly holds via fail-closed** in publish (`plugin-build-revisions.py`, `--require-pinned-revisions`, no-clobber). Watch never checks pins and its report does not flag that a version bump + pin is required (D7). |
| 6 | Cadence, permissions, concurrency, timeouts, notifications, per-target dispatch | **Partial.** Cadence/timeouts/concurrency/per-job least-privilege are good; manual dispatch has no per-target inputs (D12); failures produce no issue/artifact notification (D6). |

## Confirmed defects

### D1 — MUST-FIX: "latest tag" assumes API returns the newest semver tag; espeak-ng is permanently "changed"
- `scripts/plugin_upstreams.py:577-595` (`_get_latest_tag` uses
  `GET /repos/{repo}/tags?per_page=1` and blindly takes element 0),
  consumed at `scripts/plugin_upstreams.py:732-740`; lock entry
  `plugins/upstreams.lock.json:87` (`espeak-ng-data`, `ref: 1.52.0`).
- Confirmed live: first tag of `espeak-ng/espeak-ng` is `android/1.48.15`
  (maintenance/Android tags created later), while `1.52.0` is at page-1
  index 13. The live simulation reports `espeak-ng-data changed=true`
  with `observed_ref="android/1.48.15"`.
- Failure scenario: every weekly run opens/edits the tracking issue claiming
  the eSpeak NG data upstream changed; a human cannot "fix" it by updating
  the lock (pinning an Android tag would be wrong), so the workflow never
  returns to a no-op (violates R1/R2). Same fragility for `newfon` tags
  (`V2026.10.26`): an old-line `V*` tag created later would flip the result
  and back.
- Concrete incremental fix: add optional `tag_pattern` (or
  `tag_prefix`/`ignore_prefixes`) to the lock entry schema; for `watched:
  tags` fetch pages (up to a bounded count) and select the highest matching
  version (numeric `_version_key` for semver, date parser for `VYYYY.MM.DD`)
  instead of element 0; additionally verify the locked tag still exists and
  its commit matches via `/git/ref/tags/{ref}`. Configure espeak-ng with
  `^[0-9]+\.[0-9]+(\.[0-9]+)?$`; newfon with `^V[0-9]{4}\.[0-9]{2}\.[0-9]{2}$`.
  Add tests with an out-of-order tag list (`android/*` first, locked tag
  later) asserting `changed=false`.

### D2 — MUST-FIX: all unlisted release assets count as "added"; piper-models is permanently "changed"
- `scripts/plugin_upstreams.py:607-631` (`_compare_assets`:
  `added = set(observed_by_name) - set(expected_by_name)`) and
  `:750-762`; lock entry `plugins/upstreams.lock.json:251,258`
  (`piper-models`: `watched: releases`, `track_latest: false`, 5 curated
  `expected_artifacts`; `artifact_source` absent → defaults `"upstream"`).
- Confirmed live: `k2-fsa/sherpa-onnx` release `tts-models` has 652 assets;
  the live simulation reports `piper-models changed=true` with 647
  `assets_added`; the rendered summary for piper alone is 28,178 characters.
- Failure scenario: every weekly run edits the tracking issue with ~28 KB of
  asset names, forever, burying real changes (violates R1/R2). Each run also
  rewrites the full issue body; if `tts-models` grows past ~1,000 assets,
  the rendered body approaches GitHub's 65,536-char issue-body limit and
  `gh issue create/edit` will fail, breaking the report job (D10).
- Concrete incremental fix: support curated subsets in the lock schema, e.g.
  per-entry `asset_watch: "pinned-only"` (or `ignore_unlisted_assets: true`)
  for `piper-models`: compare only locked expected artifacts (mutation,
  removal, presence) and do not flag the release's other 647 assets. Keep
  `assets_added` strict for releases where the entry enumerates the complete
  asset set (`rhvoice-source` has 1 expected asset; its release has 1).
  Tests: a release payload with extra unrelated assets + `asset_watch:
  pinned-only` must yield `changed=false`; also cap/truncate lists in
  `render_summary_md`/issue body with a pointer to the JSON artifact.

### D3 — MUST-FIX: one failing upstream aborts the whole watch; no partial report/artifact
- `scripts/plugin_upstreams.py:792-796` (`watch_lock` calls `_watch_entry`
  in a list comprehension with no try/except), `:920-933` (`_cmd_watch`
  writes `--out` only after the full walk; any `UpstreamError` returns 1
  with no files), `:931`; workflow `.github/workflows/plugin-catalog-watch.yml:62-104`
  (step fails → upload step skipped → `report` job skipped at `:109`).
- Failure scenario: Debian Sources API returns 503 for `debian/espeak`, or
  GitHub returns 403/secondary-rate-limit for one repo, or one repo returns
  404 (deleted/renamed release tag, e.g. `tts-models`). The entire weekly
  run fails: no JSON/Markdown artifact, no issue update, and changes in
  `rhvoice-*`, `newfon-*`, `espeak-ng` are silently lost. Violates R3
  directly ("one engine/voice failing must not block others"). Tests encode
  the all-or-nothing behavior (`scripts/test_plugin_upstreams.py:1031-1033`,
  `:1245-1247`).
- Concrete incremental fix: wrap each `_watch_entry` in
  `try/except UpstreamError` (and defensive `Exception`), emitting per-entry
  `{"status": "error", "error": str(exc)}` with `changed=false`; keep
  top-level `changed` over successful entries and add top-level
  `"errors": len(...)` / `"error_entries": [...]`. `_cmd_watch` writes the
  report even when some entries fail, and exits 0 (or a distinct code after
  writing). Workflow: add `errors` output; upload artifact with
  `if: always()`; let `report` job run when `changed == 'true'` OR
  `errors == 'true'`, including an "errors" section in the issue body. Add
  a two-entry test (one ok, one raising) asserting the report contains the
  good entry and the error.

### D4 — MUST-FIX: partially pinned entries are silently unwatched and never fail closed
- `.github/workflows/plugin-catalog-watch.yml:56-60` runs `validate`
  without `--require-pinned` (publish workflow uses `--require-pinned` at
  `.github/workflows/plugin-catalog-publish.yml:67-69` and `:492-494`);
  `scripts/plugin_upstreams.py:723-725` returns early with
  `skipped: "needs_pin"` and `changed: false` without any network call;
  `validate --require-pinned` is the only gate (`:882-890`).
- Failure scenario: a new engine or voice is added to `upstreams.lock.json`
  with `needs_pin: true` (valid per schema/validation and documented at
  `docs/PLUGIN_CATALOG_AUTOMATION.md:183-184`). Every weekly run validates
  OK, skips the entry, computes `changed=false` (if others are unchanged),
  skips the report job, and opens no issue. The new voice can stay stuck
  forever with zero signal — violating R4 ("new voices/engines ... must not
  depend ... manual") and R5 (pin missing should fail closed, not hide).
- Concrete incremental fix: pass `--require-pinned` in the watch workflow's
  validate step (fails the run on any pending pin), or (better UX) make
  `watch_lock` include `pending_pin_report(lock)` in `changed`/an explicit
  `pending_pin` top-level flag so the report job opens the issue telling the
  maintainer what to pin. Add test for a lock containing one `needs_pin`
  entry.

### D5 — SHOULD-FIX: no failure surfacing for scheduled runs; artifact lost on watch failure
- `.github/workflows/plugin-catalog-watch.yml:98-104` (upload has no
  `if: always()`), `:109` (report only on success+changed).
- Failure scenario: scheduled run hits GitHub rate limit or Debian outage →
  run fails, no artifact, no issue; only a failed Actions run exists. The
  previous tracking issue stays stale, so a human watching issues sees
  nothing. Fix is covered by D3 (per-entry errors + report on errors +
  artifact always); also consider a job-summary write and documenting that
  the report job is the notification channel.

### D6 — SHOULD-FIX: no persisted watch baseline beyond the lock; repeated notification churn
- Design: state is `plugins/upstreams.lock.json` + the open issue. There is
  no record of "already reported", so a deliberate/deferred upstream change
  re-triggers every week; the issue body is rewritten with a new run URL and
  commit each time (`plugin-catalog-watch.yml:132-146`), and when upstream
  matches the lock again (`changed=false`) nothing closes or comments on the
  open issue (manual close documented at
  `docs/PLUGIN_CATALOG_AUTOMATION.md:198-203`).
- Not a correctness break for a report-only watcher, and no build/rebuild
  occurs, but it is the root enabler of D1/D2 noise. Incremental option: on
  `changed=false`, if an open `plugin-catalog-watch` issue exists, add a
  resolution comment or leave as is (owner choice); optionally keep a small
  tracked/derived `seen` set only if true new-asset detection is wanted
  (prefer D2's config-based `pinned-only` over new state).

### D7 — SHOULD-FIX (documentation/triage): build-revision pin interaction not reflected in watch output
- `plugins/build-revisions.json:1-20` pins `(engine, plugin_version)` →
  revision; `scripts/plugin_build_revisions.py:192-210` fails closed on a
  missing pin; publish resolves pins at
  `.github/workflows/plugin-catalog-publish.yml:384-385` and enforces
  `--require-pinned-revisions` (`:947,1007,1648`). Watch never reads
  `build-revisions.json` or the engine source versions.
- Assessment: upstream bump + missing pin is **fail-closed**, not stuck
  forever, provided triage adds the pin; re-running publish with an unchanged
  plugin version and changed upstream bytes also fails closed on differing
  immutable assets (no overwrite). This matches Addendum 2
  (`docs/adr/0019-plugin-assets-contract.md:260-267`) and R5.
- Gap: the watch issue body (`plugin-catalog-watch.yml:132-146`) links the
  runbook but does not remind that a new upstream version normally requires
  bumping asset/plugin versions and adding a `build-revisions.json` pin
  before publish; a maintainer can burn a 30-minute publish run to discover
  it. Incremental fix: add one line to the issue template and/or have watch
  emit a non-fatal `advisory` listing that `(engine, current plugin version)`
  has no pin (read `plugins/build-revisions.json` + engine version sources is
  heavier; a template note is sufficient for now).

### D8 — SHOULD-FIX (test coverage): no automated check of the watch workflow itself
- `scripts/test_plugin_catalog_publish_workflow.py` simulates the publish
  workflow (YAML parse, `bash -n`, shell heredocs), but no test parses or
  exercises `.github/workflows/plugin-catalog-watch.yml`. CI
  (`.github/workflows/ci.yml:191-214`) runs `scripts/test_*.py` offline, so
  the watch workflow's YAML/shell, `outputs.changed` handoff, skip
  condition, or report-job gh logic can regress silently. The workflow header
  itself says "authored and YAML-validated only". `test_plugin_upstreams.py`
  has no multi-entry test and encodes abort-on-first-error (D3).
- Fix: add `scripts/test_plugin_catalog_watch_workflow.py` (or extend the
  existing simulator) that parses the YAML, runs `bash -n` on each `run`
  block, asserts triggers/permissions/conditions, and feeds a multi-entry
  lock (one failing, one changed, one unchanged) through the watch job's
  JSON step; add unit tests for D1/D2/D4 behavior.

### D9 — NIT/SHOULD-FIX: release-watched entries do not verify tag/commit movement
- `scripts/plugin_upstreams.py:741-762`: `releases` entries only compare
  `/releases/latest` (or `/releases/tags/{ref}` when `track_latest: false`)
  tag name and expected asset URL/size/digest; unlike `tags` entries
  (`:732-740`) there is no locked-commit check. `rhvoice-source`'s only
  expected asset is a 40-byte `fdroid.txt`; a force-moved release tag whose
  assets are unchanged would not be detected at release level (inputs still
  pin source commit independently). Low likelihood; optionally check the
  release's `target_commitish`/tag ref commit. Also `/releases/latest` is
  ordered by creation time, not semver; a maintenance release created later
  could flip `observed_ref` (false positive) — similar root cause to D1.

### D10 — NIT: untrusted upstream strings embedded in issue Markdown; unbounded list size
- `scripts/plugin_upstreams.py:809-843` (`render_summary_md` uses
  `json.dumps` for refs and asset-name lists) and workflow
  `.github/workflows/plugin-catalog-watch.yml:132-146` (`cat "${md}"`).
  JSON escaping does not neutralize Markdown: a compromised upstream could
  name a release/tag/asset with `@user` mentions, backticks/code fences or
  image links; GitHub renders them in the tracking issue. The full asset
  list (647 names now; can grow to >65 KB) also risks exceeding the issue
  body limit (D2). Fix: wrap reported values in fenced code blocks or escape
  backticks/`@`/HTML, and truncate long lists in the issue body (keep full
  detail in the JSON artifact).

### D11 — NIT (docs): documented local watch command is missing required `--out`
- `docs/PLUGIN_DISTRIBUTION.md:1374-1375` shows
  `python3 -I scripts/plugin_upstreams.py watch --lock plugins/upstreams.lock.json`
  but `--out` is required (`scripts/plugin_upstreams.py:965`); copying the
  command fails with argparse usage error. Add
  `--out build/upstreams-watch/upstreams-watch.json` (and `--summary-md`).

### D12 — NIT (R6): no per-target manual dispatch
- `.github/workflows/plugin-catalog-watch.yml:25` declares bare
  `workflow_dispatch` with no inputs; `scripts/plugin_upstreams.py:961-988`
  has no `--entry`/`--engine` filter. Manual dispatch runs all 8 entries
  only, and dispatch on a non-default branch is silently skipped by the job
  guard at `:42-44`. If per-target runs are wanted: add an optional `entry`
  input (and `--entry` repeatable option), or use a temporary filtered lock
  locally. Also note scheduled runs are subject to GitHub's usual delay and
  disable-after-60-days-inactivity behavior.

### D13 — NIT: top-level workflow permissions
- `.github/workflows/plugin-catalog-watch.yml:27-29` declares
  `issues: write` globally while the `watch` job narrows to
  `contents: read` and only `report` uses `issues: write`. Effective
  permissions are already correct; setting top-level `contents: read` (or
  `{}`) and keeping `issues: write` only on `report` is clearer defense in
  depth. `persist-credentials: false`, no PR/push trigger, repository guard
  and per-job split are otherwise good and satisfy the blast-radius concern.

## Requirement-by-requirement notes

1. **No-op:** There are no build/publish steps anywhere in the watch
   workflow; `report` is gated on `changed == 'true'`. So structure is right,
   but D1/D2 keep `changed == 'true'` forever even with no real upstream
   change. Fix D1/D2 and pin the genuine espeak 1.48.15 bump (lock PR) and
   the no-op holds. Note the workflow uploads the small report artifact even
   when unchanged (fine).
2. **State:** baseline is the committed lock; deterministic JSON/Markdown
   (`render_watch_json`/`render_summary_md`); issue dedupe edits lowest open
   issue and closes duplicates; reruns after a successful run are idempotent;
   no lost updates because nothing is written to the repo. Gaps: D3
   (partial run loses everything), D4 (pending pins invisible), D6 (no
   last-reported marker / no resolution on unchanged).
3. **Independence:** entries are iterated sequentially (~9 HTTP calls, no
   matrix needed at this size), but error handling is all-or-nothing (D3).
   Fix per-entry error capture and the workflow gate; 20-min timeout with
   20-s per-request timeout is adequate.
4. **New voices:** pinned new entries are independent; unpinned new entries
   are silently skipped (D4). Publish remains manual/all-engine (out of
   scope, flagged below).
5. **Pins / immutable assets:** watch is read-only and cannot overwrite
   anything; publish fails closed on missing pins and differing existing
   assets (D7). Triage guidance gap only.
6. **Operations:** weekly Monday 04:17 UTC + manual dispatch; per-job least
   privilege; concurrency `plugin-catalog-watch` with
   `cancel-in-progress: false`; timeouts 20/10 min. Missing per-target
   dispatch (D12) and failure notification path (D5).

## Prioritized must-fix list

1. **D3** — per-entry error isolation + partial report/artifact/issue
   (blocks R3 and hides all diffs when any single upstream fails).
2. **D1** — stop using `/tags?per_page=1`; match configured tag pattern and
   verify locked tag ref (currently permanent false positive for
   `espeak-ng-data`).
3. **D2** — curated-subset asset comparison for `piper-models` (or explicit
   `pinned-only` semantics) + truncate lists in summary (currently permanent
   false positive with 647 "added" assets and ~28 KB issue body).
4. **D4** — fail closed on `needs_pin` entries (use `--require-pinned` in
   watch validate or include pending pins in `changed`).
5. **D8** — add workflow simulation/unit tests for the above (one failing
   entry, out-of-order tags, extra release assets, pending pin).
6. **D5/D6** — surface watch errors through the report issue, upload artifact
   always, and decide the unchanged-resolves-issue policy.
7. **D7/D9/D10/D11/D12/D13** — incremental cleanup/docs.

None of these require a redesign: D1–D4 are contained in
`_watch_entry`/`watch_lock`/`_cmd_watch` plus two workflow conditions and a
few lock-schema fields; D8 mirrors the existing publish-workflow simulator.

## Risks / open questions

- **Publish remains monolithic (out of watch scope):**
  `plugin-catalog-publish.yml` builds all five engines on each dispatch and
  one failing engine/smoke row blocks the whole publish. If the owner's
  "new voice independent" goal extends to publication, that workflow needs
  per-engine jobs/matrix; watch cannot solve it.
- **Digest availability:** `_compare_assets` (`:626-630`) checks `sha256`
  only if GitHub's release-asset `digest` field is present; if null and
  URL/size are unchanged, an in-place upstream asset replacement would be
  missed. Downloading to hash is expensive (67 MB models); acceptable risk,
  confirm GitHub now populates `digest` for `tts-models` assets.
- **Debian version source:** `_get_debian_latest` takes the numeric max over
  all suites returned by sources.debian.org (including experimental if
  present); could flag non-stable Debian versions for `debian/espeak`.
- **Raw `espeak-data` drift:** first real run will legitimately flag
  `1.48.04 → 1.48.15` for `espeak-data`/`espeak-native-source`; confirm the
  owner intends to bump the lock (and rebuild classic eSpeak data) rather
  than suppress it.
- **GitHub Actions scheduling:** no watch runs have happened yet; first
  scheduled execution is 2026-12-28. No validation of the report job's `gh`
  commands has ever run against GitHub.
