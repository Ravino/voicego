package main

import "testing"

// TestEspeakVoiceCache pins the voice-state cache decision used to skip the
// redundant ~1.9 ms espeak_SetVoiceByName on repeated utterances.
func TestEspeakVoiceCache(t *testing.T) {
	var c espeakVoiceCache

	// Fresh cache: the first call must set the voice, even for "".
	if !c.needsSet("en-us") {
		t.Fatal("fresh cache: needsSet(en-us) = false, want true")
	}
	if !c.needsSet("") {
		t.Fatal("fresh cache: needsSet(\"\") = false, want true")
	}

	// After a successful set, the same voice is skipped.
	c.markSet("en-us")
	if c.needsSet("en-us") {
		t.Fatal("cached en-us: needsSet(en-us) = true, want false (redundant set)")
	}

	// A different voice must be set.
	if !c.needsSet("ru") {
		t.Fatal("cached en-us: needsSet(ru) = false, want true (voice switch)")
	}
	c.markSet("ru")
	if c.needsSet("ru") {
		t.Fatal("cached ru: needsSet(ru) = true, want false")
	}
	if !c.needsSet("en-us") {
		t.Fatal("cached ru: needsSet(en-us) = false, want true (switch back)")
	}

	// Explicit empty voice is cached too, distinct from "never set".
	c.markSet("")
	if c.needsSet("") {
		t.Fatal("cached \"\": needsSet(\"\") = true, want false")
	}
	if !c.needsSet("en-us") {
		t.Fatal("cached \"\": needsSet(en-us) = false, want true")
	}

	// Reset (eSpeak terminate/re-init) must force the next call to set voice.
	c.reset()
	if !c.needsSet("") || !c.needsSet("en-us") {
		t.Fatal("after reset: needsSet must be true for every voice")
	}
}
