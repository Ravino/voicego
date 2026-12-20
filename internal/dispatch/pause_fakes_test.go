package dispatch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apisink "voicego/pkg/api/sink"
)

// recEvent is one lifecycle callback observed by pauseEventRecorder.
type recEvent struct {
	kind string
	id   types.MessageID
	err  error
}

func (e recEvent) String() string {
	if e.err != nil {
		return e.kind + ":" + e.err.Error()
	}
	return e.kind
}

// pauseEventRecorder is an EventSink + PauseEventSink that records every
// callback in order and can invoke hooks on OnBegin/OnPause (outside its lock).
type pauseEventRecorder struct {
	mu       sync.Mutex
	events   []recEvent
	onBegin  func(types.MessageID)
	onPause  func(types.MessageID)
	onResume func(types.MessageID)
}

func newPauseEventRecorder() *pauseEventRecorder { return &pauseEventRecorder{} }

func (r *pauseEventRecorder) push(ev recEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *pauseEventRecorder) OnBegin(id types.MessageID) {
	r.push(recEvent{kind: "begin", id: id})
	if r.onBegin != nil {
		r.onBegin(id)
	}
}

func (r *pauseEventRecorder) OnEnd(id types.MessageID) { r.push(recEvent{kind: "end", id: id}) }

func (r *pauseEventRecorder) OnCancel(id types.MessageID) { r.push(recEvent{kind: "cancel", id: id}) }

func (r *pauseEventRecorder) OnIndexMark(id types.MessageID, name string) {
	r.push(recEvent{kind: "mark:" + name, id: id})
}

func (r *pauseEventRecorder) OnError(id types.MessageID, err error) {
	r.push(recEvent{kind: "error", id: id, err: err})
}

func (r *pauseEventRecorder) OnPause(id types.MessageID) {
	r.push(recEvent{kind: "pause", id: id})
	if r.onPause != nil {
		r.onPause(id)
	}
}

func (r *pauseEventRecorder) OnResume(id types.MessageID) {
	r.push(recEvent{kind: "resume", id: id})
	if r.onResume != nil {
		r.onResume(id)
	}
}

var _ PauseEventSink = (*pauseEventRecorder)(nil)

func (r *pauseEventRecorder) snapshot() []recEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recEvent, len(r.events))
	copy(out, r.events)
	return out
}

func (r *pauseEventRecorder) kindsFor(id types.MessageID) []string {
	var out []string
	for _, ev := range r.snapshot() {
		if ev.id == id {
			out = append(out, ev.kind)
		}
	}
	return out
}

func (r *pauseEventRecorder) allKinds() []string {
	var out []string
	for _, ev := range r.snapshot() {
		out = append(out, ev.kind)
	}
	return out
}

func (r *pauseEventRecorder) errorsFor(id types.MessageID) []error {
	var out []error
	for _, ev := range r.snapshot() {
		if ev.id == id && ev.err != nil {
			out = append(out, ev.err)
		}
	}
	return out
}

// waitTerminal waits until id has observed a terminal event (end/cancel/error).
func (r *pauseEventRecorder) waitTerminal(t *testing.T, id types.MessageID) {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool {
		for _, ev := range r.snapshot() {
			if ev.id != id {
				continue
			}
			if ev.kind == "end" || ev.kind == "cancel" || ev.kind == "error" {
				return true
			}
		}
		return false
	})
}

func (r *pauseEventRecorder) waitKind(t *testing.T, id types.MessageID, kind string) {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool {
		for _, k := range r.kindsFor(id) {
			if k == kind {
				return true
			}
		}
		return false
	})
}

// pauseSink is a pkg/api/sink.Plugin + PauseController (+ EventSource) used by
// the pause tests. It records every device operation in order.
type pauseSink struct {
	mu sync.Mutex

	events []string

	openCalls   int
	writes      int
	pauseCalls  int
	resumeCalls int
	drainCalls  int
	cancelCalls int
	closeCalls  int
	paused      bool

	openGate   chan struct{}
	openErr    error
	writeGate  chan struct{}
	pauseGate  chan struct{}
	resumeGate chan struct{}

	pauseEntered chan struct{} // closed on first Pause call
	pauseOnce    sync.Once

	// behavior knobs (set before or under mu via helpers)
	ignorePauseCtx bool
	pauseErr       error
	resumeErr      error
	cancelErr      error
	drainErr       error
	writeFn        func(context.Context, apisink.AudioChunk) error

	eventCh chan apisink.Event
}

const pauseSinkName = "rec"

var _ apisink.Plugin = (*pauseSink)(nil)
var _ apisink.PauseController = (*pauseSink)(nil)
var _ apisink.EventSource = (*pauseSink)(nil)

func newPauseSink() *pauseSink {
	return &pauseSink{eventCh: make(chan apisink.Event, 8)}
}

func (s *pauseSink) Info() apisink.Info {
	return apisink.Info{
		Name: pauseSinkName,
		Caps: apisink.Caps{StreamConfigurable: true, Pausable: true},
	}
}

func (s *pauseSink) SupportsStreamConfigurable() bool { return true }

func (s *pauseSink) Events() <-chan apisink.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventCh
}

func (s *pauseSink) record(op string) {
	s.mu.Lock()
	s.events = append(s.events, op)
	s.mu.Unlock()
}

func (s *pauseSink) Open(ctx context.Context, _ apisink.Config) error {
	s.mu.Lock()
	gate := s.openGate
	err := s.openErr
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.openCalls++
	s.paused = false
	s.events = append(s.events, "open")
	s.mu.Unlock()
	return nil
}

func (s *pauseSink) Write(ctx context.Context, chunk apisink.AudioChunk) error {
	s.mu.Lock()
	gate := s.writeGate
	fn := s.writeFn
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fn != nil {
		if err := fn(ctx, chunk); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	op := "write"
	if len(chunk.PCM) > 0 {
		op = fmt.Sprintf("write:%x", chunk.PCM[0])
	}
	s.mu.Lock()
	s.writes++
	s.events = append(s.events, op)
	s.mu.Unlock()
	return nil
}

func (s *pauseSink) Drain(ctx context.Context) error {
	s.mu.Lock()
	err := s.drainErr
	if err == nil {
		s.drainCalls++
		s.paused = false
		s.events = append(s.events, "drain")
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return ctx.Err()
}

func (s *pauseSink) Cancel(ctx context.Context) error {
	s.mu.Lock()
	err := s.cancelErr
	s.paused = false
	if err == nil {
		s.cancelCalls++
		s.events = append(s.events, "cancel")
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return ctx.Err()
}

func (s *pauseSink) Close() error {
	s.mu.Lock()
	s.closeCalls++
	s.paused = false
	s.events = append(s.events, "close")
	s.mu.Unlock()
	return nil
}

func (s *pauseSink) Pause(ctx context.Context) error {
	s.mu.Lock()
	gate := s.pauseGate
	ignore := s.ignorePauseCtx
	err := s.pauseErr
	s.mu.Unlock()
	if s.pauseEntered != nil {
		s.pauseOnce.Do(func() { close(s.pauseEntered) })
	}
	if gate != nil {
		if ignore {
			<-gate
		} else {
			select {
			case <-gate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pauseCalls++
	s.paused = true
	s.events = append(s.events, "pause")
	s.mu.Unlock()
	return nil
}

func (s *pauseSink) Resume(ctx context.Context) error {
	s.mu.Lock()
	gate := s.resumeGate
	ignore := s.ignorePauseCtx
	err := s.resumeErr
	s.mu.Unlock()
	if gate != nil {
		if ignore {
			<-gate
		} else {
			select {
			case <-gate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.resumeCalls++
	s.paused = false
	s.events = append(s.events, "resume")
	s.mu.Unlock()
	return nil
}

func (s *pauseSink) setPauseErr(err error) {
	s.mu.Lock()
	s.pauseErr = err
	s.mu.Unlock()
}

func (s *pauseSink) setResumeErr(err error) {
	s.mu.Lock()
	s.resumeErr = err
	s.mu.Unlock()
}

func (s *pauseSink) snapshot() (ops []string, writes, pauseCalls, resumeCalls, cancelCalls, closeCalls, openCalls int, paused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ops = append([]string(nil), s.events...)
	return ops, s.writes, s.pauseCalls, s.resumeCalls, s.cancelCalls, s.closeCalls, s.openCalls, s.paused
}

func (s *pauseSink) ws() (writes int, paused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes, s.paused
}

// plainSink implements only the required Plugin methods (no PauseController)
// to exercise the arbiter's host fallback path.
type plainSink struct {
	mu          sync.Mutex
	events      []string
	openCalls   int
	writes      int
	drainCalls  int
	cancelCalls int
	closeCalls  int
	writeGate   chan struct{}
}

var _ apisink.Plugin = (*plainSink)(nil)

func (s *plainSink) Info() apisink.Info {
	return apisink.Info{Name: pauseSinkName, Caps: apisink.Caps{StreamConfigurable: true}}
}
func (s *plainSink) SupportsStreamConfigurable() bool { return true }
func (s *plainSink) Open(context.Context, apisink.Config) error {
	s.mu.Lock()
	s.openCalls++
	s.events = append(s.events, "open")
	s.mu.Unlock()
	return nil
}
func (s *plainSink) Write(ctx context.Context, _ apisink.AudioChunk) error {
	s.mu.Lock()
	gate := s.writeGate
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.writes++
	s.events = append(s.events, "write")
	s.mu.Unlock()
	return nil
}
func (s *plainSink) Drain(ctx context.Context) error {
	s.mu.Lock()
	s.drainCalls++
	s.events = append(s.events, "drain")
	s.mu.Unlock()
	return ctx.Err()
}
func (s *plainSink) Cancel(ctx context.Context) error {
	s.mu.Lock()
	s.cancelCalls++
	s.events = append(s.events, "cancel")
	s.mu.Unlock()
	return ctx.Err()
}
func (s *plainSink) Close() error {
	s.mu.Lock()
	s.closeCalls++
	s.events = append(s.events, "close")
	s.mu.Unlock()
	return nil
}
func (s *plainSink) snapshot() (ops []string, writes, openCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...), s.writes, s.openCalls
}
func (s *plainSink) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

// newPauseTestDispatcher wires one engine ("fake") to sink with the given cfg.
func newPauseTestDispatcher(t *testing.T, sink apisink.Plugin, client *FakeSynthClient, cfg Config) (*Dispatcher, *FakeRouter) {
	t.Helper()
	router := NewFakeRouter().AddEngine(testEngineName, client)
	if cfg.QueueSize == 0 {
		cfg.QueueSize = 16
	}
	if cfg.IdleTTL == 0 {
		cfg.IdleTTL = 2 * time.Second
	}
	d, err := New(
		router,
		map[string]apisink.Plugin{pauseSinkName: sink},
		map[string]apisink.Config{pauseSinkName: {Name: pauseSinkName}},
		Defaults{Engine: testEngineName, OutputModule: pauseSinkName},
		cfg,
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
	return d, router
}

func enqueuePause(t *testing.T, d *Dispatcher, req Request) error {
	t.Helper()
	if req.Engine == "" {
		req.Engine = testEngineName
	}
	if req.Voice == "" {
		req.Voice = "v"
	}
	if req.OutputMod == "" {
		req.OutputMod = pauseSinkName
	}
	if req.Priority == 0 {
		req.Priority = types.PriorityText
	}
	return d.Enqueue(t.Context(), req)
}

func chunkWithByte(b byte, n int) *enginev1.AudioChunk {
	return &enginev1.AudioChunk{
		Pcm:        repeatByte(b, n),
		SampleRate: 22050,
		Channels:   1,
		Format:     enginev1.PCMFormat_PCM_S16LE,
	}
}

func repeatByte(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

var errTestPause = errors.New("test pause failure")
