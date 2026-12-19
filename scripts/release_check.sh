#!/bin/bash
# release_check.sh — verify release artifacts in an isolated temp prefix.
#
# Never touches live paths (~/.local/bin/voicegod, /etc/voicego, the running
# audio stack or the systemd user session). Everything is extracted and run
# under build/rc/; the isolated test daemon uses the null sink and a private
# UNIX socket.
#
# Checks per artifact (.tar.gz, .deb, or a stage directory):
#   - unpack and verify the staged file list (voicegod + engine plugins +
#     bundled piper libs + packaged config + systemd units + docs/orca +
#     build-info.txt); tarballs must also carry install.sh/INSTALL.md/LICENSE
#     and .debs must have a consistent control/conffiles set;
#   - `voicegod -version` (runtime version + embedded debug.ReadBuildInfo on
#     the possibly UPX-packed binary);
#   - UPX check (`upx -t` for every staged executable when built with UPX=1);
#   - linkage invariant via scripts/verify_ldd.sh stage mode (UPX binaries are
#     decompressed to a scratch copy for ldd; piper libs must resolve outside
#     the Go module cache);
#   - for tarballs: a per-user install.sh smoke test into a scratch prefix
#     (path rewrite, units, idempotent reinstall, installed -lint, uninstall,
#     --purge-config);
#   - packaged config copied/rewritten into the isolated prefix and run through
#     `voicegod -lint` (no audio, no socket bind);
#   - isolated daemon start with the packaged config switched to the null sink
#     and a private socket; verify X-CAPABILITIES version, X-ENGINES default
#     marker, GET OUTPUT_MODULE, and a SPEAK completion (unless
#     RELEASE_CHECK_SPEAK=0), optionally a second SPEAK on piper when
#     PIPER_MODEL_DIR is set, then shut the daemon down cleanly;
#   - SHA-256 checksum generation/verification (<artifact>.sha256 and
#     SHA256SUMS).
#
# Usage:
#   scripts/release_check.sh [artifact-or-stage ...]
#   scripts/release_check.sh            # newest build/release/*.tar.gz
#   scripts/release_check.sh --help
#
# Environment:
#   ALLOW_MISSING_ENGINES  1 = accept artifacts built with
#                          ALLOW_MISSING_ENGINES=1 (local dry-run; missing
#                          engines are reported as SKIP); release/CI leaves 0
#                          so all four engines are required.
#   RELEASE_CHECK_SPEAK    1 (default) require the isolated SPEAK to complete;
#                          0 only probes control verbs.
#   PIPER_MODEL_DIR        optional piper/sherpa voice model root (a bundle
#                          dir or a dir of bundles); when set and piper is in
#                          the artifact, exercise SET OUTPUT_MODULE piper +
#                          SPEAK 230/225/702. Unset = SKIP.
#   RELEASE_CHECK_ROOT     scratch parent (default <repo>/build/rc; kept short
#                          for AF_UNIX socket path limits)
#   KEEP                   1 = keep the extracted prefix/logs for inspection
#                          (on success and on failure)
#   UPX_CHECK              1 force the UPX check even if build-info lacks a
#                          flag; 0 skip it (offline/no-upx inspection)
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
PIPER_MODEL_DIR="${PIPER_MODEL_DIR:-}"
if [ -n "${PIPER_MODEL_DIR}" ]; then
    case "${PIPER_MODEL_DIR}" in
        /*) ;;
        *) PIPER_MODEL_DIR="${CALLER_PWD}/${PIPER_MODEL_DIR}" ;;
    esac
    if [ ! -d "${PIPER_MODEL_DIR}" ]; then
        echo "FATAL: PIPER_MODEL_DIR is not a directory: ${PIPER_MODEL_DIR}" >&2
        exit 2
    fi
    PIPER_MODEL_DIR="$(cd "${PIPER_MODEL_DIR}" && pwd)"
fi
RC_ROOT="${RELEASE_CHECK_ROOT:-${REPO}/build/rc}"
case "${RC_ROOT}" in
    /*) ;;
    *) RC_ROOT="${CALLER_PWD}/${RC_ROOT}" ;;
esac
mkdir -p "${RC_ROOT}"

if [ "$#" -eq 0 ]; then
    shopt -s nullglob
    cands=("${REPO}"/build/release/voicego-*-linux-*.tar.gz)
    shopt -u nullglob
    if [ "${#cands[@]}" -eq 0 ]; then
        echo "FATAL: no artifact given and no build/release/voicego-*-linux-*.tar.gz found" >&2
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

ENGINES=(espeak-ng espeak rhvoice piper)
daemon_pid=""
launch_pid=""
work=""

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
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

die() {
    echo "FAIL: $*" >&2
    exit 1
}

check_one() {
    local artifact="$1"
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
        first="$(sed -n '1p' "${tar_list}")"
        rootname="${first%%/*}"
        if [ "${rootname}" != "${first}" ] && grep -qxF "${rootname}/usr/bin/voicegod" "${tar_list}"; then
            strip_args=(--strip-components=1)
        fi
        tar -xzf "${artifact}" -C "${root}" ${strip_args[@]+"${strip_args[@]}"} || die "tar extract failed"
    elif [[ "${artifact}" == *.deb ]]; then
        kind="deb"
        command -v dpkg-deb >/dev/null 2>&1 || die "dpkg-deb not found (needed to unpack .deb)"
        dpkg-deb -x "${artifact}" "${root}" || die "dpkg-deb -x failed"
        local pkg ver arch
        pkg="$(dpkg-deb -f "${artifact}" Package 2>/dev/null || true)"
        ver="$(dpkg-deb -f "${artifact}" Version 2>/dev/null || true)"
        arch="$(dpkg-deb -f "${artifact}" Architecture 2>/dev/null || true)"
        [ "${pkg}" = "voicego" ] || die "deb Package=${pkg:-<empty>}, want voicego"
        [ -n "${ver}" ] || die "deb Version is empty"
        [ -n "${arch}" ] || die "deb Architecture is empty"
        local c_maint c_desc c_dep ctrl_dir
        c_maint="$(dpkg-deb -f "${artifact}" Maintainer 2>/dev/null || true)"
        c_desc="$(dpkg-deb -f "${artifact}" Description 2>/dev/null || true)"
        c_dep="$(dpkg-deb -f "${artifact}" Depends 2>/dev/null || true)"
        [ -n "${c_maint}" ] || die "deb Maintainer is empty"
        [ -n "${c_desc}" ] || die "deb Description is empty"
        [ -n "${c_dep}" ] || die "deb Depends is empty"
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
        echo "ok:   deb control: Package=${pkg} Version=${ver} Architecture=${arch} (Depends, conffiles=${conf_list//$'\n'/ })"
    else
        die "unsupported artifact type (expected .tar.gz, .deb or stage dir): ${artifact}"
    fi
    local voicegod="${root}/usr/bin/voicegod"
    [ -f "${voicegod}" ] || die "missing usr/bin/voicegod"
    [ -x "${voicegod}" ] || die "usr/bin/voicegod is not executable"

    # --- build-info / versions ----------------------------------------------
    local info_file="${root}/usr/share/voicego/build-info.txt"
    [ -f "${info_file}" ] || die "missing usr/share/voicego/build-info.txt"
    local info_version="" info_upx="" info_built="" info_skipped=""
    while IFS='=' read -r k v; do
        case "${k}" in
            version) info_version="${v}" ;;
            upx) info_upx="${v}" ;;
            engines_built) info_built="${v}" ;;
            engines_skipped) info_skipped="${v}" ;;
        esac
    done < "${info_file}"
    echo "ok:   build-info: version=${info_version:-<empty>} upx=${info_upx:-<empty>} built=${info_built:-<empty>} skipped=${info_skipped:-<none>}"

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

    # --- file list / engines / piper libs ------------------------------------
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
            die "missing engine plugin binaries: ${missing[*]} (release artifacts require all four; set ALLOW_MISSING_ENGINES=1 only for local dry-runs)"
        fi
    fi
    echo "ok:   engines present: ${present[*]}"

    if [ -f "${root}/usr/libexec/voicego/voicego-engine-piper" ]; then
        local libdir="${root}/usr/libexec/voicego/lib"
        compgen -G "${libdir}/libsherpa-onnx-c-api.so*" >/dev/null 2>&1 || die "missing bundled libsherpa-onnx-c-api.so under usr/libexec/voicego/lib"
        compgen -G "${libdir}/libonnxruntime.so*" >/dev/null 2>&1 || die "missing bundled libonnxruntime.so under usr/libexec/voicego/lib"
        echo "ok:   piper bundled libs present under usr/libexec/voicego/lib"
    fi
    [ -f "${root}/etc/voicego/voicego.toml" ] || die "missing packaged config etc/voicego/voicego.toml"

    # --- packaged layout assertions ------------------------------------------
    local rel f
    for rel in \
        etc/voicego/engines/espeak-ng.toml \
        etc/voicego/engines/espeak.toml \
        etc/voicego/engines/rhvoice.toml \
        etc/voicego/engines/piper.toml \
        etc/voicego/outputs/alsa.toml \
        usr/lib/systemd/user/voicegod.service \
        usr/lib/systemd/user/voicegod.socket \
        usr/share/doc/voicego/INSTALL.md \
        usr/share/doc/voicego/LICENSE \
        usr/share/voicego/piper-models/README \
        usr/share/voicego/examples/systemd/voicegod-socket.conf; do
        [ -f "${root}/${rel}" ] || die "missing packaged file: ${rel}"
    done
    compgen -G "${root}/usr/share/doc/voicego/orca/*" >/dev/null 2>&1 || \
        die "missing Orca add-on files under usr/share/doc/voicego/orca"
    grep -qxF 'ExecStart=/usr/bin/voicegod -config /etc/voicego/voicego.toml' \
        "${root}/usr/lib/systemd/user/voicegod.service" || \
        die "packaged voicegod.service ExecStart does not match the /usr + /etc/voicego layout"
    if [ "${kind}" = "tar" ]; then
        [ -f "${root}/install.sh" ] || die "tarball missing install.sh"
        [ -x "${root}/install.sh" ] || die "tarball install.sh is not executable"
        [ -f "${root}/INSTALL.md" ] || die "tarball missing INSTALL.md"
        [ -f "${root}/LICENSE" ] || die "tarball missing LICENSE"
    fi
    echo "ok:   packaged layout: configs, systemd units, docs/orca, examples, piper-models README"

    # --- optional piper SPEAK model setup ------------------------------------
    local piper_smoke=0
    if [ -n "${PIPER_MODEL_DIR}" ]; then
        if [ -x "${root}/usr/libexec/voicego/voicego-engine-piper" ]; then
            mkdir -p "${work}/home/.local/share/voicego"
            ln -s "${PIPER_MODEL_DIR}" "${work}/home/.local/share/voicego/models"
            piper_smoke=1
            echo "ok:   piper SPEAK smoke enabled with models: ${PIPER_MODEL_DIR}"
        else
            echo "SKIP: piper SPEAK smoke (PIPER_MODEL_DIR set but piper engine absent from artifact)"
        fi
    else
        echo "SKIP: piper SPEAK smoke (set PIPER_MODEL_DIR to a piper voice bundle dir to enable)"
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
        [ ! -e "${inst_units}/voicegod.service" ] || die "install.sh --uninstall left voicegod.service"
        [ -f "${inst_config}/voicego.toml" ] || die "install.sh --uninstall removed config without --purge-config"
        if ! timeout 120 "${inst_env[@]}" "${root}/install.sh" --uninstall --purge-config \
                --prefix "${inst_prefix}" --config-dir "${inst_config}" --systemd-dir "${inst_units}" \
                >/dev/null 2>&1; then
            die "tarball install.sh --uninstall --purge-config failed"
        fi
        [ ! -e "${inst_config}" ] || die "install.sh --uninstall --purge-config left the config dir"
        echo "ok:   tarball install.sh smoke: install/rewrite/idempotent/lint/uninstall/purge"
    else
        echo "SKIP: install.sh smoke (not a tarball artifact)"
    fi

    # --- UPX check -----------------------------------------------------------
    local upx_expected="${info_upx:-}"
    local upx_forced=0
    if [ -n "${UPX_CHECK:-}" ]; then upx_expected="${UPX_CHECK}"; upx_forced=1; fi
    if [ -z "${upx_expected}" ]; then
        if command -v upx >/dev/null 2>&1 && env -u UPX upx -t "${voicegod}" >/dev/null 2>&1; then
            upx_expected=1
        else
            upx_expected=0
        fi
    fi
    if [ "${upx_expected}" = "1" ]; then
        command -v upx >/dev/null 2>&1 || die "UPX check requested but upx command not found"
        for e in "${present[@]}"; do
            env -u UPX upx -t "${root}/usr/libexec/voicego/voicego-engine-${e}" >/dev/null 2>&1 || \
                die "engine ${e} is not UPX-packed (upx -t failed)"
        done
        env -u UPX upx -t "${voicegod}" >/dev/null 2>&1 || die "voicegod is not UPX-packed (upx -t failed)"
        echo "ok:   UPX packed: voicegod + ${#present[@]} engine binaries pass upx -t"
    else
        if [ "${upx_forced}" = "1" ] && [ "${info_upx:-}" = "1" ]; then
            echo "SKIP: UPX check (UPX_CHECK=0 forced off; artifact says upx=1)"
        else
            echo "SKIP: UPX check (artifact built with UPX=0)"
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
    if ! python3 - "${sock}" "${actual_version}" "${RELEASE_CHECK_SPEAK}" "${piper_smoke}" <<'PY'
import socket, sys, time
sock, expected_version = sys.argv[1], sys.argv[2]
want_speak, want_piper = sys.argv[3] == "1", sys.argv[4] == "1"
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

if want_piper:
    if "piper" not in engines:
        raise SystemExit(f"PIPER_MODEL_DIR set but piper is not an enabled engine: {engines}")
    enable_notifications()
    code, lines = command("SET self OUTPUT_MODULE piper")
    if code != 216:
        raise SystemExit(f"SET OUTPUT_MODULE piper -> {code}: {lines}")
    # piper is lazy: SET OUTPUT_MODULE kicks its spawn; wait until its model
    # catalogue appears before SPEAK so voicegod can resolve the voice.
    piper_voices = []
    deadline = time.time() + 60
    while time.time() < deadline:
        code, lines = command("X-VOICES piper")
        if code != 284:
            raise SystemExit(f"X-VOICES piper -> {code}: {lines}")
        piper_voices = [ln[4:].split(" ", 1)[0] for ln in lines
                        if ln.startswith("284-") and ln[4:].strip()]
        if piper_voices:
            break
        time.sleep(0.2)
    if not piper_voices:
        raise SystemExit("piper engine did not publish a voice catalogue within 60s")
    code, lines = command(f"SET self VOICE {piper_voices[0]}")
    if code != 209:
        raise SystemExit(f"SET VOICE {piper_voices[0]} -> {code}: {lines}")
    speak_and_wait("piper release check", "piper", 60)
    print(f"ok:   isolated SPEAK completed on piper via null sink (voice={piper_voices[0]})")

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
    if [ -f "${artifact}" ]; then
        local artifact_dir base hash sha_file sums existing tmp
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
        echo "ok:   sha256 ${hash}  ${base}"
    fi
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
