# Engine Plugin Distribution (v2.7)

User, operator and publisher guide for the published plugin catalog, engine
plugin bundles, safe installation, trust, and rollback. Section 0 covers using
the default catalog; sections 1–7 are the format and trust reference; section
8 is the maintainer build, sign and publish runbook. It complements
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
https://github.com/Ravino/voicego/releases/download/plugin-catalog/plugin-index.json
```

Its detached Ed25519 signature is `plugin-index.json.sig` beside it, signed
with key id `voicego-catalog-2026`. Release builds of the `voicego` CLI embed
the project public key, so no trust flag is needed. The published assets are
Linux `amd64` only and require voicego 2.7.0 or newer; there are no Windows or
macOS bundles.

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
| `espeak` (classic) | 1.0.0 | system `libespeak.so.1` (`libespeak1` + `espeak-data` on Debian/Ubuntu; `espeak` on Arch/Fedora) |
| `rhvoice` | 1.0.1 | system `libRHVoice.so.5` (`librhvoice5`) and voice data under `/usr/share/RHVoice` (for example `rhvoice-russian`, `rhvoice-english`) |
| `piper` | 1.0.0 | bundled sherpa-onnx/ONNX Runtime libraries; a VITS model directory that exists and is non-empty under the effective `models_path` (default `~/.local/share/voicego/models`); curated models can be provisioned by `plugin install piper` |
| `newfon` | 0.3.0 | none beyond a shared libc; the Rulex library, `rulex.db` and locale are bundled; four Russian voices |

RHVoice libraries and voice data remain system packages and are preflighted;
the catalog metadata includes the distro package hints shown by `info`.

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
Installing as root is refused (exit 2). For `piper`, install can also download
and install curated voice models from the signed catalog (§0.2); pass
`--no-models` to skip that step and keep the engine-only install.

Manage installed plugins with:

```sh
voicego plugin update --all --check   # check for newer catalog versions
voicego plugin update rhvoice
voicego plugin rollback rhvoice       # return to the previous activated version
voicego plugin remove rhvoice         # --purge also deletes the seeded engine config
```

`update` replaces the engine bundle only; it does not add, refresh or remove
installed models. `remove` (with or without `--purge`) keeps model files and
the model ledger, and model removal is manual until standalone model commands
are implemented (§9).

There is no separate `voicego plugin check` command: upgrade checks use
`voicego plugin update --check`, and plugin authors use the developer CLI
`voicego-plugin check` for bundle conformance. Exit codes are `0` ok, `1`
operational/I/O, `2` usage/policy (including a missing trust key or root
invocation), `3` signature/validation failure, `4` runtime preflight,
conformance or reload failure, and `5` conflict.

### 0.2 Piper model provisioning

`voicego plugin install piper[@V]` can also download and install curated VITS
models listed under the catalog version's `model_assets` (§1.1). The engine
and its models are installed together:

```sh
voicego plugin install piper --yes           # recommended model
voicego plugin install piper --model en_US-amy-low --offline
voicego plugin install piper --all-models --yes
voicego plugin install piper --no-models     # engine only
```

- `--model ID` (repeatable) selects catalog models; `--all-models` selects
  every catalog model for the host; `--no-models` skips models. `--no-models`
  cannot be combined with `--model` or `--all-models`, and `--all-models`
  cannot be combined with `--model` (usage error, exit 2).
- On an interactive terminal the plan lists each model's id, display name,
  size, license and destination, preselects the recommended model and asks for
  confirmation (default no). Non-interactive runs need `--yes` or an explicit
  `--model`/`--all-models` selection, otherwise install fails with exit 2.
- Model downloads require a verified catalog signature; `--allow-unsigned`
  never downloads models (`refusing to download models from an unsigned
  catalog`, exit 2). Trust and consent gates apply only when a selected model
  actually needs downloading; already-installed selections are no-ops.
- Archives are cached at `$XDG_CACHE_HOME/voicego/downloads/<sha256>` and their
  size and SHA-256 are re-verified on every use (a corrupted or tampered cache
  entry is a validation error, exit 3, until the file is deleted manually).
  Downloads are not resumed; `--offline` accepts only an already-verified
  cached catalog and cached archives.
- Models are installed under the effective piper `models_path` (an existing
  non-empty config value, otherwise the requirement default
  `~/.local/share/voicego/models`), each at its catalog `install_path`
  directory with a `.voicego-model.json` marker. Managed models are recorded
  in `$XDG_STATE_HOME/voicego/models/piper.json` (schema 1, mode 0600). An
  existing destination directory not owned by the ledger, or a managed model
  directory whose files were modified, conflicts with exit 5.
- On a fresh seeded piper config, `default_voice` and `default_language` are
  set to the installed/selected model when needed; existing operator configs
  are never rewritten. `--no-models` still requires an existing non-empty piper
  model directory at preflight (exit 4).
- `--dry-run` prints the engine and model plan without installing the bundle or
  downloading/installing models (the catalog cache and mutation lock may still
  be touched).
- `voicego plugin info piper` lists catalog and managed models with size,
  license, destination and state (`installed`, `available`, `unmanaged`,
  `modified`, `missing`); JSON output includes `models` and `models_path`.

The current catalog provides `ru_RU-irina-medium` (recommended, Russian
Irina medium) and `en_US-amy-low` (English Amy low), both from the
k2-fsa/sherpa-onnx release tag `tts-models`. Each entry links the upstream
`MODEL_CARD` for license terms; no SPDX identifier is asserted.

Not yet implemented: standalone `voicego plugin model list|install|remove`
commands, model reporting/refresh in `plugin update`, and model removal in
`plugin remove --purge` (see §9). Updating the engine leaves installed models
untouched; remove model files and the ledger entry manually to uninstall a
model.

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
voicego plugin search --index https://example.org/plugin-index.json \
  --trust-key ~/.config/voicego/trust-keys.json
voicego plugin install espeak --index ./build/catalog/plugin-index.json \
  --trust-key ~/.config/voicego/trust-keys.json
```

`--index URL|PATH` and `VOICEGO_PLUGIN_INDEX` override the default catalog.
Remote catalogs must be HTTPS (TLS 1.3 minimum; plain HTTP only for loopback
tests) and never redirect from HTTPS to HTTP; `file://` is accepted for local
indexes. A local `--index PATH` cannot be combined with `--offline`. Global
`--json`, `--quiet` and `--config` flags are listed in [`CLI.md`](CLI.md).

---

## 1. Catalog and bundle formats

### 1.1 Catalog (`plugin-index.json`, schema 1)

The default catalog is the static release asset at:

```
https://github.com/Ravino/voicego/releases/download/plugin-catalog/plugin-index.json
```

The release tag `plugin-catalog` is fixed. The catalog is a plain JSON file
with the signature beside it (`plugin-index.json.sig`); no GitHub API is used.
Catalogs are capped at 8 MiB and signatures at 256 KiB. Remote fetches are
HTTPS-only (TLS 1.3 minimum) with at most 5 redirects and a 30 s timeout;
plain HTTP is accepted only for loopback test hosts. An HTTPS-origin fetch
never redirects to plain HTTP, including a loopback URL
(`refusing redirect from HTTPS: ...`); loopback HTTP origins may keep
redirecting within the loopback/HTTPS policy. Asset URLs follow the same
policy: `file:` URLs are rejected in remote catalogs and accepted only in a
local `--index`/`VOICEGO_PLUGIN_INDEX` catalog, where they must be
`file:///absolute/path` with no host, query, or fragment.

Schema 1 fields:

```json
{
  "schema_version": 1,
  "generated_at": "2026-12-22T12:00:00Z",
  "plugins": {
    "espeak": {
      "engine": "espeak",
      "display_name": "Classic eSpeak",
      "description": "...",
      "source_repo": "https://github.com/Ravino/voicego",
      "publisher_key": "",
      "tags": ["espeak", "classic"],
      "versions": {
        "2.7.0": {
          "plugin_version": "2.7.0",
          "engine_protocol": {"major": 1, "min_minor": 0},
          "min_voicego": "2.7.0",
          "voices": {},
          "config_schema": {},
          "model_requirements": null,
          "assets": [
            {
              "variant": "linux-amd64",
              "os": "linux",
              "arch": "amd64",
              "url": "https://github.com/Ravino/voicego/releases/download/plugin-catalog/espeak-2.7.0-linux-amd64.tar.gz",
              "sha256": "<64 lowercase hex>",
              "size": 1234567,
              "format": "tar.gz"
            }
          ]
        }
      }
    }
  }
}
```

- `plugins` is keyed by engine name; `versions` is keyed by plugin version.
  `engine`, `display_name`, `description`, `source_repo`, `publisher_key`,
  `tags`, `voices`, `config_schema`, `model_requirements`, and asset `format`
  are metadata. Asset `variant`, `os`, `arch`, `url`, `sha256`, and `size`
  are required and drive selection/verification.
- `model_assets` is an optional per-version array (additive within schema 1;
  older clients ignore it) of curated downloadable models (§0.2). Each entry
  has `id`, `display_name`, `language`, `voice`, `license`, `license_url`,
  `recommended`, `install_path`, and an `assets` array with the same
  `variant`/`os`/`arch`/`url`/`sha256`/`size` plus `format` (`tar.gz` or
  `tar.bz2`) fields. `id` is unique within a version; assets are chosen for
  the host platform like bundle assets. The current piper version lists
  `ru_RU-irina-medium` (recommended) and `en_US-amy-low`.
- `publisher_key` is optional per plugin; when present it must parse as an
  Ed25519 public key (PEM, hex, base64, or `ed25519:`-prefixed base64; an
  invalid value fails catalog validation with exit 3) and pins bundle
  verification for that plugin (§2).
- Each version key is a semantic version. `plugin_version` is required,
  non-blank, semantic-version valid, and semver-equivalent to its version key
  (`1.0.0+build1` is equivalent to `1.0.0`).
- Each asset requires `variant`, `os`, and `arch`; `(variant, os, arch)` must
  be unique within a version, `url` must pass the URL policy above, `sha256`
  must be 64 hex digits, and `size` must be positive.
- Version compatibility is checked against `engine_protocol` (major 1,
  `min_minor` no greater than the host's protocol minor) and `min_voicego`.
- `SelectAsset` chooses the newest compatible version (or an explicit
  `@version`/`--version`) and a matching `os`/`arch` asset. `--variant`
  selects a named variant; otherwise the highest-ranked matching asset is
  used. Unknown asset `format` values do not replace `.tar.gz` bundles.
- Entries incompatible with the running voicego are filtered from search and
  install and reported as warnings when relevant.

`voicego plugin` caches the verified catalog under
`$XDG_CACHE_HOME/voicego/catalog/plugin-index.json` with its `.sig`. If a
network fetch fails, a verified cached copy is used with a warning; `--offline`
never touches the network and requires a verified cache.

### 1.2 Bundle manifest (`plugin.json`, schema 1)

A bundle is a flat `.tar.gz` containing `plugin.json`, optional
`plugin.json.sig`, and the files listed in `plugin.json`. The manifest is at
most 1 MiB; signature files at most 256 KiB. Contained metadata and template
reads (`plugin.json`, signatures, config templates, configs, and drop-in
inspection) are also capped at 1 MiB per regular file and do not follow
symlinks. Unknown JSON fields are ignored for additive compatibility within
schema 1. Structural validation rejects malformed or trailing JSON and any
`schema_version` other than `1`.

Required and common fields:

| Field | Meaning |
|---|---|
| `schema_version` | Must be `1`. |
| `engine` | Engine name, `[A-Za-z0-9][A-Za-z0-9._-]*`, at most 64 bytes; the binary must be named `voicego-engine-<engine>`. |
| `plugin_version` | Semantic version (`MAJOR.MINOR.PATCH`, optional prerelease/build). |
| `display_name`, `description`, `publisher`, `tags` | Human-facing metadata. |
| `source.url` (`revision` optional) | Required provenance URL. |
| `engine_defaults.load` | `eager` or `lazy` (default behavior is host default eager). |
| `engine_defaults.config_template` | Optional relative path to a `0644` file listed in `files`; used to seed the user config. |
| `compatibility.engine_protocol` | Required `{major, min_minor}`; major must be `1`, `min_minor` must be supported by the host. |
| `compatibility.min_voicego` | Required semantic version; installs are refused below it. |
| `runtime.requirements` | Optional preflight list (§1.3). |
| `runtime.model_requirements` | Accepted extension point; displayed by `info`, preflighted, and for piper paired with catalog `model_assets` model provisioning. |
| `files` | Non-empty map of relative path to `{sha256, size, mode}`. |
| `voices` | Optional `{mode, items}` where `mode` is `dynamic` or `enumerated`. |
| `config_schema` | Optional schema-1 configuration schema used for editing and validation; an unsupported schema version warns and falls back to generic editing. |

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

### 1.3 Runtime requirements and model extension point

`runtime.requirements` entries have `id`, `kind`, `provided_by`, and optional
fields:

- `kind`: `library`, `data_dir`, or `model_dir`.
- `provided_by`: one or more of `system`, `bundled`, `user`.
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
directory exists and is non-empty (or that a staged catalog model lies within
it during `plugin install piper`, §0.2). Other engines' `model_dir` entries
still require the model files to be installed manually.

Catalog `model_assets` are downloaded and installed only by
`voicego plugin install piper` when explicitly selected or confirmed (§0.2);
other installers and the bundle builder never download models.

---

## 2. Trust model

Catalog and manifest signatures use ed25519 over domain-separated bytes:

- Catalog signature domain: `voicego-plugin-index-v1\n`.
- Bundle manifest signature domain: `voicego-plugin-manifest-v1\n`.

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

Only single-member `.tar.gz` archives are accepted. Trailing compressed or tar
bytes, corrupt streams, and additional gzip members are rejected. A bundle may
contain regular files and explicit directories only:

- Links, devices, FIFOs, and files with special mode bits are rejected.
- Paths must be canonical relative POSIX paths: no absolute paths, `.`/`..`
  components, empty or duplicate separators, backslashes, NULs, components
  over 255 bytes, or paths over 1024 bytes.
- Duplicate entries and file/directory conflicts are rejected.
- Limits: at most 4096 files, 512 MiB per file, 2 GiB extracted, and 256 MiB
  compressed. Contained metadata and template reads (manifest, signatures,
  config templates, configs, drop-ins) are capped at 1 MiB and reject
  symlinks even though archive payload files may be larger.
- File modes are limited to `0644` and `0755`; directory modes to `0755` and
  `0700`.
- Every extracted file must be listed in `plugin.json`; unlisted files and
  metadata files are rejected during extraction. Manifest file hashes, sizes,
  and modes are verified before the files are made visible.
- Structural failures are validation errors (exit 3); extraction writes
  private files with `O_EXCL|O_NOFOLLOW` and verifies them before use.

Legacy bundles that contain a legacy `manifest.json` layout are not accepted
by `voicego plugin install --file`; use the schema-1 `plugin.json` bundle
format described above. Compression other than gzip (for example zstd) is not
supported.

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
| `$XDG_STATE_HOME/voicego/models/<engine>.json` | Managed catalog-model ledger (schema 1, mode `0600`): model ids, paths, SHA-256, file counts/sizes and tree hashes. |
| `<models_path>/<install_path>/` | Installed model directory (default `<models_path>` is `~/.local/share/voicego/models`), with a `.voicego-model.json` marker. |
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
does not exist. Existing user config is never overwritten. `info` reports
whether the drop-in or config was modified outside plugin management. External
modification is a conflict for `update`/`remove` unless explicitly forced.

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
- `voicego plugin remove <name> [--purge]` removes the managed drop-in and
  version directories, retaining the config by default. `--purge` also deletes
  the engine config only if it is unchanged since installation (or with
  `--force`), with a warning when force is required. Modified drop-ins or
  configs conflict unless `--force`; removal moves version directories to
  `.trash/`. `--purge` on a TTY prompts (default No); non-interactively it
  requires `--yes` or `--force`. `uninstall` is an alias for `remove`.
  Managed catalog models and the model ledger are not removed by `remove` or
  `--purge`.
- `--dry-run` prints the plan (version directory, symlink target, drop-in,
  config and model actions, trash directory, requirement checks) without
  installing or downloading; the catalog cache and `mutation.lock` may still be
  touched.
- `piper` install also provisions catalog models (§0.2) through the same
  journaled transaction; `update` changes only the engine bundle and leaves
  models and `models_path` unchanged.

---

## 7. Conformance and auto-reload

Install, update, and rollback validate the seeded/existing engine config
against the manifest `config_schema` (`lint.ValidateEngineConfig`; failures
are exit 3), preflight `runtime.requirements` (exit 4 on missing required
items), and run the black-box conformance suite (`enginetest.CheckBinaryContext`,
default 60 s timeout) against the staged binary. Conformance checks the binary
basename, `VOICEGO_PLUGIN_CONFIG` handling, handshake/catalog contract,
including language-scoped voice uniqueness. `--no-check` skips the conformance
run but still performs file preflight; a preflight failure is exit 4. For
piper model installs, preflight accepts a staged model inside the models path
and conformance runs against the seeded config reconciled with the selected
model voices.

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
(§8.4). No CI job signs or publishes the catalog; publication is a manual
owner/release step.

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
`--catalog-out`, `--allow-unsigned`, and `--force`. It runs the legacy
`cmd/voicego-engine-espeak/build_bundle.py` into a scratch directory, checks
the legacy manifest/files, requires `voicego-engine-espeak` (`0755`),
`espeak.example.toml` (`0644`), and a classic `*-LICENSE.txt`, then emits:

- `espeak-<version>-linux-<arch>.tar.gz` with a flat schema-1 `plugin.json`,
  classic espeak `config_schema`, `min_voicego = "2.7.0"`, and protocol major
  1/min minor 0;
- a `.sha256` checksum;
- optionally `plugin.json.sig` (ed25519, PKCS#8 PEM private key) and a catalog
  fragment plus `plugin-index.json.sig` under `--catalog-out`.

The other builders keep these conventions:

- **RHVoice**: `make rhvoice-bundle` (or `cmd/voicego-engine-rhvoice/build_bundle.py`
  through `install-linux.sh --build-only`); the installer
  `cmd/voicego-engine-rhvoice/install-linux.sh` installs into
  `$XDG_DATA_HOME/voicego/plugins`, creates
  `$XDG_CONFIG_HOME/voicego/engines/rhvoice.toml`, appends an enabled stanza to
  the user `voicego.toml`, backs up under `$XDG_STATE_HOME/voicego/backups/`,
  rolls back on failure, and validates with `voicego-plugin check` and
  `voicegod -lint`. RHVoice libraries and voice data remain system/user
  supplied and are preflighted; the catalog manifest records
  `libRHVoice.so.5` and `/usr/share/RHVoice`.
- **piper**: `make piper-bundle` / `cmd/voicego-engine-piper/build_bundle.py`;
  the bundle carries `libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so` and
  `libonnxruntime.so` and writes a config pointing at `models_path` (default
  `~/.local/share/voicego/models`). The builder and bundle never download
  models and preflight requires the model directory to exist and be non-empty;
  catalog installs can provision curated models (§0.2) or use user-supplied
  VITS models.
- **newfon**: `make newfon-bundle` (`cmd/voicego-engine-newfon/build.py --out
  build/newfon-bundle`, requiring network and the native toolchain; output must
  be absent/empty) and `install-linux.sh`, with data under
  `$XDG_DATA_HOME/voicego/newfon`. The bundle carries
  `librulexdb-newfon.so.2`, `rulex.db` and the `ru_RU.KOI8-R` locale and
  enumerates four Russian voices; bundle mode performs no network access.
- **classic espeak**: prefer the signed schema-1 bundle and
  `voicego plugin install --file` (or the catalog). The legacy
  `cmd/voicego-engine-espeak/install-linux.sh` remains for compatibility and
  is not the v2.7 managed-plugin path.

Each catalog archive is `<engine>-<version>-linux-<arch>.tar.gz` and is flat
at the archive root: `plugin.json`, optional `plugin.json.sig`, the engine
binary and supporting libraries/data files all sit at the top level, with no
wrapper directory. Installers must not start, stop, or reload services or play
audio; users reload explicitly with `voicego ctl reload`.

### 8.3 Building, signing and publishing the full catalog

`scripts/build_plugin_catalog.py` packages legacy engine directories (or a
prebuilt classic-espeak archive) into deterministic USTAR `.tar.gz` bundles
plus `.sha256` sidecars, generates `plugin-index.json`, and signs the index
and each unsigned inner manifest with the external key. Its defaults match the
published catalog: `--engines rhvoice,piper,newfon` (classic `espeak` is added
automatically when `--espeak-bundle` or `--espeak-legacy-dir` is given),
`--out-dir build/catalog`, `--key-id voicego-catalog-2026`, `--url-base
https://github.com/Ravino/voicego/releases/download/plugin-catalog/`, and
`--release-repo Ravino/voicego`. Asset URLs are written to the catalog; no
GitHub API is used to build it. Run from the repository root with the fresh
bundles from §8.2:

```sh
python3 scripts/build_plugin_catalog.py \
  --engines rhvoice,piper,newfon,espeak \
  --bundle rhvoice=build/rhvoice-bundle \
  --bundle piper=build/piper-bundle \
  --bundle newfon=build/newfon-bundle \
  --espeak-bundle build/espeak-plugin-bundles/espeak-1.0.0-linux-amd64.tar.gz \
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
  `--signing-key` is given.
- `--arch` defaults to the host architecture (published assets are
  `linux/amd64`); `--revision` overrides the manifest source revision.
- `--generated-at` records a timestamp in the index; it is omitted by default
  so identical inputs produce byte-identical catalogs.
- `--force` overwrites existing outputs and removes a stale unsigned index
  signature. `--allow-unsigned` is a local dry run: it omits `publisher_key`,
  `plugin.json.sig` and `plugin-index.json.sig`, and cannot be combined with
  `--publish`.
- `--publish` creates or updates the release tag `plugin-catalog` in
  `--release-repo` (default `Ravino/voicego`) via the GitHub CLI (`gh` must be
  on `PATH`) and uploads the archives, `.sha256` sidecars, `plugin-index.json`
  and `plugin-index.json.sig` with `gh release upload --clobber`. The release
  is created with `--latest=false` and title `voicego plugin catalog`, so it
  never becomes the "latest" release. Publishing is opt-in and refused for
  unsigned builds.

Before publishing, verify the generated catalog with a built `voicego` CLI and
a public trust-key file (for a local `--index PATH`, do not pass `--offline`):

```sh
cat > build/catalog/trust.json <<'EOF'
{"key_id": "voicego-catalog-2026", "public_key": "<base64 publisher_key printed by the build>"}
EOF
voicego plugin search --index build/catalog/plugin-index.json \
  --trust-key build/catalog/trust.json --json
voicego plugin info rhvoice \
  --index build/catalog/plugin-index.json \
  --trust-key build/catalog/trust.json
```

Then publish by adding `--publish` to the build command (or publish the same
outputs manually to the `plugin-catalog` release). Re-runs replace assets on
the fixed tag idempotently; keep older versioned archives on the release so
pinned installs (`voicego plugin install <name>@<version>`) keep working.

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

## 9. Limitations in v2.7

- Model provisioning is partial (Phase 1). Only `voicego plugin install piper`
  downloads curated catalog `model_assets`; other engines still require manual
  models. There are no standalone `voicego plugin model list|install|remove`
  commands, `plugin update` neither reports nor refreshes models, and
  `plugin remove --purge` keeps models and the model ledger, so model removal
  is manual. Model assets rely on the signed catalog plus per-asset SHA-256
  verification; there is no separate per-model signature, downloads are not
  resumed, and a corrupted cache file must be deleted manually.
- Catalog publication (`plugin-catalog`) and AUR updates are manual; CI
  catalog auto-publication is not implemented.
- Only `.tar.gz` bundles are accepted; zstd-compressed archives are not
  supported.
- Catalog signatures and manifests are ed25519 only; no X.509 is supported,
  and key rotation is manual (§8.5) with no expiry or automatic rollover.
- Plugin distribution is user-scoped. Installing plugins as root is refused;
  system-wide engines use the distribution package layout and core metadata.
- No plugin-level dependency resolver is provided: each plugin's runtime
  requirements are preflighted independently against the local system.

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
| ADRs | [`adr/0017-voicego-ctl-and-plugin-distribution.md`](adr/0017-voicego-ctl-and-plugin-distribution.md), [`adr/0018-language-scoped-voice-name-uniqueness.md`](adr/0018-language-scoped-voice-name-uniqueness.md) |
