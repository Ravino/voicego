# ADR-0007: Engine plugin contract v1 freeze and external plugin extensibility

- **Status:** Accepted (contract frozen 2026-12-20; implementation scheduled in v2.2, see `docs/reports/2026-12-20-architect-v2.2-plan.md`)
- **Date:** 2026-12-20
- **Deciders:** architect (v2.2 architecture wave)
- **Supersedes:** None
- **Related:** `pkg/api/engine/v1/engine.proto`; `pkg/api/engine/v1/version.go`; `pkg/sdk/engine/**`; `pkg/api/types/types.go`; ADR-0003 (plugin process lifecycle); ADR-0006 (optional sink API precedent); `docs/ENGINE_CONTRACT.md`; `docs/PLUGIN_SDK.md`; `docs/IPC_PROTOCOL.md`; `docs/SPEC_V2.md` §1–§5; `docs/reports/2026-12-19-architect-ssip-conformance-contract.md`; `docs/reports/2026-12-20-architect-v2.2-plan.md` §3.

## 0. Changelog

- 2026-12-20 — Accepted. Freezes the engine contract at protocol MAJOR 1 / MINOR 2 for the v2.2 line, aligns SDK semver to `1.2.0`, defines the additive compatibility policy and the public-only dependency boundary, and specifies external plugin discovery, configuration, catalog/metadata, error, security and developer-tooling contracts. Third-party sinks remain source-level/in-process in v2.2 (§2.12).

## 1. Context

The v2 architecture already separates engine plugins into subprocesses (`voicego-engine-<name>`) speaking gRPC `EngineService` over hashicorp/go-plugin (ADR-0003), with a public proto (`pkg/api/engine/v1/engine.proto`) and Go SDK (`pkg/sdk/engine`). The owner's v2.2 goal is that third parties can add engines safely and predictably, not just the four in-tree backends. Today the pieces exist, but the contract is not yet a stable public surface:

- **The version policy is only partially written down.** `pkg/api/engine/v1/version.go:8-50` describes the two axes, and `internal/plugin/plugin.go:637-650` checks only MAJOR 1 and engine name. There is no written rule for how long a minor is supported, what a plugin may assume about an older host, or how SDK, proto and capability bits relate.
- **The SDK version is stale and validation is weak.** `pkg/sdk/engine/sdk.go:48` declares `Version = "1.0.0"` while `ProtocolMinor = 2`; `pkg/sdk/engine/chunker.go:20-36` treats any unknown PCM format as S16LE; `pkg/sdk/engine/adapt.go:37-45` stamps version fields without checking the payload; handlers have no panic containment. The contract docs promise behavior the SDK does not enforce (`docs/PLUGIN_SDK.md` §5, §7).
- **Shipped plugins cannot be copied outside the repository.** Nine files under `cmd/voicego-engine-*` import `voicego/internal/types` for language normalization (`cmd/voicego-engine-espeak/catalog.go:6`, `backend_stub.go:14`, `engine.go:16`; `espeak-ng/catalog.go:6`, `backend_stub.go:15`, `engine.go:16`; `piper/catalog.go:12`; `rhvoice/catalog.go:6`, `engine.go:13`). Those helpers live in `internal/types/language.go`; a third-party module cannot import them or the root module `voicego` by itself (the module path is intentionally local, `go.mod:1`).
- **Discovery and configuration assume the in-tree deployment shape.** `internal/config/validate.go:357-360` requires `plugin_dir` whenever entries exist; `:404-413` requires a readable per-engine config file even for a config-less plugin; `cmd/voicegod/enginedefault.go:27-30` and `cmd/voicegod/lint.go:62-64` reject missing `plugin_dir`; `validate = "strict"` is parsed (`internal/config/types.go:190-193`) but inert (`internal/plugin/supervisor.go:143-225` always warn-excludes). Discovery has no per-user directory, no diagnostics for discovered-but-unconfigured binaries, and no permission checks (`internal/plugin/discovery.go:38-55,81-132`).
- **Environment hygiene has one host-leak hole.** `internal/plugin/env.go:29-50` strips `LISTEN_*`, `NOTIFY_SOCKET`, `WATCHDOG_*`, `VOICEGO_DAEMONIZED`, the magic cookie, the config variable and `PLUGIN_*`, but not `VOICEGO_ENGINE_STANDALONE` (`pkg/sdk/engine/sdk.go:55,158`). A daemon launched from a shell that exported the dev variable makes every child skip the go-plugin handshake and bind `127.0.0.1:7700` instead.
- **External developer tooling is thin.** `examples/skeleton` and `examples/http_cloud` are inside the root module; there is no external-module example, no conformance kit, no scaffold/check CLI, and `voicegod --lint` does not diagnose missing files, shadowing, permissions or catalog duplicates.

A third-party engine plugin **can** already be written against `pkg/api/engine/v1` + `pkg/sdk/engine` with zero `internal/` imports if it writes its own language matching; the SDK itself imports only public packages. The only hard source-level gaps are the missing public helpers (the shipped plugins demonstrate the need), the non-resolvable local module path at build time (requires `replace`/`go.work` or in-tree copying), and the missing conformance/scaffold tooling. This ADR closes those gaps and freezes the contract.

## 2. Decision

### 2.1 Contract identity and frozen version pair

The v2.2 contract is **protocol MAJOR 1, MINOR 2** (`enginev1.ProtocolVersion = 1`, `enginev1.ProtocolMinor = 2`), frozen for the life of the v2.2 line:

- go-plugin transport: `ProtocolVersion = 1`; `AllowedProtocols = [ProtocolGRPC]`; dispense key `enginev1.PluginName = "engine"`; handshake `MagicCookieKey = "VOICEGO_ENGINE_PLUGIN"`, `MagicCookieValue = "voicego-engine-v1-9f3c7a21"`.
- Proto package: `voicego.engine.v1` (`pkg/api/engine/v1`), generated code committed with the proto.
- Required RPCs: `GetInfo`, `ListLanguages`, `ListVoices`, `Validate`, `Synthesize`, `Cancel`, `Shutdown` — no additions or removals in MINOR 2.

Normal voicego releases do not bump `ProtocolMinor` opportunistically. A new minor requires an ADR or explicit amendment and tests proving the host withholds new fields from plugins at an older minor. A MAJOR bump is required for any removal/rename/repurposing of a field, RPC, enum value, capability bit meaning, handshake identity or wire semantic (including a change to the PCM payload contract in §2.5). A future MAJOR gets a new proto package (`voicego.engine.v2`), a new magic-cookie value and a new protocol major; v1 plugins are rejected fail-loud per engine (EXCLUDED), never silently misinterpreted.

### 2.2 Compatibility policy

Effective minor is `min(host_minor, plugin_minor)`:

| Host | Plugin | Behaviour |
|---|---|---|
| 1.2 | 1.0 / 1.1 | Supported. Host withholds fields added after the plugin's minor. Existing ProtocolMinor 2 fields (11–14) are withheld from minor < 2; for `CHAR`/`KEY` `"space"` the host restores the literal `space` token as today (`internal/dispatch/triple.go:583-619`). If the client explicitly requested an unavailable value, the host logs one WARN per `(engine, feature)`. |
| 1.2 | 1.2 | Full v1.2 contract. |
| 1.2 | 1.3+ (future minor) | Supported at effective minor 1.2 **provided the plugin obeys the additive rule**: the host ignores unknown fields/enum values/capability bits; the plugin must tolerate missing fields above 1.2 and must not require the host to speak its newer minor. Host logs one INFO line when the plugin minor exceeds the host minor. |
| Any | MAJOR != 1 | Fail-loud per engine. go-plugin rejects the handshake before any RPC; the host's `EngineInfo.protocol_version` check (`internal/plugin/plugin.go:637-641`) is defense in depth. Result: engine EXCLUDED (`warn`) or boot fatal (`strict`, §2.7). |

Rules for both sides:

1. **Additive only within MAJOR 1.** New fields must be optional with zero-value semantics equal to the old behavior; new enum values must be ignorable by older readers; new capability bits must be advisory; no existing field number, name, type, or meaning changes. Adding a field that a host must send for a plugin to function (a required-by-wire field) is a MAJOR change, not a minor.
2. **The host never sends fields it knows the plugin's effective minor cannot understand.** This applies to `SynthRequest` fields 11–14 today and any future additive request field.
3. **The plugin must report `protocol_version = 1` and a truthful `protocol_minor`.** Route B (`enginesdk.Adapt`) stamps `1` and `2` when the author leaves them zero (`pkg/sdk/engine/adapt.go:37-42`); an author who overrides them owns the consequences. A plugin that omits both (raw gRPC route A) is treated as minor 0 — degraded, not rejected, so hand-written minimal plugins remain usable; conformance tooling flags the missing fields.
4. **`EngineInfo.name` must equal the `<name>` suffix of the binary `voicego-engine-<name>`** (`internal/plugin/plugin.go:642-644`). Name comparison is exact and case-sensitive. Names are exposed on SSIP `LIST OUTPUT_MODULES` / `SET OUTPUT_MODULE`; v2.2 accepts `[A-Za-z0-9][A-Za-z0-9._-]*` only (discovery rejects/skip unsafe names; no whitespace or control characters). `plugin_version` is the plugin binary's semver string; `library_version` is free-form; `sdk_version` is diagnostic and reported by the SDK.
5. **`Cancel` is always callable.** The host may issue `Cancel(utterance_id)` best-effort for any engine (currently it does so fire-and-forget in `internal/dispatch/triple.go:952-985` regardless of `supports_cancel`). `Capabilities.supports_cancel` advertises native cooperative cancellation; it does not make the RPC unavailable. Every plugin MUST answer `Cancel` safely: `accepted=false` for an unknown, already finished, or already cancelled utterance; never interrupt a subsequent utterance (generation guard). Stream-context cancellation remains the guaranteed stop mechanism (`docs/ENGINE_CONTRACT.md` §6).
6. **Utterance IDs are opaque host strings.** The host sends a unique ID per `Synthesize` attempt and uses the same ID for `Cancel`. Plugins must not parse the ID format or assume reuse across attempts. v2.2 changes the host to generate attempt-unique IDs (see ADR-0008 §2.2) so a queued/fire-and-forget `Cancel` can never match a later retry of the same message.
7. **Capability bits are advisory unless documented otherwise.** Unknown bits are ignored. `reentrant_synthesis` and `sharing_mode` are declarations for future scheduling; the host may serialize `Synthesize` per engine today (`internal/dispatch/dispatch.go:826-882`), so a non-reentrant plugin is always safe and a reentrant plugin must not assume concurrency. `supports_index_marks`, `supports_ssml`, `supports_progress` and the minor-2 capability bits describe what the engine actually honors; the host does not gate `SET` on them (it forwards requested values and the plugin clamps/ignores, per `docs/ENGINE_CONTRACT.md` §8b).

### 2.3 SDK semver and public API boundary

- `pkg/sdk/engine.Version` is bumped to **`1.2.0`** (`pkg/sdk/engine/sdk.go:48`). Policy: SDK MAJOR matches protocol MAJOR (1); SDK MINOR tracks the protocol minor the SDK targets plus additive Go API; SDK PATCH is bug fixes. `EngineInfo.sdk_version` is diagnostic only and never used for negotiation or rejection; the host logs it at INFO and warns once if it is present and not valid semver. Plugins with empty `sdk_version` (raw gRPC) remain valid. New plugin development targets SDK ≥ 1.2.0; SDK 1.0/1.1-built plugins remain supported via the minor compatibility table.
- The public Go interfaces `pkg/sdk/engine.Engine` and `Sink` (`pkg/sdk/engine/engine.go`) are **frozen for 1.x**: no new required methods, no signature changes. Additive evolution uses:
  - optional interfaces (like `pkg/api/sink.Diagnostics`/`EventSource`, ADR-0006) or new subpackages/helpers;
  - behavior-compatible SDK internals (validation, panic containment, context mapping);
  - `pkg/api/types` additive exported helpers/types.
- A breaking Go API change requires SDK 2.0 and a protocol MAJOR bump (or a separately versioned SDK module).
- `pkg/sdk/engine` and `pkg/api/engine/v1` must import **no `voicego/internal/...` package** (already true at HEAD) and are intended to become an extractable module without code changes. A guard test enforces this for `pkg/api/**`, `pkg/sdk/**` and `examples/**`.
- **Root module path caveat:** `go.mod:1` declares `module voicego` (project rule: keep imports/module path). External modules cannot resolve `voicego` from a proxy. v2.2 supports two documented build modes:
  1. **Out-of-tree module** with `require voicego v0.0.0` and `replace voicego => /path/to/voicego` (or a `go.work` containing both modules). `examples/external-engine/` becomes a committed nested module demonstrating this; `make gate` builds it explicitly.
  2. **In-tree plugin** copied/generated under `cmd/voicego-engine-<name>/` (the scaffold tool's default when run inside the repo).
  When the project acquires a publishable canonical module path, either rename the module path in a coordinated change or extract `pkg/api` + `pkg/sdk` into a nested module; the zero-internal-import boundary makes that mechanical. This is out of scope for v2.2.

### 2.4 Public language helpers and removal of internal imports

Add to `pkg/api/types` (new file `pkg/api/types/language.go`), moving the implementation from `internal/types/language.go`:

```go
func NormalizeLanguageTag(tag string) string
func MatchLanguage(a, b string) bool
func PrimaryLanguageSubtag(tag string) string
```

Semantics are frozen as implemented today (`internal/types/language.go`): canonical BCP-47 casing, `_` → `-`, idempotent; matching is exact after normalization or primary-subtag equality when either side has no region; malformed tags fall back to trimmed ASCII-lowercase. `internal/types` keeps thin forwarding wrappers (or is migrated to call the public functions) so internal callers do not churn.

All nine engine-plugin imports of `voicego/internal/types` switch to `voicego/pkg/api/types` (aliased `apitypes`); the test suite covers the moved helpers via `pkg/api/types` and the engine catalogs. `MatchLanguage` must be used by every engine's language lookup consistently; the SDK does not normalize requests for the engine (the host forwards `SynthRequest.language` as set, normalized at `SET LANGUAGE`), so plugin authors should call the public helpers on both catalog and request values.

### 2.5 PCM payload contract (v1.2, strict)

The proto comment already promises that unknown formats are rejected (`pkg/api/engine/v1/engine.proto:53-56`) and the docs promise F32LE end-to-end (`docs/SPEC_V2.md` §1.4, `docs/ENGINE_CONTRACT.md` §4). v2.2 makes the contract true end-to-end:

- A PCM chunk (non-empty `pcm`) MUST carry:
  - `format` in `{PCM_S16LE, PCM_F32LE}`;
  - `channels == 1` (mono is the only v1.2 engine channel layout; §2.2 stereo ABI remains out of contract);
  - `sample_rate > 0` (native rate; host resamples to the device rate, Variant C);
  - `len(pcm)` an exact multiple of `channels * bytes_per_sample` (2 for S16LE, 4 for F32LE).
- One utterance (`Synthesize` call) emits one constant `(sample_rate, channels, format)` on every PCM chunk. Rate changes between utterances are normal; a change within an utterance is a synth failure. Event-only chunks (`len(pcm) == 0`) may carry zero format fields; the host does not validate them.
- The host validates every PCM chunk before touching the sink and treats any violation as a post-admission synth failure (text `703 CANCELED`; binary id-carrying `502 ERR INTERNAL`), logging the reason. Unknown enum values are never coerced to S16LE. This replaces `internal/dispatch/synth_grpc.go:32-38`'s default-to-S16LE mapping and the silent zero rate/channel defaults in `:46-59`.
- Both real sinks accept S16LE and F32LE mono for playback. ALSA/JACK adapters may normalize F32LE to their internal S16LE pipeline in v2.2 (documented; `achieved` remains the device format); `pkg/api/sink.AudioChunk.Format` stays authoritative and a future minor/NEXT may preserve float precision to the device. Conversion rules: little-endian IEEE-754 float32, NaN/±Inf → 0, clamp to `[-1, 1]`, round to nearest S16 (`-1 → -32768`, `+1 → +32767`), no dithering. Unknown encodings are rejected with `ErrFormatMismatch` at `Open`/`Write`.
- The SDK's `Sink.WritePCM` validates the same rules (§2.8) and rejects mid-utterance format/rate changes before they reach the wire.
- Host prewarm: because both sinks now support mono F32LE, startup prewarm uses the default engine's advertised `DefaultFormat` (`S16LE` or `F32LE`) with mono; only unknown formats or non-mono engines skip prewarm. The existing discard-and-reopen path for an unused prewarmed handle (`internal/dispatch/arbiter_control.go:1422-1450`) remains defense in depth.

### 2.6 Discovery, installation, packaging and configuration UX

**Search order** (`internal/plugin/discovery.go:38-55`) becomes:

1. `[engines].plugin_dir` if set (explicit operator override; prepended);
2. per-user directory `$XDG_DATA_HOME/voicego/plugins` (fallback `$HOME/.local/share/voicego/plugins`) when it can be resolved (skip for a system daemon with no usable `HOME`, e.g. `HOME=/`/unset; never fail boot because a user dir is unreadable);
3. `/usr/local/libexec/voicego` (local admin override);
4. `/usr/libexec/voicego` (distro packages).

The `/usr/local` → `/usr` order fixes the current inversion (`discovery.go:52-53` currently checks `/usr/libexec` before `/usr/local/libexec`, so a distro binary shadows a local one). Same-name binaries in the same directory remain a fatal `ErrDuplicateInDir`. Cross-directory shadowing first-wins; `--lint` reports the winner and each shadowed path; `voicegod` logs one WARN at boot.

**No auto-execution of unconfigured binaries.** `[[engines.engine]]` entries remain the trust boundary: only entries with `enabled = true` are spawned. Discovered binaries that match no enabled entry are reported by `--lint` (and one boot INFO log) with a copy-paste config snippet; they are never executed automatically.

**Config schema changes (all backward compatible):**
- `[engines].plugin_dir` becomes **optional**. When empty, the default search path above is used. `config.Validate` no longer requires it; `buildSupervisorSpecs`/`lint` no longer reject a missing value. A config with zero enabled entries or zero discoverable binaries remains fatal (zero-engine rule, `internal/plugin/supervisor.go:224-226`).
- `[[engines.engine]].config` becomes **optional**. If non-empty, `Validate` still requires it to be a readable regular file (existing behavior) and the host passes `VOICEGO_PLUGIN_CONFIG=<path>`. If empty, the host omits `VOICEGO_PLUGIN_CONFIG` from the child environment; the plugin must either use built-in defaults or fail its own initialization/`Validate` cleanly. The host never opens the file.
- `validate = "warn" | "strict"` becomes real (§2.7).
- New optional key `allow_insecure_permissions = false` is **not** introduced; insecure permissions are always an error (see below).

**Engine selection and diagnose-only lint:** `voicegod --lint` runs config validation, discovery, spawns/validates **every enabled engine including lazy ones** (via a supervisor method that forces `EnsureReady` for enabled specs), and reports:
- configured enabled engine with missing binary (ERROR under `strict`, WARN under `warn`; zero-manifest error unchanged);
- discovered binary not configured/enabled (WARN with snippet);
- binary shadowed by an earlier search directory (WARN; `plugin_dir` is normal shadowing);
- duplicate name in one directory (ERROR from discovery);
- binary or its resolved parent directory group/world-writable (ERROR; see §2.9);
- handshake/version/name/Validate failure (ERROR under `strict`, WARN under `warn`, matching runtime policy; excluded lazy engines are forced in lint so they are diagnosed);
- plugin `default_voice` / `default_language` not present in its own catalog (ERROR, existing);
- catalog diagnostics: empty/duplicate voice names, empty/malformed language tags, duplicate language codes after normalization, voice languages not present in `ListLanguages` (WARN; conformance rules in §2.8);
- global defaults checks (existing).
Lint exit code remains non-zero on any ERROR; a release config with optional warn-excluded engines still exits 0 (preserving the existing release gate). `docs/INSTALL.md` and packaging help text are updated to match actual missing-binary semantics.

**Packaging layout:** plugins install as `voicego-engine-<name>` (mode 0755, root-owned or user-owned) into any search directory; plugin configs for system packages live under `/etc/voicego/engines/<name>.toml` (0644), per-user configs under `$XDG_CONFIG_HOME/voicego/engines/<name>.toml`. The release includes `examples/external-engine/` and the `voicego-plugin` developer tool (or builds them from source per `docs/INSTALL.md`). Debian packaging does not need a new `Depends` for third-party plugins.

### 2.7 `validate` policy wiring

- `warn` (default): current behavior. Eager spawn/handshake/Validate failure excludes the engine and continues; missing binary for an enabled entry is warn-excluded when at least one enabled engine binary exists; zero available engines remains fatal.
- `strict`: any enabled engine (`eager` or `lazy`) that fails to spawn, handshake, negotiate or pass `Validate`, or whose configured binary is missing, is **fatal at boot**. Boot attempts all enabled engines (eager in parallel; lazy specs are preflighted at least for binary discovery/config readability; full lazy spawn validation is performed by `--lint`, not boot, to preserve lazy startup latency). For a lazy engine failing at first spawn under `strict`, the SPEAK fails as an engine failure and the daemon logs an ERROR; the running daemon does not self-exit. This is documented explicitly.
- `--lint` treats every `strict` failure as an ERROR and every `warn` failure as a WARN; it forces validation of lazy engines so a broken strict plugin cannot hide until first SPEAK.
- `buildSupervisorSpecs` passes each engine's policy to the supervisor (`EngineSpec.Validate` or an equivalent field); `config.Validate` keeps schema validation of the token. `docs/CONFIG.md`, `SPEC_V2.md` D-V2-3, `INSTALL.md` and comments in `internal/config/types.go:165-193` are updated.

### 2.8 Developer tooling, conformance kit and documentation layout

1. **External example module** `examples/external-engine/`: nested `go.mod` (`module example.com/voicego-engine-hello`, `require voicego v0.0.0`, `replace voicego => ../..`), a minimal mono silence engine using only `voicego/pkg/api/engine/v1` + `voicego/pkg/sdk/engine`, a sample config, and a README with build/install/lint/check instructions. Root `go build ./...` ignores nested modules; `make gate` builds and conformance-tests it explicitly (offline, module cache warm).
2. **Conformance kit** `pkg/sdk/engine/enginetest` (public import `voicego/pkg/sdk/engine/enginetest`):
   - `CheckServer(t testing.TB, impl enginev1.EngineServiceServer)` — in-process gRPC server/client (bufconn or loopback) running the same checks as the binary verifier;
   - `CheckEngine(t testing.TB, impl enginesdk.Engine)` — wraps `Adapt` then calls `CheckServer`;
   - `CheckBinary(t testing.TB, path string, cfgPath string)` — black-box go-plugin client using only public constants, verifying handshake, cookie, catalog, Validate, Synthesize, Cancel, Shutdown and process exit. The kit takes an optional interface so failures are reported with actionable text.
   - Checks: `GetInfo` name/versions/caps/default format; `protocol_version == 1`, `protocol_minor` reported; `ListLanguages` unique canonical non-empty BCP-47; `ListVoices` non-empty names, unique per engine, mono/rate/sample constraints, language in catalog; `Validate` returns a result (nil error); `Synthesize` returns promptly when ctx canceled (bounded, e.g. ≤ 1 s for a cooperative engine), emits well-formed chunks (format enum, mono, rate > 0, aligned length, constant format), first chunk without requiring stream EOF when applicable, index-mark causal order; a normal synth ends cleanly (`EOF`); `Cancel` accepts unknown/reused IDs safely; `Shutdown` returns; no panic escapes the server.
   - The kit does not require `internal/`, `go-plugin` internals beyond public constants, or a running `voicegod`.
3. **Developer CLI** `cmd/voicego-plugin` (built with `make build`; shipped in release tarball/deb optional, documented):
   - `voicego-plugin init <name> [--dir <path>] [--voicego <checkout>]` scaffolds a nested external module (`go.mod` with `replace` pointing to the supplied checkout or detected repo root via `go env`/argument), `main.go`, `voicego-engine-<name>` build instructions, sample config and README. Refuses to overwrite existing files without `--force`.
   - `voicego-plugin check <binary> [--config <path>]` runs the black-box conformance checks against the built plugin and exits non-zero with a summary; `--json` optional; never touches audio devices, daemons or `~/.local` production paths.
   - `voicegod --lint` remains the operator-facing check (config + catalogs + live spawn of configured engines).
4. **SDK hardening** (behavior compatible for valid plugins):
   - `Validate`/`Info`/`ListLanguages`/`ListVoices`/`Synthesize`/`Cancel`/`Shutdown` handlers in `Adapt` and `Serve` recover panics, log stack at ERROR, and return `codes.Internal` (stream: terminate the stream with `codes.Internal`) instead of crashing the plugin process. Route A (`EngineServiceServer`) gets the same protection from gRPC interceptors installed by `Serve`.
   - `Adapt` maps returned/context errors: `context.Canceled`/host-cancel → `codes.Canceled`; `context.DeadlineExceeded` → `codes.DeadlineExceeded`; existing gRPC status errors preserved; error messages truncated to ≤ 1024 bytes on the wire/log. Host behavior is unchanged (see §2.10).
   - `Sink.WritePCM` validates format enum, mono, sample rate > 0, frame alignment and constant format per `Synthesize` (returns a clear error before emitting an invalid chunk). The chunker's `chunkByteSize` no longer defaults unknown formats to S16LE.
   - `GetInfo` auto-stamp remains; `Version = "1.2.0"`; docs update the standalone mode description (env var or `WithStandalone`; the claimed `--standalone` CLI flag is not parsed by the SDK today — do not document it as equivalent unless implemented).
   - `ConfigPath`/`ConfigBytes`: document that the host omits `VOICEGO_PLUGIN_CONFIG` when `[[engines.engine]].config` is empty; plugins with optional config treat `ErrNoConfig` as defaults.
5. **Documentation layout**:
   - `docs/PLUGIN_CONTRACT.md` — canonical contract: versioning, handshake, RPC semantics, catalog metadata, PCM rules, error/status mapping, `Cancel`/`Shutdown`, security/trust, configuration/discovery paths.
   - `docs/PLUGIN_DEV.md` — developer guide: quick start with `voicego-plugin init`, external-module build (`replace`/`go.work`), in-tree build, `enginetest`/`voicego-plugin check`, `voicegod --lint`, logging, standalone debugging, common failure diagnosis.
   - Update `docs/ENGINE_CONTRACT.md` (point to the two new docs; remove claims that conflict with code, e.g. Cancel order and capability enforcement), `docs/PLUGIN_SDK.md` (SDK 1.2.0, validation, panic behavior, new helpers, config optional, standalone), `docs/IPC_PROTOCOL.md` (effective-minor/version policy, gRPC→SSIP error table incl. unknown format), `docs/CONFIG.md` (optional `plugin_dir`/`config`, search order, `strict`), `docs/ENGINES.md`/`docs/INSTALL.md` (install layout, tooling, permissions, trust), `docs/SPEC_V2.md` §1–§5 amendments, `README.md` plugin-author section.
   - `docs/reports/2026-12-20-architect-v2.2-plan.md` tracks implementation tasks and acceptance.

### 2.9 Security, environment hygiene and trust model

- **Environment:** strip `VOICEGO_ENGINE_STANDALONE` (and any `VOICEGO_ENGINE_*` future control variables, except the magic cookie which is stripped then re-added) in `internal/plugin/env.go`. Keep the existing denylist and `SkipHostEnv=true` (ADR-0003). `VOICEGO_PLUGIN_CONFIG` is included only when non-empty. `HOME`, `PATH`, `TMPDIR`, locale, `XDG_*`, model/data paths and audio environment are preserved (plugins may need them). Unit/integration test: set `VOICEGO_ENGINE_STANDALONE=1` in host env, spawn stub engine, assert it still reaches go-plugin READY and does not listen on 7700.
- **Trust model:** engine plugins are trusted native code running as the daemon's user. There is **no sandbox** in v2.2 (no seccomp, namespaces, UID split or capability drop). The magic cookie is a handshake guard, not authentication; `VOICEGO_PLUGIN_CONFIG` is not a secret. Document this clearly in both plugin docs and `INSTALL.md`.
- **Filesystem permissions:** discovery/lint refuse (EXCLUDED at boot; ERROR in lint) a candidate whose resolved binary or resolved parent directory is group- or world-writable (`mode & 0o022 != 0`), because executing such a file is unsafe even for a same-user daemon and catastrophic for a root daemon. Symlinks are resolved first and the target file/parent are checked; dangling/non-regular targets are skipped as today. `voicegod` logs a clear diagnostic naming the path and offending mode.
- **Runtime sockets:** go-plugin sockets stay in the per-daemon runtime dir whose permissions are `0700` (ADR-0003); Unix transport listeners remain `0600` where configured. No plugin gets the daemon's SSIP listener socket (`CLOEXEC`/close-on-exec already enforced by the launcher and socket activation).
- **Lifecycle isolation:** process groups, `Pdeathsig(SIGKILL)`, bounded kills, restart backoff, stability window and shutdown budgets remain per ADR-0003. A crashing plugin degrades only its own engine to `503 ERR ENGINE_DEAD`/excluded; the daemon never links TTS libs (`make verify-ldd`).
- **Discovery diagnostics:** a malicious/unconfigured binary in a search directory is never executed; only explicitly configured names are spawned.

### 2.10 Error semantics (v1.2 contract, as implemented and frozen)

Handshake/control-plane (`GetInfo`, `ListLanguages`, `ListVoices`, `Validate` at spawn time):
- Spawn failure, magic-cookie/handshake failure, timeout (`HandshakeTimeout` 30 s), non-OK RPC status, `EngineInfo.name` mismatch, protocol MAJOR mismatch, or `Validate.valid == false` → engine EXCLUDED with a bounded diagnostic; not restarted (post-READY crashes follow ADR-0003 restart/backoff). Under `strict` a boot-time failure is fatal; under `warn` it is logged and excluded; lint reports per §2.6.
- `Validate` non-OK error is a handshake/validate failure; `valid=false` includes `detail`/`missing` in logs (bounded).

`Synthesize`:
- Returning `nil`/EOF is success, even with no PCM (empty utterance → `701`+`702` host behavior).
- `codes.Canceled` or host request-context cancellation → cancellation; a post-`701` cancellation is terminal `703`; no error event; no `702`.
- Any other gRPC status (including `InvalidArgument`, `FailedPrecondition`, `Unimplemented`, `Internal`, `Unknown`, `Unavailable`, `DeadlineExceeded` from the engine) → post-admission failure: text-framed sessions receive terminal `703 CANCELED` (wire-safety rule; cause logged); binary-framed sessions receive id-carrying `502 ERR INTERNAL`. An engine DEAD refusal at admission (`ErrEngineDead`) remains `503 ERR ENGINE_DEAD`. The plugin process is not killed for an ordinary RPC error; wedge/health/exit rules take over only on deadline/health/process failure.
- Data violations (unknown PCM format, non-mono, rate ≤ 0, misaligned length, format change within utterance) are treated as synth failure with a specific log message and `ErrFormatMismatch`/format-error class; they do not reach the sink.
- Deadlines: host first-chunk 12 s and inter-chunk 3 s watchdogs remain (paused periods excluded, ADR-0008). A timeout cancels the stream, reports an engine-wedge failure, and requests a restart via `RestartOnWedge`; `Cancel` is sent best-effort.
- Errors are bounded on the wire/log (≤ 1 KiB from SDK); plugins must not include secrets in error messages.

`Cancel`: best-effort, bounded (host timeout 500 ms, fire-and-forget). `accepted` is advisory; errors are logged and never fail the original request. `Shutdown`: called once during daemon shutdown with a bounded timeout (3 s default); plugin releases native resources; errors/timeouts are logged and the process is killed via the ADR-0003 budget.

### 2.11 Voice catalog and metadata contract

- Static post-handshake: `GetInfo`, `ListLanguages`, `ListVoices`, `Validate` are fetched once at spawn and cached until the process is restarted. A plugin must not change its catalog without a respawn/re-handshake.
- `Language`: non-empty BCP-47 tag, canonicalized via `NormalizeLanguageTag` before emission/caching; unique after normalization; `name` optional human label. A plugin SHOULD accept any BCP-47 tag that matches via `MatchLanguage`.
- `Voice`: `name` non-empty, unique per engine, stable identifier (the value clients pass as `SET VOICE`/`SYNTHESIS_VOICE` and the host forwards in `SynthRequest.voice`); no whitespace/control characters (SSIP `LIST SYNTHESIS_VOICES` is tab-delimited; tabs/newlines break the wire). `language` valid BCP-47 matching a declared language; `variant` optional token without tabs/newlines; `gender` in `{"male","female",""}`; `sample_rate` advisory per-voice native rate or 0 (the per-chunk rate is authoritative). `Voice.name` is not required to be globally unique across engines; the session's engine selection disambiguates.
- `EngineInfo.default_format` is the encoding the engine normally emits (`S16LE` or `F32LE`; unknown rejected/excluded); channel layout is mono per §2.5. `default_voice` and `default_language` (ProtocolMinor ≥ 1) must exist in the catalog when non-empty; host uses them for catalog-aware fallback; lint validates.
- `Validate` at handshake is the engine overall check (empty voice/language). Request-time validation of voice/language is the host's catalog resolution plus the engine's own handling of an unknown voice (may return an error → post-admission synth failure). `Validate(voice,language)` remains available for tools; host does not call it per SPEAK.
- Duplicate/empty catalog entries: the host tolerates them (first-wins indexes, see `internal/plugin/catalog.go:125-163`), but lint and `enginetest` report them as contract violations (ERROR/WARN per §2.6).

### 2.12 Third-party sinks (scope note)

Sinks remain **in-process** in v2.2 (`pkg/api/sink.Plugin`), compiled into `voicegod` via `internal/sink/factory/factory.go:39-49`; there is no dynamic/subprocess sink loading. `pkg/api/sink` is frozen as an additive public contract: the required six-method `Plugin` interface is unchanged; optional extensions (`Diagnostics`, `EventSource`, and the new `PauseController` in ADR-0008) are type-asserted; new `Caps` fields are additive. A third party can implement a sink against `pkg/api/sink` today only by building a custom `voicegod` or upstreaming the sink; dynamic sink plugins (IPC/RT constraints) are a v3 question. Documentation states this plainly rather than implying dynamic sink plugins.

## 3. Alternatives considered

- **Leave the contract as documentation only.** Rejected: the owner wants third-party plugins; without a frozen version/SDK policy and public language helpers, every shipped-repo change can silently break external plugins, and the existing stale SDK version (`1.0.0`) and inert `strict` token are traps.
- **Bump protocol MAJOR for v2.2 / add required fields.** Rejected: no breaking changes are needed. Minor 2 is additive and existing plugins at 1.0/1.1 are already supported; keeping MAJOR 1 avoids orphaning the four shipped plugins and installed third-party ones.
- **Publish a separate SDK module now / rename the root module.** Rejected for v2.2: the project rule fixes module path `voicego`, and renaming would churn every import and release artifact. A nested external module with `replace`/`go.work` proves the public-only boundary now; extraction stays mechanical.
- **Auto-discover and auto-execute plugins without config entries.** Rejected: executing any `voicego-engine-*` dropped in a search directory is a security hazard and makes `disable` impossible without deleting files. Explicit config entries remain the trust boundary; lint only suggests entries.
- **Keep `plugin_dir`/`config` mandatory and put everything in-tree.** Rejected: blocks per-user installs and config-less plugins; making both optional is backward compatible (existing configs still validate).
- **Runtime privilege drop/sandbox for plugins in v2.2.** Rejected as out of scope: would require a privilege-separation redesign (user namespace/seccomp/polkit/root helper) and breaks native TTS libraries that need filesystem/audio access. v2.2 documents the trusted-code model and enforces safe file permissions and env hygiene.
- **Dynamic sink plugins.** Rejected (v2.2): real-time sink timing and the single-owner arbiter make out-of-process audio a v3 architecture change; additive in-process interfaces already cover pause/events.

## 4. Consequences

**Positive**
- Third parties get a stable v1.2 contract: version policy, public language helpers, an external-module example, a conformance kit, a scaffold/check CLI, config-optional entries, per-user discovery and actionable lint diagnostics.
- In-tree plugins stop depending on `internal/`; the public boundary becomes testable (`go list`/import guard) and future extraction is mechanical.
- F32LE, mono, constant-format and invalid-chunk behavior become consistent across wire, SDK and sinks instead of silently misinterpreting bytes.
- `validate="strict"`, permissions and env stripping close real production footguns (standalone env leak, unsafe binaries, silent misconfiguration).

**Costs / risks**
- Touching discovery order (`/usr/local` before `/usr`) and `plugin_dir`/`config` validation changes boot behavior for unusual existing configs; release configs are unaffected and tests/docs must cover the new default paths.
- Strict lint force-spawns lazy engines, which can be slow (piper model load) and spawns plugin processes; lint is an explicit operator command (already booting the supervisor today) and must keep shutdown budgets bounded.
- Panic recovery inside the SDK can mask latent engine bugs; stack traces are logged at ERROR and conformance tests still fail on unexpected errors. A panic in a native callback thread cannot be recovered and remains a process crash (ADR-0003 isolation handles it).
- Enforcing mono/F32LE rules rejects previously tolerated malformed chunks; all four shipped engines must be re-verified (they emit mono S16LE) and tests using synthetic stereo chunks updated.
- The external module's `replace` path and `enginetest` add build/gate complexity; `make gate` must stay offline and not require network access.

## 5. Metrics / how to validate

Implementation is accepted when all of the following exist and pass:

1. **Version/compat tests:** SDK `Version == "1.2.0"`; `Adapt` stamps 1/2; host accepts 1.0/1.1/1.2/1.3 plugins, rejects major 0/2 and name mismatch; minor-2 fields withheld for minor < 2 (existing + new tests). Raw gRPC plugin with zero version fields is treated as minor 0, not rejected.
2. **Boundary guard:** a test scans imports of `pkg/api/**`, `pkg/sdk/**`, `examples/**` and `cmd/voicego-engine-*` and fails on `voicego/internal/...`; `examples/external-engine` builds in its own module with `replace` and passes `enginetest.CheckBinary`/`voicego-plugin check` under `make gate`.
3. **Language helpers:** moved table tests for `NormalizeLanguageTag`, `MatchLanguage`, `PrimaryLanguageSubtag`; engine catalogs (all four plugins' unit tests) pass using `pkg/api/types`.
4. **Discovery/config/lint tests:** search order incl. user dir + `/usr/local` before `/usr`; optional `plugin_dir`/`config`; env omits `VOICEGO_PLUGIN_CONFIG` when config empty; `strict` fatal at boot for eager missing/broken and lint error for lazy; `warn` unchanged; discovered-unconfigured WARN; shadow WARN; permission rejection (0775/0777 binary/dir, symlink target); OS-absent user dir skipped; no unconfigured binary is ever spawned.
5. **SDK tests:** chunker validation (unknown format, mono, rate, alignment, mid-utterance change, first-chunk behavior); Adapt/Serve panic recovery for unary and streaming RPCs; ctx error mapping; SDK `--standalone` docs match implementation; `enginetest` self-test against `examples/skeleton`, `examples/external-engine` and a deliberately broken fake (must fail with specific diagnostics).
6. **CLI tests:** `voicego-plugin init` produces a module that builds offline and passes `voicego-plugin check`; check fails on wrong name/format/non-mono/panic; `--help` and exit codes covered.
7. **PCM contract tests:** dispatch rejects unknown format, non-mono, zero rate, misaligned length and mid-utterance format/rate changes without calling the sink, with text `703`/binary `502` mapping; SDK rejects the same before the wire; ALSA/JACK accept F32LE mono and render the same sample content as S16LE (unit + real-tag compile; live loopback per `/live-test`); prewarm works for F32LE default engines.
8. **Env/security tests:** `VOICEGO_ENGINE_STANDALONE=1` in host env does not leak to children and no standalone listener is opened; permissions and env tests above; go-plugin socket dir remains 0700.
9. **Docs:** `docs/PLUGIN_CONTRACT.md` and `docs/PLUGIN_DEV.md` exist; `ENGINE_CONTRACT.md`, `PLUGIN_SDK.md`, `IPC_PROTOCOL.md`, `CONFIG.md`, `INSTALL.md`, `ENGINE_CONTRACT.md`, `SPEC_V2.md` update; no stale claims (`strict` inert, `config` required, `plugin_dir` required, `--standalone` CLI flag, `+`/`-` cancel order mismatch) remain.

## 6. Implementation pointers

File-level tasks, owners, dependencies and acceptance criteria are in `docs/reports/2026-12-20-architect-v2.2-plan.md` (§3, §8). Key files: `pkg/api/types/language.go` (new), `internal/types/language.go`, `internal/plugin/{env,discovery,plugin,supervisor}.go`, `internal/config/{types,validate}.go`, `cmd/voicegod/{lint,enginedefault,main}.go`, `pkg/sdk/engine/{sdk,adapt,chunker}.go`, `pkg/sdk/engine/enginetest/` (new), `cmd/voicego-plugin/` (new), `examples/external-engine/` (new), `internal/dispatch/{synth_grpc,triple}.go`, `internal/sink/pcmconv.go` (new), `plugins/output/{alsa,jack2,null}/`, and docs per §2.8.
