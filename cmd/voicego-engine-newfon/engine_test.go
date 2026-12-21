//go:build linux && newfon && cgo

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"

	enginev1 "voicego/pkg/api/engine/v1"
	"voicego/pkg/sdk/engine/enginetest"
)

type pcmSink struct {
	pcm   []byte
	write func()
	rate  uint32
}

func (s *pcmSink) WritePCM(data []byte, rate, channels uint32, format enginev1.PCMFormat) error {
	wantRate := s.rate
	if wantRate == 0 {
		wantRate = 10000
	}
	if rate != wantRate || channels != 1 || format != pcmFormat || len(data)%2 != 0 {
		return errors.New("unexpected Newfon PCM format")
	}
	if s.write != nil {
		s.write()
	}
	s.pcm = append(s.pcm, data...)
	return nil
}

func (*pcmSink) Mark(string) error     { return nil }
func (*pcmSink) Progress(uint32) error { return nil }

func TestRussianTextEncoding(t *testing.T) {
	got, err := charmap.KOI8R.NewDecoder().String(encodeText("Ёлка🌲растёт — да\x00нет…"))
	if err != nil || got != "Ёлка растёт - да нет..." {
		t.Fatalf("KOI8-R round trip = %q, %v", got, err)
	}
}

func TestSSMLText(t *testing.T) {
	got, err := speechText(`<speak><s>Один &amp; два.</s><s>Три<mark name="m"/>.</s></speak>`)
	if err != nil || got != "Один & два.\nТри.\n" {
		t.Fatalf("SSML text = %q, %v", got, err)
	}
}

func TestFourNativeVoicesAndVolume(t *testing.T) {
	eng := &newfon{cfg: defaultConfig()}
	ctx := context.Background()
	catalog, err := eng.Voices(ctx, "ru-RU")
	if err != nil || len(catalog) != 4 {
		t.Fatalf("Russian catalog = %v, %v", catalog, err)
	}
	var previous [][]byte
	for _, voice := range catalog {
		req := &enginev1.SynthRequest{Text: "Проверяем голос Ньюфона. Ёжик, три плюс два.", Voice: voice.GetName()}
		sink := &pcmSink{}
		if err := eng.Synthesize(ctx, req, sink); err != nil {
			t.Fatalf("%s: %v", voice.GetName(), err)
		}
		if len(sink.pcm) < 400 || bytes.Count(sink.pcm, []byte{0}) == len(sink.pcm) {
			t.Fatalf("%s: got no audible PCM", voice.GetName())
		}
		for _, pcm := range previous {
			if bytes.Equal(sink.pcm, pcm) {
				t.Fatalf("%s: identical PCM to another voice", voice.GetName())
			}
		}
		previous = append(previous, sink.pcm)
		req.Volume = -100
		muted := &pcmSink{}
		if err := eng.Synthesize(ctx, req, muted); err != nil || len(muted.pcm) != len(sink.pcm) ||
			bytes.Count(muted.pcm, []byte{0}) != len(muted.pcm) {
			t.Fatalf("%s: volume -100 did not mute PCM, err=%v", voice.GetName(), err)
		}
	}
}

func TestCancelActiveUtterance(t *testing.T) {
	eng := &newfon{cfg: defaultConfig()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sink := &pcmSink{write: func() {
		accepted, err := eng.Cancel(ctx, "long")
		if err != nil || !accepted {
			t.Errorf("Cancel active = %v, %v", accepted, err)
		}
		accepted, err = eng.Cancel(ctx, "long")
		if err != nil || accepted {
			t.Errorf("Cancel again = %v, %v", accepted, err)
		}
	}}
	req := &enginev1.SynthRequest{Text: strings.Repeat("Один два три четыре. ", 100), UtteranceId: "long"}
	if err := eng.Synthesize(ctx, req, sink); !errors.Is(err, context.Canceled) {
		t.Fatalf("Synthesize after Cancel: %v", err)
	}
	if len(sink.pcm) != 400 {
		t.Fatalf("emitted %d bytes before stopping, want one native block", len(sink.pcm))
	}
}

func TestSDKContract(t *testing.T) {
	enginetest.CheckEngine(t, &newfon{cfg: defaultConfig()})
}

func TestSettingsAffectSpeech(t *testing.T) {
	cfg, err := parseConfig(`
default_voice = "newfon-female-1"
sample_rate = 8000
interpolation_multiplier = 4
interpolation_algorithm = "hold"
interclause_pause = 0
zero_count_min = 6
legacy_rate_algorithm = false
decimal_point = false
[dictionary]
"молоко" = "мо́локо"
[characters]
"@" = "собака"
`)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	eng := &newfon{cfg: cfg}
	info, _ := eng.Info(ctx)
	if info.GetDefaultVoice() != "newfon-female-1" {
		t.Fatalf("default voice = %q", info.GetDefaultVoice())
	}
	got, err := eng.prepare(ctx, "молоко @", false)
	if err != nil || got != "мо+локо собака" {
		t.Fatalf("prepared = %q, %v", got, err)
	}
	request := &enginev1.SynthRequest{Text: "Раз два три. Молоко."}
	interpolated := &pcmSink{rate: 32000}
	if err := eng.Synthesize(ctx, request, interpolated); err != nil {
		t.Fatal(err)
	}
	cfg.InterpolationMultiplier = 1
	eng.cfg = cfg
	base := &pcmSink{rate: 8000}
	if err := eng.Synthesize(ctx, request, base); err != nil || len(base.pcm) == 0 || len(interpolated.pcm) != 4*len(base.pcm) {
		t.Fatalf("PCM interpolation bytes = %d / %d, err=%v", len(interpolated.pcm), len(base.pcm), err)
	}
	if _, err := parseConfig("interpolation_multiplier = 3"); err == nil {
		t.Fatal("accepted invalid interpolation_multiplier")
	}
}

func TestActualRulexPronunciation(t *testing.T) {
	path := os.Getenv("NEWFON_RULEX_TEST_DB")
	if path == "" {
		t.Skip("pass NEWFON_RULEX_TEST_DB to test with a real Rulex database")
	}
	dict, err := openRulex(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	eng := &newfon{cfg: defaultConfig(), rulex: dict}
	t.Cleanup(func() {
		if err := eng.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	got, err := eng.prepare(ctx, "Молоко и корова. Мо́локо.", false)
	if err != nil || got != "молоко+ и коро+ва. Мо+локо." {
		t.Fatalf("Rulex and explicit stress: %q, %v", got, err)
	}
	t.Logf("Rulex: %s", got)
	withRulex, withoutRulex := &pcmSink{}, &pcmSink{}
	request := &enginev1.SynthRequest{Text: "Вот молоко и корова."}
	if err := eng.Synthesize(ctx, request, withRulex); err != nil {
		t.Fatal(err)
	}
	plain := &newfon{cfg: defaultConfig()}
	if err := plain.Synthesize(ctx, request, withoutRulex); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(withRulex.pcm, withoutRulex.pcm) {
		t.Fatal("Rulex did not affect the waveform")
	}
}
