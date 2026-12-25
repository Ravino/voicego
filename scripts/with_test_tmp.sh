#!/bin/bash
# with_test_tmp.sh — run a command with TMPDIR inside an isolated, cleaned
# scratch directory under the project-local temp root.
#
# Why: the Go test harnesses build stub plugin binaries at runtime with
# os.MkdirTemp("", "voicego*-bin-") and do not remove them (~200 MB per full
# run). Pointing TMPDIR at a per-run directory under <repo>/tmp keeps that
# scratch output off root /tmp and $XDG_RUNTIME_DIR and lets the EXIT trap
# remove it even when a test fails. A per-run directory also avoids deleting
# another concurrently running invocation's scratch files.
#
# The run directory leaf is dot-prefixed two hex chars (".ab"): the dot keeps
# Go package patterns (./...) and gofmt from scanning transient build files,
# and the short name keeps AF_UNIX test socket paths under Linux's 108-byte
# sockaddr_un.sun_path cap. If the selected run directory would be longer than
# 31 chars the script refuses to run rather than letting socket binds fail with
# a confusing ENAMETOOLONG.
#
# Plugin discovery validates every ancestor directory of a plugin binary:
# all components must be owned by root or the current user and must not be
# group/world writable (a root-owned sticky directory such as /tmp is allowed
# only as a strict ancestor). A project-local root such as <repo>/tmp therefore
# requires the checkout itself not to be group/world writable (for example
# `chmod g-w <repo>` if it was created with umask 0007). The script never
# changes permissions of existing directories and never silently falls back to
# /tmp or $XDG_RUNTIME_DIR; if the configured root is unusable it exits 2 with
# an actionable message. Set TEST_TMP_ROOT to a short safe user-owned 0700
# directory to override.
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
#   TEST_TMP_ROOT          documented override for the parent scratch dir
#   VOICEGO_TEST_TMP_ROOT  internal alias (wins over TEST_TMP_ROOT when set)
#                          (default: <repo>/tmp)
#   VOICEGO_TEST_KEEP_TMP  if 1, keep the run dir and print its path on stderr
#
# Exit status is the command's exit status.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
# shellcheck source=lib/safe_test_path.sh
. "${HERE}/lib/safe_test_path.sh"

CONFIGURED_ROOT="$(vg_tmp_root "${REPO}")"
if ! vg_usable_path "${CONFIGURED_ROOT}"; then
    echo "FATAL: scratch root ${CONFIGURED_ROOT} is not usable by plugin discovery (an ancestor directory is group/world writable or not owned by the current user)." >&2
    echo "       Fix permissions (e.g. chmod g-w \"${REPO}\" and \"${CONFIGURED_ROOT}\"), or set TEST_TMP_ROOT to a short safe user-owned 0700 path." >&2
    exit 2
fi
ROOT="$(realpath -m -- "${CONFIGURED_ROOT}")"

if [ "$#" -eq 1 ] && [ "$1" = "--print-root" ]; then
    printf '%s\n' "${ROOT}"
    exit 0
fi
if [ "$#" -lt 1 ]; then
    echo "usage: $0 <command> [args...]" >&2
    exit 2
fi

# Create missing directories owner-only regardless of the host umask, without
# changing the umask inherited by the wrapped command.
(umask 077; mkdir -p -- "${ROOT}")

run_dir=""
for i in $(seq 0 255); do
    cand=$(printf '%s/.%02x' "${ROOT}" $(( ($$ + i) % 256 )))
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
    echo "       Set TEST_TMP_ROOT to a shorter path." >&2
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
