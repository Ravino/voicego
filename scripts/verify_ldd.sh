#!/bin/bash
# verify_ldd.sh — assert the voicego linkage invariant on built binaries.
#
# HARD INVARIANT (CLAUDE.md): only engine plugin binaries link a TTS library;
# voicegod links NONE. Each plugin must link only its own TTS library and never
# another engine's (classic libespeak vs libespeak-ng are the 22-colliding-
# symbol pair and must never meet).
#
# The Makefile's verify-ldd target builds the binaries under build/verify-ldd
# (via build_verify_ldd.sh) and invokes this script. Unlike the former
# echo-only recipe, any violation exits non-zero so `make gate` fails.
#
# Prerequisite-limited hosts: build_verify_ldd.sh lists binaries it could not
# build because native dev headers/libs are missing in VERIFY_SKIPPED_FILE.
# Those binaries are reported as SKIP (not built; prerequisite missing) and the
# script exits 3; every binary that WAS built is still asserted strictly and
# any violation exits 1. A binary that is simply missing without being listed
# as prerequisite-skipped is a usage error (exit 2), not a silent skip.
#
# Usage:
#   VERIFY_BUILD=build/verify-ldd scripts/verify_ldd.sh
#
# Environment:
#   VERIFY_BUILD         dir containing the *-ldd binaries (required)
#   VERIFY_SKIPPED_FILE  optional newline-separated list of binary basenames
#                        skipped due to missing host prerequisites
#   LDD                  ldd command (default: ldd; overridable for self-tests)
#
# Exit codes:
#   0  every binary built and all linkage assertions passed
#   1  one or more linkage assertions failed
#   2  usage / tool error (missing binary not marked skipped, missing ldd)
#   3  prerequisite-limited: some binaries were skipped (see SKIP lines); all
#      binaries that were built passed every assertion
set -euo pipefail

BUILD_DIR="${VERIFY_BUILD:-}"
if [ -z "${BUILD_DIR}" ]; then
    echo "FATAL: VERIFY_BUILD is required" >&2
    exit 2
fi
LDD="${LDD:-ldd}"
if ! command -v "${LDD}" >/dev/null 2>&1; then
    echo "FATAL: ldd command not found: ${LDD}" >&2
    exit 2
fi

voicegod="${BUILD_DIR}/voicegod-ldd"
espeak="${BUILD_DIR}/voicego-engine-espeak-ldd"
espeak_ng="${BUILD_DIR}/voicego-engine-espeak-ng-ldd"
rhvoice="${BUILD_DIR}/voicego-engine-rhvoice-ldd"
piper="${BUILD_DIR}/voicego-engine-piper-ldd"

declare -A skipped=()
if [ -n "${VERIFY_SKIPPED_FILE:-}" ] && [ -r "${VERIFY_SKIPPED_FILE}" ]; then
    while IFS= read -r line; do
        [ -n "${line}" ] && skipped["${line}"]=1
    done < "${VERIFY_SKIPPED_FILE}"
fi

failures=0
incomplete=0

# require_bin <path> <label> — 0 if present; if absent and listed as skipped
# by build_verify_ldd.sh, print a SKIP line and return 1; otherwise fatal.
require_bin() {
    local path=$1 label=$2
    if [ -r "${path}" ]; then
        return 0
    fi
    if [ -n "${skipped[${path##*/}]:-}" ]; then
        echo "SKIP: ${label}: ${path##*/} not built (prerequisite missing on host; linkage unchecked)"
        incomplete=$(( incomplete + 1 ))
        return 1
    fi
    echo "FATAL: missing binary ${path}" >&2
    exit 2
}

for b in "${voicegod}" "${espeak}" "${espeak_ng}" "${rhvoice}" "${piper}"; do
    if [ ! -r "${b}" ] && [ -z "${skipped[${b##*/}]:-}" ]; then
        echo "FATAL: missing binary ${b}" >&2
        exit 2
    fi
done

# check_absent <binary> <regex> <label>
check_absent() {
    local bin=$1 re=$2 label=$3
    local out
    out=$("${LDD}" "${bin}" 2>&1 || true)
    if printf '%s\n' "${out}" | grep -iE -- "${re}" >/dev/null; then
        echo "FAIL: ${label}: forbidden match /${re}/ in ${bin##*/}:"
        printf '%s\n' "${out}" | grep -iE -- "${re}" | sed 's/^/  /'
        failures=$(( failures + 1 ))
    else
        echo "ok:   ${label}: no /${re}/"
    fi
}

# check_present <binary> <regex> <label>
check_present() {
    local bin=$1 re=$2 label=$3
    local out
    out=$("${LDD}" "${bin}" 2>&1 || true)
    if printf '%s\n' "${out}" | grep -iE -- "${re}" >/dev/null; then
        echo "ok:   ${label}: found /${re}/"
    else
        echo "FAIL: ${label}: expected /${re}/ missing from ${bin##*/}"
        failures=$(( failures + 1 ))
    fi
}

echo "== voicegod: no TTS libs, audio CGO present =="
if require_bin "${voicegod}" "voicegod"; then
    check_absent  "${voicegod}" 'espeak'                "voicegod links no espeak/espeak-ng"
    check_absent  "${voicegod}" 'rhvoice'               "voicegod links no rhvoice"
    check_absent  "${voicegod}" 'sherpa|onnxruntime'    "voicegod links no sherpa/onnxruntime"
    check_present "${voicegod}" 'libasound'             "voicegod links libasound"
    check_present "${voicegod}" 'libjack'               "voicegod links libjack"
    check_present "${voicegod}" 'libsamplerate'         "voicegod links libsamplerate"
fi

echo "== classic espeak plugin: libespeak.so*, never espeak-ng =="
if require_bin "${espeak}" "espeak plugin"; then
    check_present "${espeak}" 'libespeak\.so'           "espeak plugin links libespeak.so*"
    check_absent  "${espeak}" 'espeak-ng'               "espeak plugin links no libespeak-ng"
    check_absent  "${espeak}" 'rhvoice'                 "espeak plugin links no rhvoice"
    check_absent  "${espeak}" 'sherpa|onnxruntime'      "espeak plugin links no sherpa/onnxruntime"
fi

echo "== espeak-ng plugin: libespeak-ng, never classic libespeak.so* =="
if require_bin "${espeak_ng}" "espeak-ng plugin"; then
    check_present "${espeak_ng}" 'libespeak-ng'         "espeak-ng plugin links libespeak-ng"
    check_absent  "${espeak_ng}" 'libespeak\.so'        "espeak-ng plugin links no classic libespeak"
    check_absent  "${espeak_ng}" 'rhvoice'              "espeak-ng plugin links no rhvoice"
    check_absent  "${espeak_ng}" 'sherpa|onnxruntime'   "espeak-ng plugin links no sherpa/onnxruntime"
fi

echo "== rhvoice plugin: librhvoice, no other TTS =="
if require_bin "${rhvoice}" "rhvoice plugin"; then
    check_present "${rhvoice}" 'rhvoice'                "rhvoice plugin links librhvoice"
    check_absent  "${rhvoice}" 'espeak'                 "rhvoice plugin links no espeak/espeak-ng"
    check_absent  "${rhvoice}" 'sherpa|onnxruntime'     "rhvoice plugin links no sherpa/onnxruntime"
fi

echo "== piper plugin: sherpa-onnx + onnxruntime, no other TTS =="
if require_bin "${piper}" "piper plugin"; then
    check_present "${piper}" 'libsherpa-onnx-c-api'     "piper plugin links libsherpa-onnx-c-api"
    check_present "${piper}" 'libonnxruntime'           "piper plugin links libonnxruntime"
    check_absent  "${piper}" 'espeak'                   "piper plugin links no espeak/espeak-ng"
    check_absent  "${piper}" 'rhvoice'                  "piper plugin links no rhvoice"
fi

if [ "${failures}" -ne 0 ]; then
    echo "verify-ldd: ${failures} assertion(s) FAILED" >&2
    exit 1
fi
if [ "${incomplete}" -ne 0 ]; then
    echo "verify-ldd: PREREQUISITE-LIMITED: ${incomplete} binary(ies) could not be built on this host." >&2
    echo "verify-ldd: every built binary passed all linkage assertions; no violation found." >&2
    echo "verify-ldd: install the missing native dev packages (see SKIP/MISSING lines) to verify the full invariant." >&2
    exit 3
fi
echo "verify-ldd: all linkage assertions passed"
