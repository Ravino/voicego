# voicego test health and coverage assessment — 2026-12-19

Read-only assessment by `test-engineer`. No source files were edited, no
production service or live audio stack was touched, and no test daemon was
started. The only test run was the ordinary stub/null-sink suite:

```sh
export PATH=/www/voicego/.toolchain/go/bin:$PATH \
       GOPATH=/www/voicego/.toolchain/gopath \
       GOCACHE=/www/voicego/.toolchain/gocache GOTOOLCHAIN=local
go test ./... -cover -coverprofile=build/cover.out -count=1 -timeout 9m
```

Available memory before the run: 17 GiB (`free -g`). Toolchain: Go 1.24.4.
`gofmt -l cmd internal pkg plugins` and `go vet ./...` are clean.

The run took ~90 s wall time (`cmd/voicegod` alone 72.3 s) and **failed one
test**: `cmd/voicego-engine-rhvoice TestCancelInSetup_PropagatesAsCanceled`
(`0/200 cycles returned context.Canceled — cancel-in-setup short-circuit
appears dead`). All other packages passed. The failure is reproducible (5/5 runs
without `-race`, GOMAXPROCS 1/2/8) and **passes under `-race`**, so it is a
scheduler-dependent test rather than a stable red or green result.

Artifacts: `build/coverage-run.log`, `build/cover.out`, `build/cover-func.txt`,
`build/race-missing.log`, `build/race-transport.log`, `build/race-timing.log`
(all under git-ignored `build/`).

## 1. Coverage per package

Measured with `go test ./... -cover` (per-package instrumentation only). Total:
**6419 / 9080 statements = 70.7%**. Test inventory: 26 packages with tests,
~824 `Test*` functions, 25 benchmarks, 1 fuzz target, 86 `t.Parallel()` calls,
39,023 LOC in `*_test.go` vs 39,501 LOC non-test.

| Package | Stmts | Covered | Cover % | Test/bench/fuzz funcs | Notes |
|---|---:|---:|---:|---:|---|
| `cmd/voicego-engine-espeak` | 564 | 407 | 72.2% | 50 | stub tag tests; real-tag tests not run |
| `cmd/voicego-engine-espeak-ng` | 634 | 461 | 72.7% | 81 | stub tag tests |
| `cmd/voicego-engine-piper` | 691 | 525 | 76.0% | 86 | stub tag tests |
| `cmd/voicego-engine-rhvoice` | 534 | 363 | 68.0% | 35 | **1 failing scheduler-dependent test** |
| `cmd/voicego-engine-stub` | 155 | 43 | 27.7% | 4 | engine runs as child process; not instrumented |
| `cmd/voicegod` | 411 | 106 | 25.8% | 74 | `main.go` 9.2%; `run`/`main`/pprof 0% |
| `internal/config` | 331 | 297 | 89.7% | 45 | strong unit coverage |
| `internal/daemon` | 31 | 0 | 0.0% | 0 | **no test files; package unused by `main`** |
| `internal/dispatch` | 750 | 568 | 75.7% | 55 | `segment.go` 12.3%; wedge path untested |
| `internal/dispatch/dispatchtest` | 158 | 0 | 0.0% | 0 | test-helper package; executed in other packages |
| `internal/engine` | 17 | 17 | 100.0% | 5 | |
| `internal/plugin` | 563 | 465 | 82.6% | 48 | `state.go` 0%; supervisor `RestartOnWedge` 0% |
| `internal/pluginutil` | 31 | 31 | 100.0% | 3 | |
| `internal/safego` | 18 | 13 | 72.2% | 3 | `Go` 0% |
| `internal/server` | 848 | 658 | 77.6% | 81 | X-verb handlers 0% in package tests (integration exercises some) |
| `internal/sink` | 17 | 17 | 100.0% | 5 | registry only |
| `internal/sink/factory` | 8 | 0 | 0.0% | 0 | **no test files** |
| `internal/ssip` | 203 | 185 | 91.1% | 34 | `NewFramedReader` 0% |
| `internal/transport` | 577 | 501 | 86.8% | 61 | `watchFiles` 0% |
| `internal/types` | 35 | 35 | 100.0% | 10 | |
| `pkg/api/engine/v1` | 519 | 191 | 36.8% | 10 | mostly generated protobuf/gRPC |
| `pkg/api/sink` | — | — | `[no statements]` | 3 | interfaces/types only; test binary runs |
| `pkg/api/transport` | 3 | 3 | 100.0% | 5 | |
| `pkg/api/types` | 21 | 18 | 85.7% | 8 | |
| `pkg/sdk/engine` | 254 | 115 | 45.3% | 22 | `Adapt`/`Serve`/standalone/hclog 0% |
| `plugins/output/alsa` | 630 | 495 | 78.6% | 41 | stub backend only; real-tag tests manual |
| `plugins/output/jack2` | 585 | 484 | 82.7% | 42 | stub backend only; real-tag tests manual |
| `plugins/output/null` | 24 | 13 | 54.2% | 3 | v2 `apisink.go` 0% |
| `plugins/speech/espeak` | 451 | 391 | 86.7% | 31 | stub backend only |
| `plugins/speech/null` | 17 | 17 | 100.0% | 5 | |
| **TOTAL** | **9080** | **6419** | **70.7%** | | |

`plugins/output/alsa/internal/calsa` and `plugins/output/jack2/internal/cjack`
are doc-only packages with no test files.

### Coverage-measurement caveats

- `go test ./... -cover` instruments only the package under test. The
  `cmd/voicegod` integration tests exercise `internal/server`,
  `internal/dispatch`, `internal/plugin`, `internal/sink/factory`,
  `pkg/sdk/engine` adapters, etc., but that execution is **not counted** in
  those packages' percentages. For example `internal/server`'s X-verb handlers
  show 0% in package tests even though `cmd/voicegod` tests call X-PING and
  X-CAPABILITIES end-to-end.
- Plugin binaries built and spawned by tests (`cmd/voicego-engine-*`,
  including the stub) are separate processes; their statements (and
  `engine_grpc.pb.go` handlers, `pkg/sdk/engine.Adapt/Serve`) are not
  instrumented. `cmd/voicego-engine-stub` at 27.7% and `pkg/sdk/engine` at
  45.3% therefore understate actual runtime exercise. Use
  `GOCOVERDIR` + `go build -cover` for child-process coverage.
- Generated `pkg/api/engine/v1` code should be excluded from quality thresholds
  or reported separately.
- A cross-package run (`-coverpkg=...`) was not done because the brief required
  one coverage run; the numbers above are the requested per-package measurement.

## 2. What is covered, and how

### Unit tests (stub / fake / in-process)
- **SSIP text wire** (`internal/ssip`, 91.1%): CRLF/LF trimming, EOF partial vs
  clean, long lines, NUL pass-through, dot-stuffing and `.` terminator,
  `SplitCommand`, reply/event formatting, concurrent Writer serialisation.
- **SSIP binary framing** (`internal/ssip`, plus `cmd/voicegod` integration):
  magic detection (including split reads and short streams), version
  rejection, frame roundtrip, partial reads, oversize cap, SPEAK count
  mismatch, symmetric writer, semantic equivalence, dot-survival, oversize
  close, bad version close, X-verbs over binary.
- **Config** (`internal/config`, 89.7%): TOML load/roundtrip, env expansion,
  legacy `espeakng` fatal message, transports compat alias, limits, mTLS
  schema/validators, full-fleet fixture validation.
- **Server session** (`internal/server`, 77.6%): HELLO, HELP, SET/GET
  round-trip + clamping + errors, LIST verbs, HISTORY GET CLIENT_ID + stub
  subforms, BLOCK/PAUSE/RESUME acks, CHAR/KEY plain-text override,
  cancellation/close, output-module selection/fallback, voice/language catalog
  fallback, dead engine 503, queue-full logging, writer backpressure/drop
  accounting/rate-limit, idle timeouts (real TCP), connection limits,
  mTLS cert identity, panic containment in handler/writer, binary OnError
  message-id format.
- **Dispatcher** (`internal/dispatch`, 75.7%): constructor validation, lazy
  worker spawn, priority ordering, queue full, cancel client/message, shutdown,
  idle TTL, sink reuse, errors (502/503), index marks, parallel enqueue,
  panic containment in Synthesize/Recv/sink Write, multi-rate sink reuse,
  engine gate, sink open recovery/backoff/abandoned-open caps, STOP/SPEAK
  races, prewarm sink.
- **Plugin host** (`internal/plugin`, 82.6%): discovery/shadowing/symlinks,
  eager/lazy lifecycle, validate/init failure exclusion, crash loop to DEAD,
  graceful/fast shutdown, concurrent EnsureReady coalescing, warmup, panic
  protection, catalog indexing, real gRPC round-trips with stub-built plugin
  binaries for all four engine families.
- **Transport / mTLS** (`internal/transport`, 86.8%): UNIX/TCP listen-accept-
  close, stale socket removal, plain-TCP policy matrix (never/loopback/subnets/
  always), TLS config knobs, expired/revoked/wrong-CA/no-cert rejection,
  hotload atomic cert swap, revoked reload closing live sessions, SIGHUP reload
  path, handshake worker-pool stall/cap/close, fsnotify degrade path, server
  identity and cert-bound limits.
- **Sink adapters**: ALSA/JACK stub-backend tests cover open errors, format
  checks, drain/cancel/underrun/reuse/headroom/resample contracts, ringbuffer
  concurrency, panic containment; eSpeak stub tests cover cancellation guard,
  backpressure, normalize, variants, catalog; SDK tests cover chunker framing
  and CGo executor.
- **Integration (`cmd/voicegod`, 72.3 s)**: boots supervisor + dispatcher +
  server in-process on temporary UNIX/TCP sockets, with stub engine plugin
  binaries and `null`/recording sinks. Covers text + binary SSIP, X-PING/
  X-CAPABILITIES, UNIX+TCP multi-transport, mTLS security matrix and
  cert-bound limits, crash/restart/backoff (including real 1/2/4/8/16 s
  schedule), lifecycle/zombie/FD/goroutine checks, backpressure, heterogeneous
  rates (Variant C), multi-engine stress, symbol isolation with both
  espeak-family stub plugins, and speech-dispatcher Python client handshake
  when `python3-speechd` is installed (otherwise skipped).

### Only tested with fakes / stubs
- The **entire default test suite** uses stub TTS backends and stub ALSA/JACK
  backends (or `null`/recording sinks). No native TTS library or audio device
  is exercised by `make test` or `make race`.
- `internal/dispatch` and `internal/server` unit tests use `FakeRouter`,
  `FakeSynthClient` and fake engine directories; real gRPC plugin routing is
  covered only by `cmd/voicegod` / `internal/plugin` integration tests.
- Real `voicegod` process startup, config loading from CLI flags, signal
  handling, daemonize, pprof/SIGUSR2, and signal-driven TLS reload are not
  reached by tests.

### Untested / weak areas
- **rhvoice cancel-in-setup regression test**:
  `cmd/voicego-engine-rhvoice/engine_transientssip_test.go:112` relies on a
  goroutine race to hit `serveCmd`'s short-circuit; it fails deterministically
  in the normal build here and passes under `-race`. Its `cancelTotal > 0`
  assertion is also weak because `Cancel` increments `cancelTotal` on every
  call before checking `pendingCmds`.
- **`internal/dispatch/segment.go` (12.3%)**: `splitSentences` is the BUG-2
  sentence splitter (opt-in via `VOICEGO_SEGMENT_SPEAK=1`, default OFF in
  `triple.go:363`). There are no unit tests for it and no test sets the env
  var; multi-segment `processSegment` event semantics are unverified. The
  comment itself records a known 3× spurious-502 regression while the feature
  is gated off.
- **Wedge watchdog / restart-on-wedge**: `firstChunkDeadline` (12 s) and
  `interChunkDeadline` (3 s) are hardcoded in `triple.go:687-688`;
  `Supervisor.RestartOnWedge`, `routerAdapter.RestartOnWedge`, and the
  watchdog `RestartOnWedge` call have no tests. Timeouts are too long for
  normal tests and not injectable.
- **CLI / process lifecycle (`cmd/voicegod`)**: `main.go` is 9.2% covered;
  `main`, `run`, `defaultConfigPath`, `parseLogLevel`, `tlsVersionFromConfig`,
  `mtlsAnyEnabled`, `mtlsOptions`, `shutdownSupervisor`, SIGUSR2 pprof
  capture/metrics dump are 0%. Only `buildListeners` (88%) and `lintConfig`
  (79.4%) have unit coverage. No test launches the real `voicegod` binary from
  config or checks flags/signals/log level/TLS-manager wiring.
- **`internal/daemon`** (0%, no tests) is not imported by `main`; either a
  Phase-2 leftover or dead code — clarify and test or remove.
- **Catalog/X verbs**: `X-LANGUAGES` and `X-VOICES` have no tests anywhere
  (`cmdXLanguages`, `cmdXVoices`, `lookupEngineCatalog`, `languagesHint` 0%).
  `X-ENGINES` is only checked for the legacy-rename case and speechd
  enumeration. `X-CAPABILITIES` advertises `X-ENGINES`, `X-LANGUAGES`,
  `X-VOICES` but tests assert only the two older extensions. Indexed-vs-linear
  fallback helpers in `enginedir.go` are largely untested by unit tests.
- **SDK public surface (`pkg/sdk/engine`, 45.3%)**: `Adapt` (GetInfo version
  stamping, ListLanguages/ListVoices/Validate, Synthesize chunker integration,
  Cancel, Shutdown), `Serve`, `WithLogger`, `WithStandalone`, `listenStandalone`
  and hclog adapter are 0%. Only `chunker` and `cgo_executor` are unit tested.
- **Sink factories/adapters**: `internal/sink/factory` has no tests;
  `plugins/output/null/apisink.go` is 0%; ALSA/JACK `APIPlugin.Cancel` and
  `Snapshot`/`NanScrubbed` are 0–23%; real CGO sink backends
  (`plugins/output/alsa/backend_alsa.go`, `src_real.go`,
  `plugins/output/jack2/backend_jack.go`, `ringbuffer.c`) are not compiled by
  default tests. Real-tag tests (`alsa_real_test.go`, `live_real_test.go`,
  `jack2_real_test.go`, `espeak_real_test.go`, engine `backend_real_test.go`)
  are manual/env-gated and never run by `make gate`. `make gate` only compiles
  the real tags; it does not run tagged tests or `make verify-ldd`.
- **Other 0% helpers**: `internal/plugin/state.go` (`ParseLoad`, `String`),
  `internal/safego.Go`, `internal/config/load.go expandExtraPathsSlice`,
  `internal/transport/tls.go watchFiles` (real fsnotify trigger path).
- **Always-skipped / environment-conditional tests**:
  `TestSpeechdPython_HistoryGetClientIDOverTCP` unconditionally calls
  `t.Skip`; the three speechd tests skip unless `python3-speechd` is present;
  real-hardware tests skip unless env vars and data paths exist. Skips are not
  reported in gate output as failures, so coverage silently erodes.
- **Unused/legacy test helpers**: `assertShortSocketPath` and
  `pluginProcessLeakSentinel` in `cmd/voicegod/harness_cleanup_test.go` are
  marked `nolint:unused`; the leak sentinel is a no-op log, not a real leak
  assertion.

## 3. Test harness map and gaps

| Piece | Where | Role | Gap |
|---|---|---|---|
| In-process integration harness | `cmd/voicegod/integration_*_test.go`, `integration_stub_test.go` | Builds stub plugin binaries and boots supervisor/dispatcher/server on temp UNIX/TCP sockets; null/recording sinks | Does not run `voicegod` binary/config; builds Go binaries at test time; temp binaries not cleaned |
| Plugin test harness | `internal/plugin/harness_test.go` | Builds `voicego-engine-stub`, creates per-test plugin dir | Same runtime `go build` and temp-dir leak; tests depend on `go` in `PATH` |
| Test daemon scripts | `scripts/start_test_daemon.sh`, `test_harness_guard.sh`, `test_guard_regression.sh`, `composition_verify.sh`, `assert_real_sink.sh`, `test-daemon-aloop.toml.example` | Manual `/tmp/user/1000/voicego-test/` harness; md5 staleness guard; static marker scan; ALSA aloop RMS proof | Not called by `make test`/`make gate`; no automated test for `start_test_daemon.sh`, `assert_real_sink.sh`, `composition_verify.sh`; usage examples still cite `/home/evgeniynekrasov/code/a11y-stack/voicego`; `--procname` kill scans `/proc` and uses `kill -9` rather than tracking only a started process group |
| `/live-test` skill | `.claude/skills/live-test/SKILL.md` | Safety procedure for isolated test daemons | Procedural only; no live-test invocation was needed/allowed for this assessment |
| CI | — | No CI config in repo (no `.github/`, no pipeline script) | Gate is manual; no scheduled fuzz/race/real-tag/GL job |

Concrete harness findings:
- **Temp binary leak**: `os.MkdirTemp("", "voicego*-bin-")` in
  `cmd/voicegod/integration_stub_test.go`, `integration_espeak_ng_test.go`,
  `integration_heterorate_test.go`, `integration_piper_test.go` and
  `internal/plugin/*_integration_test.go` is never removed. After two recent
  test runs, `/tmp` held **24 `voicego*-bin-*` dirs totalling 442 MB** (~200 MB
  per full run). One race compile hit a transient `ENOSPC` writing
  `/tmp/go-build.../vet.cfg`; tests also leave this outside the designated
  `/tmp/user/1000/voicego-test/` directory. The brief's scratch-in-`build/`
  and designated-`/tmp` rules are not honoured by these tests.
- **Socket path**: many integration tests use
  `filepath.Join(t.TempDir(), "voicego.sock")`; `shortSocketPath` only uses
  `$TMPDIR/voicego-test/<hash>.sock`, not `/tmp/user/1000/voicego-test/`.
  Long `TMPDIR`/test names risk the AF_UNIX 108-byte limit.
- **Hermeticity**: tests invoke `go build` (module root discovery), `python3`,
  and real-hardware env vars; `go` must be in `PATH` and the local toolchain
  sourced. No `TestMain` cleanup/leak audit; no `GOCOVERDIR` for child-process
  coverage.
- **Safety**: no Go test touched audio devices, `/dev/snd`, the production
  socket, or the live voicegod; no stale voicego processes were found after the
  run. Only temporary UNIX/TCP sockets and stub plugin child processes were
  used. `cmd/voicegod` lifecycle helpers inspect only children of the test
  process.

## 4. Flakiness, race and timing assessment

### `make race` scope
`Makefile:56` runs:
`go test -race ./internal/plugin/... ./internal/dispatch/... ./internal/server/... ./cmd/voicegod/... ./cmd/voicego-engine-espeak/... ./cmd/voicego-engine-espeak-ng/... ./cmd/voicego-engine-rhvoice/... ./cmd/voicego-engine-piper/...`

- It **does cover** plugin, dispatch, server, voicegod and the four engine
  plugins (the brief's dispatch/server/engine/plugin/gen).
- It **omits** `internal/transport`, `internal/ssip`, `internal/config`,
  `internal/types`, `internal/sink`, `internal/sink/factory`, `internal/engine`,
  `internal/pluginutil`, `internal/safego`, `internal/daemon`, `pkg/...`,
  `plugins/output/{alsa,jack2,null}`, `plugins/speech/{espeak,null}` and
  `cmd/voicego-engine-stub`. `.claude/CLAUDE.md` says race covers daemon and
  engine packages, but the Makefile omits `internal/daemon` and
  `internal/engine` (engine plugin commands are included; `internal/engine` is
  not).
- Several omitted packages contain tests explicitly designed for `-race`:
  `internal/transport/fixpack_test.go`, `tls_test.go` concurrent reload,
  `internal/ssip/writer_test.go TestWriter_Concurrent`,
  `pkg/sdk/engine/cgo_executor_test.go` stress, `plugins/output/jack2/cancel_test.go`
  (JACK_RT_BUG regression), `plugins/speech/espeak/cancelguard_test.go` and
  `backpressure_test.go`.
- I ran those omitted packages under `-race` sequentially: **all pass**
  (`internal/ssip` 1.0 s, `config` 1.1 s, `types` 1.0 s, `sink` 1.0 s,
  `engine` 1.0 s, `safego` 1.0 s, `pluginutil` 1.0 s, `sdk/engine` 1.3 s,
  `alsa` 5.7 s, `jack2` 9.0 s, `speech/espeak` 7.0 s, `engine-stub` 1.0 s,
  `transport` 2.9 s, `pkg/api/transport` 1.0 s). Adding them to `make race`
  costs ~25–30 s and closes the documented gap.
- Race target includes `cmd/voicegod` timing-sensitive integration tests. I
  spot-checked `TestMTLS_Latency_FirstBegin` under `-race`: p99 1.08 ms
  (unix), 1.14 ms (tcp), 1.47 ms (tcp+tls), well under 30 ms, so it is not
  currently failing on this host; however it remains host-load sensitive.
  `cmd/voicego-engine-rhvoice`'s failing test passes under `-race` because the
  race instrumentation changes scheduling — a clear sign the test is timing
  dependent.

### Flaky / timing-dependent tests
- **Hard failure now**: `cmd/voicego-engine-rhvoice/engine_transientssip_test.go:112`
  `TestCancelInSetup_PropagatesAsCanceled` (scheduling race; normal fail
  5/5, race pass).
- **Parallel goroutine-count assertion**: `internal/plugin/warmup_test.go:175`
  `TestWarmup_NoGoroutineLeak` calls `t.Parallel()` while many other
  `internal/plugin` tests are also `t.Parallel()` and spawn plugin
  processes/gRPC goroutines; it compares process-wide `runtime.NumGoroutine()`
  against a baseline with only +2 slack. Flake risk under parallel scheduling.
- **Long real-time backoff tests**: `cmd/voicegod/integration_crash_test.go`
  `TestCR2_BackoffOneSecondGap` (~1.5 s) and `TestCR3_FiveAttemptsThenDead_503Synchronous`
  (~31 s) use the real 1/2/4/8/16 s schedule, 1 ms polling, and loose but
  wall-clock tolerances (±500 ms + handshake slack). Under loaded CI/race they
  can fail or dominate runtime; `-short` skips them, but `make test`/`make race`
  do not pass `-short`.
- **Latency assertions**: `TestIntegration_HappyPath_SpeakStub` (200 ms BEGIN),
  `TestIntegration_SetSecondEngineThenSpeak` (200 ms SET), `TestIntegration_CancelMidStream`
  (500 ms cancel), `TestBackpressure_CancelDuringBackpressure_PromptUnwind`
  (1 s), `TestMTLS_Latency_FirstBegin` (30 ms p99 over 200 samples × 3
  transports). All pass now (including under race for the spot-checked cases)
  but are sensitive to host load; should be opt-in perf tests or use generous
  budgets.
- **Sleep-based window tests**: `internal/server/idle_test.go` (200–250 ms idle,
  sleep/poll), `internal/transport/fixpack_test.go` (50–300 ms sleeps),
  `plugins/output/jack2/cancel_test.go` (`time.Sleep(1ms)` race in 300
  iterations), `plugins/output/jack2/jack2_test.go` (`periodDur*6 + 20ms`),
  `plugins/speech/espeak/cancelguard_test.go` (2 ms sleeps, goroutine-count
  slack), `pkg/sdk/engine/cgo_executor_test.go` (20–50 ms sleeps),
  `internal/dispatch/sink_recover_test.go` (50–100 ms sleeps around
  close/open race), `TestSession_EnqueueWrite_DropLogRateLimited` (50 ms bursts
  against 1 s rate-limit window). Many are thoughtfully bounded, but all are
  candidates for `testing/synctest`/injected clocks.
- **Over-mocked/tautological or low-value tests**:
  `TestSession_*` tests use `net.Pipe` + fake router/sink/engine dir; good
  wire-level unit tests, but they bypass `Server.acceptLoop`, admission limits,
  and real dispatch. Null sink/engine tests (`plugins/output/null`,
  `plugins/speech/null`) mostly assert trivial stub behavior; harmless but not
  evidence of the real adapter path. `TestSession_EnqueueWriteNeverBlocks`
  depends on internal buffer caps (`writeChCap`, bufio sizes) plus 1024 slack;
  brittle to constant changes. `TestCancelInSetup_PropagatesAsCanceled` second
  assertion is tautological because `cancelTotal` increments unconditionally on
  every `Cancel` invocation.
- **Race-prone areas observed by design**: transport handshake pool/live-session
  registry, TLS hot reload, dispatcher sink cache open/close concurrency,
  writer goroutine/session drop accounting, plugin manager state machine,
  JACK ringbuffer cancel path, eSpeak watchdog/cancelMu, server session
  encoding selection/writer startup. The existing tests target these well;
  the main weakness is missing `-race` execution on several of them.

## 5. SSIP / spec / mTLS / sink / native assessment

- **Text SSIP conformance**: broad coverage against `SPEC.md` and
  `SSIP_VERBS.md`: HELLO, HELP, SET/GET parameter matrix (clamping, bad
  syntax, invalid values, round-trip), CHAR/KEY plain-text override (SOUND_ICON
  only has the bad-syntax check, not the SSML-off assertion), CANCEL/STOP
  acks/scopes, PAUSE/RESUME/BLOCK acks, HISTORY GET CLIENT_ID wire shape and
  per-session uniqueness + other HISTORY stubs, LIST variants and errors, and
  speech-dispatcher Python client handshake/rename tests. `SSIP_VERBS.md` is a
  Phase-2 snapshot and is stale (it describes LIST as a 500 stub and no v2
  catalog/X verbs); tests are the better source of truth for current behavior.
- **Binary SSIP**: `internal/ssip` unit tests and `cmd/voicegod` integration
  tests cover the documented `BINARY_SSIP.md` frame format, magic/version
  detection, cap, SPEAK count mismatch, dot-stuffing independence, symmetric
  replies/events and X-verbs. Missing integration coverage: non-default
  `max_frame_size`, binary over TCP/mTLS, idle timeout in binary mode, and
  data-frame/count mismatch over a live socket (unit-only). The single fuzz
  target `FuzzFramedReaderDecode` covers binary decode seeds only; its comment
  says "Run as part of the gate" but no Makefile target runs `-fuzz` and no
  corpus is checked in.
- **mTLS/transports**: strongest non-dispatch area (86.8% unit + integration
  security matrix + latency). Hot-reload watcher (`watchFiles`) and main's
  SIGHUP/TLS-manager wiring are not exercised; `buildListeners` mTLS branch
  (`mtlsOptions`, `tlsVersionFromConfig`, `mtlsAnyEnabled`) is 0% in practice.
- **Sinks**: ALSA/JACK stub tests are extensive (open/format/drain/cancel/
  underrun/resampler/ringbuffer/panic/reuse), but they validate the stub
  backends, not the CGO code. Real CGO backend logic (`snd_pcm_*` recovery,
  JACK callback/ringbuffer C, libsamplerate paths) executes only under
  `alsa_real`/`jack_real` tags, and the tagged tests are manual/env-gated.
  No automated ALSA loopback capture test is wired into the suite, despite
  `scripts/assert_real_sink.sh` and the aloop template; test coverage of
  `sink/factory.go` and `plugins/output/null/apisink.go` is zero.
- **Native engine backends**: real-tag tests exist for espeak, espeak-ng,
  piper, rhvoice (catalogue/synth/cancel/consumer-exit/warmup), but `make gate`
  only builds them; it never runs `go test -tags ...`, and model/voice-data
  paths are host-dependent (tests skip if unavailable). The hard invariant
  "voicegod links no TTS library" is checked only by manual `make verify-ldd`,
  not by `make gate` or CI.
- **Fuzzing**: 1 fuzz target (binary framing); no fuzz target for text SSIP
  reader/data-block, `SplitCommand`, config parsing/validation, session command
  dispatch, or SSIP writer. No fuzz duration in any gate/Makefile target.
- **Benchmarks**: 25 benchmarks (dispatch enqueue→first chunk, plugin first
  chunk, E2E first chunk, mTLS speed, catalog lookups, sanitize, sink writer,
  eSpeak). None run in gate/CI, only one uses Go 1.24 `b.Loop()`, one
  (`BenchmarkJackProcessCallback`) always skips under the stub build, and
  there is no baseline/benchstat regression threshold. Performance assertions
  live in timing tests rather than a dedicated perf gate.

## 6. Proposed test additions (ordered by value / effort)

### P0 — fast wins, high value
1. **Fix `TestCancelInSetup_PropagatesAsCanceled` deterministically** (rhvoice,
   and mirror to espeak/espeak-ng if applicable). Add a test seam/gate in the
   engine (e.g., block `serveCmd` after `registerPending` and before
   `cmd.cancelled()`, or expose a hook to close `cancelCh` deterministically)
   and assert both short-circuit paths return `context.Canceled` without
   calling `backend.synth`. Catches: current red suite + dead/racy cancel path.
   Also assert real `pendingCmds` membership rather than unconditional
   `cancelTotal`.
2. **`internal/dispatch/segment_test.go`**:
   - `TestSplitSentences` table: empty/whitespace, ASCII/CJK boundaries
     (`. ! ? … 。 ！ ？`), repeated punctuation (`?!`), trailing space, numeric
     dots (`3.14`), min-segment merge, long boundary-less input ≤ max size,
     UTF-8 rune preservation, nil/empty result.
   - `FuzzSplitSentences` property: concatenated segment bytes/runes preserve
     non-space content order; no empty/whitespace segment; no segment exceeds
     the max except an unsplittable rune edge; terminates.
   - `TestProcessSegment_MultiSegmentEvents` with `t.Setenv("VOICEGO_SEGMENT_SPEAK","1")`
     and fake client/sink: one BEGIN/END per SPEAK, segments delivered in
     order, cancel drops remaining segments. Catches: segmentation regressions
     (currently opt-in and untested; known 502 history).
3. **X-verb / catalog unit tests in `internal/server`**:
   `TestSession_XLanguages` (missing engine, unknown/excluded engine, known
   engine lines including human name fallback), `TestSession_XVoices` (missing
   args, unknown engine/language, gender fallback, lazy token, ordering),
   `TestSession_XEngines` (default marker, excluded omitted, DEAD/lazy listed),
   `TestEngineCatalogSnapshot_LookupFallback` (indexed vs linear `hasVoice`/
   `hasLanguage`/`voiceLanguage`/`voicesForLanguage`). Catches: untested
   advertised extension verbs.
4. **Wedge watchdog / `RestartOnWedge` tests**:
   - Make `firstChunkDeadline`/`interChunkDeadline` injectable via
     `dispatch.Config` (preserving defaults); add
     `TestStreamRecvWedgeTriggersRestart` with fake stream that stalls after
     Synthesize or mid-stream: assert error/503 event, `RestartOnWedge` called
     once, next request on same triple works.
   - `internal/plugin/TestSupervisor_RestartOnWedge` (stub crash marker or
     fake manager request): assert a crash is queued and engine restarts;
     test unknown engine is a no-op/error as designed. Catches: untested
     self-heal path currently at 0%.
5. **Cheap 0%-glue tests**:
   - `internal/sink/factory/factory_test.go`: `New` for null/alsa/jack2,
     unknown error names, `Names()` sorted; assert fresh instances.
   - `plugins/output/null/apisink_test.go`: `NewAPIPlugin` Info/Open/Write/
     Drain/Cancel/Close idempotence and achieved geometry.
   - `internal/plugin/state_test.go`: `ParseLoad`/`Load.String`/`State.String`
     incl. unknown → eager/UNKNOWN.
   - `internal/safego/safego_test.go`: `TestGoRecovers` waits for `Go` fn
     panic, asserts `Panics()` increments and process survives.
   - `internal/daemon/daemon_test.go`: `IsChild` with/without env,
     `WritePIDFile`/`RemovePIDFile` temp path, empty path no-op; explicitly
     document/test-or-remove `Daemonize` (re-exec test only if needed).
6. **SDK adapter tests (`pkg/sdk/engine/adapt_test.go`)**: fake `Engine` and
   fake gRPC stream; verify `GetInfo` stamps protocol/SDK versions only when
   zero, Languages/Voices/Cancel/Shutdown forwarding, `Synthesize` chunker
   target/event ordering + send-error abort, nil request handling, standalone
   listener setup. Catches: public SDK contract breaks hidden in subprocesses.

### P1 — medium effort, closes structural gaps
7. **`cmd/voicegod` main/run tests**: unit tests for `parseLogLevel`,
   `tlsVersionFromConfig`, `mtlsAnyEnabled`, `mtlsOptions`, `defaultConfigPath`,
   `shutdownSupervisor`; error-path tests for `run()` (missing config, no
   engines, all disabled, legacy name) without binding; optionally a
   `runWithContext` seam or live-test-guarded subprocess test that boots the
   real binary with a test config over `/tmp/user/1000/voicego-test/` and null
   sink (signal handling, `-lint`, pprof helpers). Catches: `main.go` 9.2%
   coverage and untested flag/TLS/pprof wiring.
8. **Harness hardening**:
   - Replace per-package `go build` + `os.MkdirTemp` with a pre-built test
     stub plugin (Makefile target or `TestMain` creating a temp dir and
     removing it) or `VOICEGO_TEST_STUB_BIN`; use
     `GOCOVERDIR`/`go build -cover` to collect child-process coverage.
   - Use `/tmp/user/1000/voicego-test/` (or `t.TempDir`) consistently and
     `shortSocketPath` for all long test names; add `TestMain` cleanup/leak
     audit and a real child-process sentinel instead of the no-op.
   - Shell tests for `start_test_daemon.sh` refusal guards/socket cleanup and
     `assert_real_sink.sh --emit-sidecar`; make it track and terminate only
     its own process group, and update stale usage paths.
9. **Race/gate expansion**:
   - Extend `make race` to all pure-Go packages including transport, ssip,
     config, types, sink/factory, sdk, alsa/jack2/espeak stub tests,
     pluginutil, safego, engine-stub (measured ~25–30 s, all green).
   - Split timing-heavy tests for race (`-short` or separate perf package/
     build tag) so `make race` stays deterministic; add `-shuffle=on -count=1`
     to gate/test targets; add `make verify-ldd` and real-tag compile + optional
     tagged test target; add `-coverpkg`/coverage threshold gate excluding
     generated `pkg/api/engine/v1`.
10. **Fuzz targets**:
    - `FuzzReader` (text `ReadCommand`/`ReadData`/`SplitCommand`, dot-stuffing,
      CRLF/LF, NUL, long lines; no panic/hang; data roundtrip invariants).
    - `FuzzFramedRoundtrip` (writer/reader symmetry).
    - `FuzzConfigLoad`/`FuzzValidate` if file setup can be fuzzed cheaply, or
      at least fuzz `unquote`/`parseClampedInt` and config field parsing.
    - Add `make fuzz` (e.g., 30 s per target) and a nightly job; keep seeds as
      regression testdata.
11. **Real-backend lane**: `make test-real` / CI job that runs
    `go test -tags alsa_real,jack_real,...` with mocked/skip-guarded device
    tests, plus a separately scheduled loopback audio test using
    `scripts/start_test_daemon.sh` + `assert_real_sink.sh` under explicit
    owner/live-test approval. At minimum, run `verify-ldd` in gate.

### P2 — modernization
- Upgrade toolchain from Go 1.24.4 (Go 1.25+ stable): `testing/synctest` is
  available now only with `GOEXPERIMENT=synctest` (verified: `go doc
  testing/synctest` fails without it, succeeds with the experiment). Use
  `synctest.Run`/`Wait` for idle timeout, warmup, sink reopen backoff, plugin
  lifecycle/deadlines, handshake timeouts and drop-log rate limiting to remove
  real sleeps and scheduling races.
- Add `go test -shuffle=on` to unit/race targets; consider `testscript` for
  CLI/config/-lint/error-message scenarios (especially frozen migration text)
  if adding `github.com/rogpeppe/go-internal` is acceptable; otherwise write
  stdlib subprocess tests against a prebuilt `voicegod` in a temp dir.
- Migrate benchmarks to `b.Loop()` and add a benchstat baseline/perf gate for
  the stated latency targets; add `goleak` or a deterministic goroutine audit
  for parallel packages.
- Add CI (currently absent): build, `go vet`, gofmt, `go test -race`,
  `-shuffle=on -count=1`, coverage table/threshold, fuzz smoke, real-tag
  compiles, `verify-ldd`, and a scheduled real-backend job.

## 7. Priorities summary

1. Make the suite green deterministically: fix the rhvoice cancel-in-setup
   test (P0).
2. Close the highest-risk untested functional paths: segmentation, wedge/
   restart, X-LANGUAGES/X-VOICES, SDK adapter, sink factory/null adapter (P0).
3. Harden harness + race/CI gates: cleanup temp binaries, extend `make race`
   to all pure-Go packages, add `-shuffle`, coverage threshold, `verify-ldd`,
   fuzz target, and a perf/real-backend lane (P0/P1).
4. Then broaden CLI/lifecycle coverage and move timing-sensitive tests to a
   deterministic `synctest`/fake-clock model (P1/P2).
