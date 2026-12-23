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

The default signed catalog is a static file at the fixed GitHub release tag
`plugin-catalog`:

```
https://github.com/Ravino/voicego/releases/download/plugin-catalog/plugin-index-v2.json
```

Its detached Ed25519 signature is `plugin-index-v2.json.sig` beside it, signed
with key id `voicego-catalog-2026` over the catalog signature domain
`voicego-plugin-index-v2\n`. Release builds of the `voicego` CLI embed the
project public key, so no trust flag is needed. The published assets are Linux
`amd64` only and require voicego 2.7.0 or newer; there are no Windows or macOS
bundles.

The legacy schema-1 catalog `plugin-index.json` (and `.sig`, signature domain
`voicego-plugin-index-v1\n`) is frozen for already shipped 2.7.x clients. The
current CLI has no schema-1 catalog reader and never consults the legacy index;
it reads only `plugin-index-v2.json`. Local model trees created by 2.7.x are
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
voicego plugin install piper@1.0.0 # pin a version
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

As of the initial publication the catalog lists four engines (run
`voicego plugin search` for current versions):

| Engine | Version | Runtime requirements |
|---|---|---|
| `espeak` (classic) | 1.0.0 | system `libespeak.so.1` (`libespeak1` on Debian/Ubuntu; `espeak` on Arch/Fedora); `espeak-data` from system/user sources or a catalog data asset (schema-2 asset descriptors pending publish) |
| `rhvoice` | 1.0.1 | system `libRHVoice.so.5` (`librhvoice5`); Russian language/voice data from system/user paths under `/usr/share/RHVoice` (for example `rhvoice-russian`, `rhvoice-english`) or catalog data assets (schema-2 asset descriptors pending publish) |
| `piper` | 1.1.0 | bundled sherpa-onnx/ONNX Runtime libraries; a VITS model directory that exists and is non-empty under the effective `models_path` (default `~/.local/share/voicego/models`); curated models (`ru_RU-irina-medium`, `en_US-amy-low`) are schema-2 assets installed by `plugin install piper` or `plugin asset` |
| `newfon` | 0.3.0 | none beyond a shared libc; the Rulex library, `rulex.db` and locale are bundled; four Russian voices |

RHVoice native libraries remain system packages and are preflighted; the
catalog metadata includes the distro package hints shown by `info`. Data assets
for RHVoice and classic eSpeak are implemented in code and catalog metadata,
but their archives are not yet published because upstream input pins and
license review are pending (§0.2, §8.3).

`voicego plugin install <name>` verifies the catalog and bundle signatures,
archive safety, file hashes/modes and runtime requirements (preflight), then
installs an immutable version directory under
`$XDG_DATA_HOME/voicego/plugins/<engine>/<version>/`, updates the activation
symlink and ledger under `$XDG_STATE_HOME/voicego/plugins/`, seeds
`$XDG_CONFIG_HOME/voicego/engines/<engine>.toml` without overwriting an
existing file, writes the managed drop-in
`$XDG_CONFIG_HOME/voicego/engines.d/<engine>.toml`, and reloads a matching
verified daemon unless `--no-reload` is given. A failed install changes
nothing; `--yes`/`--wait`/`--no-wait` control prompts and reload waiting.
Installing as root is refused (exit 2). After the engine, schema-2 plugins can
install assets from the signed catalog (§0.2); pass `--no-assets` to keep the
engine-only install. Assets are downloaded from the verified catalog, cached
and re-verified, extracted under their bound runtime root, recorded in
`$XDG_STATE_HOME/voicego/assets/<engine>.json`, and absent-key config seeds are
applied once through configedit. An asset install failure rolls back the
plugin install.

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

### 0.2 Catalog data assets (piper models, RHVoice, classic eSpeak)

`voicego plugin install <engine>[@V]` and `voicego plugin asset` manage
install-time assets declared by schema-2 manifests and the catalog (§1.1–§1.2).
The published catalog ships schema-2 asset descriptors for `piper` (VITS
models), `rhvoice` (Russian language data and 18 Russian voices), and classic
`espeak` (`espeak-data`); `newfon` remains an asset-less schema-1 bundle. Asset
selections are install-time only; runtime parameters (voice, language,
`models_path`, `data_path`, `voice_data_path`, threads) stay in the engine
config and are changed with `voicego ctl` or SSIP.

```sh
voicego plugin install piper --yes                  # engine + recommended model
voicego plugin install piper --asset en_US-amy-low --yes
voicego plugin install piper --no-assets            # engine only
voicego plugin install rhvoice --yes                # engine + language + Irina
voicego plugin install espeak --yes                 # engine + espeak-data
voicego plugin asset list rhvoice
voicego plugin asset install rhvoice rhvoice-lang-ru rhvoice-voice-irina --yes
voicego plugin asset install rhvoice --kind voice --all-of-kind --yes
voicego plugin asset update piper --all --yes
voicego plugin asset verify piper
voicego plugin asset remove rhvoice rhvoice-voice-irina --yes
```

- Selection flags on `plugin install`/`update`/`remove --purge`: `--asset ID`
  (repeatable), `--all-assets`, `--asset-kind K`, `--install-option k=v`
  (repeatable), and `--no-assets`; `plugin update` adds `--refresh-assets`.
  `--asset` cannot combine with `--all-assets`/`--asset-kind`; `--all-assets`
  cannot combine with `--asset-kind`; `--no-assets` cannot combine with
  selections. Asset selection on `plugin update` without `--refresh-assets` is
  a usage error; `--install-option` is rejected on `plugin remove`.
- Without an explicit selection, `plugin install` considers recommended assets
  only: piper `ru_RU-irina-medium`, RHVoice `rhvoice-lang-ru` and
  `rhvoice-voice-irina`, and classic espeak `espeak-data`. RHVoice voice assets
  declare `requires: ["rhvoice-lang-ru"]`, so installing a voice also requires
  the language asset (`--cascade` removes dependents). TTY runs print the plan
  (id, display name, size, license metadata, destination, seeds, host
  selection) and confirm with default No; non-interactive runs need `--yes` or
  an explicit selection (exit 2 otherwise). `plugin asset install` without
  explicit ids (`--all`, `--kind K --all-of-kind`) also needs `--yes` when
  non-interactive; `asset update --all` follows the same prompt/`--yes` rule.
- Catalog-provider preflight: for schema-2 requirements with
  `provided_by: catalog` (`piper_models`, `rhvoice_data`, `espeak_data`), an
  already-installed healthy catalog asset can satisfy the requirement; during
  install, a staged asset inside the root satisfies it. `rhvoice` and classic
  `espeak` therefore require catalog data if no usable system/user path is
  configured; piper still accepts user-supplied models.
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
    `vits-piper-<id>`;
  - `rhvoice` and classic `espeak` bind to root `engine_data`
    (`$XDG_DATA_HOME/voicego/engines/<engine>/data`), at `languages/Russian`,
    `voices/<slug>` and `espeak-data` respectively. Their runtime keys
    `data_path` and `voice_data_path` are seeded to that root when absent; the
    shipped templates leave those keys commented out for that reason.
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
- Seeds are one-time configedit edits for absent keys only; existing user
  values are never overwritten, and update/reinstall never reapplies seeds. The
  binding root key (`models_path`, `data_path`, `voice_data_path`) is seeded
  only when absent from the config. The shipped piper template already defines
  `models_path`, `default_voice` and `default_language`, so those keys are
  present and no seed overwrites them; `--install-option initial_default=true`
  seeds `default_voice`/`default_language` from the installed asset only when
  those keys are absent. For RHVoice voices, `initial_default` defaults to true
  and seeds `default_voice` from the voice profile name and `default_language`
  from the asset language when those keys are absent; the language asset has no
  seeds and classic `espeak-data` adds only the binding-root seed. Runtime
  settings are always edited with `voicego ctl` or SSIP.
- `plugin info <engine>` and `plugin asset list <engine>` show catalog and
  managed assets with state, size, license metadata (`license`, `license_url`,
  `license_class`; displayed, never a blocking gate), chosen/rejected host
  artifacts, install options and seeds. `--dry-run` prints the plan without
  installing or downloading (catalog cache and `mutation.lock` may still be
  touched).

Current catalog assets:

- `piper`: `ru_RU-irina-medium` (recommended, `ru-RU`, ~67 MB,
  `license_class: unknown`, upstream `MODEL_CARD`) and `en_US-amy-low`
  (`en-US`, ~67 MB, not recommended), both from k2-fsa/sherpa-onnx
  `tts-models`, format `tar.bz2`, `host_requirements` os/arch `any`,
  `requires_plugin ">=1.1.0 <2.0.0"`.
- `rhvoice`: `rhvoice-lang-ru` (`language`, recommended, install path
  `languages/Russian`, license class `unknown`) plus 18 `voice` assets
  `rhvoice-voice-<slug>` (`voices/<slug>`; `irina` recommended, requires
  `rhvoice-lang-ru`). `rhvoice-voice-irina` is `CC-BY-NC-ND-4.0` (`nonfree`);
  other voices and the language data are `unknown` pending pinned-metadata
  review. All come from RHVoice 1.18.5 and recipe `rhvoice-data-build-v1`.
- classic `espeak`: `espeak-data` (`data`, recommended, install path
  `espeak-data`, `GPL-3.0-or-later`, `free`) from Debian espeak 1.48.04 and
  recipe `espeak-classic-data-build-v1`.

Data asset build state: `scripts/build_rhvoice_data_assets.py` and
`scripts/build_espeak_data_asset.py` (`--input` required; never reads host
system data implicitly; support `--out-dir`, `--manifest-out`,
`--asset-version`, `--source-url`, `--source-revision`, `--license-map`,
`--dry-run`, plus RHVoice `--language`/`--language-tag`/`--voices`) produce
deterministic archives and the build manifest consumed by
`--data-manifest ENGINE=PATH` (§8.3). `plugins/upstreams.lock.json` tracks the
upstream inputs: the `rhvoice-data` and `espeak-data` expected artifacts are
still `needs_pin` with null SHA-256/size until the first reproducible builds
are run and pinned by a human; the RHVoice native library license (GPLv2 vs
LGPL-2.1-or-later/GPLv3+, MAGE) is unresolved. Until those pins and license
decisions land, the CI watch/publish workflow is blocked and no schema-2 data
assets are published. The legacy `cmd/voicego-engine-piper/build_bundle.py`
and `cmd/voicego-engine-*/install-linux.sh` scripts still emit/expect schema-1
local bundles; the catalog builder emits schema-2 manifests for `piper`,
`rhvoice` and classic `espeak` (see §8.3) and schema-1 for `newfon`. Bundled
native libraries, catalog `library` assets, network voices and `plugin ext`
extension commands are later phases (§9).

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
`plugin-index.json`/`.sig` (schema 1, domain `voicego-plugin-index-v1\n`) is
frozen for already shipped 2.7.x clients; the current CLI has no schema-1
catalog reader. Catalogs are capped at 8 MiB and signatures at 256 KiB. Remote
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
          "min_voicego": "2.7.0",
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
          "min_voicego": "2.7.0",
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
  `requires_manifest_schema` must be `2`. In the published catalog, `piper`,
  `rhvoice` and classic `espeak` versions resolve to schema-2 manifests with
  catalog assets; `newfon` remains an asset-less schema-1 bundle whose entry
  carries an empty plugin-level `assets` array.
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
  The pure-Go host probe selects the oldest matching compatible artifact
  deterministically and reports chosen/rejected candidates with reasons; a
  host mismatch fails closed. Piper model artifacts currently declare
  `os`/`arch` `any`.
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
  `rhvoice_data`, or `espeak_data`) plus optional `required`/`forbidden`
  path globs;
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
- File sizes are capped at 512 MiB per file and 2 GiB total extracted size.
- `voices` is advisory metadata for `info`/listings and never served over SSIP;
  the engine's `ListVoices` catalog remains authoritative. Voice uniqueness is
  language-scoped per ADR-0018: duplicate names are legal across different
  canonical BCP-47 language tags, but a duplicate `(canonical language, exact
  name)` is a conformance error. See [`PLUGIN_DEV.md`](PLUGIN_DEV.md).

### 1.3 Runtime requirements and asset binding

`runtime.requirements` entries have `id`, `kind`, `provided_by`, and optional
fields:

- `kind`: `library`, `data_dir`, or `model_dir` in schema 1; schema 2 also
  allows `voice_data` (language, voice or `espeak-data` payloads).
- `provided_by`: one or more of `system`, `bundled`, `user`; schema 2 also
  allows `catalog` to declare that a catalog asset can satisfy the requirement
  (an installed healthy catalog asset or a staged asset during install
  satisfies preflight, and the asset binding root is seeded into the config
  when its key is absent).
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

Preflight runs before installation writes and never invokes package managers.
A missing required dependency fails with exit 4 and prints the package/URL
hints; optional missing entries are reported only. `model_dir` checks that the
directory exists and is non-empty (or that a managed/catalog asset lies within
it during install). `voice_data` requirements (`rhvoice_data` for RHVoice,
`espeak_data` for classic espeak) are satisfied by a system/user path or by a
healthy installed catalog asset, and by a staged asset during its own install;
`catalog` providers are passed to preflight explicitly.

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
voicego plugin install --file ./espeak-2.7.0-linux-amd64.tar.gz \
  --trust-key ~/.config/voicego/trust-keys.json

# Local test bundle; asks for confirmation on a TTY
voicego plugin install --file ./espeak-test.tar.gz --allow-unsigned

# Catalog install pinned to a version and variant
voicego plugin install espeak@2.7.0 --variant linux-amd64 --trust-key keys.json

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
`.tar.gz` or `.tar.bz2` (piper models are `.tar.bz2`). Trailing compressed or
tar bytes, corrupt streams, and additional gzip members are rejected. Bundles
and assets may contain regular files and explicit directories only:

- Links, devices, FIFOs, and files with special mode bits are rejected.
- Paths must be canonical relative POSIX paths: no absolute paths, `.`/`..`
  components, empty or duplicate separators, backslashes, NULs, components
  over 255 bytes, or paths over 1024 bytes.
- Duplicate entries and file/directory conflicts are rejected.
- Limits: bundles allow at most 4096 files, 512 MiB per file, 2 GiB extracted,
  and 256 MiB compressed; asset archives allow 512 MiB per file, 2 GiB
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
| `$XDG_DATA_HOME/voicego/plugins/<engine>/<version>/` | Immutable installed bundle files. |
| `$XDG_DATA_HOME/voicego/plugins/<engine>/voicego-engine-<engine>` | Relative activation symlink to the active version binary. |
| `$XDG_DATA_HOME/voicego/plugins/.staging/` | Private staging area during transactions. |
| `$XDG_DATA_HOME/voicego/plugins/.trash/` | Removed/old version directories awaiting cleanup. |
| `$XDG_CONFIG_HOME/voicego/engines/<engine>.toml` | Seeded engine config; created from the bundle template if absent and never overwritten. |
| `$XDG_CONFIG_HOME/voicego/engines.d/<engine>.toml` | Plugin-managed drop-in containing one enabled `[[engines.engine]]` stanza. |
| `$XDG_STATE_HOME/voicego/plugins/<engine>.json` | Plugin ledger (schema 1, mode `0600`). |
| `$XDG_STATE_HOME/voicego/assets/<engine>.json` | Asset ledger (schema 1, mode `0600`): installed asset entries, artifact/host selection, install options, binding, tree digest, file counts/sizes, license metadata, seeded values, install time. |
| `<bound_root>/<install_path>/` | Installed asset tree with a `.voicego-asset.json` marker. Piper models use `<models_path>/vits-piper-<id>/` (default root `~/.local/share/voicego/models`); RHVoice and classic espeak use `$XDG_DATA_HOME/voicego/engines/<engine>/data/<install_path>/` (`languages/Russian`, `voices/<slug>`, `espeak-data`). |
| `$XDG_STATE_HOME/voicego/models/`, `.voicego-model.json` | Legacy 2.7.x model ledger/marker; not read or written by the current CLI. Existing trees are reported `unmanaged` and must be removed or moved manually. |
| `$XDG_STATE_HOME/voicego/plugin-journal.json` | In-flight plugin transaction journal (schema 1, mode `0600`). |
| `$XDG_STATE_HOME/voicego/ctl-journal.json` | Config-edit transaction journal. |
| `$XDG_STATE_HOME/voicego/backups/` | Config backups and rollback data. |
| `$XDG_STATE_HOME/voicego/mutation.lock` | Shared flock serializing config edits and plugin mutations. |
| `$XDG_STATE_HOME/voicego/tmp/` | Temporary files for editor/save workflows. |
| `$XDG_STATE_HOME/voicego/runtime.json` | Daemon runtime state when `$XDG_RUNTIME_DIR` is unavailable (otherwise `$XDG_RUNTIME_DIR/voicego/runtime.json`). |
| `$XDG_CACHE_HOME/voicego/catalog/` | Verified catalog cache and signature. |
| `$XDG_CACHE_HOME/voicego/downloads/` | Verified plugin and catalog-model asset downloads keyed by SHA-256. |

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
separate one-time event: configedit inserts only absent keys, records the
seeded values in the asset ledger, and never rewrites an existing runtime
value. `info` reports whether the drop-in or config was modified outside plugin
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
- Fresh installs of schema-2 asset plugins (`piper`, `rhvoice`, classic
  `espeak`) join the plugin and asset phases into one journaled transaction:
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
language-scoped voice uniqueness. `--no-check` skips the conformance run but
still performs file preflight; a preflight failure is exit 4. Asset installs
preflight host requirements and the bound runtime root (an installed healthy
catalog asset or a staged asset inside the root satisfies a `catalog`-provided
requirement), validate the staged tree with the kind's layout validator, and
record the artifact/layout pin in the asset ledger; verification later checks
that pin and the manifest kind/binding (`asset verify` treats layout or binding
mismatches as fatal, and warns if runtime config points away from the bound
`engine_data` root). Conformance accepts a staged model/data tree inside the
configured root; a fresh plugin+asset install reloads the daemon once after
both are committed.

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

The published catalog contains the classic `espeak` bundle and the native
RHVoice, piper and newfon bundles. Maintainer work happens in four stages:
signing-key custody (§8.1), fresh bundle builds (§8.2), catalog build/sign and
publication (§8.3), and embedding the public trust key in the core release
(§8.4). Phase 4 adds a lock-file watch workflow and a protected-environment
publish workflow plus a runbook in
[`PLUGIN_CATALOG_AUTOMATION.md`](PLUGIN_CATALOG_AUTOMATION.md); those
workflows have been authored and locally YAML/shell-validated but not yet run
on GitHub runners, and publishing remains blocked until the upstream data pins
and license decisions in `plugins/upstreams.lock.json` are resolved. Until
then, the owner can still build and publish manually as described below.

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

Build each bundle from the current source tree before building the catalog.
The existing per-engine builders and legacy installers remain available:

```sh
# Classic espeak bundle + catalog fragment (wrapper around the legacy builder)
make espeak-plugin-bundle \
  ESPEAK_SIGNING_KEY="$HOME/.config/voicego/signing/plugin-catalog-ed25519.pem" \
  ESPEAK_KEY_ID=voicego-catalog-2026 \
  ESPEAK_PLUGIN_OUT=build/espeak-plugin-bundles \
  ESPEAK_W6_FLAGS=--force
# Local unsigned test bundle only (never for release)
ESPEAK_W6_FLAGS=--allow-unsigned make espeak-plugin-bundle

make rhvoice-bundle RHVOICE_FLAGS=--force   # -> build/rhvoice-bundle
make piper-bundle PIPER_FLAGS=--force       # -> build/piper-bundle
make newfon-bundle                          # -> build/newfon-bundle
```

`scripts/build_espeak_plugin_bundle.py` accepts `--input-dir`, `--out-dir`
(default `build/plugin-bundles`), `--signing-key`, `--key-id`, `--go`,
`--espeak-root`, `--include-dir`, `--lib-dir`, `--license`, `--url-base`,
`--catalog-out`, `--espeak-data-manifest PATH`, `--allow-unsigned`, and
`--force`. It runs the legacy `cmd/voicego-engine-espeak/build_bundle.py` into
a scratch directory, checks the legacy manifest/files, requires
`voicego-engine-espeak` (`0755`), `espeak.example.toml` (`0644`), and a
classic `*-LICENSE.txt`, then emits:

- `espeak-<version>-linux-<arch>.tar.gz` with a flat schema-2 `plugin.json`
  (classic espeak `runtime_config`, runtime requirements, and the
  catalog-owned `espeak-data` asset descriptor), protocol major 1/min minor 0;
- a `.sha256` checksum;
- optionally `plugin.json.sig` (ed25519, PKCS#8 PEM private key) and, under
  `--catalog-out`, a schema-2 catalog fragment plus its `.sig` signed over
  `voicego-plugin-index-v2\n`. `--catalog-out` requires both `--signing-key`
  and `--espeak-data-manifest PATH` (the pinned `espeak-data` build manifest);
  `--espeak-data-manifest` is rejected without `--catalog-out`.

The legacy `cmd/voicego-engine-espeak/build_bundle.py` itself still emits
schema-1 data only as an internal input; `scripts/build_plugin_catalog.py`
rejects a prebuilt schema-1 espeak archive and requires a schema-2 manifest.

The other builders keep these conventions:

- **RHVoice**: `make rhvoice-bundle` (or `cmd/voicego-engine-rhvoice/build_bundle.py`
  through `install-linux.sh --build-only`); the installer
  `cmd/voicego-engine-rhvoice/install-linux.sh` installs into
  `$XDG_DATA_HOME/voicego/plugins`, creates
  `$XDG_CONFIG_HOME/voicego/engines/rhvoice.toml`, appends an enabled stanza to
  the user `voicego.toml`, backs up under `$XDG_STATE_HOME/voicego/backups/`,
  rolls back on failure, and validates with `voicego-plugin check` and
  `voicegod -lint`. RHVoice native libraries remain system supplied and are
  preflighted (`libRHVoice.so.5`); voice data is system/user supplied
  (`/usr/share/RHVoice`) or installed as catalog data assets (§0.2), and the
  catalog manifest is schema 2 with `language` and `voice` asset kinds bound
  to the `rhvoice_data` requirement.
- **piper**: `make piper-bundle` / `cmd/voicego-engine-piper/build_bundle.py`;
  the legacy builder still emits a schema-1 local bundle that carries
  `libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so` and
  `libonnxruntime.so` and writes a config pointing at `models_path` (default
  `~/.local/share/voicego/models`). It never downloads models and preflights
  require the model directory to exist and be non-empty. The published catalog
  instead assembles a schema-2 piper manifest with model assets (§8.3); catalog
  installs can provision curated models (§0.2) or use user-supplied VITS
  models.
- **newfon**: `make newfon-bundle` (`cmd/voicego-engine-newfon/build.py --out
  build/newfon-bundle`, requiring network and the native toolchain; output must
  be absent/empty) and `install-linux.sh`, with data under
  `$XDG_DATA_HOME/voicego/newfon`. The bundle carries
  `librulexdb-newfon.so.2`, `rulex.db` and the `ru_RU.KOI8-R` locale and
  enumerates four Russian voices; bundle mode performs no network access.
- **classic espeak**: use the signed schema-2 bundle from
  `scripts/build_espeak_plugin_bundle.py` with
  `voicego plugin install --file` or the catalog; catalog installs can
  provision `espeak-data` as a data asset or preflight system/user data. The
  legacy `cmd/voicego-engine-espeak/install-linux.sh` remains for compatibility
  and is not the v2.7 managed-plugin path.

Each catalog archive is `<engine>-<version>-linux-<arch>.tar.gz` and is flat
at the archive root: `plugin.json`, optional `plugin.json.sig`, the engine
binary and supporting libraries/data files all sit at the top level, with no
wrapper directory. Installers must not start, stop, or reload services or play
audio; users reload explicitly with `voicego ctl reload`.

### 8.3 Building, signing and publishing the full catalog

`scripts/build_plugin_catalog.py` packages legacy schema-1 engine directories
(or a prebuilt classic-espeak archive) into deterministic USTAR `.tar.gz`
bundles plus `.sha256` sidecars, emits schema-2 manifests for `rhvoice`,
`piper` and classic `espeak` and a schema-1 manifest for `newfon`, writes the
schema-2 `plugin-index-v2.json` (`schema_version: 2`), and signs the index over
`voicego-plugin-index-v2\n` and each unsigned inner manifest with the external
key. The schema-2 cutover is non-breaking: the frozen legacy
`plugin-index.json`/`.sig` for shipped 2.7.x clients is never regenerated or
replaced, while the new CLI reads only `plugin-index-v2.json`. Its defaults
match the published catalog: `--engines rhvoice,piper,newfon` (classic `espeak`
is added automatically when `--espeak-bundle` or `--espeak-legacy-dir` is
given), `--out-dir build/catalog`, `--key-id voicego-catalog-2026`,
`--url-base https://github.com/Ravino/voicego/releases/download/plugin-catalog/`,
and `--release-repo Ravino/voicego`. Asset URLs are written to the catalog; no
GitHub API is used to build it.

Catalog data assets are supplied as pinned data build manifests with the
repeatable flag `--data-manifest ENGINE=PATH`. It is required for every
selected schema-2 data engine (`rhvoice`, `espeak`) and rejected for engines
not selected; `piper` model descriptors carry their pinned upstream digests in
the metadata, so no data manifest is needed for piper. Each manifest is JSON
with `schema_version: 1`, `engine`, `recipe`
(`rhvoice-data-build-v1` or `espeak-classic-data-build-v1`), and `assets[]`
entries containing `id`, `asset_version`, optional `archive`, `path`, `sha256`,
`size`, `license`, `license_url`, `license_class`. The builder verifies each
archive's SHA-256 and size before assembling descriptors and stages the
archives and `.sha256` sidecars beside the plugin bundles.

Build the data assets first with the recipe scripts (each requires an explicit
`--input` and never reads host system data implicitly):

```sh
# RHVoice 1.18.5 data tree (languages/ + voices/ shape) -> 1 language + 18 voices
python3 scripts/build_rhvoice_data_assets.py \
  --input /path/to/rhvoice-1.18.5-data \
  --out-dir build/data-assets \
  --manifest-out build/data-assets/rhvoice-data-manifest.json
# Classic eSpeak 1.48.04 espeak-data tree -> espeak-data
python3 scripts/build_espeak_data_asset.py \
  --input /path/to/espeak-1.48.04/espeak-data \
  --out-dir build/data-assets \
  --manifest-out build/data-assets/espeak-data-manifest.json
```

Both scripts accept `--out-dir`, `--manifest-out`, `--asset-version`,
`--source-url`, `--source-revision`, `--license-map` and `--dry-run`; RHVoice
also accepts `--language`, `--language-tag` and `--voices`. Defaults are RHVoice
1.18.5 / classic Debian eSpeak 1.48.04, asset version `1.0.0`, and output
`<id>-<asset_version>.tar.gz` plus a manifest named
`<engine>-data-manifest.json` in `--out-dir`.

Run the catalog build from the repository root with the fresh bundles from
§8.2 and the data manifests:

```sh
python3 scripts/build_plugin_catalog.py \
  --engines rhvoice,piper,newfon,espeak \
  --bundle rhvoice=build/rhvoice-bundle \
  --bundle piper=build/piper-bundle \
  --bundle newfon=build/newfon-bundle \
  --espeak-bundle build/espeak-plugin-bundles/espeak-1.0.0-linux-amd64.tar.gz \
  --data-manifest rhvoice=build/data-assets/rhvoice-data-manifest.json \
  --data-manifest espeak=build/data-assets/espeak-data-manifest.json \
  --signing-key ~/.config/voicego/signing/plugin-catalog-ed25519.pem \
  --key-id voicego-catalog-2026 \
  --out-dir build/catalog \
  --force
```

Other flags:

- `--bundle ENGINE=DIR` overrides a legacy bundle directory (repeatable for
  `rhvoice`, `piper`, `newfon`); `--espeak-legacy-dir DIR` converts a legacy
  classic-espeak directory through `scripts/build_espeak_plugin_bundle.py`.
  A prebuilt unsigned espeak archive is signed into a staged archive when
  `--signing-key` is given; the builder rejects a schema-1 espeak bundle and
  requires the schema-2 manifest produced by the wrapper.
- `--arch` defaults to the host architecture (published assets are
  `linux/amd64`); `--revision` overrides the manifest source revision.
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
  checksum verification. Frozen schema-1 index names are rejected; existing
  legacy `plugin-index.json` and `plugin-index.json.sig` assets on the release
  are left untouched. The release is created with `--latest=false` and title
  `voicego plugin catalog`, so it never becomes the "latest" release.
  Publishing is opt-in and refused for unsigned builds.

Before CI/automated publication can run, validate the lock file with
`python3 scripts/plugin_upstreams.py validate --lock plugins/upstreams.lock.json`
(add `--require-pinned` once all pending pins are filled). The watch workflow
reports upstream changes as a review summary; the publish workflow uses a
protected signing environment and the same immutable-upload rules; see
[`PLUGIN_CATALOG_AUTOMATION.md`](PLUGIN_CATALOG_AUTOMATION.md).

Current publish blocker: `plugins/upstreams.lock.json` still marks the expected
RHVoice and classic eSpeak data archives (`rhvoice-lang-ru`, 18
`rhvoice-voice-*` assets, and `espeak-data-1.0.0.tar.gz`) as `needs_pin` with
null SHA-256/size. Those digests must come from actual reproducible builds
from human-pinned upstream inputs and never be invented; the RHVoice native
library license (GPLv2 vs LGPL-2.1-or-later/GPLv3+, MAGE) and non-Irina voice
licenses also need review before a release. Until then `--require-pinned`
fails, the workflows are expected to block before build/publish, and no
schema-2 catalog with data assets has been published. Validate the generated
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

Then publish by adding `--publish` to the build command (or publish the same
outputs manually to the `plugin-catalog` release). Keep older versioned
archives on the release so pinned installs (`voicego plugin install
<name>@<version>`) keep working; re-runs skip identical immutable assets and
replace only the signed index/sidecar metadata.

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

- **Phase 1 (implemented):** schema-2 manifests/catalog, `plugin-index-v2.json`
  cutover with frozen schema-1 index, asset commands/flags, asset ledger, host
  selection, display-only license metadata, absent-key seeds, piper models as
  assets.
- **Phase 2 (implemented in the tree, data publish pending):** generic asset
  layer with structured layout validators (`generic_tree`, `piper_vits`,
  `rhvoice_data`, `espeak_data`), catalog-provider preflight/seeding, RHVoice
  Russian language + 18 voice assets and classic `espeak-data` descriptors,
  data build recipes and manifests (`rhvoice-data-build-v1`,
  `espeak-classic-data-build-v1`), schema-2 catalog emission for piper,
  rhvoice and espeak, and schema-2 espeak wrapper. Data archives are not
  published: `plugins/upstreams.lock.json` marks RHVoice/eSpeak artifacts
  `needs_pin` (null SHA-256/size) until human-pinned reproducible builds, and
  RHVoice library/voice license review is pending. Without those inputs no
  publishable schema-2 catalog with data assets exists.
- **Phase 3 (pending):** bundled native libraries, catalog `library` assets,
  and the baseline build/smoke container matrix are planned and not
  implemented.
- **Phase 4 (implemented, not run on runners):** `plugins/upstreams.lock.json`,
  `scripts/plugin_upstreams.py validate|watch`, the
  `.github/workflows/plugin-catalog-watch.yml` and
  `plugin-catalog-publish.yml` workflows, immutable versioned-asset upload
  checks, protected sign-publish environment, and the runbook in
  [`PLUGIN_CATALOG_AUTOMATION.md`](PLUGIN_CATALOG_AUTOMATION.md). The workflow
  YAML/shell was validated locally only; publish is blocked on the pending
  pins and license decisions.
- **Phase 5 (pending):** network voices, catalog `library` assets and extension
  (`voicego plugin ext`) commands are not implemented.
- Local/legacy `cmd/voicego-engine-piper/build_bundle.py` builds and all
  `cmd/voicego-engine-*/install-linux.sh` scripts still emit/expect schema-1
  bundles; they remain for the old flow and will be removed or replaced later.
  Only the catalog builder (and the espeak wrapper) assembles schema-2
  bundles today; `newfon` stays schema-1 in the schema-2 catalog.
- Asset installs rely on the signed catalog plus per-asset SHA-256
  verification; there is no separate per-asset signature. Downloads are not
  resumed.
- The new CLI has no schema-1 catalog reader; it reads `plugin-index-v2.json`
  only. Local piper model trees created by 2.7.x are reported `unmanaged` and
  are never migrated, updated or removed automatically.
- Catalog publication (`plugin-catalog`) is manual (`--publish`) or via the
  protected CI publish workflow, which is not yet unblocked; the watch workflow
  opens review output rather than auto-merging upstream changes.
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
| ADRs | [`adr/0017-voicego-ctl-and-plugin-distribution.md`](adr/0017-voicego-ctl-and-plugin-distribution.md), [`adr/0018-language-scoped-voice-name-uniqueness.md`](adr/0018-language-scoped-voice-name-uniqueness.md), [`adr/0019-plugin-assets-contract.md`](adr/0019-plugin-assets-contract.md) |
