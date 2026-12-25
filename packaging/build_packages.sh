#!/bin/bash
# build_packages.sh — build the voicego Debian package and release tarball
# from a staged FHS rootfs.
#
# Input stage layout (built by scripts/build_release.sh):
#   <stage>/usr/bin/voicegod
#   <stage>/usr/bin/voicego                  (control/plugin CLI; staged by build_release.sh)
#   <stage>/usr/bin/voicego-plugin           (optional here; required in release)
#   <stage>/usr/libexec/voicego/voicego-engine-espeak-ng
#     (the core engine; classic espeak, RHVoice and piper are optional
#      out-of-core per-user plugins installed separately and are not part of
#      the core package)
#
# This script overlays the packaging assets before building:
#   configs/release/*            -> <stage>/etc/voicego/
#   packaging/rootfs/*           -> <stage>/
#   packaging/metadata/espeak-ng/plugin.json
#                                -> <stage>/usr/share/voicego/engines/espeak-ng/plugin.json
#   docs/INSTALL.md, LICENSE     -> <stage>/usr/share/doc/voicego/
#   docs/{PLUGIN_CONTRACT,PLUGIN_DEV,PLUGIN_SDK,ENGINE_CONTRACT,SPEC_V2}.md
#                                -> <stage>/usr/share/doc/voicego/
#   examples/*                   -> <stage>/usr/share/doc/voicego/examples/
#   contrib/orca/*               -> <stage>/usr/share/doc/voicego/orca/
#   contrib/systemd drop-ins     -> <stage>/usr/share/voicego/examples/systemd/
# and guarantees staged file modes are sane (0755 binaries, 0644 configs/docs).
#
# Outputs into --out (default <repo>/build/release):
#   default variant:
#     voicego_<deb-version>_<arch>.deb
#     voicego-<version>-linux-<arch>.tar.gz
#   upx variant (--variant upx):
#     voicego-upx_<deb-version>_<arch>.deb
#     voicego-<version>-linux-<arch>-upx.tar.gz
#   SHA256SUMS                      (merged/updated for the built files)
#
# Variant handling: --variant default|upx (default: default) selects the
# package/tarball names and Debian relationships (default Conflicts
# voicego-upx; upx Provides/Conflicts/Replaces voicego). If the stage carries
# usr/share/voicego/build-info.txt with a variant= line it must agree.
#
# Usage:
#   packaging/build_packages.sh --stage DIR --version VER --arch ARCH [options]
#   packaging/build_packages.sh STAGE_DIR VERSION ARCH [OUT_DIR]
#
# Options:
#   --stage DIR              staged rootfs directory (required)
#   --version VER            release version, e.g. 2.0.0 (leading "v" stripped)
#   --arch ARCH              amd64/x86_64 or arm64/aarch64 (required)
#   --variant default|upx    release variant (default: default)
#   --out DIR                output directory (default: <repo>/build/release)
#   --deb-version VER        override Debian Version (default: VER, or VER-1
#                            when VER has no Debian revision hyphen)
#   --maintainer STR         Maintainer control field
#   --allow-missing-engines  do not fail when an engine plugin binary is absent
#                            (local/dev builds only: at runtime an enabled
#                            engine whose binary is absent is warn-excluded as
#                            long as another enabled engine binary exists; zero
#                            available engines is still fatal at boot)
#   -h, --help               show this help
#
# Requires: dpkg-deb (with --root-owner-group), tar, sha256sum, install, sed.
set -euo pipefail
umask 022

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "${HERE}/.." && pwd)"

STAGE=""
VERSION=""
ARCH=""
VARIANT="${VARIANT:-default}"
OUT="${ROOT}/build/release"
DEB_VERSION_OVERRIDE=""
MAINTAINER="${MAINTAINER:-VoiceGo Maintainers <maintainers@voicego.invalid>}"
ALLOW_MISSING_ENGINES=0

usage() {
    awk 'NR > 1 { if ($0 !~ /^#/) exit; sub(/^# ?/, ""); print }' "${BASH_SOURCE[0]}"
}

die() {
    echo "build_packages: error: $*" >&2
    exit 1
}

warn() {
    echo "build_packages: warning: $*" >&2
}

# Positional compatibility: STAGE VERSION ARCH [OUT_DIR]
pos=()
while [ "$#" -gt 0 ]; do
    case "$1" in
        --stage) STAGE="${2:?--stage needs a value}"; shift 2 ;;
        --version) VERSION="${2:?--version needs a value}"; shift 2 ;;
        --arch) ARCH="${2:?--arch needs a value}"; shift 2 ;;
        --variant) VARIANT="${2:?--variant needs a value}"; shift 2 ;;
        --out) OUT="${2:?--out needs a value}"; shift 2 ;;
        --deb-version) DEB_VERSION_OVERRIDE="${2:?--deb-version needs a value}"; shift 2 ;;
        --maintainer) MAINTAINER="${2:?--maintainer needs a value}"; shift 2 ;;
        --allow-missing-engines) ALLOW_MISSING_ENGINES=1; shift ;;
        -h|--help) usage; exit 0 ;;
        --) shift; while [ "$#" -gt 0 ]; do pos+=("$1"); shift; done ;;
        -*) die "unknown option: $1 (see --help)" ;;
        *)
            if [ "${#pos[@]}" -lt 4 ]; then
                pos+=("$1"); shift
            else
                die "unexpected argument: $1"
            fi
            ;;
    esac
done

if [ "${#pos[@]}" -ge 1 ] && [ -z "${STAGE}" ]; then STAGE="${pos[0]}"; fi
if [ "${#pos[@]}" -ge 2 ] && [ -z "${VERSION}" ]; then VERSION="${pos[1]}"; fi
if [ "${#pos[@]}" -ge 3 ] && [ -z "${ARCH}" ]; then ARCH="${pos[2]}"; fi
if [ "${#pos[@]}" -ge 4 ] && [ "${OUT}" = "${ROOT}/build/release" ]; then OUT="${pos[3]}"; fi
if [ "${#pos[@]}" -gt 4 ]; then die "too many positional arguments"; fi

[ -n "${STAGE}" ] || { usage >&2; die "--stage is required"; }
[ -n "${VERSION}" ] || { usage >&2; die "--version is required"; }
[ -n "${ARCH}" ] || { usage >&2; die "--arch is required"; }
[ -d "${STAGE}" ] || die "stage directory not found: ${STAGE}"
STAGE="$(cd "${STAGE}" && pwd)"
case "${VARIANT}" in
    default|upx) ;;
    *) die "--variant must be default or upx, got '${VARIANT}'" ;;
esac

for tool in dpkg-deb tar sha256sum sed install; do
    command -v "${tool}" >/dev/null 2>&1 || die "required tool not found: ${tool}"
done
dpkg-deb --help 2>&1 | grep -q -- '--root-owner-group' || \
    die "dpkg-deb is too old (needs --root-owner-group)"

# --- normalize version / arch ----------------------------------------------
TAR_VERSION="${VERSION#v}"
TAR_VERSION="${TAR_VERSION#V}"
[ -n "${TAR_VERSION}" ] || die "empty version"
case "${TAR_VERSION}" in
    *[!A-Za-z0-9.+~_-]*) die "version contains unsupported characters: ${VERSION}" ;;
esac

if [ -n "${DEB_VERSION_OVERRIDE}" ]; then
    DEB_VERSION="${DEB_VERSION_OVERRIDE#v}"
else
    case "${TAR_VERSION}" in
        *-*) DEB_VERSION="${TAR_VERSION}" ;;
        *)   DEB_VERSION="${TAR_VERSION}-1" ;;
    esac
fi
[[ "${DEB_VERSION}" =~ ^[0-9][A-Za-z0-9.+~:-]*$ ]] || \
    die "invalid Debian version '${DEB_VERSION}' (must start with a digit; pass --deb-version to override)"

case "${ARCH}" in
    x86_64|amd64) DEB_ARCH="amd64" ;;
    aarch64|arm64) DEB_ARCH="arm64" ;;
    armv7l|armhf) DEB_ARCH="armhf" ;;
    i386|i686) DEB_ARCH="i386" ;;
    *) DEB_ARCH="${ARCH}" ;;
esac
[[ "${DEB_ARCH}" =~ ^[a-z0-9-]+$ ]] || die "invalid architecture: ${ARCH}"

# --- variant identity / package names ---------------------------------------
BUILD_INFO="${STAGE}/usr/share/voicego/build-info.txt"
if [ -f "${BUILD_INFO}" ]; then
    bi_variant="$(sed -n 's/^variant=//p' "${BUILD_INFO}" | tail -n 1)"
    bi_upx="$(sed -n 's/^upx=//p' "${BUILD_INFO}" | tail -n 1)"
    if [ -n "${bi_variant}" ] && [ "${bi_variant}" != "${VARIANT}" ]; then
        die "stage build-info variant=${bi_variant} does not match --variant ${VARIANT}"
    fi
    if [ "${VARIANT}" = "upx" ] && [ -n "${bi_upx}" ] && [ "${bi_upx}" != "1" ]; then
        die "stage build-info upx=${bi_upx} contradicts variant=upx"
    fi
    if [ "${VARIANT}" = "default" ] && [ -n "${bi_upx}" ] && [ "${bi_upx}" != "0" ]; then
        die "stage build-info upx=${bi_upx} contradicts variant=default"
    fi
fi
VARIANT_SUFFIX=""
PKG_NAME="voicego"
PKG_DESC="SSIP-compatible speech server (speech-dispatcher protocol)"
DEB_RELATIONS="Conflicts: voicego-upx"
if [ "${VARIANT}" = "upx" ]; then
    VARIANT_SUFFIX="-upx"
    PKG_NAME="voicego-upx"
    PKG_DESC="SSIP-compatible speech server (UPX-packed variant)"
    DEB_RELATIONS="$(printf 'Provides: voicego\nConflicts: voicego\nReplaces: voicego')"
fi

# --- validate staged payload ------------------------------------------------
[ -f "${STAGE}/usr/bin/voicegod" ] || die "missing staged binary: ${STAGE}/usr/bin/voicegod"
[ -x "${STAGE}/usr/bin/voicegod" ] || die "staged binary is not executable: ${STAGE}/usr/bin/voicegod"

ENGINES=(espeak-ng)
missing_engines=()
for e in "${ENGINES[@]}"; do
    b="${STAGE}/usr/libexec/voicego/voicego-engine-${e}"
    if [ ! -f "${b}" ]; then
        missing_engines+=("${e}")
    elif [ ! -x "${b}" ]; then
        die "staged engine is not executable: ${b}"
    fi
done
if [ "${#missing_engines[@]}" -gt 0 ]; then
    msg="missing staged engine plugin(s): ${missing_engines[*]} (expected ${STAGE}/usr/libexec/voicego/voicego-engine-<name>). The packaged config enables the core engine espeak-ng; although voicegod warn-excludes an enabled engine with no binary, a release should ship the real core plugin (or ship a config with that entry disabled)."
    if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
        warn "${msg} [allowed by --allow-missing-engines]"
    else
        die "${msg} Pass --allow-missing-engines for local packaging tests only."
    fi
fi

# --- overlay packaging assets into the stage --------------------------------
file_mode() {
    case "$1" in
        *.sh) echo 0755 ;;
        *) echo 0644 ;;
    esac
}

copy_tree() {
    local src_root=$1 dst_root=$2 mode=$3
    local rel
    while IFS= read -r -d '' rel; do
        rel="${rel#./}"
        install -D -m "${mode}" "${src_root}/${rel}" "${dst_root}/${rel}"
    done < <(cd "${src_root}" && find . -type f -print0 | sort -z)
}

[ -d "${ROOT}/configs/release" ] || die "missing ${ROOT}/configs/release"
[ -d "${ROOT}/packaging/rootfs" ] || die "missing ${ROOT}/packaging/rootfs"
[ -f "${ROOT}/docs/INSTALL.md" ] || die "missing ${ROOT}/docs/INSTALL.md"
[ -f "${ROOT}/LICENSE" ] || die "missing ${ROOT}/LICENSE"

copy_tree "${ROOT}/configs/release" "${STAGE}/etc/voicego" 0644
copy_tree "${ROOT}/packaging/rootfs" "${STAGE}" 0644

# Core engine metadata (manifest schema 1) for plugin/daemon core lookup.
[ -f "${ROOT}/packaging/metadata/espeak-ng/plugin.json" ] || \
    die "missing core engine metadata: ${ROOT}/packaging/metadata/espeak-ng/plugin.json"
install -D -m 0644 "${ROOT}/packaging/metadata/espeak-ng/plugin.json" \
    "${STAGE}/usr/share/voicego/engines/espeak-ng/plugin.json"

install -D -m 0644 "${ROOT}/docs/INSTALL.md" "${STAGE}/usr/share/doc/voicego/INSTALL.md"
install -D -m 0644 "${ROOT}/LICENSE" "${STAGE}/usr/share/doc/voicego/LICENSE"
install -D -m 0644 "${ROOT}/LICENSE" "${STAGE}/usr/share/doc/voicego/copyright"

# Plugin/developer contract docs and example sources (v2.3). The source
# snapshot tarball attached to releases lets external developers build
# against the local `voicego` module offline (see docs/PLUGIN_DEV.md).
for doc in PLUGIN_CONTRACT.md PLUGIN_DEV.md PLUGIN_SDK.md ENGINE_CONTRACT.md SPEC_V2.md; do
    [ -f "${ROOT}/docs/${doc}" ] || die "missing developer doc: ${ROOT}/docs/${doc}"
    install -D -m 0644 "${ROOT}/docs/${doc}" "${STAGE}/usr/share/doc/voicego/${doc}"
done
[ -f "${ROOT}/examples/README.md" ] || die "missing examples README: ${ROOT}/examples/README.md"
copy_tree "${ROOT}/examples" "${STAGE}/usr/share/doc/voicego/examples" 0644

for f in "${ROOT}"/contrib/orca/*; do
    [ -f "${f}" ] || continue
    # Skip git metadata if present; install the documented user-facing files.
    case "${f##*/}" in
        .gitignore) continue ;;
    esac
    install -D -m 0644 "${f}" "${STAGE}/usr/share/doc/voicego/orca/${f##*/}"
done

for f in voicegod-socket.conf voicegod-limits.conf README.md; do
    [ -f "${ROOT}/contrib/systemd/${f}" ] || continue
    install -D -m 0644 "${ROOT}/contrib/systemd/${f}" \
        "${STAGE}/usr/share/voicego/examples/systemd/${f}"
done

# Normalize ownership-independent modes for staged payload docs/configs and
# binaries/libs (build inputs may come from a restrictive umask).
find "${STAGE}/etc/voicego" -type d -exec chmod 0755 {} +
find "${STAGE}/etc/voicego" -type f -exec chmod 0644 {} +
find "${STAGE}/usr/share" -type d -exec chmod 0755 {} + 2>/dev/null || true
find "${STAGE}/usr/share" -type f -exec chmod 0644 {} + 2>/dev/null || true
find "${STAGE}/usr/lib/systemd/user" -type d -exec chmod 0755 {} + 2>/dev/null || true
find "${STAGE}/usr/lib/systemd/user" -type f -exec chmod 0644 {} + 2>/dev/null || true
chmod 0755 "${STAGE}/usr/bin/voicegod"
if [ -f "${STAGE}/usr/bin/voicego" ]; then
    [ -x "${STAGE}/usr/bin/voicego" ] || die "staged voicego CLI is not executable: ${STAGE}/usr/bin/voicego"
    chmod 0755 "${STAGE}/usr/bin/voicego"
else
    warn "voicego CLI binary is not staged (scripts/build_release.sh stages usr/bin/voicego in release builds)"
fi
if [ -f "${STAGE}/usr/bin/voicego-plugin" ]; then
    if [ ! -x "${STAGE}/usr/bin/voicego-plugin" ]; then
        die "staged voicego-plugin is not executable: ${STAGE}/usr/bin/voicego-plugin"
    fi
    chmod 0755 "${STAGE}/usr/bin/voicego-plugin"
else
    warn "voicego-plugin binary is not staged (scripts/build_release.sh stages usr/bin/voicego-plugin in release builds)"
fi
if [ -d "${STAGE}/usr/libexec/voicego" ]; then
    find "${STAGE}/usr/libexec/voicego" -maxdepth 1 -type f -name 'voicego-engine-*' -exec chmod 0755 {} +
fi

mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"

deb_name="${PKG_NAME}_${DEB_VERSION}_${DEB_ARCH}.deb"
tar_name="voicego-${TAR_VERSION}-linux-${DEB_ARCH}${VARIANT_SUFFIX}.tar.gz"
tar_top="voicego-${TAR_VERSION}-linux-${DEB_ARCH}${VARIANT_SUFFIX}"
deb_path="${OUT}/${deb_name}"
tar_path="${OUT}/${tar_name}"

deb_work=""
tar_work=""
cleanup() {
    if [ -n "${deb_work}" ]; then rm -rf "${deb_work}"; fi
    if [ -n "${tar_work}" ]; then rm -rf "${tar_work}"; fi
    return 0
}
trap cleanup EXIT

# --- .deb -------------------------------------------------------------------
deb_work="$(mktemp -d "${OUT}/.debroot.XXXXXX")"
chmod 0755 "${deb_work}"
cp -a "${STAGE}/." "${deb_work}/"
rm -rf "${deb_work}/DEBIAN"
find "${deb_work}" -type d -exec chmod 0755 {} +

installed_size="$(du -sk "${deb_work}" | awk '{print $1}')"
mkdir -p "${deb_work}/DEBIAN"
chmod 0755 "${deb_work}/DEBIAN"

DEB_RELATIONS="${DEB_RELATIONS}" awk -v pkgname="${PKG_NAME}" -v pkgdesc="${PKG_DESC}" \
    -v version="${DEB_VERSION}" -v arch="${DEB_ARCH}" -v maintainer="${MAINTAINER}" \
    -v installed_size="${installed_size}" '
    $0 == "@DEB_RELATIONS@" {
        if (ENVIRON["DEB_RELATIONS"] != "") print ENVIRON["DEB_RELATIONS"]
        next
    }
    {
        gsub(/@PKGNAME@/, pkgname)
        gsub(/@PKGDESC@/, pkgdesc)
        gsub(/@VERSION@/, version)
        gsub(/@ARCH@/, arch)
        gsub(/@MAINTAINER@/, maintainer)
        gsub(/@INSTALLED_SIZE@/, installed_size)
        print
    }' "${HERE}/deb/DEBIAN/control.in" > "${deb_work}/DEBIAN/control"
chmod 0644 "${deb_work}/DEBIAN/control"
install -m 0755 "${HERE}/deb/DEBIAN/postinst" "${deb_work}/DEBIAN/postinst"
for extra in prerm postrm preinst; do
    if [ -f "${HERE}/deb/DEBIAN/${extra}" ]; then
        install -m 0755 "${HERE}/deb/DEBIAN/${extra}" "${deb_work}/DEBIAN/${extra}"
    fi
done
# dpkg-deb does not auto-mark /etc files as conffiles; generate the list so
# dpkg preserves user edits to /etc/voicego across upgrades and purges them
# only on `apt purge`.
if [ -f "${HERE}/deb/DEBIAN/conffiles" ]; then
    install -m 0644 "${HERE}/deb/DEBIAN/conffiles" "${deb_work}/DEBIAN/conffiles"
else
    (cd "${deb_work}" && find etc -type f 2>/dev/null | LC_ALL=C sort | sed 's|^|/|') > "${deb_work}/DEBIAN/conffiles"
    chmod 0644 "${deb_work}/DEBIAN/conffiles"
fi

dpkg-deb --root-owner-group --build "${deb_work}" "${deb_path}" >/dev/null
echo "built: ${deb_path}"

# --- tarball ----------------------------------------------------------------
tar_work="$(mktemp -d "${OUT}/.tarroot.XXXXXX")"
tar_dir="${tar_work}/${tar_top}"
mkdir -p "${tar_dir}"
cp -a "${STAGE}/." "${tar_dir}/"
rm -rf "${tar_dir}/DEBIAN"
find "${tar_dir}" -type d -exec chmod 0755 {} +
install -m 0755 "${HERE}/install.sh" "${tar_dir}/install.sh"
install -m 0644 "${ROOT}/docs/INSTALL.md" "${tar_dir}/INSTALL.md"
install -m 0644 "${ROOT}/LICENSE" "${tar_dir}/LICENSE"

tar_args=(--owner=0 --group=0 --numeric-owner -czf "${tar_path}" -C "${tar_work}" "${tar_top}")
if ! tar "${tar_args[@]}" 2>/dev/null; then
    # Some tar implementations/users cannot force ownership; fall back.
    tar -czf "${tar_path}" -C "${tar_work}" "${tar_top}"
fi
echo "built: ${tar_path}"

# --- SHA256SUMS (merge with existing entries for other arches) --------------
sums_tmp="${OUT}/.SHA256SUMS.tmp.$$"
if [ -f "${OUT}/SHA256SUMS" ]; then
    grep -vE "[[:space:]](${deb_name}|${tar_name})$" "${OUT}/SHA256SUMS" > "${sums_tmp}" || true
else
    : > "${sums_tmp}"
fi
(cd "${OUT}" && sha256sum "${deb_name}" "${tar_name}") >> "${sums_tmp}"
LC_ALL=C sort -k2 "${sums_tmp}" > "${OUT}/SHA256SUMS"
rm -f "${sums_tmp}"
echo "updated: ${OUT}/SHA256SUMS"

# Refresh any existing <artifact>.sha256 sidecars (created by
# scripts/release_check.sh) so a rebuild does not leave stale hashes.
for name in "${deb_name}" "${tar_name}"; do
    sidecar="${OUT}/${name}.sha256"
    [ -f "${sidecar}" ] || continue
    hash="$(cd "${OUT}" && sha256sum "${name}" | awk '{print $1}')"
    printf '%s  %s\n' "${hash}" "${name}" > "${sidecar}.tmp.$$"
    mv -f "${sidecar}.tmp.$$" "${sidecar}"
    echo "updated: ${sidecar}"
done

echo "packages built (variant: ${VARIANT}):"
echo "  deb:  ${deb_path} (Version: ${DEB_VERSION}, Architecture: ${DEB_ARCH})"
echo "  tar:  ${tar_path} (${TAR_VERSION}, ${DEB_ARCH})"
