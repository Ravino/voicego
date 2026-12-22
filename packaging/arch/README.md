# Arch Linux packaging

`packaging/arch/` builds the official Arch Linux **binary** package for
VoiceGo from the same release stage as the `.deb` and tarball. No sources are
compiled on Arch: the canonical CGO build (Ubuntu 22.04 / glibc 2.35) is
packaged into `voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst` inside a pinned
`archlinux:base-devel` container and smoke-tested there. A separate AUR
template (`aur/voicego-bin/PKGBUILD`) is provided for the community AUR
package; CI does not publish it.

| Path | Purpose |
|---|---|
| `PKGBUILD.in` | PKGBUILD template (`@PKGVER@`, `@PKGREL@`, `@ARCH@`, `@BACKUP@`) |
| `voicego.install` | pacman maintainer script: prints user-unit enable instructions only; never starts/enables anything and never calls `systemctl` |
| `build_arch_pkg.sh` | Container entrypoint: validates the release payload, generates PKGBUILD, runs `makepkg` as a non-root builder, checks metadata/file list, merges checksums, and runs the install/smoke test |
| `aur/voicego-bin/` | AUR `voicego-bin` template (`PKGBUILD` + `.install`), not auto-published |

## Package design

- **Package name:** `voicego` (the Arch package; `voicego-bin` is the AUR
  variant with `provides=('voicego')`, `conflicts=('voicego')`).
  Release artifact names stay unchanged (`voicego-<version>-linux-amd64.tar.gz`,
  `voicego_<version>_amd64.deb`, `voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst`).
- **Version mapping:** leading `voicego-`/`v` is stripped; hyphens become dots
  because Arch `pkgver` cannot contain hyphens (`2.0.5-local.1` →
  `2.0.5.local.1`). Leading digit, alphanumerics plus `. _ +` only; unsupported
  characters fail the build with a clear error. `pkgrel` defaults to `1`.
- **Architecture:** `amd64` maps to `x86_64` (`aarch64` supported by the
  scripts if a matching stage is built; CI publishes x86_64).
- **Payload (same FHS layout as `.deb`/tarball):**
  - `/usr/bin/voicegod`, `/usr/bin/voicego` (control/plugin CLI) (+ `/usr/bin/voicego-plugin` when staged by the release build)
  - `/usr/libexec/voicego/voicego-engine-espeak-ng` (core engine; optional
    classic espeak/RHVoice/piper per-user plugins are installed separately)
  - `/usr/share/voicego/engines/espeak-ng/plugin.json` (core engine metadata)
  - `/etc/voicego/{voicego.toml,engines/*.toml,outputs/*.toml}` (including
    `outputs/pipewire.toml`; the packaged root config uses
    `output_module = "auto"` with pipewire → alsa fallback)
  - `/usr/lib/systemd/user/voicegod.{service,socket}`
  - `/usr/share/doc/voicego/` (`INSTALL.md`, `LICENSE`, `copyright`,
    `PLUGIN_*.md`, `ENGINE_CONTRACT.md`, `SPEC_V2.md`, `examples/` incl.
    `engines.d/espeak.toml`, `orca/`)
  - `/usr/share/voicego/` (`examples/systemd/`, `build-info.txt`)
  - `/usr/share/licenses/voicego/` (Arch-specific copy of `LICENSE` and
    `copyright`; see the `NoExtract` note below)
  - Top-level tarball files (`install.sh`, `INSTALL.md`, `LICENSE`) are not
    packaged.
- **Backup:** every file under `/etc/voicego` is generated deterministically
  into `backup=()`; pacman preserves user edits and writes `.pacnew` files on
  upgrades.
- **makepkg options:** `options=('!strip' '!debug')` — the release binaries
  are UPX-packed and must not be stripped; `source=()` / `sha256sums=()`
  because the payload is staged locally. `SOURCE_DATE_EPOCH` is passed from the
  workflow (commit time) / defaults to the payload mtime, and `PACKAGER` is
  fixed, so package metadata is reproducible-ish (`PKGEXT=.pkg.tar.zst`).
- **Dependencies:** `glibc`, `alsa-lib`, `libsamplerate`,
  `libjack.so=0-64` (satisfied by `jack2` or `pipewire-jack`), `libgcc`,
  `libstdc++`. `libpipewire` is **not** a hard dependency: the native PipeWire
  sink dlopens `libpipewire-0.3.so.0` at runtime and falls back to ALSA when
  absent. `optdepends` cover `libpipewire`, `pipewire`, `wireplumber`,
  `pipewire-alsa`, `pipewire-jack`, `espeak-ng`, `speech-dispatcher` and
  `orca`; optional classic espeak/RHVoice/piper engines are per-user plugins
  installed separately. All dependency/provide names were verified against the
  Arch package database (2026-12-20/21).

## Arch-specific packaging note: `/usr/share/doc` and `NoExtract`

Arch's stock `/etc/pacman.conf` contains `NoExtract = usr/share/doc/*`, so
pacman skips extracting files under `/usr/share/doc/` from **any** package at
install time. The package still owns the normal FHS paths
(`pacman -Ql voicego` lists them) and `build_arch_pkg.sh` smoke-tests with a
temporary pacman config that removes that `NoExtract` line so the docs are
extracted and verified. License texts are additionally installed under
`/usr/share/licenses/voicego/`, which is not excluded, so they are always
available to users. If you want the packaged docs extracted on Arch, comment
out the `NoExtract = ... usr/share/doc/*` line in `/etc/pacman.conf` and
reinstall the package.

## Build and smoke test locally (container)

Docker/Podman is used only to run the isolated Arch container; it never
touches the host's audio stack, systemd user session or production VoiceGo:

```bash
# From the repository root, with a release tarball in build/release/:
ver=2.0.5                 # artifact version (no leading v)
mkdir -p build/arch-out build/arch-work
docker run --rm --network=host \
  -v "$PWD/build/release:/release:ro" \
  -v "$PWD/build/arch-out:/out" \
  -v "$PWD/build/arch-work:/work" \
  -v "$PWD/packaging/arch:/arch:ro" \
  archlinux:base-devel@sha256:77c25013573c376b92eb96021aa0e2920d7430c0cb81c44dcfe98838d4b05b4a \
  bash /arch/build_arch_pkg.sh \
    --tarball "/release/voicego-${ver}-linux-amd64.tar.gz" \
    --version "${ver}" --arch x86_64 --out /out --work /work \
    --checksum-base /release/SHA256SUMS
```

For a local dry-run with incomplete engines (for example only espeak-ng
staged), add `--allow-missing-engines`; release CI omits it. The script
refuses to run the destructive `pacman -U` smoke outside a container unless
`VOICEGO_ARCH_ALLOW_HOST_SMOKE=1` is set. `--skip-smoke` builds the package
only (usable on an Arch host with `base-devel`).

What the smoke test does inside the container:

1. `pacman -Sy` and installs runtime/test packages: `alsa-lib`, `libsamplerate`,
   `jack2`, `espeak-ng`, `libpipewire`, `openbsd-netcat` and `upx`.
2. `pacman -U --noconfirm` of the built package plus `pacman -Q voicego`.
3. Asserts layout (binaries, core engine, configs, units, docs/examples,
   licenses), `voicegod -version` against `build-info.txt`, linkage via
   `ldd` on UPX-decompressed copies (no TTS libs in `voicegod`, no hard
   `libpipewire` dependency, core espeak-ng plugin links `libespeak-ng` and no
   classic `libespeak`), and `voicegod -lint -config /etc/voicego/voicego.toml`.
4. Starts an isolated `voicegod` daemon with a private socket and a generated
   `null` output config, waits for `"voicegod: ready"`, probes SSIP
   `HELLO`/`X-CAPABILITIES` over `nc -U`, and terminates only its own process
   group.

The script writes `voicego-<pkgver>-<pkgrel>-<arch>.pkg.tar.zst`,
`<package>.pkg.tar.zst.sha256`, and a merged `SHA256SUMS` into `--out`.

## Release workflow integration

`.github/workflows/release.yml` adds an `arch-package` job (`needs: release`,
runs on `ubuntu-latest`):

- downloads the `voicego-release-<artifact_version>` workflow artifact (tar/deb/
  checksums/SBOM/src snapshot);
- runs `build_arch_pkg.sh` in the pinned `archlinux:base-devel` digest above
  with the release tarball; the package is built from the same release stage;
- uploads workflow artifact `voicego-arch-<version>` (`.pkg.tar.zst`,
  `.sha256`, merged `SHA256SUMS`);
- when `needs.release.outputs.publish == 'true'`, uploads the package,
  sidecar checksum and merged `SHA256SUMS` to the GitHub Release
  (`gh release upload --clobber`) and appends the package bullet to the
  release notes.

The release job builds on Ubuntu 22.04 with libpipewire-0.3-dev headers so the
`pipewire_real` sink compiles in the same stage. The `release` job also emits
the deterministic source snapshot `voicego-<artifact_version>-src.tar.gz`
(from a clean `git archive HEAD`); offline builds against it need a warm Go
module cache because the snapshot does not vendor modules.

## Updating the AUR `voicego-bin` template

`aur/voicego-bin/` is a template, not published automatically:

1. Set `_artifactver` to the release artifact version (no leading `v`, used
   verbatim in the release tag/tarball name) and `pkgver` to the same version
   with hyphens normalized to dots (`2.0.5-rc1` → `2.0.5.rc1`).
2. Put the release tarball's SHA-256 (from the release `SHA256SUMS`) into
   `sha256sums=()`, replacing `'SKIP'`.
3. Keep `depends`, `optdepends` and `backup` in sync with `PKGBUILD.in` /
   `voicego.install`; the source tree packaged by `build_packages.sh` now
   includes `PLUGIN_*.md` docs and `examples/`.
4. Validate with `namcap PKGBUILD` and `makepkg -si` on an Arch system.

## Docs handoff (`docs/INSTALL.md`, owned by tech-writer)

Suggested Arch subsection for `docs/INSTALL.md` §2 (adapt heading/numbering):

> ### Arch Linux (`voicego` package / AUR `voicego-bin`)
>
> The release attaches `voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst`
> (`pkgver` has hyphens replaced by dots, e.g. `2.0.5-local.1` →
> `2.0.5.local.1`). Install it with:
>
> ```bash
> sha256sum -c SHA256SUMS --ignore-missing
> sudo pacman -U voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst
> ```
>
> Hard dependencies are `glibc`, `alsa-lib`, `libsamplerate`,
> `libjack.so=0-64` (`jack2` or `pipewire-jack`), `libgcc` and `libstdc++`.
> Optional packages (`pacman -Qi voicego` / `optdepends`) provide engine and
> output runtimes: `libpipewire` + `pipewire` + `wireplumber` (native PipeWire
> sink; dlopened at runtime, not required), `pipewire-alsa`, `espeak-ng`
> (default engine), `speech-dispatcher` and `orca`. Optional classic
> espeak/RHVoice/piper engines are installed separately as per-user plugins.
>
> The package uses the same FHS layout as the `.deb`
> (`/usr/bin/voicegod`, `/usr/bin/voicego` control/plugin CLI,
> `/usr/libexec/voicego/`, `/usr/share/voicego/engines/espeak-ng/plugin.json`,
> `/etc/voicego/`, `/usr/lib/systemd/user/voicegod.{service,socket}`) and
> never starts or
> enables the service; enable it as your user with `systemctl --user
> daemon-reload && systemctl --user enable --now voicegod.service`. Files under
> `/etc/voicego` are pacman backup files (`*.pacnew` on upgrades). Arch's
> stock `/etc/pacman.conf` sets `NoExtract = usr/share/doc/*`, so
> `/usr/share/doc/voicego/` is owned by the package but not extracted unless
> you remove that line and reinstall; license texts are always available under
> `/usr/share/licenses/voicego/`. An AUR `voicego-bin` template lives in
> `packaging/arch/aur/voicego-bin/` (not published by CI).

Also update the §1 artifact/layout tables when the package payload changes
(e.g. the `.pkg.tar.zst` artifact row, output configs, `/usr/bin/voicego`,
`/usr/bin/voicego-plugin`, core metadata and `libpipewire` / `pipewire` /
`wireplumber` notes).

## Validation performed locally

- `bash -n` on all scripts/PKGBUILDs and YAML parsing of both workflows.
- Full `build_arch_pkg.sh` run (package build + `pacman -U` smoke, including
  UPX decompression/linkage, `-lint`, isolated null-sink daemon and SSIP
  probe) in `archlinux:base-devel` pinned at digest
  `sha256:77c25013573c376b92eb96021aa0e2920d7430c0cb81c44dcfe98838d4b05b4a`
  on 2026-12-21. That earlier local dry-run used a stage with espeak-ng +
  piper (the host lacks classic espeak dev headers). The current core release
  stage requires only `espeak-ng`; classic espeak, RHVoice and piper are
  optional out-of-core per-user plugins and are not covered by the core stage
  or its linkage checks.
- Package metadata (`pacman -Qip`/`-Qlp`, `.PKGINFO` backup list) and file
  list verified; checksum sidecar and merged `SHA256SUMS` verified.
