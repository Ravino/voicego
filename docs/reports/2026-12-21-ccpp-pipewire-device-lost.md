# 2026-12-21 — PipeWire native sink false `device lost` on backpressure

**Scope:** `plugins/output/pipewire/` and its tests. No production service,
audio daemon, installed config, systemd unit, or live desktop state was
changed; production PID was never signalled. No commit was made.

## Root cause (confirmed with live-session instrumentation)

The PipeWire monitor treated the writer's `rtStalled` fallback as an immediate
`EventDeviceLost`:

- `writer.pushToRing` set `rtStalled` when a full ring accepted zero bytes
  across more than `max(2*periodNs, 20ms)` = 40 ms (configured `node.latency`
  960 frames = 20 ms). `rtStalled` was sticky and never cleared on progress,
  lifecycle exit, or cancel.
- `monitor.checkHealth` emitted `EventDeviceLost` (`status=0`, reason
  `"pipewire device lost"`) on the next 100 ms health poll even though the
  stream was healthy.

Real-session instrumentation (temporary, removed) showed the missing piece:
`Open` breaks as soon as the stream reaches `PW_STREAM_STATE_PAUSED`, before
PipeWire/WirePlumber completes linking and moves it to `STREAMING`. The RT
process callback does not run while the stream is `PAUSED`. A first `SPEAK`
that arrives immediately after open writes the prefill plus the first chunks,
fills the ring, and then sees zero accepted bytes and zero RT progress for the
activation/link delay. Across 5 fresh open/close cycles the observed
PAUSED→STREAMING delay was 21–25 ms in four cycles and **64 ms in cycle 4**:
the writer logged full-ring waits of 20, 40, and 61 ms with `rt_prog=0`,
`read_space=65536`, `write_space=0` while the stream was still `PAUSED`. The
old 40 ms threshold would set `rtStalled` there and the next 100 ms health poll
would emit status-0 loss; the patched build waited for the first process
callback, emitted no event, and completed the utterance normally.

The 256/512-frame quantum is not the trigger by itself: once `STREAMING`, the
RT callback runs at the 512-frame graph quantum (~10.7 ms) and consumes
4096 bytes per callback. The failure requires a >40 ms gap in accepted ring
bytes/no RT callback progress — stream activation/link delay (or a suspended
sink resume/link delay, which has the same signature; production log events
land exactly one 100 ms health tick after open: 36.236→36.337, 38.490→38.591).

## Changes

- **RT progress counts consumed audio** (`backend_pipewire.go`,
  `backend_stub.go`, `backend.go`, `fake_handle_test.go`): `process_seq` /
  `rtProgress()` advances only when an active, unpaused render actually reads
  queued ring bytes; idle-discard, priming, paused and empty-ring callbacks do
  not advance it. The writer requires a full ring with no accepted bytes AND
  unchanged `rtProgress()` for the grace window (`defaultStallGrace = 2 s`,
  scaled by `2*periodNs`).
- **Stale latch/race hardening** (`writer.go`, `monitor.go`):
  `rtStalled` is cleared on stream start, write-progress/recovery, ctx cancel,
  Drain exit (including timeout), Cancel, Pause/Resume transitions, device
  loss/resync, and Close/shutdown. `monitor.checkHealth` now requires two
  consecutive health polls with `stalled()==true`, unchanged `rtProgress()`,
  and unchanged non-zero `readSpace()`, followed by a final re-check before
  emitting. A genuinely wedged RT consumer still emits within two polls
  (~200 ms) after the writer grace window; fallback reason is
  `"pipewire RT consumer stalled"`. Real stream ERROR/UNCONNECTED/loop-exit
  detection is unchanged.
- **Drain tail underrun fix** (`backend_pipewire.go`, `backend_stub.go`,
  `backend.go`, `writer.go`): added `setDraining(bool)`; `serveDrain` sets it
  while flushing/polling the final tail and clears it on exit/start/cancel/
  close. The final partial quantum during Drain is intentional
  end-of-utterance padding and no longer increments the underrun counter;
  mid-stream short reads still count underruns.
- **Tests added/updated**:
  - `stall_test.go`: recovery clears latch/no event; cancel, Close and Drain
    exit clear latch/no event; monitor two-poll confirmation, recovery by
    progress/read-space/latch-clear; wedged RT still emits.
  - `backend_stub_test.go`: stub `rtProgress` counts only active consumed
    bytes and draining suppresses empty-tail underrun.
  - `ctest_hooks_real_test.go` (+`ctest_hooks_real.go`): C render progress
    semantics (idle/paused/empty do not advance; active consumed bytes do) and
    draining tail underrun suppression; existing C hooks still pass.
  - `live_real_test.go`: kept its safe non-default-`XDG_RUNTIME_DIR` guard;
    asserts no queued event on a healthy run.
- **All temporary diagnostics removed**: no `VG_PW_DIAG`, `fprintf(stderr)`,
  diagnostic `clock_gettime`, or writer `DIAG` logs remain in shipped paths.
  The only remaining `clock_gettime` calls are the pre-existing non-RT probe
  handshake timeout measurements in `backend_pipewire.go:1014,1018`; nothing in
  the RT callback or diagnostic paths uses them.

## Live-session validation (real PipeWire/WirePlumber default sink)

Final run used the patched uninstrumented binary built with `-tags
pipewire_real`, run as an isolated test daemon via
`scripts/start_test_daemon.sh` with its own socket/pid/libexec under
`/tmp/user/1000/voicego-test/pwlive-030036`, stub engine in silence mode
(`min_duration=450ms`), `output_module="pipewire"`, `client_name=
"voicego-pw-validate"`, `target=""` (real session default sink `PRO X Wireless
Gaming Headset Stereo`), no production config/service touched.

- Five fresh daemon open/close cycles; each client connected immediately when
  the test socket accepted, sent `SET NOTIFICATION all on` + `SPEAK` + 1-byte
  text immediately, waited for `702 END`, then idled 2.7 s before `QUIT`
  (spacing between utterances >2 s).
- Result: **5/5** `sink opened`, **5/5** `sink prewarm complete`, **5/5**
  `701 BEGIN`+`702 END` (ends 0.566–0.572 s), **0** `sink device event`,
  **0** `sink failed`, **0** `pipewire underrun`, **0** temporary-DIAG lines;
  all test-binary staleness guards passed.
- The default sink was kept active by other live clients (Firefox streams
  active) throughout; our own stream was `STREAMING` and RT callbacks ran
  continuously through idle gaps (instrumented run observed no callback gap
  >20 ms across the 2.7 s idle gaps). A real suspended-sink resume was
  therefore not directly triggered on this shared session; the measured
  PAUSED→STREAMING link window reproduced the exact >40 ms full-ring
  no-progress condition without touching the sink or other clients.
- Earlier instrumented run also showed `pipewire underrun count=1` per
  utterance before the drain-tail fix; the final run shows **0**.

## Validation commands / results

- `go test -count=30 -run '^TestStubRTProgressCountsConsumedBytesAndDraining$' ./plugins/output/pipewire` — PASS;
  `go test -race -count=30` same target — PASS. The stub test now pins while
  arming and uses `setDrainBudget(periodFrames)` for exactly one active period
  (then resets `-1` before the draining phase), removing the 1 ms empty-tick
  underrun race.
- `go test -count=1 ./plugins/output/pipewire` — PASS.
- `go test -count=1 -tags pipewire_real ./plugins/output/pipewire` — PASS.
- `go test -count=1 -tags pipewire_real,voicego_ctest -run '^TestC_' ./plugins/output/pipewire` — PASS.
- `go test -race -count=1` for the same three configurations — PASS.
- `make gate` (run with transient `GOCACHE` under `/tmp` and
  `TEST_TMP_ROOT=/tmp/vgcc` because root `/` was 100% full; see below):
  `go build ./...`, full `go test -shuffle=on ./...`, `go vet`, `gofmt`,
  plugin-contract, ctest (3 ran, classic espeak skipped: host lacks
  `libespeak-dev`), real-headless tests (alsa/jack2/pipewire ok),
  clean-tmp/systemd checks all PASS. Gate ended prerequisite-limited
  (`make` Error 3) only for missing host `libespeak-dev` and `librhvoice-dev`;
  `verify-ldd` passed every built binary (voicegod no TTS/no hard libpipewire,
  espeak-ng and piper linkage assertions ok) and reported no violation.
- Environment notes: root filesystem had ~0.4 GB free on a 100 GB disk during
  validation; initial default-cache attempts hit `SIGBUS`/`no space left on
  device` from Go cache/telemetry writes, and a long temporary test root hit
  the AF_UNIX 107-byte limit. Workarounds were `GOTELEMETRY=off`, tmpfs
  `GOCACHE`, and short `TEST_TMP_ROOT=/tmp/vgcc`. A default-cache gate rerun is
  recommended once host disk space is available.

## Residual risks / open questions

- A truly suspended default sink could not be induced without disturbing other
  active live clients; the activation/link-delay root cause is confirmed, but
  WirePlumber resume timing on a fully idle suspended sink was not directly
  measured. The callback-progress + 2 s grace fix is independent of that delay.
- `Open` still returns at `PAUSED`; a first write during the link window now
  waits instead of false-failing. If desired, a future change could wait for
  `STREAMING` in `Open`, trading open latency for earlier first-audio.
- The drain flag suppresses short-read underruns only while `serveDrain` owns
  the tail; a genuine starvation mid-utterance still increments the counter.
- The stall fallback is now delayed by ≤ 2 health polls after grace (~2.2 s
  total) for a silent wedged RT loop; real stream ERROR/UNCONNECTED/loop exit
  still reports at the next 100 ms poll.
