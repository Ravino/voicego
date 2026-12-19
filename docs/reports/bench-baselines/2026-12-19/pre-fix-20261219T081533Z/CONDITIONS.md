# Benchmark run conditions

- UTC date: 2026-12-19T08:15:33Z
- Git commit: d3d10da6939264e0368ead0509b14dfd5579e991 (branch feat/latency-gates; worktree DIRTY (49 changed/untracked paths; numbers include uncommitted changes))
- Hostname: debian
- CPU: Intel(R) Core(TM) Ultra 9 285H (16 logical CPUs)
- Kernel: Linux 7.3.4+deb13-amd64 x86_64
- CPU governor: powersave
- Load average: 2.99 3.88 4.28 2/2992 833162
- Memory (free -g):
                   total        used        free      shared  buff/cache   available
    Mem:              30          18          10           3           6          12
    Swap:             23          14           8
- Memory pressure (/proc/pressure/memory):
    some avg10=0.01 avg60=0.14 avg300=1.07 total=348028775
    full avg10=0.01 avg60=0.14 avg300=1.00 total=312437409
- Go: go version go1.24.4 linux/amd64
- GOMAXPROCS override: unset (Go default)
- Build tags: default stub build (no *_real tags)
- TMPDIR: isolated per-run scratch dir via scripts/with_test_tmp.sh
- Audio / daemons: none (stub backends, in-process servers, null sink; no test daemon started)
- benchstat: not installed (/www/voicego/.toolchain/gopath/bin/benchstat); bench_gate.sh uses its median fallback and skips p-values
- Commands:
    go test -p 1 -run '^$' -bench=. -benchmem -benchtime=200ms -count=5 -timeout=2m ./internal/metrics ./internal/dispatch ./internal/ssip ./internal/server ./cmd/voicego-engine-espeak-ng ./cmd/voicego-engine-piper ./plugins/speech/espeak ./plugins/output/alsa ./plugins/output/jack2
    go test -p 1 -run '^$' -bench='BenchmarkSynthFirstChunk|BenchmarkE2EFirstChunkLatency|BenchmarkMTLS_SpeakToBegin' -benchmem -benchtime=500ms -count=3 -timeout=4m ./internal/plugin ./cmd/voicegod
