# VoiceGo Engine Plugin Contract (v1.3)

This is the **normative public contract** for third-party VoiceGo engine
plugins (`voicego-engine-<name>` binaries). It freezes engine protocol
**MAJOR 1, MINOR 3** and SDK **1.3.0** for the v2.4 line. MINOR 3 is additive
over MINOR 2 (v2.2/v2.3): it adds one `EngineInfo` field
(`default_punctuation`) and makes the existing capability bits normative for
host behavior; no RPC or request field is added or removed. v2.3 kept the
MINOR 2 contract and shipped the developer CLI, plugin docs, example sources
and a source snapshot in release artifacts. The contract defines what a plugin
may rely on and what the host guarantees.

Normative sources, in precedence order:

1. `pkg/api/engine/v1/engine.proto` + `pkg/api/engine/v1/version.go` — wire
   messages, enum values, version and handshake constants.
2. This document (ADR-0007) — compatibility policy, handshake, PCM, catalog,
   error, security, discovery and configuration rules.
3. `docs/adr/0008-pause-resume-semantics.md` — host-side PAUSE/RESUME
   behaviour (no engine-side contract change).
4. `docs/PLUGIN_DEV.md` — build tooling, conformance kit and quick start.

The Go SDK (`pkg/sdk/engine`) implements this contract; see
`docs/PLUGIN_SDK.md`. Third-party sinks remain in-process (see §6).

---

## 1. Contract identity and versioning

### 1.1 Frozen identities (v2.4 / protocol 1.3)

| Item | Value |
|---|---|
| go-plugin `ProtocolVersion` | `1` (contract MAJOR) |
| `AllowedProtocols` | `[ProtocolGRPC]` only |
| Dispense key (`PluginName`) | `"engine"` |
| Magic cookie | key `VOICEGO_ENGINE_PLUGIN`, value `voicego-engine-v1-9f3c7a21` |
| Proto package | `voicego.engine.v1` (`pkg/api/engine/v1`) |
| Required RPCs | `GetInfo`, `ListLanguages`, `ListVoices`, `Validate`, `Synthesize`, `Cancel`, `Shutdown` (the host invokes `Cancel` only when `supports_cancel=true`, §1.2 rule 5) |
| SDK semver | `pkg/sdk/engine.Version == "1.3.0"` |

No RPC is added or removed in MINOR 3 (`protocol_minor = 3`,
`protocol_version = 1` unchanged). Normal releases do not bump
`ProtocolMinor` opportunistically: a new minor requires an ADR or explicit
amendment plus tests proving the host withholds new fields from plugins at an
older minor. Any removal/rename/repurposing of a field, RPC, enum value,
capability-bit meaning, handshake identity or wire semantic (including the PCM
payload contract in §4) is a **MAJOR** change: a future major gets a new proto
package (`voicego.engine.v2`), new magic cookie and new protocol major; v1
plugins are rejected fail-loud per engine (EXCLUDED), never misinterpreted.

### 1.2 Compatibility policy

Effective minor is `min(host_minor, plugin_minor)`:

| Host | Plugin | Behaviour |
|---|---|---|
| 1.3 | 1.0 / 1.1 | Supported. Host withholds fields added after the plugin's minor. Minor-2 request fields 11–14 are withheld for minor < 2; `CHAR`/`KEY` `"space"` is restored to the literal `space` token; `EngineInfo.default_punctuation` (field 11) is ignored from minor < 3 plugins. An explicitly requested unavailable value logs one WARN per `(engine, feature)`. |
| 1.3 | 1.2 | Supported. Host withholds/ignores `default_punctuation` (minor < 3) and honours the plugin's capability bits normatively (rule 7). |
| 1.3 | 1.3 | Full v2.4 contract. |
| 1.3 | 1.4+ (future) | Supported at effective minor 1.3 **provided the plugin obeys the additive rule**: the host ignores unknown fields/enum values/capability bits; the plugin tolerates missing fields above 1.3 and must not require the host to speak its newer minor. The host logs one INFO line when plugin minor > host minor. |
| Any | MAJOR != 1 (except raw 0/0 below) | Fail-loud per engine: go-plugin rejects the handshake before any RPC; the `EngineInfo.protocol_version` check is defense in depth. Engine is EXCLUDED under `warn` or boot-fatal under `strict` for eager engines (§2.2). |

Rules for both sides:

1. **Additive only within MAJOR 1.** New fields are optional with zero-value
   semantics equal to the old behaviour; new enum values are ignorable by older
   readers; new capability bits default to the conservative (unsupported)
   behaviour defined in rule 7; existing field numbers, names, types and
   meanings never change. A field the host *must* send for a plugin to function
   is a MAJOR change, not a minor.
2. **The host never sends fields the plugin's effective minor cannot
   understand** (today this covers `SynthRequest` fields 11–14 and any future
   additive request field).
3. **Report `protocol_version = 1` and a truthful `protocol_minor`.** The SDK's
   `Adapt` stamps `1` and `3` only when the author leaves them zero; overriding
   them explicitly is the author's responsibility. A raw gRPC plugin that omits
   both fields (0/0) is treated as protocol 1.0 (minor 0) — degraded, not
   rejected — so hand-written minimal plugins still work; conformance tooling
   flags the missing fields. A partial/other zero (e.g. major 0, minor N; or
   major 2) or any major != 1 is rejected.
4. **`EngineInfo.name` must equal the `<name>` suffix of the binary
   `voicego-engine-<name>`** (exact, case-sensitive). Names are exposed on SSIP
   `LIST OUTPUT_MODULES`/`SET OUTPUT_MODULE`; the host accepts only
   `[A-Za-z0-9][A-Za-z0-9._-]*` (no whitespace or control characters) and at
   most 64 bytes (config validation and discovery enforce the same limit).
   `plugin_version` is the plugin binary's semver string; `library_version` is
   free-form; `sdk_version` is diagnostic only (empty is valid for raw
   plugins; a non-semver value logs one WARN and is never rejected).
   `default_punctuation` (minor ≥ 3) is the plugin's configured default
   punctuation mode: canonical `none|some|most|all`, or empty for
   unspecified/engine default. The host ignores it from minor < 3 plugins and
   never infers it from the plugin's TOML (§3.1).
5. **`Cancel` RPC is gated by `supports_cancel`.** When
   `Capabilities.supports_cancel = true` the host issues `Cancel(utterance_id)`
   best-effort (500 ms timeout, fire-and-forget) on STOP/CANCEL, pre-begin
   pause-abort and stream failure/wedge before releasing the engine gate. When
   `supports_cancel = false` the host **never calls the `Cancel` RPC**; it
   relies solely on stream-context cancellation (the guaranteed stop, §3.3).
   `Cancel` remains a required RPC in the service definition; a plugin that
   advertises `true` MUST answer it safely: `accepted=false` for an unknown,
   finished or already cancelled utterance; never interrupt a subsequent
   utterance (generation guard). Every plugin, regardless of the bit, MUST
   react to stream-context cancellation promptly (§3.3).
6. **Utterance IDs are opaque host strings.** The host generates
   attempt-unique IDs `u-<client>-<msg>-<attempt>`; the same ID is used for the
   `Synthesize` call and its matching `Cancel`. Plugins must not parse the ID
   format or assume reuse across attempts.
7. **Capability bits are normative host behavior.** Unknown bits are ignored.
   After `EnsureReady`, the host snapshots the cached catalog's capability bits
   for the segment; missing catalog/capability info means all bits false
   (conservative, one WARN per engine). No gRPC call is added on the hot path;
   respawned engines supply fresh caps on the next segment. The bits mean:

   | Capability bit | Host behavior in v2.4 |
   |---|---|
   | `supports_cancel` | `true`: fire-and-forget `Cancel` RPC as in v1.2. `false`: **no `Cancel` RPC**; stream-context cancellation + gate release only. |
   | `supports_ssml` | `false`: the host strips markup (`pkg/api/ssml.Strip`: tags/comments/CDATA/DOCTYPE/PIs removed, XML entities decoded, C0 except `\t\n\r` and DEL removed, bare `<`/`&` and other text kept, may return empty) and sets `SynthRequest.ssml=false`; one WARN per engine when SSML was enabled. `true`: forwarded unchanged. `CHAR`/`KEY`/`SOUND_ICON` already force plain text. |
   | `supports_index_marks` | `false`: host drops `IndexMark` events (no SSIP `700`) even if emitted; one WARN per engine if an unadvertised mark arrives. `true`: unchanged `700` ordering after PCM handoff. |
   | `supports_progress` | `false`: host drops `Progress` events; one WARN per engine if emitted. `true`: host-side only (no SSIP progress code exists, no warning). |
   | `supports_spelling` | `false`: host clears `SynthRequest.spelling=false` before `Synthesize`; `SET`/`GET SPELLING` session state is unchanged; one WARN per engine when a client requested spelling. `true`: forwarded unchanged. |
   | `reentrant_synthesis` | **deferred concurrency**: the host still serialises `Synthesize` per engine through `engineGate` and logs one INFO per engine when `true`. Contract meaning: safe if the host runs concurrently; the v2.4 host chooses one call at a time. `false`: unchanged. |
   | `supports_voice_type` | The session delegates `VOICE_TYPE` resolution to the plugin only when the cached catalog has `protocol_minor >= 2 && supports_voice_type`; unknown/lazy-uncached metadata (zero snapshot) is **false** (conservative). The first SPEAK to an uncached lazy engine therefore uses the host language/default-voice fallback (still forwarding `voice_type`); later SPEAKs use the advertised bit. |
   | `supports_punctuation`, `supports_cap_let_recogn`, `supports_pitch_range` | Explicitly **advisory per-request hints**: the host forwards the fields (subject to minor ≥ 2/wire compatibility); engines ignore unsupported values and log once. |
   | `sharing_mode` | Advisory/future; the host serialises one stream per engine, compatible with both values. |

   **v2.4 migration note.** The normative change affects plugins that
   advertised `supports_cancel=false` (the host no longer calls `Cancel`; rely
   on stream-context cancellation) and plugins that advertised
   `supports_ssml`/`supports_spelling`/`supports_index_marks`/
   `supports_progress=false` (the host now strips/clears/drops before the
   call; a plugin-side sanitizer such as piper's remains safe as
   belt-and-braces). Reentrant engines remain serialised (documented
   limitation, not silently ignored).

### 1.3 SDK semver and public API boundary

- SDK MAJOR matches protocol MAJOR; SDK MINOR tracks the protocol minor plus
  additive Go API; SDK PATCH is bug fixes. `EngineInfo.sdk_version` is
  diagnostic only and never used for negotiation or rejection.
- The public Go interfaces `pkg/sdk/engine.Engine` and `Sink` are frozen for
  1.x: no new required methods, no signature changes. Evolution is additive:
  optional interfaces/helpers, behavior-compatible SDK internals,
  `pkg/api/types` additive helpers.
- Public packages for plugin authors: `pkg/api/engine/v1`,
  `pkg/sdk/engine`, `pkg/sdk/engine/enginetest`, `pkg/api/types` (BCP-47 helpers
  `NormalizeLanguageTag`, `MatchLanguage`, `PrimaryLanguageSubtag`).
  `pkg/api/**` and `pkg/sdk/**` import no `voicego/internal/...` package; a
  guard test enforces this, and shipped plugins use only public packages.
- The root module path is `voicego` (local, not proxy-resolvable). Build
  out-of-tree with `require voicego v0.0.0` plus
  `replace voicego => /path/to/voicego` (or a `go.work` containing both
  modules); see `examples/external-engine/`. In-tree plugins live under
  `cmd/voicego-engine-<name>/`.

---

## 2. Discovery, installation, configuration and spawn

### 2.1 Search path and permissions

The host scans these directories in order (first match by `<name>` wins):

1. `[engines].plugin_dir` if set (explicit operator override; prepended);
2. the per-user directory `$XDG_DATA_HOME/voicego/plugins` (fallback
   `$HOME/.local/share/voicego/plugins`), skipped when no usable path can be
   resolved (system daemon with no `HOME`, `HOME=/`) and never fatal if
   unreadable;
3. `/usr/local/libexec/voicego` (local admin override);
4. `/usr/libexec/voicego` (distro packages).

Rules:

- Only executable regular files named `voicego-engine-<name>` with a valid
  name (`[A-Za-z0-9][A-Za-z0-9._-]*`, at most 64 bytes) are candidates.
  Symlinks are resolved; the resolved target and its resolved parent directory
  must be **not group- or world-writable**
  (`mode & 0o022 == 0`). An unsafe candidate is never executed: EXCLUDED at
  boot with a clear diagnostic, ERROR in `--lint`.
- Two candidates with the same `<name>` in the **same** directory are a fatal
  `ErrDuplicateInDir` discovery error. Cross-directory collisions are shadowing
  (first wins): `--lint` reports the winner and each shadowed path; boot logs
  one WARN.
- Discovery is boot-time only; adding a binary requires a restart.
- **No auto-execution of unconfigured binaries.** `[[engines.engine]]` entries
  are the trust boundary: only entries with `enabled = true` are spawned.
  Discovered binaries with no enabled entry are reported by `--lint` (and one
  boot INFO log) with a copy-paste config snippet, never executed.

### 2.2 Root configuration (operator side)

```toml
[engines]
plugin_dir = "/opt/voicego/plugins"   # optional; empty = default search path
recovery_cooldown = "10s"             # 0s disables recovery (v2.3 terminal DEAD)
recovery_cooldown_max = "5m"          # exponential cooldown cap
recovery_max_attempts = 5             # -1 = unlimited; 0 rejected

[[engines.engine]]
name     = "hello"
enabled  = true                       # default true
load     = "eager"                    # "eager" (default) | "lazy"
config   = "/etc/voicego/engines/hello.toml"  # optional
validate = "warn"                     # "warn" (default) | "strict"
```

- `plugin_dir` is optional. A config with zero enabled entries is rejected;
  a config where no enabled engine is discoverable is fatal at boot (zero-engine
  rule).
- **Recovery policy (v2.4, global `[engines]` keys).** Keys must appear before
  the first `[[engines.engine]]` block. `recovery_cooldown` (default `10s`,
  range `0s..24h`; `0s` disables recovery and restores terminal `DEAD` after
  the crash budget); `recovery_cooldown_max` (default `5m`, range `1s..24h`,
  `>= recovery_cooldown` when enabled; caps the exponential cooldown); and
  `recovery_max_attempts` (default `5`, `-1` unlimited or `1..1000`, `0`
  rejected). Defaults give probe deadlines of roughly 10, 30, 70, 150 and
  310 s after `DEAD` (after the 1/2/4/8/16 s crash backoff, max 5 crash
  attempts). While `DEAD` is recoverable the public state stays `DEAD`
  (SPEAK gets `503 ERR ENGINE_DEAD`/`703` fast, catalog retained); a
  successful probe returns to READY without resetting the crash or recovery
  budgets until the engine stays READY for 60 s (`stableResetAfter`), so five
  unstable probes reach terminal `DEAD` (hard failures). Only post-READY
  hard failures enter recovery: a permanent initial spawn failure stays
  `EXCLUDED` and is never retried; since ADR-0022 a load/handshake timeout
  instead enters recoverable timeout quarantine.
  Shutdown stops the recovery timer and bounds any in-flight probe kill.
- `config` is optional. When non-empty the host validates that it is a readable
  regular file and passes its path in `VOICEGO_PLUGIN_CONFIG`; when empty the
  host omits `VOICEGO_PLUGIN_CONFIG` and the plugin uses built-in defaults (or
  fails its own init/`Validate` cleanly). The host never opens or parses the
  file.
- `validate = "warn"` excludes a failing engine and continues. `validate =
  "strict"` makes a missing binary fatal at boot for any enabled engine, and
  makes spawn/handshake/negotiation/`Validate` failures fatal at boot for eager
  engines. An enabled entry's non-empty `config` must be a readable regular
  file at root-config validation time, independent of `validate` policy. A
  lazy spec is checked for binary discovery at boot under the same missing-
  binary rule; a lazy engine's first-spawn failure under strict logs ERROR and
  fails that SPEAK (the engine is excluded), but the running daemon stays up.
  `--lint` forces validation of every enabled lazy engine; failures are ERROR
  under strict and WARN under warn.
- Config packages install engine binaries mode `0755` into any search
  directory; system plugin configs live under `/etc/voicego/engines/<name>.toml`
  (mode `0644`), per-user configs under
  `$XDG_CONFIG_HOME/voicego/engines/<name>.toml`.

### 2.3 Child environment and spawn

The child inherits the host environment **except**: `LISTEN_FDS`, `LISTEN_PID`,
`LISTEN_FDNAMES`, `NOTIFY_SOCKET`, `WATCHDOG_USEC`, `WATCHDOG_PID`,
`VOICEGO_DAEMONIZED`, host `PLUGIN_*`, every `VOICEGO_ENGINE_*` variable
(including `VOICEGO_ENGINE_STANDALONE`), the magic cookie,
`VOICEGO_PLUGIN_CONFIG`, and any ambient `VOICEGO_PLUGIN_LOG_LEVEL` /
`VOICEGO_PLUGIN_LOG_FORMAT`. The host then adds the contract magic cookie,
the explicit logging variables below, and — only when
`[[engines.engine]].config` is non-empty — `VOICEGO_PLUGIN_CONFIG`.
`HOME`, `PATH`, `TMPDIR`, locale, `XDG_*`, model/data paths and audio
environment are preserved. `SkipHostEnv=true` prevents go-plugin from
re-appending the raw host environment. Under socket activation the daemon
claims its listener (CLOEXEC duplicate) before spawning any engine, so plugins
never inherit the SSIP listener.

#### Engine logging environment contract

Every engine spawn receives these two variables appended by the host (ambient
values from the daemon's environment are stripped first, so a launcher cannot
inject or shadow them):

| Variable | Values | Default | Meaning |
|---|---|---|---|
| `VOICEGO_PLUGIN_LOG_LEVEL` | `debug` / `info` / `warn` / `error` (`warning` accepted as `warn`; other values fall back to `info`) | `info` | Engine log level derived from the host `[server].log_level` |
| `VOICEGO_PLUGIN_LOG_FORMAT` | `text` / `json` (other values fall back to `text`) | `text` | Engine log line format derived from the host `[server].log_format` |

- **SDK helper.** Plugins should call
  `logger := enginesdk.LoggerFromEnv("<component>")` **before** `Serve` and
  use that `*slog.Logger` for their own diagnostics (and pass it to
  `enginesdk.WithLogger(logger)` so SDK diagnostics share the level, format
  and component attribute). `LoggerFromEnv` reads the two variables, writes to
  the real `os.Stderr` captured at call time (go-plugin redirects `os.Stderr`
  while serving), attaches the component as a `component` attribute, and falls
  back to `info` / `text` for unset or invalid values. Raw Route A plugins may
  read the same variables directly.
- **Stderr relay.** The host drains each plugin's stderr itself and relays
  every line into host `slog` with `engine=<name>` attribution and the parsed
  severity: JSON log objects (`level`/`msg` and hclog `@level`/`@message`),
  `slog` text lines (`level=DEBUG|INFO|WARN|ERROR`) and hclog text lines
  (`[DEBUG]` … `[ERROR]`) are parsed; free-form lines are ERROR when they
  contain error/fatal/panic, otherwise INFO. The relay is the only owner of
  the child stderr pipe (go-plugin sees an empty reader), so lines are emitted
  exactly once and never duplicated.
- **Level and suppression.** The host logger applies its own level to relayed
  records, so DEBUG engine lines are suppressed whenever the host is above
  debug. Engines must still honour `VOICEGO_PLUGIN_LOG_LEVEL` (do not emit
  debug logs unconditionally) — debug logging is for diagnosis, not normal
  operation. The host sets the engine level/format from the same
  `[server].log_level` / `[server].log_format` values, so changing the daemon
  level changes both host and engine verbosity.
- **Redaction and bounds.** Engines must never log raw speech text, client
  names, secrets or full request payloads; log lengths, IDs and metadata
  instead (the SDK's `Adapt` debug breadcrumbs log `text_len` only). Each
  relayed line is bounded to 4096 bytes; longer lines are truncated with a
  `...(truncated)` suffix while the remainder is drained so a chatty engine
  cannot block on a full pipe.
- **Rotation is host-side.** Engine logs flow through the host logger and its
  destination (`stderr`/journald, or the rotating `[server].log_file`). An
  engine plugin must not open, append to or rotate the daemon's log file; use
  stderr (or the SDK logger) only.

Spawn sequence:

1. Host launches `voicego-engine-<name>` via go-plugin with the cookie (and
   optional config path). Handshake budget is 30 s (`HandshakeTimeout`).
2. Plugin reads/parses its own config (if `VOICEGO_PLUGIN_CONFIG` is present)
   and initialises its synthesis library **before** serving. An init failure
   exits before `Serve` and surfaces as a failed handshake → EXCLUDED (or
   boot-fatal under `strict` for an eager boot; a lazy engine's first spawn
   logs ERROR, excludes the engine and fails that SPEAK).
3. Host dials gRPC over the per-spawn go-plugin socket (runtime directory mode
   `0700`) and calls `GetInfo`, `ListLanguages`, `ListVoices`, `Validate`;
   results are cached for the process lifetime. Any non-OK status, name
   mismatch, protocol MAJOR mismatch or `Validate.valid == false` excludes the
   engine with a bounded diagnostic.
4. After an **eager** engine reaches READY, the host performs one warmup
   `Synthesize(Text="warmup", Voice="", UtteranceId="warmup-<name>")` and
   discards the PCM. It is an optimisation: failure logs WARN and the engine
   stays READY. Plugins must tolerate an empty voice and this short synthetic
   text without side effects that matter (for example, billed remote engines
   should special-case the warmup text or document the request). Respawned
   engines are not re-warmed. Lazy engines are warmed by their first real
   SPEAK, not at boot.

### 2.4 Diagnostics (`voicegod --lint`)

`--lint` runs config validation, discovery, spawns/validates every enabled
engine (including lazy ones), binds no transports and exits non-zero only on
ERROR-level findings:

- config schema/load errors (including an unreadable non-empty `config` path);
  zero enabled/available engines; duplicate-in-dir discovery; unsafe
  permissions; plugin `default_voice`/`default_language` absent from the
  engine's own catalog; global default mismatches — ERROR;
- missing configured binary or spawn/handshake/version/`Validate` failure —
  ERROR under `strict`, WARN under `warn` (warn-excluded engines still lint
  clean, preserving portable all-engines-enabled configs);
- discovered-but-unconfigured binary (WARN with config snippet); cross-dir
  shadow (WARN); catalog contract violations from the shared public
  `ValidateCatalog` (empty voice names or duplicate names within the same
  canonical language, malformed/duplicate language tags, voice language not in
  `ListLanguages`, bad gender/variant, non-canonical `default_punctuation`) —
  WARN.

---

## 3. RPC semantics

### 3.1 Control plane (`GetInfo`, `ListLanguages`, `ListVoices`, `Validate`)

- Called once at spawn and cached until the process is restarted; catalogs are
  static post-handshake. A plugin must not change its catalog without a
  respawn/re-handshake.
- `GetInfo` returns identity, versions, `Capabilities`, `default_format`,
  (minor ≥ 1) optional `default_voice`/`default_language`, and (minor ≥ 3)
  optional `default_punctuation` (canonical `none|some|most|all`; empty =
  unspecified/engine default). `default_format` must be `PCM_S16LE` or
  `PCM_F32LE` (unknown is rejected). The host exposes
  `default_punctuation` to SSIP `GET PUNCTUATION` only when the plugin reports
  `protocol_minor >= 3` and the token is canonical; otherwise (including lazy
  uncached engines and minor < 3 plugins) `GET PUNCTUATION` returns `none`
  until an explicit `SET PUNCTUATION`. `SPEAK` still forwards
  `Punctuation=""` until an explicit SET so the plugin's own TOML default is
  applied once by the plugin; `GET` never marks the session punctuation as
  explicitly set. `voicegod` never parses the plugin's TOML for this.
- `ListLanguages` returns at least one language; each code is a non-empty,
  canonical BCP-47 tag (`pkg/api/types.NormalizeLanguageTag`), unique after
  normalization; `name` is an optional human label.
- `ListVoices` returns the voices for the requested language filter (`""` = all)
  and must be consistent with the filter. Catalog rules:
  - `Voice.name` is non-empty, stable, and contains no whitespace or control
    characters (SSIP `LIST SYNTHESIS_VOICES` is tab-delimited). It is unique
    per `(canonical language tag, exact voice name)` (`NormalizeLanguageTag`);
    the same name may appear in different languages. It is the value clients
    pass as `SET VOICE` and the host forwards in `SynthRequest.voice`.
  - `Voice.language` is a valid canonical BCP-47 tag matching a declared
    `Language` (via `MatchLanguage`); a plugin SHOULD accept any BCP-47 tag that
    matches via `MatchLanguage`.
  - `Voice.variant` is an optional token with no tabs/newlines; `gender` is
    `"male"`, `"female"` or `""`; `sample_rate` is advisory per-voice native rate
    or 0 (the per-chunk rate is authoritative).
  - Voice names need not be globally unique across engines; session engine
    selection disambiguates.
- `EngineInfo.default_voice`/`default_language` (minor ≥ 1) must exist in the
  plugin's own catalog when non-empty; the host uses them for catalog-aware
  fallback. `--lint` and `enginetest` validate membership.
- `Validate` at handshake is the overall engine check (empty voice/language).
  `Validate(voice, language)` remains available for tools and must pass for
  catalog pairs; the host does not call it per SPEAK. `valid=false` may include
  `detail` and `missing` (logged, bounded). Request-time voice/language
  handling is the host's catalog resolution plus the engine's own handling of an
  unknown voice (may return an error → post-admission synth failure).
- The host tolerates duplicate/empty catalog entries at runtime (first-wins
  indexes) but `--lint` and `enginetest` report them as contract violations.
- **Catalog strings are untrusted host input.** Before rendering engine or
  catalog metadata in SSIP replies (`LIST`/`X-*` names, language codes/names,
  voices, variants, genders, hints), the host caps each field at 256 runes,
  replaces invalid UTF-8 with U+FFFD, and replaces CR/LF/C0 controls (including
  TAB) with spaces; the SSIP writer also sanitizes every reply/event line as
  defence in depth. Plugins should still emit clean metadata: voice names must
  be non-empty, stable, free of whitespace/control characters, and unique
  within each canonical language.
- Each health-watcher generation owns its own crash-report channel: an
  abandoned watcher from a previous process generation cannot deliver a stale
  crash into a healthy respawned engine. This is host-internal hardening with
  no plugin-visible change.

### 3.2 `Synthesize`

- Server-streaming: one `SynthRequest`, a stream of `AudioChunk` until EOF
  (success) or non-OK status (failure). Returning `nil`/EOF is success even
  with no PCM (host emits `701` + `702` for an empty utterance).
- Every chunk carries PCM, an event, or both; an empty chunk with neither is a
  contract violation. A non-empty PCM chunk must satisfy §4.
- `rate`/`pitch`/`volume` (and `pitch_range`) are the SSIP wire scale
  `-100..100`, forwarded verbatim; the plugin maps them to native units
  internally. `punctuation` (`""` = plugin default; `none|some|most|all`),
  `spelling`, `cap_let_recogn`, `voice_type`, `kind` (`TEXT/CHAR/KEY/
  SOUND_ICON`) arrive when the plugin's effective minor is ≥ 2 (fields 9–10
  always for wire compatibility).
- First chunk flushes as early as possible; do not buffer the whole utterance.
  `IndexMark`/`Progress` chunks preserve causal order with PCM; an event chunk
  flushes pending PCM first (the SDK chunker does this).
- Backpressure is gRPC/HTTP-2 flow control: when the host stops calling `Recv`
  (blocked sink or host PAUSE), `Send` blocks. Do not treat backpressure as
  cancellation; do not add unbounded internal buffering.
- The host's first-chunk watchdog is 12 s and inter-chunk watchdog is 3 s;
  timeout cancels the stream, reports an engine-wedge failure and requests a
  restart. Paused periods are excluded (§3.5).

### 3.3 `Cancel`

Called only when the plugin advertises `supports_cancel=true` (§1.2 rule 5).
Best-effort, bounded (host timeout 500 ms), fire-and-forget; `accepted` is
advisory and errors are logged without failing the original request. When
`supports_cancel=false` the host never calls `Cancel`; stream-context
cancellation is the sole stop. Must be safe for unknown, finished and
already-cancelled IDs (`accepted=false`), and must use a generation guard so a
late Cancel cannot interrupt a subsequent utterance. Every plugin's
`Synthesize` MUST return promptly when its stream context is cancelled — that
is the guaranteed stop. The host may call `Cancel` on STOP/CANCEL, on a
pre-begin pause-abort of an attempt (old attempt ID; the resumed retry gets a
new ID), and best-effort on stream failure/wedge.

### 3.4 `Shutdown`

Called once during daemon shutdown with a bounded timeout (3 s default);
release native resources and return promptly. Errors/timeouts are logged and
the process is killed via the ADR-0003 budget. No RPC runs after `Shutdown`
returns. Shutdown also covers `DEAD`/quarantine: the host stops the recovery
timer, bounds any in-flight recovery probe (cancel/fence/kill, never leaving an
orphan child), clears dead/pending metrics, and then performs the normal
per-engine shutdown budget. Failure to answer within the budget is never
allowed to hang daemon exit.

### 3.5 Interaction with PAUSE/RESUME (host-side, no engine change)

PAUSE/RESUME (ADR-0008) is implemented entirely by the host stopping reads and
writes; there is no new RPC or proto field. While paused with an audio lease:

- The stream context stays alive; the host stops reading, so HTTP/2 flow
  control stalls the engine. Health checks continue independently.
- Watchdogs are suspended and reset to the full inter-chunk deadline on resume;
  a pause before the first chunk aborts the attempt and retries after resume
  with a fresh utterance ID (and a best-effort `Cancel` for the old ID).
- On STOP/CANCEL/preemption while paused the existing cancel path runs
  (stream-context cancel, best-effort `Cancel`, terminal `703`, no resume
  event). A paused active lease holds its output module until resume, STOP,
  CANCEL, preemption, device loss or shutdown (documented host limitation).

### 3.6 Error taxonomy (host mapping)

**Handshake / control plane** (`GetInfo`, `ListLanguages`, `ListVoices`,
`Validate` at spawn): spawn failure, cookie/handshake failure, handshake
timeout (30 s), non-OK RPC status, name mismatch, protocol MAJOR mismatch or
`Validate.valid=false` → engine EXCLUDED with a bounded diagnostic and not
restarted (post-READY crashes follow the ADR-0003 crash-backoff then ADR-0014
recovery/quarantine path: `CRASHED` → `RESTARTING` → `DEAD`, then bounded
cooldown probes until terminal `DEAD`). Under `strict`
an eager boot-time failure (or missing binary in any enabled entry) is fatal;
a lazy first-spawn failure logs ERROR and excludes the engine while the daemon
stays up. Under `warn` the engine is logged and excluded.

**`Synthesize` and data plane:**

| Condition | Host behaviour |
|---|---|
| `nil`/EOF | success (empty utterance → `701`/`702` host events). |
| `codes.Canceled` or host request-context cancellation | cancellation; terminal `703` after `701` if already begun; no error event, no `702`. |
| Any other gRPC status (`InvalidArgument`, `FailedPrecondition`, `Unimplemented`, `Internal`, `Unknown`, `Unavailable`, `DeadlineExceeded`, …) | post-admission failure: text-framed sessions receive terminal `703 CANCELED` (cause logged); binary-framed sessions receive id-carrying `502 ERR INTERNAL`. The plugin process is not killed for an ordinary RPC error; wedge/health/exit rules apply only on deadline/health/process failure. |
| Data violation (§4: unknown format, non-mono, rate ≤ 0, misaligned length, format change within utterance) | synth failure with a specific log message: the host error wraps `dispatch.ErrInvalidPCM` and records the `format_mismatch` failure class; the chunk never reaches the sink (a first-chunk violation emits no `701`); same `703`/id-carrying `502` delivery. |
| SPEAK routed to a DEAD engine (refused at admission; also during recovery quarantine/probe, fast-fail without waiting) | `503 ERR ENGINE_DEAD` on binary framing; `703 CANCELED` on text. |
| First-chunk 12 s / inter-chunk 3 s timeout | stream cancelled, engine-wedge failure, restart requested; `Cancel` sent best-effort only when `supports_cancel=true`. |

SDK error normalisation (behavior-compatible hardening): `context.Canceled` →
`codes.Canceled`; `context.DeadlineExceeded` → `codes.DeadlineExceeded`;
existing gRPC status errors preserved; error messages truncated to ≤ 1024 bytes
on the wire/log. Plugins must not include secrets in error messages.

**`Cancel`**: best-effort, bounded, errors never fail the original request.
**`Shutdown`**: called once, bounded; errors/timeouts logged then killed.

### 3.7 SDK hardening

`Adapt` (Route B) and `Serve` (Route A gRPC interceptors) recover panics in
every RPC handler, log the stack at ERROR and return `codes.Internal` (a
streaming panic terminates the stream with `codes.Internal`) instead of
crashing the plugin process. A panic in a native callback thread cannot be
recovered and remains a process crash (ADR-0003 isolation handles it).

---

## 4. PCM payload contract (v1.2, strict)

A PCM chunk (non-empty `pcm`) MUST carry:

- `format` in `{PCM_S16LE, PCM_F32LE}`;
- `channels == 1` (mono is the only v1.2 channel layout; stereo is out of
  contract);
- `sample_rate > 0` (native rate; the host resamples to the device rate);
- `len(pcm)` an exact multiple of `channels * bytes_per_sample` (2 for S16LE,
  4 for F32LE).

One `Synthesize` call emits one constant `(sample_rate, channels, format)` on
every PCM chunk. Rate changes between utterances are normal; a change within
an utterance is a synth failure. Event-only chunks (`len(pcm) == 0`) may carry
zero format fields; the host does not validate them. Unknown enum values are
never coerced to S16LE.

Enforcement:

- The host validates every PCM chunk **before** touching the sink or emitting
  `701 BEGIN` for the first chunk and maps a violation to a post-admission
  synth failure (§3.6).
- The SDK's `Sink.WritePCM` validates the same rules and rejects
  mid-utterance format/rate changes with an error before anything invalid
  reaches the wire; the chunker never defaults unknown formats to S16LE.
- Built-in sinks accept mono S16LE and mono F32LE for playback. In v1.2
  ALSA/JACK normalise F32LE to their internal S16LE pipeline (documented;
  `achieved` remains the device/S16LE format); `pkg/api/sink.AudioChunk.Format`
  stays authoritative. Conversion rules: little-endian IEEE-754 float32,
  NaN/±Inf → 0, clamp to `[-1, 1]`, round to nearest S16 (`-1 → -32768`,
  `+1 → +32767`), no dithering. Unknown encodings/channels/rates are rejected
  with `ErrFormatMismatch` at `Open`/`Write`.
- Host prewarm uses the default engine's advertised `DefaultFormat` (S16LE or
  F32LE) with mono; only unknown formats or non-mono engines skip prewarm. A
  mismatch between the prewarmed handle and the first chunk still discards and
  reopens lazily as defense in depth.

---

## 5. Trust, security and isolation

- Engine plugins are **trusted native code** running as the daemon's user.
  There is **no sandbox** in v2.2 (no seccomp, namespaces, UID split or
  capability drop). The magic cookie is a handshake guard, not authentication;
  `VOICEGO_PLUGIN_CONFIG` is not a secret.
- Filesystem permissions: discovery/lint refuse any candidate whose resolved
  binary or resolved parent directory is group- or world-writable
  (`mode & 0o022 != 0`), because executing such a file is unsafe even for a
  same-user daemon.
- Runtime isolation per ADR-0003: process groups, `Pdeathsig(SIGKILL)`, bounded
  kills, restart backoff (1/2/4/8/16 s, max 5), 60 s stability window and
  shutdown budgets (drain 5 s / Shutdown RPC 3 s / kill 3 s). Per ADR-0014,
  post-READY `DEAD` is recoverable (quarantine → bounded exponential cooldown
  probes → READY or terminal `DEAD`) with the global `[engines]` recovery
  policy (§2.2). Since ADR-0022 the systemd keepalive gate is server accept
  loops + `Supervisor.Alive()` (supervisor not closed): engine states never
  withhold `WATCHDOG=1`, timeout-class failures never consume hard budgets or
  reach terminal `DEAD`, and an initial-spawn handshake timeout quarantines
  recoverable `DEAD` instead of permanent `EXCLUDED`. `Supervisor.Healthy()`
  remains the engine-availability diagnostic matrix. go-plugin sockets stay in
  the per-daemon `0700` runtime directory. Plugins never
  receive the daemon's SSIP listener socket.
- Only engine plugin binaries may link a TTS library; `voicegod` links none
  (`make verify-ldd`).
- Discovery never executes unconfigured binaries; only explicitly enabled
  config entries are spawned.

---

## 6. No dynamic sink plugins

Sinks remain **in-process** (compiled into `voicegod` via
`internal/sink/factory`); there is no dynamic/subprocess sink loading. v2.3
adds the native in-process `pipewire` sink alongside `alsa`, `jack2` and
`null` (ADR-0011). The public `pkg/api/sink` contract is additive: the required
six-method `Plugin` interface is unchanged; optional extensions
(`Diagnostics`, `EventSource`, `PauseController` with `Caps.Pausable` from
ADR-0008, and `Prober` with the `ErrUnavailable` sentinel added in v2.3 per
ADR-0010) are
type-asserted; new `Caps` fields and sentinels are additive. `Prober.Probe`
is cheap (design target <= 250 ms), side-effect-free (no stream/device open),
context-cancellable, and non-committal; a sink without `Prober` is treated as
available, and a backend missing from the build/host returns an error wrapping
`ErrUnavailable` so `"auto"` skips it. A third party can implement a sink
against `pkg/api/sink` today only by building a custom `voicegod` or
upstreaming the sink; dynamic sink plugins are a later-major question.

---

## 7. Public types and SDK helpers

- `pkg/api/types`: `NormalizeLanguageTag`, `MatchLanguage`,
  `PrimaryLanguageSubtag` (BCP-47 canonicalisation/matching; used by the host,
  shipped engines and the external example). `SampleFormatFromProto` returns
  `ok=false` for unknown enum values; callers must validate before converting
  back with `ToProto`.
- `pkg/api/sink`: additive `Prober` interface and `ErrUnavailable` sentinel
  (v2.3) used by the `"auto"` sink selection; `Diagnostics`, `EventSource`
  and `PauseController` remain optional extensions.
- `pkg/api/ssml`: `Strip` (v2.4) — host-side SSML sanitizer used when a plugin
  advertises `supports_ssml=false`; byte-identical semantics to piper's
  sanitizer and parity-tested.
- `pkg/sdk/engine`: `Engine`, `Sink`, `Adapt`, `Serve`, `Version` (`1.3.0`),
  `ConfigPath`, `ConfigBytes`, `ErrNoConfig`, `WithLogger`,
  `WithStandalone`, `StandaloneEnv`, `LoggerFromEnv` (plus the
  `PluginLogLevelEnv` / `PluginLogFormatEnv` constants and defaults), and
  optional interfaces. v2.4 SDK hardening (§3.7):
  - `CGoExecutor.Start()` called twice returns an error wrapping
    `ErrExecutorStopped` (no second worker; the executor stays usable), and
    after `Stop` returns `ErrExecutorStopped`. Each work item is panic-recovered
    on the pinned worker; a panic becomes a bounded non-nil error result and the
    worker stays pinned and alive.
  - `Stop()` uses a bounded join timeout (`DefaultExecutorStopTimeout = 2s`,
    `NewCGoExecutorWithStopTimeout`); `StopContext(ctx)` returns an error
    wrapping `ErrExecutorStopTimeout` and `ctx.Err()` on timeout and abandons
    not-yet-started queued items (`ErrExecutorStopped`); a running C call
    cannot be interrupted (the host's bounded Shutdown/Kill is the remedy).
    Stop/StopContext are idempotent.
  - `ValidateCatalog(info, languages, voices) []CatalogIssue` checks catalog
    rules (engine name, non-empty catalogs, canonical unique BCP-47 tags, voice
    name rules including uniqueness per canonical language, declared voice
    languages, variants, gender, defaults membership and canonical
    `default_punctuation`); the host stays tolerant
    at runtime while `enginetest`/tooling report violations.
  See `docs/PLUGIN_SDK.md`.
- `pkg/sdk/engine/enginetest`: conformance checks (`CheckServer`,
  `CheckEngine`, `CheckBinary`); v1.3 validates `default_punctuation`
  canonicality and asserts `Cancel` RPC behavior only when
  `supports_cancel=true`, while always testing stream-context cancellation,
  bounded termination and subsequent synthesis. See `docs/PLUGIN_DEV.md`.

---

## 8. Developer tooling and verification (summary)

- `pkg/sdk/engine/enginetest`: in-process (`CheckServer`, `CheckEngine`) and
  black-box (`CheckBinary`) conformance checks.
- `cmd/voicego-plugin`: `init` scaffold and `check` black-box verifier. v2.3
  release packages stage `/usr/bin/voicego-plugin` (the tarball installer puts
  it in `$PREFIX/bin/`); it is not an engine binary and is not discovered as
  `voicego-engine-*`.
- `examples/external-engine/`: nested external module using only public
  packages; release packages ship `examples/` under
  `/usr/share/doc/voicego/examples/`.
- Release artifacts also ship the plugin docs (`PLUGIN_CONTRACT.md`,
  `PLUGIN_DEV.md`, `PLUGIN_SDK.md`, `ENGINE_CONTRACT.md`, `SPEC_V2.md`) under
  `/usr/share/doc/voicego/` and attach the deterministic source snapshot
  `voicego-<artifact_version>-src.tar.gz` so external plugins can build
  offline against the local `voicego` module. The snapshot vendors no Go
  modules, so `GOPROXY=off` builds need a warm Go module cache (`go mod
  download` while online) for the plugin's pinned third-party dependencies.
- `voicegod --lint`: operator-facing config/catalog/live-spawn diagnostics,
  including the filtered `"auto"` sinks candidate order per auto source
  (schema/name checks only; no audio probe).
- `make gate` builds and conformance-tests the external example.

Full instructions and compatibility matrix are in `docs/PLUGIN_DEV.md`.

---

## 9. Cross-references

| Topic | File |
|---|---|
| Wire proto and constants | `pkg/api/engine/v1/engine.proto`, `pkg/api/engine/v1/version.go` |
| Developer guide | `docs/PLUGIN_DEV.md` |
| Go SDK reference | `docs/PLUGIN_SDK.md` |
| Implementer overview | `docs/ENGINE_CONTRACT.md` |
| gRPC transport details | `docs/IPC_PROTOCOL.md` |
| Wire specification | `docs/SPEC_V2.md` |
| Operator config | `docs/CONFIG.md` |
| ADR-0007 (this contract) | `docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md` |
| ADR-0008 (pause/resume) | `docs/adr/0008-pause-resume-semantics.md` |
| ADR-0009 (BLOCK grouping) | `docs/adr/0009-block-grouping-deferred.md` |
| ADR-0010 (output sink routing) | `docs/adr/0010-output-sink-routing.md` |
| ADR-0011 (native PipeWire sink) | `docs/adr/0011-native-pipewire-sink-dlopen.md` |
| ADR-0013 (Arch package and developer artifacts) | `docs/adr/0013-arch-package-and-developer-artifacts.md` |
| ADR-0014 (engine reliability and contract v2.4) | `docs/adr/0014-engine-reliability-and-contract-v2.4.md` |
