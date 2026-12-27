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
	return "fake-vesper 0.1.0"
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
	return config{VoicesDir: "/test/voices", Backend: "auto", DefaultPreset: "neutral"}
}

func newTestEngine(t *testing.T, cfg config, fake *fakeBackend) *vesperEngine {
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
	if info.GetName() != "vesper" || info.GetPluginVersion() != pluginVersion {
		t.Fatalf("identity = %q/%q", info.GetName(), info.GetPluginVersion())
	}
	if info.GetLibraryVersion() != "fake-vesper 0.1.0" {
		t.Fatalf("library version = %q", info.GetLibraryVersion())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("default format = %v", info.GetDefaultFormat())
	}
	if info.GetDefaultVoice() != "mark" || info.GetDefaultLanguage() != "ru" {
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
	if err != nil || len(voices) != 2 {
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
	ok, err = eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "taya", Language: "ru"})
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

func TestEngineSynthesizeMapping(t *testing.T) {
	fake := newFakeBackend()
	cfg := testConfig()
	cfg.DefaultVoice = "taya"
	cfg.Backend = "native"
	cfg.Tone = -0.4
	cfg.DefaultPreset = "warmbreath"
	cfg.Breath = 0.25
	cfg.FormantScale = 1.15
	cfg.DictDir = "/data/dictdir"
	cfg.DictPath = "/data/a.dict:/data/b.dict"
	eng := newTestEngine(t, cfg, fake)
	info, _ := eng.Info(context.Background())
	if info.GetDefaultVoice() != "taya" {
		t.Fatalf("default voice = %q", info.GetDefaultVoice())
	}
	sink := &testSink{}
	req := &enginev1.SynthRequest{
		Text: "  Привет <break/> мир  ", Ssml: true,
		Rate: -50, Pitch: 100, Volume: 50,
		Punctuation: "some", CapLetRecogn: "all", PitchRange: 5, VoiceType: "child", Spelling: true,
	}
	if err := eng.Synthesize(context.Background(), req, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	calls := fake.calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	c := calls[0]
	if c.VoiceID != "taya" || c.VoiceRate != 22050 || c.Backend != "native" {
		t.Fatalf("request = %+v", c)
	}
	if c.Text != "Привет  мир" {
		t.Fatalf("text = %q, want SSML stripped/trimmed", c.Text)
	}
	if math.Abs(float64(c.Rate)-0.75) > 1e-6 || c.Pitch != 6 || math.Abs(float64(c.Volume)-1.5) > 1e-6 || c.Tone != -0.4 {
		t.Fatalf("params = %+v", c)
	}
	if c.Persona != "warmbreath" || math.Abs(float64(c.Breath)-0.25) > 1e-6 || math.Abs(float64(c.FormantScale)-1.15) > 1e-6 {
		t.Fatalf("timbre params = %+v", c)
	}
	if c.DictDir != "/data/dictdir" || c.DictPath != "/data/a.dict:/data/b.dict" {
		t.Fatalf("dict params = %+v", c)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет", Rate: 100}, &testSink{}); err != nil {
		t.Fatalf("Synthesize(max rate): %v", err)
	}
	if c := fake.calls()[1]; c.Rate != 4.0 {
		t.Fatalf("max rate = %v, want 4.0", c.Rate)
	}
	chunks := sink.snapshot()
	if len(chunks) != 1 || chunks[0].rate != 22050 || chunks[0].channels != 1 || chunks[0].format != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("chunks = %+v", chunks)
	}

	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: " \x00 "}, &testSink{}); err != nil {
		t.Fatalf("Synthesize(empty): %v", err)
	}
	if len(fake.calls()) != 2 {
		t.Fatalf("empty text invoked backend: %d calls", len(fake.calls()))
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Voice: "missing", Text: "Привет"}, &testSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown voice err = %v", err)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет", Language: "en"}, &testSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown language err = %v", err)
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

	// Duplicate active utterance id is rejected while the first is running.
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

func TestEngineBackendErrorMapping(t *testing.T) {
	fake := newFakeBackend()
	fake.synthFn = func(context.Context, synthRequest, enginesdk.Sink) error {
		return errors.New("boom")
	}
	eng := newTestEngine(t, testConfig(), fake)
	err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет"}, &testSink{})
	if status.Code(err) != codes.Internal {
		t.Fatalf("backend error = %v, want Internal", err)
	}
}

func TestEnginePerVoiceToneOverride(t *testing.T) {
	fake := newFakeBackend()
	cfg := testConfig()
	cfg.Tone = -0.4
	eng := newTestEngine(t, cfg, fake)
	voices, err := eng.Voices(context.Background(), "")
	if err != nil || len(voices) < 2 {
		t.Fatalf("Voices = %v, %v", voices, err)
	}
	first, second := voices[0].GetName(), voices[1].GetName()
	cfg.VoiceTones = map[string]float64{first: 0.6}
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
	if math.Abs(float64(calls[0].Tone)-0.6) > 1e-6 {
		t.Fatalf("%s tone = %v, want 0.6", first, calls[0].Tone)
	}
	if math.Abs(float64(calls[1].Tone)-(-0.4)) > 1e-6 {
		t.Fatalf("%s tone = %v, want global -0.4", second, calls[1].Tone)
	}
}

func TestEnginePerVoiceTimbreOverrides(t *testing.T) {
	cfg := testConfig()
	cfg.DefaultPreset = "warm"
	cfg.Breath = 0.2
	cfg.FormantScale = 1.1
	cfg.VoicePresets = map[string]string{"mark": "whisper"}
	cfg.VoiceBreaths = map[string]float64{"mark": 0.6}
	cfg.VoiceFormantScales = map[string]float64{"mark": 0.85}
	fake := newFakeBackend()
	eng := newTestEngine(t, cfg, fake)
	voices, err := eng.Voices(context.Background(), "")
	if err != nil || len(voices) < 2 {
		t.Fatalf("Voices = %v, %v", voices, err)
	}
	first, second := voices[0].GetName(), voices[1].GetName()
	if first != "mark" {
		t.Fatalf("first voice = %q, want mark", first)
	}
	for _, voice := range []string{first, second} {
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Voice: voice, Text: "Привет"}, &testSink{}); err != nil {
			t.Fatalf("Synthesize(%s): %v", voice, err)
		}
	}
	calls := fake.calls()
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[0].Persona != "whisper" || math.Abs(float64(calls[0].Breath)-0.6) > 1e-6 || math.Abs(float64(calls[0].FormantScale)-0.85) > 1e-6 {
		t.Fatalf("%s timbre = %+v", first, calls[0])
	}
	if calls[1].Persona != "warm" || math.Abs(float64(calls[1].Breath)-0.2) > 1e-6 || math.Abs(float64(calls[1].FormantScale)-1.1) > 1e-6 {
		t.Fatalf("%s timbre = %+v, want global warm/0.2/1.1", second, calls[1])
	}
}
