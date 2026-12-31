// Command voicego-engine-tremola serves the Tremola Russian speech engine
// through the VoiceGo engine-plugin contract.
//
// The engine is an independent clean-room streaming allophone/waveform-bank
// synthesizer whose synthesis and voice-pack code lives outside the voicego
// tree (built here as a Rust staticlib and reached through a stable C ABI in
// native.go). This Go binary is the only integration layer: it owns the
// go-plugin/gRPC surface, config, catalogue discovery, SSIP wire-scale
// parameter mapping, cancellation and logging.
//
// Build modes:
//
//   - Default (stub): `go build ./cmd/voicego-engine-tremola` compiles with
//     the stub backend (no cgo, no Rust library, no voice packs). It produces
//     a deterministic synthetic tone with the same ten voice ids and sample
//     rate and exists so CI and `make gate` exercise the full plugin wrapper.
//     It is NOT speech; never use a default build for real users.
//   - Real: `go build -tags tremola_real ./cmd/voicego-engine-tremola` (Linux
//     and cgo) links the engine's staticlib (libtremola_tts.a) and streams
//     real PCM from an installed voice pack.
//
// Catalogue and voice packs:
//
//   - Voices are discovered from the installed Tremola pack (<data_path>/full
//     or <voices_dir> with pack.json, meta.tsv, voice.pcm, engine.json,
//     frontend_tables.json, builtin_banks.bin and dicts/). The plugin ships no
//     voice data and no engine binary.
//   - The reference pack carries ten Russian character voices at 22050 Hz
//     mono S16LE: diktor (default), petrovich, faraon, gremlin, kingkong,
//     mysh, elfy, titan, pyero, kapitan. Aliases from pack.json select the
//     same preset. The pack's sample rate is reported per voice and stamped
//     on every chunk.
//   - If no pack is installed the plugin still starts with an empty voice
//     catalogue and Validate returns an actionable failure naming the data
//     path.
//
// Capabilities: cancel (context + thread-safe stream cancel), streaming
// chunks, rate/pitch/volume/timbre/voice-preset/engine-path selection,
// dictionary path and the complete C ABI parameter set. SSML, index marks,
// progress, per-request punctuation, spelling, voice-type and pitch-range are
// not (advertised false; the host strips SSML and ignores unsupported
// advisory knobs). Text command blocks such as { Петрович }, { Тембр N },
// { Скорость N } and { Настройка N } are handled natively by the engine.
//
// The engine streams PCM clause-incrementally as soon as each clause is
// rendered; early streaming is enabled by default (`early_stream = true`,
// chunk_samples 1024).
//
// Wire mapping (SSIP -100..100, 0 = default; see params.go):
//   - rate:   -100 -> 0.5x, 0 -> 1.0x, +100 -> 2.5x speed factor
//   - pitch:  -100 -> 0.8x, 0 -> 1.0x, +100 -> 1.2x pitch factor
//   - volume: -100 -> 0.0, 0 -> 1.0, +100 -> 2.0 linear factor
//
// Factors are converted to the plugin's 0..100 grid (speed = rate*50, pitch =
// 50+(factor-1)*250, volume = factor*100), clamped to [0, 100], and to the C
// ABI's continuous rate (clamped [0.25, 4.0]), pitch (0..100) and volume
// (0..100).
//
// HARD INVARIANT: voicegod links no TTS library; only this plugin binary links
// the engine staticlib (CGO lives only in native.go under tremola_real).
package main
