// Command voicego-engine-zarya serves the Zarya Russian speech engine
// through the VoiceGo engine-plugin contract.
//
// The engine is a clean-room, dependency-free Russian streaming unit-selection
// synthesizer whose synthesis and voice-pack code lives outside the voicego
// tree (built here as a Rust staticlib and reached through a stable C ABI in
// native.go). This Go binary is the only integration layer: it owns the
// go-plugin/gRPC surface, config, catalogue discovery, SSIP wire-scale
// parameter mapping, cancellation and logging.
//
// Build modes:
//
//   - Default (stub): `go build ./cmd/voicego-engine-zarya` compiles with the
//     stub backend (no cgo, no Rust library, no voice packs). It produces a
//     deterministic synthetic tone with the same catalogue id and sample rate
//     and exists so CI and `make gate` exercise the full plugin wrapper. It is
//     NOT speech; never use a default build for real users.
//   - Real: `go build -tags zarya_real ./cmd/voicego-engine-zarya` (Linux and
//     cgo) links the engine's staticlib (libzarya_tts.a) and streams real PCM
//     from an installed voice pack.
//
// Catalogue and voice packs:
//
//   - Voices are discovered from pack directories (<voices_dir>/<pack>/ with
//     meta.tsv, unitdb.dat and samples.pcm); the plugin ships no voice data and
//     no engine binary.
//   - The reference voice is `sonya` at 22050 Hz mono S16LE; the pack's own
//     meta.tsv sample rate is reported per voice and stamped on every chunk.
//   - If no packs are installed the plugin still starts with an empty voice
//     catalogue and Validate returns an actionable failure naming voices_dir.
//
// Capabilities: cancel (context + stream cancel flag), streaming chunks,
// rate/pitch/volume mapping, config-level timbre presets/personas and style
// overrides are supported. SSML, index marks, progress, punctuation, spelling,
// voice-type and pitch-range are not (advertised false; the host strips SSML
// and ignores unsupported advisory knobs). Timbre presets are config-level
// (`default_preset`, `[voice_presets]`): the 12 built-in presets and their
// engine aliases plus the optional style overrides (`pitch_semitones`,
// `formant_scale`, `eq_*_db`, `breath_db`, `pause_scale`) passed through the
// C ABI v1 params extension.
//
// Wire mapping (SSIP -100..100, 0 = default; see params.go):
//   - rate:   -100 → 0.5x, 0 → 1.0x, +100 → 2.5x (symmetric linear multiplier)
//   - pitch:  ±100 → ±6 semitones (0.707x..1.414x relative F0, 1.0 at 0)
//   - volume: -100 → 0.0 (mute), 0 → 1.0, +100 → 2.0 linear output gain
//
// Tone (the engine's spectral tilt, -1.0..1.0, 0.0 neutral) is a config-level
// engine control: `tone` and per-voice `[voice_tones]`; timbre presets and
// style overrides are also config-level because SSIP carries no such fields.
//
// Dictionaries: the engine has a built-in Russian dictionary; the plugin passes
// an optional overlay file or directory through params.dict_path (`dict_path`,
// or its `dict_dir` alias; defaults to the bundled dicts/ beside the binary
// unless ZARYA_DICT_DIR is set, which the engine itself applies on open).
//
// HARD INVARIANT: voicegod links no TTS library; only this plugin binary links
// the engine staticlib (CGO lives only in native.go under zarya_real).
package main
