# Plugin and engine distribution — architecture report (supporting ADR-0017)

- **Author:** architect
- **Date:** 2026-12-22
- **Status:** design proposal for owner/orchestrator review; design only — no implementation code, no
  edits to ADR-0016 or the working tree (`docs/adr/0016-multi-stream-output.md` is under separate
  review).
- **Scope:** contract for delivering, installing, updating and verifying engine plugins beyond the
  host↔plugin gRPC contract. Repo facts verified 2026-12-22 at `b580758` plus the current unstaged
  ADR-0016 work; licensing of engine/model redistribution is explicitly out of scope.

## 1. Summary

voicego today has a frozen plugin **run-time** contract (gRPC, handshake, discovery, config,
supervision) and two ad-hoc **delivery** mechanisms: distro packages for in-tree engines
(`scripts/build_release.sh`, `packaging/build_packages.sh`) and one bespoke per-user installer
(`cmd/voicego-engine-newfon/install-linux.sh`, ADR-0015). The owner wants users to install voicego
and then add engines from repositories with a built-in command (`voicego plugin install rhvoice`,
`voicego plugin install onnx`, `voicego plugin list`), with the daemon discovering, loading and
running them automatically — while the project ships no engine binaries, voice data or models for
engines it cannot redistribute, and RHVoice plus the ONNX/piper stack move out of the core release.

Recommendation (details in §4):

1. **Delivery contract = versioned bundle + manifest.** A plugin release is a `tar.zst`/`tar.gz`
   containing a signed `plugin.json` (schema 1, extending the Newfon `manifest.json`), the
   `voicego-engine-<name>` binary, optional bundled `lib/` and `data/`, a config template and
   license files. The manifest declares name/version/provenance, host/protocol compatibility,
   hashes/modes of every file, and **runtime requirements** (system library, data directory, model
   directory) with provider alternatives.
2. **Signed catalog for short names.** A project-signed `index.json` maps `rhvoice`/`onnx`/… to
   release assets per version/os/arch/variant and pins each publisher key + asset SHA-256. Local
   files and direct URLs are also installable; signatures are checked, never derived from transport.
3. **One CLI for users: `voicego plugin …`** on a new CGO-free `cmd/voicego` binary; the existing
   `voicego-plugin` stays the developer tool (`init`, `check`). `install`, `list`, `info`,
   `remove`, `update`, plus `search`/`rollback` in later milestones. No sudo required; never
   starts, stops or restarts the daemon.
4. **Immutable versioned install + atomic activation under existing discovery.**
   `$XDG_DATA_HOME/voicego/plugins/<name>/<version>/` holds the bundle; an activation symlink
   `$XDG_DATA_HOME/voicego/plugins/voicego-engine-<name>` points at it. Existing discovery already
   resolves symlinks and checks the resolved file and parent directory (`internal/plugin/discovery.go`,
   `docs/PLUGIN_CONTRACT.md` §2.1); the only host hardening needed is spawning the **pinned resolved
   path** and also checking the entry's parent directory.
5. **Auto-run without violating the trust boundary.** The installer writes a managed config drop-in
   (`$XDG_CONFIG_HOME/voicego/engines.d/<name>.toml`, a single `[[engines.engine]]` entry) and a
   preserved engine config (`$XDG_CONFIG_HOME/voicego/engines/<name>.toml`). Config entries remain
   the execution trust boundary; the drop-in is written only by an explicit user command. The host
   loads drop-ins additively at boot; activation still requires a voicegod restart (new version
   takes effect on next boot; a running daemon keeps the pinned old version).
6. **Runtime dependencies are declared, not guessed.** Three providers: distro packages
   (`librhvoice5`, `rhvoice-russian`), plugin-bundled libraries under `lib/` with `$ORIGIN/lib`
   RPATH (sherpa-onnx/onnxruntime for `onnx`; Newfon's `librulexdb-newfon.so.2` precedent), and
   user-supplied data/models under `$XDG_DATA_HOME/voicego/{models,voices}`. The CLI preflights
   requirements before activation and prints exact package commands or hints; missing soft data
   (models) warns and is reported by `info`.
7. **Migration:** RHVoice and piper/ONNX move to out-of-tree plugin repositories built with the
   bundle builder, published through the catalog; core keeps espeak-ng/espeak. Phases M0–M3 (§5.4)
   with the core release still shipping RHVoice/piper during the transition; core cutover in M3.

## 2. Problem and forces

### 2.1 Current-state audit

- **Run-time contract is frozen and complete; delivery is not.** `docs/PLUGIN_CONTRACT.md` §1–§5
  fixes protocol MAJOR 1 / MINOR 3, SDK `1.3.0`, discovery/permission rules, config schema and trust
  model. It says "config packages install engine binaries mode `0755` into any search directory"
  (§2.2) but defines no distribution format, catalog, installer, update or verification flow.
- **Discovery and trust boundary** (`internal/plugin/discovery.go`; `docs/adr/0007` §2.6–2.9):
  search order is `[engines].plugin_dir` → `$XDG_DATA_HOME/voicego/plugins` →
  `/usr/local/libexec/voicego` → `/usr/libexec/voicego`; only executable regular files named
  `voicego-engine-<name>`; symlinks resolved and resolved file + parent must satisfy
  `mode & 0o022 == 0`; same-directory duplicates fatal; cross-directory shadowing WARN;
  boot-time only. **Only `[[engines.engine]]` entries with `enabled = true` are spawned** — an
  unconfigured discovered binary is never executed. `Discovered.Path` is the entry path (possibly a
  symlink); the resolved path is used only for permission checks today.
- **Root config** (`internal/config/types.go`): `[engines]` (`plugin_dir`, recovery keys) plus
  `[[engines.engine]]` (`name`, `enabled`, `load`, `config`, `validate`, `output_module`). Zero
  configured entries is rejected (`cmd/voicegod/enginedefault.go`); missing binaries of enabled
  entries are warn-excluded except `validate = "strict"`; zero discoverable engines is fatal. There
  is no drop-in directory and the release config (`configs/release/voicego.toml`) ships all four
  engines enabled.
- **Newfon precedent** (`cmd/voicego-engine-newfon/install-linux.sh`, `build.py`, ADR-0015) proves
  the shape: per-user XDG install, refuses root, bundle `manifest.json` schema 1
  (`engine`, `plugin_version`, `pins`, `tags`, `tools`, `patches`, `files{rel:{sha256,mode}}`),
  no symlinks, regular files, explicit modes, hash verification, unlisted-file rejection, license
  files required, `$ORIGIN` RPATH, linkage allow-list, atomic rename, backup/rollback directory,
  config seeded without overwriting, append-only root-config stanza, validation via
  `voicegod -lint` and `voicego-plugin check`, and **never touching services or audio**. What it
  lacks is genericity: every new plugin would copy ~1,500 lines of bash/Python, there is no
  catalog, versioned install, update/rollback/remove command, or integration with the requested
  `voicego plugin` CLI.
- **In-tree engines are coupled to core release/packaging/CI:**
  - RHVoice (`cmd/voicego-engine-rhvoice`, `rhvoice_real` cgo tag, `-lRHVoice`) needs distro
    `librhvoice5`, `librhvoice-audio2`, `rhvoice-russian`/`rhvoice-english` voice packages and
    `/usr/share/RHVoice`; config keys `data_path`, `default_voice`, etc. (`configs/engines/rhvoice.toml`).
  - Piper (`cmd/voicego-engine-piper`, `piper_real`, `github.com/k2-fsa/sherpa-onnx-go-linux
    v1.13.2`) links `libsherpa-onnx-c-api.so*`/`libonnxruntime.so*` from `$ORIGIN/lib`
    (`rpath_real.go`), scans `models_path` (probing `~/.local/share/voicego/models`,
    `/tmp/sherpapiper`, `/usr/share/voicego/piper-models`, …), and streams per sentence via sherpa
    `GenerateWithCallback`. Steady first-chunk ~68 ms, cold load ~1 s, ~50 MiB per resident voice
    (`configs/engines/piper.toml` comments).
  - Release/packaging stages all four engines and the three sherpa/onnxruntime libraries, requires
    them unless `ALLOW_MISSING_ENGINES=1`, ships ONNX/Sherpa licenses, and builds from a source
    snapshot (`scripts/build_release.sh`, `packaging/build_packages.sh`, ADR-0013).
- **Systemd constraints** (`contrib/systemd/voicegod.service`): user unit with
  `ProtectSystem=strict`, `ProtectHome=read-only`, `ReadWritePaths=%S/voicego %t/voicego`,
  `PrivateTmp=false`, `NoNewPrivileges=true`. The daemon can read/execute
  `~/.local/share/voicego/...` and read `~/.config/voicego/...`, but cannot write home. Plugins
  inherit that sandbox: **an installed bundle must be immutable/read-only at runtime**; no engine
  may expect to write inside its bundle. The CLI runs outside the unit and can write XDG paths.
  No AppArmor profile exists in the repo.
- **Out-of-tree build blocker:** the Go module path is `voicego` (not proxy-resolvable); external
  plugins need `replace voicego => …` or `go.work` (`examples/external-engine/`). A separate
  plugin repository cannot build in its own CI until the public SDK is published in some versioned
  form (module on a forge or a release tarball with documented `replace`). Newfon lives in-tree
  partly for this reason.
- **No `voicego` binary exists.** Release ships `/usr/bin/voicegod` and `/usr/bin/voicego-plugin`;
  `voicegod` has `-config`, `-shutdown-grace`, `-lint`, `-version`; `voicego-plugin` has `init`,
  `check`. The owner's requested `voicego plugin install …` requires a new entry point.

### 2.2 Forces

1. **No redistribution by voicego** of engines/voices/models; wrapper code and metadata can ship.
2. **Unprivileged, per-user install** with no sudo when dependencies are bundled or user-supplied;
   distro packages are an acceptable alternative with clear guidance.
3. **Supply-chain integrity**: installed plugins are native code executing with full user rights
   as subprocesses (no seccomp/namespaces; PLUGIN_CONTRACT §5). Verification must be strong, and
   "install" must remain an explicit consent act — no auto-download or auto-enable of discovered
   binaries.
4. **Compatibility**: host protocol/SDK compatibility checks before install; existing discovery,
   config names, SSIP engine names and `voicegod` no-TTS-link invariant unchanged.
5. **Atomic, crash-safe, reversible** install/update/remove that never corrupts a running daemon;
   updates take effect on restart.
6. **Systemd/AppArmor fit**: daemon reads/execs bundles; CLI does writes; runtime state stays in
   `$XDG_STATE_HOME/voicego` / `$XDG_RUNTIME_DIR/voicego`.
7. **Low process overhead** for the daemon: no manifest parsing at boot if avoidable; discovery and
   startup latency unchanged.
8. **Extensible to future engines** (generic ONNX wrapper with user models, eventual streaming)
   without changing the host↔plugin wire contract.

## 3. Options

### 3.1 Delivery mechanism

| Option | Description | Pros | Cons |
|---|---|---|---|
| A. Distro packages only | Engines/runtime libs/voices stay packaged; RHVoice/piper removed from core and left to distro/third-party packages | Simple, trusted, system integration | Requires root; packaging lag and missing engines (ONNX models never fit); no self-serve GitHub install; no single CLI or verification contract |
| B. Per-plugin install scripts (Newfon pattern generalized by copy) | Each plugin repo ships its own installer | Already proven; unprivileged; bundle verification exists | Duplicated security-critical code (~1.5k lines each); no catalog/update/rollback/remove; each script edits configs differently; drift in validation; hard for users to discover |
| C. Generic manifest + signed catalog + `voicego plugin` CLI (**recommended**) | One versioned bundle/manifest contract, one installer core, catalog for short names, plugin repos independent | One audited verification/transaction path; reproducible bundles; updates/removal/rollback; no sudo; supports all three dependency providers; plugins can live in GitHub repos | Requires host drop-in support, SDK publishing, catalog/key governance, and moving engine sources/CI out of core |
| D. Container/OCI/Flatpak/sysext delivery | Ship engines as OCI images or system extensions | Isolation or central registry | Heavy runtime, weak fit with user-session audio/RT and systemd user unit, root for sysext, sandbox diverges from current plugin model; rejected for v1 |

Rejected variants: executing installers embedded in bundles (arbitrary code from catalog, not
verifiable); auto-editing the user's root `voicego.toml` as the primary mechanism (fragile merge,
as Newfon's append-only script shows); daemon watching/installing from a remote catalog (violates
the trust boundary and ADR-0005 restart model).

### 3.2 Where runtime libraries, voices and models come from

| Provider | Fits | Sudo | Verification | Notes |
|---|---|---|---|---|
| System/distro packages | RHVoice (`librhvoice5`, `librhvoice-audio2`, voice packages), espeak-ng | Yes (user runs package manager; CLI only prints commands) | Distro package signing | Smallest download; availability/version varies by distro; no redistribution by voicego |
| Plugin-bundled (`lib/`, `data/`) | sherpa-onnx + onnxruntime for `onnx`; Newfon `librulexdb-newfon.so.2`; optional self-contained RHVoice build by a publisher | No | Manifest SHA-256 + publisher signature + ELF DT_NEEDED allow-list at build/verify | Larger; publisher owns license compliance (out of scope here); loaded via `$ORIGIN/lib` RPATH; immutable at runtime |
| User-supplied data/models | Piper/ONNX model bundles in `$XDG_DATA_HOME/voicego/models`, optional RHVoice data override | No | None by default (user owns files); plugin validates format | Required for `onnx` (users fetch `vits-piper-*.tar.bz2` from sherpa-onnx releases per `docs/INSTALL.md`); CLI prints hints, does not download models in M1/M2 |

**Recommendation:** support all three as declarative `runtime.requirements` in the manifest; the
catalog lists build variants (e.g. `distro`, `bundled`) and the CLI selects the first variant whose
hard requirements preflight cleanly (or the one requested with `--variant`). No silent sudo, no
automatic package installation, no model downloads in v1.

## 4. Recommended contract

### 4.1 Plugin manifest — `plugin.json`, schema 1

One manifest per bundle, mode `0644`, extending Newfon's metadata names (`engine`,
`plugin_version`, `tags`, `files`) so Newfon's `build.py`/validator remain the reference for
archive rules. Detached signature `plugin.json.sig`.

```json
{
  "schema_version": 1,
  "engine": "rhvoice",
  "plugin_version": "0.4.0",
  "display_name": "RHVoice speech engine",
  "description": "Multi-voice TTS engine (RHVoice wrapper).",
  "publisher": "voicego-plugins",
  "source": {
    "url": "https://github.com/<org>/voicego-plugin-rhvoice",
    "revision": "<40-hex commit>"
  },
  "tags": ["rhvoice"],
  "engine_defaults": {
    "load": "eager",
    "config_template": "rhvoice.example.toml"
  },
  "compatibility": {
    "engine_protocol": {"major": 1, "min_minor": 2},
    "min_voicego": "2.6.0"
  },
  "runtime": {
    "requirements": [
      {
        "id": "librhvoice",
        "kind": "library",
        "soname": "libRHVoice.so.5",
        "provided_by": ["system", "bundled"],
        "bundled_path": "lib/libRHVoice.so.5",
        "system_packages": {
          "debian": ["librhvoice5"],
          "ubuntu": ["librhvoice5"],
          "arch": ["rhvoice"]
        },
        "optional": false
      },
      {
        "id": "voice-data",
        "kind": "data_dir",
        "config_key": "data_path",
        "default": "/usr/share/RHVoice",
        "bundled_path": "data/RHVoice",
        "system_packages": {
          "debian": ["rhvoice-russian"],
          "arch": ["rhvoice-russian"]
        },
        "optional": true
      }
    ]
  },
  "files": {
    "voicego-engine-rhvoice": {"sha256": "<64 hex>", "size": 1234, "mode": "0755"},
    "rhvoice.example.toml": {"sha256": "<64 hex>", "size": 123, "mode": "0644"},
    "RHVoice-LICENSE.txt": {"sha256": "<64 hex>", "size": 456, "mode": "0644"}
  }
}
```

Normative rules (schema 1):

- `engine` matches `[A-Za-z0-9][A-Za-z0-9._-]*`, ≤64 bytes, equals the binary suffix
  `voicego-engine-<engine>` and (v1) the catalog id/install directory name.
- `plugin_version` is SemVer. Compatibility is checked before activation: plugin protocol `major`
  must be supported by the host CLI (`1` now), `min_minor` ≤ host protocol minor, and host voicego
  version ≥ `min_voicego` (same rule the host applies at handshake, surfaced early).
- `files` lists every file except `plugin.json` and `plugin.json.sig`; canonical relative POSIX
  paths only (no absolute, `..`, `./`, empty components); no symlinks/hardlinks/devices/FIFOs;
  regular files only; mode is exactly `0644` or `0755` (no setuid/setgid/sticky); sizes and SHA-256
  verified; unlisted files rejected; duplicate archive entries rejected. At least one non-empty
  `*-LICENSE.txt` listed (Newfon rule). Bounded totals (e.g. ≤ 4096 files, ≤ 2 GiB extracted,
  per-file cap) with constants documented in the spec.
- `engine_defaults.config_template` names a file present in `files`, mode `0644`.
- `runtime.requirements`: each requirement has `kind` ∈ {`library`, `data_dir`, `model_dir`},
  `provided_by` ⊆ {`system`, `bundled`, `user`}, `optional` (default false), optional
  `bundled_path`, `system_packages` per distro family, `default` path, `config_key`, and for
  `model_dir` a `format` + `hint_url`. A hard requirement is satisfied if (a) a bundled path is
  listed and passes verification, (b) a system library resolves or package probe passes, or
  (c) the configured/explicit user directory exists and matches format; otherwise the CLI explains
  the fix. Unknown manifest fields are ignored within schema 1; `schema_version != 1` is rejected.
- Signature: `plugin.json.sig` is a small JSON document
  `{"key_id": "...", "sig": "<base64 ed25519 over "voicego-plugin-manifest-v1\n" || exact plugin.json bytes>"}`;
  verified against the publisher key pinned in the catalog or supplied locally (see §4.2).
- The bundle is immutable once installed; plugins must not write inside it. Mutable state goes to
  `$XDG_STATE_HOME/voicego` or `$XDG_RUNTIME_DIR/voicego` (the systemd unit enforces read-only home
  anyway).

### 4.2 Catalog — signed `index.json`, schema 1

Short names (`voicego plugin install rhvoice`) resolve through a catalog. Default index URL is
embedded in `voicego` (e.g. a GitHub release/Pages asset of the voicego project), overridable with
`--index URL` or `VOICEGO_PLUGIN_INDEX`; any non-default index requires an explicit trusted key
(`--trust-key FILE` / `VOICEGO_PLUGIN_INDEX_KEY`) — an attacker swapping the URL cannot swap trust.
Detached signature `index.json.sig` uses the same ed25519 envelope with a domain-separated prefix
(`voicego-plugin-index-v1\n`); the binary embeds one or more project public keys by `key_id`
(rotation: overlap keys; `min_voicego` bounds which keys a build trusts).

```json
{
  "schema_version": 1,
  "generated_at": "2026-12-22T00:00:00Z",
  "plugins": {
    "rhvoice": {
      "engine": "rhvoice",
      "display_name": "RHVoice",
      "description": "Multi-voice TTS engine (RHVoice wrapper).",
      "source_repo": "https://github.com/<org>/voicego-plugin-rhvoice",
      "publisher_key": "<base64 ed25519 public key>",
      "versions": {
        "0.4.0": {
          "plugin_version": "0.4.0",
          "engine_protocol": {"major": 1, "min_minor": 2},
          "min_voicego": "2.6.0",
          "assets": [
            {
              "variant": "distro",
              "os": "linux",
              "arch": "amd64",
              "url": "https://github.com/<org>/.../rhvoice-0.4.0-linux-amd64-distro.tar.zst",
              "sha256": "<64 hex>",
              "size": 234567
            },
            {
              "variant": "bundled",
              "os": "linux",
              "arch": "amd64",
              "url": "https://github.com/<org>/.../rhvoice-0.4.0-linux-amd64-bundled.tar.zst",
              "sha256": "<64 hex>",
              "size": 9876543
            }
          ]
        }
      }
    }
  }
}
```

Trust chain: embedded project key → catalog signature → plugin entry (`publisher_key`,
`source_repo`, version, asset URL/SHA-256) → downloaded asset SHA-256 → `plugin.json` signature
under `publisher_key` → per-file SHA-256/mode. Custom/local bundles without a catalog entry are
verified against `plugin.json` + a trusted key (embedded or `--trust-key`); `--allow-unsigned` is
an explicit opt-out that prints a warning and records `"signed": false` in the ledger. `install`
by direct URL/path is supported; signature policy is the same (HTTPS alone is not trust).

Catalog generation is deterministic from plugin release metadata and signed offline/CI by a
project key; publishers submit entries (or CI ingests their signed release metadata — governance
is an open question in §6.4).

### 4.3 CLI surface — new `cmd/voicego`

Build as a CGO-disabled binary shipped at `/usr/bin/voicego` (like `voicego-plugin`); shared
install logic lives in a new internal package (e.g. `internal/pluginmgr`) so tests and future
frontends use one code path. `cmd/voicego-plugin` remains the developer tool (`init`, `check`,
`help`); it is not renamed. `voicego` never starts, stops or restarts voicegod; after mutating
commands it prints the exact restart instruction (e.g. `systemctl --user restart voicegod.service`)
and exits 0.

```text
voicego plugin install <name> | <url> | <path> [--version V] [--variant NAME]
                              [--index URL --trust-key FILE] [--allow-unsigned]
                              [--no-check] [--dry-run] [--json]
voicego plugin list [--json]            # installed bundles, active version, enabled/config state
voicego plugin info <name> [--json]     # metadata, requirements, license files, config/ledger
voicego plugin remove <name> [--purge]  # alias: uninstall
voicego plugin update [<name>|--all] [--check] [--version V] [--dry-run]
voicego plugin search [QUERY] [--json]  # catalog query (M2/M4)
voicego plugin rollback <name>          # reactivate retained previous version (M2/M4)
```

Semantics:

- **install**: resolve (catalog by short name, or URL/path); download to
  `$XDG_CACHE_HOME/voicego/downloads/<sha256>.part` with size/time caps, verify SHA-256; verify
  catalog and manifest signatures; validate/extract in staging; run host-compatibility check;
  preflight runtime requirements (try compatible variants in order unless `--variant`); run
  conformance check (`pkg/sdk/engine/enginetest` in-process, no TTS link; `--no-check` opts out)
  against the generated template config; then activate atomically (§4.4).
- **list**: shows ledger entries (name, version, variant, signed, status `active`/`installed`/
  `disabled`/`broken`), plus discovered-but-unmanaged binaries and config conflicts; `--json` for
  scripting. It does not execute plugins.
- **info**: manifest metadata, requirement satisfaction, paths, license files, source provenance,
  installed versions, and whether a root-config entry or drop-in governs the engine.
- **remove**: deactivates first (drop-in, then activation symlink), removes managed files; keeps
  the engine config unless `--purge` and it is unmodified from the installed template; never edits
  the root `voicego.toml`; reports whether a restart is needed.
- **update**: explicit only; `--check` prints available versions; refuses downgrades unless
  `--version` names an older version; retains one previous version for `rollback`; no background
  auto-update.
- **Concurrency**: `flock` on `$XDG_STATE_HOME/voicego/install.lock` serializes CLI mutations.
  The daemon takes no lock and is never blocked by CLI operations.
- **Exit codes:** 0 success; 1 operational/IO error; 2 usage; 3 verification/policy failure
  (signature, hash, schema, compatibility); 4 runtime preflight or conformance failure; 5 state
  conflict (unmanaged file, root-config collision requiring operator action).
- Refuse to run as root unless a future `--system` mode is designed (Newfon precedent); XDG
  defaults match `internal/plugin/discovery.go`: `$XDG_DATA_HOME`, `$XDG_CONFIG_HOME`,
  `$XDG_STATE_HOME`, `$XDG_CACHE_HOME` fall back under `$HOME`; no usable HOME → error.

### 4.4 On-disk layout, discovery integration and transaction

```text
$XDG_DATA_HOME/voicego/plugins/                  (0755, not group/world-writable)
  voicego-engine-rhvoice -> rhvoice/0.4.0/voicego-engine-rhvoice   # activation symlink (relative)
  rhvoice/0.4.0/                                 (immutable bundle root, 0755)
    plugin.json  plugin.json.sig
    voicego-engine-rhvoice                        (0755)
    lib/…  data/…                                 (0644/0755)
    rhvoice.example.toml  *-LICENSE.txt
  .staging/<random>/                             (0700, cleaned on failure/next run)
  .trash/<name>-<version>-<ts>/                  (0700, deferred deletion)

$XDG_CONFIG_HOME/voicego/
  engines/<name>.toml                            # generated from template, never overwritten
  engines.d/<name>.toml                          # managed drop-in: one [[engines.engine]]

$XDG_STATE_HOME/voicego/
  install.lock                                   # flock for CLI mutations
  plugins/<name>.json                            # ledger: versions, active, created files/hashes,
                                                 # signature key_id, source, timestamps
$XDG_CACHE_HOME/voicego/downloads/               # verified download cache (optional retention)
```

**Why this integrates with discovery without a new scan format:** discovery scans the plugins
directory for `voicego-engine-<name>`; the activation symlink is exactly that name. It resolves the
symlink and checks the resolved file and resolved parent (`rhvoice/0.4.0`, mode 0755) — both pass
`mode & 0o022 == 0`. Bundle internals (`rhvoice`, `lib`, `data`) are not named
`voicego-engine-*` and are ignored. Cross-directory shadowing and `plugin_dir` precedence are
unchanged. Recommended host hardening (small, internal, no wire change):

1. `Discovered` gains `ResolvedPath`; `EngineSpec`/supervisor spawn the resolved path, pinning the
   version for the process lifetime. An atomic symlink swap on update therefore affects only the
   next daemon start, never a respawn mid-run; it also closes the check-to-exec TOCTOU window.
2. Discovery also rejects a candidate whose **entry** parent directory is group/world-writable
   (today only the resolved parent is checked); the installer creates/checks all bundle ancestors.
3. Plugin dir path components are not symlink-rejected (homes often symlink `~/.local`); resolved
   permission checks still apply.

**Config drop-in (additive host feature).** `internal/config/load.go` scans:

1. explicit `[[engines.engine]]` entries in the root config (highest precedence, unchanged);
2. `$XDG_CONFIG_HOME/voicego/engines.d/*.toml` in sorted filename order;
3. `<dir(root config)>/engines.d/*.toml` when that directory differs (system admin drop-ins; e.g.
   `/etc/voicego/engines.d`), matching discovery's user-before-system precedence.

Each drop-in holds exactly one `[[engines.engine]]` entry whose `name` equals the filename stem;
`[engines]` and other tables/unknown keys are rejected. A name already present in the root config
is ignored from drop-ins (root wins, WARN; `--lint` reports). Duplicate names across drop-ins are
a fatal config error (mirrors `ErrDuplicateInDir`) unless one came from root precedence; cross-layer
collisions report winner and shadowed path in `--lint` (same shape as plugin shadowing). The
zero-entries check counts merged entries. Drop-in dirs are outside daemon write paths (systemd
read-only home) and must not be group/world-writable; `--lint` reports unsafe modes. Installer
writes this file for `rhvoice`:

```toml
# Managed by `voicego plugin install rhvoice`. Root-config entries override this file;
# remove with `voicego plugin remove rhvoice`.
[[engines.engine]]
name = "rhvoice"
enabled = true
load = "eager"
validate = "warn"
config = "/home/user/.config/voicego/engines/rhvoice.toml"
```

`load` and template come from `engine_defaults`; `validate = "warn"` keeps a broken/uninstalled
plugin from making the whole daemon unbootable (strict remains an operator override). This
preserves PLUGIN_CONTRACT §2.1's trust boundary in substance — only configured entries execute —
with an amendment: written drop-in entries are configuration produced by an explicit user command.
The daemon itself still never installs, enables or executes unconfigured binaries. The installer
does not edit the root config; if root already declares the engine, install succeeds without a
drop-in and `info`/`list` state that the root entry governs (including `enabled = false`).

**Transaction (install/update):**

1. Acquire CLI lock; resolve and verify catalog/signature; download + SHA-256 verify.
2. Extract into `$XDG_DATA_HOME/voicego/plugins/.staging/<rand>/` (0700) with the manifest-driven
   safe extractor (reject traversal, links, special files, duplicates, unlisted files, bad modes,
   size limits, compute hashes while streaming).
3. Validate manifest schema/compatibility; run conformance check and runtime preflight; choose
   variant; ensure `$XDG_CONFIG_HOME/voicego/engines/<name>.toml` from template if absent (record
   created hash); refuse to overwrite an existing **unmanaged** `voicego-engine-<name>` regular
   file in the plugins dir or a conflicting engines.d file.
4. Rename staging dir to `.../plugins/<name>/<version>/` (same filesystem, atomic). If it already
   exists with identical verified content → idempotent; different content at same version →
   error (versions are immutable).
5. Write ledger `pending` (old active target, new version, config/drop-in decisions) atomically.
6. Switch activation symlink atomically (create temp symlink in the dir + `rename`):
   `voicego-engine-<name>` → `<name>/<version>/voicego-engine-<name>`. For first install the
   symlink is created **before** the drop-in so a crash never yields a configured entry pointing at
   a missing binary (the reverse would warn-exclude, or fail under strict). Write the drop-in
   atomically (temp + `rename`, fsync dirs). For updates, the drop-in and config are unchanged;
   only the symlink and ledger change.
7. Finalize ledger (`active = version`, retained previous version); retain the previous version
   dir for `rollback`. On any failure before step 6 completion, restore the old symlink target,
   remove files created in this transaction (drop-in/config only if created and unchanged), remove
   the new version dir if unreferenced, leave prior state intact, exit with the mapped code.
8. Print restart-required notice; optionally record `restart_pending` in ledger and show it in
   `list` until next install/info (cannot reliably detect daemon restart; informational only).

**Crash recovery:** leftover `.staging` dirs and `pending` ledger states are reconciled at the
start of every CLI command (finish rollback or finalize if symlink already points to the new
version); `.trash` entries older than one command/24 h are deleted. The daemon never reads
`.staging`, `.trash` or the ledger.

**Update/remove while daemon runs:** because discovery pins the resolved path at boot, the running
daemon keeps executing the previous version's files (old dir retained). `remove` unlinks the
drop-in and activation symlink first, then moves bundle dirs to `.trash`; it warns that the
running daemon continues until restart and defers physical deletion (payload may be read lazily
by a loaded engine) to a later CLI invocation. This preserves the ADR-0005 "restart is the
cutover point" model; no live reload in v1.

### 4.5 Host-side change summary (interface sketches only)

| Area | Change | Size |
|---|---|---|
| `internal/config` | parse `engines.d` drop-ins, merge with precedence, provenance on entries, lint diagnostics, reject unsafe/unknown drop-in content | additive; no existing config key changes |
| `internal/plugin/discovery.go` | `ResolvedPath` pinned for spawn; check entry-parent mode; unchanged search order/symlink rules | small hardening |
| `cmd/voicegod/enginedefault.go` | count merged entries; missing-binary diagnostics mention `voicego plugin install <name>` hint when a matching bundle is discoverable/unconfigured | cosmetic |
| `cmd/voicego` + `internal/pluginmgr` | new CLI, manifest/catalog parsing, verifier/extractor, preflight, ledger, transaction, conformance via `enginetest` | new code, CGO-disabled |
| `cmd/voicego-plugin` | unchanged (developer `init`/`check`) | none |
| Docs | new `docs/PLUGIN_DISTRIBUTION.md` (normative manifest/catalog/CLI/security), amendments to `PLUGIN_CONTRACT.md` §2.1/§2.2 and ADR-0007 §2.6 (drop-in trust boundary, resolved-path pinning), INSTALL/CONFIG/PLUGIN_DEV updates | M0/M1 |

Packaging: add `/usr/bin/voicego` to the release stage; no new hard runtime `Depends`; optional
`Suggests` for plugin packages later. The `voicegod` binary is untouched in linkage — `make
verify-ldd` stays green; `voicego` links no TTS library either.

## 5. Engine mapping and migration

### 5.1 Mapping

| Engine | Target home | Bundle contents | Runtime requirements (manifest) | Name/config compatibility |
|---|---|---|---|---|
| RHVoice | Out-of-tree `voicego-plugin-rhvoice` (GitHub repo, catalog id `rhvoice`) | `voicego-engine-rhvoice` cgo binary; variants `distro` (needs system libs/voices) and optional `bundled` (publisher-supplied libs/data if legally cleared) | Libraries `libRHVoice.so.5`, `libRHVoice_audio.so.2` via system (`librhvoice5`, `librhvoice-audio2`) or bundled; voice data dir (`rhvoice-russian`/`rhvoice-english`) at `data_path`, default `/usr/share/RHVoice` | Engine name `rhvoice` unchanged; config schema unchanged (`data_path`, `default_voice`, `default_language`, `punctuation`, `capitals`); existing root entries keep working until removed or overridden by drop-in |
| ONNX generic wrapper (successor to piper) | Out-of-tree `voicego-plugin-onnx` (or similar; catalog id `onnx`) | Go+cgo wrapper around sherpa-onnx `OfflineTts` with bundled `lib/libsherpa-onnx-c-api.so*`, `libonnxruntime.so*` (+ cxx lib if needed), `$ORIGIN/lib` RPATH; model-format adapters; per-sentence callbacks now, true streaming later | Libraries bundled (no system requirement); model dir `models_path` provided by user at `$XDG_DATA_HOME/voicego/models` (`format: piper-vits-v1`: `<bundle>/<voice>.onnx`, `<voice>.onnx.json`, `tokens.txt`, `espeak-ng-data/`) | New engine name `onnx`; piper compatibility package/question in §6.4; model layout and config keys mirror `configs/engines/piper.toml` (`models_path`, `default_voice`, `default_language`, `num_threads`, `max_num_sentences`, `voice_lru_cap`, `provider`, `preload_voices`) |
| piper (legacy) | Transitional release of the same out-of-tree source built as `voicego-engine-piper` (or resolved by keeping `piper` as the generic engine name) | Same as ONNX wrapper | Same | Preserves SSIP `SET OUTPUT_MODULE piper`, `[defaults].engine = "piper"` and existing configs during migration; deprecated in release notes |
| espeak-ng / espeak | Stay in core release | In-tree, built as today | System/espeak libs as today | Unchanged; guarantees out-of-box zero-engine survival and the default engine |
| Newfon | Stays out-of-tree/optional; adopts `plugin.json` schema 1 + catalog when its repo/install pipeline moves (M2) | Existing bundle plus `plugin.json`/signature | As today (`librulexdb-newfon.so.2` bundled, `rulex.db`, optional locale) | `newfon` unchanged; its bespoke `install-linux.sh` can delegate to `voicego plugin install` or remain as source-build helper |

Notes:

- **Out-of-tree SDK distribution is a prerequisite.** A separate plugin repo must compile against
  `pkg/api/engine/v1`, `pkg/sdk/engine`, `pkg/sdk/engine/enginetest` and the public helpers. Options:
  publish a versioned Go module on a forge (requires module path change or a `sdk/` submodule), or
  attach a versioned `voicego-sdk-<artifact_version>.tar.gz` to releases with a documented
  `replace`. This must be settled in M0 before RHVoice/ONNX repos can build in CI; otherwise the
  repositories can pin the core source tarball, which is workable but couples plugin CI to the full
  core snapshot.
- **RHVoice build variants:** the distro variant is the default because voicego/the plugin repo
  cannot assume redistribution rights for RHVoice libs and voice data; the manifest/CLI still
  supports a `bundled` variant published by whoever has those rights. The plugin binary keeps its
  cgo stub/default build for `voicego-plugin check`/CI without native deps; the native build uses
  `rhvoice_real` and `#cgo LDFLAGS: -lRHVoice` as today (adjusted to `pkg-config`/soname robustness
  as needed).
- **ONNX wrapper:** implement in Go for lifecycle/gRPC/config/scheduling with cgo to the
  sherpa-onnx C API (inference is native; a Rust/C++ wrapper would add build complexity without
  moving the hot path). Keep model access read-only from `models_path`; remove reliance on
  `/tmp/sherpapiper` in new plugin config (so systemd can eventually set `PrivateTmp=true`).
  `GetInfo`/`ListVoices` enumerate model bundles; if the model dir is absent the plugin starts
  with an empty catalog / clean failure surfaced by `validate = "warn"`, and `voicego plugin info`
  reports the missing soft requirement. Streaming: preserve the existing per-sentence callback
  streaming (first-chunk ~68 ms baseline on the reference host); true token/chunk streaming is a
  later additive engine-side improvement with no host protocol change.
- **piper → onnx naming.** SSIP clients (Orca add-on, Gorca, scripts) may select engine `piper`.
  Keeping a deprecated `piper` binary built from the same wrapper source avoids breaking those
  clients while `onnx` becomes the documented generic engine. The owner should confirm whether to
  keep `piper` permanently as an alias release or rename with a migration window (§6.4).

### 5.2 Core release cutover

- `configs/release/voicego.toml` enables only `espeak-ng` and `espeak`; removes `rhvoice`/`piper`
  stanzas (users who had them in a custom root config see warn-excluded missing binaries unless
  they install plugins; `--lint` hints `voicego plugin install <name>`).
- `scripts/build_release.sh`, `packaging/build_packages.sh`, `.github/workflows/{ci,release}.yml`,
  `Makefile` (`REAL_TAGS`, `engine-rhvoice`, `engine-piper`, `install-engine-*`, piper lib staging,
  required-engine checks) drop RHVoice/piper builds and sherpa/onnxruntime library staging; license
  files for no-longer-shipped libs move out; `ALLOW_MISSING_ENGINES` path simplifies to espeak
  engines. `verify-ldd` remains mandatory.
- Release assets gain `/usr/bin/voicego` and updated docs; source snapshot shrinks. Distro package
  dependencies drop `librhvoice5`-class runtime requirements (in-tree espeak dependencies remain);
  optional distro plugin packages can appear separately.
- Plugin repos own their CI: native build with pinned upstream revisions/patches (Newfon
  `build.py` pattern), deterministic bundle + `plugin.json`, linkage allow-list (no TTS engine
  linkage requires review), conformance (`voicego-plugin check`), cross-distro preflight tests,
  signing and catalog submission.

### 5.3 Phased milestones

| Phase | Scope | Exit criteria |
|---|---|---|
| **M0 — Contract + host groundwork** | ADR-0017 and `docs/PLUGIN_DISTRIBUTION.md` (manifest/catalog/CLI/security normative); amend PLUGIN_CONTRACT/ADR-0007 for drop-ins and resolved-path pinning; publish SDK (module or tarball); implement drop-in loader + discovery pinning/entry-parent check + lint; manifest validator + safe extractor package with tests (port Newfon's negative cases) | Drop-in `[[engines.engine]]` starts a plugin through the existing activation-symlink layout in a temp XDG root; `voicegod --lint` reports conflicts/unsafe dirs; existing `make gate` green; no CLI yet |
| **M1 — Installer + RHVoice** | `cmd/voicego plugin install/list/info/remove/update` (catalog + local file, signatures, preflight, atomic ledger/rollback/trash, `--json`); RHVoice source moved to plugin repo with bundle builder/variants and signed catalog entry; CI signing keys/rotation setup; install integration tests using fake plugins and temp XDG dirs | On Debian 13 reference host: `voicego plugin install rhvoice` (distro variant, existing `librhvoice5`/voices) → restart voicegod → RHVoice utterance via SSIP; missing-package path prints exact apt command and exits 4; remove/update/kill-at-each-step tests pass; core release still ships RHVoice for transition |
| **M2 — ONNX wrapper + Newfon adoption** | Out-of-tree `onnx` plugin repo: generic wrapper, bundled sherpa/onnxruntime libs, piper model layout + preflight hints, conformance; piper compatibility package; Newfon publishes `plugin.json`/signature/catalog entry (bespoke installer may remain for source builds); optional `search`/`rollback` | `voicego plugin install onnx` on clean host with user-downloaded model → restart → utterance; first-chunk steady within tolerance of piper baseline (~68 ms on reference host); `voicegod` ldd unchanged; Newfon installable via `voicego plugin install newfon` |
| **M3 — Core cutover** | Drop rhvoice/piper/onnx/libs from release stage, packaging, release config, Makefile/CI, docs; update INSTALL/CONFIG/PLUGIN_DEV/migration notes; release packaging adds `/usr/bin/voicego` | Release stage contains espeak-ng/espeak plugins + `voicegod`/`voicego`/`voicego-plugin`; `make gate` and release CI green; end-to-end from clean package: install voicego → install rhvoice/onnx via CLI → speak; existing configs with removed engines degrade via warn (not fatal); zero-engine default works |
| **M4 — Optional hardening/features** | Live activation without restart (SIGHUP/config watch, ADR-0005 still non-goal for full restart), `search`, model download/hints, key revocation metadata, system-wide install (`--system`), AppArmor profiles, `enable/disable` helpers | Owner-approved scope; each item has its own metrics/ADR |

## 6. Security, validation and failure modes

### 6.1 Trust model and threats

| Threat | Mitigation |
|---|---|
| MITM/tampered catalog or download | Catalog signature verified against embedded keys before any URL/SHA-256 is used; asset SHA-256 checked; HTTPS is transport only; custom index requires explicit trusted key |
| Compromised publisher / asset swap after catalog signing | `plugin.json` signed by publisher key pinned in the signed catalog; per-file hashes/modes; immutable version dirs; no overwrite at same version |
| Malicious archive (path traversal, symlink/hardlink, device, setuid, duplicate entries, zip bomb) | In-process Go extractor, never system `tar`; validate manifest paths first; reject non-regular files and unlisted entries; fixed modes 0644/0755; per-file/total size and count caps; hash while writing; staging 0700 |
| TOCTOU / version swap during checks | Checked in staging, then atomic `rename` into place; activation symlink swapped atomically; daemon spawns pinned resolved path (not the symlink) and checks resolved + entry parent permissions |
| Local unprivileged attacker with write access to user's plugin/config dirs | Such access already implies same-user code execution; still enforce `mode & 0o022 == 0` on bundle/plugin/drop-in dirs and reject unsafe modes rather than silently chmodding user paths |
| Confusion with distro plugins / plugin name shadowing | User plugin dir precedes `/usr/libexec`; `--lint` reports winner + shadowed paths (existing); installer refuses unmanaged same-name files; drop-in precedence and collisions reported |
| Installer script/config injection via manifest or engine name | Engine name regex; strict path rules; config template copied verbatim, installed drop-in generated by CLI with escaped absolute paths; never executes anything from the bundle before verification (conformance check runs after full verify, on verified files) |
| Privilege escalation | CLI refuses root, never invokes sudo/package manager, writes only user XDG dirs; daemon keeps `NoNewPrivileges=true`, read-only home/system |
| Residual risk: plugin code itself is malicious/buggy | Plugins are trusted native code as the daemon user; no sandbox (PLUGIN_CONTRACT §5). Install is consent to code execution; signatures identify publisher, not safety. Supervisor recovery (ADR-0014) handles crashes/hangs; host never auto-installs or auto-enables |
| Model/data poisoning | Models are user-supplied and unverified by default; plugin parses them; model download helper (future) would need its own hash/publisher policy |
| Key rotation/revocation | Catalog/signature envelope carries `key_id`; binary embeds current+next keys; revoked key/version list can be delivered in signed catalog metadata (additive field) and checked on update; stale CLI trust window documented |

### 6.2 Failure-mode matrix

| Failure | Detection point | Behaviour |
|---|---|---|
| Catalog unreachable / bad signature | install/update resolve | Abort before download/state change; exit 3 with URL/key diagnostic |
| Download interrupted / hash mismatch | download verify | Abort, delete `.part`, no staging/activation |
| Manifest invalid / file hash or mode mismatch / unlisted file / traversal | extraction+verify | Abort, clean staging; exit 3; existing install untouched |
| Host/protocol incompatible (`major≠1`, `min_minor>host`, `min_voicego>host`) | manifest compatibility | Abort before activation; exit 3; tells required voicego/protocol |
| Missing hard runtime requirement (system lib/package) | preflight | Try next compatible variant (e.g. bundled) unless `--variant`; if none, exit 4 with distro package commands; nothing activated |
| Missing soft requirement (voices/models) | preflight | Install proceeds with warning; `info`/`list` show requirement unsatisfied; plugin may start empty/fail and is warn-excluded by drop-in's `validate = "warn"` |
| Conformance check fails | post-verify check | Abort/rollback; exit 4; staging cleaned |
| Root config already declares engine | install decision | No drop-in written; root entry governs; `info` reports. If root entry disabled, engine remains disabled |
| Existing unmanaged `voicego-engine-<name>` file in plugin dir | activation precheck | Refuse, exit 5; never overwrite user file |
| Symlink target already exists with different content at same version | staging rename | Refuse (immutable version), exit 5 |
| Crash/kill at any transaction step | next CLI command reconcile | Staging cleaned; pending ledger resolved to old or new state; symlink atomic; daemon never executes partial binary |
| Daemon running during install/update/remove | runtime | Daemon keeps pinned old version until restart; update activates on next start; remove unlinks config first and defers payload deletion to `.trash`; CLI prints restart notice |
| Unsafe directory permissions | discovery / CLI checks | Installer refuses or creates 0755 paths with explicit modes; discovery excludes with `PermissionIssue` ERROR in `--lint` |
| Disk full / permission denied mid-write | transaction error | Roll back created files/symlink; exit 1 |
| AppArmor/distro policy denies exec from home | daemon discovery/spawn | Existing spawn/handshake failure path excludes engine (warn) or fails strict; docs/AppArmor profile as open item |
| Plugin crashes/hangs after install | supervisor | Existing ADR-0003/0014 recovery unchanged; catalog/config unaffected |
| Update breaks engine on next restart | operator sees logs / `--lint` / `list` | Previous version retained; `voicego plugin rollback` (M2) or reinstall `--version` |
| Removing the last configured engine | config validation | Zero-engine fatal exists today; espeak-ng core remains configured in release configs; `remove` warns if it leaves zero enabled engines |

### 6.3 Metrics to validate

- **End-to-end UX:** from fresh voicego package to first RHVoice utterance with existing system
  packages: command count (expected 2 user actions: `voicego plugin install rhvoice`, restart
  service) and wall-clock time; same for `onnx` with a pre-downloaded model; clean-host no-sudo
  success for bundled variant.
- **Preflight accuracy:** on reference hosts (Debian 13, Ubuntu 24.04 in container/VM, Arch if
  available) installed/missing package cases produce the correct variant choice and exact package
  commands; zero false "satisfied" results.
- **Verification negative corpus:** every Newfon manifest/archive rejection case plus catalog
  signature, publisher signature, wrong key_id, hash/mode mismatch, duplicate entry, traversal,
  symlink, oversized archive, unlisted file — all rejected with exit 3 and no filesystem state
  change; fuzz tests on manifest parser/extractor.
- **Atomicity/crash safety:** fault injection (`kill -9`) at each transaction step leaves either
  old or new state; a daemon started concurrently never sees a half-installed bundle; update while
  daemon runs keeps old version until restart (verify via `/proc/<pid>/exe` or logged resolved
  path).
- **Overhead:** voicegod discovery/boot time and steady first-chunk latency unchanged within noise
  vs pre-change baseline (RHVoice ~5 ms steady, piper ~68 ms steady on reference host);
  `make verify-ldd` confirms `voicegod` links no TTS library before and after.
- **Release delta:** core release artifact size reduction from removing sherpa/onnxruntime/RHVoice
  binaries (measure; not estimated here); `/usr/bin/voicego` size and static-link check (CGO
  disabled, no TTS libs).
- **Config/lint behavior:** drop-in precedence, root override, duplicate detection, shadowing,
  missing-binary hint; zero-engine fatal preserved.

### 6.4 Open questions / decisions needed from the owner

1. **Repository and index ownership.** Where do plugin repos live (voicego org vs third-party
   GitHub repos), who hosts/signs the default catalog, how are third-party entries admitted and
   verified (manual review, CI ingestion of signed release metadata)? Who holds signing keys and
   the rotation/revocation policy?
2. **SDK publishing (blocker for out-of-tree repos).** Publish a versioned Go module on a forge
   (module path choice/split) or a release source SDK tarball with `replace`? Needed before M1
   RHVoice repo CI and M2 ONNX repo CI.
3. **ONNX naming and piper compatibility.** Canonical engine name `onnx` plus a deprecated `piper`
   compatibility package, or keep the generic engine named `piper`? Weigh SSIP clients that select
   `piper` against the owner's "generic ONNX wrapper" vision.
4. **Bundled-variant scope.** Is publishing self-contained variants (bundled engine libs/voices)
   by third parties in scope, and who produces them given licensing is out of scope? Default RHVoice
   recommendation assumes distro packages first.
5. **System-wide install / multi-user.** Is a future `--system` mode (`/opt/voicego/plugins`,
   root-owned, all users) needed, or per-user only in this effort? Should `/etc/voicego` drop-ins
   be writable by admin commands only?
6. **Model/voice acquisition.** Should `voicego` ever download models/voices (curated catalog with
   hashes) or only print hints and inspect user directories? Licensing and size favor hints now.
7. **Activation semantics.** Confirm restart-to-activate in M1–M3 and whether SIGHUP/live config
   reload is worth an M4 ADR (ADR-0005 currently treats live handoff as a non-goal).
8. **Drop-in trust amendment.** Approve amending PLUGIN_CONTRACT §2.1/§2.2 and ADR-0007 §2.6 for
   `engines.d`, single-entry filename-equals-name rule, precedence, and resolved-path spawning.
9. **Newfon.** Adopt `plugin.json`/catalog via the new CLI now, or keep its source-only installer
   while it stays in-tree?
10. **AppArmor/distro integration.** Do distro packages need an AppArmor profile that permits
    exec/read under `~/.local/share/voicego/plugins` and `~/.config/voicego`, and can
    `PrivateTmp=true` be enabled once the ONNX plugin stops probing `/tmp/sherpapiper`?
11. **Default signing policy details.** Confirm unsigned local installs require an explicit
    `--allow-unsigned`, custom `--index` requires `--trust-key`, and drop-in `validate = "warn"`.

## 7. Sources

- `docs/PLUGIN_CONTRACT.md` §§1–3, 5 (frozen v1.3 identities, compatibility, discovery, config,
  spawn env, trust model); `docs/PLUGIN_DEV.md` §§4–5; `docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md`
  §§2.6, 2.7, 2.9; `docs/adr/0013-arch-package-and-developer-artifacts.md`;
  `docs/adr/0014-engine-reliability-and-contract-v2.4.md`; `docs/adr/0015-newfon-optional-engine.md`.
- `internal/plugin/discovery.go` (`SearchDirs`, `DiscoverWithReport`, symlink/permission rules,
  `ErrDuplicateInDir`); `internal/plugin/config.go` (`SkipHostEnv`, `VOICEGO_PLUGIN_CONFIG`,
  sanitized env); `internal/config/types.go`, `internal/config/load.go`,
  `internal/config/validate.go`; `cmd/voicegod/enginedefault.go` (`buildSupervisorSpecsWithReport`,
  missing-binary/zero-engine rules); `cmd/voicegod/main.go` (`-lint`, `-version`).
- `cmd/voicego-engine-newfon/install-linux.sh`, `build.py` (`write_manifest`,
  `_validate_manifest_metadata`, bundle validation/atomic install/backup pattern); Newfon
  `manifest.json` metadata keys (`engine`, `plugin_version`, `pins`, `tags`, `files`).
- `cmd/voicego-engine-rhvoice/{main.go,config.go,cgo_default.go}` and `configs/engines/rhvoice.toml`;
  `cmd/voicego-engine-piper/{main.go,config.go,backend_real.go,rpath_real.go}` and
  `configs/engines/piper.toml`; `docs/INSTALL.md` §5; `go.mod` (`sherpa-onnx-go-linux v1.13.2`).
- `scripts/build_release.sh`, `packaging/build_packages.sh`, `packaging/licenses/`,
  `.github/workflows/{ci,release}.yml`, `Makefile` (`REAL_TAGS`, `verify-ldd`, engine targets);
  `configs/release/voicego.toml`.
- `contrib/systemd/voicegod.service`, `contrib/systemd/voicegod.service.hardened`,
  `packaging/rootfs/usr/lib/systemd/user/voicegod.service`, `docs/DEPLOYMENT.md`.
- `cmd/voicego-plugin/main.go`; `examples/external-engine/go.mod` (out-of-tree module path issue);
  `docs/reports/2026-12-21-architect-multistream-output.md` (report style reference).
