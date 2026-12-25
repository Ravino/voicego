#!/bin/bash
# release_check.sh — verify release artifacts in an isolated temp prefix.
#
# Never touches live paths (~/.local/bin/voicegod, /etc/voicego, the running
# audio stack or the systemd user session). Everything is extracted and run
# under build/rc/; the isolated test daemon uses the null sink and a private
# UNIX socket.
#
# Checks per artifact (.tar.gz, .deb, or a stage directory):
#   - unpack and verify the staged file list (voicegod + voicego control/plugin
#     CLI + voicego-plugin developer CLI + core engine plugin espeak-ng + core
#     engine metadata share/voicego/engines/espeak-ng/plugin.json + packaged
#     configs incl. outputs/pipewire.toml + systemd units + docs/orca + plugin
#     docs and example sources + build-info.txt); tarballs must also carry
#     install.sh/INSTALL.md/LICENSE and .debs must have a consistent
#     control/conffiles set;
#   - source snapshot voicego-<version>-src.tar.gz: required next to release
#     tarballs/.debs (or passed explicitly), extracted into an isolated temp
#     dir, checked for safe single-prefix archive paths and required source
#     files (go.mod, packaging/arch PKGBUILD.in + AUR template + install
#     scripts with bash -n and placeholder/backup consistency, configs/release,
#     packaging/metadata/espeak-ng/plugin.json, examples/external-engine,
#     examples/engines.d/espeak.toml, plugin docs, classic espeak template and
#     the classic plugin bundle wrapper scripts/build_espeak_plugin_bundle.py
#     with a syntax/schema/template cross-check), and (when Go is available)
#     built offline with GOPROXY=off: voicegod + voicego CLI + voicego-plugin,
#     the external example module against the extracted snapshot, and
#     `voicego-plugin check` on it. Offline builds need a warm Go module cache
#     (the snapshot has no vendored modules);
#   - `voicegod -version` (runtime version + embedded debug.ReadBuildInfo on
#     the possibly UPX-packed binary), `voicego version` / `--help` /
#     `--json version`, `voicego-plugin --help`, validation of the packaged
#     core engine metadata (schema 1, engine espeak-ng, config_schema covers the
#     active espeak-ng template keys), and (when Go is available) an offline
#     build of the packaged examples/external-engine source against the
#     extracted source snapshot (or this checkout when no snapshot is
#     available for a stage dir / RELEASE_CHECK_SOURCE=0) + packaged
#     `voicego-plugin check` (defaults and hello.toml); packaged examples and
#     core metadata must match the source snapshot;
#   - UPX packing-state check derived from build-info variant= (fallback:
#     upx= for legacy artifacts): variant=upx requires `upx -t` to pass on
#     voicegod, the voicego CLI, voicego-plugin and every built engine;
#     variant=default requires `upx -t` to fail on all of them. Variant suffix
#     / package name must agree with build-info; missing `upx` is fatal unless
#     UPX_CHECK=0; `UPX_CHECK=1` or unset enforces the variant state;
#   - linkage invariant via scripts/verify_ldd.sh stage mode (UPX binaries are
#     decompressed to a scratch copy for ldd; no hard libpipewire/TTS libs in
#     voicegod, voicego CLI or voicego-plugin; the core engine links only its
#     own TTS library);
#   - for tarballs: a per-user install.sh smoke test into a scratch prefix
#     (path rewrite, units, CLI/metadata/plugin/docs/config install, CLI
#     version, idempotent reinstall, installed -lint, uninstall,
#     --purge-config);
#   - packaged config copied/rewritten into the isolated prefix and run through
#     `voicegod -lint` (no audio, no socket bind);
#   - isolated daemon start with the packaged config switched to the null sink
#     and a private socket; verify X-CAPABILITIES version, X-ENGINES default
#     marker, GET OUTPUT_MODULE, and a SPEAK completion (unless
#     RELEASE_CHECK_SPEAK=0), then shut the daemon down cleanly;
#   - SHA-256 checksum generation/verification (<artifact>.sha256 and
#     SHA256SUMS).
#
# Usage:
#   scripts/release_check.sh [artifact-or-stage ...]
#   scripts/release_check.sh            # newest default build/release tar.gz
#   scripts/release_check.sh --help
#
# Artifacts: .tar.gz, .deb, stage directory, or voicego-*-src.tar.gz (explicit
# source-snapshot verification). Release tarballs/.debs also look for the
# sibling voicego-<version>-src.tar.gz next to the artifact. No-argument
# autodetection picks a default (non-UPX) tarball only; pass explicit paths
# (or multiple artifacts) to check the upx variant.
#
# Environment:
#   ALLOW_MISSING_ENGINES  1 = accept artifacts built with
#                          ALLOW_MISSING_ENGINES=1 (local dry-run; missing
#                          engines are reported as SKIP); release/CI leaves 0
#                          so the core engine (espeak-ng) is required.
#                          Optional classic espeak/RHVoice/piper per-user
#                          plugins are not part of the core artifact.
#   RELEASE_CHECK_SPEAK    1 (default) require the isolated SPEAK to complete;
#                          0 only probes control verbs.
#   RELEASE_CHECK_ROOT     scratch parent (default <repo>/build/rc; kept short
#                          for AF_UNIX socket path limits)
#   KEEP                   1 = keep the extracted prefix/logs for inspection
#                          (on success and on failure)
#   UPX_CHECK              1 or unset: enforce the packing state dictated by
#                          build-info variant= (default=unpacked, upx=packed);
#                          requires the upx tool on PATH. 0 = explicit local
#                          offline escape: skip UPX packing checks. CI never
#                          sets 0.
#   RELEASE_CHECK_SOURCE   1 (default) require and verify the source snapshot
#                          next to .tar.gz/.deb artifacts (and use its extracted
#                          tree for the packaged example build); 0 skip the
#                          snapshot requirement/check for ad-hoc binary-only
#                          inspection (uses this checkout for the example).
#   GO                     go command for snapshot/example builds (default go)
#
# Exit codes: 0 all checks passed, 1 check failure, 2 usage/tool error.
set -euo pipefail
unset LD_LIBRARY_PATH LD_PRELOAD LD_AUDIT 2>/dev/null || true

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
CALLER_PWD="${PWD}"

usage() {
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
}

case "${1:-}" in
    -h|--help)
        usage
        exit 0
        ;;
esac

ALLOW_MISSING_ENGINES="${ALLOW_MISSING_ENGINES:-0}"
case "${ALLOW_MISSING_ENGINES}" in 0|1) ;; *) echo "FATAL: ALLOW_MISSING_ENGINES must be 0 or 1" >&2; exit 2 ;; esac
RELEASE_CHECK_SPEAK="${RELEASE_CHECK_SPEAK:-1}"
case "${RELEASE_CHECK_SPEAK}" in 0|1) ;; *) echo "FATAL: RELEASE_CHECK_SPEAK must be 0 or 1" >&2; exit 2 ;; esac
KEEP="${KEEP:-0}"
case "${KEEP}" in 0|1) ;; *) echo "FATAL: KEEP must be 0 or 1" >&2; exit 2 ;; esac
if [ -n "${UPX_CHECK:-}" ]; then
    case "${UPX_CHECK}" in 0|1) ;; *) echo "FATAL: UPX_CHECK must be 0 or 1" >&2; exit 2 ;; esac
fi
RELEASE_CHECK_SOURCE="${RELEASE_CHECK_SOURCE:-1}"
case "${RELEASE_CHECK_SOURCE}" in 0|1) ;; *) echo "FATAL: RELEASE_CHECK_SOURCE must be 0 or 1" >&2; exit 2 ;; esac
GO_BIN="${GO:-go}"
RC_ROOT="${RELEASE_CHECK_ROOT:-${REPO}/build/rc}"
case "${RC_ROOT}" in
    /*) ;;
    *) RC_ROOT="${CALLER_PWD}/${RC_ROOT}" ;;
esac
mkdir -p "${RC_ROOT}"

if [ "$#" -eq 0 ]; then
    shopt -s nullglob
    all_cands=("${REPO}"/build/release/voicego-*-linux-*.tar.gz)
    shopt -u nullglob
    cands=()
    for c in "${all_cands[@]}"; do
        case "${c}" in
            *-upx.tar.gz) ;;
            *) cands+=("${c}") ;;
        esac
    done
    if [ "${#cands[@]}" -eq 0 ]; then
        if [ "${#all_cands[@]}" -gt 0 ]; then
            echo "FATAL: no default tarball found (only -upx artifacts exist); pass artifacts explicitly" >&2
        else
            echo "FATAL: no artifact given and no build/release/voicego-*-linux-*.tar.gz found" >&2
        fi
        exit 2
    fi
    artifact="${cands[0]}"
    for c in "${cands[@]}"; do
        if [ "${c}" -nt "${artifact}" ]; then artifact="${c}"; fi
    done
    set -- "${artifact}"
fi

for arg in "$@"; do
    case "${arg}" in
        -*) echo "FATAL: unknown option: ${arg} (see --help)" >&2; exit 2 ;;
    esac
    if [ ! -e "${arg}" ]; then
        echo "FATAL: artifact not found: ${arg}" >&2
        exit 2
    fi
done

ENGINES=(espeak-ng)
daemon_pid=""
launch_pid=""
work=""
src_cache=""
SRC_LAST_ROOT=""
declare -A SRC_ROOT_BY_PATH=()
declare -A SRC_BY_VERSION=()
declare -A CHECKSUM_DONE=()

# Remember explicitly passed source snapshots by version so a binary artifact
# can verify against a snapshot located outside its own directory.
for _arg in "$@"; do
    case "${_arg}" in
        /*) _abs="${_arg}" ;;
        *) _abs="${CALLER_PWD}/${_arg}" ;;
    esac
    _base="$(basename -- "${_abs}")"
    case "${_base}" in
        voicego-*-src.tar.gz)
            _ver="${_base#voicego-}"
            _ver="${_ver%-src.tar.gz}"
            SRC_BY_VERSION["${_ver}"]="${_abs}"
            ;;
    esac
done
unset _arg _abs _base _ver

# run_pgid <pid>: process group id of pid, or <pid> for the setsid session
# leader (covers the case where the leader exited but plugin children remain
# in its process group).
run_pgid() {
    local pid=$1 pgid=""
    pgid="$(ps -o pgid= -p "${pid}" 2>/dev/null | tr -d ' ' || true)"
    if [ -z "${pgid}" ] && [ "${pid}" = "${launch_pid}" ]; then
        pgid="${pid}"
    fi
    printf '%s' "${pgid}"
}

target_alive() {
    local pid=$1 pgid=$2
    [ -d "/proc/${pid}" ] && return 0
    if [ -n "${pgid}" ] && [ "${pgid}" = "${pid}" ] && kill -0 -- "-${pid}" 2>/dev/null; then
        return 0
    fi
    return 1
}

signal_target() {
    local sig=$1 pid=$2 pgid=$3
    if [ -n "${pgid}" ] && [ "${pgid}" = "${pid}" ]; then
        kill -"${sig}" -- "-${pid}" 2>/dev/null || true
    else
        kill -"${sig}" "${pid}" 2>/dev/null || true
    fi
}

# stop_daemon terminates the isolated test daemon and its process group. It
# works even when the READY line (daemon_pid) was never observed: launch_pid is
# recorded immediately after setsid, so a hung boot cannot leak the process.
stop_daemon() {
    local targets=()
    if [ -n "${daemon_pid}" ]; then targets+=("${daemon_pid}"); fi
    if [ -n "${launch_pid}" ] && [ "${launch_pid}" != "${daemon_pid}" ]; then
        targets+=("${launch_pid}")
    fi
    if [ "${#targets[@]}" -eq 0 ]; then
        daemon_pid=""
        launch_pid=""
        return 0
    fi
    local target pgid i alive
    for target in "${targets[@]}"; do
        pgid="$(run_pgid "${target}")"
        if target_alive "${target}" "${pgid}"; then
            signal_target TERM "${target}" "${pgid}"
        fi
    done
    for i in $(seq 1 100); do
        alive=0
        for target in "${targets[@]}"; do
            pgid="$(run_pgid "${target}")"
            if target_alive "${target}" "${pgid}"; then alive=1; fi
        done
        [ "${alive}" -eq 0 ] && break
        sleep 0.1
    done
    if [ "${alive}" -eq 1 ]; then
        for target in "${targets[@]}"; do
            pgid="$(run_pgid "${target}")"
            if target_alive "${target}" "${pgid}"; then
                signal_target KILL "${target}" "${pgid}"
            fi
        done
        for i in $(seq 1 20); do
            alive=0
            for target in "${targets[@]}"; do
                pgid="$(run_pgid "${target}")"
                if target_alive "${target}" "${pgid}"; then alive=1; fi
            done
            [ "${alive}" -eq 0 ] && break
            sleep 0.1
        done
    fi
    if [ -n "${launch_pid}" ]; then
        wait "${launch_pid}" 2>/dev/null || true
    fi
    daemon_pid=""
    launch_pid=""
}
cleanup() {
    local rc=$?
    stop_daemon || true
    if [ -n "${work}" ] && [ -d "${work}" ]; then
        if [ "${KEEP}" = "1" ]; then
            echo "note: kept release-check prefix: ${work}" >&2
        else
            rm -rf -- "${work}"
        fi
    fi
    if [ -n "${src_cache}" ] && [ -d "${src_cache}" ]; then
        if [ "${KEEP}" = "1" ]; then
            echo "note: kept source-snapshot prefix: ${src_cache}" >&2
        else
            rm -rf -- "${src_cache}"
        fi
    fi
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

die() {
    echo "FAIL: $*" >&2
    exit 1
}

# deb_field_has_package FIELD PKG — true when a Debian relationship field
# lists PKG as one of its comma-separated alternatives (version constraints
# and architecture qualifiers ignored).
deb_field_has_package() {
    local field="$1" want="$2"
    printf '%s\n' "${field}" | tr ',' '\n' | awk 'NF { print $1 }' | grep -qxF -- "${want}"
}

# check_checksums FILE — verify an existing <file>.sha256 sidecar and
# SHA256SUMS entry, creating them when absent (shared by binary artifacts and
# source snapshots; each path is checked once per invocation).
check_checksums() {
    local artifact="$1"
    [ -f "${artifact}" ] || return 0
    local key artifact_dir base hash sha_file sums existing tmp
    key="$(readlink -f "${artifact}" 2>/dev/null || printf '%s' "${artifact}")"
    if [ -n "${CHECKSUM_DONE[${key}]:-}" ]; then
        return 0
    fi
    artifact_dir="$(cd "$(dirname "${artifact}")" && pwd)"
    base="$(basename "${artifact}")"
    hash="$(sha256sum "${artifact}" | awk '{print $1}')"
    sha_file="${artifact}.sha256"
    if [ -f "${sha_file}" ]; then
        existing="$(awk '{print $1}' "${sha_file}" | head -n 1)"
        [ "${existing}" = "${hash}" ] || die "checksum mismatch in ${sha_file}: ${existing} != ${hash}"
    else
        tmp="${sha_file}.tmp.$$"
        printf '%s  %s\n' "${hash}" "${base}" > "${tmp}"
        mv -- "${tmp}" "${sha_file}"
    fi
    sums="${artifact_dir}/SHA256SUMS"
    if [ -f "${sums}" ]; then
        existing="$(awk -v f="${base}" '$2==f {print $1}' "${sums}" | head -n 1)"
        if [ -n "${existing}" ]; then
            [ "${existing}" = "${hash}" ] || die "checksum mismatch in ${sums} for ${base}: ${existing} != ${hash}"
        else
            tmp="${sums}.tmp.$$"
            (grep -vE "[[:space:]]${base}$" "${sums}" || true; printf '%s  %s\n' "${hash}" "${base}") | LC_ALL=C sort -k2 > "${tmp}"
            mv -- "${tmp}" "${sums}"
        fi
    else
        printf '%s  %s\n' "${hash}" "${base}" > "${sums}"
    fi
    CHECKSUM_DONE["${key}"]=1
    echo "ok:   sha256 ${hash}  ${base}"
}

# find_source_snapshot ARTIFACT [BUILD_INFO_VERSION] — print the matching
# sibling (or explicitly passed) voicego-<version>-src.tar.gz path.
find_source_snapshot() {
    local artifact="$1" info_version="${2:-}"
    local dir base ver cand
    dir="$(cd "$(dirname "${artifact}")" && pwd)"
    base="$(basename "${artifact}")"
    ver="${info_version#voicego-}"
    ver="${ver#v}"
    if [ -z "${ver}" ]; then
        case "${base}" in
            voicego-*-src.tar.gz)
                ver="${base#voicego-}"
                ver="${ver%-src.tar.gz}"
                ;;
            voicego-*-linux-*.tar.gz)
                ver="${base#voicego-}"
                ver="${ver%-linux-*}"
                ;;
        esac
    fi
    if [ -n "${ver}" ]; then
        cand="${dir}/voicego-${ver}-src.tar.gz"
        if [ -f "${cand}" ]; then
            printf '%s' "${cand}"
            return 0
        fi
        if [ -n "${SRC_BY_VERSION[${ver}]:-}" ] && [ -f "${SRC_BY_VERSION[${ver}]}" ]; then
            printf '%s' "${SRC_BY_VERSION[${ver}]}"
            return 0
        fi
    fi
    return 1
}

# ensure_source_snapshot SRC_TARBALL — verify a source snapshot artifact once,
# extract it into an isolated temp dir, check contents/PKGBUILD/example, and
# build it offline when Go is available. Sets SRC_LAST_ROOT to the extracted
# snapshot root.
ensure_source_snapshot() {
    local src="$1"
    local key
    key="$(readlink -f "${src}" 2>/dev/null || printf '%s' "${src}")"
    if [ -n "${SRC_ROOT_BY_PATH[${key}]:-}" ]; then
        SRC_LAST_ROOT="${SRC_ROOT_BY_PATH[${key}]}"
        return 0
    fi
    [ -s "${src}" ] || die "source snapshot is missing or empty: ${src}"
    if [ -z "${src_cache}" ] || [ ! -d "${src_cache}" ]; then
        src_cache="$(mktemp -d "${RC_ROOT}/src.XXXXXX")"
    fi
    local dest
    dest="$(mktemp -d "${src_cache}/s.XXXXXX")"
    echo "== source snapshot: ${src} =="
    check_checksums "${src}"

    # --- safe extraction -----------------------------------------------------
    local tar_list="${dest}/tar-list.txt" first rootname
    tar -tzf "${src}" > "${tar_list}" || die "source snapshot tar -tzf failed: ${src}"
    [ -s "${tar_list}" ] || die "source snapshot archive is empty: ${src}"
    if grep -Eq '(^/|(^|/)\.\.(/|$))' "${tar_list}"; then
        die "source snapshot contains unsafe paths: ${src}"
    fi
    if tar -tvzf "${src}" | grep -Eq '^[lhcbp]'; then
        die "source snapshot contains non-regular file entries (symlink/hardlink/device): ${src}"
    fi
    first="$(sed -n '1p' "${tar_list}")"
    rootname="${first%%/*}"
    if [ -z "${rootname}" ] || [ "${rootname}" = "${first}" ]; then
        die "source snapshot must have a single top-level prefix directory (first entry: ${first})"
    fi
    if grep -Evq "^${rootname}(/|$)" "${tar_list}"; then
        die "source snapshot has entries outside top-level directory ${rootname}"
    fi
    case "${rootname}" in
        voicego-*) ;;
        *) die "source snapshot top-level directory is not voicego-<version>: ${rootname}" ;;
    esac
    local xroot="${dest}/root"
    mkdir -p "${xroot}"
    tar -xzf "${src}" -C "${xroot}" --no-same-owner --no-same-permissions || \
        die "source snapshot extraction failed: ${src}"
    local snap_root="${xroot}/${rootname}"
    [ -d "${snap_root}" ] || die "source snapshot missing extracted root ${rootname}"

    # --- required source tree content ---------------------------------------
    local rel missing=()
    for rel in \
        go.mod go.sum LICENSE \
        cmd/voicegod/main.go cmd/voicego/main.go cmd/voicego-plugin/main.go \
        cmd/voicego-engine-espeak/main.go \
        cmd/voicego-engine-espeak/espeak.example.toml \
        cmd/voicego-engine-espeak-ng/main.go \
        cmd/voicego-engine-rhvoice/main.go \
        cmd/voicego-engine-piper/main.go \
        examples/README.md \
        examples/engines.d/espeak.toml \
        examples/external-engine/go.mod \
        examples/external-engine/go.sum \
        examples/external-engine/main.go \
        examples/external-engine/hello.toml \
        examples/skeleton/main.go \
        examples/http_cloud/main.go \
        packaging/README.md \
        packaging/build_packages.sh \
        packaging/install.sh \
        packaging/metadata/espeak-ng/plugin.json \
        packaging/deb/DEBIAN/control.in \
        packaging/deb/DEBIAN/postinst \
        packaging/rootfs/usr/lib/systemd/user/voicegod.service \
        packaging/rootfs/usr/lib/systemd/user/voicegod.socket \
        scripts/build_source_snapshot.sh \
        packaging/arch/PKGBUILD.in \
        packaging/arch/voicego.install \
        packaging/arch/build_arch_pkg.sh \
        packaging/arch/README.md \
        packaging/arch/aur/voicego-bin/PKGBUILD \
        packaging/arch/aur/voicego-bin/voicego-bin.install \
        packaging/rpm/voicego.spec.in \
        packaging/rpm/build_rpm_pkg.sh \
        packaging/rpm/README.md \
        scripts/install_release.sh \
        configs/engines/espeak.toml \
        configs/release/voicego.toml \
        configs/release/engines/espeak-ng.toml \
        configs/release/outputs/alsa.toml \
        configs/release/outputs/alsa-pipewire.toml \
        configs/release/outputs/jack2.toml \
        configs/release/outputs/pipewire.toml \
        docs/INSTALL.md docs/PLUGIN_CONTRACT.md docs/PLUGIN_DEV.md \
        docs/PLUGIN_SDK.md docs/ENGINE_CONTRACT.md docs/SPEC_V2.md \
        scripts/release_check.sh scripts/build_release.sh \
        scripts/verify_ldd.sh scripts/build_verify_ldd.sh \
        scripts/plugin_contract_check.sh \
        scripts/build_espeak_plugin_bundle.py \
        contrib/orca/README.md; do
        [ -f "${snap_root}/${rel}" ] || missing+=("${rel}")
    done
    if [ "${#missing[@]}" -gt 0 ]; then
        die "source snapshot missing required files: ${missing[*]}"
    fi
    local exe
    for exe in scripts/release_check.sh scripts/build_release.sh \
        scripts/build_source_snapshot.sh \
        scripts/verify_ldd.sh scripts/build_verify_ldd.sh \
        packaging/arch/build_arch_pkg.sh \
        packaging/rpm/build_rpm_pkg.sh \
        packaging/build_packages.sh packaging/install.sh \
        scripts/install_release.sh; do
        [ -x "${snap_root}/${exe}" ] || die "source snapshot file is not executable: ${exe}"
    done
    grep -Eq '^module[[:space:]]+voicego[[:space:]]*$' "${snap_root}/go.mod" || \
        die "source snapshot go.mod does not declare module voicego"
    grep -Eq '^replace[[:space:]]+voicego[[:space:]]+=>' \
        "${snap_root}/examples/external-engine/go.mod" || \
        die "source snapshot examples/external-engine/go.mod has no replace voicego directive"

    # --- PKGBUILD / AUR template / config consistency -----------------------
    local pkgbuild_in="${snap_root}/packaging/arch/PKGBUILD.in"
    local aur_pkgbuild="${snap_root}/packaging/arch/aur/voicego-bin/PKGBUILD"
    local ph
    for ph in '@PKGNAME@' '@PKGDESC@' '@PKGVER@' '@PKGREL@' '@ARCH@' '@BACKUP@' '@PKGRELATIONS@'; do
        grep -qF "${ph}" "${pkgbuild_in}" || \
            die "source snapshot PKGBUILD.in missing placeholder ${ph}"
    done
    grep -qx 'pkgname=@PKGNAME@' "${pkgbuild_in}" || \
        die "source snapshot PKGBUILD.in does not declare pkgname=@PKGNAME@"
    grep -qx 'pkgname=voicego-bin' "${aur_pkgbuild}" || \
        die "source snapshot AUR PKGBUILD does not declare pkgname=voicego-bin"
    grep -qx "provides=('voicego')" "${aur_pkgbuild}" || \
        die "source snapshot AUR PKGBUILD does not provide voicego"
    grep -qx "conflicts=('voicego')" "${aur_pkgbuild}" || \
        die "source snapshot AUR PKGBUILD does not conflict with voicego"
    grep -qF 'voicego-v${_artifactver}/voicego-${_artifactver}-linux-amd64.tar.gz' "${aur_pkgbuild}" || \
        die "source snapshot AUR PKGBUILD source URL does not reference the release tarball"
    local sh_file
    for sh_file in \
        packaging/arch/PKGBUILD.in \
        packaging/arch/voicego.install \
        packaging/arch/build_arch_pkg.sh \
        packaging/arch/aur/voicego-bin/PKGBUILD \
        packaging/arch/aur/voicego-bin/voicego-bin.install \
        packaging/rpm/build_rpm_pkg.sh \
        packaging/build_packages.sh \
        packaging/install.sh \
        scripts/install_release.sh \
        scripts/release_check.sh \
        scripts/build_release.sh \
        scripts/build_source_snapshot.sh \
        scripts/verify_ldd.sh \
        scripts/build_verify_ldd.sh; do
        bash -n "${snap_root}/${sh_file}" || \
            die "source snapshot shell syntax error: ${sh_file}"
    done
    command -v python3 >/dev/null 2>&1 || \
        die "python3 not found (needed to validate the classic espeak bundle wrapper)"
    if ! python3 -I - \
        "${snap_root}/scripts/build_espeak_plugin_bundle.py" \
        "${snap_root}/cmd/voicego-engine-espeak/espeak.example.toml" \
        "${snap_root}/configs/engines/espeak.toml" \
        "${snap_root}/examples/engines.d/espeak.toml" <<'PY'
import importlib.util, json, pathlib, re, sys

try:
    import tomllib
except ModuleNotFoundError:  # Python < 3.11
    try:
        import tomli as tomllib
    except ModuleNotFoundError:
        tomllib = None


def _parse_simple_toml(text):
    # Minimal strict TOML subset for the classic espeak template/drop-in when
    # tomllib/tomli is unavailable: comments, bare keys, basic double-quoted
    # strings, booleans, integers and [[array-of-tables]] headers only.
    root = {}
    table = root
    for lineno, raw in enumerate(text.splitlines(), 1):
        line = ""
        in_str = False
        esc = False
        for ch in raw:
            if in_str:
                line += ch
                if esc:
                    esc = False
                elif ch == "\\":
                    esc = True
                elif ch == '"':
                    in_str = False
            elif ch == '"':
                in_str = True
                line += ch
            elif ch == "#":
                break
            else:
                line += ch
        if in_str:
            raise ValueError(f"line {lineno}: unterminated string")
        line = line.strip()
        if not line:
            continue
        if line.startswith("[["):
            if not line.endswith("]]"):
                raise ValueError(f"line {lineno}: malformed table header")
            path = [p.strip() for p in line[2:-2].split(".")]
            if not path or any(not re.fullmatch(r"[A-Za-z0-9_-]+", p) for p in path):
                raise ValueError(f"line {lineno}: unsupported table header {line!r}")
            parent = root
            for key in path[:-1]:
                parent = parent.setdefault(key, {})
                if not isinstance(parent, dict):
                    raise ValueError(f"line {lineno}: conflicting table path {line!r}")
            arr = parent.setdefault(path[-1], [])
            if not isinstance(arr, list):
                raise ValueError(f"line {lineno}: conflicting array path {line!r}")
            table = {}
            arr.append(table)
            continue
        if line.startswith("["):
            raise ValueError(f"line {lineno}: unsupported table header {line!r}")
        if "=" not in line:
            raise ValueError(f"line {lineno}: expected key = value")
        key, val = (part.strip() for part in line.split("=", 1))
        if not re.fullmatch(r"[A-Za-z0-9_-]+", key):
            raise ValueError(f"line {lineno}: unsupported key {key!r}")
        if val.startswith('"'):
            if len(val) < 2 or not val.endswith('"'):
                raise ValueError(f"line {lineno}: malformed string {val!r}")
            try:
                parsed = json.loads(val)
            except ValueError as exc:
                raise ValueError(f"line {lineno}: malformed string {val!r}: {exc}") from exc
        elif val in ("true", "false"):
            parsed = val == "true"
        elif re.fullmatch(r"[+-]?[0-9]+", val):
            parsed = int(val)
        else:
            raise ValueError(f"line {lineno}: unsupported value {val!r}")
        if key in table:
            raise ValueError(f"line {lineno}: duplicate key {key!r}")
        table[key] = parsed
    return root


def _loads_toml(text):
    if tomllib is not None:
        return tomllib.loads(text)
    return _parse_simple_toml(text)


sys.dont_write_bytecode = True
wrapper_path, tpl_path, cfg_path, dropin_path = map(pathlib.Path, sys.argv[1:5])
spec = importlib.util.spec_from_file_location("espeak_w6_bundle_release_check", wrapper_path)
if spec is None or spec.loader is None:
    raise SystemExit(f"cannot load classic bundle wrapper: {wrapper_path}")
wrapper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(wrapper)
schema = wrapper.classic_config_schema()
if schema.get("schema") != 1:
    raise SystemExit(f"classic config schema={schema.get('schema')!r}, want 1")
fields = {f.get("key"): f for f in schema.get("fields", [])}
if len(fields) != len(schema.get("fields", [])) or "" in fields:
    raise SystemExit("classic config schema has duplicate or empty field keys")
tpl_bytes = tpl_path.read_bytes()
if tpl_bytes != cfg_path.read_bytes():
    raise SystemExit("cmd/voicego-engine-espeak/espeak.example.toml and configs/engines/espeak.toml differ")
active = _loads_toml(tpl_bytes.decode("utf-8"))
if set(active) - set(fields):
    raise SystemExit(f"classic template active keys not in schema: {sorted(set(active) - set(fields))}")
commented = set()
for line in tpl_bytes.decode("utf-8").splitlines():
    m = re.match(r"^#\s*([a-z_][a-z0-9_]*)\s*=", line.strip())
    if m:
        commented.add(m.group(1))
missing = sorted(set(fields) - (set(active) | commented))
if missing:
    raise SystemExit(f"classic template does not document schema keys: {missing}")
dropin = _loads_toml(dropin_path.read_text(encoding="utf-8"))
if set(dropin) != {"engines"} or set(dropin["engines"]) != {"engine"}:
    raise SystemExit("examples/engines.d/espeak.toml must contain only one [[engines.engine]] table")
entries = dropin["engines"]["engine"]
if not isinstance(entries, list) or len(entries) != 1:
    raise SystemExit("examples/engines.d/espeak.toml must contain exactly one [[engines.engine]] block")
want = {
    "name": "espeak",
    "enabled": True,
    "load": "eager",
    "config": "$HOME/.config/voicego/engines/espeak.toml",
    "validate": "warn",
}
if entries[0] != want:
    raise SystemExit(f"examples/engines.d/espeak.toml entry={entries[0]!r}, want {want!r}")
print(f"ok:   classic espeak wrapper/template/drop-in: schema fields={len(fields)}")
PY
    then
        die "source snapshot classic espeak wrapper/template validation failed"
    fi
    local aur_backup release_conf
    aur_backup="$(sed -n '/^backup=(/,/^)/p' "${aur_pkgbuild}" | \
        sed -n "s/^[[:space:]]*'\(etc\/voicego\/[^']*\)'.*/\1/p" | LC_ALL=C sort)"
    release_conf="$(cd "${snap_root}/configs/release" && find . -type f | \
        sed 's|^\./|etc/voicego/|' | LC_ALL=C sort)"
    if [ -z "${aur_backup}" ] || [ "${aur_backup}" != "${release_conf}" ]; then
        die "source snapshot AUR PKGBUILD backup list does not match configs/release files"
    fi
    echo "ok:   source snapshot layout: PKGBUILD.in/AUR/install syntax, configs, plugin docs, examples"

    # --- offline build in isolated temp dir ---------------------------------
    local go_cmd="${GO_BIN}"
    if command -v "${go_cmd}" >/dev/null 2>&1; then
        local build_tmp="${dest}/tmp" build_home="${dest}/home" build_bin="${dest}/bin"
        mkdir -p "${build_tmp}" "${build_home}" "${build_bin}"
        local go_env=(env -u GOFLAGS -u GO111MODULE -u NOTIFY_SOCKET -u LISTEN_FDS
            -u LISTEN_PID -u LISTEN_FDNAMES -u WATCHDOG_USEC -u WATCHDOG_PID
            GOPROXY=off GOSUMDB=off GOFLAGS=-mod=readonly CGO_ENABLED=0
            TMPDIR="${build_tmp}")
        if ! (cd "${snap_root}" && timeout 420 "${go_env[@]}" "${go_cmd}" \
                build -pgo=off ./...); then
            die "source snapshot failed to build offline (GOPROXY=off); ensure the Go module cache is warm (go mod download)"
        fi
        if ! (cd "${snap_root}" && timeout 300 "${go_env[@]}" "${go_cmd}" \
                build -pgo=off -o "${build_bin}/voicegod" ./cmd/voicegod); then
            die "source snapshot voicegod build failed"
        fi
        if ! (cd "${snap_root}" && timeout 300 "${go_env[@]}" "${go_cmd}" \
                build -pgo=off -o "${build_bin}/voicego-plugin" ./cmd/voicego-plugin); then
            die "source snapshot voicego-plugin build failed"
        fi
        if ! (cd "${snap_root}" && timeout 300 "${go_env[@]}" "${go_cmd}" \
                build -pgo=off -ldflags "-X main.version=snapshot" \
                -o "${build_bin}/voicego" ./cmd/voicego); then
            die "source snapshot voicego CLI build failed"
        fi
        local ex_src="${snap_root}/examples/external-engine"
        if ! (cd "${ex_src}" && timeout 300 "${go_env[@]}" "${go_cmd}" \
                build -pgo=off -mod=readonly -o "${build_bin}/voicego-engine-hello" .); then
            die "source snapshot external-engine example failed to build offline against the extracted snapshot (warm module cache required for indirect deps)"
        fi
        if ! (cd "${ex_src}" && timeout 300 "${go_env[@]}" "${go_cmd}" \
                test -count=1 -mod=readonly ./... >/dev/null); then
            die "source snapshot external-engine example tests failed"
        fi
        local check_env=(env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID
            -u LISTEN_FDNAMES -u WATCHDOG_USEC -u WATCHDOG_PID
            HOME="${build_home}" TMPDIR="${build_tmp}")
        if ! timeout 60 "${check_env[@]}" "${build_bin}/voicego-plugin" --help >/dev/null 2>&1; then
            die "source snapshot voicego-plugin --help failed"
        fi
        local snap_cli_ver
        if ! snap_cli_ver="$(timeout 60 "${check_env[@]}" "${build_bin}/voicego" version 2>&1)"; then
            die "source snapshot voicego version failed: ${snap_cli_ver}"
        fi
        [ "${snap_cli_ver}" = "voicego snapshot" ] || \
            die "source snapshot voicego version output '${snap_cli_ver}' != 'voicego snapshot'"
        if ! timeout 60 "${check_env[@]}" "${build_bin}/voicego" --help >/dev/null 2>&1; then
            die "source snapshot voicego --help failed"
        fi
        if ! timeout 60 "${check_env[@]}" "${build_bin}/voicego" --json version 2>&1 | \
                grep -q '"version":"snapshot"'; then
            die "source snapshot voicego --json version failed"
        fi
        if ! timeout 60 "${check_env[@]}" "${build_bin}/voicego-plugin" \
                check "${build_bin}/voicego-engine-hello" >/dev/null 2>&1; then
            die "source snapshot voicego-plugin check failed on the external example"
        fi
        if ! timeout 60 "${check_env[@]}" "${build_bin}/voicego-plugin" \
                check "${build_bin}/voicego-engine-hello" \
                --config "${ex_src}/hello.toml" >/dev/null 2>&1; then
            die "source snapshot voicego-plugin check --config hello.toml failed"
        fi
        echo "ok:   source snapshot builds offline in isolated dir (go build ./..., voicegod, voicego CLI, voicego-plugin, external example + check)"
    else
        echo "SKIP: source snapshot offline build (go toolchain unavailable)"
    fi
    SRC_ROOT_BY_PATH["${key}"]="${snap_root}"
    SRC_LAST_ROOT="${snap_root}"
}

check_one() {
    local artifact="$1"
    local artifact_base
    artifact_base="$(basename -- "${artifact}")"
    local artifact_variant=""
    case "${artifact_base}" in
        voicego-*-linux-*-upx.tar.gz) artifact_variant="upx" ;;
        voicego-*-linux-*.tar.gz) artifact_variant="default" ;;
        voicego-upx_*.deb) artifact_variant="upx" ;;
        voicego_*.deb) artifact_variant="default" ;;
    esac
    if [ -f "${artifact}" ] && [[ "${artifact_base}" == *-src.tar.gz ]]; then
        echo "== release_check: ${artifact} =="
        work=""
        ensure_source_snapshot "${artifact}"
        check_checksums "${artifact}"
        echo "PASS: ${artifact}"
        return 0
    fi
    work="$(mktemp -d "${RC_ROOT}/XXXXXX")"
    daemon_pid=""
    launch_pid=""
    local root="${work}/root"
    mkdir -p "${root}" "${work}/home" "${work}/tmp" "${work}/state" "${work}/xdg-config" "${work}/run" "${work}/vldd"
    chmod 700 "${work}/run"
    echo "== release_check: ${artifact} =="

    # --- extract -------------------------------------------------------------
    local kind=""
    if [ -d "${artifact}" ]; then
        kind="stage"
        cp -a "${artifact}/." "${root}/"
    elif [[ "${artifact}" == *.tar.gz ]]; then
        kind="tar"
        local tar_list="${work}/tar-list.txt"
        tar -tzf "${artifact}" > "${tar_list}" || die "tar -tzf failed"
        if grep -Eq '(^/|(^|/)\.\.(/|$))' "${tar_list}"; then
            die "tar archive contains unsafe paths"
        fi
        local first rootname strip_args=()
        local expected_top="${artifact_base%.tar.gz}"
        first="$(sed -n '1p' "${tar_list}")"
        rootname="${first%%/*}"
        if [ -z "${rootname}" ] || [ "${rootname}" = "${first}" ]; then
            die "tarball must have one top-level directory '${expected_top}' (first entry: ${first})"
        fi
        [ "${rootname}" = "${expected_top}" ] || \
            die "tarball top-level directory '${rootname}' != expected '${expected_top}'"
        if ! awk -v root="${rootname}" '
            index($0, root "/") != 1 && $0 != root && $0 != root "/" { bad=1 }
            END { exit bad ? 1 : 0 }' "${tar_list}"; then
            die "tarball has entries outside top-level directory ${rootname}"
        fi
        strip_args=(--strip-components=1)
        tar -xzf "${artifact}" -C "${root}" ${strip_args[@]+"${strip_args[@]}"} || die "tar extract failed"
    elif [[ "${artifact}" == *.deb ]]; then
        kind="deb"
        command -v dpkg-deb >/dev/null 2>&1 || die "dpkg-deb not found (needed to unpack .deb)"
        dpkg-deb -x "${artifact}" "${root}" || die "dpkg-deb -x failed"
        local pkg ver arch pkg_variant
        pkg="$(dpkg-deb -f "${artifact}" Package 2>/dev/null || true)"
        ver="$(dpkg-deb -f "${artifact}" Version 2>/dev/null || true)"
        arch="$(dpkg-deb -f "${artifact}" Architecture 2>/dev/null || true)"
        case "${pkg}" in
            voicego) pkg_variant="default" ;;
            voicego-upx) pkg_variant="upx" ;;
            *) die "deb Package=${pkg:-<empty>}, want voicego or voicego-upx" ;;
        esac
        if [ -n "${artifact_variant}" ] && [ "${artifact_variant}" != "${pkg_variant}" ]; then
            die "deb filename indicates variant=${artifact_variant} but Package=${pkg} indicates variant=${pkg_variant}"
        fi
        artifact_variant="${pkg_variant}"
        [ -n "${ver}" ] || die "deb Version is empty"
        [ -n "${arch}" ] || die "deb Architecture is empty"
        local c_maint c_desc c_dep ctrl_dir c_provides c_conflicts c_replaces
        c_maint="$(dpkg-deb -f "${artifact}" Maintainer 2>/dev/null || true)"
        c_desc="$(dpkg-deb -f "${artifact}" Description 2>/dev/null || true)"
        c_dep="$(dpkg-deb -f "${artifact}" Depends 2>/dev/null || true)"
        c_provides="$(dpkg-deb -f "${artifact}" Provides 2>/dev/null || true)"
        c_conflicts="$(dpkg-deb -f "${artifact}" Conflicts 2>/dev/null || true)"
        c_replaces="$(dpkg-deb -f "${artifact}" Replaces 2>/dev/null || true)"
        [ -n "${c_maint}" ] || die "deb Maintainer is empty"
        [ -n "${c_desc}" ] || die "deb Description is empty"
        [ -n "${c_dep}" ] || die "deb Depends is empty"
        if [ "${pkg_variant}" = "upx" ]; then
            deb_field_has_package "${c_provides}" voicego || \
                die "voicego-upx .deb must Provides: voicego (got '${c_provides:-<empty>}')"
            deb_field_has_package "${c_conflicts}" voicego || \
                die "voicego-upx .deb must Conflicts: voicego (got '${c_conflicts:-<empty>}')"
            deb_field_has_package "${c_replaces}" voicego || \
                die "voicego-upx .deb must Replaces: voicego (got '${c_replaces:-<empty>}')"
            case "${c_desc}" in
                "SSIP-compatible speech server (UPX-packed variant)"*) ;;
                *) die "voicego-upx .deb Description must start with 'SSIP-compatible speech server (UPX-packed variant)' (got '${c_desc%%$'\n'*}')" ;;
            esac
        else
            deb_field_has_package "${c_conflicts}" voicego-upx || \
                die "voicego .deb must Conflicts: voicego-upx (got '${c_conflicts:-<empty>}')"
            case "${c_desc}" in
                "SSIP-compatible speech server"*) ;;
                *) die "voicego .deb Description must start with 'SSIP-compatible speech server' (got '${c_desc%%$'\n'*}')" ;;
            esac
        fi
        ctrl_dir="${work}/deb-control"
        dpkg-deb -e "${artifact}" "${ctrl_dir}" || die "dpkg-deb -e failed"
        [ -f "${ctrl_dir}/conffiles" ] || die "deb missing DEBIAN/conffiles"
        [ -s "${ctrl_dir}/conffiles" ] || die "deb conffiles list is empty"
        local conf_list expected_conf cf
        conf_list="$(LC_ALL=C sort "${ctrl_dir}/conffiles")"
        expected_conf="$(cd "${root}" && find etc/voicego -type f 2>/dev/null | LC_ALL=C sort | sed 's|^|/|')"
        [ "${conf_list}" = "${expected_conf}" ] || \
            die "deb conffiles do not match the etc/voicego payload"
        while IFS= read -r cf; do
            [ -n "${cf}" ] || continue
            [ -f "${root}${cf}" ] || die "deb conffile listed but missing from payload: ${cf}"
        done <<< "${conf_list}"
        echo "ok:   deb control: Package=${pkg} Version=${ver} Architecture=${arch} variant=${pkg_variant} (Depends, relationships, conffiles=${conf_list//$'\n'/ })"
    else
        die "unsupported artifact type (expected .tar.gz, .deb or stage dir): ${artifact}"
    fi
    local voicegod="${root}/usr/bin/voicegod"
    [ -f "${voicegod}" ] || die "missing usr/bin/voicegod"
    [ -x "${voicegod}" ] || die "usr/bin/voicegod is not executable"
    local voicego_cli="${root}/usr/bin/voicego"
    [ -f "${voicego_cli}" ] || die "missing usr/bin/voicego (control/plugin CLI)"
    [ -x "${voicego_cli}" ] || die "usr/bin/voicego is not executable"
    local voicego_plugin="${root}/usr/bin/voicego-plugin"
    [ -f "${voicego_plugin}" ] || die "missing usr/bin/voicego-plugin (developer CLI)"
    [ -x "${voicego_plugin}" ] || die "usr/bin/voicego-plugin is not executable"
    local core_metadata="${root}/usr/share/voicego/engines/espeak-ng/plugin.json"
    [ -f "${core_metadata}" ] || die "missing usr/share/voicego/engines/espeak-ng/plugin.json (core engine metadata)"

    # --- build-info / versions ----------------------------------------------
    local info_file="${root}/usr/share/voicego/build-info.txt"
    [ -f "${info_file}" ] || die "missing usr/share/voicego/build-info.txt"
    local info_version="" info_upx="" info_variant="" info_built="" info_skipped="" info_src_dirty="" info_voicego=""
    while IFS='=' read -r k v; do
        case "${k}" in
            version) info_version="${v}" ;;
            upx) info_upx="${v}" ;;
            variant) info_variant="${v}" ;;
            engines_built) info_built="${v}" ;;
            engines_skipped) info_skipped="${v}" ;;
            source_snapshot_dirty) info_src_dirty="${v}" ;;
            voicego) info_voicego="${v}" ;;
        esac
    done < "${info_file}"
    local info_variant_explicit=0
    if [ -n "${info_variant}" ]; then info_variant_explicit=1; fi
    case "${info_variant}" in
        ""|default|upx) ;;
        *) die "build-info has unknown variant=${info_variant} (want default or upx)" ;;
    esac
    case "${info_upx}" in
        "") ;;
        0|1) ;;
        *) die "build-info has invalid upx=${info_upx} (want 0 or 1)" ;;
    esac
    if [ -z "${info_variant}" ]; then
        if [ "${info_upx}" = "1" ]; then info_variant="upx"; else info_variant="default"; fi
        echo "note: build-info has no variant=; derived variant=${info_variant} from upx=${info_upx:-<empty>} (legacy artifact)"
    fi
    if [ "${info_variant}" = "upx" ] && [ -n "${info_upx}" ] && [ "${info_upx}" != "1" ]; then
        die "build-info variant=upx contradicts upx=${info_upx}"
    fi
    if [ "${info_variant}" = "default" ] && [ -n "${info_upx}" ] && [ "${info_upx}" != "0" ]; then
        die "build-info variant=default contradicts upx=${info_upx}"
    fi
    if [ -n "${artifact_variant}" ] && [ "${artifact_variant}" != "${info_variant}" ]; then
        if [ "${info_variant_explicit}" -eq 0 ] && [ "${artifact_variant}" = "default" ] && [ "${info_variant}" = "upx" ]; then
            echo "note: legacy UPX-packed artifact with pre-variant filename; accepting build-info upx=1"
        else
            die "artifact name/package indicates variant=${artifact_variant} but build-info says variant=${info_variant}"
        fi
    fi
    echo "ok:   build-info: version=${info_version:-<empty>} variant=${info_variant} upx=${info_upx:-<empty>} built=${info_built:-<empty>} skipped=${info_skipped:-<none>} voicego=${info_voicego:-<empty>}"
    [ "${info_voicego}" = "1" ] || \
        die "build-info does not record voicego=1 (staged artifact predates the voicego control CLI)"
    if [ "${info_src_dirty:-0}" = "1" ]; then
        if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
            echo "WARN: artifact was built from a dirty working tree (source_snapshot_dirty=1; local dry-run snapshot, not a release commit)"
        else
            die "artifact was built from a dirty working tree (build-info source_snapshot_dirty=1); release artifacts require a clean tree"
        fi
    fi

    # --- source snapshot (sibling of release artifacts) ---------------------
    local snap_root="" src_snapshot="" artifact_version=""
    artifact_version="${info_version#voicego-}"
    artifact_version="${artifact_version#v}"
    if [ "${RELEASE_CHECK_SOURCE}" = "1" ]; then
        if src_snapshot="$(find_source_snapshot "${artifact}" "${info_version}")"; then
            ensure_source_snapshot "${src_snapshot}"
            snap_root="${SRC_LAST_ROOT}"
        elif [ "${kind}" = "stage" ]; then
            echo "SKIP: source snapshot (no sibling voicego-${artifact_version:-<version>}-src.tar.gz for stage directory)"
        else
            die "missing source snapshot voicego-${artifact_version:-<version>}-src.tar.gz next to ${artifact}; build_release.sh must produce it with the release (set RELEASE_CHECK_SOURCE=0 to check a binary group without a snapshot)"
        fi
    else
        echo "WARN: source snapshot verification disabled (RELEASE_CHECK_SOURCE=0)"
    fi

    local ver_out ver_line actual_version
    if ! ver_out="$(env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES \
        -u WATCHDOG_USEC -u WATCHDOG_PID HOME="${work}/home" TMPDIR="${work}/tmp" \
        "${voicegod}" -version 2>&1)"; then
        die "voicegod -version failed: ${ver_out}"
    fi
    ver_line="${ver_out%%$'\n'*}"
    actual_version="${ver_line#voicegod }"
    [ -n "${actual_version}" ] || die "voicegod -version produced no version: ${ver_out}"
    if [ -n "${info_version}" ] && [ "${actual_version}" != "${info_version}" ]; then
        die "version mismatch: binary reports ${actual_version}, build-info says ${info_version}"
    fi
    if ! printf '%s\n' "${ver_out}" | grep -q '^go='; then
        die "voicegod -version missing runtime go= line (debug.ReadBuildInfo): ${ver_out}"
    fi
    if ! printf '%s\n' "${ver_out}" | grep -q '^mod='; then
        die "voicegod -version missing mod= line (debug.ReadBuildInfo): ${ver_out}"
    fi
    echo "ok:   version: ${actual_version} (Go build info readable on the release binary)"

    # --- voicego control/plugin CLI smoke ------------------------------------
    local cli_env=(env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES
        -u WATCHDOG_USEC -u WATCHDOG_PID HOME="${work}/home" TMPDIR="${work}/tmp")
    local cli_ver_out cli_version actual_cli_version
    if ! cli_ver_out="$(timeout 60 "${cli_env[@]}" "${voicego_cli}" version 2>&1)"; then
        die "voicego version failed: ${cli_ver_out}"
    fi
    actual_cli_version="${cli_ver_out#voicego }"
    [ "${cli_ver_out}" = "voicego ${actual_cli_version}" ] || \
        die "unexpected voicego version output: ${cli_ver_out}"
    [ -n "${actual_cli_version}" ] || die "voicego version produced no version: ${cli_ver_out}"
    if [ -n "${info_version}" ] && [ "${actual_cli_version}" != "${info_version}" ]; then
        die "voicego CLI version mismatch: binary reports ${actual_cli_version}, build-info says ${info_version}"
    fi
    if ! timeout 60 "${cli_env[@]}" "${voicego_cli}" --help 2>&1 | grep -q 'Usage: voicego'; then
        die "voicego --help output missing usage text"
    fi
    if ! timeout 60 "${cli_env[@]}" "${voicego_cli}" --json version 2>&1 | \
            grep -qF "{\"version\":\"${actual_cli_version}\"}"; then
        die "voicego --json version did not report ${actual_cli_version}"
    fi
    echo "ok:   voicego CLI: version ${actual_cli_version} (--help and --json version work)"

    # --- core engine metadata ------------------------------------------------
    command -v python3 >/dev/null 2>&1 || die "python3 not found (needed to validate core engine metadata)"
    if ! python3 - "${core_metadata}" "${root}/etc/voicego/engines/espeak-ng.toml" <<'PY'
import json, re, sys
meta_path, cfg_path = sys.argv[1], sys.argv[2]
with open(meta_path, "r", encoding="utf-8") as f:
    meta = json.load(f)
if meta.get("schema_version") != 1:
    raise SystemExit(f"core metadata schema_version={meta.get('schema_version')!r}, want 1")
if meta.get("engine") != "espeak-ng":
    raise SystemExit(f"core metadata engine={meta.get('engine')!r}, want espeak-ng")
if not meta.get("plugin_version"):
    raise SystemExit("core metadata missing plugin_version")
schema = meta.get("config_schema") or {}
if schema.get("schema") != 1:
    raise SystemExit(f"core metadata config_schema.schema={schema.get('schema')!r}, want 1")
fields = {f.get("key") for f in schema.get("fields", [])}
if not fields or "" in fields:
    raise SystemExit("core metadata config_schema fields are empty or lack keys")
active, commented = set(), set()
with open(cfg_path, "r", encoding="utf-8") as f:
    for line in f:
        s = line.strip()
        m = re.match(r"^([a-z_][a-z0-9_]*)\s*=", s)
        if m:
            active.add(m.group(1))
            continue
        m = re.match(r"^#\s*([a-z_][a-z0-9_]*)\s*=", s)
        if m:
            commented.add(m.group(1))
missing = sorted((active | commented) - fields)
if missing:
    raise SystemExit(f"config_schema missing espeak-ng config keys: {missing}")
print(f"ok:   core metadata: engine=espeak-ng schema=1 config_schema fields={len(fields)}")
PY
    then
        die "packaged core engine metadata validation failed"
    fi
    echo "ok:   packaged core engine metadata matches espeak-ng config templates"

    # --- developer CLI smoke --------------------------------------------------
    local plugin_out
    if ! plugin_out="$(env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES \
        -u WATCHDOG_USEC -u WATCHDOG_PID HOME="${work}/home" TMPDIR="${work}/tmp" \
        "${voicego_plugin}" --help 2>&1)"; then
        die "voicego-plugin --help failed: ${plugin_out}"
    fi
    printf '%s\n' "${plugin_out}" | grep -q 'voicego-plugin' || \
        die "voicego-plugin --help output missing usage text"
    echo "ok:   voicego-plugin --help works"

    # --- file list / core engine ---------------------------------------------
    local e bin missing=() present=()
    for e in "${ENGINES[@]}"; do
        bin="${root}/usr/libexec/voicego/voicego-engine-${e}"
        if [ -f "${bin}" ] && [ -x "${bin}" ]; then
            present+=("${e}")
        else
            missing+=("${e}")
        fi
    done
    if [ "${#present[@]}" -eq 0 ]; then
        die "no engine plugin binaries present in artifact"
    fi
    if [ "${#missing[@]}" -gt 0 ]; then
        if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
            echo "SKIP: engines not built (ALLOW_MISSING_ENGINES=1): ${missing[*]}"
        else
            die "missing engine plugin binary: ${missing[*]} (release artifacts require the core engine espeak-ng; set ALLOW_MISSING_ENGINES=1 only for local dry-runs)"
        fi
    fi
    echo "ok:   core engine present: ${present[*]}"

    [ -f "${root}/etc/voicego/voicego.toml" ] || die "missing packaged config etc/voicego/voicego.toml"

    # --- packaged layout assertions ------------------------------------------
    local rel f
    for rel in \
        etc/voicego/engines/espeak-ng.toml \
        etc/voicego/outputs/alsa.toml \
        etc/voicego/outputs/pipewire.toml \
        usr/lib/systemd/user/voicegod.service \
        usr/lib/systemd/user/voicegod.socket \
        usr/share/voicego/engines/espeak-ng/plugin.json \
        usr/share/doc/voicego/INSTALL.md \
        usr/share/doc/voicego/LICENSE \
        usr/share/doc/voicego/PLUGIN_CONTRACT.md \
        usr/share/doc/voicego/PLUGIN_DEV.md \
        usr/share/doc/voicego/PLUGIN_SDK.md \
        usr/share/doc/voicego/ENGINE_CONTRACT.md \
        usr/share/doc/voicego/SPEC_V2.md \
        usr/share/doc/voicego/examples/README.md \
        usr/share/doc/voicego/examples/engines.d/espeak.toml \
        usr/share/doc/voicego/examples/external-engine/go.mod \
        usr/share/doc/voicego/examples/external-engine/main.go \
        usr/share/doc/voicego/examples/external-engine/hello.toml \
        usr/share/doc/voicego/examples/skeleton/main.go \
        usr/share/doc/voicego/examples/http_cloud/main.go \
        usr/share/voicego/examples/systemd/voicegod-socket.conf; do
        [ -f "${root}/${rel}" ] || die "missing packaged file: ${rel}"
    done
    compgen -G "${root}/usr/share/doc/voicego/orca/*" >/dev/null 2>&1 || \
        die "missing Orca add-on files under usr/share/doc/voicego/orca"
    grep -qxF 'ExecStart=/usr/bin/voicegod -config /etc/voicego/voicego.toml' \
        "${root}/usr/lib/systemd/user/voicegod.service" || \
        die "packaged voicegod.service ExecStart does not match the /usr + /etc/voicego layout"
    if [ -n "${snap_root}" ]; then
        cmp -s "${snap_root}/packaging/metadata/espeak-ng/plugin.json" "${core_metadata}" || \
            die "packaged core engine metadata differs from the source snapshot"
        if ! diff -r -- "${snap_root}/examples/engines.d" \
                "${root}/usr/share/doc/voicego/examples/engines.d" >/dev/null 2>&1; then
            die "packaged examples/engines.d differs from the source snapshot (binary artifact and source snapshot are from different trees)"
        fi
    fi
    if [ "${kind}" = "tar" ]; then
        [ -f "${root}/install.sh" ] || die "tarball missing install.sh"
        [ -x "${root}/install.sh" ] || die "tarball install.sh is not executable"
        [ -f "${root}/INSTALL.md" ] || die "tarball missing INSTALL.md"
        [ -f "${root}/LICENSE" ] || die "tarball missing LICENSE"
    fi
    echo "ok:   packaged layout: binaries, core metadata, configs (incl. pipewire.toml), systemd units, docs/plugin docs/examples/orca, build-info"

    # --- packaged developer example + installed voicego-plugin check ---------
    # Build the packaged external-engine example offline against the extracted
    # source snapshot (when verified) or this checkout (stage/opt-out) and
    # verify the packaged developer CLI passes its black-box conformance kit on
    # the resulting binary (no daemon, no audio, scratch TMPDIR only).
    local go_bin="${GO_BIN}"
    if command -v "${go_bin}" >/dev/null 2>&1 && \
       [ -f "${root}/usr/share/doc/voicego/examples/external-engine/go.mod" ]; then
        local ex_dir="${work}/example-ext"
        local replace_target="${REPO}"
        cp -a "${root}/usr/share/doc/voicego/examples/external-engine" "${ex_dir}"
        if [ -n "${snap_root}" ]; then
            if ! diff -r -- "${snap_root}/examples/external-engine" "${ex_dir}" >/dev/null 2>&1; then
                die "packaged examples/external-engine differs from the source snapshot (binary artifact and source snapshot are from different trees)"
            fi
            replace_target="${snap_root}"
        fi
        sed -E -i "s|^replace voicego => .*|replace voicego => ${replace_target}|" "${ex_dir}/go.mod"
        if ! (cd "${ex_dir}" && env -u GOFLAGS -u GO111MODULE \
                GOPROXY=off GOSUMDB=off TMPDIR="${work}/tmp" \
                "${go_bin}" build -mod=readonly -o "${work}/voicego-engine-hello" .); then
            die "packaged external-engine example failed to build offline"
        fi
        if ! timeout 60 env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES \
            -u WATCHDOG_USEC -u WATCHDOG_PID HOME="${work}/home" TMPDIR="${work}/tmp" \
            "${voicego_plugin}" check "${work}/voicego-engine-hello" >/dev/null 2>&1; then
            die "packaged voicego-plugin check failed on the external example binary"
        fi
        if ! timeout 60 env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES \
            -u WATCHDOG_USEC -u WATCHDOG_PID HOME="${work}/home" TMPDIR="${work}/tmp" \
            "${voicego_plugin}" check "${work}/voicego-engine-hello" \
            --config "${ex_dir}/hello.toml" >/dev/null 2>&1; then
            die "packaged voicego-plugin check --config hello.toml failed"
        fi
        if [ -n "${snap_root}" ]; then
            echo "ok:   packaged example builds offline against extracted source snapshot and voicego-plugin check passes (defaults + hello.toml)"
        else
            echo "ok:   packaged example builds offline against this checkout and voicego-plugin check passes (defaults + hello.toml)"
        fi
    else
        echo "SKIP: packaged example build/voicego-plugin check (go toolchain unavailable)"
    fi

    # --- tarball install.sh smoke --------------------------------------------
    local inst_env=(env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES
        -u WATCHDOG_USEC -u WATCHDOG_PID -u JACK_DEFAULT_SERVER
        -u VOICEGO_ALSA_REAL_DEVICE -u VOICEGO_JACK_DUMMY_SERVER
        HOME="${work}/inst-home" XDG_CONFIG_HOME="${work}/inst-xdg"
        XDG_RUNTIME_DIR="${work}/run" XDG_STATE_HOME="${work}/inst-state"
        TMPDIR="${work}/tmp" PATH="/usr/bin:/bin")
    if [ "${kind}" = "tar" ]; then
        local inst_prefix="${work}/inst-prefix"
        local inst_config="${work}/inst-config"
        local inst_units="${work}/inst-units"
        local inst_out inst_bak
        mkdir -p "${work}/inst-home" "${work}/inst-xdg" "${work}/inst-state"
        if ! inst_out="$(timeout 120 "${inst_env[@]}" "${root}/install.sh" \
                --prefix "${inst_prefix}" --config-dir "${inst_config}" --systemd-dir "${inst_units}" 2>&1)"; then
            printf '%s\n' "${inst_out}" | sed 's/^/      /' >&2
            die "tarball install.sh per-user install failed"
        fi
        [ -x "${inst_prefix}/bin/voicegod" ] || die "install.sh did not install bin/voicegod"
        [ -x "${inst_prefix}/bin/voicego" ] || die "install.sh did not install bin/voicego"
        [ -f "${inst_prefix}/share/voicego/engines/espeak-ng/plugin.json" ] || \
            die "install.sh did not install core engine metadata under share/voicego/engines/espeak-ng"
        [ -x "${inst_prefix}/bin/voicego-plugin" ] || die "install.sh did not install bin/voicego-plugin"
        local inst_cli_ver
        if ! inst_cli_ver="$(timeout 60 "${inst_env[@]}" "${inst_prefix}/bin/voicego" version 2>&1)"; then
            die "installed voicego CLI version failed: ${inst_cli_ver}"
        fi
        [ "${inst_cli_ver}" = "voicego ${info_version}" ] || \
            die "installed voicego CLI version '${inst_cli_ver}' != 'voicego ${info_version}'"
        [ -f "${inst_prefix}/share/doc/voicego/PLUGIN_CONTRACT.md" ] || \
            die "install.sh did not install plugin docs under share/doc/voicego"
        [ -f "${inst_prefix}/share/doc/voicego/examples/README.md" ] || \
            die "install.sh did not install example sources under share/doc/voicego/examples"
        [ -f "${inst_prefix}/share/doc/voicego/examples/engines.d/espeak.toml" ] || \
            die "install.sh did not install the classic espeak drop-in example"
        for e in "${present[@]}"; do
            [ -x "${inst_prefix}/libexec/voicego/voicego-engine-${e}" ] || \
                die "install.sh did not install engine ${e} under ${inst_prefix}/libexec/voicego"
        done
        [ -f "${inst_config}/voicego.toml" ] || die "install.sh did not install voicego.toml"
        grep -qF "\"${inst_prefix}/libexec/voicego\"" "${inst_config}/voicego.toml" || \
            die "installed voicego.toml did not rewrite plugin_dir to ${inst_prefix}"
        if grep -qE '/etc/voicego|"/usr/libexec/voicego"' "${inst_config}/voicego.toml"; then
            die "installed voicego.toml still references packaged /etc/voicego or /usr/libexec/voicego paths"
        fi
        [ -f "${inst_units}/voicegod.service" ] || die "install.sh did not install voicegod.service"
        [ -f "${inst_units}/voicegod.socket" ] || die "install.sh did not install voicegod.socket"
        grep -qF "ExecStart=${inst_prefix}/bin/voicegod -config ${inst_config}/voicego.toml" \
            "${inst_units}/voicegod.service" || \
            die "installed voicegod.service ExecStart does not point at the install prefix/config"
        inst_bak="$(find "${inst_config}" "${inst_units}" -name '*.bak.*' -print -quit)"
        [ -z "${inst_bak}" ] || die "install.sh created a backup on a first install: ${inst_bak}"
        # Re-running on an identical payload must be a no-op (no backups).
        if ! timeout 120 "${inst_env[@]}" "${root}/install.sh" \
                --prefix "${inst_prefix}" --config-dir "${inst_config}" --systemd-dir "${inst_units}" \
                >/dev/null 2>&1; then
            die "tarball install.sh reinstall failed"
        fi
        inst_bak="$(find "${inst_config}" "${inst_units}" -name '*.bak.*' -print -quit)"
        [ -z "${inst_bak}" ] || die "install.sh reinstall created a backup despite identical payload: ${inst_bak}"
        # The installed tree must validate (missing engines are warn-excluded).
        local inst_lint
        if ! inst_lint="$(timeout 90 "${inst_env[@]}" "${inst_prefix}/bin/voicegod" \
                -config "${inst_config}/voicego.toml" -lint 2>&1)"; then
            printf '%s\n' "${inst_lint}" | sed 's/^/      /' >&2
            die "installed voicegod -lint failed"
        fi
        # Uninstall keeps config; --purge-config removes it.
        if ! timeout 120 "${inst_env[@]}" "${root}/install.sh" --uninstall \
                --prefix "${inst_prefix}" --config-dir "${inst_config}" --systemd-dir "${inst_units}" \
                >/dev/null 2>&1; then
            die "tarball install.sh --uninstall failed"
        fi
        [ ! -e "${inst_prefix}/bin/voicegod" ] || die "install.sh --uninstall left bin/voicegod"
        [ ! -e "${inst_prefix}/bin/voicego" ] || die "install.sh --uninstall left bin/voicego"
        [ ! -e "${inst_prefix}/bin/voicego-plugin" ] || die "install.sh --uninstall left bin/voicego-plugin"
        [ ! -e "${inst_prefix}/share/voicego/engines/espeak-ng/plugin.json" ] || \
            die "install.sh --uninstall left core engine metadata"
        [ ! -e "${inst_prefix}/share/voicego/engines/espeak-ng" ] || \
            die "install.sh --uninstall left the core engine metadata directory"
        [ ! -e "${inst_prefix}/share/voicego/engines" ] || \
            die "install.sh --uninstall left the engines metadata directory"
        [ ! -e "${inst_prefix}/share/doc/voicego/examples/engines.d/espeak.toml" ] || \
            die "install.sh --uninstall left the classic espeak drop-in example"
        [ ! -e "${inst_units}/voicegod.service" ] || die "install.sh --uninstall left voicegod.service"
        [ -f "${inst_config}/voicego.toml" ] || die "install.sh --uninstall removed config without --purge-config"
        if ! timeout 120 "${inst_env[@]}" "${root}/install.sh" --uninstall --purge-config \
                --prefix "${inst_prefix}" --config-dir "${inst_config}" --systemd-dir "${inst_units}" \
                >/dev/null 2>&1; then
            die "tarball install.sh --uninstall --purge-config failed"
        fi
        [ ! -e "${inst_config}" ] || die "install.sh --uninstall --purge-config left the config dir"
        echo "ok:   tarball install.sh smoke: install/CLI+metadata/rewrite/idempotent/lint/uninstall/purge"
    else
        echo "SKIP: install.sh smoke (not a tarball artifact)"
    fi

    # --- UPX packing-state check ---------------------------------------------
    local pack_expected="${info_variant}"
    local pack_check="${UPX_CHECK:-1}"
    local pack_bins=("${voicegod}" "${voicego_cli}" "${voicego_plugin}")
    for e in "${present[@]}"; do
        pack_bins+=("${root}/usr/libexec/voicego/voicego-engine-${e}")
    done
    if [ "${pack_check}" = "0" ]; then
        echo "SKIP: UPX packing check (UPX_CHECK=0 explicit offline escape; variant=${pack_expected} expects $([ "${pack_expected}" = "upx" ] && echo packed || echo unpacked))"
    else
        command -v upx >/dev/null 2>&1 || \
            die "UPX verification required for variant=${pack_expected} but upx command not found (install upx or set UPX_CHECK=0 for offline inspection)"
        local pb packed
        for pb in "${pack_bins[@]}"; do
            if env -u UPX upx -t "${pb}" >/dev/null 2>&1; then
                packed=1
            else
                packed=0
            fi
            if [ "${pack_expected}" = "upx" ] && [ "${packed}" -ne 1 ]; then
                die "$(basename "${pb}") is not UPX-packed (upx -t failed) but build-info variant=upx"
            fi
            if [ "${pack_expected}" = "default" ] && [ "${packed}" -ne 0 ]; then
                die "$(basename "${pb}") is UPX-packed (upx -t succeeded) but build-info variant=default"
            fi
        done
        if [ "${pack_expected}" = "upx" ]; then
            echo "ok:   UPX packed: variant=upx, ${#pack_bins[@]} binaries pass upx -t"
        else
            echo "ok:   UPX unpacked: variant=default, ${#pack_bins[@]} binaries fail upx -t (not packed)"
        fi
    fi

    # --- linkage invariant ---------------------------------------------------
    if compgen -G "/usr/libexec/voicego/voicego-engine-*" >/dev/null 2>&1 || \
       compgen -G "/usr/local/libexec/voicego/voicego-engine-*" >/dev/null 2>&1; then
        die "system engine plugins found under /usr/libexec/voicego or /usr/local/libexec/voicego; refusing to run isolated checks that could discover them (run in a clean environment)"
    fi
    local skip_manifest="${work}/verify-skip.txt"
    : > "${skip_manifest}"
    for e in "${missing[@]}"; do
        printf 'voicego-engine-%s\n' "${e}" >> "${skip_manifest}"
    done
    set +e
    VERIFY_STAGE_ROOT="${root}" VERIFY_SKIPPED_FILE="${skip_manifest}" \
        VERIFY_TMP_DIR="${work}/vldd" "${HERE}/verify_ldd.sh"
    local vrc=$?
    set -e
    if [ "${vrc}" -eq 3 ] && [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
        echo "ok:   linkage invariant passed for present binaries (skipped: ${missing[*]:-none})"
    elif [ "${vrc}" -ne 0 ]; then
        die "verify_ldd failed (rc=${vrc})"
    fi

    # --- isolated config rewrite --------------------------------------------
    local cfgdir="${work}/config"
    mkdir -p "${cfgdir}"
    cp -a "${root}/etc/voicego/." "${cfgdir}/"
    while IFS= read -r -d '' f; do
        sed -i \
            -e "s|/etc/voicego|${cfgdir}|g" \
            -e "s|/usr/libexec/voicego|${root}/usr/libexec/voicego|g" \
            -e "s|/usr/share/voicego|${root}/usr/share/voicego|g" \
            "${f}"
    done < <(find "${cfgdir}" -type f -print0)
    local cfg="${cfgdir}/voicego.toml"
    local sock="${work}/s.sock"
    sed -E -i "s|^([[:space:]]*path[[:space:]]*=[[:space:]]*)\"[^\"]*voicego\\.sock\"|\\1\"${sock}\"|" "${cfg}"
    if ! grep -qF "\"${sock}\"" "${cfg}"; then
        die "could not rewrite the UNIX socket path in packaged config ${cfg}"
    fi

    local env_common=(env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES
        -u WATCHDOG_USEC -u WATCHDOG_PID -u JACK_DEFAULT_SERVER
        -u VOICEGO_ALSA_REAL_DEVICE -u VOICEGO_JACK_DUMMY_SERVER
        HOME="${work}/home" XDG_CONFIG_HOME="${work}/xdg-config"
        XDG_RUNTIME_DIR="${work}/run" XDG_STATE_HOME="${work}/state"
        TMPDIR="${work}/tmp" PATH="/usr/bin:/bin")

    # --- voicegod -lint ------------------------------------------------------
    local lint_out
    if ! lint_out="$(timeout 90 "${env_common[@]}" "${voicegod}" -config "${cfg}" -lint 2>&1)"; then
        printf '%s\n' "${lint_out}" | sed 's/^/      /' >&2
        die "voicegod -lint failed with packaged config"
    fi
    echo "ok:   voicegod -lint passed with packaged config (isolated)"

    # --- isolated daemon start with null sink --------------------------------
    sed -E -i 's|^([[:space:]]*output_module[[:space:]]*=[[:space:]]*)"[^"]*"|\1"null"|' "${cfg}"
    if ! grep -R -Eq '^[[:space:]]*name[[:space:]]*=[[:space:]]*"null"' "${cfgdir}"; then
        mkdir -p "${cfgdir}/outputs"
        printf 'name = "null"\n' > "${cfgdir}/outputs/release-check-null.toml"
        printf '\n[[include.output]]\npath = "%s"\n' "${cfgdir}/outputs/release-check-null.toml" >> "${cfg}"
    fi
    local log="${work}/voicegod.log"
    setsid "${env_common[@]}" "${voicegod}" -config "${cfg}" -shutdown-grace 3s >"${log}" 2>&1 &
    launch_pid=$!
    local deadline=$(( $(date +%s) + 20 ))
    while [ "$(date +%s)" -lt "${deadline}" ]; do
        if [ -S "${sock}" ]; then
            daemon_pid="$(sed -n '/msg="voicegod: ready"/{s/.*[[:space:]]pid=\([0-9][0-9]*\).*/\1/p;q}' "${log}")"
            if [ -n "${daemon_pid}" ]; then break; fi
        fi
        if ! kill -0 "${launch_pid}" 2>/dev/null && [ -z "${daemon_pid}" ]; then
            # setsid may have forked; still check the log for a pid.
            daemon_pid="$(sed -n '/msg="voicegod: ready"/{s/.*[[:space:]]pid=\([0-9][0-9]*\).*/\1/p;q}' "${log}")"
            [ -n "${daemon_pid}" ] && break
        fi
        sleep 0.1
    done
    if [ -z "${daemon_pid}" ]; then
        sed 's/^/      /' "${log}" >&2 || true
        die "isolated daemon did not reach READY"
    fi
    local exe_link
    exe_link="$(readlink -f "/proc/${daemon_pid}/exe" 2>/dev/null || true)"
    local expected_exe
    expected_exe="$(readlink -f "${voicegod}")"
    if [ "${exe_link}" != "${expected_exe}" ]; then
        die "isolated daemon pid ${daemon_pid} exe=${exe_link:-<gone>} is not the extracted binary ${expected_exe}; refusing to signal it"
    fi
    if ! grep -qF "version=${actual_version}" "${log}"; then
        sed 's/^/      /' "${log}" >&2 || true
        die "isolated daemon startup log does not report version=${actual_version}"
    fi
    command -v python3 >/dev/null 2>&1 || die "python3 not found (needed for the SSIP probe)"
    if ! python3 - "${sock}" "${actual_version}" "${RELEASE_CHECK_SPEAK}" <<'PY'
import socket, sys, time
sock, expected_version = sys.argv[1], sys.argv[2]
want_speak = sys.argv[3] == "1"
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.settimeout(30.0)
deadline = time.time() + 10
while True:
    try:
        s.connect(sock)
        break
    except OSError:
        if time.time() > deadline:
            raise
        time.sleep(0.1)
f = s.makefile("rwb", buffering=0)

def read_reply():
    lines = []
    while True:
        raw = f.readline()
        if not raw:
            raise RuntimeError("connection closed while waiting for reply")
        line = raw.decode("utf-8", "replace").rstrip("\r\n")
        lines.append(line)
        if len(line) >= 4 and line[:3].isdigit() and line[3] == " ":
            return int(line[:3]), lines

def send(line):
    f.write(line.encode() + b"\r\n")

def command(line):
    send(line)
    return read_reply()

code, lines = command("HELLO")
if code != 200:
    raise SystemExit(f"HELLO -> {code}: {lines}")
code, lines = command("X-CAPABILITIES")
if code != 281:
    raise SystemExit(f"X-CAPABILITIES -> {code}: {lines}")
version_line = next((ln.split("version:", 1)[1].strip() for ln in lines if ln.startswith("281-version:")), "")
if not version_line:
    raise SystemExit(f"X-CAPABILITIES missing version: {lines}")
if version_line != expected_version:
    raise SystemExit(f"X-CAPABILITIES version {version_line!r} != expected {expected_version!r}")

code, lines = command("X-ENGINES")
if code != 282:
    raise SystemExit(f"X-ENGINES -> {code}: {lines}")
engines = []
defaults = []
for ln in lines:
    if ln.startswith("282-"):
        body = ln[4:]
        if " enabled" in body:
            name = body.split(" ", 1)[0]
            engines.append(name)
            if body.endswith(" default"):
                defaults.append(name)
if not engines:
    raise SystemExit(f"X-ENGINES listed no engines: {lines}")
if len(defaults) != 1:
    raise SystemExit(f"X-ENGINES default markers = {defaults}, want exactly one: {lines}")
default_engine = defaults[0]

code, lines = command("GET OUTPUT_MODULE")
if code != 251:
    raise SystemExit(f"GET OUTPUT_MODULE -> {code}: {lines}")
got_default = ""
if len(lines) > 1 and lines[0].startswith("251-"):
    got_default = lines[0][4:].strip()
if got_default != default_engine:
    raise SystemExit(f"GET OUTPUT_MODULE {got_default!r} != X-ENGINES default {default_engine!r}")

print(f"ok:   isolated daemon: version={version_line} engines={engines} default={default_engine}")

def enable_notifications():
    code, lines = command("SET self NOTIFICATION all on")
    if code != 220:
        raise SystemExit(f"SET NOTIFICATION -> {code}: {lines}")

def speak_and_wait(text, label, timeout_s):
    send("SPEAK")
    send(text)
    send(".")
    code, lines = read_reply()
    if code != 230:
        raise SystemExit(f"SPEAK {label} (data prompt) -> {code}: {lines}")
    code, lines = read_reply()
    if code != 225:
        raise SystemExit(f"SPEAK {label} (queued) -> {code}: {lines}")
    deadline = time.time() + timeout_s
    while time.time() < deadline:
        c, lns = read_reply()
        if c == 702:
            return
        if c == 703:
            raise SystemExit(f"SPEAK {label} cancelled/failed: {lns}")
    raise SystemExit(f"SPEAK {label} did not complete with 702 within {timeout_s}s")

if want_speak:
    enable_notifications()
    speak_and_wait("release check", default_engine, 15)
    print(f"ok:   isolated SPEAK completed on {default_engine} via null sink")

code, lines = command("QUIT")
if code != 231:
    raise SystemExit(f"QUIT -> {code}: {lines}")
s.close()
PY
    then
        sed 's/^/      /' "${log}" >&2 || true
        die "isolated SSIP probe failed"
    fi
    # Graceful shutdown, then check the daemon and its plugin children exit.
    stop_daemon
    sleep 0.2
    local stray
    stray="$(for d in /proc/[0-9]*; do
        [ -r "${d}/exe" ] || continue
        tgt="$(readlink "${d}/exe" 2>/dev/null || true)"
        case "${tgt}" in "${root}/"*) echo "${d##*/}:${tgt}" ;; esac
    done)"
    if [ -n "${stray}" ]; then
        # Terminate only processes whose /proc/<pid>/exe is verified to be
        # inside this extracted scratch prefix.
        local stray_pids=() entry spid stgt i alive
        while IFS= read -r entry; do
            [ -n "${entry}" ] || continue
            spid="${entry%%:*}"
            stgt="$(readlink "/proc/${spid}/exe" 2>/dev/null || true)"
            case "${stgt}" in "${root}/"*) stray_pids+=("${spid}") ;; esac
        done <<< "${stray}"
        if [ "${#stray_pids[@]}" -gt 0 ]; then
            kill -TERM "${stray_pids[@]}" 2>/dev/null || true
            for i in $(seq 1 20); do
                alive=0
                for spid in "${stray_pids[@]}"; do
                    if [ -d "/proc/${spid}" ]; then alive=1; fi
                done
                [ "${alive}" -eq 0 ] && break
                sleep 0.1
            done
            for spid in "${stray_pids[@]}"; do
                if [ -d "/proc/${spid}" ]; then
                    kill -KILL "${spid}" 2>/dev/null || true
                fi
            done
        fi
        die "processes from the extracted artifact still running after shutdown: ${stray}"
    fi
    if ! grep -q 'voicegod: ready' "${log}"; then
        die "isolated daemon log missing ready line"
    fi
    echo "ok:   isolated daemon shut down cleanly (no lingering plugin processes)"

    # --- checksums -----------------------------------------------------------
    check_checksums "${artifact}"
    if [ "${KEEP}" = "1" ]; then
        echo "note: kept release-check prefix: ${work}" >&2
    else
        rm -rf -- "${work}"
    fi
    work=""
    echo "PASS: ${artifact}"
}

for a in "$@"; do
    case "${a}" in
        /*) ;;
        *) a="${CALLER_PWD}/${a}" ;;
    esac
    check_one "${a}"
done
echo "release_check: all checks passed"
