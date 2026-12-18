# systemd user units for VoiceGo

## Install (per user, no root)

VoiceGo v2 installs under a private prefix (`$HOME/.local`) with `voicegod` in
`~/.local/bin` and engine plugins in `~/.local/libexec/voicego`:

```bash
make install PREFIX=$HOME/.local

# Config: copy the sample, then edit paths for your prefix
# (/etc/voicego/... -> ~/.config/voicego/..., /usr/libexec/voicego ->
# ~/.local/libexec/voicego). The daemon also probes /etc/voicego/voicego.toml.
mkdir -p ~/.config/voicego/{engines,outputs}
cp configs/voicego.toml.example ~/.config/voicego/voicego.toml
cp configs/engines/espeak-ng.toml ~/.config/voicego/engines/
cp configs/engines/rhvoice.toml   ~/.config/voicego/engines/
cp configs/engines/piper.toml    ~/.config/voicego/engines/
cp configs/engines/espeak.toml   ~/.config/voicego/engines/
cp configs/outputs/alsa.toml     ~/.config/voicego/outputs/
# Optional: cp configs/outputs/jack2.toml ~/.config/voicego/outputs/

# Validate the config before starting (does not bind transports)
~/.local/bin/voicegod -lint -config ~/.config/voicego/voicego.toml

# Unit
mkdir -p ~/.config/systemd/user
cp contrib/systemd/voicegod.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

`voicegod.service.hardened` is an optional restart-reliability profile; install
it as `~/.config/systemd/user/voicegod.service` instead of the default unit.
Both units run `voicegod -config %h/.config/voicego/voicego.toml` (v2 flags are
only `-config`, `-shutdown-grace`, `-lint`). They create
`$XDG_RUNTIME_DIR/voicego` (mode 0700) via `RuntimeDirectory=voicego`, and the
default socket path is:

```
$XDG_RUNTIME_DIR/voicego/voicego.sock
```

## Socket activation is not implemented yet

There is **no** `voicegod.socket` unit in this tree. The daemon does not read
`LISTEN_FDS`/`sd_listen_fds`, and systemd socket activation would bind the
socket before the daemon starts while the daemon's own `UnixTransport` still
expects to create and unlink its socket path. Socket activation (plus
zero-downtime restart) is deferred to Sprint 2+; do not install a socket unit
until that lands.

## Logs and state

The daemon logs only to stderr, which systemd captures in the user journal;
there is no `-log` flag and no log file:

```bash
journalctl --user -u voicegod -f
# optional pprof bundle on SIGUSR2 (writes under /tmp currently)
```

State/runtime directories are `~/.local/state/voicego` and
`$XDG_RUNTIME_DIR/voicego`.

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
`contrib/orca/README.md`.
