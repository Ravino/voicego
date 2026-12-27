//go:build linux && vesper_real && cgo

package main

import (
	"bytes"
	"context"
	"encoding/binary"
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

// testVoicesDir returns a directory containing canonical VSPK1 banks for
// native tests, skipping when they are unavailable. Override with
// VESPER_TEST_VOICES_DIR; otherwise falls back to the local clean staging
// directory build/vesper-voice-src.
func testVoicesDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("VESPER_TEST_VOICES_DIR")
	if dir == "" {
		dir = filepath.Join("..", "..", "build", "vesper-voice-src")
	}
	if !hasVspk(dir) {
		t.Skipf("vesper voice banks not found in %s (set VESPER_TEST_VOICES_DIR)", dir)
	}
	return dir
}

type nativeSink struct {
	mu       sync.Mutex
	chunks   int
	bytes    int
	rate     uint32
	nonzero  int
	onChunk  func()
	firstMax int
	data     bytes.Buffer
}

func (s *nativeSink) WritePCM(data []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	if channels != 1 || format != enginev1.PCMFormat_PCM_S16LE || len(data) == 0 || len(data)%2 != 0 {
		return status.Error(codes.InvalidArgument, "bad PCM chunk")
	}
	nonzero := 0
	for i := 0; i+1 < len(data); i += 2 {
		if data[i] != 0 || data[i+1] != 0 {
			nonzero++
		}
	}
	s.mu.Lock()
	s.chunks++
	s.bytes += len(data)
	s.data.Write(data)
	if s.rate == 0 {
		s.rate = rate
	}
	if rate != s.rate {
		s.mu.Unlock()
		return status.Error(codes.FailedPrecondition, "rate changed mid-utterance")
	}
	s.nonzero += nonzero
	if s.firstMax == 0 || len(data)/2 > s.firstMax {
		s.firstMax = len(data) / 2
	}
	hook := s.onChunk
	if hook != nil && s.chunks == 1 {
		s.onChunk = nil
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

func (s *nativeSink) Mark(string) error     { return nil }
func (s *nativeSink) Progress(uint32) error { return nil }
func (s *nativeSink) stats() (chunks, bytes, nonzero int, rate uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chunks, s.bytes, s.nonzero, s.rate
}
func (s *nativeSink) pcm() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.data.Bytes()...)
}

func TestNativeABI(t *testing.T) {
	if nativeABIVersion() != 1 {
		t.Fatalf("ABI version = %d, want 1", nativeABIVersion())
	}
	if nativeLibraryVersion() == "" {
		t.Fatal("native library version is empty")
	}
	if got := nativeBackendNames(); !strings.Contains(got, "auto") || !strings.Contains(got, "native") || !strings.Contains(got, "formant") {
		t.Fatalf("backend names = %q", got)
	}
	gotPersonas := strings.Split(nativePersonaNames(), ",")
	if len(gotPersonas) != len(personaNames) {
		t.Fatalf("persona names = %q, want %q", gotPersonas, personaNames)
	}
	for i, p := range personaNames {
		if gotPersonas[i] != p {
			t.Fatalf("persona[%d] = %q, want %q (all %q)", i, gotPersonas[i], p, gotPersonas)
		}
	}
}

func TestNativeCatalogAndSynthesis(t *testing.T) {
	dir := testVoicesDir(t)
	cfg, err := resolveConfig(config{VoicesDir: dir, Backend: "auto"})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	eng, err := newEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := eng.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()
	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if !strings.Contains(info.GetLibraryVersion(), "vesper-tts") {
		t.Fatalf("library version = %q", info.GetLibraryVersion())
	}
	voices, err := eng.Voices(context.Background(), "ru")
	if err != nil || len(voices) == 0 {
		t.Fatalf("Voices = %d, %v", len(voices), err)
	}
	seen := map[string]uint32{}
	for _, v := range voices {
		seen[v.GetName()] = v.GetSampleRate()
		if v.GetSampleRate() != 22050 || v.GetLanguage() != "ru" {
			t.Fatalf("voice entry = %+v", v)
		}
	}
	if _, ok := seen["mark"]; !ok {
		t.Fatalf("catalogue lacks mark: %+v", seen)
	}
	if _, ok := seen["taya"]; !ok {
		t.Fatalf("catalogue lacks taya: %+v", seen)
	}
	for name := range seen {
		if strings.Contains(name, "_sel") {
			t.Fatalf("experimental bank exposed: %q", name)
		}
	}
	if info.GetDefaultVoice() != "mark" {
		t.Fatalf("default voice = %q, want mark", info.GetDefaultVoice())
	}

	for _, voice := range []string{"mark", "taya"} {
		sink := &nativeSink{}
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Voice: voice, Text: "Привет! Это проверка.",
		}, sink); err != nil {
			t.Fatalf("Synthesize(%s): %v", voice, err)
		}
		chunks, bytes, nonzero, rate := sink.stats()
		if chunks == 0 || bytes < 1000 || nonzero == 0 || rate != 22050 {
			t.Fatalf("%s PCM stats chunks=%d bytes=%d nonzero=%d rate=%d", voice, chunks, bytes, nonzero, rate)
		}
		if sink.firstMax > defaultChunkSamples {
			t.Fatalf("%s chunk samples = %d, want <= %d", voice, sink.firstMax, defaultChunkSamples)
		}
	}
}

func pcmPeak(pcm []byte) int {
	peak := 0
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(pcm[i:])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	return peak
}

func pcmRMS(pcm []byte) float64 {
	var sum float64
	n := len(pcm) / 2
	for i := 0; i+1 < len(pcm); i += 2 {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))
		sum += s * s
	}
	if n == 0 {
		return 0
	}
	return math.Sqrt(sum / float64(n))
}

func pcmHighEnergy(pcm []byte) float64 {
	var sum float64
	var prev int64
	for i := 0; i+1 < len(pcm); i += 2 {
		cur := int64(int16(binary.LittleEndian.Uint16(pcm[i:])))
		d := float64(cur - prev)
		sum += d * d
		prev = cur
	}
	if len(pcm) < 2 {
		return 0
	}
	return sum / float64(len(pcm)/2)
}

func TestNativeWireRatePitchVolume(t *testing.T) {
	dir := testVoicesDir(t)
	cfg, err := resolveConfig(config{VoicesDir: dir, Backend: "auto"})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	eng, err := newEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.Shutdown(ctx)
	}()
	render := func(req *enginev1.SynthRequest) []byte {
		req.Voice = "mark"
		req.Text = "Привет! Это проверка."
		sink := &nativeSink{}
		if err := eng.Synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("Synthesize(rate=%d pitch=%d vol=%d): %v", req.GetRate(), req.GetPitch(), req.GetVolume(), err)
		}
		return sink.pcm()
	}
	base := render(&enginev1.SynthRequest{})
	slow := render(&enginev1.SynthRequest{Rate: -50})
	fast := render(&enginev1.SynthRequest{Rate: 50})
	slowest := render(&enginev1.SynthRequest{Rate: -100})
	fastest := render(&enginev1.SynthRequest{Rate: 100})
	t.Logf("rate bytes: slowest=%d slow=%d base=%d fast=%d fastest=%d",
		len(slowest), len(slow), len(base), len(fast), len(fastest))
	if !(len(slowest) > len(slow) && len(slow) > len(base) && len(base) > len(fast) && len(fast) > len(fastest)) {
		t.Fatalf("rate ordering wrong: %d > %d > %d > %d > %d",
			len(slowest), len(slow), len(base), len(fast), len(fastest))
	}
	if float64(len(slow))/float64(len(base)) < 1.15 || float64(len(fast))/float64(len(base)) > 0.8 {
		t.Fatalf("rate -50/+50 deltas too small: slow/base=%.3f fast/base=%.3f",
			float64(len(slow))/float64(len(base)), float64(len(fast))/float64(len(base)))
	}
	if float64(len(slowest))/float64(len(base)) < 1.5 || float64(len(fastest))/float64(len(base)) > 0.6 {
		t.Fatalf("rate -100/+100 deltas too small: slowest/base=%.3f fastest/base=%.3f",
			float64(len(slowest))/float64(len(base)), float64(len(fastest))/float64(len(base)))
	}
	lowPitch := render(&enginev1.SynthRequest{Pitch: -50})
	highPitch := render(&enginev1.SynthRequest{Pitch: 50})
	if bytes.Equal(lowPitch, base) || bytes.Equal(highPitch, base) || bytes.Equal(lowPitch, highPitch) {
		t.Fatal("pitch did not change PCM")
	}
	t.Logf("pitch bytes: low=%d base=%d high=%d", len(lowPitch), len(base), len(highPitch))
	if math.Abs(float64(len(lowPitch))/float64(len(base))-1) > 0.05 ||
		math.Abs(float64(len(highPitch))/float64(len(base))-1) > 0.05 {
		t.Fatalf("pitch changed duration: low=%d high=%d base=%d", len(lowPitch), len(highPitch), len(base))
	}
	mute := render(&enginev1.SynthRequest{Volume: -100})
	if pcmPeak(mute) != 0 || len(mute) != len(base) {
		t.Fatalf("wire -100 mute: len=%d base=%d peak=%d", len(mute), len(base), pcmPeak(mute))
	}
	loud := render(&enginev1.SynthRequest{Volume: 100})
	if len(loud) != len(base) || pcmPeak(loud) == 0 || pcmPeak(loud) >= 32767 {
		t.Fatalf("wire +100 loud: len=%d base=%d peak=%d", len(loud), len(base), pcmPeak(loud))
	}
	quiet := render(&enginev1.SynthRequest{Volume: -50})
	if !(pcmRMS(quiet) < pcmRMS(base) && pcmRMS(base) < pcmRMS(loud)) {
		t.Fatalf("volume RMS order wrong: quiet=%.1f base=%.1f loud=%.1f", pcmRMS(quiet), pcmRMS(base), pcmRMS(loud))
	}
}

func TestNativeToneChangesOutput(t *testing.T) {
	dir := testVoicesDir(t)
	render := func(tone float64) []byte {
		cfg, err := resolveConfig(config{VoicesDir: dir, Backend: "auto", Tone: tone})
		if err != nil {
			t.Fatalf("resolveConfig(tone=%v): %v", tone, err)
		}
		b, err := newBackend(cfg)
		if err != nil {
			t.Fatalf("newBackend(tone=%v): %v", tone, err)
		}
		defer func() { _ = b.shutdown(context.Background()) }()
		sink := &nativeSink{}
		err = b.synthesize(context.Background(), synthRequest{
			VoiceID: "mark", VoiceRate: 22050, Text: "Привет! Это проверка.",
			Backend: "auto", Rate: 1, Tone: float32(tone), Volume: 1,
		}, sink)
		if err != nil {
			t.Fatalf("synthesize(tone=%v): %v", tone, err)
		}
		return sink.pcm()
	}
	dark := render(-1)
	neutral := render(0)
	bright := render(1)
	if bytes.Equal(dark, neutral) || bytes.Equal(neutral, bright) || bytes.Equal(dark, bright) {
		t.Fatal("tone did not change PCM")
	}
	ed, en, eb := pcmHighEnergy(dark), pcmHighEnergy(neutral), pcmHighEnergy(bright)
	t.Logf("tone HF energy: dark=%.1f neutral=%.1f bright=%.1f", ed, en, eb)
	if !(ed < en && en < eb) {
		t.Fatalf("tone spectral tilt not monotonic: dark=%.1f neutral=%.1f bright=%.1f", ed, en, eb)
	}
}

func TestNativePersonaBreathFormant(t *testing.T) {
	dir := testVoicesDir(t)
	render := func(mut func(*synthRequest)) []byte {
		cfg, err := resolveConfig(config{VoicesDir: dir, Backend: "auto", DefaultPreset: "neutral"})
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		b, err := newBackend(cfg)
		if err != nil {
			t.Fatalf("newBackend: %v", err)
		}
		defer func() { _ = b.shutdown(context.Background()) }()
		req := synthRequest{
			VoiceID: "mark", VoiceRate: 22050, Text: "Привет! Это проверка голоса.",
			Backend: "auto", Rate: 1, Tone: 0, Persona: "neutral", Breath: 0, FormantScale: 0, Volume: 1,
		}
		mut(&req)
		sink := &nativeSink{}
		if err := b.synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("synthesize(%+v): %v", req, err)
		}
		return sink.pcm()
	}
	neutral := render(func(*synthRequest) {})
	warm := render(func(req *synthRequest) { req.Persona = "warm" })
	whisper := render(func(req *synthRequest) { req.Persona = "whisper" })
	breath := render(func(req *synthRequest) { req.Breath = 0.6 })
	formant := render(func(req *synthRequest) { req.FormantScale = 1.25 })
	if bytes.Equal(neutral, warm) || bytes.Equal(neutral, whisper) || bytes.Equal(warm, whisper) {
		t.Fatal("native persona did not change PCM")
	}
	if bytes.Equal(neutral, breath) {
		t.Fatal("native breath did not change PCM")
	}
	if bytes.Equal(neutral, formant) {
		t.Fatal("native formant_scale did not change PCM")
	}
	t.Logf("timbre PCM bytes: neutral=%d warm=%d whisper=%d breath=%d formant=%d",
		len(neutral), len(warm), len(whisper), len(breath), len(formant))
}

func TestNativeDictionariesConfigAndEnv(t *testing.T) {
	t.Setenv("VESPER_DICT_DIR", "")
	t.Setenv("VESPER_DICT_PATH", "")
	dir := testVoicesDir(t)
	render := func(cfg config, text string) ([]byte, error) {
		cfg.VoicesDir = dir
		cfg.Backend = "auto"
		cfg, err := resolveConfig(cfg)
		if err != nil {
			return nil, err
		}
		b, err := newBackend(cfg)
		if err != nil {
			return nil, err
		}
		defer func() { _ = b.shutdown(context.Background()) }()
		sink := &nativeSink{}
		err = b.synthesize(context.Background(), synthRequest{
			VoiceID: "mark", VoiceRate: 22050, Text: text, Backend: "auto",
			Rate: 1, Volume: 1, DictDir: cfg.DictDir, DictPath: cfg.DictPath,
		}, sink)
		return sink.pcm(), err
	}
	baseWeather, err := render(config{}, "погода")
	if err != nil || len(baseWeather) == 0 {
		t.Fatalf("base weather: %v", err)
	}
	baseAbbr, err := render(config{}, "АБВ")
	if err != nil || len(baseAbbr) == 0 {
		t.Fatalf("base abbr: %v", err)
	}
	ddir := t.TempDir()
	stressFile := filepath.Join(ddir, "stress.dict")
	abbrA := filepath.Join(ddir, "a.dict")
	abbrB := filepath.Join(ddir, "b.dict")
	badFile := filepath.Join(t.TempDir(), "bad.dict")
	for path, body := range map[string]string{
		stressFile: "stress погода 0\n",
		abbrA:      "abbrev АБВ тест один\n",
		abbrB:      "abbrev АБВ тест два\n",
		badFile:    "bogus line\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, cfg := range map[string]config{
		"dict_dir":  {DictDir: ddir},
		"dict_path": {DictPath: stressFile},
	} {
		got, err := render(cfg, "погода")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if bytes.Equal(got, baseWeather) {
			t.Fatalf("%s did not change PCM", name)
		}
	}
	// dict_path colon list: later entry wins.
	pair, err := render(config{DictPath: abbrA + ":" + abbrB}, "АБВ")
	if err != nil {
		t.Fatalf("dict_path pair: %v", err)
	}
	onlyB, err := render(config{DictPath: abbrB}, "АБВ")
	if err != nil {
		t.Fatalf("dict_path b: %v", err)
	}
	if !bytes.Equal(pair, onlyB) || bytes.Equal(pair, baseAbbr) {
		t.Fatal("dict_path colon list order mismatch")
	}
	// Environment fallbacks are used when the corresponding config fields are empty.
	t.Setenv("VESPER_DICT_DIR", ddir)
	envWeather, err := render(config{}, "погода")
	if err != nil {
		t.Fatalf("env dict_dir: %v", err)
	}
	if bytes.Equal(envWeather, baseWeather) {
		t.Fatal("VESPER_DICT_DIR had no effect")
	}
	t.Setenv("VESPER_DICT_DIR", "")
	t.Setenv("VESPER_DICT_PATH", stressFile)
	envPathWeather, err := render(config{}, "погода")
	if err != nil {
		t.Fatalf("env dict_path: %v", err)
	}
	if bytes.Equal(envPathWeather, baseWeather) {
		t.Fatal("VESPER_DICT_PATH had no effect")
	}
	t.Setenv("VESPER_DICT_PATH", "")
	if _, err := render(config{DictPath: badFile}, "погода"); err == nil || !strings.Contains(err.Error(), "bad.dict") {
		t.Fatalf("malformed dict error = %v", err)
	}
}

func TestNativeCancelAndConcurrency(t *testing.T) {
	dir := testVoicesDir(t)
	cfg, err := resolveConfig(config{VoicesDir: dir, Backend: "auto"})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	eng, err := newEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.Shutdown(ctx)
	}()

	// Cancel after the first emitted PCM chunk.
	ctx, cancel := context.WithCancel(context.Background())
	sink := &nativeSink{}
	sink.onChunk = cancel
	err = eng.Synthesize(ctx, &enginev1.SynthRequest{
		Voice: "mark", Text: strings.Repeat("Это проверка отмены синтеза речи. ", 4),
	}, sink)
	cancel()
	if err == nil {
		t.Fatal("Synthesize(cancelled after first chunk) returned nil")
	}
	if !strings.Contains(err.Error(), "canceled") && !strings.Contains(err.Error(), "context") {
		t.Fatalf("Synthesize(cancelled) = %v", err)
	}
	if chunks, _, _, _ := sink.stats(); chunks == 0 {
		t.Fatal("cancellation happened before the first chunk")
	}

	// Cancel during the render-before-emit phase: observed at render end.
	renderCtx, renderCancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(2 * time.Millisecond)
		renderCancel()
	}()
	renderSink := &nativeSink{}
	renderErr := eng.Synthesize(renderCtx, &enginev1.SynthRequest{
		Voice: "mark", Text: strings.Repeat("Это длинная проверка отмены синтеза речи. ", 6),
	}, renderSink)
	renderCancel()
	if renderErr == nil {
		t.Fatal("Synthesize(cancelled during render) returned nil")
	}
	if !strings.Contains(renderErr.Error(), "canceled") && !strings.Contains(renderErr.Error(), "context") {
		t.Fatalf("Synthesize(cancelled during render) = %v", renderErr)
	}

	// Pre-cancelled context returns promptly without invoking the backend.
	pre, preCancel := context.WithCancel(context.Background())
	preCancel()
	if err := eng.Synthesize(pre, &enginev1.SynthRequest{Voice: "mark", Text: "Привет!"}, &nativeSink{}); err == nil {
		t.Fatal("Synthesize(pre-cancelled) returned nil")
	}

	// Concurrent streams share the engine handle safely.
	const workers = 2
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	stats := make([]*nativeSink, workers)
	voices := []string{"mark", "taya"}
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		i := i
		stats[i] = &nativeSink{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errCh <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
				Voice: voices[i], Text: "Привет! Это проверка.", Rate: -20,
			}, stats[i])
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent Synthesize: %v", err)
		}
	}
	for i, s := range stats {
		chunks, bytes, nonzero, rate := s.stats()
		if chunks == 0 || bytes == 0 || nonzero == 0 || rate != 22050 {
			t.Fatalf("worker %d stats chunks=%d bytes=%d nonzero=%d rate=%d", i, chunks, bytes, nonzero, rate)
		}
	}
}

func TestNativeMissingVoicesDir(t *testing.T) {
	dir := t.TempDir()
	cfg, err := resolveConfig(config{VoicesDir: dir, Backend: "auto"})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	eng, err := newEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("newEngine with empty voices dir: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = eng.Shutdown(ctx)
	}()
	if voices, _ := eng.Voices(context.Background(), ""); len(voices) != 0 {
		t.Fatalf("voices = %d, want 0", len(voices))
	}
	res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{})
	if err != nil || res.GetValid() || res.GetDetail() == "" {
		t.Fatalf("Validate(empty) = %+v, %v", res, err)
	}
	err = eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет!"}, &nativeSink{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Synthesize(empty) = %v, want FailedPrecondition", err)
	}
	var _ backend = (*nativeBackend)(nil)
	var _ enginesdk.Engine = eng
}
