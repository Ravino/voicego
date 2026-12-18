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
# Usage:
#   scripts/with_test_tmp.sh <command> [args...]
#
# Environment:
#   VOICEGO_TEST_TMP_ROOT  parent scratch dir (default: <repo>/build/tmp)
#   VOICEGO_TEST_KEEP_TMP  if 1, keep the run dir and print its path on stderr
#
# Exit status is the command's exit status.
set -euo pipefail

if [ "$#" -lt 1 ]; then
    echo "usage: $0 <command> [args...]" >&2
    exit 2
fi

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
ROOT="${VOICEGO_TEST_TMP_ROOT:-${REPO}/build/tmp}"
mkdir -p "${ROOT}"

run_dir=""
for i in $(seq 0 255); do
    cand=$(printf '%s/%02x' "${ROOT}" $(( ($$ + i) % 256 )))
    if mkdir "${cand}" 2>/dev/null; then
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
    if [ "${VOICEGO_TEST_KEEP_TMP:-0}" = "1" ]; then
        echo "[with_test_tmp] kept ${run_dir}" >&2
    else
        rm -rf -- "${run_dir}"
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

export TMPDIR="${run_dir}"

# Do not use exec: the EXIT trap must run after the command finishes.
set +e
"$@"
rc=$?
set -e
exit "${rc}"
