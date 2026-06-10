// Command voicego-engine-rhvoice is the standalone, out-of-process RHVoice
// engine plugin for voicego v2 (SPEC_V2 §4, §8). It is a hashicorp/go-plugin
// gRPC EngineService server built on pkg/sdk/engine, spoken to by voicegod over
// the frozen engine.proto contract. It is the SECOND real (non-stub) engine on
// the v2 architecture, structurally MIRRORING the 4.7 espeak-ng plugin
// (cmd/voicego-engine-espeak-ng) — same serializer/consumer topology, same
// backend stub/real split, same synth→ringbuffer→gRPC bridge with backpressure,
// same generation-guarded cancel, same plugin-owned TOML config.
//
// PURPOSE BEYOND MIGRATION — Variant C in practice: RHVoice emits a NATIVE
// 24000 Hz, distinct from espeak-ng's 22050 Hz. Running BOTH plugins through ONE
// StreamConfigurable sink (each AudioChunk stamped with its true per-stream
// rate) is the headline proof that the v2 dispatcher/sink plumbing accepts
// heterogeneous sample rates into one sink without a PCM-format mismatch. The
// real ALSA libsamplerate front-stage AUDIO-QUALITY validation of 24000-into-
// 48000 is a separate 4.14 listening item (CI has no device).
//
// ARCHITECTURE — backend split (the established voicego CI pattern):
//
//   - The EngineService impl (rhvoiceEngine, in engine.go) is BACKEND-AGNOSTIC.
//     It implements enginesdk.Engine and owns the serializer goroutine that
//     serialises synthesis (RHVoice_speak was not proven concurrent-safe on one
//     engine, so Reentrant=false, SharingShared — same stance as espeak-ng).
//   - backend.go declares the narrow FFI seam (backend / synthHandle). The real
//     librhvoice backend (backend_real.go, //go:build rhvoice_real) drives
//     librhvoice via cgo; the default backend (backend_stub.go, no tag) is a
//     pure-Go deterministic PCM source (low sine at 24000 Hz — the STUB ALSO
//     emits at 24000 so CI exercises the heterogeneous-rate path WITHOUT
//     librhvoice).
//   - CI builds + tests the STUB backend. Real-hw uses `-tags rhvoice_real`.
//
// NATIVE-RATE DISCOVERY (the Variant C hinge): RHVoice reports its synthesis
// rate via the set_sample_rate callback (RHVoice_callbacks). The real backend
// records that reported rate into the per-request ringbuffer ctx; the engine
// reads it back and stamps EVERY AudioChunk with the reported rate (§2.1) rather
// than hardcoding 24000 — different voices CAN report a different rate. The stub
// reports a constant 24000.
//
// HARD INVARIANT: this plugin binary is the ONLY thing in the voicego tree that
// links librhvoice. voicegod's main links NO TTS library — subprocess isolation.
// librhvoice exports no espeak_* symbols, so this binary can be linked alongside
// the espeak-ng plugin in separate processes with zero collision; even within a
// single process the vendored ringbuffer uses an rh-prefixed symbol set distinct
// from the espeak-ng ringbuffer.
//
// CONCURRENCY: the SDK's Adapt() does NOT serialise concurrent Synthesize RPCs
// (the host serialises a non-reentrant engine across triples, but this PROCESS
// may still see concurrent streams). RHVoice is process-shared per engine, so
// rhvoiceEngine serialises synthesis itself via a single serializer goroutine
// that owns the engine handle for its lifetime. RHVoice_speak runs on a
// LockOSThread-pinned worker goroutine; its play_speech callback copies PCM into
// a per-request C SPSC ringbuffer; the Synthesize goroutine drains it and pushes
// each batch to the SDK Sink. Backpressure (not drop): the SDK Sink forwards
// each chunk on the gRPC stream, whose Send blocks under HTTP/2 flow control;
// that backpressure propagates back through the ringbuffer's blocking write to
// pace RHVoice's faster-than-realtime synthesis. INDEX MARKs (process_mark) ride
// the same bridge and surface as AudioChunk IndexMark events in causal order.
//
// CONFIG (VOICEGO_PLUGIN_CONFIG, §4.6): plugin-owned TOML — RHVoice data path,
// default voice/language, punctuation/capitals. voicegod never parses it. See
// config.go for the schema and rhvoice.example.toml for an example.
//
// INSTALL / BUILD:
//
//	# stub backend (CI / no librhvoice):
//	go build -o voicego-engine-rhvoice ./cmd/voicego-engine-rhvoice
//	# real backend (needs librhvoice-dev):
//	go build -tags rhvoice_real -o voicego-engine-rhvoice ./cmd/voicego-engine-rhvoice
//	# install (primary search path):
//	install -m0755 voicego-engine-rhvoice /usr/libexec/voicego/
//
// CGO justification: librhvoice is the only implementation of the RHVoice voice
// set (notably the high-quality Russian voices); there is no pure-Go
// reimplementation. Its native API delivers int16 PCM through a per-engine
// play_speech callback. The CGO lives ONLY under the rhvoice_real tag.
package main
