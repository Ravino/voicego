//go:build piper_real

// Real-backend C1 / C3 instrumentation: the "screenreader latency
// decomposition" tests for the piper plugin. Distinct from
// backend_real_test.go so the sharedRealEngine there stays opaque to the
// trace-collecting harness here (these tests open their OWN engines so the
// LRU state is fresh per scenario and the trace stages are unambiguous).
//
// What we measure here:
//   C1 (cold vs warm decomposition):  cold = first SPEAK on a freshly-opened
//       engine ⇒ stages observe lru_miss_model_load_done + generate_start +
//       first_pcm_callback + first_write_pcm. warm = second SPEAK on the same
//       voice ⇒ lru_hit + generate_start + ... (no model_load phase).
//   C3 (NumThreads sweep):  three NumThreads values (1, 4, 8) on the same
//       text; per-value steady-state first-chunk distribution.
//
// All tests SKIP when the model bundle is absent (same convention as
// backend_real_test.go). Logger output is JSON to a per-test bytes.Buffer so
// the trace lines can be parsed back out for assertion + summary logging.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// traceRecord is one decoded "trace.firstchunk" line from a captured JSON log.
type traceRecord struct {
	ID      uint64
	Stage   string
	DtUs    int64
	PhaseUs int64
	Bytes   int
	Voice   string
}

// parseTraceLines walks every JSON object in buf, returning those whose msg
// is "trace.firstchunk" in the order they were emitted.
func parseTraceLines(t *testing.T, buf *bytes.Buffer) []traceRecord {
	t.Helper()
	var out []traceRecord
	dec := json.NewDecoder(strings.NewReader(buf.String()))
	for dec.More() {
		var raw map[string]any
		if err := dec.Decode(&raw); err != nil {
			break
		}
		if msg, _ := raw["msg"].(string); msg != "trace.firstchunk" {
			continue
		}
		rec := traceRecord{}
		if v, ok := raw["id"].(float64); ok {
			rec.ID = uint64(v)
		}
		if v, ok := raw["stage"].(string); ok {
			rec.Stage = v
		}
		if v, ok := raw["dt_us"].(float64); ok {
			rec.DtUs = int64(v)
		}
		if v, ok := raw["phase_us"].(float64); ok {
			rec.PhaseUs = int64(v)
		}
		if v, ok := raw["bytes"].(float64); ok {
			rec.Bytes = int(v)
		}
		if v, ok := raw["voice"].(string); ok {
			rec.Voice = v
		}
		out = append(out, rec)
	}
	return out
}

// withTraceEnabled flips the trace gate ON for the duration of fn and restores
// the prior state on exit. The package-level atomic is the same one init()
// reads from the env var; tests can drive it directly.
func withTraceEnabled(t *testing.T, fn func()) {
	t.Helper()
	prev := traceEnabled.Load()
	traceEnabled.Store(true)
	defer traceEnabled.Store(prev)
	fn()
}

// openRealEngine constructs a fresh engine with the given numThreads + LRU cap
// + JSON logger. Returns the engine + the buffer for trace inspection.
func openRealEngine(t *testing.T, numThreads, lruCap int) (*piperEngine, *bytes.Buffer) {
	t.Helper()
	if _, err := os.Stat(testModelsPath); err != nil {
		t.Skipf("piper real: models_path %q unavailable: %v", testModelsPath, err)
	}
	cfg, _ := loadConfig("")
	cfg.modelsPath = testModelsPath
	cfg.numThreads = numThreads
	cfg.voiceLRUCap = lruCap
	buf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	eng := newEngine(cfg, logger)
	if err := eng.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = eng.Shutdown(ctx)
	})
	return eng, buf
}

// stageMap pivots a trace into stage→dtUs for one id. Missing stages map to 0.
func stageMap(records []traceRecord, id uint64) map[string]int64 {
	m := make(map[string]int64)
	for _, r := range records {
		if r.ID != id {
			continue
		}
		m[r.Stage] = r.DtUs
	}
	return m
}

// TestReal_C1_ColdWarmDecomposition is the headline diagnostic: capture the
// per-stage trace for ONE cold SPEAK followed by ONE warm SPEAK and print the
// table the design doc asks for (stage / cold ms / warm ms).
func TestReal_C1_ColdWarmDecomposition(t *testing.T) {
	withTraceEnabled(t, func() {
		eng, buf := openRealEngine(t, 4, 4)

		// Cold SPEAK — voice has never been opened.
		sink := &timingSink{start: time.Now()}
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:  "Document loaded.",
			Voice: testVoice,
		}, sink); err != nil {
			t.Fatalf("cold synth: %v", err)
		}
		coldFirstChunk := sink.firstAt

		// Warm SPEAK — same voice, cached handle.
		sink2 := &timingSink{start: time.Now()}
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:  "Document loaded.",
			Voice: testVoice,
		}, sink2); err != nil {
			t.Fatalf("warm synth: %v", err)
		}
		warmFirstChunk := sink2.firstAt

		records := parseTraceLines(t, buf)
		if len(records) == 0 {
			t.Fatal("no trace.firstchunk records captured — VOICEGO_TRACE_FIRSTCHUNK gate may be off in this run")
		}
		// Identify the cold + warm ids (first two distinct ids).
		var coldID, warmID uint64
		seen := map[uint64]bool{}
		for _, r := range records {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			if coldID == 0 {
				coldID = r.ID
			} else if warmID == 0 {
				warmID = r.ID
			}
		}
		if coldID == 0 || warmID == 0 {
			t.Fatalf("expected 2 trace ids, got %v", seen)
		}
		coldStages := stageMap(records, coldID)
		warmStages := stageMap(records, warmID)

		t.Logf("REAL piper SPEAK→first-PCM decomposition (NumThreads=%d, voice=%s):", eng.cfg.numThreads, testVoice)
		t.Logf("  stage                            cold_us    warm_us")
		t.Logf("  ----------------------------------------------------")
		for _, stage := range []string{
			"synth_enter",
			"cmd_enqueued",
			"serializer_dequeue",
			"sanitize_done",
			"lru_hit",
			"lru_miss_model_load_done",
			"generate_start",
			"first_pcm_callback",
			"first_write_pcm",
		} {
			t.Logf("  %-32s %8d   %8d", stage, coldStages[stage], warmStages[stage])
		}
		t.Logf("  total_first_chunk                %8s   %8s",
			coldFirstChunk.Truncate(time.Microsecond),
			warmFirstChunk.Truncate(time.Microsecond))

		// Sanity assertions.
		if _, ok := coldStages["lru_miss_model_load_done"]; !ok {
			t.Error("cold trace missing lru_miss_model_load_done — cold path did not load model?")
		}
		if _, ok := warmStages["lru_hit"]; !ok {
			t.Error("warm trace missing lru_hit — warm path did not reuse cached handle?")
		}
		if warmFirstChunk >= coldFirstChunk {
			t.Errorf("warm first-chunk (%s) should be < cold first-chunk (%s) — LRU not effective?",
				warmFirstChunk, coldFirstChunk)
		}
	})
}

// TestReal_C2_LangSwitchStorm is the C2 regression: at the SHIPPED default
// voice_lru_cap=4 a 6-flip rotation between two voices opens each model
// ONCE. The previous cap=1 default re-loaded on every flip — this test would
// have failed with that default. PCM byte counts logged per turn so the owner
// sees the audio actually flowed on every flip.
func TestReal_C2_LangSwitchStorm(t *testing.T) {
	eng, _ := openRealEngine(t, 4, defaultVoiceLRUCap)

	// We need TWO voices for this to be meaningful. Skip cleanly if the second
	// is not on the host.
	const voiceA = "en_US-amy-low"
	const voiceB = "ru_RU-denis-medium"
	if !eng.catalog.hasVoice(voiceA) || !eng.catalog.hasVoice(voiceB) {
		t.Skipf("need both %s and %s in catalogue; have: %v",
			voiceA, voiceB, voiceNames(eng.catalog.listVoices("")))
	}

	rotation := []struct {
		voice, text string
	}{
		{voiceA, "Document loaded."},
		{voiceB, "Документ загружен."},
		{voiceA, "Saving document."},
		{voiceB, "Сохранение документа."},
		{voiceA, "Closing tab."},
		{voiceB, "Закрытие вкладки."},
	}
	durations := make([]time.Duration, 0, len(rotation))
	for i, turn := range rotation {
		sink := &timingSink{start: time.Now()}
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: turn.text, Voice: turn.voice,
		}, sink); err != nil {
			t.Fatalf("turn %d (%s): %v", i, turn.voice, err)
		}
		if !sink.gotFirst || sink.totalPCM == 0 {
			t.Errorf("turn %d (%s): no PCM produced", i, turn.voice)
		}
		t.Logf("turn %d voice=%s first-chunk=%s totalPCM=%d", i, turn.voice, sink.firstAt, sink.totalPCM)
		durations = append(durations, sink.firstAt)
	}

	// First two turns are the cold-loads (each voice loads once); turns 2..5
	// are warm — they MUST be substantially faster (the C2 win). The threshold
	// is loose: warm should be at least 4x faster than the median cold load
	// time. On the i7-1355U cold is typically 800-1500 ms; warm is 60-150 ms,
	// well past 4x.
	coldAvg := (durations[0] + durations[1]) / 2
	for i := 2; i < len(durations); i++ {
		if durations[i]*4 > coldAvg {
			t.Errorf("turn %d (warm) latency %s should be << coldAvg/4 (%s) — LRU cache not retaining across lang switch?",
				i, durations[i], coldAvg/4)
		}
	}
}

// TestReal_C3_NumThreadsSweep extends the existing TestReal_NumThreadsSmoke
// with a richer trace + a tabulated print of generate phase per NT value.
// NOT a benchmark — diagnostic only.
func TestReal_C3_NumThreadsSweep(t *testing.T) {
	if _, err := os.Stat(testModelsPath); err != nil {
		t.Skipf("piper real: models_path %q unavailable: %v", testModelsPath, err)
	}
	type row struct {
		nt                   int
		median, p95, min     time.Duration
		modelLoad            time.Duration
		generatePhase        time.Duration
		warmFirstChunkMedian time.Duration
	}
	results := make([]row, 0, 3)

	for _, nt := range []int{1, 2, 4, 8} {
		t.Run("nt"+itoa(nt), func(t *testing.T) {
			withTraceEnabled(t, func() {
				eng, buf := openRealEngine(t, nt, 4)
				// Warmup: load the model so subsequent runs are warm.
				warmupSink := &timingSink{start: time.Now()}
				if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
					Text: "Warmup.", Voice: testVoice,
				}, warmupSink); err != nil {
					t.Fatalf("warmup: %v", err)
				}
				const runs = 5
				warm := make([]time.Duration, 0, runs)
				for i := 0; i < runs; i++ {
					sink := &timingSink{start: time.Now()}
					if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
						Text:  "Document loaded.",
						Voice: testVoice,
					}, sink); err != nil {
						t.Fatalf("nt=%d run %d: %v", nt, i, err)
					}
					warm = append(warm, sink.firstAt)
				}
				sort.Slice(warm, func(i, j int) bool { return warm[i] < warm[j] })

				records := parseTraceLines(t, buf)
				// Pull the very first run's lru_miss_model_load_done phase + the
				// generate phase for a representative warm run.
				var modelLoad, genPhase time.Duration
				warmIDs := []uint64{}
				seen := map[uint64]bool{}
				for _, r := range records {
					if !seen[r.ID] {
						seen[r.ID] = true
						warmIDs = append(warmIDs, r.ID)
					}
					if r.Stage == "lru_miss_model_load_done" && r.PhaseUs > 0 && modelLoad == 0 {
						modelLoad = time.Duration(r.PhaseUs) * time.Microsecond
					}
				}
				// Generate phase = first_pcm_callback - generate_start on a warm id.
				if len(warmIDs) > 1 {
					warmID := warmIDs[1]
					m := stageMap(records, warmID)
					if g, ok := m["generate_start"]; ok {
						if f, ok := m["first_pcm_callback"]; ok {
							genPhase = time.Duration(f-g) * time.Microsecond
						}
					}
				}
				results = append(results, row{
					nt:                   nt,
					median:               warm[len(warm)/2],
					p95:                  warm[len(warm)*95/100],
					min:                  warm[0],
					modelLoad:            modelLoad,
					generatePhase:        genPhase,
					warmFirstChunkMedian: warm[len(warm)/2],
				})
				t.Logf("nt=%d: warm first-chunk median=%s p95=%s min=%s | cold model_load=%s | warm generate_phase=%s",
					nt, warm[len(warm)/2], warm[len(warm)*95/100], warm[0], modelLoad, genPhase)
			})
		})
	}
	if len(results) == 0 {
		return
	}
	t.Logf("REAL piper NumThreads sweep summary (voice=%s, governor=%s):",
		testVoice, readGovernor())
	t.Logf("  nt  median_warm   p95_warm     min_warm     model_load   generate_phase")
	t.Logf("  -----------------------------------------------------------------------")
	for _, r := range results {
		t.Logf("  %-2d  %-12s  %-11s  %-11s  %-11s  %s",
			r.nt,
			r.median.Truncate(time.Microsecond),
			r.p95.Truncate(time.Microsecond),
			r.min.Truncate(time.Microsecond),
			r.modelLoad.Truncate(time.Microsecond),
			r.generatePhase.Truncate(time.Microsecond),
		)
	}
}

// TestReal_C4_SanitizedTextPasses is the C4 PCM proof: feed a payload that
// previously would have spoken SSML aloud, and assert (a) generate() saw the
// sanitized text and (b) we got PCM (not an error). We can't easily assert
// the audio CONTENT is correct without a transcriber, but the byte count +
// per-sentence shape confirm the synth ran on the cleaned text.
func TestReal_C4_SanitizedTextPasses(t *testing.T) {
	eng, _ := openRealEngine(t, 4, 4)

	dirty := `<speak><mark name="orca-anchor-0"/>Document loaded.<mark name="orca-anchor-1"/></speak>`
	clean := "Document loaded."
	if got := sanitizeForPiper(dirty); got != clean {
		t.Fatalf("sanitizer unit pre-check: sanitizeForPiper(%q) = %q, want %q", dirty, got, clean)
	}

	// Run the dirty payload through Synthesize — the engine sanitizes
	// internally; if the sanitizer is wired correctly we get PCM and no error.
	dirtySink := &timingSink{start: time.Now()}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: dirty, Voice: testVoice,
	}, dirtySink); err != nil {
		t.Fatalf("dirty Synthesize: %v", err)
	}
	if dirtySink.totalPCM == 0 {
		t.Fatal("dirty payload produced no PCM (sanitizer wired? engine breaking on tags?)")
	}

	// Reference: same plain text through the same engine. Both must produce
	// audio of the same approximate length (give or take a small VITS noise
	// margin). The exact equality is unreasonable to assert against a
	// non-deterministic neural model, but a wild divergence would indicate the
	// sanitizer is changing the spoken content.
	cleanSink := &timingSink{start: time.Now()}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: clean, Voice: testVoice,
	}, cleanSink); err != nil {
		t.Fatalf("clean Synthesize: %v", err)
	}
	t.Logf("dirty: %d bytes PCM, %d calls | clean: %d bytes PCM, %d calls",
		dirtySink.totalPCM, dirtySink.pcmCalls, cleanSink.totalPCM, cleanSink.pcmCalls)
	// PCM length proxy: ratio should be within 20 % since the spoken content
	// is identical. VITS noise is bounded — the sentence boundary detector
	// produces deterministic chunking for fixed text.
	lo := cleanSink.totalPCM * 80 / 100
	hi := cleanSink.totalPCM * 120 / 100
	if dirtySink.totalPCM < lo || dirtySink.totalPCM > hi {
		t.Errorf("dirty-payload PCM length %d outside ±20%% of clean %d — sanitizer altering spoken content?",
			dirtySink.totalPCM, cleanSink.totalPCM)
	}
}

// rmsSink wraps timingSink with running RMS / peak amplitude statistics. The
// owner is blind, so the only acceptance signal for "speech was produced" is
// the numeric evidence — peak amplitude well above the noise floor, mean RMS
// in the expected range for synthesised speech. A pure-silence PCM stream
// would yield peak ≈ 0 and mean RMS ≈ 0; speech yields peak typically
// ≥ 0.15 (normalised) and mean RMS ~ 0.05-0.15.
type rmsSink struct {
	*timingSink

	pcmMu       sync.Mutex
	peakAbs     int16   // max |sample| seen
	sumSqSample float64 // running sum of sample^2
	sampleCount uint64  // running sample count
	// windowCount counts the number of distinct 20 ms RMS windows whose
	// RMS exceeded silenceThreshold — the "active" audio windows.
	windowSamples      []int64
	windowEnergyAvg    float64
	activeWindowCount  int
	rateForWindow      uint32
	silenceThresholdSq float64
}

// newRMSSink wraps an embedded timingSink with the RMS counters.
func newRMSSink(start time.Time) *rmsSink {
	return &rmsSink{
		timingSink: &timingSink{start: start},
		// 1% of full-scale, squared (we compare against mean square).
		silenceThresholdSq: float64(327 * 327),
	}
}

func (s *rmsSink) WritePCM(pcm []byte, rate, ch uint32, fmtv enginev1.PCMFormat) error {
	if err := s.timingSink.WritePCM(pcm, rate, ch, fmtv); err != nil {
		return err
	}
	s.pcmMu.Lock()
	defer s.pcmMu.Unlock()
	s.rateForWindow = rate
	// Walk the S16LE samples, accumulating peak + sum-of-squares.
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8)
		a := v
		if a < 0 {
			a = -a
		}
		if a > s.peakAbs {
			s.peakAbs = a
		}
		s.sumSqSample += float64(v) * float64(v)
		s.sampleCount++
	}
	// Slice 20 ms windows for "active window" counting. We approximate by
	// recomputing per-window mean square from a fresh local accumulator over
	// the slice — bounded work because pcm is one sentence's PCM.
	if rate > 0 {
		windowSize := int(rate/50) * 2 // 20 ms × 2 bytes/sample
		if windowSize > 0 {
			for off := 0; off+windowSize <= len(pcm); off += windowSize {
				var sq float64
				for j := off; j+1 < off+windowSize; j += 2 {
					v := int16(uint16(pcm[j]) | uint16(pcm[j+1])<<8)
					sq += float64(v) * float64(v)
				}
				mean := sq / float64(windowSize/2)
				if mean > s.silenceThresholdSq {
					s.activeWindowCount++
				}
			}
		}
	}
	return nil
}

// rmsStats returns peak, meanRMS (full stream), and the active-window count.
// Caller-friendly — runs after Synthesize returns so no locking required, but
// we lock anyway for documentation purposes.
func (s *rmsSink) rmsStats() (peak int16, meanRMS float64, activeWindows int) {
	s.pcmMu.Lock()
	defer s.pcmMu.Unlock()
	if s.sampleCount == 0 {
		return 0, 0, 0
	}
	meanRMS = math.Sqrt(s.sumSqSample / float64(s.sampleCount))
	return s.peakAbs, meanRMS, s.activeWindowCount
}

// TestReal_C5_PCMVerification is the headline PCM-RMS proof. Four scenarios
// per the design doc, each reporting peak amplitude, mean RMS over the full
// stream, and the count of 20 ms windows with non-trivial energy:
//
//  1. Cold SPEAK (fresh engine, model load)
//  2. Warm SPEAK (same engine, second SPEAK)
//  3. Lang-switch storm + clean SPEAK (post-flip audible?)
//  4. Sanitized SSML payload (audible content matches plain text counterpart)
//
// We assert: every scenario produces non-trivial peak (≥ 0.05 of full scale)
// and ≥ 8 active windows (i.e. ≥ 160 ms of non-silence). These thresholds are
// loose because VITS amplitude varies per phoneme; the bar is "audio happened",
// not "audio sounded a particular way".
func TestReal_C5_PCMVerification(t *testing.T) {
	eng, _ := openRealEngine(t, 4, defaultVoiceLRUCap)
	const peakThreshold int16 = 32767 / 20 // 5 % of full scale
	const minActiveWindows = 8

	type scenarioReport struct {
		name              string
		voice             string
		text              string
		firstChunk        time.Duration
		totalPCM          int
		peakAbs           int16
		meanRMS           float64
		activeWindowCount int
	}
	var reports []scenarioReport

	run := func(name, voice, text string) scenarioReport {
		sink := newRMSSink(time.Now())
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: text, Voice: voice,
		}, sink); err != nil {
			t.Fatalf("scenario %q Synthesize: %v", name, err)
		}
		peak, mean, active := sink.rmsStats()
		return scenarioReport{
			name:              name,
			voice:             voice,
			text:              text,
			firstChunk:        sink.firstAt,
			totalPCM:          sink.totalPCM,
			peakAbs:           peak,
			meanRMS:           mean,
			activeWindowCount: active,
		}
	}

	// 1. Cold (fresh engine, first SPEAK on testVoice)
	reports = append(reports, run("cold_speak", testVoice, "Document loaded."))
	// 2. Warm (same voice, second SPEAK)
	reports = append(reports, run("warm_speak", testVoice, "Document loaded."))
	// 3. Lang-switch storm + clean SPEAK
	if eng.catalog.hasVoice("ru_RU-denis-medium") {
		_ = run("storm_a", "ru_RU-denis-medium", "Один.")
		_ = run("storm_b", testVoice, "Two.")
		_ = run("storm_c", "ru_RU-denis-medium", "Три.")
		_ = run("storm_d", testVoice, "Four.")
		// Post-storm clean SPEAK — should be fully audible.
		reports = append(reports, run("post_storm_speak", testVoice, "Done with the flip storm."))
	} else {
		t.Logf("skipping lang-switch storm scenario — ru_RU-denis-medium not in catalogue")
	}
	// 4. Sanitized SSML payload
	dirty := `<speak><mark name="orca-0"/>Document loaded.</speak>`
	reports = append(reports, run("sanitized_ssml", testVoice, dirty))

	t.Logf("REAL piper PCM-RMS verification (voice=%s, threshold=peak≥%d active≥%d):",
		testVoice, peakThreshold, minActiveWindows)
	t.Logf("  scenario              first_chunk    pcm_bytes  peak_abs  mean_rms  active_windows")
	t.Logf("  ----------------------------------------------------------------------------------")
	for _, r := range reports {
		t.Logf("  %-20s  %-12s  %8d   %7d  %8.1f  %14d",
			r.name,
			r.firstChunk.Truncate(time.Millisecond),
			r.totalPCM, r.peakAbs, r.meanRMS, r.activeWindowCount)
		if r.peakAbs < peakThreshold {
			t.Errorf("scenario %q: peak |sample| %d < threshold %d — silence?", r.name, r.peakAbs, peakThreshold)
		}
		if r.activeWindowCount < minActiveWindows {
			t.Errorf("scenario %q: active windows %d < %d — too short / silent?", r.name, r.activeWindowCount, minActiveWindows)
		}
	}
}

// voiceNames extracts the names of a Voice slice for log lines.
func voiceNames(vs []*enginev1.Voice) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.GetName()
	}
	return out
}

// readGovernor reads cpu0's scaling_governor for the C3 summary log line.
// Failures collapse to "?" — this is a diagnostic, not an assertion.
func readGovernor() string {
	b, err := os.ReadFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor")
	if err != nil {
		return "?"
	}
	return strings.TrimSpace(string(b))
}
