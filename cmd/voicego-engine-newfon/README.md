# Newfon engine for VoiceGo

`voicego-engine-newfon` (`PluginVersion` `0.5.0`) is an optional, out-of-tree
Linux engine built only on the public `pkg/api` and `pkg/sdk` interfaces. It
wraps the [Newfon C core](https://github.com/nikkov199525/Newfon_core/tree/a1ea7e1d3347e08a8d75f485a7c9235ea3998241)
and the [Rulex pronunciation dictionary](https://github.com/poretsky/rulex/tree/3569d696088082da15f4c184da03041f83733fbb)
for Russian speech.

The catalog exposes engine `newfon`, language `ru` (`Russian`) and four
voices in core order: `newfon-male-1` (default), `newfon-female-1`,
`newfon-male-2`, `newfon-female-2`. Output is mono S16LE PCM at the
configured `sample_rate`. The engine supports SSIP rate, pitch, pitch range,
volume, spelling and cancellation, is reentrant and advertises `SHARED`
sharing mode. `supports_ssml` is false: SSML markup is stripped (not
interpreted) if a direct caller sets `Ssml` on a request; SSML marks and
prosody, and non-Russian NVDA frontends, are out of scope.

v2.5.0 is **source-only** for Newfon: release tarballs, `.deb` and Arch
packages do not contain Newfon binaries, the Rulex library, `rulex.db`, or a
locale. Build a bundle locally or in CI as described below.

## Two backends: stub by default, native behind tags

The plugin has two backend implementations selected at compile time:

- **Stub (default build).** `backend_stub.go` is built with
  `//go:build !linux || !newfon || !cgo`. It produces deterministic synthetic
  200-sample (20 ms) blocks (100 input samples per byte of text, a per-voice
  tone) and reports `Newfon_core stub (synthetic tone; not for production speech)`
  as its library version. It lets `go build ./...`, unit tests,
  `voicego-plugin check` and `make gate` exercise the plugin with no native
  libraries, source tree, locale or Rulex database. **The stub is not
  speech — never use a default build for real users.**
- **Native (production).** `native.go` and `rulex.go` are built with
  `//go:build linux && newfon && cgo`. They link the pinned Newfon core, the
  pinned Rulex library, LMDB and the locally generated locale via `cgo`; the
  library version reports
  `Newfon_core a1ea7e1d3347e08a8d75f485a7c9235ea3998241`. Native builds
  require Linux, cgo and the C sources staged by `build.py`.

The shared untagged files (`main.go`, `config.go`, `engine.go`, `backend.go`,
`text.go`, `resample.go`, `stream.go`) compile in both builds.

## Sample rate and resampling

The Newfon core always synthesizes at a fixed 10 kHz mono and delivers
int8 samples in 200-sample (20 ms) callbacks. The plugin converts them to
S16LE and emits PCM at `sample_rate`, configurable from **8000 to 96000 Hz**
(default **10000**):

- At `sample_rate = 10000` the resampler is an exact passthrough (no
  filtering; flush is a no-op) and `flush` emits exactly the core's samples.
- At any other rate a pure-Go streaming windowed-sinc resampler runs:
  96 taps, Kaiser window with β = 8.6, 512 polyphase phases, cutoff
  `0.45 * min(in, out) / in`, output in chunks of at most 2048 frames.
  Filter tables are cached per `(in, out)` rate pair and warmed when the
  engine is created (about 1.2–1.8 ms before the first synthesis). Output
  is emitted as soon as 48 input samples of lookahead are available; at
  natural end the final partial phase is flushed to the rounded duration
  count (no flush on cancel/error).
- Every voice in the catalog reports the configured `sample_rate`.
- Resampling is local to the plugin and adds no cgo dependency. If the
  output sink opens the device at a different rate, the sink may resample
  again; select a sink rate that matches `sample_rate` when possible to avoid
  a second conversion.
- Wire volume is applied linearly during int8 → S16 conversion before
  resampling.

See the resampler measurements in
[`docs/reports/2026-12-21-perf-newfon-resampler.md`](../../docs/reports/2026-12-21-perf-newfon-resampler.md)
(passband ripple 0.000 dB, SNR ≥ 90.5 dB, downsampling alias ≤ −94.0 dB,
upsampling image ≤ −99.7 dB, about 0.5% of one core at 48 kHz and 1.0% at
96 kHz in the synthetic PCM stream benchmark). Native end-to-end first-chunk
latency has not been measured.

## Configuration

VoiceGo passes the engine config file to the plugin through
`[[engines.engine]].config`; the plugin reads it before handshake. The
template is [`newfon.example.toml`](newfon.example.toml). Defaults are
applied for omitted keys; unknown keys are an error.

| Key | Default | Range / values | Notes |
|---|---|---|---|
| `default_voice` | `newfon-male-1` | one of the four voice IDs | Used when the request has no voice; unknown values are rejected. |
| `sample_rate` | `10000` | 8000..96000 | Output PCM rate in Hz; see above. |
| `rate` | `30` | 0..150 | Native duration factor; smaller is faster. The engine negates it for the core's `speech_rate` and maps wire rate relative to this default. |
| `pitch` | `50` | 0..100 | Neutral SSIP pitch uses this value. |
| `inflection` | `50` | 0..100 | Neutral SSIP pitch range uses this value. |
| `acceleration` | `0` | 0..7 | 0 off, 1 strongest, 7 mildest. |
| `interclause_pause` | `100` | 0..255 | Core unit. |
| `zero_count_min` | `3` | 2..100 | Leading-zero counting threshold. |
| `legacy_rate_algorithm` | `true` | bool | Core legacy rate algorithm. |
| `decimal_point` | `true` | bool | Speak decimal points. |
| `decimal_comma` | `true` | bool | Speak decimal commas. |
| `use_rulex` | `false` in code and example | bool | Enable Rulex lookup. The example sets `use_rulex = false` and omits both path keys so it works as-is without a database and allows catalog seeding; set `use_rulex = true` and point `data_path` or `rulex_dictionary` at a database to enable lookup. |
| `rulex_dictionary` | empty | path | Explicit Rulex database file; must be an absolute path. Required when `use_rulex = true` unless `data_path` is set; takes precedence over `data_path`. Blank values and the legacy placeholder `"/PATH/TO/rulex.db"` are treated as unset. Must be unset when the catalog-managed `newfon_data` asset is bound. |
| `data_path` | empty | path | Catalog-managed data directory. When `use_rulex = true` and `rulex_dictionary` is unset, the engine opens `<data_path>/rulex/rulex.db` and looks for `<data_path>/rulex/locale/` beside it. The schema-2 catalog binding seeds this to `$XDG_DATA_HOME/voicego/engines/newfon/data` and installs the data asset under `rulex/`; the example template omits the key so this seed applies. |

The pre-release keys `interpolation_multiplier` and `interpolation_algorithm`
were removed; setting either fails config parsing with
`<name> was removed; set sample_rate to the desired output rate`. Unknown
keys fail with `unknown Newfon setting <key>`. Out-of-range numbers fail with
`<name> must be between <lower> and <upper>`, and an unknown
`default_voice` is rejected.

Three optional tables override the supplied defaults or add rules:

- `[characters]` — maps one lowercase character to replacement text (for
  example Latin or historic Cyrillic letters to Russian replacements).
- `[single_characters]` — maps one lowercase character to its spoken name.
  Keys must be exactly one lowercase rune.
- `[dictionary]` — maps one lowercase Russian word to a custom pronunciation.
  Keys must be one lowercase Russian word. Mark stress with `+` after the
  stressed vowel; a combining acute accent is normalized to `+` at config
  load. Custom pronunciations take precedence over Rulex.

For pronunciation precedence: an explicit stress mark in the input text wins
over both `[dictionary]` and Rulex; `[dictionary]` wins over Rulex. Set
`use_rulex = false` to disable database lookup without removing the file.
Whitespace-only text produces no PCM. Spelling uses the request's spelling
flag / `UTTERANCE_KIND_CHAR`. Cancellation cancels active synthesis;
duplicate active request IDs return `AlreadyExists`, and `Shutdown` is
idempotent. Its first call cancels active work and starts one background
cleanup that waits for in-flight synthesis to drain and then closes the
backend with a bounded timeout; each caller waits only within its own context,
so an expired deadline returns an error while cleanup continues and later
calls observe the stored result.

## Building a native bundle

Prerequisites: Go matching `go.mod` (1.26.0, toolchain go1.26.12), Git,
Python 3, a Linux C compiler and archiver (`gcc`, `ar`/binutils); for
`--with-data`, also `localedef` with the `ru_RU`/KOI8-R sources (Debian:
package `locales`). The
`newfon-native` CI job also installs `shellcheck` (and the matching `libc6`/
`libc-bin`), generates and verifies the system `ru_RU.KOI8-R` locale without
`LOCPATH`, and runs `scripts/newfon_ci.sh`. That script verifies the system
locale without `LOCPATH`, selects a unique private-use probe locale name that
cannot resolve without `LOCPATH`, and checks isolated loading; if the platform
ignores `LOCPATH`, it prints a clear SKIP and validates the bundled locale tree
against a freshly generated `localedef` reference (using the verified system
locale as fallback).

From the VoiceGo checkout, either point `build.py` at a local pinned source
tree or let it clone the pinned upstream revisions (network required):

```sh
python3 cmd/voicego-engine-newfon/build.py --out ../newfon-bundle
# or, with an existing pinned checkout and initialized submodules:
python3 cmd/voicego-engine-newfon/build.py --newfon ../newfon --out ../newfon-bundle
```

`build.py` stages **tracked** git trees only, verifies these pinned revisions
(each required to be a 40-hex lowercase git object ID), applies
[`patches/rulex-bounds.patch`](patches/rulex-bounds.patch) to the staged Rulex
tree (it is not upstreamed), builds the Newfon core and Rulex shared library,
and runs the native tests. The default bundle is **binary-only**: it contains
no `rulex.db` and no `locale/`. The schema-2 catalog data asset is built
separately with `scripts/build_newfon_data_asset.py` (`newfon-rulex-data`
0.5.0, recipe `newfon-rulex-data-build-v1`, install path `rulex`); pass
`--with-data` to generate `lexholder-ru`, `rulex.db` and a bundled
`locale/ru_RU.KOI8-R` tree for manual/legacy local installs. The bundled
`newfon.example.toml` is read from the working tree
(`cmd/voicego-engine-newfon/newfon.example.toml`), so the packaged template
always matches the checked-out source; it must be a non-empty regular file.
`--out` is required and must be absent or empty;
the bundle is published atomically only after validation, and the script
prints `<out>/voicego-engine-newfon` on success.

`build.py` flags:

| Flag | Meaning |
|---|---|
| `--newfon PATH` | Local pinned Newfon checkout with initialized submodules; if omitted, clones the pinned upstream revisions into the work directory. |
| `--out DIR` | Bundle output directory (required, absent or empty, populated atomically). |
| `--work-dir DIR` | Persistent scratch directory (default: temporary directory under `build/`). |
| `--race` | Run the native Go tests with the race detector. |
| `--asan` | Run the Rulex C ASan/UBSan harness (`rulex_ctest.sh`) against the staged patched sources. |
| `--with-data` | Include `rulex.db`, `locale/` and (with `--keep-tools`) `lexholder-ru` for manual/legacy installs. Required for `--locale DIR`, `--require-locale` and `--keep-tools`. |
| `--locale auto\|none\|DIR` | With `--with-data`: bundled `ru_RU.KOI8-R` locale: `auto` (default) tries `localedef --no-archive -i ru_RU -f KOI8-R`, `none` omits it, `DIR` copies an existing locale tree. |
| `--require-locale` | With `--with-data`: fail unless `ru_RU.KOI8-R` is bundled or available system-wide. |
| `--skip-tests` | Skip native Go tests and the ASan harness. |
| `--keep-tools` | With `--with-data`: keep `lexholder-ru` in the bundle. |

Pinned revisions and an internal schema-1 `manifest.json` (files with SHA-256
and mode, engine/plugin version, upstream pins, build tags, C compiler, Go
version, build flags/epoch, patches, and, only with `--with-data`, Rulex
database and locale details) are recorded in the bundle; the catalog builder
derives the schema-2 catalog metadata from it. Bundle validation rejects
symlinks, group/world-writable files, missing or mismatched hashes/modes,
unlisted files and missing licenses, and cross-checks manifest metadata
against the configured pins and bundle files. The native binary must resolve
`lib/librulexdb-newfon.so.2` inside the bundle via RPATH/RUNPATH
`$ORIGIN/lib:$ORIGIN` (the library has RUNPATH `$ORIGIN`), may link only
`librulexdb-newfon.so.2` plus libc/libm/libpthread/libdl/librt/libgcc_s, and
must not link TTS libraries; optional `lexholder-ru`, when bundled, is checked
with the same `$ORIGIN/lib:$ORIGIN` and allow-list rules.

The default bundle contains `voicego-engine-newfon` (0755),
`lib/librulexdb-newfon.so.2` (0644), `newfon.example.toml`, license files
(`Newfon_core-LICENSE.txt`, `Rulex-library-LICENSE.txt`,
`Rulex-tools-LICENSE.txt`, `LMDB-LICENSE.txt`), and `manifest.json` (schema 1,
0644). With `--with-data` it additionally contains `rulex.db`,
`locale/ru_RU.KOI8-R` and optionally `lexholder-ru`. Root-layout library
compatibility was dropped in 0.5.0.

Convenience Make targets exist but are **not** part of `make gate` or the
default build:

```sh
make newfon-bundle          # NEWFON_OUT=… NEWFON_SRC=… NEWFON_FLAGS=--race
make newfon-test            # race tests + bundle into NEWFON_TEST_OUT
make newfon-install-test    # installer contract test (install_contract_test.sh)
make newfon-ci              # runs scripts/newfon_ci.sh
```

`NEWFON_OUT` defaults to `build/newfon-bundle` and `NEWFON_TEST_OUT` to
`build/newfon-test-bundle`; both must be absent or empty before the build.
The optional GitHub job `newfon-native` runs `scripts/newfon_ci.sh`
(shellcheck, isolated locale preflight, `build.py` unit tests, installer
contract test, native bundle with race tests and bundled locale, Rulex C
harness, bundle/manifest/locale and linkage checks, bundled and negative
`voicego-plugin check`, `voicegod` dependency/linkage invariants and an
end-to-end scratch-HOME install).

## Plugin contract check

The plugin passes the standard black-box contract check. The default stub
needs no native libraries or config:

```sh
go build -o /tmp/voicego-engine-newfon ./cmd/voicego-engine-newfon
go run ./cmd/voicego-plugin check /tmp/voicego-engine-newfon
```

For a native bundle, point it at the bundled binary and generated config
and run it locally (not in this repo's test harness) if you need to verify a
specific installation:

```sh
go run ./cmd/voicego-plugin check \
  "$XDG_DATA_HOME/voicego/plugins/voicego-engine-newfon" \
  --config "${XDG_CONFIG_HOME:-$HOME/.config}/voicego/engines/newfon.toml"
```

`scripts/plugin_contract_check.sh` includes a stub-plugin check step without
native libraries or engine config.

## Installing for the current user

[`install-linux.sh`](install-linux.sh) is a per-user installer. It refuses
root, uses XDG paths only, makes no network requests in `--bundle` mode, and
never starts, stops or reloads services or plays audio. `HOME` and XDG
directory overrides are normalized: a non-absolute, root or `..`-containing
`HOME` is rejected, and an invalid XDG override warns and falls back to the
`$HOME` default.

```sh
# build from source and install
bash cmd/voicego-engine-newfon/install-linux.sh
# install a prebuilt, manifest-validated bundle
bash cmd/voicego-engine-newfon/install-linux.sh --bundle ../newfon-data-bundle
# preview only: writes nothing, runs no build/validation binaries
bash cmd/voicego-engine-newfon/install-linux.sh --dry-run
# build a bundle without installing
bash cmd/voicego-engine-newfon/install-linux.sh --build-only --out ../newfon-bundle
```

Options: `--bundle DIR`, `--voicego-repo DIR`, `--newfon-source DIR`,
`--build-only`, `--out DIR`, `--work-dir DIR`, `--from-config PATH`,
`--configure-gorca`, `--no-rulex`, `--voicegod PATH`,
`--voicego-plugin PATH`, `--dry-run`, `-h|--help`. The installer is the
manual/legacy per-user installer: source builds pass `--with-data`, and a
`--bundle` directory must contain `rulex.db` (build it with `--with-data`).
Catalog installs use the schema-2 binary bundle plus the separate
`newfon-rulex-data` asset, which seeds `data_path`.

Installed paths (respecting `XDG_CONFIG_HOME`, `XDG_DATA_HOME`,
`XDG_STATE_HOME`):

| Path | Contents |
|---|---|
| `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/` | `voicego-engine-newfon` and `lib/librulexdb-newfon.so.2`. |
| `${XDG_DATA_HOME:-~/.local/share}/voicego/newfon/` | `rulex.db`, license files and the bundled `locale/` tree (if built). |
| `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/newfon.toml` | Generated engine config from the example: `sample_rate = 10000`, absolute `rulex_dictionary`, `use_rulex` per `--no-rulex`, legacy keys stripped. An existing file is left untouched byte-for-byte. |
| `${XDG_CONFIG_HOME:-~/.config}/voicego/voicego.toml` | One appended stanza, existing settings and any existing `newfon` stanza untouched. |
| `${XDG_STATE_HOME:-~/.local/state}/voicego/backups/newfon-<UTC timestamp>-<pid>/` | Backup created before changes: `manifest.tsv` and `files/`. |

If the user root config does not exist, the installer seeds it from
`--from-config PATH` or a readable `/etc/voicego/voicego.toml`; if neither
is available it fails. The appended stanza is:

```toml
# Added by voicego-engine-newfon install-linux.sh
[[engines.engine]]
name = "newfon"
enabled = true
load = "eager"
validate = "strict"
config = "/home/<user>/.config/voicego/engines/newfon.toml"
```

The installer validates the installed plugin with `voicego-plugin check`
(or `go run ./cmd/voicego-plugin`) and the candidate config with
`voicegod -lint -config <tmp>` (10 s timeout), checks installed modes,
permissions, non-empty licenses and bundled locale files, and the generated
engine config keys, and rejects a group/world-writable plugin directory. On
failure it rolls back automatically. If no system `ru_RU.KOI8-R` locale is
found it warns and prints a non-root `localedef` remediation.

`--configure-gorca` is opt-in: it fills missing `[speech]` `output_module` /
`voice` keys in `${XDG_CONFIG_HOME:-~/.config}/gorca/gorca.toml` while
preserving existing keys and bytes. If the file is absent it warns and skips
it; if the existing `[speech]` table uses an inline/dotted layout it fails
and asks for a manual edit.

There is **no uninstall command**. To roll back manually, use the backup
directory printed at the end of installation: restore every file listed as
`existed=yes` in `manifest.tsv` from `files/`, and delete every file listed
as `existed=no`. Then restart your voicego user service when convenient —
the installer itself performs no service or audio actions.

To install by hand instead, copy the bundle's plugin into
`${XDG_DATA_HOME:-~/.local/share}/voicego/plugins` and its library into
`plugins/lib/`, place `rulex.db` and
licenses under `${XDG_DATA_HOME:-~/.local/share}/voicego/newfon`, copy
`newfon.example.toml` to
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/newfon.toml`, set the
absolute `rulex_dictionary` path (and `use_rulex = false` if you have no
database), add the `[[engines.engine]]` stanza above to your user
`voicego.toml`, run `voicegod -lint -config <voicego.toml>`, and restart the
user service yourself.

Select `newfon` and `newfon-male-1` (or another voice) in your SSIP client.
In Gorca, set `[speech].output_module` to `newfon` and `[speech].voice` to
the chosen Newfon voice ID.

## Rulex data and locale fallback

Rulex is optional and degrades safely:

- The pinned Rulex revision is patched in the staged build tree only
  (`patches/rulex-bounds.patch`): bounded key/value packing, unsigned-char
  handling, bounded `db_get`/`lmdb_get`, NULL and key-length checks and safe
  close. [`rulex_ctest.sh`](rulex_ctest.sh) builds
  [`testdata/rulex_bounds_test.c`](testdata/rulex_bounds_test.c) against the
  patched sources under ASan/UBSan. Go tests (`rulex_integrity_test.go`)
  cover the patch application and lookup lifecycle.
- Opening the database uses an open/closing/closed state machine with an
  admitted-lookup counter; `Close` is idempotent and concurrent-safe. Cleanup
  runs once in a background goroutine: it waits for admitted lookups to finish
  their submitted executor calls, queues the C close behind them on the
  serialized executor, and stops the executor with a bounded timeout. Each
  `Close` caller waits within its context (a default stop timeout applies when
  the context has no deadline); when that wait expires the dictionary becomes
  closed immediately and returns a timeout error while cleanup continues in
  the background. Cancellation propagates to lookups, and executor FIFO
  ordering keeps the database and locale alive for an already-submitted C
  search.
- `ru_RU.KOI8-R` locale resolution tries the system locale first, then the
  bundled candidates `<dir(dict)>/locale`, `<exeDir>/locale` and
  `<exeDir>/../newfon/locale`, each via a temporary `LOCPATH` prepend that is
  restored after the attempt.
- If the locale or database cannot be opened, the plugin logs one warning
  `voicego-engine-newfon: Rulex disabled: ...` and continues synthesizing
  without Rulex. A lookup failure logs `voicego-engine-newfon: Rulex lookup failed: ...`
  once; closed state or invalid keys leave the word unchanged. Lookup keys
  are lowercased and encoded to KOI8-R with runes outside KOI8-R dropped
  (matching upstream); the encoded key must be non-empty, NUL-free and at most
  `RULEXDB_MAX_KEY_SIZE` bytes. Results must be NUL-terminated within
  `RULEXDB_BUFSIZE` and decode from KOI8-R.
- `--no-rulex` generates `use_rulex = false`; keeping `rulex.db` on disk is
  harmless when disabled.

## Tests

Run the default (stub) tests with the normal Go test command; native-only
tests are gated by the `newfon`/cgo build tags:

```sh
go test ./cmd/voicego-engine-newfon/...
```

The suite includes config validation (`config_test.go`), resampler unit and
benchmark tests (`resample_test.go`, `resample_bench_test.go`), sample-rate
catalog/contract tests (`sample_rate_contract_test.go`), text handling and
upstream parity fixtures (`text_test.go`, `text_parity_test.go`), engine
lifecycle/cancel/shutdown tests (`engine_test.go`), the Rulex patch
integrity test (`rulex_integrity_test.go`), native backend tests
(`native_test.go`, `linux && newfon && cgo`), `build.py` unit tests
(`python3 -m unittest discover -s cmd/voicego-engine-newfon -p build_test.py`),
the data asset builder tests (`newfon_data_asset_test.py`) and the installer
contract test (`install_contract_test.sh`). The Rulex C
harness is `rulex_ctest.sh`.

## Troubleshooting

- **Synthetic tone instead of speech** — you are running the default stub
  build; build a native bundle with `build.py` (tag `newfon`, cgo, Linux)
  and install it.
- **`unknown Newfon setting ...` or `... was removed; set sample_rate ...`**
  — the engine config uses an unknown or removed key; update it from
  `newfon.example.toml`.
- **`rulex_dictionary or data_path is required when use_rulex is enabled`** —
  set `rulex_dictionary` to an absolute path, set `data_path` to the catalog
  data root containing `rulex/rulex.db`, or set `use_rulex = false`.
- **Rulex disabled warning** — check the database path and that the
  `ru_RU.KOI8-R` locale is available (system or bundled); synthesis still
  works without Rulex.
- **`sample_rate must be between 8000 and 96000`** — choose a rate in range;
  the Newfon core itself is fixed at 10 kHz.
- **Audio plays at the wrong pitch/speed or is converted twice** — align the
  sink rate with `sample_rate`, or leave both at 10 kHz where the plugin is
  a passthrough.
- **Installer exits before installing** — check the error; validation runs
  `voicego-plugin check` and `voicegod -lint` on the candidate config. Any
  partial changes are rolled back automatically.
- **No uninstall option** — restore/delete using the backup `manifest.tsv`
  as described above.
- **`make gate` does not test the native build** — gate runs the stub only;
  use `make newfon-test`/`make newfon-ci` (optional, may need network and
  native tools).

## Limitations

- Native backend is Linux-only and requires cgo and pinned C sources;
  v2.5.0 ships no Newfon binary artifacts.
- Russian (`ru`) only. No SSML marks, prosody or other NVDA frontends.
- `sample_rate` is applied by plugin-local resampling; a sink at a different
  rate may resample again. Native end-to-end first-chunk latency is not yet
  measured.
- Rulex is optional and fails open (warns and proceeds without it).
- The installer has no uninstall command; rollback is manual via the backup
  manifest.
- The default build is a synthetic stub, not production TTS.

See [ADR-0015](../../docs/adr/0015-newfon-optional-engine.md) for the design
decision and full rationale.
