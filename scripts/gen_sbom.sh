#!/bin/bash
# gen_sbom.sh — deterministic CycloneDX 1.5 SBOM for voicego.
#
# Emits JSON to stdout (or to an optional output file argument) built from
# `go list -m -json all` + `go mod edit -json` via scripts/sbom.go. No
# external tool (syft, cyclonedx-gomod, jq, ...) is required — only the Go
# toolchain. The output has no timestamps, host paths, or random IDs, and
# components are sorted, so repeated runs on the same tree/toolchain are
# byte-identical.
#
# Usage:
#   scripts/gen_sbom.sh                     # JSON to stdout
#   scripts/gen_sbom.sh build/voicego.cdx.json
#   make sbom                               # -> build/sbom/voicego.cdx.json
#
# Environment:
#   GO                    go command (default: go)
#   VOICEGO_SBOM_VERSION  root component version (default: 0.0.0-devel)
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
CALLER_PWD="${PWD}"

if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO_BIN}" >&2
    exit 2
fi

if [ "$#" -gt 1 ]; then
    echo "usage: $0 [output-file]" >&2
    exit 2
fi

if [ "$#" -eq 0 ]; then
    cd "${REPO}" || exit 2
    GO="${GO_BIN}" "${GO_BIN}" run "${HERE}/sbom.go"
    exit $?
fi

# Resolve a relative output path against the caller's cwd (before cd to REPO)
# so `scripts/gen_sbom.sh build/x.json` means the same file from any directory.
out="$1"
case "${out}" in
    /*) ;;
    *) out="${CALLER_PWD}/${out}" ;;
esac
out_dir="$(dirname -- "${out}")"
if ! mkdir -p -- "${out_dir}"; then
    echo "FATAL: cannot create output directory: ${out_dir}" >&2
    exit 2
fi
if ! tmp="$(mktemp "${out_dir}/.sbom.XXXXXX")"; then
    echo "FATAL: cannot create temp file in: ${out_dir}" >&2
    exit 2
fi
trap 'rm -f -- "${tmp}"' EXIT
# mktemp creates 0600; restore the umask-derived mode a shell redirection
# would have produced (typically 0644) so the SBOM stays readable.
caller_umask="$(umask)"
chmod "$(printf '%04o' $(( 0666 & ~0${caller_umask} )))" "${tmp}" 2>/dev/null || true
cd "${REPO}" || exit 2
if ! GO="${GO_BIN}" "${GO_BIN}" run "${HERE}/sbom.go" > "${tmp}"; then
    echo "FATAL: sbom generation failed" >&2
    exit 1
fi
if ! mv -- "${tmp}" "${out}"; then
    echo "FATAL: cannot move SBOM into place: ${out}" >&2
    exit 1
fi
trap - EXIT
echo "sbom: wrote ${out}" >&2
