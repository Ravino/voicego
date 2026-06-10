//go:build !alsa_real

package alsa

import "fmt"

// src_stub.go is the default-build (CI) ALSA resampler: a pure-Go linear-
// interpolation S16LE→S16LE converter. It is good enough to verify the
// front-stage frame-count math, the per-utterance rate change, and the
// reset/EOF re-arm contract without dragging libsamplerate into CI. The real
// SRC_SINC_FASTEST converter (src_real.go, alsa_real tag) is the production
// path; its OUTPUT QUALITY is owner-verified on real hardware (4.14), not here.

// newResampler is the build-tag-selected ALSA resampler constructor. The stub
// build returns the pure-Go linear converter; the alsa_real build (src_real.go)
// returns the libsamplerate-backed one. inputRate is the open-time/default
// engine rate (per-utterance rates arrive via setInputRate); deviceRate is the
// fixed ALSA output rate; channels is the interleaved channel count; maxInFrames
// bounds the largest input chunk.
func newResampler(inputRate, deviceRate, channels, maxInFrames int) (alsaResampler, error) {
	_ = channels // the linear stub processes a flat S16LE stream
	return newGoLinearResamplerS16(inputRate, deviceRate, maxInFrames), nil
}

// goLinearResamplerS16 is the stub alsaResampler. It carries the interpolation
// phase + last sample across calls (so chunk boundaries are seamless) and an
// EOF latch that mirrors libsamplerate's post-flush end-of-stream state: once
// flushed (endOfInput=true), process returns 0 frames for any further input
// until reset()/setInputRate clears it. Writer-goroutine-local; no locking.
type goLinearResamplerS16 struct {
	srcRate int
	dstRate int
	ratio   float64 // dstRate / srcRate

	phase   float64
	last    float32
	hasLast bool
	eof     bool

	// out is the reused S16LE output scratch, sized for the worst case at
	// construction so process is zero-alloc on the hot path.
	out []byte
}

func newGoLinearResamplerS16(srcRate, dstRate, maxInFrames int) *goLinearResamplerS16 {
	if srcRate <= 0 {
		srcRate = 1
	}
	worst := minSupportedInputRate
	if srcRate < worst {
		worst = srcRate
	}
	outFrames := maxOutFramesS16(maxInFrames, worst, dstRate)
	return &goLinearResamplerS16{
		srcRate: srcRate,
		dstRate: dstRate,
		ratio:   float64(dstRate) / float64(srcRate),
		out:     make([]byte, outFrames*2),
	}
}

func (r *goLinearResamplerS16) setInputRate(inputRate int) {
	if inputRate > 0 && r.dstRate > 0 {
		r.srcRate = inputRate
		r.ratio = float64(r.dstRate) / float64(inputRate)
	}
	r.reset()
}

func (r *goLinearResamplerS16) reset() {
	r.phase = 0
	r.last = 0
	r.hasLast = false
	r.eof = false
}

func (r *goLinearResamplerS16) close() {}

// process resamples S16LE src to the device rate. On the identity path
// (srcRate == dstRate) it returns src verbatim — zero cost for a device-rate
// engine. Otherwise it linearly interpolates into the reused S16LE scratch.
func (r *goLinearResamplerS16) process(src []byte, endOfInput bool) ([]byte, error) {
	// Identity: no rate change → no conversion, no copy (Phase 2 behaviour for
	// a device-rate engine is preserved bit-for-bit).
	if r.srcRate == r.dstRate {
		return src, nil
	}
	// EOF latch: after a flush, new input yields nothing until reset (models
	// libsamplerate's end-of-stream state — the multi-utterance cut class).
	if r.eof {
		return r.out[:0], nil
	}

	nIn := len(src) / 2
	// Guard over-cap input the same way the real backend does: the output
	// scratch is sized for maxChunkFrames at the worst-case rate, so a chunk
	// larger than that would silently truncate. Fail loud instead (a real
	// engine streams chunks well under max_chunk_frames).
	maxIn := len(r.out) * r.srcRate / r.dstRate
	if r.dstRate > 0 && nIn > maxIn+2 {
		return nil, fmt.Errorf("%w: input %d frames exceeds resampler capacity %d (configure alsa.max_chunk_frames)",
			ErrSRCProcessFailed, nIn, maxIn)
	}
	if nIn == 0 {
		// Pure flush: emit the one-sample group-delay stand-in so the
		// end-of-utterance tail is not dropped, then latch EOF.
		if endOfInput {
			r.eof = true
			if r.hasLast {
				r.hasLast = false
				return r.encodeOne(r.last), nil
			}
		}
		return r.out[:0], nil
	}

	in := func(i int) float32 {
		return float32(int16(uint16(src[2*i])|uint16(src[2*i+1])<<8)) / 32768.0
	}

	step := 1.0 / r.ratio // src samples per dst sample
	pos := r.phase
	maxOut := len(r.out) / 2
	out := 0
	for out < maxOut {
		idx := int(pos)
		if idx >= nIn {
			break
		}
		frac := pos - float64(idx)
		var a, b float32
		switch {
		case idx == 0 && r.hasLast:
			a = r.last
		case idx > 0:
			a = in(idx - 1)
		default:
			a = in(idx)
		}
		b = in(idx)
		v := a + (b-a)*float32(frac)
		r.encodeAt(out, v)
		out++
		pos += step
	}
	r.phase = pos - float64(nIn)
	if r.phase < 0 {
		r.phase = 0
	}
	r.last = in(nIn - 1)
	r.hasLast = true

	if endOfInput {
		r.eof = true
		if out < maxOut {
			r.encodeAt(out, r.last)
			r.hasLast = false
			out++
		}
	}
	return r.out[:out*2], nil
}

// encodeAt writes float32 sample v (in [-1,1)) as S16LE into out[i].
func (r *goLinearResamplerS16) encodeAt(i int, v float32) {
	s := int32(v * 32768.0)
	if s > 32767 {
		s = 32767
	} else if s < -32768 {
		s = -32768
	}
	r.out[2*i] = byte(int16(s))
	r.out[2*i+1] = byte(int16(s) >> 8)
}

// encodeOne writes a single S16LE sample to the start of the scratch and
// returns the one-frame slice (used by the flush tail).
func (r *goLinearResamplerS16) encodeOne(v float32) []byte {
	r.encodeAt(0, v)
	return r.out[:2]
}
