# 2026-12-25 — Phase-5 audio/SSIP backlog triage (ROADMAP)

**Scope:** read-only analysis of `docs/ROADMAP.md` Phase-5 audio and SSIP items
(lines ~350–385, ~452–472, ~507–535) plus ADR-0006/0008/0009/0010/0011/0016.
No source edits, no live audio/daemon contact. Goal: classify every remaining
item into **A** (light/config-only or low-risk small-batch candidate, ≤1–2 days
total for the batch), **B** (medium design+implementation), **C** (heavy,
needs an external environment/probe, or unclear demand), and propose what goes
into a 2.8-line debt release versus v2.9+.

**Evidence base:** code at `68cfd25` (`v2.8.4`); ROADMAP; ADR-0006/0008/0009/
0010/0011/0016; `ALSA_ARTIFACTS.md`; `docs/reports/2026-12-21-ccpp-pipewire-
playback-underruns.md`; `docs/reports/2026-12-23-test-engineer-piper-e2e.md`;
`docs/reports/2026-12-24-*-piper-streaming*`; CI workflows; ambient host check
(`speech-dispatcher 0.12.0` installed; no runs performed).

---

## 1. Classification summary

| # | Item | Class | Effort | Recommended line |
|---|---|---|---|---|
| 1 | Per-module underrun labels | **A** | 0.5 d | 2.8 debt batch |
| 2 | SIGHUP `auto` sticky reset/re-probe | **A** | 0.5 d | 2.8 debt batch |
| 3 | Dummy-`jackd` stop/restart/reconnect live validation | **A** | 0.5–1 d | 2.8 debt batch |
| 4 | Live private-PipeWire profile test in CI | **B** | ~1 d + CI env probe | v2.9 (optional `workflow_dispatch` first) |
| 5 | Configurable `auto` candidate order | **B** | 1–1.5 d | v2.9 |
| 6 | PipeWire default-sink hot-switch | **B** | 2–4 d + WirePlumber probe | v2.9 |
| 7 | Periodic (timer) `auto` re-probe | **B** | 0.5–1 d after #2 | v2.9 |
| 8 | PipeWire-JACK bridge validation | **C** | 1–2 d + external env | v2.9+ / owner environment |
| 9 | Hotplug tests (ALSA/PipeWire/JACK) | **C** | 2–4 d + virtual devices | later |
| 10 | piper × ALSA crackling (diagnose + evidence-based fix) | **B** (diagnostic spike A) | 1–2 d diag + 0.5–1 d fix + owner ear | v2.9 perf/audio line |
| 11 | Paused-lease suspension (ADR-0008 §2.8) | **C** | 1–2 engineer-weeks | v2.9+; revisit after ADR-0016 sinks |
| 12 | BLOCK grouping G7 (ADR-0009) | **B** (+G7 Q4 probe) | 3–5 d + 0.5 d probe | Q4 probe now; G7 v2.9+ |
| 13 | Full `HISTORY` operations | **C** | 1–2 weeks; low demand | not worth now |
| 14 | Client conformance matrix | narrow **A/B**; desktop **C** | 0.5–1 d narrow | stock-sd raw probe now/soon; desktop later |
| 15 | `speechd.conf` migration tooling | **C** | 1–2 d partial | not worth now (docs mapping at most) |
| 16 | Adjacent: `MaxChunkFrames` 65536→8192 | **B/C** | 0.5 d measure + change | later, measurement-gated |

---

## 2. PipeWire follow-ups (ROADMAP `docs/ROADMAP.md:463-465`)

### 2.1 Default-sink hot-switch — **B** (needs PipeWire/WirePlumber probe)

**Current state.** With `target = ""` (default), the stream connects with
`PW_STREAM_FLAG_AUTOCONNECT` and no target (`docs/adr/0011-native-pipewire-
sink-dlopen.md:36`, `plugins/output/pipewire/config.go:48-50`); PipeWire/
WirePlumber chooses the default sink at stream (re)connect time. There is no
registry/metadata listener that observes `default.audio.sink` changes and no
reconnect trigger on default change; an open stream normally stays linked to
the old node. ADR-0011 explicitly deferred "PipeWire target hot-switch on
default-sink change" (`docs/adr/0011...:102`). `EventSource` currently reports
device loss/reset and stream state/format changes only (`plugins/output/pipewire/monitor.go:102-148`).

**Gap / design needed.** Decide semantics: (a) an un-targeted stream follows
the new default between utterances (host sees an event, closes/reopens through
the arbiter so no mid-utterance switch occurs), or (b) document that a stream
pins its connect-time sink and requires SIGHUP/restart/reconnect. Option (a)
needs a PipeWire metadata/registry probe inside the C backend (read
`default.audio.sink` + change notification), a new event or reuse of
`EventDeviceReset`/`DeviceLost` semantics, arbiter/endpoint reopen, and a
private-PipeWire live test switching two null sinks with `wpctl set-default`.
Never switch mid-utterance (ADR-0010 no-mid-utterance rule).

**Risks.** PipeWire version policy differences (WirePlumber 0.4/0.5 metadata
keys), duplicate events vs stream state callbacks, active-lease disruption if
reopen is emitted while a lease holds audio, and a false "device lost" metric
increment if `EventDeviceLost` is abused. Should be `EventDeviceReset`-like or
a new additive event/stream follow policy.

**Verdict:** medium, needs a 1–2 h private-PipeWire probe before design; v2.9,
not the 2.8 debt batch.

### 2.2 Periodic/SIGHUP `auto` re-probe — split

**Current state.** `auto` candidate order is fixed (`pipewire → alsa → jack2 →
null`, `internal/dispatch/sinkroute.go:24-26`), expanded by endpoint
declaration order within a kind (ADR-0016 §2.7; `sinkroute.go:58-113`). Sticky
choice is keyed by source (`defaults`, `engine:<name>`, `request`) and updated
on boot probe/prewarm/acquire (`sinkroute.go:157-198,232-285,326-391`). Sticky
never re-probes until process restart (`docs/adr/0010-output-sink-routing.md`
§3/§4). SIGHUP reload (`cmd/voicegod/reload.go:242-455`) updates defaults and
engine routes via `UpdateDefaults` (`reload.go:400-409`) but output endpoint
files are pinned to the active include set and treated as restart-required
(`reload.go:708-725,915-918`); `Dispatcher.UpdateDefaults` does not touch
sticky (`internal/dispatch/dispatch.go:429-435`). So SIGHUP currently cannot
re-probe `auto` or re-resolve a sticky lower-priority sink.

**Split:**
- **SIGHUP re-probe (A, ~0.5 d):** add an explicit `ReprobeAutoSinks(ctx)` (or
  reset sticky for auto sources + re-run boot probe ignoring current sticky; a
  re-probe must start from `autoCandidates`, otherwise the sticky candidate is
  probed first and re-selected). Call it from the reload worker after a
  successful commit (or expose a SIGHUP-only re-probe without config reload).
  Probe cost is bounded: only PipeWire implements `sink.Prober` today
  (`plugins/output/pipewire/apisink.go:92`); ALSA/JACK/null return "available"
  without a probe (`sinkroute.go:287-305`). Probe before/without switching an
  active lease: sticky change affects the next acquisition only (no mid-
  utterance fallback). Output-sink config changes remain restart-required;
  SIGHUP only re-evaluates loaded sinks. Tests: fake Prober flips from fail to
  ok; sticky moves to higher candidate; active lease unaffected; no-op reload
  compatibility.
- **Periodic re-probe (B, ~0.5–1 d after SIGHUP):** needs a config key (interval,
  disable, or 0), schema/reload class/docs, a ticker in the dispatcher (or
  daemon), and a policy for probing while leases are active. Not worth adding
  config surface in the debt batch.

**Verdict:** do the SIGHUP half in the debt batch; schedule periodic with
configurable order in v2.9.

### 2.3 Configurable `auto` candidate order — **B**

**Current state.** `autoSinkOrder` is a fixed array
(`internal/dispatch/sinkroute.go:24-26`); endpoint expansion sorts by kind then
declaration order (`:58-113`); `-lint` prints the fixed order
(`cmd/voicegod/lint.go`, `internal/lint/lint.go:565-610`). ADR-0010 §3/§4 and
ADR-0016 §2.7/§3 defer configurable order / per-endpoint priority.

**Gap / design.** Choose a schema shape before coding: e.g. a root
`[defaults.colors?]`-style ordered list `auto_order = ["alsa", "pipewire"]` of
backend kinds (not endpoint IDs) in `[defaults]` or a new sub-table; validation
must reject unknown kinds/duplicates and preserve "unknown kinds omitted"
behavior; `-lint`, docs, `UpdateDefaults` and reload restart-required
classification need updates. Endpoint ordering within a kind is already
declaration order; a per-endpoint priority knob is a larger schema and was
deferred by ADR-0016. Changing kind order does not change explicit sink names.

**Risks.** Config surface and reload semantics; `auto` selection affects which
backend is opened first (behavioral but predictable); tests around boot probe,
fallback metric labels, and lint need extension.

**Verdict:** low risk but needs a small config design; v2.9, not in the 1–2 d
debt batch (SIGHUP re-probe is the cheaper UX win first).

### 2.4 Per-module underrun labels — **A** (0.5 d)

**Current state.** `voicegod_sink_underruns_total` is a single unlabelled
counter (`internal/metrics/metrics.go:366-368,901-907`;
`internal/metrics/prometheus.go:200-202`; log snapshot
`internal/metrics/reporter.go:95`), fed by arbiter polling at 1 s, lease
release and Close-time flush (`internal/dispatch/arbiter_control.go:1579-1618,
1677-1708`). Device loss and fallbacks already have bounded labels
(`voicegod_sink_device_loss_total{module,kind}`,
`voicegod_sink_fallbacks_total{from,to}`). `DESIGN_OBSERVABILITY.md:289-301,494-
497` documents the gap; ADR-0011 §5 explicitly says "no per-module underrun
labels in v2.3".

**Implementation shape.** Add a labelled series following the existing
precedent (`voicegod_engine_restarts_total{engine}` plus unlabelled total sum at
`internal/metrics/prometheus.go:124-128`):
- registry: `moduleKindKey` map/counter + `SinkUnderrunsAddFor(module, kind,
  delta)` (or extend `SinkUnderrunsAdd`); snapshot `SinkUnderruns` remains the
  sum (log/snapshot compatibility) plus `[]SinkUnderrunCount{Module,Kind,Count}`.
- arbiter: pass `a.module` and backend kind (from `outputArbiter`/endpoint
  metadata) at both sampling sites, including Close-final delta. Note:
  endpoint runtime (`internal/dispatch/endpoint_runtime.go`) has no
  `Diagnostics` polling yet; no sink implements `apisink.Endpoint` today (only
  `LegacyEndpoint`, `pkg/api/sink/endpoint.go:104-214`; `dispatch.go:513-535`),
  so the debt change can target `outputArbiter` and document/cover endpoint
  runtime in ADR-0016 phase 2.
- Prometheus: `voicegod_sink_underruns_total{module="…",kind="…"}` sorted lines
  plus the existing unlabelled total line; update `DESIGN_OBSERVABILITY.md`,
  `docs/CONFIG.md:196` wording, tests (`internal/metrics/sink_underrun_test.go`
  or extend `underrun_metrics_test.go`).

**Risks.** Low: additive labels, bounded cardinality (configured endpoint IDs,
fixed kind enum); avoid inventing labels for unknown modules.

**Verdict:** best debt-batch item — pure observability, no audio-path change.

### 2.5 Live private-PipeWire profile test in CI — **B**

**Current state.** `TestRealLivePipeWire` exists and is double-gated:
`VOICEGO_PIPEWIRE_REAL_LIVE=1` + non-default `XDG_RUNTIME_DIR`
(`plugins/output/pipewire/live_real_test.go:16-80`); it runs Probe/Open/Writes/
Pause/Resume/Drain/Close and asserts 0 underruns and no spurious events. It is
excluded from `make real-headless-tests` (`scripts/run_real_headless_tests.sh:5-
12,63-70`) and from CI (`ci.yml` only runs `real-headless-tests`, `ci.yml:383-
400`). A manual isolated 1.4.2 smoke passed (ADR-0011 §0/§4-5); 0.3.48 and Arch
1.6 runtime smoke remains recommended; isolated `auto` fallback live check is
optional.

**Gap.** A CI workflow would need private `XDG_RUNTIME_DIR`/`PIPEWIRE_RUNTIME_
DIR`, a headless `pipewire`/`wireplumber` (or `pipewire --no-session-manager`?
needs a session manager/dbus policy) with a null sink, package installs, and a
timeout/flake budget. ADR-0011 §5 says promote only after 10 consecutive green
runs; optional non-blocking first. A `workflow_dispatch` job fits the existing
`client-conformance`/`bench-gate` pattern (`ci.yml:428-480`).

**Verdict:** B (test infrastructure/environment probe); v2.9, optional
non-blocking lane. Not debt-batch material until a private profile script is
proven locally.

---

## 3. JACK / audio lifecycle (ROADMAP `docs/ROADMAP.md:466-468`)

### 3.1 What ADR-0006 and tests already cover

- Event interfaces/arbiter recovery: `EventDeviceLost`/`EventDeviceReset`,
  handle broken/reopen, queued waiters survive, metric
  `voicegod_sink_device_loss_total{module,kind}`, closed-channel and unknown-
  event handling (`docs/adr/0006-sink-device-events.md:24-71`;
  `internal/dispatch/event_source_test.go`, `underrun_metrics_test.go`).
- JACK stub/fake-handle tests: monitor emits Lost once, Reset with new rate,
  fast Write/Drain failures, pause/drain/cancel (`plugins/output/jack2/
  events_test.go`, `apisink_lifecycle_test.go`, `diagnostics_test.go`,
  `cancel_test.go`, `pause_test.go`, `drain_test.go`).
- Real-tag headless tests use injected/fake handles
  (`plugins/output/jack2/headless_real_test.go:22-24`); **no live JACK server
  is used**.
- Live dummy-`jackd` tests exist but only Open + 200 ms playback, and require
  manual server/env gating (`plugins/output/jack2/jack2_real_test.go:15-101`,
  `VOICEGO_JACK_DUMMY_SERVER=1` + non-default `JACK_DEFAULT_SERVER`).
- ADR-0006 §4 explicitly records: "Real libjack callback timing and a live
  dummy-jackd restart remain unverified in the gate"; live restart/rate change
  is a `/live-test` follow-up (`ADR-0006:80,89`).
- Host docs note `pipewire-jack` is absent/untested on the owner's host
  (`docs/LISTENING.md:229-230`).

### 3.2 Live dummy-`jackd` stop/restart/reconnect — **A** (0.5–1 d)

**Gap.** No automated test kills/restarts an isolated `jackd` while a sink
stream is active and a waiter is queued, then verifies: monitor emits
`DeviceLost`/`EventDeviceReset` within the poll bound, active lease fails
cleanly once (703/502 per contract), queued waiter reopens a fresh handle
against the restarted server and completes, and no goroutine/handle leak under
`-race`.

**Approach.** Add an opt-in test (build tag `jack_real`, new file under
`plugins/output/jack2/` or dispatcher integration) that itself spawns a
disposable `jackd -n voicego-jack-test-<pid> -d dummy -r 48000 -p 1024 -n 3`
in its own process group, sets `JACK_DEFAULT_SERVER` and
`VOICEGO_JACK_DUMMY_SERVER=1`, then stops/restarts only that child (never host
`jackd`/PipeWire). Guard with explicit env (`VOICEGO_JACK_DUMMY_LIVE=1`) plus
non-default server name, mirroring existing safety gates; document under
`/live-test`. Dummy backend needs no audio hardware and no root; validates
libjack shutdown callback/poll, reconnect and fresh-handle behavior, not audio
quality. A companion script/runbook line in `docs/LISTENING.md` or
`scripts/` makes it repeatable; no CI job required (real-tag compile still in
`make gate`).

**Risks.** Timing flakiness on slow hosts (use generous poll bounds, no tight
sleeps), libjack `jack_session`/server name env leakage (scrub env like
`run_real_headless_tests.sh:63-70`), and dummy backend may not exercise real
hardware XRUN paths. If a real bug is found (e.g. reopen races stale port
registration), fix is a separate change; keep result honestly labeled.

**Verdict:** strong debt-batch candidate — test-only verification of an
explicit ADR-0006 risk, no product code anticipated.

### 3.3 PipeWire-JACK bridge validation — **C**

Requires `pipewire-jack` installed and a private PipeWire+PipeWire-JACK
session; host currently lacks it (`docs/LISTENING.md:229`). The existing JACK
sink should work through the bridge if installed (ADR-0011 §3), but bridge
client naming/ports/restart semantics and sample-rate changes are unverified.
External environment + package/CI probe needed; v2.9+ only if an owner or kiosk
actually uses the bridge. Not now.

### 3.4 Hotplug tests — **C**

ALSA has no native hotplug `EventSource`; loss surfaces via Write/Drain
`ErrDeviceLost`/`ENODEV` (ADR-0006:81). Testing real device add/remove needs
virtual/removable devices (snd-aloop, snd-dummy, USB gadget/VM, or private
PipeWire node changes) and privileged/CI-unfriendly setup. ADR-0016's endpoint
recovery covers handle-level lost/reset; descriptor/buffer tests exist. Defer
until a concrete hotplug demand/environment (e.g. USB card on kiosk); v2.9+
or owner machine. (PipeWire default-sink change is a different, more tractable
item — §2.1.)

---

## 4. piper × ALSA mild crackling (ROADMAP `docs/ROADMAP.md:350-381`)

### 4.1 Evidence today

- Only direct evidence is the owner's ear report at 4.14 sign-off (2026-05-29):
  light crackles on piper through ALSA only; other three engines clean on ALSA;
  all four clean on JACK (`docs/ROADMAP.md:352-354`). No capture, waveform
  census, or reproduction report exists in `docs/reports/`; a search for
  "crackl" finds only `ROADMAP.md`. Recent piper-streaming/phase-0 reports are
  null-sink/spike measurements, not ALSA listening.
- Prior art is decisive for the ALSA path class: `ALSA_ARTIFACTS.md:13-31,63-
  108` proved an earlier espeak click/crackle was hard int16 saturation
  (flat-topped rail samples) during the ALSA plug-chain SRC of a ~0 dBFS
  signal; JACK's float libsamplerate path did not clip. Fix applied then:
  −3 dB headroom in the ALSA writer (`plugins/output/alsa/config.go:82-86`,
  default `headroom_db = 3.0`).
- Current code order explains why headroom may not protect piper:
  `serveWriteResampled` runs the Variant-C S16→S16 libsamplerate front-stage
  first, then calls `applyHeadroom` on the resampled output
  (`plugins/output/alsa/writer.go:508-516`). `src_real.go:148-259` converts
  S16→float, runs `src_process` (SRC_SINC_FASTEST), and converts back with
  `src_float_to_short_array` (`:216,:255`), which clamps at ±full scale
  *before* headroom is applied. Any inter-sample overshoot of a hot input is
  therefore clipped inside the SRC and the downstream −3 dB scale cannot undo
  it.
- Piper is the hot-input candidate: both piper plugins emit mono **S16LE**
  (`cmd/voicego-engine-piper/engine.go:379,781`; `cmd/voicego-engine-piper-
  streaming/engine.go:202,455`), converting VITS float32 with a hard clamp at
  ±1.0 before S16 scale (`cmd/voicego-engine-piper/engine.go:833-884`), and
  "mostly inside [-1,1] with occasional overshoot". Model rates vary (catalogue
  fallback 16 kHz at `engine.go:53-57,204`; medium models 22.05 kHz), so the
  ROADMAP's "only 16 kHz" is approximate; all non-device-rate inputs still hit
  S16 SRC.
- Two ROADMAP hypotheses are stale and should be retired: (a) the SDK chunker
  does **no** float32→S16 conversion — it only validates/copies/slices bytes
  (`pkg/sdk/engine/chunker.go:134-215`); F32LE→S16 normalization applies only
  to F32LE engine chunks (`internal/sink/pcmconv.go:62-98`), and no current
  engine advertises F32LE (`DefaultFormat: PCM_S16LE`). (b) The 65536-frame
  working buffer is only capacity; it does not alter SRC filter state per
  chunk (state is continuous across chunks within an utterance).
- Modern PipeWire-default systems: packaged config uses `output_module = "auto"`
  and prefers native PipeWire (`configs/release/voicego.toml`; ADR-0010/0011),
  which resamples in float inside PipeWire and writes f32 stereo — no S16
  clamp, analogous to the clean JACK path. So the crackle is likely masked on
  the default native-PipeWire path; it remains reachable on hosts without
  PipeWire, explicit `alsa` configs/fallback, and `alsa-pipewire.toml` (where
  the ALSA sink's own S16 SRC still runs). The 4.14 report predates the native
  PipeWire sink (v2.3), so ALSA was the only path then. The new
  `piper-streaming` plugin is also S16 and untested aurally on ALSA; its peak
  distribution may differ.

### 4.2 Concrete diagnostics needed

1. **Chunker-boundary capture (offline, no audio):** capture piper PCM at the
   gRPC/SDK boundary (or add a test harness to save emitted S16LE chunks for a
   corpus of piper voices/sentences). Measure peak dBFS, count exact-rail
   samples (32767/−32768), and count flat-top runs (≥2 consecutive equal-rail
   samples). If exact-rail/flat-top exists before SRC, the piper float→S16
   clamp is a contributor.
2. **SRC clip census:** replay the same PCM through the ALSA Variant-C
   libsamplerate path (16 k/22.05 k → 48 k) with `headroom_db = 0` and `3`;
   count exact-rail/flat-top runs in `src_float_to_short_array` output vs after
   `applyHeadroom`. This directly tests the "SRC clamps before headroom"
   hypothesis without a sound device.
3. **Loopback/live capture (needs isolated audio, no host stack):** play piper
   via the ALSA sink to `snd-aloop` (or a private PipeWire null sink with a
   capture node) in a test daemon; record the device-rate stream; compare with
   offline; check `voicegod_sink_underruns_total`/xruns, `period_us`/
   `buffer_us`, and whether `alsa` device path (`default`/`plughw`/`pipewire`)
   adds an ALSA plug SRC on top of the sink SRC. Try `headroom_db = 6`, and
   test both `piper` and `piper-streaming`.
4. **Owner ear sign-off:** needed only for audibility ("mild" subjective) and
   final fix acceptance; objective rail/flat-top census plus a pre/post
   loopback capture can localize and largely validate the fix without owner
   time until the end.

### 4.3 Effort and verdict — **B** (diagnostic spike A)

Diagnosis is ~0.5–1 day for a c-cpp/perf engineer (offline capture + SRC
replay; 0.5 day more for loopback if the offline test cannot reproduce). If
confirmed, fix is ~0.5–1 day: apply headroom **before** SRC (float-domain
scaling inside the front-stage, or pre-scale S16 input and remove/delimit
post-SRC attenuation to avoid double −3 dB), or cap piper output gain at the
engine (per-engine sink override is awkward because the ALSA endpoint is
shared; host doesn't know engine-specific gain). Fix changes audio path for all
engines through ALSA, so regression/listening validation is required; no blind
change. Not in the 1–2 d debt batch; schedule the diagnostic spike early in the
v2.9 audio line, and only implement a fix with capture evidence.

---

## 5. Paused-lease suspension (ADR-0008 §2.8) — **C**

**Current state.** An in-audio paused utterance keeps its output lease until
resume/STOP/CANCEL/preemption/device loss/shutdown; other clients on the same
output module wait (`docs/adr/0008-pause-resume-semantics.md:210-217`). The
worker pauses the sink stream (ALSA hardware pause with drop fallback, JACK
frozen gate, PipeWire silence without ring advance; ADR-0008 §2.2-2.5) and
waits while holding the lease (`internal/dispatch/triple.go:1830-1919`). In
the endpoint runtime a paused lease stays in `sess.active` (admission slot
held, `internal/dispatch/endpoint_runtime.go:1497,2007-2008,2400-2466`);
release only happens on terminal teardown (`:2132-2150`).

**Design work required (not a small change):**
1. **Semantics decision:** suspend vs hold. For an unbounded shared endpoint
   (future ADR-0016 phase-2 PipeWire/JACK/ALSA-dmix streams) a paused stream
   occupies no one's slot — no other client waits — so suspension buys little.
   The problem is exclusive endpoints (raw ALSA `hw:`, legacy single-stream
   plugins) and bounded shared endpoints. A `Lease.Pause` variant that yields
   the admission slot requires a new lifecycle state (Active → PausedHolding →
   Suspended/Queued → Resuming) distinct from preemption/cancel.
2. **PCM position preservation:** the host must know exactly which host frames
   are still queued in the sink when it yields the device. Today `Write`
   returns when accepted by sink buffering; the worker has already consumed
   engine chunks via backpressure and cannot ask the engine to replay. Options:
   (a) drain/park the sink to a known boundary (adds latency and can delay
   yielding by the buffer duration, still audible); or (b) retain a host-side
   replay tail (unplayed PCM buffer) by adding a sink `Pending`/`Park` contract
   that reports/returns queued frames; (c) cancel-and-discard buffered tail
   and re-synthesize? Impossible exactly (engine has no seek; stochastic piper).
3. **Sink stream reconstruction:** for an exclusive endpoint the device handle
   must be closed/reopened or returned to idle to let another stream run. ALSA
   hardware pause cannot hold the device while another opens; `snd_pcm_drop`/
   `close` discards buffered audio and resets the resampler. libsamplerate
   state (filter history) is not portable/serializable, so resuming after
   reopen has a boundary discontinuity (click) unless preroll/crossfade is
   added. JACK/PipeWire could deactivate/close a stream and reopen on resume;
   ALSA shared could keep the stream while releasing no slot (but then the
   exclusive hole remains). A host-side PCM buffer + fresh stream + short
   preroll is the plausible design, or keep the stream paused for shared
   endpoints and only suspend/reopen on exclusive endpoints.
4. **Arbiter/endpoint queue interaction:** resuming must re-enter admission
   with the original priority/aging (or new fairness policy), handle
   preemption while suspended (another higher-priority waiter), STOP/CANCEL
   while parked, device loss while parked, engine backpressure/starvation while
   paused, and exactly-once 704/705/terminal ordering. Tests across dispatch,
   endpoint runtime, all real sinks, and live loopback/aural validation are
   substantial.

**Size/risk:** 1–2 engineer-weeks end-to-end (API + arbiter/endpoint state
machine + sink support + tests + live validation), with audible-glitch,
starvation, and duplicate/skipped-PCM risks. **Dependencies:** ADR-0016 phase
2 (sink `Endpoint`/`Stream` implementations) changes the benefit/cost; the
current phase 1 has endpoint/stream host code but **no sink plugin implements
`Endpoint`** (only `LegacyEndpoint`), so every sink is exclusive today. Wait
for phase-2 shared streams and re-scope: if default PipeWire/JACK/ALSA-dmix
become shared/unbounded, paused-lease suspension may reduce to a narrow
exclusive-endpoint enhancement or be closed for the default path. **Verdict:
C**, v2.9+ or later; do not schedule in the debt release.

---

## 6. BLOCK grouping G7 (ADR-0009) — **B**, with a cheap Q4 probe

**Current state.** `BLOCK BEGIN`/`END` are ack-only (`260`/`261`), no session
`blockGID`, no `330`/`331`/`332`, no server-wide gid source
(`internal/server/session.go:2317-2331`; `internal/ssip/codes.go:55-56`).
`dispatch.Request` has no `GroupID`; preemption remains strict-higher only
(`internal/dispatch/triple.go:124-126`; `internal/dispatch/dispatch.go`).
ADR-0009 still deferred after v2.7.3 (`docs/adr/0009-block-grouping-deferred.md`,
Amendment 1 §6).

**What is missing for G7 (ADR-0009 §4, implementation-ready):**
1. session `blockGID` + server-wide monotonic gid source; `330`/`331`/`332`
   reply constants/messages (`ERR ALREADY INSIDE/OUTSIDE BLOCK`, `ERR NOT
   ALLOWED INSIDE BLOCK`); nested/outside state behavior.
2. In-block gating table (`HISTORY`, `STOP`, `CANCEL`, `PAUSE`, `RESUME`,
   `LIST`, `GET`, `HELP`; gated `SET` params `PRIORITY`, `CLIENT_NAME`,
   `OUTPUT_MODULE`, `SPELLING`; allowed verbs/params) evaluated before
   argument validation where upstream does, with `514`/`510` precedence and
   unknown-verb `500` unchanged.
3. `Request.GroupID` snapshot from `blockGID` at admission; pending/active
   records carry it; no engine wire change.
4. Group-aware equal-priority preemption for `TEXT`/`NOTIFICATION`:
   standalone new request (`GroupID == 0`) keeps only the newest standalone at
   that priority and evicts older pending/active same-priority requests;
   block-member new request keeps same-gid requests and evicts different-gid
   pending/active requests; `703` per victim gated by notification snapshot;
   per-triple scope; lock/order rules; PAUSE interaction (new request may evict
   its own paused active one; paused active preemption per ADR-0008 §2.7).
5. ADR-0002 Amendment 2 lifting §2.2 deferral; docs (`SSIP_VERBS.md` gating
   table, `WIRE_DIVERGENCES.md` removing G7 deferral, `SPEC_V2.md`,
   `decisions.md`); extensive tests including a stock-speech-dispatcher
   conformance probe.

**Q4 question (still open, ADR-0009 §1/§4.4/§6.2;
`docs/reports/2026-12-19-architect-ssip-conformance-contract.md:1281-1285`):**
adopt upstream **standalone `TEXT` self-preemption** (newest standalone TEXT
evicts older pending/active same-priority TEXT and block members, upstream
`stop_priority_except_first` `speaking.c:1013-1061`) together with BLOCK
grouping — or implement block-ID immunity only (block members never evict each
other; standalone requests do not self-preempt) and leave standalone
replacement for later? The probe should drive scripted raw SSIP sequences
against **stock `speech-dispatcher`** (0.12.0 is installed on this host;
run in a private config/socket with a dummy output module, never the
production daemon) and record: `BLOCK BEGIN/END` reply codes/state
(260/261/330/331/332), in-block gating responses per verb/SET param, and
equal-priority `TEXT`/`NOTIFICATION` preemption outcomes (pending eviction
`701`/`703`, active replacement) with/without BLOCK. Confirm `MESSAGE`
non-preemption and `IMPORTANT` behavior as regression. This is ~0.5 day for
test/linux-platform and needs no audio device.

**Worth doing now?** The Q4 probe: **yes, cheaply** — it removes the main
semantic unknown and also seeds the client conformance matrix; can run in
parallel with the debt batch (or as optional v2.9 prep). G7 implementation:
**no for the 2.8 debt batch** — M-sized (~3–5 engineer-days across `session.go`,
`dispatch.go`, `triple.go`), changes user-visible pipelined standalone `TEXT`
behavior, and Orca/`spd-say` do not depend on BLOCK for ordinary speech (Orca
uses `MESSAGE`; ADR-0009 §2). Schedule in v2.9 after Q4 and ADR-0002 Amendment
2, one engineer on the shared files.

---

## 7. Other SSIP/backlog items (brief triage)

### 7.1 Full `HISTORY` operations — **C** (not worth now)

Only `HISTORY GET CLIENT_ID` is implemented (`245`; required by Python
`speechd`/Orca handshake); all other forms return `380`/`299`
(`internal/server/session.go:2267-2312`; `SSIP_VERBS.md:85-87,283-284`). Full
operations (`GET LAST`, client/message lists, sorting, cursors, `SET HISTORY`)
require a per-client/message history store, retention/redaction policy (never
log speech content by default — DESIGN_OBSERVABILITY/ADR-0012), upstream
message/status mapping and sorting semantics: 1–2 weeks plus docs/tests, with
no known client demand. A watchlist item only; revisit if a client reports
`380`.

### 7.2 Client conformance matrix — split

Existing coverage: raw-frame + Python `speechd` 0.12.0 client tests
(`cmd/voicegod/integration_speechd_conformance_test.go`, optional
`client-conformance` CI job `ci.yml:443-467`), libspeechd/spd-say, isolated
Orca 48.1 add-on + stock `speechdispatcherfactory` smoke
(`docs/ROADMAP.md:427-438`; `docs/reports/2026-12-23-linux-platform-engineer-
orca-isolated.md`). Missing: real desktop/AT-SPI apps/GUI/braille (needs a
desktop session; linux-platform + owner; C, later), and a raw SSIP edge-behavior
probe against **stock speech-dispatcher** for `STOP`/`CANCEL`/`PAUSE`/`RESUME`/
`BLOCK` (A/B, ~0.5–1 d; overlaps Q4 and can extend the existing optional CI
job with a stock-daemon harness). Do the narrow stock-sd raw probe soon/Q4;
keep the desktop matrix as an external/manual v2.9+ task.

### 7.3 `speechd.conf` migration tooling — **C** (not worth now)

No `speechd.conf` parser or per-client rule model exists; `internal/config`
supports `[defaults]` (`engine`, `language`, `voice`, `output_module`),
`[[engines.engine]]`, output includes, and drop-ins, but no per-client rules
(`internal/config/types.go:577-595`; `internal/config/legacy.go` only detects
old `espeakng`). A tool could map `DefaultLanguage`/`DefaultModule` to
defaults/engine entries as a partial one-way helper, but client-specific
`BeginClient` rules have no target schema, so it would be incomplete and
potentially misleading. If demand appears, add a short mapping table to
`docs/MIGRATION.md` (~0.25 d docs) rather than tooling; full tooling only if
per-client config policy is designed (not on the roadmap).

### 7.4 Adjacent Phase-5 item: `MaxChunkFrames` 65536→8192 — **B/C**, later

ROADMAP `:406-423` proposes shrinking the sink SRC scratch default from 65536
(piper pre-Path-C whole-sentence chunks) to 8192 now that the SDK chunker emits
~20 ms chunks (`pkg/sdk/engine/chunker.go`). Current ALSA/JACK configs document
65536 as protection for piper-VITS whole-sentence chunks and explicit
`max_chunk_frames` override (`plugins/output/alsa/config.go:38-52`;
`plugins/output/jack2/config.go:59-72`; `configs/outputs/alsa.toml:43-59`).
Changing the default risks custom non-SDK engines emitting >8192-frame chunks
(502/503) and saves only a few KB of scratch at Open; it needs resident-memory
measurement and a clearer overflow error before changing. Not a debt-batch
item; measurement-gated, v2.9 if at all.

---

## 8. Recommended small batch for the 2.8-line debt release (≤1–2 days total)

Everything here is low-risk and needs no audio hardware or owner ear. Order by
risk/dependency (all independent files, parallelizable by 2–3 engineers):

1. **Per-module underrun labels** (A, ~0.5 d; go-engineer):
   `internal/metrics/{metrics,prometheus}.go`, `internal/dispatch/
   arbiter_control.go` (pass module/kind at both sampling sites + Close flush),
   `DESIGN_OBSERVABILITY.md`, `docs/CONFIG.md`; tests extending
   `internal/dispatch/underrun_metrics_test.go` / `internal/metrics`. Emit
   labelled series plus unlabelled total (engine-restarts precedent); keep
   bounded labels; note endpoint-runtime follow-up when ADR-0016 phase 2 sink
   streams land. Acceptance: `make gate` + `make race` on dispatch/metrics;
   scrape shows `{module,kind}` and unchanged total/log field.
2. **SIGHUP `auto` re-probe / sticky reset** (A, ~0.5 d; go-engineer):
   `internal/dispatch/sinkroute.go` (re-probe ignoring current sticky; or
   clear auto sticky before `ProbeAutoSinks`; probe only loaded candidates),
   `cmd/voicegod/reload.go` call after successful commit (and/or SIGHUP path),
   tests in `sinkroute_test.go`/reload tests, `docs/CONFIG.md`/ADR-0010 note
   (SIGHUP re-evaluates loaded sinks; output endpoint files still restart-
   required; no mid-utterance switch). Acceptance: fake Prober flip moves
   sticky; no reload regression; `make gate`/`make race`.
3. **Dummy-`jackd` stop/restart/reconnect live validation** (A, ~0.5–1 d;
   test-engineer): opt-in `jack_real` test spawning/stopping/restarting its own
   disposable `jackd -n ... -d dummy` (never host audio), verifying
   `EventDeviceLost`/`Reset`, one clean active failure, queued waiter reopen and
   completion; `/live-test` harness guard + docs line. Acceptance: test passes
   from a clean scratch env, skips safely without env opt-in, no leftover
   processes; compile stays in `make gate`; any product bug found is reported
   separately, not silently patched in the debt batch.

**Total:** ~1.5–2.0 engineer-days. **Optional if a fourth engineer/0.5 day is
available (not required for the debt release):** run the stock
`speech-dispatcher 0.12.0` raw SSIP Q4/gating probe (§6) with a private
socket/config and dummy output module, and record results under
`docs/reports/`; this informs v2.9 BLOCK scheduling and the conformance matrix
without changing voicego.

---

## 9. v2.9+ line (what is NOT in the debt batch)

- **v2.9 design/audio wave:** configurable `auto` candidate order (schema
  decision first); periodic `auto` re-probe (config interval + policy); PipeWire
  default-sink hot-switch after private-WirePlumber probe; piper × ALSA
  crackling diagnostic spike then evidence-based pre-SRC headroom fix + owner
  ear sign-off; live private-PipeWire profile script + optional CI job after
  10 green runs.
- **v2.9 protocol wave (after Q4 + ADR-0002 Amendment 2):** BLOCK grouping G7
  (state/codes/gating/GroupID/preemption; one engineer on shared `session.go`/
  `dispatch.go`/`triple.go`); stock-sd raw edge-behavior probe feeding the
  conformance matrix.
- **Later / conditional:** paused-lease suspension after ADR-0016 phase-2 sink
  streams (re-scope benefit for shared endpoints first); PipeWire-JACK bridge
  validation (only if bridge used); hotplug test environment; full `HISTORY`;
  `speechd.conf` tooling; desktop/AT-SPI conformance matrix; `MaxChunkFrames`
  retune (measurement-gated).

---

## 10. Risks / open questions

1. **PipeWire default-sink hot-switch semantics** are assumed (existing stream
   stays linked) — verify with a private WirePlumber probe before designing
   events/reconnect. Version differences (0.3.48 runtime smoke still pending).
2. **Piper crackle root cause is a hypothesis,** not measured: SRC-before-
   headroom clipping is plausible from code order and prior espeak evidence,
   but no piper capture exists. Do not ship a blind gain/headroom change; owner
   ear remains the final arbiter.
3. **SIGHUP re-probe behavior change:** after SIGHUP a previously sticky lower
   sink can move to a newly available preferred sink on the next request;
   document that no active utterance switches. Verify reload worker latency
   (probe bounded by `autoProbeTimeout` 500 ms, only PipeWire probes today) and
   reload cancellation paths.
4. **Dummy-`jackd` live test environment:** `jackd -d dummy` availability and
   timing on scratch hosts; keep strict env guards so tests never touch desktop
   PipeWire/JACK. Libjack may emit server-name diagnostics; scrub env.
5. **ADR-0016 phase-2 timing** changes paused-lease cost/benefit and endpoint
   underrun diagnostics; the debt batch should not build endpoint metrics
   polling prematurely.
6. **Q4 probe environment:** stock speech-dispatcher must run on a private
   config/socket/dummy module, never the production daemon; confirm no
   autospawn/session-bus interference. If probe is blocked, ADR-0009 fallback
   (block-immunity only, no standalone TEXT self-preemption) stays the
   conservative default.

## 11. Metrics to validate the debt batch

- Underrun labels: `/metrics` exposes `voicegod_sink_underruns_total{module,
  kind}` sorted series and the unchanged aggregate; tests inject deltas through
  arbiter poll and Close flush; cardinality bounded by loaded endpoints/fixed
  kinds; `make gate`/`make race`.
- SIGHUP re-probe: fake Prober transitions unavailable→available on SIGHUP;
  sticky moves from `alsa` to `pipewire` (or configured order); active lease
  continues; no-op SIGHUP reports no changes; reload record unchanged shape;
  `make gate`/`make race`.
- Dummy-JACK live: no orphaned `jackd` children after test; `DeviceLost` once,
  active request terminal once, queued waiter completes after restart; `-race`
  clean; verified from clean scratch env under `/live-test` rules.
