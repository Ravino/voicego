# Packaging assets (release .deb and tarball)

This directory builds the user-facing release artifacts from a staged FHS
rootfs. End-user instructions live in [`docs/INSTALL.md`](../docs/INSTALL.md).

| Path | Purpose |
|---|---|
| `build_packages.sh` | Validates a staged rootfs, overlays packaging assets, builds `voicego_<ver>_<arch>.deb` + `voicego-<ver>-linux-<arch>.tar.gz` + `SHA256SUMS` |
| `install.sh` | Tarball installer: per-user (`--prefix`, default `~/.local`), `--system`, `--uninstall`, `--purge-config`; rewrites config/unit paths, backs up differing files, never starts/stops services |
| `rootfs/` | Files overlaid into the staged rootfs: package-layout systemd user units (`/usr/lib/systemd/user/voicegod.{service,socket}`) and the piper model placement README |
| `licenses/` | License texts/notices for the bundled piper libraries (sherpa-onnx Apache-2.0, ONNX Runtime MIT), installed to `/usr/share/doc/voicego/third-party/` |
| `deb/DEBIAN/control.in` | Debian control template (`@VERSION@`, `@ARCH@`, `@MAINTAINER@`, `@INSTALLED_SIZE@`) |
| `deb/DEBIAN/postinst` | Prints enable instructions only; never starts/enables a user unit |
| `../configs/release/` | Packaged configs overlaid as `/etc/voicego` (root `voicego.toml`, four engine configs, three output configs) |

## Integration contract for the release build

`scripts/build_release.sh` stages the binaries, then calls:

```bash
packaging/build_packages.sh --stage <stage-dir> --version <ver> --arch <amd64|arm64> [--out <dir>]
```

Positional form is also accepted:
`packaging/build_packages.sh <stage-dir> <ver> <arch> [<out-dir>]`.

Required in `<stage-dir>` **before** the call:

- `usr/bin/voicegod` (executable; built with `alsa_real,jack_real`)
- `usr/libexec/voicego/voicego-engine-{espeak-ng,espeak,rhvoice,piper}`
  (executables; each with its own `*_real` tag, **all four** — strict by
  default; `--allow-missing-engines` exists for local tests only)
- `usr/libexec/voicego/lib/libsherpa-onnx-c-api.so*` and
  `usr/libexec/voicego/lib/libonnxruntime.so*` (copy from the sherpa-onnx
  Go module's `lib/x86_64-unknown-linux-gnu/`; piper's rpath is
  `$ORIGIN/lib` and `$ORIGIN`; strict by default, `--allow-missing-piper-libs`
  for local tests only). Add any other shared libs the binaries need bundled.

`scripts/build_release.sh` builds the stage, verifies linkage, optionally
UPX-packs the executables (`UPX=1` default; tested with UPX 4.2.4, and
release CI downloads pinned UPX 4.2.4 verified by SHA-256; distro `upx-ucl`
3.96 may also work but is not the release build tool), and then calls
`packaging/build_packages.sh`. The packaging script never packs/unpacks
binaries; it preserves them and normalizes modes (0755 executables, 0644
libs/configs/docs) before creating the `.deb` and tarball.

`build_packages.sh` then overlays, into the stage/output:
`configs/release` → `etc/voicego`, `packaging/rootfs` → stage root,
`docs/INSTALL.md` + `LICENSE` + `packaging/licenses` + `contrib/orca` →
`usr/share/doc/voicego/` (`licenses/` lands in `third-party/`),
`contrib/systemd/{voicegod-socket.conf,voicegod-limits.conf,README.md}` →
`usr/share/voicego/examples/systemd/`.

Defaults: version leading `v` is stripped for filenames; Debian Version is
the version plus `-1` when it has no revision hyphen (override with
`--deb-version`). Arch aliases `x86_64→amd64`, `aarch64→arm64`. Default
output dir is `build/release`; `SHA256SUMS` is merged across arches and any
existing `<artifact>.sha256` sidecar is refreshed after a rebuild.
`/etc/voicego/*` is written to `DEBIAN/conffiles` automatically so dpkg keeps
user edits across upgrades.

## Local verification (no root, no live paths)

```bash
stage=build/tmp/stage; mkdir -p "$stage/usr/bin" "$stage/usr/libexec/voicego"
install -m0755 build/prod/voicegod "$stage/usr/bin/"
install -m0755 build/prod/voicego-engine-* "$stage/usr/libexec/voicego/"
packaging/build_packages.sh --stage "$stage" --version 2.0.0-test --arch amd64 \
  --out build/tmp/pkg-out --allow-missing-engines --allow-missing-piper-libs

dpkg-deb -I build/tmp/pkg-out/voicego_2.0.0-test_amd64.deb
dpkg-deb -c build/tmp/pkg-out/voicego_2.0.0-test_amd64.deb
tar -xzf build/tmp/pkg-out/voicego-2.0.0-test-linux-amd64.tar.gz -C build/tmp/x
TMPDIR=$PWD/build/tmp build/tmp/x/voicego-2.0.0-test-linux-amd64/install.sh \
  --prefix $PWD/build/tmp/inst/prefix \
  --config-dir $PWD/build/tmp/inst/config \
  --systemd-dir $PWD/build/tmp/inst/systemd
```

Package unit static check (never starts a unit):

```bash
tmp=$(mktemp -d)
cp packaging/rootfs/usr/lib/systemd/user/voicegod.* "$tmp"/
sed -i 's|^ExecStart=.*|ExecStart=/bin/true -config /etc/voicego/voicego.toml|' "$tmp/voicegod.service"
systemd-analyze verify "$tmp/voicegod.service" "$tmp/voicegod.socket"
rm -rf "$tmp"
```
