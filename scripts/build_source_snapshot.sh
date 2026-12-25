#!/bin/bash
# build_source_snapshot.sh — create the deterministic tracked-source snapshot
# voicego-<artifact-version>-src.tar.gz, its .sha256 sidecar, and merge its
# entry into SHA256SUMS.
#
# External plugin developers need the local `voicego` module source (module
# path `voicego` is not on a Go proxy): voicego-plugin init / go.mod replace
# directives can point at this snapshot. On a clean tree this is a
# deterministic `git archive HEAD` (tracked files only). On a dirty local
# dry-run (ALLOW_DIRTY_SOURCE=1) it snapshots the working tree (tracked +
# untracked non-ignored files) so it matches the staged binaries/docs;
# build-info records source_snapshot_dirty=1. Release builds reject dirty
# trees.
#
# Usage:
#   scripts/build_source_snapshot.sh [--release-root DIR] [--version VERSION]
#
# Options:
#   --release-root DIR   output directory (default: $RELEASE_ROOT or
#                        <repo>/build/release)
#   --version VER        release version (default: $VERSION, $RELEASE_VERSION,
#                        or `git describe --tags --always --dirty`); a leading
#                        "voicego-" and, for the artifact name, a leading "v"
#                        are stripped
#   -h, --help           show this help
#
# Environment:
#   VERSION / RELEASE_VERSION  release version (see --version)
#   RELEASE_ROOT               output directory (see --release-root)
#   ALLOW_DIRTY_SOURCE         1 = allow a dirty/untracked working tree for a
#                              local dry-run; release/CI leaves 0
#
# Outputs into the output directory:
#   voicego-<artifact-version>-src.tar.gz
#   voicego-<artifact-version>-src.tar.gz.sha256
#   SHA256SUMS                 (updated atomically, sorted by filename)
#
# Exit codes: 0 success (or no git HEAD: warns and skips), 1 creation
# failure, 2 usage/version error.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
CALLER_PWD="${PWD}"

usage() {
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
}

RELEASE_ROOT_ARG="${RELEASE_ROOT:-}"
VERSION_ARG="${VERSION:-${RELEASE_VERSION:-}}"
while [ "$#" -gt 0 ]; do
    case "$1" in
        --release-root) RELEASE_ROOT_ARG="${2:?--release-root needs a value}"; shift 2 ;;
        --version) VERSION_ARG="${2:?--version needs a value}"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) echo "FATAL: unexpected argument: $1 (see --help)" >&2; exit 2 ;;
    esac
done

if [ -z "${VERSION_ARG}" ]; then
    VERSION_ARG="$(git -C "${REPO}" describe --tags --always --dirty 2>/dev/null || echo "0.0.0-dev")"
fi
VERSION="${VERSION_ARG#voicego-}"
ARTIFACT_VERSION="${VERSION#v}"
if [ -z "${VERSION}" ] || [ -z "${ARTIFACT_VERSION}" ]; then
    echo "FATAL: empty release version" >&2
    exit 2
fi
case "${VERSION}" in
    *[!A-Za-z0-9.+~_-]*)
        echo "FATAL: version contains unsupported characters: ${VERSION}" >&2
        exit 2
        ;;
esac

ALLOW_DIRTY_SOURCE="${ALLOW_DIRTY_SOURCE:-0}"
case "${ALLOW_DIRTY_SOURCE}" in 0|1) ;; *) echo "FATAL: ALLOW_DIRTY_SOURCE must be 0 or 1" >&2; exit 2 ;; esac

if [ -z "${RELEASE_ROOT_ARG}" ]; then
    RELEASE_ROOT_ARG="${REPO}/build/release"
fi
case "${RELEASE_ROOT_ARG}" in
    /*) ;;
    *) RELEASE_ROOT_ARG="${CALLER_PWD}/${RELEASE_ROOT_ARG}" ;;
esac
mkdir -p "${RELEASE_ROOT_ARG}"
RELEASE_ROOT="$(cd "${RELEASE_ROOT_ARG}" && pwd)"

SOURCE_COMMIT=""
SOURCE_SNAPSHOT_DIRTY=0
if git -C "${REPO}" rev-parse --verify HEAD >/dev/null 2>&1; then
    SOURCE_COMMIT="$(git -C "${REPO}" rev-parse HEAD)"
    if [ -n "$(git -C "${REPO}" status --porcelain --untracked-files=normal 2>/dev/null || true)" ]; then
        SOURCE_SNAPSHOT_DIRTY=1
        if [ "${ALLOW_DIRTY_SOURCE}" -eq 1 ]; then
            echo "WARN: working tree has uncommitted/untracked changes; source snapshot will be built from the working tree (dirty local dry-run, source_snapshot_dirty=1; release/CI requires a clean tree)" >&2
        else
            echo "FATAL: working tree has uncommitted/untracked changes; commit/stash them for a release build, or set ALLOW_DIRTY_SOURCE=1 for a local dry-run" >&2
            exit 2
        fi
    fi
fi

src_name="voicego-${ARTIFACT_VERSION}-src.tar.gz"
src_path="${RELEASE_ROOT}/${src_name}"
if [ -z "${SOURCE_COMMIT}" ]; then
    echo "WARN: no git HEAD available; source snapshot not created" >&2
    exit 0
fi

src_tmp="${src_path}.tmp.$$"
src_ok=0
if [ "${SOURCE_SNAPSHOT_DIRTY}" -eq 1 ]; then
    src_epoch="$(git -C "${REPO}" show -s --format=%ct HEAD 2>/dev/null || date +%s)"
    src_list="${RELEASE_ROOT}/.src-files.$$"
    git -C "${REPO}" ls-files -z --cached --others --exclude-standard | \
        while IFS= read -r -d '' rel; do
            if [ -e "${REPO}/${rel}" ] || [ -L "${REPO}/${rel}" ]; then
                printf '%s\0' "${rel}"
            fi
        done > "${src_list}"
    if tar -C "${REPO}" --null --no-recursion --sort=name \
            --mtime="@${src_epoch}" --owner=0 --group=0 --numeric-owner \
            --transform="s,^,voicego-${VERSION}/," \
            --files-from="${src_list}" -cf - | gzip -n -9 > "${src_tmp}"; then
        src_ok=1
    fi
    rm -f "${src_list}"
else
    if git -C "${REPO}" archive --format=tar --prefix="voicego-${VERSION}/" HEAD | gzip -n -9 > "${src_tmp}"; then
        src_ok=1
    fi
fi

if [ "${src_ok}" -ne 1 ] || [ ! -s "${src_tmp}" ]; then
    rm -f "${src_tmp}"
    echo "FATAL: source snapshot creation failed" >&2
    exit 1
fi

mv -f "${src_tmp}" "${src_path}"
(cd "${RELEASE_ROOT}" && sha256sum "${src_name}" > "${src_name}.sha256")
sums_tmp="${RELEASE_ROOT}/.SHA256SUMS.tmp.$$"
if [ -f "${RELEASE_ROOT}/SHA256SUMS" ]; then
    grep -vE "[[:space:]]${src_name}$" "${RELEASE_ROOT}/SHA256SUMS" > "${sums_tmp}" || true
else
    : > "${sums_tmp}"
fi
(cd "${RELEASE_ROOT}" && sha256sum "${src_name}") >> "${sums_tmp}"
LC_ALL=C sort -k2 "${sums_tmp}" > "${RELEASE_ROOT}/SHA256SUMS"
rm -f "${sums_tmp}"
echo "SRC:     ${src_path}"
if [ "${SOURCE_SNAPSHOT_DIRTY}" -eq 1 ]; then
    echo "NOTE:    source snapshot built from dirty working tree (matches staged files; NOT a reproducible release input)" >&2
fi
