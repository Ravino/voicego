# voicego v2.2 architecture wave — plan, contracts and ADR review

- **Date:** 2026-12-20
- **Branch:** `feat/v2.2` (HEAD `c4d25f4`; working-tree changes from this wave are docs only: ADRs 0007–0009, amendment notes in ADRs 0001/0002, `docs/decisions.md`)
- **Author:** architect
- **Status:** design/plan accepted by the architect; implementation not started. No Go code, tests, configs, scripts, builds, daemons or live audio were touched in this wave (per brief). All existing facts below were verified by source inspection; any implementation must be validated by `/gate` and `/live-test`.
- **Normative contracts:** ADR-0007 (`docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md`), ADR-0008 (`docs/adr/0008-pause-resume-semantics.md`), ADR-0009 (`docs/adr/0009-block-grouping-deferred.md`). This report is the execution plan and the gap/drift audit; where it summarises an ADR, the ADR text is authoritative.

---

## 1. Executive summary and v2.2 scope

v2.2 is the **contract + correctness release**: it freezes and proves the engine plugin contract for third parties, makes the remaining protocol verb that users actually need (`PAUSE`/`RESUME`, G9) real end-to-end, makes the strict v1.2 PCM contract (mono, F32LE, constant format, validation) true across host, SDK and sinks, and closes the remaining ADR/documentation drift. It deliberately does **not** add new protocol surface for `BLOCK` (deferred to v2.3, ADR-0009) or full `HISTORY`.

The owner's five goals map as follows:

| Owner goal | v2.2 must-have response |
|---|---|
| Stability / bug-free | Fix verified host bugs that remain in the tree (standalone env leak, discovery order/permissions, inert `validate=strict`, silent PCM defaults, non-attempt-unique utterance IDs, F32LE rejected by real sinks, prewarm skipping F32LE); keep the already-fixed release/CI findings green with regression gates. |
| Solid public plugin contract; third parties add engines safely | ADR-0007: protocol/MAJOR-MINOR frozen at 1.2, public-only boundary (`pkg/api/engine/v1` + `pkg/sdk/engine` + public helpers), SDK `1.2.0` hardening, optional `plugin_dir`/`config`, per-user discovery, permissions/env hygiene, `validate=strict`, lint diagnostics, `enginetest` conformance kit, `voicego-plugin` CLI, external nested-module example, normative docs. Third-party sinks stay in-process/compile-time in v2.2. |
| Remaining protocol features | Real `PAUSE`/`RESUME` (G9, ADR-0008) with SSIP, dispatcher, arbiter, optional sink API, ALSA/JACK/null implementations and tests. `BLOCK` (G7) deferred to v2.3 with an implementation-ready target (ADR-0009). `HISTORY` remains minimal (`GET CLIENT_ID` 245; other forms 380/299), tested and documented; no full store. |
| Audio improvements | Strict mono PCM validation, F32LE end-to-end from engine to ALSA/JACK (normalised to S16LE internally where needed, no dither), sink-level `PauseController`, ALSA hardware pause with drop fallback, JACK RT paused gate, F32LE-aware prewarm. |
| Update/stabilise ADRs | ADR-0007/0008/0009 created; ADR-0001/0002 amended; ADR-0003/0005/0006 verified accurate; ADR-0004 `.hardened` wording nit recorded; `docs/decisions.md` updated; existing docs drift listed for tech-writer. |

### 1.1 Must-have (one-sprint scope; ordered by workstream)

Details, files and acceptance are in §3–§8. IDs are referenced by the task tables in §8.

| ID | Must-have | Primary owner | Acceptance anchor |
|---|---|---|---|
| **P1** | Public language helpers in `pkg/api/types/language.go`; migrate the 9 shipped-engine `internal/types` imports; import-boundary guard; public-API tests | go-engineer | ADR-0007 §2.3–2.4, §5.2–5.3 |
| **P2** | SDK `1.2.0` hardening: strict `WritePCM`/chunker validation (no unknown→S16LE default, mono, rate>0, alignment, constant format), panic recovery + ctx/status error mapping in `Adapt`/`Serve`, error truncation, GetInfo stamping preserved, optional-config/standalone documentation alignment | go-engineer | ADR-0007 §2.5, §2.8.4, §5.5 |
| **P3** | Host runtime contract: strict PCM validation in dispatch before sink (text `703` / binary id-carrying `502`), no zero/unknown defaults, attempt-unique utterance IDs, strip `VOICEGO_ENGINE_*` incl. `VOICEGO_ENGINE_STANDALONE`, version/name/catalog checks per ADR | go-engineer | ADR-0007 §2.1–2.2, §2.5, §2.9–2.11, §5.7–5.8 |
| **P4** | Discovery/config: search order `plugin_dir` → per-user `$XDG_DATA_HOME/voicego/plugins` (fallback `$HOME/.local/share/...`, skip unusable) → `/usr/local/libexec/voicego` → `/usr/libexec/voicego`; optional `plugin_dir`/`config`; permission checks (`mode&0o022!=0`); name regex; `validate=warn\|strict` wiring (strict boot failure fatal; lazy strict first-spawn runtime failure logs ERROR, daemon stays up); zero-engine fatal unchanged | go-engineer | ADR-0007 §2.6–2.7, §2.9, §5.4 |
| **P5** | `voicegod --lint` diagnostics: force-validate lazy engines; missing binary per policy; discovered-unconfigured snippet WARN; cross-dir shadow WARN; duplicate-in-dir ERROR; permission ERROR; handshake/version/Validate per policy; catalog duplicate/language/default diagnostics; global defaults; exit non-zero on ERROR only | go-engineer | ADR-0007 §2.6–2.7, §5.4 |
| **P6** | Developer tooling: `pkg/sdk/engine/enginetest` (`CheckServer`, `CheckEngine`, `CheckBinary`), `examples/external-engine/` nested module using only public packages (`require voicego v0.0.0` + `replace`), `cmd/voicego-plugin` (`init`, `check`, `--json`), tests | test-engineer (kit/example), go-engineer (CLI) | ADR-0007 §2.8, §5.2, §5.5–5.6 |
| **R1** | Real PAUSE/RESUME SSIP + session + dispatcher state machine: scope grammar, `211`/`212`, `704`/`705` snapshot-gated events, level-triggered per-client pause gate, pre-Write abort/retry, in-audio lease pause/resume, pending-recv stash, watchdog suspension, STOP/CANCEL/cleanup ordering, attempt-unique IDs | go-engineer | ADR-0008 §2.1–2.2, §2.6–2.7, §5 |
| **R2** | Arbiter `Lease.Pause/Resume` + state machine (`paused`/`pauseApplied`, `arbReqPause/Resume`, `execPause/Resume`, guards, preemption/cancel/device-loss/shutdown, wedge/failure table) | go-engineer | ADR-0008 §2.5, §5 |
| **R3** | Sink-level PAUSE: `pkg/api/sink.PauseController` + `Caps.Pausable`; ALSA hardware pause + drop fallback; JACK RT paused gate; null no-op controller; host fallback for sinks without the interface; Drain/Cancel/Close while paused | c-cpp-engineer | ADR-0008 §2.3–2.4, §5.4 |
| **A1** | F32LE/mono PCM across ALSA/JACK/null adapters: accept/validate mono S16LE+F32LE; shared F32LE→S16LE conversion (clamp/round/NaN→0, no dither, exact frame length); reject unknown encodings with `ErrFormatMismatch`; existing S16LE path unchanged | c-cpp-engineer | ADR-0007 §2.5, §5.7 |
| **A2** | Prewarm F32LE: startup prewarm uses default engine `DefaultFormat` when mono; only unknown formats/non-mono skip; update `prewarm_format_test.go` (F32LE happy path, mismatch discard/reopen, host rejects stereo) | go-engineer (with c-cpp review) | ADR-0007 §2.5, §5.7 |
| **R4** | HISTORY minimal tests/docs (no store); BLOCK deferral docs/roadmap/ADR-0009; no `Request.GroupID` or `330/331/332` in v2.2 | tech-writer + test-engineer | ADR-0009; §5 |
| **D1** | Plugin docs (`docs/PLUGIN_CONTRACT.md`, `docs/PLUGIN_DEV.md`) and updates to ENGINE_CONTRACT/PLUGIN_SDK/IPC_PROTOCOL/CONFIG/ENGINES/INSTALL/SPEC_V2/README/examples README | tech-writer | ADR-0007 §2.8.5, §5.9 |
| **D2** | Protocol/audio docs: `SSIP_VERBS.md`, `docs/WIRE_DIVERGENCES.md`, `docs/SPEC_V2.md`, `contrib/orca/README.md`, `docs/LISTENING.md`, ROADMAP, CHANGELOG draft; `.hardened` wording nit | tech-writer | ADR-0008 §5.7; §7 |
| **T1** | Tests + CI/gate: unit/race/synctest pause matrix, Python `SSIPClient` + raw SSIP integration, sink unit/real-tag tests, plugin contract/lint/external-module tests, `/live-test` isolated ALSA/JACK verification; add gate/CI targets | test-engineer, linux-platform-engineer | ADR-0007 §5, ADR-0008 §2.9/§5 |

**One-sprint capacity note.** P1–P6 and R1–R3/A1–A2 are both substantial. The plan splits them into two sequential go-engineer lanes (G1 plugin foundation, G2 pause dispatch/session/prewarm) plus c-cpp-engineer (sink API + F32LE + pause), with test-engineer writing the conformance kit/example/tests in parallel and linux-platform joining for gate/CI/live verification once the code exists. If the owner's sprint can run only one go-engineer instance, run in the dependency order in §8 and cut `voicego-plugin` CLI packaging/polish first (keep `enginetest` and external example; they are the contract proof). Do not cut PAUSE, strict PCM/F32LE, public boundary, or strict/env/permission fixes.

### 1.2 Should / next (not required to call v2.2 complete; see §10)

- piper×ALSA crackle investigation/fix (needs profiling/reproduction on isolated loopback; no evidence yet, so cannot be a blind code change).
- `MaxChunkFrames` 65536→8192 measurement/tuning (perf-engineer measurement first; no code change without data).
- Package `voicego-plugin` and `examples/external-engine/` in release tarball/deb; expand `release_check.sh` coverage (unit content/Suggests/SBOM checksum/rhvoice smoke) and release docs.
- Cleanup nits: `.hardened` wording, `libsherpa-onnx-cxx-api.so` copy, action SHA pinning, stale historical report counts, docs polish.
- Native float path to device (preserve F32LE through ALSA/JACK instead of adapter normalisation).

### 1.3 Explicitly NOT in v2.2 (see §9)

BLOCK grouping/`330`/`331`/`332`/equal-priority preemption (v2.3 target in ADR-0009); full HISTORY store (`GET LAST`/lists); piper streaming Path A / engine pool; native PipeWire/Pulse sink; SIMD; subprocess/dynamic sink plugins; plugin sandbox/privilege drop; module rename/extraction; new protocol MAJOR; live handoff/D-Bus Spiel; Orca upstream submission.

---

## 2. Baseline verification (current tree, source inspection only)

### 2.1 What is already fixed in the current tree — do not redo

The two reviewer reports (`docs/reports/2026-12-20-reviewer-final-polish.md`, `docs/reports/2026-12-20-reviewer-release-packaging.md`) describe earlier branch states. The merges `f779298 feat/release-packaging` and `c4d25f4 fix/ci-runner-compat` already landed the high-severity items; verified in this tree:

| Previously reported finding | Current tree evidence | Status |
|---|---|---|
| CI `ctest` cold runner fails `verify-ldd` (missing piper module) | `.github/workflows/ci.yml:135-143` explicitly runs `go mod download github.com/k2-fsa/sherpa-onnx-go-linux` before `make verify-ldd`; `release.yml:150` also downloads | Fixed |
| `librhvoice-core10` wrong on Ubuntu | `packaging/deb/DEBIAN/control.in:8` Suggests only `librhvoice5` + audio/voice pkgs; `docs/INSTALL.md:188,198-200` documents distro-matched core; `configs/release/voicego.toml:100`, `configs/release/engines/rhvoice.toml:4` corrected | Fixed |
| `make sbom` truncation | `Makefile:279-286` calls `scripts/gen_sbom.sh "$(SBOM_OUT)"`; script writes atomic temp via `mktemp` + `mv` (`scripts/gen_sbom.sh:54-66`) | Fixed |
| UPX 3.96 vs 4.2.4 | `.github/workflows/release.yml:174-193` downloads/verifies pinned 4.2.4; `docs/INSTALL.md:471-477` documents it | Fixed |
| Bundled piper library licenses missing | `packaging/licenses/{sherpa-onnx-LICENSE.txt,onnxruntime-LICENSE.txt,README.md}` present; `packaging/build_packages.sh:215-232` requires/copies them | Fixed |
| `install.sh --system` prefix/config broken | `packaging/install.sh:20-23,100-118,176-218` rewrites config paths and unit `ExecStart` for chosen prefix/config | Fixed (verify in smoke) |
| `release_check.sh` daemon/stray leaks, `KEEP` bug, install smoke coverage | `scripts/release_check.sh:133-230` `run_pgid`/`stop_daemon`/`cleanup`; `:758-830` stray-prefix process sweep; `:413-483` tarball install smoke; `:790-825` checksums with `KEEP` honored | Fixed |
| PGO relative paths, stale sidecar checksums | `scripts/build_release.sh:84-90,182-211` resolves paths; `packaging/build_packages.sh:360-372` refreshes existing `.sha256` sidecars | Fixed |
| `--help` leaks script code | `packaging/build_packages.sh:63-64`, `packaging/install.sh:55-56` use comment-only `awk` | Fixed |
| `check_vuln.sh` docs/wrong exit codes/relative paths | `scripts/check_vuln.sh:18-40` documents/propagates govulncheck v1.11.0 codes and resolves caller paths; `scripts/README.md:201-236` matches | Fixed |
| `LISTENING.md` crash loop too short | `docs/LISTENING.md:445-480` waits for each respawn before next crash (~31 s + handshakes) | Fixed |
| Shutdown-grace docs conflict | `README.md:393-396`, `docs/DEPLOYMENT.md:224-228`, `docs/MIGRATION.md:195-199`, ADR-0003 §2.5, ADR-0005 §2.2 all state normal `<=0` immediate vs startup-error 5 s fallback | Fixed |
| CI hardening omissions | `.github/workflows/ci.yml:98-100` runs systemd-unit + clean-tmp regressions; `:190-196` security job blocking; real-headless job installs sink-only deps | Fixed |

Do not spend v2.2 time re-fixing these; keep them covered by the existing gate/CI and the new regression tests in **T1**. The only residual item from the old review worth doing is a documentation nit (ADR-0004/`.hardened` wording, §7.2), which is not a blocker.

### 2.2 Remaining verified gaps and live defects (source of v2.2 work)

| # | Gap / defect | Current evidence (file:line) | ADR / fix |
|---|---|---|---|
| B1 | Host child env does not strip `VOICEGO_ENGINE_STANDALONE`: `strippedEnvKeys` covers systemd, `PLUGIN_*`, cookie, config, but not `VOICEGO_ENGINE_*`; an operator env with it can put a spawned plugin into standalone/dev mode | `internal/plugin/env.go:29-53`; `pkg/sdk/engine/sdk.go:55,158-160` | P3; ADR-0007 §2.9 |
| B2 | Discovery order is inverted (`/usr/libexec` before `/usr/local/libexec`), lacks per-user dir, name regex, shadow WARN, and permission checks; `isExecutableFile` only checks regular+exec bit | `internal/plugin/discovery.go:20-21,38-55,81-132,138-148` | P4; ADR-0007 §2.6, §2.9 |
| B3 | `plugin_dir` is mandatory; enabled `config` is mandatory/readable; `validate=strict` is parsed but inert | `internal/config/types.go:150-193`; `internal/config/validate.go:352-420` (checks at 357-360, 400-406) | P4; ADR-0007 §2.6–2.7 |
| B4 | Lint rejects unset `plugin_dir`/no entries, never force-validates lazy engines, and lacks discovered-unconfigured/shadow/permission/catalog diagnostics | `cmd/voicegod/lint.go:39-110`; `cmd/voicegod/enginedefault.go:20-68`; `internal/plugin/supervisor.go:61-225` | P5; ADR-0007 §2.6–2.7 |
| B5 | Host PCM parser defaults unknown format → S16LE, zero rate → 22050, zero channels → 1; no mono/alignment/constant-format validation before the sink | `internal/dispatch/synth_grpc.go:29-59` | P3; ADR-0007 §2.5, §2.10 |
| B6 | Utterance ID is `u-<client>-<msg>` with no attempt suffix; a late Cancel for an abandoned attempt/retry can match a later attempt | `internal/dispatch/synth_grpc.go:62-68`; call site `internal/dispatch/triple.go:681` | P3/R1; ADR-0007 §2.2 rule 6, ADR-0008 §2.2 |
| B7 | SDK `Version="1.0.0"`; SDK validates no PCM; getInfo only stamps zero version fields; `Adapt`/`Serve` have no panic recovery or ctx→gRPC status mapping; errors unbounded | `pkg/sdk/engine/sdk.go:48,156-185`; `pkg/sdk/engine/adapt.go:24-46,76-107`; `pkg/sdk/engine/chunker.go:20-36,76-89` | P2; ADR-0007 §2.8.4, §2.10 |
| B8 | Shipped engine plugins import `voicego/internal/types` for language helpers (9 imports); no public language helper exists in `pkg/api/types` | `cmd/voicego-engine-espeak/{backend_stub.go:14,catalog.go:6,engine.go:16}`, `cmd/voicego-engine-espeak-ng/{catalog.go:6,backend_stub.go:15,engine.go:16}`, `cmd/voicego-engine-piper/catalog.go:12`, `cmd/voicego-engine-rhvoice/{catalog.go:6,engine.go:13}`; implementation in `internal/types/language.go:18,194,211` | P1; ADR-0007 §2.3–2.4 |
| B9 | Host accepts `name` only if exact; `negotiateVersion` checks major/name and logs older minor, but does not validate `sdk_version` (should be diagnostic) or document effective-minor/MAJOR mismatch behavior consistently; catalog/version contract checks incomplete | `internal/plugin/plugin.go:542-655` (`negotiateVersion` 637-650); `internal/plugin/catalog.go:76-115,125-163` | P3/P5; ADR-0007 §2.1–2.2, §2.10–2.11 |
| B10 | PAUSE/RESUME are wire-only no-ops: no dispatcher pause state, no sink/arbiter pause, 704/705 never emitted | `internal/server/session.go:986-998`; `internal/dispatch/dispatch.go:111-117`; `internal/dispatch/arbiter.go:57-67`; `internal/types/notification.go:7-18`; `internal/ssip/writer.go:126-137` (tags exist) | R1–R3; ADR-0008 |
| B11 | ALSA/JACK sinks reject F32LE; ALSA accepts up to 2 channels; adapters' `Write` only reacts to rate, ignoring chunk encoding/channels; F32LE engine output cannot play through real sinks (host prewarm skips F32LE at `main.go:155`; lazy open passes F32LE and fails Open) | `plugins/output/alsa/alsa.go:44-50`; `plugins/output/alsa/apisink.go:132-145,246-252`; `plugins/output/jack2/jack2.go:99-109`; `plugins/output/jack2/apisink.go:163+,318-323`; prewarm `cmd/voicegod/main.go:79-105,125-156` | A1/A2/R3; ADR-0007 §2.5, ADR-0008 §2.3–2.4 |
| B12 | `sink.Plugin` has no pause; `Caps` lacks `Pausable`; null has no controller | `pkg/api/sink/sink.go:46-127,174-182`; `plugins/output/null/apisink.go:25-58` | R3; ADR-0008 §2.3 |
| B13 | Documentation drift vs code: SDK `--standalone` CLI claim, required config/`plugin_dir`, inert `strict`, Cancel order/capability wording, IPC cancellation order, SPEC deferred statements, WIRE_DIVERGENCES ack-only statements | `docs/PLUGIN_SDK.md:87,117-145,342-345`; `docs/ENGINE_CONTRACT.md:46,154-159`; `docs/IPC_PROTOCOL.md:257-268`; `docs/CONFIG.md:64,165-191,234-240`; `docs/SPEC_V2.md:24-25,148-151,708-712,913-920,1103-1116,1258-1259`; `SSIP_VERBS.md:67-71,139-140,213-217`; `docs/WIRE_DIVERGENCES.md:10-11,85-106,219-230,341`; `examples/README.md:6-8,30,37-53` | D1/D2; ADR-0007 §2.8.5; ADR-0008 §2.9; ADR-0009 |
| B14 | Prewarm tests assert F32LE is discarded/reopened and stereo chunks are accepted; these encode old format rules | `internal/dispatch/prewarm_format_test.go:93-170,184-222` | A2; ADR-0007 §2.5 |

Verified accurate (no action): plugin runtime socket dirs are already created/verified `0700` (`internal/plugin/runtime.go:18-90`, tests `runtime_test.go`, `supervision_test.go`); `forwardMinor2Params` already withholds minor-2 fields from older plugins (`internal/dispatch/triple.go:561-620`); notification bits `NotifyPause`/`NotifyResume` and SSIP event tags 704/705 already exist; `SampleFormatFromProto` already returns `ok=false` for unknown values (`pkg/api/types/types.go:95-109`).

### 2.3 Verification scope of this report

- Inspected: git status/history, ADRs 0001–0006, roadmap/anamnesis/conformance/supervision reports, reviewer reports, `pkg/api/**`, `pkg/sdk/engine/**`, `internal/{plugin,config,dispatch,server,ssip,types,sink}/**`, `plugins/output/**`, `cmd/voicegod/**`, docs and packaging/CI scripts.
- Not run (per brief): builds, tests, lint, daemons, audio. No baseline numbers are claimed; existing measurements remain in `docs/reports/bench-baselines/` and implementation must measure new pause timings live.

---

## 3. Plugin contract v1.2 — gaps, API/SDK changes, tooling and tests

Normative contract: ADR-0007. This section gives the concrete audit and the exact additive changes.

### 3.1 Can a third-party engine be built purely on `pkg/api/engine/v1` + `pkg/sdk/engine`?

**Yes, after the gaps in §3.2 are closed; today it is *almost* possible but not cleanly.** The SDK itself imports only public packages (`pkg/sdk/engine` → `pkg/api/engine/v1`, `pkg/api/types`), and `pkg/api/engine/v1` is self-contained. The blockers today are:

1. **Language matching helpers are internal** (`internal/types/language.go`). The four shipped plugins import them (9 files, B8); an external plugin must reimplement BCP-47 normalisation/matching or be wrong for catalog lookups. This is the only hard source-level public-boundary gap.
2. **Module resolution**: `go.mod` declares `module voicego`, so an out-of-tree plugin must use `replace voicego => <checkout>` or `go.work` (planned nested `examples/external-engine` proves this). No rename/extraction in v2.2.
3. **Tooling/proof is missing**: no `enginetest` kit, no binary verifier, no external example, no scaffold; the SDK's own docs disagree with its behaviour (`--standalone`, required config, validation).
4. **Host runtime contract is lenient/incomplete**: malformed PCM is silently coerced, `validate=strict` is inert, discovery/permissions/env hygiene are incomplete, `plugin_dir`/`config` are mandatory. A third party can write a plugin but the host will not guard it safely or configure it ergonomically.
5. **SDK hardening gaps** (B7): unknown formats silently become S16LE in the chunker, mid-utterance format changes are flushed instead of rejected, and panics in `Info`/`Synthesize`/etc. crash the plugin process without a bounded gRPC error.

Design decisions that follow (all frozen in ADR-0007):
- Protocol MAJOR 1 / MINOR 2 (`pkg/api/engine/v1/version.go:24-48`) and go-plugin handshake/cookie stay **unchanged**; no proto/RPC changes in v2.2.
- Effective minor = `min(host_minor, plugin_minor)`; host withholds fields above plugin minor (already implemented in `forwardMinor2Params`); plugins tolerate missing newer fields; MAJOR mismatch / name mismatch / invalid Validate = EXCLUDED (strict: boot fatal); raw zero version fields treated as minor 0 with host defaults.
- Additive-only minor policy; no opportunistic bumps; MAJOR requires new proto package + cookie + ADR.
- Engine name must match binary suffix exactly; v2.2 name regex `[A-Za-z0-9][A-Za-z0-9._-]*`; discovered unconfigured binaries are never executed.
- `Cancel` is always callable by the host (500 ms fire-and-forget; `accepted` advisory); `supports_cancel` is capability metadata, not a gate on whether Cancel may be called. Update docs that claim otherwise (B13).
- `sdk_version` is diagnostic metadata only; `Version = "1.2.0"`; SDK semver tracks the contract additively; no minimum-host enforcement in v2.2.
- Error semantics table in ADR-0007 §2.10 is frozen: cancellation → 703/no error; other gRPC status/data violation → text `703`, binary id-carrying `502`; engine-dead at admission stays `503 ERR ENGINE_DEAD`; messages ≤1 KiB; no secrets.
- Third-party sinks remain in-process/compile-time (`internal/sink/factory/factory.go:39-54`); `pkg/api/sink` additive only.

### 3.2 Exact gaps (file:line) and required changes

#### A. Public boundary and SDK

| Gap | Current anchor | Required change |
|---|---|---|
| Internal language helpers | `internal/types/language.go:18,194,211`; 9 engine imports listed in B8 | Add `pkg/api/types/language.go` exporting `NormalizeLanguageTag`, `MatchLanguage`, `PrimaryLanguageSubtag` (same semantics/tests); migrate the 9 engine files to `voicego/pkg/api/types`; keep `internal/types` wrappers only if needed (canonical implementation lives in public package); boundary test rejects any `voicego/internal/` import in `pkg/api/**`, `pkg/sdk/**`, `examples/**`, `cmd/voicego-engine-*`. |
| SDK version stale | `pkg/sdk/engine/sdk.go:48` (`Version = "1.0.0"`) | Set `Version = "1.2.0"`; test constant; keep GetInfo auto-stamp (author explicit values preserved). |
| SDK PCM validation missing | `pkg/sdk/engine/chunker.go:20-36` (unknown format falls to 2-byte math, zero rate/channels guarded only by `minChannels`), `:76-89` (format/rate change flushes pending instead of error), `pkg/sdk/engine/adapt.go:123-145` (`sdkSink.WritePCM` forwards bytes unvalidated) | Validate each `WritePCM`: non-empty chunks require format in {S16LE,F32LE}, channels==1, rate>0, `len(pcm) % (channels*bytesPerSample) == 0`; one constant `(rate, channels, format)` per Synthesize; reject changes with clear error before emitting; `chunkByteSize` no unknown→S16LE default; event-only/empty writes allowed as before; first-chunk-as-early-as-possible behavior preserved. |
| SDK RPC hardening absent | `pkg/sdk/engine/adapt.go:14-46` (GetInfo stamps only zeros; no recover), `:76-107` (Synthesize/Cancel raw), `pkg/sdk/engine/sdk.go:156-185` (Serve installs no interceptors) | Recover panics in every RPC handler (unary via interceptors for Route A `EngineServiceServer` in `Serve`; streaming terminate stream `codes.Internal`, log stack at ERROR); map `context.Canceled`→`codes.Canceled`, `context.DeadlineExceeded`→`codes.DeadlineExceeded`, preserve existing gRPC status; truncate error strings ≤1024 bytes; tests for unary/streaming panic + ctx cancel. |
| SDK docs/behaviour drift | `pkg/sdk/engine/sdk.go:84-86,111-133,141-185,191-230`; `docs/PLUGIN_SDK.md:87,117-145,342-345`; `examples/README.md:30` | SDK does **not** parse `--standalone`; only `VOICEGO_ENGINE_STANDALONE` env or `WithStandalone(addr)` enters standalone; document correctly (do not add CLI parsing unless separately designed). `ConfigPath`/`ConfigBytes`: host omits `VOICEGO_PLUGIN_CONFIG` when `config` empty; `ErrNoConfig` means use defaults; docs table says config required — fix. `GetInfo` auto-stamp stays. |
| Public types helpers / enum defaults | `pkg/api/types/types.go:95-124`: `SampleFormatFromProto` ok=false unknown (good); `ToProto` returns S16LE for unknown | Keep `ToProto` behavior for valid values; add tests asserting unknown enum never reaches a sink (host rejects before conversion). Document that `ToProto` callers must validate; no breaking change. |

#### B. Host runtime, discovery, config, lint

| Gap | Current anchor | Required change |
|---|---|---|
| Env leak | `internal/plugin/env.go:29-53` | Strip `VOICEGO_ENGINE_STANDALONE` and all `VOICEGO_ENGINE_*` control variables (re-add only `enginev1.MagicCookieKey` and, when non-empty, `enginev1.PluginConfigEnv`); keep `PLUGIN_*`, systemd, `SkipHostEnv=true`; test host env set → child receives no standalone env and no 127.0.0.1:7700 listener. |
| Discovery | `internal/plugin/discovery.go:20-21,38-55,81-132,138-148` | Order as ADR-0007 §2.6: `plugin_dir` → per-user `$XDG_DATA_HOME/voicego/plugins` (fallback `$HOME/.local/share/voicego/plugins`; skip unresolvable/unreadable, never fail boot) → `/usr/local/libexec/voicego` → `/usr/libexec/voicego`. Enforce name regex, cross-dir shadow WARN at boot + detailed lint report, same-dir duplicate fatal, resolve symlinks and check resolved file + resolved parent directory `mode&0o022 != 0` (exclude/ERROR). Only executable regular files; log unreadable dirs; `plugin_dir` removable/empty. |
| Config schema | `internal/config/types.go:150-193`; `internal/config/validate.go:352-420`; docs `docs/CONFIG.md:165-191,234-240`; `docs/INSTALL.md:160-166` | Make `plugin_dir` optional (empty ⇒ defaults), enabled `config` optional (empty ⇒ omit env; non-empty ⇒ readable regular file as today), wire `validate` per entry to supervisor (`EngineSpec` field), keep zero-engine fatal; update comments/config docs/INSTALL. |
| Validate policy | `internal/plugin/supervisor.go:22,61-225`; `cmd/voicegod/enginedefault.go:20-68`; `cmd/voicegod/lint.go:62-110` | Add strict policy: boot fails (non-zero, clear diagnostic) if any enabled eager engine is missing binary or fails spawn/handshake/negotiate/Validate; lazy specs preflight binary discovery/config readability at boot; lazy strict failure at first spawn returns engine failure for that SPEAK and logs ERROR, daemon stays up; warn unchanged. Lint forces `EnsureReady` for every enabled lazy engine, evaluates failures per policy, exit non-zero only on ERROR; add all ADR §2.6 diagnostics (unconfigured discovered binary WARN+snippet; shadow WARN; duplicate/permission ERROR; catalog duplicates/bad tags/unlisted voice languages/global defaults). Preserve release config lint exit 0 (optional warn-excluded engines). |
| Version/catalog checks | `internal/plugin/plugin.go:542-655` (`negotiateVersion` 637-650); `internal/plugin/catalog.go:76-163` | Keep MAJOR/name checks; document/log effective min and SDK version diagnostic; treat raw zero version as minor 0; validate `EngineInfo.default_format` known; do not fail the host on old minor; catalog first-wins tolerance at runtime but lint/`enginetest` report contract violations; tests for host accepting minor 0/1/2/3 and rejecting major 0/2/name mismatch. |
| PCM parser / utterance ID in dispatch | `internal/dispatch/synth_grpc.go:29-68`; call site `internal/dispatch/triple.go:681`; `internal/dispatch/triple.go:1032-1290` | Replace `pcmFormatToSink`/`chunkFormat` defaults with strict parse returning an error for non-empty chunks (format enum known, channels==1, rate>0, frame-aligned, constant across utterance); validate before acquiring/using sink; map failure as post-admission synth failure (text 703/binary 502, log reason); event-only chunks allowed with zero format; `utteranceID` takes attempt/segment suffix `u-<client>-<msg>-<attempt>` and both Synthesize and matching Cancel use it. |
| Error mapping / session | `internal/server/session.go:2682-2800` (OnBegin/End/Cancel/Index/OnError), `internal/dispatch/triple.go:658-890` | Keep existing mapping (engine-dead 503, text 703, binary id-carrying `502`); route new validation/pause failures through same path; tests for each class and no events after terminal. |

#### C. PCM/sinks and prewarm (also §6)

| Gap | Current anchor | Required change |
|---|---|---|
| Sinks reject F32LE / ignore encoding | `plugins/output/alsa/alsa.go:44-50`; `plugins/output/alsa/apisink.go:132-145,246-252`; `plugins/output/jack2/jack2.go:99-109`; `plugins/output/jack2/apisink.go:163+,318-323`; `plugins/output/null/apisink.go:25-58` | Add shared `internal/sink/pcmconv.go` F32LE→S16LE (clamp/round/NaN→0/no dither, exact bytes); adapters accept mono S16LE/F32LE at Open/Write, normalise F32LE internally to S16LE pipeline, reject unknown encodings/channels per contract; preserve stream config rate changes; null accepts any format and no-ops. |
| No pause API | `pkg/api/sink/sink.go:46-127,174-182`; `plugins/output/null/apisink.go`; ALSA/JACK writer/backend files | Implement ADR-0008 §2.3–2.4: `pkg/api/sink/pause.go`, `Caps.Pausable`, null no-op, ALSA hardware/drop fallback, JACK RT gate; tests. |
| Prewarm skips F32LE / tests encode old rule | `cmd/voicegod/main.go:79-105,125-156`; `internal/dispatch/prewarm_format_test.go:93-222`; docs `docs/CONFIG.md:64` | Prewarm opens at engine `DefaultFormat` (S16LE or F32LE) when mono known; skip only unknown/non-mono; keep arbiter drop/reopen defense for actual chunk mismatch; update tests and docs. |

#### D. Tooling and docs

| Gap | Current anchor | Required change |
|---|---|---|
| No external example / conformance kit / CLI | `examples/README.md:6-8,37-53` says examples are in root module and recipe copies to `cmd/`; no `pkg/sdk/engine/enginetest`, `cmd/voicego-plugin`, `examples/external-engine` | Add ADR-0007 §2.8 items: nested external module (`module example.com/voicego-engine-hello`, `require voicego v0.0.0`, `replace voicego => ../..`), kit API `CheckServer`/`CheckEngine`/`CheckBinary`, CLI `init`/`check`, tests and docs. |
| Docs drift | B13 anchors | New `docs/PLUGIN_CONTRACT.md` and `docs/PLUGIN_DEV.md`; update ENGINE_CONTRACT, PLUGIN_SDK, IPC_PROTOCOL, CONFIG, ENGINES, INSTALL, SPEC_V2, README, examples README, matching ADRs; explicitly document trust model (no sandbox), permissions, per-user/system paths, optional config, strict/warn semantics, error table, F32LE/mono rules, no dynamic sinks. |
| Protocol/ADR docs | B13 + §5 + §7 | Update SSIP_VERBS/WIRE_DIVERGENCES/SPEC_V2/Orca README/LISTENING for real PAUSE/RESUME and BLOCK/HISTORY deferral; ADR decisions already written. |

### 3.3 Public API/SDK additions (additive summary)

```go
// pkg/api/types/language.go (new)
func NormalizeLanguageTag(tag string) string
func MatchLanguage(a, b string) bool
func PrimaryLanguageSubtag(tag string) string

// pkg/sdk/engine — existing interfaces unchanged; semantic hardening:
const Version = "1.2.0" // was 1.0.0
// Serve(impl, opts...) installs panic-recovery/error-mapping interceptors.
// Adapt(e) validates PCM in Sink.WritePCM and recovers RPC panics.
// ConfigPath/ConfigBytes: ErrNoConfig is valid when host omits config.

// pkg/sdk/engine/enginetest (new public package)
func CheckServer(t testing.TB, impl enginev1.EngineServiceServer)
func CheckEngine(t testing.TB, impl enginesdk.Engine)
func CheckBinary(t testing.TB, path string, cfgPath string)

// cmd/voicego-plugin (new binary)
// init <name> [--dir PATH] [--voicego PATH] [--force]
// check <binary> [--config PATH] [--json]

// pkg/api/sink/pause.go (new) + Caps.Pausable (additive)
type PauseController interface {
    Pause(ctx context.Context) error
    Resume(ctx context.Context) error
}
type Caps struct {
    StreamConfigurable bool
    EventSource        bool
    Pausable           bool // additive
}
```

Frozen/not changed: `pkg/api/engine/v1` proto fields/RPCs/handshake constants (`ProtocolVersion=1`, `ProtocolMinor=2`, cookie `VOICEGO_ENGINE_PLUGIN=voicego-engine-v1-9f3c7a21`, `PluginName="engine"`); `pkg/api/sink.Plugin` six required methods; `pkg/api/engine/v1` `PCMFormat` enum values; `pkg/sdk/engine.Engine`/`Sink` method sets. `Request.GroupID` and `internal/ssip` codes 330/331/332 are **not** added in v2.2 (ADR-0009).

### 3.4 Documentation layout and test acceptance for plugin contract

- New docs: `docs/PLUGIN_CONTRACT.md` (normative: versioning/handshake/RPC/catalog/PCM/errors/security/discovery/config) and `docs/PLUGIN_DEV.md` (quickstart, external module with `replace`/`go.work`, build/install, `enginetest`/`voicego-plugin`, `--lint`, logging, standalone debugging, troubleshooting).
- Updated docs: `docs/ENGINE_CONTRACT.md`, `docs/PLUGIN_SDK.md`, `docs/IPC_PROTOCOL.md`, `docs/CONFIG.md`, `docs/ENGINES.md`, `docs/INSTALL.md`, `docs/SPEC_V2.md` §1–§5/D-V2-3, `README.md` plugin-author section, `examples/README.md`, `contrib/orca/README.md` (PAUSE implemented, BLOCK still deferred), `SSIP_VERBS.md`, `docs/WIRE_DIVERGENCES.md`.
- Tests/acceptance (ADR-0007 §5): version/name/minor tests (accept 1.0/1.1/1.2/1.3; reject major 0/2; withhold minor-2 fields for older plugins); import-boundary scan; moved language tests; discovery/config/lint/env/permission tests; SDK chunk/panic/ctx tests; `enginetest` self-tests against skeleton, external example and a deliberately broken fake; CLI `init`/`check` tests; strict PCM tests across host/SDK/sinks; prewarm F32LE tests; no stale doc claims (`strict` inert, `config`/`plugin_dir` required, `--standalone` flag, stale Cancel claims).

---

## 4. PAUSE/RESUME (G9) — implementation contract summary

Normative contract: ADR-0008. This section is the quick index for implementers; every invariant below is repeated/tested in ADR-0008 §2.1–2.9 and §5.

### 4.1 SSIP state machine and wire

| Aspect | Contract |
|---|---|
| Scope grammar | Shared `parseScopeArgs` (`session.go:1129-1153`): omitted/`self` = caller; `all` = every live session at command time (caller included; future sessions unaffected); positive integer = client UID (`HISTORY GET CLIENT_ID`); numeric `<=0` → `406 ERR ID DOESNT EXIST`; other token → canonical `514 ERR PARAMETER INVALID` / legacy `410 ERR INVALID PARAM`; unknown positive UID = success no-op. Missing scope accepted as self (lenient voicego divergence). |
| Replies | `PAUSE [scope]` → `211 OK PAUSED`; `RESUME [scope]` → `212 OK RESUMED`. Replies acknowledge the gate; they do not wait for audio/engine work. |
| Client state | One **level-triggered** pause gate per client; persists across messages until changed, STOP/CANCEL or disconnect cleanup; duplicate PAUSE no-op; RESUME while unpaused no-op; quick PAUSE/RESUME may coalesce with no events/glitch. |
| Events | `704 PAUSED` and `705 RESUMED`, gated by the message's admission notification snapshot (`NotifyPause`/`NotifyResume`; pre-existing bits in `internal/types/notification.go`). `704` only for a message that has already started (`701` transition occurred); one `704` per observed pause episode; one `705` on actual resume. Paused→canceled emits `704` then exactly one terminal `703`, no `705`. No events after terminal. Reply-vs-event order unspecified; FIFO event order `225 < 701 < 704 < 705 < terminal` for a message. `704`/`705` are advisory drops on saturated writer (terminal remains critical). |
| STOP/CANCEL/cleanup | `STOP` and `CANCEL` clear the target pause gate as well as cancelling. Order: cancel active contexts first, then clear gate, so a paused worker observes cancellation/preemption and emits `703`, not `705`/audio. `STOP`: active ends 703 (after 704 if emitted); queued survive and start after gate clear. `CANCEL`: active+queued cancel (`703` each, no `701`), worker retires, gate cleared/deleted. Session cleanup `CancelClient` clears pause entries. Unknown UID no-op. |
| Multiple utterances | All of a paused client's messages pause: active is paused at sink after 701; queued messages wait before pop (no events, no audio); if a message was admitted while paused, it still gets `225` under the admission callback (queue-full behavior unchanged) and waits; empty/whitespace SPEAK popped while paused waits like any request (if popped before pause, its synchronous `701`+`702` terminal wins, no 704/705). |

### 4.2 Dispatcher/session additions (must be exact)

```go
// internal/dispatch/dispatch.go — additive event interface; existing EventSink stays valid.
type PauseEventSink interface {
    OnPause(types.MessageID)
    OnResume(types.MessageID)
}
func (d *Dispatcher) PauseClient(clientID types.ClientID)
func (d *Dispatcher) ResumeClient(clientID types.ClientID)
```

- `clientPause` per `ClientID`: `mu`, `paused bool`, broadcast channel `changed chan struct{}` closed and replaced on every transition; waiters loop on `state()`/`changed` and never poll; `pauseMu` is a leaf lock (never held while taking `Dispatcher.mu`, `worker.stateMu`, or calling event sinks); global order `Dispatcher.mu -> worker.stateMu` unchanged. Entries created lazily, removed on `CancelClient`/`CancelAll`, cleared on `StopClient`/`StopAll` without deleting needed entries. `PauseClient`/`ResumeClient` non-blocking. `session` implements `PauseEventSink` with compile assertion; `OnPause`/`OnResume` read `activeMaskFor(msgID)` without deleting and enqueue 704/705 via `s.event`; absent active ID means late callback dropped.
- `tripleWorker.run` checks the client pause state before `popNextActive`; paused worker waits on change channel/quit, leaves lanes, aging and queue untouched; idle TTL never removes a worker with pending requests. Every active request carries `begun` (crosses 701; independent of notification mask) and `pauseEpisode` (704 emitted) across pause/retry attempts. New `segPaused` outcome.
- **Pre-Write attempt abort:** derive `attemptCtx := context.WithCancel(reqCtx)`; before first successful `lease.Write`, one watcher goroutine per attempt observes pause and cancels `attemptCtx` (not `reqCtx`). All blocking steps (gate, EnsureReady, Synthesize open, first Recv, Acquire) observe `attemptCtx`. On pause, cancel plugin utterance via existing fire-and-forget `Cancel` (old utterance ID), release gate, release/cancel any acquired lease with no audio written, stop/join watcher, return `segPaused`. If `begun == false`: no 701/704/705; resume restarts attempt. If `begun == true`: emit 704 once if needed, wait for resume/cancel, emit 705, retry with `begun == true` (no duplicate 701); no audio was written so nothing replays.
- **Pause during in-flight first `Write`:** let Write complete/fail; failure keeps normal classification; on success enter in-audio lease loop.
- **In-audio loop:** check pause before each select and after select returns (stash one pending recv/EOF until resume; do not process while paused). On paused: call `lease.Pause(ctx)`; if ctx/preemption/revocation error → normal cancel path (no 704/705); non-context error → stream failure (no 704); if unpaused already when Pause returns → call `lease.Resume(ctx)` and continue with no events; else emit 704 once, stop/drain `recvTimer`, wait on ctx/preempted/pause change (worker does not read recvCh; HTTP/2 flow control stalls engine; health checks continue). On resume: call `lease.Resume(ctx)`; success → emit 705, clear episode, reset recvTimer to full `InterChunkDeadline`, process pending; failure → terminal failure/no 705; cancel/preempt while paused → wake, no Resume/705, terminal 703; sink Cancel clears paused. Once `lease.Drain` starts, terminal wins: pause during Drain emits no 704/705 and does not defer 702; pause gate remains set for future messages.
- **Between segments** (opt-in `VOICEGO_SEGMENT_SPEAK=1`): check pause before next segment; begun true may emit 704/705 around wait; single terminal; no duplicate 701/702.
- **Attempt-unique IDs:** `u-<client>-<msg>-<attempt>` for Synthesis and its matching Cancel; prevents late Cancel hitting a retry. All existing ordering invariants hold (225 first, exactly one terminal, no 701/704/705 after terminal, one active lease/episode per message, callbacks never under stateMu/pauseMu; safeOnPause/safeOnResume recover panics).

### 4.3 Sink/arbiter contract

```go
// internal/dispatch/arbiter.go — Lease additions (internal; update test fakes)
type Lease interface {
    Write(ctx context.Context, chunk apisink.AudioChunk) error
    Drain(ctx context.Context) error
    Cancel(ctx context.Context) error
    Release()
    Preempted() <-chan struct{}
    Wrote() bool
    Pause(ctx context.Context) error
    Resume(ctx context.Context) error
}
```

- Public `pkg/api/sink.PauseController` + `Caps.Pausable` (§3.3). Single-owner calls only from arbiter executor, serialized with Write/Drain/Cancel/Close; Pause only after ≥1 Write before terminal; Resume only after Pause; idempotent; no active stream is no-op; ctx-bound; no RT allocation/log/Go; no underrun accounting while paused; Drain resumes first then drains; Cancel always accepted/discards/clears; Close clears; closed/unopened returns error; null implements no-op + `Pausable=true`.
- **Arbiter:** new `arbReqPause/arbReqResume`, `execPause/execResume`; `sinkLease.paused`/`pauseApplied`; control validates lease active/nonterminal/not released/revoked; idempotent; stuck → `ErrSinkStuck`; no controller → reply nil immediately (host fallback keeps lease, no sink call, buffered audio plays out); controller op via executor with caller ctx + lease ctx; success sets `pauseApplied`; ctx cancel/revoke clears state without marking handle broken; device error marks handle broken; Resume mirrors; `handleWrite`/`handleDrain` reject while paused; `rejectQueuedLeaseOps`, `opReferencesLease`, `terminalConflict`, `handleCancel` clear pause and FIFO after in-flight Pause; preemption works on paused lease (revokes, residual Cancel after in-flight, 703 no 705, metrics normal); device loss/reset clears pause/rejects queued/revokes; close/shutdown cancels workers and never hangs; wedge timer/teardown budget/ErrSinkStuck applies to Pause/Resume. One active lease per module; paused lease still occupies active; waiters unchanged. Full failure table: ADR-0008 §2.5.
- **Engine interaction:** no proto/SDK/engine plugin changes; pause stops reading recvCh so HTTP/2 flow control stalls engine; stream ctx stays open; health checks continue; timers stopped/drained and reset full inter-chunk deadline; pre-begin abort sends fire-and-forget Cancel; in-audio pause sends no Cancel; STOP/CANCEL uses existing cancel path. Failure/data errors map to 703 (text) / id-carrying 502 (binary); engine-dead admission 503.
- **Lease-hold limitation (Q5):** a paused active lease holds the module; other clients wait, subject to existing priority/aging/IMPORTANT preemption (which may cancel paused lease with 703 after 704, no 705). Only active lease can pause at sink; other requests pause at pre-lease gate. Lease suspension/requeue is v2.3+ (out of scope).

### 4.4 ALSA/JACK/null implementation

- **ALSA** (`plugins/output/alsa`): `APIPlugin` implements `PauseController`, `Caps.Pausable=true` (`apisink.go:71-82`); writer commands `cmdKindPause`/`cmdKindResume` on pinned writer thread; `Pause`: no-op if already paused/no active stream; real backend `snd_pcm_pause(pcm,1)` (exact position) else fallback `snd_pcm_drop`, reset front resampler, `needsPrepare=true`, re-arm continuation preserving `uttFrames`/`armedRate`, no new utterance BEGIN; Resume: `snd_pcm_pause(0)` or soft clear; Drain clears pause/resumes first then existing tail/silence/drain; Cancel clears pause then existing drop/reset/needsPrepare; Close clears; stub `pcmHandle` paused flag models pending freeze/no fabricated underruns and supports both paths; ≤ ~30 ms + downstream drop in fallback; no xrun count while paused.
- **JACK** (`plugins/output/jack2`): `APIPlugin` implements controller/`Caps.Pausable=true` (`apisink.go:104-114`); C shim adds `_Atomic int paused` + `voicego_jack_set_paused(ctx,int)`; process callback order `active==0` discard → `paused==1` zero ports, return 0, no ring advance, no underrun → normal; writer Pause/Resume toggles atomic without resetting resampler/streaming/prefill/utterFrames; Drain clears paused first; Cancel clears paused + active false discard; Close clears; stub mirrors gate; real-tag compile and `/live-test` dummy JACK validates ≤2 periods silence, zero underrun delta, exact resume, immediate cancel, no glitch.
- **Null**: no-op controller + `Caps.Pausable=true`; test fallback also uses a fake sink without controller.

### 4.5 Timing, test matrix and acceptance

- Timing targets from ADR-0008 §5.5 (measure on `/live-test` loopback/dummy devices):
  - `211`/`212` replies bounded only by session enqueue.
  - Pause-to-silence with controller: JACK default 1024@48 kHz p95 ≤ 50 ms, p99 ≤ 100 ms (≤ two periods); ALSA hardware p99 ≤ 50 ms on tested loopback/pipewire, fallback drop p99 ≤ 10 ms; resume-to-audible p99 ≤ 100 ms with buffered data (≤ two periods + one host chunk; report conditions and exclude/inclusion of post-flow-control synthesis separately).
  - Host fallback p99 ≤ 250 ms with default JACK 8-period ring/ALSA 30 ms buffer; zero underrun delta during pause for JACK/ALSA.
  - Pause duration >5× `InterChunkDeadline` (e.g. 50 ms injected, pause ≥250 ms) produces zero wedge/restart/errors; post-resume stall still fails; no first-chunk deadline while parked pre-begin.
  - No overhead on unpaused path: no polling/timers added; only a loop/chunk state check; existing latency benches unchanged.
- Required tests (full list ADR-0008 §2.9 item 5 / §5): all scope/duplicate/coalesce cases; event masks/order/multiple messages/multi-client/multi-triple; pre-chunk/gate/lease-acquire pause; after-701-before-first-Write; engine gate/lease/recv flow control; STOP/CANCEL/preemption/device-loss/shutdown; arbiter wedged Pause/Resume + error paths; race/synctest; F32LE+pause continuity; sink ALSA hw/fallback, JACK stub/real RT gate, null; live `/live-test` Python `SSIPClient.pause/resume` + raw SSIP on isolated daemon/loopback/dummy JACK; never production service/audio. Test-engineer owns new integration/live test files; go-engineer/c-cpp own package unit tests and fake updates.

### 4.6 Documentation updates required for PAUSE/RESUME

`SSIP_VERBS.md` (real pause semantics, events, scope, lease limitation), `docs/WIRE_DIVERGENCES.md` (remove G9 deferral; document lease-hold limitation, event gating/coalescing, STOP/CANCEL precedence), `docs/SPEC_V2.md` (PAUSE/RESUME no longer ack-only, code/event notes), `docs/IPC_PROTOCOL.md` (engine unchanged; flow-control/watchdog behavior), `docs/CONFIG.md`/plugin docs (sink `Pausable`), `contrib/orca/README.md` (PAUSE no longer ack-only; BLOCK still deferred), `docs/LISTENING.md` (pause/resume listening checks), `docs/adr/0001`/`0002` (already amended; no body rewrite). `docs/WIRE_DIVERGENCES.md`, `SSIP_VERBS.md` currently state ack-only at lines listed in B13.

---

## 5. BLOCK (G7) and HISTORY decisions

### 5.1 BLOCK — deferred to v2.3 (ADR-0009)

**Decision:** do **not** implement BLOCK grouping in v2.2. Keep `BLOCK BEGIN`/`END` ack-only (`260`/`261`; `internal/server/session.go:2101-2111`), add no `330`/`331`/`332`, no `Request.GroupID`, no group-aware equal-priority preemption. ADR-0009 records the rationale and the full v2.3 target contract.

**Relation to ADR-0002:** §2.2's deferral of equal-priority `TEXT`/`NOTIFICATION` preemption remains in force through v2.2 (ADR-0002 status/changelog amended). Strict-higher preemption, bounded queue, lanes, aging, 225 ordering and Amendment 1 STOP/CANCEL are unchanged. PAUSE/RESUME (ADR-0008) integrates without depending on `GroupID` and does not change scheduling rules. Implementing BLOCK in v2.3 requires ADR-0002 Amendment 2; Q4 (whether standalone TEXT self-preemption matches user expectations) should be confirmed with a small stock-speech-dispatcher probe before coding; fallback option is block immunity without standalone eviction, recorded in the amendment.

**Why defer (summary):** M effort competing with PAUSE and plugin contract for the same session/dispatch files; visible change to pipelined standalone `TEXT` (Orca uses `MESSAGE`, unaffected, but raw clients/scripts may rely on queueing); requires Q4 confirmation and gating-matrix tests; no v2.2 dependency; ack-only divergence is already documented. Full target contract (session gid, codes, gate table, `Request.GroupID`, eviction rules, tests) is in ADR-0009 §4 and `docs/reports/2026-12-19-architect-ssip-conformance-contract.md:579-645`.

**v2.2 doc work:** update `SSIP_VERBS.md:68,213-214`, `docs/WIRE_DIVERGENCES.md:10-11,341`, `docs/SPEC_V2.md:24-25,1258-1259`, `docs/ROADMAP.md`, `contrib/orca/README.md` to state BLOCK remains ack-only and is scheduled v2.3; do not claim `332`/gating exists.

### 5.2 HISTORY — keep minimal, test and document (no full store)

- Current behavior is correct and sufficient for libspeechd/Python handshake: `HISTORY GET CLIENT_ID` returns `245-<client_id>` + `245 OK CLIENT ID SENT` (`internal/server/session.go:2079-2097`; code `internal/ssip/codes.go:40`); bare `HISTORY`/`HISTORY GET` → `510` canonical / `413` legacy; every other sub-form (`GET LAST`, `GET CLIENT_LIST`, `GET CLIENT_MESSAGES`, `SORT`, …) → `380 ERR NOT YET IMPLEMENTED` canonical / `299 OK BUT NOT IMPLEMENTED` legacy; `SET HISTORY` self-only with value → 380/299, missing value 510/413, all/uid 514 (`session.go:1560-1564`; verified in `WIRE_DIVERGENCES.md:219-230`).
- **Decision:** no history store, no `GET LAST`/lists/cursors in v2.2 (no demonstrated demand; adds state, ordering and retention complexity; upstream conformance is optional for common clients). Add explicit tests for all forms/reply profiles (canonical + legacy), document that only `GET CLIENT_ID` is implemented and full HISTORY is not scheduled, and remove any wording implying full history is a v2.2 deliverable (`docs/ROADMAP.md`, `SSIP_VERBS.md`, `WIRE_DIVERGENCES.md`). If demand appears later, evaluate a bounded last-N message store as a separate ADR (not blocking pause).

---

## 6. Audio plan (PCM/F32LE, pause, prewarm)

### 6.1 Must-have strict PCM and F32LE

- **Contract:** ADR-0007 §2.5 is normative: non-empty chunk must carry format in {S16LE,F32LE}, `channels==1`, `sample_rate>0`, frame-aligned length; one constant `(rate, channels, format)` per Synthesize/utterance; event-only chunks may have zero fields; unknown enum never defaults S16LE; host validates before sink and treats violation as post-admission failure (text `703`, binary id-carrying `502`); SDK validates same and rejects mid-utterance changes; prewarm uses engine DefaultFormat when mono known.
- **Implementation (c-cpp):**
  - `internal/sink/pcmconv.go` (new): F32LE→S16LE converter per draw: little-endian float32, NaN/±Inf→0, clamp `[-1,1]`, round nearest, `-1→-32768`, `+1→+32767`, no dithering, exact frame length, reusable scratch, tests for boundaries/NaN/Inf/misalignment.
  - ALSA adapter (`plugins/output/alsa/apisink.go` + `alsa.go` open path + writer): accept mono S16LE/F32LE at Open/Write; open inner sink in S16LE (preserve device negotiation/achieved/rate/headroom/resampler); convert F32LE chunks before inner Write; reject unknown format/channels; stream-configurable rate changes as today; `toEngineFormat` only for validated values.
  - JACK adapter (`plugins/output/jack2/apisink.go` + `jack2.go` open): same conversion/validation; internal JACK pipeline remains mono S16LE→stereo float32 ring.
  - Null: no-op accepts formats (already both in internal null; verify APIPlugin writes/converts nothing), `Caps.Pausable=true`.
  - Host/SDK strict parsing per P2/P3, including tests that unknown/non-mono/unaligned/mixed-format chunks fail before sink and produce correct SSIP events.
- **Prewarm A2 (go-engineer):** `engineInfoPrewarmFormat` + `sinkPrewarmPlan` (`cmd/voicegod/main.go:79-156`): when default engine known and mono, open prewarm at its `DefaultFormat` (S16LE or F32LE) at `sink_prewarm_rate_hz`; skip only unknown engine format/non-mono; keep discard-and-reopen (`arbiter_control.go:1422-1450`) as defense; update `internal/dispatch/prewarm_format_test.go` (F32LE default prewarm success and lazy mismatch reopen; stereo chunk now rejected at host validation before open, not accepted as old test assumed) and `docs/CONFIG.md:64` wording.
- **Verification:** unit + race for conversion/adapters; real-tag compile (`alsa_real,jack_real`); `/live-test` ALSA loopback/dummy JACK confirms F32LE and S16LE produce equivalent audible/sample content (account for conversion), pause continuity, zero unwanted resampler reset; no production devices touched.

### 6.2 Should/next audio work (not gating v2.2)

- **piper×ALSA crackle:** owner-reported symptom; not yet diagnosed/profiled in this wave. Schedule perf-engineer/c-cpp investigation after v2.2 must-haves: reproduce on isolated test daemon + ALSA loopback/pipewire, capture xruns/underruns, `MaxChunkFrames`, headroom/resampler and scheduling traces; fix only with evidence; no blind tuning in v2.2. Acceptance: reproducible measurement + regression test or documented non-repro.
- **`MaxChunkFrames` 65536→8192:** measure first-chunk latency/CPU/underrun/allocations on piper and other engines before changing default (current configs default 65536 in `plugins/output/{alsa,jack2}/config.go`); add benchmark/regression evidence; not a v2.2 blocker.
- **Native float pipeline to device:** preserve F32LE through ALSA/JACK instead of adapter normalisation; future minor/next (RT/backend negotiation design needed).
- **Native PipeWire/Pulse sink, piper streaming Path A, engine pool, SIMD:** out of v2.2 (see §9).

---

## 7. Stability, release/CI, documentation and ADR maintenance

### 7.1 Remaining stability/security fixes in v2.2

All real code defects found are in §2.2 rows B1–B14 and are covered by P1–P6/R1–R3/A1–A2. Specifically:
- **Env isolation (B1):** strip `VOICEGO_ENGINE_*` so a plugin cannot accidentally start standalone gRPC on 127.0.0.1:7700 under the host; test env inheritance.
- **Discovery/permissions (B2):** correct `/usr/local` before `/usr` (distro currently shadows local), per-user plugins, reject group/world-writable resolved binary **and** parent directory (`mode&0o022`), symlink resolution, no auto-exec of unconfigured binaries.
- **Strict/inert config (B3/P4):** make `validate=strict` actually fail boot for eager failures and lint-fail lazy failures; optional `plugin_dir`/`config`; keep zero-engine fatal and release config warn-exclusion.
- **Silent PCM/ID defects (B5/B6/B7/B11/B14):** strict validation before sink, no unknown defaults, attempt-unique IDs, F32LE conversion, prewarm update.
- **No regression of already-fixed packaging/CI/release items:** §2.1 list; T1 adds gate/CI coverage where the new code touches build (external example, `voicego-plugin`, boundary test, new real-tag pause/F32LE tests). Preserve `make verify-ldd` hard invariant (voicegod links no TTS libs; `voicego-plugin`/external example must also link no TTS libs by construction, verify in build).

### 7.2 Documentation and ADR maintenance

#### ADR review 0001–0006 (drift audit)

| ADR | Status / implementation truth | Drift found | Action taken / required |
|---|---|---|---|
| ADR-0001 Output sink ownership | Accepted, implemented (Sprint 1 Output Arbiter); historical note already covers removed pre-arbiter `sink.go` | Original Lease sketch (`§2.1`) omitted `Wrote()` which is implemented (`internal/dispatch/arbiter.go:57-67`); ADR-0008 adds `Lease.Pause/Resume`, `sink.PauseController`, `Caps.Pausable` and lease-hold limitation | Status/related/changelog amended 2026-12-20 with ADR-0008 cross-reference; body left intact (historical). Required: implement/verify per ADR-0008; no further ADR-0001 edit unless implementation discovers a contract change (then amendment). |
| ADR-0002 Bounded priority queue | Accepted, implemented with Amendment 1 (STOP active-only, CANCEL retire) | §2.2 equal-priority TEXT/NOTIFICATION preemption still deferred; PAUSE adds per-client gate but must not change queue/preemption; ADR-0009 sets v2.3 target | Status/related/changelog amended 2026-12-20; Amendment 2 only when BLOCK is implemented in v2.3. Required: implement PAUSE without changing queue bound/lanes/aging/preemption; keep Amendment 1. |
| ADR-0003 Plugin process lifecycle | Accepted, implemented | Accurate: startup-error 5 s fallback already present in §2.5 (`:67`), matching ADR-0005/README/CONFIG; runtime sockets 0700 verified (`internal/plugin/runtime.go:18-90`) | No edit needed in this wave. Cross-reference to ADR-0007 §2.9 env strip could be added by tech-writer/architect if desired; not blocking. |
| ADR-0004 systemd integration | Accepted, implemented; unit static checks in CI (`make systemd-units`) | §2.1 line 54 and `docs/DEPLOYMENT.md:143,787`, `contrib/systemd/README.md:8` say `voicegod.service.hardened` has "identical content", but the file has a 23-line header comment (`contrib/systemd/voicegod.service.hardened:1-23`) before the same directives | Report-only per brief (not status/amendment); tech-writer should change wording to "same unit directives; header comment explains legacy filename" (or remove legacy duplicate after owner decision). No functional issue. |
| ADR-0005 Restart semantics non-goal | Accepted, implemented | Accurate; §2.2 line 37 documents normal `<=0` immediate vs startup-error 5 s fallback; matches code/README/CONFIG/DEPLOYMENT | No edit needed. |
| ADR-0006 Sink device events | Accepted, implemented (ALSA/JACK/null event/diagnostic support; live JACK reset remains manual follow-up) | Accurate; additive `EventSource`/`Diagnostics` precedent supports `PauseController`/`Caps.Pausable`; existing live follow-up note remains valid | No edit needed. ADR-0008 adds additive pause interface; link from ADR-0001/0008 already present. |

New ADRs created this wave (all Accepted, implementation tracked here):
- **ADR-0007** `docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md` — contract frozen 2026-12-20; implementation scheduled v2.2.
- **ADR-0008** `docs/adr/0008-pause-resume-semantics.md` — design frozen 2026-12-20; implementation scheduled v2.2; resolves Q5 with lease-hold limitation.
- **ADR-0009** `docs/adr/0009-block-grouping-deferred.md` — deferral accepted; target contract for v2.3 (not in v2.2).
- `docs/decisions.md` rows added for 0007, 0008, 0009; ADR-0001/0002 amendment notes recorded in their changelogs/status. No commit made.

#### Documentation drift to resolve (D1/D2)

- Plugin contract: new `docs/PLUGIN_CONTRACT.md`, `docs/PLUGIN_DEV.md`; update B13 paths (`docs/PLUGIN_SDK.md`, `docs/ENGINE_CONTRACT.md`, `docs/IPC_PROTOCOL.md`, `docs/CONFIG.md`, `docs/INSTALL.md`, `docs/ENGINES.md`, `docs/SPEC_V2.md`, `README.md`, `examples/README.md`). Correct specifically: standalone mode is env/`WithStandalone` only (no `--standalone` CLI flag); `config` optional and host omits `VOICEGO_PLUGIN_CONFIG`; `plugin_dir` optional; `validate=strict` semantics; Cancel order/capability-table wording (host sends best-effort Cancel and cancels stream context; `supports_cancel` advisory); SDK 1.2.0 validation/panic/error mapping; trust model (trusted native code, no sandbox), permissions, discovery paths, no dynamic sinks; external module `replace`/`go.work` recipe.
- Protocol/audio: `SSIP_VERBS.md` and `docs/WIRE_DIVERGENCES.md` for real PAUSE/RESUME (211/212, 704/705 gating/coalescing, scope, STOP/CANCEL, lease-hold limitation), BLOCK remains ack-only v2.3, HISTORY minimal; `docs/SPEC_V2.md` update PAUSE/BLOCK/HISTORY status and v1.2 strict PCM/mono/F32LE/prewarm notes; `contrib/orca/README.md` remove PAUSE from "deferred ack-only", keep BLOCK; `docs/LISTENING.md` add pause/resume and F32LE checks (with safe `/live-test` instructions); `docs/ROADMAP.md` move PAUSE/plugin items to done, keep BLOCK v2.3, piper crackle/MaxChunkFrames/next; `CHANGELOG.md` add v2.2 section at release time (current head v2.1.0; version/tag is owner/orchestrator decision, §11); `docs/DEPLOYMENT.md` `.hardened` wording nit.

### 7.3 Release/CI residual should-fix (not must-have)

- Current release scripts pass prior findings; optional hardening: package `voicego-plugin` and `examples/external-engine` in tarball/deb (if owner wants), `release_check.sh` checks for their presence, unit contents/Suggests/SBOM checksum/rhvoice smoke, SHA-pin GitHub actions, drop unneeded `libsherpa-onnx-cxx-api.so` from staging (measure `readelf -d`/NEEDED first; `build_release.sh:318-325` currently copies all `*.so*`; `verify_ldd.sh` only asserts c-api/onnxruntime), README reproducibility wording, historical report SBOM count note. None block v2.2 core; schedule after live checks with linux-platform-engineer/reviewer.

---

## 8. Execution order, file-level tasks, gates and acceptance

### 8.1 Dependency graph and waves (respect ≤3 workers in flight)

```
Phase 0 (architect, done):
  ADR-0007/0008/0009, decisions.md, ADR-0001/0002 notes, this report
        │
        ├──────────────────────────────┬────────────────────────────────┐
        ▼                              ▼                                ▼
  C1 (c-cpp): sink public API    G1 (go): plugin foundation        T1 (test): conformance kit
  pkg/api/sink/pause.go + Caps   P1→P2→P3/P4/P5 (plugins host)     enginetest + external example
        │                         (P1 helpers before T1 example)   + test scaffolding/fakes design
        │                              │                                │
        ▼                              ▼                                ▼
  C1/A (c-cpp): ALSA/JACK/null   G2 (go): pause dispatch/session  T1: pause integration/Python
  F32LE + PauseController +      + arbiter + prewarm F32LE        tests; plugin/lint/boundary tests
  real-tag tests                 (needs C1 sink API; uses G1 host  (needs C1/G2 interfaces to run;
        │                        strict helpers in dispatch)      can write before they land)
        │                              │                                │
        └──────────────┬───────────────┴────────────────┬───────────────┘
                       ▼                                ▼
              W1 (tech-writer): PLUGIN_CONTRACT/DEV,   L1 (linux-platform): Makefile/CI
              CONFIG/SSIP/WIRE/SPEC/README/…              gate targets; live /live-test on
              (start from ADRs; finalize after code)       ALSA loopback/dummy JACK
                       │                                │
                       └───────────────┬────────────────┘
                                       ▼
                     Reviewer (max, one round) → orchestrator/owner acceptance
```

- **Launch rules:** at most 3 workers in flight (CLAUDE). Suggested first wave: **C1 + G1 + T1** (T1 starts with the conformance kit skeleton and external example once G1's P1 lands; if P1 is not yet in tree, T1 authors the kit against frozen interfaces and waits to compile the example). When C1/G1 free up, launch **G2 + W1 + T1** (or replace T1 with L1 once files exist), then **L1 + W1 + T1** for integration; never two agents editing the same file simultaneously. `Makefile`, `.github/workflows/ci.yml` are owned only by **L1**; `docs/` owned by **W1** (architect owns `docs/adr/**` and `docs/decisions.md`); go files per owner below; no agent commits (per instructions; orchestrator handles handoff).
- **Single-editor map:** G1 owns plugin/config/SDK/CLI files; G2 owns `internal/dispatch/**`, `internal/server/session.go`, `cmd/voicegod/main.go`; C1 owns `pkg/api/sink/**`, `internal/sink/pcmconv.go`, `plugins/output/**`; T1 owns `enginetest/**`, `examples/external-engine/**`, new test files; L1 owns Makefile/CI/scripts/release/live validation; W1 owns docs. `internal/types/language.go` → G1 (P1) only; existing dispatch test fakes (`Lease`/`EventSink` implementations) → G2; new test files → T1 (do not edit G1/G2/C1 files; report needed changes to orchestrator).
- **Cross-lane interfaces fixed now:** `PauseController`/`Caps.Pausable` shape (§3.3), `Lease.Pause/Resume` shape (§4.3), `PauseEventSink` shape (§4.2), `enginetest` API names (§3.3), `examples/external-engine` module path, CLI subcommands. G2 can code against `PauseController` once C1 adds `pkg/api/sink/pause.go`; C1 can implement sinks against the frozen ADR-0008; T1 tests against these public contracts.
- **Integration order:** C1 API file early → G1 P1/P2 (public helpers/SDK) → T1 external example/kit compile/test → G1 P3/P4/P5 host → G2 R1/R2/A2 → C1 R3/A1 complete → L1 Makefile/CI targets → W1 final docs → gates → reviewer.
- **Gates:** every implementer runs `/gate` before reporting (or `make build`/appropriate package tests during WIP, final `make gate`); tests starting daemons/audio use `/live-test` only; L1 runs live ALSA/JACK checks in isolated harness with `/tmp/user/1000/voicego-test/` and null sink unless an audio test explicitly needs loopback/dummy JACK; never production paths/processes, never kill by name, never pkill/killall; check `free -g`/`/proc/pressure/memory` before heavy builds (use `GOMAXPROCS=6` if <4 GB free); one `go build`/`go test` per agent at a time; source local toolchain `. ./.envrc` or export paths. Final integration: `make gate`; `make verify-ldd` (hard invariant); `make release-check`/packaging only if packaging changed (should/next); targeted race tests and `/live-test` report. Reviewer runs one `max` round after gates pass; no commits unless orchestrator asks.

### 8.2 File-level task assignments

#### go-engineer — lane G1: plugin contract foundation (P1–P5, P6 CLI)

| Task | Files (primary) | Work / exact requirements | Depends on | Done when |
|---|---|---|---|---|
| **G1.1 P1** public helpers/boundary | `pkg/api/types/language.go` (new), `pkg/api/types/language_test.go`, `internal/types/language.go` (delegate or migrate), 9 engine files in B8, boundary test (new, e.g. `pkg/api/types/import_boundary_test.go` or `scripts/check_import_boundary.sh` coordinated with L1), engine tests as needed | Copy canonical `NormalizeLanguageTag`/`MatchLanguage`/`PrimaryLanguageSubtag` from `internal/types/language.go:18,194,211` with table tests; migrate engines to `voicego/pkg/api/types`; ensure `go test ./...` and boundary scan pass; no API break for `internal/types` callers (thin wrappers or migrate all internal callers). | none | Boundary test rejects `voicego/internal/` in `pkg/api/**`, `pkg/sdk/**`, `examples/**`, `cmd/voicego-engine-*`; all engine catalog tests pass; `pkg/api/types` tests cover fallback/malformed/idempotence. |
| **G1.2 P2** SDK 1.2.0 | `pkg/sdk/engine/sdk.go`, `adapt.go`, `chunker.go`, `engine.go` comments, existing `*_test.go` + new tests | Version 1.2.0; strict `WritePCM`/chunker rules (mono, rate>0, known enum, aligned, constant per Synthesize; no unknown→S16LE; preserve first-chunk early flush); panic recovery interceptors in `Serve` (Route A) and `Adapt` (Route B; streaming stream termination `Internal`); ctx/status mapping; error truncation ≤1 KiB; GetInfo auto-stamp unchanged; docs comments for optional config/standalone; optional `Sink` validation tests; no proto changes. | G1.1 for helpers if example uses them; independent otherwise | SDK unit tests + external example compile; chunker validation tests; panic/ctx/status tests; race clean. |
| **G1.3 P3/P4** host runtime/discovery/config | `internal/plugin/{env.go,discovery.go,plugin.go,config.go,supervisor.go,catalog.go}` and tests; `internal/config/{types.go,validate.go}` + tests; `cmd/voicegod/{lint.go,enginedefault.go}` + tests | B1/B2/B3/B4/B9 fixes per §3.2B and ADR-0007 §2.1–2.2/§2.6–2.7/§2.9–2.11: env strip; search order/user dir/name regex/permissions/shadow; optional plugin_dir/config; `strict` in `EngineSpec` and supervisor boot; lint force lazy + diagnostics; version/catalog checks/tests. Do not edit `internal/dispatch/**` or `cmd/voicegod/main.go` (G2). | G1.1/G1.2 (module compiles) | Tests for each row of ADR-0007 §5.4, §5.8; lint exit code rules; env test; discovery order/permissions; strict boot/lazy behavior; zero-engine fatal; docs comments aligned. |
| **G1.4 P5/P6** CLI | `cmd/voicego-plugin/**` (new: `main.go`, tests), maybe shared helper package under `cmd/voicego-plugin/internal` if needed (avoid root module cycle) | `init <name> [--dir] [--voicego] [--force]` scaffolds nested module from template/example (offline build), `check <binary> [--config] [--json]` uses `enginetest.CheckBinary`/public go-plugin constants, exits non-zero on failures, never touches audio/daemons/production paths; `--help`; tests. | G1.2 + T1's `enginetest`/example | CLI unit/smoke tests; `make build` includes binary; `voicego-plugin check` passes example and fails bad fake; help/exit codes. |
| **G1.5 (review support)** | any G1 files | Fix review findings; provide interface answers to orchestrator; run gates. | G1.* | `/gate` pass + review clean. |

#### go-engineer — lane G2: PAUSE/RESUME dispatch/session + host PCM/prewarm (R1, R2, A2, P3 dispatch portion)

| Task | Files (primary) | Work / exact requirements | Depends on | Done when |
|---|---|---|---|---|
| **G2.1 P3 dispatch** strict PCM + IDs | `internal/dispatch/synth_grpc.go`, `internal/dispatch/triple.go` (validation path/call site), new/updated dispatch tests; test fakes (`internal/dispatch/*_test.go`, `dispatchtest` if needed) | Replace defaults with strict validation (unknown/zero/non-mono/unaligned/mixed format rejected before sink; error mapping text 703/binary 502); `utteranceID` attempt-unique signature/implementation and call site; update fake Lease/EventSink implementations only for new methods (below). Coordinate with C1 for sink acceptance. | C1 `pkg/api/sink/pause.go` only for pause methods; strict PCM independent | Host PCM rejection tests cover each invalid class and event mapping; attempt ID changes on segment/retry/cancel matching tests; no sink call on invalid data. |
| **G2.2 R1/R2** pause state/arbiter | `internal/dispatch/arbiter.go`, `arbiter_control.go`, `dispatch.go`, `triple.go`, `internal/server/session.go`, tests; fakes implementing `Lease` in dispatch tests (update them) | Implement ADR-0008 §2.1–2.2, §2.5–2.7, §2.9: `PauseEventSink`, `PauseClient`/`ResumeClient`, `clientPause`/pauseMu/wait channels, worker pause gate/attempt watcher/in-audio lease loop/pending stash/watchdogs/outcomes, attempt IDs; `Lease.Pause/Resume`, arbReq/exec kinds, sinkLease paused/pauseApplied, handlePause/Resume, guards, cancel/preempt/device-loss/shutdown, fallback/wedge; session PAUSE/RESUME handlers/scope/pauseScope/resumeScope/OnPause/OnResume/activeMaskFor/cleanup; STOP/CANCEL clearing ordering; notification snapshot gating; events via `s.event`. No proto/SDK/engine changes. | C1 sink API (early); G1 host config not required; G1.2 not required | ADR-0008 §2.9 unit/race/synctest test matrix passes (go-engineer package tests + T1 integration); `-race` clean; fakes updated; ordering/deadlock invariants tested. |
| **G2.3 A2** prewarm F32LE | `cmd/voicegod/main.go` (`prewarmEngineFormat`, `sinkPrewarmPlan`, log reason), `internal/dispatch/prewarm_format_test.go` (update; coordinate no other editor), docs comments in `docs/CONFIG.md` handed to W1 | Allow F32LE mono default engines to prewarm at default format; skip unknown/non-mono only; keep drop/reopen defense; update tests for F32LE success, declared-vs-actual mismatch, stereo host rejection; ensure `engineInfoPrewarmFormat`/`enginedefault` integration with G1's optional config unaffected. | C1 A1 adapter acceptance; G1 enginedefault if signatures change | Prewarm tests pass; F32LE default engine first SPEAK uses prewarm handle (no extra open); mismatch still reopens; stereo invalid chunk never opens sink. |
| **G2.4** docs handoff | comments/tests; report exact behavior to W1 | Provide final event/state details; no docs files owned. | G2.* | W1 docs match tests. |

#### c-cpp-engineer — lane C1: sink API, F32LE, pause, ALSA/JACK/null (R3, A1)

| Task | Files (primary) | Work / exact requirements | Depends on | Done when |
|---|---|---|---|---|
| **C1.1 R3a** public sink API | `pkg/api/sink/pause.go` (new), `pkg/api/sink/sink.go` (`Caps.Pausable` field/doc), tests in `pkg/api/sink` if any | Add optional `PauseController` interface exactly per ADR-0008 §2.3; add `Pausable bool` to Caps; no change to required `Plugin` methods; add compile assertions; document call discipline/idempotence/errors/fallback in doc comments. **Land this file early so G2 compiles.** | none | `go test ./pkg/api/sink/...`; interface docs complete; no test fake breakage (optional interface). |
| **C1.2 A1** conversion + adapters | `internal/sink/pcmconv.go` (new) + tests; `plugins/output/alsa/{alsa.go,apisink.go}`, `plugins/output/jack2/{jack2.go,apisink.go}`, `plugins/output/null/apisink.go`; package tests | Implement §6.1: F32LE→S16LE conversion helper; accept mono S16LE/F32LE in ALSA/JACK adapters, normalise internally to existing S16LE pipeline, validate known format/channels/rate; keep `Achieved`/stream-configurable rate behavior; reject unknown with `ErrFormatMismatch`; null accepts both and `Caps.Pausable=true`; update tests; preserve headroom/resampler semantics (convert before headroom/resampler). | none (parallel with C1.1) | Unit tests conversion boundaries/NaN/Inf/alignment; F32LE/S16LE equivalence on fake backends; existing ALSA/JACK tests pass; real-tag compile (`make gate` real backend); no behavior change for S16LE. |
| **C1.3 R3b** ALSA pause | `plugins/output/alsa/{apisink.go,writer.go,backend.go,backend_alsa.go,backend_stub.go,recovery.go?}` + new/existing tests | ADR-0008 §2.4 ALSA: `APIPlugin.Pause/Resume`, `Caps.Pausable=true`; writer commands cmdKindPause/Resume; `snd_pcm_pause` hardware + drop fallback/resampler reset/needsPrepare/uttFrames/armedRate; Drain/Cancel/Close handling; stub paused state and both hardware/fallback paths; no xrun while paused; tests incl. `-race`; real-tag compile. | C1.1 API; C1.2 format integration | ALSA stub tests for hw pause/fallback/error/idempotence/Drain/Cancel/Close; `alsa_real` compile; live loopback validation by L1/T1; no underrun delta. |
| **C1.4 R3c** JACK pause | `plugins/output/jack2/{apisink.go,writer.go,backend.go,backend_jack.go,backend_stub.go}` + tests | ADR-0008 §2.4 JACK: `APIPlugin` controller/Caps; C RT shim `_Atomic int paused` + `voicego_jack_set_paused`, process callback priority active==0 discard → paused==1 zero ports/return 0/no ring advance/no underrun → normal; writer Pause/Resume no resampler/stream state reset; Drain clears first; Cancel clears paused + active false discard; Close; stub mirrors; ctest hooks/real tests; real-tag compile. | C1.1/C1.2 | Stub tests freeze ring/no underrun/resume exact/cancel; `ctest`/real-tag compile; live dummy JACK validation by L1/T1; no RT allocation/log/Go calls added. |
| **C1.5** coordination/live support | package tests; report timing; fix review findings | Provide live-test instructions to L1/T1; verify F32LE+pause continuity; run `/live-test` or support L1; final gate. | C1.2–C1.4 | Tests+gate pass; live evidence recorded by L1/T1; review clean. |

#### test-engineer — lane T1: conformance kit, external example, tests and live verification

| Task | Files (primary) | Work / exact requirements | Depends on | Done when |
|---|---|---|---|---|
| **T1.1 P6** conformance kit | `pkg/sdk/engine/enginetest/**` (new, public package), its tests; maybe `scripts/` helper if needed (coordinate L1) | Implement ADR-0007 §2.8.2 exact API and checks: handshake/cookie/name/versions/caps/default format; catalog uniqueness/canonical BCP-47/voice rules; Validate; Synthesize well-formed chunks/mono/rate/enum/alignment/constant format/first chunk/index-mark order/clean EOF; Cancel unknown/reused IDs; Shutdown; panic containment; bounded cancellation; actionable error reporting; no internal imports; no audio/daemon dependency for `CheckServer`/`CheckEngine`; `CheckBinary` black-box go-plugin using only public constants. | G1.1/G1.2 public helpers/SDK (can author early; compile after) | Kit self-tests pass against `examples/skeleton`, external example, deliberately broken fake; detects injected format/name/panic errors; public-only imports; no flaky timing assumptions (bounded generous timeouts). |
| **T1.2 P6** external example | `examples/external-engine/**` (new nested module: `go.mod` with `module example.com/voicego-engine-hello`, `require voicego v0.0.0`, `replace voicego => ../..`; `main.go`; sample config; README); maybe `.gitignore`? no | Minimal mono silence engine using only `pkg/api/engine/v1` + `pkg/sdk/engine` (and `pkg/api/types` helpers), builds offline in own module, speaks via `voicegod -lint`/real daemon harness, passes `enginetest`/`voicego-plugin check`; README build/install/lint/check instructions; no internal imports; no TTS libraries. | G1.1/G1.2 (helper APIs) | `cd examples/external-engine && go build ./...` and `go test ./...` (or kit test) pass offline with warm root module cache; boundary scan includes it; root `go build ./...` ignores nested module; L1 wires make/CI. |
| **T1.3** pause integration/live tests | New files only: `cmd/voicegod/integration_pause*_test.go`, `internal/dispatch/pause_*_test.go` (if not owned by G2), possibly test helpers in new files; do not edit G2/C1 production files or existing shared tests; report needed fixes | Implement ADR-0008 §2.9 item 5 end-to-end scenarios using existing stub harness/fake engines/fake sinks: scopes, 211/212, 704/705 masks/order, pause before chunk/gate/lease, after 701 before Write, queued multiple, multi-client/triple, STOP/CANCEL/preemption/device-loss/shutdown, watchdogs/coalescing, attempt IDs/Cancel; Python `speechd.SSIPClient` + raw SSIP tests (skip cleanly if python3-speechd absent, matching `integration_speechd_conformance_test.go`); ALSA/JACK stub/real-tag tests where assigned; `/live-test` script/test for isolated daemon with null or explicit audio loopback/dummy JACK; **never** touch production daemon/audio. | C1.1 (sink API), G2.2 (dispatch/session), C1.3/C1.4 (sinks) for running; can design/author earlier | Tests pass under `-race` and normal; event ordering assertions; Python test passes when installed; live test evidence recorded; zero production side effects; tests added to suite/CI via L1. |
| **T1.4** plugin/lint/PCM/E2E tests | New test files in `internal/plugin`, `cmd/voicegod`, `internal/dispatch`, `pkg/sdk/engine` (coordinate with G1/G2 ownership; do not edit their files; if editing existing test file is needed report to orchestrator), external module test invoked by L1 | Black-box tests for discovery order/user dir/permissions/env isolation, optional config/plugin_dir, strict/warn boot and lint diagnostics, boundary scan, host/SDK invalid PCM, F32LE rendering equality, prewarm F32LE, CLI init/check; load/race where appropriate. | G1.*, C1.*, G2.* | Matrix covered; gate/CI targets updated by L1; failures actionable; no flaky tests (use synctest/fake clocks where possible). |
| **T1.5** live validation coordination | `/live-test` procedure/output report path agreed with orchestrator; support L1 | For ALSA loopback/dummy JACK, coordinate with L1 (linux-platform owns platform setup); verify timing targets from ADR-0008 §5.5, underrun delta, pause during F32LE, Python client; record conditions/numbers in `docs/reports/` (not final brief). | C1/G2/T1.3 | Live report with measured distributions and conditions; no best-of-N; isolated paths only. |

#### linux-platform-engineer — lane L1: gate/CI, packaging checks, live platform validation

| Task | Files (primary) | Work / exact requirements | Depends on | Done when |
|---|---|---|---|---|
| **L1.1** build/gate/CI wiring | `Makefile`, `.github/workflows/ci.yml` (single editor; coordinate with no one else editing), maybe `scripts/` new helper only if needed | Add targets to build/test external nested module offline, run `enginetest`/`voicego-plugin check` smoke, boundary scan, new pause/F32LE/race tests to gate; add a CI `plugin-contract` job (or extend existing) with `go mod download` warm cache and external module check; include `voicego-plugin` in `make build` (already `go build ./...`); keep `make verify-ldd` hard invariant and existing gate steps intact; no production paths; document commands in `scripts/README.md` (coordinate W1 if doc owner; L1 may edit scripts/README for script docs). | T1.1/T1.2, G1.4, G2/C1 tests exist | `make gate` includes new checks; offline external module test passes; CI YAML syntactically valid; existing CI jobs unchanged behavior; no duplicate/overlapping targets; build/docs updated. |
| **L1.2** release/packaging checks | `packaging/**`, `scripts/build_release.sh`, `scripts/release_check.sh` only if packaging changes are approved; otherwise verify baseline | For must-have: ensure new `cmd/voicego-plugin`/example (if shipped per owner decision; default source-only) do not break packaging/tarball; run `make systemd-units`, `scripts/check_systemd_units.sh`, `scripts/release_check.sh` smoke on isolated build? (No release build in this wave; implementation agents will run gates; L1 may run packaging checks if artifacts built). Defer non-blocking release hardening to §10. | L1.1 + build artifacts | No packaging regressions; owner decision on shipping tool recorded; isolated checks only (never production service). |
| **L1.3** live platform validation | No production edits; report under `docs/reports/2026-12-20-linux-platform-v2.2-live.md` (orchestrator-agreed path) | Use `/live-test` and isolated test daemon under `/tmp/user/1000/voicego-test/`; ALSA loopback/dummy JACK only; verify ALSA hardware pause/fallback decision on actual stack, JACK RT paused gate silence/underrun delta/resume exact/cancel, F32LE vs S16LE audio parity, Python SSIPClient pause/resume, timing targets; never touch production `voicegod`, PipeWire/WirePlumber/JACK/ALSA daemons, speech-dispatcher/Orca/session bus; never kill by name/pkill/killall; check RAM/pressure and set `GOMAXPROCS=6` if needed; record commands, conditions, measured numbers and environment. | C1.3/C1.4, G2, T1.3 | Live report with results, limitations, exact paths/commands; failures kept honest and not overwritten; owner/live-test sign-off input. |
| **L1.4** docs/platform review support | scripts/README or docs handoff to W1 | Report platform facts to orchestrator/W1; fix script docs if needed; support reviewer. | L1.1–L1.3 | No open platform blockers; review clean. |

#### tech-writer — lane W1: documentation and docs verification (D1, D2)

| Task | Files (primary) | Work / exact requirements | Depends on | Done when |
|---|---|---|---|---|
| **W1.1** plugin docs | `docs/PLUGIN_CONTRACT.md` (new), `docs/PLUGIN_DEV.md` (new); update `docs/ENGINE_CONTRACT.md`, `docs/PLUGIN_SDK.md`, `docs/IPC_PROTOCOL.md`, `docs/CONFIG.md`, `docs/ENGINES.md`, `docs/INSTALL.md`, `docs/SPEC_V2.md` §1–§5, `README.md`, `examples/README.md` | Write normative contract and developer guide from ADR-0007 + implemented code (read code/tests after G1/G2/C1; do not invent behavior); fix all B13 drift: standalone env/`WithStandalone` not `--standalone` CLI; optional config/`plugin_dir`; strict/warn; SDK validation/panic/ctx/truncation; Cancel order/capability; trust model/no sandbox; permissions; discovery paths; external module `replace`/`go.work`; enginetest/CLI; no dynamic sinks; F32LE/mono/prewarm; catalog rules and error table. Keep links accurate; run docs checks/grep for stale phrases and ask orchestrator if implementation differs. | G1.*, G2.3, C1.*, T1.1/T1.2 for code truth; can draft from ADRs early | New docs complete; every changed doc matches code/tests; no stale claims in B13; reviewer/doc check passes. |
| **W1.2** protocol/audio/ADR docs | `SSIP_VERBS.md`, `docs/WIRE_DIVERGENCES.md`, `docs/SPEC_V2.md`, `contrib/orca/README.md`, `docs/LISTENING.md`, `docs/ROADMAP.md`, `CHANGELOG.md`, `docs/DEPLOYMENT.md` (wording nit), `docs/MIGRATION.md` if needed; do not edit `docs/adr/**`/`docs/decisions.md` (architect) | Update PAUSE/RESUME real behavior/events/scope/lease limitation; BLOCK remains ack-only (v2.3, ADR-0009); HISTORY minimal; F32LE/prewarm/format docs; Orca README remove PAUSE from deferred ack-only, keep BLOCK; LISTENING add safe pause/F32LE checks; ROADMAP move PAUSE/plugin items, keep next items; CHANGELOG draft v2.2 section (version/tag owner decision; coordinate); fix `.hardened` wording per §7.2; ensure no "ack-only PAUSE" or "strict not wired"/"config required" remains where changed. | G2/C1/T1 implemented; ADR-0009/0008 | Docs consistent with code/ADRs; grep for old phrases returns none where appropriate; reviewer accepts. |
| **W1.3** final doc pass | all W1 paths | Sync with reviewer findings, final links/toc, no broken references; update examples README for external module; verify docs use repository English. | W1.1/W1.2, review | Final docs pass complete. |

#### Orchestrator / architect / reviewer roles

- **Orchestrator:** owns scheduling/≤3 workers, file-conflict checks, owner decisions in §11, and final handoff; never runs `/bakeoff` unless owner approves (not needed; these are settled contracts, not contested bake-off choices).
- **Architect:** this report + ADRs complete; available for contract clarifications if implementation finds a real contradiction (would require an ADR amendment recorded via architecture process). No Go implementation.
- **Reviewer (one `max` round):** adversarial check against ADR-0007/0008/0009 and acceptance lists; verify no internal imports, boundary, strict PCM/F32LE, pause state machine races/ordering, STOP/CANCEL/preemption semantics, discovery/config/lint/env/permissions, tests/gates/live evidence; must-fix re-check only. No commits by agents.

### 8.3 Acceptance gates for v2.2 completion

1. **Build/test gate:** `make gate` passes on a full-prereq host (or explicit PREREQUISITE-LIMITED state with reason; CI ctest/real-headless must pass); `make race`; `make verify-ldd` hard invariant; boundary scan; external module/enginetest/CLI checks; new tests included.
2. **Plugin contract:** ADR-0007 §5 criteria 1–9 satisfied; in-tree engines + external example pass `enginetest`/check; `voicegod -lint` matrix passes; discovery order/user dir/permissions/env tests pass; optional config/plugin_dir and strict/warn verified.
3. **PAUSE/RESUME:** ADR-0008 §2.9/§5 criteria satisfied; unit/race/synctest matrix; Python/raw SSIP integration; sink unit/real-tag; live `/live-test` timing/no-underrun/exact resume evidence; zero regression latency for unpaused speech; docs updated.
4. **Audio/PCM:** ADR-0007 §5.7: host and SDK reject invalid chunks before sink; F32LE and S16LE render equivalently via ALSA/JACK; prewarm F32LE works; no stereo acceptance in host path; real-tag compiles.
5. **BLOCK/HISTORY:** ADR-0009 deferral documented; HISTORY tests/docs correct; no accidental `330/331/332`/GroupID/partial behavior.
6. **Docs/ADRs:** W1 checklist complete; ADR drift table resolved/report-only items documented; `docs/decisions.md` rows present; no stale claims.
7. **Live safety:** no production daemon/service/audio touched in tests; test dirs under `/tmp/user/1000/voicego-test/` or designated harness; failing benchmark/test results preserved; one build/test per agent.

---

## 9. Explicitly NOT in v2.2 and why

| Item | Why not in v2.2 / target |
|---|---|
| **BLOCK grouping, `330`/`331`/`332`, `Request.GroupID`, group-aware equal-priority preemption** | Deferred to v2.3 by ADR-0009: M effort conflicting with PAUSE in shared session/dispatch files, visible standalone-TEXT semantic change, Q4 confirmation pending, no v2.2 feature dependency; ack-only behavior documented. Target contract and tests ready in ADR-0009 §4. |
| **Full HISTORY (`GET LAST`, client/message lists, sorting/cursors, store)** | No demonstrated client demand; `GET CLIENT_ID` is the required libspeechd/Python handshake and stays; avoiding state/retention/API complexity; minimal behavior tested/documented; revisit via separate ADR if demand. |
| **piper×ALSA crackle fix / MaxChunkFrames retune** | Root cause not yet diagnosed/profiled; blind changes risk regressions and violate profiling-first rule; scheduled should/next with measurement (§10). |
| **Piper streaming Path A / engine pool** | Multi-week backend redesign per `docs/ROADMAP.md`; not needed for plugin contract/PAUSE/F32LE. |
| **Native PipeWire/Pulse sink** | Large new sink backend; ALSA-over-PipeWire (`configs/outputs/alsa-pipewire.toml`) is the supported path; keep in roadmap. |
| **SIMD / native float pipeline to device** | Only after profiling evidence; F32LE is normalised in adapters in v2.2, preserving precision is next. |
| **Dynamic/subprocess sink plugins; sink protocol versioning** | RT/ownership constraints make out-of-process audio a v3 architecture change (ADR-0007 §2.12); `pkg/api/sink` stays in-process/additive. |
| **Plugin sandbox, privilege separation, UID split, seccomp** | Trusted native code model documented; a privileged helper/userns redesign is out of scope and breaks native TTS library needs (ADR-0007 §3). |
| **Module rename/extraction (`voicego` → separate SDK module), new proto MAJOR / RPC changes** | Project rule fixes module path `voicego`; no breaking wire changes needed; nested external module with `replace` proves boundary; extraction stays mechanical later. |
| **Third-party engine discovery auto-execution** | Explicitly rejected security model: configured entries are trust boundary; lint suggests config snippets only. |
| **Live session/engine handoff, D-Bus Spiel, Orca upstream PR, native PipeWire session integration** | ADR-0005 non-goal / roadmap backlog; not needed for v2.2 goals. |
| **Packaging `voicego-plugin`/examples and release artifact hardening** | Optional per ADR-0007; source build/documented path is enough for v2.2; packaging can follow after code stabilizes (should/next). |

---

## 10. Should / next backlog (after v2.2 must-haves)

| Priority | Item | Rationale / first step | Acceptance |
|---|---|---|---|
| Should | piper×ALSA crackle diagnosis | Owner-reported; reproduce on isolated test daemon + ALSA loopback/pipewire, capture underruns/xrun/config/chunk sizes, profile; fix only with evidence; coordinate perf-engineer/c-cpp-engineer. | Reproduction or documented non-repro; targeted fix + regression test/live report; no regression in latency/quality; result preserved even if failed. |
| Should | `MaxChunkFrames` 65536→8192 measurement | Measure first-chunk latency, CPU, allocs, underruns across engines on loopback/dummy JACK; change default only if data supports; tests/config docs. | Perf report with numbers/conditions; config/tests updated or rejected with evidence. |
| Should | Ship `voicego-plugin` + `examples/external-engine` in release artifacts, extend `release_check.sh` coverage | Only if owner wants developer tooling in tarball/deb; otherwise source build documented. Add presence/check assertions and package scripts/README updates. | `make release`/`release-check` includes/exercises tool; no size/compat regression; isolated checks. |
| Should | Release hygiene nits | `.hardened` wording (ADR-0004/DEPLOYMENT/contrib README), drop unneeded `libsherpa-onnx-cxx-api.so` copy after NEEDED inspection, action SHA pinning, historical SBOM count note, README reproducibility wording. | Docs consistent; verify_ldd still passes; no runtime loss. |
| Next | Native float path to device; ALSA/JACK format negotiation polish | Preserve F32LE precision where hardware supports it; new optional/sink capability design, not a breaking change. | Proposal/ADR + measurements. |
| Next (v2.3) | BLOCK full implementation per ADR-0009 | After PAUSE merges/stabilizes; confirm Q4 with stock speech-dispatcher probe; Amendment 2 to ADR-0002; implement state/codes/gating/GroupID/preemption together or gated rollout. | ADR-0009 §4.5 acceptance criteria; conformance probe/client smoke. |
| Next | Lease suspension/pause-yield (let other clients speak while one is paused) | Requires preserving PCM/stream state across leases; complex arbiter redesign; document limitation until then. | New ADR + bake-off/thorough design before coding. |
| Next | Full HISTORY if demand arises | Separate ADR for bounded store/GET forms; keep minimal behavior otherwise. | Demand evidence + conformance contract. |
| Next | Native PipeWire/Pulse sink, piper Path A/streaming, engine pool, SIMD, dynamic sink plugins, plugin sandbox | Roadmap/long-term items with significant design/perf work; revisit after v2.2/v2.3 evidence. | Dedicated ADR/bake-off where contested. |

---

## 11. Risks, open questions and owner decisions

### 11.1 Open questions / decisions needed (orchestrator to route; none block starting §8)

1. **v2.2 version/tag and CHANGELOG timing (owner/orchestrator):** `CHANGELOG.md` currently heads at v2.1.0; tag/release workflow expects `voicego-v*`. Decide whether v2.2 is released as `v2.2.0` (and when to update CHANGELOG/version); implementation can proceed without it, but release CI cannot publish until decided.
2. **Sprint capacity / staffing:** If only one go-engineer instance is available in parallel with c-cpp and test, the full G1+G2 scope may exceed one sprint. Recommend allowing a second G1/G2 go-engineer instance on disjoint files (§8.1) or applying the cut line in §1.1 (`voicego-plugin` packaging/polish first; keep contract proof + PAUSE + strict PCM/F32LE). Confirm whether `voicego-plugin` must ship in release artifacts now (currently assumed source-only in must-have).
3. **ALSA/JACK live verification resources:** ADR-0008 timing targets (JACK default 1024@48k, ALSA hardware/fallback, dummy JACK/loopback) require `/live-test` platform scheduling; owner/live-test sign-off is needed before declaring v2.2 done. We cannot prove hardware pause behavior or JACK RT timing in pure unit tests; fallback guarantee is documented (~30 ms buffer + downstream plug buffering dropped). Confirm test device/dummy JACK availability and permitted isolated paths.
4. **Q4 standalone TEXT semantics (v2.3 only):** Before BLOCK implementation, confirm upstream-speech-dispatcher behavior for standalone same-priority TEXT eviction (`stop_priority_except_first`) with a client conformance probe or owner decision; fallback is block immunity without standalone eviction (ADR-0009 §4.4). Not blocking v2.2.
5. **Third-party sink expectation:** ADR-0007 keeps sinks compile-time/in-process in v2.2; if the owner expects dynamically installable sinks in this release, that is a scope change (new architecture/ADR), currently out of scope.

### 11.2 Implementation risks and mitigations

- **Pause races (STOP/CANCEL/preemption/device loss/shutdown vs pause/resume):** highest-risk area; mitigated by explicit ordering (cancel active first then clear gate; no 705 on cancellation), single executor for sink calls, arbiter guards/barriers (`opReferencesLease`, `rejectQueuedLeaseOps`, `terminalConflict`), race/synctest tests, and `-race` on every pause test. Any unresolved race is a blocker, not a doc note.
- **Watcher goroutine leak (pre-Write attempt):** one watcher per attempt must be stopped/joined on every return path; add goroutine-count leak test and `context.WithCancel` discipline.
- **Watchdog suspension edge:** timer firing concurrently with pause must be discarded (not wedge/restart); reset full `InterChunkDeadline` on resume; pause >5× deadline test; first-chunk deadline not armed while parked pre-begin.
- **Strict PCM breaks old tests/fakes:** existing tests use stereo chunks (`prewarm_format_test.go:97-120`, other fakes may omit format fields); update fakes/tests deliberately per ADR-0007 §2.5 (no silent defaults); shipped engines are mono S16LE and must be re-verified (stub + real-tag where available). Do not weaken host validation to keep old synthetic tests green.
- **F32LE conversion fidelity:** clamp/round/NaN rules are exact; tests at boundaries; verify through real-tag loops; preserving current S16LE path avoids regressions. Adapter normalization means `achieved` remains S16LE reported; document that F32LE→S16LE is intentional in v2.2 (native float is next).
- **Discovery/config behavior change:** `/usr/local` before `/usr` and optional `plugin_dir`/`config` change boot behavior for unusual configs; tests cover those cases and release config remains valid; warn-mode release config still exits 0 on lint (optional exclusions). Do not auto-execute discovered binaries.
- **Strict boot semantics:** lazy strict failures at first SPEAK must not kill daemon; lint force-spawns lazy engines (piper model load can be slow) and must keep teardown budgets bounded. Document explicitly (ADR-0007 §2.7) and test.
- **External module/gate complexity:** nested `replace` module and `enginetest` must build offline with warm cache and not break root `go build ./...`; CI needs `go mod download` and short scratch/offline steps; L1 owns Makefile/CI integration and should avoid network reliance.
- **Live audio safety:** never use production paths/daemons; `/live-test` isolated daemon/loopback/dummy JACK; keep failed measurements; do not kill by name; check memory pressure before builds/loads. The earlier orphan test PID noted in reviewer reports must not be touched by name.
- **ADR drift after implementation:** if implementation finds a contract contradiction (e.g., ALSA hardware pause limitations, API shape issue), stop and return to architect for ADR amendment rather than silently diverging; docs W1 must reflect final code, not assumed behavior.
- **Residual nits:** `.hardened` wording, piper cxx-api copy, release_check extra coverage, action pinning are non-blocking; track in §10.

### 11.3 Evidence and deliverable paths

- New ADRs: `/www/voicego/docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md`, `/www/voicego/docs/adr/0008-pause-resume-semantics.md`, `/www/voicego/docs/adr/0009-block-grouping-deferred.md`.
- Amended existing ADRs: `/www/voicego/docs/adr/0001-output-sink-ownership.md` (status/related/changelog), `/www/voicego/docs/adr/0002-bounded-priority-queue.md` (status/related/changelog).
- Decision log: `/www/voicego/docs/decisions.md` (rows for ADR-0007/0008/0009).
- This plan: `/www/voicego/docs/reports/2026-12-20-architect-v2.2-plan.md`.
- Source references are cited inline as `path:line`; repository content is English as required. No builds/tests/daemons were run; no production service or audio stack was touched.
