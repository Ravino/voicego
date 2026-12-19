#!/bin/bash
# check_vuln.sh — run govulncheck against the voicego module, pinned.
#
# The tool is built with `go install golang.org/x/vuln/cmd/govulncheck@<pin>`
# into build/tools/ (inside the work tree, never global GOPATH and never
# modifying go.mod/go.sum), then executed directly so govulncheck's own exit
# code (not `go run`'s generic 1) is propagated. The first run downloads the
# tool and the vulnerability DB into the Go module cache; later runs reuse
# them. Set GOVULNCHECK to a preinstalled govulncheck binary to bypass the
# install step (e.g. air-gapped hosts).
#
# Pinned version: golang.org/x/vuln v1.11.0 (verified with the project
# toolchain Go 1.26.12; bump GOVULNCHECK_VERSION only after re-verifying).
#
# Usage:
#   scripts/check_vuln.sh                 # default: ./...
#   scripts/check_vuln.sh ./internal/...  # any govulncheck args/flags
#   scripts/check_vuln.sh -json ./...     # JSON report
#
# Exit codes are govulncheck's own (verified with v1.11.0):
#   0  no vulnerabilities found
#   3  one or more vulnerabilities found (or symbols affected)
#   1  other govulncheck/package scan error
#   2  govulncheck usage error, or this script's setup error (go command
#      missing, GOVULNCHECK not executable, tool install failed)
# Note: govulncheck v1.11.0 exits 2 for usage errors (bad flags, no
# packages) and 1 for package-resolution/scan errors, so exit 2 is shared
# with script setup failures.
#
# Environment:
#   GO                     go command (default: go)
#   GOVULNCHECK_VERSION    pinned module version (default: v1.11.0)
#   GOVULNCHECK            path to a preinstalled govulncheck binary (optional)
#   GOVULNCHECK_TOOLS_DIR  install dir for the pinned binary (default:
#                          <repo>/build/tools)
# Relative GO / GOVULNCHECK / GOVULNCHECK_TOOLS_DIR paths are resolved
# against the caller's cwd before the script cds to the repo root.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
CALLER_PWD="${PWD}"

# Resolve a command name/path against the caller's cwd so it still works after
# `cd "${REPO}"`. PATH lookups and relative paths both become absolute when
# resolvable; otherwise the absolute candidate is returned for the -x check.
resolve_caller_path() {
    local p=$1 resolved
    resolved="$(command -v "${p}" 2>/dev/null || true)"
    if [ -n "${resolved}" ]; then
        p="${resolved}"
    fi
    case "${p}" in
        /*) printf '%s' "${p}" ;;
        *) printf '%s/%s' "${CALLER_PWD}" "${p}" ;;
    esac
}

GO_BIN="$(resolve_caller_path "${GO:-go}")"
VULN_VERSION="${GOVULNCHECK_VERSION:-v1.11.0}"
TOOLS_DIR="${GOVULNCHECK_TOOLS_DIR:-${REPO}/build/tools}"
case "${TOOLS_DIR}" in
    /*) ;;
    *) TOOLS_DIR="${CALLER_PWD}/${TOOLS_DIR}" ;;
esac

if [ -n "${GOVULNCHECK:-}" ]; then
    govulncheck_input="${GOVULNCHECK}"
    GOVULNCHECK="$(resolve_caller_path "${GOVULNCHECK}")"
    if [ ! -x "${GOVULNCHECK}" ]; then
        echo "FATAL: GOVULNCHECK is not executable: ${govulncheck_input}" >&2
        exit 2
    fi
    cd "${REPO}" || exit 2
    if [ "$#" -eq 0 ]; then
        set -- ./...
    fi
    exec "${GOVULNCHECK}" "$@"
fi

if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO:-go}" >&2
    exit 2
fi

if ! mkdir -p -- "${TOOLS_DIR}"; then
    echo "FATAL: cannot create tool dir: ${TOOLS_DIR}" >&2
    exit 2
fi
if ! GOBIN="${TOOLS_DIR}" "${GO_BIN}" install "golang.org/x/vuln/cmd/govulncheck@${VULN_VERSION}"; then
    echo "FATAL: failed to install govulncheck@${VULN_VERSION}" >&2
    exit 2
fi

cd "${REPO}" || exit 2
if [ "$#" -eq 0 ]; then
    set -- ./...
fi

exec "${TOOLS_DIR}/govulncheck" "$@"
