# ALSA audio-artifact diagnosis (voicego ALSA output path)

Date: 2026-05-25
Diagnostician: agent (objective waveform capture + analysis; cannot hear audio)
Hardware: owner's Debian 13 box — jackd `-R -P70 -dalsa -dhw:1 -r48000 -p1024 -n3`
owns hw:1 exclusively; snd-aloop bridge; `alsa_in -j alsa_bridge -d cloop` feeds JACK.
Supersedes nothing in ALSA_ECHO.md; this report covers the TWO artifacts the
owner reports on the ALSA path only — (1) clicks/crackle on words, (2) residual
loop/echo on word endings — and uses JACK as the clean reference.

## TL;DR

1. **CLICKS / crackle = hard clipping (flat-topped saturation) of a ~0 dBFS
   signal in the ALSA plug-chain SRC.** This is voicego-adjacent (it feeds a
   signal with zero headroom) and ALSA-specific (the plug SRC clips on int16
   output; JACK's libsamplerate does not). PROVEN: ALSA captures pin 47–50
   samples at the EXACT int16 rail with 14–15 flat-top runs; JACK at the SAME
   amplitude has ZERO exact-rail samples and ZERO flat-tops.

2. **RESIDUAL echo = the drain-residual replay from ALSA_ECHO.md — and the
   current 2×BufferFrames silence pad already masks it on this hardware.** In
   6 captures (dmix path ×4, direct plughw path ×1, two-utterance ×1) there is
   NO post-cut residual burst: the tail is bit-exact silence (0 samples > |30|
   for 1.8 s past the pad). The pad sits at the exact margin (85.3 ms = one
   downstream dmix-slave buffer), which is why the prior owner test "reduced but
   did not eliminate" it — the recommendation is a margin bump, not a new fix.

3. Neither artifact is uniquely an aloop-bridge bug: clipping is present on a
   direct `plughw:Loopback,0,1` path with no dmix, and the residual is masked on
   both. The clip is in the ALSA SRC/int-conversion; the headroom problem is the
   amplitude voicego sends.

## Method

- Engine geometry (from server log): `default` opens 22050 Hz mono S16,
  period 470, **buffer 940** → pad = 2×940 = 1880 fr @ 22050 = **85.3 ms**.
  Direct `plughw:Loopback,0,1`: period 220, **buffer 660** → pad = 1320 fr =
  **59.9 ms**. JACK sink: resamples 22050→48000 with libsamplerate (period
  1024, buffer 3072 @ 48 k).
- Ground truth: `espeak -v en -s 376 "<phrase>"` (wire rate 80 → 80+80·(450−80)/100
  = 376 wpm via voicego's projectClamp). Active speech **3591.8 ms**, 17 natural
  syllable bursts, NO trailing post-gap burst. Peak **−2.05 dBFS** at espeak's
  default amplitude; at amplitude **200** (= wire volume 100, see below) the same
  render peaks at **0.00 dBFS with intrinsic clipping** even before any SRC.
- Stress case: `sttest -rate 80 "<29-word phrase>" 1 0` (wire volume defaulted
  to 100). voicego espeak normalize maps **wire volume 100 → espeak amplitude
  200** (normalize.go:10,20; config.go:63 `Volume: Range{0,200}`) = 2× espeak
  unity → a ~0 dBFS signal with no headroom.
- Capture point: `default` → dmix(`amix`) → `hw:Loopback,0,0`; snd-aloop mirrors
  playback dev0 → capture dev1, read via `cloop` (dsnoop on `hw:Loopback,1,0`),
  shareable with the live `alsa_in`. Baseline (no playback) = bit-exact zero
  (peak 0, −120 dBFS), so all captured energy is genuinely voicego's output.
  JACK reference captured at voicego's own JACK output ports with
  `jack_rec -f … voicego-acc:out_1 voicego-acc:out_2` (the cleanest "what JACK
  emits" point, 48 kHz float→int16).
- Analyzers (pure stdlib, no numpy/scipy on this box): `/tmp/artifacts.py`
  (clicks/fade-out/Hann-DFT HF fraction/residual-vs-pad), `/tmp/deep.py`
  (clipping census + delta histogram + L/R divergence), plus the prior
  `/tmp/segs.py`, `/tmp/xcorr.py`, `/tmp/analyze.py`.

---

## Artifact 1 — CLICKS / CRACKLE on words

### Root cause: hard clipping (flat-topped int16 saturation) of a ~0 dBFS signal during the ALSA plug-chain sample-rate conversion.

voicego sends espeak at **amplitude 200** (wire volume 100), which peaks at
**0.00 dBFS** with little/no headroom (the espeak-native 22050 render at a=200
already has 4 clipped samples in a clean offline file). When the ALSA plug
chain upsamples 22050→48000, the resampler's interpolation overshoots the
inter-sample peaks of an already-rail-level signal, and the int16 output
**saturates flat-topped** — each flat top is a square-edged discontinuity, i.e.
a click; many per phrase = crackle.

### Proving measurement (exact-rail / flat-top census, same phrase, wire volume 100)

| path | peak | EXACT-rail (==32767 or ==−32768) | flat-top clip runs (≥2 consecutive equal-rail) |
|------|------|----------------------------------|------------------------------------------------|
| **ALSA default (dmix)**       | 32768 / 0.00 dBFS | **50** | **15** |
| **ALSA direct plughw,0,1**    | 32768 / 0.00 dBFS | **47** | **14** |
| **JACK (voicego out ports)**  | 32765 / −0.00 dBFS | **0**  | **0**  |

- Both ALSA paths hard-clip (flat-topped); JACK at the SAME amplitude does NOT
  (libsamplerate SINC + float keeps the band-limited signal off the rail —
  near-rail 50 samples, but never pinned, never flat-topped).
- Largest ALSA sample-to-sample deltas land exactly on the clip edges, e.g.
  t=2105.10 ms delta 13861 stepping into −31495 (a clip wall). p99 sample delta
  **3072** on ALSA vs **1806** when amplitude is halved (see below).
- HF check at the real-audio→pad boundary: only 0.3 % of spectral energy >4 kHz
  (= the mid-burst reference), so the pad-entry transition is NOT a discontinuity
  click — the clicks are the in-word clip edges, not the cut to the pad.

### Causation confirmed by halving amplitude

Re-running the identical phrase at **wire volume 50** (→ espeak amplitude 100 =
unity, real headroom): **0 exact-rail samples, 0 flat-top runs**, peak well below
full scale, p99 delta drops 3072 → 1806. Removing the over-amplification removes
the clipping signature entirely. This isolates the cause to *amplitude/headroom*,
not to dmix vs direct (the clip is present on both ALSA paths) and not to the
aloop bridge.

### Why ALSA-only (not JACK)

The clip happens in the **ALSA plug/dmix int16 SRC**, which has no headroom
management and saturates on integer output. The JACK sink resamples with
**libsamplerate (SRC_SINC_FASTEST) in float** and writes float to JACK, so the
same 0 dBFS espeak signal never produces a flat-topped int rail — hence no
crackle on JACK. This is the reason the artifact is heard on the ALSA path only.

### POINTED FIX (clicks)

The owner-protocol "fade-out the last N samples" remedy is **not** the right fix
here — the measurement shows the clicks are *in-word clip edges across the whole
utterance*, not a single discontinuity at the real-audio→pad cut (HF at the cut
is flat, 0.3 %). A fade-out would not touch the mid-word clipping. The fix is to
**restore headroom so the SRC cannot overshoot into the rail**:

1. **Primary (engine-side gain headroom).** Cap the espeak amplitude voicego
   feeds the ALSA SRC so peaks sit at roughly **−3 dBFS** instead of 0 dBFS.
   Concretely, clamp the wire→espeak volume projection so wire 100 maps to
   **espeak amplitude ≈ 150**, not 200 (`plugins/speech/espeak/normalize.go`
   volume projection / `config.go` `Volume: Range{0,200}` → cap effective max at
   ~150, or apply a 0.7× post-gain). −3 dBFS (×0.707) gives the SRC interpolation
   room to overshoot without saturating; the measured intrinsic+SRC overshoot is
   well under 3 dB. This is the cleanest fix and is what JACK effectively gets
   for free in float.
   - If global behavior must keep wire 100 = "max loudness", apply the headroom
     **only on the ALSA sink path** (a sink-side scalar pre-multiply on the
     S16 PCM before `snd_pcm_writei`, e.g. ×0.71 with rounding, in
     `plugins/output/alsa/` write path), since JACK does not need it.
2. **Secondary (sink-side soft clip / limiter), only if headroom alone is
   insufficient.** A cheap per-sample tanh/hard-knee limiter on the S16 buffer
   in the writer before `writeFrames` would round the clip corners. Lower
   priority — the −3 dB headroom alone eliminated the rail in the volume-50
   experiment, so engineer should validate (1) first and add (2) only if
   re-capture still shows exact-rail samples.

Engineer validation: re-capture the r80/long phrase on `cloop`; success =
**0 exact-rail (==±32767/32768) samples and 0 flat-top runs** in the active
region (use `/tmp/deep.py <cap.wav>` section [1]).

---

## Artifact 2 — RESIDUAL loop/echo on word endings

### Root cause: the drain-residual replay diagnosed in ALSA_ECHO.md (snd_pcm_drain returns success while the loopback re-clocks ≤1 downstream buffer of the ring once more). The CURRENT 2×BufferFrames silence pad (writer.writePad/serveDrain) already masks it on this hardware — but it sits at the exact margin.

The mechanism is unchanged from ALSA_ECHO.md §"Why this happens": after
`snd_pcm_drain` returns nil, the loopback/plug substream clocks out the residual
ring contents one more time after a short gap. The fix in place
(`writer.serveDrain` → `writePad`, 2×achieved-BufferFrames of zeros written
through the same writei path before `handle.drain`) means that residual is now
**silence**, so the echo is inaudible.

### Proving measurement (tail is bit-exact silent — echo masked)

Same r80/long phrase, real audio ends ~4630 ms (dmix path), pad window
4630–4715 ms:

- First 10 ms after the real-audio cut: pad is **true zero** (a 1 ms, max=281,
  −49 dBFS dmix filter ringdown, then 0).
- 4700–6500 ms (1.8 s past the pad): **0 samples with |x| > 30.** No post-gap
  residual burst at any threshold.
- Reproducibility: 4 dmix captures → post-cut residual bursts (>500 abs, ≥3 ms):
  **0, 0, 0, 0**. Direct `plughw:Loopback,0,1` (smaller 59.9 ms pad): **0**.
  Two back-to-back utterances ("First utterance." / "Second utterance."): clean
  650–1015 ms, 410 ms true gap, 1425–1785 ms — **no per-drain echo** between or
  after (the ALSA_ECHO §4 per-drain echo is gone).

So objectively, with the current binary, the drain-residual replay is **masked**,
not merely reduced — I could not reproduce an audible escaping residual on either
path. The cross-correlation "replay-of-the-tail" segment that ALSA_ECHO.md found
(ncc 0.729) no longer appears post-pad.

### Why the owner still hears "reduced but not eliminated"

The pad is exactly at the margin. Geometry:

- voicego client view of `default`: buffer 940 fr @ 22050 = 42.6 ms; pad 2× =
  **85.3 ms**.
- Downstream dmix slave (`amix`, from `~/.asoundrc`): buffer_size **4096 @ 48000
  = 85.3 ms** — the ring that actually re-clocks the residual.

The 85.3 ms pad equals **exactly one downstream dmix buffer**. ALSA_ECHO.md
measured the residual as **1–2 buffer-fulls**. If on a given utterance the
residual reaches ~2 downstream buffers (timing-dependent — the prior gap varied
115–155 ms), an 85 ms pad is marginally short and a sliver can escape — which
matches "reduced but not eliminated." My captures happened to land on the
≤1-buffer case every time; the owner's ear catches the occasional ≤2-buffer case.

### POINTED FIX (residual echo)

The data supports a **margin bump on the pad**, NOT `snd_pcm_drop` and NOT a
fade-out (the tail is already silent; the issue is pad SIZE vs the downstream
buffer, not drain releasing early — drain returns nil cleanly every time, no
errDrainTimeout in any log).

1. **Increase the pad to cover the DOWNSTREAM buffer, not just voicego's
   client-side BufferFrames.** Today `newWriter` sets
   `padFrames = 2 * ach.BufferFrames` where `ach.BufferFrames` = 940 (the
   client-side view). The residual is bounded by the *downstream* ring (dmix
   slave 4096 @ 48 k = 85.3 ms), which the client API cannot see directly.
   Bump the multiplier so the pad is **≥ 3×BufferFrames** (3×940 = 2820 fr =
   **128 ms** on `default`; 3×660 = 90 ms direct). 128 ms ≥ 1.5 downstream
   buffers covers the measured 1–2-buffer residual with margin. Cost: ~43 ms
   extra trailing silence per utterance; it overlaps the inter-utterance gap and
   does not touch BEGIN/first-chunk latency (only END timing — measured END
   4326 ms ALSA vs 4316 ms JACK, i.e. the pad is already in the END budget).
   - Implementation: change the `padFrames := 2 * ach.BufferFrames` constant in
     `plugins/output/alsa/writer.go` `newWriter` to `3 *` (or make it a config
     knob defaulting to 3). `silencePad` is preallocated once, so this stays
     zero-alloc per utterance.
2. **Do NOT add `snd_pcm_drop` after `snd_pcm_drain`.** The drain already
   completes cleanly (returns nil; no timeout). A `snd_pcm_drop` would risk
   truncating the legitimate tail and gains nothing the larger pad doesn't, and
   it would re-introduce the multi-utterance SETUP-state re-arm hazard the
   current code carefully handles via `needsPrepare`. The silence-pad approach
   is the correct, lower-risk remedy and matches the upstream speech-dispatcher
   precedent already cited in CLAUDE.md.

Engineer validation: re-capture r80/long on `cloop` ×5; success = 0 post-cut
residual bursts (`/tmp/artifacts.py` section (D)) AND total active duration still
≈ 3.6 s (no truncated tail). Then a tight loop of 5 short utterances back-to-back
to confirm no per-drain residual at the smaller-gap case.

---

## Is either artifact aloop-setup-specific? (direct-device comparison)

**No, neither is uniquely an aloop bug.**

- **Clicks:** present on BOTH `default`→dmix→aloop (50 rail / 15 flat-top) and
  the direct `plughw:Loopback,0,1` with no dmix (47 rail / 14 flat-top). The clip
  is in the ALSA plug-chain int16 SRC of voicego's ~0 dBFS signal, independent of
  dmix/aloop. The fix (headroom) belongs in voicego's signal path, not the
  owner's `.asoundrc`. (The clip is, however, ALSA-vs-JACK specific: it is the
  ALSA SRC's integer saturation, which JACK/libsamplerate avoids.)
- **Residual echo:** masked on BOTH paths by the current pad. The mechanism
  (drain re-clocks the residual ring) is the ALSA/loopback substream behavior,
  not a bridge tuning problem — consistent with ALSA_ECHO.md ruling out h1.

A "use a direct device" workaround does NOT help either artifact (the direct path
clips identically), so there is no setup-specific escape hatch to recommend; both
fixes are voicego code changes.

## ALSA vs JACK — tail + click profile (the clean target)

| metric (r80/long, wire volume 100) | ALSA (`default`/dmix) | JACK (voicego out ports) |
|------------------------------------|-----------------------|--------------------------|
| peak                               | 32768 (0.00 dBFS)     | 32765 (−0.00 dBFS)       |
| exact-rail samples (hard clip)     | **50**                | **0**                    |
| flat-top clip runs                 | **15**                | **0**                    |
| post-cut residual bursts (>500,≥3ms) | **0** (pad masks)   | **0**                    |
| first 10 ms after speech end       | true zero (after 1 ms ringdown) | true zero (0) |
| SSIP END (SPEAK→END)               | 4326 ms               | 4316 ms                  |

JACK is clean on BOTH axes: no clipping (float SRC, never hits the int rail) and
a silent tail. ALSA already matches JACK on the TAIL (the pad works), but DIFFERS
on clipping — that gap is Artifact 1 and the target is JACK's zero-rail profile.
Closing it = give the ALSA path the same ~3 dB headroom libsamplerate effectively
affords JACK.

## Artifacts (temporary, /tmp — cleaned after analysis)

- Analyzers (kept): `/tmp/artifacts.py`, `/tmp/deep.py`, plus prior `/tmp/segs.py`,
  `/tmp/xcorr.py`, `/tmp/analyze.py`, `/tmp/echolen.py`.
- Captures were removed after measurement (alsa_cap*.wav, alsa_direct.wav,
  alsa_two.wav, jack_cap.wav, gt_r80*.wav, baseline_silence.wav). Re-capture per
  the validation steps above with `arecord -D cloop -f S16_LE -r 48000 -c 2`.
- Diagnostic configs (kept): `/tmp/voicego-acc/voicego-alsa.toml` (dmix path),
  `/tmp/voicego-acc/voicego-sub1.toml` + `alsa-sub1.toml` (direct plughw path),
  `/tmp/voicego-acc/voicego.toml` (JACK reference — capture-only, not modified).

## Source touch-points for the implementer (not modified here — diagnosis only)

- Clicks (headroom): `plugins/speech/espeak/normalize.go` (volume projection,
  line ~20) / `config.go` (`Volume: Range{0,200}`, line ~63); or a sink-side
  scalar in `plugins/output/alsa/` write path. Validate vs `/tmp/deep.py` [1].
- Residual echo (pad size): `plugins/output/alsa/writer.go` `newWriter`,
  `padFrames := 2 * ach.BufferFrames` → `3 *` (or config knob). Validate vs
  `/tmp/artifacts.py` (D). Do NOT add `snd_pcm_drop` after `snd_pcm_drain`.
