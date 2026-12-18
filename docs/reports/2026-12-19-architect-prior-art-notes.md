# Prior-art notes: speech-dispatcher priority/STOP/CANCEL and sink device behavior

- **Date:** 2026-12-19
- **Author:** architect
- **Purpose:** supporting evidence for ADR-0001 and ADR-0002 (bulky citations kept out of ADRs)
- **Method:** read-only review of voicego at `main` @ `d049868`; upstream speech-dispatcher clone at `/tmp/user/1000/adr-research/speechd` (shallow clone of `https://github.com/brailcom/speechd.git`, commit `687292c98c2f45d3c654743826aeb5b53c6f6b0b`, 2026-12-18); Go 1.25/1.26 release notes fetched from `go.dev/doc/`. No code edits, no daemons started, no audio touched.

## 1. Upstream speech-dispatcher priority implementation

Upstream source files inspected (paths relative to speech-dispatcher repo root):

- `include/speechd_types.h:67-73` — `SPDPriority` values `SPD_IMPORTANT=1` ... `SPD_PROGRESS=5` (same numeric ordering as voicego `internal/types/types.go:15-21`).
- `src/server/server.c:150-196` — `queue_message` appends the new message to one of five global queues `MessageQueue->p1..p5` by priority, then calls `resolve_priorities(settings->priority)` at line 195 before `speaking_semaphore_post()`. There is a TODO comment at lines 191-194 that calling `resolve_priorities()` (especially `output_stop()`) at insertion is not ideal.
- `src/server/speaking.c:933-947` — `stop_priority(priority)`: if `highest_priority == priority`, calls `output_stop()`; clears that priority queue.
- `src/server/speaking.c:1013-1061` — `stop_priority_except_first(priority)`:
  - Looks at the last element of the priority queue (queue uses `g_list_append`, FIFO dequeue via `g_list_first`, `speaking.c:1115-1140`).
  - If the newest message has `settings.reparted <= 0` (plain message outside a BLOCK): removes just that newest message from the queue, calls `stop_priority(priority)` (clearing the rest and stopping current output if at that priority), then restores only the newest message.
  - Else (`reparted > 0`, message inside a BLOCK): if currently speaking the same priority with a different `speaking_gid`, calls `output_stop()`; then removes all queued messages whose `reparted != gid`, keeping the newest block group.
- `src/server/speaking.c:1063-1115` — `resolve_priorities(priority)`:
  - `SPD_IMPORTANT`: if speaking and `highest_priority != SPD_IMPORTANT`, `output_stop()`; clears queued `NOTIFICATION` and `PROGRESS`. It does **not** clear queued `MESSAGE` or `TEXT`.
  - `SPD_MESSAGE`: if speaking and current priority is neither `IMPORTANT` nor `MESSAGE`, `output_stop()`; clears queued `TEXT`, `NOTIFICATION`, `PROGRESS`.
  - `SPD_TEXT`: `stop_priority_except_first(TEXT)`; clears queued `NOTIFICATION`, `PROGRESS`.
  - `SPD_NOTIFICATION`: `stop_priority_except_first(NOTIFICATION)`; if speaking and `highest_priority != NOTIFICATION`, clears `NOTIFICATION` queue.
  - `SPD_PROGRESS`: clears `NOTIFICATION` queue; if speaking, keeps only the last queued `PROGRESS` message (special `last_p5_block` logic in `server.c:170-186` and `speaking.c:1093-1113`).
- `src/server/speaking.c:1115-1140` — `get_message_from_queues`: loops priority 1..5, takes `g_list_first` from the first non-empty queue; sets `highest_priority`.
- `src/server/parse.c:1093-1110` — `parse_block` (`BLOCK BEGIN`/`BLOCK END`): `inside_block` gets `++SpeechdStatus.max_gid` on BEGIN, reset to 0 on END; `parse.c:185` copies this value into `reparted` for each queued message inside the block. This is the grouping that makes multi-message blocks immune to self-preemption.
- `src/server/parse.c:696-763` — `parse_stop`/`parse_cancel`:
  - `all` -> `speaking_stop_all()` / `speaking_cancel_all()`;
  - `self` -> client uid via `get_client_uid_by_fd(fd)`;
  - numeric token -> `uid = atoi(...)`; `<= 0` returns `ERR_ID_NOT_EXIST`; calls `speaking_stop(uid)` / `speaking_cancel(uid)`;
  - anything else -> `ERR_PARAMETER_INVALID`.
  - The numeric argument is a **client uid**, not a message id: `speaking_cancel(uid)` -> `speaking_stop(uid)` + `stop_from_uid(uid)` (`speaking.c:602-608,978-987`), and `stop_from_uid` removes messages whose `settings.uid == uid` from all five queues. `speaking_stop(uid)` (`speaking.c:505`) stops active output if the speaking client matches.
  - `speaking_cancel_all` (`speaking.c:610-620`) calls `output_stop()` and clears all five queues.
- `src/api/c/libspeechd.c:935-949` — `spd_cancel` sends `CANCEL SELF`, `spd_cancel_all` sends `CANCEL ALL`, `spd_cancel_uid` sends `CANCEL <target_uid>`.

### 1.1 Comparison with voicego's `types.Preempts`

voicego `internal/types/types.go:39-63` documents a pure table:

| pushed \ current | IMPORTANT | MESSAGE | TEXT | NOTIFICATION | PROGRESS |
|---|---|---|---|---|---|
| IMPORTANT | no | yes | yes | yes | yes |
| MESSAGE | no | no | **no** | yes | yes |
| TEXT | no | no | yes | yes | yes |
| NOTIFICATION | no | no | no | yes | no |
| PROGRESS | no | no | no | no | no |

Differences from upstream master:

1. **MESSAGE vs TEXT.** voicego says `MESSAGE` does not preempt `TEXT`; upstream `resolve_priorities(SPD_MESSAGE)` clears the `TEXT` queue and stops active `TEXT`.
2. **IMPORTANT queued side.** voicego says `IMPORTANT` preempts queued `MESSAGE`/`TEXT`; upstream only clears queued `NOTIFICATION`/`PROGRESS` and stops the active non-IMPORTANT message (queued `MESSAGE`/`TEXT` survive).
3. **Equal-priority self rows.** Upstream `TEXT` vs `TEXT` / `NOTIFICATION` vs `NOTIFICATION` preemption is group-aware (`reparted` from `BLOCK BEGIN`/`END`) and in some cases keeps the newest message or restores/clamps; voicego has no BLOCK grouping (BLOCK is ack-only at `internal/server/session.go:884-885`), so applying the equal-priority rows literally would cancel sequentially pipelined `SPEAK`s.
4. **PROGRESS clears NOTIFICATION** upstream, which is not in `types.Preempts`; `NOTIFICATION` has asymmetric queue handling.
5. **Scope.** Upstream queues are global across all clients; voicego triples are per `(ClientID, Engine, Voice)` (`internal/dispatch/dispatch.go:44-48`) and `DESIGN_PHASE1.md:774-782` decided per-triple independence and no cross-handle preemption.

ADR-0002 therefore uses `types.Preempts` for Sprint 1 with a strict higher-priority rule (`new < current && Preempts`) and defers equal-priority/BLOCK/upstream-delta decisions to a client conformance probe. This avoids silently changing client-visible cancellation before `BLOCK` exists and before stock libspeechd/Orca behavior is measured against voicego.

### 1.2 Upstream order of 225/events (context)

Upstream replies `225 OK MESSAGE QUEUED` from the command parse path after `queue_message` returns the message id (`src/server/parse.c:185-205`, response assembled after `queue_message`); speaking happens on a separate thread woken by `speaking_semaphore_post()` inside `queue_message` (`server.c:197`). The same race window exists in principle upstream; voicego's deterministic admission callback (ADR-0002 §2.4) closes it unconditionally.

## 2. Sink/device behavior notes

- ALSA device selection: `plugins/output/alsa/config.go:106` reads `cfg.Device` (operator config; default from ALSA config, typically `default`). `plugins/output/alsa/backend_alsa.go:94` calls `openWithRetry(cfg.Device, ...)`; raw `hw:` devices are exclusive (EBUSY on second open; open retry adds up to ~850 ms per `docs/CONFIG.md`/config comments), while `default` may route through PipeWire/Pulse/dmix and allow multiple streams (which would mix, not serialize).
- JACK client/ports: `plugins/output/jack2/backend_jack.go:224-246` opens a client via `voicego_jack_client_open` (wrapping `jack_client_open`, `JackNoStartServer`), registers `out_1`/`out_2` ports (`backend_jack.go:251-290`) and connects to configured ports (`system:playback_1/2` default, `plugins/output/jack2/config.go:96-98`). `config.go:15-18,87` defaults client name to `voicego` and documents falling back to `voicego-<short-suffix>` on `JackNameNotUnique`. The monitor/logging uses the configured name, not `jack_get_client_name` (`backend_jack.go:244`, `jack2.go:131`); the c-cpp audit (`docs/reports/2026-12-19-ccpp-audit.md:173-175`) notes fixing this. Multiple JACK clients on the same playback ports are summed by the JACK graph and each adds an RT process callback/ring/ports.
- Contract text: `pkg/api/sink/sink.go:35-41` explicitly says methods are not concurrency-safe and the dispatcher drives the sink from one goroutine; `Cancel` order discipline and idempotency at `:100-118`; `Close` idempotent, no calls after at `:120-122`. `internal/dispatch/sink.go:40-43` claims per-module serialisation that does not exist. The harness fake (`cmd/voicegod/integration_harness_4_12_test.go:196-201`) masks this by serialising internally and asserting only byte totals.
- Voicego design docs: `DESIGN_PHASE1.md:756-782` (bounded buffer claim, per-triple independence); `docs/ARCHITECTURE_V2.md:278-300` (sink lifecycle, single-use handle, sink open timeout); `docs/SPEC_V2.md:768-773` (D6 single global sink; per-engine `output_module` override exists in config `internal/config/types.go:401-402`).

## 3. Go 1.25/1.26 release-note sources

Fetched 2026-12-19 from `https://go.dev/doc/go1.25` and `https://go.dev/doc/go1.26`; summary in `docs/reports/2026-12-19-architect-go-upgrade-window.md`.

Key facts recorded for the upgrade note:

- Go 1.25 (August 2025): new `testing/synctest` package (general availability; `Test`/`Wait`, virtual clock in a bubble); `sync.WaitGroup.Go`; `go vet` analyzers `waitgroup` and `hostport`; container-aware `GOMAXPROCS` default on Linux; `crypto/tls.ConnectionState.CurveID`; `crypto/sha3` improvements; experimental `encoding/json/v2` under `GOEXPERIMENT=jsonv2`; Green Tea GC as experiment; the Go 1.24 `GOEXPERIMENT=synctest` API still present but scheduled for removal in 1.26.
- Go 1.26 (February 2026): hybrid `SecP256r1MLKEM768` and `SecP384r1MLKEM1024` post-quantum key exchanges enabled by default in `crypto/tls` (in addition to X25519MLKEM768 already default in Go 1.24.4); `ClientHelloInfo.HelloRetryRequest` and `ConnectionState.HelloRetryRequest`; `errors.AsType`; built-in `new(expr)`; Green Tea GC enabled by default (10-40% GC overhead reduction reported); ~30% lower baseline cgo call overhead; heap base randomization; `crypto/mlkem` Encapsulator methods and `crypto/mlkem/mlkemtest`; old synctest API removed; `go fix` rewrite based on the analysis framework.
- Neither 1.25 nor 1.26 release notes mention `crypto/x509` ML-DSA certificate support as inspected; post-quantum *authentication* (ML-DSA certs) should be re-verified rather than assumed. `crypto/tls` PQ here is key exchange only.
