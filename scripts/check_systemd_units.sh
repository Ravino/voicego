#!/bin/bash
# check_systemd_units.sh — static verification of the shipped systemd units and
# their documentation claims (contract §7 S-8). Never starts a daemon or a
# systemd unit; safe to run in CI/gate without a user session bus.
#
# Checks:
#   - voicegod.service / voicegod.service.hardened body parity (comments differ)
#   - required unit keys (Type=notify, watchdog, limits, sandbox, directories)
#   - no removed v1 flags (-f, -audio, -log) in ExecStart
#   - no kill-by-name (pkill/killall) or PartOf= in units
#   - voicegod.socket settings (ListenStream, SocketMode, FileDescriptorName,
#     DirectoryMode, RemoveOnStop, no PartOf)
#   - socket drop-in keys (Requires/After/RuntimeDirectoryPreserve)
#   - docs describe the actual socket/profile paths and shutdown semantics
#   - optional `systemd-analyze verify` syntax check when installed. Benign
#     pre-install/runner warnings are tolerated (missing ExecStart binary,
#     strict user/group name notices, removed-option notices from other units,
#     man-page verification commands); real unit errors still fail.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"

svc="contrib/systemd/voicegod.service"
hard="contrib/systemd/voicegod.service.hardened"
sock="contrib/systemd/voicegod.socket"
conf="contrib/systemd/voicegod-socket.conf"
pkg_svc="packaging/rootfs/usr/lib/systemd/user/voicegod.service"
readme="contrib/systemd/README.md"
deploy="docs/DEPLOYMENT.md"
config_doc="docs/CONFIG.md"

fail=0
note_fail() { echo "FAIL: $*" >&2; fail=1; }

for f in "$svc" "$hard" "$sock" "$conf" "$pkg_svc" "$readme" "$deploy" "$config_doc"; do
    [ -r "$f" ] || { echo "FATAL: missing $f" >&2; exit 2; }
done

assert_key() {
    local file=$1 pattern=$2 desc=$3
    if ! grep -Eq -- "$pattern" "$file"; then
        note_fail "$file missing $desc (pattern: $pattern)"
    fi
}

# --- required service keys -------------------------------------------------
assert_key "$svc" '^Type=notify$' 'Type=notify'
assert_key "$svc" '^NotifyAccess=main$' 'NotifyAccess=main'
assert_key "$svc" '^WatchdogSec=30s$' 'WatchdogSec=30s'
assert_key "$svc" '^TimeoutStartSec=120s$' 'TimeoutStartSec=120s'
assert_key "$svc" '^TimeoutStopSec=15s$' 'TimeoutStopSec=15s'
assert_key "$svc" '^Restart=on-failure$' 'Restart=on-failure'
assert_key "$svc" '^RestartSec=1s$' 'RestartSec=1s'
assert_key "$svc" '^KillMode=mixed$' 'KillMode=mixed'
assert_key "$svc" '^RuntimeDirectory=voicego$' 'RuntimeDirectory=voicego'
assert_key "$svc" '^RuntimeDirectoryMode=0700$' 'RuntimeDirectoryMode=0700'
assert_key "$svc" '^StateDirectory=voicego$' 'StateDirectory=voicego'
assert_key "$svc" '^StateDirectoryMode=0700$' 'StateDirectoryMode=0700'
assert_key "$svc" '^CacheDirectory=voicego$' 'CacheDirectory=voicego'
assert_key "$svc" '^CacheDirectoryMode=0700$' 'CacheDirectoryMode=0700'
assert_key "$svc" '^LimitNOFILE=8192$' 'LimitNOFILE=8192'
assert_key "$svc" '^LimitMEMLOCK=64M$' 'LimitMEMLOCK=64M'
assert_key "$svc" '^LimitRTPRIO=95$' 'LimitRTPRIO=95'
assert_key "$svc" '^Environment=GOMEMLIMIT=36MiB$' 'Environment=GOMEMLIMIT=36MiB'
assert_key "$svc" '^NoNewPrivileges=true$' 'NoNewPrivileges=true'
assert_key "$svc" '^ProtectSystem=strict$' 'ProtectSystem=strict'
assert_key "$svc" '^ProtectHome=read-only$' 'ProtectHome=read-only'
assert_key "$svc" '^PrivateTmp=false$' 'PrivateTmp=false'
assert_key "$svc" '^RestrictRealtime=false$' 'RestrictRealtime=false'
assert_key "$svc" '^ReadWritePaths=.*%S/voicego' 'ReadWritePaths state dir'
assert_key "$svc" '^ReadWritePaths=.*%t/voicego' 'ReadWritePaths runtime dir'
assert_key "$svc" '^ReadWritePaths=.*%C/voicego' 'ReadWritePaths cache dir'
assert_key "$pkg_svc" '^CacheDirectory=voicego$' 'packaged CacheDirectory=voicego'
assert_key "$pkg_svc" '^CacheDirectoryMode=0700$' 'packaged CacheDirectoryMode=0700'
assert_key "$pkg_svc" '^ReadWritePaths=.*%C/voicego' 'packaged ReadWritePaths cache dir'
exec_line=$(grep -E '^ExecStart=' "$svc" || true)
if [ -z "$exec_line" ]; then
    note_fail "$svc missing ExecStart="
else
    echo "$exec_line" | grep -Eq -- '-config([[:space:]]|=)' || note_fail "ExecStart lacks -config"
    if echo "$exec_line" | grep -Eq -- '(^|[[:space:]])(-f|-audio|-log)([[:space:]]|=|$)'; then
        note_fail "ExecStart uses removed v1 flag: $exec_line"
    fi
fi

# --- socket unit -----------------------------------------------------------
assert_key "$sock" '^ListenStream=%t/voicego/voicego\.sock$' 'ListenStream=%t/voicego/voicego.sock'
assert_key "$sock" '^SocketMode=0600$' 'SocketMode=0600'
assert_key "$sock" '^FileDescriptorName=voicego$' 'FileDescriptorName=voicego'
assert_key "$sock" '^DirectoryMode=0700$' 'DirectoryMode=0700'
assert_key "$sock" '^RemoveOnStop=true$' 'RemoveOnStop=true'
if grep -Eq '^PartOf=' "$sock"; then
    note_fail "$sock must not contain PartOf="
fi

# --- socket drop-in --------------------------------------------------------
assert_key "$conf" '^Requires=voicegod\.socket$' 'Requires=voicegod.socket'
assert_key "$conf" '^After=voicegod\.socket$' 'After=voicegod.socket'
assert_key "$conf" '^RuntimeDirectoryPreserve=yes$' 'RuntimeDirectoryPreserve=yes'

# --- no kill-by-name in shipped units -------------------------------------
for f in "$svc" "$sock" "$conf" contrib/systemd/voicegod-limits.conf; do
    if grep -Eq '^[[:space:]]*(pkill|killall)([[:space:]]|$)' "$f"; then
        note_fail "$f contains kill-by-name"
    fi
done

# --- .hardened parity (comments/header may differ) ------------------------
if ! diff -u \
    <(awk '/^\[Unit\]/{f=1} f' "$svc") \
    <(awk '/^\[Unit\]/{f=1} f' "$hard") >/dev/null; then
    note_fail "$hard body differs from $svc"
fi

# --- docs path + semantics consistency ------------------------------------
for doc in "$readme" "$deploy"; do
    for needle in '%t/voicego/voicego.sock' '~/.local/state/voicego/profiles' '$XDG_STATE_HOME/voicego/profiles'; do
        if ! grep -Fq -- "$needle" "$doc"; then
            note_fail "$doc does not document $needle"
        fi
    done
done
if grep -Fq -- 'falls back to `5s`' "$config_doc"; then
    note_fail "$config_doc still claims -shutdown-grace <= 0 falls back to 5s"
fi
grep -Fq -- 'force-abort' "$config_doc" || note_fail "$config_doc does not document -shutdown-grace <= 0 force-abort"
grep -Fq -- '20% of' "$deploy" || note_fail "$deploy does not document the 20% session-drain window"

# --- optional systemd-analyze syntax check --------------------------------
verify_unit() {
    local f=$1 out bad
    if ! command -v systemd-analyze >/dev/null 2>&1; then
        return 0
    fi
    if out=$(systemd-analyze verify "$f" 2>&1); then
        return 0
    fi
    # Pre-install on the gate host the ExecStart binary may not exist and the
    # login user/group name may be non-strict; ignore only those benign lines.
    # Ubuntu runners may also warn about removed options in dependency units
    # (e.g. CPUAccounting=) or fail to render man pages referenced by them.
    bad=$(printf '%s\n' "$out" | grep -Ev \
        '^Accepting user/group name .* does not match strict user/group name rules\.$|^([^:]+: )?Command .* is not executable: No such file or directory$|^([^:]+(:[0-9]+)?: )?Support for option [A-Za-z0-9_]+= has been removed and it is ignored\.?$|^[^:]+: Command ['"'"'"]man .*['"'"'"] failed with code [0-9]+$' || true)
    if [ -n "$bad" ]; then
        echo "$bad" >&2
        return 1
    fi
    return 0
}
verify_unit "$svc" || { note_fail "systemd-analyze verify failed for $svc"; }
verify_unit "$sock" || { note_fail "systemd-analyze verify failed for $sock"; }

if [ "$fail" -ne 0 ]; then
    echo "check_systemd_units: FAILED" >&2
    exit 1
fi
echo "check_systemd_units: ok"
