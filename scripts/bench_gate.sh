#!/bin/bash
# bench_gate.sh — compare a benchmark run directory against a stored baseline.
#
# Usage:
#   scripts/bench_gate.sh <baseline-dir> <run-dir>
#
# <baseline-dir> must contain micro.txt and e2e.txt (raw `go test -bench`
# output, see docs/reports/bench-baselines/README.md). <run-dir> is a
# `make bench` run directory (build/bench/runs/<UTC timestamp>) containing the
# same two files. The comparison is written to <run-dir>/compare.txt; the raw
# benchmark outputs are never modified and a failing result is preserved.
#
# Gates (contract docs/reports/2026-12-19-perfengineer-latency-gates-contract.md
# §3.2-§3.3):
#   - absolute ns/op ceilings and relative ns/op regression limits per gated
#     benchmark (median over the -count replicates);
#   - any allocs/op increase vs baseline is a hard failure, plus the stated
#     absolute alloc ceiling (0 for SSIP/Alsa/Jack/Observe/catalog, <=1 for
#     framed read, etc.);
#   - when benchstat is available at $BENCHSTAT (default
#     <repo>/.toolchain/gopath/bin/benchstat), its output is saved and a
#     statistically significant (p<0.05) ns/op regression >10% also fails;
#     when it is absent the script falls back to the median parser and prints
#     that p-values were skipped.
#
# Exit codes: 0 all gates pass; 1 gate failure (compare.txt still written);
# 2 usage / missing input / tool error.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"

if [ "$#" -ne 2 ]; then
    echo "usage: $0 <baseline-dir> <run-dir>" >&2
    exit 2
fi
BASE_DIR=$1
RUN_DIR=$2

for f in "${BASE_DIR}/micro.txt" "${BASE_DIR}/e2e.txt" \
         "${RUN_DIR}/micro.txt" "${RUN_DIR}/e2e.txt"; do
    if [ ! -r "${f}" ]; then
        echo "FATAL: missing benchmark input: ${f}" >&2
        exit 2
    fi
done
if [ ! -d "${RUN_DIR}" ] || [ ! -w "${RUN_DIR}" ]; then
    echo "FATAL: run dir is not writable: ${RUN_DIR}" >&2
    exit 2
fi

COMPARE="${RUN_DIR}/compare.txt"
BENCHSTAT_BIN="${BENCHSTAT:-${REPO}/.toolchain/gopath/bin/benchstat}"
BENCHSTAT_OUT="${RUN_DIR}/benchstat.txt"

# ---- optional benchstat statistical comparison ----------------------------
benchstat_used=0
if [ -n "${BENCHSTAT_BIN}" ] && [ -x "${BENCHSTAT_BIN}" ]; then
    benchstat_used=1
    {
        echo "### benchstat: micro (baseline vs current)"
        "${BENCHSTAT_BIN}" "${BASE_DIR}/micro.txt" "${RUN_DIR}/micro.txt" 2>&1 || true
        echo
        echo "### benchstat: e2e (baseline vs current)"
        "${BENCHSTAT_BIN}" "${BASE_DIR}/e2e.txt" "${RUN_DIR}/e2e.txt" 2>&1 || true
    } > "${BENCHSTAT_OUT}"
fi

# ---- median parser + threshold/relative/allocation gate --------------------
awk -v bmicro="${BASE_DIR}/micro.txt" \
    -v be2e="${BASE_DIR}/e2e.txt" \
    -v cmicro="${RUN_DIR}/micro.txt" \
    -v ce2e="${RUN_DIR}/e2e.txt" \
    -v base_label="${BASE_DIR}" \
    -v run_label="${RUN_DIR}" '
function add_rule(name, absns, relpct, absalloc) {
    n_rules++
    rulenames[n_rules] = name
    is_rule[name] = 1
    rule_absns[name] = absns
    rule_relpct[name] = relpct
    rule_alloc[name] = absalloc
}
function med(side, name, metric,    k, n, i, j, tmp) {
    k = side SUBSEP name SUBSEP metric
    n = cnt[k]
    if (n == 0) return ""
    for (i = 1; i <= n; i++) v[i] = vals[k SUBSEP i]
    for (i = 2; i <= n; i++) {
        tmp = v[i]
        j = i - 1
        while (j >= 1 && v[j] > tmp) { v[j+1] = v[j]; j-- }
        v[j+1] = tmp
    }
    if (n % 2 == 1) return v[(n+1)/2]
    return (v[n/2] + v[n/2+1]) / 2.0
}
function note_fail(name, msg) {
    nfail++
    failmsg[nfail] = name ": " msg
}
# parse_metrics extracts ns/op, B/op and allocs/op tokens from one line and
# records them under (side, name). Returns 1 when at least one metric was
# found. Handles both a normal single-line benchmark result and a continuation
# line whose benchmark name was interleaved with plugin stderr output by
# `go test` (the test binary stdout/stderr are merged).
function parse_metrics(side, name, line,    nf, t, i, metric, k, got) {
    nf = split(line, t, /[ \t]+/)
    got = 0
    for (i = 1; i < nf; i++) {
        metric = t[i+1]
        if (metric != "ns/op" && metric != "B/op" && metric != "allocs/op") continue
        k = side SUBSEP name SUBSEP metric
        if (!(k in cnt)) cnt[k] = 0
        cnt[k]++
        vals[k SUBSEP cnt[k]] = t[i] + 0
        if (!(name in seen_name)) {
            seen_name[name] = 1
            nall++
            allnames[nall] = name
        }
        got = 1
    }
    return got
}
BEGIN {
    # Contract §3.3 thresholds. absns in ns/op (0 = no absolute ceiling),
    # relpct = max allowed regression vs baseline median in percent (0 = no
    # relative gate), absalloc = absolute allocs/op ceiling (baseline freeze
    # is applied on top: an increase vs the baseline median always fails).
    add_rule("BenchmarkDispatchEnqueueToFirstChunk", 15000, 10, 25)
    add_rule("BenchmarkDispatchEnqueueOnly", 1000, 10, 0)
    add_rule("BenchmarkSSIPReadCommand", 100, 10, 0)
    add_rule("BenchmarkFramedReadCommand", 200, 10, 1)
    add_rule("BenchmarkE2EFirstChunkLatency", 1000000, 10, 171)
    add_rule("BenchmarkSynthFirstChunk", 300000, 10, 109)
    add_rule("BenchmarkEspeakFirstChunk", 5000000, 0, 10)
    add_rule("BenchmarkAlsaWriteLatency", 100000, 0, 0)
    add_rule("BenchmarkJackWriterHotPath", 10000, 0, 0)
    add_rule("BenchmarkJackWriteToRingbuffer", 100000, 0, 0)
    add_rule("BenchmarkObserveHotPath", 0, 10, 0)
    add_rule("BenchmarkHasVoice_Miss", 50, 0, 0)
    add_rule("BenchmarkHasVoice_HitLast", 50, 0, 0)
    add_rule("BenchmarkHasVoice_HitFirst", 50, 0, 0)
    add_rule("BenchmarkSnapshotHasVoice_HitLast_Indexed", 50, 0, 0)
    add_rule("BenchmarkSnapshotHasVoice_Miss_Indexed", 50, 0, 0)
    add_rule("BenchmarkSnapshotHasVoice_WithLang_Indexed", 50, 0, 0)
    add_rule("BenchmarkSnapshotHasLanguage_Indexed", 50, 0, 0)
}
FNR == 1 { pending = "" }
/^Benchmark/ {
    side = (FILENAME == bmicro || FILENAME == be2e) ? "base" : "cur"
    nf = split($0, tok, /[ \t]+/)
    name = tok[1]
    sub(/-[0-9]+$/, "", name)
    pending = name
    if (parse_metrics(side, name, $0)) pending = ""
    next
}
/ns\/op|B\/op|allocs\/op/ {
    if (pending == "") next
    if ($0 !~ /^[ \t]+[0-9]/) next
    side = (FILENAME == bmicro || FILENAME == be2e) ? "base" : "cur"
    if (parse_metrics(side, pending, $0)) pending = ""
}
END {
    printf "# Benchmark comparison\n\n"
    printf "- Baseline: %s\n", base_label
    printf "- Current:  %s\n", run_label
    printf "- Replicates: median of each -count run; ns/op = time/op, B/op informational, allocs/op frozen\n\n"
    printf "%-46s %12s %12s %9s %13s %11s %-6s\n", "benchmark", "ns/op base", "ns/op cur", "delta", "B/op base>cur", "alloc base>cur", "verdict"
    printf "%s\n", "---------------------------------------------------------------------------------------------------------------------------------"

    for (idx = 1; idx <= nall; idx++) {
        name = allnames[idx]
        bns = med("base", name, "ns/op")
        cns = med("cur", name, "ns/op")
        bb = med("base", name, "B/op")
        cb = med("cur", name, "B/op")
        ba = med("base", name, "allocs/op")
        ca = med("cur", name, "allocs/op")
        delta = ""
        if (bns != "" && cns != "" && bns + 0 > 0) {
            delta = sprintf("%+.2f%%", ((cns + 0) - (bns + 0)) / (bns + 0) * 100.0)
        }
        verdict = "INFO"
        if (name in is_rule) {
            verdict = "PASS"
            if (cns == "") {
                note_fail(name, "missing ns/op in current run")
                verdict = "FAIL"
            } else if (bns == "") {
                note_fail(name, "missing ns/op in baseline")
                verdict = "FAIL"
            } else {
                absns = rule_absns[name]
                relpct = rule_relpct[name]
                if (absns > 0 && (cns + 0) > absns) {
                    note_fail(name, sprintf("ns/op %.2f exceeds absolute ceiling %d ns/op", cns + 0, absns))
                    verdict = "FAIL"
                }
                if (relpct > 0 && (bns + 0) > 0) {
                    pct = ((cns + 0) - (bns + 0)) / (bns + 0) * 100.0
                    if (pct > relpct) {
                        note_fail(name, sprintf("ns/op regressed %+.2f%% vs baseline (limit +%d%%)", pct, relpct))
                        verdict = "FAIL"
                    }
                }
            }
            if (ca == "") {
                note_fail(name, "missing allocs/op in current run")
                verdict = "FAIL"
            } else {
                alim = rule_alloc[name]
                if (ba != "" && (ba + 0) < alim) alim = ba + 0
                if ((ca + 0) > alim) {
                    note_fail(name, sprintf("allocs/op %.1f exceeds allowed %.1f", ca + 0, alim))
                    verdict = "FAIL"
                }
                if (ba != "" && (ca + 0) > (ba + 0)) {
                    note_fail(name, sprintf("allocs/op increased %.0f -> %.0f (freeze gate: any increase fails)", ba + 0, ca + 0))
                    verdict = "FAIL"
                }
            }
        } else if (cns == "" && bns == "") {
            continue
        }
        printf "%-46s %12s %12s %9s %13s %11s %-6s\n", name, \
            (bns == "" ? "-" : sprintf("%.2f", bns + 0)), \
            (cns == "" ? "-" : sprintf("%.2f", cns + 0)), \
            (delta == "" ? "-" : delta), \
            (bb == "" && cb == "" ? "-" : sprintf("%s>%s", \
                (bb == "" ? "-" : sprintf("%.0f", bb + 0)), \
                (cb == "" ? "-" : sprintf("%.0f", cb + 0)))), \
            (ba == "" && ca == "" ? "-" : sprintf("%s>%s", \
                (ba == "" ? "-" : sprintf("%.1f", ba + 0)), \
                (ca == "" ? "-" : sprintf("%.1f", ca + 0)))), \
            verdict
    }

    # Gated benchmarks that never appeared in either file (e.g. removed or
    # skipped unexpectedly) must fail, not silently disappear.
    for (r = 1; r <= n_rules; r++) {
        name = rulenames[r]
        if (!(name in seen_name)) {
            note_fail(name, "gated benchmark not found in baseline or current output")
        }
    }

    printf "\n"
    if (nfail > 0) {
        printf "## Failures (%d)\n", nfail
        for (i = 1; i <= nfail; i++) printf "FAIL %s\n", failmsg[i]
        exit 1
    }
    printf "## Result: PASS (all gated benchmarks within thresholds; alloc freeze holds)\n"
    exit 0
}
' "${BASE_DIR}/micro.txt" "${BASE_DIR}/e2e.txt" \
  "${RUN_DIR}/micro.txt" "${RUN_DIR}/e2e.txt" > "${COMPARE}" 2>"${RUN_DIR}/.bench_gate_err.tmp"
awk_rc=$?
err_file="${RUN_DIR}/.bench_gate_err.tmp"
if [ -s "${err_file}" ]; then
    cat "${err_file}" >> "${COMPARE}"
fi
rm -f "${err_file}"

benchstat_fail=0
if [ "${benchstat_used}" -eq 1 ]; then
    if [ -s "${BENCHSTAT_OUT}" ]; then
        {
            echo
            echo "## benchstat raw output (statistical comparison)"
            cat "${BENCHSTAT_OUT}"
        } >> "${COMPARE}"
    fi
    # Parse benchstat's time/op table for significant (p<0.05) ns/op
    # regressions >10% vs baseline. The median gate above still runs; this is
    # an additional statistical check when benchstat is installed.
    bs_fail="$(awk '
        /sec\/op|time\/op/ { intime = 1; next }
        /alloc\/op|allocs\/op|B\/op/ { intime = 0; next }
        intime && /%/ && /Benchmark/ {
            pct = ""
            for (i = 1; i <= NF; i++) {
                if ($i ~ /^[+-][0-9.]+%$/) pct = substr($i, 1, length($i) - 1)
            }
            if (pct != "" && (pct + 0) > 10) {
                if (match($0, /p=[0-9.eE+-]+/)) {
                    p = substr($0, RSTART + 2, RLENGTH - 2) + 0
                    if (p < 0.05) print $0
                }
            }
        }
    ' "${BENCHSTAT_OUT}" 2>/dev/null)"
    if [ -n "${bs_fail}" ]; then
        benchstat_fail=1
        {
            echo
            echo "## Failures (benchstat significant ns/op regression >10%, p<0.05)"
            printf '%s\n' "${bs_fail}" | sed 's/^/FAIL benchstat: /'
        } >> "${COMPARE}"
    fi
else
    {
        echo
        echo "NOTE: benchstat not found at ${BENCHSTAT_BIN}; statistical p-values were skipped (median parser fallback used)."
        echo "      Install benchstat into .toolchain/gopath/bin to enable p-value gating (see scripts/README.md)."
    } >> "${COMPARE}"
fi

cat "${COMPARE}"

final_rc=0
if [ "${awk_rc}" -ne 0 ] || [ "${benchstat_fail}" -ne 0 ]; then
    final_rc=1
    echo "bench-gate: FAIL (comparison preserved at ${COMPARE})" >&2
else
    echo "bench-gate: PASS (comparison written to ${COMPARE})"
fi
exit "${final_rc}"
