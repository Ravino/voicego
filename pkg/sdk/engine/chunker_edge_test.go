package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func TestChunkByteSizeEdgeCases(t *testing.T) {
	if got := chunkByteSize(0, 1, enginev1.PCMFormat_PCM_S16LE); got != 0 {
		t.Errorf("rate 0 -> %d, want 0", got)
	}
	if got := chunkByteSize(1, 1, enginev1.PCMFormat_PCM_S16LE); got != 0 {
		t.Errorf("rate 1 (sub-frame) -> %d, want 0", got)
	}
	if got := chunkByteSize(1000, 0, enginev1.PCMFormat_PCM_S16LE); got != 0 {
		t.Errorf("channels 0 -> %d, want 0", got)
	}
	if got := chunkByteSize(1000, 1, enginev1.PCMFormat(99)); got != 0 {
		t.Errorf("unknown format -> %d, want 0 (never coerced to S16LE)", got)
	}
	if got := chunkByteSize(1000, 2, enginev1.PCMFormat_PCM_S16LE); got != 80 {
		t.Errorf("1000Hz stereo S16LE -> %d, want 80", got)
	}
	if got := chunkByteSize(1000, 1, enginev1.PCMFormat_PCM_F32LE); got != 80 {
		t.Errorf("1000Hz mono F32LE -> %d, want 80", got)
	}
	if got := chunkByteSize(48000, 2, enginev1.PCMFormat_PCM_S16LE); got != 3840 {
		t.Errorf("48000Hz stereo S16LE -> %d, want 3840", got)
	}
}

func TestChunkerEmptyAndValidationErrors(t *testing.T) {
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM(nil, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.writePCM([]byte{}, 0, 0, enginev1.PCMFormat(99))
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("empty writes emitted %d chunks, want 0", len(out))
	}

	// Strict v1.2 validation rejects each invalid chunk class before emitting.
	cases := []struct {
		name     string
		pcm      []byte
		rate     uint32
		channels uint32
		format   enginev1.PCMFormat
		wantSub  string
	}{
		{"rate zero", []byte{1, 2}, 0, 1, enginev1.PCMFormat_PCM_S16LE, "sample rate"},
		{"channels zero", []byte{1, 2}, 22050, 0, enginev1.PCMFormat_PCM_S16LE, "channel"},
		{"stereo", []byte{1, 2, 3, 4}, 22050, 2, enginev1.PCMFormat_PCM_S16LE, "channel"},
		{"unknown format", []byte{1, 2}, 22050, 1, enginev1.PCMFormat(99), "unsupported PCM format"},
		{"s16le misaligned", []byte{1, 2, 3}, 22050, 1, enginev1.PCMFormat_PCM_S16LE, "frame-aligned"},
		{"f32le misaligned", []byte{1, 2, 3}, 22050, 1, enginev1.PCMFormat_PCM_F32LE, "frame-aligned"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := collect(func(c *chunker) error {
				return c.writePCM(tc.pcm, tc.rate, tc.channels, tc.format)
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("write err = %v, want containing %q", err, tc.wantSub)
			}
			if len(out) != 0 {
				t.Fatalf("invalid write emitted %d chunks, want 0", len(out))
			}
		})
	}
}

func TestChunkerFormatChangeMidUtteranceRejected(t *testing.T) {
	target := chunkByteSize(22050, 1, enginev1.PCMFormat_PCM_S16LE)
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM([]byte{1, 2}, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		// First chunk emitted; queue a remainder under the old format, then
		// attempt a rate/format switch: must be rejected, not flushed.
		if err := c.writePCM(make([]byte, target+2), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.writePCM([]byte{9, 8, 7, 6, 5, 4, 3, 2}, 48000, 1, enginev1.PCMFormat_PCM_F32LE)
	})
	if err == nil || !strings.Contains(err.Error(), "changed mid-utterance") {
		t.Fatalf("format switch err = %v, want mid-utterance rejection", err)
	}
	for _, ch := range out {
		if ch.GetFormat() != enginev1.PCMFormat_PCM_S16LE || ch.GetSampleRate() != 22050 {
			t.Fatalf("chunk emitted with switched format/rate: %+v", ch)
		}
	}
}

func TestChunkerPropagatesEmitErrors(t *testing.T) {
	boom := errors.New("emit failed")
	cases := []struct {
		name string
		body func(c *chunker) error
	}{
		{"writePCM first emit", func(c *chunker) error {
			c.emit = func(*enginev1.AudioChunk) error { return boom }
			return c.writePCM([]byte{1, 2}, 22050, 1, enginev1.PCMFormat_PCM_S16LE)
		}},
		{"writePCM steady emit", func(c *chunker) error {
			target := chunkByteSize(22050, 1, enginev1.PCMFormat_PCM_S16LE)
			// First write succeeds (first-chunk emit), next steady emit fails.
			c.emit = failAfter(c, 1, boom)
			if err := c.writePCM([]byte{1, 2}, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			return c.writePCM(make([]byte, target), 22050, 1, enginev1.PCMFormat_PCM_S16LE)
		}},
		{"mark flush", func(c *chunker) error {
			c.emit = failAfter(c, 1, boom)
			if err := c.writePCM(make([]byte, 4), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			c.buf = []byte{1, 2}
			return c.mark("m")
		}},
		{"mark emit", func(c *chunker) error {
			c.emit = func(*enginev1.AudioChunk) error { return boom }
			return c.mark("m")
		}},
		{"progress flush", func(c *chunker) error {
			c.emit = failAfter(c, 1, boom)
			if err := c.writePCM(make([]byte, 4), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			c.buf = []byte{1, 2}
			return c.progress(10)
		}},
		{"progress emit", func(c *chunker) error {
			c.emit = func(*enginev1.AudioChunk) error { return boom }
			return c.progress(10)
		}},
		{"close flush", func(c *chunker) error {
			c.emit = failAfter(c, 1, boom)
			if err := c.writePCM(make([]byte, 4), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			c.buf = []byte{1, 2}
			return c.close()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newChunker(func(*enginev1.AudioChunk) error { return nil })
			if err := tc.body(c); !errors.Is(err, boom) {
				t.Fatalf("err = %v, want %v", err, boom)
			}
		})
	}
}

// failAfter returns an emit func that succeeds for the first okCalls calls and
// then returns err.
func failAfter(c *chunker, okCalls int, err error) emitFunc {
	orig := c.emit
	calls := 0
	return func(ch *enginev1.AudioChunk) error {
		calls++
		if calls > okCalls {
			return err
		}
		return orig(ch)
	}
}

func TestChunkerProgressEvent(t *testing.T) {
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM([]byte{1, 2}, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.progress(75)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("got %d chunks, want PCM then progress", len(out))
	}
	if out[1].GetProgress() == nil || out[1].GetProgress().GetPercent() != 75 {
		t.Fatalf("progress chunk = %v, want 75", out[1])
	}
}

func TestAdaptSynthesizeCloseFlushError(t *testing.T) {
	sendErr := errors.New("final send failed")
	fe := &fakeEngine{
		synthFn: func(_ context.Context, _ *enginev1.SynthRequest, sink Sink) error {
			// 60 bytes at 1000 Hz mono S16LE (target 40): writePCM emits the
			// first 40-byte chunk immediately, leaves 20 buffered; close()
			// flushes those 20 and fails on the second stream Send.
			return sink.WritePCM(make([]byte, 60), 1000, 1, enginev1.PCMFormat_PCM_S16LE)
		},
	}
	stream := &failNthSendStream{
		fakeSynthStream: &fakeSynthStream{ctx: context.Background()},
		failOn:          2,
		err:             sendErr,
	}
	if err := Adapt(fe).Synthesize(&enginev1.SynthRequest{}, stream); !errors.Is(err, sendErr) {
		t.Fatalf("Synthesize final flush error = %v, want %v", err, sendErr)
	}
}

type failNthSendStream struct {
	*fakeSynthStream
	failOn int
	calls  int
	err    error
}

func (s *failNthSendStream) Send(c *enginev1.AudioChunk) error {
	s.calls++
	if s.calls >= s.failOn {
		return s.err
	}
	return s.fakeSynthStream.Send(c)
}

// TestChunkerLowRatesEmitFrameAlignedChunks guards against the sub-50-Hz
// target underflow: the nominal 20 ms window rounds to zero frames, which used
// to force a 1-byte target and emit misaligned chunks the host rejects
// (ADR-0007 §2.5). Low rates must fall back to a one-frame aligned target.
func TestChunkerLowRatesEmitFrameAlignedChunks(t *testing.T) {
	formats := []struct {
		name  string
		value enginev1.PCMFormat
		frame int
	}{
		{"s16le", enginev1.PCMFormat_PCM_S16LE, 2},
		{"f32le", enginev1.PCMFormat_PCM_F32LE, 4},
	}
	for _, f := range formats {
		for rate := uint32(1); rate <= 51; rate++ {
			pcm := make([]byte, 3*f.frame)
			out, err := collect(func(c *chunker) error {
				if err := c.writePCM(pcm, rate, 1, f.value); err != nil {
					return err
				}
				return c.close()
			})
			if err != nil {
				t.Fatalf("%s rate %d: %v", f.name, rate, err)
			}
			total := 0
			for i, ch := range out {
				n := len(ch.GetPcm())
				if n == 0 || n%f.frame != 0 {
					t.Fatalf("%s rate %d: chunk %d has %d bytes, want a positive multiple of %d", f.name, rate, i, n, f.frame)
				}
				if ch.GetSampleRate() != rate || ch.GetChannels() != 1 || ch.GetFormat() != f.value {
					t.Fatalf("%s rate %d: chunk %d format = %dHz/%dch/%v", f.name, rate, i,
						ch.GetSampleRate(), ch.GetChannels(), ch.GetFormat())
				}
				total += n
			}
			if total != len(pcm) {
				t.Fatalf("%s rate %d: emitted %d bytes, want %d", f.name, rate, total, len(pcm))
			}
		}
	}
}
