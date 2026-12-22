#!/bin/bash
# run_ctest.sh — run the engine and sink C callback/ringbuffer tests.
#
# The tests live in cmd/voicego-engine-espeak-ng/callback_ctest_test.go,
# cmd/voicego-engine-espeak-ng/params_real_test.go and
# plugins/output/{jack2,pipewire}/ctest_hooks_real_test.go (TestC_* names, with
# cgo wrappers in ctest_hooks.go / params_real_test.go / ctest_hooks_real.go)
# behind the extra `voicego_ctest` tag:
#   espeak_ng_real,voicego_ctest   -> cmd/voicego-engine-espeak-ng
#   jack_real,voicego_ctest        -> plugins/output/jack2
#   pipewire_real,voicego_ctest    -> plugins/output/pipewire
# The optional out-of-core classic espeak suite
#   espeak_real,voicego_ctest      -> cmd/voicego-engine-espeak
# runs only when CTEST_OPTIONAL=1 (or `make espeak-ctest`), outside `make gate`.
# They compile the real backend, so each suite needs its engine's or sink's dev
# headers + libraries (see scripts/check_native_prereqs.sh). The PipeWire C
# ring/render hooks are driven in-process with synthetic buffers only; no
# PipeWire daemon or audio device is contacted.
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
#   GO              go command (default: go)
#   CTEST_STRICT    1 -> missing prerequisite is a failure (default: 0)
#   CTEST_OPTIONAL  1 -> also run the optional classic espeak suite (default: 0)
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
STRICT="${CTEST_STRICT:-0}"
OPTIONAL="${CTEST_OPTIONAL:-0}"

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

run_suite espeak-ng espeak-ng espeak_ng_real,voicego_ctest ./cmd/voicego-engine-espeak-ng
run_suite jack sinks jack_real,voicego_ctest ./plugins/output/jack2
run_suite pipewire pipewire pipewire_real,voicego_ctest ./plugins/output/pipewire
if [ "${OPTIONAL}" = "1" ]; then
    run_suite espeak espeak espeak_real,voicego_ctest ./cmd/voicego-engine-espeak
fi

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
