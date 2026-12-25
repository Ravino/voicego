#!/bin/bash
# build_arch_pkg.sh — build the voicego Arch Linux binary package from a
# release stage or tarball and run an install/smoke test.
#
# Intended to run as root inside an `archlinux:base-devel` container (see
# .github/workflows/release.yml and packaging/arch/README.md). It can also be
# used on an Arch host with base-devel for `--skip-smoke` builds; the pacman
# install smoke test refuses to run outside a container unless
# VOICEGO_ARCH_ALLOW_HOST_SMOKE=1 is set, so a live system is never modified.
#
# What it does:
#   1. Extracts/reads the release payload (usr/, etc/) and validates its
#      layout (voicegod, voicego CLI, core metadata, core engine plugin,
#      configs, units, docs).
#   2. Generates PKGBUILD from PKGBUILD.in (sanitized Arch pkgver, backup=()
#      from every file under etc/voicego).
#   3. Builds voicego[-upx]-<pkgver>-<pkgrel>-<arch>.pkg.tar.zst with makepkg
#      as a non-root builder user in ${startdir}/payload (no sources, no
#      network).
#   4. Writes the .sha256 sidecar and merges the checksum into SHA256SUMS.
#   5. Optionally smoke-tests the package in the same container: pacman -Sy
#      runtime deps, pacman -U, layout/version/ldd/-lint checks, packing-state
#      verification (default=unpacked, upx=packed) and an isolated null-sink
#      voicegod daemon + SSIP X-CAPABILITIES probe.
#
# Variants: --variant default|upx (default: default). The upx variant builds
# package voicego-upx (provides/conflicts voicego) from the -upx tarball or
# stage; the default package voicego conflicts voicego-upx. build-info.txt
# variant=/upx= lines must agree when present.
#
# Usage:
#   build_arch_pkg.sh --tarball FILE --version VER --out DIR [options]
#   build_arch_pkg.sh --stage DIR --version VER --out DIR [options]
#
# Options:
#   --stage DIR              staged FHS rootfs containing usr/ and etc/
#   --tarball FILE           release tarball voicego-<ver>-linux-amd64[-upx].tar.gz
#   --version VER            release version (leading v/voicego- stripped)
#   --arch ARCH              x86_64 (default; amd64 maps to x86_64) or aarch64
#   --variant default|upx    release variant (default: default)
#   --out DIR                output directory for package/.sha256/SHA256SUMS
#   --work DIR               scratch directory (default: mktemp -d)
#   --pkgrel N               Arch pkgrel (default 1)
#   --checksum-base FILE     existing SHA256SUMS to merge into out/SHA256SUMS
#   --allow-missing-engines  local dry-run only: tolerate missing engine binaries
#   --require-plugin         fail if release plugin assets are absent
#                            (/usr/bin/voicego-plugin, /usr/bin/voicego CLI,
#                            core engine metadata)
#   --skip-smoke             build the package only (no pacman install smoke)
#   -h, --help               show this help
#
# Environment:
#   VOICEGO_ARCH_ALLOW_HOST_SMOKE
#                               1 allows the destructive pacman smoke on a
#                               non-container host (never use casually).
#   SOURCE_DATE_EPOCH           package timestamp (default: payload mtime).
#
# Exit codes: 0 success, 1 build/verification failure, 2 usage/tool error.
set -euo pipefail
umask 022

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CALLER_PWD="${PWD}"

usage() {
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
}

die() {
    echo "arch: error: $*" >&2
    exit 1
}
warn() {
    echo "arch: warning: $*" >&2
}
note() {
    echo "arch: $*"
}

STAGE=""
TARBALL=""
VERSION=""
ARCH="x86_64"
VARIANT="default"
OUT=""
WORK=""
PKGREL="1"
CHECKSUM_BASE=""
ALLOW_MISSING_ENGINES=0
REQUIRE_PLUGIN=0
SKIP_SMOKE=0

while [ "$#" -gt 0 ]; do
    case "$1" in
        --stage) STAGE="${2:?--stage needs a value}"; shift 2 ;;
        --tarball) TARBALL="${2:?--tarball needs a value}"; shift 2 ;;
        --version) VERSION="${2:?--version needs a value}"; shift 2 ;;
        --arch) ARCH="${2:?--arch needs a value}"; shift 2 ;;
        --variant) VARIANT="${2:?--variant needs a value}"; shift 2 ;;
        --out) OUT="${2:?--out needs a value}"; shift 2 ;;
        --work) WORK="${2:?--work needs a value}"; shift 2 ;;
        --pkgrel) PKGREL="${2:?--pkgrel needs a value}"; shift 2 ;;
        --checksum-base) CHECKSUM_BASE="${2:?--checksum-base needs a value}"; shift 2 ;;
        --allow-missing-engines) ALLOW_MISSING_ENGINES=1; shift ;;
        --require-plugin) REQUIRE_PLUGIN=1; shift ;;
        --skip-smoke) SKIP_SMOKE=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) die "unknown argument: $1 (see --help)" ;;
    esac
done

[ -n "${VERSION}" ] || { usage >&2; die "--version is required"; }
[ -n "${OUT}" ] || { usage >&2; die "--out is required"; }
[ -n "${STAGE}" ] || [ -n "${TARBALL}" ] || { usage >&2; die "--stage or --tarball is required"; }
[ -z "${STAGE}" ] || [ -z "${TARBALL}" ] || die "--stage and --tarball are mutually exclusive"
case "${VARIANT}" in
    default|upx) ;;
    *) die "--variant must be default or upx, got '${VARIANT}'" ;;
esac

resolve_abs() {
    case "$1" in
        /*) printf '%s' "$1" ;;
        *) printf '%s/%s' "${CALLER_PWD}" "$1" ;;
    esac
}

if [ -n "${TARBALL}" ]; then
    TARBALL="$(resolve_abs "${TARBALL}")"
    [ -f "${TARBALL}" ] || die "tarball not found: ${TARBALL}"
fi
if [ -n "${STAGE}" ]; then
    STAGE="$(resolve_abs "${STAGE}")"
    [ -d "${STAGE}" ] || die "stage directory not found: ${STAGE}"
fi
if [ -n "${CHECKSUM_BASE}" ]; then
    CHECKSUM_BASE="$(resolve_abs "${CHECKSUM_BASE}")"
    [ -f "${CHECKSUM_BASE}" ] || die "checksum base not found: ${CHECKSUM_BASE}"
fi
OUT="$(resolve_abs "${OUT}")"
mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"

if [ -z "${WORK}" ]; then
    WORK="$(mktemp -d "${TMPDIR:-/tmp}/voicego-arch.XXXXXX")"
else
    WORK="$(resolve_abs "${WORK}")"
    mkdir -p "${WORK}"
    WORK="$(cd "${WORK}" && pwd)"
fi
# Container-mounted scratch is usually /work; keep it short for AF_UNIX paths.
case "${WORK}" in
    *"'") die "work path must not contain single quotes" ;;
esac

# --- normalize version/arch -------------------------------------------------
VERSION="${VERSION#voicego-}"
VERSION="${VERSION#v}"
[ -n "${VERSION}" ] || die "empty version"
case "${VERSION}" in
    *[!A-Za-z0-9.+_~-]*)
        die "version contains unsupported characters: ${VERSION}"
        ;;
esac
PKGVER="${VERSION//-/.}"
# Arch pkgver allows only alphanumerics, '.', '_' and '+'.
if ! [[ "${PKGVER}" =~ ^[A-Za-z0-9][A-Za-z0-9._+]*$ ]]; then
    die "cannot map version '${VERSION}' to a valid Arch pkgver (got '${PKGVER}'; allowed: alphanumerics, '.', '_', '+', hyphen normalized to '.')"
fi
[[ "${PKGREL}" =~ ^[1-9][0-9]*$ ]] || die "invalid --pkgrel '${PKGREL}' (positive integer required)"

case "${ARCH}" in
    x86_64|amd64) ARCH="x86_64"; ARTIFACT_ARCH="amd64" ;;
    aarch64|arm64) ARCH="aarch64"; ARTIFACT_ARCH="arm64" ;;
    *) die "unsupported --arch '${ARCH}' (supported: x86_64/amd64, aarch64/arm64)" ;;
esac

VARIANT_SUFFIX=""
PKG_NAME="voicego"
PKG_DESC="Parallel SSIP-compatible speech server (speech-dispatcher protocol)"
PKG_RELATIONS="conflicts=('voicego-upx')"
if [ "${VARIANT}" = "upx" ]; then
    VARIANT_SUFFIX="-upx"
    PKG_NAME="voicego-upx"
    PKG_DESC="Parallel SSIP-compatible speech server (UPX-packed variant)"
    PKG_RELATIONS="$(printf "provides=('voicego')\nconflicts=('voicego')")"
fi

for tool in tar makepkg pacman sha256sum install sed awk grep find; do
    command -v "${tool}" >/dev/null 2>&1 || die "required tool not found: ${tool}"
done
[ -f "${SCRIPT_DIR}/PKGBUILD.in" ] || die "missing ${SCRIPT_DIR}/PKGBUILD.in"
[ -f "${SCRIPT_DIR}/voicego.install" ] || die "missing ${SCRIPT_DIR}/voicego.install"

note "version=${VERSION} pkgver=${PKGVER} pkgrel=${PKGREL} arch=${ARCH} variant=${VARIANT}"
note "work=${WORK} out=${OUT}"

# --- extract/validate payload ----------------------------------------------
if [ -n "${TARBALL}" ]; then
    extract_dir="${WORK}/extract"
    rm -rf "${extract_dir}"
    mkdir -p "${extract_dir}"
    tar -xzf "${TARBALL}" -C "${extract_dir}"
    mapfile -t tops < <(find "${extract_dir}" -mindepth 1 -maxdepth 1 -type d -print)
    [ "${#tops[@]}" -eq 1 ] || die "expected exactly one top-level directory in ${TARBALL}, found: ${tops[*]:-none}"
    expected_top="${extract_dir}/voicego-${VERSION}-linux-${ARTIFACT_ARCH}${VARIANT_SUFFIX}"
    [ "${tops[0]}" = "${expected_top}" ] || \
        die "unexpected tarball top directory '$(basename "${tops[0]}")' (expected '$(basename "${expected_top}")' for variant=${VARIANT})"
    STAGE="${tops[0]}"
    note "extracted tarball: ${TARBALL}"
fi

[ -x "${STAGE}/usr/bin/voicegod" ] || die "payload missing executable usr/bin/voicegod: ${STAGE}"
[ -f "${STAGE}/etc/voicego/voicego.toml" ] || die "payload missing etc/voicego/voicego.toml: ${STAGE}"
[ -f "${STAGE}/etc/voicego/outputs/pipewire.toml" ] || die "payload missing etc/voicego/outputs/pipewire.toml: ${STAGE} (configured as the preferred 'auto' sink)"
[ -f "${STAGE}/usr/lib/systemd/user/voicegod.service" ] || die "payload missing systemd user service"
[ -f "${STAGE}/usr/lib/systemd/user/voicegod.socket" ] || die "payload missing systemd user socket"
[ -f "${STAGE}/usr/share/doc/voicego/INSTALL.md" ] || die "payload missing usr/share/doc/voicego/INSTALL.md"
[ -f "${STAGE}/usr/share/doc/voicego/LICENSE" ] || die "payload missing usr/share/doc/voicego/LICENSE"
[ -f "${STAGE}/usr/share/voicego/build-info.txt" ] || die "payload missing usr/share/voicego/build-info.txt"
bi_variant="$(sed -n 's/^variant=//p' "${STAGE}/usr/share/voicego/build-info.txt" | tail -n 1)"
bi_upx="$(sed -n 's/^upx=//p' "${STAGE}/usr/share/voicego/build-info.txt" | tail -n 1)"
if [ -z "${bi_variant}" ]; then
    if [ "${VARIANT}" = "upx" ]; then
        die "build-info.txt has no variant= line but --variant upx was requested"
    fi
    warn "build-info.txt has no variant= line (legacy payload; treating as default)"
elif [ "${bi_variant}" != "${VARIANT}" ]; then
    die "build-info.txt variant=${bi_variant} does not match --variant ${VARIANT}"
fi
if [ "${VARIANT}" = "upx" ] && [ -n "${bi_upx}" ] && [ "${bi_upx}" != "1" ]; then
    die "build-info.txt upx=${bi_upx} contradicts variant=upx"
fi
if [ "${VARIANT}" = "default" ] && [ -n "${bi_upx}" ] && [ "${bi_upx}" != "0" ]; then
    die "build-info.txt upx=${bi_upx} contradicts variant=default"
fi

present_engines=()
missing_engines=()
for e in espeak-ng; do
    b="${STAGE}/usr/libexec/voicego/voicego-engine-${e}"
    if [ -f "${b}" ]; then
        [ -x "${b}" ] || die "staged engine is not executable: ${b}"
        present_engines+=("${e}")
    else
        missing_engines+=("${e}")
    fi
done
if [ "${#missing_engines[@]}" -gt 0 ]; then
    if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
        warn "missing engine plugin(s): ${missing_engines[*]} [allowed by --allow-missing-engines]"
    else
        die "missing engine plugin(s): ${missing_engines[*]} (release requires the core engine espeak-ng; pass --allow-missing-engines for a local dry-run)"
    fi
fi

if [ -f "${STAGE}/usr/bin/voicego-plugin" ]; then
    [ -x "${STAGE}/usr/bin/voicego-plugin" ] || die "staged voicego-plugin is not executable"
else
    if [ "${REQUIRE_PLUGIN}" -eq 1 ]; then
        die "payload missing usr/bin/voicego-plugin (pass --require-plugin only for release artifacts; build_release.sh must stage cmd/voicego-plugin)"
    fi
    warn "payload has no usr/bin/voicego-plugin; the package will ship without the plugin developer CLI"
fi
if [ -f "${STAGE}/usr/bin/voicego" ]; then
    [ -x "${STAGE}/usr/bin/voicego" ] || die "staged voicego CLI is not executable"
else
    if [ "${REQUIRE_PLUGIN}" -eq 1 ]; then
        die "payload missing usr/bin/voicego CLI (build_release.sh must stage cmd/voicego)"
    fi
    warn "payload has no usr/bin/voicego; the package will ship without the voicego control/plugin CLI"
fi
if [ ! -f "${STAGE}/usr/share/voicego/engines/espeak-ng/plugin.json" ]; then
    if [ "${REQUIRE_PLUGIN}" -eq 1 ]; then
        die "payload missing usr/share/voicego/engines/espeak-ng/plugin.json (core engine metadata)"
    fi
    warn "payload has no usr/share/voicego/engines/espeak-ng/plugin.json core metadata"
fi
if [ ! -f "${STAGE}/usr/share/doc/voicego/PLUGIN_CONTRACT.md" ] || \
   [ ! -d "${STAGE}/usr/share/doc/voicego/examples" ]; then
    if [ "${REQUIRE_PLUGIN}" -eq 1 ]; then
        die "payload missing plugin docs/examples under usr/share/doc/voicego/ (build_release.sh/packaging must stage PLUGIN_*.md and examples/)"
    fi
    warn "payload has no plugin docs/examples under usr/share/doc/voicego/; packaging/build_packages.sh should stage them"
fi
if [ "${REQUIRE_PLUGIN}" -eq 1 ]; then
    [ -f "${STAGE}/usr/share/doc/voicego/examples/README.md" ] || \
        die "payload missing usr/share/doc/voicego/examples/README.md"
    [ -f "${STAGE}/usr/share/doc/voicego/examples/external-engine/go.mod" ] || \
        die "payload missing usr/share/doc/voicego/examples/external-engine/go.mod"
fi
[ -d "${STAGE}/usr/share/voicego/examples/systemd" ] || warn "payload missing usr/share/voicego/examples/systemd"
[ -d "${STAGE}/usr/share/doc/voicego/orca" ] || warn "payload missing usr/share/doc/voicego/orca"

# Copy only the FHS payload (usr/ and etc/) into the PKGBUILD build directory.
pkgwork="${WORK}/pkgbuild"
rm -rf "${pkgwork}"
mkdir -p "${pkgwork}/payload"
cp -a "${STAGE}/usr" "${STAGE}/etc" "${pkgwork}/payload/"
PAYLOAD="${pkgwork}/payload"

# Backup list: every file under /etc/voicego (relative, sorted, no leading /).
mapfile -t backup_files < <(cd "${PAYLOAD}" && find etc/voicego -type f -print | LC_ALL=C sort)
[ "${#backup_files[@]}" -gt 0 ] || die "payload has no files under etc/voicego"
backup_entries=""
for f in "${backup_files[@]}"; do
    case "${f}" in
        *"'"*|*' '*|*'|'*|*'&'*|*'\\'*) die "unsupported character in config path: ${f}" ;;
    esac
    backup_entries="${backup_entries:+${backup_entries} }'${f}'"
done

# --- generate PKGBUILD ------------------------------------------------------
PKG_BACKUP="${backup_entries}" PKG_RELATIONS="${PKG_RELATIONS}" \
    awk -v pkgname="${PKG_NAME}" -v pkgdesc="${PKG_DESC}" -v pkgver="${PKGVER}" \
    -v pkgrel="${PKGREL}" -v pkgarch="${ARCH}" '
    $0 == "@PKGRELATIONS@" {
        if (ENVIRON["PKG_RELATIONS"] != "") print ENVIRON["PKG_RELATIONS"]
        next
    }
    {
        gsub(/@PKGNAME@/, pkgname)
        gsub(/@PKGDESC@/, pkgdesc)
        gsub(/@PKGVER@/, pkgver)
        gsub(/@PKGREL@/, pkgrel)
        gsub(/@ARCH@/, pkgarch)
        gsub(/@BACKUP@/, ENVIRON["PKG_BACKUP"])
        print
    }' "${SCRIPT_DIR}/PKGBUILD.in" > "${pkgwork}/PKGBUILD"
if grep -Eq '@[A-Z_]+@' "${pkgwork}/PKGBUILD"; then
    die "unsubstituted placeholder left in generated PKGBUILD"
fi
install -m 0644 "${SCRIPT_DIR}/voicego.install" "${pkgwork}/voicego.install"
bash -n "${pkgwork}/PKGBUILD"
bash -n "${pkgwork}/voicego.install"

if [ -z "${SOURCE_DATE_EPOCH:-}" ]; then
    if [ -n "${TARBALL}" ]; then
        SOURCE_DATE_EPOCH="$(stat -c %Y "${TARBALL}")"
    else
        SOURCE_DATE_EPOCH="$(stat -c %Y "${STAGE}")"
    fi
fi
export SOURCE_DATE_EPOCH

# --- makepkg as non-root builder -------------------------------------------
if [ "$(id -u)" -eq 0 ]; then
    builder="builder"
    if ! id -u "${builder}" >/dev/null 2>&1; then
        useradd -m -s /bin/bash "${builder}"
    fi
    builder_home="$(getent passwd "${builder}" | cut -d: -f6)"
    [ -n "${builder_home}" ] || builder_home="/home/${builder}"
    chown -R "${builder}:${builder}" "${pkgwork}"
    packager="VoiceGo Maintainers <maintainers@voicego.invalid>"
    makepkg_cmd="umask 022; cd $(printf '%q' "${pkgwork}") && env SOURCE_DATE_EPOCH=$(printf '%q' "${SOURCE_DATE_EPOCH}") PKGEXT=.pkg.tar.zst PACKAGER=$(printf '%q' "${packager}") HOME=$(printf '%q' "${builder_home}") makepkg -f --nodeps --noconfirm"
    note "running makepkg as ${builder}"
    su - "${builder}" -c "${makepkg_cmd}"
else
    if [ "${SKIP_SMOKE}" -eq 0 ]; then
        die "smoke test requires root (run inside an archlinux:base-devel container) or pass --skip-smoke"
    fi
    note "running makepkg as $(id -un)"
    packager="VoiceGo Maintainers <maintainers@voicego.invalid>"
    (cd "${pkgwork}" && env SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH}" PKGEXT=.pkg.tar.zst \
        PACKAGER="${packager}" makepkg -f --nodeps --noconfirm)
fi

expected_pkg="${PKG_NAME}-${PKGVER}-${PKGREL}-${ARCH}.pkg.tar.zst"
pkgfile="$(find "${pkgwork}" -maxdepth 1 -type f -name "${expected_pkg}" -print -quit)"
if [ -z "${pkgfile}" ]; then
    pkgfile="$(find "${pkgwork}" -maxdepth 1 -type f -name "${PKG_NAME}-*.pkg.tar.zst" -print -quit)"
fi
[ -n "${pkgfile}" ] && [ -f "${pkgfile}" ] || die "makepkg produced no package file under ${pkgwork}"
pkgname="$(basename "${pkgfile}")"
case "${pkgname}" in
    "${expected_pkg}") ;;
    *) die "unexpected package filename '${pkgname}' (expected ${expected_pkg})" ;;
esac
install -m 0644 "${pkgfile}" "${OUT}/${pkgname}"
note "built package: ${OUT}/${pkgname}"

# --- checksums --------------------------------------------------------------
(cd "${OUT}" && sha256sum "${pkgname}" > "${pkgname}.sha256")
sums_tmp="${OUT}/.SHA256SUMS.tmp.$$"
if [ -n "${CHECKSUM_BASE}" ]; then
    awk -v name="${pkgname}" 'NF >= 2 && $2 != name' "${CHECKSUM_BASE}" > "${sums_tmp}"
elif [ -f "${OUT}/SHA256SUMS" ]; then
    awk -v name="${pkgname}" 'NF >= 2 && $2 != name' "${OUT}/SHA256SUMS" > "${sums_tmp}"
else
    : > "${sums_tmp}"
fi
(cd "${OUT}" && sha256sum "${pkgname}") >> "${sums_tmp}"
LC_ALL=C sort -k2 "${sums_tmp}" -o "${OUT}/SHA256SUMS"
rm -f "${sums_tmp}"
note "updated checksums: ${OUT}/${pkgname}.sha256, ${OUT}/SHA256SUMS"

# --- package metadata/file-list assertions ---------------------------------
meta="$(pacman -Qip "${OUT}/${pkgname}" 2>/dev/null)" || die "pacman -Qip failed on ${pkgname}"
meta_field() {
    printf '%s\n' "${meta}" | awk -F': ' -v k="$1" '$1 ~ "^"k"[[:space:]]*$" { print $2; exit }'
}
[ "$(meta_field Name)" = "${PKG_NAME}" ] || die "package Name '$(meta_field Name)' != '${PKG_NAME}'"
[ "$(meta_field Version)" = "${PKGVER}-${PKGREL}" ] || die "package Version '$(meta_field Version)' != '${PKGVER}-${PKGREL}'"
[ "$(meta_field Architecture)" = "${ARCH}" ] || die "package Architecture '$(meta_field Architecture)' != '${ARCH}'"
meta_provides="$(meta_field Provides)"
meta_conflicts="$(meta_field 'Conflicts With')"
if [ "${VARIANT}" = "upx" ]; then
    printf '%s\n' "${meta_provides}" | grep -qw 'voicego' || \
        die "voicego-upx package must Provides: voicego (got '${meta_provides:-<empty>}')"
    printf '%s\n' "${meta_conflicts}" | grep -qw 'voicego' || \
        die "voicego-upx package must Conflicts With: voicego (got '${meta_conflicts:-<empty>}')"
else
    printf '%s\n' "${meta_conflicts}" | grep -qw 'voicego-upx' || \
        die "voicego package must Conflicts With: voicego-upx (got '${meta_conflicts:-<empty>}')"
fi

if ! file_list="$(pacman -Qlp "${OUT}/${pkgname}" 2>/dev/null | awk '{ print $2 }' | LC_ALL=C sort)"; then
    die "pacman -Qlp failed on ${pkgname}"
fi
[ -n "${file_list}" ] || die "pacman -Qlp returned no file list for ${pkgname}"
pkg_has_file() {
    printf '%s\n' "${file_list}" | grep -qxF -- "$1"
}
for p in /usr/bin/voicegod /etc/voicego/voicego.toml \
         /etc/voicego/outputs/pipewire.toml \
         /usr/lib/systemd/user/voicegod.service /usr/lib/systemd/user/voicegod.socket \
         /usr/share/doc/voicego/INSTALL.md /usr/share/doc/voicego/LICENSE \
         /usr/share/licenses/voicego/LICENSE \
         /usr/share/voicego/build-info.txt; do
    pkg_has_file "${p}" || die "package file list missing ${p}"
done
if [ -f "${PAYLOAD}/usr/bin/voicego" ]; then
    pkg_has_file "/usr/bin/voicego" || die "package file list missing /usr/bin/voicego"
fi
if [ -f "${PAYLOAD}/usr/share/voicego/engines/espeak-ng/plugin.json" ]; then
    pkg_has_file "/usr/share/voicego/engines/espeak-ng/plugin.json" || \
        die "package file list missing /usr/share/voicego/engines/espeak-ng/plugin.json"
fi
for e in "${present_engines[@]}"; do
    pkg_has_file "/usr/libexec/voicego/voicego-engine-${e}" || die "package file list missing engine ${e}"
done
if [ -f "${PAYLOAD}/usr/bin/voicego-plugin" ]; then
    pkg_has_file "/usr/bin/voicego-plugin" || die "package file list missing /usr/bin/voicego-plugin"
fi
while IFS= read -r f; do
    pkg_has_file "/${f}" || die "package file list missing /${f}"
done < <(cd "${PAYLOAD}" && find etc/voicego -type f -print | LC_ALL=C sort)
note "metadata ok: Name=${PKG_NAME} Version=${PKGVER}-${PKGREL} Architecture=${ARCH} files=$(printf '%s\n' "${file_list}" | wc -l | tr -d ' ')"

# --- smoke test -------------------------------------------------------------
if [ "${SKIP_SMOKE}" -eq 1 ]; then
    note "SKIP: install/smoke test (--skip-smoke)"
    note "done: ${OUT}/${pkgname}"
    exit 0
fi

[ "$(id -u)" -eq 0 ] || die "smoke test requires root"
if [ ! -e /.dockerenv ] && [ ! -e /run/.containerenv ] && \
   [ "${VOICEGO_ARCH_ALLOW_HOST_SMOKE:-0}" != "1" ]; then
    die "refusing to run pacman -U smoke outside a container (use --skip-smoke or run in archlinux:base-devel)"
fi

smoke="${WORK}/smoke"
rm -rf "${smoke}"
mkdir -p "${smoke}/home" "${smoke}/xdg-config" "${smoke}/run" "${smoke}/state" "${smoke}/tmp" "${smoke}/config"
chmod 0700 "${smoke}/run"

smoke_pgid=""
smoke_cleanup() {
    if [ -n "${smoke_pgid}" ]; then
        kill -TERM -- "-${smoke_pgid}" 2>/dev/null || true
        local i
        for i in $(seq 1 100); do
            kill -0 -- "-${smoke_pgid}" 2>/dev/null || break
            sleep 0.1
        done
        if kill -0 -- "-${smoke_pgid}" 2>/dev/null; then
            kill -KILL -- "-${smoke_pgid}" 2>/dev/null || true
        fi
        smoke_pgid=""
    fi
    return 0
}
trap smoke_cleanup EXIT

note "== smoke: pacman -Sy runtime dependencies =="
smoke_pkgs=(
    alsa-lib libsamplerate jack2 espeak-ng libpipewire openbsd-netcat upx
)
pacman -Sy --noconfirm
pacman -S --noconfirm --needed "${smoke_pkgs[@]}"
for p in "${smoke_pkgs[@]}"; do
    pacman -Q "${p}" >/dev/null 2>&1 || die "smoke dependency not installed: ${p}"
done
note "== smoke: pacman -U =="
# Arch's stock pacman.conf skips extracting usr/share/doc/* (NoExtract). Use a
# copy without that line for the smoke install so packaged docs/examples are
# actually extracted and checked. The package itself keeps the files; the
# stock behavior is documented in README.md and voicego.install.
smoke_pacman_conf="${WORK}/pacman-smoke.conf"
sed '/^[[:space:]]*NoExtract[[:space:]]*=.*usr\/share\/doc/d' /etc/pacman.conf > "${smoke_pacman_conf}"
if grep -Eq '^[[:space:]]*NoExtract[[:space:]]*=.*usr/share/doc' "${smoke_pacman_conf}"; then
    die "could not disable NoExtract for usr/share/doc in smoke pacman config"
fi
pacman --config "${smoke_pacman_conf}" -U --noconfirm "${OUT}/${pkgname}"

note "== smoke: installed layout =="
for p in /usr/bin/voicegod /etc/voicego/voicego.toml \
         /etc/voicego/engines/espeak-ng.toml \
         /etc/voicego/outputs/pipewire.toml \
         /usr/lib/systemd/user/voicegod.service /usr/lib/systemd/user/voicegod.socket \
         /usr/share/doc/voicego/INSTALL.md /usr/share/doc/voicego/LICENSE \
         /usr/share/licenses/voicego/LICENSE \
         /usr/share/voicego/build-info.txt \
         /usr/share/voicego/examples/systemd/README.md; do
    [ -e "${p}" ] || die "installed layout missing ${p}"
done
if [ -f "${PAYLOAD}/usr/bin/voicego" ]; then
    [ -x /usr/bin/voicego ] || die "installed voicego CLI missing/not executable"
fi
if [ -f "${PAYLOAD}/usr/share/voicego/engines/espeak-ng/plugin.json" ]; then
    [ -f /usr/share/voicego/engines/espeak-ng/plugin.json ] || \
        die "installed layout missing /usr/share/voicego/engines/espeak-ng/plugin.json"
fi
for e in "${present_engines[@]}"; do
    [ -x "/usr/libexec/voicego/voicego-engine-${e}" ] || die "installed engine missing: ${e}"
done
for f in "${backup_files[@]}"; do
    [ -f "/${f}" ] || die "installed config missing: /${f}"
done
if [ -f "${PAYLOAD}/usr/bin/voicego-plugin" ]; then
    [ -x /usr/bin/voicego-plugin ] || die "installed voicego-plugin missing/not executable"
    /usr/bin/voicego-plugin --help >/dev/null 2>&1 || die "installed voicego-plugin --help failed"
fi
if [ -d "${PAYLOAD}/usr/share/doc/voicego/examples" ]; then
    [ -d /usr/share/doc/voicego/examples ] || die "installed examples/ missing"
fi
if [ -f "${PAYLOAD}/usr/share/doc/voicego/PLUGIN_CONTRACT.md" ]; then
    [ -f /usr/share/doc/voicego/PLUGIN_CONTRACT.md ] || die "installed PLUGIN_CONTRACT.md missing"
fi
pacman -Q "${PKG_NAME}" >/dev/null 2>&1 || die "pacman -Q ${PKG_NAME} failed after install"
note "layout ok"

note "== smoke: packing state (variant=${VARIANT}) =="
command -v upx >/dev/null 2>&1 || die "upx missing for packing-state verification"
smoke_bins=(/usr/bin/voicegod)
[ -e /usr/bin/voicego ] && smoke_bins+=(/usr/bin/voicego)
[ -e /usr/bin/voicego-plugin ] && smoke_bins+=(/usr/bin/voicego-plugin)
for e in "${present_engines[@]}"; do
    smoke_bins+=("/usr/libexec/voicego/voicego-engine-${e}")
done
for b in "${smoke_bins[@]}"; do
    if env -u UPX upx -t "${b}" >/dev/null 2>&1; then
        packed=1
    else
        packed=0
    fi
    if [ "${VARIANT}" = "upx" ] && [ "${packed}" -ne 1 ]; then
        die "variant=upx but ${b} is not UPX-packed (upx -t failed)"
    fi
    if [ "${VARIANT}" = "default" ] && [ "${packed}" -ne 0 ]; then
        die "variant=default but ${b} is UPX-packed (upx -t succeeded)"
    fi
done
note "ok: packing state matches variant=${VARIANT} for ${#smoke_bins[@]} binaries"

note "== smoke: voicegod -version =="
version_out="$(env -u LD_LIBRARY_PATH env -u LD_PRELOAD /usr/bin/voicegod -version 2>&1)" || {
    printf '%s\n' "${version_out}" >&2
    die "voicegod -version failed"
}
version_line="$(printf '%s\n' "${version_out}" | sed -n '1p')"
actual_version="${version_line#voicegod }"
info_version="$(sed -n 's/^version=//p' /usr/share/voicego/build-info.txt | head -n1)"
[ -n "${actual_version}" ] || die "voicegod -version produced no version: ${version_out}"
[ -n "${info_version}" ] || die "build-info.txt has no version="
[ "${actual_version}" = "${info_version}" ] || \
    die "voicegod -version '${actual_version}' != build-info version '${info_version}'"
note "version ok: ${actual_version}"

if [ -x /usr/bin/voicego ]; then
    cli_version_out="$(env -u LD_LIBRARY_PATH env -u LD_PRELOAD /usr/bin/voicego version 2>&1)" || {
        printf '%s\n' "${cli_version_out}" >&2
        die "voicego version failed"
    }
    [ "${cli_version_out}" = "voicego ${info_version}" ] || \
        die "voicego version '${cli_version_out}' != build-info version '${info_version}'"
    /usr/bin/voicego --help >/dev/null 2>&1 || die "voicego --help failed"
    /usr/bin/voicego --json version >/dev/null 2>&1 || die "voicego --json version failed"
    note "voicego CLI version ok: ${info_version}"
fi

note "== smoke: linkage invariant (no TTS / no hard libpipewire) =="
vldd_dir="${WORK}/vldd"
rm -rf "${vldd_dir}"
mkdir -p "${vldd_dir}"
decompress_bin() {
    local src=$1 base dst
    base="$(basename "${src}")"
    dst="${vldd_dir}/${base}"
    if command -v upx >/dev/null 2>&1 && env -u UPX upx -t "${src}" >/dev/null 2>&1; then
        if ! upx_err="$(env -u UPX upx -d -q -o "${dst}" "${src}" 2>&1)"; then
            printf '%s\n' "${upx_err}" | sed 's/^/arch:   /' >&2
            die "upx -d failed for ${src}"
        fi
        printf '%s' "${dst}"
    else
        printf '%s' "${src}"
    fi
}
ldd_for() {
    local bin
    bin="$(decompress_bin "$1")"
    ldd "${bin}" 2>&1 || true
}
assert_forbidden_absent() {
    local label=$1 out=$2 re=$3
    if printf '%s\n' "${out}" | grep -iEq -- "${re}"; then
        printf '%s\n' "${out}" | grep -iE -- "${re}" | sed 's/^/arch:   /' >&2
        die "${label}: forbidden library match /${re}/"
    fi
}

vg_ldd="$(ldd_for /usr/bin/voicegod)"
assert_forbidden_absent "voicegod" "${vg_ldd}" 'libpipewire|espeak|rhvoice|sherpa|onnxruntime'
for re in 'libasound\.so' 'libjack\.so' 'libsamplerate\.so'; do
    printf '%s\n' "${vg_ldd}" | grep -Eq -- "${re}" || die "voicegod missing expected library /${re}/"
done
if printf '%s\n' "${vg_ldd}" | grep -q 'not found'; then
    printf '%s\n' "${vg_ldd}" | grep 'not found' | sed 's/^/arch:   /' >&2
    die "voicegod has unresolved shared libraries on Arch"
fi
note "ok: voicegod linkage (audio libs only, no TTS, no hard libpipewire)"

check_engine() {
    local name=$1 bin label out
    bin="/usr/libexec/voicego/voicego-engine-${name}"
    [ -f "${bin}" ] || return 0
    label="voicego-engine-${name}"
    out="$(ldd_for "${bin}")"
    case "${out}" in
        *"not a dynamic executable"*|*"statically linked"*)
            die "${label}: unexpected static binary"
            ;;
    esac
    assert_forbidden_absent "${label}" "${out}" 'libpipewire'
    case "${name}" in
        espeak-ng)
            printf '%s\n' "${out}" | grep -Eq 'libespeak-ng' || die "${label}: missing libespeak-ng link"
            assert_forbidden_absent "${label}" "${out}" 'libespeak\.so|rhvoice|sherpa|onnxruntime'
            if printf '%s\n' "${out}" | grep -q 'not found'; then
                die "${label}: unresolved shared library on Arch: $(printf '%s\n' "${out}" | grep 'not found' | head -n1)"
            fi
            ;;
        espeak)
            printf '%s\n' "${out}" | grep -Eq 'libespeak\.so' || die "${label}: missing libespeak.so link"
            assert_forbidden_absent "${label}" "${out}" 'espeak-ng|rhvoice|sherpa|onnxruntime'
            ;;
    esac
    note "ok: ${label} linkage"
}
for e in "${present_engines[@]}"; do
    check_engine "${e}"
done
if [ -f /usr/bin/voicego ]; then
    cli_ldd="$(ldd_for /usr/bin/voicego)"
    assert_forbidden_absent "voicego" "${cli_ldd}" 'libpipewire|espeak|rhvoice|sherpa|onnxruntime|libasound|libjack|libsamplerate'
    note "ok: voicego CLI linkage"
fi
if [ -f /usr/bin/voicego-plugin ]; then
    pl_ldd="$(ldd_for /usr/bin/voicego-plugin)"
    assert_forbidden_absent "voicego-plugin" "${pl_ldd}" 'libpipewire|espeak|rhvoice|sherpa|onnxruntime|libasound|libjack|libsamplerate'
    note "ok: voicego-plugin linkage"
fi

note "== smoke: voicegod -lint with packaged config =="
cfgdir="${smoke}/config"
cp -a /etc/voicego/. "${cfgdir}/"
while IFS= read -r -d '' f; do
    sed -i -e "s|/etc/voicego|${cfgdir}|g" "${f}"
done < <(find "${cfgdir}" -type f -print0)

env_common=(env
    -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES
    -u WATCHDOG_USEC -u WATCHDOG_PID -u JACK_DEFAULT_SERVER
    -u VOICEGO_ALSA_REAL_DEVICE -u VOICEGO_JACK_DUMMY_SERVER
    HOME="${smoke}/home" XDG_CONFIG_HOME="${smoke}/xdg-config"
    XDG_RUNTIME_DIR="${smoke}/run" XDG_STATE_HOME="${smoke}/state"
    TMPDIR="${smoke}/tmp" PATH="/usr/bin:/bin")
lint_out=""
if ! lint_out="$(timeout 120 "${env_common[@]}" /usr/bin/voicegod \
        -config "${cfgdir}/voicego.toml" -lint 2>&1)"; then
    printf '%s\n' "${lint_out}" | sed 's/^/arch:   /' >&2
    die "voicegod -lint failed with packaged config"
fi
note "ok: voicegod -lint passed with packaged config"

note "== smoke: isolated null-sink daemon + SSIP probe =="
cfg="${cfgdir}/voicego.toml"
sock="${smoke}/v.sock"
sed -E -i "s|^([[:space:]]*path[[:space:]]*=[[:space:]]*)\"[^\"]*voicego\\.sock\"|\\1\"${sock}\"|" "${cfg}"
grep -qF "\"${sock}\"" "${cfg}" || die "could not rewrite UNIX socket path in ${cfg}"
sed -E -i 's|^([[:space:]]*output_module[[:space:]]*=[[:space:]]*)"[^"]*"|\1"null"|' "${cfg}"
sed -E -i 's#^([[:space:]]*(pprof_addr|metrics_addr)[[:space:]]*=[[:space:]]*)"[^"]*"#\1""#' "${cfg}"
if ! grep -R -Eq '^[[:space:]]*name[[:space:]]*=[[:space:]]*"null"' "${cfgdir}"; then
    mkdir -p "${cfgdir}/outputs"
    printf 'name = "null"\n' > "${cfgdir}/outputs/smoke-null.toml"
    printf '\n[[include.output]]\npath = "%s"\n' "${cfgdir}/outputs/smoke-null.toml" >> "${cfg}"
fi

log="${smoke}/voicegod.log"
setsid "${env_common[@]}" /usr/bin/voicegod -config "${cfg}" -shutdown-grace 3s >"${log}" 2>&1 &
launch_pid=$!
smoke_pgid="${launch_pid}"
daemon_pid=""
deadline=$(( $(date +%s) + 30 ))
while [ "$(date +%s)" -lt "${deadline}" ]; do
    if [ -S "${sock}" ]; then
        daemon_pid="$(sed -n '/msg="voicegod: ready"/{s/.*[[:space:]]pid=\([0-9][0-9]*\).*/\1/p;q}' "${log}")"
        [ -n "${daemon_pid}" ] && break
    fi
    if ! kill -0 "${launch_pid}" 2>/dev/null; then
        daemon_pid="$(sed -n '/msg="voicegod: ready"/{s/.*[[:space:]]pid=\([0-9][0-9]*\).*/\1/p;q}' "${log}")"
        [ -n "${daemon_pid}" ] && break
        sleep 0.2
        if ! kill -0 "${launch_pid}" 2>/dev/null; then
            sed 's/^/arch:   /' "${log}" >&2 || true
            die "isolated daemon exited before READY"
        fi
    fi
    sleep 0.1
done
if [ -z "${daemon_pid}" ]; then
    sed 's/^/arch:   /' "${log}" >&2 || true
    die "isolated daemon did not reach READY within 30s"
fi
exe_link="$(readlink -f "/proc/${daemon_pid}/exe" 2>/dev/null || true)"
expected_exe="$(readlink -f /usr/bin/voicegod)"
[ "${exe_link}" = "${expected_exe}" ] || \
    die "isolated daemon pid ${daemon_pid} exe=${exe_link:-<gone>} is not ${expected_exe}; refusing to signal it"

reply="${smoke}/reply.txt"
{ printf 'HELLO\r\n'; sleep 0.2; printf 'X-CAPABILITIES\r\n'; sleep 0.2; } | \
    timeout 5 nc -N -U "${sock}" >"${reply}" 2>"${smoke}/nc.err" || true
if ! grep -qE '^200( |$)' "${reply}"; then
    sed 's/^/arch:   /' "${reply}" >&2 || true
    sed 's/^/arch:   /' "${smoke}/nc.err" >&2 || true
    sed 's/^/arch:   /' "${log}" >&2 || true
    die "SSIP probe: HELLO did not return 200"
fi
if ! grep -qF -- "281-version: ${actual_version}" "${reply}"; then
    sed 's/^/arch:   /' "${reply}" >&2 || true
    sed 's/^/arch:   /' "${log}" >&2 || true
    die "SSIP probe: X-CAPABILITIES missing version ${actual_version}"
fi
note "ok: isolated daemon ready (pid ${daemon_pid}) and X-CAPABILITIES reports ${actual_version}"

smoke_cleanup
trap - EXIT
if [ -f "${log}" ] && grep -qi 'panic\|fatal' "${log}"; then
    warn "daemon log contains panic/fatal lines (see ${log})"
fi
note "SMOKE PASSED"
note "done: ${OUT}/${pkgname}"
