package sink_test

import (
	"encoding/binary"
	"math"
	"testing"

	intsink "voicego/internal/sink"
	"voicego/pkg/api/types"
)

func f32LE(samples ...float32) []byte {
	b := make([]byte, len(samples)*4)
	for i, f := range samples {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
	}
	return b
}

func s16LE(samples ...int16) []byte {
	b := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(s))
	}
	return b
}

func TestF32LEToS16LEBoundaries(t *testing.T) {
	in := f32LE(
		0,
		1.0,
		-1.0,
		0.5,
		-0.5,
		2.0,  // clamp high
		-2.0, // clamp low
		float32(math.NaN()),
		float32(math.Inf(1)),
		float32(math.Inf(-1)),
	)
	got := intsink.F32LEToS16LE(nil, in)
	want := s16LE(
		0,
		32767,
		-32768,
		16384,  // round(0.5*32767) = round(16383.5) = 16384
		-16384, // round(-0.5*32768)
		32767,
		-32768,
		0, 0, 0,
	)
	if string(got) != string(want) {
		t.Fatalf("conversion mismatch:\n got=%v\nwant=%v", got, want)
	}
}

func TestF32LEToS16LERounding(t *testing.T) {
	cases := []struct {
		f    float32
		want int16
	}{
		{0.25, int16(math.Round(0.25 * 32767))},
		{-0.25, int16(math.Round(-0.25 * 32768))},
		{1.0 / 32767.0, 1},
		{-1.0 / 32768.0, -1},
		{1.0e-9, 0},
		{-1.0e-9, 0},
	}
	for _, tc := range cases {
		got := intsink.F32LEToS16LE(nil, f32LE(tc.f))
		if len(got) != 2 {
			t.Fatalf("len=%d want 2", len(got))
		}
		if s := int16(binary.LittleEndian.Uint16(got)); s != tc.want {
			t.Errorf("float %g -> %d, want %d", tc.f, s, tc.want)
		}
	}
}

func TestF32LEToS16LEReusesScratch(t *testing.T) {
	src := f32LE(0.1, -0.1, 0.2)
	scratch := make([]byte, 0, 64)
	got := intsink.F32LEToS16LE(scratch, src)
	if len(got) != len(src)/2 {
		t.Fatalf("len=%d want %d", len(got), len(src)/2)
	}
	if &got[0] != &scratch[:1][0] {
		t.Fatal("converter did not reuse dst capacity")
	}
	// A larger chunk must grow and preserve exact output length.
	big := f32LE(make([]float32, 100)...)
	gotBig := intsink.F32LEToS16LE(scratch, big)
	if len(gotBig) != 200 {
		t.Fatalf("grown len=%d want 200", len(gotBig))
	}
}

func TestValidateMonoFormatAndChunk(t *testing.T) {
	valid := types.PCMFormat{SampleRate: 48000, Channels: 1, SampleFormat: types.FormatF32LE}
	if err := intsink.ValidateMonoFormat(valid); err != nil {
		t.Fatalf("valid format rejected: %v", err)
	}
	bad := []types.PCMFormat{
		{SampleRate: 48000, Channels: 1, SampleFormat: types.SampleFormat(42)},
		{SampleRate: 48000, Channels: 2, SampleFormat: types.FormatS16LE},
		{SampleRate: 48000, Channels: 0, SampleFormat: types.FormatS16LE},
		{SampleRate: 0, Channels: 1, SampleFormat: types.FormatS16LE},
		{SampleRate: -1, Channels: 1, SampleFormat: types.FormatS16LE},
	}
	for i, f := range bad {
		if err := intsink.ValidateMonoFormat(f); err == nil {
			t.Errorf("case %d: invalid format %+v accepted", i, f)
		}
	}

	// Empty PCM is event-only and accepted even with zero format.
	if err := intsink.ValidateMonoChunk(nil, types.PCMFormat{}); err != nil {
		t.Errorf("empty chunk rejected: %v", err)
	}
	// F32LE alignment is 4 bytes; S16LE alignment is 2 bytes.
	if err := intsink.ValidateMonoChunk(make([]byte, 5), valid); err == nil {
		t.Error("misaligned F32LE chunk accepted")
	}
	if err := intsink.ValidateMonoChunk(make([]byte, 3), types.PCMFormat{
		SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE,
	}); err == nil {
		t.Error("misaligned S16LE chunk accepted")
	}
	if err := intsink.ValidateMonoChunk(make([]byte, 8), valid); err != nil {
		t.Errorf("aligned F32LE chunk rejected: %v", err)
	}
}

func TestNormalizeMonoPCM(t *testing.T) {
	f32 := types.PCMFormat{SampleRate: 48000, Channels: 1, SampleFormat: types.FormatF32LE}
	f32PCM := f32LE(0.5, -0.5)
	score := intsink.F32LEToS16LE(nil, f32PCM)

	if got, err := intsink.NormalizeMonoPCM(nil, nil, types.PCMFormat{}); err != nil || got != nil {
		t.Fatalf("empty normalize = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := intsink.NormalizeMonoPCM(nil, f32PCM, f32); err != nil || string(got) != string(score) {
		t.Fatalf("F32 normalize=%v err=%v want %v", got, err, score)
	}
	s16 := types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE}
	s16PCM := s16LE(1, -2, 3)
	got, err := intsink.NormalizeMonoPCM(nil, s16PCM, s16)
	if err != nil {
		t.Fatalf("S16 normalize: %v", err)
	}
	if &got[0] != &s16PCM[0] {
		t.Fatal("S16LE normalization copied the chunk; want zero-copy identity")
	}
	if _, err := intsink.NormalizeMonoPCM(nil, s16PCM, types.PCMFormat{
		SampleRate: 22050, Channels: 2, SampleFormat: types.FormatS16LE,
	}); err == nil {
		t.Fatal("stereo chunk accepted")
	}
}
