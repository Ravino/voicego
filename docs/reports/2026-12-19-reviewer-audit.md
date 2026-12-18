# voicego adversarial audit — 2026-12-19

Scope: whole repository at HEAD `d049868` (`fix(dispatch): cap abandoned sink opens and count them per open`).
Method: static reading of source, tests and docs only. No builds, no tests, no daemon started,
no audio device touched. Known recent fixes (sink late-open cap, binary error-reply scoping,
device-down fail-fast, no-close-during-Open, sink-cache comment) were treated as fixed and not
re-reported except where a residual/adjacent defect remains.

Format per finding: **ID | severity | effort** — `location`; failure scenario; suggested fix.
Effort: S ≤ ½ day, M ≈ 1–2 days, L > 2 days.

---

## Executive summary

The codebase is unusually disciplined in lifecycle and failure containment (safego recovery,
goroutine inventories, bounded queues, sink open timeout/backoff, cancel wake-ups in C ringbuffers),
and the hard invariant (voicegod links no TTS library) holds structurally by build tags and separate
plugin binaries. The main risks are not missing safeguards but **contract drift between layers**:

1. The dispatcher's serialisation unit is the **engine**, but the shared resource is the **sink**
   (`sinkCache` returns one `pkg/api/sink.Plugin` per output module to every triple). Two engines
   sharing the default output module race on a sink whose contract explicitly forbids concurrent
   callers. Tests observe >1 concurrent sink writes and treat it as legal based on a false comment.
2. `config.Validate` exists, is tested, is documented as running at boot — and is **never called**
   by `cmd/voicegod` or `lint`. All schema checks (frame-size ceiling, connection limits, defaults)
   are dead in production.
3. Several guard rails are unbounded on the failure path: go-plugin's `Ping()` uses
   `context.Background()` and `stopHealthWatcher` waits without a deadline, so a wedged plugin
   deadlocks its own RestartOnWedge recovery and shutdown; the TLS accept pump treats any
   `Accept()` error as terminal; ALSA drain calls `snd_pcm_drain` from a second thread while the
   writer thread calls `snd_pcm_drop`.
4. Protocol/docs drift: SSIP_VERBS.md, BINARY_SSIP.md, CONFIG.md and several inline comments state
   behaviour that contradicts the code (empty binary frame, LIST/X- catalogue, Validate-at-boot,
   "SET never blocks", "dispatcher serialises per-sink", version string).

Finding counts: critical 1, high 6, medium 10, low 9 (+ quality/docs items).

---

## 1. Concurrency, dispatch and shared resources

### DISP-1 | CRITICAL | M — Shared sink handle is used concurrently by different engines
`internal/dispatch/triple.go:427` acquires `acquireEngineGate(req.Engine, ...)` — serialisation is
**per engine name**. `internal/dispatch/sink.go:31-42` claims "the dispatcher drives each opened sink
from a single triple worker at a time (per-(module) serialised by the one open handle)", and
`pkg/api/sink/sink.go:36-40,105-106` requires the opposite: "Methods are NOT required to be safe for
concurrent callers ... the dispatcher drives Write/Drain from that one goroutine ... the dispatcher
serialises per-sink". Neither is true in code.

Failure scenario: config has two engines (e.g. `espeak-ng` and `rhvoice`, or lazy `piper`) and one
output module (`[defaults].output_module = "alsa"`). Client A speaks on engine A, client B on engine B
(second client or `SET OUTPUT_MODULE`). Two triples `(clientA, engineA, voiceX)` and
`(clientB, engineB, voiceY)` run on different goroutines; both get the same `apisink.Plugin` from
`sinkCache.getOrOpen("alsa", ...)` and call `Write`/`Drain`/`Cancel` concurrently.
Consequences:
- `plugins/output/alsa/apisink.go:39-41,95-111` and `plugins/output/jack2/apisink.go:36-47,95-114`
  keep unsynchronised `armedRate` and `streamOpen`; Go data race, wrong resample ratio chosen
  mid-stream (pitch shift), one stream's second chunk treated as a new utterance.
- Both streams' PCM is fed into the same device stream; `setNextInputRate` resets libsamplerate in
  the middle of the other utterance; `Drain` from A flushes/reset while B is still producing;
  `Cancel` from A discards B's queued audio (`snd_pcm_drop` / JACK `setActive(false)`).
- A failing write in A invalidates the shared handle and closes it in a background goroutine
  (`internal/dispatch/sink.go:410-421`) while B still holds a reference (see DISP-6).

Why tests missed it:
- `cmd/voicegod/integration_harness_4_12_test.go:196-201` and
  `cmd/voicegod/integration_multi_engine_stress_test.go:196-202` assert nothing about
  `MaxConcurrentWrites()`; the test comment says "the dispatcher does NOT serialise per-sink, so >1
  is legal" and relies on the false claim that "the SINK serialises internally". The harness sink
  (`concurrentRateSinkPlugin`) is mutex-protected and models no per-stream state, so `-race` never
  fires. Real ALSA/JACK adapters have no mutex.

Fix: add a per-output-module gate (`sinkGates[outMod]`) held for the duration of a stream
(`streamChunks` + `Drain`/`Cancel`), or make the cache hand each active triple its own sink handle
(ALSA/JACK can open a second device handle only if the device supports it; a gate is simpler and
matches hardware constraints). Lock order must be fixed (engine gate → sink gate, never reverse).
Document that `Cancel` must not overlap another worker's `Write`. Effort M.

### DISP-2 | HIGH | S — `KickSpawn` blocks the SSIP session read loop
`internal/plugin/plugin.go:104` creates `spawnReq` unbuffered. `Supervisor.KickSpawn`
(`internal/plugin/supervisor.go:232-243`) sends on it with only `s.ctx.Done()` as an alternative and
claims to "return immediately". The per-plugin manager is a single goroutine (`plugin.go:175-190`)
that handles spawn synchronously and explicitly does **not** service `spawnReq` while waiting out
restart backoff (`plugin.go:537-538`; default backoff 1,2,4,8,16 s in `internal/plugin/config.go:53-56`).
`session.cmdSet` calls `KickSpawn` synchronously in the session goroutine
(`internal/server/session.go:986-989`) right after replying 216, with the comment "SET never blocks".

Failure scenario: client sends `SET OUTPUT_MODULE <engine>` for a lazy engine (cold spawn takes
hundreds of ms to seconds) while the manager is busy, or for an engine currently in backoff (up to
16 s). The 216 reply is already queued, so the client sends `SPEAK`; the session goroutine is stuck
inside `KickSpawn` and does not read the command until the manager finishes spawn/backoff. On a
single persistent Orca connection this stalls all speech control for the same session. Worse, if
the manager is stuck in a wedged step (DISP-3), the session is stuck indefinitely.

Fix: make the kick non-blocking (buffer 1 + `select default`, or spawn `go func` guarded by
`safego.Recover`), and coalesce duplicate kicks. Effort S.

### DISP-3 | HIGH | S — Health watcher `Ping` has no timeout; `stopHealthWatcher` waits unbounded; recovery deadlocks
`internal/plugin/plugin.go:476` calls `rpc.Ping()` on go-plugin's `ClientProtocol`. In go-plugin
v1.8.0 `GRPCClient.Ping()` (`$GOPATH/pkg/mod/github.com/hashicorp/go-plugin@v1.8.0/grpc_client.go:127-133`)
uses `context.Background()` — no deadline. A plugin process that is alive but wedged (e.g. stuck in
libespeak / libRHVoice, or its gRPC handlers blocked) makes the watcher goroutine hang in `Ping`
forever. `stopHealthWatcher` (`plugin.go:490-499`) closes `healthStop` then blocks on `<-p.healthDone`
without timeout.

Failure scenarios:
1. Dispatcher bounded-Recv watchdog calls `RestartOnWedge` → `crashCh` → manager enters
   `handleCrash` (`plugin.go:508-512`) → `stopHealthWatcher` waits on the watcher parked in `Ping`
   → manager stuck; no restart; every `EnsureReady` for this engine waits until its ctx deadline
   and the engine is permanently unusable. The recovery path deadlocks precisely in the wedge case
   it was written for.
2. Supervisor shutdown: manager receives ctx cancel, runs `teardownOnExit` (`plugin.go:583`) →
   `stopHealthWatcher` blocks forever → plugin is never shut down/killed. `Supervisor.Shutdown`
   returns after `shutCtx` (`supervisor.go:395-402`), leaving the manager goroutine and child
   process orphaned until the daemon exits.

Fix: bound the health check with a per-call context timeout (wrap go-plugin control or use a
goroutine+timeout around `Ping` and treat timeout as a crash), and make `stopHealthWatcher` select
on a short timer; on timeout kill the process first so the blocked RPC unblocks, then join. Effort S/M.

### DISP-4 | MEDIUM | S — `streamFailed` leaves residual audio playing (no sink `Cancel`)
`internal/dispatch/triple.go:528-547` calls `s.Cancel(context.Background())` on `streamCancelled`
(the BUG-1 fix). The `streamFailed` branch (`triple.go:548-568`) only calls
`cancelPluginUtterance` and returns; it never cancels the opened sink. `streamChunks` returns
`streamFailed, nil` on recv error / wedge (`triple.go:805-815`) and on sink write error
(`triple.go:845-858`).

Failure scenario: plugin crashes or is wedged after writing several chunks of an utterance (PCM is
already in the ALSA hardware buffer or JACK ring). The client receives 502/503 and the next `SPEAK`
starts immediately; residual audio of the failed utterance continues playing/mixes with the new
utterance. Same class of defect as the cancel-path BUG 1 that was fixed.

Fix: in `case streamFailed` call `s.Cancel(context.Background())` when `s != nil`; return the opened
sink from `streamChunks` on failure paths too (or cancel inside `streamChunks` before returning
`streamFailed`). Effort S.

### DISP-5 | MEDIUM | S — `225 OK QUEUED` enqueued after `dispatcher.Enqueue`; BEGIN/END can overtake it
`internal/server/session.go:1172-1201`: `enqueueSpeak(text)` calls `dispatcher.Enqueue` (line 1429)
and only after it returns does `cmdSpeak` call `s.replyQueued(id)` (line 1201). Event callbacks
(`OnBegin`/`OnEnd`/`OnError`) are written to the same FIFO `writeCh` from the triple worker as soon
as the engine produces its first chunk.

Failure scenario: a fast engine (stub or short utterance) or a worker that starts immediately
emits `701 BEGIN` and `702 END` before the session goroutine's `replyQueued` lands in `writeCh`.
On the wire the client sees `701-<id>`/`702-<id>` before `225-<id>`. Stock libspeechd clients
match the 225 reply synchronously (they expect it as the reply to SPEAK); asynchronous 7xx events
arriving early can be misinterpreted or queued out of contract order. This is an ordering race, not
a throughput issue.

Fix: reserve the msg id, enqueue the 225 reply (or a placeholder) before calling
`dispatcher.Enqueue`, or have the dispatcher guarantee `OnBegin` cannot fire until the enqueue call
returns and the session has written 225 (e.g. enqueue 225 first, roll it back only on Enqueue
error). Effort S/M.

### DISP-6 | MEDIUM | M — JACK writer `submit` vs `stop`: send-on-closed-channel panic
`plugins/output/jack2/writer.go:868-899`: `stop()` does `closed.Store(true)` then `close(w.cmdCh)`;
`submit()` checks `closed.Load()` then selects `case w.cmdCh <- cmd`. A concurrent `Close`/`Drain`/
`Write` can pass the check and send on the closed channel → panic. This becomes reachable through
DISP-1: worker A hits a write error, `sinkCache.invalidate` closes the shared handle on a background
goroutine (`internal/dispatch/sink.go:410-421`) while worker B is inside `Write` → `submit`. Also
`APIPlugin.Close` has no guard against concurrent `Write`/`Drain`.

Fix: remove the close of `cmdCh` and use a `stopCh` closed by `stop`; `submit` selects on
`cmdCh`/`stopCh`/`ctx.Done()`, and the writer selects on `cmdCh`/`stopCh`. Guard `APIPlugin` state
with a mutex (or enforce a single caller via the DISP-1 sink gate). Effort S/M.

### DISP-7 | MEDIUM | S — Per-session read buffer allocates `max_frame_size` (1 MiB default) per connection
`internal/server/session.go:223-227` creates `bufio.NewReaderSize(conn, srv.maxFrameSize)` for every
session (text or binary). Default `DefaultMaxFrameSize = 1 << 20` (`internal/config/types.go:63`);
`DefaultMaxConnections = 1000` per transport (`types.go:39`). Each admitted connection allocates
~1 MiB immediately, before HELLO, before any binary negotiation. `config.Validate`'s 16 MiB ceiling
(`internal/config/validate.go:398-403`) is not enforced (CFG-1), so a configured large value
amplifies directly.

Failure scenario: plain TCP loopback (default `plain_allowed = loopback_only`) or mTLS clients open
hundreds of connections; 500 connections ≈ 500 MiB idle RSS, and a bad `max_frame_size` multiplies
it. Local unprivileged memory-exhaustion DoS against an accessibility daemon.

Fix: keep a small default `bufio.Reader` (e.g. 4 KiB) and grow/allocate only when a long line or
binary frame is actually read; or allocate the buffer lazily on first binary framing / long line;
enforce the ceiling. Effort M.

---

## 2. Configuration, startup and operations

### CFG-1 | HIGH | M — `config.Validate` is never called; all documented startup validation is dead
`internal/config/validate.go:32` defines `Validate`; `docs/CONFIG.md:138` states
"`internal/config.Validate` is called once at boot". `cmd/voicegod/main.go:100` calls only
`config.Load` and never `Validate`; `cmd/voicegod/lint.go` does not call it either (only tests call
it; grep over non-test Go code finds no caller). Comments in `main.go:129` and `validate.go` rely on
it ("config.Validate already enforces...", "config.Validate has already guaranteed at least one
transport").

Concrete consequences:
- `[ssip.limits].max_frame_size` > 16 MiB or negative is not rejected. `Load` only defaults `0` to
  1 MiB (`internal/config/load.go:161-164`); `server.New` clamps any non-positive value to 1 MiB
  (`internal/server/server.go:176-178`) — so a negative value silently changes semantics, and a
  2 GiB value passes straight into the per-session `bufio.NewReaderSize` (DISP-7) → immediate OOM.
- `max_connections: -1` / `max_connections_per_client: -1` passes `Load`; `boundTransport.admit`
  only enforces `> 0` (`internal/server/listener.go:108-113`), so a typo silently removes the cap.
- `[defaults].output_module` / `[defaults].engine` pointing at unknown or disabled entries is not
  caught at boot; failures surface later as 502 on SPEAK or broken X-ENGINES hints.
- `[engines].validate = "strict"` semantics are not enforced at boot (documented elsewhere as not
  wired, but the general validation claim still stands).
- Wiring `Validate` as-is is not a one-line change: it imports legacy `internal/engine` and
  `internal/sink`, enforces "ALSA sink required" (`validate.go:157-166`) which contradicts v2
  configurations with only `null`/`jack2`, and its `Defaults.Voice`/`Language` checks only run on the
  legacy in-process engine registry. This is why the call site was probably dropped during v2.

Fix: split into a v2 validation path (transports, limits, mtls, `[engines]`, defaults against
v2 engines, sink names, frame-size ceiling) and call it in `main` and `lint` immediately after
`Load`; delete or tag-isolate the legacy ALSA/registry checks. Effort M.

### CFG-2 | MEDIUM | S — UNIX socket startup unconditionally unlinks the target path
`internal/transport/unix.go:55` calls `os.Remove(t.path)` before binding, regardless of file type or
whether another live listener is bound there. Comment says a stale socket from a crashed run is
removed; there is no check that the path is a socket or that no process is listening.

Failure scenario: (a) a second voicegod instance started with the same config unlinks the running
daemon's socket; existing clients remain connected to the old daemon, new clients connect to the
second instance (split-brain, conflicting audio output); (b) a misconfigured `path` pointing at a
regular file deletes that file. (A failed `net.Listen` after unlink has already removed the path.)

Fix: `Lstat`; if not a socket, refuse; if a socket, probe `net.DialTimeout("unix", ...)` and refuse
(or log + fail) when connection succeeds; remove only stale sockets. Effort S.

### CFG-3 | LOW | S — UNIX socket chmod failure is fatal despite the comment saying it is not
`internal/transport/unix.go:20-24` says "A chmod failure is not fatal ... surfaced as an error so the
caller can decide; the listener is left open", while lines 65-68 close the listener and return an
error. On filesystems where chmod on a socket is unsupported the daemon refuses to start. Align code
and comment (also consider 0o700 for the parent directory if the path lives under a shared dir; the
socket itself is 0o600, which is correct). Effort S.

### CFG-4 | MEDIUM | M — Graceful drain is skipped on SIGTERM because Serve's close-watcher passes an already-cancelled context
`internal/server/server.go:256-262`: the close-watcher inside `Serve(ctx)` reacts to `<-ctx.Done()`
by calling `s.Shutdown(ctx)` — where `ctx` is the just-cancelled root context. `Shutdown`
(`server.go:404-446`) executes `shutdownOnce.Do` once: it closes transports, cancels sessions,
launches `wg.Wait`, then immediately takes `case <-ctx.Done()` and records `shutdownErr =
context.Canceled`. The later `srv.Shutdown(graceCtx)` in `cmd/voicegod/main.go:398` is a no-op
(`shutdownOnce` already ran) and returns immediately, so the drain phase never waits for session
goroutines or their writer queues despite the "each step gets its own bounded deadline" comment in
`main.go:392-394`. Sessions' final buffered replies can be dropped, and dispatcher/supervisor
shutdown starts while session `run`/writer goroutines may still be unwinding.

Fix: in the close-watcher, derive a fresh bounded context (e.g. 5 s) rather than reusing the
cancelled ctx; or let `Shutdown` store the reason and allow a second caller with a longer ctx to wait
on `done`. Effort S.

### CFG-5 | LOW | S — `Version` constant lags the changelog
`internal/server/server.go:53` defines `Version = "0.3.7"` and advertises it via X-CAPABILITIES; the
top of `CHANGELOG.md:55` is `v2.0.4`. Clients/operators see a stale version. Effort S (single source
of truth via `-ldflags`, or update constant). 

### CFG-6 | LOW | S — Standalone engine mode via ambient env is unauthenticated and collides
`pkg/sdk/engine/sdk.go:55,157-166` treats any non-empty `VOICEGO_ENGINE_STANDALONE` value as
standalone mode; `listen.go:8-11` listens on `127.0.0.1:7700` with no auth. If the env var leaks into
a service environment (common operator accident), every engine plugin subprocess enters standalone
mode; the second one fails to bind 7700 and the engine crash-loops to DEAD. Also exposes engine
control RPCs to every local user. Fix: require an explicit CLI flag or a value parse; never inherit
unless intended; drop standalone from production child env. Effort S.

### CFG-7 | LOW | S — Health/manager backoff comment and `validate` doc drift
`internal/config/validate.go` defines `validateEnginesV2` etc., `docs/CONFIG.md` documents behaviour
of a function that is not called (see CFG-1). `lint.go` doesn't invoke it; `make lint` points at
`$HOME/go/bin/golangci-lint` while CLAUDE.md says only the local toolchain/config is used. Low.

---

## 3. Transports, mTLS and TLS

### TLS-1 | HIGH | S — TLS accept pump exits permanently on any `base.Accept()` error
`internal/transport/tls_transport.go:186-198`: on any error from `t.base.Accept()` the pump delivers
one terminal result and returns; `resultCh` is then closed and every later `Accept()` returns
`net.ErrClosed` (`tls_transport.go:132-143`). `server.acceptLoop` exits on `net.ErrClosed`
(`internal/server/server.go:302-306`). Go's `TCPListener.Accept` returns non-`ErrClosed` errors for
transient conditions such as EMFILE/ENFILE, ECONNABORTED, or a race with a listener reset; unlike
the plain TCP path, these are not retried.

Failure scenario: fd exhaustion (e.g. many sessions, or a sink leak) causes one `accept4` to fail
with EMFILE on the mTLS listener. The pump stops; the daemon remains "ready" and other transports
keep working, but every future mTLS connection is refused until restart. Also if `t.handshake`
returns a non-terminal error it is dropped silently and the pump continues, which is correct; only
the base accept is mishandled.

Fix: classify base accept errors: on `net.ErrClosed`/poolCtx done, terminate; on temporary errors
(net.Error Timeout/Temporary, EMFILE/ENFILE/ECONNABORTED/ENOBUFS) log and sleep with backoff, then
continue; only deliver a terminal error for persistent unexpected failures (and even then let the
server loop decide). Effort S.

### TLS-2 | MEDIUM | S — Revocation reload holds `reloadMu` while closing victims; raw 402 write can interleave with the session writer
`internal/transport/tls.go:410-458` holds `reloadMu` for the whole `reloadRevoked` and synchronously
iterates victims calling `s.closeRevoked()`. `internal/transport/tls_transport.go:413-420` sets a 2 s
write deadline and writes `402 ERR CERTIFICATE REVOKED\r\n` directly on the connection from the
reload goroutine, then closes. A slow/paused client can hold the reload for 2 s per victim, delaying
revocation of all subsequent victims and blocking SIGHUP/interval reloads (`reloadMu` is also taken
by `Reload` at `tls.go:392-393`). Separately, the raw write races with the session writer goroutine
and can interleave mid-line with an SSIP reply (protocol corruption), though the connection is closed
immediately afterwards.

Fix: snapshot victims under lock, release `reloadMu` before closing; close victims concurrently
(bounded) with a short deadline; enqueue the 402 through the session writer (or set a flag that
suppresses further writes) before closing. Effort S/M.

### TLS-3 | LOW | S — Client identity for UNIX sockets is the shared literal `"@unix"`
`internal/transport/policy.go:137-148`, `internal/transport/plugin.go:149-151`: every UNIX-socket
connection has identity `"@unix"`. With default `MaxConnectionsPerClient = 10` (or configured
non-zero), all local clients share one bucket; the 11th concurrent unix client is rejected with
`max_connections_per_client` (`internal/server/listener.go:108-113`) even though the operator
thinks of per-client as per-user/peer. Low impact for a single-user desktop (Orca + a few tools) but
confusing and produces rejections under probe/test load. Fix: document explicitly, or derive a
per-UID identity via SO_PEERCRED. Effort S.

### TLS-4 | LOW | S — Single client CA and reload semantics need a doc/test check
`TLSManager.loadCAPool` accepts one CA path; MTLS_SETUP.md should state this clearly if multiple
trust anchors are a likely deployment need. Not a defect per se; noted as an operational constraint.

---

## 4. Audio sinks, resampling and cgo threading

### AUD-1 | HIGH | M — ALSA `drain` calls `snd_pcm_drain` and `snd_pcm_drop` concurrently on one `snd_pcm_t`
`plugins/output/alsa/backend_alsa.go:473-521`: `drain` is called from the writer goroutine (pinned
via `runtime.LockOSThread` in `plugins/output/alsa/writer.go:314`; comment at
`backend_alsa.go:628` says "runShutdown on the pinned thread (Fix #3)"). The function flips the PCM
to blocking mode on the writer thread, then spawns a **new, unpinned goroutine** (lines 492-494)
that calls `C.snd_pcm_drain(b.pcm)`. On deadline or cancel the writer thread executes
`C.snd_pcm_drop(b.pcm)` (lines 507/511) while the spawned goroutine is still inside
`snd_pcm_drain` on the same handle; it then blocks on `<-drainResult`. libasound handles are not
thread-safe for concurrent calls, and the library is not guaranteed to tolerate a second thread
touching state owned by the blocked drain.

Failure scenario: a client issues `STOP` during the drain window, or the 3 s `closeDrainTimeout`
(`backend_alsa.go:649`) fires while the device is slow. Concurrent `snd_pcm_drain`/`snd_pcm_drop`
races internal state → crash, hang, or corrupted PCM state; at minimum it violates the project's
own "all snd_pcm_* calls on the pinned writer thread" invariant documented in the same file.
`runShutdown` (lines 635-645) uses the same path.

Fix: keep all libasound calls on the writer thread. Implement the bounded drain without blocking
`snd_pcm_drain`: flip to non-blocking, loop `snd_pcm_wait` + `snd_pcm_state`/`snd_pcm_avail` until
drained, deadline, or cancel channel fires; then `snd_pcm_drop`/`prepare` on the same thread. Effort M.

### AUD-2 | MEDIUM | S — Resamplers ignore `data.input_frames_used`; buffer floor 16 kHz silently drops input
`plugins/output/alsa/src_real.go:176-194` and `plugins/output/jack2/backend_jack.go:586-608` copy
input into the SRC, call `src_process`, then use only `output_frames_gen`; `input_frames_used` is
never read and remaining input is discarded. Output buffers are sized for
`minSupportedInputRate = 16000` (`plugins/output/alsa/src.go:81`, `src_real.go:69-72`,
`jack2/backend_jack.go:516`, `jack2/writer.go:236-240`); `alsa/src_real.go:69-72` uses
`min(srcRate, 16000)` only at construction, while `setInputRate` can later lower the rate without
resizing; JACK always sizes at the 16000 floor.

Failure scenario: an engine/voice reports a native rate below 16 kHz (e.g. 11025 Hz or 8 kHz voice
config), or ALSA is opened at 16 kHz and later receives a lower-rate stream. Required output frames
exceed `outCap`; `src_process` fills the output buffer and consumes fewer input frames than given.
The code returns the generated output and silently drops the rest of the input → chopped syllables /
truncated audio, with no error. The comment at `plugins/output/alsa/src.go:70-73` claims "serveWrite's
nOut > buffer guard turns that into a clean error", but `process` clamps `genSamples` to `outCap`
(`src_real.go:187-189`) and never errors, so the guard cannot fire for this case.

Fix: honour `data.input_frames_used` and re-run until all input is consumed (bounded loop) or size
outCap for the actual minimum supported/declared rate; reject rates below the configured floor
explicitly instead of truncating. Effort S/M.

### AUD-3 | LOW | S — JACK `Snapshot`/`NanScrubbed` are unsynchronised reads of writer-mutated fields
`plugins/output/jack2/writer.go:144-153,440,532-538`; `apisink.go:154-164` reads `nanScrubbed`
without a lock and `Snapshot()` reads `streaming`, `bytesIn`, `nanScrubbed` while the writer
goroutine mutates them. Documented as deliberate diagnostics, but a `-race` run with concurrent
diagnostic probes (the harness does call `Snapshot`/`NanScrubbed` in cancel tests) will report races
on the real backend. Use atomics (`atomic.Uint64`, `atomic.Bool`) or accept under `writeCmd` only.
Effort S.

### AUD-4 | LOW | S — JACK ringbuffer size and `ring_periods` validation
`plugins/output/jack2/backend_jack.go:289` passes `ringSize = period * ring_periods * 8` to
`jack_ringbuffer_create`. `/usr/include/jack/ringbuffer.h` does not document a power-of-two
requirement for this call, and JACK2's implementation rounds internally; `ring_periods` is only
required `>= 2` (`plugins/output/jack2/config.go:146-149`). No defect confirmed statically, but
worth an assertion/test against the linked libjack version since a non-power-of-two mask assumption
would corrupt indices. Effort S (test). 

### AUD-5 | LOW | S — JACK RT callback scratch comment vs code
`plugins/output/jack2/backend_jack.go:102-108` comments "1024 stereo float32 frames = 8 KiB", code
uses `float scratch[2 * 4096]` (4096 frames = 32 KiB). Fine for the 8 MiB OS stack; comment drift.

### AUD-6 | LOW | S — ALSA/JACK `APIPlugin` `Open`/`Write` state not guarded
Covered under DISP-1 for the cross-worker case; also `Open` called twice is checked only via
`p.sink != nil` without synchronisation, and `streamOpen`/`armedRate` are plain fields. Even with
DISP-1 fixed by a gate, adding a mutex or documenting single-caller ownership in the type is cheap.

---

## 5. Engine plugins, SDK and marks

### ENG-1 | MEDIUM | S — Piper cold-load grace cannot deliver audio after the host cancels the stream
`cmd/voicego-engine-piper/engine.go:682-704`: on a cold LRU miss, `synthCtx` is derived with
`context.WithTimeout(context.WithoutCancel(cmd.ctx), coldLoadGrace)` so generation survives the
request's cancellation. But the sink handed to `Synthesize` is the SDK's `sdkSink`, whose
`WritePCM`/`Mark` return `s.ctx.Err()` where `s.ctx = stream.Context()`
(`pkg/sdk/engine/adapt.go:83-88,123-141`). When the dispatcher cancels the gRPC stream on STOP /
timeout (guaranteed stop, `triple.go` cancel path via `streamCancel`), `stream.Context()` is done,
so the first `WritePCM` from the grace path fails immediately with `Canceled`; the serializer
(which performs `generate` synchronously) has still paid the full cold load and blocked later
SPEAKs on the same engine behind it. The comment's promise "the user hears what they asked for" is
unreachable for a cancelled stream. Fix: clarify the intended semantics; if grace is meant to let
the *current* request finish for a still-connected client, gate it on host-side non-cancel (e.g. the
host does not cancel the stream but only sends Cancel RPC) or have the adapter detect supersession
before loading; otherwise remove the false grace and abort earlier. Effort S/M.

### ENG-2 | LOW | S — Index marks ignore `OffsetBytes`, so marks can publish before preceding PCM
`cmd/voicego-engine-rhvoice/engine.go:393-404,429-441`, `cmd/voicego-engine-espeak-ng/engine.go:471-481,513-523`,
`cmd/voicego-engine-espeak/engine.go:387-396,413-421`: consume loops drain all marks from the mark
queue before reading any PCM and never compare `m.OffsetBytes` with consumed PCM bytes. The
backends do stamp a byte offset (`rhvoice/backend_real.go:397`, `espeak-ng/backend_real.go:792`,
`espeak/backend_real.go:567`). Since the producer ringbuffer can run ahead by tens/hundreds of KiB,
a mark for later SSML text can be emitted before the PCM that precedes it (and thus at the wrong
time for `INDEX MARK` / client-side word tracking). Fix: in consume, read PCM up to the mark's
offset (or buffer marks until consumed-bytes >= offset) before emitting the mark; or document that
index marks are approximate/early. Effort S.

### ENG-3 | LOW | S — `CGoExecutor.Stop` waits unbounded on in-flight callback; panics in callbacks kill the plugin
`pkg/sdk/engine/cgo_executor.go:81-90` (`Start` is idempotent and returns `nil` when already
started), and `:151-176` `Stop` closes `stopping` and blocks on
`<-done` with no timeout while the worker drains buffered items and waits for an in-flight fn. If a
C library call wedges in the executor (the exact espeak-ng wedge this project documents), `Stop`
never returns; plugin `Shutdown` RPC hangs until the host's `ShutdownRPCTimeout`, then the
supervisor kills the process (okay for cleanup, but the plugin cannot self-terminate). Callbacks
run without a recover on the worker goroutine; a panic in a CGo wrapper crashes the plugin process
(the supervisor will restart it, but all in-flight utterances get 503). Fix: bound `Stop` wait and
make shutdown order kill-first when the executor is wedged; recover around worker fn invocation and
surface as an error. Effort S/M.

### ENG-4 | LOW | S — Duplicated engine `main.go` boilerplate and commented history
`cmd/voicego-engine-{espeak,espeak-ng,rhvoice,piper}/main.go` duplicate signal/pprof/flag/serve
boilerplate; engine files contain long dated narratives ("2026-06-07", "BUG 1", "BUG 2",
"owner point"). This is maintainability debt rather than a bug; moving shared bootstrap into
`pkg/sdk/engine` would remove ~100 lines of duplication and reduce risk of drift. Effort M.

---

## 6. Protocol compliance and SSIP layer

### PROTO-1 | MEDIUM | S — Empty binary frame gets no reply, contradicting docs and giving the client a silent hang
`internal/ssip/framing.go:243-263` returns `""` for an empty command frame and says "the existing
handler treats as `ERR NO COMMAND`", repeated in `BINARY_SSIP.md:109-111`. In fact
`internal/server/session.go:364-366` does `if line == "" { continue }` — no reply. `SSIP_VERBS.md:59`
documents the skip (so the two docs disagree). A client that sends a zero-length frame and waits
for a reply hangs until its timeout. Decide the contract: either reply `411 ERR NO COMMAND` for
empty frames/lines (matching BINARY_SSIP.md and `session.go:811`'s unused-for-empty path) or update
both docs to say skipped. Effort S.

### PROTO-2 | LOW | S — Oversize text line closes connection although parser comment says "reject without dropping"
`internal/ssip/parser.go:39-45` returns `bufio.ErrBufferFull` with a comment "surface a typed error so
callers can reject without dropping the connection in an indistinguishable I/O error". `session.run`
(`internal/server/session.go:331-362`) treats any non-idle, non-framing error as a plain read error
and returns, closing the connection (and logs it as a read error, not a protocol error). A line
longer than `max_frame_size` therefore terminates the client's session without a 4xx. Consider
replying `411`/`500` with a clear message before closing, or fixing the comment. Effort S.

### PROTO-3 | LOW | S — Session writer drops terminal SSIP frames when the 512-slot backlog is full
`internal/server/session.go:599` sets `writeChCap = 512`; `enqueueWrite` (`session.go:642-655`) is
non-blocking and drops on full channel, including `priorityCritical` END/CANCELLED/ERR. The code
logs an ERROR admitting "client may hang on this msg id". A slow-reading or malicious client that
queues many SPEAKs with marks while not reading can lose its terminal frame (or an event for an
active msg id), leaving libspeechd waiting forever. Fix: reserve capacity for terminal frames (separate
small critical queue drained first, or blocking enqueue with a short deadline for critical ops),
and treat a persistent drop as a reason to close the session. Effort S/M.

### PROTO-4 | LOW | S — `X-CAPABILITIES` / docs mismatch and stale `cmdExtension` comment
`internal/server/session.go:1682-1683` comment says "Only the two implemented verbs are recognised",
but the switch at `:1691-1701` implements `X-PING`, `X-CAPABILITIES`, `X-ENGINES`, `X-LANGUAGES`,
`X-VOICES`; X-CAPABILITIES advertises all five (`session.go:1766-1770`). `SSIP_VERBS.md:185-198`
lists only the first two and claims `LIST <what>` is still a 500 stub (`SSIP_VERBS.md:53,117`),
whereas `cmdList` now serves the catalogue (verify against speech-dispatcher 0.11 semantics and
update SSIP_VERBS.md + `docs/WIRE_DIVERGENCES.md` accordingly). Effort S.

### PROTO-5 | LOW | S — `OnError` assumes non-nil error
`internal/server/session.go:1989` calls `err.Error()` without a nil check; any caller passing nil
(direct `EventSink` use or a future error path) panics the session writer/reader (recovered by
safego but drops the terminal reply). Add a nil guard mapping to `ERR INTERNAL`. Effort S.

### PROTO-6 | LOW | S — Text-session asynchronous 5xx shape
`internal/server/session.go:1994-2004`: for non-binary sessions OnError sends a bare `5xx ERR ...`
line asynchronously, which the comment acknowledges stock clients treat as a reply to the next
command. This matches the documented compromise (CHANGELOG "text sessions keep the bare line") but
should be called out explicitly in WIRE_DIVERGENCES.md/v2 client guidance; binary framing solves it
for new clients. No code change required unless Orca shows desync.

---

## 7. Dead code, duplication and test coverage

### QUAL-1 | MEDIUM | M — Two generations of engine/sink stacks coexist
`internal/engine`, `internal/sink`, `plugins/speech/espeak`, `cmd/voicego-engine-stub`,
`internal/daemon` (only a TODO reference in main) remain in the tree; `internal/config/validate.go`
still imports the legacy registry and enforces the v1 "ALSA always loaded" rule. `internal/types`
carries unused `Message`/`MessageKind`/`Event`; `Priority.Preempts` and `StateBusy` are unused.
This is the root cause of CFG-1/CFG-7 and makes readers (and tools) chase code that is not on the
runtime path. Delete or isolate with build tags / a `legacy` directory, then reintroduce real
validation. Effort M/L.

### TEST-1 | MEDIUM | S — Concurrency test explicitly permits the sink race
As detailed in DISP-1, `TestMultiEngine_ConcurrentSpeakNClients_NoCrossInterleave` logs
`MaxConcurrentWrites()` but does not assert it and uses a mutex-protected fake sink. Add a test with
a non-thread-safe sink that fails on concurrent entry (or asserts `maxConcurrentWrites <= 1`) and a
`-race` test with the real JACK/ALSA `APIPlugin` in stub-backend mode exercising two engines on one
module. Effort S.

### TEST-2 | MEDIUM | S — Missing regression tests for the findings above
No tests cover: `config.Validate` being invoked by `main` (only unit tests of `Validate` directly);
health watcher `Ping` hang + `RestartOnWedge`; transient TLS `Accept` error; `<16 kHz` resampler
input truncation; empty binary frame reply; `streamFailed` residual audio/cancel; `KickSpawn`
non-blocking; `Server` graceful-drain wait on SIGTERM; ALSA drain thread-affinity (hard without
hardware, at least assert `snd_pcm_*` call-thread invariant in stub/instrumented backend). Effort M.

### TEST-3 | LOW | S — Docs are stale in several places
- `docs/CONFIG.md:138` claims `Validate` runs at boot (false).
- `BINARY_SSIP.md:109-111` claims empty frame → `ERR NO COMMAND` (false).
- `SSIP_VERBS.md:53,117,185-198` lists LIST as stub and only two X- verbs (stale).
- `SPEC.md` still describes v1 in-process CGO monolith; keep it clearly labelled or move to
  `docs/archive/` and point to v2 docs.
- `internal/server/server.go:53` version `0.3.7` vs CHANGELOG v2.0.4.
- Inline comments: `sink.go` "single triple worker ... per-(module) serialised"; `session.go` "SET
  never blocks"; `unix.go` chmod "not fatal"; `backend_jack.go` 8 KiB vs 32 KiB.

---

## 8. What is done well

- **Hard invariant structurally enforced.** TTS CGO lives only in `cmd/voicego-engine-*` behind
  `*_real` tags; `voicegod` links only sink backends (ALSA/JACK via `alsa_real`/`jack_real`) and
  never an engine/TTS library; `Makefile` `gate` compiles each engine plugin separately and the
  whole tree with `REAL_TAGS`, and `verify-ldd` (Makefile lines 25-35) checks linkage. Classic
  espeak and espeak-ng symbol collisions are avoided by separate plugin processes.
- **Crash containment.** `internal/safego` wraps session loops, writer, triple workers, plugin
  manager, health watcher, accept loops, sink close; manager panic streak bounded → DEAD; writer
  poison handling; subprocess isolation means a TTS lib crash cannot take voicegod down.
- **Engine plugin lifecycle.** Single manager goroutine per plugin; state machine with waiters;
  handshake validation; restart backoff; `RestartOnWedge` with bounded-Recv watchdogs; fire-and-
  forget plugin Cancel RPC with timeout; kill bounded; catalog snapshots published under RWMutex;
  `EnsureReady` coalescing.
- **Bounded backpressure and queueing.** Queue cap 64 with `ErrQueueFull` → 502; per-engine gate
  prevents cross-utterance interleaving within an engine; idle TTL; sink open timeout 1.5 s with
  exponential backoff and late-open cap; stale-client handoff (`client` resolved after gate);
  reader/writer channel and idle deadlines; per-transport/per-client admission limits.
- **C ringbuffers and RT design.** SPSC atomics with acquire/release on head/tail; producer/consumer
  split with `LockOSThread`; cancel flag unblocks blocked writes; EOS after callback completion;
  mark queue; drain barrier using ringbuffer empty rather than wall clock; NaN/±Inf scrub before
  JACK; resampler EOF flush + `reset` fix for multi-utterance reuse; JACK `process` avoids Go
  allocations (preallocated C buffers); ALSA prepare-on-reuse/xrun recovery/headroom.
- **mTLS implementation.** TLS 1.3 minimum enforced; `RequireAndVerifyClientCert`; single CA pool
  loaded at startup; serial revocation checked at handshake and hot-reloaded (SIGHUP + fsnotify +
  interval); atomic cert/key swap; handshake worker pool with semaphore backpressure and graceful
  shutdown ordering (`workersWG.Wait` before closing `resultCh`).
- **SSIP wire handling.** Binary framing magic/version negotiation with pre-validated `SPEAK <n>`,
  count mismatch → desync close, no resync; dot-stuffing; CRLF writer; explicit wire code table and
  divergence doc; id-carrying async error framing for binary sessions; X-PING pre-HELLO safe.
- **Documentation and diagnostics.** Goroutine inventories, ordering trace hooks, wedge counters,
  pprof/SIGUSR2 bundle, structured logging, extensive rationale in comments (sometimes too much).

---

## 9. Quick wins (≤ 1 day each)

1. **CFG-1a:** call a v2-aware validation in `main` and `lint` (at minimum enforce
   `0 < max_frame_size <= 16 MiB`, connection limits > 0, default output module in configured sinks,
   default engine enabled, transport fields); fix `docs/CONFIG.md`.
2. **DISP-3a:** bound the health `Ping` (goroutine + timeout or grpc health context) and make
   `stopHealthWatcher` time out/kill-first.
3. **TLS-1:** retry temporary `base.Accept()` errors with backoff instead of terminating the pump.
4. **DISP-4:** call `s.Cancel(context.Background())` on `streamFailed` when a sink was opened.
5. **DISP-2:** make `KickSpawn` non-blocking (buffered channel / goroutine) and remove the
   synchronous wait from `cmdSet`.
6. **DISP-5:** enqueue/format the 225 reply before `dispatcher.Enqueue` (or add an ordering
   barrier).
7. **PROTO-1/PROTO-4/TEST-3:** align code and docs on empty frames, LIST/X- verbs, version, stale
   comments.
8. **CFG-2/CFG-3:** safe stale-socket detection (only sockets, probe connect) and fix chmod comment
   or code.
9. **ENG-2/AUD-2:** use `OffsetBytes` for mark ordering; honour `input_frames_used` and reject
   rates below the configured floor.

## 10. Suggested fix sequence

1. DISP-1 (sink gate or per-triple sink) + DISP-6 + TEST-1 — stop the data race and audio corruption
   first; this also removes the reachable panic path.
2. CFG-1 + DISP-7 — real validation and bounded read buffer before any external exposure.
3. DISP-3, TLS-1, DISP-2, DISP-4 — make failure paths bounded and recoverable.
4. AUD-1, AUD-2 — cgo/RT correctness before more real-hardware testing.
5. CFG-4, DISP-5, TLS-2, ENG-1/ENG-2, PROTO-* — correctness polish.
6. QUAL-1, TEST-2/3, ENG-3/4 — cleanup, tests, docs.

## 11. Limitations of this audit

- Static review only: no code was built or executed, no race detector run, no daemon or audio
  device touched (per brief).
- Hardware/libasound/libjack/libsamplerate behaviours (ALSA thread-affinity crash probability,
  JACK ringbuffer power-of-two rounding) are reasoned from API contracts and installed headers,
  not reproduced.
- Test results claimed by existing tests were not executed; coverage statements are about what
  the test source asserts, not observed failures.
