# Roadmap — voicego post-v2

Phase 5 watchlist. Tracked items deferred from the v2 release (tagged
`voicego-phase4-pivot-complete`) plus the backlog and explicit non-goals from
the 2026-12-19 master/platform anamnesis
(`docs/reports/2026-12-19-master-anamnesis-and-plan.md`,
`docs/reports/2026-12-19-platform-anamnesis.md`). Each item has the data that
motivates it; none are blockers for v2.

Landed since the original post-v2 notes: bounded per-triple queue with aging
and scoped STOP/CANCEL (ADR-0002), per-module Output Arbiter and optional sink
device events (ADR-0001, ADR-0006), supervision hardening / systemd
integration (ADR-0003, ADR-0004), latency/bench gates and startup sink prewarm,
SSIP conformance wave G1/G8/G10/G11/G12/G14 and engine parameter wave
G2–G6/G13 over ProtocolMinor 2, Go 1.26.12 toolchain upgrade, hybrid PQC mTLS
negotiation test, deterministic SBOM (`make sbom`), pinned govulncheck
(`make vuln`), manual PGO workflow (`make pgo`), GitHub Actions CI
(`.github/workflows/ci.yml`, validated locally only), and release packaging:
prebuilt `.deb` + tarball artifacts, `install.sh`, UPX-packed executables,
bundled piper libraries, packaged configs (`configs/release/`) and systemd
user units, all-engine graceful exclusion with default-engine fallback,
`voicegod -version`, `docs/INSTALL.md`, and the GitHub release pipeline
(`.github/workflows/release.yml`, authored and validated locally only). This
file lists what remains.

---

## Explicit non-goals and decisions

- **D-Bus Spiel (`org.freedesktop.Speech.Provider`) — non-goal for v2.** The
  old `internal/spiel` stub was removed; SSIP over a UNIX socket is the
  supported wire (SPEC §2.1). Revisit only if desktop Spiel/AT-SPI demand
  justifies a SPEC change and a real provider implementation.
- **Zero-downtime restart / live session and engine handoff — non-goal.**
  Restarts drop existing connections and in-flight speech; supported upgrade
  is systemd socket activation + bounded graceful drain, with clients
  reconnecting (ADR-0005).
- **Sinks and transports as subprocess plugins — out of scope.** They stay
  in-process behind plugin-ready interfaces for real-time timing
  (`docs/ARCHITECTURE_V2.md`); the v2 engine boundary is the plugin boundary.
- **GPU execution providers — not planned.** The shipped engines run on CPU;
  piper/onnxruntime CPU inference is the supported path.
- **Wire protocol changes to SSIP Layer 1 — out of scope**, except the
  documented divergences and additive codes in `docs/WIRE_DIVERGENCES.md`.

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

`contrib/orca/voicegofactory.py` and `contrib/orca/orca-customizations.py`
now ship in-tree with install instructions (see `README.md` and
`contrib/orca/README.md`). Remaining Phase-5 work is upstream-quality review:
align the add-on with Orca 48/49+ compatibility matrices, preference UI
behaviour, voice-family metadata (`variant="none"`), and key/cap/punctuation
parity. Stock Orca can also use voicego through `SPEECHD_ADDRESS` with
upstream autospawn disabled.

---

## Wire code canonicalization — landed

The upstream 3xx/5xx COULDNT_SET_* numbering is now the default via
`[ssip] reply_code_profile = "upstream"`; the historical voicego 4xx family
is available as `"legacy"` for one release. Full divergence inventory and
mapping are in `docs/WIRE_DIVERGENCES.md` §1. No further decision is pending;
the legacy profile is a compatibility switch, not a separate wire mode.

---

## Backlog — native PipeWire/Pulse sink and audio device lifecycle

ALSA `default` may be pinned by a user `~/.asoundrc` (for example to internal
speakers) while WirePlumber's default sink is elsewhere; the shipped
`configs/outputs/alsa-pipewire.toml` (`device = "pipewire"`) follows the
WirePlumber default sink through `pipewire-alsa` (compatibility tier; verified
live 2026-12-19 at 220/660-frame period/buffer on the owner's host). Direct
JACK is the low-latency tier. There is no native PipeWire or Pulse sink.
Planned phases (platform anamnesis A-01/A-02/A-03/A-05):

1. Measure remaining PipeWire default-device-change behavior and underrun/xrun
   on the `device = "pipewire"` path; add a live PipeWire profile test.
2. Add `plugins/output/pipewire` (libpipewire) if the ALSA path proves
   unreliable or insufficient across distros; consider Pulse only with a
   concrete demand case.
3. Audio device lifecycle: node selection, default-sink follow, hotplug tests,
   JACK server-restart/reconnect (partially covered by ADR-0006 device events),
   fallback to ALSA, PipeWire-JACK validation.

---

## Backlog — engine pool / concurrency and piper streaming

- **Engine concurrency model:** `DESIGN_ENGINE_POOL.md` at the repo root (DESIGN ONLY) compares
  in-plugin goroutine pool (V1), in-plugin instance pool (V2), and host-side
  process pool (V3) for engines that are not reentrant (`SHARING_SHARED`).
  Implementation and approval are pending; no pool exists today.
- **piper streaming:** `Path A` above — move piper off sherpa-onnx-go onto
  streaming ONNX Runtime or vendored paroli to cut worst-case first-chunk
  latency. Multi-week effort; not started.
- Voice sharing/preload and cross-engine mixing policy remain open design
  questions.

---

## Backlog — CPU features / SIMD and profiling

From the owner backlog note in the master anamnesis (§5). The direction is
opportunistic CPU/vector acceleration with transparent fallback, but **only
after profiling evidence**:

1. Profile real synthesis (piper/espeak-ng/RHVoice) and multi-triple sink load
   with `perf record`; structural wins (sink ownership, bounded queue,
   first-chunk latency) came first and have landed.
2. Low-risk portable steps: collect a representative PGO profile and apply it
   per the `make pgo` workflow (no `default.pgo` is committed yet), verify
   ONNX Runtime/sherpa ISA flags, and evaluate `soxr` alongside libsamplerate
   if SRC shows up hot.
3. Only if profiling shows our own float32→S16LE conversion, normalization or
   resampling in the top: add runtime-dispatched SSE2/AVX2/AVX-512 (ARM
   NEON/SVE) kernels with scalar fallback, both tested. Avoid `-march=native`
   for distributed builds (SIGILL on older CPUs) and avoid hand-written SIMD
   for SSIP parsing/dispatch, which is not bandwidth-bound.

---

## Backlog — SSIP follow-ups and client compatibility

- `BLOCK` grouping and `332` in-block error gating (G7) — deferred; `BLOCK
  BEGIN`/`END` are ack-only.
- Behavioural `PAUSE`/`RESUME` and `704`/`705` events (G9) — deferred; scope
  parsing and acks are implemented.
- Full `HISTORY` operations (`GET LAST`, client/message lists, sorting,
  cursors) — currently `380`/`299`.
- `speechd.conf` migration tooling for `DefaultLanguage`/`DefaultModule`/client
  rules; client conformance matrix beyond the current Python/libspeechd tests.
- Equal-priority `TEXT`/`NOTIFICATION` preemption depends on `BLOCK` group IDs
  (see ADR-0002).

---

## Backlog — packaging, distribution and CI

Landed (v2.1.0 wave): prebuilt `.deb` and tarball artifacts, tarball
`install.sh` (per-user/`--system`/uninstall), packaged configs and systemd
user units, UPX-packed executables, bundled piper libraries, all-engine
graceful exclusion and default-engine fallback, `voicegod -version`, and
`docs/INSTALL.md`. Remaining:

- Packaging: man pages, shell completion, RPM/Arch packages, Flatpak,
  SELinux/AppArmor notes, systemd user vs system units, upgrade tests;
  arm64 release builds/UPX verification (release CI currently builds amd64
  only), third-party license/notice staging for bundled piper libraries, and
  `install.sh --system` custom-prefix handling (see
  `docs/reports/2026-12-20-reviewer-release-packaging.md`).
- CI hardening: run `.github/workflows/ci.yml` and
  `.github/workflows/release.yml` on hosted runners; drive `benchstat` in the
  regression runner (currently optional with a median fallback); schedule
  `make fuzz-smoke`; live `/live-test` systemd/JACK profiles; confirm the
  now-blocking CI `govulncheck` job on the first clean hosted run (`make vuln`
  is clean on the upgraded dependency graph); adopt `testing/synctest` in
  timer tests now that Go 1.26 is in use.

---

## Process notes

Phase 5 has no fixed date; items land as they become real (e.g. an
operator hits the piper-ALSA crackle and files a bug, or someone has
the bandwidth to do the piper rewrite).  Each Phase-5 item that lands
gets its own commit on master, no v3 branch.  When a coherent set of
Phase-5 items has shipped, a `voicego-phase5-complete` tag follows the
same pattern as Phase 2 / Phase 3 / Phase 4.
