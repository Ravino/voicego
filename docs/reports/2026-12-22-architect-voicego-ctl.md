# voicego 2.7 implementation spec — `voicego ctl`, live reconcile, plugin distribution

- **Date:** 2026-12-22
- **Author:** architect
- **Status:** design/spec supporting ADR-0017 (`docs/adr/0017-voicego-ctl-and-plugin-distribution.md`); supersedes the CLI, activation and milestone sections of `docs/reports/2026-12-22-architect-plugin-distribution.md` while keeping its manifest/catalog/trust skeleton (extended here)
- **Audience:** go-engineer (core + CLI + plugin manager), c-cpp-engineer (classic espeak plugin bundle, core engine metadata), linux-platform-engineer (systemd/packaging/SSIP compatibility/XDG), test-engineer + python-engineer (harness/CLI e2e), tech-writer (docs)
- **Hard rules repeated:** nothing here restarts, kills or signals the production `voicegod` or the live audio stack; all daemon tests run from the test build under `/tmp/user/1000/voicego-test/` with the `null` sink; the CLI never invokes `systemctl`, `pkill` or `killall`; `voicegod` and `voicego` must link no TTS library (`make verify-ldd`); `voicego` is `CGO_ENABLED=0`.

---

## 1. Architecture at a glance

### 1.1 Single configuration authority

Three roles, one authority (ADR-0017 §2.1):

- **Persisted settings = schema-described TOML files only.** Root `voicego.toml`, engine drop-ins `engines.d/*.toml`, plugin-owned `engines/<name>.toml`, output endpoint files referenced by `[[include.output]]`. Nothing persists settings in SSIP, `runtime.json`, a CLI config file or the plugin ledger.
- **One read/modify/validate/digest contract = shared Go packages** used by `voicegod`, `voicego ctl`, `voicego plugin` and any future frontend:
  - `internal/config` — loader (with overlay), `engines.d` merge, validation, digest, reload-class metadata (`internal/config/schema`).
  - `internal/tomlspan` — comment/format-preserving TOML span edits and round-trip proof.
  - `internal/configedit` — resolver, schema-aware coercion, transaction/backup/journal/revert, lock, console draft engine, endpoint/engine block operations. **The only writer of config files.**
  - `internal/lint` — extracted `voicegod -lint` logic for deep candidate validation.
- **One activation contract = verified SIGHUP full reconcile** (`voicegod` RPC-free; no fsnotify). Plugin manager and ctl both finish by optionally requesting the same reload; the daemon validates the effective config itself and atomically swaps runtime snapshots.
- **One read model = `voicego ctl`** merges persisted files (with schema/provenance), read-only live SSIP discovery/status, and `runtime.json` (process identity + last reload). SSIP remains the speech protocol and is never a settings channel.

### 1.2 Components and proposed package layout

```text
cmd/voicegod ──► internal/config (Load/LoadWithOverlay, engines.d, Validate, Digest, schema)
   │              internal/lint (thin wrapper: voicegod -lint)
   │              internal/plugin (Supervisor: discovery, generation handles, Reconcile, retirement)
   │              internal/runtime (runtime.json writer/identity)
   │              internal/server + internal/dispatch (atomic RuntimeSnapshot: defaults, defaultEngine, routing, engine directory)
   │              SIGHUP worker (internal/reload or cmd/voicegod/reload.go)
   │
cmd/voicego ──► internal/ctl (CLI verbs, interactive console, exit codes)
   │            internal/configedit (transaction, backup, journal, lock, revert, draft) ─► internal/tomlspan, internal/config, internal/lint
   │            internal/ssipclient (read-only allowlist client over UNIX text SSIP)
   │            internal/ctlrt (runtime.json reader + PID identity verification + SIGHUP delivery)
   │            internal/pluginmgr (manifest, catalog, trust, extractor, preflight, ledger, txn, plugin verbs)
   │            internal/xdg (path resolution/fallbacks/permission checks)
   │
cmd/voicego-plugin (unchanged developer tool) ──► pkg/sdk/engine/enginetest (shared conformance runner)
```

Pure Go, no new third-party modules: TOML decoding uses the existing `github.com/BurntSushi/toml v1.6.0`; archives are `.tar.gz` via stdlib `archive/tar` + `compress/gzip` (deviation from the earlier draft's optional `.tar.zst`: no zstd dependency is approved for 2.7; `.tar.zst` is a future additive asset type behind a new manifest/catalog capability only if a pure-Go zstd dependency is accepted). No cgo in `cmd/voicego`, `internal/configedit`, `internal/pluginmgr`, `internal/ssipclient`, `internal/lint`.

### 1.3 Component ownership matrix

| Concern | Package (new unless noted) | Owner |
|---|---|---|
| Overlay loader, `engines.d`, schema metadata, digest, reload classes | `internal/config` (+ `internal/config/schema`) | go-engineer |
| TOML span scanner/editor + round-trip verifier | `internal/tomlspan` | go-engineer |
| Shared config service, transaction, journal, backups, revert, console draft | `internal/configedit` | go-engineer |
| Deep lint extraction, `voicegod -lint` wrapper | `internal/lint`, `cmd/voicegod/lint.go` | go-engineer |
| Read-only SSIP client + live status merge | `internal/ssipclient`, `internal/ctl` | go-engineer |
| `runtime.json` writer/reader + PID verify + signal delivery | `internal/runtime`, `internal/ctlrt` | go-engineer |
| Supervisor reconcile, generation handles, retirement, discovery hardening | `internal/plugin` | go-engineer |
| Snapshot reads in server/dispatch + SIGHUP reload worker | `internal/server`, `internal/dispatch`, `cmd/voicegod` | go-engineer |
| Plugin manager core + `voicego plugin` verbs | `internal/pluginmgr`, `cmd/voicego` | go-engineer |
| Conformance runner refactor (`CheckBinaryContext`/Reporter) | `pkg/sdk/engine/enginetest` | go-engineer |
| Classic `espeak` plugin bundle build + config template + core espeak-ng metadata | `plugins/speech/espeak`, `configs/engines/espeak.toml`, `packaging/metadata/espeak-ng/plugin.json` | c-cpp-engineer |
| systemd `ExecReload`, release staging, packaging/install scripts, XDG/mode audit, Orca/libspeechd live checks | `contrib/systemd`, `scripts/`, `packaging/` | linux-platform-engineer |
| Go unit/integration/fault-injection tests + fake plugin | `internal/*` tests, `internal/testutil`/`test/` | test-engineer |
| Shell/Python e2e harness, catalog/signature fixtures, pty console tests, live-test scripts | `scripts/`, `tests/e2e/` (new) | python-engineer |
| Docs | `docs/` | tech-writer |

---

## 2. Paths, locks, target resolution, permissions

### 2.1 XDG layout

Resolve XDG variables exactly as `internal/plugin/discovery.go` does (`$XDG_CONFIG_HOME` → `$HOME/.config`, `$XDG_DATA_HOME` → `$HOME/.local/share`, `$XDG_STATE_HOME` → `$HOME/.local/state`, `$XDG_CACHE_HOME` → `$HOME/.cache`; `$XDG_RUNTIME_DIR` fallback for the daemon/CLI state file `$XDG_STATE_HOME/voicego/run`). Missing/unusable HOME → error (exit 1/2 according to context).

| Path | Purpose | Mode |
|---|---|---|
| `$XDG_CONFIG_HOME/voicego/voicego.toml` | user root config (target of choice when present) | existing mode preserved; new 0600 |
| `/etc/voicego/voicego.toml` | system root config; only by explicit `--config` | 0644 typical |
| `$XDG_CONFIG_HOME/voicego/engines.d/` | user drop-ins (plugin manager writes `<name>.toml`) | dir 0700 (created), files 0644 |
| `/etc/voicego/engines.d/` | system drop-ins (also `<dir(root)>/engines.d` when different) | 0755/0644, root-owned |
| `$XDG_CONFIG_HOME/voicego/engines/<name>.toml` | per-engine plugin-owned config (template seed) | 0600 |
| `$XDG_DATA_HOME/voicego/plugins/` | installed immutable bundle versions + activation symlink | dirs 0755, not group/world writable |
| `$XDG_STATE_HOME/voicego/mutation.lock` | single CLI mutation lock (ctl + plugin) | 0600, `O_NOFOLLOW` |
| `$XDG_STATE_HOME/voicego/backups/ctl/<UTC-ts>-<rand>/` | backup manifests + pre-images | dir 0700 |
| `$XDG_STATE_HOME/voicego/ctl-journal.json` | config transaction journal | 0600 |
| `$XDG_STATE_HOME/voicego/plugin-journal.json` | plugin transaction journal | 0600 |
| `$XDG_STATE_HOME/voicego/plugins/<name>.json` | plugin ledger | 0600 |
| `$XDG_STATE_HOME/voicego/tmp/` | staged candidate engine configs for deep lint | dir 0700 |
| `$XDG_CACHE_HOME/voicego/downloads/` | `<sha256>.part` then verified artifact | dir 0700 |
| `$XDG_CACHE_HOME/voicego/catalog/` | last verified catalog + sig (offline search/list/info) | 0700 |
| `$XDG_RUNTIME_DIR/voicego/runtime.json` | daemon status/reload protocol (daemon writes) | dir 0700, file 0600 |

Rules: refuse existing config targets that are non-regular or `mode & 0o022 != 0`; follow symlinks to the resolved regular target and write the resolved file atomically (logical path recorded in backups); never replace a symlink itself. New user files 0600, new user dirs 0700; preserve existing target mode. Backup/service files include logical path, resolved path, mode, pre/post SHA-256. Plugin commands refuse euid 0; `ctl` refuses euid 0 unless `--config PATH` is explicit. No sudo, no auto-install of packages.

### 2.2 Locking

- One `flock(LOCK_EX|LOCK_NB)` on `$XDG_STATE_HOME/voicego/mutation.lock` for every mutating ctl/plugin command (creates file 0600 `O_NOFOLLOW`). Busy → exit 5 with "another voicego operation is running (pid …)".
- Read-only commands do not take the lock but reconcile checks: any command (read or write) that runs crash reconciliation takes the lock briefly first, then upgrades/retries; simplest: every `ctl`/`plugin` invocation takes the lock at start, reconciles journals, performs its work, releases. Read-only with a busy lock waits up to 200 ms then proceeds read-only with a notice.
- The daemon never takes the lock and is never blocked by CLI operations. Concurrent daemon reload vs multi-file commit residual window is documented (ADR-0017 §4).

### 2.3 Target root config resolution (`voicego ctl`)

1. `--config PATH` (env `VOICEGO_CONFIG` accepted, same semantics for tests; explicit path may be new only for `--init`/`endpoint`? see below).
2. Else verify `runtime.json` (§7.1); if valid and its `config_path` exists and is readable, use `config_path` (the running daemon's active config is the default edit target; print the chosen path on mutating commands unless `--quiet`).
3. Else existing `$XDG_CONFIG_HOME/voicego/voicego.toml`.
4. Else existing `/etc/voicego/voicego.toml`.
5. Else error exit 2: "no config found; create $XDG_CONFIG_HOME/voicego/voicego.toml (e.g. copy configs/voicego.toml.example)". `ctl` never creates a new user config implicitly (avoids shadowing `/etc`); an optional `ctl init [--from example|PATH]` is M1 stretch and only allowed when neither user nor system config exists.
6. Mismatch rule: if a live daemon exists with a different `config_path` than the chosen target (e.g. `--config` points elsewhere), edits/all commands still operate on the chosen target, but `ctl reload` refuses to signal (exit 5, explains the live daemon uses the other path) and `status` shows both.

---

## 3. Configuration model and schema

### 3.1 Selector grammar

```text
selector  := section ( "." segment )*
segment   := bare | quoted
bare      := [A-Za-z0-9_-]+
quoted    := '"' ( escaped-char | any-char-except-quote )* '"'   ; TOML basic-string escaping
```

Kinds:

| Selector | Resolves to | Notes |
|---|---|---|
| `server.log_level`, `transports.tcp.port`, `ssip.limits.max_connections`, `mtls.server_cert`, `defaults.engine`, `defaults.params.rate`, `engines.plugin_dir`, `engines.recovery_cooldown`, `engines.engine.<name>.<field>` | root TOML path in the active root config (or root stanza editing) | `engines.engine.<name>` matching resolves by `name` field across root entries only; `<name>` uses longest known-name prefix (engine names may contain dots/hyphens); `<field>` ∈ `enabled,load,config,validate,output_module` (read: `name`); `name` is read-only (use `engine add/remove`). `include.output` is managed via `endpoint` verbs, not raw `set`. |
| `engine.<name>.<key-path>` | per-engine plugin config file pointed to by the engine's `config` field (root or drop-in, root wins) | `<name>` resolved by longest known engine prefix among configured engines; `<key-path>` arbitrary TOML dotted path into the plugin TOML. If the file does not exist, `set` refuses unless `--create` is based on the manifest template. |
| `endpoint.<id>.<key-path>` | output endpoint TOML file whose `endpoint` key (or legacy `name`) equals `<id>`; include list in root | `<id>` resolved by longest matching endpoint-ID prefix (endpoint IDs allow dots: `^[A-Za-z0-9][A-Za-z0-9._-]*$`). |
| `live.*` / `voices` / `status` | read-only live views (no set) | see §6. |

Root schema metadata example (`internal/config/schema`):

```go
type ReloadClass string // "live" | "restart"
type Kind string        // "string","integer","number","boolean","path","string_list","duration","enum","bytes"
type Key struct {
    Path        string    // "defaults.engine"
    Kind        Kind
    Enum        []string  // e.g. log_level, log_format
    Min, Max    *int64    // numeric bounds; durations in go duration bounds
    Default     string
    Reload      ReloadClass
    Description string
    // Target says which file kind the key lives in: root | engine | output
}
```

The table is the single source for ctl help/completion/type checks and for the daemon's reload classification. Coverage tests compare it against `configs/voicego.toml.example` and against `config.Load` acceptance (every documented key present; every loader-recognized key present).

### 3.2 Root key classification (exhaustive)

| Section / key | Type | Reload class | Notes |
|---|---|---|---|
| `server.log_level`, `log_format`, `log_file`, `log_rotate_mb`, `log_rotate_keep`, `queue_size`, `sink_open_timeout_ms`, `pprof_addr`, `metrics_addr`, `metrics_cache_ms`, `metrics_interval`, `sink_prewarm`, `sink_prewarm_rate_hz` | existing types/enums/ranges | **restart** | schema mirrors `config/types.go` + `configs/voicego.toml.example`; validation through `config.Validate` |
| `transports.unix.{enabled,path,idle_timeout,mtls_enabled}`, `transports.tcp.{enabled,host,port,idle_timeout,plain_allowed,mtls_enabled}` | existing | **restart** | listeners are immutable after boot (ADR-0005) |
| `ssip.limits.{max_connections,max_connections_per_client,max_frame_size}` | integer | **restart** | |
| `mtls.{server_cert,server_key,ca_path,revoked_serials_path,revoked_check_interval,min_tls_version,auto_reload_on_change}` | existing | **restart** (structure) | cert/key/CA/revoked file **contents** reload via the existing SIGHUP mTLS reload path, independent of config reconcile; `auto_reload_on_change` behavior stays as implemented |
| `defaults.{engine,language,voice,output_module}` | string | **live** | `output_module` must name a loaded endpoint or `auto` in the *effective* config (§7.3); `engine` validated only syntactically in v2 (legacy configs need registries) |
| `defaults.params.{rate,pitch,volume}` | integer | **live** | wire-shape defaults |
| `engines.plugin_dir` | path | **live** | discovery re-run on reload |
| `engines.recovery_cooldown`, `recovery_cooldown_max`, `recovery_max_attempts` | duration/int | **live** | applies to subsequent crash events; existing timers unchanged |
| `[[engines.engine]]` fields `name,enabled,load,config,validate,output_module` | existing | **live** | engine process reconcile per §7.4; `output_module` route live |
| `[[include.output]] path` set | list | **restart** | endpoint add/remove reports restart-required |
| output endpoint TOML files (keys backend-specific) | output schema | **restart** | `endpoint.*` edits; unknown keys allowed; sink opens/validates at daemon start |
| `engines.d/*.toml` | one engine stanza | **live** | §5.2 |
| `engines/<name>.toml` (plugin config) | plugin schema | **live via engine replacement** | change replaces that engine process (§7.4) |

Root unknown keys remain a load error (unchanged). Engine/output TOML remains lenient in the daemon; ctl applies manifest/output schema checks.

### 3.3 Plugin `config_schema` (manifest additive, schema 1)

```json
"config_schema": {
  "schema": 1,
  "additional_keys": false,
  "fields": [
    {"key": "voice", "type": "string", "required": false, "default": "en",
     "enum_source": "voices", "description": "Default voice id",
     "group": "Voice"},
    {"key": "sample_rate", "type": "integer", "min": 8000, "max": 96000,
     "default": 22050, "description": "Output sample rate", "group": "Audio"},
    {"key": "data_path", "type": "path", "required": true, "group": "Paths"}
  ]
}
```

- `type` ∈ `string`, `integer`, `number`, `boolean`, `path`, `string_list`, `table` (table is only editable via `$EDITOR`/generic; dotted field keys address subkeys). Unknown field attributes are ignored (additive); unknown `config_schema.schema != 1` → ignore schema, generic fallback + info warning.
- `additional_keys: true` permits arbitrary keys; `false` (default) rejects unknown keys in `engine.<name>` edits and template preflight. `required` checks presence after applying defaults; `enum` values; `enum_source: "voices" | "languages"` feeds interactive completion from live/catalog data (warn, not hard reject, when a value is not currently listed); `min`/`max` inclusive; `pattern` RE2 anchored; `default` is used by `show`/help only unless the plugin config file is created from template.
- `engine_defaults.config_template` must parse and conform to `config_schema` at plugin preflight; `load` ∈ `eager|lazy` (default `eager`; drop-in uses it).
- All engine-config key changes are treated as **engine replacement** in reload (no in-place reconfiguration in 2.7); the schema has no live-reload attribute.

### 3.4 Output endpoint hints

Embedded table in `internal/config/schema` for known backend kinds (`alsa`, `pipewire`, `jack2`, `null`) mapping keys to types/ranges and descriptions from `configs/outputs/*.toml` (e.g. alsa `device`, `period_us`, `buffer_us`, `max_chunk_frames`, `headroom_db`; pipewire `target`, `rate`, `format`, `latency_ms`, `ring_periods`, `max_chunk_frames`, etc.). Hints power editing/validation; unknown keys are allowed (sinks ignore unknown keys). Endpoint file shape:

```toml
# created by `voicego ctl endpoint add <id> --kind <kind> --path <file>`
endpoint = "<id>"    # optional key; legacy files without it use name as ID
name = "<kind>"      # backend kind (ADR-0016)
<backend keys...>
```

`endpoint add <id> --kind <kind> --path <file> [--force]` requires an endpoint ID not already present, creates `<file>` (new 0600; refuses existing unless `--force` for a file not yet included) and appends `[[include.output]]\npath = "<abs file>"` to the root config in **one** transaction; refuses if `id == "auto"` or duplicate. `endpoint remove <id> [--delete-file]` removes the include entry from root (and optionally the endpoint file) in one transaction; refuses if `[defaults].output_module` names that id (unless `--force-default <new>` in the same change) or if it is the last include (v2 requires a usable output; validation catches). Both are restart-required; `ctl` prints that.

---

## 4. Shared edit/validate/transaction service (`internal/configedit`)

### 4.1 API sketch

```go
package configedit

type Service struct {
    RootPath string          // absolute resolved root config path
    Paths    xdg.Paths       // user paths + resolved system engines.d
    Schema   schema.Table
    IDs      IDResolver      // installed plugin metadata + manifest config_schema
    Now      func() time.Time
}

type Edit struct {
    Selector string          // §3.1
    Op       Op              // OpSet, OpUnset, OpAddEngine, OpRemoveEngine, OpAddEndpoint, OpRemoveEndpoint, OpSeedFile, OpReplaceFile
    Value    any             // typed value; string input parsed per schema
    // block operations carry structured fields (engine stanza, endpoint spec, template path)
}

type ChangeSet struct {
    ID       string
    Files    []FileChange    // logical path, resolved path, existed, mode, before, after, pre/post sha256
    Summary  []string
    Warnings []string
}

func (s *Service) Plan(ctx context.Context, edits []Edit) (*ChangeSet, error)       // pure, in-memory
func (s *Service) Validate(ctx context.Context, cs *ChangeSet, opts ValidateOptions) []Diagnostic
func (s *Service) Apply(ctx context.Context, cs *ChangeSet, opts ApplyOptions) (BackupID, error)
func (s *Service) Revert(ctx context.Context, backup BackupID, opts ApplyOptions) (BackupID, error)
func (s *Service) Backups(ctx context.Context) ([]BackupInfo, error)
func (s *Service) Load(ctx context.Context) (*config.Loaded, error)                  // overlay-aware view
func (s *Service) Digest(ctx context.Context) (string, error)
```

`Plan` never writes disk. `Apply` re-runs fast validation (and deep if requested) against the in-memory overlay, takes the lock, re-reads target preconditions (hashes unchanged since `Plan`; otherwise exit 5 state conflict and ask user to re-run), reconciles journals, then commits. `ApplyOptions{Deep bool, NoBackup bool? (never; backups always), Reload bool}`; reload is triggered by the CLI layer after `Apply`, not inside the transaction, so reload failure never rolls back a valid config write.

### 4.2 TOML span editor (`internal/tomlspan`)

- **Lexer** scans bytes once, tracking line/column, CRLF vs LF, and emitting tokens: comments (`#` to EOL outside strings), basic/literal/multiline strings, arrays, inline tables, numbers/bools/datetimes, bare/quoted keys, dots, `=`, table headers `[a.b]` and array-table headers `[[a.b]]`, newlines. It builds a tree of blocks: each block has header span, content start/end (to next header or EOF), and assignments `(keyPath, keySpan, valueSpan, lineStart, lineEnd)`. Dotted keys and inline tables inside values are spans; full TOML semantics for decoding are always the BurntSushi decoder, the span tree is only for byte-accurate replacement.
- **Parse classification:** if the document has an unsupported construct for a requested edit (e.g. duplicate tables that BurntSushi rejects anyway, a key targeted inside an inline table for `Set` — inline tables are replaced as a whole value when the parent key is set; dotted-key assignment whose prefix is a table header etc.), return a typed `ErrUnsupportedLayout` with the selector; CLI suggests `ctl edit <selector>`.
- **Operations:**
  - `Set(path, rawValue)`: if assignment exists (including dotted-key assignment normalized to canonical path), replace exactly `valueSpan` with formatted raw TOML value (preserving the rest of the line including trailing comment). If missing, insert `key = value` before the block end (after the last non-comment content line of the table block; if table absent and creating a table is allowed (e.g. optional `[mtls]`), append `\n[table]\nkey = value\n` at EOF). For keys inside a table array (root engine) addressed by name, resolve the matching `[[engines.engine]]` block by decoding its `name`; insert into that block.
  - `Unset(path)`: remove the assignment's own line(s) (multiline values remove entire value span + line); keep the preceding/following comments and blank lines; optionally collapse nothing else.
  - `AppendArrayTableBlock("engines.engine", blockText)`: append a rendered canonical stanza (`name`, `enabled`, `load`, `config`, `validate`, `output_module` only when non-empty) separated by a blank line; comments in block header allowed.
  - `RemoveArrayTableBlock("engines.engine", name)`: delete the matched block's full span (from its header line to just before the next header at the same or outer level / EOF), preserving surrounding comments that are not inside the block; comments directly preceding the next block stay with the next block.
  - `InsertIncludeOutput(path)` / `RemoveIncludeOutput(path)`: manipulate `[[include.output]]` blocks with `path = "..."` value comparison; append at EOF with a `# managed by voicego ctl` comment? No markers required; remove block by exact path.
  - `SeedFile`/`ReplaceBytes`: new files from templates or `$EDITOR` results.
- **Formatting values:** strings use TOML basic strings with minimal escaping (`strconv.Quote`-style but TOML-compatible); integers/numbers/bools canonical; string lists `["a", "b"]`; paths quoted; durations/bytes quoted strings. Type is validated before formatting.
- **Round-trip proof (mandatory for every `Plan`):** decode original bytes and candidate bytes with `toml.Decode` into `map[string]any`; compute semantic diff via a canonical path walker; accept only if the diff equals the intended set of path changes (value equality, not textual). Any mismatch or decode error → error exit 3, no write. This catches lexer mistakes, duplicate keys, broken quoting and accidental changes.
- **Generic fallback (no schema):** value type inferred from existing decoded value (string/int/float/bool/[]string/inline table); `set` only replaces an existing key or adds a key when `config_schema.additional_keys` is true (or for output endpoints unknown keys allowed); `unset` existing; `add` of arbitrary new keys requires `--allow-new-key` explicit. Never invents schema keys.
- **Quote-aware key rendering:** keys matching `[A-Za-z0-9_-]+` render bare; otherwise TOML basic-quoted.

### 4.3 Transaction, journal and backups

`ChangeSet.Files` includes every affected file (root, drop-ins, engine configs, output files, new files). Algorithm in `Apply`:

1. Acquire `mutation.lock` (exit 5 if busy). Reconcile any pending journals (§4.5).
2. Re-stat and re-read targets; verify resolved paths and pre-hashes equal `ChangeSet`; recompute if unchanged? Mismatch → exit 5 "config changed since validation; re-run".
3. Fast-validate candidate overlay (and deep if `Deep`); any error/required failure → exit 3, no writes.
4. Create backup dir (0700) and write original files (if existed) + `manifest.json` (0600, fsync); record entries. If anything fails before commit, delete backup dir (no visible change).
5. Create parent directories for new files (0700, fsync), write temp files in each resolved parent dir named `.<base>.voicego-tmp-<rand>` with target mode (existing mode or 0600), write bytes, `fsync`.
6. Write `ctl-journal.json` (0600) `state: "PREPARED"` with backup dir, entries `{logical_path, resolved_path, existed, mode, pre_sha256, post_sha256, backup_file, tmp_path}`; fsync file + state dir.
7. Rename temp files over resolved targets in deterministic order (lexicographic resolved path; root last so referenced engine/config files exist before root references them for new installs; for removals, root first would unlist engines before deleting drop-ins — deterministic order: drop-ins/engine/output first, root last applies to both; a reload is not triggered until after commit anyway). `fsync` each parent dir.
8. Write `ctl-journal.json` `state: "COMMITTED"` (atomic rewrite + fsync); remove the journal; prune backups beyond the newest 20 (only after success); release lock.
9. On any error in step 7: restore from backups (or remove newly created files), remove temps, remove backup dir if rollback complete, exit 1. If rollback itself fails, keep journal PREPARED and report recovery instructions (next CLI run reconciles).

`ctl-journal.json` schema 1:

```json
{
  "schema_version": 1,
  "state": "PREPARED",
  "id": "20261222T120000Z-a1b2c3",
  "created_at": "2026-12-22T12:00:00Z",
  "command": "set defaults.engine rhvoice",
  "backup_dir": "/home/u/.local/state/voicego/backups/ctl/20261222T120000Z-a1b2c3",
  "entries": [
    {"logical_path": "/home/u/.config/voicego/voicego.toml",
     "resolved_path": "/home/u/.config/voicego/voicego.toml",
     "existed": true, "mode": "0600",
     "pre_sha256": "…", "post_sha256": "…",
     "backup_file": "files/0",
     "tmp_path": "/home/u/.config/voicego/.voicego.toml.voicego-tmp-7f3a"}
  ]
}
```

`manifest.json` in the backup dir stores the same entries plus `pre`/`post` hashes, `actor_uid`, `created_at`, `command`, and the backup file names (`files/<index>`), used by `ctl backups` and `ctl revert`.

### 4.4 Crash recovery

At the start of every CLI invocation (after lock): read `ctl-journal.json` if present.
- `PREPARED`: **roll back**. For each entry: if resolved target exists and SHA-256 == `post_sha256`, restore `backup_file` atomically (temp+rename) if `existed`, else remove target; if target hash == `pre_sha256`, leave it; if target hash is neither (someone else modified after crash), do not touch it and report a conflict (keep backup/journal, exit 5 with exact paths); remove leftover `tmp_path` files; remove journal; print "recovered interrupted config transaction <id> (rolled back)". Backup retained.
- `COMMITTED`: remove journal; ensure temp files gone.
- Same procedure for `plugin-journal.json` (§8.7) in the deterministic order: plugin journal first (it may reference config effects), then ctl journal. Orphan `.voicego-tmp-*` files older than the newest journal in config dirs are removed only if they match our naming pattern and the directory is user-owned; otherwise reported, never deleted blindly.

### 4.5 Revert

`ctl revert [backup-id]`: default latest backup; read manifest; build a `ChangeSet` whose "after" bytes are the backup pre-images and whose "before" is current; run the same validation + journaled apply (a new backup is created first). Post condition: files equal pre-image hashes. If a target existed before but now is missing or invalid (e.g. plugin removed, parent missing), validation fails exit 3 unless `--force` (force still never writes outside recorded paths and refuses unsafe modes). `--dry-run` prints the plan. Backup IDs are directory basenames; unknown ID → exit 5.

### 4.6 Interactive console (draft)

- `voicego ctl` with TTY and no verb → prompt `voicego> `; reads with `bufio.Scanner` (no raw mode; Ctrl-C twice or `quit` exits; EOF exits; draft with unsaved changes prompts on exit if TTY).
- Draft model: `map[absPath]candidateBytes` initialized from disk on first edit; `show`/`get` merge draft over disk; `diff` prints unified diffs for changed files; `validate [--deep]`; `save [--reload]` runs one `Apply` for all changed files (atomic multi-file transaction), clears draft; `discard` drops draft; `edit <selector>` writes current draft (or file) to a temp file, runs `$VISUAL`/`$EDITOR` (refuses if unset/clipboard), on exit loads result, runs parse + round-trip? (editor edits are arbitrary; validate + diff, accept into draft if fast validation passes, else show diagnostics and ask to keep temp file for fixing); `engine add/remove/enable/disable`, `endpoint add/remove/set`, `set`, `unset`, `voices [engine]`, `status`, `live`, `reload`, `backups`, `revert`, `help`, `quit`.
- Non-interactive CLI verbs mirror console commands with flags and are scriptable. `--json` prints machine-readable objects for `show`, `get`, `status`, `voices`, `validate`, `backups`, `plugin …`.
- Color only when TTY; `--no-color`/`NO_COLOR`; stable single-column/table output with explicit source labels (`file`, `live`, `runtime`).

---

## 5. Loader extensions, validation and lint extraction

### 5.1 Overlay loader

```go
// internal/config
type Overlay map[string][]byte // resolved absolute path -> candidate bytes
func LoadWithOverlay(ctx context.Context, rootPath string, overlay Overlay) (*Loaded, error)
func Load(ctx context.Context, rootPath string) (*Loaded, error) // calls LoadWithOverlay(ctx, rootPath, nil)
```

- Before reading any file the loader resolves the path (absolute; `filepath.Clean`, symlink resolution for overlay keying only) and looks up the overlay; if present, decodes from bytes and records the logical path; missing files in overlay fall back to disk. Included files are resolved through the overlay too (the include walk uses the same helper). `Loaded` keeps `Root`, `Engines`, `EngineBytes`, `Outputs`, `OutputBytes`, `ServerSocketIgnored` and gains provenance: per-engine `SourcePath`, `DropIn` flag, `DropInPath`; root `RootPath` resolved; list of loaded input file paths for digesting.
- `Load` strictness unchanged for root unknown keys; drop-in files are strict too (§5.2); engine/output TOMLs remain lenient to the daemon (ctl schema-checks on top).
- Env expansion unchanged (`expandExtraPaths`).

### 5.2 `engines.d` merge

Precedence (lowest to highest): system drop-in dir → user drop-in dir → root explicit stanzas. Directories:

1. user dir: `$XDG_CONFIG_HOME/voicego/engines.d` (if `$XDG_CONFIG_HOME`/HOME resolvable).
2. root sibling: `filepath.Join(filepath.Dir(rootPath), "engines.d")`; skip if it resolves to the same directory as (1).

For each dir (if it exists): must be a directory, not group/world writable (`mode & 0o022 == 0`); the dir itself may be a symlink whose resolved dir is checked. Iterate `*.toml` sorted by filename. For each file: must be regular, `mode & 0o022 == 0`, size cap 64 KiB; decode with strict unknown-key check into a wrapper struct:

```go
type dropIn struct {
    Engines struct {
        Engine []config.EngineSpec `toml:"engine"`
    } `toml:"engines"`
}
```

Reject if `md.Undecoded()` non-empty, if any table other than `engines`/`engines.engine`, if `len(Engine) != 1`, if `Engine[0].Name == ""` or `Engine[0].Name != strings.TrimSuffix(filename, ".toml")`, or if name fails the engine-name grammar (mirror discovery). Duplicate names within the same dir are fatal `ConfigError` with both file paths.

Merge: collect drop-ins in order; a root `[[engines.engine]]` with the same name wins and shadows all drop-ins (WARN log; lint diagnostic listing shadowed path); a user drop-in shadows a system drop-in (lint diagnostic; WARN); duplicates remaining → fatal. Result: merged `Root.Engines.Engine` list (root entries first in existing order, then drop-in entries ordered by dir precedence then filename), with provenance recorded on each engine entry for `plugin info/list`, `ctl show`, and `voicegod -lint`. Zero-engine check counts merged entries. `[engines]` global keys remain root-only; a drop-in that changes plugin_dir/recovery is rejected.

### 5.3 Validation levels

| Level | Entry point | Checks | Spawns/audio |
|---|---|---|---|
| Fast static | `configedit.Validate` (`config.Validate` + schema + drop-ins) | load overlay; root schema/unknown keys; types/ranges/enums via schema; endpoint IDs; includes exist; engine config TOML syntax + manifest `config_schema`; drop-in grammar; v2 `config.Validate(..., nil, nil, logger)`; zero-engine check; default engine refers to a configured enabled engine? (if strict) | no |
| Deep | `internal/lint.Run(ctx, Options)` | all of the above plus supervisor boot path: binary discovery, strict/warn exclusions, `EnsureReady`/catalog validation, default engine/language/voice resolution, global defaults, missing-binary diagnostics; 30 s budget | spawns configured engines with staged configs; no transports, no sinks/audio |
| Daemon reload | `voicegod` SIGHUP | loads real files, merges effective config with old non-reloadable values, validates, prepares engines, commits | spawns new engines; no sinks reopen |

Legacy configs without `[engines]` cannot be validated with nil registries; fast validation returns a diagnostic "legacy config: full validation requires `voicegod -lint` (or add an [engines] section)". v2 configs (the 2.7 default and release config) validate fully.

### 5.4 Engine config schema checking

Given engine name → config file path → manifest metadata (see §8.1; from ledger/bundle, core metadata dir, or none):
- parse file TOML leniently; if manifest has `config_schema` v1: for each key not in schema and `additional_keys == false` → diagnostic error; missing required key with no default → error; values type/range/enum/pattern checked → error/warning; nested keys via dotted field keys; `table` fields validated recursively if subfields listed, else any table accepted.
- if no schema: only TOML syntax and existing-value type checks for edits; `validate` reports "no schema metadata for engine <name> (generic checks only)" as info.
- manifest metadata lookup order: ledger `$XDG_STATE_HOME/voicego/plugins/<name>.json` → active bundle `<plugins>/<name>/<active>/plugin.json`; then core metadata directories: `$PREFIX/share/voicego/engines/<name>/plugin.json` (prefix derived from `/proc/self/exe`: `../share`), `/usr/local/share/voicego/engines/<name>/plugin.json`, `/usr/share/voicego/engines/<name>/plugin.json`. First valid manifest wins; validate its schema.

### 5.5 `internal/lint` extraction

```go
package lint

type Options struct {
    RootPath   string
    Overlay    config.Overlay   // candidate bytes; nil = disk
    Timeout    time.Duration    // default 30s
    Logger     *slog.Logger
    // WorkDir for staged engine configs; default $XDG_RUNTIME_DIR/voicego or state tmp.
}
type Result struct {
    Loaded      *config.Loaded
    Diagnostics []Diagnostic    // severity, path, message
    Defaults    ResolvedDefaults
    Engines     []EngineReport  // name, state, excluded, resolved path, voices count
}
func Run(ctx context.Context, opts Options) (*Result, error)
```

Implementation: move `lintConfigWithLogger` logic from `cmd/voicegod/lint.go` into `internal/lint`; imports only `internal/config`, `internal/plugin` (engine host), `internal/engine` helpers; never `internal/sink`, `internal/dispatch`, `internal/transport`. Candidate engine config bytes from `Loaded.EngineBytes` are written to 0600 temp files under an owned 0700 staging dir (unique per run, removed via defer) and `EngineSpec.ConfigPath` points there; the real `config` path is still reported in diagnostics. `cmd/voicegod/lint.go` builds `Options{RootPath: path}` and prints the result exactly as today (same exit codes/messages where practical). `voicego ctl validate --deep` calls `lint.Run` in-process with overlay. Note: `enginetest`/engine host code is pure Go; linking `internal/plugin` into `voicego` must keep `CGO_ENABLED=0` working (verify in gate).

---

## 6. Read-only SSIP client

### 6.1 Connection and transcript

- Resolve socket: from effective config `[transports.unix].path` (env-expanded), cross-checked with `runtime.json.transport.unix_socket` when runtime belongs to the target config; if unix transport disabled/unconfigured → live view unavailable (offline status still printed).
- `net.DialTimeout("unix", path, 500*time.Millisecond)`; set overall deadline 2 s; `bufio.Reader`/`Writer`; max line 64 KiB, max response lines 10000 (bounded; excess → error).
- Transcript (text framing): write `HELLO\n`; read greeting/reply; then each query sequentially, reading until the final line matching `^(\d{3}) ` (three digits + space) for the verb; `X-*` verbs use their codes (`281`, `282`, `283`, `284`, `250`, `249`, `247`, `200`/`210`/etc. for GET). Accept `200`-class; treat 4xx/5xx as a per-verb error with the raw message sanitized for display. End with `QUIT\n` and close (also close on timeout/error; `defer conn.Close()`). Ignore `SET`-style replies because those verbs are never sent.
- **Allowlist constant** (only these verb strings may be written):

```go
var readOnlyVerbs = map[string]bool{
  "HELLO": true, "QUIT": true, "BYE": true,
  "X-CAPABILITIES": true, "X-ENGINES": true, "X-LANGUAGES": true, "X-VOICES": true,
  "LIST": true,            // only with allowed args: OUTPUT_MODULES, MODULES, SYNTHESIS_VOICES
  "GET": true,             // only allowed params: OUTPUT_MODULE, LANGUAGE, VOICE, RATE, PITCH, VOLUME, PUNCTUATION
}
```

`LIST` and `GET` are dispatched with an argument check (anything else refused locally); no `SET`, `SPEAK`, `CHAR`, `KEY`, `SOUND_ICON`, `STOP`, `CANCEL`, `PAUSE`, `RESUME`, `BLOCK`, `HISTORY`, `LIST CLIENTS` and no unknown verbs. Unit tests assert the writer cannot emit anything outside the allowlist.
- Parsing: reuse code constants/line parsers where practical; do not import `internal/server`. Keep a small parser in `internal/ssipclient` (status code classification, continuation line assembly for `X-CAPABILITIES`, engine lines `name enabled [default]`, output modules list, synthesis voices, `X-VOICES` lines, `X-LANGUAGES` lines). `HELLO` reply code/format verified against current daemon tests; capability version line gives daemon version.

### 6.2 What live data is used for

| Query | Used by | Notes |
|---|---|---|
| `X-CAPABILITIES` | `status`, `show --live` | daemon version, framing, transports, engine list; no new fields required |
| `X-ENGINES` | `engine list`, `status`, `show live` | includes DEAD and never-spawned-lazy; EXCLUDED hidden (same as wire); default marker |
| `LIST OUTPUT_MODULES` / `LIST MODULES` | `status`, `engine list` | engine-name list as seen by legacy clients |
| `X-VOICES [engine]` | `voices [engine]`, `show live`, `status` | empty for lazy/dead; never spawns; catalog metadata (name, language, variant, gender) formatted as emitted |
| `X-LANGUAGES`, `LIST SYNTHESIS_VOICES` | `voices`, `status` | live language/voice tables |
| `GET OUTPUT_MODULE|LANGUAGE|VOICE|RATE|PITCH|VOLUME|PUNCTUATION` | `show live` ("new session defaults") | session negotiated from server defaults at HELLO |

There is **no** "GET ENGINES" SSIP verb; `ctl` maps its engine query to `X-ENGINES`/`LIST OUTPUT_MODULES` and never invents a verb. Live views are read-only; runtime session parameters set by clients (`SET`) are shown as effective defaults for a new session, not persisted settings.

### 6.3 Merge and labeling

`ctl status` composes:

- **Files:** target config path, digest, validation summary, configured engines (root/drop-in provenance), endpoints, defaults.
- **Runtime:** from verified `runtime.json` — pid, exe, uptime, generation, active config path/digest, engine states/pids/resolved paths, last_reload outcome/errors/restart-required, mTLS reload status. Verify identity before displaying as live; if identity check fails, show "stale runtime.json (pid …), daemon not verified".
- **Live SSIP:** connected daemon view as above; if unreachable/mTLS-blocked/unix-disabled, omit with explicit reason (never fail the command; exit code for `status` is 0 when files valid, even if daemon is absent; `--require-live` makes absence exit 4).
- **Pending changes:** if files load and `Digest(files) != runtime.config_digest`, print "config files differ from running daemon (`voicego ctl reload` to apply; restart-required keys may remain)". If files fail fast validation, print diagnostics + "daemon still running previous config" (from runtime).

---

## 7. Daemon runtime state and SIGHUP reconcile

### 7.1 `runtime.json` schema (schema_version 1)

```json
{
  "schema_version": 1,
  "pid": 23456,
  "exe": "/usr/bin/voicegod",
  "start_time_ticks": 123456789,
  "boot_id": "7c4e…",
  "uid": 1000,
  "config_path": "/home/u/.config/voicego/voicego.toml",
  "config_digest": "sha256:…",
  "loaded_dropin_dirs": ["/home/u/.config/voicego/engines.d"],
  "search_dirs": ["/home/u/.local/share/voicego/plugins", "/usr/local/libexec/voicego", "/usr/libexec/voicego"],
  "generation": 3,
  "started_at": "2026-12-22T12:00:00Z",
  "updated_at": "2026-12-22T12:00:05Z",
  "transport": {"unix_socket": "/run/user/1000/voicego/voicego.sock"},
  "engines": [
    {"name": "espeak-ng", "state": "ready", "pid": 23457,
     "resolved_path": "/usr/libexec/voicego/voicego-engine-espeak-ng",
     "load": "eager", "output_module": "", "fingerprint": "sha256:…"}
  ],
  "last_reload": {
    "generation": 3,
    "requested_at": "2026-12-22T12:00:04Z",
    "finished_at": "2026-12-22T12:00:05Z",
    "outcome": "accepted_with_warnings",
    "changed": ["engines.replaced:rhvoice", "defaults.engine"],
    "errors": [],
    "warnings": [{"path": "engines.engine[rhvoice]", "message": "validate=warn: excluded"}],
    "restart_required": ["server.log_level"],
    "restart_required_files": [],
    "mtls": {"outcome": "unchanged"}
  }
}
```

- `outcome` enum: `accepted`, `accepted_with_warnings`, `rejected`. `state` engine enum reuses existing supervisor states (`discovered/registered(ready?)` — record the public `State.String()`; if `State` has no string, add one additive). `changed[]` entries are stable tokens (`engines.added:<n>`, `engines.removed:<n>`, `engines.replaced:<n>`, `engines.kept:<n>`, `engines.excluded:<n>`, `defaults.<key>`, `engines.plugin_dir`, `engines.d:+<path>`, etc.).
- **Writer:** after boot (listeners bound and engines prepared) write with temp file in same dir `.runtime.json.tmp-<rand>`, mode 0600, fsync, rename, fsync dir; on every reload completion (before/after releasing reload state) rewrite; on graceful shutdown remove (best-effort, only if content still our pid+starttime); on crash stale file remains and identity verification rejects it. Parent dir `$XDG_RUNTIME_DIR/voicego` (0700; systemd `RuntimeDirectory`); if `XDG_RUNTIME_DIR` is empty/unusable use `$XDG_STATE_HOME/voicego/run` (0700). One runtime file per runtime dir: two concurrent daemons sharing a runtime dir overwrite each other's status; test daemons use isolated XDG_RUNTIME_DIR; documented limitation.
- **Digest:** `config_digest` = `sha256("voicego-config-digest-v1\n" || for each input sorted by resolved path: resolved_path || 0 || sha256(file bytes) || "\n")` over root, every loaded `engines.d` file (existing ones actually merged, including shadowed ones? include all readable drop-in files considered plus shadows for change detection), every `[[include.output]]` file, and every configured engine `config` file (missing file → marker `missing`). The same function lives in `internal/config` (`DigestInputs(loaded)`) and is computed from the overlay-loaded view by ctl.

### 7.2 SIGHUP worker

- Keep existing `startSIGHUPHandler` signal handling and mTLS cert reload (returns whether enabled). Add a buffered `chan struct{}` (cap 1) + `pending` atomic/flag owned by a single `reloadWorker` goroutine started after boot and stopped on shutdown ctx. On SIGHUP: non-blocking send to trigger channel; if a reload is in progress, worker marks pending and runs exactly one more pass after finishing (coalescing). Never run reload work in the signal goroutine; never hold locks during spawn.
- Per pass: run existing mTLS cert/revoked reload independently; run config reconcile with a context bounded by shutdown cancellation plus internal timeouts; record both in `last_reload` even if config reconcile rejected (write runtime.json once at end). SIGHUP during shutdown ignored.
- Reload operation state enum: `ReloadIdle`, `ReloadValidating`, `ReloadPreparing`, `ReloadCommitting` (synchronous pointer swap), terminal outcomes recorded in `runtime.json`; any error before commit → `rejected`, old runtime unchanged, staged resources cleaned. A reload that detects no config change still completes: generation increments, outcome accepted, `changed: []`, digest unchanged.
- **Coalescing + cancelling:** worker context derived from daemon shutdown; POSIX signals of another reload while preparing set pending; shutdown cancels preparation, kills staged new engine processes (kill by owned pid/pgid only via existing supervisor shutdown mechanics), removes staged temp configs/runtime dirs, does not commit.

### 7.3 Effective config merge and classification

1. Record `old` effective config (root + engine stanzas + includes + defaults + routing) currently in effect. Reload always loads from `configPath` recorded at boot (not re-discovered default path).
2. Load candidate with `config.Load(ctx, configPath)` (which reads drop-ins and includes from disk); if load fails → rejected with error path/message (as `FieldError` style), unchanged.
3. Classify differences using schema classes: build `restart_required[]` (root key paths whose value changed and class=restart; files whose content changed and class=restart, e.g. output includes/config files; include set changes list paths) and `restart_required_files[]` (output files/endpoint files changed/added/removed). `[mtls]` structural key changes are restart-required; cert file content changes are handled by mTLS reload and not a config error.
4. Build **effective candidate** = old effective config with reloadable parts replaced by candidate: `[engines]` global keys + merged engine stanza list (root + candidate drop-ins), `[defaults]`, engine config paths/bytes (read through candidate; for engine config files read from disk as loaded), engine output_module overrides. Keep old `[server]`, transports, `[ssip]`, `[mtls]`, `[[include.output]]` set and old output config contents for validation. If candidate changed an include/output file, record restart-required and validate against old includes (so `defaults.output_module` pointing to a new endpoint fails validation with a precise error; user must restart).
5. Validate effective candidate: `config.Validate(ctx, effectiveLoaded, nil, nil, logger)` (v2; legacy runtime config with no `[engines]` cannot live-reload engines → reload is rejected with "relaunch required for legacy config" unless candidate is unchanged; classification can still report restart-required; simplest: reject reload with a clear "legacy configuration: restart voicegod to apply changes" if effective config lacks `[engines]` and any reloadable change exists. Boot uses existing behavior.) plus schema checks and `defaults.engine` must name an enabled configured engine if non-empty (v2 validation may not check; ctl/deep lint check too; add reconcile check: if `defaults.engine` non-empty and not in desired enabled set → treat as validation error? At boot existing behavior default resolution may fall back; check `engin`? Keep consistent with boot: existing boot may allow default not in configured set? config.Validate v2 may check defaults engine reference; if not, add reload check: unresolved non-empty default → rejected with FieldError `defaults.engine`). Zero listed-engine rule: desired listed engine set (configured enabled engines after strict/warn preparation) must be non-empty; if the candidate would yield zero, reject (matches boot's zero-configured fatal).
6. Compute desired engine inputs: for each merged stanza in effective candidate with `enabled != false`: discover binary (respecting candidate `[engines].plugin_dir` + existing search dirs), compute fingerprint, load engine config bytes from candidate file (or none). Disabled stanzas are absent from desired set. EXCLUDED is not a config state; it is derived from failed preparation with warn.

### 7.4 Supervisor reconcile

```go
// internal/plugin (sketch)
type DesiredEngine struct {
    Name        string
    Load        LoadMode        // eager | lazy
    Validate    ValidateMode    // strict | warn
    ConfigPath  string          // logical path as configured
    ConfigBytes []byte          // snapshot bytes to stage; nil if no config
    OutputModule string
    Binary      Discovered      // resolved binary pinned; missing -> error
    Fingerprint string          // path+stat identity + config sha + load + validate
}

type Plan struct {
    Keep    []string
    Add     []DesiredEngine
    Replace []DesiredEngine   // old exists with different fingerprint
    Remove  []string          // current listed/excluded names absent from desired
    Retry   []DesiredEngine   // currently EXCLUDED names (re-attempt)
}
func (s *Supervisor) PlanReconcile(desired []DesiredEngine) (*Plan, error)
type Prepared struct { /* staged eager instances per name, excludedWarnings, ... */ }
func (s *Supervisor) Prepare(ctx context.Context, plan *Plan) (*Prepared, error)
func (s *Supervisor) Commit(prep *Prepared) *Retired  // atomic map/snapshot swap; no fallible I/O
func (s *Supervisor) Retire(ctx context.Context, r *Retired) // background drain+shutdown; tracked by Supervisor wg
```

- **Generation handles.** Replace `plugins map[string]*enginePlugin` internals with per-name current `*generation` (spec, resolved binary, staged config temp path, pid, client, catalog, state, runtime socket dir). A prepared replacement for the same name lives beside the old generation in a staging list; `Commit` swaps the current pointer under `mu`; `EnsureReady`/`KickSpawn`/`Catalog`/`State`/`IsExcluded` read the current generation under lock or from snapshot. Old generation moves to the retirement set; its `Client` stays usable in already-running dispatch workers.
- **Pinned binary + staged config.** Spawn uses `Discovered.ResolvedPath` and a staged copy of `ConfigBytes` written to a 0600 temp file in a per-generation 0700 dir under `$XDG_RUNTIME_DIR/voicego` (or state fallback); `VOICEGO_PLUGIN_CONFIG` points to the staged file; the original config path is retained for diagnostics. Staged files live for the generation lifetime and are removed on process shutdown. This prevents a daemon reload from starting a plugin against config bytes different from the validated ones.
- **Per-generation sockets/runtime dirs.** go-plugin runtime dir allocation must isolate concurrent old/new generations of the same name (unique subdir or socket names per generation); existing `runtimePluginDir` shared lock model must tolerate multiple generations. Release on generation shutdown. Test old+new running simultaneously.
- **Prepare:** for each Add/Replace/Retry with `Load == eager`: allocate generation, spawn bounded by existing handshake/startup timeouts, validate handshake `EngineInfo.name == desired.Name` (mismatch = prepare failure), fetch catalog, run existing catalog validation/warmup path. Failure: `Validate == strict` → abort whole Prepare (stop all staged generations of this pass, cleanup, return error); `Validate == warn` → drop the staged generation and mark name `EXCLUDED` in the prepared result (with warning). Discovery missing binary: strict failure rejects; warn → EXCLUDED warning. Lazy Add/Replace/Retry: build spec only; no spawn; for Replace, old generation retires at Commit (if running). Keep: untouched (no spawn/restart; state/catalog/recovery timers preserved).
- **Commit:** under supervisor lock: replace current map with kept generations + staged ready generations + registered lazy specs + excluded markers; old generations removed from map into retired set; build new directory view (sorted listed names = current generations excluding EXCLUDED, catalogs as cached; EXCLUDED hidden). Return retired set atomically. No errors possible after Prepare (all fallible work done); memory-only maps.
- **Retire:** for each retired generation: mark retiring so `EnsureReady` never returns it (new acquisitions go to new generation or fail unknown); track active streams: wrap each generation's client in a tracked client adapter whose `Synthesize` increments an atomic counter and decrements when the returned stream reaches terminal (EOF/error) or `Cancel` completes; wait until count is zero or `reloadDrainGrace` (5 s constant) expires; then call the existing bounded generation shutdown (cancels active streams via normal shutdown semantics, kills owned process group, releases socket dir, removes staged config and retired map entry). Retire goroutines run under Supervisor wg; daemon shutdown cancels their context and waits (existing shutdown grace rules). Race note: a worker may obtain the old client from `EnsureReady` just before Commit but not yet call `Synthesize`; tracked counter starts only at `Synthesize`, so Retire could stop the process first → that request fails with the normal engine-dead/stream error, not a crash; mitigate by counting acquisition in the wrapper (`EnsureReady` returns a client whose first `Synthesize` pins an acquisition count; add an immediate decrement on Synthesize error; Retire still has the 5 s grace as fallback). Document this window; tests assert no daemon panic/leak.
- **Restart events during reload:** if a current engine crashes while a reload is preparing, existing recovery machinery handles old generations; a staged generation that fails strictly is cleaned. Commit swaps regardless (state machine owns per-generation crash mailboxes, ADR-0014 fencing).
- **Supervisor Boot:** unchanged for callers; internally may reuse Reconcile with empty old set, keeping existing `-lint` behavior; `Engines()`/`Healthy()`/`ReapStaleRuntimeDirs` signatures preserved (additive helpers only).

### 7.5 Runtime snapshot in server and dispatch

- Add to `internal/server`:

```go
type RuntimeSnapshot struct {
    Defaults      config.DefaultsSection
    DefaultEngine string
    Engines       EngineDirectory // immutable directory view for this generation
}
// Server holds atomic.Pointer[RuntimeSnapshot] (initialized in New); reads use s.snapshot().
func (s *Server) SwapRuntimeSnapshot(RuntimeSnapshot) // called by reload at Commit
```

Convert every `s.srv.defaults` / `s.srv.defaultEngine` read in `internal/server/session.go` to a snapshot read taken once at command start (verified sites include the session constructor defaults, `GET` defaults around lines 256/281-283, catalog/defaults branches around 1899/1923-1927, `effectiveEngineName` 2399-2400, `resolveCurrentCatalog` 2424, `cmdXEngines` default marker 2554; grep `srv.defaults`/`srv.defaultEngine` after implementation to ensure none remain unsynchronized). `s.engines` becomes `snapshot.Engines` through a helper; `EngineDirectory` methods already thread-safe via cached snapshot — construct a fresh directory view per commit. `caps` remains immutable except engine list lines are already computed live via `engineNames()`.
- `internal/dispatch`: `Router`/`streamHealth` unchanged; `Defaults` and `engineOutputs` read via an atomic snapshot owned by dispatcher (`atomic.Pointer[dispatchSnapshot]` or `sync.RWMutex` with request-start copy); add `func (d *Dispatcher) UpdateDefaults(Defaults)` called under the reload commit ordering (supervisor commit → server snapshot swap → dispatch defaults update; requests started concurrently may observe old or new consistently; document linearization point = server snapshot swap). `sinkroute.go` reads snapshot once per routing decision. `EnsureReady` goes through Supervisor current generation; existing worker clients stay valid until retired. `RestartOnWedge`/`RestartOnWedgeClient` apply to the current generation; wedge restart of a retired generation is a no-op/ignored.
- **Sessions:** pinned engine name absent from the new snapshot falls back to new `Defaults.Engine` for effective-engine verbs/request defaulting without mutating the session pin; if the engine later reappears, the pin applies again. Queued requests for a removed engine fail through `EnsureReady` with the existing unknown-engine error path; in-flight streams continue on the retired process within drain grace. Defaults changes apply to new sessions and omitted request fields; explicit session settings are untouched.
- **Shutdown:** reload worker joined before supervisor shutdown; retirement goroutines tracked and joined; staged temp dirs removed.

### 7.6 Reload delivery and verification (`internal/ctlrt`)

```go
type RuntimeFile struct { /* decoded schema 1, strict unknown fields ignored */ }
func ReadVerified(paths xdg.Paths, euid int) (*RuntimeFile, error) // read O_NOFOLLOW, mode &0o022==0, regular, owner
func VerifyProcess(rt *RuntimeFile, euid int) error // /proc/<pid>/exe, /proc/<pid>/stat starttime, boot_id, uid
func SendReload(rt *RuntimeFile) error             // syscall.Kill(pid, syscall.SIGHUP) only after Verify
func WaitReload(ctx context.Context, rtPath string, baselineGen uint64, requestedAt time.Time) (*ReloadRecord, error)
```

- Verification failures (stale pid, starttime/exe/boot_id mismatch, uid mismatch, missing `/proc`, unreadable runtime): no signal, print reason, exit 4 for `reload`; use exit 5 state conflict if config path mismatch? Spec: config path mismatch is state conflict (exit 5) since daemon is running a different config; not-running is exit 4.
- Wait loop: poll runtime.json every 50 ms up to `--wait` (default 10 s); done when `generation > baseline` (baseline read pre-signal) and `last_reload.generation == generation`; print table/JSON; outcome accepted/accepted_with_warnings → exit 0 (warnings printed), rejected → print errors/restart-required, exit 3; timeout → exit 4.
- `reload` flags: `--wait DURATION`, `--config` (must match runtime config_path), `--json`, `--no-wait` (send only; cannot report outcome; exit 0 after verified send). `--no-wait` prints "reload requested; check `voicego ctl status`".
- **Auto-reload relevance** (after plugin command, §8.11): verify runtime; relevant if the config/drop-in/plugin directory changed is referenced by runtime (`loaded_dropin_dirs` contains drop-in dir for drop-in effects; or root config stanza for engine name exists and `search_dirs` contains the bundle plugin root for binary effects). If relevant: send verified SIGHUP and wait (default 10 s, `--wait`); report outcome and map to exit code (plugin operation succeeded but reload rejected → exit 3 with both messages; plugin files stay, user can fix and reload). `--no-reload` skips; irrelevant daemon prints "running daemon uses <config> and does not see this change; run `voicego ctl reload --config <path>` or restart it". If daemon absent: no signal, exit 0, print "plugin installed; voicegod not running".
- **systemd:** add `ExecReload=/bin/kill -HUP $MAINPID` to `contrib/systemd/voicegod.service` (and any system unit); document `systemctl --user reload voicegod.service`. Unit's `ProtectHome=read-only` unchanged; runtime dir already `RuntimeDirectory=voicego`.

### 7.7 Failure matrix — reload

| Condition | Detection | Result | State changes |
|---|---|---|---|
| config TOML syntax error / unknown root key | Load candidate | rejected (exit 3 for ctl) | generation++, last_reload errors, old runtime unchanged |
| effective config validation fails (e.g. new default endpoint not loaded) | Validate merge | rejected | unchanged |
| zero listed engines | desired set empty | rejected | unchanged |
| strict engine missing binary / handshake / catalog / name mismatch | Prepare | rejected | staged cleaned, old runtime unchanged |
| warn engine fails prepare | Prepare | accepted_with_warnings | name EXCLUDED (hidden), others applied |
| valid reloadable change | Prepare+Commit | accepted | snapshots swapped, generation++, retirement background |
| restart-required-only change | classification | accepted (no live change), `restart_required[]` populated | generation++ |
| mTLS cert invalid | mTLS reload | logged + `last_reload.mtls` error; config reconcile still applies | config part independent |
| SIGHUP during reload | worker channel+flag | one pending pass after current | coalesced |
| SIGHUP during shutdown | ctx cancelled | ignored/cancelled; no commit if before Commit | staged cleaned |
| reload timeout from ctl | generation unchanged | exit 4 (daemon may be busy/hung; status still readable) | — |

---

## 8. Plugin distribution

### 8.1 Manifest schema 1 (additive over prior report §4.1)

Keeps all prior fields and rules. Normative additions/clarifications:

- **`engine`** = engine id/SSIP module name; grammar `[A-Za-z0-9][A-Za-z0-9._-]*`, ≤64 bytes, equals binary suffix `voicego-engine-<engine>`, installed drop-in/stanza name, and handshake `EngineInfo.name`. Preflight verifies handshake name; daemon/directory treats a handshake mismatch as engine load failure (EXCLUDED under warn / error under strict).
- **`voices`** (optional, advisory only):
  ```json
  "voices": {
    "mode": "enumerated",
    "items": [
      {"name": "anna", "language": "ru", "variant": "female", "gender": "female", "requires": ["voice-data"]},
      {"name": "default", "language": "en"}
    ]
  }
  ```
  `mode`: `dynamic` (items may be omitted/partial; catalog only known after spawn) or `enumerated`. `requires` references `runtime.requirements[].id`; availability is derived from requirement satisfaction and shown by `plugin info`/`ctl voices` as "declared, requires <req>". Never served over SSIP; `ListVoices` RPC stays authoritative (SSIP `X-VOICES` reflects live daemon catalog).
- **`config_schema`**: §3.3. Template conformance enforced at preflight.
- **Model extension point:** `runtime.requirements[]` entry `kind: "model_dir"` already in schema 1; add optional fields `format`, `config_key`, `default`, `size_hint` (bytes integer), `license_url`, `hint_url` (existing). 2.7 only reports these in `plugin info`/preflight; no downloader. Future model-pack catalog: separate signed document (e.g. `model-index.json`, schema 1, `models{id:{versions{...}}}` referencing requirement ids and signed hashes) and `voicego plugin model` commands; the manifest shape is the stable extension point.
- **Files/size limits:** keep prior limits; set concrete constants in `internal/pluginmgr`: max archive compressed 256 MiB, max extracted 2 GiB, max files 4096, max single file 512 MiB, path length 255 bytes/component, 1024 bytes full; modes strictly `0644`/`0755`; license file rule retained (`*-LICENSE.txt`, include `LICENSE`/`COPYING` variants? prior says at least one non-empty `*-LICENSE.txt`; keep rule and document).
- Signature envelope unchanged: `plugin.json.sig` JSON `{"key_id","sig"}` base64 ed25519 over `"voicego-plugin-manifest-v1\n" || plugin.json bytes`.

### 8.2 Catalog and trust

- Default catalog URL (compiled constant in `internal/pluginmgr/catalog`): `https://github.com/Ravino/voicego/releases/download/plugin-catalog/plugin-index.json`; signature URL = URL + `.sig` (or asset `plugin-index.json.sig` same release). The `plugin-catalog` release is a fixed rolling release tag maintained by project CI; URL never changes. No GitHub API calls.
- Schema from prior report §4.2 (`schema_version`, `generated_at`, `plugins{name:{engine, display_name, description, source_repo, publisher_key, versions{ver:{plugin_version, engine_protocol, min_voicego, assets[{variant,os,arch,url,sha256,size}]}}}}`). Assets in 2.7: `os=linux`, `arch` in Linux GOARCH names (`amd64`, `arm64`), `variant` free label (`distro`/`bundled`/`native`), archive `.tar.gz` only. Entries with unsupported archive suffix are skipped with a message. `url` must be absolute HTTPS (http only for loopback tests); redirects limited (≤5, HTTPS only); SHA-256 + size pinned from catalog.
- Trust chain: embedded project keys keyed by `key_id` (`internal/pluginmgr/trust`, generated from project release key material; multiple overlap keys for rotation) → verify `plugin-index.json.sig` over `"voicego-plugin-index-v1\n" || bytes`; custom `--index URL|PATH` requires `--trust-key FILE` (JSON or PEM public key envelope; CLI supports `{"key_id","public_key"}` base64 ed25519 and raw 32-byte hex/base64) unless `VOICEGO_PLUGIN_INDEX` + `VOICEGO_PLUGIN_TRUST_KEYS` is set (tests/mirrors; still required). Catalog entry `publisher_key` verifies bundle `plugin.json.sig`; local `--file` bundle verifies against embedded keys if `key_id` matches, else requires `--trust-key`; `--allow-unsigned` explicit with warning and ledger `"signed": false`, never accepted for catalog installs unless flag also given.
- Cache: on successful catalog fetch write verified bytes+sig to `$XDG_CACHE_HOME/voicego/catalog/plugin-index.json{,.sig}` (atomic, 0600 dir 0700); `--offline` uses cache and re-verifies signature. `search/list/info --available` without `--offline` uses cache if < 24 h old? Simpler: always fetch unless `--offline`; network failure falls back to cache with notice if cache verifies. No tokens.

### 8.3 CLI surface

Global: `--json`, `--quiet`, `--color=auto|never|always`, `--config` (ctl), `--help`, `version`. Exit codes per ADR §2.7 (0–5, unified).

```text
voicego ctl [console]                         # interactive when TTY, else usage
voicego ctl show [section|all|--live] [--json]
voicego ctl get <selector> [--json]
voicego ctl set <selector> <value> [--deep] [--reload [--wait D]] [--dry-run]
voicego ctl unset <selector> [--deep] [--reload] [--dry-run]
voicego ctl validate [--deep] [--json]
voicego ctl diff [--json]
voicego ctl edit <selector> [--yes]
voicego ctl engine list [--json]
voicego ctl engine add <name> [--load eager|lazy] [--validate strict|warn] [--config PATH] [--output-module MOD] [--enabled]
voicego ctl engine enable <name> | disable <name> | remove <name>
voicego ctl endpoint list|show <id> | set <selector> <value> | add <id> --kind K --path F | remove <id> [--delete-file] [--force-default NEW]
voicego ctl voices [engine] [--json]
voicego ctl status [--require-live] [--json]
voicego ctl reload [--config PATH] [--wait D] [--no-wait] [--json]
voicego ctl backups [--json] | revert [<id>] [--force] [--dry-run]
voicego plugin search [query] [--offline] [--json]
voicego plugin list [--installed] [--available] [--offline] [--json]
voicego plugin info <name> [--offline] [--json]
voicego plugin install <name>[@ver] [--file PATH] [--index URL|PATH] [--trust-key FILE]
        [--allow-unsigned] [--variant NAME] [--no-check] [--no-reload] [--wait D] [--dry-run] [--json]
voicego plugin update [<name>|--all] [--check] [--version V] [--index ...] [--trust-key ...]
        [--no-check] [--no-reload] [--dry-run] [--json]
voicego plugin remove <name> [--purge] [--no-reload] [--json]
voicego plugin rollback <name> [--no-check] [--no-reload] [--json]
```

- `engine add`: appends a root `[[engines.engine]]` block (root entry wins over drop-ins; that is intentional); if a drop-in for the name exists, warn that the root stanza shadows it; if an engine with the name already exists in root → state conflict exit 5. `engine remove` removes the root block only; if governed solely by a drop-in, refuse (exit 5) with hints `voicego plugin remove <name>` or `voicego ctl engine add <name> ...` to create a shadowing root entry first. `engine enable/disable`: if root stanza exists set `enabled`; if only drop-in exists, refuse (exit 5) and instruct `voicego ctl engine add <name> ...` (root override) or `voicego plugin remove/install`. Console uses the same rules.
- `endpoint add/remove/set` per §3.4; `show` lists file path, keys, and whether current `[defaults].output_module`/engine overrides reference it; notes restart-required.
- `show` default is merged view (files + runtime + live if available) with source labels; `--section` filters; `--json` stable schema with fields `{value, source, reload_class, description, modified}`.
- `plugin list`: ledger entries + unmanaged discovered `voicego-engine-*` binaries + root-config engines not backed by a plugin, config/drop-in state, active version, previous retained version, `restart_pending` info (if runtime digest differs), broken state. Does not execute plugins.
- `plugin info`: manifest metadata, requirement satisfaction (using filesystem checks: system libs via `ldconfig`-free probe? use `runtime.requirements` checks: bundled path exists/hash, configured path exists, system package hints printed but no package manager invocation; system library check by looking in `/usr/lib*`/`/lib*`/`LD_LIBRARY_PATH`? keep coarse: bundled/configured/data path existence; system package names are hints), declared voices, config schema summary, paths, license files, governing root/drop-in entry, ledger, source provenance.
- `plugin search`: substring/tag match over display_name/description/tags/engine, prints latest compatible version; `--available` list in `list`. `--offline` cache only.
- `plugin install`: see §8.4.
- Interactive confirmations: destructive operations (`remove --purge`, `revert --force`, unsigned install) prompt on TTY; `--yes`/`--force` accept; non-TTY requires flags (never hang).
- `--dry-run` performs resolution/verification partially? For install: fetch catalog, verify signature, download/verify asset (or at least resolve URL/hash), parse manifest, compute plan, no XDG writes beyond cache download; prints files/actions. For ctl set: plan+validate, print diff, no write.

### 8.4 Bundle installation transaction (install/update/rollback)

Journal file `$XDG_STATE_HOME/voicego/plugin-journal.json` schema 1, under `mutation.lock`; config effects use `configedit` transaction (nested under the same lock; configedit must support an already-held-lock option or plugin manager calls plan/validate/apply-committing within the same lock to avoid deadlock). Design: plugin manager holds lock; calls `configedit` internal commit helpers without re-locking (`ApplyLocked`).

States (`plugin-journal.json.state`): `RESOLVING` (not yet journaled; only cache downloads), `STAGED`, `ACTIVATING`, `FINALIZING`; ledger entry status `pending` while journal active.

1. **Resolve/verify:** short name → catalog (fetch/verify/cache or `--offline` cache) → select version (latest compatible unless `@ver`/`--version`; refuse downgrade unless explicit) → pick asset for `linux/<GOARCH>` and variant preference (`bundled` vs `distro` preference configurable; default prefer `bundled` when present? Prior report tries compatible variants; define default order: `bundled`, `distro`, `native`, then others; `--variant` overrides; requirement preflight may veto and try next) → download to `$XDG_CACHE_HOME/voicego/downloads/<sha256>.part` with size cap and timeout; hash streamed; rename to `<sha256>`; or use `--file` local bundle copy (verify free space, size caps). If URL fetch fails, operational error exit 1. Verify `plugin.json.sig` against catalog `publisher_key`/trust key; verify schema/compat (`engine_protocol.major == 1`, `min_minor <= host minor`, `min_voicego <= voicego version`; host protocol minor from SDK/contract constant) — failure exit 3.
2. **Stage/extract:** create `$XDG_DATA_HOME/voicego/plugins/.staging/<rand>/` (0700), extract `.tar.gz` with the safe extractor (§8.6), verifying every file's sha256/size/mode against manifest `files` and rejecting unlisted/duplicate/links/special/traversal; require `plugin.json`/`plugin.json.sig` present and exact bytes match; require the binary `voicego-engine-<engine>` in files with mode 0755; license rule; verify template listed.
3. **Preflight:** check hard `runtime.requirements` satisfied (bundled path inside staged dir verified, data/model path configured/existing, system library check coarse; missing hard req → exit 4 with package hints); optional missing → warning. Parse the manifest `engine_defaults.config_template` and check it against `config_schema` (always; no process spawn). Seed decision: install writes `$XDG_CONFIG_HOME/voicego/engines/<name>.toml` only if absent; conformance and preflight always use the template config, never an operator-modified existing config. Conformance: refactored `enginetest.CheckBinaryContext` (§8.5) spawning the staged binary with the template config copied to a 0600 temp file via `VOICEGO_PLUGIN_CONFIG`; bounded (default 60 s; handshake, `EngineInfo.name == engine`, catalog, validate, synth/cancel/shutdown per existing kit); failures → exit 4, cleanup staging. `--no-check` skips process execution entirely (template/schema and manifest checks still run) and logs "conformance skipped"; binary executable-bit/regular-file checks still apply.
4. **Check conflicts:** existing active bundle version dir same name+version: if identical verified content → idempotent (no changes, exit 0 "already installed"); different → exit 5; existing unmanaged regular `voicego-engine-<name>` in `$XDG_DATA_HOME/voicego/plugins` root (not symlink owned by ledger) → exit 5; drop-in file for name not managed by ledger → exit 5 with path; root config already declares same engine name (user-managed): install proceeds **without** drop-in and reports root governs (including disabled); existing ledger entry active version < new etc.
5. **Plan config effects via `configedit`** (same lock): determine drop-in needed (if root stanza exists for name → none; else write `$XDG_CONFIG_HOME/voicego/engines.d/<name>.toml` with one stanza `name`, `enabled=true`, `load` from `engine_defaults.load` (default eager), `config=<abs $XDG_CONFIG_HOME/voicego/engines/<name>.toml>` (only if template/config exists or will be seeded), `validate="warn"`; no output_module); seed engine config from template if absent (0600, created flag, hash recorded). Validate effective candidate (overlay with new drop-in + seeded config + unchanged root) using configedit/lint fast (and schema). Validation failure → exit 3, cleanup staging.
6. **Commit bundle:** rename `.staging/<rand>` → `plugins/<name>/<version>/` (same filesystem; if version dir exists identical idempotent); old active version (if updating) retained as previous.
7. **Activate (crash-safe order):** write journal `ACTIVATING` (lists target version, old symlink target, config effects, created files). For first install: create activation symlink via temp symlink + `rename` (`plugins/voicego-engine-<name>` → `<name>/<version>/voicego-engine-<name>`, relative) **before** writing drop-in; then commit config edits (configedit transaction/backup/journal; it writes drop-in + seeds config); crash anywhere: plugin-journal ACTIVE state lets reconciliation finish (if drop-in committed but ledger not yet final: finalize) or roll back (if symlink created but config not committed: remove symlink, staging rollback). To keep one owner for config files, the plugin transaction's journal records the configedit backup/change IDs and expected hashes; reconciliation: inspect actual file hashes to decide finish-forward (if all config effects present and symlink points to target version and ledger pending) vs roll back (otherwise). For update: swap activation symlink atomically (temp symlink + rename); config/drop-in unchanged (unless missing drop-in and root doesn't govern? update should ensure drop-in still matches; if operator removed drop-in, leave it removed and report? define update does not recreate an intentionally removed drop-in unless `--enable`; keep simple: update leaves config/drop-in untouched; if missing drop-in and no root stanza, plugin isn't configured → after update warn and offer `voicego ctl engine add`; do not auto-enable). Wait auto-discovery requirement: install auto-configures; update of an already active plugin has drop-in. Fine.
8. **Finalize:** write ledger (`active=version`, `previous=old`, `status="active"`, `signed`, `key_id`, `source`, `installed_at`, `files`, `config_path`, `config_seeded`, `dropin_path`, `version_dir`), atomically (temp+rename); journal → `FINALIZING` → remove journal; prune older versions beyond previous; remove staging leftovers; old version dir kept for rollback. Then auto-reload (§8.11) if enabled.
9. **Failure compensation:** any failure before activation commit: remove staging dir, restore symlink old target (first install: remove symlink), roll back config effects via configedit revert/rollback using backups, remove newly created version dir if unreferenced, ledger unchanged, exit mapped code. After ACTIVE config commit but before finalize: complete forward on same error? If failure is post-activation (e.g. ledger write), attempt rollback to old (symlink+config) and report; if rollback fails leave journal for next reconcile.

**Rollback:** target = ledger `previous` version (exists and not trashed); verify bundle files still hash-match manifest; check the existing user engine config against the target manifest `config_schema` (failure → exit 3) and run full conformance against the existing config with `--no-check` opt-out (failure → exit 4); swap the activation symlink to the previous version atomically; ledger `active` and `previous` are exchanged (so rollback can toggle between the two retained versions); no drop-in/config changes; journal; then auto-reload. No previous version → exit 5. Rollback of a removed plugin is unsupported.

**Remove:** require ledger entry; write journal; remove drop-in via configedit transaction if it is the one ledger recorded and still matches managed hash (if operator edited drop-in, refuse unless `--force`, exit 5); remove activation symlink; stop? no daemon stop; move bundle version dirs (current + previous) to `.trash/<name>-<ts>/`; ledger removed unless purge; keep `<name>.toml` unless `--purge` (purge deletes config via configedit transaction with backup, even if modified? prompt/`--force`); record trash with timestamp; auto-reload (daemon hides engine, retired drain; trash deletion deferred). If root config declares the engine, remove warns the root entry remains (remove only plugin; user must use `ctl engine remove` or root edit); plugin remove never edits root.

### 8.5 Conformance runner refactor

`pkg/sdk/engine/enginetest.CheckBinary` currently takes `testing.TB`. Add an additive, test-independent runner:

```go
// pkg/sdk/engine/enginetest (additive)
type Reporter interface { Errorf(format string, args ...any); Fatalf(format string, args ...any); Helper() }
type CheckOptions struct { BinaryPath, ConfigPath, ExpectedEngine string; Timeout time.Duration; Env []string }
func CheckBinaryContext(ctx context.Context, opts CheckOptions, r Reporter) error
```

Refactor existing internals (`checkClient`, `checkGetInfo`, …) to accept a small reporter/error collector instead of `testing.TB` directly, keeping `CheckBinary(t, path, cfgPath)` behavior and messages identical for plugin authors and existing tests; add context/deadline and process-group cleanup (kill only spawned child; go-plugin Kill). `internal/pluginmgr` uses `CheckBinaryContext` with an error-collecting reporter bounded by 60 s. Unit tests verify both paths; `pkg/sdk/engine/enginetest` remains pure Go, no cgo.

### 8.6 Safe extractor rules (`internal/pluginmgr/archive`)

Use stdlib `archive/tar` + `compress/gzip`; reject: non-regular entries (symlink, hardlink, char/block/fifo, directory entries allowed only as implied parents or explicit dirs mode 0755/0700—manifest lists files only, dirs created implicitly 0755), absolute paths, `..`, `.` components, backslash ambiguity? treat as literal name but reject `\` in names to be safe, NUL, duplicate cleaned paths, path not in manifest `files` (except `plugin.json` + `plugin.json.sig`), manifest-listed file missing, size mismatch, SHA-256 mismatch, mode mismatch (must be 0644/0755 normalized from tar header & ~0? Compare exact expected mode bits `mode.Perm() == expected`), setuid/setgid/sticky, total extracted > 2 GiB, >4096 files, per-file >512 MiB, compressed >256 MiB, unexpected EOF/truncation, trailing data after gzip? allow gzip trailing? reject extra tar entries; decompression bomb limited by counting writer; extraction writes with `O_CREATE|O_EXCL|O_NOFOLLOW` mode 0600 then chmod after verification; never follow symlinks (none created); fsync files + dirs; delete staging on any error. Manifest fields `size`/`sha256`/`mode` required for each file.

### 8.7 Ledger and plugin journal schemas

Ledger `$XDG_STATE_HOME/voicego/plugins/<name>.json` (0600):

```json
{
  "schema_version": 1,
  "engine": "rhvoice",
  "active": "0.4.0",
  "previous": "0.3.1",
  "versions": {
    "0.4.0": {"variant": "bundled", "signed": true, "key_id": "project-2026",
      "source": {"url": "...", "sha256": "...", "repo": "..."},
      "installed_at": "...", "files": {"voicego-engine-rhvoice": "sha256:..."}}
  },
  "dropin_path": "/home/u/.config/voicego/engines.d/rhvoice.toml",
  "config_path": "/home/u/.config/voicego/engines/rhvoice.toml",
  "config_seeded": true,
  "config_sha256_at_install": "…",
  "status": "active" | "pending" | "broken"
}
```

Plugin journal `$XDG_STATE_HOME/voicego/plugin-journal.json`: `{schema_version, op: "install"|"update"|"remove"|"rollback", state: "STAGED"|"ACTIVATING"|"FINALIZING", created_at, engine, target_version, old_version, staging_dir, version_dir, old_symlink_target, new_symlink_target, config_backup_id, config_entries_hashes, dropin_created, config_seeded, dropin_removed, purge, trash_dir}`. Recovery at startup under lock: read state; compare actual symlink/drop-in/ledger/backup to decide deterministic completion (document per-op truth table in code comments/tests): if ledger says active == target and symlink target == target and drop-in matches → finalize (remove journal/ledger pending); otherwise roll back config (via configedit backup restore if backup id recorded and hashes match current), restore/remove symlink, remove created version dir, delete staging, keep trash; error path prints notice and leaves journal only if a file diverged (manual fix). Tests inject crashes at each step.

### 8.8 Drop-in writer and host loader

`docs` and §5.2 define merge rules. Plugin drop-in content (canonical, absolute config path; managed header comment):

```toml
# Managed by voicego plugin install rhvoice. Removal: voicego plugin remove rhvoice.
# Root-config entries for the same name override this file.
[[engines.engine]]
name = "rhvoice"
enabled = true
load = "eager"
validate = "warn"
config = "/home/user/.config/voicego/engines/rhvoice.toml"
```

`load` from `engine_defaults.load` (default `eager`); `validate = "warn"` (safe default; operator can override via root stanza). If `engine_defaults` omits template/config, omit `config` line (plugin defaults). Plugin manager refuses to overwrite a drop-in it does not own (ledger does not record path or file hash differs from recorded), exit 5.

### 8.9 Core release and classic espeak

- `cmd/voicego` added to build/release (`CGO_ENABLED=0`); `/usr/bin/voicego` staged; `Makefile` `build`/`test`/`verify-ldd` include it; `verify-ldd` asserts no TTS libs (`libespeak*`, `libRHVoice*`, `libpiper*`, etc.) in `voicego` and `voicegod`. `scripts/build_release.sh` stages `voicegod`, `voicego`, `voicego-plugin`, `voicego-engine-espeak-ng` and core metadata `share/voicego/engines/espeak-ng/plugin.json` (manifest schema 1 with `engine: espeak-ng`, `config_schema` for `configs/engines/espeak-ng.toml` keys, `voices: {"mode":"dynamic"}`; source fields for provenance). No espeak-ng `engines.d` or root stanza change required (release config keeps its espeak-ng stanza).
- Classic espeak: build `voicego-engine-espeak` as a signed plugin bundle `espeak-<ver>-linux-<arch>.tar.gz` containing manifest (`engine: espeak`, template `espeak.example.toml`, config_schema, license files as available), binary, signature; publish to the `plugin-catalog` release + catalog entry; remove `voicego-engine-espeak` from core stage and its disabled stanza from `configs/release/voicego.toml` and `configs/voicego.toml.example` (migration note for users who had it enabled: install plugin or keep stanza/binary if present). If 2.6.x release does not ship the bundle, 2.7 release publishes it before/with core cutover. c-cpp-engineer owns the bundle build inputs; linux-platform-engineer ensures `packaging/install.sh`/release script changes; publish signing requires project key outside repo (owner/CI runbook in docs).
- Newfon/rhvoice/piper migration (M2): existing `install-linux.sh` scripts keep working; docs recommend building/publishing signed bundles and `voicego plugin install --file`; no forced migration in 2.7. Newfon's manifest gets `config_schema`/`voices` additive metadata when packaged.

### 8.10 Auto-reload from plugin commands

As §7.6; default on, `--no-reload` off; only when verified live daemon is affected (runtime `loaded_dropin_dirs`/`search_dirs` or root stanza + search dirs); otherwise print explanation. `plugin remove --purge` does not signal if daemon absent. Reload result printed after install summary; exit code is 3 if reload rejected (files committed), 0 accepted/with warnings, 4 timeout/unreachable? if daemon verified but unreachable during wait → 4; if daemon not running → 0.

---

## 9. Failure matrix (ctl and plugin)

| Operation | Failure | Exit | State |
|---|---|---|---|
| ctl set/unset | unknown selector/schema violation | 3 | no write |
| ctl set | unsupported TOML layout | 3 | no write; suggests `edit` |
| ctl set | round-trip mismatch | 3 (internal bug guard) | no write |
| ctl save | concurrent change (prehash differs) | 5 | no write |
| ctl save | lock busy | 5 | no write |
| ctl save | crash before COMMITTED | next CLI | rolled back, notice |
| ctl revert | target missing/changed since backup | 3/5 (`--force` policy) | no write |
| ctl reload | daemon absent/runtime stale | 4 | no signal |
| ctl reload | config path mismatch | 5 | no signal |
| ctl reload | daemon rejects config | 3 | old runtime intact |
| ctl reload | wait timeout | 4 | daemon may still complete; status shows later |
| ctl validate --deep | engine spawn fails | 3 (diagnostic) | daemon untouched |
| plugin install | bad signature/hash/manifest schema/compat | 3 | no XDG config changes; staging cleaned |
| plugin install | hard runtime requirement missing | 4 | no activation |
| plugin install | conformance fails | 4 | no activation |
| plugin install | unmanaged/conflicting file, root collision conflict | 5 | no overwrite |
| plugin install | download/network/IO | 1 | no activation |
| plugin install | daemon running, reload rejected | 3 | plugin installed, daemon old config; fix + reload |
| plugin update | no compatible newer version | 0 (message; `--check` reports status) | unchanged |
| plugin update | `--version V` selects an older version (explicit downgrade) | 0 with warning (explicit selection); automatic update never downgrades | version swapped, previous retained |
| plugin rollback | no previous/version missing/corrupt | 5 / 3 | unchanged |
| plugin command | euid 0 | 2 | refused |
| plugin command | crash mid-transaction | next CLI | completed or rolled back per journal |

---

## 10. Work breakdown, owners and parallelization

Ordering: W0/W3/W4 can start immediately in parallel (disjoint files); W1 depends on W0 types (`schema`, overlay); W2 depends on W1 (draft/plan/validate) and W7's `runtime.json` reader types (interface stub ok); W5/W6 big; W7 packaging; W8 harness early with fake plugin; W9 docs after schema freeze. No two agents edit the same file or `go.mod` at the same time. Suggested assignments (at most 3 in flight unless owner approves):

| ID | Deliverable | Files (primary) | Owner | Depends | Acceptance |
|---|---|---|---|---|---|
| W0 | Overlay loader, `engines.d` merge/provenance, schema metadata + reload classes, digest, lint classification | `internal/config/*` (load/validate/types/new schema), tests | go-engineer | — | existing config tests green; new tests for overlay, drop-in precedence/perms/strictness, digest, schema coverage |
| W3 | Extract `internal/lint`, thin `voicegod -lint`, staging engine configs | `internal/lint/*`, `cmd/voicegod/lint.go` | go-engineer | W0 (can start against current config; rebase) | `voicegod -lint` behavior/messages unchanged; deep validation uses overlay in tests |
| W4 | Discovery hardening (`ResolvedPath`, entry-parent perms), handshake `EngineInfo.name` enforcement, metadata lookup helper | `internal/plugin/discovery.go`, `internal/plugin/supervisor.go` (small), tests | go-engineer | — | new perms/symlink/name-mismatch tests; existing tests green |
| W1 | `internal/tomlspan` + `internal/configedit` (plan/validate/apply/journal/backup/revert/lock/draft, endpoint/engine ops, generic fallback) | new packages + tests | go-engineer | W0 | property/round-trip tests, crash-injection tests, mode/symlink tests |
| W5a | Supervisor `PlanReconcile/Prepare/Commit/Retire`, generation handles, per-gen runtime dirs, staged config, tracked clients | `internal/plugin/supervisor*.go`, `internal/runtime/*` | go-engineer | W4, W0 | transition-matrix unit tests with fake plugins; no leaks/races (`-race`) |
| W5b | Server/dispatch runtime snapshots + SIGHUP worker + runtime.json writer + systemd `ExecReload` hook | `internal/server/*`, `internal/dispatch/*`, `cmd/voicegod/*`, `contrib/systemd/voicegod.service` (coordinate with W7) | go-engineer | W5a interfaces | reload golden tests, race tests, defaults/routing live updates, retirement drain |
| W2 | `cmd/voicego` skeleton, `ctl` CLI + console, `internal/ssipclient`, `internal/ctlrt` (runtime verify/signal/wait), status merge | `cmd/voicego/*`, `internal/ctl/*`, `internal/ssipclient/*`, `internal/ctlrt/*`, `internal/xdg/*` | go-engineer | W1, W5b runtime schema | CLI unit tests + pty console tests; allowlist test; verified-signal tests with fake `/proc` fixtures? (use test helper abstraction) |
| W6a | Conformance runner refactor (`CheckBinaryContext`) | `pkg/sdk/engine/enginetest/*` | go-engineer | — | existing enginetest suite green; CLI-callable tests |
| W6b | Plugin manager: manifest/catalog/trust/extractor/ledger/journals/txn + `plugin` verbs + auto-reload | `internal/pluginmgr/*`, `cmd/voicego/plugin*.go` | go-engineer | W1 (config effects), W6a, W2 (ctlrt) | unit tests + e2e fixture catalog; tamper/malicious archive/crash tests |
| W7 | Classic espeak plugin bundle build/config template + core espeak-ng metadata; release staging & packaging changes; systemd unit; verify-ldd; configs/release + example updates | `scripts/build_release.sh`, `scripts/` bundle jobs, `packaging/`, `configs/release/voicego.toml`, `configs/voicego.toml.example`, `configs/engines/espeak*.toml`, `contrib/systemd/*`, `Makefile`, `packaging/metadata/*` | c-cpp-engineer (espeak bundle/template), linux-platform-engineer (packaging/systemd/release/configs), go-engineer (Makefile/verify-ldd coordination) | W0 schema/loader config shape; W6 manifest | release stage contains `voicego`/`voicegod`/`voicego-plugin`/`voicego-engine-espeak-ng`; espeak bundle installs via `plugin install --file`; `make verify-ldd` clean; unit tests on packaged metadata |
| W8a | Test harness: fake engine plugin(s) (configurable fail/lazy/name-mismatch/crash/hang), temp XDG/runtime roots, crash-injection hooks, pty console driver | `internal/testutil` or `test/harness`, `scripts/` | test-engineer | W0–W6 interfaces | harness self-tests; all new unit/integration tests run under `make test`/`make race` without touching production paths |
| W8b | E2E scripts: catalog signing fixture generator, local HTTPS/file server, install/update/rollback/remove, offline, tampered artifacts, auto-reload + SSIP discovery assertions against test daemon (`scripts/start_test_daemon.sh`, `/tmp/user/1000/voicego-test/`, `null` sink), Orca/libspeechd smoke | `tests/e2e/*` (new), `scripts/` helpers | python-engineer | W2, W6b, W7 | reproducible e2e script suite; never touches production paths |
| W9 | Docs: `docs/PLUGIN_DISTRIBUTION.md` (normative manifest/catalog/CLI/security), `docs/CLI.md` (or `CLI` section in CONFIG), `CONFIG.md` `engines.d`/reload classes, `INSTALL.md` migration/classic espeak, `PLUGIN_DEV.md` config_schema/voices/publishing, `PLUGIN_CONTRACT.md` trust amendment, `README`, release notes, decisions row already added | `docs/*`, `README.md` | tech-writer | schema freeze (after W0/W6 design) | links resolve; docs match implemented flags/schemas; review pass |
| W10 | Live compatibility/QA: systemd user unit reload test, XDG perms/sandbox audit, Orca/libspeechd/spd-say smoke on isolated test daemon, packaging install/uninstall dry runs | via `/live-test` scripts, reports under `docs/reports/` | linux-platform-engineer | W5b, W7 | signed-off checklist in report |

Notes: W5a/W5b/W2/W6b are sequential-ish for a single go-engineer; if the owner adds a second Go implementer, W6b can proceed in parallel with W5* after W1 interfaces are fixed (W6b touches `internal/pluginmgr`, `cmd/voicego/plugin*.go`; W2 touches `internal/ctl`, `cmd/voicego/main.go` — coordinate `cmd/voicego` file ownership: W2 owns `main.go`/`ctl*.go`, W6b owns `plugin*.go`). W0/W3/W4 merge before W5a/W1 land. M0 = W0+W3+W4 (+W6a); M1 = W1+W2+W5+W6b+W7+W8+W9; M2 = Newfon/RHVoice/piper bundles + installer migration; M3 = future `X-STATUS`/local control channel/`Reconfigure`/sink validate/model packs.

---

## 11. Test-harness plan (for test-engineer / python-engineer)

- **Fake plugin:** a pure-Go test engine binary (built from a test fixture package, not part of release artifacts) named `voicego-engine-fake` supporting modes via its config: normal catalog; lazy-empty-before-first-use? (catalog returned on spawn anyway; lazy is host behavior); handshake name mismatch; slow/hanging handshake; catalog validation failure; crash on synth; long synth for drain tests; config echo (reports `VOICEGO_PLUGIN_CONFIG` path/content hash to verify staged config). Spawned only by test daemons/supervisor in temp dirs.
- **Temp roots:** every test sets `XDG_CONFIG_HOME/DATA_HOME/STATE_HOME/CACHE_HOME/RUNTIME_DIR` under `t.TempDir()` or `/tmp/user/1000/voicego-test/<case>/` (live-test), never `$HOME`; assertions that no other paths are written (canary files/production path guards).
- **Crash injection:** hooks in `configedit`/`pluginmgr` (test-only `Failpoint(name)` interface) invoked at each transaction step; spawn a child helper process killed with `_exit` at the failpoint, then run the next CLI command and assert recovery. Covers ctl journal rollback, plugin journal states, dangling symlink/staging cleanup.
- **Signal/runtime verification tests:** construct fake `runtime.json` with wrong exe/starttime/uid/stale pid and assert no signal is sent (inject `signaler` interface in `ctlrt`; production implementation only calls `syscall.Kill` after verify; tests capture calls). Real signal tests use a fake `voicegod` test helper process in tests (not production binary) or test daemon under isolated runtime dir.
- **Console/CLI e2e:** Python `pty` driver runs `voicego ctl` console, exercises draft/show/diff/validate/save/discard, checks screen-reader-friendly plain output and `--json`; non-TTY invocation checks no-hang.
- **SSIP discovery e2e:** build test daemon from source; start via `scripts/start_test_daemon.sh` pattern with isolated socket/runtime/state and `null` sink; install fake plugin bundle (signed fixture catalog/key generated in tests, served from file path or loopback HTTPS) into temp XDG; assert `X-ENGINES`/`LIST OUTPUT_MODULES`/`X-VOICES` before/after auto-HUP without daemon process change (pid unchanged), remove hides engine, update swaps catalog; assert allowlist by running a captured fake SSIP server and checking ctl transcripts contain only allowed verbs; ensure never `SET OUTPUT_MODULE`/`SPEAK`; `X-VOICES` on lazy returns empty and no engine process spawns (fake plugin writes spawn marker).
- **Orca/libspeechd compat:** existing SSIP compatibility scripts plus raw `spd-say`/libspeechd client against the isolated test daemon (text framing); golden reply transcripts for all verbs before/after reload; binary framing untouched tests (`make test` existing).
- **Resource guards:** `free -g` and `/proc/pressure/memory` check before load runs per CLAUDE.md; race tests on changed packages; no production paths touched; test daemon cleanup only own process groups started by the harness.
- **Fixtures:** Go helper to generate ed25519 keys, sign manifests/catalogs, build `.tar.gz` bundles with good/malicious content (traversal, links, duplicates, unlisted, bad mode, size bombs); committed test keys are test-only and clearly marked.

---

## 12. Metrics and validation targets

| Area | Target / check | Method |
|---|---|---|
| SSIP compat | zero diff in golden transcripts for existing verbs; Orca/`spd-say`/libspeechd smoke pass | existing tests + e2e script |
| Auto-discovery | install/remove plugin → engine/voices visible/hidden in normal SSIP without daemon restart; p95 ≤ 2.5 s after command (espeak-ng/fake) | e2e timing log |
| Reload correctness | all §7.4 transitions covered; strict failure leaves old runtime; no 503 gap for eager replace; in-flight stream drains ≤5 s | table-driven tests |
| Reload latency | no-op SIGHUP→generation commit p95 < 100 ms; plugin auto-HUP commit p95 < 2.5 s | daemon test measurement |
| First-chunk/synth-start | ≤50 ms first chunk / ≤30 ms p99 synth-start unchanged by these features | perf harness baseline comparison |
| Config safety | 100% byte-preservation of untouched text/comments in span edits; round-trip proof rejects any semantic drift; every crash point recovers to pre/post exactly | property + failpoint tests |
| Plugin security | tampered catalog/manifest/asset, traversal/link/duplicate/oversize archive, wrong key, unsigned policy all rejected with correct exit codes | unit + e2e |
| Binary linkage | `voicegod` and `voicego` have no TTS libs; `voicego` builds with `CGO_ENABLED=0` | `make verify-ldd`, build target |
| Exit codes | unified 0–5 observed in e2e cases | e2e assertions |

---

## 13. Open questions / dependencies for the owner/orchestrator

1. **Classic espeak timing:** 2.6.x was expected to move classic espeak to a plugin; repo `HEAD c321248` (v2.6.0) still ships it in core. 2.7 must publish the signed `espeak` bundle before or together with removing `voicego-engine-espeak` from core. Confirm which release branch owns the bundle build/signing key runbook.
2. **Auto-reload default for plugin commands:** design defaults to sending the verified SIGHUP automatically after `voicego plugin install|update|remove|rollback` (with `--no-reload` opt-out) to meet "installed plugins appear via normal SSIP discovery". If the owner prefers explicit-only signalling, the relevance logic remains and only the default flips.
3. **Catalog signing/publishing governance:** who holds the project ed25519 key, CI job for `plugin-catalog` rolling release, and whether third-party publisher keys are submitted via PR or self-signed release metadata (carried from prior report §6.4).
4. **Bundle compression:** 2.7 spec uses `.tar.gz` only (no new dependency). If `.tar.zst` is desired for size, approve adding a pure-Go zstd dependency and bump the catalog/asset capability additively.
5. **Legacy configs (no `[engines]`):** not live-reloadable; ctl fast validation is shallow and reload returns "restart required". Owner may accept or request a migration command (`voicego ctl migrate`) as M2.
6. **Output sink validation:** full sink config validation needs opening the sink (audio). 2.7 validates output TOML structurally only and marks output changes restart-required; a future sink `Validate` hook could close this.
7. **SIGHUP concurrency:** SIGHUP has no auth/request id beyond same-uid/root signal permission; CLI serializes its own requests with `mutation.lock`, but reloads from other admins can coalesce. Acceptable for 2.7; future local control socket (`SO_PEERCRED`) can carry request ids if needed.
8. **Multiple daemons per runtime dir:** single `runtime.json` per `$XDG_RUNTIME_DIR`; tests isolate runtime dirs; production unit is one per user. Acceptable; documented.
9. **Model packs:** only extension point in 2.7; separate signed model catalog and licensing/size policy deferred (M3).
10. **`voicego ctl init`:** optional convenience to copy example/system config for first-time users; currently only implicit-target rules; decide in M1 if wanted.

---

## 14. Sources (verified paths; line numbers as of 2026-12-22)

- `internal/config/load.go` — strict root loader, lenient engine/output decoding, env expansion, include walk, `Loaded` fields.
- `internal/config/validate.go:30-240` — `Validate` v2 path with nil registries, endpoint ID checks, `validateEnginesV2`, legacy ALSA/default-voice rules.
- `internal/config/types.go` — config structs (`Output`, `EndpointID`, defaults, engines, transports, ssip, mtls).
- `configs/voicego.toml.example:1-269` — documented root keys, two-file model, discovery order, defaults, output includes.
- `internal/server/session.go:1288-1345` (SET OUTPUT_MODULE kick-spawn), `:2263-2273` (`engineNames`/EXCLUDED), `:2380-2445` (`effectiveEngineName`, `resolveCurrentCatalog`, `cmdExtension`), `:2445-2560` (`cmdXCapabilities`/`cmdXEngines`), `:2562-2600` (`cmdXLanguages`/`cmdXVoices`), `:2751-2799` (`lookupEngineCatalog`, `knownEnginesHint`, `isKnownEngineName`).
- `internal/server/server.go:1-360` — Server fields/immutability comments, `SetEngineDirectory`, `New`.
- `internal/server/enginedir.go` — `EngineDirectory`, `EngineCatalogSnapshot`.
- `internal/dispatch/router.go`, `internal/dispatch/dispatch.go`, `internal/dispatch/sinkroute.go` — Router/StreamHealth/WedgeRestarter, `Defaults`, routing reads.
- `internal/plugin/supervisor.go:44-63` struct, `:167-339` Boot/warmup, `:361-606` lifecycle/EnsureReady/State/Catalog/Engines, `:648-860` Healthy/Shutdown; `internal/plugin/discovery.go`.
- `cmd/voicegod/main.go:410-455` SIGHUP handler, `:1215` defaultConfigPath; `cmd/voicegod/lint.go`; `cmd/voicegod/enginedefault.go`.
- `contrib/systemd/voicegod.service` — `Type=notify`, RuntimeDirectory/StateDirectory, sandbox, no `ExecReload`.
- `internal/ssip/framing.go`, `BINARY_SSIP.md`, `SSIP_VERBS.md`, `pkg/api/engine/v1/engine.proto` — wire/framing/contract facts.
- `pkg/sdk/engine/enginetest/{check.go,binary.go,server.go}` — conformance kit (`CheckBinary` takes `testing.TB`; refactor needed for CLI preflight).
- `docs/adr/0016-multi-stream-output.md` (format precedent), `docs/adr/0013-arch-package-and-developer-artifacts.md`, `docs/adr/0014-engine-reliability-and-contract-v2.4.md`, `docs/adr/0005*` (restart non-goal), `docs/adr/0007*` (plugin contract).
- `docs/reports/2026-12-22-architect-plugin-distribution.md` §4.1–§4.5 — manifest/catalog/trust/layout draft extended here.
- `scripts/build_release.sh`, `packaging/install.sh`, `Makefile`, `configs/release/voicego.toml` — current staging (still includes classic espeak) and build/tag structure.
- `.claude/agent-memory/architect/plugin-discovery-symlink-semantics.md`, `go-plugin-v1-8-lifecycle-facts.md` — discovery spawn/permission semantics and go-plugin kill timing facts used for hardening/retirement design.
