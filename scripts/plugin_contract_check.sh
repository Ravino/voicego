#!/bin/bash
# plugin_contract_check.sh — public plugin contract gate (ADR-0007 §5).
#
# Verifies, without touching audio devices, daemons or production paths:
#   1. public import boundary: pkg/api/**, pkg/sdk/**, examples/** and
#      cmd/voicego-engine-* contain no voicego/internal/ imports
#      (TestPublicImportBoundary in pkg/api/types);
#   2. focused plugin tooling tests: enginetest self-tests, voicego-plugin CLI
#      tests and voicegod -lint diagnostics tests;
#   3. the nested external module examples/external-engine builds and tests
#      offline (GOPROXY=off, -mod=readonly) against this checkout via its
#      replace directive; its binary is written to PLUGIN_CONTRACT_OUT;
#   4. voicego-plugin check (black-box go-plugin conformance) passes on that
#      external example binary, both with built-in defaults and with
#      examples/external-engine/hello.toml;
#   5. the default stub build of the optional newfon engine plugin passes
#      voicego-plugin check without native libraries or a config file.
#
# The root module cache must already be warm (CI runs `go mod download`).
# Scratch binaries go to PLUGIN_CONTRACT_OUT (default ${TMPDIR:-<repo>/tmp}/vg-pc;
# inside the safe per-run scratch directory when invoked through
# scripts/with_test_tmp.sh). The output directory and built binaries are made
# owner-only/non-group-writable because plugin discovery validates the full
# ancestor chain of every checked binary. Invoke via `make plugin-contract`, or
# directly through `scripts/with_test_tmp.sh scripts/plugin_contract_check.sh`.
#
# Environment:
#   GO                   go command (default: go)
#   PLUGIN_CONTRACT_OUT  scratch output dir (default: ${TMPDIR:-<repo>/tmp}/vg-pc)
#
# Exit codes: 0 all checks passed, 1 a check failed, 2 usage/tool error.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
OUT="${PLUGIN_CONTRACT_OUT:-${TMPDIR:-${VOICEGO_TEST_TMP_ROOT:-${TEST_TMP_ROOT:-${REPO}/tmp}}}/vg-pc}"

if [ "$#" -gt 0 ]; then
    echo "usage: $0 (no arguments; configure via GO and PLUGIN_CONTRACT_OUT)" >&2
    exit 2
fi
if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO_BIN}" >&2
    exit 2
fi

cd "${REPO}" || exit 2
(umask 077; mkdir -p -- "${OUT}")
rm -f "${OUT}/voicego-plugin" "${OUT}/voicego-engine-hello" "${OUT}/voicego-engine-newfon"

echo "== plugin-contract: public import boundary =="
"${GO_BIN}" test -count=1 -run '^TestPublicImportBoundary$' ./pkg/api/types

echo "== plugin-contract: enginetest + voicego-plugin + lint tests =="
"${GO_BIN}" test -count=1 ./pkg/sdk/engine/enginetest ./cmd/voicego-plugin
"${GO_BIN}" test -count=1 -run '^TestLint' ./cmd/voicegod

echo "== plugin-contract: external nested module (offline) =="
(
    cd "${REPO}/examples/external-engine"
    GOPROXY=off GOSUMDB=off "${GO_BIN}" build -mod=readonly \
        -o "${OUT}/voicego-engine-hello" .
    chmod 0755 "${OUT}/voicego-engine-hello"
    GOPROXY=off GOSUMDB=off "${GO_BIN}" test -count=1 -mod=readonly ./...
)

echo "== plugin-contract: build voicego-plugin CLI =="
"${GO_BIN}" build -o "${OUT}/voicego-plugin" ./cmd/voicego-plugin
chmod 0755 "${OUT}/voicego-plugin"

echo "== plugin-contract: build newfon stub engine =="
"${GO_BIN}" build -o "${OUT}/voicego-engine-newfon" ./cmd/voicego-engine-newfon
chmod 0755 "${OUT}/voicego-engine-newfon"

echo "== plugin-contract: voicego-plugin check smoke =="
"${OUT}/voicego-plugin" --help >/dev/null
"${OUT}/voicego-plugin" check "${OUT}/voicego-engine-hello"
"${OUT}/voicego-plugin" check "${OUT}/voicego-engine-hello" \
    --config "${REPO}/examples/external-engine/hello.toml"
"${OUT}/voicego-plugin" check "${OUT}/voicego-engine-newfon"

echo "plugin-contract: all checks passed"
