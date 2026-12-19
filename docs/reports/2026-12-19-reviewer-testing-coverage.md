# Adversarial review — feat/testing-coverage (uncommitted, baseline main 0c5498f)

Reviewer: `reviewer` (max effort), 2026-12-19/20. Read-only review: no code
edits, no commit. All tests that were executed ran on the default stub build or
on isolated in-process harnesses (stub engines, `null` sink, temp UNIX/TCP
sockets, ALSA `null` software PCM, fake JACK handles). No live audio stack,
production voicegod path, or live JACK/server was contacted. The pre-existing
production `voicegod` (PID 3741465) and an unrelated stale stub process were
left untouched.

Context read: `docs/reports/2026-12-19-testengineer-coverage.md`,
`docs/reports/2026-12-19-architect-ssip-conformance-contract.md`,
`docs/reports/2026-12-19-architect-supervision-contract.md`, full working
tree diff + all 20 untracked files.

## Verdict

The production changes are small and behavior-preserving. The test value is
real and mostly high quality; the new negative/positive tests are
non-tautological and pass under `-race`. **One must-fix gate regression** exists:
default `make test` / `make race` now execute host-dependent real-tag
compile/run tests (`TestRealPrereq_*`) that fail on a standard `CGO_ENABLED=0`
host with the sherpa module cached, and contradict the documented stub-only
test contract. Several tests have real coverage/robustness gaps (the most
important: the "cancel drops pending segments" test cannot detect undropped
segments), and the new real-tag sink test files are not compiled or executed by
any gate target.

## Must-fix

### M1. `TestRealPrereq_*` breaks the stub-only default `make test`/`make race`
Files:
- `Makefile:91-98` (`test`/`race` do not pass `-short`; comment says "default stub build")
- `cmd/voicego-engine-piper/native_prereq_test.go:33-40,95-124`
- `cmd/voicego-engine-espeak/native_prereq_test.go:95-114`
- `cmd/voicego-engine-rhvoice/native_prereq_test.go:94-113`
- `scripts/README.md:139` ("`make test` / `make gate` run the stub builds only")

Concrete failure (measured on this host): `make test` runs
`TestRealPrereq_Piper` because `github.com/k2-fsa/sherpa-onnx-go-linux@v1.13.2`
is in the module cache; the test calls `go build -tags piper_real`. With
`CGO_ENABLED=0` (common CI / portable stub lane; the outer package compiles
fine without cgo), the inner build fails and the test calls `t.Fatalf`:

```
CGO_ENABLED=0 go build -tags piper_real -o build/piper-cgo0-check ./cmd/voicego-engine-piper
package voicego/cmd/voicego-engine-piper
    imports github.com/k2-fsa/sherpa-onnx-go-linux: build constraints exclude all Go files in ...sherpa-onnx-go-linux@v1.13.2
rc=1
```

The same pattern applies to `TestRealPrereq_ClassicEspeak` and
`TestRealPrereq_RHVoice` when their dev libs/headers exist and `CGO_ENABLED=0`.
The `testing.Short()` gate (lines 96-98 / 95-97) never triggers because the
Makefile does not pass `-short`. On a host with all native prereqs (CI), the
default suite now also compiles three real backends and runs real engine tests
inside `go test`, duplicating `make gate`'s `build_verify_ldd.sh` stage and
adding wall-clock/RAM cost. The piper probe also checks only module presence,
not `CGO_ENABLED`/a working C compiler, while the `prereqRunGo` 2-minute
timeout (`native_prereq_test.go:35`) would fail a cold/large cgo build on a
loaded CI host.

Fix options: put these tests behind an explicit env opt-in (e.g.
`VOICEGO_TEST_REAL_PREREQ=1`) or a dedicated build tag / `make real-prereqs`
target, or pass `-short` in Makefile `test`/`race` (which also skips the
existing long crash-backoff tests); additionally probe `CGO_ENABLED` + compiler
for piper. Update `scripts/README.md:139` to match the chosen contract.

## Should-fix

### S1. "Cancel drops pending segments" test is vacuous for pending segments
File: `internal/dispatch/segment_test.go:289-337` (assertion at line 335); test
description/coverage claim in `docs/reports/2026-12-19-testengineer-coverage.md`
item 2.

The input is `word + ". " + word2 + "."`, i.e. **two** segments. The test waits
until the second segment has already started (`client.started`), then cancels
and asserts `client.count() == 2`. If `process()` ignored cancellation and kept
iterating, there is no third segment to catch it; the assertion passes either
way. Use three segments (cancel while segment 2 is blocked, assert
`Synthesize` count == 2 and that the third segment's text was never sent), and
assert the in-flight second segment observed `ctx.Err()`. Related: the unit
test intentionally encodes merge-over-max behaviour (lines 51-54, 531 bytes >
500), while `FuzzSplitSentences` (lines 350-392) asserts only non-space rune
preservation and non-empty segments; it does not pin any max-size property
(acceptable only if the merge overflow is intended; document it).

### S2. Fixed 450 ms scheduling margins in synchronous conformance assertions
Files:
- `cmd/voicegod/integration_libspeechd_test.go:143-160` (start slow `spd-say`,
  `time.Sleep(200ms)`, send STOP/CANCEL; slow engine's `first_chunk_delay` is
  600 ms)
- `cmd/voicegod/integration_libspeechd_test.go:318-340` (C probe: `usleep(150ms)`
  then cancel; assert no begin/end; 600 ms delay)
- `cmd/voicegod/integration_speechd_conformance_test.go:193-201` (Python:
  sleep 150 ms then STOP; assert `types(ev4) == ["cancel"]`)
- `cmd/voicegod/integration_speechd_conformance_test.go:286-351`
  (`stop_keeps_queue`/`cancel_clears_queue`: no sleep/barrier between queueing
  and STOP/CANCEL; they assume control commands arrive before the 600 ms
  first-chunk delay expires; a second client handshake is part of the window)

Concrete failure scenario: on a heavily loaded CI/race host, a scheduler stall
of ~450 ms between the control command being queued and the worker reaching
the stream causes BEGIN (or even END) to fire before STOP/CANCEL, producing
"active lifecycle: [begin ...]" failures even though server semantics are
correct. Measured on this host: non-race `make client-conformance` passed in
27.39 s; race passed in 28.11 s (idle host), so the margin is currently
adequate but not robust. Fix: raise the `slow` engine's `first_chunk_delay`
(e.g., 2 s) while keeping the poll timeouts, or synchronise on an event rather
than wall-clock.

### S3. JACK test hooks are compiled into every production `jack_real` build
File: `plugins/output/jack2/backend_jack.go:294-337`; comment in
`plugins/output/jack2/ctest_hooks_real.go:5-9` says "Built ONLY with the
explicit `voicego_ctest` tag ... so production real-tag builds carry no
test-only Go code."

The Go wrapper is tag-gated, but the C shims (`voicego_jack_test_*`) are in
the unconditional C preamble of `backend_jack.go`, which is built under
`jack_real` alone (every `voicegod-real` / plugin real build ships those
external symbols). No behaviour change today and no logic in the hooks, but
the comment is inaccurate and the production binary carries test-only symbols.
Guard them with `#ifdef` via a cgo define supplied only by the `voicego_ctest`
build, or move the shims to a tag-gated cgo file if possible.

### S4. Nested `go` commands can leak child compiler processes on timeout
File: `cmd/voicego-engine-*/native_prereq_test.go` (`prereqRunGo` lines 33-40
in each; `go list` at piper line 100-104).

`exec.CommandContext` kills only the direct `go` child on the 2-minute timeout;
the compiler/linker children (`cc1`, `as`, `ld`) are not in a separate process
group and can outlive it on a timeout (cold piper cgo build is the most likely
case), leaving orphan processes and temp files. Start with
`SysProcAttr{Setpgid:true}` and kill `-pid`, or use a bounded `WaitDelay` /
avoid nested builds in the default suite (see M1).

### S5. New real-tag sink tests are not covered by any gate target
Files: `plugins/output/alsa/headless_real_test.go`,
`plugins/output/alsa/src_real_edge_test.go`,
`plugins/output/jack2/headless_real_test.go`, `scripts/README.md:137-153`.

- `make gate` runs `go build` for real binaries (no `*_test.go`), and
  `scripts/run_ctest.sh` only runs `-run '^TestC_'` (the JACK suite does not
  include the ALSA package at all). Therefore the new ALSA real-tag test files
  are **never compiled** by any gate target, and the JACK headless tests are
  compiled by ctest but never executed (only `TestC_` runs).
- Concrete failure scenario: an API change in `writer`/`realBackend`/
  `srcResampler` or a helper rename breaks these tests silently until someone
  runs the manual commands in `scripts/README.md:144-145`.
- Manual validation done here (all pass): `go test -count=1 -tags alsa_real
  ./plugins/output/alsa/` (0.029 s), `-tags jack_real ./plugins/output/jack2/`
  (1.797 s; live JACK tests skipped), plus `-race` filtered ALSA SRC (1.042 s),
  ALSA null-PCM headless (1.031 s), and JACK headless (2.528 s).
- Recommend a small `test-real`/compile-only target (e.g. `go test -tags
  alsa_real -run '^$' ./plugins/output/alsa` and likewise jack) wired into gate
  or CI when the `sinks` prerequisite is present.

### S6. Cleanup regression is manual-only and its temp dir defaults to `/tmp`
Files: `scripts/test_clean_tmp_regression.sh:11`,
`scripts/README.md:46-49`, `Makefile:386-389`.

- No Makefile target runs `test_clean_tmp_regression.sh`, so the regression can
  rot silently (gate/`clean-test-tmp` never invoke it).
- Line 11 creates `TMP_BASE` under `${TMPDIR:-/tmp}`. Run directly with `TMPDIR`
  unset, it creates and removes `/tmp/voicego-clean-regress.XXXXXX`, contrary to
  `scripts/README.md:48-49` ("never touches `/tmp`") and to the project rule to
  keep scratch under the work tree/designated test dir; if killed before the
  trap, it leaves a directory the cleanup script does not match. Use the
  project scratch root or `mktemp` under `$VOICEGO_TEST_TMP_ROOT`.
- The regression itself is meaningful for the age guard, shape filter, legacy
  root override and `--all`/unknown-arg behavior (it passes); it does not assert
  removal of `${LEGACY}/voicego-guard-regress.old` after the real run (minor).

### S7. `TestC_Real_CancelAndErrorPaths` timeout branch can hang forever
File: `cmd/voicego-engine-espeak-ng/params_real_test.go:412-415` (sink blocks
at lines 333-339).

If the first `WritePCM` fires just after the 5 s `time.After` branch is chosen,
the sink blocks on `<-s.release`, `cancel2()` cancels the request context, but
the engine cannot observe it until `WritePCM` returns; the test then blocks on
`<-errCh` until the package timeout because `gate.release` is never closed in
that branch. Narrow window on an idle host (test passed in 0.02 s), but it is
an unbounded hang on a slow/CI host. Close `release` in the timeout branch
before waiting on `errCh`.

## Nits

- `internal/dispatch/dispatch.go:143-151`: doc says "Zero uses ..." but
  `triple.go:1064-1070` treats any `<= 0` as default; either document `<=0` or
  reject negatives in `New`.
- `internal/dispatch/segment_test.go:260`: redundant explicit
  `t.Cleanup(func(){ t.Setenv(...,"") })`; `t.Setenv` already restores, and the
  extra `t.Setenv` during cleanup is confusing (works, but remove).
- `cmd/voicegod/main_helpers_test.go:239-262`: waits only for existence of the
  `*-metrics.txt` path (created by `openPprofFile` before `writeMetricsDump`
  writes), and never asserts the CPU/heap/mutex/block files or that the metrics
  content is complete. A partial/failed capture could pass.
- `cmd/voicegod/integration_speechd_conformance_test.go:109-126`:
  `runPythonConformance` uses a stripped env (no `HOME`/`PYTHONPATH`) while
  `pythonSpeechdAvailable` probes with the inherited env; on Python setups that
  need env to locate `speechd`, the probe can succeed and the child import fail.
  Line 171's `ev1 == []` "before 225" check is also tautological with stock
  speechd 0.12 (`speak()` registers the callback after reading 225); the raw
  wire check at line 228 is the real ordering assertion.
- `cmd/voicegod/integration_libspeechd_test.go:153-157`: cleanup unconditionally
  sends `SIGKILL` to `-pid` even after `cmd.Wait()` already reaped the child;
  guard with a `waited` flag (or check `ESRCH`) to avoid any PID/PGID-reuse
  hazard. The C probe (lines 233-260) reads plain `volatile` `begin_count`/
  `begin_id`/`end_count` in the main thread while callbacks write them from
  another thread; use `__atomic_load_n` for defined behaviour.
- `native_prereq_test.go` (all three copies): ~90 lines duplicated; classic
  espeak data probe hardcodes `/usr/lib/x86_64-linux-gnu/espeak-data` (aarch64
  hosts skip the real run despite data present); piper hardcodes
  `/tmp/sherpapiper/...`; `prereqProbeCC` does not mirror `CGO_CFLAGS`/`CC`
  flags from `check_native_prereqs.sh`.
- `scripts/README.md`: tiny stale duplicates ("The leaf is two hex chars..."
  appears twice at lines 25-27; `with_test_tmp.sh` list omits `ctest` and
  `client-conformance`).
- `internal/daemon/daemon_test.go`: calling `Daemonize` in-process twice leaks
  the opened logfile/devnull descriptors in the test binary (production parent
  exits immediately, so not a prod bug).
- `cmd/voicego-engine-espeak-ng/params_real_test.go:305-307` (and 374-378):
  redundant `total == 0` checks after `synthHash` already calls `t.Fatalf` on
  zero PCM.
- `scripts/test_clean_tmp_regression.sh`: lacks an assertion that the old
  `voicego-guard-regress.old` legacy dir is removed after the real run (it only
  asserts dry-run eligibility).

## Verified OK

### Production hook (wedge deadlines) — no behaviour change, race-safe
- `internal/dispatch/dispatch.go:143-151`, `internal/dispatch/triple.go:1064-1071`:
  zero/negative values fall back to the exact previous constants (12 s / 3 s);
  `Config` is copied by value into `Dispatcher.cfg` at `New` and never
  mutated, so worker reads are race-free; fields are additive to an exported
  struct used only with keyed literals in-repo. Error/503 text preserves
  "engine wedge" and reports the effective deadlines.
- `internal/dispatch/wedge_deadline_test.go`: both tests assert real behaviour
  (no BEGIN before first chunk; one error event; `RestartOnWedge("fake")` once;
  worker reuse with fresh stream; BEGIN before mid-stream error; no END on
  wedge; inter-chunk error well under 800 ms for a 40 ms injected deadline).
  Selected dispatch tests pass under `-race` (1.161 s).
- Other production files: `cmd/voicego-engine-espeak-ng/ctest_hooks.go` is
  correctly gated `//go:build espeak_ng_real && voicego_ctest`; no other
  non-test production hooks were added.

### TestMain temp-binary cleanup
- `cmd/voicegod/testmain_test.go:20-45`, `internal/plugin/testmain_test.go:20-45`:
  mutex-protected registry, `m.Run()` then remove all dirs then `os.Exit`.
- Verified directly: `TMPDIR=build/tmp go test -count=1 -run
  '^TestIntegration_HappyPath_SpeakStub$' ./cmd/voicegod` → `before=0 after=0`
  (stub build ran in 0.638 s). Existing leaked `/tmp/voicego*-bin-*` dirs are
  timestamped 23:39-23:42 while `testmain_test.go` mtime is 23:45:45, i.e. they
  predate the cleanup; no dirs newer than 00:00 were left by this review's runs.

### New unit tests: real assertions, race-clean
- `internal/safego/safego_test.go` (Go panic recovery/log fields/counter/normal
  path): pass `-race` 1.019 s.
- `internal/sink/factory/factory_test.go` (Names copy/sorted, fresh instances,
  nil logger, unknown-name error lists known names): pass 1.024 s.
- `internal/daemon/daemon_test.go` (IsChild matrix, PID file create/error/remove,
  Daemonize log-dir error, real detached child re-exec + stdout/stderr capture +
  sentinel + reap + cleanup): pass 3.065 s. Child uses own test binary, no
  production path.
- `internal/server/enginedir_xverbs_test.go` (indexed vs linear hasVoice/
  hasLanguage/voiceLanguage/defaultVoiceForLanguage/voicesForLanguage/
  languageCodes, empty-index authoritative, noop directory, X-PING/X-CAPABILITIES
  wire incl. new extension lines, unknown X-verb, QUIT): pass 1.060 s. X-LANGUAGES/
  X-VOICES command handlers are also already covered in
  `internal/server/conformance_test.go:847-1071`.
- `internal/plugin/state_test.go` (all states + unknown, load string/parse):
  pass 1.025 s.
- `pkg/sdk/engine/chunker_edge_test.go` (byte-size edges, empty/degenerate
  flush-always, format-change flush of old remainder, emit error propagation on
  every path, progress event, Adapt close-flush send error): pass 1.034 s.
- `internal/ssip` fuzz seed sweeps (`Fuzz*` via `-run`): pass 1.030 s.
- `cmd/voicegod/main_helpers_test.go`: all pass `-race` 2.046 s (log level, TLS
  version floor, mTLS enable/options, unix/TCP options, defaultConfigPath,
  pprofSeconds, degraded metrics dump, config error paths incl. unwrapped legacy
  sentinel, real SIGUSR2 capture into temp XDG_STATE_HOME).

### ctest / engine C and real tests
- `scripts/run_ctest.sh` with host prereqs (espeak-ng + jack present, classic
  espeak missing): rc=0, espeak suite skipped with explicit reason, espeak-ng
  and new JACK suite ran and passed. Verbose:
  `TestC_Real_UnicodeRussian` (0.10 s), `TestC_Real_CancelAndErrorPaths`
  (0.02 s), `TestC_JackInfoShutdownCallbackState` / `Legacy` / `SampleRate` /
  `ShutdownAndRateIndependent` all pass.
- `cmd/voicego-engine-espeak-ng` mark-queue overflow/truncation/direct FIFO
  tests pin real C behaviour (64-entry FIFO, `marks_dropped`, 63-byte
  truncation, post-drain reuse); cgo wrappers free `CString` properly.
- ctest prerequisite skip/exit-code logic unchanged and correct; `sinks` probe is
  supported by `scripts/check_native_prereqs.sh:75-93`.
- `go vet` default (all touched packages) clean; vet with `alsa_real`,
  `jack_real,voicego_ctest` clean; vet with `espeak_ng_real,voicego_ctest`
  reports copylocks only on pre-existing lines 58-139 of
  `params_real_test.go`, not on the added tests.

### Real-tag sink tests and JACK isolation
- ALSA headless tests use only `"null"` PCM (or no device) and passed under
  `-race` in 1.031 s; invalid-device test fails fast (<1 s) with `ErrOpenFailed`
  naming `snd_pcm_open`. All new ALSA SRC edge tests passed under `-race`
  (1.042 s), including identity pointer, EOF-latch error, reset re-arm,
  multi-chunk ratio and stereo interleave checks.
- JACK headless tests inject fake handles through `Plugin.openBackend` and use
  real libsamplerate only; no `jack_client_open`, no JACK server; passed under
  `-race` (2.528 s). `TestRealBackendOpenOwnerStack`/`ShortPlayback` now skip
  unless both `VOICEGO_JACK_DUMMY_SERVER=1` and non-default non-empty
  `JACK_DEFAULT_SERVER`; verified libjack 1.9.22 contains
  `JACK_DEFAULT_SERVER` strings (env honoured). Full `-tags jack_real` package
  passes in 1.797 s with live tests skipped.
- `plugins/output/jack2/ctest_hooks_real.go` is gated
  `//go:build jack_real && voicego_ctest`; tests never connect to a live server.

### Speechd / libspeechd conformance
- Isolation verified in code and runtime: stub engines only, `null` sink,
  `t.TempDir()` UNIX socket, child env forces `SPEECHD_ADDRESS=unix_socket:<tmp>`
  and `XDG_RUNTIME_DIR=/nonexistent-*`; Python `autospawn=False`; C probe
  `spd_open2(..., autospawn=0)`; `PATH=/usr/bin:/bin`; no production socket or
  audio path touched.
- Skip behavior present for missing `spd-say`, `gcc`/`pkg-config`/
  `speech-dispatcher` pkg-config, and Python speechd import.
- On this host all tests ran and passed: `make client-conformance` 27.39 s
  (5 tests); repeated under `-race` 28.11 s. `TestSpeechdPython_Conformance*`
  assertions are substantive (notification on/off/begin-only/cancel-only,
  error-sync, raw 230/225/701/702 ordering, 703 with notification mask 0,
  STOP/CANCEL self/all/uid scopes, queue-full 502, dead-engine 703, Unicode +
  70 KB line, EOF cleanup). No orphan Python/spd-say/probe processes remained.

### Fuzz targets / seeds / Makefile targets
- `make fuzz-smoke FUZZTIME=1s` passes all 5 targets (ssip 3 targets,
  `FuzzFramedWriterSymmetry`, `FuzzSplitSentences` ~1.5-2.0 s each); no
  `testdata/` corpus files written. Writer-symmetry invariant (framed payloads
  concatenated byte-equal to text writer) and split rune-preservation property
  are meaningful and non-tautological; new text/framing seeds cover real SSIP
  commands, unicode, CRLF injection, SPEAK-count mismatch.
- `make -n fuzz-smoke FUZZTIME=1s` and `make -n client-conformance` show correct
  quoting and package paths; `.PHONY` includes `client-conformance`; Makefile
  `client-conformance` regex matches all 5 tests.

### Cleanup scripts
- `scripts/clean_test_tmp.sh` logic reviewed line-by-line: `-mindepth 1 -maxdepth
  1 -type d`, `-user $(id -u)`, explicit patterns (`voicego*-bin-*`,
  `voicego-guard-regress.*`, two-hex leaf under ROOT), 30-minute age guard
  unless `--all`; never targets live/live-test/prod paths; env override used by
  tests so real `/tmp` is not swept. `scripts/test_clean_tmp_regression.sh`
  passed (`PASS: clean_test_tmp defaults safe...`); `bash -n` clean on all
  modified scripts.

## Commands run (all isolated; no production paths)

| Command | Result |
|---|---|
| `go test -race -count=1 ./internal/safego ./internal/sink/factory ./internal/daemon ./internal/server -run ...` | pass (1.02 / 1.02 / 3.07 / 1.06 s) |
| `go test -race -count=1 ./internal/dispatch -run 'TestSplitSentences|TestByteLen...|TestDropBegin...|TestSegmentedSpeak|TestStreamRecv|FuzzSplitSentences'` | pass 1.16 s |
| `go test -race -count=1 ./internal/plugin -run 'TestStateString|TestLoadString|TestParseLoad'` | pass 1.03 s |
| `go test -race -count=1 ./pkg/sdk/engine ./internal/ssip -run 'TestChunk|TestAdapt...|Fuzz'` | pass 1.03 / 1.03 s |
| `go test -race -count=1 ./cmd/voicegod -run '<main helpers>'` | pass 2.05 s |
| `go test -count=1 -tags alsa_real ./plugins/output/alsa/` | pass 0.029 s |
| `go test -count=1 -tags jack_real ./plugins/output/jack2/` | pass 1.797 s (live skipped) |
| `go test -race -tags alsa_real -run '^TestSRCReal' ./plugins/output/alsa` | pass 1.042 s |
| `go test -race -tags alsa_real -run '<headless null PCM tests>' ./plugins/output/alsa` | pass 1.031 s |
| `go test -race -tags jack_real -run '^(TestRealAPIPlugin|TestRealWriter)' ./plugins/output/jack2` | pass 2.528 s |
| `scripts/run_ctest.sh` (`CTEST_STRICT=0`, host prereqs) | rc=0; espeak skip, espeak-ng + jack pass; verbose new tests pass |
| `make client-conformance` | pass 27.39 s |
| `go test -race -run '^(TestSpeechdPython_Conformance|TestLibSpeechd_)' ./cmd/voicegod` | pass 28.11 s |
| `make fuzz-smoke FUZZTIME=1s` | pass all 5 targets (~1.5-2.0 s each) |
| `scripts/test_clean_tmp_regression.sh` | PASS |
| `go test -count=1 -run '^TestRealPrereq_Piper$' ./cmd/voicego-engine-piper` | pass 1.45 s (model absent → skip after build) |
| `go test -count=1 -run '^TestRealPrereq_(ClassicEspeak|RHVoice)$' ...` | skip cleanly (libs absent) |
| `CGO_ENABLED=0 go build -tags piper_real ./cmd/voicego-engine-piper` | rc=1 (M1 failure scenario) |
| `go vet` touched packages (+ real tags) | clean except pre-existing copylocks in tagged params_real_test.go |
| `TMPDIR=build/tmp go test -run '^TestIntegration_HappyPath_SpeakStub$' ./cmd/voicegod` | pass 0.64 s; no temp build dirs left |
| `gofmt -l cmd internal pkg plugins scripts` | clean |

## Risks / open questions / environment observations

1. **Gate time / load**: on this host `make test` now adds ~27 s
   client-conformance + ~1.5 s piper real compile (warm cache) + ctest; `make
   race` adds the same conformance tests under `-race` (~28 s measured). On a
   cold GOCACHE, piper cgo compile can be much larger and is bounded by a 2 min
   test-internal timeout; on fully provisioned CI, three real backends compile
   twice (gate tests + `build_verify_ldd.sh`).
2. **Fixed timing margins** in S2 remain the main flake source under parallel
   package load; current host runs passed both non-race and race.
3. **Runtime-directory isolation (pre-existing)**: the in-process supervisor
   harnesses still resolve the production runtime base
   `$XDG_RUNTIME_DIR/voicego` (lock + isolated `i-<pid>` dirs) when
   `XDG_RUNTIME_DIR` is set; our conformance/race runs removed their `i-*`
   dirs, but an older stale `/run/user/1000/voicego/plugins/plugin-dir74322294`
   (23:40, before this review) remains. Consider setting `RuntimeBase` to a
   temp dir in test harnesses for full isolation.
4. **Pre-existing leftovers not touched**: an orphan
   `/www/voicego/build/tmp/d4/BenchmarkE2EFirstChunkLatency.../voicego-engine-stub`
   (PID 798594, started Dec 19 11:07, PPID 2055) was already running; it is not
   from this diff or this review. Old `/tmp/voicego*-bin-*` dirs (23:39-23:42)
   predate the new TestMain (23:45). `make clean-test-tmp` would clean >30 min
   old matching dirs; we did not delete anything. No new leftovers were created
   by this review's tests.
5. **Unverified on hardware**: real ALSA device playback (`VOICEGO_ALSA_REAL_DEVICE`)
   and live isolated dummy-JACK server tests were not run by design; their
   opt-in guards and skip paths were verified statically and via the documented
   commands (which skipped the live tests). `make verify-ldd` / full `make gate`
   was not run because host lacks libespeak-dev and librhvoice-dev (gate would
   exit 3 prerequisite-limited); linkage-affecting changes were inspected (no
   TTS link changes).
6. **Pre-existing vet noise**: `go vet -tags espeak_ng_real,voicego_ctest`
   fails on copylocks at `params_real_test.go:58,97,103,109,129,139` (existing
   code, not part of this diff); not exercised by default gate vet.
