// Command voicego-engine-kadet serves the Kadet Russian/Ukrainian speech
// engine through the VoiceGo engine-plugin contract.
//
// The engine is an independent clean-room streaming allophone synthesizer
// whose synthesis and voice-pack code lives outside the voicego tree (built
// here as a Rust staticlib and reached through a stable C ABI in native.go).
// This Go binary is the only integration layer: it owns the go-plugin/gRPC
// surface, config, catalogue discovery, SSIP wire-scale parameter mapping,
// cancellation and logging.
//
// Build modes:
//
//   - Default (stub): `go build ./cmd/voicego-engine-kadet` compiles with the
//     stub backend (no cgo, no Rust library, no voice packs). It produces a
//     deterministic synthetic tone with the same catalogue id and sample rate
//     and exists so CI and `make gate` exercise the full plugin wrapper. It is
//     NOT speech; never use a default build for real users.
//   - Real: `go build -tags kadet_real ./cmd/voicego-engine-kadet` (Linux and
//     cgo) links the engine's staticlib (libkadet_tts.a) and streams real PCM
//     from an installed voice pack.
//
// Catalogue and voice packs:
//
//   - Voices are discovered from pack directories (<voices_dir>/<pack>/ with
//     meta.tsv, pack.json and units.pcm); the plugin ships no voice data and
//     no engine binary.
//   - The reference voice is `egor` at 22050 Hz mono S16LE; the pack's own
//     meta.tsv sample rate is reported per voice and stamped on every chunk.
//   - If no packs are installed the plugin still starts with an empty voice
//     catalogue and Validate returns an actionable failure naming voices_dir.
//
// Capabilities: cancel (context + thread-safe stream cancel), streaming
// chunks, rate/pitch/volume mapping, dictionaries and the complete C ABI
// option set (lang, variant, punctuation level, number size, abbreviations,
// single-letter prepositions, word/comma/dot pauses) are config-level
// controls. SSML, index marks, progress, per-request punctuation, spelling,
// voice-type and pitch-range are not (advertised false; the host strips SSML
// and ignores unsupported advisory knobs).
//
// The engine streams PCM naturally as soon as chunks are finalized; early
// streaming is enabled by default (`early_stream = true`, chunk_samples 1024).
//
// Wire mapping (SSIP -100..100, 0 = default; see params.go):
//   - rate:   -100 -> 0.5x, 0 -> 1.0x, +100 -> 2.5x speed factor
//   - pitch:  -100 -> 0.8x, 0 -> 1.0x, +100 -> 1.2x pitch factor
//   - volume: -100 -> 0.0, 0 -> 1.0, +100 -> 2.0 linear factor
//
// Factors are converted to the engine's 0..100 grid as documented in the
// engine C ABI (speed = round(rate*50), pitch = round(50+(factor-1)*250),
// volume = round(factor*100)), clamped to [0, 100].
//
// HARD INVARIANT: voicegod links no TTS library; only this plugin binary links
// the engine staticlib (CGO lives only in native.go under kadet_real).
package main
