# voicego build/install targets.
#
# Engine plugins are STANDALONE binaries spawned by voicegod over go-plugin. The
# default build links NO TTS library (stub backends) so CI builds + tests without
# native deps; the real backends are gated behind build tags and link the C libs.
#
# HARD INVARIANT: only the engine PLUGIN binaries link a TTS library. voicegod's
# main and the voicego control CLI (CGO-disabled, pure Go) link no TTS, audio
# or PipeWire library (verify with `make verify-ldd`).

GO        ?= go

# Project-local scratch/temp root. Every scratch file created by tests, build
# helpers and scripts defaults under $(CURDIR)/tmp (git-ignored); root /tmp
# and $XDG_RUNTIME_DIR are not used as fallbacks. TEST_TMP_ROOT is the single
# documented override; VOICEGO_TEST_TMP_ROOT is accepted as the internal alias
# for compatibility with existing CI/workflow settings. The path is kept short
# so AF_UNIX test sockets stay under Linux's 107-byte sun_path limit.
TMP_ROOT ?= $(CURDIR)/tmp
ifeq ($(strip $(TEST_TMP_ROOT)),)
TEST_TMP_ROOT := $(shell VOICEGO_TEST_TMP_ROOT="$${VOICEGO_TEST_TMP_ROOT:-$(TMP_ROOT)}" "$(CURDIR)/scripts/with_test_tmp.sh" --print-root)
endif
ifeq ($(strip $(TEST_TMP_ROOT)),)
$(error could not resolve TEST_TMP_ROOT; run scripts/with_test_tmp.sh --print-root for details)
endif
TEST_TMP_ROOT := $(abspath $(TEST_TMP_ROOT))
# Non-wrapped build/vet steps get a project-local TMPDIR too (Go uses TMPDIR
# when GOTMPDIR is unset; GOTMPDIR is deliberately not exported because go test
# propagates it to test binaries and would bypass with_test_tmp's per-run TMPDIR).
# The .go leaf is a dot-directory so Go package patterns (./...) and gofmt never
# scan transient go-build*/cgo temp files. An explicit TMPDIR override is left
# untouched and not created here.
ifeq ($(origin TMPDIR),undefined)
TMPDIR := $(TEST_TMP_ROOT)/.go
$(shell umask 077; mkdir -p -- "$(TMPDIR)" 2>/dev/null || true)
endif
export TEST_TMP_ROOT
export VOICEGO_TEST_TMP_ROOT := $(TEST_TMP_ROOT)
export TMPDIR
# Test runs get a per-run TMPDIR under TEST_TMP_ROOT (scripts/with_test_tmp.sh)
# that is removed on exit. The runtime harnesses build stub plugins with
# os.MkdirTemp("", ...) and never delete them; the wrapper stops ~200 MB/run
# leaks from root /tmp or tmpfs and survives failed tests.
HERMETIC_RUN   = VOICEGO_TEST_TMP_ROOT="$(TEST_TMP_ROOT)" "$(CURDIR)/scripts/with_test_tmp.sh"
PREFIX    ?= /usr
LIBEXEC   ?= $(PREFIX)/libexec/voicego
BINDIR    ?= $(DESTDIR)$(LIBEXEC)
# BIN is where the voicegod daemon binary lands. PREFIX/bin by convention.
# Owner's box installs into $HOME/.local/{bin,libexec/voicego}; invoke as
# `make install PREFIX=$$HOME/.local`.
BIN       ?= $(DESTDIR)$(PREFIX)/bin
# Core engine metadata (not compiled into the CLI) installed for plugin lookup.
SHAREDIR  ?= $(DESTDIR)$(PREFIX)/share/voicego
CLI_VERSION ?= dev
# Build-time project trust key (ed25519 public key, base64/hex/PEM). The source
# default is an empty placeholder so an unconfigured build refuses the default
# catalog with an actionable usage error. Release builds inject the public key
# via -ldflags -X; never commit a private key or a real key here.
PLUGIN_TRUST_KEY_ID  ?= voicego-project-placeholder
PLUGIN_TRUST_KEY_B64 ?=

# Real-backend build tags for the whole-tree real build of the CORE engines.
# espeak_ng_real (libespeak-ng) is the bundled core engine. Classic espeak
# (espeak_real, external static libespeak_tts.a), RHVoice and piper are optional out-of-core plugins
# built through their own bundle targets (espeak-bundle, espeak-plugin-bundle,
# rhvoice-bundle, piper-bundle), not through REAL_TAGS or gate.
REAL_TAGS ?= espeak_ng_real,alsa_real,jack_real,pipewire_real

# voicegod ONLY needs the audio-sink CGO tags (alsa_real, jack_real,
# pipewire_real). It links NO TTS library by design — engines are separate
# plugin processes. Passing TTS tags here is harmless (voicegod imports no
# engine internals) but noisy; keep them out so a wrong target wiring (e.g.
# forgetting jack_real or pipewire_real) fails loudly.
# pipewire_real compiles against libpipewire-0.3 headers (pkg-config
# libpipewire-0.3 / libpipewire-0.3-dev) but dlopens libpipewire-0.3.so.0 at
# runtime: voicegod must acquire NO libpipewire DT_NEEDED (verified by
# verify-ldd); a missing runtime library degrades Probe/Open to ErrUnavailable.
VOICEGOD_TAGS ?= alsa_real,jack_real,pipewire_real

# Scratch dir for verify-ldd's throwaway binaries. Inside the work tree (NOT
# root /tmp) so owner's "no /tmp" rule is preserved and CI artefacts stay local.
VERIFY_BUILD ?= $(CURDIR)/build/verify-ldd
# Scratch dir for plugin-contract (external example binary + voicego-plugin CLI).
# Default (empty) lets scripts/plugin_contract_check.sh use the safe per-run
# TMPDIR supplied by with_test_tmp.sh (under the project temp root).
PLUGIN_CONTRACT_OUT ?=

# Optional native Newfon (external engine release) plugin targets (NOT part of
# `make build`, `make test` or `make gate`; require Linux, cgo, the project Go
# toolchain and a normalized staticlib input directory produced by
# scripts/resolve_plugin_inputs.py engine --engine newfon). The RuLex data
# asset remains the separate newfon-rulex-data catalog data asset.
NEWFON_ENGINE_DIR      ?= $(CURDIR)/build/native-inputs/newfon-amd64
NEWFON_OUT             ?= $(CURDIR)/build/newfon-plugin
NEWFON_TEST_RULEX_DB   ?=
NEWFON_STATICLIB        = $(if $(wildcard $(NEWFON_ENGINE_DIR)/libnewfon_tts.a),$(NEWFON_ENGINE_DIR)/libnewfon_tts.a,$(NEWFON_ENGINE_DIR)/lib/libnewfon_tts.a)

# Optional native granit (external engine release) plugin targets (NOT part of
# `make build`, `make test` or `make gate`; require Linux, cgo, the project Go
# toolchain and a normalized staticlib input directory produced by
# scripts/resolve_plugin_inputs.py engine --engine granit). Voice packs remain
# user-installed local data and are never bundled.
GRANIT_ENGINE_DIR      ?= $(CURDIR)/build/native-inputs/granit-amd64
GRANIT_OUT             ?= $(CURDIR)/build/granit-plugin
GRANIT_TEST_VOICES_DIR ?=
GRANIT_TEST_DICT_DIR   ?=
GRANIT_STATICLIB        = $(if $(wildcard $(GRANIT_ENGINE_DIR)/libgranit_tts.a),$(GRANIT_ENGINE_DIR)/libgranit_tts.a,$(GRANIT_ENGINE_DIR)/lib/libgranit_tts.a)

# Optional native lumen/vesper (external engine release) plugin targets (NOT
# part of `make build`, `make test` or `make gate`; require Linux, cgo, the
# project Go toolchain and a normalized staticlib input directory produced by
# scripts/resolve_plugin_inputs.py engine --engine lumen|vesper). Voice packs
# are catalog data assets and are never bundled.
LUMEN_ENGINE_DIR       ?= $(CURDIR)/build/native-inputs/lumen-amd64
LUMEN_OUT              ?= $(CURDIR)/build/lumen-plugin
LUMEN_TEST_VOICES_DIR  ?=
LUMEN_STATICLIB         = $(if $(wildcard $(LUMEN_ENGINE_DIR)/liblumen_tts.a),$(LUMEN_ENGINE_DIR)/liblumen_tts.a,$(LUMEN_ENGINE_DIR)/lib/liblumen_tts.a)
VESPER_ENGINE_DIR      ?= $(CURDIR)/build/native-inputs/vesper-amd64
VESPER_OUT             ?= $(CURDIR)/build/vesper-plugin
VESPER_TEST_VOICES_DIR ?=
VESPER_STATICLIB        = $(if $(wildcard $(VESPER_ENGINE_DIR)/libvesper_tts.a),$(VESPER_ENGINE_DIR)/libvesper_tts.a,$(VESPER_ENGINE_DIR)/lib/libvesper_tts.a)
ZARYA_ENGINE_DIR       ?= $(CURDIR)/build/native-inputs/zarya-amd64
ZARYA_OUT              ?= $(CURDIR)/build/zarya-plugin
ZARYA_TEST_VOICES_DIR  ?=
ZARYA_TEST_DICT_DIR    ?=
ZARYA_STATICLIB         = $(if $(wildcard $(ZARYA_ENGINE_DIR)/libzarya_tts.a),$(ZARYA_ENGINE_DIR)/libzarya_tts.a,$(ZARYA_ENGINE_DIR)/lib/libzarya_tts.a)
LARGO_ENGINE_DIR       ?= $(CURDIR)/build/native-inputs/largo-amd64
LARGO_OUT              ?= $(CURDIR)/build/largo-plugin
LARGO_TEST_VOICES_DIR  ?=
LARGO_TEST_DICT_DIR    ?=
LARGO_STATICLIB         = $(if $(wildcard $(LARGO_ENGINE_DIR)/liblargo_tts.a),$(LARGO_ENGINE_DIR)/liblargo_tts.a,$(LARGO_ENGINE_DIR)/lib/liblargo_tts.a)
KADET_ENGINE_DIR       ?= $(CURDIR)/build/native-inputs/kadet-amd64
KADET_OUT              ?= $(CURDIR)/build/kadet-plugin
KADET_TEST_VOICES_DIR  ?=
KADET_TEST_DICT_DIR    ?=
KADET_STATICLIB         = $(if $(wildcard $(KADET_ENGINE_DIR)/libkadet_tts.a),$(KADET_ENGINE_DIR)/libkadet_tts.a,$(KADET_ENGINE_DIR)/lib/libkadet_tts.a)
TREMOLA_ENGINE_DIR     ?= $(CURDIR)/build/native-inputs/tremola-amd64
TREMOLA_OUT            ?= $(CURDIR)/build/tremola-plugin
TREMOLA_TEST_VOICES_DIR ?=
TREMOLA_TEST_DICT_DIR  ?=
TREMOLA_STATICLIB       = $(if $(wildcard $(TREMOLA_ENGINE_DIR)/libtremola_tts.a),$(TREMOLA_ENGINE_DIR)/libtremola_tts.a,$(TREMOLA_ENGINE_DIR)/lib/libtremola_tts.a)

# Optional out-of-core classic espeak, RHVoice and piper per-user plugin
# bundles (NOT part of `make build`, `make test` or `make gate`; require their
# native prerequisites and Linux). cmd/voicego-engine-<name>/ owns the bundle
# layout, manifest and installer; these variables only select local
# paths/flags. ESPEAK_OUT, RHVOICE_OUT and PIPER_OUT must be absent or empty
# when the builder starts unless --force is passed through the *_FLAGS var.
ESPEAK_OUT       ?= $(CURDIR)/build/espeak-bundle
ESPEAK_FLAGS     ?=
# v2.7 signed W6 plugin bundle (espeak-plugin-bundle). The output dir holds
# espeak-<version>-linux-<arch>.tar.gz + .sha256. Signing is required for
# release bundles: set ESPEAK_SIGNING_KEY to an external PKCS#8 PEM Ed25519
# private key (never in the repo) and ESPEAK_KEY_ID to its trust-ring id. For a
# local unsigned test bundle only, pass ESPEAK_W6_FLAGS=--allow-unsigned.
# ESPEAK_CATALOG_OUT writes a signed plugin-catalog fragment (+ .sig) beside
# the bundle; ESPEAK_URL_BASE sets the catalog asset URL base.
ESPEAK_PLUGIN_OUT  ?= $(CURDIR)/build/espeak-plugin-bundles
ESPEAK_SIGNING_KEY ?=
ESPEAK_KEY_ID      ?=
ESPEAK_CATALOG_OUT ?=
ESPEAK_DATA_MANIFEST ?=
ESPEAK_URL_BASE    ?= https://github.com/Ravino/voicego/releases/download/plugin-catalog
ESPEAK_W6_FLAGS    ?=
RHVOICE_OUT      ?= $(CURDIR)/build/rhvoice-bundle
RHVOICE_FLAGS    ?=
PIPER_OUT        ?= $(CURDIR)/build/piper-bundle
PIPER_FLAGS      ?=

# piper-streaming local test inputs (optional out-of-core targets, NOT in gate).
# Missing inputs make the scripts print a clear SKIP; set
# PIPER_STREAMING_REAL_STRICT=1 to turn a skip into exit 3.
PIPER_STREAMING_ENGINE_DIR         ?= $(CURDIR)/build/native-inputs/piper-streaming-amd64
PIPER_STREAMING_INPUTS             ?= $(PIPER_STREAMING_ENGINE_DIR)
PIPER_STREAMING_OUT                ?= $(CURDIR)/build/piper-streaming-bundle
PIPER_STREAMING_FLAGS              ?=
PIPER_STREAMING_VERSION            ?=
PIPER_STREAMING_SMOKE_DATA         ?=
PIPER_STREAMING_BUNDLE             ?= $(PIPER_STREAMING_OUT)
PIPER_STREAMING_TEST_TMP           ?= $(TEST_TMP_ROOT)/piper-streaming-test
PIPER_STREAMING_REAL_BUNDLE        ?=
PIPER_STREAMING_REAL_MODEL_ARCHIVE ?=
PIPER_STREAMING_REAL_STRICT        ?= 0

# Native bundle release flow (v2.8): bundle targets build inside the
# digest-pinned Debian 11 builder image and run the ELF audit via
# scripts/build_native_bundles_container.sh. The container build uses
# --network none, a scratch dir under build/native/ and only the staged input
# directory. Set NATIVE_BUNDLE_MODE=local to keep the direct host builders
# for development (host glibc/native libs; NOT the release baseline).
# Per-engine *_INPUTS must point at the staged inputs:
#   RHVOICE_INPUTS  directory containing RHVoice/ (staged source + submodules)
#   ESPEAK_INPUTS   directory containing classic espeak src/Makefile
#   PIPER_INPUTS    normalized external piper engine release directory
#                   (include/piper_tts.h + libpiper_tts.a + lib/ runtime libs)
#   NEWFON_INPUTS   Newfon/Rulex checkout (defaults to NEWFON_SRC if set)
#   PIPER_STREAMING_INPUTS normalized external piper-streaming engine input
# Optional *_SMOKE_DATA directories enable the unpacked-bundle handshake
# smoke inside the container (espeak: parent of espeak-data; rhvoice: data
# root; piper/piper-streaming: models root). NATIVE_BUNDLE_FORCE=1 replaces
# existing outputs.
NATIVE_BUNDLE_MODE       ?= container
NATIVE_BUNDLE_RUNNER     ?= $(CURDIR)/scripts/build_native_bundles_container.sh
NATIVE_BUNDLE_ARCH       ?= amd64
NATIVE_BUNDLE_DISTRO     ?= debian11
# Must match contrib/build/builder-images.lock (the runner validates it).
NATIVE_BUNDLE_GO_VERSION ?= 1.26.12
NATIVE_BUNDLE_REVISION   ?=
NATIVE_BUNDLE_EPOCH      ?= 0
NATIVE_BUNDLE_JOBS       ?= $(shell nproc 2>/dev/null || echo 4)
NATIVE_BUNDLE_FORCE      ?= 0
RHVOICE_INPUTS     ?=
RHVOICE_SMOKE_DATA ?=
RHVOICE_VERSION    ?=
ESPEAK_INPUTS      ?=
ESPEAK_SMOKE_DATA  ?=
ESPEAK_VERSION     ?=
PIPER_INPUTS       ?=
PIPER_SMOKE_DATA   ?=
PIPER_VERSION      ?=
NEWFON_INPUTS      ?= $(NEWFON_SRC)

FUZZTIME      ?= 5s
BENCH_PKGS    ?= ./...
# Benchmark runs (serialized, timed, stub backends only; no daemon/audio).
# Each `make bench` writes a unique timestamped run dir so a failing run is
# preserved next to reruns and can never overwrite the committed baseline.
BENCH_RUN_ID   := $(shell date -u +%Y%m%dT%H%M%SZ)
BENCH_RUN_DIR  ?= $(CURDIR)/build/bench/runs/$(BENCH_RUN_ID)
BENCH_BASELINE ?= $(CURDIR)/docs/reports/bench-baselines/2026-12-19
BENCH_MICRO_PKGS ?= ./internal/metrics ./internal/dispatch ./internal/ssip \
  ./internal/server ./cmd/voicego-engine-espeak-ng ./cmd/voicego-engine-piper \
  ./plugins/speech/espeak ./plugins/output/alsa ./plugins/output/jack2
BENCH_E2E_PKGS ?= ./internal/plugin ./cmd/voicegod
BENCH_TIMEOUT  ?= 5m
BENCH_MICRO_FLAGS ?= -p 1 -run '^$$' -bench=. -benchmem -benchtime=200ms -count=5 -timeout=2m
BENCH_E2E_FLAGS   ?= -p 1 -run '^$$' -bench='BenchmarkSynthFirstChunk|BenchmarkE2EFirstChunkLatency|BenchmarkMTLS_SpeakToBegin' -benchmem -benchtime=500ms -count=3 -timeout=4m
# benchstat is optional (see scripts/bench_gate.sh); install into the local
# toolchain GOPATH bin when available, otherwise the gate uses its median
# fallback and reports that p-values were skipped.
BENCHSTAT ?= $(CURDIR)/.toolchain/gopath/bin/benchstat
# Explicit baseline-update source/destination (never automatic; set by the
# operator after orchestrator approval). Dest refuses to overwrite an
# existing baseline directory.
BENCH_BASELINE_SRC ?=
BENCH_BASELINE_DATE ?= $(shell date -u +%Y-%m-%d)
BENCH_BASELINE_DST ?= $(CURDIR)/docs/reports/bench-baselines/$(BENCH_BASELINE_DATE)
# C callback/ringbuffer tests (scripts/run_ctest.sh): when a required native
# header/lib is missing the suite is SKIPPED with an explicit message. Set
# CTEST_STRICT=1 on a CI/release host to turn that skip into a failure.
CTEST_STRICT  ?= 0
# Real-tag sink unit tests (plugins/output/{alsa,jack2}, scripts/
# run_real_headless_tests.sh): same skip semantics; strict turns a skip into
# exit 3.
REAL_HEADLESS_STRICT ?= 0
# Supply-chain targets: pinned govulncheck module version (scripts/
# check_vuln.sh) and deterministic SBOM output path (scripts/gen_sbom.sh).
GOVULNCHECK_VERSION ?= v1.11.0
VULN_ARGS          ?= ./...
SBOM_OUT           ?= $(CURDIR)/build/sbom/voicego.cdx.json

# Release packaging (scripts/build_release.sh, scripts/release_check.sh,
# scripts/gen_pgo.sh). Defaults: VERSION from `git describe --tags --always
# --dirty`; ARCH=amd64; GOAMD64=v1 for broad Linux compatibility; variant
# default (binaries NOT UPX-packed, RELEASE_UPX=0). Select the UPX-packed
# variant with RELEASE_UPX=1 or RELEASE_VARIANT=upx (marked -upx/voicego-upx).
# The core real engine (espeak-ng) is required unless
# ALLOW_MISSING_ENGINES=1 (local dry-run only); optional out-of-core plugins
# (classic espeak, RHVoice, piper) are not part of the core release. See
# scripts/README.md.
RELEASE_VERSION    ?=
RELEASE_ARCH       ?= amd64
RELEASE_GOAMD64    ?= v1
RELEASE_UPX        ?= 0
RELEASE_VARIANT    ?= $(if $(filter 1,$(RELEASE_UPX)),upx,default)
RELEASE_PGO        ?= auto
ALLOW_MISSING_ENGINES ?= 0
RELEASE_ARTIFACT   ?=
PGO_OUT            ?= $(CURDIR)/build/pgo/default.pgo

# Reject conflicting/unknown variant settings instead of silently normalizing
# them; VARIANT and UPX must agree (default/0 or upx/1).
RELEASE_UPX_EXPLICIT := $(if $(filter command line environment override,$(origin RELEASE_UPX)),1,0)
RELEASE_VARIANT_EXPLICIT := $(if $(filter command line environment override,$(origin RELEASE_VARIANT)),1,0)
ifeq ($(strip $(RELEASE_UPX)),)
$(error RELEASE_UPX must be 0 or 1 (got '$(RELEASE_UPX)'))
endif
ifneq ($(filter 0 1,$(RELEASE_UPX)),$(RELEASE_UPX))
$(error RELEASE_UPX must be 0 or 1 (got '$(RELEASE_UPX)'))
endif
ifeq ($(strip $(RELEASE_VARIANT)),)
$(error RELEASE_VARIANT must be default or upx (got '$(RELEASE_VARIANT)'))
endif
ifneq ($(filter default upx,$(RELEASE_VARIANT)),$(RELEASE_VARIANT))
$(error RELEASE_VARIANT must be default or upx (got '$(RELEASE_VARIANT)'))
endif
ifeq ($(RELEASE_UPX_EXPLICIT)$(RELEASE_VARIANT_EXPLICIT),11)
ifneq ($(if $(filter upx,$(RELEASE_VARIANT)),1,0),$(RELEASE_UPX))
$(error RELEASE_VARIANT=$(RELEASE_VARIANT) conflicts with RELEASE_UPX=$(RELEASE_UPX); VARIANT and UPX must agree (default/0 or upx/1))
endif
endif

.PHONY: all build test race ctest real-headless-tests clean-tmp-regression \
        plugin-contract client-conformance fuzz-smoke bench bench-micro bench-e2e \
        bench-gate bench-compare bench-baseline vet lint fmt-check \
        vuln sbom pgo pgo-profile release release-check gate \
        systemd-units pipewire-tests \
        real-prereqs real-prereq-tests \
        engine-espeak-ng engine-espeak-ng-real install-engine-espeak-ng \
        voicegod-real install-voicegod voicego-cli install-voicego-cli \
        install-core-metadata install \
        verify-ldd clean-test-tmp clean \
        newfon-engine-input newfon-bundle newfon-bundle-arm64 newfon-test newfon-smoke \
        granit-engine-input granit-bundle granit-bundle-arm64 granit-test granit-smoke \
        lumen-engine-input lumen-bundle lumen-bundle-arm64 lumen-test lumen-smoke \
        vesper-engine-input vesper-bundle vesper-bundle-arm64 vesper-test vesper-smoke \
        zarya-engine-input zarya-bundle zarya-bundle-arm64 zarya-test zarya-smoke \
        kadet-engine-input kadet-bundle kadet-bundle-arm64 kadet-test kadet-smoke \
        largo-engine-input largo-bundle largo-bundle-arm64 largo-test largo-smoke \
        tremola-engine-input tremola-bundle tremola-bundle-arm64 tremola-test tremola-smoke \
        espeak-bundle espeak-plugin-bundle espeak-install-test \
        rhvoice-bundle rhvoice-install-test \
        piper-bundle piper-install-test plugin-coexistence-test \
        piper-streaming-bundle piper-streaming-contract-test piper-streaming-real-test

# Shared validation for the native bundle targets (container and local modes).
define require_native_mode
	@case "$(NATIVE_BUNDLE_MODE)" in \
		container|local) ;; \
		*) echo "FATAL: NATIVE_BUNDLE_MODE must be container or local: $(NATIVE_BUNDLE_MODE)" >&2; exit 2 ;; \
	esac
endef
define require_container_input
@if [ "$(NATIVE_BUNDLE_MODE)" = "container" ]; then \
	if [ -z "$(strip $(1))" ]; then \
		echo "FATAL: $(2) is required for NATIVE_BUNDLE_MODE=container (set $(2)=DIR)" >&2; \
		exit 2; \
	fi; \
	if [ ! -d "$(1)" ]; then \
		echo "FATAL: $(2) is not a directory: $(1)" >&2; \
		exit 2; \
	fi; \
fi
endef

all: build

## build: default (stub) build of the whole tree.
build:
	$(GO) build ./...

## test / race / vet: standard gates. Tests run with -shuffle=on so
## order-dependent tests surface; race covers every pure-Go package (the
## default stub build); scratch TMPDIR is isolated and cleaned per run.
## Host-dependent real-tag compile/run checks are opt-in and excluded from
## these lanes (see real-prereq-tests).
test:
	$(HERMETIC_RUN) $(GO) test -shuffle=on ./...

race:
	$(HERMETIC_RUN) $(GO) test -race -shuffle=on ./...

## real-prereqs: report host prerequisites for the core release real-tag
## builds (native dev headers/libraries for the sinks, PipeWire headers and
## the espeak-ng engine). Optional out-of-core classic espeak/RHVoice/piper
## probes run only when named explicitly via scripts/check_native_prereqs.sh.
## Exit 0 when all requested prerequisites are present, 3 when any is missing
## (prerequisite-limited host, not a build/linkage failure), 2 on usage/tool
## error. See scripts/check_native_prereqs.sh.
real-prereqs:
	@GO="$(GO)" "$(CURDIR)/scripts/check_native_prereqs.sh"

## real-prereq-tests: opt-in host-prerequisite compile/run checks for the
## optional out-of-core classic espeak, rhvoice and piper backends
## (ESPEAK_ENGINE_DIR / RHVOICE_ENGINE_DIR / PIPER_ENGINE_DIR normalized
## engine inputs; cmd/voicego-engine-{espeak,rhvoice,piper,piper-streaming}/native_prereq_test.go,
## gated behind the voicego_real_prereq build tag; the core espeak-ng backend
## is covered by ctest and the real-backend stage). Never part of default
## `make test`/`make race` or `make gate`; each test skips clearly when
## cgo/cc, normalized engine input/runtime libraries, voice data or a piper
## model is absent.
real-prereq-tests:
	$(HERMETIC_RUN) $(GO) test -count=1 -v -tags voicego_real_prereq -run '^TestRealPrereq_' \
		./cmd/voicego-engine-espeak ./cmd/voicego-engine-rhvoice ./cmd/voicego-engine-piper \
		./cmd/voicego-engine-piper-streaming

## ctest: run the C callback/ringbuffer tests in the core engine
## cmd/voicego-engine-espeak-ng (`espeak_ng_real,voicego_ctest`) and the
## sink C tests. Each suite requires its engine/sink dev header+lib; when
## absent it is SKIPPED with a clear prerequisite message (never silently).
## CTEST_STRICT=1 makes a skipped prerequisite suite fail (exit 3).
ctest:
	@CTEST_STRICT="$(CTEST_STRICT)" GO="$(GO)" $(HERMETIC_RUN) "$(CURDIR)/scripts/run_ctest.sh"

## real-headless-tests: compile + run the real-tag sink unit tests
## (`-tags alsa_real ./plugins/output/alsa`, `-tags jack_real
## ./plugins/output/jack2` and `-tags pipewire_real ./plugins/output/pipewire`)
## hermetically: ALSA software `null` PCM, injected fake JACK/PipeWire handles
## and the dlopen-missing-library path only; live-device/dummy-server/PipeWire
## opt-ins are unset by the script. Each suite skips with a clear message when
## its own native prerequisite is absent.
real-headless-tests:
	@REAL_HEADLESS_STRICT="$(REAL_HEADLESS_STRICT)" GO="$(GO)" $(HERMETIC_RUN) "$(CURDIR)/scripts/run_real_headless_tests.sh"

## pipewire-tests: focused PipeWire sink tests (stub build always; real-tag
## headless build when libpipewire-0.3 headers are present). Never connects to
## a live PipeWire daemon: live tests stay skipped unless the /live-test-only
## VOICEGO_PIPEWIRE_REAL_LIVE opt-in is set (unset here).
pipewire-tests:
	$(HERMETIC_RUN) $(GO) test -count=1 ./plugins/output/pipewire
	@if "$(CURDIR)/scripts/check_native_prereqs.sh" pipewire >/dev/null 2>&1; then \
		env -u VOICEGO_PIPEWIRE_REAL_LIVE -u VOICEGO_PIPEWIRE_LIBRARY \
			$(HERMETIC_RUN) $(GO) test -count=1 -tags pipewire_real ./plugins/output/pipewire; \
	else \
		echo "SKIP: pipewire_real tests (libpipewire-0.3 headers missing; run make real-prereqs)"; \
	fi

## clean-tmp-regression: self-contained regression for scripts/clean_test_tmp.sh
## (age guard, shape filter, explicit legacy roots) using a scratch dir under
## the project temp root; never touches root /tmp by default.
clean-tmp-regression:
	@TEST_TMP_ROOT="$(TEST_TMP_ROOT)" bash "$(CURDIR)/scripts/test_clean_tmp_regression.sh"

## client-conformance: real Python speechd / libspeechd (spd-say + C probe)
## matrix against the isolated stub harness (null sink, temp socket). Each test
## skips cleanly when its client is absent, so `make test` / `gate` stay
## portable; this target is the explicit focused run for conformance work.
client-conformance:
	$(HERMETIC_RUN) $(GO) test -count=1 -v -run '^(TestSpeechdPython_Conformance|TestLibSpeechd_)' ./cmd/voicegod

## fuzz-smoke: short bounded fuzz runs for the SSIP parser, binary framing,
## framed-writer symmetry and dispatch sentence segmentation. Not part of
## `gate` (a fuzz run is timed, not deterministic); run explicitly or in CI on
## a schedule. FUZZTIME=5s per target by default.
fuzz-smoke:
	@set -e; \
	for pair in FuzzReaderTextDecode:./internal/ssip FuzzSplitCommand:./internal/ssip \
	            FuzzFramedReaderDecode:./internal/ssip FuzzFramedWriterSymmetry:./internal/ssip \
	            FuzzSplitSentences:./internal/dispatch; do \
		f=$${pair%%:*}; pkg=$${pair##*:}; \
		echo "== fuzz $$f ($(FUZZTIME)) in $$pkg =="; \
		$(HERMETIC_RUN) $(GO) test -run=^$$ -fuzz=^$$f$$ -fuzztime=$(FUZZTIME) $$pkg; \
	done

## bench: serialized, timed stub-build benchmarks (micro + E2E suites).
## Writes raw `go test -bench` output and a CONDITIONS.txt into a unique
## timestamped BENCH_RUN_DIR (default build/bench/runs/<UTC ts>/); never writes
## the committed baseline. No daemon, audio device or production path is
## touched: stub backends, in-process servers, temp sockets and the null sink.
## Use `make bench-gate` to compare against BENCH_BASELINE, or `make
## bench-compare BENCH_RUN_DIR=...` to compare an existing run.
bench: bench-micro bench-e2e

bench-micro:
	@mkdir -p "$(BENCH_RUN_DIR)"
	@if [ ! -s "$(BENCH_RUN_DIR)/CONDITIONS.txt" ]; then \
		GO="$(GO)" "$(CURDIR)/scripts/bench_conditions.sh" \
			"$(GO) test $(BENCH_MICRO_FLAGS) $(BENCH_MICRO_PKGS)" \
			"$(GO) test $(BENCH_E2E_FLAGS) $(BENCH_E2E_PKGS)" \
			> "$(BENCH_RUN_DIR)/CONDITIONS.txt"; \
	fi
	@out="$(BENCH_RUN_DIR)/micro.txt"; err="$(BENCH_RUN_DIR)/micro.stderr.txt"; \
	$(HERMETIC_RUN) timeout -k 5s $(BENCH_TIMEOUT) $(GO) test $(BENCH_MICRO_FLAGS) $(BENCH_MICRO_PKGS) > "$$out" 2> "$$err"; \
	rc=$$?; cat "$$out"; if [ -s "$$err" ]; then cat "$$err" >&2; fi; exit $$rc

bench-e2e:
	@mkdir -p "$(BENCH_RUN_DIR)"
	@if [ ! -s "$(BENCH_RUN_DIR)/CONDITIONS.txt" ]; then \
		GO="$(GO)" "$(CURDIR)/scripts/bench_conditions.sh" \
			"$(GO) test $(BENCH_MICRO_FLAGS) $(BENCH_MICRO_PKGS)" \
			"$(GO) test $(BENCH_E2E_FLAGS) $(BENCH_E2E_PKGS)" \
			> "$(BENCH_RUN_DIR)/CONDITIONS.txt"; \
	fi
	@out="$(BENCH_RUN_DIR)/e2e.txt"; err="$(BENCH_RUN_DIR)/e2e.stderr.txt"; \
	$(HERMETIC_RUN) timeout -k 5s $(BENCH_TIMEOUT) $(GO) test $(BENCH_E2E_FLAGS) $(BENCH_E2E_PKGS) > "$$out" 2> "$$err"; \
	rc=$$?; cat "$$out"; if [ -s "$$err" ]; then cat "$$err" >&2; fi; exit $$rc

## bench-gate: run a fresh `make bench` and compare it against BENCH_BASELINE
## using scripts/bench_gate.sh (thresholds + alloc freeze + optional benchstat).
bench-gate: bench
	@BENCHSTAT="$(BENCHSTAT)" "$(CURDIR)/scripts/bench_gate.sh" "$(BENCH_BASELINE)" "$(BENCH_RUN_DIR)"

## bench-compare: compare an existing run dir against BENCH_BASELINE without
## rerunning benchmarks (`make bench-compare BENCH_RUN_DIR=build/bench/runs/...`).
bench-compare:
	@if [ ! -d "$(BENCH_RUN_DIR)" ]; then \
		echo "FATAL: BENCH_RUN_DIR does not exist: $(BENCH_RUN_DIR) (run 'make bench' first or pass BENCH_RUN_DIR=...)" >&2; \
		exit 2; \
	fi
	@BENCHSTAT="$(BENCHSTAT)" "$(CURDIR)/scripts/bench_gate.sh" "$(BENCH_BASELINE)" "$(BENCH_RUN_DIR)"

## bench-baseline: explicitly promote a completed run dir to a new dated
## baseline (requires orchestrator approval; never automatic). Refuses to
## overwrite an existing baseline directory so a failing/old baseline is kept.
bench-baseline:
	@if [ -z "$(BENCH_BASELINE_SRC)" ]; then \
		echo "usage: make bench-baseline BENCH_BASELINE_SRC=build/bench/runs/<ts> [BENCH_BASELINE_DST=docs/reports/bench-baselines/<date>]" >&2; \
		echo "       (promoting a baseline requires orchestrator approval; never overwrite an existing one)" >&2; \
		exit 2; \
	fi
	@for f in micro.txt e2e.txt CONDITIONS.txt; do \
		if [ ! -r "$(BENCH_BASELINE_SRC)/$$f" ]; then \
			echo "FATAL: $(BENCH_BASELINE_SRC)/$$f missing; run 'make bench' to completion first" >&2; exit 2; \
		fi; \
	done
	@if [ -e "$(BENCH_BASELINE_DST)" ]; then \
		echo "FATAL: $(BENCH_BASELINE_DST) already exists; refusing to overwrite a stored baseline (choose a new date/host-labelled BENCH_BASELINE_DST)" >&2; \
		exit 1; \
	fi
	@mkdir -p "$(BENCH_BASELINE_DST)"
	@cp "$(BENCH_BASELINE_SRC)/micro.txt" "$(BENCH_BASELINE_SRC)/e2e.txt" "$(BENCH_BASELINE_DST)/"
	@cp "$(BENCH_BASELINE_SRC)/CONDITIONS.txt" "$(BENCH_BASELINE_DST)/CONDITIONS.md"
	@echo "promoted baseline: $(BENCH_BASELINE_SRC) -> $(BENCH_BASELINE_DST) (micro.txt, e2e.txt, CONDITIONS.md)"

vet:
	$(GO) vet ./...

## lint: golangci-lint is not on PATH on this host; use the full path.
lint:
	$$HOME/go/bin/golangci-lint run ./...

fmt-check:
	@out=$$(find . \( -path ./.git -o -path ./.toolchain -o -path ./.claude -o -path ./build -o -path ./tmp \) -prune -o -name '*.go' -print | xargs gofmt -l); if [ -n "$$out" ]; then echo "gofmt needs:"; echo "$$out"; exit 1; fi

## vuln: run pinned govulncheck (golang.org/x/vuln v$(GOVULNCHECK_VERSION)
## via scripts/check_vuln.sh) against the default build. The tool is built
## into build/tools/ (no go.mod/go.sum change, no global install). Exit codes
## are govulncheck's own (v1.11.0): 0 = no findings, 3 = vulnerabilities
## found, 2 = govulncheck usage error or script setup/install failure
## (missing go, non-executable GOVULNCHECK, failed go install), 1 = other
## govulncheck/package scan error. Pass VULN_ARGS='-show verbose ./...' or
## VULN_ARGS='-json ./...' as needed.
vuln:
	GO="$(GO)" GOVULNCHECK_VERSION="$(GOVULNCHECK_VERSION)" \
	    "$(CURDIR)/scripts/check_vuln.sh" $(VULN_ARGS)

## sbom: write a deterministic CycloneDX 1.5 SBOM (scripts/gen_sbom.sh;
## only the Go toolchain is required) to SBOM_OUT. No timestamps/host paths;
## repeat runs on the same tree/toolchain are byte-identical. The script's
## output-file mode creates the parent dir, writes a temp file in the target
## directory and renames it into place only on success, so an existing SBOM
## is never truncated by a failed generation.
sbom:
	@GO="$(GO)" "$(CURDIR)/scripts/gen_sbom.sh" "$(SBOM_OUT)"

## pgo: print the Profile-Guided Optimization workflow for voicegod.
## No default.pgo is committed by default: the available benchmark profiles
## use stub backends and a shared test host, so committing one would bake in
## unrepresentative, host-specific branch weights and perturb the committed
## latency baselines. scripts/gen_pgo.sh automates profile generation for
## optional release builds (scripts/build_release.sh PGO=1); two generations
## differ run to run, so PGO stays optional (default PGO=auto uses
## cmd/voicegod/default.pgo only if explicitly added).
pgo:
	@echo "voicego PGO: no default.pgo is committed (stub/host-specific profiles are not representative)."
	@echo "Optional generated profile:"
	@echo "  make pgo-profile             # scripts/gen_pgo.sh -> $(PGO_OUT)"
	@echo "  PGO=1 scripts/build_release.sh   # generate + build voicegod with PGO"
	@echo "Manual workflow when a representative profile is approved:"
	@echo "  1. Collect a CPU profile under a representative workload (stub, no live daemons):"
	@echo "       mkdir -p build/pgo"
	@echo "       scripts/gen_pgo.sh $(PGO_OUT)"
	@echo "     or from a load-tested test daemon: fetch /debug/pprof/profile?seconds=30 into build/pgo/."
	@echo "  2. Merge profiles into the main package (auto-used by -pgo=auto, the Go default):"
	@echo "       $(GO) tool pprof -proto -output cmd/voicegod/default.pgo build/pgo/*.cpu"
	@echo "  3. Rebuild and re-measure latency/throughput vs the existing baseline; commit"
	@echo "     cmd/voicegod/default.pgo only with perf-engineer sign-off."
	@echo "  Disable later with '$(GO) build -pgo=off' or by deleting the profile."

## pgo-profile: generate a PGO profile for cmd/voicegod from its E2E benchmark
## (scripts/gen_pgo.sh). Optional helper for release builds; not committed.
pgo-profile:
	GO="$(GO)" "$(CURDIR)/scripts/gen_pgo.sh" "$(PGO_OUT)"

## release: build the release stage + tarball/.deb (scripts/build_release.sh).
## Requires the core real engine prerequisite (espeak-ng) unless
## ALLOW_MISSING_ENGINES=1 for a local dry-run. Default variant is unpacked
## (RELEASE_UPX=0, RELEASE_VARIANT=default); RELEASE_UPX=1 or
## RELEASE_VARIANT=upx builds the UPX-packed -upx/voicego-upx variant.
## Conflicting explicit settings (e.g. RELEASE_VARIANT=default RELEASE_UPX=1)
## are rejected; VARIANT and UPX must agree.
## Optional out-of-core plugins are not part of the core release.
release:
	GO="$(GO)" VERSION="$(RELEASE_VERSION)" ARCH="$(RELEASE_ARCH)" \
	    GOAMD64="$(RELEASE_GOAMD64)" VARIANT="$(RELEASE_VARIANT)" \
	    UPX="$(if $(filter upx,$(RELEASE_VARIANT)),1,0)" PGO="$(RELEASE_PGO)" \
	    ALLOW_MISSING_ENGINES="$(ALLOW_MISSING_ENGINES)" \
	    "$(CURDIR)/scripts/build_release.sh"

## release-check: verify a release artifact in an isolated temp prefix
## (scripts/release_check.sh). Pass RELEASE_ARTIFACT=... (or several paths) or
## default to the newest default build/release/*.tar.gz. Enforces the
## build-info variant packing state (default=unpacked, upx=packed). Never
## touches live paths; null sink only.
release-check:
	ALLOW_MISSING_ENGINES="$(ALLOW_MISSING_ENGINES)" \
	    "$(CURDIR)/scripts/release_check.sh" $(RELEASE_ARTIFACT)

## systemd-units: static verification of contrib/systemd units + doc paths
## (scripts/check_systemd_units.sh; never starts a daemon or unit).
systemd-units:
	@bash "$(CURDIR)/scripts/check_systemd_units.sh"

## plugin-contract: public plugin contract gate (ADR-0007 §5;
## scripts/plugin_contract_check.sh). Checks the public import boundary test,
## enginetest/voicego-plugin/lint tests, builds and tests the nested
## examples/external-engine module offline (GOPROXY=off), and runs a black-box
## `voicego-plugin check` smoke on the external example binary (defaults and
## sample config). No daemon, audio device or production path; scratch binaries
## and wrappers go to PLUGIN_CONTRACT_OUT and the hermetic per-run TMPDIR.
plugin-contract:
	@GO="$(GO)" PLUGIN_CONTRACT_OUT="$(PLUGIN_CONTRACT_OUT)" \
	    $(HERMETIC_RUN) "$(CURDIR)/scripts/plugin_contract_check.sh"

## newfon-engine-input / newfon-bundle / newfon-bundle-arm64 / newfon-test /
## newfon-smoke: optional native Newfon plugin targets (NOT in gate). The
## engine is a pinned external release staticlib; RuLex data remains the
## separate newfon-rulex-data catalog data asset.
newfon-engine-input:
	python3 "$(CURDIR)/scripts/resolve_plugin_inputs.py" engine \
		--engine newfon --arch "$(GRANIT_INPUT_ARCH)" \
		--out "$(CURDIR)/build/native-inputs/newfon-$(GRANIT_INPUT_ARCH)"

newfon-bundle:
	@NEWFON_ENGINE_DIR="$(NEWFON_ENGINE_DIR)" NEWFON_OUT="$(NEWFON_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-newfon/build_native.sh"

newfon-bundle-arm64:
	@NEWFON_ENGINE_DIR="$(NEWFON_ENGINE_DIR)" NEWFON_OUT="$(NEWFON_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-newfon/build_native.sh" --arch arm64

newfon-test:
	@CGO_CFLAGS="-I$(NEWFON_ENGINE_DIR)/include" \
		CGO_LDFLAGS="$(NEWFON_STATICLIB) -lpthread -ldl -lm -static-libgcc" \
		NEWFON_TEST_RULEX_DB="$(NEWFON_TEST_RULEX_DB)" \
		$(HERMETIC_RUN) $(GO) test -count=1 -tags newfon_real -v ./cmd/voicego-engine-newfon

newfon-smoke:
	@NEWFON_ENGINE_DIR="$(NEWFON_ENGINE_DIR)" NEWFON_OUT="$(NEWFON_OUT)" \
		bash "$(CURDIR)/scripts/newfon_smoke.sh"

## granit-engine-input: resolve the pinned granit engine release into the
## normalized staticlib input directory (downloads/caches the release archive;
## NOT in gate). Use GRANIT_INPUT_ARCH=arm64 for the arm64 input tree.
GRANIT_INPUT_ARCH ?= amd64
granit-engine-input:
	python3 "$(CURDIR)/scripts/resolve_plugin_inputs.py" engine \
		--engine granit --arch "$(GRANIT_INPUT_ARCH)" \
		--out "$(CURDIR)/build/native-inputs/granit-$(GRANIT_INPUT_ARCH)"

## granit-bundle: build the native granit plugin binary + signed local plugin
## bundle under GRANIT_OUT (NOT in gate). GRANIT_ENGINE_DIR must point at a
## normalized engine input directory; never includes voice packs. Signed with
## the local Ed25519 key (~/.config/voicego/trust/local-signing.key, key_id
## voicego-local-2026); install normally with
## `voicego plugin install --file <bundle> --trust-key ~/.config/voicego/trust/local-trust.pub`
## (the conformance probe selects a Cyrillic phrase from the ru catalog, no --no-check).
granit-bundle:
	@GRANIT_ENGINE_DIR="$(GRANIT_ENGINE_DIR)" GRANIT_OUT="$(GRANIT_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-granit/build_native.sh"

## granit-bundle-arm64: aarch64 cross-build of the same signed bundle under
## GRANIT_OUT (staging in GRANIT_OUT/arm64; tarball GRANIT_OUT/*-linux-arm64.tar.gz).
granit-bundle-arm64:
	@GRANIT_ENGINE_DIR="$(GRANIT_ENGINE_DIR)" GRANIT_OUT="$(GRANIT_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-granit/build_native.sh" --arch arm64

## granit-test: native cgo tests for the granit plugin (NOT in gate). The
## real-backend tests skip cleanly when test voice packs are absent (override
## with GRANIT_TEST_VOICES_DIR / GRANIT_TEST_DICT_DIR).
granit-test:
	@CGO_CFLAGS="-I$(GRANIT_ENGINE_DIR)/include" \
		CGO_LDFLAGS="$(GRANIT_STATICLIB) -lpthread -ldl -lm -static-libgcc" \
		GRANIT_TEST_VOICES_DIR="$(GRANIT_TEST_VOICES_DIR)" \
		GRANIT_TEST_DICT_DIR="$(GRANIT_TEST_DICT_DIR)" \
		$(HERMETIC_RUN) $(GO) test -count=1 -tags granit_real -v ./cmd/voicego-engine-granit

## granit-smoke: isolated test-daemon SSIP smoke (null sink, own socket/pid
## under project tmp; never touches production voicegod or audio). Builds the
## native plugin + voicegod test daemon in scripts/granit_smoke.sh.
granit-smoke:
	@GRANIT_ENGINE_DIR="$(GRANIT_ENGINE_DIR)" GRANIT_OUT="$(GRANIT_OUT)" \
		GRANIT_TEST_VOICES_DIR="$(GRANIT_TEST_VOICES_DIR)" \
		GRANIT_TEST_DICT_DIR="$(GRANIT_TEST_DICT_DIR)" \
		bash "$(CURDIR)/scripts/granit_smoke.sh"

## lumen-engine-input / vesper-engine-input: resolve a pinned external engine
## release into the normalized staticlib input directory (NOT in gate).
lumen-engine-input:
	python3 "$(CURDIR)/scripts/resolve_plugin_inputs.py" engine \
		--engine lumen --arch "$(GRANIT_INPUT_ARCH)" \
		--out "$(CURDIR)/build/native-inputs/lumen-$(GRANIT_INPUT_ARCH)"

vesper-engine-input:
	python3 "$(CURDIR)/scripts/resolve_plugin_inputs.py" engine \
		--engine vesper --arch "$(GRANIT_INPUT_ARCH)" \
		--out "$(CURDIR)/build/native-inputs/vesper-$(GRANIT_INPUT_ARCH)"

## lumen-bundle / vesper-bundle: build the native plugin binary + signed local
## bundle under LUMEN_OUT / VESPER_OUT (NOT in gate). The *_ENGINE_DIR must
## point at a normalized engine input directory; voice packs are never bundled.
lumen-bundle:
	@LUMEN_ENGINE_DIR="$(LUMEN_ENGINE_DIR)" LUMEN_OUT="$(LUMEN_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-lumen/build_native.sh"

lumen-bundle-arm64:
	@LUMEN_ENGINE_DIR="$(LUMEN_ENGINE_DIR)" LUMEN_OUT="$(LUMEN_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-lumen/build_native.sh" --arch arm64

vesper-bundle:
	@VESPER_ENGINE_DIR="$(VESPER_ENGINE_DIR)" VESPER_OUT="$(VESPER_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-vesper/build_native.sh"

vesper-bundle-arm64:
	@VESPER_ENGINE_DIR="$(VESPER_ENGINE_DIR)" VESPER_OUT="$(VESPER_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-vesper/build_native.sh" --arch arm64

## lumen-test / vesper-test: native cgo tests (NOT in gate). Tests skip when
## test voice packs are absent (override *_TEST_VOICES_DIR).
lumen-test:
	@CGO_CFLAGS="-I$(LUMEN_ENGINE_DIR)/include" \
		CGO_LDFLAGS="$(LUMEN_STATICLIB) -lpthread -ldl -lm -static-libgcc" \
		LUMEN_TEST_VOICES_DIR="$(LUMEN_TEST_VOICES_DIR)" \
		$(HERMETIC_RUN) $(GO) test -count=1 -tags lumen_real -v ./cmd/voicego-engine-lumen

vesper-test:
	@CGO_CFLAGS="-I$(VESPER_ENGINE_DIR)/include" \
		CGO_LDFLAGS="$(VESPER_STATICLIB) -lpthread -ldl -lm -static-libgcc" \
		VESPER_TEST_VOICES_DIR="$(VESPER_TEST_VOICES_DIR)" \
		$(HERMETIC_RUN) $(GO) test -count=1 -tags vesper_real -v ./cmd/voicego-engine-vesper

## lumen-smoke / vesper-smoke: isolated test-daemon SSIP smoke (null sink, own
## socket/pid under project tmp; never touches production voicegod or audio).
lumen-smoke:
	@LUMEN_ENGINE_DIR="$(LUMEN_ENGINE_DIR)" LUMEN_OUT="$(LUMEN_OUT)" \
		LUMEN_TEST_VOICES_DIR="$(LUMEN_TEST_VOICES_DIR)" \
		bash "$(CURDIR)/scripts/lumen_smoke.sh"

vesper-smoke:
	@VESPER_ENGINE_DIR="$(VESPER_ENGINE_DIR)" VESPER_OUT="$(VESPER_OUT)" \
		VESPER_TEST_VOICES_DIR="$(VESPER_TEST_VOICES_DIR)" \
		bash "$(CURDIR)/scripts/vesper_smoke.sh"

## zarya-engine-input / zarya-bundle / zarya-bundle-arm64 / zarya-test /
## zarya-smoke: optional native Zarya plugin targets (NOT in gate). Voice
## packs are catalog data assets and are never bundled.
zarya-engine-input:
	python3 "$(CURDIR)/scripts/resolve_plugin_inputs.py" engine \
		--engine zarya --arch "$(GRANIT_INPUT_ARCH)" \
		--out "$(CURDIR)/build/native-inputs/zarya-$(GRANIT_INPUT_ARCH)"

zarya-bundle:
	@ZARYA_ENGINE_DIR="$(ZARYA_ENGINE_DIR)" ZARYA_OUT="$(ZARYA_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-zarya/build_native.sh"

zarya-bundle-arm64:
	@ZARYA_ENGINE_DIR="$(ZARYA_ENGINE_DIR)" ZARYA_OUT="$(ZARYA_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-zarya/build_native.sh" --arch arm64

zarya-test:
	@CGO_CFLAGS="-I$(ZARYA_ENGINE_DIR)/include" \
		CGO_LDFLAGS="$(ZARYA_STATICLIB) -lpthread -ldl -lm -static-libgcc" \
		ZARYA_TEST_VOICES_DIR="$(ZARYA_TEST_VOICES_DIR)" \
		ZARYA_TEST_DICT_DIR="$(ZARYA_TEST_DICT_DIR)" \
		$(HERMETIC_RUN) $(GO) test -count=1 -tags zarya_real -v ./cmd/voicego-engine-zarya

zarya-smoke:
	@ZARYA_ENGINE_DIR="$(ZARYA_ENGINE_DIR)" ZARYA_OUT="$(ZARYA_OUT)" \
		ZARYA_TEST_VOICES_DIR="$(ZARYA_TEST_VOICES_DIR)" \
		bash "$(CURDIR)/scripts/zarya_smoke.sh"

## kadet-engine-input / kadet-bundle / kadet-bundle-arm64 / kadet-test /
## kadet-smoke: optional native Kadet plugin targets (NOT in gate). Voice
## packs are catalog data assets and are never bundled.
kadet-engine-input:
	python3 "$(CURDIR)/scripts/resolve_plugin_inputs.py" engine \
		--engine kadet --arch "$(GRANIT_INPUT_ARCH)" \
		--out "$(CURDIR)/build/native-inputs/kadet-$(GRANIT_INPUT_ARCH)"

kadet-bundle:
	@KADET_ENGINE_DIR="$(KADET_ENGINE_DIR)" KADET_OUT="$(KADET_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-kadet/build_native.sh"

kadet-bundle-arm64:
	@KADET_ENGINE_DIR="$(KADET_ENGINE_DIR)" KADET_OUT="$(KADET_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-kadet/build_native.sh" --arch arm64

kadet-test:
	@CGO_CFLAGS="-I$(KADET_ENGINE_DIR)/include" \
		CGO_LDFLAGS="$(KADET_STATICLIB) -lpthread -ldl -lm -static-libgcc" \
		KADET_TEST_VOICES_DIR="$(KADET_TEST_VOICES_DIR)" \
		KADET_TEST_DICT_DIR="$(KADET_TEST_DICT_DIR)" \
		$(HERMETIC_RUN) $(GO) test -count=1 -tags kadet_real -v ./cmd/voicego-engine-kadet

kadet-smoke:
	@KADET_ENGINE_DIR="$(KADET_ENGINE_DIR)" KADET_OUT="$(KADET_OUT)" \
		KADET_TEST_VOICES_DIR="$(KADET_TEST_VOICES_DIR)" \
		bash "$(CURDIR)/scripts/kadet_smoke.sh"

## largo-engine-input / largo-bundle / largo-bundle-arm64 / largo-test /
## largo-smoke: optional native Largo plugin targets (NOT in gate). Voice
## packs are catalog data assets and are never bundled.
largo-engine-input:
	python3 "$(CURDIR)/scripts/resolve_plugin_inputs.py" engine \
		--engine largo --arch "$(GRANIT_INPUT_ARCH)" \
		--out "$(CURDIR)/build/native-inputs/largo-$(GRANIT_INPUT_ARCH)"

largo-bundle:
	@LARGO_ENGINE_DIR="$(LARGO_ENGINE_DIR)" LARGO_OUT="$(LARGO_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-largo/build_native.sh"

largo-bundle-arm64:
	@LARGO_ENGINE_DIR="$(LARGO_ENGINE_DIR)" LARGO_OUT="$(LARGO_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-largo/build_native.sh" --arch arm64

largo-test:
	@CGO_CFLAGS="-I$(LARGO_ENGINE_DIR)/include" \
		CGO_LDFLAGS="$(LARGO_STATICLIB) -lpthread -ldl -lm -static-libgcc" \
		LARGO_TEST_VOICES_DIR="$(LARGO_TEST_VOICES_DIR)" \
		LARGO_TEST_DICT_DIR="$(LARGO_TEST_DICT_DIR)" \
		$(HERMETIC_RUN) $(GO) test -count=1 -tags largo_real -v ./cmd/voicego-engine-largo

largo-smoke:
	@LARGO_ENGINE_DIR="$(LARGO_ENGINE_DIR)" LARGO_OUT="$(LARGO_OUT)" \
		LARGO_TEST_VOICES_DIR="$(LARGO_TEST_VOICES_DIR)" \
		bash "$(CURDIR)/scripts/largo_smoke.sh"

## tremola-engine-input / tremola-bundle / tremola-bundle-arm64 / tremola-test /
## tremola-smoke: optional native Tremola plugin targets (NOT in gate). The
## full ten-voice pack is a catalog data asset and is never bundled.
tremola-engine-input:
	python3 "$(CURDIR)/scripts/resolve_plugin_inputs.py" engine \
		--engine tremola --arch "$(GRANIT_INPUT_ARCH)" \
		--out "$(CURDIR)/build/native-inputs/tremola-$(GRANIT_INPUT_ARCH)"

tremola-bundle:
	@TREMOLA_ENGINE_DIR="$(TREMOLA_ENGINE_DIR)" TREMOLA_OUT="$(TREMOLA_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-tremola/build_native.sh"

tremola-bundle-arm64:
	@TREMOLA_ENGINE_DIR="$(TREMOLA_ENGINE_DIR)" TREMOLA_OUT="$(TREMOLA_OUT)" \
		bash "$(CURDIR)/cmd/voicego-engine-tremola/build_native.sh" --arch arm64

tremola-test:
	@CGO_CFLAGS="-I$(TREMOLA_ENGINE_DIR)/include" \
		CGO_LDFLAGS="$(TREMOLA_STATICLIB) -lpthread -ldl -lm -static-libgcc" \
		TREMOLA_TEST_VOICES_DIR="$(TREMOLA_TEST_VOICES_DIR)" \
		TREMOLA_TEST_DICT_DIR="$(TREMOLA_TEST_DICT_DIR)" \
		$(HERMETIC_RUN) $(GO) test -count=1 -tags tremola_real -v ./cmd/voicego-engine-tremola

tremola-smoke:
	@TREMOLA_ENGINE_DIR="$(TREMOLA_ENGINE_DIR)" TREMOLA_OUT="$(TREMOLA_OUT)" \
		TREMOLA_TEST_VOICES_DIR="$(TREMOLA_TEST_VOICES_DIR)" \
		bash "$(CURDIR)/scripts/tremola_smoke.sh"

## espeak-bundle: optional out-of-core classic espeak plugin bundle (NOT in
## gate). Default NATIVE_BUNDLE_MODE=container builds inside the digest-pinned
## Debian 11 image (ESPEAK_INPUTS = normalized external espeak engine input
## directory with include/espeak_tts.h and static libespeak_tts.a) and emits
## schema-2 bundle + host-requirements sidecar + ELF audit report + archive in
## scripts/build_native_bundles_container.sh. Set NATIVE_BUNDLE_MODE=local to
## run cmd/voicego-engine-espeak/build_bundle.py directly against a normalized
## engine input (ESPEAK_FLAGS forwarded; use --engine-dir; legacy pre-1.1
## flags are routed to the frozen build_bundle_legacy.py; ESPEAK_OUT must be
## absent/empty unless --force is in ESPEAK_FLAGS).
espeak-bundle:
	$(call require_native_mode)
	$(call require_container_input,$(ESPEAK_INPUTS),ESPEAK_INPUTS)
	@if [ "$(NATIVE_BUNDLE_MODE)" = "container" ]; then \
		bash "$(NATIVE_BUNDLE_RUNNER)" \
			--engine espeak \
			--arch "$(NATIVE_BUNDLE_ARCH)" \
			--distro "$(NATIVE_BUNDLE_DISTRO)" \
			--inputs "$(ESPEAK_INPUTS)" \
			--out "$(ESPEAK_OUT)" \
			--go-version "$(NATIVE_BUNDLE_GO_VERSION)" \
			--source-date-epoch "$(NATIVE_BUNDLE_EPOCH)" \
			--jobs "$(NATIVE_BUNDLE_JOBS)" \
			$(if $(ESPEAK_SMOKE_DATA),--smoke-data "$(ESPEAK_SMOKE_DATA)") \
			$(if $(ESPEAK_VERSION),--version "$(ESPEAK_VERSION)") \
			$(if $(NATIVE_BUNDLE_REVISION),--revision "$(NATIVE_BUNDLE_REVISION)") \
			$(if $(filter 1 true yes,$(NATIVE_BUNDLE_FORCE)),--force); \
	else \
		if [ ! -f "$(CURDIR)/cmd/voicego-engine-espeak/build_bundle.py" ]; then \
			echo "FATAL: cmd/voicego-engine-espeak/build_bundle.py is missing" >&2; \
			exit 2; \
		fi; \
		python3 "$(CURDIR)/cmd/voicego-engine-espeak/build_bundle.py" \
			--out "$(ESPEAK_OUT)" \
			$(ESPEAK_FLAGS); \
	fi

## espeak-plugin-bundle: FROZEN pre-1.1.0 classic espeak signed W6 plugin
## bundle (bundled libespeak.so.1; current releases use espeak-bundle/catalog).
## NOT in gate. Default
## NATIVE_BUNDLE_MODE=container builds the audited schema-2 bundle in Debian 11
## (ESPEAK_INPUTS = staged legacy classic espeak source) and then runs
## scripts/build_espeak_plugin_bundle.py --input-dir on it to sign plugin.json
## and write the deterministic .tar.gz + .sha256 (+ sidecar/catalog fragment).
## Set NATIVE_BUNDLE_MODE=local to keep the direct wrapper/build_bundle.py host
## flow. Signing is required: ESPEAK_SIGNING_KEY is an external PKCS#8 PEM
## Ed25519 private key (never in the repo) and ESPEAK_KEY_ID matches its
## trust-ring key_id. Local tests only: ESPEAK_W6_FLAGS=--allow-unsigned.
## ESPEAK_CATALOG_OUT writes a signed catalog fragment next to the bundle;
## ESPEAK_DATA_MANIFEST points at the pinned espeak-data build manifest
## (required when ESPEAK_CATALOG_OUT is set). ESPEAK_VERSION overrides the
## plugin version in container mode.
espeak-plugin-bundle:
	$(call require_native_mode)
	$(call require_container_input,$(ESPEAK_INPUTS),ESPEAK_INPUTS)
	@if [ "$(NATIVE_BUNDLE_MODE)" = "container" ]; then \
		if [ ! -f "$(CURDIR)/scripts/build_espeak_plugin_bundle.py" ]; then \
			echo "FATAL: scripts/build_espeak_plugin_bundle.py is missing" >&2; \
			exit 2; \
		fi; \
		mkdir -p "$(CURDIR)/build/native" || exit 1; \
		scratch="$$(mktemp -d "$(CURDIR)/build/native/espeak-plugin.XXXXXX")" || exit 1; \
		cleanup() { rm -rf -- "$$scratch"; }; \
		trap cleanup EXIT; \
		trap 'cleanup; exit 130' INT; \
		trap 'cleanup; exit 143' TERM; \
		bash "$(NATIVE_BUNDLE_RUNNER)" \
			--engine espeak \
			--arch "$(NATIVE_BUNDLE_ARCH)" \
			--distro "$(NATIVE_BUNDLE_DISTRO)" \
			--inputs "$(ESPEAK_INPUTS)" \
			--out "$$scratch/bundle" \
			--go-version "$(NATIVE_BUNDLE_GO_VERSION)" \
			--source-date-epoch "$(NATIVE_BUNDLE_EPOCH)" \
			--jobs "$(NATIVE_BUNDLE_JOBS)" \
			$(if $(ESPEAK_SMOKE_DATA),--smoke-data "$(ESPEAK_SMOKE_DATA)") \
			$(if $(ESPEAK_VERSION),--version "$(ESPEAK_VERSION)") \
			$(if $(NATIVE_BUNDLE_REVISION),--revision "$(NATIVE_BUNDLE_REVISION)") || exit 1; \
		python3 "$(CURDIR)/scripts/build_espeak_plugin_bundle.py" \
			--input-dir "$$scratch/bundle" \
			--host-requirements "$$scratch/espeak.host-requirements.json" \
			--out-dir "$(ESPEAK_PLUGIN_OUT)" \
			--arch "$(NATIVE_BUNDLE_ARCH)" \
			$(if $(NATIVE_BUNDLE_REVISION),--revision "$(NATIVE_BUNDLE_REVISION)") \
			$(if $(ESPEAK_SIGNING_KEY),--signing-key "$(ESPEAK_SIGNING_KEY)") \
			$(if $(ESPEAK_KEY_ID),--key-id "$(ESPEAK_KEY_ID)") \
			$(if $(ESPEAK_CATALOG_OUT),--catalog-out "$(ESPEAK_CATALOG_OUT)") \
			$(if $(ESPEAK_DATA_MANIFEST),--espeak-data-manifest "$(ESPEAK_DATA_MANIFEST)") \
			--url-base "$(ESPEAK_URL_BASE)" \
			$(ESPEAK_W6_FLAGS); \
	else \
		if [ ! -f "$(CURDIR)/scripts/build_espeak_plugin_bundle.py" ]; then \
			echo "FATAL: scripts/build_espeak_plugin_bundle.py is missing" >&2; \
			exit 2; \
		fi; \
		python3 "$(CURDIR)/scripts/build_espeak_plugin_bundle.py" \
			--out-dir "$(ESPEAK_PLUGIN_OUT)" \
			$(if $(ESPEAK_SIGNING_KEY),--signing-key "$(ESPEAK_SIGNING_KEY)") \
			$(if $(ESPEAK_KEY_ID),--key-id "$(ESPEAK_KEY_ID)") \
			$(if $(ESPEAK_CATALOG_OUT),--catalog-out "$(ESPEAK_CATALOG_OUT)") \
			$(if $(ESPEAK_DATA_MANIFEST),--espeak-data-manifest "$(ESPEAK_DATA_MANIFEST)") \
			--url-base "$(ESPEAK_URL_BASE)" \
			$(if $(ESPEAK_VERSION),--version "$(ESPEAK_VERSION)") \
			$(ESPEAK_W6_FLAGS); \
	fi

## espeak-install-test: optional classic espeak per-user installer tests
## (scratch HOME/XDG only; never touches live paths, daemons or audio; NOT in
## gate). Runs install_contract_test.sh from cmd/voicego-engine-espeak.
espeak-install-test:
	@if [ ! -f "$(CURDIR)/cmd/voicego-engine-espeak/install-linux.sh" ]; then \
		echo "FATAL: cmd/voicego-engine-espeak/install-linux.sh is missing" >&2; \
		exit 2; \
	fi
	@if [ -f "$(CURDIR)/cmd/voicego-engine-espeak/install_contract_test.sh" ]; then \
		TEST_TMP_ROOT="$(TEST_TMP_ROOT)" \
			bash "$(CURDIR)/cmd/voicego-engine-espeak/install_contract_test.sh"; \
	else \
		echo "FATAL: cmd/voicego-engine-espeak/install_contract_test.sh is missing" >&2; \
		exit 2; \
	fi

## rhvoice-bundle: optional out-of-core RHVoice plugin bundle (NOT in gate).
## Default NATIVE_BUNDLE_MODE=container builds the thin staticlib wrapper inside
## the digest-pinned Debian 11 image (RHVOICE_INPUTS = normalized external
## RHVoice engine input directory with include/rhvoice_tts.h and static
## libRHVoice_tts.a) and emits schema-2 bundle + sidecar/report/archive via the
## container runner. Set NATIVE_BUNDLE_MODE=local to run
## cmd/voicego-engine-rhvoice/build_bundle.py directly against a normalized
## engine input (RHVOICE_FLAGS forwarded; use --engine-dir; legacy pre-1.1
## flags are routed to the frozen build_bundle_legacy.py; RHVOICE_OUT must be
## absent/empty unless --force is in RHVOICE_FLAGS).
rhvoice-bundle:
	$(call require_native_mode)
	$(call require_container_input,$(RHVOICE_INPUTS),RHVOICE_INPUTS)
	@if [ "$(NATIVE_BUNDLE_MODE)" = "container" ]; then \
		bash "$(NATIVE_BUNDLE_RUNNER)" \
			--engine rhvoice \
			--arch "$(NATIVE_BUNDLE_ARCH)" \
			--distro "$(NATIVE_BUNDLE_DISTRO)" \
			--inputs "$(RHVOICE_INPUTS)" \
			--out "$(RHVOICE_OUT)" \
			--go-version "$(NATIVE_BUNDLE_GO_VERSION)" \
			--source-date-epoch "$(NATIVE_BUNDLE_EPOCH)" \
			--jobs "$(NATIVE_BUNDLE_JOBS)" \
			$(if $(RHVOICE_SMOKE_DATA),--smoke-data "$(RHVOICE_SMOKE_DATA)") \
			$(if $(RHVOICE_VERSION),--version "$(RHVOICE_VERSION)") \
			$(if $(NATIVE_BUNDLE_REVISION),--revision "$(NATIVE_BUNDLE_REVISION)") \
			$(if $(filter 1 true yes,$(NATIVE_BUNDLE_FORCE)),--force); \
	else \
		if [ ! -f "$(CURDIR)/cmd/voicego-engine-rhvoice/build_bundle.py" ]; then \
			echo "FATAL: cmd/voicego-engine-rhvoice/build_bundle.py is missing" >&2; \
			exit 2; \
		fi; \
		python3 "$(CURDIR)/cmd/voicego-engine-rhvoice/build_bundle.py" \
			--out "$(RHVOICE_OUT)" \
			$(RHVOICE_FLAGS); \
	fi

## rhvoice-install-test: optional RHVoice per-user installer tests (scratch
## HOME/XDG only; never touches live paths, daemons or audio; NOT in gate).
## Prefers install_contract_test.sh when present, otherwise exercises
## install-linux.sh --dry-run in a scratch work-tree HOME/XDG tree.
rhvoice-install-test:
	@if [ ! -f "$(CURDIR)/cmd/voicego-engine-rhvoice/install-linux.sh" ]; then \
		echo "FATAL: cmd/voicego-engine-rhvoice/install-linux.sh is missing" >&2; \
		exit 2; \
	fi
	@if [ -f "$(CURDIR)/cmd/voicego-engine-rhvoice/install_contract_test.sh" ]; then \
		TEST_TMP_ROOT="$(TEST_TMP_ROOT)" \
			bash "$(CURDIR)/cmd/voicego-engine-rhvoice/install_contract_test.sh"; \
	else \
		echo "note: cmd/voicego-engine-rhvoice/install_contract_test.sh is missing; running install-linux.sh --dry-run in scratch HOME/XDG"; \
		mkdir -p "$(CURDIR)/build" || exit 1; \
		scratch=$$(mktemp -d "$(CURDIR)/build/rhvoice-install-test.XXXXXX") || exit 1; \
		cleanup() { rm -rf -- "$$scratch"; }; \
		trap 'cleanup' EXIT; \
		trap 'cleanup; exit 130' INT; \
		trap 'cleanup; exit 143' TERM; \
		trap 'cleanup; exit 129' HUP; \
		mkdir -p "$$scratch/home" "$$scratch/config" "$$scratch/data" "$$scratch/cache" "$$scratch/state"; \
		env HOME="$$scratch/home" \
			XDG_CONFIG_HOME="$$scratch/config" \
			XDG_DATA_HOME="$$scratch/data" \
			XDG_CACHE_HOME="$$scratch/cache" \
			XDG_STATE_HOME="$$scratch/state" \
			bash "$(CURDIR)/cmd/voicego-engine-rhvoice/install-linux.sh" --dry-run; \
	fi

## piper-bundle: optional out-of-core piper plugin bundle (NOT in gate).
## Default NATIVE_BUNDLE_MODE=container builds inside the digest-pinned
## Debian 11 image (PIPER_INPUTS = normalized external piper engine release
## directory from scripts/resolve_plugin_inputs.py engine --engine piper:
## include/piper_tts.h + libpiper_tts.a + declared lib/ runtime libraries),
## audits ELF and writes schema-2 bundle + sidecar/report/archive via the
## container runner. Set NATIVE_BUNDLE_MODE=local to run
## cmd/voicego-engine-piper/build_bundle.py directly on the host
## (PIPER_FLAGS forwarded; PIPER_OUT must be absent/empty unless --force is
## passed).
piper-bundle:
	$(call require_native_mode)
	$(call require_container_input,$(PIPER_INPUTS),PIPER_INPUTS)
	@if [ "$(NATIVE_BUNDLE_MODE)" = "container" ]; then \
		bash "$(NATIVE_BUNDLE_RUNNER)" \
			--engine piper \
			--arch "$(NATIVE_BUNDLE_ARCH)" \
			--distro "$(NATIVE_BUNDLE_DISTRO)" \
			--inputs "$(PIPER_INPUTS)" \
			--out "$(PIPER_OUT)" \
			--go-version "$(NATIVE_BUNDLE_GO_VERSION)" \
			--source-date-epoch "$(NATIVE_BUNDLE_EPOCH)" \
			--jobs "$(NATIVE_BUNDLE_JOBS)" \
			$(if $(PIPER_SMOKE_DATA),--smoke-data "$(PIPER_SMOKE_DATA)") \
			$(if $(PIPER_VERSION),--version "$(PIPER_VERSION)") \
			$(if $(NATIVE_BUNDLE_REVISION),--revision "$(NATIVE_BUNDLE_REVISION)") \
			$(if $(filter 1 true yes,$(NATIVE_BUNDLE_FORCE)),--force); \
	else \
		builder=""; \
		for candidate in "$(CURDIR)/cmd/voicego-engine-piper/build_bundle.py" \
		                 "$(CURDIR)/cmd/voicego-engine-piper/build.py"; do \
			if [ -f "$$candidate" ]; then builder="$$candidate"; break; fi; \
		done; \
		if [ -z "$$builder" ]; then \
			echo "FATAL: cmd/voicego-engine-piper/build_bundle.py (or build.py) is missing" >&2; \
			exit 2; \
		fi; \
		python3 "$$builder" --out "$(PIPER_OUT)" $(PIPER_FLAGS); \
	fi

## piper-streaming-bundle: optional out-of-core piper-streaming plugin bundle
## (NOT in gate). Builds against the normalized external piper-streaming engine
## input (PIPER_STREAMING_INPUTS: include/piper_streaming_tts.h +
## libpiper_streaming_tts.a + declared lib/ runtime libraries) inside the
## digest-pinned Debian 11 image by default, or on the host with
## NATIVE_BUNDLE_MODE=local.
piper-streaming-bundle:
	$(call require_native_mode)
	$(call require_container_input,$(PIPER_STREAMING_INPUTS),PIPER_STREAMING_INPUTS)
	@if [ "$(NATIVE_BUNDLE_MODE)" = "container" ]; then \
		bash "$(NATIVE_BUNDLE_RUNNER)" \
			--engine piper-streaming \
			--arch "$(NATIVE_BUNDLE_ARCH)" \
			--distro "$(NATIVE_BUNDLE_DISTRO)" \
			--inputs "$(PIPER_STREAMING_INPUTS)" \
			--out "$(PIPER_STREAMING_OUT)" \
			--go-version "$(NATIVE_BUNDLE_GO_VERSION)" \
			--source-date-epoch "$(NATIVE_BUNDLE_EPOCH)" \
			--jobs "$(NATIVE_BUNDLE_JOBS)" \
			$(if $(PIPER_STREAMING_SMOKE_DATA),--smoke-data "$(PIPER_STREAMING_SMOKE_DATA)") \
			$(if $(PIPER_STREAMING_VERSION),--version "$(PIPER_STREAMING_VERSION)") \
			$(if $(NATIVE_BUNDLE_REVISION),--revision "$(NATIVE_BUNDLE_REVISION)") \
			$(if $(filter 1 true yes,$(NATIVE_BUNDLE_FORCE)),--force); \
	else \
		python3 "$(CURDIR)/cmd/voicego-engine-piper-streaming/build_bundle.py" \
			--engine-dir "$(PIPER_STREAMING_INPUTS)" \
			--out "$(PIPER_STREAMING_OUT)" $(PIPER_STREAMING_FLAGS); \
	fi

## piper-install-test: optional piper per-user installer tests (scratch
## HOME/XDG only; never touches live paths, daemons or audio; NOT in gate).
## Prefers install_contract_test.sh when present, otherwise exercises
## install-linux.sh --dry-run in a scratch work-tree HOME/XDG tree.
piper-install-test:
	@if [ ! -f "$(CURDIR)/cmd/voicego-engine-piper/install-linux.sh" ]; then \
		echo "FATAL: cmd/voicego-engine-piper/install-linux.sh is missing" >&2; \
		exit 2; \
	fi
	@if [ -f "$(CURDIR)/cmd/voicego-engine-piper/install_contract_test.sh" ]; then \
		TEST_TMP_ROOT="$(TEST_TMP_ROOT)" \
			bash "$(CURDIR)/cmd/voicego-engine-piper/install_contract_test.sh"; \
	else \
		echo "note: cmd/voicego-engine-piper/install_contract_test.sh is missing; running install-linux.sh --dry-run in scratch HOME/XDG"; \
		mkdir -p "$(CURDIR)/build" || exit 1; \
		scratch=$$(mktemp -d "$(CURDIR)/build/piper-install-test.XXXXXX") || exit 1; \
		cleanup() { rm -rf -- "$$scratch"; }; \
		trap 'cleanup' EXIT; \
		trap 'cleanup; exit 130' INT; \
		trap 'cleanup; exit 143' TERM; \
		trap 'cleanup; exit 129' HUP; \
		mkdir -p "$$scratch/home" "$$scratch/config" "$$scratch/data" "$$scratch/cache" "$$scratch/state"; \
		env HOME="$$scratch/home" \
			XDG_CONFIG_HOME="$$scratch/config" \
			XDG_DATA_HOME="$$scratch/data" \
			XDG_CACHE_HOME="$$scratch/cache" \
			XDG_STATE_HOME="$$scratch/state" \
			bash "$(CURDIR)/cmd/voicego-engine-piper/install-linux.sh" --dry-run; \
	fi

## piper-streaming-contract-test: optional install-contract check for the
## piper-streaming plugin bundle and voice asset layout (positive + negative
## symlink/extra-root/missing-requirement cases; scratch under build/, never
## touches live paths, daemons or audio; NOT in gate). Missing bundle or mixed
## inputs print a clear SKIP (exit 0).
piper-streaming-contract-test:
	PIPER_STREAMING_BUNDLE="$(PIPER_STREAMING_BUNDLE)" \
	PIPER_STREAMING_TEST_TMP="$(PIPER_STREAMING_TEST_TMP)" \
	PIPER_STREAMING_CONTRACT_STRICT="$(PIPER_STREAMING_REAL_STRICT)" \
	bash "$(CURDIR)/scripts/test_piper_streaming_contract.sh"

## piper-streaming-real-test: optional install-contract check + real-tag
## piper-streaming tests (catalogue, synth, params, cancel). NOT in gate. Needs
## the normalized external piper-streaming engine input and a qualified split
## voice archive/bundle (override with PIPER_STREAMING_* variables). Missing
## inputs print a clear SKIP (exit 0; PIPER_STREAMING_REAL_STRICT=1 exits 3).
## Scratch stays under build/; no network and no live daemon/audio access.
piper-streaming-real-test:
	PIPER_STREAMING_ENGINE_DIR="$(PIPER_STREAMING_ENGINE_DIR)" \
	PIPER_STREAMING_BUNDLE="$(PIPER_STREAMING_BUNDLE)" \
	PIPER_STREAMING_TEST_TMP="$(PIPER_STREAMING_TEST_TMP)" \
	PIPER_STREAMING_REAL_STRICT="$(PIPER_STREAMING_REAL_STRICT)" \
	PIPER_STREAMING_REAL_BUNDLE="$(PIPER_STREAMING_REAL_BUNDLE)" \
	PIPER_STREAMING_REAL_MODEL_ARCHIVE="$(PIPER_STREAMING_REAL_MODEL_ARCHIVE)" \
	bash "$(CURDIR)/scripts/test_piper_streaming_real.sh"

## plugin-coexistence-test: cross-engine installer coexistence contract test
## (scratch HOME/XDG only; never touches live paths, daemons or audio; NOT in
## gate). Installs schema-2 classic espeak, RHVoice and Piper bundles with
## differing bundled libstdc++/libgcc_s into one scratch tree in several
## orders and verifies private libs, digests, activation symlinks and runtime
## resolution.
plugin-coexistence-test:
	@if [ ! -f "$(CURDIR)/scripts/plugin_coexistence_test.sh" ]; then \
		echo "FATAL: scripts/plugin_coexistence_test.sh is missing" >&2; \
		exit 2; \
	fi
	@TEST_TMP_ROOT="$(TEST_TMP_ROOT)" \
		bash "$(CURDIR)/scripts/plugin_coexistence_test.sh"

## gate: the full Phase-4.10 gate (default + ctest + real-headless sink tests +
## clean-tmp regression + real compiles + linkage proof + tests + vet + fmt +
## plugin contract).
## Prerequisites: build, test, vet, fmt-check, plugin-contract, ctest,
## real-headless-tests and clean-tmp-regression (ctest and real-headless-tests
## skip a suite with a clear message when its host prerequisite is absent;
## CTEST_STRICT=1 /
## REAL_HEADLESS_STRICT=1 make a skip fail). The real-backend stage is
## scripts/build_verify_ldd.sh: it builds each real-tag binary whose native
## prerequisites are present and runs scripts/verify_ldd.sh, which ASSERTS the
## hard linkage invariant on every binary that was built (any violation exits
## 1). Missing native prerequisites are reported as SKIP/MISSING, not as a
## linkage violation: that stage exits 3 and gate stops with a clear
## "PREREQUISITE-LIMITED" message (run `make real-prereqs` for details). When
## all prerequisites are present, the whole-tree REAL_TAGS build also proves
## the core engine + sinks coexist (separate processes, so no symbol clash).
## Optional out-of-core engines (classic espeak, RHVoice, piper) are built
## separately via espeak-bundle/rhvoice-bundle/piper-bundle and are not part of
## gate.
## Prerequisite packages: libespeak-ng-dev,
## libasound2-dev, libjack-jackd2-dev, libsamplerate0-dev,
## libpipewire-0.3-dev (headers only; dlopened at runtime) and pkg-config.
gate: build test vet fmt-check plugin-contract ctest real-headless-tests clean-tmp-regression systemd-units
	@set -u; \
	echo "== real-backend builds + linkage invariant =="; \
	GO="$(GO)" VERIFY_BUILD="$(VERIFY_BUILD)" VOICEGOD_TAGS="$(VOICEGOD_TAGS)" \
	    "$(CURDIR)/scripts/build_verify_ldd.sh"; rc=$$?; \
	if [ $$rc -eq 1 ] || [ $$rc -eq 2 ]; then \
	    echo "gate: FAILED (build error or linkage invariant violation; see FAIL/verify-ldd above)" >&2; \
	    exit $$rc; \
	fi; \
	if [ $$rc -eq 3 ]; then \
	    echo "gate: PREREQUISITE-LIMITED (exit 3): pure-Go gates and every buildable real binary passed;" >&2; \
	    echo "gate: no linkage invariant violation was found, but full real-tag verification was skipped" >&2; \
	    echo "gate: because native prerequisites are missing on this host. Run 'make real-prereqs'." >&2; \
	    exit 3; \
	fi; \
	if [ $$rc -ne 0 ]; then \
	    echo "gate: FAILED (unexpected verify-ldd exit $$rc)" >&2; \
	    exit $$rc; \
	fi; \
	echo "== whole-tree REAL_TAGS build =="; \
	$(GO) build -tags $(REAL_TAGS) ./... && echo "gate: all checks passed"

## engine-espeak-ng: build the espeak-ng plugin with the STUB backend (CI / no libespeak-ng).
engine-espeak-ng:
	$(GO) build -o voicego-engine-espeak-ng ./cmd/voicego-engine-espeak-ng

## engine-espeak-ng-real: build the espeak-ng plugin with the REAL libespeak-ng backend.
## Requires libespeak-ng-dev (Debian 13: libespeak-ng-dev + libespeak-ng1 + espeak-ng-data).
engine-espeak-ng-real:
	$(GO) build -tags espeak_ng_real -o voicego-engine-espeak-ng ./cmd/voicego-engine-espeak-ng

## install-engine-espeak-ng: install the REAL plugin into the primary search path
## ($(LIBEXEC); /usr/local/libexec/voicego is the local override). Also installs
## the example config alongside it.
install-engine-espeak-ng: engine-espeak-ng-real
	install -d $(BINDIR)
	install -m0755 voicego-engine-espeak-ng $(BINDIR)/voicego-engine-espeak-ng
	install -m0644 cmd/voicego-engine-espeak-ng/espeak-ng.example.toml $(BINDIR)/espeak-ng.example.toml

## Optional out-of-core engines (classic espeak, RHVoice, piper): their sources
## remain in-tree and buildable as stubs via `make build`/`go build ./...` and
## as real plugins through espeak-bundle/espeak-plugin-bundle/rhvoice-bundle/
## piper-bundle above; they are not installed by `make install` and are not
## part of the core release/gate.

## voicegod-real: build the voicegod daemon with the REAL audio-sink tags
## (alsa_real,jack_real,pipewire_real). voicegod links NO TTS library — engines
## are separate plugin processes — so it gets only the sink tags. CGO deps:
## libasound, libjack, libsamplerate; pipewire_real uses libpipewire-0.3
## headers at build time and dlopens libpipewire-0.3.so.0 at runtime, so there
## is no libpipewire DT_NEEDED (verified by verify-ldd).
voicegod-real:
	$(GO) build -tags $(VOICEGOD_TAGS) -o voicegod ./cmd/voicegod

## install-voicegod: install the voicegod daemon binary into $(BIN).
install-voicegod: voicegod-real
	install -d $(BIN)
	install -m0755 voicegod $(BIN)/voicegod

## voicego-cli: build the static (CGO-disabled) voicego control/plugin CLI.
## It is pure Go and links no TTS, audio or PipeWire library.
voicego-cli:
	CGO_ENABLED=0 $(GO) build -trimpath -pgo=off \
		-ldflags "-s -w -X main.version=$(CLI_VERSION) -X voicego/internal/pluginmgr.EmbeddedKeyID=$(PLUGIN_TRUST_KEY_ID) -X voicego/internal/pluginmgr.EmbeddedPublicKeyB64=$(PLUGIN_TRUST_KEY_B64)" \
		-o voicego ./cmd/voicego

## install-voicego-cli: install the voicego CLI binary into $(BIN).
install-voicego-cli: voicego-cli
	install -d $(BIN)
	install -m0755 voicego $(BIN)/voicego

## install-core-metadata: install the core engine metadata (plugin.json) used
## by `voicego plugin` and the daemon's core-plugin manifest lookup.
install-core-metadata:
	install -d $(SHAREDIR)/engines/espeak-ng
	install -m0644 packaging/metadata/espeak-ng/plugin.json $(SHAREDIR)/engines/espeak-ng/plugin.json

## install: install voicegod, the voicego control CLI, core engine metadata
## and the CORE engine plugin (espeak-ng) with its REAL tag. This is the
## one-shot core release-install target: a single
## `make install PREFIX=$$HOME/.local` produces a working set under
## ~/.local/bin, ~/.local/libexec/voicego and ~/.local/share/voicego with NO
## stub backends — the stub-bug that produced 220 Hz sine instead of speech
## (v2.0.4 RC build mistake, 2026-06-03) cannot happen via this target because
## install-engine-espeak-ng depends on its -real sub-target. Optional
## out-of-core plugins (classic espeak, RHVoice, piper, Newfon, Kadet, Tremola) are
## installed per-user from their own bundle (classic espeak:
## espeak-plugin-bundle then `voicego plugin install --file`; legacy
## espeak-bundle + install-linux.sh still works; rhvoice-bundle +
## cmd/voicego-engine-rhvoice/install-linux.sh; piper-bundle +
## cmd/voicego-engine-piper/install-linux.sh; newfon-bundle/kadet-bundle and
## the other external-engine bundles), not by this target.
install: install-voicegod install-voicego-cli install-core-metadata install-engine-espeak-ng
	@echo ""
	@echo "voicego installed:"
	@echo "  voicegod        → $(BIN)/voicegod"
	@echo "  voicego CLI     → $(BIN)/voicego"
	@echo "  engine plugins  → $(BINDIR)/voicego-engine-*"
	@echo "  engine metadata → $(SHAREDIR)/engines/*/plugin.json"
	@echo "  example configs → $(BINDIR)/*.example.toml"
	@echo ""
	@echo "Verify all plugins linked their real TTS libs: make verify-ldd"

## verify-ldd: prove the hard linkage invariant for the core release —
## voicegod (all real tags) links NO TTS library (NOT libespeak, NOT
## libespeak-ng, NOT librhvoice, NOT sherpa/onnxruntime); each CORE engine
## plugin (its own real tag) links ONLY its own TTS libs and no other engine's.
## voicegod's only CGO is the audio stack (asound/jack/samplerate). Optional
## out-of-core engines (classic espeak, RHVoice, piper) are covered by their
## own plugin/bundle tests, not this target.
## verify-ldd asserts that voicegod and the pure-Go voicego CLI link NO TTS
## library (nor audio/PipeWire libs for the CLI) and each core engine plugin
## links only its own TTS library. scripts/build_verify_ldd.sh builds
## each binary when its native prerequisites are present and calls
## scripts/verify_ldd.sh, which exits 0 (all verified), 1 (linkage violation or
## build failure), 2 (usage/tool) or 3 (prerequisite-limited: some binaries
## could not be built; every built binary passed). Combined gate handling of
## exit 3 is in the `gate` recipe above.
verify-ldd:
	@mkdir -p $(VERIFY_BUILD)
	@GO="$(GO)" VERIFY_BUILD="$(VERIFY_BUILD)" VOICEGOD_TAGS="$(VOICEGOD_TAGS)" \
	    "$(CURDIR)/scripts/build_verify_ldd.sh"

## clean-test-tmp: remove stale harness scratch dirs (default: older than 30m;
## CLEAN_ARGS=--all overrides). Safe for concurrent test runs by default.
clean-test-tmp:
	@"$(CURDIR)/scripts/clean_test_tmp.sh" $(CLEAN_ARGS)

clean:
	rm -f voicegod voicego voicego-engine-espeak-ng voicego-engine-rhvoice voicego-engine-piper
	rm -rf $(VERIFY_BUILD)
