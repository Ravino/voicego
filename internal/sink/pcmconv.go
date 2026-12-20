package sink

import (
	"encoding/binary"
	"fmt"
	"math"

	"voicego/pkg/api/types"
)

// PCM conversion and validation helpers shared by the in-process sink
// adapters. ADR-0007 §2.5 and the v2.2 plan §6.1 make the strict PCM contract
// normative: non-empty chunks carry mono S16LE or F32LE with a positive rate
// and a frame-aligned length. ALSA and JACK normalize F32LE to their internal
// S16LE pipeline; the conversion rules here are exact:
//
//   - little-endian IEEE-754 float32 input;
//   - NaN and ±Inf become 0;
//   - values are clamped to [-1, +1];
//   - rounding is round-to-nearest, with the asymmetric int16 endpoints
//     -1.0 → -32768 and +1.0 → +32767 (positive scale 32767, negative scale
//     32768) and no dithering.

// ValidateMonoFormat checks that format is a mono S16LE/F32LE descriptor with
// a positive sample rate — the only v1.2 engine layout. Callers wrap the
// returned error with their package's ErrFormatMismatch sentinel.
func ValidateMonoFormat(format types.PCMFormat) error {
	if !format.SampleFormat.Valid() {
		return fmt.Errorf("unknown sample format %d", uint8(format.SampleFormat))
	}
	if format.Channels != 1 {
		return fmt.Errorf("channels must be 1 (mono), got %d", format.Channels)
	}
	if format.SampleRate <= 0 {
		return fmt.Errorf("invalid sample rate %d", format.SampleRate)
	}
	return nil
}

// ValidateMonoChunk validates a chunk's format and frame alignment. Empty PCM
// is an event-only marker and is accepted without validation (ADR-0007 §2.5).
func ValidateMonoChunk(pcm []byte, format types.PCMFormat) error {
	if len(pcm) == 0 {
		return nil
	}
	if err := ValidateMonoFormat(format); err != nil {
		return err
	}
	bps := format.SampleFormat.BytesPerSample()
	if bps == 0 || len(pcm)%bps != 0 {
		return fmt.Errorf("pcm length %d is not aligned to %d-byte %s frames",
			len(pcm), bps, format.SampleFormat)
	}
	return nil
}

// NormalizeMonoPCM validates a non-empty mono chunk and returns S16LE PCM for
// the sink's internal pipeline. S16LE chunks are returned as-is (no copy);
// F32LE chunks are converted into dst, reusing its capacity when possible.
// The returned converted slice is owned by the caller's scratch until the sink
// consumes it. An empty chunk returns (nil, nil).
func NormalizeMonoPCM(dst, pcm []byte, format types.PCMFormat) ([]byte, error) {
	if len(pcm) == 0 {
		return nil, nil
	}
	if err := ValidateMonoChunk(pcm, format); err != nil {
		return nil, err
	}
	switch format.SampleFormat {
	case types.FormatS16LE:
		return pcm, nil
	case types.FormatF32LE:
		return F32LEToS16LE(dst, pcm), nil
	default:
		// ValidateMonoChunk already rejected this; keep the switch exhaustive.
		return nil, fmt.Errorf("unknown sample format %d", uint8(format.SampleFormat))
	}
}

// F32LEToS16LE converts little-endian float32 samples to little-endian int16
// samples, reusing dst when it has enough capacity. src must be a multiple of
// 4 bytes (callers validate first); any trailing partial sample is ignored.
// The returned slice has length len(src)/2 and aliases dst.
func F32LEToS16LE(dst, src []byte) []byte {
	n := len(src) / 4
	outLen := n * 2
	if cap(dst) < outLen {
		dst = make([]byte, outLen)
	} else {
		dst = dst[:outLen]
	}
	for i := 0; i < n; i++ {
		v := math.Float32frombits(binary.LittleEndian.Uint32(src[i*4:]))
		s := floatToS16(v)
		binary.LittleEndian.PutUint16(dst[i*2:], uint16(s))
	}
	return dst
}

// floatToS16 implements the ADR-0007 conversion rule for one sample.
func floatToS16(v float32) int16 {
	f := float64(v)
	switch {
	case math.IsNaN(f) || math.IsInf(f, 0):
		return 0
	case f >= 1:
		return 32767
	case f <= -1:
		return -32768
	case f >= 0:
		return int16(math.Round(f * 32767.0))
	default:
		return int16(math.Round(f * 32768.0))
	}
}
