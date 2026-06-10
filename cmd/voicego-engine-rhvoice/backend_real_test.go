//go:build rhvoice_real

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

// REAL-BACKEND TEST MODEL: an RHVoice engine is created once
// (RHVoice_new_tts_engine) and deleted once. In production this plugin is one
// engine per process. So these real tests SHARE a single engine (built once,
// never terminated mid-suite) rather than constructing one per test.
//
// Requires the installed RHVoice data (non-free rhvoice-russian / rhvoice-english
// packages under /usr/share/RHVoice). Built only under -tags rhvoice_real.
var (
	realEngOnce sync.Once
	realEng     *rhvoiceEngine
)

func sharedRealEngine(t *testing.T) *rhvoiceEngine {
	t.Helper()
	realEngOnce.Do(func() {
		cfg, _ := loadConfig("")
		cfg.dataPath = "/usr/share/RHVoice"
		realEng = newEngine(cfg, slog.New(slog.DiscardHandler))
		if err := realEng.init(); err != nil {
			t.Fatalf("init real rhvoice: %v", err)
		}
	})
	if realEng == nil {
		t.Fatal("shared real engine not initialised")
	}
	return realEng
}

// timingSink records the wall time of the first WritePCM relative to a start and
// the rate stamped on the chunks (the Variant C reported-rate assertion).
type timingSink struct {
	start     time.Time
	firstAt   time.Duration
	gotFirst  bool
	totalPCM  int
	rate      uint32
	markNames []string
}

func (s *timingSink) WritePCM(pcm []byte, rate, _ uint32, _ enginev1.PCMFormat) error {
	if !s.gotFirst {
		s.firstAt = time.Since(s.start)
		s.gotFirst = true
		s.rate = rate
	}
	s.totalPCM += len(pcm)
	return nil
}
func (s *timingSink) Mark(name string) error { s.markNames = append(s.markNames, name); return nil }
func (s *timingSink) Progress(uint32) error  { return nil }

// TestReal_Catalogue records the REAL RHVoice catalogue shape: wire codes are
// per-voice language tags ("ru", "en"), voice names are RHVoice profile names
// (e.g. "Aleksandr"), and the Russian voices are present.
func TestReal_Catalogue(t *testing.T) {
	e := sharedRealEngine(t)
	langs := e.catalog.listLanguages()
	voices := e.catalog.listVoices("")
	t.Logf("real catalogue: %d languages, %d voices", len(langs), len(voices))
	if len(voices) == 0 {
		t.Fatal("expected a non-empty real catalogue")
	}
	if !e.catalog.hasLanguage("ru") {
		t.Error("expected wire language ru in the real RHVoice catalogue")
	}
	ruVoices := e.catalog.listVoices("ru")
	if len(ruVoices) == 0 {
		t.Fatal("expected ru voices")
	}
	for _, v := range ruVoices {
		t.Logf("ru voice: name=%q lang=%q variant=%q gender=%q", v.GetName(), v.GetLanguage(), v.GetVariant(), v.GetGender())
	}
}

// TestReal_FirstChunkTiming is the 4.8 real synthesis sanity: a few SPEAKs,
// reporting first-chunk latency. STOP-and-discuss trigger is >30ms (RHVoice is
// heavier than espeak-ng); we assert <60ms (CI margin) and log the number. It
// ALSO confirms the reported native rate is 24000 (the Variant C anchor).
func TestReal_FirstChunkTiming(t *testing.T) {
	e := sharedRealEngine(t)

	voice := ""
	if vs := e.catalog.listVoices("ru"); len(vs) > 0 {
		voice = vs[0].GetName()
	}

	const runs = 3
	best := time.Hour
	var lastRate uint32
	for i := 0; i < runs; i++ {
		sink := &timingSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "Съешь же ещё этих мягких французских булок да выпей чаю",
			Voice:       voice,
			UtteranceId: "real-timing",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirst || sink.totalPCM == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		t.Logf("run %d (voice %q): first-chunk=%s totalPCM=%d bytes reportedRate=%d",
			i, voice, sink.firstAt, sink.totalPCM, sink.rate)
		if sink.firstAt < best {
			best = sink.firstAt
		}
		lastRate = sink.rate
	}
	t.Logf("REAL rhvoice first-chunk best of %d: %s; reported native rate: %d Hz", runs, best, lastRate)

	// VARIANT C anchor: RHVoice reports 24000 Hz on this host (set_sample_rate),
	// distinct from espeak-ng's 22050.
	if lastRate != 24000 {
		t.Errorf("reported native rate = %d, want 24000 (RHVoice set_sample_rate)", lastRate)
	}
	if best > 60*time.Millisecond {
		t.Errorf("real first-chunk %s exceeds 60ms CI margin (STOP-and-discuss >30ms)", best)
	}
}

// TestReal_FirstChunkTiming_PerRun is the Phase-4.9 STEADY-STATE measurement
// counterpart to TestReal_FirstChunkTiming. It runs 5 sequential identical
// requests on the SHARED real engine and reports EACH RUN, plus median/max/min
// over all 5 runs. NO best-of-N — the previous best-of-3 reporting (~3.69ms
// warm) may have masked the same head-of-line cost the classic plugin's
// per-run rewrite surfaced (~30-40ms steady-state on libespeak). This test
// answers: does RHVoice exhibit the fast-run-0 / slow-subsequent-runs shape
// the classic plugin does, or is the cost specific to classic libespeak?
//
// The shape MIRRORS the rewritten classic test exactly (5 identical sequential
// requests, per-run log, median/max/min summary).
//
// LANGUAGE CHOICE: the existing TestReal_FirstChunkTiming uses Irina + a
// Russian phrase. For cross-engine comparability with the classic + espeak-ng
// per-run tests, this test ALSO uses the same English phrase ("the quick brown
// fox ..."). librhvoice accepts arbitrary text through any voice — the audio
// will be Russian-accented English (since Irina is a Russian voice), but the
// HOT PATH (text→PCM serializer cost) is what we are measuring, not audio
// quality. If a future RHVoice build refuses English through a Russian voice,
// switch this to "Съешь же ещё этих мягких французских булок" and re-document
// here.
//
// COLD LAZY-LOAD CARVEOUT: librhvoice lazy-loads voice data on the FIRST
// synth through a given voice (~190-220ms typical on Debian 13 with the
// Aleksandr/Irina voice packs). This is INTRINSIC to librhvoice and lives
// outside the v2 plugin's serializer; runs 1-4 are the steady-state path
// (~3-6ms flat on owner's box — opposite shape from classic libespeak). The
// per-run assertion therefore SKIPS run 0 (logged + documented) and asserts
// only steady-state runs against the 50ms ceiling matching classic +
// espeak-ng. The first-run cost is still logged so any regression in the
// lazy-load time is visible in CI output.
func TestReal_FirstChunkTiming_PerRun(t *testing.T) {
	e := sharedRealEngine(t)

	// Prefer the configured default voice (Irina on the owner's box); fall back
	// to the first ru voice from the catalogue if the config did not set one.
	voice := e.cfg.defaultVoice
	if voice == "" {
		if vs := e.catalog.listVoices("ru"); len(vs) > 0 {
			voice = vs[0].GetName()
		}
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
		t.Logf("run %d (voice %q): first-chunk=%s totalPCM=%d bytes reportedRate=%d",
			i, voice, fc, sink.totalPCM, sink.rate)
	}

	// Per-run assertion: SKIP run 0 (librhvoice cold voice-data lazy-load,
	// see doc comment above) and assert each steady-state run < 50ms (matches
	// classic + espeak-ng per-run gates). Run 0's cost is logged above so any
	// regression in the lazy-load time stays visible.
	for i, fc := range firstChunks {
		if i == 0 {
			continue
		}
		if fc > 50*time.Millisecond {
			t.Errorf("run %d first-chunk %s exceeds 50ms CI margin (steady-state — run 0 cold-load carveout does NOT apply here)", i, fc)
		}
	}

	// Median/max/min summary — the truthful steady-state distribution. NO
	// best-of-N.
	sorted := append([]time.Duration(nil), firstChunks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	median := sorted[len(sorted)/2]
	max := sorted[len(sorted)-1]
	min := sorted[0]
	t.Logf("REAL rhvoice first-chunk over %d back-to-back runs (no cancel): median=%s max=%s min=%s all=%v",
		runs, median, max, min, firstChunks)
}

// TestReal_Params exercises the -100..100 → native [-1,1] mapping through a real
// synth at the extremes (must not error; produces audio).
func TestReal_Params(t *testing.T) {
	e := sharedRealEngine(t)
	voice := ""
	if vs := e.catalog.listVoices("ru"); len(vs) > 0 {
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
			Text: "проверка параметров", Voice: voice,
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

// TestReal_IndexMark exercises a real SSML <mark> through librhvoice's
// process_mark callback.
func TestReal_IndexMark(t *testing.T) {
	e := sharedRealEngine(t)
	voice := ""
	if vs := e.catalog.listVoices("en"); len(vs) > 0 {
		voice = vs[0].GetName()
	}
	sink := &timingSink{start: time.Now()}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        `<speak>hello <mark name="m1"/> world <mark name="m2"/> end</speak>`,
		Ssml:        true,
		Voice:       voice,
		UtteranceId: "real-mark",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	t.Logf("real marks surfaced: %v (RHVoice process_mark)", sink.markNames)
	// RHVoice's SSML mark support varies by build; log rather than hard-fail so
	// the rate/timing anchors of this real-tag suite stay the gate. The mark
	// PLUMBING is gate-asserted on the stub (TestSynthesizeIndexMarks).
	if len(sink.markNames) == 0 {
		t.Log("note: no marks surfaced from real SSML (RHVoice build-dependent); plumbing covered by stub test")
	}
}

// wedgeSink is a Sink whose WritePCM blocks until released or aborted. It
// pins the producer-abort regression on the REAL librhvoice backend by
// simulating an SSIP client disconnect mid-stream (gRPC ctx cancel arrives
// while RHVoice's play_speech callback is parked in
// voicego_rb_write_blocking).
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
// librhvoice backend (port from the espeak-ng sibling). When the consumer
// abandons mid-synth (ctx cancel), the C producer parked in
// voicego_rb_write_blocking MUST be unparked promptly (via the ringbuffer
// cancel flag raised from Synthesize) so the serializer's synchronize()
// returns and the engine survives. Pre-fix this hung the plugin for hours
// (the espeak-ng equivalent was owner's pid 662601, 43-min stuck synth).
// Post-fix the next Synthesize on the same engine completes in < a few seconds.
func TestReal_ConsumerExit_NoWedge(t *testing.T) {
	e := sharedRealEngine(t)
	voice := ""
	if vs := e.catalog.listVoices("ru"); len(vs) > 0 {
		voice = vs[0].GetName()
	}

	// First synth: jam the sink, then cancel ctx mid-stream.
	sink := &wedgeSink{release: make(chan struct{})}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- e.Synthesize(ctx1, &enginev1.SynthRequest{
			Text:        "Съешь же ещё этих мягких французских булок да выпей чаю и не забудь спеть длинную песню чтобы заполнить буфер до краёв и заставить производителя остановиться в ожидании потребителя",
			Voice:       voice,
			UtteranceId: "wedge-test",
		}, sink)
	}()

	// Give RHVoice's worker time to fill the ringbuffer and park the
	// producer inside voicego_rb_write_blocking with no consumer in sight.
	time.Sleep(400 * time.Millisecond)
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
	case <-time.After(15 * time.Second):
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
	case <-time.After(15 * time.Second):
		t.Fatal("post-wedge Synthesize never returned — engine WEDGED (live-bug shape)")
	}
}

// TestReal_ConsumerExit_SustainedStorm reproduces the GUI-speed Orca
// navigation pattern: rapid SPEAK + mid-stream ctx cancel cycles, voice
// rotation, sustained for a real burst count. Each cycle exits the consumer
// mid-synth so the producer-abort path is exercised under load. If the fix
// regresses the engine wedges within the first few cycles; with the fix the
// whole storm finishes in ~tens of seconds.
func TestReal_ConsumerExit_SustainedStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("sustained storm: skip in -short")
	}
	e := sharedRealEngine(t)

	// Pull a small voice rotation from the catalogue. RHVoice catalogues are
	// typically small (a few ru / en voices) — rotate over whatever exists.
	seen := map[string]bool{}
	rotation := []string{}
	for _, lang := range []string{"ru", "en", "en-gb", "en-us"} {
		for _, v := range e.catalog.listVoices(lang) {
			name := v.GetName()
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			rotation = append(rotation, name)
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
		case <-time.After(3 * time.Second):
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
		case <-time.After(10 * time.Second):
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
	case <-time.After(15 * time.Second):
		t.Fatal("post-storm Synthesize never returned — engine WEDGED after storm")
	}
}
