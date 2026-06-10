// Command voicego-engine-espeak is the standalone, out-of-process CLASSIC espeak
// engine plugin for voicego v2 (SPEC_V2 §4, §8) — legacy libespeak (NOT
// libespeak-ng). It is a hashicorp/go-plugin gRPC EngineService server built on
// pkg/sdk/engine, spoken to by voicegod over the frozen engine.proto contract.
// It is the THIRD real engine on the v2 architecture and mirrors the espeak-ng
// plugin almost exactly (espeak-ng is a fork of classic espeak), differing only
// in the C library it links and a handful of classic-vs-ng API details.
//
// HEADLINE — why this plugin EXISTS: classic libespeak and libespeak-ng both
// export the SAME C symbols (espeak_Initialize, espeak_SetSynthCallback,
// espeak_Synth, espeak_ListVoices, espeak_Cancel, espeak_Terminate, ... — 22
// colliding symbols). In the Phase-4 MONOLITH the two engines could never be
// linked into one binary: the loader would bind every espeak_* call to a single
// implementation, so the two engines could not coexist. v2 DISSOLVES that flaw
// by giving each engine its OWN process: voicego-engine-espeak links
// libespeak.so.1, voicego-engine-espeak-ng links libespeak-ng.so.1, and voicegod
// links NEITHER. The two binaries run as separate processes under one voicegod
// with no symbol clash — proven by the dual-spawn symbol-isolation E2E
// (cmd/voicegod/integration_symbol_isolation_test.go).
//
// ARCHITECTURE — backend split (the established voicego CI pattern):
//
//   - The EngineService impl (espeakEngine, in engine.go) is BACKEND-AGNOSTIC.
//     It implements enginesdk.Engine and owns the serializer goroutine that
//     serialises synthesis (libespeak is process-global, Reentrant=false).
//   - backend.go declares the narrow FFI seam (backend / synthHandle). The real
//     libespeak backend (backend_real.go, //go:build espeak_real) drives classic
//     libespeak via cgo; the default backend (backend_stub.go, no tag) is a
//     pure-Go deterministic PCM source (low sine at the espeak native rate) so
//     the binary builds + tests in CI WITHOUT libespeak-dev.
//   - CI builds + tests the STUB backend. Real-hw uses `-tags espeak_real`.
//
// HARD INVARIANT: this plugin binary links libespeak.so.1 (classic) and NOTHING
// from libespeak-ng or librhvoice; voicegod's main links NO TTS library at all —
// subprocess isolation. `make verify-ldd` enforces all three.
//
// CONCURRENCY: the SDK's Adapt() does NOT serialise concurrent Synthesize RPCs
// (the host serialises a non-reentrant engine, but this PROCESS may still see
// concurrent streams for different triples). libespeak is process-global, so
// espeakEngine serialises synthesis itself via a single serializer goroutine
// that owns the global handle for the engine's lifetime (the Phase-2 "serializer
// owns the handle" pattern). The synth callback runs on espeak's worker thread →
// a per-request C SPSC ringbuffer bridges it to the Synthesize goroutine, which
// drains it and pushes each batch to the SDK Sink. Backpressure (not drop): the
// SDK Sink forwards each chunk on the gRPC stream, whose Send blocks under
// HTTP/2 flow control; that backpressure propagates back through the
// ringbuffer's blocking write to pace espeak's faster-than-realtime worker to
// the consumer's drain rate. INDEX MARKs (espeakEVENT_MARK) ride the same bridge
// and surface as AudioChunk IndexMark events in causal order.
//
// CLASSIC-vs-NG API DIFFERENCES (verified on Debian 13, libespeak 1.48.15):
//   - espeak_Initialize RETURNS the native sample rate (22050) directly; there
//     is no espeak_ng_GetSampleRate. Errors are espeak_ERROR (EE_OK=0,
//     EE_INTERNAL_ERROR=-1, EE_BUFFER_FULL=1) rather than espeak_ng_STATUS.
//   - Synthesis is driven by espeak_Synth (legacy) using AUDIO_OUTPUT_RETRIEVAL,
//     NOT espeak_ng_Synthesize.
//   - Catalog: lang "en" → voice "default", lang "ru" → voice "russian" (classic
//     names; espeak-ng uses "en"/"Russian"). primaryLanguage() strips the
//     leading priority byte exactly as for ng.
//   - PUNCTUATION / CAPITALS / WORDGAP: classic espeak's espeak_SetParameter
//     ACCEPTS all three (returns EE_OK) — unlike espeak-ng 1.52 which rejects
//     PUNCTUATION/CAPITALS with EINVAL (the ng plugin's Finding-1). So this
//     plugin sets them directly without the ng skip-on-default workaround.
//
// CONFIG (VOICEGO_PLUGIN_CONFIG, §4.6): plugin-owned TOML — espeak data path,
// default voice/lang, optional gap/punctuation/capitals. voicegod never parses
// it. See config.go for the schema and espeak.example.toml for an example.
//
// INSTALL / BUILD:
//
//	# stub backend (CI / no libespeak):
//	go build -o voicego-engine-espeak ./cmd/voicego-engine-espeak
//	# real backend (needs libespeak-dev):
//	go build -tags espeak_real -o voicego-engine-espeak ./cmd/voicego-engine-espeak
//	# install (primary search path, then /usr/local):
//	install -m0755 voicego-engine-espeak /usr/libexec/voicego/
//
// CGO justification: classic libespeak is a C TTS implementation with no pure-Go
// equivalent. Its native API is process-global, which is why the impl imposes
// one-instance-per-process and a single serializer goroutine. The CGO lives ONLY
// under the espeak_real tag.
package main
