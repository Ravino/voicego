//go:build piper_real

// Real-backend tests for the piper plugin. These drive the live sherpa-onnx
// OfflineTts + GenerateWithCallback path against the model bundle the owner
// downloaded into /tmp/sherpapiper/vits-piper-en_US-amy-low (re-fetchable from
// the sherpa-onnx releases page; tests SKIP cleanly when absent).
//
// Hardline discipline (Phase-2 reuse-masking lesson, institutionalised across
// the 4.7/4.8/4.9 plugins): PER-RUN reporting only, NO best-of-N. Every
// sequential run is logged with its first-callback latency + segment count.
// The owner reads the distribution and the trace shape — not a single
// optimistic number. The 4.10 research code is GONE; its per-run shape is
// reborn here as the regression tests.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

const (
	// testModelsPath is the directory the owner pre-populated with the research
	// voice (re-fetchable from sherpa-onnx releases, vits-piper-en_US-amy-low
	// tarball). Tests skip if absent.
	testModelsPath = "/tmp/sherpapiper"
	// testVoice is the bundle name the research used. en_US-amy-low is the
	// .onnx STEM (NOT the bundle dir "vits-piper-en_US-amy-low").
	testVoice = "en_US-amy-low"
)

// REAL-BACKEND TEST MODEL: the engine layer + the LRU + the serializer are
// re-entrant across these tests; the sharedRealEngine is opened once per binary
// run, init scans models_path, and individual tests Synthesize against it. The
// engine.Shutdown is run at suite end via t.Cleanup on the first caller.
var (
	realEngOnce sync.Once
	realEng     *piperEngine
	realEngErr  error
)

func sharedRealEngine(t *testing.T) *piperEngine {
	t.Helper()
	realEngOnce.Do(func() {
		if _, err := os.Stat(testModelsPath); err != nil {
			realEngErr = err
			return
		}
		cfg, _ := loadConfig("")
		cfg.modelsPath = testModelsPath
		// Default NumThreads=4 per owner-frozen direction. The smoke test below
		// opens its own engines for the sweep.
		eng := newEngine(cfg, slog.New(slog.DiscardHandler))
		if err := eng.init(); err != nil {
			realEngErr = err
			return
		}
		realEng = eng
	})
	if realEngErr != nil {
		t.Skipf("piper real: models_path %q unavailable: %v", testModelsPath, realEngErr)
	}
	return realEng
}

// timingSink records the wall time of the first WritePCM relative to a start +
// the total per-segment trace. mu guards every field so the cancel-path tests
// can safely poll gotFirst from a goroutine other than the one running
// Synthesize (sherpa-onnx fires the per-segment callback synchronously on the
// serializer goroutine, distinct from the test goroutine).
type timingSink struct {
	start time.Time

	mu       sync.Mutex
	firstAt  time.Duration
	gotFirst bool
	pcmCalls int
	totalPCM int
	rate     uint32
	segTimes []time.Duration
}

func (s *timingSink) WritePCM(pcm []byte, rate, _ uint32, _ enginev1.PCMFormat) error {
	now := time.Since(s.start)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.gotFirst {
		s.firstAt = now
		s.gotFirst = true
	}
	s.segTimes = append(s.segTimes, now)
	s.pcmCalls++
	s.totalPCM += len(pcm)
	s.rate = rate
	return nil
}

func (s *timingSink) Mark(string) error     { return nil }
func (s *timingSink) Progress(uint32) error { return nil }

// gotFirstSafe is the synchronised read used by cancel-path polling loops.
func (s *timingSink) gotFirstSafe() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gotFirst
}

// TestReal_Catalogue records the real scanned catalogue: at minimum the
// owner's amy-low voice must be present, at the .onnx stem name, with a 16000
// native rate hint.
func TestReal_Catalogue(t *testing.T) {
	e := sharedRealEngine(t)
	all := e.catalog.listVoices("")
	t.Logf("real catalogue: %d voices, %d languages", len(all), len(e.catalog.listLanguages()))
	if len(all) == 0 {
		t.Fatal("expected a non-empty real catalogue")
	}
	if !e.catalog.hasVoice(testVoice) {
		t.Errorf("expected voice %q in catalogue", testVoice)
	}
	if b := e.catalog.bundleFor(testVoice); b != nil {
		t.Logf("voice %q: language=%q country=%q rate_hint=%d", b.Name, b.Language, b.Country, b.SampleRateHint)
		if b.SampleRateHint != 16000 {
			t.Errorf("rate hint = %d, want 16000 (amy-low native)", b.SampleRateHint)
		}
	}
}

// TestReal_FirstChunkTiming_PerRun is the screenreader-critical case on the
// REAL piper path: 5 sequential Synthesize calls on the SHARED engine with the
// default NumThreads=4 (owner-frozen). EACH RUN's first-chunk latency is
// logged; median/max/min summary at the end. NO best-of-N. NO sub-50ms
// assertion (piper is the QUALITY tier — §13 latency carve-out: ~70ms@NT4 is
// the honest characterisation). The owner reads the distribution.
func TestReal_FirstChunkTiming_PerRun(t *testing.T) {
	e := sharedRealEngine(t)

	const runs = 5
	firstChunks := make([]time.Duration, 0, runs)
	for i := range runs {
		sink := &timingSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "Document loaded.",
			Voice:       testVoice,
			UtteranceId: "real-piper-perrun",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirst || sink.totalPCM == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		t.Logf("run %d: first-chunk=%s pcm-calls=%d totalPCM=%d rate=%d",
			i, sink.firstAt, sink.pcmCalls, sink.totalPCM, sink.rate)
		firstChunks = append(firstChunks, sink.firstAt)
	}

	sorted := append([]time.Duration(nil), firstChunks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	median := sorted[len(sorted)/2]
	max := sorted[len(sorted)-1]
	min := sorted[0]
	t.Logf("REAL piper first-chunk over %d back-to-back runs @ NumThreads=%d: median=%s max=%s min=%s all=%v",
		runs, e.cfg.numThreads, median, max, min, firstChunks)
}

// TestReal_LongText_PerSentenceStreaming is the per-sentence streaming proof
// on the REAL path: a multi-sentence paragraph MUST produce ≥2 WritePCM calls
// (one per sentence, under MaxNumSentences=1). Logs per-segment timing so the
// owner sees the inter-sentence interval — the directly-observable evidence
// that sentence streaming works at the model surface.
//
// If this test sees only 1 segment, the per-sentence streaming model-limit
// described in doc.go has changed — STOP-and-discuss.
func TestReal_LongText_PerSentenceStreaming(t *testing.T) {
	e := sharedRealEngine(t)

	const longText = "The quick brown fox jumps over the lazy dog. " +
		"This paragraph is intentionally several sentences long so that the " +
		"VITS model has natural sentence boundaries to break on. " +
		"Latency for the first audible chunk is what we measure here."

	sink := &timingSink{start: time.Now()}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        longText,
		Voice:       testVoice,
		UtteranceId: "real-piper-long",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if !sink.gotFirst || sink.totalPCM == 0 {
		t.Fatal("no PCM produced")
	}
	t.Logf("long-text: first-chunk=%s pcm-calls=%d totalPCM=%d trace=%v",
		sink.firstAt, sink.pcmCalls, sink.totalPCM, sink.segTimes)

	if sink.pcmCalls < 2 {
		t.Errorf("expected ≥2 WritePCM calls (per-sentence streaming), got %d — has the sherpa-onnx callback model changed?",
			sink.pcmCalls)
	}
}

// TestReal_NumThreadsSmoke runs the short-text scenario across a small
// NumThreads sweep (1, 4, 8) so the owner can confirm the NT=4 default lands
// at the expected ~70ms steady-state. NOT exhaustive — the research path
// covered the full sweep; this is a regression smoke. Each sweep value opens
// its OWN engine so the LRU+NumThreads configuration is fresh per sweep.
func TestReal_NumThreadsSmoke(t *testing.T) {
	if _, err := os.Stat(testModelsPath); err != nil {
		t.Skipf("piper real: models_path %q unavailable: %v", testModelsPath, err)
	}
	for _, nt := range []int{1, 4, 8} {
		t.Run("nt"+itoa(nt), func(t *testing.T) {
			cfg, _ := loadConfig("")
			cfg.modelsPath = testModelsPath
			cfg.numThreads = nt
			eng := newEngine(cfg, slog.New(slog.DiscardHandler))
			if err := eng.init(); err != nil {
				t.Fatalf("init nt=%d: %v", nt, err)
			}
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_ = eng.Shutdown(ctx)
			}()

			const runs = 3
			firstChunks := make([]time.Duration, 0, runs)
			for i := range runs {
				sink := &timingSink{start: time.Now()}
				err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
					Text:  "Smoke test.",
					Voice: testVoice,
				}, sink)
				if err != nil {
					t.Fatalf("nt=%d run %d: %v", nt, i, err)
				}
				if !sink.gotFirst || sink.totalPCM == 0 {
					t.Fatalf("nt=%d run %d: no PCM", nt, i)
				}
				firstChunks = append(firstChunks, sink.firstAt)
				t.Logf("nt=%d run %d: first-chunk=%s pcm-calls=%d", nt, i, sink.firstAt, sink.pcmCalls)
			}
			sorted := append([]time.Duration(nil), firstChunks...)
			sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
			t.Logf("nt=%d distribution: median=%s max=%s min=%s all=%v",
				nt, sorted[len(sorted)/2], sorted[len(sorted)-1], sorted[0], firstChunks)
		})
	}
}

// TestReal_CtxCancel — cancel mid-paragraph via ctx; the emit closure observes
// ctx.Done() inside sherpa's callback and returns false ⇒ sherpa unwinds at
// the next segment boundary ⇒ Synthesize returns context.Canceled.
func TestReal_CtxCancel(t *testing.T) {
	e := sharedRealEngine(t)

	const longText = "Sentence one. Sentence two. Sentence three. Sentence four. Sentence five. Sentence six."
	ctx, cancel := context.WithCancel(context.Background())
	sink := &timingSink{start: time.Now()}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{
			Text:        longText,
			Voice:       testVoice,
			UtteranceId: "real-piper-cancel",
		}, sink)
	}()

	// Wait for first sentence to land then cancel. gotFirstSafe takes the
	// sink mutex so this poll does not race with the serializer's WritePCM.
	deadline := time.After(5 * time.Second)
	for !sink.gotFirstSafe() {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("first chunk never arrived within 5s")
		default:
			time.Sleep(1 * time.Millisecond)
		}
	}
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Error("expected ctx.Err() after cancel, got nil")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Synthesize did not return within 5s of cancel — sherpa unwind hung?")
	}
}

// itoa: small stdlib avoidance to keep test deps trivial.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	n := len(buf)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		n--
		buf[n] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		n--
		buf[n] = '-'
	}
	return string(buf[n:])
}
