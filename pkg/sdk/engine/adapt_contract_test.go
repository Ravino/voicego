package engine

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
)

// panicRestEngine panics in the handlers not covered by the existing
// panicEngine fixture (ListVoices, Cancel, Shutdown).
type panicRestEngine struct{ *fakeEngine }

func (*panicRestEngine) Voices(context.Context, string) ([]*enginev1.Voice, error) {
	panic("voices exploded")
}
func (*panicRestEngine) Cancel(context.Context, string) (bool, error) {
	panic("cancel exploded")
}
func (*panicRestEngine) Shutdown(context.Context) error {
	panic("shutdown exploded")
}

// TestAdapt_RecoversRemainingHandlerPanics closes the panic-recovery matrix:
// every EngineService RPC handler must return codes.Internal instead of
// crashing the plugin process.
func TestAdapt_RecoversRemainingHandlerPanics(t *testing.T) {
	a := Adapt(&panicRestEngine{fakeEngine: &fakeEngine{}}).(*adapter)
	a.logger = discardLogger()

	_, err := a.ListVoices(context.Background(), &enginev1.ListVoicesRequest{Language: "en"})
	if status.Code(err) != codes.Internal || !strings.Contains(status.Convert(err).Message(), "engine panic in ListVoices") {
		t.Fatalf("ListVoices panic err = %v, want Internal with method name", err)
	}
	_, err = a.Cancel(context.Background(), &enginev1.CancelRequest{UtteranceId: "u-1"})
	if status.Code(err) != codes.Internal || !strings.Contains(status.Convert(err).Message(), "engine panic in Cancel") {
		t.Fatalf("Cancel panic err = %v, want Internal with method name", err)
	}
	_, err = a.Shutdown(context.Background(), &enginev1.Empty{})
	if status.Code(err) != codes.Internal || !strings.Contains(status.Convert(err).Message(), "engine panic in Shutdown") {
		t.Fatalf("Shutdown panic err = %v, want Internal with method name", err)
	}
}

// TestAdapt_RejectsRemainingInvalidPCMClasses complements the existing
// invalid-PCM tests with zero channels, misaligned F32LE and mid-utterance
// rate/channel changes; invalid bytes never reach the wire.
func TestAdapt_RejectsRemainingInvalidPCMClasses(t *testing.T) {
	cases := []struct {
		name       string
		write      func(Sink) error
		mustNotSee func(*enginev1.AudioChunk) bool
	}{
		{
			name: "zero channels",
			write: func(s Sink) error {
				return s.WritePCM([]byte{1, 2}, 22050, 0, enginev1.PCMFormat_PCM_S16LE)
			},
			mustNotSee: func(*enginev1.AudioChunk) bool { return true },
		},
		{
			name: "misaligned F32LE",
			write: func(s Sink) error {
				return s.WritePCM([]byte{1, 2, 3, 4, 5, 6}, 48000, 1, enginev1.PCMFormat_PCM_F32LE)
			},
			mustNotSee: func(*enginev1.AudioChunk) bool { return true },
		},
		{
			name: "mid-utterance rate change",
			write: func(s Sink) error {
				if err := s.WritePCM([]byte{1, 2}, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
					return err
				}
				return s.WritePCM([]byte{3, 4}, 16000, 1, enginev1.PCMFormat_PCM_S16LE)
			},
			mustNotSee: func(c *enginev1.AudioChunk) bool {
				return len(c.GetPcm()) > 0 && c.GetSampleRate() != 22050
			},
		},
		{
			name: "mid-utterance channels change",
			write: func(s Sink) error {
				if err := s.WritePCM([]byte{1, 2}, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
					return err
				}
				return s.WritePCM([]byte{3, 4, 5, 6}, 22050, 2, enginev1.PCMFormat_PCM_S16LE)
			},
			mustNotSee: func(c *enginev1.AudioChunk) bool {
				return len(c.GetPcm()) > 0 && c.GetChannels() != 1
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sinkErr error
			fe := &fakeEngine{synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
				sinkErr = tc.write(sink)
				return sinkErr
			}}
			stream := &fakeSynthStream{ctx: context.Background()}
			if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); err == nil {
				t.Fatalf("Synthesize err = nil, want validation error (sinkErr=%v)", sinkErr)
			}
			if sinkErr == nil {
				t.Fatal("invalid WritePCM returned nil")
			}
			for _, ch := range stream.chunks() {
				if tc.mustNotSee(ch) {
					t.Fatalf("invalid chunk reached the wire: %+v", ch)
				}
			}
		})
	}
}

// TestAdapt_AcceptsMonoF32LEAligned ensures the remaining valid v1.2 encoding
// reaches the wire unchanged (rate, channels, format, frame-aligned bytes).
func TestAdapt_AcceptsMonoF32LEAligned(t *testing.T) {
	pcm := []byte{0, 0, 0, 0, 0, 0, 128, 63} // 0.0f, 1.0f
	fe := &fakeEngine{synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
		return sink.WritePCM(pcm, 48000, 1, enginev1.PCMFormat_PCM_F32LE)
	}}
	stream := &fakeSynthStream{ctx: context.Background()}
	if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{Text: "f32"}, stream); err != nil {
		t.Fatalf("Synthesize F32LE: %v", err)
	}
	chunks := stream.chunks()
	if len(chunks) != 1 {
		t.Fatalf("chunks = %d, want 1 flushed on close", len(chunks))
	}
	c := chunks[0]
	if c.GetFormat() != enginev1.PCMFormat_PCM_F32LE || c.GetSampleRate() != 48000 || c.GetChannels() != 1 {
		t.Fatalf("F32LE chunk format = rate %d ch %d fmt %v", c.GetSampleRate(), c.GetChannels(), c.GetFormat())
	}
	if got := c.GetPcm(); len(got) != len(pcm) || string(got) != string(pcm) {
		t.Fatalf("F32LE PCM = %v, want %v", got, pcm)
	}
}
