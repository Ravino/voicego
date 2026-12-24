//go:build piper_streaming_real

package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// realLongText is a single sentence without internal punctuation so piper's
// windowed decoder must span multiple windows and the engine must emit many
// 20 ms PCM slices.
const realLongText = "The quick brown fox jumps over the lazy dog while the streaming engine keeps synthesizing a long sentence without any internal punctuation so the decoder must split it into overlapping windows and emit audio chunks with cancellation and backpressure support all the way to the end of the utterance and beyond"

// realBundleDir returns a clean split streaming bundle for the real-tag ADR
// tests. It honours PIPER_STREAMING_REAL_BUNDLE (direct bundle directory) and
// falls back to the reviewer-built bundle under the repository's build tree.
func realBundleDir(t *testing.T) string {
	t.Helper()
	check := func(dir string) bool {
		if dir == "" {
			return false
		}
		_, err := os.Stat(filepath.Join(dir, "split.json"))
		return err == nil
	}
	if dir := os.Getenv("PIPER_STREAMING_REAL_BUNDLE"); check(dir) {
		return dir
	}
	_, file, _, ok := runtime.Caller(0)
	if ok {
		root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
		for _, rel := range []string{
			filepath.Join("build", "reviewer", "real-model", "piper-streaming-en_US-amy-low"),
			filepath.Join("build", "piper-streaming-model", "piper-streaming-en_US-amy-low"),
		} {
			dir := filepath.Join(root, rel)
			if check(dir) {
				return dir
			}
		}
	}
	t.Skip("no piper-streaming split bundle found; set PIPER_STREAMING_REAL_BUNDLE to a bundle directory")
	return ""
}

func openRealHandleForTest(t *testing.T, deterministic bool, threads int) (*realHandle, voiceBundle) {
	t.Helper()
	dir := realBundleDir(t)
	b, err := loadVoiceBundle(dir)
	if err != nil {
		t.Fatalf("loadVoiceBundle(%q): %v", dir, err)
	}
	if deterministic {
		sc := *b.Sidecar
		sc.Inference.NoiseScale = 0
		sc.Inference.NoiseW = 0
		b.Sidecar = &sc
	}
	h, err := defaultBackendCtor(quietLogger()).open(openSpec{
		VoiceName:   b.Name,
		EncoderPath: b.EncoderPath,
		DecoderPath: b.DecoderPath,
		TokensPath:  b.TokensPath,
		SidecarPath: b.SidecarPath,
		SplitPath:   b.SplitPath,
		DataDir:     b.DataDir,
		NumThreads:  threads,
		Sidecar:     b.Sidecar,
		Split:       b.Split,
	})
	if err != nil {
		t.Fatalf("open real voice %s: %v", b.Name, err)
	}
	t.Cleanup(h.close)
	rh, ok := h.(*realHandle)
	if !ok {
		t.Fatalf("real backend returned %T, want *realHandle", h)
	}
	return rh, b
}

func realSpeechIDs(t *testing.T, h *realHandle, text string) []int64 {
	t.Helper()
	clauses, err := espeakPhonemize(h.espeakVoice, text, h.dataDir)
	if err != nil {
		t.Fatalf("espeakPhonemize(%q): %v", text, err)
	}
	sentences, err := phonemizeSentences(clauses, h.phonemeIDMap)
	if err != nil {
		t.Fatalf("phonemizeSentences: %v", err)
	}
	if len(sentences) != 1 {
		t.Fatalf("text %q yielded %d sentences, want 1", text, len(sentences))
	}
	if len(sentences[0]) <= 2 {
		t.Fatalf("text %q yielded only %d phoneme IDs", text, len(sentences[0]))
	}
	return sentences[0]
}

func realMaxAbsDiff(a, b []float32) float64 {
	if len(a) != len(b) {
		return math.Inf(1)
	}
	var max float64
	for i := range a {
		d := math.Abs(float64(a[i] - b[i]))
		if d > max {
			max = d
		}
	}
	return max
}

// TestReal_DecodeLengthScalesWithInput guards the critical encoder
// input_lengths regression (len_val=1 produced ~4608 samples for both a short
// phrase and a 79-word sentence). It verifies decoded sample counts match the
// encoder frame count times the model hop length, scale with the input, and
// are deterministic with zero noise.
func TestReal_DecodeLengthScalesWithInput(t *testing.T) {
	h, _ := openRealHandleForTest(t, true, 2)
	scales := [3]float32{h.noiseScale, h.lengthScale, h.noiseW}

	measure := func(text string, keep bool) ([]float32, int, int) {
		var samples []float32
		total := 0
		err := h.generate(context.Background(), text, 1, func(s []float32) bool {
			total += len(s)
			if keep {
				samples = append(samples, s...)
			}
			return true
		})
		if err != nil {
			t.Fatalf("generate(%q): %v", text, err)
		}
		ids := realSpeechIDs(t, h, text)
		z, err := h.encoder.runEncoder(ids, scales)
		if err != nil {
			t.Fatalf("runEncoder(%q): %v", text, err)
		}
		defer z.free()
		if z.rank() != 3 {
			t.Fatalf("encoder z rank = %d, want 3", z.rank())
		}
		return samples, total, int(z.dim(2))
	}

	short1, shortTotal, shortFrames := measure("Hello world.", true)
	short2, _, _ := measure("Hello world.", true)
	if shortTotal != len(short1) {
		t.Fatalf("short emitted %d samples but accumulated %d", shortTotal, len(short1))
	}
	if len(short1) != len(short2) {
		t.Fatalf("short decode length not deterministic: %d vs %d samples", len(short1), len(short2))
	}
	if diff := realMaxAbsDiff(short1, short2); diff > 1e-6 {
		t.Fatalf("short decode not deterministic: max abs diff %g", diff)
	}
	if len(short1) != shortFrames*hopLength {
		t.Fatalf("short samples = %d, want encoder frames %d * hop %d = %d",
			len(short1), shortFrames, hopLength, shortFrames*hopLength)
	}
	if len(short1)%hopLength != 0 {
		t.Fatalf("short samples %d not a multiple of hopLength %d", len(short1), hopLength)
	}
	if shortFrames < 30 || shortFrames > 500 {
		t.Fatalf("short phrase encoded to implausible %d frames", shortFrames)
	}

	_, longTotal, longFrames := measure(realLongText, false)
	if longTotal != longFrames*hopLength {
		t.Fatalf("long samples = %d, want encoder frames %d * hop %d = %d",
			longTotal, longFrames, hopLength, longFrames*hopLength)
	}
	if longTotal%hopLength != 0 {
		t.Fatalf("long samples %d not a multiple of hopLength %d", longTotal, hopLength)
	}
	if longFrames < 200 || longFrames > 5000 {
		t.Fatalf("long sentence encoded to implausible %d frames", longFrames)
	}
	if longFrames <= shortFrames*2 {
		t.Fatalf("long frames %d did not scale beyond short frames %d (input_lengths regression?)",
			longFrames, shortFrames)
	}
	t.Logf("short=%d samples (%.3fs, %d frames); long=%d frames (%.3fs); zero-noise deterministic max diff=%g",
		len(short1), float64(len(short1))/float64(h.rate), shortFrames,
		longFrames, float64(longFrames*hopLength)/float64(h.rate),
		realMaxAbsDiff(short1, short2))
}

// TestReal_GoldenDecodeEquivalence checks the ADR-0020 golden deterministic
// decode equivalence: whole-graph decode and the adaptive context-overlapped
// windowed decode produce the same PCM for the same latent tensor within the
// context-probe tolerance, and repeat decode is deterministic. It also
// asserts the long input actually spans more than one window.
func TestReal_GoldenDecodeEquivalence(t *testing.T) {
	h, _ := openRealHandleForTest(t, true, 2)
	ids := realSpeechIDs(t, h, realLongText)
	scales := [3]float32{h.noiseScale, h.lengthScale, h.noiseW}
	z, err := h.encoder.runEncoder(ids, scales)
	if err != nil {
		t.Fatalf("runEncoder: %v", err)
	}
	defer z.free()
	if z.rank() != 3 {
		t.Fatalf("encoder z rank = %d, want 3", z.rank())
	}
	frames := int(z.dim(2))
	if frames <= scheduleFirst+2*scheduleCtx {
		t.Fatalf("test input frames = %d, need > %d to exercise multiple windows", frames, scheduleFirst+2*scheduleCtx)
	}

	decode := func(windowed bool) ([]float32, int, []int) {
		var out []float32
		var sizes []int
		emit := func(s []float32) bool {
			sizes = append(sizes, len(s))
			out = append(out, s...)
			return true
		}
		var derr error
		if windowed {
			derr = h.decodeWindowed(context.Background(), z, frames, emit)
		} else {
			derr = h.decodeWhole(context.Background(), z, frames, emit)
		}
		if derr != nil {
			t.Fatalf("decode(windowed=%v): %v", windowed, derr)
		}
		return out, len(sizes), sizes
	}

	whole1, wholeCalls, _ := decode(false)
	if wholeCalls != 1 {
		t.Fatalf("decodeWhole emitted %d callbacks, want 1", wholeCalls)
	}
	if len(whole1) != frames*hopLength {
		t.Fatalf("whole decode samples = %d, want %d", len(whole1), frames*hopLength)
	}
	win, winCalls, winSizes := decode(true)
	if winCalls < 2 {
		t.Fatalf("windowed decode emitted %d callbacks for %d frames, want >1 window", winCalls, frames)
	}
	if len(win) != len(whole1) {
		t.Fatalf("windowed decode samples = %d, whole = %d (drift %d)", len(win), len(whole1), len(win)-len(whole1))
	}
	for i, n := range winSizes {
		if n <= 0 || n%hopLength != 0 {
			t.Fatalf("windowed emit[%d] size %d is not a positive multiple of hopLength %d", i, n, hopLength)
		}
	}
	whole2, _, _ := decode(false)
	if diff := realMaxAbsDiff(whole1, whole2); diff > 1e-6 {
		t.Fatalf("repeat whole decode not deterministic: max abs diff %g", diff)
	}
	maxDiff := realMaxAbsDiff(whole1, win)
	if maxDiff > 1e-5 {
		t.Fatalf("windowed vs whole decode max abs diff %g exceeds tolerance 1e-5", maxDiff)
	}
	t.Logf("frames=%d samples=%d windows=%d max_abs_diff=%g repeat_diff=%g",
		frames, len(win), winCalls, maxDiff, realMaxAbsDiff(whole1, whole2))
}

// blockingSink blocks inside WritePCM to emulate audio backpressure while a
// cancellation arrives. It records writes and exposes the first one.
type blockingSink struct {
	mu      sync.Mutex
	writes  int
	first   chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingSink() *blockingSink {
	return &blockingSink{first: make(chan struct{}, 1), release: make(chan struct{})}
}

func (s *blockingSink) unblock() {
	s.once.Do(func() { close(s.release) })
}

func (s *blockingSink) WritePCM(pcm []byte, _ uint32, _ uint32, _ enginev1.PCMFormat) error {
	s.mu.Lock()
	s.writes++
	s.mu.Unlock()
	select {
	case s.first <- struct{}{}:
	default:
	}
	<-s.release
	return nil
}

func (s *blockingSink) Mark(string) error     { return nil }
func (s *blockingSink) Progress(uint32) error { return nil }

func (s *blockingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

func waitEngineIdle(t *testing.T, e *piperEngine) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.cancelMu.Lock()
		active := e.activeCmd != nil
		e.cancelMu.Unlock()
		if !active {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("serializer did not return to idle within 5s")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestReal_CancelMidStreamAndBackpressure drives the real backend through the
// engine serializer. It cancels after crossing into a later decode window and
// verifies chunked output, prompt context cancellation, and no writes after
// return; it then blocks the sink in WritePCM, cancels, and verifies the
// request returns without waiting for the sink and that no further write is
// attempted after release.
func TestReal_CancelMidStreamAndBackpressure(t *testing.T) {
	dir := realBundleDir(t)
	b, err := loadVoiceBundle(dir)
	if err != nil {
		t.Fatalf("loadVoiceBundle(%q): %v", dir, err)
	}
	cfg, err := Config{
		ModelsPath:      dir,
		DefaultLanguage: b.Language,
		NumThreads:      2,
		Load:            "lazy",
	}.normalize()
	if err != nil {
		t.Fatalf("config normalize: %v", err)
	}
	e := newEngine(cfg, quietLogger())
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Cleanup(func() { _ = e.Shutdown(context.Background()) })
	voices := e.catalog.listVoices("")
	if len(voices) == 0 {
		t.Fatal("catalogue is empty")
	}
	voice := voices[0].GetName()

	// Warm the voice outside the cold-load grace window so request
	// cancellation is honoured immediately on both follow-up requests.
	warmSink := newRecordingSink()
	if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "Hi.", Voice: voice, Language: b.Language, UtteranceId: "real-warm",
	}, warmSink); err != nil {
		t.Fatalf("warm-up synthesize: %v", err)
	}
	if warmSink.totalBytes() == 0 {
		t.Fatal("warm-up produced no PCM")
	}

	sliceSamples := emitSliceSamples(b.SampleRate)
	firstWindowWrites := (scheduleFirst*hopLength + sliceSamples - 1) / sliceSamples
	cancelAt := firstWindowWrites + 4
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	sink1 := newRecordingSink()
	sink1.onWrite = func(n int) {
		if n == cancelAt-1 {
			cancel1()
		}
	}
	start := time.Now()
	err = e.Synthesize(ctx1, &enginev1.SynthRequest{
		Text: realLongText, Voice: voice, Language: b.Language, UtteranceId: "real-cancel",
	}, sink1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-stream Synthesize err = %v, want context.Canceled", err)
	}
	waitEngineIdle(t, e)
	writes := sink1.snapshot()
	if len(writes) != cancelAt {
		t.Fatalf("mid-stream writes = %d, want exactly %d (cancel occurs at last write)", len(writes), cancelAt)
	}
	if len(writes) <= firstWindowWrites {
		t.Fatalf("mid-stream writes = %d, need > first-window writes %d to prove multi-window cancel",
			len(writes), firstWindowWrites)
	}
	for i, w := range writes {
		if len(w.data) == 0 || len(w.data) > sliceSamples*2 {
			t.Fatalf("write[%d] size = %d bytes, want 1..%d", i, len(w.data), sliceSamples*2)
		}
		if w.rate != b.SampleRate || w.ch != 1 || w.fmt != enginev1.PCMFormat_PCM_S16LE {
			t.Fatalf("write[%d] format rate=%d ch=%d fmt=%v, want %d/1/S16LE",
				i, w.rate, w.ch, w.fmt, b.SampleRate)
		}
	}
	time.Sleep(30 * time.Millisecond)
	if got := len(sink1.snapshot()); got != cancelAt {
		t.Fatalf("writes after Synthesize returned: %d, want %d", got, cancelAt)
	}
	t.Logf("mid-stream cancel: writes=%d (first_window=%d) elapsed=%s",
		len(writes), firstWindowWrites, time.Since(start))

	// Backpressure: sink blocks inside WritePCM. Synthesize must return on
	// context cancel while the sink is still blocked, then the serializer must
	// stop without writing again once the sink is released.
	sink2 := newBlockingSink()
	t.Cleanup(sink2.unblock)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(ctx2, &enginev1.SynthRequest{
			Text: realLongText, Voice: voice, Language: b.Language, UtteranceId: "real-backpressure",
		}, sink2)
	}()
	select {
	case <-sink2.first:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for first blocking WritePCM")
	}
	cancel2()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("backpressure Synthesize err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Synthesize did not return on cancel while sink was blocked")
	}
	if got := sink2.count(); got != 1 {
		t.Fatalf("blocked sink writes before release = %d, want 1", got)
	}
	sink2.unblock()
	waitEngineIdle(t, e)
	time.Sleep(30 * time.Millisecond)
	if got := sink2.count(); got != 1 {
		t.Fatalf("blocked sink writes after release = %d, want 1", got)
	}
	t.Logf("backpressure cancel: writes=%d", sink2.count())
}

// TestReal_RepeatedPunctuationStateLeak checks the ADR-0020 eSpeak state-leak
// mitigation (sanitized repeated sentence punctuation + trailing separator)
// across sequential, multilingual, and threaded synthesis: phonemization after
// repeated-punctuation input must match a clean baseline, with no leaked
// prefix from a previous utterance.
func TestReal_RepeatedPunctuationStateLeak(t *testing.T) {
	dir := realBundleDir(t)
	b, err := loadVoiceBundle(dir)
	if err != nil {
		t.Fatalf("loadVoiceBundle(%q): %v", dir, err)
	}
	dataDir := b.DataDir
	if _, err := os.Stat(filepath.Join(dataDir, "phondata")); err != nil {
		t.Skipf("bundled espeak-ng-data unavailable at %s: %v", dataDir, err)
	}
	type langCase struct {
		voice    string
		repeated string
		follow   string
	}
	cases := []langCase{
		{voice: "en-us", repeated: "Hello..", follow: "The next sentence."},
		{voice: "ru", repeated: "Привет..", follow: "Это тест."},
		{voice: "de", repeated: "Hallo..", follow: "Das ist ein Test."},
	}
	clauseKey := func(cs []clause) string {
		var sb strings.Builder
		for _, c := range cs {
			fmt.Fprintf(&sb, "%d:%s|", c.terminator, c.phonemes)
		}
		return sb.String()
	}
	phonemize := func(voice, text string) (string, error) {
		cs, err := espeakPhonemize(voice, text, dataDir)
		if err != nil {
			return "", err
		}
		if len(cs) == 0 {
			return "", fmt.Errorf("no clauses for %q (%s)", text, voice)
		}
		return clauseKey(cs), nil
	}
	cleanFollow := make(map[string]string, len(cases))
	cleanRepeat := make(map[string]string, len(cases))
	sanitized := make(map[string]string, len(cases))
	for _, c := range cases {
		s := sanitizeForStreaming(c.repeated)
		sanitized[c.voice] = s
		if strings.Contains(s, "..") {
			t.Fatalf("sanitizeForStreaming(%q) = %q still contains repeated dots", c.repeated, s)
		}
		if !strings.HasSuffix(s, ". ") {
			t.Fatalf("sanitizeForStreaming(%q) = %q, want trailing '. ' separator", c.repeated, s)
		}
		wantFollow, err := phonemize(c.voice, c.follow)
		if err != nil {
			t.Fatalf("baseline follow (%s): %v", c.voice, err)
		}
		wantRepeat, err := phonemize(c.voice, s)
		if err != nil {
			t.Fatalf("baseline sanitized repeat (%s): %v", c.voice, err)
		}
		cleanFollow[c.voice] = wantFollow
		cleanRepeat[c.voice] = wantRepeat
	}

	check := func(voice, text, want string) error {
		got, err := phonemize(voice, text)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("%s text %q leaked state: got %q want %q", voice, text, got, want)
		}
		return nil
	}

	// Sequential back-to-back multilingual calls.
	for iter := 0; iter < 3; iter++ {
		for _, c := range cases {
			if err := check(c.voice, sanitized[c.voice], cleanRepeat[c.voice]); err != nil {
				t.Fatal(err)
			}
			if err := check(c.voice, c.follow, cleanFollow[c.voice]); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Concurrent multilingual calls: eSpeak is process-global, so its lock
	// must keep one worker's state from bleeding into another's baseline.
	const workers = 6
	const iterations = 10
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	report := func(err error) {
		mu.Lock()
		if len(failures) < 8 {
			failures = append(failures, err.Error())
		}
		mu.Unlock()
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				for j := 0; j < len(cases); j++ {
					c := cases[(id+i+j)%len(cases)]
					if err := check(c.voice, sanitized[c.voice], cleanRepeat[c.voice]); err != nil {
						report(err)
						return
					}
					if err := check(c.voice, c.follow, cleanFollow[c.voice]); err != nil {
						report(err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("threaded state leak failures:\n%s", strings.Join(failures, "\n"))
	}

	// Diagnostic probe: document whether the pinned eSpeak still leaks after
	// raw unsanitized ".." input. The sanitizer above must prevent it either
	// way; after the probe a clean follow-up call must still match baseline.
	_, _ = phonemize("en-us", "Hello..")
	rawFollow, rawErr := phonemize("en-us", "The next sentence.")
	rawLeak := false
	if rawErr != nil {
		t.Logf("raw probe error: %v", rawErr)
	} else if rawFollow != cleanFollow["en-us"] {
		rawLeak = true
	}
	afterProbe, err := phonemize("en-us", "The next sentence.")
	if err != nil {
		t.Fatalf("post-probe follow: %v", err)
	}
	if afterProbe != cleanFollow["en-us"] {
		t.Fatalf("state persisted past one follow-up after raw probe: got %q want %q",
			afterProbe, cleanFollow["en-us"])
	}
	t.Logf("sequential+threaded sanitized calls clean; raw '..' leak reproduced on pinned eSpeak: %v", rawLeak)
}
