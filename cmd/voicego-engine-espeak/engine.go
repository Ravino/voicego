package main

import "time"

// engineName is the engine id advertised in EngineInfo.name. MUST equal the
// <name> in the binary "voicego-engine-<name>" (SPEC_V2 §4.1) — the host rejects
// a mismatch. This is "espeak" (classic), DISTINCT from "espeak-ng".
const engineName = "espeak"

// pluginVersion is the semver of this plugin BINARY.
const pluginVersion = "1.1.0"

// consumerPoll is the cadence at which the legacy stub consumer polls its
// in-memory ringbuffer when momentarily empty. Kept for the stub build.
const consumerPoll = 100 * time.Microsecond
