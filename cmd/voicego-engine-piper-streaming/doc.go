// Command voicego-engine-piper-streaming is the separate streaming Piper/VITS
// engine plugin for voicego (ADR-0020, ADR-0024 Phase 4). It speaks the frozen
// engine.proto contract through pkg/sdk/engine, exactly like the other engine
// plugins.
//
// EXTERNAL C ABI WRAPPER.
//
// Since plugin 1.1.0 the synthesis backend is the pinned external static C ABI
// v1 wrapper from Ravino/voicego-engine-piper-streaming v0.1.0
// (include/piper_streaming_tts.h, libpiper_streaming_tts.a plus the declared
// runtime libraries libespeak-ng.so.1, libonnxruntime.so, libstdc++.so.6 and
// libgcc_s.so.1 staged under the bundle's lib/). The wrapper owns split-model
// discovery, the voice catalogue, encoder/decoder streaming, the adaptive
// window scheduler (whole-graph decode <= 1.0 s, otherwise 12-frame context
// with a first window of 32 frames and 24..256 new frames sized from decoder
// speed and buffered audio), sanitization, wire-parameter mapping, eSpeak NG
// phonemization, the voice LRU/preload policy, cold-load grace and
// cancellation. This Go package owns the gRPC lifecycle, request/utterance
// tracking, PCM callback chunking into the SDK sink (~20 ms S16LE slices),
// error/status mapping and shutdown. Model weights are supplied separately as
// catalog data assets or user bundles under models_path.
//
// BUILD TAGS AND HARD INVARIANT.
//
// The native backend is built with `-tags piper_streaming_real` (plus cgo) and
// links the staticlib and its private runtime libraries (see build_native.sh,
// build_bundle.py and scripts/build_native_bundles_container.sh). Without the
// tag a pure-Go stub backend produces deterministic synthetic audio so
// `make build` and `make gate` work on hosts without native libraries. Native
// TTS libraries are linked only into this engine plugin binary, never into
// voicegod; verify with `make verify-ldd`.
//
// CONFIGURATION.
//
// The plugin reads its own TOML from VOICEGO_PLUGIN_CONFIG (see
// piper-streaming.example.toml): models_path, default_voice, default_language,
// num_threads, load and preload_voices. load defaults to "eager" (preloads the
// configured default voice or first catalogue voice at init; preload failures
// are non-fatal); load = "lazy" opens no model sessions before the first SPEAK.
// The host plugin manifest also defaults engine load to eager, so a fresh
// install is spawned and warmed at daemon boot and does not skip sink prewarm.
// Startup fails closed when models_path has no valid qualified bundle, when
// default_voice is unknown, or when the wrapper rejects the model path.
//
// The pre-1.1.0 in-repo cgo/ONNX Runtime/eSpeak implementation, source build
// script, split pipeline and legacy manifest recipe were removed in ADR-0024
// Phase 5; older published bundles remain installable from the immutable
// catalog. See docs/ENGINES.md.
package main
