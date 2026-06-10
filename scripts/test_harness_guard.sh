#!/bin/bash
# test_harness_guard.sh — staleness guard for test daemons.
#
# Asserts that the running PID's /proc/<pid>/exe md5 matches the md5 of the
# on-disk binary it was supposedly started from. Used by the test harness
# wrapper to prevent silent OLDER-IMAGE regressions where a daemon survives
# across rebuilds and validates the wrong code.
#
# Two modes:
#
#   1) Single-PID mode (back-compat):
#        scripts/test_harness_guard.sh <pid> <disk_binary_path>
#      Compares /proc/<pid>/exe md5sum vs <disk_binary_path> md5sum.
#
#   2) All-children mode (Option C, exact-match, no substring traps):
#        scripts/test_harness_guard.sh --all-children <parent_pid> <libexec_dir>
#      Walks every direct + grand-child of <parent_pid>. For each child,
#      reads the kernel-authoritative basename from /proc/<child>/exe,
#      then looks up "<libexec_dir>/<basename>" on disk. Compares md5sums.
#      Children whose basename does NOT exist in <libexec_dir> are skipped
#      (they are not plugins we own). Exit 99 on any mismatch.
#
#      Why /proc/<pid>/exe + basename instead of `pgrep -f <name>`:
#      `pgrep -f voicego-engine-espeak` substring-matches both
#      voicego-engine-espeak AND voicego-engine-espeak-ng, producing
#      false STALE alerts. /proc/<pid>/exe is the kernel-mapped image,
#      and `basename` of a path is an exact-match string comparison.
#
# Exit codes:
#   0   fresh (all md5sums match)
#  99   STALE (md5sums differ) — load-bearing exit code for harness aborts
#   2   bad invocation or PID/binary missing
set -euo pipefail

usage() {
    cat >&2 <<'EOF'
usage:
  test_harness_guard.sh <pid> <disk_binary_path>
  test_harness_guard.sh --all-children <parent_pid> <libexec_dir>
EOF
}

# ---- single-PID check (back-compat) ----------------------------------------
check_single() {
    local pid=$1 disk=$2
    if [ ! -r "/proc/${pid}/exe" ]; then
        echo "FATAL: /proc/${pid}/exe not readable (pid ${pid} not running?)" >&2
        return 2
    fi
    if [ ! -r "${disk}" ]; then
        echo "FATAL: disk binary ${disk} not readable" >&2
        return 2
    fi
    # /proc/<pid>/exe is a symlink to the original inode the process was
    # exec'd from. md5sum follows the symlink and reads the inode's bytes,
    # which is what we want: it reflects the IMAGE the kernel has mapped,
    # not whatever is at that path on disk today.
    local running_md5 disk_md5
    running_md5=$(md5sum "/proc/${pid}/exe" | awk '{print $1}')
    disk_md5=$(md5sum "${disk}" | awk '{print $1}')
    if [ "${running_md5}" != "${disk_md5}" ]; then
        echo "FATAL: STALE BINARY — /proc/${pid}/exe md5=${running_md5} disk=${disk_md5} (${disk})" >&2
        return 99
    fi
    echo "FRESH: pid=${pid} md5=${running_md5} (matches ${disk})"
    return 0
}

# ---- all-children check (Option C, exact-match) ----------------------------
#
# For each direct + grand-child of <parent_pid>:
#   - resolve /proc/<child>/exe   (kernel-authoritative path)
#   - basename = ${exe_target##*/}   (exact string, no regex)
#   - strip a trailing " (deleted)" if the inode was unlinked after exec
#   - look up "<libexec_dir>/<basename>"; skip if absent (not our plugin)
#   - md5sum /proc/<child>/exe vs <disk>; mismatch ⇒ STALE
#
# Returns 99 on any mismatch, 0 otherwise. A child whose disk binary cannot
# be found in <libexec_dir> is reported as SKIP, not as failure — the parent
# may be a generic helper (sh, python, etc.).
check_all_children() {
    local parent_pid=$1 libexec_dir=$2
    if [ ! -d "/proc/${parent_pid}" ]; then
        echo "FATAL: parent pid ${parent_pid} not running" >&2
        return 2
    fi
    if [ ! -d "${libexec_dir}" ]; then
        echo "FATAL: libexec_dir ${libexec_dir} not a directory" >&2
        return 2
    fi

    # Collect direct + grand-children. (voicegod's plugin tree is one level
    # deep today, but accept grandkids in case a plugin spawns a helper.)
    local -a descendants=()
    mapfile -t descendants < <(pgrep -P "${parent_pid}" 2>/dev/null || true)
    local cp gc
    for cp in "${descendants[@]}"; do
        [ -z "${cp}" ] && continue
        mapfile -t gc < <(pgrep -P "${cp}" 2>/dev/null || true)
        descendants+=( "${gc[@]}" )
    done

    if [ "${#descendants[@]}" -eq 0 ]; then
        echo "WARN: no children of pid ${parent_pid} found" >&2
        return 0
    fi

    local seen=" "
    local any_fail=0
    local checked=0
    for cp in "${descendants[@]}"; do
        [ -z "${cp}" ] && continue
        case "${seen}" in *" ${cp} "*) continue;; esac
        seen="${seen}${cp} "

        local exe_link="/proc/${cp}/exe"
        [ ! -r "${exe_link}" ] && continue
        local exe_target exe_basename
        exe_target=$(readlink "${exe_link}" 2>/dev/null || true)
        [ -z "${exe_target}" ] && continue
        exe_basename=${exe_target##*/}
        # Strip " (deleted)" suffix kernel appends when inode is unlinked.
        exe_basename=${exe_basename% (deleted)}

        local disk="${libexec_dir}/${exe_basename}"
        if [ ! -f "${disk}" ]; then
            echo "SKIP:  pid=${cp} basename=${exe_basename} (no matching disk binary in ${libexec_dir})"
            continue
        fi

        local running_md5 disk_md5
        running_md5=$(md5sum "${exe_link}" | awk '{print $1}')
        disk_md5=$(md5sum "${disk}" | awk '{print $1}')
        if [ "${running_md5}" != "${disk_md5}" ]; then
            echo "FATAL: ${exe_basename} pid=${cp} running=${running_md5} disk=${disk_md5} (${disk})" >&2
            any_fail=1
            continue
        fi
        echo "FRESH: ${exe_basename} pid=${cp} md5=${running_md5}"
        checked=$(( checked + 1 ))
    done

    if [ "${any_fail}" -ne 0 ]; then
        return 99
    fi
    echo "OK: ${checked} plugin child PID(s) verified FRESH under ${libexec_dir}"
    return 0
}

# ---- entry point -----------------------------------------------------------
if [ "${1:-}" = "--all-children" ]; then
    shift
    if [ $# -ne 2 ]; then
        usage; exit 2
    fi
    check_all_children "$1" "$2"
    exit $?
fi

if [ $# -ne 2 ]; then
    usage; exit 2
fi
check_single "$1" "$2"
exit $?
