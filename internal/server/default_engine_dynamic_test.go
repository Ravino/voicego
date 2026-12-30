package server

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestSession_DynamicEffectiveDefaultReverts pins the server-side contract for
// a dynamic effective default resolver installed in RuntimeSnapshot: while the
// configured engine is kept (transient/ready), X-ENGINES marks it default, GET
// OUTPUT_MODULE reports it, X-LANGUAGES reads its catalog and SPEAK routes to
// it; a temporary fallback (configured terminally unavailable) moves all of
// those to the fallback engine without changing Defaults.Engine, and reverting
// the resolver state restores the configured default immediately.
func TestSession_DynamicEffectiveDefaultReverts(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	f.router.allowEngine("alt")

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
	dir := &fakeEngineDir{
		names:    []string{"alt", "fake"},
		excluded: map[string]bool{},
		cats: map[string]EngineCatalogSnapshot{
			"alt":  altCat,
			"fake": f.dir.cats["fake"],
		},
	}

	// fallback=true models the configured default being terminally
	// unavailable; the resolver returns the configured engine otherwise
	// (including transient boot states, which the cmd resolver keeps).
	var fallback atomic.Bool
	f.srv.SwapRuntimeSnapshot(RuntimeSnapshot{
		Defaults:      defaultSettings(),
		DefaultEngine: "fake",
		EffectiveDefaultEngine: func() string {
			if fallback.Load() {
				return "alt"
			}
			return "fake"
		},
		Engines: dir,
	})

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	expectEnginesDefault := func(wantDefault string) {
		t.Helper()
		f.sendLine("X-ENGINES")
		fr := expectCode(t, frames, time.Second, 282)
		body := strings.Join(fr.body, "\n")
		if !strings.Contains(body, wantDefault+" enabled default") {
			t.Fatalf("X-ENGINES default marker missing %q:\n%s", wantDefault, body)
		}
		other := "fake"
		if wantDefault == "fake" {
			other = "alt"
		}
		if strings.Contains(body, other+" enabled default") {
			t.Fatalf("X-ENGINES still marks %q default:\n%s", other, body)
		}
	}
	expectOutputModule := func(want string) {
		t.Helper()
		f.sendLine("GET OUTPUT_MODULE")
		fr := expectCode(t, frames, time.Second, 251)
		if len(fr.body) == 0 || fr.body[0] != want {
			t.Fatalf("GET OUTPUT_MODULE = %v, want [%s]", fr.body, want)
		}
	}

	// Configured default (e.g. transient boot state) is effective everywhere.
	expectEnginesDefault("fake")
	expectOutputModule("fake")
	f.sendLine("X-LANGUAGES")
	expectContinuations(t, nextFrame(t, frames), 283, "OK LANGUAGE LIST SENT", []string{"en English"})

	// Temporary fallback while the configured engine is unavailable.
	fallback.Store(true)
	expectEnginesDefault("alt")
	expectOutputModule("alt")
	f.sendLine("X-LANGUAGES")
	expectContinuations(t, nextFrame(t, frames), 283, "OK LANGUAGE LIST SENT", []string{"de German"})
	f.sendSpeak("fallback speaks")
	expectCode(t, frames, time.Second, 225)
	_ = f.waitSynthSeen(t, 1, 2*time.Second)
	if got := f.router.lastEngineSeen(); got != "alt" {
		t.Fatalf("SPEAK during fallback routed to %q, want alt", got)
	}

	// Configured engine usable again: effective default reverts automatically
	// with no reload/snapshot swap and no session restart.
	fallback.Store(false)
	expectEnginesDefault("fake")
	expectOutputModule("fake")
	f.sendLine("X-LANGUAGES")
	expectContinuations(t, nextFrame(t, frames), 283, "OK LANGUAGE LIST SENT", []string{"en English"})
	f.sendSpeak("configured speaks")
	expectCode(t, frames, time.Second, 225)
	_ = f.waitSynthSeen(t, 2, 2*time.Second)
	if got := f.router.lastEngineSeen(); got != "fake" {
		t.Fatalf("SPEAK after recovery routed to %q, want fake", got)
	}

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, 231)
	waitClosed(t, done, time.Second)
}
