# systemd user units for VoiceGo

This directory ships the per-user systemd units and optional drop-in templates:

| File | Purpose |
|---|---|
| `voicegod.service` | Canonical user service: `Type=notify`, watchdog, limits, strict sandbox, runtime/state dirs |
| `voicegod.service.hardened` | Legacy compatibility filename, body-identical to `voicegod.service` (only the header comment differs); install `voicegod.service` instead |
| `voicegod.socket` | Optional socket-activation unit for the UNIX transport |
| `voicegod-socket.conf` | Drop-in enabling socket activation with `voicegod.service` |
| `voicegod-limits.conf` | Commented optional tuning drop-in (memory/CPU/nofile overrides) |

## Packaged installs (`.deb` / release tarball)

Release packages ship a package-layout copy of this unit at
`/usr/lib/systemd/user/voicegod.service` with
`ExecStart=/usr/bin/voicegod -config /etc/voicego/voicego.toml` (and
`/usr/lib/systemd/user/voicegod.socket`). Configs come from
`configs/release/` under `/etc/voicego/`, the `voicego` control/plugin CLI is
installed as `/usr/bin/voicego`, core engine metadata as
`/usr/share/voicego/engines/espeak-ng/plugin.json`, and config examples
including `examples/engines.d/espeak.toml` under
`/usr/share/doc/voicego/examples/`. The `.deb` does not enable or start
the unit; run as your user:

```bash
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

The tarball's `packaging/install.sh` installs the per-user layout below into
`$HOME/.local`, `~/.config/voicego` and `~/.config/systemd/user` (overridable
with `--prefix`/`--config-dir`/`--systemd-dir`) and rewrites `ExecStart=` and
the config's `plugin_dir`/engine/output paths to that prefix/config directory
(`--system` with a custom `--prefix`/`--config-dir` rewrites them the same
way). Optional socket-activation/limits drop-ins are installed as
reference files under `/usr/share/voicego/examples/systemd/` (package) or
`~/.local/share/voicego/examples/systemd/` (tarball user install) — copy them
into `~/.config/systemd/user/voicegod.service.d/` as shown below. Full
end-user instructions (engine toggling, graceful engine exclusion, audio,
Orca/Gorca) are in `docs/INSTALL.md`.

## Install (per user, no root)

VoiceGo v2 installs under a private prefix (`$HOME/.local`) with `voicegod` in
`~/.local/bin` and the core engine plugin in `~/.local/libexec/voicego`
(source-tree layout; the release tarball and `.deb` ship the core `espeak-ng`
engine, its metadata, the `voicego` CLI, configs and the Orca add-on — see
`docs/INSTALL.md`). Classic espeak, RHVoice and Piper
are optional per-user plugins installed separately. Classic espeak's release
path is the signed v2.7 plugin bundle installed with `voicego plugin install`
(seeded config plus managed `engines.d/espeak.toml` drop-in); the legacy
installers generate engine configs under `~/.config/voicego/engines/` and
append enabled stanzas to the user `voicego.toml`:

```bash
make install PREFIX=$HOME/.local

# Config: copy the sample, then edit paths for your prefix
# (/etc/voicego/... -> ~/.config/voicego/..., /usr/libexec/voicego ->
# ~/.local/libexec/voicego). The daemon also probes /etc/voicego/voicego.toml.
mkdir -p ~/.config/voicego/{engines,outputs}
cp configs/release/voicego.toml ~/.config/voicego/voicego.toml   # or configs/voicego.toml.example
cp configs/release/engines/espeak-ng.toml ~/.config/voicego/engines/
cp configs/release/outputs/alsa.toml     ~/.config/voicego/outputs/
cp configs/release/outputs/alsa-pipewire.toml ~/.config/voicego/outputs/
# Optional: cp configs/release/outputs/jack2.toml ~/.config/voicego/outputs/
# configs/release uses /etc/voicego and /usr/libexec/voicego: adjust those
# paths for the ~/.config/voicego / ~/.local/libexec/voicego prefix, or use
# the release tarball's install.sh which rewrites them automatically.

# Validate the config before starting (does not bind transports)
~/.local/bin/voicegod -lint -config ~/.config/voicego/voicego.toml

# Unit
mkdir -p ~/.config/systemd/user
cp contrib/systemd/voicegod.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

The unit runs `%h/.local/bin/voicegod -config %h/.config/voicego/voicego.toml`.
v2 flags are only `-config`, `-shutdown-grace` (default `5s`) and `-lint`.

`RuntimeDirectory=voicego` creates `$XDG_RUNTIME_DIR/voicego` (mode 0700) for
the default socket `$XDG_RUNTIME_DIR/voicego/voicego.sock`, the instance lock
`<socket>.lock`, and the go-plugin socket directory
`$XDG_RUNTIME_DIR/voicego/plugins`. In systemd user units `$XDG_RUNTIME_DIR` is
`%t` (`/run/user/$UID`).

## Readiness and watchdog

The unit uses `Type=notify`, `NotifyAccess=main` and `WatchdogSec=30s`:

- The daemon sends `READY=1` only after config validation, supervisor boot,
  sink construction, TLS setup and all accept loops are running. If the
  process never becomes ready, `TimeoutStartSec=120s` bounds startup (30 s
  engine handshake + 30 s warmup per eager engine, in parallel).
- `WATCHDOG=1` is sent every `WatchdogSec/2` (15 s) only while the accept loops
  are alive and the supervisor has not begun shutdown (`Supervisor.Alive()`).
  Engine state — including terminal `DEAD`/`EXCLUDED` — never withholds the
  keepalive (ADR-0022): engine faults stay in-process and visible via
  state/metrics/`503` instead of restarting the daemon under load. Failed
  notify writes retry (up to 3 attempts, delay `clamp(interval/4, 1ms, 1s)`);
  each write has a 1 s timeout.
- On SIGTERM/SIGINT the daemon sends `STOPPING=1` before bounded drain phases;
  `TimeoutStopSec=15s` leaves room for the default 5 s `-shutdown-grace` plus
  teardown before `KillMode=mixed` sends SIGKILL to the cgroup (engine plugins
  included).
- `Restart=on-failure`, `RestartSec=1s`; `StartLimitIntervalSec=120` and
  `StartLimitBurst=10` prevent a tight crash loop. After a failed start limit,
  clear it with `systemctl --user reset-failed voicegod.service`.

These behaviors require the supervision-capable `voicegod` build
(`internal/sdnotify`, READY/STOPPING/watchdog wiring). A build that does not
send `READY=1` will not start under `Type=notify` and times out after
`TimeoutStartSec`; install the units together with that build.

## Socket activation (optional)

`voicegod.socket` holds `%t/voicego/voicego.sock` across service restarts:

```ini
[Socket]
ListenStream=%t/voicego/voicego.sock
SocketMode=0600
FileDescriptorName=voicego
DirectoryMode=0700
RemoveOnStop=true
```

Do **not** add `PartOf=voicegod.service` to the socket unit: the socket must
survive service restarts so queued `connect()` calls succeed instead of seeing
`ENOENT`/`ECONNREFUSED` (this also closes the window where stock libspeechd
clients could autospawn upstream speech-dispatcher).

### Enabling socket activation

1. Ensure `voicegod` is an activation-capable build: it parses `LISTEN_PID`,
   `LISTEN_FDS` and `LISTEN_FDNAMES` (`FileDescriptorName=voicego`), claims the
   inherited UNIX listener, verifies `transports.unix.path` matches the bound
   path/inode, takes `<socket>.lock`, and never unlinks the activated path.
   Without activation the daemon falls back to binding/unlinking the socket
   itself.
2. Set `transports.unix.path` in the config to the socket unit's path, usually
   `$XDG_RUNTIME_DIR/voicego/voicego.sock` (the sample config already does).
   The path must be absolute, clean and at most 100 bytes. An activated fd
   with `transports.unix.enabled = false` fails startup. mTLS wrapping of an
   activated UNIX socket is not supported in this sprint (plain UNIX only;
   TCP/mTLS transports are unaffected).
3. Install the drop-in and socket unit, then enable both:

```bash
mkdir -p ~/.config/systemd/user/voicegod.service.d
cp contrib/systemd/voicegod-socket.conf \
   ~/.config/systemd/user/voicegod.service.d/10-socket.conf
cp contrib/systemd/voicegod.socket ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now voicegod.socket voicegod.service
```

The drop-in adds `Requires=voicegod.socket`, `After=voicegod.socket` and
`RuntimeDirectoryPreserve=yes` to the service. `RuntimeDirectoryPreserve=yes`
keeps the service's `RuntimeDirectory=voicego` cleanup from removing
`%t/voicego`/`voicego.sock` owned by the socket unit when the service stops.
This combination follows systemd's documented semantics; it has been verified
statically only so far, not yet with a transient user unit on the target host
(see "Verification status" below).

Without these two files the service runs standalone and binds/unlinks the
socket itself exactly as before.

### Restart and upgrade semantics

Socket activation makes restarts restart-resilient, not zero-downtime:

- The listening socket (and its inode) stays up; connections opened during the
  restart gap queue in the kernel backlog and are answered by the new
  instance.
- Existing connections and in-flight utterances are not handed off. Full
  session/connection migration is a non-goal. On shutdown, queued requests get
  a clean error (`703`), an active utterance may finish only within the
  session-drain window (20% of `-shutdown-grace`, 1 s at the 5 s default) and
  otherwise its session is cancelled and it ends with `703`/EOF, and clients
  reconnect on their next request. `spd-say` in flight fails with a connection
  error and succeeds when re-run; Orca reconnects on its communication-error
  path.
- No replay of queued messages across processes is guaranteed.

## Logs and durable state

By default the daemon logs to stderr, which systemd captures in the user
journal; `[server].log_file` is empty by default, so there is no log file
unless you opt in:

```bash
journalctl --user -u voicegod -f
journalctl --user -u voicegod -b
```

The user journal is volatile on systems without `/var/log/journal`; if logs
must survive reboot, enable persistent journal storage in
`/etc/systemd/journald.conf` (`Storage=persistent`) as root, or set
`[server].log_file` to a rotating file (mode 0600, symlinks refused, env
expanded; see the rotation keys `log_rotate_mb` 1..1024 default 10 and
`log_rotate_keep` 0..100 default 5 in `configs/release/voicego.toml`).
`voicegod` does not create the parent directory. Under the unit's
`ProtectSystem=strict`, only `%S/voicego`, `%t/voicego` and `%C/voicego` are
writable; `StateDirectory=voicego` already creates `~/.local/state/voicego`
(0700), so the packaged configuration recommends:

```toml
[server]
log_file = "$HOME/.local/state/voicego/voicegod.log"
```

No package creates a separate log directory or adds it to `ReadWritePaths`.
Engine plugin log level/format follow `[server].log_level`/`log_format` via
the engine contract environment, and their stderr is relayed into the host
logger (so it follows `log_file` too); there are no per-engine logging keys.

`StateDirectory=voicego` creates the durable state directory
`~/.local/state/voicego` (mode 0700; `%S/voicego`), listed in
`ReadWritePaths`. SIGUSR2 pprof bundles are written to
`~/.local/state/voicego/profiles/` (`$XDG_STATE_HOME/voicego/profiles`,
falling back to `/tmp` only when the state dir is unavailable). Earlier builds
wrote those bundles to `/tmp`. Engine-side stack/pprof dumps may still target
`/tmp`; under `ProtectSystem=strict` `/tmp` is read-only, so treat engine dumps
as best-effort and use the daemon's SIGUSR2 profile bundle instead. To inspect
a daemon profile:

```bash
kill -USR2 "$(systemctl --user show -p MainPID --value voicegod.service)"
ls -l ~/.local/state/voicego/profiles/
go tool pprof ~/.local/bin/voicegod ~/.local/state/voicego/profiles/voicegod-<pid>-<ts>-cpu.pprof
```

## Limits and ulimits

The unit sets `LimitNOFILE=8192`, `LimitMEMLOCK=64M`, `LimitRTPRIO=95` and
leaves `Nice=0`. Under a systemd **user** manager, `Limit*=` values can only
lower the hard limits the user manager inherited from login/PAM; they cannot
raise them. Two supported profiles:

### 1. Desktop user, no root changes

If the user manager's hard limits are already sufficient (check
`cat /proc/$(systemctl show -p MainPID --value "user@$(id -u).service")/limits`
and `prlimit --pid $(systemctl --user show -p MainPID --value voicegod.service)`
for a running service in your own session), the unit limits take effect as
written. If JACK RT or mlock fails, add a PAM limits file as root:

```ini
# /etc/security/limits.d/95-voicego.conf
# <user>  hard  rtprio   95
# <user>  soft  rtprio   95
# <user>  hard  memlock  64M
# <user>  soft  memlock  64M
# <user>  hard  nofile   8192
# <user>  soft  nofile   8192
```

Then log out and back in (the user manager inherits limits at login) and
verify `ulimit -r`, `ulimit -l`, `ulimit -n` in a fresh login shell and
`prlimit` for the service. VoiceGo only WARN-logs an mlock failure; JACK
simply runs without RT if `rtprio` is denied.

### 2. Kiosk / system deployment

For a system **service** (root install), the unit's own `Limit*=` applies
directly. For a kiosk using user units, root can raise the user manager's
limits for all user services with a drop-in:

```ini
# /etc/systemd/system/user@.service.d/10-voicego-limits.conf
[Service]
LimitRTPRIO=95
LimitMEMLOCK=64M
LimitNOFILE=8192
```

This raises the ceiling for every service of that user manager; note the
security trade-off. Then `systemctl daemon-reload` and restart the user
manager/session.

### Notes

- `LimitNOFILE=8192` covers the default `max_connections=1000` on UNIX + TCP
  plus engine pipes/sockets. Raise it together with `ssip.limits` if you raise
  connection caps (see `voicegod-limits.conf`).
- `LimitMEMLOCK=64M` covers the JACK ringbuffer and libjack internals; raise to
  `infinity` only if JACK logs mlock failure (huge `ring_periods`).
- Do **not** set negative `Nice` unless the user's `RLIMIT_NICE` is raised.
  Go audio writer goroutines are not RT-scheduled; the JACK callback thread is
  what needs `SCHED_FIFO` (`LimitRTPRIO=95`).
- Leave `RestrictRealtime=false`: `true` blocks libjack's callback thread from
  entering `SCHED_FIFO`.
- CPU pinning (`AllowedCPUs=2-3`) is optional and kiosk-only; leave unset on a
  desktop. JACK/PipeWire threads run outside this unit and are not pinned.
- `MemoryMax`/`MemoryHigh` are unset by default because engines (including
  optional Piper voice models, ~50 MiB each) share the cgroup; add only after
  measuring.
- `Environment=GOMEMLIMIT=36MiB` is set by default (Go soft heap limit): it
  lowers steady/idle daemon heap by a few MiB without latency regression.
  Engine plugins inherit it and each gets its own limit; it does **not** bound
  native/ONNX Runtime memory. Override it in a drop-in (e.g.
  `20-limits.conf`) for a large-heap Go engine.

## Security notes

`voicegod.service` applies a strict sandbox:

- `NoNewPrivileges=true`, `ProtectSystem=strict`, `ProtectHome=read-only`,
  `ReadWritePaths=%S/voicego %t/voicego %C/voicego`, `ProtectControlGroups=true`,
  `ProtectKernelModules=true`, `ProtectKernelTunables=true`,
  `RestrictRealtime=false`.
- `CacheDirectory=voicego` (`CacheDirectoryMode=0700`) creates and keeps
  `%C/voicego` (`~/.cache/voicego`) writable. Engine plugins may build runtime
  views under the user cache: for example, Vesper's flat symlink view of
  catalog-installed nested voice packs (`~/.cache/voicego/vesper/voices`)
  fails init under `ProtectHome=read-only` without this directory. Keeping the
  cache path writable lets the published plugin work unchanged.
- Read/execute access is preserved for `~/.local/bin/voicegod`,
  `~/.local/libexec/voicego/voicego-engine-*`, `~/.config/voicego/**` and
  model directories under `~/.local/share/voicego` (or `/usr/share/...`).
  Engine plugin configs are passed by path and opened by the plugin; they
  must be readable, not writable.
- Engine child processes are deliberately NOT running under a separate unit;
  they stay in this cgroup and inherit the sandbox. The daemon strips
  `LISTEN_*`, `NOTIFY_SOCKET` and `WATCHDOG_*` from child environments, so
  socket activation and notify fds do not leak to engines.
- go-plugin sockets live under `%t/voicego/plugins` (writable via
  `ReadWritePaths`), not `/tmp`.
- `ProtectSystem=strict` makes `/tmp` read-only too. `PrivateTmp=false` is kept
  only while a legacy piper config with `models_path = "/tmp/sherpapiper"` is
  in use; the path still works read-only, but move models to the installer's
  default `${XDG_DATA_HOME:-~/.local/share}/voicego/models` (or pass
  `--models-dir` to `install-linux.sh`) and then enable `PrivateTmp=true`.
- Never stop or restart the service by killing processes by name (`pkill`,
  `killall`); use `systemctl --user` and let `KillMode=mixed` reap the cgroup.

### Verification status

- **Static:** `systemd-analyze --user verify` passes on both unit files once
  the `ExecStart` binary is installed (systemd 257 on Debian 13). The only
  expected diagnostic on a build host without `~/.local/bin/voicegod` is
  `Command .../voicegod is not executable`.
- **Live (pending, `/live-test` only):** the strict sandbox with go-plugin
  spawning, `StateDirectory` writability under `ProtectHome=read-only`, the
  socket-activation `RuntimeDirectoryPreserve` interaction, watchdog/READY
  timing and RT limits have not yet been exercised in a transient user unit on
  this host. Run that verification with a temp config, null sink, stub engine
  and temp socket before claiming the profile verified; do not touch the
  production unit or audio stack.

## Verification commands (read-only unless noted)

Static unit checks never start or stop a service:

```bash
systemd-analyze --user verify contrib/systemd/voicegod.service \
                                  contrib/systemd/voicegod.socket
systemd-analyze --user verify ~/.config/systemd/user/voicegod.service \
                                  ~/.config/systemd/user/voicegod.socket

# Equivalent syntax check on a host where ~/.local/bin/voicegod is not installed:
tmp=$(mktemp -d)
cp contrib/systemd/voicegod.service contrib/systemd/voicegod.socket "$tmp"/
sed -i 's|^ExecStart=.*|ExecStart=/bin/true|' "$tmp/voicegod.service"
systemd-analyze --user verify "$tmp/voicegod.service" "$tmp/voicegod.socket"
rm -rf "$tmp"
```

After installing (operator commands; they query the running service):

```bash
systemctl --user status voicegod.service
systemctl --user show -p Type -p NotifyAccess -p WatchdogUSec \
  -p Restart -p TimeoutStopUSec -p MainPID voicegod.service
ls -la "$XDG_RUNTIME_DIR/voicego/" ~/.local/state/voicego/
journalctl --user -u voicegod -n 100
# Expected boot lines (when the supervision build is running):
journalctl --user -u voicegod -b | grep -E 'voicegod: (ready|stopped)'
```

With socket activation installed, verify the socket unit is independent of the
service (`PartOf` must be absent) and that the path survives a restart:

```bash
systemctl --user cat voicegod.socket
stat -c '%i %a %n' "$XDG_RUNTIME_DIR/voicego/voicego.sock"
systemctl --user restart voicegod.service
stat -c '%i %a %n' "$XDG_RUNTIME_DIR/voicego/voicego.sock"   # same inode, mode 600
```

## Pointing clients at VoiceGo

Set the standard libspeechd/Python client address in the session environment:

```bash
export SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock
```

For systemd user services (including Orca launched from the session), add a
drop-in at `~/.config/environment.d/voicego.conf` with the concrete path, e.g.
`SPEECHD_ADDRESS=unix_socket:/run/user/1000/voicego/voicego.sock` (replace the
UID), then log out and back in.

### Disable upstream speech-dispatcher autospawn

If VoiceGo is restarting or down, libspeechd/Python clients may otherwise run
`speech-dispatcher --spawn --socket-path <that path>` and create an upstream
daemon on VoiceGo's socket. Prevent that before pointing stock clients at
VoiceGo:

- Set `DisableAutoSpawn` (uncomment it) in
  `~/.config/speech-dispatcher/speechd.conf`, **or**
- export `SPEECHD_CMD=/bin/false` in the client environment (the spawn command
  exists but fails, so the client reports a clean connection error).

The provided Orca add-on passes `autospawn=False` itself. For `spd-say` and
other C libspeechd clients, use one of the options above. Orca 48.1 can also
use its stock Speech Dispatcher backend with `SPEECHD_ADDRESS` set; see
`contrib/orca/README.md`. With socket activation enabled, the socket stays
present across restarts, removing the path-missing trigger for autospawn, but
keep autospawn disabled for crash/stop windows.
