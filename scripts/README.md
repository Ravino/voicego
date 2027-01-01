# voicego test-harness scripts

These scripts are part of the test harness for voicegod. All scratch, test
daemon and temporary files default under the repo-local temp root
`<repo>/tmp/` (git-ignored via `/tmp/` in `.gitignore`); root `/tmp` and
`$XDG_RUNTIME_DIR` are not used as fallbacks. They do **not** ship to
production. Their job is to prevent silent stale-binary regressions during
T1/T2/T3-style acceptance runs.

`TEST_TMP_ROOT` is the single documented override for the project temp root
(for example `TEST_TMP_ROOT=/var/tmp/vg make test` on a host whose checkout is
group/world-writable or whose work-tree path is too long for AF_UNIX sockets);
`VOICEGO_TEST_TMP_ROOT` is accepted as the internal alias used by the Makefile
and CI. `make` exports both, plus a project-local `TMPDIR`
(`${TEST_TMP_ROOT}/.go`, a dot-directory so Go's `./...` and `gofmt` ignore
transient build files).

> Production daemon (`pid` typically owned by user systemd at
> `~/.local/bin/voicegod`) is **never** touched by anything in this
> directory. `start_test_daemon.sh` refuses to operate on prod paths or on
> the bare process name `voicegod`.

## `with_test_tmp.sh`

**Purpose.** Run any command with `TMPDIR` pointing at a short, isolated
scratch directory and remove it on exit (including failed runs). The Go test
harnesses build stub plugin binaries at runtime in temp dirs; `cmd/voicegod`
and `internal/plugin` now register those dirs with a per-package `TestMain`
cleanup, and this wrapper is the outer safety net that also cleans up crashes
or killed runs. The dot-prefixed leaf is two hex chars (`.ab`) so Go package patterns
and `gofmt` ignore transient build files while AF_UNIX test socket paths stay
under the 107-byte limit.

The default parent is `<repo>/tmp/`. Plugin discovery requires every ancestor
directory of a plugin binary to be owned by root or the current user with no
group/world write bits (`/tmp` is allowed only as a root-owned sticky strict
ancestor). A checkout created with umask 0007 (for example mode 0770) makes
its own `tmp/` unusable for plugin fixtures; `with_test_tmp.sh` never changes
permissions of existing directories and no longer falls back to
`$XDG_RUNTIME_DIR` or `/tmp`: it exits 2 with a message to run
`chmod g-w <repo>` or set `TEST_TMP_ROOT` to a short safe user-owned path.
`--print-root` prints the selected canonical parent path without running a
command or warning.

Each wrapped command also gets private `XDG_{DATA,CONFIG,STATE,CACHE}_HOME`
directories under its per-run scratch dir, so tests never discover the user's
real installed plugins or read/write production config/state (`HOME` is left
unchanged for Go tooling defaults).

```bash
scripts/with_test_tmp.sh go test -shuffle=on ./...
scripts/with_test_tmp.sh --print-root   # safe scratch parent for this host
```

The Makefile's `test`, `race`, `ctest`, `real-prereq-tests`,
`real-headless-tests`, `client-conformance`, `fuzz-smoke` and `bench` targets
use it automatically (`TEST_TMP_ROOT` defaults to the output of
`with_test_tmp.sh --print-root`, and the Makefile passes it to the script as
`VOICEGO_TEST_TMP_ROOT`). Set `VOICEGO_TEST_KEEP_TMP=1` to keep the directory
for debugging. The CI and release workflows set `TEST_TMP_ROOT=/tmp/vg`
because GitHub-hosted runner work-tree paths
(`/home/runner/work/.../tmp/.ab`) exceed the 31-char limit; local runs keep
`<repo>/tmp`.

## `clean_test_tmp.sh`

**Purpose.** Remove stale scratch directories left under the project temp
root (`<repo>/tmp` or `TEST_TMP_ROOT`): abandoned `.ab` run dirs from
`with_test_tmp.sh` (and legacy unprefixed two-hex run dirs), stale Python
temp dirs under the private `.py` helper directory, plus legacy
`voicego*-bin-*` / `voicego-guard-regress.*` harness dirs. Only directories
owned by the current user are touched; by default only those older than 30
minutes are removed so a concurrent test run is not disturbed. `clean_test_tmp.sh`
refuses unsafe roots (`/`, `$HOME`, the repo root) and never scans outside the
configured root unless `VOICEGO_CLEAN_LEGACY_TMP_ROOT` is explicitly set to a
legacy directory (for example `/tmp` to sweep old leftovers); it is unset by
default. `make clean-test-tmp` wraps it; `CLEAN_ARGS="--all --dry-run"` passes
flags through.

`scripts/test_clean_tmp_regression.sh` is a self-contained regression for its
defaults (keeps fresh dirs, removes old matching dirs, ignores unrelated and
non-hex names, honors `--all`, rejects unknown arguments and unsafe roots). Its
scratch dir is created under the project temp root (`<repo>/tmp` or
`TEST_TMP_ROOT`), and it never touches `/tmp` or real run dirs. Wired into
`make clean-tmp-regression` and `make gate`.

## `vg_tmp.py`

**Purpose.** Small stdlib helper imported by `scripts/test_*.py` and Python
build helpers (`data_asset_common.py`, `elf_audit.py`,
`plugin_catalog_common.py`, `build_plugin_catalog.py`,
`piper_streaming_models.py`, `resolve_plugin_inputs.py`). Its `tmp_root()`
resolves the project temp root and `configure()` points both
`tempfile.tempdir` and child-process `TMPDIR` at it, so Python `tempfile`
defaults, fixtures and subprocesses stay off root `/tmp` and
`$XDG_RUNTIME_DIR`. By default the root is `<repo>/tmp/.py` (a dot-directory
so Go's `./...` and `gofmt` ignore it); an explicit `TEST_TMP_ROOT` /
`VOICEGO_TEST_TMP_ROOT` or per-run wrapper `TMPDIR` overrides it.

## `check_systemd_units.sh`

Static verification of `contrib/systemd/voicegod.service`,
`voicegod.service.hardened`, `voicegod.socket`, `voicegod-socket.conf` and the
documented paths/shutdown semantics in `contrib/systemd/README.md`,
`docs/DEPLOYMENT.md` and `docs/CONFIG.md`. It never starts a daemon or a unit;
when `systemd-analyze` is installed it also runs a syntax-only `verify`
(tolerating only benign pre-install/runner warnings: missing ExecStart
binary, non-strict user/group names, removed-option notices from dependency
units such as `CPUAccounting=`, and man-page verification failures). Any
other output still fails the check. Wired into `make systemd-units` and
`make gate`.

## `verify_ldd.sh` and `build_verify_ldd.sh`

**Purpose.** Assert the hard linkage invariant for the core release:
`voicegod` links no TTS library and only audio CGO
(`asound`/`jack`/`samplerate`); its native PipeWire sink is dlopened, so it
must also acquire NO hard `libpipewire` DT_NEEDED. The core `espeak-ng` plugin
links `libespeak-ng` and never classic `libespeak.so*`; the optional classic
`espeak` plugin links `libespeak.so*` and never `libespeak-ng`, while optional
out-of-core classic espeak, RHVoice, piper and piper-streaming plugins are not
part of this core check; their own bundle builders and tests cover them. The pure-Go
`voicego` control/plugin CLI is checked for no TTS/audio/pipewire libraries
both in build mode (`voicego-ldd`) and release-stage mode (`usr/bin/voicego`);
in release-stage mode a staged `usr/bin/voicego-plugin` is also checked for no
TTS/audio/pipewire libraries.

`build_verify_ldd.sh` builds `voicego-ldd` (`CGO_ENABLED=0 ./cmd/voicego`,
unconditional, no native prerequisites) and the two core native `*-ldd`
binaries under `$(VERIFY_BUILD)` (default `build/verify-ldd`) — `voicegod` and
`voicego-engine-espeak-ng` — only when the target's native prerequisites pass
`check_native_prereqs.sh`. `voicegod` is built with `VOICEGOD_TAGS` (default
`alsa_real,jack_real,pipewire_real`) and therefore requires the combined
`voicegod` prerequisite (`sinks` + `pipewire`). Binaries whose prerequisites
are missing are reported as `SKIP ... prerequisite missing`, removed if stale,
and listed in `$VERIFY_BUILD/skipped.txt`; they are **not** treated as linkage
failures. A build failure after prerequisites passed is a hard failure.

`verify_ldd.sh` asserts every binary that was built. Exit codes:
- `0` — all core binaries built and every assertion passed.
- `1` — a built binary violated the invariant (or its build failed).
- `2` — usage/tool error, or a missing binary not marked prerequisite-skipped.
- `3` — prerequisite-limited: some binaries were skipped for missing native
  prerequisites; every binary that could be built passed all assertions. Not a
  linkage violation.

Invoked by `make verify-ldd` and by the real-backend stage of `make gate`.
`make gate` still runs `build`/`test`/`vet`/`fmt-check`/`ctest` first, reports
prerequisite skips clearly, and exits non-zero (make reports `Error 3`) when
the host lacks the native dev packages rather than claiming full verification;
when all prerequisite packages are present it also runs the whole-tree
`REAL_TAGS` build. Missing prerequisites on Debian 13: `pkg-config`,
`libespeak-ng-dev`, `libasound2-dev`, `libjack-jackd2-dev`,
`libsamplerate0-dev`, `libpipewire-0.3-dev` (headers only; dlopened at
runtime). Optional out-of-core classic espeak, RHVoice, piper and piper-streaming
prerequisites are probed by `check_native_prereqs.sh` for their own bundle
builds, not by `make verify-ldd`.

## `check_native_prereqs.sh`

**Purpose.** Probe and report host prerequisites for the real-tag builds
without compiling anything: pkg-config `alsa`/`jack`/`samplerate` for the
`alsa_real`/`jack_real` sink tags; pkg-config `libpipewire-0.3` plus a
`<pipewire/pipewire.h>` preprocess probe for `pipewire_real` (headers only —
`libpipewire-0.3.so.0` is dlopened at runtime, so no `-lpipewire` link library
is required at build); the combined `voicegod` target (`sinks` + `pipewire`);
header + link probe for core `espeak-ng` (`espeak-ng/speak_lib.h`,
`-lespeak-ng`); optional out-of-core classic `espeak`, `rhvoice`, `piper` and
`piper-streaming` check the normalized external engine inputs
(`ESPEAK_ENGINE_DIR`, `RHVOICE_ENGINE_DIR`, `PIPER_ENGINE_DIR`,
`PIPER_STREAMING_ENGINE_DIR`: `include/<engine>_tts.h`, `lib<engine>_tts.a`
and, for piper/piper-streaming, their declared runtime libraries under `lib/`).

```bash
scripts/check_native_prereqs.sh              # core release targets only
scripts/check_native_prereqs.sh pipewire     # one target
scripts/check_native_prereqs.sh espeak-ng    # one target
scripts/check_native_prereqs.sh voicegod espeak-ng  # full core release set
scripts/check_native_prereqs.sh espeak rhvoice piper piper-streaming  # optional out-of-core probes
make real-prereqs                            # same via Make (core targets)
```

The default set is the core release targets (`sinks`, `pipewire`,
`espeak-ng`) and matches `make real-prereqs`; the optional out-of-core classic
espeak, RHVoice, piper and piper-streaming probes run only when named explicitly, so a host
without those optional prerequisites does not exit `3` for a core-only check. Exit `0` all
requested prerequisites present, `3` one or more missing (prerequisite-limited
host, not a build/linkage failure), `2` usage/tool error. Respects `GO`, `CC`
and `CGO_CFLAGS`.

## `run_ctest.sh`

**Purpose.** Run the C callback/ringbuffer tests in
`cmd/voicego-engine-espeak-ng/callback_ctest_test.go` and
`plugins/output/{jack2,pipewire}/ctest_hooks_real_test.go` (plus their
`ctest_hooks.go` / `ctest_hooks_real.go` cgo wrappers) using tags
`espeak_ng_real,voicego_ctest`, `jack_real,voicego_ctest` and
`pipewire_real,voicego_ctest` and `-run '^TestC_'`. Classic espeak 1.1.0
replaces its old C callback/ringbuffer tests with the native staticlib
integration suite (`go test -tags espeak_real ./cmd/voicego-engine-espeak`,
requiring a normalized engine input), so there is no optional classic ctest
suite.

Each suite compiles the real backend and therefore needs its engine's dev
header+lib or, for the JACK/PipeWire suites, the sink prerequisites (`sinks`
pkg-config `alsa`, `jack`, `samplerate`; `pipewire` pkg-config
`libpipewire-0.3` + headers). If missing, the suite prints `SKIP: ctest
<name>: prerequisite missing on host` with the missing header/lib line and
continues; when the prerequisite is present the suite runs and a failure fails
the target. The JACK suite drives the pure-C supervision callbacks directly
and never connects to a live JACK server; the PipeWire suite drives the C SPSC
ring/render hooks with synthetic buffers only and never contacts a PipeWire
daemon or audio device. `CTEST_STRICT=1` turns a skipped prerequisite suite
into exit `3` (use on CI/release hosts that expect native dev packages). Exit
codes: `0` applicable suites passed (skips allowed unless strict), `1` test
failure, `2` usage/tool error, `3` strict mode with a skipped suite. Wired
into `make ctest`, which is a prerequisite of `make gate`.

### Real-tag sink unit tests (`make real-headless-tests`)

`make test` / `make race` run the default stub builds only and stay portable
even with `CGO_ENABLED=0` or no C compiler. The real-tag sink package tests
need their native pkg-config prerequisites (`sinks` for ALSA/JACK, `pipewire`
headers for the PipeWire suite); each suite is compiled and run hermetically by
`make real-headless-tests` and skips independently when its prerequisite is
missing:

```bash
make real-headless-tests       # wired into `make gate`; skips suites with missing prereqs
REAL_HEADLESS_STRICT=1 make real-headless-tests   # missing prereq exits 3
make pipewire-tests            # focused stub + real-tag PipeWire sink tests
```

The target runs `-tags alsa_real ./plugins/output/alsa`, `-tags jack_real
./plugins/output/jack2` and `-tags pipewire_real ./plugins/output/pipewire` via
`scripts/run_real_headless_tests.sh`, which unsets the live opt-ins
(`VOICEGO_ALSA_REAL_DEVICE`, `VOICEGO_JACK_DUMMY_SERVER`,
`JACK_DEFAULT_SERVER`, `VOICEGO_PIPEWIRE_REAL_LIVE`,
`VOICEGO_PIPEWIRE_LIBRARY`). All suites avoid the live audio stack by default:
ALSA tests use the `null` PCM unless `VOICEGO_ALSA_REAL_DEVICE` is set
(`live_real_test.go` skips otherwise); the live-JACK tests skip unless both
`JACK_DEFAULT_SERVER` is non-default and `VOICEGO_JACK_DUMMY_SERVER=1`
(`jack2_real_test.go`); the PipeWire real-tag tests use injected fake handles or
the dlopen-missing-library path, and the live test skips unless
`VOICEGO_PIPEWIRE_REAL_LIVE=1` AND `XDG_RUNTIME_DIR` is non-default
(`live_real_test.go`). Run them under `/live-test` rules only when setting
those opt-in variables. `make gate` still compiles the real backends and checks
linkage via `build_verify_ldd.sh`.

### Native prerequisite tests (`make real-prereq-tests`)

The host-dependent `TestRealPrereq_*` checks in
`cmd/voicego-engine-{espeak,rhvoice,piper,piper-streaming}/native_prereq_test.go` are gated
behind the explicit `voicego_real_prereq` build tag. They cover the optional
out-of-core classic espeak, RHVoice, piper and piper-streaming normalized
engine inputs (`ESPEAK_ENGINE_DIR` / `RHVOICE_ENGINE_DIR` / `PIPER_ENGINE_DIR` /
`PIPER_STREAMING_ENGINE_DIR`; piper and piper-streaming also check their
declared runtime libraries); the tests skip when their inputs,
compiler or voice data are absent. Default `make test` and `make race` never compile them, so the
stub-only lane stays portable on `CGO_ENABLED=0` or compiler-less hosts. Run
them explicitly:

```bash
make real-prereq-tests
```

Each test probes cgo/compiler/module/voice data and skips clearly when its
prerequisite is missing; nested `go` builds run in their own process group and
are killed as a group on timeout.

### Client conformance (`make client-conformance`)

Focused run of the real-client conformance tests in `cmd/voicegod`:
`TestSpeechdPython_Conformance*` (stock Python `speechd` package) and
`TestLibSpeechd_*` (`spd-say` and a C probe linked against `-lspeechd`). They
drive the isolated stub harness (stub engines, `null` sink, temp UNIX socket,
explicit `SPEECHD_ADDRESS`) and skip cleanly when the client pieces are
absent, so they are excluded from default `make test` and `make gate`; run
this target explicitly:

```bash
make client-conformance
```

Focused `-count=1 -v` run under `scripts/with_test_tmp.sh`. Install the
clients on Debian/Ubuntu with `speech-dispatcher python3-speechd
libspeechd-dev`.

## Public plugin contract (`make plugin-contract`)

**Purpose.** Verify the public plugin contract (ADR-0007 §5) without touching
audio devices, daemons or production paths. `scripts/plugin_contract_check.sh`
runs, in order:

1. the public import boundary test (`TestPublicImportBoundary` in
   `pkg/api/types`: `pkg/api/**`, `pkg/sdk/**`, `examples/**` and
   `cmd/voicego-engine-*` must not import `voicego/internal/...`);
2. focused plugin tooling tests: `pkg/sdk/engine/enginetest`,
   `cmd/voicego-plugin` (CLI `init`/`check`/exit codes) and `cmd/voicegod`'s
   `TestLint*` diagnostics tests (the full suites also run under `make test`);
3. the nested external module `examples/external-engine` built and tested
   offline (`GOPROXY=off GOSUMDB=off go build/test -mod=readonly ./...`), with
   `replace voicego => ../..`; the binary is written to
   `$(PLUGIN_CONTRACT_OUT)/voicego-engine-hello` (default
   `${TMPDIR:-/tmp}/vg-pc`, a short owner-only dir inside the safe per-run
   scratch directory);
4. `voicego-plugin check` (black-box go-plugin conformance) against that
   binary, both with built-in defaults and with `--config
   examples/external-engine/hello.toml`, after building the CLI into the same
   scratch dir.

The root module cache must already be warm (`go mod download`; CI does this in
the `plugin-contract` job). The target is wired into `make gate` and wraps
TMPDIR with `scripts/with_test_tmp.sh` so go-plugin temp dirs stay short and
are cleaned on exit. Scratch binaries go to `${TMPDIR:-/tmp}/vg-pc` (owner-only,
inside the safe per-run scratch dir) because plugin discovery validates the
whole ancestor chain of every checked binary; a work-tree path under a
group-writable checkout would be rejected. Exit codes: `0` all checks passed,
`1` a check failed, `2` usage/tool error. `make build` / `go build ./...` already
includes `cmd/voicego-plugin`; `scripts/build_release.sh` also builds it
(CGO disabled, `-trimpath`, no TTS/audio/pipewire libs) and stages it as
`usr/bin/voicego-plugin` in the release artifacts (deb/tarball/Arch), and
`release_check.sh` exercises the packaged CLI.

```bash
make plugin-contract
# manual equivalent, using a safe scratch output dir:
scratch="$(scripts/with_test_tmp.sh --print-root)"
pc="${scratch}/vg-pc"
(umask 077; mkdir -p "${pc}")
go test -count=1 -run '^TestPublicImportBoundary$' ./pkg/api/types
(cd examples/external-engine && GOPROXY=off go build -o "${pc}/voicego-engine-hello" . && GOPROXY=off go test -count=1 ./...)
chmod 0755 "${pc}/voicego-engine-hello"
go run ./cmd/voicego-plugin check "${pc}/voicego-engine-hello" \
    --config examples/external-engine/hello.toml
```

## `check_vuln.sh` (`make vuln`)

**Purpose.** Run `govulncheck` against the module build with a pinned tool
version (`golang.org/x/vuln v1.11.0`, verified with the project toolchain Go
1.26.12) without touching `go.mod`/`go.sum` or installing globally. The script
builds the pinned tool with `go install ...@${GOVULNCHECK_VERSION}` into
`build/tools/` (inside the work tree), then executes it directly so
govulncheck's exit code is preserved. Exit codes (govulncheck v1.11.0's own):
`0` no vulnerabilities found, `3` vulnerabilities found, `1` other
govulncheck/package scan error, `2` govulncheck usage error or this script's
setup failure (missing `go`, non-executable `GOVULNCHECK`, failed `go
install`). govulncheck v1.11.0 itself returns `2` for usage errors (bad
flags, no packages) and `1` for package-resolution/scan errors, so `2` is
shared with script setup failures. Relative `GO`, `GOVULNCHECK` and
`GOVULNCHECK_TOOLS_DIR` paths are resolved against the caller's cwd before
the script cds to the repo root. The first run downloads the tool and the
vulnerability DB into the Go module cache; set `GOVULNCHECK` to a preinstalled
binary for offline runs (`GOPROXY=off` with the default install path fails at
`go install` with exit 2), or `GOVULNCHECK_VERSION` to bump the pin after
re-verifying.

```bash
make vuln                               # scripts/check_vuln.sh ./...
make vuln VULN_ARGS='-show verbose ./...'
mkdir -p build && scripts/check_vuln.sh -json ./... > build/vuln.json
```

The initial scan on 2026-12-20 reported 9 call-graph-reachable findings in 2
modules (`golang.org/x/net v0.47.0` and `google.golang.org/grpc v1.78.0`) plus
lower-confidence module findings; details are in
`docs/reports/2026-12-20-go-engineer-toolchain-ci.md`. The subsequent
dependency bump to `golang.org/x/net v0.65.0` and
`google.golang.org/grpc v1.86.0` cleared them: a rerun against the current
module reports `No vulnerabilities found.` (exit 0) with the same pinned tool.
Dependencies are not auto-bumped by this target — upgrade them in a separate
dependency change and re-run `make vuln`. The CI `security` job runs
`make vuln` blocking: the scan is clean with current dependencies, so future
findings or tool/setup failures fail the job.

## `gen_sbom.sh` (`make sbom`)

**Purpose.** Emit a deterministic CycloneDX 1.5 JSON SBOM for the voicego
module using only the Go toolchain (`go list -m -json all` + `go mod edit
-json`, parsed by the build-ignored helper `scripts/sbom.go`). No syft,
cyclonedx-gomod or jq is required. The output contains no timestamps, host
paths or random IDs; components are sorted by module path and runs on the same
tree/toolchain are byte-identical. The root version defaults to
`0.0.0-devel` and can be set with `VOICEGO_SBOM_VERSION`; direct dependencies
(from `go.mod` non-indirect requires) are marked with the `go:direct`
property and listed in the root `dependencies.dependsOn`.

`make sbom` uses the script's output-file mode, which resolves a relative
output path against the caller's cwd, writes to a unique `mktemp` file in the
target directory and renames it into place only on success (`mv --`), so an
existing SBOM is never truncated or overwritten by a failed generation.

```bash
make sbom                               # -> build/sbom/voicego.cdx.json
scripts/gen_sbom.sh                     # JSON to stdout
scripts/gen_sbom.sh build/voicego.cdx.json
```

## Profile-Guided Optimization (`make pgo`)

No `cmd/voicegod/default.pgo` is committed. The only available profiles come
from stub-backend benchmarks on a shared host; committing one would bake in
unrepresentative, host-specific branch weights and perturb the latency
baselines. `make pgo` prints the manual workflow: collect CPU profiles from a
representative workload (stub benchmark or load-tested test daemon's
`/debug/pprof/profile`), merge with `go tool pprof -proto -output
cmd/voicegod/default.pgo ...`, rebuild, and re-measure against the committed
baseline before committing the profile with perf-engineer sign-off. Go's
default `-pgo=auto` uses `default.pgo` when present; `-pgo=off` disables it.

## CI workflow (`.github/workflows/ci.yml`)

Authored for the GitHub repository `Ravino/voicego`. The workflow sets
`TEST_TMP_ROOT=/tmp/vg` (and `VOICEGO_TEST_TMP_ROOT=/tmp/vg`) at workflow env
level so GitHub runner work-tree paths never push AF_UNIX test sockets over
the 107-byte limit. Jobs: `build-vet-fmt` (`go mod download` before
`go mod verify`, stub build, `CGO_ENABLED=0` build, vet, fmt-check,
`make systemd-units`, `make clean-tmp-regression`), `test` (`make test` +
`make race`, `GOMAXPROCS=6`), `plugin-contract` (`go mod download`, then
`make plugin-contract`: boundary scan, enginetest/CLI/lint tests, offline
external nested module build/test, `voicego-plugin check` smoke),
`ctest` (apt installs the core native
prerequisites `pkg-config libespeak-ng-dev libasound2-dev libjack-jackd2-dev
libsamplerate0-dev libpipewire-0.3-dev`; `CTEST_STRICT=1 make ctest`; `make
verify-ldd`), `real-headless-tests` (apt installs only the
sink prerequisites `pkg-config libasound2-dev libjack-jackd2-dev
libsamplerate0-dev libpipewire-0.3-dev`; `REAL_HEADLESS_STRICT=1 make
real-headless-tests`), `security` (SBOM artifact + blocking `make vuln`), and
`workflow_dispatch`-only optional jobs `bench-gate` and `client-conformance`
(installs `speech-dispatcher python3-speechd libspeechd-dev`). Optional
out-of-core classic espeak, RHVoice and piper plugins are not built by CI.
The workflow pins
Go 1.26.12 — keep it in sync with `go.mod`'s `toolchain` line.

## `test_harness_guard.sh`

**Purpose.** Assert the in-memory image of a running PID matches the
on-disk binary it was supposedly launched from. Catches the v11 gremlin
where a stale test daemon survives a rebuild and validates the wrong code
(running `md5=9c5c87…` while disk says `6b7d75…`).

**How.** `md5sum /proc/<pid>/exe` (the kernel image) vs `md5sum <disk>`.
Exits **99** on mismatch — a load-bearing code the harness wrapper checks
for and propagates.

**Two modes.**

```bash
# 1) single-PID mode — back-compat, used directly on voicegod itself.
scripts/test_harness_guard.sh <pid> <disk_binary_path>

# 2) all-children mode — walks every child of <parent_pid>, looks each
#    one up by /proc/<child>/exe basename in <libexec_dir>, and verifies.
scripts/test_harness_guard.sh --all-children <parent_pid> <libexec_dir>

# exit 0  → FRESH
# exit 99 → STALE (abort the run, do not record numbers)
# exit 2  → bad invocation / PID gone / dir unreadable
```

**The substring caveat (W3 / v13).** Earlier ad-hoc invocations resolved
plugin child PIDs with `pgrep -f voicego-engine-espeak`. The `-f` flag
matches against the full command line as a regex *substring*, so it
returns BOTH `voicego-engine-espeak` AND `voicego-engine-espeak-ng`
pids — and v13 mis-attributed espeak-ng's running md5 to espeak's disk
binary, raising a false `STALE` alert.

`--all-children` mode is immune to this by construction:
- enumerate children with `pgrep -P <parent>` (PID-of-parent, not regex);
- for each child, read `/proc/<child>/exe` — kernel-authoritative;
- extract the basename via bash `${var##*/}` — pure string slice, not
  regex, no prefix/substring ambiguity;
- look up `<libexec_dir>/<basename>` on disk — exact filename match;
- md5sum both sides.

The matcher never sees a substring relationship between `espeak` and
`espeak-ng`; they are simply different basenames.

**When.** Before *every* verify run, on:
- the test voicegod PID against the test install path (single-PID mode)
- every plugin child via `--all-children` against the libexec dir

The wrapper `start_test_daemon.sh` calls both automatically; in ad-hoc
sessions, run them yourself before believing any latency/PCM number.

## `test_guard_regression.sh`

Self-contained regression for the substring trap above. Spawns two fake
plugin processes named `voicego-engine-espeak` and `voicego-engine-espeak-ng`
in a tmpdir, runs `--all-children`, and asserts both are reported FRESH
against their own md5 (no cross-attribution). Then poisons the espeak-ng
disk binary and asserts the guard exits 99 for espeak-ng *only*, leaving
espeak still FRESH.

```bash
scripts/test_guard_regression.sh
# exit 0 → both cases pass
```

## `composition_verify.sh`

**Purpose.** Static-marker scan over the core release binaries (`voicegod`
plus `voicego-engine-espeak-ng`) to assert that EVERY accumulated fix-round
symbol/string is still present; optional out-of-core classic espeak, RHVoice
and piper plugins are also scanned when installed in `<libexec_dir>` and
skipped otherwise.
Catches the "silently dropped during rebuild" failure mode that a behavioural
test would only flag after hours of integration runs.

**Markers covered (19 core probes; optional plugins add up to 16 more).**
- voicegod: pprof handlers, dispatcher cancel path, engine gate, catalogue
  indexer, sink serveCancel, **L1** SSML-bypass-for-CHAR
  (`enqueueSpeakOpts`), **S2** writer-priority lane
  (`priorityCritical`/`criticalDropped`), **S6** stale-cancel drain
  (`clearCancel`).
- espeak-ng: SIGUSR2 dump, P1 backend cancel, P2 `lastVoiceLoaded`, V1
  dialect bridge (`voicego_ng_set_voice_by_language`), setup-cancel
  (`pendingCmds`/`cancelCh`), producer-abort log line.
- espeak (vanilla) and rhvoice: SIGUSR2 dump, R1 backend cancel, setup-cancel,
  producer-abort.
- piper: SIGUSR2 dump, `sanitizeForPiper`, `preloadVoices`, R3
  `warnSuboptimalConfig`, `ErrSuperseded`, R3 WARN format
  (`voice_lru_cap` + `num_threads`).

**Algorithm.** For each marker, try `go tool nm` first; if no symbol hit,
fall back to a rodata scan via `strings`. A marker PASSES if EITHER probe
hits. This survives inlining/dead-code elimination as long as either the
symbol or the format-string is retained.

**Usage.**

```bash
scripts/composition_verify.sh <bin_dir> <libexec_dir>
# exit 0 → every marker PASS
# exit 1 → one or more markers missing (a fix didn't survive the rebuild)
# exit 2 → bad invocation / unreadable binary
```

Example, against the owner's install:

```bash
scripts/composition_verify.sh \
    ~/.local/bin \
    ~/.local/libexec/voicego
```

Lives in `scripts/` (not `/tmp`) so it survives reboots and ships with the
repo for future rebuild-acceptance runs.

> Implementation note: `set -uo pipefail` is intentionally avoided —
> `grep -q` exits 0 on first match, SIGPIPE-ing the upstream `go tool nm`,
> which then under `pipefail` would falsely propagate as pipeline failure.
> Only `set -u` is enabled.

## `start_test_daemon.sh`

**Purpose.** Single-entrypoint wrapped startup for a test daemon. Stops a
previous test daemon only if its PID is recorded in `<socket>.pid` AND that
PID's `/proc/<pid>/exe` is exactly `--install-bin` (it never kills by process
name), removes the socket, copies LATEST disk binaries into the test install
paths, launches via a caller-supplied launcher script in its own
session/process group (`setsid`), waits for the socket, then runs
`test_harness_guard.sh` on the daemon PID (resolved by exact
`/proc/<pid>/exe` match) *and every plugin child PID*. Exits 99 on any
staleness. The daemon PID is recorded in `<socket>.pid` for the next run.

**Refuses** to run if `--install-bin` resolves to a production path
(`~/.local/bin/voicegod`, `/usr/local/bin/voicegod`, `/usr/bin/voicegod`)
or if `--procname` is `voicegod` (which would match production). It also
validates `--libexec` before touching anything: plugin discovery rejects any
binary with a group/world-writable ancestor directory, so a checkout under a
group-writable parent (for example `/www/voicego` mode 0770) is not usable for
plugins. Fix the checkout permissions (`chmod g-w /www/voicego`) or place the
whole test dir under a safe `TEST_TMP_ROOT`; keep the socket, daemon binary and
launcher under the designated test dir and put `--libexec` (and the daemon
config's `[engines].plugin_dir`) under the same safe root:

**Invoke (T1 example).**

```bash
test_dir="${TEST_TMP_ROOT:-/www/voicego/tmp}/voicego-test"
libexec="${test_dir}/libexec"
scripts/start_test_daemon.sh \
  --procname vgod-t1bin \
  --socket "${test_dir}/voicego-t1.sock" \
  --src-bin /www/voicego/voicegod \
  --install-bin "${test_dir}/vgod-t1bin" \
  --src-libexec /www/voicego \
  --libexec "${libexec}" \
  --launcher "${test_dir}/launch-t1.sh" \
  --engines espeak-ng
```

Set `[engines].plugin_dir = "<libexec>"` in the test daemon config to match.

The default engine list is the core `espeak-ng` only. Add optional
out-of-core engines (for example `--engines espeak-ng,espeak` or
`--engines espeak-ng,piper`) only when the corresponding plugin is installed
and its library/model/voice data is available.

**Output.** On success the last stdout line is the daemon PID — callers
can capture it.

## `test-daemon-aloop.toml.example`

**Purpose.** Durable, commented template for a TEST voicegod daemon that
routes audio into **snd-aloop** so a PCM listener (`arecord`) can capture
and analyse it. Copy to `${TEST_TMP_ROOT:-<repo>/tmp}/voicego-test/` and edit
the socket path / loopback subdev before a run.

**The gremlin it documents.** Multiple acceptance runs (v19 Front A most
recently) wasted a full storm capturing pure silence because the daemon's
sink was not real. There are TWO independent causes, BOTH invisible to the
md5 staleness guard:

1. **Build-tag stub.** Real vs stub ALSA is selected at COMPILE time by the
   `alsa_real` build tag (`backend_alsa.go` vs `backend_stub.go`). A binary
   built without `alsa_real` emits silent stub output regardless of `device`.
2. **Config — no/broken sink.** `[[include.output]]` supports ONLY a `path`
   key (`internal/config/types.go` `IncludeEntry{Path}` — there is no inline
   form). A missing/empty/typo'd sidecar yields an empty output set or a sink
   that fails `parseExtra` (`ErrDeviceMissing`). Crucially, `config.Validate`
   only checks that `defaults.output_module` and the SPEC §9.1 always-loaded
   "alsa" key resolve in the compile-time **registry** (`init()` always
   registers "alsa") — it does NOT open the device. The real
   `snd_pcm_open` happens lazily at first SPEAK, and an open failure does not
   abort startup. So a daemon with a broken sink validates clean, accepts
   SPEAKs, and emits nothing.

The template inlines the required sidecar content as a comment and points the
include `path` at it. It deliberately makes ALSA the default `output_module`
(production defaults `jack2`) and omits the jack2 include — this is an
ALSA-only snd-aloop capture run.

**snd-aloop pairing.** `DEV=0` (playback) ⇄ `DEV=1` (capture) on a matching
`SUBDEV`. The daemon writes `plughw:CARD=Loopback,DEV=0,SUBDEV=5`; `arecord`
reads `plughw:CARD=Loopback,DEV=1,SUBDEV=5`. Production owns some subdevs —
pick a free pair.

## `assert_real_sink.sh`

**Purpose.** The guard the md5 check cannot provide: prove at runtime that the
daemon opened a **real** audio backend and that audio actually reaches the
snd-aloop capture subdevice. Run it AFTER the staleness guard and BEFORE any
storm. A fresh-but-stub binary, or a daemon whose sole sink failed to open,
passes the md5 guard but FAILS this one.

**Ultimate proof (default).** SPEAK a phrase over raw SSIP while `arecord`
captures the matching capture subdev, then assert captured int16 `RMS` exceeds
a floor (default 500; silence is ~0–5). The SSIP exchange is minimal and
self-contained (a python3 AF_UNIX one-liner — no `voicego_orca` import): it
sends `SPEAK`, waits for the `230 OK RECEIVING DATA` go-ahead, ships the text
+ `.` terminator. Pure-silence capture → exit 99.

**Fast structural pre-check (`--check-fds`).** Inspect `/proc/<pid>/fd` for an
open `/dev/snd/*` handle. The real backend holds one for the sink's lifetime;
the stub never touches `/dev/snd`. Absence is a definitive negative; presence
is necessary but the RMS capture is the positive proof. `--pid` also enables
this as a non-fatal pre-flight in the default mode.

**Sidecar emitter.** `--emit-sidecar PATH` writes the canonical ALSA aloop
sidecar TOML (kept in lockstep with the `.toml.example` comment) so the run
cannot drift from a hand-edited sidecar.

```bash
# strongest check (default): SPEAK + capture + RMS assert
scripts/assert_real_sink.sh \
  --socket "${TEST_TMP_ROOT:-/www/voicego/tmp}/voicego-test/voicego.sock" \
  --capture-dev plughw:CARD=Loopback,DEV=1,SUBDEV=5 \
  --pid <test_daemon_pid> \
  --log "${TEST_TMP_ROOT:-/www/voicego/tmp}/voicego-test/daemon.log"

# fast structural only
scripts/assert_real_sink.sh --check-fds --pid <test_daemon_pid>

# write the sidecar the .toml.example expects
scripts/assert_real_sink.sh --emit-sidecar "${TEST_TMP_ROOT:-/www/voicego/tmp}/voicego-test/alsa-aloop-sub5.toml"

# exit 0  → PASS (real sink, audible PCM)
# exit 99 → FAIL (stub / silent / no sink) — DO NOT record storm numbers
# exit 2  → bad invocation / daemon unreachable
```

Lives in `scripts/` (survives reboot) so future capture runs cannot repeat the
silent-capture waste.

---

## Performance measurement scripts

These scripts support `make bench`, the stored baselines under
`docs/reports/bench-baselines/` (see that directory's `README.md`) and the
idle-RSS budget. The default benchmark/gate targets use only stub backends,
in-process servers, temp sockets and the null sink — **no daemon, audio device
or production path is touched**. Only `measure_idle_rss.sh` starts an isolated
test daemon, and only through `scripts/start_test_daemon.sh`.

### `bench_conditions.sh`

Prints the condition record for a benchmark run (UTC date, git commit +
worktree dirty state, hostname, CPU model, kernel, CPU governor, loadavg,
`free -g`, `/proc/pressure/memory`, Go version, GOMAXPROCS, build tags,
TMPDIR, audio/daemon note, `benchstat` availability and the command lines).
`make bench` writes it to `build/bench/runs/<UTC ts>/CONDITIONS.txt`; a new
baseline stores the same content as `CONDITIONS.md`.

```bash
GO=go scripts/bench_conditions.sh "go test ..." "go test ..."
```

### `bench_gate.sh`

Compares a benchmark run directory against a stored baseline (contract §3.2–
§3.3):

```bash
scripts/bench_gate.sh docs/reports/bench-baselines/2026-12-19 build/bench/runs/<UTC ts>
# or via Make (see below); BENCHSTAT=/path/to/benchstat overrides the tool path
```

- Parses the raw `go test -bench` output with a small awk median parser
  (replicates are grouped after stripping the `-<GOMAXPROCS>` suffix) and
  enforces the per-benchmark absolute ns/op ceilings, relative ns/op limits
  and the hard `allocs/op` freeze (any increase vs baseline fails; stated
  absolute alloc ceilings apply too). `B/op` is informational. Linear-scan
  catalog reference benchmarks are informational only.
- If `benchstat` exists at `$BENCHSTAT` (default
  `.toolchain/gopath/bin/benchstat`), its output is saved to
  `benchstat.txt` and a significant (p<0.05) ns/op regression >10% also
  fails. If absent it prints a clear message that p-values were skipped and
  uses the median fallback. Install with:
  `GOBIN=/www/voicego/.toolchain/gopath/bin go install golang.org/x/perf/cmd/benchstat@<pinned-version>`
  (pin/record the exact version; the module is not cached in the local
  toolchain by default).
- Writes the table, any `FAIL` lines and the benchstat output to
  `<run-dir>/compare.txt`. Raw `micro.txt`/`e2e.txt` are never modified and a
  failing comparison is preserved. Exit `0` pass, `1` gate failure, `2`
  usage/missing inputs.

Gated benchmarks and thresholds live in the script's awk `BEGIN` block
(dispatch enqueue-only and enqueue→first chunk, SSIP text/framed read, E2E
first-chunk, synth first chunk, espeak stub, ALSA stub write, JACK hot path
and full ring write, metrics observe hot path, and indexed catalog lookups).

### `measure_idle_rss.sh`

OS-level idle-RSS / idle-connection measurement (contract §3.3; **not** in
`make gate`; run only under `/live-test`-style isolated test-daemon rules):

```bash
. ./.envrc
scripts/measure_idle_rss.sh            # stages 0,10,50,100; default budgets
scripts/measure_idle_rss.sh --keep     # keep the per-run test dir for debugging
```

What it does:
1. Builds stub `voicegod` and `cmd/voicego-engine-stub` (default tags; no
   native TTS libs, no real audio) into
   `${VOICEGO_TEST_DIR:-${TEST_TMP_ROOT:-<repo>/tmp}/voicego-test}/rss-<UTC ts>/`.
2. Writes an isolated config with the `null` sink, the stub engine, a socket
   under that test dir, `metrics_interval = "0s"` and raised connection
   limits, then starts the daemon through `scripts/start_test_daemon.sh`
   (recorded pidfile, MD5 staleness guard, process-group launch, refuses
   production paths/procnames). The plugin directory (`--libexec` and
   `[engines].plugin_dir`) prefers `${ROOT}/libexec` when safe and otherwise
   uses a unique 0700 dir under the safe root from
   `scripts/with_test_tmp.sh --print-root` (the project temp root by default).
3. Opens 0/10/50/100 idle SSIP connections (each sends `HELLO`, reads `200`,
   then stays silent), reads `/proc/<pid>/status` `VmRSS`/`VmHWM` at each
   stage and prints a table.
4. Pass/fail: idle `<= 30 MB` VmRSS, 100 idle connections `<= 45 MB` VmRSS
   (30 MB + 100 × 128 KiB ≈ 42.8 MB rounded), and per-session RSS slope
   `<= 128 KiB/session` between sampled nonzero stages (`--stages`,
   `--idle-budget-mb`, `--conn100-budget-mb`, `--slope-budget-kib` override).
5. Stops only the process group it started, after verifying
   `/proc/<pid>/exe` is the test binary; never kills by name. Raw output and
   conditions are preserved under `build/bench/runs/<UTC ts>-idle-rss/`
   (`idle_rss.txt`, `CONDITIONS.txt`, `voicegod.log`). The per-run test dir
   under the project temp root and any external safe plugin dir are removed
   unless `--keep` / `VOICEGO_RSS_KEEP=1` (which prints both paths).

Exit `0` pass, `1` budget failure, `2` usage/startup error.

### Make bench targets

```bash
make -n bench                          # dry-run the commands
make bench                             # micro + e2e; unique run dir, ~1-3 min
make bench-gate                        # fresh bench + scripts/bench_gate.sh
make bench-compare BENCH_RUN_DIR=build/bench/runs/<UTC ts>
make bench-baseline BENCH_BASELINE_SRC=build/bench/runs/<UTC ts> \
                    BENCH_BASELINE_DST=docs/reports/bench-baselines/<date>
```

- `make bench` runs `bench-micro` (`-p 1`, `-run '^$'`, `-bench=.`,
  `-benchmem -benchtime=200ms -count=5 -timeout=2m` over
  `BENCH_MICRO_PKGS`) then `bench-e2e` (`-p 1`, `-run '^$'`,
  `-bench='BenchmarkSynthFirstChunk|BenchmarkE2EFirstChunkLatency|BenchmarkMTLS_SpeakToBegin'`,
  `-benchmem -benchtime=500ms -count=3 -timeout=4m` over `BENCH_E2E_PKGS`),
  wrapped in `scripts/with_test_tmp.sh` and an outer
  `timeout -k 5s $(BENCH_TIMEOUT)` (default `5m`). Outputs are written to
  `build/bench/runs/<UTC ts>/{micro,e2e}.txt`, optional
  `{micro,e2e}.stderr.txt`, and `CONDITIONS.txt`; the timestamped directory is
  never reused automatically, so failed runs are kept alongside reruns.
  Note: Go's `go test -timeout` stops its alarm before running benchmarks
  (`testing/testing.go` calls `stopAlarm()` before `runBenchmarks`), so the
  outer `timeout` is the real bound for a hanging benchmark. `go test` also
  merges test-binary stderr (go-plugin logs) into stdout, which can interleave
  mTLS benchmark result lines; `bench_gate.sh` reassembles continuation lines.
  The current baseline is provisional (dirty `feat/latency-gates` tree, shared
  powersave host): `BenchmarkE2EFirstChunkLatency` now subscribes to
  notifications after HELLO and sets a read deadline, so it completes and is
  present in `e2e.txt`. The pre-fix capture is preserved under
  `docs/reports/bench-baselines/2026-12-19/pre-fix-20261219T081533Z/`; see
  `docs/reports/bench-baselines/2026-12-19/NOTES.md`. Run `make bench` only
  on a quiet host: concurrent compilation/tests on the shared host can make
  every benchmark 1.5–2x slower and fail the relative gates.
- `bench-gate` depends on `bench` and compares the fresh run against
  `BENCH_BASELINE` (default `docs/reports/bench-baselines/2026-12-19`).
- `bench-baseline` is an explicit, non-automatic promotion of a named run
  directory; it requires orchestrator approval and refuses to overwrite an
  existing baseline directory.
- `BENCH_RUN_DIR`, `BENCH_BASELINE`, `BENCH_MICRO_PKGS`, `BENCH_E2E_PKGS`,
  `BENCH_TIMEOUT`, `BENCHSTAT` are overridable from the Make command line.

## Release build and verification scripts

These scripts are for core release packaging (not the `/live-test` test
daemon); they never touch live paths (`~/.local/bin/voicegod`, `/etc/voicego`,
the running systemd user unit or the audio stack). All temporary output lives
under `build/`. Core releases ship only espeak-ng. Classic espeak 1.1.0,
RHVoice 1.1.0, piper 1.2.0 and piper-streaming 1.1.0 are optional out-of-core
plugins built from pinned external static C ABI wrappers
(`resolve_plugin_inputs.py engine --engine espeak|rhvoice|piper|piper-streaming`
+ `cmd/voicego-engine-<engine>/build_bundle.py`/`build_native.sh`, or
`build_native_bundles_container.sh --engine <engine>`, Make targets
`espeak-bundle`/`rhvoice-bundle`/`piper-bundle`/`piper-streaming-bundle`);
their release path is the signed schema-2 catalog bundles and separate data
assets verified by `build_espeak_voice_assets.py`/
`build_rhvoice_voice_assets.py`/`build_piper_voice_assets.py`/
`build_piper_streaming_voice_assets.py` (piper and piper-streaming model
archives stay hosted on the engine repositories' `voicepacks-v1` releases,
Option B). The pre-1.1.0/pre-1.2.0/pre-1.1.0 helpers
(`build_bundle_legacy.py`, `install-linux.sh`,
`scripts/build_espeak_plugin_bundle.py`, `scripts/build_rhvoice_native.sh`,
`scripts/build_rhvoice_data_assets.py`, `scripts/build_piper_streaming_native.sh`,
`scripts/piper_streaming_models.py`, `contrib/build/smoke/build_piper_streaming_assets.sh`,
Make targets `espeak-plugin-bundle`, `espeak-install-test`,
`rhvoice-install-test`, `piper-install-test`) remain frozen for older
bundled-library versions.

### `install_release.sh`

One-line online installer, published as the release asset `install.sh`
(`curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh`).
POSIX sh (`sh -n`/dash-compatible): detects Linux x86_64/amd64 or
aarch64/arm64 (other architectures/OSes fail clearly), resolves the release
asset directory (`latest/download`, or `download/voicego-v<ver>` for
`--version`/`VOICEGO_VERSION`; leading `v`/`voicego-` accepted), downloads
`SHA256SUMS`, selects the unique default (non-UPX)
`voicego-<ver>-linux-<arch>.tar.gz` entry for the host architecture,
downloads the tarball, verifies its SHA-256, extracts to a temporary
directory (removed on exit), and runs the tarball's `install.sh` forwarding
all remaining arguments (`--system`, `--prefix`, `--uninstall`, ...; exit
status preserved). `VOICEGO_BASE_URL` overrides the releases root URL for
local `file://` or HTTP mirrors. Tests: `scripts/test_install_release.py`.

### `build_release.sh`

Builds one variant of the staged release rootfs, optionally UPX-packs the
executables, and produces the tarball/.deb/checksums. Make wrapper:
`make release` (`RELEASE_VERSION`, `RELEASE_ARCH`, `RELEASE_GOAMD64`,
`RELEASE_UPX` default `0`, `RELEASE_VARIANT` default derived from
`RELEASE_UPX`, `RELEASE_PGO`, `ALLOW_MISSING_ENGINES`). Explicit invalid or
conflicting `RELEASE_VARIANT`/`RELEASE_UPX` values (e.g.
`RELEASE_VARIANT=default RELEASE_UPX=1`) fail at Makefile parse time, even
under `make -n`.

- **Inputs:** `VERSION`/`RELEASE_VERSION` (default
  `git describe --tags --always --dirty` with a leading `voicego-` stripped),
  `ARCH` (`amd64` default, `arm64`; native CGO build only), `GOAMD64` (default
  `v1` for broad compatibility; `v3` optional), `VARIANT` (`default` or
  `upx`; derived from `UPX` when unset and cross-validated — `default`
  requires `UPX=0`, `upx` requires `UPX=1`), `UPX` (`0` default; `1` packs),
  `PGO` (`auto` default, `1`, `0`/`off`, or a profile path via `PGO_PROFILE`),
  `ALLOW_MISSING_ENGINES` (`0` default; `1` is a local dry-run only),
  `SKIP_SOURCE_SNAPSHOT=1` (skip creating the shared source snapshot, e.g. in
  parallel variant builds), `RELEASE_ROOT` (default `build/release`),
  `SKIP_PACKAGING=1`.
- **Stage layout:** `build/release/voicego-<artifact-version>-linux-<arch>/`
  for the default variant or `...-<arch>-upx/` for `VARIANT=upx`, with
  `usr/bin/voicegod` (`-tags alsa_real,jack_real,pipewire_real`; no TTS
  libraries and no hard `libpipewire` DT_NEEDED — `libpipewire-0.3.so.0` is
  dlopened at runtime), `usr/bin/voicego` (pure-Go control/plugin CLI,
  `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w"`), `usr/bin/voicego-plugin`
  (pure-Go developer CLI, `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w"`),
  `usr/libexec/voicego/voicego-engine-espeak-ng` (real tag; the core engine),
  `usr/share/voicego/engines/espeak-ng/plugin.json` (core engine metadata,
  staged from `packaging/metadata/espeak-ng/plugin.json`),
  `usr/share/doc/voicego/`
  (INSTALL/LICENSE/PLUGIN_CONTRACT.md/PLUGIN_DEV.md/PLUGIN_SDK.md/
  ENGINE_CONTRACT.md/SPEC_V2.md + `examples/` source tree including
  `examples/engines.d/espeak.toml`), and
  `usr/share/voicego/build-info.txt` (includes `variant=default|upx`, `upx=0|1`,
  `voicegod_tags`, `voicego_plugin=1`, `engines_built`, `engines_skipped` and
  source-snapshot fields). Packaging then overlays `configs/release/` →
  `etc/voicego/`
  (core engine config `espeak-ng.toml`, `outputs/pipewire.toml`,
  `output_module = "auto"`), `packaging/rootfs/`, licenses/Orca/systemd examples from
  `packaging/build_packages.sh` (when present) or a built-in fallback.
- **Build flags:** `-trimpath -ldflags "-s -w -X
  voicego/internal/server.versionOverride=<VERSION>"`; engines, `voicego`
  CLI and `voicego-plugin` always build with `-pgo=off` (`voicego` and
  `voicego-plugin` use `-s -w` and `CGO_ENABLED=0`). `voicegod` requires the `sinks` and `pipewire`
  prerequisites (`libasound2-dev`, `libjack-jackd2-dev`, `libsamplerate0-dev`,
  `libpipewire-0.3-dev`); a local `ALLOW_MISSING_ENGINES=1` dry-run may omit
  `pipewire_real` when its headers are absent (warned, recorded in
  `voicegod_tags`), while release/CI requires it.
- **PGO paths:** relative `PGO_PROFILE` and `PGO=<profile-path>` values are
  resolved against the caller's working directory before `build_release.sh`
  changes directory for `go build`; `gen_pgo.sh` likewise canonicalizes its
  output path. After packaging, existing `<artifact>.sha256` sidecars are
  refreshed so a same-version rebuild cannot leave stale checksums next to an
  updated `SHA256SUMS`.
- **Source snapshot:** creates the shared
  `voicego-<artifact-version>-src.tar.gz` (also via
  `scripts/build_source_snapshot.sh`) with a `.sha256` sidecar and a
  `SHA256SUMS` entry, so external plugin developers can build against the
  local `voicego` module source. On a clean tree it is deterministic
  `git archive HEAD` (tracked files only); release builds
  (`ALLOW_MISSING_ENGINES=0`) reject a dirty/untracked tree so the snapshot
  matches the staged binaries/docs. A dirty local dry-run
  (`ALLOW_MISSING_ENGINES=1` or `ALLOW_DIRTY_SOURCE=1`) snapshots the working
  tree (tracked + untracked non-ignored files) and records
  `source_snapshot_dirty=1` in `build-info.txt`; `release_check.sh` warns for
  that in dry-run mode and fails it as a release artifact. The snapshot is
  shared by both variants (one copy per release); `SKIP_SOURCE_SNAPSHOT=1`
  avoids a second parallel writer. The snapshot has no vendored Go modules:
  offline builds (`GOPROXY=off`) against it need a warm module cache
  (`go mod download` while online, including `examples/external-engine`). The
  release workflow checksums and extracts/builds it via `release_check.sh`
  rather than recreating it.
- **UPX (off by default):** with `UPX=0` (default, `VARIANT=default`) binaries
  stay unpacked and `voicego` CLI startup stays ~0.013 s CPU instead of
  ~0.57 s. With `UPX=1` (`VARIANT=upx`) every staged executable (`voicegod`,
  `voicego` CLI, `voicego-plugin` and the core engine plugin) is packed with
  `upx --best --lzma` and verified with `upx -t`; UPX 4.2.4 shrinks these Go
  binaries to ~29% of their size. For the UPX variant the script asserts every
  executable passes `upx -t`; the default variant does not invoke `upx`, and
  the strict unpacked assertion (`upx -t` must fail) lives in
  `scripts/release_check.sh` during release verification. The tool parses an
  environment variable literally
  named `UPX` as options, so the script invokes upx with `env -u UPX` while
  keeping `UPX=0/1` as the build flag. UPX removes the outer ELF dynamic
  section/section headers, so external `ldd` reports "not a dynamic
  executable" and `go version -m` reports "not a Go executable" on a packed
  binary. The binaries still execute normally (the runtime `voicegod -version`
  reads embedded `debug.ReadBuildInfo`, go-plugin spawn works). Linkage
  verification on packed artifacts decompresses a scratch copy with `upx -d`
  (see `verify_ldd.sh`).
- **Packaging:** if `packaging/build_packages.sh` exists it is called with
  `--stage --version --arch --variant --out` (plus `--allow-missing-engines`
  only for `ALLOW_MISSING_ENGINES=1` dry-runs) and produces
  `voicego_<deb-version>_<arch>.deb` + `voicego-<version>-linux-<arch>.tar.gz`
  for the default variant, or `voicego-upx_<deb-version>_<arch>.deb` +
  `voicego-<version>-linux-<arch>-upx.tar.gz` for `upx` (via `dpkg-deb
  --root-owner-group --build`), plus sidecars and `SHA256SUMS`. Without that
  script, a built-in fallback overlays configs/rootfs, builds the tarball and
  (if supported) the .deb with variant-aware names, and writes `SHA256SUMS`.
- **Missing engines:** without `ALLOW_MISSING_ENGINES=1`, a missing native
  prerequisite or engine compile failure aborts (exit 3 prerequisite-limited /
  exit 1 compile failure): release/CI requires the core engine espeak-ng.
  With `ALLOW_MISSING_ENGINES=1`, missing engines are warned and
  recorded in `build-info.txt` (`engines_skipped`) for local dry-runs; a
  missing `libpipewire-0.3-dev` may likewise drop `pipewire_real` from
  `voicegod_tags` with a warning.

### `build_source_snapshot.sh`

Creates the shared deterministic source snapshot for a release:
`voicego-<artifact-version>-src.tar.gz` (top-level `voicego-<version>/`) from
`git archive --prefix ... HEAD | gzip -n -9` on a clean tree, plus its
`.sha256` sidecar and an entry merged into a sorted `SHA256SUMS`. Extracted
from `build_release.sh` so the release pipeline's `meta` job builds the
snapshot once and both parallel variant build legs reuse it
(`SKIP_SOURCE_SNAPSHOT=1` in `build_release.sh` avoids duplicate writers).
Dirty local dry-runs (`ALLOW_DIRTY_SOURCE=1`) snapshot tracked + untracked
non-ignored files (recorded as `source_snapshot_dirty=1` in
`build-info.txt`), which `release_check.sh` rejects for release artifacts.
There is one source snapshot per release, shared by default and UPX variants.

Usage: `scripts/build_source_snapshot.sh [--release-root DIR] [--version
VERSION]` (`--version` defaults to `VERSION`/`RELEASE_VERSION` or
`git describe`; a leading `voicego-` is stripped for the top directory and a
leading `v` for the artifact name; `RELEASE_ROOT` defaults to
`build/release`; `-h`/`--help` prints the header). Outputs
`voicego-<artifact-version>-src.tar.gz`,
`voicego-<artifact-version>-src.tar.gz.sha256`, and the updated `SHA256SUMS`
in the output directory. The snapshot contains no vendored Go modules, so
offline builds (`GOPROXY=off`) need a warm module cache.

### `gen_pgo.sh`

Generates a PGO profile for `cmd/voicegod` from the E2E benchmark
(`BenchmarkE2EFirstChunkLatency`) via the hermetic test wrapper, then converts
it with `go tool pprof -proto` (atomic rename). Usage:

```bash
scripts/gen_pgo.sh                      # -> build/pgo/default.pgo
make pgo-profile                        # same via Make
PGO=1 scripts/build_release.sh          # generate + build voicegod with it
```

PGO is **optional**: two generations of the profile differ byte-for-byte
(profiles embed run-specific data), so using PGO makes release binaries
non-reproducible; the existing perf analysis found no Go hotspot it could fix.
PGO is not the only source of variation: binaries can differ with the host
toolchain/module path, and tar/deb archives carry mtimes, so only the SBOM is
deterministic; treat
release binaries/packages as non-byte-reproducible even with `PGO=off`.
Default `PGO=auto` therefore uses `cmd/voicegod/default.pgo` (or
`PGO_PROFILE`) only when one was explicitly added, otherwise passes
`-pgo=off`.

### `release_check.sh`

Unpacks one or more artifacts (default and/or `-upx` `.tar.gz`, default and/or
`voicego-upx` `.deb`, a stage directory, or a `voicego-*-src.tar.gz` source
snapshot passed explicitly) into an isolated prefix under `build/rc/` (short
path for AF_UNIX sockets) and checks, without touching live paths or audio
devices:

- source snapshot verification (required next to `.tar.gz`/`.deb` artifacts;
  `RELEASE_CHECK_SOURCE=0` disables it for ad-hoc binary-only inspection):
  `.sha256`/`SHA256SUMS` verification, safe single-prefix archive paths and
  regular files only, extraction into an isolated temp dir, required source
  files (`go.mod`, `cmd/*`, `packaging/` incl. `arch/PKGBUILD.in`,
  `voicego.install`, `build_arch_pkg.sh`, AUR `PKGBUILD`/`.install` with
  `bash -n` + placeholder/backup-list consistency against
  `configs/release`, plugin docs, `examples/external-engine`,
  `packaging/metadata/espeak-ng/plugin.json`,
  `examples/engines.d/espeak.toml`, the classic espeak config template and
  `scripts/build_espeak_plugin_bundle.py`), validates the wrapper's
  `classic_config_schema()` against the template active keys and the drop-in
  with Python `-I`, and when Go is
  available an offline build (`GOPROXY=off`, warm module cache required) of
  `go build ./...`, `voicegod`, `voicego`, `voicego` `--help`,
  `voicego-plugin`, the external example module
  against the extracted snapshot, and `voicego-plugin check` defaults +
  `hello.toml` on that binary;
- artifact safety/file list (voicegod, `voicego` control/plugin CLI,
  `voicego-plugin` developer CLI, core metadata
  `share/voicego/engines/espeak-ng/plugin.json` matching the snapshot, the
  core engine plugin `espeak-ng`, packaged configs including
  `engines/espeak-ng.toml` and `outputs/pipewire.toml`, systemd
  units, docs/Orca add-on, plugin docs (`PLUGIN_*.md`, `ENGINE_CONTRACT.md`,
  `SPEC_V2.md`) and `examples/` source tree including
  `examples/engines.d/espeak.toml` matching the snapshot, `build-info.txt`);
  tarballs must
  carry executable `install.sh`, `INSTALL.md` and `LICENSE`; `.deb` control
  must have Maintainer/Description/Depends and a conffiles list matching the
  `etc/voicego` payload, with `Package` `voicego` or `voicego-upx` and the
  matching variant relationships (`voicego` conflicts with `voicego-upx`;
  `voicego-upx` `Provides`/`Replaces` `voicego` and conflicts with `voicego`);
  the artifact name, tarball top directory, `build-info.txt` (`variant=` and
  `upx=`) and requested variant must agree; a `source_snapshot_dirty=1`
  build-info fails release checks and warns in dry-run mode;
- `voicego version`, `voicego --help`, `voicego --json version` against the
  version, `voicegod -version` (runtime version + embedded
  `debug.ReadBuildInfo` on a packed binary) against `build-info.txt`, and
  `voicego-plugin --help`;
- when a Go toolchain is available, the packaged `examples/external-engine`
  source must match the source snapshot and is built offline with its
  `replace voicego` pointed at the extracted snapshot (or this checkout for a
  stage dir/`RELEASE_CHECK_SOURCE=0`), and the packaged `voicego-plugin
  check` passes on the resulting binary (defaults and `hello.toml`);
- for tarballs, a per-user `install.sh` smoke test in a scratch prefix
  (path/config/unit rewrites, plugin/docs/examples install, idempotent
  reinstall, installed `-lint`, uninstall keeps config/removes plugin,
  `--purge-config` removes config);
- strict UPX packing in both directions, derived from the artifact's
  `variant` (falling back to `upx=` for older artifacts): `upx -t` must pass
  for voicegod, `voicego`, `voicego-plugin` and every built engine on the UPX
  variant, and must fail ("not packed") on all of them for the default variant;
  a missing `upx` is an error (not a skip) in auto mode, while `UPX_CHECK=0`
  is an explicit local offline escape only and is never used in CI;
- the linkage invariant via `verify_ldd.sh` stage mode, decompressing UPX
  copies and asserting no TTS/audio/pipewire libraries in
  voicego/voicego-plugin and that each core engine links only its own TTS
  library;
- `voicegod -lint` with the packaged config rewritten into the scratch prefix;
- an isolated daemon start with the packaged config switched to the `null`
  sink and a private socket, followed by an SSIP probe (`HELLO`,
  `X-CAPABILITIES` version, `X-ENGINES` default marker, `GET OUTPUT_MODULE`,
  `SPEAK` 230/225/702 via null sink unless `RELEASE_CHECK_SPEAK=0`, `QUIT`),
  then a clean shutdown and a check for lingering extracted-artifact processes;
- SHA-256 verification/generation for `<artifact>.sha256` and `SHA256SUMS`.

Usage: `scripts/release_check.sh [artifact ...]` or `make release-check
RELEASE_ARTIFACT="build/release/...tar.gz build/release/...deb
build/release/...-src.tar.gz"`. Pass both variants explicitly to verify a
complete release in one invocation (reusing the source-snapshot offline-build
cache); with no arguments autodetect chooses the default tarball only and
does not silently pick a variant. Set `ALLOW_MISSING_ENGINES=1` only for local
dry-run artifacts; release/CI keeps `0` so the core engine espeak-ng is
required. The
source snapshot is also found automatically as the version-matched sibling of
a tarball/.deb (the `-upx` suffix comes after `-linux-<arch>`, so version
parsing and source lookup stay unchanged); pass it explicitly to verify it
standalone. Offline
snapshot/example builds need a warm Go module cache (`GOPROXY=off` is
enforced). The daemon is started under `setsid`
(its `launch_pid` is recorded immediately, so cleanup kills and reaps the
process group even if startup hangs before the READY line); it is verified by
`/proc/<pid>/exe` to be the extracted binary, and only its own process group
is terminated; any verified stray `${root}/...` process is terminated before
failure. `KEEP=1` keeps the prefix (and source-snapshot temp tree) on success
and failure; `LD_LIBRARY_PATH`, `LD_PRELOAD` and `LD_AUDIT` are unset for
isolation. All three scripts support
`--help` (header comment printed without leaking code) and reject unknown
options.

### `verify_ldd.sh` release stage and UPX mode

Besides the legacy `VERIFY_BUILD` layout, `VERIFY_STAGE_ROOT=<stage>` checks
`usr/bin/voicegod`, `usr/bin/voicego` and the core engine plugin
`usr/libexec/voicego/voicego-engine-espeak-ng` in a release stage, plus
`usr/bin/voicego-plugin` when present (no TTS/audio/pipewire libraries).
Optional out-of-core classic espeak, RHVoice and piper plugins are not part of
the core stage and are covered by their own bundle tests. In stage mode every `NEEDED`
library must resolve (no `not found`). If a binary is UPX-packed,
`verify_ldd.sh` decompresses a temporary copy with `upx -d` and runs `ldd` on
that copy. `VERIFY_SKIPPED_FILE` lists basenames missing for a
prerequisite-limited local build; those produce `SKIP` and exit 3 only when
all present binaries pass.

### `.github/workflows/release.yml`

Runs only on tags matching `voicego-v*` and manual `workflow_dispatch` (never
on pushes to main). Uses `ubuntu-22.04` (glibc 2.35) for wider binary
compatibility; GitHub runner images are periodically retired, so if
`ubuntu-22.04` goes away, move to an `ubuntu:22.04` container on
`ubuntu-latest` or accept `ubuntu-24.04`/glibc 2.39 and update the package
floor. Installs only the core native build prerequisites: `pkg-config`,
`libespeak-ng-dev`, `libasound2-dev`, `libjack-jackd2-dev`,
`libsamplerate0-dev` and `libpipewire-0.3-dev` (headers only for the dlopened
`pipewire_real` sink; no hard `libpipewire` DT_NEEDED). Optional out-of-core
classic espeak, RHVoice and piper plugins are not built or packaged by this
workflow: classic espeak's signed W6 bundle is built/signed and published
manually with an external key (`docs/INSTALL.md` §5); no signing secret or
bundle job is wired in CI. UPX 4.2.4 is
downloaded from the official release tarball and verified by SHA-256; the
workflow also checks `upx --version` case-insensitively for the exact `4.2.4`
token (`upx 4.2.4` is lowercase on UPX 4.x), invoked with `env -u UPX`. This
pinned binary is installed only for the `upx` build leg and for `verify`
(where `scripts/release_check.sh` runs the strict positive and negative
packing checks). The default build leg neither installs nor invokes UPX; its
packing check is skipped without UPX and the strict unpacked assertion runs
in `verify`. Arch packaging smoke installs the distro `upx` inside the Arch
container (packaging-side only). jammy's distro `upx-ucl` 3.96-3 may work
for ad-hoc packing, but CI does not use it.
The workflow sets `TEST_TMP_ROOT`/`VOICEGO_TEST_TMP_ROOT` to `/tmp/vg` and
`RELEASE_CHECK_ROOT` to `/tmp/vg/rc` for short AF_UNIX socket paths.

Jobs:

- **`meta`** — resolves `version`, `tag`, `artifact_version`, `publish` and
  PGO inputs, builds the one shared deterministic source snapshot
  `voicego-<artifact_version>-src.tar.gz` with
  `scripts/build_source_snapshot.sh`, uploads `voicego-source-<ver>`. No
  variant.
- **`build`** — matrix `arch: [amd64, arm64]` × `variant: [default, upx]`
  (`fail-fast: false`, `needs: meta`; arm64 runs on a native
  ubuntu-22.04-arm runner with the same glibc 2.35 floor). Each leg runs
  `ARCH=<arch> VARIANT=<variant> UPX=0|1 SKIP_SOURCE_SNAPSHOT=1
  scripts/build_release.sh` (`ALLOW_MISSING_ENGINES=0`, clean working tree
  required): builds voicegod with `alsa_real,jack_real,pipewire_real`, the
  pure-Go `voicego` CLI, the core real engine `espeak-ng` with metadata and
  `voicego-plugin`, stages developer docs/examples including
  `examples/engines.d/espeak.toml`, verifies the linkage invariant, packs
  every executable only for `upx`, writes `variant=` into `build-info.txt`,
  and calls `packaging/build_packages.sh --variant`. The leg checks variant
  metadata, tarball top dir, deb `Package`/relationships and exact packing
  state, and uploads `voicego-build-<ver>-<arch>-<variant>` (tarball, deb,
  sidecars).
- **`verify`** — matrix `arch: [amd64, arm64]` in parallel on matching native
  runners (`needs: [meta, build]`): each leg prepares sidecars and
  `SHA256SUMS` and runs one `scripts/release_check.sh` over its arch's default
  and upx tarballs and debs plus the shared source snapshot (extract +
  offline build against the warm Go module cache), covering install smoke, CLI
  metadata, source snapshot offline build, strict UPX positive/negative
  checks, linkage, `-lint`, isolated null-sink daemon/SSIP probe and
  checksums. The shared CycloneDX SBOM is generated once (`sbom`, arch-
  independent).
- **`arch-package`** — matrix `variant: [default, upx]` (`needs: [meta,
  verify]`, runs after `verify`; **x86_64 only**): downloads the verified
  `voicego-verify-<ver>-amd64` artifact, then runs
  `packaging/arch/build_arch_pkg.sh --variant <variant>` in a pinned
  `archlinux:base-devel` container on the amd64 tarball, performs the
  Arch metadata/install/smoke test (null-sink daemon only; no host
  audio/systemd; packing state, linkage, lint), uploads
  `voicego-arch-<ver>-<variant>` (package + `.sha256`). The official
  `archlinux:base-devel` image has no arm64 manifest, so arm64 users install
  the arm64 `.deb`, `.rpm` or tarball; `build_arch_pkg.sh` still accepts
  `--arch aarch64` for local Arch Linux ARM builds.
- **`rpm-package`** — matrix `arch: [amd64, arm64]` × `variant: [default,
  upx]` (`needs: [meta, verify]`, runs after `verify`): downloads the
  matching `voicego-verify-<ver>-<arch>` artifact, then runs
  `packaging/rpm/build_rpm_pkg.sh --variant <variant> --arch <rpmarch>` in a
  pinned multi-arch `fedora:44` container (`rpm-build` installed
  in-container; `upx` for the packing-state check) on that variant's tarball,
  performs the RPM metadata/file-list/config/install/packing/version/linkage/
  `-lint` smoke test (no host audio/systemd), uploads
  `voicego-rpm-<ver>-<arch>-<variant>`
  (`voicego[-upx]-<ver>-1.<x86_64|aarch64>.rpm` + `.sha256`).
- **`publish`** — `needs: [meta, verify, sbom, arch-package, rpm-package]`:
  downloads everything, stages `scripts/install_release.sh` as `install.sh`,
  validates the exact expected asset set (four tarballs, four debs, two Arch
  packages, four RPMs (amd64 + aarch64), one src snapshot, one SBOM, one
  installer, sidecars), recomputes the canonical `SHA256SUMS` and sidecars,
  writes release notes with separate Default and UPX sections plus both
  architectures, the Arch (x86_64) and RPM packages and the one-line
  installer, and creates/updates the GitHub Release with
  `gh release create`/`upload` using `GH_TOKEN: ${{ github.token }}`.
  Combined workflow artifacts keep their old names `voicego-release-<ver>` and
  `voicego-arch-<ver>` as supersets for existing automation. Publication
  waits for both variants, both architectures, Arch and RPM, so a packaging
  failure blocks core publication; this keeps one canonical checksum set.

See `packaging/arch/README.md` and `packaging/rpm/README.md` for package build
details.
`workflow_dispatch` takes optional `version`, `publish` and `pgo` inputs only
(there is no `piper_smoke` input); a push on `voicego-v*` always publishes,
while a manual dispatch publishes only when `publish=true` and `version` is
supplied.

## Local plugin bundle signing and ARM64 cross-builds

- **`plugin_bundle_sign.py`** — local Ed25519 signing helper matching
  `internal/pluginmgr` bundle signatures (`plugin.json.sig` over
  `voicego-plugin-manifest-v1\n` + `plugin.json`). Commands:
  `keygen --key ~/.config/voicego/trust/local-signing.key --pub
  ~/.config/voicego/trust/local-trust.pub --key-id voicego-local-2026`,
  `sign-manifest --manifest plugin.json --key ... --key-id ...` and
  `verify-manifest --manifest ... --sig ... --pub ...`. The private key is
  mode `0600` and stays outside the repository; install signed bundles with
  `voicego plugin install --file <bundle> --trust-key <local-trust.pub>`.
  Unit tests: `python3 -m unittest scripts/test_plugin_bundle_sign.py`.
- **`build_plugin_rust_arm64.sh`** — builds an engine plugin's dependency-free
  Rust staticlib for `aarch64-unknown-linux-gnu` and stages it under
  `<engine>/dist/lib/aarch64-unknown-linux-gnu/`. Requires the project-local
  Rust target (`RUSTUP_HOME=.toolchain/rust/rustup
  CARGO_HOME=.toolchain/rust/cargo rustup target add aarch64-unknown-linux-gnu`)
  and `aarch64-linux-gnu-gcc`; no sudo/network at build time. Invoked by the
  in-tree source-build engine scripts' `build_native.sh --arch arm64`
  (`make <engine>-bundle-arm64`), which stage under `<OUT>/arm64` and emit
  `voicego-engine-<engine>-<version>-linux-arm64.tar.gz`. Run the arm64
  conformance via a `qemu-aarch64 -L /usr/aarch64-linux-gnu` wrapper with
  `voicego-plugin check` when qemu-user is available.


## External engine releases (piper, piper-streaming, espeak, rhvoice, granit, lumen, vesper, zarya, kadet, largo, tremola, newfon)

- **`pin_engine_release.py`** — maintainer-only pinning tool for a
  `kind: "engine"` lock entry. Reads a GitHub release (online) or a directory
  of already downloaded release assets (`--from-dir`, offline dry-run),
  verifies `.sha256`/`.manifest.json` sidecars when present, inspects the
  archive for `include/<engine>_tts.h` and `lib<engine>_tts.a`, checks header/C ABI
  consistency across arches, and emits a validated lock entry plus the
  `plugins/build-revisions.json` pin for the current plugin version.
  `--write-lock` atomically updates both files (refuses to reuse a plugin
  version with a different commit); `--write-revisions` updates only the pin.
- **`engine_staticlib_audit.py`** — audits a normalized engine input directory
  (`include/<engine>_tts.h`, `lib<engine>_tts.a`) for header SHA-256 and C ABI
  major/minor, ELF64 little-endian relocatable members of the requested
  architecture, no `.so`/stray ELF files, and GLIBC symbol versions at or below
  the lock baseline. Used by `resolve_plugin_inputs.py engine`, the container
  `build_bundle.py` and local `build_native.sh` flows; exits 0 pass, 1
  violations, 2 usage/I-O.
- **`resolve_plugin_inputs.py engine --engine piper|piper-streaming|espeak|rhvoice|granit|lumen|vesper|zarya|kadet|largo|tremola|newfon --arch amd64|arm64`** —
  resolves the pinned engine artifact from the lock, verifies cache
  SHA-256/size, safely extracts only the header, staticlib, dictionaries,
  top-level licenses, declared `runtime_libs` under `lib/` and (for Newfon)
  `licenses/*.txt` (ignoring upstream CLI and undeclared shared libraries),
  audits the result
  with `engine_staticlib_audit.py` and writes the normalized input directory
  plus optional metadata JSON.
- **`build_espeak_voice_assets.py build-catalog`** — thin verifier for the
  pinned external classic eSpeak `voicepacks-vN` release (`espeak-data`):
  validates the immutable archive/layout, deterministically repacks it to the
  pinned digest/size and writes the archive, `.sha256` sidecar and
  `espeak-data-manifest.json` (recipe `espeak-voice-pack-release-v1`). The
  legacy `build_espeak_data_asset.py` remains frozen for pre-1.1.0 versions.
- **`build_rhvoice_voice_assets.py build-catalog`** — thin verifier for the
  pinned external RHVoice `voicepacks-vN` release (`rhvoice-lang-ru` + 18
  `rhvoice-voice-*` archives): validates the immutable archives/layouts,
  deterministically repacks them to the pinned digests/sizes and writes the
  archives, `.sha256` sidecars and `rhvoice-data-manifest.json` (recipe
  `rhvoice-voice-pack-release-v1`). The legacy
  `build_rhvoice_data_assets.py` remains frozen for pre-1.1.0 versions.
- **`build_piper_voice_assets.py build-catalog`** — thin verifier for the
  pinned external Piper `voicepacks-vN` release (five model archives
  `<id>-1.1.0.tar.gz`): validates the immutable archive/layout
  (`vits-piper-<id>/`), deterministically repacks each to the pinned
  digest/size and writes `piper-data-manifest.json` (recipe
  `piper-model-release-v1`) with archive URLs pointing at the engine
  repository release (Option B); archives are not copied into the output
  directory. The legacy `piper-models` tts-models recipe remains frozen for
  pre-1.2.0 versions.
- **`build_piper_streaming_voice_assets.py build-catalog`** — thin stdlib
  verifier for the pinned external piper-streaming `voicepacks-vN` release
  (five split streaming model archives `piper-streaming-<voice>-1.0.0.tar.gz`):
  validates the immutable legacy archive layout against the lock digests/sizes,
  rebuilds the exact deterministic tar.gz byte-for-byte, and writes
  `piper-streaming-data-manifest.json` (recipe
  `piper-streaming-voice-pack-release-v1`) with archive URLs on the engine
  repository `voicepacks-v1` release (Option B); no local archives are staged.
  The legacy `piper-streaming-models`/`split-streaming-bundle-v1` pipeline
  (`scripts/piper_streaming_models.py`,
  `contrib/build/smoke/build_piper_streaming_assets.sh`) remains frozen for
  pre-1.1.0 versions.
- **`build_granit_voice_assets.py` / `build_engine_voice_assets.py` / `build_zarya_voice_assets.py` / `build_kadet_voice_assets.py` / `build_largo_voice_assets.py` / `build_tremola_voice_assets.py pack-release|build-catalog`** —
  validates clean-room metadata and archive layout for Granit VGV1, Lumen
  VGTTSIX1, Vesper VSPK1, Zarya pack, Kadet Egor (`meta.tsv`/`pack.json`/`units.pcm`),
  Largo LGP1 and Tremola full (`meta.tsv`/`pack.json`/`manifest.json`/`voice.pcm`)
  voice packs, builds deterministic release assets
  (`pack-release`) or catalog data assets plus `<engine>-voice-data-manifest.json`
  (`build-catalog`) from lock-pinned upstream archives (or `--release-dir`),
  and refuses forbidden vendor terms, redistribution restrictions, tampered
  checksums and mismatched pack ids. Used by the catalog publish `data-assets`
  and `verify-reproduce` stages.
- **`pin_voicepack_release.py --engine lumen|vesper|zarya|kadet|largo|tremola --release-dir DIR --write-lock`** —
  verifies the per-pack manifests/sidecars and writes the `lumen-voice-packs`,
  `vesper-voice-packs`, `zarya-voice-packs`, `kadet-voice-packs`,
  `largo-voice-packs` or `tremola-voice-packs` lock entry
  with every archive URL, SHA-256 and size. When the shared
  `voicepacks-manifest.json` still describes an older asset version, it uses a
  versioned `voicepacks-manifest-<version>.json` or the per-asset
  `<asset_id>-<version>.manifest.json` sidecars without modifying the release.
- **`build_native_bundles_container.sh --engine piper-streaming|granit|lumen|vesper|zarya|kadet|largo|tremola|newfon`** — links the
  normalized staticlib into the Go plugin with `-tags <engine>_real` inside the
  Debian 11 builder container, stages the bundled runtime libraries/dictionaries/configs/docs and licenses,
  emits a schema-2 `plugin.json`, ELF audit/host-requirements sidecars, smoke
  log and deterministic archive. Local equivalents:
  `cmd/voicego-engine-<engine>/build_native.sh` and `make <engine>-*`.
- **`scripts/voice_engine_smoke.sh`, `scripts/kadet_smoke.sh`, `scripts/tremola_smoke.sh`, `scripts/newfon_smoke.sh`** —
  isolated extracted-bundle smoke checks (null sink) for the external engines
  including real voice/data pack validation.
- **`contrib/build/smoke/granit-synthetic-pack/`** — tiny synthetic VGV1 test
  fixture (one sine unit, not speech, not derived from recordings, never a
  catalog asset) used only by local `granit_smoke.sh` runs; the catalog smoke
  container installs the real signed catalog voice assets instead.
