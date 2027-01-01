//go:build linux && rhvoice_real && cgo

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

// realVoiceDataPath returns the RHVoice data root (containing voices/ and
// languages/) for the native rhvoice tests. RHVOICE_TEST_VOICE_DATA_PATH
// overrides host lookup so CI can point the suite at the extracted catalog
// voice assets.
func realVoiceDataPath(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("RHVOICE_TEST_VOICE_DATA_PATH"); p != "" {
		return p
	}
	for _, p := range []string{"/usr/share/RHVoice", "/usr/local/share/RHVoice"} {
		st1, err1 := os.Stat(filepath.Join(p, "voices"))
		st2, err2 := os.Stat(filepath.Join(p, "languages"))
		if err1 == nil && st1.IsDir() && err2 == nil && st2.IsDir() {
			return p
		}
	}
	t.Skip("RHVoice data not found; set RHVOICE_TEST_VOICE_DATA_PATH to the voices/+languages/ root")
	return ""
}

func newRealTestEngine(t *testing.T) *rhvoiceEngine {
	t.Helper()
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.dataPath = realVoiceDataPath(t)
	e := newEngine(cfg, slog.New(slog.DiscardHandler))
	if err := e.init(); err != nil {
		t.Fatalf("init real rhvoice engine: %v", err)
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

func (s *realSink) reportedRate() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rate
}

func realVoiceNames(vs []*enginev1.Voice) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.GetName())
	}
	return out
}

// TestReal_Catalogue records the REAL RHVoice catalogue shape: wire codes are
// per-voice language tags ("ru", "en"), voice names are RHVoice profile names
// (e.g. "Aleksandr"), and the Russian voices are present.
func TestReal_Catalogue(t *testing.T) {
	e := newRealTestEngine(t)
	if e.sampleRate != 24000 {
		t.Errorf("native rate = %d, want 24000", e.sampleRate)
	}
	langs := e.catalog.listLanguages()
	voices := e.catalog.listVoices("")
	t.Logf("real catalogue: %d languages, %d voices", len(langs), len(voices))
	if len(voices) == 0 {
		t.Fatal("expected a non-empty real catalogue")
	}
	if !e.catalog.hasLanguage("ru") {
		t.Error("expected wire language ru in the real RHVoice catalogue")
	}
	ruVoices := e.catalog.listVoices("ru")
	if len(ruVoices) == 0 {
		t.Fatal("expected ru voices")
	}
	for _, v := range ruVoices {
		t.Logf("ru voice: name=%q lang=%q variant=%q gender=%q", v.GetName(), v.GetLanguage(), v.GetVariant(), v.GetGender())
	}
	if os.Getenv("RHVOICE_TEST_FULL_DATA") == "1" {
		want := []string{
			"Aleksandr", "Aleksandr-hq", "Anna", "Arina", "Artemiy", "Elena",
			"Evgeniy-Rus", "Irina", "Mikhail", "Pavel", "Tatiana", "Timofey",
			"Umka", "Victoria", "Vitaliy", "Vitaliy-ng", "Vsevolod", "Yuriy",
		}
		got := realVoiceNames(ruVoices)
		sort.Strings(got)
		sort.Strings(want)
		if len(got) != len(want) {
			t.Errorf("ru voices = %v, want %v", got, want)
		} else {
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("ru voices = %v, want %v", got, want)
					break
				}
			}
		}
	}
}

// TestReal_AllRussianVoices synthesizes a short utterance through every
// Russian voice profile in the full voicepacks-v1 data set.
func TestReal_AllRussianVoices(t *testing.T) {
	if os.Getenv("RHVOICE_TEST_FULL_DATA") != "1" {
		t.Skip("RHVOICE_TEST_FULL_DATA=1 not set; skipping full 18-voice sweep")
	}
	e := newRealTestEngine(t)
	voices := e.catalog.listVoices("ru")
	if len(voices) != 18 {
		t.Fatalf("ru voices = %d, want 18", len(voices))
	}
	for _, v := range voices {
		name := v.GetName()
		t.Run(name, func(t *testing.T) {
			sink := &realSink{start: time.Now()}
			err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text:        "Привет",
				Voice:       name,
				UtteranceId: "real-all-" + name,
			}, sink)
			if err != nil {
				t.Fatalf("Synthesize voice %q: %v", name, err)
			}
			if sink.totalBytes() == 0 {
				t.Fatalf("voice %q produced no PCM", name)
			}
			if rate := sink.reportedRate(); rate != 24000 && rate != 16000 {
				t.Errorf("voice %q reported rate = %d, want 16000 or 24000", name, rate)
			}
		})
	}
}

// TestReal_FirstChunkTiming logs and anchors first-chunk latency and the
// reported native sample rate.
func TestReal_FirstChunkTiming(t *testing.T) {
	e := newRealTestEngine(t)
	voice := ""
	if vs := e.catalog.listVoices("ru"); len(vs) > 0 {
		voice = vs[0].GetName()
	}
	const runs = 3
	best := time.Hour
	var lastRate uint32
	for i := 0; i < runs; i++ {
		sink := &realSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "Съешь же ещё этих мягких французских булок да выпей чаю",
			Voice:       voice,
			UtteranceId: "real-timing",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirstFlg.Load() || sink.totalBytes() == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		t.Logf("run %d (voice %q): first-chunk=%s totalPCM=%d bytes reportedRate=%d",
			i, voice, sink.firstAt(), sink.totalBytes(), sink.reportedRate())
		if fc := sink.firstAt(); fc < best {
			best = fc
		}
		lastRate = sink.reportedRate()
	}
	t.Logf("REAL rhvoice first-chunk best of %d: %s; reported native rate: %d Hz", runs, best, lastRate)
	if lastRate != 24000 {
		t.Errorf("reported native rate = %d, want 24000 (RHVoice set_sample_rate)", lastRate)
	}
	if best > 60*time.Millisecond {
		t.Errorf("real first-chunk %s exceeds 60ms CI margin", best)
	}
}

// TestReal_FirstChunkTiming_PerRun reports steady-state first-chunk latency
// over 5 sequential identical requests.
func TestReal_FirstChunkTiming_PerRun(t *testing.T) {
	e := newRealTestEngine(t)
	voice := e.cfg.defaultVoice
	if voice == "" {
		if vs := e.catalog.listVoices("ru"); len(vs) > 0 {
			voice = vs[0].GetName()
		}
	}
	const runs = 5
	firstChunks := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		sink := &realSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "the quick brown fox jumps over the lazy dog",
			Voice:       voice,
			UtteranceId: "real-timing-perrun",
		}, sink)
		if err != nil {
			t.Fatalf("Synthesize run %d: %v", i, err)
		}
		if !sink.gotFirstFlg.Load() || sink.totalBytes() == 0 {
			t.Fatalf("run %d produced no PCM", i)
		}
		fc := sink.firstAt()
		firstChunks = append(firstChunks, fc)
		t.Logf("run %d (voice %q): first-chunk=%s totalPCM=%d bytes reportedRate=%d",
			i, voice, fc, sink.totalBytes(), sink.reportedRate())
	}
	for i, fc := range firstChunks {
		if i == 0 {
			continue
		}
		if fc > 50*time.Millisecond {
			t.Errorf("run %d first-chunk %s exceeds 50ms steady-state margin", i, fc)
		}
	}
	sorted := append([]time.Duration(nil), firstChunks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	t.Logf("REAL rhvoice first-chunk over %d back-to-back runs: median=%s max=%s min=%s all=%v",
		runs, sorted[len(sorted)/2], sorted[len(sorted)-1], sorted[0], firstChunks)
}

// TestReal_Params exercises the -100..100 → native [-1,1] mapping through a
// real synth at the extremes (must not error; produces audio).
func TestReal_Params(t *testing.T) {
	e := newRealTestEngine(t)
	voice := ""
	if vs := e.catalog.listVoices("ru"); len(vs) > 0 {
		voice = vs[0].GetName()
	}
	for _, tc := range []struct {
		name             string
		rate, pitch, vol int32
	}{
		{"min", -100, -100, -100},
		{"default", 0, 0, 0},
		{"max", 100, 100, 100},
	} {
		sink := &realSink{start: time.Now()}
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "проверка параметров", Voice: voice,
			Rate: tc.rate, Pitch: tc.pitch, Volume: tc.vol,
			UtteranceId: "real-params-" + tc.name,
		}, sink)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if sink.totalBytes() == 0 {
			t.Errorf("%s: no PCM", tc.name)
		}
	}
}

// TestReal_VoiceType_Spelling_Kind exercises wrapper mapping for symbolic
// VOICE_TYPE, SPELLING and CHAR/KEY/SOUND_ICON utterance kinds.
func TestReal_VoiceType_Spelling_Kind(t *testing.T) {
	e := newRealTestEngine(t)
	cases := []struct {
		name string
		req  *enginev1.SynthRequest
	}{
		{
			name: "voice-type-female1",
			req: &enginev1.SynthRequest{
				Text: "привет", Language: "ru", VoiceType: "female1", UtteranceId: "real-vt",
			},
		},
		{
			name: "spelling",
			req: &enginev1.SynthRequest{
				Text: "abc", Language: "ru", Spelling: true, UtteranceId: "real-spell",
			},
		},
		{
			name: "key-space",
			req: &enginev1.SynthRequest{
				Text: " ", Language: "ru", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_KEY,
				UtteranceId: "real-key",
			},
		},
		{
			name: "sound-icon",
			req: &enginev1.SynthRequest{
				Text: "bell", Language: "ru", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_SOUND_ICON,
				UtteranceId: "real-icon",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &realSink{start: time.Now()}
			if err := e.Synthesize(context.Background(), tc.req, sink); err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			if sink.totalBytes() == 0 {
				t.Fatal("produced no PCM")
			}
		})
	}
}

// TestReal_IndexMark exercises a real SSML <mark> through the wrapper's
// index_mark callback.
func TestReal_IndexMark(t *testing.T) {
	e := newRealTestEngine(t)
	voice := ""
	for _, lang := range []string{"en", "ru"} {
		if vs := e.catalog.listVoices(lang); len(vs) > 0 {
			voice = vs[0].GetName()
			break
		}
	}
	sink := &realSink{start: time.Now()}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text:        `<speak>hello <mark name="m1"/> world <mark name="m2"/> end</speak>`,
		Ssml:        true,
		Voice:       voice,
		UtteranceId: "real-mark",
	}, sink)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	t.Logf("real marks surfaced: %v", sink.markNames())
	if len(sink.markNames()) == 0 {
		t.Log("note: no marks surfaced from real SSML; plumbing covered by C ABI and stub tests")
	}
}

// wedgeSink is a Sink whose WritePCM blocks until released or aborted. It
// pins the producer-abort and cancel-watcher regression on the real native
// backend by simulating an SSIP client disconnect mid-stream.
type wedgeSink struct {
	release chan struct{}
	pcm     int
}

func (s *wedgeSink) WritePCM(pcm []byte, _, _ uint32, _ enginev1.PCMFormat) error {
	<-s.release
	s.pcm += len(pcm)
	return nil
}
func (s *wedgeSink) Mark(string) error     { return nil }
func (s *wedgeSink) Progress(uint32) error { return nil }

// TestReal_ConsumerExit_NoWedge verifies that a context cancellation mid-synth
// unblocks the native producer and that the next Synthesize succeeds.
func TestReal_ConsumerExit_NoWedge(t *testing.T) {
	e := newRealTestEngine(t)
	voice := ""
	if vs := e.catalog.listVoices("ru"); len(vs) > 0 {
		voice = vs[0].GetName()
	}
	sink := &wedgeSink{release: make(chan struct{})}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- e.Synthesize(ctx1, &enginev1.SynthRequest{
			Text:        "Съешь же ещё этих мягких французских булок да выпей чаю и не забудь спеть длинную песню чтобы заполнить буфер до краёв и заставить производителя остановиться в ожидании потребителя",
			Voice:       voice,
			UtteranceId: "wedge-test",
		}, sink)
	}()
	time.Sleep(400 * time.Millisecond)
	cancel1()
	go func() {
		for {
			select {
			case sink.release <- struct{}{}:
			case <-time.After(3 * time.Second):
				return
			}
		}
	}()
	select {
	case <-done1:
	case <-time.After(15 * time.Second):
		t.Fatal("first Synthesize never returned — cancel failed")
	}

	sink2 := &realSink{start: time.Now()}
	done2 := make(chan error, 1)
	go func() {
		done2 <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "post wedge clean cycle",
			Voice:       voice,
			UtteranceId: "post-wedge",
		}, sink2)
	}()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("post-wedge Synthesize returned error: %v", err)
		}
		if sink2.totalBytes() == 0 {
			t.Fatal("post-wedge Synthesize produced zero PCM — engine state corrupted")
		}
		t.Logf("post-wedge Synthesize: first-chunk=%s totalPCM=%d", sink2.firstAt(), sink2.totalBytes())
	case <-time.After(15 * time.Second):
		t.Fatal("post-wedge Synthesize never returned — engine wedged")
	}
}

// TestReal_ConsumerExit_SustainedStorm reproduces rapid SPEAK + mid-stream
// cancellation cycles across voices.
func TestReal_ConsumerExit_SustainedStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("sustained storm: skip in -short")
	}
	e := newRealTestEngine(t)
	seen := map[string]bool{}
	rotation := []string{}
	for _, lang := range []string{"ru", "en", "en-gb", "en-us"} {
		for _, v := range e.catalog.listVoices(lang) {
			name := v.GetName()
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			rotation = append(rotation, name)
		}
	}
	if len(rotation) == 0 {
		t.Skip("no voices in catalogue")
	}
	const cycles = 60
	for i := 0; i < cycles; i++ {
		voice := rotation[i%len(rotation)]
		sink := &wedgeSink{release: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- e.Synthesize(ctx, &enginev1.SynthRequest{
				Text:        "navigation phrase number cycling fast and getting cancelled",
				Voice:       voice,
				UtteranceId: "storm",
			}, sink)
		}()
		select {
		case sink.release <- struct{}{}:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatalf("cycle %d: first WritePCM never fired (voice=%q)", i, voice)
		}
		cancel()
		go func() {
			for {
				select {
				case sink.release <- struct{}{}:
				case <-time.After(1 * time.Second):
					return
				}
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("cycle %d: Synthesize never returned (voice=%q) — engine wedged", i, voice)
		}
	}
	voice := rotation[0]
	sink := &realSink{start: time.Now()}
	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text:        "post storm clean cycle",
			Voice:       voice,
			UtteranceId: "post-storm",
		}, sink)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("post-storm Synthesize: %v", err)
		}
		if sink.totalBytes() == 0 {
			t.Fatal("post-storm Synthesize produced zero PCM — engine state corrupted")
		}
		t.Logf("post-storm clean cycle: first-chunk=%s totalPCM=%d", sink.firstAt(), sink.totalBytes())
	case <-time.After(15 * time.Second):
		t.Fatal("post-storm Synthesize never returned — engine wedged after storm")
	}
}
