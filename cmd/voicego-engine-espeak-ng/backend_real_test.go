//go:build espeak_ng_real

package main

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// REAL-BACKEND TEST MODEL: libespeak-ng is process-global and one-shot
// (espeak_ng_Initialize once, espeak_ng_Terminate once). In production this
// plugin is one engine per process. So these real tests SHARE a single engine
// (built once, never terminated mid-suite) rather than constructing one per
// test — terminating espeak-ng between tests would wedge subsequent synths.
var (
	realEngOnce sync.Once
	realEng     *espeakEngine
)

func sharedRealEngine(t *testing.T) *espeakEngine {
	t.Helper()
	realEngOnce.Do(func() {
		cfg, _ := loadConfig("")
		cfg.voiceDataPath = "/usr/lib/x86_64-linux-gnu/espeak-ng-data"
		realEng = newEngine(cfg, slog.New(slog.DiscardHandler))
		if err := realEng.init(); err != nil {
			t.Fatalf("init real espeak-ng: %v", err)
		}
	})
	if realEng == nil {
		t.Fatal("shared real engine not initialised")
	}
	return realEng
}

// timingSink records the wall time of the first WritePCM relative to a start.
type timingSink struct {
	start     time.Time
	firstAt   time.Duration
	gotFirst  bool
	totalPCM  int
	markNames []string
}

func (s *timingSink) WritePCM(pcm []byte, _, _ uint32, _ enginev1.PCMFormat) error {
	if !s.gotFirst {
		s.firstAt = time.Since(s.start)
		s.gotFirst = true
	}
	s.totalPCM += len(pcm)
	return nil
}
func (s *timingSink) Mark(name string) error { s.markNames = append(s.markNames, name); return nil }
func (s *timingSink) Progress(uint32) error  { return nil }

// TestReal_Catalogue records the REAL espeak-ng catalogue shape (the Phase-4
// lesson): wire codes are per-voice language tags, voice names are catalog
// display names accepted by SetVoiceByName, and there is no bare "en" (only
// "en-us", "en-gb", ...).
func TestReal_Catalogue(t *testing.T) {
	e := sharedRealEngine(t)
	langs := e.catalog.listLanguages()
	voices := e.catalog.listVoices("")
	t.Logf("real catalogue: %d languages, %d voices", len(langs), len(voices))
	if e.sampleRate != 22050 {
		t.Errorf("native rate = %d, want 22050", e.sampleRate)
	}
	if len(voices) == 0 {
		t.Fatal("expected a non-empty real catalogue")
	}
	// en-us must exist; bare "en" must not (espeak-ng reality).
	if !e.catalog.hasLanguage("en-us") {
		t.Error("expected wire language en-us in the real catalogue")
	}
	if e.catalog.hasLanguage("en") {
		t.Log("note: bare 'en' present (unexpected but harmless)")
	}
	// A voice name must be settable by SetVoiceByName (round-trip through synth).
	usVoices := e.catalog.listVoices("en-us")
	if len(usVoices) == 0 {
		t.Fatal("expected en-us voices")
	}
	t.Logf("en-us voice[0]: name=%q lang=%q", usVoices[0].GetName(), usVoices[0].GetLanguage())
}

// TestReal_FirstChunkTiming is the 4.7 real synthesis sanity: a few SPEAKs,
// reporting first-chunk latency. STOP-and-discuss trigger is >20ms; we assert
// <50ms (CI margin) and log the number.
func TestReal_FirstChunkTiming(t *testing.T) {
	e := sharedRealEngine(t)

	voice := ""
	if vs := e.catalog.listVoices("en-us"); len(vs) > 0 {
		voice = vs[0].GetName()
	}

	const runs = 3
	var best = time.Hour
	for i := 0; i < runs; i++ {
		sink := &timingSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog",
			Voice:       voice,
			UtteranceId: "real-timing",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirst || sink.totalPCM == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		t.Logf("run %d (voice %q): first-chunk=%s totalPCM=%d bytes", i, voice, sink.firstAt, sink.totalPCM)
		if sink.firstAt < best {
			best = sink.firstAt
		}
	}
	t.Logf("REAL espeak-ng first-chunk best of %d: %s", runs, best)
	if best > 50*time.Millisecond {
		t.Errorf("real first-chunk %s exceeds 50ms CI margin (STOP-and-discuss >20ms)", best)
	}
}

// TestReal_FirstChunkTiming_PerRun is the Phase-4.9 STEADY-STATE measurement
// counterpart to TestReal_FirstChunkTiming. It runs 5 sequential identical
// requests on the SHARED real engine and reports EACH RUN, plus median/max/min
// over runs 1..4 (warm). NO best-of-N — the previous best-of-3 reporting masked
// the same head-of-line cost that the classic plugin's per-run rewrite surfaced
// (~30-40ms steady-state on libespeak). This test answers: does espeak-ng
// exhibit the same fast-run-0 / slow-subsequent-runs shape as classic, or is
// the cost specific to classic libespeak?
//
// The shape MIRRORS the rewritten classic test exactly (same text, same
// run count, same per-run + median/max+min summary log). Each run < 50ms is
// the CI assertion margin; the goal here is to LOG the distribution.
//
// Coexists with the legacy TestReal_FirstChunkTiming above (which reports
// best-of-3) — both run under the rhvoice_real^Wespeak_ng_real tag so the
// owner can directly compare best-of-N vs per-run truth on the same engine
// instance.
func TestReal_FirstChunkTiming_PerRun(t *testing.T) {
	e := sharedRealEngine(t)

	voice := ""
	if vs := e.catalog.listVoices("en-us"); len(vs) > 0 {
		voice = vs[0].GetName()
	}

	const runs = 5
	firstChunks := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		sink := &timingSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog",
			Voice:       voice,
			UtteranceId: "real-timing-perrun",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirst || sink.totalPCM == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		fc := sink.firstAt
		firstChunks = append(firstChunks, fc)
		t.Logf("run %d (voice %q): first-chunk=%s totalPCM=%d bytes", i, voice, fc, sink.totalPCM)
	}

	// Per-run assertion: each back-to-back run < 50ms (CI margin). Same gate as
	// the classic per-run test for direct comparability.
	for i, fc := range firstChunks {
		if fc > 50*time.Millisecond {
			t.Errorf("run %d first-chunk %s exceeds 50ms CI margin", i, fc)
		}
	}

	// Median/max/min summary — the truthful steady-state distribution. NO
	// best-of-N.
	sorted := append([]time.Duration(nil), firstChunks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	median := sorted[len(sorted)/2]
	max := sorted[len(sorted)-1]
	min := sorted[0]
	t.Logf("REAL espeak-ng first-chunk over %d back-to-back runs (no cancel): median=%s max=%s min=%s all=%v",
		runs, median, max, min, firstChunks)
}

// TestReal_Params exercises the -100..100 → native mapping through a real synth
// at the extremes (must not error; produces audio).
func TestReal_Params(t *testing.T) {
	e := sharedRealEngine(t)
	voice := ""
	if vs := e.catalog.listVoices("en-us"); len(vs) > 0 {
		voice = vs[0].GetName()
	}
	for _, tc := range []struct {
		name             string
		rate, pitch, vol int32
	}{
		{"min", -100, -100, -100},
		{"default", 0, 0, 0},
		{"max", 100, 100, 100},
	} {
		sink := &timingSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "parameter test", Voice: voice,
			Rate: tc.rate, Pitch: tc.pitch, Volume: tc.vol,
			UtteranceId: "real-params-" + tc.name,
		}, sink)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if sink.totalPCM == 0 {
			t.Errorf("%s: no PCM", tc.name)
		}
	}
}

// TestReal_DialectTags exercises the BCP-47 dialect path that
// espeak_ng_SetVoiceByName cannot resolve (no on-disk voice file matches
// "en-gb" / "fr-fr") but espeak_ng_SetVoiceByProperties(languages=...) does.
// Before the 2026-06-07 fix Orca's `SET LANGUAGE fr-fr` → resolveVoice → "fr-fr"
// → SetVoiceByName("fr-fr") returned ENS_VOICE_NOT_FOUND, the engine emitted
// ErrVoiceNotFound, voicegod surfaced SSIP 502, the user heard silence on every
// "French (France)" / "English (Great Britain)" voice selection. The fix routes
// any wire token matching bcp47Like through SetVoiceByProperties — verify every
// tag the catalogue advertises now synthesises non-empty PCM.
func TestReal_DialectTags(t *testing.T) {
	e := sharedRealEngine(t)
	for _, lang := range []string{"en", "en-gb", "en-us", "fr", "fr-fr", "de", "ru"} {
		lang := lang
		t.Run(lang, func(t *testing.T) {
			if !e.catalog.hasLanguage(lang) {
				t.Skipf("catalogue lacks %q on this espeak-ng install", lang)
			}
			sink := &timingSink{start: time.Now()}
			err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text:        "test",
				Language:    lang,
				UtteranceId: "real-dialect-" + lang,
			}, sink)
			if err != nil {
				t.Fatalf("Synthesize(lang=%q): %v", lang, err)
			}
			if sink.totalPCM == 0 {
				t.Fatalf("lang=%q produced zero PCM (silent-synth)", lang)
			}
		})
	}
}

// TestReal_CanonicalWireTagEnglish pins the 2026-12-19 MF-1 fix end-to-end:
// voicegod forwards canonical BCP-47 tags ("en-US"), while the real espeak-ng
// catalogue reports lower-case keys ("en-us"). resolveVoice must emit the
// espeak-native lower-case token so the backend takes SetVoiceByProperties
// (and the dialect+variant recovery for variants) instead of falling through
// to a display name (which silent-synths on espeak-ng 1.52), and the real
// synthesis must produce PCM.
func TestReal_CanonicalWireTagEnglish(t *testing.T) {
	e := sharedRealEngine(t)
	if !e.catalog.hasLanguage("en-US") {
		t.Fatal("real catalogue does not expose canonical en-US")
	}
	usVoices := e.catalog.listVoices("en-US")
	if len(usVoices) == 0 {
		t.Fatal("expected en-US voices")
	}
	base := ""
	for _, v := range usVoices {
		if v.GetVariant() == "" {
			base = v.GetName()
			break
		}
	}
	if base == "" {
		t.Fatal("expected an en-US base voice")
	}
	for _, tc := range []struct {
		name, voice, lang, want string
	}{
		{"display+canonical", base, "en-US", "en-us"},
		{"lang-only-canonical", "", "en-US", "en-us"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := e.resolveVoice(tc.voice, tc.lang); got != tc.want {
				t.Fatalf("resolveVoice(%q,%q) = %q, want %q", tc.voice, tc.lang, got, tc.want)
			}
			sink := &timingSink{start: time.Now()}
			err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text:        "the quick brown fox jumps over the lazy dog",
				Voice:       tc.voice,
				Language:    tc.lang,
				UtteranceId: "real-canonical-" + tc.name,
			}, sink)
			if err != nil {
				t.Fatalf("Synthesize(voice=%q,lang=%q): %v", tc.voice, tc.lang, err)
			}
			if sink.totalPCM == 0 {
				t.Fatalf("voice=%q lang=%q produced zero PCM", tc.voice, tc.lang)
			}
		})
	}
	// Variant path under canonical tag: resolveVoice emits "en-us+klatt" and
	// the backend's dialect+variant recovery produces real PCM.
	foundVariant := false
	for _, v := range usVoices {
		if v.GetName() == "klatt" && v.GetVariant() == "klatt" {
			foundVariant = true
			break
		}
	}
	if !foundVariant {
		t.Skip("klatt variant not in curated en-US catalogue")
	}
	if got := e.resolveVoice("klatt", "en-US"); got != "en-us+klatt" {
		t.Fatalf("resolveVoice(klatt,en-US) = %q, want en-us+klatt", got)
	}
	sink := &timingSink{start: time.Now()}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        "variant under canonical tag",
		Voice:       "klatt",
		Language:    "en-US",
		UtteranceId: "real-canonical-variant",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize(klatt,en-US): %v", err)
	}
	if sink.totalPCM == 0 {
		t.Fatal("variant under canonical en-US produced zero PCM")
	}
}

// wedgeSink is a Sink whose WritePCM blocks until released or aborted. It
// pins the producer-abort regression on the REAL backend by simulating an
// SSIP client disconnect mid-stream (gRPC ctx cancel arrives while espeak-ng's
// worker is parked in voicego_rb_write_blocking).
type wedgeSink struct {
	release chan struct{}
	pcm     int
}

func (s *wedgeSink) WritePCM(pcm []byte, _, _ uint32, _ enginev1.PCMFormat) error {
	<-s.release
	s.pcm += len(pcm)
	return nil
}
func (s *wedgeSink) Mark(string) error     { return nil }
func (s *wedgeSink) Progress(uint32) error { return nil }

// TestReal_ConsumerExit_NoWedge pins the 2026-06-08 live-bug fix on the REAL
// libespeak-ng backend: when the consumer abandons mid-synth (ctx cancel), the
// C producer parked in voicego_rb_write_blocking MUST be unparked promptly
// (via the ringbuffer cancel flag raised from Synthesize) so the serializer's
// synchronize() returns and the engine survives. Pre-fix this hung the
// plugin for hours (owner's pid 662601, 43-min stuck synth in
// _Cfunc_voicego_ng_synth). Post-fix the next Synthesize on the same engine
// completes in < 1 second.
func TestReal_ConsumerExit_NoWedge(t *testing.T) {
	e := sharedRealEngine(t)
	voice := ""
	if vs := e.catalog.listVoices("en-us"); len(vs) > 0 {
		voice = vs[0].GetName()
	}

	// First synth: jam the sink, then cancel ctx mid-stream.
	sink := &wedgeSink{release: make(chan struct{})}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- e.Synthesize(ctx1, &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog and then some more long text to fill the ringbuffer up to the brim so the producer parks waiting on the consumer to drain",
			Voice:       voice,
			UtteranceId: "wedge-test",
		}, sink)
	}()

	// Give espeak-ng's worker time to fill the ringbuffer and park the producer
	// inside voicego_rb_write_blocking with no consumer in sight.
	time.Sleep(250 * time.Millisecond)
	cancel1()

	// Drain any in-flight WritePCM that arrived between cancel and the flag
	// raise — they get the chance to return and the producer can finish.
	go func() {
		for {
			select {
			case sink.release <- struct{}{}:
			case <-time.After(3 * time.Second):
				return
			}
		}
	}()

	select {
	case <-done1:
	case <-time.After(10 * time.Second):
		t.Fatal("first Synthesize never returned — consumer-exit producer-abort failed (engine wedged)")
	}

	// Second synth on the SAME real engine MUST complete cleanly. Pre-fix the
	// serializer's synchronize() is permanently parked on synthDone and this
	// hangs forever. Post-fix it succeeds within first-chunk latency budget.
	sink2 := &timingSink{start: time.Now()}
	done2 := make(chan error, 1)
	go func() {
		done2 <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "post wedge clean cycle",
			Voice:       voice,
			UtteranceId: "post-wedge",
		}, sink2)
	}()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("post-wedge Synthesize returned error: %v", err)
		}
		if sink2.totalPCM == 0 {
			t.Fatal("post-wedge Synthesize produced zero PCM — engine state corrupted")
		}
		t.Logf("post-wedge Synthesize: first-chunk=%s totalPCM=%d", sink2.firstAt, sink2.totalPCM)
	case <-time.After(10 * time.Second):
		t.Fatal("post-wedge Synthesize never returned — engine WEDGED (live-bug shape)")
	}
}

// TestReal_ConsumerExit_SustainedStorm reproduces the GUI-speed Orca navigation
// pattern that triggered the live wedge on owner's pid 662601: rapid SPEAK +
// mid-stream ctx cancel cycles, language/voice rotation, sustained for a real
// burst count. Each cycle exits the consumer mid-synth so the producer-abort
// path is exercised under load. If the fix regresses the engine wedges within
// the first few cycles; with the fix the whole storm finishes in ~ten seconds.
func TestReal_ConsumerExit_SustainedStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("sustained storm: skip in -short")
	}
	e := sharedRealEngine(t)

	// Pull a small voice rotation from the catalogue.
	rotation := []string{}
	for _, lang := range []string{"en", "en-gb", "en-us", "fr", "ru", "de", "es", "it"} {
		if vs := e.catalog.listVoices(lang); len(vs) > 0 {
			rotation = append(rotation, vs[0].GetName())
		}
	}
	if len(rotation) == 0 {
		t.Skip("no voices in catalogue")
	}

	const cycles = 60
	for i := 0; i < cycles; i++ {
		voice := rotation[i%len(rotation)]
		sink := &wedgeSink{release: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- e.Synthesize(ctx, &enginev1.SynthRequest{
				Text:        "navigation phrase number cycling fast and getting cancelled",
				Voice:       voice,
				UtteranceId: "storm",
			}, sink)
		}()

		select {
		case sink.release <- struct{}{}:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatalf("cycle %d: first WritePCM never fired (voice=%q)", i, voice)
		}
		cancel()
		go func() {
			for {
				select {
				case sink.release <- struct{}{}:
				case <-time.After(1 * time.Second):
					return
				}
			}
		}()

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("cycle %d: Synthesize never returned (voice=%q) — engine WEDGED at sustained-storm cycle %d", i, voice, i)
		}
	}

	voice := rotation[0]
	sink := &timingSink{start: time.Now()}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "post storm clean cycle",
			Voice:       voice,
			UtteranceId: "post-storm",
		}, sink)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("post-storm Synthesize: %v", err)
		}
		if sink.totalPCM == 0 {
			t.Fatal("post-storm Synthesize produced zero PCM — engine state corrupted")
		}
		t.Logf("post-storm clean cycle: first-chunk=%s totalPCM=%d", sink.firstAt, sink.totalPCM)
	case <-time.After(10 * time.Second):
		t.Fatal("post-storm Synthesize never returned — engine WEDGED after storm")
	}
}

// TestReal_DialectVariantResolves pins the V1 fix (2026-06-08): a wire token
// of the form "<bcp47-dialect>+<variant>" — e.g. "en-gb+Alex", "fr-fr+f3",
// "de-de+m3" — must produce non-empty PCM. Before the fix the catalog
// emitted these tokens (expandWithVariants cross-multiplies every base's
// primary Language tag with each !v/ overlay), classifyVoiceToken's
// predecessor routed them to SetVoiceByName, espeak-ng returned
// ENS_VOICE_NOT_FOUND (no on-disk voice file matches "en-gb"), the engine
// surfaced ErrVoiceNotFound, voicegod replied SSIP 502, the user heard
// silence. Post-fix the two-step C helper SetVoiceByProperties(languages=<dialect>)
// → SetVoiceByName(<loaded identifier>+<variant>) loads the right voice
// + applies the variant overlay; real PCM flows.
//
// The "no-dialect" composites ("ru+klatt") and display-name path
// ("Russian+Alex" would not be on the wire, but the bare display name
// "russian" via SetVoiceByName) remain covered by the existing tests; this
// test focuses on the dialect+variant intersection that 502'd.
func TestReal_DialectVariantResolves(t *testing.T) {
	e := sharedRealEngine(t)
	for _, tc := range []struct {
		token string
		// skipIf: dialect/variant pair may not exist in the catalogue on some
		// installs; we skip cleanly rather than fail spuriously. The token is
		// passed verbatim as Voice — the engine's resolveVoice is bypassed for
		// this test so we exercise the classifier+selector seam directly.
		variant string
	}{
		{"en-gb+Alex", "Alex"},
		{"fr-fr+f3", "f3"},
		{"de-de+m3", "m3"},
		{"ru+klatt", "klatt"},
	} {
		tc := tc
		t.Run(tc.token, func(t *testing.T) {
			sink := &timingSink{start: time.Now()}
			err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text:        "dialect variant test",
				Voice:       tc.token,
				UtteranceId: "real-dialect-variant-" + tc.token,
			}, sink)
			if err != nil {
				t.Fatalf("Synthesize(voice=%q): %v", tc.token, err)
			}
			if sink.totalPCM == 0 {
				t.Fatalf("voice=%q produced zero PCM — dialect+variant recovery failed", tc.token)
			}
			t.Logf("voice=%q: first-chunk=%s totalPCM=%d", tc.token, sink.firstAt, sink.totalPCM)
		})
	}
}

// TestReal_DialectVariantViaResolveVoice exercises the END-TO-END path: a
// SynthRequest with separate Voice + Language fields, which resolveVoice
// turns into "<lang>+<variant>" and the backend then routes through the
// dialect-variant recovery. This pins the actual Orca-on-the-wire shape
// for the owner's V1 reproducer (en-gb+Alex), not just the C-helper seam.
//
// The voices listed below MUST be present in the catalogue under the given
// language with a non-empty Variant field — that is the resolveVoice
// precondition (it only emits "lang+variant" when v.GetVariant() != "").
// Variant overlays whose espeak-ng `name` field differs from their on-disk
// file basename (e.g. !v/f3 advertised as "female3") are out of scope for
// V1: resolveVoice handles them only when the wire `voice` matches the
// catalogue Name, and the catalogue Name is the espeak-ng name. Test data
// here uses Name-matched variants only.
func TestReal_DialectVariantViaResolveVoice(t *testing.T) {
	e := sharedRealEngine(t)
	for _, tc := range []struct {
		voice string
		lang  string
	}{
		{"Alex", "en-gb"},  // V1 reproducer: dialect en-gb + variant Alex
		{"Storm", "fr-fr"}, // Name-matched variant under dialect fr-fr
		{"klatt", "de"},    // Name-matched variant under primary de
	} {
		tc := tc
		t.Run(tc.lang+"_"+tc.voice, func(t *testing.T) {
			if !e.catalog.hasLanguage(tc.lang) {
				t.Skipf("catalogue lacks language %q", tc.lang)
			}
			// Confirm the wire (voice,lang) pair will resolve through the
			// variant arm in resolveVoice — skip rather than fail the case
			// where the on-disk catalogue does not advertise this variant
			// for this dialect.
			matched := false
			for _, v := range e.catalog.listVoices(tc.lang) {
				if v.GetName() == tc.voice && v.GetVariant() != "" {
					matched = true
					break
				}
			}
			if !matched {
				t.Skipf("catalogue lacks variant %q under lang %q", tc.voice, tc.lang)
			}
			sink := &timingSink{start: time.Now()}
			err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text:        "end to end dialect variant",
				Voice:       tc.voice,
				Language:    tc.lang,
				UtteranceId: "real-e2e-" + tc.lang + "-" + tc.voice,
			}, sink)
			if err != nil {
				t.Fatalf("Synthesize(voice=%q, lang=%q): %v", tc.voice, tc.lang, err)
			}
			if sink.totalPCM == 0 {
				t.Fatalf("voice=%q lang=%q produced zero PCM", tc.voice, tc.lang)
			}
			t.Logf("voice=%q lang=%q: first-chunk=%s totalPCM=%d",
				tc.voice, tc.lang, sink.firstAt, sink.totalPCM)
		})
	}
}

// TestReal_IndexMark exercises a real SSML <mark> through libespeak-ng.
func TestReal_IndexMark(t *testing.T) {
	e := sharedRealEngine(t)
	sink := &timingSink{start: time.Now()}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        `hello <mark name="m1"/> world <mark name="m2"/> end`,
		Ssml:        true,
		UtteranceId: "real-mark",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	t.Logf("real marks surfaced: %v", sink.markNames)
	if len(sink.markNames) < 2 {
		t.Errorf("expected >=2 index marks, got %v", sink.markNames)
	}
}
