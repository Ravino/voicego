# Largo engine plugin for VoiceGo

`voicego-engine-largo` (`PluginVersion` `1.0.0`) is the VoiceGo engine plugin
for the Largo Russian speech engine (`Ravino/voicego-engine-largo`). It is an
integration wrapper only: synthesis, prosody, timbre presets and `LGP1` (`.lgp`)
voice-pack decoding live in the engine's pinned staticlib (`liblargo_tts.a`),
reached through the versioned C ABI in `include/largo_tts.h`.

The plugin ships no voice data and no engine library in git. Voice packs are
catalog data assets (`largo-voice-lina`, `largo-voice-dan`) installed under the
engine data directory, and the native build links the pinned release input
staged by `scripts/resolve_plugin_inputs.py engine --engine largo`.

## Catalogue

| Voice id | Display name | Native PCM |
|---|---|---|
| `lina` (preferred default) | Lina | 44000 Hz mono S16LE |
| `dan` | Dan | 44000 Hz mono S16LE |

Voices are discovered from installed `.lgp` packs, either flat
(`<voices_dir>/<id>.lgp`) or in the catalog data layout
(`<voices_dir>/<id>/<id>.lgp`). Language: `ru` (Russian); gender follows the
pack profile (`lina` female, `dan` male; unknown custom packs advertise no
gender). The pack's own sample rate is reported per voice and stamped on the
chunk (44000 Hz for Lina/Dan). `Validate` reports an actionable error when no
packs are installed.

## Capabilities and wire mapping

- Streaming PCM chunks, cancellation, SSIP rate (`-100..100` mapped 0.5×–4.0×),
  pitch (±6 semitones), volume (linear gain with mute), timbre presets/aliases
  (`default_preset`, `[voice_presets]`) and config-level tone, style overrides
  (`pitch_semitones`, `formant_scale`, EQ shelves/presence, `breath_db`,
  `pause_scale`), `chunk_samples` and dictionary overlays.
- Not supported (advertised false; accepted as no-ops with a warning): SSML,
  index marks, progress, punctuation, capital-letter recognition, pitch range,
  voice type, spelling.
- Config fields: `data_path`, `voices_dir`, `dict_path`, `dict_dir`,
  `default_voice`, `default_preset`, `voice_presets`, `tone`, `voice_tones`,
  `pitch_semitones`, `formant_scale`, `eq_low_db`, `eq_presence_db`,
  `eq_high_db`, `breath_db`, `pause_scale`, `chunk_samples`.
  See `largo.example.toml` for ranges and defaults; unknown keys fail start.
- Pack-defined personas may add or override presets in an optional
  `presets.toml` sidecar beside the pack; the config-level preset fields accept
  the twelve built-in presets and their engine aliases.

## Backends

- **Stub (default build):** `//go:build !linux || !largo_real || !cgo`; emits a
  deterministic synthetic tone for unit tests, conformance and `make gate`.
- **Native (production):** `//go:build linux && largo_real && cgo`; links
  `liblargo_tts.a` through `include/largo_tts.h` with the C callback trampoline
  in `native.go`. `voicegod` never links a TTS library.

## Build and test

```sh
. ./.envrc
make largo-engine-input     # resolve pinned release into build/native-inputs/largo-amd64
make largo-bundle           # signed local bundle under build/largo-plugin
make largo-bundle-arm64     # cross-built arm64 bundle (aarch64-linux-gnu-gcc; set LARGO_ENGINE_DIR=build/native-inputs/largo-arm64 after resolving arm64 input)
go test ./cmd/voicego-engine-largo/
go test -race ./cmd/voicego-engine-largo/
make largo-test             # native cgo tests (skip without voice packs)
bash scripts/largo_smoke.sh # isolated test-daemon SSIP smoke
```

`build/native-inputs/<engine>-<arch>` contains only the pinned header,
staticlib, runtime dictionaries and licenses; shared libraries and CLI tools
from the upstream release are never extracted or linked.

## Install and use

```sh
voicego plugin install largo --yes
```

The catalog installs the plugin plus the recommended Lina and Dan voice packs
under `$XDG_DATA_HOME/voicego/engines/largo/data/<pack>/` and seeds `data_path`
in the engine config. The catalog trust key is verified by the installed CLI.
Users installing packs manually may set `voices_dir` or copy `.lgp` files under
the data path. Publishing a new engine release is pinned through
`scripts/pin_engine_release.py --engine largo`; voice data is built and pinned
via `scripts/build_largo_voice_assets.py`.
