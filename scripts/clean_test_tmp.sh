#!/bin/bash
# clean_test_tmp.sh — remove stale test scratch directories left behind by
# test harnesses.
#
# Before scripts/with_test_tmp.sh, tests built stub plugin binaries into
# os.MkdirTemp("", "voicego*-bin-") under /tmp and never removed them
# (~200 MB per run). This script removes such leftovers owned by the current
# user. It never touches production voicegod paths, sockets or audio state.
#
# By default only directories older than 30 minutes are removed, so a
# concurrently running test invocation is not disturbed. Pass --all to remove
# every matching scratch directory owned by the current user.
#
# Usage:
#   scripts/clean_test_tmp.sh [--all] [--dry-run]
#
# Environment:
#   TEST_TMP_ROOT                 documented override for the scratch root
#   VOICEGO_TEST_TMP_ROOT         internal alias for the scratch root
#                                 (default: <repo>/tmp); abandoned .XX run
#                                 dirs, legacy XX run dirs, stale Python temp
#                                 dirs under .py and legacy voicego*-bin-* /
#                                 voicego-guard-regress.* dirs are cleaned
#                                 with the age guard
#   VOICEGO_CLEAN_LEGACY_TMP_ROOT optional legacy scan root (e.g. /tmp); only
#                                 scanned when explicitly set so a default run
#                                 never touches files outside the project root
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
if [ -n "${VOICEGO_TEST_TMP_ROOT:-}" ]; then
    ROOT="${VOICEGO_TEST_TMP_ROOT}"
elif [ -n "${TEST_TMP_ROOT:-}" ]; then
    ROOT="${TEST_TMP_ROOT}"
else
    ROOT="${REPO}/tmp"
fi
LEGACY_TMP_ROOT="${VOICEGO_CLEAN_LEGACY_TMP_ROOT:-}"

# Refuse unsafe roots outright. An explicit TEST_TMP_ROOT could point
# anywhere, but it must never be /, $HOME or the repository root itself; a
# symlink is resolved before comparison so these guards cannot be bypassed.
REPO_CANON="$(realpath -m -- "${REPO}")"
if [ -z "${ROOT}" ]; then
    echo "FATAL: refusing empty scratch root" >&2
    exit 2
fi
ROOT="$(realpath -m -- "${ROOT}")"
case "${ROOT}" in
    /|"${HOME}"|"${REPO_CANON}")
        echo "FATAL: refusing unsafe cleanup root: ${ROOT}" >&2
        exit 2;;
esac
if [ -n "${LEGACY_TMP_ROOT}" ]; then
    LEGACY_TMP_ROOT="$(realpath -m -- "${LEGACY_TMP_ROOT}")"
    case "${LEGACY_TMP_ROOT}" in
        /|"${HOME}"|"${REPO_CANON}")
            echo "FATAL: refusing unsafe legacy cleanup root: ${LEGACY_TMP_ROOT}" >&2
            exit 2;;
    esac
fi

all=0
dry=0
for arg in "$@"; do
    case "${arg}" in
        --all)     all=1;;
        --dry-run) dry=1;;
        -h|--help)
            echo "usage: $0 [--all] [--dry-run]"
            exit 0;;
        *)
            echo "unknown arg: ${arg}" >&2
            exit 2;;
    esac
done

removed=0
remove_dir() {
    local base=$1 d=$2
    case "${d}" in
        "${base}"/*) ;;
        *) echo "FATAL: refusing to remove outside ${base}: ${d}" >&2; exit 2;;
    esac
    if [ "${dry}" -eq 1 ]; then
        echo "would remove: ${d}"
    else
        echo "removing: ${d}"
        rm -rf -- "${d}"
    fi
    removed=$(( removed + 1 ))
}

# Age filter: default 30 minutes; --all disables it.
age_args=()
if [ "${all}" -eq 0 ]; then
    age_args=(-mmin +30)
fi

# 1. Optional legacy /tmp scan: only when explicitly requested via
# VOICEGO_CLEAN_LEGACY_TMP_ROOT (the default never touches files outside the
# project scratch root).
if [ -n "${LEGACY_TMP_ROOT}" ]; then
    for pattern in 'voicego*-bin-*' 'voicego-guard-regress.*'; do
        if [ -d "${LEGACY_TMP_ROOT}" ]; then
            while IFS= read -r -d '' d; do
                remove_dir "${LEGACY_TMP_ROOT}" "${d}"
            done < <(find "${LEGACY_TMP_ROOT}" -mindepth 1 -maxdepth 1 -type d \
                -user "$(id -u)" -name "${pattern}" "${age_args[@]}" -print0 2>/dev/null)
        fi
    done
fi

# 2. Abandoned run dirs from scripts/with_test_tmp.sh (dot-prefixed two-hex
# leaf). Plain two-hex leaves from older versions are still cleaned.
if [ -d "${ROOT}" ]; then
    while IFS= read -r -d '' d; do
        base=${d##*/}
        case "${base}" in
            .[0-9a-f][0-9a-f]|[0-9a-f][0-9a-f]) remove_dir "${ROOT}" "${d}";;
        esac
    done < <(find "${ROOT}" -mindepth 1 -maxdepth 1 -type d \
        -user "$(id -u)" "${age_args[@]}" -print0 2>/dev/null)
fi

# 3. Legacy harness build dirs that landed directly under the scratch root
# (before with_test_tmp.sh, or when TMPDIR pointed at the old build/tmp root).
if [ -d "${ROOT}" ]; then
    for pattern in 'voicego*-bin-*' 'voicego-guard-regress.*'; do
        while IFS= read -r -d '' d; do
            remove_dir "${ROOT}" "${d}"
        done < <(find "${ROOT}" -mindepth 1 -maxdepth 1 -type d \
            -user "$(id -u)" -name "${pattern}" "${age_args[@]}" -print0 2>/dev/null)
    done
fi

# 4. Stale Python temp dirs under the private dot-directory ROOT/.py created by
# scripts/vg_tmp.py (only entries owned by the current user; same age guard).
if [ -d "${ROOT}/.py" ] && [ ! -L "${ROOT}/.py" ]; then
    while IFS= read -r -d '' d; do
        remove_dir "${ROOT}/.py" "${d}"
    done < <(find "${ROOT}/.py" -mindepth 1 -maxdepth 1 -type d \
        -user "$(id -u)" "${age_args[@]}" -print0 2>/dev/null)
fi

if [ "${removed}" -eq 0 ]; then
    echo "nothing to clean"
else
    echo "${removed} director$([ "${removed}" -eq 1 ] && echo y || echo ies) processed"
fi
