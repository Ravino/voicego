//go:build !jack_real

package jack2

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

func f32Chunk(samples []float32, rate int) apisink.AudioChunk {
	pcm := make([]byte, len(samples)*4)
	for i, v := range samples {
		binary.LittleEndian.PutUint32(pcm[i*4:], math.Float32bits(v))
	}
	return apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatF32LE},
	}
}

func s16ChunkFromSamples(samples []int16, rate int) apisink.AudioChunk {
	pcm := make([]byte, len(samples)*2)
	for i, v := range samples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}
	return apisink.AudioChunk{
		PCM:    pcm,
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

// stubRingBytes copies the currently queued ring bytes (no wrap for the small
// pinned test streams we use).
func stubRingBytes(t *testing.T, b *stubBackend) []byte {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tail != 0 {
		t.Fatalf("test helper assumes tail=0 (pinned), got tail=%d", b.tail)
	}
	if b.pending > len(b.ring) || b.pending > b.ringCap {
		t.Fatalf("bad pending=%d ringCap=%d", b.pending, b.ringCap)
	}
	return append([]byte(nil), b.ring[:b.pending]...)
}

// TestAPISinkAcceptsF32LEAndMatchesS16 proves the JACK adapter accepts mono
// F32LE at Open/Write and normalizes it before the S16→float32 SRC/fan-out
// pipeline: equivalent float and S16 input produce byte-identical JACK ring
// audio.
func TestAPISinkAcceptsF32LEAndMatchesS16(t *testing.T) {
	pS16 := NewAPIPlugin(discardLogger())
	if err := pS16.Open(t.Context(), apiDefaultCfg()); err != nil {
		t.Fatalf("Open S16: %v", err)
	}
	defer pS16.Close()
	pF32 := NewAPIPlugin(discardLogger())
	cfgF32 := apiDefaultCfg()
	cfgF32.Format.SampleFormat = types.FormatF32LE
	if err := pF32.Open(t.Context(), cfgF32); err != nil {
		t.Fatalf("Open F32LE: %v", err)
	}
	defer pF32.Close()

	if !pF32.Info().Caps.Pausable {
		t.Fatal("Info().Caps.Pausable=false, want true")
	}
	stubS16 := stubFromAPISink(t, pS16)
	stubF32 := stubFromAPISink(t, pF32)
	setStubPinned(stubS16, true)
	setStubPinned(stubF32, true)

	floats := []float32{0, 0.5, -0.5, 1, -1, float32(math.NaN()), float32(math.Inf(1))}
	wantS16 := []int16{0, 16384, -16384, 32767, -32768, 0, 0}

	if err := pF32.Write(t.Context(), f32Chunk(floats, 22050)); err != nil {
		t.Fatalf("F32 Write: %v", err)
	}
	gotF32 := stubRingBytes(t, stubF32)
	if err := pS16.Write(t.Context(), s16ChunkFromSamples(wantS16, 22050)); err != nil {
		t.Fatalf("S16 Write: %v", err)
	}
	gotS16 := stubRingBytes(t, stubS16)

	if len(gotF32) == 0 || len(gotF32) != len(gotS16) {
		t.Fatalf("ring lengths differ: f32=%d s16=%d", len(gotF32), len(gotS16))
	}
	for i := range gotF32 {
		if gotF32[i] != gotS16[i] {
			t.Fatalf("JACK ring bytes differ at %d", i)
		}
	}
}

func TestAPISinkFormatValidation(t *testing.T) {
	base := apiDefaultCfg()
	badOpen := []apisink.Config{
		func() apisink.Config { c := base; c.Format.Channels = 2; return c }(),
		func() apisink.Config { c := base; c.Format.Channels = 0; return c }(),
		func() apisink.Config { c := base; c.Format.SampleRate = 0; return c }(),
		func() apisink.Config { c := base; c.Format.SampleRate = -1; return c }(),
		func() apisink.Config {
			c := base
			c.Format.SampleFormat = types.SampleFormat(99)
			return c
		}(),
	}
	for i, cfg := range badOpen {
		p := NewAPIPlugin(discardLogger())
		err := p.Open(t.Context(), cfg)
		if err == nil {
			_ = p.Close()
			t.Fatalf("bad Open %d succeeded; want ErrFormatMismatch", i)
		}
		if !errors.Is(err, ErrFormatMismatch) {
			t.Fatalf("bad Open %d err=%v does not wrap ErrFormatMismatch", i, err)
		}
	}

	p := NewAPIPlugin(discardLogger())
	cfg := base
	cfg.Format.SampleFormat = types.FormatF32LE
	if err := p.Open(t.Context(), cfg); err != nil {
		t.Fatalf("Open F32LE: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)
	setStubPinned(stub, true)

	badChunks := []apisink.AudioChunk{
		{PCM: make([]byte, 8), Format: types.PCMFormat{SampleRate: 22050, Channels: 2, SampleFormat: types.FormatF32LE}},
		{PCM: make([]byte, 8), Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.SampleFormat(99)}},
		{PCM: make([]byte, 5), Format: types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatF32LE}},
		{PCM: make([]byte, 8), Format: types.PCMFormat{SampleRate: 0, Channels: 1, SampleFormat: types.FormatF32LE}},
	}
	for i, ch := range badChunks {
		err := p.Write(t.Context(), ch)
		if err == nil {
			t.Fatalf("bad chunk %d accepted", i)
		}
		if !errors.Is(err, ErrFormatMismatch) {
			t.Fatalf("bad chunk %d err=%v does not wrap ErrFormatMismatch", i, err)
		}
	}
	if got := stubPending(stub); got != 0 {
		t.Fatalf("bad chunks reached backend: %d bytes queued", got)
	}
	if p.streamOpen {
		t.Fatal("invalid Write armed the stream")
	}
	if err := p.Write(t.Context(), apisink.AudioChunk{}); err != nil {
		t.Fatalf("empty chunk rejected: %v", err)
	}
	if p.streamOpen {
		t.Fatal("empty chunk armed the stream")
	}
	if err := p.Write(t.Context(), f32Chunk([]float32{0.25}, 22050)); err != nil {
		t.Fatalf("valid F32LE Write: %v", err)
	}
}
