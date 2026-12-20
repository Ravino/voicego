//go:build !alsa_real

package alsa

import (
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"testing"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

func discardAPILogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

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

// TestAPISinkAcceptsF32LEAndMatchesS16 proves the ALSA adapter accepts mono
// F32LE at Open/Write and normalizes it to the S16LE pipeline: equivalent
// float and S16 input produce byte-identical PCM at the backend.
func TestAPISinkAcceptsF32LEAndMatchesS16(t *testing.T) {
	f32Cfg := apiCfg("apitest-f32-equiv", 22050)
	f32Cfg.Format.SampleFormat = types.FormatF32LE

	pS16 := NewAPIPlugin(discardAPILogger())
	if err := pS16.Open(t.Context(), apiCfg("apitest-s16-equiv", 22050)); err != nil {
		t.Fatalf("Open S16: %v", err)
	}
	defer pS16.Close()
	pF32 := NewAPIPlugin(discardAPILogger())
	if err := pF32.Open(t.Context(), f32Cfg); err != nil {
		t.Fatalf("Open F32LE: %v", err)
	}
	defer pF32.Close()

	if !pF32.Info().Caps.Pausable {
		t.Fatal("Info().Caps.Pausable=false, want true")
	}
	stubS16 := stubFromAPISink(t, pS16)
	stubF32 := stubFromAPISink(t, pF32)
	setStubCapture(stubS16, true)
	setStubCapture(stubF32, true)

	// 0, 0.5, -0.5, 1, -1, NaN, +Inf → exact ADR-0007 S16 endpoints.
	floats := []float32{0, 0.5, -0.5, 1, -1, float32(math.NaN()), float32(math.Inf(1))}
	wantS16 := []int16{0, 16384, -16384, 32767, -32768, 0, 0}

	chunkF32 := f32Chunk(floats, 22050)
	_ = chunkF32
	if err := pF32.Write(t.Context(), chunkF32); err != nil {
		t.Fatalf("F32LE Write: %v", err)
	}
	gotF32 := stubCaptured(stubF32)

	if err := pS16.Write(t.Context(), s16ChunkFromSamples(wantS16, 22050)); err != nil {
		t.Fatalf("S16LE Write: %v", err)
	}
	gotS16 := stubCaptured(stubS16)

	if len(gotF32) != len(gotS16) || len(gotF32) == 0 {
		t.Fatalf("captured lengths differ: f32=%d s16=%d (want >0 equal)", len(gotF32), len(gotS16))
	}
	for i := range gotF32 {
		if gotF32[i] != gotS16[i] {
			t.Fatalf("pipeline bytes differ at %d: f32=%v s16=%v", i, gotF32, gotS16)
		}
	}
}

// TestAPISinkF32LEResampledEquivalence checks that F32LE conversion happens
// BEFORE the resampler/headroom stage: after resampling, F32LE and equivalent
// S16LE input still produce identical device-rate PCM.
func TestAPISinkF32LEResampledEquivalence(t *testing.T) {
	const devRate = 48000
	devA, devB := "apitest-f32-rs-a", "apitest-f32-rs-b"
	setStubRateOverride(devA, devRate)
	setStubRateOverride(devB, devRate)
	t.Cleanup(func() {
		clearStubRateOverride(devA)
		clearStubRateOverride(devB)
	})

	cfgS16 := apiCfg(devA, 22050)
	cfgF32 := apiCfg(devB, 22050)
	cfgF32.Format.SampleFormat = types.FormatF32LE

	pS16 := NewAPIPlugin(discardAPILogger())
	if err := pS16.Open(t.Context(), cfgS16); err != nil {
		t.Fatalf("Open S16: %v", err)
	}
	defer pS16.Close()
	pF32 := NewAPIPlugin(discardAPILogger())
	if err := pF32.Open(t.Context(), cfgF32); err != nil {
		t.Fatalf("Open F32: %v", err)
	}
	defer pF32.Close()

	stubS16 := stubFromAPISink(t, pS16)
	stubF32 := stubFromAPISink(t, pF32)
	setStubCapture(stubS16, true)
	setStubCapture(stubF32, true)

	const n = 441
	floats := make([]float32, n)
	s16 := make([]int16, n)
	for i := 0; i < n; i++ {
		f := float32((i%17)-8) * 0.03125 // exact S16 scaling for /32768
		floats[i] = f
		s16[i] = int16(f * 32768)
	}
	if err := pF32.Write(t.Context(), f32Chunk(floats, 22050)); err != nil {
		t.Fatalf("F32 Write: %v", err)
	}
	if err := pS16.Write(t.Context(), s16ChunkFromSamples(s16, 22050)); err != nil {
		t.Fatalf("S16 Write: %v", err)
	}
	gotF32 := stubCaptured(stubF32)
	gotS16 := stubCaptured(stubS16)
	if len(gotF32) == 0 || len(gotF32) != len(gotS16) {
		t.Fatalf("captured lengths differ after resample: f32=%d s16=%d", len(gotF32), len(gotS16))
	}
	for i := range gotF32 {
		if gotF32[i] != gotS16[i] {
			t.Fatalf("resampled pipeline bytes differ at %d", i)
		}
	}
}

func TestAPISinkFormatValidation(t *testing.T) {
	base := apiCfg("apitest-fmt-invalid", 22050)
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
		p := NewAPIPlugin(discardAPILogger())
		err := p.Open(t.Context(), cfg)
		if err == nil {
			_ = p.Close()
			t.Fatalf("bad Open %d succeeded; want ErrFormatMismatch", i)
		}
		if !errors.Is(err, ErrFormatMismatch) {
			t.Fatalf("bad Open %d err=%v does not wrap ErrFormatMismatch", i, err)
		}
	}

	// F32LE Open is accepted; invalid chunks are rejected at Write without
	// touching the backend or arming the stream.
	p := NewAPIPlugin(discardAPILogger())
	f32Cfg := base
	f32Cfg.Format.SampleFormat = types.FormatF32LE
	if err := p.Open(t.Context(), f32Cfg); err != nil {
		t.Fatalf("Open F32LE: %v", err)
	}
	defer p.Close()
	stub := stubFromAPISink(t, p)
	setStubCapture(stub, true)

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
	if got := stubCaptured(stub); len(got) != 0 {
		t.Fatalf("bad chunks reached backend: %d bytes captured", len(got))
	}
	if p.streamOpen {
		t.Fatal("invalid Write armed the stream")
	}
	// Event-only chunk is accepted as a no-op.
	if err := p.Write(t.Context(), apisink.AudioChunk{}); err != nil {
		t.Fatalf("empty chunk rejected: %v", err)
	}
	if p.streamOpen {
		t.Fatal("empty chunk armed the stream")
	}
	// A valid F32LE chunk after rejected ones still works.
	if err := p.Write(t.Context(), f32Chunk([]float32{0.25}, 22050)); err != nil {
		t.Fatalf("valid F32LE Write: %v", err)
	}
}
