//go:build pipewire_real

package pipewire

// #cgo pkg-config: samplerate
// #include <samplerate.h>
// #include <stdlib.h>
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// newResampler is the build-tag-selected resampler constructor for the
// pipewire_real build (libsamplerate SRC_SINC_FASTEST, mono).
func newResampler(srcRate, dstRate, maxInFrames int) (resampler, error) {
	return newSRCResampler(srcRate, dstRate, maxInFrames)
}

// srcResampler wraps libsamplerate SRC_STATE. Its input/output float buffers
// live in C memory so SRC_DATA carries no Go pointers (no runtime.Pinner on
// the writer hot path). All scratch is allocated once at Open.
type srcResampler struct {
	state   *C.SRC_STATE
	ratio   C.double
	dstRate int
	closeFn sync.Once

	inBuf  *C.float
	outBuf *C.float
	inCap  int
	outCap int
}

func newSRCResampler(srcRate, dstRate, maxInFrames int) (*srcResampler, error) {
	if maxInFrames <= 0 {
		return nil, fmt.Errorf("%w: maxInFrames must be > 0, got %d", ErrSRCInitFailed, maxInFrames)
	}
	var cerr C.int
	state := C.src_new(C.SRC_SINC_FASTEST, 1, &cerr)
	if state == nil {
		return nil, fmt.Errorf("%w: src_new error %d", ErrSRCInitFailed, int(cerr))
	}

	inCap := maxInFrames
	worst := minSupportedInputRate
	if srcRate > 0 && srcRate < worst {
		worst = srcRate
	}
	outCap := maxOutSamples(maxInFrames, worst, dstRate)

	inBuf := (*C.float)(C.malloc(C.size_t(inCap) * C.size_t(unsafe.Sizeof(C.float(0)))))
	if inBuf == nil {
		C.src_delete(state)
		return nil, fmt.Errorf("%w: malloc SRC input buffer (%d samples)", ErrSRCInitFailed, inCap)
	}
	outBuf := (*C.float)(C.malloc(C.size_t(outCap) * C.size_t(unsafe.Sizeof(C.float(0)))))
	if outBuf == nil {
		C.free(unsafe.Pointer(inBuf))
		C.src_delete(state)
		return nil, fmt.Errorf("%w: malloc SRC output buffer (%d samples)", ErrSRCInitFailed, outCap)
	}

	return &srcResampler{
		state:   state,
		ratio:   C.double(dstRate) / C.double(srcRate),
		dstRate: dstRate,
		inBuf:   inBuf,
		outBuf:  outBuf,
		inCap:   inCap,
		outCap:  outCap,
	}, nil
}

func (r *srcResampler) setInputRate(inputRate int) {
	if inputRate > 0 && r.dstRate > 0 {
		r.ratio = C.double(r.dstRate) / C.double(inputRate)
	}
	r.reset()
}

func (r *srcResampler) process(inMono []int16, outMono []float32, endOfInput bool) (int, error) {
	if len(inMono) == 0 && !endOfInput {
		return 0, nil
	}
	if len(inMono) > r.inCap {
		return 0, fmt.Errorf("%w: input %d samples exceeds SRC input capacity %d",
			ErrSRCProcessFailed, len(inMono), r.inCap)
	}
	if len(inMono) > 0 {
		C.src_short_to_float_array(
			(*C.short)(unsafe.Pointer(&inMono[0])),
			r.inBuf,
			C.int(len(inMono)),
		)
	}

	maxOut := len(outMono)
	if maxOut > r.outCap {
		maxOut = r.outCap
	}
	if maxOut <= 0 {
		return 0, fmt.Errorf("%w: output buffer has zero capacity", ErrSRCProcessFailed)
	}

	inFloats := unsafe.Slice(r.inBuf, r.inCap)
	produced := 0
	consumed := 0

	for consumed < len(inMono) {
		remainingOut := maxOut - produced
		if remainingOut <= 0 {
			return produced, fmt.Errorf("%w: output buffer %d samples too small: consumed %d of %d input samples",
				ErrSRCProcessFailed, maxOut, consumed, len(inMono))
		}
		var data C.SRC_DATA
		data.data_in = &inFloats[consumed]
		data.input_frames = C.long(len(inMono) - consumed)
		data.data_out = r.outBuf
		data.output_frames = C.long(remainingOut)
		data.src_ratio = r.ratio
		data.end_of_input = 0

		if rc := C.src_process(r.state, &data); rc != 0 {
			return produced, fmt.Errorf("%w: rc=%d", ErrSRCProcessFailed, int(rc))
		}
		used := int(data.input_frames_used)
		gen := int(data.output_frames_gen)
		if used < 0 || used > len(inMono)-consumed {
			return produced, fmt.Errorf("%w: invalid input_frames_used=%d (remaining %d)",
				ErrSRCProcessFailed, used, len(inMono)-consumed)
		}
		if gen < 0 || gen > remainingOut {
			return produced, fmt.Errorf("%w: invalid output_frames_gen=%d (capacity %d)",
				ErrSRCProcessFailed, gen, remainingOut)
		}
		if gen == remainingOut {
			return produced, fmt.Errorf("%w: output buffer %d samples saturated after %d of %d input samples",
				ErrSRCProcessFailed, maxOut, consumed+used, len(inMono))
		}
		if gen > 0 {
			copy(outMono[produced:produced+gen], unsafe.Slice((*float32)(unsafe.Pointer(r.outBuf)), gen))
			produced += gen
		}
		consumed += used
		if used == 0 && gen == 0 {
			return produced, fmt.Errorf("%w: src_process made no progress (consumed %d of %d input samples)",
				ErrSRCProcessFailed, consumed, len(inMono))
		}
	}

	if endOfInput {
		for {
			remainingOut := maxOut - produced
			if remainingOut <= 0 {
				return produced, fmt.Errorf("%w: output buffer %d samples too small for SRC flush tail",
					ErrSRCProcessFailed, maxOut)
			}
			var data C.SRC_DATA
			data.data_in = r.inBuf
			data.input_frames = 0
			data.data_out = r.outBuf
			data.output_frames = C.long(remainingOut)
			data.src_ratio = r.ratio
			data.end_of_input = 1

			if rc := C.src_process(r.state, &data); rc != 0 {
				return produced, fmt.Errorf("%w: flush rc=%d", ErrSRCProcessFailed, int(rc))
			}
			gen := int(data.output_frames_gen)
			if gen < 0 || gen > remainingOut {
				return produced, fmt.Errorf("%w: invalid flush output_frames_gen=%d (capacity %d)",
					ErrSRCProcessFailed, gen, remainingOut)
			}
			if gen == 0 {
				break
			}
			copy(outMono[produced:produced+gen], unsafe.Slice((*float32)(unsafe.Pointer(r.outBuf)), gen))
			produced += gen
		}
	}

	return produced, nil
}

func (r *srcResampler) reset() {
	if r.state != nil {
		C.src_reset(r.state)
	}
}

func (r *srcResampler) close() {
	r.closeFn.Do(func() {
		if r.state != nil {
			C.src_delete(r.state)
			r.state = nil
		}
		if r.inBuf != nil {
			C.free(unsafe.Pointer(r.inBuf))
			r.inBuf = nil
		}
		if r.outBuf != nil {
			C.free(unsafe.Pointer(r.outBuf))
			r.outBuf = nil
		}
	})
}
