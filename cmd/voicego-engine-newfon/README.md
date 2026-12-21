# Newfon engine for VoiceGo

`voicego-engine-newfon` is an opt-in Linux engine using the public VoiceGo SDK, the [Newfon C core](https://github.com/nikkov199525/Newfon_core/tree/a1ea7e1d3347e08a8d75f485a7c9235ea3998241) and the [Rulex pronunciation dictionary](https://github.com/poretsky/rulex/tree/3569d696088082da15f4c184da03041f83733fbb). Its `ru` catalog exposes `newfon-male-1`, `newfon-female-1`, `newfon-male-2`, and `newfon-female-2`.

The engine prepares Russian text with the original Newfon character and letter-name defaults, optional custom pronunciation overrides and Rulex. It converts the result to KOI8-R and streams mono S16LE PCM at the configured sample rate and interpolation factor. It supports SSIP rate, pitch, pitch range, volume, spelling and cancellation. SSML mode extracts text. Language-specific NVDA frontends beyond Russian, SSML marks and SSML prosody are outside this plugin.

## Build and test

Use the Go toolchain from `go.mod`, Git, Python 3, a Linux C compiler, an archiver and the `ru_RU.KOI8-R` locale. On Debian, generate the locale with `localedef -i ru_RU -f KOI8-R ru_RU.KOI8-R` if needed. From the VoiceGo checkout:

```sh
git clone https://github.com/nikkov199525/newfon.git ../newfon
git -C ../newfon checkout --detach d3e37c282ae8ce87e7008db9d74a4a252faa19a3
git -C ../newfon submodule update --init Newfon_core external/rulex external/lmdb
python3 cmd/voicego-engine-newfon/build.py --newfon ../newfon --out ../newfon-bin
go run ./cmd/voicego-plugin check ../newfon-bin/voicego-engine-newfon
```

The build helper compiles the pinned C core, Rulex and LMDB sources, generates `rulex.db` from the datasets used by the Newfon NVDA add-on and runs the tests with this database. The suite measures real PCM, checks Rulex stress and tests cancellation and SDK conformance. The Linux executable searches for `librulexdb-newfon.so.2` beside itself. The bundle includes both binaries, the dictionary and license files. The `newfon` build tag makes the native dependencies opt-in.

## Register the engine

Run `sudo bash cmd/voicego-engine-newfon/install-linux.sh --user USER` to clone the pinned Newfon source, build the bundle, verify it and register it with the installed VoiceGo and Gorca. Use `--build-only` for an installation-free build.

Place `voicego-engine-newfon` and `librulexdb-newfon.so.2` under `/usr/local/libexec/voicego`. Install `rulex.db` under `/usr/local/share/voicego/newfon` and copy [`newfon.example.toml`](newfon.example.toml) to `/etc/voicego/engines/newfon.toml`. Register it in `voicego.toml`:

```toml
[[engines.engine]]
name = "newfon"
enabled = true
load = "eager"
validate = "strict"
config = "/etc/voicego/engines/newfon.toml"
```

The plugin reads this file before handshake. Its settings cover the default voice, speech rate, pitch, inflection, acceleration, interclause pause, decimal separators, leading zero counting, legacy rate algorithm, sample rate, interpolation, character tables, custom pronunciations and Rulex. Pronunciations in `[dictionary]` override Rulex. A stress mark `+` after the vowel, or a combining acute accent, takes precedence over automatic lookup. Set `use_rulex = false` to disable the database without removing it.

Run `voicegod -lint -config /etc/voicego/voicego.toml` and restart the user service after changing plugin settings. Select `newfon` and `newfon-male-1` in your SSIP client. In Gorca, set `[speech].output_module` to `newfon` and `[speech].voice` to the chosen Newfon voice ID.
