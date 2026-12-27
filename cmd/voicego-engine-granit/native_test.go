//go:build linux && granit_real && cgo

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// realVoicesDir locates the local engine voice packs for the native tests.
// It never reads production ~/.local paths; set GRANIT_TEST_VOICES_DIR to
// override the in-tree location.
func realVoicesDir(t *testing.T) string {
	t.Helper()
	var candidates []string
	if env := os.Getenv("GRANIT_TEST_VOICES_DIR"); env != "" {
		candidates = append(candidates, env)
	}
	for _, dir := range candidates {
		if info, err := os.Stat(filepath.Join(dir, "miron16ct", "pack.ini")); err == nil && !info.IsDir() {
			abs, err := filepath.Abs(dir)
			if err != nil {
				t.Fatalf("abs(%q): %v", dir, err)
			}
			return abs
		}
	}
	t.Skip("granit voice packs not present (set GRANIT_TEST_VOICES_DIR)")
	return ""
}

func realDictDir(t *testing.T) string {
	t.Helper()
	var candidates []string
	if env := os.Getenv("GRANIT_TEST_DICT_DIR"); env != "" {
		candidates = append(candidates, env)
	}
	for _, dir := range candidates {
		if info, err := os.Stat(filepath.Join(dir, "ru_stress.tsv")); err == nil && !info.IsDir() {
			abs, err := filepath.Abs(dir)
			if err != nil {
				t.Fatalf("abs(%q): %v", dir, err)
			}
			return abs
		}
	}
	return ""
}

func realTestEngine(t *testing.T) (*granitEngine, string) {
	t.Helper()
	voicesDir := realVoicesDir(t)
	cfg := defaultConfig()
	cfg.VoicesDir = voicesDir
	cfg.DictDir = realDictDir(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	eng, err := newEngine(cfg, logger)
	if err != nil {
		t.Fatalf("newEngine(real): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = eng.Shutdown(ctx)
	})
	return eng, voicesDir
}

type captureSink struct {
	mu       sync.Mutex
	chunks   []sinkChunk
	onWrite  func(n int)
	firstAt  time.Time
	startAt  time.Time
	writes   int
	writeErr error
}

func newCaptureSink(start time.Time) *captureSink { return &captureSink{startAt: start} }

func (s *captureSink) WritePCM(data []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	now := time.Now()
	s.mu.Lock()
	if s.writes == 0 {
		s.firstAt = now
	}
	s.writes++
	s.chunks = append(s.chunks, sinkChunk{
		data: append([]byte(nil), data...), rate: rate, channels: channels, format: format,
	})
	hook := s.onWrite
	s.mu.Unlock()
	if hook != nil {
		hook(len(data))
	}
	return s.writeErr
}

func (s *captureSink) Mark(string) error     { return nil }
func (s *captureSink) Progress(uint32) error { return nil }

func (s *captureSink) snapshot() []sinkChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sinkChunk(nil), s.chunks...)
}

func (s *captureSink) allPCM() []byte {
	var out []byte
	for _, c := range s.snapshot() {
		out = append(out, c.data...)
	}
	return out
}

func (s *captureSink) pcmStats() (samples int, peak int, rms float64) {
	pcm := s.allPCM()
	n := len(pcm) / 2
	var sumSq float64
	peak = 0
	for i := 0; i < n; i++ {
		v := int(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
		sumSq += float64(v) * float64(v)
	}
	if n > 0 {
		rms = math.Sqrt(sumSq / float64(n))
	}
	return n, peak, rms
}

func assertChunkFormat(t *testing.T, sink *captureSink, wantRate uint32) {
	t.Helper()
	chunks := sink.snapshot()
	if len(chunks) == 0 {
		t.Fatal("no PCM chunks received")
	}
	for i, c := range chunks {
		if c.rate != wantRate || c.channels != 1 || c.format != enginev1.PCMFormat_PCM_S16LE {
			t.Fatalf("chunk %d format = rate %d ch %d %v, want %d/1/S16LE", i, c.rate, c.channels, c.format, wantRate)
		}
		if len(c.data) == 0 || len(c.data)%2 != 0 {
			t.Fatalf("chunk %d byte length = %d", i, len(c.data))
		}
	}
}

func TestRealABIMetadata(t *testing.T) {
	if got := nativeABIVersion(); got != 1 {
		t.Fatalf("ABI version = %d, want 1", got)
	}
	names := nativePresetNames()
	if names != strings.Join(presetNames, ",") {
		t.Fatalf("C preset names = %q, Go = %q", names, strings.Join(presetNames, ","))
	}
}

func TestRealCatalogAndInfo(t *testing.T) {
	eng, voicesDir := realTestEngine(t)
	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.GetName() != engineName || info.GetPluginVersion() != pluginVersion {
		t.Fatalf("identity = %q %q", info.GetName(), info.GetPluginVersion())
	}
	if !strings.Contains(info.GetLibraryVersion(), "granit-core") {
		t.Fatalf("library version = %q", info.GetLibraryVersion())
	}
	if info.GetDefaultVoice() != "miron16ct" || info.GetDefaultLanguage() != "ru" {
		t.Fatalf("defaults = %q/%q", info.GetDefaultVoice(), info.GetDefaultLanguage())
	}
	voices, err := eng.Voices(context.Background(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	if len(voices) != 3 {
		t.Fatalf("voices = %d, want 3 from %s", len(voices), voicesDir)
	}
	wantRates := map[string]uint32{"miron11": 11025, "miron16": 16000, "miron16ct": 16000}
	for _, v := range voices {
		if want, ok := wantRates[v.GetName()]; !ok || v.GetSampleRate() != want {
			t.Fatalf("voice %q rate = %d, want %v", v.GetName(), v.GetSampleRate(), wantRates[v.GetName()])
		}
		if v.GetLanguage() != "ru" || v.GetGender() != "male" {
			t.Fatalf("voice metadata = %+v", v)
		}
	}
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{}); err != nil || !res.GetValid() {
		t.Fatalf("Validate overall = %+v, %v", res, err)
	}
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "miron11", Language: "ru"}); err != nil || !res.GetValid() {
		t.Fatalf("Validate miron11 = %+v, %v", res, err)
	}
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "missing"}); err != nil || res.GetValid() {
		t.Fatalf("Validate missing = %+v, %v", res, err)
	}
}

func TestRealSynthesizeAndParams(t *testing.T) {
	eng, _ := realTestEngine(t)
	ctx := context.Background()
	text := "Привет! Это проверка русского голоса Николай. Один, два, три."

	// Default voice: 16 kHz mono S16LE, non-silent, deterministic.
	start := time.Now()
	sink := newCaptureSink(start)
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{
		Text: text, UtteranceId: "real-default",
	}, sink); err != nil {
		t.Fatalf("Synthesize default: %v", err)
	}
	assertChunkFormat(t, sink, 16000)
	samples, peak, rms := sink.pcmStats()
	if samples < 16000 {
		t.Fatalf("default samples = %d, want > 1s", samples)
	}
	if peak < 1000 || rms < 200 {
		t.Fatalf("audio looks silent: peak=%d rms=%.0f", peak, rms)
	}
	firstPCM := sink.allPCM()
	sink2 := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{
		Voice: "miron16ct", Text: text, UtteranceId: "real-default-2",
	}, sink2); err != nil {
		t.Fatalf("Synthesize repeat: %v", err)
	}
	if string(firstPCM) != string(sink2.allPCM()) {
		t.Fatal("synthesis is not deterministic across identical requests")
	}

	// Rate +50 produces shorter audio than default; volume -100 is silent;
	// volume +100 is louder; preset changes the waveform.
	fast := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, Rate: 50, UtteranceId: "real-fast"}, fast); err != nil {
		t.Fatalf("Synthesize fast: %v", err)
	}
	fastSamples, _, _ := fast.pcmStats()
	if fastSamples >= samples {
		t.Fatalf("fast samples = %d, default = %d; rate +50 should shorten", fastSamples, samples)
	}
	mute := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, Volume: -100, UtteranceId: "real-mute"}, mute); err != nil {
		t.Fatalf("Synthesize mute: %v", err)
	}
	if _, mutePeak, _ := mute.pcmStats(); mutePeak != 0 {
		t.Fatalf("mute peak = %d, want 0", mutePeak)
	}
	loud := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, Volume: 100, UtteranceId: "real-loud"}, loud); err != nil {
		t.Fatalf("Synthesize loud: %v", err)
	}
	_, loudPeak, _ := loud.pcmStats()
	if loudPeak <= peak {
		t.Fatalf("loud peak = %d, default peak = %d; volume +100 should amplify", loudPeak, peak)
	}
	open := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, Pitch: 50, UtteranceId: "real-pitch"}, open); err != nil {
		t.Fatalf("Synthesize pitch: %v", err)
	}
	if string(open.allPCM()) == string(firstPCM) {
		t.Fatal("pitch +50 produced identical PCM")
	}

	// Every pack streams at its native rate.
	for _, tc := range []struct {
		voice string
		rate  uint32
	}{{"miron16", 16000}, {"miron11", 11025}} {
		s := newCaptureSink(time.Now())
		if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Voice: tc.voice, Text: "Привет! Проверка.", UtteranceId: "real-" + tc.voice}, s); err != nil {
			t.Fatalf("Synthesize %s: %v", tc.voice, err)
		}
		assertChunkFormat(t, s, tc.rate)
		if n, _, rms := s.pcmStats(); n < int(tc.rate)/2 || rms < 100 {
			t.Fatalf("%s output too small/silent: samples=%d rms=%.0f", tc.voice, n, rms)
		}
	}

	// Unknown voice and empty/Latin-only text behaviour.
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Voice: "missing", Text: "Привет"}, &captureSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown voice = %v, want InvalidArgument", err)
	}
	for _, txt := range []string{"   ", "voicego enginetest hello"} {
		s := newCaptureSink(time.Now())
		if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: txt}, s); err != nil {
			t.Fatalf("Synthesize(%q): %v", txt, err)
		}
		if len(s.snapshot()) != 0 {
			t.Fatalf("Synthesize(%q) emitted %d chunks, want none (Russian-only frontend)", txt, len(s.snapshot()))
		}
	}
}

func TestRealCancelMidStream(t *testing.T) {
	eng, _ := realTestEngine(t)
	longText := strings.Repeat("Привет! Это длинная проверка отмены. ", 40)

	// 1. Cancel RPC cancels in-flight synthesis while stream context is live.
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sink := newCaptureSink(time.Now())
	sink.onWrite = func(int) {
		once.Do(func() { close(started) })
		<-release
	}
	done := make(chan error, 1)
	go func() {
		done <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: longText, UtteranceId: "u-real-cancel",
		}, sink)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("long synthesis did not produce a first chunk")
	}
	accepted, err := eng.Cancel(context.Background(), "u-real-cancel")
	if err != nil || !accepted {
		t.Fatalf("Cancel in-flight = %v, %v", accepted, err)
	}
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize after Cancel = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Synthesize did not return after Cancel")
	}
	if accepted, _ := eng.Cancel(context.Background(), "u-real-cancel"); accepted {
		t.Fatal("Cancel after completion accepted")
	}

	// A subsequent synthesis on the same engine works.
	after := newCaptureSink(time.Now())
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "Привет! После отмены.", UtteranceId: "u-real-after",
	}, after); err != nil {
		t.Fatalf("Synthesize after cancel: %v", err)
	}
	if n, _, _ := after.pcmStats(); n < 1000 {
		t.Fatalf("post-cancel output samples = %d", n)
	}

	// 2. Stream-context cancellation stops promptly.
	ctx, cancel := context.WithCancel(context.Background())
	started2 := make(chan struct{})
	release2 := make(chan struct{})
	var once2 sync.Once
	sink2 := newCaptureSink(time.Now())
	sink2.onWrite = func(int) {
		once2.Do(func() { close(started2) })
		<-release2
	}
	done2 := make(chan error, 1)
	go func() {
		done2 <- eng.Synthesize(ctx, &enginev1.SynthRequest{
			Text: longText, UtteranceId: "u-real-ctx",
		}, sink2)
	}()
	<-started2
	cancelTime := time.Now()
	cancel()
	close(release2)
	select {
	case err := <-done2:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize ctx cancel = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(cancelTime); elapsed > 2*time.Second {
			t.Fatalf("cancellation took %s, want <= 2s", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not return after ctx cancel")
	}
}

func TestRealConcurrentStreams(t *testing.T) {
	eng, _ := realTestEngine(t)
	type job struct {
		voice string
		text  string
		rate  uint32
	}
	jobs := []job{
		{"miron16ct", "Первый поток проверки.", 16000},
		{"miron11", "Второй поток проверки.", 11025},
		{"miron16", "Третий поток проверки.", 16000},
	}
	results := make([]*captureSink, len(jobs))
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		results[i] = newCaptureSink(time.Now())
		wg.Add(1)
		go func(i int, j job) {
			defer wg.Done()
			errs[i] = eng.Synthesize(context.Background(), &enginev1.SynthRequest{
				Voice: j.voice, Text: j.text, UtteranceId: fmt.Sprintf("u-conc-%d", i),
			}, results[i])
		}(i, j)
	}
	wg.Wait()
	for i, j := range jobs {
		if errs[i] != nil {
			t.Fatalf("job %d (%s): %v", i, j.voice, errs[i])
		}
		assertChunkFormat(t, results[i], j.rate)
		if n, _, _ := results[i].pcmStats(); n < 1000 {
			t.Fatalf("job %d samples = %d", i, n)
		}
	}
}

// TestRealFirstChunkTiming_PerRun reports the per-run first-chunk latency
// distribution (median/max/min over 5 warm runs; ENGINE_CONTRACT §10 — never
// best-of-N).
func TestRealFirstChunkTiming_PerRun(t *testing.T) {
	eng, _ := realTestEngine(t)
	ctx := context.Background()
	text := "Привет! Это проверка скорости первого звука."
	// Warm the voice/dictionary caches and the default voice path.
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, UtteranceId: "warm"}, &captureSink{}); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	const runs = 5
	first := make([]time.Duration, 0, runs)
	totals := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		start := time.Now()
		sink := newCaptureSink(start)
		if err := eng.Synthesize(ctx, &enginev1.SynthRequest{
			Text: text, UtteranceId: fmt.Sprintf("timing-%d", i),
		}, sink); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		total := time.Since(start)
		fc := sink.firstAt.Sub(start)
		first = append(first, fc)
		totals = append(totals, total)
		samples, _, _ := sink.pcmStats()
		audio := time.Duration(float64(samples) / 16000 * float64(time.Second))
		t.Logf("run %d: first-chunk=%s total=%s audio=%s (%.1fx realtime)",
			i, fc, total, audio, float64(audio)/float64(total))
	}
	sorted := append([]time.Duration(nil), first...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	median := sorted[len(sorted)/2]
	t.Logf("first-chunk summary: median=%s min=%s max=%s", median, sorted[0], sorted[len(sorted)-1])
	if sorted[len(sorted)-1] > time.Second {
		t.Fatalf("max first-chunk %s exceeded 1s", sorted[len(sorted)-1])
	}
}

// Verify the real engine reports an actionable empty catalogue issue when the
// voices directory does not exist (never crashes or panics).
func TestRealMissingVoicesDir(t *testing.T) {
	cfg := defaultConfig()
	cfg.VoicesDir = filepath.Join(t.TempDir(), "absent")
	cfg.DictDir = realDictDir(t)
	eng, err := newEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newEngine(missing dir) = %v, want graceful empty catalog", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer eng.Shutdown(ctx)
	res, err := eng.Validate(ctx, &enginev1.ValidateRequest{})
	if err != nil || res.GetValid() {
		t.Fatalf("Validate(missing dir) = %+v, %v", res, err)
	}
	if res.GetDetail() == "" || !strings.Contains(res.GetDetail(), "absent") {
		t.Fatalf("Validate detail = %q, want path", res.GetDetail())
	}
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: "Привет"}, &captureSink{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Synthesize(missing dir) = %v, want FailedPrecondition", err)
	}
}

var _ enginesdk.Engine = (*granitEngine)(nil)
