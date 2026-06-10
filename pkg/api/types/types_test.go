package types_test

import (
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
	"voicego/pkg/api/types"
)

func TestSampleFormat_IotaMatchesEngineContract(t *testing.T) {
	// The iota values must match the FROZEN engine.SampleFormat and the proto
	// enum (S16LE=0, F32LE=1) so the 4.x rewire is a 1:1 substitution.
	if types.FormatS16LE != 0 {
		t.Errorf("FormatS16LE = %d, want 0", types.FormatS16LE)
	}
	if types.FormatF32LE != 1 {
		t.Errorf("FormatF32LE = %d, want 1", types.FormatF32LE)
	}
}

func TestSampleFormat_BytesPerSample(t *testing.T) {
	if got := types.FormatS16LE.BytesPerSample(); got != 2 {
		t.Errorf("S16LE BytesPerSample = %d, want 2", got)
	}
	if got := types.FormatF32LE.BytesPerSample(); got != 4 {
		t.Errorf("F32LE BytesPerSample = %d, want 4", got)
	}
	if got := types.SampleFormat(99).BytesPerSample(); got != 0 {
		t.Errorf("unknown format BytesPerSample = %d, want 0", got)
	}
}

func TestSampleFormat_Valid(t *testing.T) {
	if !types.FormatS16LE.Valid() || !types.FormatF32LE.Valid() {
		t.Error("known formats reported invalid")
	}
	if types.SampleFormat(99).Valid() {
		t.Error("unknown format reported valid")
	}
}

func TestSampleFormat_ProtoRoundtrip(t *testing.T) {
	for _, f := range []types.SampleFormat{types.FormatS16LE, types.FormatF32LE} {
		p := f.ToProto()
		back, ok := types.SampleFormatFromProto(p)
		if !ok {
			t.Errorf("SampleFormatFromProto(%v) ok=false", p)
		}
		if back != f {
			t.Errorf("proto roundtrip: %v -> %v -> %v", f, p, back)
		}
	}
}

func TestSampleFormat_ProtoMapping(t *testing.T) {
	if types.FormatS16LE.ToProto() != enginev1.PCMFormat_PCM_S16LE {
		t.Error("S16LE must map to PCM_S16LE")
	}
	if types.FormatF32LE.ToProto() != enginev1.PCMFormat_PCM_F32LE {
		t.Error("F32LE must map to PCM_F32LE")
	}
}

func TestSampleFormatFromProto_Unknown(t *testing.T) {
	// An enum value the host does not understand must report ok=false so the
	// host can reject the chunk (SPEC_V2 §1.4) rather than misinterpret bytes.
	if _, ok := types.SampleFormatFromProto(enginev1.PCMFormat(99)); ok {
		t.Error("unknown proto format reported ok=true")
	}
}

func TestPCMFormat_Valid(t *testing.T) {
	good := types.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: types.FormatS16LE}
	if !good.Valid() {
		t.Errorf("%v reported invalid", good)
	}
	bad := []types.PCMFormat{
		{SampleRate: 0, Channels: 1, SampleFormat: types.FormatS16LE},
		{SampleRate: 22050, Channels: 0, SampleFormat: types.FormatS16LE},
		{SampleRate: 22050, Channels: 1, SampleFormat: types.SampleFormat(99)},
	}
	for _, b := range bad {
		if b.Valid() {
			t.Errorf("%v reported valid", b)
		}
	}
}

func TestPCMFormat_String(t *testing.T) {
	f := types.PCMFormat{SampleRate: 24000, Channels: 1, SampleFormat: types.FormatF32LE}
	if got, want := f.String(), "24000Hz/1ch/f32le"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}
