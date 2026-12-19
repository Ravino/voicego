# Stored benchmark baselines

Canonical benchmark baselines for the voicego host-path (stub) suite. The
thresholds and capture rules are defined in
`docs/reports/2026-12-19-perfengineer-latency-gates-contract.md` §3.2–§3.4.

## Layout

Each baseline is a dated directory containing raw, unedited `go test -bench`
output and its condition record:

```
docs/reports/bench-baselines/
  2026-12-19/
    micro.txt       # internal/metrics, dispatch, ssip, server, espeak-ng
                    # catalog, piper sanitize, espeak, alsa, jack2
    e2e.txt         # internal/plugin + cmd/voicegod (stub plugin, null sink)
    CONDITIONS.md   # UTC date, commit + dirty state, host/CPU/governor,
                    # loadavg, memory, pressure, Go version, tags, commands
    NOTES.md        # capture notes, threshold results, preserved failing runs
    pre-fix-20261219T081533Z/
                    # preserved earlier provisional capture (E2E hung, gate
                    # failed); kept unedited, never used by the gate
  README.md         # this file
```

`micro.txt`/`e2e.txt` are the raw stdout of the two `make bench` targets
(`-count=5` micro at `-benchtime=200ms`; `-count=3` E2E at `-benchtime=500ms`).
No benchmark numbers are hand-edited into them.

## Conditions and comparability

The numbers in `2026-12-19/` were captured on the shared, powersave-governed
Intel Core Ultra 9 285H host described in its `CONDITIONS.md` (see also
`docs/reports/2026-12-19-perfengineer-baseline.md` §2). They are comparable
only to runs from the same host class:

> **Provisional capture status:** `2026-12-19/` was re-captured at
> 2026-12-19T08:38:05Z on the dirty `feat/latency-gates` working tree after the
> go-engineer fixes. `BenchmarkE2EFirstChunkLatency` now completes and is
> present in `e2e.txt` (median 231,948 ns/op / 157 allocs/op).
> `BenchmarkDispatchEnqueueToFirstChunk` is 14,794 ns/op / 19 allocs/op and
> the language-tag catalog lookups are 12–22 ns/op / 0 allocs/op; all gated
> rows in contract §3.3 pass on this capture. It remains provisional because
> the tree is uncommitted, the host is shared/powersave-governed, and
> `benchstat` is not installed. The earlier pre-fix capture (E2E hung, gate
> failed) is preserved unedited in
> `2026-12-19/pre-fix-20261219T081533Z/`. See
> [`2026-12-19/NOTES.md`](2026-12-19/NOTES.md) for the full record, including
> a concurrent shared-host run that failed and was preserved alongside.
> Re-capture with a new directory via `make bench-baseline` after changes
> land; never overwrite a failing result.

- relative gates (`>10%` ns/op regression, any `allocs/op` increase) are the
  meaningful gates on this host;
- absolute ceilings are deliberately loose enough to catch structural
  regressions (e.g. a returning cold sink open or the 1 MiB per-session
  buffer) while tolerating shared-host noise;
- statistical release gating needs a dedicated runner and `benchstat`
  (below).

## Running and comparing

```sh
. ./.envrc
make bench                 # fresh unique run dir: build/bench/runs/<UTC ts>/
make bench-gate            # fresh bench + compare against BENCH_BASELINE
make bench-compare BENCH_RUN_DIR=build/bench/runs/<UTC ts>   # compare existing
```

`make bench` never writes into a baseline directory. It writes
`micro.txt`, `e2e.txt`, `CONDITIONS.txt` and (for the comparison)
`compare.txt`/`benchstat.txt` into the timestamped run dir. A failing run is
kept in place; rerun into a new directory alongside it, never overwrite it.

`scripts/bench_gate.sh` enforces the §3.3 thresholds (absolute ns/op ceilings,
relative ns/op regression limits, hard `allocs/op` freeze) using the median of
the `-count` replicates, and writes `compare.txt` into the run dir. It does
not modify raw outputs.

## Updating a baseline

Promotion is explicit and requires orchestrator approval — never automatic:

```sh
make bench-baseline \
  BENCH_BASELINE_SRC=build/bench/runs/<UTC ts> \
  BENCH_BASELINE_DST=docs/reports/bench-baselines/<date-or-host-label>
```

The target refuses to overwrite an existing baseline directory and requires
`micro.txt`, `e2e.txt` and `CONDITIONS.txt` from a completed run. Do not add a
moving `latest` symlink; the baseline directory name is referenced explicitly
by `BENCH_BASELINE`.

Capture a new baseline only after all benchmark-affecting changes have landed
(or record the dirty working tree honestly in `CONDITIONS.md` as the
`2026-12-19` baseline does when captured from an uncommitted latency-gates
worktree).

## benchstat

`benchstat` is optional and is not present in the project toolchain by
default. When installed at `.toolchain/gopath/bin/benchstat` (or `$BENCHSTAT`),
`bench_gate.sh` also saves `benchstat.txt` and fails on a statistically
significant (p<0.05) ns/op regression >10%. When absent, it prints that
p-values were skipped and gates on medians only.

Install once into the local Go module/bin path (network/module availability
required; pin and record the exact version used in the commit or run
conditions):

```sh
GOBIN=/www/voicego/.toolchain/gopath/bin \
  go install golang.org/x/perf/cmd/benchstat@<pinned-version>
```

## E2E p99 baseline

`cmd/voicegod/perf_gate_test.go` (`TestPerf_E2EFirstSinkWriteP99`) reads an
optional stored p99 baseline from
`cmd/voicegod/testdata/e2e_first_sink_write_p99_ms.txt` (milliseconds, one
number) for its >20% regression guard. No such file is present in the
2026-12-19 baseline capture; the test logs that the regression guard was
skipped. Add it only via the same explicit baseline-promotion process once the
orchestrator approves a value from a clean run.
