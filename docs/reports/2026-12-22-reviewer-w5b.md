# W5b verified-reload review (adversarial)

Date: 2026-12-22
Reviewer: reviewer
Recommendation: **FIX** (high confidence)

Scope: uncommitted W5b implementation of ADR-0017 §2.6 verified reload:
`cmd/voicegod/{reload.go,runtimestatus.go,main.go}`, engine reconcile/retire
under `internal/plugin`, TLS `ReloadWithResult` under `internal/transport`,
server snapshot/pin handling, dispatcher defaults, runtime schema/writer,
systemd units, `scripts/with_test_tmp.sh`, and the corresponding tests/docs.
No code was modified and nothing was committed.

## Summary

The core layering is sound: immutable engine snapshots, atomic `Server`
snapshots, candidate overlay validation, prepare/commit/retire separation,
atomic runtime.json writes with identity-checked removal, and the
`ReloadWithResult` last-good semantics all hold up under review and targeted
tests. The blocking problems are integration-level:

1. **MUST-FIX** `runtime.json` is published before SIGHUP is installed and
   before listeners/serve are READY, creating a window where verified
   `ctl reload` / plugin auto-reload can terminate the daemon via Go's
   default SIGHUP disposition.
2. **MUST-FIX** shutdown phase 0 joins the reload worker without a budget
   while `config.Load` is not cancellation-aware, and a cancelled pass can
   still race past the final context check into `Commit` and partially
   swap server/dispatcher snapshots on the supervisor-closed path.
3. **SHOULD-FIX** recovery-key reloads apply live but are absent from
   `changed[]`.
4. **SHOULD-FIX** `last_reload.mtls.outcome = "skipped"` documented in four
   docs is unreachable in runtime.json; partial mTLS successes are reported
   as plain `failed`.
5. **SHOULD-FIX** an EXCLUDED engine pinned by a session leaks through
   `GET OUTPUT_MODULE` and makes the SSIP read verbs mutually inconsistent,
   contrary to ADR-0017's hidden-EXCLUDED and pinned-fallback rules.

## MUST-FIX

### M1. `runtime.json` is published before SIGHUP is handled and before READY

Files:

- `cmd/voicegod/main.go:775-779` creates `status` and calls
  `status.SetActive(runtimeStateForLoaded(loaded, 0, runtimeTransport, nil))`,
  which writes `runtime.json`.
- `cmd/voicegod/main.go:812` starts the reload worker, which is where
  `signal.Notify(w.sigCh, syscall.SIGHUP)` is installed
  (`cmd/voicegod/reload.go:114`).
- `cmd/voicegod/main.go:788` starts TLS watchers after runtime.json is
  published; startup failure here returns, briefly leaving runtime.json for a
  dead/exiting process until the deferred `status.Close` runs.
- `cmd/voicegod/main.go:863`, `:884-913` start `Serve` and send READY only
  after publication.
- `cmd/voicegod/main.go:403-405` `runSignalContext` installs only SIGINT and
  SIGTERM. The old `startSIGHUPHandler` (`main.go:411-445`) is dead code and
  is not called.

Failure scenario: the daemon binds listeners in `server.New`; `main` writes a
valid, identity-verified `runtime.json`; before line 812 runs, an operator's
`voicego ctl reload` or a plugin-install auto-reload reads the verified file
and sends SIGHUP. SIGHUP has no Go handler yet, so the default disposition
terminates `voicegod` immediately. The window also covers a failing
`tlsMgr.Start`: runtime.json points at a process that is about to exit.
Separately, ADR-0017:126 says runtime.json is written "after a successful boot
(listeners ready)"; the file exists before `Serve` starts and before READY.

Required fix: install SIGHUP handling before any externally visible runtime
artifact (or make the worker/relay start before status publication), and
publish the initial runtime.json only once listeners are started/READY (or
move the initial `status.SetActive` to after `srv.Started()`/READY while
keeping a bounded SIGHUP-swallow relay from early startup). Add a regression
test or a clear ordering assertion if feasible.

### M2. Unbounded reload join in shutdown phase 0 plus commit-cancellation race

Files:

- `cmd/voicegod/main.go:935-938`: `stopAccepting` calls
  `reload.StopWorker()` **before** `srv.StopAccepting()`.
- `cmd/voicegod/shutdown.go:154-159`: phase 0 runs `stopAccepting`
  synchronously with no context and no timeout, despite its "non-blocking"
  comment and the package comment that shutdown never waits past the caller
  deadline.
- `cmd/voicegod/reload.go:163-168`: `StopWorker` does `w.cancel(); <-w.done`
  with no bound.
- `internal/config/load.go:90-96`: `LoadWithOverlay` checks `ctx.Err()` only
  once before reading; `ov.readFile`/`os.ReadFile` are not cancellable.
- `cmd/voicegod/reload_test.go:563-650`: the FIFO test itself proves a reload
  pass blocks in `config.Load` until an external writer writes to the FIFO.
- `cmd/voicegod/reload.go:272-278`: final `ctx.Err()` check immediately
  precedes `w.sup.Commit(prep)`; cancellation after the check still enters
  Commit.
- `internal/plugin/supervisor_reconcile.go:752-765`: when the supervisor is
  closed, `Commit` returns `&Retired{leftover}` with no error and does not
  publish staged entries. `runPass` (`reload.go:278-328`) does not detect
  this and proceeds to swap the server `RuntimeSnapshot`, update recovery and
  dispatcher defaults, increment generation, and record `accepted`; the
  staged leftover is retired/cancelled but the server and dispatcher now hold
  candidate defaults/routing against an uncommitted supervisor map.

Failure scenarios:

1. SIGTERM/SIGINT arrives while a reload pass is blocked reading a FIFO,
   FUSE/NFS mount, or otherwise slow root/engine config. Shutdown blocks in
   phase 0 forever (or until the I/O unblocks), past the `grace` deadline,
   leaving listeners accepting connections and sessions/engines/sinks
   undrained. systemd must eventually SIGKILL. Because `srv.StopAccepting()`
   is after the join, new connections continue to be accepted during the
   hang.
2. A pass passes the `ctx.Err()` check at `reload.go:272`, shutdown cancels
   the worker and closes the supervisor, then the pass enters `Commit`. The
   closed path returns a non-error `Retired`, and the pass publishes
   candidate snapshot/defaults/dispatcher state and runtime.json generation
   without a matching supervisor commit.

Required fix: stop accepting first (and ensure it is independent of reload
join); give the worker join a phase budget or otherwise make it non-blocking
with a bounded wait; make config file reads cancellation-aware (or bound
them) so `StopWorker` can return; add a commit guard tied to both
`ctx.Err()` and supervisor closure, and make `Commit` report the closed state
explicitly (or have `runPass` abort/skip snapshot swap when commit was not
published). Also check ctx before/around `PlanReconcile` (currently called
without an intervening ctx check at `reload.go:231-233`).

## SHOULD-FIX

### S1. `changed[]` omits live `[engines].recovery_*` changes

Files:

- `cmd/voicegod/reload.go:290` applies
  `UpdateRecoveryPolicy(applyEngineRecoveryConfig(...))` on commit.
- `cmd/voicegod/reload.go:580-662` `computeReloadChanged` emits only
  engine add/remove/replace/keep/excluded, `engines.plugin_dir`, drop-in
  tokens, and `defaults.*` tokens. There is no recovery token.
- `internal/runtime/schema.go:164-179` has no recovery token helper.
- `docs/adr/0017-voicego-ctl-and-plugin-distribution.md:136,157` says
  `recovery_cooldown*`/`recovery_max_attempts` are reloadable and step 7
  records changed items; `docs/CLI.md:327-331` lists recovery keys as
  reloadable.

Failure scenario: an operator changes only
`engines.recovery_cooldown = "30s"` and reloads. The daemon applies the new
policy live, records outcome `accepted`, and reports `changed: []`; status
and diff consumers conclude nothing changed. If the operator edits a drop-in
file in place (same path, different bytes), `dropInChangedTokens`
(`reload.go:664-681`) reports `engines.d:+<path>`, mislabeling a content edit
as an added drop-in. The token-list contract should include recovery keys
and distinguish changed drop-ins from added ones (or document the existing
encoding).

### S2. `last_reload.mtls.outcome = "skipped"` is unreachable; partial success is flattened to `failed`

Files:

- `cmd/voicegod/reload.go:340-355` `reloadMTLS` returns `skipped` only when
  `ctx.Err() != nil`.
- `cmd/voicegod/reload.go:187-189` returns immediately after `reloadMTLS`
  when ctx is cancelled, before any `w.reject` or status write. The worker's
  outer loop also exits on ctx cancellation (`reload.go:132-138`).
- `cmd/voicegod/reload.go:348-352` checks `res.Err()` before `res.Changed()`.
  mTLS tests explicitly construct both-changed-with-error combinations
  (`internal/transport/tls_reload_test.go:255-280`), but the worker records
  only `failed` with the joined error and loses which side changed.
- `docs/CLI.md:352-377`, `docs/ARCHITECTURE_V2.md:342-361`,
  `MTLS_SETUP.md:134-144`, and `CHANGELOG.md:70-80` all promise that
  `last_reload.mtls.outcome` can be `skipped` (pass cancelled), including
  when mTLS is disabled.
- `cmd/voicegod/reload.go:307-309` marks outcome
  `accepted_with_warnings` when mTLS failed but does not append a warning
  diagnostic (only `mtls.error` carries the failure); an
  `accepted_with_warnings` record can have `warnings: []`.

Failure scenario: reload pass is cancelled (for example, shutdown during a
slow prepare) after `reloadMTLS` returns `skipped` or between checks; docs
say `runtime.json` records `mtls.outcome: "skipped"`, but no record is
written. Separately, if cert rotation succeeds while the revoked file is
corrupt, `runtime.json` says only `mtls: {outcome: "failed", error: ...}` even
though the live certificate changed; operators cannot see partial success.
No reload-worker test injects a `TLSManager` to catch either behavior.

Required fix: either record a `skipped` result where the contract says it is
recorded (and bump generation/rewrite runtime.json), or change the four docs
and schema/test if cancelled passes are intentionally unrecorded; decide and
test the partial-success mapping (preserve flags or at least return an
actionable warning in `warnings[]`).

### S3. EXCLUDED pinned engine is exposed and gives contradictory SSIP answers

Files:

- `internal/server/session.go:501-512` `enginePresent` returns true for
  `dir.IsExcluded(name)`.
- `internal/server/session.go:514-528` `pinnedEngine` therefore returns an
  excluded pin (comment says SPEAK intentionally returns 703 and never
  mutates the pin).
- `internal/server/session.go:2507-2519` `effectiveEngineName` returns that
  excluded name; `cmdGet OUTPUT_MODULE` (`session.go:1788-1806`) exposes it.
- `internal/server/session.go:2868-2874` `lookupEngineCatalog` rejects
  EXCLUDED, so no-argument `X-LANGUAGES` (`session.go:2690-2706` via
  `:2699`) and `X-VOICES` (`session.go:2746-2805`) return the unknown-engine
  4xx instead of falling back.
- `LIST SYNTHESIS_VOICES`/`LIST LANGUAGES` (`session.go:2438`, `:2494`)
  call `resolveCurrentCatalog` (`session.go:2527-2548`), where
  `engineListed` is false for EXCLUDED, so they fall back to
  `Defaults.Engine`.
- `enqueueSpeakOpts` uses `enginePresent` for defaulting, so a pinned
  EXCLUDED engine targets the excluded engine and returns 703 instead of
  defaulting.
- `internal/server/session.go:2523` comment still says the pin defaults to
  the server default "at construction", stale after reload snapshots.

Contradiction/failure scenario: after a reload excludes engine `foo` that a
session selected with `SET OUTPUT_MODULE`, `GET OUTPUT_MODULE` returns `foo`
(hidden EXCLUDED name), `LIST SYNTHESIS_VOICES` serves the new default's
catalog, `X-VOICES` returns 4xx unknown engine, and `SPEAK` returns 703
rather than falling back. ADR-0017:133 says EXCLUDED engines stay hidden and
ADR-0017:151 says a session pinned to a disappeared engine falls back for
`GET OUTPUT_MODULE`, no-arg `X-VOICES`/`X-LANGUAGES`, and request defaulting
without clearing the pin. Either implement one consistent fallback for
EXCLUDED pins (preferred, matching ADR), or explicitly document and test an
exception; the current split behavior cannot be reconciled with both
statements. Add a reload+session test covering an EXCLUDED pin across all
four verbs and SPEAK.

## NIT / lower-risk findings

### N1. Legacy `[[include.speech]]` content edits are silently ignored

`internal/config/digest.go:12-21` has no speech input kind and
`internal/config/load.go:141-142,385-416` loads legacy speech engine
content without collecting inputs. `cmd/voicegod/reload.go:482-492` pins
`Include.Speech` and `Engines`/`EngineBytes` to the active loaded config,
while `mergeEffectiveInputs` (`reload.go:507-522`) keeps no speech inputs and
`classifyRestartRequired` (`reload.go:833-838`) compares only speech include
paths, not content. Editing an included legacy speech file in place yields
`accepted`, empty `changed`, no `restart_required_files`, unchanged digest,
and old legacy content active. Impact is low because `docs/CONFIG.md:857-882`
declares legacy `[[include.speech]]` superseded by `[engines]` + plugins for
v2 and startup requires `[engines]`; still the classifier special-cases
speech paths, so either report speech content as restart-required or drop
legacy handling and state it. Add a test if retained.

### N2. `desiredEnginesForReload` zero-engine rule differs from ADR wording

`cmd/voicegod/reload.go:531-533,570-572` rejects zero configured engines and
zero enabled engines unconditionally, whereas ADR-0017:131 says reject when
the listed-engine set would be empty "and is not already empty". Startup
validation makes an already-empty listed set unlikely, so this is theoretical
unless a boot with all engines excluded/disabled exists. Consider aligning
the check with the effective old/new listed sets and a test.

### N3. `schema.go` cites nonexistent ADR sections

`internal/runtime/schema.go:1-3` cites ADR-0017 §7.1/§7.6; ADR-0017 has
sections 0-5 only. Update the citation to the actual section/decision id.

### N4. Digest asymmetry for restart-required-only edits

`buildEffectiveLoaded` pins active output files (`reload.go:501`,
`mergeEffectiveInputs` `:507-522`) but keeps candidate root non-reloadable
sections' root input hash in `eff.Inputs`. A root edit changing only
`[server]` is accepted and reports `restart_required`, yet `config_digest`
changes to the candidate root file while server settings are unchanged; an
output endpoint content edit changes `restart_required_files` but not the
digest. Both may be intentional ("files in effect" vs "root file"), but the
docs' digest formula and `config_digest` semantics should state which side
wins and ideally be consistent. Low impact for `ctl diff/status`.

### N5. Minor ordering/cleanup observations

- `UpdateRecoveryPolicy` runs after `Commit` (`reload.go:290`); a newly
  staged generation was constructed with the old policy
  (`internal/plugin/supervisor_reconcile.go` `newStagedGeneration`). It is
  immediately updated before traffic, so likely harmless, but applying the
  candidate policy to staged generations before publish would avoid a
  transient old-policy window on a fast event.
- `PlanReconcile` error path (`reload.go:231-233`) has no ctx check; a
  cancellation racing a plan error records a rejection during shutdown.
- `reloadCertStatus` logs/stores even when the cert is unchanged, and
  `ReloadWithResult` holds `reloadMu` separately for cert and revoked loads;
  a concurrent fsnotify watcher can interleave between the two, so the
  SIGHUP pass result may report one side as unchanged/reloaded based on
  another goroutine's update. State is safe (each operation is serialized);
  stats/diagnostics may be ad hoc.
- `Supervisor.currentRecoveryPolicy` appears unused dead code (verify with
  `grep`).
- `scripts/with_test_tmp.sh:126` clears INT/TERM/HUP inside `cleanup`; a
  second signal during slow `rm -rf` can kill cleanup and lose the captured
  exit code (normal completion preserves `rc`). Fix core behavior is good:
  cleanup is error-tolerant and returns the wrapped command's status.
- `runtime.json` multi-daemon same-directory overwrite remains a documented
  limitation (architect report:486); identity-checked removal preserves a
  foreign daemon's file (tests cover it).

## Test coverage and determinism

Targeted commands run (local toolchain, one at a time, wrapped with
`scripts/with_test_tmp.sh`, isolated runtime dir; no production service or
audio touched):

- `go vet ./cmd/voicegod ./internal/runtime ./internal/transport
  ./internal/plugin ./internal/server ./internal/dispatch ./internal/config`
  — clean.
- `go test -count=1 ./internal/runtime ./internal/transport -run
  'TestReload|TestRuntime|TestResolveRuntime|TestWriteRuntime|TestRemoveRuntime'`
  — pass.
- `go test -count=1 ./cmd/voicegod -run
  'TestReload|TestRuntimeStatus|TestClassifyRestartRequired|TestBuildEffectiveLoaded|TestDispatchValidateDefaultsAndUpdateDefaults|TestResolveEffectiveDefaultEngine'`
  — pass.
- `go test -count=1 ./internal/plugin -run
  'Test.*(Reconcile|Recovery|Retire|Prepare|Commit|Excluded|Snapshot)'`
  — pass (11.7 s).
- `go test -count=1 ./internal/server ./internal/dispatch -run
  'Test.*(Snapshot|Excluded|Pinned|OutputModule|Defaults|Swap|Drop)'`
  — pass.
- `go test -race -count=1 ./internal/transport ./internal/runtime
  ./cmd/voicegod -run 'TestReload|TestRuntimeStatus|TestClassifyRestartRequired|TestBuildEffectiveLoaded|TestDispatchValidateDefaultsAndUpdateDefaults'`
  — pass.

Coverage gaps that would not have caught the findings above:

1. No reload-worker test with a `TLSManager`: no assertion for `disabled`,
   `unchanged`, `reloaded`, `failed`, `skipped`, or partial cert/revoked
   success in `runtime.json`.
2. No test for recovery_* appearing in `changed[]` or drop-in content
   edits vs additions.
3. No test that `StopWorker`/shutdown returns when a reload pass is blocked
   in `config.Load` (the FIFO test intentionally blocks and then writes);
   no test for cancellation between the final ctx check and Commit, nor the
   supervisor-closed Commit path.
4. No reload+session test for an EXCLUDED pinned engine across GET
   OUTPUT_MODULE, LIST/X-* catalog verbs, and SPEAK defaulting. No
   zero-listed-engine rejection test at the worker level.
5. No test for legacy `include.speech` content edits or restart-required-only
   digest behavior.
6. The SIGHUP FIFO test (`reload_test.go:563-650`) is sequential and
   non-parallel and passed deterministically in this run; the final
   `150ms` no-extra-generation assertion is timing-based, though the FIFO
   removal makes a third pass fail fast. Keep an eye on slow CI hosts.
7. `internal/transport/tls_reload_test.go` covers manager semantics well
   (independence, last-good retention, joined errors, changed/error
   combinations), but cannot catch the worker's mapping of those results.

## Docs contradictions (no wording nits)

- **runtime.json timing:** ADR-0017:126 and architect report:486 say written
  after successful boot (listeners ready/at least bound and engines
  prepared), and SIGHUP handled after boot; `cmd/voicegod/main.go:778`
  publishes it before `reload.Start` (`:812`), before `tlsMgr.Start`
  (`:788`), and before `Serve`/READY (`:863`, `:884-913`).
- **mTLS skipped:** `docs/CLI.md:352-377`, `docs/ARCHITECTURE_V2.md:342-361`,
  `MTLS_SETUP.md:134-144`, and `CHANGELOG.md:70-80` say `skipped` can be
  recorded in `last_reload.mtls.outcome`; the implementation never records
  it (`reload.go:187-189,340-355`).
- **SIGHUP never default-terminates:** `MTLS_SETUP.md:144` says SIGHUP is
  never ignored or allowed to fall through to Go's default terminate
  disposition; before `reload.Start` installs the handler, a SIGHUP does
  exactly that (relates to M1). `docs/ARCHITECTURE_V2.md:340` says installed
  for the whole daemon lifetime.
- **EXCLUDED hidden / pinned fallback:** ADR-0017:133 and :151 say EXCLUDED
  engines stay hidden and pinned disappeared engines fall back for GET
  OUTPUT_MODULE/no-arg X-VOICES/X-LANGUAGES/defaulting; current session code
  exposes an excluded pin via GET OUTPUT_MODULE and splits behavior across
  verbs (`session.go:501-528,1788-1806,2438,2494,2507-2548,2690-2706,2746-2805,2868-2874`).
- **changed items:** ADR-0017:136,157 and `docs/CLI.md:327-331,374-377` imply
  reloadable recovery-key changes are reported in `changed[]`; they are
  applied but not emitted (`reload.go:290,580-662`; `schema.go:164-179`).
- **Legacy speech includes:** `docs/CONFIG.md:857-882` says legacy
  `[[include.speech]]` is superseded by `[engines]`/plugins, while the
  reload classifier still treats speech include paths as restart-required
  and pins legacy speech config content (`reload.go:482-492,833-838`).

## Verified positive points

- `internal/plugin/supervisor_reconcile.go`: immutable Plan/Prepare/Commit
  with staged generations, strict-vs-warn distinction, ctx-aware prepare
  cancellation, bounded per-generation teardown, marker handling, retired
  drain via `clientTracker.waitZero` with stopCtx/ctx/timer, and wg/closed
  handling in Commit/Retire all reviewed and consistent.
- `internal/server/session.go`: per-command snapshot capture and
  settings-mask handling avoid a cmdSnap cross-goroutine race; snapshot
  swaps are immutable; `server.go` normalizes nil/empty snapshots.
- `internal/dispatch`: ValidateDefaults/UpdateDefaults validate before
  mutating and keep routing unchanged on error.
- `internal/transport/tls.go`: `ReloadWithResult` reports independent
  cert/revoked changes, joins errors, keeps last good, and tests cover the
  matrix; watcher and SIGHUP both serialize through `reloadMu`.
- `cmd/voicegod/runtimestatus.go`: identity (`/proc/self/exe`,
  `/proc/self/stat` field 22, boot_id, euid), atomic 0600 temp+fsync+rename,
  SameFile/identity-checked removal, and nil-receiver safety are tested;
  transport selection handles `unix` and `unix+tls`.
- `scripts/with_test_tmp.sh`: preserves wrapped exit status through cleanup
  failures, isolates XDG/TMPDIR, enforces socket path length, and keeps
  production paths out of tests.
- `internal/server/session_w6_test.go`: critical-drop test is now
  deterministic (no HELLO, writer blocked in DetectBinary, drop counting
  asserts no critical writes dropped).
