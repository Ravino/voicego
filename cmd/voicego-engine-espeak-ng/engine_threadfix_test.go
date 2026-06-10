//go:build !espeak_ng_real

// Thread-confinement + cooperative-cancel regression tests for the espeak-ng
// plugin. They pin the post-threadfix invariant: every libespeak-ng-touching
// backend hook lands on the SAME OS thread (the executor's pinned thread)
// regardless of which goroutine called the engine. The stub backend captures
// syscall.Gettid() at each hook (backend_stub.go lastSetVoiceTID etc.) so
// these tests run without linking libespeak-ng.
//
// The bug these tests guard against: pre-threadfix, synth() spawned a NEW
// LockOSThread'd goroutine per request, so SetVoiceByName + SetParameter (on
// the serializer's thread) and Synthesize (on the per-synth worker's thread)
// landed on DIFFERENT OS threads. libespeak-ng 1.52 keeps voice/parameter
// state in OS-thread TLS; after ~50 thread-crossings the engine drifted to
// zero-amplitude PCM. The standalone C repro confirmed libespeak-ng is
// healthy when calls stay on one thread.
package main

import (
	"context"
	"sync"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
)

// TestSetVoiceAndSynthOnSameThread is the load-bearing regression: drive
// multiple synth cycles and assert setVoice / setParams / synth all observed
// the same syscall.Gettid(). The stub backend does NOT use a CGoExecutor (it
// is pure Go), so this test asserts the ENGINE's threading model alone is
// sufficient given the new serializer topology. When the real backend swaps
// the stub the executor adds the second invariant (every C call on ONE
// thread), but the engine-level invariant is unchanged: every backend hook
// for ONE synth comes from the same caller goroutine.
//
// Pre-threadfix this test would have failed: backend.synth() ran on the
// per-synth worker's pinned goroutine, while setVoice/setParams ran on the
// serializer's. The stub's per-hook TID capture would have diverged.
func TestSetVoiceAndSynthOnSameThread(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	const cycles = 20
	for i := range cycles {
		voice := "russian"
		lang := "ru"
		if i%2 == 0 {
			voice, lang = "english-us", "en-US"
		}
		sink := &fakeSink{}
		if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "thread confinement test", Voice: voice, Language: lang,
			UtteranceId: "threadfix",
		}, sink); err != nil {
			t.Fatalf("cycle %d Synthesize: %v", i, err)
		}

		setVoiceTID := stub.lastSetVoiceTID.Load()
		setParamsTID := stub.lastSetParamsTID.Load()
		synthTID := stub.lastSynthTID.Load()

		if setVoiceTID == 0 || setParamsTID == 0 || synthTID == 0 {
			t.Fatalf("cycle %d: unset TID (setVoice=%d setParams=%d synth=%d)",
				i, setVoiceTID, setParamsTID, synthTID)
		}
		if setVoiceTID != setParamsTID {
			t.Fatalf("cycle %d: setVoice TID %d != setParams TID %d (serializer drift)",
				i, setVoiceTID, setParamsTID)
		}
		if setVoiceTID != synthTID {
			t.Fatalf("cycle %d: setVoice TID %d != synth TID %d (synth worker drifted off serializer thread)",
				i, setVoiceTID, synthTID)
		}
	}
}

// TestConcurrentSubmitters_SerialiseOnOneSerializerThread fires N parallel
// Synthesize RPCs and asserts the BACKEND hooks (setVoice/setParams/synth)
// land on a single serializer-owned TID across every cycle. Multiple
// Synthesize callers each run in their own goroutine, but the engine
// dispatches through cmdCh → serializerLoop → backend, so the BACKEND view
// sees one thread.
func TestConcurrentSubmitters_SerialiseOnOneSerializerThread(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	var (
		mu   sync.Mutex
		tids = map[int64]struct{}{}
	)

	const submitters = 30
	var wg sync.WaitGroup
	wg.Add(submitters)
	for i := range submitters {
		go func(i int) {
			defer wg.Done()
			voice := "russian"
			if i%2 == 0 {
				voice = "english-us"
			}
			sink := &fakeSink{}
			if err := e.Synthesize(context.Background(), &enginev1.SynthRequest{
				Text: "parallel", Voice: voice,
				UtteranceId: "parallel",
			}, sink); err != nil {
				t.Errorf("submitter %d: %v", i, err)
				return
			}
			mu.Lock()
			tids[stub.lastSetVoiceTID.Load()] = struct{}{}
			tids[stub.lastSetParamsTID.Load()] = struct{}{}
			tids[stub.lastSynthTID.Load()] = struct{}{}
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	if len(tids) != 1 {
		t.Fatalf("backend hooks observed %d distinct TIDs, want 1 (set=%v)", len(tids), tids)
	}
}

// TestCooperativeCancel_StopsSynth verifies that Cancel returns true while a
// synth is in flight and that the synth's consume loop exits promptly. The
// stub's cancel path raises the same flag the real backend's cancel_sidecar
// would; both terminate the producer.
func TestCooperativeCancel_StopsSynth(t *testing.T) {
	e := newTestEngine(t)
	stub := e.backend.(*stubBackend)

	// Make the synth long enough that we can race a Cancel against it without
	// the synth finishing first.
	stub.mu.Lock()
	stub.bytesPerSynth = 64 * 1024
	stub.chunks = 64
	stub.chunkInterval = 5 * time.Millisecond
	stub.mu.Unlock()

	// Gate the sink so the consumer cannot drain freely — this keeps the
	// producer parked in backpressure, mirroring the real-world condition
	// where cancel matters most.
	gate := make(chan struct{})
	sink := &fakeSink{gate: gate}

	done := make(chan error, 1)
	go func() {
		done <- e.Synthesize(context.Background(), &enginev1.SynthRequest{
			Text: "cancellable", Voice: "russian",
			UtteranceId: "cancel-target",
		}, sink)
	}()

	// Wait for the synth to be in flight (a non-zero synthCalls counter).
	deadline := time.After(2 * time.Second)
	for stub.synthCalls.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("synth never started")
		case <-time.After(2 * time.Millisecond):
		}
	}

	accepted, err := e.Cancel(context.Background(), "cancel-target")
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if !accepted {
		t.Fatal("Cancel returned accepted=false while synth in flight")
	}

	// Release the sink so the consume loop drains whatever bytes the
	// producer queued before cancel (and observes EOS).
	close(gate)

	select {
	case err := <-done:
		// Either ctx-style cancel or clean EOS is acceptable; what matters
		// is the call returns within the deadline rather than hanging.
		_ = err
	case <-time.After(5 * time.Second):
		t.Fatal("Synthesize did not return after Cancel")
	}
}

// TestExecutorLifecycle_StubBackendShutdownIdempotent guards the engine's
// Shutdown path: stop must be idempotent regardless of how many times it is
// called (the engine guards on a closed atomic, the executor on its own).
func TestExecutorLifecycle_StubBackendShutdownIdempotent(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	e := newEngine(cfg, nil)
	if err := e.init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	if err := e.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown 1: %v", err)
	}
	if err := e.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown 2: %v", err)
	}
}
