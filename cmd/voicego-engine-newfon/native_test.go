//go:build linux && newfon_real && cgo

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	"voicego/pkg/api/ssml"
	"voicego/pkg/sdk/engine/enginetest"
)

type nfSinkChunk struct {
	data     []byte
	rate     uint32
	channels uint32
	format   enginev1.PCMFormat
}

const (
	parityFixturePath = "testdata/text_parity.json"
	parityCaseCount   = 93
	combiningAcute    = '\u0301'
)

type tpFixture struct {
	NewfonRevision string          `json:"newfon_revision"`
	UpstreamSHA256 string          `json:"upstream_sha256"`
	Cases          []tpFixtureCase `json:"cases"`
}

type tpFixtureCase struct {
	Name             string            `json:"name"`
	Input            string            `json:"input"`
	Mode             string            `json:"mode"`
	Characters       map[string]string `json:"characters"`
	SingleCharacters map[string]string `json:"single_characters"`
	Dictionary       map[string]string `json:"dictionary"`
	Processed        string            `json:"processed"`
	Segments         []string          `json:"segments"`
	EncodedHex       []string          `json:"encoded_hex"`
}

type nfNativeSink struct {
	mu      sync.Mutex
	chunks  []nfSinkChunk
	onWrite func([]byte) error
}

func (s *nfNativeSink) WritePCM(data []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	var hook func([]byte) error
	s.mu.Lock()
	hook = s.onWrite
	s.mu.Unlock()
	if hook != nil {
		if err := hook(data); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chunks = append(s.chunks, nfSinkChunk{data: append([]byte(nil), data...), rate: rate, channels: channels, format: format})
	return nil
}

func (s *nfNativeSink) Mark(string) error     { return nil }
func (s *nfNativeSink) Progress(uint32) error { return nil }

func (s *nfNativeSink) snapshot() []nfSinkChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]nfSinkChunk(nil), s.chunks...)
}

func (s *nfNativeSink) allPCM() []byte {
	var out []byte
	for _, c := range s.snapshot() {
		out = append(out, c.data...)
	}
	return out
}

func nfNativeTestEngine(t *testing.T, cfg config) *newfon {
	t.Helper()
	eng := newEngine(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = eng.Shutdown(ctx)
	})
	return eng
}

func nfNativeSynth(t *testing.T, eng *newfon, req *enginev1.SynthRequest) []byte {
	t.Helper()
	sink := &nfNativeSink{}
	if err := eng.Synthesize(context.Background(), req, sink); err != nil {
		t.Fatalf("Synthesize(%+v): %v", req, err)
	}
	return sink.allPCM()
}

func TestNativeABIMetadata(t *testing.T) {
	if got := newfonNativeABIVersion(); got != 1 {
		t.Fatalf("ABI version = %d, want 1", got)
	}
	if ver := newfonNativeVersion(); ver == "" {
		t.Fatal("newfon_tts_version is empty")
	}
	core := newfonNativeCoreVersion()
	if core != "Newfon_core a1ea7e1d3347e08a8d75f485a7c9235ea3998241" {
		t.Fatalf("core version = %q", core)
	}
	names := newfonNativeVoiceNames()
	want := []string{"newfon-male-1", "newfon-female-1", "newfon-male-2", "newfon-female-2"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("voice names = %v, want %v", names, want)
	}
	eng := nfNativeTestEngine(t, defaultConfig())
	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.GetPluginVersion() != "0.6.0" {
		t.Fatalf("plugin version = %q, want 0.6.0", info.GetPluginVersion())
	}
	if info.GetLibraryVersion() != core {
		t.Fatalf("library version = %q, want %q", info.GetLibraryVersion(), core)
	}
	caps := info.GetCaps()
	if !caps.GetSupportsCancel() || !caps.GetSupportsPitchRange() || !caps.GetSupportsSpelling() ||
		!caps.GetReentrantSynthesis() || caps.GetSupportsSsml() ||
		caps.GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Fatalf("unexpected caps: %+v", caps)
	}
}

func TestNativeConformance(t *testing.T) {
	eng := nfNativeTestEngine(t, defaultConfig())
	enginetest.CheckEngine(t, eng)
}

func TestNativeFourVoicesStreaming(t *testing.T) {
	eng := nfNativeTestEngine(t, defaultConfig())
	text := "Привет, мир! Молоко и корова."
	seen := make(map[string]bool)
	for _, v := range voices {
		sink := &nfNativeSink{}
		start := time.Now()
		req := &enginev1.SynthRequest{Text: text, Voice: v.name, Language: "ru"}
		if err := eng.Synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("voice %s: %v", v.name, err)
		}
		chunks := sink.snapshot()
		if len(chunks) < 2 {
			t.Fatalf("voice %s produced %d chunks, want streaming", v.name, len(chunks))
		}
		total := 0
		peak := 0
		for i, c := range chunks {
			if c.rate != 10000 || c.channels != 1 || c.format != enginev1.PCMFormat_PCM_S16LE {
				t.Fatalf("voice %s chunk %d format = %d/%d/%v", v.name, i, c.rate, c.channels, c.format)
			}
			if len(c.data) == 0 || len(c.data)%2 != 0 || len(c.data)/2 > 2048 {
				t.Fatalf("voice %s chunk %d bytes = %d", v.name, i, len(c.data))
			}
			total += len(c.data)
			for j := 0; j+1 < len(c.data); j += 2 {
				sample := int(int16(binary.LittleEndian.Uint16(c.data[j:])))
				if sample < 0 {
					sample = -sample
				}
				if sample > peak {
					peak = sample
				}
			}
		}
		if total < 2000 || peak < 1000 {
			t.Fatalf("voice %s total=%d peak=%d, want non-silent speech", v.name, total, peak)
		}
		if first := time.Since(start); first > 2*time.Second {
			t.Fatalf("voice %s took %s", v.name, first)
		}
		digest := fmt.Sprintf("%x", sink.allPCM())
		if seen[digest] {
			t.Fatalf("voice %s PCM duplicates another voice", v.name)
		}
		seen[digest] = true
	}
}

func TestNativeSampleRatesAndFormat(t *testing.T) {
	eng := nfNativeTestEngine(t, defaultConfig())
	text := "Молоко и корова."
	var baseSamples int
	for _, rate := range []int{8000, 10000, 22050, 48000, 96000} {
		cfg := defaultConfig()
		cfg.SampleRate = rate
		e := nfNativeTestEngine(t, cfg)
		sink := &nfNativeSink{}
		if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{Text: text}, sink); err != nil {
			t.Fatalf("rate %d: %v", rate, err)
		}
		for i, c := range sink.snapshot() {
			if c.rate != uint32(rate) || c.channels != 1 || c.format != enginev1.PCMFormat_PCM_S16LE {
				t.Fatalf("rate %d chunk %d format = %d/%d/%v", rate, i, c.rate, c.channels, c.format)
			}
		}
		samples := len(sink.allPCM()) / 2
		if samples == 0 {
			t.Fatalf("rate %d produced no PCM", rate)
		}
		if rate == 10000 {
			baseSamples = samples
		}
		if baseSamples > 0 {
			got := float64(samples) / float64(rate)
			want := float64(baseSamples) / 10000
			if math.Abs(got-want) > 0.002 {
				t.Fatalf("rate %d duration %.6fs, want %.6fs", rate, got, want)
			}
		}
	}
	_ = eng
}

func TestNativeControlsAndSSML(t *testing.T) {
	eng := nfNativeTestEngine(t, defaultConfig())
	base := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "Молоко и корова."})
	if len(base) == 0 {
		t.Fatal("empty baseline")
	}
	changed := []*enginev1.SynthRequest{
		{Text: "Молоко и корова.", Rate: 50},
		{Text: "Молоко и корова.", Rate: -50},
		{Text: "Молоко и корова.", Pitch: 40},
		{Text: "Молоко и корова.", PitchRange: 40},
		{Text: "Молоко и корова.", Volume: -30},
	}
	for i, req := range changed {
		got := nfNativeSynth(t, eng, req)
		if len(got) == 0 {
			t.Fatalf("case %d empty", i)
		}
		if bytes.Equal(got, base) {
			t.Fatalf("control case %d did not change PCM", i)
		}
	}
	muted := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "Молоко и корова.", Volume: -100})
	for i := 0; i+1 < len(muted); i += 2 {
		if binary.LittleEndian.Uint16(muted[i:]) != 0 {
			t.Fatalf("volume -100 not silent at byte %d", i)
		}
	}
	ssmlPCM := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: `<speak>Привет <emphasis>мир</emphasis>!</speak>`, Ssml: true})
	plainPCM := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "Привет мир!"})
	if !bytes.Equal(ssmlPCM, plainPCM) {
		t.Fatal("SSML stripping mismatch")
	}
	spell := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "б", Spelling: true})
	if len(spell) == 0 {
		t.Fatal("spelling produced no PCM")
	}
	ch := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "a", Kind: enginev1.UtteranceKind_UTTERANCE_KIND_CHAR})
	if len(ch) == 0 {
		t.Fatal("char kind produced no PCM")
	}
	// NUL must not truncate or fail the C string call.
	if got := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "да\x00нет"}); len(got) == 0 {
		t.Fatal("NUL text produced no PCM")
	}
	if got := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "   "}); len(got) != 0 {
		t.Fatal("blank text should produce no PCM")
	}
}

func TestNativeCancelAndSinkError(t *testing.T) {
	eng := nfNativeTestEngine(t, defaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	sink := &nfNativeSink{}
	var writes int
	sink.onWrite = func([]byte) error {
		writes++
		if writes >= 1 {
			cancel()
		}
		return nil
	}
	err := eng.Synthesize(ctx, &enginev1.SynthRequest{UtteranceId: "u1", Text: "Молоко и корова. Привет, мир!"}, sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v, want context.Canceled", err)
	}
	if _, err := eng.Cancel(context.Background(), "u1"); err != nil {
		t.Fatalf("Cancel after finish: %v", err)
	}
	// Utterance ID reuse after cancellation must work.
	if got := nfNativeSynth(t, eng, &enginev1.SynthRequest{UtteranceId: "u1", Text: "да"}); len(got) == 0 {
		t.Fatal("reuse after cancel produced no PCM")
	}

	boom := errors.New("sink exploded")
	sink = &nfNativeSink{onWrite: func([]byte) error { return boom }}
	err = eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, sink)
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), boom.Error()) {
		t.Fatalf("sink error = %v, want Internal wrapping %v", err, boom)
	}
}

func TestNativeConcurrentDeterministic(t *testing.T) {
	eng := nfNativeTestEngine(t, defaultConfig())
	text := "Молоко и корова. Привет, мир!"
	baseline := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: text})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sink := &nfNativeSink{}
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: text}, sink); err != nil {
				errCh <- err
				return
			}
			if !bytes.Equal(sink.allPCM(), baseline) {
				errCh <- errors.New("concurrent synthesis differed from baseline")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestNativeTableOverridesAndEncoding(t *testing.T) {
	cfg, err := parseConfig(`
[characters]
"q" = "ка"
[single_characters]
"q" = "ку"
[dictionary]
"замок" = "за́мок"
`)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	eng := nfNewNativeEngine(t, cfg)
	jsonOut, err := eng.encodeSegments("q", 0, &enginev1.SynthRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var segs []string
	if err := json.Unmarshal([]byte(jsonOut), &segs); err != nil {
		t.Fatal(err)
	}
	// Single-character table wins over characters for a one-letter text.
	if len(segs) == 0 || segs[0] == "" {
		t.Fatalf("segments = %v", segs)
	}
	if want := hex.EncodeToString([]byte{0xcb, 0xd5}); !strings.HasPrefix(segs[0], want) {
		t.Fatalf("q encoded = %v, want prefix %s (ку in KOI8-R)", segs, want)
	}
	jsonOut, err = eng.encodeSegments("замок", 0, &enginev1.SynthRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(jsonOut, "dac12bcdcfcb") {
		t.Fatalf("dictionary encoding = %s, want stress on second syllable", jsonOut)
	}
}

func nfNewNativeEngine(t *testing.T, cfg config) *newfon {
	t.Helper()
	b := newNativeBackend(cfg)
	if b.initErr != nil {
		t.Fatalf("newNativeBackend: %v", b.initErr)
	}
	eng := newEngineWithBackend(cfg, b)
	t.Cleanup(func() { _ = b.shutdown(context.Background()) })
	return eng
}

func TestNativeTextParityFixture(t *testing.T) {
	data, err := os.ReadFile(parityFixturePath)
	if err != nil {
		t.Fatalf("read %s: %v", parityFixturePath, err)
	}
	var fixture tpFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	if len(fixture.Cases) != parityCaseCount {
		t.Fatalf("fixture has %d cases, want %d", len(fixture.Cases), parityCaseCount)
	}
	for _, tc := range fixture.Cases {
		tc := tc
		t.Run(tc.Name, func(t *testing.T) {
			cfg := defaultConfig()
			for k, v := range tc.Characters {
				cfg.Characters[strings.ToLower(k)] = v
			}
			for k, v := range tc.SingleCharacters {
				cfg.SingleCharacters[strings.ToLower(k)] = v
			}
			for k, v := range tc.Dictionary {
				cfg.Dictionary[k] = strings.ReplaceAll(v, string(combiningAcute), "+")
			}
			b := newNativeBackend(cfg)
			if b.initErr != nil {
				t.Fatalf("newNativeBackend: %v", b.initErr)
			}
			defer b.shutdown(context.Background())
			eng := newEngineWithBackend(cfg, b)
			jsonOut, err := eng.encodeSegments(strings.TrimSpace(tc.Input), 0, &enginev1.SynthRequest{})
			if err != nil {
				t.Fatalf("encodeSegments: %v", err)
			}
			var got []string
			if err := json.Unmarshal([]byte(jsonOut), &got); err != nil {
				t.Fatalf("decode segments %q: %v", jsonOut, err)
			}
			if len(got) != len(tc.EncodedHex) {
				t.Fatalf("segments = %v, want fixture %v", got, tc.EncodedHex)
			}
			for i := range got {
				if got[i] != tc.EncodedHex[i] {
					t.Errorf("segment %d encoded = %s, want fixture %s", i, got[i], tc.EncodedHex[i])
				}
			}
		})
	}
}

func TestNativeRulexIfProvided(t *testing.T) {
	db := strings.TrimSpace(os.Getenv("NEWFON_TEST_RULEX_DB"))
	if db == "" {
		t.Skip("NEWFON_TEST_RULEX_DB not set")
	}
	cfg := defaultConfig()
	cfg.UseRulex = true
	cfg.RulexDictionary = db
	b := newNativeBackend(cfg)
	if b.initErr != nil {
		t.Fatalf("newNativeBackend: %v", b.initErr)
	}
	defer b.shutdown(context.Background())
	if !b.rulexAvailable() {
		t.Fatal("rulex dictionary present but engine reports unavailable")
	}
	eng := newEngineWithBackend(cfg, b)
	jsonOut, err := eng.encodeSegments("Молоко и корова.", 0, &enginev1.SynthRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(jsonOut, "2b") {
		t.Fatalf("rulex encoding = %s, expected stress marker 2b", jsonOut)
	}

	noRulex := defaultConfig()
	plain := nfNativeSynth(t, nfNewNativeEngine(t, noRulex), &enginev1.SynthRequest{Text: "Молоко и корова."})
	withRulex := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "Молоко и корова."})
	if bytes.Equal(plain, withRulex) {
		t.Fatal("RuLex did not change synthesized PCM")
	}
}

func TestNativeSSMLStrip(t *testing.T) {
	if got := ssml.Strip(`<speak>да &amp; нет</speak>`); got != "да & нет" {
		t.Fatalf("ssml.Strip = %q", got)
	}
}
