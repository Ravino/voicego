//go:build !linux || !newfon_real || !cgo

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"math"

	enginesdk "voicego/pkg/sdk/engine"
)

// pcmStream converts core-rate signed 8-bit samples into the configured
// output rate and delivers frame-aligned S16LE mono chunks to the sink.
// writeInt8 and flush are not safe for concurrent use; a Synthesize call owns
// its stream.
type pcmStream struct {
	ctx       context.Context
	sink      enginesdk.Sink
	rate      uint32
	resampler resampler
	volumePct int32

	samples []int16
	pcmBuf  []byte
}

func newPCMStream(ctx context.Context, sink enginesdk.Sink, outRate uint32, wireVolume int32) (*pcmStream, error) {
	if outRate == 0 {
		return nil, errors.New("newfon: output sample rate must be positive")
	}
	if err := validateResampleRates(coreSampleRate, outRate); err != nil {
		return nil, err
	}
	resampler, err := newResampler(coreSampleRate, outRate)
	if err != nil {
		return nil, err
	}
	volume := wireVolume
	if volume < -100 {
		volume = -100
	} else if volume > 100 {
		volume = 100
	}
	return &pcmStream{
		ctx:       ctx,
		sink:      sink,
		rate:      outRate,
		resampler: resampler,
		volumePct: 100 + volume,
	}, nil
}

// writeInt8 accepts a block of core-rate mono int8 samples from the backend.
func (s *pcmStream) writeInt8(samples []int8) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if len(samples) == 0 {
		return nil
	}
	if cap(s.samples) < len(samples) {
		s.samples = make([]int16, len(samples))
	} else {
		s.samples = s.samples[:len(samples)]
	}
	for i, sample := range samples {
		value := int32(sample) * 256 * s.volumePct / 100
		if value > math.MaxInt16 {
			value = math.MaxInt16
		} else if value < math.MinInt16 {
			value = math.MinInt16
		}
		s.samples[i] = int16(value)
	}
	return s.resampler.process(s.samples, s.emit)
}

func (s *pcmStream) emit(frames []int16) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if len(frames) == 0 {
		return nil
	}
	size := len(frames) * 2
	if cap(s.pcmBuf) < size {
		s.pcmBuf = make([]byte, size)
	} else {
		s.pcmBuf = s.pcmBuf[:size]
	}
	for i, frame := range frames {
		binary.LittleEndian.PutUint16(s.pcmBuf[2*i:], uint16(frame))
	}
	return s.sink.WritePCM(s.pcmBuf, s.rate, 1, pcmFormat)
}

// flush emits the resampler tail at natural end of stream.
func (s *pcmStream) flush() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.resampler.flush(s.emit)
}
