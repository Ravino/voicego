# Engine Plugin Distribution

User, operator and publisher guide for the published plugin catalog, engine
plugin bundles, install-time assets, safe installation, trust, and rollback.
The asset contract is ADR-0019 ([`adr/0019-plugin-assets-contract.md`](adr/0019-plugin-assets-contract.md)).
Section 0 covers using the default catalog; sections 1–7 are the format and
trust reference; section 8 is the maintainer build, sign and publish runbook.
It complements
[`CLI.md`](CLI.md) for command syntax, [`PLUGIN_DEV.md`](PLUGIN_DEV.md) for
building an engine, and [`CONFIG.md`](CONFIG.md) for the configuration model.

`voicegod` runs the daemon, `voicego` manages configuration and plugins
(`voicego ctl ...`, `voicego plugin ...`), and `voicego-plugin` authors and
conformance-checks engine binaries. The `voicego` CLI is pure Go
(`CGO_ENABLED=0`) and never links a TTS library.

---

## 0. Using the published plugin catalog

The default signed catalog path is a static file at the fixed GitHub release
tag `plugin-catalog`:

```
https://github.com/Ravino/voicego/releases/download/plugin-catalog/plugin-index-v2.json
```

Its detached Ed25519 signature is `plugin-index-v2.json.sig` beside it, signed
with key id `voicego-catalog-2026` over the catalog signature domain
`voicego-plugin-index-v2\n`. Release builds of the `voicego` CLI embed the
project public key, so no trust flag is needed. Schema-2 catalog metadata
requires voicego 2.8.0 or newer. The signed schema-2 catalog on the fixed
`plugin-catalog` release (published 2027-01-01, publish run 53135328684,
`plugin-index-v2.json` SHA-256
`bf37605f26e8629b4531947dafbdfa469c4eaa04f582f2a965ed224bb8d1ad40`)
includes Linux `amd64` and `arm64` catalog artifacts, classic `espeak` 1.1.0
with `espeak-data` 1.0.1 (Debian eSpeak 1.48.15+dfsg-4), `espeak-ng` 1.0.2,
`rhvoice` 1.1.0, `piper` 1.2.0, `piper-streaming` 1.1.0 with five split
streaming model assets hosted on the engine repository `voicepacks-v1`
release, external `newfon` 0.6.0 with the optional `newfon-rulex-data` 0.5.0
data asset, `granit` 1.0.1, `lumen` 1.0.1, `vesper` 1.0.1, `zarya` 1.0.0,
external `kadet` 1.0.0 with `kadet-voice-egor` 1.0.0, `largo` 1.0.0, external
`tremola` 1.0.1 with `tremola-voice-full` 1.0.1 (the `tremola` 1.0.0 and
`tremola-voice-full` 1.0.0 archives remain published); it gates `newfon` 0.6.0,
`kadet` 1.0.0, `tremola` 1.0.1, `espeak-ng` 1.0.2 and `lumen` 1.0.1 on
`min_voicego: 2.8.1` — upgrade the core to 2.8.1 before installing or updating
them. The
schema-2 catalog is produced by the pipeline in §8, alongside the frozen
schema-1 catalog for shipped 2.7.x clients; the current CLI reads only
`plugin-index-v2.json`. For tests, a locally built `--index PATH` with explicit
`--trust-key` or `--allow-unsigned` also works. There are no Windows or macOS
bundles.

The legacy schema-1 catalog `plugin-index.json` (and `.sig`, signature domain
`voicego-plugin-index-v1\n`) and its release assets — `espeak-1.0.0`,
`rhvoice-1.0.1`, `piper-1.0.0` and `newfon-0.3.0` `linux-amd64` bundles with
their `.sha256` sidecars — are frozen for already shipped 2.7.x clients. The
first schema-2 publish leaves that inventory byte-for-byte untouched and uses
bumped versions (classic espeak 1.0.1, RHVoice 1.0.2, piper 1.1.0, newfon
0.4.0); the 2.8-line refresh bumps classic espeak to 1.0.2 with `espeak-data`
1.0.1, adds `espeak-ng` 1.0.0 and emits schema-2 `newfon`
0.5.0 with `newfon-rulex-data` 0.5.0 instead of `newfon` 0.4.0 (the 0.4.0
archive stays hosted for pinned installs). Collisions with frozen names are
rejected. The current CLI has no
schema-1 catalog reader and never consults the legacy index; it reads only
`plugin-index-v2.json`. Local model trees created by 2.7.x are
treated as unmanaged by the asset manager (listed as `unmanaged`, never
silently adopted or deleted; remove them manually or move them aside to let
asset installs create a managed tree).

### 0.1 Finding and installing plugins

```sh
voicego plugin search rhvoice      # search the catalog by name/tag
voicego plugin info rhvoice        # version, state, requirements, config schema, voices
voicego plugin info piper --json
voicego plugin list --installed
voicego plugin install rhvoice
voicego plugin install piper@1.1.0 # pin a version
voicego plugin install --dry-run espeak
```

`search`, `list` and `info` share one installed-state view: a plugin is
`installed` when it is ledger-managed or a matching binary is discovered
outside the ledger. JSON results expose `installed`, `managed` and `status`
(`active`, `pending`, `broken`, `unmanaged`, `root-config`, or `available`);
search entries also carry `installed_version`. Text output renders discovered
installs as `installed <version> (unmanaged)` and reports broken, pending,
root-config and available states consistently, so unmanaged installs are no
longer shown as not installed.

The 2.8 catalog lists thirteen engines (run `voicego plugin search` for current
versions). Native engine bundles ship their private TTS libraries under
`lib/` inside the bundle and need only glibc (and the kernel) from the host:

| Engine | Version | Runtime requirements |
|---|---|---|
| `espeak` (classic) | 1.0.2 | bundled `libespeak.so.1` under `$ORIGIN/lib`; glibc >= 2.29; `espeak-data` recommended catalog asset (or system/user data) |
| `espeak-ng` | 1.0.0 | bundled `libespeak-ng.so.1` under `$ORIGIN/lib`; `espeak-ng-data` recommended catalog asset (installed into `espeak-ng-data`, bound to `voice_data_path`; or system/user data) |
| `rhvoice` | 1.1.0 | external `Ravino/voicego-engine-rhvoice` v0.1.0 staticlib (`libRHVoice_tts.a`, static C++ runtime, no bundled shared library; glibc >= 2.31); Russian language + 18 voices with `irina` recommended catalog assets (or system/user data under `/usr/share/RHVoice`) |
| `piper` | 1.2.0 | external `Ravino/voicego-engine-piper` v0.1.0 staticlib (`libpiper_tts.a`) plus its five declared runtime libraries (`libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so`, `libonnxruntime.so`, `libstdc++.so.6`, `libgcc_s.so.1`) under `$ORIGIN/lib`; glibc >= 2.31; a VITS model directory under the effective `models_path` (default `~/.local/share/voicego/models`); `ru_RU-irina-medium` recommended catalog asset 1.1.0 hosted on the engine repository `voicepacks-v1` release (or user models) |
| `piper-streaming` | 1.1.0 | external `Ravino/voicego-engine-piper-streaming` v0.1.0 staticlib (`libpiper_streaming_tts.a`) plus its four declared runtime libraries (`libonnxruntime.so`, `libespeak-ng.so.1`, `libstdc++.so.6`, `libgcc_s.so.1`) under `$ORIGIN/lib`; glibc >= 2.31; a pre-split ONNX VITS streaming model directory under the effective `models_path` (default `~/.local/share/voicego/models-streaming`); five `piper_streaming_model` assets (asset version 1.0.0, hosted on the engine repository `voicepacks-v1` release) with `ru_RU-irina-medium` recommended (or user models); `load = "eager"` default in both the manifest and plugin config; `min_voicego: 2.8.0` |
| `newfon` | 0.6.0 | external `Ravino/voicego-engine-newfon` v0.1.0 staticlib linked into the plugin (glibc >= 2.31, no host TTS library); four Russian voices; optional `newfon-rulex-data` 0.5.0 catalog asset installed at `rulex` (seeds `data_path`; `use_rulex` defaults to `false`); schema-2 bundle with upstream license notices |
| `granit` | 1.0.0 | external `Ravino/voicego-engine-granit` v0.1.0 staticlib linked into the plugin (glibc >= 2.30, no host TTS library); bundled dictionaries; schema-2 pilot bundle (`min_voicego: 2.8.1`); three recommended voice data assets (`granit-voice-miron16ct`, `granit-voice-miron16`, `granit-voice-miron11`, VGV1, pinned from release `voicepacks-v1`) installed under `$XDG_DATA_HOME/voicego/engines/granit/data` with a `data_path` seed |
| `lumen` | 1.0.1 | external `Ravino/voicego-engine-lumen` v0.1.2 staticlib linked into the plugin (glibc >= 2.30, no host TTS library); bundled dictionaries; schema-2 bundle (`min_voicego: 2.8.1`); six recommended voice data assets (`lumen-voice-yar`, `lumen-voice-yar_premium`, `lumen-voice-kira`, `lumen-voice-kira_premium`, `lumen-voice-mila`, `lumen-voice-mila_premium`, VGTTSIX1, pinned from release `voicepacks-v1`) installed under `$XDG_DATA_HOME/voicego/engines/lumen/data` with a `data_path` seed |
| `vesper` | 1.0.1 | external `Ravino/voicego-engine-vesper` v0.1.1 staticlib linked into the plugin (glibc >= 2.30, no host TTS library); bundled dictionaries; schema-2 bundle (`min_voicego: 2.8.1`); two recommended voice data assets (`vesper-voice-mark`, `vesper-voice-taya`, VSPK1, pinned from release `voicepacks-v1`) installed under `$XDG_DATA_HOME/voicego/engines/vesper/data` with a `data_path` seed |
| `zarya` | 1.0.0 | external `Ravino/voicego-engine-zarya` v0.2.0 staticlib linked into the plugin (glibc >= 2.31, no host TTS library); bundled dictionaries; schema-2 bundle (`min_voicego: 2.8.1`); one recommended voice data asset (`zarya-voice-sonya`, meta.tsv/unitdb.dat/samples.pcm, pinned from release `voicepacks-v1`) installed under `$XDG_DATA_HOME/voicego/engines/zarya/data` with a `data_path` seed |
| `kadet` | 1.0.0 | external `Ravino/voicego-engine-kadet` v0.1.0 staticlib linked into the plugin (glibc >= 2.31, no host TTS library); bundled dictionaries; schema-2 bundle (`min_voicego: 2.8.1`); one recommended voice data asset (`kadet-voice-egor`, meta.tsv/pack.json/units.pcm, 22050 Hz, pinned from release `voicepacks-v1`) installed under `$XDG_DATA_HOME/voicego/engines/kadet/data` with a `data_path` seed |
| `largo` | 1.0.0 | external `Ravino/voicego-engine-largo` v0.2.0 staticlib linked into the plugin (glibc >= 2.31, no host TTS library); bundled dictionaries; schema-2 bundle (`min_voicego: 2.8.1`); two recommended voice data assets (`largo-voice-lina`, `largo-voice-dan`, LGP1 .lgp, 44000 Hz, pinned from release `voicepacks-v1`) installed under `$XDG_DATA_HOME/voicego/engines/largo/data` with a `data_path` seed |
| `tremola` | 1.0.1 | external `Ravino/voicego-engine-tremola` v0.1.1 staticlib linked into the plugin (glibc >= 2.31, no host TTS library); bundled dictionaries/configs; schema-2 bundle (`min_voicego: 2.8.1`); one recommended voice data asset (`tremola-voice-full`, 14-file full ten-voice pack, 22050 Hz, pinned from release `voicepacks-v1`) installed under `$XDG_DATA_HOME/voicego/engines/tremola/data/full` with a `data_path` seed |

The table lists the 2.8 catalog including the external engine entries
(`granit`, `lumen`, `vesper`, `zarya`, `kadet`, `largo` and `tremola`, plus the
rewritten external `newfon`, published from their pinned upstream releases).
The repository now carries
`espeak` 1.1.0, `rhvoice` 1.1.0, `piper` 1.2.0 and `piper-streaming` 1.1.0
(external static C ABI wrappers), and `espeak-ng` 1.0.2
(`piper-streaming`: external wrapper with `libonnxruntime.so`,
`libespeak-ng.so.1`, `libstdc++.so.6` and `libgcc_s.so.1`; hybrid whole-decode
threshold default 1.0 s, clamped to [0.8, 1.5] s; `load = "eager"` default in
both the manifest and plugin config, warming the default voice at boot for
~0.8 s and ~90 MiB).

Engine bundles are per-arch (`linux-amd64`, `linux-arm64`). Piper model
artifacts declare arch-neutral `host_requirements` (`os: any`, `arch: any`);
the three models added in the 2.8-line refresh use the `universal` variant
while the two existing piper models keep their `linux-amd64` variant label.
The five `piper-streaming` model artifacts are arch-neutral `data` assets
(`host_requirements` os/arch `any`).

No system TTS library or system voice-data package is required for the 2.8
bundles; system packages shown by `info` remain optional hints. The host probe
checks arch, glibc, GLIBCXX max, kernel and bundled libs, selects the oldest
compatible artifact deterministically, and reports incompatible artifacts with
`unmet` reasons. Reproducible upstream inputs and expected outputs are pinned
in `plugins/upstreams.lock.json` (32 entries, 33 inputs, 103 expected outputs,
`0 needs_pin`; `validate --require-pinned` passes; the frozen legacy
`piper-streaming-source` entry stays pinned to source commit
`d79a511d0639f14db1be335f91120f1d7111b5df` while the active
`piper-streaming-engine` entry pins the external engine release commit
`8adf86c5dd7f75d0a996bac4d2c03aa025953a11`).
License metadata is
displayed for transparency only and is never a blocking gate (§0.2, §8).

`voicego plugin install <name>` verifies the catalog and bundle signatures,
archive safety, file hashes/modes, host compatibility and runtime requirements
(preflight), then installs an immutable version directory under
`$XDG_DATA_HOME/voicego/plugins/<engine>/<version>/`, updates the activation
symlink and ledger under `$XDG_STATE_HOME/voicego/plugins/`, seeds
`$XDG_CONFIG_HOME/voicego/engines/<engine>.toml` without overwriting an
existing file, writes the managed drop-in
`$XDG_CONFIG_HOME/voicego/engines.d/<engine>.toml`, and reloads a matching
verified daemon unless `--no-reload` is given. Installing as root is refused
(exit 2).

After the engine, schema-2 plugins install **recommended compatible** assets by
default (piper `ru_RU-irina-medium`; `piper-streaming` `piper-streaming-ru_RU-irina-medium`;
RHVoice Russian language + `irina`; classic
eSpeak `espeak-data`; `espeak-ng-data` for `espeak-ng`; `kadet-voice-egor` for
`kadet`; `tremola-voice-full` for `tremola`), so a normal
`voicego plugin install rhvoice` yields a ready Russian voice on a supported
host. `newfon-rulex-data` is optional (`recommended: false`), so a plain
`voicego plugin install newfon` installs the binary-only bundle, leaves
`use_rulex = false` and does not seed `data_path`; install the data asset
explicitly (`--asset newfon-rulex-data`) to seed `data_path` and use Rulex.
`piper-streaming` model assets seed `default_voice` and `default_language`
from the asset unless the `initial_default` install option is `false`. In
a TTY the command previews the
asset plan (`Host:`, actions and seeds, `runtime config: existing values
untouched except absent-key seeds`) and prompts `Install recommended assets?`
with default Yes (`[Y/n]`; Enter or EOF accepts); declining installs the engine
only and prints `Recommended assets were not installed. Run: voicego plugin
asset install <engine> --recommended`. Non-TTY runs install recommended
compatible assets automatically without prompting; `--json` never prompts.
`--yes`/`--force` suppress the prompt; `--dry-run` only previews; `--no-assets`
skips assets. Explicit selection (`--asset`, `--all-assets`, `--asset-kind`,
`--install-option`, `--recommended`, `--language`, `--voice`) replaces the
recommended set and skips the prompt. Incompatible explicitly selected assets
fail before download with `unmet` reasons; the recommended set filters out
incompatible assets.

Fresh plugin+asset install is one journaled transaction; an asset failure rolls
back the plugin, and the daemon reload runs once after the combined commit.
Assets are downloaded from the verified catalog, cached and re-verified,
extracted under their bound runtime root, recorded in
`$XDG_STATE_HOME/voicego/assets/<engine>.json`, and config seeds are
applied once through configedit to keys that are absent, blank, or placeholder
values (empty, `/path/to/...`, `path/to/...`, `<...>`); seeds whose key already
has a genuine value are skipped and
reported (`Seeds skipped:`, JSON `seeds_skipped`). Binding-root seeds replace
blank or placeholder values only for `data`/`data_dir`/`voice_data`
requirement keys: a present model path (`models_path`, including the piper
template's `models_path = ""`) is kept (`key_present`), and a binding root
that still contains an unresolved `~` is skipped (`path_unresolved`).

Catalog views are apt-style: `voicego plugin search`, `list`, `info` and
`asset list` show descriptions, versions, sizes, license and provenance,
host requirements, compatibility/unmet and rejected artifacts. Filters are
`--kind`, `--language`, `--voice`, `--compatible`, `--assets`, `--offline`,
`--installed`, `--recommended` (asset list) and `--query`; see
[`CLI.md`](CLI.md) §5. Catalog artifacts are hosted on the fixed
`plugin-catalog` GitHub Release with a detached Ed25519 signature and SHA-256;
the frozen legacy schema-1 assets (v1 `plugin-index.json(.sig)` and the four
legacy bundles with `.sha256` sidecars) are verified and never rewritten;
schema-2 asset names that collide with them are rejected.

Manage installed plugins with:

```sh
voicego plugin update --all --check   # check for newer catalog versions
voicego plugin update rhvoice
voicego plugin update piper --refresh-assets --yes
voicego plugin rollback rhvoice       # return to the previous activated version
voicego plugin remove rhvoice --purge --yes
voicego plugin remove piper --purge --no-assets --yes  # keep assets
```

By default `update` replaces the engine bundle only and leaves assets
unchanged; `--refresh-assets` also refreshes assets (never reapplies seeds or
edits runtime config; non-interactive refresh needs `--yes` or explicit
`--asset` ids), and `--no-assets` skips assets. `remove` keeps the engine
config and installed assets unless `--purge`; `--purge` removes plugin state
and managed assets (or the filtered asset selection; `--no-assets` keeps them;
`--install-option` is rejected). Schema-2 plugins and plugins with an asset
ledger always keep their runtime engine config on `--purge` and print a
warning; only unchanged config belonging to a legacy asset-less schema-1 plugin
can be deleted (a modified legacy config requires `--force`). Purge also warns
about, and with `--force` allows, removing an asset that is still referenced
by a seeded config value or is the last healthy catalog provider for a
requirement; runtime config is never edited. Unmanaged trees, including 2.7.x
local model trees, are left in place. The old `voicego plugin model` commands
and `--model`/`--all-models`/`--no-models` flags are removed with no backward
compatibility.

There is no separate `voicego plugin check` command: upgrade checks use
`voicego plugin update --check`, and plugin authors use the developer CLI
`voicego-plugin check` for bundle conformance. Exit codes are `0` ok, `1`
operational/I/O, `2` usage/policy (including a missing trust key or root
invocation), `3` signature/validation failure, `4` runtime preflight,
conformance or reload failure, and `5` conflict.

### ADR-0024 Phase 0 contract enablers (pre-migration)

ADR-0024 moves `rhvoice`, classic `espeak`, `piper` and `piper-streaming` to
external `Ravino/voicego-engine-*` repositories. Phase 0 lands the shared
build/automation enablers without changing any published catalog version in
the table above: the legacy in-repo lock entries, source/data recipes and
plugin versions stay frozen and dual-accepted during the migration window.

- **Engine contract fields** (`scripts/engine_contracts.py`, consumed by
  `resolve_plugin_inputs.py`, `pin_engine_release.py`,
  `engine_staticlib_audit.py`, `native_bundle_common.py`, the external plugin
  `build_bundle.py` templates and `build_native_bundles_container.sh`) are
  extended additively with `c_name`, `runtime_libs` and `link_flags`.
  `piper-streaming` maps through `c_name: "piper_streaming"` to
  `include/piper_streaming_tts.h`, `libpiper_streaming_tts.a` and the
  `PIPER_STREAMING_TTS_*` ABI macros. `piper` and `piper-streaming` declare
  their permitted shared runtime library closure (`runtime_libs`), staged
  only under `lib/` and audited for SONAME, ELF64 architecture, RPATH/RUNPATH,
  `DT_NEEDED` closure and GLIBC/GLIBCXX/CXXABI floors. C++ staticlibs
  (`rhvoice`, `espeak`) link with static libstdc++/libgcc flags validated in
  the Debian 11 builder fixture (no dynamic `libstdc++`/`libgcc_s` dependency,
  max `GLIBC_2.14`); existing external engines keep
  `-lpthread -ldl -lm -static-libgcc`.
- **Data auto-bump allowlist** (`configs/data-auto-bump-allowlist.json`):
  `plugin_catalog_bump.py` can plan/apply data-only `voicepacks-vN` updates
  for explicitly allowlisted engines/assets, calling
  `pin_voicepack_release.py --allow-release-change --write-lock`, updating
  the engine's data metadata constants, and leaving plugin binary versions and
  build revisions unchanged. New voices/models, license changes, changed
  engine entries or anything outside the allowlist fail closed to the manual
  watch checklist. The pinner accepts mixed per-asset `asset_version` values
  in generic `asset_id` mode for partial immutable snapshots.

### Classic eSpeak Phase 1 migration (engine 1.1.0 + voice-packs)

ADR-0024 Phase 1 moves classic `espeak` to the external
`Ravino/voicego-engine-espeak` releases. The thin `cmd/voicego-engine-espeak`
plugin is version 1.1.0 and links the pinned static C ABI wrapper
(`include/espeak_tts.h`, `libespeak_tts.a`) through the
`linux && espeak_real && cgo` build tag; there is no bundled `libespeak.so.1`
runtime requirement or `lib/` shared library. The lock carries
`espeak-engine` (`kind: "engine"`, `v0.1.0` commit
`9c85bc76e5414b1f76923fab8b3f4e2c7cae5b15`, recipe `espeak-engine-release-v1`)
and `espeak-voice-packs` (`kind: "data"`, `voicepacks-v1`, recipe
`espeak-voice-pack-release-v1`, `asset_watch: "pinned-only"`).
`scripts/build_espeak_voice_assets.py build-catalog` verifies the immutable
`espeak-data-1.0.1.tar.gz` archive, deterministically repacks it byte-for-byte
and writes the sidecar and `espeak-data-manifest.json`. The legacy
`espeak-native-source`/`espeak-data` lock entries, recipes, builder scripts
(`build_espeak_native.sh`, `build_espeak_data_asset.py`,
`build_bundle_legacy.py`, `install-linux.sh`, `install_contract_test.sh` and
`scripts/build_espeak_plugin_bundle.py`) stay frozen and dual-accepted for
pre-1.1.0 versions.

### RHVoice Phase 2 migration (engine 1.1.0 + voice-packs)

ADR-0024 Phase 2 moves `rhvoice` to the external
`Ravino/voicego-engine-rhvoice` releases. The thin
`cmd/voicego-engine-rhvoice` plugin is version 1.1.0 and links the pinned
static C ABI wrapper (`include/rhvoice_tts.h`, `libRHVoice_tts.a`) through the
`linux && rhvoice_real && cgo` build tag; there is no bundled
`libRHVoice.so.5` runtime requirement or `lib/` shared library. The lock
carries `rhvoice-engine` (`kind: "engine"`, `v0.1.0` commit
`b216c73628e90ec2245b00ac7f595a9918db9796`, recipe
`rhvoice-engine-release-v1`) and `rhvoice-voice-packs` (`kind: "data"`,
`voicepacks-v1`, recipe `rhvoice-voice-pack-release-v1`, `asset_watch:
"pinned-only"`). `scripts/build_rhvoice_voice_assets.py build-catalog`
verifies the 19 immutable archives (Russian language pack + 18 Russian
voices; names, versions 1.0.0, install paths and digests unchanged),
deterministically repacks them byte-for-byte and writes the sidecars and
`rhvoice-data-manifest.json`. The legacy
`rhvoice-source`/`rhvoice-data` lock entries, recipes
(`rhvoice-source-build-v1`, `rhvoice-data-build-v1`) and builder scripts
(`scripts/build_rhvoice_native.sh`, `scripts/build_rhvoice_data_assets.py`,
`build_bundle_legacy.py`, `install-linux.sh`, `install_contract_test.sh`)
stay frozen and dual-accepted for pre-1.1.0 versions.

### Classic Piper Phase 3 migration (engine 1.2.0 + voice-packs)

ADR-0024 Phase 3 moves classic `piper` to the external
`Ravino/voicego-engine-piper` releases. The thin `cmd/voicego-engine-piper`
plugin is version 1.2.0 and links the pinned static C ABI wrapper
(`include/piper_tts.h`, `libpiper_tts.a`) plus its five declared runtime
libraries under `lib/` (`libsherpa-onnx-c-api.so`,
`libsherpa-onnx-cxx-api.so`, `libonnxruntime.so`, `libstdc++.so.6`,
`libgcc_s.so.1`) through the `linux && piper_real && cgo` build tag. The lock
carries `piper-engine` (`kind: "engine"`, `v0.1.0` commit
`ada7419e8e946ffcb1ff3a29344009f52017d861`, C ABI 1.0, recipe
`piper-engine-release-v1`, glibc 2.31) and `piper-voice-packs`
(`kind: "data"`, `voicepacks-v1`, recipe `piper-model-release-v1`,
`asset_watch: "pinned-only"`). The five model archives keep the legacy model
IDs, install paths (`vits-piper-<id>`), licenses and `requires_plugin`
(`>=1.1.0 <2.0.0`) but carry asset version 1.1.0 and are hosted on the engine
repository's immutable `voicepacks-v1` release (Option B: catalog data URLs
point directly at `https://github.com/Ravino/voicego-engine-piper/releases/download/voicepacks-v1/`).
`scripts/build_piper_voice_assets.py build-catalog` verifies each immutable
archive/layout, deterministically repacks it byte-for-byte and writes
`piper-data-manifest.json` without copying archives into the catalog output;
the publish workflow also records external archive/sidecar digests in
`SHA256SUMS` from the catalog descriptors. The legacy pre-1.2.0 in-repo
recipes and scripts (`piper-models`, `piper-source-build-v1`, the Go-module
sherpa-onnx backend, `build_bundle_legacy.py`, `install-linux.sh`) stay frozen
and dual-accepted for already-published versions.

### Piper Streaming Phase 4 migration (engine 1.1.0 + voice-packs)

ADR-0024 Phase 4 moves `piper-streaming` to the external
`Ravino/voicego-engine-piper-streaming` releases. The thin
`cmd/voicego-engine-piper-streaming` plugin is version 1.1.0 and links the
pinned static C ABI wrapper (`include/piper_streaming_tts.h`,
`libpiper_streaming_tts.a`, C ABI 1.0, commit
`8adf86c5dd7f75d0a996bac4d2c03aa025953a11`) plus its four declared runtime
libraries under `lib/` (`libonnxruntime.so`, `libespeak-ng.so.1`,
`libstdc++.so.6`, `libgcc_s.so.1`) through the
`linux && piper_streaming_real && cgo` build tag; the wrapper owns model
discovery/catalogue, split streaming decode, eSpeak NG phonemization,
sanitizer, wire-parameter mapping, LRU/preload, cold-load grace and
cancellation. The lock carries `piper-streaming-engine` (`kind: "engine"`,
`v0.1.0`, recipe `piper-streaming-engine-release-v1`, glibc 2.31) and
`piper-streaming-voice-packs` (`kind: "data"`, `voicepacks-v1`, recipe
`piper-streaming-voice-pack-release-v1`, `asset_watch: "pinned-only"`). The
five split streaming model archives keep their legacy IDs, install paths
(`piper-streaming-<voice_id>`), licenses, versions 1.0.0 and exact bytes but
are hosted on the engine repository's immutable `voicepacks-v1` release
(Option B: catalog data URLs point directly at
`https://github.com/Ravino/voicego-engine-piper-streaming/releases/download/voicepacks-v1/`).
`scripts/build_piper_streaming_voice_assets.py build-catalog` verifies each
immutable archive/layout, deterministically repacks it byte-for-byte and
writes `piper-streaming-data-manifest.json` without copying archives into the
catalog output; the publish workflow records external archive/sidecar digests
in `SHA256SUMS` from the catalog descriptors and smoke fetches only the
selected model archive from the engine release. The legacy
`piper-streaming-source`/`piper-streaming-models` entries,
`piper-streaming-source-build-v1`/`split-streaming-bundle-v1` recipes, in-repo
cgo wrapper files (`ort.go`, `espeak_real.go`, `phonemizer.go`,
`espeak_cache.go`, `scheduler.go`, `sanitize.go`, `rpath_real.go`,
`third_party/onnxruntime/`), source/data scripts
(`build_piper_streaming_native.sh`, `piper_streaming_models.py`,
`build_piper_streaming_assets.sh`, `requirements-piper-streaming.txt`,
`build_bundle_legacy.py`) and qualification evidence remain frozen and
dual-accepted for pre-1.1.0 versions. The `piper-streaming-tests` job runs the
bundle/archive contract test and real-tag plugin tests against the pinned
engine input and selected voice archive (no source staging).

### Granit (external engine release, catalog voice-pack assets)

`granit` 1.0.0 is the pilot for the external engine repository protocol
(extended to `lumen`, `vesper`, `zarya`, `largo`, `kadet`, `tremola` and `newfon` below):
the engine release (`Ravino/voicego-engine-granit` `v0.1.0`, C ABI major 1) is
pinned in `plugins/upstreams.lock.json` (`kind: "engine"`), audited and linked
as `libgranit_tts.a` into the schema-2 plugin bundle. No TTS library links
`voicegod`. Dictionaries are bundled from the pinned engine release; optional
overlays use `dict_dir` / `GRANIT_DICT_DIR`.

The three Russian Miron voice packs are delivered as recommended catalog
**data assets** (`granit-voice-miron16ct`, `granit-voice-miron16`,
`granit-voice-miron11`, asset version 1.0.0, kind `voice`) rather than being
bundled in the plugin binary or committed to git. Their archives (`pack.ini` +
`voice.vgv`, VGV1) are pinned with URL, SHA-256 and size in the
`granit-voice-packs` data lock entry from the public `voicepacks-v1` release
of `Ravino/voicego-engine-granit` (recipe
`granit-voice-pack-release-v1`). The publish workflow verifies the pinned
upstream archives, rebuilds deterministic catalog copies plus
`.sha256`/manifest sidecars and hosts them on the `plugin-catalog` release;
the signed schema-2 catalog lists all three as `recommended: true`.

- Install `voicego plugin install granit --yes` (or accept the recommended
  assets at the TTY prompt). The CLI installs the host-compatible engine
  bundle plus the three recommended voice assets into
  `$XDG_DATA_HOME/voicego/engines/granit/data/<pack>/` (override the root
  with `data_path`, `voices_dir` or `GRANIT_VOICES_DIR` in the engine config),
  seeds `data_path` when absent, and records the assets in the asset ledger
  (`$XDG_STATE_HOME/voicego/assets/granit.json`). `voicego plugin asset
  list|install|verify|remove granit` manages them individually. A
  `--no-assets` install needs packs supplied manually under the default data
  root or a `voices_dir`.
- Without installed packs the engine starts with an empty catalogue and
  `Validate`/conformance fails with an actionable message naming the pack
  directory and layout. Catalog install satisfies the `granit_voices`
  requirement before conformance; use `--no-check` only as an explicit escape
  (it skips validation, not a missing data path). Never relax the engine to
  accept an empty catalog as healthy.
- Migration from a local prototype or non-catalog pack tree: back up/remove old
  unmanaged `$XDG_DATA_HOME/voicego/engines/granit/data/<pack>/` directories,
  remove any old local bundle/drop-in, then install `granit` from the catalog
  so the managed voice assets and ledger are created cleanly; or keep your
  packs and point `data_path` / `voices_dir` at them. No shipped alias exists;
  old state directories are inert. Existing engine configuration values are
  preserved unless a required seed key is absent.
- Rollback: the plugin ledger and `voicego plugin rollback granit` manage
  installed bundle versions; installed assets remain unless removed with
  `voicego plugin remove --purge` or `voicego plugin asset remove`. A failed
  catalog publish changes no mutable pointer and leaves immutable
  `voicepacks-v1`/catalog archives untouched (see
  `docs/PLUGIN_CATALOG_AUTOMATION.md` rollback notes). Restore engine config
  and data from backups if a pack layout is undesirable.

### Lumen and Vesper (external engine releases, catalog voice-pack assets)

`lumen` 1.0.1 (`Ravino/voicego-engine-lumen` v0.1.2, `liblumen_tts.a`) and
`vesper` 1.0.1 (`Ravino/voicego-engine-vesper` v0.1.1, `libvesper_tts.a`)
follow the same external engine release protocol as Granit: pinned
`kind: "engine"` lock entries (`lumen-engine`, `vesper-engine`), audited
static libraries linked into schema-2 plugin bundles, and no TTS library in
`voicegod`. Voice packs are delivered only as recommended catalog data assets
pinned from each repository's public `voicepacks-v1` release (recipe
`lumen-voice-pack-release-v1` / `vesper-voice-pack-release-v1`): six Lumen
VGTTSIX1 directories (`lumen-voice-yar`, `lumen-voice-yar_premium`,
`lumen-voice-kira`, `lumen-voice-kira_premium`, `lumen-voice-mila`,
`lumen-voice-mila_premium`) containing `manifest.json`, `index.bin` and
`corpus.pcm`, and two Vesper VSPK1 banks (`vesper-voice-mark`,
`vesper-voice-taya`) containing `<pack>.vspk`. Assets install under
`$XDG_DATA_HOME/voicego/engines/<engine>/data/<pack>/` and seed `data_path`;
Vesper also exposes a flat symlink view under
`$XDG_CACHE_HOME/voicego/vesper/voices/<pack>.vspk` for nested pack layouts;
the shipped systemd user unit creates `~/.cache/voicego` via
`CacheDirectory=voicego` (`CacheDirectoryMode=0700`) and includes `%C/voicego`
in `ReadWritePaths` so this view also works under `ProtectHome=read-only`.
Install with `voicego plugin install lumen --yes` or
`voicego plugin install vesper --yes`; `voicego plugin asset` manages the
packs. Back up/remove old unmanaged engine drop-ins, config files and pack
directories before switching from a previous local build.

### Zarya (external engine release, catalog voice-pack asset)

`zarya` 1.0.0 (`Ravino/voicego-engine-zarya` v0.2.0, `libzarya_tts.a`, C ABI
major 1) follows the same external engine release protocol as Granit and
Lumen/Vesper: pinned `kind: "engine"` lock entry `zarya-engine`, audited
static library linked into the schema-2 plugin bundle (glibc >= 2.31), and no
TTS library in `voicegod`. The v0.2.0 C ABI extension adds timbre
presets/personas (12 canonical built-ins plus aliases, `zarya_tts_preset_names`)
and style overrides (`pitch_semitones`, `formant_scale`, EQ shelves/presence,
`breath_db`, `pause_scale`); the plugin exposes them as config-level
`default_preset` / `voice_presets` and optional style fields. The Russian
Sonya voice pack (`meta.tsv` + `unitdb.dat` + `samples.pcm`) is delivered only
as the recommended catalog **data asset** `zarya-voice-sonya` (asset version
1.0.0, kind `voice`) pinned from the repository's public `voicepacks-v1`
release (recipe `zarya-voice-pack-release-v1`) and installed under
`$XDG_DATA_HOME/voicego/engines/zarya/data/sonya/`, seeding `data_path`.
Opted packs may add or override personas in an optional `presets.toml`.
Install with `voicego plugin install zarya --yes`; `voicego plugin asset`
manages the pack.

### Largo (external engine release, catalog voice-pack assets)

`largo` 1.0.0 (`Ravino/voicego-engine-largo` v0.2.0, `liblargo_tts.a`, C ABI
major 1) follows the same external engine release protocol as Granit,
Lumen/Vesper and Zarya: pinned `kind: "engine"` lock entry `largo-engine`,
audited static library linked into the schema-2 plugin bundle (glibc >= 2.31),
and no TTS library in `voicegod`. The v0.2.0 C ABI exposes timbre
presets/personas (12 canonical built-ins plus aliases,
`largo_tts_preset_names`) and style overrides (`pitch_semitones`,
`formant_scale`, EQ shelves/presence, `breath_db`, `pause_scale`); the plugin
exposes them as config-level `default_preset` / `voice_presets` and optional
style fields. The two Russian LGP1 voice packs Lina and Dan (44000 Hz) are
delivered only as recommended catalog **data assets** `largo-voice-lina` and
`largo-voice-dan` (asset version 1.0.0, kind `voice`) pinned from the
repository's public `voicepacks-v1` release (recipe
`largo-voice-pack-release-v1`) and installed under
`$XDG_DATA_HOME/voicego/engines/largo/data/<pack>/<pack>.lgp`, seeding
`data_path`. Packs may add or override personas in an optional `presets.toml`
sidecar. Install with `voicego plugin install largo --yes`; `voicego plugin
asset` manages the packs.

### Newfon (external engine release, optional RuLex data asset)

`newfon` 0.6.0 (`Ravino/voicego-engine-newfon` v0.1.0, `libnewfon_tts.a`, C ABI
major 1) uses the same external engine release protocol as Granit: pinned
`kind: "engine"` lock entry `newfon-engine` (`newfon-tts-0.1.0-linux-{amd64,arm64}.tar.gz`),
audited static library linked into the schema-2 plugin bundle (glibc >= 2.31),
and no TTS library in `voicegod`. The four Russian voices
(`newfon-male-1`, `newfon-female-1`, `newfon-male-2`, `newfon-female-2`) and
the existing configuration schema are unchanged. Upstream MIT/LGPL-2.1/GPL-2.0
and other license notices are staged under the bundle `licenses/` directory.
The optional `newfon-rulex-data` 0.5.0 catalog asset is unchanged and remains
the separate source of `rulex/rulex.db` and the `ru_RU.KOI8-R` locale; a plain
`voicego plugin install newfon` installs the engine with `use_rulex = false`,
and `--asset newfon-rulex-data` seeds `data_path`. Update an existing 0.5.x
installation with `voicego plugin update newfon --yes`.

### Kadet (external engine release, catalog voice-pack asset)

`kadet` 1.0.0 (`Ravino/voicego-engine-kadet` v0.1.0, `libkadet_tts.a`, C ABI
major 1) is a clean-room Russian/Ukrainian engine with early streaming enabled
by default (`early_stream = true`, `chunk_samples = 1024`, 22050 Hz mono S16LE).
The engine release is pinned in the `kadet-engine` lock entry, audited and
linked statically; dictionaries are bundled from the pinned release. The Egor
voice pack (`meta.tsv`, `pack.json`, `units.pcm`) is delivered only as the
recommended catalog **data asset** `kadet-voice-egor` (asset version 1.0.0,
kind `voice`) pinned in the `kadet-voice-packs` lock entry from the public
`voicepacks-v1` release (recipe `kadet-voice-pack-release-v1`) and installed
under `$XDG_DATA_HOME/voicego/engines/kadet/data/egor/`, seeding `data_path`.
Install with `voicego plugin install kadet --yes`; `voicego plugin asset`
manages the pack.

### Tremola (external engine release, catalog full voice-pack asset)

`tremola` 1.0.1 (`Ravino/voicego-engine-tremola` v0.1.1, `libtremola_tts.a`, C
ABI major 1) is a clean-room Russian character-voice engine with ten voices
(`diktor` default, `petrovich`, `faraon`, `gremlin`, `kingkong`, `mysh`,
`elfy`, `titan`, `pyero`, `kapitan`) and early streaming enabled by default
(`early_stream = true`, `chunk_samples = 1024`, 22050 Hz mono S16LE). The
engine release is pinned in the `tremola-engine` lock entry, audited and
linked statically; configs and docs from the release are staged in the bundle.
The full 14-file pack (`meta.tsv`, `pack.json`, `manifest.json`, `engine.json`,
`frontend_tables.json`, `voice.pcm`, `builtin_banks.bin`, seven
`dicts/*.tsv`) is delivered only as the recommended catalog **data asset**
`tremola-voice-full` (asset version 1.0.1, kind `voice`) pinned in the
`tremola-voice-packs` lock entry from the public `voicepacks-v1` release
(recipe `tremola-voice-pack-release-v1`) and installed under
`$XDG_DATA_HOME/voicego/engines/tremola/data/full/`, seeding `data_path`.
Install with `voicego plugin install tremola --yes`; `voicego plugin asset`
manages the pack.

### 0.2 Catalog data assets (piper and piper-streaming models, RHVoice, eSpeak, eSpeak NG, Newfon)

`voicego plugin install <engine>[@V]` and `voicego plugin asset` manage
install-time assets declared by schema-2 manifests and the catalog (§1.1–§1.2).
The schema-2 catalog carries asset descriptors for `piper` (VITS models),
`piper-streaming` (five pre-split ONNX streaming VITS models, `piper_streaming_model`),
`rhvoice` (Russian language data and 18 Russian voices), classic `espeak`
(`espeak-data`), `espeak-ng` (`espeak-ng-data`, recommended), `newfon`
(optional `newfon-rulex-data` 0.5.0 installed at `rulex`; `newfon` is a
schema-2 external-engine bundle) and `granit` (three recommended Miron VGV1
voice packs `granit-voice-miron16ct`, `granit-voice-miron16` and
`granit-voice-miron11`), `lumen` (six recommended VGTTSIX1 packs), `vesper`
(two recommended VSPK1 banks), `zarya` (one recommended Sonya pack), `kadet`
(one recommended Egor pack), `largo` (two recommended LGP1 packs, `lina`
and `dan`, 44000 Hz) and `tremola` (one recommended full ten-voice pack,
`tremola-voice-full`, 22050 Hz). Asset
selections are install-time only; runtime parameters (voice, language,
`models_path`, `data_path`, `voice_data_path`, threads) stay in the engine
config and are changed with `voicego ctl` or SSIP.

```sh
voicego plugin install piper                       # engine + recommended model (TTY prompts [Y/n])
voicego plugin install piper --yes                 # no prompt
voicego plugin install piper --language ru-RU --voice ru_RU-irina-medium --yes
voicego plugin install piper --recommended --yes
voicego plugin install piper --asset en_US-amy-low --yes
voicego plugin install piper --no-assets           # engine only
voicego plugin install piper-streaming --yes       # engine + recommended streaming model
voicego plugin install piper-streaming --asset piper-streaming-en_US-amy-low --yes
voicego plugin install piper-streaming --no-assets --yes
voicego plugin install rhvoice --yes               # engine + language + Irina
voicego plugin install espeak --yes                # engine + espeak-data
voicego plugin install espeak-ng --yes             # engine + espeak-ng-data
voicego plugin install newfon --yes                # binary-only engine, no seed
voicego plugin install newfon --asset newfon-rulex-data --yes  # + Rulex data, seeds data_path
voicego plugin install granit --yes                # engine + 3 recommended Miron voice assets
voicego plugin install granit --no-assets --yes    # engine only; supply packs under data_path/voices_dir
voicego plugin install lumen --yes                 # engine + 6 recommended Lumen voice packs
voicego plugin install vesper --yes                # engine + 2 recommended Vesper voice banks
voicego plugin install zarya --yes                 # engine + recommended Sonya voice pack
voicego plugin install kadet --yes                 # engine + recommended Egor voice pack
voicego plugin install largo --yes                 # engine + 2 recommended Largo LGP1 voice packs
voicego plugin asset list granit --compatible --recommended
voicego plugin asset install granit --recommended --yes
voicego plugin asset list rhvoice --compatible --recommended
voicego plugin asset list --language ru --voice irina
voicego plugin asset install rhvoice rhvoice-lang-ru rhvoice-voice-irina --yes
voicego plugin asset install rhvoice --kind voice --all-of-kind --yes
voicego plugin asset install rhvoice --recommended --yes
voicego plugin asset update piper --all --yes
voicego plugin asset verify piper
voicego plugin asset remove rhvoice rhvoice-voice-irina --yes
```

- Selection flags on `plugin install`/`update`/`remove --purge`: `--asset ID`
  (repeatable), `--all-assets`, `--asset-kind K`, `--recommended`,
  `--language LANG`, `--voice NAME`, `--install-option k=v` (repeatable), and
  `--no-assets`; `plugin update` adds `--refresh-assets`. `--no-assets` cannot
  combine with any selection. `--asset` cannot combine with `--all-assets`,
  `--asset-kind`, selectors or `--recommended`; `--all-assets` cannot combine
  with `--asset-kind` or `--recommended` (all usage errors, exit 2). Asset
  selection on `plugin update` without `--refresh-assets` is a usage error;
  `--install-option` is rejected on `plugin remove`.
- Without an explicit selection, `plugin install` selects **recommended
  compatible** assets only: piper `ru_RU-irina-medium`, `piper-streaming`
  `piper-streaming-ru_RU-irina-medium`, RHVoice
  `rhvoice-lang-ru` and `rhvoice-voice-irina`, classic espeak `espeak-data`,
  `espeak-ng-data` and `kadet-voice-egor`. `newfon-rulex-data` is not recommended: a plain
  `plugin install newfon` installs the binary-only bundle, does not seed
  `data_path` and keeps `use_rulex = false`; install the data asset explicitly
  (`--asset newfon-rulex-data`) to seed `data_path` and use Rulex.
  RHVoice voice assets declare `requires: ["rhvoice-lang-ru"]`,
  so installing a voice also requires the language asset (`--cascade` removes
  dependents). In a TTY the plan (id, display name, size, license metadata,
  destination, seeds, host selection) is shown and confirmed with `Install
  recommended assets?` defaulting to Yes (`[Y/n]`; Enter/EOF accepts);
  declining installs the engine only and prints the follow-up `asset install
  <engine> --recommended` command. Non-TTY runs auto-install the recommended
  compatible set without prompting and `--json` never prompts; `--yes`/`--force`
  suppress the prompt. Explicit selection replaces the recommended set and
  skips the prompt. `plugin asset install` with selectors (`--all`,
  `--recommended`, `--language`, `--voice`, `--kind K --all-of-kind`) previews
  the plan in a TTY and prompts `Install the selected assets?` with default No
  (`[y/N]`; decline prints `aborted`, exit 1); non-interactive selector
  selection requires explicit ids or `--yes` (exit 2 otherwise). Explicit asset
  ids, `--dry-run` and `--yes` do not prompt. `asset update --all` follows the
  same prompt/`--yes` rule.
- Catalog-provider preflight: for schema-2 requirements with
  `provided_by: catalog` (`piper_models`, `piper_streaming_models`,
  `rhvoice_data`, `espeak_data`,
  `espeak_ng_data`, `newfon_data`, `kadet_voices`), an
  already-installed healthy catalog asset can satisfy the requirement; during
  install, a staged asset inside the root satisfies it. `rhvoice`, classic
  `espeak` and `espeak-ng` therefore require catalog data if no usable
  system/user path is configured; piper and `piper-streaming` still accept
  user-supplied models.
  `newfon_data` is optional (`provided_by: [catalog, user]`): when configured
  as a user path, a `data` requirement must point to a directory (regular
  files are accepted only for `library` requirements).
- Asset downloads require a verified catalog signature; `--allow-unsigned`
  refuses (`refusing to install assets from an unsigned or unverified
  catalog`, exit 2). Archives are cached at
  `$XDG_CACHE_HOME/voicego/downloads/<sha256>` and size/SHA-256 are re-verified
  on every use (corrupted cache is a validation error, exit 3, until deleted
  manually). Downloads are not resumed; `--offline` uses only the verified
  catalog cache and cached artifacts.
- Assets install under their bound runtime root at the catalog `install_path`
  with a `.voicego-asset.json` marker:
  - `piper` binds to requirement root `requirement:piper_models` (effective
    `models_path` when set, otherwise `~/.local/share/voicego/models`), at
    `vits-piper-<id>`; `piper-streaming` binds to requirement root
    `requirement:piper_streaming_models` (effective `models_path` when set,
    otherwise `~/.local/share/voicego/models-streaming`), at
    `piper-streaming-<voice_id>`;
  - `rhvoice`, classic `espeak`, `espeak-ng` and `newfon` bind to root
    `engine_data` (`$XDG_DATA_HOME/voicego/engines/<engine>/data`), at
    `languages/Russian`, `voices/<slug>`, `espeak-data`, `espeak-ng-data`
    and `rulex` respectively. For those data/voice-data requirement kinds,
    runtime keys `data_path` and `voice_data_path` are seeded to that root
    when absent or blank/placeholder; the per-user plugin templates leave
    those keys commented out or omitted for that reason. The piper and
    `piper-streaming` binding root (`models_path`, a `model_dir` requirement)
    is seeded only when the key is absent: a fresh install keeps the template's
    `models_path = ""` (`key_present`), and an unresolved `~` root is skipped
    (`path_unresolved`).
    `espeak-ng` resolves `<voice_data_path>/espeak-ng-data`, and the `newfon`
    engine resolves `<data_path>/rulex/rulex.db` with an adjacent
    `rulex/locale/` lookup.
  The asset ledger is `$XDG_STATE_HOME/voicego/assets/<engine>.json` (schema 1,
  mode `0600`) and records the artifact/layout pin. States are `available`,
  `cached`, `staged`, `installed`, `modified`, `missing`, `unmanaged`,
  `conflict`, and `rolled_back`.
- An existing destination directory not owned by the ledger (including 2.7.x
  local model trees) is refused, and a managed tree modified after install is
  `modified` and requires `--force` to reinstall/update/remove (exit 5
  otherwise). `asset update` never applies seeds or edits runtime config;
  assets dropped from the catalog stay installed with a warning. `asset remove`
  refuses unmanaged trees; `--cascade` removes dependents; if a seeded runtime
  value still points into the removed tree, or the removed asset is the last
  healthy catalog provider for a requirement with no usable fallback, it
  warns/conflicts unless `--force`, and runtime config is not changed. `asset
  verify` checks ledger ownership, marker, tree digest, file count/size, config
  binding, and the recorded layout pin, and exits conflict (5) when
  verification fails.
- Seeds are one-time configedit edits for absent, blank or placeholder values
  (empty string, `/path/to/...`, `path/to/...`, or `<...>`); genuine existing
  user values are never overwritten, and update/reinstall never reapplies
  seeds. The binding-root key is seeded when absent; for `data`/`voice_data`
  requirement keys (`data_path`, `voice_data_path`) a blank or placeholder
  value is also replaced, while a present `model_dir` key (`models_path`,
  including the piper and piper-streaming templates' `models_path = ""`)
  keeps its value
  (`key_present`). A binding root containing an unresolved `~` is skipped
  (`path_unresolved`). The shipped piper and piper-streaming
  templates keep `models_path = ""` (empty, resolving to the default per-user
  models root) and leave `default_voice`/`default_language` commented out so
  the catalog model asset can seed them from the installed model when
  absent/replaceable. `initial_default` defaults to true for piper and
  piper-streaming models and RHVoice voices and seeds
  `default_voice`/`default_language` only when those
  keys are absent or replaceable
  (a template that already set a non-empty `default_voice` blocks the seed, and
  a name absent from the model/voice catalogue fails init); the RHVoice
  language asset has no seeds, classic `espeak-data` and `espeak-ng-data` add
  only the binding-root seed, and `newfon-rulex-data` adds only the `data_path`
  binding-root seed (no `use_rulex` seed). Runtime settings are always edited
  with `voicego ctl` or SSIP.
- `plugin info <engine>` and `plugin asset list <engine>` show catalog and
  managed assets with state, size, license metadata (`license`, `license_url`,
  `license_class`; displayed, never a blocking gate), chosen/rejected host
  artifacts, install options and seeds. `--dry-run` prints the plan without
  installing or downloading (catalog cache and `mutation.lock` may still be
  touched).

Current catalog assets:

- `piper`: `ru_RU-irina-medium` (recommended, `ru-RU`, ~67 MB,
  `license_class: unknown`, upstream `MODEL_CARD`) and `en_US-amy-low`
  (`en-US`, ~67 MB, not recommended), plus the 2.8-line additions
  `en_US-lessac-medium` (`en-US`, not recommended),
  `ru_RU-dmitri-medium` (`ru-RU`, not recommended) and
  `de_DE-thorsten-medium` (`de-DE`, not recommended) — all `license_class:
  unknown`, ~67 MB, asset version 1.1.0, format `tar.gz` (deterministically
  repacked `vits-piper-<id>/` layout), `host_requirements` os/arch `any`,
  `requires_plugin ">=1.1.0 <2.0.0"`. All come from the immutable
  `Ravino/voicego-engine-piper` `voicepacks-v1` release and recipe
  `piper-model-release-v1` (Option B: catalog URLs stay on the engine release;
  the two legacy `tar.bz2` `tts-models` descriptors are frozen and replaced).
  The three added models use the `universal` artifact variant; the two
  existing models keep `linux-amd64`.
- `piper-streaming`: five `piper_streaming_model` assets in the 2.8-line
  refresh, `piper-streaming-en_US-amy-low`,
  `piper-streaming-en_US-lessac-medium`, `piper-streaming-ru_RU-dmitri-medium`,
  `piper-streaming-de_DE-thorsten-medium` and
  `piper-streaming-ru_RU-irina-medium` (`ru_RU-irina-medium` recommended, the
  other four not recommended). Assets keep the Piper voice id and language
  unchanged, install at `piper-streaming-<voice_id>`, and ship
  `piper-streaming-<voice_id>-1.0.0.tar.gz` (`asset_version` 1.0.0, ~67.3 MB
  each, `min_voicego: 2.8.0`, `requires_plugin ">=1.0.0 <2.0.0"`,
  `license_class: unknown` inherited from the source model, artifact variant
  `data`, os/arch `any`). All come from the immutable
  `Ravino/voicego-engine-piper-streaming` `voicepacks-v1` release and recipe
  `piper-streaming-voice-pack-release-v1` (Option B: catalog URLs stay on the
  engine release; the frozen pre-1.1.0 `split-streaming-bundle-v1` recipe is
  dual-accepted). The `generic_tree` layout requires `encoder.onnx`,
  `decoder.onnx`, `tokens.txt`, `espeak-ng-data/`, `split.json` and
  `*.onnx.json` at the archive root and forbids `*.tar*`; the archive is a
  `.tar.gz` and its bytes are identical to the prior r5 package-set pins
  (including `en_US-lessac-medium` SHA-256 prefix `cc0e420a`, 67,357,314
  bytes).
- `rhvoice`: `rhvoice-lang-ru` (`language`, recommended, install path
  `languages/Russian`, license class `unknown`) plus 18 `voice` assets
  `rhvoice-voice-<slug>` (`voices/<slug>`; `irina` recommended, requires
  `rhvoice-lang-ru`). `rhvoice-voice-irina` is `CC-BY-NC-ND-4.0` (`nonfree`);
  other voices and the language data have license class `unknown` (displayed
  only). All come from the immutable
  `Ravino/voicego-engine-rhvoice` `voicepacks-v1` release and recipe
  `rhvoice-voice-pack-release-v1`; the frozen pre-1.1.0 recipe
  `rhvoice-data-build-v1` (RHVoice 1.18.5) remains dual-accepted. RHVoice
  English voices are not in the catalog (deferred: license uncertainty and
  pitch-mod gap).
- classic `espeak`: `espeak-data` 1.0.1 (`data`, recommended, install path
  `espeak-data`, `GPL-3.0-or-later`, `free`) from the immutable
  `Ravino/voicego-engine-espeak` `voicepacks-v1` release and recipe
  `espeak-voice-pack-release-v1`; the frozen pre-1.1.0 recipe
  `espeak-classic-data-build-v1` (Debian eSpeak 1.48.15+dfsg-4) remains
  dual-accepted.
- `espeak-ng`: `espeak-ng-data` (`data`, recommended, install path
  `espeak-ng-data`, `GPL-3.0-or-later`, `free`, `min_voicego: 2.8.1`) from
  eSpeak NG 1.52.0 and recipe `espeak-ng-data-build-v1`; it binds
  `voice_data_path` to the parent directory because the engine appends
  `espeak-ng-data`, and the `espeak_ng_data` validator requires the top-level
  `phondata`, `phonindex`, `phontab`, `phondata-manifest`, `intonations`,
  `*_dict` files and non-empty `voices/` while forbidding nested
  `espeak-ng-data/` or `espeak-data/` directories.
- `newfon`: optional `newfon-rulex-data` 0.5.0 (`data`, not recommended,
  install path `rulex`, `min_voicego: 2.8.1`, `requires_plugin ">=0.5.0
  <1.0.0"`) from Newfon source revision `d3e37c28` and recipe
  `newfon-rulex-data-build-v1`; it requires `rulex.db` and
  `locale/ru_RU.KOI8-R/LC_CTYPE`, forbids `lib/` and `*.so*`, and binds the
  `newfon_data` requirement to `data_path`.

Data asset build state: `scripts/build_rhvoice_voice_assets.py`,
`scripts/build_espeak_voice_assets.py`,
`scripts/build_piper_voice_assets.py` and
`scripts/build_piper_streaming_voice_assets.py` (thin stdlib verifiers for the
pinned external RHVoice/eSpeak/Piper/Piper Streaming `voicepacks-v1` releases;
`scripts/build_rhvoice_data_assets.py`,
`scripts/build_espeak_data_asset.py`, the old in-repo piper model recipe and
the frozen `scripts/piper_streaming_models.py` /
`contrib/build/smoke/build_piper_streaming_assets.sh` split pipeline are
frozen legacy),
`scripts/build_espeak_ng_data_asset.py` and
`scripts/build_newfon_data_asset.py` (`--input` required; never read host
system data implicitly; support `--out-dir`, `--manifest-out`,
`--asset-version`, `--source-url`, `--source-revision`, `--license-map`,
`--dry-run`; the legacy RHVoice builder also supports
`--language`/`--language-tag`/`--voices`; all reject ELF/native libraries)
produce deterministic archives and the build manifest consumed by
`--data-manifest ENGINE=PATH` (§8.3).
The frozen legacy `scripts/piper_streaming_models.py` (`split`, `qualify`,
`build`, `verify`, `package`, `package-set`) and
`contrib/build/smoke/build_piper_streaming_assets.sh` remain for older
`split-streaming-bundle-v1` builds; `split`/`qualify` need Python >= 3.12
with `onnx`, `onnxruntime` and `numpy`. They are catalog-build tooling and
never invoked by the engine at runtime.
`plugins/upstreams.lock.json` pins the
upstream inputs and expected outputs: 32 entries, 33 inputs, 103 expected
outputs, 0 `needs_pin` (the frozen `piper-streaming-source` entry stays at
source commit `d79a511d0639f14db1be335f91120f1d7111b5df`, and
`piper-streaming-engine` pins the external release commit
`8adf86c5dd7f75d0a996bac4d2c03aa025953a11`); `scripts/plugin_upstreams.py
validate --require-pinned`
passes, and `scripts/resolve_plugin_inputs.py data|native` resolves and
verifies inputs fail-closed (§8.3). License metadata (including
`CC-BY-NC-ND-4.0` `nonfree` for `rhvoice-voice-irina` and `unknown` for other
voices/language data) is displayed only and does not block publishing or
installation. Native engine bundles carry private libraries built in a
digest-pinned Debian 11 (glibc 2.31) container (per arch: `amd64` and `arm64`)
and audited by
`scripts/elf_audit.py` (§8.2). Catalog `library` assets, network voices and
`plugin ext` extension commands remain later phases (§9). The local legacy
`build_bundle.py`/`build_bundle_legacy.py` and `install-linux.sh` scripts for
classic espeak, RHVoice, piper and piper-streaming remain frozen for their
pre-1.1.0/pre-1.2.0 versions; espeak-ng
uses schema-2 `plugin.json`; piper, `newfon` and the other external engines
are built with `build_native.sh`/`build_bundle.py` from normalized engine
inputs (no local source installer for newfon and the other external engines),
and the catalog builds the schema-2 `newfon` 0.6.0 bundle. All install
into per-engine private `plugins/<engine>/` directories with bundled libraries
in `plugins/<engine>/lib/` and flat relative activation symlinks
`plugins/voicego-engine-<engine> -> <engine>/voicego-engine-<engine>` (no
shared `plugins/lib` overwrite). `make plugin-coexistence-test` checks
cross-engine coexistence in a scratch tree; `make espeak-install-test`,
`make rhvoice-install-test` and `make piper-install-test` run the installer
contract tests.

### 0.3 Verification, trust and key rotation

The catalog signature is checked against a trust key ring before any entry is
shown or installed. Trust keys are resolved in this order: an explicit trust
key file or trust-key environment variable (which replaces any embedded key),
then the key embedded in the CLI for the default catalog. `--allow-unsigned`
skips signature checks for local tests only and records such installs as
unsigned.

A trust-key file is a JSON regular file (at most 1 MiB; mode 0600 recommended)
holding one key, an array of keys, or `{"keys": [...]}`; each key has `key_id`
and `public_key` (PEM, hex, base64, or `ed25519:`-prefixed base64):

```json
{"key_id": "voicego-catalog-2026", "public_key": "<base64 ed25519 public key>"}
```

Explicit trust comes from `--trust-key FILE`, `VOICEGO_PLUGIN_TRUST_KEYS`
(JSON or colon-separated key files), or `VOICEGO_PLUGIN_INDEX_KEY`. Source
builds and builds made without the release linker variables embed a
placeholder (`voicego-project-placeholder`) and an empty key, so the default
catalog fails with exit 2 until explicit trust is supplied. A custom catalog
source always requires an explicit key; the embedded project key is never used
for custom sources.

Signatures carry a `key_id`; there is no expiry field or automatic rollover
(see §2 for the full trust model). Rotation is manual: generate a new
Ed25519 key pair with a new key id, ship a CLI build that embeds the new key
or distribute a trust file containing both keys, sign and publish the catalog
with the new key, then retire the old key. See §8.5 for the rotation
sequence.

### 0.4 Offline and custom catalogs

The default catalog is cached (with its verified signature) under
`$XDG_CACHE_HOME/voicego/catalog/` and downloaded bundles under
`$XDG_CACHE_HOME/voicego/downloads/<sha256>`. `--offline` uses only the
verified cached catalog and already-downloaded cached assets; it fails if a
requested asset is not cached.

Use a custom source with an explicit trust key:

```sh
voicego plugin search --index https://example.org/plugin-index-v2.json \
  --trust-key ~/.config/voicego/trust-keys.json
voicego plugin install espeak --index ./build/catalog/plugin-index-v2.json \
  --trust-key ~/.config/voicego/trust-keys.json
```

`--index URL|PATH` and `VOICEGO_PLUGIN_INDEX` override the default catalog.
Remote catalogs must be HTTPS (TLS 1.3 minimum; plain HTTP only for loopback
tests) and never redirect from HTTPS to HTTP; `file://` is accepted for local
indexes. A local `--index PATH` cannot be combined with `--offline`. Global
`--json`, `--quiet` and `--config` flags are listed in [`CLI.md`](CLI.md).

---

## 1. Catalog and bundle formats

### 1.1 Catalog (`plugin-index-v2.json`, schema 2)

The default catalog is the static release asset at:

```
https://github.com/Ravino/voicego/releases/download/plugin-catalog/plugin-index-v2.json
```

The release tag `plugin-catalog` is fixed. The catalog is a plain JSON file
with the signature beside it (`plugin-index-v2.json.sig`), signed over
`voicego-plugin-index-v2\n`; no GitHub API is used. The legacy
`plugin-index.json`/`.sig` (schema 1, domain `voicego-plugin-index-v1\n`) and
the legacy schema-1 bundle/sidecar assets are frozen for already shipped 2.7.x
clients; the current CLI has no schema-1 catalog reader. Catalogs are capped at 8 MiB and signatures at 256 KiB. Remote
fetches are HTTPS-only (TLS 1.3 minimum) with at most 5 redirects and a 30 s
timeout; plain HTTP is accepted only for loopback test hosts. An HTTPS-origin
fetch never redirects to plain HTTP, including a loopback URL
(`refusing redirect from HTTPS: ...`); loopback HTTP origins may keep
redirecting within the loopback/HTTPS policy. Asset URLs follow the same
policy: `file:` URLs are rejected in remote catalogs and accepted only in a
local `--index`/`VOICEGO_PLUGIN_INDEX` catalog, where they must be
`file:///absolute/path` with no host, query, or fragment.

Catalog schema 2 fields (abbreviated):

```json
{
  "schema_version": 2,
  "asset_contract_version": 1,
  "requires_manifest_schema": 2,
  "generated_at": "2026-12-22T12:00:00Z",
  "plugins": {
    "piper": {
      "engine": "piper",
      "display_name": "Piper (sherpa-onnx)",
      "description": "...",
      "source_repo": "https://github.com/Ravino/voicego",
      "publisher_key": "",
      "tags": ["piper"],
      "versions": {
        "1.1.0": {
          "plugin_version": "1.1.0",
          "engine_protocol": {"major": 1, "min_minor": 0},
          "min_voicego": "2.8.0",
          "voices": {"mode": "dynamic"},
          "config_schema": {},
          "assets": [
            {
              "variant": "linux-amd64",
              "os": "linux",
              "arch": "amd64",
              "url": "https://github.com/Ravino/voicego/releases/download/plugin-catalog/piper-1.1.0-linux-amd64.tar.gz",
              "sha256": "<64 lowercase hex>",
              "size": 1234567,
              "format": "tar.gz"
            }
          ]
        }
      },
      "assets": [
        {
          "id": "ru_RU-irina-medium",
          "kind": "model",
          "asset_version": "1.0.0",
          "requires_plugin": ">=1.1.0 <2.0.0",
          "min_voicego": "2.8.0",
          "display_name": "Russian (Irina, medium)",
          "language": "ru-RU",
          "voice": "ru_RU-irina-medium",
          "recommended": true,
          "license": "See upstream MODEL_CARD ...",
          "license_url": "https://huggingface.co/.../MODEL_CARD",
          "license_class": "unknown",
          "source_url": "https://github.com/k2-fsa/sherpa-onnx/releases/tag/tts-models",
          "source_revision": "tts-models",
          "build_recipe": "download-upstream-archive-v1",
          "install_path": "vits-piper-ru_RU-irina-medium",
          "artifacts": [
            {
              "variant": "linux-amd64",
              "os": "linux",
              "arch": "amd64",
              "url": "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-piper-ru_RU-irina-medium.tar.bz2",
              "sha256": "<64 lowercase hex>",
              "size": 67153308,
              "format": "tar.bz2",
              "host_requirements": {"os": "any", "arch": "any"}
            }
          ]
        }
      ]
    }
  }
}
```

- `schema_version` must be `2`, `asset_contract_version` must be `1`, and
  `requires_manifest_schema` must be `2`. In the schema-2 catalog produced by
  the 2.8 build, `piper`, `piper-streaming` 1.0.0, `rhvoice`, classic `espeak`
  and `espeak-ng` versions
  resolve to schema-2 manifests with catalog assets. `granit` 1.0.0 is a
  schema-2 pilot (`min_voicego: 2.8.1`) with bundled dictionaries and three
  recommended Miron voice data assets (`granit-voice-miron16ct`,
  `granit-voice-miron16`, `granit-voice-miron11`); in the published
  2.8-line refresh `newfon` 0.5.0 is a schema-2 binary-only bundle with an
  optional `newfon-rulex-data` asset, and `newfon` 0.4.0 is no longer emitted.
  The earlier v2.8.0 catalog shipped `newfon` 0.4.0 as an asset-less schema-1
  bundle.
- `plugins` is keyed by engine name; `versions` is keyed by plugin version,
  and plugin-level `assets` holds the asset descriptors exposed to the CLI.
  Version-level `assets` are the engine bundle artifacts (required `variant`,
  `os`, `arch`, `url`, `sha256`, `size`, `format`); descriptor `artifacts` are
  the asset payloads (`tar.gz` or `tar.bz2`).
- Each asset descriptor has `id`, `kind`, `asset_version`, `requires_plugin`
  (semver range), `min_voicego`, `display_name`, `description`, `language`,
  `voice`, `recommended`, `tags`, `license`, `license_url`, `license_class`,
  `source_url`, `source_revision`, `build_recipe`, `requires`, `conflicts`,
  `replaces`, `install_path`, and `artifacts`. `id` is unique within the
  plugin; `kind` must match an asset kind declared by the plugin's schema-2
  manifest; `requires_plugin`/`min_voicego` must match the target plugin
  version. Descriptors carry no runtime or executable policy: fields such as
  `runtime_config`, `config_schema`, `install_options`, `seeds`, `options`,
  `runtime_key`, `secret`, `commands`, `hooks`, `scripts`, or `env` are
  rejected.
- Each artifact carries `host_requirements` (`os`, `arch`, optional `libc`
  `{type, min_version}`, `glibcxx_max`, `kernel_min`, and `bundled_libs`).
  For native bundle artifacts `host_requirements` is mandatory, `glibcxx_max`
  may be `null` when unused, and `bundled_libs` records the private libraries
  shipped under `lib/` (the catalog builder requires the sidecar and fails
  closed when a version bundle lacks it); data assets with `os`/`arch` `any`
  may declare only `os`/`arch`. The pure-Go host probe selects the oldest
  matching compatible artifact deterministically and reports chosen/rejected
  candidates with reasons; a host mismatch fails closed. Piper model artifacts
  declare `os`/`arch` `any`; the three models added in the 2.8-line refresh use
  the `universal` variant, while the two existing models keep `linux-amd64`;
  `piper-streaming` model artifacts declare `os`/`arch` `any` and use the
  `data` variant.
- Version entries also carry optional additive provenance/license metadata
  (`license`, `license_url`, `license_class`, `source_url`, `source_revision`,
  `build_recipe`, `size`), displayed by info/install and never used as a gate.
  Existing schema-2 readers ignore unknown additive fields; schema-2
  `plugin-index-v2.json` remains the only index read by the 2.8 CLI.
- `license`, `license_url`, and `license_class` are required descriptor
  metadata shown by search/info/list/install; they are informational and never
  block selection, installation, or recommendation (`unknown` and non-free
  assets are installable).
- `publisher_key` is optional per plugin; when present it must parse as an
  Ed25519 public key (PEM, hex, base64, or `ed25519:`-prefixed base64; an
  invalid value fails catalog validation with exit 3) and pins bundle
  verification for that plugin (§2).
- Each version key is a semantic version; `plugin_version` is required,
  non-blank, semantic-version valid, and semver-equivalent to its version key
  (`1.0.0+build1` is equivalent to `1.0.0`).
- Each bundle artifact requires `variant`, `os`, and `arch`; `(variant, os,
  arch)` must be unique within a version, `url` must pass the URL policy
  above, `sha256` must be 64 hex digits, and `size` must be positive.
- Version compatibility is checked against `engine_protocol` (major 1,
  `min_minor` no greater than the host's protocol minor) and `min_voicego`.
- `SelectAsset` chooses the newest compatible version (or an explicit
  `@version`/`--version`) and a matching `os`/`arch` bundle artifact.
  `--variant` selects a named variant; otherwise the highest-ranked matching
  artifact is used. Unknown asset `format` values do not replace `.tar.gz`
  bundles. Entries incompatible with the running voicego are filtered from
  search and install and reported as warnings when relevant.

`voicego plugin` caches the verified catalog under
`$XDG_CACHE_HOME/voicego/catalog/plugin-index-v2.json` with its `.sig`. If a
network fetch fails, a verified cached copy is used with a warning; `--offline`
never touches the network and requires a verified cache.

### 1.2 Bundle manifest (`plugin.json`, schema 1 and 2)

A bundle is a flat `.tar.gz` containing `plugin.json`, optional
`plugin.json.sig`, and the files listed in `plugin.json`. The manifest is at
most 1 MiB; signature files at most 256 KiB. Contained metadata and template
reads (`plugin.json`, signatures, config templates, configs, and drop-in
inspection) are also capped at 1 MiB per regular file and do not follow
symlinks. Schema 1 is decoded leniently (unknown fields ignored) and remains
valid only for asset-less bundles; it must not declare `runtime_config` or
`assets`. Schema 2 rejects unknown fields strictly, requires `runtime_config`
and `assets`, and rejects `config_schema`. Structural validation rejects
malformed or trailing JSON and any `schema_version` other than `1` or `2`.

Required and common fields:

| Field | Meaning |
|---|---|
| `schema_version` | `1` (asset-less, lenient) or `2` (assets, strict). |
| `engine` | Engine name, `[A-Za-z0-9][A-Za-z0-9._-]*`, at most 64 bytes; the binary must be named `voicego-engine-<engine>`. |
| `plugin_version` | Semantic version (`MAJOR.MINOR.PATCH`, optional prerelease/build). |
| `display_name`, `description`, `publisher`, `tags` | Human-facing metadata. |
| `source.url` (`revision` optional) | Required provenance URL. |
| `engine_defaults.load` | `eager` or `lazy` (default behavior is host default eager). |
| `engine_defaults.config_template` | Optional relative path to a `0644` file listed in `files`; used to seed the user config. |
| `compatibility.engine_protocol` | Required `{major, min_minor}`; major must be `1`, `min_minor` must be supported by the host. |
| `compatibility.min_voicego` | Required semantic version; installs are refused below it. |
| `runtime.requirements` | Optional preflight list (§1.3). |
| `runtime.model_requirements` | Legacy schema-1 extension point only; schema-2 plugins declare assets instead. |
| `files` | Non-empty map of relative path to `{sha256, size, mode}`. |
| `voices` | Optional `{mode, items}` where `mode` is `dynamic` or `enumerated`. |
| `config_schema` | Schema-1 only: optional schema-1 configuration schema used for editing and validation; rejected in schema 2. |
| `runtime_config` | Schema-2 required: schema-1 configuration schema of runtime parameters; asset seeds may only target its declared keys. |
| `assets` | Schema-2 required: `{contract_version: 1, kinds: {...}}` asset kind declarations. |

Schema-2 asset kinds (`assets.kinds.<name>`) declare:

- `class` (`data` or `library`), `display.singular`/`display.plural`;
- `binding`: `requirement` (a requirement id from `runtime.requirements`),
  `runtime_key` (config key under `runtime_config`), `root`
  (`requirement` or `engine_data`), and `path_policy` (`component` or
  `relative`);
- `layout`: allowlisted `validator` (`generic_tree`, `piper_vits`,
  `rhvoice_data`, `espeak_data`, or `espeak_ng_data`) plus optional
  `required`/`forbidden` path globs. `espeak_ng_data` requires the top-level
  eSpeak NG data files (`phondata`, `phonindex`, `phontab`,
  `phondata-manifest`, `intonations`, `*_dict`) and a non-empty `voices/`
  directory, and forbids nested `espeak-ng-data/` or `espeak-data/`
  directories; the newfon Rulex data asset uses `generic_tree` with required
  `rulex.db` and `locale/ru_RU.KOI8-R/LC_CTYPE` and forbidden `lib/` and
  `*.so*`; `piper-streaming` model assets use `generic_tree` with required
  `encoder.onnx`, `decoder.onnx`, `tokens.txt`, `espeak-ng-data/`, `split.json`
  and `*.onnx.json`, and forbidden `*.tar*`;
- optional `install_options`: a bounded data-only schema (scalar `string`,
  `bool`, `int`, `number`; `enum`, `enum_source: "artifacts.variant"`,
  `pattern`, bounds, `default`; secret/command/path-like names rejected);
- optional `seeds`: one-time config seed rules (`runtime_key`, `value_from`
  such as `asset.*`, `install_option.*`, or `literal*`, optional
  `only_if_option`/`only_if_value`).

`files` rules:

- Paths must be canonical relative POSIX paths. Every entry needs a 32-byte
  SHA-256 hex digest, a non-negative size, and mode `0644` or `0755` only.
- The engine binary `voicego-engine-<engine>` is required and must be `0755`.
- At least one non-empty `LICENSE.txt` or `*-LICENSE.txt` is required.
- `plugin.json` and `plugin.json.sig` must not be listed in `files`.
- File sizes are capped at 2 GiB per file and 2 GiB total extracted size.
- `voices` is advisory metadata for `info`/listings and never served over SSIP;
  the engine's `ListVoices` catalog remains authoritative. Voice uniqueness is
  language-scoped per ADR-0018: duplicate names are legal across different
  canonical BCP-47 language tags, but a duplicate `(canonical language, exact
  name)` is a conformance error. See [`PLUGIN_DEV.md`](PLUGIN_DEV.md).

### 1.3 Runtime requirements and asset binding

`runtime.requirements` entries have `id`, `kind`, `provided_by`, and optional
fields:

- `kind`: `library`, `data_dir`, or `model_dir` in schema 1; schema 2 also
  allows `voice_data` (language, voice or `espeak-data`/`espeak-ng-data`
  payloads) and `data` (general data payloads such as Newfon's Rulex database).
- `provided_by`: one or more of `system`, `bundled`, `user`; schema 2 also
  allows `catalog` to declare that a catalog asset can satisfy the requirement
  (an installed healthy catalog asset or a staged asset during install
  satisfies preflight, and the asset binding root is seeded into the config
  when its key is absent, and for `data`/`voice_data` requirement keys also
  when its value is blank or a placeholder; a present `model_dir` key such as
  `models_path` is kept, and an unresolved `~` root is skipped).
- `bundled_path`: relative path inside the bundle when `bundled` is allowed;
  the file must be listed in `files`.
- `soname`: library filename checked against `LD_LIBRARY_PATH`, `/usr/local/lib`,
  `/usr/lib`, `/usr/lib64`, `/lib`, `/lib64`, and the Debian multiarch
  directories. Versioned symlinks to regular files are accepted.
- `config_key`, `default`, `bundled_path`: candidate paths checked for
  `user`/`system` requirements; the engine config TOML key takes precedence
  over `default`, then `bundled_path`. `~/` expands through `HOME`.
- `system_packages` (map of distro to package hint), `hint_url`,
  `optional`, `format`, `size_hint`, `license_url`.

`piper-streaming` declares bundled libraries `piper_streaming_libespeak_ng`
and `piper_streaming_libonnxruntime` and a required `model_dir` requirement
`piper_streaming_models` (`config_key = "models_path"`, default
`~/.local/share/voicego/models-streaming`, provided by `catalog` and `user`).

Preflight runs before installation writes and never invokes package managers.
A missing required dependency fails with exit 4 and prints the package/URL
hints; optional missing entries are reported only. `model_dir` checks that the
directory exists and is non-empty (or that a managed/catalog asset lies within
it during install). `data_dir` and `data` check that the configured path is a
directory; regular files are accepted only for `library` requirements (a
regular file at a data/model path is rejected as unsatisfied). `voice_data`
requirements (`rhvoice_data` for RHVoice, `espeak_data` for classic espeak,
`espeak_ng_data` for eSpeak NG) and the `data` requirement (`newfon_data`,
optional) are satisfied by a system/user path or by a
healthy installed catalog asset, and by a staged asset during its own install;
`catalog` providers are passed to preflight explicitly. `espeak_ng_data` is
required and provided by `system`, `user`, and `catalog`; `newfon_data` is
optional and provided by `catalog` and `user` (`catalog` only when
`newfon-rulex-data` is selected explicitly). Seed rules replace absent, blank
or placeholder config values (for example empty `voice_data_path` or `data_path`
templates) and never overwrite a genuine user value; binding-root seeds
replace blank/placeholder values only for data/voice-data requirement keys,
so a present model path (`models_path`) keeps the template value.

Schema-2 manifests bind asset kinds to these requirements (`assets.kinds.*.binding`):
the catalog supplies downloadable descriptors, while the manifest supplies the
runtime binding, install options, validators, and seed rules. Secrets,
commands, hooks, scripts, and arbitrary runtime keys are not part of the asset
contract. The bundle builder never downloads assets; the CLI does so only
through the verified catalog with user consent (§0.2).

---

## 2. Trust model

Catalog and manifest signatures use ed25519 over domain-separated bytes:

- Catalog signature domain: `voicego-plugin-index-v2\n` for
  `plugin-index-v2.json`. The legacy domain `voicego-plugin-index-v1\n` is
  frozen for shipped 2.7.x clients verifying `plugin-index.json`; the current
  CLI never uses it to verify the v2 catalog.
- Bundle manifest signature domain: `voicego-plugin-manifest-v1\n` (unchanged
  for schema-1 and schema-2 manifests).

A signature file is normally a JSON envelope:

```json
{
  "schema_version": 1,
  "key_id": "voicego-project",
  "sig": "<base64 ed25519 signature>"
}
```

`sig` is canonical; `signature` is accepted as an alias. A bare base64
signature is accepted only with a wildcard trusted key. The exact signed bytes
are the catalog or manifest file bytes; signing does not canonicalize JSON.

Trusted keys are resolved in this order for catalog verification:

1. `--trust-key FILE` and the `VOICEGO_PLUGIN_TRUST_KEYS` /
   `VOICEGO_PLUGIN_INDEX_KEY` environment variables. Explicit keys replace
   embedded project keys.
2. Embedded project keys for the default catalog.
3. No keys with `--allow-unsigned`.

The source default is an empty placeholder (`EmbeddedKeyID =
"voicego-project-placeholder"`, `EmbeddedPublicKeyB64 = ""`): **no production
signing key is present in this repository**. Release builds inject the project
Ed25519 **public** key at build time with Go linker flags:

```sh
go build -ldflags "\
  -X voicego/internal/pluginmgr.EmbeddedKeyID=<key_id> \
  -X voicego/internal/pluginmgr.EmbeddedPublicKeyB64=<base64-or-hex-public-key>" \
  ./cmd/voicego
```

The Go variables are mutable solely so `-X` can set them. `make voicego-cli`
accepts `PLUGIN_TRUST_KEY_ID` and `PLUGIN_TRUST_KEY_B64`;
`scripts/build_release.sh` reads the same environment variables (defaults:
ID `voicego-project-placeholder`, empty key), rejects values containing
whitespace with exit 2, and expects a single base64 or hex public-key token.
The release workflow forwards the optional repository variables
`VOICEGO_PLUGIN_TRUST_KEY_ID` and `VOICEGO_PLUGIN_TRUST_KEY_B64` to those
environment variables. Only public-key material belongs in these values:
never commit a private key, store one in repository variables, or pass one to
a build.

An unset or invalid embedded key leaves the trust ring empty. Consequently an
unconfigured build using the default catalog fails with an actionable usage
error (exit 2: `no project trust key is embedded in this build for the
default catalog; ...`) unless `--trust-key FILE`, a trust-key environment
variable, or explicit `--allow-unsigned` is given. Use a release build or pass
an explicit trust key to install from the default catalog.

Custom catalog sources (`--index` or `VOICEGO_PLUGIN_INDEX`) always require an
explicit trust key unless `--allow-unsigned` is given. A custom source never
uses embedded project keys. An invalid signature, unknown key, or expired
policy is a verification failure (exit 3); `--allow-unsigned` permits a
missing signature, never an invalid one.

Trust key JSON accepts a single `{"key_id": "...", "public_key": "..."}`
object, an array of such entries, or `{"keys": [...]}`. `public_key` accepts
PEM (PKIX ed25519), hex, base64, or `ed25519:`-prefixed base64; `key` is an
alias for `public_key`. Trust key files must be regular, at most 1 MiB, and
should be mode `0600`.

Environment variables:

- `VOICEGO_PLUGIN_TRUST_KEYS`: JSON key data or a colon-separated list of key
  files.
- `VOICEGO_PLUGIN_INDEX_KEY`: one public key, optionally `key_id:key`.
- `VOICEGO_PLUGIN_INDEX`: alternate catalog URL or path.

`publisher_key` is optional per catalog plugin; when present it must be a
valid Ed25519 public key (same encodings as trust keys; an invalid value fails
catalog validation with exit 3) and the downloaded bundle must verify under
that publisher key rather than the catalog trust ring. When absent, the bundle
is verified under the local trust ring. `--allow-unsigned` permits an unsigned
bundle explicitly and prompts on a TTY unless `--yes` or `--dry-run` is used
(prompt default No); non-interactive invocations proceed without prompting.

---

## 3. Offline and local installation

```sh
# Signed bundle produced by a publisher or release pipeline
voicego plugin install --file ./espeak-1.0.2-linux-amd64.tar.gz \
  --trust-key ~/.config/voicego/trust-keys.json

# Local test bundle; asks for confirmation on a TTY
voicego plugin install --file ./espeak-test.tar.gz --allow-unsigned

# Catalog install pinned to a version and variant
voicego plugin install espeak@1.0.2 --variant linux-amd64 --trust-key keys.json

# Verified cache only (no network)
voicego plugin search --offline
voicego plugin install espeak --offline --trust-key keys.json
```

`--file` requires an absolute or relative local `.tar.gz` path and cannot be
combined with a plugin name. Bundle downloads and inspected local files are
checked against the catalog/manifest hash and size before extraction. Catalog
asset downloads stream into a unique per-download temporary file
(`.<sha256>.*.part`) in the download cache, are verified for SHA-256 and size,
fsynced, and atomically renamed to `<sha256>`; a corrupt regular cache entry is
atomically replaced, not deleted. Local catalog assets are opened without
following symlinks and must be regular files.

---

## 4. Safe archive layout and extraction

Engine bundles are single-member `.tar.gz` archives; catalog assets may be
`.tar.gz` or `.tar.bz2` (piper models are `.tar.bz2`; `piper-streaming`
models are `.tar.gz`). Trailing compressed or
tar bytes, corrupt streams, and additional gzip members are rejected. Bundles
and assets may contain regular files and explicit directories only:

- Links, devices, FIFOs, and files with special mode bits are rejected.
- Paths must be canonical relative POSIX paths: no absolute paths, `.`/`..`
  components, empty or duplicate separators, backslashes, NULs, components
  over 255 bytes, or paths over 1024 bytes.
- Duplicate entries and file/directory conflicts are rejected.
- Limits: bundles allow at most 4096 files, 2 GiB per file, 2 GiB extracted,
  and 256 MiB compressed; asset archives allow 2 GiB per file, 2 GiB
  extracted, and 2 GiB compressed (same file-count cap). Contained metadata and
  template reads (manifest, signatures, config templates, configs, drop-ins)
  are capped at 1 MiB and reject symlinks even though archive payload files
  may be larger.
- File modes are limited to `0644` and `0755`; directory modes to `0755` and
  `0700`.
- Every extracted bundle file must be listed in `plugin.json`; unlisted files
  and metadata files are rejected during extraction. Manifest file hashes,
  sizes, and modes are verified before the files are made visible. Asset
  archives are verified by catalog SHA-256/size, safe extraction, the kind's
  layout validator, and the recorded tree digest.
- Structural failures are validation errors (exit 3); extraction writes
  private files with `O_EXCL|O_NOFOLLOW` and verifies them before use.

Legacy bundles that contain a legacy `manifest.json` layout are not accepted
by `voicego plugin install --file`; use the schema-1 or schema-2 `plugin.json`
bundle format described above. Compression other than gzip (bundles) or
gzip/bzip2 (assets) is not supported; zstd is not supported.

---

## 5. User filesystem layout

The `voicego` CLI resolves XDG paths from the environment. Relative or `/`
XDG values fall back to `HOME/.config`, `HOME/.local/share`,
`HOME/.local/state`, and `HOME/.cache`; `HOME` must be absolute and non-root.

| Path | Purpose |
|---|---|
| `$XDG_DATA_HOME/voicego/plugins/<engine>/<version>/` | Immutable installed bundle files (managed `voicego plugin install`). |
| `$XDG_DATA_HOME/voicego/plugins/voicego-engine-<engine>` | Relative flat activation symlink to the active binary (`<engine>/<version>/voicego-engine-<engine>` for managed installs; `<engine>/voicego-engine-<engine>` for the legacy installers). |
| `$XDG_DATA_HOME/voicego/plugins/<engine>/lib/` | Private bundled libraries for legacy schema-2 installers (managed installs keep `lib/` inside the version directory). |
| `$XDG_DATA_HOME/voicego/plugins/.staging/` | Private staging area during transactions. |
| `$XDG_DATA_HOME/voicego/plugins/.trash/` | Removed/old version directories awaiting cleanup. |
| `$XDG_CONFIG_HOME/voicego/engines/<engine>.toml` | Seeded engine config; created from the bundle template if absent and never overwritten. |
| `$XDG_CONFIG_HOME/voicego/engines.d/<engine>.toml` | Plugin-managed drop-in containing one enabled `[[engines.engine]]` stanza. |
| `$XDG_STATE_HOME/voicego/plugins/<engine>.json` | Plugin ledger (schema 1, mode `0600`). |
| `$XDG_STATE_HOME/voicego/assets/<engine>.json` | Asset ledger (schema 1, mode `0600`): installed asset entries, artifact/host selection, install options, binding, tree digest, file counts/sizes, license metadata, seeded values, install time. |
| `<bound_root>/<install_path>/` | Installed asset tree with a `.voicego-asset.json` marker. Piper models use `<models_path>/vits-piper-<id>/` (default root `~/.local/share/voicego/models`); `piper-streaming` models use `<models_path>/piper-streaming-<voice_id>/` (default root `~/.local/share/voicego/models-streaming`); RHVoice and classic espeak use `$XDG_DATA_HOME/voicego/engines/<engine>/data/<install_path>/` (`languages/Russian`, `voices/<slug>`, `espeak-data`). |
| `$XDG_STATE_HOME/voicego/models/`, `.voicego-model.json` | Legacy 2.7.x model ledger/marker; not read or written by the current CLI. Existing trees are reported `unmanaged` and must be removed or moved manually. |
| `$XDG_STATE_HOME/voicego/plugin-journal.json` | In-flight plugin transaction journal (schema 1, mode `0600`). |
| `$XDG_STATE_HOME/voicego/ctl-journal.json` | Config-edit transaction journal. |
| `$XDG_STATE_HOME/voicego/backups/` | Config backups and rollback data. |
| `$XDG_STATE_HOME/voicego/mutation.lock` | Shared flock serializing config edits and plugin mutations. |
| `$XDG_STATE_HOME/voicego/tmp/` | Temporary files for editor/save workflows. |
| `$XDG_STATE_HOME/voicego/runtime.json` | Daemon runtime state when `$XDG_RUNTIME_DIR` is unavailable (otherwise `$XDG_RUNTIME_DIR/voicego/runtime.json`). |
| `$XDG_CACHE_HOME/voicego/catalog/` | Verified catalog cache and signature. |
| `$XDG_CACHE_HOME/voicego/downloads/` | Verified plugin and catalog-model asset downloads keyed by SHA-256. |
| `$XDG_CACHE_HOME/voicego/tmp/` | Private staging trees for plugin install, asset extraction and previews (removed on success/failure). An explicit absolute `TMPDIR` is honored when usable; otherwise staging stays under the XDG cache instead of shared `/tmp`. |

`voicego plugin` refuses to run as root. The root policy for `voicego ctl` is
described in [`CLI.md`](CLI.md).

The plugin manager chooses the root config in this order: explicit
`--config`/`VOICEGO_CONFIG`; readable `$XDG_CONFIG_HOME/voicego/voicego.toml`;
readable `/etc/voicego/voicego.toml`; otherwise the user path (which must exist
for a mutation). The root config is not required to live under `$HOME` when an
explicit path is used.

### Managed drop-in and seeded config

Install writes a managed drop-in at
`$XDG_CONFIG_HOME/voicego/engines.d/<engine>.toml` with a header naming the
installed version and removal command. It contains one enabled stanza, the
manifest's load mode (`eager` or `lazy`), `validate = "warn"`, and the engine
config path when the engine uses one. Root-config entries for the same engine
override this drop-in; a shadowed drop-in produces a host warning.

The engine config is seeded once from `engine_defaults.config_template` if it
does not exist. Existing user config is never overwritten. Asset seeds are a
separate one-time event: configedit inserts absent keys or replaces blank or
placeholder values (empty string, `/path/to/...`, `path/to/...`, `<...>`),
records the seeded values in the asset ledger, and never overwrites a genuine
existing runtime value. Binding-root seeds replace blank or placeholder values
only for `data`/`data_dir`/`voice_data` requirement keys (`data_path`,
`voice_data_path`); a present model path such as the template's
`models_path = ""` is left untouched (`key_present`), and an unresolved `~`
binding root is skipped (`path_unresolved`). `info` reports whether the drop-in or config was modified outside plugin
management. External modification is a conflict for `update`/`remove` unless
explicitly forced.

---

## 6. Transactions, recovery, rollback, and removal

Mutations take the shared `mutation.lock` flock (5 s default wait) before
reading the ledger or touching config. A busy lock is reported as exit 5.
Operations stage files privately, update the ledger and journal, atomically
switch the activation symlink and drop-in, and clean up trash after commit.
The journal records `STAGED`, `ACTIVATING`, and `FINALIZING` states with
before/after file and ledger details. On the next mutating command, recovery
reconciles an interrupted journal forward or rolls it back according to the
recorded state; divergence from recorded file hashes refuses unsafe recovery.

Ledger schema 1 records `schema_version`, `engine`, `active`, `previous`,
`versions` (variant, signed flag, key id, source URL/SHA-256/size/repo,
install time, file hashes, manifest SHA-256), drop-in path/hash, config
path/seeding state/hash at install, and status (`active`, `pending`, `broken`).
Version directories are immutable; updates keep the previous version for
`rollback`.

Commands:

- `voicego plugin update [<name>...] [--all] [--check] [--version V]` updates
  one or more installed plugins to the newest compatible catalog version (or a
  requested version). `--all` cannot be combined with explicit names, and
  `--version` requires a single plugin name and is rejected with `--all` or
  multiple names (usage error, exit 2). Failures in a batch do not stop
  remaining plugins; the first failing exit code is returned. `--check`
  reports updates without applying them.
- `voicego plugin rollback <name>` switches `active` back to the recorded
  `previous` version after verifying the activation symlink, version directory,
  ledger hashes, config schema compatibility, and conformance. It requires a
  distinct previous version and swaps `active`/`previous` with journal
  compensation on failure.
- `voicego plugin remove <name> [--purge [--asset ID]... [--all-assets] [--asset-kind K] [--no-assets] [--force]]`
  removes the managed drop-in and version directories, retaining the config and
  installed assets by default. `--purge` removes plugin state and managed
  assets (filtered by the asset selection; `--no-assets` keeps assets;
  `--install-option` is rejected) and keeps the runtime engine config for
  schema-2 plugins and any plugin with an asset ledger, printing a warning;
  only an unchanged config of a legacy asset-less schema-1 plugin can be
  deleted (a modified legacy config conflicts unless `--force`). Purge warns
  about removing a still-seeded asset or the last healthy catalog provider for
  a requirement; `--force` allows it without editing runtime config. Modified
  drop-ins conflict unless `--force`; removal moves version directories to
  `.trash/`. `--purge` on a TTY prompts (default No); non-interactively it
  requires `--yes` or `--force`. `uninstall` is an alias for `remove`.
  Unmanaged trees (including 2.7.x local model trees) are left in place.
- `voicego plugin asset list|install|update|remove|verify <engine>` manages
  managed asset trees and the asset ledger (§0.2); its mutations use the same
  `mutation.lock`, journaled staging, seeding transaction, and auto-reload
  rules. `update` and `remove --purge` join asset changes into the plugin
  transaction journal so plugin and assets commit or roll back together.
- `--dry-run` prints the plan (version directory, symlink target, drop-in,
  config and asset actions, seeds, trash directory, host/requirement checks)
  without installing or downloading; the catalog cache and `mutation.lock` may
  still be touched.
- Fresh installs of schema-2 asset plugins (`piper`, `piper-streaming`,
  `rhvoice`, classic `espeak`, `espeak-ng`) join the plugin and asset phases
  into one journaled transaction:
  the fresh-install journal is held until the asset phase completes, asset
  failures roll back the plugin install, and auto-reload runs once after the
  combined plugin+asset commit (batching changes into a single reload).
  `plugin update` changes the engine bundle only by default;
  `--refresh-assets` also refreshes assets without reapplying seeds or editing
  runtime config.

---

## 7. Conformance and auto-reload

Install, update, and rollback validate the seeded/existing engine config
against the manifest `runtime_config` (schema 2) or `config_schema` (schema 1)
(`lint.ValidateEngineConfig`; failures are exit 3), preflight
`runtime.requirements` (exit 4 on missing required items), and run the
black-box conformance suite (`enginetest.CheckBinaryContext`, default 60 s
timeout) against the staged binary. Conformance checks the binary basename,
`VOICEGO_PLUGIN_CONFIG` handling, handshake/catalog contract, including
language-scoped voice uniqueness. Synthesize probe phrases are language-aware:
`ru*` languages use Cyrillic probes (`Проверка синтеза речи`) and other
languages keep the English probes (`CheckOptions.ProbeText` overrides them),
so Russian-only native engines pass install-time conformance without
`--no-check`. `--no-check` skips the conformance run but still performs file
preflight; a preflight failure is exit 4. Asset installs
preflight host requirements and the bound runtime root (an installed healthy
catalog asset or a staged asset inside the root satisfies a `catalog`-provided
requirement), validate the staged tree with the kind's layout validator, and
record the artifact/layout pin in the asset ledger; verification later checks
that pin and the manifest kind/binding (`asset verify` treats layout or binding
mismatches as fatal, and warns if runtime config points away from the bound
`engine_data` root). Conformance accepts a staged model/data tree inside the
configured root; a fresh plugin+asset install reloads the daemon once after
both are committed.

Local/offline bundles can be signed with `scripts/plugin_bundle_sign.py`
(Ed25519 over `voicego-plugin-manifest-v1\n` + `plugin.json`, envelope in
`plugin.json.sig`):

```sh
python3 scripts/plugin_bundle_sign.py keygen \
  --key ~/.config/voicego/trust/local-signing.key \
  --pub ~/.config/voicego/trust/local-trust.pub --key-id voicego-local-2026
python3 scripts/plugin_bundle_sign.py verify-manifest \
  --manifest build/<engine>-plugin/plugin.json \
  --sig build/<engine>-plugin/plugin.json.sig \
  --pub ~/.config/voicego/trust/local-trust.pub
voicego plugin install --file build/<engine>-plugin/voicego-engine-<engine>-<version>-linux-amd64.tar.gz \
  --trust-key ~/.config/voicego/trust/local-trust.pub
```

The private key is mode `0600` and stays outside the repo; the trust file is a
regular JSON public-key file accepted by `--trust-key` and
`VOICEGO_PLUGIN_TRUST_KEYS`. To untrust, delete the trust file (and private
key if discarded) and omit `--trust-key`; installed plugins remain until
removed. Rotate by running `keygen --force`, re-signing bundles and replacing
the trust file. The Granit external-engine bundle also builds for `arm64`
with `make granit-bundle-arm64` (pinned `aarch64` staticlib input,
`aarch64-linux-gnu-gcc`, staging under `<OUT>/arm64`, signed tarball
`<OUT>/voicego-engine-granit-<version>-linux-arm64.tar.gz`); verify with
`file`/`readelf` and qemu-aarch64 conformance when available.

After a successful mutation, `voicego plugin` may notify a verified running
`voicegod` by sending `SIGHUP` directly (never through systemd or process-name
signals). It only does so when `runtime.json` verifies the process identity and
config path, and when the change affects the daemon: a changed drop-in
directory is in `loaded_dropin_dirs`, a changed plugin search/root entry is in
`search_dirs`, or an engine config changed. If the daemon is absent, stale, or
uses a different config, the committed plugin change succeeds with a skip
notice; `--no-reload` suppresses the notification intentionally. The default
wait budget is 10 s; `--no-wait` requests reload without waiting. A rejected
reload is reported with exit 3 (or the reload's failure code), while the plugin
files remain committed as reported.

For operator configuration changes, use `voicego ctl reload` with the same
verified-target rules; see [`CLI.md`](CLI.md) and [`CONFIG.md`](CONFIG.md).

---

## 8. Building, signing and publishing the plugin catalog

The schema-2 catalog produced by the 2.8 pipeline contains the classic `espeak`
bundle, the RHVoice, piper, piper-streaming, eSpeak NG, newfon, granit, lumen,
vesper, zarya, kadet, largo and tremola bundles, and data assets for RHVoice,
classic eSpeak, eSpeak NG, piper, piper-streaming, Newfon, Granit, Lumen,
Vesper, Zarya, Kadet, Largo and Tremola. Maintainer work happens
in four stages: signing-key custody (§8.1), fresh bundle builds (§8.2), catalog
build/sign and publication (§8.3), and embedding the public trust key in the
core release (§8.4). The upstream inputs in
`plugins/upstreams.lock.json` are pinned (32 entries, 33 inputs, 103 expected
outputs, 0 `needs_pin`; the frozen `piper-streaming-source` entry is pinned to
source commit `d79a511d0639f14db1be335f91120f1d7111b5df` and
`piper-streaming-engine` to `8adf86c5dd7f75d0a996bac4d2c03aa025953a11`);
`python3 -I scripts/plugin_upstreams.py validate --lock plugins/upstreams.lock.json
--require-pinned` passes. The checked-in
`.github/workflows/plugin-catalog-publish.yml` implements the five-stage
pipeline: secret-free lock verification, per-arch native bundle builds
(`amd64` on `ubuntu-24.04`, `arm64` on `ubuntu-24.04-arm`) in a
digest-pinned Debian 11 container, data/catalog assembly, a per-arch smoke
matrix on the images pinned in `contrib/build/smoke-images.lock`, then signing
and immutable upload in a protected `plugin-catalog` environment; see
[`PLUGIN_CATALOG_AUTOMATION.md`](PLUGIN_CATALOG_AUTOMATION.md). The 2.8.0
smoke matrix passed locally and on GitHub-hosted runners (nine positive
distros, Debian 10 negative), and the workflow published the signed schema-2
catalog on 2026-12-24 (run 51449613263). The 2.8-line refresh was published
on 2026-12-24 (run 51640619043) and includes the `arm64` rows, `espeak-ng`,
`piper-streaming` 1.0.0 with its five pre-split model assets, schema-2
`newfon` 0.5.0 and `min_voicego: 2.8.1` gating. The owner can also build,
sign and publish
manually as described below.

### 8.1 Signing key custody and format

The catalog signing private key lives outside the repository and release
artifacts, for example at
`~/.config/voicego/signing/plugin-catalog-ed25519.pem` with mode `0600`. It
must be an unencrypted PKCS#8 PEM Ed25519 key:

```sh
# Generate once (outside the repository)
openssl genpkey -algorithm ed25519 \
  -out ~/.config/voicego/signing/plugin-catalog-ed25519.pem
chmod 600 ~/.config/voicego/signing/plugin-catalog-ed25519.pem

# Derive the base64 public key for trust files and build variables
openssl pkey -in ~/.config/voicego/signing/plugin-catalog-ed25519.pem \
  -pubout -outform DER | tail -c 32 | base64 -w0
```

`scripts/plugin_catalog_common.py` and
`scripts/build_espeak_plugin_bundle.py` sign with the `cryptography` module if
available and otherwise fall back to the OpenSSL 3 CLI; both read the same
PKCS#8 PEM key and print the matching `publisher_key: <base64>` value. The
default key id is `voicego-catalog-2026` (`--key-id`). Never commit the private
key or include it in release artifacts; GitHub repository variables carry only
the public key (§8.4). Unsigned builds are for local tests only.

### 8.2 Building fresh native engine bundles

2.8 native bundles are built reproducibly inside a digest-pinned Debian 11
(glibc 2.31) container. The image is defined by
`contrib/build/Dockerfile.builder-debian11` and
`contrib/build/builder-images.lock` (base `debian:11-slim` digest, pinned Go
toolchain with SHA-256/size, `SOURCE_DATE_EPOCH=0`, `TZ=UTC`,
`GOTOOLCHAIN=local`; the image installs `libtool-bin=2.4.6-15` because the
Debian 11 `libtool` package lacks `/usr/bin/libtool`, and the container
wrapper checks `libtoolize`). `scripts/build_native_bundles_container.sh`
copies the
tree (no `.git`), staged inputs, the Go module cache and optional smoke data
into a scratch dir under `build/native/`, then runs:

```text
docker run --rm --network none --read-only ... -v <workdir>:/work
```

Only that workdir is mounted at `/work`; no host `HOME`, D-Bus, audio devices,
production sockets or signing keys are exposed. The container produces the
bundle, `*.host-requirements.json`, an ELF audit report, the deterministic
archive and `.sha256`, and an unpacked-bundle handshake/version smoke log. It
never signs or publishes.

Native bundle layout (flat `.tar.gz` root):

- `plugin.json` (and optional `plugin.json.sig`), the
  `voicego-engine-<engine>` binary (`0755`), `LICENSE.txt`/`*-LICENSE.txt`,
  config template and any data files;
- private shared libraries in `lib/` under the bundle root. The engine binary
  uses RUNPATH `$ORIGIN/lib:$ORIGIN`; bundled libraries use RUNPATH `$ORIGIN`.
  RPATH and absolute paths are rejected. glibc is never bundled. External
  `DT_NEEDED` entries are allowed only from the glibc family
  (`libc.so.6`, `libm.so.6`, `libdl.so.2`, `libpthread.so.0`, `librt.so.1`,
  `libresolv.so.2`, `ld-linux-x86-64.so.2`); `libstdc++`/`libgcc_s` are
  bundled from the Debian 11 root, stripped of debug info.

`scripts/elf_audit.py` verifies the layout and ELF dynamic section and writes
the host-requirements sidecar consumed by the catalog builder:

```sh
python3 -I scripts/elf_audit.py   --bundle-dir build/espeak-bundle \
  --engine espeak --arch amd64 --os linux \
  --out espeak.host-requirements.json \
  --report espeak.elf-report.json
# re-audit an existing bundle without rewriting sidecars:
python3 -I scripts/elf_audit.py --verify-only --bundle-dir DIR \
  --engine espeak --arch amd64 --os linux
```

Direct builders (development/local mode; host libraries and glibc, not the
release baseline):

```sh
bash scripts/build_rhvoice_native.sh --source DIR --stage DIR \
  [--work-dir DIR] [--runtime-lib-dir DIR]... [--source-date-epoch SEC] \
  [--jobs N] [--keep-work] [--force]
bash scripts/build_espeak_native.sh --source DIR --stage DIR \
  [--work-dir DIR] [--runtime-lib-dir DIR]... [--source-date-epoch SEC] \
  [--jobs N] [--keep-work] [--force]
bash scripts/build_espeak_ng_native.sh --source DIR --stage DIR \
  [--work-dir DIR] [--runtime-lib-dir DIR]... [--source-date-epoch SEC] \
  [--jobs N] [--keep-work] [--force]
bash scripts/build_piper_streaming_native.sh \
  (--espeak-source DIR | --espeak-stage DIR) --ort-lib-dir DIR \
  [--arch amd64|arm64] [--ort-sha256 HEX --ort-size BYTES] \
  [--sidecar-out FILE] [--report FILE] [--archive-out FILE] [options]
```

`build_piper_streaming_native.sh` applies
`scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch` to eSpeak NG
1.52.0, verifies the ORT 1.24.4 `libonnxruntime.so`, and runs
`cmd/voicego-engine-piper-streaming/build_bundle.py`. The canonical pins are
the pre-patchelf ORT 1.24.4 archive inputs (not post-patchelf bundled
output): amd64
`88468d42d3381c18a7bd3f99a01f07293ff8c9e38f71fd5bcc5fa08c101d31bf`,
25,008,897 bytes; arm64
`7b31d696ba5020ae72c967e499e802af8123778f1540237bff155db15fe0d7d7`,
32,116,504 bytes. `--ort-sha256`/`--ort-size` are optional; when supplied
they must match the canonical pin for the chosen arch.

Container runner:

```sh
bash scripts/build_native_bundles_container.sh \
  --engine rhvoice|espeak|espeak-ng|piper|piper-streaming|newfon|granit|lumen|vesper|zarya|kadet|largo --arch amd64|arm64 \
  --distro debian11 --inputs DIR --out DIR --go-version VER \
  [--smoke-data DIR] [--revision REV] [--version VER] \
  [--source-date-epoch SEC] [--jobs N] [--force] [--keep-work]
```

Makefile bundle targets default to container mode (`NATIVE_BUNDLE_MODE ?=
container`; `NATIVE_BUNDLE_MODE=local` keeps the old host builders for
development): `espeak-bundle`, `espeak-plugin-bundle`, `rhvoice-bundle`,
`piper-bundle`, `piper-streaming-bundle`, `newfon-bundle`, plus external-engine
`kadet-bundle` and `lumen-bundle`/`vesper-bundle`/`zarya-bundle`/`largo-bundle`. Variables: `NATIVE_BUNDLE_ARCH` (amd64),
`NATIVE_BUNDLE_DISTRO` (debian11), `NATIVE_BUNDLE_GO_VERSION` (must match
`builder-images.lock`), `NATIVE_BUNDLE_REVISION`, `NATIVE_BUNDLE_EPOCH` (0),
`NATIVE_BUNDLE_JOBS`, `NATIVE_BUNDLE_FORCE`. Per-engine `*_INPUTS` point at
staged inputs (`RHVOICE_INPUTS` = RHVoice source with submodules;
`ESPEAK_INPUTS` = classic espeak source; `PIPER_INPUTS` = sherpa-onnx/ONNX
Runtime libraries; external engines, including `piper` and `piper-streaming`,
use normalized engine inputs from `resolve_plugin_inputs.py engine`);
optional `*_SMOKE_DATA` enables the in-container unpacked
handshake smoke (`espeak`: parent of `espeak-data`; `espeak-ng`: data root;
`rhvoice`: data root; `piper`/`piper-streaming`: models root), and
`ESPEAK_VERSION`/`RHVOICE_VERSION`/`PIPER_VERSION`/
`PIPER_STREAMING_VERSION` override versions.
`espeak-plugin-bundle` additionally runs
`scripts/build_espeak_plugin_bundle.py --input-dir` on the audited bundle to
sign `plugin.json`, write the deterministic `.tar.gz` + `.sha256` and optional
catalog fragment (`--signing-key` required for signed output;
`ESPEAK_W6_FLAGS=--allow-unsigned` local tests only). The per-arch workflow
invokes `build_native_bundles_container.sh` directly for all engines (there is
no `espeak-ng-bundle` or `granit-container-bundle` Makefile target); external
engines including `piper-streaming` route to the generic external-engine
branch when the lock has an engine entry and `build_bundle.py` accepts
`--engine-dir`, linking the normalized pinned staticlib and declared runtime
libraries and never staging the upstream CLI or undeclared `.so`. The
container's legacy `piper-streaming` fallback still invokes
`scripts/build_piper_streaming_native.sh` for pre-1.1.0 source builds only.
The external amd64 bundle is built in catalog CI (double build deterministic)
and both arch pins are archive-verified; the native arm64 container build is
built in CI on `ubuntu-24.04-arm` and published in the catalog. The legacy
`cmd/voicego-engine-*/build_bundle.py` and `install-linux.sh` scripts remain
for local source builds: piper, piper-streaming, RHVoice, classic espeak and
espeak-ng use schema-2 `plugin.json` and a private per-engine
`plugins/<engine>/` layout with `plugins/<engine>/lib/` and a flat activation
symlink; `newfon` and the other
external engines are built with `build_native.sh`/`build_bundle.py` from
normalized engine inputs (no local source installer); none of these local
scripts is the release baseline. `make
plugin-coexistence-test` verifies cross-engine coexistence in a scratch tree,
and the per-engine `*-install-test` targets run installer contract tests for
the remaining legacy installers.

Built and verified in the Debian 11 amd64 container during the 2.8.0 build
(epoch 0, revision `ed2b1bc`; repeated builds byte-identical):

| Bundle | Glibc req. | Bundled libraries | Manifest/schema |
|---|---|---|---|
| classic eSpeak 1.0.1 | 2.29 | `libespeak.so.1` | schema 2 |
| RHVoice 1.0.2 | 2.29 | `libRHVoice`, libstdc++, libgcc_s | schema 2 |
| piper 1.1.0 | 2.18 | sherpa-onnx/ONNX Runtime, libstdc++, libgcc_s | schema 2 |
| Newfon 0.4.0 | 2.27 | `librulexdb-newfon.so.2` | schema 1 (no `--version` override) |

The 2.8-line refresh builds the same way per arch (`amd64`, `arm64`) with
classic eSpeak 1.0.2 from Debian eSpeak 1.48.15+dfsg-4 and adds
eSpeak NG 1.0.0 (`lib/libespeak-ng.so.1`, schema 2), `piper-streaming` 1.0.0
(bundled `libonnxruntime.so` and `libespeak-ng.so.1`, schema 2, canonical
pre-patchelf ORT 1.24.4 pins for amd64 and arm64), external Newfon 0.6.0
(`libnewfon_tts.a` staticlib linked into the plugin, upstream licenses under
`licenses/`) and external Kadet 1.0.0 (`libkadet_tts.a` staticlib plus
dictionaries); `scripts/elf_audit.py` records each arch's measured host
requirements in the sidecar consumed by the catalog builder.

Build revisions are pinned per `(engine, plugin_version)` in
`plugins/build-revisions.json` (`schema_version: 1`; shape
`{"schema_version":1,"revisions":{ENGINE:{VERSION:40-hex-sha}}}`), not taken
from the workflow commit. `python3 scripts/plugin_build_revisions.py resolve
--engine ENGINE --repo .` prints the pin for the engine's current source
version; the native builder stamps that 40-hex revision into
`plugin.json.source.revision` and the deterministic `.tar.gz`, so rebuilding
the same plugin version on a later commit reproduces byte-identical archives.
Current pins: `espeak` 1.0.1 -> `69ac1312e7c4439f3ad8ca4412f615c2e62ed05d`,
`espeak` 1.0.2 -> `9670de2e591df8c5f7200ceb4e1134cc7979fa72`,
`espeak` 1.1.0 -> `9c85bc76e5414b1f76923fab8b3f4e2c7cae5b15`; `rhvoice` 1.0.2 ->
`69ac1312e7c4439f3ad8ca4412f615c2e62ed05d`, `rhvoice` 1.1.0 ->
`b216c73628e90ec2245b00ac7f595a9918db9796`; `piper` 1.1.0 ->
`69ac1312e7c4439f3ad8ca4412f615c2e62ed05d`, `piper` 1.2.0 ->
`ada7419e8e946ffcb1ff3a29344009f52017d861`; `newfon` 0.5.0
and `espeak-ng` 1.0.0 -> `571f5c578cf86a5f8d97cfd328d7399008f0400c`; and
`piper-streaming` 1.0.0 -> `d79a511d0639f14db1be335f91120f1d7111b5df`,
`piper-streaming` 1.1.0 -> `8adf86c5dd7f75d0a996bac4d2c03aa025953a11`.
Every new plugin version
(and any rebuild that must be published) needs a pin entry committed before
its first publish; an existing published version's pin must never be changed.

Piper bundles keep models out of the archive; model directories are catalog
assets or user-supplied under `models_path`. `piper-streaming` bundles likewise
carry no models; its five catalog assets are pre-split streaming bundles
derived from the pinned single-graph Piper model archives and hosted on the
engine repository `voicepacks-v1` release (recipe
`piper-streaming-voice-pack-release-v1`; the frozen pre-1.1.0 recipe
`split-streaming-bundle-v1` remains dual-accepted). Newfon's Rulex database and locale are not
bundled: they come from the optional `newfon-rulex-data` catalog asset or a
user directory bound to `data_path`; Newfon 0.6.0 links the external staticlib
instead of `lib/librulexdb-newfon.so.2`. Kadet's Egor voice pack is likewise
supplied by the recommended `kadet-voice-egor` catalog asset. None of these
bundle builds downloads models, assets or host data; the container is
network-isolated.

### 8.3 Building, signing and publishing the full catalog

`scripts/build_plugin_catalog.py` packages engine bundles (native bundle
directories or a prebuilt classic-espeak archive) into deterministic USTAR
`.tar.gz` bundles plus `.sha256` sidecars, emits schema-2 manifests for
`rhvoice`, `piper`, classic `espeak`, `espeak-ng`, `piper-streaming` 1.1.0,
`newfon` 0.6.0, `granit`, `lumen`, `vesper`, `zarya`, `kadet` 1.0.0,
`largo` and `tremola`,
writes the schema-2 `plugin-index-v2.json` (`schema_version: 2`) with
`min_voicego: "2.8.0"` at the base (the 2.8-line refresh gates `newfon` 0.5.0
and `espeak-ng` 1.0.0 on `min_voicego: "2.8.1"`), and signs the index over
`voicego-plugin-index-v2\n` and each unsigned inner manifest with the external
key. Every version bundle asset must carry `host_requirements`: the builder
reads a sidecar per engine from `--host-requirements ENGINE[:ARCH]=PATH` or, by
default, `<bundle-parent>/<engine>.host-requirements.json`; the sidecar must be
valid JSON with `os: linux`, the selected `arch`, and a filename matching its
engine, and a missing sidecar fails the build. The schema-2 cutover is
non-breaking: the frozen legacy `plugin-index.json`/`.sig` and legacy schema-1
bundles (`espeak-1.0.0`, `rhvoice-1.0.1`, `piper-1.0.0`, `newfon-0.3.0`) with
their `.sha256` sidecars for shipped 2.7.x clients are never regenerated or
replaced, while the new CLI reads only `plugin-index-v2.json`. The 2.8 catalog bundles
use bumped versions (classic espeak 1.0.1 in the earlier v2.8.0 catalog and
1.0.2 in the published 2.8-line refresh, RHVoice 1.0.2, piper 1.1.0,
`piper-streaming` 1.0.0 in the 2.8-line refresh and 1.1.0 from ADR-0024
Phase 4, `espeak-ng` 1.0.0, newfon 0.5.0 in the 2.8-line refresh), and publication
rejects names colliding with the frozen inventory. Its defaults match the 2.8
pipeline:
`--engines rhvoice,piper,newfon` (classic `espeak` is added automatically when
`--bundle espeak[:ARCH]=DIR`, `--espeak-bundle` or `--espeak-legacy-dir` is
given; the archive/dir flags are the frozen pre-1.1.0 path), `--out-dir
build/catalog`, `--key-id voicego-catalog-2026`, `--url-base
https://github.com/Ravino/voicego/releases/download/plugin-catalog/`, and
`--release-repo Ravino/voicego`. Asset URLs are written to the catalog; no
GitHub API is used to build it.

Catalog data assets are supplied as pinned data build manifests with the
repeatable flag `--data-manifest ENGINE=PATH`. It is required for every
selected schema-2 data engine (`rhvoice`, `espeak`, `espeak-ng`,
`piper-streaming`, `newfon`) and rejected for engines not selected; `piper`
model descriptors carry their pinned
upstream digests in the metadata, so no data manifest is needed for piper.
Each manifest is JSON
with `schema_version: 1`, `engine`, `recipe`
(`rhvoice-voice-pack-release-v1`, `espeak-voice-pack-release-v1`,
`piper-model-release-v1`, `piper-streaming-voice-pack-release-v1`,
`espeak-ng-data-build-v1`, or `newfon-rulex-data-build-v1`; the frozen
`rhvoice-data-build-v1`, `espeak-classic-data-build-v1` and
`split-streaming-bundle-v1` are accepted for legacy versions), and `assets[]`
entries containing `id`, `asset_version`, optional `archive`, `path`, `sha256`,
`size`, `license`, `license_url`, `license_class`. The builder verifies each
archive's SHA-256 and size before assembling descriptors and stages the
archives and `.sha256` sidecars beside the plugin bundles. Descriptors that
target a gated engine inherit its `min_voicego` (for example `espeak-ng-data`
1.0.0 and `newfon-rulex-data` 0.5.0 declare `min_voicego: 2.8.1`).

Build the data assets first with the recipe scripts (each requires an explicit
`--input` and never reads host system data implicitly):

```sh
# RHVoice voicepacks-v1 release -> 1 language + 18 voice assets (verifier/repack)
python3 scripts/build_rhvoice_voice_assets.py build-catalog \
  --lock plugins/upstreams.lock.json \
  --release-dir /path/to/rhvoice-voicepacks-v1 \
  --out build/data-assets/rhvoice
# Frozen legacy build path (pre-1.1.0): scripts/build_rhvoice_data_assets.py
# Classic eSpeak voicepacks-v1 release -> espeak-data (verifier/repack)
python3 scripts/build_espeak_voice_assets.py build-catalog \
  --lock plugins/upstreams.lock.json \
  --release-dir /path/to/voicepacks-v1 \
  --out build/data-assets/espeak
# Frozen legacy build path (pre-1.1.0): scripts/build_espeak_data_asset.py
# eSpeak NG 1.52.0 espeak-ng-data tree/archive -> espeak-ng-data
python3 scripts/build_espeak_ng_data_asset.py \
  --input /path/to/espeak-ng-1.52.0/espeak-ng-data \
  --out-dir build/data-assets \
  --manifest-out build/data-assets/espeak-ng-data-manifest.json
# Newfon source rulex.db + locale tree -> newfon-rulex-data
python3 scripts/build_newfon_data_asset.py \
  --input /path/to/newfon-source-tree \
  --out-dir build/data-assets \
  --manifest-out build/data-assets/newfon-rulex-data-manifest.json
```

The thin verifiers `build_rhvoice_voice_assets.py` and
`build_espeak_voice_assets.py` take `--lock`, `--release-dir` or
`--cache-dir`, and `--out`, verifying the pinned `voicepacks-v1` archives and
writing the archives, `.sha256` sidecars and data manifest. The frozen legacy
builders (`build_rhvoice_data_assets.py`, `build_espeak_data_asset.py`) and
`build_espeak_ng_data_asset.py`/`build_newfon_data_asset.py` accept
`--out-dir`, `--manifest-out`, `--asset-version`, `--source-url`,
`--source-revision`, `--license-map` and `--dry-run`; the legacy RHVoice
builder also accepts `--language`, `--language-tag` and `--voices`. Defaults
are the pinned upstream revisions (RHVoice `voicepacks-v1`/legacy 1.18.5,
classic eSpeak `voicepacks-v1`/legacy 1.48.15, eSpeak NG 1.52.0, Newfon
`d3e37c28`), per-script asset versions (RHVoice `1.0.0`, classic eSpeak
`1.0.1`, eSpeak NG `1.0.0`, Newfon `0.5.0`), and output
`<id>-<asset_version>.tar.gz` plus a manifest named
`<engine>-data-manifest.json` in `--out-dir` (`newfon-rulex-data-manifest.json`
for Newfon). Data asset scripts reject ELF/native libraries and unexpected
tree layouts.

`piper-streaming` model assets are immutable split streaming bundles hosted
on the external engine repository's `voicepacks-v1` release (Option B). The
catalog build verifies them with the stdlib-only thin verifier:

```sh
python3 -B scripts/build_piper_streaming_voice_assets.py build-catalog \
  --lock plugins/upstreams.lock.json \
  --cache-dir build/pins/cache \
  --out build/data-assets/piper-streaming
```

It validates all five immutable
`piper-streaming-<voice_id>-1.0.0.tar.gz` archives against the lock SHA-256
and size, checks the flat `generic_tree` layout, exact `<voice>.onnx.json`,
`encoder.onnx`, `decoder.onnx`, `tokens.txt`, canonical `split.json` and
`espeak-ng-data/` files, qualification metadata (`pass`, six required checks)
and deterministic legacy archive bytes, rebuilds each tar.gz byte-for-byte,
and emits only `piper-streaming-data-manifest.json` with archive URLs on
`https://github.com/Ravino/voicego-engine-piper-streaming/releases/download/voicepacks-v1/`
(recipe `piper-streaming-voice-pack-release-v1`, source URL/revision
`voicepacks-v1`). No local archive is copied into `--out`; the publish
workflow records the archive and `.sha256` digests in `SHA256SUMS` and smoke
fetches the selected archive directly from the engine release. The manifest is
passed as
`--data-manifest piper-streaming=.../piper-streaming-data-manifest.json`.

The frozen legacy pipeline (`scripts/piper_streaming_models.py`,
`contrib/build/smoke/build_piper_streaming_assets.sh`,
`contrib/build/smoke/requirements-piper-streaming.txt`,
`contrib/build/piper-streaming/qualification/r5/`) and its
`split-streaming-bundle-v1` / `piper-streaming-models-manifest.json` output
remain for pre-1.1.0 builds and dual-accept; those scripts need Python >= 3.12
with `onnx`, `onnxruntime` and `numpy`, and are never invoked by the engine at
runtime.

Upstream inputs and expected outputs are tracked in
`plugins/upstreams.lock.json` (32 entries, 33 inputs, 103 expected outputs,
`0 needs_pin`; the frozen `piper-streaming-source` entry is pinned to source
commit `d79a511d0639f14db1be335f91120f1d7111b5df` and
`piper-streaming-engine` pins `8adf86c5dd7f75d0a996bac4d2c03aa025953a11`).
Validate or watch it, refresh
real pins, and resolve verified
source trees (`resolution.json` is written only with `--metadata-out`):

```sh
python3 -I scripts/plugin_upstreams.py validate \
  --lock plugins/upstreams.lock.json --require-pinned
python3 -I scripts/plugin_upstreams.py watch \
  --lock plugins/upstreams.lock.json \
  --out build/upstreams-watch/upstreams-watch.json \
  --summary-md build/upstreams-watch/upstreams-watch.md
python3 -I scripts/pin_plugin_inputs.py \
  [--lock plugins/upstreams.lock.json] [--work-dir DIR] \
  [--write-lock] [--summary-out SUMMARY.json]
python3 -I scripts/resolve_plugin_inputs.py data \
  --lock plugins/upstreams.lock.json --engine rhvoice \
  --out build/data-inputs/rhvoice --cache-dir build/pins/cache \
  [--metadata-out resolution.json] [--no-network]
python3 -I scripts/resolve_plugin_inputs.py native \
  --lock plugins/upstreams.lock.json --engine piper \
  --out build/native-inputs/piper --cache-dir build/pins/cache \
  [--metadata-out resolution.json] [--no-network]
```

`pin_plugin_inputs.py` only writes SHA-256/size values computed from bytes
downloaded from pinned upstream URLs and never invents placeholders; use
`--write-lock` only after reviewing the diff. The resolver fails closed on any
missing, unpinned, tampered or unsafe input, and the catalog builder rejects
any input/output still marked `needs_pin`.

Run the catalog build from the repository root with the fresh bundles from
§8.2 and the data manifests:

```sh
python3 scripts/build_plugin_catalog.py \
  --engines rhvoice,piper,piper-streaming,newfon,espeak,espeak-ng \
  --bundle rhvoice=build/rhvoice-bundle \
  --bundle piper=build/piper-bundle \
  --bundle piper-streaming=build/piper-streaming-bundle \
  --bundle newfon=build/newfon-bundle \
  --bundle espeak=build/espeak-bundle \
  --host-requirements rhvoice=build/rhvoice.host-requirements.json \
  --host-requirements piper=build/piper.host-requirements.json \
  --host-requirements piper-streaming=build/piper-streaming.host-requirements.json \
  --host-requirements newfon=build/newfon.host-requirements.json \
  --host-requirements espeak=build/espeak.host-requirements.json \
  --data-manifest rhvoice=build/data-assets/rhvoice-data-manifest.json \
  --data-manifest espeak=build/data-assets/espeak/espeak-data-manifest.json \
  --data-manifest espeak-ng=build/data-assets/espeak-ng-data-manifest.json \
  --data-manifest piper-streaming=build/data-assets/piper-streaming/piper-streaming-data-manifest.json \
  --data-manifest newfon=build/data-assets/newfon-rulex-data-manifest.json \
  --require-pinned-revisions \
  --signing-key ~/.config/voicego/signing/plugin-catalog-ed25519.pem \
  --key-id voicego-catalog-2026 \
  --out-dir build/catalog \
  --force
```

The multi-arch workflow scopes the native inputs per arch and passes
`--arch amd64,arm64`; the same repeatable flags accept `ENGINE:ARCH` keys
(`--bundle newfon:amd64=...`, `--bundle newfon:arm64=...`,
`--host-requirements rhvoice:arm64=...`, `--espeak-bundle
espeak:arm64=ARCHIVE`) and merge into one index with one bundle artifact per
arch.

Other flags:

- `--bundle ENGINE[:ARCH]=DIR` overrides the bundle directory for an engine
  (repeatable for `rhvoice`, `piper`, `piper-streaming`, `newfon`, `espeak-ng`
  and `espeak`; a normalized schema-1 bundle dir for `espeak` uses the generic
  external path, while the frozen legacy archive flags below still work);
  `--espeak-legacy-dir DIR`
  converts a legacy classic-espeak directory through
  `scripts/build_espeak_plugin_bundle.py`, and `--espeak-wrapper PATH`
  overrides that wrapper. A prebuilt unsigned espeak archive is signed into a
  staged archive when `--signing-key` is given; the builder rejects a schema-1
  espeak bundle, requires the schema-2 manifest produced by the wrapper, and
  requires its `plugin.json.source.revision` to equal the resolved pin for
  that espeak plugin version.
- `--host-requirements ENGINE[:ARCH]=PATH` supplies the native bundle sidecar
  produced by `scripts/elf_audit.py` (§8.2); it is repeatable per engine and
  defaults to `<bundle-parent>/<engine>.host-requirements.json`. Data assets
  use `os: any`/`arch: any` and do not take a sidecar.
- `--arch` defaults to the host architecture (the single-arch catalog assets
  are `linux/amd64`); it accepts a comma-separated list with scoped
  `ENGINE:ARCH` inputs for multi-arch catalogs.
- `--revision-pins PATH` selects the pinned build revisions file (default
  `<repo>/plugins/build-revisions.json`), keyed by `(engine, plugin_version)`;
  an explicitly supplied path must exist.
  `--require-pinned-revisions` fails closed unless every selected engine's
  plugin version has a valid 40-hex pin and forbids `--revision`. Without that
  flag, the builder still uses the pins file when present and otherwise falls
  back to `--revision` or git `HEAD`. `--revision REV` is a legacy local/test
  override that stamps one revision into all manifests; it must not be used
  for published builds (the publish workflow and the catalog build example
  above pass `--require-pinned-revisions` instead). Catalog metadata
  `source_revision` (upstream provenance) is not affected by these flags.
- `--generated-at` records a timestamp in the index; it is omitted by default
  so identical inputs produce byte-identical catalogs.
- `--force` overwrites existing outputs and removes a stale unsigned index
  signature. `--allow-unsigned` is a local dry run: it omits `publisher_key`,
  `plugin.json.sig` and `plugin-index-v2.json.sig`, and cannot be combined
  with `--publish`.
- `--publish` creates or updates the release tag `plugin-catalog` in
  `--release-repo` (default `Ravino/voicego`) via the GitHub CLI (`gh` must be
  on `PATH`). Before uploading it queries existing release asset digests and
  enforces immutability: versioned plugin bundles, data archives and their
  `.sha256` sidecars are uploaded only if absent or byte-identical (identical
  assets are skipped; a differing digest is refused, never overwritten). Only
  `plugin-index-v2.json`, `plugin-index-v2.json.sig` and `SHA256SUMS` may be
  replaced (with `--clobber`) after local schema, Ed25519 signature and
  checksum verification. Frozen legacy schema-1 names are rejected; existing
  `plugin-index.json`, `plugin-index.json.sig` and the legacy
  `espeak-1.0.0`/`rhvoice-1.0.1`/`piper-1.0.0`/`newfon-0.3.0` bundles and
  `.sha256` sidecars on the release are verified against the frozen inventory
  and left untouched, and any local output colliding with them fails closed. The release is created with `--latest=false` and title
  `voicego plugin catalog`, so it never becomes the "latest" release.
  Publishing is opt-in and refused for unsigned builds. Because versioned
  assets are immutable and rebuilds are pinned by `(engine, plugin_version)`,
  a corrected build of an already published version fails closed on digest
  mismatch; publish it under a new plugin version with its own pin entry in
  `plugins/build-revisions.json`.

`plugins/upstreams.lock.json` is fully pinned in 2.8
(`python3 -I scripts/plugin_upstreams.py validate --lock plugins/upstreams.lock.json
--require-pinned` passes). License metadata (including `CC-BY-NC-ND-4.0`
`nonfree` for `rhvoice-voice-irina` and `unknown` for other voices/language
data) is display-only and does not block building, publishing or installing.
The checked-in 2.8 publish workflow runs secret-free lock verification, native
and data/catalog builds in isolated containers, a distro smoke matrix and
finally signing/immutable publication in a protected `plugin-catalog`
environment; see [`PLUGIN_CATALOG_AUTOMATION.md`](PLUGIN_CATALOG_AUTOMATION.md).
The 2.8.0 smoke matrix passed locally and on GitHub-hosted runners (nine
positive distros, Debian 10 negative), and the workflow published the signed
schema-2 catalog on 2026-12-24 (run 51449613263). The 2.8-line refresh
extends the build and smoke matrices to `arm64` (Mint smoke rows stay
`amd64`-only; the piper models are arch-neutral) and adds a
`piper-streaming` bundle-plus-recommended-model install and SSIP synthesis
step to the catalog CI smoke flow (it does not run in the local unit suite);
it was published on 2026-12-24 (run 51640619043; `plugin-index-v2.json`
SHA-256
`b9f7c26798e21e955ed596618f046048142e15db1a0db508dcce91121c3814c8`).
The 2026-12-30 publish (run 52832296402; `plugin-index-v2.json` SHA-256
`363c4ae06db6735b77478b327168622c9730e8e7d8567d795a473d0f15da5155`) adds
external `kadet` 1.0.0 with `kadet-voice-egor` 1.0.0 and external `newfon`
0.6.0, and gates `newfon` 0.6.0, `kadet` 1.0.0, `espeak-ng` 1.0.2 and
`lumen` 1.0.1 on `min_voicego: 2.8.1`. The 2026-12-31 publish (run
52949389301; `plugin-index-v2.json` SHA-256
`7fbf3fd029275f904355a4c846999c976b9365acf2f6c357fa5ecf47eed05c46`) adds external `tremola` 1.0.1 with
`tremola-voice-full` 1.0.1 while retaining the 1.0.0 archives, and gates
`tremola` 1.0.1 on `min_voicego: 2.8.1`. The 2027-01-01 targeted publish (run
53135328684; `plugin-index-v2.json` SHA-256
`bf37605f26e8629b4531947dafbdfa469c4eaa04f582f2a965ed224bb8d1ad40`) adds external `piper-streaming`
1.1.0 (amd64/arm64) with its five streaming voice-pack data descriptors
pointing at the engine repository `voicepacks-v1` release while retaining
the unchanged external `piper` 1.2.0 catalog entry. For
`piper-streaming`, the amd64 bundle is built in catalog CI (double build
deterministic); the canonical arm64 pin is archive-verified, and the native
arm64 container build is built in CI on `ubuntu-24.04-arm` (unverified
locally; see §8.2). The `watch`
workflow only reports upstream changes as a review summary.

Validate the generated
local catalog with a built `voicego` CLI and a public trust-key file (for a
local `--index PATH`, do not pass `--offline`):

```sh
cat > build/catalog/trust.json <<'EOF'
{"key_id": "voicego-catalog-2026", "public_key": "<base64 publisher_key printed by the build>"}
EOF
voicego plugin search --index build/catalog/plugin-index-v2.json \
  --trust-key build/catalog/trust.json --json
voicego plugin info rhvoice \
  --index build/catalog/plugin-index-v2.json \
  --trust-key build/catalog/trust.json
voicego plugin asset list rhvoice \
  --index build/catalog/plugin-index-v2.json \
  --trust-key build/catalog/trust.json
```

Before publishing a new plugin version, add its `(engine, plugin_version)`
pin to `plugins/build-revisions.json` and build with
`--require-pinned-revisions`. Then publish by adding `--publish` to the build
command (or publish the same outputs manually to the `plugin-catalog`
release). Keep older versioned archives on the release for explicit pinned
installs; re-runs skip identical immutable assets and replace only the signed
index, signature and `SHA256SUMS` metadata.

#### Superseded and unlisted release assets

Release assets are immutable and never deleted: older bundles and data archives
(for example `espeak-1.0.1`, `espeak-data-1.0.0`, `newfon-0.4.0`) remain on the
`plugin-catalog` release with their `.sha256` sidecars. The builder has no
key-based supersession rule and does not merge the previous index; it rebuilds
`plugin-index-v2.json` from the versions in the current run, so replacing the
index unlists older versions. The replacement `SHA256SUMS` covers exactly the
files produced by that build, not every historical release asset; frozen
schema-1 assets are excluded and verified byte-for-byte against the frozen
inventory. Only listed versions are supported and recommended; an unlisted
version cannot be resolved through the catalog, though its retained artifact
can still be installed out of band (for example `voicego plugin install --file`).

### 8.4 Embedding the catalog trust key in the core release

The `voicego` CLI embeds one project catalog trust key from two Makefile
variables (defaults: `PLUGIN_TRUST_KEY_ID ?= voicego-project-placeholder` and
`PLUGIN_TRUST_KEY_B64 ?=`), injected with `-ldflags -X
voicego/internal/pluginmgr.EmbeddedKeyID=...` and
`voicego/internal/pluginmgr.EmbeddedPublicKeyB64=...`:

```sh
make voicego-cli \
  PLUGIN_TRUST_KEY_ID=voicego-catalog-2026 \
  PLUGIN_TRUST_KEY_B64='<base64 ed25519 public key>'
make install-voicego-cli
```

`scripts/build_release.sh` (invoked by `make release`) reads the same variable
names from the environment, rejects whitespace (exit 2), and injects them into
the `voicego` CLI build. The release workflow
(`.github/workflows/release.yml`) forwards the optional GitHub repository
variables `VOICEGO_PLUGIN_TRUST_KEY_ID` and `VOICEGO_PLUGIN_TRUST_KEY_B64` to
that step; set them to `voicego-catalog-2026` and the public key. Only the
public key belongs in repository variables.

Changing the Makefile variables or repository variables does not alter
already-published artifacts: rebuild the core release (run the release
workflow, or locally
`PLUGIN_TRUST_KEY_ID=voicego-catalog-2026 PLUGIN_TRUST_KEY_B64='...' make release`)
so the shipped `voicego` CLI embeds the key. `voicegod` and engine plugins do
not embed it. To check an installed build, run `voicego plugin search` against
the default catalog with no `--trust-key`; a build with no embedded key exits 2
with `no project trust key is embedded in this build`.

### 8.5 Key rotation

Signatures carry one `key_id` and no expiry; the release CLI embeds one
project key. To rotate the catalog signing key:

1. Generate a new Ed25519 key pair outside the repository and choose a new
   key id (pass it as `--key-id`; `voicego-catalog-2026` is only the default).
2. Make clients trust the new key: ship a new core release whose CLI embeds
   it (§8.4), or distribute a trust-key JSON listing both the old and new keys
   (an array or `{"keys": [...]}`), optionally via
   `VOICEGO_PLUGIN_TRUST_KEYS`.
3. Sign and publish the catalog and assets under the new key id (§8.3).
4. Once no published catalog needs the old key, remove it from trust files and
   repository variables; keep older versioned assets for pinned installs.

If the catalog is signed with a key id a client does not trust, verification
fails with exit 3. Retaining the previous key in trust files during the
transition lets clients verify both catalog generations.

---

## 9. Phase status and limitations

- **Phase 1 (implemented in 2.8.0):** schema-2 manifests/catalog,
  `plugin-index-v2.json` cutover with frozen legacy schema-1 inventory, asset
  commands/flags, asset ledger, display-only license metadata, absent-key
  seeds (absent, blank or placeholder values in 2.8.1; binding-root
  replacement is limited to data/voice-data requirement keys, model paths keep
  template values, unresolved `~` roots are skipped), piper models as assets.
- **Phase 2 (implemented in 2.8.0):** generic asset layer with structured
  layout validators (`generic_tree`, `piper_vits`, `rhvoice_data`,
  `espeak_data`, plus `espeak_ng_data` in 2.8.1), catalog-provider
  preflight/seeding, RHVoice Russian language
  + 18 voice assets and classic `espeak-data` descriptors, data build recipes
  and manifests (`rhvoice-data-build-v1`, `espeak-classic-data-build-v1`, plus
  `espeak-ng-data-build-v1` and `newfon-rulex-data-build-v1` in 2.8.1, and
  `granit-voice-pack-release-v1`, the Lumen/Vesper/Zarya/Kadet/Largo
  voice-pack recipes; ADR-0024 Phase 1/2 add the external
  `espeak-voice-pack-release-v1` / `rhvoice-voice-pack-release-v1` recipes,
  ADR-0024 Phase 4 adds `piper-streaming-voice-pack-release-v1`, with the
  legacy ones dual-accepted),
  schema-2 catalog emission for piper, rhvoice and espeak, and the schema-2
  espeak wrapper. Upstream pins are real (32 entries, 33 inputs, 103 expected
  outputs in the current tree, 0 `needs_pin`, validation green;
  the frozen `piper-streaming-source` entry is pinned to source commit
  `d79a511d0639f14db1be335f91120f1d7111b5df` and the active
  `piper-streaming-engine` entry to `8adf86c5dd7f75d0a996bac4d2c03aa025953a11`);
  license
  metadata is displayed
  only. The signed schema-2 catalog was published 2026-12-24.
- **Phase 3 (implemented in 2.8.0):** native bundles with private `$ORIGIN/lib`
  libraries, ELF audit and host-requirements sidecars, deterministic archives,
  digest-pinned Debian 11 (glibc 2.31) container builds and Makefile targets;
  deterministic oldest-compatible host selection; default recommended asset
  installation with TTY/non-TTY/JSON behavior, asset selectors, filtering,
  apt-style asset views, additive JSON fields and one-time absent-key seeds.
  The 10-image distro smoke matrix (`contrib/build/smoke-images.lock`, nine
  positive distros plus Debian 10 negative) and the protected publish stage are
  implemented in the checked-in workflow, verified locally, and ran on
  GitHub-hosted runners (2026-12-24). Catalog `library` assets remain rejected.
  Non-amd64 native catalog builds are not part of the 2.8 baseline; the
  checked-in 2.8.1 refresh adds `arm64` catalog builds and smoke rows, and
  core release packages now ship `arm64` (Arch remains `x86_64`-only).
- **Phase 4 (implemented; run and published 2026-12-24):** `plugins/upstreams.lock.json`,
  `scripts/plugin_upstreams.py validate|watch`, `pin_plugin_inputs.py`,
  `resolve_plugin_inputs.py`, the 2.8 e2e checks, and the runbook in
  [`PLUGIN_CATALOG_AUTOMATION.md`](PLUGIN_CATALOG_AUTOMATION.md). The
  five-stage `.github/workflows/plugin-catalog-publish.yml`
  (`verify-lock` → `build-native` → `build-data-and-catalog` → `smoke` →
  `sign-publish`), the catalog builder's immutable versioned-asset upload rules,
  frozen legacy schema-1 inventory verification and collision rejection are
  implemented; the smoke matrix passed locally and on GitHub-hosted runners
  (nine positive distros, Debian 10 negative), and the workflow's protected
  `sign-publish` job published the signed schema-2 catalog on 2026-12-24
  (run 51449613263). Publication (`--publish` or the protected CI environment)
  remains a maintainer action; no catalog is released or pushed by tests or
  docs.
- **Phase 5 (pending):** network voices, catalog `library` assets and extension
  (`voicego plugin ext`) commands are not implemented.
- **ADR-0023 targeted CI/catalog automation (implemented locally in the
  worktree; owner settings/pilot pending):** plan-driven incremental catalog
  publish with verified base-index merge, reusable per-engine/data build
  workflows, slim smoke/contract handoff, protected signing base-digest barrier
  and rollback artifact; monorepo `ci.yml` always-run planner, targeted
  engine-ci matrix and stable `ci-summary` check; weekly watch (Monday
  03:17 UTC) with validated `repository_dispatch` and scoped App-token
  auto-bump PRs. The signed schema-2
  catalog contract and client behavior are unchanged.
- **2.8.1 addendum (implemented; catalog published 2026-12-24, run
  51640619043):** additive core contract (`data` requirement kind,
  `espeak_ng_data` validator, binding seeds replacing blank/placeholder values
  for data/voice-data requirement keys (model paths keep template values;
  unresolved `~` roots skipped), data
  requirement paths checked as directories, dev host fallback version 2.8.3);
  catalog classic `espeak` 1.0.2 with recommended `espeak-data` 1.0.1 (Debian
  eSpeak 1.48.15+dfsg-4) and `espeak-ng` 1.0.0 with recommended
  `espeak-ng-data` 1.0.0; schema-2
  `newfon` 0.5.0 binary-only bundle with optional `newfon-rulex-data` 0.5.0
  bound to `data_path` (`use_rulex` defaults false; superseded by external
  `newfon` 0.6.0 and `kadet` 1.0.0); three curated piper models
  (`en_US-lessac-medium`, `ru_RU-dmitri-medium`, `de_DE-thorsten-medium`,
  `recommended: false`, `universal` variant, defaults unchanged); per-arch
  `amd64`+`arm64` catalog builds and smoke rows (Mint smoke rows stay
  `amd64`-only); `min_voicego: 2.8.1` gating on `newfon` 0.5.0 and
  `espeak-ng` 1.0.0. 2.8.0 hosts must upgrade core to 2.8.1 before installing
  or updating `newfon` or `espeak-ng` from the published refreshed v2
  catalog, which no longer emits `newfon` 0.4.0. RHVoice English
  voices remain deferred (license uncertainty and pitch-mod gap).
- **piper-streaming addendum (implemented; published in the signed v2 catalog
  2026-12-24, run 51640619043; ADR-0020):** separate `piper-streaming` 1.0.0 engine plugin
  (`min_voicego: 2.8.0`, engine protocol `min_minor: 3`) with five
  `piper_streaming_model` catalog assets (`piper-streaming-<voice_id>-1.0.0.tar.gz`,
  ~67.3 MB each, recipe `split-streaming-bundle-v1`, r5 qualification under
  the p95 RTF gate, bound in catalog CI from committed evidence under
  `contrib/build/piper-streaming/qualification/r5/` rather than re-timed on
  the shared runner) for `en_US-amy-low`,
  `en_US-lessac-medium`, `ru_RU-dmitri-medium`, `de_DE-thorsten-medium` and
  `ru_RU-irina-medium`; only those five voices are qualified. The existing
  `piper` plugin and its assets are unchanged, and streaming is selected
  explicitly (`defaults.engine` or SSIP `SET OUTPUT_MODULE`; no automatic
  fallback). Known limitations: the amd64 bundle is built in catalog CI
  (double build deterministic); canonical pre-patchelf ORT 1.24.4 archive pins
  exist for amd64 and arm64; the native arm64 container build is not verified
  locally but is built in catalog CI on `ubuntu-24.04-arm` and published;
  arm64 timing measurement is pending (r5 evidence is x86_64 only); split/qualification
  tooling needs Python >= 3.12;
  streaming install/synthesis smoke runs only in catalog CI; the
  `piper-streaming-source` revision in `plugins/upstreams.lock.json` and the
  `piper-streaming` 1.0.0 pin in `plugins/build-revisions.json` are pinned to
  source commit `d79a511d0639f14db1be335f91120f1d7111b5df` (no separate plugin
  release tag; `ref`/`source_url` point to that commit).
- **piper-streaming external migration (ADR-0024 Phase 4, implemented):**
  `piper-streaming` 1.1.0 is the thin plugin linking
  `Ravino/voicego-engine-piper-streaming` v0.1.0 (`libpiper_streaming_tts.a`)
  plus `libonnxruntime.so`, `libespeak-ng.so.1`, `libstdc++.so.6` and
  `libgcc_s.so.1`; lock entries `piper-streaming-engine` and
  `piper-streaming-voice-packs` supersede the frozen legacy
  `piper-streaming-source`/`piper-streaming-models` entries; model archives
  stay hosted on the engine release `voicepacks-v1` (Option B, recipe
  `piper-streaming-voice-pack-release-v1`, asset version 1.0.0 unchanged);
  and smoke/tests fetch the selected archive directly from the engine release.
  Published in the signed catalog on 2027-01-01 (run 53135328684;
  `plugin-index-v2.json` SHA-256 `bf37605f26e8629b4531947dafbdfa469c4eaa04f582f2a965ed224bb8d1ad40`); the same catalog also carries
  external `piper` 1.2.0 from the preceding run.
- Local/legacy builders and installers for piper, RHVoice, classic espeak and
  eSpeak NG all emit and accept schema-2 `plugin.json` and install into
  per-engine private `plugins/<engine>/` directories (`plugins/<engine>/lib/`
  plus a flat relative activation symlink), so they coexist without
  overwriting a shared `plugins/lib/`; `newfon` is now an external engine
  release built with `build_native.sh`/`build_bundle.py` (no local
  `install-linux.sh`). `make plugin-coexistence-test` verifies coexistence in a
  scratch XDG tree; `make espeak-install-test`, `make rhvoice-install-test` and
  `make piper-install-test` run installer contract tests. The catalog builder
  (and the espeak wrapper) assembles schema-2 bundles for catalog publication.
- Asset installs rely on the signed catalog plus per-asset SHA-256
  verification; there is no separate per-asset signature. Downloads are not
  resumed.
- The new CLI has no schema-1 catalog reader; it reads `plugin-index-v2.json`
  only. Local piper model trees created by 2.7.x are reported `unmanaged` and
  are never migrated, updated or removed automatically.
- Catalog publication (`plugin-catalog`) is manual (`--publish`) or via the
  protected `sign-publish` job of the 2.8 workflow (run on hosted runners
  2026-12-24, run 51449613263); the watch workflow opens review output rather
  than auto-merging upstream changes.
- Bundles are `.tar.gz`; assets support `.tar.gz` and `.tar.bz2`. zstd is not
  supported.
- Catalog signatures and manifests are ed25519 only; no X.509 is supported,
  and key rotation is manual (§8.5) with no expiry or automatic rollover.
- Plugin distribution is user-scoped. Installing plugins as root is refused;
  system-wide engines use the distribution package layout and core metadata.
- No plugin-level dependency resolver is provided beyond declared asset
  `requires`/`conflicts`; each plugin's runtime requirements are preflighted
  independently against the local system.

---

## 10. Cross-references

| Topic | File |
|---|---|
| CLI syntax, exit codes, JSON output | [`CLI.md`](CLI.md) |
| Configuration root, drop-ins, reload | [`CONFIG.md`](CONFIG.md) |
| Building and conforming an engine | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| Normative plugin and engine contracts | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md), [`ENGINE_CONTRACT.md`](ENGINE_CONTRACT.md) |
| Engine install and optional bundles | [`INSTALL.md`](INSTALL.md), [`ENGINES.md`](ENGINES.md) |
| Deployment and systemd | [`DEPLOYMENT.md`](DEPLOYMENT.md) |
| v2.6 → v2.7 migration | [`MIGRATION.md`](MIGRATION.md) |
| ADRs | [`adr/0017-voicego-ctl-and-plugin-distribution.md`](adr/0017-voicego-ctl-and-plugin-distribution.md), [`adr/0018-language-scoped-voice-name-uniqueness.md`](adr/0018-language-scoped-voice-name-uniqueness.md), [`adr/0019-plugin-assets-contract.md`](adr/0019-plugin-assets-contract.md), [`adr/0020-piper-streaming-plugin.md`](adr/0020-piper-streaming-plugin.md) |
