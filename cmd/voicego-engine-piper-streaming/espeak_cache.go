package main

// espeakVoiceCache tracks the voice most recently selected successfully via
// espeak_SetVoiceByName. eSpeak NG keeps one process-global voice, and setting
// a voice costs ~1.9 ms (dictionary/language load) versus ~8 µs for the actual
// phonemization, so repeated utterances in the same voice should not re-set it.
//
// The zero value is "nothing set". Callers must hold espeakState.mu while
// consulting or mutating the cache. It MUST be reset whenever eSpeak is
// terminated/re-initialised (dataDir change or fresh init), because a new
// eSpeak instance may have a different default voice/state.
type espeakVoiceCache struct {
	voice string
	valid bool
}

// reset invalidates the cached voice (call on eSpeak terminate/init).
func (c *espeakVoiceCache) reset() {
	c.voice = ""
	c.valid = false
}

// needsSet reports whether espeak_SetVoiceByName must be called for voice.
// An empty cached voice is never treated as a match unless it was explicitly
// set (valid=true), so the empty-string voice is still handled correctly.
func (c *espeakVoiceCache) needsSet(voice string) bool {
	return !c.valid || c.voice != voice
}

// markSet records a successful espeak_SetVoiceByName(voice).
func (c *espeakVoiceCache) markSet(voice string) {
	c.voice = voice
	c.valid = true
}
