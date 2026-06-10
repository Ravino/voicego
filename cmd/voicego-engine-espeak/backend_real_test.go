//go:build espeak_real

package main

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// REAL-BACKEND TEST MODEL: classic libespeak is process-global and one-shot
// (espeak_Initialize once, espeak_Terminate once). In production this plugin is
// one engine per process. So these real tests SHARE a single engine (built once,
// never terminated mid-suite) rather than constructing one per test —
// terminating espeak between tests would wedge subsequent synths.
var (
	realEngOnce sync.Once
	realEng     *espeakEngine
)

func sharedRealEngine(t *testing.T) *espeakEngine {
	t.Helper()
	realEngOnce.Do(func() {
		cfg, _ := loadConfig("")
		// classic espeak_Initialize's path arg wants the PARENT of espeak-data
		// (it appends "espeak-data" itself), so the value is the directory that
		// CONTAINS espeak-data — NOT the espeak-data dir. Leaving it "" (the
		// compiled-in default) also works on this host.
		cfg.voiceDataPath = "/usr/lib/x86_64-linux-gnu"
		realEng = newEngine(cfg, slog.New(slog.DiscardHandler))
		if err := realEng.init(); err != nil {
			t.Fatalf("init real classic espeak: %v", err)
		}
	})
	if realEng == nil {
		t.Fatal("shared real engine not initialised")
	}
	return realEng
}

// timingSink records the wall time of the first WritePCM relative to a start.
// The cancel-path test reads firstAt/gotFirst from a different goroutine than
// the one calling WritePCM, so the first-chunk fields are guarded for
// concurrent observation. Sequential callers (the existing TestReal_* tests)
// are unaffected.
type timingSink struct {
	start       time.Time
	firstAtNS   atomic.Int64 // ns since start; 0 until first PCM lands
	gotFirstFlg atomic.Bool
	mu          sync.Mutex
	totalPCM    int
	markNames   []string
}

func (s *timingSink) WritePCM(pcm []byte, _, _ uint32, _ enginev1.PCMFormat) error {
	if s.gotFirstFlg.CompareAndSwap(false, true) {
		s.firstAtNS.Store(int64(time.Since(s.start)))
	}
	s.mu.Lock()
	s.totalPCM += len(pcm)
	s.mu.Unlock()
	return nil
}
func (s *timingSink) Mark(name string) error {
	s.mu.Lock()
	s.markNames = append(s.markNames, name)
	s.mu.Unlock()
	return nil
}
func (s *timingSink) Progress(uint32) error { return nil }

// gotFirst reports whether at least one PCM chunk has been observed.
func (s *timingSink) gotFirst() bool { return s.gotFirstFlg.Load() }

// firstAt returns the first-chunk latency (0 until gotFirst is true).
func (s *timingSink) firstAt() time.Duration { return time.Duration(s.firstAtNS.Load()) }

// totalBytes returns the PCM byte total observed so far.
func (s *timingSink) totalBytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.totalPCM
}

// marks returns a copy of the index-mark names observed so far.
func (s *timingSink) marks() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.markNames))
	copy(out, s.markNames)
	return out
}

// TestReal_Catalogue records the REAL classic espeak catalogue shape (the
// Phase-4 lesson): wire codes are per-voice language tags, voice names are the
// internal names accepted by SetVoiceByName. classic espeak names en → "default"
// and ru → "russian" (DISTINCT from espeak-ng's "en"/"Russian"), and bare "en"
// IS present (unlike espeak-ng, which only has "en-us"/"en-gb").
func TestReal_Catalogue(t *testing.T) {
	e := sharedRealEngine(t)
	langs := e.catalog.listLanguages()
	voices := e.catalog.listVoices("")
	t.Logf("real classic catalogue: %d languages, %d voices", len(langs), len(voices))
	if e.sampleRate != 22050 {
		t.Errorf("native rate = %d, want 22050", e.sampleRate)
	}
	if len(voices) == 0 {
		t.Fatal("expected a non-empty real catalogue")
	}
	// classic espeak HAS a bare "en" wire code (the catalogue maps it to "default").
	if !e.catalog.hasLanguage("en") {
		t.Error("expected wire language 'en' in the classic catalogue")
	}
	enVoices := e.catalog.listVoices("en")
	if len(enVoices) == 0 {
		t.Fatal("expected en voices")
	}
	var foundDefault bool
	for _, v := range enVoices {
		if v.GetName() == "default" {
			foundDefault = true
		}
	}
	if !foundDefault {
		t.Errorf("expected classic en voice 'default', en voices = %v", voiceNames(enVoices))
	}
	// ru → "russian".
	ruVoices := e.catalog.listVoices("ru")
	if len(ruVoices) == 0 {
		t.Fatal("expected ru voices")
	}
	var foundRussian bool
	for _, v := range ruVoices {
		if v.GetName() == "russian" {
			foundRussian = true
		}
	}
	if !foundRussian {
		t.Errorf("expected classic ru voice 'russian', ru voices = %v", voiceNames(ruVoices))
	}
	t.Logf("classic en voice 'default' present=%v, ru voice 'russian' present=%v", foundDefault, foundRussian)
}

func voiceNames(vs []*enginev1.Voice) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.GetName())
	}
	return out
}

// TestReal_FirstChunkTiming is the 4.9 real synthesis sanity for the
// BACK-TO-BACK-WITHOUT-CANCEL scenario: 5 sequential SPEAKs through the engine,
// each waiting on the previous to finish. It REPORTS PER-RUN AND MEDIAN/MAX,
// NEVER "best of N" (which masks the steady-state reuse cost — the recurring
// Phase-2 multi-utterance lesson: ≥3 sequential utterances on ONE cached sink,
// best-of-N hides the head-of-line distribution behind a one-shot warm number).
//
// What this measures: the serializer's head-of-line invariant for classic
// libespeak. ~30-34ms per run is the INTRINSIC libespeak per-reuse cost on
// Debian 13 libespeak 1.48, NOT a v2 serializer artifact — siblings on the
// SAME serializer architecture (espeak-ng, rhvoice) hold flat at ~2-5ms
// steady-state in their own TestReal_FirstChunkTiming_PerRun tests. See the
// PARALLELISM=1 paragraph at the top of backend_real.go.
//
// CI assertion: each run < 50ms (SPEC §13 p99 ceiling). Cancel-then-speak
// does NOT meaningfully reduce this on classic — see
// TestReal_CancelThenSpeak_FirstChunk and its doc-comment reference.
func TestReal_FirstChunkTiming(t *testing.T) {
	e := sharedRealEngine(t)

	const runs = 5
	firstChunks := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		sink := &timingSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog",
			Voice:       "default",
			UtteranceId: "real-timing",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirst() || sink.totalBytes() == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		fc := sink.firstAt()
		firstChunks = append(firstChunks, fc)
		t.Logf("run %d (voice default): first-chunk=%s totalPCM=%d bytes", i, fc, sink.totalBytes())
	}

	// Per-run assertion: each back-to-back run < 50ms (CI margin over the
	// ~30-40ms steady-state head-of-line cost).
	for i, fc := range firstChunks {
		if fc > 50*time.Millisecond {
			t.Errorf("run %d first-chunk %s exceeds 50ms CI margin", i, fc)
		}
	}

	// Median/max summary line — the truthful steady-state distribution.
	// Future regressions visible at a glance; NO best-of-N reporting.
	sorted := append([]time.Duration(nil), firstChunks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	median := sorted[len(sorted)/2]
	max := sorted[len(sorted)-1]
	min := sorted[0]
	t.Logf("REAL classic espeak first-chunk over %d back-to-back runs (no cancel): median=%s max=%s min=%s all=%v",
		runs, median, max, min, firstChunks)
}

// TestReal_CancelThenSpeak_FirstChunk simulates the Orca-style keypress
// interrupt: utterance N is in flight, fire Cancel, immediately SPEAK N+1,
// measure first-chunk of N+1. See the doc comment block at the top of
// backend_real.go (CANCEL-THEN-SPEAK DOES NOT MEANINGFULLY HELP ON CLASSIC):
// this test documents that cancel does NOT magically speed up classic
// libespeak — kept as a regression guard against further degradation at the
// SPEC §13 50 ms p99 ceiling, NOT as a fast-path claim.
//
// Asserts: first-chunk of every cancel-then-speak iteration < 50 ms (SPEC §13
// regression guard). Empirically the path runs 19-32 ms per iteration on
// Debian 13 libespeak 1.48 — overlapping the back-to-back distribution.
func TestReal_CancelThenSpeak_FirstChunk(t *testing.T) {
	e := sharedRealEngine(t)

	// Text long enough for synth to still be in flight when we cancel —
	// classic espeak takes >50ms to synthesize this much.
	const longText = "the quick brown fox jumps over the lazy dog several times in succession and then keeps going with more words"
	const iterations = 5
	const slo = 50 * time.Millisecond

	firstChunks := make([]time.Duration, 0, iterations)

	for i := 0; i < iterations; i++ {
		// Utterance N: launch in a goroutine, wait until we see first PCM, then
		// cancel. The Synthesize call returns context.Canceled-or-similar once
		// the cancel path unblocks the worker.
		uttID := "cancel-victim"
		sinkN := &timingSink{start: time.Now()}
		ctxN, cancelN := context.WithCancel(context.Background())
		synthNDone := make(chan struct{})
		go func() {
			defer close(synthNDone)
			_ = e.Synthesize(ctxN, &enginev1.SynthRequest{
				Text:        longText,
				Voice:       "default",
				UtteranceId: uttID,
			}, sinkN)
		}()

		// Wait until utterance N is genuinely producing PCM (i.e. inside synth's
		// mutation window). No sleeps — poll the sink's atomic flag with a
		// deadline, then bail if synth N somehow completed before producing
		// (would mean text was too short, which would defeat the test).
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	waitFirst:
		for {
			if sinkN.gotFirst() {
				break waitFirst
			}
			select {
			case <-waitCtx.Done():
				waitCancel()
				cancelN()
				<-synthNDone
				t.Fatalf("iter %d: utterance N never produced first chunk within 2s — text too short or synth never started?", i)
			case <-synthNDone:
				waitCancel()
				t.Fatalf("iter %d: utterance N finished before any cancel happened — text not long enough to exercise the cancel path", i)
			default:
				// Brief yield without a fixed sleep; the C ringbuffer typically
				// delivers the first batch within ~5ms of espeak_Synth start.
				time.Sleep(200 * time.Microsecond)
			}
		}
		waitCancel()

		// Fire the engine-level Cancel — the real Orca interrupt path. The SDK
		// also cancels the Synthesize ctx in production; mirror that here so the
		// consume loop exits promptly.
		if _, err := e.Cancel(context.Background(), uttID); err != nil {
			cancelN()
			<-synthNDone
			t.Fatalf("iter %d: engine.Cancel: %v", i, err)
		}
		cancelN()
		<-synthNDone

		// Utterance N+1: immediately speak. THIS is the measurement — the
		// first-chunk latency from the call site, mirroring Orca's "speak the
		// new thing under the keypress" path. We capture t0 the instant before
		// Synthesize so the sink's firstAt is measured from the same wall clock.
		sinkNext := &timingSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "next phrase",
			Voice:       "default",
			UtteranceId: "cancel-then-speak-next",
		}, sinkNext)
		if err != nil {
			t.Fatalf("iter %d: Synthesize N+1: %v", i, err)
		}
		if !sinkNext.gotFirst() || sinkNext.totalBytes() == 0 {
			t.Fatalf("iter %d: N+1 produced no PCM", i)
		}

		fc := sinkNext.firstAt()
		firstChunks = append(firstChunks, fc)
		t.Logf("iter %d cancel-then-speak: first-chunk=%s totalPCM=%d bytes", i, fc, sinkNext.totalBytes())

		if fc > slo {
			t.Errorf("iter %d: cancel-then-speak first-chunk %s exceeds %s regression guard (SPEC §13 p99 ceiling)", i, fc, slo)
		}
	}

	// Distribution summary — median/max over all iterations, never best-of-N.
	sorted := append([]time.Duration(nil), firstChunks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	median := sorted[len(sorted)/2]
	max := sorted[len(sorted)-1]
	min := sorted[0]
	t.Logf("REAL classic espeak cancel-then-speak first-chunk over %d iters (regression guard, NOT a fast-path claim): median=%s max=%s min=%s all=%v guard=%s",
		iterations, median, max, min, firstChunks, slo)
}

// TestReal_Params exercises the -100..100 → native mapping through a real synth
// at the extremes (must not error; produces audio).
func TestReal_Params(t *testing.T) {
	e := sharedRealEngine(t)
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
			Text: "parameter test", Voice: "default",
			Rate: tc.rate, Pitch: tc.pitch, Volume: tc.vol,
			UtteranceId: "real-params-" + tc.name,
		}, sink)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if sink.totalBytes() == 0 {
			t.Errorf("%s: no PCM", tc.name)
		}
	}
}

// TestReal_IndexMark exercises a real SSML <mark> through classic libespeak.
func TestReal_IndexMark(t *testing.T) {
	e := sharedRealEngine(t)
	sink := &timingSink{start: time.Now()}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        `hello <mark name="m1"/> world <mark name="m2"/> end`,
		Voice:       "default",
		Ssml:        true,
		UtteranceId: "real-mark",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	got := sink.marks()
	t.Logf("real classic marks surfaced: %v", got)
	if len(got) < 2 {
		t.Errorf("expected >=2 index marks, got %v", got)
	}
}

// TestReal_PunctuationCapitals is the classic-vs-ng difference proof: classic
// libespeak's espeak_SetParameter ACCEPTS PUNCTUATION + CAPITALS (returns EE_OK),
// unlike espeak-ng 1.52 (Finding-1). We init a fresh-config engine through the
// real backend with non-default modes and assert init does not fail. (Shares the
// process-global espeak, so this only checks the SetParameter calls succeed via
// the backend directly — the shared engine is already initialised, so call the
// backend setters directly.)
func TestReal_PunctuationCapitals(t *testing.T) {
	e := sharedRealEngine(t)
	if err := e.backend.setPunctuation(punctSome); err != nil {
		t.Errorf("classic setPunctuation(some) should succeed (EE_OK), got %v", err)
	}
	if err := e.backend.setCapitals(2); err != nil {
		t.Errorf("classic setCapitals(2) should succeed (EE_OK), got %v", err)
	}
	if err := e.backend.setGap(3); err != nil {
		t.Errorf("classic setGap(3) should succeed (EE_OK), got %v", err)
	}
	// Restore defaults so subsequent shared-engine tests are unaffected.
	_ = e.backend.setPunctuation(punctNone)
	_ = e.backend.setCapitals(0)
	_ = e.backend.setGap(0)
}

// wedgeSink is a Sink whose WritePCM blocks until released or aborted. It
// pins the producer-abort regression on the REAL classic-libespeak backend
// by simulating an SSIP client disconnect mid-stream (gRPC ctx cancel
// arrives while libespeak's synth callback is parked in
// voicego_espeakc_write_blocking).
type wedgeSink struct {
	release chan struct{}
	mu      sync.Mutex
	pcm     int
}

func (s *wedgeSink) WritePCM(pcm []byte, _, _ uint32, _ enginev1.PCMFormat) error {
	<-s.release
	s.mu.Lock()
	s.pcm += len(pcm)
	s.mu.Unlock()
	return nil
}
func (s *wedgeSink) Mark(string) error     { return nil }
func (s *wedgeSink) Progress(uint32) error { return nil }

// TestReal_ConsumerExit_NoWedge pins the 2026-06-08 live-bug fix on the
// REAL classic-libespeak backend (port from the espeak-ng sibling). This
// is the bug behind owner's prior "vanilla cancel-from-Orca-settings died"
// symptom. When the consumer abandons mid-synth (ctx cancel), the C
// producer parked in voicego_espeakc_write_blocking MUST be unparked
// promptly (via the ringbuffer cancel flag raised from Synthesize) so the
// serializer's synchronize() returns and the engine survives. Pre-fix this
// hung the plugin (the espeak-ng equivalent was owner's pid 662601, 43-min
// stuck synth). Post-fix the next Synthesize on the same engine completes
// in < a few seconds.
func TestReal_ConsumerExit_NoWedge(t *testing.T) {
	e := sharedRealEngine(t)

	// First synth: jam the sink, then cancel ctx mid-stream.
	sink := &wedgeSink{release: make(chan struct{})}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- e.Synthesize(ctx1, &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog and then some more long text to fill the ringbuffer up to the brim so the producer parks waiting on the consumer to drain",
			Voice:       "default",
			UtteranceId: "wedge-test",
		}, sink)
	}()

	// Give classic espeak's worker time to fill the ringbuffer and park the
	// producer inside voicego_espeakc_write_blocking with no consumer in sight.
	time.Sleep(300 * time.Millisecond)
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
			Voice:       "default",
			UtteranceId: "post-wedge",
		}, sink2)
	}()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("post-wedge Synthesize returned error: %v", err)
		}
		if sink2.totalBytes() == 0 {
			t.Fatal("post-wedge Synthesize produced zero PCM — engine state corrupted")
		}
		t.Logf("post-wedge Synthesize: first-chunk=%s totalPCM=%d", sink2.firstAt(), sink2.totalBytes())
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

	// Pull a small voice rotation from the catalogue.
	seen := map[string]bool{}
	rotation := []string{}
	for _, lang := range []string{"en", "en-us", "fr", "ru", "de", "es", "it"} {
		for _, v := range e.catalog.listVoices(lang) {
			name := v.GetName()
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			rotation = append(rotation, name)
			break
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
		if sink.totalBytes() == 0 {
			t.Fatal("post-storm Synthesize produced zero PCM — engine state corrupted")
		}
		t.Logf("post-storm clean cycle: first-chunk=%s totalPCM=%d", sink.firstAt(), sink.totalBytes())
	case <-time.After(15 * time.Second):
		t.Fatal("post-storm Synthesize never returned — engine WEDGED after storm")
	}
}
