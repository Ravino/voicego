// Command voicego-engine-largo serves the Largo Russian speech engine through
// the VoiceGo engine-plugin contract.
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
//   - Default (stub): `go build ./cmd/voicego-engine-largo` compiles with the
//     stub backend (no cgo, no Rust library, no voice packs). It produces a
//     deterministic synthetic tone with the same catalogue ids and sample rate
//     and exists so CI and `make gate` exercise the full plugin wrapper. It is
//     NOT speech; never use a default build for real users.
//   - Real: `go build -tags largo_real ./cmd/voicego-engine-largo` (Linux and
//     cgo) links the engine's staticlib (liblargo_tts.a) and streams real PCM
//     from installed voice packs.
//
// Catalogue and voice packs:
//
//   - Voices are discovered from .lgp (LGP1) voice packs under voices_dir:
//     flat `<voices_dir>/<id>.lgp` or the catalog data layout
//     `<voices_dir>/<id>/<id>.lgp`. The plugin ships no voice data and no
//     engine binary.
//   - The reference voices are `lina` (female, default) and `dan` (male) at
//     44000 Hz mono S16LE; each pack's own sample rate is reported per voice
//     and stamped on every chunk.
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
//   - rate:   -100 → 0.5x, -50 → 0.75x, 0 → 1.0x, +50 → 2.5x, +100 → 4.0x
//     (WSOLA duration ≈ 1/rate; native supports [0.4, 4.0])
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
// unless LARGO_DICT_DIR is set, which the engine itself applies on open).
//
// HARD INVARIANT: voicegod links no TTS library; only this plugin binary links
// the engine staticlib (CGO lives only in native.go under largo_real).
package main
