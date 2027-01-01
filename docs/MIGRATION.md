# Migration — Phase 1 / 2 / 3 / Phase-4 monolith → voicego v2

This doc covers what changes for an operator moving from earlier voicego
to v2's subprocess-plugin model, and what stays compatible. The short
version: SSIP Layer 1 remains protocol-compatible for stock clients (Orca,
`spd-say`, libspeechd) with documented behavioural divergences in
`docs/WIRE_DIVERGENCES.md`; the engine layer moved out of process.

For the architecture rationale see `docs/ARCHITECTURE_V2.md`. For the
detailed config schema see `docs/CONFIG.md`.

---

## Engine health resilience (ADR-0022)

No config-schema, SSIP-wire, engine-contract or public-state changes. Defaults
remain internal to `enginehost.Config` (`HealthPingTimeout` 2 s, hysteresis
3 failures + 8 s grace, 250 ms starvation threshold, timeout cooldown cap
5 min). Timeout-class failures no longer crash/restart engines or consume hard
crash/recovery budgets, initial-spawn timeouts quarantine instead of permanent
`EXCLUDED`, and the systemd watchdog gate is server accept loops + supervisor
liveness (engine states no longer withhold `WATCHDOG=1`). New additive metrics:
`voicegod_engine_health_starved_total`, `voicegod_engine_health_unresponsive_total`,
`voicegod_engine_timeout_failures_total`.

---

## v2.6 → v2.7 migration (CLI, drop-ins, distribution, reload)

v2.7 is additive for existing configs and SSIP clients, but operators gain
new tools and should know the authority and reload rules. For full command
reference see [`CLI.md`](CLI.md); for plugin bundles and trust see
[`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md); for the decision record
see [`docs/adr/0017-voicego-ctl-and-plugin-distribution.md`](adr/0017-voicego-ctl-and-plugin-distribution.md).

- **`voicego` control and plugin CLI.** Release artifacts and `make install`
  now ship the pure-Go static `voicego` binary alongside `voicegod` and
  `voicego-plugin`. It provides `voicego ctl ...` for transactional config
  inspection/editing, live discovery, validation, backups and verified reload,
  and `voicego plugin ...` for catalog queries, signed bundle install,
  update, rollback, remove and conformance checks (engine enable/disable is a
  `ctl engine` operation, not a plugin command). Do not
  edit a running daemon's files and assume they take effect; use `ctl reload`
  or restart as described below. Existing hand-edited configs remain valid.
- **Config drop-ins and schema.** The root `voicego.toml` is decoded strictly
  (unknown keys are errors). The effective engine list can come from
  `engines.d/*.toml` drop-ins in the root-sibling directory and the user
  `$XDG_CONFIG_HOME/voicego/engines.d/`, with root `[[engines.engine]]`
  entries highest in precedence; see `docs/CONFIG.md` §1. One block per file,
  filename stem must match engine name, duplicate names in one directory are
  fatal, and shadowing is reported as warnings. `ctl` maintains a shared
  effective-config digest (`sha256:...`) computed over the root, parsed
  drop-ins, output files and configured engine configs, and the daemon writes
  verified runtime state to `runtime.json` under `$XDG_RUNTIME_DIR/voicego/`
  (fallback under `$XDG_STATE_HOME/voicego/run/`). Engine config files remain
  plugin-owned and are passed via `VOICEGO_PLUGIN_CONFIG`; the host snapshots
  and digests them but does not interpret engine-specific keys.
- **Reload semantics.** There is still no filesystem watcher. `SIGHUP` (or
  `voicego ctl reload`, which verifies the daemon identity and reload result
  before exiting) runs a full serialized reconcile. Live keys are `[engines]`
  and `[defaults]`, plus per-engine `output_module` overrides to already
  loaded endpoints. Changes to `[server]`, `[transports.*]`,
  `[ssip.limits]`, `[mtls]` structure, the `[[include.output]]` set, or output
  endpoint files are restart-required: they are reported in `last_reload` and
  stay on the active snapshot until a restart (a reload whose only changes
  are restart-required is accepted; a live change that depends on an
  unapplied restart-required change is rejected). mTLS server
  certificate/key and revoked-set contents still reload on `SIGHUP`; CA pool
  changes require a restart. `voicego plugin` mutations trigger an automatic reload of the
  running daemon when it is safe to do so (`--no-reload` opts out).
- **Engine/plugin split and classic espeak bundle.** Core release artifacts
  ship only the `espeak-ng` engine; classic espeak, RHVoice, piper and Newfon
  are optional per-user plugins. Classic espeak is packaged as a signed
  schema-2 bundle and installed with
  `voicego plugin install` (catalog or `--file <bundle.tar.gz> --trust-key
  <key>`, plus `--allow-unsigned` only for local testing, never release
  artifacts). The installer seeds `~/.config/voicego/engines/espeak.toml` and
  writes a managed `~/.config/voicego/engines.d/espeak.toml` drop-in; root
  `[[engines.engine]]` stanzas override it. The obsolete legacy in-repo
  builders and per-user installers were removed in ADR-0024 Phase 5; older
  published bundles remain installable from the immutable catalog. The
  default catalog requires an embedded or explicit project trust key: source
  builds embed an empty placeholder and fail with exit 2 on the default catalog
  unless `--trust-key`, a trust-key environment variable, or `--allow-unsigned`
  is given, while release builds may inject the project Ed25519 public key at
  build time (`-ldflags -X`; no private key lives in the repository).
- **Plugin manifests and catalogs.** Schema-1 `plugin.json` gains/formalizes
  `voices`, `config_schema`, `runtime.requirements`, `model_requirements`,
  and `engine_defaults`; `requirements` are preflighted at install and
  model downloads are deferred (not downloaded by the plugin manager). Voice
  name uniqueness is language-scoped per ADR-0018: duplicates across different
  canonical BCP-47 languages are valid, while duplicate `(language, name)` in
  one canonical language remain invalid and fail conformance at install.
  `voicego-plugin check` wraps binary conformance (`{ok,binary,config,errors}`).
- **No wire or protocol break.** SSIP clients, plugin protocol 1.x, SDK 1.3.0
  and existing engine binaries keep working. v2.7 adds CLI, distribution,
  config-edit, and reload infrastructure rather than a new wire version.

---

## 1. What stays the same (FROZEN)

The Layer-1 SSIP wire keeps the same protocol shape and stock clients keep
working. Voicego is not byte-for-byte identical to speech-dispatcher on every
error path: divergences are enumerated in `docs/WIRE_DIVERGENCES.md`, and
`[ssip] reply_code_profile` selects upstream canonical error codes (default)
or the deprecated legacy voicego 4xx family.

| Surface | Status |
|---|---|
| **SSIP wire** (text and binary-framed) | COMPATIBLE — `SSIP_VERBS.md`, `BINARY_SSIP.md`, and divergences in `docs/WIRE_DIVERGENCES.md` (repo root) |
| **Transports** — UNIX, TCP, mTLS | UNCHANGED — `TRANSPORTS.md`, `MTLS_SETUP.md` (repo root); optional systemd socket activation for the UNIX transport (ADR-0004) |
| **X-verbs** — `X-ENGINES` (282), `X-LANGUAGES` (283), `X-VOICES` (284) | IMPLEMENTED — re-implemented on v2 against the Phase-3-monolith reference (D-V2-6) |
| **LIST verbs** — `LIST OUTPUT_MODULES` (250), `LIST SYNTHESIS_VOICES` (249), `LIST VOICES` (247) | IMPLEMENTED — sourced from the cascaded engine-plugin catalog; `LIST SYNTHESIS_VOICES` supports language/variant filters |
| **SSIP conformance wave + v2.2** | SET NOTIFICATION (default off, safety exception on failure), shared `self`/`all`/client-UID scopes for `SET`/`STOP`/`CANCEL`/`PAUSE`/`RESUME`, canonical reply codes, language-tag normalization, `CHAR`/`KEY`/`SOUND_ICON` kinds, empty-text SPEAK `227`, GET OUTPUT_MODULE. Behavioural `PAUSE`/`RESUME` landed in v2.2 (`211`/`212`, notification-gated `704`/`705`, `PauseController`, STOP/CANCEL clearing; a paused active lease holds the output module — documented limitation). G7 `BLOCK` grouping/`332` gating and group-aware equal-priority `TEXT`/`NOTIFICATION` preemption landed in v2.8.5 (ADR-0009 §7; session default priority `MESSAGE`); remaining gaps are full `HISTORY` (only `HISTORY GET CLIENT_ID`) and strict-higher preemption parity. See `SSIP_VERBS.md` §8 and `docs/WIRE_DIVERGENCES.md`. |
| **Engine parameter wave + plugin contract 1.2** | `PUNCTUATION`, `CAP_LET_RECOGN`, `PITCH_RANGE`, `VOICE_TYPE`, `SPELLING` and `CHAR`/`KEY`/`SOUND_ICON` forwarded over engine ProtocolMinor 2 (fields 11–14 + `UtteranceKind`); plugins at minor < 2 keep legacy behaviour with one WARN per engine/feature. v2.2 froze protocol MAJOR 1 / MINOR 2 (additive-only, effective minor `min(host, plugin)`), requires mono S16LE/F32LE PCM, and adds SDK 1.2.0, `voicego-plugin` CLI, `enginetest`, `examples/external-engine/` and the public contract in `docs/PLUGIN_CONTRACT.md` / `docs/PLUGIN_DEV.md`. |
| **v2.4 reliability + plugin contract 1.3 (ADR-0014)** | `DEAD` becomes recoverable quarantine with bounded exponential cooldown probes (global `[engines]` keys `recovery_cooldown` default `10s`, `recovery_cooldown_max` `5m`, `recovery_max_attempts` `5`; `0s` disables, `-1` unlimited); a recoverable `DEAD` counts as watchdog-healthy and terminal all-`DEAD`/`EXCLUDED` escalates via systemd. Capability bits become normative host behaviour; contract MINOR 3 / SDK 1.3.0 adds `EngineInfo.default_punctuation` (feeds `GET PUNCTUATION`), synchronous `SPEAK` invalid-UTF-8 validation (canonical `501` / legacy `412`), public `ValidateCatalog`, and `CGoExecutor` hardening. Additive; old plugins and hosts interoperate. |
| **D1–D6 decisions** | UNCHANGED — `SET OUTPUT_MODULE` selects the engine plugin; cascade validation runs against the plugin RPCs; `[[engines.engine]] validate = "warn"\|"strict"` is wired in v2.2 (`warn` excludes failing engines; `strict` makes eager boot failures fatal; lazy first-spawn failures log ERROR and fail that SPEAK while the daemon stays up) |
| **Phase 2 sink behaviour** | DSP/timing preserved — JACK process callback, libsamplerate, src_reset, ringbuffer drain barrier; ALSA xrun avoidance, snd_pcm_wait, 3×buffer silence pad, -3 dB headroom, prepare-on-reuse. Ownership is now a per-module Output Arbiter with per-utterance leases, pause support via optional `PauseController`, and device-loss reopen (ADR-0001, ADR-0006, ADR-0008). Sinks accept mono S16LE and F32LE input (F32LE normalised to S16LE internally; `achieved` remains S16LE). Startup sink prewarm (`[server].sink_prewarm`, default `true`) opens the default engine's resolved sink route asynchronously before `Serve`, at the default engine's advertised mono `default_format` (S16LE or F32LE). v2.3 adds the native in-process `pipewire` sink and config-only sink selection (request pin > per-engine `[[engines.engine]].output_module` > `[defaults].output_module`, optional `"auto"` chain `pipewire -> alsa -> jack2 -> null` with sticky fallback); SSIP `SET OUTPUT_MODULE` stays engine-only. |
| **Sink build tags** | `alsa_real`, `jack_real` unchanged; v2.3 adds `pipewire_real` for the native `pipewire` sink (`libpipewire-0.3.so.0` is dlopened at runtime, no hard `DT_NEEDED`); sinks stay in-process |
| **Queue/dispatch semantics** | Per-triple pending queue is bounded by `[server].queue_size` with lane aging, per-triple preemption and scoped STOP/CANCEL (ADR-0002 and Amendment 1) |
| **`[server].socket` legacy compat-alias** | PRESERVED — when no `[transports.*]` section is loaded, `[server].socket` synthesises an enabled `transports.unix` (Phase-3 admission). Detail in `internal/config/load.go`. |

The screen-reader user keeps the same socket and client workflow; see
`docs/WIRE_DIVERGENCES.md` for the exact wire differences and `SSIP_VERBS.md`
for the supported verb/parameter matrix.

---

## 2. What changes — engine config

The single operator-visible config break: the engine layer moved from a
compile-time registry to subprocess plugins.

### Phase 1/2 (the legacy in-process model)

Engines were Go packages registered into a compile-time registry via
`engine.Register` in each plugin's `init()`. The engine config sat under
`[[include.speech]]` in `voicego.toml` and pointed at the engine package's
own config file. The engine ran inside the voicegod process.

```toml
# Legacy (Phase 1/2)
[[include.speech]]
path = "/etc/voicego/engines/espeak-ng.toml"

[[include.speech]]
path = "/etc/voicego/engines/rhvoice.toml"
```

### Phase-4 v2 (the subprocess-plugin model)

Engines are now standalone binaries (`voicego-engine-<name>`) spawned by
voicegod over `hashicorp/go-plugin`. The engine config lives under
`[engines]` + `[[engines.engine]]` entries in `voicego.toml`; voicegod hands
each plugin the path to its own config file via the
`VOICEGO_PLUGIN_CONFIG` env var at spawn when a config is set (SPEC_V2 §4.6,
D-V2-4). voicegod NEVER parses that file; when `config` is set it checks only
that it is a readable regular file. `config` and `[engines].plugin_dir` are
optional in v2.2.

```toml
# v2 (config/plugin_dir optional; omit them to use discovery + no config)
[engines]
plugin_dir = "/usr/libexec/voicego"          # optional; prepends discovery

[[engines.engine]]
name     = "espeak-ng"
enabled  = true
load     = "eager"
config   = "/etc/voicego/engines/espeak-ng.toml"
validate = "warn"                            # or "strict" (fatal boot on eager failure)

# Core release ships only espeak-ng. The optional out-of-core classic espeak
# plugin is installed per user from its signed v2.7 plugin bundle with
# `voicego plugin install`, which seeds ~/.config/voicego/engines/espeak.toml
# and writes a managed drop-in (~/.config/voicego/engines.d/espeak.toml).
# RHVoice and piper are installed by their legacy bundle installers. Legacy
# installers generate ~/.config/voicego/engines/<name>.toml and append an
# enabled stanza like this to the user voicego.toml:
#
# [[engines.engine]]
# name     = "espeak"      # or "rhvoice" / "piper"
# enabled  = true
# load     = "eager"
# config   = "$HOME/.config/voicego/engines/espeak.toml"
# validate = "strict"
```

### Migration walkthrough (operator-side)

1. **Remove the `[[include.speech]]` entries.** They no longer apply.
   `voicegod` will warn if it sees them in a v2 config.
2. **Optionally add the `[engines]` block** with `plugin_dir` pointing at a
   directory holding `voicego-engine-*` binaries. Without `plugin_dir`,
   discovery searches the per-user `$XDG_DATA_HOME/voicego/plugins` (fallback
   `$HOME/.local/share/voicego/plugins`), `/usr/local/libexec/voicego`, then
   `/usr/libexec/voicego` (FHS packaged default). A build tree can be
   PREPENDED via `plugin_dir = "/path/to/build/tree"` (`D-V2-2`: prepend, not
   replace — a binary in `plugin_dir` shadows a same-named binary in later
   dirs; cross-dir shadowing logs WARN; same-dir duplicate `<name>` is fatal).
   The resolved binary and its parent directory must not be group/world
   writable (`mode & 0o022 == 0`; symlinks resolved). Unconfigured binaries
   are never executed, and engines are trusted native code with no sandbox.
3. **Add one `[[engines.engine]]` per engine** with `name` matching the
   `<name>` suffix in `voicego-engine-<name>` (`[A-Za-z0-9][A-Za-z0-9._-]*`),
   plus `enabled`, `load` (`"eager"` default; `"lazy"` for manual piper
   cold-load setups), optional `config` pointing at the plugin's own TOML
   file, and `validate` (`"warn"` default or `"strict"`). Core installs use
   espeak-ng; optional per-user classic espeak/RHVoice/piper plugins are
   normally configured by their signed plugin-bundle install (`voicego plugin
   install`, managed drop-in plus seeded config) or legacy bundle installers
   under `~/.config/voicego/`.
4. **Move engine-specific keys** out of `voicegod.toml` (where they
   previously sat under the in-process config) into the per-plugin TOML
   files. Each plugin's `<name>.example.toml` (under
   `cmd/voicego-engine-<name>/`) documents that plugin's schema.
5. **Verify `[defaults].engine`** names an enabled `<name>` and run
   `voicegod --lint --config <path>`. The `Validate` cascade checks eager
   engines at boot; lazy engines are checked for binary discovery at boot
   (enabled entries' non-empty `config` paths are checked for readability by
   config validation regardless of policy) and fully validated at first spawn.
   `--lint` forces validation of lazy engines too and reports diagnostics per
   `validate` policy (ERROR vs WARN; exits non-zero only on ERROR).

`[[include.output]]` for sinks is **retained unchanged** — sinks stay
in-process. Operators with an existing `alsa.toml` / `jack2.toml` config
keep them as is.

`[transports.*]`, `[ssip.*]`, `[mtls.*]` are unchanged.

**v2.4 (ADR-0014) config additions.** No existing key changes meaning. The
global `[engines]` section gains `recovery_cooldown` (default `10s`),
`recovery_cooldown_max` (default `5m`) and `recovery_max_attempts` (default
`5`); they must appear before the first `[[engines.engine]]` block. Omitting
them enables recoverable `DEAD`; set `recovery_cooldown = "0s"` to keep the
v2.3 behaviour of terminal `DEAD` after the crash-restart budget. See
`docs/CONFIG.md` `[engines]`. Contract 1.3 is additive: a v2.2/v2.3 plugin at
minor 2 still handshakes and runs — without `default_punctuation` (yielding
`GET PUNCTUATION` = `none` unless the client explicitly `SET`s it) and with
capability bits now enforced (below).

---

## 3. What changes — deployment

The engine layer goes from "in-process Go packages" to "N additional
binaries on disk".

| Item | Phase 1/2/3 monolith | v2 |
|---|---|---|
| Binaries on disk | One `voicegod` | `voicegod` + N `voicego-engine-<name>` (one per enabled engine) |
| `voicegod` ldd | Linked TTS libs (under build tags) | **NO TTS libs** — only the sink CGO (libasound/libjack/libsamplerate) |
| Build-tag mutex `espeak_real` vs `espeak_ng_real` | REQUIRED — both libs in one process → 22 colliding `espeak_*` symbols | **GONE** — each engine is its own process, both plugins coexist |
| Install paths | `voicegod` to `~/.local/bin/` or `/usr/local/bin/` | `voicegod` unchanged, plus the `voicego` control/plugin CLI; the core release engine plugin (`espeak-ng`) goes to `/usr/libexec/voicego/voicego-engine-espeak-ng` (FHS) with metadata `/usr/share/voicego/engines/espeak-ng/plugin.json`, `/usr/local/libexec/voicego/`, or per-user `$XDG_DATA_HOME/voicego/plugins` (fallback `$HOME/.local/share/voicego/plugins`), or `[engines].plugin_dir`; optional out-of-core classic espeak/RHVoice/piper plugins install per user under `$XDG_DATA_HOME/voicego/plugins` with configs under `$XDG_CONFIG_HOME/voicego/engines/` (classic espeak via `voicego plugin install` writes a managed `engines.d/` drop-in too); binary and parent dir must not be group/world writable |
| systemd unit | One `voicegod.service` | Same one `voicegod.service`; it spawns plugin subprocesses as children (no per-engine units). It is now `Type=notify` with readiness/watchdog, optional `voicegod.socket` activation, `RuntimeDirectory`/`StateDirectory`, limits and sandboxing (ADR-0004; `contrib/systemd/README.md`). |
| Plugin runtime dir | — | go-plugin sockets live under `$XDG_RUNTIME_DIR/voicego/plugins` (else `<tempdir>/voicego-<uid>/plugins`), 0700, lock-scoped stale reaping; engine children get `Pdeathsig` + own process group and a sanitized env (systemd activation/notify, `LISTEN_*`, `VOICEGO_ENGINE_*` incl. `VOICEGO_ENGINE_STANDALONE`, `VOICEGO_DAEMONIZED`, host `PLUGIN_*` stripped; HOME/PATH/TMPDIR/locale/XDG/audio preserved; cookie and optional config appended) (ADR-0003, ADR-0007). |

`make verify-ldd` enforces that `voicegod` and the pure-Go `voicego` CLI link
zero TTS libs (core build tags `espeak_ng_real,alsa_real,jack_real,pipewire_real`;
optional plugin tags `espeak_real`, `rhvoice_real` and `piper_real` are
covered by their own bundle linkage checks).

See `docs/DEPLOYMENT.md` for the install + systemd walkthrough.

---

## 4. The four monolithic flaws this dissolves

The Phase-4 in-process build hit four flaws on multi-engine integration
testing; voicegod v2 dissolves each. See `docs/ARCHITECTURE_V2.md` for
the full rationale.

| Flaw | Resolution |
|---|---|
| **#1 Symbol collisions** — classic espeak and espeak-ng both export `espeak_*`; one process binds them all to the first lib on the link line. The Phase 4.2 build-tag mutex (classic OR ng, never both) capped the lineup but did not generalise. | Each engine in its OWN process. The 22 colliding symbols never meet in one address space. Build-tag mutex removed. Proven by `cmd/voicegod/integration_symbol_isolation_test.go` (stub binaries) and the optional classic espeak bundle linkage check. |
| **#2 Configuration conflation (D1)** — `SET OUTPUT_MODULE` drove both the engine and the sink from one value; a name that matched only the engine produced a swallowed 502 + hung client. | D1 preserved + clarified: `OUTPUT_MODULE` selects the **engine plugin**; the sink is chosen separately by configuration (v2.3: enabled per-engine `output_module` override or `[defaults].output_module`, including `"auto"`; D6 single-handle-per-module still holds). SPEC_V2 §5. |
| **#3 Sample-rate heterogeneity** — the in-process sink cache pinned one PCM format per sink; engines at different rates (espeak-ng 22050, rhvoice 24000, piper per-voice) clashed; the Variant-C patch stopped at ALSA in the monolith. | Variant C is natural in v2: every `AudioChunk` carries its `sample_rate / channels / format`; the in-process sink resamples per-stream. Proven by `cmd/voicegod/integration_*_test.go` and the core linkage check. |
| **#4 No crash isolation** — any CGO segfault in any engine took down voicegod and the screen-reader user went silent. On an a11y stack this is a *safety* problem. | Plugin process death is detected by go-plugin; the supervisor restarts with backoff (1/2/4/8/16 s, max 5), then marks DEAD. Other engines keep serving. A SPEAK to a DEAD engine is a post-admission failure: `703 CANCELED` on text sessions, id-carrying `503 ERR ENGINE_DEAD` on binary framing (D-V2-5). Since v2.4 `DEAD` is recoverable quarantine: bounded exponential probes may return the engine to READY without a daemon restart, and only terminal give-up (or `recovery_cooldown = "0s"`) withholds watchdog keepalives. Proven by the 4.12 crash-injection integration suite (`cmd/voicegod/integration_crash_test.go`). |

The architectural proofs landed across 4.7–4.12. Each integration test
file under `cmd/voicegod/integration_*_test.go` is a regression test for
one of these flaws.

---

## 5. Behavioural changes visible to operators

On the SSIP wire, stock libspeechd clients stay protocol-compatible, with
these operator-visible differences:

- A per-engine crash degrades to "that engine unavailable" instead of taking
  down the server (SPEC_V2 §6). A SPEAK routed to a dead engine is a
  post-admission failure: binary framing gets the id-carrying `503-<id>` /
  `503 ERR ENGINE_DEAD` (see SPEC_V2 §1.6), while text sessions get the
  terminal `703 CANCELED` event so stock libspeechd clients stay in sync.
  Since v2.4 a dead engine is quarantined and probed in the background
  (`recovery_cooldown`/`recovery_cooldown_max`/`recovery_max_attempts`;
  `503`/`703` fast-fail while probing, public state stays `DEAD`), and may
  return to READY on its own; `recovery_cooldown = "0s"` restores the v2.3
  terminal `DEAD` for hard crashes. Since ADR-0022 engine state (including
  terminal `DEAD`/`EXCLUDED`) never withholds watchdog keepalives: systemd
  supervises server accept-loop liveness + `Supervisor.Alive()` while engine
  faults are retried in-process.
- v2.4 plugin contract 1.3 (`docs/PLUGIN_CONTRACT.md`): capability bits are
  now enforced by the host rather than advisory. A plugin advertising
  `supports_cancel=false` no longer receives `Cancel` RPCs (stream-context
  cancellation is the sole stop); `supports_ssml=false` receives stripped
  plain text (`pkg/api/ssml.Strip`, `ssml=false`); `supports_spelling=false`
  never sees `spelling=true`; unadvertised index marks/progress events are
  dropped; `reentrant_synthesis=true` is logged and still serialised per
  engine. Existing plugins built against SDK 1.2.0 keep working; a plugin
  that relied on receiving `Cancel` while advertising `false` should either
  honour `ctx` cancellation promptly (required anyway) or advertise `true`.
- v2.4 SSIP details: `GET PUNCTUATION` falls back to the engine's configured
  default (`EngineInfo.default_punctuation`, contract MINOR 3) when the client
  has not issued an explicit `SET PUNCTUATION`, else `none`; `SPEAK` with
  invalid UTF-8 is rejected synchronously (`501 ERR INVALID ENCODING`,
  legacy `412`) and the session survives without `225`/events.
- Reply codes follow the upstream canonical profile by default; the legacy
  voicego 4xx family is available via `[ssip] reply_code_profile = "legacy"`
  for one release (`docs/WIRE_DIVERGENCES.md` §1).
- Notifications default **off**; clients subscribe with
  `SET self NOTIFICATION <event> on` (stock Python/libspeechd clients do this
  in their handshake). `STOP` cancels only the active request; `CANCEL` also
  drains queued requests. Behavioural `PAUSE`/`RESUME` is implemented in v2.2
  (`211`/`212`, notification-gated `704`/`705`, shared scopes, STOP/CANCEL
  clear the pause gate; a paused active utterance holds the output-module
  lease until resume/stop/cancel/preemption/device loss/shutdown). `BLOCK`
  grouping, `332` in-block gating and group-aware equal-priority
  `TEXT`/`NOTIFICATION` preemption landed in v2.8.5 (ADR-0009 §7; session
  default priority `MESSAGE`), and `HISTORY`
  is minimal (`HISTORY GET CLIENT_ID` only). Engine plugins use protocol
  MAJOR 1 with mono S16LE/F32LE PCM; F32LE is accepted end-to-end
  and normalised to S16LE inside the sink adapters (MINOR 2 under v2.2/v2.3,
  MINOR 3 since v2.4; effective minor is `min(host, plugin)`). See
  `docs/WIRE_DIVERGENCES.md` §3 and §7.2, and `docs/PLUGIN_CONTRACT.md`.
- On shutdown/restart, existing connections and in-flight speech are not
  migrated (ADR-0005); socket activation keeps the listening socket up across
  a service restart so clients reconnect cleanly. The unit is `Type=notify`
  and needs an `sd_notify`-capable `voicegod` build.
- `-shutdown-grace` drives bounded shutdown phases; the session-drain phase
  gets 20% of the grace (1 s at the default 5 s), so an active utterance may
  finish only within that window before its session is cancelled; `<= 0`
  forces immediate cancellation and process-group kills on normal shutdown
  (startup-error cleanup after supervisor boot falls back to a fresh 5 s
  bounded context; see `docs/CONFIG.md` "Shutdown grace and phases").

---

## 6. Cross-references

| Topic | File |
|---|---|
| Architecture rationale | `docs/ARCHITECTURE_V2.md` |
| Wire + lifecycle spec | `docs/SPEC_V2.md` |
| Operator config schema | `docs/CONFIG.md` |
| Control/plugin CLI reference | `docs/CLI.md` |
| Plugin distribution, trust and bundles | `docs/PLUGIN_DISTRIBUTION.md` |
| Control CLI and plugin distribution ADR | `docs/adr/0017-voicego-ctl-and-plugin-distribution.md` |
| Language-scoped voice uniqueness ADR | `docs/adr/0018-language-scoped-voice-name-uniqueness.md` |
| Deployment guide | `docs/DEPLOYMENT.md` |
| Engine reference (per-engine view) | `docs/ENGINES.md` |
| Engine plugin contract | `docs/PLUGIN_CONTRACT.md` |
| Engine plugin developer guide | `docs/PLUGIN_DEV.md` |
| Wire divergences | `docs/WIRE_DIVERGENCES.md` |
| Sample config | `configs/voicego.toml.example` |
| systemd unit | `contrib/systemd/voicegod.service` |
