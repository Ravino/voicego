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
| `/usr/bin/voicegod` (system) or `~/.local/bin/voicegod` (per-user) | The orchestrator. Links no TTS library; only the in-process sink CGO (`libasound`, `libjack`, `libsamplerate`). |
| `/usr/libexec/voicego/voicego-engine-espeak-ng` | espeak-ng plugin (`-tags espeak_ng_real`) |
| `/usr/libexec/voicego/voicego-engine-rhvoice` | RHVoice plugin (`-tags rhvoice_real`) |
| `/usr/libexec/voicego/voicego-engine-piper` | piper / VITS plugin (`-tags piper_real`) |
| `/usr/libexec/voicego/voicego-engine-espeak` | classic libespeak plugin (`-tags espeak_real`) |
| `/usr/local/libexec/voicego/voicego-engine-*` | Fallback search path for locally-built engines (SPEC_V2 §4.1) |
| `/usr/libexec/voicego/lib/` | Bundled `libsherpa-onnx-c-api.so*` / `libonnxruntime.so*` for the piper plugin (`$ORIGIN/lib` rpath); copied from the sherpa-onnx module lib dir by the release build |

Release packages (`.deb`, tarball via `packaging/build_packages.sh`) install
`voicegod` to `/usr/bin`, the four engine plugins and piper libs to
`/usr/libexec/voicego`, configs to `/etc/voicego`, and systemd user units to
`/usr/lib/systemd/user`. End-user install instructions are in
[`docs/INSTALL.md`](INSTALL.md).

Install everything with the one-shot real targets (`make install` builds
`voicegod` with `alsa_real,jack_real` and every engine plugin with its own real
tag, then installs the binaries and engine example configs). Builds require Go
1.26+ (`go.mod` pins `go 1.26.0`, `toolchain go1.26.12`); real-backend builds
need the native dev packages listed in `README.md` and `make real-prereqs`:

```bash
make install PREFIX=$HOME/.local     # per-user install
# or: sudo make install PREFIX=/usr  # system install
```

Individual targets (`install-engine-<name>`, `install-voicegod`) exist for
partial installs. `PREFIX` defaults to `/usr`; `DESTDIR` is supported for
staged packaging.

`make verify-ldd` asserts the hard invariant: voicegod links zero TTS libs and
only the audio CGO libraries; each engine plugin links only its own TTS
library. The check fails non-zero on a violation and is a prerequisite of
`make gate` (it needs the native dev packages for all engines). Run it after
every build.

### Configuration

| Path | Purpose |
|---|---|
| `/etc/voicego/voicego.toml` or `$XDG_CONFIG_HOME/voicego/voicego.toml` | Root config voicegod parses (the user path is probed first when present, otherwise `/etc/voicego/voicego.toml`; pass `-config` to override). `[server]` / `[transports.*]` / `[ssip.*]` / `[mtls.*]` / `[defaults]` / `[engines]` / `[[include.output]]`. Unknown root keys are rejected. Schema in `docs/CONFIG.md`. |
| `/etc/voicego/engines/<name>.toml` | Per-plugin config. **voicegod NEVER opens these.** The path is handed to the plugin via `VOICEGO_PLUGIN_CONFIG` at spawn (SPEC_V2 §4.6). The plugin parses it itself. |
| `/etc/voicego/outputs/alsa.toml`, `alsa-pipewire.toml`, `jack2.toml` (etc.) | In-process sink config (FROZEN — `[[include.output]]`). `configs/outputs/` ships `alsa.toml`, the desktop PipeWire variant `alsa-pipewire.toml` (same sink name `alsa`; include one or the other), and `jack2.toml`. |
| `/etc/voicego/mtls/` | mTLS material (server cert/key, CA bundle, revoked-serials). Only consulted when a transport sets `mtls_enabled = true`. See `MTLS_SETUP.md` (repo root). |

The sample `configs/voicego.toml.example` is the source-tree operator starting
point. **Packaged releases use `configs/release/`** instead, installed by
`packaging/build_packages.sh` into `usr/share`/`etc`:
`configs/release/voicego.toml` (all four engines enabled with
`validate = "warn"`, canonical nested UNIX socket, `[defaults]` engine
`espeak-ng`/language `en`/voice `en`, ALSA sink included), the four
`configs/release/engines/*.toml`, and copies of `alsa.toml`,
`alsa-pipewire.toml` and `jack2.toml` under `configs/release/outputs/`.
Notable differences from the hand-copied source layout:

- `engines/espeak-ng.toml` leaves `voice_data_path = ""` (libespeak-ng's
  compiled-in path — portable across multiarch directories) and sets
  `default_voice = "English (America)"` / `default_language = "en-US"` so the
  plugin defaults match espeak-ng 1.52's real catalogue (bare `en` is not a
  catalogue voice/language name; `-lint` checks exact membership).
- `engines/espeak.toml` leaves `voice_data_path = ""` and keeps classic names
  `default`/`en`; `engines/rhvoice.toml` uses
  `data_path = "/usr/share/RHVoice"`, `default_voice = "Irina"`,
  `default_language = "ru"`.
- `engines/piper.toml` omits `models_path` so the plugin probes
  `~/.local/share/voicego/models`, `/tmp/sherpapiper`,
  `/usr/share/voicego/piper-models`, `/usr/local/share/voicego/piper-models`
  (the plugin does not expand `~`/environment variables), and sets
  `default_voice = ""` / `default_language = ""` so partial model sets load.
- An unavailable engine (missing plugin binary, `libespeak*`/`librhvoice*`,
  voice data, or piper model/libs) is excluded with a WARN and the daemon
  serves the remaining engines; boot is fatal only with zero available
  engines. If `[defaults].engine` is excluded, the daemon warns and falls back
  to the first available enabled engine. Piper is lazy (excluded on first use
  unless `load = "eager"`). `voicegod -lint` logs excluded engines as WARNs
  (not errors). See `docs/INSTALL.md` §5 for toggle instructions.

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
sudo install -m0644 configs/engines/rhvoice.toml /etc/voicego/engines/rhvoice.toml
sudo install -m0644 configs/engines/piper.toml /etc/voicego/engines/piper.toml
sudo install -m0644 configs/engines/espeak.toml /etc/voicego/engines/espeak.toml
sudo install -m0644 configs/outputs/alsa.toml /etc/voicego/outputs/alsa.toml
# Desktop PipeWire variant instead of alsa.toml (same sink name "alsa" —
# point [[include.output]] at this file and remove the alsa.toml include):
# sudo install -m0644 configs/outputs/alsa-pipewire.toml /etc/voicego/outputs/alsa-pipewire.toml
# optional JACK sink: configs/outputs/jack2.toml
```

Edit each `<name>.toml` to match the host's reality — espeak-ng's data
path on Debian 13 is `/usr/lib/x86_64-linux-gnu/espeak-ng-data` (NOT
`/usr/share/espeak-ng-data`); piper's `models_path` defaults to
`/tmp/sherpapiper` (research location); RHVoice data lives at
`/usr/share/RHVoice` on the non-free packages. See `docs/ENGINES.md` and
`configs/engines/*.toml` for per-host specifics.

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
`-shutdown-grace`, `-lint`), reports readiness over sd_notify, exposes a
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

LimitNOFILE=8192
LimitMEMLOCK=64M
LimitRTPRIO=95

NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%S/voicego %t/voicego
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
| Logs | systemd user journal (stderr); no `-log` flag or log file | journald |

### 2.2 Readiness, watchdog and shutdown

- `Type=notify` + `NotifyAccess=main`: `READY=1` is sent only after config
  validation, supervisor boot, sink/TLS construction and all accept loops are
  running. `TimeoutStartSec=120s` bounds eager startup (30 s engine handshake +
  30 s warmup per engine, in parallel). A build that never sends `READY=1`
  will time out under this unit type.
- `WatchdogSec=30s`: the daemon pings `WATCHDOG=1` every 15 s only while the
  accept loops are alive and at least one engine is non-terminal (`READY`,
  `HANDSHAKING`, `RESTARTING` or lazy `REGISTERED`). When every engine is
  `DEAD`, keepalives stop and systemd restarts the daemon; during normal
  operation keepalives continue through a single engine's backoff/handshake.
- On SIGTERM/SIGINT the daemon sends `STOPPING=1` and drains in bounded phases
  within `-shutdown-grace` (default 5 s). The session-drain phase gets 20% of
  the grace (1 s default), so an active utterance is allowed to finish only in
  that window before its session is cancelled; a `-shutdown-grace <= 0` forces
  immediate cancellation/process-group kills on normal shutdown (startup-error
  cleanup after supervisor boot falls back to a fresh 5 s bounded context; see
  `docs/CONFIG.md` "Shutdown grace and phases"). `TimeoutStopSec=15s` leaves room
  for teardown before `KillMode=mixed` sends SIGKILL to the whole cgroup.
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
  `ReadWritePaths=%S/voicego %t/voicego`: binaries, engine plugins, configs and
  model files stay readable/executable; writes are limited to the runtime and
  state directories. go-plugin sockets live under `%t/voicego/plugins`, not
  `/tmp`. `PrivateTmp=false` is kept only while piper's legacy
  `models_path = "/tmp/sherpapiper"` is in use; `/tmp` is read-only under
  `ProtectSystem=strict`, so engine stack/pprof dumps under `/tmp` are
  best-effort—use the daemon's SIGUSR2 profiles in
  `~/.local/state/voicego/profiles/`. Move piper models to
  `~/.local/share/voicego/piper` and then enable `PrivateTmp=true`.
- No `MemoryMax`/`MemoryHigh` by default: engine plugins share the cgroup
  (piper holds roughly 50 MiB per resident voice model), so a tight cap can
  OOM-kill the whole speech stack; add limits after measuring with
  `contrib/systemd/voicegod-limits.conf`.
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
all four real engines plus `voicegod`, copies the piper shared libraries into
`usr/libexec/voicego/lib`, verifies the linkage invariant, UPX-packs the
executables by default (`UPX=0` disables; tested with UPX 4.2.4, and release
CI uses pinned UPX 4.2.4 verified by SHA-256; distro packer versions may
differ — see `docs/INSTALL.md` §9), and hands the stage to
`packaging/build_packages.sh`, which produces `voicego_<ver>_<arch>.deb` and
`voicego-<ver>-linux-<arch>.tar.gz` (plus `SHA256SUMS`). Release CI verifies
the artifacts in an isolated prefix with `scripts/release_check.sh` (null
sink, private socket; no live paths). The packages ship a package-layout unit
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
libraries/voice data/models, Piper model placement, PipeWire/ALSA selection,
Orca/Gorca socket setup, UPX notes and uninstall.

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

Logs go to stderr → systemd user journal (there is no `-log` flag or log file):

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
not duplicate it.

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

## 4. Sink choice — ALSA vs JACK

voicegod ships two in-process sinks. The choice depends on the host's
audio stack.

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

Voicego has no PipeWire node knob and no SSIP verb to pick an audio device;
it opens the ALSA PCM named by `device` and follows the WirePlumber default
sink at Open time. Select the sink with the desktop/WirePlumber tools:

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
  `[defaults].output_module = "jack2"` (or select it per client with
  `SET OUTPUT_MODULE jack2`).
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

### Native Pulse/PipeWire sink (future work)

There is no native libpipewire or libpulse sink in voicego yet
(`internal/sink/factory` registers only `alsa`, `jack2`, `null`). On a
standard Debian 13 desktop the ALSA sink reaches PipeWire through
`pipewire-alsa` (`device = "pipewire"` or `default` on a stock setup).
Voicego does not read `speechd.conf`, so speech-dispatcher's
`AudioOutputMethod pulse` has no effect; a native PipeWire/Pulse sink remains
future work. Avoid PortAudio / SDL.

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
the real tags) and each engine plugin and **fails** on any violation. voicegod
must show no `libespeak*`, `librhvoice`, `sherpa`, or `onnxruntime`, and its
audio CGO libs (`libasound`, `libjack`, `libsamplerate`) must be present; each
engine binary must show ONLY its own TTS lib.

---

## 7. Cross-references

| Topic | File |
|---|---|
| Configuration schema | `docs/CONFIG.md` |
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
| Packaging scripts and templates | `packaging/build_packages.sh`, `packaging/install.sh`, `packaging/rootfs/`, `packaging/deb/` |
| Sample voicego.toml | `configs/voicego.toml.example` |
| Sample sink configs | `configs/outputs/alsa.toml`, `configs/outputs/alsa-pipewire.toml`, `configs/outputs/jack2.toml` |
| Shipped systemd units | `contrib/systemd/voicegod.service`, `contrib/systemd/voicegod.socket`, `contrib/systemd/voicegod-socket.conf`, `contrib/systemd/voicegod-limits.conf` (`voicegod.service.hardened` is a legacy alias with the same unit directives as `voicegod.service`; its header comment explains the legacy filename) |
| systemd install, watchdog, limits, socket activation | `contrib/systemd/README.md` |
