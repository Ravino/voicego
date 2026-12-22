package server

import (
	"strings"
	"testing"
	"time"

	"voicego/internal/config"
	enginev1 "voicego/pkg/api/engine/v1"
)

// TestSession_ExcludedPinFallsBackWithoutClearing covers ADR-0017 §2.6 and
// reviewer S3: a session pinned to an engine that becomes EXCLUDED (or
// disappears) keeps its pin but resolves effective-engine verbs and SPEAK
// through the new snapshot default; explicit queries for the excluded name
// still return 4xx with the updated hint; when a later reload lists the engine
// again the retained pin takes effect without a new SET.
func TestSession_ExcludedPinFallsBackWithoutClearing(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.allowEngine("alt")
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// Pin the session to "fake".
	f.sendLine("SET self OUTPUT_MODULE fake")
	expectCode(t, frames, time.Second, 216)
	f.sendLine("GET OUTPUT_MODULE")
	fr := expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "fake" {
		t.Fatalf("GET OUTPUT_MODULE before exclusion: body=%v; want fake first", fr.body)
	}

	altCat := EngineCatalogSnapshot{
		Languages: []*enginev1.Language{{Code: "de", Name: "German"}},
		Voices: []*enginev1.Voice{
			{Name: "altvoice", Language: "de", Gender: "female"},
		},
		DefaultVoice:    "altvoice",
		DefaultLanguage: "de",
		ProtocolMinor:   enginev1.ProtocolMinor,
		Caps:            fakeCapabilities(),
	}
	fakeCat := newFakeEngineDir().Catalog
	fakeSnap, ok := fakeCat("fake")
	if !ok {
		t.Fatal("fixture fake catalog missing")
	}

	// Reload snapshot: "fake" is EXCLUDED (pinned by the session), "alt" is the
	// new listed engine and [defaults].engine.
	excluded := &fakeEngineDir{
		names:    []string{"alt"},
		excluded: map[string]bool{"fake": true},
		cats: map[string]EngineCatalogSnapshot{
			"alt":  altCat,
			"fake": fakeSnap,
		},
	}
	f.srv.SwapRuntimeSnapshot(RuntimeSnapshot{
		Defaults: config.DefaultsSection{
			Engine:       "alt",
			Language:     "de",
			Voice:        "altvoice",
			OutputModule: "rec",
		},
		DefaultEngine: "alt",
		Engines:       excluded,
	})

	// GET OUTPUT_MODULE reports the effective engine (fallback default).
	f.sendLine("GET OUTPUT_MODULE")
	fr = expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "alt" {
		t.Fatalf("GET OUTPUT_MODULE with EXCLUDED pin: body=%v; want alt first", fr.body)
	}

	// No-argument X-LANGUAGES / X-VOICES use the effective engine ("alt").
	f.sendLine("X-LANGUAGES")
	expectContinuations(t, nextFrame(t, frames), 283, "OK LANGUAGE LIST SENT", []string{"de German"})
	f.sendLine("X-VOICES")
	expectContinuations(t, nextFrame(t, frames), 284, "OK VOICE LIST SENT", []string{"altvoice female lazy"})

	// LIST SYNTHESIS_VOICES / LIST LANGUAGES resolve the current catalog via
	// the same fallback.
	f.sendLine("LIST SYNTHESIS_VOICES")
	expectContinuations(t, nextFrame(t, frames), 249, "OK VOICE LIST SENT", []string{"altvoice\tde\tnone"})
	f.sendLine("LIST LANGUAGES")
	expectContinuations(t, nextFrame(t, frames), 247, "OK LANGUAGE LIST SENT", []string{"de German"})

	// Explicit excluded name is unknown: 4xx with updated known-engines hint.
	for _, verb := range []string{"X-LANGUAGES fake", "X-VOICES fake"} {
		f.sendLine(verb)
		fr := nextFrame(t, frames)
		if fr.code != 514 {
			t.Fatalf("%s excluded: code=%d want 514 (body=%v)", verb, fr.code, fr.body)
		}
		hint := strings.Join(fr.body, " ")
		if !strings.Contains(hint, "known engines: alt") {
			t.Errorf("%s excluded hint=%q want known engines to name alt only", verb, hint)
		}
	}

	// SPEAK falls back to the snapshot default engine and its defaults.
	f.sendSpeak("hello")
	expectCode(t, frames, time.Second, 230)
	expectCode(t, frames, time.Second, 225)
	req := f.waitSynthSeen(t, 1, 2*time.Second)
	if got := f.router.lastEngineSeen(); got != "alt" {
		t.Errorf("SPEAK with EXCLUDED pin routed to %q; want alt", got)
	}
	if got := req.GetLanguage(); got != "de" {
		t.Errorf("SPEAK language=%q; want de", got)
	}
	if got := req.GetVoice(); got != "altvoice" {
		t.Errorf("SPEAK voice=%q; want altvoice", got)
	}

	// A later reload lists "fake" again alongside "alt"; the retained pin must
	// apply again with no new SET OUTPUT_MODULE.
	relisted := &fakeEngineDir{
		names:    []string{"alt", "fake"},
		excluded: map[string]bool{},
		cats: map[string]EngineCatalogSnapshot{
			"alt":  altCat,
			"fake": fakeSnap,
		},
	}
	f.srv.SwapRuntimeSnapshot(RuntimeSnapshot{
		Defaults: config.DefaultsSection{
			Engine:       "alt",
			Language:     "de",
			Voice:        "altvoice",
			OutputModule: "rec",
		},
		DefaultEngine: "alt",
		Engines:       relisted,
	})
	f.sendLine("GET OUTPUT_MODULE")
	fr = expectCode(t, frames, time.Second, 251)
	if len(fr.body) < 1 || fr.body[0] != "fake" {
		t.Fatalf("GET OUTPUT_MODULE after relist: body=%v; want retained pin fake first", fr.body)
	}
	f.sendLine("X-LANGUAGES")
	expectContinuations(t, nextFrame(t, frames), 283, "OK LANGUAGE LIST SENT", []string{"en English"})

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}
