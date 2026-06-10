//go:build !jack_real

package jack2

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// These tests cover the ringbuffer-empty barrier Drain (JACK_RT_BUG.md
// redesign 2026-05-25). The barrier polls jack_ringbuffer_read_space()
// (modelled by the stub's `pending` byte count, exposed via readSpace())
// until the RT thread has consumed every byte of the utterance, then waits
// ~2 JACK periods. There is NO cumulative drained_frames counter; the stub
// models read_space going to 0 as simRT consumes, so the barrier is fully
// testable without real jackd.

// outFramesFor returns the stereo output frames a mono input of inFrames at
// engineRate produces at the achieved (stub) rate, plus the one-period
// prefill — i.e. the per-utterance frames the writer pushes to the ring.
func outFramesFor(inFrames, engineRate, achRate, periodFrames int) int {
	return periodFrames + inFrames*achRate/engineRate
}

// playoutFor returns the wall-clock playout time of stereoFrames at achRate.
func playoutFor(stereoFrames, achRate int) time.Duration {
	return time.Duration(stereoFrames) * time.Second / time.Duration(achRate)
}

// TestDrainBarrierReturnsAfterPlayout is owner-test 1: the writer pumps
// bytes, the stub RT-mock consumes at its native 1x period rate, and Drain
// must return only AFTER the ring has been physically emptied (≈ playout),
// NOT early. The barrier polls readSpace==0; the old early-return bug would
// surface as Drain returning long before the audio could have played.
func TestDrainBarrierReturnsAfterPlayout(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     512, // big ring: no producer backpressure
		"max_chunk_frames": 8192,
		"drain_fudge_ms":   1,
	}}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// ~200 ms of engine audio. At the stub's NATIVE period tick (1024 frames
	// / 48 kHz ≈ 21.3 ms) the RT-mock consumes this in ~10 periods ≈ 210 ms,
	// so the playout is unambiguously observable (no fastTick here — we WANT
	// real 1x consumption to prove Drain waits it out).
	const inFrames = 22050 * 200 / 1000
	pcm := makeRampS16(inFrames)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	outFrames := outFramesFor(inFrames, defaultPCM().SampleRate, ach.SampleRate, ach.PeriodFrames)
	wantPlayout := playoutFor(outFrames, ach.SampleRate)

	start := time.Now()
	if err := s.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	elapsed := time.Since(start)

	// Drain must have BLOCKED for at least most of the playout: the barrier
	// can only release once the RT-mock has consumed every queued byte. We
	// allow a small slack below wantPlayout for tick alignment (the last
	// partial period plus scheduling), but a value far below playout would
	// mean an early return — the exact bug.
	floor := wantPlayout - 2*playoutFor(ach.PeriodFrames, ach.SampleRate)
	if elapsed < floor {
		t.Fatalf("Drain returned in %s; expected >= ~%s (playout). Early return = the bug.",
			elapsed, floor)
	}
	// And the ring must be empty on return.
	if rs := stub.readSpace(); rs != 0 {
		t.Fatalf("Drain returned with readSpace=%d; ring not empty", rs)
	}
}

// TestDrainCancelDuringDrain is owner-test 2: a ctx cancel mid-barrier
// propagates within ~10 ms (the poll interval is 5 ms). The cancel path
// returns context.Canceled and does NOT wait for playout / report timeout.
func TestDrainCancelDuringDrain(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     512,
		"max_chunk_frames": 8192,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Freeze the RT so the ring never empties: the barrier parks in its poll
	// loop and only the cancel can release it.
	setStubPinned(stub, true)
	pcm := makeRampS16(8000)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if stub.readSpace() == 0 {
		t.Fatal("expected residual in ring while pinned")
	}

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	derr := s.Drain(ctx)
	elapsed := time.Since(start)

	if !errors.Is(derr, context.Canceled) {
		t.Fatalf("Drain err=%v want context.Canceled", derr)
	}
	if errors.Is(derr, ErrDrainTimeout) {
		t.Fatal("cancel path must not report ErrDrainTimeout")
	}
	// Cancel fires at ~5 ms; the poll interval is 5 ms, so the wait must
	// release within roughly one extra poll. Allow generous CI slack but
	// assert it is nowhere near the 2 s deadline floor.
	if elapsed > 200*time.Millisecond {
		t.Fatalf("cancel propagation too slow: %s", elapsed)
	}
}

// TestDrainDeadlineOnStalledRT is owner-test 3: the RT-mock stops mid-
// utterance (drainBudget exhausted) so readSpace never reaches 0. Drain
// must return a wrapped ErrDrainTimeout within the bounded deadline (derived
// from the per-utterance playout: utteranceDur*2 + 2 s floor), NOT hang.
func TestDrainDeadlineOnStalledRT(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     512,
		"max_chunk_frames": 8192,
		"drain_fudge_ms":   1,
	}}
	s, _, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	// Short utterance → deadline ≈ 2 s floor + tiny playout slack.
	pcm := makeRampS16(22050 * 50 / 1000)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// RT consumes a few frames then stalls forever: readSpace stays > 0, so
	// the barrier must hit the bounded deadline.
	setStubDrainBudget(stub, 256)
	setStubFastTick(stub, true)

	start := time.Now()
	err = s.Drain(t.Context())
	elapsed := time.Since(start)

	if !errors.Is(err, ErrDrainTimeout) {
		t.Fatalf("Drain err=%v; want wrapped ErrDrainTimeout", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("Drain took %s; bounded deadline did not fire", elapsed)
	}
	if elapsed < time.Second {
		t.Fatalf("Drain returned in %s; expected to wait out the >=2 s floor before timing out", elapsed)
	}
}

// TestDrainMultiUtterance is owner-test 4 and the load-bearing regression
// for the accumulating-counter bug: 5 phrases drained sequentially, each
// Drain must wait out its OWN playout and return cleanly. The old cumulative
// drained_frames counter made utterance 2+ return early (drained already
// >> that utterance's writtenFinal); with the per-utterance ringbuffer-empty
// barrier each Drain blocks for its own audio. We assert NO early return on
// any phrase: every Drain must take at least most of its playout AND leave
// the ring empty.
func TestDrainMultiUtterance(t *testing.T) {
	p := newTestPlugin(t)
	cfg := sink.OutputConfig{Name: "jack2", Extra: map[string]any{
		"ring_periods":     512,
		"max_chunk_frames": 8192,
		"drain_fudge_ms":   1,
	}}
	s, ach, err := p.Open(t.Context(), cfg, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	stub := stubFromSink(t, s)

	const (
		phrases  = 5
		inFrames = 22050 * 120 / 1000 // ~120 ms engine audio per phrase
	)
	outFrames := outFramesFor(inFrames, defaultPCM().SampleRate, ach.SampleRate, ach.PeriodFrames)
	wantPlayout := playoutFor(outFrames, ach.SampleRate)
	// Per-phrase early-return floor: playout minus ~2 periods of tick slack.
	floor := wantPlayout - 2*playoutFor(ach.PeriodFrames, ach.SampleRate)

	for ph := 0; ph < phrases; ph++ {
		pcm := makeRampS16(inFrames)
		if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
			t.Fatalf("phrase %d Write: %v", ph, err)
		}
		// The native 1x period tick means the RT-mock consumes this phrase in
		// ~ wantPlayout; the barrier must block for it.
		var returned atomic.Bool
		errCh := make(chan error, 1)
		start := time.Now()
		go func() {
			errCh <- s.Drain(t.Context())
			returned.Store(true)
		}()

		// While the ring still holds bytes, Drain MUST NOT have returned.
		sawInFlight := false
		for i := 0; i < 200; i++ {
			if stub.readSpace() > 0 {
				sawInFlight = true
				if returned.Load() {
					t.Fatalf("phrase %d: Drain returned EARLY with readSpace=%d (the accumulating-counter bug)",
						ph, stub.readSpace())
				}
			}
			if returned.Load() {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if err := <-errCh; err != nil {
			t.Fatalf("phrase %d Drain: %v", ph, err)
		}
		elapsed := time.Since(start)
		if !sawInFlight {
			t.Fatalf("phrase %d: never observed bytes in flight; test inconclusive", ph)
		}
		if elapsed < floor {
			t.Fatalf("phrase %d: Drain returned in %s; expected >= ~%s (own playout). EARLY RETURN = the bug.",
				ph, elapsed, floor)
		}
		if rs := stub.readSpace(); rs != 0 {
			t.Fatalf("phrase %d: Drain returned with readSpace=%d; ring not empty", ph, rs)
		}
	}
}
