//go:build alsa_real

package alsa

// src_real.go is the production ALSA resampler front-stage: libsamplerate
// SRC_SINC_FASTEST, the same converter the JACK sink uses. It converts the
// engine's per-utterance S16LE input rate to the ALSA device rate and emits
// S16LE PCM for the FROZEN Phase 2 writei path (serveWrite). The writer
// applies anti-clip headroom to the input BEFORE this stage, so SINC
// inter-sample overshoot has headroom and is not clamped by
// src_float_to_short_array (see serveWriteResampled).
//
// CGO justification: libsamplerate is the quality SRC used throughout voicego's
// audio path (the JACK sink already links it). The alternative — relying on the
// ALSA plug-chain's integer SRC — is exactly what produced the chipmunk/click
// cascade the Phase 2 notes document; opening at the device rate and resampling
// in float here removes that variable. See PHASE2_AUDIO_NOTES.md §3.1.
//
// AUDIO QUALITY of this front-stage on real hardware (artifacts/clicks) is the
// owner's 4.14 listening acceptance — NOT verified in CI (no audio device).

// #cgo pkg-config: samplerate
// #include <samplerate.h>
// #include <stdlib.h>
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// newResampler is the build-tag-selected ALSA resampler constructor (alsa_real
// build → libsamplerate). See the stub's newResampler for the contract.
func newResampler(inputRate, deviceRate, channels, maxInFrames int) (alsaResampler, error) {
	return newSRCResamplerS16(inputRate, deviceRate, channels, maxInFrames)
}

// srcResamplerS16 wraps libsamplerate for the ALSA S16LE→S16LE front-stage.
// inF / outF are C-heap float32 buffers; outS16 is the Go S16LE result scratch.
// All sized at construction for the worst case (lowest input rate) so process
// is zero-alloc on the hot path. Channels is the interleaved channel count
// (1 for every current engine; libsamplerate processes N-channel interleaved).
type srcResamplerS16 struct {
	state    *C.SRC_STATE
	ratio    C.double
	dstRate  int
	channels int
	closeFn  sync.Once

	inF    *C.float
	outF   *C.float
	inCap  int // float samples (frames*channels)
	outCap int // float samples (frames*channels)

	outS16 []byte // S16LE result, frames*channels*2 bytes
}

func newSRCResamplerS16(srcRate, dstRate, channels, maxInFrames int) (*srcResamplerS16, error) {
	if maxInFrames <= 0 {
		return nil, fmt.Errorf("%w: maxInFrames must be > 0, got %d", ErrSRCInitFailed, maxInFrames)
	}
	if channels <= 0 {
		channels = 1
	}
	var cerr C.int
	state := C.src_new(C.SRC_SINC_FASTEST, C.int(channels), &cerr)
	if state == nil {
		return nil, fmt.Errorf("%w: src_new error %d", ErrSRCInitFailed, int(cerr))
	}

	worst := minSupportedInputRate
	if srcRate < worst {
		worst = srcRate
	}
	inFrames := maxInFrames
	outFrames := maxOutFramesS16(maxInFrames, worst, dstRate)
	inCap := inFrames * channels
	outCap := outFrames * channels

	inF := (*C.float)(C.malloc(C.size_t(inCap) * C.size_t(unsafe.Sizeof(C.float(0)))))
	if inF == nil {
		C.src_delete(state)
		return nil, fmt.Errorf("%w: malloc SRC input buffer", ErrSRCInitFailed)
	}
	outF := (*C.float)(C.malloc(C.size_t(outCap) * C.size_t(unsafe.Sizeof(C.float(0)))))
	if outF == nil {
		C.free(unsafe.Pointer(inF))
		C.src_delete(state)
		return nil, fmt.Errorf("%w: malloc SRC output buffer", ErrSRCInitFailed)
	}

	return &srcResamplerS16{
		state:    state,
		ratio:    C.double(dstRate) / C.double(srcRate),
		dstRate:  dstRate,
		channels: channels,
		inF:      inF,
		outF:     outF,
		inCap:    inCap,
		outCap:   outCap,
		outS16:   make([]byte, outCap*2),
	}, nil
}

func (r *srcResamplerS16) setInputRate(inputRate int) {
	if inputRate > 0 && r.dstRate > 0 {
		r.ratio = C.double(r.dstRate) / C.double(inputRate)
	}
	r.reset()
}

func (r *srcResamplerS16) reset() {
	if r.state != nil {
		C.src_reset(r.state)
	}
}

func (r *srcResamplerS16) close() {
	r.closeFn.Do(func() {
		if r.state != nil {
			C.src_delete(r.state)
			r.state = nil
		}
		if r.inF != nil {
			C.free(unsafe.Pointer(r.inF))
			r.inF = nil
		}
		if r.outF != nil {
			C.free(unsafe.Pointer(r.outF))
			r.outF = nil
		}
	})
}

// process resamples S16LE src to the device rate, returning S16LE PCM. Identity
// (ratio==1) returns src verbatim. Otherwise: S16→float (into the C input
// buffer), src_process (looping while libsamplerate reports
// input_frames_used < input_frames), float→S16 (into the reused Go scratch).
//
// Honouring input_frames_used is mandatory: when the output buffer fills,
// src_process consumes only a prefix of the input and reports it via
// input_frames_used. The old single-call code returned the generated output
// and silently dropped the unconsumed input remainder (visible at input rates
// below the output-buffer sizing floor). We loop until all input is consumed
// and return an error (never truncate) if the fixed output scratch cannot
// hold the result.
//
// endOfInput=true flushes libsamplerate's internal filter tail after the
// input (if any) is consumed, and a pure flush is src=nil with endOfInput=true.
func (r *srcResamplerS16) process(src []byte, endOfInput bool) ([]byte, error) {
	if r.ratio == 1 {
		return src, nil
	}
	inSamples := len(src) / 2 // total int16 samples (frames*channels)
	if inSamples == 0 && !endOfInput {
		return r.outS16[:0], nil
	}
	if inSamples > r.inCap {
		return nil, fmt.Errorf("%w: input %d samples exceeds SRC capacity %d",
			ErrSRCProcessFailed, inSamples, r.inCap)
	}

	if inSamples > 0 {
		// Reinterpret the caller's S16LE bytes as []int16 for the C conversion.
		shorts := unsafe.Slice((*C.short)(unsafe.Pointer(&src[0])), inSamples)
		C.src_short_to_float_array(&shorts[0], r.inF, C.int(inSamples))
	}

	channels := r.channels
	inFrames := inSamples / channels
	maxOutFrames := r.outCap / channels
	inFloats := unsafe.Slice(r.inF, r.inCap)

	producedSamples := 0
	consumedFrames := 0

	// Stage 1: feed the input, looping on input_frames_used until every frame
	// is accepted or the output scratch fills.
	for consumedFrames < inFrames {
		remainingOut := maxOutFrames - producedSamples/channels
		if remainingOut <= 0 {
			return nil, fmt.Errorf("%w: output capacity %d frames too small: consumed %d of %d input frames",
				ErrSRCProcessFailed, maxOutFrames, consumedFrames, inFrames)
		}
		var data C.SRC_DATA
		data.data_in = &inFloats[consumedFrames*channels]
		data.input_frames = C.long(inFrames - consumedFrames)
		data.data_out = r.outF
		data.output_frames = C.long(remainingOut)
		data.src_ratio = r.ratio
		data.end_of_input = 0

		if rc := C.src_process(r.state, &data); rc != 0 {
			return nil, fmt.Errorf("%w: rc=%d", ErrSRCProcessFailed, int(rc))
		}
		used := int(data.input_frames_used)
		gen := int(data.output_frames_gen)
		if used < 0 || used > inFrames-consumedFrames {
			return nil, fmt.Errorf("%w: invalid input_frames_used=%d (remaining %d)",
				ErrSRCProcessFailed, used, inFrames-consumedFrames)
		}
		if gen < 0 || gen > remainingOut {
			return nil, fmt.Errorf("%w: invalid output_frames_gen=%d (capacity %d)",
				ErrSRCProcessFailed, gen, remainingOut)
		}
		if gen == remainingOut {
			// The output scratch filled completely. libsamplerate may have
			// consumed all input yet still hold generated/pending output in
			// its internal buffer, so returning now would silently truncate
			// the chunk. Fail loud instead; the scratch is sized for the
			// supported input floor so this only fires below it.
			return nil, fmt.Errorf("%w: output capacity %d frames saturated after %d of %d input frames",
				ErrSRCProcessFailed, maxOutFrames, consumedFrames+used, inFrames)
		}
		if gen > 0 {
			genSamples := gen * channels
			dstShorts := unsafe.Slice((*C.short)(unsafe.Pointer(&r.outS16[producedSamples*2])), genSamples)
			C.src_float_to_short_array(r.outF, &dstShorts[0], C.int(genSamples))
			producedSamples += genSamples
		}
		consumedFrames += used
		if used == 0 && gen == 0 {
			return nil, fmt.Errorf("%w: src_process made no progress (consumed %d of %d input frames)",
				ErrSRCProcessFailed, consumedFrames, inFrames)
		}
	}

	// Stage 2: flush the resampler's internal filter tail at end of stream.
	if endOfInput {
		for {
			remainingOut := maxOutFrames - producedSamples/channels
			if remainingOut <= 0 {
				return nil, fmt.Errorf("%w: output capacity %d frames too small for SRC flush tail",
					ErrSRCProcessFailed, maxOutFrames)
			}
			var data C.SRC_DATA
			data.data_in = r.inF
			data.input_frames = 0
			data.data_out = r.outF
			data.output_frames = C.long(remainingOut)
			data.src_ratio = r.ratio
			data.end_of_input = 1

			if rc := C.src_process(r.state, &data); rc != 0 {
				return nil, fmt.Errorf("%w: flush rc=%d", ErrSRCProcessFailed, int(rc))
			}
			gen := int(data.output_frames_gen)
			if gen < 0 || gen > remainingOut {
				return nil, fmt.Errorf("%w: invalid flush output_frames_gen=%d (capacity %d)",
					ErrSRCProcessFailed, gen, remainingOut)
			}
			if gen == 0 {
				break
			}
			genSamples := gen * channels
			dstShorts := unsafe.Slice((*C.short)(unsafe.Pointer(&r.outS16[producedSamples*2])), genSamples)
			C.src_float_to_short_array(r.outF, &dstShorts[0], C.int(genSamples))
			producedSamples += genSamples
		}
	}

	return r.outS16[:producedSamples*2], nil
}
