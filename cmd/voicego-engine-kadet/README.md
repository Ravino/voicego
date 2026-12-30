# Kadet engine for VoiceGo

`voicego-engine-kadet` (`PluginVersion` `1.0.0`) is the out-of-tree Kadet
Russian/Ukrainian speech engine plugin, built only on the public `pkg/api` and
`pkg/sdk` interfaces. It links the pinned
[Kadet TTS](https://github.com/Ravino/voicego-engine-kadet) staticlib
(`libkadet_tts.a`, C ABI v1) and streams PCM from an installed voice pack.

The catalog exposes engine `kadet`, languages `ru` (`Russian`) and `uk`
(`Ukrainian`), and the voice `egor` at 22050 Hz mono S16LE (the pack's
`meta.tsv` sample rate is reported and stamped on every chunk). Early
streaming is the engine's natural path: chunks are delivered as soon as they
are finalized (first-callback target <= 50 ms). Output is mono S16LE PCM.
The engine supports SSIP rate, pitch and volume, cancellation, is reentrant
and advertises `SHARED` sharing mode. `supports_ssml` is false (markup is
stripped if a direct caller sets `Ssml`); per-request punctuation, spelling,
voice type and pitch range are advertised false and accepted as no-ops.

## Backends

- **Stub (default build).** `backend_stub.go` builds with
  `//go:build !linux || !kadet_real || !cgo`. It reports `kadet-tts stub
  (synthetic tone; not for production speech)` and streams a deterministic
  tone so `make gate`, unit tests and conformance run without cgo or voice
  packs. It is not speech; never ship the default build to users.
- **Native (production).** `native.go` builds with
  `//go:build linux && kadet_real && cgo`, includes `include/kadet_tts.h` and
  links `libkadet_tts.a`. Each voice pack directory is opened once into a
  shared read-only engine handle; each request creates a stream, bridges
  chunk callbacks to the SDK sink and cancels through
  `kadet_tts_stream_cancel` on context cancellation.

`voicegod` links no TTS library; only this plugin links the engine staticlib.

## Voice packs

Voice packs are external data and are never bundled in the plugin. A pack is
a directory with `meta.tsv`, `pack.json` and `units.pcm` (for example the
catalog asset `kadet-voice-egor` installed under `<data_path>/egor/`):

```text
$XDG_DATA_HOME/voicego/engines/kadet/data/egor/
  meta.tsv
  pack.json
  units.pcm
```

Voice discovery reads the packs under the voices root (`data_path` by
default; overridden by `voices_dir`, then `KADET_VOICES_DIR`,
`KADET_VOICE_DIR`, `VOICEGO_VOICES_DIR`). Without a pack the plugin starts
with an empty catalogue and `Validate` reports an actionable failure.

## Configuration

The template is [`kadet.example.toml`](kadet.example.toml). Keys are optional,
unknown keys are rejected. Defaults: `early_stream = true`,
`chunk_samples = 1024`, `speed = 50`, `pitch = 50`, `volume = 100`,
`lang = "ru"`, `variant = "latin"`, `dict_on = true`, `abbreviations = true`,
`single_preposition = true`, `punctuation_level = 0`, `number_size = 12`,
`word_pause_ms = 10`, `comma_pause_ms = 50`, `dot_pause_ms = 100`.

| Key | Default | Range / values | Notes |
|---|---|---|---|
| `data_path` | XDG engine data | path | Voice packs under `<data_path>/<pack>/`, dictionaries under `<data_path>/dicts/`; seeded by the catalog binding. |
| `voices_dir` | from env/`data_path` | path | Voices root override. |
| `dict_path` / `dict_dir` | auto-detected | path | Optional dictionary file or directory passed as `params.dict_path`; explicit path must exist (set at most one). Empty probes bundled `dicts/` beside the binary, `<data_path>/dicts`, user dicts dirs, or `KADET_DICT_DIR`. |
| `default_voice` | `egor` (or first pack) | pack id | Unknown configured value fails init. |
| `early_stream` | `true` | bool | Documents the always-on streaming engine; keep true. |
| `chunk_samples` | `1024` | 64..65536 | PCM callback chunk size (256 low-latency). |
| `speed` | `50` | 0..100 | Native grid; effective rate `max(0.3, speed/50)`. |
| `pitch` | `50` | 0..100 | Native grid; factor `1 + (pitch-50)/250`. |
| `volume` | `100` | 0..100 | Native grid; linear factor `max(0.1, volume/100)`. |
| `rate` | unset | 0.2..4.0 | Factor override mapped to speed: `round(rate*50)`. |
| `pitch_scale` | unset | 0.5..2.0 | Factor override mapped to pitch: `round(50+(f-1)*250)`. |
| `volume_scale` | unset | 0..2.0 | Factor override mapped to volume: `round(f*100)`. |
| `lang` | `ru` | `ru`/`uk` | Default frontend language; an explicit `uk` request selects Ukrainian. |
| `variant` | `latin` | `latin`/`pseudo` | Latin reading variant. |
| `dict_on` | `true` | bool | Apply loaded dictionaries. |
| `abbreviations` | `true` | bool | Letter-name abbreviation expansion. |
| `single_preposition` | `true` | bool | Single-letter preposition handling. |
| `punctuation_level` | `0` | 0..3 | none/some/most/all. |
| `number_size` | `12` | 0..1000000 | Distinct-digit threshold (0 selects engine default 12). |
| `word_pause_ms` | `10` | 0..10000 | Word pause length. |
| `comma_pause_ms` | `50` | 0..10000 | Comma pause length. |
| `dot_pause_ms` | `100` | 0..10000 | Dot pause length. |

SSIP rate/pitch/volume map onto the configured base grid using wire factors
(rate 0.5x..2.5x, pitch 0.8x..1.2x, volume 0..2x) and the ABI factor-to-grid
formulas; wire 0 keeps the configured defaults.

## Building a native bundle

```sh
make kadet-engine-input        # resolve pinned release into build/native-inputs/kadet-amd64
make kadet-test                # cgo tests against a real pack (KADET_TEST_VOICES_DIR)
make kadet-bundle              # signed bundle in build/kadet-plugin
make kadet-bundle-arm64        # cross-compiled arm64 bundle
make kadet-smoke               # extracted-bundle + real-pack smoke (null sink)
```

`build_native.sh --engine-dir DIR --arch amd64|arm64 --out DIR` expects a
normalized engine input (`include/kadet_tts.h`, `libkadet_tts.a`, `dicts/*.txt`,
`LICENSE*`). `build_bundle.py` emits the schema-2 manifest with the
`kadet-voice-egor` data-asset contract. Voice packs are never bundled.
