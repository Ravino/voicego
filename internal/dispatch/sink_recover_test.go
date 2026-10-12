package dispatch

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

// device models the audio device behind a family of fake sinks: it can be made
// unavailable (open fails) or lost (live handles fail on Write), the way a
// PipeWire restart or a missing/busy device behaves.
type device struct {
	mu         sync.Mutex
	openErr    error         // returned by Open while set
	failOpen   int           // fail this many more Opens, then succeed
	hold       chan struct{} // when non-nil, Open blocks until it is closed
	ignoreCtx  bool          // Open keeps blocking on hold even when its ctx is done (like ALSA)
	closeDelay time.Duration // Close takes this long

	closing atomic.Int32 // handles currently inside Close
	overlap atomic.Int32 // Opens that started while a Close was running
	lostGen int          // handles opened before this generation fail Write
	gen     int          // generation of the most recent successful open

	openCalls                atomic.Int32 // Open invocations, including hung ones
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
	opened atomic.Bool
}

func (s *deviceSink) Info() apisink.Info               { return apisink.Info{Name: testSinkName} }
func (s *deviceSink) SupportsStreamConfigurable() bool { return true }

func (s *deviceSink) Open(ctx context.Context, _ apisink.Config) error {
	d := s.dev
	d.openCalls.Add(1)
	d.mu.Lock()
	hold := d.hold
	d.mu.Unlock()
	if d.closing.Load() > 0 {
		d.overlap.Add(1)
	}
	if hold != nil {
		if d.ignoreCtx {
			<-hold
		} else {
			select {
			case <-hold:
			case <-ctx.Done():
				d.openFails.Add(1)
				return ctx.Err()
			}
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
	s.opened.Store(true)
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
	s.dev.closing.Add(1)
	defer s.dev.closing.Add(-1)
	time.Sleep(s.dev.closeDelay)
	if s.opened.Load() {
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

// An open failure must not be cached forever. The device is busy for the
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

// Calls inside the backoff window fail fast instead of hammering the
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

// The Open must not run under the first request's context. A STOP while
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

// After the device is lost (audio server restart) the broken handle is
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

// The attempt timeout is enforced by the cache even when the backend ignores
// the context passed to Open (the ALSA backend does): a hung Open must not
// leave SPEAKs waiting forever.
func TestSinkHungOpenTimesOut(t *testing.T) {
	dev := &device{hold: make(chan struct{}), ignoreCtx: true}
	f := newDeviceFixture(t, dev)
	f.d.sinkCache.openTimeout = 100 * time.Millisecond
	defer f.shutdown(t)
	defer func() {
		select {
		case <-dev.hold:
		default:
			close(dev.hold) // let the abandoned Open goroutine finish
		}
	}()

	start := time.Now()
	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	if got := terminalOf(t, f.events, 1)[1]; got != "error" {
		t.Fatalf("terminal=%q want error", got)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("hung Open took %s to fail, want about the 100ms attempt timeout", el)
	}
}

// After a device error the old handle must finish closing before the new open
// starts, so an exclusive device is not still busy.
func TestSinkReopenWaitsForOldHandleClose(t *testing.T) {
	dev := &device{closeDelay: 100 * time.Millisecond}
	f := newDeviceFixture(t, dev)
	defer f.shutdown(t)

	id, _ := speakUntilEnd(t, f, 1, 5*time.Second)
	dev.lose()
	if err := f.d.Enqueue(t.Context(), makeReq(1, id+1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	if got := terminalOf(t, f.events, id+1)[id+1]; got != "error" {
		t.Fatalf("terminal=%q want error", got)
	}
	speakUntilEnd(t, f, id+2, 5*time.Second)
	if dev.overlap.Load() != 0 {
		t.Fatalf("reopen started %d time(s) while the old handle was still closing", dev.overlap.Load())
	}
	if dev.opens.Load() != 2 {
		t.Fatalf("opens=%d want 2", dev.opens.Load())
	}
}

// rawSink keeps unsynchronised state, like the real ALSA plugin: Open writes
// it and Close reads it, so any overlap between an abandoned Open and a Close
// is a data race the detector reports.
type rawSink struct {
	hold    chan struct{}
	opened  *atomic.Int32
	closed  *atomic.Int32
	handle  int // plain field, deliberately unguarded
	started chan struct{}
}

func (s *rawSink) Info() apisink.Info                              { return apisink.Info{Name: testSinkName} }
func (s *rawSink) SupportsStreamConfigurable() bool                { return true }
func (s *rawSink) Write(context.Context, apisink.AudioChunk) error { return nil }
func (s *rawSink) Drain(context.Context) error                     { return nil }
func (s *rawSink) Cancel(context.Context) error                    { return nil }

func (s *rawSink) Open(context.Context, apisink.Config) error {
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-s.hold // ignores ctx, like the ALSA backend
	s.handle = 1
	s.opened.Add(1)
	return nil
}

func (s *rawSink) Close() error {
	_ = s.handle
	s.closed.Add(1)
	return nil
}

// After an Open timeout the abandoned Open still owns the instance: the cache
// must not close it concurrently (data race with Open, double close). The
// late-result path closes it exactly once after the Open finishes.
func TestSinkTimedOutOpenIsNotClosedConcurrently(t *testing.T) {
	var opened, closed atomic.Int32
	hold := make(chan struct{})
	started := make(chan struct{}, 1)
	mk := func() *rawSink {
		return &rawSink{hold: hold, opened: &opened, closed: &closed, started: started}
	}
	client := &FakeSynthClient{Chunks: dispatchtest.SilenceChunks(2, 2)}
	f := newFixtureWithClient(t, client, Config{})
	d, err := New(f.router,
		map[string]apisink.Plugin{testSinkName: mk()},
		map[string]apisink.Config{testSinkName: {Name: testSinkName}},
		Defaults{Engine: testEngineName, OutputModule: testSinkName},
		Config{SinkFactory: func(string) (apisink.Plugin, error) { return mk(), nil }},
		dispatchtest.DiscardLogger())
	if err != nil {
		t.Fatal(err)
	}
	d.sinkCache.openTimeout = 50 * time.Millisecond
	d.sinkCache.backoff = func(int) time.Duration { return time.Hour }
	f.d = d
	defer f.shutdown(t)

	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	if got := terminalOf(t, f.events, 1)[1]; got != "error" {
		t.Fatalf("terminal=%q want error (open timed out)", got)
	}
	time.Sleep(100 * time.Millisecond) // a wrongly-eager Close would run now
	close(hold)                        // the abandoned Open finishes
	waitFor(t, 2*time.Second, func() bool { return closed.Load() >= 1 })
	time.Sleep(50 * time.Millisecond)
	if opened.Load() != 1 || closed.Load() != 1 {
		t.Fatalf("opened=%d closed=%d want 1 and 1 (single close after the late Open)", opened.Load(), closed.Load())
	}
}

// While the device is down (Open hangs and ignores its context) a SPEAK fails
// after the open timeout, later SPEAKs fail immediately without piling up more
// Opens, and speech resumes once the device is back.
func TestSinkDeviceDownFailsFastThenRecovers(t *testing.T) {
	dev := &device{hold: make(chan struct{}), ignoreCtx: true}
	f := newDeviceFixture(t, dev)
	f.d.sinkCache.openTimeout = 150 * time.Millisecond
	defer f.shutdown(t)
	released := false
	defer func() {
		if !released {
			close(dev.hold)
		}
	}()

	start := time.Now()
	if err := f.d.Enqueue(t.Context(), makeReq(1, 1, types.PriorityText, f.events)); err != nil {
		t.Fatal(err)
	}
	if got := terminalOf(t, f.events, 1)[1]; got != "error" {
		t.Fatalf("first SPEAK terminal=%q want error", got)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("first SPEAK took %s to fail, want about the 150ms open timeout", el)
	}

	// Past the reopen backoff, the abandoned Open is still pending: fail fast.
	time.Sleep(60 * time.Millisecond)
	for id := types.MessageID(2); id <= 4; id++ {
		t0 := time.Now()
		if err := f.d.Enqueue(t.Context(), makeReq(1, id, types.PriorityText, f.events)); err != nil {
			t.Fatal(err)
		}
		if got := terminalOf(t, f.events, id)[id]; got != "error" {
			t.Fatalf("SPEAK %d terminal=%q want error", id, got)
		}
		if el := time.Since(t0); el > 100*time.Millisecond {
			t.Fatalf("SPEAK %d took %s while the device is down, want a fast failure", id, el)
		}
	}
	if got := dev.openCalls.Load(); got != 1 {
		t.Fatalf("Open calls=%d want 1 (no pile-up while the first is pending)", got)
	}

	close(dev.hold) // the device comes back
	released = true
	speakUntilEnd(t, f, 5, 5*time.Second)
}

func TestSinkOpenTimeoutConfig(t *testing.T) {
	f := newFixtureWithClient(t, &FakeSynthClient{}, Config{})
	defer f.shutdown(t)
	if got := f.d.sinkCache.openTimeout; got != 1500*time.Millisecond {
		t.Fatalf("default open timeout=%s want 1.5s", got)
	}
	f2 := newFixtureWithClient(t, &FakeSynthClient{}, Config{SinkOpenTimeout: 700 * time.Millisecond})
	defer f2.shutdown(t)
	if got := f2.d.sinkCache.openTimeout; got != 700*time.Millisecond {
		t.Fatalf("configured open timeout=%s want 700ms", got)
	}
	_, err := New(f.router, map[string]apisink.Plugin{testSinkName: f.plugin},
		nil, Defaults{}, Config{SinkOpenTimeout: -1}, nil)
	if err == nil {
		t.Fatal("negative SinkOpenTimeout accepted")
	}
}

// Abandoned Opens pin a goroutine and an OS thread each, so a device that stays
// hung must not get a new one forever: after the grace one more is allowed,
// then none until one returns.
func TestSinkAbandonedOpensAreCapped(t *testing.T) {
	dev := &device{hold: make(chan struct{}), ignoreCtx: true}
	f := newDeviceFixture(t, dev)
	f.d.sinkCache.openTimeout = 30 * time.Millisecond
	f.d.sinkCache.lateGrace = 50 * time.Millisecond
	defer f.shutdown(t)
	released := false
	defer func() {
		if !released {
			close(dev.hold)
		}
	}()

	fail := func(id types.MessageID) {
		t.Helper()
		if err := f.d.Enqueue(t.Context(), makeReq(1, id, types.PriorityText, f.events)); err != nil {
			t.Fatal(err)
		}
		if got := terminalOf(t, f.events, id)[id]; got != "error" {
			t.Fatalf("SPEAK %d terminal=%q want error", id, got)
		}
	}
	fail(1) // first Open hangs and is abandoned
	if got := dev.openCalls.Load(); got != 1 {
		t.Fatalf("Open calls=%d want 1", got)
	}
	time.Sleep(80 * time.Millisecond) // past the (shortened) grace
	fail(2)                           // one more abandoned Open is allowed
	if got := dev.openCalls.Load(); got != 2 {
		t.Fatalf("Open calls=%d want 2", got)
	}
	time.Sleep(80 * time.Millisecond)
	for id := types.MessageID(3); id <= 5; id++ {
		fail(id) // at the cap: fail without a new Open
	}
	if got := dev.openCalls.Load(); got != 2 {
		t.Fatalf("Open calls=%d want 2 (cap on abandoned Opens)", got)
	}

	close(dev.hold) // device back: both late Opens return
	released = true
	speakUntilEnd(t, f, 6, 5*time.Second)
}

// A finished older abandoned Open must not clear the pending state of a newer
// one: the count is per Open, not a flag.
func TestSinkAbandonedOpenCountIsPerOpen(t *testing.T) {
	c := newSinkCache(t.Context(), map[string]apisink.Plugin{"m": &dispatchtest.CountingPlugin{NameVal: "m"}}, nil, nil)
	e := &sinkEntry{lateOpens: 2, lateAt: time.Now()}
	c.entries["m"] = e
	c.mu.Lock()
	e.lateOpens-- // one of two returns
	c.mu.Unlock()
	if _, err := c.getOrOpen(t.Context(), "m", apitypes.PCMFormat{}); err == nil {
		t.Fatal("open allowed while an abandoned Open is still pending inside the grace")
	}
}

// The fail-fast message must be well formed when there is no previous error.
func TestSinkPendingErrorWithoutLastErr(t *testing.T) {
	c := newSinkCache(t.Context(), map[string]apisink.Plugin{"m": &dispatchtest.CountingPlugin{NameVal: "m"}}, nil, nil)
	c.entries["m"] = &sinkEntry{lateOpens: maxLateOpens, lateAt: time.Now()}
	_, err := c.getOrOpen(t.Context(), "m", apitypes.PCMFormat{})
	if err == nil || strings.Contains(err.Error(), "%!") {
		t.Fatalf("err=%v, want a well-formed error", err)
	}
}
