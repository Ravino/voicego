// Command voicego-engine-lumen serves the Lumen-family Russian speech
// engine through the VoiceGo engine-plugin contract.
//
// The synthesis core lives outside the voicego tree and is reached through a
// stable C ABI (dist/include/lumen_tts.h) in native.go. This Go binary is
// the integration layer: it owns the go-plugin/gRPC surface, config, catalogue
// discovery, SSIP wire-scale parameter mapping, cancellation and logging.
//
// Build modes:
//
//   - Default (stub): `go build ./cmd/voicego-engine-lumen` compiles with
//     the stub backend (no cgo, no Rust library, no voice packs). It produces
//     a deterministic synthetic tone with the same catalogue ids and sample
//     rates and exists so CI and `make gate` exercise the full plugin wrapper.
//     It is NOT speech; never use a default build for real users.
//   - Real: `go build -tags lumen_real ./cmd/voicego-engine-lumen`
//     (Linux and cgo) links the engine staticlib (liblumen_tts.a) and
//     streams real PCM from installed voice packs.
//
// Catalogue and voice packs:
//
//   - Voices are discovered from directories containing manifest.json,
//     index.bin and corpus.pcm under voices_dir (embedded frontends yar,
//     kira, mila plus *_premium packs when installed); the plugin ships no
//     voice data and no engine binary.
//   - Native PCM is 22050 Hz mono S16LE by default; setting config
//     `output_rate = 48000` negotiates 48 kHz output and reports that rate on
//     every voice and chunk. Output is raw (not peak-normalized) unless
//     config `normalize = true`; volume is applied through the engine's
//     linear gain flag. Style/DSP parameters (tone, formant shift, EQ,
//     breathiness, dsp_smooth, duration_scale), engine scheduling knobs and
//     dictionary overlays are config-level controls passed to the C ABI.
//   - If no packs are installed the plugin still starts with an empty voice
//     catalogue and Validate returns an actionable failure naming voices_dir.
//
// Capabilities: cancel (context + atomic stream cancel), streaming chunks,
// linear volume gain, rate and pitch mapping and timbre presets are
// supported. SSML, index marks, progress, punctuation, spelling, voice-type
// and pitch-range are not (advertised false; the host strips SSML and ignores
// unsupported advisory knobs).
//
// Wire mapping (SSIP -100..100, 0 = default; see params.go):
//   - rate:   -100 → 0.5x, 0 → 1.0x, +100 → 2.5x (symmetric linear multiplier;
//     engine accepts [0.25, 8], 1.0 is natural pace)
//   - pitch:  ±100 → ±6 semitones (linear pitch_semitones offset; engine
//     accepts ±12)
//   - volume: -100 → 0.0 (mute), 0 → 1.0, +100 → 2.0 linear output gain with
//     VOLUME_SET set so 0 mutes; engine soft ceiling avoids hard clipping
//
// Presets (default_preset / voice_presets) select the engine's canonical
// timbre presets (neutral, warm, bright, soft, young, deep, radio, resonant,
// whisper, velvet, warmbreath, softlow); the engine aliases none/default,
// youthful, smooth, warm+breath/-breath/_breath and soft+low/-low/_low are
// normalized to these canonical names. `dict_dir`/`dict_path` accepts a
// .dict/.txt file, a directory or a ':'-separated list passed to params.dict_dir.
//
// HARD INVARIANT: voicegod links no TTS library; only this plugin binary links
// the engine staticlib (CGO lives only in native.go under lumen_real).
package main
