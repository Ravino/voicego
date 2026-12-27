# Lumen engine plugin for VoiceGo

`voicego-engine-lumen` (`PluginVersion` `1.0.1`) is the VoiceGo engine plugin
for the Lumen Russian speech engine (`Ravino/voicego-engine-lumen`). It is an
integration wrapper only: synthesis, prosody, timbre presets and voice-pack
decoding live in the engine's pinned staticlib (`liblumen_tts.a`), reached
through the versioned C ABI in `include/lumen_tts.h`.

The plugin ships no voice data and no engine library in git. Voice packs are
catalog data assets (`lumen-voice-<pack>`) installed under the engine data
directory, and the native build links the pinned release input staged by
`scripts/resolve_plugin_inputs.py engine --engine lumen`.

## Catalogue

| Voice id | Display name | Native PCM |
|---|---|---|
| `yar_premium` (preferred default) | Yar Premium | 22050 Hz mono S16LE |
| `yar` | Yar | 22050 Hz mono S16LE |
| `kira_premium` | Kira Premium | 22050 Hz mono S16LE |
| `kira` | Kira | 22050 Hz mono S16LE |
| `mila_premium` | Mila Premium | 22050 Hz mono S16LE |
| `mila` | Mila | 22050 Hz mono S16LE |

Voices are discovered from installed packs (`<pack>/manifest.json`,
`index.bin`, `corpus.pcm`, optional `features.bin`). Language: `ru` (Russian);
gender follows the frontend profile (`yar` male, `kira`/`mila` female).
`output_rate = 48000` negotiates 48 kHz output; default is native 22050 Hz.
`early_stream = true` enables the engine's opt-in phrase-wise streaming
(`LUMEN_TTS_PARAM_EARLY_STREAM`), lowering first-chunk latency on long text at
the cost of a ~0.3-2.5% duration difference from offline output; it is off by
default so normal streaming PCM stays byte-identical to offline.
`Validate` reports an actionable error when no packs are installed.

## Capabilities and wire mapping

- Streaming PCM chunks, cancellation, SSIP rate (`-100..100` mapped 0.5×–4.0×),
  pitch (±6 semitones), volume (linear gain with mute), timbre presets/aliases
  and config-level tone, formant shift, EQ shelves, breathiness, DSP smoothing,
  duration scale and dictionary overlays.
- Not supported (advertised false; accepted as no-ops with a warning): SSML,
  index marks, progress, punctuation, capital-letter recognition, pitch range,
  voice type, spelling.
- Config fields: `data_path`, `voices_dir`, `dict_dir`, `dict_path`,
  `default_voice`, `default_preset`, `voice_presets`, `voice_tones`,
  `output_rate`, `normalize`, `early_stream`, `tone`, `formant_shift`, `brightness_db`,
  `warmth_db`, `resonance_db`, `breathiness`, `dsp_smooth`, `duration_scale`,
  `chunk_samples`, `threads`, `beam_width`, `top_k`, `crossfade_samples`.
  See `lumen.example.toml` for ranges and defaults; unknown keys fail start.

## Backends

- **Stub (default build):** `//go:build !linux || !lumen_real || !cgo`; emits a
  deterministic synthetic tone for unit tests, conformance and `make gate`.
- **Native (production):** `//go:build linux && lumen_real && cgo`; links
  `liblumen_tts.a` through `include/lumen_tts.h` with the C callback trampoline
  in `lumen_bridge.c`. `voicegod` never links a TTS library.

## Build and test

```sh
. ./.envrc
make lumen-engine-input     # resolve pinned release into build/native-inputs/lumen-amd64
make lumen-bundle           # signed local bundle under build/lumen-plugin
make lumen-bundle-arm64     # cross-built arm64 bundle (aarch64-linux-gnu-gcc; set LUMEN_ENGINE_DIR=build/native-inputs/lumen-arm64, or --engine-dir, after resolving arm64 input)
go test ./cmd/voicego-engine-lumen/
go test -race ./cmd/voicego-engine-lumen/
make lumen-test             # native cgo tests (skip without voice packs)
bash scripts/lumen_smoke.sh # isolated test-daemon SSIP smoke
```

`build/native-inputs/<engine>-<arch>` contains only the pinned header,
staticlib, runtime dictionaries and licenses; shared libraries and CLI tools
from the upstream release are never extracted or linked.

## Install and use

```sh
voicego plugin install lumen
```

The catalog installs the plugin plus the recommended voice packs under
`$XDG_DATA_HOME/voicego/engines/lumen/data/<pack>/` and seeds `data_path` in
the engine config. The catalog trust key is verified by the installed CLI.
Users installing packs manually may set `voices_dir` or copy pack directories
under the data path. Publishing a new engine release is pinned through
`scripts/pin_engine_release.py --engine lumen`; voice data is built and pinned
via `scripts/build_engine_voice_assets.py --engine lumen`.
