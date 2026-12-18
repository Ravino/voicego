# Sprint 0 adversarial review — reviewer report

Date: 2026-12-19. Baseline: `d049868`. Scope: uncommitted Sprint 0 diff
(`git diff`/`git status`), reviewed against
`docs/reports/2026-12-19-master-anamnesis-and-plan.md` and
`docs/reports/2026-12-19-go-engineer-sprint0.md`.

No code was edited, no daemons were started, and no audio/production
services were touched. The only build artifacts created were temporary files
under `build/review-tmp/`, removed after inspection.

## Findings

### M1 — MUST-FIX: cancellation during `Drain` does not tear down the sink; residual audio can play

Files: `internal/dispatch/triple.go:554-559`,
`plugins/output/alsa/writer.go:638-663,703-713`,
`plugins/output/jack2/writer.go:599-602,623-645,828-831`.

Concrete failure: a client sends `STOP`/`CANCEL` (or disconnects) while the
triple worker is in `s.Drain(reqCtx)`.

- `processSegment` handles `Drain` returning `context.Canceled` /
  `DeadlineExceeded` by calling `safeOnCancel` and returning, **without**
  calling `s.Cancel`. Every other cancel/failure path calls `s.Cancel`.
- ALSA: `serveDrain` sets `w.streamArmed = false` before `writePad`
  (`alsa/writer.go:649`) and returns on a cancelled tail/pad write without
  `snd_pcm_drop`. A later `s.Cancel` would hit `serveCancel`'s
  `if !w.streamArmed { return nil }` idle path and also skip the drop. The
  ALSA hardware buffer therefore keeps playing the cancelled utterance until
  the next `prepare` or sink close.
- JACK: `serveDrain`'s defer clears `streaming` and `active` on ctx cancel
  without the read-space discard barrier that `serveCancel` performs. With no
  `s.Cancel`, the next SPEAK can re-arm `active=true` before the RT thread
  observes `active=false`, replaying the old ring residual in front of the
  new utterance.

Fix: in the `Drain` context-cancelled branch call
`s.Cancel(context.Background())` before `safeOnCancel` (as the other paths
do). In ALSA `serveDrain`, drop the PCM on cancellation (or keep a state that
lets `serveCancel` drop it) before returning. In JACK, run the residual
discard barrier on the ctx-cancel path (e.g., `serveCancel` must not treat
`streaming == false` as "nothing to discard"). Add a regression test using a
recording sink for the drain-cancel branch and a JACK cancellation-followed-by-
immediate-next-Write test.

### M2 — MUST-FIX: enqueue failures became async `703`; stock Python clients can lose the error, and the synchronous `502` retry path is gone

Files: `internal/server/session.go:1184-1216,1436-1451,2024-2030`,
`docs/WIRE_DIVERGENCES.md:98-112`,
`internal/server/sprint0_test.go:31-58`.

Verified facts from installed Python `speechd` 0.12.0
(`/usr/lib/python3/dist-packages/speechd/client.py`):

- `_communication()` treats only non-7xx lines as command replies
  (`client.py:235-238`); 703 is mapped to `CallbackType.CANCEL` and therefore
  does **not** desynchronise the reply stream.
- `speak()` reads the `225` reply via `send_data()` and only then calls
  `add_callback()` (`client.py:754-762`); the client itself documents the race
  (`TODO` lines 758-760). `_CallbackHandler.__call__` silently ignores events
  for an unknown msg id (`client.py:396-405`).

Concrete failure: `enqueueSpeakOpts` queues `225` **before** `Enqueue`
(`session.go:1441`). On queue full, shutdown, or internal enqueue failure, the
server follows with an immediate `703` (`session.go:1184-1216,2024-2027`).
Because the two lines are written back-to-back, the Python reader thread can
parse and discard the `703` before `speak()` adds the callback; the caller sees
`225 OK` and no error. For `CHAR`/`KEY`/`SOUND_ICON` there is no per-message
callback at all, so the failure is deterministically invisible. This also
replaces the old synchronous `502 ERR QUEUE FULL`, which the old `cmdSpeak`
comment says `voicego-orca` handled as transient pressure with bounded retry;
the text session now sees a normal success/cancel and cannot retry. The claim
in `docs/WIRE_DIVERGENCES.md:102-103` that stock clients "no longer lose
events" is false for this case.

Fix options: preserve a synchronous non-2xx `502` reply for pre-admission
failures (they never produce dispatcher events; make admission happen before
`replyQueued` or add a small admission/start barrier), and keep `703` only
for failures that occur after `225` is on the wire. If the wire format stays
225+703, correct `WIRE_DIVERGENCES.md`, document that text clients cannot
distinguish enqueue failure from cancel, and adjust Orca/retry expectations.
The current test only checks wire order and does not exercise callback
registration after `225`.

### S1 — SHOULD-FIX: native synth failure status can leave the consumer waiting for EOS

Files: `cmd/voicego-engine-espeak-ng/backend_real.go:638-676`,
`cmd/voicego-engine-espeak/backend_real.go:412-423`,
`cmd/voicego-engine-espeak-ng/engine.go:505-521`.

`synthInternal` sets `eos` only when `exec.Submit` returns an error. If
`voicego_ng_synth` returns a non-`ENS_OK` status without invoking the callback
(e.g., a rejected/malformed synth), and similarly if classic
`voicego_espeakc_synth` returns non-`EE_OK` without a callback, the consumer
loops on `h.eos() && h.empty()` until the dispatcher's 12 s/3 s wedge timer
cancels the stream. The serializer is blocked on `consumerDone` in the
meantime, producing a 12 s stall plus a spurious engine restart. Fix: after
the synchronous C synth call returns, set the ringbuffer EOS when the status
is non-OK (and cancelled, if appropriate) before leaving the worker; test that
an invalid request wakes the consumer promptly.

### S2 — SHOULD-FIX: ALSA `serveDrain` silently discards resampler flush errors

File: `plugins/output/alsa/writer.go:638-648`.

`tail, ferr := w.resampler.process(nil, true)` only handles the tail when
`ferr == nil`; a non-nil `ferr` is silently ignored, `streamArmed` is cleared,
and the drain proceeds as if the utterance completed. A failed flush (for
example, an output-capacity error below the supported input-rate floor, or a
libsamplerate error) truncates the tail and loses the error; the dispatcher
emits `702 END`. Fix: surface `ferr` (wrapped as `ErrSRCProcessFailed`) after
setting the re-arm state so the dispatcher cancels/invalidates and reports the
failure.

### S3 — SHOULD-FIX: protocol/spec docs and test comments still describe old synchronous 502/503

Files: `docs/SPEC_V2.md:252-257,265-297,907,915,1034`,
`docs/IPC_PROTOCOL.md:161-186`, `SSIP_VERBS.md:42-45`,
`BINARY_SSIP.md:109-112`, `cmd/voicegod/integration_crash_test.go:11-14,129-142,341-354`,
`internal/server/session.go:1987-2004`.

These still state that SPEAK failures return synchronous `502`/`503` on the
SPEAK, that an empty binary frame is treated identically to a text empty line
(now it gets `411 ERR NO COMMAND`; text is ignored), and show old error
examples. Sprint 0 acceptance requires docs to match code; update these
references (WIRE_DIVERGENCES, CONFIG, CHANGELOG and README were updated).

### N1 — NIT: UNIX listener unlink/TOCTOU edges

Files: `internal/transport/unix.go:94-159,174-204`.

`net.Listen("unix", ...)` listeners unlink their path on `Close` by default
(`UnlinkOnClose`), and `Close` calls `ln.Close()` before the owned-path
`os.Remove`; if the path was replaced after bind, the runtime unlink still
removes whatever is at the path. The `ECONNREFUSED` probe followed by
`os.Remove` is also a TOCTOU window (the lock only excludes voicego
instances, not a foreign listener binding between probe and unlink).
`acquireLock` follows symlinks (no `O_NOFOLLOW`). Low practical risk for a
user-owned runtime directory, but `SetUnlinkOnClose(false)` plus an
inode/path check and `O_NOFOLLOW` would make the "only unlink what we bound"
guarantee real.

### N2 — NIT: bounded-stop documentation and test wiring

- `internal/plugin/plugin.go:554-577`: `stopHealthWatcher`'s doc says the wait
  is bounded by `HealthPingTimeout`, but the timeout path can additionally wait
  `KillTimeout` and another `HealthPingTimeout`. Behavior is bounded overall;
  fix the comment or state the worst-case bound explicitly.
- New C tests (`cmd/voicego-engine-*/callback_ctest_test.go`,
  `ctest_hooks.go`) require the extra `voicego_ctest` tag and are not invoked
  by any Makefile target; `make gate` compiles real tags but never runs them.
  The two espeak-ng cancel tests both set `cancel_sidecar`, while production
  `espeak-ng` `cancel()` deliberately does not raise that flag (see
  `backend_real.go:695-716`); add a test for the production cancel path and
  wire the C tests into a Make target where headers exist.
- `plugins/output/alsa/backend_alsa.go:357-366`: mapping `rc == 0` to
  `errAgain` only spins less when `waitWritable` waits; a device that reports
  writable while writei returns 0 can still busy-loop. A small backoff or
  repeated-zero error would close the remaining case.
- `plugins/output/alsa/src_real.go:69-74` lacks the `srcRate > 0` guard that
  `jack2` added; `plugin.Open` rejects non-positive rates, so this is only
  reachable from direct construction.

## Verified OK (checks performed)

- **703 / libspeechd compatibility**: installed Python `speechd` 0.12.0 parses
  `703-<msg>\r\n703-<client>\r\n703 CANCELED\r\n` as an async `CANCEL` event
  (`client.py:165,230-241,396-419`), not a command reply; no reply stream
  desync. 225 is queued before `Enqueue` on SPEAK/CHAR/KEY/SOUND_ICON paths
  (`session.go:1441`); writer channel is strict FIFO; binary 5xx keeps the
  id continuation line.
- **Config**: strict root key rejection (`internal/config/load.go:68`);
  `Validate` called before side effects in `cmd/voicegod/main.go:124` and
  `lint.go:58`; server negative limits rejected; v2 nil-registry resolution
  and shipped example tests pass. `go test ./internal/config` passed.
- **Plugin health/KickSpawn**: bounded gRPC `Health.Check` against
  go-plugin's `"plugin"` service with context timeout, fallback bounded ping,
  `healthCancel` + bounded watcher stop, non-blocking buffered `KickSpawn`
  coalescing. `go test ./internal/plugin` passed.
- **TLS accept pump**: retries transient errors with 5 ms→1 s exponential
  backoff, resets on success, exits promptly on context cancel/`Close`.
  `go test ./internal/transport` passed.
- **UNIX lock/stale socket**: sidecar `flock` acquired before stale probe;
  non-socket and live foreign sockets refused; socket chmod 0600; owned-only
  unlink guard; lock released on failure/Close. `go test ./internal/transport`
  passed.
- **Server shutdown**: shared `shutdownDone`; first cancelled-ctx call starts
  teardown and returns, later grace call waits for session drain. Tests passed.
- **Native**: ALSA same-thread nonblock drain state machine (`TestRealBackendDrainNull`
  passed); `writeFrames` rc==0 handled; resampler loops on `input_frames_used`
  and EOF flush (ALSA/JACK `TestSRCReal` passed for 8k–24k and overflow);
  JACK `shutdownCh` removes `cmdCh` close race and writes never block
  (`TestServeDrainClearsActiveBeforeTrailingWait`, `TestStopConcurrentWithSubmitNoPanic`,
  `TestSnapshotConcurrentWithWriter` passed); `jack_get_client_name` used for
  autoconnect; JACK resampler flush loop passes real tests; rhvoice
  deterministic setup hook repeats (`go test -count=3 ./cmd/voicego-engine-rhvoice`
  passed); espeak-ng C callback tests pass with
  `-tags espeak_ng_real,voicego_ctest` (zero/negative samples not EOS, NULL
  wav EOS, cancel EOS, set_eos, ringbuffer completeness/cancel). Classic
  espeak callback code matches installed espeak-ng header contract; classic
  real build not runnable on host (headers absent).
- **Hard invariant / hygiene**: `voicegod` built with
  `-tags alsa_real,jack_real` links only `libasound`, `libsamplerate`,
  `libjack` (no espeak/rhvoice/sherpa/onnxruntime); espeak-ng plugin links
  `libespeak-ng.so.1`; no secrets or forbidden process-name kills in diff;
  scripts use test paths under `/tmp/user/1000/voicego-test` or repo scratch;
  `examples/...` build; Orca Python files parse; Makefile has TMPDIR wrapper,
  `-shuffle=on`, full pure-Go `-race`, `verify-ldd` in `gate`, and fuzz-smoke
  targets.

## Risks / open questions

- `make gate` could not be run end-to-end on this host: `verify-ldd`/real
  builds require `espeak_real` and `rhvoice_real` headers that are absent
  (pre-existing; go-engineer report confirms). Full `make test`/`make race`
  were not run by the reviewer (only targeted package tests per brief).
- ALSA real-device drain/write behavior was exercised only with ALSA null PCM;
  JACK RT/hardware behavior, loopback audio, systemd unit behavior and Orca
  48.1 runtime behavior were not executed.
- Python client callback-registration race for immediate events is a
  client-side `TODO` that 225-before-events cannot eliminate; M2 should be
  resolved or documented before relying on text error delivery under load.
- `verify_ldd.sh` treats an `ldd` line `libX => not found` as "present"
  (name matches) if a runtime library is missing; it proves link entries, not
  runtime resolvability.
