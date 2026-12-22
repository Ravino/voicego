#!/bin/bash
# build_verify_ldd.sh — build the per-process linkage-check binaries and assert
# the voicego linkage invariant via verify_ldd.sh.
#
# Only the core release binaries are checked here: voicegod, the pure-Go
# voicego control CLI and the bundled espeak-ng engine plugin. Optional
# out-of-core engines (classic espeak, RHVoice, piper) are built and
# linkage-checked by their own bundle/installer tests.
#
# Each real-tag binary is built only if its native prerequisites are present
# (scripts/check_native_prereqs.sh). A missing prerequisite is reported as
# SKIP (PREREQUISITE MISSING) and listed in VERIFY_SKIPPED_FILE so
# verify_ldd.sh does not mistake it for a linkage failure. A build failure
# after prerequisites passed, or any ldd assertion violation on a binary that
# was built, is a hard failure (exit 1).
#
# Exit codes (propagated from verify_ldd.sh except build failures -> 1):
#   0  all binaries built and every linkage assertion passed
#   1  build failed, or a built binary violated the linkage invariant
#   2  usage / tool error
#   3  prerequisite missing on this host for one or more binaries; every binary
#      that could be built passed all linkage assertions (not a violation)
#
# Environment:
#   VERIFY_BUILD           required; scratch dir for the built binaries
#   GO                     go command (default: go)
#   VOICEGOD_TAGS          audio tags for voicegod (default:
#                          alsa_real,jack_real,pipewire_real); built only when
#                          both sinks and pipewire headers prerequisites pass
#   VERIFY_SKIPPED_FILE    output manifest of skipped binaries (default:
#                          $VERIFY_BUILD/skipped.txt)
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"

BUILD_DIR="${VERIFY_BUILD:-}"
if [ -z "${BUILD_DIR}" ]; then
    echo "FATAL: VERIFY_BUILD is required" >&2
    exit 2
fi
case "${BUILD_DIR}" in
    /*) ;;
    *) BUILD_DIR="${PWD}/${BUILD_DIR}" ;;
esac
if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO_BIN}" >&2
    exit 2
fi

mkdir -p "${BUILD_DIR}" || exit 2
SKIPPED_FILE="${VERIFY_SKIPPED_FILE:-${BUILD_DIR}/skipped.txt}"
: > "${SKIPPED_FILE}" || exit 2

VOICEGOD_TAGS="${VOICEGOD_TAGS:-alsa_real,jack_real,pipewire_real}"
build_failed=0

build_one() {
    local label=$1 bin=$2 prereq=$3 tags=$4 pkg=$5
    local out rc
    out="$("${HERE}/check_native_prereqs.sh" "${prereq}" 2>&1)"
    rc=$?
    if [ "${rc}" -eq 3 ]; then
        echo "SKIP:     ${label} (${bin}): prerequisite missing on host"
        printf '%s\n' "${out}" | sed 's/^/          /'
        # Drop any stale binary from an earlier run so it is not ldd-checked
        # as if it represented the current tree.
        rm -f "${BUILD_DIR}/${bin}"
        printf '%s\n' "${bin}" >> "${SKIPPED_FILE}"
        return 0
    fi
    if [ "${rc}" -ne 0 ]; then
        echo "FATAL: prerequisite probe failed for ${label} (rc=${rc})" >&2
        printf '%s\n' "${out}" >&2
        build_failed=1
        return 0
    fi

    echo "BUILD:    ${bin} (-tags ${tags} ${pkg})"
    if ! (cd "${REPO}" && "${GO_BIN}" build -tags "${tags}" -o "${BUILD_DIR}/${bin}" "${pkg}"); then
        echo "FAIL:     build ${bin} (-tags ${tags} ${pkg}) failed on a host where its prerequisites are present" >&2
        build_failed=1
    fi
}

build_one voicegod   voicegod-ldd               voicegod  "${VOICEGOD_TAGS}" ./cmd/voicegod
build_one espeak-ng  voicego-engine-espeak-ng-ldd espeak-ng espeak_ng_real  ./cmd/voicego-engine-espeak-ng

# The voicego control CLI is pure Go (CGO_ENABLED=0): no native prerequisites,
# so a build failure is always a hard failure.
echo "BUILD:    voicego-ldd (CGO_ENABLED=0 ./cmd/voicego)"
if ! (cd "${REPO}" && CGO_ENABLED=0 "${GO_BIN}" build -trimpath -pgo=off -o "${BUILD_DIR}/voicego-ldd" ./cmd/voicego); then
    echo "FAIL:     build voicego-ldd (CGO_ENABLED=0 ./cmd/voicego) failed" >&2
    build_failed=1
fi

if [ "${build_failed}" -ne 0 ]; then
    echo "build_verify_ldd: build failure (not a prerequisite skip; see FAIL above)" >&2
    exit 1
fi

VERIFY_BUILD="${BUILD_DIR}" VERIFY_SKIPPED_FILE="${SKIPPED_FILE}" "${HERE}/verify_ldd.sh"
