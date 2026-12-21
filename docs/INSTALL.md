# Installing VoiceGo

VoiceGo is an SSIP-compatible speech server (a drop-in replacement for
speech-dispatcher's SSIP socket for Orca, Gorca, `spd-say` and other
libspeechd clients). This guide covers installing the `.deb` package, the Arch
Linux package (or tarball), or the release tarball, enabling the systemd user
service, choosing audio output, selecting or disabling engines, and connecting
screen readers.

For the configuration schema see [`docs/CONFIG.md`](CONFIG.md); for the source
build and operator deployment details see [`docs/DEPLOYMENT.md`](DEPLOYMENT.md)
and the repository `README.md`. Packaging assets live under `packaging/` and
`configs/release/`.

---

## 1. What you get

Release artifacts (one per architecture, e.g. `amd64`):

| Artifact | Contents |
|---|---|
| `voicego_<version>_<arch>.deb` | FHS package: `/usr/bin/voicegod` and `voicego-plugin`, four engine plugins in `/usr/libexec/voicego`, bundled piper libs in `/usr/libexec/voicego/lib`, configs in `/etc/voicego`, systemd user units in `/usr/lib/systemd/user`, docs, plugin contract docs/examples and Orca add-on in `/usr/share/doc/voicego` |
| `voicego-<version>-linux-<arch>.tar.gz` | Same payload tree (`usr/`, `etc/`) plus `install.sh`, `INSTALL.md`, `LICENSE` |
| `voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst` | Arch Linux binary package built from the same release stage (see §2 Arch Linux); also a `.sha256` sidecar |
| `voicego-<artifact_version>-src.tar.gz` | Deterministic tracked source snapshot (for building external engine plugins offline against the local `voicego` module; it contains no vendored modules, so offline builds need a warm Go module cache) |
| `SHA256SUMS` | Checksums for the artifacts |

Installed system layout (`.deb`, or tarball `--system`):

| Path | Purpose |
|---|---|
| `/usr/bin/voicegod` | Daemon (links no TTS library; ALSA/JACK/libsamplerate only; native PipeWire sink dlopens `libpipewire-0.3.so.0`) |
| `/usr/bin/voicego-plugin` | Developer CLI for scaffolding/conformance-checking third-party engine plugins (`init`/`check`); not an engine binary |
| `/usr/libexec/voicego/voicego-engine-{espeak-ng,espeak,rhvoice,piper}` | Engine plugins (separate subprocesses) |
| `/usr/libexec/voicego/lib/` | Bundled `libsherpa-onnx-c-api.so` / `libonnxruntime.so` used by piper (`$ORIGIN/lib` rpath) |
| `/etc/voicego/voicego.toml` | Root config (dpkg conffile) |
| `/etc/voicego/engines/*.toml` | Per-engine plugin configs |
| `/etc/voicego/outputs/{alsa,alsa-pipewire,jack2,pipewire}.toml` | In-process sink configs |
| `/usr/lib/systemd/user/voicegod.service` (+ `voicegod.socket`) | systemd **user** units (not enabled by the package) |
| `/usr/share/voicego/piper-models/README` | Where to place Piper voice bundles |
| `/usr/share/voicego/examples/systemd/` | Optional socket-activation/limits drop-ins and notes |
| `/usr/share/doc/voicego/` | `INSTALL.md`, `LICENSE`, `copyright`, plugin docs (`PLUGIN_CONTRACT.md`, `PLUGIN_DEV.md`, `PLUGIN_SDK.md`, `ENGINE_CONTRACT.md`, `SPEC_V2.md`), `examples/` (engine plugin examples), Orca add-on (`orca/`), bundled-library licenses (`third-party/`: sherpa-onnx Apache-2.0, ONNX Runtime MIT) |

The per-user tarball install writes only under your prefix and
`~/.config/voicego` / `~/.config/systemd/user`; see §3.

`voicegod` discovers engine binaries on an ordered search path (first match by
name wins): optional `[engines].plugin_dir`, per-user
`$XDG_DATA_HOME/voicego/plugins` (fallback
`$HOME/.local/share/voicego/plugins`), `/usr/local/libexec/voicego`, then
`/usr/libexec/voicego`. Packaged plugins live in `/usr/libexec/voicego`
(`~/.local/libexec/voicego` for per-user tarballs); a third-party plugin can
be installed in any of those directories. The resolved binary and its parent
directory must not be group- or world-writable. Engine plugins are trusted
native code running as your user; there is no plugin sandbox. See §5 and
[`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md).

---

## 2. Install from a system package

### Debian / Ubuntu (`.deb`, Debian 13 / Ubuntu 22.04+)

```bash
sha256sum -c SHA256SUMS --ignore-missing
sudo apt install ./voicego_<version>_<arch>.deb
```

`apt` resolves the hard runtime dependencies (`libasound2t64 | libasound2`,
`libjack-jackd2-0`, `libsamplerate0`) and its **Recommends** (the espeak-ng
and classic espeak runtime libraries/data: `libespeak-ng1`, `espeak-ng-data`,
`libespeak1`, `espeak-data`, all in Debian main; plus `libpipewire-0.3-0t64 |
libpipewire-0.3-0`, `pipewire` and `wireplumber` for the native PipeWire
sink — `libpipewire` is dlopened, not a hard `Depends`, so the daemon starts
without it and `auto` falls back to ALSA). RHVoice packages are in
Debian **non-free** and are listed under **Suggests** together with
`pipewire-alsa`, `python3-speechd` and `orca`; install them explicitly if you
want RHVoice (§5) or enable the non-free component first. Any engine whose
library/data is not installed is excluded cleanly at startup; voicego still
works with whichever engine libraries you do have (typically espeak-ng). If
you install with `--no-install-recommends`, missing engines are likewise
excluded.

The package does **not** start or enable any service and does not run
`systemctl` from maintainer scripts. Enable the systemd user service for your
desktop user:

```bash
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
systemctl --user status voicegod.service
journalctl --user -u voicegod -b
```

The unit is `Type=notify`; readiness arrives after config validation and
eager engine handshake (`"voicegod: ready"` in the journal). The UNIX socket
is `$XDG_RUNTIME_DIR/voicego/voicego.sock` (dir mode 0700, socket 0600).

To remove: `sudo apt remove voicego` (keeps `/etc/voicego` edits as conffiles;
`sudo apt purge voicego` removes them).

### Arch Linux (`voicego` package / AUR `voicego-bin`)

The release attaches `voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst`
(`pkgver` has hyphens replaced by dots, e.g. `2.0.5-local.1` →
`2.0.5.local.1`) plus a `.sha256` sidecar and the merged `SHA256SUMS`. Install
it with:

```bash
sha256sum -c SHA256SUMS --ignore-missing
sudo pacman -U voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst
```

Hard dependencies are `glibc`, `alsa-lib`, `libsamplerate`, `libjack.so=0-64`
(`jack2` or `pipewire-jack`), `libgcc` and `libstdc++`. Optional packages
(`pacman -Qi voicego` / `optdepends`) provide engine and output runtimes:
`libpipewire` + `pipewire` + `wireplumber` (native PipeWire sink; dlopened at
runtime, not required), `pipewire-alsa`, `espeak-ng` (default engine),
`rhvoice` + voice packages, classic AUR `espeak`, `speech-dispatcher` and
`orca`.

The package uses the same FHS layout as the `.deb`
(`/usr/bin/voicegod`, `/usr/bin/voicego-plugin`, `/usr/libexec/voicego/`,
`/etc/voicego/`, `/usr/lib/systemd/user/voicegod.{service,socket}`) and never
starts or enables the service; enable it as your user with `systemctl --user
daemon-reload && systemctl --user enable --now voicegod.service`. Files under
`/etc/voicego` are pacman backup files (`*.pacnew` on upgrades). Arch's stock
`/etc/pacman.conf` sets `NoExtract = usr/share/doc/*`, so
`/usr/share/doc/voicego/` is owned by the package but not extracted unless
you remove that line and reinstall; license texts are always available under
`/usr/share/licenses/voicego/`. An AUR `voicego-bin` template lives in
`packaging/arch/aur/voicego-bin/` (not published by CI). Details of the
package build, smoke test and AUR template update are in
`packaging/arch/README.md`; the packaging/developer-artifact decision is
recorded in ADR-0013 (`docs/adr/0013-arch-package-and-developer-artifacts.md`).

---

## 3. Install from the tarball

```bash
sha256sum -c SHA256SUMS --ignore-missing
tar -xzf voicego-<version>-linux-<arch>.tar.gz
cd voicego-<version>-linux-<arch>
./install.sh                 # per-user into ~/.local, no root
```

Per-user defaults (override with `--prefix`, `--config-dir`, `--systemd-dir`):

| Item | Default location |
|---|---|
| Daemon / engines / libs | `~/.local/bin/voicegod` (and `voicego-plugin` when staged), `~/.local/libexec/voicego/` |
| Config | `${XDG_CONFIG_HOME:-~/.config}/voicego/voicego.toml` + `engines/` + `outputs/` |
| systemd user units | `${XDG_CONFIG_HOME:-~/.config}/systemd/user/voicegod.{service,socket}` |
| Docs / Orca add-on | `~/.local/share/doc/voicego/` (including plugin docs and `examples/`) |
| Examples / piper README | `~/.local/share/voicego/` |

`install.sh` rewrites `plugin_dir`, engine config paths, output-config paths
and the unit's `ExecStart=` to the chosen prefix/config directory. It never
starts or stops services and never kills processes. Existing configurations
and units that differ from the payload are backed up as
`<file>.bak.<timestamp>` before replacement; re-running with identical files
is a no-op (idempotent). `--no-units` skips unit installation.

Then enable the user service:

```bash
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

System-wide install (same layout as the `.deb`, no package metadata):

```bash
sudo ./install.sh --system      # /usr/bin, /usr/libexec/voicego, /etc/voicego, /usr/lib/systemd/user
# custom locations also work; config paths and the unit ExecStart are rewritten:
sudo ./install.sh --system --prefix /opt/voicego --config-dir /etc/voicego-alt
```

Uninstall (stop/disable the service first, as printed by the script):

```bash
systemctl --user disable --now voicegod.service
./install.sh --uninstall
# or: sudo ./install.sh --system --uninstall
# add --purge-config to also delete the config directory
```

Uninstall removes binaries, bundled libs, units, docs and examples; it keeps
`voicego.toml` and engine/output configs unless `--purge-config` is given.

---

## 4. First-run verification

```bash
# 1. Validate config + live engine catalogs (spawns eager engines briefly,
#    binds no transports):
voicegod -lint -config /etc/voicego/voicego.toml
#    per-user tarball:
~/.local/bin/voicegod -lint -config ~/.config/voicego/voicego.toml
# Success prints: "voicegod: config and plugin catalogs valid"

# 2. Service + socket:
systemctl --user status voicegod.service
ls -la "$XDG_RUNTIME_DIR/voicego/"
journalctl --user -u voicegod -b | tail -n 40

# 3. Speak (spd-say comes from the speech-dispatcher package; or use Orca):
SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock \
  spd-say 'hello voicego'
```

`voicegod -lint` spawns and validates every enabled engine — including
`load = "lazy"` ones — without binding transports. It logs a WARN and still
exits 0 for each enabled engine that is warn-excluded (missing binary,
runtime library, voice data or model directory, handshake/`Validate` failure)
when at least one enabled engine remains and the rest of the configuration is
valid: warn-excluded engines are the expected degradation path, not a config
error. `-lint` exits non-zero on schema/validation errors, an unreadable
non-empty engine `config` file, missing sinks/transports, insecure
binary/directory permissions (group/world-writable), duplicate engine names in
one search directory, zero available engines after boot (`no engine available
after boot` / `no engine binary found for any enabled engine`), or a plugin
default voice/language that is absent from that engine's catalogue. Discovered
but unconfigured binaries and cross-directory shadowing are WARNs with
diagnostics/snippets, not errors. Under `validate = "strict"`, a missing
binary or spawn/handshake/`Validate` failure is an ERROR (non-zero exit) for
any enabled engine, lazy included. Fix engine warnings by installing the
runtime data or setting `enabled = false` (§5).

Third-party plugins can be built, scaffolded and conformance-checked with the
`voicego-plugin` CLI and `pkg/sdk/engine/enginetest`. Release packages install
`/usr/bin/voicego-plugin` (tarball: `$PREFIX/bin/voicego-plugin`) and ship the
plugin docs and `examples/` under `/usr/share/doc/voicego/`; attach the
`voicego-<artifact_version>-src.tar.gz` source snapshot to build an
out-of-tree module offline against the local `voicego` module. The snapshot
has no vendored Go modules: `GOPROXY=off` builds still require a warm module
cache (`go mod download` while online) holding the plugin's pinned third-party
dependencies. From a source checkout, `make build` builds the same CLI. See
[`PLUGIN_DEV.md`](PLUGIN_DEV.md).

If `spd-say`/libspeechd cannot connect, they may try to autospawn upstream
speech-dispatcher on the same socket path. Prevent that (see §7):
`DisableAutoSpawn` in `~/.config/speech-dispatcher/speechd.conf` or
`SPEECHD_CMD=/bin/false` in the client environment.

---

## 5. Engines: enabling, disabling and graceful degradation

All four engines ship **enabled** in `configs/release/voicego.toml`
(`/etc/voicego/voicego.toml`, or `~/.config/voicego/voicego.toml` for a
per-user install). The optional `newfon` engine is not shipped by default; see
[Newfon (optional)](#newfon-optional) below.

| Engine | Load | Default config | Runtime needs (Debian/Ubuntu packages) | Notes |
|---|---|---|---|---|
| `espeak-ng` | eager | `engines/espeak-ng.toml` | `libespeak-ng1`, `espeak-ng-data` | Default engine; ~1.6 ms first-chunk; no models |
| `rhvoice` | eager | `engines/rhvoice.toml` | `librhvoice5` (pulls the distro's matching core: `librhvoice-core4` on Ubuntu 22.04, `librhvoice-core7` on Ubuntu 24.04, `librhvoice-core10` on Debian 13), `librhvoice-audio2`, voice data `rhvoice-russian` / `rhvoice-english` (Debian non-free / Ubuntu multiverse) | Data under `/usr/share/RHVoice`; default voice `Irina` (ru) |
| `espeak` (classic) | eager | `engines/espeak.toml` | `libespeak1`, `espeak-data` | Legacy timbre/behaviour; ~30 ms |
| `piper` | lazy | `engines/piper.toml` | bundled libs in `/usr/libexec/voicego/lib`; voice bundles under models dir | Voice models are downloaded separately; first use pays cold load |

Install engine dependencies explicitly if you skipped Recommends:

```bash
sudo apt install libespeak-ng1 espeak-ng-data                    # espeak-ng (main)
sudo apt install libespeak1 espeak-data                          # classic espeak (main)
# RHVoice lives in Debian non-free / Ubuntu multiverse (enable the component
# if needed). librhvoice5 pulls the release-matching librhvoice-core package
# (core4 on Ubuntu 22.04, core7 on Ubuntu 24.04, core10 on Debian 13):
sudo apt install librhvoice5 librhvoice-audio2 \
                 rhvoice-russian rhvoice-english
```

### Degradation by exclusion

The supervisor starts every eager engine independently:

- **Missing runtime library / voice data / model directory** (loading its
  `libespeak*`/`librhvoice*` library fails, or initialisation cannot build a
  catalogue): that engine is logged at WARN ("engine spawn failed; excluding"
  / "eager engine failed boot; excluded"), transitions to `EXCLUDED`, and the
  daemon continues with the remaining engines. A request naming an excluded
  engine returns an SSIP error (excluded engines are omitted from
  `LIST OUTPUT_MODULES`).
- **Missing engine binary** (the `voicego-engine-<name>` file is absent, e.g.
  partially copied install or a build that skipped an engine): also logged at
  WARN and excluded before spawning (`engine binary not found on search path;
  excluding engine`); the daemon continues with the engines whose binaries
  exist. Under `validate = "strict"` a missing binary is fatal at boot for
  that enabled engine.
- **Insecure binary/directory permissions** (resolved binary or parent
  directory group/world-writable): the candidate is excluded with a
  diagnostic and never executed (`--lint` reports an ERROR).
- **Zero available engines** is fatal at boot (`voicegod: no engine available
  after boot`, or "no engine binary found for any enabled engine"). At least
  one working engine (usually espeak-ng) is required.
- **Default-engine fallback**: if `[defaults].engine` is excluded, the daemon
  logs a WARN (`configured default engine unavailable; using fallback engine`)
  and uses the first available enabled engine (preferring a ready eager engine
  over a lazy one) for `GET OUTPUT_MODULE`, prewarm and requests. Set
  `[defaults].engine` to an installed engine to avoid the warning.
- **piper is lazy**: it is registered at boot and spawned on first use, so
  missing piper libs/models show up on the first piper request (which fails
  and marks the engine excluded) rather than at boot. `voicegod -lint` forces
  validation of lazy engines, so it spawns piper and reports its failure
  (WARN under `warn`, ERROR under `strict`). If you want boot-time
  validation/exclusion of piper without lint, set `load = "eager"` in its
  block (costs ~1–3 s and ~50–100 MiB at startup when models are present;
  eager engines are warmed at boot).
- **`validate` policy**: `warn` (default) warn-excludes failures as above;
  `strict` fails boot if any enabled engine cannot load/validate or is
  missing, and makes `-lint` exit non-zero for those. A lazy strict engine
  that fails at first use logs ERROR and fails that SPEAK without stopping the
  running daemon.

### Disabling an engine

Edit the root config (use `sudo` for `/etc/voicego`, or no `sudo` for
`~/.config/voicego`) and set `enabled = false` in that engine's block, then
restart the user service:

```toml
[[engines.engine]]
name = "rhvoice"
enabled = false          # was true
load = "eager"
config = "/etc/voicego/engines/rhvoice.toml"
validate = "warn"
```

```bash
systemctl --user restart voicegod.service
voicegod -lint -config /etc/voicego/voicego.toml   # now clean without RHVoice libs
```

A disabled engine is not spawned and its config file/binary is not checked
(so it produces neither an exclusion warning nor a `-lint` warning).
To choose the default engine/voice/language, edit `[defaults]` in the same
file:

```toml
[defaults]
engine = "espeak-ng"
language = "en"
voice = "en"
output_module = "auto"     # packaged default; source example starts with "alsa"
```

For Russian, for example `language = "ru"`, `voice = "ru"` with espeak-ng, or
`engine = "rhvoice"`, `language = "ru"`, `voice = "Irina"`. Clients can also
pick an engine per session with SSIP `SET OUTPUT_MODULE <engine>`; per-engine
voices/rates/punctuation live in `/etc/voicego/engines/<engine>.toml`.

### Engine configuration notes

- **espeak-ng** — `voice_data_path = ""` uses libespeak-ng's compiled-in data
  location (portable across architectures). The release config uses
  `default_voice = "English (America)"` and `default_language = "en-US"`
  because espeak-ng 1.52's catalogue exposes display names and region tags
  (`en-US`, `en-GB`), not bare `en`; `-lint` requires exact catalogue matches.
  Set `voice_set = "curated"` to trim Orca's Voice-Family list.
- **classic espeak** — `voice_data_path = ""` uses libespeak's compiled-in
  location; catalogue names are `default` (en), `russian` (ru), etc.
- **RHVoice** — `data_path = "/usr/share/RHVoice"`, default `Irina`/`ru`.
  If only `rhvoice-english` is installed, set `default_voice` to an English
  profile (`Alan`, `BDL`, `CLB`, `SLT`) or `""`; otherwise the engine is
  excluded for missing `Irina`.
- **piper** — `models_path` is intentionally unset in the release config: the
  plugin probes `~/.local/share/voicego/models`, then `/tmp/sherpapiper`, then
  `/usr/share/voicego/piper-models`, then
  `/usr/local/share/voicego/piper-models`. The plugin does **not** expand `~`
  or environment variables: if you set `models_path`, use an absolute path.
  `default_voice = ""` selects the alphabetically-first installed voice so
  partial model sets still work; set a `.onnx` stem (e.g. `en_US-amy-low`) if
  you prefer, but a value not present in the catalogue excludes the engine.
  `default_language = ""` defers to `[defaults].language`.

### Piper voice models

Models are not shipped (large, separately fetched from sherpa-onnx). Extract
each bundle as a subdirectory; the voice name is the `.onnx` stem:

```bash
# per-user (preferred; picked up first by the plugin)
mkdir -p ~/.local/share/voicego/models
cd ~/.local/share/voicego/models
wget https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-piper-en_US-amy-low.tar.bz2
wget https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-piper-ru_RU-denis-medium.tar.bz2
tar -xjf vits-piper-en_US-amy-low.tar.bz2
tar -xjf vits-piper-ru_RU-denis-medium.tar.bz2

# or system-wide
sudo mkdir -p /usr/share/voicego/piper-models
sudo tar -C /usr/share/voicego/piper-models -xjf vits-piper-en_US-amy-low.tar.bz2

systemctl --user restart voicegod.service
```

Each bundle contains `<voice>.onnx`, optional `<voice>.onnx.json`,
`tokens.txt` and `espeak-ng-data/`. Piper latency is higher than espeak-ng
(~68 ms steady at 4 threads, ~1 s cold load per voice); it is a quality
option, not the latency default.

### Installing a third-party engine

A third-party plugin is a `voicego-engine-<name>` binary using only VoiceGo's
public packages. Install it mode `0755` into any search directory — e.g.
`~/.local/share/voicego/plugins/` (no root) or
`/usr/local/libexec/voicego/` — and ensure the binary and its parent directory
are not group/world-writable. Add an enabled `[[engines.engine]]` entry; its
`config` file is optional (omitting it makes the plugin use built-in
defaults). `[engines].plugin_dir` is also optional; unconfigured binaries are
never executed automatically. Engine plugins are trusted native code running
as your user — there is no sandbox, so only install plugins you trust.
Scaffolding, local conformance testing and lint are covered in
[`PLUGIN_DEV.md`](PLUGIN_DEV.md); the normative contract is
[`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md). Installed release artifacts
provide `/usr/bin/voicego-plugin`, the plugin docs under
`/usr/share/doc/voicego/`, the example sources under
`/usr/share/doc/voicego/examples/`, and the attached
`voicego-<artifact_version>-src.tar.gz` source snapshot.

### Newfon (optional)

`newfon` is an optional out-of-tree Russian (`ru`) engine, **source-only** in
v2.5.0: release tarballs, `.deb` and Arch packages do not include Newfon
binaries, the Rulex library, `rulex.db` or its locale. To use it, build a
native bundle from the source tree (or source snapshot) and install it for
the current user:

```bash
# build from pinned upstream sources and install (no root, XDG paths only)
bash cmd/voicego-engine-newfon/install-linux.sh
# or preview the planned actions without writing anything
bash cmd/voicego-engine-newfon/install-linux.sh --dry-run
```

The installer writes the plugin and `librulexdb-newfon.so.2` into
`${XDG_DATA_HOME:-~/.local/share}/voicego/plugins`, puts `rulex.db`,
licenses and the bundled locale under `.../voicego/newfon`, generates
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/newfon.toml`, and appends one
`enabled = true` `newfon` stanza to your user `voicego.toml` (existing
configs are left untouched; changes are backed up under
`$XDG_STATE_HOME/voicego/backups/` and rolled back on failure). It never
starts, stops or reloads services or plays audio; restart your voicego user
service yourself. There is no uninstall command — roll back manually from
the printed backup manifest.

The Newfon core is fixed at 10 kHz; `sample_rate` in the engine config emits
PCM at 8000–96000 Hz (default 10000). A sink at another rate may resample
again. The default `go build` of the plugin is a synthetic stub ("not for
production speech"); only the `newfon`/cgo Linux build produces real speech.
Rulex lookup is optional and degrades with a warning if the database or the
`ru_RU.KOI8-R` locale is unavailable. Build flags, bundle layout, installer
options, Rulex fallback and troubleshooting are documented in
[`cmd/voicego-engine-newfon/README.md`](../cmd/voicego-engine-newfon/README.md);
the design record is ADR-0015
([`docs/adr/0015-newfon-optional-engine.md`](adr/0015-newfon-optional-engine.md)).

---

## 6. Audio output (native PipeWire, ALSA, PipeWire desktops, JACK2)

VoiceGo ships in-process sinks `pipewire`, `alsa`, `jack2` and `null`. The
sink is chosen by `[defaults].output_module` or a per-engine
`[[engines.engine]].output_module` override (precedence: internal request pin
> engine override > defaults). `"auto"` tries loaded sinks in the fixed order
`pipewire -> alsa -> jack2 -> null` and falls back on open failures, sticking
to the working sink until restart; explicit sink names never fall back. SSIP
`SET OUTPUT_MODULE` selects the **engine** only, never the sink. Routing is
recorded in ADR-0010 (`docs/adr/0010-output-sink-routing.md`) and the native
PipeWire dlopen sink in ADR-0011
(`docs/adr/0011-native-pipewire-sink-dlopen.md`).

**Native PipeWire (recommended on PipeWire desktops).** The packaged config
already includes `/etc/voicego/outputs/pipewire.toml` (sink `name =
"pipewire"`) and sets `[defaults].output_module = "auto"`, so PipeWire is
preferred when available and ALSA is the fallback. For a source-tree setup, add
the include and set `[defaults].output_module = "pipewire"` or `"auto"` (the
source example starts with `"alsa"`). The release build dlopens
`libpipewire-0.3.so.0`; on Debian install
the `pipewire`/`wireplumber` packages (Recommends) and on Arch `libpipewire`,
`pipewire`, `wireplumber` (optdepends). If the library is missing or the
daemon cannot connect, the sink reports unavailable: with `auto` the daemon
falls back to ALSA, and an explicit `"pipewire"` SPEAK fails with a sink
error. Config keys and defaults are in `docs/CONFIG.md` (`target` pins an
output node; empty follows the WirePlumber default sink; `format` is stereo
`f32le` default or `s16le` at `rate`, default 48000).

The packaged config also includes `/etc/voicego/outputs/alsa.toml`:

- `device = "default"` — the ALSA `default` PCM (on stock PipeWire desktops
  mapped to `pipewire` by `pipewire-alsa`, unless `~/.asoundrc` overrides it;
  on jackd stacks mapped to `dmix`). Sink `name = "alsa"` is the ALSA
  fallback in the packaged `output_module = "auto"` chain.
- Do not target raw `hw:N,M` unless the device is exclusively yours.

**PipeWire/GNOME/KDE with headphones, HDMI or Bluetooth.** If
`pcm.!default` is pinned by `~/.asoundrc` (e.g. to internal speakers),
`device = "default"` ignores the desktop default sink. Install `pipewire-alsa`
and switch the included sink to `/etc/voicego/outputs/alsa-pipewire.toml`
(`device = "pipewire"`, which follows the WirePlumber default sink):

```toml
[[include.output]]
path = "/etc/voicego/outputs/alsa-pipewire.toml"
# remove/replace the alsa.toml include — both register the sink name "alsa"
```

Use the current default sink with `wpctl status` / `wpctl set-default <ID>`,
or move the stream in `pavucontrol`. Because `sink_prewarm = true` opens the
sink shortly after start, changing the default sink afterwards may not move
an already-open stream; move it in `pavucontrol` or restart
`voicegod.service`.

**JACK2 (latency tier).** Only if you run `jackd`: add
`/etc/voicego/outputs/jack2.toml` to `[[include.output]]` and set
`[defaults].output_module = "jack2"` (or a per-engine `output_module =
"jack2"`; `SET OUTPUT_MODULE jack2` selects an *engine* and is not a sink
selector). VoiceGo never starts jackd; if it is down, opening the sink fails.
See `docs/DEPLOYMENT.md` §4 for JACK setup, ports and limits.

PipeWire/ALSA underruns under desktop load can be absorbed by raising
`buffer_us` (e.g. 40000–60000) in the active output config.

---

## 7. Connecting screen readers and clients

The canonical socket is:

```text
$XDG_RUNTIME_DIR/voicego/voicego.sock
```

The service unit creates `$XDG_RUNTIME_DIR/voicego` (mode 0700). Two clients
have different defaults; pick the matching setup:

- **Orca 48.x add-on (included)** — copy the add-on into your Orca data dir
  and restart Orca:

  ```bash
  mkdir -p ~/.local/share/orca
  cp /usr/share/doc/voicego/orca/voicegofactory.py ~/.local/share/orca/
  cp /usr/share/doc/voicego/orca/orca-customizations.py ~/.local/share/orca/
  # if orca-customizations.py already exists, merge its body instead of overwriting
  orca --replace
  ```

  Package-installed files are under `/usr/share/doc/voicego/orca/`; for a
  per-user tarball install use `~/.local/share/doc/voicego/orca/`, or
  `$PREFIX/share/doc/voicego/orca/`. Then choose *Preferences → Voice →
  Speech system → VoiceGo* (or start Orca with `ORCA_VOICEGO_DEFAULT=1`). The
  add-on connects with `autospawn=False` and uses the canonical nested socket
  by default; override with `VOICEGO_SOCKET` or `SPEECHD_ADDRESS`. See
  `orca/README.md` for details.

- **Stock Orca / libspeechd / `spd-say`** — point `SPEECHD_ADDRESS` at the
  socket and disable upstream autospawn:

  ```bash
  export SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock
  export SPEECHD_CMD=/bin/false     # or DisableAutoSpawn in speechd.conf
  spd-say 'hello'
  ```

  To make the environment persistent for Orca and other desktop apps, create
  `~/.config/environment.d/voicego.conf` with your literal runtime directory
  (replace `1000` with `id -u`; environment.d files do not expand `%t`):

  ```ini
  SPEECHD_ADDRESS=unix_socket:/run/user/1000/voicego/voicego.sock
  SPEECHD_CMD=/bin/false
  ```

  Re-login (or restart the user manager) for `environment.d` to take effect.
  Disabling
  autospawn matters: if voicego is down, stock libspeechd may otherwise spawn
  upstream speech-dispatcher on voicego's socket path. `DisableAutoSpawn` in
  `~/.config/speech-dispatcher/speechd.conf` is the alternative for C clients.

- **Gorca** — Gorca's built-in default is the flat
  `$XDG_RUNTIME_DIR/voicego.sock`, which differs from voicego's canonical
  `$XDG_RUNTIME_DIR/voicego/voicego.sock`. Start Gorca with
  `--voicego-socket=$XDG_RUNTIME_DIR/voicego/voicego.sock`, or point
  voicego's `[transports.unix].path` at the flat path
  (`path = "$XDG_RUNTIME_DIR/voicego.sock"`) and adjust the unit if you do
  not use `RuntimeDirectory=voicego`.

Optional socket activation (`voicegod.socket` + the drop-in) keeps the socket
present across service restarts; see
`/usr/share/voicego/examples/systemd/` (or `contrib/systemd/` in the source
tree) and `docs/DEPLOYMENT.md` §2.3. It is off by default.

---

## 8. Multiple users, headless/kiosk, systemd notes

- VoiceGo is a **systemd user service** (one daemon per logged-in user), not
  a system service; each user can run their own instance on their own
  `$XDG_RUNTIME_DIR/voicego/voicego.sock`.
- For kiosks that must start at boot without a login session:
  `loginctl enable-linger <user>` enables the user manager at boot. A real
  PipeWire/ALSA device still requires the audio session to be available.
- User units cannot raise `LimitNOFILE`/`LimitMEMLOCK`/`LimitRTPRIO` above the
  inherited hard limits; see `contrib/systemd/README.md` for PAM limits.
- By default logs go to stderr → journald (`journalctl --user -u voicegod`).
  Optionally set `[server].log_file` (env-expanded; parent directory must
  exist) to write the same structured logs, including relayed engine stderr,
  to a regular file opened mode `0600` with built-in size rotation
  (`[server].log_rotate_mb` default 10 MiB, range `1..1024`;
  `[server].log_rotate_keep` default 5, range `0..100`; `0` discards the
  active file on rotation and creates no rotated copies, but pre-existing
  `<log_file>.N` files left behind (for example after lowering `keep`) are
  left untouched for the operator to remove). Symlinks and non-regular files
  are refused and an open failure is
  fatal at boot. Without `log_file`, journald owns rotation and persistence
  (set `Storage=persistent` in `/etc/systemd/journald.conf` if you need logs
  across reboots). `[server].log_format = "text"|"json"` selects
  human-readable text (default) or one JSON object per line; startup errors
  before the config is parsed stay text. At `log_level = "debug"`, per-command
  breadcrumbs are redacted (verb, line length and known `SET` setting name only
  — never speech text or client names) and repeated noisy debug lines are
  rate-limited (first line, then at most one per 60 s with `suppressed=<n>`).
  Engine plugins receive the host level/format via `VOICEGO_PLUGIN_LOG_LEVEL` /
  `VOICEGO_PLUGIN_LOG_FORMAT`, and their stderr is relayed with `engine=<name>`;
  engine logs rotate host-side with `log_file`.
- Optional observability endpoints are disabled by default:
  `[server].metrics_addr` (e.g. `"127.0.0.1:9090"`) serves only exact
  `/metrics` (`GET`/`HEAD`, cached for `[server].metrics_cache_ms`, default
  1000 ms, `0` disables caching; no history/persistence);
  `[server].pprof_addr` (e.g. `"127.0.0.1:6060"`) serves `/debug/pprof/*`,
  `/debug/wedge` and the deprecated `/metrics` alias. Addresses are
  env-expanded, validated and loopback (`127.0.0.1`) by default (non-loopback
  IPs log a WARN); both bind synchronously before engine boot, log their actual
  address at INFO, and **fail startup** on a bind error. `-metrics-addr` /
  `-pprof-addr` override non-empty config values. Example:
  `curl -fsS http://127.0.0.1:9090/metrics | head`. Recording:
  ADR-0012 (`docs/adr/0012-observability-http-and-logging.md`).
- State (SIGUSR2 profile bundles) lives under
  `~/.local/state/voicego/profiles`.

---

## 9. Binary size and UPX

Official release artifacts are built by `scripts/build_release.sh` with
`-trimpath -ldflags "-s -w"` and, by default (`UPX=1`), pack every staged
executable (`voicegod` and `voicego-engine-*`) with `upx --best --lzma` to
shrink the download. The bundled shared libraries in
`/usr/libexec/voicego/lib/` are **not** UPX-packed.

- UPX decompression happens at every spawn. Engine processes are spawned by
  the supervisor (eager engines at boot, piper on first use), so packed
  binaries trade disk size for slightly slower startup and extra RAM at
  exec time. The unit's `TimeoutStartSec=120s` covers normal eager startup;
  piper's first-use spawn may take somewhat longer. If startup latency
  matters, build with `UPX=0 scripts/build_release.sh` or unpack the binaries
  on your system (`upx -d -o <out> <binary>`, then install the unpacked file).
- Never UPX-pack the `.so` libraries or system libraries: unpacked `.so`
  files are required by the dynamic loader. Compress only executables.
- `ldd` does not work on UPX-packed executables (UPX strips the outer ELF
  dynamic section). The release verification script unpacks a scratch copy
  for the linkage invariant; keep unpacked copies for debugging and report
  any failure that appears only with packed binaries.
- **UPX version:** release CI uses pinned UPX 4.2.4 (downloaded from the
  official release and verified by SHA-256), the same version used for local
  builds and the tested artifacts. Distro `upx-ucl` 3.96 (e.g. Ubuntu 22.04)
  may also work — packing with 3.96 was verified on amd64 to produce working
  binaries of the same ~29% size (`upx --best --lzma`, `upx -t`, and running
  `voicegod -version` all succeed, and 4.2.4 can unpack them) — but 3.96 is
  not the release build tool. Other packer versions may vary; arm64 UPX
  behavior is not yet verified.

---

## 10. Troubleshooting

| Symptom | Check / fix |
|---|---|
| `voicegod.service` fails with "no engine available after boot" | `journalctl --user -u voicegod -b`; install at least one engine runtime (`libespeak-ng1` + `espeak-ng-data` are the usual minimal set) or enable one that is installed |
| `voicegod -lint` or journal logs `engine "..." excluded` | That engine's binary/library/data/model is missing; install it or set `enabled = false` for that block and restart. Check permissions too: a group/world-writable binary or directory is refused. |
| Third-party plugin never starts though the binary exists | Ensure an enabled `[[engines.engine]]` entry names it (unconfigured binaries are never executed), the binary name and `EngineInfo.name` match, and permissions are safe; `voicegod -lint` prints a snippet/config diagnostics. |
| Boot error "no engine available after boot" / "no engine binary found" | No enabled engine could start (e.g. no engine binaries in `plugin_dir`, or all enabled engines failed); reinstall or enable an engine whose runtime is installed |
| Journal WARN "configured default engine unavailable; using fallback engine" | `[defaults].engine` is excluded; set it to an installed engine to silence the warning |
| Socket missing after start | Unit must run as a **user** service (`systemctl --user`); check journal for bind errors; verify `transports.unix.path` and `RuntimeDirectory=voicego` |
| `spd-say`/Orca spawns upstream `speech-dispatcher` instead | Set `SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock` and disable autospawn (`DisableAutoSpawn` or `SPEECHD_CMD=/bin/false`) |
| No sound, no errors | Default sink mismatch (PipeWire): switch to `alsa-pipewire.toml` or the native `pipewire` sink; check `journalctl` for the opened device; verify volume/`pactl`/`wpctl`; `voicegod -lint` checks engines, not the audio device |
| Journal WARN `output module fallback` / pipewire unavailable | `libpipewire-0.3.so.0` missing, PipeWire daemon not reachable, or the `pipewire` sink was compiled as a stub (non-release build); `auto` falls back to ALSA. Install the library/daemon or set `output_module = "alsa"` explicitly |
| Startup fails with `bind server.metrics_addr` / `bind server.pprof_addr` | The configured observability address is invalid or the port is in use; fix the address/port, use `-metrics-addr`/`-pprof-addr` to override for testing, or clear the key to disable the endpoint |
| Orca does not show VoiceGo | Ensure the add-on files are in `~/.local/share/orca/` (not a `.py` syntax error), restart Orca with `orca --replace`; Orca 48.x is required by the add-on; stock-factory fallback works with `SPEECHD_ADDRESS` |
| First piper speech is slow or fails | Expected cold load (~1 s+); ensure models are under `~/.local/share/voicego/models` or `/usr/share/voicego/piper-models` and restart; check `journalctl` for `piper: ...` init errors |
| Config edited but no effect | Restart `voicegod.service` (root config and engine configs are read at start; there is no hot reload of them) |
