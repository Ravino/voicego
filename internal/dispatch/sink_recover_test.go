package dispatch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

// device models the audio device behind a family of fake sinks: it can be made
// unavailable (open fails) or lost (live handles fail on Write), the way a
// PipeWire restart or a missing/busy device behaves.
type device struct {
	mu       sync.Mutex
	openErr  error         // returned by Open while set
	failOpen int           // fail this many more Opens, then succeed
	hold     chan struct{} // when non-nil, Open blocks until it is closed
	lostGen  int           // handles opened before this generation fail Write
	gen      int           // generation of the most recent successful open

	opens, openFails, closes atomic.Int32
	writes                   atomic.Int32
}

func (d *device) lose() {
	d.mu.Lock()
	d.lostGen = d.gen + 1
	d.mu.Unlock()
}

// newSink is the SinkFactory: every call returns a fresh single-use handle.
func (d *device) newSink() *deviceSink { return &deviceSink{dev: d} }

type deviceSink struct {
	dev    *device
	gen    int
	opened bool
}

func (s *deviceSink) Info() apisink.Info               { return apisink.Info{Name: testSinkName} }
func (s *deviceSink) SupportsStreamConfigurable() bool { return true }

func (s *deviceSink) Open(ctx context.Context, _ apisink.Config) error {
	d := s.dev
	d.mu.Lock()
	hold := d.hold
	d.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			d.openFails.Add(1)
			return ctx.Err()
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failOpen > 0 {
		d.failOpen--
		d.openFails.Add(1)
		return errors.New("device busy")
	}
	if d.openErr != nil {
		d.openFails.Add(1)
		return d.openErr
	}
	d.gen++
	s.gen = d.gen
	s.opened = true
	d.opens.Add(1)
	return nil
}

func (s *deviceSink) Write(ctx context.Context, _ apisink.AudioChunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.dev.mu.Lock()
	lost := s.gen < s.dev.lostGen
	s.dev.mu.Unlock()
	if lost {
		return errors.New("device gone (ENODEV)")
	}
	s.dev.writes.Add(1)
	return nil
}
func (s *deviceSink) Drain(ctx context.Context) error { return s.Write(ctx, apisink.AudioChunk{}) }
func (s *deviceSink) Cancel(context.Context) error    { return nil }
func (s *deviceSink) Close() error {
	if s.opened {
		s.dev.closes.Add(1)
	}
	return nil
}

func newDeviceFixture(t *testing.T, dev *device) *fixture {
	t.Helper()
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 2)}
	f := newFixtureWithClient(t, client, Config{})
	d, err := New(f.router,
		map[string]apisink.Plugin{testSinkName: dev.newSink()},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{SinkFactory: func(string) (apisink.Plugin, error) { return dev.newSink(), nil }},
		dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.sinkCache.backoff = func(int) time.Duration { return 20 * time.Millisecond }
	f.d = d
	return f
}

// speakUntilEnd sends messages until one ends normally, returning its id and
// the number of attempts that were needed.
func speakUntilEnd(t *testing.T, f *fixture, firstID types.MessageID, within time.Duration) (types.MessageID, int) {
	t.Helper()
	deadline := time.Now().Add(within)
	for id, n := firstID, 1; ; id, n = id+1, n+1 {
		if err := f.d.Enqueue(t.Context(), makeReq(1, id, types.PriorityText, f.events)); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if terminalOf(t, f.events, id)[id] == "end" {
			return id, n
		}
		if time.Now().After(deadline) {
			t.Fatalf("no successful utterance within %s (%d attempts)", within, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// P0-3: an open failure must not be cached forever. The device is busy for the
// first opens; speech must start working once it frees up.
func TestSinkOpenFailureIsRetried(t *testing.T) {
	dev := &device{failOpen: 3}
	f := newDeviceFixture(t, dev)
	defer f.shutdown(t)

	_, attempts := speakUntilEnd(t, f, 1, 5*time.Second)
	if attempts < 2 {
		t.Fatalf("first SPEAK should have failed while the device was busy, attempts=%d", attempts)
	}
	if dev.openFails.Load() != 3 || dev.opens.Load() != 1 {
		t.Fatalf("openFails=%d opens=%d want 3 and 1", dev.openFails.Load(), dev.opens.Load())
	}
}

// P0-3: calls inside the backoff window fail fast instead of hammering the
// device with an Open per SPEAK.
func TestSinkOpenBackoffLimitsAttempts(t *testing.T) {
	dev := &device{openErr: errors.New("no such device")}
	f := newDeviceFixture(t, dev)
	f.d.sinkCache.backoff = func(int) time.Duration { return time.Hour }
	defer f.shutdown(t)

	for id := types.MessageID(1); id <= 5; id++ {
		if err := f.d.Enqueue(t.Context(), makeReq(1, id, types.PriorityText, f.events)); err != nil {
			t.Fatal(err)
		}
		if got := terminalOf(t, f.events, id)[id]; got != "error" {
			t.Fatalf("message %d terminal=%q want error", id, got)
		}
	}
	if got := dev.openFails.Load(); got != 1 {
		t.Fatalf("Open attempts=%d want 1 (later SPEAKs must fail fast inside the backoff window)", got)
	}
}

// P0-3: the Open must not run under the first request's context. A STOP while
// the very first open is in flight used to cancel the open and cache
// "context canceled" for the life of the process.
func TestSinkOpenSurvivesStopDuringFirstOpen(t *testing.T) {
	dev := &device{hold: make(chan struct{})}
	f := newDeviceFixture(t, dev)
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	// Wait until the worker is inside the sink open, then STOP.
	waitFor(t, 2*time.Second, func() bool {
		f.d.sinkCache.mu.Lock()
		defer f.d.sinkCache.mu.Unlock()
		e := f.d.sinkCache.entries[testSinkName]
		return e != nil && e.attempt != nil
	})
	f.d.CancelClient(1)
	if got := terminalOf(t, f.events, 1)[1]; got != "cancel" {
		t.Fatalf("stopped message terminal=%q want cancel", got)
	}

	close(dev.hold) // the device becomes available; the open must complete
	_, attempts := speakUntilEnd(t, f, 2, 5*time.Second)
	if attempts != 1 {
		t.Fatalf("SPEAK after STOP-during-open needed %d attempts, want 1 (open was poisoned)", attempts)
	}
	if dev.opens.Load() != 1 || dev.openFails.Load() != 0 {
		t.Fatalf("opens=%d openFails=%d want 1 and 0", dev.opens.Load(), dev.openFails.Load())
	}
}

// P0-4: after the device is lost (audio server restart) the broken handle is
// dropped and reopened, with backoff while the device is still down.
func TestSinkReopensAfterDeviceLoss(t *testing.T) {
	dev := &device{}
	f := newDeviceFixture(t, dev)
	defer f.shutdown(t)

	id, _ := speakUntilEnd(t, f, 1, 5*time.Second)
	if dev.opens.Load() != 1 {
		t.Fatalf("opens=%d want 1", dev.opens.Load())
	}

	dev.lose() // PipeWire restarts: live handles now fail
	dev.mu.Lock()
	dev.failOpen = 2 // ...and it is still down for the next two open attempts
	dev.mu.Unlock()

	if err := f.d.Enqueue(t.Context(), makeReq(1, id+1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	if got := terminalOf(t, f.events, id+1)[id+1]; got != "error" {
		t.Fatalf("SPEAK on the lost device terminal=%q want error", got)
	}

	if _, attempts := speakUntilEnd(t, f, id+2, 5*time.Second); attempts < 1 {
		t.Fatal("unreachable")
	}
	if dev.opens.Load() != 2 {
		t.Fatalf("opens=%d want 2 (initial + reopen)", dev.opens.Load())
	}
	if dev.openFails.Load() != 2 {
		t.Fatalf("openFails=%d want 2 (device down during backoff)", dev.openFails.Load())
	}
	waitFor(t, 2*time.Second, func() bool { return dev.closes.Load() == 1 })
}
