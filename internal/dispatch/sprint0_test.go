package dispatch

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// TestStreamFailedCancelsSink: when the engine stream fails after PCM has
// reached the sink (Recv error / wedge), the dispatcher cancels the sink so
// residual audio does not keep playing under the next utterance.
func TestStreamFailedCancelsSink(t *testing.T) {
	client := &FakeSynthClient{
		Chunks:    dispatchtest.SilenceChunks(2, 2),
		StreamErr: errors.New("stream failed mid-utterance"),
	}
	rec := &dispatchtest.RecordingSink{}
	plug := &dispatchtest.CountingPlugin{NameVal: "rec", Sink: rec}
	router := NewFakeRouter().AddEngine("mark", client)
	d, err := New(
		router,
		map[string]apisink.Plugin{"rec": plug},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "mark", OutputModule: "rec"},
		Config{},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "mark", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 7,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	// Drain events until the terminal error.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-events.Ch:
			if ev.Kind == "error" {
				goto waitCancel
			}
			if ev.Kind == "end" {
				t.Fatalf("saw 702 END for a failed stream: %+v", ev)
			}
		case <-deadline:
			t.Fatal("timed out waiting for error event")
		}
	}
waitCancel:
	deadlineCancel := time.Now().Add(2 * time.Second)
	for rec.CancelCount() == 0 && time.Now().Before(deadlineCancel) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := rec.CancelCount(); got != 1 {
		t.Fatalf("sink Cancel calls = %d, want 1 after streamFailed", got)
	}
}

// drainCancelSink blocks in Drain until its context is cancelled, recording
// the call sequence so a test can assert Cancel is invoked after the cancelled
// Drain returned.
type drainCancelSink struct {
	drainStarted chan struct{}

	mu          sync.Mutex
	log         []string
	cancelCalls int
}

func (s *drainCancelSink) record(ev string) {
	s.mu.Lock()
	s.log = append(s.log, ev)
	s.mu.Unlock()
}

func (s *drainCancelSink) logCopy() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

func (s *drainCancelSink) Info() apisink.Info { return apisink.Info{Name: "rec"} }

func (s *drainCancelSink) Open(context.Context, apisink.Config) error { return nil }

func (s *drainCancelSink) SupportsStreamConfigurable() bool { return false }

func (s *drainCancelSink) Write(ctx context.Context, _ apisink.AudioChunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.record("write")
	return nil
}

func (s *drainCancelSink) Drain(ctx context.Context) error {
	s.record("drain-enter")
	close(s.drainStarted)
	<-ctx.Done()
	s.record("drain-return")
	return ctx.Err()
}

func (s *drainCancelSink) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.log = append(s.log, "cancel")
	s.cancelCalls++
	s.mu.Unlock()
	return nil
}

func (s *drainCancelSink) Close() error { return nil }

// TestDrainCancelledCallsSinkCancel: when a request is cancelled while the
// worker is in Sink.Drain, the dispatcher must still call Sink.Cancel after the
// cancelled Drain returns so no residual PCM leaks into the next utterance.
func TestDrainCancelledCallsSinkCancel(t *testing.T) {
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(1, 2)}
	sink := &drainCancelSink{drainStarted: make(chan struct{})}
	router := NewFakeRouter().AddEngine("mark", client)
	d, err := New(
		router,
		map[string]apisink.Plugin{"rec": sink},
		map[string]apisink.Config{"rec": {Name: "rec"}},
		Defaults{Engine: "mark", OutputModule: "rec"},
		Config{},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "mark", Voice: "v",
		OutputMod: "rec", Text: "hi", Events: events, MessageID: 7,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case <-sink.drainStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Sink.Drain to start")
	}
	d.CancelMessage(1, 7)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-events.Ch:
			if ev.Kind == "error" {
				t.Fatalf("saw error event for a drain-cancelled request: %+v", ev.Err)
			}
			if ev.Kind == "end" {
				t.Fatalf("saw 702 END for a drain-cancelled request")
			}
			if ev.Kind == "cancel" {
				got := sink.logCopy()
				want := []string{"write", "drain-enter", "drain-return", "cancel"}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("sink call sequence = %v, want %v", got, want)
				}
				sink.mu.Lock()
				calls := sink.cancelCalls
				sink.mu.Unlock()
				if calls != 1 {
					t.Fatalf("sink Cancel calls = %d, want 1", calls)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for OnCancel; sink log=%v", sink.logCopy())
		}
	}
}
