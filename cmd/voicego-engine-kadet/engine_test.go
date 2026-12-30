package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"strings"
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
	err    error
}

type sinkChunk struct {
	data     []byte
	rate     uint32
	channels uint32
	format   enginev1.PCMFormat
}

func (s *testSink) WritePCM(data []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	if s.err != nil {
		return s.err
	}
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
	return "fake-kadet 0.1.0"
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
	cfg := defaultConfig()
	cfg.VoicesDir = "/test/voices"
	return cfg
}

func newTestEngine(t *testing.T, cfg config, fake *fakeBackend) *kadetEngine {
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
	if info.GetName() != "kadet" || info.GetPluginVersion() != pluginVersion {
		t.Fatalf("identity = %q/%q", info.GetName(), info.GetPluginVersion())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("default format = %v", info.GetDefaultFormat())
	}
	if info.GetDefaultVoice() != "egor" || info.GetDefaultLanguage() != "ru" {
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
	if err != nil || len(langs) != 2 || langs[0].GetCode() != "ru" || langs[1].GetCode() != "uk" {
		t.Fatalf("Languages = %+v, %v", langs, err)
	}
	voices, err := eng.Voices(context.Background(), "")
	if err != nil || len(voices) != 1 {
		t.Fatalf("Voices(all) = %d, %v", len(voices), err)
	}
	if v := voices[0]; v.GetName() != "egor" || v.GetLanguage() != "ru" || v.GetSampleRate() != 22050 || v.GetGender() != "male" {
		t.Fatalf("voice = %+v", v)
	}
	voicesRu, _ := eng.Voices(context.Background(), "ru")
	voicesUk, _ := eng.Voices(context.Background(), "uk")
	voicesEn, _ := eng.Voices(context.Background(), "en")
	if len(voicesRu) != 1 || len(voicesUk) != 1 || voicesUk[0].GetLanguage() != "uk" || len(voicesEn) != 0 {
		t.Fatalf("Voices filters = ru %d uk %d en %d", len(voicesRu), len(voicesUk), len(voicesEn))
	}
	ok, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{})
	if err != nil || !ok.GetValid() {
		t.Fatalf("Validate() = %+v, %v", ok, err)
	}
	ok, err = eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "egor", Language: "uk"})
	if err != nil || !ok.GetValid() {
		t.Fatalf("Validate(egor/uk) = %+v, %v", ok, err)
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

func TestEnginePassesMappedControls(t *testing.T) {
	fake := newFakeBackend()
	cfg := testConfig()
	cfg.Speed = 60
	cfg.Pitch = 40
	cfg.Volume = 80
	cfg.Lang = "ru"
	cfg.Variant = "pseudo"
	cfg.DictPath = "/dicts"
	cfg.DictOn = false
	cfg.Abbreviations = false
	cfg.SinglePreposition = false
	cfg.PunctuationLevel = 2
	cfg.NumberSize = 7
	cfg.WordPauseMs = 12
	cfg.CommaPauseMs = 55
	cfg.DotPauseMs = 120
	cfg.ChunkSamples = 256
	eng := newTestEngine(t, cfg, fake)
	sink := &testSink{}
	err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Voice: "egor", Text: "  Привет!  ", Rate: 0, Pitch: 0, Volume: 0,
		UtteranceId: "u1",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	calls := fake.calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	req := calls[0]
	if req.VoiceID != "egor" || req.VoicePath != "/voices/egor" || req.VoiceRate != 22050 {
		t.Fatalf("voice fields = %+v", req)
	}
	if req.Text != "Привет!" {
		t.Fatalf("text = %q", req.Text)
	}
	if req.Speed != 60 || req.Pitch != 40 || req.Volume != 80 {
		t.Fatalf("grid = %d/%d/%d, want 60/40/80", req.Speed, req.Pitch, req.Volume)
	}
	if req.Lang != "ru" || req.Variant != "pseudo" || req.DictPath != "/dicts" ||
		req.DictOn || req.Abbreviations || req.SinglePreposition ||
		req.PunctuationLevel != 2 || req.NumberSize != 7 ||
		req.WordPauseMs != 12 || req.CommaPauseMs != 55 || req.DotPauseMs != 120 ||
		req.ChunkSamples != 256 {
		t.Fatalf("options = %+v", req)
	}
	chunks := sink.snapshot()
	if len(chunks) != 1 || chunks[0].rate != 22050 || chunks[0].channels != 1 ||
		chunks[0].format != pcmFormat {
		t.Fatalf("chunks = %+v", chunks)
	}

	// Explicit uk language overrides the configured ru default.
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "Привіт", Language: "uk", Rate: 100, Pitch: 100, Volume: -100,
	}, &testSink{}); err != nil {
		t.Fatalf("Synthesize(uk): %v", err)
	}
	calls = fake.calls()
	req = calls[len(calls)-1]
	if req.Lang != "uk" {
		t.Fatalf("uk request lang = %q", req.Lang)
	}
	if req.Speed != 100 || req.Pitch != 88 || req.Volume != 0 {
		t.Fatalf("wire-mapped grid = %d/%d/%d, want 100/88/0", req.Speed, req.Pitch, req.Volume)
	}
}

func TestEngineTextHandlingAndErrors(t *testing.T) {
	fake := newFakeBackend()
	eng := newTestEngine(t, testConfig(), fake)
	// Blank/whitespace/NUL-only input produces no backend call.
	for _, text := range []string{"", "   ", "\x00\x00"} {
		if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: text}, &testSink{}); err != nil {
			t.Fatalf("Synthesize(%q): %v", text, err)
		}
	}
	if len(fake.calls()) != 0 {
		t.Fatalf("blank text called backend %d times", len(fake.calls()))
	}
	// SSML is stripped when a caller sets Ssml=true; NUL maps to a space.
	sink := &testSink{}
	err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "<speak>Привет мир</speak>", Ssml: true,
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize(SSML): %v", err)
	}
	err = eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "При\x00вет",
	}, &testSink{})
	if err != nil {
		t.Fatalf("Synthesize(NUL): %v", err)
	}
	calls := fake.calls()
	if len(calls) != 2 || calls[0].Text != "Привет мир" || calls[1].Text != "При вет" {
		t.Fatalf("SSML/NUL text = %+v", calls)
	}
	// Unknown voice/language.
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Voice: "x", Text: "да"}, &testSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown voice = %v", err)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Language: "en", Text: "yes"}, &testSink{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown language = %v", err)
	}
	// Sink error wraps as Internal.
	fake.synthFn = func(_ context.Context, req synthRequest, sink enginesdk.Sink) error {
		return sink.WritePCM([]byte{1, 2}, req.VoiceRate, 1, pcmFormat)
	}
	badSink := &testSink{err: errors.New("sink boom")}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, badSink); status.Code(err) != codes.Internal {
		t.Fatalf("sink error = %v, want Internal", err)
	}
}

func TestEngineCancelAndDuplicateID(t *testing.T) {
	fake := newFakeBackend()
	started := make(chan struct{})
	release := make(chan struct{})
	fake.synthFn = func(ctx context.Context, _ synthRequest, _ enginesdk.Sink) error {
		close(started)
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
			Text: "да", UtteranceId: "active-1",
		}, &testSink{})
	}()
	<-started
	// Duplicate active ID is rejected.
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "да", UtteranceId: "active-1",
	}, &testSink{}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate ID = %v, want AlreadyExists", err)
	}
	accepted, err := eng.Cancel(context.Background(), "active-1")
	if err != nil || !accepted {
		t.Fatalf("Cancel = %v, %v", accepted, err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Synthesize = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop Synthesize")
	}
	if accepted, err := eng.Cancel(context.Background(), "unknown"); err != nil || accepted {
		t.Fatalf("Cancel(unknown) = %v, %v", accepted, err)
	}
}

func TestEngineConcurrentAndShutdown(t *testing.T) {
	fake := newFakeBackend()
	eng := newTestEngine(t, testConfig(), fake)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, &testSink{}); err != nil {
				t.Errorf("concurrent Synthesize: %v", err)
			}
		}()
	}
	wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := eng.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := eng.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if fake.shutdownCount() != 1 {
		t.Fatalf("shutdown calls = %d, want 1", fake.shutdownCount())
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, &testSink{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Synthesize after Shutdown = %v, want FailedPrecondition", err)
	}
}

func TestStubBackendContract(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("KADET_VOICES_DIR", "")
	t.Setenv("KADET_VOICE_DIR", "")
	t.Setenv("VOICEGO_VOICES_DIR", "")
	t.Setenv("KADET_DICT_DIR", "")
	cfg, err := resolveConfig(defaultConfig())
	if err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	eng, err := newEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(info.GetLibraryVersion()), "stub") {
		t.Skip("native backend build: stub waveform test skipped")
	}
	sink := &testSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Привет, это проверка."}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	chunks := sink.snapshot()
	if len(chunks) == 0 {
		t.Fatal("no PCM chunks")
	}
	var total int
	for _, c := range chunks {
		if c.rate != 22050 || c.channels != 1 || c.format != pcmFormat || len(c.data)%2 != 0 {
			t.Fatalf("chunk = %+v", c)
		}
		total += len(c.data) / 2
	}
	if total == 0 {
		t.Fatal("empty PCM")
	}
}
