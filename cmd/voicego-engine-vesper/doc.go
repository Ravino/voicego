// Command voicego-engine-vesper serves the Vesper-format Russian speech engine
// through the VoiceGo engine-plugin contract.
//
// The synthesis core lives outside the voicego tree and is reached through a
// stable C ABI (dist/include/vesper_tts.h) in native.go. This Go binary is the
// integration layer: it owns the go-plugin/gRPC surface, config, catalogue
// discovery, SSIP wire-scale parameter mapping, cancellation and logging.
//
// Build modes:
//
//   - Default (stub): `go build ./cmd/voicego-engine-vesper` compiles with the
//     stub backend (no cgo, no Rust library, no voice packs). It produces a
//     deterministic synthetic tone with the same catalogue ids and sample rate
//     and exists so CI and `make gate` exercise the full plugin wrapper. It is
//     NOT speech; never use a default build for real users.
//   - Real: `go build -tags vesper_real ./cmd/voicego-engine-vesper` (Linux and
//     cgo) links the engine staticlib (libvesper_tts.a) and streams real PCM
//     from installed VSPK1 voice banks.
//
// Catalogue and voice packs:
//
//   - Voices are discovered from flat `<voices_dir>/*.vspk` VSPK1 banks;
//     the plugin ships no voice data and no engine binary. Stage the canonical
//     banks (`mark.vspk`, `taya.vspk`) rather than
//     pointing at an experimental working directory containing *_all, *_ctx or
//     *_sel* variants.
//   - Native PCM is 22050 Hz mono S16LE; that rate is reported per voice and
//     stamped on every chunk.
//   - If no banks are installed the plugin still starts with an empty voice
//     catalogue and Validate returns an actionable failure naming voices_dir.
//
// Capabilities: cancel (context + atomic stream cancel), streaming chunks,
// linear volume gain, real TD-PSOLA rate scaling, pitch, config-level tone,
// native timbre personas, breath and formant_scale (global and per-voice
// config tables), dictionary overlays and backend selection are supported.
// SSML, index marks, progress, punctuation, spelling, voice-type and
// pitch-range are not (advertised false; the host strips SSML and ignores
// unsupported advisory knobs). SSIP has no tone/persona/breath wire fields;
// those timbre controls are configured in the engine TOML and passed to the
// engine's params.persona/.tone/.breath/.formant_scale.
//
// Wire mapping (SSIP -100..100, 0 = default; see params.go):
//   - rate:   -100 → 0.5x, -50 → 0.75x, 0 → 1.0x, +50 → 2.5x, +100 → 4.0x
//     (external 0..100 with 50=neutral converts via wire=(value-50)*2)
//   - pitch:  ±100 → ±6 semitones (linear; duration preserved)
//   - volume: -100 → 0.0 (mute), 0 → 1.0, +100 → 2.0 linear output gain
//   - tone:   config-level spectral tilt in [-1, 1] (0 neutral; no SSIP field)
//
// Optional dict_dir (directory layer) and dict_path (colon-separated
// files/directories, loaded after dict_dir) config values are passed to the
// engine's params; empty fields use VESPER_DICT_DIR / VESPER_DICT_PATH env.
//
// The native backend renders the whole utterance before emitting PCM chunks,
// so cancellation during that render is observed when rendering finishes (the
// stream then returns CANCELLED without emitting audio) and between chunks.
//
// HARD INVARIANT: voicegod links no TTS library; only this plugin binary links
// the engine staticlib (CGO lives only in native.go under vesper_real).
package main
