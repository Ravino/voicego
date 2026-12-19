# Reviewer report: supervision and service hardening

- **Date:** 2026-12-19
- **Reviewer role:** adversarial review (read-only; no source edits, no daemons, no
  audio devices, no production paths, no systemd/session bus interaction)
- **Branch:** `feat/supervision` (uncommitted work on baseline `main` `d011089`)
- **Inputs:** `docs/reports/2026-12-19-architect-supervision-contract.md`,
  `docs/reports/2026-12-19-reviewer-audit.md`,
  `docs/reports/2026-12-19-ccpp-audit.md`, `docs/CONFIG.md`,
  `docs/DEPLOYMENT.md`, `contrib/systemd/*`, the full diff and untracked files.
- **Tests run (see Evidence):** targeted `-race` suites for `internal/plugin`,
  `internal/sdnotify`, `internal/transport`, `plugins/output/jack2`,
  `cmd/voicegod` supervision tests, full `-race` for
  `internal/dispatch`, `internal/server`, `internal/metrics`; real-tag compile
  `go build -tags jack_real ./plugins/output/jack2` (exit 0); `gofmt -l` clean.
- **Out of scope / not re-verified:** live systemd (READY/watchdog/sandbox/
  `RuntimeDirectoryPreserve`), live JACK/RT audio, `make verify-ldd` (no
  `go.mod` changes and no new cgo outside `plugins/output/jack2`; real-tag
  compile checked), and the deferred S-9 test-harness cleanup.

## Verdict

**Not ready to merge as-is.** The architecture and most of the implementation
are sound and unusually well tested, but there are five must-fix defects
(one hard-invariant violation, one unsafe stale-reaping behavior, one
feature/documentation break under the shipped sandbox, one metric-contract
defect, and one launcher/shutdown race) plus several should-fix gaps and
missing contract deliverables (notably the S-8 static unit gate and the S-3
integrated shutdown harness).

---

## Must-fix

### MF-1. Eager engines inherit the systemd activation listening fd (I-P4)

- **Locations:** `cmd/voicegod/main.go:348` (`supervisor.Boot(rootCtx)` runs
  first), `cmd/voicegod/main.go:445` (`loadSocketActivation`), `cmd/voicegod/main.go:450`
  (`buildListenersWithActivation`), `cmd/voicegod/activation.go:141-194`
  (`claim` is where `net.FileListener` dups with CLOEXEC and the inherited fd is
  closed).
- **Contract:** I-P4 (`architect-supervision-contract.md:95-96`, §1.2 item 4
  `:131-137`): engine children must never inherit systemd activation/notify
  variables **or the daemon's listening file descriptors**, and a test must
  check the child's fds after activation start.
- **Failure scenario:** Under `voicegod.socket`, fd 3 (the listening socket) is
  inherited without CLOEXEC. `Boot` eagerly spawns engines **before**
  `loadSocketActivation`/`claim`. Go's `exec` preserves non-CLOEXEC fds >= 3, so
  every eager engine child inherits the live SSIP listening socket (and any
  other `LISTEN_FDS` descriptors until claim closes them). `sanitizedEnv`
  removes `LISTEN_*` from the env, so the child does not know it is a listener,
  but the fd is still open: it can be inherited further, holds the socket open
  across daemon exit, and is a direct I-P4 violation. Lazy engines spawned
  after claim are unaffected because claim dups with CLOEXEC and closes the
  original.
- **Why tests missed it:** `cmd/voicegod/activation_test.go:285-460` starts a
  helper that builds listeners/server and serves HELLO, but never boots the
  supervisor or spawns an engine; `internal/plugin/proc_linux_test.go:266-318`
  checks env only, not child fds.
- **Fix:** Validate/parse activation and set CLOEXEC on all inherited
  `LISTEN_FDS` descriptors (or claim the listener) **before** `supervisor.New`/
  `Boot`, and close unselected fds on early error paths. Add a test with a fake
  activation env that starts an eager stub child and asserts its
  `/proc/self/fd` has no listening socket and no `LISTEN_*` env (and that
  unselected activation fds were closed).

### MF-2. Stale plugin-dir reaping can delete a live sibling daemon's socket dirs

- **Locations:** `internal/plugin/runtime.go:13-17` (`processStart`),
  `internal/plugin/runtime.go:61-111` (`ReapStaleRuntimeDirs`/
  `reapStalePluginDirs`), `cmd/voicegod/main.go:467` (called after
  `server.New`), `internal/plugin/runtime.go:62-66` (the "only one live daemon
  owns the directory" assumption).
- **Failure scenario:** The runtime plugin dir is shared per user (`$XDG_RUNTIME_DIR/voicego/plugins`,
  or `/tmp/voicego-<uid>/plugins` when `XDG_RUNTIME_DIR` is unset), independently
  of the socket path. The caller's claim that the UNIX instance lock guarantees
  sole ownership is false when a second daemon uses a different
  `transports.unix.path`, runs TCP-only (`transports.unix.enabled=false` → no
  UNIX lock at all), or uses the `/tmp` fallback. If daemon A starts its
  engines, then daemon B starts later, A's live `plugin-dir*` entries have
  mtime before B's `processStart`; B's `ReapStaleRuntimeDirs` removes them.
  Concrete failure: A is in the middle of starting a slow engine (socket dir
  created, plugin not yet connected) when B starts; B deletes A's socket
  directory → A's handshake fails and the engine is excluded. Running engines
  lose their gRPC socket path on reconnect. This violates the review safety
  requirement "never delete sibling/user dirs" and the contract's lock
  precondition (§1.6).
- **Also:** the reaper's only liveness signal is mtime vs `processStart`, which
  is clock-sensitive (a backwards clock step can make own live dirs eligible).
- **Fix:** Establish real ownership of the runtime dir before reaping: e.g.,
  hold an exclusive flock in `<runtimeBase>/plugins/.lock` for the daemon
  lifetime (and only reap while holding it), or scope each daemon's plugin dir
  to its socket path/instance; skip reaping entirely when the instance lock
  was not acquired. Add a two-process test (sibling live daemon's dirs must
  survive; only pre-start dirs of dead owners are removed). Keep the existing
  symlink/uid/mtime checks.

### MF-3. SIGUSR2 pprof bundles are still written to `/tmp`; docs/unit claim state dir; broken under the shipped sandbox

- **Locations:** `cmd/voicegod/main.go:998-1005`
  (`prefix := fmt.Sprintf("/tmp/voicegod-%d-%d", pid, ts)`), versus
  `docs/DEPLOYMENT.md:162`, `:259-260`, `:525`,
  `contrib/systemd/README.md:161-175`,
  `contrib/systemd/voicegod.service:43-44`, `:74-75` (all claim
  `~/.local/state/voicego/profiles` / `%S/voicego/profiles`).
- **Contract:** §1.6 item 3 (`architect-supervision-contract.md:427-445`)
  explicitly requires moving the daemon's bundle base to
  `$XDG_STATE_HOME/voicego/profiles` (falling back to `/tmp` only when the
  state dir is unavailable) and updating the docs.
- **Failure scenario:** The shipped unit sets `ProtectSystem=strict` and
  `ReadWritePaths=%S/voicego %t/voicego`, so `/tmp` is read-only. Operator sends
  `SIGUSR2`; `openPprofFile` for `/tmp/voicegod-...` fails with EROFS/EACCES;
  the daemon logs failure and produces no bundle. The docs then direct the
  operator to `~/.local/state/voicego/profiles/`, where nothing is ever
  written. Neither the code move nor the doc correction was done.
- **Fix:** Derive the base from `$XDG_STATE_HOME` (default
  `~/.local/state`) `/voicego/profiles`, create it 0700, fall back to
  `os.TempDir()` only on failure; update tests to assert the resolved path and
  O_EXCL behavior; keep docs consistent. This also makes the unit's
  `StateDirectory`/`ReadWritePaths` comment true.

### MF-4. Wedge crashes are misclassified as `health`, and the global restart metric is double counted

- **Locations:** `internal/plugin/supervisor.go:295-309` (`RestartOnWedge`
  sends `fmt.Errorf("dispatcher wedge: ...")` without wrapping
  `errCrashWedge`; success log also omits `cause="wedge"`),
  `internal/plugin/plugin.go:25-44` (`errCrashWedge` exists but is only used by
  `crashReasonOf` and the unit table; `crashReasonOf` defaults unknown errors
  to `"health"`), `internal/dispatch/triple.go:1144-1145`
  (`metrics.EngineRestart()` global increment on wedge detection),
  `internal/metrics/metrics.go:642-652` (`EngineRestartOK` also increments the
  global `engineRestarts`), `cmd/voicegod/engineadapter.go:95-96` (ignores
  `RestartOnWedge` error), and `DESIGN_OBSERVABILITY.md:149-151` (claims
  `reason=wedge` and that the unlabeled restarts total is the global sum).
- **Failure scenario:** Dispatcher wedge fires → `RestartOnWedge` queues a
  plain error → manager `crashReasonOf` returns `"health"`; Prometheus
  `voicegod_engine_crashes_total{reason="wedge"}` never increments (operator
  dashboards alerting on wedge see health instead). The wedge path increments
  global `voicegod_engine_restarts_total` by 1; when the respawn reaches READY,
  `EngineRestartOK` increments the global again and the per-engine series by
  1 → global = per-engine + 1 (violating the documented "global remains the
  sum"). A wedge sent to a dead/unknown engine still increments the global with
  no restart at all.
- **Contract:** §1.3 "RestartOnWedge logs with `engine`, `cause="wedge"`" and
  §1.4/§8 metric semantics.
- **Fix:** Wrap `errCrashWedge` in `RestartOnWedge` (and log `cause="wedge"`);
  remove the dispatcher `EngineRestart()` global increment or make it a
  distinct dispatcher-wedge counter; make the unlabeled restarts metric equal
  the sum of per-engine `engine_restarts_total{engine}`. Add a manager-level
  wedge test (dispatcher Router fake → RestartOnWedge) that scrapes
  `reason="wedge"` and checks global == sum; verify `RestartOnWedge` errors are
  logged.

### MF-5. Launcher/Shutdown race: submitted `Start` can outlive `run`, group-kill snapshot runs before launcher stop, and `launcher.close` is unbounded

- **Locations:** `internal/plugin/launcher.go:55-89` (`run`'s second select
  returns `errLauncherClosed` on `<-l.stop` while the submitted `fn` may still
  be running, contradicting the comment at `:55-57` "once submitted the task
  always runs"), `internal/plugin/runner.go:52-63` (`Start` runs `cmd.Start()`
  and `onStarted` on the launcher thread; when `run` returns early, `Start`
  returns an error while the task can still start a child), `internal/plugin/supervisor.go:480-485`
  (timeout branch calls `killAllProcessGroups()` **before**
  `launcher.requestStop()`), `internal/plugin/supervisor.go:469-470` (done
  branch calls unbounded `s.launcher.close()`), `internal/plugin/plugin.go:889-927`
  (`killClientBounded` snapshots `pid := p.pid.Load()` before `Kill` and stores
  0 after the group kill; a late `onStarted` can set a pid that is never
  group-killed / a pid store of 0 can overwrite the live pid).
- **Failure scenarios:**
  1. A `Start` task is in flight (e.g., `cmd.Start()` blocked on a slow/hung
     exec or CPU starvation) when `Shutdown`'s engine budget expires.
     `killAllProcessGroups()` snapshots recorded pids (this plugin's pid is
     still 0), then `requestStop()` closes stop. `launcher.run` returns
     `errLauncherClosed`; the manager records the spawn as failed and clears
     `p.pid`; `cmd.Start()` later succeeds and `onStarted` stores the new pid
     in an already-excluded plugin. The child is not killed by `Shutdown`
     (it survives until the launcher thread/daemon exits; `Pdeathsig` is only
     a backstop), violating I-P1 ("no engine process survives Shutdown's
     return").
  2. In the done branch, if a manager exited after a handshake timeout while
     the launcher's `cmd.Start()` is still blocked, `Shutdown` selects `<-done`
     and then blocks indefinitely in `s.launcher.close()` (it already left the
     `shutCtx` select), violating the caller ctx bound and
     `TimeoutStopSec` assumptions.
  3. If `run` returns before `cmd.Start()` is invoked, `newLauncherRunner`
     (`internal/plugin/runner.go:33-42`) has already created stdout/stderr
     pipes via `StdoutPipe`/`StderrPipe`; `cmd.Start` (which closes
     `parentIOPipes`/`childIOFiles`) is never called and go-plugin does not
     close the runner's pipes on a `Start` error → up to 4 fd leak per failed
     start (GC finalizer timing).
- **Fix:** `procLauncher.run` must wait for the submitted task's completion
  once the send succeeds (use stop only to reject new submissions); do not
  return `errLauncherClosed` while `fn` is executing. In `Shutdown`, stop/fence
  the launcher (or use a spawn mutex/WaitGroup) **before** taking the pid
  snapshot, or re-check pids after stopping; bound `launcher.close()` with the
  shutdown context (or make launcher close non-blocking and let Pdeathsig/
  cgroup handle a stuck spawn). Close `launcherRunner` pipes on `Start` failure.
  Add a test with a fake runner whose `cmd.Start` blocks on a channel to prove
  no child starts after `Shutdown` returns and `Shutdown` stays within its
  deadline.

---

## Should-fix

### SF-1. Activation `claim` double-closes fds on error; `LISTEN_FDS` is unbounded

- **Locations:** `cmd/voicegod/activation.go:32-64` (no upper bound on `n`;
  `make([]fdInfo, 0, n)` and loop from 3), `:152-160` closes unselected fds,
  then `:162-182` calls `a.closeAll()` on `NewFile`/`FileListener`/type errors;
  `:198-201` `closeAll` blindly re-closes every fd number in `a.fds` (including
  fds already closed).
- **Failure scenario:** With `LISTEN_FDS=2`, the unselected fd is closed in the
  loop; if `net.FileListener` fails (e.g., fd 3 is not a stream socket) the
  error path calls `closeAll()` and calls `syscall.Close` again on both fd
  numbers. Any fd allocated by a concurrently running goroutine (supervisor
  managers, health RPC, lazy spawn) that reused those numbers can be closed
  underneath its owner (or the newly duplicated listener fd re-closed). A
  malicious/accidental huge `LISTEN_FDS` (up to `int` max) tries to allocate a
  huge slice / close a wide fd range; untrusted environment is not hardened.
- **Fix:** Track per-fd closed state (or only close fds not yet handled; don't
  call `closeAll` after closing unselected fds), cap `n` to a sane bound
  (e.g., 64/1024) and reject invalid fds before closing; add error-path unit
  tests with a non-listening fd and multiple fds. (Test coverage today:
  `TestSocketActivationClaimRejectsNonUnixFD` uses one fd and no error-injection
  for N>1.)

### SF-2. Runtime base/plugins dir ownership and mode are not verified

- **Locations:** `internal/plugin/runtime.go:46-59` (`mkdirPrivate` uses
  `MkdirAll` + `Lstat` + `IsDir()` only), `:23-44` (fallback
  `os.TempDir()/voicego-<uid>`).
- **Failure scenario:** An attacker (or unrelated process) pre-creates
  `/tmp/voicego-<uid>` (or `$XDG_RUNTIME_DIR/voicego`) owned by another uid or
  mode 0777. `MkdirAll` succeeds and `Lstat` sees a directory, so the daemon
  places go-plugin sockets under an attacker-controlled parent (socket-dir
  rename/unlink DoS, potential socket-path substitution); the comment promises
  0700 but existing mode is never checked or tightened. Symlinks are rejected
  by `Lstat` + `IsDir`, which is good.
- **Fix:** After `Lstat`, verify `st.Uid == os.Getuid()` and reject symlinks/
  non-directories; require mode `0700` for the base/plugins dirs (chmod if owned
  by us, reject otherwise); test pre-existing bad-owner/mode dirs. Remove dead
  `cleanupPluginDir`/`errNoRuntimeDir` (`runtime.go:113-137`).

### SF-3. `mergeEnv` lets host `PLUGIN_*` variables override go-plugin synthetic env; `SkipHostEnv` deviation should be recorded

- **Locations:** `internal/plugin/runner.go:108-141` (`mergeEnv` appends only
  keys absent from `base`; `base` is the sanitized host env, `add` is
  go-plugin's synthetic env), `internal/plugin/config.go:167-170` (`sanitizedEnv`
  appends cookie/config after host env, leaving duplicate keys if host has
  them), `:184` (`SkipHostEnv: true` despite contract §1.2 item 3 saying not to
  enable it this sprint).
- **Failure scenario:** A host environment variable named
  `PLUGIN_UNIX_SOCKET_DIR` (or `PLUGIN_MIN_PORT`, `PLUGIN_MAX_PORT`,
  `PLUGIN_PROTOCOL_VERSIONS`, `PLUGIN_CLIENT_CERT`, etc.) shadows the value
  go-plugin generates. The plugin binds its UNIX socket in the host-specified
  directory while the host dials the directory it created → handshake times
  out (30 s) and the engine is EXCLUDED; for protocol/census keys it can alter
  the handshake. Enabling `SkipHostEnv` is actually necessary to prevent
  go-plugin re-appending raw `LISTEN_*` env, but the merge direction is wrong:
  go-plugin synthetic keys should win over host values (or `PLUGIN_*` should be
  stripped from host env), and the `SkipHostEnv` change should be documented as
  an ADR-006 follow-up rather than silently diverging from the contract.
- **Fix:** Make `add` override `base` (or strip `PLUGIN_*` from the sanitized
  host env); strip pre-existing `VOICEGO_MAGIC`/`VOICEGO_PLUGIN_CONFIG` before
  appending; add a test with conflicting host `PLUGIN_*` values; note the
  `SkipHostEnv` justification in the contract follow-up/ADR.

### SF-4. Shutdown failures are swallowed and `run` returns exit 0 on serve errors/panics

- **Locations:** `cmd/voicegod/main.go:634-639` (`shutdownEngines` logs the
  supervisor timeout and returns `nil`), `:668-669` (`shutdownAll` return value
  ignored; `run` always returns `nil`), `internal/server/server.go:397-398`
  (`Serve` always returns `nil` after `acceptWG.Wait`), `cmd/voicegod/main.go:611-615`
  (serveErr logged only).
- **Failure scenario:** If `Supervisor.Shutdown` hits its deadline (managers
  still finishing), `phases_ok` is logged as `true` and the phase `err` field is
  empty, masking the failed phase; `shutdownAll` has no caller-visible failure.
  If `srv.Serve` panics (recovered by the main safego wrapper at
  `main.go:587-589`) or all accept loops exit because a listener was closed
  unexpectedly, `serveErr` carries an error (for panic) but `run` still returns
  `nil`; systemd sees exit 0 and `Restart=on-failure` does not restart the
  daemon (the watchdog only helps when a watchdog is configured and the process
  stays alive). Note also a panic before `srv.Started()` leaves main blocked on
  `<-srv.Started()` (`main.go:591`) rather than observing `serveErr`, leaving
  startup to the systemd timeout.
- **Fix:** Propagate `supervisor.Shutdown` errors from `shutdownEngines` so
  `phases_ok=false` and log them; return a non-nil error (or distinguish
  expected signal shutdown from unexpected serve failure) when `serveErr` is
  non-nil; select on `serveErr` while waiting for `Started()`; treat
  `Server.Serve` returning without `StopAccepting`/shutdown as an error. Add
  tests for the panic/serve-error path and phase failure reporting.

### SF-5. Documentation vs implementation mismatches (`-shutdown-grace <= 0`, active-utterance window, fd leak claim)

- **Locations:** `docs/CONFIG.md:417-418` says `-shutdown-grace <= 0` "falls
  back to `5s`"; `cmd/voicegod/shutdown.go:68-72` clamps negative to 0 and
  `:75-81` yields zero budgets / immediate expired contexts (force abort).
  Contract §1.5 allowed force abort; doc is wrong.
  `docs/DEPLOYMENT.md:177-179`, `:221-224` and `contrib/systemd/README.md:139-143`
  say an active utterance "completes within `-shutdown-grace`"; actual phase 1
  gets `sessionBudget = 20%` (`shutdown.go:75`, `:110-123`) and
  `main.go:628-629` calls `srv.Shutdown(pctx)` with the same (already expired)
  `pctx`, which cancels sessions and dispatcher requests (`server.go:625-643`);
  with default 5 s an active utterance is cancelled at ~1 s, not 5 s.
  `contrib/systemd/README.md:256-259` claims activation/notify fds "do not leak
  to engines" — false today for eager engines (MF-1).
  `docs/DEPLOYMENT.md:162` etc. claim state-dir profiles (MF-3).
- **Fix:** Decide the policy and align docs: either document force abort for
  `<= 0` per contract, and state the 20% session phase/1 s default active
  window (or change the budget/ordering if full-grace utterance completion is
  desired — architectural decision, not a doc-only change). Fix the fd claim
  after MF-1; add a doc assertion to the S-8 script.

### SF-6. Contract S-8 static unit gate is missing; `.hardened` duplicate retained

- **Locations:** `scripts/check_systemd_units.sh` does not exist (`scripts/`
  listing); `Makefile` gate (`Makefile` targets build/test/vet/fmt-check/
  verify-ldd; no systemd check) — contract §7 S-8
  (`architect-supervision-contract.md:1161-1178`) and §8 (`:1198-1199`) require
  the script in `make gate` asserting unit keys, no removed v1 flags, no
  `pkill`, no `PartOf`, socket mode/name, and doc path consistency.
  `contrib/systemd/voicegod.service.hardened` still exists as a full duplicate
  (only header comment differs from `voicegod.service`); contract §4.2
  (`:865-870`) says replace the duplicate or keep identical only temporarily.
- **Failure scenario:** A future flag/path/sandbox edit can silently drift
  from docs/units; the README's `systemd-analyze --user verify` claim is not
  enforced anywhere in the gate. (I did not run `systemd-analyze --user`
  myself; the README marks live and static verification claims as author
  evidence only.)
- **Fix:** Add `scripts/check_systemd_units.sh` (grep fallback when
  `systemd-analyze` is absent; compare both unit files; assert README/DEPLOYMENT
  paths) and wire it into `make gate`; either delete `.hardened` or include it
  in parity checks and docs. Add it to `scripts/README.md` if applicable.

### SF-7. S-3 integrated shutdown harness and key regression tests are missing

- **Locations:** `cmd/voicegod/shutdown_test.go:95-238` uses callback stubs only;
  `TestShutdownAllOrdering` (`:95-116`) does not set `shutdownSessions`, so it
  never verifies phase-1 `drainSessions → shutdownSessions → phase-2`
  ordering. No test builds server + dispatcher + supervisor + blocking fake
  sink + `hang_on_shutdown` stub and calls `shutdownAll` with ~300 ms grace to
  assert total ≤ grace + 250 ms, all phases attempted, engine process group
  dead, sessions closed (contract §7 S-3 `:1102-1120`).
  `cmd/voicegod/notify_test.go:180-191`
  (`TestNotifyControllerReadyAfterStartedOrdering`) closes `started` manually
  and calls `Ready`, so it is tautological — it does not test `main`/`run`
  wiring (`<-srv.Started()` → `Ready`); no READY/STOPPING ordering test with a
  real server start.
  No test drives `RestartOnWedge` through the manager and scrapes
  `reason="wedge"`/global-vs-per-engine sums (would catch MF-4);
  `internal/plugin/supervision_test.go:68-90` only tests `crashReasonOf` with
  the sentinel.
  No test for `Server.Serve` unexpected exit/panic and exit code (SF-4); no
  test for claim error with N>1 or engine child fd hygiene (MF-1/SF-1); no
  test for sibling-daemon reaping (MF-2); no test for `APIPlugin` reopen after
  Close/Write-vs-Close race (SF-8).
- **Fix:** Add the S-3 integration test (using temp dirs/null sink/stub, never
  production paths), the ordering assertions including `shutdownSessions`, a
  real `run`/startup ordering test with a fake notifier, the wedge metric test,
  and the fd/reap/claim-error tests above.

### SF-8. `APIPlugin` reuses a closed events channel on Open-after-Close; `p.sink` is unsynchronized

- **Locations:** `plugins/output/jack2/apisink.go:82-87` (`Events` returns
  `p.events` for the plugin lifetime), `:107-116` (`Open` only checks
  `p.sink != nil`; after `Close` sets `p.sink = nil` at `:195-200`, Open reuses
  the same `p.events` passed to the new sink), `:193-204` (`Close` closes
  `p.events` once via `eventsOnce`), `plugins/output/jack2/monitor.go:83-93`
  (`emit` sends on the channel; sending on a closed channel panics even in a
  `select` with `default`). `p.sink` is read by `Write`/`Drain`/`Cancel`/
  `Underruns`/`Info` without a lock while `Close` sets it nil; only
  `TestAPIPluginEventsCloseConcurrentRace` (`plugins/output/jack2/events_test.go:299-320`)
  races monitor vs Close, not Open-after-Close or Write/Underruns vs Close.
- **Failure scenario:** A caller that closes a plugin and reuses the instance
  (or a non-arbiter wiring without a factory) calls Open after Close; the new
  monitor receives the already-closed channel. On a device-loss/reset event,
  `emit` panics with "send on closed channel", crashing the monitor goroutine
  (and potentially the process if not recovered); additionally a concurrent
  Close and Write/Diagnostics is a data race on `p.sink`. The arbiter's
  `SinkFactory` normally creates a new APIPlugin for each handle, so this is
  latent outside that wiring, but `pkg/api/sink.Plugin` does not document
  Close as making the instance permanently unusable.
- **Fix:** Track a `closed` state and reject `Open` after `Close` explicitly
  (or create a fresh events channel per Open while keeping the same-channel
  guarantee for a sink lifetime), and guard `p.sink` with a mutex/atomic for
  all API methods; add race tests for Open-after-Close and Write/Diagnostics
  concurrent with Close.

---

## Nits / smaller items

1. `internal/plugin/runner.go:33-42`: if `StderrPipe` fails, only `stdout`
   is closed; `cmd`'s stdout write end remains open (`cmd.Stdout`), leaking a
   pipe fd. Also `StdoutPipe`/`StderrPipe` create both ends; `launcherRunner`
   returns a runner whose pipes leak if `Start` never reaches `cmd.Start` (see
   MF-5).
2. `internal/plugin/plugin.go:846-851`: if `stopHealthWatcher` timed out and
   killed the plugin (`:718-719` sets `p.gpClient=nil`), `teardownOnExit`
   returns early without `setState(StateDead)`/`EngineDead(false)`, leaving
   the engine gauge at READY/HANDSHAKING after supervisor shutdown.
3. `internal/plugin/plugin.go:893-920`: after `gpClient.Kill()` reaps the
   direct child, `killProcessGroup(pid,9)` still addresses the old pgid; if
   the group is empty and the pid has been reused by an unrelated process, the
   SIGKILL could hit the wrong group. Consider keeping the pgid leader alive
   until group kill, checking `/proc/<pid>` start time, or pidfd-based
   signalling; at minimum document the residual risk (contract §1.3 prescribed
   this sequence).
4. `cmd/voicegod/notify.go:79-88` + `main.go:591-605`: if SIGTERM arrives
   during startup, `Serve` still closes `startedCh` and main sends `READY=1`
   before `STOPPING=1`; consider suppressing `READY` when `rootCtx` is already
   done. (Not a failure under systemd stop, but noisy/racy.)
5. `contrib/systemd/voicegod.service`: `SuccessExitStatus=0` is a no-op (0 is
   already success); harmless. `.hardened` duplicate is tracked in SF-6.
6. `internal/plugin/runtime.go:113-137`: `cleanupPluginDir` and
   `errNoRuntimeDir` are dead code; if `cleanupPluginDir` is ever wired in it
   removes all `plugin-dir*` without the uid/mtime safety checks used by the
   reaper; remove or make it use the same predicates.
7. `cmd/voicegod/notify_test.go:63-75`: the watchdog-withholding window
   (15 ms settle + 45 ms observe at a 10 ms interval) is timing-sensitive under
   heavy CI load; consider a deterministic fake clock/ticker.
8. `internal/dispatch/arbiter_control.go:161-180`: `EventDeviceReset` is
   counted as `kind="reset"` in `sink_device_loss_total` and handled identically
   to loss (handle broken/revoked/reopened); this matches the contract's
   "same recovery as lost" wording, but `DESIGN_OBSERVABILITY.md:155` calls the
   metric "device-loss/reset" — fine, just ensure operators know a reset
   revokes the active utterance.

---

## Verified OK (code + tests)

### Engine process lifecycle
- `applyProcAttrs` sets `Pdeathsig=SIGKILL`, `Setpgid` (unless `Setsid`),
  `WaitDelay=2s`, preserves existing `SysProcAttr`/`WaitDelay`
  (`internal/plugin/proc_linux.go:11-38`); non-Linux stub returns no-ops.
- Pinned launcher goroutine `runtime.LockOSThread` runs every `cmd.Start` on
  one long-lived thread (`internal/plugin/launcher.go:35-52`); test
  `TestPdeathsigKillsEngineOnSupervisorSIGKILL` proves SIGKILL of the helper
  (simulating `voicegod`) reaps the stub and its process group within 1 s.
- `sanitizedEnv` strips `LISTEN_FDS/PID/FDNAMES`, `NOTIFY_SOCKET`,
  `WATCHDOG_USEC/PID`, `VOICEGO_DAEMONIZED` and appends magic cookie +
  `VOICEGO_PLUGIN_CONFIG` (`proc_linux.go:59-92`); `TestSanitizedEnv` and
  `TestEnvHygieneInPluginProcess` (`proc_linux_test.go:266-318`) verify the
  env path (fd path gap is MF-1).
- Bounded kill: `killClientBounded` runs `go-plugin Kill` in a goroutine bounded
  by `KillTimeout`, escalates to `kill(-pid, SIGKILL)`, records
  `EngineKillAbandoned`, clears client refs (`plugin.go:886-927`);
  `killClientWithDeadline` skips `Shutdown` RPC when deadline expired and
  group-kills synchronously (`:929-1000`). Tests
  `TestBoundedShutdownHangOnShutdown`,
  `TestShutdownExpiredCtxSyncGroupKill`, `TestKillProcessGroupKillsDescendants`
  pass under `-race`.
- State machine/manager: `handleCrash` bounded backoff select honors ctx,
  attempts/budget, DEAD transition, respawn failure wrapped as
  `errCrashSpawn`, stable timer reset gated by `StableResetAfter`
  (`plugin.go:756-841`); tests `TestSupervisorMetricsCrashLoopToDead`,
  `TestSupervisorMetricsRestartOK`, `TestStableResetAfterWindow`,
  `TestSupervisorHealthy` pass. `Healthy()` treats READY/BUSY/HANDSHAKING/
  RESTARTING/Discovered/lazy-Registered as non-terminal and closed/empty/all
  terminal as unhealthy (`supervisor.go:403-429`), matching contract §2.2.
- `KickSpawn` non-blocking cap-1, `EnsureReady` coalesced parked waiters with
  ctx prune (`supervisor.go:262-276`, `plugin.go:320-337`); manager panic
  containment `protect`/`markDead` (`plugin.go:359-402`).
- Runtime dir 0700 creation and stale `plugin-dir*` reap pruning symlinks,
  non-dirs, wrong uid, fresh entries (`runtime.go:74-111`); tests cover those
  predicates and clean-shutdown cleanup (`TestRuntimePluginDirReapStale`,
  `TestPluginRuntimeDirCleanup`). Sibling-ownership and base-mode issues are
  MF-2/SF-2.
- Plugin socket dirs are tracked per supervisor (`socketDirTracker`) and
  removed on clean shutdown unless a kill was abandoned (`supervisor.go:469-478`,
  `:501-...`).

### Shutdown phases
- `phaseDeadline` is pure and handles parent deadline, per-phase budget, future
  reserves, non-positive budget, nil parent; table test passes
  (`cmd/voicegod/shutdown.go:10-28`, `shutdown_test.go:12-93`).
- `shutdownAll` runs phases 0..5 in order, logs `phase`/`duration_ms`/`err` per
  phase and `total_ms`/`phases_ok` at the end; budgets 20/40/35 + sinkReserve
  `max(500ms,10%)` (`shutdown.go:60-177`); expired caller ctx still invokes
  every phase and returns promptly (`TestShutdownAllExpiredCtxStillInitiatesAll`);
  bounded by grace (`TestShutdownAllBoundedByGrace`).
- `Server.Serve` close-watcher calls `StopAccepting` only
  (`server.go:364-378`), verified `TestServeCtxCancelOnlyStopsAccepting`;
  `Server.Shutdown` initiates once, closes conns, waits `shutdownDone` against
  each caller ctx (`server.go:625-659`).
- `Server.DrainSessions` sets draining (new SPEAK/CHAR/KEY/SOUND_ICON get
  `502 ERR SERVER SHUTTING DOWN`), wakes idle sessions via read-deadline poke,
  waits active up to ctx (`server.go:556-624`, `session.go:833-850`,
  `:1795-1797`); tests `TestDrainSessionsClosesIdleAndStopsAccepting`,
  `TestDrainSessionsWaitsForActiveAndRejectsNewSpeak` pass. Session cleanup
  cancels client work, drains writer, closes conn (`session.go:851-881`).
- `Dispatcher.Drain` closes admission, cancels queued with 703 each tick, waits
  active until ctx then cancels active; `Shutdown` splits worker join from
  `CloseSinks`; `CloseSinks` idempotent and bounded (`dispatch.go:608-760`,
  `drain_shutdown_test.go` passes). `Server.Shutdown`/`Dispatcher.Shutdown`
  wait-on-shared-done behavior verified by tests.
- Startup error paths use fresh `startupShutdownContext` fallback 5 s for
  `grace<=0` (`main.go:903-918`), and `cleanupSupervisorBounded` is called on
  TLS/activation/build/server errors (`main.go:437-475`); test
  `TestStartupShutdownContextFreshAndBounded` passes (integrated harness still
  missing, SF-7).

### sd_notify
- `internal/sdnotify`: path and abstract `@` sockets, 100 ms write deadline,
  ENOENT/ECONNREFUSED/EACCES/ENOTDIR treated as not-sent, unset no-op, watchdog
  parse (PID match/mismatch, malformed, clamp 100 ms..30 s) (`sdnotify.go:14-149`);
  tests `TestNotifyToUnixgram`, `TestNotifyToAbstractSocket`,
  `TestNotifyNoSocketAndDeadline`, `TestWatchdogParse` pass under `-race`.
- `notifyController`: READY once, watchdog ticker only after READY, health
  predicate gating with WARN, STOPPING once + stops watchdog, Ready ignored
  after Stopping (`notify.go:59-196`); tests lifecycle/disabled/predicate/lint
  pass. `main` sends READY after `<-srv.Started()` and logs ready
  (`main.go:591-605`), STOPPING on shutdown observation (`:620-622`), stops
  pinger; `-lint` returns before notify construction (`main.go:234-243`).
  Tautological READY ordering test is SF-7; Start-during-SIGTERM nit is #4.

### Socket activation
- `ParseListenFDs`/`selectUnixFD` match systemd semantics (empty/0 nil,
  negative/non-numeric error, PID missing/mismatch sentinel, colon names,
  padding "unknown", priority voicego→ssip→sole fd, ambiguous error)
  (`activation.go:32-105`); table tests cover all cases.
- Activated path validates abstract/NUL rejection, path Clean equality, sidecar
  lock, inode identity via unix_diag (`UNIX_DIAG_NAME` exact path and
  `UNIX_DIAG_VFS` inode vs `Lstat`) with `/proc/net/unix` fallback including
  duplicate-listener detection; `Close` never unlinks (`ownedSocket=false`)
  and releases lock; standalone path unchanged (`internal/transport/unix.go:102-380`,
  `unix_activate_linux.go:20-315`).
- Tests: `TestActivatedTransportAdoptsInheritedListener`,
  `PathMismatch`, `RejectsReplacedPath`, `MissingPath`,
  `LockBusyDoesNotUnlink`, `TestVerifyViaProcNetUnixDetectsRebind`, plus
  `TestActivatedListenerRestartWindowAndLock` (real re-exec helper, backlogged
  gap client answered by second helper, inode unchanged, lock contender
  rejected without unlink, path mismatch fails) all pass. mTLS+activation and
  unix-disabled+activation explicit errors tested
  (`TestBuildListenersActivationExplicitErrors`).
- `config.Validate` path rules (non-empty/absolute/clean/NUL/≤100 bytes) and
  tests (`internal/config/unix_path_test.go`) pass. Activation fd inheritance
  by eager engines is MF-1; claim double-close/N cap is SF-1; untrusted env
  hardening otherwise limited to PID/path checks.

### JACK event source / recovery
- Additive API matches contract exactly: `EventKind`, `Event`, `EventSource`,
  `Caps.EventSource` (`pkg/api/sink/events.go`, `sink.go:176-183`); compile
  assertions for APIPlugin EventSource in `plugins/output/jack2/apisink.go:259`.
- C shim callbacks are pure C/atomics (`backend_jack.go:155-252`):
  `jack_on_info_shutdown` with `NULL` fallback to `jack_on_shutdown`,
  `jack_set_sample_rate_callback` registered before `jack_activate`; no cgo
  calls from callbacks; `jack_client_close` (thread-join point) runs before
  ringbuffer/cctx/silence free (`backend_jack.go:585-625`), preventing UAF;
  `close` ignores deactivate/client_close errors after loss/JackServerError
  and remains `sync.Once` idempotent. `go build -tags jack_real` succeeds.
- Monitor: independent 100 ms health poll, 250 ms underrun poll, cap-1
  non-blocking coalesced emit, `lostEmitted`/`resetEmitted` dedupe, RT stall
  fallback (`writer.go:585-593`, `:712-716`), final shutdown underrun drain
  (`monitor.go:95-165`); Close cancels monitor and joins before writer stop,
  events channel closed only after no sends (`jack2.go:260-...`,
  `apisink.go:193-204`). `TestMonitorEmitsDeviceLostOnceAndWriterFailsFast`,
  `TestMonitorEmitsSampleRateResetOnce`, `TestStubInject...`,
  `TestStubLossDuringDrain/WriteFailsFast`, `TestAPIPluginEventsCloseConcurrentRace`
  pass under `-race`.
- Writer fail-fast: `checkDevice` in submit/serveWrite/serveSetRate/pushToRing/
  serveDrain/serveCancel; `ErrDeviceLost` wrapper; `test` coverage for loss
  during Write/Drain (`events_test.go:242-298`). Real backend `deviceStatus`
  consumes one-shot atomics and keeps sticky flags, polls `jack_get_sample_rate`
  for rate fallback (`backend_jack.go:550-593`).
- Arbiter: `eventCh` select arm disables on closed channel, ignores unknown
  kinds, `handleDeviceEvent` marks handle broken, revokes active lease without
  preemption metric, rejects queued ops, schedules close/reopen; residual
  Cancel skipped on broken handle (`arbiter_control.go:127-185`, `:696-702`,
  `:765-825`, `queueResidualCancel`); reset metric kind `reset`; tests
  `event_source_test.go` (active error/queued reopen after fresh handle, reset
  metric, closed channel no false loss, unknown ignored, buffered unread event
  on Close) pass under `-race`. APIPlugin reopen/race issue is SF-8.
- Sample-rate handling: reset event carries new rate when known; arbiter
  reopens handle; writer/sink reopen at new format; stub tests cover injection.
  No real JACK/RT verification (deferred, see below).

### systemd units/docs
- `contrib/systemd/voicegod.service` has `Type=notify`, `NotifyAccess=main`,
  `WatchdogSec=30s`, `TimeoutStartSec=120s`, `TimeoutStopSec=15s`,
  `Restart=on-failure`, `RestartSec=1s`, `KillMode=mixed`,
  `RuntimeDirectory=voicego`, `StateDirectory=voicego` (0700), limits
  `LimitNOFILE=8192`, `LimitMEMLOCK=64M`, `LimitRTPRIO=95`, sandbox
  `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome=read-only`,
  `ReadWritePaths=%S/voicego %t/voicego`, `PrivateTmp=false`,
  `ProtectControlGroups/Modules/Tunables`, `RestrictRealtime=false`.
  `voicegod.socket` has `ListenStream=%t/voicego/voicego.sock`, `SocketMode=0600`,
  `FileDescriptorName=voicego`, `DirectoryMode=0700`, `RemoveOnStop=true`, no
  `PartOf`; drop-in adds `Requires/After=voicegod.socket` and
  `RuntimeDirectoryPreserve=yes`; limits drop-in commented. `.hardened` is
  content-identical except header comments (SF-6). README/DEPLOYMENT mostly
  accurate on Type/notify/watchdog/sandbox/mTLS+activation rejection/Runtime
  paths; exceptions MF-3/SF-5/SF-6. Live systemd/sandbox verification is
  explicitly marked pending and remains a risk.

### Hard invariants and test hygiene
- No changes to `go.mod`/`go.sum`; the only new native/cgo surface is inside
  `plugins/output/jack2` (spawned sink plugin, not `voicegod`). `voicegod`
  and `internal/*` additions are pure Go/stdlib + existing go-plugin. Real-tag
  JACK build succeeds. `make verify-ldd` was not run in this review (no TTS
  linkage change; no daemon/audio touched).
- No `pkill`/`killall` in added code/scripts (only docs warning); tests use
  temp dirs, helper processes started by the test, and kill only their own
  pids/process groups; no production `~/.local/bin/voicegod` or live socket
  usage found in new tests. Scratch test runs used
  `VOICEGO_TEST_TMP_ROOT=/www/voicego/build/tmp ./scripts/with_test_tmp.sh`.
- Known deferrals acknowledged in docs: live systemd/sandbox/watchdog/RT/JACK
  verification (DEPLOYMENT/README) and S-9 test-harness binary cleanup
  (`scripts/with_test_tmp.sh` still cleans TMPDIR per run; direct `go test`
  still leaks built stub binaries) — not counted as new defects here, but they
  remain release risks.

---

## Evidence

Commands run from `/www/voicego` with the local toolchain sourced
(`GOROOT/GOPATH/GOCACHE=/www/voicego/.toolchain/*`, `GOTOOLCHAIN=local`),
single build/test at a time, scratch under the work tree:

1. `VOICEGO_TEST_TMP_ROOT=/www/voicego/build/tmp ./scripts/with_test_tmp.sh go test -race -count=1 -timeout=180s ./internal/plugin ./internal/sdnotify ./internal/transport ./plugins/output/jack2`
   → `ok` for all four packages (plugin 4.244s, sdnotify 1.011s, transport
   2.038s, jack2 11.319s).
2. `... ./scripts/with_test_tmp.sh go test -race -count=1 -timeout=120s -run 'TestPhaseDeadline|TestShutdownAll|TestStartupShutdownContext|TestParseListenFDs|TestSelectUnixFD|TestSocketActivationClaim|TestLoadSocketActivation|TestBuildListenersActivation|TestActivatedListener|TestNotifyController|TestDaemonHealthy|TestLintSendsNoReady' ./cmd/voicegod`
   → `ok voicego/cmd/voicegod 4.313s`.
3. `... go test -race -count=1 ./internal/dispatch ./internal/server ./internal/metrics`
   → `ok` (12.643s, 4.253s, 1.229s).
4. Targeted `-race` server shutdown and dispatch tests:
   `ok` (1.192s, 1.097s).
5. `go build -tags jack_real -o build/review-jack2-check ./plugins/output/jack2`
   → exit 0.
6. `gofmt -l` on all modified/untracked Go files → no output (clean).
7. Static checks/reads: contract, docs, units, all new/changed code and tests;
   `grep` confirmed `errCrashWedge` referenced only in `plugin.go` definition/
   `crashReasonOf` and `supervision_test.go`; no `check_systemd_units.sh` or
   systemd hook in `Makefile`; `scripts/with_test_tmp.sh` unchanged cleanup
   behavior.

## Risks / open questions

- **Live verification remains pending** (per docs and brief): strict sandbox
  with go-plugin spawning, `StateDirectory` writability under
  `ProtectHome=read-only`, `RuntimeDirectoryPreserve=yes` interaction with
  `voicegod.socket`, READY/watchdog timing, and JACK/RT behavior. Until a
  transient `/live-test` unit passes, the unit/doc claims about sandbox and
  activation restart wiring are not empirically confirmed.
- **MF-2's fix choice** affects isolation of multiple daemons/tests sharing
  `$XDG_RUNTIME_DIR/voicego`; the contract assumed one owner per directory but
  code allows multiple socket paths/TCP-only. If multiple instances are not
  supported, config/startup must reject them explicitly and the reaper can key
  on a stronger lock.
- **MF-5** is a narrow race requiring an in-flight/blocked `cmd.Start` at the
  engine shutdown deadline, but it violates I-P1 and can hang the done-path
  `launcher.close`; the proposed test with a blocked runner is needed to make
  the guarantee credible.
- **SF-5 active-utterance policy**: current code implements the contract's
  20% session phase (1 s of 5 s), while docs promise full `-shutdown-grace`;
  the orchestrator/architect should decide whether to document the 20% window
  or change the budget/ordering (P1-1 intent was "let active utterance finish
  within budget" — likely needs explicit ruling).
- **SIGUSR2 state-dir move (MF-3)** must account for `$XDG_STATE_HOME` vs
  `$HOME/.local/state`, directory creation errors (fallback `/tmp` only if
  state dir unavailable), and `O_EXCL`/0600/symlink protections; tests should
  cover both success and fallback.
- **JACK C-to-Go safety** looks sound in the reviewed paths (pure-C atomic
  callbacks, close after monitor join and before frees), but real libjack
  callback timing/UAF remains unverified without a dummy jackd live test.
- **Untrusted environment**: `LISTEN_FDS` huge values (SF-1), host `PLUGIN_*`
  precedence (SF-3), and inherited host env beyond the stripped systemd keys
  (full allowlist is an acknowledged ADR-006 follow-up) are the remaining
  environment-hardening edges.
