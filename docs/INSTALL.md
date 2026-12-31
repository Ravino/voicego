# Installing VoiceGo

VoiceGo is an SSIP-compatible speech server (a drop-in replacement for
speech-dispatcher's SSIP socket for Orca, Gorca, `spd-say` and other
libspeechd clients). This guide covers installing the `.deb` package, the RPM
package (Fedora/RHEL-family), the Arch Linux package, the one-line online
installer or the release tarball, enabling the systemd user service, choosing
audio output, selecting or disabling engines, and connecting screen readers.

For the configuration schema see [`docs/CONFIG.md`](CONFIG.md), for the
`voicego` control/plugin CLI and reload semantics see [`docs/CLI.md`](CLI.md)
and [`docs/PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md); for the source
build and operator deployment details see [`docs/DEPLOYMENT.md`](DEPLOYMENT.md)
and the repository `README.md`. Packaging assets live under `packaging/` and
`configs/release/`.

---

## 1. What you get

Release artifacts are built for two architectures: `amd64` (`x86_64`) and
`arm64` (`aarch64`). The arm64 tarballs, `.deb` and `.rpm` packages are built
natively on a `ubuntu-22.04-arm` runner with the same glibc 2.35 floor as
amd64; the Arch Linux package is published for `x86_64` only (arm64 users use
the arm64 `.deb`, `.rpm` or tarball). Each architecture comes in two variants:
the **default** variant has unpacked binaries (recommended: fast CLI and
engine startup), and the **UPX** variant packs every executable with
`upx --best --lzma` (~29% of the size) for disk- or bandwidth-constrained
installs. Installed paths and payload are identical; only binary packing and
the package/tarball names differ.

| Artifact | Default (unpacked) | UPX variant |
|---|---|---|
| Debian/Ubuntu package | `voicego_<version>_<arch>.deb` (`amd64`, `arm64`) | `voicego-upx_<version>_<arch>.deb` |
| RPM package (Fedora/RHEL) | `voicego-<version>-1.<rpmarch>.rpm` (`x86_64`, `aarch64`) | `voicego-upx-<version>-1.<rpmarch>.rpm` |
| Tarball | `voicego-<version>-linux-<arch>.tar.gz` (`amd64`, `arm64`; top dir `voicego-<version>-linux-<arch>/`) | `voicego-<version>-linux-<arch>-upx.tar.gz` (top dir `voicego-<version>-linux-<arch>-upx/`) |
| Arch Linux package | `voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst` (x86_64 only) | `voicego-upx-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst` |
| One-line installer | `install.sh` — downloads and verifies the latest default tarball, then runs its installer | n/a (always default) |
| Source snapshot | `voicego-<artifact_version>-src.tar.gz` — shared by both variants | same file |
| SBOM / checksums | one shared CycloneDX SBOM, one combined `SHA256SUMS` and per-asset `.sha256` sidecars | included in the same files |

The `.deb` payload is the FHS package: `/usr/bin/voicegod`, `/usr/bin/voicego`
(control/plugin CLI) and `/usr/bin/voicego-plugin`, the core engine plugin
(`espeak-ng`) in `/usr/libexec/voicego` with metadata in
`/usr/share/voicego/engines`, configs in `/etc/voicego`, systemd user units in
`/usr/lib/systemd/user`, docs, plugin contract docs/examples (including
`examples/engines.d/`) and Orca add-on in `/usr/share/doc/voicego`. The
tarball carries the same payload tree (`usr/`, `etc/`) plus `install.sh`,
`INSTALL.md`, `LICENSE`. The RPM package is built from the same release
payload (see §2 RPM); its RPM Version replaces hyphens in the artifact version
with dots (`2.9.0-rc1` → `2.9.0.rc1`), Release is `1`, and `rpmarch` is
`x86_64` on amd64 or `aarch64` on arm64, so a normal release is
`voicego-2.8.3-1.x86_64.rpm` or `voicego-2.8.3-1.aarch64.rpm`. The Arch package is built from the same release
stage (see §2 Arch Linux); each RPM and Arch package also has a `.sha256`
sidecar. The
source snapshot is a deterministic tracked tree for building external engine
plugins offline against the local `voicego` module; it contains no vendored
modules, so offline builds need a warm Go module cache. `build-info.txt`
records `variant=default` or `variant=upx`.

Installed system layout (`.deb`, `.rpm`, or tarball `--system`):

| Path | Purpose |
|---|---|
| `/usr/bin/voicegod` | Daemon (links no TTS library; ALSA/JACK/libsamplerate only; native PipeWire sink dlopens `libpipewire-0.3.so.0`) |
| `/usr/bin/voicego` | Control and plugin-manager CLI (`voicego ctl ...`, `voicego plugin ...`); pure Go, links no TTS/audio/PipeWire libraries |
| `/usr/bin/voicego-plugin` | Developer CLI for scaffolding/conformance-checking third-party engine plugins (`init`/`check`); not an engine binary |
| `/usr/libexec/voicego/voicego-engine-espeak-ng` | Core engine plugin (separate subprocess) |
| `/usr/share/voicego/engines/espeak-ng/plugin.json` | Core engine metadata (schema 1 manifest: compatibility, runtime requirements, config schema) |
| `/etc/voicego/voicego.toml` | Root config (dpkg conffile) |
| `/etc/voicego/engines/*.toml` | Per-engine plugin configs |
| `/etc/voicego/outputs/{alsa,alsa-pipewire,jack2,pipewire}.toml` | In-process sink configs |
| `/usr/lib/systemd/user/voicegod.service` (+ `voicegod.socket`) | systemd **user** units (not enabled by the package) |
| `/usr/share/voicego/examples/systemd/` | Optional socket-activation/limits drop-ins and notes |
| `/usr/share/doc/voicego/` | `INSTALL.md`, `LICENSE`, `copyright`, plugin docs (`PLUGIN_CONTRACT.md`, `PLUGIN_DEV.md`, `PLUGIN_SDK.md`, `ENGINE_CONTRACT.md`, `SPEC_V2.md`), `examples/` (engine plugin examples plus `examples/engines.d/` drop-in examples such as `espeak.toml`), Orca add-on (`orca/`) |

Classic espeak, RHVoice and piper are optional out-of-core plugins: release
packages do not include their binaries, configs or libraries. Install them per
user as described in §5. The tarball's `install.sh` does not install optional
plugin libraries either.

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
`libjack-jackd2-0`, `libsamplerate0`) and its **Recommends** (the core
espeak-ng runtime libraries/data: `libespeak-ng1`, `espeak-ng-data`, all in
Debian main; plus `libpipewire-0.3-0t64 | libpipewire-0.3-0`, `pipewire` and
`wireplumber` for the native PipeWire sink — `libpipewire` is dlopened, not a
hard `Depends`, so the daemon starts without it and `auto` falls back to
ALSA). RHVoice packages are in Debian **non-free** and are listed under
**Suggests** together with `pipewire-alsa`, `python3-speechd` and `orca`.
Classic espeak, RHVoice and piper are optional out-of-core plugins installed
separately for the current user (§5); classic espeak 1.1.0 links a static
wrapper with no bundled shared runtime library, and its voice data
(`espeak-data`) is not a package dependency or Recommends (the catalog
`espeak-data` asset supplies it; legacy pre-1.1.0 bundles carried
`libespeak.so.1` privately). The
core engine whose library/data is not installed is excluded cleanly at
startup. If you install with `--no-install-recommends`, missing engines are
likewise excluded.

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

**Variants (default vs UPX).** The default `voicego` package conflicts with
`voicego-upx`; the UPX package is `voicego-upx_<version>_<arch>.deb` with
`Package: voicego-upx`, `Provides: voicego` (so dependents work with either
variant) and `Conflicts: voicego`. Only one variant can be installed at a
time. To switch, back up `/etc/voicego` first, remove the installed package
(`sudo apt remove voicego` or `sudo apt remove voicego-upx`), then install the
other variant with `sudo apt install ./<other deb>`. Depending on how you
answer dpkg's conffile prompt, edited files are kept as `.dpkg-old` or
restored from the package; compare them against your backup afterwards.
Verify the variant with `upx -t <binary>`: it must pass on every executable of
`voicego-upx` and must report "not packed" on every executable of `voicego`.

### Fedora / RHEL-family (`.rpm`, Fedora 42+ / RHEL 9+ family)

The release attaches the default `voicego-<version>-1.<rpmarch>.rpm` (for a
normal release, `voicego-2.8.3-1.x86_64.rpm` on amd64 or
`voicego-2.8.3-1.aarch64.rpm` on arm64) and the UPX
`voicego-upx-<version>-1.<rpmarch>.rpm`, each with a `.sha256` sidecar and in
the merged `SHA256SUMS`. RPM Version replaces hyphens in the artifact version
with dots (`2.9.0-rc1` → `2.9.0.rc1`), Release is `1`, and `rpmarch` is
`x86_64` on amd64 or `aarch64` on arm64. Install with `dnf` so hard runtime
dependencies resolve from enabled repositories:

```bash
sha256sum -c SHA256SUMS --ignore-missing
sudo dnf install ./voicego-<version>-1.<rpmarch>.rpm   # x86_64 on amd64, aarch64 on arm64
```

Hard runtime dependencies are recorded as automatic library soname requires
(`libasound.so.2`, `libjack.so.0`, `libsamplerate.so.0`, `libstdc++.so.6`,
`libgcc_s.so.1`, `libc.so.6`) plus `glibc >= 2.34`; `jack-audio-connection-kit`
or `pipewire-jack-audio-connection-kit` can satisfy `libjack.so.0`. Weak
dependencies (`Recommends: espeak-ng, pipewire, wireplumber`; `Suggests:
pipewire-alsa, speech-dispatcher, orca`) mirror the `.deb`; `libpipewire` is
dlopened at runtime and not a hard requirement, and a core engine whose
runtime library or data is absent is excluded cleanly at startup. With
`--setopt=install_weak_deps=False`, install the `espeak-ng` package separately
if you want the core engine to load.

The package does **not** start or enable any service and never runs
`systemctl` from scriptlets. Enable the systemd user service as your desktop
user using the commands above. Files under `/etc/voicego` are marked
`%config(noreplace)`, so rpm preserves your edits (writing `*.rpmnew` on
upgrades). To remove: `sudo dnf remove voicego` (or `rpm -e voicego`); rpm
keeps modified config files as `*.rpmsave` unless removed explicitly.

**Variants (default vs UPX).** The default `voicego` package declares
`Conflicts: voicego-upx`; `voicego-upx` declares `Provides: voicego`,
`Conflicts: voicego` and `Obsoletes: voicego` (so it can replace the default
package). Only one variant may be installed. Back up `/etc/voicego`, remove
the installed variant (`sudo dnf remove voicego` or `sudo dnf remove
voicego-upx`), then install the other RPM. Verify packing with `upx -t
<binary>` as with the other packages.

The package is built and smoke-tested in a pinned multi-arch `fedora:44`
container (amd64 on `ubuntu-latest`, arm64 on `ubuntu-22.04-arm`) by
`packaging/rpm/build_rpm_pkg.sh` (see `packaging/rpm/README.md`). License
texts are at `/usr/share/doc/voicego/LICENSE`.

### Arch Linux (`voicego` package / AUR `voicego-bin`)

The release attaches
`voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst` and
`voicego-upx-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst` for x86_64 only (`pkgver`
has hyphens replaced by dots, e.g. `2.0.5-local.1` → `2.0.5.local.1`), each
with a `.sha256` sidecar and in the merged `SHA256SUMS`. Arch arm64 packages
are not published: the official `archlinux:base-devel` image has no arm64
manifest and Arch Linux ARM's `jack2` does not provide `libjack.so=0-64`;
arm64 users install the arm64 `.deb`, `.rpm` or tarball. The default variant
is recommended; pick `voicego-upx` only when disk/bandwidth is constrained.
Install the default with:

```bash
sha256sum -c SHA256SUMS --ignore-missing
sudo pacman -U voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst
```

The UPX package is named `voicego-upx` (`provides=('voicego')`,
`conflicts=('voicego')`, while the default package `conflicts=('voicego-upx')`)
and can be installed the same way from
`voicego-upx-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst`. Only one variant may be
installed; back up `/etc/voicego`, `sudo pacman -R voicego` (or
`voicego-upx`), then `sudo pacman -U` the other package. Pacman keeps
modified configs as `.pacsave` when you remove the old package; restore or
compare with your backup. Verify packing with `upx -t <binary>` (`upx -t`
passes on all executables of `voicego-upx`, and fails as "not packed" on the
default variant). The AUR `voicego-bin` template tracks the default (unpacked)
variant only.

Hard dependencies are `glibc`, `alsa-lib`, `libsamplerate`, `libjack.so=0-64`
(`jack2` or `pipewire-jack`), `libgcc` and `libstdc++`. Optional packages
(`pacman -Qi voicego` / `optdepends`) provide engine and output runtimes:
`libpipewire` + `pipewire` + `wireplumber` (native PipeWire sink; dlopened at
runtime, not required), `pipewire-alsa`, `espeak-ng` (default engine),
`speech-dispatcher` and `orca`. Classic espeak, RHVoice and piper are optional
out-of-core plugins, not Arch package dependencies; install them separately
per user (§5).

The package uses the same FHS layout as the `.deb`
(`/usr/bin/voicegod`, `/usr/bin/voicego`, `/usr/bin/voicego-plugin`,
`/usr/libexec/voicego/`, `/usr/share/voicego/engines/espeak-ng/plugin.json`,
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

### One-line install (recommended for new installs)

```bash
curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh
```

`install.sh` (published as a release asset) detects Linux x86_64/amd64 or
aarch64/arm64, selects the latest release's default (non-UPX) tarball for that
architecture from `SHA256SUMS`, downloads it from the same release, verifies
its SHA-256, extracts it to a temporary directory, runs the tarball's
`install.sh` (per-user into `~/.local` by default), and removes the temporary
directory. Arguments after `-s --` are forwarded to the tarball installer:

```bash
# system-wide into /usr and /etc/voicego
curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sudo sh -s -- --system
# pin a release version/tag (leading v/voicego- accepted)
curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh -s -- --version 2.8.4
# custom locations, --no-units, --uninstall and --purge-config are forwarded too
curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh -s -- --prefix "$HOME/opt/voicego"
```

The online installer supports x86_64/amd64 and aarch64/arm64 Linux and always
selects the default non-UPX tarball for the host architecture (use a package
above or download the UPX tarball manually for UPX). `VOICEGO_VERSION` is
equivalent to `--version`;
`VOICEGO_BASE_URL` overrides the releases root URL (for a local `file://` or
HTTP mirror in tests). It requires `curl`, `tar` and `sha256sum`.

For the default (unpacked) variant:

```bash
sha256sum -c SHA256SUMS --ignore-missing
tar -xzf voicego-<version>-linux-<arch>.tar.gz
cd voicego-<version>-linux-<arch>
./install.sh                 # per-user into ~/.local, no root
```

For the UPX variant use `voicego-<version>-linux-<arch>-upx.tar.gz` and its
top-level directory `voicego-<version>-linux-<arch>-upx/`; `install.sh` and
the installed paths are identical. Both tarball variants can be installed over
each other in place (same target paths, no package conflicts); to switch, back
up your configs, run `./install.sh` from the other tarball, and verify with
`upx -t <binary>` (`voicegod`, `voicego`, `voicego-plugin` and the core engine
plugin under `bin/` and `libexec/voicego/`).

Per-user defaults (override with `--prefix`, `--config-dir`, `--systemd-dir`):

| Item | Default location |
|---|---|
| Daemon / engines | `~/.local/bin/voicegod`, `~/.local/bin/voicego` (control/plugin CLI) and `~/.local/bin/voicego-plugin` (when staged), `~/.local/libexec/voicego/`, core metadata under `~/.local/share/voicego/engines/` |
| Config | `${XDG_CONFIG_HOME:-~/.config}/voicego/voicego.toml` + `engines/` + `outputs/` |
| systemd user units | `${XDG_CONFIG_HOME:-~/.config}/systemd/user/voicegod.{service,socket}` |
| Docs / Orca add-on | `~/.local/share/doc/voicego/` (including plugin docs and `examples/`, with `examples/engines.d/espeak.toml`) |
| Examples / build info | `~/.local/share/voicego/` |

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

Uninstall removes the core binaries, units, docs and examples; it keeps
`voicego.toml` and engine/output configs unless `--purge-config` is given.
Optional per-user plugins installed in XDG directories are not touched.

---

## 4. First-run verification

```bash
# 1. Validate config + live engine catalogs (spawns eager engines briefly,
#    binds no transports):
voicegod -lint -config /etc/voicego/voicego.toml
#    per-user tarball:
~/.local/bin/voicegod -lint -config ~/.config/voicego/voicego.toml
# Success prints: "voicegod: config and plugin catalogs valid"

# 2. Service + socket (and inspect through the CLI):
systemctl --user status voicegod.service
ls -la "$XDG_RUNTIME_DIR/voicego/"
voicego ctl status --json
journalctl --user -u voicegod -b | tail -n 40

# 3. Speak — simplest check with the voicego CLI:
voicego say 'hello voicego'

#    Or through libspeechd (spd-say comes from the speech-dispatcher package; or use Orca):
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
`/usr/bin/voicego` (control/plugin manager, e.g. `voicego ctl ...` and
`voicego plugin ...`), `/usr/bin/voicego-plugin` (tarball: under
`$PREFIX/bin/`), the core engine metadata under
`/usr/share/voicego/engines/espeak-ng/plugin.json`, and the plugin docs and
`examples/` (including `examples/engines.d/espeak.toml`) under
`/usr/share/doc/voicego/`; attach the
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

Release packages ship and enable only the core engine `espeak-ng` in
`configs/release/voicego.toml` (`/etc/voicego/voicego.toml`, or
`~/.config/voicego/voicego.toml` for a per-user install). Classic espeak,
RHVoice, piper, piper-streaming, newfon, granit, lumen, vesper, zarya, kadet,
largo and tremola are **optional out-of-core plugins**: their binaries, configs and
libraries are not in release artifacts. The catalog also offers an
`espeak-ng` plugin bundle with the recommended `espeak-ng-data` asset for
hosts that prefer a self-contained per-user engine over the system
`libespeak-ng1` package (the core release already ships the same engine).
Install them for the current
user from the signed plugin catalog (`voicego plugin search`,
`voicego plugin info <name>`, `voicego plugin install <name>`; the published
catalog includes Linux `amd64`/`arm64` artifacts for `espeak-ng`,
`piper-streaming`, Newfon 0.6.0 (external staticlib), Kadet 1.0.0 and Tremola
1.0.0 (external staticlib) and the other external engines with `min_voicego:
2.8.1` gating;
the schema-2 catalog needs voicego 2.8+; see
[`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md)) or from a local signed bundle. Catalog installs bundle
the engine's private libraries under `$ORIGIN/lib` and offer recommended data
assets (classic `espeak-data`, eSpeak NG `espeak-ng-data`, RHVoice Russian
language + voices, piper
`ru_RU-irina-medium`) by default; Newfon's optional `newfon-rulex-data` is
selected explicitly. The legacy per-user `install-linux.sh`
installers for classic espeak, RHVoice and piper now also accept schema-2
`plugin.json` bundles and stage each engine into its own private
`plugins/<engine>/` directory (libraries in `plugins/<engine>/lib/`), so
engines no longer overwrite a shared `plugins/lib`; classic espeak and RHVoice
still need voice data, not system TTS runtime libraries. Prerequisites,
per-user legacy installers and source bundle builders are documented in
[Classic espeak (optional)](#classic-espeak-optional),
[RHVoice (optional)](#rhvoice-optional), [Piper (optional)](#piper-optional)
and [Newfon (optional)](#newfon-optional); see
[`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) for catalog status, trust
and key rotation, and the maintainer runbook.

Core engine:

| Engine | Load | Default config | Runtime needs (Debian/Ubuntu packages) | Notes |
|---|---|---|---|---|
| `espeak-ng` | eager | `engines/espeak-ng.toml` | `libespeak-ng1`, `espeak-ng-data` | Default engine; ~1.6 ms first-chunk; no models |

Optional engines (installed per user; catalog and schema-2 legacy bundles carry
private per-engine libraries, so no system TTS runtime library package is
required):

| Engine | Load | Default config | Runtime needs | Notes |
|---|---|---|---|---|
| `espeak` (classic) | eager (managed drop-in or legacy installer stanza) | `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/espeak.toml` (seeded by `voicego plugin install` or generated by the legacy installer) | Static external wrapper 1.1.0 (no bundled shared library; legacy pre-1.1.0 bundles carry `libespeak.so.1`) + voice data: `espeak-data` catalog asset, `espeak-data` package (Debian/Ubuntu), `espeak` (Arch/Fedora), or a user `--data-path`/`voice_data_path` | Classic eSpeak compatibility; ~30 ms; see [Classic espeak (optional)](#classic-espeak-optional) |
| `espeak-ng` (catalog plugin) | eager (managed drop-in) | `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/espeak-ng.toml` (seeded) | Bundled `libespeak-ng.so.1` + voice data: recommended `espeak-ng-data` catalog asset, system `espeak-ng-data` package (Debian/Ubuntu) or `espeak-ng` (Arch/Fedora), or user `voice_data_path` | Same engine as the core release, installable per user from the catalog (`min_voicego: 2.8.1` in the 2.8-line refresh) |
| `rhvoice` | eager (managed drop-in or installer stanza) | `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/rhvoice.toml` (seeded by `voicego plugin install` or generated) | Bundled RHVoice libraries (catalog or schema-2 legacy bundle) + voice data: catalog language/voice assets, `rhvoice-*` voice packages, or user `--data-path` (default `/usr/share/RHVoice`) | Recommended install adds Russian language + Irina voice; see [RHVoice (optional)](#rhvoice-optional) |
| `piper` | eager (managed drop-in; plugin config supports lazy) | `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/piper.toml` (seeded or generated) | plugin-bundled sherpa-onnx/ONNX Runtime libs; VITS models from catalog assets or user-supplied | Models are not shipped; recommended asset install adds `ru_RU-irina-medium`, or supply your own under `models_path`; see [Piper (optional)](#piper-optional) |
| `newfon` | eager (managed drop-in) | `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/newfon.toml` (seeded) | Pinned external `Ravino/voicego-engine-newfon` v0.1.0 staticlib linked into the plugin (no host TTS library); speech works without Rulex; optional `newfon-rulex-data` catalog asset or user `data_path` enables Rulex (`use_rulex = true`) | Catalog `newfon` 0.6.0 is a schema-2 bundle (`min_voicego: 2.8.1`); see [Newfon (optional)](#newfon-optional) |
| `kadet` | eager (managed drop-in) | `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/kadet.toml` (seeded) | Pinned external `Ravino/voicego-engine-kadet` v0.1.0 staticlib linked into the plugin (no host TTS library); recommended `kadet-voice-egor` catalog voice pack under `data_path` | Early streaming enabled by default (22050 Hz, Russian/Ukrainian); see [`cmd/voicego-engine-kadet/README.md`](../cmd/voicego-engine-kadet/README.md) |
| `tremola` | eager (managed drop-in) | `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/tremola.toml` (seeded) | Pinned external `Ravino/voicego-engine-tremola` v0.1.1 staticlib linked into the plugin (no host TTS library); recommended `tremola-voice-full` catalog voice pack under `data_path/full/` | Ten Russian character voices (`diktor` default); early streaming enabled by default (22050 Hz); see [`cmd/voicego-engine-tremola/README.md`](../cmd/voicego-engine-tremola/README.md) |

Install the core engine dependency explicitly if you skipped Recommends:

```bash
sudo apt install libespeak-ng1 espeak-ng-data                    # espeak-ng (main)
```

### Degradation by exclusion

The supervisor starts every eager engine independently:

- **Missing runtime library / voice data / model directory** (loading a
  bundled or system `libespeak*`/`librhvoice*` library fails, or
  initialisation cannot build a catalogue): that engine is logged at
  WARN ("engine spawn failed; excluding"
  / "eager engine failed boot; excluded"), transitions to `EXCLUDED`, and the
  daemon continues with the remaining engines. A request naming an excluded
  engine returns an SSIP error (excluded engines are omitted from
  `LIST OUTPUT_MODULES`).
- **Missing engine binary** (the `voicego-engine-<name>` file is absent, e.g.
  partially copied install or an optional plugin that was not installed): also
  logged at WARN and excluded before spawning (`engine binary not found on
  search path; excluding engine`); the daemon continues with the engines whose
  binaries exist. Under `validate = "strict"` a missing binary is fatal at boot
  for that enabled engine.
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
- **Lazy engines** (e.g. piper when its config sets `load = "lazy"`): a lazy
  engine is registered at boot and spawned on first use, so missing libs or
  models show up on the first request for it (which fails and marks the
  engine excluded) rather than at boot. `voicegod -lint` forces validation of
  lazy engines, so it spawns them and reports failure (WARN under `warn`,
  ERROR under `strict`). To get boot-time validation/exclusion, set
  `load = "eager"` in its block (the piper installer does this; it costs ~1–3
  s and ~50–100 MiB at startup when models are present, since eager engines
  are warmed at boot).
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
name = "espeak-ng"
enabled = false          # was true
load = "eager"
config = "/etc/voicego/engines/espeak-ng.toml"
validate = "warn"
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
`engine = "rhvoice"`, `language = "ru"`, `voice = "Irina"` after installing
the optional RHVoice plugin. Clients can also pick an engine per session with
SSIP `SET OUTPUT_MODULE <engine>`; per-engine voices/rates/punctuation live in
`/etc/voicego/engines/<engine>.toml` (or
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/<engine>.toml` for optional
per-user plugins).

### Engine configuration notes

- **espeak-ng** — `voice_data_path` is commented out/omitted from the shipped
  templates, so an unset key uses libespeak-ng's compiled-in data
  location (portable across architectures); a catalog `espeak-ng-data` install
  seeds `voice_data_path` with the engine data root (the parent containing
  `espeak-ng-data/`). The release config uses
  `default_voice = "English (America)"` and `default_language = "en-US"`
  because espeak-ng 1.52's catalogue exposes display names and region tags
  (`en-US`, `en-GB`), not bare `en`; `-lint` requires exact catalogue matches.
  Set `voice_set = "curated"` to trim Orca's Voice-Family list.
- **classic espeak (optional)** — `voice_data_path` unset uses libespeak's
  compiled-in location; otherwise it is the **parent** directory containing
  `espeak-data/` (classic `espeak_Initialize` appends `espeak-data` itself,
  whereas libespeak-ng also probes `<path>/espeak-ng-data` before `<path>`).
  The catalog `espeak-data` binding seeds that parent directory when the key is
  absent or blank. Catalogue names are `default` (en), `russian` (ru), etc.
- **newfon (optional)** — the shipped template omits `data_path` and
  `rulex_dictionary` and sets `use_rulex = false`, so the engine speaks without
  a Rulex database. Install the optional `newfon-rulex-data` catalog asset (or
  set `data_path` to a directory containing `rulex/rulex.db` and
  `rulex/locale/`) and set `use_rulex = true` to enable Rulex; an explicit
  absolute `rulex_dictionary` path takes precedence.
- **RHVoice (optional)** — `data_path = "/usr/share/RHVoice"` (or the
  installer's `--data-path`). Voice names are **case-sensitive** and must
  exist in the installed voice package: English voices are `Alan`, `Bdl`,
  `Clb`, `Slt`, `Evgeniy-Eng`, `Lyubov`; the Russian package provides `Irina`,
  `Evgeniy-Rus`, `Vitaliy-ng` and others. If only English voices are
  installed, set e.g. `default_voice = "Alan"` and `default_language = "en"`;
  otherwise the engine is excluded for missing `Irina`. An unknown default
  voice produces an error that lists the available voices (and suggests the
  exact-case name when only case differs).
- **piper (optional)** — the installer writes an absolute `models_path` into
  the generated config. The plugin does **not** expand `~` or environment
  variables: if you set `models_path`, use an absolute path. The generated
  config sets `default_voice`/`default_language` to an installed voice;
  `default_voice = ""` selects the alphabetically-first installed voice so
  partial model sets still work. A default voice not present in the catalogue
  excludes the engine.

### Classic espeak (optional)

Classic espeak is the classic eSpeak 1.48 engine, kept as an optional
out-of-core plugin for voice catalogues and behaviours that differ from
espeak-ng. It is not part of the core release artifacts; plugin 1.1.0 links
the pinned external static C ABI wrapper (`libespeak_tts.a`, no bundled
`libespeak.so.1`) and ships as a schema-2 signed plugin bundle
(`espeak-<version>-linux-<arch>.tar.gz`, `plugin.json`) installed per user
with `voicego plugin install`. The catalog bundle declares host requirements
(glibc/libm/libpthread, no bundled shared library); the recommended
`espeak-data` catalog asset (1.0.1, verified from the external
`voicepacks-v1` release) supplies the voice data, so no system
`libespeak`/`espeak-data` is needed. Local builds from source need only the
normalized external engine release input (`include/espeak_tts.h` +
`libespeak_tts.a`) instead of system `libespeak-dev` headers; the pre-1.1.0
legacy installer (`install-linux.sh` with bundled `libespeak.so.1`) remains
frozen for older bundles and preflights bundled-library resolution. The
template leaves `voice_data_path`
unset, which uses libespeak's compiled-in data location (on
Debian `/usr/lib/x86_64-linux-gnu/espeak-data`); a catalog `espeak-data` asset
seeds the binding root when the key is absent, blank or a placeholder; set an
absolute parent path only for non-standard prefixes.

#### Install the release plugin bundle (preferred)

The schema-2 plugin bundle and catalog are signed with the project Ed25519 key.
Verify and install it for the current user (no root):

```bash
# From the downloaded release asset (not part of the core tarball):
voicego plugin install --file espeak-<version>-linux-<arch>.tar.gz \
  --trust-key /path/to/voicego-plugin-public-key.json
# Or resolve from the schema-2 signed plugin catalog on the plugin-catalog
# release (or a locally built --index PATH):
voicego plugin install espeak \
  --trust-key /path/to/voicego-plugin-public-key.json
```

The schema-2 catalog is published on the `plugin-catalog` release (2026-12-31,
publish run 52949389301; `plugin-index-v2.json` SHA-256
`7fbf3fd029275f904355a4c846999c976b9365acf2f6c357fa5ecf47eed05c46`) with Linux
`amd64`/`arm64` artifacts; the frozen schema-1 catalog on the same release
serves shipped 2.7.x clients and is not read by this CLI. The published
catalog includes external `newfon` 0.6.0, external `kadet` 1.0.0 with
`kadet-voice-egor` 1.0.0, external `tremola` 1.0.1 with `tremola-voice-full`
1.0.1, and `min_voicego: 2.8.1` gating on `newfon`, `kadet`, `tremola`,
`espeak-ng` 1.0.2 and `lumen` 1.0.1 (upgrade core to 2.8.1 before installing
or updating them). A
release build of `voicego` embeds the project
catalog public key (key id `voicego-catalog-2026`), so `voicego plugin install
espeak` from the default catalog needs no `--trust-key`; source or otherwise
unconfigured builds do, as shown above. Trust comes from a `--trust-key FILE`
argument, `VOICEGO_PLUGIN_TRUST_KEYS` (JSON or colon-separated key files), or a
configured trust ring; the repository holds no signing key. The CLI embeds an
empty project-key placeholder unless a release build injects the Ed25519
public key at build time (`-ldflags -X`; see `docs/PLUGIN_DISTRIBUTION.md` §2),
and an unconfigured build rejects the default catalog with exit 2. A custom
`--index URL|PATH` catalog requires explicit trust. `--allow-unsigned` is for
local tests only: it permits an unsigned bundle/catalog after an explicit
warning and records the install as unsigned in the plugin ledger; never use it
for release assets or catalogs. Inspect first with `voicego plugin search
espeak --json` or `voicego plugin info espeak`, and add `--dry-run` to preview
an install. Offline bundles can be signed locally with
`scripts/plugin_bundle_sign.py` (`keygen` → PKCS#8 Ed25519 key mode `0600` +
JSON trust file, `sign-manifest` → `plugin.json.sig`) and installed with
`--trust-key <trust-file>`; the conformance probe picks a Cyrillic phrase
automatically for `ru*` engine catalogs, so Russian-only native plugins install
without `--no-check` or `--allow-unsigned` once signed.

`voicego plugin install` verifies the archive signature, schema-2 manifest and
file hashes/modes, checks host requirements (selecting the oldest compatible
artifact and refusing before download with unmet reasons), stages the binary
and manifest under `$XDG_DATA_HOME/voicego/plugins/espeak/<version>/` with the
activation symlink in `$XDG_DATA_HOME/voicego/plugins/`, writes the plugin
ledger under `$XDG_STATE_HOME/voicego/plugins/`, seeds
`$XDG_CONFIG_HOME/voicego/engines/espeak.toml` (mode 0600), and writes the
managed user drop-in `$XDG_CONFIG_HOME/voicego/engines.d/espeak.toml` (mode
0644, enabled eager/`validate = "warn"`, absolute config path). Without an
explicit selection it also installs recommended compatible assets (the
`espeak-data` asset; TTY confirms with `[Y/n]`, non-TTY installs
automatically; `--no-assets`, `--asset` or `--recommended` control selection).
The seeded config matches `configs/engines/espeak.toml`; see
`examples/engines.d/espeak.toml` for the drop-in shape. A root
`[[engines.engine]]` entry with `name = "espeak"` in `voicego.toml` overrides
the drop-in (the daemon reports the shadowed drop-in). Reload/restart your
voicego service as prompted. `voicego plugin list --installed`,
`voicego plugin update`, `voicego plugin asset update espeak`, `voicego plugin
remove espeak` and `--no-reload` manage the installed plugin.

#### Build, sign and publish the bundle (maintainers)

Plugin 1.1.0 links the pinned external classic eSpeak static C ABI wrapper
(`include/espeak_tts.h`, `libespeak_tts.a`, no bundled shared library). Resolve
the normalized engine input with `scripts/resolve_plugin_inputs.py engine
--engine espeak --arch amd64|arm64`, then build the schema-2 bundle with
`cmd/voicego-engine-espeak/build_bundle.py --engine-dir DIR` (or
`build_native.sh` for a signed bundle), or run the release baseline through
`scripts/build_native_bundles_container.sh --engine espeak` in the digest-pinned
Debian 11 container. `make espeak-bundle` drives that container path
(`ESPEAK_INPUTS` = normalized engine input, `NATIVE_BUNDLE_ARCH=amd64|arm64`;
local mode takes `ESPEAK_ENGINE_DIR`/`--engine-dir`). The `espeak-data` 1.0.1
catalog asset is verified from the immutable external `voicepacks-v1` release
by `scripts/build_espeak_voice_assets.py build-catalog`
(`espeak-voice-pack-release-v1`) and installed as a separate asset; it is not
part of the plugin archive. Catalog publication signs the bundle archives
through `scripts/build_plugin_catalog.py` in protected CI.

```bash
# Normalized external engine input and signed local bundle (signing key kept
# OUTSIDE the repository; --key-id must match clients' trust ring):
python3 scripts/resolve_plugin_inputs.py engine --engine espeak --arch amd64 \
  --out build/native-inputs/espeak-amd64 --cache-dir build/pins/cache
ESPEAK_ENGINE_DIR=build/native-inputs/espeak-amd64 \
  bash cmd/voicego-engine-espeak/build_native.sh \
  --out build/espeak-plugin \
  --signing-key /path/to/plugin-signing-ed25519.pem \
  --key-id voicego-catalog-2026

# Release-style Debian 11 container bundle + archive:
bash scripts/build_native_bundles_container.sh --engine espeak --arch amd64 \
  --distro debian11 --inputs build/native-inputs/espeak-amd64 \
  --out build/espeak-bundle --go-version 1.26.12 --revision \
  9c85bc76e5414b1f76923fab8b3f4e2c7cae5b15 --force
```

The frozen pre-1.1.0 helpers (`scripts/build_espeak_plugin_bundle.py`,
`cmd/voicego-engine-espeak/build_bundle_legacy.py`, `install-linux.sh`,
`make espeak-plugin-bundle`) still repackage legacy bundles carrying bundled
`lib/libespeak.so.1` and the `espeak-classic-data-build-v1` recipe. The
schema-2 release pipeline builds the catalog (`espeak`, `rhvoice`, `piper`,
`newfon`, `espeak-ng`, plus data assets) in protected CI:
the `sign-publish` job runs in
the `plugin-catalog` environment with the external signing key as the
`VOICEGO_PLUGIN_SIGNING_KEY_PEM` repository secret and publishes immutable
assets with `--publish`; the 2.8 workflow ran green on GitHub-hosted runners
(run 51449613263) and published the schema-2 catalog on 2026-12-24 (the frozen
schema-1 catalog is left untouched). The 2.8-line refresh extends the matrix
to `amd64` and `arm64` (hosted arm64 runners; Mint smoke images stay
`amd64`-only). The release workflow reads only the
optional `VOICEGO_PLUGIN_TRUST_KEY_ID` and `VOICEGO_PLUGIN_TRUST_KEY_B64`
repository variables (public key only) to embed the default-catalog trust key
in the `voicego` CLI; never commit or store a private key in repository
variables. Unsigned output is only for local testing (`--allow-unsigned`, or
`ESPEAK_W6_FLAGS=--allow-unsigned`). For the full catalog build, signing and
publication runbook with `scripts/build_plugin_catalog.py`, see
[`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) §8 and
[`PLUGIN_CATALOG_AUTOMATION.md`](PLUGIN_CATALOG_AUTOMATION.md).

#### Legacy source installer (frozen pre-1.1.0)

`cmd/voicego-engine-espeak/build_bundle_legacy.py` and `install-linux.sh`
remain frozen for older versions that ship schema-2 bundles with bundled
`lib/libespeak.so.1`; use the catalog or the new external builder above for
1.1.0+. The legacy installer verifies the schema-2 manifest, hashes and modes,
stages the bundled `lib/*` libraries into the engine's private
`${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/espeak/lib/`, installs the
binary at `.../plugins/espeak/voicego-engine-espeak`, and creates the relative
activation symlink `.../plugins/voicego-engine-espeak ->
espeak/voicego-engine-espeak`. It preflights that `libespeak.so.1` resolves
from the private lib directory through the plugin RUNPATH (no
`LD_LIBRARY_PATH` and no system `libespeak1`) and that `espeak-data` is
available, then installs the license under `.../voicego/espeak`,
generates `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/espeak.toml`
(`voice_data_path` set to `--data-path`, `default_voice = "default"`,
`default_language = "en"`), and appends an enabled eager/`validate = "warn"`
`espeak` stanza to your user `voicego.toml`. Existing engine configs and
stanzas are left untouched; changes are backed up under
`${XDG_STATE_HOME:-~/.local/state}/voicego/backups/espeak-<UTC>-<pid>` and
rolled back on failure. It validates with `voicegod -lint` and
`voicego-plugin check`, and never starts, stops or reloads services or plays
audio. It has no uninstall command (roll back manually from the printed backup
manifest). `--dry-run` prints changes without writing;
`--default-voice`/`--default-language` override defaults for a fresh config.
From the repository, `make espeak-install-test` runs the legacy installer
contract test against a scratch home (optional, outside `make gate`); its
real source-build case skips once the pre-1.1.0 backend sources are absent
from HEAD, while the frozen bundle-install cases still run.
`make plugin-coexistence-test` installs schema-2 classic espeak, RHVoice and
piper bundles into one scratch XDG tree in several orders and verifies each
engine's private lib digests, activation symlinks and RUNPATH resolution.

### RHVoice (optional)

RHVoice is an optional out-of-core engine. The 2.8 catalog pipeline builds a
signed schema-2 bundle with private RHVoice libraries under `$ORIGIN/lib` and
recommended language/voice assets (Russian language + Irina voice), so a
catalog install needs no system `librhvoice` or `rhvoice-*` packages; these
assets are installed by default after the engine (TTY confirms `[Y/n]`,
non-TTY installs automatically; `--no-assets`/`--asset` control selection).
Catalog install also seeds `data_path`, `default_voice` and `default_language`
when those keys are absent, blank or placeholders. The schema-2 catalog is
published (v2.8.0, 2026-12-24; the 2.8-line refresh adds `arm64` artifacts);
users can also build a signed catalog locally (`--index PATH`) or
use the legacy flow below. The legacy source installer also uses a schema-2
bundle with private bundled libraries, so it needs voice data only (no system
`librhvoice5` runtime package).

To build a native plugin bundle from the source tree (or source snapshot):

```bash
# 1. Build a native bundle (Go, C compiler/cgo, readelf,
#    RHVoice headers/libs such as RHVoice.h and libRHVoice.so):
python3 cmd/voicego-engine-rhvoice/build_bundle.py \
  --out build/rhvoice-bundle --force
#    Extracted packages in a non-standard prefix: add --rhvoice-root <prefix>.
#    (librhvoice-dev on Debian/Ubuntu, or --include-dir/--lib-dir.)

# 2. Install for the current user (no root, XDG paths only):
bash cmd/voicego-engine-rhvoice/install-linux.sh \
  --bundle build/rhvoice-bundle --data-path /usr/share/RHVoice
#    Source mode builds and installs in one step:
#    bash cmd/voicego-engine-rhvoice/install-linux.sh \
#      --voicego-repo /www/voicego --data-path /usr/share/RHVoice
#    Add --dry-run to preview the plan without writing or validating.
```

`build_bundle.py` and `install-linux.sh` both use schema-2 `plugin.json`; the
installer requires the bundled `lib/libRHVoice.so.5` (and its bundled support
libraries) in the bundle and does not require a system `librhvoice5` runtime
package. Voice data is still required: install at least one RHVoice voice
package — `rhvoice-russian` or `rhvoice-english` (e.g. `sudo apt install
rhvoice-russian rhvoice-english` on Debian non-free / Ubuntu multiverse; on
Arch `rhvoice` plus the voice packages) — or point `--data-path` at a
user-owned tree. Voice data lives under `/usr/share/RHVoice`
(`voices/*/voice.info` and `languages/`). The installer preflights bundled
library resolution from the engine's private lib directory (via plugin
RUNPATH, no `LD_LIBRARY_PATH`) and the voice data; if voice data is missing it
prints distro-specific commands and rootless extraction instructions (extract
`.deb` voice-data packages into a user-owned prefix, no library path needed),
then exits without changes. Python 3.11+ is required.

The installer stages the plugin at
`${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/rhvoice/voicego-engine-rhvoice`,
the bundled libraries under `.../plugins/rhvoice/lib/`, creates the relative
activation symlink `.../plugins/voicego-engine-rhvoice ->
rhvoice/voicego-engine-rhvoice`, and puts the RHVoice license under
`.../voicego/rhvoice`. It generates
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/rhvoice.toml` (`data_path`,
`default_voice`, `default_language`; default voice `Irina` when installed,
otherwise the first Russian or available voice), and appends an
`enabled = true`, `load = "eager"`, `validate = "strict"` stanza to your user
`voicego.toml`. Existing engine configs and engine stanzas are left
untouched; changes are backed up under
`${XDG_STATE_HOME:-~/.local/state}/voicego/backups/rhvoice-<UTC>-<pid>` and
rolled back on failure. It validates the config with `voicegod -lint` and the
plugin with `voicego-plugin check`, never starts, stops or reloads services or
plays audio — restart your voicego user service yourself. There is no
uninstall command; roll back manually from the printed backup manifest. From
the repository, `make rhvoice-bundle` builds the bundle and
`make rhvoice-install-test` runs the installer contract test against a scratch
home (both optional, outside `make gate`).

### Piper (optional)

Piper is an optional out-of-core engine. The 2.8 catalog pipeline builds a
signed schema-2 bundle with private sherpa-onnx/ONNX Runtime libraries under
`$ORIGIN/lib`; the schema-2 catalog is published on the `plugin-catalog`
release (v2.8.0, 2026-12-24; the 2.8-line refresh adds `arm64` engine bundles,
while model artifacts are arch-neutral and use the `universal`
variant for the three models added in that refresh); the frozen schema-1
catalog serves shipped 2.7.x
clients and is not read by this CLI.
Catalog install provisions curated piper VITS models as catalog assets:
five models are listed (`ru_RU-irina-medium`, `en_US-amy-low`, and the
2.8-line additions `en_US-lessac-medium`, `ru_RU-dmitri-medium` and
`de_DE-thorsten-medium`, the latter three marked not recommended so defaults
stay unchanged). Without an explicit selection the recommended compatible model
(`ru_RU-irina-medium`) is installed by default (TTY confirms `[Y/n]`, non-TTY
installs automatically), or select with `--recommended`, `--asset ID`,
`--all-assets`, `--asset-kind model`, `--language LANG`, `--voice NAME` or
`--no-assets`. Asset downloads require a verified catalog signature
(`--allow-unsigned` rejects them). Managed models are recorded in
`${XDG_STATE_HOME:-~/.local/state}/voicego/assets/piper.json`; use
`voicego plugin asset list piper`, `voicego plugin asset install piper ...`,
`voicego plugin asset update piper`, `voicego plugin asset remove piper` and
`voicego plugin asset verify piper` to manage them. `plugin update` replaces
the engine bundle only and leaves assets unchanged unless `--refresh-assets`;
asset updates never reapply seeds or edit runtime config. `plugin remove
piper --purge` removes managed assets (default leaves them), and `plugin info
piper` shows asset state. You can still supply your own VITS models under
`models_path`.

The distributed `piper.example.toml` sets `models_path = ""` (the default
per-user models root; the catalog binding does not replace a present model
path, so a fresh install keeps this value and reports `key_present`) and
leaves `default_voice`/`default_language` commented
out so the catalog model asset seeds them from the installed model when those
keys are absent, blank or placeholders (`initial_default` defaults to true;
pass `--install-option
initial_default=false` to skip). A fresh plugin+asset install seeds the
generated `piper.toml` with the installed model's voice/language; a genuine
existing value is never overwritten. For a from-source bundle, neither the
builder nor `install-linux.sh` downloads models (the piper installer now
expects the schema-2 `plugin.json`):

```bash
# 1. Build a bundle containing the plugin and its sherpa-onnx/ONNX Runtime
#    shared libraries (Go, C compiler, readelf, ldd; sherpa-onnx Go module in
#    the module cache or --sherpa-lib-dir; patchelf recommended):
python3 cmd/voicego-engine-piper/build_bundle.py \
  --out build/piper-bundle --force

# 2. Prepare VITS models (one subdirectory per voice), for example:
mkdir -p ~/.local/share/voicego/models
cd ~/.local/share/voicego/models
wget https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-piper-en_US-amy-low.tar.bz2
wget https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-piper-ru_RU-denis-medium.tar.bz2
tar -xjf vits-piper-en_US-amy-low.tar.bz2
tar -xjf vits-piper-ru_RU-denis-medium.tar.bz2

# 3. Install for the current user (no root, XDG paths only):
bash cmd/voicego-engine-piper/install-linux.sh \
  --bundle build/piper-bundle --models-dir ~/.local/share/voicego/models
#    Source mode builds and installs in one step:
#    bash cmd/voicego-engine-piper/install-linux.sh --voicego-repo /www/voicego
#    Add --dry-run to preview the plan without writing or validating.
```

Each model bundle contains `<voice>.onnx`, optional `<voice>.onnx.json`,
`tokens.txt` and `espeak-ng-data/`; the voice name is the `.onnx` stem.
`--models-dir` defaults to
`${XDG_DATA_HOME:-~/.local/share}/voicego/models` (and may also point at a
single VITS bundle directory). The installer requires at least one usable
bundle and prints download commands if the directory is missing or empty; it
also requires Python 3.11+ and checks the bundled libraries with `ldd`.

The installer stages the plugin at
`${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/piper/voicego-engine-piper`,
its `sherpa-onnx`/`onnxruntime` (and bundled runtime) `.so` files under the
engine's private `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/piper/lib/`,
and creates the relative activation symlink `.../plugins/voicego-engine-piper
-> piper/voicego-engine-piper`. Schema-2 installers never write a shared
`plugins/lib/`, so classic espeak, RHVoice and piper can coexist without
overwriting each other's bundled libraries. Licenses go to `.../voicego/piper`;
it generates
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/piper.toml` (`models_path`,
`default_voice`, `default_language`; default voice `en_US-amy-low` when
present, otherwise the first available), and appends an `enabled = true`,
`load = "eager"`, `validate = "strict"` stanza to your user `voicego.toml`.
Existing engine configs and stanzas are left untouched; changes are backed up
under `${XDG_STATE_HOME:-~/.local/state}/voicego/backups/piper-<UTC>-<pid>`
and rolled back on failure. It validates with `voicegod -lint` and
`voicego-plugin check`, and never starts, stops or reloads services or plays
audio — restart your voicego user service yourself. There is no uninstall
command; roll back manually from the printed backup manifest. From the
repository, `make piper-bundle` builds the bundle and
`make piper-install-test` runs the installer contract test against a scratch
home (both optional, outside `make gate`). The installer contract targets are
`make espeak-install-test`, `make rhvoice-install-test`,
`make piper-install-test`; together with
`make plugin-coexistence-test` they work only in scratch HOME/XDG trees and are
outside `make gate`. Newfon and the other external engines have no local
source installer.

Piper latency is higher than espeak-ng (~68 ms steady at 4 threads, ~1 s cold
load per voice); it is a quality option, not the latency default.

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

`newfon` is an optional out-of-tree Russian (`ru`) engine and now follows the
external engine release protocol. Plugin 0.6.0 links the pinned
`Ravino/voicego-engine-newfon` v0.1.0 staticlib `libnewfon_tts.a` (C ABI v1);
the bundle carries upstream license notices under `licenses/`, links no system
TTS library and bundles no shared library or data. Core release tarballs, `.deb`
and Arch packages do not include Newfon binaries, `rulex.db` or its locale.
The signed schema-2 catalog publishes Linux `amd64` and `arm64` artifacts
(`voicego plugin install newfon` with the embedded trust key); update an
existing 0.5.x install with `voicego plugin update newfon --yes`. The four
voices and configuration schema are unchanged.

The optional `newfon-rulex-data` 0.5.0 catalog asset (not installed by default;
select with `voicego plugin asset install newfon newfon-rulex-data` or
`voicego plugin install newfon --asset newfon-rulex-data --yes`) installs
`rulex.db` and the `ru_RU.KOI8-R` locale at
`$XDG_DATA_HOME/voicego/engines/newfon/data/rulex/` and seeds `data_path` with
that engine data root when the key is absent, blank or a placeholder. Set
`use_rulex = true` in `engines/newfon.toml` to use it; the example template
leaves `data_path` and `rulex_dictionary` omitted and defaults
`use_rulex = false`, so a plain engine-only install stays speech-enabled
without Rulex.

The Newfon core is fixed at 10 kHz; `sample_rate` emits PCM at 8000–96000 Hz
(default 10000) through the C ABI. A sink at another rate may resample again.
The default `go build` of the plugin is a synthetic stub ("not for production
speech"); native builds use `-tags newfon_real` and are produced with
`make newfon-engine-input` plus `make newfon-bundle`/`newfon-bundle-arm64`
(or `build_native.sh`/`build_bundle.py`), which take a normalized input staged
by `scripts/resolve_plugin_inputs.py engine --engine newfon`. There is no
local source installer. Rulex lookup is disabled by default
(`use_rulex = false`); enabling it requires `data_path` or
`rulex_dictionary`, and the engine degrades with a warning at runtime if the
database or the `ru_RU.KOI8-R` locale is unavailable. Build flags, bundle
layout and troubleshooting are documented in
[`cmd/voicego-engine-newfon/README.md`](../cmd/voicego-engine-newfon/README.md);
the original design record is ADR-0015
([`docs/adr/0015-newfon-optional-engine.md`](adr/0015-newfon-optional-engine.md)).

---

## 6. Audio output (native PipeWire, ALSA, PipeWire desktops, JACK2)

VoiceGo ships in-process sinks `pipewire`, `alsa`, `jack2` and `null`. The
sink is chosen by `[defaults].output_module` or a per-engine
`[[engines.engine]].output_module` override (precedence: internal request pin
> engine override > defaults). `"auto"` tries loaded sinks in the fixed order
`pipewire -> alsa -> jack2 -> null` and falls back on open failures, sticking
to the working sink until a SIGHUP reload re-probes loaded candidates (the new
selection applies to the next request; output endpoint files remain
restart-required) or restart; explicit sink names never fall back. SSIP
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

  The simplest check without libspeechd is `voicego say 'hello voicego'`,
  which talks to the same daemon socket directly and waits for completion.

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
- The shipped units set `Environment=GOMEMLIMIT=36MiB` (Go soft heap limit,
  inherited per process by engine plugins; does not bound native/ONNX Runtime
  memory). Override or set `GOMEMLIMIT=off` in a drop-in and restart if you
  run a large-heap Go engine.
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

Every release ships two variants built by `scripts/build_release.sh` with
`-trimpath -ldflags "-s -w"`:

- **Default (recommended):** executables are **not** UPX-packed. Local builds
  default to `UPX=0` (and `RELEASE_UPX ?= 0` in the Makefile). `make release`
  rejects invalid or conflicting explicit `RELEASE_VARIANT`/`RELEASE_UPX`
  values (e.g. `RELEASE_VARIANT=default RELEASE_UPX=1`) at Makefile parse time,
  even under `make -n`. `voicego` CLI
  startup stays near ~0.013 s CPU, which matters for shell completion and
  `voicego say` latency; the daemon and engine processes also start without
  decompression.
- **UPX variant (`-upx` / `voicego-upx`):** every staged executable
  (`voicegod`, `voicego`, `voicego-plugin` and the core
  `voicego-engine-espeak-ng` plugin) is packed with `upx --best --lzma`,
  shrinking these Go binaries to ~29% of their size. Build it locally with
  `UPX=1 scripts/build_release.sh` (or `VARIANT=upx UPX=1`); `VARIANT` and
  `UPX` must agree (`default`/`0` or `upx`/`1`). Core release artifacts contain
  no bundled shared libraries; the optional piper plugin's `.so` files are
  installed separately by its installer and are **never** UPX-packed.

Both variants share one `voicego-<artifact_version>-src.tar.gz` source
snapshot, one CycloneDX SBOM, one combined `SHA256SUMS` and per-asset
`.sha256` sidecars. `build-info.txt` records `variant=default|upx` (and
`upx=0|1`). Installed paths are identical, so `install.sh` works with either
tarball.

- **Verification:** on the UPX variant `upx -t <binary>` must pass for
  `voicegod`, `voicego`, `voicego-plugin` and every built engine; on the
  default variant `upx -t` must fail because the binaries are unpacked. Release
  verification (`scripts/release_check.sh`) checks both directions and treats
  a missing `upx` as an error; `UPX_CHECK=0` is an explicit local offline
  escape only and is never used in CI. Identify the installed variant from the
  filename or `/usr/share/voicego/build-info.txt` (binary `version` output is
  identical).
- **Startup trade-off:** UPX decompression happens at every spawn. Core engine
  processes are spawned by the supervisor (eager engines at boot), so packed
  binaries trade disk size for slower startup and extra RAM at exec time; each
  `voicego` CLI invocation costs ~0.57 s CPU packed versus ~0.013 s unpacked.
  For desktop/accessibility installs choose the default variant; choose the
  UPX variant only for size- or bandwidth-constrained images. The unit's
  `TimeoutStartSec=120s` covers normal eager startup. You can also unpack a
  packed binary with `upx -d -o <out> <binary>` and install the unpacked file.
- **Switching variants:** `.deb`, `.rpm` and Arch packages use different
  package names with mutual relationships (`voicego` vs `voicego-upx`), so
  switching requires removing the installed variant first and installing the
  other. Back up `/etc/voicego` first: dpkg may keep edited conffiles as
  `.dpkg-old` (or restore them from the package), rpm writes `.rpmnew` on
  upgrade and keeps edited configs as `.rpmsave` on removal, and pacman keeps
  them as `.pacsave` on removal. Tarball installs overwrite the same paths in
  place with no package conflict.
- Never UPX-pack the `.so` libraries or system libraries: unpacked `.so`
  files are required by the dynamic loader. Compress only executables.
- `ldd` does not work on UPX-packed executables (UPX strips the outer ELF
  dynamic section). The release verification script unpacks a scratch copy
  for the linkage invariant; `verify_ldd.sh` and `release_check.sh` handle both
  variants.
- **UPX version:** release CI uses pinned UPX 4.2.4 (downloaded from the
  official release and verified by SHA-256), the same version used for local
  builds and the tested artifacts; pinned UPX is installed only for the UPX
  build leg and the verification step. The default build leg neither installs
  nor invokes UPX, and the strict unpacked check (`upx -t` must fail) runs
  during verification in `scripts/release_check.sh`; Arch and RPM packaging
  smoke install the distro `upx` inside their containers. Distro `upx-ucl` 3.96 (e.g. Ubuntu 22.04)
  may also work — packing with 3.96 was verified on amd64 to produce working
  binaries of the same ~29% size (`upx --best --lzma`, `upx -t`, and running
  `voicegod -version` all succeed, and 4.2.4 can unpack them) — but 3.96 is
  not the release build tool. Other packer versions may vary. UPX 4.2.4
  arm64 (`upx-4.2.4-arm64_linux.tar.xz`, SHA-256 pinned in the workflow)
  packs and passes `upx -t` on Go linux/arm64 binaries (verified locally
  under `qemu-aarch64` on both a pure-Go CLI and a CGO-linked binary); the
  arm64 release legs confirm it natively in CI.
- **AUR:** `voicego-bin` tracks the default (unpacked) tarball; there is no
  separate UPX AUR package.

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
| First piper speech is slow or fails | Expected cold load (~1 s+); ensure VITS models are under the configured `models_path` (installer default `~/.local/share/voicego/models`) and restart; check `journalctl` for `piper: ...` init errors |
| Optional classic espeak engine is excluded | Ensure `espeak-data` is installed (catalog `espeak-data` asset, or the Debian/Ubuntu `espeak-data` / Arch/Fedora `espeak` package) or `--data-path`/`voice_data_path` points at its parent; plugin 1.1.0 has no bundled shared runtime library (legacy pre-1.1.0 bundles supply `libespeak.so.1` privately under `plugins/espeak/lib/`). Check `voicego plugin list --installed`, the managed drop-in `$XDG_CONFIG_HOME/voicego/engines.d/espeak.toml`, seeded `engines/espeak.toml`, and `journalctl` for missing data errors; re-run `voicego plugin install` (or the frozen legacy installer for older bundles) |
| Optional RHVoice engine is excluded | Ensure at least one RHVoice voice package (`rhvoice-*`) or catalog language/voice asset is installed, and voice data exists under `/usr/share/RHVoice` or `--data-path`; the schema-2 bundle supplies `libRHVoice.so.5` privately under `plugins/rhvoice/lib/` (no `librhvoice5` package needed). Check `journalctl` for missing-library or available-voices errors |
| `default_voice ... not in catalogue` or `not installed` for RHVoice | Voice names are case-sensitive (`Alan`, `Bdl`, `Clb`, `Slt`, `Irina`, `Evgeniy-Rus`, ...). The error lists available voices; with only English voices installed use e.g. `default_voice = "Alan"` and `default_language = "en"`, or re-run the installer with `--default-voice` |
| Config edited but no effect | There is no filesystem watcher. Run `voicego ctl diff` and `voicego ctl reload` (verified `SIGHUP`), or `systemctl --user restart voicegod.service` if the change is restart-required (server/transports/SSIP limits/mTLS structure/output endpoint set; `last_reload` reports `restart_required`/`restart_required_files` and the active snapshot keeps the old values until restart) or the reload was rejected (`voicego ctl status --json` / `runtime.json` `last_reload`). A reload whose only changes are restart-required is accepted; a live change depending on an unapplied restart-required change is rejected. |
| `voicego ctl reload` says daemon not running or config mismatch | Check `voicego ctl status --json`: stale/absent `runtime.json`, or the daemon uses a different root config path. Restart the service on the intended config or pass the matching `--config`; `ctl` never signals a mismatched daemon. |
| Plugin installed but not active in the daemon | Check `voicego plugin info <name>` and the managed drop-in `$XDG_CONFIG_HOME/voicego/engines.d/<name>.toml`; a root `[[engines.engine]]` stanza shadows the drop-in. If the daemon is absent, stale, uses another config, or `--no-reload` was used, run `voicego ctl reload` (or restart). |
