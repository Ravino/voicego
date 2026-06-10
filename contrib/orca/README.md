# VoiceGo in Orca's Speech-system dropdown

This directory makes Orca show **VoiceGo** as a third entry alongside Speech
Dispatcher and Spiel in *Preferences → Voice → Speech system*.

The Orca package itself isn't patched — adding the entry is one customisation
file Orca loads at startup, plus a thin factory module living next to it.

```
~/.local/share/orca/
├── orca-customizations.py   ← appends "voicegofactory" to SPEECH_FACTORY_MODULES
└── voicegofactory.py        ← thin subclass of speechdispatcherfactory, points libspeechd at voicego.sock
```

## Install

```bash
mkdir -p ~/.local/share/orca

# Copy (or symlink) both files into orca's per-user dir
cp contrib/orca/voicegofactory.py ~/.local/share/orca/voicegofactory.py
cp contrib/orca/orca-customizations.py ~/.local/share/orca/orca-customizations.py

# If you already had an orca-customizations.py, merge the body manually.
```

Restart Orca:

```bash
orca --replace
```

Open *Preferences → Voice → Speech system* — VoiceGo should be the third
option.

## How it works

`voicegofactory.SpeechServer` inherits from
`orca.speechdispatcherfactory.SpeechServer` and only overrides two things:

1. `get_factory_name()` returns the string `"VoiceGo"` — the label Orca
   prints in the dropdown.
2. `_init()` sets `SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock`
   before calling the parent's `_init()`, so libspeechd dials our socket
   instead of speech-dispatcher's. The env var is restored after the
   connection is open.

`orca-customizations.py` adds `~/.local/share/orca` to `sys.path` and
appends `"voicegofactory"` to Orca's `SPEECH_FACTORY_MODULES` list. Orca's
speech-server loader tries `orca.<name>` first then falls back to a bare
import from `sys.path`, which is how our factory gets picked up without
dropping files into Orca's site-packages.

## Overriding the socket path

If voicegod listens at a non-default location, set:

```bash
export VOICEGO_SOCKET="unix_socket:/path/to/voicego.sock"
orca --replace
```

The factory reads `VOICEGO_SOCKET` and falls back to
`unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock` otherwise.

## Uninstall

```bash
rm ~/.local/share/orca/voicegofactory.py
rm ~/.local/share/orca/orca-customizations.py  # or just remove the VoiceGo lines
orca --replace
```
