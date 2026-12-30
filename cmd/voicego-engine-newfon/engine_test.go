//go:build !linux || !newfon_real || !cgo

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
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

type nfSink struct {
	mu       sync.Mutex
	chunks   []nfSinkChunk
	marks    []string
	progress []uint32
	onWrite  func([]byte) error
}

func (s *nfSink) WritePCM(data []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	if s.onWrite != nil {
		if err := s.onWrite(data); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chunks = append(s.chunks, nfSinkChunk{
		data: append([]byte(nil), data...), rate: rate, channels: channels, format: format,
	})
	return nil
}

func (s *nfSink) Mark(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marks = append(s.marks, name)
	return nil
}

func (s *nfSink) Progress(percent uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress = append(s.progress, percent)
	return nil
}

func (s *nfSink) snapshot() []nfSinkChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	chunks := make([]nfSinkChunk, len(s.chunks))
	copy(chunks, s.chunks)
	return chunks
}

func (s *nfSink) allPCM() []byte {
	chunks := s.snapshot()
	var pcm []byte
	for _, chunk := range chunks {
		pcm = append(pcm, chunk.data...)
	}
	return pcm
}

func (s *nfSink) totalFrames() int {
	frames := 0
	for _, chunk := range s.snapshot() {
		frames += len(chunk.data) / 2
	}
	return frames
}

type nfFakeBackend struct {
	mu            sync.Mutex
	library       string
	reentrantFlag bool
	synthesizeFn  func(ctx context.Context, cfg config, voice int, segments [][]byte, req *enginev1.SynthRequest, stream *pcmStream) error
	lookupFn      func(ctx context.Context, word string) (string, bool, error)
	shutdownFn    func(ctx context.Context) error

	synthCalls    int
	lookupCalls   []string
	shutdownCalls int
}

func nfNewFakeBackend() *nfFakeBackend {
	return &nfFakeBackend{library: "fake-newfon-library", reentrantFlag: true}
}

func (b *nfFakeBackend) libraryVersion() string { return b.library }
func (b *nfFakeBackend) reentrant() bool        { return b.reentrantFlag }

func (b *nfFakeBackend) synthesize(ctx context.Context, cfg config, voice int, segments [][]byte, req *enginev1.SynthRequest, stream *pcmStream) error {
	b.mu.Lock()
	b.synthCalls++
	fn := b.synthesizeFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg, voice, segments, req, stream)
	}
	return stream.writeInt8([]int8{100, -100})
}

func (b *nfFakeBackend) lookup(ctx context.Context, word string) (string, bool, error) {
	b.mu.Lock()
	b.lookupCalls = append(b.lookupCalls, word)
	fn := b.lookupFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, word)
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return "", false, nil
}

func (b *nfFakeBackend) shutdown(ctx context.Context) error {
	b.mu.Lock()
	b.shutdownCalls++
	fn := b.shutdownFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

func (b *nfFakeBackend) synthCallCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.synthCalls
}

func (b *nfFakeBackend) lookupCallList() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.lookupCalls...)
}

func (b *nfFakeBackend) shutdownCallCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.shutdownCalls
}

func nfEngineWithBackend(cfg config, backend backend) *newfon {
	snapshot := cloneConfig(cfg)
	eng := &newfon{
		cfg:     snapshot,
		backend: backend,
		active:  make(map[string]context.CancelFunc),
	}
	warmResampler(coreSampleRate, snapshot.outputRate())
	return eng
}

func nfCloneSegments(segments [][]byte) [][]byte {
	cloned := make([][]byte, len(segments))
	for i, segment := range segments {
		cloned[i] = append([]byte(nil), segment...)
	}
	return cloned
}

func nfDecodePCM16(t *testing.T, data []byte) []int16 {
	t.Helper()
	if len(data)%2 != 0 {
		t.Fatalf("PCM byte length %d is not frame aligned", len(data))
	}
	samples := make([]int16, len(data)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(data[i*2:]))
	}
	return samples
}

func nfAssertFormat(t *testing.T, sink *nfSink, wantRate uint32) []nfSinkChunk {
	t.Helper()
	chunks := sink.snapshot()
	if len(chunks) == 0 {
		t.Fatal("no PCM chunks received")
	}
	for i, chunk := range chunks {
		if chunk.rate != wantRate {
			t.Fatalf("chunk %d rate = %d, want %d", i, chunk.rate, wantRate)
		}
		if chunk.channels != 1 {
			t.Fatalf("chunk %d channels = %d, want 1", i, chunk.channels)
		}
		if chunk.format != enginev1.PCMFormat_PCM_S16LE {
			t.Fatalf("chunk %d format = %v, want S16LE", i, chunk.format)
		}
		if len(chunk.data) == 0 || len(chunk.data)%2 != 0 {
			t.Fatalf("chunk %d byte length = %d, want non-empty even", i, len(chunk.data))
		}
	}
	return chunks
}

func nfWaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func nfWaitError(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

func nfRecordedSegments(t *testing.T, cfg config, req *enginev1.SynthRequest, fake *nfFakeBackend) ([]string, *nfSink, error) {
	t.Helper()
	var raw [][]byte
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, segments [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		raw = nfCloneSegments(segments)
		return nil
	}
	eng := nfEngineWithBackend(cfg, fake)
	sink := &nfSink{}
	err := eng.Synthesize(context.Background(), req, sink)
	decoded := make([]string, len(raw))
	for i, segment := range raw {
		decoded[i] = decodeNewfonKOI8R(t, segment)
	}
	return decoded, sink, err
}

// TestEngineMetadata checks the advertised metadata and validation contract.
func TestEngineMetadata(t *testing.T) {
	cfg := defaultConfig()
	fake := nfNewFakeBackend()
	fake.library = "fake-newfon-library 1.2.3"
	fake.reentrantFlag = true
	eng := nfEngineWithBackend(cfg, fake)
	ctx := context.Background()

	info, err := eng.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.GetName() != "newfon" || info.GetPluginVersion() != "0.6.0" {
		t.Errorf("identity = %q %q", info.GetName(), info.GetPluginVersion())
	}
	if info.GetLibraryVersion() != "fake-newfon-library 1.2.3" {
		t.Errorf("library version = %q", info.GetLibraryVersion())
	}
	if info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Errorf("default format = %v", info.GetDefaultFormat())
	}
	if info.GetDefaultVoice() != "newfon-male-1" || info.GetDefaultLanguage() != "ru" {
		t.Errorf("defaults = %q %q", info.GetDefaultVoice(), info.GetDefaultLanguage())
	}
	if info.GetDefaultPunctuation() != "" {
		t.Errorf("default punctuation = %q, want empty", info.GetDefaultPunctuation())
	}
	caps := info.GetCaps()
	if caps == nil {
		t.Fatal("nil capabilities")
	}
	if !caps.GetSupportsCancel() || !caps.GetSupportsPitchRange() || !caps.GetSupportsSpelling() {
		t.Errorf("caps missing supported features: %+v", caps)
	}
	if !caps.GetReentrantSynthesis() {
		t.Error("reentrant synthesis not reported")
	}
	if caps.GetSupportsSsml() {
		t.Error("SupportsSsml must be false")
	}
	if caps.GetSharingMode() != enginev1.SharingMode_SHARING_SHARED {
		t.Errorf("sharing mode = %v", caps.GetSharingMode())
	}

	fake.reentrantFlag = false
	info, err = eng.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.GetCaps().GetReentrantSynthesis() {
		t.Error("reentrant synthesis should reflect backend")
	}

	langs, err := eng.Languages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(langs) != 1 || langs[0].GetCode() != "ru" || langs[0].GetName() != "Russian" {
		t.Fatalf("languages = %+v", langs)
	}

	voicesList, err := eng.Voices(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"newfon-male-1", "newfon-female-1", "newfon-male-2", "newfon-female-2"}
	wantGenders := []string{"male", "female", "male", "female"}
	if len(voicesList) != len(wantNames) {
		t.Fatalf("voices len = %d, want %d", len(voicesList), len(wantNames))
	}
	for i, voice := range voicesList {
		if voice.GetName() != wantNames[i] || voice.GetLanguage() != "ru" || voice.GetGender() != wantGenders[i] {
			t.Errorf("voice %d = %+v", i, voice)
		}
		if voice.GetSampleRate() != 10000 {
			t.Errorf("voice %d sample rate = %d, want 10000", i, voice.GetSampleRate())
		}
	}
	for _, query := range []string{"ru", "ru-RU", ""} {
		filtered, err := eng.Voices(ctx, query)
		if err != nil || len(filtered) != 4 {
			t.Errorf("Voices(%q) = %d, %v", query, len(filtered), err)
		}
	}
	for _, query := range []string{"en", "de"} {
		filtered, err := eng.Voices(ctx, query)
		if err != nil || len(filtered) != 0 {
			t.Errorf("Voices(%q) = %d, %v, want empty", query, len(filtered), err)
		}
	}

	cfg48 := defaultConfig()
	cfg48.SampleRate = 48000
	eng48 := nfEngineWithBackend(cfg48, nfNewFakeBackend())
	voices48, err := eng48.Voices(ctx, "ru")
	if err != nil {
		t.Fatal(err)
	}
	for i, voice := range voices48 {
		if voice.GetSampleRate() != 48000 {
			t.Errorf("48k voice %d sample rate = %d", i, voice.GetSampleRate())
		}
	}

	validCases := []*enginev1.ValidateRequest{
		{},
		{Voice: "newfon-male-1", Language: "ru"},
		{Voice: "NEWFON-FEMALE-2", Language: "ru-RU"},
	}
	for _, req := range validCases {
		res, err := eng.Validate(ctx, req)
		if err != nil || !res.GetValid() || len(res.GetMissing()) != 0 {
			t.Errorf("Validate(%+v) = %+v, %v, want valid", req, res, err)
		}
	}
	invalidCases := []struct {
		req     *enginev1.ValidateRequest
		missing string
	}{
		{&enginev1.ValidateRequest{Voice: "unknown", Language: "ru"}, "voice unknown"},
		{&enginev1.ValidateRequest{Voice: "newfon-male-1", Language: "en"}, "language en"},
		{&enginev1.ValidateRequest{Voice: "unknown", Language: "en"}, "voice unknown"},
	}
	for _, tc := range invalidCases {
		res, err := eng.Validate(ctx, tc.req)
		if err != nil {
			t.Fatal(err)
		}
		if res.GetValid() || res.GetDetail() == "" {
			t.Errorf("Validate(%+v) = %+v, want invalid with detail", tc.req, res)
		}
		found := false
		for _, missing := range res.GetMissing() {
			if missing == tc.missing {
				found = true
			}
		}
		if !found {
			t.Errorf("Validate(%+v) missing = %v, want %q", tc.req, res.GetMissing(), tc.missing)
		}
	}
}

func TestEngineConformance(t *testing.T) {
	enginetest.CheckEngine(t, newEngine(defaultConfig()))
}

func TestSynthesizeSegmentation(t *testing.T) {
	cfg := defaultConfig()
	fake := nfNewFakeBackend()
	var gotVoice int
	var got [][]byte
	fake.synthesizeFn = func(_ context.Context, _ config, voice int, segments [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		gotVoice = voice
		got = nfCloneSegments(segments)
		return nil
	}
	eng := nfEngineWithBackend(cfg, fake)
	sink := &nfSink{}
	text := strings.Repeat("а", 300)
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: text}, sink); err != nil {
		t.Fatal(err)
	}
	if gotVoice != 0 {
		t.Errorf("default voice index = %d, want 0", gotVoice)
	}
	if len(got) != 2 {
		t.Fatalf("segments = %d, want 2", len(got))
	}
	if decoded := decodeNewfonKOI8R(t, got[0]); len([]rune(decoded)) != 160 {
		t.Errorf("first segment rune len = %d, want 160", len([]rune(decoded)))
	}
	if decoded := decodeNewfonKOI8R(t, got[1]); len([]rune(decoded)) != 140 {
		t.Errorf("second segment rune len = %d, want 140", len([]rune(decoded)))
	}
	if len(sink.snapshot()) != 0 {
		t.Error("recording backend wrote PCM unexpectedly")
	}
}

func TestSynthesizeSSMLStripping(t *testing.T) {
	cfg := defaultConfig()
	cases := []struct {
		name         string
		markup       string
		wantStripped string
		wantDecoded  string
	}{
		{
			"sentences and entity",
			`<speak><s>Один &amp; два.</s><s>Три<mark name="m"/>.</s></speak>`,
			"Один & два.Три.",
			"Один & два.Три.",
		},
		{"break concatenation", `<speak>Один<br/>два</speak>`, "Одиндва", "Одиндва"},
		{"comment", `да<!-- x -->нет`, "данет", "данет"},
		{"cdata", `до<![CDATA[скрыто]]>нет`, "донет", "донет"},
		{"doctype and pi", `<?xml version="1.0"?><!DOCTYPE speak><speak>да</speak>`, "да", "да"},
		{"unknown entity", `да&bogus;нет`, "данет", "данет"},
		{"control characters", "да\x01\tнет\n", "да\tнет\n", "да нет"},
		{"malformed unclosed tag", "<speak>да < нет &bogus;", "да < нет ", "да < нет"},
		{"entities decoded", `&lt;&gt;&amp;&quot;&apos;&nbsp;&#1088;&#x41;`, "<>&\"' рA", ""},
		{"bare angle and amp", "a < b & c", "a < b & c", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ssml.Strip(tc.markup); got != tc.wantStripped {
				t.Fatalf("ssml.Strip(%q) = %q, want %q", tc.markup, got, tc.wantStripped)
			}
			withSSML, _, err := nfRecordedSegments(t, cfg, &enginev1.SynthRequest{Text: tc.markup, Ssml: true}, nfNewFakeBackend())
			if err != nil {
				t.Fatalf("Ssml=true: %v", err)
			}
			withoutSSML, _, err := nfRecordedSegments(t, cfg, &enginev1.SynthRequest{Text: ssml.Strip(tc.markup)}, nfNewFakeBackend())
			if err != nil {
				t.Fatalf("Ssml=false: %v", err)
			}
			if !reflect.DeepEqual(withSSML, withoutSSML) {
				t.Fatalf("SSML segments = %q, stripped segments = %q", withSSML, withoutSSML)
			}
			if tc.wantDecoded != "" {
				if joined := strings.Join(withSSML, ""); joined != tc.wantDecoded {
					t.Errorf("decoded = %q, want %q", joined, tc.wantDecoded)
				}
			}
		})
	}

	t.Run("empty markup emits nothing", func(t *testing.T) {
		fake := nfNewFakeBackend()
		eng := nfEngineWithBackend(cfg, fake)
		sink := &nfSink{}
		req := &enginev1.SynthRequest{Text: "<speak> </speak>", Ssml: true}
		if err := eng.Synthesize(context.Background(), req, sink); err != nil {
			t.Fatal(err)
		}
		if fake.synthCallCount() != 0 || len(sink.snapshot()) != 0 {
			t.Fatalf("empty markup invoked backend=%d sink=%d", fake.synthCallCount(), len(sink.snapshot()))
		}
	})
}

func TestSynthesizeSpellingAndText(t *testing.T) {
	cfg := defaultConfig()
	cases := []struct {
		name     string
		text     string
		spelling bool
		kind     enginev1.UtteranceKind
		want     string
	}{
		{"normal", "да", false, enginev1.UtteranceKind_UTTERANCE_KIND_TEXT, "да"},
		{"spelling", "да", true, enginev1.UtteranceKind_UTTERANCE_KIND_TEXT, "дэ а"},
		{"latin unspelled", "ab", false, enginev1.UtteranceKind_UTTERANCE_KIND_TEXT, "ab"},
		{"spelling latin", "ab", true, enginev1.UtteranceKind_UTTERANCE_KIND_TEXT, "эй би"},
		{"char kind", "ab", false, enginev1.UtteranceKind_UTTERANCE_KIND_CHAR, "эй би"},
		{"single letter", "б", false, enginev1.UtteranceKind_UTTERANCE_KIND_TEXT, "бэ"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := nfNewFakeBackend()
			segments, _, err := nfRecordedSegments(t, cfg, &enginev1.SynthRequest{
				Text: tc.text, Spelling: tc.spelling, Kind: tc.kind,
			}, fake)
			if err != nil {
				t.Fatal(err)
			}
			if len(segments) != 1 || segments[0] != tc.want {
				t.Fatalf("segments = %q, want [%q]", segments, tc.want)
			}
		})
	}

	for _, text := range []string{"", "   ", "\t\n"} {
		fake := nfNewFakeBackend()
		eng := nfEngineWithBackend(cfg, fake)
		sink := &nfSink{}
		req := &enginev1.SynthRequest{Text: text, Spelling: true}
		if err := eng.Synthesize(context.Background(), req, sink); err != nil {
			t.Errorf("Synthesize(%q): %v", text, err)
		}
		if fake.synthCallCount() != 0 || len(sink.snapshot()) != 0 {
			t.Errorf("whitespace %q called backend=%d sink=%d", text, fake.synthCallCount(), len(sink.snapshot()))
		}
	}

	fake := nfNewFakeBackend()
	eng := nfEngineWithBackend(cfg, fake)
	for _, req := range []*enginev1.SynthRequest{
		{Text: "да", Voice: "unknown"},
		{Text: "да", Language: "en"},
	} {
		err := eng.Synthesize(context.Background(), req, &nfSink{})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("Synthesize(%+v) error = %v, want InvalidArgument", req, err)
		}
	}
	if fake.synthCallCount() != 0 {
		t.Fatal("invalid request reached backend")
	}
}

func TestSynthesizeLookupAndDictionary(t *testing.T) {
	cfg := defaultConfig()
	cfg.Dictionary = map[string]string{"молоко": "мо+ло+ко"}
	cfg.Characters["ѣ"] = "е"
	fake := nfNewFakeBackend()
	fake.lookupFn = func(_ context.Context, word string) (string, bool, error) {
		switch word {
		case "замок":
			return "за+мок", true, nil
		case "хлебъ":
			return "хле+бъ", true, nil
		}
		return "", false, nil
	}
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, segments [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		return nil
	}
	eng := nfEngineWithBackend(cfg, fake)
	sink := &nfSink{}
	req := &enginev1.SynthRequest{Text: "Замок молоко хлѣбъ"}
	if err := eng.Synthesize(context.Background(), req, sink); err != nil {
		t.Fatal(err)
	}
	if calls := fake.lookupCallList(); !reflect.DeepEqual(calls, []string{"замок", "хлебъ"}) {
		t.Fatalf("lookup calls = %v, want [замок хлебъ]", calls)
	}

	// Verify the encoded pronunciation through the recording helper.
	segments, _, err := nfRecordedSegments(t, cfg, &enginev1.SynthRequest{Text: "Замок молоко хлѣбъ"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 1 || segments[0] != "за+мок мо+ло+ко хле+бъ" {
		t.Fatalf("segments = %q", segments)
	}

	// Explicit stress bypasses dictionary and lookup.
	fake.lookupCalls = nil
	segments, _, err = nfRecordedSegments(t, cfg, &enginev1.SynthRequest{Text: "мо́локо"}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 1 || segments[0] != "мо+локо" {
		t.Fatalf("explicit stress segments = %q", segments)
	}
	if calls := fake.lookupCallList(); len(calls) != 0 {
		t.Fatalf("explicit stress lookup calls = %v", calls)
	}
}

func TestSynthesizeLookupErrorAndIDReuse(t *testing.T) {
	cfg := defaultConfig()
	sentinel := errors.New("lookup failed")
	fake := nfNewFakeBackend()
	fake.lookupFn = func(_ context.Context, word string) (string, bool, error) {
		if word == "слово" {
			return "", false, sentinel
		}
		return "", false, nil
	}
	eng := nfEngineWithBackend(cfg, fake)
	sink := &nfSink{}
	req := &enginev1.SynthRequest{Text: "слово", UtteranceId: "lookup-error"}
	err := eng.Synthesize(context.Background(), req, sink)
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
	if fake.synthCallCount() != 0 || len(sink.snapshot()) != 0 {
		t.Fatalf("lookup error invoked backend=%d wrote=%d", fake.synthCallCount(), len(sink.snapshot()))
	}
	fake.lookupFn = nil
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, segments [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		return nil
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да", UtteranceId: "lookup-error"}, &nfSink{}); err != nil {
		t.Fatalf("ID not reusable after lookup error: %v", err)
	}
}

func TestSynthesizeLookupCancellation(t *testing.T) {
	cfg := defaultConfig()
	entered := make(chan struct{})
	fake := nfNewFakeBackend()
	fake.lookupFn = func(ctx context.Context, _ string) (string, bool, error) {
		close(entered)
		<-ctx.Done()
		return "", false, ctx.Err()
	}
	eng := nfEngineWithBackend(cfg, fake)
	done := make(chan error, 1)
	go func() {
		done <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "слово", UtteranceId: "lookup-cancel",
		}, &nfSink{})
	}()
	nfWaitSignal(t, entered, "lookup entry")
	accepted, err := eng.Cancel(context.Background(), "lookup-cancel")
	if err != nil || !accepted {
		t.Fatalf("Cancel = %v, %v, want true", accepted, err)
	}
	err = nfWaitError(t, done, "cancelled lookup synthesis")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if fake.synthCallCount() != 0 {
		t.Fatal("cancelled lookup reached backend synthesize")
	}
}

func TestSynthesizeVolumeAndPCMFormat(t *testing.T) {
	cfg := defaultConfig()
	cases := []struct {
		volume int32
		want   []int16
	}{
		{0, []int16{25600, -32768, 2560}},
		{50, []int16{32767, -32768, 3840}},
		{100, []int16{32767, -32768, 5120}},
		{150, []int16{32767, -32768, 5120}},
		{-100, []int16{0, 0, 0}},
		{-150, []int16{0, 0, 0}},
	}
	for _, tc := range cases {
		fake := nfNewFakeBackend()
		fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
			return stream.writeInt8([]int8{100, -128, 10})
		}
		eng := nfEngineWithBackend(cfg, fake)
		sink := &nfSink{}
		req := &enginev1.SynthRequest{Text: "да", Volume: tc.volume}
		if err := eng.Synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("volume %d: %v", tc.volume, err)
		}
		chunks := nfAssertFormat(t, sink, 10000)
		if len(chunks) != 1 {
			t.Fatalf("volume %d: chunks = %d, want 1", tc.volume, len(chunks))
		}
		samples := nfDecodePCM16(t, sink.allPCM())
		if !reflect.DeepEqual(samples, tc.want) {
			t.Errorf("volume %d samples = %v, want %v", tc.volume, samples, tc.want)
		}
	}
}

func nfBlockStream(stream *pcmStream, samples []int8, block int) error {
	for start := 0; start < len(samples); start += block {
		end := start + block
		if end > len(samples) {
			end = len(samples)
		}
		if err := stream.writeInt8(samples[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func TestSynthesizeRateContentAndDuration(t *testing.T) {
	coreSamples := 2000
	const (
		toneHz    = 440.0
		amplitude = 25600.0
		inputDur  = 0.2
	)
	input16 := sineInput(coreSamples, testCoreRate, toneHz, 100)
	input8 := make([]int8, len(input16))
	for i, sample := range input16 {
		input8[i] = int8(sample)
	}
	for _, rate := range []uint32{8000, 12345, 48000, 96000} {
		t.Run(nfItoa(int(rate)), func(t *testing.T) {
			cfg := defaultConfig()
			cfg.SampleRate = int(rate)
			fake := nfNewFakeBackend()
			fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
				return nfBlockStream(stream, input8, 200)
			}
			eng := nfEngineWithBackend(cfg, fake)
			sink := &nfSink{}
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, sink); err != nil {
				t.Fatalf("rate %d: %v", rate, err)
			}
			chunks := nfAssertFormat(t, sink, rate)
			for i, chunk := range chunks {
				if frames := len(chunk.data) / 2; frames > maxResamplerOutFrames {
					t.Errorf("chunk %d frames = %d, want <= %d", i, frames, maxResamplerOutFrames)
				}
			}
			samples := nfDecodePCM16(t, sink.allPCM())
			wantFrames := expectedOutputFrames(int64(coreSamples), coreSampleRate, rate)
			if int64(len(samples)) != wantFrames {
				t.Fatalf("rate %d frames = %d, want %d", rate, len(samples), wantFrames)
			}
			duration := float64(len(samples)) / float64(rate)
			if math.Abs(duration-inputDur) > 1/float64(rate)+1e-9 {
				t.Errorf("rate %d duration = %.6fs, want %.6fs", rate, duration, inputDur)
			}
			window := interiorWindow(samples, rate, 0.05, 0.1)
			amp := goertzelAmplitude(window, toneHz, float64(rate))
			if math.Abs(amp-amplitude) > amplitude*0.08 {
				t.Errorf("rate %d tone amplitude = %.1f, want %.1f +/-8%%", rate, amp, amplitude)
			}
			spurious := goertzelAmplitude(window, 1000, float64(rate))
			if spurious > amplitude*0.1 {
				t.Errorf("rate %d spurious 1000 Hz amplitude = %.1f, want <= %.1f", rate, spurious, amplitude*0.1)
			}
		})
	}
}

func nfItoa(value int) string {
	if value == 0 {
		return "0"
	}
	neg := value < 0
	if neg {
		value = -value
	}
	var buf [20]byte
	pos := len(buf)
	for value > 0 {
		pos--
		buf[pos] = byte('0' + value%10)
		value /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

func TestSynthesizeBackendErrorNoFlush(t *testing.T) {
	cfg := defaultConfig()
	cfg.SampleRate = 8000
	block := make([]int8, 200)
	writeBlock := func(stream *pcmStream) error {
		return nfBlockStream(stream, block, 200)
	}
	sentinel := errors.New("backend failure")
	failFake := nfNewFakeBackend()
	failFake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
		if err := writeBlock(stream); err != nil {
			return err
		}
		return sentinel
	}
	eng := nfEngineWithBackend(cfg, failFake)
	sink := &nfSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, sink); !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
	nfAssertFormat(t, sink, 8000)
	partial := sink.totalFrames()
	wantFrames := expectedOutputFrames(200, coreSampleRate, 8000)
	if partial <= 0 || partial >= int(wantFrames) {
		t.Fatalf("error path frames = %d, want partial below flush total %d", partial, wantFrames)
	}

	okFake := nfNewFakeBackend()
	okFake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
		return writeBlock(stream)
	}
	engOK := nfEngineWithBackend(cfg, okFake)
	okSink := &nfSink{}
	if err := engOK.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, okSink); err != nil {
		t.Fatal(err)
	}
	nfAssertFormat(t, okSink, 8000)
	if frames := okSink.totalFrames(); frames != int(wantFrames) {
		t.Fatalf("success path frames = %d, want %d", frames, wantFrames)
	}
}

func TestSynthesizeSinkError(t *testing.T) {
	cfg := defaultConfig()
	cfg.SampleRate = 8000
	sentinel := errors.New("sink write failed")
	block := make([]int8, 200)
	fake := nfNewFakeBackend()
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
		return nfBlockStream(stream, block, 200)
	}
	eng := nfEngineWithBackend(cfg, fake)
	sink := &nfSink{onWrite: func([]byte) error { return sentinel }}
	err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да", UtteranceId: "sink-error"}, sink)
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
	if len(sink.snapshot()) != 0 {
		t.Fatal("failed sink write was recorded")
	}
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		return nil
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да", UtteranceId: "sink-error"}, &nfSink{}); err != nil {
		t.Fatalf("ID not reusable after sink error: %v", err)
	}
}

func TestSynthesizeCancelDuringWrite(t *testing.T) {
	cfg := defaultConfig()
	cfg.SampleRate = 8000
	block := make([]int8, 200)
	var eng *newfon
	fake := nfNewFakeBackend()
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
		if err := nfBlockStream(stream, block, 200); err != nil {
			return err
		}
		return nil
	}
	eng = nfEngineWithBackend(cfg, fake)
	var cancelResults []bool
	var cancelErr error
	sink := &nfSink{}
	sink.onWrite = func([]byte) error {
		first, err := eng.Cancel(context.Background(), "cancel-write")
		if err != nil {
			cancelErr = err
			return err
		}
		second, err := eng.Cancel(context.Background(), "cancel-write")
		if err != nil {
			cancelErr = err
			return err
		}
		cancelResults = append(cancelResults, first, second)
		return nil
	}
	err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "да", UtteranceId: "cancel-write",
	}, sink)
	if cancelErr != nil {
		t.Fatalf("Cancel error: %v", cancelErr)
	}
	if !reflect.DeepEqual(cancelResults, []bool{true, false}) {
		t.Fatalf("cancel results = %v, want [true false]", cancelResults)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Synthesize error = %v, want context.Canceled", err)
	}
	chunks := nfAssertFormat(t, sink, 8000)
	if len(chunks) != 1 {
		t.Fatalf("chunks = %d, want 1", len(chunks))
	}
	frames := sink.totalFrames()
	wantFrames := expectedOutputFrames(200, coreSampleRate, 8000)
	if frames <= 0 || frames >= int(wantFrames) {
		t.Fatalf("cancelled frames = %d, want partial below %d", frames, wantFrames)
	}
	if accepted, err := eng.Cancel(context.Background(), "cancel-write"); err != nil || accepted {
		t.Fatalf("Cancel after return = %v, %v, want false", accepted, err)
	}
}

func TestSynthesizeParentContextCancellation(t *testing.T) {
	cfg := defaultConfig()
	cfg.SampleRate = 8000
	block := make([]int8, 200)
	fake := nfNewFakeBackend()
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
		return nfBlockStream(stream, block, 200)
	}
	eng := nfEngineWithBackend(cfg, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := &nfSink{}
	called := false
	sink.onWrite = func([]byte) error {
		if !called {
			called = true
			cancel()
		}
		return nil
	}
	err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: "да", UtteranceId: "parent-cancel"}, sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if len(sink.snapshot()) != 1 {
		t.Fatalf("chunks = %d, want 1", len(sink.snapshot()))
	}
}

func TestSynthesizeDuplicateIDAndReuse(t *testing.T) {
	cfg := defaultConfig()
	fake := nfNewFakeBackend()
	started := make(chan struct{})
	release := make(chan struct{})
	fake.synthesizeFn = func(ctx context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		close(started)
		<-release
		return ctx.Err()
	}
	eng := nfEngineWithBackend(cfg, fake)
	first := make(chan error, 1)
	go func() {
		first <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "да", UtteranceId: "dup",
		}, &nfSink{})
	}()
	nfWaitSignal(t, started, "first synthesis entry")
	err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "нет", UtteranceId: "dup",
	}, &nfSink{})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate error = %v, want AlreadyExists", err)
	}
	if calls := fake.synthCallCount(); calls != 1 {
		t.Fatalf("backend synth calls = %d, want 1", calls)
	}
	close(release)
	if err := nfWaitError(t, first, "first synthesis"); err != nil {
		t.Fatalf("first synthesis: %v", err)
	}
	fake.synthesizeFn = nil
	sink := &nfSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "да", UtteranceId: "dup",
	}, sink); err != nil {
		t.Fatalf("reuse after completion: %v", err)
	}
	if calls := fake.synthCallCount(); calls != 2 {
		t.Fatalf("backend synth calls after reuse = %d, want 2", calls)
	}
}

func TestSynthesizeConcurrentIndependent(t *testing.T) {
	cfg := defaultConfig()
	fake := nfNewFakeBackend()
	eng := nfEngineWithBackend(cfg, fake)
	const workers = 8
	errs := make([]error, workers)
	sinks := make([]*nfSink, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			sink := &nfSink{}
			sinks[i] = sink
			req := &enginev1.SynthRequest{
				Text:        strings.Repeat("слово ", i+1),
				UtteranceId: "parallel-" + nfItoa(i),
				Voice:       voices[i%len(voices)].name,
			}
			errs[i] = eng.Synthesize(context.Background(), req, sink)
		}()
	}
	wg.Wait()
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Errorf("worker %d: %v", i, errs[i])
			continue
		}
		nfAssertFormat(t, sinks[i], 10000)
		if frames := sinks[i].totalFrames(); frames != 2 {
			t.Errorf("worker %d frames = %d, want 2", i, frames)
		}
	}
	if calls := fake.synthCallCount(); calls != workers {
		t.Errorf("backend synth calls = %d, want %d", calls, workers)
	}
}

func TestShutdownIdempotentAndRejectsWork(t *testing.T) {
	fake := nfNewFakeBackend()
	fake.shutdownFn = func(context.Context) error {
		time.Sleep(20 * time.Millisecond)
		return nil
	}
	eng := nfEngineWithBackend(defaultConfig(), fake)
	const callers = 5
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- eng.Shutdown(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("Shutdown error = %v", err)
		}
	}
	if err := eng.Shutdown(context.Background()); err != nil {
		t.Errorf("sequential Shutdown error = %v", err)
	}
	if calls := fake.shutdownCallCount(); calls != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", calls)
	}
	for _, text := range []string{"да", "   "} {
		err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: text}, &nfSink{})
		if status.Code(err) != codes.FailedPrecondition {
			t.Errorf("Synthesize(%q) after shutdown error = %v, want FailedPrecondition", text, err)
		}
	}
	if accepted, err := eng.Cancel(context.Background(), "anything"); err != nil || accepted {
		t.Errorf("Cancel after shutdown = %v, %v, want false", accepted, err)
	}
	if calls := fake.synthCallCount(); calls != 0 {
		t.Errorf("backend synthesize calls after shutdown = %d, want 0", calls)
	}
}

func TestShutdownCancelsAndWaitsForInFlight(t *testing.T) {
	fake := nfNewFakeBackend()
	started := make(chan struct{})
	cancelObserved := make(chan struct{})
	release := make(chan struct{})
	var orderMu sync.Mutex
	var order []string
	recordOrder := func(entry string) {
		orderMu.Lock()
		order = append(order, entry)
		orderMu.Unlock()
	}
	fake.synthesizeFn = func(ctx context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		close(started)
		<-ctx.Done()
		close(cancelObserved)
		<-release
		recordOrder("synth-return")
		return ctx.Err()
	}
	fake.shutdownFn = func(context.Context) error {
		recordOrder("backend-shutdown")
		return nil
	}
	eng := nfEngineWithBackend(defaultConfig(), fake)
	synthDone := make(chan error, 1)
	go func() {
		synthDone <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "да", UtteranceId: "live",
		}, &nfSink{})
	}()
	nfWaitSignal(t, started, "in-flight synthesis entry")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- eng.Shutdown(shutdownCtx)
	}()
	nfWaitSignal(t, cancelObserved, "active utterance cancellation")
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned before in-flight synthesis finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if calls := fake.shutdownCallCount(); calls != 0 {
		t.Fatalf("backend shutdown called early: %d", calls)
	}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, &nfSink{}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Synthesize during shutdown error = %v, want FailedPrecondition", err)
	}
	if accepted, err := eng.Cancel(context.Background(), "live"); err != nil || accepted {
		t.Fatalf("Cancel while shutting down = %v, %v, want false", accepted, err)
	}
	close(release)
	if err := nfWaitError(t, synthDone, "cancelled in-flight synthesis"); !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight error = %v, want context.Canceled", err)
	}
	if err := nfWaitError(t, shutdownDone, "shutdown completion"); err != nil {
		t.Fatalf("Shutdown error = %v", err)
	}
	orderMu.Lock()
	gotOrder := append([]string(nil), order...)
	orderMu.Unlock()
	if !reflect.DeepEqual(gotOrder, []string{"synth-return", "backend-shutdown"}) {
		t.Fatalf("shutdown order = %v", gotOrder)
	}
	if calls := fake.shutdownCallCount(); calls != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", calls)
	}
}

func TestShutdownTimeout(t *testing.T) {
	fake := nfNewFakeBackend()
	started := make(chan struct{})
	cancelObserved := make(chan struct{})
	release := make(chan struct{})
	fake.synthesizeFn = func(ctx context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		close(started)
		<-ctx.Done()
		close(cancelObserved)
		<-release
		return ctx.Err()
	}
	eng := nfEngineWithBackend(defaultConfig(), fake)
	synthDone := make(chan error, 1)
	go func() {
		synthDone <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "да", UtteranceId: "stuck",
		}, &nfSink{})
	}()
	nfWaitSignal(t, started, "stuck synthesis entry")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer shutdownCancel()
	err := eng.Shutdown(shutdownCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown error = %v, want DeadlineExceeded", err)
	}
	if calls := fake.shutdownCallCount(); calls != 0 {
		t.Fatalf("backend shutdown called despite timeout: %d", calls)
	}
	select {
	case <-cancelObserved:
	default:
		t.Fatal("Shutdown did not cancel active utterance before timing out")
	}
	// A later call while work is still in flight is also bounded by its own
	// context and must not release the backend early.
	secondCtx, secondCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer secondCancel()
	if err := eng.Shutdown(secondCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Shutdown error = %v, want DeadlineExceeded", err)
	}
	if calls := fake.shutdownCallCount(); calls != 0 {
		t.Fatalf("backend shutdown called while work in flight: %d", calls)
	}
	close(release)
	if synthErr := nfWaitError(t, synthDone, "stuck synthesis release"); !errors.Is(synthErr, context.Canceled) {
		t.Fatalf("in-flight error = %v, want context.Canceled", synthErr)
	}
	// Once in-flight work has drained, a fresh Shutdown observes the backend
	// shutdown result instead of a cached timeout error.
	err = eng.Shutdown(context.Background())
	if err != nil {
		t.Fatalf("Shutdown after in-flight drain error = %v", err)
	}
	if calls := fake.shutdownCallCount(); calls != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", calls)
	}
	if err := eng.Shutdown(context.Background()); err != nil {
		t.Fatalf("repeated Shutdown error = %v", err)
	}
	if calls := fake.shutdownCallCount(); calls != 1 {
		t.Fatalf("backend shutdown calls after repeat = %d, want 1", calls)
	}
}

func TestShutdownTimeoutCleanupRunsWhenInFlightFinishes(t *testing.T) {
	sentinel := errors.New("backend shutdown failed")
	fake := nfNewFakeBackend()
	started := make(chan struct{})
	release := make(chan struct{})
	backendCalled := make(chan struct{})
	var orderMu sync.Mutex
	var order []string
	recordOrder := func(entry string) {
		orderMu.Lock()
		order = append(order, entry)
		orderMu.Unlock()
	}
	fake.synthesizeFn = func(ctx context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		close(started)
		<-release
		recordOrder("synth-return")
		return ctx.Err()
	}
	fake.shutdownFn = func(context.Context) error {
		recordOrder("backend-shutdown")
		close(backendCalled)
		return sentinel
	}
	eng := nfEngineWithBackend(defaultConfig(), fake)
	synthDone := make(chan error, 1)
	go func() {
		synthDone <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "да", UtteranceId: "stuck",
		}, &nfSink{})
	}()
	nfWaitSignal(t, started, "stuck synthesis entry")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer shutdownCancel()
	if err := eng.Shutdown(shutdownCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown error = %v, want DeadlineExceeded", err)
	}
	if calls := fake.shutdownCallCount(); calls != 0 {
		t.Fatalf("backend shutdown called before in-flight finished: %d", calls)
	}
	close(release)
	if synthErr := nfWaitError(t, synthDone, "stuck synthesis release"); !errors.Is(synthErr, context.Canceled) {
		t.Fatalf("in-flight error = %v, want context.Canceled", synthErr)
	}
	// No later Shutdown call is needed: cleanup starts on its own once the
	// in-flight synthesis returns.
	nfWaitSignal(t, backendCalled, "background backend shutdown")
	if calls := fake.shutdownCallCount(); calls != 1 {
		t.Fatalf("backend shutdown calls after in-flight release = %d, want 1", calls)
	}
	orderMu.Lock()
	gotOrder := append([]string(nil), order...)
	orderMu.Unlock()
	if !reflect.DeepEqual(gotOrder, []string{"synth-return", "backend-shutdown"}) {
		t.Fatalf("shutdown order = %v", gotOrder)
	}
	// The background cleanup result is reported by later Shutdown calls and
	// the backend is not shut down twice.
	if err := eng.Shutdown(context.Background()); !errors.Is(err, sentinel) {
		t.Fatalf("Shutdown after background cleanup error = %v, want %v", err, sentinel)
	}
	if err := eng.Shutdown(context.Background()); !errors.Is(err, sentinel) {
		t.Fatalf("repeated Shutdown error = %v, want %v", err, sentinel)
	}
	if calls := fake.shutdownCallCount(); calls != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", calls)
	}
}

func TestShutdownReturnsBackendErrorOnce(t *testing.T) {
	sentinel := errors.New("backend shutdown failed")
	fake := nfNewFakeBackend()
	fake.shutdownFn = func(context.Context) error { return sentinel }
	eng := nfEngineWithBackend(defaultConfig(), fake)
	for i := 0; i < 2; i++ {
		err := eng.Shutdown(context.Background())
		if !errors.Is(err, sentinel) {
			t.Fatalf("Shutdown call %d error = %v, want %v", i, err, sentinel)
		}
	}
	if calls := fake.shutdownCallCount(); calls != 1 {
		t.Fatalf("backend shutdown calls = %d, want 1", calls)
	}
}

func TestConfigSnapshotImmutable(t *testing.T) {
	cfg := defaultConfig()
	cfg.Characters["@"] = "собака"
	cfg.Dictionary = map[string]string{"молоко": "мо+ло+ко"}
	fake := nfNewFakeBackend()
	var segments [][]byte
	var gotVoice int
	fake.synthesizeFn = func(_ context.Context, _ config, voice int, segs [][]byte, _ *enginev1.SynthRequest, _ *pcmStream) error {
		gotVoice = voice
		segments = nfCloneSegments(segs)
		return nil
	}
	eng := nfEngineWithBackend(cfg, fake)
	cfg.SampleRate = 48000
	cfg.DefaultVoice = "newfon-female-2"
	cfg.Characters["@"] = "изменено"
	cfg.SingleCharacters["@"] = "ат"
	cfg.Dictionary["молоко"] = "мо+локо"

	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.GetDefaultVoice() != "newfon-male-1" {
		t.Errorf("default voice mutated to %q", info.GetDefaultVoice())
	}
	voicesList, err := eng.Voices(context.Background(), "ru")
	if err != nil {
		t.Fatal(err)
	}
	for i, voice := range voicesList {
		if voice.GetSampleRate() != 10000 {
			t.Errorf("voice %d sample rate mutated to %d", i, voice.GetSampleRate())
		}
	}
	sink := &nfSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "@ молоко"}, sink); err != nil {
		t.Fatal(err)
	}
	if gotVoice != 0 {
		t.Errorf("voice index = %d, want 0", gotVoice)
	}
	if len(segments) != 1 || decodeNewfonKOI8R(t, segments[0]) != "собака мо+ло+ко" {
		var decoded []string
		for _, segment := range segments {
			decoded = append(decoded, decodeNewfonKOI8R(t, segment))
		}
		t.Fatalf("snapshot segments = %q, want [собака мо+ло+ко]", decoded)
	}
}

func nfIsStubBackend(eng *newfon) bool {
	return strings.Contains(strings.ToLower(eng.getBackend().libraryVersion()), "stub")
}

func TestStubBackendContract(t *testing.T) {
	eng := newEngine(defaultConfig())
	if !nfIsStubBackend(eng) {
		t.Skip("native backend build: stub waveform test skipped")
	}
	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	version := strings.ToLower(info.GetLibraryVersion())
	if !strings.Contains(version, "stub") || !strings.Contains(version, "not for production") {
		t.Errorf("stub library version = %q", info.GetLibraryVersion())
	}
	voicesList, err := eng.Voices(context.Background(), "ru")
	if err != nil {
		t.Fatal(err)
	}
	if len(voicesList) != 4 {
		t.Fatalf("voices = %d, want 4", len(voicesList))
	}
	text := strings.Repeat("а", 10)
	var previous [][]byte
	for i, voice := range voicesList {
		req := &enginev1.SynthRequest{Text: text, Voice: voice.GetName()}
		sink := &nfSink{}
		if err := eng.Synthesize(context.Background(), req, sink); err != nil {
			t.Fatalf("voice %s: %v", voice.GetName(), err)
		}
		nfAssertFormat(t, sink, 10000)
		samples := nfDecodePCM16(t, sink.allPCM())
		if len(samples) != 1000 {
			t.Fatalf("voice %s frames = %d, want 1000", voice.GetName(), len(samples))
		}
		if bytes.Equal(sink.allPCM(), make([]byte, len(sink.allPCM()))) {
			t.Fatalf("voice %s produced all-zero PCM", voice.GetName())
		}
		expected := 220 + 110*float64(i)
		amp := goertzelAmplitude(samples, expected, 10000)
		if amp < 25600*0.85 {
			t.Errorf("voice %s expected tone %.0f Hz amplitude = %.1f", voice.GetName(), expected, amp)
		}
		for j := range voicesList {
			if j == i {
				continue
			}
			other := 220 + 110*float64(j)
			otherAmp := goertzelAmplitude(samples, other, 10000)
			if otherAmp > amp*0.2 {
				t.Errorf("voice %s tone at %.0f Hz = %.1f, expected tone %.1f", voice.GetName(), other, otherAmp, amp)
			}
		}
		for _, prior := range previous {
			if bytes.Equal(prior, sink.allPCM()) {
				t.Fatalf("voice %s waveform equals an earlier voice", voice.GetName())
			}
		}
		previous = append(previous, sink.allPCM())

		if i == 0 {
			repeat := &nfSink{}
			if err := eng.Synthesize(context.Background(), req, repeat); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(sink.allPCM(), repeat.allPCM()) {
				t.Fatal("stub waveform is not deterministic")
			}
			muted := &nfSink{}
			muteReq := &enginev1.SynthRequest{Text: text, Voice: voice.GetName(), Volume: -100}
			if err := eng.Synthesize(context.Background(), muteReq, muted); err != nil {
				t.Fatal(err)
			}
			mutedPCM := muted.allPCM()
			if len(mutedPCM) != len(sink.allPCM()) {
				t.Fatalf("muted length = %d, want %d", len(mutedPCM), len(sink.allPCM()))
			}
			if !bytes.Equal(mutedPCM, make([]byte, len(mutedPCM))) {
				t.Fatal("muted PCM is not silent")
			}
		}
	}

	short := &nfSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "а"}, short); err != nil {
		t.Fatal(err)
	}
	long := &nfSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: strings.Repeat("а", 20)}, long); err != nil {
		t.Fatal(err)
	}
	if got := short.totalFrames(); got != 200 {
		t.Errorf("short text frames = %d, want 200", got)
	}
	if got := long.totalFrames(); got != 2000 {
		t.Errorf("long text frames = %d, want 2000", got)
	}
}

func TestStubBackendResampledRates(t *testing.T) {
	base := newEngine(defaultConfig())
	if !nfIsStubBackend(base) {
		t.Skip("native backend build: stub rate test skipped")
	}
	text := strings.Repeat("а", 20)
	for _, rate := range []int{8000, 12345, 48000, 96000} {
		t.Run(nfItoa(rate), func(t *testing.T) {
			cfg := defaultConfig()
			cfg.SampleRate = rate
			eng := newEngine(cfg)
			sink := &nfSink{}
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: text}, sink); err != nil {
				t.Fatalf("rate %d: %v", rate, err)
			}
			chunks := nfAssertFormat(t, sink, uint32(rate))
			for i, chunk := range chunks {
				if frames := len(chunk.data) / 2; frames > maxResamplerOutFrames {
					t.Errorf("chunk %d frames = %d, want <= %d", i, frames, maxResamplerOutFrames)
				}
			}
			samples := nfDecodePCM16(t, sink.allPCM())
			wantFrames := expectedOutputFrames(2000, coreSampleRate, uint32(rate))
			if int64(len(samples)) != wantFrames {
				t.Fatalf("rate %d frames = %d, want %d", rate, len(samples), wantFrames)
			}
			duration := float64(len(samples)) / float64(rate)
			if math.Abs(duration-0.2) > 1/float64(rate)+1e-9 {
				t.Errorf("rate %d duration = %.6fs, want 0.2s", rate, duration)
			}
			window := interiorWindow(samples, uint32(rate), 0.05, 0.1)
			amp := goertzelAmplitude(window, 220, float64(rate))
			if amp < 25600*0.85 || amp > 25600*1.15 {
				t.Errorf("rate %d 220 Hz amplitude = %.1f, want ~25600", rate, amp)
			}
			spurious := goertzelAmplitude(window, 440, float64(rate))
			if spurious > amp*0.1 {
				t.Errorf("rate %d 440 Hz spurious amplitude = %.1f, expected tone %.1f", rate, spurious, amp)
			}
		})
	}
}
