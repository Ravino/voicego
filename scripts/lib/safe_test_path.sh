#!/bin/bash
# safe_test_path.sh — shared path-safety helpers for the test harness.
# Source this file; do not execute it directly.
#
# These helpers mirror the ancestor-chain permission rule enforced by
# internal/plugin/discovery.go: every existing directory component from the
# path up to / must be a directory owned by root or the current user and must
# not be group/world writable. A root-owned sticky directory (e.g. /tmp) is
# allowed only as a strict ancestor of the path; the final existing path must
# be owned by the current user. Missing trailing components are allowed and
# are expected to be created 0700 by the caller.

if [ -z "${VG_EUID:-}" ]; then
    VG_EUID="$(id -u)"
fi

# vg_safe_path PATH: PATH is absolute after realpath -m and its existing
# components satisfy the plugin-discovery ancestor permission rule.
vg_safe_path() {
    local raw="$1" canon prefix part owner mode statline
    local -a parts
    local i count last seen_missing=0
    canon="$(realpath -m -- "${raw}" 2>/dev/null)" || return 1
    [ -n "${canon}" ] || return 1
    case "${canon}" in
        /*) ;;
        *) return 1 ;;
    esac
    [ "${canon}" != "/" ] || return 1
    IFS='/' read -r -a parts <<< "${canon#/}"
    count=${#parts[@]}
    prefix=""
    for ((i = 0; i < count; i++)); do
        part="${parts[i]}"
        [ -n "${part}" ] || continue
        prefix="${prefix}/${part}"
        last=0
        if [ "${i}" -eq "$((count - 1))" ]; then
            last=1
        fi
        if [ "${seen_missing}" -eq 1 ]; then
            continue
        fi
        if [ ! -e "${prefix}" ] && [ ! -L "${prefix}" ]; then
            seen_missing=1
            continue
        fi
        if [ ! -d "${prefix}" ]; then
            return 1
        fi
        statline="$(stat -c '%u %a' -- "${prefix}" 2>/dev/null)" || return 1
        owner="${statline%% *}"
        mode="${statline##* }"
        if [ "${owner}" != "${VG_EUID}" ] && [ "${owner}" != "0" ]; then
            return 1
        fi
        if (( (8#${mode} & 8#022) != 0 )); then
            # Root-owned sticky shared directory (e.g. /tmp) is acceptable
            # only when it is strictly above the path.
            if [ "${last}" -eq 0 ] && [ "${owner}" = "0" ] &&
                (( (8#${mode} & 8#1000) != 0 )); then
                :
            else
                return 1
            fi
        fi
        # The target directory itself must be user-owned, never a shared dir.
        if [ "${last}" -eq 1 ] && [ "${owner}" != "${VG_EUID}" ]; then
            return 1
        fi
    done
    return 0
}

# vg_usable_path PATH: vg_safe_path plus the nearest existing component is a
# writable, searchable directory so PATH can be used or created.
vg_usable_path() {
    local raw="$1" canon existing
    vg_safe_path "${raw}" || return 1
    canon="$(realpath -m -- "${raw}")" || return 1
    existing="${canon}"
    while [ ! -e "${existing}" ] && [ ! -L "${existing}" ]; do
        existing="$(dirname -- "${existing}")"
    done
    [ -d "${existing}" ] || return 1
    [ -w "${existing}" ] && [ -x "${existing}" ] || return 1
    return 0
}


# vg_tmp_root REPO: resolve the project-local scratch root for test harnesses.
# Precedence: VOICEGO_TEST_TMP_ROOT (internal/Makefile), TEST_TMP_ROOT
# (documented override), then <repo>/tmp. The resolved path is not created
# here; callers that write into it create it owner-only (umask 077).
vg_tmp_root() {
    local repo="${1:?vg_tmp_root requires a repo path}"
    if [ -n "${VOICEGO_TEST_TMP_ROOT:-}" ]; then
        printf '%s\n' "${VOICEGO_TEST_TMP_ROOT}"
    elif [ -n "${TEST_TMP_ROOT:-}" ]; then
        printf '%s\n' "${TEST_TMP_ROOT}"
    else
        printf '%s/tmp\n' "${repo}"
    fi
}
