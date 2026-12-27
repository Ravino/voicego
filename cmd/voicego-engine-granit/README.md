# Granit engine plugin for VoiceGo

`voicego-engine-granit` (`plugin_version` `1.0.0`) is the VoiceGo plugin for
the external Granit Russian speech engine release
[`Ravino/voicego-engine-granit`](https://github.com/Ravino/voicego-engine-granit).
The plugin is a clean-room integration wrapper only: synthesis, prosody,
timbre presets and voice-pack decoding stay in the pinned engine staticlib
(`v0.1.0`, C ABI `granit_tts_*` major 1). `voicegod` links no TTS library; it
spawns this plugin over the standard engine plugin SDK.

The plugin bundles **no voice data** in git or in plugin archives. The three
Russian Miron voice packs (`miron16ct`, `miron16`, `miron11`; `pack.ini` +
`voice.vgv`) are delivered as recommended schema-2 catalog **data assets**
pinned from the `voicepacks-v1` release of `Ravino/voicego-engine-granit` and
installed under `$XDG_DATA_HOME/voicego/engines/granit/data/<pack>/` (or a
`data_path` / `voices_dir` override). The normalized engine input adds the
pinned release header, `libgranit_tts.a`, runtime dictionaries and licenses;
upstream CLI executables and `libgranit_tts.so` from the release archive are
never staged or linked.

## Catalogue

| Voice id | Pack | Native PCM |
|---|---|---|
| `miron16ct` (default) | 16 kHz CT pack | 16000 Hz mono S16LE |
| `miron16` | 16 kHz pack | 16000 Hz mono S16LE |
| `miron11` | 11 kHz pack | 11025 Hz mono S16LE |

Language: `ru` (Russian). Gender: `male`. Sample rate is reported per voice and
stamped on every audio chunk, so the 11 kHz pack plays natively without
engine-side resampling.

If no voice packs are found under the configured voices root, the plugin still
starts with an empty catalogue; `Validate` (and `voicegod --lint` / `voicego
plugin check`) reports an actionable failure naming the directory and layout.

## Capabilities and wire mapping

- Supported: streaming PCM chunks, cancellation (stream context + `Cancel` RPC
  via the engine cancel flag), SSIP rate, pitch and volume, timbre presets
  (global and per-voice).
- Not supported (advertised false, accepted as no-ops with a one-time WARN per
  process when non-default): SSML, index marks, progress, punctuation,
  capital-letter recognition, pitch range, voice type, spelling.
- SSIP wire scale is `-100..100` with `0` = engine default:
  - `rate`: `-100 → 0.5×`, `0 → 1.0×`, `+100 → 2.5×` (symmetric linear);
  - `pitch`: `±100 → ±6 semitones` relative to the active timbre preset
    (`0` leaves the preset's coupled pitch untouched);
  - `volume`: `-100 → 0.0` (mute), `0 → 1.0`, `+100 → 2.0` linear PCM gain.
- Presets (`default_preset`, `voice_presets`) select the engine timbre presets:
  `neutral`, `warm`, `bright`, `deep`, `soft`, `open`, `young`, `older`,
  `breath`, `whisper`, `female`. SSIP `PITCH` is per-utterance pitch; timbre is
  not an SSIP wire field, so it is configured in the engine TOML.

## Backends: stub by default, native behind a tag

- **Stub (default build).** `backend_stub.go` is built with
  `//go:build !linux || !granit_real || !cgo`. It emits a deterministic
  synthetic tone with the same catalogue ids and sample rates so `go build
  ./...`, unit tests, `make gate` and the SDK conformance kit run with no
  cgo/packs. **Not speech — never use a default build for users.**
- **Native (production).** `native.go` is built with
  `//go:build linux && granit_real && cgo`. It links the engine staticlib
  (`libgranit_tts.a`) through `include/granit_tts.h`; the final binary's only
  dynamic dependencies are glibc/libm/ld-linux (`-static-libgcc` avoids a
  runtime `libgcc_s` dependency). `voicegod` links no engine library
  (`make verify-ldd`).

## Engine release inputs and build

The engine release is pinned in `plugins/upstreams.lock.json` (`kind:
"engine"`) and `plugins/build-revisions.json`. `resolve_plugin_inputs.py`
downloads/caches the pinned tarballs, verifies `.sha256`/`.manifest.json`,
extracts only `include/granit_tts.h`, `libgranit_tts.a`, `dicts/*.tsv` and
licenses, audits the staticlib (`engine_staticlib_audit.py`), and writes the
normalized input directory:

```sh
. ./.envrc
python3 scripts/resolve_plugin_inputs.py engine \
    --engine granit --arch amd64 --out build/native-inputs/granit-amd64
# or: make granit-engine-input GRANIT_INPUT_ARCH=amd64
```

Requirements for the native build: Linux, cgo/gcc, Python 3, the project Go
toolchain, and the normalized engine input (`GRANIT_ENGINE_DIR` or
`--engine-dir`). No local engine source tree is required.

```sh
# Build native plugin + signed local bundle under build/granit-plugin/:
bash cmd/voicego-engine-granit/build_native.sh \
    --engine-dir build/native-inputs/granit-amd64
# or: make granit-bundle

# arm64 cross build (normalized arm64 input + aarch64-linux-gnu-gcc):
python3 scripts/resolve_plugin_inputs.py engine \
    --engine granit --arch arm64 --out build/native-inputs/granit-arm64
GRANIT_ENGINE_DIR=build/native-inputs/granit-arm64 make granit-bundle-arm64 \
    GRANIT_OUT=build/granit-plugin-arm64
```

Outputs: `voicego-engine-granit`, `granit.example.toml`, `LICENSE.txt` (main
project), `LICENSE-ENGINE.txt` (+ `LICENSE-MIT.txt`/`LICENSE-APACHE.txt` when
present), bundled `dicts/*.tsv`, `plugin.json`, `plugin.json.sig`, and
`voicego-engine-granit-<version>-linux-<arch>.tar.gz`. Amd64 staging is at
`GRANIT_OUT`, arm64 staging at `GRANIT_OUT/arm64`; tarballs are deterministic
USTAR with sorted members.

Bundles are signed with the local Ed25519 key
`~/.config/voicego/trust/local-signing.key` (`key_id` `voicego-local-2026`,
override via `GRANIT_SIGNING_KEY`/`--signing-key` and
`GRANIT_SIGNING_KEY_ID`/`--key-id`). Create key and trust file once:

```sh
python3 scripts/plugin_bundle_sign.py keygen \
    --key ~/.config/voicego/trust/local-signing.key \
    --pub ~/.config/voicego/trust/local-trust.pub \
    --key-id voicego-local-2026
```

The signer writes `plugin.json.sig` over `voicego-plugin-manifest-v1\n` +
`plugin.json`; keep the private key mode `0600` outside the repository.

## Install and use (per-user)

1. Install the signed bundle (preferred) or a manual binary:

   ```sh
   voicego plugin install \
       --file build/granit-plugin/voicego-engine-granit-1.0.0-linux-amd64.tar.gz \
       --trust-key ~/.config/voicego/trust/local-trust.pub
   ```

   No `--allow-unsigned` and no `--no-check`: `plugin.json.sig` is verified
   against the trust key, and the install-time conformance probe is
   language-aware — for a `ru*` catalog it synthesizes Cyrillic probe phrases
   (`Проверка синтеза речи`) instead of the fixed English phrase, so the
   Russian-only engine passes normally. The arm64 bundle installs the same way
   on an arm64 host. Trust is explicit per command (or via
   `VOICEGO_PLUGIN_TRUST_KEYS`); remove the trust key and omit `--trust-key` to
   stop trusting future installs. Existing installs keep running until removed
   with `voicego plugin remove granit`.

   A manual binary install lives in a plugin search directory, e.g.
   `~/.local/share/voicego/plugins/voicego-engine-granit` (mode `0755`; binary
   and parent directory must not be group/world-writable), with the config and
   root stanza described below.

2. Install voice packs (user/private data; never shipped). The default data
   root is `$XDG_DATA_HOME/voicego/engines/granit/data` (fallback
   `~/.local/share/voicego/engines/granit/data`), with one directory per pack:

   ```sh
   install -d ~/.local/share/voicego/engines/granit/data/miron16ct
   install -m 0644 pack.ini voice.vgv \
       ~/.local/share/voicego/engines/granit/data/miron16ct/
   # repeat for miron16 / miron11 as desired
   ```

   Alternatively set `voices_dir` in `~/.config/voicego/engines/granit.toml` to
   a shared voices root (for example
   `~/.local/share/voicego/voices/granit`). Precedence: explicit `voices_dir`,
   then `GRANIT_VOICES_DIR`, then `VOICEGO_VOICES_DIR`, then `data_path`.
   Runtime dictionaries are bundled in the plugin bundle (`dicts/` beside the
   binary); optional overlays use `dict_dir` or `GRANIT_DICT_DIR`, then
   `<data_path>/dicts`, `$XDG_DATA_HOME/voicego/dicts` and
   `~/.local/share/voicego/dicts`.

3. If the bundle installer seeded the config and drop-in, they already enable
   the engine; edit `~/.config/voicego/engines/granit.toml` for `data_path` /
   `voices_dir` / `dict_dir` or presets. For a manual install, install the
   config and add the root stanza:

   ```sh
   install -D -m 0644 cmd/voicego-engine-granit/granit.example.toml \
       ~/.config/voicego/engines/granit.toml
   ```

   ```toml
   [[engines.engine]]
   name     = "granit"
   enabled  = true
   load     = "eager"
   validate = "warn"
   config   = "/home/you/.config/voicego/engines/granit.toml"
   ```

   Do not add a root `[[engines.engine]]` for `granit` when the bundle
   installer's drop-in is present; a root entry overrides the drop-in.

4. Verify: `voicegod --lint --config ~/.config/voicego/voicego.toml`, then
   `voicego say --engine granit --voice miron16ct "Привет!"` or `spd-say -o
   granit "Привет!"`.

## Configuration (`granit.example.toml`)

| Key | Meaning |
|---|---|
| `data_path` | Per-user engine data root: `<data_path>/<pack>/` for voice packs and optional `<data_path>/dicts/`. Empty resolves to `$XDG_DATA_HOME/voicego/engines/granit/data` (fallback `~/.local/share/voicego/engines/granit/data`). |
| `voices_dir` | Voice-pack root override. Empty uses `GRANIT_VOICES_DIR`, then `VOICEGO_VOICES_DIR`, then `data_path`. |
| `dict_dir` | Optional dictionary overlay dir. Empty probes `GRANIT_DICT_DIR`, bundled `dicts/` beside the plugin binary, `<data_path>/dicts`, `$XDG_DATA_HOME/voicego/dicts`, `~/.local/share/voicego/dicts`. An explicit path must exist and be a directory. |
| `default_voice` | Pack id used when a request omits the voice. Empty prefers `miron16ct`, then `miron16`, then `miron11`, then the first pack. |
| `default_preset` | Timbre preset (`neutral` default). |
| `voice_presets` | Table of pack id → preset overriding `default_preset`. |

Unknown keys, invalid presets, an unknown `default_voice` (when packs exist) or
`voice_presets` keys fail plugin start with an actionable error.

## Tests

```sh
# default stub: unit tests + SDK conformance kit + race
go test ./cmd/voicego-engine-granit/
go test -race ./cmd/voicego-engine-granit/

# native cgo tests (normalized engine input present). They skip cleanly when
# voice packs are absent; override with GRANIT_TEST_VOICES_DIR /
# GRANIT_TEST_DICT_DIR.
make granit-test GRANIT_ENGINE_DIR=build/native-inputs/granit-amd64
# or:
CGO_CFLAGS=-Ibuild/native-inputs/granit-amd64/include \
CGO_LDFLAGS="build/native-inputs/granit-amd64/libgranit_tts.a -lpthread -ldl -lm -static-libgcc" \
go test -count=1 -tags granit_real -v ./cmd/voicego-engine-granit/

# isolated test-daemon SSIP smoke (null sink, own socket/pid under tmp;
# builds plugin + stub voicegod, lists voices, speaks, exercises
# rate/pitch/volume and cancels mid-stream with STOP):
make granit-smoke GRANIT_ENGINE_DIR=build/native-inputs/granit-amd64 \
    GRANIT_TEST_VOICES_DIR=~/.local/share/voicego/voices/granit
```

The engine repository owns its own C ABI tests; the release header hash, C ABI
version and staticlib glibc floor are checked by
`scripts/engine_staticlib_audit.py` during resolution and bundle builds.

## Notes and gaps

- Voice packs are published separately from the engine release as the
  `voicepacks-v1` data assets; they are never bundled in the plugin binary or
  engine release inputs. The schema-2 catalog lists `granit-voice-miron16ct`,
  `granit-voice-miron16` and `granit-voice-miron11` as recommended assets, so
  `voicego plugin install granit` delivers the engine and all three voices.
  Custom/private packs can still be placed under `data_path`/`voices_dir`.
- Linux amd64 and arm64 cgo builds are wired. arm64 requires a normalized arm64
  engine input and an `aarch64-linux-gnu-gcc` cross compiler; binaries are
  checked by ELF inspection and conformance runs under `qemu-aarch64`.
- The engine frontend is Russian-only: Latin-only text yields no audio (no
  transliteration/spelling fallback is added here). The conformance kit selects
  a Cyrillic probe from the `ru` language catalog; native tests use Russian
  text. `voicego-plugin check` and `voicego plugin install` pass without
  `--no-check`.
