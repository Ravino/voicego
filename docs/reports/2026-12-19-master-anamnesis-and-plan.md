# voicego — master anamnesis and improvement plan

Date: 2026-12-19. Baseline: `main` @ `d049868`. Scale: 39,501 non-test LOC,
39,023 test LOC, 32 packages, 148 test files, 20 commits (v1-era history,
shipped state is v2 per `docs/ARCHITECTURE_V2.md` / `SPEC_V2.md`).

Source reports (all in `docs/reports/`):

- `2026-12-19-architect-anamnesis.md` — architecture, boundaries, Go 2026 fit
- `2026-12-19-reviewer-audit.md` — adversarial code audit
- `2026-12-19-testengineer-coverage.md` — coverage, harness, flakiness
- `2026-12-19-platform-anamnesis.md` — SSIP/libspeechd/Orca/systemd/audio
- `2026-12-19-perfengineer-baseline.md` — measured latency/allocs, gates
- `2026-12-19-ccpp-audit.md` — cgo, native engines, ALSA/JACK

## 1. Verdict

The v2 architecture is **sound and worth keeping**: subprocess engine plugins
over gRPC, clean `ssip`/`transport` split, multi-lane dispatch per
`(client, engine, voice)`, panic containment via `safego`, null-sink test
harness, careful mTLS setup, high statement coverage (70.7%).

The problem is not design, it is **drift between declared invariants and
enforced invariants**. The code, comments, docs and tests assert guarantees
that are not actually upheld:

1. "Sink handle is single-owner / not thread-safe" — a non-thread-safe sink
   is shared across engines and called concurrently (CRITICAL, data race).
2. "Queues are bounded" — the worker drains its bounded channel into an
   unbounded lane slice; priority ordering only applies at drain time.
3. "Config is validated" — `config.Validate` exists but is never called and
   unknown keys are silently ignored.
4. "Health checks are bounded" — `Ping()` has no timeout and its watcher stop
   waits unbounded, so `RestartOnWedge`/shutdown can deadlock.
5. "Wire errors are safe for stock clients" — text sessions emit bare
   `502`/`503` which libspeechd (Python 0.12.0) treats as the *next reply*,
   desynchronising the stream; `225` can be overtaken by `701`/`702`.
6. "Latency targets are verified" — only stub/null numbers are measured; the
   audible first-sample path (lazy sink open, prewarm unwired) is unmeasured.
7. "Native backends are gated" — real-tag tests never run in `make gate`;
   `verify-ldd` is not invoked and does not fail the gate.
8. "Zero allocation hot path" — unmet (25 allocs per dispatch enqueue, 171 per
   stub E2E request).

Everything observed is fixable in days-to-weeks by patching existing
structure. No rewrite of the v2 architecture is warranted.

## 2. Anamnesis by area

### 2.1 Correctness / concurrency (critical → medium)

| # | Sev | Finding | Where |
|---|---|---|---|
| 1 | CRITICAL | Shared non-thread-safe sink used concurrently by engines (race, corrupt audio) | `internal/dispatch/triple.go:427`, `internal/dispatch/sink.go:31-42`, `pkg/api/sink/sink.go:36-40` |
| 2 | HIGH | `config.Validate` never called; limits/frame ceilings unenforced; unknown keys ignored | `cmd/voicegod/main.go:100`, `internal/config/validate.go:32`, `docs/CONFIG.md:138` |
| 3 | HIGH | `Ping()` unbounded; `stopHealthWatcher` waits forever → wedge/shutdown deadlock | `internal/plugin/plugin.go:476,492-497` |
| 4 | HIGH | TLS accept pump exits permanently on any transient `Accept` error | `internal/transport/tls_transport.go:188-195` |
| 5 | HIGH | `KickSpawn` blocks session loop on unbuffered channel during spawn/backoff | `internal/plugin/plugin.go:104,537`, `internal/server/session.go:986` |
| 6 | HIGH | ALSA `snd_pcm_drain` goroutine races `snd_pcm_drop` on writer thread | `plugins/output/alsa/backend_alsa.go:473-515` |
| 7 | HIGH | JACK `stop()` closes `cmdCh` racing `submit()` send-on-closed panic | `plugins/output/jack2/writer.go:868-901` |
| 8 | HIGH | espeak C callbacks treat `numsamples <= 0` as EOS (contradicts `speak_lib.h`); cancel-return-1 never sets EOS | `cmd/voicego-engine-espeak/callback.c:59`, `cmd/voicego-engine-espeak-ng/callback.c:56` |
| 9 | HIGH | Worker drains bounded channel into unbounded lane slice | `internal/dispatch/triple.go:63-65` |
| 10 | MEDIUM | Resamplers ignore `input_frames_used`; <16 kHz silently drops input | `plugins/output/alsa/src_real.go:155-183`, `plugins/output/jack2/backend_jack.go:552-613` |
| 11 | MEDIUM | `225` queued after `Enqueue`; 701/702 can overtake it | `internal/server/session.go:1170-1201,1429` |
| 12 | MEDIUM | `streamFailed` omits `s.Cancel` → residual audio | `internal/dispatch/triple.go:548-568` |
| 13 | MEDIUM | 1 MiB eager per-session buffer; ~30 MiB at 30 idle connections | `internal/server/session.go:223-227` |
| 14 | MEDIUM | Unix socket unconditionally unlinked; no instance lock → autospawn race with upstream speech-dispatcher | `internal/transport/unix.go:55` |
| 15 | MEDIUM | Shutdown drain skipped; empty binary frame hangs | `internal/server/server.go:256-262`, `session.go:364-366` |

### 2.2 SSIP / client compatibility (platform)

- Handshake and happy path match installed libspeechd / Python speechd 0.12.0.
- Real Orca 48.1 blocked by: bare 502/503 async errors (reply desync); ack-only
  `SET NOTIFICATION`, punctuation, `CAP_LET_RECOGN`, `PITCH_RANGE`,
  `VOICE_TYPE`, `SPELLING`, `BLOCK`, `PAUSE/RESUME`; `CANCEL ALL`/`STOP ALL`
  cancel only self; case-sensitive language matching (`ru-RU` mismatch).
- `contrib/orca` targets a newer Orca API (`orca.speech_manager` absent in
  48.1, camelCase factory, `SSML.markupText`).
- systemd: `voicegod.service` uses removed flags (`-f -audio -log`), socket
  path vs `ProtectSystem=strict` conflict, `voicegod.socket` unsupported (no
  `LISTEN_FDS`, listener unlinks it); hardened unit uses `pkill -f`.
- Audio: no native PipeWire/Pulse sink (works via ALSA `default` plugin,
  untested live); JACK has no server-restart callback.
- Advertised version is stale (`0.3.7`) and not derived from build info.

### 2.3 Tests

- 70.7% statement coverage (6419/9080). Weakest: `internal/daemon` 0%,
  `cmd/voicegod` 25.8% (main/run/pprof 0%), `pkg/sdk/engine` 45.3%,
  `sink/factory` 0%, `dispatch/segment.go` 12.3% (opt-in segmentation has
  zero tests), wedge watchdog 0%, `X-LANGUAGES`/`X-VOICES` untested.
- **Suite is red**: `TestCancelInSetup_PropagatesAsCanceled`
  (`cmd/voicego-engine-rhvoice/engine_transientssip_test.go:179`) fails 5/5
  non-race, passes under `-race` (scheduling-dependent).
- `make race` omits transport, ssip, sinks, sdk, `internal/engine`,
  `internal/daemon`; measured full pure-Go race run ~30 s, clean.
- Real CGO backends only compiled, never tested; `verify-ldd` not in gate;
  1 fuzz target never run; harness leaks ~200 MB/run in `/tmp`.
- Timing-dependent tests: `TestWarmup_NoGoroutineLeak` slack (+2), CR2/CR3
  real 1-16 s backoffs (~31 s).

### 2.4 Performance baseline (stub/null, Ultra 9 285H, Go 1.24.4)

- E2E SSIP → 701: ~219 µs mean, p99 0.62–0.68 ms, 171 allocs / 10.2 KB.
- Dispatch enqueue → BEGIN: 8.7–10.9 µs, 25 allocs (target ≤10 µs / 0).
- JACK hot path 3.58 µs / 0 allocs; ALSA stub 9.58 µs / 0 allocs.
- 701 BEGIN emitted **before** lazy sink open / first Write
  (`triple.go:821` vs `:829,:845`); prewarm unwired (`main.go:347-357`).
- Per-engine mutex gate serializes all Synthesize streams; shared sink is
  unsynchronized — N× parallelism claim unverified.
- JACK full-write benchmark hangs >120 s (dynamic `b.N` fills 8 MiB ring).
- No `make bench`, no benchstat baselines, no CI, no p99/RSS/throughput/xrun
  gates; SPEC §10 histograms and `/metrics` absent; `DESIGN_OBSERVABILITY.md`
  references non-existent files.

### 2.5 Go 2026 fit

- Toolchain Go 1.24.4. Worth scheduling: Go 1.25/1.26 upgrade (e.g.
  `testing/synctest` for deterministic concurrency tests, `runtime.AddCleanup`,
  `os.Root` where relevant, latest `crypto/tls` and stdlib fixes); PGO for
  `voicegod` and engine binaries once benchmarks exist; `golangci-lint` or
  `go vet` extended checks in CI; structured `slog` with JSON handler and
  request/session correlation; fuzzing for SSIP and binary framing;
  `GOMAXPROCS`/container awareness; post-quantum TLS hybrid key exchange for
  mTLS (Go enables X25519MLKEM768 by default in recent releases — verify on
  upgrade); systemd socket activation and `sd_notify` readiness; supply-chain
  hygiene (`govulncheck`, `go mod verify`, reproducible builds), SBOM.
- These are secondary to the invariant fixes; do not let toolchain churn
  paper over correctness gaps.

## 3. Plan

### Sprint 0 — fast wins, do now (days, no architecture change)

Ordered, each independent and shippable:

1. **Sink ownership stop-gap** — serialize access to the shared sink handle
   (design decision by architect: ADR for ownership model: serialize-with-
   per-sink lock vs. per-engine/per-output handle; stop-gap lock + regression
   race test in this sprint, full model in Sprint 1).
2. **Call `config.Validate`** at startup; reject unknown keys (strict);
   enforce configured limits.
3. **Bound health `Ping()`** and watcher stop (context timeout); make
   `KickSpawn` non-blocking.
4. **TLS accept retry** on temporary errors; keep pump alive on `net.Error`
   timeout/temporary.
5. **Text async error framing** — fix 502/503 to not desync libspeechd (or
   match confirmed libspeechd expectations); move `225` emission before
   `Enqueue` so 701/702 cannot overtake.
6. **`s.Cancel` on `streamFailed`**; shutdown drain; empty binary-frame guard.
7. **Instance lock / safe stale-socket handling** for the UNIX listener.
8. **Native quick fixes** — espeak callback `numsamples` semantics and EOS on
   cancel; ALSA `snd_pcm_drain`/`drop` race; JACK `cmdCh` close race; ALSA
   `writeFrames` rc==0 guard; `jack_get_client_name`; resampler
   `input_frames_used` handling.
9. **Gate hygiene** — fix flaky `TestCancelInSetup_PropagatesAsCanceled`
   (inject gate); extend `make race` to all pure-Go packages; add
   `-shuffle`; make `verify-ldd` fail and include it in `make gate`; add
   fuzz runs for SSIP parser.
10. **Version from build info**; fix stale systemd units (`voicegod.service`
    flags, socket path, `pkill -f` removal, config filename); fix Orca 48.1
    add-on or mark it for the target version; case-insensitive language match;
    fix docs drift (`DESIGN_OBSERVABILITY.md` pointers, README claims).

Acceptance for Sprint 0: green `make gate`, full pure-Go `-race` clean, no
known critical findings from the reviewer audit left open, docs match code.

### Sprint 1 — next (1-2 weeks)

- **Output arbitration & bounded queues** — architect ADR + implementation:
  bounded total per-triple queue (drain keeps priority without unbounded
  growth), preemption semantics, sink ownership model (serialize vs per-engine
  handles), flush/underrun behavior.
- **Latency truth** — prewarm wiring, lazy sink open before 701 BEGIN or
  documented semantics, `make bench` with benchstat baselines, E2E p99 gate
  with first-sink-Write stop point, allocation gates, JACK benchmark fix,
  idle-connection RSS budget (shrink 1 MiB eager session buffer).
- **SSIP conformance** — NOTIFICATION, punctuation, caps, pitch range, voice
  type, spelling, PAUSE/RESUME, BLOCK, `CANCEL ALL`/`STOP ALL` scopes; client
  conformance matrix against libspeechd (Python 0.12.0) and `spd-say`.
- **Supervision hardening** — `Pdeathsig`/process-group so SIGKILL cannot
  orphan engines; per-phase shutdown budgets; JACK server-restart recovery;
  watchdog/RT limits and systemd `sd_notify` readiness.
- **Observability** — implement SPEC §10 histograms, `/metrics`, pprof
  config, structured JSON logs with correlation IDs; `docs/DESIGN_OBSERVABILITY.md`
  aligned to code.
- **Testing** — raise coverage in `internal/daemon`, `cmd/voicegod`,
  `pkg/sdk/engine`, `sink/factory`, `dispatch/segment.go`; real-tag headless
  tests for espeak-ng and ALSA null/dummy JACK; harness temp cleanup;
  deterministic synctest migration for concurrency tests.

### Sprint 2+ — strategic (quarters)

- PipeWire/Pulse native sink and audio device/hotplug matrix; device
  selection and fallback policy.
- Zero-downtime restart / session handoff; socket activation (`LISTEN_FDS`).
- Engine pool, voice sharing/preload (DESIGN_ENGINE_POOL.md), mixing policy;
  piper streaming off sherpa-onnx (docs/ROADMAP.md Path A).
- Go 1.25/1.26 upgrade, PGO, post-quantum mTLS verification, CI + benchstat
  regression gates, govulncheck/SBOM, packaging (man pages, Debian package,
  SELinux notes), speechd.conf migration tooling.
- D-Bus Spiel decision (drop vs implement), client conformance test matrix.

## 4. Immediate sequence

1. Architect: ADR for sink ownership + bounded queue/preemption (Sprint 0
   stop-gap + Sprint 1 target), and go 1.25/1.26 window note.
2. go-engineer: Sprint 0 items 2-7 (core) with regression tests and `/gate`.
3. c-cpp-engineer: Sprint 0 item 8 (native) with tests where feasible.
4. test-engineer: Sprint 0 item 9 + coverage gaps, after core/native edits
   land to avoid file overlap.
5. Reviewer: one adversarial re-check round on the Sprint 0 diff.
6. tech-writer: update `CHANGELOG.md`, `docs/CONFIG.md`, `README.md`,
   `docs/WIRE_DIVERGENCES.md`, systemd/Orca contrib docs.

## 5. Backlog note (owner input, 2026-12-19): CPU features / SIMD

Idea: use all available CPU/vector optimizations opportunistically — run faster
when the user's CPU supports them, fall back transparently when it does not.
Assessment:

- Go has no stable SIMD intrinsics and does almost no auto-vectorisation
  (1.24/1.25); real SIMD means hand-written Go assembly, cgo/C with
  function multi-versioning (`target_clones`/IFUNC), or third-party libraries
  that already do it.
- Where it could pay off: sink-side DSP (float32→S16LE, peak
  normalisation, mixing, SRC in `plugins/output/alsa` and `jack2`). ALSA/JACK
  hot path is already 3.6–9.6 µs / 0 allocs on short utterances, so the win is
  for long streams / concurrent triples. Piper (sherpa-onnx / ONNX Runtime)
  already uses runtime-dispatched AVX2/AVX-512/VNNI internally; espeak/RHVoice
  are scalar and faster than real time. SSIP parsing and dispatch are not
  bandwidth-bound (E2E stub ~219 µs, dominated by allocations/gRPC).
- Fallback pattern: one binary, runtime feature detection
  (`golang.org/x/sys/cpu` or `__builtin_cpu_supports`) selecting
  scalar vs SSE2/AVX2/AVX-512 (ARM: NEON/SVE) kernels, both tested. Avoid
  `-march=native` for distributed builds (SIGILL on older CPUs). Whole-binary
  `GOAMD64`/`GOARM64` levels require either a second optimised binary chosen
  at launch or a generic baseline with dispatched kernels.
- Cheap, portable first step: PGO (supported since Go 1.21) for `voicegod`
  and engine binaries; verify ONNX Runtime/sherpa build flags; consider soxr
  alongside/over libsamplerate if profiling puts SRC in the hot path.

Sequence: profile real synthesis (piper/espeak/RHVoice) and multi-triple
sink load with `perf record` after Sprint 1 measurement plumbing lands; add
runtime-dispatched AVX2/NEON kernels only if the profile shows our own
conversion/resampling code in the top; keep PGO and ONNX ISA checks as
low-risk wins. Do not start SIMD work before profiling evidence; structural
fixes (sink ownership, bounded queue, audible first-chunk latency) matter
more to users.
