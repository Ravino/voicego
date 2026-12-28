//go:build linux && largo_real && cgo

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

// realVoicesDir locates local Largo voice packs for the native tests. It
// never reads production ~/.local paths; set LARGO_TEST_VOICES_DIR to a pack
// root containing lina.lgp/dan.lgp or lina/lina.lgp.
func realVoicesDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("LARGO_TEST_VOICES_DIR")
	if dir == "" {
		t.Skip("largo voice packs not present (set LARGO_TEST_VOICES_DIR)")
	}
	for _, candidate := range []string{
		filepath.Join(dir, "lina.lgp"),
		filepath.Join(dir, "lina", "lina.lgp"),
		filepath.Join(dir, "dan.lgp"),
		filepath.Join(dir, "dan", "dan.lgp"),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			abs, err := filepath.Abs(dir)
			if err != nil {
				t.Fatalf("abs(%q): %v", dir, err)
			}
			return abs
		}
	}
	t.Skipf("no largo voice pack (*.lgp) under %s (set LARGO_TEST_VOICES_DIR)", dir)
	return ""
}

func realDictPath(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("LARGO_TEST_DICT_DIR")
	if dir == "" {
		return ""
	}
	if info, err := os.Stat(filepath.Join(dir, "ru_stress.tsv")); err == nil && !info.IsDir() {
		abs, err := filepath.Abs(dir)
		if err != nil {
			t.Fatalf("abs(%q): %v", dir, err)
		}
		return abs
	}
	return ""
}

func realTestEngine(t *testing.T) (*largoEngine, string) {
	t.Helper()
	voicesDir := realVoicesDir(t)
	cfg := defaultConfig()
	cfg.VoicesDir = voicesDir
	cfg.DictPath = realDictPath(t)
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
	if ver := nativeLibraryVersion(); ver == "" {
		t.Fatal("library version is empty")
	}
	got := strings.Split(nativePresetNames(), ",")
	if len(got) != len(presetNames) {
		t.Fatalf("preset names = %q, want %q", got, presetNames)
	}
	for i := range got {
		if got[i] != presetNames[i] {
			t.Fatalf("preset[%d] = %q, want %q", i, got[i], presetNames[i])
		}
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
	if !strings.Contains(info.GetLibraryVersion(), "largo-tts") {
		t.Fatalf("library version = %q", info.GetLibraryVersion())
	}
	if info.GetDefaultVoice() != "lina" || info.GetDefaultLanguage() != "ru" {
		t.Fatalf("defaults = %q/%q", info.GetDefaultVoice(), info.GetDefaultLanguage())
	}
	voices, err := eng.Voices(context.Background(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	if len(voices) == 0 {
		t.Fatalf("voices = 0 from %s", voicesDir)
	}
	foundLina, foundDan := false, false
	for _, v := range voices {
		switch v.GetName() {
		case "lina":
			foundLina = true
			if v.GetGender() != "female" {
				t.Fatalf("lina gender = %q", v.GetGender())
			}
		case "dan":
			foundDan = true
			if v.GetGender() != "male" {
				t.Fatalf("dan gender = %q", v.GetGender())
			}
		}
		if v.GetSampleRate() != 44000 {
			t.Fatalf("%s rate = %d, want 44000", v.GetName(), v.GetSampleRate())
		}
		if v.GetLanguage() != "ru" {
			t.Fatalf("voice metadata = %+v", v)
		}
	}
	if !foundLina {
		t.Fatalf("lina missing from voices %+v", voices)
	}
	_ = foundDan
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{}); err != nil || !res.GetValid() {
		t.Fatalf("Validate overall = %+v, %v", res, err)
	}
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "lina", Language: "ru"}); err != nil || !res.GetValid() {
		t.Fatalf("Validate lina = %+v, %v", res, err)
	}
	if res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "missing"}); err != nil || res.GetValid() {
		t.Fatalf("Validate missing = %+v, %v", res, err)
	}
}

func TestRealSynthesizeAndParams(t *testing.T) {
	eng, voicesDir := realTestEngine(t)
	ctx := context.Background()
	text := "Привет! Это проверка русского голоса Лина. Один, два, три."

	// Default voice: 44000 Hz mono S16LE, non-silent, deterministic.
	start := time.Now()
	sink := newCaptureSink(start)
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{
		Text: text, UtteranceId: "real-default",
	}, sink); err != nil {
		t.Fatalf("Synthesize default: %v", err)
	}
	assertChunkFormat(t, sink, 44000)
	samples, peak, rms := sink.pcmStats()
	if samples < 8000 {
		t.Fatalf("default samples = %d, want > 0.36s", samples)
	}
	if peak < 1000 || rms < 200 {
		t.Fatalf("audio looks silent: peak=%d rms=%.0f", peak, rms)
	}
	firstPCM := sink.allPCM()
	sink2 := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{
		Voice: "lina", Text: text, UtteranceId: "real-default-2",
	}, sink2); err != nil {
		t.Fatalf("Synthesize repeat: %v", err)
	}
	if string(firstPCM) != string(sink2.allPCM()) {
		t.Fatal("synthesis is not deterministic across identical requests")
	}

	// Rate +50 produces shorter audio than default; volume -100 is silent;
	// volume +100 amplifies; pitch +50 changes the waveform.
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
	_, _, loudRMS := loud.pcmStats()
	if loudRMS <= rms*1.1 {
		t.Fatalf("loud rms = %.1f, default rms = %.1f; volume +100 should amplify", loudRMS, rms)
	}
	pitched := newCaptureSink(time.Now())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, Pitch: 50, UtteranceId: "real-pitch"}, pitched); err != nil {
		t.Fatalf("Synthesize pitch: %v", err)
	}
	if string(pitched.allPCM()) == string(firstPCM) {
		t.Fatal("pitch +50 produced identical PCM")
	}

	// Config-level tone changes the waveform.
	toneCfg := defaultConfig()
	toneCfg.VoicesDir = voicesDir
	toneCfg.DictPath = realDictPath(t)
	toneCfg.Tone = 0.6
	toneEng, err := newEngine(toneCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newEngine(tone): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = toneEng.Shutdown(ctx)
	})
	toned := newCaptureSink(time.Now())
	if err := toneEng.Synthesize(ctx, &enginev1.SynthRequest{Text: text, UtteranceId: "real-tone"}, toned); err != nil {
		t.Fatalf("Synthesize tone: %v", err)
	}
	if string(toned.allPCM()) == string(firstPCM) {
		t.Fatal("tone 0.6 produced identical PCM")
	}

	// A valid dictionary overlay is accepted and synthesis still succeeds.
	dictFile := filepath.Join(t.TempDir(), "overlay.tsv")
	if err := os.WriteFile(dictFile, []byte("# test overlay\nпроверка\t2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dictCfg := defaultConfig()
	dictCfg.VoicesDir = voicesDir
	dictCfg.DictPath = dictFile
	dictEng, err := newEngine(dictCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newEngine(dict): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = dictEng.Shutdown(ctx)
	})
	withDict := newCaptureSink(time.Now())
	if err := dictEng.Synthesize(ctx, &enginev1.SynthRequest{Text: "Проверка словаря.", UtteranceId: "real-dict"}, withDict); err != nil {
		t.Fatalf("Synthesize dict: %v", err)
	}
	if n, _, _ := withDict.pcmStats(); n < 1000 {
		t.Fatalf("dict synthesis samples = %d", n)
	}

	// Unknown voice and unreadable overlay error paths.
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Voice: "missing", Text: "Привет"}, &captureSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown voice = %v, want InvalidArgument", err)
	}
	badDict := filepath.Join(t.TempDir(), "bad.tsv")
	if err := os.WriteFile(badDict, []byte("[stress]\nслово\t0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badCfg := defaultConfig()
	badCfg.VoicesDir = voicesDir
	badCfg.DictPath = badDict
	badEng, err := newEngine(badCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newEngine(bad dict): %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = badEng.Shutdown(ctx)
	})
	if err := badEng.Synthesize(ctx, &enginev1.SynthRequest{Text: "Проверка."}, newCaptureSink(time.Now())); err == nil {
		t.Fatal("malformed dictionary overlay did not fail synthesis")
	}
}

func TestRealPresetsAndStyles(t *testing.T) {
	cfg, err := resolveConfig(config{VoicesDir: realVoicesDir(t), DefaultPreset: "neutral"})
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
			VoiceID: "lina", VoiceRate: 44000,
			Text: "Привет! Это проверка.", Rate: 1, Tone: 0, Volume: 1,
			ChunkSamples: 512, Preset: "neutral",
		}
	}
	renderWith := func(be backend, mod func(*synthRequest)) []byte {
		req := baseReq()
		if mod != nil {
			mod(&req)
		}
		sink := newCaptureSink(time.Now())
		if err := be.synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("synthesize(%+v): %v", req, err)
		}
		if n, _, _ := sink.pcmStats(); n < 1000 {
			t.Fatalf("PCM too short (%d samples) for %+v", n, req)
		}
		return sink.allPCM()
	}
	render := func(mod func(*synthRequest)) []byte { return renderWith(b, mod) }
	base := render(nil)
	for _, preset := range presetNames[1:] {
		got := render(func(r *synthRequest) { r.Preset = preset })
		if bytes.Equal(got, base) {
			t.Fatalf("preset %q produced byte-identical PCM to neutral", preset)
		}
	}
	for alias, canonical := range map[string]string{
		"none": "neutral", "default": "neutral", "youthful": "young",
		"smooth": "velvet", "warm+breath": "warmbreath",
		"warm-breath": "warmbreath", "warm_breath": "warmbreath",
		"soft+low": "softlow", "soft-low": "softlow", "soft_low": "softlow",
	} {
		if !bytes.Equal(
			render(func(r *synthRequest) { r.Preset = alias }),
			render(func(r *synthRequest) { r.Preset = canonical }),
		) {
			t.Fatalf("alias %q differs from canonical %q", alias, canonical)
		}
	}
	for _, tc := range []struct {
		name string
		mod  func(*synthRequest)
	}{
		{"pitch-semitones", func(r *synthRequest) { r.PitchSemitones, r.PitchSemitonesSet = 2, true }},
		{"formant", func(r *synthRequest) { r.FormantScale, r.FormantSet = 0.94, true }},
		{"eq-low", func(r *synthRequest) { r.EQLowDB, r.EQLowSet = 2.5, true }},
		{"eq-presence", func(r *synthRequest) { r.EQPresenceDB, r.EQPresenceSet = 2.0, true }},
		{"eq-high", func(r *synthRequest) { r.EQHighDB, r.EQHighSet = 2.0, true }},
		{"breath", func(r *synthRequest) { r.BreathDB, r.BreathSet = -18, true }},
		{"pause", func(r *synthRequest) { r.PauseScale, r.PauseSet = 0.8, true }},
	} {
		if got := render(tc.mod); bytes.Equal(got, base) {
			t.Fatalf("%s produced byte-identical PCM to neutral", tc.name)
		}
	}
	// An explicit neutral style value with its SET flag overrides the preset.
	warm := render(func(r *synthRequest) { r.Preset = "warm" })
	warmNeutralFormant := render(func(r *synthRequest) {
		r.Preset = "warm"
		r.FormantScale, r.FormantSet = 1.0, true
	})
	if bytes.Equal(warm, warmNeutralFormant) {
		t.Fatal("FORMANT_SET neutral override did not change preset output")
	}

	// Optional pack presets.toml beside a single installed pack adds a persona.
	baseDir := realVoicesDir(t)
	packFile := filepath.Join(baseDir, "lina.lgp")
	if _, err := os.Stat(packFile); err != nil {
		packFile = filepath.Join(baseDir, "lina", "lina.lgp")
	}
	customDir := t.TempDir()
	if err := os.Symlink(packFile, filepath.Join(customDir, "lina.lgp")); err != nil {
		t.Fatalf("symlink lina.lgp: %v", err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "presets.toml"),
		[]byte("[personas.custom]\npitch_semitones = 2.0\nformant_scale = 1.05\n"), 0o600); err != nil {
		t.Fatalf("write presets.toml: %v", err)
	}
	customCfg, err := resolveConfig(config{VoicesDir: customDir, DefaultPreset: "neutral"})
	if err != nil {
		t.Fatalf("resolveConfig(custom): %v", err)
	}
	b2, err := newBackend(customCfg)
	if err != nil {
		t.Fatalf("newBackend(custom): %v", err)
	}
	defer func() { _ = b2.shutdown(context.Background()) }()
	custom := renderWith(b2, func(r *synthRequest) { r.Preset = "custom" })
	if bytes.Equal(custom, base) {
		t.Fatal("pack-defined persona produced byte-identical PCM to neutral")
	}
	// Unknown preset names are rejected by the engine.
	badReq := baseReq()
	badReq.Preset = "not-a-preset"
	if err := b.synthesize(context.Background(), badReq, newCaptureSink(time.Now())); err == nil {
		t.Fatal("unknown preset name did not fail synthesis")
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
			t.Fatalf("Synthesize after Cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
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
	select {
	case <-started2:
	case <-time.After(10 * time.Second):
		t.Fatal("ctx-cancel synthesis did not produce a first chunk")
	}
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
	case <-time.After(5 * time.Second):
		t.Fatal("Synthesize did not return after ctx cancel")
	}
}

func TestRealConcurrentStreams(t *testing.T) {
	eng, _ := realTestEngine(t)
	texts := []string{"Первый поток проверки.", "Второй поток проверки.", "Третий поток проверки."}
	results := make([]*captureSink, len(texts))
	errs := make([]error, len(texts))
	var wg sync.WaitGroup
	for i, text := range texts {
		results[i] = newCaptureSink(time.Now())
		wg.Add(1)
		go func(i int, text string) {
			defer wg.Done()
			errs[i] = eng.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: text, UtteranceId: fmt.Sprintf("u-conc-%d", i),
			}, results[i])
		}(i, text)
	}
	wg.Wait()
	for i := range texts {
		if errs[i] != nil {
			t.Fatalf("stream %d: %v", i, errs[i])
		}
		assertChunkFormat(t, results[i], 44000)
		if n, _, _ := results[i].pcmStats(); n < 1000 {
			t.Fatalf("stream %d samples = %d", i, n)
		}
	}
}

// TestRealFirstChunkTiming_PerRun reports the per-run first-chunk latency
// distribution (median/max/min over 5 warm runs — never best-of-N).
func TestRealFirstChunkTiming_PerRun(t *testing.T) {
	eng, _ := realTestEngine(t)
	ctx := context.Background()
	text := "Привет! Это проверка скорости первого звука."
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
		audio := time.Duration(float64(samples) / 44000 * float64(time.Second))
		t.Logf("run %d: first-chunk=%s total=%s audio=%s (%.1fx realtime)",
			i, fc, total, audio, float64(audio)/float64(total))
	}
	sorted := append([]time.Duration(nil), first...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	median := sorted[len(sorted)/2]
	t.Logf("first-chunk summary: median=%s min=%s max=%s", median, sorted[0], sorted[len(sorted)-1])
	if sorted[len(sorted)-1] > 2*time.Second {
		t.Fatalf("max first-chunk %s exceeded 2s", sorted[len(sorted)-1])
	}
}

// Verify the real engine reports an actionable empty catalogue issue when the
// voices directory does not exist (never crashes or panics).
func TestRealMissingVoicesDir(t *testing.T) {
	cfg := defaultConfig()
	cfg.VoicesDir = filepath.Join(t.TempDir(), "absent")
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

var _ enginesdk.Engine = (*largoEngine)(nil)
