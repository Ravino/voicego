# voicego cgo / native interop audit — 2026-12-19

Scope: cgo and native interop at HEAD `d049868` (`fix(dispatch): cap abandoned sink opens and count them per open`).
Read-only audit. No source files were edited, no daemon was started, no audio device or synthesis was opened, no
heavy build was run. Verification commands were limited to source reads, `dpkg -l`, header/lib presence checks,
and `go list` (which showed build-tag file selection and cgo flags without compiling). `/gate` was therefore not
run; this is a static audit plus host-capability inspection.

Files reviewed: `cmd/voicego-engine-{espeak,espeak-ng,rhvoice,piper}`, `plugins/speech/espeak`,
`plugins/output/{alsa,jack2}`, `pkg/sdk/engine`, `internal/plugin` (no native code found there), `Makefile`, and
the legacy `plugins/speech/espeak` package.

Host capability facts (evidence):
- Present: `/usr/include/alsa/asoundlib.h` (libasound 1.2.14), `/usr/include/jack/jack.h` (libjack-jackd2 1.9.22),
  `/usr/include/samplerate.h` (libsamplerate 0.2.2), `/usr/include/espeak-ng/speak_lib.h` + `espeak-ng-data`
  (espeak-ng 1.52.0), `gcc`, `clang`, `valgrind`.
- Missing: classic `/usr/include/espeak/speak_lib.h` + `espeak-data`, `/usr/include/RHVoice.h` + `/usr/share/RHVoice`,
  `sherpa-onnx-go-linux` source/zip in the module cache, `/tmp/sherpapiper` model bundle.
- `go list` confirms default (`CGO_ENABLED=0`) builds resolve with no Cgo files; real tags select
  `backend_real.go` + `callback.c`/`ringbuffer.c` and LDFLAGS `-lespeak`, `-lespeak-ng`, `-lRHVoice`; ALSA/JACK use
  `pkg-config` (`alsa_real`, `jack_real`). `go list -tags piper_real` attempted a download of
  `github.com/k2-fsa/sherpa-onnx-go-linux` (not cached).

Severity: CRITICAL/HIGH/MEDIUM/LOW. Effort: S <= 1/2 day, M = 1-2 days, L > 2 days.

---

## 1. Executive summary

The cgo boundary is structurally clean in two important ways: all C callbacks are pure C (no `//export` trampoline
in this repository, no `runtime/cgo.Handle` usage, no Go pointer retained by C), and the `verify-ldd` intent of
per-process symbol isolation is sound. C heap allocation/free pairing and CString lifetimes are consistent; I found
no cgo pointer-rule violations or C-memory leaks in reviewed code.

The real risks are contract and lifetime bugs at the C boundary:

1. **espeak/espeak-ng callbacks misclassify a zero-sample block as end-of-synthesis**, contradicting the
   installed libespeak-ng contract. This can truncate audio and then wedge the serializer (HIGH).
2. **ALSA `drain()` calls `snd_pcm_drain`/`snd_pcm_drop` concurrently from two goroutines on one handle**, and the
   drain goroutine is not the pinned writer thread; this is undefined behavior in libasound and can hang close or
   cancel (HIGH).
3. **JACK writer `stop()` closes `cmdCh` concurrently with `submit()`**, allowing send-on-closed-channel panic
   (HIGH; reviewer logged DISP-6 at MEDIUM for reachability).
4. **Both resamplers ignore `input_frames_used`**, so a constrained output buffer (notably input rate < 16 kHz)
   silently drops input samples (MEDIUM; AUD-2 confirmed).
5. **Thread-affinity/TLS discipline is inconsistent** in the classic espeak, RHVoice and piper backends; only
   espeak-ng uses the long-lived `CGoExecutor` pattern. This is a correctness risk for TLS-backed C libraries
   (MEDIUM).
6. **`make verify-ldd` never fails on a violation** and is not part of `gate`; real-tag tests are never run by
   `gate` (MEDIUM).

---

## 2. Findings

### CGT-1 | HIGH | S — espeak/espeak-ng callback treats `numsamples == 0` as end-of-synthesis
- `cmd/voicego-engine-espeak/callback.c:59-63`
- `cmd/voicego-engine-espeak-ng/callback.c:56-60`
- Same pattern in the legacy `plugins/speech/espeak/callback.c:64-68`.
- Contract: `/usr/include/espeak-ng/speak_lib.h:233-235` states `wav == NULL` indicates synthesis completion, and
  "`numsamples` may sometimes be zero (which does NOT indicate end of synthesis)".
- Failure scenario: espeak-ng delivers a non-NULL `wav` with `numsamples == 0` (event-only block). The callback sets
  `ctx->eos = 1` and returns before copying marks. The consumer sees `eos && empty` and returns cleanly; its
  serializer is still inside `espeak_ng_Synthesize` (synchronous executor) or `espeak_Synchronize` (classic). The
  callback for the next block parks in `voicego_rb_write_blocking` with no consumer; `cancelled` is not set on the
  normal path, so `synchronize()` never returns. Result: truncation plus a wedged engine until supervisor respawn.
  Marks in the zero-sample event block are also dropped.
- Fix: set `eos` only when `wav == NULL`. If `wav != NULL && numsamples <= 0`, walk/emit marks and return 0. Do the
  same in all five callback copies (including the legacy package).
- Also handle `events == NULL`: current code checks `events == NULL` first (`:37`/`:28`) and dereferences
  `events[0].user_data`; with only `user_data` as the context channel there is no fallback if the library passes
  NULL events on completion. Verify on a real lib build; at minimum document the assumption and test it.

### CGT-2 | HIGH | M — ALSA drain runs `snd_pcm_drain` off-thread and races it with `snd_pcm_drop`
- `plugins/output/alsa/backend_alsa.go:473-515` (drain), `:492-494` (helper goroutine), `:507` and `:511`
  (concurrent `snd_pcm_drop`), `:638` (close calls drain).
- Confirms reviewer AUD-1. `pcmHandle` contract (`plugins/output/alsa/backend.go` header) and `backend_alsa.go:625-630`
  both state all `snd_pcm_*` calls for a handle must run on the writer's pinned OS thread. `drain()` starts a new
  goroutine (unpinned) calling `C.snd_pcm_drain(b.pcm)`, flips non-block mode from one thread while the drain
  goroutine uses the handle, and on timeout/cancel calls `C.snd_pcm_drop(b.pcm)` from the writer thread while the
  goroutine is still inside `snd_pcm_drain`.
- Failure scenario: client STOP during Drain, or the 3 s deadline in `serveDrain` / 500 ms `closeDrainTimeout`
  fires while a slow device is draining. libasound handle state is mutated concurrently with no synchronization;
  undefined behavior ranges from corrupted PCM state to crash, and if `snd_pcm_drop` does not actually unblock the
  blocked `snd_pcm_drain` in a plug/dmix chain, `<-drainResult` hangs forever (writer goroutine and `Close` stuck).
- Fix: keep all libasound calls on the pinned writer thread. Flip to non-blocking (or use a bounded state-machine
  loop): call `snd_pcm_drain` non-blocking or drive `snd_pcm_wait` + `snd_pcm_state` until `SND_PCM_STATE_SETUP`,
  with the deadline checked between waits and `snd_pcm_drop` issueied on the same thread. Remove the helper goroutine.
- Add a test asserting the call-thread invariant for every libasound entry point (instrument `pcmHandle` or inspect
  tid in a wrapper).

### CGT-3 | MEDIUM (HIGH for rates < 16 kHz) | M — resamplers ignore `data.input_frames_used`
- ALSA: `plugins/output/alsa/src_real.go:155-183` (`src_process` at `:168`, only `output_frames_gen` read at `:172`)
- JACK: `plugins/output/jack2/backend_jack.go:552-613` (`src_process` at `:596`, only `output_frames_gen` read at
  `:600`)
- Confirms reviewer AUD-2. Output buffers are sized using `minSupportedInputRate = 16000`
  (`plugins/output/alsa/src.go:76-81`, `plugins/output/alsa/src_real.go:69-74`,
  `plugins/output/jack2/src.go:64-74`, `plugins/output/jack2/backend_jack.go:516`). `setInputRate` accepts any
  positive input rate (`alsa/src_real.go:103-108`, `jack2/backend_jack.go:545-550`); there is no lower-bound check.
- Failure scenario: an utterance arrives at 8 kHz / 11.025 kHz (configurable engine/rate or future engine), or any
  run where the output buffer fills. `src_process` consumes only `input_frames_used < input_frames` and generates
  `output_frames_gen == output_frames`. The code returns the generated output and never re-feeds the remainder or
  errors, so the tail of the chunk is silently discarded (chopped syllables). In JACK the writer also computes its
  own `monoOut` size from `min(engineRate, 16000)` (`writer.go:229-239`) while `newSRCResampler` sizes C output at
  16000; rates below 16 kHz can additionally make the two capacities disagree. On ALSA the `inSamples > inCap`
  guard never catches this case because `inCap` is frames*channels, not rate-dependent.
- Fix: loop on `src_process` honouring `input_frames_used` with a bounded number of iterations and an output-buffer
  slice; size buffers for the true minimum accepted input rate (or reject inputRate < floor at `setInputRate` and
  in `APIPlugin.Write`). Add unit tests for rates below/at 16 kHz, exact buffer boundary, and EOF flush.

### CGT-4 | MEDIUM | M — classic espeak runs libespeak calls across many OS threads (no CGoExecutor)
- `cmd/voicego-engine-espeak/backend_real.go:143-165` (`espeak_Initialize` on init goroutine),
  `:274-325` (`setVoice`/`SetParameter` on serializer thread), `:410-419` (a new `LockOSThread` goroutine per
  synth calls `espeak_Synth`), `:424-469` (`espeak_Synchronize` on the serializer thread), `:472-490`
  (`espeak_Cancel` from watchdog/consumer goroutines), `:176-185` (`espeak_Terminate` on shutdown caller).
- The espeak-ng sibling explicitly documents that libespeak-ng 1.52 has OS-thread TLS and fixes it with the
  long-lived `CGoExecutor` (`cmd/voicego-engine-espeak-ng/backend_real.go:129-134`), and the SDK comment says
  classic libespeak 1.48 "probably" has the same property (`pkg/sdk/engine/cgo_executor.go:13-15`). Classic espeak
  currently behaves as if it were thread-agnostic, and a new goroutine per utterance is not a stable thread.
- Failure scenario: if classic libespeak keeps voice/parameter/synth state in TLS, state loaded by `setVoice` on
  the serializer thread is not visible to `espeak_Synth` on a fresh worker thread (or `espeak_Synchronize` /
  `espeak_Terminate` act on different TLS), producing wrong-voice/silent synthesis or state corruption. Additionally
  `cancel()` can be entered concurrently from the Cancel RPC goroutine (holding `cancelMu`) and from
  `Synthesize`'s consume-error path (`cmd/voicego-engine-espeak/engine.go:352-356`, no `cancelMu`), resulting in
  two concurrent `C.espeak_Cancel()` calls while the worker may be inside synth/synchronize.
- Fix: move classic espeak onto the same long-lived `CGoExecutor` as espeak-ng, including init/terminate, voice and
  parameter setters, synth, and synchronize; route cancel through a thread-safe flag and only call
  `espeak_Cancel` on the executor thread (or serialize it with the synth). Verify against classic 1.48 on the
  owner's host; this class of bug is exactly what the espeak-ng `engine_threadfix_test.go` was written for.

### CGT-5 | MEDIUM | S — classic callback cancellation returns 1 without setting `eos`
- `cmd/voicego-engine-espeak/callback.c:55-57`, `:76-78`, `:87-89`.
- On `cancelled` the callback returns 1 (abort synthesis) without setting `ctx->eos`. The real `espeak_Synthesize`
  may end without a final `wav == NULL` callback. The consumer loop in `cmd/voicego-engine-espeak/engine.go:410`
  exits only on `h.eos() && h.empty()` or ctx cancellation. If `Cancel` fires through the RPC path while the
  stream ctx is not yet cancelled (the SDK relies on the host to cancel the stream ctx, `pkg/sdk/engine/adapt.go:99`
  and `internal/plugin/client.go:68-75`), the consumer polls forever; the serializer waits on `consumerDone` at
  `serveCmd:683` and the engine deadlocks.
- Fix: set `ctx->eos = 1` before every `return 1` abort path (matching espeak-ng's sidecar branch at
  `cmd/voicego-engine-espeak-ng/callback.c:51-53`). Add a test where `Cancel` is called with a live Synthesize ctx
  and assert consumer/serializer both exit.

### CGT-6 | MEDIUM | S — espeak-ng submit-error path claims EOS but only sets cancel
- `cmd/voicego-engine-espeak-ng/backend_real.go:665-672` comment says "Mark eos so a parked consumer wakes", but
  the code calls `C.voicego_rb_set_cancelled(ctx)` only; `eos` remains 0. Consumer exit condition is
  `h.eos() && h.empty()` at `engine.go:510`; it has no cancelled/status check.
- Failure scenario: `b.exec.Submit` returns `ErrExecutorStopped` (e.g. Shutdown's `terminate()` stopped the executor
  while a synth was in flight, or Start failed). `synchronize()` returns an error, `serveCmd` disarms cancel and
  blocks on `<-cmd.consumerDone`; the consumer, with a still-live ctx, polls `time.After(1ms)` forever because eos
  is never set. Shutdown or session teardown hangs until the host kills the plugin.
- Fix: expose a `voicego_rb_set_eos` C helper (as RHVoice has `voicego_rh_set_eos`) and call it on this error path;
  alternatively make `consume` also exit on a backend-error/status flag. Also check the same pattern for any future
  early-return path.

### CGT-7 | MEDIUM | S — classifies every classic espeak internal error as `ErrVoiceNotFound`
- `cmd/voicego-engine-espeak/backend_real.go:332-341`, called from `synchronize()` at `:432-433`.
- `mapEspeakError` maps `EE_INTERNAL_ERROR` (-1) unconditionally to `ErrVoiceNotFound`, even for
  `espeak_Synth` and `espeak_Synchronize` failures (the comment itself says "otherwise wraps ErrEspeakSynth").
- Failure scenario: a genuine synthesis/engine failure is reported as "voice not found", steering the host's
  catalog fallback and client error mapping incorrectly and hiding the real C error code.
- Fix: pass the operation class (voice-set vs synth/other) to `mapEspeakError`, or only map to
  `ErrVoiceNotFound` when `op` is a voice-set operation; preserve `ErrEspeakSynth` otherwise. Note classic's
  `EE_BUFFER_FULL` (1) also flows to `ErrEspeakSynth`, which is appropriate.

### CGT-8 | MEDIUM | S — JACK auto-connect uses requested client name, not actual libjack name
- `plugins/output/jack2/backend_jack.go:166-169` (`voicego_jack_client_open` always passes only
  `JackNoStartServer`; no `JackUseExactName`), `:372-382` (`connectPort` builds `localClient + ":" + localPort` from
  `cfg.ClientName`), config comment `plugins/output/jack2/config.go:15-17` claims fallback suffix handling.
- Failure scenario: another client named `voicego` already exists (e.g. a stale/parallel test or second instance).
  libjack renames the new client (`voicego-01` or similar) and still returns a valid client; `connectPort` then calls
  `jack_connect("voicego:out_1", "system:playback_1")`, which fails with WARN. Open succeeds, playback is silent
  until manual wiring, violating the documented behaviour.
- Fix: in `connectPort`, query `jack_get_client_name(client)` (C-string, do not free) and use that as the source
  prefix. Alternatively pass `JackUseExactName` first, handle `JackNameNotUnique`, and use the actual name from
  `jack_get_client_name`. Update the config comment to match.

### CGT-9 | MEDIUM | S — JACK `serveDrain` keeps the RT gate active during the trailing wait
- `plugins/output/jack2/writer.go:574-644`; deferred `setActive(false)` at `:586-589` runs after
  `trailingPeriodWait()` at `:634-643`.
- Failure scenario: after `readSpace()` reaches 0 (the RT thread consumed the last bytes), the writer waits ~2 JACK
  periods with `active == 1`. The process callback (`backend_jack.go:127-135`) sees a short read on each of those
  empty periods and increments the underrun counter (once per period, ~2 per utterance). The monitor
  (`monitor.go:67-71`) then logs a WARN "jack underrun" during normal speech completion, and the underrun metric
  becomes useless for real glitch detection.
- Fix: call `setActive(false)` immediately when the ring-empty barrier succeeds (and in the timeout/cancel paths),
  then perform the trailing-period wait with the gate off. Keep the `streaming=false` defer. Add a test asserting
  underruns stay 0 across a clean utterance with a simulated RT consumer.
- Related: `Snapshot()` (`writer.go:532-539`, exposed via `apisink.go:176-190`) reads `streaming`, `bytesIn`,
  `nanScrubbed` without synchronization while the writer mutates them (reviewer AUD-3 confirmed). This is a Go
  data race and will fire under `-race` if the probe runs with the writer; use atomics or a mutex/atomic snapshot.

### CGT-10 | HIGH (reviewer DISP-6 MEDIUM) | S — JACK writer `stop()` closes `cmdCh` while `submit()` may send
- `plugins/output/jack2/writer.go:868-877` (`closed.Store(true); close(w.cmdCh)`), `:882-901` (`submit`:
  `closed.Load()` then `select { case w.cmdCh <- cmd ... }`).
- Failure scenario: a caller passes the `closed.Load()` check, `stop()` closes `cmdCh`, then the caller sends on the
  closed channel -> panic "send on closed channel". This is a Go-side panic not contained by `safego.Recover` in the
  dispatcher if it happens in the sink caller; it can crash `voicegod` (JACK is linked into the daemon). Prompted by
  concurrent Close/Write or multiple triples sharing one cached sink.
- Fix: do not close `cmdCh`. Signal shutdown with a dedicated `done`/`quit` channel (as ALSA uses `shutdownCh`),
  keep `closed` as an atomic fast-path and re-check under a small mutex before send/select, or serialize
  submit/stop with a `RWMutex` (Submit holds RLock around the select+send, Stop takes Lock before closing a quit
  channel and waiting for the writer). Ensure queued commands receive `ErrSinkClosed` as the writer drains.

### CGT-11 | LOW | S — JACK RT callback stack scratch, 4096-frame cap, and misleading comment
- `plugins/output/jack2/backend_jack.go:102-141`: `float scratch[2 * 4096]` is 32 KiB of stack (the comment says
  "1024 stereo float32 frames = 8 KiB", reviewer AUD-5); frames > 4096 hit the defensive branch at `:109-119`
  which silences the output and counts an underrun every period.
- Failure scenario: JACK configured with `-p 8192` (or any period > 4096) opens successfully, reports
  `PeriodFrames=8192`, then every RT callback emits silence and increments underruns; audio is completely lost with
  only a WARN counter. 32 KiB on the JACK RT thread stack is also unnecessarily large and not aligned to the
  period.
- Fix: either reject `period > 4096` at Open with a clear error, or allocate a permanent scratch buffer of
  `jack_get_buffer_size(client) * 2 * sizeof(float)` in the C context at Open (C heap, mlocked like the ringbuffer)
  and use it in the callback (no allocation in RT). Correct the comment. Also verify `jack_ringbuffer_create` size
  handling (`:288-307`; reviewer AUD-4): `ringSize` is not rounded to power of two, and libjack's implementation
  should be checked/asserted (or round up explicitly to avoid relying on internal masking behaviour).

### CGT-12 | LOW | S — ALSA `writeFrames` can return `(0, nil)`, causing a writer busy loop
- `plugins/output/alsa/backend_alsa.go:354-360` (`if rc >= 0 { return int(rc), nil }`),
  `plugins/output/alsa/writer.go:560-566` (loop subtracts 0 and calls writei again).
- Failure scenario: a libasound/plugin path returns 0 frames with a positive frame request (e.g. a custom plug
  behaviour or state transition). `serveWrite` spins at 100% CPU without waiting or surfacing an error.
- Fix: if `rc == 0` return `errAgain` (or a dedicated no-progress error after a bounded count) so the writer calls
  `waitWritable`; never treat a zero write with remaining frames as success.

### CGT-13 | LOW | S — ALSA open retry classifies errors by `snd_strerror` text
- `plugins/output/alsa/backend_alsa.go:183-201` (`isRetryableOpenError` searches "Device or resource busy" and
  "File descriptor in bad state").
- Failure scenario: locale/translation or future libasound message change causes EBUSY/EBADFD retries to be
  skipped (or unrelated errors matched); retry behavior is behaviourally untested by errno.
- Fix: have `tryOpen` return the raw negative errno (or a typed error) and compare `syscall.EBUSY`/`syscall.EBADFD`
  numerically; use `snd_strerror` only for the human message.

### CGT-14 | LOW | M — JACK writer stream state after ctx-cancelled Write or Cancel
- `plugins/output/jack2/writer.go:474-479` and `:500-517`: `pushToRing` returning `ctx.Err()` leaves `streaming ==
  true`, `active == 1`, and a partially pushed chunk. A subsequent Write takes the "same stream" path, skips SRC
  reset/re-arm, and writes after a truncated prefix.
- `writer.go:829-846`: `serveCancel`'s `ctx.Done()` branch returns early with residual bytes still in the ring.
  The next stream sets `active=1` and pre-fills silence without waiting for the RT reader to observe `active==0`,
  recreating the stale-residual "hrip" path the cancel barrier was designed to fix.
- Fix: on `pushToRing` ctx failure, perform the same teardown as cancel (drop/abandon, `setActive(false)`, reset
  resampler, clear streaming) before returning; in the cancel ctx-done branch, either keep a bounded wait for
  read space to drain or make the next stream start wait for the RT discard handshake/clears the ring read side
  safely. Also note `pushToRing`/`serveDrain` allocate a `time.After` timer on every loop iteration; a reusable
  timer is a cheap GC improvement (writer side, not RT).

### CGT-15 | MEDIUM | M — piper sherpa calls cross goroutines; shutdown timeout can free an in-use C handle
- `cmd/voicego-engine-piper/engine.go:242` (`preloadVoices()` on the init goroutine), `:265-297` (calls
  `backend.open` -> `sherpa.NewOfflineTts` on init goroutine), `:560-588` (serializer is `LockOSThread` and does
  lazy `open`/`generate`), `:534-551` (`Shutdown` waits up to `shutdownWait = 5s` then calls `closeAllLocked()` on
  the caller goroutine), `cmd/voicego-engine-piper/backend_real.go:111-122` (`close` calls
  `sherpa.DeleteOfflineTts`), `:134-157` (`generate` copies `h.tts` under `h.mu`, unlocks, then calls
  `GenerateWithCallback`).
- Failure scenario 1: if sherpa-onnx/onnxruntime keeps per-thread state (the SDK comment explicitly says "unknown"),
  a preloaded handle is created on the init thread, used by the serializer pinned thread, and deleted on the
  Shutdown caller thread. This violates the same TLS discipline that forced the espeak-ng `CGoExecutor`.
- Failure scenario 2: `Shutdown`'s 5 s deadline expires while the serializer is inside a long cold-load/generate;
  `closeAllLocked()` calls `DeleteOfflineTts` concurrently with `GenerateWithCallback` on the same native object
  (`h.mu` is not held during generate, and `close` cannot prevent the generated callback from using freed state).
  This is a use-after-free/crash in the plugin.
- Fix: route all `OfflineTts` operations (open, generate, delete) through one long-lived pinned executor/thread; on
  Shutdown, do not delete handles still owned by a live serializer after a timeout (leak them until process exit
  rather than free under an in-flight C call), or wait/join the serializer regardless and rely on the supervisor's
  hard kill for a wedged plugin. Also note `GenerateWithCallback` builds and returns the entire `GeneratedAudio`
  even though this backend discards it (`backend_real.go:149-155`): verify the binding's allocation/lifetime and
  consider a streaming-only API to avoid a second full-utterance copy (performance/memory risk, not memory safety).

### CGT-16 | LOW/MEDIUM | M — RHVoice thread affinity and C-string lifetime assumptions
- `cmd/voicego-engine-rhvoice/backend_real.go:111-124` (`RHVoice_new_tts_engine` on init goroutine),
  `:252-269` (each synth spawns a fresh `LockOSThread` goroutine calling `RHVoice_speak`), `:126-135`
  (`RHVoice_delete_tts_engine` on Shutdown goroutine), `:295-307` (cancel sets a C flag from any goroutine).
- Failure scenario: the comment claims "we keep its calls on stable threads", but every synth gets a newly spawned
  goroutine; Go may bind it to a different OS thread. If librhvoice keeps any TLS/thread-affine state, synthesis
  drifts/corrupts. `cgo_executor.go:15` explicitly marks librhvoice as "suspected" TLS user.
- `backend_real.go:111-117`: `cpath := C.CString(dataPath); defer C.free(...)` frees the path right after
  `RHVoice_new_tts_engine`. If RHVoice retains `params.data_path` instead of copying it, subsequent synthesis
  reads freed memory. Verify against the RHVoice header/source; keep the CString alive until `terminate` if there is
  any doubt (cheap, one allocation per engine).
- Fix: use `CGoExecutor` for engine create/delete and all synth calls (or pin one worker thread for the engine's
  lifetime), as with espeak-ng. Also verify `voicego_rhvoice_play_speech` return semantics (0 stops, 1 continues)
  and `set_sample_rate` return (1 on success) against the installed RHVoice API; these are only documented in code
  comments today.

### CGT-17 | LOW | M — latent C-lifetime hazard in backend `cancel()` (depends on engine-level locking)
- `cmd/voicego-engine-espeak-ng/backend_real.go:704-710`, `cmd/voicego-engine-espeak/backend_real.go:480-488`,
  `cmd/voicego-engine-rhvoice/backend_real.go:300-306`: each reads `b.active` under `b.mu`, unlocks, then calls a C
  setter with `h.ctx`. `release()` (`espeak-ng:713-744`, classic `:492-520`, rhvoice `:309-338`) clears `active`,
  joins `synthDone`, then `C.free`s `ctx`/`buf` with no lock.
- Failure scenario: today the engine layer happens to serialize these with `cancelMu` (`engine.go` Cancel holds it
  across `backend.cancel`, and `serveCmd` disarms under it before `release`) or by closing `consumerDone` after the
  cancel. Any direct backend use, a future refactor, or a path that calls `backend.cancel()` without that guard
  produces a use-after-free on `h.ctx` (ASan would catch it). The legacy `plugins/speech/espeak` watchdog/serializer
  split has weaker guarantees (though the package is unused — see CGT-18).
- Fix: make the C context lifetime self-contained in the backend: e.g. keep `ctx` alive until `terminate` (one
  small per-utterance allocation retained; or pool them), use a refcount/`sync.WaitGroup` around `cancel` vs
  `release`, or hold `b.mu` while setting the flag and defer `free` until all cancel callers have exited. Document
  the engine guard explicitly if it is load-bearing.

### CGT-18 | LOW | S — legacy `plugins/speech/espeak` is dead code with diverged native shims
- No Go file imports `voicego/plugins/speech/espeak` (only `plugins/speech/null` is imported by a config test);
  the shipped binary is `cmd/voicego-engine-espeak`.
- It duplicates `callback.c`/`ringbuffer.c`/`ringbuffer.h` with different behavior (synchronous `espeak_Synth` path,
  no named-mark filter, different error mapping, no `cancel_sidecar`; see `plugins/speech/espeak/backend_espeak.go`,
  `callback.c`). It is also the only place with direct C-level ringbuffer tests
  (`plugins/speech/espeak/ringbuffer_real_test.go`, `ringbuffer_testhooks.go`).
- Risk: future fixes applied to one copy miss the other; `go test -tags espeak_real ./...` compiles/tests the legacy
  package too, requiring classic espeak-dev. Its `ringbuffer_testhooks.go` is a test-only file in production builds
  under `espeak_real`.
- Fix: delete the package or clearly archive it, and move the ringbuffer C tests to the production `cmd` packages
  (add a small `ringbuffer_testhooks.go` there under the real tags). Then keep one shared C ringbuffer source if
  feasible.

### CGT-19 | LOW | M — `pkg/sdk/engine` `CGoExecutor` lifecycle/panic gaps
- `pkg/sdk/engine/cgo_executor.go:81-147`: worker goroutine has no `recover`; a panic inside `item.fn()` crashes
  the plugin process (the caller's `SubmitValue` never receives a result; `resultCh` send is skipped). The doc
  comment at `:30-31` says "Stop closes the work channel", while the implementation closes `stopping` and leaves
  `work` open (`:149-177,224-230`); update the contract or code.
- `Stop()` blocks on `<-done` with no timeout (`:169`); if the pinned C call wedges (the documented espeak-ng/
  classic-libespeak hazard), `Shutdown` blocks without deadline (supervisor kill is the only escape). Reviewer
  ENG-3 noted this.
- Fix: wrap `item.fn()` with a recover that publishes an error on `resultCh`; add a bounded Stop or accept that the
  supervisor kills the process (document it); verify `SubmitValue` returns on stop race without leaking `resultCh`.

### CGT-20 | LOW | M — shared sink concurrency has native consequences (reviewer top finding)
- `plugins/output/alsa/apisink.go:40-42,110-145` and `plugins/output/jack2/apisink.go:41-49,114-160` hold
  `armedRate`/`streamOpen` without locks; both writers serialize individual commands through `cmdCh`, but two
  triples sharing one cached sink interleave their logical streams: ALSA `cmdKindSetRate` resets the resampler
  mid-utterance and `serveCancel` drops the other stream's hardware buffer; JACK's `setActive`/prefill/reset and
  `serveCancel` act on the other utterance's ring. Reviewer already reported the architectural cache issue; from
  the native side the extra hazards are data races on the adapter fields and cross-utterance reset/drop of C state.
- Fix as reviewer recommends (gate or per-stream handle); at minimum guard `APIPlugin` fields with a mutex and
  reject/serialize concurrent streams in the native writer contract.

### CGT-21 | MEDIUM | S — `verify-ldd` cannot fail and is not part of `gate`
- `Makefile:68-79` (`gate` runs build/test/vet/fmt-check + real-tag compiles only), `Makefile:195-216`
  (`verify-ldd`).
- Every check is `@echo ...; ldd ... | grep ... || echo "none (GOOD)"`; the recipe's exit status is the last
  `echo`/`grep` status, and `|| echo` converts a missing (bad) link into success too. A regression where `voicegod`
  links `libespeak` or a plugin links the wrong espeak library prints a line but `make verify-ldd` exits 0.
- `verify-ldd` builds `voicegod` with `REAL_TAGS` (including TTS tags) rather than `VOICEGOD_TAGS`; harmless today but
  it does not test the exact `voicegod-real` build used for install. It checks the classic plugin for absence of
  `espeak-ng`, but not the espeak-ng plugin for absence of classic `libespeak.so` (the `grep -i espeak` line alone
  would match both); it also does not check that engine plugins are free of audio-sink libs or that voicegod is free
  of `libRHVoice`/sherpa/onnx with a failing exit code.
- Fix: write explicit assertions (e.g. `! ldd ... | grep -qi ...` or a small shell function that `exit 1` on any
  mismatch), check exact `libespeak.so` vs `libespeak-ng.so`, run the invariant on `voicegod-real` plus each
  plugin, and add `verify-ldd` to `gate`/CI. Consider `readelf -d`/`nm -D` to verify no undefined TTS symbols in
  `voicegod`.

### CGT-22 | LOW | S — `go.mod` keeps the piper indirect dependency in the stub module graph
- `go.mod:18` lists `github.com/k2-fsa/sherpa-onnx-go-linux v1.13.2 // indirect`; `go.sum` has only that module's
  entries. Default `go list ./...` with the module cache lacking its source succeeded (the default build does not
  import it), so the stub build is not blocked. However `go list -tags piper_real` attempted to download it, and
  `go mod download`/`go mod tidy`/the `gate` real-piper compile require network or a pre-populated cache; a
  hermetic offline gate needs the module cached/vendored.
- Fix: document the piper module cache requirement for real builds; optionally isolate the `piper_real` dependency
  via a separate module/tool or vendor the module for CI. Ensure the stub build path never imports it (verified by
  `go list`, not by a full build in this read-only audit).

---

## 3. cgo correctness checklist (what is clean)

- **Pointer rules:** all Go pointers passed to C are direct, synchronous call arguments (e.g. `&data[0]` to
  `snd_pcm_writei`, `&dst[0]` to `voicego_rb_read`, `&inMono[0]` to `src_short_to_float_array`, `&cm` to
  `voicego_*_pop_mark`, `&filter` C struct with only a C-string field). No Go pointer is stored in C memory or
  retained across a call; C callback contexts and SRC buffers are C-allocated. No `//export` functions and no
  `runtime/cgo.Handle` usage in this repository. Legacy test hooks also allocate C memory correctly.
- **C memory pairing:** `C.malloc`/`C.calloc`/`C.CString` have matching frees on both success and every error path
  checked (espeak backends, RHVoice, ALSA `hw_params`, JACK ringbuffer/ctx/silence/SRC, `snd_pcm_open` failure
  paths). `closeOnce`/`sync.Once` guards are present on close/delete paths.
- **Integer types/layout:** uses cgo-generated struct types and `unsafe.Sizeof(C.struct{})`; pointer-array stride
  uses `unsafe.Sizeof(uintptr(0))`; no hand-written struct layout/sizeof assumptions. `size_t`/`int` casts are
  bounded by chunk/ring sizes; note `int` truncation from `snd_pcm_uframes_t` is practically safe on configured
  buffer sizes but could be explicitly checked.
- **errno:** libasound/list errors are checked via negative return codes and `snd_strerror` / typed mappings;
  `C.GoString` handles NULL safely (runtime `findnull` checks nil, verified in Go 1.24.4 source). Sequential
  `snd_strerror` uses are copied immediately.
- **C SPSC ringbuffers:** head/tail use release/acquire pairings correctly for producer/consumer; mark queue is
  bounded SPSC with release/acquire; `dropped` is relaxed diagnostic atomic; `cancelled`/`eos` are release/acquire.
  Producer wait uses `sched_yield`/`nanosleep` with no locks/allocation/Go runtime entry. The RT JACK callback is
  pure C and uses only `jack_ringbuffer_*`, atomics and `memset` (real-time safe). JACK avoids `Pinner` by using
  C buffers for `SRC_DATA`.
- **Legacy/dead code exception:** `plugins/speech/espeak` inlines its own copy and has weaker C-level test
  coverage; see CGT-18.

---

## 4. Native testing gaps and feasibility on this host

Existing state:
- Real-tag tests are opt-in and are **not run by `make test` or `make gate`**: `gate` only runs `go build` with real
  tags (`Makefile:73-79`). `go test -tags ...` is never invoked. `make race` runs default stub packages only.
- Real-tag test files replace the stub unit tests (`*_test.go` with `!real` tags), so under real tags most pure
  writer/resampler tests disappear. `plugins/output/alsa` real tests only open a device when
  `VOICEGO_ALSA_REAL_DEVICE` is set (`live_real_test.go:19-24`); `plugins/output/jack2` real tests only open a
  client when `VOICEGO_JACK_REAL=1` (`jack2_real_test.go:28-32`). Neither has a headless real-lib unit test.
- Engine real tests: `cmd/voicego-engine-espeak-ng/backend_real_test.go` synthesizes to an in-memory `timingSink`
  (no audio device); `cmd/voicego-engine-espeak/backend_real_test.go` does the same but requires classic libespeak;
  `cmd/voicego-engine-rhvoice/backend_real_test.go` requires RHVoice headers/voices; `cmd/voicego-engine-piper`
  requires sherpa module + `/tmp/sherpapiper`.
- Production C ringbuffers in `cmd/voicego-engine-{espeak,espeak-ng,rhvoice}` have **no direct C-level tests**; the
  only direct C ringbuffer tests are in the unused legacy package (`plugins/speech/espeak/ringbuffer_real_test.go`).
- No ASan/valgrind/TSan runs are configured anywhere.

What can run headlessly here:
- **espeak-ng real tests are feasible on this host** (header + lib + data present; test uses in-memory sink and a
  fixed data path that exists): `go test -tags espeak_ng_real ./cmd/voicego-engine-espeak-ng`. Not run in this
  read-only audit, but no audio device is opened by these tests. Caveat: the shared engine is process-global and
  one-shot (`realEngOnce`), so tests cannot run in parallel across packages/processes.
- **ALSA/JACK real code compiles** on this host (`pkg-config` all OK). Real libasound can be exercised without
  hardware by opening ALSA's `null` PCM plugin in a test (open/hw_params/writei/drain/prepare/recover), still without
  touching the live audio stack; this would validate the C shim and the drain thread-affinity invariant. JACK2 has
  a `dummy` backend, but running it requires starting a JACK server; keep that under `/live-test` isolation, not in
  the read-only audit. Pure resampler tests against real libsamplerate (`src_real.go`) need no device and should be
  added.
- **Classic espeak / RHVoice / piper real builds are not feasible on this host** without installing
  libespeak-dev/rhvoice-dev or downloading the sherpa-onnx module and model bundle. They remain owner-box/manual
  coverage; document prerequisites and avoid silently skipping in CI where they are expected.
- **Sanitizers/valgrind:** Go 1.24 supports `-asan`, `-race`, `-msan`; `clang` and `valgrind` are installed.
  `go test -race` with cgo detects Go-heap races but does **not** instrument C memory accesses or the C ringbuffer
  atomics, so it cannot validate the C shim races. `go test -asan -tags espeak_ng_real ./cmd/...` is the practical
  way to instrument the C shim and detect `C.malloc`/`C.free` UAF/overflow (use `ASAN_OPTIONS=detect_leaks=0` if
  uninstrumented libespeak-ng globals appear as leaks); a standalone small C harness compiled with
  `-fsanitize=address,undefined` or valgrind memcheck is also feasible for ringbuffer/callback shims. TSan is not
  directly supported through Go's cgo build; use a C harness or valgrind helgrind for the C shim only. A `-race`
  test of `CGoExecutor` exists (`pkg/sdk/engine/cgo_executor_test.go`) and is good coverage for pinned-thread
  behavior, but it is pure Go.

Missing tests to add (priority order):
1. Callback contract tests (C harness or Go callbacks): `wav==NULL` with events; `wav!=NULL, numsamples==0` with
   marks; `events==NULL`; cancel-return path sets `eos`; marks queue wrap/overflow; ringbuffer backpressure/cancel
   in the production `cmd` packages (port the legacy `ringbuffer_real_test.go`).
2. Resampler tests at boundary rates (8/11.025/16/22.05/24 kHz, large chunks, EOF flush, output cap); assert all
   input frames consumed via `input_frames_used`; compare real SRC vs stub maybe.
3. Real ALSA tests using the ALSA `null` device: configureHW geometry (may snap), writei/EAGAIN/XRUN recovery
   mapping, drain deadline/cancel and assert all `snd_pcm_*` calls occur on the writer thread; test `drain` timeout
   does not hang close.
4. Real JACK tests: start a dummy jackd only under `/live-test`; test process callback deinterleave/silence/discard
   with synthetic periods, underrun counter at tail (CGT-9), period > 4096, client-name fallback/connectPort,
   stop-vs-submit race under `-race` using a fake handle/writer (also run the writer race test in real tag if
   feasible).
5. Engine real-tag headless tests in `gate` for espeak-ng on hosts with `libespeak-ng-dev` (and explicit skip/
   prerequisite reporting for classic/RHVoice/piper).
6. Linkage test: make `verify-ldd` fail on injected wrong links; add a test/script step to `gate` that checks
   `voicegod` has no TTS NEEDED entries and each plugin only its own.

---

## 5. Build tags, symbols, and modern cgo notes (2026)

- **Build tags:** default (`CGO_ENABLED=0`) resolves cleanly for all packages; the `cgo_default.go` files are
  excluded automatically when cgo is disabled and the pure-Go stubs build. Real tags select the expected files and
  LDFLAGS via `go list` (custom tags in `#cgo` directives work on this toolchain: `-lespeak`, `-lespeak-ng`,
  `-lRHVoice`). `pkg-config` directives (`alsa`, `jack samplerate`) are on the real files only. No missing stubs
  found for the four engines or two sinks. Minor hygiene: the default build with `CGO_ENABLED=1` compiles empty
  `cgo_default.go` TUs for no benefit; harmless. `go.mod` retains piper's indirect module for all builds; stub
  builds do not link it, but an offline `go build -tags piper_real` fails without the module cache (see CGT-22).
- **Symbol isolation:** prefixes are deliberately distinct (`voicego_espeakc_*`, `voicego_rb_*`, `voicego_rh_*`),
  and per-plugin processes prevent the classic-vs-ng 22-symbol collision. The only weakness is the non-failing
  `verify-ldd` (CGT-21) and the dead legacy package sharing `voicego_rb_*` names (in a different binary; no runtime
  clash but maintenance confusion).
- **cgo overhead:** no per-sample cgo calls. Crossing points are per callback/chunk (ringbuffer read/write, SRC
  process, `snd_pcm_writei`, JACK ring write) and per voice/param call; the cgo pointer checker runs on each call
  but is negligible relative to synthesis/audio period work. `SRC_DATA` points at C memory to avoid `Pinner`;
  JACK preallocates C/Go scratch. The main avoidable allocations on poll paths are Go `time.After` timers in
  espeak/piper consumer polls and JACK backpressure/drain loops (not a cgo issue, but a measurable steady-state
  alloc source; use reusable timers).
- **`C.GoString`** is NULL-safe in Go 1.24 (`runtime.findnull` checks nil), so `C.GoString(entry.name)` /
  `C.GoString(cv)` are safe if a C string is NULL; still explicit `goStr` guards exist in RHVoice.
- **piper callback crossing:** the upstream `sherpa-onnx-go-linux` binding is not present in the local module
  cache, so its use of `//export` / `runtime/cgo.Handle` and callback thread/stack behavior could not be audited
  here. Treat callback-context leaks and reentrancy as an upstream open question to inspect after module download.
- **`GODEBUG`/CheckPointer:** keep `cgocheck` default; no production path relies on pointer arithmetic inside Go
  structures. The C-array `uintptr` walkers in `readVoiceList` (`backend_espeak.go:142-143`,
  `espeak-ng/backend_real.go:343`, etc.) are the only unsafe pointer arithmetic; consider adding a tiny C helper
  `voicego_list_voices_at(pp, i)` or bounds-aware wrapper if `-d=checkptr`/ASan testing is enabled.

---

## 6. Quick wins (ordered)

1. Fix `numsamples <= 0` EOS handling in all callback copies (CGT-1) — S.
2. Set `eos` before every cancel `return 1` in classic `callback.c` (CGT-5) — S.
3. Add `voicego_rb_set_eos` and call it on espeak-ng Submit-error path (CGT-6) — S.
4. Fix classic `mapEspeakError` operation mapping (CGT-7) — S.
5. Guard ALSA `writeFrames` `rc == 0` (CGT-12) — S.
6. Fix JACK `connectPort` to use `jack_get_client_name` (CGT-8) — S.
7. Replace JACK writer `close(w.cmdCh)` with a safe quit/select protocol (CGT-10) — S.
8. Set JACK `active=0` before trailing drain wait; make `Snapshot` atomics (CGT-9) — S.
9. Make `verify-ldd` assert/fail and add it to `gate`; check both espeak library names (CGT-21) — S.
10. Add `go test -tags espeak_ng_real ./cmd/voicego-engine-espeak-ng` to the gate on hosts with the dev package,
    and port the C ringbuffer tests into the production `cmd` packages (CGT-18/testing) — S/M.
11. Reject input rates below `minSupportedInputRate` until `input_frames_used` looping is implemented (CGT-3) — S
    (proper loop M).
12. Replace `time.After` in hot poll loops with reusable timers — S.

---

## 7. Risks and open questions

- **Classic libespeak 1.48** is not installed on this host; its TLS behavior, callback event/user_data behavior,
  and `espeak_Cancel` thread-safety remain unverified statically. Test on the owner box before/after moving to
  `CGoExecutor`.
- **RHVoice** headers/libs/data are absent; API return conventions (`play_speech` 0/1, `set_sample_rate`),
  `data_path` retention, and thread-affinity behavior are unverified.
- **Piper** cannot be built here: the sherpa-onnx module source and model bundle are absent; upstream
  `GenerateWithCallback` callback/`cgo.Handle` behavior, allocation of the discarded full `GeneratedAudio`, and
  onnxruntime thread/TLS expectations need inspection after downloading the module in an approved environment.
- **Callback `events == NULL`** and `numsamples == 0` are reasoned from the installed header/contract, not
  reproduced by running synthesis (read-only/no-audio constraint). The `numsamples` issue is a direct header
  contract violation; `events == NULL` is defensive.
- **ALSA/JACK runtime behavior** was not exercised (no audio devices opened). The ALSA drain race and JACK ring
  size/name/underrun findings are static/contract-based; hardware or ALSA-null/dummy-JACK tests are needed to
  confirm timing and libasound/libjack internal behavior.
- **Go `-asan`** with uninstrumented libespeak-ng/libasound may report third-party allocations; not yet tried.
- **Read-only constraint:** no build/test/gate was run, so compile-time or test failures outside static inspection
  are not excluded. `go list` showed the expected build-tag selection and cgo flags.
