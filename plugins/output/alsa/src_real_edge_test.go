//go:build alsa_real

package alsa

import (
	"errors"
	"fmt"
	"testing"
)

// TestSRCRealIdentityRates pins the zero-cost identity fast path for all edge
// rates: equal input/output rates return the caller's slice verbatim, an empty
// non-final chunk is a no-op, and close is idempotent.
func TestSRCRealIdentityRates(t *testing.T) {
	for _, rate := range []int{8000, 16000, 22050, 48000} {
		t.Run(fmt.Sprintf("%d", rate), func(t *testing.T) {
			r, err := newResampler(rate, rate, 1, 256)
			if err != nil {
				t.Fatalf("newResampler(%d->%d): %v", rate, rate, err)
			}
			src := makeSRCTestS16(128, rate)
			out, err := r.process(src, false)
			if err != nil {
				t.Fatalf("process: %v", err)
			}
			if len(out) != len(src) {
				t.Fatalf("identity len=%d want %d", len(out), len(src))
			}
			if &out[0] != &src[0] {
				t.Fatal("identity path copied the input instead of returning it verbatim")
			}
			if got, err := r.process(nil, false); err != nil || len(got) != 0 {
				t.Fatalf("empty non-final process=(len=%d, err=%v), want len=0/nil", len(got), err)
			}
			if got, err := r.process(nil, true); err != nil || len(got) != 0 {
				t.Fatalf("identity flush=(len=%d, err=%v), want len=0/nil", len(got), err)
			}
			r.setInputRate(0) // ignored/identity
			r.reset()
			r.close()
			r.close() // idempotent
		})
	}
}

// TestSRCRealEdgeRatesAndEOFLatch covers the supported edge input rates at
// 48 kHz and 22.05 kHz device rates, the ratio frame count (body+flush), the
// post-flush EOF latch and the reset re-arm.
func TestSRCRealEdgeRatesAndEOFLatch(t *testing.T) {
	cases := []struct {
		dst    int
		inputs []int
	}{
		{48000, []int{8000, 16000, 22050}},
		{22050, []int{8000, 16000}},
	}
	for _, tc := range cases {
		for _, inRate := range tc.inputs {
			t.Run(fmt.Sprintf("%d_to_%d", inRate, tc.dst), func(t *testing.T) {
				const maxIn = 1024
				r, err := newResampler(inRate, tc.dst, 1, maxIn)
				if err != nil {
					t.Fatalf("newResampler(%d->%d): %v", inRate, tc.dst, err)
				}
				defer r.close()

				src := makeSRCTestS16(maxIn, inRate)
				body, err := r.process(src, false)
				if err != nil {
					t.Fatalf("process: %v", err)
				}
				if n := len(body) / 2; n == 0 {
					t.Fatal("body produced no frames")
				}
				tail, err := r.process(nil, true)
				if err != nil {
					t.Fatalf("flush: %v", err)
				}
				want := maxIn * tc.dst / inRate
				if total := len(body)/2 + len(tail)/2; total < want-8 || total > want+8 {
					t.Fatalf("body+flush=%d frames, want ~%d (%d->%d)", total, want, inRate, tc.dst)
				}
				// libsamplerate stays in end-of-stream state after a flush:
				// new input makes no progress (consumed=0, generated=0) until
				// reset() clears the latch, and the front-stage must fail loud
				// instead of silently dropping the chunk.
				if latched, err := r.process(src, false); !errors.Is(err, ErrSRCProcessFailed) {
					t.Fatalf("process after flush=(len=%d, err=%v), want ErrSRCProcessFailed (EOF latch)", len(latched), err)
				}
				r.reset()
				again, err := r.process(src, false)
				if err != nil || len(again) == 0 {
					t.Fatalf("process after reset=(len=%d, err=%v), want non-empty/nil", len(again), err)
				}
			})
		}
	}
}

// TestSRCRealSetInputRateEdgeRates streams one chunk per edge rate through a
// single resampler via setInputRate (the Variant C per-utterance retune) and
// checks each ratio's body+flush frame count, including the identity rate.
func TestSRCRealSetInputRateEdgeRates(t *testing.T) {
	const dstRate = 48000
	const chunk = 1024
	r, err := newResampler(22050, dstRate, 1, chunk)
	if err != nil {
		t.Fatalf("newResampler: %v", err)
	}
	defer r.close()

	for _, inRate := range []int{8000, 16000, 22050, 48000, 8000} {
		t.Run(fmt.Sprintf("%d", inRate), func(t *testing.T) {
			r.setInputRate(inRate)
			src := makeSRCTestS16(chunk, inRate)
			body, err := r.process(src, false)
			if err != nil {
				t.Fatalf("process: %v", err)
			}
			tail, err := r.process(nil, true)
			if err != nil {
				t.Fatalf("flush: %v", err)
			}
			want := chunk * dstRate / inRate
			if total := len(body)/2 + len(tail)/2; total < want-8 || total > want+8 {
				t.Fatalf("body+flush=%d frames, want ~%d (%d->%d)", total, want, inRate, dstRate)
			}
			r.reset()
		})
	}
}

// TestSRCRealMultiChunkContinuity proves a 1 s stream fed in 1024-frame chunks
// produces the exact ratio frame count after the EOF flush, and that a stereo
// stream preserves channel interleaving.
func TestSRCRealMultiChunkContinuity(t *testing.T) {
	const inRate, dstRate = 22050, 48000
	const chunk = 1024
	r, err := newResampler(inRate, dstRate, 1, chunk)
	if err != nil {
		t.Fatalf("newResampler: %v", err)
	}
	defer r.close()

	total := 0
	for off := 0; off < inRate; off += chunk {
		n := min(chunk, inRate-off)
		src := makeSRCTestS16(n, inRate)
		out, err := r.process(src, false)
		if err != nil {
			t.Fatalf("process chunk at %d: %v", off, err)
		}
		total += len(out) / 2
	}
	tail, err := r.process(nil, true)
	if err != nil {
		t.Fatalf("flush: %v", err)
	}
	total += len(tail) / 2
	want := inRate * dstRate / inRate
	if total < want-8 || total > want+8 {
		t.Fatalf("1s stream produced %d frames, want ~%d", total, want)
	}

	// Stereo interleaving: L=+8192, R=-8192 must stay L>0, R<0 in every pair.
	const frames = 512
	sr, err := newResampler(16000, 48000, 2, 1024)
	if err != nil {
		t.Fatalf("newResampler stereo: %v", err)
	}
	defer sr.close()
	src := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		l := int16(8192)
		rr := int16(-8192)
		src[4*i] = byte(l)
		src[4*i+1] = byte(l >> 8)
		src[4*i+2] = byte(rr)
		src[4*i+3] = byte(rr >> 8)
	}
	body, err := sr.process(src, false)
	if err != nil {
		t.Fatalf("stereo process: %v", err)
	}
	stail, err := sr.process(nil, true)
	if err != nil {
		t.Fatalf("stereo flush: %v", err)
	}
	all := append(append([]byte(nil), body...), stail...)
	if len(all)%4 != 0 {
		t.Fatalf("stereo output byte length %d not a multiple of 4", len(all))
	}
	outFrames := len(all) / 4
	if want := frames * 3; outFrames < want-8 || outFrames > want+8 {
		t.Fatalf("stereo frames=%d want ~%d", outFrames, want)
	}
	for i := 0; i < outFrames; i++ {
		l := int16(uint16(all[4*i]) | uint16(all[4*i+1])<<8)
		rr := int16(uint16(all[4*i+2]) | uint16(all[4*i+3])<<8)
		if i > 4 && i < outFrames-4 && (l <= 0 || rr >= 0) {
			t.Fatalf("frame %d interleave corrupted: L=%d R=%d", i, l, rr)
		}
	}
}

// TestSRCRealErrorPaths covers constructor/process capacity errors without
// touching any audio device.
func TestSRCRealErrorPaths(t *testing.T) {
	if _, err := newResampler(22050, 48000, 1, 0); !errors.Is(err, ErrSRCInitFailed) {
		t.Fatalf("maxInFrames=0 err=%v want ErrSRCInitFailed", err)
	}
	if _, err := newResampler(22050, 48000, 1, -4); !errors.Is(err, ErrSRCInitFailed) {
		t.Fatalf("maxInFrames=-4 err=%v want ErrSRCInitFailed", err)
	}
	// channels <= 0 defaults to mono.
	r, err := newResampler(22050, 48000, 0, 64)
	if err != nil {
		t.Fatalf("newResampler(channels=0): %v", err)
	}
	defer r.close()
	if got, err := r.process(nil, false); err != nil || len(got) != 0 {
		t.Fatalf("empty process=(len=%d, err=%v), want len=0/nil", len(got), err)
	}
	if _, err := r.process(makeSRCTestS16(65, 22050), false); !errors.Is(err, ErrSRCProcessFailed) {
		t.Fatalf("over-cap input err=%v want ErrSRCProcessFailed", err)
	}
	// setInputRate(0) is ignored; the ratio is retained.
	r.setInputRate(0)
	out, err := r.process(makeSRCTestS16(64, 22050), false)
	if err != nil || len(out) == 0 {
		t.Fatalf("after setInputRate(0): len=%d err=%v", len(out), err)
	}
}
