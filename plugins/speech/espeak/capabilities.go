package espeak

import "voicego/internal/engine"

// defaultCaps is the static EngineCaps reported by the espeak engine
// per DESIGN_PHASE2.md §2.3. Vanilla espeak emits S16LE mono at
// exactly 22050 Hz; the engine is process-global so Reentrant=false.
//
// SharingMode is SharingShared because libespeak holds one set of
// voice data in process memory and switches voices via
// espeak_SetVoiceByName — no per-client state to clone.
var defaultCaps = engine.EngineCaps{
	SharingMode:  engine.SharingShared,
	Reentrant:    false,
	SampleRate:   22050,
	Channels:     1,
	SampleFormat: engine.FormatS16LE,
}

// defaultRingbufferCap is the per-request ringbuffer size in bytes.
// 8 KiB ≈ 4 K samples ≈ 93 ms of S16LE mono @ 22050 Hz, comfortably
// larger than any single espeak callback batch (typical 200–600
// samples) and well above the SPEC §13 first-chunk budget.
//
// MUST be a power of two — the ringbuffer's mask-based wrap relies
// on it.
const defaultRingbufferCap = 8 * 1024
