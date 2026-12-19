#!/bin/bash
# bench_conditions.sh — print the conditions of a benchmark run.
#
# Usage:
#   scripts/bench_conditions.sh [command-line ...]
#
# Writes a short Markdown document (used both as build/bench/runs/<ts>/
# CONDITIONS.txt and as docs/reports/bench-baselines/<date>/CONDITIONS.md) so
# every stored benchmark result carries the host, toolchain, load and build
# tags it was produced under. Read it before comparing numbers across hosts or
# days: the default perf host is shared and uses the powersave governor.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"

gov_file=/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor
governor="unavailable"
if [ -r "${gov_file}" ]; then
    governor="$(cat "${gov_file}" 2>/dev/null || echo unavailable)"
fi

cpu_model="$(grep -m1 '^model name' /proc/cpuinfo 2>/dev/null | cut -d: -f2- | sed 's/^[[:space:]]*//')"
[ -n "${cpu_model}" ] || cpu_model="unknown"
nproc_val="$(nproc 2>/dev/null || echo unknown)"

if command -v "${GO_BIN}" >/dev/null 2>&1; then
    go_version="$("${GO_BIN}" version 2>&1)"
else
    go_version="unavailable (${GO_BIN} not found on PATH)"
fi

commit="$(git -C "${REPO}" rev-parse HEAD 2>/dev/null || echo unknown)"
branch="$(git -C "${REPO}" rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)"
dirty_count="$(git -C "${REPO}" status --porcelain 2>/dev/null | wc -l | tr -d ' ')"
if [ "${dirty_count}" != "0" ] && [ -n "${dirty_count}" ]; then
    worktree="DIRTY (${dirty_count} changed/untracked paths; numbers include uncommitted changes)"
else
    worktree="clean"
fi

benchstat_path="${BENCHSTAT:-${REPO}/.toolchain/gopath/bin/benchstat}"
if [ -x "${benchstat_path}" ]; then
    benchstat_state="available (${benchstat_path})"
else
    benchstat_state="not installed (${benchstat_path}); bench_gate.sh uses its median fallback and skips p-values"
fi

echo "# Benchmark run conditions"
echo
echo "- UTC date: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo "- Git commit: ${commit} (branch ${branch}; worktree ${worktree})"
echo "- Hostname: $(hostname 2>/dev/null || echo unknown)"
echo "- CPU: ${cpu_model} (${nproc_val} logical CPUs)"
echo "- Kernel: $(uname -srm 2>/dev/null || echo unknown)"
echo "- CPU governor: ${governor}"
echo "- Load average: $(cat /proc/loadavg 2>/dev/null || echo unknown)"
echo "- Memory (free -g):"
if command -v free >/dev/null 2>&1; then
    free -g 2>/dev/null | sed 's/^/    /'
else
    echo "    unavailable"
fi
echo "- Memory pressure (/proc/pressure/memory):"
if [ -r /proc/pressure/memory ]; then
    sed 's/^/    /' /proc/pressure/memory
else
    echo "    unavailable"
fi
echo "- Go: ${go_version}"
echo "- GOMAXPROCS override: ${GOMAXPROCS:-unset (Go default)}"
echo "- Build tags: default stub build (no *_real tags)"
echo "- TMPDIR: isolated per-run scratch dir via scripts/with_test_tmp.sh"
echo "- Audio / daemons: ${CONDITIONS_AUDIO_NOTE:-none (stub backends, in-process servers, null sink; no test daemon started)}"
echo "- benchstat: ${benchstat_state}"
echo "- Commands:"
if [ "$#" -gt 0 ]; then
    for c in "$@"; do
        echo "    ${c}"
    done
else
    echo "    (not recorded)"
fi
