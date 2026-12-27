// Command voicego-engine-granit serves the Granit Russian speech engine
// through the VoiceGo engine-plugin contract.
//
// The engine is a clean-room, dependency-free Russian TTS core whose synthesis
// and voice-pack code lives outside the voicego tree (built here as a Rust
// staticlib and reached through a stable C ABI in native.go). This Go binary
// is the only integration layer: it owns the go-plugin/gRPC surface, config,
// catalogue discovery, SSIP wire-scale parameter mapping, cancellation and
// logging.
//
// Build modes:
//
//   - Default (stub): `go build ./cmd/voicego-engine-granit` compiles with
//     the stub backend (no cgo, no Rust library, no voice packs). It produces
//     a deterministic synthetic tone with the same catalogue ids and sample
//     rates and exists so CI and `make gate` exercise the full plugin wrapper.
//     It is NOT speech; never use a default build for real users.
//   - Real: `go build -tags granit_real ./cmd/voicego-engine-granit` (Linux
//     and cgo) links the engine's staticlib (libgranit_tts.a) and streams real
//     PCM from installed voice packs.
//
// Catalogue and voice packs:
//
//   - Voices are discovered from pack directories (<voices_dir>/<pack>/pack.ini
//     and voice.vgv); the plugin ships no voice data and no engine binary.
//   - Default sample rate is 16000 Hz mono S16LE; the 11 kHz pack reports its
//     native 11025 Hz (the host resamples per-chunk; Variant C).
//   - If no packs are installed the plugin still starts with an empty voice
//     catalogue and Validate returns an actionable failure naming voices_dir.
//
// Capabilities: cancel (context + backend cancel flag), streaming chunks,
// linear volume gain and pitch/rate mapping are supported. SSML, index marks,
// punctuation, spelling, voice-type and pitch-range are not (advertised false;
// the host strips SSML and ignores unsupported advisory knobs).
//
// Wire mapping (SSIP -100..100, 0 = default; see params.go):
//   - rate:   -100 → 0.5x, 0 → 1.0x, +100 → 2.5x (symmetric linear multiplier)
//   - pitch:  ±100 → ±6 semitones relative to the selected preset (0 = preset
//     coupling in effect, i.e. no explicit pitch)
//   - volume: -100 → 0.0 (mute), 0 → 1.0, +100 → 2.0 linear output gain
//
// Presets (default_preset / voice_presets) select the engine's timbre presets
// (neutral, warm, bright, deep, soft, open, young, older, breath, whisper,
// female) without modifying synthesis; the configured preset is applied
// through the engine's own preset API.
//
// HARD INVARIANT: voicegod links no TTS library; only this plugin binary links
// the engine staticlib (CGO lives only in native.go under granit_real).
package main
