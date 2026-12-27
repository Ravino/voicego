package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

type testSink struct {
	mu     sync.Mutex
	chunks []sinkChunk
}

type sinkChunk struct {
	data     []byte
	rate     uint32
	channels uint32
	format   enginev1.PCMFormat
}

func (s *testSink) WritePCM(data []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	copied := append([]byte(nil), data...)
	s.mu.Lock()
	s.chunks = append(s.chunks, sinkChunk{data: copied, rate: rate, channels: channels, format: format})
	s.mu.Unlock()
	return nil
}

func (s *testSink) Mark(string) error     { return nil }
func (s *testSink) Progress(uint32) error { return nil }
func (s *testSink) snapshot() []sinkChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sinkChunk(nil), s.chunks...)
}

type fakeBackend struct {
	mu            sync.Mutex
	lib           string
	entries       []catalogEntry
	listErr       error
	synthFn       func(ctx context.Context, req synthRequest, sink enginesdk.Sink) error
	synthCalls    []synthRequest
	shutdownCalls int
	shutdownFn    func(context.Context) error
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{entries: testEntries()}
}

func (b *fakeBackend) libraryVersion() string {
	if b.lib != "" {
		return b.lib
	}
	return "fake-zarya 0.1.0"
}

func (b *fakeBackend) reentrant() bool { return true }

func (b *fakeBackend) listVoices(string) ([]catalogEntry, error) {
	return b.entries, b.listErr
}

func (b *fakeBackend) synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error {
	b.mu.Lock()
	b.synthCalls = append(b.synthCalls, req)
	fn := b.synthFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, req, sink)
	}
	pcm := make([]byte, 4)
	binary.LittleEndian.PutUint16(pcm[0:], 1234)
	binary.LittleEndian.PutUint16(pcm[2:], uint16(0xffff))
	return sink.WritePCM(pcm, req.VoiceRate, 1, pcmFormat)
}

func (b *fakeBackend) shutdown(ctx context.Context) error {
	b.mu.Lock()
	b.shutdownCalls++
	fn := b.shutdownFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

func (b *fakeBackend) calls() []synthRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]synthRequest(nil), b.synthCalls...)
}

func (b *fakeBackend) shutdownCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.shutdownCalls
}

func testConfig() config {
	return config{VoicesDir: "/test/voices", ChunkSamples: defaultChunkSamples}
}

func newTestEngine(t *testing.T, cfg config, fake *fakeBackend) *zaryaEngine {
	t.Helper()
	eng, err := newEngineWithBackend(cfg, fake, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newEngineWithBackend: %v", err)
	}
	return eng
}

func TestEngineInfoAndCatalog(t *testing.T) {
	eng := newTestEngine(t, testConfig(), newFakeBackend())
	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.GetName() != "zarya" || info.GetPluginVersion() != pluginVersion {
		t.Fatalf("identity = %q/%q", info.GetName(), info.GetPluginVersion())
	}
	if info.GetLibraryVersion() != "fake-zarya 0.1.0" {
		t.Fatalf("library version = %q", info.GetLibraryVersion())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("default format = %v", info.GetDefaultFormat())
	}
	if info.GetDefaultVoice() != "sonya" || info.GetDefaultLanguage() != "ru" {
		t.Fatalf("defaults = %q/%q", info.GetDefaultVoice(), info.GetDefaultLanguage())
	}
	caps := info.GetCaps()
	if caps == nil || !caps.GetSupportsCancel() || !caps.GetReentrantSynthesis() ||
		caps.GetSupportsSsml() || caps.GetSupportsIndexMarks() || caps.GetSupportsProgress() ||
		caps.GetSupportsSpelling() || caps.GetSupportsVoiceType() || caps.GetSupportsPitchRange() ||
		caps.GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Fatalf("caps = %+v", caps)
	}
	if info.GetDefaultPunctuation() != "" {
		t.Fatalf("default punctuation = %q", info.GetDefaultPunctuation())
	}

	langs, err := eng.Languages(context.Background())
	if err != nil || len(langs) != 1 || langs[0].GetCode() != "ru" {
		t.Fatalf("Languages = %+v, %v", langs, err)
	}
	voices, err := eng.Voices(context.Background(), "")
	if err != nil || len(voices) != 1 {
		t.Fatalf("Voices(all) = %d, %v", len(voices), err)
	}
	voicesRu, err := eng.Voices(context.Background(), "ru")
	if err != nil || len(voicesRu) != 1 {
		t.Fatalf("Voices(ru) = %d, %v", len(voicesRu), err)
	}
	voicesEn, err := eng.Voices(context.Background(), "en")
	if err != nil || len(voicesEn) != 0 {
		t.Fatalf("Voices(en) = %d, %v", len(voicesEn), err)
	}
	for _, v := range voices {
		if v.GetLanguage() != "ru" || v.GetName() != "sonya" || v.GetGender() != "female" || v.GetSampleRate() != 22050 {
			t.Fatalf("voice entry = %+v", v)
		}
	}

	ok, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{})
	if err != nil || !ok.GetValid() {
		t.Fatalf("Validate() = %+v, %v", ok, err)
	}
	ok, err = eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "sonya", Language: "ru"})
	if err != nil || !ok.GetValid() {
		t.Fatalf("Validate(known) = %+v, %v", ok, err)
	}
	bad, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "missing"})
	if err != nil || bad.GetValid() || len(bad.GetMissing()) == 0 {
		t.Fatalf("Validate(missing voice) = %+v, %v", bad, err)
	}
	bad, err = eng.Validate(context.Background(), &enginev1.ValidateRequest{Language: "en"})
	if err != nil || bad.GetValid() || len(bad.GetMissing()) == 0 {
		t.Fatalf("Validate(missing language) = %+v, %v", bad, err)
	}
}

func TestEngineEmptyCatalog(t *testing.T) {
	fake := newFakeBackend()
	fake.entries = nil
	fake.listErr = errors.New("read voices dir /nowhere: no such file or directory")
	eng := newTestEngine(t, testConfig(), fake)
	if voices, _ := eng.Voices(context.Background(), ""); len(voices) != 0 {
		t.Fatalf("voices = %d, want 0", len(voices))
	}
	res, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{})
	if err != nil || res.GetValid() {
		t.Fatalf("Validate(empty catalog) = %+v, %v", res, err)
	}
	if res.GetDetail() == "" || len(res.GetMissing()) == 0 {
		t.Fatalf("Validate(empty catalog) lacks actionable detail: %+v", res)
	}
	err = eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Synthesize(empty catalog) = %v, want FailedPrecondition", err)
	}
}

func TestEngineTonesAndDefaultVoice(t *testing.T) {
	fake := newFakeBackend()
	cfg := testConfig()
	cfg.DefaultVoice = "sonya"
	cfg.Tone = -0.3
	cfg.VoiceTones = map[string]float64{"SONYA": 0.4}
	eng := newTestEngine(t, cfg, fake)
	info, _ := eng.Info(context.Background())
	if info.GetDefaultVoice() != "sonya" {
		t.Fatalf("default voice = %q", info.GetDefaultVoice())
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	calls := fake.calls()
	if len(calls) != 1 || math.Abs(float64(calls[0].Tone)-0.4) > 1e-6 {
		t.Fatalf("tone override call = %+v", calls)
	}

	// Without a per-voice entry the global tone applies.
	cfg = testConfig()
	cfg.Tone = -0.3
	fake2 := newFakeBackend()
	eng = newTestEngine(t, cfg, fake2)
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if calls := fake2.calls(); len(calls) != 1 || math.Abs(float64(calls[0].Tone)+0.3) > 1e-6 {
		t.Fatalf("global tone call = %+v", calls)
	}

	// Unknown voice_tones key / default_voice fail engine init.
	badCfg := testConfig()
	badCfg.VoiceTones = map[string]float64{"unknown": 0.2}
	if _, err := newEngineWithBackend(badCfg, newFakeBackend(), testLogger()); err == nil {
		t.Fatal("unknown voice_tones key did not fail init")
	}
	badCfg = testConfig()
	badCfg.DefaultVoice = "unknown"
	if _, err := newEngineWithBackend(badCfg, newFakeBackend(), testLogger()); err == nil {
		t.Fatal("unknown default_voice did not fail init")
	}
}

func TestEnginePresetsAndStyleOverrides(t *testing.T) {
	fake := newFakeBackend()
	cfg := testConfig()
	cfg.DefaultVoice = "sonya"
	cfg.DefaultPreset = "warm"
	cfg.VoicePresets = map[string]string{"SONYA": "deep"}
	cfg.Tone = 0.25
	cfg.VoiceTones = map[string]float64{"sonya": -0.5}
	pitch, formant, eqLow, eqPresence, eqHigh, breath, pause := 1.5, 1.05, 2.0, -1.5, -2.0, -18.0, 0.9
	cfg.PitchSemitones, cfg.FormantScale, cfg.EQLowDB, cfg.EQPresenceDB, cfg.EQHighDB, cfg.BreathDB, cfg.PauseScale =
		&pitch, &formant, &eqLow, &eqPresence, &eqHigh, &breath, &pause
	eng := newTestEngine(t, cfg, fake)
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	calls := fake.calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	c := calls[0]
	if c.Preset != "deep" {
		t.Fatalf("preset = %q, want deep", c.Preset)
	}
	if math.Abs(float64(c.Tone)+0.5) > 1e-6 {
		t.Fatalf("tone = %v, want -0.5", c.Tone)
	}
	if !c.PitchSemitonesSet || c.PitchSemitones != 1.5 ||
		!c.FormantSet || c.FormantScale != 1.05 ||
		!c.EQLowSet || c.EQLowDB != 2.0 ||
		!c.EQPresenceSet || c.EQPresenceDB != -1.5 ||
		!c.EQHighSet || c.EQHighDB != -2.0 ||
		!c.BreathSet || c.BreathDB != -18.0 ||
		!c.PauseSet || c.PauseScale != 0.9 {
		t.Fatalf("style params = %+v", c)
	}

	// Without a per-voice preset entry DefaultPreset applies; no style
	// overrides leave all *Set flags false.
	cfg = testConfig()
	cfg.DefaultPreset = "bright"
	fake2 := newFakeBackend()
	eng = newTestEngine(t, cfg, fake2)
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); err != nil {
		t.Fatalf("Synthesize default preset: %v", err)
	}
	if c := fake2.calls()[0]; c.Preset != "bright" || c.PitchSemitonesSet ||
		c.FormantSet || c.EQLowSet || c.EQPresenceSet || c.EQHighSet || c.BreathSet || c.PauseSet {
		t.Fatalf("default preset / unset style = %+v", c)
	}

	// Empty DefaultPreset falls back to neutral; unknown voice_presets key
	// fails engine init.
	fake3 := newFakeBackend()
	eng = newTestEngine(t, testConfig(), fake3)
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); err != nil {
		t.Fatalf("Synthesize neutral default: %v", err)
	}
	if c := fake3.calls()[0]; c.Preset != "neutral" {
		t.Fatalf("preset = %q, want neutral", c.Preset)
	}
	badCfg := testConfig()
	badCfg.VoicePresets = map[string]string{"unknown": "warm"}
	if _, err := newEngineWithBackend(badCfg, newFakeBackend(), testLogger()); err == nil {
		t.Fatal("unknown voice_presets key did not fail init")
	}
}

func TestEngineSynthesizeMapping(t *testing.T) {
	fake := newFakeBackend()
	cfg := testConfig()
	cfg.DictPath = "/dicts/overlay.tsv"
	cfg.ChunkSamples = 256
	eng := newTestEngine(t, cfg, fake)
	sink := &testSink{}
	req := &enginev1.SynthRequest{
		Voice:  "sonya",
		Text:   "  Привет!  ",
		Rate:   50,
		Pitch:  -50,
		Volume: 25,
	}
	if err := eng.Synthesize(context.Background(), req, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	calls := fake.calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	sr := calls[0]
	if sr.Text != "Привет!" {
		t.Fatalf("text = %q, want trimmed", sr.Text)
	}
	if sr.VoiceID != "sonya" || sr.VoicePath != "/voices/sonya" || sr.VoiceRate != 22050 {
		t.Fatalf("voice = %q path=%q rate=%d", sr.VoiceID, sr.VoicePath, sr.VoiceRate)
	}
	if math.Abs(float64(sr.Rate)-1.75) > 1e-6 {
		t.Fatalf("rate = %v, want 1.75", sr.Rate)
	}
	if !sr.PitchSet || math.Abs(float64(sr.Pitch)-math.Exp2(-0.25)) > 1e-6 {
		t.Fatalf("pitch = %v set=%v, want exp2(-0.25)", sr.Pitch, sr.PitchSet)
	}
	if math.Abs(float64(sr.Volume)-1.25) > 1e-6 {
		t.Fatalf("volume = %v, want 1.25", sr.Volume)
	}
	if sr.DictPath != "/dicts/overlay.tsv" || sr.ChunkSamples != 256 {
		t.Fatalf("dict/chunk = %q/%d", sr.DictPath, sr.ChunkSamples)
	}
	chunks := sink.snapshot()
	if len(chunks) != 1 || chunks[0].rate != 22050 || chunks[0].channels != 1 || chunks[0].format != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("sink chunks = %+v", chunks)
	}
	if len(chunks[0].data) != 4 {
		t.Fatalf("pcm bytes = %d", len(chunks[0].data))
	}

	// Pitch 0 leaves PitchSet false; defaults are rate 1, volume 1.
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); err != nil {
		t.Fatalf("Synthesize pitch 0: %v", err)
	}
	sr = fake.calls()[1]
	if sr.PitchSet || sr.Pitch != 0 || sr.Rate != 1 || sr.Volume != 1 || sr.Tone != 0 {
		t.Fatalf("default params = %+v", sr)
	}
}

func TestEngineSynthesizeTextHandling(t *testing.T) {
	fake := newFakeBackend()
	eng := newTestEngine(t, testConfig(), fake)

	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "   \t\n"}, &testSink{}); err != nil {
		t.Fatalf("whitespace Synthesize: %v", err)
	}
	if len(fake.calls()) != 0 {
		t.Fatalf("whitespace text reached backend")
	}

	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "<speak>Привет</speak>", Ssml: true}, &testSink{}); err != nil {
		t.Fatalf("ssml Synthesize: %v", err)
	}
	if got := fake.calls()[0].Text; got != "Привет" {
		t.Fatalf("ssml text = %q, want Привет", got)
	}

	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "При\x00вет"}, &testSink{}); err != nil {
		t.Fatalf("nul Synthesize: %v", err)
	}
	if got := fake.calls()[1].Text; got != "При вет" {
		t.Fatalf("nul text = %q, want space replacement", got)
	}

	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Voice: "missing", Text: "Привет"}, &testSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown voice error = %v, want InvalidArgument", err)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Language: "en", Text: "Привет"}, &testSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown language error = %v, want InvalidArgument", err)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, nil); status.Code(err) != codes.Internal {
		t.Fatalf("nil sink error = %v, want Internal", err)
	}
}

func TestEngineCancelDuplicateAndShutdown(t *testing.T) {
	fake := newFakeBackend()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	fake.synthFn = func(ctx context.Context, _ synthRequest, _ enginesdk.Sink) error {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}
	eng := newTestEngine(t, testConfig(), fake)

	done := make(chan error, 1)
	go func() {
		done <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "Привет", UtteranceId: "u1",
		}, &testSink{})
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("synth did not start")
	}
	dupErr := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "Привет", UtteranceId: "u1",
	}, &testSink{})
	if status.Code(dupErr) != codes.AlreadyExists {
		t.Fatalf("duplicate utterance id = %v, want AlreadyExists", dupErr)
	}
	if accepted, err := eng.Cancel(context.Background(), ""); err != nil || accepted {
		t.Fatalf("Cancel(empty) = %v, %v", accepted, err)
	}
	if accepted, err := eng.Cancel(context.Background(), "unknown"); err != nil || accepted {
		t.Fatalf("Cancel(unknown) = %v, %v", accepted, err)
	}
	if accepted, err := eng.Cancel(context.Background(), "u1"); err != nil || !accepted {
		t.Fatalf("Cancel(u1) = %v, %v", accepted, err)
	}
	if accepted, _ := eng.Cancel(context.Background(), "u1"); accepted {
		t.Fatal("second Cancel(u1) accepted")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not return after Cancel")
	}
	if accepted, _ := eng.Cancel(context.Background(), "u1"); accepted {
		t.Fatal("Cancel after completion accepted")
	}

	// Shutdown cancels in-flight synthesis, waits for it, and shuts down once.
	done2 := make(chan error, 1)
	go func() {
		done2 <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "Привет", UtteranceId: "u2",
		}, &testSink{})
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := eng.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-done2:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight after Shutdown = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight Synthesize did not finish after Shutdown")
	}
	if err := eng.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if fake.shutdownCount() != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", fake.shutdownCount())
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Synthesize after Shutdown = %v, want FailedPrecondition", err)
	}
	close(release)
}
