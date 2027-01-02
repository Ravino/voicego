# voicego CLI Reference (v2.8)

Operator reference for the `voicego` command introduced in v2.7 and extended
in v2.8 with default recommended plugin assets, asset selectors and apt-style
catalog views. The CLI is built with `CGO_ENABLED=0` and links no TTS or audio
library. It manages configuration files, queries the daemon read-only over
SSIP, speaks text through the running daemon (`voicego say`), requests
verified reloads by `SIGHUP`, and installs signed engine plugins via the
plugin manager described in [`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md).

`voicegod` runs the server, `voicego` manages it, and `voicego-plugin` authors
and checks engine binaries. See [`CONFIG.md`](CONFIG.md) for the configuration
model and [`DEPLOYMENT.md`](DEPLOYMENT.md) for service setup.

---

## 1. Synopsis and global options

```text
voicego [global-options] <command> [args]

Commands:
  say [options] [text...]  Speak text through the running daemon
  ctl <command>       Control configuration, status and the running daemon
  plugin <command>    Install and manage engine plugins
  completion <shell>  Print shell completion script (bash, zsh or fish)
  version             Print version
  help                Show this help
```

`voicego help ctl` is equivalent to `voicego ctl --help`.

Global options accepted before or after the subcommand where supported:

| Option | Meaning |
|---|---|
| `--json` | JSON output for commands that support it. Encoded without HTML escaping and with two-space indentation. |
| `--quiet` | Suppress non-essential output (including console prompts). |
| `--color=MODE` | `auto`, `always`, or `never`. `auto` colors only a TTY. |
| `--no-color` | Same as `--color=never`. |
| `--config PATH` | Root config file path. Also accepted per command. |
| `-h`, `--help` | Show command help. |

`version [--json]` prints `voicego <version>` or `{"version":"<version>"}`.

### Exit codes

The CLI uses one exit-code vocabulary across `ctl` and `plugin`:

| Code | Constant | Meaning |
|---|---|---|
| `0` | `ExitOK` | Success. |
| `1` | `ExitOperational` | Operational or I/O error. |
| `2` | `ExitUsage` | Usage error or policy refusal (bad flag, root refusal, missing explicit config, malformed selector). |
| `3` | `ExitValidation` | Configuration, archive, manifest, or signature validation failure. |
| `4` | `ExitRuntime` | Runtime/precondition failure (daemon unavailable when required, conformance or requirement preflight failure, reload timeout). |
| `5` | `ExitConflict` | State conflict (mutation lock busy, daemon config mismatch, externally modified managed file). |

Errors are printed as `error: ...` on stderr, with structured diagnostics and
paths where available. `--json` errors include the same structured fields and
a nonzero exit code. A busy mutation lock is exit 5; a reload rejected by
validation is exit 3. A default-catalog request with no embedded or explicit
trust key is a policy refusal (exit 2); invalid signatures and catalog
validation failures are exit 3.

### Shell completion

`voicego completion bash|zsh|fish` prints the embedded completion script to
stdout with no banner or diagnostics (exit 2 on an unknown shell or bad
arguments). Load it for the current shell:

```sh
source <(voicego completion bash)       # bash
source <(voicego completion zsh)        # zsh
voicego completion fish | source       # fish
```

To install persistently, write the script to a completion directory and
source it from the shell startup file:

```sh
# bash: ~/.local/share/bash-completion/completions/voicego
voicego completion bash > ~/.local/share/bash-completion/completions/voicego
# zsh: ~/.zfunc/_voicego (with ~/.zfunc on fpath and compinit loaded)
voicego completion zsh > ~/.zfunc/_voicego
# fish: ~/.config/fish/completions/voicego.fish
voicego completion fish > ~/.config/fish/completions/voicego.fish
```

Completion is local and read-only: it suggests static grammar plus dynamic
selectors, engines, voices, endpoints and installed plugin names from the
resolved config, drop-ins and plugin ledger. It never contacts the daemon,
network, or runs external engine commands. Dynamic suggestions follow the
same config resolution as `ctl` (explicit `--config`/`VOICEGO_CONFIG`,
runtime, user, system); when config cannot be read, static grammar still
completes. File arguments fall back to shell filename completion. The hidden
`__complete` subcommand is an internal protocol used only by the scripts.

### Config target resolution (`ctl`)

`voicego ctl` chooses the root config file in this order:

1. Explicit `--config PATH` (per command or global) or `VOICEGO_CONFIG`.
2. The readable `config_path` recorded in verified or present
   `runtime.json` (file-level only; the daemon need not be verified for this
   fallback).
3. The readable user config `$XDG_CONFIG_HOME/voicego/voicego.toml`.
4. The readable system config `/etc/voicego/voicego.toml`.
5. Otherwise exit 2: `no config found; create <path> ... or pass --config PATH`.

An explicitly named config must be a readable regular file, else exit 2.
When running as root (`EUID 0`), `ctl` refuses without an explicit `--config`
or `VOICEGO_CONFIG`: `refusing to run as root without an explicit --config
path`.

`voicego plugin` resolves its root config as explicit `--config`/
`VOICEGO_CONFIG`, readable user config, readable system config, otherwise the
user path; mutations require a readable root. Plugin commands always refuse
to run as root.

`voicego ctl` never writes through SSIP and never sends signals by process
name. It edits TOML files through the transactional editor, reads the daemon
through a read-only SSIP connection on the configured UNIX socket (or the
running daemon's socket when the config path matches), and delivers reloads
only to a verified daemon process (see §6).

---

## 2. Selectors

Commands that read or edit configuration accept dotted selectors:

```text
server.max_clients
defaults.engine
defaults.params.rate
engine.espeak.enabled
engine.espeak.config
endpoint.alsa.path
```

Bare segments match `[A-Za-z0-9_-]+`; quote segments that need dots or special
characters (`engine."my.engine".enabled`). Quoted segments are decoded with
the TOML key decoder. Empty or trailing segments are validation errors.

- `ctl get`, `ctl set`, `ctl unset`, and `ctl edit` use root-config selectors:
  `server.*`, `ssip.*`, `mtls.*`, `transports.*`, `defaults.*`,
  `engine.<name>.<key>`, `include.*`, and `include.output.*` as applicable.
- `ctl endpoint set/show` uses `endpoint.<id>.<key>`; a leading `endpoint.` is
  optional on `endpoint set`.
- Read-only live data uses `runtime.*`, `live.*`, `voices.*`, and `status.*`;
  these are rejected by mutating commands.
- `ctl edit` rejects endpoint selectors (`endpoint.*` is managed through
  `ctl endpoint`) and read-only selectors.

---

## 3. `voicego ctl` commands

```text
Usage: voicego ctl [console|command] [options]
```

With no command, `voicego ctl` prints usage and exits 2.

### 3.1 `ctl console`

Starts the interactive draft/edit console on a terminal. Non-TTY invocation
is refused with a usage error. Banner:

```text
voicego ctl console (type 'help' for commands, 'quit' to exit)
voicego> 
```

Console commands mirror the non-interactive verbs: `show`, `get`, `set`,
`unset`, `diff`, `validate`, `save`, `discard`, `edit`, `engine`, `endpoint`,
`voices`, `live`, `status`, `reload`, `backups`, `revert`, `help`/`?`, and
`quit`/`exit`. `set`, `unset`, and engine/endpoint edits modify an in-memory
draft; `save [--deep] [--reload [--wait D]]` validates and writes the draft,
and `discard` drops it. `edit <selector>` opens `VISUAL`/`EDITOR` against a
temporary copy and updates the draft (refuses clipboard/GUI helpers). `show`,
`diff`, and `validate` inspect the draft. Unsaved changes prompt for
confirmation on `quit` or a console EOF; the default is No. Ctrl-C twice in a
row exits, discarding the draft with a notice; the first Ctrl-C prints a hint.
Non-interactive `save` without `--reload` does not signal the daemon. On a TTY
with a verified matching daemon, `save` offers a reload prompt with default
No.

### 3.2 `ctl show [section|all|--live] [--json]`

Shows the merged effective configuration with provenance, merged with runtime
and optional live values. Sections:

`all` (default), `server`, `ssip`, `mtls`, `transports`, `defaults`, `engines`,
`endpoints`, `include`, `runtime`, `live`, `voices`, `status`.

`--live` is equivalent to section `live` and uses a strict live SSIP query
(exit 4 if unavailable). Sections `live` and `voices` always require live
SSIP. Other sections include live values when a verified daemon is reachable
and note the reason when it is not. `show` accepts `--section NAME` as an
alternative to the positional section; specifying both is a usage error.

### 3.3 `ctl get <selector> [--json]`

Prints one effective value and its source file (and selector). Without
`--json`, output is `selector = value` with string quoting where needed.
Invalid selectors or unknown values are validation errors.

### 3.4 `ctl set <selector> <value> ...` and `ctl unset <selector> ...`

```text
voicego ctl set <selector> <value> [--deep] [--reload [--wait D]] [--dry-run]
voicego ctl unset <selector> [--deep] [--reload [--wait D]] [--dry-run]
```

Edits the owning config file using a span-preserving TOML editor (comments and
layout outside the edited value are preserved), takes the shared mutation lock
(a busy lock exits 5), validates before and after the edit, records a backup
under `$XDG_STATE_HOME/voicego/backups/ctl/<id>` (retention 20), and writes a
`ctl-journal.json` transaction journal. A failed edit leaves the previous
file intact.

- `--dry-run` prints the planned change without writing.
- `--deep` runs the deep validation path (including cross-file/engine checks);
  the default fast path checks schema and value validity.
- `--reload` requests a verified daemon reload after the write (see §6);
  `--wait D` requires `--reload` and sets the wait budget (default `10s`).
  Without `--reload`, the change is saved only; use `ctl reload` or a later
  `save --reload`.
- `--json` emits the mutation result including `config_path`,
  `config_source`, `command`, changed `files`, `backups`, diagnostics, and
  reload outcome when requested.

Shell values are parsed as TOML where possible (numbers, booleans, arrays,
tables), with fallback to a string; use quoting for literal strings.

### 3.5 `ctl validate [--deep] [--json]`

Loads the root config and all drop-ins/output files and reports diagnostics.
The fast path checks structure and values; `--deep` performs the full lint
cascade (engine config files, schema, requirement/engine checks). Planning and
validation use the same loader and overlay as `apply` and daemon load, so
malformed or unsafe drop-ins (symlink, non-regular, group/world-writable, or
oversized) fail with exit 3 instead of being skipped. Exit 0 when valid, 3
when validation errors are found. `--json` emits the diagnostics.

### 3.6 `ctl diff [--json]`

Compares the persisted effective config with the verified running daemon's
config digest/generation and reports pending changes. If the daemon is not
verified or stale, the diff explains that state. When files differ, it prints:

```text
config files differ from running daemon (`voicego ctl reload` to apply; restart-required keys may remain)
```

### 3.7 `ctl edit <selector> [--yes]`

Opens the config file that owns a selector in `$VISUAL` or `$EDITOR` (terminal
editors only; clipboard/GUI helpers are refused). The file must exist and be
readable. After the editor exits, the file is revalidated and installed with a
backup/transaction. In non-interactive use, `--yes` is required to apply
changes; without it, the command refuses with a usage error after showing the
diff. No change returns `no changes`.

### 3.8 `ctl engine ...`

```text
voicego ctl engine list [--json]
voicego ctl engine add <name> [--load eager|lazy] [--validate strict|warn] [--config PATH] [--output-module MOD] [--enabled]
voicego ctl engine enable <name> [--yes]
voicego ctl engine disable <name> [--yes]
voicego ctl engine remove <name> [--yes]
```

`engine list` shows the merged engine set with sources (root or drop-in),
configuration paths, and live engine state when available. `engine add` writes
a root-config stanza. Adding a name already present as a root stanza is a
conflict; adding over a drop-in is allowed and warns that the root stanza
shadows the drop-in.

`enable`/`disable`/`remove` require a root stanza. If the engine exists only
in a managed plugin drop-in, the command exits 5 with hints to add a root
stanza or remove the plugin instead. `remove` prompts on a TTY (default No)
unless `--yes`; non-interactive use proceeds without prompting.

### 3.9 `ctl endpoint ...`

```text
voicego ctl endpoint list [--json]
voicego ctl endpoint show <id> [--json]
voicego ctl endpoint set <selector> <value> [--deep] [--reload [--wait D]] [--dry-run]
voicego ctl endpoint add <id> --kind K --path F [--force] [--yes]
voicego ctl endpoint remove <id> [--delete-file] [--force-default NEW] [--yes]
```

Output endpoints are declared by `[[include.output]]` files under the config
directory; the CLI edits those files. `endpoint add` requires `--kind` and
`--path` and refuses an existing id unless `--force`. `endpoint remove`
refuses to remove the default endpoint unless `--force-default NEW` names a
replacement, prompts on a TTY unless `--yes` (non-interactive use proceeds without prompting), and deletes the endpoint file
with `--delete-file`. Endpoint changes are restart-required (§4).

### 3.10 Live queries and status

```text
voicego ctl voices [engine] [--json]
voicego ctl status [--require-live] [--json]
```

`voices` queries a live daemon read-only over SSIP and lists voices (all
engines or one engine). Unavailable live SSIP is a runtime error (exit 4).
`status` combines persisted files, verified runtime state, and live SSIP:

- `files`: path, source, validity, digest, diagnostics, engines, endpoints,
  defaults.
- `runtime`: path and state `verified`, `stale`, `absent`, or `unavailable`,
  with pid, exe, uptime, generation, config path/digest, socket, engines, and
  `last_reload` when available.
- `live`: socket, availability, reason, snapshot.
- `pending_changes` plus `pending_note` when files differ from the daemon;
  `config_mismatch`/`mismatch_note` when the daemon uses another config path;
  `previous_config_note` (`daemon still running previous config`) when files
  fail validation while a verified daemon is still running.

`--require-live` turns an unavailable live query into exit 4.

### 3.11 `ctl backups` and `ctl revert`

```text
voicego ctl backups [--json]
voicego ctl revert [<id>] [--force] [--dry-run] [--yes]
```

Backups are stored under `$XDG_STATE_HOME/voicego/backups/ctl/<id>` and record
the config files replaced by ctl edits. `revert` restores the newest backup or
the named `<id>`. On a TTY it prompts (default No) unless `--yes`;
non-interactive invocations proceed without a prompt, and `--dry-run` skips
confirmation and prints files that would change; a backup that no longer matches or
conflicts with current files refuses unless `--force`.

---

## 4. Configuration reload semantics

The three-layer model is:

1. TOML files (`voicego.toml`, `engines.d/*.toml`, `engines/<name>.toml`,
   output endpoint files) are the desired configuration.
2. Read-only SSIP over the UNIX socket reports live engines and voices.
3. `runtime.json` (written by `voicegod` at
   `$XDG_RUNTIME_DIR/voicego/runtime.json`, falling back to
   `$XDG_STATE_HOME/voicego/run/runtime.json`) identifies the process and its
   last reload attempt.

There is no filesystem watcher. Changes take effect through an explicit reload
request.

### 4.1 Reload classes

Live-reloadable (`SIGHUP` / `ctl reload`):

- `[engines]`: `plugin_dir`, recovery keys, the set and fields of root and
  drop-in engine stanzas, engine binary identity, engine config path and
  content.
- `[defaults]`: engine, language, voice, output module, and params.
- Per-engine `output_module` overrides to already-loaded output endpoints.
- A committed reload re-probes `auto` sink candidates from the fixed order and
  resets sticky auto selections for the next request (active utterances stay on
  their current sink).

Restart-required (reported as `restart_required`/`restart_required_files`;
the running snapshot keeps its active values until a restart):

- All `[server]` settings, `[transports.unix]`, `[transports.tcp]`,
  `[ssip.limits]`, `[mtls]` structure (server certificate/key and revoked-set
  contents still reload through the mTLS path on `SIGHUP`; CA pool changes
  require a restart), the `[[include.output]]` endpoint
  set, and output endpoint files.

A reload whose only changes are restart-required is accepted and reports
`restart_required`/`restart_required_files`; those settings stay on the active
snapshot until a restart. If a reloadable change depends on a restart-required
change (for example `defaults.output_module` names an endpoint added in the
same edit), effective-config validation rejects the reload with a precise
error and reports `restart_required`/`restart_required_files`; the running
configuration is left untouched.

### 4.2 What the daemon does on reload

On `SIGHUP`, `voicegod` runs the mTLS certificate/key/revoked-set reload first
and independently (`ReloadWithResult`, recorded as
`last_reload.mtls.outcome`: `unchanged`, `reloaded`, `failed`, `disabled`, or
`skipped`, even when mTLS is disabled) and notifies a serialized reload
worker; repeated signals coalesce. The worker progresses through
`Idle → Validating → Preparing → Committing → Idle` using the recorded
`config_path`. It loads a candidate tree, combines non-reloadable current
sections with reloadable candidate sections, validates, and rejects a
candidate with zero listed engines.

Engine fingerprints cover the resolved binary identity (path, device, inode,
size, mtime), config path, config content SHA-256, `load`, and `validate`.
New or replaced eager engines are prepared before commit in isolated
per-instance directories with staged config bytes, handshake name check, and
catalog validation; strict validation failure rejects the reload and `warn`
excludes that engine. Lazy engines are registered unspawned. Commit swaps an
immutable snapshot atomically; old engine processes retire asynchronously
after a grace period (5 s). Existing sessions keep negotiated fields; a
session pinned to a disappeared engine falls back to the new default engine,
and in-flight requests finish or cancel. A committed reload also re-probes
`auto` output candidates (only loaded endpoints; per-probe timeout 500 ms) and
resets sticky auto selections for the next route resolution.

Every attempt increments `generation` and writes `last_reload` to
`runtime.json` with outcome `accepted`, `accepted_with_warnings`, or
`rejected`, changed tokens, errors/warnings with paths, restart-required
keys/files, and mTLS reload status (`unchanged`, `reloaded`, `failed`,
`disabled`, `skipped`). A rejected reload leaves the running daemon on its
previous snapshot and still records the rejection.

### 4.3 `ctl reload`

```text
voicego ctl reload [--config PATH] [--wait D] [--no-wait] [--json]
```

`ctl reload` verifies `runtime.json` before signaling: the file is opened
without following symlinks, must be a regular file not group/world-writable
and owned by the effective UID; `/proc/<pid>/exe`, `/proc/<pid>/stat` start
time, boot id, and `/proc/<pid>` owner are checked; the resolved target config
path must equal the runtime file's `config_path`; self-signal is refused. It
then sends `SIGHUP` once directly with `syscall.Kill` (never `systemctl`,
`pkill`, or `killall`).

- If the daemon is stale or absent, it prints `voicegod is not running (or
  runtime state is unavailable)` and sends nothing (exit 4).
- Identity failures exit 4. A running daemon on a different config path exits
  5: `running daemon (pid N) uses config X, not Y; refusing to signal`.
- With `--wait D` (default `10s`), it polls `runtime.json` for the next
  outcome beyond the baseline generation/digest. `accepted`,
  `accepted_with_warnings`, or `requested` exit 0; `rejected` or unknown
  outcome exits 3; timeout exits 4.
- `--no-wait` requests the reload and returns immediately (`requested`,
  exit 0). `--wait` and `--no-wait` are mutually exclusive.
- `--json` emits `reload_result` fields: `runtime_path`, `pid`, `exe`,
  `baseline_generation`, `baseline_digest`, `config_path`, `requested_at`,
  `waited`, `outcome`, and the reload `record`.

Plain output prints `reload <outcome> (pid N, generation G)` with changed
tokens, diagnostics, restart-required keys/files, and mTLS status, or
`reload requested; check 'voicego ctl status'` with `--no-wait`.

The shipped `contrib/systemd/voicegod.service` sets
`ExecReload=/bin/kill -HUP $MAINPID`, so `systemctl --user reload
voicegod.service` sends the same signal. If an installed unit lacks
`ExecReload` (older unit file), reinstall the shipped unit or use
`voicego ctl reload` (verified delivery) or send `SIGHUP` manually to the
unit's main process; a plain `systemctl reload voicegod` fails without it.

---

## 5. `voicego plugin` commands

```text
Usage: voicego plugin <command> [args] [global-options]
```

See [`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) for the catalog,
manifest, trust, archive, filesystem, ledger, and recovery details. Common
options:

`--index URL|PATH`, `--trust-key FILE`, `--allow-unsigned`, `--variant NAME`,
`--asset ID` (repeatable), `--all-assets`, `--no-assets`, `--asset-kind K`,
`--recommended`, `--language LANG`, `--voice NAME`, `--install-option k=v`
(repeatable), `--refresh-assets` (update only), `--offline`, `--no-check`,
`--dry-run`, `--check`, `--version V`, `--no-reload`, `--wait DURATION`
(default `10s`), `--no-wait`, `--purge`, `--force`, `--yes`, `--json`,
`--quiet`, `--color=MODE`, `--config PATH`, `-h, --help`.

`plugin search` and `plugin list` also accept filters `--kind K`,
`--language LANG`, `--voice NAME`, `--compatible`, `--assets` and
`--query TEXT`; `plugin asset list` accepts `--kind`, `--installed`,
`--compatible`, `--recommended`, `--language`, `--voice`, `--query` and
`--offline`. Catalog and asset artifacts come from the fixed `plugin-catalog`
GitHub Release with a detached Ed25519 signature and SHA-256; the schema-1
`plugin-index.json(.sig)` and legacy schema-1 bundle/sidecar assets are frozen
for 2.7.x clients and are never read or rewritten by the 2.8 CLI. The schema-2 `plugin-index-v2.json(.sig)` is
published on the `plugin-catalog` release (2027-01-02, publish run 53270147969;
`plugin-index-v2.json` SHA-256
`522cf35b99461499d0c569ae7300406d8674655fec491737137e031d54cf37f7`)
alongside the frozen schema-1 assets; it includes `arm64` artifacts, external
Newfon 0.6.0, external Kadet 1.0.0 with `kadet-voice-egor` 1.0.0, external
Tremola 1.0.2 with `tremola-voice-full` 1.0.2, the
`espeak` 1.1.0 / `espeak-ng` 1.0.2 / `rhvoice` 1.1.0 / `piper` 1.2.0 /
`piper-streaming` 1.1.0 bundles (the streaming voice packs are hosted on the
engine `voicepacks-v1` release) and `min_voicego: 2.8.1` gating on Newfon,
Kadet, Tremola, eSpeak NG and Lumen (2.8.0 hosts must upgrade core before
installing or updating them). For
testing, use a locally built `--index PATH` with explicit trust.

The old `voicego plugin model` commands and the `--model`, `--all-models` and
`--no-models` flags are removed with no backward compatibility; plugin data
assets (piper models, RHVoice language/voice data, classic eSpeak data, eSpeak
NG data, optional Newfon Rulex data) are
managed by `voicego plugin asset` (or by asset selection during `plugin
install`/`update`/`remove --purge`). `voicego plugin ext` is reserved for a
future extension-command contract and is not implemented.

Environment: `VOICEGO_PLUGIN_TRUST_KEYS`, `VOICEGO_PLUGIN_INDEX_KEY`,
`VOICEGO_PLUGIN_INDEX`. Source builds embed an empty trust-key placeholder
(`EmbeddedKeyID`/`EmbeddedPublicKeyB64`); release builds may embed the project
Ed25519 public key at build time with `-ldflags -X` (see
[`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) §2; public key only). Unless
a project public key is embedded, the default catalog fails with exit 2 and
requires `--trust-key FILE`, a trust-key environment variable, or
`--allow-unsigned` (local tests only). Embedded project keys are never used
for custom catalog sources.

### 5.1 Plugin asset commands

Assets are install-time payloads declared by a schema-2 plugin manifest and
catalog: piper VITS models (`ru_RU-irina-medium`, `en_US-amy-low`, plus the
2.8-line `en_US-lessac-medium`, `ru_RU-dmitri-medium` and
`de_DE-thorsten-medium`, `recommended: false`), RHVoice
Russian language data plus 23 voices (`rhvoice-lang-ru`,
`rhvoice-voice-<slug>`), classic eSpeak data (`espeak-data`), eSpeak NG data
(`espeak-ng-data`, recommended), optional Newfon Rulex data
(`newfon-rulex-data`, not recommended; seeds `data_path`), and Kadet Egor voice
data (`kadet-voice-egor`, recommended), and Tremola full voice data
(`tremola-voice-full`, recommended). They are
separate from runtime configuration: asset commands manage only asset trees,
the per-engine asset ledger, and one-time config seeds for absent, blank or
placeholder values (binding-root replacement of blank/placeholder values is
limited to data/voice-data requirement keys; a present `models_path` keeps its
template value, and unresolved `~` binding roots are skipped). They never
edit existing runtime settings; use `voicego ctl` or SSIP for those. The
default catalog base requires voicego 2.8.0 for schema-2 metadata
(`min_voicego`); the 2.8-line refresh gates `newfon` 0.5.0/0.6.0, `espeak-ng` 1.0.0 and the
catalog data assets on `min_voicego: 2.8.1`. A schema-1 catalog fixture may
still be used locally for legacy tests.

| Command | Usage and behavior |
|---|---|
| `asset list [engine]` | `voicego plugin asset list [engine] [--kind K] [--installed] [--compatible] [--recommended] [--language LANG] [--voice NAME] [--query TEXT] [--offline] [--index URL\|PATH] [--trust-key FILE] [--allow-unsigned] [--json]`. With no engine lists all catalog assets; otherwise that engine. Prints the probed `Host:` and apt-style asset rows: id and display name, kind/version/state/recommended/size, description, engine, language, voice, plugin version, destination, install path, runtime key, license, source, requires, host requirements, compatibility/unmet, install options, chosen and rejected artifacts, cache state and warnings. States: `available`, `cached`, `staged`, `installed`, `modified`, `missing`, `unmanaged`, `conflict`, `rolled_back`. |
| `asset install [engine]` | `voicego plugin asset install [engine] <id...\|--all\|--kind K\|--kind K --all-of-kind\|--recommended\|--language LANG\|--voice NAME> [--install-option k=v]... [--dry-run] [--yes] [--offline] [--json]`. The engine is optional only for unambiguous explicit ids; selectors require the engine. Downloads verified artifacts selected for this host (deterministic oldest compatible; incompatible selections fail before download with `unmet` reasons), extracts safely, validates the kind's layout, records the ledger (artifact/layout pin) and marker, and applies seeds to absent, blank or placeholder config values through configedit (binding-root seeds replace blank/placeholder values only for data/voice-data requirement keys; a present model path such as `models_path` stays untouched as `key_present`, and unresolved `~` roots are `path_unresolved`). Preflights requirements with installed catalog providers. Refuses unmanaged destinations; modified installs need `--force`. Selector conflicts: explicit ids cannot combine with `--all`, `--kind`, `--language`, `--voice` or `--recommended`; `--all` cannot combine with `--kind`/`--all-of-kind`; `--all-of-kind` requires `--kind`; `--recommended` cannot combine with `--all`/`--all-of-kind`. A TTY selector selection previews the plan and confirms `Install the selected assets?` with default No (`[y/N]`; decline prints `aborted`, exit 1); non-interactive selector selection without explicit ids or `--yes` exits 2. Explicit ids do not prompt. RHVoice voice assets require `rhvoice-lang-ru`; `--install-option initial_default=true` (default for RHVoice voices and piper models) seeds `default_voice`/`default_language` only when those keys are absent or replaceable; skipped seeds are reported. Asset install never edits existing runtime config. |
| `asset update <engine>` | `voicego plugin asset update <engine> [id...] [--all] [--check] [--dry-run] [--yes] [--offline] [--json]`. Updates installed assets to the catalog's asset version; never reapplies seeds or touches runtime config. Modified assets need `--force`; assets removed from the catalog stay installed with a warning. |
| `asset remove <engine>` | `voicego plugin asset remove <engine> <id...> [--cascade] [--force] [--dry-run] [--yes] [--offline] [--json]`. Removes managed asset trees and ledger entries; `--cascade` removes dependents. Refuses unmanaged trees and warns/conflicts unless `--force` if a seeded runtime value still points into the removed tree or the asset is the last healthy catalog provider for a requirement with no usable fallback; runtime config is never changed. |
| `asset verify <engine>` | `voicego plugin asset verify <engine> [id...] [--json]`. Verifies ledger ownership, marker, tree digest, file count/size, config binding, and the recorded artifact/layout pin against the installed manifest; exits nonzero (conflict) on failure, including a layout or binding mismatch. |

| Command | Usage and behavior |
|---|---|
| `search [query]` | `voicego plugin search [query] [--kind K] [--language LANG] [--voice NAME] [--compatible] [--assets] [--query TEXT] [--offline] [--index URL\|PATH] [--trust-key FILE] [--allow-unsigned] [--json]`. Searches the verified catalog; `--query` is an alternative to the positional query (differing values are a usage error). Query matches plugin names, descriptions, tags and asset/voice names, descriptions and languages; `--kind` (asset kind, comma-separated allowed), `--language` and `--voice` keep plugins with matching assets; `--compatible` keeps host-compatible plugins and assets. Human output shows description, voices/assets counts, license/provenance, size, host requirements and compatibility; `--assets` expands asset rows. JSON entries include `installed`, `managed`, `status`, `installed_version` and additive asset/host fields. |
| `list` | `voicego plugin list [--installed] [--available] [--offline] [--query TEXT] [--kind K] [--language LANG] [--voice NAME] [--compatible] [--assets] [--json]`. Lists installed and/or available catalog plugins with the shared installed state and the same filters, apt-style metadata and `--assets` detail as search. |
| `info <name>` | `voicego plugin info <name> [--offline] [--json]`. Shows engine, installed/available state, declared/catalog voices, config, description, license and provenance, size, host profile and requirements, compatibility/unmet, rejected artifacts and, for schema-2 plugins, catalog/managed assets with state, destination, binding, size and chosen artifact. JSON keeps legacy keys and adds `host_requirements`, `license*`, `source_*`, `build_recipe`, `size`, `compatible`, `unmet`, `rejected`, `asset_count` and per-version/per-asset fields. |
| `install` | `voicego plugin install <name>[@version] [--file PATH] [--index URL\|PATH] [--trust-key FILE] [--allow-unsigned] [--variant NAME] [--asset ID]... [--all-assets] [--asset-kind K] [--recommended] [--language LANG] [--voice NAME] [--install-option k=v]... [--no-assets] [--offline] [--no-check] [--no-reload] [--wait D] [--dry-run] [--yes] [--force] [--json]`. Installs the engine bundle from the catalog or a local signed bundle (`--file`, not combined with a name). Verifies signatures, archive safety, hashes/sizes/modes, host requirements (selecting the oldest compatible artifact and failing before download with unmet reasons when incompatible; catalog assets satisfy `catalog`-provided requirements), config schema/template, language-aware conformance (`ru*` catalogs use Cyrillic probes; unless `--no-check`), writes the managed drop-in and seeds absent, blank or placeholder config values (binding-root seeds replace blank/placeholder values only for data/voice-data requirement keys; present model paths stay as `key_present`; unresolved `~` roots are `path_unresolved`), and updates the ledger/journal. After the engine, without an explicit selection only **recommended compatible** assets are selected (piper `ru_RU-irina-medium`; RHVoice Russian language + `irina`; classic eSpeak `espeak-data`; eSpeak NG `espeak-ng-data`; granit `granit-voice-miron16ct`/`miron16`/`miron11`; lumen `lumen-voice-yar`/`yar_premium`/`kira`/`kira_premium`/`mila`/`mila_premium`; vesper `vesper-voice-mark`/`taya`; zarya `zarya-voice-sonya`; kadet `kadet-voice-egor`; largo `largo-voice-lina`/`largo-voice-dan`; tremola `tremola-voice-full`): in a TTY a preview shows the asset plan, `Host:`, seeds and `runtime config: existing values untouched except absent-key seeds`, then prompts `Install recommended assets?` with default Yes (`[Y/n]`; Enter or EOF accepts). Declining installs the engine only and prints `Recommended assets were not installed. Run: voicego plugin asset install <engine> --recommended`. Non-TTY runs install recommended compatible assets automatically without prompting; `--json` never prompts. `--yes`/`--force` suppress the prompt; `--dry-run` only previews. Explicit selection (`--asset`, `--all-assets`, `--asset-kind`, `--install-option`, `--language`, `--voice`, `--recommended`) replaces the recommended set and skips the prompt; `--no-assets` selects none. Conflicts are usage errors (exit 2): `--no-assets` cannot combine with any asset selection; `--asset` cannot combine with `--all-assets`, `--asset-kind`, selectors or `--recommended`; `--all-assets` cannot combine with `--asset-kind` or `--recommended`. Asset downloads require a verified catalog (`--allow-unsigned` rejects them); fresh plugin+asset install is one journaled transaction, an asset failure rolls back the plugin, seeds apply once to absent, blank or placeholder keys (skipped seeds are reported, including `key_present` and `path_unresolved`), and the daemon auto-reload runs once after the combined commit. A local `--file` bundle without catalog asset descriptors installs the engine only. |
| `update` | `voicego plugin update [<name>...] [--all] [--check] [--version V] [--refresh-assets [--asset ID]... [--all-assets] [--asset-kind K] [--install-option k=v]... [--no-assets]] [--index URL|PATH] [--trust-key FILE] [--offline] [--no-reload] [--dry-run] [--yes] [--json]`. Updates one or more installed plugins to the newest compatible catalog version. `--all` and explicit names are mutually exclusive; `--version` requires a single plugin name and is rejected with `--all` or multiple names (exit 2). `--check` reports available updates only. Batch failures continue and return the first nonzero code. By default update replaces the engine bundle only and leaves assets unchanged; `--refresh-assets` includes asset refresh (never reapplies seeds or edits runtime config; non-interactive refresh needs `--yes` or explicit `--asset` ids), and `--no-assets` skips assets. Asset selection without `--refresh-assets` is a usage error. |
| `remove` / `uninstall` | `voicego plugin remove <name> [--purge [--asset ID]... [--all-assets] [--asset-kind K] [--no-assets] [--force]] [--offline] [--no-reload] [--dry-run] [--yes] [--json]`. Removes the managed drop-in and version directories (moves them to `.trash/`). Keeps the engine config and installed assets unless `--purge`, which removes plugin state and managed assets (or the filtered asset selection; `--no-assets` keeps them; `--install-option` is rejected). Schema-2 plugins and plugins with an asset ledger always keep their runtime engine config on `--purge` and print a warning; only an unchanged config of a legacy asset-less schema-1 plugin can be deleted (modified legacy config conflicts unless `--force`). Externally modified drop-ins conflict unless forced; purge warns/requires `--force` when a still-seeded value points into a removed tree or the asset is the last healthy catalog provider, without editing runtime config. Non-interactive `--purge` requires `--yes` or `--force`; TTY prompts default No. Unmanaged trees (including 2.7 local model trees) are left in place. |
| `rollback` | `voicego plugin rollback <name> [--no-check] [--no-reload] [--dry-run] [--json]`. Verifies the active symlink, previous version directory, ledger hashes, config compatibility, and conformance (unless `--no-check`), then swaps `active`/`previous` atomically with journal compensation. |
| `help` | Show plugin help. |

Text views share the same state labels: `installed <version> (unmanaged)` for
discovered binaries, and broken, pending, root-config, or available otherwise.
The apt-style metadata blocks show `license` (with URL and class when known),
`source` (URL, revision, recipe), `size`, `host requirements` (`os`, `arch`,
`libc`, `glibcxx<=`, `kernel>=`, `bundled_libs`, or `missing`), and
`compatible: yes` or `compatible: no (unmet: <variant>: <reasons>)`; rejected
artifacts are listed per asset. License metadata is displayed for transparency
only and never blocks selection, installation or recommendation.

After a committed install/update/remove/rollback, the plugin manager
auto-reloads only a verified daemon on the same root config whose loaded
drop-in dirs/search dirs/engine config paths are affected. `--no-reload`
skips the attempt; a different or absent daemon is skipped with a notice.
Auto-reload never fails or rolls back a committed plugin change. Results
report `reloaded`/attempt details including whether reload was attempted,
skipped, relevant, the outcome, error, and exit code. A fresh plugin+asset
install reloads once after the combined commit. A reload rejection or timeout
can make the command exit nonzero (3/4) after reporting the committed change;
check `voicego plugin info` and `voicego ctl status`.

---

## 6. JSON output outline

With `--json`, supported commands emit a single JSON document on stdout and
errors still exit nonzero. Stable top-level shapes include:

- `ctl status`: `config_path`, `config_source`, `files`, `runtime`, `live`,
  `pending_changes`, `pending_note`, `config_mismatch`, `mismatch_note`,
  `previous_config_note`.
- `ctl show`: section values with provenance, runtime, and live snapshots.
- `ctl get`: selector, value, source.
- Mutations (`set`, `unset`, `edit`, `engine`, `endpoint`, `revert`):
  `config_path`, `config_source`, `command`, `files`, backups, diagnostics,
  warnings, and reload result when requested.
- `ctl validate`: diagnostics array and validity summary.
- `ctl diff`: pending/restart-required summary and live/failed state.
- `ctl reload`: reload result and `record` as described in §4.3.
- `ctl backups`: `backups`.
- `ctl voices` / `ctl live show`: SSIP snapshot.
- `plugin` commands: typed result objects for search, list, info, install,
  update, remove, rollback, and asset commands, including `reloaded` outcome,
  requirements, host profile, and diagnostics. Plugin views carry the v2.7
  keys `installed`, `managed`, and `status` (search entries also
  `installed_version`) and 2.8 **additive** keys: `license`, `license_url`,
  `license_class`, `source_url`, `source_revision`, `build_recipe`, `size`,
  `host_requirements`, `compatible`, `unmet`, `rejected`, `asset_count`,
  `assets`, `voices`. `info` exposes `assets` for schema-2 plugins and keeps
  its existing top-level keys; `search` returns `query`, `catalog`, `plugins`
  and `warnings`; `list` returns `plugins`, `warnings`, `catalog` and
  `runtime`.
- Asset results: `AssetListResult` has `schema_version` (1), optional
  `engine` (omitted in aggregate listing), `host`, `assets` and `warnings`.
  `AssetView` carries `host_requirements`, `compatible`, `unmet`, `license*`,
  `source_*`, `build_recipe`, `size`, `format`, `variant`, `chosen`,
  `rejected` and state/seeds. `AssetArtifactView` adds `host_requirements`.
  `install`/asset operations carry `schema_version`, `engine`, `action`,
  `changed`, `dry_run`, `host`, `assets` (state, chosen/rejected artifacts,
  license metadata, install options, seeds/seeds_skipped), `warnings`,
  `message`, `requirements`, `catalog_providers` and optional `reload`;
  `seeds_skipped` reports skipped seeds with reasons such as `key_present`
  (existing genuine value never overwritten) or `path_unresolved` (binding
  root still contains an unresolved `~`).
  Catalog schema-2 descriptors add `host_requirements`; version entries add
  optional `license`, `license_url`, `license_class`, `source_url`,
  `source_revision`, `build_recipe` and `size`. No existing JSON key was
  removed or renamed in 2.8.

Fields not applicable to the current state are omitted. Do not parse human
messages; use the JSON fields and exit codes.

---

## 7. Examples

```sh
# Inspect the effective configuration and live state
voicego ctl show all --json
voicego ctl status --require-live --json
voicego ctl diff

# Change the default engine and apply it live
voicego ctl set defaults.engine espeak-ng --deep --reload --wait 10s
voicego ctl unset defaults.params.rate --reload

# Validate a candidate config before installing it
voicego ctl validate --deep --json

# Preview and apply an endpoint edit (restart-required)
voicego ctl endpoint set alsa.path "hw:0,0" --dry-run
voicego ctl endpoint set alsa.path "hw:0,0"

# Reload the verified daemon and wait for the result
voicego ctl reload --wait 15s --json

# Restore the previous config edit
voicego ctl backups --json
voicego ctl revert --yes

# Plugin catalog and installation
voicego plugin search --trust-key ~/.config/voicego/trust-keys.json
voicego plugin install --file ./espeak-1.0.2-linux-amd64.tar.gz \
  --trust-key ~/.config/voicego/trust-keys.json
voicego plugin info espeak --json
voicego plugin install espeak                  # engine + recommended espeak-data (TTY confirms [Y/n])
voicego plugin install rhvoice --yes           # engine + Russian language + Irina, no prompt
voicego plugin install piper --no-assets       # engine only
voicego plugin install piper --language ru-RU --voice ru_RU-irina-medium --yes
voicego plugin install piper --recommended --yes
voicego plugin asset list piper --compatible --recommended
voicego plugin asset list --language ru --voice irina
voicego plugin asset install piper en_US-amy-low --yes
voicego plugin asset install rhvoice --language ru --yes
voicego plugin asset verify piper
voicego plugin search --language ru --voice irina --compatible
voicego plugin search --language ru-RU --voice ru_RU-irina-medium --compatible
voicego plugin list --assets --kind voice
voicego plugin info piper --json
voicego plugin update --all --no-reload        # engine bundles only
voicego plugin update piper --refresh-assets --yes
voicego plugin rollback espeak
voicego plugin remove espeak --purge --yes     # runtime config kept with warning
voicego plugin remove piper --purge --no-assets --yes  # keep assets, config kept
voicego plugin remove newfon --purge --yes     # schema-2: runtime config kept with a warning
```

---

## 8. `voicego say`

```text
Usage: voicego say [options] [--] [text...]
```

`voicego say` speaks text through the running `voicegod` daemon and waits for
it to finish. It connects to the daemon's SSIP UNIX socket as a normal SSIP
client — using the same target config and `runtime.json` resolution as `ctl
status`/`ctl voices`, or `--socket PATH` to bypass resolution — and uses only
the fixed SSIP verbs `HELLO`, `SET`, `SPEAK`, `CANCEL` and `QUIT`. No `spd-say`
or libspeechd setup (`SPEECHD_ADDRESS`) is needed. Settings are applied to the
CLI's own SSIP session; the daemon configuration is not modified.

### Text sources and limits

- `text...` arguments are joined with single spaces and take precedence over
  stdin. `--` ends option parsing: `voicego say -- -` speaks the literal `-`,
  and flags after `--` are spoken as text.
- A lone `-` before `--` reads text from stdin.
- With no text arguments, stdin is read when it is not a terminal; if stdin is
  a terminal, the command fails with exit 2 (`no text given and stdin is a
  terminal`).
- One trailing newline is stripped from stdin input (`\n`, or `\r\n`); embedded
  newlines are preserved.
- Text must be non-empty and not whitespace-only, valid UTF-8, contain no NUL
  bytes, be at most 4 MiB (4,194,304 bytes, measured after the trailing stdin
  newline is stripped), and have no line longer than 1 MiB (1,048,576 bytes on
  the wire after SSIP dot-stuffing, matching the daemon default
  `max_frame_size`; a line starting with `.` therefore allows 1,048,575 bytes
  of content). The daemon closes the connection on an oversized line or data
  block, so the CLI rejects both limits locally with exit 2 before connecting.

### Options

| Option | Meaning |
|---|---|
| `--engine NAME` | Output module / engine (`SET OUTPUT_MODULE`). |
| `--language LANG` | Language (`SET LANGUAGE`). |
| `--voice NAME` | Synthesis voice (`SET SYNTHESIS_VOICE`). |
| `--rate N` | Speech rate, integer in `[-100,100]` (`SET RATE`). |
| `--pitch N` | Pitch, integer in `[-100,100]` (`SET PITCH`). |
| `--volume N` | Volume, integer in `[-100,100]` (`SET VOLUME`). |
| `--priority P` | `important`, `message` (default), `text`, `notification` or `progress` (`SET PRIORITY`). |
| `--socket PATH` | Use this SSIP UNIX socket; bypasses config/runtime resolution. |
| `--timeout DURATION` | Maximum duration for the whole operation, including reading stdin and resolving the config/socket, as a Go duration (`500ms`, `30s`, `2m`); `0` means unbounded (default). |
| `--json` | Emit one JSON result object. |
| `--quiet` | Suppress non-essential output, including error messages. |
| `--color=MODE` | `auto` (default), `always` or `never`. |
| `--no-color` | Same as `--color=never`. |
| `--config PATH` | Root config file path. |
| `-h`, `--help` | Show help. |

Only the supplied `--engine`, `--language`, `--voice`, `--rate`, `--pitch`,
`--volume` and `--priority` settings are sent as `SET self <PARAM>` before
`SPEAK`; absent options leave the daemon defaults in effect. `--priority`
defaults to `message`. Handshake commands and replies are bounded by a 2 s
timeout.

### Waiting, timeout and cancellation

`voicego say` is synchronous by default: after `SPEAK` is queued (SSIP `230`
then `225` with the message id), it waits for the message's terminal event.
`702 END` returns 0; `703 CANCELED` returns 1. Without `--json`, success prints
nothing.

`--timeout` bounds the whole operation, starting before stdin is read and
before the config/socket is resolved. On expiry the CLI stops reading stdin,
sends `CANCEL self` if a SPEAK is active, drains acknowledgements briefly,
closes the connection and exits 4. Ctrl-C / `SIGTERM` cancels stdin reading
and config/socket resolution the same way; when a SPEAK is active it sends
`CANCEL self`, drains briefly and exits 1.

With `--json`, one result object is printed with the supplied request settings
(`engine`, `language`, `voice`, `rate`, `pitch`, `volume`; omitted when unset),
`priority`, `message_id`, and the observed 7xx `events` for that message (each
with `code`, `message_id`, and optional `client_id`, `index_mark` and `tag`).
`--quiet` together with `--json` still prints the JSON result.

```sh
voicego say --engine espeak --language en-US --voice english \
  --rate -20 --pitch 10 --volume 80 --priority important --json "hello world"
```

```json
{
  "ok": true,
  "status": "ok",
  "engine": "espeak",
  "language": "en-US",
  "voice": "english",
  "rate": -20,
  "pitch": 10,
  "volume": 80,
  "priority": "important",
  "message_id": 42,
  "events": [
    {
      "code": 701,
      "message_id": 42,
      "client_id": 9,
      "tag": "BEGIN"
    },
    {
      "code": 702,
      "message_id": 42,
      "client_id": 9,
      "tag": "END"
    }
  ]
}
```

### Exit codes

| Code | Meaning |
|---|---|
| `0` | Text spoken (terminal `702 END` reached). |
| `1` | SSIP error, message canceled (`703`), interrupted by signal, or other operational/I/O failure. |
| `2` | Usage or input error (unknown flag, invalid value, empty or whitespace-only text, invalid UTF-8, NUL byte, text over 4 MiB or a line over 1 MiB, no text on a TTY), missing/unreadable config file, or refusal to run as root without explicit `--config`. |
| `3` | Config validation/load error (invalid TOML or schema). |
| `4` | Daemon unavailable (cannot connect, or UNIX transport disabled/unconfigured) or timeout expired (`--timeout`, including while reading stdin or resolving the config/socket). |

### Examples

```sh
# Speak a literal argument
voicego say "привет"

# Read from piped stdin (one trailing newline is stripped)
echo "текст" | voicego say

# Explicit stdin marker
voicego say - < message.txt

# Choose engine, language and voice for this utterance
voicego say --engine piper-streaming --language ru \
  --voice ru_RU-irina-medium "привет"

# Bound the wait for a long utterance
voicego say --timeout 30s "длинный текст"
```

---

## 9. Cross-references

| Topic | File |
|---|---|
| Plugin catalog, manifests, trust, archive safety, ledger | [`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) |
| Config files, drop-ins, schema, digest, reload classes | [`CONFIG.md`](CONFIG.md) |
| Service installation and systemd | [`DEPLOYMENT.md`](DEPLOYMENT.md), [`INSTALL.md`](INSTALL.md) |
| Authoring and checking engines | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| Engine/plugin contracts | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md), [`ENGINE_CONTRACT.md`](ENGINE_CONTRACT.md) |
| ADRs | [`adr/0017-voicego-ctl-and-plugin-distribution.md`](adr/0017-voicego-ctl-and-plugin-distribution.md), [`adr/0018-language-scoped-voice-name-uniqueness.md`](adr/0018-language-scoped-voice-name-uniqueness.md), [`adr/0019-plugin-assets-contract.md`](adr/0019-plugin-assets-contract.md) |
