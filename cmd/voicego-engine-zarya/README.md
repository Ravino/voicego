# Zarya engine plugin for VoiceGo

`voicego-engine-zarya` (`plugin_version` `1.0.0`) is the VoiceGo plugin for
the external Zarya Russian speech engine release
[`Ravino/voicego-engine-zarya`](https://github.com/Ravino/voicego-engine-zarya).
The plugin is a clean-room integration wrapper only: synthesis, G2P, unit
selection, PSOLA prosody, bounded persona/timbre DSP and voice-pack decoding
stay in the pinned engine staticlib (`v0.2.0`, C ABI `zarya_tts_*` major 1).
`voicegod` links no TTS library; it spawns this plugin over the standard
engine plugin SDK.

The plugin bundles **no voice data** in git or in plugin archives. The Russian
Sonya voice pack (`meta.tsv` + `unitdb.dat` + `samples.pcm`) is delivered as a
recommended schema-2 catalog **data asset** pinned from the `voicepacks-v1`
release of `Ravino/voicego-engine-zarya` and installed under
`$XDG_DATA_HOME/voicego/engines/zarya/data/sonya/` (or a `data_path` /
`voices_dir` override). The normalized engine input adds the pinned release
header, `libzarya_tts.a`, runtime dictionaries and licenses; upstream CLI
executables and `libzarya_tts.so` from the release archive are never staged or
linked.

## Catalogue

| Voice id | Pack | Native PCM |
|---|---|---|
| `sonya` (default) | Sonya pack | 22050 Hz mono S16LE |

Language: `ru` (Russian). Gender: `female`. Sample rate is reported per pack
from its `meta.tsv` and stamped on every audio chunk.

If no voice packs are found under the configured voices root, the plugin still
starts with an empty catalogue; `Validate` (and `voicegod --lint` / `voicego
plugin check`) reports an actionable failure naming the directory and layout.

## Capabilities and wire mapping

- Supported: streaming PCM chunks, cancellation (stream context + `Cancel` RPC
  via `zarya_tts_stream_cancel`), SSIP rate, pitch and volume, config-level
  tone (global and per-voice), timbre presets/personas (12 canonical built-ins
  plus aliases), optional style overrides (pitch semitones, formant scale,
  EQ shelves/presence, breath noise, pause scale), and dictionary overlays
  (file or directory).
- Not supported (advertised false, accepted as no-ops with a one-time WARN per
  process when non-default): SSML, index marks, progress, punctuation,
  capital-letter recognition, pitch range, voice type, spelling. SSIP has no
  timbre-preset/style field, so presets and style overrides are configured in
  the plugin TOML (or passed through the C ABI by tests/tools).
- SSIP wire scale is `-100..100` with `0` = engine default:
  - `rate`: `-100 → 0.5×`, `0 → 1.0×`, `+100 → 2.5×` (symmetric linear);
  - `pitch`: `±100 → ±6 semitones` (`0.707×..1.414×` F0, `1.0` at 0);
  - `volume`: `-100 → 0.0` (mute), `0 → 1.0`, `+100 → 2.0` linear PCM gain.
- Built-in timbre presets: `neutral`, `warm`, `bright`, `soft`, `young`,
  `deep`, `radio`, `resonant`, `whisper`, `velvet`, `warmbreath`, `softlow`;
  engine aliases (`none`/`default`, `youthful`, `smooth`, `warm+breath`,
  `soft+low`, etc.) are normalized at config load. Packs may add or override
  personas in an optional `presets.toml` (validated by the engine on pack open;
  the native C ABI tests exercise a pack-defined persona).
- `tone` (config) is the engine spectral tilt in `[-1.0, 1.0]` (0.0 neutral);
  `[voice_tones]` overrides it per pack id.

## Backends: stub by default, native behind a tag

- **Stub (default build).** `backend_stub.go` is built with
  `//go:build !linux || !zarya_real || !cgo`. It emits a deterministic
  synthetic tone with the same catalogue id and sample rate so `go build
  ./...`, unit tests, `make gate` and the SDK conformance kit run with no
  cgo/packs. **Not speech — never use a default build for users.**
- **Native (production).** `native.go` is built with
  `//go:build linux && zarya_real && cgo`. It links the engine staticlib
  (`libzarya_tts.a`) through `include/zarya_tts.h`; the final binary's only
  dynamic dependencies are glibc/libm/ld-linux (`-static-libgcc` avoids a
  runtime `libgcc_s` dependency). Pack engine handles are opened once per
  voice directory and shared read-only across streams; each synthesis owns an
  independent stream. `voicegod` links no engine library (`make verify-ldd`).

## Engine release inputs and build

The engine release is pinned in `plugins/upstreams.lock.json` (`kind:
"engine"`) and `plugins/build-revisions.json`. `resolve_plugin_inputs.py`
downloads/caches the pinned tarballs, verifies `.sha256`/`.manifest.json`,
extracts only `include/zarya_tts.h`, `libzarya_tts.a`, `dicts/*.tsv` and
licenses, audits the staticlib (`engine_staticlib_audit.py`), and writes the
normalized input directory:

```sh
. ./.envrc
python3 scripts/resolve_plugin_inputs.py engine \
    --engine zarya --arch amd64 --out build/native-inputs/zarya-amd64
# or: make zarya-engine-input ZARYA_INPUT_ARCH=amd64
```

Requirements for the native build: Linux, cgo/gcc, Python 3, the project Go
toolchain, and the normalized engine input (`ZARYA_ENGINE_DIR` or
`--engine-dir`). No local engine source tree is required.

```sh
# Build native plugin + signed local bundle under build/zarya-plugin/:
bash cmd/voicego-engine-zarya/build_native.sh \
    --engine-dir build/native-inputs/zarya-amd64
# or: make zarya-bundle

# arm64 cross build (normalized arm64 input + aarch64-linux-gnu-gcc):
python3 scripts/resolve_plugin_inputs.py engine \
    --engine zarya --arch arm64 --out build/native-inputs/zarya-arm64
ZARYA_ENGINE_DIR=build/native-inputs/zarya-arm64 make zarya-bundle-arm64 \
    ZARYA_OUT=build/zarya-plugin-arm64
```

Outputs: `voicego-engine-zarya`, `zarya.example.toml`, `LICENSE.txt` (main
project), `LICENSE-ENGINE.txt` (+ `LICENSE-MIT.txt`/`LICENSE-APACHE.txt` when
present), bundled `dicts/*.tsv`, `plugin.json`, `plugin.json.sig`, and
`voicego-engine-zarya-<version>-linux-<arch>.tar.gz`. Amd64 staging is at
`ZARYA_OUT`, arm64 staging at `ZARYA_OUT/arm64`; tarballs are deterministic
USTAR with sorted members.

Bundles are signed with the local Ed25519 key
`~/.config/voicego/trust/local-signing.key` (`key_id` `voicego-local-2026`,
override via `ZARYA_SIGNING_KEY`/`--signing-key` and
`ZARYA_SIGNING_KEY_ID`/`--key-id`).

## Install and use (per-user)

1. Install the signed bundle (preferred) or a manual binary:

   ```sh
   voicego plugin install \
       --file build/zarya-plugin/voicego-engine-zarya-1.0.0-linux-amd64.tar.gz \
       --trust-key ~/.config/voicego/trust/local-trust.pub
   ```

   No `--allow-unsigned` and no `--no-check`: `plugin.json.sig` is verified
   against the trust key, and the install-time conformance probe is
   language-aware — for a `ru*` catalog it synthesizes Cyrillic probe phrases
   so the Russian-only engine passes normally.

2. Install the voice pack (user/private data; never shipped). The default data
   root is `$XDG_DATA_HOME/voicego/engines/zarya/data` (fallback
   `~/.local/share/voicego/engines/zarya/data`), with one directory per pack:

   ```sh
   install -d ~/.local/share/voicego/engines/zarya/data/sonya
   install -m 0644 meta.tsv unitdb.dat samples.pcm \
       ~/.local/share/voicego/engines/zarya/data/sonya/
   ```

   Alternatively set `voices_dir` in `~/.config/voicego/engines/zarya.toml` to
   a shared voices root (for example
   `~/.local/share/voicego/voices/zarya`). Precedence: explicit `voices_dir`,
   then `ZARYA_VOICES_DIR`, then `ZARYA_VOICE_DIR`, then
   `VOICEGO_VOICES_DIR`, then `data_path`. Runtime dictionaries are bundled in
   the plugin bundle (`dicts/` beside the binary); optional overlays use
   `dict_path` (or `dict_dir` alias), or leave `ZARYA_DICT_DIR` set for the
   engine itself.

3. Verify: `voicegod --lint --config ~/.config/voicego/voicego.toml`, then
   `voicego say --engine zarya --voice sonya "Привет!"` or `spd-say -o
   zarya "Привет!"`.

## Configuration (`zarya.example.toml`)

| Key | Meaning |
|---|---|
| `data_path` | Per-user engine data root: `<data_path>/<pack>/` for voice packs and optional `<data_path>/dicts/`. Empty resolves to `$XDG_DATA_HOME/voicego/engines/zarya/data` (fallback `~/.local/share/voicego/engines/zarya/data`). |
| `voices_dir` | Voice-pack root override. Empty uses `ZARYA_VOICES_DIR`, then `ZARYA_VOICE_DIR`, then `VOICEGO_VOICES_DIR`, then `data_path`. |
| `dict_path` / `dict_dir` | Optional dictionary overlay file or directory passed as `params.dict_path`. Empty probes bundled `dicts/` beside the binary, `<data_path>/dicts`, `$XDG_DATA_HOME/voicego/dicts`, `~/.local/share/voicego/dicts` unless `ZARYA_DICT_DIR` is set. Set at most one alias. |
| `default_voice` | Pack id used when a request omits the voice. Empty prefers `sonya`, then the first pack. |
| `default_preset` | Timbre preset/persona for voices without a `voice_presets` entry (default `neutral`; canonical names and engine aliases accepted). |
| `voice_presets` | Table of pack id → timbre preset/persona, overriding `default_preset`. Unknown keys fail plugin start. |
| `tone` | Engine spectral tilt in `[-1.0, 1.0]` (default 0.0). |
| `voice_tones` | Table of pack id → tone overriding `tone`. |
| `pitch_semitones` | Optional pitch-offset override in `[-5, 7]` semitones; forces the engine `PITCH_SEMITONES_SET` flag. |
| `formant_scale` | Optional formant-envelope override in `[0.90, 1.10]`; forces `FORMANT_SET`. |
| `eq_low_db` / `eq_presence_db` / `eq_high_db` | Optional EQ overrides in `[-3, 3]` / `[-2.5, 2.5]` / `[-3, 3]` dB; force the matching `*_SET` flags. |
| `breath_db` | Optional breath-noise override: `0` disables or `[-30, -12]` dB; forces `BREATH_SET`. |
| `pause_scale` | Optional pause multiplier in `[0.5, 1.5]`; forces `PAUSE_SET`. |
| `chunk_samples` | PCM callback chunk size (default 512; valid `[64, 8192]`). |

Unknown keys, invalid tone/preset/style/chunk values, an unknown `default_voice`
(when packs exist), or unknown `voice_tones`/`voice_presets` keys fail plugin
start with an actionable error. An explicit style value (including neutral)
overrides the named preset because the plugin sets the matching C ABI
`ZARYA_TTS_PARAM_*_SET` bit.

## Tests

```sh
# default stub: unit tests + SDK conformance kit + race
go test ./cmd/voicego-engine-zarya/
go test -race ./cmd/voicego-engine-zarya/

# native cgo tests (normalized engine input present). They skip cleanly when
# voice packs are absent; override with ZARYA_TEST_VOICES_DIR /
# ZARYA_TEST_DICT_DIR.
make zarya-test ZARYA_ENGINE_DIR=build/native-inputs/zarya-amd64 \
    ZARYA_TEST_VOICES_DIR=~/.local/share/voicego/engines/zarya/data
# or:
CGO_CFLAGS=-Ibuild/native-inputs/zarya-amd64/include \
CGO_LDFLAGS="build/native-inputs/zarya-amd64/libzarya_tts.a -lpthread -ldl -lm -static-libgcc" \
go test -count=1 -tags zarya_real -v ./cmd/voicego-engine-zarya/

# isolated test-daemon SSIP smoke (null sink, own socket/pid under tmp;
# builds plugin + stub voicegod, lists voices, speaks, exercises
# rate/pitch/volume and cancels mid-stream with STOP):
make zarya-smoke ZARYA_ENGINE_DIR=build/native-inputs/zarya-amd64 \
    ZARYA_TEST_VOICES_DIR=~/.local/share/voicego/engines/zarya/data
```

The engine repository owns its own C ABI tests; the release header hash, C ABI
version and staticlib glibc floor are checked by
`scripts/engine_staticlib_audit.py` during resolution and bundle builds.

## Notes and gaps

- Voice packs are published separately from the engine release as the
  `voicepacks-v1` data assets; they are never bundled in the plugin binary or
  engine release inputs. The schema-2 catalog lists `zarya-voice-sonya` as a
  recommended asset, so `voicego plugin install zarya` delivers the engine and
  the Sonya voice pack. Custom/private packs can still be placed under
  `data_path`/`voices_dir`.
- Timbre presets/personas and style overrides are config-level engine controls
  (SSIP carries only rate/pitch/volume and language/voice, and the wire has no
  preset/style field). Pack-defined `presets.toml` persona names are validated
  and resolved by the engine when a pack is opened; the plugin's configuration
  validation covers the 12 canonical built-ins and their aliases.
- The `params.jobs` parallel hint is accepted by the ABI but the streaming
  `zarya_tts_stream_synthesize` path ignores it (it is only used by the
  sentence-parallel buffered entry point); this plugin keeps the streaming path
  and does not expose `jobs`.
- Linux amd64 and arm64 cgo builds are wired. arm64 requires a normalized arm64
  engine input and an `aarch64-linux-gnu-gcc` cross compiler.
- The engine frontend is Russian-only. The conformance kit selects a Cyrillic
  probe from the `ru` language catalog; native tests use Russian text.
