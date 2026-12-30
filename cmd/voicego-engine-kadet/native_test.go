//go:build linux && kadet_real && cgo

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

func realVoicesDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("KADET_TEST_VOICES_DIR")
	if dir == "" {
		t.Skip("kadet voice pack not present (set KADET_TEST_VOICES_DIR)")
	}
	for _, candidate := range []string{
		filepath.Join(dir, "meta.tsv"),
		filepath.Join(dir, "egor", "meta.tsv"),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			abs, err := filepath.Abs(dir)
			if err != nil {
				t.Fatalf("abs(%q): %v", dir, err)
			}
			return abs
		}
	}
	t.Skipf("no kadet voice pack (meta.tsv) under %s (set KADET_TEST_VOICES_DIR)", dir)
	return ""
}

func realVoicePath(t *testing.T) string {
	t.Helper()
	dir := realVoicesDir(t)
	if info, err := os.Stat(filepath.Join(dir, "meta.tsv")); err == nil && !info.IsDir() {
		return dir
	}
	return filepath.Join(dir, "egor")
}

func realTestEngine(t *testing.T) (*kadetEngine, string) {
	t.Helper()
	voicesDir := realVoicesDir(t)
	cfg := defaultConfig()
	cfg.VoicesDir = voicesDir
	if dir := os.Getenv("KADET_TEST_DICT_DIR"); dir != "" {
		cfg.DictPath = dir
	}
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
	err := s.writeErr
	s.mu.Unlock()
	if hook != nil {
		hook(len(data))
	}
	return err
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
	if ver := nativeLibraryVersion(); ver == "" {
		t.Fatal("library version is empty")
	}
	simd := nativeSIMDBackend()
	switch simd {
	case "avx2", "sse2", "neon", "scalar":
	default:
		t.Fatalf("unexpected SIMD backend %q", simd)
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
	if !strings.Contains(info.GetLibraryVersion(), "kadet-tts") {
		t.Fatalf("library version = %q", info.GetLibraryVersion())
	}
	if info.GetDefaultVoice() != "egor" || info.GetDefaultLanguage() != "ru" {
		t.Fatalf("defaults = %q/%q", info.GetDefaultVoice(), info.GetDefaultLanguage())
	}
	voices, err := eng.Voices(context.Background(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	if len(voices) == 0 {
		t.Fatalf("voices = 0 from %s", voicesDir)
	}
	found := false
	for _, v := range voices {
		if v.GetName() == "egor" {
			found = true
			if v.GetSampleRate() != 22050 {
				t.Fatalf("egor rate = %d, want 22050", v.GetSampleRate())
			}
		}
		if v.GetLanguage() != "ru" {
			t.Fatalf("voice metadata = %+v", v)
		}
	}
	if !found {
		t.Fatalf("egor missing from voices %+v", voices)
	}
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{}); err != nil || !res.GetValid() {
		t.Fatalf("Validate overall = %+v, %v", res, err)
	}
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "egor", Language: "ru"}); err != nil || !res.GetValid() {
		t.Fatalf("Validate egor = %+v, %v", res, err)
	}
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "missing"}); err != nil || res.GetValid() {
		t.Fatalf("Validate missing = %+v, %v", res, err)
	}
}

func TestRealSynthesizeParamsAndEarlyStreaming(t *testing.T) {
	eng, _ := realTestEngine(t)
	ctx := context.Background()
	text := "Привет! Это проверка русского голоса Егор. Один, два, три."

	start := time.Now()
	sink := newCaptureSink(start)
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{
		Text: text, UtteranceId: "real-default",
	}, sink); err != nil {
		t.Fatalf("Synthesize default: %v", err)
	}
	assertChunkFormat(t, sink, 22050)
	samples, peak, rms := sink.pcmStats()
	if samples < 4000 {
		t.Fatalf("default samples = %d", samples)
	}
	if peak < 500 || rms < 100 {
		t.Fatalf("audio looks silent: peak=%d rms=%.0f", peak, rms)
	}
	chunks := sink.snapshot()
	for i, c := range chunks {
		if i < len(chunks)-1 && len(c.data) != defaultChunkSamplesKadet*2 {
			t.Fatalf("chunk %d bytes = %d, want full %d-sample chunk", i, len(c.data), defaultChunkSamplesKadet)
		}
	}
	if sink.firstAt.Sub(start) > 2*time.Second {
		t.Fatalf("first chunk latency = %s, want <= 2s", sink.firstAt.Sub(start))
	}
	firstPCM := sink.allPCM()
	sink2 := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{
		Voice: "egor", Text: text, UtteranceId: "real-default-2",
	}, sink2); err != nil {
		t.Fatalf("Synthesize repeat: %v", err)
	}
	if !bytes.Equal(firstPCM, sink2.allPCM()) {
		t.Fatal("synthesis is not deterministic across identical requests")
	}

	// Early streaming: a long utterance produces many chunks and the first
	// chunk arrives well before synthesis completes.
	longText := strings.Repeat("Это длинная фраза для проверки раннего стриминга. ", 30)
	streamStart := time.Now()
	streamSink := newCaptureSink(streamStart)
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{
		Text: longText, UtteranceId: "real-stream", Rate: 0,
	}, streamSink); err != nil {
		t.Fatalf("Synthesize long: %v", err)
	}
	streamEnd := time.Now()
	streamChunks := streamSink.snapshot()
	if len(streamChunks) < 10 {
		t.Fatalf("long streaming chunks = %d, want >= 10", len(streamChunks))
	}
	firstLatency := streamSink.firstAt.Sub(streamStart)
	total := streamEnd.Sub(streamStart)
	if firstLatency >= total {
		t.Fatalf("first chunk latency %s not before completion %s", firstLatency, total)
	}
	if firstLatency > 500*time.Millisecond {
		t.Fatalf("first chunk latency = %s, want <= 500ms", firstLatency)
	}

	// Rate +50 shortens; volume -100 mutes; volume +100 amplifies; pitch +50
	// changes the waveform; chunk_samples changes callback granularity.
	fast := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, Rate: 50, UtteranceId: "real-fast"}, fast); err != nil {
		t.Fatalf("Synthesize fast: %v", err)
	}
	fastSamples, _, _ := fast.pcmStats()
	if fastSamples >= samples {
		t.Fatalf("fast samples = %d, default = %d; rate +50 should shorten", fastSamples, samples)
	}
	quiet := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, Volume: -100, UtteranceId: "real-quiet"}, quiet); err != nil {
		t.Fatalf("Synthesize quiet: %v", err)
	}
	if _, _, quietRMS := quiet.pcmStats(); quietRMS >= rms {
		t.Fatalf("quiet rms = %.1f, default rms = %.1f; volume -100 should attenuate", quietRMS, rms)
	}
	pitched := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, Pitch: 50, UtteranceId: "real-pitch"}, pitched); err != nil {
		t.Fatalf("Synthesize pitch: %v", err)
	}
	if bytes.Equal(pitched.allPCM(), firstPCM) {
		t.Fatal("pitch +50 produced identical PCM")
	}

	cfg := defaultConfig()
	cfg.VoicesDir = realVoicesDir(t)
	cfg.ChunkSamples = 256
	smallEng, err := newEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newEngine(small chunks): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = smallEng.Shutdown(ctx)
	})
	smallSink := newCaptureSink(time.Now())
	if err := smallEng.Synthesize(ctx, &enginev1.SynthRequest{Text: text}, smallSink); err != nil {
		t.Fatalf("Synthesize chunks 256: %v", err)
	}
	smallChunks := smallSink.snapshot()
	if len(smallChunks) < 2 {
		t.Fatalf("chunk_samples 256 chunks = %d", len(smallChunks))
	}
	if got := len(smallChunks[0].data); got != 256*2 {
		t.Fatalf("first 256 chunk bytes = %d", got)
	}

	// Unknown voice error path.
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Voice: "missing", Text: "Привет"}, &captureSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown voice = %v, want InvalidArgument", err)
	}
}

func TestRealControlsAndDictionary(t *testing.T) {
	packPath := realVoicePath(t)
	cfg, err := resolveConfig(config{VoicesDir: realVoicesDir(t)})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	b, err := newBackend(cfg)
	if err != nil {
		t.Fatalf("newBackend: %v", err)
	}
	defer func() { _ = b.shutdown(context.Background()) }()
	baseReq := func() synthRequest {
		return synthRequest{
			VoiceID: "egor", VoicePath: packPath, VoiceRate: 22050,
			Text: "Привет! Это проверка.", Speed: 50, Pitch: 50, Volume: 100,
			Lang: "ru", Variant: "latin", DictOn: true, Abbreviations: true,
			SinglePreposition: true, PunctuationLevel: 0, NumberSize: 12,
			WordPauseMs: 10, CommaPauseMs: 50, DotPauseMs: 100, ChunkSamples: 1024,
		}
	}
	renderReq := func(req synthRequest) []byte {
		sink := newCaptureSink(time.Now())
		if err := b.synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("synthesize(%+v): %v", req, err)
		}
		if n, _, _ := sink.pcmStats(); n < 100 {
			t.Fatalf("PCM too short (%d samples) for %+v", n, req)
		}
		return sink.allPCM()
	}
	render := func(mod func(*synthRequest)) []byte {
		req := baseReq()
		if mod != nil {
			mod(&req)
		}
		return renderReq(req)
	}
	type controlCase struct {
		name string
		text string
		mod  func(*synthRequest)
	}
	variants := []controlCase{
		{"speed", "Привет! Это проверка.", func(r *synthRequest) { r.Speed = 80 }},
		{"pitch", "Привет! Это проверка.", func(r *synthRequest) { r.Pitch = 75 }},
		{"volume", "Привет! Это проверка.", func(r *synthRequest) { r.Volume = 50 }},
		{"lang-uk", "Привет! Это проверка.", func(r *synthRequest) { r.Lang = "uk" }},
		{"variant-pseudo", "hello world test", func(r *synthRequest) { r.Variant = "pseudo" }},
		{"punctuation", "тест? №5! (да) — да.", func(r *synthRequest) { r.PunctuationLevel = 3 }},
		{"number-size", "12345", func(r *synthRequest) { r.NumberSize = 2 }},
		{"abbreviations", "КР", func(r *synthRequest) { r.Abbreviations = false }},
		{"single-prep", "в доме", func(r *synthRequest) { r.SinglePreposition = false }},
		{"word-pause", "Привет, как дела?", func(r *synthRequest) { r.WordPauseMs = 40 }},
		{"comma-pause", "Привет, как дела?", func(r *synthRequest) { r.CommaPauseMs = 120 }},
		{"dot-pause", "Привет. Это проверка.", func(r *synthRequest) { r.DotPauseMs = 250 }},
	}
	for _, tc := range variants {
		baseText := baseReq()
		baseText.Text = tc.text
		want := renderReq(baseText)
		modified := baseText
		tc.mod(&modified)
		got := renderReq(modified)
		if bytes.Equal(got, want) {
			t.Fatalf("%s produced byte-identical PCM to the baseline for %q", tc.name, tc.text)
		}
	}
	chunkReq := baseReq()
	chunkBase := renderReq(chunkReq)
	chunkReq.ChunkSamples = 256
	chunkGot := renderReq(chunkReq)
	if !bytes.Equal(chunkGot, chunkBase) {
		t.Fatal("chunk size changed the rendered PCM samples")
	}

	// Dictionary overlay changes synthesis for a matching word.
	dictDir := t.TempDir()
	dictFile := filepath.Join(dictDir, "ru_dict.txt")
	if err := os.WriteFile(dictFile, []byte("|проверка|проверка проверка|i\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dictBase := render(func(r *synthRequest) { r.Text = "Проверка." })
	withDict := render(func(r *synthRequest) { r.Text = "Проверка."; r.DictPath = dictFile })
	if bytes.Equal(withDict, dictBase) {
		t.Fatal("dictionary overlay produced identical PCM")
	}
	dictOff := render(func(r *synthRequest) { r.Text = "Проверка."; r.DictPath = dictFile; r.DictOn = false })
	if !bytes.Equal(dictOff, dictBase) {
		t.Fatal("dict_on=false did not disable the dictionary")
	}
	// Missing dictionary path is rejected by the engine.
	bad := baseReq()
	bad.DictPath = filepath.Join(t.TempDir(), "missing.txt")
	if err := b.synthesize(context.Background(), bad, newCaptureSink(time.Now())); err == nil {
		t.Fatal("missing dictionary path did not fail synthesis")
	}
}

func TestRealCancelMidStream(t *testing.T) {
	eng, _ := realTestEngine(t)
	longText := strings.Repeat("Привет! Это длинная проверка отмены. ", 40)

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
	case <-time.After(10 * time.Second):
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
			t.Fatalf("cancelled synthesize = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not stop synthesis")
	}

	// Direct backend context cancellation also yields a cancelled error.
	cfg := defaultConfig()
	cfg.VoicesDir = realVoicesDir(t)
	b, err := newBackend(cfg)
	if err != nil {
		t.Fatalf("newBackend: %v", err)
	}
	defer func() { _ = b.shutdown(context.Background()) }()
	ctx, cancel := context.WithCancel(context.Background())
	req := synthRequest{
		VoiceID: "egor", VoicePath: realVoicePath(t), VoiceRate: 22050,
		Text: longText, Speed: 50, Pitch: 50, Volume: 100,
		Lang: "ru", Variant: "latin", DictOn: true, Abbreviations: true,
		SinglePreposition: true, NumberSize: 12, WordPauseMs: 10,
		CommaPauseMs: 50, DotPauseMs: 100, ChunkSamples: 1024,
	}
	ctxSink := newCaptureSink(time.Now())
	ctxSink.onWrite = func(int) { cancel() }
	err = b.synthesize(ctx, req, ctxSink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx-cancel synthesize = %v, want context.Canceled", err)
	}
	if len(ctxSink.snapshot()) == 0 {
		t.Fatal("ctx-cancel synthesis did not produce a first chunk")
	}
}

func TestRealSynthesizeConcurrentDeterministic(t *testing.T) {
	eng, _ := realTestEngine(t)
	text := "Проверка параллельного синтеза."
	type result struct {
		err  error
		data []byte
	}
	results := make([]result, 6)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sink := newCaptureSink(time.Now())
			err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: text, UtteranceId: fmt.Sprintf("u-%d", i),
			}, sink)
			results[i] = result{err: err, data: sink.allPCM()}
		}(i)
	}
	wg.Wait()
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("concurrent %d: %v", i, r.err)
		}
		if len(r.data) == 0 {
			t.Fatalf("concurrent %d produced no PCM", i)
		}
		if !bytes.Equal(r.data, results[0].data) {
			t.Fatalf("concurrent %d differs from concurrent 0", i)
		}
	}
}

var _ enginesdk.Sink = (*captureSink)(nil)
