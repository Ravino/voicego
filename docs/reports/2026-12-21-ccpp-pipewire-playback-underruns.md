# 2026-12-21 — Native PipeWire sink playback underruns / stutter with real TTS

**Scope:** `plugins/output/pipewire/` (C RT callback frame selection, optional
runtime version lookup, C test hooks/tests), `configs/{,release/}outputs/pipewire.toml`,
`docs/CONFIG.md`, `docs/adr/0011-native-pipewire-sink-dlopen.md`. No production
service, config, audio daemon, or installed `~/.local` file was modified or
signalled; no commit was made.

## TL;DR / root cause

The installed v2.3.2 release binary was built on the `ubuntu-22.04` release
runner (`.github/workflows/release.yml:112`) with `libpipewire-0.3-dev`
0.3.48 headers. The callback's only `pw_buffer.requested` handling was wrapped
in `#if PW_CHECK_VERSION(0, 3, 49)` (`backend_pipewire.go:448-452`), which
compiled to nothing against 0.3.48 headers. At runtime the host has PipeWire
1.4.2, where the graph requests 512 frames (~10.7 ms) per callback via
`pw_buffer.requested`, but the binary ignored that field and rendered
`d->maxsize / frame_bytes` = **12288 frames (98304 bytes = 256 ms)** per
callback instead.

The configured ring is `8 * 960 * 8 = 61440` bytes, rounded up to a
power-of-two = 65536 bytes (8192 frames = 170.7 ms at 48 kHz,
`period_frames=960`, `ring_periods=8`, `f32le`). Because
`12288 frames > 8192 frames` ring capacity, every RT callback drained at most
the whole ring (8192 frames) and padded the remaining 4096 frames with silence,
incrementing the underrun counter once. PipeWire only asks for another buffer
after consuming the 98304-byte chunk, so the callback cadence became ~256 ms:
one underrun per callback (~3.9/s), and effective audio throughput became
8192 frames / 256 ms = 32000 frames/s (2/3 realtime) — heard as choppy,
stuttered, "rubbery" speech with no disconnect or crackle. The ring/buffer
values themselves are sound once the callback renders the graph-requested
quantum; the bug was the compile-time-only header gate.

### Mechanism isolation (standalone C probe on the real session)

`/tmp/user/1000/voicego-test/diag/pwdiag.c` creates the same `pw_stream`
(48 kHz stereo f32le, `node.latency=960/48000`, ring 65536 bytes) and renders
either `requested` or `maxsize`:

- Using `requested`: `req=512`, `maxsize=98304` bytes (12288 frames),
  `frames=512`, callback `dt=10.7 ms`, 0 underruns, ring stays ~full.
- Forcing maxsize-only (what v2.3.2 effectively did): `frames=12288`,
  chunk 98304 bytes, callback `dt=255.9 ms`, `got=65536` from 65536-byte
  ring, **1 underrun per callback (8 in 2 s)** — identical to production.

## Fix

`plugins/output/pipewire/backend_pipewire.go`:

- Dlopen optional `pw_get_library_version` (present in 0.3.48 and 1.4.2),
  parse its version string and store `has_requested` per library entry when
  runtime >= 0.3.49. This decouples the `requested` field availability from
  build headers: a jammy-built release binary now honors `requested` on a
  newer runtime, and a modern-header binary will not read a shorter
  pre-0.3.49 `pw_buffer`.
- `vg_pw_buffer_requested`: with headers >= 0.3.49 uses `b->requested`; with
  older headers reads the documented ABI slot after `b->size` via memcpy,
  only when the loaded runtime reports >= 0.3.49.
- `vg_pw_select_frames`: if runtime supports `requested` and it is > 0,
  render `min(requested, max_frames)`; otherwise (old runtime or
  `requested == 0`) fall back to the next power-of-two of
  `req_period_frames`, capped by `max_frames` (never unconditionally
  `d->maxsize`; 1024 frames = 21.3 ms for the default 20 ms at 48 kHz).
- Ring/RT gate, priming/prefill, pause/resume, draining, cancel, device
  status and stall logic are unchanged. No new RT-path calls/allocs/locks;
  `pw_get_library_version` is called only during dlopen setup.
- Config defaults unchanged: with `requested` honored, default ring
  (65536 bytes) is comfortably filled and `latency_ms=20` / `ring_periods=8`
  remain appropriate. Docs/comments updated in
  `configs/outputs/pipewire.toml`, `configs/release/outputs/pipewire.toml`,
  `docs/CONFIG.md`, ADR-0011.

### Regression tests (headless)

Added to `plugins/output/pipewire/ctest_hooks_real_test.go` (+ helpers in
`ctest_hooks_real.go` and `#ifdef VOICEGO_PIPEWIRE_CTEST` hooks):

- `TestC_ProcessFramesHonorRuntimeRequested`: real-session shape
  (`max_frames=12288`, `period=960`, `requested=512`) must select 512, not
  12288; clamps requests larger than maxsize.
- `TestC_ProcessFramesFallbackWhenRequestedAbsentOrZero`: old-header/old-runtime
  or `requested=0` must select the next power of two of the period (1024 for
  960, 512 for 480/441), capped by max_frames — never unconditionally maxsize.
- `TestC_RuntimeVersionGateForRequestedField`: "0.3.48" false; "0.3.49",
  "1.4.2", etc. true; empty/garbage false.
- `TestC_LibraryVersionGateMatchesLoadedRuntime`: dlopen-loaded library's
  version string and `has_requested` flag agree.

Verified compilation and C tests against actual Ubuntu 22.04 0.3.48 headers
(extracted `libpipewire-0.3-dev`/`libspa-0.2-dev` 0.3.48 from
`build/tmp/pw0348` into scratch, `go test -overlay` replacing only the cgo
include paths).

## Live validation (isolated test daemon, real session default sink, real espeak-ng, Russian)

Setup: `scripts/start_test_daemon.sh` with own socket/pid/libexec/config under
`/tmp/user/1000/voicego-test/pwfix-live/`, real default sink (`target=""`),
`rate=48000`, `format="f32le"`, `latency_ms=20`, `ring_periods=8`,
`output_module="pipewire"`, real `voicego-engine-espeak-ng` built from the
same source, three short Russian utterances (45 / 360 / 19 chars, input PCM
43,372 / 323,702 / 18,838 bytes = 0.983 / 7.340 / 0.427 s of audio), 1.5 s idle
gaps between utterances. No production path touched.

| Build | Bytes in engine PCM (3 utts) | 701→702 wall (utts 1/2/3) | `sink_underruns_total` | WSNAP during long utt |
|---|---|---|---|---|
| v2.3.2 installed binary copy | 385,912 B | 1.421 / 11.292 / 0.806 s (~1.54x audio) | **50** | `read_space=2216/4264/2216/168/5800`; `bytes_in` +~522 KB per 2 s (~256 KB/s); `utter_frames` ~32k/s |
| fixed, host 1.4.2 headers | same | 1.068 / 7.422 / 0.508 s | **0** | `read_space=58536/60584/62632`; `bytes_in` +768,000 per 2 s (384 KB/s); `utter_frames` +96,000 per 2 s (48,000/s) |
| fixed, built with jammy 0.3.48 headers (release-style) | same | 1.060 / 7.423 / 0.507 s | **0** | `read_space=59560/63656/58024/63656`; 384 KB/s; 48,000 frames/s |

v2.3.2 log also showed `pipewire underrun module=voicego-pw-live count=1`
every ~250 ms continuously; both fixed builds emitted **zero** underrun WARN
lines and no device events. Expected playback is audio duration + ~80 ms
drain/trailing tail, matching the fixed 701→702 times.

## Test/gate commands and results

- `go test -count=1 ./plugins/output/pipewire` — PASS
- `go test -count=1 -tags pipewire_real ./plugins/output/pipewire` — PASS
- `go test -count=1 -tags pipewire_real,voicego_ctest -run '^TestC_' ./plugins/output/pipewire` — PASS (12 tests incl. 4 new)
- `go test -race -count=1 ./plugins/output/pipewire` — PASS
- `go test -race -count=1 -tags pipewire_real ./plugins/output/pipewire` — PASS
- `go test -count=1 -tags pipewire_real,voicego_ctest -overlay <jammy-0.3.48-headers> ./plugins/output/pipewire -run '^TestC_'` — PASS
- `make gate` (log: `build/gate-pwfix.log`): pure-Go gates passed (`go build ./...`,
  full `go test -shuffle=on ./...` including pipewire, `go vet`, `gofmt`,
  plugin-contract, ctest 3 suites ran / 1 skipped, real-headless 3/3,
  clean-tmp, systemd-units) and `verify-ldd` passed every buildable binary:
  `voicegod-ldd` has no TTS libs, no hard `libpipewire`, and audio CGO
  (`libasound`, `libjack`, `libsamplerate`); `voicego-engine-espeak-ng-ldd`
  links only `libespeak-ng`; piper links only sherpa-onnx/onnxruntime. Gate
  exited prerequisite-limited (**exit 3**, no violation) only because this host
  lacks `libespeak-dev`/`librhvoice-dev` (classic espeak ctest/linkage and
  rhvoice linkage skipped).

## Risks / open questions

- Runtime < 0.3.49 (old libpipewire without `requested`) now uses the bounded
  power-of-two fallback (1024 frames at 48 kHz/20 ms), headless-tested; a live
  smoke on an actual 0.3.48 runtime was not performed (would require replacing
  the host runtime library/session).
- Extreme PipeWire graphs with quantum larger than the ring (default 7680
  frames at 48 kHz = 160 ms; `clock.max-quantum` 8192 = 170.7 ms) could still
  require a larger `ring_periods` or lower max-quantum; not observed on the
  real session (requested=512). Ring sizing was not the v2.3.2 defect.
- The shipped v2.3.2 artifact remains buggy until a new release is built with
  this change and installed; production was intentionally not restarted.
