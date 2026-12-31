//go:build linux && espeak_real && cgo

package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	"voicego/pkg/sdk/engine/enginetest"
)

// realVoiceDataPath returns the parent directory containing espeak-data for
// the native espeak tests. ESPEAK_TEST_VOICE_DATA_PATH overrides host lookup so
// CI can point the suite at the extracted data asset.
func realVoiceDataPath(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("ESPEAK_TEST_VOICE_DATA_PATH"); p != "" {
		return p
	}
	for _, p := range []string{
		"/usr/lib/x86_64-linux-gnu",
		"/usr/lib/aarch64-linux-gnu",
		"/usr/share",
	} {
		if st, err := os.Stat(filepath.Join(p, "espeak-data")); err == nil && st.IsDir() {
			return p
		}
	}
	t.Skip("classic espeak-data not found; set ESPEAK_TEST_VOICE_DATA_PATH to the parent of espeak-data")
	return ""
}

func newRealTestEngine(t *testing.T) *espeakEngine {
	t.Helper()
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.voiceDataPath = realVoiceDataPath(t)
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init real espeak engine: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = e.Shutdown(ctx)
	})
	return e
}

func TestEngineConformance(t *testing.T) {
	enginetest.CheckEngine(t, newRealTestEngine(t))
}

type realSink struct {
	start       time.Time
	firstAtNS   atomic.Int64
	gotFirstFlg atomic.Bool

	mu       sync.Mutex
	pcmBytes int
	pcmCalls int
	marks    []string
	rate     uint32
}

func (s *realSink) WritePCM(pcm []byte, rate, _ uint32, _ enginev1.PCMFormat) error {
	if s.gotFirstFlg.CompareAndSwap(false, true) {
		s.firstAtNS.Store(int64(time.Since(s.start)))
	}
	s.mu.Lock()
	s.pcmBytes += len(pcm)
	s.pcmCalls++
	s.rate = rate
	s.mu.Unlock()
	return nil
}

func (s *realSink) Mark(name string) error {
	s.mu.Lock()
	s.marks = append(s.marks, name)
	s.mu.Unlock()
	return nil
}

func (s *realSink) Progress(uint32) error { return nil }

func (s *realSink) totalBytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pcmBytes
}

func (s *realSink) markNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.marks))
	copy(out, s.marks)
	return out
}

func (s *realSink) firstAt() time.Duration { return time.Duration(s.firstAtNS.Load()) }

func realVoiceNames(vs []*enginev1.Voice) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.GetName())
	}
	return out
}

func TestReal_Catalogue(t *testing.T) {
	e := newRealTestEngine(t)
	if e.sampleRate != 22050 {
		t.Errorf("native rate = %d, want 22050", e.sampleRate)
	}
	langs := e.catalog.listLanguages()
	voices := e.catalog.listVoices("")
	if len(langs) == 0 || len(voices) == 0 {
		t.Fatalf("empty catalogue: %d languages, %d voices", len(langs), len(voices))
	}
	if !e.catalog.hasLanguage("en") {
		t.Error("expected wire language 'en'")
	}
	foundDefault := false
	for _, v := range e.catalog.listVoices("en") {
		if v.GetName() == "default" {
			foundDefault = true
		}
	}
	if !foundDefault {
		t.Errorf("expected classic en voice 'default', got %v", realVoiceNames(e.catalog.listVoices("en")))
	}
	foundRussian := false
	for _, v := range e.catalog.listVoices("ru") {
		if v.GetName() == "russian" {
			foundRussian = true
		}
	}
	if !foundRussian {
		t.Errorf("expected classic ru voice 'russian', got %v", realVoiceNames(e.catalog.listVoices("ru")))
	}
	t.Logf("real classic catalogue: %d languages, %d voices", len(langs), len(voices))
}

func TestReal_FirstChunkTiming(t *testing.T) {
	e := newRealTestEngine(t)
	const runs = 5
	firstChunks := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		sink := &realSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog",
			Voice:       "default",
			UtteranceId: "real-timing",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirstFlg.Load() || sink.totalBytes() == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		fc := sink.firstAt()
		firstChunks = append(firstChunks, fc)
		t.Logf("run %d: first-chunk=%s totalPCM=%d bytes", i, fc, sink.totalBytes())
		if fc > 200*time.Millisecond {
			t.Errorf("run %d first-chunk %s exceeds 200ms guard", i, fc)
		}
	}
	sorted := append([]time.Duration(nil), firstChunks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	t.Logf("real classic first-chunk over %d runs: median=%s max=%s min=%s",
		runs, sorted[len(sorted)/2], sorted[len(sorted)-1], sorted[0])
}

func TestReal_Params(t *testing.T) {
	e := newRealTestEngine(t)
	for _, tc := range []struct {
		name string
		req  enginev1.SynthRequest
	}{
		{"min", enginev1.SynthRequest{Rate: -100, Pitch: -100, Volume: -100, PitchRange: -100}},
		{"default", enginev1.SynthRequest{}},
		{"max", enginev1.SynthRequest{Rate: 100, Pitch: 100, Volume: 100, PitchRange: 100}},
		{"punctuation-all-capitals-spell", enginev1.SynthRequest{
			Text: "Hello, WORLD! Test.", Punctuation: "all", CapLetRecogn: "spell",
		}},
		{"punctuation-some-capitals-icon", enginev1.SynthRequest{
			Text: "Hello, WORLD! Test.", Punctuation: "some", CapLetRecogn: "icon",
		}},
		{"voice-type", enginev1.SynthRequest{
			Text: "voice type test", VoiceType: "female1", Language: "en",
		}},
		{"spelling", enginev1.SynthRequest{
			Text: "abc", Spelling: true,
		}},
		{"char-kind", enginev1.SynthRequest{
			Text: "A", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_CHAR,
		}},
	} {
		req := tc.req
		if req.Text == "" {
			req.Text = "parameter test"
		}
		if req.Voice == "" && req.VoiceType == "" {
			req.Voice = "default"
		}
		req.UtteranceId = "real-params-" + tc.name
		sink := &realSink{start: time.Now()}
		if err := e.Synthesize(context.Background(), &req, sink); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if sink.totalBytes() == 0 {
			t.Errorf("%s: no PCM", tc.name)
		}
		if sink.rate != 22050 {
			t.Errorf("%s: rate = %d, want 22050", tc.name, sink.rate)
		}
	}
}

func TestReal_IndexMark(t *testing.T) {
	e := newRealTestEngine(t)
	sink := &realSink{start: time.Now()}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        `hello <mark name="m1"/> world <mark name="m2"/> end`,
		Voice:       "default",
		Ssml:        true,
		UtteranceId: "real-mark",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	got := sink.markNames()
	if len(got) < 2 {
		t.Errorf("expected >=2 index marks, got %v", got)
	}
	if len(got) >= 1 && got[0] != "m1" {
		t.Errorf("first mark = %q, want m1", got[0])
	}
}

func TestReal_CancelThenSpeak(t *testing.T) {
	e := newRealTestEngine(t)
	if ok, err := e.Cancel(context.Background(), "unknown-utterance"); err != nil || ok {
		t.Fatalf("Cancel(unknown) = %v, %v; want false, nil", ok, err)
	}
	if ok, err := e.Cancel(context.Background(), ""); err != nil || ok {
		t.Fatalf("Cancel(empty) = %v, %v; want false, nil", ok, err)
	}
	const longText = "the quick brown fox jumps over the lazy dog several times in succession and then keeps going with more words"
	const iterations = 3
	for i := 0; i < iterations; i++ {
		sinkN := &realSink{start: time.Now()}
		ctxN, cancelN := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = e.Synthesize(ctxN, &enginev1.SynthRequest{
				Text: longText, Voice: "default", UtteranceId: "cancel-victim",
			}, sinkN)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for !sinkN.gotFirstFlg.Load() {
			select {
			case <-done:
				cancelN()
				t.Fatalf("iter %d: utterance finished before cancel", i)
			default:
			}
			if time.Now().After(deadline) {
				cancelN()
				<-done
				t.Fatalf("iter %d: no first chunk within 5s", i)
			}
			time.Sleep(200 * time.Microsecond)
		}
		if ok, err := e.Cancel(context.Background(), "cancel-victim"); err != nil {
			cancelN()
			<-done
			t.Fatalf("iter %d: Cancel: %v", i, err)
		} else if !ok {
			// The utterance may have finished right before Cancel; that is a
			// valid race only if Synthesize is already done.
			select {
			case <-done:
			default:
				cancelN()
				<-done
				t.Fatalf("iter %d: in-flight Cancel returned accepted=false", i)
			}
		}
		if ok, _ := e.Cancel(context.Background(), "cancel-victim"); ok {
			t.Errorf("iter %d: second Cancel accepted", i)
		}
		cancelN()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("iter %d: cancelled Synthesize did not return", i)
		}

		sinkNext := &realSink{start: time.Now()}
		if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "next phrase", Voice: "default", UtteranceId: "next-after-cancel",
		}, sinkNext); err != nil {
			t.Fatalf("iter %d: Synthesize after cancel: %v", i, err)
		}
		if sinkNext.totalBytes() == 0 {
			t.Fatalf("iter %d: no PCM after cancel", i)
		}
	}
}

type wedgeSink struct {
	release chan struct{}
	mu      sync.Mutex
	pcm     int
}

func (s *wedgeSink) WritePCM(pcm []byte, _, _ uint32, _ enginev1.PCMFormat) error {
	<-s.release
	s.mu.Lock()
	s.pcm += len(pcm)
	s.mu.Unlock()
	return nil
}
func (s *wedgeSink) Mark(string) error     { return nil }
func (s *wedgeSink) Progress(uint32) error { return nil }

func TestReal_ConsumerExit_NoWedge(t *testing.T) {
	e := newRealTestEngine(t)
	sink := &wedgeSink{release: make(chan struct{})}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- e.Synthesize(ctx1, &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog and then some more long text to fill the ringbuffer up to the brim so the producer parks waiting on the consumer to drain",
			Voice:       "default",
			UtteranceId: "wedge-test",
		}, sink)
	}()
	time.Sleep(300 * time.Millisecond)
	cancel1()
	go func() {
		for {
			select {
			case sink.release <- struct{}{}:
			case <-time.After(5 * time.Second):
				return
			}
		}
	}()
	select {
	case <-done1:
	case <-time.After(15 * time.Second):
		t.Fatal("first Synthesize never returned after context cancel")
	}
	sink2 := &realSink{start: time.Now()}
	done2 := make(chan error, 1)
	go func() {
		done2 <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "post wedge clean cycle", Voice: "default", UtteranceId: "post-wedge",
		}, sink2)
	}()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("post-wedge Synthesize: %v", err)
		}
		if sink2.totalBytes() == 0 {
			t.Fatal("post-wedge Synthesize produced no PCM")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("post-wedge Synthesize never returned")
	}
}

func TestReal_CancelStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("cancel storm skipped in -short")
	}
	e := newRealTestEngine(t)
	rotation := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, lang := range []string{"en", "fr", "ru", "de", "es"} {
		for _, v := range e.catalog.listVoices(lang) {
			if v.GetName() != "" && !seen[v.GetName()] {
				seen[v.GetName()] = true
				rotation = append(rotation, v.GetName())
				break
			}
		}
	}
	if len(rotation) == 0 {
		rotation = []string{"default"}
	}
	for i := 0; i < 20; i++ {
		voice := rotation[i%len(rotation)]
		ctx, cancel := context.WithCancel(context.Background())
		sink := &realSink{start: time.Now()}
		done := make(chan error, 1)
		go func() {
			done <- e.Synthesize(ctx, &enginev1.SynthRequest{
				Text:        "sustained cancel storm utterance with enough words to remain in flight",
				Voice:       voice,
				UtteranceId: "storm-" + voice,
			}, sink)
		}()
		time.Sleep(2 * time.Millisecond)
		if ok, _ := e.Cancel(context.Background(), "storm-"+voice); !ok {
			// Utterance may already have finished; cancel ctx anyway.
			cancel()
		} else {
			cancel()
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("cycle %d: Synthesize did not return after cancel", i)
		}
		sinkOK := &realSink{start: time.Now()}
		if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "post storm", Voice: "default", UtteranceId: "storm-after",
		}, sinkOK); err != nil {
			t.Fatalf("cycle %d: post-storm Synthesize: %v", i, err)
		}
		if sinkOK.totalBytes() == 0 {
			t.Fatalf("cycle %d: no PCM after cancel", i)
		}
	}
}
