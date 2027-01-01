// Command voicego-engine-piper is the standalone, out-of-process Piper / VITS
// engine plugin for voicego v2 (SPEC_V2 §4, §8). It is a hashicorp/go-plugin
// gRPC EngineService server built on pkg/sdk/engine, spoken to by voicegod over
// the frozen engine.proto contract.
//
// Since 1.2.0 the plugin is a thin wrapper over the external piper C ABI static
// library (ADR-0024): it links the pinned `libpiper_tts.a`, the release's
// `include/piper_tts.h`, and the declared runtime libraries staged under
// `lib/` (libsherpa-onnx-c-api.so, libsherpa-onnx-cxx-api.so,
// libonnxruntime.so, libstdc++.so.6, libgcc_s.so.1). The wrapper owns model
// discovery, the `<voice>.onnx.json` cards, sanitizer, SSIP-wire parameter
// mapping, voice resolution, LRU/preload, cold-load grace, per-sentence PCM
// callbacks and cancellation. Piper VITS models are catalog data assets
// installed under `models_path` and are never bundled in the plugin archive.
//
// The default build (no piper_real tag) compiles the pure-Go deterministic
// stub backend (engine_legacy.go, backend.go, backend_stub.go) so CI and
// compiler-less hosts can test the engine service without the staticlib. The
// real backend is built with `-tags piper_real` and requires Linux, cgo and the
// normalized engine inputs; `build_bundle.py` and `build_native.sh` produce the
// signed release bundle.
//
// HARD INVARIANT: this plugin binary is the only thing in the voicego tree
// that links the piper/sherpa-onnx/onnxruntime libraries. voicegod's main links
// no TTS library — subprocess isolation.
//
// CONFIG (VOICEGO_PLUGIN_CONFIG, §4.6): plugin-owned TOML — models path,
// default voice/language, threads, sentence batch, LRU cap, provider and
// preload list. voicegod never parses it. See config.go for the schema and
// piper.example.toml for an example.
//
// INSTALL / BUILD:
//
//	# stub backend (CI / no staticlib):
//	go build -o voicego-engine-piper ./cmd/voicego-engine-piper
//	# native staticlib build (normalized engine inputs from the resolver):
//	go build -tags piper_real -o voicego-engine-piper ./cmd/voicego-engine-piper
//	# helper scripts:
//	cmd/voicego-engine-piper/build_native.sh --engine-dir DIR --arch amd64
//	python3 cmd/voicego-engine-piper/build_bundle.py --engine-dir DIR --arch amd64
//
// CGO justification: piper is the VITS voice engine behind the Piper voice
// models; there is no pure-Go reimplementation. Its C ABI delivers int16 PCM
// through a callback. The CGO lives ONLY under the piper_real build tag.
package main
