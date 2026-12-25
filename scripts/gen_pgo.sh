#!/bin/bash
# gen_pgo.sh — generate a Go PGO profile for cmd/voicegod from a
# representative in-process benchmark run.
#
# Produces a merged pprof profile in proto format (Go's -pgo=file format) by
# default at build/pgo/default.pgo. Used by scripts/build_release.sh when
# PGO=1 (or callable standalone). No default.pgo is committed to the source
# tree: a profile captured on a shared/stub workload is host- and
# run-dependent (two runs produce different profile bytes), so release builds
# treat PGO as OPTIONAL (default PGO=auto uses cmd/voicegod/default.pgo only
# if an operator / perf-engineer explicitly adds it, otherwise -pgo=off).
#
# The benchmark exercises the real v2 spine in-process: SSIP parse → session →
# dispatcher → stub engine plugin over gRPC → null sink, measuring
# SPEAK→701 first-chunk latency. The test harness builds a temporary stub
# plugin under the project temp root (default: <repo>/tmp) via scripts/with_test_tmp.sh
# (cleaned on exit).
#
# Usage:
#   scripts/gen_pgo.sh [output-profile]
#
# Environment:
#   GO                 go command (default: go)
#   PGO_OUTPUT         output profile path (default: build/pgo/default.pgo;
#                      positional arg wins)
#   PGO_PKG            package to benchmark (default: ./cmd/voicegod)
#   PGO_BENCH          benchmark regex (default: BenchmarkE2EFirstChunkLatency)
#   PGO_BENCHTIME      -benchtime value (default: 2s)
#   PGO_COUNT          -count value (default: 1)
#   TEST_TMP_ROOT      scratch root for scripts/with_test_tmp.sh
#                      (default: <repo>/tmp; VOICEGO_TEST_TMP_ROOT is also
#                      accepted as the internal alias)
#
# Exit codes: 0 success, 1 benchmark/profile generation failure, 2 usage/tool.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
CALLER_PWD="${PWD}"

usage() {
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
}

case "${1:-}" in
    -h|--help)
        usage
        exit 0
        ;;
esac

GO_BIN="${GO:-go}"
if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO:-go}" >&2
    exit 2
fi
if [ "$#" -gt 1 ]; then
    echo "usage: $0 [output-profile] (see --help)" >&2
    exit 2
fi
case "${1:-}" in
    -*) echo "FATAL: unknown option: $1 (see --help)" >&2; exit 2 ;;
esac
out="${1:-${PGO_OUTPUT:-}}"
if [ -z "${out}" ]; then
    out="${REPO}/build/pgo/default.pgo"
fi
case "${out}" in
    /*) ;;
    *) out="${CALLER_PWD}/${out}" ;;
esac
out_dir="$(dirname "${out}")"
mkdir -p "${out_dir}"
out_dir="$(cd "${out_dir}" && pwd)"
out="${out_dir}/$(basename "${out}")"

work="$(mktemp -d "${out_dir}/.pgo-work.XXXXXX")"
cleanup() { rm -rf -- "${work}"; }
trap cleanup EXIT

cpu_profile="${work}/voicegod.cpu"
tmp_out="${work}/default.pgo"
pkg="${PGO_PKG:-./cmd/voicegod}"
bench="${PGO_BENCH:-BenchmarkE2EFirstChunkLatency}"
benchtime="${PGO_BENCHTIME:-2s}"
count="${PGO_COUNT:-1}"

echo "pgo: collecting CPU profile: go test -run '^\$' -bench '^${bench}\$' -benchtime=${benchtime} ${pkg}" >&2
cd "${REPO}"
TMP_ROOT="${VOICEGO_TEST_TMP_ROOT:-${TEST_TMP_ROOT:-${REPO}/tmp}}"
if ! VOICEGO_TEST_TMP_ROOT="${TMP_ROOT}" \
    "${HERE}/with_test_tmp.sh" \
    "${GO_BIN}" test -count="${count}" -run '^$' -bench "^${bench}\$" \
    -benchtime="${benchtime}" -cpuprofile "${cpu_profile}" "${pkg}" >&2; then
    echo "FATAL: go test benchmark profile collection failed" >&2
    exit 1
fi
if [ ! -s "${cpu_profile}" ]; then
    echo "FATAL: CPU profile was not written: ${cpu_profile}" >&2
    exit 1
fi
if ! "${GO_BIN}" tool pprof -proto -output "${tmp_out}" "${cpu_profile}" >/dev/null 2>&1; then
    echo "FATAL: go tool pprof failed to convert ${cpu_profile}" >&2
    exit 1
fi
if [ ! -s "${tmp_out}" ]; then
    echo "FATAL: generated PGO profile is empty" >&2
    exit 1
fi
mv -- "${tmp_out}" "${out}"
echo "pgo: wrote ${out}" >&2
echo "${out}"
