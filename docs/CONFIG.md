# voicego Configuration Reference (v2.7)

This document is the schema and authority reference for `voicego.toml`, the
`engines.d/` drop-in directory, engine and output endpoint config files, and
how files, the live daemon, and runtime state relate. It is the operator-facing
complement to `SPEC_V2.md` §5 ("Configuration model") and the v2.7 CLI and
plugin documentation in [`CLI.md`](CLI.md) and
[`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md).

For a working starting point see `configs/voicego.toml.example`; the per-engine
plugin configs are in `configs/engines/`. The default deployed paths used by the
sample (`/etc/voicego/voicego.toml`, `/etc/voicego/engines/<name>.toml`,
`/etc/voicego/outputs/<sink>.toml`) match a normal Debian-style install.

---

## 1. Configuration model and authority (v2.7)

voicego v2.7 separates configuration into three layers that must not be
confused:

| Layer | Owner | Examples | Mutability |
|---|---|---|---|
| TOML files (desired config) | operator / `voicego ctl` / `voicego plugin` | root `voicego.toml`, `engines.d/*.toml`, engine `engines/<name>.toml`, output endpoint files | Editable by hand or through CLI transactions; read at boot and on reload |
| Live SSIP over UNIX socket | `voicegod` | `X-ENGINES`, `LIST SYNTHESIS_VOICES`, status | Read-only query; never a config write path |
| `runtime.json` | `voicegod` | pid/exe identity, generation, loaded drop-in dirs, engines, `last_reload` | Daemon-written, mode `0600`; advisory and verified by the CLI before signaling |

`voicegod` reads the file tree at startup and on `SIGHUP` (there is no
filesystem watcher), validates a candidate tree, and atomically swaps the
active runtime snapshot. `voicego ctl` edits files transactionally and can
request a verified `SIGHUP` reload; `voicego plugin` manages engine bundles and
plugin-owned drop-ins/configs. See [`CLI.md`](CLI.md) for commands and
[`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) for plugin layout.

### 1.1 File precedence and overlays

The effective engine list is assembled from root and drop-in sources, low to
high precedence:

1. System drop-ins: `<root-config-dir>/engines.d/*.toml` (for the default
   install `/etc/voicego/engines.d/*.toml`).
2. User drop-ins: `$XDG_CONFIG_HOME/voicego/engines.d/*.toml` (default
   `~/.config/voicego/engines.d/*.toml`). When the user and root-sibling
   directories resolve to the same directory, it is read once.
3. Root config: `[[engines.engine]]` entries in the root `voicego.toml` always
   win over any drop-in for the same engine name.

Drop-in rules:

- Only files ending in `.toml` are read; files are processed in filename
  order. Each drop-in holds one `[[engines.engine]]` block with strict
  unknown-key checking, at most 64 KiB. The filename stem must equal the
  engine `name`.
- Two drop-ins in the same directory with the same engine name are a load
  error. A higher-precedence drop-in or a root stanza that shadows a lower one
  is recorded as `ShadowedDropIn{Name, ShadowedPath, WinnerPath,
  WinnerSource}`; startup, lint, and `ctl` surface these as warnings
  (`drop-in engine "name" at path shadowed by root|dropin path`).
- Drop-in files must be regular files (no symlinks) and not group/world
  writable (`mode & 0o022 == 0`). Drop-in directories may be symlinks; the
  resolved target must be a directory with the same permission rule. A
  dangling symlink, non-directory, or unwritable directory is an error.
- `engines.d` is optional; an absent directory is not an error. The loader
  records both candidate directories so a first plugin install can trigger
  auto-reload when the directory is created.
- There is no separate merge for `[server]`, `[defaults]`, etc.: those exist
  only in the root config. `[[include.output]]` files contribute output
  endpoint declarations.

### 1.2 Root schema and strict decoding

The root file is decoded **strictly**: an unknown key in `voicego.toml` is a
load error (`config: parse root <path>: unknown key(s): ...`) instead of being
silently ignored, because a typo like `max_connection` would otherwise hide a
setting that has no effect.

The static key metadata used by `ctl`/lint (type, bounds, enum, default,
reload class, description, target) lives in `internal/config/schema`; it is
consulted for editing and diagnostics, while the daemon loader and validator
remain authoritative at boot and reload. §2 below is the reference for accepted
keys; §3 describes validation and provenance.

### 1.3 Engine config ownership

Engine config files (`<engine>.toml`) are owned by the plugin author and the
plugin binary:

- For each enabled engine, voicegod learns from the root/drop-in stanza the
  config file path (`config`), and passes it through `VOICEGO_PLUGIN_CONFIG`.
  `config` is optional: when omitted, the host omits `VOICEGO_PLUGIN_CONFIG`
  and the plugin uses built-in defaults or fails its own init cleanly.
- `voicegod` does not interpret engine-specific keys. For config validation,
  provenance, and the effective config digest it reads/snapshots configured
  engine config bytes and, through the plugin contract, lints engine config
  files using the plugin-provided schema; it still treats the contents as
  plugin-owned. The plugin parses its own file with a standard TOML parser
  before completing the go-plugin handshake. A plugin parse failure surfaces
  via the handshake.
- A missing or unreadable configured engine config contributes the `missing`
  marker to the digest and is reported by validation, but does not make the
  host parse engine keys itself.

### 1.4 Effective config and digest

The CLI and daemon share an effective-config digest for detecting pending
changes between files and a running daemon:

```
config_digest = "sha256:" || hex(sha256(
  "voicego-config-digest-v1\n" ||
  for each input sorted by resolved absolute path:
    resolved_path || 0x00 || sha256_hex_or_"missing" || "\n"))
```

Inputs are the root config, every parsed `engines.d/*.toml` drop-in (including
shadowed entries), every loaded `[[include.output]]` output file, and every
configured engine config file. Paths are normalized absolute paths with
symlinks resolved where they exist (parent directories resolved for not-yet-
existing candidates); files are deduplicated by resolved path, and a readable
occurrence wins over a missing one. Unreadable/missing inputs contribute the
literal `missing` marker. The digest is recorded in `runtime.json` as
`config_digest`, and `voicego ctl diff`/`status` compare it with the files. A
nil loaded configuration yields an empty digest.

### 1.5 Transactional editing and runtime state

`voicego ctl` and `voicego plugin` mutate config/plugin state under a shared
flock (`$XDG_STATE_HOME/voicego/mutation.lock`), validate candidates, keep
backups, and write a journal so interrupted edits can be reconciled. `ctl`
preserves comments and formatting outside the edited span. Candidate planning
and validation use the same loader overlay as `apply` and daemon load, so
malformed or unsafe drop-ins (symlink, non-regular, group/world-writable, or
oversized) fail with exit 3 instead of being skipped. Edits are not visible
to a running daemon until a reload or restart.

`voicegod` writes `runtime.json` at `$XDG_RUNTIME_DIR/voicego/runtime.json`
(or `$XDG_STATE_HOME/voicego/run/runtime.json` when `XDG_RUNTIME_DIR` is
unset/invalid). It contains `schema_version`, `pid`, `exe`,
`start_time_ticks`, `boot_id`, `uid`, `config_path`, `config_digest`,
`loaded_dropin_dirs`, `search_dirs`, `generation`, `started_at`, `updated_at`,
`transport.unix_socket`, per-engine state, and `last_reload`. The file is
advisory: readers verify process identity (`/proc/<pid>`, start time, boot id,
effective UID) before trusting it. A committed reload increments `generation`
and records `last_reload` even when the candidate is rejected. See [`CLI.md`](CLI.md)
for the verified reload protocol.

### 1.6 Reload classes

| Class | Keys/files | Behavior |
|---|---|---|
| Live (SIGHUP / `ctl reload`) | `[engines]` (`plugin_dir`, recovery policy, engine stanza set/fields, binary identity, engine config path/content) and `[defaults]` (engine, language, voice, output module, params); per-engine `output_module` overrides to already-loaded output endpoints | Validated and applied by the serialized reload worker; eager engine changes are prepared in isolation before atomic commit. A committed reload also re-probes `auto` candidate availability from the fixed order and resets sticky auto selections for the next request (no mid-utterance switch); output endpoint files remain restart-required |
| Restart-required | all `[server]`, `[transports.unix]`, `[transports.tcp]`, `[ssip.limits]`, `[mtls]` structure, `[[include.output]]` set, and output endpoint files | Reported in `last_reload.restart_required` / `restart_required_files` with file paths; the active snapshot keeps the running values until a daemon restart. A candidate whose only changes are restart-required is still accepted. mTLS server cert/key and revoked-set contents still reload through the separate mTLS reload path on SIGHUP; CA pool changes require a restart |

A candidate that mixes both classes in a way where a live change depends on a
restart-required change is rejected. Reload status and diagnostics are written
to `runtime.json` and reported by `ctl reload --json`/`ctl status`. Detailed
fingerprints, atomic commit, session behavior, and engine retirement are in
[`CLI.md`](CLI.md) §4.2.

---

## 2. `voicego.toml` schema

### `[server]` — process settings (FROZEN since Phase 1; observability keys added in v2.3)

| Key | Type | Default | Meaning |
|---|---|---|---|
| `log_level` | string | `"info"` | `debug` / `info` / `warn` / `error` (case-insensitive, surrounding whitespace trimmed; `warning` accepted as `warn`; unrecognised names are not rejected by `Validate` and fall back to `info` for both the host logger and `VOICEGO_PLUGIN_LOG_LEVEL`) |
| `log_format` | string | `"text"` | `"text"` (human-readable `slog` text) or `"json"` (one JSON object per line, `slog.JSONHandler`). Invalid values are rejected by `Validate`. The provisional pre-config logger is always text |
| `log_file` | string | `""` | Env-expanded path of a rotating daemon log file. Empty (default) logs to stderr (journald under systemd). Non-empty redirects all daemon logs, including relayed engine stderr, to that regular file (mode `0600`); the parent directory must already exist. Opening/validating the file is a fatal boot error. See "Logging (v2.3)" below |
| `log_rotate_mb` | int | `10` | Size threshold in MiB at which `log_file` rotates to `<log_file>.1`; default `10` when unset, valid range `1..1024`. Presence-aware: an explicit `0` is rejected by `Validate`, not treated as unset. Validated even when `log_file` is empty; only used when `log_file` is set |
| `log_rotate_keep` | int | `5` | Number of rotated files retained (`<log_file>.1` … `<log_file>.<keep>`); default `5` when unset, valid range `0..100`. Presence-aware: explicit `0` keeps no old files (the previous active file is discarded on rotation). Validated even when `log_file` is empty; only used when `log_file` is set |
| `queue_size` | int | `64` | Per-triple pending-queue capacity (hard bound on admitted-but-not-yet-active requests; the active request is extra); `0` selects the default `64`; an explicit value must be in `1..1024` |
| `sink_open_timeout_ms` | int | `1500` | Bound on one audio-device open attempt; `0` selects the default `1500`; must be `>= 0`. A SPEAK fails after at most this long while the device is down |
| `pprof_addr` | string | `""` | Non-empty enables the debug HTTP server (env-expanded and validated; loopback by default — see "Observability HTTP endpoints" below). Serves `/debug/pprof/*`, `/debug/wedge` and the deprecated `/metrics` alias (same cached handler as `metrics_addr`). Bound synchronously before engine boot; a bind failure is fatal to startup. Empty disables it |
| `metrics_addr` | string | `""` | Non-empty enables the dedicated Prometheus metrics HTTP server (env-expanded and validated; loopback by default). Serves only exact `/metrics` (`GET`/`HEAD`). Bound synchronously before engine boot; a bind failure is fatal to startup. Empty (default) disables it |
| `metrics_cache_ms` | int | `1000` | Prometheus exposition cache TTL in milliseconds; absent/unset uses `1000`, explicit `0` disables caching (render per scrape, still single-flight), valid range `0..60000`. Only the current rendered body is cached (no history, persistence or background timer) |
| `metrics_interval` | string | `"60s"` | Go duration (`30s`, `5m`) between structured INFO `msg="metrics snapshot"` log lines; `"0s"` disables the periodic summary and the final shutdown snapshot. Must parse and be `>= 0`; negative is a validation error and a malformed duration is a load error |
| `sink_prewarm` | bool | `true` | When true, `voicegod` asynchronously opens and warms the default engine's resolved sink route at startup (before `Serve`) so the cold device open is not on the first SPEAK path. An `"auto"` route tries its candidate chain in order and sticks to the first sink that opens; an explicit route opens the engine override or `[defaults].output_module`. Presence-aware: absent = `true`; explicit `false` restores lazy open exactly as before. Only modules whose plugin reports stream-configurable are prewarmed; others are skipped with one INFO log. Prewarm is also skipped (one INFO log) when the default engine is excluded/unknown, advertises an unknown format, or is not mono; otherwise a spawned engine opens at its advertised `default_format` (`S16LE` or `F32LE`), and a lazy never-spawned default engine prewarms at the static mono `S16LE` format without being spawned. If an engine's first chunk turns out to use an incomparable channel count/encoding, the unused prewarmed handle is discarded and reopened lazily at the chunk format. Startup readiness/Serve never block on the prewarm, and a prewarm-only open failure does not arm the lazy-open backoff. Other output modules stay lazy |
| `sink_prewarm_rate_hz` | int | `22050` | Requested device-open sample rate for prewarm (mono, at the default engine's advertised `S16LE`/`F32LE` format, or static mono `S16LE` for an unspawned lazy engine). `0`/unset selects `22050`; explicit values must be in `8000..192000`. All in-tree sinks are stream-configurable and resample per-utterance rates to this device rate |
| `socket` | string | `""` | **Legacy** — see "compat-alias" below |

The numeric limits and duration fields are checked by `config.Validate` at
startup: a negative value is a configuration error, not a fallback to the
default. `metrics_interval`, `metrics_cache_ms` and `sink_prewarm` are
presence-aware: omitting them selects their defaults (`"60s"`, `1000` and
`true`), while an explicit `"0s"` disables periodic metrics logging, an
explicit `metrics_cache_ms = 0` disables time-based exposition caching, and an
explicit `sink_prewarm = false` disables startup prewarm. The same
presence-awareness applies to `log_rotate_mb` / `log_rotate_keep`: omitting
them selects `10` MiB and `5` files, an explicit `log_rotate_mb = 0` is a
validation error, and an explicit `log_rotate_keep = 0` discards old files on
rotation instead of keeping them. Each snapshot line
includes session counters,
per-verb accepted requests, completed/cancelled/failed requests by error class,
engine restarts/exclusions, sink opens, sink prewarms, sink underruns, audio
bytes, queue depth/rejections, residual sink cancels, stuck-output events,
queued/active preemptions and latency percentiles (p50/p90/p99), min, max, sum,
overflow count and sample count in milliseconds for queue dwell, synth start
(enqueue to first non-empty engine PCM), synth RPC (Synthesize call to first
PCM), sink open (per Open attempt), sink handoff (first PCM to first successful
sink write), first chunk (enqueue to first successful sink write) and total.
When `metrics_addr` or `pprof_addr` is enabled, `/metrics` exposes the same
counters and gauges plus fixed-bucket histograms in Prometheus text format. It
also adds Prometheus-only series for build identity
(`voicegod_build_info`), Go runtime/process gauges
(`voicegod_go_goroutines`, `voicegod_go_memstats_heap_alloc_bytes`,
`voicegod_go_gc_cycles_total`, `voicegod_process_resident_memory_bytes`),
dispatch pause state (`voicegod_pause_active`, `voicegod_pause_total`) and
`"auto"` sink fallbacks (`voicegod_sink_fallbacks_total`); these are not part
of the periodic log snapshot (see `DESIGN_OBSERVABILITY.md` §3). Sink underruns
also carry bounded labels by configured output endpoint and backend kind
(`voicegod_sink_underruns_total{module="…",kind="…"}`) alongside the unchanged
unlabeled aggregate and `sink_underruns_total` log field. Queue aging
uses a fixed 5 s-per-lane step and preemption follows ADR-0002; neither adds a
config knob in this schema.

#### Observability HTTP endpoints (v2.3)

Recorded in ADR-0012 (`docs/adr/0012-observability-http-and-logging.md`).

Both `[server].pprof_addr` and `[server].metrics_addr` are disabled when empty
or whitespace-only and are otherwise normalized by the same rules:

- Values are env-expanded (`$VAR` / `${VAR}`) during config load and trimmed.
  They must be `host:port` or `:port`; URLs, schemes, paths, queries, whitespace
  and missing/empty ports are rejected. The port must be decimal `0..65535`
  (`0` binds an ephemeral port; the actual bound port is logged at INFO).
- An empty host and `localhost` both normalize to `127.0.0.1` (loopback by
  default, never a wildcard). Any other host must be an IP literal; IPv6 must
  be bracketed (`[::1]:6060`) and zones are rejected. Other hostnames are
  rejected so DNS resolution cannot pick an unexpected address.
- Non-loopback IP literals (for example `0.0.0.0:9090`, `[::]:9090`, a LAN IP)
  are allowed and log one WARN `voicegod: endpoint exposed beyond loopback`
  (`endpoint`, `addr`). Malformed values are `Validate` errors on
  `server.pprof_addr` / `server.metrics_addr`.
- `voicegod -lint` checks address syntax but never binds. The CLI flags
  `-metrics-addr` and `-pprof-addr` override the corresponding config key when
  non-empty (applied before `Validate`; an empty flag keeps the config value).

Startup and access behavior:

- After config validation and socket-activation claim, both endpoints are
  **bound synchronously before engine boot** (so probes work during a slow
  eager boot). A successful bind logs INFO `voicegod: metrics listening` or
  `voicegod: pprof listening` with the actual `addr`. A bind failure is fatal
  to startup (the process exits non-zero naming the field and address) and any
  endpoint already started in that call is shut down first.
- `metrics_addr` serves exactly `/metrics`: `GET` returns the Prometheus text
  body (`Content-Type: text/plain; version=0.0.4; charset=utf-8`), `HEAD`
  returns headers only and does not refresh the cache, any other path returns
  `404`, and any other method returns `405` with `Allow: GET, HEAD`. It serves
  no pprof, wedge, healthz or gzip. The cache is refreshed at most once per
  `metrics_cache_ms` (single-flight); a concurrent scrape with an older body
  returns that body immediately (stale-while-revalidate), while a first scrape
  with no body waits for the in-flight render (honoring request cancellation).
  Choose a TTL shorter than your scrape interval.
- `pprof_addr` serves `/debug/pprof/*`, `/debug/wedge` (returns `503 not ready`
  until the dispatcher exists, then `streams_in_flight=<n>` /
  `active_triples=<n>`), and the deprecated `/metrics` alias using the same
  cached handler (so `metrics_cache_ms` also applies there; a future release
  will remove the alias). `pprof_addr` stays bound for the daemon lifetime.
- Both HTTP servers use fixed limits: `ReadHeaderTimeout` 5 s, `ReadTimeout`
  5 s, `IdleTimeout` 30 s, `MaxHeaderBytes` 16 KiB; metrics uses a 10 s write
  timeout, while pprof disables `WriteTimeout` because CPU/trace profiles can
  run for seconds. On shutdown the auxiliary phase stops both endpoints with a
  2 s per-endpoint bound; a shutdown error is logged
  `voicegod: observability shutdown`. A non-context error is a genuine teardown
  error (exit 1); a context deadline/cancel follows the grace-budget exit-0
  rule above.

#### Logging (v2.3)

Recorded in ADR-0012 (`docs/adr/0012-observability-http-and-logging.md`).

By default (`log_file = ""`) `voicegod` logs to stderr (journald under the
systemd user unit). The provisional pre-config logger is text at INFO; once
the config parses, `log_level` selects the slog level and `log_format` selects
text or one-JSON-object-per-line output. Set `log_format = "json"` for journald
JSON capture or a log shipper.

Setting `[server].log_file` redirects the same structured daemon log to a
size-rotated regular file instead of stderr; `log_level` and `log_format`
apply identically to either destination. The path is env-expanded during
`Load`. The parent directory is **not** created (the operator or packaging
owns the directory and its permissions), and an open/validation failure is
fatal at startup. The active file is opened append-only as a regular file and
forced to mode `0600`; symlinks are never followed (`O_NOFOLLOW`) and any
non-regular file (FIFO, device, directory) at the active path or a rotation
target is refused. Rotation is size-based and performed by the daemon itself
on each write: before a write would take the active file past
`log_rotate_mb` MiB, the active file becomes `<log_file>.1`, older generations
shift up to `<log_file>.<log_rotate_keep>`, and the oldest is removed; a
`log_rotate_keep` of `0` discards the previous active file instead of keeping
copies (an empty active file accepts one oversized write before the next write
rotates). A pre-existing active file that is already at or over the limit is
rotated on the next write. Rotated files stay mode `0600`.

Engine plugin stderr is relayed into the host logger (attributed with
`engine=<name>`) and therefore lands in the same destination: when `log_file`
is set, engine logs are written to it and rotated host-side with the daemon
logs. Engine plugins must not open or rotate log files themselves. See
`docs/PLUGIN_CONTRACT.md` §2.3 for the engine logging environment contract
(`VOICEGO_PLUGIN_LOG_LEVEL` / `VOICEGO_PLUGIN_LOG_FORMAT`).

```toml
[server]
log_level       = "info"
log_format      = "json"
log_file        = "$XDG_STATE_HOME/voicego/voicegod.log"  # parent dir must exist
log_rotate_mb   = 10    # 1..1024 MiB, default 10
log_rotate_keep = 5     # 0..100 files, default 5; 0 keeps no old files
```

For journald-only operation, omit `log_file` (or set it to `""`). To install a
file-logged user service, ensure the directory exists first and is writable by
the service (under the hardened systemd user unit, use the state directory
`$XDG_STATE_HOME/voicego` or add the path to `ReadWritePaths`):

```sh
install -d -m 0700 ~/.local/state/voicego
# then set log_file = "$XDG_STATE_HOME/voicego/voicegod.log" (or an absolute path)
```

At `log_level = "debug"`, per-command session breadcrumbs are redacted: each
`session: cmd` DEBUG record carries only the SSIP verb (`OTHER` for unknown
verbs), `line_len`, and for `SET` the known setting name (`OTHER` if unknown).
Speech text, client names and other argument values are never logged; the
SPEAK `voicegod: SPEAK resolved` breadcrumb logs engine/voice/language metadata
and `text_len`, never the utterance text. Repeated noisy DEBUG sites use a
per-key limiter (60 s interval, bounded 256-key table): the first occurrence is
emitted and the next allowed occurrence carries `suppressed=<n>`; when DEBUG is
disabled the limiter does no work. Catalog fallback DEBUG lines are keyed per
engine and fallback kind, and command breadcrumbs per verb.

Startup prewarm operates only on the default engine's resolved sink route (an
`"auto"` chain, engine override or `[defaults].output_module`) and only when
the default engine is known to be mono with a known format (`S16LE` or `F32LE`;
see `sink_prewarm` above). A lazy engine that has not spawned yet has no
catalog and is prewarmed at the static mono `S16LE` format; prewarm never
spawns the engine. Excluded or unknown engines and unknown/non-mono formats
are skipped with one INFO log. If the
device is down at boot, prewarm fails within `sink_open_timeout_ms` with a WARN
log and `voicegod_sink_prewarm_total{result="fail"}`, plus
`sink_opens_fail_total` and a `sink_open` sample; the daemon stays ready and the
first SPEAK attempts its own lazy open (no background retry loop). A prewarm
open that times out also consumes the late-open cap, like a lazy timeout: an
immediate first SPEAK within the 30 s grace fails fast with "previous open
attempt still pending" rather than starting a second open. If the device
disappears after prewarm, the affected request fails as today and the next
SPEAK reopens lazily; automatic re-prewarm after device loss is deferred.
On shutdown a pending prewarm returns `ErrShutdown`/ctx error; the dispatcher
close path closes the arbiter, which unblocks `PrewarmSink`, and the prewarm
goroutine exits on its own (bounded by `dispatcher.Shutdown`). A
shutdown/cancellation-aborted prewarm is not counted as
`voicegod_sink_prewarm_total{result="fail"}` (nor as a failed open).

### `[transports.unix]` / `[transports.tcp]` — listeners (Phase 3, FROZEN)

At least one transport must be enabled. See `TRANSPORTS.md` (repo root) for
the full hardening policy (idle timeouts, plain-TCP admission policy, per-IP
limits). In addition to the schema checks, a UNIX transport takes an exclusive
`flock` on `<path>.lock` (opened `O_NOFOLLOW`), refuses to remove a non-socket
path or a socket with a live listener, and removes only a stale
(`ECONNREFUSED`) socket after re-checking its inode. It records the bound
socket's inode/device and unlinks on `Close` only if the path still names that
inode.

### `[ssip]` — SSIP wire behaviour

| Key | Type | Default | Meaning |
|---|---|---|---|
| `reply_code_profile` | string | `"upstream"` | Error-code numbering for SSIP replies. `"upstream"` emits canonical speech-dispatcher codes (`3xx` COULDNT_SET, `5xx` syntax/parameter errors, `380` not implemented; see `docs/WIRE_DIVERGENCES.md` §1). `"legacy"` selects the deprecated voicego `4xx` family for compatibility with existing voicego-only clients. An omitted or empty value defaults to `"upstream"`; any other value fails `config.Validate` at startup (`ssip.reply_code_profile`). Success (`2xx`) and event (`7xx`) codes are identical in both profiles. |

Related runtime behaviour with no configuration knob (verified in
`docs/WIRE_DIVERGENCES.md` and `SSIP_VERBS.md`):

- Notifications default **off**; clients subscribe with `SET self NOTIFICATION
  ... on` (the stock Python `speechd` handshake already does). The mask is
  snapshotted per `SPEAK` at admission; post-admission terminal failures are
  always delivered (`703` on text, id-carrying `502`/`503` on binary).
- `STOP` cancels only active requests (queued work survives); `CANCEL` drains
  active + queued requests and retires the worker. Both accept `self`, `all`
  and a numeric client UID (`HISTORY GET CLIENT_ID`). `SET` accepts the same
  scopes for live sessions; `PRIORITY`, `CLIENT_NAME`, `NOTIFICATION` and
  `HISTORY` are self-only.
- `PAUSE`/`RESUME` are real (ADR-0008): `211 OK PAUSED`/`212 OK RESUMED`, a
  level-triggered per-client pause gate, and `704 PAUSED`/`705 RESUMED` events
  gated by the message's admission notification snapshot. `STOP`/`CANCEL` and
  disconnect cleanup clear the gate. A paused active utterance holds its
  output-module lease until resume, STOP/CANCEL/preemption/device loss/shutdown
  (`SSIP_VERBS.md` §3, `docs/WIRE_DIVERGENCES.md` §3). `BLOCK` grouping,
  `332` in-block gating and group-aware equal-priority `TEXT`/`NOTIFICATION`
  preemption landed in v2.8.5 (ADR-0009 §7; session default priority is
  `MESSAGE`); `HISTORY` stays minimal (`GET CLIENT_ID` only).
- Numeric `SET` values clamp into `[-100, 100]`; language tags are normalized
  to canonical BCP-47 case for storage, matching and catalog output.
- `SET OUTPUT_MODULE <unknown>` fails fast (`312` upstream / `422` legacy);
  empty clears the selection for deferred lookup. `GET OUTPUT_MODULE` returns
  the effective engine. `SET OUTPUT_MODULE` selects only the **engine** (frozen
  D1); it never selects an audio sink and there is no SSIP verb for sink
  selection in v2.3. The sink is resolved per request from engine/default
  configuration (see "Sink selection and `auto`" under `[defaults]`).
- Text-mode `SPEAK` data blocks are capped in total decoded size by
  `[ssip.limits].max_data_bytes` (default 4 MiB); an over-cap block logs a WARN
  and closes the connection (no unbounded buffering). See `[ssip.limits]`.
- Engine and catalog metadata rendered into SSIP replies (`LIST`/`X-*` names,
  languages, variants, genders, hints) is sanitized: invalid UTF-8 becomes
  U+FFFD, CR/LF/C0 controls (including TAB) become spaces, and each field is
  capped at 256 runes. The SSIP writer also sanitizes every reply/event line as
  defence in depth (preserving TAB as the `LIST SYNTHESIS_VOICES` field
  separator). Engine names in config/discovery are capped at 64 bytes.

### `[ssip.limits]` — connection + frame caps (Phase 3, FROZEN)

| Key | Default | Meaning |
|---|---|---|
| `max_connections` | 1000 | Per-transport session ceiling |
| `max_connections_per_client` | 10 | Per-peer-identity session ceiling |
| `max_frame_size` | `1048576` (1 MiB) | Binary-SSIP frame cap and text-line length cap (ceiling 16 MiB). Each session's eager bufio reader is capped at 64 KiB; longer text lines/bodies are accumulated in fragments up to `max_frame_size`, and an over-cap line closes the connection |
| `max_data_bytes` | `4194304` (4 MiB); when unset, `max(max_frame_size, 4 MiB)` | Total decoded size cap (bytes) for one text-mode `SPEAK` data block: dot-stuffing removed and embedded newlines counted. Must be `> 0`, `<= 16 MiB` (`MaxDataBytesCeiling`), and `>= max_frame_size`. An over-cap block returns `ssip.ErrDataTooLarge`; the session logs `session: SPEAK data exceeds max_data_bytes, closing` and closes the connection (the stream position is inside a data block, so it cannot resynchronize). Binary-framed data is bounded by `max_frame_size` instead |

### `[mtls]` — process-wide mutual-TLS (Phase 3, FROZEN)

See `MTLS_SETUP.md` (repo root). Only consulted when at least one transport
sets `mtls_enabled = true`.

### `[defaults]` — SSIP request defaults (FROZEN)

| Key | Meaning |
|---|---|
| `engine` | Must resolve to an enabled `[[engines.engine]]` entry. |
| `language` | BCP-47 fallback applied when a request omits voice + language. |
| `voice` | Engine-local voice id within the default engine. |
| `output_module` | Loaded `[[include.output]]` endpoint ID (the optional `endpoint` key, or the backend `name` when omitted) or the pseudo-name `"auto"`. Must resolve to a loaded endpoint (or a registered sink in the legacy in-process harness); `"auto"` requires at least one loaded output. Empty is invalid. |

#### Sink selection and `auto` (v2.3)

Recorded in ADR-0010 (`docs/adr/0010-output-sink-routing.md`).

For each `SPEAK` the effective sink is resolved with this precedence:

1. `dispatch.Request.OutputMod` — an internal/session explicit pin (no SSIP
   verb sets it in v2.3; normally empty).
2. `[[engines.engine]].output_module` for the request's effective engine (the
   session `SET OUTPUT_MODULE` engine, else `[defaults].engine` after post-boot
   fallback).
3. `[defaults].output_module`.

The resolved value is either a loaded endpoint ID or `"auto"`. **Explicit
endpoint IDs never fall back**: if the selected endpoint fails to open, the
SPEAK fails with the normal sink error. The SSIP `SET OUTPUT_MODULE <engine>`
command changes the engine only; the endpoint may change for the next SPEAK
only because the newly selected engine has a different `output_module`
override.

`"auto"` selects from a fixed backend-kind candidate order:

```
pipewire -> alsa -> jack2 -> null
```

expanded over the endpoints present in the loaded `[[include.output]]`
entries: endpoints are grouped by backend kind in that order, keeping
declaration order among endpoints of the same kind; unknown kinds are omitted
(and all endpoints are deduplicated). Semantics:

- **Boot probe:** once at startup, before sink prewarm, every auto-configured
  source (`defaults`, plus each enabled engine whose override is `"auto"`) is
  probed with the optional `pkg/api/sink.Prober` contract (cheap,
  side-effect-free; per-probe timeout 500 ms). The first candidate that probes
  available becomes that source's initial sticky choice and logs one INFO
  `voicegod: output module auto resolved` with `source`, `selected` and
  `skipped`. Sinks without `Prober` are treated as available. If every
  candidate fails the probe (or a probe panics), the first loaded candidate is
  kept as the initial choice and a WARN is logged; boot never fails on a
  transient audio outage. The default-build `pipewire` stub returns
  `sink.ErrUnavailable` from `Probe`, so `auto` skips it and chooses `alsa`
  (or the next loaded sink).
- **Request-time chain:** an auto route starts at the source's sticky choice
  followed by the remaining candidates in order; an explicit route has exactly
  one candidate.
- **Fallback trigger:** only for `"auto"` chains, when sink acquisition/open
  fails with an error that is not `context.Canceled`/`context.DeadlineExceeded`,
  not `ErrSinkStuck`, and not `ErrFormatMismatch`. Each transition logs one
  WARN `voicegod: output module fallback` (`from`, `to`, `err`), increments
  `voicegod_sink_fallbacks_total{from,to}`, and tries the next candidate. On
  success the sticky choice for that source (`defaults` or `engine:<name>`) is
  updated so later requests start at the working sink. If all candidates fail,
  the SPEAK receives the normal sink error (joined candidate errors are logged).
- **SIGHUP re-probe:** every committed SIGHUP reload re-probes all
  auto-configured sources from the full fixed candidate order, ignoring the
  previous sticky choice (only currently loaded endpoints are probed, at most
  once each per pass; same 500 ms per-probe timeout and boot fallback rules).
  The sticky map is atomically replaced with the new selections, so a newly
  available preferred sink (or a lost one) takes effect on the next request or
  prewarm. Active leases and in-flight utterances are unaffected (no
  mid-utterance switch). Output endpoint files remain restart-required, and
  there is no periodic timer re-probe.
- **No mid-utterance fallback:** once a lease is granted, a `Write`/`Drain`
  failure ends that utterance; the next request re-resolves starting at the
  sticky candidate. Sticky choices do not auto-revert to a higher-priority
  sink until a SIGHUP re-probe or process restart.
- **Prewarm:** startup prewarm resolves the default engine's route chain via
  the dispatcher, tries candidates in order, and records per-attempt
  `sink_open`/`sink_opens_*` metrics; it sets sticky on the first success and
  never blocks readiness. Explicit named sinks prewarm exactly as before.
- **Config validation:** every non-empty `[[engines.engine]].output_module`
  (including disabled entries), `[defaults].output_module`, and any legacy
  `[[include.speech]].output_module` must name a loaded sink or `"auto"`;
  `"auto"` requires at least one loaded output. `voicegod -lint` reports the
  filtered auto candidate order for each auto source at INFO (it never probes
  audio).

### `[engines]` — engine-plugin orchestration (SPEC_V2 §5.1, Phase 4.11 final shape)

```toml
[engines]
# plugin_dir = "/opt/voicego/plugins"    # OPTIONAL; prepended to the search path
# Recovery policy (v2.4, ADR-0014): defaults shown; see the table below.
# recovery_cooldown     = "10s"         # "0s" disables recovery (v2.3 terminal DEAD)
# recovery_cooldown_max = "5m"          # cap on exponential probe cooldown
# recovery_max_attempts = 5             # -1 = unlimited; 0 is rejected

[[engines.engine]]
name     = "espeak-ng"                   # binary suffix: voicego-engine-espeak-ng
enabled  = true                         # optional; default true
load     = "eager"                      # "eager" (default) | "lazy"
config   = "/etc/voicego/engines/espeak-ng.toml"  # optional
validate = "warn"                       # "warn" (default) | "strict"
output_module = "auto"                  # optional sink override; loaded sink or "auto"
```

TOML does not allow adding keys to a table after an array-of-tables header,
so keep every `[engines]` key (including the recovery keys) above the first
`[[engines.engine]]` block. The recovery keys are global for all engines.

#### `[engines]` recovery policy (v2.4, ADR-0014)

After the crash-restart budget is exhausted an engine enters recoverable
`DEAD`: its public state stays `DEAD` (requests fast-fail `503`/`703`, the
cached catalog is retained, no warmup on recovery) while voicegod probes it
with bounded exponential cooldown. `Supervisor.Healthy()` (diagnostic) counts a
recoverable `DEAD` as healthy; the systemd watchdog gate uses
`Supervisor.Alive()` (server accept loops + supervisor not closed), so engine
states never withhold keepalives (ADR-0022; see §6). Recovery budgets reset
only after the engine stays READY for 60 s. Timeout-class failures
(unresponsive health, initial-spawn/respawn/probe handshake timeouts) use
recoverable timeout quarantine with capped exponential cooldown and never
consume the hard crash/recovery budgets or become terminal, even with
`recovery_cooldown = "0s"` (which still makes hard crashes terminal).

| Key | Type / default | Validation | Meaning |
|---|---|---|---|
| `recovery_cooldown` | duration `"10s"` | `0s..24h`; `0s` disables automatic recovery (engine reaches terminal `DEAD` after the crash budget, i.e. v2.3 behaviour) | Base cooldown after entering `DEAD` and after a failed probe; doubles per failed probe up to `recovery_cooldown_max` |
| `recovery_cooldown_max` | duration `"5m"` | `1s..24h`; must be `>= recovery_cooldown` when recovery is enabled | Cap on the exponential probe cooldown |
| `recovery_max_attempts` | int `5` | `-1` (unlimited) or `1..1000`; an explicit `0` is rejected | Probe attempts per unstable hard-failure episode before the engine becomes terminal `DEAD`; `-1` means unlimited probes |

With the defaults the hard-failure probe deadlines are roughly 10, 30, 70,
150 and 310 s after `DEAD` (following the 1/2/4/8/16 s crash backoff), so a
permanently broken engine becomes terminal about 5 minutes after `DEAD`.
Permanent hard initial-spawn/validation failure at boot stays `EXCLUDED` and is
never retried; since ADR-0022 a spawn/handshake timeout is timeout-class and
enters recoverable timeout quarantine instead. In live reload reconciliation
(`validate = "warn"`), timeout-class failures keep the staged generation
recoverable (timeout quarantine, or READY after a warmup timeout) instead of
installing an `EXCLUDED` marker. Recovery activity is exported as
`voicegod_engine_recovery_attempts_total{engine}`,
`voicegod_engine_recovery_failures_total{engine}`,
`voicegod_engine_recoveries_total{engine}`,
`voicegod_engine_recovery_pending{engine}` and the
`voicegod_engine_recovery_cooldown_seconds{engine}` histogram; timeout/load
activity is exported as `voicegod_engine_health_starved_total{engine}`,
`voicegod_engine_health_unresponsive_total{engine}` and
`voicegod_engine_timeout_failures_total{engine,kind}`.

#### `[engines].plugin_dir`

An optional explicit operator override prepended to the search path. The full
search order (first match by `<name>` wins) is:

1. `[engines].plugin_dir` if set;
2. per-user `$XDG_DATA_HOME/voicego/plugins` (fallback
   `$HOME/.local/share/voicego/plugins`, skipped when no usable `HOME`);
3. `/usr/local/libexec/voicego` (local admin override);
4. `/usr/libexec/voicego` (distro packages).

A binary in an earlier directory shadows a same-named one later (`--lint`
reports the winner and each shadowed path; boot logs one WARN). Two binaries
with the same `<name>` in one directory are a fatal discovery error.

Discovery rules: only executable regular files named
`voicego-engine-<name>` with `<name>` matching `[A-Za-z0-9][A-Za-z0-9._-]*`
and at most 64 bytes are candidates; symlinks are resolved; the resolved binary **and** its resolved
parent directory must not be group- or world-writable (`mode & 0o022 == 0`)
or the candidate is excluded at boot and an ERROR in `--lint`. Only explicitly
enabled `[[engines.engine]]` entries are spawned — a discovered but
unconfigured binary is never executed automatically (`--lint` suggests a config
snippet). Engine plugins are trusted native code running as the daemon's user;
v2.2 has no plugin sandbox (see `docs/PLUGIN_CONTRACT.md` §5).

#### `[[engines.engine]]` per-entry keys

| Key | Type | Default | Meaning |
|---|---|---|---|
| `name` | string | (required) | The `<name>` suffix in `voicego-engine-<name>`. Must be unique across entries, match `[A-Za-z0-9][A-Za-z0-9._-]*`, and be at most 64 bytes. |
| `enabled` | bool | `true` | A `false` entry is NOT forwarded to the supervisor; its binary + config file existence are NOT enforced. Use to drop an engine without removing its block. |
| `load` | string | `"eager"` | `"eager"` spawn + cascade-validate at boot. `"lazy"` REGISTER at boot, spawn on first SPEAK / `SET OUTPUT_MODULE` (SPEC_V2 §3.1). |
| `config` | string | (optional) | Path to the plugin's OWN config file. When non-empty it must be a readable regular file for an enabled entry; voicegod passes it via `VOICEGO_PLUGIN_CONFIG` and **never parses it**. When empty the host omits `VOICEGO_PLUGIN_CONFIG` and the plugin uses built-in defaults (or fails its own init/`Validate`). A plugin parse failure surfaces via the handshake (unparseable file → handshake fail → EXCLUDED under `warn`, boot-fatal under `strict` for eager). |
| `validate` | string | `"warn"` | Cascade policy. `"warn"`: an enabled engine failing spawn/handshake/negotiate/`Validate`, or missing its binary, is excluded with a WARN and the rest serve. `"strict"`: any such failure for an eager engine (or a missing binary) is fatal at boot; a lazy engine's first-spawn failure logs ERROR and fails that SPEAK while the daemon stays up (lazy specs are still checked for binary discovery at boot; `--lint` force-validates lazy engines). An enabled entry's non-empty `config` must be a readable regular file at `Validate` time regardless of policy. **Boot is fatal if ZERO engines end up available regardless.** |
| `output_module` | string | `""` (inherits `[defaults]`) | Optional per-engine sink override: a loaded `[[include.output]]` sink name or `"auto"`. Validated for all entries (including disabled ones). It lives in the root config because `voicegod` never opens the plugin's own TOML. Resolution precedence is request pin > this override > `[defaults].output_module`. |

#### Engine-name to binary-suffix mapping

The engine plugin implementations in the source tree and their `name` values.
Core release artifacts ship and enable only `espeak-ng`; classic `espeak`,
`rhvoice` and `piper` are optional out-of-core plugins installed per user
with their bundle/installer flow (see [`docs/INSTALL.md`](INSTALL.md) §5). The
source example `configs/voicego.toml.example` also contains only `espeak-ng`.

| `name` | Binary | Positioning |
|---|---|---|
| `espeak-ng` | `voicego-engine-espeak-ng` | Core, latency-tier default — ~1.6 ms first-chunk, no cold-load. |
| `espeak` | `voicego-engine-espeak` | Optional out-of-core plugin, classic libespeak (legacy compat) — ~30 ms intrinsic. |
| `rhvoice` | `voicego-engine-rhvoice` | Optional out-of-core plugin — Russian-native + extended voice variety, ~5 ms steady, ~192 ms cold. |
| `piper` | `voicego-engine-piper` | Optional out-of-core plugin, quality tier — ~68 ms first-chunk at `num_threads=4`, ~1.1 s cold. SPEC §13 carve-out from the ≤30 ms p99 budget. |

### `[[include.output]]` — in-process output endpoints

Output endpoints (ADR-0016) stay in-process (RT timing; no subprocess jitter)
and are loaded from operator-supplied config files. Each included output file
declares a backend `name` (`"pipewire"`, `"alsa"`, `"jack2"`, `"null"`) and
may declare an optional `endpoint` ID; the endpoint ID defaults to `name` for
legacy configs. Endpoint IDs must match `[A-Za-z0-9][A-Za-z0-9._-]*`, must not
be `"auto"`, and must be unique across `[[include.output]]` entries, so several
endpoints of one backend kind (e.g. two ALSA cards) can coexist. Plugins
receive `name` as the backend kind and `endpoint` as host-side identity
metadata. `[defaults].output_module` and any per-engine override must name one
of the included endpoint IDs (or a registered sink in legacy mode), or
`"auto"` (see "Sink selection and `auto`" above).

The legacy in-process model (no `[engines]`) still requires an `alsa` sink
(SPEC §9.1 always-loaded compatibility fallback). A v2 configuration with
`[[engines.engine]]` entries chooses its own sink set (`alsa`, `jack2`,
`pipewire`, `null`, ...); the ALSA-required rule is not applied there.
Built-in sink names are `alsa`, `jack2`, `null` and `pipewire`; each has its
own config file under `configs/outputs/` and `configs/release/outputs/`
(`alsa.toml`, `alsa-pipewire.toml`, `jack2.toml`, `pipewire.toml`).
Per-output config files are opaque to root-config strict decoding; unknown
keys in a sink config are ignored (matching ALSA/JACK), and invalid typed or
out-of-range values fail the sink's `Open` (the root `-lint` does not open
audio devices, so sink config errors surface on prewarm/first SPEAK).

#### `pipewire` — native PipeWire output sink (v2.3)

Recorded in ADR-0011 (`docs/adr/0011-native-pipewire-sink-dlopen.md`).

`plugins/output/pipewire` is an in-process `pw_stream` client (stereo device
stream, mono engine input resampled to the device rate with libsamplerate).
The default build compiles a pure-Go stub whose `Probe` returns
`sink.ErrUnavailable` (so `auto` never selects a stub). The real backend is
selected by the `pipewire_real` build tag; it compiles against the PipeWire
0.3 headers (`pkg-config libpipewire-0.3`) and **dlopens**
`libpipewire-0.3.so.0` at runtime (`RTLD_NOW|RTLD_LOCAL`), adding no hard
`libpipewire` `DT_NEEDED`. If the library is missing or a required symbol is
absent, `Probe`/`Open` fail with an error wrapping `sink.ErrUnavailable`, so
`"auto"` falls back to the next candidate (typically `alsa`) and `voicegod`
still starts. The sink implements `Diagnostics` (underruns), `EventSource`
(device lost/reset) and `PauseController`.

Config (`name = "pipewire"` required; every other key optional):

| Key | Type / default | Validation | Meaning |
|---|---|---|---|
| `name` | string `"pipewire"` | must be `"pipewire"` | sink id |
| `target` | string `""` | trimmed; empty = WirePlumber/PipeWire default sink | output node selector (node name or id/serial string) passed via `target.object` (also `node.target` for older servers) |
| `rate` | int `48000` | `0` = default; explicit `8000..192000` | device stream rate; engine per-utterance rates are resampled to it |
| `format` | string `"f32le"` | `"f32le"` or `"s16le"` (case-insensitive) | stereo device sample format (interleaved) |
| `latency_ms` | int `20` | `1..1000` | requested graph latency (`node.latency` frames = `rate*latency_ms/1000`; PipeWire may snap to the graph quantum); the RT callback renders the graph-requested frame count (`pw_buffer.requested`, runtime-detected, or the next power-of-two of this period on pre-0.3.49 runtimes) |
| `ring_periods` | int `8` | `>= 2` | ringbuffer size in latency periods (backpressure/cancel-tail trade-off); default 8 at 20 ms holds ~160 ms of output audio, independent of PipeWire's potentially larger buffer maxsize |
| `max_chunk_frames` | int `65536` | `> 0` | pre-sized SRC/interleave scratch cap (mono input frames) |
| `drain_fudge_ms` | int `20` | `>= 0` | extra tail wait after ring read-space reaches 0 |
| `drain_timeout_ms` | int `0` | `>= 0`; `0` derives `utteranceDur*2 + 2s` | Drain deadline override |
| `client_name` | string `"voicego"` | non-empty | node/media name base |

Engine input is mono S16LE or F32LE (F32LE is normalised to S16LE internally);
the device stream output is stereo (`f32le` default or `s16le`). `Pause`
freezes ring consumption without counting paused silence as underruns (same
sample-exact resume contract as JACK, ADR-0008); `Cancel` discards residual
audio; `Drain` waits for the ring plus `drain_fudge_ms`; `Close` is idempotent.
The RT process callback renders `pw_buffer.requested` frames per PipeWire
callback (the graph quantum, e.g. 512 frames / ~10.7 ms at 48 kHz), not the
buffer `maxsize` (which PipeWire may allocate up to `clock.max-quantum`, e.g.
12288 frames / 256 ms — larger than the ring and a source of per-callback
underruns/stutter if used as the render size). Because `requested` exists only
since PipeWire 0.3.49, its availability is detected from the loaded runtime
library's version (`pw_get_library_version`) rather than compile-time headers;
this keeps release binaries built on 0.3.48 headers (Ubuntu 22.04) correct on
newer runtimes. Without `requested` the callback uses the next power-of-two of
the configured latency period, capped by `maxsize` (never unconditionally
`maxsize`). The sample file is
`configs/outputs/pipewire.toml` (packaged copy under
`configs/release/outputs/`). Without `auto`, a missing library or unreachable
PipeWire daemon makes a SPEAK fail with a normal sink error (no fallback).

---

## 3. Validation cascade

`internal/config.Validate` runs at startup before any side effect (plugin
spawn, socket bind, device open) and is also run by `voicegod -lint`. It
aggregates every failure into a single `*ConfigError` (operators see all
issues at once) and returns it via `errors.Is(err, ErrConfigInvalid)`. It
covers transports, `[server]` limits (`queue_size`, `sink_open_timeout_ms`,
`sink_prewarm_rate_hz`), observability fields (`log_format` must be
`text`/`json`; `metrics_cache_ms` must be `0..60000`; `pprof_addr` and
`metrics_addr` must pass the address normalization above),
`[ssip]` (`reply_code_profile`), `[ssip.limits]`, `[mtls]`, `[defaults]`,
`[[include.output]]` names and the
`[engines]` entries below. Unknown root keys are rejected earlier, by
`config.Load`.

The checks `Validate` runs that are specific to `[engines]`:

| Check | Field path | Failure message form |
|---|---|---|
| Entry `name` non-empty | `engines.engine[<i>].name` | "must be set" |
| `name` charset `[A-Za-z0-9][A-Za-z0-9._-]*` | `engines.engine[<i>].name` | `invalid engine name "<name>": must match ... (no whitespace/control characters)` |
| `name` length `<= 64` bytes | `engines.engine[<i>].name` | `invalid engine name "<name>": exceeds max length 64 characters` |
| `name` unique | `engines.engine[<i>].name` | `duplicate engine name "<name>" (first at engines.engine[<j>])` |
| `load` token in `{"", "eager", "lazy"}` | `engines.engine[<i>].load` | `must be "eager" or "lazy", got "<bad>"` |
| `validate` token in `{"", "warn", "strict"}` | `engines.engine[<i>].validate` | `must be "warn" or "strict", got "<bad>"` |
| Entry `output_module`, when non-empty, names a loaded sink or `"auto"` (validated for disabled entries too) | `engines.engine[<i>].output_module` | `sink "<name>" not in registry (loaded: ...)` / `"auto" requires at least one loaded output` |
| Enabled entry `config`, when non-empty, is a readable regular file | `engines.engine[<i>].config` | `plugin config "<path>" unreadable: <os err>` |
| `recovery_cooldown` in `0s..24h` (duration string) | `engines.recovery_cooldown` | `must be between 0s and 24h, got <d>` (a malformed duration fails `Load`) |
| `recovery_cooldown_max` in `1s..24h` and `>= recovery_cooldown` when recovery is enabled | `engines.recovery_cooldown_max` | `must be between 1s and 24h, got <d>` / `must be >= engines.recovery_cooldown (<cooldown>), got <max>` |
| `recovery_max_attempts` is `-1` or `1..1000` (explicit `0` rejected) | `engines.recovery_max_attempts` | `must be -1 (unlimited) or between 1 and 1000, got <n>` |
| `defaults.engine` resolves to an **enabled** entry | `defaults.engine` | `engine "<name>" is not an enabled [[engines.engine]] entry` |
| `defaults.output_module` names a loaded sink or `"auto"` | `defaults.output_module` | `sink "<name>" not in registry (loaded: ...)` / `"auto" requires at least one loaded output` |

`plugin_dir` is optional and is not schema-checked for existence at
`Validate` time. A disabled (`enabled = false`) entry is **inert**: its
`config` may point at a non-existent file, and its `name` need not match any
installed binary. Disabling is the operator's "remember this for later"
reminder.

**Binary existence is NOT checked at `Validate` time.** Discovery and binary
resolution happen at boot with the full search order (SPEC §4.1). An enabled
engine whose binary is missing is warn-excluded when other enabled engines are
available; under `validate = "strict"` a missing binary is fatal at boot; if
no enabled engine has a discoverable binary, boot is fatal (zero-engine rule).

`voicegod --lint` runs `Validate`, discovery and boot of the supervisor
without binding transports, then force-validates every enabled engine
(including lazy ones) and reports:
- config/schema, duplicate-in-dir, permission, missing plugin catalog default
  (`default_voice`/`default_language`) and global-default issues as **ERROR**;
- missing binary or spawn/handshake/version/`Validate` failure as **ERROR**
  under strict and **WARN** under warn;
- discovered-but-unconfigured binary (with config snippet), cross-directory
  shadowing, and catalog contract violations (empty voice names or duplicate
  names within the same canonical language, malformed/duplicate language tags,
  voice language not in `ListLanguages`) as **WARN**.
It exits non-zero on any ERROR; a portable release config with optional
warn-excluded engines still exits 0.

**Voice + language are NOT validated against the default engine at `Validate`
time in v2 mode.** The default engine is a subprocess plugin whose catalogue
is not yet known when the root config is parsed. SPEC §5.3 defers this check
to first spawn for lazy engines and to the boot cascade for eager engines —
both surface failures via the supervisor.

---

## 4. The engine plugins — install + config

The per-engine TOML files in `configs/engines/` are source-tree operator
templates for the in-tree plugin implementations. They are based on the
matching plugin's `<engine>.example.toml` (the plugin's own `config.go` is the
source of truth for keys and defaults). Core release packages ship only the
`configs/release/engines/espeak-ng.toml` config plus the core metadata
`/usr/share/voicego/engines/espeak-ng/plugin.json` and the
`examples/engines.d/` drop-in example. The signed v2.7 classic espeak plugin
bundle is installed per user with `voicego plugin install`, which seeds
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/espeak.toml` and writes a
managed `engines.d/espeak.toml` drop-in; a root `[[engines.engine]]` entry
with the same name overrides that drop-in. The legacy classic espeak bundle
installer and the RHVoice/piper per-user installers generate
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/{espeak,rhvoice,piper}.toml`
and append an enabled engine stanza to the user `voicego.toml`; the template
notes below describe the plugin schemas and source-tree templates.

### `configs/engines/espeak-ng.toml` — espeak-ng (latency-tier default)

Install: `apt install libespeak-ng-dev libespeak-ng-data` (Debian 13). The
data path on the owner's host is `/usr/lib/x86_64-linux-gnu/espeak-ng-data`
(NOT `/usr/share`). Recommended defaults: `default_voice = "English (America)"`
and `default_language = "en-US"` (catalogue display name and canonical BCP-47
tag; espeak-ng 1.52 accepts both display names and BCP-47 identifiers, but
`voicegod --lint` requires plugin defaults to match the catalogue exactly, and
bare `"en"` is not a catalogue name). Optional
rate bounds `rate_min`/`rate_normal`/`rate_max` (defaults 80/175/450 wpm)
override the SSIP rate mapping; set 375/500/1500 to match a speech-dispatcher
`modules/espeak-ng.conf` (`EspeakMinRate`/`EspeakNormalRate`/`EspeakMaxRate`).

### `configs/engines/espeak.toml` — classic espeak (optional out-of-core)

Optional out-of-core plugin; install per user from the signed v2.7 plugin
bundle with `voicego plugin install` ([`docs/INSTALL.md`](INSTALL.md) §5),
which seeds this config and writes a managed drop-in; the legacy bundle
installer remains available. Runtime prerequisites: `libespeak1` and
`espeak-data` (`libespeak-dev` is only needed to build the bundle). Data path
differs from espeak-ng: classic's `espeak_Initialize`
APPENDS `"espeak-data"` to the path argument, so set the value to the PARENT
directory (`/usr/lib/x86_64-linux-gnu` on the owner's host) or leave it empty
for the compiled-in default. Different voice names than espeak-ng (`"default"`
for en, `"russian"` for ru — NOT `"en"` / `"Russian"`). Optional rate bounds
`rate_min`/`rate_normal`/`rate_max` (defaults 80/175/450 wpm) work the same
way as in espeak-ng (see `modules/espeak.conf` for the speech-dispatcher
equivalents).

### `configs/engines/rhvoice.toml` — RHVoice (ru + extra variety)

Optional out-of-core plugin; install per user with the RHVoice bundle
installer ([`docs/INSTALL.md`](INSTALL.md) §5). Runtime prerequisites:
`librhvoice5` plus at least one `rhvoice-*` voice package (for example
`rhvoice-russian` or `rhvoice-english`, or an individual voice package;
Debian non-free / Ubuntu multiverse). `librhvoice-audio2` is not needed. Voice
data lives under `/usr/share/RHVoice` (or the installer's `--data-path`). The
preferred default is the Russian voice `Irina`. Voice names are
**case-sensitive**: English voices are `Alan`, `Bdl`, `Clb`, `Slt`, plus
`Evgeniy-Eng`, `Lyubov`; Russian voices include `Irina`, `Evgeniy-Rus`,
`Vitaliy-ng`. If only English voices are installed, configure e.g.
`default_voice = "Alan"` and `default_language = "en"`. An unknown default
voice produces an actionable error listing the available voices (and the
exact-case spelling when only case differs). **Cold-load watchlist:** ~192 ms
on first SPEAK after spawn (catalogue + glue load); eager engines are warmed at
boot by the supervisor's warmup synthesis (`engine warmed` log), which moves
that cost out of the first user SPEAK.

### `configs/engines/piper.toml` — Piper-VITS (quality tier; template lazy)

Optional out-of-core plugin; install per user with the piper catalog bundle
([`docs/INSTALL.md`](INSTALL.md) §5). Since 1.2.0 the plugin links the pinned
external Piper C ABI static library (`Ravino/voicego-engine-piper`) and ships
the declared sherpa-onnx/ONNX Runtime runtime libraries under `lib/`. VITS
voice models are catalog data assets (or user-supplied): each bundle is a
subdirectory with `<voice>.onnx`, optional `<voice>.onnx.json`, `tokens.txt`
and `espeak-ng-data/`; the voice name is the `.onnx` stem. Catalog models come
from the engine repository's `voicepacks-v1` release; the frozen legacy
installer's `--models-dir` defaults to
`${XDG_DATA_HOME:-~/.local/share}/voicego/models` and is written as an absolute
`models_path` into the generated config (the plugin does not expand `~` or
environment variables). The source template's `models_path = /tmp/sherpapiper`
is a legacy research default, not what the catalog install uses.

**Cold-load watchlist:** ~1.1 s on first SPEAK after spawn (onnxruntime model
open + warmup). `load = "lazy"` overlaps this with the SET OUTPUT_MODULE
216-instant path (SPEC §3.1), so the cold-load lands during the gap before
the first SPEAK rather than blocking it.

`num_threads = 4` is owner-frozen — deliberately not 8 — to leave headroom
for the sink's RT-thread (audio-out is sacred; click in output is
unacceptable) and the engine's supervisor goroutine.

Both the espeak-ng and classic espeak plugin configs also accept the optional
`capital_pitch_rise` (default 800; espeakCAPITALS value for
`SET CAP_LET_RECOGN none`), `pitch_range_baseline` (0..100, default 50; native
`espeakRANGE` for SSIP `PITCH_RANGE` 0) and `sound_icons_dir` (default empty;
`<dir>/<name>.wav|.ogg` enables `<audio>` for `SOUND_ICON`). The existing
`punctuation`/`capitals` keys are operator defaults; an explicit client
`SET PUNCTUATION`/`SET CAP_LET_RECOGN` overrides them per message. Since v2.4
a plugin reports its configured punctuation default through
`EngineInfo.default_punctuation` (contract MINOR 3; canonical
`none|some|most|all`), and `voicegod` uses it for `GET PUNCTUATION` when the
client has not issued an explicit `SET PUNCTUATION` — `voicegod` itself never
parses the plugin TOML. In the shipped set, espeak-ng and espeak accept
`none|some|all`, rhvoice accepts `none|some|all` (native `default` is reported
as empty), piper reports empty, and the stub plugin accepts
`none|some|most|all` (default `none`). Empty, an invalid value, or a plugin
minor below 3 yields `none`. See `configs/engines/espeak-ng.toml` and
`espeak.toml`.

When the operator needs the classic-vs-ng behaviour differences (different
voice catalogue, different punctuation semantics), install and enable classic
espeak per user.

---

## 5. Migration — Phase-1/2/3 → Phase-4 (v2)

The Phase-1/2 in-process engine model (compile-time registry via
`engine.Register` in each plugin's `init()`; engine config under
`[[include.speech]]`) is **superseded** by `[engines]` + spawned plugin
binaries. The one operator-visible config break:

| Phase-1/2 (legacy) | Phase-4 (v2) |
|---|---|
| `[[include.speech]] path = "/etc/voicego/engines/espeak-ng.toml"` | `[[engines.engine]] name = "espeak-ng" / config = "..."` |

`[[include.output]]` for sinks is **retained** unchanged — sinks stay
in-process and the operator's existing sink config files keep working.

`[server].socket` keeps its legacy compat-alias for plain pre-Phase-3 configs:
when NO `[transports.*]` section is present in the loaded TOML, Load
synthesises an enabled `transports.unix` from `[server].socket`. When ANY
`[transports.*]` section IS present, the transports config is authoritative
and `[server].socket` (if also set) is IGNORED with a startup WARN. See
`internal/config/load.go` for the exact heuristic.

The legacy in-process engine validation path (`[[include.speech]]` →
`engines map[string]engine.Engine` registry → `Validate` cascade) is still
exercised by the Phase-1/2 in-process test harness. Operators on a v2 install
should not need either: they configure `[engines]` and `Validate` switches
to the v2 cascade automatically when it sees `[engines]` non-empty.

---

## 6. Runtime integration with systemd (sd_notify, watchdog, socket activation, shutdown)

None of these are `voicego.toml` keys; they are environment variables and one
command-line flag consumed at runtime. The shipped unit files live under
`contrib/systemd/` (see `contrib/systemd/README.md`).

### sd_notify and watchdog

| Input | Behaviour |
|---|---|
| `NOTIFY_SOCKET` | Path or abstract (`@name`) UNIX datagram socket for `sd_notify`. Unset → every notification is a silent no-op. A missing/unreachable socket is treated as "not sent" (debug log), never fatal. |
| `WATCHDOG_USEC` | Enables the systemd watchdog keepalive. voicegod sends `WATCHDOG=1` every `WATCHDOG_USEC / 2`, clamped to 100 ms..30 s. Ignored when unset/malformed. |
| `WATCHDOG_PID` | When set, the watchdog is enabled only if it equals voicegod's PID (systemd sets this). |

Notification sequence:

- `READY=1` is sent once, after `Server.Serve` has launched every accept loop
  (`<-srv.Started()`) and before the first client is served. `-lint` never sends
  READY or STOPPING.
- `WATCHDOG=1` is withheld while the predicate is false: the server accept
  loops are not all alive or the supervisor has begun shutdown (`Alive()`
  false). Engine state — including terminal `DEAD`/`EXCLUDED` — never withholds
  keepalives (ADR-0022 §2.4, amending ADR-0014 §1.5/ADR-0004 §2.2); engine
  faults stay visible via state/metrics/`503` and are retried in-process.
  `Supervisor.Healthy()` remains the engine-availability diagnostic matrix
  (READY/BUSY/HANDSHAKING/RESTARTING/DISCOVERED, lazy REGISTERED, or
  recoverable `DEAD`). A failed notify write retries up to 3 attempts with
  `clamp(interval/4, 1ms, 1s)` delay; `sdnotify` bounds each write to 1 s. The
  predicate failure is logged at WARN.
- `STOPPING=1` is sent immediately on SIGTERM/SIGINT (before the drain phases)
  and stops the watchdog pinger.

### Socket activation

systemd passes listening sockets via the standard `LISTEN_FDS` /
`LISTEN_PID` / `LISTEN_FDNAMES` variables (fds start at 3):

| Variable | Behaviour |
|---|---|
| `LISTEN_FDS` | Number of inherited sockets. Unset/empty/`0` → normal bind (no activation). |
| `LISTEN_PID` | Required to match voicegod's own PID. A mismatch (or malformed value) logs a WARN and falls back to the normal UNIX bind without closing any inherited descriptor. |
| `LISTEN_FDNAMES` | Colon-separated names; missing entries default to `unknown`. Selection order: exactly one descriptor named `voicego`, else exactly one named `ssip`, else the sole descriptor when `LISTEN_FDS=1`. Ambiguous/unrecognised sets are a startup error. |

Activated-mode rules:

- Activation requires `transports.unix.enabled = true`; otherwise startup fails
  with an explicit error.
- Activation with `transports.unix.mtls_enabled = true` is rejected explicitly
  in this release (use a filesystem-gated plain UNIX socket or a non-activated
  mTLS listener).
- The activated socket is adopted without `mkdir` or stale-socket removal. The
  sidecar instance lock (`<path>.lock`) is still taken; a second instance fails
  without unlinking the path. The inherited descriptor is verified to be the
  socket currently at `transports.unix.path` (filesystem inode identity via
  Linux `unix_diag`, with a `/proc/net/unix` fallback) before serving.
- `Close` leaves the socket path intact (systemd owns it); no unlink occurs.
  Unselected inherited fds are closed with a WARN.
- A connection queued while the daemon restarts is accepted by the next
  instance; the path inode does not change.

### Engine child environment and file descriptors

Engine plugin children receive a sanitized host environment: `LISTEN_FDS`,
`LISTEN_PID`, `LISTEN_FDNAMES`, `NOTIFY_SOCKET`, `WATCHDOG_USEC`,
`WATCHDOG_PID`, `VOICEGO_DAEMONIZED`, every `VOICEGO_ENGINE_*` control
variable (including `VOICEGO_ENGINE_STANDALONE`), host `PLUGIN_*` handshake
variables and stale magic-cookie / `VOICEGO_PLUGIN_CONFIG` entries are
stripped; the supervisor then adds the contract magic cookie and — only when
the entry's `config` is non-empty — `VOICEGO_PLUGIN_CONFIG=<path>`.
go-plugin's synthetic handshake environment overrides any host value, and the
supervisor sets `SkipHostEnv` so go-plugin does not re-append the raw host
environment. The rest of the environment (HOME, PATH, TMPDIR, locale, `XDG_*`,
model paths, audio env) is preserved. Under socket activation the daemon
claims the selected listener and closes unselected descriptors before starting
any eager engine, so child processes never inherit the listening socket or
activation descriptors. Engine plugins are trusted native code running as the
daemon's user; v2.2 enforces safe binary/directory permissions and environment
hygiene but provides no sandbox (`docs/PLUGIN_CONTRACT.md` §5).

### UNIX socket path validation

`config.Validate` requires an enabled `transports.unix.path` to be non-empty,
absolute, cleaned (`filepath.Clean`-stable), free of NUL bytes and at most 100
bytes long (leaving margin under Linux's 108-byte `sun_path` limit).

### Shutdown grace and phases

`-shutdown-grace <duration>` (default `5s`) bounds graceful shutdown. A value
`<= 0` selects force-abort: normal shutdown gets zero budgets, so phases only
perform synchronous, non-blocking teardown initiation (cancel sessions/workers,
process-group SIGKILL) and return without drain waits. Startup error cleanup
uses a fresh bounded context with the component default (`5s`) when grace is
`<= 0`. The caller's context is a hard upper bound. Phases run in this order
with budgets derived from the remaining grace:

1. stop accepting (close listeners; activated socket path preserved);
2. session drain (budget 20% of grace, default 1 s): new
   SPEAK/CHAR/KEY/SOUND_ICON get `502 ERR SERVER SHUTTING DOWN`, idle sessions
   flush and close; sessions with active requests may finish within this
   window, then remaining sessions are cancelled and closed;
3. dispatcher drain (40% of grace, reserving 35% for engines plus
   `max(500ms, 10%)` for sink close): refuse new work, cancel queued with
   `703`, wait active up to the phase budget, then cancel remaining active and
   join workers;
4. engine supervisor shutdown (remaining minus sink reserve): parallel
   Shutdown RPC → bounded Kill → process-group SIGKILL; engines run in their
   own process groups with `Pdeathsig`;
5. close sinks (after workers and engines stopped);
6. auxiliary stop (metrics reporter final snapshot, pprof shutdown, TLS watcher
   stop, serve join).

An active utterance therefore gets at most the phase-2 session-drain window
(20% of `-shutdown-grace`, 1 s at the 5 s default) before its session is
cancelled and the client sees `703`/EOF; it is not guaranteed the full grace.

Every phase logs one INFO line `voicegod: shutdown phase` with `phase`,
`duration_ms`, `err`, and the run ends with `voicegod: stopped` carrying
`total_ms`, `phases_ok` and `budget_exhausted`. Startup error paths after the
supervisor was booted use a fresh bounded context derived from the same grace,
never a possibly-cancelled root context.

#### Shutdown exit-code contract

- **Grace budget exhausted / intentional stop => exit 0.** A phase whose only
  errors are `context.DeadlineExceeded` or `context.Canceled` (including a
  joined error whose constituents are all context errors) means the shutdown
  budget ran out during an intentional `SIGTERM`/`SIGINT`/`systemctl stop`.
  Every phase still initiated its bounded teardown (cancellations,
  process-group SIGKILLs, best-effort sink close), so the daemon logs one WARN
  `voicegod: shutdown grace budget exhausted in phase` (`phase`, `duration_ms`,
  `err`), keeps `phases_ok=true`, and `voicegod` **exits 0**. This includes an
  active utterance still draining when the phase budget expires, and
  `-shutdown-grace <= 0` with zero sessions (already-expired phase deadlines
  whose phases return only context errors; `Server.DrainSessions` returns nil
  when no sessions remain). Under `Restart=on-failure` an intentional stop is
  therefore not recorded as a failed unit.
- **Genuine teardown error => exit 1.** Any non-context error from a phase
  (for example a sink `Close` returning an I/O error, a non-context engine
  shutdown failure, or an auxiliary endpoint shutdown error) logs one WARN
  `voicegod: shutdown phase failed`, clears `phases_ok`, and makes `run`
  return `voicegod: shutdown phases failed` (non-zero exit). A serve panic or
  unexpected `Server.Serve` exit without shutdown still returns a non-zero
  error.
- `-shutdown-grace <= 0` still selects zero budgets (normal shutdown phases
  only initiate non-blocking cancellation/process-group kills); the exit code
  follows the same rule: budget/context errors are not failures, real teardown
  errors are. Startup-error cleanup after supervisor boot uses the fresh 5 s
  default context as described above.

### SIGHUP handling (v2.7)

`SIGHUP` is installed unconditionally for the daemon lifetime. In v2.7 it
drives the full configuration reconcile described in §1.6 and
[`CLI.md`](CLI.md) §4:

- The reload worker runs the mTLS reload first and independently of config
  reconciliation, via `ReloadWithResult`: with mTLS enabled it reloads the
  server cert/key and revoked set (same path as the file watcher; see
  `MTLS_SETUP.md`), recording `last_reload.mtls.outcome` as `unchanged`,
  `reloaded`, `failed`, `disabled` (mTLS not configured), or `skipped`.
- It then reconciles config. Repeated `SIGHUP`s while a reload is in flight
  coalesce. The worker loads the recorded `config_path`, merges
  non-reloadable current sections with reloadable candidate sections,
  validates, prepares new/replaced eager engines, and atomically commits or
  rejects; a rejected candidate leaves the running configuration active and
  records the error. Restart-required differences are reported in
  `restart_required`/`restart_required_files` and remain on the active
  snapshot until restart. After a successful commit the worker re-probes
  `auto` output candidates and resets sticky auto selections for the next
  request (no-op reloads still re-probe but report no changed keys).
- With mTLS disabled it still processes the same `SIGHUP` config reconcile; it
  does **not** fall through to Go's default SIGHUP disposition (which would
  terminate the daemon). Logging is at the daemon's configured level, and
  outcomes are recorded in `runtime.json`.

Reloadable and restart-required keys are listed in §1.6. A live reload cannot
change `[server]`, listener, SSIP limit, `[mtls]` structure, or output endpoint
sets; restart the service for those.

---

## 7. Cross-references

| Topic | File |
|---|---|
| Architecture overview | `docs/ARCHITECTURE_V2.md` |
| CLI, exit codes, verified reload, runtime.json | [`CLI.md`](CLI.md) |
| Plugin catalog, bundles, trust, ledger | [`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) |
| v2.6 → v2.7 migration | [`MIGRATION.md`](MIGRATION.md) |
| Engine plugin contract (normative) | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) |
| Plugin developer guide | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| Engine gRPC contract + lifecycle | `docs/SPEC_V2.md` §1–§7 |
| Plugin discovery + handshake | `docs/SPEC_V2.md` §4 |
| Transports (UNIX / TCP, idle, limits) | `TRANSPORTS.md` (repo root) |
| mTLS (cert/key/CA/revoked, reload) | `MTLS_SETUP.md` (repo root) |
| Crash + restart policy | `docs/SPEC_V2.md` §6 |
| Per-engine empirical perf numbers | the engine plugin's `<engine>.example.toml` header + this doc §4 |
| Planner bounds / preemption ADRs | `docs/adr/0001-output-sink-ownership.md`, `docs/adr/0002-bounded-priority-queue.md` |
| Output sink routing (`auto`, per-engine override) | `docs/adr/0010-output-sink-routing.md` |
| Native PipeWire sink (dlopen) | `docs/adr/0011-native-pipewire-sink-dlopen.md` |
| Observability HTTP endpoints and logging | `docs/adr/0012-observability-http-and-logging.md` |
