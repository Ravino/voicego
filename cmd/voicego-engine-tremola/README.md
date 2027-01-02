# voicego-engine-tremola

External **Tremola** Russian character-voice speech engine plugin for voicego
(clean-room port, ten voices). The synthesis core and voice pack live in the
upstream repository `Ravino/voicego-engine-tremola` (tag `v0.1.2`, C ABI v1);
this directory is the Go plugin wrapper shipped as `tremola` 1.0.2.

## Build modes

- **Stub (default):** `go build ./cmd/voicego-engine-tremola` — pure Go, no
  cgo, deterministic synthetic tone with the same ten voice ids and 22050 Hz
  rate for CI, `make gate` and conformance tests. Not speech.
- **Real:** `go build -tags tremola_real ./cmd/voicego-engine-tremola` — Linux
  cgo, links `libtremola_tts.a` statically (never the shared library or CLI).
  Build with `cmd/voicego-engine-tremola/build_native.sh`,
  `build_bundle.py`, or the Makefile targets (`tremola-engine-input`,
  `tremola-bundle`, `tremola-bundle-arm64`, `tremola-test`, `tremola-smoke`).

## Voice pack and data

The plugin bundles no voice data. The public catalog data asset
`tremola-voice-full` 1.0.2 (from release `voicepacks-v1`, archive SHA-256
`f7ac3411d22748f6a1ac47e3068769dd421327149bbdc2941eedb314a9bd69d3`) installs
the 15-file pack under `<data_path>/full/`:

```text
<data_path>/full/
  meta.tsv  pack.json  manifest.json  engine.json  frontend_tables.json
  voice.pcm  builtin_banks.bin  dicts/*.tsv  dicts/en_front.bin
```

Default `data_path`: `$XDG_DATA_HOME/voicego/engines/tremola/data`.
`voices_dir` overrides discovery (`TREMOLA_VOICES_DIR`, `TREMOLA_PACK_DIR`,
`TREMOLA_PACKS_DIR`, `VOICEGO_VOICES_DIR`, then `data_path`). With no pack the
plugin starts with an empty voice catalogue and `Validate` returns an
actionable failure.

## Voices and presets

Ten voice ids, all `ru`, 22050 Hz mono S16LE; aliases from `pack.json`
(including Cyrillic display names) select the same preset:

| id | display | engine path | timbre | speed |
|---|---|---|---|---|
| `diktor` (default) | Диктор | allophon | 1 | 5 |
| `petrovich` | Петрович | builtin | 2 | 5 |
| `faraon` | Фараон | builtin | 0 | 5 |
| `gremlin` | Гремлин | builtin | 3 | 4 |
| `kingkong` | КингКонг | builtin | 0 | 5 |
| `mysh` | Мышь | builtin | 9 | 5 |
| `elfy` | Эльфы | builtin | 3 | 5 |
| `titan` | Титан | builtin | 0 | 5 |
| `pyero` | Пьеро | builtin | 7 | 5 |
| `kapitan` | Капитан | builtin | 6 | 5 |

Per-request preset selection is by voice id, alias or display name; text
command blocks `{ Петрович }`, `{ Тембр N }`, `{ Скорость N }`,
`{ Настройка N }` are parsed by the engine after parameter overrides.

## Controls (config and wire mapping)

All config keys are optional; unknown keys fail at spawn. See
[`tremola.example.toml`](tremola.example.toml) for the full annotated schema.

- `data_path`, `voices_dir`, `dict_path` / `dict_dir` (optional user stress
  dictionary file or directory passed as `params.dict_path`,
  `TREMOLA_DICT_DIR` fallback), `default_voice` (`diktor`), `dict_on` (true)
- `early_stream` (true; C ABI is clause-incremental and has no switch),
  `chunk_samples` (1024, range 64..65536)
- `speed` (0..100, default 50 → continuous rate `max(0.3, speed/50)`),
  `pitch` (0..100, default 50 → tuning 1000), `volume` (0..100, default
  100), optional `rate`/`pitch_scale`/`volume_scale` factor overrides,
  `timbre` (0..9, preset default when unset), `tuning` (0..2000, default
  1000; `tuning/20` maps to the pitch grid), `engine`
  (`auto`/`allophon`/`builtin`), `lang` (`ru`)

SSIP wire map (`params.go`), wire `-100..100` with `0` = config base:

- rate: `-100` → 0.5x, `+100` → 2.5x (continuous `params.rate` clamped
  `[0.25, 4.0]`)
- pitch: `-100` → 0.8x, `+100` → 1.2x (grid `50+(factor-1)*250`, 0..100)
- volume: `-100` → 0, `+100` → 2.0x (grid `factor*100`, 0..100, 0 mutes)

SSML, index marks, progress, per-request punctuation, cap-let recognition,
pitch range, voice type and spelling are not supported (caps advertise false;
advisory knobs are accepted as no-ops with a one-time warning). The C ABI
does not expose punctuation/pause options; the engine's built-in text rules
apply.

## Capabilities

`SupportsCancel` (context + thread-safe `tremola_tts_stream_cancel`),
clause-incremental streaming, shared reentrant synthesis (per-utterance
stream handles over cached read-only engine handles), full parameter set
above. First-audio chunks arrive as soon as the first clause renders.

## Tests and smoke

- `go test ./cmd/voicego-engine-tremola` (stub + conformance kit)
- `make tremola-test` (real backend, `-tags tremola_real`, requires
  `TREMOLA_TEST_VOICES_DIR`; races covered by `make race` when inputs are
  present)
- `scripts/tremola_smoke.sh` / `make tremola-smoke` — isolated test daemon
  SSIP smoke with the null sink; never touches production voicegod or audio.

## HARD INVARIANT

`voicegod` links no TTS library. Only this plugin binary links
`libtremola_tts.a` (CGO lives only in `native.go` under `tremola_real`).
