//go:build !alsa_real

package alsa

import (
	"encoding/binary"
	"math"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// s16le packs int16 samples into a little-endian byte buffer.
func s16le(samples ...int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

// readS16LE unpacks a little-endian S16 buffer back into int16 samples.
func readS16LE(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
	}
	return out
}

// TestHeadroomScaleAntiClipGuarantee feeds full-scale S16 input (samples at
// and near the int16 rail ±32767/±32768) through the default-headroom scaling
// and asserts the anti-clip guarantee (ALSA_ARTIFACTS.md Artifact 1):
//   - the output peak is at most ~0.71×32767, and
//   - NO output sample sits at the exact int16 rail.
func TestHeadroomScaleAntiClipGuarantee(t *testing.T) {
	mul, bypass := headroomScale(defaultHeadroomDB)
	if bypass {
		t.Fatalf("3 dB headroom must not bypass; got bypass=true mul=%d", mul)
	}
	// The documented default Q15 constant must match the runtime computation
	// of the 3 dB point (round(10^(-3/20) * 2^15) = 23198).
	if mul != headroomQ15Default {
		t.Errorf("headroomScale(3.0) mul=%d want documented default %d", mul, headroomQ15Default)
	}

	// Rail-level and near-rail inputs (the espeak-at-amplitude-200 case).
	in := s16le(
		32767, -32768, 32767, -32768,
		32766, -32767, 30000, -30000,
		32760, -32760, 16384, -16384,
		0, 1, -1, 12345,
	)
	dst := make([]byte, len(in))
	scaleS16LE(dst, in, mul)
	out := readS16LE(dst)

	// −3 dB scalar ×32767 ≈ 23191. Allow a small margin for the precise
	// 3.000 dB point and fixed-point rounding.
	const railPos = 32767
	const railNeg = -32768
	maxAllowed := int16(math.Round(math.Pow(10, -defaultHeadroomDB/20)*32767)) + 2

	var peak int16
	for i, o := range out {
		if o == railPos || o == railNeg {
			t.Errorf("output[%d]=%d sits at the int16 rail (anti-clip guarantee violated)", i, o)
		}
		mag := o
		if mag < 0 {
			mag = -mag // |int16| up to 32768 would overflow, but scaled output never reaches it
		}
		if mag > peak {
			peak = mag
		}
	}
	if peak > maxAllowed {
		t.Errorf("output peak=%d exceeds ~0.71×32767 bound %d", peak, maxAllowed)
	}
	if peak == 0 {
		t.Fatal("output peak=0: scaling zeroed a full-scale signal")
	}
}

// TestHeadroomScaleDoesNotMutateInput proves the scale writes into a separate
// destination and leaves the (borrowed) source buffer untouched.
func TestHeadroomScaleDoesNotMutateInput(t *testing.T) {
	mul, _ := headroomScale(defaultHeadroomDB)
	in := s16le(32767, -32768, 12345, -6789)
	orig := append([]byte(nil), in...)
	dst := make([]byte, len(in))
	scaleS16LE(dst, in, mul)
	for i := range in {
		if in[i] != orig[i] {
			t.Fatalf("input mutated at byte %d: %d != %d", i, in[i], orig[i])
		}
	}
}

// TestHeadroomBypassIsIdentity asserts headroom_db == 0 bypasses scaling and
// (via the writer) returns the caller's PCM verbatim — output == input.
func TestHeadroomBypassIsIdentity(t *testing.T) {
	mul, bypass := headroomScale(0)
	if !bypass {
		t.Fatalf("headroom_db=0 must bypass; got bypass=false mul=%d", mul)
	}

	// Through the writer's applyHeadroom seam: bypass returns the input slice
	// itself (no copy, no scaling).
	w := &writer{headroomBypass: true}
	in := s16le(32767, -32768, 100, -100)
	got := w.applyHeadroom(in)
	if &got[0] != &in[0] {
		t.Error("bypass must return the input slice itself (no scratch copy)")
	}
	gotS := readS16LE(got)
	wantS := readS16LE(in)
	for i := range wantS {
		if gotS[i] != wantS[i] {
			t.Errorf("bypass output[%d]=%d != input %d", i, gotS[i], wantS[i])
		}
	}
}

// TestHeadroomScaleNegativeDBBypasses is defensive: a negative dB (parseExtra
// rejects it, but headroomScale must not boost) bypasses rather than amplify.
func TestHeadroomScaleNegativeDBBypasses(t *testing.T) {
	mul, bypass := headroomScale(-6)
	if !bypass || mul != 1<<headroomShift {
		t.Fatalf("negative dB must bypass (no boost); got mul=%d bypass=%v", mul, bypass)
	}
}

// TestWriterAppliesHeadroomToScratch wires the full path: open a sink with
// default headroom, push a full-scale chunk, and confirm the writer scaled it
// into its OWN scratch (not the caller's buffer) and the scratch sample sits
// off the rail.
func TestWriterAppliesHeadroomToScratch(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("headroom-wire")}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	as := s.(*alsaSink)
	if as.w.headroomBypass {
		t.Fatal("default config must enable headroom scaling")
	}

	in := s16le(32767, -32768, 32767, -32768)
	orig := append([]byte(nil), in...)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: in}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Caller's buffer is untouched (it is borrowed and reused by the engine).
	for i := range in {
		if in[i] != orig[i] {
			t.Fatalf("Write mutated the caller's borrowed PCM at byte %d", i)
		}
	}
	// The writer scaled into its scratch; the scaled samples are off the rail.
	scaled := readS16LE(as.w.scaleScratch[:len(in)])
	for i, o := range scaled {
		if o == 32767 || o == -32768 {
			t.Errorf("scaled scratch[%d]=%d still at the rail", i, o)
		}
	}
}

// TestHeadroomConfigParse verifies headroom_db parsing: default when absent,
// override accepted (float and int), and negative rejected.
func TestHeadroomConfigParse(t *testing.T) {
	t.Run("default-when-absent", func(t *testing.T) {
		cfg := sink.OutputConfig{Name: "alsa", Extra: defaultExtra("d")}
		got, err := parseExtra(cfg)
		if err != nil {
			t.Fatalf("parseExtra: %v", err)
		}
		if got.HeadroomDB != defaultHeadroomDB {
			t.Errorf("HeadroomDB=%g want default %g", got.HeadroomDB, defaultHeadroomDB)
		}
	})
	t.Run("float-override", func(t *testing.T) {
		extra := defaultExtra("d")
		extra["headroom_db"] = 6.0
		got, err := parseExtra(sink.OutputConfig{Name: "alsa", Extra: extra})
		if err != nil {
			t.Fatalf("parseExtra: %v", err)
		}
		if got.HeadroomDB != 6.0 {
			t.Errorf("HeadroomDB=%g want 6.0", got.HeadroomDB)
		}
	})
	t.Run("int-override-accepted", func(t *testing.T) {
		extra := defaultExtra("d")
		extra["headroom_db"] = 0 // int 0 → disable
		got, err := parseExtra(sink.OutputConfig{Name: "alsa", Extra: extra})
		if err != nil {
			t.Fatalf("parseExtra: %v", err)
		}
		if got.HeadroomDB != 0 {
			t.Errorf("HeadroomDB=%g want 0", got.HeadroomDB)
		}
	})
	t.Run("negative-rejected", func(t *testing.T) {
		extra := defaultExtra("d")
		extra["headroom_db"] = -1.0
		if _, err := parseExtra(sink.OutputConfig{Name: "alsa", Extra: extra}); err == nil {
			t.Fatal("negative headroom_db must be rejected")
		}
	})
}
