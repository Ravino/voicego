package dispatch

import (
	"testing"
	"time"
)

func pauseEntryCount(d *Dispatcher) int {
	d.pauseMu.Lock()
	defer d.pauseMu.Unlock()
	return len(d.pauses)
}

// TestCancelClientLatePauseStateDoesNotRecreateEntry is the regression test for
// the pause-gate leak after client disconnect: retiring workers (and any late
// pauseState observer) must not lazily recreate d.pauses[clientID] after
// CancelClient removed it.
func TestCancelClientLatePauseStateDoesNotRecreateEntry(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{ClientID: 1, MessageID: 1, Events: rec}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool {
		_, writes, _, _, _, _, _, _ := sink.snapshot()
		return writes == 1
	})
	rec.waitKind(t, 1, "begin")

	d.mu.RLock()
	var w *tripleWorker
	for k, ww := range d.workers {
		if k.ClientID == 1 {
			w = ww
			break
		}
	}
	d.mu.RUnlock()
	if w == nil {
		t.Fatal("no worker registered for client 1")
	}

	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	if got := pauseEntryCount(d); got != 1 {
		t.Fatalf("pause entries before cancel = %d, want 1", got)
	}

	d.CancelClient(1)
	rec.waitTerminal(t, 1)

	// A lingering worker observing its gate after cleanup must see "unpaused"
	// without plumbing a fresh entry into the map.
	for i := 0; i < 16; i++ {
		if paused, _ := w.pauseState(); paused {
			t.Fatal("retired worker observed paused after CancelClient")
		}
		if paused, _ := d.pauseState(1); paused {
			t.Fatal("pauseState observed paused after CancelClient")
		}
	}
	if got := pauseEntryCount(d); got != 0 {
		t.Fatalf("pause entries after CancelClient = %d, want 0", got)
	}
}
