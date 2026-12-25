# piper × ALSA mild crackling — root cause and fix (2026-12-25)

## Verdict

**Root cause confirmed (offline, real libsamplerate 0.2.2):** the ALSA
Variant-C front-stage resampled S16→S16 *before* the anti-clip headroom, and
libsamplerate's float→S16 conversion (`src_float_to_short_array`,
`plugins/output/alsa/src_real.go:219,258`) clamps inter-sample overshoot at
±full scale. The downstream −3 dB headroom (`applyHeadroom`) attenuated the
already flat-topped signal but could not undo the clipping. On a hot 16 kHz
piper-like signal the old order pinned 1112 SRC output samples at the int16
rail; the fixed order (headroom before SRC) had 0 rail samples.

Confidence: high for the mechanism; owner ear check still needed for audibility
on real hardware and for piper's actual PCM distribution (no piper capture
existed; synthetic "piper-like" input was used).

## Measurements (real SINC_FASTEST, 16000→48000, headroom 3 dB, Q15 mul 23198)

`go test -count=1 -tags alsa_real -run TestSRCRealHeadroomBeforeResampleAvoidsClamp -v ./plugins/output/alsa`

| signal (16000 frames) | old order: SRC rail samples / runs | old final peak | new order peak | new rail | diff >1 LSB | recovered samples | SNR old vs new |
|---|---|---|---|---|---|---|---|
| piper-like clipped harmonics + full-scale fricative bursts | 584 pos + 528 neg / 323 runs | 23198 (1112 at scaled ceiling) | 31751 | 0 | 1092 | 1092 | 39.1 dB |
| hard-clipped sine (220 Hz, 2.5×) | 9501 + 8400 / 5034 runs | 23198 | 23544 | 0 | 14623 | 15600 | 54.1 dB |
| full-scale sine (440 Hz) | 41 + 0 / 0 runs | 23198 | 23206 | 0 | 1 | 1 | 91.3 dB |

The full-scale sine control shows why only hot/clipped inputs suffer: a
smooth band-limited sine barely overshoots, whereas clipped/transient-rich
input (piper-like) overshoots heavily and gets flat-topped by the S16 clamp.

Full writer pipeline on ALSA `null` PCM (`TestRealWriterHeadroomBeforeResamplerPipeline`):
captured device-rate audio matches the headroom-then-resample reference
byte-for-byte (body 47940 frames + 60-frame flush tail = 48000 frames), peak
31751 vs old-order 23198, max sample diff 8554, 1092 samples differ >1 LSB;
old-order raw SRC clamped 1112 samples at the rail. The 60-frame flush tail
peak is 23299 and is written without a second headroom scale.

## Fix

- `plugins/output/alsa/writer.go:519` — `serveWriteResampled` now calls
  `applyHeadroom(pcm)` **before** `resampler.process`; after resampling the
  device-rate PCM goes straight to `serveWrite`. With a nil or identity
  resampler this produces the same bytes as the old post-resample scale
  (bit-exact; pinned by `TestWriterIdentityNoResampleBitExact`).
- `plugins/output/alsa/writer.go:790` — `serveDrain` no longer applies
  `applyHeadroom` to the flushed resampler tail; the tail is already derived
  from the pre-scaled input, so scaling it again would double-attenuate it
  (covered by the real pipeline test, tail peak 23299 vs ~16490 if double-scaled).
- Comments updated in `alsa.go`, `config.go`, `headroom.go`, `src.go`,
  `src_real.go`, `writer.go`; no F32LE/adapter contract change (F32LE is still
  normalized to S16LE in the adapter before the writer).

## Regression tests

- `plugins/output/alsa/piper_crackle_real_test.go` (`alsa_real`):
  `TestSRCRealHeadroomBeforeResampleAvoidsClamp`,
  `TestRealWriterHeadroomBeforeResamplerPipeline` (real libsamplerate + ALSA
  `null` backend; headless, no hardware).
- `plugins/output/alsa/piper_crackle_stub_test.go` (`!alsa_real`):
  `TestWriterAppliesHeadroomBeforeResampler` (deterministic overshoot-and-clamp
  fake resampler; ordering, bypass, and no double-scaled tail) and
  `TestWriterIdentityNoResampleBitExact` (identity path bit-exact with
  headroom_db 0 and default).

## Verification

- `make gate`: **passed** (exit 0) — build, test, vet, fmt-check,
  plugin-contract, ctest, real-headless-tests (alsa/jack/pipewire),
  clean-tmp-regression, systemd-units, real-backend builds + verify-ldd
  (voicegod links no TTS/pipewire; libasound/libjack/libsamplerate present),
  whole-tree REAL_TAGS build.
- ALSA real-tag suite: `go test -count=1 -tags alsa_real ./plugins/output/alsa`
  passed; default stub suite passed.
- One earlier gate run hit an unrelated flake in `internal/dispatch`
  (`TestArbiterWedgedOpContainment`, timed out under full-tree parallel load);
  it passes standalone and on the subsequent full gate. No libasound/live
  audio device was used.

## Residual uncertainty

- Synthetic piper-like signal, not a real piper model capture; piper's own
  float→S16 clamp at ±1.0 (`cmd/voicego-engine-piper/engine.go:833-884`) is
  upstream and cannot be undone by sink headroom.
- Owner ear verification on real ALSA hardware remains desirable; native
  PipeWire path (float resampling) was already clean and is unaffected.
- Live ALSA loopback capture was not run (offline reproduction was
  deterministic and no hardware was touched).
