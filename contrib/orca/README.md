# VoiceGo in Orca's Speech-system dropdown (Orca 48.x)

This directory adds **VoiceGo** as a third speech system alongside Speech
Dispatcher and Spiel in *Preferences -> Voice -> Speech system* for Orca 48.x
(checked structurally against Debian 13's Orca 48.1 API and smoke-tested in an
isolated headless Orca 48.1 session — private Xvfb + `dbus-run-session`, test
`voicegod`, `null` sink — for both this add-on and stock
`speechdispatcherfactory`; real desktop AT-SPI apps, Orca GUI/braille and real
audio output remain untested). It does not patch the Orca package.

```
~/.local/share/orca/
├── orca-customizations.py   ← registers orca.voicegofactory + settings.speechFactoryModules
└── voicegofactory.py        ← Orca 48.x speech-server factory (camelCase API),
                               autospawn=False, points at $XDG_RUNTIME_DIR/voicego/voicego.sock
```

## Install

From the source tree:

```bash
mkdir -p ~/.local/share/orca

cp contrib/orca/voicegofactory.py ~/.local/share/orca/voicegofactory.py
cp contrib/orca/orca-customizations.py ~/.local/share/orca/orca-customizations.py
# If you already have an orca-customizations.py, merge the body manually.
```

From an installed package, the add-on files and this README are shipped in
the documentation directory — `/usr/share/doc/voicego/orca/` for the `.deb`
(or `--system` tarball install), or `~/.local/share/doc/voicego/orca/` for a
per-user tarball install (`$PREFIX/share/doc/voicego/orca/` for a custom
prefix):

```bash
mkdir -p ~/.local/share/orca
cp /usr/share/doc/voicego/orca/voicegofactory.py ~/.local/share/orca/
cp /usr/share/doc/voicego/orca/orca-customizations.py ~/.local/share/orca/
# merge orca-customizations.py if you already have one
```

Installation, engine selection, and systemd setup for the packages are
covered in [`docs/INSTALL.md`](../../docs/INSTALL.md).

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
- `voicegofactory.py` raises `ImportError` at import time when this Orca API
  is absent (for example on a different Orca release), so a future Orca
  rename does not silently misbehave. `orca-customizations.py` catches that
  error so Orca still starts with its stock speech system rather than
  failing; the VoiceGo entry is then simply not registered.

## Socket path and autospawn

The factory connects with `autospawn=False` (requires python3-speechd with
`address`/`autospawn` kwargs, e.g. Debian 13's 0.12.0). If VoiceGo is not
running it reports a connection error instead of letting upstream
speech-dispatcher spawn on VoiceGo's socket. Address selection:

1. `VOICEGO_SOCKET` — a path or full SSIP address (`unix_socket:/path`);
2. else `SPEECHD_ADDRESS` — standard libspeechd address;
3. else `unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock`.

The default is the canonical nested path used by `configs/voicego.toml.example`
and `contrib/systemd/voicegod.socket`. Gorca's own default is the flat
`$XDG_RUNTIME_DIR/voicego.sock`; the two defaults differ. When both clients
share one daemon, start Gorca with
`--voicego-socket=$XDG_RUNTIME_DIR/voicego/voicego.sock` (or point this add-on
at the flat path with `VOICEGO_SOCKET`).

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
speech and SSML marks; the remaining wire differences are listed in
[`docs/WIRE_DIVERGENCES.md`](../../docs/WIRE_DIVERGENCES.md) (for example,
notifications default off, strict-higher preemption rows still differ from
stock, and full `HISTORY` is unimplemented; behavioural `PAUSE`/`RESUME` is
implemented in v2.2 and `BLOCK` grouping in v2.8.5).

## Known limitations

- **No native Pulse sink.** v2.3 adds the in-process native `pipewire` sink;
  the available sinks are `pipewire`, `alsa`, `jack2` and `null`. On a PipeWire
  desktop use the native `pipewire` sink or
  [`configs/outputs/alsa-pipewire.toml`](../../configs/outputs/alsa-pipewire.toml)
  (`device = "pipewire"` through `pipewire-alsa`) to follow the WirePlumber
  default sink; see [`docs/DEPLOYMENT.md`](../../docs/DEPLOYMENT.md) §4 for
  sink setup and routing.
- **No live Orca session in the automated gate.** The add-on is checked
  structurally against Debian 13's Orca 48.1 API, and the SSIP paths are
  covered by the raw-frame and libspeechd conformance tests. An isolated
  headless Orca 48.1 smoke test (private Xvfb + `dbus-run-session`, test
  daemon, `null` sink) passed for both the `voicegofactory` add-on and stock
  `speechdispatcherfactory`, covering the `SET OUTPUT_MODULE default` fix
  (stock Orca sends `default`; VoiceGo resolves it to the configured default
  engine). Real desktop AT-SPI apps, GUI/braille and real audio output remain
  untested, and this smoke test is not part of the automated gate.
- **Remaining SSIP gaps** (not required for basic Orca speech, and shared
  with stock clients): full `HISTORY` is unimplemented (only
  `HISTORY GET CLIENT_ID`), and strict-higher preemption parity
  (`types.Preempts` vs stock) remains a follow-up. `BLOCK` grouping
  (`260`/`330`/`261`/`331`, `332` gating, group-aware equal-priority
  `TEXT`/`NOTIFICATION` preemption, default priority `MESSAGE`) landed in
  v2.8.5 (ADR-0009 §7). Behavioural `PAUSE`/`RESUME`
  (`211`/`212`, notification-gated `704`/`705`, scoped) is implemented in v2.2
  (ADR-0008); a paused active utterance keeps the output lease until it
  resumes or is stopped/cancelled (documented limitation). Language-tag
  normalization, notification subscriptions (default off), `STOP`/`CANCEL`
  scopes (`self`/`all`/client UID), `PUNCTUATION`/`CAP_LET_RECOGN`/`PITCH_RANGE`/
  `VOICE_TYPE` (forwarded via engine protocol minor 2), `225`-before-event
  ordering and the `X-*` extension verbs are implemented. See
  [`docs/WIRE_DIVERGENCES.md`](../../docs/WIRE_DIVERGENCES.md),
  [`SSIP_VERBS.md`](../../SSIP_VERBS.md),
  [ADR-0002](../../docs/adr/0002-bounded-priority-queue.md),
  [ADR-0008](../../docs/adr/0008-pause-resume-semantics.md), and
  [ADR-0009](../../docs/adr/0009-block-grouping-deferred.md).
- **JACK recovery** from server loss or sample-rate changes is implemented by
  the output arbiter ([ADR-0006](../../docs/adr/0006-sink-device-events.md));
  ALSA detects unplug through `Write`/`Drain` errors only (no hotplug events).

## Uninstall

```bash
rm ~/.local/share/orca/voicegofactory.py
rm ~/.local/share/orca/orca-customizations.py  # or remove the VoiceGo lines
orca --replace
```
