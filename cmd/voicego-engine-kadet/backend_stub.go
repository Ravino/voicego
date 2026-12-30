//go:build !linux || !kadet_real || !cgo

package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	enginesdk "voicego/pkg/sdk/engine"
)

// The default-build stub for the kadet plugin: pure Go, no cgo, no Rust
// library and no voice packs. It mirrors the real catalogue id/rate and
// streams a deterministic synthetic tone so the engine wrapper, catalogue,
// parameter mapping, cancellation and the standard conformance kit all run in
// CI. It is NOT speech; never ship a default (stub) build to users.

const stubSampleRate uint32 = 22050

func stubCatalog() []catalogEntry {
	return []catalogEntry{
		{
			ID:         "egor",
			Name:       "Egor (stub)",
			Language:   languageCode,
			SampleRate: stubSampleRate,
			Version:    "stub",
			Path:       "/stub/egor",
		},
	}
}

type stubBackend struct{}

func newBackend(config) (backend, error) {
	return &stubBackend{}, nil
}

func (*stubBackend) libraryVersion() string {
	return "kadet-tts stub (synthetic tone; not for production speech)"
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
		return errors.New("kadet stub: nil sink")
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
	speedGrid := float64(req.Speed)
	if speedGrid < 0 {
		speedGrid = 0
	} else if speedGrid > 100 {
		speedGrid = 100
	}
	speed := speedGrid / 50.0
	if speed < 0.3 {
		speed = 0.3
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
	if gain < 0.1 {
		gain = 0.1
	}
	if volume == 0 {
		gain = 0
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
		chunk = defaultChunkSamplesKadet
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
