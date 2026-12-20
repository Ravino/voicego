//go:build pipewire_real

package pipewire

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

			tail, err := r.process(nil, out, true)
			if err != nil {
				t.Fatalf("flush: %v", err)
			}
			want := maxIn * dstRate / inRate
			if total := got + tail; total < want-8 || total > want+8 {
				t.Fatalf("body+flush = %d frames (%d+%d), want ~%d", total, got, tail, want)
			}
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

func TestSRCRealRejectsOutputOverflow(t *testing.T) {
	const maxIn = 1024
	r, err := newSRCResampler(22050, 48000, maxIn)
	if err != nil {
		t.Fatalf("newSRCResampler: %v", err)
	}
	defer r.close()

	r.setInputRate(4000)
	out := make([]float32, maxOutSamples(maxIn, minSupportedInputRate, 48000))
	in := makeSRCTestMono(maxIn, 4000)
	_, err = r.process(in, out, false)
	if err == nil {
		t.Fatal("process at 4000 Hz full chunk returned nil; expected overflow error")
	}
	if !errors.Is(err, ErrSRCProcessFailed) {
		t.Fatalf("err=%v does not wrap ErrSRCProcessFailed", err)
	}
}

func TestSRCRealVariantCRearmAcrossRates(t *testing.T) {
	r, err := newSRCResampler(22050, 48000, 1024)
	if err != nil {
		t.Fatalf("newSRCResampler: %v", err)
	}
	defer r.close()
	out := make([]float32, maxOutSamples(1024, minSupportedInputRate, 48000))
	for _, rate := range []int{24000, 16000, 22050} {
		r.setInputRate(rate)
		in := makeSRCTestMono(512, rate)
		got, err := r.process(in, out, false)
		if err != nil {
			t.Fatalf("process(rate=%d): %v", rate, err)
		}
		if got == 0 {
			t.Fatalf("process(rate=%d) produced no output", rate)
		}
		// Flush tail then re-arm again (the next setInputRate resets EOF).
		if _, err := r.process(nil, out, true); err != nil {
			t.Fatalf("flush(rate=%d): %v", rate, err)
		}
	}
}
