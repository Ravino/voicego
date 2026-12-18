# Sprint 0 core fixes — go-engineer report

Date: 2026-12-19. Baseline: `d049868`. Scope: Sprint 0 items 2–7 and 10-version
(owned paths: `internal/config`, `internal/plugin`, `internal/transport`,
`internal/server`, `internal/dispatch`, `cmd/voicegod`).

## Changes (file-level)

- **Config validation / strict keys** — `internal/config/load.go:68` rejects
  `md.Undecoded()` root keys; `internal/config/validate.go:57,109-174,404`
  validates `[server]` limits (`queue_size`, `sink_open_timeout_ms`), resolves
  v2 default output names from `loaded.Outputs` with nil registries, and only
  enforces the legacy ALSA rule in non-v2 configs. Wired into
  `cmd/voicegod/main.go:124` (before any side effect) and
  `cmd/voicegod/lint.go:58`.
- **Plugin supervision bounds** — `internal/plugin/config.go:28` adds
  `HealthPingTimeout` (default 1 s). `internal/plugin/plugin.go:450-587`:
  health check uses `ctx`-bounded gRPC health `Check` (`pingPlugin`,
  `healthCheck`) or bounded fallback goroutine; `healthCancel` cancels the
  in-flight ping; `stopHealthWatcher` waits at most `HealthPingTimeout`, then
  bounded-kills the plugin and abandons. `spawnReq` is buffered cap 1 and
  `Supervisor.KickSpawn` (`internal/plugin/supervisor.go:232`) is non-blocking
  and coalescing.
- **TLS accept pump** — `internal/transport/tls_transport.go:36,192-231`
  retries non-`net.ErrClosed`, non-cancelled `base.Accept()` errors with
  exponential backoff 5 ms → 1 s; resets on success; terminal errors still
  delivered once.
- **7xx-safe async errors + 225 ordering** — `internal/server/session.go:1189`
  (`replyEnqueueError`) and `:2024` (`asyncError`): text sessions emit a
  critical `703 CANCELED` event keyed to msgID instead of bare 502/503; binary
  sessions keep the id-carrying multi-line 5xx. `replyQueued` now runs inside
  `enqueueSpeakOpts` (`:1441`) before `dispatcher.Enqueue`.
- **Sink cancel / empty binary frame / shutdown drain** —
  `internal/dispatch/triple.go:542-547,562-564,827-830,871-875`: `s.Cancel`
  on `streamFailed`, drain/write errors; `streamChunks` returns the opened
  sink on Recv errors so residual audio is cancelled. `internal/server/session.go:365`
  answers empty binary frames with `411 ERR NO COMMAND`. `internal/server/server.go:467`
  `Shutdown` initiates teardown once and every caller waits on shared
  `shutdownDone` with its own ctx, so the graceful drain runs after the
  cancelled-ctx close watcher.
- **UNIX socket lock / stale-socket safety** — `internal/transport/unix.go:94-159,174-200`:
  sidecar `<path>.lock` exclusive non-blocking `flock`; `removeStaleSocket`
  refuses non-sockets and live listeners, removes only `ECONNREFUSED` stale
  sockets; `Close` unlinks only an owned socket and releases the lock.
- **Version from build info** — `internal/server/server.go:55-104`:
  `versionOverride` via `-ldflags -X`, `debug.ReadBuildInfo` module version,
  else `vcs.revision` 12-char (+`-dirty`), else `devel`; `main.go` logs it.

## Tests added / updated

New: `internal/config/validate_test.go` (`TestValidate_V2NilRegistries`),
`internal/plugin/sprint0_test.go`, `internal/transport/sprint0_test.go`,
`internal/dispatch/sprint0_test.go`, `internal/server/sprint0_test.go`,
`internal/server/version_test.go`, `cmd/voicegod/sprint0_test.go`; unknown-key
test in `internal/config/load_test.go:312`; stale-socket rewrite in
`internal/transport/transport_test.go`. Existing expectations updated for the
text 703 framing (`internal/server/panic_test.go`, `session_test.go`,
`cmd/voicegod/integration_test.go`, `integration_crash_test.go`,
`lint_test.go`).

Focused new tests repeated `-count=3 -race` across config/plugin/transport/
dispatch/server/cmd/voicegod: all pass.

## Gate results

Toolchain: `.toolchain` (Go 1.24.4). Commands run from `/www/voicego`.

- `make build`: PASS.
- `make test`: only failure is pre-existing
  `TestCancelInSetup_PropagatesAsCanceled` in `cmd/voicego-engine-rhvoice`
  (`engine_transientssip_test.go:179`, 0/200 cycles), owned by test-engineer.
  All other packages pass (`cmd/voicegod` 70 s).
- `go vet ./...`: PASS.
- `gofmt -l cmd internal plugins pkg`: clean (`FMT_OWN:0`).
- `make fmt-check`: FAIL — `gofmt -l .` walks `.toolchain/` (vendored Go
  tree/module cache with intentionally unformatted testdata); this is
  pre-existing and unrelated to repo sources.
- Real-backend compiles: `espeak_ng_real` PASS, `piper_real` PASS;
  `espeak_real` FAIL (`espeak/speak_lib.h: No such file or directory`),
  `rhvoice_real` FAIL (`RHVoice.h: No such file or directory`); host lacks
  those headers (c-cpp/linux-platform ownership).
- `env GOMAXPROCS=6 make race`: PASS (plugin, dispatch, server, cmd/voicegod,
  all four engine pkgs). Full logs: `build/go-engineer-gate.log`,
  `build/go-engineer-gate-rest.log`, `build/go-engineer-race.log` (ignored).

## Deferred / blocked

- Cross-engine shared sink race (`internal/dispatch/triple.go:427`,
  `internal/dispatch/sink.go:31-42`, `pkg/api/sink/sink.go:36-40`) — architect
  ADR / next round per brief.
- `[engines.engine].validate = "strict"` boot semantics still not wired
  (parsed/validated token only); needs owner/ADR decision.
- Docs/WIRE_DIVERGENCES/CHANGELOG/CONFIG updates for 703 text async framing,
  build-info version, strict root keys, socket lock — tech-writer, outside
  owned paths.
