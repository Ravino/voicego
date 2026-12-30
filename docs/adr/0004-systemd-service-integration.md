# ADR-0004: systemd readiness/watchdog and UNIX socket activation

- **Status:** Accepted (implemented 2026-12-19); amended by ADR-0022 (2026-12-30)
- **Date:** 2026-12-20
- **Deciders:** architect (supervision contract), implemented by go-engineer / linux-platform-engineer / test-engineer
- **Supersedes:** None
- **Related:** `docs/reports/2026-12-19-architect-supervision-contract.md` §2, §4, §10 (part of the proposed "ADR-007"); `docs/reports/2026-12-19-reviewer-supervision.md`; ADR-0003 (plugin process lifecycle); ADR-0005 (restart semantics); `contrib/systemd/README.md`; `docs/DEPLOYMENT.md` §2.

## 0. Changelog

- 2026-12-30 — Amendment (ADR-0022 §2.4): `WATCHDOG=1` is gated by server accept-loop liveness plus `Supervisor.Alive()` (supervisor not closed), not engine state; a failed notify write retries (up to 3 attempts, `clamp(interval/4, 1ms, 1s)`) and the sdnotify write timeout is 1 s.
- 2026-12-20 — Accepted. Defines `sd_notify` readiness/stopping/watchdog semantics, the user-unit layout (runtime/state dirs, limits, sandbox, `KillMode=mixed`) and optional systemd socket activation for the UNIX transport, including the explicit mTLS-plus-activation rejection. The supervision contract numbered the service-integration decision ADR-007; filed as ADR-0004.

## 1. Context

The previous units used `Type=simple` with no readiness or watchdog signal, no socket activation (the contrib README stated activation was not implemented), no runtime/state directory contract, and no limits beyond what the login session inherited. For a screen-reader user, a daemon that is "started" before its engines and accept loops are ready — or one that hangs silently after a crash loop — looks like the same failure: silence.

Two hazards shaped the design:

- **Activation descriptors must not leak into engine children.** Under `voicegod.socket`, fd 3 is inherited by `voicegod`; if engines are spawned before the listener is claimed, Go's `exec` preserves non-CLOEXEC fds and every eager engine inherits the SSIP listening socket.
- **Socket identity and lifecycle.** An activated socket is owned by systemd: the daemon must not unlink it on close, must still enforce the single-instance lock and configured-path match, and must not assume `LISTEN_FDS` belongs to it when `LISTEN_PID` differs.

## 2. Decision

### 2.1 `internal/sdnotify`

A small stdlib-only package (no global mutable state) implements the subset of `sd_notify(3)` needed:

- `Notify(state)` sends `READY=1`, `STOPPING=1`, `WATCHDOG=1` to `$NOTIFY_SOCKET` (filesystem path or `@abstract`), each bounded by a 100 ms write deadline. Missing socket or `ENOENT`/`ECONNREFUSED`/`EACCES`/`ENOTDIR` returns `(false, nil)`; no `NOTIFY_SOCKET` is a no-op.
- `Watchdog()` parses `WATCHDOG_USEC`/`WATCHDOG_PID`, returns `WATCHDOG_USEC/2` clamped to `[100 ms, 30 s]`, and disables the watchdog on pid mismatch or malformed values.

### 2.2 Readiness, stopping and watchdog semantics

`cmd/voicegod/notify.go` owns one `notifyController` per run:

- **`READY=1`** is sent once, only after config validation, supervisor boot, sink construction, TLS setup and all accept loops are running (`srv.Started()`), and only if shutdown was not already requested. `-lint` never sends `READY=1` even when `NOTIFY_SOCKET` is set.
- **`STOPPING=1`** is sent immediately when SIGTERM/SIGINT is observed, before the drain phases, and disarms the watchdog keepalive.
- **`WATCHDOG=1`** is sent every `WatchdogSec/2` only while the health predicate is true: the server accept loops are alive (`srv.Healthy()`) and at least one engine is non-terminal (`sup.Healthy()`; lazy `REGISTERED` counts healthy). If the predicate fails the daemon logs a WARN and withholds the keepalive; systemd's watchdog then restarts the daemon. The daemon never terminates itself on watchdog failure.

### 2.3 UNIX socket activation

Activation is opt-in and Linux-specific (`cmd/voicegod/activation.go`, `internal/transport/unix_activate_linux.go`):

- **Parsing:** `LISTEN_PID`, `LISTEN_FDS`, `LISTEN_FDNAMES` are parsed with a maximum of 1024 descriptors. A `LISTEN_PID` mismatch logs one WARN and falls back to a normal bind without closing foreign descriptors; unset/empty/zero `LISTEN_FDS` disables activation.
- **Selection:** the descriptor named `voicego` is preferred, then `ssip`; a sole descriptor is accepted when `N == 1`; ambiguous or unrecognised sets fail with an error naming the indices and names. Abstract-namespace sockets are rejected.
- **Claim before any engine spawn:** activation is parsed and claimed before `supervisor.New`/`Boot`. Claiming validates every listed descriptor, closes unselected inherited descriptors (with a WARN), duplicates the selected descriptor with `CLOEXEC`, and closes the original fd number. This guarantees eager engine children never inherit the daemon's listening socket.
- **Identity and lock:** the daemon still takes the sidecar `<socket>.lock`, skips stale-socket removal, verifies that the inherited listener is the UNIX socket bound at the configured `transports.unix.path` (Linux `unix_diag` VFS inode match, with a `/proc/net/unix` fallback), and on close closes only its duplicate without unlinking the activated path (`SetUnlinkOnClose(false)`). A configured path that is missing, replaced, or not a socket fails startup.
- **Explicit rejections:** inherited listeners are an error if `transports.unix.enabled = false`, and **mTLS on an activated UNIX socket is not supported in this release** — the combination is rejected explicitly at startup. Plain TCP/mTLS transports are unaffected, and standalone UNIX mTLS continues to work via a normal bind.
- **Fallback:** without activation environment variables, the existing standalone bind/stale-socket/`flock`-lock/unlink-on-close behaviour is unchanged.

### 2.4 Units and paths

`contrib/systemd/` ships:

- `voicegod.service`: `Type=notify`, `NotifyAccess=main`, `WatchdogSec=30s`, `TimeoutStartSec=120s` (30 s handshake + 30 s warmup per eager engine, in parallel), `TimeoutStopSec=15s` (5 s default `-shutdown-grace` plus teardown headroom before cgroup SIGKILL), `Restart=on-failure`, `RestartSec=1s`, `StartLimitIntervalSec=120`, `StartLimitBurst=10`, `KillMode=mixed`. `RuntimeDirectory=voicego` (0700), `StateDirectory=voicego` (0700) and `CacheDirectory=voicego` (0700, for engine cache views such as Vesper's nested voice-pack symlink view) with `ReadWritePaths=%S/voicego %t/voicego %C/voicego`; limits `LimitNOFILE=8192`, `LimitMEMLOCK=64M`, `LimitRTPRIO=95`; sandbox `NoNewPrivileges=true`, `ProtectSystem=strict`, `ProtectHome=read-only`, `PrivateTmp=false`, `ProtectControlGroups/Modules/Tunables=true`, `RestrictRealtime=false`. `voicegod.service.hardened` is retained as a compatibility filename with identical content.
- `voicegod.socket`: `ListenStream=%t/voicego/voicego.sock`, `SocketMode=0600`, `DirectoryMode=0700`, `FileDescriptorName=voicego`, `RemoveOnStop=true`, and deliberately **no `PartOf=voicegod.service`** so the socket and its inode survive service restarts.
- `voicegod-socket.conf`: drop-in adding `Requires=voicegod.socket`, `After=voicegod.socket`, `RuntimeDirectoryPreserve=yes` (otherwise the service's `RuntimeDirectory=` cleanup can remove the socket unit's directory on stop).
- `voicegod-limits.conf`: commented optional memory/CPU/nofile tuning; no default `MemoryMax` because engine children share the cgroup and piper can hold tens of MiB per resident voice.
- `scripts/check_systemd_units.sh` (wired as `make systemd-units` and into `make gate`) statically verifies unit keys, socket mode/name/no-`PartOf`, absence of removed v1 flags and `pkill`, and doc/unit path parity.

Limits are systemd **user** unit limits, so they cannot exceed the user manager's inherited hard limits; raising them requires the PAM/`user@.service` profiles documented in `contrib/systemd/README.md`.

## 3. Alternatives considered

- **Keep `Type=simple` and rely on TCP/socket probes.** Rejected: no signal for "engines booted and accept loops are running", and no liveness detection for a daemon whose engines all died.
- **Daemon self-restart on health failure.** Rejected: systemd already owns the restart policy, start limits and stop-time kill; self-exit races orchestration and loses `STOPPING=1` reporting.
- **Wrap the activated listener in mTLS.** Feasible (the TLS transport plugin accepts a base listener), but deferred: the supervision sprint shipped plain UNIX activation first and rejects the combination loudly rather than half-supporting it. TCP/mTLS transports are unaffected.
- **`SO_REUSEPORT` or two-daemon overlap.** Rejected: SSIP session state cannot migrate (ADR-0005); a second listener would split clients unpredictably.
- **Socket unit with `PartOf=voicegod.service`.** Rejected: it removes the socket during restart, returning `ENOENT`/`ECONNREFUSED` and reopening the window where stock libspeechd can autospawn upstream speech-dispatcher.

## 4. Consequences

- Under `voicegod.socket`, `connect()` during a service restart queues on the surviving listening socket and is accepted by the new instance; the socket path's inode is systemd-owned and unchanged across restart.
- The units require an `sd_notify`-capable `voicegod` build; an older build times out under `Type=notify` after `TimeoutStartSec`.
- `RuntimeDirectoryPreserve=yes` + socket unit is required so systemd does not delete the socket directory; the drop-in encodes this.
- Live verification of systemd's behavior (strict sandbox with go-plugin spawning, `StateDirectory` writability under `ProtectHome=read-only`, `RuntimeDirectoryPreserve` with an active socket unit, watchdog timing) remains pending on the target host and is tracked as a release risk; unit/doc claims are static-tested only so far.
- mTLS + socket activation remains unsupported until a later decision; the error message and docs state this explicitly.

## 5. Metrics / how to validate

- `internal/sdnotify/sdnotify_test.go` (datagram delivery, abstract namespace, timeout/error classification, `Watchdog()` clamping/pid mismatch).
- `cmd/voicegod/notify_test.go` (`READY=1` once after start, `STOPPING=1` first on shutdown and watchdog stop, health predicate states, `-lint` never ready).
- `cmd/voicegod/activation_test.go`, `cmd/voicegod/build_listeners_test.go`, `internal/transport/unix_activate_test.go` (parse/select, PID mismatch fallback, claim/CLOEXEC, path/inode verification, no unlink on close, mTLS rejection, `unix.enabled=false` rejection).
- `cmd/voicegod/supervision_fixes_test.go` (`TestEagerEngineChildDoesNotInheritActivationFDs`: active and unused activation fds closed; eager stub child has no listening socket and no `LISTEN_*`/`NOTIFY_SOCKET`/`WATCHDOG_*` env).
- `scripts/check_systemd_units.sh` via `make systemd-units` and `make gate`; live transient-unit checks belong to `/live-test`, never the gate.
