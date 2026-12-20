#!/bin/bash
# run_real_headless_tests.sh — compile and run the real-tag sink unit tests
# (alsa_real / jack_real / pipewire_real) under hermetic conditions: ALSA
# software "null" PCM only, no JACK server connection, no PipeWire daemon
# connection, and every live-device opt-in explicitly unset.
#
# The tests themselves guard live hardware/JACK/PipeWire access behind
# VOICEGO_ALSA_REAL_DEVICE, (VOICEGO_JACK_DUMMY_SERVER=1 + JACK_DEFAULT_SERVER)
# and VOICEGO_PIPEWIRE_REAL_LIVE (plus a non-default XDG_RUNTIME_DIR), but this
# script also unsets those variables (and VOICEGO_PIPEWIRE_LIBRARY, a dlopen
# test override) so a stray shell export can never make the gate contact the
# live audio stack.
#
# Each suite needs its own native prerequisite (see
# scripts/check_native_prereqs.sh): ALSA/JACK need pkg-config
# alsa/jack/samplerate; the PipeWire suite needs pkg-config libpipewire-0.3
# headers (the library is dlopened at runtime). When a prerequisite is absent
# that suite is SKIPPED with an explicit message (like run_ctest.sh). Set
# REAL_HEADLESS_STRICT=1 to make a skipped prerequisite suite fail (exit 3).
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

ran=0
skipped=0
failed=0
probe_failed=0

run_suite() {
    local label=$1 prereq=$2 tags=$3 pkg=$4
    local out rc
    out="$("${HERE}/check_native_prereqs.sh" "${prereq}" 2>&1)"
    rc=$?
    if [ "${rc}" -eq 3 ]; then
        echo "SKIP: real-headless ${label}: prerequisite missing on host; suite not run"
        printf '%s\n' "${out}" | sed 's/^/      /'
        skipped=$((skipped + 1))
        return 0
    fi
    if [ "${rc}" -ne 0 ]; then
        echo "FATAL: real-headless ${label}: prerequisite probe failed (rc=${rc})" >&2
        printf '%s\n' "${out}" >&2
        probe_failed=1
        return 0
    fi

    echo "RUN:  real-headless ${label}: go test -count=1 -tags ${tags} ${pkg}"
    if ! env -u VOICEGO_ALSA_REAL_DEVICE -u VOICEGO_JACK_DUMMY_SERVER \
        -u JACK_DEFAULT_SERVER -u VOICEGO_PIPEWIRE_REAL_LIVE \
        -u VOICEGO_PIPEWIRE_LIBRARY \
        "${GO_BIN}" test -count=1 -tags "${tags}" "${pkg}"; then
        echo "FAIL: real-headless ${label}: go test failed" >&2
        failed=1
        return 0
    fi
    ran=$((ran + 1))
}

run_suite alsa sinks alsa_real ./plugins/output/alsa
run_suite jack2 sinks jack_real ./plugins/output/jack2
run_suite pipewire pipewire pipewire_real ./plugins/output/pipewire

if [ "${probe_failed}" -ne 0 ]; then
    exit 2
fi
if [ "${failed}" -ne 0 ]; then
    exit 1
fi
if [ "${skipped}" -gt 0 ] && [ "${STRICT}" = "1" ]; then
    echo "real-headless-tests: FAIL (REAL_HEADLESS_STRICT=1): ${skipped} suite(s) skipped for missing native prerequisites" >&2
    exit 3
fi
echo "real-headless-tests: ${ran} suite(s) ran, ${skipped} skipped"
exit 0
