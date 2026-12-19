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
#   VOICEGO_TEST_TMP_ROOT         work-tree scratch root (default: <repo>/build/tmp);
#                                 abandoned two-hex run dirs and legacy
#                                 voicego*-bin-* / voicego-guard-regress.* dirs
#                                 under it are cleaned with the same age guard
#   VOICEGO_CLEAN_LEGACY_TMP_ROOT legacy /tmp scan root (default: /tmp; tests
#                                 override this so they never touch real /tmp)
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
ROOT="${VOICEGO_TEST_TMP_ROOT:-${REPO}/build/tmp}"
LEGACY_TMP_ROOT="${VOICEGO_CLEAN_LEGACY_TMP_ROOT:-/tmp}"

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
    local d=$1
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

# 1. Legacy harness build dirs under the legacy tmp root (prefix voicego...-bin-*).
if [ -d "${LEGACY_TMP_ROOT}" ]; then
    while IFS= read -r -d '' d; do
        remove_dir "${d}"
    done < <(find "${LEGACY_TMP_ROOT}" -mindepth 1 -maxdepth 1 -type d \
        -user "$(id -u)" -name 'voicego*-bin-*' "${age_args[@]}" -print0 2>/dev/null)
fi

# 2. Legacy guard regression dirs under the legacy tmp root.
if [ -d "${LEGACY_TMP_ROOT}" ]; then
    while IFS= read -r -d '' d; do
        remove_dir "${d}"
    done < <(find "${LEGACY_TMP_ROOT}" -mindepth 1 -maxdepth 1 -type d \
        -user "$(id -u)" -name 'voicego-guard-regress.*' "${age_args[@]}" -print0 2>/dev/null)
fi

# 3. Abandoned run dirs from scripts/with_test_tmp.sh (two-hex leaf).
if [ -d "${ROOT}" ]; then
    while IFS= read -r -d '' d; do
        base=${d##*/}
        case "${base}" in
            [0-9a-f][0-9a-f]) remove_dir "${d}";;
        esac
    done < <(find "${ROOT}" -mindepth 1 -maxdepth 1 -type d \
        -user "$(id -u)" "${age_args[@]}" -print0 2>/dev/null)
fi

# 4. Legacy harness build dirs that landed directly under the work-tree
# scratch root (before with_test_tmp.sh, or when TMPDIR pointed at build/tmp).
if [ -d "${ROOT}" ]; then
    for pattern in 'voicego*-bin-*' 'voicego-guard-regress.*'; do
        while IFS= read -r -d '' d; do
            remove_dir "${d}"
        done < <(find "${ROOT}" -mindepth 1 -maxdepth 1 -type d \
            -user "$(id -u)" -name "${pattern}" "${age_args[@]}" -print0 2>/dev/null)
    done
fi

if [ "${removed}" -eq 0 ]; then
    echo "nothing to clean"
else
    echo "${removed} director$([ "${removed}" -eq 1 ] && echo y || echo ies) processed"
fi
