#!/bin/bash
# build_rpm_pkg.sh — build the voicego RPM package from a release payload and
# run an install/smoke test.
#
# Intended to run inside a pinned Fedora container (see
# .github/workflows/release.yml and packaging/rpm/README.md); the package
# itself installs on Fedora/RHEL-family systems. It can also be used on an RPM
# host with rpm-build for `--skip-smoke` builds; the dnf install smoke test
# refuses to run outside a container unless VOICEGO_RPM_ALLOW_HOST_SMOKE=1 is
# set, so a live system is never modified.
#
# What it does:
#   1. Extracts/reads the release payload (usr/, etc/) and validates its
#      layout (voicegod, voicego CLI, core metadata, core engine plugin,
#      configs, units, docs).
#   2. Generates voicego.spec from voicego.spec.in (RPM Version with hyphens
#      normalized to dots, `%config(noreplace)` for every file under
#      /etc/voicego, generated %files manifest).
#   3. Builds voicego[-upx]-<ver>-<rel>.<arch>.rpm with rpmbuild as a
#      non-root builder (no sources, no network, no stripping/debuginfo, so
#      payload bytes/modes are preserved verbatim; UPX-packed binaries are
#      never modified).
#   4. Writes the .sha256 sidecar and merges the checksum into SHA256SUMS.
#   5. Optionally smoke-tests the package in the same container: dnf install
#      runtime deps, metadata/file-list/config checks, packing-state
#      verification (default=unpacked, upx=packed), voicegod/voicego version,
#      linkage invariant (no TTS / no hard libpipewire) and voicegod -lint.
#
# Variants: --variant default|upx (default: default). The upx variant builds
# package voicego-upx (Provides/Conflicts/Obsoletes voicego) from the -upx
# tarball or stage; the default package voicego conflicts voicego-upx.
# build-info.txt variant=/upx= lines must agree when present.
#
# Usage:
#   build_rpm_pkg.sh --tarball FILE --version VER --out DIR [options]
#   build_rpm_pkg.sh --stage DIR --version VER --out DIR [options]
#
# Options:
#   --stage DIR              staged FHS rootfs containing usr/ and etc/
#   --tarball FILE           release tarball voicego-<ver>-linux-amd64[-upx].tar.gz
#   --version VER            release version (leading v/voicego- stripped)
#   --arch ARCH              x86_64 (default; amd64 maps to x86_64) or aarch64
#   --variant default|upx    release variant (default: default)
#   --out DIR                output directory for package/.sha256/SHA256SUMS
#   --work DIR               scratch directory (default: mktemp -d)
#   --release N              RPM Release (default 1)
#   --checksum-base FILE     existing SHA256SUMS to merge into out/SHA256SUMS
#   --allow-missing-engines  local dry-run only: tolerate missing engine binaries
#   --require-plugin         fail if release plugin assets are absent
#                            (/usr/bin/voicego-plugin, /usr/bin/voicego CLI,
#                            core engine metadata)
#   --skip-smoke             build the package only (no dnf install smoke)
#   -h, --help               show this help
#
# Environment:
#   VOICEGO_RPM_ALLOW_HOST_SMOKE
#                               1 allows the destructive dnf smoke on a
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
    echo "rpm: error: $*" >&2
    exit 1
}
warn() {
    echo "rpm: warning: $*" >&2
}
note() {
    echo "rpm: $*"
}

STAGE=""
TARBALL=""
VERSION=""
ARCH="x86_64"
VARIANT="default"
OUT=""
WORK=""
RPMREL="1"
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
        --release) RPMREL="${2:?--release needs a value}"; shift 2 ;;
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
    WORK="$(mktemp -d "${TMPDIR:-/tmp}/voicego-rpm.XXXXXX")"
else
    WORK="$(resolve_abs "${WORK}")"
    mkdir -p "${WORK}"
    WORK="$(cd "${WORK}" && pwd)"
fi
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
# RPM Version cannot contain a hyphen (it separates Version and Release); use
# the same hyphen-to-dot normalization as the Arch pkgver.
RPMVERSION="${VERSION//-/.}"
if ! [[ "${RPMVERSION}" =~ ^[0-9][A-Za-z0-9._+~]*$ ]]; then
    die "cannot map version '${VERSION}' to a valid RPM version (got '${RPMVERSION}'; allowed: starts with a digit, alphanumerics, '.', '_', '+', '~', hyphen normalized to '.')"
fi
[[ "${RPMREL}" =~ ^[1-9][0-9]*$ ]] || die "invalid --release '${RPMREL}' (positive integer required)"

case "${ARCH}" in
    x86_64|amd64) ARCH="x86_64"; ARTIFACT_ARCH="amd64" ;;
    aarch64|arm64) ARCH="aarch64"; ARTIFACT_ARCH="arm64" ;;
    *) die "unsupported --arch '${ARCH}' (supported: x86_64/amd64, aarch64/arm64)" ;;
esac

VARIANT_SUFFIX=""
PKG_NAME="voicego"
PKG_DESC="SSIP-compatible speech server (speech-dispatcher protocol)"
PKG_RELATIONS="Conflicts: voicego-upx"
if [ "${VARIANT}" = "upx" ]; then
    VARIANT_SUFFIX="-upx"
    PKG_NAME="voicego-upx"
    PKG_DESC="SSIP-compatible speech server (UPX-packed variant)"
    PKG_RELATIONS="$(printf 'Provides: voicego = %%{version}-%%{release}\nConflicts: voicego\nObsoletes: voicego <= %%{version}-%%{release}')"
fi
MAINTAINER="${MAINTAINER:-VoiceGo Maintainers <maintainers@voicego.invalid>}"

for tool in tar sha256sum install sed awk grep find rpmbuild rpm; do
    command -v "${tool}" >/dev/null 2>&1 || die "required tool not found: ${tool}"
done
[ -f "${SCRIPT_DIR}/voicego.spec.in" ] || die "missing ${SCRIPT_DIR}/voicego.spec.in"

note "version=${VERSION} rpmversion=${RPMVERSION} release=${RPMREL} arch=${ARCH} variant=${VARIANT}"
note "work=${WORK} out=${OUT}"

# --- extract/validate payload ----------------------------------------------
if [ -n "${TARBALL}" ]; then
    tar_list="${WORK}/tar-list.txt"
    tar -tzf "${TARBALL}" > "${tar_list}" || die "tar -tzf failed: ${TARBALL}"
    if grep -Eq '(^/|(^|/)\.\.(/|$))' "${tar_list}"; then
        die "tar archive contains unsafe paths: ${TARBALL}"
    fi
    extract_dir="${WORK}/extract"
    rm -rf "${extract_dir}"
    mkdir -p "${extract_dir}"
    tar -xzf "${TARBALL}" -C "${extract_dir}" || die "tar extraction failed: ${TARBALL}"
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

# Copy only the FHS payload (usr/ and etc/) into the build directory.
rpmtop="${WORK}/rpmbuild"
rm -rf "${rpmtop}"
mkdir -p "${rpmtop}/SPECS" "${rpmtop}/SOURCES/payload" \
    "${rpmtop}/BUILD" "${rpmtop}/RPMS" "${rpmtop}/SRPMS"
cp -a "${STAGE}/usr" "${STAGE}/etc" "${rpmtop}/SOURCES/payload/"
PAYLOAD="${rpmtop}/SOURCES/payload"

# Config list: every file under /etc/voicego (relative, sorted, no leading /).
mapfile -t config_files < <(cd "${PAYLOAD}" && find etc/voicego -type f -print | LC_ALL=C sort)
[ "${#config_files[@]}" -gt 0 ] || die "payload has no files under etc/voicego"

if [ -z "${SOURCE_DATE_EPOCH:-}" ]; then
    if [ -n "${TARBALL}" ]; then
        SOURCE_DATE_EPOCH="$(stat -c %Y "${TARBALL}")"
    else
        SOURCE_DATE_EPOCH="$(stat -c %Y "${STAGE}")"
    fi
fi
export SOURCE_DATE_EPOCH

# --- generate %files manifest ----------------------------------------------
dir_entries=""
while IFS= read -r d; do
    [ -n "${d}" ] || continue
    # Own only application-specific directories; shared parents (/etc,
    # /usr/lib/systemd/user, ...) belong to the base filesystem/systemd
    # packages and listing them makes RPM transactions conflict with them.
    case "${d}" in
        etc/voicego|etc/voicego/*|usr/libexec/voicego|usr/libexec/voicego/*|usr/share/voicego|usr/share/voicego/*|usr/share/doc/voicego|usr/share/doc/voicego/*) ;;
        *) continue ;;
    esac
    case "${d}" in
        *[!A-Za-z0-9._+/-]*) die "unsupported character in payload directory: ${d}" ;;
    esac
    dir_entries="${dir_entries}%dir /${d}"$'\n'
done < <(cd "${PAYLOAD}" && find etc usr -type d -print | LC_ALL=C sort)

file_entries=""
while IFS= read -r f; do
    [ -n "${f}" ] || continue
    case "${f}" in
        *[!A-Za-z0-9._+/-]*) die "unsupported character in payload path: ${f}" ;;
    esac
    case "${f}" in
        etc/voicego/*) file_entries="${file_entries}%config(noreplace) /${f}"$'\n' ;;
        *) file_entries="${file_entries}/${f}"$'\n' ;;
    esac
done < <(cd "${PAYLOAD}" && find etc usr -type f -print | LC_ALL=C sort)

rpm_files="${dir_entries}${file_entries}"
rpm_files="${rpm_files%$'\n'}"
[ -n "${rpm_files}" ] || die "generated %files manifest is empty"

changelog_date="$(LC_ALL=C date -u -d "@${SOURCE_DATE_EPOCH}" '+%a %b %d %Y')" || \
    die "cannot format changelog date from SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH}"
spec="${rpmtop}/SPECS/${PKG_NAME}.spec"
RPM_RELATIONS="${PKG_RELATIONS}" RPM_FILES="${rpm_files}" \
    awk -v pkgname="${PKG_NAME}" -v pkgdesc="${PKG_DESC}" \
        -v rpmversion="${RPMVERSION}" -v rpmrel="${RPMREL}" \
        -v rpmarch="${ARCH}" -v maintainer="${MAINTAINER}" \
        -v variant="${VARIANT}" -v changelog_date="${changelog_date}" '
    $0 == "@PKGRELATIONS@" {
        if (ENVIRON["RPM_RELATIONS"] != "") print ENVIRON["RPM_RELATIONS"]
        next
    }
    $0 == "@RPM_FILES@" {
        print ENVIRON["RPM_FILES"]
        next
    }
    {
        gsub(/@PKGNAME@/, pkgname)
        gsub(/@PKGDESC@/, pkgdesc)
        gsub(/@RPMVERSION@/, rpmversion)
        gsub(/@RPMREL@/, rpmrel)
        gsub(/@ARCH@/, rpmarch)
        gsub(/@MAINTAINER@/, maintainer)
        gsub(/@VARIANT@/, variant)
        gsub(/@CHANGELOG_DATE@/, changelog_date)
        print
    }' "${SCRIPT_DIR}/voicego.spec.in" > "${spec}"
if grep -Eq '@[A-Z_]+@' "${spec}"; then
    die "unsubstituted placeholder left in generated spec"
fi

# --- rpmbuild as non-root builder -------------------------------------------
if [ "$(id -u)" -eq 0 ]; then
    builder="builder"
    if ! id -u "${builder}" >/dev/null 2>&1; then
        useradd -m -s /bin/bash "${builder}"
    fi
    builder_home="$(getent passwd "${builder}" | cut -d: -f6)"
    [ -n "${builder_home}" ] || builder_home="/home/${builder}"
    chown -R "${builder}:${builder}" "${rpmtop}"
    rpmbuild_cmd="umask 022; cd $(printf '%q' "${rpmtop}") && env SOURCE_DATE_EPOCH=$(printf '%q' "${SOURCE_DATE_EPOCH}") HOME=$(printf '%q' "${builder_home}") rpmbuild -bb --target $(printf '%q' "${ARCH}") --define $(printf '%q' "_topdir ${rpmtop}") $(printf '%q' "${spec}")"
    note "running rpmbuild as ${builder}"
    su - "${builder}" -c "${rpmbuild_cmd}"
else
    if [ "${SKIP_SMOKE}" -eq 0 ]; then
        die "smoke test requires root (run inside a Fedora/RPM container) or pass --skip-smoke"
    fi
    note "running rpmbuild as $(id -un)"
    (cd "${rpmtop}" && env SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH}" \
        rpmbuild -bb --target "${ARCH}" --define "_topdir ${rpmtop}" "${spec}")
fi

expected_pkg="${PKG_NAME}-${RPMVERSION}-${RPMREL}.${ARCH}.rpm"
pkgfile="${rpmtop}/RPMS/${ARCH}/${expected_pkg}"
if [ ! -f "${pkgfile}" ]; then
    pkgfile="$(find "${rpmtop}/RPMS" -type f -name "${PKG_NAME}-*.rpm" -print -quit 2>/dev/null || true)"
fi
[ -n "${pkgfile}" ] && [ -f "${pkgfile}" ] || die "rpmbuild produced no package file under ${rpmtop}/RPMS"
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
LC_ALL=C sort -k2 "${sums_tmp}" > "${OUT}/SHA256SUMS"
rm -f "${sums_tmp}"
note "updated checksums: ${OUT}/${pkgname}.sha256, ${OUT}/SHA256SUMS"

# --- package metadata/file-list assertions ---------------------------------
rpm_qf() {
    local fmt=$1 file=$2
    rpm -qp --qf "${fmt}" "${file}" 2>/dev/null
}
rpm_has_cap() {
    printf '%s\n' "$1" | awk -v cap="$2" '
        NF >= 1 {
            name = $1
            sub(/\(.*/, "", name)
            if (name == cap) found = 1
        }
        END { exit found ? 0 : 1 }'
}
meta_name="$(rpm_qf '%{NAME}' "${OUT}/${pkgname}")" || die "rpm -qp --qf NAME failed on ${pkgname}"
meta_version="$(rpm_qf '%{VERSION}' "${OUT}/${pkgname}")" || die "rpm -qp --qf VERSION failed on ${pkgname}"
meta_release="$(rpm_qf '%{RELEASE}' "${OUT}/${pkgname}")" || die "rpm -qp --qf RELEASE failed on ${pkgname}"
meta_arch="$(rpm_qf '%{ARCH}' "${OUT}/${pkgname}")" || die "rpm -qp --qf ARCH failed on ${pkgname}"
meta_summary="$(rpm_qf '%{SUMMARY}' "${OUT}/${pkgname}")" || die "rpm -qp --qf SUMMARY failed on ${pkgname}"
[ "${meta_name}" = "${PKG_NAME}" ] || die "package Name '${meta_name}' != '${PKG_NAME}'"
[ "${meta_version}" = "${RPMVERSION}" ] || die "package Version '${meta_version}' != '${RPMVERSION}'"
[ "${meta_release}" = "${RPMREL}" ] || die "package Release '${meta_release}' != '${RPMREL}'"
[ "${meta_arch}" = "${ARCH}" ] || die "package Architecture '${meta_arch}' != '${ARCH}'"
[ "${meta_summary}" = "${PKG_DESC}" ] || die "package Summary '${meta_summary}' != '${PKG_DESC}'"

meta_provides="$(rpm -qp --provides "${OUT}/${pkgname}" 2>/dev/null || true)"
meta_conflicts="$(rpm -qp --conflicts "${OUT}/${pkgname}" 2>/dev/null || true)"
meta_obsoletes="$(rpm -qp --obsoletes "${OUT}/${pkgname}" 2>/dev/null || true)"
if [ "${VARIANT}" = "upx" ]; then
    rpm_has_cap "${meta_provides}" voicego || \
        die "voicego-upx package must Provides: voicego (got '${meta_provides:-<empty>}')"
    rpm_has_cap "${meta_conflicts}" voicego || \
        die "voicego-upx package must Conflicts: voicego (got '${meta_conflicts:-<empty>}')"
    rpm_has_cap "${meta_obsoletes}" voicego || \
        die "voicego-upx package must Obsoletes: voicego (got '${meta_obsoletes:-<empty>}')"
else
    rpm_has_cap "${meta_conflicts}" voicego-upx || \
        die "voicego package must Conflicts: voicego-upx (got '${meta_conflicts:-<empty>}')"
fi

rpm_files_out="$(rpm -qlp "${OUT}/${pkgname}" 2>/dev/null | LC_ALL=C sort)" || die "rpm -qlp failed on ${pkgname}"
[ -n "${rpm_files_out}" ] || die "rpm -qlp returned no file list for ${pkgname}"
pkg_has_file() {
    printf '%s\n' "${rpm_files_out}" | grep -qxF -- "$1"
}
for p in /usr/bin/voicegod /etc/voicego/voicego.toml \
         /etc/voicego/outputs/pipewire.toml \
         /usr/lib/systemd/user/voicegod.service /usr/lib/systemd/user/voicegod.socket \
         /usr/share/doc/voicego/INSTALL.md /usr/share/doc/voicego/LICENSE \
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
done < <(cd "${PAYLOAD}" && find etc/voicego usr -type f -print | LC_ALL=C sort)

rpm_configs="$(rpm -qcp "${OUT}/${pkgname}" 2>/dev/null | LC_ALL=C sort)" || die "rpm -qcp failed on ${pkgname}"
expected_configs="$(printf '%s\n' "${config_files[@]}" | LC_ALL=C sort | sed 's|^|/|')"
[ "${rpm_configs}" = "${expected_configs}" ] || {
    printf 'rpm: expected config files:\n%s\n' "${expected_configs}" >&2
    printf 'rpm: actual config files:\n%s\n' "${rpm_configs}" >&2
    die "package config file list does not match etc/voicego payload"
}
note "metadata ok: Name=${PKG_NAME} Version=${RPMVERSION}-${RPMREL} Architecture=${ARCH} configs=$(printf '%s\n' "${config_files[@]}" | wc -l | tr -d ' ') files=$(printf '%s\n' "${rpm_files_out}" | wc -l | tr -d ' ')"

# --- smoke test -------------------------------------------------------------
if [ "${SKIP_SMOKE}" -eq 1 ]; then
    note "SKIP: install/smoke test (--skip-smoke)"
    note "done: ${OUT}/${pkgname}"
    exit 0
fi

[ "$(id -u)" -eq 0 ] || die "smoke test requires root"
if [ ! -e /.dockerenv ] && [ ! -e /run/.containerenv ] && \
   [ "${VOICEGO_RPM_ALLOW_HOST_SMOKE:-0}" != "1" ]; then
    die "refusing to run dnf install smoke outside a container (use --skip-smoke or run in a pinned Fedora container)"
fi

smoke="${WORK}/smoke"
rm -rf "${smoke}"
mkdir -p "${smoke}/home" "${smoke}/xdg-config" "${smoke}/run" "${smoke}/state" "${smoke}/tmp" "${smoke}/config"
chmod 0700 "${smoke}/run"

note "== smoke: dnf install runtime dependencies and package =="
command -v dnf >/dev/null 2>&1 || die "dnf not found (needed for the install smoke test)"
smoke_deps=(espeak-ng jack-audio-connection-kit alsa-lib libsamplerate upx)
# The official Fedora container image sets `tsflags=nodocs` in
# /etc/dnf/dnf.conf, which makes rpm skip every %doc file (including
# /usr/share/doc/voicego/*). The package payload must match the .deb/Arch
# payload, so override tsflags for the smoke transaction and verify every
# packaged file is installed.
dnf install -y --setopt=tsflags= --setopt=install_weak_deps=False "${OUT}/${pkgname}" "${smoke_deps[@]}"
rpm -q "${PKG_NAME}" >/dev/null 2>&1 || die "rpm -q ${PKG_NAME} failed after install"
command -v upx >/dev/null 2>&1 || die "upx not found after installing smoke dependencies"
command -v ldd >/dev/null 2>&1 || die "ldd not found (needed for linkage verification)"
for dep in "${smoke_deps[@]}"; do
    rpm -q "${dep}" >/dev/null 2>&1 || die "smoke dependency not installed: ${dep}"
done

note "== smoke: installed layout =="
for p in /usr/bin/voicegod /etc/voicego/voicego.toml \
         /etc/voicego/engines/espeak-ng.toml \
         /etc/voicego/outputs/pipewire.toml \
         /usr/lib/systemd/user/voicegod.service /usr/lib/systemd/user/voicegod.socket \
         /usr/share/doc/voicego/INSTALL.md /usr/share/doc/voicego/LICENSE \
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
for f in "${config_files[@]}"; do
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
# Every packaged payload file (docs/examples/orca, configs, units, binaries,
# metadata) must land at the same absolute path (covers nodocs/NoExtract-like
# install filters too).
while IFS= read -r f; do
    [ -f "/${f}" ] || die "installed layout missing /${f}"
done < <(cd "${PAYLOAD}" && find usr etc -type f -print | LC_ALL=C sort)
installed_configs="$(rpm -qc "${PKG_NAME}" 2>/dev/null | LC_ALL=C sort)" || die "rpm -qc ${PKG_NAME} failed"
[ "${installed_configs}" = "${expected_configs}" ] || \
    die "installed package config file list does not match etc/voicego payload"
note "layout ok"

note "== smoke: packing state (variant=${VARIANT}) =="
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
            printf '%s\n' "${upx_err}" | sed 's/^/rpm:   /' >&2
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
        printf '%s\n' "${out}" | grep -iE -- "${re}" | sed 's/^/rpm:   /' >&2
        die "${label}: forbidden library match /${re}/"
    fi
}

vg_ldd="$(ldd_for /usr/bin/voicegod)"
assert_forbidden_absent "voicegod" "${vg_ldd}" 'libpipewire|espeak|rhvoice|sherpa|onnxruntime'
for re in 'libasound\.so' 'libjack\.so' 'libsamplerate\.so'; do
    printf '%s\n' "${vg_ldd}" | grep -Eq -- "${re}" || die "voicegod missing expected library /${re}/"
done
if printf '%s\n' "${vg_ldd}" | grep -q 'not found'; then
    printf '%s\n' "${vg_ldd}" | grep 'not found' | sed 's/^/rpm:   /' >&2
    die "voicegod has unresolved shared libraries"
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
                die "${label}: unresolved shared library: $(printf '%s\n' "${out}" | grep 'not found' | head -n1)"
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
    printf '%s\n' "${lint_out}" | sed 's/^/rpm:   /' >&2
    die "voicegod -lint failed with packaged config"
fi
note "ok: voicegod -lint passed with packaged config"

note "SMOKE PASSED"
note "done: ${OUT}/${pkgname}"
