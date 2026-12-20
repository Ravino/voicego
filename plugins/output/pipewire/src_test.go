package pipewire

import (
	"errors"
	"fmt"
	"testing"
)

// TestResamplerRejectsOutputOverflow is build-tag independent: both the real
// libsamplerate wrapper and the default stub resampler must return an error
// wrapping ErrSRCProcessFailed when the output buffer cannot hold the
// resampled chunk (stub/real parity for low input rates).
func TestResamplerRejectsOutputOverflow(t *testing.T) {
	const maxIn = 1024
	r, err := newResampler(22050, 48000, maxIn)
	if err != nil {
		t.Fatalf("newResampler: %v", err)
	}
	defer r.close()

	r.setInputRate(4000)
	out := make([]float32, maxOutSamples(maxIn, minSupportedInputRate, 48000))
	in := make([]int16, maxIn)
	_, err = r.process(in, out, false)
	if err == nil {
		t.Fatal("process at 4000 Hz full chunk returned nil; expected overflow error")
	}
	if !errors.Is(err, ErrSRCProcessFailed) {
		t.Fatalf("err=%v does not wrap ErrSRCProcessFailed", err)
	}
}

// TestResamplerNormalRatesFitWorstCaseBuffer verifies the preallocated
// worst-case output buffer is sufficient at and above minSupportedInputRate
// in both builds, including the flush tail and reset/reuse.
func TestResamplerNormalRatesFitWorstCaseBuffer(t *testing.T) {
	const maxIn = 1024
	for _, inRate := range []int{8000, 22050, 48000} {
		t.Run(fmt.Sprintf("%d", inRate), func(t *testing.T) {
			r, err := newResampler(inRate, 48000, maxIn)
			if err != nil {
				t.Fatalf("newResampler(%d): %v", inRate, err)
			}
			defer r.close()
			out := make([]float32, maxOutSamples(maxIn, minSupportedInputRate, 48000))
			in := make([]int16, maxIn)
			got, err := r.process(in, out, false)
			if err != nil {
				t.Fatalf("process: %v", err)
			}
			if got == 0 {
				t.Fatal("process produced no output")
			}
			tail, err := r.process(nil, out, true)
			if err != nil {
				t.Fatalf("flush: %v", err)
			}
			if got+tail == 0 {
				t.Fatal("no output produced")
			}
			r.reset()
			if _, err := r.process(in, out, false); err != nil {
				t.Fatalf("process after reset: %v", err)
			}
		})
	}
}
