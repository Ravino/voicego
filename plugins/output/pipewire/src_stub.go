//go:build !pipewire_real

package pipewire

import "fmt"

// newResampler is the default-build resampler constructor: a pure-Go linear
// interpolator that models libsamplerate's per-call continuity and post-flush
// EOF latch so the writer's Variant-C re-arm contract is exercised in CI. It
// matches src_real's failure semantics on input/output capacity saturation
// instead of silently truncating output.
func newResampler(srcRate, dstRate, maxInFrames int) (resampler, error) {
	return newGoLinearResampler(srcRate, dstRate, maxInFrames), nil
}

type goLinearResampler struct {
	srcRate int
	dstRate int
	ratio   float64
	maxIn   int
	phase   float64
	last    float32
	hasLast bool
	eof     bool
	closed  bool
}

func newGoLinearResampler(srcRate, dstRate, maxIn int) *goLinearResampler {
	if srcRate <= 0 {
		srcRate = 1
	}
	return &goLinearResampler{
		srcRate: srcRate,
		dstRate: dstRate,
		ratio:   float64(dstRate) / float64(srcRate),
		maxIn:   maxIn,
	}
}

func (r *goLinearResampler) setInputRate(inputRate int) {
	if inputRate > 0 && r.dstRate > 0 {
		r.srcRate = inputRate
		r.ratio = float64(r.dstRate) / float64(inputRate)
	}
	r.reset()
}

func (r *goLinearResampler) process(inMono []int16, outMono []float32, endOfInput bool) (int, error) {
	if r.eof {
		return 0, nil
	}
	if r.maxIn > 0 && len(inMono) > r.maxIn {
		return 0, fmt.Errorf("%w: input %d samples exceeds SRC input capacity %d",
			ErrSRCProcessFailed, len(inMono), r.maxIn)
	}
	if len(inMono) == 0 {
		if !endOfInput {
			return 0, nil
		}
		if r.hasLast {
			if len(outMono) <= 0 {
				return 0, fmt.Errorf("%w: output buffer has zero capacity", ErrSRCProcessFailed)
			}
			if len(outMono) == 1 {
				// Real libsamplerate writes the tail then needs another call
				// to observe gen==0, which fails with a full buffer; mirror it.
				return 0, fmt.Errorf("%w: output buffer 1 sample too small for SRC flush tail",
					ErrSRCProcessFailed)
			}
			r.hasLast = false
			r.eof = true
			outMono[0] = r.last
			return 1, nil
		}
		r.eof = true
		return 0, nil
	}
	if len(outMono) <= 0 {
		return 0, fmt.Errorf("%w: output buffer has zero capacity", ErrSRCProcessFailed)
	}

	step := 1.0 / r.ratio
	pos := r.phase
	out := 0
	for out < len(outMono) {
		idx := int(pos)
		if idx >= len(inMono) {
			break
		}
		frac := pos - float64(idx)
		var a, bSamp float32
		if idx == 0 && r.hasLast {
			a = r.last
		} else if idx > 0 {
			a = float32(inMono[idx-1]) / 32768.0
		} else {
			a = float32(inMono[idx]) / 32768.0
		}
		bSamp = float32(inMono[idx]) / 32768.0
		outMono[out] = a + (bSamp-a)*float32(frac)
		out++
		pos += step
	}

	// Saturation: output capacity filled before all input was consumed (or
	// exactly filled, matching src_real's gen==remainingOut error). Return the
	// error without committing partial filter state.
	if out >= len(outMono) {
		return out, fmt.Errorf("%w: output buffer %d samples too small: consumed to %.3f of %d input samples",
			ErrSRCProcessFailed, len(outMono), pos, len(inMono))
	}

	nextPhase := pos - float64(len(inMono))
	if nextPhase < 0 {
		return out, fmt.Errorf("%w: invalid resampler phase %.6f (input %d samples)",
			ErrSRCProcessFailed, nextPhase, len(inMono))
	}
	nextLast := float32(inMono[len(inMono)-1]) / 32768.0
	hasTail := r.hasLast || len(inMono) > 0
	if endOfInput {
		if hasTail {
			if out+1 >= len(outMono) {
				return out, fmt.Errorf("%w: output buffer %d samples too small for SRC flush tail",
					ErrSRCProcessFailed, len(outMono))
			}
			outMono[out] = nextLast
			out++
		}
		r.hasLast = false
		r.eof = true
	} else {
		r.last = nextLast
		r.hasLast = true
	}
	r.phase = nextPhase
	return out, nil
}

func (r *goLinearResampler) reset() {
	r.eof = false
	r.phase = 0
	r.last = 0
	r.hasLast = false
}

func (r *goLinearResampler) close() {
	r.closed = true
}
