#!/bin/bash
# with_test_tmp.sh — run a command with TMPDIR inside an isolated, cleaned
# scratch directory.
#
# Why: the Go test harnesses build stub plugin binaries at runtime with
# os.MkdirTemp("", "voicego*-bin-") and do not remove them (~200 MB per full
# run). Pointing TMPDIR at a per-run directory under the work tree keeps that
# scratch output out of /tmp and lets the EXIT trap remove it even when a test
# fails. A per-run directory also avoids deleting another concurrently running
# invocation's scratch files.
#
# The run directory is deliberately short (two hex chars): tests use
# os.TempDir() for AF_UNIX sockets and Linux caps sockaddr_un.sun_path at 108
# bytes (107 chars + NUL). A 2-char leaf keeps the longest integration-test
# path at ~101 chars. If TMPDIR is overridden to something longer the script
# refuses to run rather than letting socket binds fail later with a confusing
# ENAMETOOLONG.
#
# Plugin discovery validates every ancestor directory of a plugin binary:
# all components must be owned by root or the current user and must not be
# group/world writable (a root-owned sticky directory such as /tmp is allowed
# only as a strict ancestor). When the configured scratch root cannot satisfy
# that (for example a checkout under a group-writable /www/voicego), this
# script falls back to a short, user-owned 0700 root under $XDG_RUNTIME_DIR or
# /tmp. It never changes permissions of existing directories.
#
# Usage:
#   scripts/with_test_tmp.sh <command> [args...]
#   scripts/with_test_tmp.sh --print-root
#
# The wrapped command also gets private XDG data/config/state/cache dirs under
# the per-run TMPDIR so tests never discover the user's real installed plugins
# or read/write production config/state.
#
# Environment:
#   VOICEGO_TEST_TMP_ROOT  parent scratch dir (default: <repo>/build/tmp)
#   VOICEGO_TEST_KEEP_TMP  if 1, keep the run dir and print its path on stderr
#
# Exit status is the command's exit status.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
# shellcheck source=lib/safe_test_path.sh
. "${HERE}/lib/safe_test_path.sh"

SELECTED_ROOT=""
SELECTED_FALLBACK=0

select_root() {
    local configured="$1" cand canon
    if vg_usable_path "${configured}"; then
        canon="$(realpath -m -- "${configured}")"
        SELECTED_ROOT="${canon}"
        SELECTED_FALLBACK=0
        return 0
    fi
    SELECTED_FALLBACK=1
    if [ -n "${XDG_RUNTIME_DIR:-}" ]; then
        cand="${XDG_RUNTIME_DIR%/}/vgt"
        canon="$(realpath -m -- "${cand}" 2>/dev/null || true)"
        if [ -n "${canon}" ] && [ "${#canon}" -le 20 ] && vg_usable_path "${cand}"; then
            SELECTED_ROOT="${canon}"
            return 0
        fi
    fi
    cand="/tmp/vg-tmp-${VG_EUID}"
    canon="$(realpath -m -- "${cand}" 2>/dev/null || true)"
    if [ -n "${canon}" ] && [ "${#canon}" -le 20 ] && vg_usable_path "${cand}"; then
        SELECTED_ROOT="${canon}"
        return 0
    fi
    return 1
}

CONFIGURED_ROOT="${VOICEGO_TEST_TMP_ROOT:-${REPO}/build/tmp}"
if ! select_root "${CONFIGURED_ROOT}"; then
    echo "FATAL: no safe scratch root available (configured: ${CONFIGURED_ROOT}; tried \$XDG_RUNTIME_DIR/vgt and /tmp/vg-tmp-${VG_EUID})" >&2
    exit 2
fi
ROOT="${SELECTED_ROOT}"

if [ "$#" -eq 1 ] && [ "$1" = "--print-root" ]; then
    printf '%s\n' "${ROOT}"
    exit 0
fi
if [ "$#" -lt 1 ]; then
    echo "usage: $0 <command> [args...]" >&2
    exit 2
fi
if [ "${SELECTED_FALLBACK}" -eq 1 ]; then
    echo "[with_test_tmp] configured scratch root ${CONFIGURED_ROOT} has an unsafe ancestor chain; using ${ROOT}" >&2
fi

# Create missing directories owner-only regardless of the host umask, without
# changing the umask inherited by the wrapped command.
(umask 077; mkdir -p -- "${ROOT}")

run_dir=""
for i in $(seq 0 255); do
    cand=$(printf '%s/%02x' "${ROOT}" $(( ($$ + i) % 256 )))
    if (umask 077; mkdir "${cand}" 2>/dev/null); then
        run_dir="${cand}"
        break
    fi
done
if [ -z "${run_dir}" ]; then
    echo "FATAL: could not create a scratch dir under ${ROOT}" >&2
    exit 2
fi

# Longest socket-using test name in the tree is 49 chars; testing.TempDir adds
# up to 10 random digits + "/001/voicego.sock" (16). Keep the total <=107.
if [ "${#run_dir}" -gt 31 ]; then
    echo "FATAL: TMPDIR ${run_dir} is ${#run_dir} chars (>31); test AF_UNIX sockets would exceed 107 bytes." >&2
    echo "       Set VOICEGO_TEST_TMP_ROOT to a shorter path." >&2
    rmdir "${run_dir}" 2>/dev/null || true
    exit 2
fi

cleanup() {
    # Preserve the wrapped command's exit status regardless of cleanup errors:
    # tests may leave read-only dirs (e.g. a fake HOME with a Go module cache)
    # that need u+rwX before rm -rf can remove them.
    local rc=$?
    trap - EXIT INT TERM HUP
    set +e
    if [ "${VOICEGO_TEST_KEEP_TMP:-0}" = "1" ]; then
        echo "[with_test_tmp] kept ${run_dir}" >&2
    elif [ -n "${run_dir}" ]; then
        chmod -R u+rwX -- "${run_dir}" 2>/dev/null || true
        rm -rf -- "${run_dir}" 2>/dev/null || true
    fi
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

export TMPDIR="${run_dir}"

# Isolate per-user XDG lookups from the real desktop session (the user may
# have plugins installed under $XDG_DATA_HOME/voicego/plugins and production
# config under $XDG_CONFIG_HOME/voicego). HOME is left unchanged so Go tooling
# defaults keep working when the caller did not export GOPATH/GOMODCACHE.
iso="${run_dir}/env"
(umask 077; mkdir -p -- "${iso}/data" "${iso}/config" "${iso}/state" "${iso}/cache")
export XDG_DATA_HOME="${iso}/data"
export XDG_CONFIG_HOME="${iso}/config"
export XDG_STATE_HOME="${iso}/state"
export XDG_CACHE_HOME="${iso}/cache"

# Do not use exec: the EXIT trap must run after the command finishes.
set +e
"$@"
rc=$?
set -e
exit "${rc}"
