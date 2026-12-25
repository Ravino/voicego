//go:build !alsa_real

package alsa

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"math"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// overshootResampler is a deterministic stand-in for libsamplerate's
// SINC_FASTEST front-stage: it multiplies the (already headroom-scaled)
// input by factor and clamps the result to the int16 rail, modelling
// inter-sample overshoot + src_float_to_short_array's clamp. Its EOF flush
// emits a one-frame tail derived from the last input sample through the same
// transform (so the tail is already in the resampler's input domain).
type overshootResampler struct {
	factor     float64
	lastIn     int16
	hasLast    bool
	out        []byte
	maxAbsIn   int
	tailFrames int
}

func overshootTransform(v int16, factor float64) int16 {
	f := float64(v) * factor
	if f > 32767 {
		return 32767
	}
	if f < -32768 {
		return -32768
	}
	return int16(math.Round(f))
}

func (r *overshootResampler) process(src []byte, endOfInput bool) ([]byte, error) {
	r.out = r.out[:0]
	if endOfInput {
		if r.hasLast {
			v := overshootTransform(r.lastIn, r.factor)
			r.out = append(r.out, byte(v), byte(v>>8))
			r.tailFrames++
		}
		return r.out, nil
	}
	for i := 0; i+1 < len(src); i += 2 {
		in := int16(binary.LittleEndian.Uint16(src[i:]))
		abs := int(int16(in))
		if abs < 0 {
			abs = -abs
		}
		// int16(-32768) negated stays 32768 in int (no overflow).
		if int(in) == -32768 {
			abs = 32768
		}
		if abs > r.maxAbsIn {
			r.maxAbsIn = abs
		}
		v := overshootTransform(in, r.factor)
		r.out = append(r.out, byte(v), byte(v>>8))
		r.lastIn = in
		r.hasLast = true
	}
	return r.out, nil
}

func (r *overshootResampler) setInputRate(int) { r.reset() }
func (r *overshootResampler) reset() {
	r.lastIn = 0
	r.hasLast = false
	r.out = r.out[:0]
}
func (r *overshootResampler) close() {}

// scaleOneS16 applies the writer's exact Q15 headroom formula to one sample.
func scaleOneS16(v int16, mul int32) int16 {
	return int16((int32(v) * mul) >> headroomShift)
}

// TestWriterAppliesHeadroomBeforeResampler pins the piper×ALSA crackle fix on
// the writer wiring in the default build: headroom must reach the resampler's
// input so an overshoot-and-clamp converter never flat-tops hot PCM, the EOF
// tail must not be attenuated a second time, and headroom_db=0 must remain a
// pure pass-through (the old path).
func TestWriterAppliesHeadroomBeforeResampler(t *testing.T) {
	const (
		device = "piper-crackle-stub"
		rate   = 48000
	)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pcmFmt := sink.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: engine.FormatS16LE}

	// Hot input with both rails and a distinct last sample (so the EOF tail
	// value is unambiguous).
	inSamples := []int16{32767, -32768, 32767, -32768, 30000, -30000, 12345, -12345}
	in := s16le(inSamples...)
	lastIn := inSamples[len(inSamples)-1]

	run := func(t *testing.T, headroomDB float64) (*overshootResampler, *stubBackend, []byte, []byte) {
		t.Helper()
		var h *stubBackend
		rs := &overshootResampler{factor: 1.25}
		openFn := func() (pcmHandle, error) {
			h = openStubBackend(extraConfig{Device: device, PeriodUS: 10000, BufferUS: 30000}, pcmFmt, logger)
			setStubCapture(h, true)
			return h, nil
		}
		mul, bypass := headroomScale(headroomDB)
		w := newWriter(openFn, func(sink.AchievedParams) (alsaResampler, error) { return rs, nil },
			rate, logger, mul, bypass)
		if _, err := w.start(); err != nil {
			t.Fatalf("start: %v", err)
		}
		t.Cleanup(func() { _ = w.stop() })

		submit := func(kind cmdKind, pcm []byte) error {
			cmd := &writeCmd{kind: kind, pcm: pcm, done: make(chan error, 1)}
			return w.submit(context.Background(), cmd)
		}
		if err := submit(cmdKindWrite, in); err != nil {
			t.Fatalf("Write: %v", err)
		}
		beforeDrain := stubCaptured(h)
		if err := submit(cmdKindDrain, nil); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		afterDrain := stubCaptured(h)
		return rs, h, beforeDrain, afterDrain
	}

	t.Run("headroom-before-resample", func(t *testing.T) {
		rs, _, body, after := run(t, defaultHeadroomDB)
		mul, _ := headroomScale(defaultHeadroomDB)

		// The resampler must have seen the scaled input, not raw rail samples.
		if rs.maxAbsIn == 32768 || rs.maxAbsIn == 32767 {
			t.Fatalf("resampler saw unattenuated input (maxAbsIn=%d): headroom was applied after SRC", rs.maxAbsIn)
		}
		if rs.maxAbsIn != int(-scaleOneS16(-32768, mul)) {
			t.Fatalf("resampler input peak=%d want %d (~3 dB scaled)", rs.maxAbsIn, int(-scaleOneS16(-32768, mul)))
		}

		// Output is transform(scale(input)) with headroom to spare: no rail
		// clamp, and peaks beyond the old post-SRC scaled ceiling.
		got := readS16LE(body)
		if len(got) != len(inSamples) {
			t.Fatalf("body frames=%d want %d", len(got), len(inSamples))
		}
		maxAbs := 0
		for i, v := range got {
			want := overshootTransform(scaleOneS16(inSamples[i], mul), 1.25)
			if v != want {
				t.Errorf("body[%d]=%d want %d (transform of headroom-scaled input)", i, v, want)
			}
			a := int(v)
			if a < 0 {
				a = -a
			}
			if a > maxAbs {
				maxAbs = a
			}
			if v == 32767 || v == -32768 {
				t.Errorf("body[%d]=%d at int16 rail: overshoot was clamped inside the resampler", i, v)
			}
		}
		// Expected peak: scale(-32768) x1.25 ≈ -28998, safely off the rail
		// and strictly beyond the old scaled ceiling (~23198).
		if maxAbs <= 23198 {
			t.Errorf("output peak=%d does not exceed old scaled ceiling 23198: headroom still after SRC?", maxAbs)
		}

		// Drain must have emitted exactly one EOF tail frame immediately after
		// the body, at the pre-scaled input domain (NOT attenuated twice).
		wantTail := overshootTransform(scaleOneS16(lastIn, mul), 1.25)
		if len(after) < len(body)+2 {
			t.Fatalf("after Drain captured %d bytes, want body(%d)+tail(2)", len(after), len(body))
		}
		tail := int16(binary.LittleEndian.Uint16(after[len(body):]))
		if tail != wantTail {
			t.Errorf("EOF tail=%d want %d (double-attenuated tail?)", tail, wantTail)
		}
		if rs.tailFrames != 1 {
			t.Errorf("resampler tailFrames=%d want 1", rs.tailFrames)
		}
	})

	t.Run("headroom-bypass-keeps-old-path", func(t *testing.T) {
		rs, _, body, _ := run(t, 0)
		if rs.maxAbsIn != 32768 {
			t.Fatalf("headroom_db=0 resampler input peak=%d want 32768 (no scaling)", rs.maxAbsIn)
		}
		got := readS16LE(body)
		// Raw input transformed and clamped at the rail, byte-for-byte the
		// pre-fix behaviour.
		for i, v := range got {
			want := overshootTransform(inSamples[i], 1.25)
			if v != want {
				t.Fatalf("bypass output[%d]=%d want %d", i, v, want)
			}
		}
	})
}

// TestWriterIdentityNoResampleBitExact pins the no-resample contract: with
// an identity resampler and headroom_db=0 the bytes reaching the backend are
// exactly the caller's PCM; with default headroom they are exactly
// scaleS16LE(input) — unchanged from the pre-fix order.
func TestWriterIdentityNoResampleBitExact(t *testing.T) {
	const device = "identity-bitexact"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pcmFmt := defaultPCM()
	inSamples := []int16{32767, -32768, 1234, -5678, 0, 1, -1, 32766}
	in := s16le(inSamples...)

	for _, headroomDB := range []float64{0, defaultHeadroomDB} {
		name := "headroom"
		if headroomDB == 0 {
			name = "bypass"
		}
		t.Run(name, func(t *testing.T) {
			var h *stubBackend
			openFn := func() (pcmHandle, error) {
				h = openStubBackend(extraConfig{Device: device, PeriodUS: 10000, BufferUS: 30000}, pcmFmt, logger)
				setStubCapture(h, true)
				return h, nil
			}
			mul, bypass := headroomScale(headroomDB)
			w := newWriter(openFn, func(ach sink.AchievedParams) (alsaResampler, error) {
				return newResampler(pcmFmt.SampleRate, ach.SampleRate, ach.Channels, 1024)
			}, pcmFmt.SampleRate, logger, mul, bypass)
			if _, err := w.start(); err != nil {
				t.Fatalf("start: %v", err)
			}
			t.Cleanup(func() { _ = w.stop() })

			cmd := &writeCmd{kind: cmdKindWrite, pcm: in, done: make(chan error, 1)}
			if err := w.submit(context.Background(), cmd); err != nil {
				t.Fatalf("Write: %v", err)
			}
			got := stubCaptured(h)
			want := append([]byte(nil), in...)
			if !bypass {
				want = make([]byte, len(in))
				scaleS16LE(want, in, mul)
			}
			if string(got) != string(want) {
				t.Fatalf("captured=%v want=%v", got, want)
			}
		})
	}
}
