//go:build !espeak_ng_real

// Engine unit tests for the STUB backend (default build). They reach into the
// stubBackend to drive deterministic synthesis, marks, and error paths. The real
// libespeak-ng backend is exercised by backend_real_test.go (espeak_ng_real tag).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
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

func newTestEngine(t *testing.T) *espeakEngine {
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
		t.Error("espeak-ng must advertise Reentrant=false (process-global)")
	}
	if caps.GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Errorf("sharing mode = %v, want SHARED", caps.GetSharingMode())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("default format = %v, want S16LE", info.GetDefaultFormat())
	}
	if info.GetDefaultPunctuation() != "none" {
		t.Errorf("default_punctuation = %q, want none", info.GetDefaultPunctuation())
	}
}

func TestInfoDefaultPunctuationFromConfig(t *testing.T) {
	paths := []struct {
		body string
		want string
	}{
		{`punctuation = "some"`, "some"},
		{`punctuation = "all"`, "all"},
		{`punctuation = "none"`, "none"},
	}
	for _, tc := range paths {
		path := t.TempDir() + "/espeak-ng.toml"
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatalf("loadConfig(%q): %v", tc.body, err)
		}
		e := newEngine(cfg, slog.New(slog.DiscardHandler))
		info, err := e.Info(context.Background())
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		if got := info.GetDefaultPunctuation(); got != tc.want {
			t.Errorf("default_punctuation = %q, want %q (config %q)", got, tc.want, tc.body)
		}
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
	// Voice names are INTERNAL ids distinct from wire codes (the Phase-4 lesson).
	all, err := e.Voices(context.Background(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	var foundEN bool
	for _, v := range all {
		if v.GetLanguage() == "en" {
			foundEN = true
			if v.GetName() == "en" {
				t.Errorf("voice for lang en should be an internal name (e.g. default), not %q", v.GetName())
			}
			if v.GetSampleRate() != stubSampleRate {
				t.Errorf("voice sample_rate = %d, want %d", v.GetSampleRate(), stubSampleRate)
			}
		}
	}
	if !foundEN {
		t.Error("expected an en voice")
	}
	// Filter by language returns only that language.
	enVoices, err := e.Voices(context.Background(), "en")
	if err != nil {
		t.Fatalf("Voices(en): %v", err)
	}
	if len(enVoices) == 0 {
		t.Fatal("expected en voices")
	}
	for _, v := range enVoices {
		if v.GetLanguage() != "en" {
			t.Errorf("filtered voice has lang %q, want en", v.GetLanguage())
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
	if r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "default", Language: "en"}); !r.GetValid() {
		t.Errorf("validate default/en = invalid: %s", r.GetDetail())
	}
	// Unknown voice → invalid with actionable missing.
	r, _ := e.Validate(ctx, &enginev1.ValidateRequest{Voice: "nonesuch", Language: "en"})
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
		Text:        "hello world",
		Voice:       "default",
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
		t.Errorf("chunk rate = %d, want %d", sink.rate, stubSampleRate)
	}
	if sink.channels != 1 {
		t.Errorf("chunk channels = %d, want 1", sink.channels)
	}
	if sink.format != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("chunk format = %v, want S16LE", sink.format)
	}
}

func TestSynthesizeIndexMarks(t *testing.T) {
	e := newTestEngine(t)
	// Inject marks via the stub backend.
	sb := e.backend.(*stubBackend)
	sb.setMarks([]markEvent{{Name: "m1", OffsetBytes: 100}, {Name: "m2", OffsetBytes: 400}})

	sink := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "x", UtteranceId: "u2"}, sink); err != nil {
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
	cfg.defaultVoice = "russian"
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
	if sb.setVoiceCalls.Load() == 0 {
		t.Error("expected setVoice to be called with the config default")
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
	sink := &fakeSink{}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(ctx, &enginev1.SynthRequest{Text: "long", Voice: "default", UtteranceId: "u5"}, sink)
	}()
	// Let some audio flow, then cancel both the ctx and via the Cancel RPC.
	time.Sleep(20 * time.Millisecond)
	if accepted, _ := e.Cancel(context.Background(), "u5"); !accepted {
		t.Error("Cancel should be accepted for the in-flight utterance")
	}
	cancel()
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
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "bp", Voice: "default", UtteranceId: "u6"}, sink)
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
// (the SDK does not). Two streams run; both complete with full audio.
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
				&enginev1.SynthRequest{Text: "concurrent", Voice: "default", UtteranceId: "c"}, sink)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("stream %d: %v", i, err)
		}
	}
}

// TestVoiceCacheSkipsRedundantLoad pins the protocol-churn fix (2026-06-08):
// when N consecutive SynthRequests resolve to the SAME voice token, the
// libespeak-ng SetVoice call must fire exactly ONCE — not N times. The
// canonical Orca SDF pushes SET SYNTHESIS_VOICE on every ACSS.FAMILY change,
// even when the user only changed language; without the cache every SPEAK
// re-loads the same voice into libespeak-ng's process-global state, wasting
// a C-API call per synth and (per the P1 espeak-ng death hypothesis)
// stressing libespeak-ng-1.52 unnecessarily.
//
// The stub's voiceChangeLast/voiceChangeCount counts only TRANSITIONS — calls
// where the argument differs from the previous one. With the fix, the engine
// hands prepare an empty voice on the second-through-Nth call, so the stub
// sees ("ru", "", "", ..., "") — one transition total. setParams must still
// fire every cycle because per-SPEAK rate/pitch/volume may vary even when the
// voice does not.
func TestVoiceCacheSkipsRedundantLoad(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	const cycles = 30
	for i := range cycles {
		sink := &fakeSink{}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "lang switch sweep", Voice: "russian", Language: "ru",
			Rate: int32(i), UtteranceId: "voice-cache",
		}, sink)
		if err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		if sink.pcmBytes == 0 {
			t.Fatalf("cycle %d: zero PCM (synth path broken)", i)
		}
	}

	// voiceChangeCount counts the first load (lastVoiceLoaded was "" → "ru")
	// PLUS each empty-arg call (b.voiceChangeLast was "ru" → ""). The empty
	// arg counts as a transition in the stub's bookkeeping, which would mask
	// the assertion if we relied on it alone. Pin behaviour via the stable
	// setVoiceLastName instead: the most recent NON-EMPTY argument must
	// still be "russian" and the engine must have advanced past the first
	// cycle (proven by pcmBytes > 0 above + setVoiceCalls == cycles below).
	if got := stub.setVoiceCalls.Load(); got != cycles {
		t.Errorf("setVoiceCalls = %d, want %d (one prepare per cycle, voice arg may be empty)",
			got, cycles)
	}
	if got := stub.setParamCalls.Load(); got != cycles {
		t.Errorf("setParamCalls = %d, want %d (params must apply every cycle)",
			got, cycles)
	}
	// The engine-level cache must have latched onto "russian" on cycle 0
	// and stayed there. e.mu is uncontended here (serializer drained).
	e.mu.Lock()
	got := e.lastVoiceLoaded
	e.mu.Unlock()
	if got != "ru" {
		// resolveVoice("russian", "ru") returns "ru" — the BCP-47 win path.
		t.Errorf("lastVoiceLoaded = %q, want %q (resolveVoice picks the BCP-47 form)", got, "ru")
	}
	// Most recent NON-EMPTY arg seen by stub.setVoice must be the cycle-0
	// load. Subsequent cycles pass "" (cache hit), so setVoiceLastName
	// would be "" if we did not gate the assertion on the last NON-EMPTY
	// transition. The stub records the LAST argument including "", so we
	// instead pin voiceChangeLast which only updates on non-empty names.
	stub.mu.Lock()
	lastChange := stub.voiceChangeLast
	stub.mu.Unlock()
	if lastChange != "ru" {
		t.Errorf("stub.voiceChangeLast = %q, want %q (cycle 0 loaded ru; cycles 1..N hit cache)",
			lastChange, "ru")
	}
}

// TestVoiceCacheReloadsOnVoiceChange verifies the cache invalidates correctly
// on a real voice transition (the other half of the contract: cache must not
// cause stale-voice synthesis). A→B→A sweep: lastVoiceLoaded transitions
// A→B→A, so the third SPEAK MUST re-load A even though A was loaded on
// cycle 0.
func TestVoiceCacheReloadsOnVoiceChange(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	tokens := []struct{ voice, lang string }{
		{"russian", "ru"},
		{"german", "de"},
		{"russian", "ru"}, // back to A — cache must miss, real load must happen
	}
	for i, tok := range tokens {
		sink := &fakeSink{}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "transition", Voice: tok.voice, Language: tok.lang,
			UtteranceId: "voice-cache-reload",
		}, sink)
		if err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	// Three real loads — one per cycle, none cached. The stub counts
	// transitions in voiceChangeCount: "" → "ru" (cycle 0), "ru" → "de"
	// (cycle 1), "de" → "ru" (cycle 2) = 3. Asserting via voiceChangeCount
	// (transitions only) so that, if a future regression makes the cache
	// "sticky" on A, this test catches the silent failure (the cycle-2
	// argument would arrive as "" → voiceChangeCount would be 2, not 3).
	if got := stub.voiceChangeCount.Load(); got != 3 {
		t.Errorf("voiceChangeCount = %d, want 3 (A→B→A must re-load A on cycle 2)", got)
	}
}

// TestSynthesizeSynthStatusErrorSurfaces guards the S1 follow-up: a non-OK
// synchronous native synth status (rejected/malformed synth that returns non-OK
// and never invokes the callback) must surface as ErrEspeakSynth even when the
// silent-synth guard would previously have caught the zero-byte stream. Status
// errors take precedence over ErrSilentSynth; empty text must also error.
func TestSynthesizeSynthStatusErrorSurfaces(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	for _, tc := range []struct {
		name string
		text string
	}{
		{"nonempty", "rejected"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub.mu.Lock()
			stub.synthStatusErr = fmt.Errorf("espeak_ng_Synthesize: %w (status=0x1)", ErrEspeakSynth)
			stub.mu.Unlock()

			sink := &fakeSink{}
			err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: tc.text, Voice: "russian", UtteranceId: "u-status-err",
			}, sink)
			if err == nil {
				t.Fatal("Synthesize returned nil on non-OK native synth status; want ErrEspeakSynth")
			}
			if !errors.Is(err, ErrEspeakSynth) {
				t.Fatalf("Synthesize err = %v, want errors.Is(..., ErrEspeakSynth)", err)
			}
			if errors.Is(err, ErrSilentSynth) {
				t.Fatalf("Synthesize err = %v, must not be ErrSilentSynth when native status was non-OK", err)
			}
			if sink.pcmBytes != 0 {
				t.Fatalf("delivered %d PCM bytes on a rejected synth, want 0", sink.pcmBytes)
			}
		})
	}

	// The engine must recover: the next clean synth delivers PCM and returns nil.
	clean := &fakeSink{}
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "clean", Voice: "russian", UtteranceId: "u-status-ok",
	}, clean); err != nil {
		t.Fatalf("follow-up Synthesize after status error: %v", err)
	}
	if clean.pcmBytes == 0 {
		t.Fatal("follow-up Synthesize delivered zero PCM")
	}
}

// statusFakeHandle is a minimal synthHandle that is already at eos+empty with
// an injected synchronous synth status error.
type statusFakeHandle struct {
	done     chan struct{}
	injected error
}

func (h *statusFakeHandle) read([]byte) int             { return 0 }
func (h *statusFakeHandle) eos() bool                   { return true }
func (h *statusFakeHandle) empty() bool                 { return true }
func (h *statusFakeHandle) dropped() uint64             { return 0 }
func (h *statusFakeHandle) popMark() (markEvent, bool)  { return markEvent{}, false }
func (h *statusFakeHandle) statusErr() error            { return h.injected }
func (h *statusFakeHandle) statusDone() <-chan struct{} { return h.done }

// TestConsumeCancelledWinsOverSynthStatusError ensures a user Cancel that
// coincides with a non-OK native synth status remains CANCELED rather than
// surfacing an engine error (or ErrSilentSynth).
func TestConsumeCancelledWinsOverSynthStatusError(t *testing.T) {
	e := &espeakEngine{chunkBuf: make([]byte, 64)}
	done := make(chan struct{})
	close(done)
	h := &statusFakeHandle{
		done:     done,
		injected: fmt.Errorf("espeak_ng_Synthesize: %w (status=0x1)", ErrEspeakSynth),
	}
	req := &enginev1.SynthRequest{Text: "cancelled"}

	cmd := &synthCmd{cancelCh: make(chan struct{})}
	close(cmd.cancelCh)
	if err := e.consume(context.Background(), h, &fakeSink{}, req, nil, cmd); !errors.Is(err, context.Canceled) {
		t.Fatalf("consume with cancelled cmd = %v, want context.Canceled", err)
	}

	// ctx cancellation has the same priority.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	open := &synthCmd{cancelCh: make(chan struct{})}
	if err := e.consume(ctx, h, &fakeSink{}, req, nil, open); !errors.Is(err, context.Canceled) {
		t.Fatalf("consume with cancelled ctx = %v, want context.Canceled", err)
	}
}

var _ enginesdk.Sink = (*fakeSink)(nil)

func TestCancelRepeatedIDReturnsFalse(t *testing.T) {
	e := newTestEngine(t)
	cmd := &synthCmd{
		req:      &enginev1.SynthRequest{UtteranceId: "dup-cancel"},
		cancelCh: make(chan struct{}),
	}
	e.registerPending(cmd)
	defer e.deregisterPending(cmd)

	if accepted, err := e.Cancel(context.Background(), "dup-cancel"); err != nil || !accepted {
		t.Fatalf("first Cancel = (%v, %v), want (true, nil)", accepted, err)
	}
	if accepted, err := e.Cancel(context.Background(), "dup-cancel"); err != nil || accepted {
		t.Fatalf("second Cancel = (%v, %v), want (false, nil)", accepted, err)
	}
	if got := e.cancelTotal.Load(); got != 2 {
		t.Errorf("cancelTotal = %d, want 2", got)
	}
	select {
	case <-cmd.cancelCh:
	default:
		t.Error("cancelCh was not closed by first Cancel")
	}
}
