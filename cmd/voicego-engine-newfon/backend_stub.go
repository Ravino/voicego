//go:build !linux || !newfon_real || !cgo

package main

import (
	"context"
	"math"

	enginev1 "voicego/pkg/api/engine/v1"
)

const (
	stubBlockSamples   = 200 // 20 ms at the fixed 10 kHz core rate
	stubSamplesPerByte = 100
)

type stubBackend struct {
	cfg config
}

func newBackend(cfg config) backend {
	return &stubBackend{cfg: cfg}
}

func (*stubBackend) libraryVersion() string {
	return "Newfon_core stub (synthetic tone; not for production speech)"
}

func (*stubBackend) reentrant() bool { return true }

func (*stubBackend) lookup(ctx context.Context, _ string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return "", false, nil
}

func (*stubBackend) shutdown(context.Context) error { return nil }

func (*stubBackend) synthesize(ctx context.Context, _ config, voice int, segments [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
	totalBytes := 0
	for _, segment := range segments {
		totalBytes += len(segment)
	}
	if totalBytes == 0 {
		return ctx.Err()
	}
	total := totalBytes * stubSamplesPerByte
	if total < stubBlockSamples {
		total = stubBlockSamples
	}
	if remainder := total % stubBlockSamples; remainder != 0 {
		total += stubBlockSamples - remainder
	}
	frequency := 220.0 + 110.0*float64(voice)
	block := make([]int8, stubBlockSamples)
	for offset := 0; offset < total; offset += stubBlockSamples {
		if err := ctx.Err(); err != nil {
			return err
		}
		for i := range block {
			n := float64(offset + i)
			sample := 100 * math.Sin(2*math.Pi*frequency*n/float64(coreSampleRate))
			block[i] = int8(math.Round(sample))
		}
		if err := stream.writeInt8(block); err != nil {
			return err
		}
	}
	return ctx.Err()
}
