//go:build !linux || !lumen_real || !cgo

package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"unicode/utf8"

	enginesdk "voicego/pkg/sdk/engine"
)

// The default-build stub for the lumen plugin: pure Go, no cgo, no Rust
// library and no voice packs. It mirrors the real catalogue ids/rates and
// streams a deterministic synthetic tone so the engine wrapper, catalogue,
// parameter mapping, cancellation and the standard conformance kit all run in
// CI. It is NOT speech; never ship a default (stub) build to users.

const stubSampleRate uint32 = 22050

func stubCatalog() []catalogEntry {
	frontends := map[string]string{
		"yar": "yar", "yar_premium": "yar",
		"kira": "kira", "kira_premium": "kira",
		"mila": "mila", "mila_premium": "mila",
	}
	ids := []string{"kira", "kira_premium", "mila", "mila_premium", "yar", "yar_premium"}
	out := make([]catalogEntry, 0, len(ids))
	for _, id := range ids {
		out = append(out, catalogEntry{
			ID: id, Name: id + " (stub)", DisplayName: id + " (stub)",
			Language: languageCode, Locale: "ru-RU",
			SampleRate: 22050, OutputRates: []uint32{22050, 48000},
			Frontend: frontends[id], License: "synthetic",
			Provenance: "stub voice; not real speech", Dir: "stub",
		})
	}
	return out
}

type stubBackend struct {
	cfg config
}

func newBackend(cfg config) (backend, error) {
	return &stubBackend{cfg: cfg}, nil
}

func (*stubBackend) libraryVersion() string {
	return "lumen-tts stub (synthetic tone; not for production speech)"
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
		return errors.New("lumen stub: nil sink")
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
	pitch := math.Exp2(float64(req.Pitch) / 12.0)
	tone := req.Tone
	if !(tone > 0) {
		tone = 1
	}
	pitch *= math.Exp2(float64(tone-1) * 2 / 12.0)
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
	frequency := 220.0 * pitch
	if req.Preset == "deep" {
		frequency *= 0.9
	} else if req.Preset == "bright" || req.Preset == "young" {
		frequency *= 1.1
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
