//go:build alsa_real

package alsa

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"

	"voicego/internal/sink"
)

// piperLikeSignal16k returns nFrames of mono S16LE at 16 kHz that models a
// hot piper utterance: a voiced harmonic stack whose peaks are hard-clipped
// to the int16 rail (VITS output is clamped at +/-1.0 before S16LE scaling),
// with occasional full-scale fricative bursts. Deterministic.
func piperLikeSignal16k(nFrames int) []byte {
	out := make([]byte, nFrames*2)
	var lcg uint32 = 0x12345678
	for i := 0; i < nFrames; i++ {
		t := float64(i) / 16000.0
		var s float64
		for h := 1; h <= 8; h++ {
			s += math.Sin(2*math.Pi*140*float64(h)*t+0.3*float64(h)) / float64(h)
		}
		s *= 0.62 // peaks exceed 1.0 -> hard clip at +/-1.0
		// Deterministic full-scale noise burst (12 ms every 100 ms) models
		// sibilant peaks.
		if (i/1600)%5 == 2 && (i%1600) < 192 {
			lcg = 1664525*lcg + 1013904223
			s = (float64(int32(lcg)) / 2147483648.0) * 1.05
		}
		if s > 1 {
			s = 1
		} else if s < -1 {
			s = -1
		}
		v := int16(math.Round(s * 32767))
		out[2*i] = byte(v)
		out[2*i+1] = byte(v >> 8)
	}
	return out
}

func clippedSine16k(nFrames int) []byte {
	out := make([]byte, nFrames*2)
	for i := 0; i < nFrames; i++ {
		s := 2.5 * math.Sin(2*math.Pi*220*float64(i)/16000.0)
		if s > 1 {
			s = 1
		} else if s < -1 {
			s = -1
		}
		v := int16(math.Round(s * 32767))
		out[2*i] = byte(v)
		out[2*i+1] = byte(v >> 8)
	}
	return out
}

func fullScaleSine16k(nFrames int) []byte {
	out := make([]byte, nFrames*2)
	for i := 0; i < nFrames; i++ {
		v := int16(math.Round(32767 * math.Sin(2*math.Pi*440*float64(i)/16000.0)))
		out[2*i] = byte(v)
		out[2*i+1] = byte(v >> 8)
	}
	return out
}

func readS16(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return out
}

func countRail(b []byte) (pos, neg, runs int) {
	s := readS16(b)
	prev := int16(0)
	run := 0
	for _, v := range s {
		if v == 32767 {
			pos++
		} else if v == -32768 {
			neg++
		}
		isRail := v == 32767 || v == -32768
		if isRail && v == prev {
			run++
		} else {
			if run >= 2 {
				runs++
			}
			if isRail {
				run = 1
			} else {
				run = 0
			}
		}
		prev = v
	}
	if run >= 2 {
		runs++
	}
	return pos, neg, runs
}

// resampleChunkedReal runs in through the real libsamplerate front-stage in
// chunkFrames-sized chunks (libsamplerate state is continuous across chunks),
// optionally flushing the filter tail at the end.
func resampleChunkedReal(in []byte, inRate, outRate, chunkFrames, maxInFrames int, endFlush bool) ([]byte, error) {
	if maxInFrames <= 0 {
		maxInFrames = chunkFrames
	}
	if frames := len(in) / 2; frames > 0 && frames < maxInFrames {
		maxInFrames = frames
	}
	r, err := newResampler(inRate, outRate, 1, maxInFrames)
	if err != nil {
		return nil, err
	}
	defer r.close()
	var out []byte
	for off := 0; off < len(in); off += chunkFrames * 2 {
		end := off + chunkFrames*2
		if end > len(in) {
			end = len(in)
		}
		o, err := r.process(in[off:end], false)
		if err != nil {
			return nil, err
		}
		out = append(out, o...)
	}
	if endFlush {
		o, err := r.process(nil, true)
		if err != nil {
			return nil, err
		}
		out = append(out, o...)
	}
	return out, nil
}

func resampleScaledChunkedReal(in []byte, mul int32, inRate, outRate, chunkFrames, maxInFrames int, endFlush bool) ([]byte, error) {
	scaled := make([]byte, len(in))
	scaleS16LE(scaled, in, mul)
	return resampleChunkedReal(scaled, inRate, outRate, chunkFrames, maxInFrames, endFlush)
}

// TestSRCRealHeadroomBeforeResampleAvoidsClamp is the offline reproduction of
// the piper×ALSA crackle mechanism against the real libsamplerate
// SINC_FASTEST front-stage (16000→48000). The old order (SRC then headroom)
// lets SINC inter-sample overshoot hit src_float_to_short_array's int16 clamp
// and then attenuates the flat tops; the fixed order (headroom then SRC)
// leaves 3 dB headroom for the overshoot and produces no SRC rail clamping.
func TestSRCRealHeadroomBeforeResampleAvoidsClamp(t *testing.T) {
	const (
		inRate  = 16000
		outRate = 48000
		chunk   = 1024
		maxIn   = 1024
	)
	mul, bypass := headroomScale(defaultHeadroomDB)
	if bypass {
		t.Fatal("default headroom must not bypass")
	}
	posCap := int16((32767 * mul) >> headroomShift)
	negCap := int16((-32768 * mul) >> headroomShift)

	cases := []struct {
		name       string
		in         []byte
		minMaxDiff int
		minRecover int
		expectCRC  bool // expect SRC clamping in the old order
	}{
		{"piper-like", piperLikeSignal16k(16000), 1000, 100, true},
		{"clipped-sine", clippedSine16k(16000), 100, 100, true},
		{"fullscale-sine", fullScaleSine16k(16000), 0, 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldRaw, err := resampleChunkedReal(tc.in, inRate, outRate, chunk, maxIn, false)
			if err != nil {
				t.Fatalf("old-order SRC: %v", err)
			}
			oldFinal := make([]byte, len(oldRaw))
			scaleS16LE(oldFinal, oldRaw, mul)

			newFinal, err := resampleScaledChunkedReal(tc.in, mul, inRate, outRate, chunk, maxIn, false)
			if err != nil {
				t.Fatalf("new-order SRC: %v", err)
			}

			rawPos, rawNeg, rawRuns := countRail(oldRaw)
			newPos, newNeg, newRuns := countRail(newFinal)
			oldS := readS16(oldFinal)
			newS := readS16(newFinal)
			if len(oldS) != len(newS) {
				t.Fatalf("frame mismatch old=%d new=%d", len(oldS), len(newS))
			}

			var sumSqDiff, sumSqSig float64
			var maxDiff, diffGT1, oldAtCap, recovered int
			oldPeak, newPeak := 0, 0
			capAbs := int(negCap)
			if capAbs < 0 {
				capAbs = -capAbs
			}
			for i := range oldS {
				d := int(oldS[i]) - int(newS[i])
				ad := d
				if ad < 0 {
					ad = -ad
				}
				if ad > maxDiff {
					maxDiff = ad
				}
				if ad > 1 {
					diffGT1++
				}
				sumSqDiff += float64(d) * float64(d)
				sumSqSig += float64(oldS[i]) * float64(oldS[i])
				aOld, aNew := int(oldS[i]), int(newS[i])
				if aOld < 0 {
					aOld = -aOld
				}
				if aNew < 0 {
					aNew = -aNew
				}
				if aOld > oldPeak {
					oldPeak = aOld
				}
				if aNew > newPeak {
					newPeak = aNew
				}
				atCap := oldS[i] == posCap || oldS[i] == negCap
				if atCap {
					oldAtCap++
					if aNew > capAbs {
						recovered++
					}
				}
			}
			snr := 10 * math.Log10((sumSqSig+1)/(sumSqDiff+1))
			t.Logf("%s: oldRaw SRC rail+=%d rail-=%d railRuns=%d; oldFinal peak=%d atCap=%d; newFinal peak=%d rail+=%d rail-=%d railRuns=%d; diff>1LSB=%d maxDiff=%d recovered=%d snr=%.1fdB",
				tc.name, rawPos, rawNeg, rawRuns, oldPeak, oldAtCap, newPeak, newPos, newNeg, newRuns, diffGT1, maxDiff, recovered, snr)

			if tc.expectCRC {
				if rawPos+rawNeg == 0 || rawRuns == 0 {
					t.Fatalf("old-order SRC produced no rail clamping (pos=%d neg=%d runs=%d); signal no longer reproduces the hot-input path", rawPos, rawNeg, rawRuns)
				}
				if oldAtCap == 0 {
					t.Fatal("old-order final output never reached the scaled rail ceiling")
				}
			}
			if newPos+newNeg != 0 || newRuns != 0 {
				t.Errorf("new-order output still clamps at the int16 rail: pos=%d neg=%d runs=%d", newPos, newNeg, newRuns)
			}
			if diffGT1 < 1 && tc.expectCRC {
				t.Error("pre-SRC and post-SRC headroom orders produced identical output; expected a measurable difference")
			}
			if maxDiff < tc.minMaxDiff {
				t.Errorf("maxDiff=%d want >= %d", maxDiff, tc.minMaxDiff)
			}
			if recovered < tc.minRecover {
				t.Errorf("samples recovered from old ceiling=%d want >= %d", recovered, tc.minRecover)
			}
		})
	}
}

// realCaptureHandle wraps the real libasound null backend and records the
// PCM accepted by writeFrames (mono S16LE) so the full writer pipeline can be
// inspected without any audio hardware.
type realCaptureHandle struct {
	pcmHandle
	mu      sync.Mutex
	written []byte
}

func (h *realCaptureHandle) writeFrames(data []byte, nFrames int) (int, error) {
	n, err := h.pcmHandle.writeFrames(data, nFrames)
	if n > 0 {
		h.mu.Lock()
		h.written = append(h.written, data[:n*2]...)
		h.mu.Unlock()
	}
	return n, err
}

func (h *realCaptureHandle) snapshot() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]byte(nil), h.written...)
}

// TestRealWriterHeadroomBeforeResamplerPipeline drives the full writer
// pipeline on the ALSA null PCM with the real libsamplerate front-stage,
// 16 kHz piper-like input and default headroom. The device-rate PCM captured
// at writeFrames must equal the headroom-then-resample reference byte-for-byte
// (including the EOF flush tail, which must not be attenuated twice), and must
// not exhibit the pre-fix order's SRC rail clamping.
func TestRealWriterHeadroomBeforeResamplerPipeline(t *testing.T) {
	const (
		devRate  = 48000
		inRate   = 16000
		chunk    = 1024
		maxInCap = 4096
	)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pcmFmt := nullFormat(devRate, 1)
	mul, bypass := headroomScale(defaultHeadroomDB)
	if bypass {
		t.Fatal("default headroom must not bypass")
	}

	in := piperLikeSignal16k(16000)
	var capH *realCaptureHandle
	openFn := func() (pcmHandle, error) {
		h, err := defaultOpenBackend(context.Background(), extraConfig{
			Device:   "null",
			PeriodUS: 10000,
			BufferUS: 30000,
		}, pcmFmt, logger)
		if err != nil {
			return nil, err
		}
		capH = &realCaptureHandle{pcmHandle: h}
		return capH, nil
	}
	factory := func(ach sink.AchievedParams) (alsaResampler, error) {
		return newResampler(devRate, ach.SampleRate, ach.Channels, maxInCap)
	}
	w := newWriter(openFn, factory, devRate, logger, mul, bypass)
	if _, err := w.start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = w.stop() })

	submit := func(kind cmdKind, pcm []byte, rate int) error {
		cmd := &writeCmd{kind: kind, pcm: pcm, rate: rate, done: make(chan error, 1)}
		return w.submit(context.Background(), cmd)
	}
	if err := submit(cmdKindSetRate, nil, inRate); err != nil {
		t.Fatalf("SetRate: %v", err)
	}
	for off := 0; off < len(in); off += chunk * 2 {
		end := off + chunk*2
		if end > len(in) {
			end = len(in)
		}
		if err := submit(cmdKindWrite, in[off:end], 0); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	// Reference: the fixed order (headroom before SRC), same chunking and
	// resampler capacity as the writer.
	wantBody, err := resampleScaledChunkedReal(in, mul, inRate, devRate, chunk, maxInCap, false)
	if err != nil {
		t.Fatalf("reference body SRC: %v", err)
	}
	body := capH.snapshot()
	if !bytes.Equal(body, wantBody) {
		t.Fatalf("writer device-rate PCM differs from headroom-then-resample reference: got %d bytes want %d (first diff at %d)",
			len(body), len(wantBody), firstDiff(body, wantBody))
	}
	// Pre-fix order for comparison: resample raw input, then scale.
	oldBody, err := resampleChunkedReal(in, inRate, devRate, chunk, maxInCap, false)
	if err != nil {
		t.Fatalf("reference old-order SRC: %v", err)
	}
	oldFinal := make([]byte, len(oldBody))
	scaleS16LE(oldFinal, oldBody, mul)
	rawPos, rawNeg, _ := countRail(oldBody)
	if rawPos+rawNeg == 0 {
		t.Fatal("pre-fix reference never clamped at the SRC rail; input no longer hot enough")
	}
	if bytes.Equal(body, oldFinal) {
		t.Fatal("writer output equals the pre-fix resample-then-headroom order")
	}
	newS := readS16(body)
	oldS := readS16(oldFinal)
	nMin := len(newS)
	if len(oldS) < nMin {
		nMin = len(oldS)
	}
	var maxDiff, diffGT1 int
	for i := 0; i < nMin; i++ {
		d := int(newS[i]) - int(oldS[i])
		if d < 0 {
			d = -d
		}
		if d > maxDiff {
			maxDiff = d
		}
		if d > 1 {
			diffGT1++
		}
	}
	t.Logf("pipeline oldRaw railClamp=%d oldFinal peak=%d newPeak=%d diff>1LSB=%d maxDiff=%d",
		rawPos+rawNeg, oldFinalPeak(oldFinal), oldFinalPeak(body), diffGT1, maxDiff)

	// Drain flushes the resampler's filter tail, then writes the silence pad.
	// The flushed tail must match the already-scaled reference flush exactly
	// (no second headroom attenuation).
	if err := submit(cmdKindDrain, nil, 0); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	wantFull, err := resampleScaledChunkedReal(in, mul, inRate, devRate, chunk, maxInCap, true)
	if err != nil {
		t.Fatalf("reference full SRC: %v", err)
	}
	after := capH.snapshot()
	if len(after) < len(wantFull) {
		t.Fatalf("after Drain captured %d bytes, want at least %d (body+flush tail+pad)", len(after), len(wantFull))
	}
	if !bytes.Equal(after[:len(wantFull)], wantFull) {
		t.Fatalf("drained audio differs from reference (body+flushed tail): first diff at %d",
			firstDiff(after[:len(wantFull)], wantFull))
	}
	if len(wantFull) <= len(wantBody) {
		t.Fatalf("reference flush emitted no tail (full=%d body=%d)", len(wantFull), len(wantBody))
	}
	tailPeak := oldFinalPeak(wantFull[len(wantBody):])
	if tailPeak == 0 {
		t.Fatal("flushed tail is all zero; cannot detect double headroom attenuation on the tail")
	}
	t.Logf("pipeline bodyFrames=%d flushTailFrames=%d tailPeak=%d",
		len(wantBody)/2, (len(wantFull)-len(wantBody))/2, tailPeak)
}

func firstDiff(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func oldFinalPeak(b []byte) int {
	s := readS16(b)
	peak := 0
	for _, v := range s {
		a := int(v)
		if a < 0 {
			a = -a
		}
		if a > peak {
			peak = a
		}
	}
	return peak
}
