# Newfon engine for VoiceGo

`voicego-engine-newfon` (`PluginVersion` `0.6.0`) is an out-of-tree Linux
engine plugin built only on the public `pkg/api` and `pkg/sdk` interfaces. It
links the pinned external Newfon staticlib (`libnewfon_tts.a`, C ABI v1) from
[`Ravino/voicego-engine-newfon`](https://github.com/Ravino/voicego-engine-newfon).

The catalog exposes engine `newfon`, language `ru` (`Russian`) and four
voices in core order: `newfon-male-1` (default), `newfon-female-1`,
`newfon-male-2`, `newfon-female-2`. Output is mono S16LE PCM at the
configured `sample_rate`. The engine supports SSIP rate, pitch, pitch range,
volume, spelling and cancellation, is reentrant and advertises `SHARED`
sharing mode. `supports_ssml` is false: SSML markup is stripped (not
interpreted) if a direct caller sets `Ssml` on a request.

The C ABI performs text preprocessing, segmentation, KOI8-R encoding, core
lookup, int8-to-S16 scaling, volume and any sample-rate conversion. The plugin
does not compile upstream C sources or bundle a shared library.

## Backends

- **Stub (default build).** `backend_stub.go` builds with
  `//go:build !linux || !newfon_real || !cgo`. It produces deterministic
  synthetic tone blocks and reports `Newfon_core stub (synthetic tone; not for
  production speech)` as its library version. It lets `make gate`, unit tests,
  `voicego-plugin check` and conformance run without cgo or data files. The
  stub is not speech — never ship a default build to users.
- **Native (production).** `native.go` and `engine_native.go` build with
  `//go:build linux && newfon_real && cgo`, include `include/newfon_tts.h` and
  link `libnewfon_tts.a`. `LibraryVersion` reports
  `newfon_tts_core_version()` (for example
  `Newfon_core a1ea7e1d3347e08a8d75f485a7c9235ea3998241`).

`voicegod` links no TTS library; only the plugin links the engine staticlib.

## Configuration

VoiceGo passes the engine config file to the plugin through
`[[engines.engine]].config`; the plugin reads it before handshake. The
template is [`newfon.example.toml`](newfon.example.toml). Defaults are applied
for omitted keys; unknown keys are an error.

| Key | Default | Range / values | Notes |
|---|---|---|---|
| `default_voice` | `newfon-male-1` | one of the four voice IDs | Used when the request has no voice; unknown values are rejected. |
| `sample_rate` | `10000` | 8000..96000 | Output PCM rate in Hz. |
| `rate` | `30` | 0..150 | Native duration factor; smaller is faster. |
| `pitch` | `50` | 0..100 | Neutral SSIP pitch uses this value. |
| `inflection` | `50` | 0..100 | Neutral SSIP pitch range uses this value. |
| `acceleration` | `0` | 0..7 | 0 off, 1 strongest, 7 mildest. |
| `interclause_pause` | `100` | 0..255 | Core unit. |
| `zero_count_min` | `3` | 2..100 | Leading-zero counting threshold. |
| `legacy_rate_algorithm` | `true` | bool | Core legacy rate algorithm. |
| `decimal_point` | `true` | bool | Speak decimal points. |
| `decimal_comma` | `true` | bool | Speak decimal commas. |
| `use_rulex` | `false` in code and example | bool | Enable Rulex lookup. The example leaves both path keys absent so it works without a database and allows catalog seeding; set `use_rulex = true` and point `data_path` or `rulex_dictionary` at a database to enable lookup. |
| `rulex_dictionary` | empty | path | Explicit Rulex database file; must be absolute. Required when `use_rulex = true` unless `data_path` is set; takes precedence over `data_path`. Blank values and the legacy placeholder `"/PATH/TO/rulex.db"` are treated as unset. Must be unset when the catalog-managed `newfon_data` asset is bound. |
| `data_path` | empty | path | Catalog-managed data directory. When `use_rulex = true` and `rulex_dictionary` is unset, the engine opens `<data_path>/rulex/rulex.db` and looks for `<data_path>/rulex/locale/` beside it. The schema-2 catalog binding seeds this to `$XDG_DATA_HOME/voicego/engines/newfon/data` and installs the data asset under `rulex/`; the example omits the key so this seed applies. |

The pre-release keys `interpolation_multiplier` and `interpolation_algorithm`
were removed; setting either fails config parsing with `<name> was removed;
set sample_rate to the desired output rate`. Unknown keys fail with `unknown
Newfon setting <key>`. Out-of-range numbers fail with `<name> must be between
<lower> and <upper>`, and an unknown `default_voice` is rejected.

Three optional tables override defaults or add rules and are passed to the C
ABI setters:

- `[characters]` — maps one lowercase character to replacement text.
- `[single_characters]` — maps one lowercase character to its spoken name;
  keys must be exactly one lowercase rune.
- `[dictionary]` — maps one lowercase Russian word to a custom pronunciation;
  mark stress with `+` after the stressed vowel (a combining acute accent is
  normalized to `+` at config load). Custom pronunciations take precedence over
  Rulex.

Whitespace-only text produces no PCM. Spelling uses the request's spelling
flag or `UTTERANCE_KIND_CHAR`. Cancellation calls
`newfon_tts_stream_cancel` on the active stream; duplicate active request IDs
return `AlreadyExists`, and `Shutdown` is idempotent and bounded.

## Data asset

The optional catalog data asset `newfon-rulex-data` 0.5.0 supplies
`rulex/rulex.db` and `rulex/locale/ru_RU.KOI8-R/` under `data_path`. The
plugin keeps `use_rulex = false` by default; when enabled without a usable
database/locale it logs one warning (`voicego-engine-newfon: Rulex disabled:
...`) to stderr and synthesis continues without Rulex.

## Building a native bundle

The normalized engine input contains `include/newfon_tts.h`,
`libnewfon_tts.a`, top-level license files and `licenses/*.txt`; shared
libraries, CLI tools and upstream build trees from the release archive are
never staged.

```sh
make newfon-engine-input       # resolve pinned release into build/native-inputs/newfon-amd64
make newfon-test               # cgo tests against a real Rulex DB (NEWFON_TEST_RULEX_DB)
make newfon-bundle             # signed bundle in build/newfon-plugin
make newfon-bundle-arm64       # cross-compiled arm64 bundle
make newfon-smoke              # extracted-bundle + real-data smoke (null sink)
```

`build_native.sh --engine-dir DIR --arch amd64|arm64 --out DIR` builds the
plugin with `-tags newfon_real` and writes the schema-2 manifest via
`build_bundle.py`. The build preserves the upstream MIT/LGPL-2.1/GPL-2.0 and
other notices in the bundle and manifest. Voice data and locale data are
never bundled; they remain the separate `newfon-rulex-data` catalog asset.
