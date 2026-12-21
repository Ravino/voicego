package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

var epTestFormat = apitypes.PCMFormat{
	SampleRate:   22050,
	Channels:     1,
	SampleFormat: apitypes.FormatS16LE,
}

var epTestChunk = apisink.AudioChunk{PCM: []byte{1, 2}, Format: epTestFormat}

// closeSignal is a closeable gate that tolerates repeated release calls in
// test defers and cleanup.
type closeSignal struct {
	once sync.Once
	ch   chan struct{}
}

func newCloseSignal() *closeSignal { return &closeSignal{ch: make(chan struct{})} }
func (s *closeSignal) close()      { s.once.Do(func() { close(s.ch) }) }
func (s *closeSignal) wait()       { <-s.ch }

func signalStarted() chan struct{} { return make(chan struct{}, 1) }

func notifyStarted(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func receiveWithin[T any](t *testing.T, ch <-chan T, timeout time.Duration, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		var zero T
		t.Fatalf("timed out after %s waiting for %s", timeout, what)
		return zero
	}
}

func awaitSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for %s", timeout, what)
	}
}

func assertNoResult[T any](t *testing.T, ch <-chan T, d time.Duration, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s unexpectedly completed (%v) while it should be blocked", what, v)
	case <-time.After(d):
	}
}

// fakeEndpoint is an in-process sink.Endpoint + legacy Plugin used to exercise
// the endpoint runtime without native audio backends.
type fakeEndpoint struct {
	info     apisink.Info
	events   chan apisink.Event
	pausable bool

	openEndpointFn  func(context.Context, apisink.Config) error
	openStreamFn    func(context.Context, apisink.StreamConfig) (apisink.Stream, error)
	closeEndpointFn func(context.Context) error
	writeFn         func(context.Context, apisink.AudioChunk, *fakeStream) error
	drainFn         func(context.Context, *fakeStream) error
	cancelFn        func(context.Context, *fakeStream) error
	closeStreamFn   func(context.Context, *fakeStream) error
	pauseFn         func(context.Context, *fakeStream) error
	resumeFn        func(context.Context, *fakeStream) error

	mu                 sync.Mutex
	log                []string
	openEndpointCalls  int
	openStreamCalls    int
	closeEndpointCalls int
	opened             []apisink.Config
	streamCfgs         []apisink.StreamConfig
	streams            map[uint64]*fakeStream
}

type fakeStream struct {
	ep  *fakeEndpoint
	id  uint64
	cfg apisink.StreamConfig

	writes  int
	drains  int
	cancels int
	closes  int
	pauses  int
	resumes int
}

type fakePausableStream struct {
	*fakeStream
}

func (s *fakePausableStream) Pause(ctx context.Context) error  { return s.fsPause(ctx) }
func (s *fakePausableStream) Resume(ctx context.Context) error { return s.fsResume(ctx) }

func (s *fakePausableStream) fsPause(ctx context.Context) error {
	return s.pauseOn(ctx)
}

func (s *fakePausableStream) fsResume(ctx context.Context) error {
	return s.resumeOn(ctx)
}

func newFakeEndpoint(concurrency apisink.ConcurrencyMode, maxStreams int) *fakeEndpoint {
	return &fakeEndpoint{
		info: apisink.Info{
			Name: "null",
			Caps: apisink.Caps{
				StreamConfigurable: true,
				EventSource:        true,
				Pausable:           true,
				Concurrency:        concurrency,
				MaxStreams:         maxStreams,
			},
		},
		events:   make(chan apisink.Event, 8),
		pausable: true,
		streams:  make(map[uint64]*fakeStream),
	}
}

func (e *fakeEndpoint) Info() apisink.Info {
	e.mu.Lock()
	defer e.mu.Unlock()
	info := e.info
	if info.Name == "" {
		info.Name = "null"
	}
	return info
}

func (e *fakeEndpoint) SupportsStreamConfigurable() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.info.Caps.StreamConfigurable
}

func (e *fakeEndpoint) Events() <-chan apisink.Event { return e.events }

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// Legacy Plugin methods satisfy apisink.Plugin for test fixtures where the
// runtime's plugin type assertion sees an Endpoint.
func (e *fakeEndpoint) Open(ctx context.Context, _ apisink.Config) error { return ctxErr(ctx) }
func (e *fakeEndpoint) Write(ctx context.Context, _ apisink.AudioChunk) error {
	return ctxErr(ctx)
}
func (e *fakeEndpoint) Drain(ctx context.Context) error  { return ctxErr(ctx) }
func (e *fakeEndpoint) Cancel(ctx context.Context) error { return ctxErr(ctx) }
func (e *fakeEndpoint) Close() error                     { return nil }

func (e *fakeEndpoint) OpenEndpoint(ctx context.Context, cfg apisink.Config) error {
	e.mu.Lock()
	e.log = append(e.log, "open_endpoint")
	e.openEndpointCalls++
	e.opened = append(e.opened, cfg)
	e.mu.Unlock()
	e.mu.Lock()
	fn := e.openEndpointFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg)
	}
	return ctxErr(ctx)
}

func (e *fakeEndpoint) newStream(sc apisink.StreamConfig) apisink.Stream {
	e.mu.Lock()
	fs := &fakeStream{ep: e, id: sc.StreamID, cfg: sc}
	e.streams[sc.StreamID] = fs
	pausable := e.pausable
	e.mu.Unlock()
	if pausable {
		return &fakePausableStream{fakeStream: fs}
	}
	return fs
}

func (e *fakeEndpoint) OpenStream(ctx context.Context, sc apisink.StreamConfig) (apisink.Stream, error) {
	e.mu.Lock()
	e.log = append(e.log, fmt.Sprintf("open_stream:%d", sc.StreamID))
	e.openStreamCalls++
	e.streamCfgs = append(e.streamCfgs, sc)
	fn := e.openStreamFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, sc)
	}
	return e.newStream(sc), nil
}

func (e *fakeEndpoint) CloseEndpoint(ctx context.Context) error {
	e.mu.Lock()
	e.log = append(e.log, "close_endpoint")
	e.closeEndpointCalls++
	fn := e.closeEndpointFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return ctxErr(ctx)
}

func (e *fakeEndpoint) stream(id uint64) *fakeStream {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.streams[id]
}

func (e *fakeEndpoint) logSnapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.log...)
}

func (e *fakeEndpoint) logIndex(entry string) int {
	for i, got := range e.logSnapshot() {
		if got == entry {
			return i
		}
	}
	return -1
}

func (e *fakeEndpoint) openedConfigs() []apisink.Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]apisink.Config(nil), e.opened...)
}

func (e *fakeEndpoint) streamConfigs() []apisink.StreamConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]apisink.StreamConfig(nil), e.streamCfgs...)
}

func (e *fakeEndpoint) counts() (openEndpoint, openStream, closeEndpoint int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.openEndpointCalls, e.openStreamCalls, e.closeEndpointCalls
}

type fakeStreamStats struct {
	writes, drains, cancels, closes, pauses, resumes int
}

func (e *fakeEndpoint) streamStats(id uint64) (fakeStreamStats, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fs, ok := e.streams[id]
	if !ok {
		return fakeStreamStats{}, false
	}
	return fakeStreamStats{
		writes:  fs.writes,
		drains:  fs.drains,
		cancels: fs.cancels,
		closes:  fs.closes,
		pauses:  fs.pauses,
		resumes: fs.resumes,
	}, true
}

func (s *fakeStream) write(ctx context.Context, chunk apisink.AudioChunk) error {
	e := s.ep
	e.mu.Lock()
	e.log = append(e.log, fmt.Sprintf("write:%d", s.id))
	s.writes++
	fn := e.writeFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, chunk, s)
	}
	return ctxErr(ctx)
}

func (s *fakeStream) drain(ctx context.Context) error {
	e := s.ep
	e.mu.Lock()
	e.log = append(e.log, fmt.Sprintf("drain:%d", s.id))
	s.drains++
	fn := e.drainFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, s)
	}
	return ctxErr(ctx)
}

func (s *fakeStream) cancel(ctx context.Context) error {
	e := s.ep
	e.mu.Lock()
	e.log = append(e.log, fmt.Sprintf("cancel:%d", s.id))
	s.cancels++
	fn := e.cancelFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, s)
	}
	return ctxErr(ctx)
}

func (s *fakeStream) close(ctx context.Context) error {
	e := s.ep
	e.mu.Lock()
	e.log = append(e.log, fmt.Sprintf("close_stream:%d", s.id))
	s.closes++
	fn := e.closeStreamFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, s)
	}
	return ctxErr(ctx)
}

func (s *fakeStream) pauseOn(ctx context.Context) error {
	e := s.ep
	e.mu.Lock()
	e.log = append(e.log, fmt.Sprintf("pause:%d", s.id))
	s.pauses++
	fn := e.pauseFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, s)
	}
	return ctxErr(ctx)
}

func (s *fakeStream) resumeOn(ctx context.Context) error {
	e := s.ep
	e.mu.Lock()
	e.log = append(e.log, fmt.Sprintf("resume:%d", s.id))
	s.resumes++
	fn := e.resumeFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, s)
	}
	return ctxErr(ctx)
}

func (s *fakeStream) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	return s.write(ctx, chunk)
}
func (s *fakeStream) Drain(ctx context.Context) error  { return s.drain(ctx) }
func (s *fakeStream) Cancel(ctx context.Context) error { return s.cancel(ctx) }
func (s *fakeStream) Close(ctx context.Context) error  { return s.close(ctx) }

var (
	_ apisink.Plugin         = (*fakeEndpoint)(nil)
	_ apisink.Endpoint       = (*fakeEndpoint)(nil)
	_ apisink.EventSource    = (*fakeEndpoint)(nil)
	_ apisink.Stream         = (*fakeStream)(nil)
	_ apisink.PausableStream = (*fakePausableStream)(nil)
)

func newEndpointRuntimeFixture(t *testing.T, plugin apisink.Plugin, output apisink.Config, cfg Config) (*Dispatcher, *endpointRuntime) {
	t.Helper()
	if output.Name == "" {
		output.Name = "null"
	}
	if output.EndpointID == "" {
		output.EndpointID = "ep"
	}
	if output.Format.SampleRate == 0 {
		output.Format = epTestFormat
	}
	d, err := New(
		NewFakeRouter(),
		map[string]apisink.Plugin{"ep": plugin},
		map[string]apisink.Config{"ep": output},
		Defaults{Engine: "fake", OutputModule: "ep"},
		cfg,
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})
	rt, ok := d.endpointRuntimeFor("ep")
	if !ok {
		t.Fatal("endpointRuntimeFor(\"ep\") missing")
	}
	return d, rt
}

type epTestAcquire struct {
	lease Lease
	err   error
}

func startEndpointAcquire(ctx context.Context, rt *endpointRuntime, req LeaseRequest) <-chan epTestAcquire {
	ch := make(chan epTestAcquire, 1)
	go func() {
		l, err := rt.Acquire(ctx, req)
		ch <- epTestAcquire{lease: l, err: err}
	}()
	return ch
}

func mustEndpointAcquire(t *testing.T, ctx context.Context, rt *endpointRuntime, req LeaseRequest) Lease {
	t.Helper()
	ch := startEndpointAcquire(ctx, rt, req)
	res := receiveWithin(t, ch, 2*time.Second, "Acquire")
	if res.err != nil {
		t.Fatalf("Acquire: %v", res.err)
	}
	if res.lease == nil {
		t.Fatal("Acquire returned nil lease")
	}
	return res.lease
}

func waitEndpointWaiters(t *testing.T, rt *endpointRuntime, want int) {
	t.Helper()
	waitFor(t, 2*time.Second, func() bool { return rt.waitersCount() == want })
}

func endpointReq(client types.ClientID, pri types.Priority, msg types.MessageID) LeaseRequest {
	return LeaseRequest{
		ClientID:  client,
		MessageID: msg,
		Priority:  pri,
		Format:    epTestFormat,
	}
}

func requireIndexOrder(t *testing.T, log []string, entries ...string) {
	t.Helper()
	last := -1
	for _, want := range entries {
		idx := slices.Index(log, want)
		if idx < 0 {
			t.Fatalf("log missing %q: %v", want, log)
		}
		if idx <= last {
			t.Fatalf("log entry %q at %d, want after index %d: %v", want, idx, last, log)
		}
		last = idx
	}
}

func leaseClient(l Lease) uint64 {
	el, ok := l.(*endpointLease)
	if !ok {
		return 0
	}
	return uint64(el.req.ClientID)
}

func leaseStreamID(l Lease) uint64 {
	el, ok := l.(*endpointLease)
	if !ok {
		return 0
	}
	return el.streamID
}

func TestEndpointSharedUnboundedConcurrentStreams(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	writeStarted := make(chan struct{}, 2)
	writeGate := newCloseSignal()
	defer writeGate.close()
	ep.writeFn = func(ctx context.Context, _ apisink.AudioChunk, s *fakeStream) error {
		writeStarted <- struct{}{}
		<-writeGate.ch
		return nil
	}
	output := apisink.Config{
		Name:         "null",
		EndpointID:   "speakers",
		Format:       epTestFormat,
		PeriodFrames: 128,
		BufferFrames: 512,
	}
	_, rt := newEndpointRuntimeFixture(t, ep, output, Config{})

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(11, types.PriorityText, 101))
	l2 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(12, types.PriorityNotification, 102))

	w1 := make(chan error, 1)
	w2 := make(chan error, 1)
	go func() { w1 <- l1.Write(t.Context(), epTestChunk) }()
	awaitSignal(t, writeStarted, 2*time.Second, "stream 1 write start")
	go func() { w2 <- l2.Write(t.Context(), epTestChunk) }()
	awaitSignal(t, writeStarted, 2*time.Second, "stream 2 write start concurrently")
	writeGate.close()
	if err := receiveWithin(t, w1, 2*time.Second, "stream 1 Write"); err != nil {
		t.Fatalf("stream 1 Write: %v", err)
	}
	if err := receiveWithin(t, w2, 2*time.Second, "stream 2 Write"); err != nil {
		t.Fatalf("stream 2 Write: %v", err)
	}
	if err := l1.Drain(t.Context()); err != nil {
		t.Fatalf("stream 1 Drain: %v", err)
	}
	if err := l2.Drain(t.Context()); err != nil {
		t.Fatalf("stream 2 Drain: %v", err)
	}
	l1.Release()
	l2.Release()
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	openEP, openSt, closeEP := ep.counts()
	if openEP != 1 || openSt != 2 || closeEP != 1 {
		t.Fatalf("counts openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/2/1", openEP, openSt, closeEP)
	}
	opened := ep.openedConfigs()
	if len(opened) != 1 {
		t.Fatalf("opened configs = %d, want 1", len(opened))
	}
	if opened[0].Name != "null" || opened[0].EndpointID != "speakers" || opened[0].Format != epTestFormat {
		t.Fatalf("opened config = %+v", opened[0])
	}
	cfgs := ep.streamConfigs()
	if len(cfgs) != 2 {
		t.Fatalf("stream configs = %d, want 2", len(cfgs))
	}
	if cfgs[0].StreamID != 1 || cfgs[1].StreamID != 2 {
		t.Fatalf("stream IDs = %d,%d, want 1,2", cfgs[0].StreamID, cfgs[1].StreamID)
	}
	if cfgs[0].PeriodFrames != 128 || cfgs[0].BufferFrames != 512 ||
		cfgs[1].PeriodFrames != 128 || cfgs[1].BufferFrames != 512 {
		t.Fatalf("stream period/buffer hints = %+v, %+v", cfgs[0], cfgs[1])
	}
	if cfgs[0].Format != epTestFormat || cfgs[1].Format != epTestFormat {
		t.Fatalf("stream formats = %+v, %+v", cfgs[0].Format, cfgs[1].Format)
	}
	if uint64(cfgs[0].ClientID) != 11 || uint64(cfgs[0].MessageID) != 101 ||
		uint64(cfgs[1].ClientID) != 12 || uint64(cfgs[1].MessageID) != 102 {
		t.Fatalf("stream client/message metadata = %+v, %+v", cfgs[0], cfgs[1])
	}
	if int(cfgs[0].Priority) != int(types.PriorityText) ||
		int(cfgs[1].Priority) != int(types.PriorityNotification) {
		t.Fatalf("stream priorities = %d,%d", cfgs[0].Priority, cfgs[1].Priority)
	}
	log := ep.logSnapshot()
	requireIndexOrder(t, log, "open_endpoint", "open_stream:1", "close_stream:1", "close_endpoint")
	requireIndexOrder(t, log, "open_endpoint", "open_stream:2", "close_stream:2", "close_endpoint")
}

func TestEndpointExclusivePriorityFIFOAndAging(t *testing.T) {
	t.Run("priority then FIFO", func(t *testing.T) {
		ep := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
		d, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
		d.agingStep = time.Hour
		clk := newFakeClock(time.Unix(1700000000, 0))
		d.clock = clk.Now

		active := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityImportant, 1))
		if err := active.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("active Write: %v", err)
		}

		type waiter struct {
			client types.ClientID
			pri    types.Priority
		}
		waiters := []waiter{
			{5, types.PriorityProgress},
			{4, types.PriorityNotification},
			{31, types.PriorityText},
			{32, types.PriorityText},
			{2, types.PriorityMessage},
		}
		results := make(map[types.ClientID]<-chan epTestAcquire, len(waiters))
		for i, w := range waiters {
			results[w.client] = startEndpointAcquire(t.Context(), rt, endpointReq(w.client, w.pri, types.MessageID(i+10)))
			waitEndpointWaiters(t, rt, i+1)
		}
		wantOrder := []types.ClientID{2, 31, 32, 4, 5}

		active.Release()
		for _, want := range wantOrder {
			res := receiveWithin(t, results[want], 2*time.Second, fmt.Sprintf("waiter %d", want))
			if res.err != nil {
				t.Fatalf("waiter %d Acquire: %v", want, res.err)
			}
			if got := leaseClient(res.lease); got != uint64(want) {
				t.Fatalf("admitted client = %d, want %d", got, want)
			}
			if err := res.lease.Drain(t.Context()); err != nil {
				t.Fatalf("waiter %d Drain: %v", want, err)
			}
			res.lease.Release()
		}

		cfgs := ep.streamConfigs()
		if len(cfgs) != 6 {
			t.Fatalf("stream configs = %d, want 6", len(cfgs))
		}
		gotClients := make([]uint64, 0, len(cfgs))
		for _, sc := range cfgs {
			gotClients = append(gotClients, uint64(sc.ClientID))
		}
		wantClients := []uint64{1, 2, 31, 32, 4, 5}
		if !slices.Equal(gotClients, wantClients) {
			t.Fatalf("admission stream client order = %v, want %v", gotClients, wantClients)
		}
		if err := rt.Close(t.Context()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("aging promotes older lower lane", func(t *testing.T) {
		ep := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
		d, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
		d.agingStep = 50 * time.Millisecond
		clk := newFakeClock(time.Unix(1700000100, 0))
		d.clock = clk.Now

		active := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityImportant, 1))
		notifCh := startEndpointAcquire(t.Context(), rt, endpointReq(10, types.PriorityNotification, 10))
		waitEndpointWaiters(t, rt, 1)

		clk.Advance(150 * time.Millisecond)
		textCh := startEndpointAcquire(t.Context(), rt, endpointReq(11, types.PriorityText, 11))
		waitEndpointWaiters(t, rt, 2)

		active.Release()
		first := receiveWithin(t, notifCh, 2*time.Second, "aged notification waiter")
		if first.err != nil {
			t.Fatalf("notification Acquire: %v", first.err)
		}
		if got := leaseClient(first.lease); got != 10 {
			t.Fatalf("first admitted client = %d, want aged notification client 10", got)
		}
		first.lease.Drain(t.Context())
		first.lease.Release()

		second := receiveWithin(t, textCh, 2*time.Second, "text waiter")
		if second.err != nil {
			t.Fatalf("text Acquire: %v", second.err)
		}
		if got := leaseClient(second.lease); got != 11 {
			t.Fatalf("second admitted client = %d, want text client 11", got)
		}
		second.lease.Drain(t.Context())
		second.lease.Release()

		cfgs := ep.streamConfigs()
		if len(cfgs) != 3 || uint64(cfgs[0].ClientID) != 1 ||
			uint64(cfgs[1].ClientID) != 10 || uint64(cfgs[2].ClientID) != 11 {
			t.Fatalf("stream client order = %+v, want [1, 10, 11]", cfgs)
		}
		if err := rt.Close(t.Context()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestEndpointBoundedSharedPreemptionOneVictimResidualCancel(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 2)
	reg := metrics.New()
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{EndpointID: "speakers"}, Config{Metrics: reg})

	peer := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	victim := mustEndpointAcquire(t, t.Context(), rt, endpointReq(2, types.PriorityNotification, 2))
	if err := peer.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("peer Write: %v", err)
	}
	if err := victim.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("victim Write: %v", err)
	}

	notifWaitCh := startEndpointAcquire(t.Context(), rt, endpointReq(3, types.PriorityNotification, 3))
	waitEndpointWaiters(t, rt, 1)
	assertNoResult(t, notifWaitCh, 60*time.Millisecond, "Notification waiter on saturated bounded endpoint")
	select {
	case <-victim.Preempted():
		t.Fatal("Notification waiter preempted same-or-lower priority victim")
	default:
	}

	importantCh := startEndpointAcquire(t.Context(), rt, endpointReq(4, types.PriorityImportant, 4))
	awaitSignal(t, victim.Preempted(), 2*time.Second, "victim preemption")
	assertNoResult(t, importantCh, 60*time.Millisecond, "Important waiter before victim teardown barrier")
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 2 {
		t.Fatalf("counts before victim release openEndpoint=%d openStream=%d, want 1/2", openEP, openSt)
	}
	select {
	case <-peer.Preempted():
		t.Fatal("peer stream was preempted; only one victim may be revoked")
	default:
	}
	// The lowest-priority Notification stream must be the single victim, not
	// the older Text peer.
	if err := victim.Write(t.Context(), epTestChunk); err == nil {
		t.Fatal("victim Write succeeded after preemption")
	}

	// Worker residual Cancel + Release barrier: Cancel alone frees no slot.
	if err := victim.Cancel(t.Context()); err != nil {
		t.Fatalf("victim Cancel: %v", err)
	}
	snap := reg.Snapshot()
	if snap.SinkResidualCancels != 1 {
		t.Fatalf("SinkResidualCancels = %d, want 1 after preemption residual Cancel", snap.SinkResidualCancels)
	}
	if snap.PreemptionsActive != 1 {
		t.Fatalf("PreemptionsActive = %d, want 1", snap.PreemptionsActive)
	}
	assertNoResult(t, importantCh, 60*time.Millisecond, "Important waiter after victim Cancel before Release")
	victim.Release()
	important := receiveWithin(t, importantCh, 2*time.Second, "Important waiter after victim Release")
	if important.err != nil {
		t.Fatalf("Important Acquire: %v", important.err)
	}
	if got := leaseClient(important.lease); got != 4 {
		t.Fatalf("Important lease client = %d, want 4", got)
	}
	if got := leaseStreamID(important.lease); got != 3 {
		t.Fatalf("Important lease stream ID = %d, want 3", got)
	}
	assertNoResult(t, notifWaitCh, 60*time.Millisecond, "queued Notification waiter while Important active")
	if err := peer.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("peer Write after preemption: %v", err)
	}
	if err := important.lease.Drain(t.Context()); err != nil {
		t.Fatalf("Important Drain: %v", err)
	}
	important.lease.Release()

	notif := receiveWithin(t, notifWaitCh, 2*time.Second, "queued Notification waiter after Important release")
	if notif.err != nil {
		t.Fatalf("Notification waiter Acquire: %v", notif.err)
	}
	if got := leaseClient(notif.lease); got != 3 {
		t.Fatalf("Notification waiter client = %d, want 3", got)
	}
	if got := leaseStreamID(notif.lease); got != 4 {
		t.Fatalf("Notification waiter stream ID = %d, want 4", got)
	}
	if err := notif.lease.Drain(t.Context()); err != nil {
		t.Fatalf("Notification Drain: %v", err)
	}
	notif.lease.Release()
	if err := peer.Drain(t.Context()); err != nil {
		t.Fatalf("peer Drain: %v", err)
	}
	peer.Release()

	log := ep.logSnapshot()
	requireIndexOrder(t, log, "cancel:2", "close_stream:2", "open_stream:3")
	if _, ok := ep.streamStats(2); !ok {
		t.Fatal("victim stream 2 missing from fake endpoint")
	}
	stats, _ := ep.streamStats(2)
	if stats.cancels != 1 || stats.closes != 1 {
		t.Fatalf("victim stats = %+v, want 1 cancel and 1 close", stats)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEndpointPerStreamPauseResumeCancelDrain(t *testing.T) {
	t.Run("pausable endpoint streams", func(t *testing.T) {
		ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
		_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

		l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
		l2 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(2, types.PriorityText, 2))
		if err := l1.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("l1 Write: %v", err)
		}
		if err := l2.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("l2 Write: %v", err)
		}
		if err := l1.Pause(t.Context()); err != nil {
			t.Fatalf("l1 Pause: %v", err)
		}
		if err := l1.Write(t.Context(), epTestChunk); !errors.Is(err, errLeasePaused) {
			t.Fatalf("paused l1 Write err = %v, want errLeasePaused", err)
		}
		if err := l2.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("peer l2 Write while l1 paused: %v", err)
		}
		if err := l1.Pause(t.Context()); err != nil {
			t.Fatalf("l1 second Pause: %v", err)
		}
		if s, _ := ep.streamStats(1); s.pauses != 1 {
			t.Fatalf("stream 1 pauses after idempotent Pause = %d, want 1", s.pauses)
		}
		if err := l1.Resume(t.Context()); err != nil {
			t.Fatalf("l1 Resume: %v", err)
		}
		if err := l1.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("l1 Write after Resume: %v", err)
		}
		if err := l1.Pause(t.Context()); err != nil {
			t.Fatalf("l1 Pause before Cancel: %v", err)
		}
		if err := l1.Cancel(t.Context()); err != nil {
			t.Fatalf("l1 Cancel while paused: %v", err)
		}
		if err := l1.Write(t.Context(), epTestChunk); !errors.Is(err, errLeaseInvalid) {
			t.Fatalf("Write after Cancel err = %v, want errLeaseInvalid", err)
		}
		l1.Release()
		if err := l2.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("peer l2 Write after l1 Cancel: %v", err)
		}
		if err := l2.Drain(t.Context()); err != nil {
			t.Fatalf("l2 Drain: %v", err)
		}
		l2.Release()

		s1, _ := ep.streamStats(1)
		if s1.pauses != 2 || s1.resumes != 1 || s1.cancels != 1 || s1.closes != 1 {
			t.Fatalf("stream 1 stats = %+v", s1)
		}
		s2, _ := ep.streamStats(2)
		if s2.pauses != 0 || s2.resumes != 0 || s2.cancels != 0 || s2.closes != 1 {
			t.Fatalf("stream 2 stats = %+v", s2)
		}
		log := ep.logSnapshot()
		requireIndexOrder(t, log, "pause:1", "resume:1", "cancel:1", "close_stream:1")
		if err := rt.Close(t.Context()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("non-pausable host fallback", func(t *testing.T) {
		ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
		ep.pausable = false
		ep.info.Caps.Pausable = false
		_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

		l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
		l2 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(2, types.PriorityText, 2))
		if err := l1.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("l1 Write: %v", err)
		}
		if err := l1.Pause(t.Context()); err != nil {
			t.Fatalf("l1 host Pause: %v", err)
		}
		if err := l1.Write(t.Context(), epTestChunk); !errors.Is(err, errLeasePaused) {
			t.Fatalf("host-paused Write err = %v, want errLeasePaused", err)
		}
		if err := l2.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("peer Write: %v", err)
		}
		if err := l1.Resume(t.Context()); err != nil {
			t.Fatalf("l1 host Resume: %v", err)
		}
		if err := l1.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("l1 Write after Resume: %v", err)
		}
		if err := l1.Drain(t.Context()); err != nil {
			t.Fatalf("l1 Drain: %v", err)
		}
		if err := l2.Drain(t.Context()); err != nil {
			t.Fatalf("l2 Drain: %v", err)
		}
		l1.Release()
		l2.Release()

		for _, id := range []uint64{1, 2} {
			s, ok := ep.streamStats(id)
			if !ok {
				t.Fatalf("stream %d missing", id)
			}
			if s.pauses != 0 || s.resumes != 0 || s.closes != 1 {
				t.Fatalf("stream %d stats = %+v, want no back-end Pause/Resume and closed", id, s)
			}
		}
		if err := rt.Close(t.Context()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestEndpointErrBusyDemotesSharedEndpointToExclusive(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 2)
	var attempts atomic.Int32
	ep.openStreamFn = func(ctx context.Context, sc apisink.StreamConfig) (apisink.Stream, error) {
		n := attempts.Add(1)
		if n == 2 {
			return nil, apisink.ErrBusy
		}
		return ep.newStream(sc), nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}
	l2Ch := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	waitEndpointWaiters(t, rt, 1)
	assertNoResult(t, l2Ch, 60*time.Millisecond, "l2 while l1 active")

	l1.Drain(t.Context())
	l1.Release()
	l2 := receiveWithin(t, l2Ch, 2*time.Second, "l2 after ErrBusy demotion retry")
	if l2.err != nil {
		t.Fatalf("l2 Acquire: %v", l2.err)
	}
	if got := leaseStreamID(l2.lease); got != 3 {
		t.Fatalf("l2 stream ID = %d, want 3 after busy attempt allocated stream 2", got)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("OpenStream attempts = %d, want 3", got)
	}
	if err := l2.lease.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l2 Write: %v", err)
	}

	l3Ch := startEndpointAcquire(t.Context(), rt, endpointReq(3, types.PriorityText, 3))
	waitEndpointWaiters(t, rt, 1)
	assertNoResult(t, l3Ch, 60*time.Millisecond, "l3 while demoted endpoint has l2 active")
	if got := attempts.Load(); got != 3 {
		t.Fatalf("OpenStream attempts while l2 active = %d, want 3", got)
	}
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 3 {
		t.Fatalf("counts while l2 active openEndpoint=%d openStream=%d, want 1/3", openEP, openSt)
	}

	l2.lease.Drain(t.Context())
	l2.lease.Release()
	l3 := receiveWithin(t, l3Ch, 2*time.Second, "l3 after l2 release")
	if l3.err != nil {
		t.Fatalf("l3 Acquire: %v", l3.err)
	}
	if got := leaseStreamID(l3.lease); got != 4 {
		t.Fatalf("l3 stream ID = %d, want 4", got)
	}
	if got := attempts.Load(); got != 4 {
		t.Fatalf("OpenStream attempts after l3 = %d, want 4", got)
	}
	l3.lease.Drain(t.Context())
	l3.lease.Release()

	if openEP, openSt, closeEP := ep.counts(); openEP != 1 || openSt != 4 || closeEP != 0 {
		t.Fatalf("counts openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/4/0", openEP, openSt, closeEP)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openEP, _, closeEP := ep.counts(); openEP != 1 || closeEP != 1 {
		t.Fatalf("final counts openEndpoint=%d closeEndpoint=%d, want 1/1", openEP, closeEP)
	}
}

func TestEndpointDeviceLossAndResetRecovery(t *testing.T) {
	cases := []struct {
		name       string
		event      apisink.Event
		wantCause  string
		wantRate   int
		wantStream int
	}{
		{
			name:       "device lost",
			event:      apisink.Event{Kind: apisink.EventDeviceLost, Reason: "unplugged"},
			wantCause:  "sink device lost: unplugged",
			wantRate:   22050,
			wantStream: 22050,
		},
		{
			name:       "device reset with rate",
			event:      apisink.Event{Kind: apisink.EventDeviceReset, Reason: "clock change", SampleRate: 48000},
			wantCause:  "sink device reset: clock change (rate=48000)",
			wantRate:   48000,
			wantStream: 22050,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep1 := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
			ep2 := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
			var ep1Closed atomic.Bool
			var openedBeforeClose atomic.Bool
			ep1.closeEndpointFn = func(ctx context.Context) error {
				ep1Closed.Store(true)
				return nil
			}
			ep2.openEndpointFn = func(ctx context.Context, cfg apisink.Config) error {
				if !ep1Closed.Load() {
					openedBeforeClose.Store(true)
				}
				return nil
			}
			var factoryMu sync.Mutex
			var factoryArgs []string
			cfg := Config{
				SinkFactory: func(arg string) (apisink.Plugin, error) {
					factoryMu.Lock()
					factoryArgs = append(factoryArgs, arg)
					factoryMu.Unlock()
					return ep2, nil
				},
			}
			output := apisink.Config{
				Name:       "null",
				EndpointID: "speakers",
				Device:     "dev",
				Format:     epTestFormat,
			}
			_, rt := newEndpointRuntimeFixture(t, ep1, output, cfg)

			l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
			if err := l1.Write(t.Context(), epTestChunk); err != nil {
				t.Fatalf("l1 Write: %v", err)
			}
			waiterCh := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityText, 2))
			waitEndpointWaiters(t, rt, 1)

			ep1.events <- tc.event
			awaitSignal(t, l1.Preempted(), 2*time.Second, "active lease revocation on device event")
			err := l1.Write(t.Context(), epTestChunk)
			if err == nil || !strings.Contains(err.Error(), tc.wantCause) {
				t.Fatalf("preempted Write err = %v, want containing %q", err, tc.wantCause)
			}
			if _, _, closeEP := ep1.counts(); closeEP != 0 {
				t.Fatalf("ep1 CloseEndpoint called before active stream released: %d", closeEP)
			}
			if err := l1.Cancel(t.Context()); err != nil {
				t.Fatalf("l1 Cancel: %v", err)
			}
			l1.Release()

			waiter := receiveWithin(t, waiterCh, 2*time.Second, "queued waiter after recovery reopen")
			if waiter.err != nil {
				t.Fatalf("queued waiter Acquire: %v", waiter.err)
			}
			if got := leaseClient(waiter.lease); got != 2 {
				t.Fatalf("reopened waiter client = %d, want 2", got)
			}
			if !ep1Closed.Load() {
				t.Fatal("ep1 was not closed before ep2 opened")
			}
			if openedBeforeClose.Load() {
				t.Fatal("ep2 opened before ep1 CloseEndpoint completed")
			}
			factoryMu.Lock()
			gotArgs := append([]string(nil), factoryArgs...)
			factoryMu.Unlock()
			if !slices.Equal(gotArgs, []string{"null"}) {
				t.Fatalf("SinkFactory args = %v, want [null]", gotArgs)
			}
			opened1 := ep1.openedConfigs()
			opened2 := ep2.openedConfigs()
			if len(opened1) != 1 || len(opened2) != 1 {
				t.Fatalf("opened configs ep1=%d ep2=%d, want 1/1", len(opened1), len(opened2))
			}
			if opened1[0].Name != "null" || opened1[0].EndpointID != "speakers" ||
				opened1[0].Device != "dev" || opened1[0].Format.SampleRate != 22050 {
				t.Fatalf("ep1 opened config = %+v", opened1[0])
			}
			if opened2[0].Name != "null" || opened2[0].EndpointID != "speakers" ||
				opened2[0].Device != "dev" || opened2[0].Format.SampleRate != tc.wantRate {
				t.Fatalf("ep2 opened config = %+v, want rate %d", opened2[0], tc.wantRate)
			}
			if opened2[0].Format.Channels != 1 || opened2[0].Format.SampleFormat != apitypes.FormatS16LE {
				t.Fatalf("ep2 format = %+v, want channels/encoding preserved", opened2[0].Format)
			}
			st2 := ep2.streamConfigs()
			if len(st2) != 1 || st2[0].Format.SampleRate != tc.wantStream {
				t.Fatalf("ep2 stream configs = %+v, want one stream at %d", st2, tc.wantStream)
			}
			requireIndexOrder(t, ep1.logSnapshot(), "open_endpoint", "open_stream:1", "close_stream:1", "close_endpoint")
			if err := waiter.lease.Drain(t.Context()); err != nil {
				t.Fatalf("waiter Drain: %v", err)
			}
			waiter.lease.Release()
			if err := rt.Close(t.Context()); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if openEP1, _, closeEP1 := ep1.counts(); openEP1 != 1 || closeEP1 != 1 {
				t.Fatalf("ep1 counts open=%d close=%d, want 1/1", openEP1, closeEP1)
			}
			if openEP2, openSt2, closeEP2 := ep2.counts(); openEP2 != 1 || openSt2 != 1 || closeEP2 != 1 {
				t.Fatalf("ep2 counts openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/1/1", openEP2, openSt2, closeEP2)
			}
		})
	}
}

func TestEndpointSharedStuckStreamIsolatedAndClosedQuarantined(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	writeStarted := signalStarted()
	writeGate := newCloseSignal()
	defer writeGate.close()
	ep.writeFn = func(ctx context.Context, _ apisink.AudioChunk, s *fakeStream) error {
		if s.id == 1 {
			notifyStarted(writeStarted)
			<-writeGate.ch
			return nil
		}
		return nil
	}
	reg := metrics.New()
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{Metrics: reg})
	rt.teardownBudget = 60 * time.Millisecond

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	l2 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(2, types.PriorityText, 2))

	writeCtx, cancelWrite := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancelWrite()
	w1Ch := make(chan error, 1)
	go func() { w1Ch <- l1.Write(writeCtx, epTestChunk) }()
	awaitSignal(t, writeStarted, 2*time.Second, "stuck stream 1 write start")
	if err := receiveWithin(t, w1Ch, 2*time.Second, "stuck Write return"); !errors.Is(err, ErrSinkStuck) {
		t.Fatalf("stuck Write err = %v, want ErrSinkStuck", err)
	}
	if got := reg.Snapshot().SinkStuckEvents; got != 1 {
		t.Fatalf("SinkStuckEvents = %d, want 1", got)
	}
	leakedLease := l1.(*endpointLease)
	if !leakedLease.isLeaked() {
		t.Fatal("stuck stream must be quarantined as leaked immediately")
	}

	// Peers keep working while stream 1's write is still blocked.
	if err := l2.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("peer l2 Write: %v", err)
	}
	if err := l2.Drain(t.Context()); err != nil {
		t.Fatalf("peer l2 Drain: %v", err)
	}
	if s2, _ := ep.streamStats(2); s2.closes != 1 || s2.cancels != 0 {
		t.Fatalf("peer stream 2 stats = %+v, want closed without cancel", s2)
	}
	l2.Release()

	if err := l1.Cancel(t.Context()); err != nil {
		t.Fatalf("stuck l1 Cancel: %v", err)
	}
	l1.Release()
	// Sync the controller so the Release retention decision is applied before Close.
	waitEndpointWaiters(t, rt, 0)
	if s1, _ := ep.streamStats(1); s1.cancels != 0 || s1.closes != 0 {
		t.Fatalf("stuck stream cleanup ran while Write still blocked: %+v", s1)
	}

	// The leaked stream is excluded from live active teardown, so Close and
	// endpoint recovery are not blocked by the stuck backend op.
	closeCh := make(chan error, 1)
	go func() { closeCh <- rt.Close(t.Context()) }()
	if err := receiveWithin(t, closeCh, 2*time.Second, "runtime Close while stuck Write still blocked"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openEP, openSt, closeEP := ep.counts(); openEP != 1 || openSt != 2 || closeEP != 1 {
		t.Fatalf("counts openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/2/1", openEP, openSt, closeEP)
	}

	writeGate.close()
	waitFor(t, 2*time.Second, func() bool {
		s1, ok := ep.streamStats(1)
		return ok && s1.cancels == 1 && s1.closes == 1
	})
	s1, _ := ep.streamStats(1)
	if s1.cancels != 1 || s1.closes != 1 {
		t.Fatalf("stuck stream 1 stats = %+v, want cleanup cancel+close", s1)
	}
	requireIndexOrder(t, ep.logSnapshot(), "cancel:1", "close_stream:1")
}

func TestEndpointHigherPriorityErrBusyWaiterWaitsForSlot(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 2)
	var attempts atomic.Int32
	ep.openStreamFn = func(ctx context.Context, sc apisink.StreamConfig) (apisink.Stream, error) {
		n := attempts.Add(1)
		if n == 2 {
			return nil, apisink.ErrBusy
		}
		return ep.newStream(sc), nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}
	// Higher-priority waiter triggers ErrBusy and demotion; the active Text
	// stream is in flight and must keep running (no preemption/703).
	l2Ch := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityMessage, 2))
	waitFor(t, 2*time.Second, func() bool { return attempts.Load() == 2 })
	assertNoResult(t, l2Ch, 80*time.Millisecond, "requeued higher-priority waiter before slot free")
	select {
	case <-l1.Preempted():
		t.Fatal("active stream was preempted by requeued ErrBusy waiter")
	default:
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("OpenStream attempts while active = %d, want 2", got)
	}
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("active l1 Write after ErrBusy demotion: %v", err)
	}
	if err := l1.Drain(t.Context()); err != nil {
		t.Fatalf("l1 Drain: %v", err)
	}
	l1.Release()

	l2 := receiveWithin(t, l2Ch, 2*time.Second, "requeued Message waiter after active slot freed")
	if l2.err != nil {
		t.Fatalf("l2 Acquire: %v", l2.err)
	}
	if got := leaseStreamID(l2.lease); got != 3 {
		t.Fatalf("l2 stream ID = %d, want 3", got)
	}
	if err := l2.lease.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l2 Write: %v", err)
	}
	if err := l2.lease.Drain(t.Context()); err != nil {
		t.Fatalf("l2 Drain: %v", err)
	}
	l2.lease.Release()
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEndpointAgedErrBusyWaiterDoesNotBlockLaterPreemption(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	var attempts atomic.Int32
	ep.openStreamFn = func(ctx context.Context, sc apisink.StreamConfig) (apisink.Stream, error) {
		if attempts.Add(1) == 2 {
			return nil, apisink.ErrBusy
		}
		return ep.newStream(sc), nil
	}
	d, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
	d.agingStep = 50 * time.Millisecond
	clk := newFakeClock(time.Unix(1700000300, 0))
	d.clock = clk.Now

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}
	w2Ctx, cancelW2 := context.WithCancel(t.Context())
	w2Ch := startEndpointAcquire(w2Ctx, rt, endpointReq(2, types.PriorityMessage, 2))
	waitFor(t, 2*time.Second, func() bool { return attempts.Load() == 2 })
	waitEndpointWaiters(t, rt, 1)

	// Age the requeued MESSAGE waiter into the IMPORTANT lane.
	clk.Advance(150 * time.Millisecond)
	w3Ctx, cancelW3 := context.WithCancel(t.Context())
	w3Ch := startEndpointAcquire(w3Ctx, rt, endpointReq(3, types.PriorityImportant, 3))
	waitEndpointWaiters(t, rt, 2)

	awaitSignal(t, l1.Preempted(), 2*time.Second, "later IMPORTANT preempts despite aged waitForSlot waiter")
	cancelW2()
	cancelW3()
	if res := receiveWithin(t, w2Ch, 2*time.Second, "canceled aged waiter"); !errors.Is(res.err, context.Canceled) {
		t.Fatalf("w2 Acquire err = %v, want context.Canceled", res.err)
	}
	if res := receiveWithin(t, w3Ch, 2*time.Second, "canceled IMPORTANT waiter"); !errors.Is(res.err, context.Canceled) {
		t.Fatalf("w3 Acquire err = %v, want context.Canceled", res.err)
	}
	if err := l1.Cancel(t.Context()); err != nil {
		t.Fatalf("l1 Cancel: %v", err)
	}
	l1.Release()
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEndpointConcurrentErrBusyWaiterRequeuedAfterDemotion(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	var attempts atomic.Int32
	releaseFirst := newCloseSignal()
	defer releaseFirst.close()
	ep.openStreamFn = func(ctx context.Context, sc apisink.StreamConfig) (apisink.Stream, error) {
		switch attempts.Add(1) {
		case 2:
			for attempts.Load() < 3 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Millisecond):
				}
			}
			<-releaseFirst.ch
			return nil, apisink.ErrBusy
		case 3:
			return nil, apisink.ErrBusy
		default:
			return ep.newStream(sc), nil
		}
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}
	w2Ch := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	waitFor(t, 2*time.Second, func() bool { return attempts.Load() == 2 })
	w3Ch := startEndpointAcquire(t.Context(), rt, endpointReq(3, types.PriorityText, 3))
	waitFor(t, 2*time.Second, func() bool { return attempts.Load() == 3 })
	// Let the first ErrBusy demote the session and requeue its waiter.
	waitEndpointWaiters(t, rt, 1)

	releaseFirst.close()
	// The second concurrent open also returns ErrBusy; it must requeue rather
	// than surface a spurious ErrBusy to its caller.
	waitEndpointWaiters(t, rt, 2)
	assertNoResult(t, w2Ch, 80*time.Millisecond, "second concurrent ErrBusy waiter while active")
	assertNoResult(t, w3Ch, 80*time.Millisecond, "first ErrBusy waiter while active")

	if err := l1.Drain(t.Context()); err != nil {
		t.Fatalf("l1 Drain: %v", err)
	}
	l1.Release()

	for _, step := range []struct {
		name string
		ch   <-chan epTestAcquire
	}{
		{"second concurrent ErrBusy waiter", w2Ch},
		{"first ErrBusy waiter", w3Ch},
	} {
		res := receiveWithin(t, step.ch, 2*time.Second, step.name+" admitted after slot free")
		if res.err != nil {
			t.Fatalf("%s Acquire: %v", step.name, res.err)
		}
		if err := res.lease.Write(t.Context(), epTestChunk); err != nil {
			t.Fatalf("%s Write: %v", step.name, err)
		}
		if err := res.lease.Drain(t.Context()); err != nil {
			t.Fatalf("%s Drain: %v", step.name, err)
		}
		res.lease.Release()
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEndpointBlockingPauseJoinsBeforeCancel(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	pauseStarted := signalStarted()
	pauseGate := newCloseSignal()
	defer pauseGate.close()
	var pauseReturned atomic.Bool
	ep.pauseFn = func(ctx context.Context, s *fakeStream) error {
		if s.id == 1 {
			notifyStarted(pauseStarted)
			<-pauseGate.ch
			pauseReturned.Store(true)
		}
		return nil
	}
	var overlap atomic.Bool
	ep.cancelFn = func(ctx context.Context, s *fakeStream) error {
		if s.id == 1 && !pauseReturned.Load() {
			overlap.Store(true)
		}
		return nil
	}
	ep.closeStreamFn = func(ctx context.Context, s *fakeStream) error {
		if s.id == 1 && !pauseReturned.Load() {
			overlap.Store(true)
		}
		return nil
	}
	reg := metrics.New()
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{Metrics: reg})
	rt.teardownBudget = 60 * time.Millisecond

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	pauseCtx, cancelPause := context.WithCancel(t.Context())
	pauseCh := make(chan error, 1)
	go func() { pauseCh <- l1.Pause(pauseCtx) }()
	awaitSignal(t, pauseStarted, 2*time.Second, "blocking backend Pause start")
	cancelPause()
	err := receiveWithin(t, pauseCh, 2*time.Second, "Pause result after bounded join")
	if !errors.Is(err, ErrSinkStuck) {
		t.Fatalf("Pause err = %v, want ErrSinkStuck", err)
	}
	if got := reg.Snapshot().SinkStuckEvents; got != 1 {
		t.Fatalf("SinkStuckEvents = %d, want 1", got)
	}
	if !l1.(*endpointLease).isLeaked() {
		t.Fatal("blocked Pause did not quarantine lease as leaked")
	}
	if err := l1.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel while Pause blocked: %v", err)
	}
	l1.Release()
	if s1, _ := ep.streamStats(1); s1.cancels != 0 || s1.closes != 0 {
		t.Fatalf("backend Cancel/Close overlapped blocked Pause: %+v", s1)
	}
	if overlap.Load() {
		t.Fatal("backend Cancel/Close observed before Pause returned")
	}

	pauseGate.close()
	waitFor(t, 2*time.Second, func() bool {
		s1, ok := ep.streamStats(1)
		return ok && s1.cancels == 1 && s1.closes == 1
	})
	if overlap.Load() {
		t.Fatal("backend Cancel/Close overlapped Pause")
	}
	requireIndexOrder(t, ep.logSnapshot(), "pause:1", "cancel:1", "close_stream:1")
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEndpointNeverReturningStuckWriteSharedRecoveryAndClose(t *testing.T) {
	ep1 := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	ep2 := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	writeStarted := signalStarted()
	writeGate := newCloseSignal()
	defer writeGate.close()
	ep1.writeFn = func(ctx context.Context, _ apisink.AudioChunk, s *fakeStream) error {
		if s.id == 1 {
			notifyStarted(writeStarted)
			<-writeGate.ch
			return nil
		}
		return nil
	}
	var ep1Closed atomic.Bool
	ep1.closeEndpointFn = func(ctx context.Context) error {
		ep1Closed.Store(true)
		return nil
	}
	var factoryCalls atomic.Int32
	cfg := Config{
		SinkFactory: func(arg string) (apisink.Plugin, error) {
			factoryCalls.Add(1)
			return ep2, nil
		},
	}
	output := apisink.Config{
		Name:       "null",
		EndpointID: "speakers",
		Device:     "dev",
		Format:     epTestFormat,
	}
	reg := metrics.New()
	_, rt := newEndpointRuntimeFixture(t, ep1, output, Config{Metrics: reg, SinkFactory: cfg.SinkFactory})
	rt.teardownBudget = 50 * time.Millisecond

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	writeCtx, cancelWrite := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancelWrite()
	w1Ch := make(chan error, 1)
	go func() { w1Ch <- l1.Write(writeCtx, epTestChunk) }()
	awaitSignal(t, writeStarted, 2*time.Second, "never-returning Write start")
	if err := receiveWithin(t, w1Ch, 2*time.Second, "stuck Write result"); !errors.Is(err, ErrSinkStuck) {
		t.Fatalf("Write err = %v, want ErrSinkStuck", err)
	}
	if got := reg.Snapshot().SinkStuckEvents; got != 1 {
		t.Fatalf("SinkStuckEvents = %d, want 1", got)
	}
	if !l1.(*endpointLease).isLeaked() {
		t.Fatal("stuck Write not quarantined as leaked")
	}
	if err := l1.Cancel(t.Context()); err != nil {
		t.Fatalf("l1 Cancel: %v", err)
	}
	l1.Release()
	waitEndpointWaiters(t, rt, 0)

	// Shared peer continues while stream 1's Write never returns.
	l2 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	if err := l2.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("peer l2 Write: %v", err)
	}
	if err := l2.Drain(t.Context()); err != nil {
		t.Fatalf("peer l2 Drain: %v", err)
	}
	l2.Release()

	// DeviceLost recovery must close ep1 and open ep2 despite stream 1 stuck.
	ep1.events <- apisink.Event{Kind: apisink.EventDeviceLost, Reason: "unplugged"}
	waitFor(t, 2*time.Second, func() bool {
		_, _, closeEP := ep1.counts()
		return closeEP == 1 && ep1Closed.Load()
	})
	if s1, _ := ep1.streamStats(1); s1.cancels != 0 || s1.closes != 0 {
		t.Fatalf("stuck cleanup ran before Write returned: %+v", s1)
	}
	l3 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(3, types.PriorityText, 3))
	if err := l3.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("fresh endpoint l3 Write: %v", err)
	}
	if err := l3.Drain(t.Context()); err != nil {
		t.Fatalf("fresh endpoint l3 Drain: %v", err)
	}
	l3.Release()
	if got := factoryCalls.Load(); got != 1 {
		t.Fatalf("SinkFactory calls = %d, want 1", got)
	}

	// Runtime Close is bounded and succeeds while stream 1's Write is still blocked.
	closeCh := make(chan error, 1)
	go func() { closeCh <- rt.Close(t.Context()) }()
	if err := receiveWithin(t, closeCh, 2*time.Second, "runtime Close with never-returning Write"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openEP2, _, closeEP2 := ep2.counts(); openEP2 != 1 || closeEP2 != 1 {
		t.Fatalf("ep2 counts openEndpoint=%d closeEndpoint=%d, want 1/1", openEP2, closeEP2)
	}
	if s1, _ := ep1.streamStats(1); s1.cancels != 0 || s1.closes != 0 {
		t.Fatalf("stuck cleanup overlapped never-returning Write: %+v", s1)
	}

	writeGate.close()
	waitFor(t, 2*time.Second, func() bool {
		s1, ok := ep1.streamStats(1)
		return ok && s1.cancels == 1 && s1.closes == 1
	})
	requireIndexOrder(t, ep1.logSnapshot(), "cancel:1", "close_stream:1")
}

func TestEndpointDeviceResetRateClearedAfterReopen(t *testing.T) {
	ep1 := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
	ep2 := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
	ep3 := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
	var calls atomic.Int32
	cfg := Config{
		SinkFactory: func(arg string) (apisink.Plugin, error) {
			if calls.Add(1) == 1 {
				return ep2, nil
			}
			return ep3, nil
		},
	}
	output := apisink.Config{
		Name:       "null",
		EndpointID: "speakers",
		Device:     "dev",
		Format:     epTestFormat,
	}
	_, rt := newEndpointRuntimeFixture(t, ep1, output, cfg)

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}
	l2Ch := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	waitEndpointWaiters(t, rt, 1)

	ep1.events <- apisink.Event{Kind: apisink.EventDeviceReset, Reason: "clock change", SampleRate: 48000}
	awaitSignal(t, l1.Preempted(), 2*time.Second, "l1 reset revocation")
	l1.Cancel(t.Context())
	l1.Release()
	l2 := receiveWithin(t, l2Ch, 2*time.Second, "l2 on reset rate endpoint")
	if l2.err != nil {
		t.Fatalf("l2 Acquire: %v", l2.err)
	}
	opened2 := ep2.openedConfigs()
	if len(opened2) != 1 || opened2[0].Format.SampleRate != 48000 {
		t.Fatalf("ep2 opened configs = %+v, want reset rate 48000", opened2)
	}
	if cfgs := ep2.streamConfigs(); len(cfgs) != 1 || cfgs[0].Format.SampleRate != 22050 {
		t.Fatalf("ep2 stream configs = %+v, want nominal stream rate 22050", cfgs)
	}
	if err := l2.lease.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l2 Write: %v", err)
	}

	l3Ch := startEndpointAcquire(t.Context(), rt, endpointReq(3, types.PriorityText, 3))
	waitEndpointWaiters(t, rt, 1)
	ep2.events <- apisink.Event{Kind: apisink.EventDeviceLost, Reason: "unplugged"}
	awaitSignal(t, l2.lease.Preempted(), 2*time.Second, "l2 lost revocation")
	l2.lease.Cancel(t.Context())
	l2.lease.Release()
	l3 := receiveWithin(t, l3Ch, 2*time.Second, "l3 after reset rate cleared")
	if l3.err != nil {
		t.Fatalf("l3 Acquire: %v", l3.err)
	}
	opened3 := ep3.openedConfigs()
	if len(opened3) != 1 || opened3[0].Format.SampleRate != 22050 {
		t.Fatalf("ep3 opened configs = %+v, want configured rate 22050", opened3)
	}
	if cfgs := ep3.streamConfigs(); len(cfgs) != 1 || cfgs[0].Format.SampleRate != 22050 {
		t.Fatalf("ep3 stream configs = %+v, want 22050", cfgs)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("SinkFactory calls = %d, want 2", got)
	}
	if err := l3.lease.Drain(t.Context()); err != nil {
		t.Fatalf("l3 Drain: %v", err)
	}
	l3.lease.Release()
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEndpointSharedRequiresStreamConfigurable(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	ep.info.Caps.StreamConfigurable = false
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	l2Ch := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	waitEndpointWaiters(t, rt, 1)
	assertNoResult(t, l2Ch, 60*time.Millisecond, "second stream on shared cap with StreamConfigurable=false")
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 1 {
		t.Fatalf("counts while exclusive fallback openEndpoint=%d openStream=%d, want 1/1", openEP, openSt)
	}
	if err := l1.Drain(t.Context()); err != nil {
		t.Fatalf("l1 Drain: %v", err)
	}
	l1.Release()
	l2 := receiveWithin(t, l2Ch, 2*time.Second, "second stream after first released")
	if l2.err != nil {
		t.Fatalf("l2 Acquire: %v", l2.err)
	}
	if err := l2.lease.Drain(t.Context()); err != nil {
		t.Fatalf("l2 Drain: %v", err)
	}
	l2.lease.Release()
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEndpointReadyPrewarmFormatCompatibility(t *testing.T) {
	mismatch := epTestFormat
	mismatch.SampleRate = 48000
	t.Run("exclusive non-stream-configurable rejects mismatch", func(t *testing.T) {
		ep := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
		ep.info.Caps.StreamConfigurable = false
		_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
		if err := rt.Prewarm(t.Context(), "ep", pcm22050); err != nil {
			t.Fatalf("initial Prewarm: %v", err)
		}
		if err := rt.Prewarm(t.Context(), "ep", mismatch); !errors.Is(err, errFormatMismatchInternal) {
			t.Fatalf("mismatched Prewarm err = %v, want errFormatMismatchInternal", err)
		}
		if err := rt.Prewarm(t.Context(), "ep", pcm22050); err != nil {
			t.Fatalf("matching Prewarm: %v", err)
		}
		if err := rt.Close(t.Context()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	t.Run("stream-configurable accepts rate change", func(t *testing.T) {
		ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
		_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
		if err := rt.Prewarm(t.Context(), "ep", pcm22050); err != nil {
			t.Fatalf("initial Prewarm: %v", err)
		}
		if err := rt.Prewarm(t.Context(), "ep", mismatch); err != nil {
			t.Fatalf("stream-configurable mismatched Prewarm: %v", err)
		}
		if err := rt.Close(t.Context()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestEndpointCloseFenceTimeoutBoundedForHungOpenEndpoint(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	openStarted := signalStarted()
	openGate := newCloseSignal()
	defer openGate.close()
	ep.openEndpointFn = func(ctx context.Context, cfg apisink.Config) error {
		notifyStarted(openStarted)
		<-openGate.ch
		return nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
	rt.closeWait = 60 * time.Millisecond

	acqCh := startEndpointAcquire(t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	awaitSignal(t, openStarted, 2*time.Second, "hung OpenEndpoint start")
	closeCh := make(chan error, 1)
	go func() { closeCh <- rt.Close(t.Context()) }()
	err := receiveWithin(t, closeCh, 2*time.Second, "bounded Close with hung OpenEndpoint")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want DeadlineExceeded", err)
	}
	acq := receiveWithin(t, acqCh, 2*time.Second, "Acquire result after close fence timeout")
	if !errors.Is(acq.err, ErrShutdown) {
		t.Fatalf("Acquire err = %v, want ErrShutdown", acq.err)
	}
	if _, _, closeEP := ep.counts(); closeEP != 0 {
		t.Fatalf("CloseEndpoint ran while OpenEndpoint still hung: %d", closeEP)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("post-final Close = %v, want nil", err)
	}

	openGate.close()
	waitFor(t, 2*time.Second, func() bool {
		_, _, closeEP := ep.counts()
		return closeEP == 1
	})
}

func TestEndpointCloseFenceTimeoutBoundedForHungOpenStream(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	openStreamStarted := signalStarted()
	openStreamGate := newCloseSignal()
	defer openStreamGate.close()
	ep.openStreamFn = func(ctx context.Context, sc apisink.StreamConfig) (apisink.Stream, error) {
		notifyStarted(openStreamStarted)
		<-openStreamGate.ch
		return ep.newStream(sc), nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
	rt.closeWait = 60 * time.Millisecond

	acqCh := startEndpointAcquire(t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	awaitSignal(t, openStreamStarted, 2*time.Second, "hung OpenStream start")
	closeCh := make(chan error, 1)
	go func() { closeCh <- rt.Close(t.Context()) }()
	err := receiveWithin(t, closeCh, 2*time.Second, "bounded Close with hung OpenStream")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want DeadlineExceeded", err)
	}
	acq := receiveWithin(t, acqCh, 2*time.Second, "Acquire result after close fence timeout")
	if !errors.Is(acq.err, ErrShutdown) {
		t.Fatalf("Acquire err = %v, want ErrShutdown", acq.err)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("post-final Close = %v, want nil", err)
	}

	openStreamGate.close()
	waitFor(t, 2*time.Second, func() bool {
		s, ok := ep.streamStats(1)
		return ok && s.closes == 1
	})
}

func TestEndpointCloseWaitsForActiveTeardownBeforeCloseEndpoint(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	cancelStarted := signalStarted()
	cancelGate := newCloseSignal()
	defer cancelGate.close()
	ep.cancelFn = func(ctx context.Context, s *fakeStream) error {
		if s.id == 1 {
			notifyStarted(cancelStarted)
			<-cancelGate.ch
		}
		return nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
	rt.closeWait = 40 * time.Millisecond

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}
	closeCh := make(chan error, 1)
	go func() { closeCh <- rt.Close(t.Context()) }()
	awaitSignal(t, l1.Preempted(), 2*time.Second, "Close revocation of active stream")
	workerCh := make(chan error, 1)
	go func() {
		err := l1.Cancel(t.Context())
		l1.Release()
		workerCh <- err
	}()
	awaitSignal(t, cancelStarted, 2*time.Second, "active stream Cancel start")

	// Active stream teardown exceeds closeWait but is within its own teardown
	// budget: Close must keep waiting instead of fencing and skipping
	// CloseEndpoint.
	assertNoResult(t, closeCh, 100*time.Millisecond, "Close during active stream Cancel/Close")
	if _, _, closeEP := ep.counts(); closeEP != 0 {
		t.Fatalf("CloseEndpoint called while active stream still closing: %d", closeEP)
	}

	cancelGate.close()
	if err := receiveWithin(t, workerCh, 2*time.Second, "active stream terminal Cancel/Release"); err != nil {
		t.Fatalf("l1 Cancel: %v", err)
	}
	if err := receiveWithin(t, closeCh, 2*time.Second, "Close after active stream teardown"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openEP, _, closeEP := ep.counts(); openEP != 1 || closeEP != 1 {
		t.Fatalf("counts openEndpoint=%d closeEndpoint=%d, want 1/1", openEP, closeEP)
	}
	if s1, _ := ep.streamStats(1); s1.cancels != 1 || s1.closes != 1 {
		t.Fatalf("stream 1 stats = %+v, want cancel+close", s1)
	}
	requireIndexOrder(t, ep.logSnapshot(), "cancel:1", "close_stream:1", "close_endpoint")
}

func TestEndpointPostDemotionLaterHigherPriorityPreemptsActive(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	var attempts atomic.Int32
	pendingStarted := signalStarted()
	pendingGate := newCloseSignal()
	defer pendingGate.close()
	ep.openStreamFn = func(ctx context.Context, sc apisink.StreamConfig) (apisink.Stream, error) {
		switch attempts.Add(1) {
		case 2:
			notifyStarted(pendingStarted)
			<-pendingGate.ch
			return ep.newStream(sc), nil
		case 3:
			return nil, apisink.ErrBusy
		default:
			return ep.newStream(sc), nil
		}
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}

	// Waiter 2 is an in-flight OpenStream on the shared endpoint when waiter 3
	// hits ErrBusy and demotes the endpoint.
	w2Ch := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	awaitSignal(t, pendingStarted, 2*time.Second, "in-flight OpenStream start")
	w3Ch := startEndpointAcquire(t.Context(), rt, endpointReq(3, types.PriorityMessage, 3))
	waitFor(t, 2*time.Second, func() bool { return attempts.Load() == 3 })
	waitEndpointWaiters(t, rt, 1)

	pendingGate.close()
	w2 := receiveWithin(t, w2Ch, 2*time.Second, "in-flight stream 2 result after demotion")
	if w2.err != nil {
		t.Fatalf("w2 Acquire: %v", w2.err)
	}
	// The requeued higher-priority ErrBusy waiter waits for a slot and must not
	// preempt either the pre-existing or the just-completed in-flight stream.
	assertNoResult(t, w3Ch, 80*time.Millisecond, "requeued ErrBusy waiter before slot free")
	select {
	case <-l1.Preempted():
		t.Fatal("demotion requeue preempted pre-existing active stream")
	default:
	}
	select {
	case <-w2.lease.Preempted():
		t.Fatal("demotion requeue preempted in-flight OpenStream stream")
	default:
	}

	// Free the in-flight loop before a later higher-priority waiter arrives.
	if err := w2.lease.Drain(t.Context()); err != nil {
		t.Fatalf("w2 Drain: %v", err)
	}
	w2.lease.Release()

	l4Ch := startEndpointAcquire(t.Context(), rt, endpointReq(4, types.PriorityImportant, 4))
	awaitSignal(t, l1.Preempted(), 2*time.Second, "later IMPORTANT waiter preempts long TEXT stream")
	if err := l1.Cancel(t.Context()); err != nil {
		t.Fatalf("l1 Cancel: %v", err)
	}
	l1.Release()
	l4 := receiveWithin(t, l4Ch, 2*time.Second, "later IMPORTANT waiter admission")
	if l4.err != nil {
		t.Fatalf("l4 Acquire: %v", l4.err)
	}
	if got := leaseStreamID(l4.lease); got != 4 {
		t.Fatalf("l4 stream ID = %d, want 4", got)
	}
	if err := l4.lease.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l4 Write: %v", err)
	}
	if err := l4.lease.Drain(t.Context()); err != nil {
		t.Fatalf("l4 Drain: %v", err)
	}
	l4.lease.Release()

	// The original requeued waiter is admitted once the slot is free again.
	w3 := receiveWithin(t, w3Ch, 2*time.Second, "requeued waiter admitted after slot frees")
	if w3.err != nil {
		t.Fatalf("w3 Acquire: %v", w3.err)
	}
	if err := w3.lease.Drain(t.Context()); err != nil {
		t.Fatalf("w3 Drain: %v", err)
	}
	w3.lease.Release()
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEndpointExclusiveStuckStreamQuarantinesQueuedAdmission(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
	writeStarted := signalStarted()
	writeGate := newCloseSignal()
	defer writeGate.close()
	ep.writeFn = func(ctx context.Context, _ apisink.AudioChunk, s *fakeStream) error {
		if s.id == 1 {
			notifyStarted(writeStarted)
			<-writeGate.ch
			return nil
		}
		return nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
	rt.teardownBudget = 50 * time.Millisecond

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	writeCtx, cancelWrite := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancelWrite()
	w1Ch := make(chan error, 1)
	go func() { w1Ch <- l1.Write(writeCtx, epTestChunk) }()
	awaitSignal(t, writeStarted, 2*time.Second, "exclusive stuck write start")
	if err := receiveWithin(t, w1Ch, 2*time.Second, "exclusive stuck Write return"); !errors.Is(err, ErrSinkStuck) {
		t.Fatalf("exclusive stuck Write err = %v, want ErrSinkStuck", err)
	}
	if err := l1.Cancel(t.Context()); err != nil {
		t.Fatalf("stuck l1 Cancel: %v", err)
	}
	l1.Release()
	waitEndpointWaiters(t, rt, 0)

	l2Ch := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	waitEndpointWaiters(t, rt, 1)
	assertNoResult(t, l2Ch, 60*time.Millisecond, "exclusive queued waiter while stuck slot quarantined")
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 1 {
		t.Fatalf("counts while exclusive slot quarantined openEndpoint=%d openStream=%d, want 1/1", openEP, openSt)
	}

	writeGate.close()
	l2 := receiveWithin(t, l2Ch, 2*time.Second, "exclusive queued waiter after stuck cleanup")
	if l2.err != nil {
		t.Fatalf("l2 Acquire: %v", l2.err)
	}
	if got := leaseStreamID(l2.lease); got != 2 {
		t.Fatalf("l2 stream ID = %d, want 2", got)
	}
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 2 {
		t.Fatalf("counts after cleanup openEndpoint=%d openStream=%d, want 1/2", openEP, openSt)
	}
	if err := l2.lease.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l2 Write: %v", err)
	}
	if err := l2.lease.Drain(t.Context()); err != nil {
		t.Fatalf("l2 Drain: %v", err)
	}
	l2.lease.Release()

	s1, _ := ep.streamStats(1)
	if s1.cancels != 1 || s1.closes != 1 {
		t.Fatalf("stuck stream 1 stats = %+v, want cleanup cancel+close", s1)
	}
	s2, _ := ep.streamStats(2)
	if s2.closes != 1 {
		t.Fatalf("stream 2 stats = %+v, want closed", s2)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, _, closeEP := ep.counts(); closeEP != 1 {
		t.Fatalf("closeEndpoint calls = %d, want 1", closeEP)
	}
}

func TestEndpointSharedCancelFailureMarksLeakedAndRetainsSlot(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 2)
	errCancel := errors.New("shared cancel failed")
	ep.cancelFn = func(ctx context.Context, s *fakeStream) error {
		if s.id == 1 {
			return errCancel
		}
		return nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	l2 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}
	if err := l2.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l2 Write: %v", err)
	}
	if err := l1.Cancel(t.Context()); !errors.Is(err, errCancel) {
		t.Fatalf("l1 Cancel err = %v, want %v", err, errCancel)
	}
	if !l1.(*endpointLease).isLeaked() {
		t.Fatal("l1 not marked leaked after Cancel failure")
	}
	l1.Release()

	// Peer stream continues normally; its slot is released on Release.
	if err := l2.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("peer l2 Write after l1 cancel failure: %v", err)
	}
	if err := l2.Drain(t.Context()); err != nil {
		t.Fatalf("peer l2 Drain: %v", err)
	}
	l2.Release()
	waitEndpointWaiters(t, rt, 0)

	// The leaked slot still consumes one of MaxStreams=2, leaving room for one
	// more stream but not two.
	l3 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(3, types.PriorityText, 3))
	if err := l3.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l3 Write: %v", err)
	}
	if err := l3.Drain(t.Context()); err != nil {
		t.Fatalf("l3 Drain: %v", err)
	}
	l4Ctx, cancelL4 := context.WithCancel(t.Context())
	l4Ch := startEndpointAcquire(l4Ctx, rt, endpointReq(4, types.PriorityText, 4))
	waitEndpointWaiters(t, rt, 1)
	assertNoResult(t, l4Ch, 60*time.Millisecond, "l4 while leaked slot + l3 fill MaxStreams")
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 3 {
		t.Fatalf("counts before l4 cancel openEndpoint=%d openStream=%d, want 1/3", openEP, openSt)
	}
	cancelL4()
	l4Res := receiveWithin(t, l4Ch, 2*time.Second, "canceled l4 waiter")
	if !errors.Is(l4Res.err, context.Canceled) {
		t.Fatalf("l4 Acquire err = %v, want context.Canceled", l4Res.err)
	}
	l3.Release()

	if openEP, openSt, closeEP := ep.counts(); openEP != 1 || openSt != 3 || closeEP != 0 {
		t.Fatalf("counts before Close openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/3/0", openEP, openSt, closeEP)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openEP, openSt, closeEP := ep.counts(); openEP != 1 || openSt != 3 || closeEP != 1 {
		t.Fatalf("final counts openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/3/1", openEP, openSt, closeEP)
	}
	s1, _ := ep.streamStats(1)
	if s1.cancels != 1 || s1.closes != 0 {
		t.Fatalf("leaked stream 1 stats = %+v, want one failed cancel and no close", s1)
	}
	s2, _ := ep.streamStats(2)
	if s2.cancels != 0 || s2.closes != 1 {
		t.Fatalf("peer stream 2 stats = %+v", s2)
	}
	s3, _ := ep.streamStats(3)
	if s3.closes != 1 {
		t.Fatalf("stream 3 stats = %+v, want closed", s3)
	}
}

func TestEndpointExclusiveTeardownFailureReopensFreshEndpoint(t *testing.T) {
	ep1 := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
	ep2 := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
	errCancel := errors.New("exclusive cancel failed")
	ep1.cancelFn = func(ctx context.Context, s *fakeStream) error {
		if s.id == 1 {
			return errCancel
		}
		return nil
	}
	var ep1Closed atomic.Bool
	var openedBeforeClose atomic.Bool
	ep1.closeEndpointFn = func(ctx context.Context) error {
		ep1Closed.Store(true)
		return nil
	}
	ep2.openEndpointFn = func(ctx context.Context, cfg apisink.Config) error {
		if !ep1Closed.Load() {
			openedBeforeClose.Store(true)
		}
		return nil
	}
	var factoryMu sync.Mutex
	var factoryArgs []string
	cfg := Config{
		SinkFactory: func(arg string) (apisink.Plugin, error) {
			factoryMu.Lock()
			factoryArgs = append(factoryArgs, arg)
			factoryMu.Unlock()
			return ep2, nil
		},
	}
	output := apisink.Config{
		Name:       "null",
		EndpointID: "speakers",
		Device:     "dev",
		Format:     epTestFormat,
	}
	_, rt := newEndpointRuntimeFixture(t, ep1, output, cfg)

	l1 := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l1.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("l1 Write: %v", err)
	}
	waiterCh := startEndpointAcquire(t.Context(), rt, endpointReq(2, types.PriorityText, 2))
	waitEndpointWaiters(t, rt, 1)

	if err := l1.Cancel(t.Context()); !errors.Is(err, errCancel) {
		t.Fatalf("l1 Cancel err = %v, want %v", err, errCancel)
	}
	if !l1.(*endpointLease).isLeaked() {
		t.Fatal("l1 not marked leaked after teardown failure")
	}
	l1.Release()

	waiter := receiveWithin(t, waiterCh, 2*time.Second, "queued waiter after exclusive teardown recovery")
	if waiter.err != nil {
		t.Fatalf("queued waiter Acquire: %v", waiter.err)
	}
	if got := leaseClient(waiter.lease); got != 2 {
		t.Fatalf("reopened waiter client = %d, want 2", got)
	}
	if !ep1Closed.Load() {
		t.Fatal("ep1 not closed before ep2 open")
	}
	if openedBeforeClose.Load() {
		t.Fatal("ep2 opened before ep1 CloseEndpoint completed")
	}
	factoryMu.Lock()
	gotArgs := append([]string(nil), factoryArgs...)
	factoryMu.Unlock()
	if !slices.Equal(gotArgs, []string{"null"}) {
		t.Fatalf("SinkFactory args = %v, want [null]", gotArgs)
	}
	opened2 := ep2.openedConfigs()
	if len(opened2) != 1 || opened2[0].Name != "null" ||
		opened2[0].EndpointID != "speakers" || opened2[0].Device != "dev" ||
		opened2[0].Format != epTestFormat {
		t.Fatalf("ep2 opened configs = %+v", opened2)
	}
	if cfgs := ep2.streamConfigs(); len(cfgs) != 1 || cfgs[0].Format != epTestFormat {
		t.Fatalf("ep2 stream configs = %+v", cfgs)
	}
	s1, _ := ep1.streamStats(1)
	if s1.cancels != 1 || s1.closes != 0 {
		t.Fatalf("stream 1 stats = %+v, want failed cancel and no close", s1)
	}
	requireIndexOrder(t, ep1.logSnapshot(), "open_endpoint", "open_stream:1", "close_endpoint")
	if err := waiter.lease.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("waiter Write: %v", err)
	}
	if err := waiter.lease.Drain(t.Context()); err != nil {
		t.Fatalf("waiter Drain: %v", err)
	}
	waiter.lease.Release()
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openEP1, _, closeEP1 := ep1.counts(); openEP1 != 1 || closeEP1 != 1 {
		t.Fatalf("ep1 counts open=%d close=%d, want 1/1", openEP1, closeEP1)
	}
	if openEP2, openSt2, closeEP2 := ep2.counts(); openEP2 != 1 || openSt2 != 1 || closeEP2 != 1 {
		t.Fatalf("ep2 counts openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/1/1", openEP2, openSt2, closeEP2)
	}
}

func TestEndpointCloseFencingOpenStream(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	openStreamStarted := signalStarted()
	openStreamGate := newCloseSignal()
	closeStreamStarted := signalStarted()
	closeStreamGate := newCloseSignal()
	defer openStreamGate.close()
	defer closeStreamGate.close()
	ep.openStreamFn = func(ctx context.Context, sc apisink.StreamConfig) (apisink.Stream, error) {
		notifyStarted(openStreamStarted)
		<-openStreamGate.ch
		return ep.newStream(sc), nil
	}
	ep.closeStreamFn = func(ctx context.Context, s *fakeStream) error {
		if s.id == 1 {
			notifyStarted(closeStreamStarted)
			<-closeStreamGate.ch
		}
		return nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	acqCh := startEndpointAcquire(t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	awaitSignal(t, openStreamStarted, 2*time.Second, "OpenStream start")

	closeCh := make(chan error, 1)
	go func() { closeCh <- rt.Close(t.Context()) }()
	// Close request is received while OpenStream is still blocked; fencing waits
	// and the waiter only learns about shutdown once OpenStream returns.
	assertNoResult(t, acqCh, 60*time.Millisecond, "Acquire while Close fences in-flight OpenStream")
	assertNoResult(t, closeCh, 60*time.Millisecond, "Close while OpenStream blocked")
	if _, _, closeEP := ep.counts(); closeEP != 0 {
		t.Fatalf("CloseEndpoint called while OpenStream blocked: %d", closeEP)
	}

	openStreamGate.close()
	acq := receiveWithin(t, acqCh, 2*time.Second, "Acquire result after OpenStream released")
	if !errors.Is(acq.err, ErrShutdown) {
		t.Fatalf("Acquire err = %v, want ErrShutdown", acq.err)
	}
	if acq.lease != nil {
		t.Fatalf("Acquire returned lease %v after shutdown", acq.lease)
	}
	awaitSignal(t, closeStreamStarted, 2*time.Second, "discarded stream Close start")
	assertNoResult(t, closeCh, 60*time.Millisecond, "Close while discarded stream Close blocked")
	if _, _, closeEP := ep.counts(); closeEP != 0 {
		t.Fatalf("CloseEndpoint called while discarded stream Close blocked: %d", closeEP)
	}

	closeStreamGate.close()
	if err := receiveWithin(t, closeCh, 2*time.Second, "Close after discarded stream Close completed"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openEP, openSt, closeEP := ep.counts(); openEP != 1 || openSt != 1 || closeEP != 1 {
		t.Fatalf("counts openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/1/1", openEP, openSt, closeEP)
	}
	s, ok := ep.streamStats(1)
	if !ok || s.closes != 1 {
		t.Fatalf("stream 1 stats = %+v ok=%v, want one close", s, ok)
	}
	requireIndexOrder(t, ep.logSnapshot(), "open_stream:1", "close_stream:1", "close_endpoint")
}

func TestEndpointCloseFencingOpenEndpoint(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	openStarted := signalStarted()
	openGate := newCloseSignal()
	defer openGate.close()
	var openCompleted atomic.Bool
	ep.openEndpointFn = func(ctx context.Context, cfg apisink.Config) error {
		notifyStarted(openStarted)
		<-openGate.ch
		openCompleted.Store(true)
		return nil
	}
	var closeBeforeOpen atomic.Bool
	ep.closeEndpointFn = func(ctx context.Context) error {
		if !openCompleted.Load() {
			closeBeforeOpen.Store(true)
		}
		return nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	acqCh := startEndpointAcquire(t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	awaitSignal(t, openStarted, 2*time.Second, "OpenEndpoint start")
	closeCh := make(chan error, 1)
	go func() { closeCh <- rt.Close(t.Context()) }()

	acq := receiveWithin(t, acqCh, 2*time.Second, "Acquire result while OpenEndpoint fenced")
	if !errors.Is(acq.err, ErrShutdown) {
		t.Fatalf("Acquire err = %v, want ErrShutdown", acq.err)
	}
	assertNoResult(t, closeCh, 60*time.Millisecond, "Close while OpenEndpoint blocked")
	if _, _, closeEP := ep.counts(); closeEP != 0 {
		t.Fatalf("CloseEndpoint called while OpenEndpoint blocked: %d", closeEP)
	}

	openGate.close()
	if err := receiveWithin(t, closeCh, 2*time.Second, "Close after OpenEndpoint returned"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !openCompleted.Load() {
		t.Fatal("OpenEndpoint did not complete")
	}
	if closeBeforeOpen.Load() {
		t.Fatal("CloseEndpoint ran before OpenEndpoint returned")
	}
	if openEP, openSt, closeEP := ep.counts(); openEP != 1 || openSt != 0 || closeEP != 1 {
		t.Fatalf("counts openEndpoint=%d openStream=%d closeEndpoint=%d, want 1/0/1", openEP, openSt, closeEP)
	}
}

func TestEndpointCloseEndpointTimeoutBoundedByIdCloseWait(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	closeStarted := signalStarted()
	closeGate := newCloseSignal()
	defer closeGate.close()
	ep.closeEndpointFn = func(ctx context.Context) error {
		notifyStarted(closeStarted)
		<-closeGate.ch
		return nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})
	rt.closeWait = 50 * time.Millisecond

	l := mustEndpointAcquire(t, t.Context(), rt, endpointReq(1, types.PriorityText, 1))
	if err := l.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	l.Release()
	waitEndpointWaiters(t, rt, 0)

	closeCh := make(chan error, 1)
	go func() { closeCh <- rt.Close(t.Context()) }()
	awaitSignal(t, closeStarted, 2*time.Second, "CloseEndpoint start")
	err := receiveWithin(t, closeCh, time.Second, "bounded runtime Close result")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want DeadlineExceeded", err)
	}
	if _, _, closeEP := ep.counts(); closeEP != 1 {
		t.Fatalf("CloseEndpoint calls = %d, want 1", closeEP)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("post-final Close = %v, want nil (idempotent)", err)
	}
	closeGate.close()
}

func TestEndpointPrewarmSingleFlight(t *testing.T) {
	ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
	openStarted := signalStarted()
	openGate := newCloseSignal()
	defer openGate.close()
	ep.openEndpointFn = func(ctx context.Context, cfg apisink.Config) error {
		notifyStarted(openStarted)
		<-openGate.ch
		return nil
	}
	_, rt := newEndpointRuntimeFixture(t, ep, apisink.Config{}, Config{})

	const n = 4
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() { errs <- rt.Prewarm(t.Context(), "ep", pcm22050) }()
	}
	awaitSignal(t, openStarted, 2*time.Second, "prewarm OpenEndpoint start")
	waitFor(t, 2*time.Second, func() bool { return rt.prewarmsCount() == n })
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 0 {
		t.Fatalf("counts while prewarm open blocked openEndpoint=%d openStream=%d, want 1/0", openEP, openSt)
	}
	select {
	case err := <-errs:
		t.Fatalf("Prewarm returned before OpenEndpoint released: %v", err)
	default:
	}

	openGate.close()
	for i := 0; i < n; i++ {
		if err := receiveWithin(t, errs, 2*time.Second, "Prewarm result"); err != nil {
			t.Fatalf("Prewarm %d: %v", i, err)
		}
	}
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 0 {
		t.Fatalf("counts after prewarm openEndpoint=%d openStream=%d, want 1/0", openEP, openSt)
	}

	l := mustEndpointAcquire(t, t.Context(), rt, endpointReq(7, types.PriorityText, 7))
	if err := l.Write(t.Context(), epTestChunk); err != nil {
		t.Fatalf("Write after prewarm: %v", err)
	}
	if err := l.Drain(t.Context()); err != nil {
		t.Fatalf("Drain after prewarm: %v", err)
	}
	l.Release()
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 1 {
		t.Fatalf("counts after Acquire openEndpoint=%d openStream=%d, want 1/1", openEP, openSt)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if openEP, _, closeEP := ep.counts(); openEP != 1 || closeEP != 1 {
		t.Fatalf("final counts openEndpoint=%d closeEndpoint=%d, want 1/1", openEP, closeEP)
	}
}

func TestBuildAutoCandidatesWithEndpoints(t *testing.T) {
	plugin := func() apisink.Plugin { return &hookSink{} }
	t.Run("kind order then declaration order", func(t *testing.T) {
		sinks := map[string]apisink.Plugin{
			"null-a":     plugin(),
			"alsa-2":     plugin(),
			"alsa-1":     plugin(),
			"pw":         plugin(),
			"jack":       plugin(),
			"weird":      plugin(),
			"ghost":      plugin(),
			"rest-alsa":  plugin(),
			"rest-null":  plugin(),
			"rest-unset": plugin(),
		}
		outputs := map[string]apisink.Config{
			"rest-alsa": {Name: "alsa"},
			"rest-null": {Name: "null"},
		}
		kinds := map[string]string{
			"null-a": "null",
			"alsa-2": "alsa",
			"alsa-1": "alsa",
			"pw":     "pipewire",
			"jack":   "jack2",
			"weird":  "weird",
		}
		order := []string{"null-a", "alsa-2", "alsa-1", "pw", "jack", "weird", "missing", "alsa-2"}
		got := buildAutoCandidatesWithEndpoints(sinks, outputs, kinds, order)
		want := []string{"pw", "alsa-2", "alsa-1", "rest-alsa", "jack", "null-a", "rest-null"}
		if !slices.Equal(got, want) {
			t.Fatalf("auto candidates = %v, want %v", got, want)
		}
	})

	t.Run("legacy fallback without endpoint metadata", func(t *testing.T) {
		sinks := map[string]apisink.Plugin{
			"null":     plugin(),
			"alsa":     plugin(),
			"jack2":    plugin(),
			"pipewire": plugin(),
			"extra":    plugin(),
		}
		outputs := map[string]apisink.Config{
			"pipewire": {Name: "pipewire"},
			"alsa":     {Name: "alsa"},
			"jack2":    {Name: "jack2"},
			"null":     {Name: "null"},
		}
		got := buildAutoCandidatesWithEndpoints(sinks, outputs, nil, nil)
		want := []string{"pipewire", "alsa", "jack2", "null"}
		if !slices.Equal(got, want) {
			t.Fatalf("legacy auto candidates = %v, want %v", got, want)
		}
	})

	t.Run("declaration order alone expands by kind", func(t *testing.T) {
		sinks := map[string]apisink.Plugin{
			"a": plugin(),
			"b": plugin(),
			"c": plugin(),
		}
		outputs := map[string]apisink.Config{
			"a": {Name: "alsa"},
			"b": {Name: "null"},
			"c": {Name: "pipewire"},
		}
		got := buildAutoCandidatesWithEndpoints(sinks, outputs, nil, []string{"c", "a", "b"})
		want := []string{"c", "a", "b"}
		if !slices.Equal(got, want) {
			t.Fatalf("auto candidates = %v, want %v", got, want)
		}
	})

	t.Run("unknown kinds are omitted", func(t *testing.T) {
		sinks := map[string]apisink.Plugin{
			"weird": plugin(),
			"null":  plugin(),
		}
		kinds := map[string]string{"weird": "weird", "null": "null"}
		got := buildAutoCandidatesWithEndpoints(sinks, nil, kinds, []string{"weird", "null"})
		want := []string{"null"}
		if !slices.Equal(got, want) {
			t.Fatalf("auto candidates = %v, want %v", got, want)
		}
	})
}

type sharedLegacySink struct {
	*hookSink
}

func (s *sharedLegacySink) Info() apisink.Info {
	return apisink.Info{
		Name: "null",
		Caps: apisink.Caps{Concurrency: apisink.ConcurrencyShared, MaxStreams: 4},
	}
}

func TestDispatcherEndpointWiringAndLegacyFallback(t *testing.T) {
	t.Run("endpoint and legacy plugin routing", func(t *testing.T) {
		ep := newFakeEndpoint(apisink.ConcurrencyShared, 0)
		legacy := &hookSink{name: "null"}
		cfg := Config{
			EndpointKinds: map[string]string{"ep-a": "null", "legacy": "null"},
			EndpointOrder: []string{"ep-a", "legacy"},
		}
		d, err := New(
			NewFakeRouter(),
			map[string]apisink.Plugin{"ep-a": ep, "legacy": legacy},
			map[string]apisink.Config{
				"ep-a":   {Name: "null", EndpointID: "ep-a"},
				"legacy": {Name: "null", EndpointID: "legacy"},
			},
			Defaults{Engine: "fake", OutputModule: AutoOutputModule},
			cfg,
			dispatchtest.DiscardLogger(),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = shutdownDispatcher(d, ctx)
		})
		if want := []string{"ep-a", "legacy"}; !slices.Equal(d.autoCandidates, want) {
			t.Fatalf("autoCandidates = %v, want %v", d.autoCandidates, want)
		}
		if _, ok := d.endpointRuntimeFor("ep-a"); !ok {
			t.Fatal("ep-a not wired as endpoint runtime")
		}
		if _, ok := d.arbiters["ep-a"]; ok {
			t.Fatal("ep-a unexpectedly present in legacy arbiters")
		}
		if _, ok := d.endpointRuntimeFor("legacy"); ok {
			t.Fatal("legacy plugin unexpectedly wired as endpoint runtime")
		}
		arb, ok := d.arbiters["legacy"]
		if !ok || arb == nil {
			t.Fatal("legacy plugin missing from legacy arbiters")
		}
		l, err := arb.Acquire(t.Context(), LeaseRequest{Module: "legacy", Priority: types.PriorityText, Format: epTestFormat})
		if err != nil {
			t.Fatalf("legacy arbiter Acquire: %v", err)
		}
		if err := l.Drain(t.Context()); err != nil {
			t.Fatalf("legacy arbiter Drain: %v", err)
		}
		l.Release()
	})

	t.Run("shared legacy plugin warns once and stays exclusive", func(t *testing.T) {
		legacy := &sharedLegacySink{hookSink: &hookSink{name: "null"}}
		logBuf := &syncBuffer{}
		logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		d, err := New(
			NewFakeRouter(),
			map[string]apisink.Plugin{"shared": legacy},
			map[string]apisink.Config{"shared": {Name: "null", EndpointID: "shared"}},
			Defaults{Engine: "fake", OutputModule: "shared"},
			Config{},
			logger,
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = shutdownDispatcher(d, ctx)
		})
		if _, ok := d.endpointRuntimeFor("shared"); ok {
			t.Fatal("shared legacy plugin was wired to endpoint runtime")
		}
		if arb := d.arbiters["shared"]; arb == nil {
			t.Fatal("shared legacy plugin missing from legacy arbiters")
		}
		logged := logBuf.String()
		if !strings.Contains(logged, "ConcurrencyShared") || !strings.Contains(logged, "sink.Endpoint") {
			t.Fatalf("legacy shared warning missing from logs: %q", logged)
		}
	})
}

// countingWedgeRouter implements WedgeRestarter (client-bound) on top of
// FakeRouter and counts both the client-bound and legacy wedge signals.
type countingWedgeRouter struct {
	*FakeRouter
	mu           sync.Mutex
	clientWedges int
	legacyWedges int
}

func (r *countingWedgeRouter) RestartOnWedgeClient(engine string, client SynthClient) {
	r.mu.Lock()
	r.clientWedges++
	r.mu.Unlock()
}

func (r *countingWedgeRouter) RestartOnWedge(engine string) {
	r.mu.Lock()
	r.legacyWedges++
	r.mu.Unlock()
}

func (r *countingWedgeRouter) wedgeCounts() (client, legacy int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clientWedges, r.legacyWedges
}

func TestOutputAdmissionWaitDoesNotTriggerEngineWedge(t *testing.T) {
	// Regression: the per-chunk receive watchdog must not stay armed while the
	// worker waits for output admission (OpenEndpoint/OpenStream/Write). A slow
	// endpoint open + write must not look like an engine wedge.
	chunks := []*enginev1.AudioChunk{
		{Pcm: []byte{0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE},
		{Pcm: []byte{1, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE},
	}
	client := &FakeSynthClient{Chunks: chunks}
	router := &countingWedgeRouter{FakeRouter: NewFakeRouter().AddEngine("fake", client)}

	ep := newFakeEndpoint(apisink.ConcurrencyExclusive, 0)
	ep.openEndpointFn = func(ctx context.Context, cfg apisink.Config) error {
		select {
		case <-time.After(200 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ep.writeFn = func(ctx context.Context, _ apisink.AudioChunk, s *fakeStream) error {
		select {
		case <-time.After(200 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	d, err := New(
		router,
		map[string]apisink.Plugin{"ep": ep},
		map[string]apisink.Config{"ep": {Name: "null", EndpointID: "ep", Format: epTestFormat}},
		Defaults{Engine: "fake", OutputModule: "ep"},
		Config{
			FirstChunkDeadline: 2 * time.Second,
			InterChunkDeadline: 80 * time.Millisecond,
			IdleTTL:            2 * time.Second,
		},
		dispatchtest.DiscardLogger(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = shutdownDispatcher(d, ctx)
	})

	events := dispatchtest.NewRecordingEvents(16)
	if err := d.Enqueue(t.Context(), Request{
		ClientID: 1, Priority: types.PriorityText, Engine: "fake", Voice: "v",
		OutputMod: "ep", Text: "slow admission must not wedge", MessageID: 1, Events: events,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	got := collectWedgeEvents(t, events, 3*time.Second)
	seenBegin := false
	for _, ev := range got {
		if ev.Kind == "begin" {
			seenBegin = true
		}
		if ev.Kind == "error" {
			t.Fatalf("unexpected error event during slow admission: %v", ev.Err)
		}
	}
	if !seenBegin {
		t.Fatalf("events = %v, want BEGIN", got)
	}
	if last := got[len(got)-1]; last.Kind != "end" {
		t.Fatalf("last event = %v, want END", last)
	}
	if clientW, legacyW := router.wedgeCounts(); clientW != 0 || legacyW != 0 {
		t.Fatalf("wedge restart calls client=%d legacy=%d, want 0/0", clientW, legacyW)
	}
	if got := client.SynthCount(); got != 1 {
		t.Fatalf("Synthesize calls = %d, want 1", got)
	}
	if openEP, openSt, _ := ep.counts(); openEP != 1 || openSt != 1 {
		t.Fatalf("counts openEndpoint=%d openStream=%d, want 1/1", openEP, openSt)
	}
	stats, ok := ep.streamStats(1)
	if !ok || stats.writes != len(chunks) {
		t.Fatalf("stream 1 stats = %+v ok=%v, want %d writes", stats, ok, len(chunks))
	}
}
