# Deployment (voicego v2)

Operator deployment guide. Filesystem layout, sample systemd unit, sink
choice, mTLS pointer, and the 4.13.5 supervisor warmup-on-eager.

For the schema reference see `docs/CONFIG.md`. For the migration walkthrough
from earlier voicego see `docs/MIGRATION.md`. For the per-engine details see
`docs/ENGINES.md`. For the 4.14 listening-acceptance runbook see
`docs/LISTENING.md`.

---

## 1. Filesystem layout

### Binaries

| Path | Purpose |
|---|---|
| `/usr/bin/voicegod` (system) or `~/.local/bin/voicegod` (per-user) | The orchestrator. Links no TTS library; only the in-process sink CGO (`libasound`, `libjack`, `libsamplerate`). The native PipeWire sink is built with `pipewire_real` and dlopens `libpipewire-0.3.so.0` at runtime, so `voicegod` has no hard `libpipewire` `DT_NEEDED` and still starts without the library. |
| `/usr/bin/voicego` (or `$PREFIX/bin/voicego`) | Control and plugin-manager CLI (`voicego ctl ...`, `voicego plugin ...`); static pure-Go (`CGO_ENABLED=0`), links no TTS/audio/PipeWire libraries. Shipped by release packages and `make install`. |
| `/usr/bin/voicego-plugin` (or `$PREFIX/bin/voicego-plugin`) | Developer CLI for scaffolding and conformance-checking third-party engine plugins (`init`/`check`). Not an engine binary (not discovered as `voicego-engine-*`); shipped by release packages and used with the attached source snapshot (no vendored Go modules — offline builds need a warm Go module cache). |
| `/usr/libexec/voicego/voicego-engine-espeak-ng` | Core espeak-ng plugin (`-tags espeak_ng_real`) |
| `/usr/share/voicego/engines/espeak-ng/plugin.json` (or `$PREFIX/share/voicego/...`) | Core engine metadata (schema 1 manifest: compatibility, runtime requirements, config schema); installed by packages and `make install` for host lookup and `voicego plugin`. |
| `/usr/local/libexec/voicego/voicego-engine-*` | Fallback search path for locally-built engines (SPEC_V2 §4.1) |
| `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/` | Per-user optional out-of-core plugin directory (classic espeak, RHVoice, piper, Newfon), searched before system paths; piper's shared libraries live in its `lib/` subdirectory |

Release packages (`.deb`, tarball via `packaging/build_packages.sh`, and the
Arch package built from the same stage under `packaging/arch/`) install
`voicegod`, the `voicego` control/plugin CLI and (when staged by the release
build) `voicego-plugin` to `/usr/bin`, the core engine plugin (`espeak-ng`) to
`/usr/libexec/voicego` with its metadata at
`/usr/share/voicego/engines/espeak-ng/plugin.json`, configs to `/etc/voicego`,
systemd user units to `/usr/lib/systemd/user`, and plugin docs/examples
(including `examples/engines.d/espeak.toml`) under `/usr/share/doc/voicego/`.
Classic espeak, RHVoice and piper are optional out-of-core plugins not included
in release packages; they ship as signed schema-2 bundles for
`voicego plugin install` (managed user drop-in and seeded config). The legacy
per-user bundle installers were removed in ADR-0024 Phase 5; older published
bundles remain installable from the immutable catalog. See
[`docs/INSTALL.md`](INSTALL.md) §5. End-user install instructions are in
[`docs/INSTALL.md`](INSTALL.md).

`make install` is the one-shot **core** real install: it builds `voicegod` with
`alsa_real,jack_real,pipewire_real`, the pure-Go `voicego` CLI and the core
engine plugin (`espeak-ng`) with its own real tag, then installs the binaries,
core metadata and engine example configs. Optional classic espeak, RHVoice and
piper plugins are not installed by `make install`; classic espeak uses
`make espeak-bundle` + `voicego plugin install`, and RHVoice/piper use
`make rhvoice-bundle` / `piper-bundle` + `voicego plugin install`. Builds require Go
1.26+
(`go.mod` pins `go 1.26.0`, `toolchain go1.26.12`); core real-backend builds
need the native dev packages listed in `README.md` and `make real-prereqs`
(which also reports optional out-of-core classic espeak/RHVoice/piper
prerequisites; the
`pipewire_real` daemon build additionally needs the PipeWire 0.3 headers,
`pkg-config libpipewire-0.3`; `libpipewire-0.3.so.0` is dlopened at runtime,
never hard-linked):

```bash
make install PREFIX=$HOME/.local     # per-user install
# or: sudo make install PREFIX=/usr  # system install
```

Individual targets (`install-engine-<name>`, `install-voicegod`) exist for
partial installs. `PREFIX` defaults to `/usr`; `DESTDIR` is supported for
staged packaging.

`make verify-ldd` asserts the hard invariant over `voicegod`, the pure-Go
`voicego` control CLI and the core engine plugin (`espeak-ng`): voicegod links
zero TTS libs and only the audio CGO libraries; `voicego` links no
TTS/audio/PipeWire libraries; the core engine plugin links only
`libespeak-ng`, never classic `libespeak`. The check fails non-zero on a
violation and is used by the
release checks (it needs the native dev packages for the core engine).
Optional classic espeak, RHVoice and piper bundles perform their own
runtime/linkage checks in the bundle builders and installers. Run it after
every core build.

### Configuration

| Path | Purpose |
|---|---|
| `/etc/voicego/voicego.toml` or `$XDG_CONFIG_HOME/voicego/voicego.toml` | Root config voicegod parses (the user path is probed first when present, otherwise `/etc/voicego/voicego.toml`; pass `-config` to override). `[server]` / `[transports.*]` / `[ssip.*]` / `[mtls.*]` / `[defaults]` / `[engines]` / `[[include.output]]`. Unknown root keys are rejected. Schema in `docs/CONFIG.md`. |
| `/etc/voicego/engines/<name>.toml` | Per-plugin config. **voicegod NEVER opens these.** The path is handed to the plugin via `VOICEGO_PLUGIN_CONFIG` at spawn (SPEC_V2 §4.6). The plugin parses it itself. |
| `/etc/voicego/outputs/alsa.toml`, `alsa-pipewire.toml`, `jack2.toml`, `pipewire.toml` (etc.) | In-process sink config (FROZEN — `[[include.output]]`). `configs/outputs/` ships `alsa.toml`, the desktop PipeWire variant `alsa-pipewire.toml` (same sink name `alsa`; include one or the other), `jack2.toml`, and the native PipeWire sink `pipewire.toml`. |
| `/etc/voicego/mtls/` | mTLS material (server cert/key, CA bundle, revoked-serials). Only consulted when a transport sets `mtls_enabled = true`. See `MTLS_SETUP.md` (repo root). |

The sample `configs/voicego.toml.example` is the source-tree operator starting
point. **Packaged releases use `configs/release/`** instead, installed by
`packaging/build_packages.sh` into `usr/share`/`etc`:
`configs/release/voicego.toml` (the core engine `espeak-ng` enabled with
`validate = "warn"`, canonical nested UNIX socket, `[defaults]` engine
`espeak-ng`/language `en`/voice `en` and `output_module = "auto"`, with the
native `pipewire.toml` and `alsa.toml` outputs included),
`configs/release/engines/espeak-ng.toml`, and copies of `alsa.toml`,
`alsa-pipewire.toml`, `jack2.toml` and `pipewire.toml` under
`configs/release/outputs/`. The source-tree sample
`configs/voicego.toml.example` keeps `output_module = "alsa"` (include
`pipewire.toml` and switch to `"auto"` or `"pipewire"` explicitly) and
contains only the core `espeak-ng` engine block. Optional out-of-core classic
espeak is installed per user from its signed v2.7 plugin bundle with
`voicego plugin install`, which seeds
`~/.config/voicego/engines/espeak.toml` and writes a managed drop-in
`~/.config/voicego/engines.d/espeak.toml` (a root `[[engines.engine]]` entry
overrides it; see `examples/engines.d/espeak.toml`). RHVoice and piper
configs are generated per user by their installers
(`~/.config/voicego/engines/{rhvoice,piper}.toml`) with stanzas appended to
the user `voicego.toml`; the legacy classic installer also appends a stanza.
Release packages carry no optional-engine configs (only core espeak-ng);
the classic template ships at `configs/engines/espeak.toml` and in the plugin
bundle.
Notable differences from the hand-copied source layout:

- `engines/espeak-ng.toml` leaves the `voice_data_path` key commented out (it
  is omitted from the effective config, so libespeak-ng uses its compiled-in
  path — portable across multiarch directories); when the catalog
  `espeak-ng-data` asset is installed, the catalog binding seeds
  `voice_data_path` with the engine data root
  (`$XDG_DATA_HOME/voicego/engines/espeak-ng/data`, whose `espeak-ng-data/`
  child holds the asset) unless the user already set a genuine path. It also
  sets
  `default_voice = "English (America)"` / `default_language = "en-US"` so the
  plugin defaults match espeak-ng 1.52's real catalogue (bare `en` is not a
  catalogue voice/language name; `-lint` checks exact membership).
- Optional classic espeak (`configs/engines/espeak.toml`, installed per user)
  leaves `voice_data_path` unset (or sets the parent of `espeak-data/`; the
  catalog `espeak-data` binding seeds that parent directory), and
  keeps classic names `default`/`en`.
- Newfon's `newfon.example.toml` omits both `data_path` and
  `rulex_dictionary` and sets `use_rulex = false`. Installing the catalog
  `newfon-rulex-data` asset seeds `data_path` with the engine data root
  (`$XDG_DATA_HOME/voicego/engines/newfon/data`, containing `rulex/rulex.db`
  and `rulex/locale/`); a plain engine install leaves `data_path` unset and
  Rulex disabled.
- Kadet's `kadet.example.toml` uses `data_path` for voice packs; installing
  the recommended `kadet-voice-egor` asset seeds
  `$XDG_DATA_HOME/voicego/engines/kadet/data` with `egor/{meta.tsv,pack.json,units.pcm}`.
- Tremola uses `data_path` for its full voice pack; installing the recommended
  `tremola-voice-full` asset seeds `$XDG_DATA_HOME/voicego/engines/tremola/data`
  with `full/{meta.tsv,pack.json,manifest.json,voice.pcm,dicts/*.tsv,...}`.
- An unavailable enabled engine (missing plugin binary, `libespeak*` or, for
  optional RHVoice, `librhvoice*`, voice data, or piper model/libs) is
  excluded with a WARN and the daemon serves the remaining engines; boot is
  fatal only with zero available engines. If `[defaults].engine` is excluded,
  the daemon warns and falls back to the first available enabled engine. A
  lazy engine is excluded on first use unless `load = "eager"` (the piper
  installer writes `load = "eager"`); `voicegod -lint` logs excluded engines
  as WARNs (not errors). See `docs/INSTALL.md` §5 for toggle instructions.

For a manual system install from the source tree, copy
`configs/voicego.toml.example` to `/etc/voicego/voicego.toml`; for the
per-user layout used by `contrib/systemd/voicegod.service`, copy it to
`~/.config/voicego/voicego.toml` and adjust its paths (`/etc/voicego/...` →
`~/.config/voicego/...`, `/usr/libexec/voicego` → `~/.local/libexec/voicego`).
The release tarball's `packaging/install.sh` performs these rewrites
automatically.

```bash
sudo install -m0755 -d /etc/voicego/engines /etc/voicego/outputs
sudo install -m0644 configs/voicego.toml.example /etc/voicego/voicego.toml
sudo install -m0644 configs/engines/espeak-ng.toml /etc/voicego/engines/espeak-ng.toml
# Optional out-of-core classic espeak/RHVoice/piper configs are generated per
# user by their bundle installers (docs/INSTALL.md §5), not copied from
# configs/engines/.
sudo install -m0644 configs/outputs/alsa.toml /etc/voicego/outputs/alsa.toml
# Desktop PipeWire variant instead of alsa.toml (same sink name "alsa" —
# point [[include.output]] at this file and remove the alsa.toml include):
# sudo install -m0644 configs/outputs/alsa-pipewire.toml /etc/voicego/outputs/alsa-pipewire.toml
# optional native PipeWire sink: configs/outputs/pipewire.toml
# sudo install -m0644 configs/outputs/pipewire.toml /etc/voicego/outputs/pipewire.toml
# optional JACK sink: configs/outputs/jack2.toml
```

Edit each `<name>.toml` to match the host's reality — espeak-ng's data
directory on Debian 13 is `/usr/lib/x86_64-linux-gnu/espeak-ng-data` (NOT
`/usr/share/espeak-ng-data`); set `voice_data_path` to the directory containing
`espeak-ng-data/` (e.g. `/usr/lib/x86_64-linux-gnu`) — libespeak-ng probes
`<path>/espeak-ng-data` first and then `<path>` itself, so the data directory
also works. For optional plugins,
the piper installer writes
an absolute `models_path` (default
`${XDG_DATA_HOME:-~/.local/share}/voicego/models`; the source template's
`/tmp/sherpapiper` is a legacy research default), and RHVoice data lives at
`/usr/share/RHVoice` or the installer's `--data-path`, and classic espeak's
`voice_data_path` is the parent directory containing `espeak-data/`. Newfon's
`data_path` is the directory containing `rulex/rulex.db` (and `rulex/locale/`)
— normally seeded to the engine data root by the `newfon-rulex-data` catalog
binding. See
`docs/ENGINES.md`, `configs/engines/*.toml` and `docs/INSTALL.md` §5 for
per-host specifics.

Validate before starting (does not bind transports; runs the same schema and
catalog checks as boot):

```bash
voicegod -lint -config /etc/voicego/voicego.toml
```

---

## 2. systemd

voicegod is a Linux a11y component consumed by Orca, which runs in the
user's session. The deployed unit is therefore a **systemd USER service**,
not a system service. The shipped units and drop-ins live in
`contrib/systemd/`:

| File | Purpose |
|---|---|
| `voicegod.service` | Canonical user service (`Type=notify`, watchdog, limits, strict sandbox) |
| `voicegod.service.hardened` | Legacy compatibility filename with the same unit directives as `voicegod.service`; its header comment explains the legacy name. Install `voicegod.service` |
| `voicegod.socket` | Optional socket-activation unit for the plain UNIX transport |
| `voicegod-socket.conf` | Drop-in adding socket activation (`Requires=/After=voicegod.socket`, `RuntimeDirectoryPreserve=yes`) |
| `voicegod-limits.conf` | Commented optional tuning drop-in (memory/CPU/nofile) |

### 2.1 Unit profile

`voicegod.service` runs the per-user layout with only the v2 flags (`-config`,
`-shutdown-grace`, `-lint`, `-version`, plus optional `-metrics-addr` /
`-pprof-addr` overrides), reports readiness over sd_notify, exposes a
watchdog, and relies on `KillMode=mixed` to reap engine children without any
kill-by-name pre-step:

```ini
[Unit]
Description=VoiceGo SSIP-compatible speech server
Documentation=https://github.com/Ravino/voicego
After=pipewire.service wireplumber.service pipewire-pulse.service
StartLimitIntervalSec=120
StartLimitBurst=10

[Service]
Type=notify
NotifyAccess=main
WatchdogSec=30s
TimeoutStartSec=120s
TimeoutStopSec=15s
Restart=on-failure
RestartSec=1s
SuccessExitStatus=0
ExecStart=%h/.local/bin/voicegod -config %h/.config/voicego/voicego.toml

KillMode=mixed
RuntimeDirectory=voicego
RuntimeDirectoryMode=0700
StateDirectory=voicego
StateDirectoryMode=0700
CacheDirectory=voicego
CacheDirectoryMode=0700

LimitNOFILE=8192
LimitMEMLOCK=64M
LimitRTPRIO=95

NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%S/voicego %t/voicego %C/voicego
PrivateTmp=false
ProtectControlGroups=true
ProtectKernelModules=true
ProtectKernelTunables=true
RestrictRealtime=false

[Install]
WantedBy=default.target
```

Paths used by the unit:

| Item | Path | Owner / mode |
|---|---|---|
| Root config (read-only) | `%h/.config/voicego/voicego.toml` | user; engine configs `~/.config/voicego/{engines,outputs}/` |
| UNIX socket (standalone) | `%t/voicego/voicego.sock` = `$XDG_RUNTIME_DIR/voicego/voicego.sock` | daemon, 0600; dir 0700 |
| Instance lock | `<socket>.lock` | daemon, in `%t/voicego` |
| go-plugin sockets | `%t/voicego/plugins/` | daemon, 0700; go-plugin `plugin-dir*` removed on kill/reaped at startup |
| UNIX socket (activated) | `%t/voicego/voicego.sock` | `voicegod.socket`, `SocketMode=0600`, dir `DirectoryMode=0700` |
| Durable state | `%S/voicego` = `~/.local/state/voicego` | daemon, 0700 |
| SIGUSR2 pprof bundles | `~/.local/state/voicego/profiles/` (`$XDG_STATE_HOME/voicego/profiles`, `/tmp` fallback) | daemon, dir 0700, files 0600 |
| Logs | systemd user journal (stderr, default) or the optional rotating `[server].log_file` (`log_rotate_mb`/`log_rotate_keep`, mode `0600`); `[server].log_format` `text` or `json` | journald owns persistence/rotation for journald (`Storage=persistent` if needed); `log_file` rotates in-daemon and its parent dir must exist |

### 2.2 Readiness, watchdog and shutdown

- `Type=notify` + `NotifyAccess=main`: `READY=1` is sent only after config
  validation, supervisor boot, sink/TLS construction and all accept loops are
  running. `TimeoutStartSec=120s` bounds eager startup (30 s engine handshake +
  30 s warmup per engine, in parallel). A build that never sends `READY=1`
  will time out under this unit type.
- `WatchdogSec=30s`: the daemon pings `WATCHDOG=1` every 15 s only while the
  server accept loops are alive and the supervisor has not begun shutdown
  (`Supervisor.Alive()`); engine state — including terminal `DEAD`/`EXCLUDED`
  — never withholds the keepalive (ADR-0022, amending ADR-0014 §1.5 and
  ADR-0004 §2.2). Engine faults stay visible via state/metrics/`503` and are
  retried in-process instead of restarting the daemon under load. A failed
  notify write retries up to 3 attempts with `clamp(interval/4, 1ms, 1s)`
  delay and each write has a 1 s timeout; a truly stuck daemon still expires
  `WatchdogSec`.
- **Engine recovery policy (v2.4, ADR-0014):** global `[engines]` keys
  `recovery_cooldown` (default `10s`, `0s` disables recovery and restores v2.3
  terminal `DEAD` after the crash budget), `recovery_cooldown_max` (default
  `5m`, cap on the exponential cooldown) and `recovery_max_attempts` (default
  `5`, `-1` unlimited, `0` rejected) control post-`DEAD` probes. Defaults give
  probe deadlines of roughly 10, 30, 70, 150 and 310 s after hard-failure
  `DEAD` (after the 1/2/4/8/16 s crash backoff), so a permanently broken engine
  reaches terminal `DEAD` about 5 minutes after `DEAD`; timeout-class failures
  never reach terminal and are retried with capped exponential timeout
  quarantine cooldowns (ADR-0022).
  Recovery is rate-limited and observable via
  `voicegod_engine_recovery_attempts_total`/`_failures_total`/`_recoveries_total`,
  `voicegod_engine_recovery_pending` and the
  `voicegod_engine_recovery_cooldown_seconds` histogram (see `docs/CONFIG.md`
  `[engines]` and `docs/ENGINE_CONTRACT.md` §8b).
- On SIGTERM/SIGINT the daemon sends `STOPPING=1` and drains in bounded phases
  within `-shutdown-grace` (default 5 s). The session-drain phase gets 20% of
  the grace (1 s default), so an active utterance is allowed to finish only in
  that window before its session is cancelled; a `-shutdown-grace <= 0` forces
  immediate cancellation/process-group kills on normal shutdown (startup-error
  cleanup after supervisor boot falls back to a fresh 5 s bounded context; see
  `docs/CONFIG.md` "Shutdown grace and phases"). **Exit-code contract:** a
  phase that ends only because its budget expired (`context.DeadlineExceeded` /
  `context.Canceled`, including the zero-budget `-shutdown-grace <= 0` case)
  logs a WARN `voicegod: shutdown grace budget exhausted in phase` and exits
  **0**; any genuine teardown error (for example a sink close I/O error) logs
  WARN `voicegod: shutdown phase failed` and exits **1**. Under
  `Restart=on-failure`, an intentional stop is therefore not a failed unit.
  `TimeoutStopSec=15s` leaves room for teardown before `KillMode=mixed` sends
  SIGKILL to the whole cgroup.
- `SIGHUP` is always handled and never terminates the daemon. In v2.7 it
  triggers both the full configuration reconcile (reloading `[engines]` and
  `[defaults]` changes live via snapshot swap and engine reconcile; changes to
  `[server]`, `[transports.*]`, `[ssip.limits]`, `[mtls]` structure, the
  `[[include.output]]` set, or output endpoint files are reported as
  `restart-required` and stay on the active snapshot until restart) and the
  independent mTLS reload path (`ReloadWithResult`; server cert/key and
  revoked-set contents; CA pool changes still require a restart). A reload
  whose only changes are restart-required is accepted and reports them; a
  reloadable change that depends on a restart-required change is rejected,
  leaving the running daemon unchanged. There is **no filesystem watcher**:
  changes take effect only after `SIGHUP`/`voicego ctl reload` or a restart.
  Prefer `voicego ctl reload`, which verifies `runtime.json` identity before
  signaling and waits for the reload result; `voicego ctl diff` reports
  pending changes and `voicego ctl status --json` reports `last_reload`. The
  shipped `contrib/systemd/voicegod.service` sets
  `ExecReload=/bin/kill -HUP $MAINPID`, so `systemctl --user reload
  voicegod.service` sends the same signal; if an older installed unit lacks
  it, use `voicego ctl reload` or reinstall the unit (see `docs/CLI.md` §4 and
  `docs/CONFIG.md` "SIGHUP handling").
- **Observability endpoints:** `[server].metrics_addr` and `[server].pprof_addr`
  are disabled when empty (default) and otherwise env-expanded, validated and
  loopback (`127.0.0.1:port`) by default; non-loopback IP literals log a WARN.
  Both are bound synchronously after config validation/socket activation and
  before engine boot, log their actual bound address at INFO (`voicegod: metrics
  listening` / `voicegod: pprof listening`) and fail startup on a bind error
  (fix the port or clear the key). `metrics_addr` serves only exact `/metrics`
  (`GET`/`HEAD`, short cache `metrics_cache_ms`, default 1000 ms, `0` disables;
  no history/persistence); `pprof_addr` serves `/debug/pprof/*`, `/debug/wedge`
  and the deprecated `/metrics` alias sharing the same cache. The
  `-metrics-addr` / `-pprof-addr` flags override non-empty config values.
  Recorded in ADR-0012 (`docs/adr/0012-observability-http-and-logging.md`).
- **Logging:** stderr/journald by default. `[server].log_format = "text"|"json"`
  selects text or one JSON object per line (default text; pre-config startup
  errors stay text). Optional `[server].log_file` (env-expanded; parent dir
  must exist) writes the same structured logs to a regular file mode `0600`
  with in-daemon size rotation (`log_rotate_mb` default 10 MiB, range
  `1..1024`; `log_rotate_keep` default 5, range `0..100`, `0` keeps no old
  files); symlinks/non-regular files are refused and an open failure is fatal
  at boot. Engine plugin stderr is relayed into the host logger with
  `engine=<name>` and the parsed level, so engine logs land in the configured
  destination and rotate host-side; engines receive `VOICEGO_PLUGIN_LOG_LEVEL`
  / `VOICEGO_PLUGIN_LOG_FORMAT` from `[server].log_level`/`log_format` (debug
  engine lines are suppressed above debug). At `log_level = "debug"`
  per-command breadcrumbs are redacted (verb, line length, known `SET` setting
  only — never speech text or client names) and repeated noisy debug lines are
  rate-limited with a `suppressed=<n>` summary on the next allowed line.
- `Restart=on-failure`, `RestartSec=1s`; `StartLimitIntervalSec=120` /
  `StartLimitBurst=10` cap crash loops. Clear an exhausted limit with
  `systemctl --user reset-failed voicegod.service`.

These behaviors require the supervision-capable `voicegod` build. The shipped
units are written against that contract; verify the build is installed before
enabling `voicegod.service`.

### 2.3 Socket activation and restart semantics

`contrib/systemd/voicegod.socket` holds `%t/voicego/voicego.sock` across
service restarts. It is optional (off by default) and requires an
activation-capable daemon that consumes `LISTEN_PID`/`LISTEN_FDS`/
`LISTEN_FDNAMES` (`FileDescriptorName=voicego`), checks `transports.unix.path`
against the bound path/inode, keeps the instance lock, and never unlinks the
activated socket. Without the env it falls back to standalone bind/unlink.

Install the drop-in and socket unit, then enable both:

```bash
mkdir -p ~/.config/systemd/user/voicegod.service.d
cp contrib/systemd/voicegod-socket.conf \
   ~/.config/systemd/user/voicegod.service.d/10-socket.conf
cp contrib/systemd/voicegod.socket ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now voicegod.socket voicegod.service
```

The drop-in adds `Requires=voicegod.socket`, `After=voicegod.socket` and
`RuntimeDirectoryPreserve=yes`. The socket unit must **not** contain
`PartOf=voicegod.service` (that would remove the socket during a service
restart). `RuntimeDirectoryPreserve=yes` prevents the service's
`RuntimeDirectory=voicego` cleanup from deleting the socket unit's directory
when the service stops. This combination follows systemd's documented
semantics; it has been verified statically only so far, not yet with a
transient user unit on the target host.

Socket activation makes restarts restart-resilient, not zero-downtime. The
listening socket and its inode stay up and connections during the restart gap
queue in the kernel backlog and are answered by the new instance. **Full
session/connection handoff is a non-goal**: existing connections and in-flight
utterances are not migrated. On shutdown, queued requests receive a clean
error (`703`), an active utterance may finish during the session-drain window
(20% of `-shutdown-grace`, 1 s at the default) or otherwise ends with
`703`/EOF, and clients reconnect on their next request. `spd-say` in flight
fails with a connection error and succeeds when re-run; Orca reconnects on its
communication-error path. No replay of queued messages across processes is
guaranteed. mTLS wrapping of an activated
UNIX socket is not supported in this sprint (plain UNIX activation only; TCP
and mTLS transports are unaffected).

The daemon owns socket hygiene in standalone mode: `UnixTransport` takes an
exclusive `flock` on `<socket>.lock` (opened `O_NOFOLLOW`), refuses a
non-socket path or a live listener, removes only a stale (`ECONNREFUSED`)
socket after re-checking its inode, records the bound socket's inode/device,
and unlinks on `Close` only if the path still names that inode. A second
instance targeting the same socket fails loudly instead of unlinking the live
one. In activation mode it still acquires `<socket>.lock`, skips stale-socket
removal, and closes only its duped listener without unlinking the path.

### 2.4 Limits, ulimits and sandbox

- `LimitNOFILE=8192` (default `max_connections=1000` on UNIX + TCP plus engine
  pipes/sockets), `LimitMEMLOCK=64M` (JACK ringbuffer/libjack), `LimitRTPRIO=95`
  (libjack callback thread `SCHED_FIFO`), `Nice=0`.
- Because this is a **user** unit, `Limit*=` cannot exceed the hard limits
  inherited by the user manager. Either raise them in
  `/etc/security/limits.d/95-voicego.conf` (`rtprio 95`, `memlock 64M`,
  `nofile 8192`) and re-login, or for a kiosk raise them for all user services
  via `/etc/systemd/system/user@.service.d/10-voicego-limits.conf`. A system
  service uses the unit's `Limit*=` directly. Do not set negative `Nice`
  unless `RLIMIT_NICE` is raised.
- `RestrictRealtime=false` is required for libjack's RT callback thread.
- `ProtectSystem=strict` + `ProtectHome=read-only` with
  `ReadWritePaths=%S/voicego %t/voicego %C/voicego`: binaries, engine plugins,
  configs and model files stay readable/executable; writes are limited to the
  runtime, state and cache directories. `CacheDirectory=voicego`
  (`CacheDirectoryMode=0700`) keeps `%C/voicego` (`~/.cache/voicego`) writable
  so engine plugins can build cache views of catalog-installed data, such as
  Vesper's symlink view of nested voice packs (`~/.cache/voicego/vesper/voices`).
  go-plugin sockets live under `%t/voicego/plugins`, not `/tmp`. The sample units keep `PrivateTmp=false` for legacy piper configs
  whose `models_path` is under `/tmp`; `/tmp` is read-only under
  `ProtectSystem=strict`, so engine stack/pprof dumps under `/tmp` are
  best-effort—use the daemon's SIGUSR2 profiles in
  `~/.local/state/voicego/profiles/`. The optional piper installer defaults
  models to `~/.local/share/voicego/models` (not `/tmp`), so with that layout
  you can enable `PrivateTmp=true`.
- No `MemoryMax`/`MemoryHigh` by default: engine plugins share the cgroup
  (the optional piper plugin holds roughly 50 MiB per resident voice model),
  so a tight cap can
  OOM-kill the whole speech stack; add limits after measuring with
  `contrib/systemd/voicegod-limits.conf`.
- Both shipped units set `Environment=GOMEMLIMIT=36MiB` (Go soft heap limit,
  the measured knee): steady/idle daemon heap drops a few MiB with no latency
  regression and no GC thrash. Engine plugins inherit the variable, each with
  its own soft limit; it does **not** bound native/ONNX Runtime allocations or
  file-backed RSS. Override or disable it (`GOMEMLIMIT=off`) in a drop-in if
  you add a large-heap Go engine; a restart is required.
- **Verification status:** static `systemd-analyze --user verify` passes for
  both units (systemd 257 on Debian 13) once the `ExecStart` binary is
  installed. The strict sandbox with go-plugin spawning, `StateDirectory`
  writability under `ProtectHome=read-only`, the socket-activation
  `RuntimeDirectoryPreserve` interaction and RT limits still require live
  verification with a transient user unit (temp config, null sink, stub
  engine, temp socket) under `/live-test`; do not treat the sandbox as live-
  verified until that run is recorded.

### 2.5 Install and client setup

**Packaged install (release artifacts).** `scripts/build_release.sh` builds
`voicegod`, the pure-Go `voicego` CLI, the core real engine (`espeak-ng` with
metadata) and `voicego-plugin`, verifies the linkage invariant, and hands the
stage to `packaging/build_packages.sh`. By default binaries are **not**
UPX-packed (`UPX=0`, `VARIANT=default`); setting `UPX=1`/`VARIANT=upx` packs
every executable with `upx --best --lzma` for the UPX variant (tested with UPX
4.2.4; release CI installs pinned UPX 4.2.4 verified by SHA-256 only for the
UPX build leg and verification — the default build leg does not invoke UPX,
and the strict unpacked check runs in `scripts/release_check.sh`; see
`docs/INSTALL.md` §9). Packaging runs once per variant and produces the default
`voicego_<ver>_<arch>.deb` + `voicego-<ver>-linux-<arch>.tar.gz` and the UPX
`voicego-upx_<ver>_<arch>.deb` + `voicego-<ver>-linux-<arch>-upx.tar.gz`, with
one shared source snapshot, one SBOM and one combined `SHA256SUMS` (per-asset
`.sha256` sidecars). Release CI builds both variants for `amd64` and `arm64`
in parallel on matching native `ubuntu-22.04` / `ubuntu-22.04-arm` runners
(same glibc 2.35 floor), builds the `x86_64` and `aarch64` RPMs in a pinned
multi-arch `fedora:44` container, and builds the Arch package for `x86_64`
only (the official `archlinux:base-devel` image has no arm64 manifest); each
architecture verifies all artifacts in an isolated prefix with
`scripts/release_check.sh` (null sink, private socket; no live paths),
enforcing packing state in both directions, and the online `install.sh`
detects `x86_64`/`amd64` or `aarch64`/`arm64`. `.deb`/Arch variants use mutual
`Conflicts`/`Provides` (`voicego` vs `voicego-upx`), so switches require
remove+reinstall (back up `/etc/voicego` first); tarball installs share the
same paths. Release packaging — including the Arch
Linux binary package, staged `voicego-plugin`, shipped plugin docs/examples
and the source snapshot — is recorded in ADR-0013
(`docs/adr/0013-arch-package-and-developer-artifacts.md`). The source snapshot
contains no vendored Go modules; building external plugins offline
(`GOPROXY=off`) against it requires a warm Go module cache (`go mod download`
while online) for the pinned third-party dependencies. The packages ship a package-layout unit
at `/usr/lib/systemd/user/voicegod.service`
(`ExecStart=/usr/bin/voicegod -config /etc/voicego/voicego.toml`) and the
`configs/release/` config tree under `/etc/voicego/`. The `.deb` does **not**
enable or start the user unit from maintainer scripts; the user enables it:

```bash
sudo apt install ./voicego_<ver>_<arch>.deb
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

For the tarball, `./install.sh` installs into `$HOME/.local` plus
`~/.config/voicego` and `~/.config/systemd/user` with all config/unit paths
rewritten, backs up differing existing configs/units, and prints the enable
commands; `./install.sh --system` (root) installs the `/usr` + `/etc/voicego`
layout (custom `--prefix`/`--config-dir` are also rewritten in the config and
unit `ExecStart=`). See [`docs/INSTALL.md`](INSTALL.md) for `.deb`/tarball installation,
engine toggling (`enabled = false`), graceful exclusion of engines missing
libraries/voice data/models, optional per-user classic espeak/RHVoice/piper/
Newfon plugin installation, PipeWire/ALSA selection, Orca/Gorca socket setup, UPX notes and
uninstall.

Install + enable from source (per-user, standalone):

```bash
make install PREFIX=$HOME/.local
mkdir -p ~/.config/voicego ~/.config/systemd/user
cp configs/voicego.toml.example ~/.config/voicego/voicego.toml   # edit paths for your prefix
cp contrib/systemd/voicegod.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

See `contrib/systemd/README.md` for copying the engine/sink configs, optional
socket activation, limits/ulimits profiles and log/state details.

Logs go to stderr → systemd user journal by default.
`[server].log_format = "text"|"json"` selects text or one JSON object per line;
at `log_level = "debug"` command breadcrumbs are redacted and repeated noisy
lines are rate-limited (see §2.2 above). To log to a rotating file instead,
set `[server].log_file` (e.g. `$XDG_STATE_HOME/voicego/voicegod.log`, which
lives under the unit's `StateDirectory` and writable `%S/voicego` path), with
`log_rotate_mb` (default 10) and `log_rotate_keep` (default 5). The sandboxed
unit only allows writes under `%S/voicego` and `%t/voicego`, so the parent
directory must exist and the path must be writable by the unit (or add it to
`ReadWritePaths`). Engine logs are relayed into the same destination with
`engine=<name>` and rotated host-side.

```bash
journalctl --user -u voicegod -f
journalctl --user -u voicegod -b
```

Persist logs across reboot by enabling `Storage=persistent` in
`/etc/systemd/journald.conf` if the host has no `/var/log/journal`.

Point Orca / `spd-say` at voicegod (the sample config uses
`$XDG_RUNTIME_DIR/voicego/voicego.sock`):

```bash
export SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock
```

If voicegod is restarting, stock libspeechd/Python clients can autospawn
upstream speech-dispatcher on this socket path; disable that with
`DisableAutoSpawn` in `~/.config/speech-dispatcher/speechd.conf` or
`SPEECHD_CMD=/bin/false` in the client environment. The in-tree Orca add-on
passes `autospawn=False` itself. Socket activation keeps the socket present
across restarts, but keep autospawn disabled for crash/stop windows.

**Socket path conventions.** The shipped unit, sample config and in-tree Orca
add-on all default to the nested canonical path
`$XDG_RUNTIME_DIR/voicego/voicego.sock`. Gorca's own default is the flat
`$XDG_RUNTIME_DIR/voicego.sock`; when sharing the canonical daemon, start
Gorca with
`--voicego-socket=$XDG_RUNTIME_DIR/voicego/voicego.sock` (the Orca add-on
honors `VOICEGO_SOCKET`/`SPEECHD_ADDRESS`; stock libspeechd clients use
`SPEECHD_ADDRESS` as shown above).

**No per-engine systemd unit.** voicegod spawns the plugin subprocesses
under go-plugin; their lifecycle is owned by voicegod, NOT systemd.
systemd manages voicegod itself; voicegod manages the plugins (spawn,
health, restart, kill — SPEC_V2 §3, §6). Engine children stay in the service
cgroup; the daemon strips `LISTEN_*`, `NOTIFY_SOCKET` and `WATCHDOG_*` from
their environment.

Static verification (never starts or stops a service):

```bash
systemd-analyze --user verify contrib/systemd/voicegod.service \
                                  contrib/systemd/voicegod.socket
# On a host without ~/.local/bin/voicegod, the only expected diagnostic is
# "Command .../voicegod is not executable"; check syntax with a stub ExecStart:
tmp=$(mktemp -d)
cp contrib/systemd/voicegod.service contrib/systemd/voicegod.socket "$tmp"/
sed -i 's|^ExecStart=.*|ExecStart=/bin/true|' "$tmp/voicegod.service"
systemd-analyze --user verify "$tmp/voicegod.service" "$tmp/voicegod.socket"
rm -rf "$tmp"
```

---

## 3. mTLS

If any transport sets `mtls_enabled = true`, voicegod consults the
`[mtls]` block: server cert + key, CA bundle, optional revoked-serials
list with reload interval, min TLS version (default `1.3`), optional
auto-reload-on-change. TLS 1.3 connections use Go's default hybrid
post-quantum key exchange (`X25519MLKEM768`; `GODEBUG=tlsmlkem=0` disables the
hybrid groups).

Workflow (cert generation, CA bundle, revoked serials, hot reload) is
documented in **`MTLS_SETUP.md`** (repo root). This deployment doc does
not duplicate it. Note that evicting a revoked live session aborts the
connection asynchronously with **no guaranteed in-band SSIP message** (no raw
`402` is written); clients treat the close as rejection. `SIGHUP` reloads
the server certificate/key and revoked set; the CA pool is not hot-reloaded
(restart for CA changes). In v2.7 the same `SIGHUP` also drives the
configuration reconcile described in §2.2.

Typical material layout:

```
/etc/voicego/mtls/
    server.crt
    server.key
    ca-bundle.pem
    revoked-serials.txt    # optional
```

mTLS is opt-in; the default config does not enable it.

---

## 4. Sink choice — native PipeWire, ALSA vs JACK

voicegod ships three in-process audio sinks (`pipewire`, `alsa`, `jack2`) plus
`null` for tests/headless bring-up. Each `[[include.output]]` loads one sink
or sink config under its registered name; `[defaults].output_module` (or a
per-engine `[[engines.engine]].output_module` override) selects the sink. The
special value `"auto"` tries loaded sinks in the fixed order
`pipewire -> alsa -> jack2 -> null`, probing at boot and falling back on
open/acquire failures (not on cancellation, stuck-sink or format mismatch),
sticking to the working sink until a SIGHUP reload re-probes loaded candidates
(no mid-utterance switch; output endpoint files remain restart-required) or
restart; explicit sink names never fall back. Sink precedence is request pin
(internal only) > engine override >
`[defaults].output_module`. SSIP `SET OUTPUT_MODULE` selects the **engine**,
never the sink — there is no SSIP sink-selection verb in v2.3. See
`docs/CONFIG.md` "Sink selection and `auto`" for the exact rules; routing is
recorded in ADR-0010 (`docs/adr/0010-output-sink-routing.md`) and the native
PipeWire sink in ADR-0011 (`docs/adr/0011-native-pipewire-sink-dlopen.md`).

### Native PipeWire (`pipewire`) — desktop default sink

`plugins/output/pipewire` is an in-process PipeWire `pw_stream` client (stereo
`f32le` default or `s16le` device stream; mono engine input is resampled to
the configured device rate with libsamplerate). The release build compiles it
with `-tags pipewire_real`: it uses the PipeWire 0.3 headers at build time and
**dlopens `libpipewire-0.3.so.0`** at runtime. If the library is absent (or
PipeWire is unreachable), `Probe`/`Open` return `ErrUnavailable`; with
`output_module = "auto"` the daemon falls back to `alsa` (or the next loaded
sink) and still starts. Configure it via `/etc/voicego/outputs/pipewire.toml`
(`name = "pipewire"`; keys `target`, `rate`, `format`, `latency_ms`,
`ring_periods`, `max_chunk_frames`, `drain_fudge_ms`, `drain_timeout_ms`,
`client_name`; full table in `docs/CONFIG.md`). An empty `target` follows the
WirePlumber/PipeWire default sink; set `target` to a node name or id/serial to
pin a specific output. Debian packages list `libpipewire-0.3-0t64 |
libpipewire-0.3-0`, `pipewire` and `wireplumber` as Recommends (not hard
dependencies); the Arch package lists `libpipewire`, `pipewire` and
`wireplumber` as optdepends. The sink supports pause/resume (sample-exact RT
gate), underrun diagnostics and device lost/reset events.

### ALSA (`alsa`) — the compatibility tier

- In the **legacy** in-process model (config without `[engines]`), ALSA is
  REQUIRED (SPEC §9.1) and `config.Validate` enforces it. In a **v2**
  configuration (`[[engines.engine]]` entries) the `[[include.output]]` list
  chooses the sink set, and `[defaults].output_module` must name one of them.
- `configs/outputs/alsa.toml` uses `device = "default"`. ALSA `default` is
  whatever `~/.asoundrc` / `/etc/asound.conf` maps `pcm.!default` to: on the
  legacy jackd stack it routes through
  `plug → dmix → snd-aloop → alsa_in → jackd` (~50–150 ms latency — fine for
  the compat tier but NOT inside the SPEC §13 ≤30 ms p99 budget); on a stock
  PipeWire install `/etc/alsa/conf.d/99-pipewire-default.conf` maps it to
  `type pipewire`, but a user `~/.asoundrc` overrides that (see
  "Desktop PipeWire routing" below).
- The ALSA sink resamples each stream from the engine's native rate to the
  device rate with libsamplerate (Variant C).
- **Do NOT target a raw `hw:N,M` device** unless the operator owns it
  exclusively. On the owner's stack `hw:1` is owned by `jackd`
  exclusively; targeting it via ALSA produces silence.

### Desktop PipeWire routing (`configs/outputs/alsa-pipewire.toml`)

Modern GNOME/KDE desktops run PipeWire + WirePlumber. On the owner's Debian 13
desktop (verified 2026-12-19), `~/.asoundrc` sets `pcm.!default` playback to
`plug:internal_duplex` (built-in speakers), while speech-dispatcher
(`AudioOutputMethod pulse`) and desktop apps follow the WirePlumber default
sink (headphones/HDMI/Bluetooth). Using `device = "default"` therefore plays
on the built-in speakers and ignores the desktop default sink.

Use the `pipewire` ALSA PCM instead: `pipewire-alsa` ships
`/etc/alsa/conf.d/50-pipewire.conf`, which defines `pcm.pipewire` with
`playback_node "-1"` (the current WirePlumber default sink). The shipped
sample **`configs/outputs/alsa-pipewire.toml`** is a variant of `alsa.toml`
with `device = "pipewire"`. Both files declare `name = "alsa"`, so include
**either** `alsa.toml` or `alsa-pipewire.toml` in `[[include.output]]`, never
both (`config.Validate` rejects the duplicate sink name);
`[defaults].output_module` stays `"alsa"`. Verified live on this host:
`device = "pipewire"` opened at 22050 Hz mono without plug fallback, achieved
period/buffer 220/660 frames (10/30 ms), and followed the WirePlumber default
sink.

```bash
# per-user install of the PipeWire variant
cp configs/outputs/alsa-pipewire.toml ~/.config/voicego/outputs/
# In ~/.config/voicego/voicego.toml use:
#   [[include.output]]
#   path = "$HOME/.config/voicego/outputs/alsa-pipewire.toml"
# and remove the alsa.toml include (both register sink "alsa").
```

#### Selecting the sink and device

For the **ALSA** sink there is no PipeWire node knob and no SSIP verb to pick
an audio device; it opens the ALSA PCM named by `device` and follows the
WirePlumber default sink at Open time (the native `pipewire` sink has a
`target` key for pinning a node). Select the ALSA sink's device with the
desktop/WirePlumber tools:

```bash
wpctl status                 # '*' marks the default sink; note its node ID
wpctl set-default <ID>       # make that sink the WirePlumber default
pavucontrol                  # Output Devices -> default; Playback -> move stream
```

With the default `[server].sink_prewarm = true` the sink opens asynchronously
shortly after service start. A default-sink change made afterwards may not
move an already-open stream (PipeWire policy dependent; not relied on); move
the stream in `pavucontrol` or restart the unit (`systemctl --user restart
voicegod.service`). `configs/outputs/jack2.toml` / `[defaults].output_module
= "jack2"` select a sink module, not a PipeWire node.

#### Troubleshooting: speakers vs headphones

```bash
# Which device did the ALSA sink open? Expect device=pipewire, ideally
# used_plug_fallback=false and backend_resample=false.
journalctl --user -u voicegod | grep 'alsa backend opened'

# Is the daemon talking to PipeWire or a kernel ALSA device?
ls -l "/proc/$(systemctl --user show -p MainPID --value voicegod.service)/fd" \
  | grep /dev/snd
lsof -p "$(systemctl --user show -p MainPID --value voicegod.service)" \
  | grep -E 'pipewire-memfd|/dev/snd'
# /dev/snd/pcmC*D* fds mean a direct kernel ALSA PCM (for example device=default
# pinned by ~/.asoundrc to internal speakers). The PipeWire ALSA plugin path
# holds no /dev/snd descriptors; it connects a Unix socket to the PipeWire
# daemon (/run/user/<uid>/pipewire-0) and allocates pipewire-memfd buffers for
# the stream. While an utterance plays, the stream also appears in
# `wpctl status` / `pavucontrol` Playback.
```

Checklist when speech comes out of the wrong device:

1. `wpctl status` — confirm the `*` default sink is headphones/HDMI/Bluetooth,
   not the internal speakers.
2. `journalctl --user -u voicegod | grep 'alsa backend opened'` — if
   `device=default`, the config still includes `alsa.toml`; switch the
   `[[include.output]]` to `alsa-pipewire.toml`.
3. If `snd_pcm_open(pipewire)` fails, check `dpkg -l pipewire-alsa`, confirm
   `/etc/alsa/conf.d/50-pipewire.conf` exists, and verify the user service
   environment exposes `XDG_RUNTIME_DIR` for the live PipeWire session.
4. `ls -l /proc/<pid>/fd | grep /dev/snd` and
   `lsof -p <pid> | grep -E 'pipewire-memfd|/dev/snd'` — `/dev/snd/*` means
   the process bypassed PipeWire; no `/dev/snd` fds plus PipeWire sockets /
   `pipewire-memfd` buffers mean it is routed through PipeWire.
5. PipeWire adds its graph latency (quantum plus sink latency, typically tens
   of ms), so this stays the compatibility tier; Bluetooth sinks add codec
   latency. A larger `buffer_us` (e.g. 40000–60000) can reduce underruns under
   desktop load at the cost of tail latency.

### JACK (`jack2`) — the latency tier

- **Optional**: include `configs/outputs/jack2.toml` via
  `[[include.output]] path = "/etc/voicego/outputs/jack2.toml"` and set
  `[defaults].output_module = "jack2"` (or a per-engine
  `[[engines.engine]].output_module = "jack2"`). `SET OUTPUT_MODULE jack2` is
  **not** a sink selector: on the SSIP wire `OUTPUT_MODULE` always means the
  engine and would fail with unknown engine unless an engine named `jack2`
  exists.
- Direct `libjack` → `system:playback_*` (the client resolves the actual
  libjack-assigned name with `jack_get_client_name` for port auto-connect).
  The only sink path that hits SPEC §13 ≤30 ms p99.
- The Phase-2 invariants are preserved: process callback in the main
  process (no subprocess jitter), libsamplerate with `src_reset`,
  ringbuffer drain barrier, 0-allocation hot path. Server exit/sample-rate
  change is reported asynchronously through `sink.EventSource`: the output
  arbiter fails the active lease once and reopens a fresh handle for queued
  leases (ADR-0006); live dummy-`jackd` stop/restart validation remains a
  `/live-test` follow-up.

### JACK under PipeWire

- On this Debian 13 host only JACK2 (`libjack-jackd2-0`) is installed;
  `pipewire-jack` is **absent**, so the `jack2` sink connects to a `jackd`
  server, not to PipeWire, and its default ports `system:playback_1/2` assume
  the jackd graph. It does not follow the WirePlumber default sink.
- If `pipewire-jack` is installed, libjack talks to the PipeWire JACK bridge
  instead; port names/graph wiring (`pw-link`, `qjackctl`) differ from jackd,
  and voicego's fixed default ports still apply. That configuration is not
  tested here — on a PipeWire desktop prefer the ALSA `pipewire` PCM.

### Sink `max_chunk_frames` default (4.14.2)

Both the ALSA and the JACK sink ship with `max_chunk_frames = 65536`
(frames; strict mono S16LE/F32LE engine input). The cap sizes a per-stream working
buffer ONCE at sink Open — the SRC's float input/output + the writer's
S16/float scratch — and is NOT a per-call cost. The per-chunk hot path
checks the cap and returns an error rather than reallocating, so the
larger ceiling adds no steady-state CPU for any engine.

**Why the SDK chunker closes this at the source.** voicego's engine
lineup spans two PCM-emission models:

| Engine | Emission model | Engine-side WritePCM size (16 kHz mono) |
|---|---|---|
| `espeak-ng` / `rhvoice` / `espeak` | Callback-streaming (one inner C callback per ~50 ms of audio) | ~600 samples |
| `piper` | **Per-sentence** (`OfflineTts.GenerateWithCallback` fires once per sentence) | **21000–27000 samples** |

The SDK chunker (`pkg/sdk/engine/chunker.go`) re-frames whatever the
engine pushes into the SPEC_V2 §2.2 target slice (≈ 441 frames @ 22050 Hz
≈ 20 ms) BEFORE any chunk hits the gRPC stream, so every on-the-wire
AudioChunk respects the target regardless of how large the engine's
internal callback buffer is. Phase 4.14.2 closed the previous first-chunk
escape (the chunker's first call used to flush its whole accumulated
buffer, so a 16 kHz piper sentence shipped as one oversized AudioChunk
and tripped the sink's pre-4.14.1 8192-frame cap with `502 INTERNAL` on
40-60% of SPEAKs). With the conforming SDK in this tree the on-the-wire
chunks land at ≤ ~441 frames regardless of engine.

**Why 65536 stays:** the sink ceiling is now **defense-in-depth** — the
backstop for a hypothetical non-conforming engine that bypasses the SDK
chunker. 65536 covers the worst-case per-sentence chunk with margin
without adding per-call cost (the working buffer is allocated once at
Open). Verified end-to-end against the 4.14.2 chunker fix: 20+ piper
SPEAKs through each sink, the deterministic 128-char SHA-512 hex giant
buffer through each sink, zero `502 INTERNAL`.

**Operator overrides:** override `max_chunk_frames` ONLY if you have a
specific reason (e.g. a memory-constrained host where the ~512 KiB of
per-sink scratch matters). The chunker guarantees ≤ ~441 frames on the
wire from any conforming engine, so a non-conforming engine that escapes
the SDK chunker is the only realistic scenario where a different ceiling
matters.

### Rationale (from the audio doc-comments + memory)

> Owner's stack: `jackd` owns `hw:1` exclusively
> (`-dalsa -dhw:1 -r48000 -p1024 -n3`); `snd-aloop` bridges ALSA-only
> clients into JACK via `alsa_in`. JACK sink = the only path that hits
> SPEC §13 ≤30 ms p99; ALSA sink remains valid as compat, not perf.
> ALSA device target is `default` (the ALSA stack converts rate/channels
> via dmix/plug and routes into jackd); never raw `hw:0`.

`docs/MIGRATION.md` and the FROZEN Phase 2 sink behaviours
(JACK/ALSA preserved unchanged from the Phase-2 build) confirm the
sinks did NOT move out of process in v2 — exactly to preserve this RT
timing.

### Native Pulse sink (future work)

The native PipeWire sink landed in v2.3 (`internal/sink/factory` registers
`alsa`, `jack2`, `null`, `pipewire`). There is still no native libpulse sink;
on a stock PipeWire desktop the `alsa` sink continues to reach PipeWire
through `pipewire-alsa` (`device = "pipewire"` or `default`), or use the
native `pipewire` sink. Voicego does not read `speechd.conf`, so
speech-dispatcher's `AudioOutputMethod pulse` has no effect; a native Pulse
sink remains future work. Avoid PortAudio / SDL. Deferred PipeWire follow-ups
(default-sink hot-switch, periodic/SIGHUP auto re-probe, configurable auto
order) are tracked in `docs/ROADMAP.md`.

### D-Bus Spiel — explicit non-goal

Voicego exposes SSIP only (UNIX, TCP, mTLS-wrapped TCP). It has no D-Bus
dependency and does not implement the `org.freedesktop.Speech.Provider` /
Spiel interface (the earlier `spiel` stub was removed; Orca 48.1's stock
`spiel` backend does not talk to voicego). D-Bus Spiel integration is an
explicit non-goal: clients either speak SSIP (libspeechd, Orca's Speech
Dispatcher backend with `SPEECHD_ADDRESS`, `spd-say`, Gorca) or use upstream
speech-dispatcher. AT-SPI consumers such as Orca remain the accessibility
bridge; voicego needs no AT-SPI registration.

---

## 5. Supervisor warmup-on-eager (4.13.5)

`rhvoice` (~192 ms) and `piper` (~1.1 s) each pay a cold-load on the
FIRST Synthesize after spawn (rhvoice voice-data lazy-load; piper
OfflineTts onnxruntime open + warmup).

**4.13.5 fix (landed):** the supervisor, immediately after an eager
engine reaches READY, drives one `Synthesize` against it with an empty
voice + the text `"warmup"` and discards the stream. Each plugin's
engine resolves the empty voice to its TOML `default_voice` (verified
in `cmd/voicego-engine-{piper,rhvoice,espeak,espeak-ng}/engine.go`) —
that resolution loads the handle. Subsequent user SPEAKs reuse the
now-warm handle.

The cold-load moves from the first user keypress into the supervisor's
boot cascade. The 4.14 listening session confirms this by ear; the
`internal/plugin/warmup_real_test.go` test confirms it with numbers
(`-tags rhvoice_real,piper_real`).

**Knobs:** none. Warmup is automatic for every `load = "eager"`
engine. It does NOT run for `load = "lazy"` engines (they are cold
by design — they spawn at first SPEAK).

**Failure mode:** a warmup-synth failure WARN-logs and leaves the
engine READY (the user pays the cold-load at first SPEAK, matching
the pre-4.13.5 behaviour). Warmup is an optimisation, not a
correctness invariant.

**Boot-log evidence:** the `engine warmed engine=<name> duration=<dur>`
INFO line per engine. The acceptance runbook (`docs/LISTENING.md §3`)
documents what to expect.

---

## 6. Verifying a deployment

Static unit checks first (never start or stop a service):

```bash
systemd-analyze --user verify contrib/systemd/voicegod.service \
                                  contrib/systemd/voicegod.socket
# If ~/.local/bin/voicegod is not yet installed, the only expected diagnostic
# is "Command .../voicegod is not executable"; substitute ExecStart=/bin/true in
# a temp copy to validate the rest of the syntax.
```

Operator smoke test after install:

```bash
# Validate root config + engine catalogs before starting.
voicegod -lint -config ~/.config/voicego/voicego.toml

# Confirm unit settings and that voicegod runs (incl. version from build info).
systemctl --user show -p Type -p NotifyAccess -p WatchdogUSec -p Restart \
  -p TimeoutStopUSec -p MainPID voicegod.service
systemctl --user start voicegod
journalctl --user -u voicegod -n 100
# Supervision builds log "voicegod: ready" once READY=1 is sent and
# "voicegod: stopped" after bounded drain.
journalctl --user -u voicegod -b | grep -E 'voicegod: (ready|stopped)'

# Runtime and durable state paths.
ls -la "$XDG_RUNTIME_DIR/voicego/" ~/.local/state/voicego/
# Optional: SIGUSR2 writes a pprof bundle to ~/.local/state/voicego/profiles/
# (no /tmp bundle in the supervision build).

# If [server].metrics_addr is enabled (e.g. 127.0.0.1:9090), scrape it:
curl -fsS http://127.0.0.1:9090/metrics | head
# If pprof_addr is enabled (e.g. 127.0.0.1:6060):
curl -fsS http://127.0.0.1:6060/debug/pprof/ >/dev/null
# Both listeners log their actual bound address right after startup:
journalctl --user -u voicegod -b | grep -E 'voicegod: (metrics|pprof) listening'

# JSON logs (when [server].log_format = "json") are one object per line:
# journalctl --user -u voicegod -o cat -n 5 | jq .

# Confirm which ALSA/PipeWire path the sink opened (device=pipewire on a
# PipeWire desktop; see §4 troubleshooting).
journalctl --user -u voicegod -b | grep 'alsa backend opened'

# Ask voicegod to speak (stock spd-say takes the address from SPEECHD_ADDRESS).
SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock spd-say 'hello voicego'

# Confirm the linkage invariant (non-zero exit on any violation).
make verify-ldd
```

The live sandbox/socket-activation/watchdog/RT verification with a transient
user unit is a `/live-test` activity (private config, null sink, stub engine,
temp socket); it is not part of `make gate` and must never touch the production
unit or audio stack.

`make verify-ldd` runs `scripts/verify_ldd.sh` over `voicegod` (built with
the real tags), the pure-Go `voicego` CLI and the core engine plugin
(`espeak-ng`) and **fails** on any
violation. voicegod must show no `libespeak*`, `librhvoice`, `sherpa`, or
`onnxruntime`, and its audio CGO libs (`libasound`, `libjack`, `libsamplerate`)
must be present; `voicego` must link no TTS/audio/PipeWire libraries; the core
`espeak-ng` plugin must show ONLY `libespeak-ng`
(never classic `libespeak.so*`). Optional out-of-core classic espeak, RHVoice
and piper plugins are not part of this core check; their bundle builders and
installers verify the plugin's own linkage and runtime library resolution. The native PipeWire sink is dlopened,
so `voicegod` must **not** acquire a hard `libpipewire` `DT_NEEDED` (the Arch
package smoke test checks this; the release build compiles with
`pipewire_real`).

---

## 7. Cross-references

| Topic | File |
|---|---|
| Configuration schema | `docs/CONFIG.md` |
| Control/plugin CLI and reload semantics | `docs/CLI.md` |
| Plugin distribution and trust | `docs/PLUGIN_DISTRIBUTION.md` |
| v2.6 → v2.7 migration | `docs/MIGRATION.md` |
| Architecture | `docs/ARCHITECTURE_V2.md` |
| Wire + lifecycle spec | `docs/SPEC_V2.md` |
| Per-engine details | `docs/ENGINES.md` |
| 4.14 listening-acceptance runbook | `docs/LISTENING.md` |
| Migration from Phase 1/2/3 | `docs/MIGRATION.md` |
| Transports (UNIX/TCP/mTLS) | `TRANSPORTS.md` (repo root) |
| mTLS workflow | `MTLS_SETUP.md` (repo root) |
| SSIP verbs | `SSIP_VERBS.md` (repo root) |
| Binary SSIP framing | `BINARY_SSIP.md` (repo root) |
| End-user install guide (`.deb`, tarball, engines, audio, clients) | `docs/INSTALL.md` |
| Packaged config tree | `configs/release/voicego.toml`, `configs/release/engines/*.toml`, `configs/release/outputs/*.toml` |
| Packaging scripts and templates | `packaging/build_packages.sh`, `packaging/install.sh`, `packaging/rootfs/`, `packaging/deb/`, `packaging/arch/` (see `packaging/arch/README.md`) |
| Sample voicego.toml | `configs/voicego.toml.example` |
| Sample sink configs | `configs/outputs/alsa.toml`, `configs/outputs/alsa-pipewire.toml`, `configs/outputs/jack2.toml`, `configs/outputs/pipewire.toml` |
| Shipped systemd units | `contrib/systemd/voicegod.service`, `contrib/systemd/voicegod.socket`, `contrib/systemd/voicegod-socket.conf`, `contrib/systemd/voicegod-limits.conf` (`voicegod.service.hardened` is a legacy alias with the same unit directives as `voicegod.service`; its header comment explains the legacy filename) |
| systemd install, watchdog, limits, socket activation | `contrib/systemd/README.md` |
| Output sink routing / native PipeWire ADRs | `docs/adr/0010-output-sink-routing.md`, `docs/adr/0011-native-pipewire-sink-dlopen.md` |
| Observability HTTP + logging ADR | `docs/adr/0012-observability-http-and-logging.md` |
| Arch package and developer artifacts ADR | `docs/adr/0013-arch-package-and-developer-artifacts.md` |
