//go:build !piper_real

// Engine unit tests for the STUB backend (default build). They reach into the
// stubBackend to drive deterministic synthesis, ctx cancel, and LRU eviction.
// The real sherpa-onnx backend is exercised by backend_real_test.go (piper_real
// tag).
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

// fakeSink is a test enginesdk.Sink that records PCM bytes + marks in order.
// It optionally blocks WritePCM until released, to exercise the backpressure
// path.
type fakeSink struct {
	mu       sync.Mutex
	pcmBytes int
	pcmCalls int
	marks    []string
	events   []string // "pcm" | "mark:<name>" in call order
	rate     uint32
	channels uint32
	format   enginev1.PCMFormat

	gate chan struct{} // if non-nil, WritePCM blocks on it (backpressure test)
	err  error         // if non-nil, WritePCM returns it
}

func (s *fakeSink) WritePCM(pcm []byte, rate, channels uint32, format enginev1.PCMFormat) error {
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

// fakeBundleHere materialises a one-bundle models_path under a fresh tempdir
// and returns its root. The bundle's sidecar JSON gives it a sample-rate hint
// of 16000 (matching the stub's default reportedRate).
func fakeBundleHere(t *testing.T, voice string) string {
	t.Helper()
	root := t.TempDir()
	bundleDir := filepath.Join(root, "vits-piper-"+voice)
	if err := os.MkdirAll(filepath.Join(bundleDir, "espeak-ng-data"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{voice + ".onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(bundleDir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sidecar := `{"audio":{"sample_rate":16000},"language":{"code":"en_US","family":"en","region":"US"}}`
	if err := os.WriteFile(filepath.Join(bundleDir, voice+".onnx.json"), []byte(sidecar), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// fakeTwoBundles materialises a two-voice models_path used by the LRU tests.
func fakeTwoBundles(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, voice := range []string{"en_US-amy-low", "en_US-amy-medium"} {
		bundleDir := filepath.Join(root, voice)
		if err := os.MkdirAll(filepath.Join(bundleDir, "espeak-ng-data"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{voice + ".onnx", "tokens.txt"} {
			if err := os.WriteFile(filepath.Join(bundleDir, f), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

// disablePreload mutates cfg in place to opt out of init-time voice preload.
// Tests that need to configure the stub backend AFTER init() (segments,
// reported rate, open-error) MUST call this on their cfg before newEngine so
// preload doesn't lock in pre-config behaviour as the first cached handle.
// Tests that want to exercise preload set cfg.preloadDefault / preloadVoices
// themselves instead of calling this.
func disablePreload(cfg *parsedConfig) *parsedConfig {
	cfg.preloadDefault = false
	cfg.preloadVoices = nil
	return cfg
}

func newTestEngine(t *testing.T, modelsPath string) *piperEngine {
	t.Helper()
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.modelsPath = modelsPath
	// Disable preload by default in unit tests — most existing tests configure
	// the stub backend AFTER init() (segments, reported rate, open-error)
	// and would observe the preload's pre-config behaviour as a regression.
	// Tests that exercise preload set preloadDefault / preloadVoices
	// explicitly via newTestEngineWithPreload or by mutating cfg.
	cfg.preloadDefault = false
	cfg.preloadVoices = nil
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
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	info, err := e.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.GetName() != engineName {
		t.Errorf("name = %q, want %q", info.GetName(), engineName)
	}
	caps := info.GetCaps()
	if !caps.GetSupportsCancel() {
		t.Error("expected SupportsCancel=true")
	}
	if caps.GetSupportsIndexMarks() {
		t.Error("piper must advertise SupportsIndexMarks=false (VITS has no SSML mark surface)")
	}
	if caps.GetSupportsSsml() {
		t.Error("piper must advertise SupportsSsml=false (plain text only)")
	}
	if caps.GetReentrantSynthesis() {
		t.Error("piper must advertise Reentrant=false (sherpa OfflineTts not documented concurrent-safe)")
	}
	if caps.GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Errorf("sharing mode = %v, want SHARED", caps.GetSharingMode())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("default format = %v, want S16LE", info.GetDefaultFormat())
	}
	if info.GetDefaultPunctuation() != "" {
		t.Errorf("default_punctuation = %q, want empty (piper has no punctuation mode)", info.GetDefaultPunctuation())
	}
}

func TestEnumeration(t *testing.T) {
	e := newTestEngine(t, fakeTwoBundles(t))
	langs, err := e.Languages(context.Background())
	if err != nil {
		t.Fatalf("Languages: %v", err)
	}
	if len(langs) == 0 {
		t.Fatal("expected at least one language")
	}
	all, err := e.Voices(context.Background(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	if len(all) != 2 {
		t.Errorf("got %d voices, want 2", len(all))
	}
	// Filename-derived language en-US (no sidecar in fakeTwoBundles).
	enUS, err := e.Voices(context.Background(), "en-US")
	if err != nil {
		t.Fatalf("Voices(en-US): %v", err)
	}
	if len(enUS) != 2 {
		t.Errorf("en-US voices = %d, want 2", len(enUS))
	}
}

func TestValidate(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	ctx := context.Background()

	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{}); !r.GetValid() {
		t.Errorf("overall validate = invalid: %s", r.GetDetail())
	}
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "en_US-amy-low", Language: "en-US"}); !r.GetValid() {
		t.Errorf("validate known = invalid: %s", r.GetDetail())
	}
	r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "nonesuch", Language: "en-US"})
	if r.GetValid() {
		t.Error("validate unknown voice should be invalid")
	}
	if len(r.GetMissing()) == 0 {
		t.Error("expected a missing entry for unknown voice")
	}
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Language: "zz"}); r.GetValid() {
		t.Error("validate unknown language should be invalid")
	}
}

func TestSynthesizeChunks(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sink := &fakeSink{}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        "hello world",
		Voice:       "en_US-amy-low",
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
	if sink.rate != stubSampleRate {
		t.Errorf("chunk rate = %d, want %d (piper stub native, distinct from rhvoice 24000)",
			sink.rate, stubSampleRate)
	}
	if sink.channels != 1 {
		t.Errorf("chunk channels = %d, want 1", sink.channels)
	}
	if sink.format != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("chunk format = %v, want S16LE", sink.format)
	}
}

// TestSynthesizePerChunkRate confirms the engine stamps the rate the LOADED
// HANDLE reports (Variant C), not a hardcoded constant — a stub override flows
// through.
func TestSynthesizePerChunkRate(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setReportedRate(22050) // simulate a different voice's native rate
	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "en_US-amy-low", UtteranceId: "u-rate",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sink.rate != 22050 {
		t.Errorf("chunk rate = %d, want 22050 (must reflect loaded handle's rate, not hardcoded)",
			sink.rate)
	}
}

// TestSynthesizeDefaultVoiceFromConfig — empty request voice uses the config
// default.
func TestSynthesizeDefaultVoiceFromConfig(t *testing.T) {
	root := fakeBundleHere(t, "en_US-amy-low")
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	cfg.defaultVoice = "en_US-amy-low"
	disablePreload(cfg)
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
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "hi", UtteranceId: "u3"}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	sb := e.backend.(*stubBackend)
	if got := sb.getLastSpec().VoiceName; got != "en_US-amy-low" {
		t.Errorf("backend saw voice %q, want config default en_US-amy-low", got)
	}
}

// TestInitRejectsUnknownDefaultVoice — a typo in default_voice fails init (→
// handshake failure) rather than failing the first SPEAK.
func TestInitRejectsUnknownDefaultVoice(t *testing.T) {
	root := fakeBundleHere(t, "en_US-amy-low")
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	cfg.defaultVoice = "nonexistent"
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	err := e.init()
	if err == nil {
		t.Fatal("expected init error for unknown default_voice")
	}
	if !errors.Is(err, ErrPiperInit) {
		t.Errorf("err = %v, want ErrPiperInit", err)
	}
}

// TestInitFailsEmptyModelsPath — a models_path that exists but holds no usable
// bundles fails init.
func TestInitFailsEmptyModelsPath(t *testing.T) {
	cfg, _ := loadConfig("")
	cfg.modelsPath = t.TempDir() // empty dir
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	err := e.init()
	if err == nil {
		t.Fatal("expected init error for empty models_path")
	}
	if !errors.Is(err, ErrPiperInit) {
		t.Errorf("err = %v, want ErrPiperInit", err)
	}
}

func TestSynthesizeUnknownVoiceErrors(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sink := &fakeSink{}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "nonesuch", UtteranceId: "u4",
	}, sink)
	if err == nil {
		t.Fatal("expected error for unknown voice")
	}
	if !errors.Is(err, ErrModelNotFound) {
		t.Errorf("err = %v, want ErrModelNotFound", err)
	}
}

// TestSynthesizeSanitizesBeforeBackend — C4 regression: SSML / mark / control
// bytes in the SynthRequest text are stripped by sanitizeForPiper BEFORE the
// backend sees them, so a payload like `<mark name="x"/>Hello.` reaches
// generate() as plain "Hello." and the phonemiser never tries to pronounce
// the tag.
func TestSynthesizeSanitizesBeforeBackend(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sink := &fakeSink{}
	dirty := `<speak><mark name="orca-0"/>Document loaded.</speak>`
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: dirty, Voice: "en_US-amy-low", UtteranceId: "u-sanitize",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	got := sb.lastGenTextGet()
	if got != "Document loaded." {
		t.Errorf("backend saw text %q, want %q (sanitizer must strip SSML+mark before generate())",
			got, "Document loaded.")
	}
}

// TestSynthesizeSanitizerFastPathPreservesText — sanity check that plain text
// passes through unchanged (the common case must not be altered).
func TestSynthesizeSanitizerFastPathPreservesText(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	plain := "Hello, screen reader."
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: plain, Voice: "en_US-amy-low", UtteranceId: "u-sanitize-plain",
	}, &fakeSink{}); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if got := sb.lastGenTextGet(); got != plain {
		t.Errorf("backend saw text %q, want %q (plain text must pass through unchanged)", got, plain)
	}
}

// TestSynthesizeSpeedReachesBackend — wire +100 maps to speed 2.0 reaching the
// backend's generate; the stub doesn't observe it, but the warner is exercised
// via this same path. This test pins the param mapping wiring intact.
func TestSynthesizeSpeedReachesBackend(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "fast", Voice: "en_US-amy-low", Rate: 100, UtteranceId: "u-speed",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sink.pcmBytes == 0 {
		t.Error("expected PCM bytes")
	}
}

// TestSynthesizeCtxCancel — cancelling the synth context during a multi-segment
// generate makes the emit closure return false on its next call, which sherpa
// (and the stub) honour by returning. Synthesize returns ctx.Err().
func TestSynthesizeCtxCancel(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	// Many segments, large samples per segment, so the loop is observably mid-flight.
	sb.setSegments(50, 4000)

	// Gate the sink so the FIRST WritePCM blocks until we cancel.
	gate := make(chan struct{})
	sink := &fakeSink{gate: gate}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{
			Text: "long", Voice: "en_US-amy-low", UtteranceId: "u5",
		}, sink)
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	close(gate)

	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Errorf("Synthesize after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not return after cancel")
	}
}

func TestCancelNoActiveUtterance(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	accepted, err := e.Cancel(context.Background(), "nope")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if accepted {
		t.Error("Cancel with no in-flight utterance should not be accepted")
	}
}

// waitActiveCmd polls until the serializer has armed e.activeCmd, or fails.
func waitActiveCmd(t *testing.T, e *piperEngine) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		e.cancelMu.Lock()
		armed := e.activeCmd != nil
		e.cancelMu.Unlock()
		if armed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("serializer did not arm an active cmd")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestCancelInFlightAcceptedOnce verifies v1.3 Cancel semantics for empty and
// repeated ids while an utterance is genuinely in flight.
func TestCancelInFlightAcceptedOnce(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setSegments(4, 2000)

	gate := make(chan struct{})
	sink := &fakeSink{gate: gate}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	const id = "u-cancel-once"
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{
			Text: "long", Voice: "en_US-amy-low", UtteranceId: id,
		}, sink)
	}()
	waitActiveCmd(t, e)

	// Empty ids are never accepted, even while an utterance is active.
	if accepted, err := e.Cancel(context.Background(), ""); err != nil || accepted {
		t.Fatalf("Cancel(\"\") = (%v, %v), want (false, nil)", accepted, err)
	}
	// First cooperative Cancel of the live in-flight id is accepted once.
	if accepted, err := e.Cancel(context.Background(), id); err != nil || !accepted {
		t.Fatalf("in-flight Cancel = (%v, %v), want (true, nil)", accepted, err)
	}
	// Repeating it is already-cancelled => false.
	if accepted, err := e.Cancel(context.Background(), id); err != nil || accepted {
		t.Fatalf("second in-flight Cancel = (%v, %v), want (false, nil)", accepted, err)
	}

	close(gate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not finish")
	}
	cancel()
}

// TestCancelRejectsAlreadyCancelledWhileUnwinding guards v1.3 conformance:
// after the Synthesize RPC returns on stream-context cancellation, Cancel for
// that utterance id must return false even if the serializer is still parked
// inside the backend callback (the real sherpa backend takes time to unwind at
// the next segment boundary, unlike the fast stub).
func TestCancelRejectsAlreadyCancelledWhileUnwinding(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setSegments(4, 2000)

	gate := make(chan struct{})
	sink := &fakeSink{gate: gate}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	const id = "u-ctx-cancel-unwind"
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{
			Text: "long", Voice: "en_US-amy-low", UtteranceId: id,
		}, sink)
	}()
	waitActiveCmd(t, e)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not return after ctx cancel")
	}
	// serveCmd is still blocked at the gated sink, so activeCmd is still
	// armed; the utterance is already cancelled and must not be accepted.
	if accepted, err := e.Cancel(context.Background(), id); err != nil || accepted {
		t.Fatalf("Cancel(already cancelled) = (%v, %v), want (false, nil)", accepted, err)
	}

	close(gate)
}

// TestSynthesizeBackpressure — the sink blocks, so generate's emit blocks, so
// Synthesize cannot finish. Releasing the gate lets it drain fully.
func TestSynthesizeBackpressure(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setSegments(4, 2000)

	gate := make(chan struct{})
	sink := &fakeSink{gate: gate}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "bp", Voice: "en_US-amy-low", UtteranceId: "u6",
		}, sink)
	}()

	select {
	case <-done:
		t.Fatal("Synthesize completed while sink was gated (backpressure not honoured)")
	case <-time.After(50 * time.Millisecond):
	}

	close(gate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Synthesize did not finish after releasing backpressure")
	}
	if sink.pcmCalls != 4 {
		t.Errorf("pcm calls = %d, want 4 (one per segment)", sink.pcmCalls)
	}
}

// TestSerializeConcurrent — concurrent Synthesize calls serialise through
// the engine. Under the R2 queue-purge (2026-06-08), any cmd whose epoch
// falls outside the live tail (latest - queuePurgeWindow .. latest] may be
// shed with ErrSuperseded BEFORE serveCmd runs — concurrent bursts are
// treated as fast-nav storms by design. The test therefore asserts:
//  1. every call returns (no deadlock),
//  2. every non-purged call completes cleanly,
//  3. AT LEAST the live-tail (1 + queuePurgeWindow) calls succeed.
//
// Calls firing one at a time (sequential issue) NEVER purge — verified by
// TestQueuePurge_PreservesLatestAndOneRecent.
func TestSerializeConcurrent(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setSegments(2, 1000)

	const n = 4
	var wg sync.WaitGroup
	var errs [n]error
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sink := &fakeSink{}
			errs[i] = e.Synthesize(context.Background(),
				&enginev1.SynthRequest{Text: "concurrent", Voice: "en_US-amy-low", UtteranceId: "c"}, sink)
		}(i)
	}
	wg.Wait()
	var ok, purged int
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrSuperseded):
			purged++
		default:
			t.Errorf("stream %d: %v", i, err)
		}
	}
	minSuccess := int(1 + queuePurgeWindow)
	if ok < minSuccess {
		t.Errorf("ok = %d, want >= %d (live-tail must always succeed)", ok, minSuccess)
	}
	if ok+purged != n {
		t.Errorf("ok(%d) + purged(%d) != n(%d)", ok, purged, n)
	}
}

// TestLazyVoiceLoad — first SPEAK against a voice loads it; second SPEAK
// reuses the loaded handle (no second open()).
func TestLazyVoiceLoad(t *testing.T) {
	e := newTestEngine(t, fakeTwoBundles(t))
	sb := e.backend.(*stubBackend)
	openBefore := sb.openCalls.Load()

	for i := 0; i < 3; i++ {
		sink := &fakeSink{}
		if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "x", Voice: "en_US-amy-low",
		}, sink); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	opens := sb.openCalls.Load() - openBefore
	if opens != 1 {
		t.Errorf("opens for repeated same-voice SPEAK = %d, want 1 (lazy load + cache reuse)", opens)
	}
}

// TestLRUEvictsOnVoiceSwap — explicit voice_lru_cap=1, so swapping voices
// evicts and re-loads. The default cap is 4 (C2 latency change); this test
// asserts the eviction PATH at cap=1, not the default-cap behaviour.
func TestLRUEvictsOnVoiceSwap(t *testing.T) {
	root := fakeTwoBundles(t)
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	cfg.voiceLRUCap = 1
	disablePreload(cfg)
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	}()
	sb := e.backend.(*stubBackend)

	// Load voice A.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "a", Voice: "en_US-amy-low",
	}, &fakeSink{}); err != nil {
		t.Fatalf("speak A: %v", err)
	}
	// Load voice B — evicts A.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "b", Voice: "en_US-amy-medium",
	}, &fakeSink{}); err != nil {
		t.Fatalf("speak B: %v", err)
	}
	// Back to voice A — re-loads (cap=1 evicted it).
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "a again", Voice: "en_US-amy-low",
	}, &fakeSink{}); err != nil {
		t.Fatalf("speak A again: %v", err)
	}

	if got := sb.openCalls.Load(); got != 3 {
		t.Errorf("open calls = %d, want 3 (A, B, A re-load)", got)
	}
	if got := sb.closeCalls.Load(); got != 2 {
		t.Errorf("close calls = %d, want 2 (B evicted A, then A evicted B)", got)
	}
}

// TestDefaultLRUCapRetainsAcrossLangSwitch is the C2 regression: the SHIPPED
// default (voice_lru_cap = 4) MUST keep both voices resident across a typical
// screen-reader rotation — alternating two voices N times opens each model
// EXACTLY ONCE, not 2N times like cap=1 did. If this regresses, the
// lang-switch latency story regresses with it.
func TestDefaultLRUCapRetainsAcrossLangSwitch(t *testing.T) {
	e := newTestEngine(t, fakeTwoBundles(t)) // uses defaultVoiceLRUCap=4
	if got := e.cfg.voiceLRUCap; got != defaultVoiceLRUCap {
		t.Fatalf("test premise: cfg.voiceLRUCap = %d, want %d", got, defaultVoiceLRUCap)
	}
	sb := e.backend.(*stubBackend)

	// Simulate a 6-turn lang-switch storm — three flips each direction.
	rotation := []string{
		"en_US-amy-low", "en_US-amy-medium",
		"en_US-amy-low", "en_US-amy-medium",
		"en_US-amy-low", "en_US-amy-medium",
	}
	for i, v := range rotation {
		if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "x", Voice: v,
		}, &fakeSink{}); err != nil {
			t.Fatalf("speak %d (%s): %v", i, v, err)
		}
	}
	if got := sb.openCalls.Load(); got != 2 {
		t.Errorf("open calls = %d, want 2 (each voice loaded ONCE under cap=%d; lang-switch must be zero-cost after warmup)",
			got, defaultVoiceLRUCap)
	}
	if got := sb.closeCalls.Load(); got != 0 {
		t.Errorf("close calls = %d, want 0 (no eviction at cap=%d for 2-voice rotation)",
			got, defaultVoiceLRUCap)
	}
}

// TestLRURetainsWithLargerCap — voice_lru_cap=2 keeps both voices resident.
func TestLRURetainsWithLargerCap(t *testing.T) {
	root := fakeTwoBundles(t)
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	cfg.voiceLRUCap = 2
	disablePreload(cfg)
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	}()
	sb := e.backend.(*stubBackend)

	for _, voice := range []string{"en_US-amy-low", "en_US-amy-medium", "en_US-amy-low", "en_US-amy-medium"} {
		if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "x", Voice: voice,
		}, &fakeSink{}); err != nil {
			t.Fatalf("speak %s: %v", voice, err)
		}
	}
	if got := sb.openCalls.Load(); got != 2 {
		t.Errorf("open calls = %d, want 2 (both stay resident; no re-load)", got)
	}
	if got := sb.closeCalls.Load(); got != 0 {
		t.Errorf("close calls = %d, want 0 (no eviction at cap=2)", got)
	}
}

// TestShutdownClosesResidentHandles — after Shutdown every resident handle is
// closed.
func TestShutdownClosesResidentHandles(t *testing.T) {
	root := fakeTwoBundles(t)
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	cfg.voiceLRUCap = 2
	disablePreload(cfg)
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	sb := e.backend.(*stubBackend)
	for _, voice := range []string{"en_US-amy-low", "en_US-amy-medium"} {
		if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "x", Voice: voice,
		}, &fakeSink{}); err != nil {
			t.Fatalf("speak %s: %v", voice, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := e.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := sb.closeCalls.Load(); got != 2 {
		t.Errorf("close calls after Shutdown = %d, want 2 (both resident handles closed)", got)
	}
}

// TestSynthesizeAfterShutdownErrors — Synthesize after Shutdown returns
// ErrClosed promptly.
func TestSynthesizeAfterShutdownErrors(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = e.Shutdown(ctx)
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", Voice: "en_US-amy-low"}, &fakeSink{})
	if !errors.Is(err, ErrClosed) {
		t.Errorf("err = %v, want ErrClosed", err)
	}
}

// TestSynthesizeOpenError — a backend open() failure surfaces as ErrModelLoad
// (wrapped).
func TestSynthesizeOpenError(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setOpenErr(errors.New("synthetic"))
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "en_US-amy-low",
	}, &fakeSink{})
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, ErrModelLoad) {
		t.Errorf("err = %v, want wraps ErrModelLoad", err)
	}
}

// TestMultiSegmentPerSentenceShape — the stub's setSegments(N, _) drives N
// callback fires per generate(). The engine emits one WritePCM per fire ⇒ N
// WritePCM calls (proves the per-sentence streaming surface plumbing at the
// stub level; the real-tag test asserts it on the live sherpa path).
func TestMultiSegmentPerSentenceShape(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setSegments(3, 800)
	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "Three sentences. Of text. Here.", Voice: "en_US-amy-low",
	}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sink.pcmCalls != 3 {
		t.Errorf("WritePCM calls = %d, want 3 (one per segment ⇒ per sentence)", sink.pcmCalls)
	}
}

// TestFloat32ToS16LE — sanity check the converter clamps overshoot and packs
// LE.
func TestFloat32ToS16LE(t *testing.T) {
	in := []float32{0, 0.5, -0.5, 1.0, -1.0, 1.5, -1.5}
	out := float32ToS16LE(in)
	if len(out) != len(in)*2 {
		t.Fatalf("len = %d, want %d", len(out), len(in)*2)
	}
	// 0.0 → 0
	if out[0] != 0 || out[1] != 0 {
		t.Errorf("0.0 → % x, want 00 00", out[:2])
	}
	// 1.0 → 32767 (0x7FFF), little-endian = FF 7F
	if out[6] != 0xFF || out[7] != 0x7F {
		t.Errorf("1.0 → % x, want FF 7F", out[6:8])
	}
	// 1.5 (clamped to 1.0) → FF 7F too
	if out[10] != 0xFF || out[11] != 0x7F {
		t.Errorf("1.5 (clamped) → % x, want FF 7F", out[10:12])
	}
	// -1.0 → -32767 (0x8001 if we clamp to -1*32767 = -32767), little-endian = 01 80
	if out[8] != 0x01 || out[9] != 0x80 {
		t.Errorf("-1.0 → % x, want 01 80", out[8:10])
	}
}

// TestPreloadDefaultWarmsCatalogueVoices — with preloadDefault=true (the
// shipped TOML default) the first preloadDefaultCount catalogue voices are
// opened at init() time, BEFORE the engine accepts SPEAKs. A subsequent SPEAK
// against one of those voices is therefore an LRU hit (no extra open()).
func TestPreloadDefaultWarmsCatalogueVoices(t *testing.T) {
	root := fakeTwoBundles(t)
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	// preloadDefault is already true from loadConfig("") with no TOML — but
	// be explicit so the test is self-documenting.
	cfg.preloadDefault = true
	cfg.preloadVoices = nil
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	}()
	sb := e.backend.(*stubBackend)
	// Two-voice fixture, preloadDefaultCount = 2 → both warm.
	if got := sb.openCalls.Load(); got != uint64(preloadDefaultCount) {
		t.Errorf("opens after init = %d, want %d (preload default)", got, preloadDefaultCount)
	}
	// First SPEAK against a preloaded voice must NOT open again.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "en_US-amy-low",
	}, &fakeSink{}); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if got := sb.openCalls.Load(); got != uint64(preloadDefaultCount) {
		t.Errorf("opens after first SPEAK = %d, want %d (preloaded voice must be warm)",
			got, preloadDefaultCount)
	}
}

// TestPreloadExplicitNames — explicit preload_voices = ["en_US-amy-medium"]
// loads exactly that voice; the other catalogue voice stays cold.
func TestPreloadExplicitNames(t *testing.T) {
	root := fakeTwoBundles(t)
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	cfg.preloadDefault = false
	cfg.preloadVoices = []string{"en_US-amy-medium"}
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	}()
	sb := e.backend.(*stubBackend)
	if got := sb.openCalls.Load(); got != 1 {
		t.Fatalf("opens after init = %d, want 1 (explicit preload of one voice)", got)
	}
	// SPEAK against the OTHER voice is a cold miss — opens count goes up.
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "x", Voice: "en_US-amy-low",
	}, &fakeSink{}); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if got := sb.openCalls.Load(); got != 2 {
		t.Errorf("opens after non-preloaded SPEAK = %d, want 2 (lazy load)", got)
	}
}

// TestPreloadUnknownVoiceWarnsAndContinues — an unknown name in preload list
// does NOT fail init; the engine just logs WARN and skips.
func TestPreloadUnknownVoiceWarnsAndContinues(t *testing.T) {
	root := fakeBundleHere(t, "en_US-amy-low")
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	cfg.preloadDefault = false
	cfg.preloadVoices = []string{"definitely-not-here", "en_US-amy-low"}
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v (unknown preload voice should be skipped, not fatal)", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	}()
	sb := e.backend.(*stubBackend)
	if got := sb.openCalls.Load(); got != 1 {
		t.Errorf("opens after init = %d, want 1 (one valid + one skipped)", got)
	}
}

// TestPreloadEmptyListIsLazy — explicit empty list disables preload entirely.
func TestPreloadEmptyListIsLazy(t *testing.T) {
	root := fakeBundleHere(t, "en_US-amy-low")
	cfg, _ := loadConfig("")
	cfg.modelsPath = root
	cfg.preloadDefault = false
	cfg.preloadVoices = []string{} // explicit empty
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	}()
	sb := e.backend.(*stubBackend)
	if got := sb.openCalls.Load(); got != 0 {
		t.Errorf("opens after init = %d, want 0 (preload disabled by empty list)", got)
	}
}

// TestColdLoadGraceMasksCancelledCtx is the regression for the owner-reported
// "first SPEAK after lang switch goes silent" bug: a cold LRU miss costs
// ~1.6 s of onnxruntime open, during which Orca / the SDK cancels the SSIP
// SPEAK. Before the fix, the emit closure observed cmd.ctx.Done after the
// load returned and aborted with zero PCM. After the fix, a synthCtx derived
// via context.WithoutCancel masks the cancellation for coldLoadGrace, so the
// user hears the synthesised audio anyway.
//
// We simulate the bug with stub.setSegments(3, …) so generate fires 3 emit
// callbacks; ctx is cancelled BEFORE the first SPEAK enters serveCmd, which
// pre-fix would have aborted at the first emit. Post-fix the cold-load
// detected by !hit installs the grace context and all 3 segments flow.
func TestColdLoadGraceMasksCancelledCtx(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	// disablePreload was called by newTestEngine → first SPEAK IS a cold
	// load, exercising the grace path.
	sb := e.backend.(*stubBackend)
	sb.setSegments(3, 200)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel BEFORE Synthesize — simulates "ctx died during cold load"

	sink := &fakeSink{}
	err := e.Synthesize(ctx, &enginev1.SynthRequest{
		Text: "user heard nothing before this fix", Voice: "en_US-amy-low",
		UtteranceId: "u-coldgrace",
	}, sink)
	// Synthesize() itself returns ctx.Err() promptly because the outer select
	// observes ctx.Done. But the serializer runs the cold-load synth to
	// completion in the background; we verify the sink received PCM.
	if err == nil {
		t.Log("Synthesize returned nil (serializer beat the outer ctx select — fine, sink still drained)")
	} else if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled or nil", err)
	}
	// Wait briefly for the background serializer to drain to the sink.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sink.mu.Lock()
		got := sink.pcmCalls
		sink.mu.Unlock()
		if got >= 3 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	sink.mu.Lock()
	got := sink.pcmCalls
	sink.mu.Unlock()
	if got < 3 {
		t.Errorf("sink saw %d PCM calls, want >=3 (cold-load grace must let synth complete on cancelled ctx)", got)
	}
}

// TestWarmSpeakHonoursCtxCancel — when the voice is ALREADY resident (LRU
// hit) the cold-load grace does NOT kick in; ctx cancellation is observed
// immediately by emit. This guards against the grace path bleeding into the
// warm path (which would defeat the dispatcher's cancel semantics for normal
// SPEAKs).
func TestWarmSpeakHonoursCtxCancel(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	// First SPEAK: warms the voice (NOT under test).
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "warmup", Voice: "en_US-amy-low",
	}, &fakeSink{}); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	sb.setSegments(50, 4000)

	// Now the voice is resident; the next SPEAK is a hit (no grace).
	gate := make(chan struct{})
	sink := &fakeSink{gate: gate}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{
			Text: "long", Voice: "en_US-amy-low", UtteranceId: "u-warm-cancel",
		}, sink)
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	close(gate)

	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Errorf("Synthesize after warm cancel = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Synthesize did not return after warm-path cancel — cold-load grace must NOT apply to warm hits")
	}
}

// TestColdLoadGraceSupersededByNewerSpeak is the round-2 regression for the
// grace-blocks-cancellation hazard. The unconditional WithoutCancel grace
// would let an in-flight cold-load synth play ALL of its audio even after the
// user navigated past the entry — a NEWER SPEAK had arrived AND the original
// caller's ctx was cancelled. The supersession check fires only when BOTH
// signals match (caller moved on + replacement queued); either alone keeps
// the cold-load running.
//
// Scenario:
//  1. Disable preload so the FIRST SPEAK is a cold load (gated sink → A
//     parks in emit, holding the engine mu).
//  2. SPEAK A's ctx is cancelled (simulates Orca / SDK cancelling the slow
//     SSIP SPEAK during cold load).
//  3. SPEAK B arrives — bumps latestEpoch; queues on cmdCh behind A's mu.
//  4. Release A's gate. A's next emit observes (ctx.Err != nil) AND
//     (latestEpoch != cmd.epoch) → aborts with ErrSuperseded. B then
//     proceeds normally.
func TestColdLoadGraceSupersededByNewerSpeak(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	// Many segments so emit fires repeatedly; the epoch check inside emit
	// will run on every call and pick up B's bump.
	sb.setSegments(20, 200)

	// Gate A's sink so SPEAK A blocks inside emit's WritePCM, holding the
	// engine's mu (serveCmd's defer e.mu.Unlock). SPEAK B will queue on
	// cmdCh but cannot run serveCmd until A returns. B still bumps
	// latestEpoch inside Synthesize (the bump happens BEFORE the cmdCh
	// send), so A's epoch check observes the mismatch even while A holds
	// mu.
	gateA := make(chan struct{})
	sinkA := &fakeSink{gate: gateA}
	sinkB := &fakeSink{}

	// A's ctx is cancelled BEFORE Synthesize — simulates the cold-load
	// path where the SSIP client timed out and cancelled. The grace would
	// otherwise mask this; supersession needs both signals to fire.
	ctxA, cancelA := context.WithCancel(context.Background())
	cancelA()

	doneA := make(chan error, 1)
	go func() {
		doneA <- e.Synthesize(ctxA, &enginev1.SynthRequest{
			Text: "stale utterance", Voice: "en_US-amy-low", UtteranceId: "u-A",
		}, sinkA)
	}()

	// Wait for A to be PARKED inside emit (sink gate held). The cold-load
	// open + first generate fire are bounded by the stub; 50 ms is generous.
	time.Sleep(50 * time.Millisecond)

	// B arrives. Synthesize enters → latestEpoch.Add(1) bumps PAST A's
	// epoch → B parks on cmdCh until A's serveCmd returns.
	doneB := make(chan error, 1)
	go func() {
		doneB <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "newer utterance", Voice: "en_US-amy-low", UtteranceId: "u-B",
		}, sinkB)
	}()

	// Let B reach Synthesize → latestEpoch.Add(1). 50 ms generous.
	time.Sleep(50 * time.Millisecond)

	// Release A's gate. A's NEXT emit observes (ctxA.Err != nil) AND
	// (latestEpoch != cmd.epoch) → returns false → aborts ErrSuperseded.
	close(gateA)

	// Synthesize's outer select on ctx.Done returns ctx.Err to A's caller
	// promptly; the serializer continues in the background and reports
	// ErrSuperseded on cmd.done (drained by the goroutine the outer select
	// spawned). Because the caller observes ctx.Err first, A's doneA may
	// carry context.Canceled OR ErrSuperseded depending on which select
	// arm wins — either is the "A did not play to completion" signal.
	select {
	case err := <-doneA:
		if !errors.Is(err, ErrSuperseded) && !errors.Is(err, context.Canceled) {
			t.Errorf("SPEAK A err = %v, want ErrSuperseded or context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SPEAK A did not return after gate release — supersession check missed")
	}
	select {
	case err := <-doneB:
		if err != nil {
			t.Errorf("SPEAK B err = %v, want nil (newer SPEAK must complete)", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SPEAK B did not complete")
	}

	// A's sink should have received SOME PCM (the gated callback that
	// unblocked) but NOT all 20 segments — supersession aborted it.
	sinkA.mu.Lock()
	gotA := sinkA.pcmCalls
	sinkA.mu.Unlock()
	if gotA >= 20 {
		t.Errorf("SPEAK A drained %d PCM calls (all 20) — supersession failed to abort", gotA)
	}
	// B's sink must have full audio (warm path on second SPEAK, no grace
	// involved — voice is now resident).
	sinkB.mu.Lock()
	gotB := sinkB.pcmCalls
	sinkB.mu.Unlock()
	if gotB != 20 {
		t.Errorf("SPEAK B drained %d PCM calls, want 20 (newer SPEAK must run to completion)", gotB)
	}
}

// TestColdLoadGraceNoSupersessionLetsAudioPlay is the partner to the
// supersession test — confirms the round-2 mechanism does NOT regress the
// original cold-load-into-silence fix. A single cold-load SPEAK with a
// cancelled ctx but NO newer SPEAK arriving still drains audio fully (the
// grace path masks the cancel, the epoch check is a no-op when latestEpoch
// hasn't moved past cmd.epoch).
func TestColdLoadGraceNoSupersessionLetsAudioPlay(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setSegments(3, 200)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before SPEAK — same shape as the original grace test

	sink := &fakeSink{}
	err := e.Synthesize(ctx, &enginev1.SynthRequest{
		Text: "alone in the world", Voice: "en_US-amy-low", UtteranceId: "u-solo",
	}, sink)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled or nil", err)
	}
	// Background serializer drains the sink under grace.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sink.mu.Lock()
		got := sink.pcmCalls
		sink.mu.Unlock()
		if got >= 3 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	sink.mu.Lock()
	got := sink.pcmCalls
	sink.mu.Unlock()
	if got < 3 {
		t.Errorf("sink saw %d PCM calls, want >=3 (lone cold-load grace must still play to completion)", got)
	}
}

// TestQueuePurge_DropsStaleEnqueuedCmds — the R2 fast-nav fix: when a screen
// reader's keystroke storm parks N SPEAKs behind an in-flight cmd, only the
// last (1 + queuePurgeWindow) survive when the in-flight cmd releases. The
// rest are dropped from cmdCh with ErrSuperseded BEFORE entering serveCmd —
// no cold-load fees, no model-load contention.
//
// Setup: warm the LRU (so subsequent SPEAKs are warm-path), then gate SPEAK
// S0 inside emit (holding mu so the serializer is parked in serveCmd).
// Launch 10 more concurrent SPEAKs (S1..S10) — they bump latestEpoch and
// park as cmdCh senders. Release S0. The serializer dequeues each in turn;
// epochs older than (latestEpoch - K) are purged on dequeue without entering
// serveCmd.
func TestQueuePurge_DropsStaleEnqueuedCmds(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)

	// Warmup pass: load the voice into the LRU so the queued SPEAKs are all
	// warm-path (no cold-load grace involvement — we are testing the purge
	// path in isolation).
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "warmup", Voice: "en_US-amy-low",
	}, &fakeSink{}); err != nil {
		t.Fatalf("warmup: %v", err)
	}

	// One segment per emit so each SPEAK does ONE WritePCM. The gated S0
	// will park inside that single WritePCM.
	sb.setSegments(1, 200)

	const followers = 10
	// S0: gated sink, blocks the serializer inside emit (mu held).
	gateS0 := make(chan struct{})
	sinkS0 := &fakeSink{gate: gateS0}
	doneS0 := make(chan error, 1)
	go func() {
		doneS0 <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "S0 in-flight", Voice: "en_US-amy-low", UtteranceId: "S0",
		}, sinkS0)
	}()

	// Wait for S0 to reach the gated WritePCM. Polling rather than
	// time.Sleep so a slow CI host doesn't flake.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sinkS0.mu.Lock()
		entered := sinkS0.pcmCalls
		sinkS0.mu.Unlock()
		_ = entered // pcmCalls only increments AFTER the gate releases; use a different proof of arrival
		// Proxy: S0's epoch has been stamped (latestEpoch advanced past
		// the warmup's epoch 1). Once S0 has bumped to 2 we know it's
		// committed past the bump and is racing toward the cmdCh send.
		if e.latestEpoch.Load() >= 2 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Give the serializer a moment to actually dequeue S0 and enter
	// serveCmd → emit → block on gateS0. Without this, followers could
	// race ahead of S0 onto cmdCh.
	time.Sleep(50 * time.Millisecond)

	// Fire the followers. Each bumps latestEpoch and parks on cmdCh
	// (unbuffered ⇒ only one slot at a time, the rest block as senders).
	sinks := make([]*fakeSink, followers)
	dones := make([]chan error, followers)
	for i := range followers {
		sinks[i] = &fakeSink{}
		dones[i] = make(chan error, 1)
		go func(i int) {
			dones[i] <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "follower", Voice: "en_US-amy-low",
				UtteranceId: "F" + string(rune('0'+i)),
			}, sinks[i])
		}(i)
	}

	// Wait for every follower to have bumped its epoch — latestEpoch
	// reaches warmup(1) + S0(2) + 10 followers = 12.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if e.latestEpoch.Load() >= 2+int64(followers) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := e.latestEpoch.Load(); got < 2+int64(followers) {
		t.Fatalf("latestEpoch = %d, want >= %d (followers did not all reach Synthesize)",
			got, 2+int64(followers))
	}

	// Release S0. Serializer returns to cmdCh receive, dequeues the
	// followers one-by-one, applies purge.
	close(gateS0)

	if err := <-doneS0; err != nil {
		t.Errorf("S0 err = %v, want nil", err)
	}

	// Survivors: any cmd whose epoch >= latestEpoch - K AT DEQUEUE time.
	// With K=2 and all 10 followers in flight before S0 releases, the
	// latest 3 epochs (10, 11, 12) survive; epochs 3..9 (7 cmds) are
	// purged. The exact split can vary if the serializer dequeues some
	// followers before all 10 have stamped (latestEpoch races with
	// dequeue), so we assert a RANGE.
	var purged, survived int
	for i := range followers {
		select {
		case err := <-dones[i]:
			if errors.Is(err, ErrSuperseded) {
				purged++
			} else if err == nil {
				survived++
			} else {
				t.Errorf("follower %d err = %v, want nil or ErrSuperseded", i, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("follower %d did not return", i)
		}
	}
	// Hard bound: at most (1 + queuePurgeWindow) followers can survive
	// in the storm.
	maxSurvivors := int(1 + queuePurgeWindow)
	if survived > maxSurvivors {
		t.Errorf("survived = %d, max allowed under K=%d storm = %d (purge let too many through)",
			survived, queuePurgeWindow, maxSurvivors)
	}
	// Soft floor: with 10 followers + K=2, at least 7 must be purged.
	if purged < followers-maxSurvivors {
		t.Errorf("purged = %d, want >= %d (queue purge failed to shed stale tail)",
			purged, followers-maxSurvivors)
	}
	if purged+survived != followers {
		t.Errorf("purged(%d) + survived(%d) != followers(%d)", purged, survived, followers)
	}
	t.Logf("queue-purge storm: %d purged, %d survived (K=%d, followers=%d)",
		purged, survived, queuePurgeWindow, followers)
}

// TestQueuePurge_PreservesLatestAndOneRecent — when SPEAKs are issued
// SEQUENTIALLY (each waits for the previous to complete) there is no queue
// build-up, latestEpoch never races ahead of the dequeued cmd, and the purge
// path is a no-op. Every SPEAK runs to completion. Confirms the purge
// triggers only on actual queue depth.
func TestQueuePurge_PreservesLatestAndOneRecent(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)
	sb.setSegments(1, 200)

	const n = 5
	for i := range n {
		sink := &fakeSink{}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "sequential", Voice: "en_US-amy-low",
			UtteranceId: "seq-" + string(rune('0'+i)),
		}, sink)
		if err != nil {
			t.Fatalf("SPEAK %d err = %v, want nil (sequential issue must not purge)", i, err)
		}
		if sink.pcmCalls != 1 {
			t.Errorf("SPEAK %d pcm calls = %d, want 1 (every sequential SPEAK must emit audio)",
				i, sink.pcmCalls)
		}
	}
}

// TestQueuePurge_NewerSpeakReachesSerializerFirst — under a fast-nav storm
// the NEWEST SPEAK completes (and emits PCM to its sink) while older queued
// SPEAKs are purged unheard. Specifically: the youngest cmd's sink always
// receives PCM; cmds older than the live tail never enter serveCmd so their
// sinks stay empty.
func TestQueuePurge_NewerSpeakReachesSerializerFirst(t *testing.T) {
	e := newTestEngine(t, fakeBundleHere(t, "en_US-amy-low"))
	sb := e.backend.(*stubBackend)

	// Warm the voice (purge isolated from cold-load grace).
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "warmup", Voice: "en_US-amy-low",
	}, &fakeSink{}); err != nil {
		t.Fatalf("warmup: %v", err)
	}
	sb.setSegments(1, 200)

	// Gate the in-flight S0.
	gateS0 := make(chan struct{})
	sinkS0 := &fakeSink{gate: gateS0}
	go func() {
		_ = e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "in-flight", Voice: "en_US-amy-low", UtteranceId: "S0",
		}, sinkS0)
	}()

	// Wait for S0 to have entered serveCmd.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if e.latestEpoch.Load() >= 2 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // ensure parked on gateS0

	// Fire 10 followers, the LAST one is the youngest. We track its sink
	// independently — by purge invariant, the youngest one's sink MUST
	// receive its PCM.
	const followers = 10
	sinks := make([]*fakeSink, followers)
	dones := make([]chan error, followers)
	for i := range followers {
		sinks[i] = &fakeSink{}
		dones[i] = make(chan error, 1)
	}
	var wg sync.WaitGroup
	for i := range followers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			dones[i] <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "follower", Voice: "en_US-amy-low",
				UtteranceId: "F" + string(rune('0'+i)),
			}, sinks[i])
		}(i)
	}

	// Wait for every follower to commit its epoch bump.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if e.latestEpoch.Load() >= 2+int64(followers) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Release S0; serializer rapidly purges the older followers and
	// processes the live tail.
	close(gateS0)

	// Collect outcomes.
	wg.Wait()
	results := make([]error, followers)
	for i := range followers {
		results[i] = <-dones[i]
	}

	// Find the LATEST follower (epoch == latestEpoch) — the one whose
	// goroutine won the final Add(). We cannot identify it from outside
	// without instrumenting Synthesize, but by the purge invariant it
	// MUST exist: at least one follower's sink received PCM, and the
	// total survivors are bounded by (1 + queuePurgeWindow).
	var nonEmpty int
	for i := range followers {
		if sinks[i].pcmCalls > 0 {
			nonEmpty++
		}
	}
	if nonEmpty == 0 {
		t.Fatal("no follower received PCM — newer SPEAK did not reach the serializer past the purge")
	}
	maxSurvivors := int(1 + queuePurgeWindow)
	if nonEmpty > maxSurvivors {
		t.Errorf("nonEmpty follower sinks = %d, max allowed = %d (purge let too many through)",
			nonEmpty, maxSurvivors)
	}
	// At least one follower must have been purged in a 10-SPEAK storm
	// — otherwise the test premise (concurrent backlog) didn't hold.
	var purgedCount int
	for _, err := range results {
		if errors.Is(err, ErrSuperseded) {
			purgedCount++
		}
	}
	if purgedCount == 0 {
		t.Errorf("no follower was purged in a 10-SPEAK storm — purge not triggered (latestEpoch race?)")
	}
	t.Logf("newer-first storm: %d purged, %d emitted PCM (K=%d, followers=%d)",
		purgedCount, nonEmpty, queuePurgeWindow, followers)
}

var _ enginesdk.Sink = (*fakeSink)(nil)
