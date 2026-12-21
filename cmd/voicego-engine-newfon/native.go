//go:build linux && newfon && cgo

package main

/*
#include <stdint.h>
#include <stdlib.h>
#include <newfon_core.h>

#define NEWFON_BLOCK_SAMPLES 200

extern int newfonWritePCM(uintptr_t handle, void *samples, size_t count);

static inline int newfon_callback_bridge(void *samples, size_t count, void *data) {
	return newfonWritePCM(*(uintptr_t *)data, samples, count);
}

static inline void newfon_stream(const newfon_conf_t *config, const char *text, uintptr_t handle) {
	int8_t buffer[NEWFON_BLOCK_SAMPLES];
	newfon_transfer(config, text, buffer, sizeof(buffer), newfon_callback_bridge, &handle);
}
*/
import "C"

import (
	"context"
	"encoding/binary"
	"runtime/cgo"
	"strings"
	"unsafe"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

type nativeStream struct {
	ctx      context.Context
	sink     enginesdk.Sink
	volume   int
	rate     uint32
	factor   int
	linear   bool
	previous int
	started  bool
	pcm      [2 * 4 * C.NEWFON_BLOCK_SAMPLES]byte
	err      error
}

func synthesizeNative(ctx context.Context, text string, voice int, cfg config, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var config C.newfon_conf_t
	C.newfon_config_init(&config)
	config.voice = C.int(voice)
	config.speech_rate = C.int(adjustWire(-int32(clampWire(req.GetRate())), cfg.Rate, C.NEWFON_RATE_MAX))
	config.pitch = C.int(adjustWire(req.GetPitch(), cfg.Pitch, 100))
	config.inflection = C.int(adjustWire(req.GetPitchRange(), cfg.Inflection, 100))
	config.acceleration = C.int(cfg.Acceleration)
	config.pause = C.int(cfg.InterclausePause)
	config.flags = C.int(cfg.ZeroCountMin << C.ZERO_COUNT_MIN_SHIFT)
	if cfg.LegacyRateAlgorithm {
		config.flags |= C.USE_LEGACY_RATE_ALGO
	}
	if cfg.DecimalPoint {
		config.flags |= C.DEC_SEP_POINT
	}
	if cfg.DecimalComma {
		config.flags |= C.DEC_SEP_COMMA
	}
	stream := &nativeStream{
		ctx: ctx, sink: sink, volume: 100 + clampWire(req.GetVolume()), rate: cfg.outputRate(),
		factor: cfg.InterpolationMultiplier, linear: cfg.InterpolationAlgorithm == "linear",
	}
	handle := cgo.NewHandle(stream)
	defer handle.Delete()
	encoded := C.CString(text)
	defer C.free(unsafe.Pointer(encoded))
	C.newfon_stream(&config, encoded, C.uintptr_t(handle))
	if stream.err != nil {
		return stream.err
	}
	return ctx.Err()
}

func clampWire(value int32) int { return int(max(-100, min(100, value))) }

func adjustWire(value int32, base, upper int) int {
	wire := clampWire(value)
	if wire < 0 {
		return base + wire*base/100
	}
	return base + wire*(upper-base)/100
}

func (s *nativeStream) convert(samples []int8) []byte {
	pos := 0
	for _, sample := range samples {
		value := int(sample) * 256 * s.volume / 100
		if !s.started || !s.linear {
			s.previous = value
			s.started = true
		}
		for i := 1; i <= s.factor; i++ {
			point := s.previous + (value-s.previous)*i/s.factor
			point = max(-32768, min(32767, point))
			binary.LittleEndian.PutUint16(s.pcm[pos:], uint16(int16(point)))
			pos += 2
		}
		s.previous = value
	}
	return s.pcm[:pos]
}

//export newfonWritePCM
func newfonWritePCM(handle C.uintptr_t, samples unsafe.Pointer, count C.size_t) C.int {
	stream := cgo.Handle(handle).Value().(*nativeStream)
	if stream.err != nil {
		return 1
	}
	if err := stream.ctx.Err(); err != nil {
		stream.err = err
		return 1
	}
	pcm := stream.convert(unsafe.Slice((*int8)(samples), int(count)))
	stream.err = stream.sink.WritePCM(pcm, stream.rate, 1, pcmFormat)
	if stream.err != nil {
		return 1
	}
	return 0
}
