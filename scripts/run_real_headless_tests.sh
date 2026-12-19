#!/bin/bash
# run_real_headless_tests.sh — compile and run the real-tag sink unit tests
# (alsa_real / jack_real) under hermetic conditions: ALSA software "null" PCM
# only, no JACK server connection, live-device opt-ins explicitly unset.
#
# The tests themselves guard live hardware/JACK access behind
# VOICEGO_ALSA_REAL_DEVICE and (VOICEGO_JACK_DUMMY_SERVER=1 +
# JACK_DEFAULT_SERVER), but this script also unsets those variables so a stray
# shell export can never make the gate contact the live audio stack.
#
# The sink packages need native pkg-config libs (alsa, jack, samplerate); when
# absent the suites are SKIPPED with an explicit message (like run_ctest.sh).
# Set REAL_HEADLESS_STRICT=1 to make a skipped prerequisite suite fail (exit 3).
#
# Exit codes:
#   0  suites ran and passed (skips allowed unless REAL_HEADLESS_STRICT=1)
#   1  a test suite failed
#   2  usage / tool error
#   3  REAL_HEADLESS_STRICT=1 and prerequisites were missing
#
# Environment:
#   GO                    go command (default: go)
#   REAL_HEADLESS_STRICT  1 -> missing prerequisite is a failure (default: 0)
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
STRICT="${REAL_HEADLESS_STRICT:-0}"

if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO_BIN}" >&2
    exit 2
fi

cd "${REPO}" || exit 2

probe_out="$("${HERE}/check_native_prereqs.sh" sinks 2>&1)"
probe_rc=$?
if [ "${probe_rc}" -eq 3 ]; then
    echo "SKIP: real-headless-tests: sink prerequisites missing on host; suites not run"
    printf '%s\n' "${probe_out}" | sed 's/^/      /'
    if [ "${STRICT}" = "1" ]; then
        echo "real-headless-tests: FAIL (REAL_HEADLESS_STRICT=1): prerequisites missing" >&2
        exit 3
    fi
    exit 0
fi
if [ "${probe_rc}" -ne 0 ]; then
    echo "FATAL: real-headless-tests: prerequisite probe failed (rc=${probe_rc})" >&2
    printf '%s\n' "${probe_out}" >&2
    exit 2
fi

failed=0
run_suite() {
    local label=$1 tags=$2 pkg=$3
    echo "RUN:  real-headless ${label}: go test -count=1 -tags ${tags} ${pkg}"
    if ! env -u VOICEGO_ALSA_REAL_DEVICE -u VOICEGO_JACK_DUMMY_SERVER -u JACK_DEFAULT_SERVER \
        "${GO_BIN}" test -count=1 -tags "${tags}" "${pkg}"; then
        echo "FAIL: real-headless ${label}: go test failed" >&2
        failed=1
    fi
}

run_suite alsa alsa_real ./plugins/output/alsa
run_suite jack2 jack_real ./plugins/output/jack2

if [ "${failed}" -ne 0 ]; then
    exit 1
fi
echo "real-headless-tests: passed"
exit 0
