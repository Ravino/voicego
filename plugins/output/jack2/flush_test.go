//go:build !jack_real

package jack2

import (
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// TestResamplerEndOfInputFlush is the Fix-2 regression test
// (JACK_RT_BUG.md §"Fix 2"): the writer previously passed
// endOfInput=false on every chunk, so the resampler's internal filter
// tail was never flushed and the last samples of each utterance were
// silently dropped. serveDrain now flushes with endOfInput=true on the
// normal stream-end path.
//
// We drive a known mono ramp through the resampler across a stream and
// assert that the endOfInput flush emits trailing output that the
// no-flush path drops. The default-build linear resampler models a
// one-sample group-delay tail (a deterministic stand-in for
// libsamplerate's ~10-20 sample SRC_SINC_FASTEST group delay); the real
// backend emits the genuine filter tail. Either way the property under
// test is: flushed sample count > no-flush sample count, by the group
// delay, and the flushed tail carries real (non-dropped) audio.
func TestResamplerEndOfInputFlush(t *testing.T) {
	const (
		srcRate = 22050
		dstRate = 48000
		nIn     = 2205 // 100 ms ramp
	)
	out := make([]float32, maxOutSamples(nIn, srcRate, dstRate))
	in := make([]int16, nIn)
	for i := range in {
		in[i] = int16((i % 256) * 64) // audible ramp, never all-zero
	}

	// Path A: process the stream, NO flush. This is the buggy old
	// behaviour — the filter tail stays trapped in the resampler.
	rA := newGoLinearResampler(srcRate, dstRate)
	defer rA.close()
	noFlush, err := rA.process(in, out, false)
	if err != nil {
		t.Fatalf("process(no flush): %v", err)
	}

	// Path B: same stream, THEN an endOfInput flush with empty input —
	// exactly what serveDrain.flushResampler does on the normal path.
	rB := newGoLinearResampler(srcRate, dstRate)
	defer rB.close()
	body, err := rB.process(in, out, false)
	if err != nil {
		t.Fatalf("process(body): %v", err)
	}
	tail := make([]float32, 64)
	flushed, err := rB.process(in[:0], tail, true)
	if err != nil {
		t.Fatalf("process(flush): %v", err)
	}

	if flushed <= 0 {
		t.Fatalf("flush emitted %d samples; expected the group-delay tail (>0)", flushed)
	}
	totalWithFlush := body + flushed
	if totalWithFlush <= noFlush {
		t.Fatalf("flush did not recover dropped tail: withFlush=%d noFlush=%d", totalWithFlush, noFlush)
	}

	// The flushed tail must be the real trailing sample, not silence: our
	// ramp's last input sample is non-zero, so the carried tail is too.
	if tail[0] == 0 {
		t.Fatal("flushed tail sample is 0; expected the carried trailing audio")
	}

	// Sanity: the total output is within the SRC group delay of the ideal
	// resample count (nIn * dstRate/srcRate). The flush closes the gap the
	// no-flush path leaves open.
	ideal := nIn * dstRate / srcRate
	if d := ideal - totalWithFlush; d < -8 || d > 8 {
		t.Fatalf("flushed total=%d not within group delay of ideal=%d", totalWithFlush, ideal)
	}
}

// TestDrainFlushesResamplerTail asserts the flush is wired into the
// NORMAL Drain completion path (not only cancel): after a Write of a
// ramp, a clean Drain pushes the resampler's flushed tail into the ring,
// so writtenFrames grows by the flush during Drain. This proves Fix 2
// runs on stream end via serveDrain, end-to-end through the Sink.
func TestDrainFlushesResamplerTail(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     64,
		"max_chunk_frames": 8192,
		"drain_fudge_ms":   1,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	in := makeRampS16(2205) // 100 ms ramp
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: in}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	// writtenFrames right after Write = prefill + SRC body. The flush has
	// NOT run yet — it happens inside Drain, at stream end (serveDrain's
	// normal-path flush before the wait loop).
	beforeDrain := stub.writtenFrames()

	// Normal Drain: the (unpinned) drainer keeps consuming, so serveDrain's
	// wait loop reaches drained >= written and completes the normal way.
	// Its flushResampler call pushes the resampler tail into the ring
	// first, so writtenFrames grows by the flush.
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	afterDrain := stub.writtenFrames()

	// The flush pushed at least one stereo frame of tail audio into the
	// ring during Drain on the NORMAL completion path.
	if afterDrain <= beforeDrain {
		t.Fatalf("normal Drain did not flush resampler tail: written before=%d after=%d",
			beforeDrain, afterDrain)
	}
}
