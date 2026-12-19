#!/bin/bash
# run_ctest.sh — run the engine C callback/ringbuffer and real-parameter tests.
#
# The tests live in cmd/voicego-engine-{espeak,espeak-ng}/callback_ctest_test.go
# and cmd/voicego-engine-espeak-ng/params_real_test.go (TestC_* names, with cgo
# wrappers in ctest_hooks.go / params_real_test.go) behind the extra
# `voicego_ctest` tag:
#   espeak_real,voicego_ctest      -> cmd/voicego-engine-espeak
#   espeak_ng_real,voicego_ctest   -> cmd/voicego-engine-espeak-ng
# They compile the real backend, so each suite needs its engine's dev header +
# library (see scripts/check_native_prereqs.sh).
#
# Missing prerequisite -> the suite is SKIPPED with an explicit message and the
# prerequisite details; it is never skipped silently when the prerequisite is
# present. Set CTEST_STRICT=1 to make a skipped suite fail (CI / release hosts
# where the native dev packages are expected).
#
# Exit codes:
#   0  all applicable suites ran and passed (skips allowed unless CTEST_STRICT=1)
#   1  a test suite failed
#   2  usage / tool error
#   3  CTEST_STRICT=1 and at least one suite was skipped for missing prerequisite
#
# Environment:
#   GO            go command (default: go)
#   CTEST_STRICT  1 -> missing prerequisite is a failure (default: 0)
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
STRICT="${CTEST_STRICT:-0}"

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
        echo "SKIP: ctest ${label}: prerequisite missing on host; suite not run"
        printf '%s\n' "${out}" | sed 's/^/      /'
        skipped=$((skipped + 1))
        return 0
    fi
    if [ "${rc}" -ne 0 ]; then
        echo "FATAL: ctest ${label}: prerequisite probe failed (rc=${rc})" >&2
        printf '%s\n' "${out}" >&2
        probe_failed=1
        return 0
    fi

    echo "RUN:  ctest ${label}: go test -count=1 -tags ${tags} -run '^TestC_' ${pkg}"
    if ! "${GO_BIN}" test -count=1 -tags "${tags}" -run '^TestC_' "${pkg}"; then
        echo "FAIL: ctest ${label}: go test failed" >&2
        failed=1
        return 0
    fi
    ran=$((ran + 1))
}

run_suite espeak espeak espeak_real,voicego_ctest ./cmd/voicego-engine-espeak
run_suite espeak-ng espeak-ng espeak_ng_real,voicego_ctest ./cmd/voicego-engine-espeak-ng

if [ "${probe_failed}" -ne 0 ]; then
    exit 2
fi
if [ "${failed}" -ne 0 ]; then
    exit 1
fi
if [ "${skipped}" -gt 0 ] && [ "${STRICT}" = "1" ]; then
    echo "ctest: FAIL (CTEST_STRICT=1): ${skipped} suite(s) skipped for missing native prerequisites" >&2
    exit 3
fi
echo "ctest: ${ran} suite(s) ran, ${skipped} skipped"
exit 0
