# systemd user units for VoiceGo

Install once per user account:

```bash
go install voicego/cmd/voicegod@latest          # or: go build -o ~/.local/bin/voicegod ./cmd/voicegod
mkdir -p ~/.config/systemd/user ~/.local/state/voicego
cp voicegod.service voicegod.socket ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

Optional socket-activation mode (daemon starts on first SSIP connect):

```bash
systemctl --user enable --now voicegod.socket
systemctl --user disable voicegod.service        # let the socket pull the service
```

Logs:
```bash
journalctl --user -u voicegod -f
tail -f ~/.local/state/voicego/voicegod.log
```

Set `SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock` in your
shell rc to point libspeechd clients (spd-say, Orca, gorca) at VoiceGo
instead of the upstream speech-dispatcher.
