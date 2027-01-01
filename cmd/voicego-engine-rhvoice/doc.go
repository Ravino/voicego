// Command voicego-engine-rhvoice is the standalone, out-of-process RHVoice
// engine plugin for voicego v2 (SPEC_V2 §4, §8). It is a hashicorp/go-plugin
// gRPC EngineService server built on pkg/sdk/engine, spoken to by voicegod over
// the frozen engine.proto contract.
//
// Since 1.1.0 the plugin is a thin wrapper over the external RHVoice C ABI
// static library (ADR-0024): it links the pinned `libRHVoice_tts.a` and the
// release's `include/rhvoice_tts.h` through cgo, and the upstream release
// resolver supplies those normalized inputs. The wrapper owns the cgo bridge
// (native.go), the engine session/serialization (engine_native.go) and the
// voice-pack catalogue; RHVoice voice data (languages/ and voices/) is a
// separate catalog data asset installed under `data_path` and is never
// bundled in the plugin archive.
//
// The default build (no rhvoice_real tag) compiles the pure-Go deterministic
// stub backend (engine_legacy.go, backend.go, backend_stub.go) so CI and
// compiler-less hosts can test the engine service without a staticlib. The
// real backend is built with `-tags rhvoice_real` and requires Linux, cgo
// and the normalized engine inputs; `build_bundle.py` and
// `build_native.sh` produce the signed release bundle.
//
// HARD INVARIANT: this plugin binary is the only thing in the voicego tree
// that links the RHVoice library. voicegod's main links no TTS library —
// subprocess isolation.
//
// CONCURRENCY: the SDK does not serialise concurrent Synthesize RPCs, and
// RHVoice_TTS synthesis is process-shared per engine. rhvoiceEngine keeps the
// native engine handle for its lifetime and serialises synthesis; cancellation
// signals the C ABI stream and is observed by the PCM callback. INDEX MARKs
// ride the same callback bridge and surface as AudioChunk IndexMark events in
// causal order.
//
// CONFIG (VOICEGO_PLUGIN_CONFIG, §4.6): plugin-owned TOML — RHVoice data path,
// default voice/language, punctuation/capitals. voicegod never parses it. See
// config.go for the schema and rhvoice.example.toml for an example.
//
// INSTALL / BUILD:
//
//	# stub backend (CI / no staticlib):
//	go build -o voicego-engine-rhvoice ./cmd/voicego-engine-rhvoice
//	# native staticlib build (normalized engine inputs from the resolver):
//	go build -tags rhvoice_real -o voicego-engine-rhvoice ./cmd/voicego-engine-rhvoice
//	# helper scripts:
//	cmd/voicego-engine-rhvoice/build_native.sh --engine-dir DIR --arch amd64
//	python3 cmd/voicego-engine-rhvoice/build_bundle.py --engine-dir DIR --arch amd64
//
// CGO justification: RHVoice is the only implementation of the RHVoice voice
// set (notably the high-quality Russian voices); there is no pure-Go
// reimplementation. Its C ABI delivers int16 PCM and index marks through
// callbacks. The CGO lives ONLY under the rhvoice_real build tag.
package main
