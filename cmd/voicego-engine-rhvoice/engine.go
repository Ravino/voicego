package main

import "time"

// engineName is the engine id advertised in EngineInfo.name. MUST equal the
// <name> in the binary "voicego-engine-<name>" (SPEC_V2 §4.1) — the host rejects
// a mismatch.
const engineName = "rhvoice"

// pluginVersion is the semver of this plugin BINARY.
const pluginVersion = "1.1.0"

// defaultSampleRate is the rate advertised in EngineInfo/the catalogue BEFORE a
// synth's set_sample_rate callback reports the real rate. RHVoice emits 24000 Hz
// on Debian 13 (the Phase-4 STEP-0 probe; voice data ships 24000 model dirs).
// The PER-CHUNK rate (synthHandle.sampleRate, from set_sample_rate) is
// authoritative on the wire (§2.1) and overrides this on every PCM chunk — so
// hardcoding it here only sets the default-format/catalogue advertisement, NOT
// the streamed rate. This is the Variant C hinge: distinct from espeak-ng's
// 22050, both through one sink.
const defaultSampleRate = 24000

// consumerPoll is the cadence at which the legacy stub consumer polls its
// in-memory ringbuffer when momentarily empty. Kept for the stub build.
const consumerPoll = 100 * time.Microsecond
