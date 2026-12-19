# Toolchain upgrade, PQC mTLS test, CI and supply-chain tooling

- **Date:** 2026-12-20
- **Author:** go-engineer
- **Branch:** `feat/final-polish` (uncommitted work tree)
- **Scope:** `go.mod`, project-local `.toolchain`, `internal/transport/pqc_test.go`,
  `.github/workflows/ci.yml`, `scripts/{check_vuln.sh,gen_sbom.sh,sbom.go}`,
  `Makefile` (`vuln`, `sbom`, `pgo`), `scripts/README.md`.

> **Later update (2026-12-20, final polish):** the follow-up dependency bump
> landed after this report: `google.golang.org/grpc v1.86.0`,
> `golang.org/x/net v0.65.0`, `google.golang.org/protobuf v1.36.12`,
> `golang.org/x/sys v0.51.0`, `golang.org/x/text v0.45.0` and a newer
> `google.golang.org/genproto/googleapis/rpc`. `scripts/check_vuln.sh ./...`
> (govulncheck v1.11.0, DB 2026-12-16) now prints `No vulnerabilities found.`
> and exits 0; the section 3 findings below are the pre-bump scan and are kept
> for history. `README.md` was also updated to Go 1.26.12 (`.claude/CLAUDE.md`
> is local-only). After the bump the SBOM has 58 components / 7 direct
> dependencies (§4 below records the pre-bump 57 / 6), and the CI `security`
> job's `make vuln` step is now blocking (§6 still says "non-blocking").

## 1. Go toolchain upgrade: 1.24.4 -> 1.26.12

- `go.mod`: `go 1.26.0`, `toolchain go1.26.12` (was `go 1.24.0`,
  `toolchain go1.24.4`). Dependency requirements were **not** changed.
- Project toolchain `/www/voicego/.toolchain/go` replaced with Go 1.26.12
  (copied from `GOPATH/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.12.linux-amd64`).
- Fallback retained: `/www/voicego/.toolchain/go1.24.4` (old toolchain tree).
- **Rollback:** restore `go 1.24.0` / `toolchain go1.24.4` in `go.mod`, then
  `mv .toolchain/go .toolchain/go1.26.12 && mv .toolchain/go1.24.4 .toolchain/go`.
  `.envrc` needs no change (it points `GOROOT`/`PATH` at `.toolchain/go`).
- Verified with the project-local toolchain (`GOTOOLCHAIN=local`):
  - `go version` -> `go version go1.26.12 linux/amd64`
  - `go build ./...` (default stub) PASS
  - `CGO_ENABLED=0 go build ./...` PASS
  - `go vet ./...` PASS
  - `make test` PASS (2m07s, all packages ok)
  - `GOMAXPROCS=6 make race` PASS (2m27s, all packages ok)
  - `make ctest`: espeak-ng + jack PASS, classic espeak SKIP (missing
    `libespeak-dev`/`<espeak/speak_lib.h>`, pre-existing host limitation)
  - `make real-headless-tests` PASS (alsa_real + jack_real)
  - `-tags espeak_ng_real`, `-tags piper_real`, `-tags alsa_real`,
    `-tags jack_real` whole-tree compiles PASS
  - `make verify-ldd`: PREREQUISITE-LIMITED (exit 3) — voicegod, espeak-ng,
    piper linkage assertions all pass; classic espeak and rhvoice skipped
    (pre-existing missing `libespeak-dev`, `librhvoice-dev`).
  - `go mod tidy -diff`: reports only the pre-existing
    `github.com/k2-fsa/sherpa-onnx-go-linux` direct-vs-indirect placement
    difference; left untouched to keep the bump dependency-neutral.

Note for tech-writer: `README.md:278` still says `Go 1.24+` and
`.claude/CLAUDE.md:50` mentions Go 1.24.4; both are owned by other agents and
were not edited here. Update them to Go 1.26.12.

## 2. PQC mTLS verification (`internal/transport/pqc_test.go`)

`TestTLSTransport_PQCHybridKeyExchangeDefault` uses only ephemeral
`newTestPKI` certs under `t.TempDir()` (no live certs/paths/daemons) and:

- asserts `BuildServerTLSConfig` leaves `CurvePreferences` empty (crypto/tls
  defaults, not a hard-coded list);
- wraps `GetConfigForClient` to observe the real ClientHello (returns nil, nil
  so behaviour is unchanged) and checks `SupportedCurves` contains
  `tls.X25519MLKEM768` and `SupportedVersions` contains TLS 1.3;
- dials through the production `TLSTransport` with a default-curve client and
  asserts both client and server `ConnectionState` negotiated TLS 1.3 +
  `CurveID == tls.X25519MLKEM768`;
- verifies mTLS auth still holds (`VerifiedChains` non-empty,
  `ClientIdentity` / `CertBoundIdentityOf` match the client cert) and data
  round-trips.
- Go 1.26 also enables `SecP256r1MLKEM768` / `SecP384r1MLKEM1024` by default;
  negotiation selects the first common preference (`X25519MLKEM768`).
- `GODEBUG=tlsmlkem=0` disables the hybrid groups in crypto/tls defaults; the
  test asserts the default posture and will fail under that override (documented
  in the test comment).

## 3. Vulnerability scan (`scripts/check_vuln.sh`, `make vuln`)

Pinned `golang.org/x/vuln v1.11.0` (govulncheck), run with Go 1.26.12:
`govulncheck` reports **9 call-graph-reachable vulnerabilities from 2 modules**
(exit 3), plus 5 module/package findings not reachable in the call graph and 11
module-level findings:

| Advisory | Module | Found | Fixed in |
|---|---|---|---|
| GO-2026-7052 | `golang.org/x/net` | v0.47.0 | v0.64.0 |
| GO-2026-6617 | `golang.org/x/net` | v0.47.0 | v0.60.0 |
| GO-2026-6612 | `golang.org/x/net` | v0.47.0 | v0.60.0 |
| GO-2026-6611 | `golang.org/x/net` | v0.47.0 | v0.60.0 |
| GO-2026-6603 | `golang.org/x/net` | v0.47.0 | v0.60.0 |
| GO-2026-6443 | `google.golang.org/grpc` | v1.78.0 | v1.82.2 |
| GO-2026-6348 | `google.golang.org/grpc` | v1.78.0 | v1.83.1 |
| GO-2026-6061 | `google.golang.org/grpc` | v1.78.0 | v1.82.1 |
| GO-2026-4762 | `google.golang.org/grpc` | v1.78.0 | v1.79.3 |

Findings are in the Go module dependency graph via gRPC/`x/net` (HTTP/2
transport used by go-plugin gRPC and `net/http` examples). Per task scope,
dependencies were **not** auto-bumped; a follow-up dependency upgrade should
move `google.golang.org/grpc` to >= v1.83.1 and `golang.org/x/net` to >=
v0.64.0 (resolving grpc/grpc-go and x/net dependencies consistently), then
re-run `make vuln`.

## 4. SBOM (`scripts/gen_sbom.sh`, `scripts/sbom.go`, `make sbom`)

Emits deterministic CycloneDX 1.5 JSON from `go list -m -json all` +
`go mod edit -json` using only the Go toolchain (`scripts/sbom.go` is
`//go:build ignore`, run via `go run`). Output has 57 components, 6 direct
dependencies, no timestamps/host paths; two consecutive runs were
byte-identical (`cmp` PASS), and `make sbom` writes
`build/sbom/voicego.cdx.json`.

## 5. PGO (`make pgo`)

Target prints the manual PGO workflow and commits no `default.pgo`: existing
profiles are stub-backend/host-specific and would perturb committed latency
baselines. Instructions cover collecting a CPU profile (benchmark or pprof
endpoint), merging with `go tool pprof -proto -output cmd/voicegod/default.pgo`,
re-measuring and obtaining perf-engineer sign-off.

## 6. CI (`.github/workflows/ci.yml`)

Authored for GitHub repo `Ravino/voicego`; YAML validated locally only, **not
executed on GitHub runners**. Jobs: `build-vet-fmt`, `test` (`make test` +
`make race`), `ctest` (apt native prerequisites, strict ctest, `make
verify-ldd`), `real-headless-tests`, `security` (SBOM artifact + non-blocking
`make vuln` while known grpc/x-net findings are tracked), plus
`workflow_dispatch` optional `bench-gate` and `client-conformance`. Pins Go
1.26.12; native prerequisites installed via apt: `pkg-config libespeak-dev
libespeak-ng-dev librhvoice-dev libasound2-dev libjack-jackd2-dev
libsamplerate0-dev`.
