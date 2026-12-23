//go:build !rhvoice_real

// Engine unit tests for the STUB backend (default build). They reach into the
// stubBackend to drive deterministic synthesis, marks, and error paths. The real
// librhvoice backend is exercised by backend_real_test.go (rhvoice_real tag).
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// fakeSink is a test enginesdk.Sink that records PCM bytes + marks in order. It
// optionally blocks WritePCM until released, to exercise the backpressure path.
type fakeSink struct {
	mu       sync.Mutex
	pcmBytes int
	pcmCalls int
	marks    []string
	events   []string // "pcm" | "mark:<name>" in call order
	rate     uint32
	channels uint32
	format   enginev1.PCMFormat

	gate       chan struct{} // if non-nil, WritePCM blocks on it (backpressure test)
	firstWrite chan struct{} // if non-nil, closed on entry to the first WritePCM
	firstOnce  sync.Once
	err        error // if non-nil, WritePCM returns it
}

func (s *fakeSink) WritePCM(pcm []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	if s.firstWrite != nil {
		s.firstOnce.Do(func() { close(s.firstWrite) })
	}
	if s.gate != nil {
		<-s.gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.pcmBytes += len(pcm)
	s.pcmCalls++
	s.rate, s.channels, s.format = rate, channels, format
	s.events = append(s.events, "pcm")
	return nil
}

func (s *fakeSink) Mark(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marks = append(s.marks, name)
	s.events = append(s.events, "mark:"+name)
	return nil
}

func (s *fakeSink) Progress(uint32) error { return nil }

func newTestEngine(t *testing.T) *rhvoiceEngine {
	t.Helper()
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	})
	return e
}

func TestInfoAndCaps(t *testing.T) {
	e := newTestEngine(t)
	info, err := e.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.GetName() != engineName {
		t.Errorf("name = %q, want %q", info.GetName(), engineName)
	}
	caps := info.GetCaps()
	if !caps.GetSupportsCancel() || !caps.GetSupportsIndexMarks() || !caps.GetSupportsSsml() {
		t.Errorf("caps missing expected bits: %+v", caps)
	}
	if caps.GetReentrantSynthesis() {
		t.Error("rhvoice must advertise Reentrant=false (per-engine shared state)")
	}
	if caps.GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Errorf("sharing mode = %v, want SHARED", caps.GetSharingMode())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("default format = %v, want S16LE", info.GetDefaultFormat())
	}
	if info.GetDefaultPunctuation() != "" {
		t.Errorf("default_punctuation = %q, want empty for native default", info.GetDefaultPunctuation())
	}
}

// TestGetInfo_PopulatesDefaultsFromConfig verifies the v2.0.3 plumbing
// (Bug #5/#6): the plugin's loaded VOICEGO_PLUGIN_CONFIG defaults flow into
// EngineInfo.DefaultVoice / DefaultLanguage so voicegod's catalog-aware
// fallback at SPEAK time can substitute them when a client requests a voice
// outside the rhvoice catalogue. Lives in the !rhvoice_real engine_test.go
// (not backend_real_test.go) so it runs in normal CI without librhvoice.
func TestGetInfo_PopulatesDefaultsFromConfig(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "rhvoice.toml")
	const cfgTOML = `default_voice = "Irina"
default_language = "ru"
punctuation = "some"
`
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	})

	info, err := e.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if got, want := info.GetDefaultVoice(), "Irina"; got != want {
		t.Errorf("EngineInfo.DefaultVoice = %q, want %q (config flow broken)", got, want)
	}
	if got, want := info.GetDefaultLanguage(), "ru"; got != want {
		t.Errorf("EngineInfo.DefaultLanguage = %q, want %q (config flow broken)", got, want)
	}
	if got, want := info.GetDefaultPunctuation(), "some"; got != want {
		t.Errorf("EngineInfo.DefaultPunctuation = %q, want %q (config flow broken)", got, want)
	}
}

func TestEnumeration(t *testing.T) {
	e := newTestEngine(t)
	langs, err := e.Languages(context.Background())
	if err != nil {
		t.Fatalf("Languages: %v", err)
	}
	if len(langs) == 0 {
		t.Fatal("expected at least one language")
	}
	// Languages must be sorted wire codes.
	for i := 1; i < len(langs); i++ {
		if langs[i-1].GetCode() > langs[i].GetCode() {
			t.Errorf("languages not sorted: %q > %q", langs[i-1].GetCode(), langs[i].GetCode())
		}
	}
	// Voice names are RHVoice PROFILE ids distinct from wire codes; the catalogue
	// must include Russian (ru) voices (the headline RHVoice value).
	all, err := e.Voices(context.Background(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	var foundRU bool
	for _, v := range all {
		if v.GetLanguage() == "ru" {
			foundRU = true
			if v.GetName() == "ru" {
				t.Errorf("voice for lang ru should be a profile name (e.g. Irina), not %q", v.GetName())
			}
			if v.GetSampleRate() != stubSampleRate {
				t.Errorf("voice sample_rate = %d, want %d", v.GetSampleRate(), stubSampleRate)
			}
		}
	}
	if !foundRU {
		t.Error("expected a ru voice (RHVoice's Russian voices)")
	}
	// Filter by language returns only that language.
	ruVoices, err := e.Voices(context.Background(), "ru")
	if err != nil {
		t.Fatalf("Voices(ru): %v", err)
	}
	if len(ruVoices) == 0 {
		t.Fatal("expected ru voices")
	}
	for _, v := range ruVoices {
		if v.GetLanguage() != "ru" {
			t.Errorf("filtered voice has lang %q, want ru", v.GetLanguage())
		}
	}
}

func TestValidate(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()

	// Overall validation: catalogue non-empty → valid.
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{}); !r.GetValid() {
		t.Errorf("overall validate = invalid: %s", r.GetDetail())
	}
	// Known voice + language → valid.
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "Irina", Language: "ru"}); !r.GetValid() {
		t.Errorf("validate Irina/ru = invalid: %s", r.GetDetail())
	}
	// Unknown voice → invalid with actionable missing.
	r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "nonesuch", Language: "ru"})
	if r.GetValid() {
		t.Error("validate unknown voice should be invalid")
	}
	if len(r.GetMissing()) == 0 {
		t.Error("expected a missing entry for unknown voice")
	}
	// Unknown language → invalid.
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Language: "zz"}); r.GetValid() {
		t.Error("validate unknown language should be invalid")
	}
}

func TestSynthesizeChunks(t *testing.T) {
	e := newTestEngine(t)
	sink := &fakeSink{}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        "привет мир",
		Voice:       "Irina",
		UtteranceId: "u1",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sink.pcmBytes == 0 {
		t.Fatal("expected PCM bytes")
	}
	if sink.pcmBytes%2 != 0 {
		t.Errorf("PCM byte count %d not S16-aligned", sink.pcmBytes)
	}
	// VARIANT C: the stub reports 24000 Hz via set_sample_rate, which must be
	// stamped on every chunk (distinct from espeak-ng's 22050).
	if sink.rate != stubSampleRate {
		t.Errorf("chunk rate = %d, want %d (RHVoice native, distinct from espeak-ng 22050)", sink.rate, stubSampleRate)
	}
	if sink.channels != 1 {
		t.Errorf("chunk channels = %d, want 1", sink.channels)
	}
	if sink.format != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("chunk format = %v, want S16LE", sink.format)
	}
}

// TestSynthesizePerChunkRate confirms the engine stamps the rate the backend
// REPORTS (the set_sample_rate path), not a hardcoded constant: a non-default
// reported rate flows through to the chunk.
func TestSynthesizePerChunkRate(t *testing.T) {
	e := newTestEngine(t)
	sb := e.backend.(*stubBackend)
	sb.setReportedRate(16000) // some RHVoice voices ship 16000 model dirs
	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "Irina", UtteranceId: "u-rate",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sink.rate != 16000 {
		t.Errorf("chunk rate = %d, want 16000 (must reflect the reported rate, not a hardcoded constant)", sink.rate)
	}
}

func TestSynthesizeIndexMarks(t *testing.T) {
	e := newTestEngine(t)
	sb := e.backend.(*stubBackend)
	sb.setMarks([]markEvent{{Name: "m1", OffsetBytes: 100}, {Name: "m2", OffsetBytes: 400}})

	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", Voice: "Irina", UtteranceId: "u2"}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(sink.marks) != 2 || sink.marks[0] != "m1" || sink.marks[1] != "m2" {
		t.Errorf("marks = %v, want [m1 m2]", sink.marks)
	}
	// Marks queued up front must precede PCM in causal order.
	if len(sink.events) < 3 || sink.events[0] != "mark:m1" {
		t.Errorf("first event = %v, want mark:m1 first (causal order)", sink.events)
	}
}

func TestSynthesizeDefaultVoiceFromConfig(t *testing.T) {
	cfg, _ := loadConfig("")
	cfg.defaultVoice = "Aleksandr"
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	}()
	sink := &fakeSink{}
	// No voice in request → engine uses config default (must be a known voice).
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "hi", UtteranceId: "u3"}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	sb := e.backend.(*stubBackend)
	if got := sb.lastSynthRequest().Voice; got != "Aleksandr" {
		t.Errorf("backend saw voice %q, want the config default Aleksandr", got)
	}
}

// TestInitRejectsUnknownDefaultVoice asserts a typo'd default_voice fails init
// (→ handshake failure) rather than silently failing the first SPEAK.
func TestInitRejectsUnknownDefaultVoice(t *testing.T) {
	cfg, _ := loadConfig("")
	cfg.defaultVoice = "Nonexistent"
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	err := e.init()
	if err == nil {
		t.Fatal("expected init error for unknown default_voice")
	}
	if !errors.Is(err, ErrRHVoiceInit) {
		t.Errorf("err = %v, want ErrRHVoiceInit", err)
	}
	for _, want := range []string{"available voices:", "Irina", "Aleksandr", "Alan"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to mention %q", err, want)
		}
	}
}

func TestInitUnknownDefaultVoiceSuggestsCaseAndEnglishOnly(t *testing.T) {
	cfg, _ := loadConfig("")
	cfg.defaultVoice = "irina"
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	err := e.init()
	if err == nil {
		t.Fatal("expected init error for wrong-case default_voice")
	}
	if !strings.Contains(err.Error(), `did you mean "Irina"`) {
		t.Errorf("err = %q, want a case-sensitivity hint", err)
	}

	onlyEnglish := newCatalog([]voiceInfo{{Name: "Alan", Language: "en"}}, defaultSampleRate)
	cfg.defaultVoice = "Irina"
	e = newEngine(cfg, slog.New(slog.DiscardHandler))
	e.catalog = onlyEnglish
	err = e.defaultVoiceError("Irina")
	for _, want := range []string{"Alan", "only English voices are installed", `default_language = "en"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to mention %q", err, want)
		}
	}
}

func TestDefaultVoiceErrorUppercaseHint(t *testing.T) {
	onlyEnglish := newCatalog([]voiceInfo{{Name: "Bdl", Language: "en"}}, defaultSampleRate)
	cfg, _ := loadConfig("")
	cfg.defaultVoice = "BDL"
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	e.catalog = onlyEnglish
	err := e.defaultVoiceError("BDL")
	if !strings.Contains(err.Error(), `did you mean "Bdl"`) {
		t.Errorf("err = %q, want case hint for Bdl", err)
	}
}

func TestSynthesizeUnknownVoiceErrors(t *testing.T) {
	e := newTestEngine(t)
	sink := &fakeSink{}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "nonesuch", UtteranceId: "u4",
	}, sink)
	if err == nil {
		t.Fatal("expected error for unknown voice")
	}
	if !errors.Is(err, ErrVoiceNotFound) {
		t.Errorf("error = %v, want ErrVoiceNotFound", err)
	}
}

// TestSynthesizeParamsReachBackend asserts the wire→native mapping is applied
// and the native params actually reach backend.synth.
func TestSynthesizeParamsReachBackend(t *testing.T) {
	e := newTestEngine(t)
	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "Irina", Rate: 100, Pitch: -100, Volume: 0, UtteranceId: "u-params",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	sb := e.backend.(*stubBackend)
	req := sb.lastSynthRequest()
	if req.Rate != rhRateMax {
		t.Errorf("native rate = %v, want %v (wire +100)", req.Rate, rhRateMax)
	}
	if req.Pitch != rhPitchMin {
		t.Errorf("native pitch = %v, want %v (wire -100)", req.Pitch, rhPitchMin)
	}
	if req.Volume != rhVolumeDef {
		t.Errorf("native volume = %v, want %v (wire 0)", req.Volume, rhVolumeDef)
	}
}

func TestSynthesizeCtxCancel(t *testing.T) {
	e := newTestEngine(t)
	// Make the producer emit a lot over a long span so cancel is observable.
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 1 << 20
	sb.chunks = 200
	sb.chunkInterval = 5 * time.Millisecond
	sb.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	// Gate the first WritePCM so the test can cancel deterministically: once
	// firstWrite fires the consumer is parked in WritePCM (handle held, cmd
	// still pending), so Cancel must be accepted and the ctx cancel is
	// observed on the next consume iteration after the gate opens.
	sink := &fakeSink{gate: make(chan struct{}), firstWrite: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{Text: "long", Voice: "Irina", UtteranceId: "u5"}, sink)
	}()
	select {
	case <-sink.firstWrite:
	case <-time.After(3 * time.Second):
		t.Fatal("first WritePCM never fired — synth never started")
	}
	if accepted, _ := e.Cancel(context.Background(), "u5"); !accepted {
		t.Error("Cancel should be accepted for the in-flight utterance")
	}
	cancel()
	close(sink.gate)
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Errorf("Synthesize after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not return after cancel (deadlock?)")
	}
}

func TestCancelNoActiveUtterance(t *testing.T) {
	e := newTestEngine(t)
	accepted, err := e.Cancel(context.Background(), "nope")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if accepted {
		t.Error("Cancel with no in-flight utterance should not be accepted")
	}
}

// TestCancelAlreadyCancelledRejected verifies the Cancel contract: a second
// Cancel for an already-cancelled in-flight utterance returns false, unknown
// ids return false, and a later utterance is not disturbed.
func TestCancelAlreadyCancelledRejected(t *testing.T) {
	e := newTestEngine(t)
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 1 << 20
	sb.chunks = 200
	sb.chunkInterval = 5 * time.Millisecond
	sb.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	sink := &fakeSink{gate: make(chan struct{}), firstWrite: make(chan struct{})}
	done := make(chan error, 1)
	const id = "u-cancel-twice"
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{
			Text: "long", Voice: "Irina", UtteranceId: id,
		}, sink)
	}()
	select {
	case <-sink.firstWrite:
	case <-time.After(3 * time.Second):
		t.Fatal("first WritePCM never fired — synth never started")
	}

	if accepted, err := e.Cancel(context.Background(), id); err != nil || !accepted {
		t.Fatalf("first Cancel(%q) = (%v, %v), want (true, nil)", id, accepted, err)
	}
	if accepted, err := e.Cancel(context.Background(), id); err != nil || accepted {
		t.Fatalf("second Cancel(%q) = (%v, %v), want (false, nil)", id, accepted, err)
	}
	if accepted, err := e.Cancel(context.Background(), "unknown-id"); err != nil || accepted {
		t.Fatalf("Cancel(unknown) = (%v, %v), want (false, nil)", accepted, err)
	}

	cancel()
	close(sink.gate)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not return after cancel (deadlock?)")
	}

	// A later utterance must complete normally (not be disturbed by the
	// repeated Cancel).
	sb.mu.Lock()
	sb.bytesPerSynth = 4 * 1024
	sb.chunks = 4
	sb.chunkInterval = 0
	sb.mu.Unlock()
	next := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "after", Voice: "Irina", UtteranceId: "u-after-cancel",
	}, next); err != nil {
		t.Fatalf("subsequent Synthesize: %v", err)
	}
	if next.pcmBytes == 0 {
		t.Error("subsequent utterance produced no PCM")
	}
}

// TestSynthesizeBackpressure verifies the consumer does not spin or drop when
// the Sink blocks: with the Sink gated, Synthesize must not complete; releasing
// the gate lets it drain fully (no bytes lost).
func TestSynthesizeBackpressure(t *testing.T) {
	e := newTestEngine(t)
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 64 * 1024 // larger than the ringbuffer → forces backpressure
	sb.chunks = 16
	sb.chunkInterval = 0
	sb.mu.Unlock()

	gate := make(chan struct{})
	sink := &fakeSink{gate: gate}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "bp", Voice: "Irina", UtteranceId: "u6"}, sink)
	}()

	// With the gate closed, the first WritePCM blocks → Synthesize cannot finish.
	select {
	case <-done:
		t.Fatal("Synthesize completed while sink was gated (backpressure not honoured)")
	case <-time.After(50 * time.Millisecond):
	}

	// Release the gate; all bytes must be delivered.
	close(gate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not finish after releasing backpressure")
	}
	if sink.pcmBytes != 64*1024 {
		t.Errorf("delivered %d bytes, want %d (no drop under backpressure)", sink.pcmBytes, 64*1024)
	}
}

// TestSerializeConcurrent confirms the engine serialises concurrent Synthesize
// (the SDK does not). Four streams run; all complete with full audio.
func TestSerializeConcurrent(t *testing.T) {
	e := newTestEngine(t)
	sb := e.backend.(*stubBackend)
	sb.mu.Lock()
	sb.bytesPerSynth = 8 * 1024
	sb.chunks = 8
	sb.chunkInterval = time.Millisecond
	sb.mu.Unlock()

	var wg sync.WaitGroup
	var errs [4]error
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sink := &fakeSink{}
			errs[i] = e.Synthesize(context.Background(),
				&enginev1.SynthRequest{Text: "concurrent", Voice: "Irina", UtteranceId: "c"}, sink)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("stream %d: %v", i, err)
		}
	}
}

var _ enginesdk.Sink = (*fakeSink)(nil)
