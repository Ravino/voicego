package main

import "time"

// engineName is the engine id advertised in EngineInfo.name. MUST equal the
// <name> in the binary "voicego-engine-<name>" (SPEC_V2 §4.1) — the host rejects
// a mismatch.
const engineName = "piper"

// pluginVersion is the semver of this plugin BINARY.
const pluginVersion = "1.2.0"

// shutdownWait is the deadline the engine gives in-flight work on Shutdown.
const shutdownWait = 5 * time.Second

// queuePurgeWindow (K) is the live-tail width preserved on dequeue by the
// legacy Go serializer (stub build); the native wrapper implements the same
// policy in C++.
const queuePurgeWindow int64 = 2

// catalogueFallbackRate is the sample-rate stamp the catalogue advertises for
// a bundle whose .onnx.json sidecar lacks a sample_rate hint.
const catalogueFallbackRate uint32 = 16000
