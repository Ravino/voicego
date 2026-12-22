package fakeengine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := ParseConfig(nil)
	if err != nil {
		t.Fatalf("ParseConfig(nil): %v", err)
	}
	p, err := parseConfig(cfg)
	if err != nil {
		t.Fatalf("parseConfig(defaults): %v", err)
	}
	if p.mode != ModeNormal || p.name != "fake" {
		t.Fatalf("defaults mode=%q name=%q, want normal/fake", p.mode, p.name)
	}
	if p.sampleRate != 22050 || p.bytesPerSample != 2 {
		t.Fatalf("defaults rate=%d bytesPerSample=%d, want 22050/2", p.sampleRate, p.bytesPerSample)
	}
	if len(p.voices) != 2 || p.voices[0].Name != "fake-en-us" || p.voices[0].SampleRate != 22050 {
		t.Fatalf("default voices = %+v", p.voices)
	}
	if p.crashOnSynthN != 1 || p.catalogFailAt != "voices" || p.catalogError != "INTERNAL" {
		t.Fatalf("defaults crashOnSynthN=%d catalogFailAt=%q catalogError=%q",
			p.crashOnSynthN, p.catalogFailAt, p.catalogError)
	}
	if p.durationPerChar != 10*time.Millisecond || p.minDuration != 60*time.Millisecond {
		t.Fatalf("default durations = %v/%v", p.durationPerChar, p.minDuration)
	}
	if p.longDuration != 30*time.Second || p.longChunkEvery != 20*time.Millisecond {
		t.Fatalf("default long durations = %v/%v", p.longDuration, p.longChunkEvery)
	}
}

func TestParseConfigOverrideAndTOMLRoundTrip(t *testing.T) {
	body := `
mode = "long_synth"
name = "other"
sample_rate = 24000
format = "f32le"
handshake_delay = "150ms"
handshake_hang = true
long_synth_duration = "0s"
long_synth_chunk_interval = "5ms"
start_marker = "/tmp/start"
spawn_marker = "/tmp/spawn"
echo_path = "/tmp/echo.json"

[[voices]]
name = "v1"
language = "fr-FR"
gender = "female"
variant = "alt"
sample_rate = 16000
`
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	p, err := parseConfig(cfg)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if p.mode != ModeLongSynth || p.name != "other" || p.sampleRate != 24000 || p.bytesPerSample != 4 {
		t.Fatalf("parsed = %+v", p)
	}
	if p.handshakeDelay != 150*time.Millisecond || !p.handshakeHang {
		t.Fatalf("handshake = %v/%v", p.handshakeDelay, p.handshakeHang)
	}
	if p.longDuration != 0 || p.longChunkEvery != 5*time.Millisecond {
		t.Fatalf("long = %v/%v", p.longDuration, p.longChunkEvery)
	}
	if len(p.voices) != 1 || p.voices[0].Name != "v1" || p.voices[0].SampleRate != 16000 {
		t.Fatalf("voices = %+v", p.voices)
	}
	if p.startMarker != "/tmp/start" || p.spawnMarker != "/tmp/spawn" || p.echoPath != "/tmp/echo.json" {
		t.Fatalf("markers = %q/%q/%q", p.startMarker, p.spawnMarker, p.echoPath)
	}

	encoded, err := cfg.TOML()
	if err != nil {
		t.Fatalf("Config.TOML: %v", err)
	}
	reparsed, err := ParseConfig([]byte(encoded))
	if err != nil {
		t.Fatalf("ParseConfig(round-trip): %v\n%s", err, encoded)
	}
	p2, err := parseConfig(reparsed)
	if err != nil {
		t.Fatalf("parseConfig(round-trip): %v", err)
	}
	if p2.name != p.name || p2.mode != p.mode || p2.sampleRate != p.sampleRate ||
		p2.handshakeDelay != p.handshakeDelay || len(p2.voices) != len(p.voices) {
		t.Fatalf("round-trip mismatch:\n got %+v\nwant %+v", p2, p)
	}
}

func TestParseConfigAllowsCrossLanguageDuplicateVoiceNames(t *testing.T) {
	// ADR-0018: voice names are unique per (canonical language, exact name).
	cfg := Config{Voices: []VoiceConfig{
		{Name: "f3", Language: "ru", Gender: "female"},
		{Name: "f3", Language: "en-US", Gender: "female"},
	}}
	eng, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("NewEngine(cross-language duplicate): %v", err)
	}
	voices, err := eng.Voices(context.Background(), "")
	if err != nil {
		t.Fatalf("Voices: %v", err)
	}
	if len(voices) != 2 || voices[0].GetName() != "f3" || voices[1].GetName() != "f3" {
		t.Fatalf("Voices = %+v, want two f3 entries", voices)
	}
	langs, err := eng.Languages(context.Background())
	if err != nil || len(langs) != 2 {
		t.Fatalf("Languages = %v, %v; want 2", langs, err)
	}
}

func TestParseConfigSameCanonicalLanguageDuplicateDiagnostic(t *testing.T) {
	cfg := Config{Voices: []VoiceConfig{
		{Name: "f3", Language: "en-US"},
		{Name: "f3", Language: "EN_us"},
	}}
	_, err := NewEngine(cfg, nil)
	if err == nil {
		t.Fatal("NewEngine(same canonical language duplicate) succeeded, want error")
	}
	for _, want := range []string{`"f3"`, `"en-US"`, "voice[1]", "voice[0]"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing diagnostic %q", err, want)
		}
	}
}

func TestParseConfigRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"mode", Config{Mode: "bogus"}},
		{"format", Config{Format: "u8"}},
		{"catalog_fail_at", Config{CatalogFailAt: "validate"}},
		{"sample_rate", Config{SampleRate: 999999}},
		{"voice missing name", Config{Voices: []VoiceConfig{{Language: "en-US"}}}},
		{"voice missing language", Config{Voices: []VoiceConfig{{Name: "v"}}}},
		{"duplicate voice same language", Config{Voices: []VoiceConfig{{Name: "v", Language: "en-US"}, {Name: "v", Language: "en-US"}}}},
		{"duplicate voice same canonical language", Config{Voices: []VoiceConfig{{Name: "v", Language: "en-US"}, {Name: "v", Language: "EN_us"}}}},
		{"negative handshake_delay", Config{HandshakeDelay: "-1ms"}},
		{"bad duration", Config{DurationPerChar: "soon"}},
		{"negative long duration", Config{LongSynthDuration: "-1s"}},
		{"zero long interval", Config{LongSynthChunkInterval: "0s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewEngine(tc.cfg, nil); err == nil {
				t.Fatalf("NewEngine(%+v) succeeded, want error", tc.cfg)
			}
		})
	}
}

func TestEngineCatalogModes(t *testing.T) {
	ctx := context.Background()

	eng, err := NewEngine(Config{Name: "custom"}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	info, err := eng.Info(ctx)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.GetName() != "custom" || info.GetDefaultFormat() != enginev1.PCMFormat_PCM_S16LE {
		t.Fatalf("Info = %+v", info)
	}
	if info.GetDefaultVoice() != "fake-en-us" || info.GetDefaultLanguage() != "en-US" {
		t.Fatalf("Info defaults = %q/%q", info.GetDefaultVoice(), info.GetDefaultLanguage())
	}
	langs, err := eng.Languages(ctx)
	if err != nil || len(langs) != 2 {
		t.Fatalf("Languages = %v, %v", langs, err)
	}
	voices, err := eng.Voices(ctx, "en-GB")
	if err != nil || len(voices) != 1 || voices[0].GetName() != "fake-en-gb" {
		t.Fatalf("Voices(en-GB) = %v, %v", voices, err)
	}
	res, err := eng.Validate(ctx, &enginev1.ValidateRequest{})
	if err != nil || !res.GetValid() {
		t.Fatalf("Validate = %v, %v", res, err)
	}

	eng, err = NewEngine(Config{Mode: ModeValidateFail}, nil)
	if err != nil {
		t.Fatalf("NewEngine validate_fail: %v", err)
	}
	res, err = eng.Validate(ctx, &enginev1.ValidateRequest{})
	if err != nil || res.GetValid() {
		t.Fatalf("Validate(validate_fail) = %v, %v; want valid=false", res, err)
	}

	eng, err = NewEngine(Config{Mode: ModeCatalogFail, CatalogFailAt: "voices", CatalogError: "UNAVAILABLE"}, nil)
	if err != nil {
		t.Fatalf("NewEngine catalog_fail voices: %v", err)
	}
	if _, err := eng.Voices(ctx, ""); status.Code(err) != codes.Unavailable {
		t.Fatalf("Voices error = %v, want Unavailable", err)
	}
	if langs, err := eng.Languages(ctx); err != nil || len(langs) != 2 {
		t.Fatalf("Languages must still work: %v, %v", langs, err)
	}

	eng, err = NewEngine(Config{Mode: ModeCatalogFail, CatalogFailAt: "languages"}, nil)
	if err != nil {
		t.Fatalf("NewEngine catalog_fail languages: %v", err)
	}
	if _, err := eng.Languages(ctx); status.Code(err) != codes.Internal {
		t.Fatalf("Languages error = %v, want Internal", err)
	}
	if voices, err := eng.Voices(ctx, ""); err != nil || len(voices) != 2 {
		t.Fatalf("Voices must still work: %v, %v", voices, err)
	}
}

// countSink records PCM writes and signals the first one.
type countSink struct {
	writes chan struct{}
	total  int
}

func newCountSink() *countSink {
	return &countSink{writes: make(chan struct{}, 1)}
}

func (s *countSink) WritePCM(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error {
	s.total += len(pcm)
	select {
	case s.writes <- struct{}{}:
	default:
	}
	return nil
}

func (s *countSink) Mark(string) error     { return nil }
func (s *countSink) Progress(uint32) error { return nil }

func TestEngineShortSynth(t *testing.T) {
	eng, err := NewEngine(Config{MinDuration: "30ms"}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	sink := newCountSink()
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "hi", UtteranceId: "short-1"}, sink); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sink.total == 0 {
		t.Fatal("short synth wrote no PCM")
	}
	accepted, err := eng.Cancel(context.Background(), "short-1")
	if err != nil || accepted {
		t.Fatalf("Cancel finished utterance = %v, %v; want false", accepted, err)
	}
}

func TestEngineLongSynthCancelAndDuration(t *testing.T) {
	eng, err := NewEngine(Config{
		Mode:                   ModeLongSynth,
		LongSynthDuration:      "0s",
		LongSynthChunkInterval: "5ms",
	}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	sink := newCountSink()
	done := make(chan error, 1)
	go func() {
		done <- eng.Synthesize(context.Background(), &enginev1.SynthRequest{UtteranceId: "long-1"}, sink)
	}()
	select {
	case <-sink.writes:
	case <-time.After(2 * time.Second):
		t.Fatal("long synth never wrote PCM")
	}
	accepted, err := eng.Cancel(context.Background(), "long-1")
	if err != nil || !accepted {
		t.Fatalf("Cancel active = %v, %v; want true", accepted, err)
	}
	accepted, err = eng.Cancel(context.Background(), "long-1")
	if err != nil || accepted {
		t.Fatalf("second Cancel = %v, %v; want false", accepted, err)
	}
	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("long synth after Cancel err = %v, want Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long synth did not stop after Cancel")
	}

	eng, err = NewEngine(Config{
		Mode:                   ModeLongSynth,
		LongSynthDuration:      "30ms",
		LongSynthChunkInterval: "5ms",
	}, nil)
	if err != nil {
		t.Fatalf("NewEngine duration: %v", err)
	}
	sink = newCountSink()
	start := time.Now()
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{UtteranceId: "long-2"}, sink); err != nil {
		t.Fatalf("bounded long synth: %v", err)
	}
	if sink.total == 0 {
		t.Fatal("bounded long synth wrote no PCM")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("bounded long synth took %s, want ~30ms", elapsed)
	}
	if accepted, _ := eng.Cancel(context.Background(), "long-2"); accepted {
		t.Fatal("Cancel after bounded long synth returned accepted=true")
	}
}

func TestEngineShortSynthStopsOnCanceledContext(t *testing.T) {
	eng, err := NewEngine(Config{Mode: ModeLongSynth, LongSynthDuration: "0s", LongSynthChunkInterval: "5ms"}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sink := newCountSink()
	done := make(chan error, 1)
	go func() {
		done <- eng.Synthesize(ctx, &enginev1.SynthRequest{UtteranceId: "ctx-1"}, sink)
	}()
	select {
	case <-sink.writes:
	case <-time.After(2 * time.Second):
		t.Fatal("long synth never wrote PCM")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("synth after ctx cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long synth did not stop after context cancel")
	}
}
