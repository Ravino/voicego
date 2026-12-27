# Vesper engine plugin for VoiceGo

`voicego-engine-vesper` (`PluginVersion` `1.0.1`) is the VoiceGo engine plugin
for the Vesper Russian speech engine (`Ravino/voicego-engine-vesper`). It is an
integration wrapper only: synthesis, prosody and VSPK1 unit-bank decoding live
in the engine's pinned staticlib (`libvesper_tts.a`), reached through the
versioned C ABI in `include/vesper_tts.h`.

The plugin ships no voice data and no engine library in git. Voice banks are
catalog data assets (`vesper-voice-mark`, `vesper-voice-taya`) installed under
the engine data directory, and the native build links the pinned release input
staged by `scripts/resolve_plugin_inputs.py engine --engine vesper`.

## Catalogue

| Voice id | Bank | Native PCM |
|---|---|---|
| `mark` (default) | `mark.vspk` | 22050 Hz mono S16LE |
| `taya` | `taya.vspk` | 22050 Hz mono S16LE |

Voices are discovered from flat `*.vspk` banks; catalog installs place
`<pack>/<pack>.vspk` under `data_path`, which the plugin exposes to the engine
through a flat symlink view under `$XDG_CACHE_HOME/voicego/vesper/voices`.
Language: `ru`; `mark` male, `taya` female.

## Capabilities and wire mapping

- Streaming PCM chunks, cancellation, SSIP rate (TD-PSOLA 0.5×–4.0×), pitch
  (±6 semitones), volume, config-level tone, native personas (`default_preset`,
  `voice_presets`), breath (`breath`, `voice_breaths`) and formant scale
  (`formant_scale`, `voice_formant_scales`), dictionary overlays and backend
  selection (`auto`, `native`/`pack`, `formant`).
- Not supported (advertised false; accepted as no-ops with a warning): SSML,
  index marks, progress, punctuation, capital-letter recognition, pitch range,
  voice type, spelling.
- Cancellation during native render is observed when rendering finishes
  without emitting audio; formant synthesis checks inside rendering too.
- Config fields: `data_path`, `voices_dir`, `default_voice`, `backend`, `tone`,
  `voice_tones`, `default_preset` (15 personas), `voice_presets`, `breath`,
  `voice_breaths`, `formant_scale`, `voice_formant_scales`, `dict_dir`,
  `dict_path`. See `vesper.example.toml`; unknown keys fail start.

## Backends

- **Stub (default build):** `//go:build !linux || !vesper_real || !cgo`; emits
  a deterministic synthetic tone for tests, conformance and `make gate`.
- **Native (production):** `//go:build linux && vesper_real && cgo`; links
  `libvesper_tts.a` through `include/vesper_tts.h` with the callback trampoline
  in `vesper_bridge.c`. `voicegod` never links a TTS library.

## Build and test

```sh
. ./.envrc
make vesper-engine-input    # resolve pinned release into build/native-inputs/vesper-amd64
make vesper-bundle          # signed local bundle under build/vesper-plugin
make vesper-bundle-arm64    # cross-built arm64 bundle (aarch64-linux-gnu-gcc)
go test ./cmd/voicego-engine-vesper/
go test -race ./cmd/voicego-engine-vesper/
make vesper-test            # native cgo tests (skip without voice packs)
bash scripts/vesper_smoke.sh # isolated test-daemon SSIP smoke
```

`build/native-inputs/<engine>-<arch>` contains only the pinned header,
staticlib, runtime dictionaries and licenses; shared libraries and CLI tools
from the upstream release are never extracted or linked.

## Install and use

```sh
voicego plugin install vesper
```

The catalog installs the plugin plus the recommended VSPK1 voice banks under
`$XDG_DATA_HOME/voicego/engines/vesper/data/<pack>/` and seeds `data_path` in
the engine config. Publishing a new engine release is pinned through
`scripts/pin_engine_release.py --engine vesper`; voice data is built and pinned
via `scripts/build_engine_voice_assets.py --engine vesper`.
