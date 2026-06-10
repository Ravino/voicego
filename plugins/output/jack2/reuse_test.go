//go:build !jack_real

package jack2

import (
	"testing"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// TestSinkReuse3Utterances is the load-bearing regression for the
// multi-utterance cut bug (owner's hardware-confirmed root cause,
// 2026-05-25). The dispatcher caches the JACK sink per (output_module,
// PCMFormat) and REUSES the SAME instance across utterances: each new client
// → new triple worker → the SAME cached sink → sequential Write+Drain
// cycles. ALL prior tests were single-utterance or fresh-sink-per-phrase, so
// none exercised reuse — that testing gap is the lesson.
//
// The bug: utterance 1 plays fully (END≈3.1 s, ground truth 2.6 s); utterances
// 2+ return EARLY (~285 ms) with the audio cut. Root cause (hardware diagnosis):
// the sink-side libsamplerate SRC_STATE is created ONCE per sink and reused
// across utterances. Utterance 1's Drain flushes the resampler with
// endOfInput=true (flushResampler), which puts libsamplerate into
// end-of-stream state. Utterance 2 feeds new input, but the SRC was never
// src_reset(), so it stays in EOF mode and src_process returns 0 output
// frames → no audio reaches the ring → utterance 2+ play only the prefill
// silence (~280 ms) and get cut. The fix: serveWrite's new-stream re-arm
// branch calls resampler.reset() (src_reset) BEFORE the first process() of
// the new utterance. The active/discard/re-arm logic is CORRECT and untouched.
//
// The stub models the SRC EOF latch exactly: goLinearResampler.process sets
// an eof flag on the endOfInput=true flush and returns 0 frames on every
// subsequent process() until reset() clears it (see backend_stub.go). So
// after utterance 1's Drain flushes the stub SRC, utterance 2's chunks all
// resample to 0 frames UNLESS serveWrite's new-stream branch calls
// resampler.reset(). The per-phrase elapsed>floor assertion therefore FAILS
// on the buggy code (utterance 2 pushes only prefill silence → drains in ~one
// period) and PASSES after the reset re-arm. This is the SAME failure the
// hardware showed, now reproduced at stub level — closing the testing gap:
// a flushed resampler returns 0 until reset, and the stub now models it.
//
// We use ONE sink across 3 sequential utterances (mirroring the dispatcher's
// reuse pattern) and assert each Drain waits out its OWN playout: not early
// (catches the SRC-EOF cut), not hung (catches a wedged barrier).
func TestSinkReuse3Utterances(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     512, // big ring: no producer backpressure
		"max_chunk_frames": 8192,
		"drain_fudge_ms":   1,
	}}
	// ONE sink, opened once, reused across every utterance — exactly the
	// dispatcher's cached-sink-per-(module,format) reuse pattern.
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	const (
		utterances = 3
		// ~250 ms of engine audio per utterance, split into chunks the way a
		// streaming engine emits them. 250 ms keeps the whole 3-utterance test
		// under ~1 s of wall time while leaving an unambiguous gap between
		// "full playout (~250 ms)" and the buggy "~one-tick early return".
		utterMS      = 250
		chunkMS      = 25 // 10 chunks per utterance
		engineRate   = 22050
		inFramesUtt  = engineRate * utterMS / 1000
		inFramesChnk = engineRate * chunkMS / 1000
	)

	// Per-utterance output frames the writer pushes (prefill period + SRC body)
	// and the wall-clock the stub's 1x-rate RT-mock takes to consume them.
	outFrames := outFramesFor(inFramesUtt, engineRate, ach.SampleRate, ach.PeriodFrames)
	wantPlayout := playoutFor(outFrames, ach.SampleRate)
	// Early-return floor: most of the playout, minus a couple periods of tick
	// alignment slack. The buggy code drains in ~one tick (~21 ms) — far below
	// this floor — so the assertion fires exactly on the bug. The fixed code
	// blocks for ~wantPlayout, comfortably above it.
	floor := wantPlayout - 3*playoutFor(ach.PeriodFrames, ach.SampleRate)
	if floor <= 0 {
		t.Fatalf("test misconfigured: floor=%s <= 0 (utterance too short)", floor)
	}

	for i := 1; i <= utterances; i++ {
		// Stream the utterance in chunkMS-sized chunks, as the engine would.
		for off := 0; off < inFramesUtt; off += inFramesChnk {
			n := inFramesChnk
			if off+n > inFramesUtt {
				n = inFramesUtt - off
			}
			if err := s.Write(t.Context(), engine.AudioChunk{PCM: makeRampS16(n)}); err != nil {
				t.Fatalf("utterance %d Write: %v", i, err)
			}
		}

		start := time.Now()
		if err := s.Drain(t.Context()); err != nil {
			t.Fatalf("drain failed on utterance %d: %v", i, err)
		}
		elapsed := time.Since(start)

		// Upper bound: the barrier must not hang.
		if elapsed >= 4*time.Second {
			t.Fatalf("drain hung on utterance %d: %s", i, elapsed)
		}
		// Lower bound: the barrier must wait out THIS utterance's playout. On
		// the buggy (no-rearm) code utterance 2+ drains in ~one tick because
		// the RT-mock discarded everything (active==0) — this fires there.
		if elapsed < floor {
			t.Fatalf("drain too early on utterance %d: %s (want >= ~%s playout); EARLY RETURN = the multi-utterance cut bug",
				i, elapsed, floor)
		}
		// And the ring must be genuinely empty (consumed, not discarded mid-tick).
		if rs := stub.readSpace(); rs != 0 {
			t.Fatalf("utterance %d: Drain returned with readSpace=%d; ring not empty", i, rs)
		}
		// The re-arm must leave the stream active for the audio that was just
		// played; Drain then clears it on the way out.
		if getStubActive(stub) {
			t.Fatalf("utterance %d: active flag still set after Drain", i)
		}
	}
}
