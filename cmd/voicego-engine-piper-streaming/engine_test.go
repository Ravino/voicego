package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
	"voicego/pkg/sdk/engine/enginetest"
)

type fakeBackend struct {
	mu         sync.Mutex
	versionStr string
	openErr    error
	openGate   chan struct{} // when non-nil, the next open waits for close
	openCalls  int
	specs      []openSpec
	rate       uint32
	chunk      int
	total      int

	lastText  string
	lastSpeed float32

	genCalls atomic.Uint64
	closed   atomic.Uint64
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		versionStr: "fake-piper-streaming 1.0.0",
		rate:       22050,
		chunk:      512,
		total:      1024,
	}
}

func (b *fakeBackend) version() string { return b.versionStr }

func (b *fakeBackend) open(spec openSpec) (handle, error) {
	b.mu.Lock()
	b.openCalls++
	b.specs = append(b.specs, spec)
	gate := b.openGate
	b.openGate = nil
	err := b.openErr
	b.openErr = nil
	b.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrModelLoad, err)
	}
	b.mu.Lock()
	rate := b.rate
	if spec.Sidecar != nil && spec.Sidecar.Audio.SampleRate > 0 {
		rate = uint32(spec.Sidecar.Audio.SampleRate)
	}
	h := &fakeHandle{b: b, voice: spec.VoiceName, rate: rate}
	b.mu.Unlock()
	return h, nil
}

func (b *fakeBackend) snapshot() (specs []openSpec, text string, speed float32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	specs = append([]openSpec(nil), b.specs...)
	return specs, b.lastText, b.lastSpeed
}

func (b *fakeBackend) set(fn func(*fakeBackend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn(b)
}

type fakeHandle struct {
	b     *fakeBackend
	voice string
	rate  uint32
}

func (h *fakeHandle) sampleRate() uint32 { return h.rate }
func (h *fakeHandle) voiceName() string  { return h.voice }

func (h *fakeHandle) generate(ctx context.Context, text string, speed float32, emit func([]float32) bool) error {
	h.b.genCalls.Add(1)
	h.b.mu.Lock()
	h.b.lastText = text
	h.b.lastSpeed = speed
	chunk := h.b.chunk
	total := h.b.total
	h.b.mu.Unlock()
	if chunk <= 0 {
		chunk = 64
	}
	if total < 0 {
		total = 0
	}
	for pos := 0; pos < total; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := chunk
		if pos+n > total {
			n = total - pos
		}
		buf := make([]float32, n)
		for i := range buf {
			buf[i] = 0.25
		}
		if !emit(buf) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
		pos += n
	}
	return nil
}

func (h *fakeHandle) close() {
	if h.b != nil {
		h.b.closed.Add(1)
	}
}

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

func withFakeBackend(t *testing.T, fb *fakeBackend) {
	t.Helper()
	old := defaultBackendCtor
	defaultBackendCtor = func(_ *slog.Logger) backend { return fb }
	t.Cleanup(func() { defaultBackendCtor = old })
}

func newTestEngine(t *testing.T, modelsPath string, cfgMod func(*parsedConfig)) (*piperEngine, *fakeBackend, *recordingSink) {
	t.Helper()
	fb := newFakeBackend()
	withFakeBackend(t, fb)
	cfg, err := Config{ModelsPath: modelsPath, DefaultLanguage: "en-US"}.normalize()
	if err != nil {
		t.Fatal(err)
	}
	// Most unit tests exercise on-demand lazy open; pin lazy independently of
	// the production eager default (dedicated tests cover both load modes).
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
	return e, fb, newRecordingSink()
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

func TestEngineInitErrors(t *testing.T) {
	fb := newFakeBackend()
	withFakeBackend(t, fb)
	// Missing models path.
	cfg, _ := Config{ModelsPath: filepath.Join(t.TempDir(), "missing")}.normalize()
	e := newEngine(cfg, quietLogger())
	if err := e.init(); !errors.Is(err, ErrPluginInit) {
		t.Fatalf("missing dir err = %v, want ErrPluginInit", err)
	}
	// Empty directory.
	cfg, _ = Config{ModelsPath: t.TempDir()}.normalize()
	e = newEngine(cfg, quietLogger())
	if err := e.init(); !errors.Is(err, ErrPluginInit) {
		t.Fatalf("empty dir err = %v, want ErrPluginInit", err)
	}
	// Unknown default voice.
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	cfg, _ = Config{ModelsPath: dir, DefaultVoice: "nope"}.normalize()
	e = newEngine(cfg, quietLogger())
	if err := e.init(); !errors.Is(err, ErrPluginInit) {
		t.Fatalf("unknown default voice err = %v, want ErrPluginInit", err)
	}
}

func TestEngineInfoAndValidate(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	writeVoice(t, dir, "ru_RU-irina")
	e, _, _ := newTestEngine(t, dir, func(c *parsedConfig) {
		c.defaultVoice = "en_US-test"
		c.defaultLanguage = "en-US"
	})
	info, err := e.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.GetName() != "piper-streaming" || info.GetPluginVersion() != "1.0.1" {
		t.Errorf("identity = %q / %q", info.GetName(), info.GetPluginVersion())
	}
	if info.GetLibraryVersion() != "fake-piper-streaming 1.0.0" {
		t.Errorf("library version = %q", info.GetLibraryVersion())
	}
	caps := info.GetCaps()
	if !caps.GetSupportsCancel() || caps.GetSupportsIndexMarks() || caps.GetSupportsSsml() {
		t.Errorf("caps = %+v", caps)
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("default format = %v", info.GetDefaultFormat())
	}
	if info.GetDefaultVoice() != "en_US-test" || info.GetDefaultLanguage() != "en-US" {
		t.Errorf("defaults = %q / %q", info.GetDefaultVoice(), info.GetDefaultLanguage())
	}

	langs, err := e.Languages(context.Background())
	if err != nil || len(langs) != 2 {
		t.Fatalf("Languages = %v, %v", langs, err)
	}
	voices, err := e.Voices(context.Background(), "ru-RU")
	if err != nil || len(voices) != 1 || voices[0].GetName() != "ru_RU-irina" {
		t.Fatalf("Voices(ru-RU) = %v, %v", voices, err)
	}
	all, _ := e.Voices(context.Background(), "")
	if len(all) != 2 {
		t.Fatalf("Voices all = %d", len(all))
	}

	validateCases := []struct {
		name  string
		voice string
		lang  string
		valid bool
	}{
		{"overall", "", "", true},
		{"voice match", "en_US-test", "en-US", true},
		{"voice only", "ru_RU-irina", "", true},
		{"lang only", "", "ru-RU", true},
		{"unknown voice", "nope", "", false},
		{"unknown lang", "", "de-DE", false},
		// Voice and language are checked independently against the catalogue
		// (same as the piper plugin); a known pair is accepted.
		{"both known", "en_US-test", "ru-RU", true},
	}
	for _, c := range validateCases {
		res, err := e.Validate(context.Background(), &enginev1.ValidateRequest{Voice: c.voice, Language: c.lang})
		if err != nil {
			t.Fatalf("%s: err %v", c.name, err)
		}
		if res.GetValid() != c.valid {
			t.Errorf("%s: valid = %v, want %v (detail=%q missing=%v)", c.name, res.GetValid(), c.valid, res.GetDetail(), res.GetMissing())
		}
		if !c.valid && (res.GetDetail() == "" || len(res.GetMissing()) == 0) {
			t.Errorf("%s: missing detail/missing", c.name)
		}
	}
}

func TestEngineSynthesizeBasics(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e, fb, sink := newTestEngine(t, dir, nil)

	req := &enginev1.SynthRequest{
		Text:        "<speak>hello <emphasis>world</emphasis>..</speak>",
		Voice:       "en_US-test",
		Language:    "en-US",
		Rate:        50,
		Volume:      0,
		Pitch:       20,
		Ssml:        true,
		UtteranceId: "utt-1",
		Kind:        enginev1.UtteranceKind_UTTERANCE_KIND_TEXT,
	}
	if err := e.Synthesize(context.Background(), req, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	specs, text, speed := fb.snapshot()
	if len(specs) != 1 {
		t.Fatalf("open calls = %d, want 1", len(specs))
	}
	if specs[0].VoiceName != "en_US-test" || specs[0].Sidecar == nil || specs[0].Split == nil {
		t.Errorf("open spec = %+v", specs[0])
	}
	if specs[0].NumThreads != defaultNumThreads {
		t.Errorf("NumThreads = %d", specs[0].NumThreads)
	}
	if text == "" || containsAny(text, "<>") {
		t.Errorf("SSML not stripped: %q", text)
	}
	if text != "hello world. " {
		t.Errorf("repeated sentence punctuation collapse + separator = %q, want %q", text, "hello world. ")
	}
	if math.Abs(float64(speed-1.5)) > 1e-6 {
		t.Errorf("speed = %v, want 1.5", speed)
	}
	writes := sink.snapshot()
	if len(writes) == 0 {
		t.Fatal("no PCM written")
	}
	total := 0
	for _, w := range writes {
		if w.rate != 22050 || w.ch != 1 || w.fmt != enginev1.PCMFormat_PCM_S16LE {
			t.Errorf("write format = %+v", w)
		}
		if len(w.data)%2 != 0 {
			t.Errorf("odd PCM length %d", len(w.data))
		}
		total += len(w.data)
	}
	// fake emits 1024 samples = 2048 bytes total.
	if total != 2048 {
		t.Errorf("total PCM bytes = %d, want 2048", total)
	}
	// Chunk slicing: emitSliceSamples(22050) = 441 samples = 882 bytes; 1024
	// samples split as 512 -> 441 + 71, then 512 -> 441 + 71 (4 writes).
	if len(writes) != 4 {
		t.Errorf("writes = %d, want 4", len(writes))
	}
	// Pitch warning is single-shot and non-fatal; Synthesize succeeded.
	if len(sink.marks) != 0 {
		t.Errorf("unexpected marks: %v", sink.marks)
	}
}

func containsAny(s, chars string) bool {
	for _, r := range s {
		for _, c := range chars {
			if r == c {
				return true
			}
		}
	}
	return false
}

func hasSuffix(s, suf string) bool {
	return len(s) >= len(suf) && s[len(s)-len(suf):] == suf
}

func TestEngineVoiceSelectionAndColdLoad(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-amy")
	writeVoice(t, dir, "ru_RU-irina")
	e, fb, _ := newTestEngine(t, dir, func(c *parsedConfig) {
		c.defaultVoice = "ru_RU-irina"
	})
	run := func(req *enginev1.SynthRequest) {
		t.Helper()
		s := newRecordingSink()
		if err := e.Synthesize(context.Background(), req, s); err != nil {
			t.Fatalf("Synthesize(%+v): %v", req, err)
		}
	}
	// Language selects first voice in catalogue order for that language.
	run(&enginev1.SynthRequest{Text: "hi", Language: "en-US", UtteranceId: "1"})
	// Neither voice nor language falls back to default_voice.
	run(&enginev1.SynthRequest{Text: "hi", UtteranceId: "2"})
	// Explicit voice wins.
	run(&enginev1.SynthRequest{Text: "hi", Voice: "en_US-amy", UtteranceId: "3"})

	fb.mu.Lock()
	defer fb.mu.Unlock()
	names := make([]string, len(fb.specs))
	for i, s := range fb.specs {
		names[i] = s.VoiceName
	}
	// The third request reuses the resident en_US-amy handle (LRU hit).
	want := []string{"en_US-amy", "ru_RU-irina"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("opened voices = %v, want %v", names, want)
	}
}

func TestEngineCancellationWarmAndColdGrace(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")

	// Warm path: cancel from inside the sink; generation must stop promptly.
	e, fb, _ := newTestEngine(t, dir, nil)
	// First warm the voice so the cancellation below takes the warm path.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "warm", Voice: "en_US-test", UtteranceId: "warm-1"}, newRecordingSink()); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	fb.set(func(b *fakeBackend) { b.chunk = 64; b.total = 1 << 20 })
	ctx, cancel := context.WithCancel(context.Background())
	sink := newRecordingSink()
	sink.onWrite = func(n int) {
		if n == 0 {
			cancel()
		}
	}
	err := e.Synthesize(ctx, &enginev1.SynthRequest{Text: "long text", Voice: "en_US-test", UtteranceId: "cancel-1"}, sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("warm cancel err = %v, want context.Canceled", err)
	}
	if n := len(sink.snapshot()); n > 1 {
		t.Errorf("warm cancel wrote %d chunks after cancel; want <=1", n)
	}

	// Cold path: pre-cancelled context still reaches the serializer and the
	// grace window lets the cold-load utterance complete (piper semantics).
	e2, fb2, _ := newTestEngine(t, dir, nil)
	gate := make(chan struct{})
	fb2.set(func(b *fakeBackend) { b.chunk = 512; b.total = 1024; b.openGate = gate })
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	sink2 := newRecordingSink()
	err = e2.Synthesize(ctx2, &enginev1.SynthRequest{Text: "cold", Voice: "en_US-test", UtteranceId: "cold-1"}, sink2)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cold pre-cancel err = %v, want context.Canceled", err)
	}
	// Release the model load so the serializer can run the grace-window synth.
	close(gate)
	// Wait for the serializer to finish the cold-load utterance.
	deadline := time.Now().Add(2 * time.Second)
	for sink2.totalBytes() < 2048 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := sink2.totalBytes(); got != 2048 {
		t.Fatalf("cold-load grace wrote %d bytes, want 2048", got)
	}

	// Cancel API: matches only the active in-flight utterance.
	e3, fb3, _ := newTestEngine(t, dir, nil)
	fb3.set(func(b *fakeBackend) { b.chunk = 512; b.total = 4096 })
	gate3 := make(chan struct{})
	fb3.set(func(b *fakeBackend) { b.openGate = gate3 })
	sink3 := newRecordingSink()
	done := make(chan error, 1)
	go func() {
		done <- e3.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "blocked", Voice: "en_US-test", UtteranceId: "active-1"}, sink3)
	}()
	// Wait until the command is being served (serializer blocked in open).
	deadline = time.Now().Add(2 * time.Second)
	for {
		e3.cancelMu.Lock()
		active := e3.activeCmd != nil
		e3.cancelMu.Unlock()
		if active || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if ok, err := e3.Cancel(context.Background(), "other"); err != nil || ok {
		t.Errorf("Cancel(other) = %v, %v", ok, err)
	}
	if ok, err := e3.Cancel(context.Background(), "active-1"); err != nil || !ok {
		t.Errorf("Cancel(active-1) = %v, %v", ok, err)
	}
	// Second cancel for same (already consumed) active window is false.
	if ok, _ := e3.Cancel(context.Background(), "active-1"); ok {
		t.Error("second Cancel(active-1) = true, want false")
	}
	close(gate3)
	if err := <-done; err != nil {
		t.Fatalf("blocked Synthesize: %v", err)
	}
}

func TestEngineColdLoadSuperseded(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e, fb, _ := newTestEngine(t, dir, nil)
	gate := make(chan struct{})
	fb.set(func(b *fakeBackend) { b.openGate = gate; b.chunk = 128; b.total = 1024 })

	ctx1, cancel1 := context.WithCancel(context.Background())
	sink1 := newRecordingSink()
	done1 := make(chan error, 1)
	go func() {
		done1 <- e.Synthesize(ctx1, &enginev1.SynthRequest{Text: "old", Voice: "en_US-test", UtteranceId: "old"}, sink1)
	}()
	// Wait for first command in serveCmd.
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.cancelMu.Lock()
		active := e.activeCmd != nil
		e.cancelMu.Unlock()
		if active || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// Second request arrives while the first is still loading its model.
	sink2 := newRecordingSink()
	done2 := make(chan error, 1)
	go func() {
		done2 <- e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "new", Voice: "en_US-test", UtteranceId: "new"}, sink2)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for e.latestEpoch.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel1()
	if err := <-done1; !errors.Is(err, context.Canceled) {
		t.Fatalf("old err = %v, want context.Canceled", err)
	}
	close(gate)
	if err := <-done2; err != nil {
		t.Fatalf("new err = %v", err)
	}
	if got := sink1.totalBytes(); got != 0 {
		t.Errorf("superseded cold-load wrote %d bytes, want 0", got)
	}
	if got := sink2.totalBytes(); got != 2048 {
		t.Errorf("new utterance wrote %d bytes, want 2048", got)
	}
}

func TestEngineSinkErrorStopsAndBatchError(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e, fb, _ := newTestEngine(t, dir, nil)
	fb.set(func(b *fakeBackend) { b.chunk = 64; b.total = 1 << 20 })
	sink := newRecordingSink()
	boom := errors.New("sink exploded")
	sink.err = boom
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", Voice: "en_US-test"}, sink); !errors.Is(err, boom) {
		t.Fatalf("sink err = %v, want %v", err, boom)
	}
	// A failed flow is not cancelled; the next Synthesize must still work.
	fb.set(func(b *fakeBackend) { b.total = 128 })
	sink2 := newRecordingSink()
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "y", Voice: "en_US-test"}, sink2); err != nil {
		t.Fatalf("after sink error: %v", err)
	}
	if sink2.totalBytes() != 256 {
		t.Errorf("bytes = %d, want 256", sink2.totalBytes())
	}
}

func TestEngineUnknownVoiceAndClosed(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e, _, _ := newTestEngine(t, dir, nil)
	sink := newRecordingSink()
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", Voice: "no-such"}, sink)
	if !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("unknown voice err = %v, want ErrModelNotFound", err)
	}
	if err := e.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x"}, sink); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed err = %v, want ErrClosed", err)
	}
	if err := e.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

func TestEngineOpenErrorAndRecovery(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e, fb, _ := newTestEngine(t, dir, nil)
	fb.set(func(b *fakeBackend) { b.openErr = errors.New("open failed") })
	sink := newRecordingSink()
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", Voice: "en_US-test"}, sink)
	if !errors.Is(err, ErrModelLoad) {
		t.Fatalf("open error = %v, want ErrModelLoad", err)
	}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", Voice: "en_US-test"}, sink); err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
}

func TestEnginePreloadModes(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-amy")
	writeVoice(t, dir, "ru_RU-irina")

	initEngine := func(c Config) (*piperEngine, *fakeBackend) {
		t.Helper()
		fb := newFakeBackend()
		withFakeBackend(t, fb)
		cfg, err := c.normalize()
		if err != nil {
			t.Fatal(err)
		}
		e := newEngine(cfg, quietLogger())
		if err := e.init(); err != nil {
			t.Fatalf("init: %v", err)
		}
		t.Cleanup(func() { _ = e.Shutdown(context.Background()) })
		return e, fb
	}

	// Omitted load defaults to eager and preloads the configured default voice.
	_, fbDefault := initEngine(Config{ModelsPath: dir, DefaultLanguage: "en-US", DefaultVoice: "ru_RU-irina"})
	fbDefault.mu.Lock()
	if fbDefault.openCalls != 1 || fbDefault.specs[0].VoiceName != "ru_RU-irina" {
		t.Errorf("default eager preload: calls=%d specs=%+v", fbDefault.openCalls, fbDefault.specs)
	}
	fbDefault.mu.Unlock()

	// Omitted load with no default_voice preloads the first catalogue voice.
	_, fbFirst := initEngine(Config{ModelsPath: dir, DefaultLanguage: "en-US"})
	fbFirst.mu.Lock()
	if fbFirst.openCalls != 1 || fbFirst.specs[0].VoiceName != "en_US-amy" {
		t.Errorf("default eager first-voice preload: calls=%d specs=%+v", fbFirst.openCalls, fbFirst.specs)
	}
	fbFirst.mu.Unlock()

	// Explicit lazy opens nothing at init (back-compat).
	_, fbLazy := initEngine(Config{ModelsPath: dir, DefaultLanguage: "en-US", Load: "lazy"})
	if fbLazy.openCalls != 0 {
		t.Errorf("lazy open calls = %d, want 0", fbLazy.openCalls)
	}

	// Eager without list preloads default voice.
	_, fb2 := initEngine(Config{
		ModelsPath: dir, DefaultLanguage: "en-US", DefaultVoice: "ru_RU-irina", Load: "eager",
	})
	fb2.mu.Lock()
	if fb2.openCalls != 1 || fb2.specs[0].VoiceName != "ru_RU-irina" {
		t.Errorf("eager preload: calls=%d specs=%+v", fb2.openCalls, fb2.specs)
	}
	fb2.mu.Unlock()

	// Explicit list preloads each known voice; unknown names are skipped.
	_, fb3 := initEngine(Config{
		ModelsPath: dir, DefaultLanguage: "en-US", Load: "lazy",
		PreloadVoices: []string{"en_US-amy", "nope", "ru_RU-irina"},
	})
	fb3.mu.Lock()
	if fb3.openCalls != 2 {
		t.Errorf("explicit preload calls = %d, want 2", fb3.openCalls)
	}
	fb3.mu.Unlock()
}

func TestLazyVoiceCacheLRU(t *testing.T) {
	c := newLazyVoiceCache(2)
	opens := map[string]int{}
	h := map[string]*fakeHandle{}
	mk := func(name string) func() (handle, error) {
		return func() (handle, error) {
			opens[name]++
			fh := &fakeHandle{b: newFakeBackend(), voice: name}
			h[name] = fh
			return fh, nil
		}
	}
	if _, err := c.getOrOpenLocked("a", mk("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.getOrOpenLocked("b", mk("b")); err != nil {
		t.Fatal(err)
	}
	// Touch "a" so "b" becomes LRU.
	if _, err := c.getOrOpenLocked("a", mk("a")); err != nil {
		t.Fatal(err)
	}
	if opens["a"] != 1 {
		t.Errorf("resident a reopened: %v", opens)
	}
	if _, err := c.getOrOpenLocked("c", mk("c")); err != nil {
		t.Fatal(err)
	}
	if c.isResidentLocked("b") || !c.isResidentLocked("a") || !c.isResidentLocked("c") {
		t.Errorf("resident after evict: a=%v b=%v c=%v", c.isResidentLocked("a"), c.isResidentLocked("b"), c.isResidentLocked("c"))
	}
	if opens["b"] != 1 || h["b"].b.closed.Load() != 1 {
		t.Errorf("b should have closed exactly once: opens=%d closed=%d", opens["b"], h["b"].b.closed.Load())
	}
	if h["a"].b.closed.Load() != 0 || h["c"].b.closed.Load() != 0 {
		t.Errorf("resident handles closed early")
	}
	c.closeAllLocked()
	if c.order.Len() != 0 || len(c.entries) != 0 {
		t.Errorf("closeAll left entries")
	}
	if h["a"].b.closed.Load() != 1 || h["c"].b.closed.Load() != 1 {
		t.Errorf("closeAll closed a=%d c=%d", h["a"].b.closed.Load(), h["c"].b.closed.Load())
	}
}

func TestFloat32ToS16LE(t *testing.T) {
	in := []float32{-2, -1, -0.5, 0, 0.5, 1, 2, float32(math.NaN())}
	got := float32ToS16LE(in)
	if len(got) != len(in)*2 {
		t.Fatalf("len = %d", len(got))
	}
	want := []int16{-32767, -32767, -16383, 0, 16383, 32767, 32767, -32768}
	// NaN: s > 1 and s < -1 are both false; int16(NaN*32767) is
	// implementation-defined on amd64 (0x8000), so only check finite samples.
	for i := 0; i < len(in)-1; i++ {
		if v := int16(binary.LittleEndian.Uint16(got[2*i:])); v != want[i] {
			t.Errorf("sample %d (%v) = %d, want %d", i, in[i], v, want[i])
		}
	}
	// Gain doubles and clamps.
	g := float32ToS16LEGain([]float32{0.25, -0.25, 0.75, -1}, 2)
	vals := []int16{16383, -16383, 32767, -32767}
	for i, w := range vals {
		if v := int16(binary.LittleEndian.Uint16(g[2*i:])); v != w {
			t.Errorf("gain sample %d = %d, want %d", i, v, w)
		}
	}
	// Gain 0 is silence.
	z := float32ToS16LEGain([]float32{0.5, -0.5}, 0)
	for i := 0; i < len(z); i++ {
		if z[i] != 0 {
			t.Fatalf("gain 0 byte %d = %d", i, z[i])
		}
	}
}

func TestEngineConformance(t *testing.T) {
	dir := t.TempDir()
	writeVoice(t, dir, "en_US-test")
	e, _, _ := newTestEngine(t, dir, func(c *parsedConfig) {
		c.defaultVoice = "en_US-test"
	})
	enginetest.CheckEngine(t, e)
}

func TestEngineConformsToSDKInterface(t *testing.T) {
	var _ enginesdk.Engine = (*piperEngine)(nil)
}
