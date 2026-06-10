# Phase 2 — Audio Plugin Operational Notes (ALSA + JACK2 via CGO)

Context: operational notes captured before the Phase 2 design doc is committed.
Status: research notes. Not architecture. Cite-or-flag-as-unknown.

Scope reminder (from caller):
- Engine: vanilla espeak via libespeak.so.1 → 22050 Hz mono S16LE; process-global, non-reentrant.
- Sinks: libasound (ALSA) and libjack (JACK2), CGO.
- Sink may be shared across multiple worker goroutines (dispatcher
  reuses sinks keyed by `OutputModule + PCMFormat`).
- Latency: first-chunk synth ≤ 30 ms p99; keypress→speech ≤ 50 ms p99.
- Owner stack: Debian 13, JACK2 over ALSA dmix, ALSA always-loaded fallback.

Primary upstream reference inspected:
`refs/speech-dispatcher/src/audio/alsa.c` (1013 lines, Samuel Thibault, GPL-LGPL-2.1+).
No upstream JACK module is present in our `refs/speech-dispatcher` checkout
(`src/audio/` contains: alsa, libao, nas, oss, pipewire, pulse — no jack.c).
That gap means JACK guidance below cites alsa-project / jackaudio.org docs
from training knowledge, and any item I am not certain of is marked
"don't know".

---

## 1. ALSA via libasound

### 1.1 hw_params for sub-30 ms first-chunk latency on dmix

Targets (22050 Hz mono S16LE = 44 100 B/s):

- `access`: `SND_PCM_ACCESS_RW_INTERLEAVED`. Use this. Reasons:
  - MMAP (`SND_PCM_ACCESS_MMAP_INTERLEAVED`) is rejected or silently
    `plug`-wrapped on dmix; dmix is a userspace mixer that does not
    publish a real MMAP region. Upstream alsa.c uses RW_INTERLEAVED
    unconditionally (alsa.c:485).
  - RW path is the only one that survives `default`→`dmix`→`hw:` plug
    chain reliably.
- `format`: request `SND_PCM_FORMAT_S16_LE` directly on `default`. The
  `plug` plugin (auto-inserted) will handle hw mismatch. Do NOT open
  `hw:` directly from voicego — dmix lives behind `default`/`plug`.
- `rate`: `snd_pcm_hw_params_set_rate_near` (alsa.c:503). dmix is
  fixed-rate (whatever asound.conf set, usually 48000); the `plug`
  layer will resample 22050→48000. Cost: one extra resample on the
  hot path; acceptable for speech.
- `period_size`: target ≈ 10 ms. At 22050 Hz that is 220 frames; round
  to a power of 2 → **256 frames** (≈ 11.6 ms). Set via
  `snd_pcm_hw_params_set_period_size_near`.
- `buffer_size`: 4 × period = **1024 frames** (≈ 46 ms). Set via
  `snd_pcm_hw_params_set_buffer_size_near`. With 4 periods you tolerate
  one scheduling hiccup before XRUN.
- `periods`: implicit from buffer/period; pass 4 to
  `snd_pcm_hw_params_set_periods_near` if you want belt-and-braces.

Caveat: dmix often clamps `period_size` to its own configured value
(commonly 1024 @ 48 kHz ≈ 21 ms). Use `_near` everywhere and re-read
the actual values with `snd_pcm_hw_params_get_period_size` /
`get_buffer_size` (alsa.c:539, 558). Log the achieved values at
INFO; do not assume the request was honoured.

### 1.2 Concurrency of `snd_pcm_writei` on one handle

alsa-lib is **not** guaranteed thread-safe per handle. As of alsa-lib
1.1.2 there is a build-time option (`--enable-thread-safety`, default
ON on Debian) that wraps PCM ops in a per-handle pthread mutex, but:

- It only covers the explicitly enumerated entry points.
- It silently degrades to non-thread-safe if the env var
  `LIBASOUND_THREAD_SAFE=0` is set.
- Mixing `writei` from N threads with `poll` from another is still
  undefined.

Recommendation: **serialise in the plugin.** Cheapest pattern:

- Single dedicated "writer goroutine" per opened Sink.
- All callers push `AudioChunk` (or a slice header + done-chan) into
  a buffered Go channel.
- Writer goroutine owns the `snd_pcm_t *` for its entire lifetime.

This also solves the ctx-cancellation problem cleanly (see 1.6).

Don't try per-call locking from arbitrary goroutines; you will hit
the OS thread / signal mask issues described in 1.7.

### 1.3 `snd_pcm_drain` with dmix underneath

`snd_pcm_drain(3)` blocks until all queued samples are *played* and
then transitions PCM to `SND_PCM_STATE_SETUP`. With a kernel hw
device, "played" means DAC has consumed the buffer.

With dmix in the path: dmix's slave (the real hw device) keeps its
own ring, and dmix forwards the drain request, **but** the drain on
the dmix client returns when *the client's* contribution has been
mixed in — which is before the mixer has flushed to hw. In practice
this means `snd_pcm_drain` can return ~1 period (10-20 ms) early.

Upstream confirms this for the Pulse-via-ALSA path (alsa.c:747-749,
verbatim comment: "When ALSA is going through Pulseaudio, wait_for_poll
returns too early because the file descriptor is always available
for writing :/"). They work around it with a busy-poll on
`snd_pcm_avail` until `buffer_size - avail <= left`. The same
pattern applies to dmix.

Gotchas:

- `snd_pcm_drain` on a non-blocking handle returns `-EAGAIN` until
  drained — must loop with `snd_pcm_wait` or poll. Upstream opens
  with `SND_PCM_NONBLOCK` (alsa.c:167) and uses poll-based draining.
- Do not call `snd_pcm_drain` followed immediately by `snd_pcm_close`
  without confirming `snd_pcm_state` is `SETUP`; you can clip the tail.
- If a stop request races a drain, use `snd_pcm_drop` (alsa.c:676)
  to discard the buffer atomically — drain + drop is the cancel
  sequence.

For SSIP END semantics: budget +1 period_size worth of silence padding
in the Drain() implementation if the operator reports tail clipping.
This is empirical; document it as a tunable.

### 1.4 Error recovery (`-EPIPE`, `-ESTRPIPE`)

Minimum-correct sequence in a long-running daemon, distilled from
alsa.c:94-153:

- `-EPIPE` (underrun, code 32 on Linux):
  1. `snd_pcm_status` to confirm `SND_PCM_STATE_XRUN`.
  2. `snd_pcm_prepare` — transitions back to PREPARED.
  3. Re-fill at least one period before `snd_pcm_start` (start is
     implicit on first writei in PREPARED state).
  4. Increment an underrun counter; log at WARN with the trigger
     timestamp diff (alsa.c:113 uses
     `snd_pcm_status_get_trigger_tstamp`).
- `-ESTRPIPE` (suspend, e.g. laptop lid, code 86 EBADFD-adjacent):
  1. Loop on `snd_pcm_resume` while it returns `-EAGAIN` (sleep 1 s
     between attempts — alsa.c:141).
  2. If `resume` returns any other error, fall through to
     `snd_pcm_prepare` (alsa.c:145). This is the "driver doesn't
     support resume" path.
- `-EBADFD`: PCM in wrong state (e.g. close raced). Treat as fatal
  for this Sink — return to dispatcher so it reopens.
- `-ENODEV`: device gone (USB unplug). Fatal, propagate up.

The above must run on the writer goroutine that owns the handle.
Never call `snd_pcm_prepare` from a goroutine other than the writer.

### 1.5 Device selection: `default` vs `pulse` vs `pipewire` vs `hw:X,Y`

Recommended operator-facing default for voicego: **`default`**.

Reasoning:

- `default` is what `~/.asoundrc` and `/etc/asound.conf` configure;
  on a JACK2-over-dmix box it routes to dmix.
- `pulse` only exists if `libasound2-plugins` + a Pulse server are
  installed. Brittle on a pure-JACK box.
- `pipewire` only exists with pipewire-alsa installed. Owner is on
  JACK2 proper (not pw-jack), so do not assume.
- `hw:X,Y` bypasses dmix → **single-client exclusive lock**. If
  jackd holds the device, voicego's open fails with `-EBUSY`. Never
  default to hw:.
- `plughw:X,Y` lets you bypass dmix with rate conversion — same
  EBUSY problem.

Config schema suggestion: `device: "default"` with a comment
documenting `hw:0,0` for measurement, `jack` (see 2.x) as the
preferred low-latency path on this box.

### 1.6 ctx-cancellable Write

ALSA is blocking by default. Three options:

(a) **Non-blocking handle + poll** (upstream pattern, alsa.c:167,
    290-354). Open with `SND_PCM_NONBLOCK`, get poll fds via
    `snd_pcm_poll_descriptors`, multiplex with a self-pipe (or
    `eventfd`) for cancellation. `snd_pcm_writei` returns `-EAGAIN`
    when full; you `poll()` until `POLLOUT` or the cancel fd fires.

(b) Signal-based interrupt (`pthread_kill` with `SIGUSR2`). Don't.
    Go's runtime owns the signal mask of every M; injecting signals
    into CGO-blocked threads is undefined.

(c) Blocking writes with per-write timeout via `snd_pcm_set_params`.
    No real cancellation — only bounded blocking. Insufficient.

Recommendation: **(a) — non-blocking + poll + eventfd**, executed
on a single writer goroutine per Sink that is `runtime.LockOSThread`-ed
(see 1.7). The eventfd is `write(2)`-ed by `Sink.Close` and by the
ctx-cancel path.

Go-specific note: do not call `C.snd_pcm_writei` directly from the
goroutine that holds the user's ctx. Push `(chunk, doneCh)` into the
writer's channel; writer signals `doneCh` after each chunk lands. The
user goroutine `select`s on `doneCh` vs `ctx.Done()`. On ctx done,
fire the eventfd so the writer aborts the in-flight poll, then
`snd_pcm_drop` to discard.

### 1.7 CGO landmines specific to alsa-lib

- **OS thread pinning.** Some alsa plugins (notably PulseAudio's
  ALSA plugin and a few hw drivers) keep per-thread state. Always
  `runtime.LockOSThread()` in the writer goroutine, and never
  return from it without `UnlockOSThread()` + handle close.
- **Signal mask.** alsa-lib does *not* install signal handlers, but
  some plugins (jack-plug, pulse-plug) link against libpthread paths
  that assume `SIGPIPE` is ignored. Go ignores `SIGPIPE` by default
  on Linux for non-tty fds (since Go 1.6), so usually fine — but if
  you see EPIPE on writes to a closed socket inside alsa-lib, that
  is the cause.
- **No callbacks into Go.** alsa-lib's PCM path does not call back
  into client code on a hot thread. This is the easy CGO surface.
  (Async PCM API does call back via signal — do not use it.)
- **`snd_pcm_t *` is not stable across `snd_config_update_free_global`.**
  Don't call `snd_config_*` from voicego. If you must, do it once
  at process start, before any goroutine opens a device.
- **Memory.** All `snd_*_malloc` results need matching `_free`.
  Defer them in Open's error paths.
- **glibc TLS + Go.** alsa-lib uses pthread TLS for its internal
  error-message buffer (`snd_strerror` returns a thread-local
  pointer). Copy the string into a Go `string` before unlocking the
  thread or returning across goroutines. Don't store the `*C.char`.

### 1.8 CGO bindings

Don't know of a well-maintained Go binding for libasound that
covers the non-blocking + poll-fd path we need. Candidates from
training knowledge:

- `github.com/cocoonlife/goalsa` — simple blocking Write/Read,
  no poll-fd export, no XRUN recovery. Insufficient.
- `github.com/yobert/alsa` — pure Go (no CGO!), uses `/proc/asound`
  + raw ioctls. Avoids CGO but skips alsa-lib entirely, which means
  you lose dmix/plug/asoundrc routing. **Not viable for the JACK2-
  over-dmix target stack.**
- `github.com/jfreymuth/pulse` — Pulse not ALSA, skip.

Recommendation: **raw CGO**, ~600 lines, vendored under
`plugins/sink-alsa/internal/calsa/`. We need exactly:
open/close, hw_params chain, sw_params, writei, drain, drop,
prepare, poll_descriptors{,_count,_revents}, status, state, avail,
strerror. That's 15-20 functions. Wrapping these costs less than
maintaining a dependency that doesn't expose poll fds.

---

## 2. JACK2 via libjack

Caveat: no upstream JACK reference in our refs/ tree. The following
is from training knowledge of jackaudio.org docs and common patterns.
Items I cannot verify are marked.

### 2.1 Per-stream drain

Confirmed: **JACK has no `jack_drain` equivalent.** JACK is a pull
model — the server calls your `process` callback every period and
you must fill `nframes` of float32 samples per port. There is no
queue you can "flush".

Standard idiom for "wait until what I've written has played out":

1. Track byte/sample count written into the ringbuffer.
2. Track byte/sample count consumed by `process` (atomic counter,
   incremented in the RT callback).
3. Drain = block until `consumed >= written`, then add JACK's
   reported output latency (`jack_port_get_latency_range` with
   `JackPlaybackLatency`) as wall-clock sleep.

`jack_port_get_latency_range(port, JackPlaybackLatency, &range)`
gives `min`/`max` in frames. Sleep `range.max / sample_rate`
seconds after the ringbuffer is empty. This is the accepted
pattern; not perfect but correct to within one period.

Don't know of a better API. `jack_frames_since_cycle_start` exists
but doesn't give you "played out".

### 2.2 Process callback and Go runtime

This is the single biggest landmine. JACK calls
`process(nframes, arg)` from a **realtime SCHED_FIFO thread**, with
deadline ≈ 1 period (often 1.3 ms at 64-frame buffers, 48 kHz).
Inside that callback you must NOT:

- Allocate (no `malloc`, no Go `new`/`make`).
- Take any lock that could be held by a non-RT thread.
- Call any blocking syscall.
- **Re-enter the Go runtime in a way that triggers GC assist or
  stack growth.**

A CGO call from C into Go (`//export` callback) crosses into Go
runtime: it can trigger a stack copy (Go stacks are movable), GC
assist, or even goroutine scheduling. All three blow the RT
deadline → XRUN → audible glitch.

**Standard safe pattern:** the JACK callback is a C-only function
(written in your CGO preamble, not exported back to Go). It does
exactly one thing: `jack_ringbuffer_read` from a lock-free SPSC
ringbuffer into JACK's port buffer, zero-pad on underrun. The Go
side runs a normal goroutine that writes into the ringbuffer
(blocking when full).

Implementation sketch (in CGO preamble, not in Go):

```c
// In //#cgo block:
static int voicego_jack_process(jack_nframes_t nframes, void *arg) {
    voicego_jack_ctx_t *ctx = arg;
    float *out = jack_port_get_buffer(ctx->port, nframes);
    size_t want = nframes * sizeof(float);
    size_t got = jack_ringbuffer_read(ctx->rb, (char*)out, want);
    if (got < want) memset((char*)out + got, 0, want - got);  // underrun → silence
    return 0;
}
```

Register with `jack_set_process_callback(client, voicego_jack_process,
ctx)`. **This callback never enters Go.** The Go writer goroutine
calls `C.jack_ringbuffer_write` to feed it.

### 2.3 Concurrent ringbuffer access

`jack_ringbuffer_t` is **lock-free SPSC** (single producer, single
consumer). It is **not** safe for multiple writers. Source:
jack/ringbuffer.h doc comment.

Recommendation: **single writer goroutine per Sink**, same pattern
as ALSA. Multi-producer fan-in via a Go channel before the writer.

### 2.4 Client lifecycle: one per server or one per Sink

Trade-offs:

- **One `jack_client_t` per voicego daemon** (open at server start):
  - + Port routing in `qjackctl` / `helvum` is stable across
    speech requests.
  - + No JACK server churn (each `jack_client_open` is a D-Bus / IPC
    round-trip; not free).
  - + Single connection to monitor with `jack_set_xrun_callback`.
  - − All Sinks share one client → one process callback → one
    ringbuffer → format must be uniform. With our spec (espeak is
    the only Phase-2 engine) this is fine.
  - − If voicego daemon restarts, all port connections are lost
    and operator must re-route (or persist via jack-session /
    save state).
- **One client per opened Sink**:
  - + Cleaner lifecycle.
  - − Operator sees voicego appear/disappear in qjackctl on every
    speech burst. Annoying.
  - − Open/close cost (~5-50 ms on JACK2) eats into the 30 ms
    first-chunk budget.

Recommendation: **one client per daemon**, lazily opened on first
Sink.Open with the JACK output module. Client name
`voicego` + random suffix to avoid conflicts. Ports named
`voicego:out_L` (mono) so users can wire them.

### 2.5 Latency on JACK2 over ALSA dmix

JACK2 expects exclusive hardware access; running it on top of dmix
is **non-standard** and degrades latency. JACK2's ALSA backend
opens `hw:X,Y` directly — if jackd is configured to use the dmix
device (`-d default` instead of `-d hw:0,0`) you get:

- Double buffering (JACK period + dmix period).
- JACK can't honour its own deadline guarantees because dmix may
  introduce extra latency.
- Possible feedback loops if both voicego (via ALSA `default` →
  dmix) and JACK are pulling from the same dmix slave.

Owner's stack says "JACK2 over ALSA dmix" — verify this is actually
the layout. The supportable layout is:

```
voicego --(ALSA default)--> dmix --> hw:0,0
voicego --(JACK)----------> jackd --(ALSA hw:0,0)-> hw:0,0
```

If both routes converge on the same hw:0,0, **one of them will
fail**. The usual production layout is:
- jackd owns hw:0,0 exclusively.
- ALSA `default` is configured (asoundrc) to use `jack` plugin,
  routing all ALSA traffic through jackd.
- So "ALSA fallback" in this case is also going through jackd.

Operator tunables to recommend in docs:
- `jackd -P 70 -d alsa -d hw:0,0 -r 48000 -p 128 -n 3`
  (3 periods × 128 frames @ 48 kHz = ~8 ms round-trip).
- Realtime priority for jackd via `/etc/security/limits.d/audio.conf`
  (group `audio`, rtprio 95, memlock unlimited).

Don't know exact figures for "JACK2 talking to dmix" — but it is
explicitly discouraged in JACK FAQ.

### 2.6 Sample-rate conversion: 22050 → JACK rate

Who resamples:

- **JACK does not resample for you.** Ports run at the server's
  sample rate (`jack_get_sample_rate(client)`).
- Pushing 22050 Hz samples into a 48 kHz port = chipmunks.

Three options:

(a) Resample in voicego using **libsamplerate** (CGO, well-known,
    GPL/BSD dual). Quality `SRC_SINC_FASTEST` is fine for speech
    and adds ~50 µs per chunk. Recommended.
(b) Resample using a pure-Go FIR — possible but unnecessary work.
(c) Use JACK's `jack_session` resampling port — don't know if this
    still exists in JACK2; historically unreliable.

Recommendation: **(a) libsamplerate**, called from the writer
goroutine before pushing to the ringbuffer. Pre-allocate the
output float buffer at Open() to avoid per-chunk malloc.

Latency cost: libsamplerate `SRC_SINC_FASTEST` introduces ~10-20
samples of group delay (≈ 0.5 ms at 48 kHz). Negligible against
the 30 ms budget.

### 2.7 ctx-cancellable Write

Pattern: writer goroutine selects on `ringbuf-has-space` (signalled
via a condvar / channel from the RT callback's read path is NOT
safe — see 2.2). Instead:

- Writer tries `jack_ringbuffer_write_space(rb)`; if < chunk size,
  it sleeps for `period/sample_rate` (≈ 1-3 ms) using
  `time.NewTimer`, then retries.
- On each retry, `select` on the timer vs `ctx.Done()`.
- This is "busy" but on a millisecond cadence — fine.

For Drain cancellation: when ctx fires during drain, stop adding
to the ringbuffer and call `jack_ringbuffer_reset(rb)` (single-
threaded API, safe only when no writes/reads racing — flag this
in code). Then the process callback will read zeros and Drain
returns.

---

## 3. Cross-cutting / Debian 13

### 3.1 CGO bindings — recommendation

For both ALSA and JACK: **raw CGO, vendored, no third-party deps.**
Justification:

- Both APIs are small (15-25 functions each) and stable for >10
  years. Maintenance cost of vendored binding is low.
- We need exact control over: non-blocking mode, poll fd export,
  process callback in C (not Go), thread pinning. No existing
  binding does all of this.
- Aligns with CLAUDE.md "No CGO unless explicitly justified in
  code comment" — the comment writes itself: "alsa-lib and libjack
  expose C-only realtime contracts that cannot be safely crossed
  by Go callbacks".

### 3.2 Debian 13 packages

- `libasound2-dev` — headers + pkg-config for libasound.
- `libasound2` (or `libasound2t64` on Debian 13 trixie due to the
  time_t transition; **verify on a live box, don't know which name
  ships in the final 13 release**) — runtime.
- `libjack-jackd2-dev` — headers + pkg-config for JACK2's libjack.
- `libjack-jackd2-0` — runtime.
- `libsamplerate0-dev` + `libsamplerate0` — for SRC.
- `libespeak-ng-dev` + `libespeak-ng1` — for the engine.
- Optional: `pkg-config` (build-time), `alsa-utils` (for `aplay`
  smoke test), `jack-tools` / `qjackctl` (for port wiring).

Headers vs runtime are split as standard Debian `-dev`/runtime
convention. Build target needs `-dev`, runtime targets need only
the lib package.

### 3.3 pkg-config integration

Works reliably on Debian 13. Use:

```go
// #cgo pkg-config: alsa
// #cgo pkg-config: jack
// #cgo pkg-config: samplerate
// #include <alsa/asoundlib.h>
// #include <jack/jack.h>
// #include <jack/ringbuffer.h>
// #include <samplerate.h>
import "C"
```

Caveats:
- Each plugin should be its own `cgo` file with only its libs in
  the pkg-config line. Don't combine — operators without JACK
  shouldn't need libjack to load the ALSA plugin.
- Set `CGO_ENABLED=1` explicitly in build scripts; trivially
  forgotten.
- pkg-config writes `-L/usr/lib/x86_64-linux-gnu` which cross-
  compile breaks on. If we ever cross-compile, document the
  override path. Out of scope for Phase 2.

### 3.4 pw-jack vs native JACK2

pw-jack is PipeWire's libjack-compatible shim. From the linker's
perspective it's the same `libjack.so.0` SONAME, so voicego binds
to whichever is installed. Behavioural differences I know of:

- `jack_client_open` against pw-jack returns success even when no
  jackd is running, because pipewire-jack always responds. With
  real JACK2 it returns NULL + `JackServerFailed` if jackd is down.
  Implication: **don't rely on `jack_client_open` failure to mean
  "no JACK"**. Add an explicit health check (e.g. try to register
  a test port and confirm sample rate > 0).
- pw-jack handles SRC for you (PipeWire resamples). With native
  JACK2 we resample ourselves (see 2.6). Don't double-resample —
  check `jack_get_sample_rate()` and skip SRC if it matches espeak.
- Process callback semantics are identical (per PipeWire docs);
  don't know any RT-thread quirks specific to pw-jack.

Owner is on JACK2 proper, so default behaviour is correct. Just
log which backend you detected at Sink.Open.

---

## 4. Direct architectural recommendations

### 4.1 Two things to bake in from the start

(1) **Single writer goroutine per opened Sink, with
`runtime.LockOSThread`, owning the entire backend handle for its
lifetime.** All fan-in from worker goroutines flows through a
buffered channel. This solves: thread-safety of alsa-lib and JACK
ringbuffer (both SPSC), ctx cancellation (via eventfd / timer
select), clean shutdown (close channel, writer drains, releases
handle). Trying to bolt this on later means rewriting both plugins
when concurrency bugs surface in week 3.

(2) **The Sink contract must return achieved latency (in frames or
ms) from Open(), not just success.** Spec says
`Open(ctx, OutputConfig, PCMFormat) (Sink, error)` — extend to
`Open(...) (Sink, AchievedParams, error)` where AchievedParams
includes `period_frames`, `buffer_frames`, `sample_rate`,
`backend_resample: bool`. Dispatcher needs this to budget the
upstream synth latency and to log meaningful telemetry. Adding
this later is an API break for every Sink.

### 4.2 Most common mistake porting C TTS daemons to Go

**Treating the audio backend's blocking write as a Go function
that returns when bytes are accepted.** It returns when bytes are
*buffered*, not when they are *played*. People then add `Drain()`
as an afterthought and discover it doesn't work over dmix /
PipeWire / JACK because each has different "drained" semantics.

The correct mental model from day one: the Sink is a **pipeline
stage with two latency numbers** — accept latency (how long Write
blocks) and playout latency (additional wall-clock time before the
samples are audible). SSIP END must fire after playout latency
elapses, not after accept latency. Build the Sink interface
around that model from the start; do not paper over it with
sleep() in the dispatcher.

---

## Refs cited
- `refs/speech-dispatcher/src/audio/alsa.c` (lines 94-153 recovery,
  165-185 open, 290-354 wait_for_poll, 460-570 hw_params chain,
  573-699 feed loop, 702-779 drain-with-pulse-workaround).
- alsa-lib API: https://www.alsa-project.org/alsa-doc/alsa-lib/
  (snd_pcm_*, snd_pcm_writei, snd_pcm_drain, snd_pcm_drop,
  snd_pcm_poll_descriptors).
- JACK API: https://jackaudio.org/api/ (jack_client_open,
  jack_set_process_callback, jack_ringbuffer_*, jack_port_get_latency_range).
- JACK FAQ on dmix: https://jackaudio.org/faq/ (training knowledge,
  verify before quoting in design doc).
- libsamplerate: http://libsndfile.github.io/libsamplerate/
- Debian package list: verify exact names on a live trixie box;
  the time_t transition renamed several libs to `*t64`.
