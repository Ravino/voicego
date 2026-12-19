package engine

import (
	"context"
	"errors"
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
	if got := chunkByteSize(1000, 0, enginev1.PCMFormat_PCM_S16LE); got != 40 {
		t.Errorf("channels 0 (guarded to 1) -> %d, want 40", got)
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

func TestChunkerEmptyAndDegenerateFormat(t *testing.T) {
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM(nil, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		if err := c.writePCM([]byte{}, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("empty writes emitted %d chunks, want 0", len(out))
	}

	// rate=0 is degenerate: target=0, so every write flushes immediately.
	out, err = collect(func(c *chunker) error {
		if err := c.writePCM([]byte{1, 2}, 0, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.writePCM([]byte{3, 4, 5}, 0, 1, enginev1.PCMFormat_PCM_S16LE)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || len(out[0].GetPcm()) != 2 || len(out[1].GetPcm()) != 3 {
		t.Fatalf("degenerate format chunks = %d, want two flush-always chunks", len(out))
	}
}

func TestChunkerFormatChangeFlushesOldBuffer(t *testing.T) {
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM([]byte{1, 2, 3}, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		// First chunk already emitted; queue a 2-byte remainder under the old
		// format, then switch formats: the old remainder must flush first.
		target := chunkByteSize(22050, 1, enginev1.PCMFormat_PCM_S16LE)
		if err := c.writePCM(make([]byte, target+2), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		if err := c.writePCM([]byte{9, 8, 7}, 48000, 2, enginev1.PCMFormat_PCM_F32LE); err != nil {
			return err
		}
		if err := c.writePCM([]byte{6, 5, 4}, 48000, 2, enginev1.PCMFormat_PCM_F32LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	seenF32 := false
	oldRemainder := 0
	for _, ch := range out {
		if ch.GetFormat() == enginev1.PCMFormat_PCM_F32LE {
			seenF32 = true
			continue
		}
		if seenF32 {
			t.Errorf("S16LE chunk appeared after F32LE format switch")
		}
		if ch.GetSampleRate() == 22050 && len(ch.GetPcm()) == 2 {
			oldRemainder++
		}
	}
	if oldRemainder != 1 {
		t.Errorf("old-format remainder (2 bytes) flushed %d times, want 1 on format change", oldRemainder)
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
			if err := c.writePCM([]byte{1}, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			return c.writePCM(make([]byte, target), 22050, 1, enginev1.PCMFormat_PCM_S16LE)
		}},
		{"format switch flush", func(c *chunker) error {
			c.emit = failAfter(c, 1, boom)
			if err := c.writePCM(make([]byte, 4), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
			c.buf = []byte{1, 2}
			return c.writePCM([]byte{3}, 48000, 1, enginev1.PCMFormat_PCM_S16LE)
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
