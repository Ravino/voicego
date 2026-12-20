//go:build !pipewire_real

package pipewire

import (
	"context"
	"encoding/binary"
	"log/slog"
	"math"
	"testing"

	intsink "voicego/internal/sink"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

func testLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// stubAPIConfig builds a fast, deterministic stub config: 48 kHz device rate,
// 10 ms period (480 frames), f32le by default, no drain fudge.
func stubAPIConfig(extra map[string]any) apisink.Config {
	m := map[string]any{
		"rate":             48000,
		"latency_ms":       10,
		"ring_periods":     8,
		"max_chunk_frames": 4096,
		"drain_fudge_ms":   0,
	}
	for k, v := range extra {
		m[k] = v
	}
	return apisink.Config{
		Name: "pipewire",
		Format: types.PCMFormat{
			SampleRate:   22050,
			Channels:     1,
			SampleFormat: types.FormatS16LE,
		},
		Extra: m,
	}
}

func stubConfigExtra(extra map[string]any) extraConfig {
	cfg := stubAPIConfig(extra)
	ec, err := parseExtra(intsink.OutputConfig{Name: cfg.Name, Extra: cfg.Extra})
	if err != nil {
		panic(err)
	}
	return ec
}

// openStubAPIPlugin opens an APIPlugin through the stub defaultOpenBackend,
// capturing the *stubBackend for test knobs. Do not use with extra that makes
// defaultOpenBackend fail.
func openStubAPIPlugin(t *testing.T, cfg apisink.Config) (*APIPlugin, *stubBackend) {
	t.Helper()
	p := NewAPIPlugin(testLogger())
	var sb *stubBackend
	p.inner.openBackend = func(ctx context.Context, ec extraConfig, pcm intsink.PCMFormat, logger *slog.Logger) (pipewireHandle, resampler, error) {
		h, r, err := defaultOpenBackend(ctx, ec, pcm, logger)
		if err == nil {
			var ok bool
			sb, ok = h.(*stubBackend)
			if !ok {
				t.Fatalf("defaultOpenBackend returned %T, want *stubBackend", h)
			}
		}
		return h, r, err
	}
	if err := p.Open(t.Context(), cfg); err != nil {
		t.Fatalf("Open(stub): %v", err)
	}
	return p, sb
}

func s16Chunk(frames, rate int, sample int16) apisink.AudioChunk {
	pcm := make([]byte, frames*2)
	for i := 0; i < frames; i++ {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	return apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

func f32Chunk(frames, rate int, sample float32) apisink.AudioChunk {
	pcm := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		binary.LittleEndian.PutUint32(pcm[4*i:], math.Float32bits(sample))
	}
	return apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatF32LE},
	}
}
