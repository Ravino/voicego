package dispatch

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/metrics"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// eventSinkHandle is a fake sink implementing the optional EventSource
// extension. Every device call is recorded with its handle label so tests can
// assert no overlap, exact close-once, and no residual Cancel on a broken
// handle.
type eventSinkHandle struct {
	label  string
	events chan apisink.Event
	log    *eventLog
}

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(ev string) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	l.mu.Unlock()
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *eventLog) indexOf(ev string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, e := range l.events {
		if e == ev {
			return i
		}
	}
	return -1
}

func (l *eventLog) count(ev string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.events {
		if e == ev {
			n++
		}
	}
	return n
}

func newEventSinkHandle(label string, log *eventLog, events chan apisink.Event) *eventSinkHandle {
	return &eventSinkHandle{label: label, events: events, log: log}
}

func (h *eventSinkHandle) Info() apisink.Info {
	return apisink.Info{Name: "rec", Caps: apisink.Caps{EventSource: true}}
}
func (h *eventSinkHandle) SupportsStreamConfigurable() bool { return false }
func (h *eventSinkHandle) Open(context.Context, apisink.Config) error {
	h.log.add("open-" + h.label)
	return nil
}
func (h *eventSinkHandle) Write(ctx context.Context, _ apisink.AudioChunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.log.add("write-" + h.label)
	return nil
}
func (h *eventSinkHandle) Drain(context.Context) error {
	h.log.add("drain-" + h.label)
	return nil
}
func (h *eventSinkHandle) Cancel(context.Context) error {
	h.log.add("cancel-" + h.label)
	return nil
}
func (h *eventSinkHandle) Close() error {
	h.log.add("close-" + h.label)
	return nil
}
func (h *eventSinkHandle) Events() <-chan apisink.Event { return h.events }

var _ apisink.Plugin = (*eventSinkHandle)(nil)
var _ apisink.EventSource = (*eventSinkHandle)(nil)

func scrapeRegistry(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	var b bytes.Buffer
	if err := reg.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	return b.String()
}

func eventChunk() apisink.AudioChunk {
	return apisink.AudioChunk{PCM: []byte{1, 2}, Format: pcm22050}
}

func waitClosed(t *testing.T, ch <-chan struct{}, within time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(within):
		t.Fatalf("%s did not happen within %s", what, within)
	}
}

// acquireAsync starts an arbiter Acquire in a goroutine.
type acquireResult struct {
	lease Lease
	err   error
}

func acquireAsync(ctx context.Context, arb OutputArbiter, req LeaseRequest) <-chan acquireResult {
	ch := make(chan acquireResult, 1)
	go func() {
		l, err := arb.Acquire(ctx, req)
		ch <- acquireResult{lease: l, err: err}
	}()
	return ch
}

// TestEventSourceDeviceLostActiveErrorQueuedReopen: an asynchronous
// EventDeviceLost on the live handle fails the active lease, revokes it without
// calling Cancel on the broken backend, closes the old handle exactly once and
// reopens a fresh handle for the queued waiter with no handle overlap.
func TestEventSourceDeviceLostActiveErrorQueuedReopen(t *testing.T) {
	reg := metrics.New()
	log := &eventLog{}
	ch1 := make(chan apisink.Event, 4)
	ch2 := make(chan apisink.Event, 4)
	h1 := newEventSinkHandle("h1", log, ch1)
	h2 := newEventSinkHandle("h2", log, ch2)
	opens := 0
	factory := func() apisink.Plugin {
		opens++
		if opens == 1 {
			return h2
		}
		return nil
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{}, h1, factory, Config{Metrics: reg})
	arb := d.arbiters["rec"]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lease1, err := arb.Acquire(ctx, LeaseRequest{ClientID: 1, MessageID: 1, Priority: types.PriorityImportant, Format: pcm22050})
	if err != nil {
		t.Fatalf("acquire lease1: %v", err)
	}
	if err := lease1.Write(ctx, eventChunk()); err != nil {
		t.Fatalf("lease1 write: %v", err)
	}

	queued := acquireAsync(ctx, arb, LeaseRequest{ClientID: 2, MessageID: 2, Priority: types.PriorityText, Format: pcm22050})
	waitFor(t, 2*time.Second, func() bool { return arb.waitersCount() == 1 })

	// Inject the device-lost event on the active handle.
	ch1 <- apisink.Event{Kind: apisink.EventDeviceLost, Reason: "unplugged"}
	waitClosed(t, lease1.Preempted(), 250*time.Millisecond, "active lease preemption on device loss")

	// The active lease must now fail its next write without touching the dead
	// backend.
	if err := lease1.Write(ctx, eventChunk()); err == nil {
		t.Fatal("Write on revoked lease after device loss succeeded, want error")
	}
	if got := log.count("write-h1"); got != 1 {
		t.Errorf("writes on broken handle = %d, want 1 (no write after loss)", got)
	}

	// The queued waiter is granted a lease on the reopened handle h2.
	var res acquireResult
	select {
	case res = <-queued:
	case <-time.After(3 * time.Second):
		t.Fatal("queued waiter was not granted a lease on the reopened handle")
	}
	if res.err != nil {
		t.Fatalf("queued acquire: %v", res.err)
	}
	lease2 := res.lease
	if err := lease2.Write(ctx, eventChunk()); err != nil {
		t.Fatalf("lease2 write on reopened handle: %v", err)
	}
	if err := lease2.Drain(ctx); err != nil {
		t.Fatalf("lease2 drain: %v", err)
	}
	lease2.Release()
	lease1.Release()

	if got := log.count("open-h1"); got != 1 {
		t.Errorf("h1 opens = %d, want 1", got)
	}
	if got := log.count("open-h2"); got != 1 {
		t.Errorf("h2 opens = %d, want 1", got)
	}
	if got := log.count("close-h1"); got != 1 {
		t.Errorf("h1 closes = %d, want 1", got)
	}
	if got := log.count("cancel-h1"); got != 0 {
		t.Errorf("residual Cancel on broken h1 = %d, want 0", got)
	}
	if got := log.count("write-h2"); got != 1 {
		t.Errorf("h2 writes = %d, want 1", got)
	}
	closeIdx := log.indexOf("close-h1")
	openIdx := log.indexOf("open-h2")
	if closeIdx < 0 || openIdx < 0 || closeIdx > openIdx {
		t.Errorf("handle order = %v, want close-h1 before open-h2", log.snapshot())
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	if err := shutdownDispatcher(d, shutCtx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if got := log.count("close-h2"); got != 1 {
		t.Errorf("h2 closes after shutdown = %d, want 1", got)
	}
	if got := log.count("close-h1"); got != 1 {
		t.Errorf("h1 closes after shutdown = %d, want still 1", got)
	}
	text := scrapeRegistry(t, reg)
	if !strings.Contains(text, `voicegod_sink_device_loss_total{module="rec",kind="lost"} 1`) {
		t.Errorf("metrics missing device-loss lost counter:\n%s", text)
	}
}

// TestEventSourceDeviceResetMetric: a reset event counts under kind="reset",
// forces a reopen for the next lease and records the sample rate in the log
// cause (observable through the reopen).
func TestEventSourceDeviceResetMetric(t *testing.T) {
	reg := metrics.New()
	log := &eventLog{}
	ch1 := make(chan apisink.Event, 4)
	ch2 := make(chan apisink.Event, 4)
	h1 := newEventSinkHandle("h1", log, ch1)
	h2 := newEventSinkHandle("h2", log, ch2)
	opened := 0
	factory := func() apisink.Plugin {
		opened++
		if opened == 1 {
			return h2
		}
		return nil
	}
	d := newTestDispatcher(t, map[string]*FakeSynthClient{}, h1, factory, Config{Metrics: reg})
	arb := d.arbiters["rec"]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lease1, err := arb.Acquire(ctx, LeaseRequest{ClientID: 1, MessageID: 1, Priority: types.PriorityImportant, Format: pcm22050})
	if err != nil {
		t.Fatalf("acquire lease1: %v", err)
	}
	ch1 <- apisink.Event{Kind: apisink.EventDeviceReset, Reason: "rate reset", SampleRate: 48000}
	waitClosed(t, lease1.Preempted(), 250*time.Millisecond, "preemption on reset")
	lease1.Release()
	waitFor(t, 2*time.Second, func() bool { return log.count("close-h1") == 1 })

	lease2, err := arb.Acquire(ctx, LeaseRequest{ClientID: 2, MessageID: 2, Priority: types.PriorityText, Format: pcm22050})
	if err != nil {
		t.Fatalf("acquire lease2 after reset: %v", err)
	}
	if err := lease2.Write(ctx, eventChunk()); err != nil {
		t.Fatalf("lease2 write: %v", err)
	}
	lease2.Release()
	waitFor(t, 2*time.Second, func() bool { return log.count("open-h2") == 1 })
	if got := log.count("cancel-h1"); got != 0 {
		t.Errorf("Cancel on reset handle = %d, want 0", got)
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	if err := shutdownDispatcher(d, shutCtx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	text := scrapeRegistry(t, reg)
	if !strings.Contains(text, `voicegod_sink_device_loss_total{module="rec",kind="reset"} 1`) {
		t.Errorf("metrics missing device-loss reset counter:\n%s", text)
	}
}

// TestEventSourceClosedChannelNoFalseLoss: closing the sink's Events channel
// while idle must disable the arm without treating it as device loss: the next
// lease reuses the same handle.
func TestEventSourceClosedChannelNoFalseLoss(t *testing.T) {
	reg := metrics.New()
	log := &eventLog{}
	ch := make(chan apisink.Event)
	h := newEventSinkHandle("h1", log, ch)
	d := newTestDispatcher(t, map[string]*FakeSynthClient{}, h, nil, Config{Metrics: reg})
	arb := d.arbiters["rec"]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lease1, err := arb.Acquire(ctx, LeaseRequest{ClientID: 1, MessageID: 1, Priority: types.PriorityText, Format: pcm22050})
	if err != nil {
		t.Fatalf("acquire lease1: %v", err)
	}
	if err := lease1.Drain(ctx); err != nil {
		t.Fatalf("drain lease1: %v", err)
	}
	lease1.Release()

	// Close the event channel while the handle is idle.
	close(ch)
	// Give the control loop an opportunity to observe the closed arm; even if
	// not observed yet, the read must disable it without busy looping.
	time.Sleep(20 * time.Millisecond)

	lease2, err := arb.Acquire(ctx, LeaseRequest{ClientID: 2, MessageID: 2, Priority: types.PriorityText, Format: pcm22050})
	if err != nil {
		t.Fatalf("acquire lease2 after channel close: %v", err)
	}
	if err := lease2.Write(ctx, eventChunk()); err != nil {
		t.Fatalf("lease2 write: %v", err)
	}
	lease2.Release()
	if got := log.count("open-h1"); got != 1 {
		t.Errorf("h1 opens = %d, want 1 (closed event channel is not device loss)", got)
	}
	if got := log.count("close-h1"); got != 0 {
		t.Errorf("h1 closed prematurely on channel close: %d", got)
	}
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	if err := shutdownDispatcher(d, shutCtx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if got := log.count("close-h1"); got != 1 {
		t.Errorf("h1 closes after shutdown = %d, want 1", got)
	}
	text := scrapeRegistry(t, reg)
	if strings.Contains(text, "voicegod_sink_device_loss_total{") {
		t.Errorf("closed channel recorded a device loss:\n%s", text)
	}
}

// TestEventSourceUnknownEventIgnored: an EventUnknown/unknown kind is ignored
// (no device-loss metric, handle stays live).
func TestEventSourceUnknownEventIgnored(t *testing.T) {
	reg := metrics.New()
	log := &eventLog{}
	ch := make(chan apisink.Event, 4)
	h := newEventSinkHandle("h1", log, ch)
	d := newTestDispatcher(t, map[string]*FakeSynthClient{}, h, nil, Config{Metrics: reg})
	arb := d.arbiters["rec"]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, err := arb.Acquire(ctx, LeaseRequest{ClientID: 1, MessageID: 1, Priority: types.PriorityText, Format: pcm22050})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	ch <- apisink.Event{Kind: apisink.EventUnknown, Reason: "zero"}
	ch <- apisink.Event{Kind: apisink.EventKind(99), Reason: "future"}
	time.Sleep(20 * time.Millisecond)
	if err := lease.Write(ctx, eventChunk()); err != nil {
		t.Fatalf("write after unknown events: %v", err)
	}
	lease.Release()
	if got := log.count("close-h1"); got != 0 {
		t.Errorf("handle closed on unknown event: %d", got)
	}
	if err := shutdownDispatcher(d, ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if got := log.count("close-h1"); got != 1 {
		t.Errorf("h1 closes after shutdown = %d, want 1", got)
	}
	if text := scrapeRegistry(t, reg); strings.Contains(text, "voicegod_sink_device_loss_total{") {
		t.Errorf("unknown event recorded as device loss:\n%s", text)
	}
}

// TestEventSourceBufferedUnreadEventOnClose: closing while a buffered device
// event is unread must still complete bounded and close the handle exactly
// once.
func TestEventSourceBufferedUnreadEventOnClose(t *testing.T) {
	log := &eventLog{}
	ch := make(chan apisink.Event, 4)
	h := newEventSinkHandle("h1", log, ch)
	d := newTestDispatcher(t, map[string]*FakeSynthClient{}, h, nil, Config{})
	arb := d.arbiters["rec"]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, err := arb.Acquire(ctx, LeaseRequest{ClientID: 1, MessageID: 1, Priority: types.PriorityText, Format: pcm22050})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := lease.Write(ctx, eventChunk()); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := lease.Drain(ctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	lease.Release()

	ch <- apisink.Event{Kind: apisink.EventDeviceLost, Reason: "unplugged"}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer closeCancel()
	start := time.Now()
	if err := d.CloseSinks(closeCtx); err != nil {
		t.Fatalf("CloseSinks with unread event: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("CloseSinks took %s, want bounded", elapsed)
	}
	if got := log.count("close-h1"); got != 1 {
		t.Errorf("h1 closes = %d, want 1", got)
	}
	// Closing again is a no-op.
	if err := d.CloseSinks(closeCtx); err != nil {
		t.Fatalf("second CloseSinks: %v", err)
	}
	if got := log.count("close-h1"); got != 1 {
		t.Errorf("h1 closes after second CloseSinks = %d, want 1", got)
	}
	// Subsequent acquire returns ErrShutdown.
	_, err = arb.Acquire(ctx, LeaseRequest{ClientID: 2, MessageID: 2, Priority: types.PriorityText, Format: pcm22050})
	if !errors.Is(err, ErrShutdown) {
		t.Errorf("Acquire after CloseSinks = %v, want ErrShutdown", err)
	}
}
