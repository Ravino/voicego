# VoiceGo in Orca's Speech-system dropdown (Orca 48.x)

This directory adds **VoiceGo** as a third speech system alongside Speech
Dispatcher and Spiel in *Preferences -> Voice -> Speech system* for Orca 48.x
(tested structurally against Debian 13's Orca 48.1 API; no live Orca session
was run in this pass). It does not patch the Orca package.

```
~/.local/share/orca/
├── orca-customizations.py   ← registers orca.voicegofactory + settings.speechFactoryModules
└── voicegofactory.py        ← Orca 48.x speech-server factory (camelCase API),
                               autospawn=False, points at $XDG_RUNTIME_DIR/voicego/voicego.sock
```

## Install

```bash
mkdir -p ~/.local/share/orca

cp contrib/orca/voicegofactory.py ~/.local/share/orca/voicegofactory.py
cp contrib/orca/orca-customizations.py ~/.local/share/orca/orca-customizations.py
# If you already have an orca-customizations.py, merge the body manually.
```

Restart Orca:

```bash
orca --replace
```

Open *Preferences -> Voice -> Speech system* — VoiceGo should appear as a
third option. The module loads one speech server for the default synthesizer
plus one per engine returned by VoiceGo's `LIST OUTPUT_MODULES`. To make it
the startup default without using the GUI, set `ORCA_VOICEGO_DEFAULT=1` in
Orca's environment before launching it.

## What is Orca 48.1-specific

- Orca 48.1 has **no** `orca.speech_manager` / `SPEECH_FACTORY_MODULES`; the
  customization edits `orca.settings.speechFactoryModules` and exposes the
  module as `orca.voicegofactory` (Orca's factory loader imports
  `orca.<name>`).
- Factory methods are camelCase (`getFactoryName`, `getSpeechServers`,
  `shutdownActiveServers`) plus `get_speech_server`; speech servers implement
  `getVoiceFamilies`, `getOutputModule`, `setOutputModule`,
  `updateCapitalizationStyle`, `updatePunctuationLevel`, etc.
- Orca 48.1's SSML helper is `SSML.markupText`, not `markup_text`.
- `voicegofactory.py` fails its import loudly if this Orca API is absent, so
  a future Orca rename does not silently misbehave.

## Socket path and autospawn

The factory connects with `autospawn=False` (requires python3-speechd with
`address`/`autospawn` kwargs, e.g. Debian 13's 0.12.0). If VoiceGo is not
running it reports a connection error instead of letting upstream
speech-dispatcher spawn on VoiceGo's socket. Address selection:

1. `VOICEGO_SOCKET` — a path or full SSIP address (`unix_socket:/path`);
2. else `SPEECHD_ADDRESS` — standard libspeechd address;
3. else `unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock`.

Set the path explicitly if voicegod listens elsewhere:

```bash
export VOICEGO_SOCKET="unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock"
orca --replace
```

For stock clients (`spd-say`, stock Orca backend, other libspeechd apps),
export `SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock`
and disable upstream autospawn — see `contrib/systemd/README.md`
(`DisableAutoSpawn` in speechd.conf or `SPEECHD_CMD=/bin/false`).

## Alternative: stock Speech Dispatcher backend + environment

If you do not want the add-on, Orca 48.1's own `speechdispatcherfactory` can
talk to VoiceGo over `SPEECHD_ADDRESS` once autospawn is disabled
(`DisableAutoSpawn` or `SPEECHD_CMD=/bin/false`). That path works for basic
speech and SSML marks but inherits the core SSIP gaps listed in the platform
report (async error framing, notification subscriptions, CANCEL/STOP scope,
punctuation/caps applied by engines, etc.).

## Known core-side limitations (pending go-engineer work)

- VoiceGo currently matches language tags case-sensitively; the add-on
  lower-cases tags it sends (`en-US` -> `en-us`), but stock clients may still
  send mixed-case tags.
- `PUNCTUATION`, `CAP_LET_RECOGN`, `PITCH_RANGE`, `VOICE_TYPE`, `PAUSE`/
  `RESUME`, `BLOCK`, `CANCEL ALL`/`STOP ALL` are accepted but not fully
  applied/passed to engines; `SET NOTIFICATION` is acked but not enforced.
- `say_all` progress depends on VoiceGo emitting `225` before `700`/`701`/
  `702` and on mark handling (core Sprint 0/1 items).
- PipeWire/Pulse native sinks and JACK server-restart recovery are not yet
  implemented; ALSA-default and direct JACK2 are the available sinks.

## Uninstall

```bash
rm ~/.local/share/orca/voicegofactory.py
rm ~/.local/share/orca/orca-customizations.py  # or remove the VoiceGo lines
orca --replace
```
