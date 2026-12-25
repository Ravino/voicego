# RPM packaging (Fedora / RHEL-family)

This directory builds the default and UPX RPM packages from the verified
release tarball (or a staged rootfs) inside a pinned Fedora container and runs
an install/smoke test. The package payload is identical to the `.deb`
(`/usr/bin/voicegod`, `/usr/bin/voicego`, `/usr/bin/voicego-plugin`,
`/usr/libexec/voicego/voicego-engine-espeak-ng`,
`/usr/share/voicego/engines/espeak-ng/plugin.json`, `/etc/voicego`,
`/usr/lib/systemd/user/voicegod.{service,socket}`, `/usr/share/doc/voicego`,
`/usr/share/voicego`).

| Path | Purpose |
|---|---|
| `voicego.spec.in` | RPM spec template filled by `build_rpm_pkg.sh` (`@PKGNAME@`, `@PKGRELATIONS@`, generated `@RPM_FILES@`, etc.) |
| `build_rpm_pkg.sh` | Builds `voicego[-upx]-<ver>-<rel>.<arch>.rpm`, `.sha256` sidecar and merged `SHA256SUMS`; smoke-tests the package in the same container |
| `../README.md` | Shared packaging contract and asset names |

## Release artifacts

| Variant | File | Name | Relationships |
|---|---|---|---|
| default | `voicego-<ver>-1.<rpmarch>.rpm` | `voicego` | `Conflicts: voicego-upx` |
| upx | `voicego-upx-<ver>-1.<rpmarch>.rpm` | `voicego-upx` | `Provides: voicego = <ver>-1`, `Conflicts: voicego`, `Obsoletes: voicego <= <ver>-1` |

`<ver>` is the artifact version with hyphens normalized to dots (`2.9.0-rc1`
→ `2.9.0.rc1`); RPM `Version` cannot contain a hyphen. `<rpmarch>` is
`x86_64` for `amd64` and `aarch64` for `arm64`; release CI builds both
architectures in the pinned multi-arch `fedora:44` container (amd64 on
`ubuntu-latest`, arm64 on `ubuntu-22.04-arm`).

Metadata mirrors the `.deb`:

- **Summary/description:** same text as the Debian control file, including
  the `(UPX-packed variant)` suffix.
- **Runtime dependencies:** automatic RPM library soname requires
  (`libasound.so.2`, `libjack.so.0`, `libsamplerate.so.0`, `libstdc++.so.6`,
  `libgcc_s.so.1`, `libc.so.6`) plus `Requires: glibc >= 2.34`. Both
  `jack-audio-connection-kit` and `pipewire-jack-audio-connection-kit` provide
  `libjack.so.0`.
- **Weak deps:** `Recommends: espeak-ng, pipewire, wireplumber`;
  `Suggests: pipewire-alsa, speech-dispatcher, orca`. `libpipewire` is
  dlopened at runtime and is not a hard dependency.
- **Configs:** every file under `/etc/voicego` is `%config(noreplace)`, so rpm
  preserves user edits across upgrades (writing `.rpmnew`).
- **Service:** no scriptlets run `systemctl`; the package never starts or
  enables the user unit.
- **Payload preservation:** `debug_package`/`__os_install_post`/build-id
  processing are disabled and `_binary_payload` is fixed to xz, so UPX-packed
  executables are never stripped or altered and the build is reproducible
  given `SOURCE_DATE_EPOCH`.
- **Ownership:** only application-specific directories are owned
  (`/etc/voicego`, `/usr/libexec/voicego`, `/usr/share/voicego`,
  `/usr/share/doc/voicego`); shared parents such as `/etc` and
  `/usr/lib/systemd/user` belong to the base filesystem/systemd packages.

## Release workflow

The `rpm-package` job runs once per variant (`default`, `upx`) after `verify`,
on the verified tarball, inside a pinned container:

```
fedora:44@sha256:15da97ed9aa94dd3d92c3925eb89520f6c80e07ea7ee24cba848d1f8b6912b3e
```

`rpm-build` is installed in-container; the script runs `rpmbuild` as a
non-root `builder` user. The smoke test runs only inside a container (or with
`VOICEGO_RPM_ALLOW_HOST_SMOKE=1`, never on a live host) and checks:

1. `dnf install` of the package with `espeak-ng`, `jack-audio-connection-kit`,
   `alsa-lib`, `libsamplerate` and `upx` (weak deps disabled for the package
   install itself; engine/audio packages installed explicitly). The smoke
   transaction passes `--setopt=tsflags=` because the official Fedora
   container image sets `tsflags=nodocs`, which would otherwise make rpm skip
   every `%doc` file under `/usr/share/doc/voicego/`; the package payload still
   matches the `.deb`/Arch payload (desktop Fedora/RHEL installs extract docs
   normally);
2. installed layout, metadata (`Name`/`Version`/`Release`/`Arch`/`Summary`),
   provides/conflicts/obsoletes, complete `etc/voicego` config list and
   `%config` registration, plus a check that every file in the staged payload
   exists at the same absolute path after install (all docs/examples/configs/
   units/binaries/metadata, not just a fixed list);
3. packing state (`upx -t` fails for default, passes for upx) on all shipped
   executables;
4. `voicegod -version`, `voicego version`/`--help`/`--json version`,
   `voicego-plugin --help`;
5. linkage invariant via `ldd` on scratch-decompressed UPX binaries:
   `voicegod` links only expected audio libs (no TTS, no hard libpipewire);
   `voicego-engine-espeak-ng` links `libespeak-ng`; pure-Go CLIs link no
   audio/TTS libs;
6. `voicegod -lint` with a scratch copy of the packaged config (rewritten
   paths, no sockets or audio devices opened).

The RPM smoke does not start a daemon or run the SSIP probe; the tarball/deb
`release_check.sh` and Arch package smoke cover the isolated null-sink daemon
probe for the same payload.

## Local build (container only; never on the host)

```bash
docker run --rm --network=host \
  -v "$PWD/build/release:/release:ro" \
  -v "$PWD/build/rpm-out:/out" -v "$PWD/build/rpm-work:/work" \
  -v "$PWD/packaging/rpm:/rpm:ro" \
  -e SOURCE_DATE_EPOCH="$(git show -s --format=%ct HEAD)" \
  fedora:44@sha256:15da97ed9aa94dd3d92c3925eb89520f6c80e07ea7ee24cba848d1f8b6912b3e \
  bash -c 'set -euo pipefail; dnf install -y --setopt=install_weak_deps=False rpm-build;
    bash /rpm/build_rpm_pkg.sh --tarball "/release/$(basename "$1")" \
      --version "$2" --variant "${3:-default}" --arch x86_64 \
      --out /out --work /work --require-plugin' \
  bash voicego-2.8.3-linux-amd64.tar.gz 2.8.3 default
```

For a build-only check against a hand-made stage (no dnf install/lint, no
root or network needed when run as a non-root user with `rpmbuild`):

```bash
packaging/rpm/build_rpm_pkg.sh --stage build/tmp/stage --version 2.0.0-test \
  --arch amd64 --out build/tmp/rpm-out --skip-smoke --allow-missing-engines
```

The `--skip-smoke` path still validates the payload, generates the spec,
builds the RPM and checks its metadata, file list and checksum sidecars.
Running the full smoke test requires a Fedora-family container with network
access to install the smoke dependencies; it has been build-verified with a
staged fixture in Fedora 44, and its real-binary smoke path is exercised by
the first release workflow run.
