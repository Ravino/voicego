//go:build jack_real

package jack2

import (
	"errors"
	"fmt"
	"math"
	"testing"
)

func makeSRCTestMono(nFrames, rate int) []int16 {
	out := make([]int16, nFrames)
	for i := 0; i < nFrames; i++ {
		out[i] = int16(8000 * math.Sin(2*math.Pi*220*float64(i)/float64(rate)))
	}
	return out
}

// TestSRCRealHandlesLowInputRates exercises the real libsamplerate backend
// directly (no JACK server): rates at and below the old 16 kHz floor must
// resample without dropping the tail, and the EOF flush/reset cycle must work.
// This is the headless regression for CGT-3.
func TestSRCRealHandlesLowInputRates(t *testing.T) {
	const dstRate = 48000
	for _, inRate := range []int{8000, 11025, 16000, 22050, 24000} {
		t.Run(fmt.Sprintf("%d", inRate), func(t *testing.T) {
			const maxIn = 1024
			r, err := newSRCResampler(inRate, dstRate, maxIn)
			if err != nil {
				t.Fatalf("newSRCResampler(%d->%d): %v", inRate, dstRate, err)
			}
			defer r.close()

			worst := inRate
			if worst > minSupportedInputRate {
				worst = minSupportedInputRate
			}
			out := make([]float32, maxOutSamples(maxIn, worst, dstRate))
			in := makeSRCTestMono(maxIn, inRate)
			got, err := r.process(in, out, false)
			if err != nil {
				t.Fatalf("process: %v", err)
			}
			if got == 0 {
				t.Fatal("process produced no output")
			}
			allZero := true
			for _, v := range out[:got] {
				if v != 0 {
					allZero = false
					break
				}
			}
			if allZero {
				t.Fatal("resampled output is all zero")
			}

			// The filter group delay is emitted by the EOF flush; body+tail
			// must match the ratio.
			tail, err := r.process(nil, out, true)
			if err != nil {
				t.Fatalf("flush: %v", err)
			}
			want := maxIn * dstRate / inRate
			if total := got + tail; total < want-8 || total > want+8 {
				t.Fatalf("body+flush = %d frames (%d+%d), want ~%d (%d Hz -> %d Hz)",
					total, got, tail, want, inRate, dstRate)
			}
			// After reset, new input must produce output again.
			r.reset()
			got2, err := r.process(in, out, false)
			if err != nil {
				t.Fatalf("process after reset: %v", err)
			}
			if got2 == 0 {
				t.Fatal("process after reset produced no output (EOF latch not cleared)")
			}
		})
	}
}

// TestSRCRealRejectsOutputOverflow proves process returns ErrSRCProcessFailed
// when the caller's output buffer (sized for the 8000 Hz floor) cannot hold
// all output for a lower retuned rate — never silently drops the remainder.
func TestSRCRealRejectsOutputOverflow(t *testing.T) {
	const maxIn = 1024
	r, err := newSRCResampler(22050, 48000, maxIn)
	if err != nil {
		t.Fatalf("newSRCResampler: %v", err)
	}
	defer r.close()

	r.setInputRate(4000) // 12x output; scratch is sized for 6x
	out := make([]float32, maxOutSamples(maxIn, minSupportedInputRate, 48000))
	in := makeSRCTestMono(maxIn, 4000)
	_, err = r.process(in, out, false)
	if err == nil {
		t.Fatal("process at 4000 Hz full chunk returned nil error; expected overflow error, not silent truncation")
	}
	if !errors.Is(err, ErrSRCProcessFailed) {
		t.Fatalf("err=%v does not wrap ErrSRCProcessFailed", err)
	}
}
