package dispatch

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
)

func enqGroup(t *testing.T, d *Dispatcher, client types.ClientID, id types.MessageID, pri types.Priority, gid uint64, events EventSink) error {
	t.Helper()
	req := makeReq(client, id, pri, events)
	req.GroupID = gid
	return d.Enqueue(context.Background(), req)
}

func expectNoEvents(t *testing.T, r *dispatchtest.RecordingEvents, d time.Duration) {
	t.Helper()
	select {
	case ev := <-r.Ch:
		t.Fatalf("unexpected event %+v", ev)
	case <-time.After(d):
	}
}

func cancelCounts(t *testing.T, r *dispatchtest.RecordingEvents, n int, timeout time.Duration) map[types.MessageID]int {
	t.Helper()
	evs := collectEventsUntil(t, r, n, timeout)
	out := make(map[types.MessageID]int, n)
	for _, ev := range evs {
		if ev.Kind != "cancel" {
			t.Fatalf("event = %+v, want cancel", ev)
		}
		out[ev.MessageID]++
	}
	return out
}

func TestBlockSameGIDMembersCoexistFIFO(t *testing.T) {
	f, gate := newGatedFixture(t, Config{QueueSize: 8})
	defer f.shutdown(t)

	if err := enqGroup(t, f.d, 1, 1, types.PriorityMessage, 0, f.events); err != nil {
		t.Fatalf("Enqueue active MESSAGE: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
	for _, id := range []types.MessageID{2, 3, 4} {
		if err := enqGroup(t, f.d, 1, id, types.PriorityText, 11, f.events); err != nil {
			t.Fatalf("Enqueue member %d: %v", id, err)
		}
	}
	// Same-group members never evict each other.
	expectNoEvents(t, f.events, 40*time.Millisecond)

	for _, id := range []types.MessageID{1, 2, 3, 4} {
		releaseGate(t, gate)
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != id {
			t.Fatalf("want begin %d, got %+v", id, ev)
		}
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != id {
			t.Fatalf("want end %d, got %+v", id, ev)
		}
	}
}

func TestStandaloneTextEvictsBlockPendingAndActive(t *testing.T) {
	f, gate := newGatedFixture(t, Config{QueueSize: 8})
	defer f.shutdown(t)

	if err := enqGroup(t, f.d, 1, 1, types.PriorityText, 7, f.events); err != nil {
		t.Fatalf("Enqueue active: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
	if err := enqGroup(t, f.d, 1, 2, types.PriorityText, 7, f.events); err != nil {
		t.Fatalf("Enqueue pending 2: %v", err)
	}
	if err := enqGroup(t, f.d, 1, 3, types.PriorityText, 7, f.events); err != nil {
		t.Fatalf("Enqueue pending 3: %v", err)
	}
	expectNoEvents(t, f.events, 40*time.Millisecond)

	if err := enqGroup(t, f.d, 1, 4, types.PriorityText, 0, f.events); err != nil {
		t.Fatalf("Enqueue standalone TEXT: %v", err)
	}
	got := cancelCounts(t, f.events, 3, 2*time.Second)
	for _, id := range []types.MessageID{1, 2, 3} {
		if got[id] != 1 {
			t.Fatalf("victim %d cancel count=%d want 1 (all=%v)", id, got[id], got)
		}
	}
	if got[4] != 0 {
		t.Fatalf("new standalone got cancel: %v", got)
	}
	waitFor(t, 2*time.Second, func() bool { return f.client.SynthCount() >= 2 })

	releaseGate(t, gate)
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 4 {
		t.Fatalf("want begin 4, got %+v", ev)
	}
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 4 {
		t.Fatalf("want end 4, got %+v", ev)
	}
	expectNoEvents(t, f.events, 40*time.Millisecond)
}

func TestEqualPriorityGroupingTable(t *testing.T) {
	for _, pri := range []types.Priority{types.PriorityText, types.PriorityNotification} {
		pri := pri
		t.Run(pri.String(), func(t *testing.T) {
			t.Run("standalone_replaces_active_and_pending", func(t *testing.T) {
				f, gate := newGatedFixture(t, Config{QueueSize: 8})
				defer f.shutdown(t)

				if err := enqGroup(t, f.d, 1, 1, pri, 1, f.events); err != nil {
					t.Fatalf("Enqueue active: %v", err)
				}
				waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
				if err := enqGroup(t, f.d, 1, 2, pri, 1, f.events); err != nil {
					t.Fatalf("Enqueue same-gid pending: %v", err)
				}
				expectNoEvents(t, f.events, 30*time.Millisecond)

				if err := enqGroup(t, f.d, 1, 3, pri, 0, f.events); err != nil {
					t.Fatalf("Enqueue standalone: %v", err)
				}
				got := cancelCounts(t, f.events, 2, 2*time.Second)
				if got[1] != 1 || got[2] != 1 || got[3] != 0 {
					t.Fatalf("cancel counts=%v want 1 and 2 once, 3 zero", got)
				}
				waitFor(t, 2*time.Second, func() bool { return f.client.SynthCount() >= 2 })
				releaseGate(t, gate)
				if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 3 {
					t.Fatalf("want begin 3, got %+v", ev)
				}
				if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 3 {
					t.Fatalf("want end 3, got %+v", ev)
				}
			})

			t.Run("different_group_replaces_active_and_pending", func(t *testing.T) {
				f, gate := newGatedFixture(t, Config{QueueSize: 8})
				defer f.shutdown(t)

				if err := enqGroup(t, f.d, 1, 1, pri, 1, f.events); err != nil {
					t.Fatalf("Enqueue active: %v", err)
				}
				waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
				if err := enqGroup(t, f.d, 1, 2, pri, 1, f.events); err != nil {
					t.Fatalf("Enqueue same-gid pending: %v", err)
				}
				if err := enqGroup(t, f.d, 1, 3, pri, 2, f.events); err != nil {
					t.Fatalf("Enqueue other-group member: %v", err)
				}
				got := cancelCounts(t, f.events, 2, 2*time.Second)
				if got[1] != 1 || got[2] != 1 || got[3] != 0 {
					t.Fatalf("cancel counts=%v want 1 and 2 once, 3 zero", got)
				}
				waitFor(t, 2*time.Second, func() bool { return f.client.SynthCount() >= 2 })
				releaseGate(t, gate)
				if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 3 {
					t.Fatalf("want begin 3, got %+v", ev)
				}
				if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 3 {
					t.Fatalf("want end 3, got %+v", ev)
				}
			})

			t.Run("same_group_keeps_existing_fifo", func(t *testing.T) {
				f, gate := newGatedFixture(t, Config{QueueSize: 8})
				defer f.shutdown(t)

				if err := enqGroup(t, f.d, 1, 1, pri, 5, f.events); err != nil {
					t.Fatalf("Enqueue active: %v", err)
				}
				waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
				if err := enqGroup(t, f.d, 1, 2, pri, 5, f.events); err != nil {
					t.Fatalf("Enqueue member 2: %v", err)
				}
				if err := enqGroup(t, f.d, 1, 3, pri, 5, f.events); err != nil {
					t.Fatalf("Enqueue member 3: %v", err)
				}
				expectNoEvents(t, f.events, 30*time.Millisecond)
				for _, id := range []types.MessageID{1, 2, 3} {
					releaseGate(t, gate)
					if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != id {
						t.Fatalf("want begin %d, got %+v", id, ev)
					}
					if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != id {
						t.Fatalf("want end %d, got %+v", id, ev)
					}
				}
			})
		})
	}
}

func TestBlockMemberEvictsStandalonePendingWhileActiveMessageUntouched(t *testing.T) {
	f, gate := newGatedFixture(t, Config{QueueSize: 8})
	defer f.shutdown(t)

	// Active MESSAGE q1 sits in a higher lane and must not be affected by a
	// new TEXT block member.
	if err := enqGroup(t, f.d, 1, 1, types.PriorityMessage, 0, f.events); err != nil {
		t.Fatalf("Enqueue active MESSAGE: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
	// Pending standalone TEXT s0.
	if err := enqGroup(t, f.d, 1, 2, types.PriorityText, 0, f.events); err != nil {
		t.Fatalf("Enqueue standalone TEXT: %v", err)
	}
	// New block member TEXT b1 evicts pending standalone s0 (different gid)
	// but leaves active MESSAGE alone; b1 queues behind it.
	if err := enqGroup(t, f.d, 1, 3, types.PriorityText, 4, f.events); err != nil {
		t.Fatalf("Enqueue block member: %v", err)
	}
	got := cancelCounts(t, f.events, 1, 2*time.Second)
	if got[2] != 1 || got[1] != 0 || got[3] != 0 {
		t.Fatalf("cancel counts=%v want only pending standalone 2 cancelled", got)
	}
	expectNoEvents(t, f.events, 40*time.Millisecond)

	// STOP the active MESSAGE: it is cancelled and b1 runs next.
	f.d.StopClient(1)
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "cancel" || ev.MessageID != 1 {
		t.Fatalf("want cancel 1, got %+v", ev)
	}
	waitFor(t, 2*time.Second, func() bool { return f.client.SynthCount() >= 2 })
	releaseGate(t, gate)
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 3 {
		t.Fatalf("want begin 3, got %+v", ev)
	}
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 3 {
		t.Fatalf("want end 3, got %+v", ev)
	}
}

func TestBlockMemberEvictsStandaloneActive(t *testing.T) {
	f, gate := newGatedFixture(t, Config{QueueSize: 8})
	defer f.shutdown(t)

	if err := enqGroup(t, f.d, 1, 1, types.PriorityText, 0, f.events); err != nil {
		t.Fatalf("Enqueue standalone active: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
	if err := enqGroup(t, f.d, 1, 2, types.PriorityText, 4, f.events); err != nil {
		t.Fatalf("Enqueue block member: %v", err)
	}
	got := cancelCounts(t, f.events, 1, 2*time.Second)
	if got[1] != 1 || got[2] != 0 {
		t.Fatalf("cancel counts=%v want active standalone 1 cancelled, new 2 kept", got)
	}
	waitFor(t, 2*time.Second, func() bool { return f.client.SynthCount() >= 2 })
	releaseGate(t, gate)
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 2 {
		t.Fatalf("want begin 2, got %+v", ev)
	}
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 2 {
		t.Fatalf("want end 2, got %+v", ev)
	}
}

func TestEqualPriorityDoesNotEvictNonGroupingPriorities(t *testing.T) {
	for _, pri := range []types.Priority{types.PriorityMessage, types.PriorityImportant, types.PriorityProgress} {
		pri := pri
		t.Run(pri.String(), func(t *testing.T) {
			f, gate := newGatedFixture(t, Config{QueueSize: 8})
			defer f.shutdown(t)
			if err := enqGroup(t, f.d, 1, 1, pri, 0, f.events); err != nil {
				t.Fatalf("Enqueue active: %v", err)
			}
			waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
			if err := enqGroup(t, f.d, 1, 2, pri, 0, f.events); err != nil {
				t.Fatalf("Enqueue second: %v", err)
			}
			expectNoEvents(t, f.events, 30*time.Millisecond)
			for _, id := range []types.MessageID{1, 2} {
				releaseGate(t, gate)
				if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != id {
					t.Fatalf("want begin %d, got %+v", id, ev)
				}
				if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != id {
					t.Fatalf("want end %d, got %+v", id, ev)
				}
			}
		})
	}
}

func TestEqualPriorityDoesNotDisplaceHigherLane(t *testing.T) {
	f, gate := newGatedFixture(t, Config{QueueSize: 8})
	defer f.shutdown(t)
	if err := enqGroup(t, f.d, 1, 1, types.PriorityMessage, 0, f.events); err != nil {
		t.Fatalf("Enqueue active MESSAGE: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
	if err := enqGroup(t, f.d, 1, 2, types.PriorityText, 0, f.events); err != nil {
		t.Fatalf("Enqueue TEXT: %v", err)
	}
	expectNoEvents(t, f.events, 30*time.Millisecond)
	for _, id := range []types.MessageID{1, 2} {
		releaseGate(t, gate)
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != id {
			t.Fatalf("want begin %d, got %+v", id, ev)
		}
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != id {
			t.Fatalf("want end %d, got %+v", id, ev)
		}
	}
}

// orderedSink records the 225 admission callback and lifecycle events in one
// mutex-protected sequence.
type orderedSink struct {
	mu  sync.Mutex
	log []string
}

func (s *orderedSink) add(x string) {
	s.mu.Lock()
	s.log = append(s.log, x)
	s.mu.Unlock()
}
func (s *orderedSink) admitted(id types.MessageID) { s.add("225:" + fmt.Sprint(id)) }
func (s *orderedSink) OnBegin(id types.MessageID)  { s.add("begin:" + fmt.Sprint(id)) }
func (s *orderedSink) OnEnd(id types.MessageID)    { s.add("end:" + fmt.Sprint(id)) }
func (s *orderedSink) OnCancel(id types.MessageID) { s.add("cancel:" + fmt.Sprint(id)) }
func (s *orderedSink) OnIndexMark(id types.MessageID, _ string) {
	s.add("mark:" + fmt.Sprint(id))
}
func (s *orderedSink) OnError(id types.MessageID, _ error) { s.add("error:" + fmt.Sprint(id)) }

func (s *orderedSink) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

func TestNotificationImmediateCancelWhileNonNotificationActive(t *testing.T) {
	for _, activePri := range []types.Priority{
		types.PriorityMessage,
		types.PriorityText,
		types.PriorityProgress,
	} {
		activePri := activePri
		t.Run(activePri.String(), func(t *testing.T) {
			f, gate := newGatedFixture(t, Config{QueueSize: 8})
			defer f.shutdown(t)
			sink := &orderedSink{}

			// Active request carries a block gid: block membership must not
			// protect the incoming notification.
			req := makeReq(1, 1, activePri, f.events)
			req.GroupID = 7
			if err := f.d.Enqueue(context.Background(), req); err != nil {
				t.Fatalf("Enqueue active: %v", err)
			}
			waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })

			for _, id := range []types.MessageID{2, 3} {
				nreq := makeReq(1, id, types.PriorityNotification, sink)
				nreq.GroupID = 99
				if err := f.d.Enqueue(context.Background(), nreq, func() { sink.admitted(id) }); err != nil {
					t.Fatalf("Enqueue notification %d: %v", id, err)
				}
			}
			log := sink.snapshot()
			for _, id := range []types.MessageID{2, 3} {
				admit := fmt.Sprintf("225:%d", id)
				cancel := fmt.Sprintf("cancel:%d", id)
				ai, ci := -1, -1
				for i, entry := range log {
					if entry == admit {
						ai = i
					}
					if entry == cancel {
						ci = i
					}
				}
				if ai < 0 || ci < 0 || ai >= ci {
					t.Fatalf("msg %d log=%v: want 225 before cancel", id, log)
				}
				if n := countString(log, cancel); n != 1 {
					t.Fatalf("msg %d cancel count=%d want 1 (log=%v)", id, n, log)
				}
			}
			expectNoEvents(t, f.events, 40*time.Millisecond)
			if got := f.client.SynthCount(); got != 1 {
				t.Fatalf("notification reached Synthesize: synthCount=%d want 1 (log=%v)", got, log)
			}

			releaseGate(t, gate)
			if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 1 {
				t.Fatalf("want active begin 1, got %+v", ev)
			}
			if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 1 {
				t.Fatalf("want active end 1, got %+v", ev)
			}
			// The notifications never run after the active completes.
			expectNoEvents(t, f.events, 40*time.Millisecond)
		})
	}
}

func countString(ss []string, want string) int {
	n := 0
	for _, s := range ss {
		if s == want {
			n++
		}
	}
	return n
}

func TestNotificationImmediateCancelNeedsNoQueueCapacity(t *testing.T) {
	f, gate := newGatedFixture(t, Config{QueueSize: 1})
	defer f.shutdown(t)
	sink := &orderedSink{}

	if err := enqGroup(t, f.d, 1, 1, types.PriorityMessage, 0, f.events); err != nil {
		t.Fatalf("Enqueue active: %v", err)
	}
	waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
	if err := enqGroup(t, f.d, 1, 2, types.PriorityMessage, 0, f.events); err != nil {
		t.Fatalf("Enqueue pending: %v", err)
	}

	req := makeReq(1, 3, types.PriorityNotification, sink)
	if err := f.d.Enqueue(context.Background(), req, func() { sink.admitted(3) }); err != nil {
		t.Fatalf("notification should be admitted even when queue is full: %v", err)
	}
	log := sink.snapshot()
	if countString(log, "225:3") != 1 || countString(log, "cancel:3") != 1 {
		t.Fatalf("notification log=%v want 225:3 and cancel:3", log)
	}
	if countString(log, "cancel:2") != 0 || countString(log, "cancel:1") != 0 {
		t.Fatalf("existing requests affected: log=%v", log)
	}

	// Existing pending MESSAGE 2 survives and runs after active 1.
	for _, id := range []types.MessageID{1, 2} {
		releaseGate(t, gate)
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != id {
			t.Fatalf("want begin %d, got %+v", id, ev)
		}
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != id {
			t.Fatalf("want end %d, got %+v", id, ev)
		}
	}
	expectNoEvents(t, f.events, 40*time.Millisecond)
}

func TestNotificationImmediateCancelClearsPendingNotifications(t *testing.T) {
	f, gate := newGatedFixture(t, Config{QueueSize: 8})
	defer f.shutdown(t)
	f.d.PauseClient(1)

	if err := enqGroup(t, f.d, 1, 1, types.PriorityMessage, 0, f.events); err != nil {
		t.Fatalf("Enqueue MESSAGE: %v", err)
	}
	// While nothing is active, same-gid block notifications queue together.
	if err := enqGroup(t, f.d, 1, 2, types.PriorityNotification, 5, f.events); err != nil {
		t.Fatalf("Enqueue notification 2: %v", err)
	}
	if err := enqGroup(t, f.d, 1, 3, types.PriorityNotification, 5, f.events); err != nil {
		t.Fatalf("Enqueue notification 3: %v", err)
	}
	expectNoEvents(t, f.events, 30*time.Millisecond)

	// Resume: MESSAGE 1 (higher lane) becomes active while notifications 2/3
	// remain pending.
	f.d.ResumeClient(1)
	waitFor(t, 2*time.Second, func() bool { return f.client.SynthCount() == 1 })

	// Incoming notification 4 while active MESSAGE is non-NOTIFICATION:
	// itself and both pending notifications are canceled; active untouched.
	if err := enqGroup(t, f.d, 1, 4, types.PriorityNotification, 0, f.events); err != nil {
		t.Fatalf("Enqueue incoming notification 4: %v", err)
	}
	got := cancelCounts(t, f.events, 3, 2*time.Second)
	for _, id := range []types.MessageID{2, 3, 4} {
		if got[id] != 1 {
			t.Fatalf("msg %d cancel count=%d want 1 (all=%v)", id, got[id], got)
		}
	}
	if got[1] != 0 {
		t.Fatalf("active MESSAGE was cancelled: %v", got)
	}

	releaseGate(t, gate)
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 1 {
		t.Fatalf("want begin 1, got %+v", ev)
	}
	if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 1 {
		t.Fatalf("want end 1, got %+v", ev)
	}
	expectNoEvents(t, f.events, 40*time.Millisecond)
}

func TestQueueFullEqualPriorityVictimsAndNoVictims(t *testing.T) {
	t.Run("full_queue_admits_with_victims", func(t *testing.T) {
		f, gate := newGatedFixture(t, Config{QueueSize: 2})
		defer f.shutdown(t)

		if err := enqGroup(t, f.d, 1, 1, types.PriorityMessage, 0, f.events); err != nil {
			t.Fatalf("Enqueue active: %v", err)
		}
		waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
		// Fill the queue with two same-gid block members.
		if err := enqGroup(t, f.d, 1, 2, types.PriorityText, 1, f.events); err != nil {
			t.Fatalf("Enqueue member 2: %v", err)
		}
		if err := enqGroup(t, f.d, 1, 3, types.PriorityText, 1, f.events); err != nil {
			t.Fatalf("Enqueue member 3: %v", err)
		}
		// Another block evicts both pending victims and is admitted on a full queue.
		if err := enqGroup(t, f.d, 1, 4, types.PriorityText, 2, f.events); err != nil {
			t.Fatalf("Enqueue member 4 on full queue: %v", err)
		}
		got := cancelCounts(t, f.events, 2, 2*time.Second)
		if got[2] != 1 || got[3] != 1 || got[4] != 0 {
			t.Fatalf("cancel counts=%v want 2,3 once and 4 zero", got)
		}
		// Fill again with two gid-2 members, then standalone TEXT replaces both.
		if err := enqGroup(t, f.d, 1, 5, types.PriorityText, 2, f.events); err != nil {
			t.Fatalf("Enqueue member 5: %v", err)
		}
		if err := enqGroup(t, f.d, 1, 6, types.PriorityText, 0, f.events); err != nil {
			t.Fatalf("Enqueue standalone 6 on full queue: %v", err)
		}
		got = cancelCounts(t, f.events, 2, 2*time.Second)
		if got[4] != 1 || got[5] != 1 || got[6] != 0 {
			t.Fatalf("cancel counts=%v want 4,5 once and 6 zero", got)
		}

		releaseGate(t, gate)
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 1 {
			t.Fatalf("want begin 1, got %+v", ev)
		}
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 1 {
			t.Fatalf("want end 1, got %+v", ev)
		}
		releaseGate(t, gate)
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != 6 {
			t.Fatalf("want begin 6, got %+v", ev)
		}
		if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != 6 {
			t.Fatalf("want end 6, got %+v", ev)
		}
	})

	t.Run("full_queue_no_victims_returns_queue_full", func(t *testing.T) {
		f, gate := newGatedFixture(t, Config{QueueSize: 2})
		defer f.shutdown(t)

		if err := enqGroup(t, f.d, 1, 1, types.PriorityMessage, 0, f.events); err != nil {
			t.Fatalf("Enqueue active: %v", err)
		}
		waitFor(t, time.Second, func() bool { return f.client.SynthCount() == 1 })
		if err := enqGroup(t, f.d, 1, 2, types.PriorityText, 3, f.events); err != nil {
			t.Fatalf("Enqueue member 2: %v", err)
		}
		if err := enqGroup(t, f.d, 1, 3, types.PriorityText, 3, f.events); err != nil {
			t.Fatalf("Enqueue member 3: %v", err)
		}
		var admitted atomic.Bool
		req := makeReq(1, 4, types.PriorityText, f.events)
		req.GroupID = 3 // same gid: no pending victims
		err := f.d.Enqueue(context.Background(), req, func() { admitted.Store(true) })
		if !errors.Is(err, ErrQueueFull) {
			t.Fatalf("Enqueue err=%v want ErrQueueFull", err)
		}
		if admitted.Load() {
			t.Fatal("admission callback ran for rejected request")
		}
		expectNoEvents(t, f.events, 40*time.Millisecond)

		for _, id := range []types.MessageID{1, 2, 3} {
			releaseGate(t, gate)
			if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "begin" || ev.MessageID != id {
				t.Fatalf("want begin %d, got %+v", id, ev)
			}
			if ev := mustEvent(t, f.events, 2*time.Second); ev.Kind != "end" || ev.MessageID != id {
				t.Fatalf("want end %d, got %+v", id, ev)
			}
		}
	})
}

func TestEqualPriorityPreemptionOfPausedActive(t *testing.T) {
	client, gate := gatedChunks(chunkWithByte(0x11, 4), chunkWithByte(0x22, 4))
	sink := newPauseSink()
	d, _ := newPauseTestDispatcher(t, sink, client, Config{})
	rec := newPauseEventRecorder()

	if err := enqueuePause(t, d, Request{
		ClientID: 1, MessageID: 1, Priority: types.PriorityText, Events: rec,
	}); err != nil {
		t.Fatalf("Enqueue active: %v", err)
	}
	gate <- struct{}{}
	waitFor(t, 3*time.Second, func() bool {
		_, writes, _, _, _, _, _, _ := sink.snapshot()
		return writes == 1
	})
	rec.waitKind(t, 1, "begin")

	d.PauseClient(1)
	rec.waitKind(t, 1, "pause")
	waitFor(t, 3*time.Second, func() bool {
		_, _, _, _, _, _, _, paused := sink.snapshot()
		return paused
	})

	// Admission-time equal-priority eviction is evaluated regardless of the
	// client's pause gate: standalone TEXT 2 evicts paused active TEXT 1, while
	// TEXT 2 itself waits for RESUME.
	if err := enqueuePause(t, d, Request{
		ClientID: 1, MessageID: 2, Priority: types.PriorityText, Events: rec,
	}); err != nil {
		t.Fatalf("Enqueue replacement: %v", err)
	}
	rec.waitTerminal(t, 1)
	if got, want := rec.kindsFor(1), []string{"begin", "pause", "cancel"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("preempted paused events = %v, want %v (no 705)", got, want)
	}
	time.Sleep(50 * time.Millisecond)
	if got := rec.kindsFor(2); len(got) != 0 {
		t.Fatalf("replacement started while paused: events=%v", got)
	}
	if got := client.SynthCount(); got != 1 {
		t.Fatalf("SynthCount while paused=%d want 1", got)
	}
	if paused, _ := d.pauseState(1); !paused {
		t.Fatal("preemption must not clear the client's pause gate")
	}
	ops, writes, _, _, cancelCalls, _, _, paused := sink.snapshot()
	if writes != 1 || cancelCalls < 1 || paused {
		t.Fatalf("sink writes=%d cancelCalls=%d paused=%v ops=%v; want writes=1 cancel>=1 paused=false", writes, cancelCalls, paused, ops)
	}
	for _, op := range ops {
		if op == "resume" {
			t.Fatalf("paused preemption emitted sink resume: %v", ops)
		}
	}

	d.ResumeClient(1)
	gate <- struct{}{}
	rec.waitKind(t, 2, "begin")
	gate <- struct{}{}
	rec.waitTerminal(t, 2)
	if got, want := rec.kindsFor(2), []string{"begin", "end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("replacement events = %v, want %v", got, want)
	}
}

// terminalTrackingSink verifies the wire invariants under concurrent block
// traffic: the admission callback (225) precedes any event, and every admitted
// message receives exactly one terminal event.
type terminalTrackingSink struct {
	mu         sync.Mutex
	admitted   map[types.MessageID]bool
	begins     map[types.MessageID]int
	terminals  map[types.MessageID]int
	violations []string
}

func newTerminalTrackingSink() *terminalTrackingSink {
	return &terminalTrackingSink{
		admitted:  map[types.MessageID]bool{},
		begins:    map[types.MessageID]int{},
		terminals: map[types.MessageID]int{},
	}
}

func (s *terminalTrackingSink) admit(id types.MessageID) {
	s.mu.Lock()
	s.admitted[id] = true
	s.mu.Unlock()
}

func (s *terminalTrackingSink) note(id types.MessageID, kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.admitted[id] {
		s.violations = append(s.violations, fmt.Sprintf("%s for msg %d before admission callback", kind, id))
	}
	switch kind {
	case "begin":
		s.begins[id]++
		if s.begins[id] > 1 {
			s.violations = append(s.violations, fmt.Sprintf("duplicate begin for msg %d", id))
		}
	case "end", "cancel", "error":
		s.terminals[id]++
		if s.terminals[id] > 1 {
			s.violations = append(s.violations, fmt.Sprintf("duplicate terminal for msg %d", id))
		}
	}
}

func (s *terminalTrackingSink) OnBegin(id types.MessageID)  { s.note(id, "begin") }
func (s *terminalTrackingSink) OnEnd(id types.MessageID)    { s.note(id, "end") }
func (s *terminalTrackingSink) OnCancel(id types.MessageID) { s.note(id, "cancel") }
func (s *terminalTrackingSink) OnIndexMark(types.MessageID, string) {
}
func (s *terminalTrackingSink) OnError(id types.MessageID, _ error) { s.note(id, "error") }

func (s *terminalTrackingSink) snapshot() (admitted, terminals map[types.MessageID]int, violations []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	admitted = make(map[types.MessageID]int, len(s.admitted))
	for id, ok := range s.admitted {
		if ok {
			admitted[id] = 1
		}
	}
	terminals = make(map[types.MessageID]int, len(s.terminals))
	for id, n := range s.terminals {
		terminals[id] = n
	}
	return admitted, terminals, append([]string(nil), s.violations...)
}

func TestBlockPreemptionRaceExactlyOneTerminalAnd225First(t *testing.T) {
	client := &FakeSynthClient{
		Chunks:        dispatchtest.SilenceChunks(1, 2),
		PerChunkDelay: 50 * time.Microsecond,
	}
	f := newFixtureWithClient(t, client, Config{QueueSize: 16})
	sink := newTerminalTrackingSink()

	const goroutines = 8
	const perG = 40
	var wg sync.WaitGroup
	accepted := make(map[types.MessageID]bool)
	var mu sync.Mutex
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				id := types.MessageID(g*1000 + i + 1)
				var pri types.Priority
				var gid uint64
				switch i % 4 {
				case 0:
					pri, gid = types.PriorityText, 0
				case 1:
					pri, gid = types.PriorityText, uint64(g%3+1)
				case 2:
					pri, gid = types.PriorityNotification, uint64(g%2+1)
				default:
					pri, gid = types.PriorityMessage, 0
				}
				req := makeReq(1, id, pri, sink)
				req.GroupID = gid
				err := f.d.Enqueue(context.Background(), req, func() { sink.admit(id) })
				switch {
				case err == nil:
					mu.Lock()
					accepted[id] = true
					mu.Unlock()
				case errors.Is(err, ErrQueueFull):
				default:
					t.Errorf("Enqueue %d: %v", id, err)
				}
			}
		}(g)
	}
	wg.Wait()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		admitted, terminals, violations := sink.snapshot()
		if len(violations) > 0 {
			t.Fatalf("event invariant violations: %v", violations)
		}
		done := true
		for id := range accepted {
			if terminals[id] != 1 {
				done = false
				break
			}
			if admitted[id] != 1 {
				done = false
				break
			}
		}
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	admitted, terminals, violations := sink.snapshot()
	if len(violations) > 0 {
		t.Fatalf("event invariant violations: %v", violations)
	}
	if len(accepted) == 0 {
		t.Fatal("no accepted requests")
	}
	for id := range accepted {
		if admitted[id] != 1 {
			t.Fatalf("accepted msg %d missing admission callback", id)
		}
		if terminals[id] != 1 {
			t.Fatalf("accepted msg %d terminal count=%d want 1", id, terminals[id])
		}
	}
	for id := range terminals {
		if !accepted[id] {
			t.Fatalf("rejected msg %d received an event", id)
		}
	}
	f.shutdown(t)
}
