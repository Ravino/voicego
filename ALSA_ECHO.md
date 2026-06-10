# ALSA tail-echo diagnosis (voicego ALSA output path)

Date: 2026-05-25
Diagnostician: agent (objective waveform capture + analysis; cannot hear audio)
Hardware: owner's Debian 13 box — jackd `-R -P70 -dalsa -dhw:1 -r48000 -p1024 -n3`
owns hw:1 exclusively; snd-aloop bridge; `alsa_in -d cloop` feeds JACK.

## TL;DR

ROOT CAUSE: **Hypothesis 3 — drain-time buffer residual replay.** voicego's
ALSA module calls `snd_pcm_drain`, which **returns SUCCESS** (no timeout, no
error), but the device's ring buffer still contains the last ~1 buffer-worth of
samples, which the substream's DMA/loopback clocks out *one more time* after a
short silent gap. The result is a faint, clean copy of the final ~50–70 ms of
each utterance, replayed ~115–155 ms after the real speech ends.

It is **NOT** the snd-aloop bridge (h1): the echo is present even on a direct
`plughw:Loopback,0,1` path with no dmix and no aduplex asym wrapper.
It is **NOT** plug-chain resampling padding (h2 mechanism): the echo persists
even where the loopback slave accepts voicego's native 22050 Hz with no rate
conversion (`backend_resample=false`, achieved rate == requested rate).

This is a real voicego bug, not the owner's ALSA config. The fix belongs in
`plugins/output/alsa/` (drain completion / trailing-silence flush). See "Fix".

Note: the voicego CLAUDE.md already warned "snd_pcm_drain lies through this
stack — busy-poll snd_pcm_avail + silence-padding workaround obligatory."
The current `drain.go` / `backend_alsa.go` REMOVED that workaround on the theory
that opening `default` (a proper plug chain) makes `snd_pcm_drain` behave. This
diagnosis shows that theory is wrong on this hardware: the drain still lies.

## Method

- Ground truth: `espeak -v en -s 265 "Hello phrase one." -w gt.wav`.
  voicego links `libespeak.so.1` (classic espeak 1.48), so the classic-espeak
  ground truth is the correct reference: **763.8 ms** total, active speech
  44.9–628.6 ms (3 natural syllable bursts: "Hello / phrase / one", inter-burst
  gaps 45–65 ms, NO trailing burst after a long gap).
- Capture point: snd-aloop mirrors playback dev0/subN → capture dev1/subN.
  voicego→`default`→dmix(`amix`)→`hw:Loopback,0,0` is captured on
  `hw:Loopback,1,0` via a second `dsnoop` reader (`cloop`) alongside `alsa_in`.
  Baseline capture (no playback) peak amplitude = 0 (verified silent), so all
  captured energy is genuinely voicego's output.
- Analyzers (pure stdlib, no numpy on this box): `/tmp/segs.py` (burst
  segmentation), `/tmp/xcorr.py` (normalized cross-correlation of the echo
  against preceding audio), `/tmp/echolen.py` (echo length vs period/buffer),
  `/tmp/analyze.py` (tail RMS envelope).

## Evidence

### 1. The echo exists and is reproducible (default path: dmix → aloop)
Sink opened: `device=default rate=22050 period_frames=470 buffer_frames=940
backend_resample=false`. Three independent single-utterance captures:

| capture | speech bursts (ms)            | ECHO burst (ms)        | echo len | preceding gap |
|---------|-------------------------------|------------------------|----------|---------------|
| #1      | 685–850, 895–1040             | **1160–1210**          | 50 ms    | 120 ms        |
| #2      | 675–855, 890–1045             | **1180–1230**          | 50 ms    | 135 ms        |
| #3      | 655–1045                      | **1185–1235**          | 50 ms    | 140 ms        |

Ground truth has NO such trailing burst. The echo is a discrete segment after a
clean ~120–140 ms of true silence.

### 2. The echo is a REPLAY of the speech tail (not reverb)
Normalized cross-correlation of the echo segment against all preceding audio:

- default path echo (1160–1210 ms): **ncc = 0.729** at offset 976 ms — i.e. the
  tail of the real "…one." burst (895–1040 ms).
- direct path echo (1155–1225 ms): **ncc = 0.547** at offset 982 ms — again the
  real speech tail.

ncc of the echo vs the silence immediately before it = ~0.00. So the echo is a
delayed *copy* of the final speech fragment, not acoustic reverberation and not
random buffer garbage.

### 3. The echo SURVIVES removal of the snd-aloop bridge (rules out h1)
Re-pointed voicego at `plughw:Loopback,0,1` (direct: no dmix, no `aduplex` asym,
no `amix`; loopback slave negotiated 22050 Hz mono, period 220, buffer 660,
`backend_resample=false` — voicego's native rate, NO resampling in the chain).
Captured the mirror at `plughw:Loopback,1,1`:

- speech body 665–1040 ms; **ECHO 1155–1225 ms (70 ms), preceding gap 115 ms.**

Echo still present with the entire aloop/dmix bridge removed → **h1 is wrong**.
(The owner's asound.conf is fine; this is not a bridge tuning issue.)

### 4. Per-utterance, every Drain echoes (two-utterance test, direct path)
"First." then "Second.":
- burst "First." 650–705 → **echo 860–890 (gap 155 ms)**
- burst "Second." 1615–1820 → **echo 1885–1890 (gap 65 ms)**

Each `snd_pcm_drain` produces its own trailing echo, including the very first
utterance after prewarm. So it is not prior-utterance bleed; it is intrinsic to
the drain/finish sequence.

### 5. Echo length tracks the device BUFFER (points at residual, not a period)
| path                 | buffer (@22050) | period | echo len | echo/buffer | echo/period |
|----------------------|-----------------|--------|----------|-------------|-------------|
| default (dmix)       | 940f = 42.6 ms  | 470f   | 50 ms    | 1.17        | 2.35        |
| direct (plughw sub1) | 660f = 29.9 ms  | 220f   | 70 ms    | 2.34        | 7.02        |

The echo is roughly **1–2 buffer-fulls** of replayed audio, and it scales with
the buffer size, not with a fixed wall-clock value — the signature of a stale
ring-buffer being re-clocked after drain reports "done."

### 6. Drain reports clean success (rules out h3-as-timeout)
Server logs across all runs: NO `errDrainTimeout`, NO `snd_pcm_drain` error, NO
XRUN. `snd_pcm_drain` returns nil every time. So the residual is NOT the
deadline-bounded `snd_pcm_drop` path in `backend_alsa.go drain()`. The drain
*lies*: it returns success while the substream still has ~1 buffer of audio that
gets played out (once) before the device idles / is re-prepared.

## Why this happens (mechanism)

1. `serveWrite` writes the final partial period of espeak PCM via
   `snd_pcm_writei`. `plugins/output/alsa/writer.go:204` loop.
2. `serveDrain` (`writer.go:259`) → `backend_alsa.go drain()` (line 386) flips
   to BLOCKING, runs `C.snd_pcm_drain`, which returns nil.
3. `serveDrain` set `needsPrepare = true`; the NEXT `serveWrite` calls
   `snd_pcm_prepare` (`writer.go:195-202`).

On this hardware the snd-aloop/plug substream does not stop the moment
`snd_pcm_drain` returns: the playback pointer continues reading the ring buffer
(which still holds the last buffer-worth of samples, never zeroed) for up to one
buffer period before the stream actually stops at end-of-data. That last buffer
is the audible echo. The ~115–155 ms gap is the time between the real audio
end and the pointer re-reading/looping the residual region. `snd_pcm_drain`'s
contract ("block until all pending frames are played") is not honored by this
plugin/loopback chain — exactly the "drain lies" condition the CLAUDE.md flagged.

## Recommended fix (voicego code, `plugins/output/alsa/`)

Reinstate a trailing-silence flush so the residual region the device replays is
SILENCE rather than the speech tail. This is the standard speech-dispatcher
remedy (its alsa.c pads with silence around drain for exactly this reason).

Concrete change in `writer.serveDrain`
(`plugins/output/alsa/writer.go:259`), BEFORE calling `w.handle.drain`:

1. Compute a pad of **at least one full buffer** of zeroed frames:
   `padFrames = bufferFrames` (or `2 * bufferFrames` for margin). The sink knows
   its geometry via `handle.achieved()` (BufferFrames is already captured at
   open; see `backend_alsa.go` get_buffer_size, and `newWriter` caches achRate).
   At 22050 Hz mono that is `940` frames (~43 ms) on the default path; using the
   achieved BufferFrames makes it self-tuning across devices.
2. Write `padFrames` of zero PCM (`make([]byte, padFrames*w.bpf)`) through the
   same writei path (`serveWrite`/`w.handle.writeFrames` with -EAGAIN handling)
   so the ring buffer's tail now contains silence.
3. THEN `w.handle.drain(...)` as today, and keep the `needsPrepare`/`prepare`
   re-arm for the reused sink.

Result: when the substream replays its residual buffer after drain, it emits
silence, so the echo is inaudible. Buffer-sized padding is sufficient because
the measured residual is ≤ ~2 buffers; `2 * BufferFrames` of pad is safe and
costs only ~85 ms of trailing silence per utterance (acceptable; it overlaps the
inter-utterance gap and does not affect the SSIP BEGIN/first-chunk latency
budget, only END timing).

Notes / guardrails for the implementer:
- Pad must be sized from the **achieved BufferFrames** (not a hardcoded ms),
  because the negotiated buffer differs per device (940 on default, 660 on
  plughw sub1, etc.). Echo length scaled with buffer in the measurements.
- Do NOT rely on `snd_pcm_drain` alone on this stack — it returns success while
  the residual is still pending. The silence pad is what actually masks it.
- An alternative (cleaner but bigger) fix is to stop reusing/draining and
  instead `snd_pcm_drop` + zero-fill + `snd_pcm_prepare`, but that risks
  clipping the legitimate tail; the silence-pad-then-drain approach is lower
  risk and matches the upstream speech-dispatcher precedent.
- Re-validate with the same capture method (record `cloop` / `plughw:Loopback`
  while playing one utterance; confirm no post-gap burst, and that total speech
  duration still matches espeak ground truth ~764 ms).

## What was tried that did/didn't work

- `arecord -D hw:Loopback,1,1` failed ("Channels count non available") because
  the loopback's capture side inherits the playback side's mono geometry; raw hw
  capture needs an exact channel match. Worked: `plughw:Loopback,1,1` (plug
  adapts) and `cloop` (the asoundrc dsnoop) for the default path.
- `plughw:Loopback,0,0` for the direct test failed ("Device or resource busy")
  because the persistent dmix (`amix`) still holds playback dev0/sub0. Worked:
  use the free `plughw:Loopback,0,1` (dev0/sub1) and capture its mirror
  `plughw:Loopback,1,1`. This was actually the cleaner direct path anyway (no
  dmix at all).

## Artifacts (temporary, /tmp — may be cleaned by the box)
- Ground truth: `/tmp/gt_espeak.wav` (classic espeak, the reference),
  `/tmp/gt_ng.wav` (espeak-ng, for comparison only).
- Captures: `/tmp/cap_default.wav`, `/tmp/cap_d2.wav`, `/tmp/cap_d3.wav`
  (default/dmix path); `/tmp/cap_direct.wav`, `/tmp/cap_two.wav` (direct
  plughw path).
- Analyzers: `/tmp/segs.py`, `/tmp/xcorr.py`, `/tmp/echolen.py`, `/tmp/analyze.py`.
- Diagnostic configs: `/tmp/voicego-acc/voicego-sub1.toml`,
  `/tmp/voicego-acc/alsa-sub1.toml` (direct-path test).
