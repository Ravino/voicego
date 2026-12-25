#!/bin/bash
# measure_idle_rss.sh — OS-level idle RSS / idle-connection budget check.
#
# Measures the voicegod daemon's VmRSS with 0, 10, 50 and 100 idle SSIP
# connections (each sends HELLO and then stays silent). Budgets from the
# latency-gates contract §3.3:
#   - idle daemon, no clients, null sink, stub engine: <= 30 MB VmRSS;
#   - 100 idle HELLO connections:                     <= 45 MB VmRSS
#     (30 MB idle + 100 * 128 KiB per-session ceiling = 42.8 MB, rounded);
#   - per-idle-session RSS slope (between sampled nonzero stages):
#                                                     <= 128 KiB/session.
#
# SAFETY / ISOLATION (mandatory):
#   * Run only through the /live-test-style isolated test-daemon harness.
#   * Builds STUB binaries (default tags; null sink, stub engine), copies them
#     into the project temp root (<repo>/tmp/voicego-test by default) and
#     starts the daemon through
#     scripts/start_test_daemon.sh (recorded pidfile, staleness guard, no
#     production path, no kill-by-name).
#   * Never touches the production voicegod, ~/.config/voicego, the production
#     socket, ALSA/JACK/PipeWire/speech-dispatcher or the live session bus.
#   * Terminates only the process group it started, after verifying
#     /proc/<pid>/exe is the test binary.
#   * Plugin binaries live in a directory whose ancestor chain is safe for
#     plugin discovery (prefers ${ROOT}/libexec when safe, otherwise a unique
#     0700 dir under the safe project root reported by
#     scripts/with_test_tmp.sh --print-root). The isolated config's
#     [engines].plugin_dir and --libexec both point there and it is removed on
#     exit unless --keep.
#   * Not wired into `make gate` (it starts a daemon); raw output + conditions
#     are kept under build/bench/runs/<ts>-idle-rss/.
#
# Usage:
#   scripts/measure_idle_rss.sh [--keep] [--stages 0,10,50,100]
#                               [--idle-budget-mb 30] [--conn100-budget-mb 45]
#                               [--slope-budget-kib 128]
#
# Environment:
#   GO               go command (default: go; source ./.envrc first)
#   VOICEGO_TEST_DIR test daemon root (default: <tmp-root>/voicego-test,
#                    where tmp-root is TEST_TMP_ROOT or <repo>/tmp)
#   VOICEGO_RSS_KEEP 1 keeps the per-run test dir (same as --keep)
#
# Exit codes: 0 all budgets pass; 1 budget failure; 2 usage/startup error.
set -uo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/safe_test_path.sh
. "${REPO}/scripts/lib/safe_test_path.sh"
GO_BIN="${GO:-go}"
TMP_ROOT="${VOICEGO_TEST_TMP_ROOT:-${TEST_TMP_ROOT:-${REPO}/tmp}}"
TEST_DIR="${VOICEGO_TEST_DIR:-${TMP_ROOT}/voicego-test}"
STAGES="0,10,50,100"
IDLE_BUDGET_MB=30
CONN100_BUDGET_MB=45
SLOPE_BUDGET_KIB=128
KEEP="${VOICEGO_RSS_KEEP:-0}"

while [ "$#" -gt 0 ]; do
    case "$1" in
        --keep) KEEP=1; shift;;
        --stages) STAGES=$2; shift 2;;
        --idle-budget-mb) IDLE_BUDGET_MB=$2; shift 2;;
        --conn100-budget-mb) CONN100_BUDGET_MB=$2; shift 2;;
        --slope-budget-kib) SLOPE_BUDGET_KIB=$2; shift 2;;
        -h|--help) sed -n '2,36p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0;;
        *) echo "unknown arg: $1" >&2; exit 2;;
    esac
done

# Refuse production-ish roots outright (belt-and-braces; the default is the
# designated test dir and start_test_daemon.sh has its own prod-path guard).
case "${TEST_DIR}" in
    "${HOME}/.local"*|"/usr/"*|"/etc/"*) echo "FATAL: refusing production test dir: ${TEST_DIR}" >&2; exit 2;;
esac
case "${STAGES}" in
    *[!0-9,]*|"") echo "FATAL: --stages must be a comma-separated list of non-negative integers" >&2; exit 2;;
esac

if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO_BIN} (source ./.envrc or export the local toolchain)" >&2
    exit 2
fi
if ! command -v python3 >/dev/null 2>&1; then
    echo "FATAL: python3 is required for the idle SSIP client" >&2
    exit 2
fi

TS="$(date -u +%Y%m%dT%H%M%SZ)"
OUT_DIR="${VOICEGO_RSS_OUT_DIR:-${REPO}/build/bench/runs/${TS}-idle-rss}"
if [ -e "${OUT_DIR}" ]; then
    OUT_DIR="${OUT_DIR}-$$"
fi
mkdir -p "${OUT_DIR}"

mkdir -p "${TEST_DIR}"
ROOT="${TEST_DIR}/rss-${TS}"
if [ -e "${ROOT}" ]; then
    ROOT="${ROOT}-$$"
fi
mkdir -p "${ROOT}/bin" "${ROOT}/engines" "${ROOT}/outputs"
SOCK="${ROOT}/voicego.sock"
LOG="${ROOT}/voicegod.log"
INSTALL_BIN="${ROOT}/vgod-rss"
LAUNCHER="${ROOT}/launch.sh"
PLUGIN_DIR=""
PLUGIN_DIR_EXTERNAL=0

# Tee everything to the preserved raw output.
exec > >(tee -a "${OUT_DIR}/idle_rss.txt") 2>&1

daemon_pid=""
cleanup() {
    stop_daemon
    if [ -f "${LOG}" ]; then
        cp -f "${LOG}" "${OUT_DIR}/voicegod.log" 2>/dev/null || true
    fi
    if [ "${KEEP}" = "1" ]; then
        echo "[measure_idle_rss] kept test dir: ${ROOT}"
    else
        rm -rf -- "${ROOT}" 2>/dev/null || true
    fi
    if [ "${PLUGIN_DIR_EXTERNAL}" = "1" ] && [ -n "${PLUGIN_DIR}" ]; then
        if [ "${KEEP}" = "1" ]; then
            echo "[measure_idle_rss] kept plugin dir: ${PLUGIN_DIR}"
        else
            rm -rf -- "${PLUGIN_DIR}" 2>/dev/null || true
        fi
    fi
}
stop_daemon() {
    local pid="${daemon_pid:-}"
    [ -n "${pid}" ] || return 0
    [ -d "/proc/${pid}" ] || return 0
    local exe expected pgid selfpgid
    exe=$(readlink "/proc/${pid}/exe" 2>/dev/null || true)
    exe=${exe% (deleted)}
    expected=$(readlink -f "${INSTALL_BIN}" 2>/dev/null || echo "${INSTALL_BIN}")
    if [ "${exe}" != "${expected}" ] && [ "${exe}" != "${INSTALL_BIN}" ]; then
        echo "WARN: pid ${pid} exe='${exe}' is not our test binary (${INSTALL_BIN}); refusing to signal" >&2
        daemon_pid=""
        return 0
    fi
    pgid=$(ps -o pgid= -p "${pid}" 2>/dev/null | tr -d ' ')
    selfpgid=$(ps -o pgid= -p "$$" 2>/dev/null | tr -d ' ')
    if [ -n "${pgid}" ] && [ "${pgid}" = "${pid}" ] && [ "${pgid}" != "${selfpgid}" ]; then
        kill -TERM -- "-${pgid}" 2>/dev/null || true
    else
        kill -TERM "${pid}" 2>/dev/null || true
    fi
    for _ in $(seq 1 50); do
        [ -d "/proc/${pid}" ] || break
        sleep 0.1
    done
    if [ -d "/proc/${pid}" ]; then
        if [ -n "${pgid}" ] && [ "${pgid}" = "${pid}" ] && [ "${pgid}" != "${selfpgid}" ]; then
            kill -KILL -- "-${pgid}" 2>/dev/null || true
        else
            kill -KILL "${pid}" 2>/dev/null || true
        fi
    fi
    daemon_pid=""
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

# Plugin discovery rejects any binary whose ancestor chain is group/world
# writable (for example a checkout under a group-writable /www/voicego), so
# choose a safe libexec dir independent of the test-daemon socket directory.
if vg_usable_path "${ROOT}/libexec"; then
    PLUGIN_DIR="${ROOT}/libexec"
else
    safe_root="$("${REPO}/scripts/with_test_tmp.sh" --print-root 2>/dev/null || true)"
    if [ -z "${safe_root}" ] || ! vg_usable_path "${safe_root}"; then
        echo "FATAL: no safe scratch root for plugin dir (set TEST_TMP_ROOT to a short user-owned path outside group/world-writable ancestors)" >&2
        exit 2
    fi
    PLUGIN_DIR="${safe_root}/rss-libexec-${TS}-$$"
    if ! vg_usable_path "${PLUGIN_DIR}"; then
        echo "FATAL: unsafe plugin dir candidate ${PLUGIN_DIR}" >&2
        exit 2
    fi
    if ! (umask 077; mkdir -p -- "${PLUGIN_DIR}"); then
        echo "FATAL: cannot create plugin dir ${PLUGIN_DIR}" >&2
        exit 2
    fi
    if ! vg_safe_path "${PLUGIN_DIR}"; then
        echo "FATAL: plugin dir ${PLUGIN_DIR} failed path safety check" >&2
        exit 2
    fi
    PLUGIN_DIR_EXTERNAL=1
fi
echo "plugin dir: ${PLUGIN_DIR}"

echo "== measure_idle_rss =="
GO="${GO_BIN}" \
CONDITIONS_AUDIO_NOTE="isolated stub test daemon started via scripts/start_test_daemon.sh (null sink, stub engine, socket + pidfile under ${TEST_DIR}); no audio device or production path touched" \
"${REPO}/scripts/bench_conditions.sh" \
    "scripts/measure_idle_rss.sh --stages ${STAGES} --idle-budget-mb ${IDLE_BUDGET_MB} --conn100-budget-mb ${CONN100_BUDGET_MB} --slope-budget-kib ${SLOPE_BUDGET_KIB}" \
    > "${OUT_DIR}/CONDITIONS.txt"
cat "${OUT_DIR}/CONDITIONS.txt"
echo

# ---- build stub binaries into the isolated test dir ------------------------
echo "[1/5] building stub voicegod + voicego-engine-stub (null sink, stub engine)…"
if ! (cd "${REPO}" && "${GO_BIN}" build -o "${ROOT}/bin/voicegod" ./cmd/voicegod); then
    echo "FATAL: go build ./cmd/voicegod failed" >&2
    exit 2
fi
if ! (cd "${REPO}" && "${GO_BIN}" build -o "${ROOT}/bin/voicego-engine-stub" ./cmd/voicego-engine-stub); then
    echo "FATAL: go build ./cmd/voicego-engine-stub failed" >&2
    exit 2
fi

# ---- config: null sink, stub engine, isolated socket -----------------------
echo "[2/5] writing isolated config under ${ROOT}…"
printf 'name = "null"\n' > "${ROOT}/outputs/null.toml"
printf 'mode = "silence"\n' > "${ROOT}/engines/stub.toml"
cat > "${ROOT}/voicego.toml" <<EOF
# Isolated RSS-measurement test config (null sink, stub engine, no audio).
[server]
log_level = "info"
queue_size = 64
sink_open_timeout_ms = 1500
pprof_addr = ""
metrics_interval = "0s"
sink_prewarm = true

[transports.unix]
enabled = true
path = "${SOCK}"
mtls_enabled = false

[transports.tcp]
enabled = false

[ssip.limits]
max_connections = 1000
max_connections_per_client = 1000
max_frame_size = 1048576

[defaults]
engine = "stub"
language = "en-US"
voice = "stub-en-us"
output_module = "null"

[engines]
plugin_dir = "${PLUGIN_DIR}"

[[engines.engine]]
name = "stub"
enabled = true
load = "eager"
config = "${ROOT}/engines/stub.toml"
validate = "warn"

[[include.output]]
path = "${ROOT}/outputs/null.toml"
EOF
cat > "${LAUNCHER}" <<EOF
#!/bin/bash
exec "${INSTALL_BIN}" -config "${ROOT}/voicego.toml" >>"${LOG}" 2>&1
EOF
chmod 700 "${LAUNCHER}"

# ---- start through the guarded test-daemon harness -------------------------
echo "[3/5] starting isolated test daemon via scripts/start_test_daemon.sh…"
start_out=$("${REPO}/scripts/start_test_daemon.sh" \
    --procname vgod-rss \
    --socket "${SOCK}" \
    --src-bin "${ROOT}/bin/voicegod" \
    --install-bin "${INSTALL_BIN}" \
    --src-libexec "${ROOT}/bin" \
    --libexec "${PLUGIN_DIR}" \
    --launcher "${LAUNCHER}" \
    --engines stub 2>&1)
start_rc=$?
printf '%s\n' "${start_out}"
if [ "${start_rc}" -ne 0 ]; then
    echo "FATAL: start_test_daemon.sh failed (rc=${start_rc}); see log:" >&2
    [ -f "${LOG}" ] && tail -n 30 "${LOG}" >&2
    exit 2
fi
daemon_pid=$(printf '%s\n' "${start_out}" | tail -n 1 | tr -cd '0-9')
if [ -z "${daemon_pid}" ] || [ ! -d "/proc/${daemon_pid}" ]; then
    echo "FATAL: could not determine test daemon PID from start_test_daemon.sh output" >&2
    exit 2
fi
echo "test daemon pid=${daemon_pid} socket=${SOCK}"

# ---- measure VmRSS at 0/10/50/100 idle connections -------------------------
echo "[4/5] measuring VmRSS at idle connection stages ${STAGES}…"
python3 - "${SOCK}" "${daemon_pid}" "${STAGES}" "${IDLE_BUDGET_MB}" "${CONN100_BUDGET_MB}" "${SLOPE_BUDGET_KIB}" <<'PY'
import socket, sys, time

sock_path = sys.argv[1]
pid = int(sys.argv[2])
stages = sorted(int(x) for x in sys.argv[3].split(",") if x != "")
idle_budget_kib = int(sys.argv[4]) * 1024
conn100_budget_kib = int(sys.argv[5]) * 1024
slope_budget_kib = int(sys.argv[6])

def mem_kib(field):
    with open(f"/proc/{pid}/status", "r") as f:
        for line in f:
            if line.startswith(field + ":"):
                return int(line.split()[1])
    raise RuntimeError(f"{field} not found in /proc/{pid}/status")

conns = []
def open_idle_conn():
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(5.0)
    s.connect(sock_path)
    s.sendall(b"HELLO\r\n")
    buf = b""
    while b"\n" not in buf:
        chunk = s.recv(4096)
        if not chunk:
            s.close()
            raise RuntimeError("EOF while waiting for HELLO reply")
        buf += chunk
    if not buf.startswith(b"200"):
        s.close()
        raise RuntimeError(f"unexpected HELLO reply: {buf[:80]!r}")
    conns.append(s)

print(f"{'conns':>6} {'VmRSS_KiB':>10} {'VmRSS_MiB':>10} {'VmHWM_KiB':>10} {'VmHWM_MiB':>10}")
samples = {}
try:
    # Stage 0 is measured before any client connects.
    for target in stages:
        while len(conns) < target:
            open_idle_conn()
        time.sleep(0.75)
        rss = mem_kib("VmRSS")
        hwm = mem_kib("VmHWM")
        samples[target] = rss
        print(f"{target:6d} {rss:10d} {rss/1024.0:10.2f} {hwm:10d} {hwm/1024.0:10.2f}")
finally:
    for s in conns:
        try:
            s.close()
        except Exception:
            pass

failures = []
if 0 in samples and samples[0] > idle_budget_kib:
    failures.append(
        f"idle VmRSS {samples[0]/1024.0:.2f} MB exceeds budget {idle_budget_kib/1024.0:.0f} MB")
if 100 in samples and samples[100] > conn100_budget_kib:
    failures.append(
        f"100-conn VmRSS {samples[100]/1024.0:.2f} MB exceeds budget {conn100_budget_kib/1024.0:.0f} MB")
pos = sorted(n for n in samples if n > 0)
if len(pos) >= 2:
    lo, hi = pos[0], pos[-1]
    slope = (samples[hi] - samples[lo]) / float(hi - lo)
    print(f"per-session RSS slope ({lo}->{hi} conns): {slope:.2f} KiB/session (budget <= {slope_budget_kib} KiB)")
    if slope > slope_budget_kib:
        failures.append(
            f"per-session RSS slope {slope:.2f} KiB exceeds budget {slope_budget_kib} KiB")
else:
    print("per-session RSS slope: skipped (need at least two nonzero stages)")

if failures:
    for f in failures:
        print(f"FAIL: {f}")
    sys.exit(1)
print("PASS: idle RSS and per-idle-connection budgets hold")
PY
py_rc=$?

echo "[5/5] stopping test daemon pid=${daemon_pid} (process group started by harness)…"
stop_daemon

if [ "${py_rc}" -ne 0 ]; then
    echo "measure_idle_rss: FAIL (raw output: ${OUT_DIR}/idle_rss.txt)" >&2
    exit 1
fi
echo "measure_idle_rss: PASS (raw output: ${OUT_DIR}/idle_rss.txt)"
exit 0
