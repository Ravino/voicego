#!/bin/bash
# verify_ldd.sh — assert the voicego linkage invariant on built binaries.
#
# HARD INVARIANT (CLAUDE.md): only engine plugin binaries link a TTS library;
# voicegod links NONE. Each plugin must link only its own TTS library and never
# another engine's (classic libespeak vs libespeak-ng are the 22-colliding-
# symbol pair and must never meet). The native PipeWire sink is dlopened at
# runtime: voicegod (and in stage mode voicego-plugin) must acquire NO hard
# libpipewire DT_NEEDED.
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
# Two layouts are supported:
#   legacy (default):  VERIFY_BUILD=<dir> containing voicegod-ldd and
#                      voicego-engine-*-ldd (built by build_verify_ldd.sh).
#   release stage:     VERIFY_STAGE_ROOT=<stage> containing usr/bin/voicegod and
#                      usr/libexec/voicego/voicego-engine-{espeak,espeak-ng,rhvoice,piper};
#                      usr/bin/voicego-plugin is also checked when present.
#                      In this mode UPX-packed executables are transparently
#                      decompressed to a scratch copy (UPX strips the ELF dynamic
#                      section, so ldd cannot read the packed outer image) and
#                      the piper shared-library paths must resolve to the staged
#                      lib/ directory, never the Go module cache.
#
# Usage:
#   VERIFY_BUILD=build/verify-ldd scripts/verify_ldd.sh
#   VERIFY_STAGE_ROOT=build/release/voicego-<v>-linux-amd64 scripts/verify_ldd.sh
#
# Environment:
#   VERIFY_BUILD         legacy layout dir containing the *-ldd binaries
#   VERIFY_STAGE_ROOT    release stage root for stage layout (takes precedence)
#   VERIFY_SKIPPED_FILE  optional newline-separated list of binary basenames
#                        skipped due to missing host prerequisites/not built
#   LDD                  ldd command (default: ldd; overridable for self-tests)
#   VERIFY_TMP_DIR       scratch parent for UPX decompression (default:
#                        <repo>/build/verify-ldd-tmp)
#
# Exit codes:
#   0  every binary built and all linkage assertions passed
#   1  one or more linkage assertions failed
#   2  usage / tool error (missing binary not marked skipped, missing ldd)
#   3  prerequisite-limited: some binaries were skipped (see SKIP lines); all
#      binaries that were built passed every assertion
set -euo pipefail

BUILD_DIR="${VERIFY_BUILD:-}"
STAGE_ROOT="${VERIFY_STAGE_ROOT:-}"
if [ -n "${STAGE_ROOT}" ]; then
    case "${STAGE_ROOT}" in
        /*) ;;
        *) STAGE_ROOT="${PWD}/${STAGE_ROOT}" ;;
    esac
    if [ ! -d "${STAGE_ROOT}" ]; then
        echo "FATAL: VERIFY_STAGE_ROOT is not a directory: ${STAGE_ROOT}" >&2
        exit 2
    fi
    voicegod="${STAGE_ROOT}/usr/bin/voicegod"
    espeak="${STAGE_ROOT}/usr/libexec/voicego/voicego-engine-espeak"
    espeak_ng="${STAGE_ROOT}/usr/libexec/voicego/voicego-engine-espeak-ng"
    rhvoice="${STAGE_ROOT}/usr/libexec/voicego/voicego-engine-rhvoice"
    piper="${STAGE_ROOT}/usr/libexec/voicego/voicego-engine-piper"
    plugin="${STAGE_ROOT}/usr/bin/voicego-plugin"
else
    plugin=""
    if [ -z "${BUILD_DIR}" ]; then
        echo "FATAL: VERIFY_BUILD or VERIFY_STAGE_ROOT is required" >&2
        exit 2
    fi
    voicegod="${BUILD_DIR}/voicegod-ldd"
    espeak="${BUILD_DIR}/voicego-engine-espeak-ldd"
    espeak_ng="${BUILD_DIR}/voicego-engine-espeak-ng-ldd"
    rhvoice="${BUILD_DIR}/voicego-engine-rhvoice-ldd"
    piper="${BUILD_DIR}/voicego-engine-piper-ldd"
fi
LDD="${LDD:-ldd}"
if ! command -v "${LDD}" >/dev/null 2>&1; then
    echo "FATAL: ldd command not found: ${LDD}" >&2
    exit 2
fi

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
TMP_ROOT="${VERIFY_TMP_DIR:-${REPO}/build/verify-ldd-tmp}"
declare -a tmp_dirs=()
cleanup_tmp() {
    local d
    for d in ${tmp_dirs[@]+"${tmp_dirs[@]}"}; do
        rm -rf -- "${d}"
    done
}
trap cleanup_tmp EXIT

# ldd_output prints the ldd output for bin. A UPX-packed executable has no
# readable ELF dynamic section on the outside; it is decompressed to a scratch
# dir (with a sibling lib symlink so $ORIGIN/lib resolves) and ldd runs on the
# restored copy. Results are cached per original path.
declare -A ldd_cache=()
LDD_OUT=""
ldd_output() {
    local bin=$1 key=$1
    if [ -n "${ldd_cache[${key}]+x}" ]; then
        LDD_OUT="${ldd_cache[${key}]}"
        return 0
    fi
    local target="${bin}"
    if command -v upx >/dev/null 2>&1 && env -u UPX upx -t "${bin}" >/dev/null 2>&1; then
        mkdir -p "${TMP_ROOT}" || { echo "FATAL: cannot create ${TMP_ROOT}" >&2; exit 2; }
        local w
        w=$(mktemp -d "${TMP_ROOT}/upx-ldd-XXXXXX") || { echo "FATAL: mktemp under ${TMP_ROOT}" >&2; exit 2; }
        tmp_dirs+=("${w}")
        local base
        base=$(basename "${bin}")
        if [ -d "$(dirname "${bin}")/lib" ]; then
            ln -s "$(dirname "${bin}")/lib" "${w}/lib"
        fi
        if ! env -u UPX upx -d -q -o "${w}/${base}" "${bin}" >/dev/null 2>&1; then
            echo "FAIL: could not decompress UPX-packed ${bin}" >&2
            failures=$(( failures + 1 ))
            LDD_OUT=""
            ldd_cache["${key}"]=""
            return 0
        fi
        echo "note: ${base}: UPX-packed; ldd run on decompressed copy" >&2
        target="${w}/${base}"
    fi
    LDD_OUT=$("${LDD}" "${target}" 2>&1 || true)
    ldd_cache["${key}"]="${LDD_OUT}"
}

declare -A skipped=()
declare -A counted_skips=()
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
        if [ -z "${counted_skips[${path##*/}]:-}" ]; then
            counted_skips["${path##*/}"]=1
            incomplete=$(( incomplete + 1 ))
        fi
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
    ldd_output "${bin}"; out="${LDD_OUT}"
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
    ldd_output "${bin}"; out="${LDD_OUT}"
    if printf '%s\n' "${out}" | grep -iE -- "${re}" >/dev/null; then
        echo "ok:   ${label}: found /${re}/"
    else
        echo "FAIL: ${label}: expected /${re}/ missing from ${bin##*/}"
        failures=$(( failures + 1 ))
    fi
}

echo "== voicegod: no TTS libs, no hard libpipewire, audio CGO present =="
if require_bin "${voicegod}" "voicegod"; then
    check_absent  "${voicegod}" 'espeak'                "voicegod links no espeak/espeak-ng"
    check_absent  "${voicegod}" 'rhvoice'               "voicegod links no rhvoice"
    check_absent  "${voicegod}" 'sherpa|onnxruntime'    "voicegod links no sherpa/onnxruntime"
    check_absent  "${voicegod}" 'libpipewire'           "voicegod links no hard libpipewire (dlopen)"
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

# check_resolved <binary> <label> — stage layout: every NEEDED library must
# resolve on this host (no "not found" lines). Legacy make-gate builds keep the
# historical checks only.
check_resolved() {
    local bin=$1 label=$2
    local out
    ldd_output "${bin}"; out="${LDD_OUT}"
    if printf '%s\n' "${out}" | grep -q 'not found'; then
        echo "FAIL: ${label}: unresolved shared library:"
        printf '%s\n' "${out}" | grep 'not found' | sed 's/^/  /'
        failures=$(( failures + 1 ))
    else
        echo "ok:   ${label}: all shared libraries resolved"
    fi
}

if [ -n "${STAGE_ROOT}" ]; then
    for pair in "${voicegod}:voicegod" "${espeak}:espeak plugin" \
                "${espeak_ng}:espeak-ng plugin" "${rhvoice}:rhvoice plugin" \
                "${piper}:piper plugin"; do
        bin="${pair%%:*}"
        label="${pair##*:}"
        if require_bin "${bin}" "${label}"; then
            check_resolved "${bin}" "${label}"
        fi
    done
fi

if [ -n "${STAGE_ROOT}" ] && [ -n "${plugin}" ] && [ -r "${plugin}" ]; then
    echo "== voicego-plugin: developer CLI, no TTS/audio/pipewire libs =="
    check_absent "${plugin}" 'espeak|rhvoice|sherpa|onnxruntime|libpipewire|libasound|libjack|libsamplerate' \
        "voicego-plugin links no TTS/audio/pipewire libs"
    check_resolved "${plugin}" "voicego-plugin"
fi

if [ -n "${STAGE_ROOT}" ] && require_bin "${piper}" "piper plugin"; then
    ldd_output "${piper}"; piper_out="${LDD_OUT}"
    if printf '%s\n' "${piper_out}" | grep -E 'pkg/mod|\.toolchain|sherpa-onnx-go-linux@' >/dev/null; then
        echo "FAIL: piper plugin resolves sherpa/onnxruntime from the build module cache:"
        printf '%s\n' "${piper_out}" | grep -E 'pkg/mod|\.toolchain|sherpa-onnx-go-linux@' | sed 's/^/  /'
        failures=$(( failures + 1 ))
    elif printf '%s\n' "${piper_out}" | grep -iE 'libsherpa-onnx-c-api|libonnxruntime' | grep -q '=> /'; then
        echo "ok:   piper plugin: bundled sherpa/onnxruntime libs resolve outside the module cache"
    else
        echo "FAIL: piper plugin: bundled sherpa/onnxruntime libraries did not resolve"
        printf '%s\n' "${piper_out}" | sed 's/^/  /'
        failures=$(( failures + 1 ))
    fi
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
