// Command voicego-engine-piper-streaming is the separate streaming Piper/VITS
// engine plugin for voicego (ADR-0020). It speaks the frozen engine.proto
// contract through pkg/sdk/engine, exactly like the other engine plugins, but
// synthesizes from a split VITS bundle: encoder.onnx produces the latent z,
// and decoder.onnx converts latent frames (hop 256) to PCM in adaptive
// windows.
//
// STREAMING MODEL.
//
// Encoded utterances whose duration is at most 1.0 s are decoded in one
// whole-graph decoder call (no window seams). Longer utterances use the
// libpiper-derived duration-based hybrid scheduler (context 12 frames, first
// window 32 frames, then 24..256 new frames sized from measured decoder
// speed and buffered audio with a 0.5 s share). Each decoder window is
// decoded with leading/trailing context and only its new frames are emitted.
// S16LE mono PCM is written to the SDK sink in ~20 ms slices so cancellation
// and sink backpressure stay responsive. The internal hybrid threshold
// defaults to 1.0 s and is guard-railed to [0.8, 1.5] s (scheduler.go).
//
// PHONEMIZATION.
//
// Text is SSML-stripped when requested, sanitized (tags/entities/control
// characters removed; a trailing exact ".." gets one appended space to avoid
// eSpeak's cross-utterance clause leak), then phonemized by directly linked
// eSpeak NG using the pinned espeak_TextToPhonemesWithTerminator backport
// (scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch). The
// Phase 0 sentence/clause join rule is reproduced in phonemizer.go and mapped
// through the sidecar phoneme_id_map/tokens.txt. eSpeak process-global state
// is protected by a mutex; data directories switch by terminate + re-init.
//
// BUILD TAGS AND HARD INVARIANT.
//
// The real backend is built with `-tags piper_streaming_real` and links
// libonnxruntime.so plus libespeak-ng.so.1 (see scripts/build_piper_streaming_native.sh
// and build_bundle.py). Without the tag a pure-Go stub backend produces
// deterministic synthetic audio so `make build` and `make gate` work on hosts
// without native libraries. Native TTS libraries are linked only into this
// engine plugin binary, never into voicegod; verify with `make verify-ldd`.
//
// CONFIGURATION.
//
// The plugin reads its own TOML from VOICEGO_PLUGIN_CONFIG (see
// piper-streaming.example.toml): models_path, default_voice, default_language,
// num_threads, load and preload_voices. load defaults to "eager" (preloads the
// configured default voice or first catalogue voice at init; preload failures
// are non-fatal); load = "lazy" opens no ONNX sessions before the first SPEAK.
// The host plugin manifest also defaults engine load to eager, so a fresh
// install is spawned and warmed at daemon boot and does not skip sink prewarm.
// Startup scans models_path for split bundles, validates sidecar/tokens/
// split.json checksums (including encoder/decoder SHA-256) and scheduler
// budget, and fails closed when no valid bundle exists.
package main
