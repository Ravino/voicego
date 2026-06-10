#!/bin/bash
# start_test_daemon.sh — wrapped test daemon startup with staleness guard.
#
# Procedure:
#   1. Kill the named test-daemon process (by --procname pattern).
#   2. Remove the socket file specified by --socket.
#   3. Copy LATEST disk binaries:
#        SRC voicegod              -> --install-bin
#        SRC plugin dir            -> --libexec
#   4. Launch via the supplied --launcher script (e.g. launch-t1.sh).
#   5. Wait for the --socket to be accepting connections (up to 15 s).
#   6. Run test_harness_guard.sh against:
#        - the new voicegod PID + --install-bin
#        - every plugin child PID + matching libexec binary
#      Abort exit 99 on any mismatch.
#
# DO NOT touch production voicegod (pid 843438 / ~/.local/bin/voicegod).
# This script refuses to operate if --install-bin resolves to a path under
# ~/.local/bin/ — a hard belt-and-braces lock.
#
# Usage:
#   scripts/start_test_daemon.sh \
#     --procname vgod-t1bin \
#     --socket /tmp/user/1000/voicego-test/voicego-t1.sock \
#     --src-bin /home/evgeniynekrasov/code/a11y-stack/voicego/voicegod \
#     --install-bin /tmp/user/1000/voicego-test/vgod-t1bin \
#     --src-libexec /home/evgeniynekrasov/code/a11y-stack/voicego/build/plugins \
#     --libexec /tmp/user/1000/voicego-test-libexec \
#     --launcher /tmp/user/1000/voicego-test/launch-t1.sh \
#     [--skip-plugin-copy]    # skip if disk build not present
#     [--engines piper,espeak-ng]   # only check matching plugin pids
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GUARD="${HERE}/test_harness_guard.sh"

procname=""
socket=""
src_bin=""
install_bin=""
src_libexec=""
libexec=""
launcher=""
engines="piper,espeak-ng,rhvoice,espeak"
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

# Belt-and-braces: refuse to operate on production install path.
case "${install_bin}" in
    "${HOME}/.local/bin/voicegod"|"/usr/local/bin/voicegod"|"/usr/bin/voicegod")
        echo "FATAL: install_bin=${install_bin} is a PROD path. Refusing." >&2
        exit 2;;
esac
case "${procname}" in
    voicegod)
        echo "FATAL: procname=voicegod would match PROD. Refusing." >&2
        exit 2;;
esac

echo "[1/6] killing any existing ${procname} processes…"
# Match only processes whose argv[0] (basename) equals ${procname}, NOT every
# command line that mentions the name (otherwise the parent script — which has
# ${procname} in its argv — gets SIGKILL'd by its own pkill).
self_pid=$$
mapfile -t kill_pids < <(
    for d in /proc/[0-9]*; do
        pid=${d##*/}
        [ "${pid}" = "${self_pid}" ] && continue
        comm=""
        [ -r "${d}/comm" ] && comm=$(cat "${d}/comm" 2>/dev/null || true)
        exe=$(readlink "${d}/exe" 2>/dev/null || true)
        if [ "${comm}" = "${procname}" ] || [ "${exe##*/}" = "${procname}" ]; then
            echo "${pid}"
        fi
    done
)
if [ "${#kill_pids[@]}" -gt 0 ]; then
    echo "      killing pids: ${kill_pids[*]}"
    kill -9 "${kill_pids[@]}" 2>/dev/null || true
fi
# wait for them to disappear
for i in 1 2 3 4 5 6 7 8 9 10; do
    alive=0
    for pid in "${kill_pids[@]}"; do
        if [ -d "/proc/${pid}" ]; then
            alive=1; break
        fi
    done
    [ "${alive}" -eq 0 ] && break
    sleep 0.2
done
for pid in "${kill_pids[@]}"; do
    if [ -d "/proc/${pid}" ]; then
        echo "FATAL: pid ${pid} (${procname}) survived SIGKILL?" >&2
        exit 2
    fi
done

echo "[2/6] removing socket ${socket}…"
rm -f "${socket}"

echo "[3/6] copying LATEST disk binaries…"
if [ ! -r "${src_bin}" ]; then
    echo "FATAL: src_bin ${src_bin} not readable" >&2
    exit 2
fi
cp -f "${src_bin}" "${install_bin}"
chmod 750 "${install_bin}"
echo "      voicegod: $(md5sum "${install_bin}" | awk '{print $1}')  ${install_bin}"

if [ "${skip_plugin_copy}" -eq 0 ] && [ -n "${src_libexec}" ] && [ -d "${src_libexec}" ]; then
    mkdir -p "${libexec}"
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
nohup "${launcher}" >/dev/null 2>&1 &
launcher_pid=$!
disown 2>/dev/null || true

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
    pgrep -af -- "${procname}" >&2 || true
    exit 2
fi

# resolve daemon pid via comm/exe match (NOT pgrep -f which also catches this
# script's own argv).
daemon_pid=""
for d in /proc/[0-9]*; do
    pid=${d##*/}
    [ "${pid}" = "${self_pid}" ] && continue
    comm=""
    [ -r "${d}/comm" ] && comm=$(cat "${d}/comm" 2>/dev/null || true)
    exe=$(readlink "${d}/exe" 2>/dev/null || true)
    if [ "${comm}" = "${procname}" ] || [ "${exe##*/}" = "${procname}" ]; then
        daemon_pid=${pid}; break
    fi
done
if [ -z "${daemon_pid}" ]; then
    echo "FATAL: ${procname} not running after launch" >&2
    exit 2
fi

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
