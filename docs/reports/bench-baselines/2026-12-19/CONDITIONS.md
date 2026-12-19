# Benchmark run conditions

- UTC date: 2026-12-19T08:38:05Z
- Git commit: d3d10da6939264e0368ead0509b14dfd5579e991 (branch feat/latency-gates; worktree DIRTY (56 changed/untracked paths; numbers include uncommitted changes))
- Hostname: debian
- CPU: Intel(R) Core(TM) Ultra 9 285H (16 logical CPUs)
- Kernel: Linux 7.3.4+deb13-amd64 x86_64
- CPU governor: powersave
- Load average: 4.10 3.92 3.93 3/2984 993382
- Memory (free -g):
                   total        used        free      shared  buff/cache   available
    Mem:              30          18           6           2           8          12
    Swap:             23          13           9
- Memory pressure (/proc/pressure/memory):
    some avg10=0.00 avg60=0.19 avg300=0.12 total=349038433
    full avg10=0.00 avg60=0.18 avg300=0.11 total=313423113
- Go: go version go1.24.4 linux/amd64
- GOMAXPROCS override: unset (Go default)
- Build tags: default stub build (no *_real tags)
- TMPDIR: isolated per-run scratch dir via scripts/with_test_tmp.sh
- Audio / daemons: none (stub backends, in-process servers, null sink; no test daemon started)
- benchstat: not installed (/www/voicego/.toolchain/gopath/bin/benchstat); bench_gate.sh uses its median fallback and skips p-values
- Commands:
    go test -p 1 -run '^$' -bench=. -benchmem -benchtime=200ms -count=5 -timeout=2m ./internal/metrics ./internal/dispatch ./internal/ssip ./internal/server ./cmd/voicego-engine-espeak-ng ./cmd/voicego-engine-piper ./plugins/speech/espeak ./plugins/output/alsa ./plugins/output/jack2
    go test -p 1 -run '^$' -bench='BenchmarkSynthFirstChunk|BenchmarkE2EFirstChunkLatency|BenchmarkMTLS_SpeakToBegin' -benchmem -benchtime=500ms -count=3 -timeout=4m ./internal/plugin ./cmd/voicegod
