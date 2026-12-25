#!/bin/bash
# test_jack_dummy_live.sh — live-test ADR-0006 JACK device-loss/reconnect
# lifecycle against disposable private `jackd -d dummy` servers.
#
# Each Go test starts its OWN private jackd (unique non-default server name,
# own process group, no hardware backend, scratch under
# <repo>/tmp/voicego-test/jack-live-* by default) and NEVER connects to the owner's live
# JACK/PipeWire server or touches the production voicegod/socket/audio stack.
#
# Suites (all opt-in; NOT part of `make gate`):
#   plugins/output/jack2  TestRealBackendDummyLiveStopRestartReconnect
#       real libjack sink: open + 200 ms play; stop private jackd;
#       EventDeviceLost once; fast ErrDeviceLost on Write/Drain/Cancel;
#       bounded Close; restart jackd; fresh handle reopens + plays.
#   cmd/voicegod          TestJackDummyLiveDaemonStopRestartReconnect
#       isolated in-process test voicegod (private socket under the
#       isolated run dir, stub engine plugin, real jack2 sink, in-process
#       metrics registry): active SPEAK fails once with 703 on jackd stop,
#       voicegod_sink_device_loss_total{module="jack2",kind="lost"}=1,
#       server stays responsive, next SPEAK after jackd restart reopens a
#       fresh sink (SinkOpensOK increases) and completes 701/702.
#
# Skips cleanly (exit 0, or exit 3 with VOICEGO_JACK_LIVE_STRICT=1) when
# jackd2 / native JACK+samplerate headers / go are unavailable on the host.
# Missing jackd is the normal case on a host with only libjack-jackd2 installed
# and no jackd package.
#
# Usage:
#   scripts/test_jack_dummy_live.sh
#
# Environment:
#   GO                       go command (default: go)
#   VOICEGO_JACK_LIVE_STRICT 1 -> missing prerequisites exit 3 (default: 0)
#   VOICEGO_JACK_LIVE_TIMEOUT go test timeout (default: 180s)
#
# Exit codes:
#   0 pass, or clear SKIP for missing prerequisites
#   1 test failure
#   2 usage / tool error
#   3 VOICEGO_JACK_LIVE_STRICT=1 and prerequisites were missing
set -uo pipefail

HERE="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
STRICT="${VOICEGO_JACK_LIVE_STRICT:-0}"
TEST_TIMEOUT="${VOICEGO_JACK_LIVE_TIMEOUT:-180s}"

case "${STRICT}" in
    0|1) ;;
    *) echo "test_jack_dummy_live.sh: VOICEGO_JACK_LIVE_STRICT must be 0 or 1" >&2; exit 2;;
esac

skip_or_fail() {
    local msg=$1
    echo "SKIP: live dummy-jackd test: ${msg}"
    if [ "${STRICT}" = "1" ]; then
        echo "test_jack_dummy_live.sh: FAIL (VOICEGO_JACK_LIVE_STRICT=1): prerequisite missing" >&2
        exit 3
    fi
    exit 0
}

if ! command -v jackd >/dev/null 2>&1; then
    skip_or_fail "jackd not installed on host (install jackd2, e.g. 'apt install jackd2'); only libjack is present so no private dummy server can be started"
fi
if ! command -v pkg-config >/dev/null 2>&1; then
    skip_or_fail "pkg-config not found (need pkg-config jack samplerate for -tags jack_real)"
fi
for p in jack samplerate; do
    if ! pkg-config --exists "${p}" 2>/dev/null; then
        skip_or_fail "native prerequisite missing: pkg-config ${p} (install libjack-jackd2-dev libsamplerate0-dev)"
    fi
done
if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO_BIN}" >&2
    exit 2
fi
if [ ! -x "${HERE}/with_test_tmp.sh" ]; then
    echo "FATAL: ${HERE}/with_test_tmp.sh missing/not executable" >&2
    exit 2
fi

cd "${REPO_ROOT}" || exit 2

# Belt-and-braces: the tests themselves create a unique server name, but a
# non-default JACK_DEFAULT_SERVER here guarantees no stray export can point
# libjack at the owner's live server before the test starts.
LIVE_JACK_ENV=(
    "VOICEGO_JACK_DUMMY_LIVE=1"
    "JACK_DEFAULT_SERVER=voicego-jack-live-script-$$"
    "JACK_NO_START_SERVER=1"
)

run_suite() {
    local label=$1 pkg=$2 pattern=$3
    echo "RUN:  jack-live ${label}: go test -count=1 -v -tags jack_real -run '${pattern}' ${pkg}"
    if ! env "${LIVE_JACK_ENV[@]}" \
        "${HERE}/with_test_tmp.sh" \
        "${GO_BIN}" test -count=1 -v -tags jack_real -timeout "${TEST_TIMEOUT}" \
        -run "${pattern}" "${pkg}"; then
        echo "FAIL: jack-live ${label}: go test failed" >&2
        return 1
    fi
    echo "PASS: jack-live ${label}"
}

failed=0
run_suite "jack2-sink" ./plugins/output/jack2 '^TestRealBackendDummyLiveStopRestartReconnect$' || failed=1
run_suite "voicegod-daemon" ./cmd/voicegod '^TestJackDummyLiveDaemonStopRestartReconnect$' || failed=1

if [ "${failed}" -ne 0 ]; then
    exit 1
fi
echo "jack-live: all dummy-jackd lifecycle suites passed"
exit 0
