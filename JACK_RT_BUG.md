# JACK2 RT-thread heap-corruption — diagnosis

Status: DIAGNOSIS ONLY (the fix is implemented separately).
Date: 2026-05-24. Scope: `voicego/plugins/output/jack2/`.

## One-line verdict
`realBackend.resetRingbuffer()` calls `C.jack_ringbuffer_reset(rb)` from the
**Go writer goroutine while jackd's RT thread is still actively calling
`jack_ringbuffer_read` on the same ringbuffer** — a violation of the
jack_ringbuffer SPSC contract that races the read pointer, producing the
intermittent cross-thread heap/state corruption that later aborts inside
`espeak_SetVoiceByName`.

---

## 1. Lifecycle facts that frame the bug (rule-outs first)

The JACK client + ctx + ringbuffer are **per-Sink-lifetime, not per-stream**:

- Sinks are cached one-per-module and reused across all 100 SPEAKs:
  `internal/dispatch/sink.go:68-130` (`getOrOpen` + `entry.once.Do`). The
  Sink is opened once and closed only at `closeAll` (`sink.go:144-165`),
  i.e. at process shutdown.
- `defaultOpenBackend` (`backend_jack.go:187-319`) — `jack_activate`
  (line 261), ringbuffer create (line 240) — therefore runs **once**, before
  any SPEAK.
- `realBackend.close()` (`backend_jack.go:405-424`) — `jack_deactivate`
  then `jack_client_close` then `jack_ringbuffer_free`/`free_ctx` — runs
  **once**, at shutdown.

Consequence: the per-iteration crash at iter 8–14 is a **steady-state hot-path**
bug, not an open/teardown bug.

### Candidate evaluation

- **Activation ordering (RULED OUT as the iter-8-14 cause).** The open
  sequence is correct: ctx, ports, `cctx.rb` (line 250) and the callback
  (line 253) are all published *before* `jack_activate` (line 261). The RT
  thread cannot observe a half-initialised ctx because activation is the
  point at which it starts firing, and it happens last. (It runs once at
  boot anyway, never at iter 8–14.)

- **Teardown ordering (CORRECT; not the per-iteration cause).**
  `close()` (`backend_jack.go:405-424`) does `jack_deactivate` →
  `jack_client_close` → only *then* `jack_ringbuffer_free` / `free_ctx` /
  free silence. That order is the textbook-safe order (see §3). It only runs
  at shutdown, so it cannot be the iter-8-14 abort. The comment at line
  414-415 ("freed AFTER client close so the RT thread is guaranteed to have
  stopped") is right.

- **RT-callback scratch / nframes bounds (RULED OUT).**
  `voicego_jack_process` (`backend_jack.go:44-97`) uses `float scratch[2*4096]`
  (8192 floats = 4096 stereo frames) and bails when `nframes > 4096`
  (line 56). Owner runs `-p 1024`, so `nframes=1024`, `want_bytes = 1024*8 =
  8192 bytes = 2048 floats` → fits scratch. `got_frames = got/8 ≤ 1024`,
  de-interleave writes `out_l[0..got_frames)` / `out_r[0..got_frames)` then
  memsets `[got_frames, nframes)`; both bounded by `nframes`. The `> 4096`
  bail memsets `want_bytes/2` = `nframes*4` bytes into each port (correct:
  one mono float32 per frame). No off-by-one, no stereo-vs-mono byte
  mismatch. Sound.

- **SRC C-buffer bounds (RULED OUT).** `srcResampler.process`
  (`backend_jack.go:496-548`) clamps `outFrames` to `r.outCap` (line 514-517)
  before passing it as `data.output_frames` (line 525), so `src_process`
  cannot write past `outBuf`. `gen` is re-clamped to `len(outMono)`
  (line 535-538) before the copy. `outCap = maxOutSamples(8192,22050,48000)
  = ceil(8192*48000/22050)+32 = 17833+32 = 17865` floats; writer's
  `monoOut`/`stereoOut` are sized from the same `maxOutSamples`
  (`writer.go:101,113-115`). Internally consistent.

- **Ringbuffer write-side accounting (RULED OUT).** `writeStereo`
  (`backend_jack.go:335-346`) and `prefillSilence` (line 384-397) both
  honour the byte count returned by `jack_ringbuffer_write`; the
  backpressure loop (`writer.go:248-264`) advances `off` only by `n`. The
  producer never writes more than `write_space`. Both producer calls come
  from the single writer goroutine. Correct SPSC producer behaviour.

- **Atomics / memory ordering (RULED OUT as primary).** `active`,
  `underruns`, `drained_frames` use proper `_Atomic` with acquire/release
  (`backend_jack.go:65,87,93,130,137,144`). `b.written` is a Go
  `atomic.Uint64`. The `rb` pointer is written once at open and never
  mutated, so there is no torn-pointer window. Not the cause.

- **Silence prefill buffer (RULED OUT).** `silence` is `calloc(1, period*8)`
  (line 298-299), `silenceCap = period` (line 317). `prefillSilence` caps
  `frames` to `silenceCap` (line 388-390) and writes `frames*8 ≤ period*8`
  bytes from it — never reads past the buffer. Freed only in `close()`
  (line 418-421), after deactivate. Safe.

---

## 2. THE cause — SPSC `reset` raced against the live RT reader

### The defect
`backend_jack.go:366-370`
```go
func (b *realBackend) resetRingbuffer() {
	C.jack_ringbuffer_reset(b.cctx.rb)   // <-- writer goroutine
	b.written.Store(b.drainedFrames())
}
```
Called from the writer goroutine in `serveDrain`'s soft-cancel path,
`writer.go:296-301`:
```go
case <-ctx.Done():
	w.handle.resetRingbuffer()
	return ctx.Err()
```

At this call:
- the JACK client is still **activated** (no `jack_deactivate` — that only
  happens in `close()`),
- `ctx->active` is still `1` — the `defer` that calls `setActive(false)`
  (`writer.go:286-289`) runs *after* `resetRingbuffer` returns,
- the RT thread is firing `voicego_jack_process` every period and inside it
  calls `jack_ringbuffer_read(ctx->rb, …)` (`backend_jack.go:70`).

So two threads touch the ringbuffer's internal pointers simultaneously:
- **RT thread (reader):** `jack_ringbuffer_read` advances the read pointer
  (`rb->read_ptr`).
- **Writer goroutine:** `jack_ringbuffer_reset` rewrites **both**
  `rb->read_ptr` and `rb->write_ptr` to 0.

### Why this corrupts the heap
`jack_ringbuffer_reset` is documented as **NOT thread-safe**: from the JACK
API docs for `jack_ringbuffer_reset()` — *"This function is not thread safe;
it should only be called when the buffer is not being read or written."*
The lock-free SPSC guarantees of `jack_ringbuffer_read` /
`jack_ringbuffer_write` hold **only** for exactly one reader + one writer
each touching its own pointer; `reset` touches *both* pointers and is the
explicit exception. (jackd2 `ringbuffer.c`: `jack_ringbuffer_reset` does
`rb->read_ptr = 0; rb->write_ptr = 0;` with no barrier.)

Concretely, the RT reader can compute a read count from the old
`(write_ptr - read_ptr)`, begin `memcpy`-ing that many bytes out of the
data region, and have `reset` zero the pointers underneath it — so the RT
thread reads with a stale length/offset and walks off the live region, or
the two unsynchronised pointer stores leave the ringbuffer in a state where a
subsequent `jack_ringbuffer_read`/`write` computes a wild offset. A wild
read/write near the C-heap allocation (the ringbuffer data buffer and the
`jack_ringbuffer_t` header are `malloc`'d) scribbles the glibc malloc arena.
The corruption is silent until the next allocator touch on any thread —
which in the repro is espeak's `espeak_SetVoiceByName` on the serializer
thread → `SIGABRT` "signal arrived during cgo execution" in an unrelated
stack. That is exactly the reported signature.

### Why it fits every piece of evidence
- **Timing-sensitive, ASan hides it.** It is a genuine cross-thread data
  race on the read pointer with a window of a few instructions (the RT
  thread must be *inside* `jack_ringbuffer_read` when `reset` lands). ASan
  reshapes the heap and slows the RT thread, closing the window — exactly
  why an ASan build runs 100 SPEAKs clean while it would still catch a
  deterministic single-thread overflow. Helgrind/TSan, not ASan, is the
  right detector (see §4).
- **Survives 8–14 iters.** `resetRingbuffer` only fires when `ctx.Done()`
  wins the `select` in `serveDrain` *while* `drained < written` (ringbuffer
  not yet empty). Each SPEAK runs under a per-request `reqCtx` derived from
  `rootCtx` (`triple.go:255`) and cancelled by `defer cancel()`
  (`triple.go:266`). In a back-to-back 100-SPEAK loop the cancel of request
  N can land while request N's drain is still polling (or the dispatcher's
  `activeCancel` preempts), so the cancel branch fires probabilistically —
  hence "intermittent around iter 8–14," not every iter. This is **not** an
  `espeak_Cancel` (0 of those logged, correctly — a `context` cancel is a
  different thing and emits no espeak cancel).
- **JACK-specific.** null and ALSA sinks have no `jack_ringbuffer_reset`
  and no concurrent RT reader; the stub's `resetRingbuffer`
  (`backend_stub.go:217-226`) takes `b.mu` which the simulated RT thread
  (`simRT`, line 132) also holds — so the stub is *mutex-serialised* and
  never races. Only the real JACK path has a lock-free buffer reset against a
  live external RT reader. Matches the bisection precisely.

### Secondary issue worth noting (not the heap corruptor)
`writer.go:211` passes `endOfInput=false` on **every** chunk including the
last, so libsamplerate's filter delay is never flushed. This is a
correctness/last-sample-loss issue, not a memory-safety one; flag it for the
implementer but it is not the crash.

---

## 3. Correct fix pattern

Canonical safe JACK lifecycle: **one client + one ringbuffer + one ctx for
the whole Sink lifetime, never structurally mutated mid-stream by any thread
other than via the lock-free SPSC `read`/`write` pairing.** Specifically:

1. **Never call `jack_ringbuffer_reset` while the client is activated.**
   It is not thread-safe vs a live reader. The cancel path in
   `serveDrain` (`writer.go:296-301`) must stop discarding queued audio by
   resetting the shared pointers.

2. **Replace the reset-on-cancel with reader-safe draining.** Options, in
   order of preference:
   - **Preferred — drain from the writer side using the SPSC-safe read
     API is wrong (writer is the producer, not the consumer).** Instead, on
     soft-cancel simply **stop producing and let the RT thread consume the
     residual tail naturally**: set `active=0`, then advance the writer's
     `written` bookkeeping to `drained` *without* touching ring pointers,
     and let the next stream's one-period silence prefill + fresh data
     follow the residual. The RT thread draining a few stale stereo frames
     of an aborted utterance is at most ~one ring of audio (≤170 ms) of
     leftover sound; if that audible tail is unacceptable, see the next
     option.
   - **If immediate silence on cancel is required**, do it *without*
     mutating ring pointers: have the writer overwrite future content by
     simply ceasing writes and letting underrun-silence take over, OR
     redesign so the RT callback consults `active` and, when `active==0`,
     **skips the `jack_ringbuffer_read` and memset-silences the ports**
     (advancing nothing). Then a writer-side "logical flush" is just
     `active=0` + resync counters; the physical ring is left alone and the
     SPSC contract is never violated. (This also subsumes the existing
     active-gating.)
   - **Only if a true physical reset is unavoidable**, it must be done in a
     state where the reader is provably not running: `jack_deactivate(client)`
     (which **blocks until the RT thread has returned from the process
     callback and will not be re-entered** — JACK API guarantee for
     `jack_deactivate()`), *then* `jack_ringbuffer_reset`, *then*
     `jack_activate`. This is far too heavy for a per-utterance cancel and
     will glitch every other stream sharing the client; it is listed only
     for completeness. Do **not** adopt it on the hot path.

3. **Keep the teardown order that `close()` already has** (deactivate →
   client_close → free); it is correct. The fix is entirely about the
   *cancel* path, not the *close* path.

4. **Document the SPSC invariant in the ctx comment**: exactly one producer
   (writer goroutine: `writeStereo` + `prefillSilence`) and one consumer (RT
   thread: `jack_ringbuffer_read`); **no third party may call
   `jack_ringbuffer_reset` while activated.** Make `resetRingbuffer`'s
   real-backend body a no-op-on-pointers (counter resync only) or delete it
   from the hot path.

JACK API guarantees relied on:
- `jack_ringbuffer_reset()` — *not thread-safe; call only when the buffer is
  neither being read nor written.*
- `jack_ringbuffer_read()/write()` — lock-free for the **single**-reader/
  **single**-writer case, each side mutating only its own pointer.
- `jack_deactivate()` — removes the client from the process graph and
  **blocks until the RT callback is no longer executing / will not be
  called again**, which is why `close()`'s free-after-deactivate is safe.

---

## 4. Deterministic detection (no luck required)

The crash is a data race, so use a race detector that instruments the C side,
plus a harness that forces the cancel path.

1. **Helgrind / DRD on the real-hw build.** ASan will NOT reliably catch
   this (it reshapes the heap and slows the RT thread, closing the window —
   confirmed by the clean ASan run). Run instead:
   ```
   valgrind --tool=helgrind \
     --error-exitcode=99 \
     --suppressions=jackd.supp \
     ./voicego --config test.toml
   ```
   Helgrind flags the unsynchronised access to `rb->read_ptr`/`write_ptr`
   between the RT thread's `jack_ringbuffer_read` and the writer's
   `jack_ringbuffer_reset` directly, independent of whether the abort
   happens to fire. (DRD `--tool=drd` is a lighter alternative.) Note
   helgrind serialises threads, which also widens the window — so absent the
   bug it stays clean; present, it reports the conflicting accesses
   deterministically.

2. **A cancel-forcing stress harness** that makes the rare branch common:
   drive N=500 SPEAKs where each request's `reqCtx` is cancelled mid-drain
   on purpose (e.g. issue the SPEAK, then cancel after ~½ period so
   `serveDrain` is guaranteed to be in its `select` with `drained <
   written`). This turns the probabilistic iter-8-14 hit into ~100% per
   iteration and makes a plain (non-instrumented) real-hw run abort within a
   handful of iterations — a fast CI gate once you have real JACK hardware.

3. **Glibc allocator tripwire** as a cheap always-on backstop:
   `MALLOC_CHECK_=3` and/or `MALLOC_PERTURB_=$((RANDOM%255+1))` in the
   real-hw CI job. These make malloc abort *at the point of corruption*
   rather than at the next unrelated allocation, turning the misleading
   "abort inside espeak" into an abort inside the JACK ring path — pinning
   the culprit without a debugger.

4. **Targeted assertion** (debug build): wrap `jack_ringbuffer_reset` so it
   asserts `atomic_load(&ctx->active)==0 && client is deactivated` before
   touching the buffer. Any cancel-while-streaming trips the assert
   immediately and deterministically.

---

## Files cited
- `voicego/plugins/output/jack2/backend_jack.go:44-97` (RT callback),
  `:240,250,253,261` (open order), `:335-397` (producer side),
  `:366-370` (**the defect**), `:405-424` (close order),
  `:496-548` (SRC bounds).
- `voicego/plugins/output/jack2/writer.go:184-190` (prefill/setActive),
  `:248-264` (backpressure), `:279-305` (**serveDrain cancel → reset**).
- `voicego/plugins/output/jack2/backend_stub.go:114-168,217-226`
  (mutex-serialised stub — why it never races).
- `voicego/internal/dispatch/sink.go:68-130,144-165` (Sink is cached,
  long-lived).
- `voicego/internal/dispatch/triple.go:254-345` (per-request reqCtx +
  defer cancel; the cancel source).
