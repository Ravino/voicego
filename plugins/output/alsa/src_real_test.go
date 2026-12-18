//go:build alsa_real

package alsa

import (
	"errors"
	"fmt"
	"math"
	"testing"
)

func makeSRCTestS16(nFrames, rate int) []byte {
	out := make([]byte, nFrames*2)
	for i := 0; i < nFrames; i++ {
		v := int16(8000 * math.Sin(2*math.Pi*220*float64(i)/float64(rate)))
		out[2*i] = byte(v)
		out[2*i+1] = byte(v >> 8)
	}
	return out
}

// TestSRCRealHandlesLowInputRates exercises the real libsamplerate front-stage
// directly (no ALSA device): rates at and below the old 16 kHz floor must
// resample without dropping the tail, and the EOF flush must work. This is
// the headless regression for CGT-3.
func TestSRCRealHandlesLowInputRates(t *testing.T) {
	const dstRate = 48000
	for _, inRate := range []int{8000, 11025, 16000, 22050, 24000} {
		t.Run(fmt.Sprintf("%d", inRate), func(t *testing.T) {
			const maxIn = 1024
			r, err := newResampler(inRate, dstRate, 1, maxIn)
			if err != nil {
				t.Fatalf("newResampler(%d->%d): %v", inRate, dstRate, err)
			}
			defer r.close()

			src := makeSRCTestS16(maxIn, inRate)
			out, err := r.process(src, false)
			if err != nil {
				t.Fatalf("process: %v", err)
			}
			got := len(out) / 2
			if got == 0 {
				t.Fatal("process produced no output")
			}
			allZero := true
			for _, b := range out {
				if b != 0 {
					allZero = false
					break
				}
			}
			if allZero {
				t.Fatal("resampled output is all zero")
			}

			// The filter group delay is emitted by the EOF flush; body+tail
			// must match the ratio.
			tail, err := r.process(nil, true)
			if err != nil {
				t.Fatalf("flush: %v", err)
			}
			want := maxIn * dstRate / inRate
			if total := got + len(tail)/2; total < want-8 || total > want+8 {
				t.Fatalf("body+flush = %d frames (%d+%d), want ~%d (%d Hz -> %d Hz)",
					total, got, len(tail)/2, want, inRate, dstRate)
			}
			// After reset, new input must produce output again.
			r.reset()
			out2, err := r.process(src, false)
			if err != nil {
				t.Fatalf("process after reset: %v", err)
			}
			if len(out2) == 0 {
				t.Fatal("process after reset produced no output (EOF latch not cleared)")
			}
		})
	}
}

// TestSRCRealRejectsOutputOverflow proves that when the fixed output scratch
// cannot hold all output for a below-floor rate, process returns an error
// instead of silently truncating the unconsumed input remainder.
func TestSRCRealRejectsOutputOverflow(t *testing.T) {
	const maxIn = 1024
	// Construct at 22050 so the scratch is sized for the 8000 Hz floor (6x).
	r, err := newResampler(22050, 48000, 1, maxIn)
	if err != nil {
		t.Fatalf("newResampler: %v", err)
	}
	defer r.close()

	// Retune to 4000 Hz: 12x output for a full chunk exceeds the 6x scratch.
	r.setInputRate(4000)
	src := makeSRCTestS16(maxIn, 4000)
	_, err = r.process(src, false)
	if err == nil {
		t.Fatal("process at 4000 Hz full chunk returned nil error; expected overflow error, not silent truncation")
	}
	if !errors.Is(err, ErrSRCProcessFailed) {
		t.Fatalf("err=%v does not wrap ErrSRCProcessFailed", err)
	}
}
