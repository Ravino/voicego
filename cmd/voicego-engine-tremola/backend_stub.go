//go:build !linux || !tremola_real || !cgo

package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	enginesdk "voicego/pkg/sdk/engine"
)

// The default-build stub for the tremola plugin: pure Go, no cgo, no Rust
// library and no voice packs. It mirrors the real catalogue ids/rate and
// streams a deterministic synthetic tone so the engine wrapper, catalogue,
// parameter mapping, cancellation and the standard conformance kit all run in
// CI. It is NOT speech; never ship a default (stub) build to users.

const stubSampleRate uint32 = 22050

func stubCatalog() []catalogEntry {
	return []catalogEntry{
		{ID: "diktor", Name: "Диктор", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"диктор", "dictor", "кабан", "caban", "kaban"}, Default: true, Preset: "allophon", Timbre: 1, SpeedVal: 5},
		{ID: "petrovich", Name: "Петрович", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"петрович"}, Preset: "builtin", Timbre: 2, SpeedVal: 5},
		{ID: "faraon", Name: "Фараон", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"фараон"}, Preset: "builtin", Timbre: 0, SpeedVal: 5},
		{ID: "gremlin", Name: "Гремлин", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"гремлин"}, Preset: "builtin", Timbre: 3, SpeedVal: 4},
		{ID: "kingkong", Name: "КингКонг", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"кингконг"}, Preset: "builtin", Timbre: 0, SpeedVal: 5},
		{ID: "mysh", Name: "Мышь", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"мышь", "mouse"}, Preset: "builtin", Timbre: 9, SpeedVal: 5},
		{ID: "elfy", Name: "Эльфы", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"эльфы", "elfs", "elf"}, Preset: "builtin", Timbre: 3, SpeedVal: 5},
		{ID: "titan", Name: "Титан", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"титан"}, Preset: "builtin", Timbre: 0, SpeedVal: 5},
		{ID: "pyero", Name: "Пьеро", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"пьеро", "piero"}, Preset: "builtin", Timbre: 7, SpeedVal: 5},
		{ID: "kapitan", Name: "Капитан", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", Path: "/stub/full", Aliases: []string{"капитан", "captain"}, Preset: "builtin", Timbre: 6, SpeedVal: 5},
	}
}

type stubBackend struct{}

func newBackend(config) (backend, error) {
	return &stubBackend{}, nil
}

func (*stubBackend) libraryVersion() string {
	return "tremola-tts stub (synthetic tone; not for production speech)"
}

func (*stubBackend) reentrant() bool { return true }

func (*stubBackend) listVoices(string) ([]catalogEntry, error) {
	return stubCatalog(), nil
}

func (*stubBackend) synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if sink == nil {
		return errors.New("tremola stub: nil sink")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return nil
	}
	rate := req.VoiceRate
	if rate == 0 {
		rate = stubSampleRate
	}
	speed := req.Rate
	if speed <= 0 {
		speed = 1.0
	}
	if speed < 0.25 {
		speed = 0.25
	} else if speed > 4.0 {
		speed = 4.0
	}
	pitch := 1.0 + (float64(req.Pitch)-50.0)/250.0
	if pitch < 0.5 {
		pitch = 0.5
	}
	volume := float64(req.Volume)
	if volume < 0 {
		volume = 0
	} else if volume > 100 {
		volume = 100
	}
	gain := volume / 100.0
	if gain < 0.1 && volume > 0 {
		gain = 0.1
	}
	durationSeconds := float64(utf8.RuneCountInString(text)) * 0.04 / speed
	if durationSeconds < 0.15 {
		durationSeconds = 0.15
	}
	if durationSeconds > 3.0 {
		durationSeconds = 3.0
	}
	total := int(float64(rate) * durationSeconds)
	chunk := int(req.ChunkSamples)
	if chunk < 64 || chunk > 65536 {
		chunk = defaultChunkSamplesTremola
	}
	frequency := 220.0 * pitch
	pcm := make([]byte, 0, chunk*2)
	for offset := 0; offset < total; offset += chunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := chunk
		if offset+n > total {
			n = total - offset
		}
		pcm = pcm[:0]
		for i := 0; i < n; i++ {
			t := float64(offset+i) / float64(rate)
			sample := int16(math.Round(8000.0 * gain * math.Sin(2*math.Pi*frequency*t)))
			pcm = append(pcm, byte(sample), byte(sample>>8))
		}
		if err := sink.WritePCM(pcm, rate, 1, pcmFormat); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (*stubBackend) shutdown(context.Context) error { return nil }
