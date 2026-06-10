// Command voicego-engine-espeak-ng is the standalone, out-of-process espeak-ng
// engine plugin for voicego v2 (SPEC_V2 §4, §8). It is a hashicorp/go-plugin
// gRPC EngineService server built on pkg/sdk/engine, spoken to by voicegod over
// the frozen engine.proto contract. It is the FIRST real (non-stub) engine on
// the v2 architecture and the baseline pattern the other engines follow.
//
// ARCHITECTURE — backend split (the established voicego CI pattern):
//
//   - The EngineService impl (espeakEngine, in engine.go) is BACKEND-AGNOSTIC.
//     It implements enginesdk.Engine and owns the serializer goroutine that
//     serialises synthesis (libespeak-ng is process-global, Reentrant=false).
//   - backend.go declares the narrow FFI seam (backend / synthHandle). The real
//     libespeak-ng backend (backend_real.go, //go:build espeak_ng_real) drives
//     libespeak-ng via cgo; the default backend (backend_stub.go, no tag) is a
//     pure-Go deterministic PCM source (low sine at the espeak-ng native rate)
//     so the binary builds + tests in CI WITHOUT libespeak-ng-dev.
//   - CI builds + tests the STUB backend. Real-hw uses `-tags espeak_ng_real`.
//
// HARD INVARIANT: this plugin binary is the ONLY thing in the voicego tree that
// links libespeak-ng. voicegod's main links NO TTS library — subprocess
// isolation. The classic-espeak vs espeak-ng symbol-collision problem (which
// forced a build mutex in the Phase-4 monolith) is DISSOLVED by that isolation:
// this binary simply links -lespeak-ng under the real tag.
//
// CONCURRENCY: the SDK's Adapt() does NOT serialise concurrent Synthesize RPCs
// (the host serialises a non-reentrant engine, but this PROCESS may still see
// concurrent streams for different triples). libespeak-ng is process-global, so
// espeakEngine serialises synthesis itself via a single serializer goroutine
// that owns the global handle for the engine's lifetime (the Phase-2/Phase-4
// "serializer owns the handle" pattern). The synth callback runs on espeak-ng's
// worker thread → a per-request C SPSC ringbuffer bridges it to the Synthesize
// goroutine, which drains it and pushes each batch to the SDK Sink. Backpressure
// (not drop): the SDK Sink forwards each chunk on the gRPC stream, whose Send
// blocks under HTTP/2 flow control; that backpressure propagates back through
// the ringbuffer's blocking write to pace espeak-ng's faster-than-realtime
// worker to the consumer's drain rate. INDEX MARKs (espeakEVENT_MARK) ride the
// same bridge and surface as AudioChunk IndexMark events in causal order.
//
// CONFIG (VOICEGO_PLUGIN_CONFIG, §4.6): plugin-owned TOML — espeak-ng data path,
// default voice/lang, optional gap/punctuation/capitals. voicegod never parses
// it. See config.go for the schema and espeak-ng.example.toml for an example.
//
// INSTALL / BUILD:
//
//	# stub backend (CI / no libespeak-ng):
//	go build -o voicego-engine-espeak-ng ./cmd/voicego-engine-espeak-ng
//	# real backend (needs libespeak-ng-dev):
//	go build -tags espeak_ng_real -o voicego-engine-espeak-ng ./cmd/voicego-engine-espeak-ng
//	# install (primary search path, then /usr/local):
//	install -m0755 voicego-engine-espeak-ng /usr/libexec/voicego/
//
// CGO justification: libespeak-ng is the canonical C TTS implementation for the
// espeak-ng voice set; there is no pure-Go reimplementation. Its native API is
// process-global, which is why the impl imposes one-instance-per-process and a
// single serializer goroutine. The CGO lives ONLY under the espeak_ng_real tag.
package main
