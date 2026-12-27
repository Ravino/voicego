//go:build linux && lumen_real && cgo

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

// testVoicesDir returns the voice-pack root used by native tests, skipping when
// no packs are available. Override with LUMEN_TEST_VOICES_DIR.
func testVoicesDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("LUMEN_TEST_VOICES_DIR")
	if dir == "" {
		dir = filepath.Join("..", "..", "build", "lumen-voice-src")
	}
	if !hasLumenPack(dir) {
		t.Skipf("lumen voice packs not found in %s (set LUMEN_TEST_VOICES_DIR)", dir)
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
	firstLen int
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
	if s.chunks == 1 {
		s.firstLen = len(data) / 2
	}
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

func newNativeTestEngine(t *testing.T, cfg config) *lumenEngine {
	t.Helper()
	cfg, err := resolveConfig(cfg)
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	eng, err := newEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := eng.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return eng
}

func TestNativeABI(t *testing.T) {
	if nativeABIVersion() != 1 {
		t.Fatalf("ABI version = %d, want 1", nativeABIVersion())
	}
	if nativeLibraryVersion() == "" {
		t.Fatal("native library version is empty")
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

func TestNativeCatalogAndSynthesis(t *testing.T) {
	dir := testVoicesDir(t)
	eng := newNativeTestEngine(t, config{VoicesDir: dir, DefaultPreset: "neutral"})
	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if !strings.Contains(info.GetLibraryVersion(), "lumen-tts") {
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
	for _, id := range []string{"yar_premium", "yar", "kira_premium", "kira", "mila_premium", "mila"} {
		if _, ok := seen[id]; !ok {
			t.Fatalf("catalogue lacks %s: %+v", id, seen)
		}
	}
	if info.GetDefaultVoice() != "yar_premium" {
		t.Fatalf("default voice = %q, want yar_premium", info.GetDefaultVoice())
	}

	sink := &nativeSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Voice: "yar_premium", Text: "Привет! Это проверка.",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	chunks, bytesWritten, nonzero, rate := sink.stats()
	if chunks == 0 || bytesWritten < 1000 || nonzero == 0 || rate != 22050 {
		t.Fatalf("PCM stats chunks=%d bytes=%d nonzero=%d rate=%d", chunks, bytesWritten, nonzero, rate)
	}
	if sink.firstMax > defaultChunkSamples {
		t.Fatalf("chunk samples = %d, want <= %d", sink.firstMax, defaultChunkSamples)
	}
}

func TestNativeOutputRate48000(t *testing.T) {
	dir := testVoicesDir(t)
	eng := newNativeTestEngine(t, config{VoicesDir: dir, DefaultPreset: "neutral", OutputRate: 48000})
	voices, err := eng.Voices(context.Background(), "ru")
	if err != nil || len(voices) == 0 {
		t.Fatalf("Voices = %d, %v", len(voices), err)
	}
	for _, v := range voices {
		if v.GetSampleRate() != 48000 {
			t.Fatalf("voice %s sample rate = %d, want 48000", v.GetName(), v.GetSampleRate())
		}
	}
	sink := &nativeSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Voice: "yar_premium", Text: "Привет!",
	}, sink); err != nil {
		t.Fatalf("Synthesize(48000): %v", err)
	}
	chunks, bytesWritten, nonzero, rate := sink.stats()
	if chunks == 0 || bytesWritten == 0 || nonzero == 0 || rate != 48000 {
		t.Fatalf("PCM stats chunks=%d bytes=%d nonzero=%d rate=%d", chunks, bytesWritten, nonzero, rate)
	}
}

func TestNativeEarlyStream(t *testing.T) {
	dir := testVoicesDir(t)
	text := "Привет! Это проверка длинного текста для раннего потока: несколько фраз, пауза и ещё одна фраза в конце."
	render := func(early bool) ([]byte, uint32) {
		eng := newNativeTestEngine(t, config{VoicesDir: dir, DefaultPreset: "neutral", EarlyStream: early})
		sink := &nativeSink{}
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Voice: "mila_premium", Text: text}, sink); err != nil {
			t.Fatalf("Synthesize(early=%v): %v", early, err)
		}
		chunks, bytesWritten, nonzero, rate := sink.stats()
		if chunks == 0 || bytesWritten < 1000 || nonzero == 0 || rate != 22050 {
			t.Fatalf("PCM stats early=%v chunks=%d bytes=%d nonzero=%d rate=%d", early, chunks, bytesWritten, nonzero, rate)
		}
		return sink.pcm(), rate
	}
	normal, normalRate := render(false)
	early, earlyRate := render(true)
	if normalRate != earlyRate {
		t.Fatalf("rate normal=%d early=%d", normalRate, earlyRate)
	}
	if bytes.Equal(normal, early) {
		t.Fatal("early_stream produced byte-identical PCM to normal streaming")
	}
	// Phrase-wise streaming may differ slightly in duration (documented
	// ~0.3-2.5%) but must stay within a reasonable bound of offline output.
	ratio := float64(len(early)) / float64(len(normal))
	if ratio < 0.90 || ratio > 1.10 {
		t.Fatalf("early/normal PCM byte ratio = %.4f, want within [0.90, 1.10]", ratio)
	}
}

func TestNativePresetChangesOutput(t *testing.T) {
	dir := testVoicesDir(t)
	cfg := config{VoicesDir: dir, DefaultPreset: "neutral"}
	cfg, err := resolveConfig(cfg)
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	b, err := newBackend(cfg)
	if err != nil {
		t.Fatalf("newBackend: %v", err)
	}
	defer func() { _ = b.shutdown(context.Background()) }()
	render := func(preset string) []byte {
		sink := &nativeSink{}
		err := b.synthesize(context.Background(), synthRequest{
			VoiceID: "yar_premium", VoiceRate: 22050, Text: "Привет! Это проверка.",
			Rate: 1, Pitch: 0, Volume: 1, Preset: preset,
		}, sink)
		if err != nil {
			t.Fatalf("synthesize(%s): %v", preset, err)
		}
		if chunks, _, _, _ := sink.stats(); chunks == 0 {
			t.Fatalf("synthesize(%s) produced no chunks", preset)
		}
		return sink.pcm()
	}
	neutral := render("neutral")
	warm := render("warm")
	if len(neutral) == 0 || len(warm) == 0 {
		t.Fatalf("empty PCM neutral=%d warm=%d", len(neutral), len(warm))
	}
	if bytes.Equal(neutral, warm) {
		t.Fatal("warm preset produced byte-identical PCM to neutral")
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

func pcmRMSBytes(pcm []byte) float64 {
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

func TestNativeWireRatePitchVolume(t *testing.T) {
	dir := testVoicesDir(t)
	eng := newNativeTestEngine(t, config{VoicesDir: dir, DefaultPreset: "neutral"})
	render := func(req *enginev1.SynthRequest) []byte {
		req.Voice = "yar_premium"
		req.Text = "Привет! Это проверка."
		sink := &nativeSink{}
		if err := eng.Synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("Synthesize(rate=%d pitch=%d vol=%d): %v", req.Rate, req.Pitch, req.Volume, err)
		}
		return sink.pcm()
	}
	base := render(&enginev1.SynthRequest{})
	slowest := render(&enginev1.SynthRequest{Rate: -100})
	slow := render(&enginev1.SynthRequest{Rate: -50})
	fast := render(&enginev1.SynthRequest{Rate: 50})
	fastest := render(&enginev1.SynthRequest{Rate: 100})
	t.Logf("rate bytes: slowest=%d slow=%d base=%d fast=%d fastest=%d", len(slowest), len(slow), len(base), len(fast), len(fastest))
	if !(len(slowest) > len(slow) && len(slow) > len(base) && len(base) > len(fast) && len(fast) > len(fastest)) {
		t.Fatalf("rate ordering wrong slowest=%d slow=%d base=%d fast=%d fastest=%d", len(slowest), len(slow), len(base), len(fast), len(fastest))
	}
	if len(base) == 0 || float64(len(slow))/float64(len(base)) < 1.15 || float64(len(fast))/float64(len(base)) > 0.85 {
		t.Fatalf("rate deltas too small slow/base=%.3f fast/base=%.3f", float64(len(slow))/float64(len(base)), float64(len(fast))/float64(len(base)))
	}
	// 4x (wire +100): duration must shrink materially without collapsing or
	// degrading into silence/clipping; 0.5x (wire -100) must stretch.
	if ratio := float64(len(fastest)) / float64(len(base)); ratio < 0.15 || ratio > 0.65 {
		t.Fatalf("rate +100 (4.0x) duration ratio = %.3f, want 0.15..0.65", ratio)
	}
	if ratio := float64(len(slowest)) / float64(len(base)); ratio < 1.4 || ratio > 2.6 {
		t.Fatalf("rate -100 (0.5x) duration ratio = %.3f, want 1.4..2.6", ratio)
	}
	fastRMS, baseRMS, fastPeak := pcmRMSBytes(fastest), pcmRMSBytes(base), pcmPeak(fastest)
	if fastRMS < baseRMS*0.2 || fastPeak < 1000 || fastPeak >= 32767 {
		t.Fatalf("rate +100 quality: rms=%.1f base_rms=%.1f peak=%d", fastRMS, baseRMS, fastPeak)
	}
	if slowRMS := pcmRMSBytes(slowest); slowRMS < baseRMS*0.2 {
		t.Fatalf("rate -100 quality: rms=%.1f base_rms=%.1f", slowRMS, baseRMS)
	}
	pitchLow := render(&enginev1.SynthRequest{Pitch: -50})
	pitchHigh := render(&enginev1.SynthRequest{Pitch: 50})
	if bytes.Equal(pitchLow, base) || bytes.Equal(pitchHigh, base) || bytes.Equal(pitchLow, pitchHigh) {
		t.Fatal("pitch did not change PCM")
	}
	if float64(len(pitchLow))/(float64(len(base))) < 0.9 || float64(len(pitchHigh))/float64(len(base)) < 0.9 {
		t.Fatalf("pitch changed duration unexpectedly: low=%d high=%d base=%d", len(pitchLow), len(pitchHigh), len(base))
	}
	mute := render(&enginev1.SynthRequest{Volume: -100})
	if len(mute) != len(base) || pcmPeak(mute) != 0 {
		t.Fatalf("wire -100 mute: len=%d base=%d peak=%d", len(mute), len(base), pcmPeak(mute))
	}
	loud := render(&enginev1.SynthRequest{Volume: 100})
	if len(loud) != len(base) || pcmPeak(loud) == 0 || pcmPeak(loud) >= 32767 {
		t.Fatalf("wire +100 volume: len=%d base=%d peak=%d", len(loud), len(base), pcmPeak(loud))
	}
	quiet := render(&enginev1.SynthRequest{Volume: -50})
	if pcmRMSBytes(quiet) >= pcmRMSBytes(base) || pcmRMSBytes(loud) <= pcmRMSBytes(base) {
		t.Fatal("wire volume scaling did not change RMS")
	}
}

func TestNativeEngineParameters(t *testing.T) {
	dir := testVoicesDir(t)
	cfg, err := resolveConfig(config{VoicesDir: dir, DefaultPreset: "neutral"})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	b, err := newBackend(cfg)
	if err != nil {
		t.Fatalf("newBackend: %v", err)
	}
	defer func() { _ = b.shutdown(context.Background()) }()
	render := func(mod func(*synthRequest)) []byte {
		req := synthRequest{
			VoiceID: "yar_premium", VoiceRate: 22050, Text: "Привет! Это проверка.",
			Rate: 1, Pitch: 0, Volume: 1, VolumeSet: true, Tone: 1,
			DurationScale: 1.15, ChunkSamples: 512, Preset: "neutral",
		}
		mod(&req)
		sink := &nativeSink{}
		if err := b.synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("synthesize: %v", err)
		}
		return sink.pcm()
	}
	base := render(func(*synthRequest) {})
	if len(base) == 0 {
		t.Fatal("base produced no PCM")
	}
	distinct := []struct {
		name string
		mod  func(*synthRequest)
	}{
		{"tone-low", func(r *synthRequest) { r.Tone = 0.5 }},
		{"tone-high", func(r *synthRequest) { r.Tone = 2.0 }},
		{"formant", func(r *synthRequest) { r.FormantShift, r.FormantSet = 0.85, true }},
		{"brightness", func(r *synthRequest) { r.BrightnessDB, r.BrightnessSet = 6, true }},
		{"warmth", func(r *synthRequest) { r.WarmthDB, r.WarmthSet = 6, true }},
		{"resonance", func(r *synthRequest) { r.ResonanceDB, r.ResonanceSet = 6, true }},
		{"breath", func(r *synthRequest) { r.Breathiness, r.BreathSet = 0.5, true }},
		{"dsp-smooth", func(r *synthRequest) { r.DSPSmooth = 0.5 }},
		{"duration-scale", func(r *synthRequest) { r.DurationScale = 0.9 }},
	}
	for _, tc := range distinct {
		got := render(tc.mod)
		if len(got) == 0 || bytes.Equal(got, base) {
			t.Fatalf("%s produced identical/empty PCM (len base=%d got=%d)", tc.name, len(base), len(got))
		}
	}
	// An explicit neutral style value with its SET flag overrides the preset.
	warm := render(func(r *synthRequest) { r.Preset = "warm" })
	warmNeutralFormant := render(func(r *synthRequest) {
		r.Preset = "warm"
		r.FormantShift, r.FormantSet = 1.0, true
	})
	if bytes.Equal(warm, warmNeutralFormant) {
		t.Fatal("FORMANT_SET neutral override did not change preset output")
	}
	// Chunk size affects callbacks, not PCM bytes; threads are deterministic.
	baseSink := &nativeSink{}
	if err := b.synthesize(context.Background(), synthRequest{
		VoiceID: "yar_premium", VoiceRate: 22050, Text: "Привет! Это проверка.",
		Rate: 1, Volume: 1, VolumeSet: true, Tone: 1, DurationScale: 1.15,
		ChunkSamples: 512, Preset: "neutral",
	}, baseSink); err != nil {
		t.Fatalf("base chunk render: %v", err)
	}
	chunkSink := &nativeSink{}
	if err := b.synthesize(context.Background(), synthRequest{
		VoiceID: "yar_premium", VoiceRate: 22050, Text: "Привет! Это проверка.",
		Rate: 1, Volume: 1, VolumeSet: true, Tone: 1, DurationScale: 1.15,
		ChunkSamples: 192, Preset: "neutral",
	}, chunkSink); err != nil {
		t.Fatalf("chunk render: %v", err)
	}
	if chunkSink.firstLen == 0 || chunkSink.firstLen > 192 || chunkSink.firstLen == baseSink.firstLen {
		t.Fatalf("chunk sizes firstLen=%d base=%d", chunkSink.firstLen, baseSink.firstLen)
	}
	if !bytes.Equal(chunkSink.pcm(), baseSink.pcm()) {
		t.Fatal("chunk_samples changed PCM bytes")
	}
	threads1 := render(func(r *synthRequest) { r.Threads = 1 })
	threads2 := render(func(r *synthRequest) { r.Threads = 2 })
	if !bytes.Equal(threads1, threads2) || !bytes.Equal(threads1, base) {
		t.Fatal("threads changed PCM output")
	}
	for _, tc := range []struct {
		name string
		mod  func(*synthRequest)
	}{
		{"beam", func(r *synthRequest) { r.BeamWidth = 16 }},
		{"topk", func(r *synthRequest) { r.TopK = 16 }},
		{"crossfade", func(r *synthRequest) { r.CrossfadeSamples = 8 }},
	} {
		got := render(tc.mod)
		if len(got) == 0 {
			t.Fatalf("%s produced no PCM", tc.name)
		}
	}
}

func TestNativePresetAliases(t *testing.T) {
	dir := testVoicesDir(t)
	cfg, err := resolveConfig(config{VoicesDir: dir, DefaultPreset: "neutral"})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	b, err := newBackend(cfg)
	if err != nil {
		t.Fatalf("newBackend: %v", err)
	}
	defer func() { _ = b.shutdown(context.Background()) }()
	render := func(preset string) []byte {
		sink := &nativeSink{}
		err := b.synthesize(context.Background(), synthRequest{
			VoiceID: "yar_premium", VoiceRate: 22050, Text: "Привет! Это проверка.",
			Rate: 1, Volume: 1, VolumeSet: true, Tone: 1, DurationScale: 1.15,
			ChunkSamples: 512, Preset: preset,
		}, sink)
		if err != nil {
			t.Fatalf("synthesize(%s): %v", preset, err)
		}
		return sink.pcm()
	}
	for alias, canonical := range map[string]string{
		"none": "neutral", "default": "neutral", "youthful": "young",
		"smooth": "velvet", "warm+breath": "warmbreath",
		"warm-breath": "warmbreath", "warm_breath": "warmbreath",
		"soft+low": "softlow", "soft-low": "softlow", "soft_low": "softlow",
	} {
		if !bytes.Equal(render(alias), render(canonical)) {
			t.Fatalf("alias %q differs from canonical %q", alias, canonical)
		}
	}
	if bytes.Equal(render("warmbreath"), render("neutral")) {
		t.Fatal("warmbreath equals neutral")
	}
	aliasCfg, err := resolveConfig(config{VoicesDir: dir, DefaultPreset: "smooth"})
	if err != nil || aliasCfg.DefaultPreset != "velvet" {
		t.Fatalf("config alias normalization = %+v, %v", aliasCfg.DefaultPreset, err)
	}
}

func TestNativeDictionaryPaths(t *testing.T) {
	dir := testVoicesDir(t)
	baseCfg, err := resolveConfig(config{VoicesDir: dir, DefaultPreset: "neutral"})
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	baseBackend, err := newBackend(baseCfg)
	if err != nil {
		t.Fatalf("newBackend: %v", err)
	}
	defer func() { _ = baseBackend.shutdown(context.Background()) }()
	render := func(b backend, text string, dict string) ([]byte, error) {
		sink := &nativeSink{}
		err := b.synthesize(context.Background(), synthRequest{
			VoiceID: "yar_premium", VoiceRate: 22050, Text: text,
			Rate: 1, Volume: 1, VolumeSet: true, Tone: 1, DurationScale: 1.15,
			ChunkSamples: 512, Preset: "neutral", DictDir: dict,
		}, sink)
		return sink.pcm(), err
	}
	ddir := t.TempDir()
	stressFile := filepath.Join(ddir, "stress.dict")
	abbrA := filepath.Join(ddir, "a.dict")
	abbrB := filepath.Join(ddir, "b.dict")
	badFile := filepath.Join(ddir, "bad.dict")
	subdir := filepath.Join(ddir, "sub")
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	subFile := filepath.Join(subdir, "eng.dict")
	for path, body := range map[string]string{
		stressFile: "stress погода 0\n",
		abbrA:      "abbrev АБВ тест один\n",
		abbrB:      "abbrev АБВ тест два\n",
		badFile:    "bogus line\n",
		subFile:    "stress погода 0\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	baseWeather, err := render(baseBackend, "погода", "")
	if err != nil || len(baseWeather) == 0 {
		t.Fatalf("base weather: %v", err)
	}
	for _, dict := range []string{stressFile, subdir, filepath.Join(ddir, "stress.dict:"+abbrB)} {
		got, err := render(baseBackend, "погода", dict)
		if err != nil {
			t.Fatalf("dict %q: %v", dict, err)
		}
		if bytes.Equal(got, baseWeather) {
			t.Fatalf("dict %q did not change PCM", dict)
		}
	}
	// Colon list: later file wins; equal to b-only for "АБВ".
	baseAbbr, err := render(baseBackend, "АБВ", "")
	if err != nil || len(baseAbbr) == 0 {
		t.Fatalf("base abbr: %v", err)
	}
	pair, err := render(baseBackend, "АБВ", abbrA+":"+abbrB)
	if err != nil {
		t.Fatalf("pair dict: %v", err)
	}
	onlyB, err := render(baseBackend, "АБВ", abbrB)
	if err != nil {
		t.Fatalf("b-only dict: %v", err)
	}
	if !bytes.Equal(pair, onlyB) {
		t.Fatal("colon-list later file did not win")
	}
	// Engine-level dict_dir and params.dict_dir override.
	engineCfg, err := resolveConfig(config{VoicesDir: dir, DefaultPreset: "neutral", DictDir: subdir})
	if err != nil {
		t.Fatalf("resolveConfig engine dict: %v", err)
	}
	dictEng, err := newBackend(engineCfg)
	if err != nil {
		t.Fatalf("newBackend engine dict: %v", err)
	}
	defer func() { _ = dictEng.shutdown(context.Background()) }()
	engWeather, err := render(dictEng, "погода", "")
	if err != nil || len(engWeather) == 0 {
		t.Fatalf("engine dict weather: %v", err)
	}
	if bytes.Equal(engWeather, baseWeather) {
		t.Fatal("engine dict_dir had no effect")
	}
	overrideWeather, err := render(dictEng, "погода", abbrA)
	if err != nil {
		t.Fatalf("override dict: %v", err)
	}
	if !bytes.Equal(overrideWeather, baseWeather) {
		t.Fatal("params.dict_dir did not replace engine default")
	}
	if _, err := render(baseBackend, "погода", badFile); err == nil || !strings.Contains(err.Error(), "bad.dict") {
		t.Fatalf("malformed dict error = %v", err)
	}
	// dict_path alias reaches engine_new and stream params.
	pathCfg, err := resolveConfig(config{VoicesDir: dir, DefaultPreset: "neutral", DictPath: stressFile})
	if err != nil {
		t.Fatalf("resolveConfig dict_path: %v", err)
	}
	pathEng, err := newBackend(pathCfg)
	if err != nil {
		t.Fatalf("newBackend dict_path: %v", err)
	}
	defer func() { _ = pathEng.shutdown(context.Background()) }()
	pathWeather, err := render(pathEng, "погода", pathCfg.effectiveDictDir())
	if err != nil || bytes.Equal(pathWeather, baseWeather) {
		t.Fatalf("dict_path alias had no effect: %v", err)
	}
}

func TestNativeCancelAndConcurrency(t *testing.T) {
	dir := testVoicesDir(t)
	eng := newNativeTestEngine(t, config{VoicesDir: dir, DefaultPreset: "neutral"})

	// Cancel after the first emitted PCM chunk.
	ctx, cancel := context.WithCancel(context.Background())
	sink := &nativeSink{}
	sink.onChunk = cancel
	err := eng.Synthesize(ctx, &enginev1.SynthRequest{
		Voice: "yar_premium", Text: strings.Repeat("Это проверка отмены синтеза речи. ", 4),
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

	// Pre-cancelled context returns promptly without invoking the backend.
	pre, preCancel := context.WithCancel(context.Background())
	preCancel()
	if err := eng.Synthesize(pre, &enginev1.SynthRequest{Voice: "yar_premium", Text: "Привет!"}, &nativeSink{}); err == nil {
		t.Fatal("Synthesize(pre-cancelled) returned nil")
	}

	// Concurrent streams share the engine handle safely.
	const workers = 2
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	stats := make([]*nativeSink, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		i := i
		stats[i] = &nativeSink{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errCh <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
				Voice: "yar_premium", Text: "Привет! Это проверка.", Rate: -20,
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
		chunks, bytesWritten, nonzero, rate := s.stats()
		if chunks == 0 || bytesWritten == 0 || nonzero == 0 || rate != 22050 {
			t.Fatalf("worker %d stats chunks=%d bytes=%d nonzero=%d rate=%d", i, chunks, bytesWritten, nonzero, rate)
		}
	}
}

func TestNativeMissingVoicesDir(t *testing.T) {
	dir := t.TempDir()
	cfg, err := resolveConfig(config{VoicesDir: dir, DefaultPreset: "neutral"})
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
