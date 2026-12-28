//go:build !linux || !largo_real || !cgo

package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	enginesdk "voicego/pkg/sdk/engine"
)

// The default-build stub for the largo plugin: pure Go, no cgo, no Rust
// library and no voice packs. It mirrors the real catalogue ids/rates and
// streams a deterministic synthetic tone so the engine wrapper, catalogue,
// parameter mapping, cancellation and the standard conformance kit all run in
// CI. It is NOT speech; never ship a default (stub) build to users.

const stubSampleRate uint32 = 44000

func stubCatalog() []catalogEntry {
	return []catalogEntry{
		{ID: "lina", Name: "Lina", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", License: "synthetic", Description: "stub voice; not real speech"},
		{ID: "dan", Name: "Dan", Language: languageCode, SampleRate: stubSampleRate, Version: "stub", License: "synthetic", Description: "stub voice; not real speech"},
	}
}

type stubBackend struct{}

func newBackend(config) (backend, error) {
	return &stubBackend{}, nil
}

func (*stubBackend) libraryVersion() string {
	return "largo-tts stub (synthetic tone; not for production speech)"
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
		return errors.New("largo stub: nil sink")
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
	if !(speed > 0) {
		speed = 1
	}
	gain := req.Volume
	if math.IsNaN(float64(gain)) || gain < 0 {
		gain = 1
	}
	pitch := float32(1)
	if req.PitchSet && req.Pitch > 0 {
		pitch = req.Pitch
	}
	tone := req.Tone
	if math.IsNaN(float64(tone)) {
		tone = 0
	} else if tone < toneMin {
		tone = toneMin
	} else if tone > toneMax {
		tone = toneMax
	}
	durationSeconds := float64(utf8.RuneCountInString(text)) * 0.04 / float64(speed)
	if durationSeconds < 0.15 {
		durationSeconds = 0.15
	}
	if durationSeconds > 3.0 {
		durationSeconds = 3.0
	}
	total := int(float64(rate) * durationSeconds)
	block := int(rate * 20 / 1000) // 20 ms blocks
	if block < 1 {
		block = 1
	}
	frequency := 220.0 * float64(pitch) * (1.0 + 0.15*float64(tone))
	preset := req.Preset
	if canonical, ok := normalizePreset(preset); ok {
		preset = canonical
	}
	switch preset {
	case "deep", "softlow", "warmbreath":
		frequency *= 0.92
	case "bright", "young":
		frequency *= 1.08
	case "radio":
		frequency *= 1.04
	}
	if req.PitchSemitonesSet {
		frequency *= math.Exp2(float64(req.PitchSemitones) / 12.0)
	}
	pcm := make([]byte, 0, block*2)
	for offset := 0; offset < total; offset += block {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := block
		if offset+n > total {
			n = total - offset
		}
		pcm = pcm[:0]
		for i := 0; i < n; i++ {
			t := float64(offset+i) / float64(rate)
			sample := int16(math.Round(8000.0 * float64(gain) * math.Sin(2*math.Pi*frequency*t)))
			pcm = append(pcm, byte(sample), byte(sample>>8))
		}
		if err := sink.WritePCM(pcm, rate, 1, pcmFormat); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (*stubBackend) shutdown(context.Context) error { return nil }
