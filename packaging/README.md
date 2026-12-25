# Packaging assets (release .deb, RPM, tarball, Arch package and online installer)

This directory builds the user-facing release artifacts from a staged FHS
rootfs. End-user instructions live in [`docs/INSTALL.md`](../docs/INSTALL.md);
Arch-specific details live in [`arch/README.md`](arch/README.md).

| Path | Purpose |
|---|---|
| `build_packages.sh` | Validates a staged rootfs, overlays packaging assets (configs, units, docs, plugin docs/examples, Orca, systemd examples), builds the selected variant (`--variant default` or `--variant upx`): default `voicego_<ver>_<arch>.deb` + `voicego-<ver>-linux-<arch>.tar.gz`, or UPX `voicego-upx_<ver>_<arch>.deb` + `voicego-<ver>-linux-<arch>-upx.tar.gz`, plus `SHA256SUMS` |
| `../scripts/install_release.sh` | One-line online installer published as the release asset `install.sh` (POSIX sh): detects Linux x86_64/amd64 or aarch64/arm64, selects the latest or `--version` default (non-UPX) tarball for that architecture from the release's `SHA256SUMS`, verifies SHA-256, extracts to a temp dir, runs the tarball's `install.sh` forwarding arguments (`--system`, `--prefix`, ...), and cleans up; `VOICEGO_BASE_URL` points tests at a local `file://`/HTTP mirror |
| `install.sh` | Tarball installer: per-user (`--prefix`, default `~/.local`), `--system`, `--uninstall`, `--purge-config`; installs `voicegod`, `voicego` CLI, `voicego-plugin` when present, core metadata, configs/units, docs/examples (including `examples/engines.d/`), rewrites config/unit paths, backs up differing files, never starts/stops services |
| `rootfs/` | Files overlaid into the staged rootfs: package-layout systemd user units (`/usr/lib/systemd/user/voicegod.{service,socket}`) |
| `licenses/` | Reference license texts/notices for the optional out-of-core piper plugin's libraries (sherpa-onnx Apache-2.0, ONNX Runtime MIT). Not staged by the core release build; the optional piper plugin bundle carries its own notices |
| `deb/DEBIAN/control.in` | Debian control template (`@VERSION@`, `@ARCH@`, `@MAINTAINER@`, `@INSTALLED_SIZE@`, plus variant placeholders for package name and `Provides`/`Conflicts`/`Replaces`/`Description`); the default package is `voicego` (`Conflicts: voicego-upx`) and the UPX package is `voicego-upx` (`Provides`/`Replaces`: `voicego`, `Conflicts: voicego`); Recommends include `libpipewire-0.3-0t64 \| libpipewire-0.3-0`, `pipewire`, `wireplumber` (optional; the PipeWire sink is dlopened, not a hard dependency) |
| `deb/DEBIAN/postinst` | Prints enable instructions only; never starts/enables a user unit |
| `arch/` | Arch Linux binary package: `PKGBUILD.in`, `voicego.install`, `build_arch_pkg.sh` (container build + install/smoke test), `aur/voicego-bin/` template, `README.md` |
| `rpm/` | Fedora/RHEL-family RPM package: `voicego.spec.in`, `build_rpm_pkg.sh` (pinned Fedora container build + install/smoke test), `README.md` |
| `../configs/release/` | Packaged configs overlaid as `/etc/voicego` (root `voicego.toml` with `output_module = "auto"`, the core engine config `espeak-ng`, output configs including `pipewire.toml` + `alsa.toml`) |

## Integration contract for the release build

`scripts/build_release.sh` stages the binaries, then calls:

```bash
packaging/build_packages.sh --stage <stage-dir> --version <ver> --arch <amd64|arm64> \
  [--variant default|upx] [--out <dir>]
```

`--variant` defaults to `default` and is cross-checked against `build-info.txt`
(`variant=` and `upx=` must agree with the requested variant). Positional form
is also accepted:
`packaging/build_packages.sh <stage-dir> <ver> <arch> [<out-dir>]`.

Required in `<stage-dir>` **before** the call:

- `usr/bin/voicegod` (executable; built with `alsa_real,jack_real,pipewire_real`)
- `usr/bin/voicego` (pure-Go control/plugin CLI, `CGO_ENABLED=0`; built and
  staged by `scripts/build_release.sh`; optional here only for hand-made local
  stages — `build_packages.sh` normalizes its mode to 0755 and warns when
  absent; `release_check.sh` and the Arch job fail if missing)
- `usr/bin/voicego-plugin` (built and staged by `scripts/build_release.sh`;
  optional here only for hand-made local stages — `build_packages.sh`
  normalizes its mode to 0755 and warns when absent; `release_check.sh` and
  the Arch job's `--require-plugin` fail if it is missing)
- `usr/share/voicego/engines/espeak-ng/plugin.json` (core engine metadata,
  staged from `packaging/metadata/espeak-ng/plugin.json`; required)
- `usr/libexec/voicego/voicego-engine-espeak-ng`
  (executable; built with `espeak_ng_real`, the **core engine** — strict
  by default; `--allow-missing-engines` exists for local tests only).
  Classic espeak, RHVoice and piper are optional out-of-core per-user plugins
  built separately, not part of the core release stage.

The RPM packages are **not** built by `build_packages.sh`: the release
workflow's `rpm-package` job takes the already-verified tarball (and its
`.sha256` sidecar) and runs `packaging/rpm/build_rpm_pkg.sh` in a pinned
multi-arch `fedora:44` container for each architecture and variant (amd64 on
`ubuntu-latest` → `x86_64`, arm64 on `ubuntu-22.04-arm` → `aarch64`),
uploading `voicego-rpm-<ver>-<arch>-<variant>`
(`voicego-<ver>-1.{x86_64,aarch64}.rpm` /
`voicego-upx-<ver>-1.{x86_64,aarch64}.rpm` + `.sha256`).
`build_rpm_pkg.sh` uses the same script interface as the Arch builder
(`--stage|--tarball`, `--version`, `--arch`, `--variant`, `--out`, `--work`,
`--checksum-base`, `--allow-missing-engines`, `--require-plugin`,
`--skip-smoke`); RPM `Version` replaces hyphens with dots, `Release` defaults
to `1`, configs under `/etc/voicego` are `%config(noreplace)`, shared parent
directories are not owned, and `debug_package`/strip/post-install processing
are disabled so payload bytes and modes are preserved verbatim. The publish
job stages `scripts/install_release.sh` as the release asset `install.sh`
(alongside its `.sha256` sidecar and `SHA256SUMS` entry).

The core release builds `amd64` and `arm64` tarballs/debs/rpms natively on
`ubuntu-22.04` and `ubuntu-22.04-arm` (same glibc 2.35 floor); the Arch Linux
`.pkg.tar.zst` is built for `x86_64` only because the official
`archlinux:base-devel` image has no arm64 manifest (and Arch Linux ARM's
`jack2` does not provide `libjack.so=0-64`). `scripts/build_release.sh` and
`build_arch_pkg.sh`/`build_rpm_pkg.sh` already accept `ARCH=arm64` /
`--arch aarch64` for local builds.

`scripts/build_release.sh` builds the stage (voicegod with
`alsa_real,jack_real,pipewire_real`, the pure-Go `voicego` control/plugin CLI,
the core real engine `espeak-ng` with metadata, and the pure-Go
`voicego-plugin` developer CLI), stages developer docs/examples (including
`examples/engines.d/espeak.toml`) and the
`voicego-<artifact-version>-src.tar.gz` source snapshot, verifies
linkage (including no hard `libpipewire` DT_NEEDED), optionally UPX-packs the
executables (default is **unpacked**: `UPX=0`/`VARIANT=default`; `UPX=1` or
`VARIANT=upx` packs them with `upx --best --lzma`, tested with UPX 4.2.4, and
release CI installs pinned UPX 4.2.4 verified by SHA-256 only for the UPX
build leg and verification — the default build leg does not invoke UPX, the
strict unpacked check runs in `scripts/release_check.sh`, and Arch smoke uses
the distro `upx` in its container; distro `upx-ucl`
3.96 may also work but is not the release build tool), writes
`variant=default|upx` to `build-info.txt`, and then calls
`packaging/build_packages.sh --variant ...`. Release builds require a clean git working
tree and create the deterministic snapshot from `git archive HEAD`; a dirty
local dry-run (`ALLOW_MISSING_ENGINES=1` or `ALLOW_DIRTY_SOURCE=1`) snapshots
the working tree, records `source_snapshot_dirty=1` in `build-info.txt`, and
cannot be verified as a release artifact. The source snapshot contains no
vendored Go modules: offline builds (`GOPROXY=off`) against it, including
`examples/external-engine`, require a warm Go module cache (`go mod download`
while online). The packaging script never packs/unpacks
binaries; it preserves them and normalizes modes (0755 executables, 0644
libs/configs/docs) before creating the `.deb` and tarball. The packaged
`configs/release/voicego.toml` includes `outputs/pipewire.toml` +
`outputs/alsa.toml` with `[defaults].output_module = "auto"` (probe order
pipewire → alsa → jack2 → null among loaded sinks; existing user configs are
preserved as deb conffiles / pacman `.pacnew`).

`build_packages.sh` then overlays, into the stage/output:
`configs/release` → `etc/voicego`, `packaging/rootfs` → stage root,
`docs/INSTALL.md` + `LICENSE` + `docs/{PLUGIN_CONTRACT,PLUGIN_DEV,PLUGIN_SDK,ENGINE_CONTRACT,SPEC_V2}.md`
+ `contrib/orca` → `usr/share/doc/voicego/`, `examples/*` (including `examples/engines.d/espeak.toml`) →
`usr/share/doc/voicego/examples/`,
`contrib/systemd/{voicegod-socket.conf,voicegod-limits.conf,README.md}` →
`usr/share/voicego/examples/systemd/`.

Defaults: version leading `v` is stripped for filenames; Debian Version is
the version plus `-1` when it has no revision hyphen (override with
`--deb-version`). Arch aliases `x86_64→amd64`, `aarch64→arm64`; RPM does the
same and normalizes hyphens in the version to dots (`2.9.0-rc1` →
`2.9.0.rc1`), producing `voicego[-upx]-<ver>-1.<rpmarch>.rpm` (`x86_64` on
amd64, `aarch64` on arm64).
`--variant default` (default) writes the historical names and
`Package: voicego`; `--variant upx` writes `voicego-upx_<debver>_<arch>.deb`,
`voicego-<ver>-linux-<arch>-upx.tar.gz` (top dir with `-upx`) and
`Package: voicego-upx` with the variant `Description`. Default output dir is
`build/release`; `SHA256SUMS` is merged across arches and variants (all
entries in one file with per-asset `.sha256` sidecars), and any existing
`<artifact>.sha256` sidecar is refreshed after a rebuild.
`/etc/voicego/*` is written to `DEBIAN/conffiles` automatically so dpkg keeps
user edits across upgrades.

## Local verification (no root, no live paths)

```bash
stage=build/tmp/stage; mkdir -p "$stage/usr/bin" "$stage/usr/libexec/voicego" \
  "$stage/usr/share/voicego/engines/espeak-ng"
install -m0755 build/prod/voicegod "$stage/usr/bin/"
CGO_ENABLED=0 go build -o "$stage/usr/bin/voicego" ./cmd/voicego
install -m0755 build/prod/voicego-engine-espeak-ng \
  "$stage/usr/libexec/voicego/"
install -m0644 packaging/metadata/espeak-ng/plugin.json \
  "$stage/usr/share/voicego/engines/espeak-ng/plugin.json"
packaging/build_packages.sh --stage "$stage" --version 2.0.0-test --arch amd64 \
  --out build/tmp/pkg-out --allow-missing-engines

dpkg-deb -I build/tmp/pkg-out/voicego_2.0.0-test_amd64.deb
dpkg-deb -c build/tmp/pkg-out/voicego_2.0.0-test_amd64.deb
tar -xzf build/tmp/pkg-out/voicego-2.0.0-test-linux-amd64.tar.gz -C build/tmp/x
TMPDIR=$PWD/build/tmp build/tmp/x/voicego-2.0.0-test-linux-amd64/install.sh \
  --prefix $PWD/build/tmp/inst/prefix \
  --config-dir $PWD/build/tmp/inst/config \
  --systemd-dir $PWD/build/tmp/inst/systemd
```

RPM build + metadata check in a pinned Fedora container (no host install;
`--skip-smoke` skips dnf install/lint, omit it inside the container for the
full install smoke test):

```bash
docker run --rm --network=host \
  -v "$PWD/build/release:/release:ro" \
  -v "$PWD/build/rpm-out:/out" -v "$PWD/build/rpm-work:/work" \
  -v "$PWD/packaging/rpm:/rpm:ro" \
  fedora:44@sha256:15da97ed9aa94dd3d92c3925eb89520f6c80e07ea7ee24cba848d1f8b6912b3e \
  bash -c 'set -e; dnf install -y --setopt=install_weak_deps=False rpm-build; \
    bash /rpm/build_rpm_pkg.sh --tarball /release/voicego-<ver>-linux-amd64.tar.gz \
      --version <ver> --arch x86_64 --variant default --out /out --work /work --require-plugin'
```

Package unit static check (never starts a unit):

```bash
tmp=$(mktemp -d)
cp packaging/rootfs/usr/lib/systemd/user/voicegod.* "$tmp"/
sed -i 's|^ExecStart=.*|ExecStart=/bin/true -config /etc/voicego/voicego.toml|' "$tmp/voicegod.service"
systemd-analyze verify "$tmp/voicegod.service" "$tmp/voicegod.socket"
rm -rf "$tmp"
```
