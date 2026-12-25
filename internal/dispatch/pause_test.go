package dispatch

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

func gatedChunks(chunks ...*enginev1.AudioChunk) (*FakeSynthClient, chan struct{}) {
	gate := make(chan struct{}, 8)
	return &FakeSynthClient{Chunks: chunks, GateChan: gate}, gate
}

func TestPauseInAudioWithController(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4), chunkWithByte(0x33, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate <- struct{}{} // first chunk -> 701 + first Write
	waitFor(t, 3*time.Second, func() bool { _, writes, _, _, _, _, _, _ := sink.snapshot(); return writes == 1 })
	rec.waitKind(t, 1, "begin")

	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	waitFor(t, 3*time.Second, func() bool {
		_, _, pc, _, _, _, _, paused := sink.snapshot()
		return pc == 1 && paused
	})
	// Duplicate PAUSE is idempotent: no second Pause call or 704.
	d.PauseClient(1)
	// Release a second engine chunk while paused: it must not reach the sink.
	gate <- struct{}{}
	time.Sleep(60 * time.Millisecond)
	_, writes, pc, rc, _, _, _, _ := sink.snapshot()
	if writes != 1 {
		t.Fatalf("writes while paused = %d, want 1 (no sink Write during pause)", writes)
	}
	if pc != 1 {
		t.Fatalf("pause calls after duplicate PAUSE = %d, want 1", pc)
	}
	if rc != 0 {
		t.Fatalf("resume calls before RESUME = %d, want 0", rc)
	}

	d.ResumeClient(1)
	rec.waitKind(t, 1, "resume")
	d.ResumeClient(1) // duplicate RESUME is a no-op
	close(gate)
	rec.waitTerminal(t, 1)

	got := rec.kindsFor(1)
	want := []string{"begin", "pause", "resume", "end"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	_, writes, pc, rc, _, _, _, paused := sink.snapshot()
	if writes != 3 {
		t.Fatalf("total writes = %d, want 3", writes)
	}
	if pc != 1 || rc != 1 || paused {
		t.Fatalf("pause/resume calls/paused = %d/%d/%t, want 1/1/false", pc, rc, paused)
	}
}

func TestPauseHostFallbackWithoutController(t *testing.T) {
	sink := &plainSink{}
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { return sink.writeCount() == 1 })
	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	gate <- struct{}{}
	time.Sleep(60 * time.Millisecond)
	if got := sink.writeCount(); got != 1 {
		t.Fatalf("writes while paused (host fallback) = %d, want 1", got)
	}
	d.ResumeClient(1)
	rec.waitKind(t, 1, "resume")
	close(gate)
	rec.waitTerminal(t, 1)

	if got, want := rec.kindsFor(1), []string{"begin", "pause", "resume", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if got := sink.writeCount(); got != 2 {
		t.Fatalf("total writes = %d, want 2", got)
	}
}

// Pause before the first chunk aborts the Synthesize attempt: no BEGIN/704/705
// until resume, the old attempt gets a plugin Cancel with its own utterance ID,
// and the retry uses a fresh attempt-unique utterance ID.
func TestPauseBeforeFirstChunkAbortsAttemptAndRetriesWithFreshID(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{FirstChunkDeadline: time.Second})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 7, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool { return client.SynthCount() == 1 })
	ids := client.SynthIDs()
	if len(ids) != 1 {
		t.Fatalf("synth IDs = %v, want 1", ids)
	}

	d.PauseClient(1)
	waitFor(t, 3*time.Second, func() bool { return client.CancelCount() >= 1 })
	time.Sleep(60 * time.Millisecond)
	if got := rec.kindsFor(7); len(got) != 0 {
		t.Fatalf("events before resume = %v, want none (message never begun)", got)
	}
	if _, writes, _, _, _, _, _, _ := sink.snapshot(); writes != 0 {
		t.Fatalf("writes while paused pre-begin = %d, want 0", writes)
	}

	d.ResumeClient(1)
	close(gate)
	rec.waitTerminal(t, 7)
	if got, want := rec.kindsFor(7), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v (no 704/705 before BEGIN)", got, want)
	}
	ids = client.SynthIDs()
	if len(ids) != 2 {
		t.Fatalf("synth IDs after resume = %v, want 2 attempts", ids)
	}
	if ids[0] == ids[1] {
		t.Fatalf("attempt utterance IDs reused: %v", ids)
	}
	if !strings.HasPrefix(ids[0], "u-1-7-") || !strings.HasPrefix(ids[1], "u-1-7-") {
		t.Fatalf("utterance IDs = %v, want u-1-7-<attempt>", ids)
	}
	cancels := client.CancelIDs()
	if len(cancels) == 0 || cancels[0] != ids[0] {
		t.Fatalf("cancel IDs = %v, want old attempt ID %q", cancels, ids[0])
	}
}

// Pause after 701 BEGIN was emitted but before the first Write (here while the
// sink Open / lease acquisition is still in flight) aborts the attempt, emits
// one 704/705 episode, does not duplicate 701 on the retry, and reuses the
// single opened handle once acquired.
func TestPauseAfterBeginBeforeFirstWrite(t *testing.T) {
	sink := newPauseSink()
	sink.openGate = make(chan struct{})
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{chunkWithByte(0x11, 4)}}
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 3, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	rec.waitKind(t, 3, "begin") // 701 emitted on first chunk, then Open blocks
	d.PauseClient(1)
	rec.waitKind(t, 3, "pause")
	if _, writes, _, _, _, _, _, _ := sink.snapshot(); writes != 0 {
		t.Fatalf("writes before first Write abort = %d, want 0", writes)
	}
	close(sink.openGate)
	d.ResumeClient(1)
	rec.waitTerminal(t, 3)

	if got, want := rec.kindsFor(3), []string{"begin", "pause", "resume", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	ops, writes, pc, rc, _, _, openCalls, _ := sink.snapshot()
	if writes != 1 || openCalls != 1 {
		t.Fatalf("writes/opens = %d/%d, want 1/1", writes, openCalls)
	}
	// The lease was not granted yet (Open still in flight), so the aborted
	// attempt releases its Acquire waiter without a sink Pause/Resume call.
	if pc != 0 || rc != 0 {
		t.Fatalf("pause/resume calls = %d/%d, want 0/0 (aborted before lease grant)", pc, rc)
	}
	for _, op := range ops {
		if op == "pause" || op == "resume" {
			t.Fatalf("unexpected sink pause/resume op during pre-lease abort: %v", ops)
		}
	}
	ids := client.SynthIDs()
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("synth IDs = %v, want two distinct attempt IDs", ids)
	}
}

// Queued messages while paused stay queued (no events, no audio).
func TestPausedClientQueuedMessagesWaitSilently(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	d.PauseClient(1)
	for _, id := range []types.MessageID{1, 2} {
		if err := enqueuePause(t, d, Request{ClientID: 1, Priority: types.PriorityMessage, MessageID: id, Events: rec}); err != nil {
			t.Fatalf("Enqueue %d: %v", id, err)
		}
	}
	time.Sleep(60 * time.Millisecond)
	if got := rec.allKinds(); len(got) != 0 {
		t.Fatalf("events while paused = %v, want none", got)
	}
	if client.SynthCount() != 0 {
		t.Fatalf("Synthesize called while paused = %d, want 0", client.SynthCount())
	}
	if _, writes, _, _, _, _, _, _ := sink.snapshot(); writes != 0 {
		t.Fatalf("writes while paused = %d, want 0", writes)
	}

	d.ResumeClient(1)
	close(gate)
	rec.waitTerminal(t, 1)
	rec.waitTerminal(t, 2)
	if got := rec.allKinds(); !reflect.DeepEqual(got, []string{"begin", "end", "begin", "end"}) {
		t.Fatalf("events = %v, want begin/end for both messages with no 704/705", got)
	}
}

// A pause lasting well beyond InterChunkDeadline must not trigger the engine
// wedge watchdog; after resume the full deadline applies again and a genuine
// stall still wedges.
func TestPauseSuspendsInterChunkWatchdog(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{
		FirstChunkDeadline: time.Second,
		InterChunkDeadline: 50 * time.Millisecond,
	})
	rec := newPauseEventRecorder()
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	time.Sleep(300 * time.Millisecond) // > 5x InterChunkDeadline
	if errs := rec.errorsFor(1); len(errs) != 0 {
		t.Fatalf("wedge error during pause: %v", errs)
	}
	close(gate)
	d.ResumeClient(1)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "pause", "resume", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}

	// After resume, an actual stall must still trip the wedge watchdog.
	client2, gate2 := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink2 := newPauseSink()
	d2, _ := newPauseTestDispatcher(t, sink2, client2, Config{
		FirstChunkDeadline: time.Second,
		InterChunkDeadline: 50 * time.Millisecond,
	})
	rec2 := newPauseEventRecorder()
	if err := enqueuePause(t, d2, Request{ClientID: 1, MessageID: 1, Events: rec2}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate2 <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink2.snapshot(); return w == 1 })
	d2.PauseClient(1)
	rec2.waitKind(t, 1, "pause")
	d2.ResumeClient(1)
	rec2.waitKind(t, 1, "resume")
	rec2.waitTerminal(t, 1) // leave gate2 blocked -> post-resume stall
	errs := rec2.errorsFor(1)
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "engine wedge") {
		t.Fatalf("post-resume stall errors = %v, want engine wedge", errs)
	}
	_ = gate2
}

// A pause before the first chunk must not arm/trigger the first-chunk deadline
// while the request is parked pre-BEGIN.
func TestPauseBeforeFirstChunkDoesNotTriggerFirstChunkDeadline(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{
		FirstChunkDeadline: 50 * time.Millisecond,
	})
	rec := newPauseEventRecorder()
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return client.SynthCount() == 1 })
	d.PauseClient(1)
	time.Sleep(250 * time.Millisecond)
	if errs := rec.errorsFor(1); len(errs) != 0 {
		t.Fatalf("first-chunk deadline fired during pre-BEGIN pause: %v", errs)
	}
	close(gate)
	d.ResumeClient(1)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v (no 704/705 before BEGIN)", got, want)
	}
}

// STOP while paused cancels the active request (703 after 704, no 705), clears
// the pause gate, and lets a queued message run.
func TestStopWhilePausedClearsPauseAndQueuedSurvives(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 2, Events: rec}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if kinds := rec.kindsFor(2); len(kinds) != 0 {
		t.Fatalf("queued message events while paused = %v, want none", kinds)
	}

	d.StopClient(1)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "pause", "cancel"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events for stopped message = %v, want %v", got, want)
	}
	if paused, _ := d.pauseState(1); paused {
		t.Fatal("STOP did not clear the client pause gate")
	}
	close(gate)
	rec.waitTerminal(t, 2)
	if got, want := rec.kindsFor(2), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events for surviving queued message = %v, want %v", got, want)
	}
}

// CANCEL while paused cancels active + queued, clears the pause state, and a
// subsequent SPEAK runs on a fresh unpaused worker.
func TestCancelWhilePausedClearsPauseAndRetiresWorker(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 2, Events: rec}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}

	d.CancelClient(1)
	rec.waitTerminal(t, 1)
	rec.waitTerminal(t, 2)
	if got, want := rec.kindsFor(1), []string{"begin", "pause", "cancel"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events for cancelled active message = %v, want %v", got, want)
	}
	if got, want := rec.kindsFor(2), []string{"cancel"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events for cancelled queued message = %v, want %v", got, want)
	}
	_, _, _, _, cc, _, _, paused := sink.snapshot()
	if cc != 1 || paused {
		t.Fatalf("cancel calls/paused at terminal = %d/%t, want 1/false", cc, paused)
	}

	close(gate)
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 3, Events: rec}); err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}
	rec.waitTerminal(t, 3)
	if got, want := rec.kindsFor(3), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events after cancel = %v, want %v (fresh unpaused worker)", got, want)
	}
}

// A higher-priority waiter preempts a paused lease: 703 after 704, no 705,
// residual sink Cancel clears the pause before the new lease writes, and the
// paused client's gate stays set.
func TestImportantPreemptsPausedLease(t *testing.T) {
	c1, gate1 := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x12, 4))
	c2 := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{chunkWithByte(0x22, 4)}}
	sink := newPauseSink()
	router := NewFakeRouter().AddEngine("e1", c1).AddEngine("e2", c2)
	d, err := New(
		router,
		map[string]apisink.Plugin{pauseSinkName: sink},
		map[string]apisink.Config{pauseSinkName: {Name: pauseSinkName}},
		Defaults{Engine: "e1", OutputModule: pauseSinkName},
		Config{QueueSize: 16, IdleTTL: 2 * time.Second},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Engine: "e1", Events: rec}); err != nil {
		t.Fatalf("Enqueue c1: %v", err)
	}
	gate1 <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")

	if err := enqueuePause(t, d, Request{
		ClientID: 2, MessageID: 2, Engine: "e2", Priority: types.PriorityImportant, Events: rec,
	}); err != nil {
		t.Fatalf("Enqueue c2: %v", err)
	}
	rec.waitTerminal(t, 2)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "pause", "cancel"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("paused preempted events = %v, want %v", got, want)
	}
	if got, want := rec.kindsFor(2), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("preempting events = %v, want %v", got, want)
	}
	ops, writes, _, _, cancelCalls, _, _, _ := sink.snapshot()
	if writes != 2 || cancelCalls < 1 {
		t.Fatalf("writes/cancels = %d/%d, want 2/w>=1", writes, cancelCalls)
	}
	idxPause, idxCancel, idxNew := -1, -1, -1
	for i, op := range ops {
		switch op {
		case "pause":
			if idxPause < 0 {
				idxPause = i
			}
		case "cancel":
			if idxPause >= 0 && idxCancel < 0 {
				idxCancel = i
			}
		case "write:22":
			idxNew = i
		}
	}
	if idxPause < 0 || idxCancel <= idxPause || idxNew <= idxCancel {
		t.Fatalf("sink ops order wrong (pause=%d cancel=%d write22=%d): %v", idxPause, idxCancel, idxNew, ops)
	}
	if paused, _ := d.pauseState(1); !paused {
		t.Fatal("preemption must not clear the paused client's pause gate")
	}
}

// Device loss while paused terminates with 703 (no 705), closes the broken
// handle, and the next SPEAK reopens and completes.
func TestDeviceLossWhilePaused(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")

	sink.eventCh <- apisink.Event{Kind: apisink.EventDeviceLost, Reason: "test loss"}
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "pause", "cancel"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("device-loss events = %v, want %v", got, want)
	}
	waitFor(t, 3*time.Second, func() bool { _, _, _, _, _, closes, _, _ := sink.snapshot(); return closes >= 1 })

	close(gate)
	if err := enqueuePause(t, d, Request{ClientID: 2, MessageID: 2, Events: rec}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	rec.waitTerminal(t, 2)
	if got, want := rec.kindsFor(2), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("post-loss events = %v, want %v", got, want)
	}
	_, _, _, _, _, _, opens, _ := sink.snapshot()
	if opens < 2 {
		t.Fatalf("sink opens = %d, want >=2 (reopen after device loss)", opens)
	}
}

func TestPauseErrorTerminatesWithout704(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	sink.setPauseErr(errTestPause)
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "error"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	errs := rec.errorsFor(1)
	if len(errs) != 1 || !errors.Is(errs[0], errTestPause) || ErrorClassOf(errs[0]) != metrics.ErrorSink {
		t.Fatalf("pause error = %v class=%v, want wrapped errTestPause / ErrorSink", errs, func() any {
			if len(errs) == 0 {
				return nil
			}
			return ErrorClassOf(errs[0])
		}())
	}
}

func TestResumeErrorTerminatesWithout705(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	sink.setResumeErr(errTestPause)
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	d.ResumeClient(1)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "pause", "error"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v (no 705 after Resume error)", got, want)
	}
	errs := rec.errorsFor(1)
	if len(errs) != 1 || !errors.Is(errs[0], errTestPause) || ErrorClassOf(errs[0]) != metrics.ErrorSink {
		t.Fatalf("resume error = %v, want wrapped errTestPause / ErrorSink", errs)
	}
}

// In-audio PAUSE->RESUME racing the sink's Pause call coalesces: Pause returns
// after the gate is already unpaused, the worker calls Resume, and no 704/705
// is emitted.
func TestCoalescedInAudioPauseResumeNoEvents(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	sink.pauseGate = make(chan struct{})
	sink.pauseEntered = make(chan struct{})
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	<-sink.pauseEntered
	// RESUME arrives while the sink Pause call is still in flight.
	d.ResumeClient(1)
	close(sink.pauseGate)
	close(gate)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("coalesced events = %v, want %v", got, want)
	}
	_, _, pc, rc, _, _, _, _ := sink.snapshot()
	if pc != 1 || rc != 1 {
		t.Fatalf("pause/resume calls = %d/%d, want 1/1", pc, rc)
	}
}

// Engine crash while paused: the supervisor reports the client dead while the
// stream may still hold buffered chunks. RESUME must terminate with a failure
// terminal and NO 705 (ADR-0008 §2.4), clearing the sink pause via lease cancel.
func TestEngineCrashWhilePausedNo705(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	d, router := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	waitFor(t, 3*time.Second, func() bool {
		_, _, pc, _, _, _, _, paused := sink.snapshot()
		return pc == 1 && paused
	})
	router.SetClientDown(testEngineName, true)
	d.ResumeClient(1)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "pause", "error"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v (no 705 on engine crash while paused)", got, want)
	}
	errs := rec.errorsFor(1)
	if len(errs) != 1 || !IsEngineDead(errs[0]) || ErrorClassOf(errs[0]) != metrics.ErrorEngineDead {
		t.Fatalf("crash error = %v, want ErrEngineDead / ErrorEngineDead", errs)
	}
	_, _, pc, rc, _, _, _, paused := sink.snapshot()
	if pc != 1 || rc != 0 || paused {
		t.Fatalf("sink pause/resume/paused = %d/%d/%t, want 1/0/false (cancel clears pause)", pc, rc, paused)
	}
	close(gate)
}

// A wedged Pause that ignores cancellation is contained by the device-op wedge
// timer (module marked stuck), and recovers once the operation returns.
func TestWedgedPauseContainedAndRecovers(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	sink.pauseGate = make(chan struct{})
	sink.ignorePauseCtx = true
	sink.pauseEntered = make(chan struct{})
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	d.arbiters[pauseSinkName].teardownBudget = 50 * time.Millisecond
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue 1: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool { _, w, _, _, _, _, _, _ := sink.snapshot(); return w == 1 })
	d.PauseClient(1)
	<-sink.pauseEntered

	// STOP cancels the request context; the worker observes cancellation and
	// emits 703 while the sink Pause call remains wedged.
	d.StopClient(1)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "cancel"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}

	// The module is marked stuck after the teardown budget: a queued SPEAK
	// fails fast with ErrSinkStuck instead of hanging. The shared fake engine
	// gate is opened first so message 2 reaches the arbiter Acquire.
	close(gate)
	if err := enqueuePause(t, d, Request{ClientID: 2, MessageID: 2, Events: rec}); err != nil {
		t.Fatalf("Enqueue 2: %v", err)
	}
	rec.waitTerminal(t, 2)
	errs := rec.errorsFor(2)
	if len(errs) != 1 || !errors.Is(errs[0], ErrSinkStuck) {
		t.Fatalf("stuck-module error = %v, want ErrSinkStuck", errs)
	}

	// Releasing the sink Pause op lets the module recover: the control loop
	// clears stuck and schedules a close of the broken handle. Wait for that
	// recovery close before enqueueing message 3; otherwise its first PCM
	// can emit BEGIN and reach Acquire while the arbiter is still stuck,
	// producing [begin error] instead of a clean post-recovery utterance.
	close(sink.pauseGate)
	waitFor(t, 3*time.Second, func() bool {
		_, _, _, _, _, closes, _, _ := sink.snapshot()
		return closes >= 1
	})
	if err := enqueuePause(t, d, Request{ClientID: 3, MessageID: 3, Events: rec}); err != nil {
		t.Fatalf("Enqueue 3: %v", err)
	}
	rec.waitTerminal(t, 3)
	if got, want := rec.kindsFor(3), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("post-recovery events = %v, want %v", got, want)
	}
}

// Pause during the engine EnsureReady wait aborts the attempt silently and
// retries after resume.
func TestPauseDuringEngineGateWait(t *testing.T) {
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{chunkWithByte(0x11, 4)}}
	sink := newPauseSink()
	router := NewFakeRouter().AddEngine(testEngineName, client)
	gate := make(chan struct{})
	router.SetGate(testEngineName, gate)
	d, err := New(
		router,
		map[string]apisink.Plugin{pauseSinkName: sink},
		map[string]apisink.Config{pauseSinkName: {Name: pauseSinkName}},
		Defaults{Engine: testEngineName, OutputModule: pauseSinkName},
		Config{QueueSize: 16, IdleTTL: 2 * time.Second},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	rec := newPauseEventRecorder()
	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return router.EnsuredCount(testEngineName) >= 1 })
	d.PauseClient(1)
	time.Sleep(80 * time.Millisecond)
	if got := rec.allKinds(); len(got) != 0 {
		t.Fatalf("events during gate-wait pause = %v, want none", got)
	}
	if client.SynthCount() != 0 {
		t.Fatalf("Synthesize called during gate-wait pause = %d, want 0", client.SynthCount())
	}
	close(gate)
	d.ResumeClient(1)
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if client.SynthCount() != 1 {
		t.Fatalf("Synthesize calls = %d, want 1", client.SynthCount())
	}
}

// Pre-Write pause abort must not leak the per-attempt watcher goroutine.
func TestPreWritePauseWatcherNoGoroutineLeak(t *testing.T) {
	base := runtime.NumGoroutine()
	client, gate := gatedChunks(chunkWithByte(0x11, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{FirstChunkDeadline: time.Second})
	rec := newPauseEventRecorder()

	for i := 0; i < 5; i++ {
		id := types.MessageID(i + 1)
		if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: id, Events: rec}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		// Each prior iteration used an aborted attempt plus a retry.
		waitFor(t, 2*time.Second, func() bool { return len(client.SynthIDs()) >= 2*i+1 })
		d.PauseClient(1)
		waitFor(t, 2*time.Second, func() bool { return len(client.CancelIDs()) >= i+1 })
		d.ResumeClient(1)
		gate <- struct{}{}
		rec.waitTerminal(t, id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	// Give exited goroutines a moment to be reaped, then compare.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= base+3 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("goroutines after shutdown = %d, baseline %d (possible watcher leak)", runtime.NumGoroutine(), base)
}

func TestLeasePauseResumeAndGuards(t *testing.T) {
	sink := newPauseSink()
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{chunkWithByte(0x11, 4)}}
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	arb, err := d.arbiter(pauseSinkName)
	if err != nil {
		t.Fatalf("arbiter: %v", err)
	}
	ctx := t.Context()
	lease, err := arb.Acquire(ctx, LeaseRequest{
		Module: pauseSinkName, ClientID: 1, MessageID: 1, Priority: types.PriorityText, Format: pcm22050,
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()
	if err := lease.Write(ctx, apisink.AudioChunk{PCM: []byte{1, 2}, Format: pcm22050}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := lease.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := lease.Pause(ctx); err != nil {
		t.Fatalf("second Pause: %v", err)
	}
	if _, _, pc, _, _, _, _, paused := sink.snapshot(); pc != 1 || !paused {
		t.Fatalf("pause calls/paused = %d/%t, want 1/true", pc, paused)
	}
	if err := lease.Write(ctx, apisink.AudioChunk{PCM: []byte{3, 4}, Format: pcm22050}); !errors.Is(err, errLeasePaused) {
		t.Fatalf("Write while paused error = %v, want errLeasePaused", err)
	}
	if err := lease.Drain(ctx); !errors.Is(err, errLeasePaused) {
		t.Fatalf("Drain while paused error = %v, want errLeasePaused", err)
	}
	if err := lease.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := lease.Resume(ctx); err != nil {
		t.Fatalf("second Resume: %v", err)
	}
	if _, _, _, rc, _, _, _, paused := sink.snapshot(); rc != 1 || paused {
		t.Fatalf("resume calls/paused = %d/%t, want 1/false", rc, paused)
	}
	if err := lease.Write(ctx, apisink.AudioChunk{PCM: []byte{5, 6}, Format: pcm22050}); err != nil {
		t.Fatalf("Write after resume: %v", err)
	}
	if err := lease.Drain(ctx); err != nil {
		t.Fatalf("Drain after resume: %v", err)
	}
}

func TestLeasePauseHostFallbackAndCancelClearsPaused(t *testing.T) {
	// Host fallback: sink has no PauseController.
	plain := &plainSink{}
	client := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{chunkWithByte(0x11, 4)}}
	d, _ := newPauseTestDispatcher(t, plain, client, Config{})
	arb, _ := d.arbiter(pauseSinkName)
	ctx := t.Context()
	l, err := arb.Acquire(ctx, LeaseRequest{Module: pauseSinkName, ClientID: 1, Priority: types.PriorityText, Format: pcm22050})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer l.Release()
	if err := l.Write(ctx, apisink.AudioChunk{PCM: []byte{1, 2}, Format: pcm22050}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := l.Pause(ctx); err != nil {
		t.Fatalf("fallback Pause: %v", err)
	}
	if err := l.Write(ctx, apisink.AudioChunk{PCM: []byte{3, 4}, Format: pcm22050}); !errors.Is(err, errLeasePaused) {
		t.Fatalf("fallback Write while paused = %v, want errLeasePaused", err)
	}
	if err := l.Resume(ctx); err != nil {
		t.Fatalf("fallback Resume: %v", err)
	}
	if err := l.Drain(ctx); err != nil {
		t.Fatalf("fallback Drain: %v", err)
	}

	// Cancel while paused clears the lease/sink pause state.
	sink := newPauseSink()
	client2 := &FakeSynthClient{Chunks: []*enginev1.AudioChunk{chunkWithByte(0x11, 4)}}
	d2, _ := newPauseTestDispatcher(t, sink, client2, Config{})
	arb2, _ := d2.arbiter(pauseSinkName)
	l2, err := arb2.Acquire(ctx, LeaseRequest{Module: pauseSinkName, ClientID: 1, Priority: types.PriorityText, Format: pcm22050})
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if err := l2.Write(ctx, apisink.AudioChunk{PCM: []byte{1, 2}, Format: pcm22050}); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	if err := l2.Pause(ctx); err != nil {
		t.Fatalf("Pause 2: %v", err)
	}
	if err := l2.Cancel(ctx); err != nil {
		t.Fatalf("Cancel while paused: %v", err)
	}
	if err := l2.Cancel(ctx); err != nil {
		t.Fatalf("second Cancel while paused: %v", err)
	}
	l2.Release()
	_, _, _, _, cc, _, _, paused := sink.snapshot()
	if cc != 1 || paused {
		t.Fatalf("cancel calls/paused = %d/%t, want 1/false", cc, paused)
	}
}
