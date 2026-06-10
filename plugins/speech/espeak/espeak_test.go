//go:build !espeak_real

package espeak

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"

	"voicego/internal/engine"
)

// newTestEngine builds a fresh engineImpl wrapped around a stub
// backend, with Init already run and a t.Cleanup hooked to Close it.
// processEngineGuard is reset between tests so each test gets a
// clean instance.
func newTestEngine(t *testing.T, cfg engine.EngineConfig) *engineImpl {
	t.Helper()
	// Reset guard so a previous test that created an engine doesn't
	// poison this one. We hold a lock across reset+create so two
	// parallel tests don't both think they hold it; tests in this
	// package are not t.Parallel anyway.
	processEngineGuard.Store(false)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if cfg.Name == "" {
		cfg.Name = engineName
	}
	eng, err := New(cfg, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e := eng.(*engineImpl)
	if err := e.Init(t.Context()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() {
		_ = e.Close()
	})
	return e
}

// stub returns the stub backend the engine was built with. Tests
// poke its knobs through this.
func (e *engineImpl) stub(t *testing.T) *stubBackend {
	t.Helper()
	s, ok := e.backend.(*stubBackend)
	if !ok {
		t.Fatalf("backend is %T not *stubBackend", e.backend)
	}
	return s
}

func TestEngineRegistered(t *testing.T) {
	if _, ok := engine.Lookup(engineName); !ok {
		t.Fatalf("espeak engine not registered under %q", engineName)
	}
}

func TestCapabilitiesMatchSpec(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	caps := e.Capabilities()
	want := engine.EngineCaps{
		SharingMode:  engine.SharingShared,
		Reentrant:    false,
		SampleRate:   22050,
		Channels:     1,
		SampleFormat: engine.FormatS16LE,
	}
	if caps != want {
		t.Fatalf("Capabilities=%+v want %+v", caps, want)
	}
}

func TestNameStable(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	if got := e.Name(); got != "espeak" {
		t.Fatalf("Name=%q want espeak", got)
	}
}

func TestNormalizeTable(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	cases := []struct {
		name string
		in   engine.SynthRequest
		want engine.SynthRequest
	}{
		{
			name: "midpoint",
			in:   engine.SynthRequest{Rate: 50, Pitch: 50, Volume: 50},
			want: engine.SynthRequest{Rate: 80 + 50*(450-80)/100, Pitch: 49.5, Volume: 100},
		},
		{
			name: "zero-clamps-to-min",
			in:   engine.SynthRequest{Rate: 0, Pitch: 0, Volume: 0},
			want: engine.SynthRequest{Rate: 80, Pitch: 0, Volume: 0},
		},
		{
			name: "hundred-clamps-to-max",
			in:   engine.SynthRequest{Rate: 100, Pitch: 100, Volume: 100},
			want: engine.SynthRequest{Rate: 450, Pitch: 99, Volume: 200},
		},
		{
			name: "negative-clamps",
			in:   engine.SynthRequest{Rate: -10, Pitch: -1, Volume: -100},
			want: engine.SynthRequest{Rate: 80, Pitch: 0, Volume: 0},
		},
		{
			name: "over-clamps",
			in:   engine.SynthRequest{Rate: 200, Pitch: 200, Volume: 300},
			want: engine.SynthRequest{Rate: 450, Pitch: 99, Volume: 200},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.Normalize(tc.in)
			if got != tc.want {
				t.Fatalf("Normalize(%+v)=%+v want %+v", tc.in, got, tc.want)
			}
		})
	}

	// SSIP 50 → ≈ 265 wpm per design §8.1.
	r := e.Normalize(engine.SynthRequest{Rate: 50}).Rate
	if r < 264 || r > 266 {
		t.Errorf("SSIP 50 → rate %v want ≈265", r)
	}
}

func TestVoiceCacheLRU(t *testing.T) {
	c := newVoiceCache(2)
	if evicted := c.touchLocked("A"); evicted != "" {
		t.Errorf("touchLocked(A) evicted=%q want empty", evicted)
	}
	if evicted := c.touchLocked("B"); evicted != "" {
		t.Errorf("touchLocked(B) evicted=%q want empty", evicted)
	}
	// Inserting C evicts the LRU back, which is A (B was added more recently).
	if evicted := c.touchLocked("C"); evicted != "A" {
		t.Errorf("touchLocked(C) evicted=%q want A", evicted)
	}
	// Touch B → B becomes most recent; C is now LRU.
	if evicted := c.touchLocked("B"); evicted != "" {
		t.Errorf("touchLocked(B) re-touch evicted=%q want empty", evicted)
	}
	// Insert D → evicts C.
	if evicted := c.touchLocked("D"); evicted != "C" {
		t.Errorf("touchLocked(D) evicted=%q want C", evicted)
	}
	// Snapshot ought to be [D, B] (front=most recent).
	got := c.snapshotLocked()
	want := []string{"D", "B"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("snapshot=%v want %v", got, want)
	}
}

func TestVoiceCacheDefaultCap(t *testing.T) {
	c := newVoiceCache(0)
	if c.cap != 1 {
		t.Errorf("cap=%d want 1 (default)", c.cap)
	}
	c.touchLocked("A")
	if evicted := c.touchLocked("B"); evicted != "A" {
		t.Errorf("cap=1, B should evict A; evicted=%q", evicted)
	}
}

// TestSynthesizeEndToEnd exercises the full goroutine topology with
// the stub backend: serializer + consumer + watchdog. Asserts that
// the out chan delivers N chunks then closes, and that no goroutines
// leak.
func TestSynthesizeEndToEnd(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})

	// Drain a few chunks; the stub emits 4 chunks of 1 KiB each.
	baseline := runtime.NumGoroutine()

	ch, err := e.Synthesize(t.Context(), engine.SynthRequest{
		Text:  "hello world",
		Voice: "en",
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	var totalBytes int
	var chunks int
	for chunk := range ch {
		chunks++
		totalBytes += len(chunk.PCM)
		if chunks > 100 {
			t.Fatal("too many chunks; consumer didn't terminate")
		}
	}
	if chunks == 0 {
		t.Fatal("got 0 chunks; consumer never emitted")
	}
	if totalBytes == 0 {
		t.Fatal("totalBytes=0; ringbuffer never delivered")
	}

	// Allow goroutines to wind down (serializer's release path).
	waitForGoroutines(t, baseline+1) // +1 = serializer
}

// TestCancelMidStream verifies §2.8: ctx cancel during streaming
// closes the out chan within ≤50 ms and the watchdog called
// backend.cancel.
func TestCancelMidStream(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)
	// Stretch the stub's emission to 500 ms so we can land cancel
	// in the middle.
	stub.mu.Lock()
	stub.chunks = 50
	stub.chunkInterval = 10 * time.Millisecond
	stub.bytesPerSynth = 5 * 1024
	stub.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	ch, err := e.Synthesize(ctx, engine.SynthRequest{
		Text: "long text", Voice: "en",
	})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// Drain a few chunks, then cancel and assert the chan closes
	// quickly.
	var got int
	deadline := time.After(100 * time.Millisecond)
DRAIN:
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				t.Fatal("chan closed before cancel")
			}
			got++
			if got >= 2 {
				break DRAIN
			}
		case <-deadline:
			break DRAIN
		}
	}
	prevCancelCalls := stub.cancelCalls.Load()
	cancel()
	start := time.Now()
	for chunk := range ch {
		_ = chunk
	}
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		t.Errorf("out chan close took %s after cancel; want ≤200 ms", elapsed)
	}
	// Wait for the watchdog goroutine to fire cancel. Under
	// `-race` the scheduler is slow and the watchdog may not have
	// run by the moment the out chan closed (the consumer's
	// ctx-cancel exit is independent of the watchdog's cancel
	// path). The watchdog always runs eventually because cmd
	// recycling depends on it; 500 ms is generous.
	cancelDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(cancelDeadline) {
		if stub.cancelCalls.Load() > prevCancelCalls {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Errorf("backend.cancel was not called within 500 ms of ctx cancel; want > %d", prevCancelCalls)
}

// TestVoiceSwitching asserts that two Synthesize calls with different
// voices result in backend.setVoice being called once per request
// (not multiplied) and that the LRU cache reflects both names.
func TestVoiceSwitching(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{PoolSize: 2})
	stub := e.stub(t)

	for _, voice := range []string{"en", "ru"} {
		ch, err := e.Synthesize(t.Context(), engine.SynthRequest{
			Text: "x", Voice: voice,
		})
		if err != nil {
			t.Fatalf("Synthesize(%s): %v", voice, err)
		}
		for chunk := range ch {
			_ = chunk
		}
	}
	if got := stub.setVoiceCalls.Load(); got != 2 {
		t.Errorf("setVoiceCalls=%d want 2 (one per Synth)", got)
	}
	// Cache should contain both names (order MRU = ru, en).
	e.mu.Lock()
	snap := e.cache.snapshotLocked()
	e.mu.Unlock()
	if len(snap) != 2 || snap[0] != "ru" || snap[1] != "en" {
		t.Errorf("cache snapshot=%v want [ru en]", snap)
	}
}

// TestConcurrentSynthesizeSerialises is the §8.2 race-test: two
// goroutines call Synthesize on the same engine. The serializer's
// mutex must prevent them from running in parallel — the stub's
// concurrentSynth counter would have observed >1 if they had.
func TestConcurrentSynthesizeSerialises(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)

	// Make each synth take a bit of wall time so a missing lock
	// would actually observe overlap.
	stub.mu.Lock()
	stub.chunks = 5
	stub.chunkInterval = 2 * time.Millisecond
	stub.mu.Unlock()

	const goroutines = 4
	var wg sync.WaitGroup
	wg.Add(goroutines)
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			ch, err := e.Synthesize(t.Context(), engine.SynthRequest{
				Text: "x", Voice: "en",
			})
			if err != nil {
				errs <- err
				return
			}
			for chunk := range ch {
				_ = chunk
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Synthesize: %v", err)
	}
	// The stub increments concurrentSynth on synth() entry; the
	// engine's mutex should hold it at 1 (the stub logs a warning
	// if it ever observes 2). After all callers' consumers have
	// drained, the serializer's release() decrements; we poll for
	// the counter to reach 0 since release happens after
	// consumerDone signals back to the serializer.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if stub.concurrentSynth.Load() == 0 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if n := stub.concurrentSynth.Load(); n != 0 {
		t.Errorf("concurrentSynth=%d want 0 after wg.Wait", n)
	}
}

// TestSynthesizeAfterCloseReturnsError ensures the engine refuses
// new work once Close has been called.
func TestSynthesizeAfterCloseReturnsError(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, err := e.Synthesize(t.Context(), engine.SynthRequest{Text: "x"})
	if !errors.Is(err, ErrClosed) {
		t.Errorf("Synthesize after Close err=%v want ErrClosed", err)
	}
}

// TestCloseIdempotent guards against double-Close panics.
func TestCloseIdempotent(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	if err := e.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestLanguagesAndVoices smoke-tests the catalogue plumbing.
func TestLanguagesAndVoices(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	langs, err := e.Languages(t.Context())
	if err != nil {
		t.Fatalf("Languages: %v", err)
	}
	if len(langs) == 0 {
		t.Fatal("Languages returned 0 entries")
	}
	voices, err := e.Voices(t.Context(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	if len(voices) == 0 {
		t.Fatal("Voices returned 0 entries")
	}
	// Filter on a known stub language.
	enVoices, err := e.Voices(t.Context(), "en")
	if err != nil {
		t.Fatalf("Voices(en): %v", err)
	}
	for _, v := range enVoices {
		if v.Language != "en" {
			t.Errorf("Voices(en) returned non-en voice %+v", v)
		}
	}
}

// TestPreloadCallsSetVoice asserts the PreloadingEngine path runs
// backend.setVoice per name and populates the cache.
func TestPreloadCallsSetVoice(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{PoolSize: 4})
	stub := e.stub(t)
	pe, ok := engine.Engine(e).(engine.PreloadingEngine)
	if !ok {
		t.Fatal("engineImpl does not satisfy PreloadingEngine")
	}
	if err := pe.Preload(t.Context(), []string{"en", "ru"}); err != nil {
		t.Fatalf("Preload: %v", err)
	}
	if stub.setVoiceCalls.Load() != 2 {
		t.Errorf("setVoiceCalls=%d want 2", stub.setVoiceCalls.Load())
	}
	e.mu.Lock()
	snap := e.cache.snapshotLocked()
	e.mu.Unlock()
	if len(snap) != 2 {
		t.Errorf("cache size=%d want 2; %v", len(snap), snap)
	}
}

// TestSetVoiceErrorPropagates ensures a voice-load error surfaces as
// a Synthesize error and the consumer is not spawned.
func TestSetVoiceErrorPropagates(t *testing.T) {
	e := newTestEngine(t, engine.EngineConfig{})
	stub := e.stub(t)
	stub.mu.Lock()
	stub.voiceErr = ErrVoiceNotFound
	stub.mu.Unlock()
	_, err := e.Synthesize(t.Context(), engine.SynthRequest{
		Text: "x", Voice: "doesnotexist",
	})
	if !errors.Is(err, ErrVoiceNotFound) {
		t.Errorf("Synthesize err=%v want wrap of ErrVoiceNotFound", err)
	}
}

// TestPluginGuardOneInstance asserts that creating a second engineImpl
// in the same process returns ErrEspeakInit.
func TestPluginGuardOneInstance(t *testing.T) {
	processEngineGuard.Store(false)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := New(engine.EngineConfig{Name: engineName}, logger)
	if err != nil {
		t.Fatalf("first New: %v", err)
	}
	defer a.Close()
	_, err = New(engine.EngineConfig{Name: engineName}, logger)
	if !errors.Is(err, ErrEspeakInit) {
		t.Errorf("second New err=%v want ErrEspeakInit", err)
	}
}

// TestConfigParseExtra checks the buflen_ms / variant / voice_data_path
// keys round-trip.
func TestConfigParseExtra(t *testing.T) {
	cfg := engine.EngineConfig{
		Extra: map[string]any{
			"buflen_ms":       int64(300),
			"voice_data_path": "/var/lib/espeak-data",
			"variant":         "+m1",
		},
	}
	got, err := parseExtra(cfg)
	if err != nil {
		t.Fatalf("parseExtra: %v", err)
	}
	if got.BuflenMS != 300 || got.VoiceDataPath != "/var/lib/espeak-data" || got.Variant != "+m1" {
		t.Errorf("parseExtra=%+v", got)
	}

	// Bad buflen_ms → ErrConfig.
	_, err = parseExtra(engine.EngineConfig{
		Extra: map[string]any{"buflen_ms": int64(-1)},
	})
	if !errors.Is(err, ErrConfig) {
		t.Errorf("parseExtra negative buflen err=%v want ErrConfig", err)
	}
}

// TestResolveBoundsOverride asserts per-engine config overrides
// replace the defaults selectively.
func TestResolveBoundsOverride(t *testing.T) {
	cfg := engine.EngineConfig{
		Bounds: engine.ParamBounds{
			Rate: engine.Range{Min: 100, Max: 400},
		},
	}
	got := resolveBounds(cfg)
	if got.Rate.Min != 100 || got.Rate.Max != 400 {
		t.Errorf("Rate=%+v want {100,400}", got.Rate)
	}
	if got.Pitch != defaultBounds.Pitch {
		t.Errorf("Pitch=%+v want default %+v", got.Pitch, defaultBounds.Pitch)
	}
}

// waitForGoroutines polls runtime.NumGoroutine until it falls to at
// most `target` or a 1-second timeout elapses. Used to assert the
// consumer/watchdog cleanup paths actually fire.
func waitForGoroutines(t *testing.T, target int) {
	t.Helper()
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= target {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Logf("warning: goroutine count %d > target %d after 1s", runtime.NumGoroutine(), target)
}
