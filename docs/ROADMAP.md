# Roadmap — voicego post-v2

Phase 5 watchlist. Tracked items deferred from the v2 release (tagged
`voicego-phase4-pivot-complete`). Each item has the data that motivates
it; none are blockers for v2.

---

## piper × ALSA mild crackling

Surfaced at 4.14 ear sign-off (2026-05-29).  Owner heard light crackles
on the piper engine through the ALSA sink only; the other three engines
on ALSA were clean and ALL four engines on JACK were clean.  Non-blocking.

Likely root-cause space (not diagnosed yet):

- piper is the only 16 kHz engine in the fleet; espeak-ng / rhvoice /
  classic emit 22050 / 24000 / 22050 respectively.  The Variant C
  libsamplerate front-stage on ALSA does the 16000 → 48000 ratio
  only for piper.
- The ALSA −3 dB headroom (Phase-2 fix for int-SRC clipping at 0 dBFS)
  may not be enough for piper's waveform peaks specifically.  The VITS
  output distribution differs from a vocal-tract synthesiser.
- The float32 → S16LE conversion in the chunker's emit path clamps to
  ±1.0; piper output may saturate close to the rail for some sentences,
  and the int rounding leaves audible artefacts after upsampling.
- The 65536-frame SRC working buffer is one-shot per Open; nothing about
  4.14.1 / 4.14.2 should regress audio quality, but the larger buffer
  changes filter-state behaviour at chunk boundaries and is worth
  ruling out.

Fix candidates to explore in Phase 5:

- Bump the ALSA headroom default from −3 dB to −6 dB on piper only
  (per-engine ALSA override).
- Peak-normalise float32 in the SDK chunker before the S16LE conversion.
- Move the SRC step (engine-side pre-resample to 22050 or 48000, so the
  ALSA front-stage is a 1:1 or 22050:48000 ratio like the other engines).
- Measure piper PCM at the chunker boundary — is the clipping in the
  float, in the S16, or after the SRC?  Capture and look at samples.

---

## Path A — piper engine off sherpa-onnx-go

4.14.2 research established: the per-piper-sentence chunk size is upper-
bounded by sherpa-onnx-go's `GenerateWithCallback` firing once per
sentence-batch.  The SDK chunker (Path C, 4.14.2) fixed the wire shape,
but the engine still synthesises an entire sentence before the first
sample appears.  For long sentences this is a real first-chunk latency.

A piper-project `export_onnx_streaming.py` exists (encoder.onnx +
decoder.onnx, mid-sentence streaming, reference C++ consumer
`marty1885/paroli`).  Sherpa does not expose it.  Switching the piper
engine off sherpa-onnx-go onto direct onnxruntime cgo (or vendoring
paroli) would enable mid-sentence streaming and shrink the worst-case
first-chunk latency below the current ~68 ms-at-NumThreads=4 number.

Effort: multi-week (new bundle format, dependency swap, new catalog
scan path, model conversion pipeline).  Latency-optimisation project,
not a bug fix.  Not on the critical path for the existing four engines.

---

## sink MaxChunkFrames default 65536 → 8192 tightening

After Path C, the SDK chunker guarantees every AudioChunk on the gRPC
stream is at most ~441 frames at 22050 Hz (the §2.2 20 ms target).
Sink `MaxChunkFrames` is therefore defense-in-depth — a backstop for
a hypothetical non-conforming third-party engine that bypasses the SDK
chunker.  The shipped value (65536) was tuned in 4.14.1 before Path C
landed; the smaller value (8192) would still cover every conforming
engine and shrink the SRC working-buffer scratch ~8×.

Risk: a non-conforming engine that emits chunks > 8192 frames would hit
the same 502 the 4.14.1 ceiling was designed to absorb.  In practice
every conforming SDK-based engine is safe; only a custom engine that
talks gRPC directly without the SDK is at risk.

Phase 5 task: measure the resident-memory saving on the real ALSA/JACK
configs and decide whether the smaller default + a clearer error
message on overflow is worth the change.

---

## voicegofactory.py — Orca plugin

voicego is an SSIP-compatible TTS server, but Orca on the owner's stack
talks to speech-dispatcher via its native Python plugin model.  Today
the operator points speech-dispatcher at the voicego socket; that works
for any SSIP client.  The Orca integration would be cleaner with a
dedicated `voicegofactory.py` plugin that lives under
`contrib/orca/` and registers voicego as a first-class Orca speech
output.  Reference implementation exists at
`contrib/orca/voicegofactory.py` already — Phase 5 task is to align it
with the v2 wire (no SSIP changes — voicego v2 preserves the wire byte-
for-byte vs Phase 3) and document the install.

---

## v2.1.0 candidate — Wire code canonicalization

Align voicego's 4xx COULDNT_SET_* code family with upstream
speech-dispatcher's 3xx codes. Full divergence inventory in
docs/WIRE_DIVERGENCES.md.

Discussed in v2.0.2 amend review (after voicego-orca Gate 4
diagnostics revealed the pre-existing divergence).

Decision pending: hard rename vs compatibility flag.

---

## Process notes

Phase 5 has no fixed date; items land as they become real (e.g. an
operator hits the piper-ALSA crackle and files a bug, or someone has
the bandwidth to do the piper rewrite).  Each Phase-5 item that lands
gets its own commit on master, no v3 branch.  When a coherent set of
Phase-5 items has shipped, a `voicego-phase5-complete` tag follows the
same pattern as Phase 2 / Phase 3 / Phase 4.
