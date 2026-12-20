#!/bin/bash
# build_packages.sh — build the voicego Debian package and release tarball
# from a staged FHS rootfs.
#
# Input stage layout (built by scripts/build_release.sh):
#   <stage>/usr/bin/voicegod
#   <stage>/usr/bin/voicego-plugin           (optional here; required in release)
#   <stage>/usr/libexec/voicego/voicego-engine-{espeak-ng,espeak,rhvoice,piper}
#   <stage>/usr/libexec/voicego/lib/libsherpa-onnx-c-api.so*
#   <stage>/usr/libexec/voicego/lib/libonnxruntime.so*
#     (the piper plugin's rpath is $ORIGIN/lib and $ORIGIN; the shared libs
#      may live in lib/ or directly beside the binary). Any other runtime
#      shared libraries the release build wants bundled also go in lib/.
#
# This script overlays the packaging assets before building:
#   configs/release/*            -> <stage>/etc/voicego/
#   packaging/rootfs/*           -> <stage>/
#   docs/INSTALL.md, LICENSE     -> <stage>/usr/share/doc/voicego/
#   docs/{PLUGIN_CONTRACT,PLUGIN_DEV,PLUGIN_SDK,ENGINE_CONTRACT,SPEC_V2}.md
#                                -> <stage>/usr/share/doc/voicego/
#   examples/*                   -> <stage>/usr/share/doc/voicego/examples/
#   packaging/licenses/*         -> <stage>/usr/share/doc/voicego/third-party/
#   contrib/orca/*               -> <stage>/usr/share/doc/voicego/orca/
#   contrib/systemd drop-ins     -> <stage>/usr/share/voicego/examples/systemd/
# and guarantees staged file modes are sane (0755 binaries, 0644 configs/docs).
#
# Outputs into --out (default <repo>/build/release):
#   voicego_<deb-version>_<arch>.deb
#   voicego-<version>-linux-<arch>.tar.gz
#   SHA256SUMS                      (merged/updated for the built files)
#
# Usage:
#   packaging/build_packages.sh --stage DIR --version VER --arch ARCH [options]
#   packaging/build_packages.sh STAGE_DIR VERSION ARCH [OUT_DIR]
#
# Options:
#   --stage DIR              staged rootfs directory (required)
#   --version VER            release version, e.g. 2.0.0 (leading "v" stripped)
#   --arch ARCH              amd64/x86_64 or arm64/aarch64 (required)
#   --out DIR                output directory (default: <repo>/build/release)
#   --deb-version VER        override Debian Version (default: VER, or VER-1
#                            when VER has no Debian revision hyphen)
#   --maintainer STR         Maintainer control field
#   --allow-missing-engines  do not fail when an engine plugin binary is absent
#                            (local/dev builds only: at runtime an enabled
#                            engine whose binary is absent is warn-excluded as
#                            long as another enabled engine binary exists; zero
#                            available engines is still fatal at boot)
#   --allow-missing-piper-libs
#                            do not fail when the piper sherpa/onnxruntime
#                            shared libraries are not staged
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
OUT="${ROOT}/build/release"
DEB_VERSION_OVERRIDE=""
MAINTAINER="${MAINTAINER:-VoiceGo Maintainers <maintainers@voicego.invalid>}"
ALLOW_MISSING_ENGINES=0
ALLOW_MISSING_PIPER_LIBS=0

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
        --out) OUT="${2:?--out needs a value}"; shift 2 ;;
        --deb-version) DEB_VERSION_OVERRIDE="${2:?--deb-version needs a value}"; shift 2 ;;
        --maintainer) MAINTAINER="${2:?--maintainer needs a value}"; shift 2 ;;
        --allow-missing-engines) ALLOW_MISSING_ENGINES=1; shift ;;
        --allow-missing-piper-libs) ALLOW_MISSING_PIPER_LIBS=1; shift ;;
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

# --- validate staged payload ------------------------------------------------
[ -f "${STAGE}/usr/bin/voicegod" ] || die "missing staged binary: ${STAGE}/usr/bin/voicegod"
[ -x "${STAGE}/usr/bin/voicegod" ] || die "staged binary is not executable: ${STAGE}/usr/bin/voicegod"

ENGINES=(espeak-ng espeak rhvoice piper)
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
    msg="missing staged engine plugin(s): ${missing_engines[*]} (expected ${STAGE}/usr/libexec/voicego/voicego-engine-<name>). The packaged config enables all four engines; although voicegod warn-excludes an enabled engine with no binary, a release should ship all four real plugins (or ship a config with those entries disabled)."
    if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
        warn "${msg} [allowed by --allow-missing-engines]"
    else
        die "${msg} Pass --allow-missing-engines for local packaging tests only."
    fi
fi

# Piper ships its sherpa-onnx / onnxruntime share libraries beside the plugin
# ($ORIGIN or $ORIGIN/lib rpath) because the build-host module-cache path does
# not exist on user machines.
if [ -f "${STAGE}/usr/libexec/voicego/voicego-engine-piper" ] && [ "${ALLOW_MISSING_PIPER_LIBS}" -eq 0 ]; then
    libdirs=("${STAGE}/usr/libexec/voicego/lib" "${STAGE}/usr/libexec/voicego")
    have_sherpa=0
    have_ort=0
    for d in "${libdirs[@]}"; do
        compgen -G "${d}/libsherpa-onnx-c-api.so*" >/dev/null 2>&1 && have_sherpa=1
        compgen -G "${d}/libonnxruntime.so*" >/dev/null 2>&1 && have_ort=1
    done
    if [ "${have_sherpa}" -eq 0 ] || [ "${have_ort}" -eq 0 ]; then
        msg="piper shared libraries not staged (need libsherpa-onnx-c-api.so* and libonnxruntime.so* under ${STAGE}/usr/libexec/voicego/lib/). Copy them from the sherpa-onnx module lib directory so the piper plugin works on machines without the build toolchain."
        if [ "${ALLOW_MISSING_PIPER_LIBS}" -eq 1 ]; then
            warn "${msg} [allowed by --allow-missing-piper-libs]"
        else
            die "${msg} Pass --allow-missing-piper-libs for local packaging tests only."
        fi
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
[ -d "${ROOT}/packaging/licenses" ] || die "missing ${ROOT}/packaging/licenses"
for lic in sherpa-onnx-LICENSE.txt onnxruntime-LICENSE.txt; do
    [ -f "${ROOT}/packaging/licenses/${lic}" ] || die "missing third-party license: ${ROOT}/packaging/licenses/${lic}"
done

copy_tree "${ROOT}/configs/release" "${STAGE}/etc/voicego" 0644
copy_tree "${ROOT}/packaging/rootfs" "${STAGE}" 0644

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

# License texts/copyright notices for the bundled piper shared libraries
# (Apache-2.0 sherpa-onnx, MIT ONNX Runtime).
for f in "${ROOT}"/packaging/licenses/*; do
    [ -f "${f}" ] || continue
    install -D -m 0644 "${f}" "${STAGE}/usr/share/doc/voicego/third-party/${f##*/}"
done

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
if [ -f "${STAGE}/usr/bin/voicego-plugin" ]; then
    if [ ! -x "${STAGE}/usr/bin/voicego-plugin" ]; then
        die "staged voicego-plugin is not executable: ${STAGE}/usr/bin/voicego-plugin"
    fi
    chmod 0755 "${STAGE}/usr/bin/voicego-plugin"
else
    warn "voicego-plugin binary is not staged (scripts/build_release.sh stages usr/bin/voicego-plugin in release builds)"
fi
find "${STAGE}/usr/libexec/voicego" -maxdepth 1 -type f -name 'voicego-engine-*' -exec chmod 0755 {} +
if [ -d "${STAGE}/usr/libexec/voicego/lib" ]; then
    find "${STAGE}/usr/libexec/voicego/lib" -type d -exec chmod 0755 {} +
    find "${STAGE}/usr/libexec/voicego/lib" -type f -exec chmod 0644 {} +
fi
find "${STAGE}/usr/libexec/voicego" -maxdepth 1 -type f -name '*.so*' -exec chmod 0644 {} +

mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"

deb_name="voicego_${DEB_VERSION}_${DEB_ARCH}.deb"
tar_name="voicego-${TAR_VERSION}-linux-${DEB_ARCH}.tar.gz"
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

sed_escape() {
    printf '%s' "$1" | sed -e 's/[\\&|]/\\&/g'
}
esc_maintainer="$(sed_escape "${MAINTAINER}")"
esc_version="$(sed_escape "${DEB_VERSION}")"
esc_arch="$(sed_escape "${DEB_ARCH}")"
sed -e "s|@VERSION@|${esc_version}|g" \
    -e "s|@ARCH@|${esc_arch}|g" \
    -e "s|@MAINTAINER@|${esc_maintainer}|g" \
    -e "s|@INSTALLED_SIZE@|${installed_size}|g" \
    "${HERE}/deb/DEBIAN/control.in" > "${deb_work}/DEBIAN/control"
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
tar_dir="${tar_work}/voicego-${TAR_VERSION}-linux-${DEB_ARCH}"
mkdir -p "${tar_dir}"
cp -a "${STAGE}/." "${tar_dir}/"
rm -rf "${tar_dir}/DEBIAN"
find "${tar_dir}" -type d -exec chmod 0755 {} +
install -m 0755 "${HERE}/install.sh" "${tar_dir}/install.sh"
install -m 0644 "${ROOT}/docs/INSTALL.md" "${tar_dir}/INSTALL.md"
install -m 0644 "${ROOT}/LICENSE" "${tar_dir}/LICENSE"

tar_args=(--owner=0 --group=0 --numeric-owner -czf "${tar_path}" -C "${tar_work}" "voicego-${TAR_VERSION}-linux-${DEB_ARCH}")
if ! tar "${tar_args[@]}" 2>/dev/null; then
    # Some tar implementations/users cannot force ownership; fall back.
    tar -czf "${tar_path}" -C "${tar_work}" "voicego-${TAR_VERSION}-linux-${DEB_ARCH}"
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

echo "packages built:"
echo "  deb:  ${deb_path} (Version: ${DEB_VERSION}, Architecture: ${DEB_ARCH})"
echo "  tar:  ${tar_path} (${TAR_VERSION}, ${DEB_ARCH})"
