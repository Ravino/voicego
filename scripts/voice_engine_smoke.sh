#!/bin/bash
# voice_engine_smoke.sh — isolated test-daemon SSIP smoke for a native Russian
# engine plugin (lumen, vesper, zarya, kadet, newfon, largo or tremola). Null sink, own socket/pid/runtime
# under the project tmp root; never touches production voicegod, ~/.local or
# any audio device.
#
# Usage: voice_engine_smoke.sh <lumen|vesper|zarya|kadet|newfon|largo|tremola>
# Env overrides:
#   LUMEN_ENGINE_DIR / VESPER_ENGINE_DIR / ZARYA_ENGINE_DIR / KADET_ENGINE_DIR /
#   NEWFON_ENGINE_DIR / LARGO_ENGINE_DIR / TREMOLA_ENGINE_DIR
#       (normalized release input directory)
#   LUMEN_OUT / VESPER_OUT / ZARYA_OUT / KADET_OUT / NEWFON_OUT / LARGO_OUT / TREMOLA_OUT
#       (plugin bundle output directory)
#   LUMEN_TEST_VOICES_DIR / ... / KADET_TEST_VOICES_DIR / LARGO_TEST_VOICES_DIR /
#   TREMOLA_TEST_VOICES_DIR (clean test voice packs)
#   <ENGINE>_SMOKE_KEEP=1 keeps the scratch directory and prints its path.
#
# Steps:
#   1. Build the native plugin + local bundle via cmd/voicego-engine-<name>/
#      build_native.sh and the stub voicegod test binary.
#   2. Create an isolated environment under <repo>/tmp/<prefix>-XXXXXX (0700):
#      config with null output sink, plugin_dir -> copied plugin libexec,
#      [defaults].engine=<name>, isolated HOME/XDG dirs, metrics on an
#      ephemeral loopback port.
#   3. Start voicegod through scripts/start_test_daemon.sh (staleness guard,
#      process group isolation, child plugin guard).
#   4. Drive SSIP: HELLO, LIST OUTPUT_MODULES, X-VOICES, SET OUTPUT_MODULE,
#      SET RATE/PITCH/VOLUME, SPEAK Russian text (expect 225, 701, 702;
#      verify audio_bytes_written_total grows in /metrics), compare slow vs
#      fast rate audio byte counts, and cancel a long utterance mid-stream with
#      STOP (expect 701 then 703, 210, no 702/failure).
#   5. Stop only the daemon process group started here and remove the scratch
#      dir unless the KEEP env var is 1.
set -euo pipefail

ENGINE="${1:-}"
case "${ENGINE}" in
    lumen)
        ENV_PREFIX=LUMEN
        ENGINE_DIR="${LUMEN_ENGINE_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/native-inputs/lumen-amd64}"
        OUT="${LUMEN_OUT:-}"
        VOICES_DIR="${LUMEN_TEST_VOICES_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/lumen-voice-src}"
        DEFAULT_VOICE="yar_premium"
        EXPECTED_VOICES="kira,kira_premium,mila,mila_premium,yar,yar_premium"
        EXPECTED_RATE="22050"
        CONFIG_EXTRA='default_preset = "neutral"'
        ROOT_PREFIX="lm"
        CANCEL_REPEATS=10
        ALLOW_ZERO_CANCEL_BYTES=0
        ;;
    vesper)
        ENV_PREFIX=VESPER
        ENGINE_DIR="${VESPER_ENGINE_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/native-inputs/vesper-amd64}"
        OUT="${VESPER_OUT:-}"
        VOICES_DIR="${VESPER_TEST_VOICES_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/vesper-voice-src}"
        DEFAULT_VOICE="mark"
        EXPECTED_VOICES="mark,taya"
        EXPECTED_RATE="22050"
        CONFIG_EXTRA='backend = "auto"'
        ROOT_PREFIX="vs"
        CANCEL_REPEATS=10
        # Native PSOLA renders the whole utterance before emitting chunks; a
        # STOP issued during that render is observed at render end with zero
        # emitted audio bytes (cancellation still returns 703 cleanly).
        ALLOW_ZERO_CANCEL_BYTES=1
        ;;
    zarya)
        ENV_PREFIX=ZARYA
        ENGINE_DIR="${ZARYA_ENGINE_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/native-inputs/zarya-amd64}"
        OUT="${ZARYA_OUT:-}"
        VOICES_DIR="${ZARYA_TEST_VOICES_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/zarya-voice-src}"
        DEFAULT_VOICE="sonya"
        EXPECTED_VOICES="sonya"
        EXPECTED_RATE="22050"
        CONFIG_EXTRA='default_voice = "sonya"
default_preset = "warm"'
        ROOT_PREFIX="zy"
        # Zarya streams ~300x realtime, so a short utterance can finish before
        # STOP arrives; use long/slow inputs to guarantee a mid-stream STOP.
        CANCEL_REPEATS=1000
        ALLOW_ZERO_CANCEL_BYTES=0
        ;;
    kadet)
        ENV_PREFIX=KADET
        ENGINE_DIR="${KADET_ENGINE_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/native-inputs/kadet-amd64}"
        OUT="${KADET_OUT:-}"
        VOICES_DIR="${KADET_TEST_VOICES_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/kadet-voice-src}"
        DEFAULT_VOICE="egor"
        EXPECTED_VOICES="egor"
        EXPECTED_RATE="22050"
        CONFIG_EXTRA='default_voice = "egor"'
        ROOT_PREFIX="kd"
        CANCEL_REPEATS=1000
        ALLOW_ZERO_CANCEL_BYTES=0
        ;;
    newfon)
        ENV_PREFIX=NEWFON
        ENGINE_DIR="${NEWFON_ENGINE_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/native-inputs/newfon-amd64}"
        OUT="${NEWFON_OUT:-}"
        VOICES_DIR=""
        DEFAULT_VOICE="newfon-male-1"
        EXPECTED_VOICES="newfon-female-1,newfon-female-2,newfon-male-1,newfon-male-2"
        EXPECTED_RATE="10000"
        CONFIG_EXTRA='default_voice = "newfon-male-1"'
        CONFIG_WITH_VOICES_DIR=0
        ROOT_PREFIX="nf"
        CANCEL_REPEATS=1000
        ALLOW_ZERO_CANCEL_BYTES=0
        ;;
    largo)
        ENV_PREFIX=LARGO
        ENGINE_DIR="${LARGO_ENGINE_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/native-inputs/largo-amd64}"
        OUT="${LARGO_OUT:-}"
        VOICES_DIR="${LARGO_TEST_VOICES_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/largo-voice-src}"
        DEFAULT_VOICE="lina"
        EXPECTED_VOICES="dan,lina"
        EXPECTED_RATE="44000"
        CONFIG_EXTRA='default_voice = "lina"
default_preset = "warm"'
        ROOT_PREFIX="lg"
        # Largo synthesizes many times faster than realtime, so a short
        # utterance can finish before STOP arrives; use long/slow inputs so
        # the mid-stream cancel path is reliably exercised.
        CANCEL_REPEATS=1000
        ALLOW_ZERO_CANCEL_BYTES=0
        ;;
    tremola)
        ENV_PREFIX=TREMOLA
        ENGINE_DIR="${TREMOLA_ENGINE_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/native-inputs/tremola-amd64}"
        OUT="${TREMOLA_OUT:-}"
        VOICES_DIR="${TREMOLA_TEST_VOICES_DIR:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/build/tremola-voice-src}"
        DEFAULT_VOICE="diktor"
        EXPECTED_VOICES="diktor,elfy,faraon,gremlin,kapitan,kingkong,mysh,petrovich,pyero,titan"
        EXPECTED_RATE="22050"
        CONFIG_EXTRA='default_voice = "diktor"'
        ROOT_PREFIX="tm"
        # Tremola renders many times faster than realtime; use a long slower
        # utterance so the mid-stream STOP path is reliably exercised.
        CANCEL_REPEATS=1000
        ALLOW_ZERO_CANCEL_BYTES=0
        ;;
    *)
        echo "usage: $0 <lumen|vesper|zarya|kadet|newfon|largo|tremola>" >&2
        exit 2
        ;;
esac

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
# shellcheck source=lib/safe_test_path.sh
. "${HERE}/lib/safe_test_path.sh"

OUT="${OUT:-${REPO}/build/${ENGINE}-plugin}"
GO_BIN="${GO:-go}"
KEEP_VAR="${ENV_PREFIX}_SMOKE_KEEP"
KEEP="${!KEEP_VAR:-0}"

if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    if [ -f "${REPO}/.envrc" ]; then
        # shellcheck disable=SC1091
        . "${REPO}/.envrc"
        GO_BIN="${GO:-go}"
    fi
fi
if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go not found (source ${REPO}/.envrc or set GO)" >&2
    exit 2
fi
if ! command -v python3 >/dev/null 2>&1; then
    echo "FATAL: python3 is required for the SSIP smoke client" >&2
    exit 2
fi

# Voice-pack presence check before building (missing packs skip cleanly).
case "${ENGINE}" in
    lumen)
        if [ ! -f "${VOICES_DIR}/yar/manifest.json" ]; then
            echo "SKIP: lumen voice packs not found under ${VOICES_DIR} (set LUMEN_TEST_VOICES_DIR)" >&2
            exit 0
        fi
        ;;
    vesper)
        if ! find "${VOICES_DIR}" -maxdepth 1 -type f -name '*.vspk' | grep -q .; then
            echo "SKIP: vesper voice banks not found under ${VOICES_DIR} (set VESPER_TEST_VOICES_DIR)" >&2
            exit 0
        fi
        ;;
    zarya)
        if [ ! -f "${VOICES_DIR}/meta.tsv" ] && [ ! -f "${VOICES_DIR}/sonya/meta.tsv" ]; then
            echo "SKIP: zarya voice pack not found under ${VOICES_DIR} (set ZARYA_TEST_VOICES_DIR)" >&2
            exit 0
        fi
        ;;
    kadet)
        if [ ! -f "${VOICES_DIR}/meta.tsv" ] && [ ! -f "${VOICES_DIR}/egor/meta.tsv" ]; then
            echo "SKIP: kadet voice pack not found under ${VOICES_DIR} (set KADET_TEST_VOICES_DIR)" >&2
            exit 0
        fi
        ;;
    newfon)
        ;;
    largo)
        if ! { [ -f "${VOICES_DIR}/lina.lgp" ] || [ -f "${VOICES_DIR}/lina/lina.lgp" ]; } ||
           ! { [ -f "${VOICES_DIR}/dan.lgp" ] || [ -f "${VOICES_DIR}/dan/dan.lgp" ]; }; then
            echo "SKIP: largo voice packs not found under ${VOICES_DIR} (set LARGO_TEST_VOICES_DIR)" >&2
            exit 0
        fi
        ;;
    tremola)
        if [ ! -f "${VOICES_DIR}/pack.json" ] &&
           [ ! -f "${VOICES_DIR}/full/pack.json" ] &&
           [ ! -f "${VOICES_DIR}/tremola/pack.json" ]; then
            echo "SKIP: tremola voice pack not found under ${VOICES_DIR} (set TREMOLA_TEST_VOICES_DIR)" >&2
            exit 0
        fi
        ;;
esac

SAFE_ROOT="$(vg_tmp_root "${REPO}")"
if ! vg_usable_path "${SAFE_ROOT}"; then
    echo "FATAL: scratch root ${SAFE_ROOT} is not usable by plugin discovery" >&2
    echo "       (set TEST_TMP_ROOT to a short user-owned 0700 directory)" >&2
    exit 2
fi
(umask 077; mkdir -p -- "${SAFE_ROOT}")
ROOT="$(umask 077; mktemp -d "${SAFE_ROOT}/${ROOT_PREFIX}-XXXXXX")"
chmod 0700 "${ROOT}"
SOCK="${ROOT}/v.sock"
LOG="${ROOT}/voicegod.log"
INSTALL_BIN="${ROOT}/vg-${ROOT_PREFIX}"
LAUNCHER="${ROOT}/launch.sh"
LIBEXEC="${ROOT}/libexec"
DAEMON_PID=""

mkdir -p "${ROOT}/bin" "${ROOT}/engines" "${ROOT}/outputs" \
    "${ROOT}/home" "${ROOT}/run" "${ROOT}/state" "${ROOT}/data" \
    "${ROOT}/config" "${ROOT}/cache" "${ROOT}/tmp"
chmod 0700 "${ROOT}/home" "${ROOT}/run" "${ROOT}/state" "${ROOT}/data" \
    "${ROOT}/config" "${ROOT}/cache" "${ROOT}/tmp" "${ROOT}/engines" "${ROOT}/outputs"

cleanup() {
    local rc=$?
    trap - EXIT INT TERM HUP
    set +e
    stop_daemon
    if [ "${KEEP}" = "1" ]; then
        echo "[${ENGINE}_smoke] kept test dir: ${ROOT}"
    else
        rm -rf -- "${ROOT}" 2>/dev/null || true
    fi
    exit "${rc}"
}
stop_daemon() {
    local pid="${DAEMON_PID:-}"
    [ -n "${pid}" ] || return 0
    [ -d "/proc/${pid}" ] || return 0
    local exe expected pgid selfpgid
    exe=$(readlink "/proc/${pid}/exe" 2>/dev/null || true)
    exe=${exe% (deleted)}
    expected=$(readlink -f "${INSTALL_BIN}" 2>/dev/null || echo "${INSTALL_BIN}")
    if [ "${exe}" != "${expected}" ] && [ "${exe}" != "${INSTALL_BIN}" ]; then
        echo "WARN: pid ${pid} exe='${exe}' is not our test binary (${INSTALL_BIN}); refusing to signal" >&2
        DAEMON_PID=""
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
    DAEMON_PID=""
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

echo "[1/5] building native ${ENGINE} plugin + local bundle under ${OUT}…"
env "${ENV_PREFIX}_ENGINE_DIR=${ENGINE_DIR}" "${ENV_PREFIX}_OUT=${OUT}" \
    bash "${REPO}/cmd/voicego-engine-${ENGINE}/build_native.sh"
PLUGIN_BIN="${OUT}/voicego-engine-${ENGINE}"
if [ ! -x "${PLUGIN_BIN}" ]; then
    echo "FATAL: native plugin binary missing: ${PLUGIN_BIN}" >&2
    exit 2
fi

echo "[2/5] building stub voicegod test binary and isolated config…"
( cd "${REPO}" && "${GO_BIN}" build -o "${ROOT}/bin/voicegod" ./cmd/voicegod )

printf 'name = "null"\n' > "${ROOT}/outputs/null.toml"
if [ "${CONFIG_WITH_VOICES_DIR:-1}" = "1" ]; then
    cat > "${ROOT}/engines/${ENGINE}.toml" <<EOF
# Isolated smoke config for the ${ENGINE} plugin (local test packs, never shipped).
voices_dir = "${VOICES_DIR}"
${CONFIG_EXTRA}
EOF
else
    cat > "${ROOT}/engines/${ENGINE}.toml" <<EOF
# Isolated smoke config for the ${ENGINE} plugin.
${CONFIG_EXTRA}
EOF
fi
cat > "${ROOT}/voicego.toml" <<EOF
# Isolated test-daemon config: null sink, ${ENGINE} engine, own socket/paths.
[server]
log_level = "info"
log_format = "text"
log_file = ""
queue_size = 64
sink_open_timeout_ms = 1500
pprof_addr = ""
metrics_addr = "127.0.0.1:0"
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
engine = "${ENGINE}"
language = "ru"
voice = "${DEFAULT_VOICE}"
output_module = "null"

[engines]
plugin_dir = "${LIBEXEC}"

[[engines.engine]]
name = "${ENGINE}"
enabled = true
load = "eager"
config = "${ROOT}/engines/${ENGINE}.toml"
validate = "warn"

[[include.output]]
path = "${ROOT}/outputs/null.toml"
EOF
cat > "${LAUNCHER}" <<EOF
#!/bin/bash
export HOME="${ROOT}/home"
export XDG_RUNTIME_DIR="${ROOT}/run"
export XDG_STATE_HOME="${ROOT}/state"
export XDG_DATA_HOME="${ROOT}/data"
export XDG_CONFIG_HOME="${ROOT}/config"
export XDG_CACHE_HOME="${ROOT}/cache"
export TMPDIR="${ROOT}/tmp"
exec "${INSTALL_BIN}" -config "${ROOT}/voicego.toml" >>"${LOG}" 2>&1
EOF
chmod 0700 "${LAUNCHER}"

echo "[3/5] starting isolated test daemon via scripts/start_test_daemon.sh…"
set +e
start_out=$("${REPO}/scripts/start_test_daemon.sh" \
    --procname "vgod-${ROOT_PREFIX}" \
    --socket "${SOCK}" \
    --src-bin "${ROOT}/bin/voicegod" \
    --install-bin "${INSTALL_BIN}" \
    --src-libexec "${OUT}" \
    --libexec "${LIBEXEC}" \
    --launcher "${LAUNCHER}" \
    --engines "${ENGINE}" 2>&1)
start_rc=$?
set -e
printf '%s\n' "${start_out}"
if [ "${start_rc}" -ne 0 ]; then
    echo "FATAL: start_test_daemon.sh failed (rc=${start_rc})" >&2
    [ -f "${LOG}" ] && tail -n 40 "${LOG}" >&2
    exit 2
fi
DAEMON_PID=$(printf '%s\n' "${start_out}" | tail -n 1 | tr -cd '0-9')
if [ -z "${DAEMON_PID}" ] || [ ! -d "/proc/${DAEMON_PID}" ]; then
    echo "FATAL: could not determine test daemon PID" >&2
    [ -f "${LOG}" ] && tail -n 40 "${LOG}" >&2
    exit 2
fi

metrics_addr=""
for _ in $(seq 1 50); do
    if [ -f "${LOG}" ]; then
        metrics_addr=$(sed -n 's/.*msg="voicegod: metrics listening".*addr=\([^ ]*\).*/\1/p' "${LOG}" | tail -n 1 | tr -d '"')
        [ -n "${metrics_addr}" ] && break
    fi
    sleep 0.1
done
if [ -z "${metrics_addr}" ]; then
    echo "FATAL: metrics endpoint address not found in ${LOG}" >&2
    [ -f "${LOG}" ] && tail -n 40 "${LOG}" >&2
    exit 2
fi
echo "test daemon pid=${DAEMON_PID} socket=${SOCK} metrics=${metrics_addr}"

echo "[4/5] driving SSIP smoke (list/voices/speak/rate/pitch/cancel)…"
py_rc=0
python3 - "${SOCK}" "${metrics_addr}" "${ENGINE}" "${DEFAULT_VOICE}" "${EXPECTED_VOICES}" "${EXPECTED_RATE}" "${CANCEL_REPEATS}" "${ALLOW_ZERO_CANCEL_BYTES}" <<'PY' || py_rc=$?
import http.client
import socket
import sys
import threading
import time

sock_path, metrics_addr = sys.argv[1], sys.argv[2]
engine, default_voice, expected_voices_csv, expected_rate, cancel_repeats, allow_zero = sys.argv[3:9]
cancel_repeats = int(cancel_repeats)
allow_zero = allow_zero == "1"
expected_voices = sorted(x for x in expected_voices_csv.split(",") if x)


class Frame:
    def __init__(self, code, raw, data, final):
        self.code = code
        self.raw = raw
        self.data = data
        self.final = final

    @property
    def msg_id(self):
        # Continuation lines have their "CCC-" prefix stripped into data, so an
        # event's first data item is the message id (and a 225 reply's first
        # data item is the queued message id).
        if self.data and self.data[0].isdigit():
            return int(self.data[0])
        return None

    def __repr__(self):
        return f"{self.code}:{self.final}:{self.data}"


class SSIP:
    def __init__(self, path):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(5.0)
        self.sock.connect(path)
        self.buf = b""
        self.cond = threading.Condition()
        self.replies = []
        self.events = []
        self.reader_error = None
        self.closed = False
        self.t = threading.Thread(target=self._reader, daemon=True)
        self.t.start()

    def _reader(self):
        pending = []
        try:
            while not self.closed:
                chunk = self.sock.recv(65536)
                if not chunk:
                    break
                self.buf += chunk
                while b"\r\n" in self.buf:
                    line_b, self.buf = self.buf.split(b"\r\n", 1)
                    line = line_b.decode("utf-8", "replace")
                    if len(line) >= 4 and line[3] == "-":
                        pending.append(line)
                        continue
                    if len(line) < 4 or line[3] != " ":
                        pending.append(line)
                        continue
                    pending.append(line)
                    try:
                        code = int(line[:3])
                    except ValueError:
                        pending = []
                        continue
                    data = [x[4:] for x in pending[:-1]]
                    fr = Frame(code, list(pending), data, line[4:])
                    pending = []
                    with self.cond:
                        if 700 <= code < 800:
                            self.events.append(fr)
                        else:
                            self.replies.append(fr)
                        self.cond.notify_all()
        except OSError as exc:
            with self.cond:
                self.reader_error = str(exc)
                self.cond.notify_all()

    def send_raw(self, payload):
        self.sock.sendall(payload)

    def cmd(self, line, want, timeout=5.0):
        self.send_raw(line.encode("utf-8") + b"\r\n")
        return self.wait_reply(want, timeout)

    def wait_reply(self, want, timeout=5.0):
        deadline = time.monotonic() + timeout
        with self.cond:
            while True:
                for i, fr in enumerate(self.replies):
                    if fr.code == want:
                        return self.replies.pop(i)
                rem = deadline - time.monotonic()
                if rem <= 0:
                    raise RuntimeError(
                        f"timeout waiting reply {want}; queued replies={self.replies}; "
                        f"events={self.events[-8:]}; reader_error={self.reader_error}")
                self.cond.wait(rem)

    def mark(self):
        with self.cond:
            return len(self.events)

    def events_since(self, mark):
        with self.cond:
            return list(self.events[mark:])

    def wait_event_any(self, codes, msg_id=None, timeout=10.0):
        deadline = time.monotonic() + timeout
        with self.cond:
            while True:
                for fr in self.events:
                    if fr.code in codes and (msg_id is None or fr.msg_id == msg_id):
                        return fr
                rem = deadline - time.monotonic()
                if rem <= 0:
                    raise RuntimeError(
                        f"timeout waiting event {codes} msg_id={msg_id}; "
                        f"events={self.events[-12:]}; reader_error={self.reader_error}")
                self.cond.wait(rem)

    def speak_start(self, text, timeout=15.0):
        mark = self.mark()
        self.send_raw(b"SPEAK\r\n")
        self.wait_reply(230, timeout)
        self.send_raw(text.encode("utf-8") + b"\r\n.\r\n")
        ack = self.wait_reply(225, timeout)
        msg_id = ack.msg_id
        if msg_id is None:
            raise RuntimeError(f"225 reply lacks message id: {ack}")
        return mark, msg_id

    def speak(self, text, timeout=20.0):
        mark, msg_id = self.speak_start(text, timeout)
        self.wait_event_any({701}, msg_id, timeout)
        self.wait_event_any({702, 703}, msg_id, timeout)
        return mark, msg_id, self.events_for(mark, msg_id)

    def events_for(self, mark, msg_id):
        return [e for e in self.events_since(mark) if e.msg_id == msg_id]

    def close(self):
        self.closed = True
        try:
            self.send_raw(b"QUIT\r\n")
        except OSError:
            pass
        try:
            self.sock.close()
        except OSError:
            pass


def scrape():
    host, port = metrics_addr.rsplit(":", 1)
    conn = http.client.HTTPConnection(host, int(port), timeout=5.0)
    try:
        conn.request("GET", "/metrics")
        resp = conn.getresponse()
        if resp.status != 200:
            raise RuntimeError(f"metrics HTTP status {resp.status}")
        body = resp.read().decode("utf-8", "replace")
    finally:
        conn.close()
    out = {}
    for line in body.splitlines():
        if not line or line.startswith("#"):
            continue
        parts = line.rsplit(None, 1)
        if len(parts) == 2:
            name = parts[0].split("{", 1)[0]
            try:
                out[name] = out.get(name, 0.0) + float(parts[1])
            except ValueError:
                pass
    return out


def wait_metric(key, before, min_delta=1.0, timeout=3.0):
    deadline = time.monotonic() + timeout
    last = before
    while True:
        m = scrape()
        last = m.get(key, 0.0)
        if last - before >= min_delta:
            return m, last - before
        if time.monotonic() >= deadline:
            raise RuntimeError(f"metric {key} did not grow from {before}; last={last}")
        time.sleep(0.02)


def check_events(events, want_codes, label):
    codes = [e.code for e in events]
    if codes != want_codes:
        raise RuntimeError(f"{label}: events={events}, want codes {want_codes}")


client = SSIP(sock_path)
try:
    r = client.cmd("HELLO", 200)
    print(f"SSIP HELLO -> {r.code} {r.final}")

    r = client.cmd("SET self NOTIFICATION all on", 220)
    print(f"SSIP SET NOTIFICATION all on -> {r.code}")

    r = client.cmd("LIST OUTPUT_MODULES", 250)
    modules = r.data
    if engine not in modules:
        raise RuntimeError(f"LIST OUTPUT_MODULES missing {engine}: {modules!r}")
    print(f"SSIP LIST OUTPUT_MODULES -> {modules}")

    r = client.cmd(f"X-VOICES {engine}", 284)
    voice_names = sorted(line.split()[0] for line in r.data if line.strip())
    if voice_names != expected_voices:
        raise RuntimeError(f"X-VOICES {engine} = {r.data!r}, want {expected_voices}")
    print(f"SSIP X-VOICES {engine} -> {r.data}")

    r = client.cmd(f"SET self OUTPUT_MODULE {engine}", 216)
    print(f"SSIP SET OUTPUT_MODULE {engine} -> {r.code}")
    r = client.cmd("SET self LANGUAGE ru", 201)
    r = client.cmd(f"SET self VOICE {default_voice}", 209)
    print(f"SSIP SET LANGUAGE/VOICE -> {r.code} {r.final}")
    if client.cmd("SET self RATE 0", 203).code != 203:
        raise RuntimeError("SET RATE failed")
    if client.cmd("SET self PITCH 0", 204).code != 204:
        raise RuntimeError("SET PITCH failed")
    if client.cmd("SET self VOLUME 0", 218).code != 218:
        raise RuntimeError("SET VOLUME failed")

    phrase = "Привет, это проверка синтеза речи."
    m0 = scrape()
    audio_key = "voicegod_audio_bytes_written_total"
    mark, msg_id, events = client.speak(phrase)
    check_events(events, [701, 702], "warm SPEAK")
    m1, delta = wait_metric(audio_key, m0.get(audio_key, 0.0))
    print(f"SSIP SPEAK warm msg={msg_id} events={[e.code for e in events]} "
          f"audio_bytes+={int(delta)} rate_hz={expected_rate}")
    if delta <= 0:
        raise RuntimeError("warm SPEAK wrote no audio bytes")
    if m1.get("voicegod_requests_failed_total", 0.0) != m0.get("voicegod_requests_failed_total", 0.0):
        raise RuntimeError("warm SPEAK increased requests_failed_total")

    rate_phrase = "Скорость речи проверяется на длинной русской фразе."
    if client.cmd("SET self RATE -80", 203).code != 203:
        raise RuntimeError("SET RATE -80 failed")
    m_slow0 = scrape()
    _, _, ev_slow = client.speak(rate_phrase)
    check_events(ev_slow, [701, 702], "slow SPEAK")
    m_slow1, slow_bytes = wait_metric(audio_key, m_slow0.get(audio_key, 0.0))

    if client.cmd("SET self RATE 80", 203).code != 203:
        raise RuntimeError("SET RATE 80 failed")
    m_fast0 = scrape()
    _, _, ev_fast = client.speak(rate_phrase)
    check_events(ev_fast, [701, 702], "fast SPEAK")
    m_fast1, fast_bytes = wait_metric(audio_key, m_fast0.get(audio_key, 0.0))
    print(f"SSIP SET RATE -80/+80 audio_bytes slow={int(slow_bytes)} fast={int(fast_bytes)}")
    if not (slow_bytes > fast_bytes > 0):
        raise RuntimeError(f"rate change did not alter audio duration: slow={slow_bytes} fast={fast_bytes}")

    if client.cmd("SET self RATE 0", 203).code != 203:
        raise RuntimeError("SET RATE 0 failed")
    if client.cmd("SET self PITCH 40", 204).code != 204:
        raise RuntimeError("SET PITCH 40 failed")
    if client.cmd("SET self VOLUME 30", 218).code != 218:
        raise RuntimeError("SET VOLUME 30 failed")
    m_pitch0 = scrape()
    _, _, ev_pitch = client.speak(phrase)
    check_events(ev_pitch, [701, 702], "pitch SPEAK")
    m_pitch1, pitch_bytes = wait_metric(audio_key, m_pitch0.get(audio_key, 0.0))
    print(f"SSIP SET PITCH 40 VOLUME 30 audio_bytes+={int(pitch_bytes)}")
    if pitch_bytes <= 0:
        raise RuntimeError("pitch SPEAK wrote no audio")
    client.cmd("SET self PITCH 0", 204)
    client.cmd("SET self VOLUME 0", 218)

    # Cancel mid-stream: synthesize a long utterance at slow rate, wait for
    # 701 BEGIN and (for streaming engines) some audio, then STOP. Retry with a
    # longer/slower utterance if the host finished before STOP arrived.
    base = "Это длинная проверка отмены синтеза речи. "
    cancel_ok = False
    cancel_info = ""
    attempts = [(cancel_repeats, -80), (cancel_repeats * 2, -90), (cancel_repeats * 4, -100)]
    for attempt, (repeats, rate) in enumerate(attempts, 1):
        client.cmd(f"SET self RATE {rate}", 203)
        m_c0 = scrape()
        base_bytes = m_c0.get(audio_key, 0.0)
        mark_c, msg_c = client.speak_start(base * repeats, timeout=30.0)
        begin = client.wait_event_any({701, 702, 703}, msg_c, timeout=30.0)
        if begin.code != 701:
            print(f"cancel attempt {attempt}: begin event was {begin.code}; retrying longer/slower")
            continue
        if not allow_zero:
            # Wait briefly for audio to start so STOP cancels mid-stream.
            deadline = time.monotonic() + 2.0
            while time.monotonic() < deadline:
                evs_now = [e.code for e in client.events_for(mark_c, msg_c)]
                if 702 in evs_now or 703 in evs_now:
                    break
                if scrape().get(audio_key, 0.0) > base_bytes:
                    break
                time.sleep(0.01)
        client.send_raw(b"STOP\r\n")
        term = client.wait_event_any({702, 703}, msg_c, timeout=30.0)
        stop_reply = client.wait_reply(210, timeout=5.0)
        evs = client.events_for(mark_c, msg_c)
        if term.code == 703:
            if [e.code for e in evs] != [701, 703]:
                raise RuntimeError(f"cancel attempt {attempt}: events={[e.code for e in evs]}")
            m_c1, _ = wait_metric("voicegod_requests_cancelled_total",
                                  m_c0.get("voicegod_requests_cancelled_total", 0.0))
            cancel_bytes = m_c1.get(audio_key, 0.0) - base_bytes
            if cancel_bytes <= 0 and not allow_zero:
                # STOP arrived before any audio was emitted; retry longer/slower.
                print(f"cancel attempt {attempt}: cancelled before audio (bytes=0); retrying longer/slower")
                continue
            if m_c1.get("voicegod_requests_cancelled_total", 0.0) != \
                    m_c0.get("voicegod_requests_cancelled_total", 0.0) + 1.0:
                raise RuntimeError("requests_cancelled_total did not increase by 1")
            if m_c1.get("voicegod_requests_failed_total", 0.0) != \
                    m_c0.get("voicegod_requests_failed_total", 0.0):
                raise RuntimeError("cancel mid-stream counted as failure")
            cancel_ok = True
            cancel_info = (f"attempt={attempt} chars={len(base) * repeats} rate={rate} "
                           f"events={[e.code for e in evs]} STOP={stop_reply.code} "
                           f"audio_bytes+={int(cancel_bytes)}")
            break
        print(f"cancel attempt {attempt}: 702 END arrived before STOP; retrying longer/slower")
    if not cancel_ok:
        raise RuntimeError("could not cancel mid-stream after 3 attempts")
    print(f"SSIP CANCEL mid-stream ok: {cancel_info}")

    final = scrape()
    print("METRICS "
          f"audio_bytes_written_total={int(final.get('voicegod_audio_bytes_written_total', 0))} "
          f"requests_accepted_total={int(final.get('voicegod_requests_accepted_total', 0))} "
          f"requests_completed={int(final.get('voicegod_requests_completed_total', 0))} "
          f"requests_cancelled={int(final.get('voicegod_requests_cancelled_total', 0))} "
          f"requests_failed={int(final.get('voicegod_requests_failed_total', 0))}")
    if final.get("voicegod_requests_failed_total", 0.0) != 0.0:
        raise RuntimeError("smoke observed non-zero requests_failed_total")
    if final.get("voicegod_requests_cancelled_total", 0.0) < 1.0:
        raise RuntimeError("smoke observed no cancelled request")
    if final.get("voicegod_requests_completed_total", 0.0) < 4.0:
        raise RuntimeError("smoke observed fewer than 4 completed requests")
    if final.get("voicegod_requests_accepted_total", 0.0) < 5.0:
        raise RuntimeError("smoke observed fewer than 5 accepted SPEAK requests")
finally:
    client.close()
print("SSIP_SMOKE_OK")
PY
if [ "${py_rc}" -ne 0 ]; then
    echo "FATAL: SSIP smoke failed (rc=${py_rc})" >&2
    [ -f "${LOG}" ] && tail -n 80 "${LOG}" >&2
    exit 2
fi

echo "[5/5] stopping isolated test daemon and cleaning up…"
stop_daemon

if [ -f "${LOG}" ]; then
    if grep -q 'level=ERROR' "${LOG}"; then
        echo "FATAL: test daemon log contains ERROR lines" >&2
        grep 'level=ERROR' "${LOG}" | tail -n 20 >&2
        exit 2
    fi
fi
echo "SMOKE PASS: ${ENGINE} plugin SSIP smoke succeeded"
