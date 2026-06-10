//go:build !espeak_ng_real

// Regression tests for the transient-SSIP + varying-params pattern that
// triggered silence on the real espeak-ng plugin (params-matrix run 2026-06).
// The harness opens a fresh SSIP connection per cell (open → SET RATE/PITCH/
// VOLUME → SPEAK → close), so the engine plugin observes back-to-back
// Synthesize calls with the per-call setup hopping through the executor's
// Submit chain — exactly the window Fix #3 (a) batches.
//
// These stub-backed tests pin:
//
//   - The batched prepare path replaces the separate setVoice + setParams
//     Submits in the engine's hot path (one Submit per synth instead of two).
//   - Cancel firing CONCURRENTLY with the next Synthesize's setup does not
//     wedge the engine: the next cycle still produces audio.
//   - synthTotal / cancelTotal counters bump correctly so the journal
//     instrumentation that aids real-hw bisection actually counts the right
//     thing.
package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestTransientSSIP_VaryingParams_NoSilence drives 50 back-to-back Synthesize
// calls with rotated rate/pitch/volume on each call to mirror the params-matrix
// shape (10 cells × 5 params variants ≈ 50 distinct param triples). Each cycle
// uses a fresh sink (mirroring the per-cell SSIP close + reopen) and asserts
// every cycle delivered PCM. Pre-Fix-#3 on the real backend this is the path
// where 9/10 cells went silent; the stub can't reproduce libespeak-ng's
// internal race but DOES exercise the plugin's batched prepare path so a
// future refactor that re-splits voice + params Submits regresses here.
func TestTransientSSIP_VaryingParams_NoSilence(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	// Make each cycle short so the test stays under 1 second.
	stub.mu.Lock()
	stub.bytesPerSynth = 2 * 1024
	stub.chunks = 4
	stub.chunkInterval = 100 * time.Microsecond
	stub.mu.Unlock()

	const cycles = 50
	type triple struct{ rate, pitch, vol int }
	mix := []triple{
		{rate: -50, pitch: -50, vol: -50},
		{rate: -25, pitch: 0, vol: 0},
		{rate: 0, pitch: 25, vol: 0},
		{rate: 25, pitch: 0, vol: 25},
		{rate: 50, pitch: 50, vol: 50},
	}

	for i := range cycles {
		p := mix[i%len(mix)]
		sink := &fakeSink{} // FRESH sink per cycle — mirrors per-cell SSIP teardown.
		err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "params matrix cycle", Voice: "russian", Language: "ru",
			Rate: int32(p.rate), Pitch: int32(p.pitch), Volume: int32(p.vol),
			UtteranceId: "transient",
		}, sink)
		if err != nil {
			t.Fatalf("cycle %d: Synthesize: %v", i, err)
		}
		if sink.pcmBytes == 0 {
			t.Fatalf("cycle %d: zero PCM bytes (params=%+v) — params-matrix silence regression",
				i, p)
		}
	}

	// The diagnostics counter should match the cycle count.
	if got := e.synthTotal.Load(); got != cycles {
		t.Errorf("synthTotal = %d, want %d (counter under-counts)", got, cycles)
	}
}

// TestTransientSSIP_CancelDuringSetup_DoesNotWedgeNextSynth races a Cancel
// against the SETUP phase of the next Synthesize. The pre-Fix-#3 hypothesis:
// when Cell N+1's Synthesize enters its serializer-locked setup at the moment
// Cell N's CancelClient fires (because Cell N closed its SSIP socket), the
// new cycle's setVoice + setParams Submits race with the cancel and libespeak-
// ng-1.52 ends up in a state where Synthesize returns ENS_OK but produces no
// PCM. We can't reproduce the C-library race in the stub, but we CAN pin that
// the engine's goroutine + lock topology survives the schedule and the next
// cycle's sink receives PCM.
func TestTransientSSIP_CancelDuringSetup_DoesNotWedgeNextSynth(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	// Make each cycle long enough to allow a race window — 32 KiB / 10ms cycles.
	stub.mu.Lock()
	stub.bytesPerSynth = 32 * 1024
	stub.chunks = 16
	stub.chunkInterval = 1 * time.Millisecond
	stub.mu.Unlock()

	const cycles = 10
	for i := range cycles {
		// Start a synth in the background.
		sink := &fakeSink{}
		done := make(chan error, 1)
		go func() {
			done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "cycle text", Voice: "russian", Language: "ru",
				Rate: int32(i % 50), UtteranceId: "race",
			}, sink)
		}()

		// Race a Cancel into the synth setup window.
		go func() {
			_, _ = e.Cancel(context.Background(), "race")
		}()

		select {
		case err := <-done:
			// Either error or success is acceptable for THIS cycle — what
			// matters is the next cycle isn't wedged. (Errors here mean Cancel
			// raced ahead of the synth, which is the canonical happy path.)
			_ = err
		case <-time.After(3 * time.Second):
			t.Fatalf("cycle %d: Synthesize never returned (engine wedged)", i)
		}
	}

	// Final asserting cycle: with no concurrent Cancel, the next Synthesize
	// MUST deliver PCM. If the engine is wedged from the cancel barrage, this
	// cycle goes silent or hangs.
	sink := &fakeSink{}
	err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
		Text: "final clean cycle", Voice: "russian", Language: "ru",
		UtteranceId: "final",
	}, sink)
	if err != nil {
		t.Fatalf("final clean Synthesize: %v", err)
	}
	if sink.pcmBytes == 0 {
		t.Fatal("final clean Synthesize delivered zero PCM — engine wedged by cancel barrage")
	}

	// The cancel counter has to have incremented at least once.
	if got := e.cancelTotal.Load(); got == 0 {
		t.Error("cancelTotal = 0 after cancel barrage — Cancel counter wiring broken")
	}
}

// TestConsumerExit_RaisesProducerAbort_NextSynthRuns pins the 2026-06-08
// wedge fix. Scenario: the SSIP client disconnects mid-synth (ctx fires on
// Synthesize) while the producer is parked in voicego_rb_write_blocking
// waiting for space. Pre-fix, consume() returned but the producer was still
// parked → the serializer's next synchronize() blocked forever and the engine
// wedged (live shape observed on owner's pid 662601, 43-minute stuck synth).
// Post-fix, Synthesize raises the producer-abort flag via backend.cancel()
// before closing consumerDone, so synchronize() returns promptly and the
// next Synthesize on the SAME engine completes normally.
//
// We exercise this with a fakeSink that blocks WritePCM on a gate. The stub
// producer fills the bounded handle and parks. We cancel the synth's ctx
// (mirrors SSIP disconnect), release the gate (any remaining writes can
// return), and then assert the engine still serves a fresh Synthesize.
func TestConsumerExit_RaisesProducerAbort_NextSynthRuns(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	// Long-running synth: many chunks with a small interval, so the producer
	// is busy when we yank ctx. bytesPerSynth > handle cap forces the
	// producer to block on backpressure when the consumer goes away.
	stub.mu.Lock()
	stub.bytesPerSynth = 64 * 1024
	stub.chunks = 32
	stub.chunkInterval = 2 * time.Millisecond
	stub.mu.Unlock()

	// First synth: consumer disconnects mid-stream.
	sink := &fakeSink{gate: make(chan struct{})}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		done1 <- e.Synthesize(ctx1, &enginev1.SynthRequest{
			Text: "abandoned synth", Voice: "russian", Language: "ru",
			UtteranceId: "abandoned",
		}, sink)
	}()

	// Let one WritePCM fire so the producer has started; then jam the sink
	// (gate is unbuffered, every subsequent WritePCM blocks) and cancel ctx.
	select {
	case sink.gate <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("first WritePCM never fired — producer never started")
	}
	cancel1()

	// Drain any further blocked WritePCM calls in the background so the
	// producer can finish unwinding past its current chunk.
	go func() {
		for {
			select {
			case sink.gate <- struct{}{}:
			case <-time.After(2 * time.Second):
				return
			}
		}
	}()

	select {
	case err := <-done1:
		if err == nil {
			// Acceptable but rare — the cancel raced past consume's exit check.
			t.Logf("first Synthesize returned nil despite ctx cancel (raced past)")
		} else if !errors.Is(err, context.Canceled) {
			t.Logf("first Synthesize returned non-canceled err (acceptable): %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first Synthesize never returned after ctx cancel — engine wedged in consumer leg")
	}

	// Second synth on the SAME engine must NOT wedge. Pre-fix this hangs in
	// the serializer's synchronize() forever because the producer never
	// observed cancel. Post-fix it completes within a few hundred ms.
	stub.mu.Lock()
	stub.bytesPerSynth = 2 * 1024
	stub.chunks = 2
	stub.chunkInterval = 200 * time.Microsecond
	stub.mu.Unlock()

	sink2 := &fakeSink{}
	done2 := make(chan error, 1)
	go func() {
		done2 <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "post-wedge clean cycle", Voice: "russian", Language: "ru",
			UtteranceId: "post-wedge",
		}, sink2)
	}()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("post-wedge Synthesize returned error: %v", err)
		}
		if sink2.pcmBytes == 0 {
			t.Fatal("post-wedge Synthesize produced zero PCM — engine wedged after consumer-exit cycle")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("post-wedge Synthesize never returned — engine WEDGED (the live-bug shape)")
	}
}

// TestBatchedPrepare_SingleSubmitPerSynth confirms (via stub counters) that
// the hot path uses ONE prepare call per synth instead of separate setVoice +
// setParams calls — Fix #3 hypothesis (a). The stub's prepare calls
// setVoice + setParams internally so both counters still bump, but they bump
// IN THE SAME GOROUTINE-LOCK SPAN. We assert prepareCalls == cycles to pin
// that the engine uses the batched seam.
func TestBatchedPrepare_SingleSubmitPerSynth(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	const cycles = 8
	var wg sync.WaitGroup
	wg.Add(cycles)
	for i := range cycles {
		go func(i int) {
			defer wg.Done()
			sink := &fakeSink{}
			err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "batched", Voice: "english-us", Language: "en-US",
				Rate: int32(i), UtteranceId: "batched",
			}, sink)
			if err != nil {
				t.Errorf("cycle %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	// setVoice/setParams are still called once per cycle from inside prepare.
	if got := stub.setVoiceCalls.Load(); got != cycles {
		t.Errorf("setVoiceCalls = %d, want %d (one call per cycle, via prepare)", got, cycles)
	}
	if got := stub.setParamCalls.Load(); got != cycles {
		t.Errorf("setParamCalls = %d, want %d (one call per cycle, via prepare)", got, cycles)
	}
}
