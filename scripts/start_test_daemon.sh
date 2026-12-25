#!/bin/bash
# start_test_daemon.sh — wrapped test daemon startup with staleness guard.
#
# Procedure:
#   1. Stop a PREVIOUS test daemon recorded in <socket>.pid, after verifying
#      that PID's /proc/<pid>/exe is exactly --install-bin. Never matches or
#      kills by process name; a process started by another run is only
#      signalled if this script recorded its PID in the pidfile.
#   2. Remove the socket file specified by --socket.
#   3. Copy LATEST disk binaries:
#        SRC voicegod              -> --install-bin
#        SRC plugin dir            -> --libexec
#   4. Launch via the supplied --launcher script (e.g. launch-t1.sh) in its
#      own session/process group (setsid), so teardown releases only our own
#      process group.
#   5. Wait for the --socket to be accepting connections (up to 15 s).
#   6. Run test_harness_guard.sh against:
#        - the new voicegod PID (resolved by exact /proc/<pid>/exe match) +
#          --install-bin
#        - every plugin child PID + matching libexec binary
#      Abort exit 99 on any mismatch. The daemon PID is recorded in
#      <socket>.pid for the next invocation.
#
# DO NOT touch production voicegod (pid 843438 / ~/.local/bin/voicegod).
# This script refuses to operate if --install-bin resolves to a path under
# ~/.local/bin/ — a hard belt-and-braces lock.
#
# --libexec must satisfy plugin discovery's ancestor-chain permission rule:
# owned by the current user (or root) with no group/world-writable directory
# all the way to /. A checkout under a group-writable ancestor (for example
# /www/voicego mode 0770) is NOT usable for plugins; fix the checkout mode
# (chmod g-w) or use a short safe user-owned directory (TEST_TMP_ROOT) and
# point the daemon config's [engines].plugin_dir at the same path.
#
# Usage:
#   scripts/start_test_daemon.sh \
#     --procname vgod-t1bin \
#     --socket /www/voicego/tmp/voicego-test/voicego-t1.sock \
#     --src-bin /www/voicego/voicegod \
#     --install-bin /www/voicego/tmp/voicego-test/vgod-t1bin \
#     --src-libexec /www/voicego/build/plugins \
#     --libexec /www/voicego/tmp/voicego-test/libexec \
#     --launcher /www/voicego/tmp/voicego-test/launch-t1.sh \
#     [--skip-plugin-copy]    # skip if disk build not present
#     [--engines espeak-ng]         # only copy/check matching plugin pids
#                                   # (default: core espeak-ng; add optional
#                                   # out-of-core names explicitly, e.g.
#                                   # --engines espeak-ng,espeak)
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GUARD="${HERE}/test_harness_guard.sh"
# shellcheck source=lib/safe_test_path.sh
. "${HERE}/lib/safe_test_path.sh"

procname=""
socket=""
src_bin=""
install_bin=""
src_libexec=""
libexec=""
launcher=""
engines="espeak-ng"
skip_plugin_copy=0

while [ $# -gt 0 ]; do
    case "$1" in
        --procname)         procname=$2; shift 2;;
        --socket)           socket=$2; shift 2;;
        --src-bin)          src_bin=$2; shift 2;;
        --install-bin)      install_bin=$2; shift 2;;
        --src-libexec)      src_libexec=$2; shift 2;;
        --libexec)          libexec=$2; shift 2;;
        --launcher)         launcher=$2; shift 2;;
        --engines)          engines=$2; shift 2;;
        --skip-plugin-copy) skip_plugin_copy=1; shift;;
        *) echo "unknown arg: $1" >&2; exit 2;;
    esac
done

for v in procname socket src_bin install_bin libexec launcher; do
    if [ -z "${!v}" ]; then
        echo "FATAL: --${v//_/-} required" >&2
        exit 2
    fi
done

case "${install_bin}" in
    /*) ;;
    *) echo "FATAL: install_bin must be an absolute path: ${install_bin}" >&2; exit 2;;
esac
install_bin_abs=$(readlink -m "${install_bin}")

case "${libexec}" in
    /*) ;;
    *) echo "FATAL: libexec must be an absolute path: ${libexec}" >&2; exit 2;;
esac
if ! vg_usable_path "${libexec}"; then
    echo "FATAL: libexec ${libexec} is not usable by plugin discovery (requires a user-owned directory with no group/world-writable ancestor; /tmp may only be a root-owned sticky strict ancestor)." >&2
    echo "       Use e.g. \${TEST_TMP_ROOT:-<repo>/tmp}/voicego-test/libexec (and chmod g-w <repo> if needed) and set [engines].plugin_dir to the same path." >&2
    exit 2
fi

# Belt-and-braces: refuse to operate on production install path.
for prod in "${HOME}/.local/bin/voicegod" "/usr/local/bin/voicegod" "/usr/bin/voicegod"; do
    if [ "${install_bin}" = "${prod}" ] || [ "${install_bin_abs}" = "${prod}" ]; then
        echo "FATAL: install_bin=${install_bin} is a PROD path. Refusing." >&2
        exit 2
    fi
done
case "${procname}" in
    voicegod)
        echo "FATAL: procname=voicegod would match PROD. Refusing." >&2
        exit 2;;
esac

self_pid=$$
self_pgid=$(ps -o pgid= -p "${self_pid}" 2>/dev/null | tr -d ' ' || true)
pidfile="${socket}.pid"

echo "[1/6] checking for a previous test daemon recorded in ${pidfile}…"
if [ -f "${pidfile}" ]; then
    old_pid=$(head -n 1 "${pidfile}" 2>/dev/null | tr -cd '0-9' || true)
    if [ -n "${old_pid}" ] && [ -d "/proc/${old_pid}" ]; then
        # Never signal a process unless its kernel image is exactly the
        # --install-bin this harness installed. (A running image may show
        # " (deleted)" after install_bin was atomically replaced.)
        old_exe=$(readlink "/proc/${old_pid}/exe" 2>/dev/null || true)
        old_exe_clean=${old_exe% (deleted)}
        install_bin_resolved=$(readlink -f "${install_bin_abs}" 2>/dev/null || echo "${install_bin_abs}")
        if [ "${old_exe_clean}" != "${install_bin_abs}" ] && [ "${old_exe_clean}" != "${install_bin_resolved}" ]; then
            echo "FATAL: ${pidfile} pid ${old_pid} exe='${old_exe}' is not ${install_bin_abs}; refusing to signal it." >&2
            exit 2
        fi
        old_pgid=$(ps -o pgid= -p "${old_pid}" 2>/dev/null | tr -d ' ' || true)
        echo "      stopping recorded test daemon pid=${old_pid} pgid=${old_pgid:-unknown}"
        if [ -n "${old_pgid}" ] && [ "${old_pgid}" != "${self_pgid}" ]; then
            kill -TERM -- "-${old_pgid}" 2>/dev/null || true
        else
            # No distinct process group (e.g. started before setsid use):
            # signal only the recorded daemon PID itself.
            kill -TERM "${old_pid}" 2>/dev/null || true
        fi
        for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
            [ -d "/proc/${old_pid}" ] || break
            sleep 0.2
        done
        if [ -d "/proc/${old_pid}" ]; then
            echo "      pid ${old_pid} ignored SIGTERM; sending SIGKILL to its group"
            if [ -n "${old_pgid}" ] && [ "${old_pgid}" != "${self_pgid}" ]; then
                kill -KILL -- "-${old_pgid}" 2>/dev/null || true
            else
                kill -KILL "${old_pid}" 2>/dev/null || true
            fi
            for i in 1 2 3 4 5 6 7 8 9 10; do
                [ -d "/proc/${old_pid}" ] || break
                sleep 0.2
            done
        fi
        if [ -d "/proc/${old_pid}" ]; then
            echo "FATAL: recorded test daemon pid ${old_pid} survived SIGKILL" >&2
            exit 2
        fi
    else
        echo "      stale pidfile (no live pid); removing"
    fi
    rm -f "${pidfile}"
else
    echo "      no pidfile; nothing to stop (processes not started via this script are never killed)"
fi

echo "[2/6] removing socket ${socket}…"
rm -f "${socket}"

echo "[3/6] copying LATEST disk binaries…"
if [ ! -r "${src_bin}" ]; then
    echo "FATAL: src_bin ${src_bin} not readable" >&2
    exit 2
fi
cp -f "${src_bin}" "${install_bin}"
chmod 750 "${install_bin}"
install_bin_real=$(readlink -f "${install_bin}")
echo "      voicegod: $(md5sum "${install_bin}" | awk '{print $1}')  ${install_bin}"

if [ "${skip_plugin_copy}" -eq 0 ] && [ -n "${src_libexec}" ] && [ -d "${src_libexec}" ]; then
    (umask 077; mkdir -p -- "${libexec}")
    for eng in ${engines//,/ }; do
        src="${src_libexec}/voicego-engine-${eng}"
        dst="${libexec}/voicego-engine-${eng}"
        if [ -r "${src}" ]; then
            cp -f "${src}" "${dst}"
            chmod 750 "${dst}"
            echo "      plugin:   $(md5sum "${dst}" | awk '{print $1}')  ${dst}"
        fi
    done
else
    echo "      (skipping plugin copy — verifying existing libexec)"
    for eng in ${engines//,/ }; do
        dst="${libexec}/voicego-engine-${eng}"
        if [ -r "${dst}" ]; then
            echo "      plugin:   $(md5sum "${dst}" | awk '{print $1}')  ${dst}"
        fi
    done
fi

echo "[4/6] launching ${launcher}…"
if [ ! -x "${launcher}" ]; then
    echo "FATAL: launcher ${launcher} not executable" >&2
    exit 2
fi
# Give the launcher its own session/process group so teardown signals only
# this run's daemon + plugins, never the current shell's group.
launch_pgid=""
if command -v setsid >/dev/null 2>&1; then
    nohup setsid "${launcher}" >/dev/null 2>&1 &
    launcher_pid=$!
    launch_pgid=${launcher_pid}
else
    nohup "${launcher}" >/dev/null 2>&1 &
    launcher_pid=$!
fi
disown 2>/dev/null || true

stop_launched_group() {
    if [ -n "${launch_pgid}" ] && [ "${launch_pgid}" != "${self_pgid}" ]; then
        kill -TERM -- "-${launch_pgid}" 2>/dev/null || true
    else
        kill -TERM "${launcher_pid}" 2>/dev/null || true
    fi
}

echo "[5/6] waiting for socket ${socket}…"
deadline=$(( $(date +%s) + 15 ))
while [ "$(date +%s)" -lt "${deadline}" ]; do
    if [ -S "${socket}" ]; then
        # confirm accept by trying a no-op connect via /bin/true under socat or python
        if python3 -c "
import socket, sys
s = socket.socket(socket.AF_UNIX)
s.settimeout(1.0)
try:
    s.connect('${socket}')
    s.close()
    sys.exit(0)
except Exception:
    sys.exit(1)
" 2>/dev/null; then
            break
        fi
    fi
    sleep 0.2
done
if [ ! -S "${socket}" ]; then
    echo "FATAL: socket ${socket} never appeared" >&2
    stop_launched_group
    exit 2
fi

# Resolve the daemon PID by exact kernel image path (/proc/<pid>/exe). This
# never matches by process name and ignores unrelated binaries.
daemon_pid=""
match_count=0
for d in /proc/[0-9]*; do
    pid=${d##*/}
    [ "${pid}" = "${self_pid}" ] && continue
    exe=$(readlink "${d}/exe" 2>/dev/null || true)
    exe_clean=${exe% (deleted)}
    if [ "${exe_clean}" = "${install_bin_real}" ] || [ "${exe_clean}" = "${install_bin_abs}" ]; then
        daemon_pid=${pid}
        match_count=$(( match_count + 1 ))
    fi
done
if [ "${match_count}" -ne 1 ]; then
    echo "FATAL: expected exactly 1 running process for ${install_bin_real}, found ${match_count}" >&2
    stop_launched_group
    exit 2
fi
printf '%s\n' "${daemon_pid}" > "${pidfile}"

echo "[6/6] STALENESS GUARD on daemon pid ${daemon_pid}…"
"${GUARD}" "${daemon_pid}" "${install_bin}"

# Walk every direct/indirect child PID and guard any that maps to a binary
# in ${libexec}. Delegates to test_harness_guard.sh --all-children, which
# uses /proc/<pid>/exe basename (exact match, kernel-authoritative) to find
# the matching on-disk binary. This avoids the substring trap that bites
# `pgrep -f voicego-engine-espeak` (matches both espeak AND espeak-ng).
"${GUARD}" --all-children "${daemon_pid}" "${libexec}"

echo "OK: test daemon ${procname} pid=${daemon_pid} socket=${socket} verified FRESH."
echo "${daemon_pid}"
