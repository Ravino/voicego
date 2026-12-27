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

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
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
	return "fake-lumen 0.1.0"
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

func testConfig() config {
	return config{VoicesDir: "/test/voices", DefaultPreset: "neutral"}
}

func newTestEngine(t *testing.T, cfg config, fake *fakeBackend) *lumenEngine {
	t.Helper()
	eng, err := newEngineWithBackend(cfg, fake, testLogger())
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
	if info.GetName() != "lumen" || info.GetPluginVersion() != pluginVersion {
		t.Fatalf("identity = %q/%q", info.GetName(), info.GetPluginVersion())
	}
	if info.GetLibraryVersion() != "fake-lumen 0.1.0" {
		t.Fatalf("library version = %q", info.GetLibraryVersion())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("default format = %v", info.GetDefaultFormat())
	}
	if info.GetDefaultVoice() != "yar_premium" || info.GetDefaultLanguage() != "ru" {
		t.Fatalf("defaults = %q/%q", info.GetDefaultVoice(), info.GetDefaultLanguage())
	}
	caps := info.GetCaps()
	if caps == nil || !caps.GetSupportsCancel() || !caps.GetReentrantSynthesis() ||
		caps.GetSupportsSsml() || caps.GetSupportsIndexMarks() || caps.GetSupportsProgress() ||
		caps.GetSupportsSpelling() || caps.GetSupportsVoiceType() || caps.GetSupportsPitchRange() ||
		caps.GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Fatalf("caps = %+v", caps)
	}

	langs, err := eng.Languages(context.Background())
	if err != nil || len(langs) != 1 || langs[0].GetCode() != "ru" {
		t.Fatalf("Languages = %+v, %v", langs, err)
	}
	voices, err := eng.Voices(context.Background(), "")
	if err != nil || len(voices) != 4 {
		t.Fatalf("Voices(all) = %d, %v", len(voices), err)
	}
	for _, v := range voices {
		if v.GetLanguage() != "ru" || v.GetSampleRate() != 22050 || v.GetGender() == "" {
			t.Fatalf("voice entry = %+v", v)
		}
	}
	if vs, _ := eng.Voices(context.Background(), "en"); len(vs) != 0 {
		t.Fatalf("Voices(en) = %d", len(vs))
	}

	ok, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{})
	if err != nil || !ok.GetValid() {
		t.Fatalf("Validate() = %+v, %v", ok, err)
	}
	ok, err = eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "kira", Language: "ru"})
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

func TestEnginePresetsAndMapping(t *testing.T) {
	fake := newFakeBackend()
	cfg := testConfig()
	cfg.DefaultVoice = "kira"
	cfg.DefaultPreset = "warm"
	cfg.VoicePresets = map[string]string{"yar_premium": "deep"}
	cfg.DictDir = "/data/dicts"
	cfg.OutputRate = 48000
	cfg.Normalize = true
	cfg.EarlyStream = true
	cfg.Tone = 1.25
	cfg.DSPSmooth = 0.5
	cfg.DurationScale = 1.25
	cfg.ChunkSamples = 2048
	cfg.Threads = 2
	cfg.BeamWidth = 64
	cfg.TopK = 320
	cfg.CrossfadeSamples = 128
	formant, brightness, warmth, resonance, breath := 1.1, 2.0, -3.0, 4.0, 0.3
	cfg.FormantShift, cfg.BrightnessDB, cfg.WarmthDB, cfg.ResonanceDB, cfg.Breathiness =
		&formant, &brightness, &warmth, &resonance, &breath
	eng := newTestEngine(t, cfg, fake)
	info, _ := eng.Info(context.Background())
	if info.GetDefaultVoice() != "kira" {
		t.Fatalf("default voice = %q", info.GetDefaultVoice())
	}
	for _, v := range func() []*enginev1.Voice { v, _ := eng.Voices(context.Background(), ""); return v }() {
		if v.GetSampleRate() != 48000 {
			t.Fatalf("voice %s rate = %d, want 48000", v.GetName(), v.GetSampleRate())
		}
	}
	reqs := []*enginev1.SynthRequest{
		{Voice: "yar_premium", Text: "Привет", Rate: -50, Pitch: 100, Volume: 50},
		{Voice: "kira", Text: "  Привет <break/> мир  ", Ssml: true, Rate: 100},
		{Text: "Привет"},
	}
	for i, req := range reqs {
		if err := eng.Synthesize(context.Background(), req, &testSink{}); err != nil {
			t.Fatalf("Synthesize[%d]: %v", i, err)
		}
	}
	calls := fake.calls()
	if len(calls) != 3 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[0].Preset != "deep" || calls[1].Preset != "warm" || calls[2].Preset != "warm" {
		t.Fatalf("presets = %q/%q/%q", calls[0].Preset, calls[1].Preset, calls[2].Preset)
	}
	if calls[0].Text != "Привет" || calls[1].Text != "Привет  мир" {
		t.Fatalf("texts = %q / %q", calls[0].Text, calls[1].Text)
	}
	if math.Abs(float64(calls[0].Rate)-0.75) > 1e-6 || calls[0].Pitch != 6 || math.Abs(float64(calls[0].Volume)-1.5) > 1e-6 {
		t.Fatalf("mapped params = %+v", calls[0])
	}
	if math.Abs(float64(calls[1].Rate)-4.0) > 1e-6 || calls[2].Rate != 1.0 {
		t.Fatalf("mapped rates = %v/%v, want 4.0/1.0", calls[1].Rate, calls[2].Rate)
	}
	for _, c := range calls {
		if c.VoiceRate != 48000 || c.OutputRate != 48000 || !c.Normalize || !c.EarlyStream || c.DictDir != "/data/dicts" {
			t.Fatalf("call = %+v", c)
		}
		if c.Tone != 1.25 || c.DSPSmooth != 0.5 || c.DurationScale != 1.25 ||
			c.ChunkSamples != 2048 || c.Threads != 2 || c.BeamWidth != 64 ||
			c.TopK != 320 || c.CrossfadeSamples != 128 || !c.VolumeSet {
			t.Fatalf("engine params = %+v", c)
		}
		if !c.FormantSet || c.FormantShift != 1.1 || !c.BrightnessSet || c.BrightnessDB != 2.0 ||
			!c.WarmthSet || c.WarmthDB != -3.0 || !c.ResonanceSet || c.ResonanceDB != 4.0 ||
			!c.BreathSet || c.Breathiness != 0.3 {
			t.Fatalf("style params = %+v", c)
		}
	}
	if calls[0].VoiceID != "yar_premium" || calls[2].VoiceID != "kira" {
		t.Fatalf("voice ids = %q/%q", calls[0].VoiceID, calls[2].VoiceID)
	}

	// Default config keeps raw (non-normalized) output and native rate.
	rawFake := newFakeBackend()
	raw := newTestEngine(t, testConfig(), rawFake)
	if err := raw.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); err != nil {
		t.Fatalf("Synthesize(raw): %v", err)
	}
	if c := rawFake.calls()[0]; c.Normalize || c.EarlyStream || c.OutputRate != 0 || c.Preset != "neutral" || c.VoiceRate != 22050 {
		t.Fatalf("raw call = %+v", c)
	}

	aliasCfg := testConfig()
	aliasCfg.DictPath = "/data/alias-dicts"
	aliasFake := newFakeBackend()
	aliasEng := newTestEngine(t, aliasCfg, aliasFake)
	if err := aliasEng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); err != nil {
		t.Fatalf("Synthesize(dict_path alias): %v", err)
	}
	if c := aliasFake.calls()[0]; c.DictDir != "/data/alias-dicts" || c.FormantSet || c.BrightnessSet ||
		c.WarmthSet || c.ResonanceSet || c.BreathSet {
		t.Fatalf("dict_path alias / unset style = %+v", c)
	}

	badCfg := testConfig()
	badCfg.VoicePresets = map[string]string{"unknown": "warm"}
	if _, err := newEngineWithBackend(badCfg, newFakeBackend(), testLogger()); err == nil {
		t.Fatal("unknown voice_presets key did not fail init")
	}
	badCfg = testConfig()
	badCfg.DefaultVoice = "unknown"
	if _, err := newEngineWithBackend(badCfg, newFakeBackend(), testLogger()); err == nil {
		t.Fatal("unknown default_voice did not fail init")
	}
}

func TestEngineBackendErrorAndValidation(t *testing.T) {
	fake := newFakeBackend()
	fake.synthFn = func(context.Context, synthRequest, enginesdk.Sink) error {
		return errors.New("boom")
	}
	eng := newTestEngine(t, testConfig(), fake)
	err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{})
	if status.Code(err) != codes.Internal {
		t.Fatalf("backend error = %v, want Internal", err)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Voice: "missing", Text: "Привет"}, &testSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown voice err = %v", err)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет", Language: "en"}, &testSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown language err = %v", err)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: " \x00 "}, &testSink{}); err != nil {
		t.Fatalf("Synthesize(empty): %v", err)
	}
	if len(fake.calls()) != 1 {
		t.Fatalf("empty/invalid calls reached backend: %d", len(fake.calls()))
	}
}

func TestEngineCancelAndShutdown(t *testing.T) {
	fake := newFakeBackend()
	started := make(chan struct{})
	release := make(chan struct{})
	fake.synthFn = func(ctx context.Context, req synthRequest, sink enginesdk.Sink) error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}
	eng := newTestEngine(t, testConfig(), fake)
	errCh := make(chan error, 1)
	go func() {
		errCh <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{UtteranceId: "u1", Text: "Привет"}, &testSink{})
	}()
	<-started
	if ok, err := eng.Cancel(context.Background(), "u1"); err != nil || !ok {
		t.Fatalf("Cancel(u1) = %v, %v", ok, err)
	}
	if ok, err := eng.Cancel(context.Background(), "u1"); err != nil || ok {
		t.Fatalf("second Cancel(u1) = %v, %v", ok, err)
	}
	if ok, err := eng.Cancel(context.Background(), "missing"); err != nil || ok {
		t.Fatalf("Cancel(missing) = %v, %v", ok, err)
	}
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize(cancelled) = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Synthesize did not return after Cancel")
	}
	close(release)

	started2 := make(chan struct{})
	fake.synthFn = func(ctx context.Context, req synthRequest, sink enginesdk.Sink) error {
		select {
		case <-started2:
		default:
			close(started2)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	dupDone := make(chan error, 1)
	go func() {
		dupDone <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{UtteranceId: "dup", Text: "Привет"}, &testSink{})
	}()
	<-started2
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{UtteranceId: "dup", Text: "Привет"}, &testSink{}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate utterance = %v, want AlreadyExists", err)
	}
	if ok, err := eng.Cancel(context.Background(), "dup"); err != nil || !ok {
		t.Fatalf("Cancel(dup) = %v, %v", ok, err)
	}
	select {
	case err := <-dupDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("dup Synthesize = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dup Synthesize did not return")
	}
	if err := eng.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := eng.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Synthesize after shutdown = %v", err)
	}
	if fake.shutdownCalls != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", fake.shutdownCalls)
	}
}

func TestEnginePerVoiceToneOverride(t *testing.T) {
	fake := newFakeBackend()
	cfg := testConfig()
	cfg.Tone = 1.25
	eng := newTestEngine(t, cfg, fake)
	voices, err := eng.Voices(context.Background(), "")
	if err != nil || len(voices) < 2 {
		t.Fatalf("Voices = %v, %v", voices, err)
	}
	first, second := voices[0].GetName(), voices[1].GetName()
	cfg.VoiceTones = map[string]float64{first: 1.5}
	eng = newTestEngine(t, cfg, fake)
	fake = newFakeBackend()
	eng = newTestEngine(t, cfg, fake)
	for _, voice := range []string{first, second} {
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Voice: voice, Text: "Привет"}, &testSink{}); err != nil {
			t.Fatalf("Synthesize(%s): %v", voice, err)
		}
	}
	calls := fake.calls()
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	if math.Abs(float64(calls[0].Tone)-1.5) > 1e-6 {
		t.Fatalf("%s tone = %v, want 1.5", first, calls[0].Tone)
	}
	if math.Abs(float64(calls[1].Tone)-(1.25)) > 1e-6 {
		t.Fatalf("%s tone = %v, want global 1.25", second, calls[1].Tone)
	}
}
