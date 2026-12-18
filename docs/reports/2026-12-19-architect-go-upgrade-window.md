# Go 1.25/1.26 upgrade window (note)

- **Date:** 2026-12-19
- **Author:** architect
- **Baseline:** project toolchain Go 1.24.4 (`go.mod`: `go 1.24.0`, `toolchain go1.24.4`)
- **Sources:** fetched release notes `https://go.dev/doc/go1.25` (Aug 2025) and `https://go.dev/doc/go1.26` (Feb 2026); upstream details in `docs/reports/2026-12-19-architect-prior-art-notes.md` §3.

Go 1.25 and 1.26 are both released; the project is two lines behind. The upgrade is a maintenance/capability move, not a fix for Sprint 0 correctness findings. Recommended timing: one isolated toolchain bump at the start of Sprint 1 (bump `go`/`toolchain` in `go.mod`, local `.toolchain`, verify `make gate` under default and `real` tags, verify go-plugin v1.8.0 / grpc v1.78.0 / CGO static+dynamic links, then adopt new stdlib in follow-ups).

What we gain that matters to voicego:

- **`testing/synctest` GA (1.25).** Virtual clock in a test bubble (`synctest.Test`/`Wait`); removes slow/flaky real-time tests for queue aging (5 s steps), sink open timeout/backoff/late-open grace, watchdogs (12 s/3 s), idle TTL, TLS reload interval, health ping timeout. Old `GOEXPERIMENT=synctest` API is removed in 1.26, so migrate directly to the 1.25 API.
- **`sync.WaitGroup.Go` (1.25)** simplifies goroutine bookkeeping in server/supervisor/dispatcher (reduces Add/Done mistakes; the new `go vet` `waitgroup` analyzer helps).
- **`crypto/tls` PQC (1.24, 1.25, 1.26).** Go 1.24.4 already negotiates `X25519MLKEM768` by default for TLS 1.3 (our mTLS floor is 1.3); 1.25 exposes `ConnectionState.CurveID`; 1.26 also enables hybrid `SecP256r1MLKEM768` and `SecP384r1MLKEM1024` by default. Action on upgrade: add an mTLS test asserting the negotiated curve/key-exchange is PQC-hybrid and document it in `MTLS_SETUP.md`. Post-quantum **authentication** (ML-DSA certificates in `crypto/x509`) is not mentioned in either release note as inspected; do not assume it; verify at upgrade. `crypto/mlkem` gains Encapsulator APIs and `mlkemtest` (1.26) if needed.
- **Runtime/performance (1.25/1.26).** Go 1.26 enables the Green Tea GC by default (release notes cite roughly 10-40% GC overhead reduction for GC-heavy programs) and reduces baseline cgo call overhead by ~30%, which is relevant to ALSA/JACK/libsamplerate and native engines; container-aware `GOMAXPROCS` default (1.25) changes behavior on cgroup-limited hosts — record/re-check the CPU budget rules for perf runs. `go vet` adds `waitgroup`/`hostport` analyzers (1.25); check existing findings during the bump.
- **Other useful additions:** `errors.AsType` (1.26), `new(expr)` builtin (1.26), `crypto/sha3` improvements (1.25), experimental `encoding/json/v2` under `GOEXPERIMENT=jsonv2` (1.25; evaluate later for slog JSON output, not required now).

Costs/risks: validate all `*_real` CGO builds (espeak, espeak-ng, rhvoice, piper/sherpa-onnx, ALSA, JACK) and `make verify-ldd`; re-run latency baselines because GC/cgo/backend changes can move numbers; check `go.mod`/toolchain policy for the project-local `.toolchain`; no code semantics should change in the bump PR. Do not gate Sprint 0 on the upgrade.
