// Command voicego-engine-espeak is the standalone, out-of-process CLASSIC
// espeak engine plugin for voicego v2 (SPEC_V2 §4, §8) — classic eSpeak 1.48
// via the external static C ABI wrapper (libespeak_tts.a), NOT libespeak-ng.
// It is a hashicorp/go-plugin gRPC EngineService server built on
// pkg/sdk/engine, spoken to by voicegod over the frozen engine.proto contract.
//
// Because classic eSpeak and eSpeak NG export the same C symbols, each engine
// runs in its own process and voicegod links no TTS library at all. This
// plugin's real build links the pinned external engine wrapper static library
// (include/espeak_tts.h, libespeak_tts.a) from Ravino/voicego-engine-espeak;
// it bundles no libespeak.so.1, libstdc++ or other shared runtime library.
//
// ARCHITECTURE — backend split:
//
//   - engine.go holds shared constants; engine_native.go (//go:build linux &&
//     espeak_real && cgo) implements the SDK EngineService over the C ABI
//     wrapper in native.go (cgo callbacks, cancel, marks, error mapping).
//   - The external C ABI wrapper owns the libespeak-global state, SSIP/prosody
//     mapping, SSML/markup, cancel and PCM callback buffering. native.go bridges
//     its PCM and mark callbacks to the SDK Sink via cgo.Handle values.
//   - The default build (no espeak_real tag) is a pure-Go stub backend
//     (backend.go, backend_stub.go, engine_legacy.go) so the binary builds and
//     tests in CI without native eSpeak inputs; real-hw uses `-tags espeak_real`
//     with normalized engine inputs.
//
// HARD INVARIANT: only this plugin binary links the eSpeak implementation;
// voicegod links no TTS library — subprocess isolation. `make verify-ldd`
// enforces the daemon invariant.
//
// CONCURRENCY: the classic library is process-global (Reentrant=false,
// SharingMode=SHARED). espeakEngine tracks active utterance tokens in the Go
// layer, maps Cancel(false/unknown/finished) to false, and cancels the active
// C stream when the request context ends or Cancel("") is called.
//
// CONFIG (VOICEGO_PLUGIN_CONFIG, §4.6): plugin-owned TOML — classic espeak data
// path, default voice/lang, optional gap/punctuation/capitals. voicegod never
// parses it. See config.go for the schema and espeak.example.toml for an
// example. The catalog `espeak-data` asset is installed under voice_data_path.
//
// INSTALL / BUILD:
//
//	# stub backend (CI / no native eSpeak input):
//	go build -o voicego-engine-espeak ./cmd/voicego-engine-espeak
//	# real backend from a normalized engine release input:
//	ESPEAK_ENGINE_DIR=/path/to/engine cmd/voicego-engine-espeak/build_native.sh
//	python3 cmd/voicego-engine-espeak/build_bundle.py --engine-dir DIR
//	# frozen legacy pre-1.1 bundle helpers remain in build_bundle_legacy.py and
//	# scripts/build_espeak_plugin_bundle.py for older published versions.
//
// CGO justification: classic eSpeak is a C TTS implementation with no pure-Go
// equivalent. Its native API is process-global, which is why the impl imposes
// one-instance-per-process and explicit cancellation tracking. The CGO lives
// ONLY under the espeak_real tag.
package main
