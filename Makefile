# voicego build/install targets.
#
# Engine plugins are STANDALONE binaries spawned by voicegod over go-plugin. The
# default build links NO TTS library (stub backends) so CI builds + tests without
# native deps; the real backends are gated behind build tags and link the C libs.
#
# HARD INVARIANT: only the engine PLUGIN binaries link a TTS library. voicegod's
# main links none (verify with `make verify-ldd`).

GO        ?= go
PREFIX    ?= /usr
LIBEXEC   ?= $(PREFIX)/libexec/voicego
BINDIR    ?= $(DESTDIR)$(LIBEXEC)
# BIN is where the voicegod daemon binary lands. PREFIX/bin by convention.
# Owner's box installs into $HOME/.local/{bin,libexec/voicego}; invoke as
# `make install PREFIX=$$HOME/.local`.
BIN       ?= $(DESTDIR)$(PREFIX)/bin

# Real-backend build tags for the whole-tree real build. espeak_real (classic
# libespeak) + espeak_ng_real (libespeak-ng) coexist because each only affects
# its OWN plugin binary — they are separate processes, so the 22 colliding
# espeak_* symbols never meet in one address space (the v2 resolution of
# monolithic flaw #1). piper_real adds libsherpa-onnx-c-api.so + libonnxruntime.so
# into the piper plugin alone — disjoint from every other engine's libs.
REAL_TAGS ?= espeak_real,espeak_ng_real,rhvoice_real,piper_real,alsa_real,jack_real

# voicegod ONLY needs the audio-sink CGO tags (alsa_real, jack_real). It links
# NO TTS library by design — engines are separate plugin processes. Passing TTS
# tags here is harmless (voicegod imports no engine internals) but noisy; keep
# them out so a wrong target wiring (e.g. forgetting jack_real) fails loudly.
VOICEGOD_TAGS ?= alsa_real,jack_real

# Scratch dir for verify-ldd's throwaway binaries. Inside the work tree (NOT
# /tmp) so owner's "no /tmp" rule is preserved and CI artefacts stay local.
VERIFY_BUILD ?= $(CURDIR)/build/verify-ldd

.PHONY: all build test race vet lint fmt-check gate \
        engine-espeak engine-espeak-real install-engine-espeak \
        engine-espeak-ng engine-espeak-ng-real install-engine-espeak-ng \
        engine-rhvoice engine-rhvoice-real install-engine-rhvoice \
        engine-piper engine-piper-real install-engine-piper \
        voicegod-real install-voicegod install \
        verify-ldd clean

all: build

## build: default (stub) build of the whole tree.
build:
	$(GO) build ./...

## test / race / vet: standard gates.
test:
	$(GO) test ./...

race:
	$(GO) test -race ./internal/plugin/... ./internal/dispatch/... ./internal/server/... ./cmd/voicegod/... ./cmd/voicego-engine-espeak/... ./cmd/voicego-engine-espeak-ng/... ./cmd/voicego-engine-rhvoice/... ./cmd/voicego-engine-piper/...

vet:
	$(GO) vet ./...

## lint: golangci-lint is not on PATH on this host; use the full path.
lint:
	$$HOME/go/bin/golangci-lint run ./...

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needs:"; echo "$$out"; exit 1; fi

## gate: the full Phase-4.10 gate (default + real compiles + tests + vet + fmt).
## The classic-espeak (espeak_real) + espeak-ng (espeak_ng_real) compiles prove
## the two colliding-symbol libraries each build into their OWN binary; the
## whole-tree REAL_TAGS build proves all FOUR engines + sinks coexist (separate
## processes, so no symbol clash).
gate: build test vet fmt-check
	$(GO) build -tags espeak_real ./cmd/voicego-engine-espeak
	$(GO) build -tags espeak_ng_real ./cmd/voicego-engine-espeak-ng
	$(GO) build -tags rhvoice_real ./cmd/voicego-engine-rhvoice
	$(GO) build -tags piper_real ./cmd/voicego-engine-piper
	$(GO) build -tags $(REAL_TAGS) ./...

## engine-espeak: build the CLASSIC espeak plugin with the STUB backend (CI / no
## libespeak). DISTINCT binary from engine-espeak-ng — links libespeak.so.1, not -ng.
engine-espeak:
	$(GO) build -o voicego-engine-espeak ./cmd/voicego-engine-espeak

## engine-espeak-real: build the CLASSIC espeak plugin with the REAL libespeak
## backend. Requires libespeak-dev (Debian 13: libespeak-dev + libespeak1 +
## espeak-data) — the LEGACY libespeak, NOT libespeak-ng-dev.
engine-espeak-real:
	$(GO) build -tags espeak_real -o voicego-engine-espeak ./cmd/voicego-engine-espeak

## install-engine-espeak: install the REAL classic-espeak plugin into the primary
## search path ($(LIBEXEC); /usr/local/libexec/voicego is the local override).
## Also installs the example config alongside it.
install-engine-espeak: engine-espeak-real
	install -d $(BINDIR)
	install -m0755 voicego-engine-espeak $(BINDIR)/voicego-engine-espeak
	install -m0644 cmd/voicego-engine-espeak/espeak.example.toml $(BINDIR)/espeak.example.toml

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

## engine-rhvoice: build the rhvoice plugin with the STUB backend (CI / no librhvoice).
## The stub emits at 24000 Hz so CI exercises the heterogeneous-rate path.
engine-rhvoice:
	$(GO) build -o voicego-engine-rhvoice ./cmd/voicego-engine-rhvoice

## engine-rhvoice-real: build the rhvoice plugin with the REAL librhvoice backend.
## Requires librhvoice-dev (Debian 13: librhvoice-dev + librhvoice-core10 +
## librhvoice-audio2 + librhvoice5) + the rhvoice-* voice data under /usr/share/RHVoice.
engine-rhvoice-real:
	$(GO) build -tags rhvoice_real -o voicego-engine-rhvoice ./cmd/voicego-engine-rhvoice

## install-engine-rhvoice: install the REAL plugin into the primary search path
## ($(LIBEXEC); /usr/local/libexec/voicego is the local override). Also installs
## the example config alongside it.
install-engine-rhvoice: engine-rhvoice-real
	install -d $(BINDIR)
	install -m0755 voicego-engine-rhvoice $(BINDIR)/voicego-engine-rhvoice
	install -m0644 cmd/voicego-engine-rhvoice/rhvoice.example.toml $(BINDIR)/rhvoice.example.toml

## engine-piper: build the piper (Piper/VITS) plugin with the STUB backend (CI /
## no sherpa-onnx). The stub emits at 16000 Hz so CI exercises the
## heterogeneous-rate Variant-C path alongside espeak-ng 22050 + rhvoice 24000.
engine-piper:
	$(GO) build -o voicego-engine-piper ./cmd/voicego-engine-piper

## engine-piper-real: build the piper plugin with the REAL sherpa-onnx backend.
## sherpa-onnx-go-linux v1.13.2 bundles libsherpa-onnx-c-api.so + libonnxruntime.so
## inside the module and sets an rpath into them — no system install needed.
## A voice bundle (e.g. /tmp/sherpapiper/vits-piper-en_US-amy-low) is required
## at runtime.
engine-piper-real:
	$(GO) build -tags piper_real -o voicego-engine-piper ./cmd/voicego-engine-piper

## install-engine-piper: install the REAL piper plugin into the primary search
## path ($(LIBEXEC); /usr/local/libexec/voicego is the local override). Also
## installs the example config alongside it.
install-engine-piper: engine-piper-real
	install -d $(BINDIR)
	install -m0755 voicego-engine-piper $(BINDIR)/voicego-engine-piper
	install -m0644 cmd/voicego-engine-piper/piper.example.toml $(BINDIR)/piper.example.toml

## voicegod-real: build the voicegod daemon with the REAL audio-sink tags
## (alsa_real,jack_real). voicegod links NO TTS library — engines are separate
## plugin processes — so it gets only the sink tags. CGO deps: libasound,
## libjack, libsamplerate (verified by verify-ldd).
voicegod-real:
	$(GO) build -tags $(VOICEGOD_TAGS) -o voicegod ./cmd/voicegod

## install-voicegod: install the voicegod daemon binary into $(BIN).
install-voicegod: voicegod-real
	install -d $(BIN)
	install -m0755 voicegod $(BIN)/voicegod

## install: install voicegod + ALL FOUR engine plugins with their REAL tags.
## This is the one-shot release-install target: a single `make install
## PREFIX=$$HOME/.local` produces a working set under ~/.local/bin and
## ~/.local/libexec/voicego with NO stub backends — the stub-bug that produced
## 220 Hz sine instead of speech (v2.0.4 RC build mistake, 2026-06-03) cannot
## happen via this target because each install-engine-* depends on its -real
## sub-target. Use this for owner installs and for release artefacts.
install: install-voicegod install-engine-espeak install-engine-espeak-ng \
         install-engine-rhvoice install-engine-piper
	@echo ""
	@echo "voicego installed:"
	@echo "  voicegod        → $(BIN)/voicegod"
	@echo "  engine plugins  → $(BINDIR)/voicego-engine-*"
	@echo "  example configs → $(BINDIR)/*.example.toml"
	@echo ""
	@echo "Verify all plugins linked their real TTS libs: make verify-ldd"

## verify-ldd: prove the hard 4-engine invariant — voicegod (all real tags) links
## NO TTS library (NOT libespeak, NOT libespeak-ng, NOT librhvoice, NOT sherpa /
## onnxruntime); each engine plugin (its own real tag) links ONLY its own TTS
## libs. The CRITICAL classic-vs-ng check: the classic-espeak plugin must link
## libespeak.so.1 and NOT libespeak-ng.so.1 (a mislink would be the 22-symbol
## collision sneaking back). The piper plugin must link libsherpa-onnx-c-api +
## libonnxruntime — but NOT libespeak / libespeak-ng / librhvoice (disjointness
## across all four engines). voicegod's only CGO is the audio stack
## (asound/jack/samplerate).
verify-ldd:
	@mkdir -p $(VERIFY_BUILD)
	@$(GO) build -tags $(REAL_TAGS) -o $(VERIFY_BUILD)/voicegod-ldd ./cmd/voicegod
	@$(GO) build -tags espeak_real -o $(VERIFY_BUILD)/voicego-engine-espeak-ldd ./cmd/voicego-engine-espeak
	@$(GO) build -tags espeak_ng_real -o $(VERIFY_BUILD)/voicego-engine-espeak-ng-ldd ./cmd/voicego-engine-espeak-ng
	@$(GO) build -tags rhvoice_real -o $(VERIFY_BUILD)/voicego-engine-rhvoice-ldd ./cmd/voicego-engine-rhvoice
	@$(GO) build -tags piper_real -o $(VERIFY_BUILD)/voicego-engine-piper-ldd ./cmd/voicego-engine-piper
	@echo "voicegod libespeak/espeak-ng links (want NONE):"; ldd $(VERIFY_BUILD)/voicegod-ldd | grep -i espeak || echo "  none (GOOD)"
	@echo "voicegod librhvoice links (want NONE):"; ldd $(VERIFY_BUILD)/voicegod-ldd | grep -i rhvoice || echo "  none (GOOD)"
	@echo "voicegod sherpa/onnx links (want NONE):"; ldd $(VERIFY_BUILD)/voicegod-ldd | grep -iE 'sherpa|onnx' || echo "  none (GOOD)"
	@echo "voicegod audio CGO links (want asound/jack/samplerate):"; ldd $(VERIFY_BUILD)/voicegod-ldd | grep -iE 'asound|jack|samplerate' || echo "  none"
	@echo "CLASSIC espeak plugin libespeak links (want libespeak.so.1, NOT -ng):"; ldd $(VERIFY_BUILD)/voicego-engine-espeak-ldd | grep -i espeak || echo "  NONE (BAD)"
	@echo "CLASSIC espeak plugin libespeak-NG links (want NONE — mislink check):"; ldd $(VERIFY_BUILD)/voicego-engine-espeak-ldd | grep -i 'espeak-ng' || echo "  none (GOOD)"
	@echo "CLASSIC espeak plugin sherpa/onnx links (want NONE):"; ldd $(VERIFY_BUILD)/voicego-engine-espeak-ldd | grep -iE 'sherpa|onnx' || echo "  none (GOOD)"
	@echo "espeak-ng plugin libespeak links (want libespeak-ng):"; ldd $(VERIFY_BUILD)/voicego-engine-espeak-ng-ldd | grep -i espeak || echo "  NONE (BAD)"
	@echo "espeak-ng plugin librhvoice links (want NONE):"; ldd $(VERIFY_BUILD)/voicego-engine-espeak-ng-ldd | grep -i rhvoice || echo "  none (GOOD)"
	@echo "espeak-ng plugin sherpa/onnx links (want NONE):"; ldd $(VERIFY_BUILD)/voicego-engine-espeak-ng-ldd | grep -iE 'sherpa|onnx' || echo "  none (GOOD)"
	@echo "rhvoice plugin librhvoice links (want libRHVoice):"; ldd $(VERIFY_BUILD)/voicego-engine-rhvoice-ldd | grep -i rhvoice || echo "  NONE (BAD)"
	@echo "rhvoice plugin libespeak links (want NONE):"; ldd $(VERIFY_BUILD)/voicego-engine-rhvoice-ldd | grep -i espeak || echo "  none (GOOD)"
	@echo "rhvoice plugin sherpa/onnx links (want NONE):"; ldd $(VERIFY_BUILD)/voicego-engine-rhvoice-ldd | grep -iE 'sherpa|onnx' || echo "  none (GOOD)"
	@echo "piper plugin sherpa/onnx links (want libsherpa-onnx-c-api + libonnxruntime):"; ldd $(VERIFY_BUILD)/voicego-engine-piper-ldd | grep -iE 'sherpa|onnx' || echo "  NONE (BAD)"
	@echo "piper plugin libespeak/espeak-ng links (want NONE):"; ldd $(VERIFY_BUILD)/voicego-engine-piper-ldd | grep -i espeak || echo "  none (GOOD)"
	@echo "piper plugin librhvoice links (want NONE):"; ldd $(VERIFY_BUILD)/voicego-engine-piper-ldd | grep -i rhvoice || echo "  none (GOOD)"

clean:
	rm -f voicegod voicego-engine-espeak voicego-engine-espeak-ng voicego-engine-rhvoice voicego-engine-piper
	rm -rf $(VERIFY_BUILD)
