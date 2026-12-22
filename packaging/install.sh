#!/bin/bash
# install.sh — install VoiceGo from the release tarball.
#
# Tarball layout:
#   install.sh  INSTALL.md  LICENSE  usr/  etc/
#
# Default (per-user, no root):
#   ./install.sh [--prefix ~/.local]
# Installs:
#   $PREFIX/bin/voicegod
#   $PREFIX/bin/voicego                        (control/plugin CLI; when present)
#   $PREFIX/bin/voicego-plugin                 (when present in the payload)
#   $PREFIX/libexec/voicego/voicego-engine-*   (core engine plugins)
#   ${XDG_CONFIG_HOME:-~/.config}/voicego/{voicego.toml,engines/,outputs/}
#       with plugin_dir and config paths rewritten to the install prefix
#   ${XDG_CONFIG_HOME:-~/.config}/systemd/user/voicegod.service (+ .socket)
#       with ExecStart rewritten to the install prefix/config
#   $PREFIX/share/doc/voicego/  (INSTALL.md, LICENSE, orca add-on)
#   $PREFIX/share/voicego/      (systemd examples, build-info.txt,
#                                engines/espeak-ng/plugin.json core metadata)
#
# System-wide (root):
#   sudo ./install.sh --system
# Installs the FHS layout under /usr and /etc/voicego. --prefix/--config-dir
# may be overridden: the installed config and unit ExecStart are rewritten to
# match the chosen prefix and config directory.
#
# Options:
#   --prefix DIR       install prefix (default: $HOME/.local; --system: /usr)
#   --config-dir DIR   config directory (default: ${XDG_CONFIG_HOME:-~/.config}/voicego;
#                      --system: /etc/voicego)
#   --systemd-dir DIR  systemd user unit directory
#                      (default: ${XDG_CONFIG_HOME:-~/.config}/systemd/user;
#                      --system: /usr/lib/systemd/user)
#   --system           system install (defaults: /usr, /etc/voicego, /usr/lib/systemd/user); root
#   --no-units         do not install/remove systemd user units
#   --uninstall        remove installed files (keeps config unless --purge-config)
#   --purge-config     with --uninstall: also remove the config directory
#   -h, --help         show this help
#
# Safety:
#   - Never starts/stops services and never kills processes (no systemctl,
#     pkill or killall). It prints the commands to enable/stop the service.
#   - Never overwrites a differing config or unit silently: the old file is
#     saved as <file>.bak.<timestamp>. Re-running on an identical file is a
#     no-op (idempotent).
#   - Per-user mode needs no root and touches only the chosen prefix and
#     config/systemd directories.
#   - Upgrades and uninstall remove legacy core classic espeak/RHVoice/piper
#     binaries, bundled piper libraries and byte-identical shipped engine
#     configs/docs left by older core releases. Per-user plugin directories and
#     modified or custom configs are never touched.
set -euo pipefail
umask 022

# SHA-256 digests of engine configs and the piper models README shipped in
# releases that bundled classic espeak/RHVoice/piper as core engines. Only
# files whose contents still match these exact digests are removed by legacy
# cleanup.
LEGACY_ESPEAK_CONFIG_SHA256=bf4632ec862c53c22c4bd3f280e3356a7b21952b52536dcb57175303943c4b64
LEGACY_RHVOICE_CONFIG_SHA256=75733fbcacbdd354fafb604962b8ebaa31a6e1953c58292bd310bd2ea3033ca9
LEGACY_PIPER_CONFIG_SHA256=3b415e3034c83243b00656202d1982a09d8455527a32f028c191535394e0c6ed
LEGACY_PIPER_README_SHA256=27cb1c9425c264339ea644c2f49c431d44e07de4d5d50b48d8bba59fde2f2797

SELF_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

SYSTEM=0
UNINSTALL=0
PURGE_CONFIG=0
NO_UNITS=0
PREFIX=""
CONFIG_DIR=""
SYSTEMD_DIR=""

usage() {
    awk 'NR > 1 { if ($0 !~ /^#/) exit; sub(/^# ?/, ""); print }' "${BASH_SOURCE[0]}"
}

die() {
    echo "install.sh: error: $*" >&2
    exit 1
}

warn() {
    echo "install.sh: warning: $*" >&2
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --prefix) PREFIX="${2:?--prefix needs a value}"; shift 2 ;;
        --config-dir) CONFIG_DIR="${2:?--config-dir needs a value}"; shift 2 ;;
        --systemd-dir) SYSTEMD_DIR="${2:?--systemd-dir needs a value}"; shift 2 ;;
        --system) SYSTEM=1; shift ;;
        --no-units) NO_UNITS=1; shift ;;
        --uninstall) UNINSTALL=1; shift ;;
        --purge-config) PURGE_CONFIG=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) die "unknown argument: $1 (see --help)" ;;
    esac
done

abspath() {
    local p=$1
    case "${p}" in
        /*) ;;
        *) p="${PWD}/${p}" ;;
    esac
    # Strip trailing slashes (except root).
    while [ "${p}" != "/" ] && [ "${p%/}" != "${p}" ]; do
        p="${p%/}"
    done
    printf '%s' "${p}"
}

if [ "${SYSTEM}" -eq 1 ]; then
    PREFIX="${PREFIX:-/usr}"
    CONFIG_DIR="${CONFIG_DIR:-/etc/voicego}"
    SYSTEMD_DIR="${SYSTEMD_DIR:-/usr/lib/systemd/user}"
else
    PREFIX="${PREFIX:-${HOME}/.local}"
    CONFIG_DIR="${CONFIG_DIR:-${XDG_CONFIG_HOME:-${HOME}/.config}/voicego}"
    SYSTEMD_DIR="${SYSTEMD_DIR:-${XDG_CONFIG_HOME:-${HOME}/.config}/systemd/user}"
fi
PREFIX="$(abspath "${PREFIX}")"
CONFIG_DIR="$(abspath "${CONFIG_DIR}")"
SYSTEMD_DIR="$(abspath "${SYSTEMD_DIR}")"
DOC_DIR="${PREFIX}/share/doc/voicego"
SHARE_DIR="${PREFIX}/share/voicego"

[ "${PREFIX}" != "/" ] || die "refusing to use / as --prefix"
if [ "${SYSTEM}" -eq 1 ] && [ "$(id -u)" -ne 0 ]; then
    die "--system requires root (run with sudo)"
fi

WORK_DIR=""
cleanup() {
    if [ -n "${WORK_DIR}" ]; then
        rm -rf "${WORK_DIR}"
    fi
    return 0
}
trap cleanup EXIT

# backup_install <src> <dst> <mode> — install src at dst, backing up a
# differing existing file; no-op when contents are already identical.
backup_install() {
    local src=$1 dst=$2 mode=$3
    mkdir -p "$(dirname "${dst}")"
    if [ -f "${dst}" ]; then
        if cmp -s "${src}" "${dst}"; then
            chmod "${mode}" "${dst}" 2>/dev/null || true
            return 0
        fi
        local ts backup
        ts="$(date +%Y%m%d%H%M%S)"
        backup="${dst}.bak.${ts}"
        while [ -e "${backup}" ]; do
            backup="${backup}.1"
        done
        cp -p "${dst}" "${backup}"
        echo "  backed up ${dst} -> ${backup}"
    fi
    local tmp="${dst}.tmp.$$"
    install -m "${mode}" "${src}" "${tmp}"
    mv -f "${tmp}" "${dst}"
}

install_replace() {
    local src=$1 dst=$2 mode=$3
    mkdir -p "$(dirname "${dst}")"
    local tmp="${dst}.tmp.$$"
    install -m "${mode}" "${src}" "${tmp}"
    mv -f "${tmp}" "${dst}"
}

remove_legacy_regular() {
    local path=$1 label=$2
    if [ -f "${path}" ] || [ -L "${path}" ]; then
        rm -f -- "${path}"
        echo "  removed legacy core ${label}: ${path}"
    fi
}

remove_legacy_hash_match() {
    local path=$1 expected=$2 label=$3 actual
    [ -e "${path}" ] || [ -L "${path}" ] || return 0
    if [ -L "${path}" ] || [ ! -f "${path}" ]; then
        echo "  kept ${label} (not a regular file): ${path}"
        return 0
    fi
    if ! command -v sha256sum >/dev/null 2>&1; then
        warn "sha256sum not available; keeping ${label}: ${path}"
        return 0
    fi
    if ! actual="$(sha256sum -- "${path}" 2>/dev/null)"; then
        warn "cannot hash ${label}; keeping it: ${path}"
        return 0
    fi
    actual="${actual%% *}"
    if [ "${actual}" = "${expected}" ]; then
        rm -f -- "${path}"
        echo "  removed legacy core ${label}: ${path}"
    else
        echo "  kept modified or custom ${label}: ${path}"
    fi
}

# cleanup_legacy_core_artifacts — remove files left by older releases that
# bundled classic espeak/RHVoice/piper as core engine plugins. Exact legacy binary/library
# paths and byte-identical legacy configs/docs are removed; optional out-of-core
# plugins under ${XDG_DATA_HOME:-~/.local/share}/voicego/plugins and modified or
# custom configs are untouched.
cleanup_legacy_core_artifacts() {
    local path lib
    for path in \
        "${PREFIX}/libexec/voicego/voicego-engine-espeak" \
        "${PREFIX}/libexec/voicego/voicego-engine-rhvoice" \
        "${PREFIX}/libexec/voicego/voicego-engine-piper"; do
        remove_legacy_regular "${path}" "engine plugin"
    done
    for lib in \
        libsherpa-onnx-c-api.so \
        libsherpa-onnx-cxx-api.so \
        libonnxruntime.so; do
        remove_legacy_regular "${PREFIX}/libexec/voicego/lib/${lib}" "piper library"
    done
    rmdir "${PREFIX}/libexec/voicego/lib" 2>/dev/null || true
    remove_legacy_hash_match "${CONFIG_DIR}/engines/espeak.toml" \
        "${LEGACY_ESPEAK_CONFIG_SHA256}" "classic espeak engine config"
    remove_legacy_hash_match "${CONFIG_DIR}/engines/rhvoice.toml" \
        "${LEGACY_RHVOICE_CONFIG_SHA256}" "RHVoice engine config"
    remove_legacy_hash_match "${CONFIG_DIR}/engines/piper.toml" \
        "${LEGACY_PIPER_CONFIG_SHA256}" "piper engine config"
    remove_legacy_hash_match "${SHARE_DIR}/piper-models/README" \
        "${LEGACY_PIPER_README_SHA256}" "piper models README"
    rmdir "${SHARE_DIR}/piper-models" 2>/dev/null || true
}

sed_repl_escape() {
    printf '%s' "$1" | sed -e 's/[\\&|]/\\&/g'
}

# quote_for_unit <arg> — systemd ExecStart word quoting for paths with spaces.
quote_for_unit() {
    case "$1" in
        *[[:space:]]*) printf '"%s"' "$1" ;;
        *) printf '%s' "$1" ;;
    esac
}

generate_root_config() {
    local dst=$1
    local src="${SELF_DIR}/etc/voicego/voicego.toml"
    [ -f "${src}" ] || die "payload missing: ${src}"
    [ -n "${WORK_DIR}" ] || WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/voicego-install.XXXXXX")"
    local tmp="${WORK_DIR}/voicego.toml"
    local e_prefix e_config
    e_prefix="$(sed_repl_escape "${PREFIX}/libexec/voicego")"
    e_config="$(sed_repl_escape "${CONFIG_DIR}")"
    # Always rewrite the payload's /usr/libexec/voicego and /etc/voicego paths
    # to the actual install locations. For the default --system layout
    # (/usr, /etc/voicego) this is a byte-identical no-op.
    sed -e "s|\"/usr/libexec/voicego\"|\"${e_prefix}\"|g" \
        -e "s|/etc/voicego|${e_config}|g" \
        "${src}" > "${tmp}"
    backup_install "${tmp}" "${dst}" 0644
}

generate_service_unit() {
    local dst=$1
    local src="${SELF_DIR}/usr/lib/systemd/user/voicegod.service"
    [ -f "${src}" ] || die "payload missing: ${src}"
    [ -n "${WORK_DIR}" ] || WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/voicego-install.XXXXXX")"
    local tmp="${WORK_DIR}/voicegod.service"
    local bin_arg cfg_arg exec_line
    bin_arg="$(quote_for_unit "${PREFIX}/bin/voicegod")"
    cfg_arg="$(quote_for_unit "${CONFIG_DIR}/voicego.toml")"
    exec_line="ExecStart=${bin_arg} -config ${cfg_arg}"
    local e_exec
    e_exec="$(sed_repl_escape "${exec_line}")"
    sed -e "s|^ExecStart=.*|${e_exec}|" "${src}" > "${tmp}"
    backup_install "${tmp}" "${dst}" 0644
}

copy_payload_tree() {
    # copy_payload_tree <src-root> <dst-root> [rewrite-root-config]
    local src_root=$1 dst_root=$2 rewrite=${3:-0}
    [ -d "${src_root}" ] || return 0
    local rel
    while IFS= read -r -d '' rel; do
        rel="${rel#./}"
        if [ "${rel}" = "voicego.toml" ] && [ "${rewrite}" -eq 1 ]; then
            generate_root_config "${dst_root}/${rel}"
        else
            backup_install "${src_root}/${rel}" "${dst_root}/${rel}" 0644
        fi
    done < <(cd "${src_root}" && find . -type f -print0 | sort -z)
}

do_install() {
    [ -f "${SELF_DIR}/usr/bin/voicegod" ] || die "payload missing: ${SELF_DIR}/usr/bin/voicegod"
    [ -f "${SELF_DIR}/etc/voicego/voicego.toml" ] || die "payload missing: ${SELF_DIR}/etc/voicego/voicego.toml"

    echo "Installing VoiceGo (${PREFIX})..."
    install_replace "${SELF_DIR}/usr/bin/voicegod" "${PREFIX}/bin/voicegod" 0755
    if [ -f "${SELF_DIR}/usr/bin/voicego" ]; then
        install_replace "${SELF_DIR}/usr/bin/voicego" "${PREFIX}/bin/voicego" 0755
    fi
    if [ -f "${SELF_DIR}/usr/bin/voicego-plugin" ]; then
        install_replace "${SELF_DIR}/usr/bin/voicego-plugin" "${PREFIX}/bin/voicego-plugin" 0755
    fi

    # Core engine plugins.
    local rel
    while IFS= read -r -d '' rel; do
        rel="${rel#./}"
        local src="${SELF_DIR}/usr/libexec/voicego/${rel}"
        local dst="${PREFIX}/libexec/voicego/${rel}"
        install_replace "${src}" "${dst}" 0755
    done < <(cd "${SELF_DIR}/usr/libexec/voicego" && find . -type f -print0 | sort -z)

    # Configuration (back up differing existing files; rewrite /usr/libexec and
    # /etc/voicego paths in voicego.toml to the chosen prefix/config dir for
    # both per-user and system installs).
    copy_payload_tree "${SELF_DIR}/etc/voicego" "${CONFIG_DIR}" 1

    # Documentation, examples and build-info.
    copy_payload_tree "${SELF_DIR}/usr/share/doc/voicego" "${DOC_DIR}" 0
    copy_payload_tree "${SELF_DIR}/usr/share/voicego" "${SHARE_DIR}" 0

    cleanup_legacy_core_artifacts

    # systemd user units.
    if [ "${NO_UNITS}" -eq 0 ]; then
        generate_service_unit "${SYSTEMD_DIR}/voicegod.service"
        if [ -f "${SELF_DIR}/usr/lib/systemd/user/voicegod.socket" ]; then
            backup_install "${SELF_DIR}/usr/lib/systemd/user/voicegod.socket" \
                "${SYSTEMD_DIR}/voicegod.socket" 0644
        fi
    fi

    echo
    echo "Installed VoiceGo:"
    echo "  binary:  ${PREFIX}/bin/voicegod"
    if [ -f "${PREFIX}/bin/voicego" ]; then
        echo "  cli:     ${PREFIX}/bin/voicego"
    fi
    echo "  engines: ${PREFIX}/libexec/voicego/voicego-engine-*"
    echo "  config:  ${CONFIG_DIR}/voicego.toml"
    if [ "${NO_UNITS}" -eq 0 ]; then
        echo "  unit:    ${SYSTEMD_DIR}/voicegod.service"
    fi
    echo
    echo "Validate the configuration (spawns eager engines briefly; no transports):"
    echo "  ${PREFIX}/bin/voicegod -lint -config ${CONFIG_DIR}/voicego.toml"
    echo
    if [ "${NO_UNITS}" -eq 0 ]; then
        if [ "${SYSTEM}" -eq 1 ]; then
            echo "Then, as your user (not root), enable the user service:"
        else
            echo "Enable and start the user service:"
        fi
        echo "  systemctl --user daemon-reload"
        echo "  systemctl --user enable --now voicegod.service"
        echo "  systemctl --user status voicegod.service"
        echo "  journalctl --user -u voicegod -b"
    else
        echo "Start manually with:"
        echo "  ${PREFIX}/bin/voicegod -config ${CONFIG_DIR}/voicego.toml"
    fi
    echo
    echo "See ${DOC_DIR}/INSTALL.md for engine toggles, audio setup and Orca/Gorca."
}

do_uninstall() {
    echo "Uninstalling VoiceGo (${PREFIX})..."
    echo "If the service is running, stop and disable it first:"
    if [ "${SYSTEM}" -eq 1 ]; then
        echo "  (as your user) systemctl --user disable --now voicegod.service"
    else
        echo "  systemctl --user disable --now voicegod.service"
    fi

    rm -f "${PREFIX}/bin/voicegod" "${PREFIX}/bin/voicego" "${PREFIX}/bin/voicego-plugin"
    local e
    rm -f "${PREFIX}/libexec/voicego/voicego-engine-espeak-ng"
    # Clean up legacy core classic espeak/RHVoice/piper files without touching
    # optional out-of-core plugins under the per-user plugin directory.
    cleanup_legacy_core_artifacts
    rmdir "${PREFIX}/libexec/voicego/lib" 2>/dev/null || true
    rmdir "${PREFIX}/libexec/voicego" 2>/dev/null || true
    rmdir "${PREFIX}/bin" 2>/dev/null || true

    if [ "${NO_UNITS}" -eq 0 ]; then
        rm -f "${SYSTEMD_DIR}/voicegod.service" "${SYSTEMD_DIR}/voicegod.socket"
        rmdir "${SYSTEMD_DIR}" 2>/dev/null || true
    fi

    if [ -d "${DOC_DIR}" ]; then
        rm -rf "${DOC_DIR}"
    fi
    # Remove only the files we install under share/voicego; keep user files
    # (for example optional model directories).
    rm -f "${SHARE_DIR}/examples/systemd/voicegod-socket.conf" \
          "${SHARE_DIR}/examples/systemd/voicegod-limits.conf" \
          "${SHARE_DIR}/examples/systemd/README.md" \
          "${SHARE_DIR}/build-info.txt" \
          "${SHARE_DIR}/engines/espeak-ng/plugin.json"
    rmdir "${SHARE_DIR}/engines/espeak-ng" 2>/dev/null || true
    rmdir "${SHARE_DIR}/engines" 2>/dev/null || true
    rmdir "${SHARE_DIR}/examples/systemd" 2>/dev/null || true
    rmdir "${SHARE_DIR}/examples" 2>/dev/null || true
    rmdir "${SHARE_DIR}" 2>/dev/null || true
    rmdir "${PREFIX}/share/doc" 2>/dev/null || true
    rmdir "${PREFIX}/share" 2>/dev/null || true
    rmdir "${PREFIX}/libexec" 2>/dev/null || true

    if [ "${PURGE_CONFIG}" -eq 1 ]; then
        case "${CONFIG_DIR}" in
            ""|"/") die "refusing to purge unsafe config path: ${CONFIG_DIR}" ;;
        esac
        rm -rf "${CONFIG_DIR}"
        echo "Removed config directory ${CONFIG_DIR}."
    else
        echo "Kept configuration in ${CONFIG_DIR} (use --purge-config to remove)."
    fi
    echo "Uninstalled. Backup files (*.bak.*) in ${CONFIG_DIR} were kept if any."
}

if [ "${UNINSTALL}" -eq 1 ]; then
    do_uninstall
else
    do_install
fi
