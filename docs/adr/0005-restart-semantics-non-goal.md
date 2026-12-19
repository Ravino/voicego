# ADR-0005: Zero-downtime restart and session handoff is a non-goal

- **Status:** Accepted (implemented 2026-12-19)
- **Date:** 2026-12-20
- **Deciders:** architect (supervision contract §5), implemented in the supervision wave
- **Supersedes:** None
- **Related:** `docs/reports/2026-12-19-architect-supervision-contract.md` §5, §10 (part of the proposed "ADR-007"); `docs/reports/2026-12-19-platform-anamnesis.md` (S-03/S-12); ADR-0003 (shutdown budgets); ADR-0004 (socket activation); `docs/DEPLOYMENT.md` §2.3.

## 0. Changelog

- 2026-12-20 — Accepted. Declares full live session/connection and engine handoff a non-goal for v2 and defines the supported upgrade story: systemd socket activation keeps the listener alive across restarts while shutdown drains in bounded phases. The supported behaviour is implemented and documented in `docs/DEPLOYMENT.md` and `contrib/systemd/README.md`.

## 1. Context

Operators upgrading or restarting `voicegod` asked whether an active Orca session can survive the restart. The supervision contract §5.1 assessed each resource:

| Resource | Can it be handed off today? | Assessment |
|---|---|---|
| Listening socket | Yes, via systemd socket activation | Cheap and high value (ADR-0004). |
| Live SSIP connections | Only with `SCM_RIGHTS` fd passing through a broker between old/new daemon | Custom protocol; sessions hold per-connection goroutines, buffered replies, sequence state and in-flight request handles. |
| Session state (client id, voice/rate/pitch, notification mask, message IDs) | No serialization; SSIP has no resume handshake | A reconnecting client re-runs `HELLO`/`SET`; preserving state invisibly would require replaying it and is error-prone. |
| Engine subprocesses | go-plugin has no reattach; children are tied to the supervisor's context and gRPC mux | Migration needs an external supervisor or double-fork engines with a new control channel, undermining crash isolation. |
| Sink/audio streams (ALSA PCM/JACK client) | In-process handles, ringbuffers, resampler state | Device state cannot transfer; a playing utterance would be truncated at best. |
| In-flight synthesis | gRPC stream owned by the old daemon | Must cancel or re-synthesize; clients get no resume token. |

For the primary clients (Orca, `spd-say`, libspeechd) the value of live handoff is low: Orca already reconnects on `SSIPCommunicationError`. The valuable part is keeping the socket path alive and not cutting short in-flight speech. A full handoff would be a multi-week redesign with high complexity and risk for little user-visible benefit.

## 2. Decision

- **Non-goal:** full zero-downtime restart, live SSIP connection migration, session-state transfer, engine-process handoff and in-flight synthesis continuation are not supported. They are not planned targets for v2.
- **Supported upgrade story:** restart-resilient socket activation plus bounded graceful drain:
  1. `voicegod.socket` owns the UNIX listening socket; it is not torn down with the service (no `PartOf`) and the daemon never unlinks an activated path (ADR-0004). `connect()` during the restart gap queues in the kernel backlog and is answered by the new instance; the socket path/inode is unchanged.
  2. On SIGTERM/SIGINT the daemon sends `STOPPING=1`, stops accepting, and drains in bounded phases within `-shutdown-grace` (default 5 s): session drain (20% grace), dispatcher drain (40% grace, reserving engine/sink time), engine shutdown, sink close, auxiliary stop (ADR-0003).
  3. During the drain window, new SPEAK/CHAR/KEY/SOUND_ICON requests are refused synchronously with `502 ERR SERVER SHUTTING DOWN` (no `225`, no 7xx event). Queued requests are cancelled with terminal `703 CANCELED` when dispatcher drain starts; an active utterance may finish within the session-drain window (default ~1 s) and otherwise ends with `703`/event or connection close (EOF). No replay of queued or failed messages across processes is guaranteed.
  4. After shutdown, systemd restarts the service (`Restart=on-failure`, `RestartSec=1s`); the new instance re-accepts queued connections.
- **Client guidance:** point `SPEECHD_ADDRESS` (or the Orca add-on socket setting) at the socket-unit path, disable upstream autospawn (`DisableAutoSpawn` in `speechd.conf`, `SPEECHD_CMD=/bin/false`, or the add-on's `autospawn=False`), and rely on the client's reconnect-on-error behaviour. `spd-say` in flight fails with a connection error and succeeds when re-run. No client code change is required for reconnect semantics.
- **Operator guidance:** configure `-shutdown-grace` / systemd `TimeoutStopSec` together. On normal shutdown a non-positive grace forces immediate cancellation and process-group kills (zero budgets); startup-error cleanup after supervisor boot is the exception and falls back to a fresh bounded 5 s context (ADR-0003 §2.5, `docs/CONFIG.md` "Shutdown grace and phases").

## 3. Alternatives considered

- **fd passing of live connections between old and new daemon (`SCM_RIGHTS` broker).** Rejected: requires a broker/socket unit not provided by systemd, serializing session goroutine state and in-flight request handles; high complexity and race surface.
- **Session-state snapshot/replay on reconnect.** Rejected: SSIP has no resume handshake; replaying queued messages risks double speech, which is worse than a lost utterance on a screen reader.
- **External supervisor for engines / engine reattach.** Rejected: go-plugin does not support reattach; double-forking engines with a new control channel weakens crash isolation and delays the supervision workhorse.
- **Longer default grace to let all speech finish.** Rejected as a default: stop latency would grow unbounded with queue depth; operators can raise `-shutdown-grace` explicitly if desired. The default 20%/40% split bounds stop time.
- **Do nothing (no socket activation).** Rejected: without a persistent socket, a restart gap produces `ENOENT`/`ECONNREFUSED`, which can trigger stock libspeechd to autospawn upstream speech-dispatcher on the same path.

## 4. Consequences

- Restarts drop existing connections and in-flight speech; clients must reconnect. This is documented in `docs/DEPLOYMENT.md` §2.3 and `contrib/systemd/README.md`.
- Socket activation makes restarts restart-resilient, not zero-downtime; the listening socket survives but session semantics do not.
- The `-shutdown-grace` split (20% session / 40% dispatcher) means the default active-utterance window is about 1 s, not the full 5 s; both `docs/DEPLOYMENT.md` and the units state this explicitly.
- If desktop demand later requires true handoff, it needs a new architecture (broker + session serialization + engine supervisor redesign) and a new ADR; nothing in the current implementation claims or implies it.

## 5. Metrics / how to validate

- Shutdown ordering and budgets: `cmd/voicegod/shutdown_test.go`, `cmd/voicegod/shutdown_integration_test.go`, `internal/server/shutdown_test.go` (a draining SPEAK returns synchronous `502 ERR SERVER SHUTTING DOWN`; queued requests receive `703`; total shutdown stays within grace + bounded overhead), `internal/dispatch/drain_shutdown_test.go`.
- Socket activation survival: `cmd/voicegod/activation_test.go` and `internal/transport/unix_activate_test.go` cover claim/identity/no-unlink; a live transient-unit restart test (connect during gap, HELLO answered by the new instance, socket inode unchanged, no upstream speech-dispatcher spawned) remains an explicit `/live-test` follow-up, not part of `make gate`.
- Client behaviour: `cmd/voicegod/integration_libspeechd_test.go`, `cmd/voicegod/integration_speechd_conformance_test.go`, and `cmd/voicegod/integration_speechd_python_test.go` cover the stock client paths against the isolated stub harness (skipping cleanly when the client packages are absent).
