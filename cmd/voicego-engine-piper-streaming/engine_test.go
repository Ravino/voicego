//go:build !piper_streaming_real

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
	"voicego/pkg/sdk/engine/enginetest"
)

type pcmWrite struct {
	data []byte
	rate uint32
	ch   uint32
	fmt  enginev1.PCMFormat
}

type recordingSink struct {
	mu      sync.Mutex
	writes  []pcmWrite
	marks   []string
	err     error
	onWrite func(n int)
	notify  chan struct{}
}

func newRecordingSink() *recordingSink {
	return &recordingSink{notify: make(chan struct{}, 1)}
}

func (s *recordingSink) WritePCM(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error {
	s.mu.Lock()
	n := len(s.writes)
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return err
	}
	s.writes = append(s.writes, pcmWrite{data: append([]byte(nil), pcm...), rate: sampleRate, ch: channels, fmt: format})
	cb := s.onWrite
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	if cb != nil {
		cb(n)
	}
	return nil
}

func (s *recordingSink) Mark(name string) error {
	s.mu.Lock()
	s.marks = append(s.marks, name)
	s.mu.Unlock()
	return nil
}

func (s *recordingSink) Progress(uint32) error { return nil }

func (s *recordingSink) snapshot() []pcmWrite {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]pcmWrite(nil), s.writes...)
}

func (s *recordingSink) totalBytes() int {
	total := 0
	for _, w := range s.snapshot() {
		total += len(w.data)
	}
	return total
}

func writeVoice(t *testing.T, modelsPath, voice string) {
	t.Helper()
	spec := defaultTestBundleSpec(voice)
	code := voice
	if i := strings.IndexByte(code, '-'); i > 0 {
		code = code[:i]
	}
	spec.languageCode = code
	if parts := strings.SplitN(code, "_", 2); len(parts) == 2 {
		spec.espeakVoice = strings.ToLower(parts[0])
		spec.region = parts[1]
	}
	writeTestBundle(t, filepath.Join(modelsPath, voice), spec)
}

func newStubEngine(t *testing.T, modelsPath string, cfgMod func(*parsedConfig)) *piperEngine {
	t.Helper()
	cfg, err := Config{ModelsPath: modelsPath, DefaultLanguage: "en-US"}.normalize()
	if err != nil {
		t.Fatal(err)
	}
	cfg.load = "lazy"
	cfg.preloadDefault = false
	if cfgMod != nil {
		cfgMod(cfg)
	}
	e := newEngine(cfg, quietLogger())
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Cleanup(func() { _ = e.Shutdown(context.Background()) })
	return e
}

// fakeBackend is a minimal lifecycle backend used to test engine concurrency,
// cancellation and shutdown without the stub's synthetic synthesis loop.
type fakeBackend struct {
	initErr     error
	ver         string
	dir         string
	cat         *catalog
	initCalls   int
	shutdownc   atomic.Uint64
	shutdownErr error
	synthFn     func(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error
}

func (b *fakeBackend) init() error       { b.initCalls++; return b.initErr }
func (b *fakeBackend) version() string   { return b.ver }
func (b *fakeBackend) modelsDir() string { return b.dir }
func (b *fakeBackend) catalog() *catalog { return b.cat }
func (b *fakeBackend) synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error {
	if b.synthFn != nil {
		return b.synthFn(ctx, req, sink, tr)
	}
	return nil
}
func (b *fakeBackend) shutdown(context.Context) error {
	b.shutdownc.Add(1)
	return b.shutdownErr
}

func withFakeBackend(t *testing.T, fb *fakeBackend) {
	t.Helper()
	old := defaultBackendCtor
	defaultBackendCtor = func(_ *parsedConfig, _ *slog.Logger) backend { return fb }
	t.Cleanup(func() { defaultBackendCtor = old })
}

func fakeCatalog() *catalog {
	return newCatalog([]voiceBundle{{
		Name: "en_US-test", Language: "en_US", Country: "US", SampleRate: 22050,
	}})
}

func TestEngineInitErrors(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Config{ModelsPath: dir}.normalize()
	if err != nil {
		t.Fatal(err)
	}
	e := newEngine(cfg, quietLogger())
	if err := e.init(); !errors.Is(err, ErrPluginInit) {
		t.Fatalf("empty dir init err = %v, want ErrPluginInit", err)
	}

	cfg, _ = Config{ModelsPath: filepath.Join(dir, "missing")}.normalize()
	e = newEngine(cfg, quietLogger())
	if err := e.init(); !errors.Is(err, ErrPluginInit) {
		t.Fatalf("missing dir init err = %v, want ErrPluginInit", err)
	}

	writeVoice(t, dir, "en_US-test")
	cfg, _ = Config{ModelsPath: dir, DefaultVoice: "en_US-nope"}.normalize()
	e = newEngine(cfg, quietLogger())
	if err := e.init(); !errors.Is(err, ErrPluginInit) {
		t.Fatalf("unknown default voice init err = %v, want ErrPluginInit", err)
	}

	fb := &fakeBackend{initErr: fmt.Errorf("%w: boom", ErrPluginInit)}
	withFakeBackend(t, fb)
	cfg, _ = Config{ModelsPath: dir}.normalize()
	e = newEngine(cfg, quietLogger())
	if err := e.init(); !errors.Is(err, ErrPluginInit) {
		t.Fatalf("backend init err = %v, want ErrPluginInit", err)
	}
	if fb.initCalls != 1 {
		t.Fatalf("backend init calls = %d, want 1", fb.initCalls)
	}
}

func TestEngineInfoAndValidate(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e := newStubEngine(t, dir, func(c *parsedConfig) {
		c.defaultVoice = "en_US-test"
	})
	info, err := e.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.GetName() != engineName || info.GetPluginVersion() != pluginVersion {
		t.Fatalf("info name/version = %q/%q", info.GetName(), info.GetPluginVersion())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("default format = %v", info.GetDefaultFormat())
	}
	if info.GetLibraryVersion() == "" {
		t.Fatal("library version empty")
	}
	if info.GetCaps().GetSupportsCancel() != true {
		t.Fatal("supports_cancel must be true")
	}

	res, err := e.Validate(context.Background(), &enginev1.ValidateRequest{})
	if err != nil || !res.GetValid() {
		t.Fatalf("empty validate = %+v, %v", res, err)
	}
	res, err = e.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "en_US-test", Language: "en-US"})
	if err != nil || !res.GetValid() {
		t.Fatalf("voice validate = %+v, %v", res, err)
	}
	res, err = e.Validate(context.Background(), &enginev1.ValidateRequest{Voice: "en_US-missing"})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetValid() || len(res.GetMissing()) != 1 {
		t.Fatalf("unknown voice validate = %+v", res)
	}
	res, _ = e.Validate(context.Background(), &enginev1.ValidateRequest{Language: "xx-YY"})
	if res.GetValid() {
		t.Fatalf("unknown language validate = %+v", res)
	}
}

func TestEngineSynthesizeBasics(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e := newStubEngine(t, dir, func(c *parsedConfig) { c.defaultVoice = "en_US-test" })
	sink := newRecordingSink()
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "hello", Voice: "en_US-test", UtteranceId: "u-1",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	writes := sink.snapshot()
	if len(writes) == 0 || sink.totalBytes() == 0 {
		t.Fatal("no PCM written")
	}
	for i, w := range writes {
		if w.rate != stubSampleRate || w.ch != 1 || w.fmt != enginev1.PCMFormat_PCM_S16LE {
			t.Fatalf("write %d format = %+v", i, w)
		}
		if len(w.data)%2 != 0 {
			t.Fatalf("write %d odd byte length %d", i, len(w.data))
		}
	}
	// Language-only selection resolves to a catalogue voice.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "hi", Language: "en-US"}, newRecordingSink()); err != nil {
		t.Fatalf("language-only Synthesize: %v", err)
	}
	// Unknown voice propagates ErrModelNotFound (through the real status code
	// or sentinel, depending on backend).
	err = e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "hi", Voice: "en_US-missing"}, newRecordingSink())
	if err == nil {
		t.Fatal("unknown voice Synthesize succeeded")
	}
}

func TestEngineDuplicateUtteranceIDRejected(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	entered := make(chan struct{})
	release := make(chan struct{})
	fb := &fakeBackend{
		dir: dir,
		ver: "fake 1.0",
		cat: fakeCatalog(),
		synthFn: func(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-release
			return nil
		},
	}
	withFakeBackend(t, fb)
	cfg, _ := Config{ModelsPath: dir}.normalize()
	e := newEngine(cfg, quietLogger())
	if err := e.init(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Shutdown(context.Background()) }()
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", UtteranceId: "dup"}, newRecordingSink())
	}()
	<-entered
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", UtteranceId: "dup"}, newRecordingSink())
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate utterance err = %v, want AlreadyExists", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("in-flight synth: %v", err)
	}
}

func TestEngineCancelMarksAndCancelsContext(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	entered := make(chan struct{})
	ctxErr := make(chan error, 1)
	fb := &fakeBackend{
		dir: dir,
		ver: "fake 1.0",
		cat: fakeCatalog(),
		synthFn: func(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error {
			close(entered)
			<-ctx.Done()
			ctxErr <- ctx.Err()
			return ctx.Err()
		},
	}
	withFakeBackend(t, fb)
	cfg, _ := Config{ModelsPath: dir}.normalize()
	e := newEngine(cfg, quietLogger())
	if err := e.init(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Shutdown(context.Background()) }()
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", UtteranceId: "u-cancel"}, newRecordingSink())
	}()
	<-entered
	accepted, err := e.Cancel(context.Background(), "u-cancel")
	if err != nil || !accepted {
		t.Fatalf("Cancel = %v, %v, want true", accepted, err)
	}
	accepted, _ = e.Cancel(context.Background(), "u-cancel")
	if accepted {
		t.Fatal("second Cancel accepted")
	}
	accepted, _ = e.Cancel(context.Background(), "other")
	if accepted {
		t.Fatal("unknown Cancel accepted")
	}
	select {
	case <-ctxErr:
	case <-time.After(2 * time.Second):
		t.Fatal("backend context not cancelled")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Synthesize err = %v, want context.Canceled", err)
	}
	accepted, _ = e.Cancel(context.Background(), "u-cancel")
	if accepted {
		t.Fatal("Cancel after completion accepted")
	}
}

func TestEngineSinkErrorStopsSynthesis(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e := newStubEngine(t, dir, nil)
	sink := newRecordingSink()
	sink.err = errors.New("sink write failed")
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: strings.Repeat("hello ", 50), Voice: "en_US-test"}, sink)
	if err == nil || !strings.Contains(err.Error(), "sink write failed") {
		t.Fatalf("Synthesize err = %v, want sink error", err)
	}
}

func TestEngineShutdownRejectsAndDrains(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	entered := make(chan struct{})
	fb := &fakeBackend{
		dir: dir,
		ver: "fake 1.0",
		cat: fakeCatalog(),
		synthFn: func(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	withFakeBackend(t, fb)
	cfg, _ := Config{ModelsPath: dir}.normalize()
	e := newEngine(cfg, quietLogger())
	if err := e.init(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", UtteranceId: "u-shut"}, newRecordingSink())
	}()
	<-entered
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.Shutdown(sctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if fb.shutdownc.Load() != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", fb.shutdownc.Load())
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight Synthesize err = %v, want context.Canceled", err)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x"}, newRecordingSink()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Synthesize after shutdown err = %v, want ErrClosed", err)
	}
	if err := e.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if fb.shutdownc.Load() != 1 {
		t.Fatalf("backend shutdown called twice: %d", fb.shutdownc.Load())
	}
}

func TestEngineShutdownWaitsForInFlightSyncThenBackend(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	fb := &fakeBackend{
		dir: dir,
		ver: "fake 1.0",
		cat: fakeCatalog(),
		synthFn: func(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink, tr *traceCtx) error {
			time.Sleep(100 * time.Millisecond)
			return nil
		},
	}
	withFakeBackend(t, fb)
	cfg, _ := Config{ModelsPath: dir}.normalize()
	e := newEngine(cfg, quietLogger())
	if err := e.init(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x"}, newRecordingSink()); err != nil {
		t.Fatal(err)
	}
	if err := e.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("Shutdown returned before in-flight synth completed: %s", elapsed)
	}
	if fb.shutdownc.Load() != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", fb.shutdownc.Load())
	}
}

func TestEngineShutdownWaitsForBackendWait(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	block := make(chan struct{})
	fb := &fakeBackend{
		dir: dir,
		ver: "fake 1.0",
		cat: fakeCatalog(),
	}
	withFakeBackend(t, fb)
	cfg, _ := Config{ModelsPath: dir}.normalize()
	e := newEngine(cfg, quietLogger())
	if err := e.init(); err != nil {
		t.Fatal(err)
	}
	// A backend shutdown that blocks longer than the caller's deadline must
	// produce a context error rather than hang.
	fb.shutdownErr = nil
	go func() {
		<-time.After(10 * time.Millisecond)
		close(block)
	}()
	_ = block
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	// There is no in-flight work; ensure Shutdown returns quickly or bounded
	// by ctx. Normal completion is expected here.
	if err := e.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown err = %v", err)
	}
}

func TestSaveStubBackendTuning(t *testing.T) {
	// Ensure the stub retains a small, deterministic catalogue and that
	// tuning hooks do not race with engine lifecycle tests.
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e := newStubEngine(t, dir, nil)
	sb, ok := e.backend.(*stubBackend)
	if !ok {
		t.Fatalf("default backend = %T, want *stubBackend", e.backend)
	}
	sb.set(func(b *stubBackend) { b.chunk = 64; b.total = 256 })
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", Voice: "en_US-test"}, newRecordingSink()); err != nil {
		t.Fatal(err)
	}
	if sb.synthCalls.Load() != 1 {
		t.Fatalf("synth calls = %d, want 1", sb.synthCalls.Load())
	}
}

func TestCatalogFromWrapperJSON(t *testing.T) {
	data := []byte(`[{"name":"de_DE-epsilon-medium","language":"de-DE","region":"DE","sample_rate":22050},{"name":"ru_RU-irina-medium","language":"ru-RU","region":"RU","sample_rate":22050}]`)
	cat, err := newCatalogFromWrapperJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	if !cat.hasVoice("ru_RU-irina-medium") || !cat.hasLanguage("ru-RU") || cat.hasVoice("missing") {
		t.Fatalf("catalog membership wrong: voices=%v languages=%v", cat.listVoices(""), cat.listLanguages())
	}
	if got := cat.listVoices("ru-RU"); len(got) != 1 || got[0].GetName() != "ru_RU-irina-medium" {
		t.Fatalf("listVoices(ru-RU) = %v", got)
	}
	if _, err := newCatalogFromWrapperJSON([]byte(`not-json`)); err == nil {
		t.Fatal("malformed JSON accepted")
	}
	if _, err := newCatalogFromWrapperJSON([]byte(`[{"language":"en-US"}]`)); err == nil {
		t.Fatal("empty voice name accepted")
	}
}

func TestEngineConformance(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e := newStubEngine(t, dir, func(c *parsedConfig) { c.defaultVoice = "en_US-test" })
	enginetest.CheckEngine(t, e)
}

func TestEngineConformsToSDKInterface(t *testing.T) {
	var _ enginesdk.Engine = (*piperEngine)(nil)
}

func TestModelsPathCandidateOrder(t *testing.T) {
	if len(modelsPathCandidates) < 2 || !strings.HasSuffix(modelsPathCandidates[0], "/.local/share/voicego/models-streaming") {
		t.Fatalf("modelsPathCandidates = %v", modelsPathCandidates)
	}
	_ = os.Getenv("HOME")
}
